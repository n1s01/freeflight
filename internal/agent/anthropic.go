package agent

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/opencode"
)

// Claude: adaptive thinking (thinking blocks are kept with their signatures, and an edited transcript keeps them as it
// keeps reasoning items on GPT), the model's maximum output, harness notes as mid-conversation system messages, and
// prompt-cache breakpoints where the last requests ended. A response that a safety classifier stops ends the turn
// (Agent.handleRefusal); it is never retried on another model.
const (
	maxTokens        = 128000 // max_output_tokens null = the model's maximum
	cacheBreakpoints = 4      // the API's limit per request, the top-level automatic breakpoint included
)

// Models that take mid-conversation system messages; the others get harness notes as user text.
var systemMessages = []string{"claude-opus-5-5", "claude-opus-5", "claude-opus-4-8", "claude-sonnet-5-5",
	"claude-haiku-5-5", "claude-fable-5-2", "claude-fable-5-1", "claude-fable-5", "claude-mythos"}
var noAdaptiveThinking = []string{"claude-haiku-4-5", "claude-sonnet-4-5", "claude-opus-4-5", "claude-opus-4-1",
	"claude-opus-4-0", "claude-sonnet-4-0", "claude-3"}
var laterClaude = regexp.MustCompile(`^claude-(?:opus|sonnet|haiku|fable)-(?:[6-9]|\d{2,})`)

// ClaudeName is the Claude model name inside a gateway's (my-gateway-claude-opus-5-5 -> claude-opus-5-5).
func ClaudeName(model string) string {
	if i := strings.Index(model, "claude-"); i >= 0 {
		return model[i:]
	}
	return model
}

func takesSystem(model string) bool {
	name := strings.ToLower(ClaudeName(model))
	return hasPrefixAny(name, systemMessages...) || laterClaude.MatchString(name)
}

type anthropicProvider struct{}

func (anthropicProvider) Name() string          { return Anthropic }
func (anthropicProvider) DefaultBase() string   { return "https://api.anthropic.com" }
func (anthropicProvider) DefaultKeyEnv() string { return "ANTHROPIC_API_KEY" }
func (anthropicProvider) ImagePart() string     { return "an image block" }

func (anthropicProvider) User(parts []M) M {
	content := []any{}
	for _, p := range parts {
		if jx.Str(p, "type") == "input_image" {
			if media, data, ok := dataURL(jx.Text(orEmpty(p["image_url"]))); ok {
				content = append(content, M{"type": "image", "source": M{"type": "base64", "media_type": media,
					"data": data}})
				continue
			}
		}
		content = append(content, M{"type": "text", "text": jx.Str(p, "text")})
	}
	return M{"role": "user", "content": content}
}

// Note is a text block after the tool results, earlier copies left in place: append-only, so later thinking stays
// valid.
func (anthropicProvider) Note(text string) M {
	return M{"role": "user", "content": []any{M{"type": "text", "text": text}}}
}

// AddNote: a mid-conversation system message where the model takes one, only after a user message (one right after
// a system message is merged into it). Anywhere else the note is user text.
func (p anthropicProvider) AddNote(items []M, model, text string) []M {
	var last M
	if len(items) > 0 {
		last = items[len(items)-1]
	}
	system := takesSystem(model)
	if s, ok := last["content"].(string); system && jx.Str(last, "role") == "system" && ok {
		last["content"] = s + "\n" + text
		return items
	}
	if system && jx.Str(last, "role") == "user" {
		return append(items, M{"role": "system", "content": text})
	}
	return append(items, p.Note(text))
}

// PairCalls: missing results go in a user message right after their assistant message. On the wire it is joined
// with the results that follow (joinedResults), so the tool_result blocks come first, as they must.
func (p anthropicProvider) PairCalls(items []M, text string) ([]M, int) {
	missing := map[string]bool{}
	for _, c := range p.OpenCalls(items) {
		missing[c] = true
	}
	var out []M
	added := 0
	for _, it := range items {
		out = append(out, it)
		content, ok := it["content"].([]any)
		if jx.Str(it, "role") != "assistant" || !ok {
			continue
		}
		var blocks []any
		for _, b := range jx.Maps(content) {
			if jx.Str(b, "type") == "tool_use" && missing[jx.Str(b, "id")] {
				blocks = append(blocks, M{"type": "tool_result", "tool_use_id": b["id"], "content": text,
					"is_error": true})
			}
		}
		if len(blocks) > 0 {
			out = append(out, M{"role": "user", "content": blocks})
			added += len(blocks)
		}
	}
	return out, added
}

