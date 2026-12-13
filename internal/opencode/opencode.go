// Package opencode is OpenCode Go: one subscription key, many models, and each model says which API it is reached
// through. Client rules (https://opencode.ai/docs/go/): send the key as a bearer token, name yourself in
// User-Agent, and send one stable x-opencode-session per conversation so requests keep their route and cache.
package opencode

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
)

const (
	Auth         = "opencode"
	KeyEnv       = "OPENCODE_API_KEY"
	DefaultBase  = "https://opencode.ai/inference/go"
	DefaultModel = "glm-5.3"
	ttl          = time.Hour
	fallbackAPI  = "chat-completions"
)

// APIs maps the list's names for the APIs to the transcript format and path this runtime uses. A model offered only
// through another one (Gemini) is reached through Chat Completions, which the service translates.
var APIs = map[string][2]string{
	"responses":        {"openai-responses", "/openai/v1"},
	"chat-completions": {"openai-chat", "/openai/v1"},
	"messages":         {"anthropic", "/anthropic"},
}

// Base is the service's address. The variable exists for tests; a session's config.json cannot redirect the key.
func Base() string {
	if b := os.Getenv("FREEFLIGHT_OPENCODE_BASE"); b != "" {
		return strings.TrimRight(b, "/")
	}
	return DefaultBase
}

// Owns reports whether apiBase is the service itself, the only place its key is sent.
func Owns(apiBase string) bool {
	return strings.HasPrefix(strings.TrimRight(apiBase, "/"), Base()+"/")
}

// Headers are the session headers every request carries.
func Headers(sessionID, userAgent string) map[string]string {
	return map[string]string{"x-opencode-session": auth.CanonicalUUID(sessionID), "User-Agent": userAgent}
}

// CheckKey says why the service refuses key, or "". An error means it could not be asked.
func CheckKey(key string) (string, error) {
	_, err := auth.GetJSON(Base()+"/v1/usage", key, 15*time.Second)
	var he *auth.HTTPError
	if errors.As(err, &he) {
		switch he.Status {
		case 401:
			return "OpenCode Go does not know this key.", nil
		case 403:
			return "This key has no active OpenCode Go subscription.", nil
		}
	}
	return "", err
}

func cachePath() string { return filepath.Join(fsx.Home(), "opencode-models.json") }

func cached() map[string]any {
	data := fsx.ReadObject(cachePath())
	if jx.Str(data, "base") != Base() {
		return map[string]any{}
	}
	return data
}

func price(entry any) (float64, bool) {
	m, _ := entry.(map[string]any)
	f, ok := jx.Float(m["price"])
	if !ok || !jx.IsNumber(m["price"]) {
		return 0, false
	}
	return f / 1e6, true
}

// parse keeps what the runtime needs of one list entry; nil for models that are not chat models with tools.
func parse(raw map[string]any) map[string]any {
	caps := jx.Map(raw, "capabilities")
	if jx.Str(raw, "type") != "chat" || !jx.Truthy(jx.Map(caps, "tools")["supported"]) {
		return nil
	}
	offered := jx.Map(raw, "api")
	api := jx.Str(raw, "recommended_api")
	if _, ok := APIs[api]; !ok {
		api = fallbackAPI
	}
	reasoning := jx.Map(caps, "reasoning")
	limit := jx.Map(raw, "limit")
	efforts := []any{}
	for _, e := range jx.List(reasoning, "effort") {
		efforts = append(efforts, jx.Text(e))
	}
	name := jx.Str(raw, "name")
	if name == "" {
		name = jx.Str(raw, "id")
	}
	model := map[string]any{
		"name": name, "api": api, "efforts": efforts,
		"context_window": limit["context"], "max_output_tokens": limit["output"],
		"reasoning_field":  jx.Map(jx.Map(offered, api), "compatibility")["reasoning_field"],
		"input_modalities": jx.Map(raw, "modalities")["input"],
	}
	cost := jx.Map(jx.Map(raw, "cost"), "text")
	inp, ok1 := price(cost["input"])
	out, ok2 := price(cost["output"])
	if ok1 && ok2 {
		cache := jx.Map(jx.Map(cost, "input"), "cache")
		read := inp
		if r, ok := jx.Float(cache["read"]); ok && jx.IsNumber(cache["read"]) {
			read = r / 1e6
		}
		model["pricing"] = map[string]any{"input": inp, "output": out, "cached_input": read}
	}
	return model
}

// Refresh fetches the model list (it needs no key) and caches it.
func Refresh() (map[string]any, error) {
	data, err := auth.GetJSON(Base()+"/v1/models", "", 15*time.Second)
	if err != nil {
		return nil, err
	}
	m, _ := data.(map[string]any)
	models := map[string]any{}
	for _, raw := range jx.Maps(m["data"]) {
		if id := jx.Str(raw, "id"); id != "" {
			if p := parse(raw); p != nil {
				models[id] = p
			}
		}
	}
	if len(models) == 0 {
		return nil, &auth.Error{Msg: "OpenCode Go returned no usable models."}
	}
	_, _ = fsx.WriteJSON(cachePath(), map[string]any{"base": Base(), "fetched": float64(time.Now().Unix()),
		"models": models})
	return models, nil
}

// Models is the list, from the cache while it is recent; a stale cache still serves when the service is away.
func Models(fresh bool) map[string]any {
	c := cached()
	known := jx.Map(c, "models")
	fetched, _ := jx.Float(c["fetched"])
	if len(known) > 0 && !fresh && time.Since(time.Unix(int64(fetched), 0)) < ttl {
		return known
	}
	if got, err := Refresh(); err == nil {
		return got
	}
	if known == nil {
		known = map[string]any{}
	}
	return known
}

// Model is one model's entry, asking the service again for a name the cache does not know; empty when unlisted.
func Model(name string) map[string]any {
	if found, ok := jx.Map(cached(), "models")[name].(map[string]any); ok {
		return found
	}
	if found, ok := Models(true)[name].(map[string]any); ok {
		return found
	}
	return map[string]any{}
}

// Efforts are the reasoning levels a listed model takes.
func Efforts(name string) []string {
	var out []string
	for _, e := range jx.List(Model(name), "efforts") {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Route is the config a session needs to reach model name.
func Route(name string) map[string]any {
	info := Model(name)
	api := jx.Str(info, "api")
	if _, ok := APIs[api]; !ok {
		api = fallbackAPI
	}
	pa := APIs[api]
	var send any = "auto"
	if jx.Truthy(info["reasoning_field"]) {
		send = true
	}
	out := map[string]any{"provider": pa[0], "api_base": Base() + pa[1], "auth": Auth, "api_key_env": KeyEnv,
		"send_reasoning": send, "pricing_per_token": info["pricing"]}
	if jx.Truthy(info["context_window"]) {
		out["context_window"] = info["context_window"]
	}
	return out
}
