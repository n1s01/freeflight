package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/opencode"
)

// chatProvider is OpenAI-compatible Chat Completions (OpenRouter, Gemini, DeepSeek, Kimi, Qwen, vLLM, Ollama,
// OpenCode Go...). The transcript is the `messages` list without the system message, which comes from prompt.md.
type chatProvider struct{}

func (chatProvider) Name() string          { return Chat }
func (chatProvider) DefaultBase() string   { return "" } // no default: set api_base for the service you use
func (chatProvider) DefaultKeyEnv() string { return "OPENAI_API_KEY" }
func (chatProvider) ImagePart() string     { return "an image_url part" }

func (chatProvider) User(parts []M) M {
	allText := true
	for _, p := range parts {
		allText = allText && jx.Str(p, "type") == "input_text"
	}
	if allText {
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(jx.Str(p, "text"))
		}
		return M{"role": "user", "content": b.String()}
	}
	content := []any{}
	for _, p := range parts {
		if jx.Str(p, "type") == "input_image" {
			content = append(content, M{"type": "image_url", "image_url": M{"url": p["image_url"]}})
		} else {
			content = append(content, M{"type": "text", "text": jx.Str(p, "text")})
		}
	}
	return M{"role": "user", "content": content}
}

func (chatProvider) Note(text string) M { return M{"role": "user", "content": text} }

func (p chatProvider) AddNote(items []M, _ string, text string) []M {
	return append(items, p.Note(text))
}

func (chatProvider) ToolResult(callID, output string) M {
	return M{"role": "tool", "tool_call_id": callID, "content": output}
}

// PairCalls: missing tool messages go right after their assistant message, which must be followed by them.
func (p chatProvider) PairCalls(items []M, text string) ([]M, int) {
	missing := map[string]bool{}
	for _, c := range p.OpenCalls(items) {
		missing[c] = true
	}
	var out []M
	added := 0
	for _, it := range items {
		out = append(out, it)
		if jx.Str(it, "role") != "assistant" {
			continue
		}
		for _, c := range jx.Maps(it["tool_calls"]) {
			if id := jx.Str(c, "id"); missing[id] {
				out = append(out, M{"role": "tool", "tool_call_id": id, "content": text})
				added++
			}
		}
	}
	return out, added
}

func (chatProvider) Digest(resp M, keepReasoning bool) ([]M, []Call, string) {
	msg := jx.Copy(jx.Map(resp, "output"))
	if len(msg) == 0 {
		msg = M{"role": "assistant", "content": ""}
	}
	if !keepReasoning {
		for _, k := range []string{"reasoning_content", "reasoning", "reasoning_details"} {
			delete(msg, k)
		}
	}
	var calls []Call
	for _, c := range jx.Maps(msg["tool_calls"]) {
		fn := jx.Map(c, "function")
		args := jx.Str(fn, "arguments")
		if args == "" {
			args = "{}"
		}
		calls = append(calls, Call{CallID: jx.Str(c, "id"), Name: jx.Str(fn, "name"), Arguments: args})
	}
	return []M{msg}, calls, replyText(msg["content"])
}

func (chatProvider) OpenCalls(items []M) []string {
	answered := map[string]bool{}
	for _, i := range items {
		if jx.Str(i, "role") == "tool" {
			answered[jx.Str(i, "tool_call_id")] = true
		}
	}
	var out []string
	for _, i := range items {
		if jx.Str(i, "role") != "assistant" {
			continue
		}
		for _, c := range jx.Maps(i["tool_calls"]) {
			if !answered[jx.Str(c, "id")] {
				out = append(out, jx.Str(c, "id"))
			}
		}
	}
	return out
}

func (chatProvider) StripImages(items []M) int {
	removed := 0
	for _, it := range items {
		content, ok := it["content"].([]any)
		if !ok {
			continue
		}
		kept := make([]any, 0, len(content))
		for _, part := range content {
			if m, ok := part.(map[string]any); ok && imageTypes[jx.Str(m, "type")] {
				removed++
				kept = append(kept, M{"type": "text", "text": imageRemoved})
			} else {
				kept = append(kept, part)
			}
		}
		it["content"] = kept
	}
	return removed
}

