// Package agent is Freeflight's runtime: one ReAct loop; the model decides everything else, including what stays in
// its context.
//
// A run lives in a session directory. Only transcript edits are adopted at run time:
//
//	prompt.md         system prompt; loaded once at startup
//	config.json       runtime settings; loaded once at startup (each key documented in the file)
//	task.md           the task statement (first user message)
//	transcript.json   the input items sent to the model, rewritten after every turn; an edited file replaces the
//	                  in-memory transcript before the next call (reverted, with the error shown, if the API rejects it)
//	log/              journal.jsonl (every call/tool/note), harness.log, outputs/ (full tool outputs), result.md
//	.state/           meta.json (counters, hashes), transcript.last_good.json, last_error.txt
//
// The call trace (every request as sent, every outcome, every context edit) is kept outside this tree, in
// TraceDir(root), where the model does not look for the context it removed.
package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/opencode"
	"github.com/n1s01/freeflight/internal/version"
)

// NoResult is the result given to a tool call the process never finished.
const NoResult = "[harness] this tool call has no result: the agent process stopped before it returned"

const localRefusedTries = 3 // attempts at an address on this machine that refuses, before the turn says so

// Error codes that retrying cannot fix (Sign in with ChatGPT errors, plus API quota exhaustion).
var nonRetryableCodes = map[string]bool{
	"subscription_sharing_usage_limit_exceeded": true, "subscription_sharing_user_not_eligible": true,
	"subscription_sharing_unsupported_capability": true, "subscription_sharing_route_not_supported": true,
	"subscription_sharing_invalid_user": true, "chatpass_v2_scope_not_authorized": true,
	"chatpass_v2_invalid_authorization_context": true, "insufficient_quota": true,
	"quota_exceeded": true, "usage_limit_reached": true, "billing_hard_limit_reached": true, "invalid_api_key": true,
	"authentication_error": true, "permission_error": true, "invalid_request_error": true,
	"context_length_exceeded": true, "model_not_found": true, "content_policy_violation": true,
}

// UsageLimitCode is the ChatGPT plan's usage limit.
const UsageLimitCode = "subscription_sharing_usage_limit_exceeded"

func versionString() string { return version.Version }

func trimmed(s string) string { return strings.TrimSpace(s) }

func hexUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return hex.EncodeToString(b)
}

type queued struct {
	text   string
	images []M
}

// Agent runs one session.
type Agent struct {
	Root, LogDir, StateDir, OutDir string

	Cfg      M
	Prompt   string
	Items    []M
	Meta     *Meta
	Provider Provider
	User     string // the account commands run as, named in the tool description
	Notes    []string

	// StreamListener sees every streamed event; Observer sees model calls, tools, edits and logs (a display).
	StreamListener func(kind string, data M)
	Observer       func(kind string, data M)
	PreBashHook    func(cmd string) string // a non-empty answer blocks the command
	PostBashHook   func(cmd string, rc int, dur float64)
	LogToStderr    bool
	LoginHint      string // how the person signs in again where they are
	compactAsked   bool
	// the workspace of an OpenCode sign-in, for the request about to be sent
	opencodeOrg string
	ToolsGate   chan struct{} // closed once the files' snapshot is taken; no command runs before it
	Steerable   bool          // set by an interface someone types into (see the Responses provider)
	RequestEnds []int         // message counts of the last requests (Claude cache points)

	transcriptSHA      string
	savedLen           int
	savedBytes         int
	editedPending      bool // an edited transcript has not yet been accepted by the API
	contextEst         int  // the estimated context after an edit until a request reports usage; -1 none
	stateLoaded        bool
	pendingSummaries   []string
	summary            string
	compacting         bool
	summaryReq         *CallInput
	req                int
	trace              *Trace
	wsOff              bool
	noStreamOptions    bool
	lastTransport      string
	retryWaited        float64
	responseStartedVal bool

	mu       sync.Mutex // guards ctx, cancelFn, proc, steer
	ctx      context.Context
	cancelFn context.CancelFunc
	proc     *os.Process
	steer    func(string) bool

	inboxMu sync.Mutex
	inbox   []queued
}

// New makes an agent for the session directory root; Start loads it.
func New(root string) *Agent {
	a := &Agent{Root: root, LogDir: filepath.Join(root, "log"), StateDir: filepath.Join(root, ".state"),
		Cfg: DefaultConfig(), Meta: NewMeta(), LogToStderr: true, LoginHint: "`freeflight login`",
		contextEst: -1, req: -1, Provider: MustProvider(Responses)}
	a.OutDir = filepath.Join(a.LogDir, "outputs")
	for _, d := range []string{a.LogDir, a.StateDir, a.OutDir} {
		_ = os.MkdirAll(d, 0o755)
	}
	a.trace = NewTrace(TraceDir(root))
	a.ctx, a.cancelFn = context.WithCancel(context.Background())
	if u, err := user.Current(); err == nil {
		a.User = u.Username
	} else {
		a.User = "the current user"
	}
	return a
}

// Tools is the tool list the model gets.
func (a *Agent) Tools() []M { return ToolSpecs(a.User) }

// ---- files -------------------------------------------------------------------------------------------------- //

// Log writes a line to harness.log (and stderr unless turned off) and shows it to the observer.
func (a *Agent) Log(msg string) {
	line := time.Now().Format("15:04:05") + " " + msg
	path := filepath.Join(a.LogDir, "harness.log")
	if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		_, _ = f.WriteString(line + "\n")
		f.Close()
	}
	if a.LogToStderr {
		fmt.Fprintln(os.Stderr, line)
	}
	a.observe("log", M{"message": msg})
}

func (a *Agent) observe(kind string, data M) {
	if a.Observer == nil {
		return
	}
	defer func() { _ = recover() }() // a display problem must never stop the agent
	a.Observer(kind, data)
}

// Journal appends a record to log/journal.jsonl.
func (a *Agent) Journal(kind string, fields M) {
	rec := M{"ts": math.Round(now()*1000) / 1000, "turn": a.Meta.Turn, "kind": kind}
	for k, v := range fields {
		rec[k] = v
	}
	raw, err := fsx.Marshal(rec, -1)
	if err != nil {
		return
	}
	appendLine(filepath.Join(a.LogDir, "journal.jsonl"), string(raw))
}

// ---- control from another goroutine (interactive UI) ---------------------------------------------------------- //

func (a *Agent) turnContext() context.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ctx
}

func (a *Agent) cancelled() bool { return a.turnContext().Err() != nil }

func (a *Agent) checkCancel() error {
	if a.cancelled() {
		return ErrCancelled
	}
	return nil
}

// ResetCancel lets the next turn run after a Cancel.
func (a *Agent) ResetCancel() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		a.ctx, a.cancelFn = context.WithCancel(context.Background())
	}
}

// Cancel stops the running turn: cuts the model response and kills the running command; Submit returns
// ErrCancelled.
func (a *Agent) Cancel() {
	a.mu.Lock()
	a.cancelFn()
	p := a.proc
	a.mu.Unlock()
	if p != nil {
		_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
	}
}

func (a *Agent) sleep(seconds float64) error {
	t := time.NewTimer(time.Duration(seconds * float64(time.Second)))
	defer t.Stop()
	select {
	case <-a.turnContext().Done():
		return ErrCancelled
	case <-t.C:
		return nil
	}
}

func (a *Agent) setResponseStarted(v bool) { a.responseStartedVal = v }

func (a *Agent) setSteer(fn func(string) bool) {
	a.mu.Lock()
	a.steer = fn
	a.mu.Unlock()
}

// QueueMessage keeps a whole message for the next call. Only text-only messages use the live steering transport.
func (a *Agent) QueueMessage(text string, images []M) {
	a.inboxMu.Lock()
	a.inbox = append(a.inbox, queued{text, images})
	// Do not let a later text steer overtake an image waiting for the next call.
	withImages := false
	for _, q := range a.inbox {
		withImages = withImages || len(q.images) > 0
	}
	a.inboxMu.Unlock()
	a.mu.Lock()
	steer := a.steer
	a.mu.Unlock()
	if steer != nil && !withImages {
		steer(text)
	}
}

// Steered: messages the running response took in mid-turn leave the inbox and go into the journal.
func (a *Agent) Steered(texts []string) {
	a.inboxMu.Lock()
	for _, t := range texts {
		for i, q := range a.inbox {
			if q.text == t && len(q.images) == 0 {
				a.inbox = append(a.inbox[:i], a.inbox[i+1:]...)
				break
			}
		}
	}
	a.inboxMu.Unlock()
	for _, t := range texts {
		a.Journal("user", M{"text": t, "queued": true, "steered": true})
		a.observe("delivered", M{"text": t, "steered": true})
	}
}

// Unqueue takes back the latest matching message, unless the live transport may already have it.
func (a *Agent) Unqueue(text string) bool {
	a.inboxMu.Lock()
	defer a.inboxMu.Unlock()
	a.mu.Lock()
	steering := a.steer != nil
	a.mu.Unlock()
	for i := len(a.inbox) - 1; i >= 0; i-- {
		if a.inbox[i].text == text {
			if steering && len(a.inbox[i].images) == 0 {
				return false
			}
			a.inbox = append(a.inbox[:i], a.inbox[i+1:]...)
			return true
		}
	}
	return false
}

// TakePending takes the queued messages with their image parts, in delivery order.
func (a *Agent) TakePending() []queued {
	a.inboxMu.Lock()
	defer a.inboxMu.Unlock()
	out := a.inbox
	a.inbox = nil
	return out
}

