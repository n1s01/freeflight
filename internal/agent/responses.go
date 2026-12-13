package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
)

// responsesProvider is the OpenAI Responses API (also the ChatGPT sign-in route). The transcript is the `input`
// item list.
type responsesProvider struct{}

func (responsesProvider) Name() string          { return Responses }
func (responsesProvider) DefaultBase() string   { return "https://api.openai.com/v1" }
func (responsesProvider) DefaultKeyEnv() string { return "OPENAI_API_KEY" }
func (responsesProvider) ImagePart() string     { return "an input_image part" }

func (responsesProvider) User(parts []M) M {
	return M{"type": "message", "role": "user", "content": jx.Items(parts)}
}

func (responsesProvider) Note(text string) M {
	return M{"type": "message", "role": "developer", "content": []any{M{"type": "input_text", "text": text}}}
}

func (p responsesProvider) AddNote(items []M, _ string, text string) []M {
	return append(items, p.Note(text))
}

func (responsesProvider) ToolResult(callID, output string) M {
	return M{"type": "function_call_output", "call_id": callID, "output": output}
}

// PairCalls: each output goes after the run of calls and outputs its call belongs to.
func (responsesProvider) PairCalls(items []M, text string) ([]M, int) {
	have := map[string]bool{}
	for _, it := range items {
		if jx.Str(it, "type") == "function_call_output" {
			have[jx.Str(it, "call_id")] = true
		}
	}
	var out []M
	var pending []string
	added := 0
	flush := func() {
		for _, c := range pending {
			out = append(out, M{"type": "function_call_output", "call_id": c, "output": text})
		}
		added += len(pending)
		pending = nil
	}
	for _, it := range items {
		t := jx.Str(it, "type")
		if len(pending) > 0 && t != "function_call" && t != "function_call_output" {
			flush()
		}
		out = append(out, it)
		if t == "function_call" && !have[jx.Str(it, "call_id")] {
			pending = append(pending, jx.Str(it, "call_id"))
		}
	}
	flush()
	return out, added
}

