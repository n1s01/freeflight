package agent

// Model providers: how the transcript is sent to an API and how the reply is added back to it. Each provider keeps
// the transcript in its own API's native format, so what the model edits in transcript.json is what is sent.
//
// A normalized response is an object with "output" (provider-native output), "usage" in the Responses shape
// (input_tokens incl. cached, input_tokens_details.cached_tokens / cache_write_tokens, output_tokens), "status"
// ("completed" or "incomplete"), "incomplete_details" and "model".

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/opencode"
)

// The three APIs, which are also the three transcript formats.
const (
	Responses = "openai-responses"
	Anthropic = "anthropic"
	Chat      = "openai-chat"
)

// FormatNames are the APIs as the model is told about them.
var FormatNames = map[string]string{Responses: "OpenAI Responses", Anthropic: "Anthropic Messages",
	Chat: "Chat Completions"}

const imageRemoved = "[harness] an attached image was removed because the API rejected it as invalid image data]"

// Call is one tool call the model made.
type Call struct {
	CallID, Name, Arguments, Invalid string
}

// CallInput is what one model call sends: normally the agent's own, a summary request's during compaction.
type CallInput struct {
	Cfg         M
	Prompt      string
	Items       []M
	Tools       []M
	RequestEnds *[]int
}

// Provider is one API.
type Provider interface {
	Name() string
	DefaultBase() string
	DefaultKeyEnv() string
	ImagePart() string // what an image is called in this API's transcript format
	User(parts []M) M  // a user message from Responses-style parts (input_text / input_image)
	Note(text string) M
	AddNote(items []M, model, text string) []M
	ToolResult(callID, output string) M
	Digest(resp M, keepReasoning bool) ([]M, []Call, string)
	OpenCalls(items []M) []string
	PairCalls(items []M, text string) ([]M, int)
	StripImages(items []M) int
	StripReasoning(items []M) ([]M, int)
	Send(a *Agent, in *CallInput, token, kind string) (M, error)
}

// GetProvider is the provider of a name ("" is Responses).
func GetProvider(name string) (Provider, error) {
	switch name {
	case "", Responses:
		return &responsesProvider{}, nil
	case Chat:
		return &chatProvider{}, nil
	case Anthropic:
		return &anthropicProvider{}, nil
	}
	return nil, fmt.Errorf("unknown provider %q; choose one of %s, %s, %s", name, Responses, Chat, Anthropic)
}

// MustProvider is GetProvider for names known to be valid.
func MustProvider(name string) Provider {
	p, err := GetProvider(name)
	if err != nil {
		return &responsesProvider{}
	}
	return p
}

// KeyEnv is the variable that holds the API key of a session with this config. One the config names is used as
// named. The provider's own (OPENAI_API_KEY, ANTHROPIC_API_KEY) stands in only at the provider's own address.
func KeyEnv(cfg M, p Provider) string {
	if named := jx.Str(cfg, "api_key_env"); named != "" {
		return named
	}
	own := strings.TrimRight(p.DefaultBase(), "/")
	base := cfgStr(cfg, "api_base", own)
	if own != "" && strings.TrimRight(base, "/") == own {
		return p.DefaultKeyEnv()
	}
	return ""
}

func opencodeHeaders(a *Agent, cfg M) map[string]string {
	if jx.Str(cfg, "auth") != opencode.Auth {
		return nil
	}
	h := opencode.Headers(a.Meta.SessionID, UserAgent)
	if a.opencodeOrg != "" {
		h[opencode.OrgHeader] = a.opencodeOrg
	}
	return h
}

func responseTimeout(cfg M) time.Duration {
	ms := cfgFloat(cfg, "stream_idle_timeout_ms", 300000)
	if ms < 1 {
		ms = 1
	}
	return time.Duration(ms * float64(time.Millisecond))
}

// keepaliveGrace: a model can be quiet for minutes while the service shows it is alive (thinking with the text
// omitted, a long tool argument held back until whole), so a connection with keep-alives gets several times the
// silent one's limit, enough for any reply, but not forever.
const keepaliveGrace = 4

func stallTimeout(cfg M) time.Duration { return responseTimeout(cfg) * keepaliveGrace }

// ---- HTTP ------------------------------------------------------------------------------------------------------- //

var (
	transportsMu sync.Mutex
	transports   = map[time.Duration]*http.Transport{}
)

func transportFor(timeout time.Duration) *http.Transport {
	transportsMu.Lock()
	defer transportsMu.Unlock()
	if t, ok := transports[timeout]; ok {
		return t
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = timeout
	t.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transports[timeout] = t
	return t
}

// watch is the idle limit of a stream: any byte resets the silent limit; only reply data (not pings or
// keep-alives) resets the stall limit. When one passes, the call is cut.
type watch struct {
	mu                sync.Mutex
	lastAny, lastData time.Time
	idle, stall       time.Duration
	fired             string
	cancel            context.CancelFunc
	done              chan struct{}
}

func newWatch(idle, stall time.Duration, cancel context.CancelFunc) *watch {
	n := time.Now()
	w := &watch{lastAny: n, lastData: n, idle: idle, stall: stall, cancel: cancel, done: make(chan struct{})}
	go w.run()
	return w
}

func (w *watch) run() {
	for {
		w.mu.Lock()
		next := w.lastAny.Add(w.idle)
		if d := w.lastData.Add(w.stall); d.Before(next) {
			next = d
		}
		w.mu.Unlock()
		wait := time.Until(next)
		if wait > 0 {
			select {
			case <-w.done:
				return
			case <-time.After(wait):
			}
			continue
		}
		w.mu.Lock()
		select {
		case <-w.done:
			w.mu.Unlock()
			return
		default:
		}
		if time.Since(w.lastAny) >= w.idle {
			w.fired = "idle"
		} else {
			w.fired = "stall"
		}
		w.mu.Unlock()
		w.cancel()
		return
	}
}

func (w *watch) any() {
	w.mu.Lock()
	w.lastAny = time.Now()
	w.mu.Unlock()
}

func (w *watch) data() {
	w.mu.Lock()
	n := time.Now()
	w.lastAny, w.lastData = n, n
	w.mu.Unlock()
}

func (w *watch) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.done:
	default:
		close(w.done)
	}
}

