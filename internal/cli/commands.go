package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/mcp"
	"github.com/n1s01/freeflight/internal/opencode"
	"github.com/n1s01/freeflight/internal/session"
	"github.com/n1s01/freeflight/internal/version"
	"golang.org/x/term"
)

func parsed(args []string, spec map[string]bool) (opts, bool) {
	spec["-h|--help"] = false
	o, err := parseOpts(args, spec)
	if err != nil {
		errf("%v", err)
		return o, false
	}
	return o, true
}

func serviceArg(o opts, def string) (string, bool) {
	s := o.arg(0)
	if s == "" {
		return def, true
	}
	if _, ok := session.ServiceNames[s]; !ok {
		errf("unknown provider %q: chatgpt or opencode", s)
		return "", false
	}
	return s, true
}

func planLine() string { return "Using ChatGPT plan · Manage usage: " + auth.UsageURL }

// remoteSignIn: on a machine reached over SSH, or in a container, the browser that signs in is on another
// computer, and the sign-in ends at 127.0.0.1 on this one, which that browser cannot reach.
func remoteSignIn(port int) string {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
		return fmt.Sprintf("This is a remote machine: the sign-in ends at 127.0.0.1:%d here. Forward that port "+
			"from your own computer first (ssh -L %d:127.0.0.1:%d <this host>), then open the link there.", port, port,
			port)
	}
	for _, p := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(p); err == nil {
			return fmt.Sprintf("This is a container: the sign-in ends at 127.0.0.1:%d inside it, which your "+
				"browser cannot reach. Sign in on your own machine instead (see docs/container.md), or publish the "+
				"port.", port)
		}
	}
	return ""
}

func connectedNow(service string, def bool) {
	if c := session.Connected(); def || (len(c) == 1 && c[0] == service) {
		_ = session.SetDefault(service, "")
		fmt.Printf("New sessions use %s.\n", session.ServiceNames[service])
	}
}

func cmdLogin(args []string) int {
	o, ok := parsed(args, map[string]bool{"--default": false, "--no-browser": false, "--new-account": false,
		"--port": true, "--key": false})
	if !ok {
		return 2
	}
	service, ok := serviceArg(o, session.ChatGPT)
	if !ok {
		return 2
	}
	if service == session.OpenCode && !o.has("--key") {
		open := auth.OpenURL
		if o.has("--no-browser") {
			open = nil
		}
		acct, err := opencode.SignIn(func(page, code string) {
			fmt.Printf("Open %s\nand confirm the code %s.\nWaiting for the confirmation…\n", page, code)
		}, open)
		if err != nil {
			errf("Sign-in failed: %v", err)
			return 1
		}
		who := jx.Str(acct, "email")
		if org := jx.Str(acct, "org_name"); org != "" {
			who += " (" + org + ")"
		}
		fmt.Printf("Signed in to OpenCode as %s.\n", who)
		if os.Getenv(opencode.KeyEnv) != "" {
			fmt.Printf("%s is set, and a key in the environment is used before the sign-in.\n", opencode.KeyEnv)
		}
		printUsage()
		connectedNow(session.OpenCode, o.has("--default"))
		return 0
	}
	if service == session.OpenCode {
		var key string
		if term.IsTerminal(int(os.Stdin.Fd())) {
			fmt.Fprint(os.Stderr, "OpenCode Go key (not shown): ")
			raw, _ := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			key = string(raw)
		} else {
			key, _ = bufio.NewReader(os.Stdin).ReadString('\n')
		}
		key = strings.TrimSpace(key)
		if key == "" {
			errf("No key given; nothing was saved.")
			return 1
		}
		problem, err := opencode.CheckKey(key)
		if err != nil {
			errf("Could not reach OpenCode Go to check the key (%v); saving it unchecked.", err)
			problem = ""
		}
		if problem != "" {
			errf("%s Nothing was saved.", problem)
			return 1
		}
		store := auth.NewStore()
		if _, err := store.SetAPIKey(opencode.KeyEnv, key); err != nil {
			errf("%v", err)
			return 1
		}
		fmt.Printf("OpenCode Go key saved in %s.\n", store.Path)
		connectedNow(session.OpenCode, o.has("--default"))
		return 0
	}
	port := auth.DefaultPort
	if p := o.str("--port", ""); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			errf("--port: a number")
			return 2
		}
		port = n
	}
	store := auth.NewStore()
	hint := remoteSignIn(port)
	if hint != "" {
		errf("%s", hint)
	}
	opt := auth.LoginOptions{NewAccount: o.has("--new-account"), Port: port,
		Notify: func(s string) { fmt.Println(s) }}
	if o.has("--no-browser") || hint != "" {
		opt.OpenBrowser = func(string) {}
	}
	acct, first, err := auth.Login(store, opt)
	if err != nil {
		errf("Sign-in failed: %v", err)
		return 1
	}
	who := jx.Str(acct, "email")
	if who == "" {
		who = jx.Str(acct, "subject")
	}
	fmt.Printf("Signed in with ChatGPT as %s.\n", who)
	if !jx.Truthy(acct["plan_usage"]) {
		fmt.Println("Plan usage was not granted, so Freeflight cannot use your ChatGPT plan with this sign-in. Run " +
			"`freeflight login` again and allow it.")
		return 1
	}
	if first {
		fmt.Printf("\nYou're using your ChatGPT plan\nFreeflight's requests count toward your ChatGPT plan usage. "+
			"You can cap Freeflight's weekly share or check your usage at %s\n\n", auth.UsageURL)
	}
	fmt.Println(planLine())
	connectedNow(session.ChatGPT, o.has("--default"))
	return 0
}

