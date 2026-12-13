package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
)

// Switching APIs mid-session (/model across Responses, Anthropic Messages and Chat Completions).

const otherURLImage = "[harness] an image that was not inline data was left out when the transcript changed format"

var anthropicToolID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
var notToolIDChar = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// anthropicID: Anthropic rejects tool_use IDs outside ^[a-zA-Z0-9_-]{1,64}$ (Responses IDs may have | or >64 chars).
func anthropicID(raw any, mapping map[string]string) string {
	s := jx.Text(orEmpty(raw))
	if v, ok := mapping[s]; ok {
		return v
	}
	taken := false
	for _, v := range mapping {
		taken = taken || v == s
	}
	if anthropicToolID.MatchString(s) && !taken {
		mapping[s] = s
		return s
	}
	stem := notToolIDChar.ReplaceAllString(s, "_")
	if len(stem) > 48 {
		stem = stem[:48]
	}
	stem = strings.Trim(stem, "_")
	if stem == "" {
		stem = "call"
	}
	sum := sha256.Sum256([]byte(s))
	cand := stem + "_" + hex.EncodeToString(sum[:])[:12]
	if len(cand) > 64 {
		cand = cand[:64]
	}
	mapping[s] = cand
	return cand
}

func anthropicParts(content any) []any {
	if s, ok := content.(string); ok {
		if s == "" {
			return []any{}
		}
		return []any{M{"type": "text", "text": s}}
	}
	out := []any{}
	for _, p := range jx.Maps(content) {
		switch t := jx.Str(p, "type"); t {
		case "input_text", "output_text", "text":
			if jx.Truthy(p["text"]) {
				out = append(out, M{"type": "text", "text": p["text"]})
			}
		case "refusal":
			if jx.Truthy(p["refusal"]) {
				out = append(out, M{"type": "text", "text": p["refusal"]})
			}
		case "input_image", "image_url":
			url := p["image_url"]
			if m, ok := url.(map[string]any); ok {
				url = m["url"]
			}
			if media, data, ok := dataURL(jx.Text(orEmpty(url))); ok {
				out = append(out, M{"type": "image", "source": M{"type": "base64", "media_type": media, "data": data}})
			} else {
				out = append(out, M{"type": "text", "text": otherURLImage})
			}
		}
	}
	return out
}

// ToAnthropic: a Responses transcript as Messages API messages. Encrypted reasoning only works for the model that
// wrote it, so it is left out; calls and their outputs become tool_use / tool_result blocks with valid IDs.
func ToAnthropic(items []M) []M {
	var out []M
	idMap := map[string]string{}
	push := func(role string, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if role == "assistant" && len(out) > 0 && jx.Str(out[len(out)-1], "role") == "assistant" {
			last := out[len(out)-1]
			last["content"] = append(last["content"].([]any), blocks...)
		} else {
			out = append(out, M{"role": role, "content": append([]any(nil), blocks...)})
		}
	}
	for _, it := range items {
		t, role := jx.Str(it, "type"), jx.Str(it, "role")
		switch {
		case t == "function_call":
			args := jx.Str(it, "arguments")
			if args == "" {
				args = "{}"
			}
			var inp any
			if json.Unmarshal([]byte(args), &inp) != nil {
				inp = M{}
			}
			if _, ok := inp.(map[string]any); !ok {
				inp = M{}
			}
			push("assistant", []any{M{"type": "tool_use", "id": anthropicID(it["call_id"], idMap), "name": it["name"],
				"input": inp}})
		case t == "function_call_output":
			o := it["output"]
			var content any = o
			if _, ok := o.(string); !ok {
				if parts := anthropicParts(o); len(parts) > 0 {
					content = parts
				} else {
					content = ""
				}
			}
			push("user", []any{M{"type": "tool_result", "tool_use_id": anthropicID(it["call_id"], idMap),
				"content": content}})
		case t == "reasoning":
		case role == "developer" || role == "system":
			out = append(out, M{"role": "system", "content": plain(it["content"])})
		case role == "user" || role == "assistant":
			push(role, anthropicParts(it["content"]))
		}
	}
	return out
}

