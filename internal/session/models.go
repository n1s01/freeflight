package session

import (
	"encoding/json"
	"math"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/assets"
	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/opencode"
)

// Levels are Freeflight's reasoning effort levels, in order; "none" turns thinking off where a model allows that.
var Levels = []string{"none", "low", "medium", "high", "xhigh", "max"}

// DefaultEfforts is what a model without published levels is offered.
var DefaultEfforts = []string{"low", "medium", "high", "xhigh", "max"}

const defaultCatalogURL = "https://models.dev/api.json"
const modelsTTL = 24 * time.Hour

// A service decides which levels a model takes, so they are kept per service: by the host of its API address, or
// by the catalog's provider name where the catalog gives no address. Several names may serve one host.
var hostProviders = [][2]string{{"api.openai.com", "openai"}, {"chatgpt.com", "openai"},
	{"api.anthropic.com", "anthropic"}, {"generativelanguage.googleapis.com", "google"}, {"api.x.ai", "xai"},
	{"api.groq.com", "groq"}, {"api.mistral.ai", "mistral"}, {"amazonaws.com", "amazon-bedrock"},
	{"openai.azure.com", "azure"}, {"services.ai.azure.com", "azure-cognitive-services"},
	{"services.ai.azure.com", "azure"}, {"aiplatform.googleapis.com", "google-vertex"},
	{"aiplatform.googleapis.com", "google-vertex-anthropic"}}

// Context windows reported by GET /v1/models on the ChatGPT plan, 2026-10-11; the cache in models.json is preferred.
var contextWindows = map[string]int{"gpt-6.2-astra": 1050000, "gpt-6.2-sol": 1050000, "gpt-6.1-terra": 1050000,
	"gpt-6.1-sol": 500000, "gpt-6-astra": 272000, "gpt-6-sol": 272000, "gpt-6-luna": 272000,
	"gpt-5.6-sol": 272000, "gpt-5.6-terra": 272000, "gpt-5.6-luna": 272000,
	// Anthropic documented model context windows, 2026-11
	"claude-fable-5-2": 1000000, "claude-fable-5-1": 1000000, "claude-fable-5": 1000000,
	"claude-opus-5-5": 1000000, "claude-opus-5": 1000000, "claude-opus-4-8": 1000000, "claude-opus-4-7": 1000000,
	"claude-opus-4-6": 1000000, "claude-sonnet-4-6": 1000000, "claude-sonnet-5-5": 1000000,
	"claude-sonnet-5": 1000000, "claude-haiku-5-5": 1000000, "claude-haiku-4-5": 200000,
	"claude-sonnet-4-5": 200000, "claude-opus-4-5": 200000,
	// Mainstream third-party models when GET /models omits a context window.
	"gemini-4-neon": 1048576, "gemini-4-hydrogen": 1048576, "gemini-4-carbon": 1048576,
	"gemini-4-argon": 1048576, "gemini-3.8-flash": 1048576, "gemini-3.1-pro-preview": 1048576,
	"gemini-2.5-pro": 1048576, "gemini-2.5-flash": 1048576,
	"deepseek-v4-pro": 1048576, "deepseek-v4.1-flash": 1048576, "deepseek-v4-flash": 1048576,
	"deepseek-chat": 128000, "deepseek-reasoner": 128000,
	"kimi-k3.1-pro": 1048576, "kimi-k3": 1048576, "kimi-k2.7-code": 262144, "kimi-k2.6": 262144,
	"qwen4-max": 1000000, "qwen3.8-max": 1000000, "qwen3.8-flash": 1000000,
	"glm-5.3": 1048576, "glm-5.3-flash": 1048576, "glm-5": 200000, "glm-4.7": 200000,
	"MiniMax-M3": 1000000, "MiniMax-M3.1-Flash": 1048576, "minimax-m3": 1000000,
	"minimax-m3.1-flash": 1048576, "mistral-large-4": 1048576, "mistral-large-4-0": 1048576,
	"devstral-2512": 262144, "gpt-oss-120b": 131072,
	"grok-4.7": 500000, "grok-4.6": 500000, "grok-4.5": 500000, "grok-4": 256000}

func isLevel(s string) bool {
	for _, l := range Levels {
		if l == s {
			return true
		}
	}
	return false
}

func levelIndex(s string) int {
	for i, l := range Levels {
		if l == s {
			return i
		}
	}
	return -1
}