func cmdLogout(args []string) int {
	o, ok := parsed(args, map[string]bool{})
	if !ok {
		return 2
	}
	service, ok := serviceArg(o, session.ChatGPT)
	if !ok {
		return 2
	}
	store := auth.NewStore()
	if service == session.OpenCode {
		signedIn := opencode.SignOut()
		keyed, _ := store.SetAPIKey(opencode.KeyEnv, "")
		switch {
		case signedIn && keyed:
			fmt.Println("Signed out of OpenCode and removed the saved OpenCode Go key.")
		case signedIn:
			fmt.Println("Signed out of OpenCode.")
		case keyed:
			fmt.Println("Removed the saved OpenCode Go key.")
		default:
			fmt.Println("Not connected to OpenCode.")
		}
		return 0
	}
	if !store.HasLogin() {
		fmt.Println("Not signed in with ChatGPT.")
		return 0
	}
	if auth.Logout(store) {
		fmt.Println("Signed out of ChatGPT.")
	} else {
		fmt.Println("Signed out of ChatGPT here; revocation was not confirmed.")
	}
	return 0
}

// printUsage shows OpenCode Go's allowance and spend, indented under the connection line.
func printUsage() {
	u, err := opencode.FetchUsage()
	if err != nil {
		fmt.Printf("  usage unavailable: %v\n", err)
		return
	}
	for _, r := range u.Rows(time.Now()) {
		fmt.Printf("  %-12s %s\n", r[0]+":", r[1])
	}
}

func cmdStatus(args []string) int {
	store := auth.NewStore()
	acct := store.Active()
	if acct != nil && jx.Truthy(acct["refresh_token"]) {
		who := jx.Str(acct, "email")
		if who == "" {
			who = jx.Str(acct, "subject")
		}
		fmt.Println("Signed in with ChatGPT as " + who)
		if jx.Truthy(acct["plan_usage"]) {
			fmt.Println(planLine())
		} else {
			fmt.Println("Plan usage is not enabled for this sign-in; run `freeflight login` again and allow it.")
		}
	} else {
		fmt.Println("ChatGPT: not connected (`freeflight login`).")
	}
	if acct := opencode.Account(); acct != nil {
		who := jx.Str(acct, "email")
		if org := jx.Str(acct, "org_name"); org != "" {
			who += " (" + org + ")"
		}
		fmt.Println("OpenCode: signed in as " + who)
	}
	if auth.APIKey(opencode.KeyEnv) != "" {
		where := "saved"
		if os.Getenv(opencode.KeyEnv) != "" {
			where = "in the environment"
		}
		fmt.Println("OpenCode Go: key " + where)
	}
	if opencode.Connected() {
		printUsage()
	} else {
		fmt.Println("OpenCode Go: not connected (`freeflight login opencode`).")
	}
	have := session.Connected()
	def := jx.Str(session.LoadSettings(), "service")
	if def == "" {
		def = session.ChatGPT
		if len(have) > 0 {
			def = have[0]
		}
	}
	name := session.ServiceNames[def]
	if name == "" {
		name = def
	}
	fmt.Println("Provider of new sessions: " + name)
	fmt.Println("Credentials: " + store.Path)
	if len(have) == 0 {
		return 1
	}
	return 0
}