func (chatProvider) StripReasoning(items []M) ([]M, int) {
	removed := 0
	for _, it := range items {
		for _, k := range []string{"reasoning_content", "reasoning", "reasoning_details"} {
			if _, ok := it[k]; ok {
				delete(it, k)
				removed++
			}
		}
	}
	return items, removed
}

func chatTools(specs []M) []M {
	out := make([]M, len(specs))
	for i, t := range specs {
		out[i] = M{"type": "function", "function": M{"name": t["name"], "description": t["description"],
			"parameters": t["parameters"]}}
	}
	return out
}

// normalizeChatParts repairs known content-part wrappers on send; the editable transcript keeps the original.
func normalizeChatParts(items []M) []M {
	part := func(block any) any {
		b, ok := block.(map[string]any)
		if !ok {
			return block
		}
		kind := jx.Str(b, "type")
		withCache := func(m M) M {
			if c, ok := b["cache_control"]; ok {
				m["cache_control"] = c
			}
			return m
		}
		if (kind == "input_text" || kind == "output_text") && b["text"] != nil {
			if t, ok := b["text"].(string); ok {
				return withCache(M{"type": "text", "text": t})
			}
		}
		if !imageTypes[kind] {
			return b
		}
		raw := b["image_url"]
		if kind == "image_url" {
			if u, ok := raw.(map[string]any); ok && jx.Str(u, "url") != "" {
				return b
			}
		}
		detail := b["detail"]
		if kind == "image" {
			src := jx.Map(b, "source")
			raw = nil
			if validImageSource(src) {
				if jx.Str(src, "type") == "url" {
					raw = src["url"]
				} else {
					raw = "data:" + jx.Str(src, "media_type") + ";base64," + jx.Str(src, "data")
				}
			}
		}
		// Models sometimes paste an entire image block into its own image_url field.
		for {
			m, ok := raw.(map[string]any)
			if !ok {
				break
			}
			if d, has := m["detail"]; has {
				detail = d
			}
			if u := jx.Str(m, "url"); u != "" {
				raw = u
				break
			}
			raw = m["image_url"]
		}
		if s, ok := raw.(string); ok && s != "" {
			url := M{"url": s}
			if d, ok := detail.(string); ok && (d == "auto" || d == "low" || d == "high") {
				url["detail"] = d
			}
			return withCache(M{"type": "image_url", "image_url": url})
		}
		return withCache(M{"type": "text", "text": "[harness] image not sent: missing or invalid image URL or source."})
	}
	out := make([]M, len(items))
	for i, m := range items {
		if content, ok := m["content"].([]any); ok {
			c := jx.Copy(m)
			nc := make([]any, len(content))
			for j, b := range content {
				nc[j] = part(b)
			}
			c["content"] = nc
			out[i] = c
		} else {
			out[i] = m
		}
	}
	return out
}

var interleavedHosts = []string{"deepseek.com", "moonshot.ai", "moonshot.cn", "kimi.ai", "kimi.com", "bigmodel.cn",
	"z.ai", "minimax.io", "minimax.cn", "minimaxi.com", "aliyuncs.com", "qwencloud.com"}
var interleavedRe = regexp.MustCompile(`(?i)^(?:deepseek-(?:reasoner|r\d|v3\.2|v[4-9]|flash)|kimi-k[2-9]|` +
	`glm-(?:4\.[5-9]|[5-9])|minimax-m[2-9]|qwen[3-9]|qwq)`)
var fillEmptyRe = regexp.MustCompile(`^(?:deepseek-(?:reasoner|r\d|v[4-9])|kimi-k[2-9]|glm-)`)
var mistralModels = []string{"mistral", "codestral", "devstral", "ministral", "pixtral"}

func hasSuffixAny(s string, suffixes ...string) bool {
	for _, x := range suffixes {
		if strings.HasSuffix(s, x) {
			return true
		}
	}
	return false
}

func hasPrefixAny(s string, prefixes ...string) bool {
	for _, x := range prefixes {
		if strings.HasPrefix(s, x) {
			return true
		}
	}
	return false
}

func chatTarget(apiBase, model string) (string, string, string) {
	raw := strings.ToLower(model)
	slug := raw
	if i := strings.LastIndex(slug, "/"); i >= 0 {
		slug = slug[i+1:]
	}
	slug = strings.SplitN(slug, "@", 2)[0]
	return hostOf(apiBase), raw, slug
}

