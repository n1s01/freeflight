package agent

// The call trace: a lossless record of what the model was sent and what came back, cheap enough to keep for every
// call. It lives outside every directory the model reads or edits (TraceDir): it holds the context the model
// removed, so the model must not be able to look it up there.
//
//	blobs.jsonl      every distinct JSON value once, keyed by the sha256 of its JSON: {"h": ..., "v": ...}
//	requests.jsonl   per attempt to call the model, a request line and then its outcome; per context edit, the
//	                 hashes it removed and added; notes such as streamed reasoning summaries.
//
// A request is its frame (everything but the item list) with the item list put back under `key`; the list is the
// first `keep` items of the previous request's list followed by `add`. `sha` is the sha256 of the bytes sent.

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
)

const traceHole = "<items>"

// TraceDir is where the trace of a run rooted at root goes: beside it, never inside. A session
// ($FREEFLIGHT_HOME/sessions/<id>) uses $FREEFLIGHT_HOME/trace/<id>; anything else a hidden sibling.
func TraceDir(root string) string {
	parent := filepath.Dir(root)
	if filepath.Base(parent) == "sessions" {
		return filepath.Join(filepath.Dir(parent), "trace", filepath.Base(root))
	}
	return filepath.Join(parent, "."+filepath.Base(root)+".trace")
}

func traceJSON(v any) string {
	raw, _ := fsx.Marshal(v, -1)
	return string(raw)
}

// MarkCachePoints puts a prompt-cache breakpoint on the last content block of each item in points; items are not
// changed.
func MarkCachePoints(items []M, points []int) []M {
	if len(points) == 0 {
		return items
	}
	out := append([]M(nil), items...)
	for _, i := range points {
		content := append([]any(nil), jx.List(out[i], "content")...)
		if len(content) == 0 {
			continue
		}
		last, _ := content[len(content)-1].(map[string]any)
		cl := jx.Copy(last)
		cl["cache_control"] = M{"type": "ephemeral"}
		content[len(content)-1] = cl
		o := jx.Copy(out[i])
		o["content"] = content
		out[i] = o
	}
	return out
}

// Trace writes a session's call trace.
type Trace struct {
	dir, blobs, requests string
	seen                 map[string]bool
	n                    int
	last                 []string
}

// NewTrace opens (or continues) the trace in dir.
func NewTrace(dir string) *Trace {
	_ = os.MkdirAll(dir, 0o755)
	t := &Trace{dir: dir, blobs: filepath.Join(dir, "blobs.jsonl"), requests: filepath.Join(dir, "requests.jsonl"),
		seen: map[string]bool{}}
	if f, err := os.Open(t.blobs); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<30)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, `{"h":"`) && len(line) >= 70 {
				t.seen[line[6:70]] = true
			}
		}
		f.Close()
	}
	for _, rec := range traceLines(t.requests) {
		if jx.Str(rec, "kind") == "request" {
			keep := jx.Int(rec["keep"])
			if keep > len(t.last) {
				keep = len(t.last)
			}
			t.n = jx.Int(rec["n"])
			t.last = append(append([]string(nil), t.last[:keep]...), strs(rec["add"])...)
		}
	}
	return t
}