// PendingTexts are the queued messages' texts (for a display), without taking them.
func (a *Agent) PendingTexts() []string {
	a.inboxMu.Lock()
	defer a.inboxMu.Unlock()
	var out []string
	for _, q := range a.inbox {
		out = append(out, q.text)
	}
	return out
}

func (a *Agent) onStream(kind string, data M) error {
	if a.cancelled() {
		return ErrCancelled
	}
	if a.compacting {
		return nil
	}
	switch kind {
	case "response.reasoning_summary_text.delta":
		a.summary += jx.Text(orEmpty(data["delta"]))
	case "response.reasoning_summary_part.done":
		if a.summary != "" {
			a.trace.Note(a.req, "summary", M{"text": a.summary})
			// A failed attempt's thoughts must not reappear after reloading the conversation.
			s := a.summary
			if len(s) > 20000 {
				s = s[:20000]
			}
			a.pendingSummaries = append(a.pendingSummaries, s)
			a.summary = ""
		}
	}
	if a.StreamListener != nil {
		a.StreamListener(kind, data)
	}
	a.observe("stream", M{"event": kind, "data": data})
	return nil
}

// ---- config, prompt, transcript ------------------------------------------------------------------------------ //

// LoadConfig reads config.json; an invalid file leaves the previous settings in effect and tells the model.
func (a *Agent) LoadConfig() {
	p := filepath.Join(a.Root, "config.json")
	raw, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		raw, _ = fsx.WriteJSON(p, DefaultConfig())
	}
	var data M
	err = json.Unmarshal(raw, &data)
	if err == nil && data == nil {
		err = errors.New("config.json must be a JSON object")
	}
	if err == nil {
		err = ValidateCompaction(data["compaction"])
	}
	if err == nil {
		if v, has := data["progress_updates"]; has {
			if _, ok := v.(bool); !ok {
				err = errors.New("progress_updates must be true or false")
			}
		}
	}
	if err != nil {
		a.Notes = append(a.Notes, fmt.Sprintf("[harness] config.json is not valid JSON (%v); "+
			"the previous settings stay in effect.", err))
		return
	}
	cfg := DefaultConfig()
	for k, v := range data {
		cfg[k] = v
	}
	if !jx.Truthy(data["api_key_env"]) {
		// Not the default OPENAI_API_KEY for a config that names none: KeyEnv decides, by the address.
		cfg["api_key_env"] = nil
	}
	a.Cfg = cfg
}

// ProgressPrompt is what progress_updates adds to the system prompt.
var ProgressPrompt = progressPrompt

// LoadPrompt reads prompt.md, naming the transcript by its real path and an image in the API's words.
func (a *Agent) LoadPrompt() {
	p := filepath.Join(a.Root, "prompt.md")
	raw, err := os.ReadFile(p)
	if err != nil {
		raw = []byte("You are a coding agent.\n")
		_ = os.WriteFile(p, raw, 0o644)
	}
	a.Prompt = strings.NewReplacer("{transcript_path}", filepath.Join(a.Root, "transcript.json"),
		"{image_part}", a.Provider.ImagePart()).Replace(string(raw))
	if a.Cfg["progress_updates"] == true {
		a.Prompt += progressPrompt
	}
}

// SwitchAPI moves the session to another API between turns: transcript.json is converted to that API's format,
// earlier reasoning is left out (it only verifies for the model that wrote it), and the model is told.
func (a *Agent) SwitchAPI(model, provider string, settings M) error {
	a.loadTranscriptIfEdited("between turns")
	old := a.Provider.Name()
	items, ok := Convert(a.Items, old, provider)
	if !ok {
		return fmt.Errorf("a session cannot move from %s to %s; start a new one with /new", old, provider)
	}
	p, err := GetProvider(provider)
	if err != nil {
		return err
	}
	before, previous := len(a.Items), jx.Text(orEmpty(a.Cfg["model"]))
	a.Items = items
	a.Cfg["model"], a.Cfg["provider"] = model, provider
	for k, v := range settings {
		a.Cfg[k] = v
	}
	a.Provider = p
	a.LoadPrompt() // the image note names the new format
	a.RequestEnds = nil
	a.editedPending = false
	if before > 0 {
		name := FormatNames[provider]
		a.Notes = append(a.Notes, fmt.Sprintf("[harness] the person switched the model from %s to %s. %s was "+
			"converted to the %s API format; earlier reasoning could not be carried over.", previous, model,
			filepath.Join(a.Root, "transcript.json"), name))
		a.Journal("api_switch", M{"model": model, "before": old, "after": provider, "items_before": before,
			"items_after": len(items)})
		a.SaveTranscript(true)
		a.SaveMeta()
	}
	return nil
}

// AppendNote adds a harness note in the form the API takes one.
func (a *Agent) AppendNote(text string) {
	a.Items = a.Provider.AddNote(a.Items, jx.Text(orEmpty(a.Cfg["model"])), text)
}

func (a *Agent) flushNotes() {
	if len(a.Notes) > 0 {
		a.AppendNote(strings.Join(a.Notes, "\n"))
		a.Notes = nil
	}
}

// RepairToolPairs gives tool calls left without a result (a crash mid-turn) an error result.
func (a *Agent) RepairToolPairs() int {
	items, added := a.Provider.PairCalls(a.Items, NoResult)
	if added > 0 {
		a.Items = items
		a.Notes = append(a.Notes, fmt.Sprintf("[harness] %d tool call(s) had no result because the agent process "+
			"stopped before they returned; each got an error result. Re-run them if still needed.", added))
		a.Journal("tool_result_repair", M{"added": added})
		a.SaveTranscript(true)
		a.SaveMeta()
	}
	return added
}

// handleRefusal: a response a safety classifier stopped ends the turn; none of it is kept or run, and it is not
// retried or sent to another model. Returns what the person is told, or "" when it is no refusal.
func (a *Agent) handleRefusal(resp M) string {
	details := resp["refusal"]
	if details == nil {
		for _, item := range jx.Maps(resp["output"]) {
			if jx.Str(item, "type") != "message" {
				continue
			}
			for _, part := range jx.Maps(item["content"]) {
				if jx.Str(part, "type") == "refusal" {
					details = M{"type": "refusal"}
				}
			}
		}
	}
	if details == nil {
		return ""
	}
	category := ""
	if d, ok := details.(map[string]any); ok {
		category = jx.Str(d, "category")
	}
	n := len(jx.ToAny(resp["output"]).([]any))
	a.Journal("refusal", M{"details": details, "discarded_blocks": n})
	var cat any
	if category != "" {
		cat = category
	}
	a.trace.Note(a.req, "refusal", M{"category": cat, "discarded_blocks": n})
	shown := category
	if shown == "" {
		shown = "unknown"
	}
	a.Log(fmt.Sprintf("classifier refusal [%s] on %v: stopped", shown, a.Cfg["model"]))
	out := "the model's safety classifier declined this turn"
	if category != "" {
		out += " (" + category + ")"
	}
	return out + "; nothing from that response was kept or run"
}

// SaveTranscript writes transcript.json; good copies it to the last accepted transcript too.
func (a *Agent) SaveTranscript(good bool) {
	a.Meta.TranscriptEditPending = a.editedPending
	p := filepath.Join(a.Root, "transcript.json")
	raw, err := fsx.WriteJSON(p, M{"items": jx.Items(a.Items)})
	if err != nil {
		a.Log("could not save transcript.json: " + err.Error())
		return
	}
	a.savedBytes = len(raw)
	a.transcriptSHA = fsx.SHA(raw)
	a.savedLen = len(a.Items)
	a.Meta.TranscriptSHA = a.transcriptSHA
	// An edited transcript becomes "last good" only once the API has accepted it; a crashed turn never does.
	if good && !a.editedPending {
		_ = fsx.WriteAtomic(filepath.Join(a.StateDir, "transcript.last_good.json"), raw, 0o644)
	}
}

func parseItems(raw []byte) ([]M, error) {
	var data any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	if m, ok := data.(map[string]any); ok {
		data = m["items"]
	}
	list, ok := data.([]any)
	if !ok {
		return nil, errors.New(`expected {"items": [ {...}, ... ]}`)
	}
	items := make([]M, len(list))
	for i, x := range list {
		m, ok := x.(map[string]any)
		if !ok {
			return nil, errors.New(`expected {"items": [ {...}, ... ]}`)
		}
		items[i] = m
	}
	return items, nil
}

