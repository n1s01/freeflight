package agent

import (
	"encoding/json"

	"github.com/n1s01/freeflight/internal/version"
)

// Meta is .state/meta.json: counters, hashes and the session's identity. Keys this version does not know (written
// by another one) are kept as they were.
type Meta struct {
	Turn                  int     `json:"turn"`
	T0                    float64 `json:"t0"`
	Status                string  `json:"status"`
	FinishSummary         string  `json:"finish_summary"`
	ModelCalls            int     `json:"model_calls"`
	InputTokens           int     `json:"input_tokens"`
	CachedTokens          int     `json:"cached_tokens"`
	CacheWriteTokens      int     `json:"cache_write_tokens"`
	OutputTokens          int     `json:"output_tokens"`
	ReasoningTokens       int     `json:"reasoning_tokens"`
	CostUSD               float64 `json:"cost_usd"`
	LastContextTokens     int     `json:"last_context_tokens"`
	ModelLatencyS         float64 `json:"model_latency_s"`
	ThrottleWaits         int     `json:"throttle_waits"`
	ThrottleWaitS         float64 `json:"throttle_wait_s"`
	ToolCalls             int     `json:"tool_calls"`
	BashCalls             int     `json:"bash_calls"`
	Patches               int     `json:"patches"`
	Images                int     `json:"images"`
	Restarts              int     `json:"restarts"`
	Crashes               int     `json:"crashes"`
	TranscriptEdits       int     `json:"transcript_edits"`
	ConfigReloads         int     `json:"config_reloads"`
	PromptReloads         int     `json:"prompt_reloads"`
	SrcHash               string  `json:"src_hash"`
	TranscriptSHA         string  `json:"transcript_sha"`
	Version               string  `json:"version"`
	CostKnown             bool    `json:"cost_known"`
	SessionID             string  `json:"session_id"`
	Auth                  string  `json:"auth"`
	TranscriptEditPending bool    `json:"transcript_edit_pending"`
	ElapsedS              float64 `json:"elapsed_s"`
	CompactionUsage       M       `json:"compaction_usage,omitempty"`
	Extra                 M       `json:"-"`
}

// NewMeta is the state of a session that has not run yet.
func NewMeta() *Meta {
	return &Meta{T0: now(), Status: "running", Version: version.Version, CostKnown: true,
		SessionID: hexUUID()}
}

type metaAlias Meta

func (m *Meta) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal((*metaAlias)(m))
	if err != nil {
		return nil, err
	}
	var known M
	_ = json.Unmarshal(raw, &known)
	out := M{}
	for k, v := range m.Extra {
		out[k] = v
	}
	for k, v := range known {
		out[k] = v
	}
	// Python wrote None for these when unset; readers of either version expect null rather than "".
	for _, k := range []string{"finish_summary", "auth"} {
		if out[k] == "" {
			out[k] = nil
		}
	}
	return json.Marshal(out)
}

func (m *Meta) UnmarshalJSON(data []byte) error {
	var all M
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	known := M{}
	extra := M{}
	probe, _ := json.Marshal(&metaAlias{})
	var fields M
	_ = json.Unmarshal(probe, &fields)
	fields["compaction_usage"] = nil
	for k, v := range all {
		if _, ok := fields[k]; ok {
			if v != nil {
				known[k] = v
			}
		} else {
			extra[k] = v
		}
	}
	raw, _ := json.Marshal(known)
	a := (*metaAlias)(m)
	// Counters a version wrote as floats (or any one of them mistyped) must not lose the whole file.
	if err := json.Unmarshal(raw, a); err != nil {
		for k, v := range known {
			one, _ := json.Marshal(M{k: v})
			_ = json.Unmarshal(one, a)
			if f, ok := v.(float64); ok {
				one, _ = json.Marshal(M{k: int(f)})
				_ = json.Unmarshal(one, a)
			}
		}
	}
	if len(extra) > 0 {
		m.Extra = extra
	}
	return nil
}