func cmdModels(args []string) int {
	o, ok := parsed(args, map[string]bool{"--provider": true, "--sync": false, "--catalog-url": true})
	if !ok {
		return 2
	}
	if o.has("--sync") {
		n, err := session.SyncCatalog(o.str("--catalog-url", ""), 30*time.Second)
		if err != nil {
			errf("Could not sync model catalog: %v", err)
			return 1
		}
		if n > 0 {
			fmt.Printf("Synced %d model entries into %s.\n", n, filepath.Join(fsx.Home(), "models.json"))
		} else {
			fmt.Println("Catalog sync is disabled (`model_catalog_url` is empty/null) or returned no entries.")
		}
		return 0
	}
	wanted := session.Connected()
	if p := o.str("--provider", ""); p != "" {
		if _, ok := session.ServiceNames[p]; !ok {
			errf("--provider: chatgpt or opencode")
			return 2
		}
		wanted = []string{p}
	}
	if len(wanted) == 0 {
		errf("No provider is connected: `freeflight login` or `freeflight login opencode`.")
		return 1
	}
	var listed []session.Model
	failed := false
	for _, s := range wanted {
		models, err := session.Models(s, true)
		if err != nil {
			errf("%s: %v", session.ServiceNames[s], err)
			failed = true
		}
		listed = append(listed, models...)
	}
	group := ""
	for _, i := range session.Search(strings.Join(o.pos, " "), listed) {
		m := listed[i]
		if m.Service != group {
			group = m.Service
			fmt.Printf("%s (--provider %s)\n", session.ServiceNames[group], group)
		}
		fmt.Printf("  %-36s %s\n", m.ID, m.Name)
	}
	if failed {
		return 1
	}
	return 0
}