// cachePoints: messages that get an explicit prompt-cache breakpoint, where each of the last three requests ended.
// A read only finds an entry written at an earlier breakpoint within about 20 blocks; when the model edits its
// transcript near the end, a breakpoint where each earlier request ended leaves an entry from before the edit.
// Breakpoints already in the transcript count against the API's limit.
func cachePoints(ends []int, messages []M) []int {
	cacheable := func(m M) bool {
		c, ok := m["content"].([]any)
		role := jx.Str(m, "role")
		if (role != "user" && role != "assistant") || !ok || len(c) == 0 {
			return false
		}
		last, ok := c[len(c)-1].(map[string]any)
		if !ok {
			return false
		}
		kind := jx.Str(last, "type")
		_, cached := last["cache_control"]
		return kind != "thinking" && kind != "redacted_thinking" && !(kind == "text" && !jx.Truthy(last["text"])) &&
			!cached
	}
	used := 0
	for _, m := range messages {
		for _, b := range jx.Maps(m["content"]) {
			if _, ok := b["cache_control"]; ok {
				used++
			}
		}
	}
	uniq := map[int]bool{}
	var sorted []int
	for _, e := range ends {
		if !uniq[e] {
			uniq[e] = true
			sorted = append(sorted, e)
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(sorted)))
	var points []int
	have := map[int]bool{}
	for _, end := range sorted {
		if len(points) >= cacheBreakpoints-1-used {
			break
		}
		i := end - 1
		if len(messages)-2 < i {
			i = len(messages) - 2 // the final message has the automatic breakpoint
		}
		for i >= 0 && !cacheable(messages[i]) {
			i--
		}
		if i >= 0 && !have[i] {
			have[i] = true
			points = append(points, i)
		}
	}
	sort.Ints(points)
	return points
}

func (anthropicProvider) ToolResult(callID, output string) M {
	return M{"role": "user", "content": []any{M{"type": "tool_result", "tool_use_id": callID, "content": output}}}
}

func (anthropicProvider) Digest(resp M, keepReasoning bool) ([]M, []Call, string) {
	var blocks []any
	var text strings.Builder
	var calls []Call
	stop := jx.Str(resp, "stop_reason")
	cut := stop == "max_tokens" || stop == "refusal"
	for _, b := range jx.Maps(resp["output"]) {
		kind := jx.Str(b, "type")
		if !keepReasoning && (kind == "thinking" || kind == "redacted_thinking") {
			continue
		}
		clean := M{}
		for k, v := range b {
			if v != nil {
				clean[k] = v
			}
		}
		blocks = append(blocks, clean)
		if kind == "text" {
			text.WriteString(jx.Str(clean, "text"))
		}
		if kind == "tool_use" {
			c := Call{CallID: jx.Str(b, "id"), Name: jx.Str(b, "name"), Arguments: pyJSON(b["input"])}
			if cut {
				c.Invalid = "the response was cut off before this call was complete; it was not run"
			}
			calls = append(calls, c)
		}
	}
	if len(blocks) == 0 {
		return nil, calls, text.String()
	}
	return []M{{"role": "assistant", "content": blocks}}, calls, text.String()
}

func (anthropicProvider) OpenCalls(items []M) []string {
	answered := map[string]bool{}
	for _, i := range items {
		if jx.Str(i, "role") == "user" {
			for _, b := range jx.Maps(i["content"]) {
				if jx.Str(b, "type") == "tool_result" {
					answered[jx.Str(b, "tool_use_id")] = true
				}
			}
		}
	}
	var out []string
	for _, i := range items {
		if jx.Str(i, "role") == "assistant" {
			for _, b := range jx.Maps(i["content"]) {
				if jx.Str(b, "type") == "tool_use" && !answered[jx.Str(b, "id")] {
					out = append(out, jx.Str(b, "id"))
				}
			}
		}
	}
	return out
}