// loadTranscriptIfEdited adopts an edited transcript.json. Items appended since the file was written (this turn's
// output and tool results, when the edit happened mid-turn through bash) are kept after the edited items.
func (a *Agent) loadTranscriptIfEdited(when string) {
	raw, err := os.ReadFile(filepath.Join(a.Root, "transcript.json"))
	if err != nil || fsx.SHA(raw) == a.transcriptSHA {
		return
	}
	saved := a.savedLen
	if saved > len(a.Items) {
		saved = len(a.Items)
	}
	tail := append([]M(nil), a.Items[saved:]...)
	items, err := parseItems(raw)
	if err != nil {
		a.Notes = append(a.Notes, fmt.Sprintf("[harness] transcript.json was edited but could not be loaded (%v); "+
			"the previous transcript is used.", err))
		a.transcriptSHA = fsx.SHA(raw)
		return
	}
	old := a.Items[:saved]
	a.trace.Edit(a.Meta.Turn, when, old, items)
	a.Items = append(items, tail...)
	a.transcriptSHA = fsx.SHA(raw)
	a.editedPending = true
	a.Meta.TranscriptEdits++
	kept := ""
	if len(tail) > 0 {
		kept = fmt.Sprintf("; the %d items of the current turn were appended after them", len(tail))
	}
	a.Notes = append(a.Notes, fmt.Sprintf("[harness] loaded your edited transcript.json (%d -> %d items%s).",
		saved, len(items), kept))
	// tokens: the context before the edit (the last request's real input, or the previous edit's estimate when two
	// edits come before the next request), and an estimate of the edited context until the next request
	t0 := a.contextEst
	if t0 <= 0 {
		t0 = a.Meta.LastContextTokens
	}
	t1, i0, i1 := estimateTokens(t0, old, items)
	a.contextEst = t1
	var viewed any
	if when != "between turns" {
		if v := viewedImages(old, items); v != nil {
			viewed = jx.Items(v)
		}
	}
	var tb, ta any
	if t0 > 0 {
		tb = t0
	}
	if t1 >= 0 {
		ta = t1
	}
	a.Journal("transcript_edit", M{"when": when, "items_before": saved, "items_after": len(items),
		"tail": len(tail), "bytes_before": a.savedBytes, "bytes_after": len(raw), "tokens_before": tb,
		"tokens_after_est": ta, "images_before": i0, "images_after": i1, "viewed": viewed})
	a.observe("transcript_edit", M{"when": when, "before": saved, "after": len(items),
		"bytes_before": a.savedBytes, "bytes_after": len(raw), "tokens_before": tb, "tokens_after_est": ta,
		"images_before": i0, "images_after": i1, "viewed": viewed})
}

// Sync takes up, between turns, what another Freeflight process did with this session since this one last saved
// it. That process saved its transcript and, with it, its hash in meta.json; a person's edit of transcript.json
// leaves meta.json as it was, and is taken up as an edit.
func (a *Agent) Sync() bool {
	disk := fsx.ReadObject(filepath.Join(a.StateDir, "meta.json"))
	theirs := jx.Str(disk, "transcript_sha")
	if theirs == "" || theirs == a.transcriptSHA {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(a.Root, "transcript.json"))
	if err != nil || fsx.SHA(raw) != theirs {
		return false
	}
	a.LoadState()
	a.contextEst = -1
	return true
}

// SaveMeta writes .state/meta.json.
func (a *Agent) SaveMeta() {
	a.Meta.ElapsedS = math.Round((now()-a.Meta.T0)*10) / 10
	_, _ = fsx.WriteJSON(filepath.Join(a.StateDir, "meta.json"), a.Meta)
}

// LoadState resumes after a restart. Returns whether a previous state existed.
func (a *Agent) LoadState() bool {
	raw, err := os.ReadFile(filepath.Join(a.StateDir, "meta.json"))
	if err != nil {
		return false
	}
	m := *a.Meta
	m.Extra = nil
	if json.Unmarshal(raw, &m) != nil || string(raw) == "null" {
		return false
	}
	a.Meta = &m
	a.editedPending = m.TranscriptEditPending
	p := filepath.Join(a.Root, "transcript.json")
	if raw, err := os.ReadFile(p); err == nil {
		if items, err := parseItems(raw); err == nil {
			a.Items = items
			a.transcriptSHA = fsx.SHA(raw)
		} else {
			good, _ := os.ReadFile(filepath.Join(a.StateDir, "transcript.last_good.json"))
			a.Items, _ = parseItems(good)
			a.transcriptSHA = ""
		}
		a.savedLen = len(a.Items)
	}
	return true
}

// ---- model --------------------------------------------------------------------------------------------------- //

// PlanSigns: whether the ChatGPT sign-in signs this config's calls. Only OpenAI's own address gets it, and not when
// the config names a key of its own: a gateway or a local server must never be sent the person's ChatGPT token.
func PlanSigns(cfg M) bool {
	if cfgStr(cfg, "provider", Responses) != Responses {
		return false
	}
	mode := cfgStr(cfg, "auth", "auto")
	if mode != "auto" {
		return mode == "chatgpt"
	}
	def := MustProvider(Responses)
	if strings.TrimRight(cfgStr(cfg, "api_base", def.DefaultBase()), "/") != strings.TrimRight(def.DefaultBase(), "/") {
		return false
	}
	if env := jx.Str(cfg, "api_key_env"); env != "" && env != def.DefaultKeyEnv() && auth.APIKey(env) != "" {
		return false
	}
	return auth.NewStore().HasLogin()
}

// credentials: the secret for the next call and which credential it is: "chatgpt", "api_key", "signin" (the
// OpenCode account) or "none".
func (a *Agent) credentials(forceRefresh bool) (string, string, error) {
	mode := cfgStr(a.Cfg, "auth", "auto")
	if mode == opencode.Auth {
		a.opencodeOrg = ""
		// the subscription's key or sign-in only goes to the subscription's own address
		if !opencode.Owns(jx.Str(a.Cfg, "api_base")) {
			return "", "none", nil
		}
		c, err := opencode.Credential(forceRefresh)
		if err != nil || c.Kind == "" {
			return "", "none", err
		}
		a.opencodeOrg = c.Org
		return c.Token, c.Kind, nil
	}
	if PlanSigns(a.Cfg) {
		tok, err := auth.NewStore().AccessToken(forceRefresh)
		return tok, "chatgpt", err
	}
	if mode == "auto" || mode == "api_key" {
		if key := auth.APIKey(KeyEnv(a.Cfg, a.Provider)); key != "" {
			return key, "api_key", nil
		}
	}
	return "", "none", nil
}

func (a *Agent) retryLimit(key string) int {
	v, ok := a.Cfg[key].(float64)
	if !ok {
		v = DefaultConfig()[key].(float64)
	}
	return int(math.Min(100, math.Max(0, v)))
}

type backoffOpts struct {
	status     int
	detail     string
	layer      string
	maxRetries int // -1: none
}

func (a *Agent) backoff(wait float64, reason string, attempt int, o backoffOpts) (bool, error) {
	if o.layer == "" {
		o.layer = "stream"
	}
	// An explicitly configured budget remains an additional cap on waits, not a request deadline.
	if budget, ok := a.Cfg["retry_budget_s"].(float64); ok && a.retryWaited+wait > budget {
		return false, nil
	}
	a.Log(fmt.Sprintf("model call failed (%s); retrying in %s (%s retry %d)", reason, gnum(wait)+"s", o.layer,
		attempt+1))
	var status, maxR any
	if o.status != 0 {
		status = o.status
	}
	if o.maxRetries >= 0 {
		maxR = o.maxRetries
	}
	a.observe("retry", M{"reason": reason, "status": status, "wait_s": wait, "attempt": attempt + 1,
		"detail": clip(o.detail, 2000), "layer": o.layer, "max_retries": maxR, "retry_at": now() + wait,
		"waiting_for_network": o.layer == "connection"})
	if err := a.sleep(wait); err != nil {
		return false, err
	}
	a.retryWaited += wait
	if o.status == 429 || o.status >= 500 {
		a.Meta.ThrottleWaits++
		a.Meta.ThrottleWaitS += wait
	}
	return true, nil
}

// gnum formats a number the way Python's :g does for the waits shown in logs.
func gnum(f float64) string { return strconv.FormatFloat(f, 'g', 6, 64) }

func (a *Agent) fallbackHTTP(detail string) {
	a.wsOff = true
	msg := "Falling back from WebSockets to HTTPS transport."
	a.Log(msg + " " + detail)
	a.observe("transport_fallback", M{"message": msg, "detail": clip(detail, 2000)})
}

func (a *Agent) callInput() *CallInput {
	if a.summaryReq != nil {
		return a.summaryReq
	}
	return &CallInput{Cfg: a.Cfg, Prompt: a.Prompt, Items: a.Items, Tools: a.Tools(), RequestEnds: &a.RequestEnds}
}

func (a *Agent) sendOnce(token, kind string) (M, error) {
	t1 := now()
	a.req, a.summary = -1, ""
	a.pendingSummaries = nil
	a.responseStartedVal = false
	a.lastTransport = "http"
	out, err := a.Provider.Send(a, a.callInput(), token, kind)
	if err != nil {
		fields := M{"latency_s": round3(now() - t1), "error_type": fmt.Sprintf("%T", err), "error": err.Error()}
		switch e := err.(type) {
		case *HTTPStatusError:
			fields["status"], fields["error"] = e.Status, e.Body
		case *StreamFailure:
			fields["code"], fields["error"] = e.Code, e.Body
		}
		a.outcome(false, fields)
		return nil, err
	}
	lat := now() - t1
	out["_latency_s"] = lat
	fields := M{"latency_s": round3(lat), "status": out["status"], "output": out["output"], "usage": out["usage"]}
	for _, k := range []string{"incomplete_details", "refusal", "stop_reason"} {
		if jx.Truthy(out[k]) {
			fields[k] = out[k]
		}
	}
	a.outcome(true, fields)
	for _, s := range a.pendingSummaries {
		a.Journal("reasoning", M{"text": s})
	}
	a.pendingSummaries = nil
	return out, nil
}

func round3(f float64) float64 { return math.Round(f*1000) / 1000 }