func cmdSessions(args []string) int {
	o, ok := parsed(args, map[string]bool{"--all": false, "--limit": true, "-o|--output": true, "--html": false,
		"-y|--yes": false})
	if !ok {
		return 2
	}
	action := o.arg(0)
	if action == "" {
		action = "list"
	}
	switch action {
	case "export", "rm":
		id := o.arg(1)
		d := ""
		if id != "" {
			d = session.Find(id)
		}
		if d == "" {
			errf("No single session matches %q (see `freeflight sessions`).", id)
			return 1
		}
		if action == "export" {
			out := o.str("--output", "")
			low := strings.ToLower(out)
			var text string
			if o.has("--html") || strings.HasSuffix(low, ".html") || strings.HasSuffix(low, ".htm") {
				text = session.ExportHTML(d)
			} else {
				text = session.ExportMarkdown(d, 0)
			}
			if out != "" {
				if err := os.WriteFile(out, []byte(text), 0o644); err != nil {
					errf("%v", err)
					return 1
				}
				fmt.Println("Exported to " + out)
			} else {
				fmt.Println(text)
			}
			return 0
		}
		if !o.has("--yes") {
			in, _ := session.ReadInfo(d)
			title := in.Title
			if title == "" {
				title = "untitled"
			}
			fmt.Printf("Delete session %s (%s)? [y/N] ", filepath.Base(d), title)
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			if strings.ToLower(strings.TrimSpace(line)) != "y" {
				return 1
			}
		}
		if err := os.RemoveAll(d); err != nil {
			errf("%v", err)
			return 1
		}
		_ = os.RemoveAll(agent.TraceDir(d))
		fmt.Println("Deleted " + filepath.Base(d))
		return 0
	case "list":
	default:
		errf("sessions: list, export or rm")
		return 2
	}
	limit := 30
	if v := o.str("--limit", ""); v != "" {
		limit, _ = strconv.Atoi(v)
	}
	rows := session.All()
	cwd, _ := os.Getwd()
	if !o.has("--all") {
		var here []session.Info
		for _, r := range rows {
			if r.Cwd == cwd {
				here = append(here, r)
			}
		}
		rows = here
	}
	for i, r := range rows {
		if i >= limit {
			break
		}
		where := ""
		if o.has("--all") {
			where = "  " + r.Cwd
		}
		title := r.Title
		if title == "" {
			title = "(untitled)"
		}
		in, _ := jx.Float(r.Meta["input_tokens"])
		fmt.Printf("%s  %s  %4d calls  %6.2fM in  %s%s\n", r.ID, r.Updated.Format("2006-01-02 15:04"),
			jx.Int(r.Meta["model_calls"]), in/1e6, clipRunes(title, 60), where)
	}
	if len(rows) == 0 {
		if o.has("--all") {
			fmt.Println("No sessions yet.")
		} else {
			fmt.Println("No sessions here yet.")
		}
	}
	return 0
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func cmdTrace(args []string) int {
	o, ok := parsed(args, map[string]bool{"--request": true, "--verify": false, "-o|--output": true})
	if !ok {
		return 2
	}
	d := ""
	if id := o.arg(0); id != "" {
		d = session.Find(id)
		if d == "" {
			errf("No single session matches %q (see `freeflight sessions`).", id)
			return 1
		}
	} else {
		cwd, _ := os.Getwd()
		if here := session.ForCwd(cwd, false); len(here) > 0 {
			d = here[0].Dir
		} else {
			errf("No session here yet (pass a session ID).")
			return 1
		}
	}
	dir := agent.TraceDir(d)
	r := agent.ReadTrace(dir)
	if len(r.Order) == 0 {
		errf("%s has no call trace: sessions record one from this version of Freeflight on.", filepath.Base(d))
		return 1
	}
	if v := o.str("--request", ""); v != "" {
		n, err := strconv.Atoi(v)
		if _, known := r.Requests[n]; err != nil || !known {
			errf("No request %s; this session has 1 to %d.", v, r.Order[len(r.Order)-1])
			return 1
		}
		raw, _ := json.MarshalIndent(r.Body(n), "", " ")
		text := string(raw) + "\n"
		if out := o.str("--output", ""); out != "" {
			if err := os.WriteFile(out, []byte(text), 0o644); err != nil {
				errf("%v", err)
				return 1
			}
			note := ""
			if !r.Check(n) {
				note = " (it does NOT match the recorded hash)"
			}
			fmt.Printf("Request %d written to %s%s\n", n, out, note)
		} else {
			fmt.Print(text)
		}
		return 0
	}
	if o.has("--verify") {
		var bad []string
		for _, n := range r.Order {
			if !r.Check(n) {
				bad = append(bad, strconv.Itoa(n))
			}
		}
		note := ""
		if len(bad) > 0 {
			note = "; these do not: " + strings.Join(bad, ", ")
		}
		fmt.Printf("%d of %d requests rebuild exactly as sent%s\n", len(r.Order)-len(bad), len(r.Order), note)
		if len(bad) > 0 {
			return 1
		}
		return 0
	}
	edits := map[int][]M{}
	for _, ev := range r.Edits {
		t := jx.Int(ev["turn"])
		edits[t] = append(edits[t], ev)
	}
	failed := 0
	for _, rs := range r.Responses {
		for _, x := range rs {
			if !jx.Truthy(x["ok"]) {
				failed++
			}
		}
	}
	nEdits := len(r.Edits)
	fmt.Printf("%s · %d requests (%d failed) · %d context edits · trace %.1f MB\n", filepath.Base(d), len(r.Order),
		failed, nEdits, float64(dirBytes(dir))/1e6)
	fmt.Printf("%4s  %4s  %5s  %4s  outcome\n", "#", "turn", "items", "new")
	for _, n := range r.Order {
		rec := r.Requests[n]
		turn := jx.Int(rec["turn"])
		for _, ev := range edits[turn-1] { // an edit recorded in turn t is first sent with turn t + 1
			fmt.Printf("      edit (%s): %d items removed, %d written, %d in the transcript after it\n",
				jx.Str(ev, "when"), len(jx.List(ev, "removed")), len(jx.List(ev, "added")), len(jx.List(ev, "after")))
		}
		delete(edits, turn-1)
		what := "no outcome (cut short)"
		if outs := r.Responses[n]; len(outs) > 0 {
			last := outs[len(outs)-1]
			u := jx.Map(last, "usage")
			if jx.Truthy(last["ok"]) {
				what = fmt.Sprintf("ok · %s in, %s out", agent.Commas(jx.Int(u["input_tokens"])),
					agent.Commas(jx.Int(u["output_tokens"])))
			} else {
				why := jx.Text(last["status"])
				if why == "" || last["status"] == nil {
					why = jx.Str(last, "error_type")
				}
				if why == "" {
					why = "no answer"
				}
				what = "failed: " + why
			}
		}
		fmt.Printf("%4d  %4d  %5d  %4d  %s\n", n, turn, jx.Int(rec["items"]), len(jx.List(rec, "add")), what)
	}
	fmt.Println("freeflight trace ID --request N prints a request exactly as sent; --verify checks them all.")
	return 0
}

func cmdSkills(args []string) int {
	cwd, _ := os.Getwd()
	t := session.Trust(cwd)
	trusted := t != nil && *t
	found := session.Skills(cwd, trusted)
	for _, s := range found {
		fmt.Printf("%s  %s\n    %s\n", s.Name, clipRunes(s.Description, 100), s.Path)
	}
	if len(found) == 0 {
		fmt.Println("No skills. A skill is a directory with a SKILL.md that opens with `name:` and `description:`, in:")
		for _, d := range session.SkillDirs(cwd, trusted) {
			fmt.Println("  " + d)
		}
	}
	if !trusted {
		fmt.Println("This folder is not trusted, so its own skills are left out.")
	}
	return 0
}

var serverName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func cmdMCP(args []string) int {
	o, ok := parsed(args, map[string]bool{"--url": true, "--header": true, "--env": true, "--persistent": false,
		"--json": false, "--timeout": true})
	if !ok {
		return 2
	}
	settings, err := session.ReadSettings()
	if err != nil {
		errf("%v", err)
		return 2
	}
	raw := jx.Map(settings, "mcp_servers")
	known := session.MCPServers(settings)
	action := o.arg(0)
	if action == "" {
		action = "list"
	}
	name := o.arg(1)
	switch action {
	case "list":
		names := sortedKeys(known)
		for _, n := range names {
			tag := ""
			if jx.Truthy(known[n]["persistent"]) {
				tag = " (persistent)"
			}
			fmt.Printf("%s  %s%s\n", n, mcp.Describe(known[n]), tag)
		}
		if len(names) == 0 {
			fmt.Println("No MCP servers. Add one with `freeflight mcp add NAME -- COMMAND [ARGS...]` or " +
				"`freeflight mcp add NAME --url URL`.")
		}
		return 0
	case "add":
		pairs := map[string]M{}
		for kind, items := range map[string][]string{"env": o.all("--env"), "headers": o.all("--header")} {
			pairs[kind] = M{}
			for _, it := range items {
				k, v, ok := strings.Cut(it, "=")
				if !ok {
					errf("%q is not NAME=VALUE.", it)
					return 2
				}
				pairs[kind][k] = v
			}
		}
		if !serverName.MatchString(name) {
			errf("A server's name is letters, digits, `_`, `.` and `-`.")
			return 2
		}
		url := o.str("--url", "")
		if (url != "") == (len(o.rest) > 0) {
			errf("Give either --url URL or, after `--`, the command that starts the server.")
			return 2
		}
		var spec M
		if url != "" {
			spec = M{"url": url}
			if len(pairs["headers"]) > 0 {
				spec["headers"] = pairs["headers"]
			}
		} else {
			rest := make([]any, 0, len(o.rest)-1)
			for _, a := range o.rest[1:] {
				rest = append(rest, a)
			}
			spec = M{"command": o.rest[0], "args": rest}
			if len(pairs["env"]) > 0 {
				spec["env"] = pairs["env"]
			}
			if o.has("--persistent") {
				spec["persistent"] = true
			}
		}
		next := M{}
		for k, v := range raw {
			next[k] = v
		}
		next[name] = spec
		if err := session.SaveSetting("mcp_servers", next); err != nil {
			errf("%v", err)
			return 1
		}
		fmt.Printf("Added %s: %s\nNew sessions are told about it; `freeflight mcp tools %s` checks that it "+
			"answers.\n", name, mcp.Describe(spec), name)
		return 0
	case "remove":
		if _, ok := raw[name]; !ok {
			errf("No MCP server is called %q.", name)
			return 1
		}
		next := M{}
		for k, v := range raw {
			if k != name {
				next[k] = v
			}
		}
		if err := session.SaveSetting("mcp_servers", next); err != nil {
			errf("%v", err)
			return 1
		}
		fmt.Println("Removed " + name + ".")
		return 0
	case "tools", "call":
	default:
		errf("mcp: list, add, remove, tools or call")
		return 2
	}
	spec, ok := known[name]
	if !ok {
		names := sortedKeys(known)
		if len(names) > 0 {
			errf("No MCP server is called %q; there are: %s.", name, strings.Join(names, ", "))
		} else {
			errf("No MCP server is called %q; none is set up (`freeflight mcp add`).", name)
		}
		return 2
	}
	timeout := 120 * time.Second
	if v := o.str("--timeout", ""); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			errf("--timeout: seconds")
			return 2
		}
		timeout = time.Duration(f * float64(time.Second))
	}
	var arguments M
	if action == "call" {
		text := o.arg(3)
		if text == "-" {
			b, _ := io.ReadAll(os.Stdin)
			text = string(b)
		}
		if strings.TrimSpace(text) == "" {
			text = "{}"
		}
		var v any
		if err := json.Unmarshal([]byte(text), &v); err != nil {
			errf("The arguments are not valid JSON (%v).", err)
			return 2
		}
		m, isObj := v.(map[string]any)
		if !isObj {
			errf(`The arguments must be a JSON object, e.g. '{"path": "README.md"}'.`)
			return 2
		}
		arguments = m
	}
	client, err := mcp.Open(name, spec, timeout)
	if err != nil {
		errf("%s: %v", name, err)
		return 1
	}
	defer client.Close()
	if action == "call" {
		result, err := client.Call(o.arg(2), arguments)
		if err != nil {
			errf("%s: %v", name, err)
			return 1
		}
		fmt.Println(mcp.ResultText(result, ""))
		if jx.Truthy(result["isError"]) {
			return 1
		}
		return 0
	}
	tools, err := client.Tools()
	if err != nil {
		errf("%s: %v", name, err)
		return 1
	}
	switch tool := o.arg(2); {
	case o.has("--json"):
		raw, _ := json.MarshalIndent(tools, "", " ")
		fmt.Println(string(raw))
	case tool != "":
		for _, t := range tools {
			if jx.Str(t, "name") == tool {
				schema, _ := json.MarshalIndent(orObject(t["inputSchema"]), "", " ")
				fmt.Printf("%s\n%s\n\nInput schema:\n%s\n", tool, strings.TrimSpace(jx.Text(t["description"])), schema)
				return 0
			}
		}
		var names []string
		for _, t := range tools {
			names = append(names, jx.Str(t, "name"))
		}
		errf("%s has no tool %q; it has: %s.", name, tool, strings.Join(names, ", "))
		return 1
	default:
		for _, t := range tools {
			first := strings.SplitN(strings.TrimSpace(jx.Text(t["description"])), "\n", 2)[0]
			fmt.Printf("%s  %s\n", jx.Str(t, "name"), clipRunes(first, 160))
		}
		if len(tools) == 0 {
			fmt.Println(name + " offers no tools.")
		}
	}
	return 0
}