func strs(v any) []string {
	var out []string
	for _, x := range jx.ToAny(v).([]any) {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Put stores a value once and returns its hash.
func (t *Trace) Put(value any) string {
	text := traceJSON(value)
	h := fsx.SHA([]byte(text))
	if !t.seen[h] {
		appendLine(t.blobs, `{"h":"`+h+`","v":`+text+`}`)
		t.seen[h] = true
	}
	return h
}

// Request records a request about to be sent (its items unmarked, cachePoints beside them); returns its number.
func (t *Trace) Request(body M, key string, turn int, cachePoints []int, sent []byte) int {
	items := jx.Maps(body[key])
	hs := make([]string, len(items))
	for i, it := range items {
		hs[i] = t.Put(it)
	}
	keep := 0
	for keep < len(hs) && keep < len(t.last) && hs[keep] == t.last[keep] {
		keep++
	}
	frame := M{}
	for k, v := range body {
		if k == key {
			frame[k] = traceHole
		} else {
			frame[k] = v
		}
	}
	t.n++
	rec := M{"n": t.n, "kind": "request", "ts": now(), "turn": turn, "frame": t.Put(frame), "key": key,
		"keep": keep, "add": hs[keep:], "items": len(hs), "sha": fsx.SHA(sent), "bytes": len(sent)}
	if len(cachePoints) > 0 {
		rec["cache_points"] = cachePoints
	}
	t.write(rec)
	t.last = hs
	return t.n
}

// Response records the outcome of request n.
func (t *Trace) Response(n int, ok bool, fields M) {
	if out, isList := fields["output"].([]any); isList {
		hs := make([]string, len(out))
		for i, it := range out {
			hs[i] = t.Put(it)
		}
		fields["output"] = hs
	}
	rec := M{"n": n, "kind": "response", "ts": now(), "ok": ok}
	for k, v := range fields {
		rec[k] = v
	}
	t.write(rec)
}

// Note records something else about request n, e.g. a streamed reasoning summary.
func (t *Trace) Note(n int, kind string, fields M) {
	rec := M{"kind": kind, "ts": now()}
	if n > 0 {
		rec["n"] = n
	} else {
		rec["n"] = nil
	}
	for k, v := range fields {
		rec[k] = v
	}
	t.write(rec)
}

// Edit records a context edit: the items before it and after it.
func (t *Trace) Edit(turn int, when string, old, new []M) {
	before := make([]string, len(old))
	for i, it := range old {
		before[i] = t.Put(it)
	}
	after := make([]string, len(new))
	for i, it := range new {
		after[i] = t.Put(it)
	}
	inB, inA := map[string]bool{}, map[string]bool{}
	for _, h := range before {
		inB[h] = true
	}
	for _, h := range after {
		inA[h] = true
	}
	removed, added := []string{}, []string{}
	for _, h := range before {
		if !inA[h] {
			removed = append(removed, h)
		}
	}
	for _, h := range after {
		if !inB[h] {
			added = append(added, h)
		}
	}
	t.write(M{"kind": "edit", "ts": now(), "turn": turn, "when": when, "removed": removed, "added": added,
		"after": after})
}

func (t *Trace) write(rec M) { appendLine(t.requests, traceJSON(rec)) }

func appendLine(path, line string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line + "\n")
}

func traceLines(path string) []M {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []M
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<30)
	for sc.Scan() {
		var m M
		if json.Unmarshal(sc.Bytes(), &m) == nil { // a line cut by a crash mid-write is skipped
			out = append(out, m)
		}
	}
	return out
}

func now() float64 { return float64(time.Now().UnixMilli()) / 1000 }

// TraceReader rebuilds what a run's model calls sent and received, and what its context edits did.
type TraceReader struct {
	Blobs     map[string]any
	Requests  map[int]M
	Order     []int
	Responses map[int][]M
	Edits     []M
	Notes     []M
}

// ReadTrace loads the trace in dir.
func ReadTrace(dir string) *TraceReader {
	r := &TraceReader{Blobs: map[string]any{}, Requests: map[int]M{}, Responses: map[int][]M{}}
	for _, rec := range traceLines(filepath.Join(dir, "blobs.jsonl")) {
		r.Blobs[jx.Str(rec, "h")] = rec["v"]
	}
	var last []string
	for _, rec := range traceLines(filepath.Join(dir, "requests.jsonl")) {
		switch jx.Str(rec, "kind") {
		case "request":
			keep := jx.Int(rec["keep"])
			if keep > len(last) {
				keep = len(last)
			}
			last = append(append([]string(nil), last[:keep]...), strs(rec["add"])...)
			rec["list"] = last
			n := jx.Int(rec["n"])
			r.Requests[n] = rec
			r.Order = append(r.Order, n)
		case "edit":
			r.Edits = append(r.Edits, rec)
		case "response":
			n := jx.Int(rec["n"])
			r.Responses[n] = append(r.Responses[n], rec)
		default:
			r.Notes = append(r.Notes, rec)
		}
	}
	return r
}

// Body is request n exactly as it was sent.
func (r *TraceReader) Body(n int) M {
	rec := r.Requests[n]
	frame := jx.Copy(r.Blobs[jx.Str(rec, "frame")].(map[string]any))
	list, _ := rec["list"].([]string)
	items := make([]M, len(list))
	for i, h := range list {
		items[i], _ = r.Blobs[h].(map[string]any)
	}
	var points []int
	for _, p := range jx.List(rec, "cache_points") {
		points = append(points, jx.Int(p))
	}
	frame[jx.Str(rec, "key")] = MarkCachePoints(items, points)
	return frame
}

// Check reports whether request n rebuilds to the bytes that were sent.
func (r *TraceReader) Check(n int) bool {
	raw, _ := fsx.Marshal(r.Body(n), -1)
	return fsx.SHA(raw) == jx.Str(r.Requests[n], "sha")
}