func (a *Agent) sendRequest(token, kind string) (M, error) {
	limit := a.retryLimit("request_max_retries")
	for attempt := 0; ; attempt++ {
		if err := a.checkCancel(); err != nil {
			return nil, err
		}
		out, err := a.sendOnce(token, kind)
		if err == nil {
			return out, nil
		}
		if a.cancelled() {
			return nil, ErrCancelled
		}
		var he *HTTPStatusError
		if errors.As(err, &he) {
			me := newModelError(he.Status, he.Body)
			// Some servers report an overflow as a 5xx; resending cannot make it fit.
			if he.Status < 500 || nonRetryableCodes[me.Code] || overflow(me) || attempt == limit {
				return nil, err
			}
			wait := retryDelay(attempt)
			if he.RetryAfter != nil {
				wait = *he.RetryAfter
			}
			ok, cerr := a.backoff(wait, fmt.Sprintf("HTTP %d", he.Status), attempt,
				backoffOpts{status: he.Status, detail: ErrorDetail(he.Body), layer: "request", maxRetries: limit})
			if cerr != nil {
				return nil, cerr
			}
			if !ok {
				return nil, a.gaveUp(me, false)
			}
			continue
		}
		if !isNetwork(err) {
			return nil, err
		}
		if certError(err) {
			return nil, newModelError(0, connectionProblem(err))
		}
		if a.responseStartedVal {
			return nil, &StreamInterrupted{Msg: connectionProblem(err)}
		}
		local := refusedHere(err, jx.Str(a.Cfg, "api_base"))
		if local && attempt >= localRefusedTries-1 {
			return nil, a.gaveUp(err, true)
		}
		if attempt == limit {
			return nil, err
		}
		maxR := limit
		if local && maxR > 2 {
			maxR = 2
		}
		ok, cerr := a.backoff(retryDelay(attempt), connectionProblem(err), attempt,
			backoffOpts{layer: "request", maxRetries: maxR})
		if cerr != nil {
			return nil, cerr
		}
		if !ok {
			return nil, a.gaveUp(err, false)
		}
	}
}

// isNetwork: a transport error, not one of the typed answers from the service.
func isNetwork(err error) bool {
	var si *StreamInterrupted
	var sf *StreamFailure
	var he *HTTPStatusError
	if errors.As(err, &si) || errors.As(err, &sf) || errors.As(err, &he) {
		return false
	}
	var ss *StreamStalled
	return errors.As(err, &ss) || networkError(err)
}

func (a *Agent) gaveUp(last error, local bool) *ModelError {
	var err *ModelError
	var me *ModelError
	switch {
	case errors.As(last, &me):
		err = newModelError(me.Status, me.Body)
	case local:
		where := ""
		if u, e := url.Parse(jx.Str(a.Cfg, "api_base")); e == nil {
			where = u.Host
			if where == "" {
				where = u.Path
			}
		}
		err = newModelError(0, fmt.Sprintf("nothing is listening at %s (the connection was refused). That address is "+
			"on this machine: start the server there (a gateway such as LiteLLM, or Ollama), or point api_base at "+
			"the right port. Not retried for longer, because waiting does not start a server", where))
	default:
		err = newModelError(0, connectionProblem(last))
	}
	err.RetriedS = a.retryWaited
	a.Log(fmt.Sprintf("model call failed after retrying for %.0fs: %v", a.retryWaited, err))
	return err
}

var linkEnd = regexp.MustCompile(`https?://\S+$`)

// FailureText says what a failed model call means in words the person can act on: who answered, what it means,
// the service's own message, and what to do; the raw body stays in the call trace.
func (a *Agent) FailureText(e *ModelError) string {
	host := hostOf(jx.Str(a.Cfg, "api_base"))
	if host == "" {
		host = "the service"
	}
	detail := e.Body
	if e.Status != 0 {
		detail = ErrorDetail(e.Body)
	}
	// a sentence ends with a full stop, unless it ends with a link, which the stop would break when clicked
	if !strings.HasSuffix(detail, ".") && !strings.HasSuffix(detail, "!") && !strings.HasSuffix(detail, "?") &&
		!linkEnd.MatchString(detail) {
		detail += "."
	}
	chatgpt := a.Meta.Auth == "chatgpt"
	env := KeyEnv(a.Cfg, a.Provider)
	retried := ""
	if e.RetriedS > 0 {
		retried = fmt.Sprintf(", still after retrying for %.0fs", e.RetriedS)
	}
	s := e.Status
	switch {
	case s == 0:
		return fmt.Sprintf("No answer from %s%s: %s", host, retried, detail)
	case s == 401 && jx.Str(a.Cfg, "auth") == opencode.Auth:
		what := "key"
		if a.Meta.Auth == "signin" {
			what = "sign-in"
		}
		return fmt.Sprintf("OpenCode Go did not accept the %s (HTTP 401): %s Run `freeflight login opencode`.", what,
			detail)
	case s == 401:
		if !chatgpt && env == "" {
			return fmt.Sprintf("%s asked for an API key and none was sent (HTTP 401): %s Name the variable that holds "+
				`the key for this address with --api-key-env (or "api_key_env" in config.json).`, host, detail)
		}
		fix := fmt.Sprintf("Check the key in $%s, or save a new one with %s.", env, a.LoginHint)
		what := "API key"
		if chatgpt {
			fix = fmt.Sprintf("Run %s to sign in again.", a.LoginHint)
			what = "ChatGPT sign-in"
		}
		return fmt.Sprintf("%s did not accept the %s (HTTP 401): %s %s", host, what, detail, fix)
	case s == 402 || e.Code == "insufficient_quota":
		return fmt.Sprintf("%s says the account has no credit or quota left (HTTP %d): %s", host, s, detail)
	case s == 403:
		return fmt.Sprintf("%s refused the request (HTTP 403): %s", host, detail)
	case s == 404:
		return fmt.Sprintf("%s does not know the model %v or the address (HTTP 404): %s Pick another model with "+
			"/model, or check api_base.", host, jx.Text(orEmpty(a.Cfg["model"])), detail)
	case s == 413:
		return fmt.Sprintf("The request is too large for %s (HTTP 413): %s", host, detail)
	case s == 429:
		return fmt.Sprintf("%s is limiting requests from this account (HTTP 429)%s: %s", host, retried, detail)
	case s >= 500:
		return fmt.Sprintf("%s is failing (HTTP %d)%s: %s", host, s, retried, detail)
	case s == 200:
		return fmt.Sprintf("%s sent a reply that could not be read%s: %s", host, retried, detail)
	}
	return fmt.Sprintf("%s answered HTTP %d: %s", host, s, detail)
}

// callModel sends the next request with every retry the failure allows.
func (a *Agent) callModel() (M, error) {
	forceRefresh, refreshed := false, false
	unreadable, retries, connRetries := 0, 0, 0
	limit := a.retryLimit("stream_max_retries")
	a.retryWaited = 0
	var last error
	for {
		if err := a.checkCancel(); err != nil {
			return nil, err
		}
		var retryAfter *float64
		status, detail, reason := 0, "", ""
		token, kind, err := a.credentials(forceRefresh)
		if err != nil {
			if auth.IsNeedLogin(err) {
				return nil, err
			}
			if a.cancelled() {
				return nil, ErrCancelled
			}
			if retries >= limit {
				return nil, a.gaveUp(err, false)
			}
			ok, cerr := a.backoff(retryDelay(retries), "sign-in refresh: "+err.Error(), retries,
				backoffOpts{maxRetries: limit})
			if cerr != nil {
				return nil, cerr
			}
			if !ok {
				return nil, a.gaveUp(err, false)
			}
			retries++
			continue
		}
		forceRefresh = false
		a.Meta.Auth = kind
		out, err := a.sendRequest(token, kind)
		if err == nil {
			return out, nil
		}
		if a.cancelled() || errors.Is(err, ErrCancelled) {
			return nil, ErrCancelled
		}
		var he *HTTPStatusError
		var sf *StreamFailure
		var si *StreamInterrupted
		var ur *errUnreadable
		switch {
		case errors.As(err, &ur):
			unreadable++
			last = newModelError(200, fmt.Sprintf("the API returned a response that could not be parsed (%v)", ur.err))
			if unreadable > 1 {
				return nil, last
			}
			reason, status = "the response could not be read", 200
		case errors.As(err, &he):
			me := newModelError(he.Status, he.Body)
			last = me
			if he.Status == 401 && (kind == "chatgpt" || kind == "signin") && !refreshed {
				refreshed, forceRefresh = true, true
				continue
			}
			if nonRetryableCodes[me.Code] {
				return nil, me
			}
			// HTTP 5xx has already used its request retries. Only server advice permits another batch.
			rateLimit := me.Code == "rate_limit_exceeded" || me.Code == "rate_limit_error"
			if !(he.Status == 408 || he.Status == 409 || (he.Status == 429 && rateLimit) ||
				((he.Status == 429 || he.Status >= 500) && he.RetryAfter != nil)) {
				return nil, a.gaveUp(me, false)
			}
			retryAfter, status = he.RetryAfter, he.Status
			reason, detail = fmt.Sprintf("HTTP %d", status), ErrorDetail(he.Body)
		case errors.As(err, &sf):
			st := 200
			if sf.Code == UsageLimitCode {
				st = 429
			}
			me := newModelError(st, sf.Body)
			last = me
			if nonRetryableCodes[sf.Code] || imageInputError(sf.Body) || overflow(me) ||
				(a.editedPending && me.RejectsTranscriptEdit()) {
				return nil, me
			}
			retryAfter = sf.RetryAfter
			if (sf.Code == "server_overloaded" || sf.Code == "policy_capacity_unavailable") && retryAfter == nil {
				return nil, me
			}
			status, reason, detail = st, fmt.Sprintf("the stream failed (%s)", sf.Code), ErrorDetail(sf.Body)
		case errors.As(err, &si):
			last, reason, detail = err, connectionProblem(err), si.Msg
		case isNetwork(err):
			last, reason = err, connectionProblem(err)
			if refusedHere(err, jx.Str(a.Cfg, "api_base")) {
				return nil, a.gaveUp(err, true)
			}
			// Timeouts have a bounded stream budget; a lost network can recover without a new user turn.
			if connectionFailure(err) && cfgBool(a.Cfg, "unbounded_connection_retries", true) {
				wait := math.Min(connectionRetryDelayS*math.Pow(2, math.Min(float64(connRetries), 4)), 60)
				ok, cerr := a.backoff(wait, reason, connRetries, backoffOpts{detail: reason, layer: "connection",
					maxRetries: -1})
				if cerr != nil {
					return nil, cerr
				}
				if !ok {
					return nil, a.gaveUp(last, false)
				}
				connRetries++
				continue
			}
		default:
			return nil, err
		}
		if retries >= limit {
			if a.lastTransport == "websocket" && !a.wsOff {
				if retryAfter != nil {
					ok, cerr := a.backoff(*retryAfter, reason, retries, backoffOpts{status: status, detail: detail,
						maxRetries: limit})
					if cerr != nil {
						return nil, cerr
					}
					if !ok {
						break
					}
				}
				if detail != "" {
					a.fallbackHTTP(detail)
				} else {
					a.fallbackHTTP(reason)
				}
				retries = 0
				continue
			}
			break
		}
		wait := retryDelay(retries)
		if retryAfter != nil {
			wait = *retryAfter
		}
		ok, cerr := a.backoff(wait, reason, retries, backoffOpts{status: status, detail: detail, maxRetries: limit})
		if cerr != nil {
			return nil, cerr
		}
		if !ok {
			break
		}
		retries++
	}
	return nil, a.gaveUp(last, false)
}