func orObject(v any) any {
	if v == nil {
		return M{}
	}
	return v
}

func sortedKeys(m map[string]M) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func cmdStats(args []string) int {
	o, ok := parsed(args, map[string]bool{"--days": true, "--by-model": false})
	if !ok {
		return 2
	}
	days := 7.0
	if v := o.str("--days", ""); v != "" {
		days, _ = strconv.ParseFloat(v, 64)
	}
	cutoff := time.Now().Add(-time.Duration(days * 24 * float64(time.Hour)))
	type row struct {
		calls, in, cached, out int
		cost                   float64
		sessions               int
	}
	by := map[string]*row{}
	for _, s := range session.All() {
		if s.Updated.Before(cutoff) || s.Meta == nil {
			continue
		}
		key := "Freeflight"
		if o.has("--by-model") {
			cfg := fsx.ReadObject(filepath.Join(s.Dir, "config.json"))
			key = fmt.Sprintf("Freeflight · %v", cfg["model"])
		}
		r := by[key]
		if r == nil {
			r = &row{}
			by[key] = r
		}
		cost, _ := jx.Float(s.Meta["cost_usd"])
		r.calls += jx.Int(s.Meta["model_calls"])
		r.in += jx.Int(s.Meta["input_tokens"])
		r.cached += jx.Int(s.Meta["cached_tokens"])
		r.out += jx.Int(s.Meta["output_tokens"])
		r.cost += cost
		r.sessions++
	}
	fmt.Printf("Token use in the last %g days (Freeflight sessions)\n", days)
	keys := make([]string, 0, len(by))
	for k := range by {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := by[k]
		fmt.Printf("  %-40s %4d sessions  %6d calls  in %8s (cached %s)  out %8s  ≈$%.2f\n", k, r.sessions, r.calls,
			session.Kfmt(float64(r.in)), session.Kfmt(float64(r.cached)), session.Kfmt(float64(r.out)), r.cost)
	}
	if len(by) == 0 {
		fmt.Println("Nothing recorded in this period.")
	}
	return 0
}