func (anthropicProvider) StripImages(items []M) int {
	removed := 0
	var clean func(content []any) []any
	clean = func(content []any) []any {
		out := make([]any, 0, len(content))
		for _, x := range content {
			b, ok := x.(map[string]any)
			switch {
			case ok && jx.Str(b, "type") == "image":
				removed++
				out = append(out, M{"type": "text", "text": imageRemoved})
			case ok && jx.Str(b, "type") == "tool_result":
				if sub, isList := b["content"].([]any); isList {
					c := jx.Copy(b)
					c["content"] = clean(sub)
					out = append(out, c)
				} else {
					out = append(out, x)
				}
			default:
				out = append(out, x)
			}
		}
		return out
	}
	for _, it := range items {
		if c, ok := it["content"].([]any); ok {
			it["content"] = clean(c)
		}
	}
	return removed
}

func (anthropicProvider) StripReasoning(items []M) ([]M, int) {
	removed := 0
	for _, it := range items {
		c, ok := it["content"].([]any)
		if jx.Str(it, "role") != "assistant" || !ok {
			continue
		}
		kept := make([]any, 0, len(c))
		for _, x := range c {
			if b, ok := x.(map[string]any); ok && (jx.Str(b, "type") == "thinking" ||
				jx.Str(b, "type") == "redacted_thinking") {
				removed++
				continue
			}
			kept = append(kept, x)
		}
		it["content"] = kept
	}
	return items, removed
}