// sending is called by the provider with the request exactly as it is about to go out; key names its item list,
// points the items sent with a prompt-cache breakpoint on their last block (Claude).
func (a *Agent) sending(body M, key string, points []int, raw []byte) {
	a.req = a.trace.Request(body, key, a.Meta.Turn, points, raw)
}

func (a *Agent) outcome(ok bool, fields M) {
	if a.req >= 0 {
		a.trace.Response(a.req, ok, fields)
	}
}

func (a *Agent) account(resp M) {
	u := jx.Map(resp, "usage")
	inp := jx.Int(u["input_tokens"])
	cached := jx.Int(jx.Map(u, "input_tokens_details")["cached_tokens"])
	written := jx.Int(jx.Map(u, "input_tokens_details")["cache_write_tokens"])
	out := jx.Int(u["output_tokens"])
	reasoning := jx.Int(jx.Map(u, "output_tokens_details")["reasoning_tokens"])
	priced := jx.Text(orEmpty(a.Cfg["model"]))
	pr := jx.Map(a.Cfg, "pricing_per_token")
	if len(pr) == 0 {
		pr = Pricing[BaseModel(priced)]
	}
	if len(pr) == 0 {
		pr = CachedPricing(priced)
	}
	m := a.Meta
	cost, hasCost := 0.0, false
	if len(pr) > 0 {
		rate := pr
		above := jx.Int(pr["long_above"])
		if above == 0 {
			above = LongContextAbove
		}
		if long := jx.Map(pr, "long"); len(long) > 0 && inp > above {
			rate = long
		}
		f := func(k string) float64 { v, _ := jx.Float(rate[k]); return v }
		plainIn := inp - cached - written // input tokens neither read from nor written to the cache
		if plainIn < 0 {
			plainIn = 0
		}
		write := f("input")
		if _, ok := rate["cache_write"]; ok {
			write = f("cache_write")
		}
		cost = float64(plainIn)*f("input") + float64(cached)*f("cached_input") + float64(written)*write +
			float64(out)*f("output")
		hasCost = true
	} else if c, ok := u["cost_usd"].(float64); ok {
		cost, hasCost = c, true
	} else {
		m.CostKnown = false
	}
	m.ModelCalls++
	m.InputTokens += inp
	m.CachedTokens += cached
	m.CacheWriteTokens += written
	m.OutputTokens += out
	m.ReasoningTokens += reasoning
	m.CostUSD = math.Round((m.CostUSD+cost)*1e6) / 1e6
	m.LastContextTokens = inp
	a.contextEst = -1
	lat, _ := jx.Float(resp["_latency_s"])
	m.ModelLatencyS = math.Round((m.ModelLatencyS+lat)*10) / 10
	rec := M{"request": nilIfNeg(a.req), "model": resp["model"], "request_model": priced, "status": resp["status"],
		"input_tokens": inp, "cached_tokens": cached, "cache_write_tokens": written, "output_tokens": out,
		"reasoning_tokens": reasoning, "cost_usd": nil, "latency_s": math.Round(lat*10) / 10,
		"incomplete": resp["incomplete_details"]}
	if hasCost {
		rec["cost_usd"] = math.Round(cost*1e6) / 1e6
	}
	if a.compacting {
		rec["purpose"] = "compaction"
	}
	a.Journal("model_call", rec)
}

func nilIfNeg(n int) any {
	if n < 0 {
		return nil
	}
	return n
}

func (a *Agent) compactionEvent(kind string, fields M) {
	a.Journal(kind, fields)
	a.observe(kind, fields)
}

var compactionDrop = []string{"tools", "tool_choice", "parallel_tool_calls", "messages", "input", "system",
	"instructions", "max_tokens", "max_completion_tokens", "max_output_tokens", "response_format", "text"}

// CompactContext replaces older history with a summary when the context is past the threshold (or force).
func (a *Agent) CompactContext(force bool) (bool, error) {
	opts := compactionOpts(a.Cfg)
	before := a.contextTokens()
	// Off, compaction is still a last resort at the window's edge: a turn that overflows is lost anyway, and a model
	// that keeps its own context short never gets there. The person's start point is for opting in.
	limitOpts := opts
	if !opts.Enabled {
		limitOpts.Threshold = 0
	}
	limit := compactionThreshold(a.Cfg, limitOpts)
	if !force && (limit == 0 || before <= limit) {
		return false, nil
	}
	prep := prepareCompaction(a.Items, opts.KeepRec)
	if prep == nil {
		return false, nil
	}
	if err := a.checkCancel(); err != nil {
		return false, err
	}
	original, originalCfg := a.Items, a.Cfg
	lastContext, contextEst := a.Meta.LastContextTokens, a.contextEst
	originalSHA := a.transcriptSHA
	reason := "fallback"
	if a.compactAsked {
		reason = "asked"
	} else if force {
		reason = "overflow"
	} else if opts.Enabled {
		reason = "threshold"
	}
	a.observe("compaction_start", M{"tokens_before": before, "reason": reason})
	summary, ferr := a.summarize(prep, originalCfg)
	a.compacting = false
	a.summaryReq = nil
	a.Meta.LastContextTokens, a.contextEst = lastContext, contextEst
	a.SaveMeta()
	if ferr != nil {
		if errors.Is(ferr, ErrCancelled) {
			return false, ferr
		}
		// Keep the error out of model context; the person's original history remains authoritative.
		msg := ferr.Error()
		var me *ModelError
		if errors.As(ferr, &me) {
			msg = a.FailureText(me)
		}
		a.compactionEvent("compaction_failed", M{"error": msg})
		return false, nil
	}
	if err := a.checkCancel(); err != nil {
		return false, err
	}
	replacement := append([]M{a.Provider.User([]M{{"type": "input_text",
		"text": compactionPrefix + summary + compactionSuffix}})}, prep.kept...)
	if summary == "" || estimate(replacement) >= estimate(original) {
		a.compactionEvent("compaction_failed", M{"error": "the summary would not reduce the context"})
		return false, nil
	}
	// A concurrent transcript edit must win over the summary of the old version.
	a.loadTranscriptIfEdited("before the call")
	if a.transcriptSHA != originalSHA {
		a.compactionEvent("compaction_failed", M{"error": "the transcript changed while summarizing; kept the edit"})
		return false, nil
	}
	archive := filepath.Join(a.OutDir, fmt.Sprintf("compaction-%04d-%s.json", a.Meta.Turn, hexUUID()[:8]))
	_, _ = fsx.WriteJSON(archive, M{"items": jx.Items(original)})
	a.trace.Edit(a.Meta.Turn, "compaction", original, replacement)
	a.Items = replacement
	a.RequestEnds = nil
	a.Meta.CompactionUsage = nil
	a.contextEst = a.contextTokens()
	a.editedPending = true
	a.SaveTranscript(true)
	a.SaveMeta()
	a.compactionEvent("compaction", M{"tokens_before": before, "estimated_tokens_after": a.contextEst,
		"old_items": len(original), "new_items": len(replacement), "archive": archive, "reason": reason,
		"fallback": !opts.Enabled && !a.compactAsked})
	return true, nil
}

// Compact summarizes the older history now, between turns, because the person asked for it (/compact).
func (a *Agent) Compact() (bool, error) {
	unlock, err := a.lockSession()
	if err != nil {
		return false, err
	}
	defer unlock()
	a.Sync()
	a.loadTranscriptIfEdited("between turns")
	a.compactAsked = true
	defer func() { a.compactAsked = false }()
	return a.CompactContext(true)
}

