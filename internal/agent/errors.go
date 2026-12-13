package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/jx"
)

// ErrCancelled: the person stopped the turn (Agent.Cancel from another goroutine).
var ErrCancelled = errors.New("cancelled")

// SessionBusy: another Freeflight process is running a turn in this session directory.
type SessionBusy struct{ Msg string }

func (e *SessionBusy) Error() string { return e.Msg }

// HTTPStatusError: an API answered with an error status. CallModel turns it into a ModelError and decides on
// retries.
type HTTPStatusError struct {
	Status     int
	Body       string
	RetryAfter *float64
}

func (e *HTTPStatusError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// StreamFailure: the stream reported a failure (response.failed or an error event) after the HTTP 200.
type StreamFailure struct {
	Code       string
	Body       string
	RetryAfter *float64
}

func (e *StreamFailure) Error() string {
	c := e.Code
	if c == "" {
		c = "error"
	}
	return c + ": " + clip(e.Body, 2000)
}

func newStreamFailure(code, body string) *StreamFailure {
	f := &StreamFailure{Code: code, Body: body}
	var data map[string]any
	if json.Unmarshal([]byte(body), &data) == nil {
		e, _ := data["error"].(map[string]any)
		if e == nil {
			e = data
		}
		if ms, ok := jx.Float(e["retry_after_ms"]); ok && jx.IsNumber(e["retry_after_ms"]) {
			v := math.Max(0, ms/1000)
			f.RetryAfter = &v
		}
	}
	return f
}

// StreamInterrupted: the stream ended before its final event; the request did not succeed.
type StreamInterrupted struct{ Msg string }

func (e *StreamInterrupted) Error() string { return e.Msg }

// StreamStalled: the connection stayed alive on keep-alives, but no part of the reply came within the idle limit.
type StreamStalled struct{ Msg string }

func (e *StreamStalled) Error() string { return e.Msg }
func (e *StreamStalled) Timeout() bool { return true }

// errUnreadable: a reply that came but could not be parsed.
type errUnreadable struct{ err error }

func (e *errUnreadable) Error() string { return e.err.Error() }

// ModelError is an API call that failed for good. Status 0: no answer at all (the connection, not the service).
type ModelError struct {
	Status   int
	Body     string
	Code     string
	RetriedS float64
}

func newModelError(status int, body string) *ModelError {
	return &ModelError{Status: status, Body: body, Code: auth.ErrorCode(body)}
}

func (e *ModelError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("HTTP %d: %s", e.Status, clip(e.Body, 2000))
	}
	return clip(e.Body, 2000)
}

var (
	editPath  = regexp.MustCompile(`(?i)\b(?:messages|input)(?:\[\d+\]|\.\d+)(?:\.content)?(?:\s|:|$)`)
	editWords = regexp.MustCompile(`(?i)\b(?:missing field|invalid type|unknown variant|unknown field)\b`)
	// Unpaired is the APIs' answer to a tool call without a result (Messages, Responses, Chat Completions).
	Unpaired = regexp.MustCompile("(?i)`tool_use` ids were found without `tool_result` blocks|" +
		"No tool output found for function call|must be followed by tool messages responding to each|" +
		"number of function response parts|not the same number of function calls and responses")
	imageErr = regexp.MustCompile(`(?is)input_image image_url normalization error|\binvalid_image(?:_[a-z]+)?\b|` +
		`\binvalid image\b|\bimage data\b.*\b(?:invalid|valid image|decode)\b`)
)

// RejectsTranscriptEdit reports an error that identifies the edited history as what the service refused.
func (e *ModelError) RejectsTranscriptEdit() bool {
	if e.Status == 400 {
		return true
	}
	if e.Status == 422 {
		// Only content-schema diagnostics identify the edited history, not tool definitions or model settings.
		m := ErrorDetail(e.Body)
		return editPath.MatchString(m) && editWords.MatchString(m)
	}
	// A gateway can accept the HTTP request and reject its tool history inside the stream.
	if e.Status != 200 || (e.Code != "validation_error" && e.Code != "invalid_request_error") {
		return false
	}
	m := ErrorDetail(e.Body)
	return strings.Contains(strings.ToLower(m), "no tool call found for function call output") || Unpaired.MatchString(m)
}

func imageInputError(body string) bool { return imageErr.MatchString(body) }

var (
	titleRe = regexp.MustCompile(`(?is)<title>(.*?)</title>`)
	tagRe   = regexp.MustCompile(`<[^>]+>`)
	wsRe    = regexp.MustCompile(`\s+`)
)

