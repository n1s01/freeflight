package agent

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
)

// M is a transcript item or any other JSON object.
type M = map[string]any

// ImageMime is the supported image MIME sniffed from the leading bytes, or "" when the payload is not one. The
// extension is not evidence: a .png that is an HTML error page would be rejected for the whole request, and every
// later turn with it.
func ImageMime(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

// ImagePart is an input_image part for data, or nil when it is not a png/jpeg/gif/webp image.
func ImagePart(data []byte) M {
	mime := ImageMime(data)
	if mime == "" {
		return nil
	}
	return M{"type": "input_image", "image_url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data),
		"detail": "auto"}
}

var imageTypes = map[string]bool{"input_image": true, "image": true, "image_url": true}

const imageTokensEst = 1500 // a rough per-image figure for the display's estimate (not billed, not sent)

// textSize is (JSON characters without image data, number of images) of transcript items: an image is hundreds of
// KB of base64 but only a thousand or two tokens.
func textSize(value any) (int, int) {
	images := 0
	var strip func(v any) any
	strip = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			if t, _ := x["type"].(string); imageTypes[t] {
				images++
				return M{"type": t}
			}
			out := M{}
			for k, v := range x {
				out[k] = strip(v)
			}
			return out
		case []any:
			out := make([]any, len(x))
			for i, v := range x {
				out[i] = strip(v)
			}
			return out
		case []M:
			out := make([]any, len(x))
			for i, v := range x {
				out[i] = strip(v)
			}
			return out
		}
		return v
	}
	raw, _ := fsx.Marshal(strip(value), -1)
	return utf8.RuneCount(raw), images
}

// estimateTokens is the context after an edit, from the context before it (t0 tokens): text scaled by its size,
// images counted. Returns (estimate or -1, images before, images after).
func estimateTokens(t0 int, before, after []M) (int, int, int) {
	b, bi := textSize(before)
	a, ai := textSize(after)
	if t0 == 0 || b == 0 {
		return -1, bi, ai
	}
	text := math.Max(float64(t0-bi*imageTokensEst), 0)
	return int(math.Round(text*float64(a)/float64(b) + float64(ai*imageTokensEst))), bi, ai
}

const viewLabelChars = 400 // text a model may add beside the images it views ("[screenshot of ...]")

// imagePayload is an image part's data (a data: URL, base64, or a URL), whichever of the three formats it is in.
func imagePayload(part M) string {
	if jx.Str(part, "type") == "image" {
		src := jx.Map(part, "source")
		if d := jx.Str(src, "data"); d != "" {
			return d
		}
		return jx.Str(src, "url")
	}
	switch u := part["image_url"].(type) {
	case map[string]any:
		return jx.Str(u, "url")
	case string:
		return u
	}
	return ""
}

