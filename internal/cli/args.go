package cli

import (
	"fmt"
	"strings"
)

// opts are the parsed options of a command: values by name ("" for a flag without one), then the positionals.
type opts struct {
	values map[string][]string
	pos    []string
	rest   []string // after `--`
	dashed bool
}

func (o opts) has(name string) bool { _, ok := o.values[name]; return ok }

func (o opts) str(name, def string) string {
	if v := o.values[name]; len(v) > 0 {
		return v[len(v)-1]
	}
	return def
}

func (o opts) all(name string) []string { return o.values[name] }

func (o opts) arg(i int) string {
	if i < len(o.pos) {
		return o.pos[i]
	}
	return ""
}

// parseOpts reads args where options may come before, between or after the positionals. spec names each option
// (with its aliases, "-o|--output") and says whether it takes a value.
func parseOpts(args []string, spec map[string]bool) (opts, error) {
	canon := map[string]string{}
	takes := map[string]bool{}
	for names, value := range spec {
		list := strings.Split(names, "|")
		for _, n := range list {
			canon[n] = list[len(list)-1]
			takes[n] = value
		}
	}
	o := opts{values: map[string][]string{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			o.rest, o.dashed = args[i+1:], true
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			o.pos = append(o.pos, a)
			continue
		}
		name, value, inline := strings.Cut(a, "=")
		key, ok := canon[name]
		if !ok {
			return o, fmt.Errorf("unknown option %s", name)
		}
		if takes[name] {
			if !inline {
				if i+1 >= len(args) {
					return o, fmt.Errorf("%s needs a value", name)
				}
				i++
				value = args[i]
			}
		} else if inline {
			return o, fmt.Errorf("%s takes no value", name)
		}
		o.values[key] = append(o.values[key], value)
	}
	return o, nil
}
