package session

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/opencode"
)

// The providers a person can connect.
const (
	ChatGPT  = "chatgpt"
	OpenCode = "opencode"
)

// ServiceNames are the providers' names, in the order they are listed.
var ServiceNames = map[string]string{ChatGPT: "ChatGPT", OpenCode: "OpenCode Go"}
var serviceOrder = []string{ChatGPT, OpenCode}

// OpenAIBase is OpenAI's own API address.
const OpenAIBase = "https://api.openai.com/v1"

// ChatGPTModel is the model new ChatGPT sessions use.
const ChatGPTModel = "gpt-6.1-sol"

// Model is one model a provider offers.
type Model struct {
	Service, ID, Name string
}

// Connected lists the providers this computer is signed in to.
func Connected() []string {
	var found []string
	if auth.NewStore().HasLogin() {
		found = append(found, ChatGPT)
	}
	if auth.APIKey(opencode.KeyEnv) != "" {
		found = append(found, OpenCode)
	}
	return found
}

// ServiceOf is the provider a session's config points at; "" for a bare address set by hand.
func ServiceOf(cfg M) string {
	a := jx.Str(cfg, "auth")
	if a == opencode.Auth {
		return OpenCode
	}
	if a == "none" || a == "api_key" {
		return ""
	}
	base := strings.TrimRight(jx.Str(cfg, "api_base"), "/")
	if base == "" {
		base = OpenAIBase
	}
	provider := jx.Str(cfg, "provider")
	if provider == "" {
		provider = agent.Responses
	}
	if a == "chatgpt" || (base == OpenAIBase && provider == agent.Responses) {
		return ChatGPT
	}
	return ""
}

// DefaultModel is the model a provider's sessions start with.
func DefaultModel(service string) string {
	if service == OpenCode {
		return opencode.DefaultModel
	}
	return ChatGPTModel
}

// Route is the settings that reach model at service.
func Route(service, model string) (M, error) {
	switch service {
	case OpenCode:
		return opencode.Route(model), nil
	case ChatGPT:
		return M{"provider": agent.Responses, "api_base": OpenAIBase, "auth": "chatgpt", "api_key_env": nil,
			"send_reasoning": "auto", "pricing_per_token": nil}, nil
	}
	return nil, fmt.Errorf("unknown provider '%s'; choose chatgpt or opencode", service)
}