// ErrorDetail is the message inside a service's error body: {"error": {"message"}} (OpenAI, Anthropic, most
// gateways), a list of those (Google), {"message"} or {"detail"}; an HTML page by its title; anything else cut short.
func ErrorDetail(body string) string {
	text := strings.TrimSpace(body)
	var data any
	if json.Unmarshal([]byte(text), &data) == nil {
		if l, ok := data.([]any); ok && len(l) > 0 {
			data = l[0]
		}
		if d, ok := data.(map[string]any); ok {
			inner, has := d["error"]
			if !has {
				inner = d
			}
			if s, ok := inner.(string); ok {
				return innermost(s)
			}
			if m, ok := inner.(map[string]any); ok {
				for _, k := range []string{"message", "detail", "error_description"} {
					if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
						return innermost(s)
					}
				}
			}
			if s, ok := d["detail"].(string); ok {
				return innermost(s)
			}
		}
	}
	if m := titleRe.FindStringSubmatch(text); m != nil {
		return clip(strings.TrimSpace(m[1]), 200)
	}
	text = strings.TrimSpace(wsRe.ReplaceAllString(tagRe.ReplaceAllString(text, " "), " "))
	if text == "" {
		return "no details"
	}
	return clip(text, 400)
}

// innermost: a gateway (LiteLLM, say) puts the service's whole error body inside its own message; the service's
// message is the one that says what is wrong.
func innermost(message string) string {
	if start := strings.Index(message, "{"); start >= 0 {
		dec := json.NewDecoder(strings.NewReader(message[start:]))
		var inner any
		if dec.Decode(&inner) == nil {
			switch inner.(type) {
			case map[string]any, []any:
				raw, _ := json.Marshal(inner)
				deeper := ErrorDetail(string(raw))
				if deeper != "no details" && !strings.HasPrefix(deeper, "{") {
					return deeper
				}
			}
		}
	}
	return clip(strings.TrimSpace(wsRe.ReplaceAllString(message, " ")), 400)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// keep runes whole
	for n > 0 && n < len(s) && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n]
}

// parseRetryAfter reads a Retry-After header: seconds or an HTTP date.
func parseRetryAfter(h http.Header) *float64 {
	if h == nil {
		return nil
	}
	raw := h.Get("Retry-After")
	if raw == "" {
		return nil
	}
	if s, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
		if math.IsInf(s, 0) || math.IsNaN(s) {
			return nil
		}
		v := math.Max(0, s)
		return &v
	}
	if t, err := http.ParseTime(raw); err == nil {
		v := math.Max(0, time.Until(t).Seconds())
		return &v
	}
	return nil
}

const retryDelayS = 0.2
const connectionRetryDelayS = 5.0

func retryDelay(attempt int) float64 {
	if attempt > 32 {
		attempt = 32
	}
	return retryDelayS * math.Pow(2, float64(attempt)) * (0.9 + 0.2*rand.Float64())
}

// connectionFailure: the network or the address is unreachable (not a slow service).
func connectionFailure(err error) bool {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	for _, e := range []syscall.Errno{syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED,
		syscall.ENETDOWN, syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.EPIPE} {
		if errors.Is(err, e) {
			return true
		}
	}
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func certError(err error) bool {
	var ua x509.UnknownAuthorityError
	var hn x509.HostnameError
	var ci x509.CertificateInvalidError
	var cv *tls.CertificateVerificationError
	return errors.As(err, &ua) || errors.As(err, &hn) || errors.As(err, &ci) || errors.As(err, &cv)
}

// networkError: anything that went wrong between here and the service.
func networkError(err error) bool {
	if err == nil {
		return false
	}
	if connectionFailure(err) {
		return true
	}
	var ue *url.Error
	var ne net.Error
	return errors.As(err, &ue) || errors.As(err, &ne) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) || errors.Is(err, context.DeadlineExceeded) || certError(err)
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// connectionProblem says what went wrong with a connection, in words rather than an error's internals.
func connectionProblem(err error) string {
	var si *StreamInterrupted
	var ss *StreamStalled
	switch {
	case err == nil:
		return "no answer"
	case errors.As(err, &si):
		return "the connection was cut before the reply was finished"
	case errors.As(err, &ss):
		return fmt.Sprintf("the service did not answer in time (%s)", ss.Msg)
	case errors.Is(err, syscall.ECONNREFUSED):
		return "the connection was refused (is the service running at that address?)"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "the service's address could not be found (DNS); check the network or api_base"
	}
	if isTimeout(err) {
		return "the service did not answer in time"
	}
	if certError(err) {
		return "could not reach the service: " + err.Error()
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return "could not reach the service: " + ue.Err.Error()
	}
	if connectionFailure(err) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "the connection failed (" + err.Error() + ")"
	}
	return err.Error()
}

// refusedHere: a connection refused by an address on this machine (localhost, 127.x, ::1): nothing listens there.
func refusedHere(err error, apiBase string) bool {
	low := strings.ToLower(err.Error())
	refused := errors.Is(err, syscall.ECONNREFUSED) || strings.Contains(low, "connection refused")
	u, _ := url.Parse(apiBase)
	host := ""
	if u != nil {
		host = strings.ToLower(u.Hostname())
	}
	return refused && (host == "localhost" || host == "::1" || host == "0.0.0.0" || strings.HasPrefix(host, "127."))
}