// anthropicSendable is what of the transcript can go out. The API rejects a thinking block without its signature,
// redacted thinking without data, an empty text block and a message left with no content; any of them would fail
// every later request of the session.
func anthropicSendable(items []M) []M {
	ok := func(x any) bool {
		b, isMap := x.(map[string]any)
		if !isMap {
			return true
		}
		switch jx.Str(b, "type") {
		case "thinking":
			return jx.Truthy(b["signature"])
		case "redacted_thinking":
			return jx.Truthy(b["data"])
		case "text":
			return jx.Truthy(b["text"])
		}
		return true
	}
	var out []M
	for _, m := range items {
		if c, isList := m["content"].([]any); isList {
			kept := make([]any, 0, len(c))
			for _, b := range c {
				if ok(b) {
					kept = append(kept, b)
				}
			}
			if len(kept) == 0 {
				continue
			}
			if len(kept) != len(c) {
				m = jx.Copy(m)
				m["content"] = kept
			}
		} else if !jx.Truthy(m["content"]) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// joinedResults: consecutive user messages made only of tool results go out as one. An Anthropic-compatible
// endpoint that does not join them itself finds the later results of parallel calls missing and refuses every
// request of the session.
func joinedResults(messages []M) []M {
	results := func(m M) bool {
		c, ok := m["content"].([]any)
		if jx.Str(m, "role") != "user" || !ok || len(c) == 0 {
			return false
		}
		for _, x := range c {
			if b, ok := x.(map[string]any); !ok || jx.Str(b, "type") != "tool_result" {
				return false
			}
		}
		return true
	}
	var out []M
	for _, m := range messages {
		if len(out) > 0 && results(m) && results(out[len(out)-1]) {
			prev := jx.Copy(out[len(out)-1])
			joined := append(append([]any(nil), prev["content"].([]any)...), m["content"].([]any)...)
			prev["content"] = joined
			out[len(out)-1] = prev
		} else {
			out = append(out, m)
		}
	}
	return out
}

func anthropicTools(specs []M) []M {
	// Streamed requests: tool inputs (patches can be long) stream as generated; they are validated before running.
	out := make([]M, len(specs))
	for i, t := range specs {
		out[i] = M{"name": t["name"], "description": t["description"], "input_schema": t["parameters"],
			"eager_input_streaming": true}
	}
	return out
}

// validImageSource checks the source schema, not the payload: existing API-native images keep their bytes and URLs.
func validImageSource(src M) bool {
	if src == nil {
		return false
	}
	if jx.Str(src, "type") == "url" {
		return jx.Str(src, "url") != ""
	}
	switch jx.Str(src, "media_type") {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return jx.Str(src, "type") == "base64" && jx.Str(src, "data") != ""
	}
	return false
}

// materializeImages resolves local image blocks only on the wire, so a bad attachment cannot poison later turns.
func materializeImages(items []M, workdir string) []M {
	image := func(block M) any {
		if validImageSource(jx.Map(block, "source")) {
			return block
		}
		withCache := func(m M) M {
			if c, ok := block["cache_control"]; ok {
				m["cache_control"] = c
			}
			return m
		}
		unavailable := func(reason string) any {
			return withCache(M{"type": "text", "text": "[harness] image not sent: " + reason})
		}
		raw, _ := block["path"].(string)
		if raw == "" {
			return unavailable("missing or invalid source and no local image path.")
		}
		if strings.Contains(raw, "\x00") {
			return unavailable("local image path contains a NUL byte.")
		}
		path := raw
		if strings.HasPrefix(path, "~") {
			if home, err := os.UserHomeDir(); err == nil {
				path = home + path[1:]
			}
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(workdir, path)
		}
		// Pipes and devices can block a model call indefinitely; only regular files are attachments.
		if st, err := os.Stat(path); err != nil || !st.Mode().IsRegular() {
			return unavailable(fmt.Sprintf("%s does not exist or is not a regular file.", pyRepr(raw)))
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return unavailable(fmt.Sprintf("could not read %s: %v", pyRepr(raw), err))
		}
		mime := ImageMime(data)
		if mime == "" {
			return unavailable(fmt.Sprintf("%s is not a supported PNG, JPEG, GIF or WEBP image.", pyRepr(raw)))
		}
		return withCache(M{"type": "image", "source": M{"type": "base64", "media_type": mime,
			"data": base64.StdEncoding.EncodeToString(data)}})
	}
	var content func(blocks []any) []any
	content = func(blocks []any) []any {
		out := make([]any, len(blocks))
		for i, x := range blocks {
			b, ok := x.(map[string]any)
			switch {
			case ok && jx.Str(b, "type") == "image":
				out[i] = image(b)
			case ok && jx.Str(b, "type") == "tool_result":
				if sub, isList := b["content"].([]any); isList {
					c := jx.Copy(b)
					c["content"] = content(sub)
					out[i] = c
				} else {
					out[i] = x
				}
			default:
				out[i] = x
			}
		}
		return out
	}
	out := make([]M, len(items))
	for i, m := range items {
		if c, ok := m["content"].([]any); ok {
			n := jx.Copy(m)
			n["content"] = content(c)
			out[i] = n
		} else {
			out[i] = m
		}
	}
	return out
}

// pyRepr quotes a string the way Python's repr() does in the messages the model already knows.
func pyRepr(s string) string {
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) + "'"
}

func (p anthropicProvider) params(in *CallInput) M {
	cfg := in.Cfg
	model := jx.Text(orEmpty(cfg["model"]))
	old := hasPrefixAny(ClaudeName(model), noAdaptiveThinking...)
	maxTok := jx.Int(cfg["max_output_tokens"])
	if maxTok == 0 {
		maxTok = maxTokens
		if old {
			maxTok = 64000
		}
	}
	workdir := jx.Str(cfg, "workdir")
	if workdir == "" {
		workdir = "/app"
	}
	messages := materializeImages(joinedResults(anthropicSendable(in.Items)), workdir)
	system := takesSystem(model)
	// A system message must precede an assistant message or end the list. One that does not, and every one on a
	// model that takes none, goes as user text on the wire; the transcript keeps it as it is.
	for i, m := range messages {
		if jx.Str(m, "role") != "system" {
			continue
		}
		if system && (i+1 == len(messages) || jx.Str(messages[i+1], "role") == "assistant") {
			continue
		}
		c := jx.Copy(m)
		c["role"] = "user"
		messages[i] = c
	}
	params := M{"model": cfg["model"], "max_tokens": maxTok, "system": in.Prompt, "messages": jx.Items(messages),
		"tools": jx.Items(anthropicTools(in.Tools)), "cache_control": M{"type": "ephemeral"}}
	effort := jx.Str(cfg, "reasoning_effort")
	if effort == "" {
		effort = "medium"
	}
	switch {
	case jx.Str(cfg, "auth") == opencode.Auth && !strings.Contains(model, "claude-"):
		for _, e := range opencode.Efforts(model) {
			if e == effort {
				params["output_config"] = M{"effort": effort}
			}
		}
	case !old && (effort == "none" || effort == "off"): // Claude has no "none" effort: thinking is turned off
		params["thinking"] = M{"type": "disabled"}
	case !old:
		thinking := M{"type": "adaptive"}
		if jx.Truthy(cfg["reasoning_summary"]) {
			thinking["display"] = "summarized"
		}
		params["thinking"] = thinking
		params["output_config"] = M{"effort": effort}
	}
	if !cfgBool(cfg, "parallel_tool_calls", true) {
		params["tool_choice"] = M{"type": "auto", "disable_parallel_tool_use": true}
	}
	return params
}

func (p anthropicProvider) Send(a *Agent, in *CallInput, token, kind string) (M, error) {
	cfg := in.Cfg
	if token == "" {
		env := KeyEnv(cfg, p)
		need := `name the variable that holds the key for this address ("api_key_env")`
		if env != "" {
			need = "set " + env
		}
		return nil, &HTTPStatusError{Status: 401, Body: fsx.MustJSON(M{"error": M{"type": "authentication_error",
			"message": need}})}
	}
	base := jx.Str(cfg, "api_base")
	if base == "" {
		base = p.DefaultBase()
	}
	headers := map[string]string{"Content-Type": "application/json", "anthropic-version": "2023-06-01",
		"Accept": "text/event-stream"}
	if oc := opencodeHeaders(a, cfg); len(oc) > 0 {
		// OpenCode Go's session headers; with them the key goes as a bearer token, as that service asks.
		for k, v := range oc {
			headers[k] = v
		}
		headers["Authorization"] = "Bearer " + token
	} else {
		headers["x-api-key"] = token
	}
	params := p.params(in)
	messages := jx.Maps(params["messages"])
	var ends []int
	if in.RequestEnds != nil {
		ends = *in.RequestEnds
	}
	points := cachePoints(ends, messages)
	params["stream"] = true
	wire := params
	if len(points) > 0 {
		wire = jx.Copy(params)
		wire["messages"] = jx.Items(MarkCachePoints(messages, points))
	}
	raw := marshalBody(wire)
	a.sending(params, "messages", points, raw)
	u := strings.TrimRight(base, "/") + "/v1/messages?beta=true"
	out, err := a.post(cfg, u, headers, raw, true, func(next lineSource) (M, error) {
		return a.readAnthropicStream(next)
	})
	if err != nil {
		return nil, err
	}
	data, ok := out.(map[string]any)
	if !ok || data["content"] == nil && data["stop_reason"] == nil {
		return nil, &StreamInterrupted{Msg: "the stream ended before message_stop (no stop_reason)"}
	}
	if !jx.Truthy(data["stop_reason"]) {
		// A stream cut before message_delta/message_stop yields a message with no stop reason, often a thinking
		// block without its signature. It is not a reply; retry rather than keep it.
		if a.cancelled() {
			return nil, ErrCancelled
		}
		return nil, &StreamInterrupted{Msg: "the stream ended before message_stop (no stop_reason)"}
	}
	if in.RequestEnds != nil {
		e := append(append([]int(nil), *in.RequestEnds...), len(messages))
		if len(e) > 3 {
			e = e[len(e)-3:]
		}
		*in.RequestEnds = e
	}
	return anthropicResult(data), nil
}

func anthropicResult(data M) M {
	u := jx.Map(data, "usage")
	read, written := jx.Int(u["cache_read_input_tokens"]), jx.Int(u["cache_creation_input_tokens"])
	stop := jx.Str(data, "stop_reason")
	details := M{"reason": stop}
	if jx.Truthy(data["stop_details"]) {
		details["stop_details"] = data["stop_details"]
	}
	status := "completed"
	if stop == "max_tokens" || stop == "model_context_window_exceeded" {
		status = "incomplete"
	}
	var incomplete, refusal any
	if stop == "max_tokens" || stop == "refusal" || stop == "model_context_window_exceeded" {
		incomplete = details
	}
	if stop == "refusal" {
		refusal = M{"type": "refusal"}
		if jx.Truthy(data["stop_details"]) {
			refusal = data["stop_details"]
		}
	}
	content := data["content"]
	if content == nil {
		content = []any{}
	}
	return M{"output": content, "model": data["model"], "stop_reason": stop, "status": status,
		"incomplete_details": incomplete, "refusal": refusal, "input_transformations": data["input_transformations"],
		"usage": M{"input_tokens": jx.Int(u["input_tokens"]) + read + written,
			"input_tokens_details":  M{"cached_tokens": read, "cache_write_tokens": written},
			"output_tokens":         jx.Int(u["output_tokens"]),
			"output_tokens_details": M{"reasoning_tokens": 0}}}
}

// readAnthropicStream assembles the Messages stream into the final message (what the SDK's get_final_message
// does) and passes events on in the Responses event names the display understands.
func (a *Agent) readAnthropicStream(next lineSource) (M, error) {
	msg := M{}
	var blocks []M
	partial := map[int]*strings.Builder{}
	kinds := map[int]string{}
	err := iterSSE(next, func(event, data string) error {
		var ev M
		if json.Unmarshal([]byte(data), &ev) != nil {
			return nil
		}
		t := jx.Str(ev, "type")
		if t == "" {
			t = event
		}
		idx := jx.Int(ev["index"])
		switch t {
		case "message_start":
			msg = jx.Copy(jx.Map(ev, "message"))
		case "content_block_start":
			b := jx.Copy(jx.Map(ev, "content_block"))
			for len(blocks) <= idx {
				blocks = append(blocks, nil)
			}
			blocks[idx] = b
			kinds[idx] = jx.Str(b, "type")
			if kinds[idx] == "thinking" {
				return a.onStream("response.reasoning_summary_part.added", M{})
			}
		case "content_block_delta":
			if idx >= len(blocks) || blocks[idx] == nil {
				return nil
			}
			b, d := blocks[idx], jx.Map(ev, "delta")
			switch jx.Str(d, "type") {
			case "text_delta":
				b["text"] = jx.Str(b, "text") + jx.Str(d, "text")
				return a.onStream("response.output_text.delta", M{"delta": jx.Str(d, "text")})
			case "thinking_delta":
				b["thinking"] = jx.Str(b, "thinking") + jx.Str(d, "thinking")
				return a.onStream("response.reasoning_summary_text.delta", M{"delta": jx.Str(d, "thinking")})
			case "signature_delta":
				b["signature"] = jx.Str(b, "signature") + jx.Str(d, "signature")
			case "input_json_delta":
				if partial[idx] == nil {
					partial[idx] = &strings.Builder{}
				}
				partial[idx].WriteString(jx.Str(d, "partial_json"))
			case "citations_delta":
				b["citations"] = append(jx.List(b, "citations"), d["citation"])
			}
			if a.cancelled() {
				return ErrCancelled
			}
		case "content_block_stop":
			if idx < len(blocks) && blocks[idx] != nil && partial[idx] != nil {
				var input any
				if s := partial[idx].String(); s == "" {
					input = M{}
				} else if json.Unmarshal([]byte(s), &input) != nil {
					input = s // shown to the model as invalid arguments rather than silently emptied
				}
				blocks[idx]["input"] = input
			}
			if kinds[idx] == "thinking" {
				return a.onStream("response.reasoning_summary_part.done", M{})
			}
			return a.onStream("response.output_item.done", M{})
		case "message_delta":
			for k, v := range jx.Map(ev, "delta") {
				msg[k] = v
			}
			if u := jx.Map(ev, "usage"); u != nil {
				mu := jx.Copy(jx.Map(msg, "usage"))
				for k, v := range u {
					if v != nil {
						mu[k] = v
					}
				}
				msg["usage"] = mu
			}
		case "message_stop":
			if err := a.onStream("response.completed", M{}); err != nil {
				return err
			}
			return errStop
		case "error":
			e := jx.Map(ev, "error")
			return newStreamFailure(jx.Str(e, "type"), fsx.MustJSON(M{"error": e}))
		default:
			if a.cancelled() {
				return ErrCancelled
			}
		}
		return nil
	})
	if err != nil && err != errStop {
		return nil, err
	}
	content := []any{}
	for _, b := range blocks {
		if b != nil {
			content = append(content, b)
		}
	}
	msg["content"] = content
	return msg, nil
}