func dirBytes(path string) int64 {
	var total int64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func fmtBytes(n int64) string {
	f := float64(n)
	for _, unit := range []string{"B", "KB", "MB", "GB"} {
		if f < 1024 || unit == "GB" {
			if unit == "B" {
				return fmt.Sprintf("%d B", n)
			}
			return fmt.Sprintf("%.1f %s", f, unit)
		}
		f /= 1024
	}
	return fmt.Sprintf("%d B", n)
}

// proxyDisplay removes user information from a proxy URL before it is shown in a support diagnostic.
func proxyDisplay(value string) string {
	start := 0
	if m := regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://`).FindStringIndex(value); m != nil {
		start = m[1]
	}
	// Up to the last "@": a password may hold "#", "?", "/" or "@" without being encoded.
	if at := strings.LastIndex(value, "@"); at >= start {
		return value[:start] + "***" + value[at:]
	}
	return value
}

func cmdDoctor(args []string) int {
	ok := true
	row := func(passed *bool, label, detail string) {
		mark := "!"
		if passed != nil {
			mark = "✓"
			if !*passed {
				mark, ok = "✗", false
			}
		}
		fmt.Printf("  %s %-16s %s\n", mark, label, detail)
	}
	yes, no := true, false
	pass := func(b bool) *bool {
		if b {
			return &yes
		}
		return &no
	}
	fmt.Printf("Freeflight %s doctor (%s/%s)\n", version.Version, runtimeOS(), runtimeArch())
	if git, err := exec.LookPath("git"); err == nil {
		out, _ := exec.Command(git, "--version").Output()
		row(&yes, "git", strings.TrimSpace(string(out)))
	} else {
		row(nil, "git", "not found (/undo snapshots disabled)")
	}
	shell, err := exec.LookPath("bash")
	if err != nil {
		shell, err = exec.LookPath("sh")
	}
	if err != nil {
		shell = "neither bash nor sh found on PATH"
	}
	row(pass(err == nil), "shell", shell)
	cwd, _ := os.Getwd()
	problem := session.CredentialsProblem(session.NewConfig(cwd, true, nil))
	if problem == "" {
		row(&yes, "credentials", "configured")
	} else {
		row(&no, "credentials", "not configured — run `freeflight login` or set an API key")
	}
	home := fsx.Home()
	for _, name := range []string{"auth.json"} {
		fp := filepath.Join(home, name)
		if st, err := os.Stat(fp); err == nil {
			mode := st.Mode().Perm()
			safe := mode&0o077 == 0
			detail := fmt.Sprintf("mode %#o", mode)
			if !safe {
				detail += fmt.Sprintf(" (too open; run `chmod 600 %s`)", fp)
			}
			row(pass(safe), name, detail)
		}
	}
	var proxies []string
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY"} {
		if v := os.Getenv(k); v != "" {
			proxies = append(proxies, k+"="+proxyDisplay(v))
		}
	}
	if len(proxies) == 0 {
		proxies = []string{"none"}
	}
	row(&yes, "proxy", strings.Join(proxies, ", "))
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "unset"
	}
	row(&yes, "tools", "editor="+editor)
	var total int64
	var parts []string
	for _, name := range []string{"sessions", "trace", "snapshots", "trash"} {
		n := dirBytes(filepath.Join(home, name))
		total += n
		if n > 0 {
			parts = append(parts, name+" "+fmtBytes(n))
		}
	}
	detail := "0 B (empty)"
	if len(parts) > 0 {
		detail = fmt.Sprintf("%s (%s)", fmtBytes(total), strings.Join(parts, ", "))
	}
	if total > 1e9 {
		row(nil, "disk", detail+" — run `freeflight gc`")
	} else {
		row(&yes, "disk", detail)
	}
	if ok {
		return 0
	}
	return 1
}