func responsesParts(blocks []any) []any {
	out := []any{}
	for _, b := range jx.Maps(blocks) {
		switch t := jx.Str(b, "type"); t {
		case "text", "input_text", "output_text":
			if jx.Truthy(b["text"]) {
				out = append(out, M{"type": "input_text", "text": b["text"]})
			}
		case "image":
			src := jx.Map(b, "source")
			if jx.Str(src, "type") == "base64" {
				out = append(out, M{"type": "input_image", "image_url": "data:" + jx.Text(src["media_type"]) +
					";base64," + jx.Text(src["data"])})
			} else {
				out = append(out, M{"type": "input_text", "text": otherURLImage})
			}
		case "image_url":
			url := b["image_url"]
			if m, ok := url.(map[string]any); ok {
				url = m["url"]
			}
			if jx.Truthy(url) {
				out = append(out, M{"type": "input_image", "image_url": jx.Text(url)})
			}
		case "input_image":
			if jx.Truthy(b["image_url"]) {
				out = append(out, M{"type": "input_image", "image_url": jx.Text(b["image_url"])})
			}
		}
	}
	return out
}

func developer(text string) M {
	return M{"type": "message", "role": "developer", "content": []any{M{"type": "input_text", "text": text}}}
}

// ToResponses: a Messages API transcript as Responses items. Thinking blocks only verify for the model that wrote
// them, so they are left out; an image inside a tool result follows the output as a user message.
func ToResponses(items []M) []M {
	var out []M
	for _, it := range items {
		role, c := jx.Str(it, "role"), it["content"]
		if role == "system" {
			out = append(out, developer(plain(c)))
			continue
		}
		var blocks []M
		if s, ok := c.(string); ok {
			blocks = []M{{"type": "text", "text": s}}
		} else {
			blocks = jx.Maps(c)
		}
		switch role {
		case "assistant":
			var texts []any
			for _, b := range blocks {
				switch jx.Str(b, "type") {
				case "text":
					if jx.Truthy(b["text"]) {
						texts = append(texts, M{"type": "output_text", "text": b["text"]})
					}
				case "tool_use":
					if len(texts) > 0 {
						out = append(out, M{"type": "message", "role": "assistant", "content": texts})
						texts = nil
					}
					input := b["input"]
					if !jx.Truthy(input) {
						input = M{}
					}
					out = append(out, M{"type": "function_call", "call_id": b["id"], "name": b["name"],
						"arguments": pyJSON(input)})
				}
			}
			if len(texts) > 0 {
				out = append(out, M{"type": "message", "role": "assistant", "content": texts})
			}
		case "user":
			parts := []any{}
			for _, b := range blocks {
				if jx.Str(b, "type") != "tool_result" {
					parts = append(parts, responsesParts([]any{b})...)
					continue
				}
				rc := b["content"]
				var sub []any
				text := ""
				if list, ok := rc.([]any); ok {
					sub = responsesParts(list)
					text = plain(rc)
				} else if rc != nil {
					text = jx.Text(rc)
				}
				out = append(out, M{"type": "function_call_output", "call_id": b["tool_use_id"], "output": text})
				var images []any
				for _, p := range jx.Maps(sub) {
					if jx.Str(p, "type") == "input_image" {
						images = append(images, p)
					}
				}
				if len(images) > 0 {
					out = append(out, M{"type": "message", "role": "user", "content": images})
				}
			}
			if len(parts) > 0 {
				out = append(out, M{"type": "message", "role": "user", "content": parts})
			}
		}
	}
	return out
}