// imageSize is {"kb", "w", "h"} of a base64 image (width and height when the header gives them).
func imageSize(payload string) M {
	b64 := payload
	if strings.HasPrefix(payload, "data:") {
		if i := strings.Index(payload, "base64,"); i >= 0 {
			b64 = payload[i+7:]
		}
	}
	out := M{"kb": float64(len(b64) * 3 / 4 / 1024)}
	head := b64
	if len(head) > 87384 {
		head = head[:87384]
	}
	head = strings.TrimRight(head, "=")
	raw, err := base64.RawStdEncoding.DecodeString(head[:len(head)/4*4])
	if err != nil {
		return out
	}
	switch {
	case bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")) && len(raw) >= 24:
		out["w"], out["h"] = float64(binary.BigEndian.Uint32(raw[16:20])), float64(binary.BigEndian.Uint32(raw[20:24]))
	case len(raw) >= 10 && (bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a"))):
		out["w"], out["h"] = float64(binary.LittleEndian.Uint16(raw[6:8])), float64(binary.LittleEndian.Uint16(raw[8:10]))
	case bytes.HasPrefix(raw, []byte{0xff, 0xd8, 0xff}):
		i := 2
		for i+9 < len(raw) && raw[i] == 0xFF {
			marker, length := raw[i+1], int(binary.BigEndian.Uint16(raw[i+2:i+4]))
			if marker >= 0xC0 && marker <= 0xCF && marker != 0xC4 && marker != 0xC8 && marker != 0xCC {
				out["h"] = float64(binary.BigEndian.Uint16(raw[i+5 : i+7]))
				out["w"] = float64(binary.BigEndian.Uint16(raw[i+7 : i+9]))
				break
			}
			i += 2 + length
		}
	}
	return out
}

type editToken struct{ kind, data string }

var textTypes = map[string]bool{"": true, "text": true, "input_text": true, "output_text": true}

// editTokens flattens a transcript for comparing two versions of it: a string content and a list of one text block
// are the same text, so turning one into the other is not a change.
func editTokens(value any, out *[]editToken) {
	switch x := value.(type) {
	case string:
		*out = append(*out, editToken{"t", x})
	case []any:
		for _, v := range x {
			editTokens(v, out)
		}
	case []M:
		for _, v := range x {
			editTokens(v, out)
		}
	case map[string]any:
		t, _ := x["type"].(string)
		_, hasType := x["type"]
		if imageTypes[t] {
			*out = append(*out, editToken{"i", imagePayload(x)})
			return
		}
		_, hasContent := x["content"]
		if txt, ok := x["text"].(string); ok && (!hasType || textTypes[t]) && !hasContent {
			*out = append(*out, editToken{"t", txt})
			return
		}
		own := M{}
		for k, v := range x {
			if k != "content" {
				own[k] = v
			}
		}
		kind := "o"
		if jx.Str(own, "role") == "user" && (!hasType || t == "message") {
			kind = "u"
		}
		raw, _ := json.Marshal(own) // map keys are sorted, like sort_keys=True
		*out = append(*out, editToken{kind, string(raw)})
		editTokens(x["content"], out)
	case nil:
	default:
		raw, _ := json.Marshal(x)
		*out = append(*out, editToken{"o", string(raw)})
	}
}

// viewedImages: when an edit only puts images into the transcript, the way the prompt tells the model to view one,
// the new images' sizes; nil when it changed anything else.
func viewedImages(before, after []M) []M {
	var a, b []editToken
	editTokens(before, &a)
	editTokens(after, &b)
	had := map[string]bool{}
	for _, t := range a {
		if t.kind == "i" {
			had[t.data] = true
		}
	}
	var added []string
	for _, t := range b {
		if t.kind == "i" && !had[t.data] {
			added = append(added, t.data)
		}
	}
	if len(added) == 0 {
		return nil
	}
	filter := func(ts []editToken) []editToken {
		var out []editToken
		for _, t := range ts {
			if t.kind != "i" {
				out = append(out, t)
			}
		}
		return out
	}
	a, b = filter(a), filter(b)
	i, label := 0, 0
	for _, t := range b {
		switch {
		case i < len(a) && t == a[i]:
			i++
		case t.kind == "t":
			label += utf8.RuneCountInString(t.data)
		case t.kind != "u":
			return nil
		}
	}
	if i < len(a) || label > viewLabelChars {
		return nil
	}
	out := make([]M, len(added))
	for k, d := range added {
		out[k] = imageSize(d)
	}
	return out
}

// truncateMiddle keeps the start and end of a long text.
func truncateMiddle(text string, limit int, fullPath string) string {
	runes := []rune(text)
	if limit <= 0 || len(runes) <= limit {
		return text
	}
	head := limit / 2
	tail := limit - head
	removed := len(runes) - head - tail
	where := ""
	if fullPath != "" {
		where = "; full output: " + fullPath
	}
	return string(runes[:head]) + fmt.Sprintf("\n…[%d chars truncated%s]…\n", removed, where) +
		string(runes[len(runes)-tail:])
}

// invalidArguments says why a tool call cannot run as given, or "". Streamed inputs can arrive truncated.
func invalidArguments(name string, args any) string {
	m, ok := args.(map[string]any)
	if !ok {
		return name + ": arguments must be a JSON object; nothing was run"
	}
	if name == "bash" {
		if _, ok := m["command"].(string); !ok {
			raw, _ := fsx.Marshal(m, -1)
			return fmt.Sprintf("%s: missing or invalid argument(s) command; nothing was run. Received: %s", name,
				clip(string(raw), 500))
		}
		if t, has := m["timeout_s"]; has && t != nil {
			switch x := t.(type) {
			case float64:
			case string:
				s := strings.TrimSpace(x)
				if s == "" || strings.Trim(s, "0123456789") != "" {
					return "bash: timeout_s must be a number of seconds; nothing was run"
				}
			default:
				return "bash: timeout_s must be a number of seconds; nothing was run"
			}
		}
	}
	return ""
}

// plain is the text of a content value: a string, or the text parts of a list.
func plain(content any) string {
	if s, ok := content.(string); ok {
		return s
	}
	var b strings.Builder
	for _, p := range jx.Maps(jx.ToAny(content)) {
		switch jx.Str(p, "type") {
		case "text", "input_text", "output_text":
			b.WriteString(jx.Text(orEmpty(p["text"])))
		}
	}
	return b.String()
}

func orEmpty(v any) any {
	if v == nil {
		return ""
	}
	return v
}

// replyText is the reply text of output content (text and output_text parts).
func replyText(parts any) string {
	if s, ok := parts.(string); ok {
		return s
	}
	var b strings.Builder
	for _, p := range jx.Maps(jx.ToAny(parts)) {
		if t := jx.Str(p, "type"); t == "text" || t == "output_text" {
			b.WriteString(jx.Str(p, "text"))
		}
	}
	return b.String()
}

func dataURL(u string) (string, string, bool) {
	if !strings.HasPrefix(u, "data:") || !strings.Contains(u, ";base64,") {
		return "", "", false
	}
	rest := u[5:]
	i := strings.Index(rest, ";base64,")
	return rest[:i], rest[i+8:], true
}

// toItems converts a decoded JSON list into transcript items; false when an element is not an object.
func toItems(v any) ([]M, bool) {
	l, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]M, 0, len(l))
	for _, x := range l {
		m, ok := x.(map[string]any)
		if !ok {
			return nil, false
		}
		out = append(out, m)
	}
	return out, true
}
