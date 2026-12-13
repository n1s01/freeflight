package agent

import (
	"strings"

	"github.com/n1s01/freeflight/internal/jx"
)

// DefaultConfig is a session's config.json when nothing else is said; each key is documented under _doc.
func DefaultConfig() map[string]any {
	return map[string]any{
		"model":                        "gpt-6-astra",
		"api_base":                     "https://api.openai.com/v1",
		"provider":                     "openai-responses",
		"api_key_env":                  "OPENAI_API_KEY",
		"auth":                         "auto",
		"stream":                       true,
		"prompt_cache_key":             true,
		"reasoning_effort":             "high",
		"reasoning_summary":            nil,
		"service_tier":                 nil,
		"progress_updates":             false,
		"max_output_tokens":            nil,
		"parallel_tool_calls":          true,
		"keep_reasoning_items":         true,
		"compaction":                   CompactionDefaults(),
		"workdir":                      "/app",
		"bash_timeout_s":               120.0,
		"tool_output_max_chars":        40000.0,
		"image_max_bytes":              4000000.0,
		"status_line":                  true,
		"max_turns":                    1000.0,
		"max_cost_usd":                 nil,
		"pricing_per_token":            nil,
		"context_window":               nil,
		"shell_environment_policy":     nil,
		"send_reasoning":               "auto",
		"request_extra":                nil,
		"retry_budget_s":               nil,
		"request_max_retries":          4.0,
		"stream_max_retries":           5.0,
		"unbounded_connection_retries": true,
		"stream_idle_timeout_ms":       300000.0,
		"_doc": map[string]any{
			"model":       "logical model name sent to the API (the proxy at api_base maps it to deployments)",
			"api_base":    "OpenAI-compatible Responses API base URL including the version; POST {api_base}/responses",
			"provider":    "openai-responses | anthropic | openai-chat: the API, and the native format of transcript.json",
			"api_key_env": "environment variable holding the API key; unset = no key (e.g. behind a proxy)",
			"auth": "auto | chatgpt | opencode | api_key | none: chatgpt uses the sign-in (`freeflight login`), " +
				"opencode the OpenCode account sign-in or Go key, sent only to OpenCode",
			"stream": "stream responses as server-sent events; always on with a ChatGPT sign-in, which requires it",
			"prompt_cache_key": "send the session ID as prompt_cache_key and as the session_id header, so the " +
				"provider routes every turn of the session to the same prompt cache",
			"reasoning_effort":    "low | medium | high: reasoning effort of every model call",
			"reasoning_summary":   "auto | concise | detailed: ask for reasoning summaries to show the person; null = none",
			"service_tier":        "openai-responses: processing tier sent unchanged, e.g. priority; null = omit the field",
			"progress_updates":    "progress instructions and bounded silence reminders; interactive sessions default to true",
			"max_output_tokens":   "cap on output tokens per model call; null = no cap",
			"parallel_tool_calls": "whether the model may emit several tool calls in one turn (they run in order)",
			"keep_reasoning_items": "keep encrypted reasoning items in the transcript (continuity of reasoning " +
				"across turns)",
			"workdir":        "cwd of bash and the base for relative paths",
			"bash_timeout_s": "default seconds before a bash command is killed (bash may pass timeout_s per call)",
			"tool_output_max_chars": "a tool result longer than this is truncated in the middle in the transcript; " +
				"the full text is saved under log/outputs/",
			"image_max_bytes": "largest image file attached from the person's message (pasted, dropped or named)",
			"status_line":     "append a one-line status (turn, context size, tokens, cost, elapsed) after every turn",
			"max_turns":       "maximum loop iterations per run or user message; null = unlimited",
			"max_cost_usd":    "the loop stops when the accumulated cost exceeds this; null = unlimited",
			"pricing_per_token": "USD per token used for the cost shown to you: input, cached_input, output and " +
				"optionally cache_write (default: the input rate); null = the built-in price of the model (a " +
				"gateway prefix such as gw- is ignored), or no cost shown when the model is unknown",
			"context_window": "the model's context window in tokens, shown to you in the status line; null = not shown",
			"shell_environment_policy": "Subprocess env filter: inherit (all|core|none), " +
				"ignore_default_excludes, exclude, include_only, set",
			"send_reasoning": "openai-chat: auto | true | false: send earlier reasoning back where the model expects it",
			"request_extra":  "openai-chat: extra request fields for the service, e.g. {\"reasoning\": {\"effort\": \"high\"}}",
			"retry_budget_s": "optional cap on accumulated retry waits per model call, excluding request time; " +
				"null = use retry counts and keep waiting for a lost network",
			"request_max_retries":          "HTTP request retries (0-100, default 4)",
			"stream_max_retries":           "stream reconnection retries per transport (0-100, default 5)",
			"unbounded_connection_retries": "keep waiting for failed remote connections until cancelled",
			"stream_idle_timeout_ms":       "milliseconds without response data before reconnecting (default 300000)",
		},
	}
}

// ToolSpecs is the one tool, bash. Its description names the account commands run as.
func ToolSpecs(user string) []map[string]any {
	return []map[string]any{{
		"type": "function",
		"name": "bash",
		"description": "Run a bash command (bash -lc) as " + user + " in the workdir from config.json. Returns " +
			"combined stdout+stderr and the exit code; the process group is killed after timeout_s seconds " +
			"(default from config.json). For a job that should keep running, start it detached and log to a " +
			"file: nohup CMD > LOG 2>&1 &  then read LOG later.",
		"parameters": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":   map[string]any{"type": "string"},
				"timeout_s": map[string]any{"type": "integer", "description": "seconds before the command is killed"},
				"description": map[string]any{
					"type": "string",
					"description": "Required: a clear, concise description of what this command does, in active " +
						"voice and in the person's language. Never use words like 'complex' or 'risk'; just " +
						"describe what it does. Use plain words, not internal reasoning. Do not echo the " +
						"command's text, flags or file paths: the person often reads this description without " +
						"seeing the command. For simple commands (git, npm, standard CLI tools), keep it brief " +
						"(about 5–10 English words, or similarly concise in the person's language): ls → 'List " +
						"files in current directory'; git status → 'Show working tree status'; npm install → " +
						"'Install package dependencies'. For commands harder to parse at a glance (pipes, " +
						"obscure flags, etc.), add enough context to clarify what they do: find . -name '*.tmp' " +
						"-delete → 'Find and delete temporary files recursively'; git reset --hard origin/main → " +
						"'Discard all local changes and match remote main'; curl -s url | jq '.data[]' → 'Fetch " +
						"JSON from URL and extract data array elements'.",
				},
			},
			"required":             []any{"command", "description"},
			"additionalProperties": false,
		},
	}}
}

// config getters: a missing or null key falls back to def.

func cfgStr(cfg map[string]any, key, def string) string {
	if s, ok := cfg[key].(string); ok && s != "" {
		return s
	}
	return def
}

func cfgFloat(cfg map[string]any, key string, def float64) float64 {
	if f, ok := jx.Float(cfg[key]); ok && jx.IsNumber(cfg[key]) {
		return f
	}
	return def
}

func cfgBool(cfg map[string]any, key string, def bool) bool {
	v, ok := cfg[key]
	if !ok || v == nil {
		return def
	}
	return jx.Truthy(v)
}

// settingOn reads a tri-state setting (true/"on"/"true"/..., false/"off"/...); ok false for "auto" or missing.
func settingOn(v any) (on bool, set bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		switch strings.ToLower(x) {
		case "on", "true", "always":
			return true, true
		case "off", "false", "never":
			return false, true
		}
	}
	return false, false
}