// ResponsesToChat: a Responses transcript as Chat Completions messages. Encrypted reasoning is dropped.
func ResponsesToChat(items []M) []M {
	var out []M
	chat := chatProvider{}
	for _, it := range items {
		t, role := jx.Str(it, "type"), jx.Str(it, "role")
		switch {
		case t == "reasoning":
		case t == "function_call":
			args := jx.Str(it, "arguments")
			if args == "" {
				args = "{}"
			}
			call := M{"id": it["call_id"], "type": "function", "function": M{"name": jx.Str(it, "name"),
				"arguments": args}}
			if len(out) > 0 && jx.Str(out[len(out)-1], "role") == "assistant" {
				last := out[len(out)-1]
				last["tool_calls"] = append(jx.List(last, "tool_calls"), call)
			} else {
				out = append(out, M{"role": "assistant", "content": "", "tool_calls": []any{call}})
			}
		case t == "function_call_output":
			o := it["output"]
			if _, ok := o.(string); !ok {
				o = plain(o)
			}
			out = append(out, M{"role": "tool", "tool_call_id": it["call_id"], "content": o})
		case role == "developer" || role == "system":
			out = append(out, chat.Note(plain(it["content"])))
		case role == "user":
			if s, ok := it["content"].(string); ok {
				out = append(out, M{"role": "user", "content": s})
			} else {
				out = append(out, chat.User(jx.Maps(responsesParts(jx.List(it, "content")))))
			}
		case role == "assistant":
			text := plain(it["content"])
			if text == "" {
				continue
			}
			if len(out) > 0 && jx.Str(out[len(out)-1], "role") == "assistant" &&
				!jx.Truthy(out[len(out)-1]["tool_calls"]) {
				last := out[len(out)-1]
				last["content"] = jx.Str(last, "content") + text
			} else {
				out = append(out, M{"role": "assistant", "content": text})
			}
		}
	}
	return out
}

// ChatToResponses: a Chat Completions transcript as Responses items. Vendor-specific reasoning fields are left out.
func ChatToResponses(items []M) []M {
	var out []M
	for _, it := range items {
		role, c := jx.Str(it, "role"), it["content"]
		switch role {
		case "system", "developer":
			out = append(out, developer(plain(c)))
		case "user":
			var parts []any
			if s, ok := c.(string); ok {
				parts = []any{M{"type": "input_text", "text": s}}
			} else {
				parts = responsesParts(jx.List(M{"c": jx.ToAny(c)}, "c"))
			}
			if len(parts) > 0 {
				out = append(out, M{"type": "message", "role": "user", "content": parts})
			}
		case "assistant":
			if text := plain(c); text != "" {
				out = append(out, M{"type": "message", "role": "assistant",
					"content": []any{M{"type": "output_text", "text": text}}})
			}
			for _, tc := range jx.Maps(it["tool_calls"]) {
				fn := jx.Map(tc, "function")
				args := jx.Str(fn, "arguments")
				if args == "" {
					args = "{}"
				}
				out = append(out, M{"type": "function_call", "call_id": tc["id"], "name": fn["name"],
					"arguments": args})
			}
		case "tool":
			if _, ok := c.(string); !ok {
				c = plain(c)
			}
			out = append(out, M{"type": "function_call_output", "call_id": it["tool_call_id"], "output": c})
		}
	}
	return out
}

// Convert returns items in the transcript format of dst, or false when src or dst is unknown.
func Convert(items []M, src, dst string) ([]M, bool) {
	if _, ok := FormatNames[src]; !ok {
		return nil, false
	}
	if _, ok := FormatNames[dst]; !ok {
		return nil, false
	}
	if src == dst {
		return items, true
	}
	resp := items
	switch src {
	case Anthropic:
		resp = ToResponses(items)
	case Chat:
		resp = ChatToResponses(items)
	}
	switch dst {
	case Anthropic:
		return ToAnthropic(resp), true
	case Chat:
		return ResponsesToChat(resp), true
	}
	return resp, true
}

// pyJSON is json.dumps with Python's default separators (", " and ": "), the form the model has always been shown.
func pyJSON(v any) string {
	b, err := fsx.Marshal(v, -1)
	if err != nil {
		return "{}"
	}
	return addPySpaces(string(b))
}

// addPySpaces inserts the spaces Python's json.dumps puts after , and : outside strings.
func addPySpaces(s string) string {
	var b strings.Builder
	inStr, esc := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		b.WriteByte(c)
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case ',', ':':
			b.WriteByte(' ')
		}
	}
	return b.String()
}
