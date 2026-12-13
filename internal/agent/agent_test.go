package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/opencode"
)

// fakeAPI scripts a model API: each request gets the next reply; requests are kept for the test to inspect.
type fakeAPI struct {
	t       *testing.T
	mu      sync.Mutex
	replies []func(w http.ResponseWriter)
	bodies  []M
	srv     *httptest.Server
}

func newFakeAPI(t *testing.T, replies ...func(w http.ResponseWriter)) *fakeAPI {
	f := &fakeAPI{t: t, replies: replies}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body M
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		n := len(f.bodies)
		f.mu.Unlock()
		if n > len(f.replies) {
			http.Error(w, `{"error":{"message":"no more scripted replies"}}`, 500)
			return
		}
		f.replies[n-1](w)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func sse(events ...M) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			raw, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], raw)
		}
	}
}

func status(code int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

var usage = M{"input_tokens": 100, "output_tokens": 10, "input_tokens_details": M{"cached_tokens": 40}}

func responsesCall(id, cmd string) func(w http.ResponseWriter) {
	args, _ := json.Marshal(M{"command": cmd, "description": "run it"})
	item := M{"type": "function_call", "call_id": id, "name": "bash", "arguments": string(args)}
	return sse(M{"type": "response.output_item.done", "output_index": 0, "item": item},
		M{"type": "response.completed", "response": M{"status": "completed", "usage": usage, "model": "m"}})
}

func responsesText(text string) func(w http.ResponseWriter) {
	item := M{"type": "message", "role": "assistant", "content": []any{M{"type": "output_text", "text": text}}}
	return sse(M{"type": "response.output_text.delta", "delta": text},
		M{"type": "response.output_item.done", "output_index": 0, "item": item},
		M{"type": "response.completed", "response": M{"status": "completed", "usage": usage, "model": "m"}})
}

func newTestAgent(t *testing.T, cfg M) *Agent {
	t.Helper()
	t.Setenv("FREEFLIGHT_HOME", t.TempDir())
	root := t.TempDir()
	work := t.TempDir()
	full := M{"workdir": work, "auth": "api_key", "api_key_env": "FAKE_KEY", "stream": true}
	for k, v := range cfg {
		full[k] = v
	}
	raw, _ := json.Marshal(full)
	if err := os.WriteFile(filepath.Join(root, "config.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(root, "prompt.md"), []byte("Transcript: {transcript_path}\n"), 0o644)
	t.Setenv("FAKE_KEY", "test-key")
	a := New(root)
	a.LogToStderr = false
	if _, err := a.Start(); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestTurnRunsBashAndReplies(t *testing.T) {
	api := newFakeAPI(t, responsesCall("c1", "echo hello"), responsesText("done"))
	a := newTestAgent(t, M{"api_base": api.srv.URL, "provider": Responses})
	status, reply, err := a.Submit("say hello", nil)
	if err != nil || status != "replied" || reply != "done" {
		t.Fatalf("got %q %q %v", status, reply, err)
	}
	second := jx_items(api.bodies[1]["input"])
	var out string
	for _, it := range second {
		if it["type"] == "function_call_output" {
			out = it["output"].(string)
		}
	}
	if !strings.HasPrefix(out, "hello\n[exit 0, ") {
		t.Fatalf("tool output %q", out)
	}
	if api.bodies[0]["instructions"] != "Transcript: "+filepath.Join(a.Root, "transcript.json")+"\n" {
		t.Fatalf("prompt %v", api.bodies[0]["instructions"])
	}
	if a.Meta.Turn != 2 || a.Meta.InputTokens != 200 || a.Meta.BashCalls != 1 {
		t.Fatalf("meta %+v", a.Meta)
	}
	last := a.Items[len(a.Items)-1]
	text := plain(last["content"])
	if !strings.HasPrefix(text, "[harness] turn 2 | context 100 tokens | total in 200 (cached 80) out 20") {
		t.Fatalf("status line %q", text)
	}
	raw, _ := os.ReadFile(filepath.Join(a.Root, "transcript.json"))
	items, err := parseItems(raw)
	if err != nil || len(items) != len(a.Items) {
		t.Fatalf("saved transcript: %v %d", err, len(items))
	}
}

func jx_items(v any) []M {
	var out []M
	for _, x := range v.([]any) {
		out = append(out, x.(map[string]any))
	}
	return out
}

func TestEditedTranscriptIsLoadedAndRevertedWhenRejected(t *testing.T) {
	api := newFakeAPI(t, responsesText("first"),
		status(400, `{"error":{"message":"bad input[3].content"}}`), responsesText("second"))
	a := newTestAgent(t, M{"api_base": api.srv.URL, "provider": Responses})
	if _, _, err := a.Submit("one", nil); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(a.Root, "transcript.json")
	_ = os.WriteFile(p, []byte(`{"items": [{"type": "message", "role": "user", "content": "broken"}]}`), 0o644)
	status, reply, err := a.Submit("two", nil)
	if err != nil || status != "replied" || reply != "second" {
		t.Fatalf("got %q %q %v", status, reply, err)
	}
	sent := jx_items(api.bodies[1]["input"])
	if len(sent) < 1 || plain(sent[0]["content"]) != "broken" {
		t.Fatalf("edited transcript not sent: %v", sent)
	}
	retried := jx_items(api.bodies[2]["input"])
	var notes []string
	for _, it := range retried {
		notes = append(notes, plain(it["content"]))
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "the API rejected your edited transcript (HTTP 400)") ||
		!strings.Contains(joined, "one") {
		t.Fatalf("revert not applied: %s", joined)
	}
}

func TestChatProviderStreamsToolCalls(t *testing.T) {
	chunk := func(d M) M { return M{"choices": []any{d}} }
	call := sse(chunk(M{"delta": M{"tool_calls": []any{M{"index": 0, "id": "t1",
		"function": M{"name": "bash", "arguments": `{"command": "echo`}}}}}),
		chunk(M{"delta": M{"tool_calls": []any{M{"index": 0, "function": M{"arguments": ` hi", "description": "x"}`}}}},
			"finish_reason": "tool_calls"}),
		M{"choices": []any{}, "usage": M{"prompt_tokens": 50, "completion_tokens": 5}})
	text := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}
	api := newFakeAPI(t, call, text)
	a := newTestAgent(t, M{"api_base": api.srv.URL, "provider": Chat, "model": "some-model"})
	status, reply, err := a.Submit("hi", nil)
	if err != nil || status != "replied" || reply != "ok" {
		t.Fatalf("got %q %q %v", status, reply, err)
	}
	msgs := jx_items(api.bodies[1]["messages"])
	tool := msgs[len(msgs)-1]
	for _, m := range msgs {
		if m["role"] == "tool" {
			tool = m
		}
	}
	if tool["tool_call_id"] != "t1" || !strings.HasPrefix(tool["content"].(string), "hi\n[exit 0") {
		t.Fatalf("tool message %v", tool)
	}
	if msgs[0]["role"] != "system" {
		t.Fatalf("system prompt missing: %v", msgs[0])
	}
}

func TestAnthropicProviderAssemblesStream(t *testing.T) {
	events := func(blocks ...M) func(w http.ResponseWriter) {
		all := []M{{"type": "message_start", "message": M{"model": "claude-x", "content": []any{},
			"usage": M{"input_tokens": 30, "cache_read_input_tokens": 10}}}}
		all = append(all, blocks...)
		return sse(all...)
	}
	call := events(
		M{"type": "content_block_start", "index": 0, "content_block": M{"type": "thinking", "thinking": ""}},
		M{"type": "content_block_delta", "index": 0, "delta": M{"type": "thinking_delta", "thinking": "hmm"}},
		M{"type": "content_block_delta", "index": 0, "delta": M{"type": "signature_delta", "signature": "sig"}},
		M{"type": "content_block_stop", "index": 0},
		M{"type": "content_block_start", "index": 1, "content_block": M{"type": "tool_use", "id": "tu1",
			"name": "bash", "input": M{}}},
		M{"type": "content_block_delta", "index": 1, "delta": M{"type": "input_json_delta",
			"partial_json": `{"command": "echo yo", `}},
		M{"type": "content_block_delta", "index": 1, "delta": M{"type": "input_json_delta",
			"partial_json": `"description": "d"}`}},
		M{"type": "content_block_stop", "index": 1},
		M{"type": "message_delta", "delta": M{"stop_reason": "tool_use"}, "usage": M{"output_tokens": 7}},
		M{"type": "message_stop"})
	reply := events(
		M{"type": "content_block_start", "index": 0, "content_block": M{"type": "text", "text": ""}},
		M{"type": "content_block_delta", "index": 0, "delta": M{"type": "text_delta", "text": "fine"}},
		M{"type": "content_block_stop", "index": 0},
		M{"type": "message_delta", "delta": M{"stop_reason": "end_turn"}, "usage": M{"output_tokens": 2}},
		M{"type": "message_stop"})
	api := newFakeAPI(t, call, reply)
	a := newTestAgent(t, M{"api_base": api.srv.URL, "provider": Anthropic, "model": "claude-opus-5-5"})
	status, text, err := a.Submit("go", nil)
	if err != nil || status != "replied" || text != "fine" {
		t.Fatalf("got %q %q %v", status, text, err)
	}
	msgs := jx_items(api.bodies[1]["messages"])
	assistant := msgs[1]
	blocks := jx_items(assistant["content"])
	if blocks[0]["signature"] != "sig" || blocks[1]["input"].(map[string]any)["command"] != "echo yo" {
		t.Fatalf("assistant blocks %v", blocks)
	}
	if a.Meta.InputTokens != 80 { // 30 + 10 cached, twice
		t.Fatalf("input tokens %d", a.Meta.InputTokens)
	}
}

func TestConvertRoundTripKeepsCalls(t *testing.T) {
	items := []M{
		{"type": "message", "role": "user", "content": []any{M{"type": "input_text", "text": "hi"}}},
		{"type": "function_call", "call_id": "call|weird", "name": "bash", "arguments": `{"command":"ls"}`},
		{"type": "function_call_output", "call_id": "call|weird", "output": "a\n"},
	}
	anth, ok := Convert(items, Responses, Anthropic)
	if !ok || len(anth) != 3 {
		t.Fatalf("anthropic %v", anth)
	}
	id := jx_items(anth[1]["content"])[0]["id"].(string)
	if strings.Contains(id, "|") || id != jx_items(anth[2]["content"])[0]["tool_use_id"] {
		t.Fatalf("ids %v", anth)
	}
	chat, _ := Convert(anth, Anthropic, Chat)
	if chat[1]["role"] != "assistant" || chat[2]["role"] != "tool" {
		t.Fatalf("chat %v", chat)
	}
}

func TestStatusLineFormat(t *testing.T) {
	a := &Agent{Meta: &Meta{Turn: 3, LastContextTokens: 12345, InputTokens: 1234567, CachedTokens: 1000,
		OutputTokens: 42, CostUSD: 1.234, CostKnown: true, T0: now()}, Cfg: M{"context_window": 400000.0}}
	want := "[harness] turn 3 | context 12,345 / 400,000 tokens | total in 1,234,567 (cached 1,000) out 42 | " +
		"$1.23 | 0.0 min elapsed"
	if got := a.StatusLine(); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestMetaKeepsUnknownKeys(t *testing.T) {
	var m Meta
	if err := json.Unmarshal([]byte(`{"turn": 4, "auth": null, "custom": [1], "cost_usd": 0.5}`), &m); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(&m)
	var back M
	_ = json.Unmarshal(raw, &back)
	if back["turn"] != 4.0 || back["auth"] != nil || back["custom"] == nil || back["cost_usd"] != 0.5 {
		t.Fatalf("round trip %s", raw)
	}
}

func TestCompactSummarizesWhenAsked(t *testing.T) {
	api := newFakeAPI(t, responsesText("SUMMARY OF EARLIER WORK"))
	a := newTestAgent(t, M{"api_base": api.srv.URL, "provider": Responses})
	long := strings.Repeat("word ", 30000)
	for i := 0; i < 4; i++ {
		a.Items = append(a.Items, a.Provider.User([]M{{"type": "input_text", "text": fmt.Sprint(i, long)}}),
			M{"type": "message", "role": "assistant", "content": []any{M{"type": "output_text", "text": "ok"}}})
	}
	a.SaveTranscript(true)
	var events []string
	a.Observer = func(kind string, data M) { events = append(events, kind) }
	done, err := a.Compact()
	if err != nil || !done {
		t.Fatalf("compacted %v, %v (events %v)", done, err, events)
	}
	first, _ := json.Marshal(a.Items[0])
	if !strings.Contains(string(first), "SUMMARY OF EARLIER WORK") || len(a.Items) >= 8 {
		t.Fatalf("items %d, first %s", len(a.Items), first[:200])
	}
}

func TestOpenCodeSignInSignsRequestsAndRefreshesAfter401(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	refreshed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/console/auth/device/token":
			refreshed = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"fresh","refresh_token":"r2","expires_in":3600}`)
		case "/inference/go/openai/v1/responses":
			seen = append(seen, r.Header.Clone())
			if r.Header.Get("Authorization") != "Bearer fresh" {
				http.Error(w, `{"error":{"message":"expired token"}}`, 401)
				return
			}
			responsesText("signed")(w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("FREEFLIGHT_OPENCODE_BASE", srv.URL+"/inference/go")
	t.Setenv("FREEFLIGHT_OPENCODE_CONSOLE", srv.URL+"/console")
	t.Setenv(opencode.KeyEnv, "")
	a := newTestAgent(t, M{"api_base": srv.URL + "/inference/go/openai/v1", "provider": Responses,
		"auth": opencode.Auth})
	err := auth.NewStore().Update(func(d map[string]any) error {
		d["opencode"] = map[string]any{"access": "stale", "refresh": "r1", "server": srv.URL + "/console",
			"expires": float64(time.Now().Add(time.Hour).Unix()), "org_id": "org-9"}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	status, reply, err := a.Submit("hi", nil)
	if err != nil || status != "replied" || reply != "signed" {
		t.Fatalf("got %q %q %v", status, reply, err)
	}
	if !refreshed || len(seen) != 2 || seen[1].Get(opencode.OrgHeader) != "org-9" ||
		seen[1].Get("x-opencode-session") == "" || a.Meta.Auth != "signin" {
		t.Fatalf("refreshed %v, requests %v, auth %q", refreshed, seen, a.Meta.Auth)
	}
}