// chatSendsReasoning is (send_reasoning, fill_empty_on_tool_calls). DeepSeek, Moonshot/Kimi, Z.ai/GLM, MiniMax and
// Qwen expect earlier reasoning_content back during tool-call turns; OpenRouter verifies reasoning_details. Generic
// compatible servers often reject unknown fields on assistant messages.
func chatSendsReasoning(setting any, host, slug string, items []M) (bool, bool) {
	interleaved := hasSuffixAny(host, interleavedHosts...) || interleavedRe.MatchString(slug)
	for _, i := range items {
		interleaved = interleaved || jx.Truthy(i["reasoning_details"])
	}
	fill := hasSuffixAny(host, "deepseek.com", "moonshot.ai", "moonshot.cn", "kimi.ai", "kimi.com", "bigmodel.cn",
		"z.ai") || fillEmptyRe.MatchString(slug)
	if on, set := settingOn(setting); set {
		if on {
			return true, fill
		}
		return false, false
	}
	return interleaved || strings.Contains(host, "openrouter.ai"), fill
}

var glmAlways = regexp.MustCompile(`^glm-(?:5\.[3-9]|[6-9])`)

// chatEffort uses the provider's field names without changing effort levels. request_extra overrides these fields.
func chatEffort(effort, host, slug string) M {
	if effort == "" {
		return M{}
	}
	off := effort == "none" || effort == "off"
	or := func(a, b string) string {
		if off {
			return a
		}
		return b
	}
	switch {
	case strings.Contains(host, "openrouter.ai"):
		return M{"reasoning": M{"effort": or("none", effort)}}
	case strings.HasSuffix(host, ".mistral.ai") && strings.HasPrefix(slug, "deepseek-v4"):
		return M{"reasoning_effort": or("none", effort)}
	case strings.HasSuffix(host, "deepseek.com") ||
		hasPrefixAny(slug, "deepseek-reasoner", "deepseek-v3.2", "deepseek-v4"):
		if off {
			return M{"thinking": M{"type": "disabled"}}
		}
		out := M{"thinking": M{"type": "enabled"}}
		if hasPrefixAny(slug, "deepseek-v4", "deepseek-flash") {
			out["reasoning_effort"] = effort
		}
		return out
	case hasSuffixAny(host, "moonshot.ai", "moonshot.cn", "kimi.ai", "kimi.com") ||
		hasPrefixAny(slug, "kimi-k2", "kimi-k3"):
		switch {
		case strings.HasPrefix(slug, "kimi-k3"):
			if off {
				return M{}
			}
			return M{"reasoning_effort": effort}
		case strings.HasPrefix(slug, "kimi-k2.7"):
			return M{"thinking": M{"type": "enabled"}}
		case hasPrefixAny(slug, "kimi-k2.5", "kimi-k2.6"):
			return M{"thinking": M{"type": or("disabled", "enabled")}}
		}
		return M{}
	case hasSuffixAny(host, "bigmodel.cn", "z.ai") || hasPrefixAny(slug, "glm-4.5", "glm-4.6", "glm-4.7", "glm-5"):
		if glmAlways.MatchString(slug) { // GLM-5.3 and later always think; disabled -> error
			if off {
				return M{"thinking": M{"type": "enabled"}}
			}
			return M{"thinking": M{"type": "enabled"}, "reasoning_effort": effort}
		}
		if strings.HasPrefix(slug, "glm-5.2") && !off {
			return M{"thinking": M{"type": "enabled"}, "reasoning_effort": effort}
		}
		return M{"thinking": M{"type": or("disabled", "enabled")}}
	case slug == "minimax-m4" && (host == "api.minimax.io" || host == "api.minimax.cn" || host == "api.minimaxi.com"):
		switch effort {
		case "low", "medium", "high", "xhigh", "max":
			return M{"reasoning_effort": effort}
		}
		return M{}
	case hasSuffixAny(host, "minimax.io", "minimax.cn", "minimaxi.com") || hasPrefixAny(slug, "minimax-m2", "minimax-m3"):
		if strings.HasPrefix(slug, "minimax-m3.1") {
			if off {
				return M{}
			}
			return M{"reasoning_effort": effort}
		}
		if strings.HasPrefix(slug, "minimax-m3") {
			return M{"thinking": M{"type": or("disabled", "adaptive")}}
		}
		return M{}
	case hasSuffixAny(host, "aliyuncs.com", "qwencloud.com"):
		if off {
			return M{"enable_thinking": false}
		}
		out := M{"enable_thinking": true}
		if hasPrefixAny(slug, "qwen3.8", "qwen4") {
			out["reasoning_effort"] = effort
		}
		return out
	case strings.HasSuffix(host, "mistral.ai") ||
		hasPrefixAny(slug, "mistral-large-4", "mistral-medium-26", "mistral-medium-3"):
		if strings.HasPrefix(slug, "mistral-large-4") {
			if off {
				return M{}
			}
			return M{"reasoning_effort": effort}
		}
		if hasPrefixAny(slug, "mistral-medium-26", "mistral-medium-3") {
			return M{"reasoning_effort": or("none", effort)}
		}
		return M{}
	case strings.HasSuffix(host, "groq.com") && hasPrefixAny(slug, "gpt-oss", "qwen3"):
		if off {
			if strings.HasPrefix(slug, "qwen3") {
				return M{"reasoning_effort": "none"}
			}
			return M{}
		}
		return M{"reasoning_effort": effort}
	case strings.Contains(host, "generativelanguage.googleapis.com") || hasPrefixAny(slug, "gemini-2.5", "gemini-3",
		"gemini-4", "o1", "o3", "o4", "gpt-5", "gpt-6", "grok-3-mini", "grok-4", "qwen3", "qwen4"):
		if off && strings.Contains(host, "generativelanguage.googleapis.com") {
			return M{}
		}
		return M{"reasoning_effort": effort}
	}
	return M{}
}