func cmdGC(args []string) int {
	o, ok := parsed(args, map[string]bool{"--days": true, "--dry-run": false})
	if !ok {
		return 2
	}
	days := 30.0
	if v := o.str("--days", ""); v != "" {
		days, _ = strconv.ParseFloat(v, 64)
	}
	home := fsx.Home()
	cutoff := time.Now().Add(-time.Duration(max(days, 0) * 24 * float64(time.Hour)))
	dry := o.has("--dry-run")
	var freed int64
	var actions []string
	remove := func(path, label string) {
		n := dirBytes(path)
		freed += n
		verb := "removed"
		if dry {
			verb = "would remove"
		}
		actions = append(actions, fmt.Sprintf("  %s %s (%s)", verb, label, fmtBytes(n)))
		if !dry {
			_ = os.RemoveAll(path)
		}
	}
	trashed := map[string]bool{}
	entries, _ := os.ReadDir(filepath.Join(home, "trash"))
	for _, e := range entries {
		p := filepath.Join(home, "trash", e.Name())
		st, err := os.Stat(filepath.Join(p, ".trashed-at"))
		if err != nil {
			st, err = os.Stat(p)
		}
		if err != nil {
			continue
		}
		if st.ModTime().Before(cutoff) {
			remove(p, "trash/"+e.Name())
			continue
		}
		// A session in the trash can still be moved back, so its trace stays with it.
		trashed[e.Name()] = true
		if i := strings.LastIndex(e.Name(), "-"); i > 0 && len(e.Name())-i-1 == 10 {
			if _, err := strconv.Atoi(e.Name()[i+1:]); err == nil {
				trashed[e.Name()[:i]] = true
			}
		}
	}
	known := map[string]bool{}
	sessions, _ := os.ReadDir(session.SessionsDir())
	for _, e := range sessions {
		if e.IsDir() {
			known[e.Name()] = true
		}
	}
	traces, _ := os.ReadDir(filepath.Join(home, "trace"))
	for _, e := range traces {
		if e.IsDir() && !known[e.Name()] && !trashed[e.Name()] {
			remove(filepath.Join(home, "trace", e.Name()), "trace/"+e.Name()+" (orphaned)")
		}
	}
	for _, e := range sessions {
		dir := filepath.Join(session.SessionsDir(), e.Name())
		outs := filepath.Join(dir, "log", "outputs")
		list, err := os.ReadDir(outs)
		if err != nil || len(list) == 0 {
			continue
		}
		st, err := os.Stat(filepath.Join(dir, ".state", "meta.json"))
		if err != nil {
			st, err = os.Stat(dir)
		}
		if err == nil && st.ModTime().Before(cutoff) {
			remove(outs, "sessions/"+e.Name()+"/log/outputs")
		}
	}
	repos, _ := os.ReadDir(filepath.Join(home, "snapshots"))
	for _, e := range repos {
		repo := filepath.Join(home, "snapshots", e.Name())
		if raw, err := os.ReadFile(filepath.Join(repo, "workdir")); err == nil {
			target := strings.TrimSpace(string(raw))
			st, _ := os.Stat(repo)
			// An unmounted drive looks like a deleted project, so the repo also has to be old.
			if _, err := os.Stat(target); os.IsNotExist(err) && st != nil && st.ModTime().Before(cutoff) {
				remove(repo, "snapshots/"+e.Name()+" (missing workdir)")
				continue
			}
		}
		if _, err := os.Stat(filepath.Join(repo, "HEAD")); err == nil && !dry {
			_ = exec.Command("git", "--git-dir="+repo, "gc", "--auto", "--quiet").Run()
		}
	}
	if len(actions) > 0 {
		fmt.Println(strings.Join(actions, "\n"))
		verb := "Freed"
		if dry {
			verb = "Would free"
		}
		fmt.Printf("%s %s.\n", verb, fmtBytes(freed))
	} else {
		fmt.Printf("Nothing to clean (threshold: %g days).\n", days)
	}
	return 0
}

func cmdUpdate(args []string) int {
	exe, _ := os.Executable()
	fmt.Printf("Freeflight %s runs from %s; update it from its checkout with git pull and go build.\n",
		version.Version, exe)
	return 0
}
