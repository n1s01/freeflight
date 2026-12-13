package agent

import (
	"path"
	"strings"

	"github.com/n1s01/freeflight/internal/jx"
)

// Freeflight does not sandbox commands, so this is not a security boundary; it keeps API keys and tokens out of
// commands for people who ask for that, so the model does not see them in a command's output by accident.

var coreEnv = map[string]bool{"HOME": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true, "LOGNAME": true,
	"PATH": true, "SHELL": true, "TERM": true, "TMPDIR": true, "USER": true, "TZ": true, "FREEFLIGHT_HOME": true,
	"FREEFLIGHT_SESSION": true}

var defaultEnvExcludes = []string{"*KEY*", "*SECRET*", "*TOKEN*"}

func globMatch(pattern, name string) bool {
	ok, _ := path.Match(strings.ToUpper(pattern), strings.ToUpper(name))
	return ok
}

// FilterEnv applies `shell_environment_policy` to an environment. The default (no policy) passes everything on;
// ignore_default_excludes=false drops *KEY*, *SECRET*, *TOKEN* (case-insensitive).
func FilterEnv(env map[string]string, policy any) map[string]string {
	p, _ := policy.(map[string]any)
	if len(p) == 0 {
		out := make(map[string]string, len(env))
		for k, v := range env {
			out[k] = v
		}
		return out
	}
	inherit := strings.ToLower(jx.Str(p, "inherit"))
	out := map[string]string{}
	for k, v := range env {
		switch inherit {
		case "none":
		case "core":
			if coreEnv[k] {
				out[k] = v
			}
		default:
			out[k] = v
		}
	}
	var excludes []string
	if v, ok := p["ignore_default_excludes"]; ok && v == false {
		excludes = append(excludes, defaultEnvExcludes...)
	}
	for _, e := range jx.List(p, "exclude") {
		if s, ok := e.(string); ok {
			excludes = append(excludes, s)
		}
	}
	for k := range out {
		for _, pat := range excludes {
			if globMatch(pat, k) {
				delete(out, k)
				break
			}
		}
	}
	var only []string
	for _, e := range jx.List(p, "include_only") {
		if s, ok := e.(string); ok {
			only = append(only, s)
		}
	}
	if len(only) > 0 {
		for k := range out {
			keep := false
			for _, pat := range only {
				keep = keep || globMatch(pat, k)
			}
			if !keep {
				delete(out, k)
			}
		}
	}
	for k, v := range jx.Map(p, "set") {
		if v != nil {
			out[k] = jx.Text(v)
		}
	}
	return out
}