// Models are the models service offers now, from its own API.
func Models(service string, fresh bool) ([]Model, error) {
	if service == OpenCode {
		listed := opencode.Models(fresh)
		if len(listed) == 0 {
			return nil, errors.New("Could not load the OpenCode Go model list. Check the network.")
		}
		var out []Model
		for slug, info := range listed {
			name := jx.Str(asMap(info), "name")
			if name == "" {
				name = slug
			}
			out = append(out, Model{OpenCode, slug, name})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return out, nil
	}
	token, err := auth.NewStore().AccessToken(false)
	if err != nil {
		return nil, err
	}
	base := os.Getenv("FREEFLIGHT_OPENAI_BASE") // the variable exists for tests
	if base == "" {
		base = OpenAIBase
	}
	listed, err := RefreshModels(token, base, 8*time.Second)
	if err != nil {
		return nil, err
	}
	var out []Model
	for _, m := range listed {
		vis := jx.Str(m, "visibility")
		if (vis == "" || vis == "list") && jx.Str(m, "slug") != "" {
			name := jx.Str(m, "display_name")
			if name == "" {
				name = jx.Str(m, "slug")
			}
			out = append(out, Model{ChatGPT, jx.Str(m, "slug"), name})
		}
	}
	return out, nil
}

// AllModels lists every connected provider's models, and for each provider that could not be asked, why.
func AllModels(fresh bool) ([]Model, map[string]string) {
	var found []Model
	failed := map[string]string{}
	for _, s := range Connected() {
		list, err := Models(s, fresh)
		if err != nil {
			failed[s] = err.Error()
			continue
		}
		found = append(found, list...)
	}
	return found, failed
}

func squash(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func subsequence(needle, hay string) bool {
	h := []rune(hay)
	i := 0
	for _, c := range needle {
		for i < len(h) && h[i] != c {
			i++
		}
		if i == len(h) {
			return false
		}
		i++
	}
	return true
}

// score is how well one typed word fits: the model's ID or name first, then the provider's name, then loose
// letters; -1 for no fit.
func score(word string, m Model) int {
	slug, name, provider := squash(m.ID), squash(m.Name), squash(ServiceNames[m.Service]+m.Service)
	switch {
	case strings.HasPrefix(slug, word) || strings.HasPrefix(name, word):
		return 0
	case strings.Contains(slug, word) || strings.Contains(name, word):
		return 1
	case strings.Contains(provider, word):
		return 2
	case len([]rune(word)) > 2 && (subsequence(word, slug) || subsequence(word, name)):
		return 3
	}
	return -1
}

// Search returns the indexes of the models matching query: every word must match the model or its provider
// ("go glm", "chatgpt sol"). Grouped by provider, the better matches first inside each.
func Search(query string, listed []Model) []int {
	var words []string
	for _, part := range strings.Fields(strings.ReplaceAll(query, "/", " ")) {
		if w := squash(part); w != "" {
			words = append(words, w)
		}
	}
	order := map[string]int{}
	for i, s := range serviceOrder {
		order[s] = i
	}
	type ranked struct{ group, total, index int }
	var out []ranked
	for i, m := range listed {
		total, ok := 0, true
		for _, w := range words {
			s := score(w, m)
			if s < 0 {
				ok = false
				break
			}
			total += s
		}
		if ok {
			out = append(out, ranked{order[m.Service], total, i})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.group != b.group {
			return a.group < b.group
		}
		if a.total != b.total {
			return a.total < b.total
		}
		return a.index < b.index
	})
	idx := make([]int, len(out))
	for i, r := range out {
		idx[i] = r.index
	}
	return idx
}

// CredentialsProblem says why a session with this config has nothing to sign its requests with; "" when it has,
// or when the config points at an address set by hand.
func CredentialsProblem(cfg M) string {
	switch ServiceOf(cfg) {
	case OpenCode:
		if auth.APIKey(opencode.KeyEnv) != "" {
			return ""
		}
		return fmt.Sprintf("No OpenCode Go key. Run `freeflight login opencode`, or set %s.", opencode.KeyEnv)
	case ChatGPT:
		if !auth.NewStore().HasLogin() {
			return "Not signed in. One of these sets Freeflight up:\n" +
				"  freeflight login             sign in with ChatGPT (uses your Plus or Pro plan)\n" +
				"  freeflight login opencode    paste your OpenCode Go key"
		}
	}
	return ""
}

// SwitchModel moves a, between turns, to model of service. Returns the settings that changed, for the caller to
// write to the session's config.json.
func SwitchModel(a *agent.Agent, service, model string) (M, error) {
	route, err := Route(service, model)
	if err != nil {
		return nil, err
	}
	changes := jx.Copy(route)
	changes["model"] = model
	merged := jx.Copy(a.Cfg)
	for k, v := range changes {
		merged[k] = v
	}
	for k, v := range ModelChanges(merged, model) {
		changes[k] = v
	}
	before := ServiceOf(a.Cfg)
	provider := jx.Str(changes, "provider")
	if provider == "" {
		provider = a.Provider.Name()
	}
	if provider != a.Provider.Name() {
		rest := M{}
		for k, v := range changes {
			if k != "model" && k != "provider" {
				rest[k] = v
			}
		}
		if err := a.SwitchAPI(model, provider, rest); err != nil {
			return nil, err
		}
	} else if before != service && len(a.Items) > 0 {
		a.Items, _ = a.Provider.StripReasoning(a.Items) // it only verifies at the service that wrote it
		a.SaveTranscript(true)
	}
	for k, v := range changes {
		a.Cfg[k] = v
	}
	return changes, nil
}
