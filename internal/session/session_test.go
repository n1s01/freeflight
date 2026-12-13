package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/n1s01/freeflight/internal/fsx"
)

func TestCreateWritesTheSessionDirectory(t *testing.T) {
	t.Setenv("FREEFLIGHT_HOME", t.TempDir())
	cwd := t.TempDir()
	d, err := Create(cwd, CreateOptions{Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	prompt, _ := os.ReadFile(filepath.Join(d, "prompt.md"))
	if !strings.HasSuffix(string(prompt), InteractiveNote) {
		t.Fatal("interactive note missing from prompt.md")
	}
	cfg := fsx.ReadObject(filepath.Join(d, "config.json"))
	if cfg["project_instructions"] != false || cfg["model"] == nil {
		t.Fatalf("config %v", cfg)
	}
	in, ok := ReadInfo(d)
	if !ok || in.Cwd != cwd || in.Project != cwd || !in.Interactive {
		t.Fatalf("info %+v", in)
	}
	if Find(in.ID[:15]) != d {
		t.Fatalf("find by prefix")
	}
}

func TestForkCopiesTheConversation(t *testing.T) {
	t.Setenv("FREEFLIGHT_HOME", t.TempDir())
	d, err := Create(t.TempDir(), CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	items := []M{{"role": "user", "content": "hello there"}}
	if _, err := fsx.WriteJSON(filepath.Join(d, "transcript.json"), M{"items": items}); err != nil {
		t.Fatal(err)
	}
	f, err := Fork(d, items)
	if err != nil || f == d {
		t.Fatalf("fork %v", err)
	}
	if got := FirstUserText(f); got != "hello there" {
		t.Fatalf("first user text %q", got)
	}
}

func TestSearchRanksSubsequences(t *testing.T) {
	listed := []Model{{Service: "chatgpt", ID: "gpt-6.1-sol", Name: "GPT-6.1 Sol"},
		{Service: "opencode-go", ID: "kimi-k3", Name: "Kimi K3"}}
	got := Search("kimi", listed)
	if len(got) == 0 || got[0] != 1 {
		t.Fatalf("search %v", got)
	}
}

func TestFrontMatter(t *testing.T) {
	fm := FrontMatter("---\nname: x\ndescription: does y\n---\nbody")
	if fm["name"] != "x" || fm["description"] != "does y" {
		t.Fatalf("%v", fm)
	}
}

func TestCleanTitle(t *testing.T) {
	if got := CleanTitle("\"Fix the login bug.\"\n"); got == "" || strings.Contains(got, "\"") {
		t.Fatalf("title %q", got)
	}
}