func mistralID(raw string, mapping map[string]string) string {
	if v, ok := mapping[raw]; ok {
		return v
	}
	var clean strings.Builder
	for _, r := range raw {
		if r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			clean.WriteRune(r)
		}
	}
	sum := sha256.Sum256([]byte(raw))
	digest := hex.EncodeToString(sum[:])
	cand := clean.String()
	if len(cand) >= 9 {
		cand = cand[:9]
	} else {
		cand = (cand + digest)[:9]
	}
	used := map[string]bool{}
	for _, v := range mapping {
		used[v] = true
	}
	for used[cand] {
		s := sha256.Sum256([]byte(cand + "x"))
		cand = hex.EncodeToString(s[:])[:9]
	}
	mapping[raw] = cand
	return cand
}

// mergeStreamList accumulates streamed indexed objects (such as OpenRouter reasoning_details).
func mergeStreamList(acc []M, incoming any) []M {
	for _, item := range jx.Maps(incoming) {
		idx, isInt := item["index"].(float64)
		i := int(idx)
		if isInt && i >= 0 && i < len(acc) && jx.Str(acc[i], "type") == jx.Str(item, "type") {
			cur := acc[i]
			for k, v := range item {
				if s, ok := v.(string); ok && (k == "text" || k == "summary" || k == "data" || k == "signature") {
					cur[k] = jx.Str(cur, k) + s
				} else if v != nil {
					cur[k] = v
				}
			}
		} else {
			acc = append(acc, jx.Copy(item))
		}
	}
	return acc
}

// chatMarkAnthropicCache: OpenRouter forwards Anthropic cache_control breakpoints on anthropic/* models.
func chatMarkAnthropicCache(messages []M) []M {
	out := make([]M, len(messages))
	for i, m := range messages {
		out[i] = jx.Copy(m)
	}
	targets := []int{0}
	if len(out) > 1 {
		targets = append(targets, len(out)-1)
	}
	for _, idx := range targets {
		switch c := out[idx]["content"].(type) {
		case string:
			if c != "" {
				out[idx]["content"] = []any{M{"type": "text", "text": c, "cache_control": M{"type": "ephemeral"}}}
			}
		case []any:
			if len(c) > 0 {
				if last, ok := c[len(c)-1].(map[string]any); ok {
					if _, has := last["cache_control"]; !has {
						blocks := append([]any(nil), c...)
						l := jx.Copy(last)
						l["cache_control"] = M{"type": "ephemeral"}
						blocks[len(blocks)-1] = l
						out[idx]["content"] = blocks
					}
				}
			}
		}
	}
	return out
}

func hasMistral(host, slug string) bool {
	return strings.HasSuffix(host, "mistral.ai") || hasPrefixAny(slug, mistralModels...)
}