func (a *Agent) summarize(prep *prepared, originalCfg M) (string, error) {
	a.compacting = true
	type task struct {
		messages []M
		previous string
		split    bool
	}
	tasks := []task{{prep.history, prep.previous, false}}
	if len(prep.pre) > 0 {
		tasks = append(tasks, task{prep.pre, "", true})
	}
	var parts []string
	for _, t := range tasks {
		if len(t.messages) == 0 && t.previous == "" {
			continue
		}
		content := summaryPrompt(t.messages, a.Provider.Name(), t.previous, t.split)
		req := &CallInput{Prompt: compactionSystem, Tools: []M{},
			Items: []M{a.Provider.User([]M{{"type": "input_text", "text": content}})}, RequestEnds: &[]int{}}
		limit := jx.Int(originalCfg["max_output_tokens"])
		if limit == 0 {
			limit = 16384
		}
		if window := jx.Int(originalCfg["context_window"]); window > 0 {
			if c := window - estimate(req.Items) - estimate(req.Prompt) - 1024; c < limit {
				limit = c
			}
		}
		if limit < 256 {
			return "", errors.New("not enough context space to generate a summary")
		}
		extra := jx.Copy(jx.Map(originalCfg, "request_extra"))
		for _, k := range compactionDrop {
			delete(extra, k)
		}
		cfg := jx.Copy(originalCfg)
		cfg["max_output_tokens"] = float64(limit)
		cfg["mid_turn_steering"] = "off"
		cfg["parallel_tool_calls"] = true
		cfg["request_extra"] = extra
		req.Cfg = cfg
		a.summaryReq = req
		resp, err := a.callModel()
		if err != nil {
			return "", err
		}
		a.account(resp)
		_, calls, reply := a.Provider.Digest(resp, false)
		refusal := jx.Truthy(resp["refusal"]) || jx.Str(resp, "stop_reason") == "refusal"
		for _, item := range jx.Maps(resp["output"]) {
			for _, p := range jx.Maps(item["content"]) {
				refusal = refusal || jx.Str(p, "type") == "refusal"
			}
		}
		if jx.Str(resp, "status") != "completed" || len(calls) > 0 || trimmed(reply) == "" || refusal {
			return "", errors.New("the summary was empty, incomplete, refused, or contained tool calls")
		}
		head := ""
		if t.split {
			head = "## Current Task (Early Messages)\n"
		}
		parts = append(parts, head+trimmed(reply))
	}
	return strings.Join(parts, "\n\n"), nil
}

// ---- tools --------------------------------------------------------------------------------------------------- //

// OutPath is where call k of this turn writes its output.
func (a *Agent) OutPath(k int) string {
	return filepath.Join(a.OutDir, fmt.Sprintf("t%03d_c%d.txt", a.Meta.Turn, k))
}

const outputReadLimit = 4_000_000

func (a *Agent) toolBash(args M, k int) (string, error) {
	if gate := a.ToolsGate; gate != nil { // no command before the snapshot it could be undone to
		select {
		case <-gate:
		case <-a.turnContext().Done():
			return "", ErrCancelled
		}
	}
	cmd := jx.Str(args, "command")
	rawTimeout := args["timeout_s"]
	if rawTimeout == nil {
		rawTimeout = a.Cfg["bash_timeout_s"]
		if !jx.Truthy(rawTimeout) {
			rawTimeout = 120.0
		}
	}
	var timeout int
	switch v := rawTimeout.(type) {
	case float64:
		timeout = int(v)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return fmt.Sprintf("bash: timeout_s must be a number of seconds, got %s; the command was not run",
				clip(fsx.MustJSON(rawTimeout), 200)), nil
		}
		timeout = int(f)
	default:
		return fmt.Sprintf("bash: timeout_s must be a number of seconds, got %s; the command was not run",
			clip(fsx.MustJSON(rawTimeout), 200)), nil
	}
	if timeout < 1 || timeout > 86400 {
		return fmt.Sprintf("bash: timeout_s must be between 1 and 86400 seconds, got %d; the command was not run",
			timeout), nil
	}
	cwd := cfgStr(a.Cfg, "workdir", "/app")
	_ = os.MkdirAll(cwd, 0o755)
	outfile := a.OutPath(k)
	envMap := map[string]string{}
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i > 0 {
			envMap[kv[:i]] = kv[i+1:]
		}
	}
	envMap = FilterEnv(envMap, a.Cfg["shell_environment_policy"])
	envMap["FREEFLIGHT_SESSION"] = a.Root
	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	if a.PreBashHook != nil {
		if blocked := a.PreBashHook(cmd); blocked != "" {
			return "bash: blocked by hook: " + blocked, nil
		}
	}
	t1 := now()
	shell, err := exec.LookPath("bash")
	if err != nil {
		if shell, err = exec.LookPath("sh"); err != nil {
			shell = "bash"
		}
	}
	f, err := os.Create(outfile)
	if err != nil {
		return "", err
	}
	prefix := "$ " + cmd + "\n"
	_, _ = f.WriteString(prefix)
	c := exec.Command(shell, "-lc", cmd)
	c.Dir, c.Stdout, c.Stderr, c.Env = cwd, f, f, env
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		f.Close()
		return "", err
	}
	a.mu.Lock()
	a.proc = c.Process
	cancelled := a.ctx.Err() != nil
	a.mu.Unlock()
	kill := func() { _ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	if cancelled {
		kill()
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	killed := false
	timer := time.NewTimer(time.Duration(timeout) * time.Second)
	select {
	case <-done:
	case <-timer.C:
		killed = true
		kill()
		<-done
	}
	timer.Stop()
	f.Close()
	a.mu.Lock()
	a.proc = nil
	a.mu.Unlock()
	if err := a.checkCancel(); err != nil { // Cancel killed it: the turn ends, the output is not shown
		return "", err
	}
	rc := -1
	if c.ProcessState != nil {
		rc = c.ProcessState.ExitCode()
		if ws, ok := c.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			rc = -int(ws.Signal())
		}
	}
	dur := now() - t1
	if a.PostBashHook != nil {
		func() {
			defer func() { _ = recover() }()
			a.PostBashHook(cmd, rc, dur)
		}()
	}
	raw := readOutput(outfile)
	text := strings.ToValidUTF8(string(raw), "�")
	text = strings.TrimPrefix(text, prefix)
	a.Meta.BashCalls++
	a.Journal("tool_result", M{"tool": "bash", "exit_code": rc, "killed": killed,
		"duration_s": math.Round(dur*10) / 10, "chars": len([]rune(text)), "output": outfile})
	shown := truncateMiddle(text, cfgInt(a.Cfg, "tool_output_max_chars", 40000), outfile)
	tail := fmt.Sprintf("[exit %d, %.1fs]", rc, dur)
	if killed {
		tail = fmt.Sprintf("[killed after %ds timeout]", timeout)
	}
	if trimmed(shown) != "" {
		return strings.TrimRight(shown, "\n") + "\n" + tail, nil
	}
	return tail, nil
}

func cfgInt(cfg M, key string, def int) int {
	if n := jx.Int(cfg[key]); n > 0 {
		return n
	}
	return def
}

func readOutput(path string) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, _ := f.Stat()
	size := st.Size()
	if size <= outputReadLimit {
		raw, _ := io.ReadAll(f)
		return raw
	}
	head := make([]byte, 2_000_000)
	n, _ := io.ReadFull(f, head)
	out := append(head[:n:n], []byte(fmt.Sprintf("\n…[%d bytes omitted here; full output: %s]…\n",
		size-outputReadLimit, path))...)
	_, _ = f.Seek(size-2_000_000, io.SeekStart)
	rest, _ := io.ReadAll(f)
	return append(out, rest...)
}

// lockSession takes the advisory lock per session directory, so two processes cannot corrupt one session.
func (a *Agent) lockSession() (func(), error) {
	_ = os.MkdirAll(a.StateDir, 0o755)
	l, err := fsx.TryLock(filepath.Join(a.StateDir, "session.lock"))
	if err != nil {
		if errors.Is(err, fsx.ErrLocked) {
			return nil, &SessionBusy{Msg: fmt.Sprintf("session %s is already running in another Freeflight process",
				filepath.Base(a.Root))}
		}
		return nil, err
	}
	return l.Unlock, nil
}

// ---- loop ---------------------------------------------------------------------------------------------------- //

// StatusLine is the line the model sees after every turn.
func (a *Agent) StatusLine() string {
	m := a.Meta
	cost := ""
	if m.CostKnown {
		cost = fmt.Sprintf(" | $%.2f", m.CostUSD)
	}
	window := ""
	if w := jx.Int(a.Cfg["context_window"]); w > 0 {
		window = " / " + Commas(w)
	}
	return fmt.Sprintf("[harness] turn %d | context %s%s tokens | total in %s (cached %s) out %s%s | %.1f min elapsed",
		m.Turn, Commas(m.LastContextTokens), window, Commas(m.InputTokens), Commas(m.CachedTokens),
		Commas(m.OutputTokens), cost, (now()-m.T0)/60)
}