// err turns what a cut read reported into the timeout it stands for.
func (w *watch) err(orig error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch w.fired {
	case "stall":
		return &StreamStalled{Msg: fmt.Sprintf("only keep-alives and no reply data for %g s", w.stall.Seconds())}
	case "idle":
		return fmt.Errorf("the service did not answer in %g s: %w", w.idle.Seconds(), context.DeadlineExceeded)
	}
	return orig
}

type watchedBody struct {
	r io.Reader
	w *watch
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		b.w.any()
	}
	return n, err
}

var keepaliveData = regexp.MustCompile(`^data:\s*\{\s*"type"\s*:\s*"(?:ping|keepalive)"`)

// lineSource yields a stream's lines one at a time (without the newline); io.EOF at the end.
type lineSource func() ([]byte, error)

func sseLines(r *bufio.Reader, w *watch) lineSource {
	return func() ([]byte, error) {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if w != nil && bytes.HasPrefix(line, []byte("data:")) && !keepaliveData.Match(line) {
				w.data()
			}
			return bytes.TrimRight(line, "\r\n"), nil
		}
		return nil, err
	}
}

// iterSSE calls yield with (event, data) pairs from a server-sent-events stream. yield returning errStop ends it.
func iterSSE(next lineSource, yield func(event, data string) error) error {
	event := ""
	var data []string
	for {
		raw, err := next()
		if err != nil {
			if err == io.EOF {
				if len(data) > 0 {
					return yield(event, strings.Join(data, "\n"))
				}
				return nil
			}
			return err
		}
		line := string(raw)
		if line == "" {
			if len(data) > 0 {
				if err := yield(event, strings.Join(data, "\n")); err != nil {
					return err
				}
			}
			event, data = "", nil
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			data = append(data, value)
		}
	}
}

// errStop ends an iterSSE early without an error.
var errStop = fmt.Errorf("stop")

// post sends a JSON body; reads a stream when one was asked for (the ChatGPT route sends no Content-Type), else
// decodes one JSON value.
func (a *Agent) post(cfg M, u string, headers map[string]string, raw []byte, stream bool,
	read func(next lineSource) (M, error)) (any, error) {
	ctx, cancel := context.WithCancel(a.turnContext())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", u, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", UserAgent)
	}
	client := &http.Client{Transport: transportFor(responseTimeout(cfg))}
	resp, err := client.Do(req)
	if err != nil {
		if a.cancelled() {
			return nil, ErrCancelled
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		return nil, &HTTPStatusError{Status: resp.StatusCode, Body: string(body), RetryAfter: parseRetryAfter(resp.Header)}
	}
	a.setResponseStarted(true)
	w := newWatch(responseTimeout(cfg), stallTimeout(cfg), cancel)
	defer w.stop()
	body := &watchedBody{r: resp.Body, w: w}
	ctype := resp.Header.Get("Content-Type")
	if strings.Contains(ctype, "event-stream") || (stream && !strings.Contains(ctype, "json")) {
		out, err := read(sseLines(bufio.NewReaderSize(body, 64<<10), w))
		if err != nil {
			if a.cancelled() {
				return nil, ErrCancelled
			}
			if sf, ok := err.(*StreamFailure); ok {
				if sf.RetryAfter == nil {
					sf.RetryAfter = parseRetryAfter(resp.Header)
				}
				return nil, sf
			}
			return nil, w.err(err)
		}
		return out, nil
	}
	all, err := io.ReadAll(body)
	if err != nil {
		if a.cancelled() {
			return nil, ErrCancelled
		}
		return nil, w.err(err)
	}
	var v any
	if err := json.Unmarshal(all, &v); err != nil {
		return nil, &errUnreadable{err}
	}
	return v, nil
}

// checkJSONReply: a non-streamed reply that came with HTTP 200. Some services report failures in a 200 body, or a
// connection cut short leaves a body that parses but is not a finished response.
func checkJSONReply(data any, complete func(M) bool) (M, error) {
	m, ok := data.(map[string]any)
	if !ok {
		return nil, &StreamInterrupted{Msg: fmt.Sprintf("the API returned %T instead of a response object", data)}
	}
	if jx.Truthy(m["error"]) {
		e, ok := m["error"].(map[string]any)
		if !ok {
			e = M{"message": jx.Text(m["error"])}
		}
		code := jx.Str(e, "code")
		if code == "" {
			code = jx.Str(e, "type")
		}
		return nil, &StreamFailure{Code: code, Body: fsx.MustJSON(M{"error": e})}
	}
	if !complete(m) {
		return nil, &StreamInterrupted{Msg: "the API returned an unfinished response: " + clip(fsx.MustJSON(m), 500)}
	}
	return m, nil
}

func hostOf(apiBase string) string {
	u, err := url.Parse(apiBase)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func marshalBody(body M) []byte {
	raw, _ := fsx.Marshal(body, -1)
	return raw
}

// UserAgent is what model requests name themselves.
var UserAgent = "freeflight/" + versionString()

func authHeader(token string) map[string]string {
	h := map[string]string{"Content-Type": "application/json"}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	return h
}

var _ = auth.CanonicalUUID