func (p chatProvider) body(a *Agent, in *CallInput) M {
	cfg := in.Cfg
	host, raw, slug := chatTarget(jx.Str(cfg, "api_base"), jx.Text(orEmpty(cfg["model"])))
	sendReasoning, fillEmpty := chatSendsReasoning(cfg["send_reasoning"], host, slug, in.Items)
	mistral := hasMistral(host, slug)
	idMap := map[string]string{}
	messages := []M{{"role": "system", "content": in.Prompt}}
	for _, it := range normalizeChatParts(in.Items) {
		role := jx.Str(it, "role")
		switch {
		case role == "assistant":
			m := jx.Copy(it)
			if !sendReasoning {
				for _, k := range []string{"reasoning_content", "reasoning", "reasoning_details"} {
					delete(m, k)
				}
			}
			hasR := jx.Truthy(m["reasoning_content"]) || jx.Truthy(m["reasoning"]) || jx.Truthy(m["reasoning_details"])
			if !jx.Truthy(m["content"]) && !jx.Truthy(m["tool_calls"]) && !(sendReasoning && hasR) {
				continue // nothing to send (a cut-off reply); most APIs reject it
			}
			if m["content"] == nil {
				m["content"] = "" // several gateways reject null assistant content
			}
			if _, has := m["reasoning_content"]; sendReasoning && fillEmpty && jx.Truthy(m["tool_calls"]) && !has {
				m["reasoning_content"] = jx.Str(m, "reasoning")
			}
			if mistral && jx.Truthy(m["tool_calls"]) {
				var tcs []any
				for _, tc := range jx.Maps(m["tool_calls"]) {
					c := jx.Copy(tc)
					c["id"] = mistralID(jx.Str(tc, "id"), idMap)
					tcs = append(tcs, c)
				}
				m["tool_calls"] = tcs
			}
			messages = append(messages, m)
		case role == "tool" && mistral:
			c := jx.Copy(it)
			c["tool_call_id"] = mistralID(jx.Str(it, "tool_call_id"), idMap)
			messages = append(messages, c)
		default:
			if mistral && role == "user" && len(messages) > 0 && jx.Str(messages[len(messages)-1], "role") == "tool" {
				messages = append(messages, M{"role": "assistant", "content": "Done."})
			}
			if role == "tool" {
				// A tool result the model wrote as content parts is refused by a gateway that wants a string.
				c := jx.Copy(it)
				c["content"] = plain(it["content"])
				messages = append(messages, c)
			} else {
				messages = append(messages, it)
			}
		}
	}
	claude := strings.Contains(raw, "anthropic/") || strings.HasPrefix(slug, "claude-")
	if strings.Contains(host, "openrouter.ai") && claude {
		messages = chatMarkAnthropicCache(messages)
	}
	stream := cfgBool(cfg, "stream", true)
	body := M{"model": cfg["model"], "messages": messages, "tools": chatTools(in.Tools), "stream": stream}
	if stream && !a.noStreamOptions {
		body["stream_options"] = M{"include_usage": true}
	}
	if n := jx.Int(cfg["max_output_tokens"]); n > 0 {
		key := "max_tokens"
		if hasPrefixAny(slug, "o1", "o3", "o4", "gpt-5", "gpt-6") {
			key = "max_completion_tokens"
		}
		body[key] = n
	}
	effort := jx.Str(cfg, "reasoning_effort")
	if jx.Str(cfg, "auth") == opencode.Auth { // one field name for every model there, whoever made it
		if effort != "" {
			body["reasoning_effort"] = effort
		}
	} else {
		for k, v := range chatEffort(effort, host, slug) {
			body[k] = v
		}
	}
	for k, v := range jx.Map(cfg, "request_extra") { // explicit user fields always win
		body[k] = v
	}
	return body
}

