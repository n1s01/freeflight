// Package session keeps sessions on disk, the person's settings, the providers and their models, and the context
// the first message carries (environment, AGENTS.md, skills).
//
// A session is a runtime directory under $FREEFLIGHT_HOME/sessions/<id>/ with the runtime's usual layout (prompt.md,
// config.json, transcript.json, log/, .state/) plus session.json (cwd, created, mode).
package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/n1s01/freeflight/internal/agent"
	"github.com/n1s01/freeflight/internal/fsx"
)

// M is a JSON object.
type M = map[string]any

// SettingsError: config.json is there but cannot be used; the message says where and why.
type SettingsError struct{ Msg string }

func (e *SettingsError) Error() string { return e.Msg }

// SettingsPath is the person's config.json.
func SettingsPath() string { return filepath.Join(fsx.Home(), "config.json") }

// SessionsDir holds every session.
func SessionsDir() string { return filepath.Join(fsx.Home(), "sessions") }

// ReadSettings returns the person's settings; {} when there is no file. A file that is not a JSON object is an
// error, so that nothing goes on as if the settings were the defaults (and nothing writes over the file).
func ReadSettings() (M, error) {
	path := SettingsPath()
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return M{}, nil
	}
	if err != nil {
		return nil, &SettingsError{fmt.Sprintf("%s cannot be read (%v).", path, err)}
	}
	var data any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, &SettingsError{fmt.Sprintf("%s is not valid JSON (%v). Fix it, or move the file away to start "+
			"from the defaults.", path, err)}
	}
	obj, ok := data.(map[string]any)
	if !ok {
		return nil, &SettingsError{fmt.Sprintf("%s must hold a JSON object ({...}), not %s. Fix it, or move the "+
			"file away to start from the defaults.", path, jsonKind(data))}
	}
	if err := agent.ValidateCompaction(obj["compaction"]); err != nil {
		return nil, &SettingsError{fmt.Sprintf("%s: %v", path, err)}
	}
	return obj, nil
}

func jsonKind(v any) string {
	switch v.(type) {
	case []any:
		return "list"
	case string:
		return "str"
	case float64:
		return "number"
	case bool:
		return "bool"
	case nil:
		return "NoneType"
	}
	return "value"
}

// LoadSettings returns the settings, or {} when the file cannot be used: the command line refuses to start with
// such a file, so this only happens when it breaks while a session is open.
func LoadSettings() M {
	s, err := ReadSettings()
	if err != nil {
		return M{}
	}
	return s
}

// withSettingsLock serializes config.json / models.json read-modify-write across concurrent processes.
func withSettingsLock(fn func() error) error {
	l, err := fsx.LockFile(filepath.Join(fsx.Home(), "config.lock"))
	if err != nil {
		return err
	}
	defer l.Unlock()
	return fn()
}

// WriteSettings writes through a temporary file, so that an interrupted write leaves the old settings.
func WriteSettings(data M) error {
	_, err := fsx.WriteJSON(SettingsPath(), data)
	return err
}

// SaveSetting sets one key; it refuses rather than replace a file it could not read.
func SaveSetting(key string, value any) error {
	return withSettingsLock(func() error {
		data, err := ReadSettings()
		if err != nil {
			return err
		}
		data[key] = value
		return WriteSettings(data)
	})
}

// SetDefault makes service (and model of it) what new sessions use.
func SetDefault(service, model string) error {
	return withSettingsLock(func() error {
		data, err := ReadSettings()
		if err != nil {
			return err
		}
		if data["service"] != service {
			delete(data, "model")
		}
		data["service"] = service
		for _, k := range []string{"api_base", "provider", "auth", "api_key_env"} { // an address set by hand gives way
			delete(data, k)
		}
		if model != "" {
			data["model"] = model
		}
		return WriteSettings(data)
	})
}

// Trust is true or false once the person has said whether they trust this folder, else nil.
func Trust(cwd string) *bool {
	projects, _ := LoadSettings()["projects"].(map[string]any)
	level, _ := projects[ProjectKey(cwd)].(string)
	// a value edited by hand into something else is asked about again, rather than stopping every session
	switch level {
	case "trusted":
		t := true
		return &t
	case "untrusted":
		f := false
		return &f
	}
	return nil
}

// SetTrust records whether the person trusts the folder (its repository).
func SetTrust(cwd string, trusted bool) error {
	return withSettingsLock(func() error {
		data, err := ReadSettings()
		if err != nil {
			return err
		}
		projects := M{}
		if old, ok := data["projects"].(map[string]any); ok {
			for k, v := range old {
				projects[k] = v
			}
		}
		level := "untrusted"
		if trusted {
			level = "trusted"
		}
		projects[ProjectKey(cwd)] = level
		data["projects"] = projects
		return WriteSettings(data)
	})
}