func pick(m M, keys ...string) M {
	out := M{}
	for _, k := range keys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

func (responsesProvider) Digest(resp M, keepReasoning bool) ([]M, []Call, string) {
	var kept []M
	var calls []Call
	text := ""
	for _, it := range jx.Maps(resp["output"]) {
		switch t := jx.Str(it, "type"); {
		case t == "reasoning":
			if keepReasoning && jx.Truthy(it["encrypted_content"]) {
				kept = append(kept, pick(it, "type", "id", "summary", "encrypted_content", "content"))
			}
		case t == "message" && jx.Str(it, "role") == "user": // steered in mid-turn: the person's words
			kept = append(kept, it)
		case t == "message":
			role := jx.Str(it, "role")
			if role == "" {
				role = "assistant"
			}
			content := it["content"]
			if content == nil {
				content = []any{}
			}
			kept = append(kept, M{"type": "message", "role": role, "id": it["id"], "content": content})
			text += replyText(content)
		case t == "function_call":
			kept = append(kept, pick(it, "type", "id", "call_id", "name", "arguments"))
			args := jx.Str(it, "arguments")
			if args == "" {
				args = "{}"
			}
			calls = append(calls, Call{CallID: jx.Str(it, "call_id"), Name: jx.Str(it, "name"), Arguments: args})
		default:
			kept = append(kept, it)
		}
	}
	return kept, calls, text
}

func (responsesProvider) OpenCalls(items []M) []string {
	answered := map[string]bool{}
	for _, i := range items {
		if jx.Str(i, "type") == "function_call_output" {
			answered[jx.Str(i, "call_id")] = true
		}
	}
	var out []string
	for _, i := range items {
		if jx.Str(i, "type") == "function_call" && !answered[jx.Str(i, "call_id")] {
			out = append(out, jx.Str(i, "call_id"))
		}
	}
	return out
}

func (responsesProvider) StripImages(items []M) int {
	removed := 0
	for _, it := range items {
		content, ok := it["content"].([]any)
		if !ok {
			continue
		}
		kept := make([]any, 0, len(content))
		for _, part := range content {
			if m, ok := part.(map[string]any); ok && jx.Str(m, "type") == "input_image" {
				removed++
				kept = append(kept, M{"type": "input_text", "text": imageRemoved})
			} else {
				kept = append(kept, part)
			}
		}
		it["content"] = kept
	}
	return removed
}

func (responsesProvider) StripReasoning(items []M) ([]M, int) {
	var kept []M
	for _, it := range items {
		if jx.Str(it, "type") != "reasoning" {
			kept = append(kept, it)
		}
	}
	return kept, len(items) - len(kept)
}

// Output items go back without their IDs: with store=false nothing refers to them, and an upstream that pools
// connections rejects an ID minted on another connection.
var unsentID = map[string]bool{"message": true, "reasoning": true, "function_call": true}

// sendable is what of the transcript can go out. With store=false a reasoning item verifies only by its encrypted
// content, so one without it would fail every later request; it stays in the transcript.
func sendableResponses(items []M) []M {
	out := make([]M, 0, len(items))
	for _, it := range items {
		if jx.Str(it, "type") == "reasoning" && !jx.Truthy(it["encrypted_content"]) {
			continue
		}
		if _, has := it["id"]; has && unsentID[jx.Str(it, "type")] {
			c := jx.Copy(it)
			delete(c, "id")
			it = c
		}
		out = append(out, it)
	}
	return out
}

func (p responsesProvider) body(a *Agent, in *CallInput, plan bool) M {
	cfg := in.Cfg
	effort := cfgStr(cfg, "reasoning_effort", "medium")
	body := M{
		"model": cfg["model"], "instructions": in.Prompt, "input": sendableResponses(in.Items), "tools": in.Tools,
		"parallel_tool_calls": cfgBool(cfg, "parallel_tool_calls", true),
		"reasoning":           M{"effort": effort},
		"store":               false, "include": []any{"reasoning.encrypted_content"},
		"stream": cfgBool(cfg, "stream", true) || plan, // a ChatGPT sign-in requires streaming
	}
	if v, ok := cfg["service_tier"]; ok && v != nil {
		body["service_tier"] = v
	}
	if s := jx.Str(cfg, "reasoning_summary"); s != "" {
		body["reasoning"].(M)["summary"] = s
	}
	if cfgBool(cfg, "prompt_cache_key", true) {
		body["prompt_cache_key"] = a.Meta.SessionID
	}
	if n := jx.Int(cfg["max_output_tokens"]); n > 0 && !plan { // rejected with a ChatGPT sign-in
		body["max_output_tokens"] = n
	}
	return body
}

func (p responsesProvider) Send(a *Agent, in *CallInput, token, kind string) (M, error) {
	cfg := in.Cfg
	body := p.body(a, in, kind == "chatgpt")
	headers := authHeader(token)
	if cfgBool(cfg, "prompt_cache_key", true) {
		// Session affinity: without this header the ChatGPT route sent each call to a different cache.
		headers["session_id"] = auth.CanonicalUUID(a.Meta.SessionID)
	}
	for k, v := range opencodeHeaders(a, cfg) {
		headers[k] = v
	}
	u := strings.TrimRight(jx.Str(cfg, "api_base"), "/") + "/responses"
	raw := marshalBody(body)
	a.sending(body, "input", nil, raw)
	if p.steerable(a, cfg) {
		out, err := p.sendWS(a, cfg, u, headers, body)
		if err == nil {
			return out, nil
		}
		var hs *wsHandshake
		switch {
		case errors.As(err, &hs):
			if hs.status == 401 || hs.status == 429 || hs.status >= 500 {
				return nil, &HTTPStatusError{Status: hs.status, Body: hs.body, RetryAfter: parseRetryAfter(hs.header)}
			}
			a.fallbackHTTP(fmt.Sprintf("WebSocket mode refused (HTTP %d).", hs.status))
		case errors.Is(err, errWSConnect):
			if a.cancelled() {
				return nil, ErrCancelled
			}
			// Corporate proxies or firewalls often block WebSocket upgrades; fall back to HTTP SSE.
			a.fallbackHTTP(fmt.Sprintf("WebSocket connection failed (%v).", errors.Unwrap(err)))
		default:
			return nil, err
		}
	}
	a.lastTransport = "http"
	a.setResponseStarted(false)
	out, err := a.post(cfg, u, headers, raw, jx.Truthy(body["stream"]), func(next lineSource) (M, error) {
		return a.readResponsesStream(next)
	})
	if err != nil {
		return nil, err
	}
	// A service that ignored "stream" (or a JSON route) answers with one object, which must be a finished one.
	return checkJSONReply(out, func(d M) bool {
		st := jx.Str(d, "status")
		_, isList := d["output"].([]any)
		_, has := d["output"]
		return (st == "completed" || st == "incomplete") && (isList || !has)
	})
}

// readResponsesStream assembles a streamed Responses call into the response a non-streamed call returns. Output
// items come from response.output_item.done; the final response.completed (or .incomplete) supplies status and
// usage. Anything else is a failure.
func (a *Agent) readResponsesStream(next lineSource) (M, error) {
	type indexed struct {
		i  int
		it M
	}
	var items []indexed
	var final M
	err := iterSSE(next, func(event, data string) error {
		if strings.TrimSpace(data) == "[DONE]" {
			return errStop
		}
		var d M
		if json.Unmarshal([]byte(data), &d) != nil {
			return nil
		}
		kind := jx.Str(d, "type")
		if kind == "" {
			kind = event
		}
		if err := a.onStream(kind, d); err != nil {
			return err
		}
		switch kind {
		case "response.output_item.done":
			if it := jx.Map(d, "item"); it != nil {
				idx := len(items)
				if v, ok := jx.Float(d["output_index"]); ok {
					idx = int(v)
				}
				items = append(items, indexed{idx, it})
			}
		case "response.completed", "response.incomplete":
			final = jx.Copy(jx.Map(d, "response"))
			if len(items) > 0 {
				sort.SliceStable(items, func(i, j int) bool { return items[i].i < items[j].i })
				out := make([]any, len(items))
				for i, x := range items {
					out[i] = x.it
				}
				final["output"] = out
			}
			return errStop
		case "response.failed":
			e := jx.Map(jx.Map(d, "response"), "error")
			if e == nil {
				e = M{}
			}
			return newStreamFailure(jx.Str(e, "code"), fsx.MustJSON(M{"error": e}))
		case "error":
			code := jx.Str(d, "code")
			if code == "" {
				code = jx.Str(jx.Map(d, "error"), "code")
			}
			return newStreamFailure(code, data)
		}
		return nil
	})
	if err != nil && err != errStop {
		return nil, err
	}
	if final == nil {
		return nil, &StreamInterrupted{Msg: "the stream ended before response.completed"}
	}
	return final, nil
}

var gpt6 = regexp.MustCompile(`^gpt-(?:[6-9]|\d{2,})(?:[.\-]|$)`)

// steerable: whether this call goes over the WebSocket mode, where a message typed while the model works steers
// the running response (response.steer). Only for an interface someone types into, and by default only where it
// exists: the GPT-6 family at OpenAI itself. mid_turn_steering: "auto", true or false.
func (responsesProvider) steerable(a *Agent, cfg M) bool {
	setting := cfg["mid_turn_steering"]
	if setting == false || setting == "off" || !a.Steerable || a.wsOff {
		return false
	}
	if setting == true || setting == "on" {
		return true
	}
	model := strings.ToLower(jx.Text(orEmpty(cfg["model"])))
	if i := strings.LastIndex(model, "/"); i >= 0 {
		model = model[i+1:]
	}
	return hostOf(jx.Str(cfg, "api_base")) == "api.openai.com" && gpt6.MatchString(model)
}

type wsHandshake struct {
	status int
	body   string
	header http.Header
}

func (e *wsHandshake) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

var errWSConnect = errors.New("websocket connection failed")

// sendWS is one model call over a WebSocket, steerable while it runs. A message the person sends meanwhile goes
// out as response.steer; once accepted, the service ends the response at its current item and continues in a new
// one that has the message. The responses of such a chain come back as one: their output items in order, with each
// steered message as a user message where it went in (_steered lists them), and the last one's status and usage
// (the earlier ones are counted here). A response that ends in a tool call is not continued by the service: what was
// steered at it stays in the inbox for the next call.
func (p responsesProvider) sendWS(a *Agent, cfg M, u string, headers map[string]string, body M) (M, error) {
	a.lastTransport = "websocket"
	wsURL := u
	if strings.HasPrefix(u, "http") {
		wsURL = "ws" + u[len("http"):]
	}
	h := http.Header{}
	for k, v := range headers {
		if k != "Content-Type" {
			h.Set(k, v)
		}
	}
	h.Set("User-Agent", UserAgent)
	dialer := websocket.Dialer{Proxy: http.ProxyFromEnvironment, HandshakeTimeout: 15 * time.Second}
	conn, resp, err := dialer.DialContext(a.turnContext(), wsURL, h)
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			return nil, &wsHandshake{status: resp.StatusCode, body: string(b), header: resp.Header}
		}
		return nil, fmt.Errorf("%w: %w", errWSConnect, err)
	}
	a.setResponseStarted(true)
	idle := responseTimeout(cfg)
	_ = conn.SetReadDeadline(time.Now().Add(idle))
	conn.SetPingHandler(func(data string) error { // a ping is alive, not a reply
		_ = conn.SetReadDeadline(time.Now().Add(idle))
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(5*time.Second))
	})
	request := M{}
	for k, v := range body {
		if k != "stream" && k != "background" {
			request[k] = v
		}
	}
	request["type"] = "response.create"

	var mu sync.Mutex // guards state and writes
	var current any
	var pending, accepted, early []string
	open := true
	write := func(v M) error {
		raw, err := fsx.Marshal(v, -1)
		if err != nil {
			return err
		}
		return conn.WriteMessage(websocket.TextMessage, raw)
	}
	sendSteer := func(text string) bool { // with mu held
		if write(M{"type": "response.steer", "previous_response_id": current, "input": text}) != nil {
			return false // not steered: it waits in the inbox for the next call
		}
		pending = append(pending, text)
		return true
	}
	steer := func(text string) bool {
		mu.Lock()
		defer mu.Unlock()
		if !open {
			return false
		}
		if current == nil { // before the response has an id: sent as soon as it has one
			early = append(early, text)
			return true
		}
		return sendSteer(text)
	}
	stall := stallTimeout(cfg)
	stalled := false
	timer := time.AfterFunc(stall, func() { stalled = true; conn.Close() })
	defer func() {
		timer.Stop()
		mu.Lock()
		open = false
		mu.Unlock()
		a.setSteer(nil)
		conn.Close()
	}()
	a.setSteer(steer) // before the request: a message typed at once is not lost
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() { // a cancel cuts the socket
		select {
		case <-a.turnContext().Done():
			conn.Close()
		case <-stopWatch:
		}
	}()
	mu.Lock()
	err = write(request)
	mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errWSConnect, err)
	}
	var output []any
	var consumed []string
	type indexed struct {
		i  int
		it M
	}
	var items []indexed
	var last M
	streaming := true
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			if a.cancelled() {
				return nil, ErrCancelled
			}
			if stalled { // like a silent socket: a retry here, not the fallback to HTTP
				return nil, &StreamInterrupted{Msg: fmt.Sprintf(
					"the WebSocket stalled: only keep-alives and no reply data for %g s", stall.Seconds())}
			}
			return nil, &StreamInterrupted{Msg: fmt.Sprintf("the WebSocket closed before the response finished (%v)", err)}
		}
		timer.Reset(stall)
		_ = conn.SetReadDeadline(time.Now().Add(idle))
		var d M
		if json.Unmarshal(raw, &d) != nil || d == nil {
			continue
		}
		kind := jx.Str(d, "type")
		ended := false
		switch kind {
		case "response.steer.accepted":
			mu.Lock()
			if len(pending) > 0 {
				accepted = append(accepted, pending[0])
				pending = pending[1:]
			}
			mu.Unlock()
		case "response.steer.failed":
			mu.Lock()
			if len(pending) > 0 {
				pending = pending[1:]
			}
			mu.Unlock()
		default:
			if kind == "response.created" {
				mu.Lock()
				if current != nil { // a continuation: it carries what was steered in
					for _, t := range accepted {
						output = append(output, p.User([]M{{"type": "input_text", "text": t}}))
					}
					consumed = append(consumed, accepted...)
					accepted = nil
				}
				current = jx.Map(d, "response")["id"]
				e := early
				early = nil
				for _, t := range e {
					sendSteer(t)
				}
				mu.Unlock()
				items, streaming = nil, true
			}
			if err := a.onStream(kind, d); err != nil {
				return nil, err
			}
			switch kind {
			case "response.output_item.done":
				if it := jx.Map(d, "item"); it != nil {
					idx := len(items)
					if v, ok := jx.Float(d["output_index"]); ok {
						idx = int(v)
					}
					items = append(items, indexed{idx, it})
				}
			case "response.completed", "response.incomplete":
				final := jx.Copy(jx.Map(d, "response"))
				if len(items) > 0 {
					sort.SliceStable(items, func(i, j int) bool { return items[i].i < items[j].i })
					out := make([]any, len(items))
					for i, x := range items {
						out[i] = x.it
					}
					final["output"] = out
				}
				output = append(output, jx.List(final, "output")...)
				if last != nil {
					a.account(last) // an earlier response of the chain
				}
				last, streaming, ended = final, false, true
			case "response.failed":
				e := jx.Map(jx.Map(d, "response"), "error")
				if e == nil {
					e = M{}
				}
				return nil, newStreamFailure(jx.Str(e, "code"), fsx.MustJSON(M{"error": e}))
			case "error":
				code := jx.Str(d, "code")
				if code == "" {
					code = jx.Str(jx.Map(d, "error"), "code")
				}
				return nil, newStreamFailure(code, fsx.MustJSON(d))
			}
		}
		if !streaming && (ended || strings.HasPrefix(kind, "response.steer.")) {
			mu.Lock()
			calls := false
			for _, it := range jx.Maps(last["output"]) {
				calls = calls || jx.Str(it, "type") == "function_call"
			}
			if calls || (len(pending) == 0 && len(accepted) == 0) {
				current, open = nil, false // what is left waits in the inbox
				mu.Unlock()
				break
			}
			mu.Unlock() // else a steer is still to be answered, or its continuation is still to come
		}
	}
	result := jx.Copy(last)
	result["output"] = output
	result["_steered"] = jx.ToAny(consumed)
	if consumed == nil {
		result["_steered"] = []any{}
	}
	return result, nil
}