func (p chatProvider) Send(a *Agent, in *CallInput, token, kind string) (M, error) {
	cfg := in.Cfg
	if jx.Str(cfg, "api_base") == "" {
		return nil, &HTTPStatusError{Status: 400,
			Body: `{"error": {"message": "openai-chat needs api_base, e.g. https://openrouter.ai/api/v1"}}`}
	}
	headers := authHeader(token)
	if strings.Contains(hostOf(jx.Str(cfg, "api_base")), "openrouter.ai") {
		headers["x-session-id"] = auth.CanonicalUUID(a.Meta.SessionID)
	}
	for k, v := range opencodeHeaders(a, cfg) {
		headers[k] = v
	}
	u := strings.TrimRight(jx.Str(cfg, "api_base"), "/") + "/chat/completions"
	body := p.body(a, in)
	raw := marshalBody(body)
	a.sending(body, "messages", nil, raw)
	read := func(next lineSource) (M, error) { return a.readChatStream(next) }
	out, err := a.post(cfg, u, headers, raw, jx.Truthy(body["stream"]), read)
	if he, ok := err.(*HTTPStatusError); ok && he.Status == 400 && strings.Contains(he.Body, "stream_options") &&
		body["stream_options"] != nil {
		a.noStreamOptions = true
		body = p.body(a, in)
		raw = marshalBody(body)
		a.sending(body, "messages", nil, raw)
		out, err = a.post(cfg, u, headers, raw, jx.Truthy(body["stream"]), read)
	}
	if err != nil {
		return nil, err
	}
	if m, ok := out.(map[string]any); ok {
		if _, a1 := m["output"]; a1 {
			if _, a2 := m["usage"]; a2 {
				return m, nil // assembled by readChatStream
			}
		}
	}
	// A service that ignored "stream" answers with one JSON response, which must be a finished one.
	d, err := checkJSONReply(out, func(d M) bool {
		ch := jx.Maps(d["choices"])
		return len(ch) > 0 && jx.Map(ch[0], "message") != nil && ch[0]["finish_reason"] != nil
	})
	if err != nil {
		return nil, err
	}
	return chatFromJSON(d), nil
}

func chatUsage(u M) M {
	details := jx.Map(u, "prompt_tokens_details")
	cached := jx.Int(details["cached_tokens"])
	if cached == 0 {
		cached = jx.Int(u["prompt_cache_hit_tokens"])
	}
	out := M{
		"input_tokens":          jx.Int(u["prompt_tokens"]),
		"input_tokens_details":  M{"cached_tokens": cached, "cache_write_tokens": jx.Int(details["cache_write_tokens"])},
		"output_tokens":         jx.Int(u["completion_tokens"]),
		"output_tokens_details": M{"reasoning_tokens": jx.Int(jx.Map(u, "completion_tokens_details")["reasoning_tokens"])},
	}
	if c, ok := u["cost"].(float64); ok {
		out["cost_usd"] = c
	}
	return out
}

func chatFromJSON(data M) M {
	choices := jx.Maps(data["choices"])
	choice := M{}
	if len(choices) > 0 {
		choice = choices[0]
	}
	msg := jx.Map(choice, "message")
	content := msg["content"]
	if !jx.Truthy(content) {
		content = ""
	}
	out := M{"role": "assistant", "content": content}
	if jx.Truthy(msg["tool_calls"]) {
		out["tool_calls"] = msg["tool_calls"]
	}
	if r := msg["reasoning_content"]; jx.Truthy(r) {
		out["reasoning_content"] = r
	} else if r := msg["reasoning"]; jx.Truthy(r) {
		out["reasoning_content"] = r
	}
	if jx.Truthy(msg["reasoning_details"]) {
		out["reasoning_details"] = msg["reasoning_details"]
	}
	finish := jx.Str(choice, "finish_reason")
	return chatResult(out, chatUsage(jx.Map(data, "usage")), data["model"], finish,
		jx.Truthy(msg["refusal"]) || finish == "content_filter")
}

func chatResult(msg, usage M, model any, finish string, refused bool) M {
	status := "completed"
	var incomplete any
	if finish == "length" {
		status, incomplete = "incomplete", M{"reason": "length"}
	}
	var refusal any
	if refused {
		refusal = M{"type": "refusal"}
	}
	return M{"output": msg, "usage": usage, "model": model, "status": status, "refusal": refusal,
		"incomplete_details": incomplete}
}