func positiveInt(v any) (int, bool) {
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || f <= 0 || f > 100_000_000 {
		return 0, false
	}
	return int(f), true
}

// cleanMeta keeps only public, well-formed capability fields.
func cleanMeta(value any) M {
	v, ok := value.(map[string]any)
	if !ok {
		return M{}
	}
	out := M{}
	for _, k := range []string{"context_window", "max_output_tokens"} {
		if n, ok := positiveInt(v[k]); ok {
			out[k] = float64(n)
		}
	}
	if mods, ok := v["input_modalities"].([]any); ok && len(mods) > 0 {
		set := map[string]bool{}
		good := true
		for _, m := range mods {
			s, isStr := m.(string)
			good = good && isStr && s != ""
			set[s] = true
		}
		if good {
			var list []string
			for s := range set {
				list = append(list, s)
			}
			sort.Strings(list)
			out["input_modalities"] = toAny(list)
		}
	}
	if b, ok := v["reasoning"].(bool); ok {
		out["reasoning"] = b
	}
	return out
}

func toAny(list []string) []any {
	out := make([]any, len(list))
	for i, s := range list {
		out[i] = s
	}
	return out
}

func capabilities(info M) M {
	limits := jx.Map(info, "limit")
	mods := jx.Map(info, "modalities")
	return cleanMeta(M{"context_window": limits["context"], "max_output_tokens": limits["output"],
		"input_modalities": mods["input"], "reasoning": info["reasoning"]})
}

// buildCatalog keeps exact IDs and adds bare aliases only when they cannot shadow an exact ID. Different hosts
// publish different limits for the same ID: the smallest one is kept.
func buildCatalog(catalog M) map[string]M {
	groups := map[string][]M{}
	for _, p := range catalog {
		models := jx.Map(asMap(p), "models")
		for name, info := range models {
			if m, ok := info.(map[string]any); ok && name != "" {
				if e := capabilities(m); len(e) > 0 {
					groups[name] = append(groups[name], e)
				}
			}
		}
	}
	all := map[string][]M{}
	for name, entries := range groups {
		all[name] = entries
		bare := name[strings.LastIndex(name, "/")+1:]
		if _, exact := groups[bare]; bare != "" && !exact {
			all[bare] = append(all[bare], entries...)
		}
	}
	out := map[string]M{}
	for name, entries := range all {
		merged := M{}
		for _, key := range []string{"context_window", "max_output_tokens"} {
			best := -1.0
			for _, e := range entries {
				if f, ok := e[key].(float64); ok && (best < 0 || f < best) {
					best = f
				}
			}
			if best >= 0 {
				merged[key] = best
			}
		}
		var common map[string]bool
		for _, e := range entries {
			mods, ok := e["input_modalities"].([]any)
			if !ok {
				continue
			}
			set := map[string]bool{}
			for _, m := range mods {
				if common == nil || common[m.(string)] {
					set[m.(string)] = true
				}
			}
			common = set
		}
		if common != nil {
			var list []string
			for s := range common {
				list = append(list, s)
			}
			sort.Strings(list)
			merged["input_modalities"] = toAny(list)
		}
		reasoning, seen := true, false
		for _, e := range entries {
			if b, ok := e["reasoning"].(bool); ok {
				seen = true
				reasoning = reasoning && b
			}
		}
		if seen {
			merged["reasoning"] = reasoning
		}
		out[name] = cleanMeta(merged)
	}
	return out
}

func asMap(v any) M {
	m, _ := v.(map[string]any)
	return m
}

// effortLevels is a model's levels as one string ("low high max"); "" when its reasoning cannot be set, and false
// when unknown. A model that can only turn thinking on or off gets "none high".
func effortLevels(options any) (string, bool) {
	list, ok := options.([]any)
	if !ok {
		return "", false
	}
	if len(list) == 0 {
		return "", true
	}
	levels := map[string]bool{}
	toggle, known := false, false
	for _, o := range list {
		opt := asMap(o)
		switch jx.Str(opt, "type") {
		case "effort":
			if values, ok := opt["values"].([]any); ok {
				known = true
				for _, v := range values {
					if s, ok := v.(string); ok && isLevel(s) {
						levels[s] = true
					}
				}
			}
		case "toggle":
			known, toggle = true, true
		}
	}
	if !known { // a token budget only: Freeflight has no setting for it
		return "", false
	}
	if toggle {
		levels["none"] = true
		if len(levels) == 1 {
			levels["high"] = true
		}
	}
	var out []string
	for _, l := range Levels {
		if levels[l] {
			out = append(out, l)
		}
	}
	return strings.Join(out, " "), true
}

