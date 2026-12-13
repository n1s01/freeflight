package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/assets"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/session"
	"github.com/n1s01/freeflight/internal/version"
)

const checkTask = "This is a connectivity check of the Freeflight harness. Call the bash tool with command " +
	"'echo freeflight-check && cat check_token.txt' right now, then reply with its output."

// toolOutputs are the results of the tool calls in items, in any of the three formats.
func toolOutputs(items []M, provider string) []string {
	var out []string
	for _, it := range items {
		switch provider {
		case agent.Anthropic:
			if jx.Str(it, "role") == "user" {
				for _, b := range jx.Maps(it["content"]) {
					if jx.Str(b, "type") == "tool_result" {
						out = append(out, jx.Text(b["content"]))
					}
				}
			}
		case agent.Chat:
			if jx.Str(it, "role") == "tool" {
				out = append(out, jx.Text(it["content"]))
			}
		default:
			if jx.Str(it, "type") == "function_call_output" {
				out = append(out, jx.Text(it["output"]))
			}
		}
	}
	return out
}

// cmdCheck is a live check of a provider: its model list, then a tiny agent run that streams, calls bash, carries
// harness status messages across requests and finishes.
func cmdCheck(args []string) int {
	o, ok := parsed(args, map[string]bool{"--provider": true, "--model": true, "--effort": true})
	if !ok {
		return 2
	}
	service := o.arg(0)
	if service == "" {
		service = o.str("--provider", "")
	}
	effort := o.str("--effort", "low")
	overrides := M{}
	if service != "" {
		overrides["service"] = service
	}
	if m := o.str("--model", ""); m != "" {
		overrides["model"] = m
	}
	cwd, _ := os.Getwd()
	cfg := session.NewConfig(cwd, false, overrides)
	if problem := session.CredentialsProblem(cfg); problem != "" {
		errf("%s", problem)
		return 1
	}
	allOK := true
	report := func(passed bool, text string) {
		allOK = allOK && passed
		mark := "✓"
		if !passed {
			mark = "✗"
		}
		fmt.Printf("  %s %s\n", mark, text)
	}
	svc := session.ServiceOf(cfg)
	fmt.Printf("Freeflight %s check: %v at %v\n", version.Version, cfg["provider"], cfg["api_base"])
	if svc == session.ChatGPT {
		fmt.Println("  " + planLine())
		fmt.Println("  This sends a few small requests on your ChatGPT plan.")
	}
	model := jx.Text(cfg["model"])
	if svc != "" {
		listed, err := session.Models(svc, true)
		if err != nil {
			report(false, "listing models failed: "+err.Error())
			return 1
		}
		var ids []string
		found := false
		for _, m := range listed {
			ids = append(ids, m.ID)
			found = found || m.ID == model
		}
		shown := ids
		if len(shown) > 12 {
			shown = shown[:12]
		}
		state := "is not one of them"
		if found {
			state = "is one of them"
		}
		report(found, fmt.Sprintf("%d models listed (%s); %s %s", len(ids), strings.Join(shown, ", "), model, state))
	}
	fmt.Printf("  model for the run: %s (reasoning effort %s)\n", model, effort)
	td, err := os.MkdirTemp("", "freeflight-check-")
	if err != nil {
		errf("%v", err)
		return 1
	}
	defer os.RemoveAll(td)
	sdir, work := filepath.Join(td, "session"), filepath.Join(td, "work")
	_ = os.MkdirAll(sdir, 0o755)
	_ = os.MkdirAll(work, 0o755)
	_ = os.WriteFile(filepath.Join(work, "check_token.txt"), []byte("ok\n"), 0o644)
	_ = os.WriteFile(filepath.Join(sdir, "prompt.md"), []byte(assets.Prompt), 0o644)
	_ = os.WriteFile(filepath.Join(sdir, "task.md"), []byte(session.ContextBlock(work, false)+checkTask+"\n"), 0o644)
	run := jx.Copy(cfg)
	run["reasoning_effort"], run["max_turns"], run["workdir"] = effort, 6, work
	if _, err := fsx.WriteJSON(filepath.Join(sdir, "config.json"), run); err != nil {
		errf("%v", err)
		return 1
	}
	events := map[string]int{}
	a := agent.New(sdir)
	a.LogToStderr = false
	a.StreamListener = func(kind string, _ M) { events[kind]++ }
	rc, err := a.Run()
	if err != nil {
		report(false, "agent run: "+err.Error())
		return 1
	}
	done := a.Meta.Status == "done"
	detail := ""
	if !done {
		detail = " — " + clipRunes(a.Meta.FinishSummary, 600)
	}
	report(done, fmt.Sprintf("agent run: status %s after %d model calls%s", a.Meta.Status, a.Meta.ModelCalls, detail))
	total := 0
	for _, n := range events {
		total += n
	}
	report(events["response.completed"] >= 1 && events["response.output_item.done"] >= 1,
		fmt.Sprintf("streaming: %d completed responses, %d events", events["response.completed"], total))
	used := false
	for _, out := range toolOutputs(session.TranscriptItems(sdir), jx.Str(run, "provider")) {
		used = used || strings.Contains(out, "freeflight-check")
	}
	report(used, "function tool call (bash) accepted and executed")
	report(done && a.Meta.ModelCalls >= 2,
		fmt.Sprintf("multi-turn tool + status round trip accepted (%d model calls)", a.Meta.ModelCalls))
	fmt.Printf("  tokens: input %s (cached %s), output %s\n", agent.Commas(a.Meta.InputTokens),
		agent.Commas(a.Meta.CachedTokens), agent.Commas(a.Meta.OutputTokens))
	if allOK && rc == 0 {
		fmt.Println("All checks passed.")
		return 0
	}
	fmt.Println("Some checks failed.")
	return 1
}

func runtimeOS() string   { return goos }
func runtimeArch() string { return goarch }

var goos, goarch = runtime.GOOS, runtime.GOARCH