func (a *Agent) readChatStream(next lineSource) (M, error) {
	var content, reasoning strings.Builder
	var model any
	finish := ""
	var details []M
	calls := map[int]M{}
	var order []int
	usage := M{}
	done, started, refused := false, false, false
	err := iterSSE(next, func(_, data string) error {
		if strings.TrimSpace(data) == "[DONE]" {
			done = true
			return errStop
		}
		var chunk M
		if json.Unmarshal([]byte(data), &chunk) != nil {
			return nil
		}
		if jx.Truthy(chunk["error"]) {
			e, ok := chunk["error"].(map[string]any)
			if !ok {
				e = M{"message": jx.Text(chunk["error"])}
			}
			code := jx.Str(e, "code")
			if code == "" {
				code = jx.Str(e, "type")
			}
			return newStreamFailure(code, fsx.MustJSON(M{"error": e}))
		}
		if m := chunk["model"]; jx.Truthy(m) {
			model = m
		}
		if u := jx.Map(chunk, "usage"); len(u) > 0 {
			usage = u
		}
		for _, choice := range jx.Maps(chunk["choices"]) {
			delta := jx.Map(choice, "delta")
			refused = refused || jx.Truthy(delta["refusal"])
			if jx.Truthy(delta["reasoning_details"]) {
				details = mergeStreamList(details, delta["reasoning_details"])
			}
			piece := jx.Str(delta, "reasoning_content")
			if piece == "" {
				piece = jx.Str(delta, "reasoning")
			}
			if piece != "" {
				if !started {
					started = true
					if err := a.onStream("response.reasoning_summary_part.added", M{}); err != nil {
						return err
					}
				}
				reasoning.WriteString(piece)
				if err := a.onStream("response.reasoning_summary_text.delta", M{"delta": piece}); err != nil {
					return err
				}
			}
			if c := jx.Str(delta, "content"); c != "" {
				content.WriteString(c)
				if err := a.onStream("response.output_text.delta", M{"delta": c}); err != nil {
					return err
				}
			}
			for _, tc := range jx.Maps(delta["tool_calls"]) {
				idx := len(calls)
				if v, ok := tc["index"].(float64); ok {
					idx = int(v)
				}
				slot, ok := calls[idx]
				if !ok {
					slot = M{"id": nil, "type": "function", "function": M{"name": "", "arguments": ""}}
					calls[idx] = slot
					order = append(order, idx)
				}
				if id := tc["id"]; jx.Truthy(id) {
					slot["id"] = id
				}
				fn := jx.Map(tc, "function")
				sf := slot["function"].(M)
				sf["name"] = jx.Str(sf, "name") + jx.Str(fn, "name")
				sf["arguments"] = jx.Str(sf, "arguments") + jx.Str(fn, "arguments")
				// Keep vendor tool-call fields (e.g. Gemini's extra_content.google.thought_signature).
				for k, v := range tc {
					if k == "index" || k == "id" || k == "type" || k == "function" || v == nil {
						continue
					}
					if vm, ok := v.(map[string]any); ok {
						if cur, ok := slot[k].(map[string]any); ok {
							merged := jx.Copy(cur)
							for kk, vv := range vm {
								merged[kk] = vv
							}
							slot[k] = merged
							continue
						}
					}
					slot[k] = v
				}
			}
			if f := jx.Str(choice, "finish_reason"); f != "" {
				finish = f
			}
		}
		return nil
	})
	if err != nil && err != errStop {
		return nil, err
	}
	if !done && finish == "" {
		return nil, &StreamInterrupted{Msg: "the stream ended before its final chunk"}
	}
	if started {
		if err := a.onStream("response.reasoning_summary_part.done", M{}); err != nil {
			return nil, err
		}
	}
	if err := a.onStream("response.output_item.done", M{}); err != nil {
		return nil, err
	}
	if err := a.onStream("response.completed", M{}); err != nil {
		return nil, err
	}
	var c any = content.String()
	if content.Len() == 0 && len(calls) == 0 {
		c = nil
	}
	msg := M{"role": "assistant", "content": c}
	if len(calls) > 0 {
		sortInts(order)
		var tcs []any
		for n, i := range order {
			call := calls[i]
			if !jx.Truthy(call["id"]) {
				call["id"] = fmt.Sprintf("call_%d", n)
			}
			tcs = append(tcs, call)
		}
		msg["tool_calls"] = tcs
	}
	if reasoning.Len() > 0 {
		msg["reasoning_content"] = reasoning.String()
	}
	if len(details) > 0 {
		msg["reasoning_details"] = jx.Items(details)
	}
	return chatResult(msg, chatUsage(usage), model, finish, refused || finish == "content_filter"), nil
}

func sortInts(a []int) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}
