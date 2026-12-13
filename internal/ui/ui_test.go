package ui

import (
	"strings"
	"testing"
)

func TestBashParts(t *testing.T) {
	body, ok, status := BashParts("hi\n[exit 0, 1.2s]")
	if body != "hi" || !ok || status != "1.2s" {
		t.Fatalf("%q %v %q", body, ok, status)
	}
	_, ok, status = BashParts("boom\n[exit 2, 0.1s]")
	if ok || status != "exit 2 · 0.1s" {
		t.Fatalf("%v %q", ok, status)
	}
}

func TestCommandKind(t *testing.T) {
	cases := map[string]string{"cd x && rg foo": "search", "cat a.go": "read", "ls -la": "list",
		"cat > f <<EOF": "run", "grep x 2>/dev/null": "search", "go test ./...": "run", "echo a >> log": "run"}
	for cmd, want := range cases {
		if got := CommandKind(cmd); got != want {
			t.Errorf("%q: %s, want %s", cmd, got, want)
		}
	}
}

func TestSummaryText(t *testing.T) {
	plain := func(s string) string { return s }
	got := SummaryText([]string{"cat a", "cat b", "make"}, false, plain)
	if got != "Read 2 files, ran 1 shell command" {
		t.Fatal(got)
	}
	if got := SummaryText([]string{"rg x"}, true, plain); got != "Searching for 1 pattern…" {
		t.Fatal(got)
	}
}

func TestPastTense(t *testing.T) {
	cases := map[string]string{"Clarifying the task": "Clarified the task", "Reading and writing files": "Read and " +
		"wrote files", "Planning": "Planned", "Nothing here": "Nothing here", "Rerunning tests": "Reran tests"}
	for in, want := range cases {
		if got := PastTense(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestThreadPrintsRunsOfCommandsAsOneLine(t *testing.T) {
	var out []string
	th := NewThread(NewStyles(Palettes["dark"], nil), 80, true, func(s string) { out = append(out, s) })
	th.User("hello", nil)
	th.Event("tool_start", M{"name": "bash", "args": M{"command": "cat a"}})
	th.Event("tool_end", M{"name": "bash", "args": M{"command": "cat a"}, "result": "x\n[exit 0, 0.1s]"})
	th.Event("tool_start", M{"name": "bash", "args": M{"command": "false"}})
	th.Event("tool_end", M{"name": "bash", "args": M{"command": "false"}, "result": "bad\n[exit 1, 0.1s]"})
	th.Event("stream", M{"event": "response.output_text.delta", "data": M{"delta": "Done **now**.\n"}})
	th.CloseLine()
	text := strings.Join(out, "\n")
	for _, want := range []string{"hello", "Read", "ran", "1 failed", "Done", "now"} {
		if !strings.Contains(text, want) {
			t.Fatalf("no %q in:\n%s", want, text)
		}
	}
}