// Commas formats n with thousands separators, as Python's {:,} does.
func Commas(n int) string {
	s := strconv.Itoa(n)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// Finish records how a headless run ended.
func (a *Agent) Finish(status, summary string) {
	a.Meta.Status = status
	a.Meta.FinishSummary = summary
	_ = os.WriteFile(filepath.Join(a.LogDir, "result.md"), []byte(fmt.Sprintf("# %s\n\n%s\n", status, summary)), 0o644)
	a.Journal("finish", M{"status": status, "summary": clip(summary, 2000)})
	a.SaveTranscript(true)
	a.SaveMeta()
	cost := "cost unknown"
	if a.Meta.CostKnown {
		cost = fmt.Sprintf("$%.2f", a.Meta.CostUSD)
	}
	a.Log(fmt.Sprintf("finished: %s after %d turns, %s", status, a.Meta.Turn, cost))
}

// Start loads state, config and prompt. Returns whether an earlier run of this session was resumed.
func (a *Agent) Start() (bool, error) {
	resumed := a.LoadState()
	a.stateLoaded = true
	a.LoadConfig()
	p, err := GetProvider(jx.Str(a.Cfg, "provider"))
	if err != nil {
		return resumed, err
	}
	a.Provider = p
	a.LoadPrompt()
	a.Meta.SrcHash = "go-" + version.Version // the code running now
	if a.Meta.Version == "" {
		a.Meta.Version = version.Version
	}
	if resumed {
		a.RepairToolPairs()
	}
	return resumed, nil
}

// Run works headless on task.md until the model replies without a tool call or a stop condition is reached.
func (a *Agent) Run() (int, error) {
	unlock, err := a.lockSession()
	if err != nil {
		return 2, err
	}
	defer unlock()
	resumed, err := a.Start()
	if err != nil {
		return 1, err
	}
	if !resumed {
		task, err := os.ReadFile(filepath.Join(a.Root, "task.md"))
		if err != nil {
			task = []byte("No task given.")
		}
		a.Items = []M{a.Provider.User([]M{{"type": "input_text", "text": string(task)}})}
		a.SaveTranscript(true)
		a.Log(fmt.Sprintf("start: model=%v effort=%v api=%v", a.Cfg["model"], a.Cfg["reasoning_effort"],
			a.Cfg["api_base"]))
	} else {
		a.Log(fmt.Sprintf("resumed at turn %d (%d items)", a.Meta.Turn, len(a.Items)))
	}
	status, summary, err := a.RunTurn(false)
	if err != nil {
		return 1, err
	}
	a.Finish(status, summary)
	if status == "error" || status == "stopped_usage_limit" {
		return 1, nil
	}
	return 0, nil
}

// AddUserContext adds, between turns, something the person shares without asking for a turn (e.g. `!command`).
func (a *Agent) AddUserContext(text string) error {
	// Unlocked, this save could land inside another process's turn and replace what that turn had written.
	unlock, err := a.lockSession()
	if err != nil {
		return err
	}
	defer unlock()
	a.Sync()
	a.loadTranscriptIfEdited("between turns")
	a.Items = append(a.Items, a.Provider.User([]M{{"type": "input_text", "text": text}}))
	a.Journal("user", M{"text": text, "context_only": true})
	a.SaveTranscript(true)
	return nil
}

// Submit adds the person's message (and any images) and runs one turn. Returns (status, summary or reply). A turn
// the person stops is tidied here (Interrupted) before ErrCancelled goes on to the caller.
func (a *Agent) Submit(text string, images []M) (string, string, error) {
	unlock, err := a.lockSession()
	if err != nil {
		return "", "", err
	}
	defer unlock()
	a.Sync() // first, so that a stop before the turn began tidies the session as it is
	status, summary, err := a.submitLocked(text, images)
	if errors.Is(err, ErrCancelled) {
		// Saved while the lock is still held: once it is free another process may start a turn.
		a.Interrupted()
		return "", "", err
	}
	if err != nil {
		return "", "", err
	}
	if status == "replied" || status == "done" {
		a.Meta.Status, a.Meta.FinishSummary = "idle", ""
	} else {
		a.Meta.Status, a.Meta.FinishSummary = status, summary
	}
	if status == "error" {
		a.Journal("turn_end", M{"status": status, "summary": summary})
	}
	a.SaveMeta()
	return status, summary, nil
}

func (a *Agent) submitLocked(text string, images []M) (string, string, error) {
	if err := a.checkCancel(); err != nil {
		return "", "", err
	}
	a.loadTranscriptIfEdited("between turns") // e.g. edited by the person with /context
	a.flushNotes()
	parts := append([]M{{"type": "input_text", "text": text}}, images...)
	a.Items = append(a.Items, a.Provider.User(parts))
	a.Journal("user", M{"text": text, "images": len(images)})
	a.Meta.Status = "running"
	a.SaveTranscript(true)
	return a.RunTurn(true)
}

// Interrupted: the person stopped the turn. Tool calls left without a result are closed so the transcript stays
// valid. Submit calls it itself, under the session lock; call it only for a turn that did not go through it.
func (a *Agent) Interrupted() {
	for _, id := range a.Provider.OpenCalls(a.Items) {
		a.Items = append(a.Items, a.Provider.ToolResult(id, "[interrupted by the user before this finished]"))
	}
	a.Notes = append(a.Notes, "[harness] the user interrupted your previous turn.")
	a.Journal("interrupt", nil)
	a.Meta.Status = "idle"
	a.ResetCancel()
	a.SaveTranscript(true)
	a.SaveMeta()
}

var (
	effortErr      = regexp.MustCompile(`(?i)\beffort\b|\breasoning_effort\b`)
	imageWords     = regexp.MustCompile(`(?i)\b(?:image|vision|multimodal)\b`)
	reasoningWords = regexp.MustCompile(`(?i)reasoning|encrypted|thinking|signature|thought`)
	contextFullErr = regexp.MustCompile(`(?i)context (length|window)|maximum context|prompt is too long|` +
		`input token count.*exceeds|exceeded the model's context size`)
)

func (a *Agent) contextFull() (string, string) {
	window := ""
	if w := jx.Int(a.Cfg["context_window"]); w > 0 {
		window = " of " + Commas(w)
	}
	return "context_full", fmt.Sprintf("the context no longer fits the model's window%s tokens (last request: %s "+
		"tokens before this turn)", window, Commas(a.Meta.LastContextTokens))
}

// RunTurn calls the model and runs its tools until the turn ends; returns (status, summary). A turn ends when the
// model replies without a tool call (summary = the reply; status "done" headless, "replied" interactive) or a stop
// condition is reached.
func (a *Agent) RunTurn(interactive bool) (string, string, error) {
	// Keep session-wide turn numbers while giving each run its own loop budget.
	startTurn := a.Meta.Turn
	emptyReplies := 0
	var progress *reminder
	if a.Cfg["progress_updates"] == true {
		progress = newReminder(nil)
	}
	overflowCompacted := false
	maxTurns := jx.Int(a.Cfg["max_turns"])
	if maxTurns <= 0 {
		maxTurns = math.MaxInt32
	}
	costCap, hasCap := a.Cfg["max_cost_usd"].(float64)
	hasCap = hasCap && costCap != 0
	for {
		m := a.Meta
		if m.Turn-startTurn >= maxTurns {
			return "stopped_max_turns", fmt.Sprintf("max_turns=%s reached", jx.Text(a.Cfg["max_turns"])), nil
		}
		if hasCap && m.CostUSD >= costCap {
			return "stopped_max_cost", fmt.Sprintf("max_cost_usd=%s reached", jx.Text(a.Cfg["max_cost_usd"])), nil
		}
		if err := a.checkCancel(); err != nil {
			return "", "", err
		}
		a.loadTranscriptIfEdited("before the call")
		a.flushNotes()
		for _, q := range a.TakePending() {
			a.Items = append(a.Items, a.Provider.User(append([]M{{"type": "input_text", "text": q.text}}, q.images...)))
			a.Journal("user", M{"text": q.text, "queued": true, "images": len(q.images)})
			a.observe("delivered", M{"text": q.text, "images": jx.Items(q.images)})
		}
		m.Turn++
		if !overflowCompacted {
			if _, err := a.CompactContext(false); err != nil {
				return "", "", err
			}
		}
		if hasCap && m.CostUSD >= costCap {
			return "stopped_max_cost", fmt.Sprintf("max_cost_usd=%s reached", jx.Text(a.Cfg["max_cost_usd"])), nil
		}
		if progress != nil {
			if note := progress.note(); note != "" {
				a.AppendNote(note)
				a.Journal("progress_reminder", M{"count": progress.sent})
				a.SaveTranscript(true)
			}
		}
		a.observe("model_call", M{"turn": m.Turn})
		var checkpoint M
		if compactionOpts(a.Cfg).Enabled {
			checkpoint = a.usageCheckpoint()
		}
		resp, err := a.callModel()
		if err != nil {
			if errors.Is(err, ErrCancelled) {
				return "", "", err
			}
			if auth.IsNeedLogin(err) {
				return "error", err.Error(), nil
			}
			var me *ModelError
			if !errors.As(err, &me) {
				return "", "", err
			}
			status, summary, retry, err := a.recover(me, &overflowCompacted)
			if err != nil {
				return "", "", err
			}
			if retry {
				continue
			}
			return status, summary, nil
		}
		a.editedPending = false // the API accepted what we sent
		if steered := jx.List(resp, "_steered"); len(steered) > 0 {
			var texts []string
			for _, s := range steered {
				texts = append(texts, jx.Text(s))
			}
			a.Steered(texts)
		}
		a.account(resp)
		overflowCompacted = false
		if checkpoint != nil {
			checkpoint["tokens"] = m.LastContextTokens
			m.CompactionUsage = checkpoint
		}
		if refused := a.handleRefusal(resp); refused != "" {
			a.SaveTranscript(true)
			a.SaveMeta()
			return "stopped_refusal", refused, nil
		}
		newItems, calls, reply := a.Provider.Digest(resp, cfgBool(a.Cfg, "keep_reasoning_items", true))
		incomplete := jx.Str(resp, "status") == "incomplete"
		if len(calls) == 0 && trimmed(reply) == "" && !incomplete {
			// A completed request can still contain no answer. Retry without adding empty assistant turns or extra
			// harness notes to the context; the trace and usage keep every attempt.
			emptyReplies++
			for _, it := range newItems {
				if jx.Str(it, "role") == "user" {
					a.Items = append(a.Items, it)
				}
			}
			a.SaveTranscript(true)
			a.SaveMeta()
			if emptyReplies >= 3 {
				return "error", "the model returned no assistant text or tool calls in 3 consecutive responses; " +
					"no final answer was received", nil
			}
			a.Log(fmt.Sprintf("model returned no assistant text or tool calls; retrying in %ss (%d/2)",
				gnum(retryDelayS), emptyReplies))
			a.observe("retry", M{"reason": "the model sent an empty reply", "status": nil, "wait_s": retryDelayS,
				"attempt": emptyReplies, "max_retries": 2, "layer": "empty"})
			if err := a.sleep(retryDelayS); err != nil {
				return "", "", err
			}
			continue
		}
		emptyReplies = 0
		if progress != nil {
			progress.observe(reply)
		}
		a.Items = append(a.Items, newItems...)
		if incomplete {
			a.Notes = append(a.Notes, "[harness] the model response was cut off: "+pyJSON(resp["incomplete_details"]))
		}
		if reply != "" {
			a.Journal("assistant", M{"text": reply})
		}
		if t := resp["input_transformations"]; jx.Truthy(t) { // Anthropic: thinking blocks the API dropped
			a.Journal("input_transformations", M{"entries": t})
		}
		for k, call := range calls {
			if err := a.runCall(k+1, call); err != nil {
				return "", "", err
			}
		}
		a.loadTranscriptIfEdited("mid-turn") // edited through bash during this turn: keep the edit
		a.flushNotes()                       // so transcript.json is exactly what the next call sends
		if cfgBool(a.Cfg, "status_line", true) {
			a.AppendNote(a.StatusLine())
		}
		a.SaveTranscript(true)
		a.SaveMeta()
		a.Log(a.StatusLine()[10:] + fmt.Sprintf(" | %d tool calls | %d items", len(calls), len(a.Items)))
		// A reply cut off by the output limit is not the model's decision to stop: it gets another call.
		if len(calls) == 0 && !incomplete {
			if interactive {
				return "replied", reply, nil
			}
			return "done", reply, nil
		}
	}
}

func (a *Agent) runCall(k int, call Call) error {
	if err := a.checkCancel(); err != nil {
		return err
	}
	name := call.Name
	args := M{}
	var result string
	raw := call.Arguments
	if raw == "" {
		raw = "{}"
	}
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		result = fmt.Sprintf("%s: arguments are not valid JSON (%v)", name, err)
	} else {
		if m, ok := parsed.(map[string]any); ok {
			args = m
		}
		result = call.Invalid
		if result == "" {
			result = invalidArguments(name, parsed)
		}
	}
	a.Meta.ToolCalls++
	a.Journal("tool_call", M{"tool": name, "args": fsx.MustJSON(args)}) // whole: replay and traces need it
	var output any
	if name == "bash" && result == "" {
		output = a.OutPath(k)
	}
	a.observe("tool_start", M{"name": name, "args": args, "output": output})
	if result == "" {
		if name == "bash" {
			r, err := a.toolBash(args, k)
			if errors.Is(err, ErrCancelled) {
				return err
			}
			if err != nil { // a tool error is the model's to see, not a crash
				r = fmt.Sprintf("%s: the tool call failed (%T: %v)", name, err, err)
				a.Journal("tool_error", M{"tool": name, "error": clip(r, 3000)})
			}
			result = r
		} else {
			result = "unknown tool " + name
		}
	}
	a.Items = append(a.Items, a.Provider.ToolResult(call.CallID, result))
	a.observe("tool_end", M{"name": name, "args": args, "result": result})
	return nil
}