type effortTable = map[string]map[string]string

func cleanEfforts(value any) effortTable {
	out := effortTable{}
	for service, models := range asMap(value) {
		m, ok := models.(map[string]any)
		if !ok {
			continue
		}
		row := map[string]string{}
		for name, levels := range m {
			s, ok := levels.(string)
			if !ok {
				continue
			}
			good := true
			for _, l := range strings.Fields(s) {
				good = good && isLevel(l)
			}
			if good {
				row[name] = s
			}
		}
		out[service] = row
	}
	return out
}

func buildEfforts(catalog M) effortTable {
	out := effortTable{}
	names := make([]string, 0, len(catalog))
	for k := range catalog {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, name := range names {
		p := asMap(catalog[name])
		models := jx.Map(p, "models")
		if models == nil {
			continue
		}
		key := name
		if api, ok := p["api"].(string); ok {
			if u, err := url.Parse(api); err == nil && u.Hostname() != "" {
				key = u.Hostname()
			}
		}
		row := out[key]
		if row == nil {
			row = map[string]string{}
			out[key] = row
		}
		for model, info := range models {
			levels, ok := effortLevels(asMap(info)["reasoning_options"])
			if !ok {
				continue
			}
			if old, dup := row[model]; dup { // two providers on one host: only the levels both accept
				keep := map[string]bool{}
				for _, l := range strings.Fields(levels) {
					keep[l] = true
				}
				var both []string
				for _, l := range strings.Fields(old) {
					if keep[l] {
						both = append(both, l)
					}
				}
				levels = strings.Join(both, " ")
			}
			row[model] = levels
		}
	}
	for k, v := range out {
		if len(v) == 0 {
			delete(out, k)
		}
	}
	return out
}

// effortsFor: the levels the service at apiBase publishes for model; nil, false when unknown.
func effortsFor(tables []effortTable, apiBase, model string) ([]string, bool) {
	u, _ := url.Parse(apiBase)
	host := ""
	if u != nil {
		host = strings.ToLower(u.Hostname())
	}
	if host == "" || model == "" {
		return nil, false
	}
	var services []string
	for _, hp := range hostProviders {
		if host == hp[0] || strings.HasSuffix(host, "."+hp[0]) {
			services = append(services, hp[1])
		}
	}
	services = append(services, host)
	plain := strings.SplitN(model, "@", 2)[0]
	names := uniq([]string{model, plain, plain[strings.LastIndex(plain, "/")+1:], plain + "@default"})
	for _, t := range tables {
		for _, s := range services {
			for _, n := range names {
				if levels, ok := t[s][n]; ok {
					return strings.Fields(levels), true
				}
			}
		}
	}
	return nil, false
}

func uniq(list []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range list {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

var (
	bundledOnce    sync.Once
	bundledModels  map[string]M
	bundledEfforts effortTable
)

// No refresh here: installing, building and using Freeflight must not depend on the catalog service being up.
func loadBundled() {
	bundledOnce.Do(func() {
		var data M
		_ = json.Unmarshal(assets.ModelMetadata, &data)
		bundledModels = map[string]M{}
		for name, info := range jx.Map(data, "models") {
			bundledModels[name] = cleanMeta(info)
		}
		bundledEfforts = cleanEfforts(data["efforts"])
	})
}

func lookupMeta(model string) M {
	loadBundled()
	return jx.Copy(bundledModels[model])
}

// ModelsCache is $FREEFLIGHT_HOME/models.json.
func ModelsCache() M {
	m := fsx.ReadObject(filepath.Join(fsx.Home(), "models.json"))
	if m == nil {
		return M{}
	}
	return m
}

// ModelEfforts are the reasoning efforts to offer for model (default: the config's) at the config's service:
// those the service publishes, none when it cannot be set, every level but "none" when nothing is known.
func ModelEfforts(cfg M, model string) []string {
	if model == "" {
		model = jx.Text(orNil(cfg["model"]))
	}
	if jx.Str(cfg, "auth") == opencode.Auth {
		if listed := opencode.Model(model); listed != nil {
			have := map[string]bool{}
			for _, e := range opencode.Efforts(model) {
				have[e] = true
			}
			var out []string
			for _, l := range Levels {
				if have[l] {
					out = append(out, l)
				}
			}
			return out
		}
	}
	loadBundled()
	found, ok := effortsFor([]effortTable{cleanEfforts(ModelsCache()["efforts"]), bundledEfforts},
		jx.Str(cfg, "api_base"), model)
	if !ok {
		return append([]string(nil), DefaultEfforts...)
	}
	return found
}

func orNil(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// FitEffort is the offered level nearest to effort, a higher one on a tie; thinking is never turned off in its
// place.
func FitEffort(effort any, efforts []string) any {
	s, _ := effort.(string)
	if len(efforts) == 0 {
		return effort
	}
	for _, e := range efforts {
		if e == s {
			return effort
		}
	}
	at := levelIndex(s)
	if at < 0 {
		at = levelIndex(jx.Str(agent.DefaultConfig(), "reasoning_effort"))
	}
	var choices []string
	for _, e := range efforts {
		if e != "none" {
			choices = append(choices, e)
		}
	}
	if len(choices) == 0 {
		choices = efforts
	}
	best, bestDist, bestIdx := "", 1<<30, -1
	for _, e := range choices {
		i := levelIndex(e)
		d := i - at
		if d < 0 {
			d = -d
		}
		if d < bestDist || (d == bestDist && i > bestIdx) {
			best, bestDist, bestIdx = e, d, i
		}
	}
	return best
}

// ContextWindow is the model's context window, 0 when unknown.
func ContextWindow(model string) int {
	known := jx.Map(ModelsCache(), "models")
	if n := jx.Int(cleanMeta(known[model])["context_window"]); n > 0 {
		return n
	}
	bm := agent.BaseModel(model)
	for _, k := range []string{model, bm, strings.ToLower(bm)} {
		if n := contextWindows[k]; n > 0 {
			return n
		}
	}
	for _, k := range []string{model, bm} {
		if n := jx.Int(lookupMeta(k)["context_window"]); n > 0 {
			return n
		}
	}
	return 0
}

// ModelMetadata is what is known of a model's capabilities.
func ModelMetadata(model string) M {
	known := jx.Map(ModelsCache(), "models")
	meta := lookupMeta(model)
	if len(meta) == 0 {
		meta = lookupMeta(agent.BaseModel(model))
	}
	for k, v := range cleanMeta(known[model]) {
		meta[k] = v
	}
	if w := ContextWindow(model); w > 0 {
		meta["context_window"] = float64(w)
	}
	return cleanMeta(meta)
}

// ModelChanges: only explicitly configured per-model options override connection defaults. An effort the model does
// not take becomes the nearest one it does.
func ModelChanges(cfg M, model string) M {
	options := jx.Map(cfg, "model_options")
	defaults := jx.Map(cfg, "model_defaults")
	changed := M{}
	if len(options) == 0 {
		w := defaults["context_window"]
		if !jx.Truthy(w) {
			w = windowValue(model)
		}
		changed["context_window"] = w
	} else {
		for _, k := range []string{"context_window", "max_output_tokens", "request_extra", "service_tier"} {
			changed[k] = defaults[k]
		}
		if e, ok := defaults["reasoning_effort"]; ok {
			changed["reasoning_effort"] = e
		} else {
			changed["reasoning_effort"] = agent.DefaultConfig()["reasoning_effort"]
		}
		for k, v := range jx.Map(options, model) {
			if v != nil {
				changed[k] = v
			}
		}
		if !jx.Truthy(changed["context_window"]) {
			changed["context_window"] = windowValue(model)
		}
	}
	effort, has := changed["reasoning_effort"]
	if !has {
		effort = cfg["reasoning_effort"]
	}
	if jx.Str(cfg, "auth") == opencode.Auth {
		reach := opencode.Route(model)
		if ow := jx.Map(options, model); jx.Truthy(changed["context_window"]) && jx.Truthy(ow["context_window"]) {
			delete(reach, "context_window")
		}
		for k, v := range reach {
			changed[k] = v
		}
	}
	merged := jx.Copy(cfg)
	for k, v := range changed {
		merged[k] = v
	}
	if fitted := FitEffort(effort, ModelEfforts(merged, model)); fitted != effort {
		changed["reasoning_effort"] = fitted
	}
	return changed
}

func windowValue(model string) any {
	if w := ContextWindow(model); w > 0 {
		return float64(w)
	}
	return nil
}

// RefreshModels fetches the model list with its metadata and caches it in models.json.
func RefreshModels(token, apiBase string, timeout time.Duration) ([]M, error) {
	raw, err := auth.GetJSON(strings.TrimRight(apiBase, "/")+"/models", token, timeout)
	if err != nil {
		return nil, err
	}
	data := asMap(raw)
	models := jx.Maps(data["models"])
	if len(models) == 0 {
		for _, m := range jx.Maps(data["data"]) {
			name := m["name"]
			if !jx.Truthy(name) {
				name = m["display_name"]
			}
			window := m["context_window"]
			if !jx.Truthy(window) {
				window = m["context_length"]
			}
			models = append(models, M{"slug": m["id"], "display_name": name, "context_window": window})
		}
	}
	err = withSettingsLock(func() error {
		previous := ModelsCache()
		known := jx.Map(previous, "models") // one cache for every provider: keep the others' entries
		if known == nil {
			known = M{}
		}
		for _, m := range models {
			slug := jx.Str(m, "slug")
			if slug == "" {
				continue
			}
			merged := jx.Copy(asMap(known[slug]))
			for _, k := range []string{"display_name", "context_window", "visibility", "input_modalities"} {
				if m[k] != nil {
					merged[k] = m[k]
				}
			}
			known[slug] = merged
		}
		cache := M{"fetched": float64(time.Now().UnixMilli()) / 1000, "models": known}
		if jx.Truthy(previous["efforts"]) { // synced from the catalog, which a service's list does not carry
			cache["efforts"] = previous["efforts"]
		}
		_, err := fsx.WriteJSON(filepath.Join(fsx.Home(), "models.json"), cache)
		return err
	})
	return models, err
}

// SyncCatalog syncs context windows, output limits, capabilities and per-token pricing from a JSON catalog
// (default: models.dev) into models.json. Returns the number of updated model entries.
func SyncCatalog(target string, timeout time.Duration) (int, error) {
	if target == "" {
		target = defaultCatalogURL
		if v, ok := LoadSettings()["model_catalog_url"]; ok {
			target, _ = v.(string)
		}
	}
	if target == "" {
		return 0, nil
	}
	raw, err := auth.GetJSON(target, "", timeout)
	if err != nil {
		return 0, err
	}
	catalog := asMap(raw)
	if catalog == nil {
		return 0, nil
	}
	updates := buildCatalog(catalog)
	efforts := buildEfforts(catalog)
	for _, p := range catalog {
		for slug, info := range jx.Map(asMap(p), "models") {
			in := asMap(info)
			if in == nil {
				continue
			}
			entry := M{}
			if jx.Truthy(in["name"]) {
				entry["display_name"] = jx.Text(in["name"])
			}
			cost := jx.Map(in, "cost")
			inp, ok1 := cost["input"].(float64)
			out, ok2 := cost["output"].(float64)
			if ok1 && ok2 {
				cr, _ := cost["cache_read"].(float64)
				cw := inp
				if v, ok := cost["cache_write"].(float64); ok {
					cw = v
				}
				entry["pricing"] = M{"input": inp / 1e6, "cached_input": cr / 1e6, "cache_write": cw / 1e6,
					"output": out / 1e6}
			}
			if len(entry) == 0 {
				continue
			}
			for _, key := range uniq([]string{slug, slug[strings.LastIndex(slug, "/")+1:]}) {
				if updates[key] == nil {
					updates[key] = M{}
				}
				for k, v := range entry {
					updates[key][k] = v
				}
			}
		}
	}
	if len(updates) == 0 {
		return 0, nil
	}
	err = withSettingsLock(func() error {
		cache := ModelsCache()
		known := jx.Map(cache, "models")
		if known == nil {
			known = M{}
		}
		for slug, entry := range updates {
			merged := jx.Copy(asMap(known[slug]))
			for k, v := range entry {
				merged[k] = v
			}
			known[slug] = merged
		}
		var eff any = efforts
		if len(efforts) == 0 {
			eff = cache["efforts"]
			if eff == nil {
				eff = M{}
			}
		}
		t := float64(time.Now().UnixMilli()) / 1000
		_, err := fsx.WriteJSON(filepath.Join(fsx.Home(), "models.json"), M{"fetched": t, "catalog_synced": t,
			"models": known, "efforts": eff})
		return err
	})
	return len(updates), err
}

// ModelsStale: the cached model list is older than a day.
func ModelsStale() bool {
	f, _ := jx.Float(ModelsCache()["fetched"])
	return time.Since(time.Unix(int64(f), 0)) > modelsTTL
}
