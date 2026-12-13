package cli

import (
	"bufio"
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
)

// fakeResponses scripts the Responses API: a bash call first, then a reply.
func fakeResponses(t *testing.T) *httptest.Server {
	var mu sync.Mutex
	n := 0
	usage := M{"input_tokens": 100, "output_tokens": 10, "input_tokens_details": M{"cached_tokens": 40}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		n++
		k := n
		mu.Unlock()
		var events []M
		if k == 1 {
			args, _ := json.Marshal(M{"command": "echo from-bash"})
			events = []M{{"type": "response.output_item.done", "output_index": 0, "item": M{"type": "function_call",
				"call_id": "c1", "name": "bash", "arguments": string(args)}}}
		} else {
			item := M{"type": "message", "role": "assistant", "content": []any{M{"type": "output_text",
				"text": "all done"}}}
			events = []M{{"type": "response.output_text.delta", "delta": "all done"},
				{"type": "response.output_item.done", "output_index": 0, "item": item}}
		}
		events = append(events, M{"type": "response.completed", "response": M{"status": "completed",
			"usage": usage, "model": "m"}})
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			raw, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], raw)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setup(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FREEFLIGHT_HOME", home)
	t.Setenv("FAKE_KEY", "test-key")
	srv := fakeResponses(t)
	settings := M{"api_base": srv.URL, "provider": "openai-responses", "auth": "api_key", "api_key_env": "FAKE_KEY",
		"model": "fake-model", "session_titles": "off"}
	raw, _ := json.Marshal(settings)
	if err := os.WriteFile(filepath.Join(home, "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
}

// capture runs fn with standard output going to a pipe and returns what it wrote.
func capture(t *testing.T, fn func()) string {
	t.Helper()
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	fn()
	w.Close()
	os.Stdout = old
	return <-done
}

func TestPrintRunsATaskAndPrintsTheReply(t *testing.T) {
	setup(t)
	var rc int
	out := capture(t, func() { rc = Main([]string{"-p", "run echo"}) })
	if rc != 0 || strings.TrimSpace(out) != "all done" {
		t.Fatalf("rc %d, stdout %q", rc, out)
	}
}

func TestPrintJSONEvents(t *testing.T) {
	setup(t)
	var rc int
	out := capture(t, func() { rc = Main([]string{"-p", "run echo", "--json"}) })
	if rc != 0 {
		t.Fatalf("rc %d: %s", rc, out)
	}
	var types []string
	var last M
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		var ev M
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("not JSON: %q", sc.Text())
		}
		types = append(types, ev["type"].(string))
		last = ev
	}
	joined := strings.Join(types, ",")
	for _, want := range []string{"session", "model_call", "tool_start", "tool_end", "text", "result"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("no %s event in %s", want, joined)
		}
	}
	if last["status"] != "done" || last["summary"] != "all done" {
		t.Fatalf("result %v", last)
	}
}

func TestContinueSendsTheNextMessage(t *testing.T) {
	setup(t)
	capture(t, func() { Main([]string{"-p", "first"}) })
	var rc int
	out := capture(t, func() { rc = Main([]string{"-c", "-p", "again", "--json"}) })
	if rc != 0 || !strings.Contains(out, `"resumed":true`) {
		t.Fatalf("rc %d: %s", rc, out)
	}
}

func TestParseOptsAnywhere(t *testing.T) {
	o, err := parseOpts([]string{"export", "abc", "-o", "x.html", "--html"},
		map[string]bool{"-o|--output": true, "--html": false})
	if err != nil || o.arg(1) != "abc" || o.str("--output", "") != "x.html" || !o.has("--html") {
		t.Fatalf("%+v %v", o, err)
	}
	o, _ = parseOpts([]string{"add", "srv", "--", "npx", "-y", "pkg"}, map[string]bool{"--url": true})
	if len(o.rest) != 3 || o.rest[1] != "-y" {
		t.Fatalf("rest %v", o.rest)
	}
}

func TestProxyDisplayHidesUserInfo(t *testing.T) {
	if got := proxyDisplay("http://user:p@ss@proxy:8080"); got != "http://***@proxy:8080" {
		t.Fatal(got)
	}
}

func TestSubcommandHelpDoesNotRunIt(t *testing.T) {
	t.Setenv("FREEFLIGHT_HOME", t.TempDir())
	t.Setenv("FREEFLIGHT_AUTH_BASE", "http://127.0.0.1:1")
	t.Setenv("FREEFLIGHT_OPENCODE_CONSOLE", "http://127.0.0.1:1")
	for _, args := range [][]string{{"login", "--help"}, {"login", "opencode", "-h"}, {"logout", "--help"}} {
		if code := Main(args); code != 0 {
			t.Fatalf("%v exited %d", args, code)
		}
	}
}