// recover decides what a failed model call means for the turn: retry after a repair, or end it.
func (a *Agent) recover(e *ModelError, overflowCompacted *bool) (string, string, bool, error) {
	// An effort validation error cannot be repaired by rewriting the conversation or dropping thinking.
	if e.Status == 400 && effortErr.MatchString(e.Body) {
		return "error", a.FailureText(e), false, nil
	}
	if overflow(e) {
		if !*overflowCompacted {
			ok, err := a.CompactContext(true)
			if err != nil {
				return "", "", false, err
			}
			if ok {
				*overflowCompacted = true
				return "", "", true, nil
			}
		}
		s, t := a.contextFull()
		return s, t, false, nil
	}
	lastGood := filepath.Join(a.StateDir, "transcript.last_good.json")
	if a.editedPending && e.RejectsTranscriptEdit() {
		if raw, err := os.ReadFile(lastGood); err == nil {
			if items, err := parseItems(raw); err == nil {
				a.Items = items
				reason := "stream validation"
				if e.Status == 400 || e.Status == 422 {
					reason = fmt.Sprintf("HTTP %d", e.Status)
				}
				a.AppendNote(fmt.Sprintf("[harness] the API rejected your edited transcript (%s); the last accepted "+
					"transcript was restored. Error: %s", reason, clip(e.Body, 1500)))
				a.Journal("transcript_revert", M{"error": clip(e.Body, 1500)})
				a.editedPending = false
				a.SaveTranscript(true)
				a.SaveMeta()
				return "", "", true, nil
			}
		}
	}
	if e.Status == 400 && Unpaired.MatchString(e.Body) && a.RepairToolPairs() > 0 {
		return "", "", true, nil
	}
	imageRejected := ((e.Status == 400 || e.Status == 422) && (imageWords.MatchString(e.Body) ||
		imageInputError(e.Body))) || (e.Status == 200 && imageInputError(e.Body))
	if imageRejected && a.Provider.StripImages(a.Items) > 0 {
		// A rejected image part poisons every later request, including crash resumes: drop the attachments and
		// keep going rather than losing the run.
		if e.Status == 400 || e.Status == 422 {
			a.AppendNote(fmt.Sprintf("[harness] the API rejected an attached image (HTTP %d), so every image "+
				"attached so far was removed from your transcript. Inspect such files with bash before viewing "+
				"them. Error: %s", e.Status, clip(e.Body, 1000)))
		}
		a.Journal("image_strip", M{"error": clip(e.Body, 1000)})
		a.SaveTranscript(true)
		a.SaveMeta()
		return "", "", true, nil
	}
	if e.Status == 400 && reasoningWords.MatchString(e.Body) {
		// Encrypted reasoning only verifies for the model that produced it, e.g. after /model.
		if items, n := a.Provider.StripReasoning(a.Items); n > 0 {
			a.Items = items
			a.AppendNote("[harness] the API rejected earlier reasoning items (HTTP 400), so they were removed from " +
				"your transcript. Error: " + clip(e.Body, 1000))
			a.Journal("reasoning_strip", M{"error": clip(e.Body, 1000)})
			a.SaveTranscript(true)
			a.SaveMeta()
			return "", "", true, nil
		}
	}
	if e.Code == UsageLimitCode {
		return "stopped_usage_limit", "Usage limit reached on your ChatGPT plan (or on Freeflight's share of it). " +
			"Manage usage: " + auth.UsageURL, false, nil
	}
	if e.Code == "context_length_exceeded" || contextFullErr.MatchString(e.Body) {
		s, t := a.contextFull()
		return s, t, false, nil
	}
	return "error", a.FailureText(e), false, nil
}

// Crash records a run that ended in a panic or an unexpected error.
func (a *Agent) Crash(detail string) {
	a.Log("crash:\n" + detail)
	a.Meta.Status = "error"
	a.Meta.Crashes++
	a.Meta.FinishSummary = "harness process crashed; see .state/last_error.txt"
	if a.stateLoaded {
		a.SaveTranscript(false)
		a.SaveMeta()
	}
	_ = os.WriteFile(filepath.Join(a.StateDir, "last_error.txt"), []byte(detail), 0o644)
}

// ContextEstimate is the context size to show: the estimate after an edit, else the last request's.
func (a *Agent) ContextEstimate() int {
	if a.contextEst >= 0 {
		return a.contextEst
	}
	return a.Meta.LastContextTokens
}

// Trace is the session's call trace.
func (a *Agent) Trace() *Trace { return a.trace }

// TranscriptSHA is the hash of the transcript.json this agent last wrote or read.
func (a *Agent) TranscriptSHA() string { return a.transcriptSHA }

// OneShot sends one user message in a fresh context and returns the reply; ok is false when the call failed or the
// model called a tool. For small side calls (a session's title): nothing is kept.
func (a *Agent) OneShot(text string) (string, bool) {
	a.Items = []M{a.Provider.User([]M{{"type": "input_text", "text": text}})}
	resp, err := a.callModel()
	if err != nil {
		return "", false
	}
	_, calls, reply := a.Provider.Digest(resp, false)
	return reply, len(calls) == 0
}
