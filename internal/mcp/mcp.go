// Package mcp reaches MCP servers from the command line: `freeflight mcp tools <server>`, `freeflight mcp call
// <server> <tool>`.
//
// Freeflight gives the model one tool, bash, and that does not change here. A session whose person has set up MCP
// servers is told their names and these commands in its first message; the model lists a server's tools when it
// wants them and calls one like any other command. No tool schema is in the context until the model asks for it.
//
// Servers are named under "mcp_servers" in ~/.freeflight/config.json. One with "command" is started for each call
// and spoken to over its standard input and output; one with "url" over HTTP (the streamable HTTP transport).
// `${NAME}` in env and headers is taken from the environment, so no secret has to be in the file. This client asks
// for tools and nothing else: a server's own requests are answered "not supported".
package mcp

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/version"
)

// M is a JSON object.
type M = map[string]any

// Protocol is the MCP version this client speaks.
const Protocol = "2025-06-18"

// Timeout is how long a server has to answer by default.
const Timeout = 120 * time.Second

var safeExt = regexp.MustCompile(`^[a-z0-9]{1,10}$`)
var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// Error says what went wrong with a server, in words for whoever ran the command.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func fail(format string, args ...any) error { return &Error{fmt.Sprintf(format, args...)} }

// Expand replaces ${NAME} with the environment's value; a name that is not set becomes nothing.
func Expand(v any) string {
	return envRef.ReplaceAllStringFunc(jx.Text(v), func(m string) string {
		return os.Getenv(envRef.FindStringSubmatch(m)[1])
	})
}

// Describe is how a server is shown: its URL or its command line.
func Describe(spec M) string {
	if u := jx.Str(spec, "url"); u != "" {
		return u
	}
	parts := []string{jx.Text(spec["command"])}
	for _, a := range jx.List(spec, "args") {
		parts = append(parts, jx.Text(a))
	}
	return strings.Join(parts, " ")
}

type transport interface {
	send(message M) error
	receive(timeout time.Duration) (M, error)
	close()
}

// ---- stdio --------------------------------------------------------------------------------------------------- //

type stdio struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	inbox  chan M
	mu     sync.Mutex
	errors []string
	done   chan struct{}
}

func newStdio(spec M) (*stdio, error) {
	value := Expand
	if spec["_literal"] == true {
		value = jx.Text
	}
	argv := []string{jx.Text(spec["command"])}
	for _, a := range jx.List(spec, "args") {
		argv = append(argv, jx.Text(a))
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = os.Environ()
	for k, v := range jx.Map(spec, "env") {
		cmd.Env = append(cmd.Env, k+"="+value(v))
	}
	cmd.Dir = jx.Str(spec, "cwd")
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return nil, fail("could not start `%s` (%v)", strings.Join(argv, " "), unwrapExec(err))
	}
	s := &stdio{cmd: cmd, stdin: stdin, inbox: make(chan M, 64), done: make(chan struct{})}
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 1<<28)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var m M
			if json.Unmarshal([]byte(line), &m) == nil && m != nil {
				s.inbox <- m
			} else { // a server that prints something else on stdout: not a message
				s.note(line)
			}
		}
		close(s.done)
	}()
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			s.note(strings.TrimRight(sc.Text(), " \t"))
		}
	}()
	return s, nil
}

func unwrapExec(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func (s *stdio) note(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errors = append(s.errors, line)
	if len(s.errors) > 40 {
		s.errors = s.errors[len(s.errors)-40:]
	}
}

func (s *stdio) said() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	tail := strings.TrimSpace(strings.Join(s.errors, "\n"))
	if tail == "" {
		return ""
	}
	if len(tail) > 2000 {
		tail = tail[len(tail)-2000:]
	}
	return "; it said:\n" + tail
}

func (s *stdio) send(m M) error {
	raw, _ := json.Marshal(m)
	if _, err := s.stdin.Write(append(raw, '\n')); err != nil {
		return fail("the server stopped%s", s.said())
	}
	return nil
}

func (s *stdio) receive(timeout time.Duration) (M, error) {
	select {
	case m := <-s.inbox:
		return m, nil
	case <-s.done:
		select {
		case m := <-s.inbox:
			return m, nil
		default:
		}
		exited := make(chan error, 1)
		go func() { exited <- s.cmd.Wait() }()
		select {
		case <-exited:
			code := -1
			if s.cmd.ProcessState != nil {
				code = s.cmd.ProcessState.ExitCode()
			}
			return nil, fail("the server stopped (exit status %d)%s", code, s.said())
		case <-time.After(100 * time.Millisecond):
			return nil, fail("the server closed its output before replying%s", s.said())
		}
	case <-time.After(timeout):
		return nil, fail("no answer from the server in %g seconds%s", timeout.Seconds(), s.said())
	}
}

func (s *stdio) close() {
	_ = s.stdin.Close()
	exited := make(chan struct{})
	go func() { _ = s.cmd.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		_ = s.cmd.Process.Kill()
	}
}

// ---- streamable HTTP ----------------------------------------------------------------------------------------- //

type httpTransport struct {
	url     string
	headers map[string]string
	session string
	version string
	inbox   []M
	timeout time.Duration
}

func newHTTP(spec M, timeout time.Duration) *httpTransport {
	value := Expand
	if spec["_literal"] == true {
		value = jx.Text
	}
	h := &httpTransport{url: jx.Str(spec, "url"), headers: map[string]string{}, timeout: timeout}
	for k, v := range jx.Map(spec, "headers") {
		h.headers[k] = value(v)
	}
	return h
}

func (h *httpTransport) send(message M) error {
	raw, _ := json.Marshal(message)
	req, err := http.NewRequest("POST", h.url, bytes.NewReader(raw))
	if err != nil {
		return fail("could not reach %s (%v)", h.url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "freeflight/"+version.Version)
	for k, v := range h.headers {
		req.Header.Set(k, v)
	}
	if h.session != "" {
		req.Header.Set("Mcp-Session-Id", h.session)
	}
	if h.version != "" {
		req.Header.Set("MCP-Protocol-Version", h.version)
	}
	resp, err := (&http.Client{Timeout: h.timeout}).Do(req)
	if err != nil {
		return fail("could not reach %s (%v)", h.url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		detail := strings.TrimSpace(string(body))
		if detail != "" {
			detail = ": " + detail
		}
		return fail("the server answered HTTP %d%s", resp.StatusCode, detail)
	}
	if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
		h.session = s
	}
	kind := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	if kind != "text/event-stream" {
		body, _ := io.ReadAll(resp.Body)
		if len(bytes.TrimSpace(body)) > 0 {
			h.take(string(body))
		}
		return nil
	}
	var wanted any
	if _, isReq := message["method"]; isReq {
		wanted = message["id"]
	}
	var data []string
	r := bufio.NewReader(resp.Body)
	for {
		line, err := r.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimLeft(line[5:], " "))
		} else if line == "" && len(data) > 0 {
			h.take(strings.Join(data, "\n"))
			data = nil
			if wanted != nil && h.answered(wanted) {
				return nil
			}
		}
		if err != nil {
			break
		}
	}
	if len(data) > 0 {
		h.take(strings.Join(data, "\n"))
	}
	return nil
}

func (h *httpTransport) answered(id any) bool {
	for _, m := range h.inbox {
		_, isReq := m["method"]
		_, hasResult := m["result"]
		_, hasErr := m["error"]
		if !isReq && fmt.Sprint(m["id"]) == fmt.Sprint(id) && (hasResult || hasErr) {
			return true
		}
	}
	return false
}

func (h *httpTransport) take(text string) {
	var v any
	if json.Unmarshal([]byte(text), &v) != nil {
		return
	}
	if list, ok := v.([]any); ok {
		h.inbox = append(h.inbox, jx.Maps(list)...)
	} else if m, ok := v.(map[string]any); ok {
		h.inbox = append(h.inbox, m)
	}
}

func (h *httpTransport) receive(time.Duration) (M, error) {
	if len(h.inbox) == 0 {
		return nil, fail("the server's answer did not hold the reply that was asked for")
	}
	m := h.inbox[0]
	h.inbox = h.inbox[1:]
	return m, nil
}

func (h *httpTransport) close() {}

// ---- client -------------------------------------------------------------------------------------------------- //

// Client is one connection to a server.
type Client struct {
	Name    string
	timeout time.Duration
	n       int
	t       transport
}

// Open starts (or reaches) the server and initializes the session.
func Open(name string, spec M, timeout time.Duration) (*Client, error) {
	c := &Client{Name: name, timeout: timeout}
	var h *httpTransport
	if jx.Str(spec, "url") != "" {
		h = newHTTP(spec, timeout)
		c.t = h
	} else {
		s, err := newStdio(spec)
		if err != nil {
			return nil, err
		}
		c.t = s
	}
	hello, err := c.request("initialize", M{"protocolVersion": Protocol, "capabilities": M{},
		"clientInfo": M{"name": "freeflight", "version": version.Version}})
	if err == nil {
		if h != nil {
			h.version = jx.Str(hello, "protocolVersion")
			if h.version == "" {
				h.version = Protocol
			}
		}
		err = c.t.send(M{"jsonrpc": "2.0", "method": "notifications/initialized"})
	}
	if err != nil {
		c.t.close()
		return nil, err
	}
	return c, nil
}

// Close ends the session (a stdio server is stopped).
func (c *Client) Close() { c.t.close() }

func (c *Client) request(method string, params M) (M, error) {
	c.n++
	wanted := c.n
	msg := M{"jsonrpc": "2.0", "id": wanted, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if err := c.t.send(msg); err != nil {
		return nil, err
	}
	for {
		m, err := c.t.receive(c.timeout)
		if err != nil {
			return nil, err
		}
		if method, isReq := m["method"].(string); isReq { // the server's own request or notification
			if id, ok := m["id"]; ok {
				reply := M{"jsonrpc": "2.0", "id": id}
				if method == "ping" {
					reply["result"] = M{}
				} else {
					reply["error"] = M{"code": -32601, "message": "not supported by this client"}
				}
				if err := c.t.send(reply); err != nil {
					return nil, err
				}
			}
			continue
		}
		if jx.Int(m["id"]) != wanted {
			continue
		}
		if e := m["error"]; jx.Truthy(e) {
			if em, ok := e.(map[string]any); ok {
				return nil, &Error{jx.Text(em["message"])}
			}
			return nil, &Error{jx.Text(e)}
		}
		result, _ := m["result"].(map[string]any)
		if result == nil {
			result = M{}
		}
		return result, nil
	}
}

// Tools lists the server's tools, every page of them.
func (c *Client) Tools() ([]M, error) {
	var found []M
	var cursor string
	seen := map[string]bool{}
	for page := 0; page < 50; page++ { // pages; no real server has this many
		var params M
		if cursor != "" {
			params = M{"cursor": cursor}
		}
		res, err := c.request("tools/list", params)
		if err != nil {
			return nil, err
		}
		for _, t := range jx.Maps(res["tools"]) {
			if jx.Truthy(t["name"]) {
				found = append(found, t)
			}
		}
		next, ok := res["nextCursor"]
		if !jx.Truthy(next) {
			return found, nil
		}
		cursor, ok = next.(string)
		if !ok || seen[cursor] {
			return nil, fail("the server returned an invalid or repeated tools/list cursor")
		}
		seen[cursor] = true
	}
	return nil, fail("the server's tool list exceeded 50 pages; the list is incomplete")
}

// Call calls one tool.
func (c *Client) Call(tool string, arguments M) (M, error) {
	return c.request("tools/call", M{"name": tool, "arguments": arguments})
}

// ResultText is a tool's result as text: its text parts, and for anything else (an image, a resource) where it was
// saved or what it is.
func ResultText(result M, saveDir string) string {
	var out []string
	for _, part := range jx.Maps(result["content"]) {
		switch kind := jx.Str(part, "type"); {
		case kind == "text":
			out = append(out, jx.Text(orEmpty(part["text"])))
		case (kind == "image" || kind == "audio") && jx.Truthy(part["data"]):
			mime := jx.Str(part, "mimeType")
			if mime == "" {
				mime = "application/octet-stream"
			}
			sub := mime
			if _, after, ok := strings.Cut(mime, "/"); ok {
				sub = after
			}
			ext := strings.ToLower(strings.TrimSpace(strings.SplitN(strings.SplitN(sub, "+", 2)[0], ";", 2)[0]))
			if !safeExt.MatchString(ext) {
				ext = "bin"
			}
			folder := saveDir
			if folder == "" {
				folder, _ = os.MkdirTemp("", "freeflight-mcp-")
			}
			path := filepath.Join(folder, fmt.Sprintf("%s-%d.%s", kind, len(out)+1, ext))
			data, err := base64.StdEncoding.DecodeString(jx.Str(part, "data"))
			if err == nil {
				err = os.WriteFile(path, data, 0o644)
			}
			if err != nil {
				out = append(out, fmt.Sprintf("[%s (%s) could not be saved: %v]", kind, mime, err))
			} else {
				out = append(out, fmt.Sprintf("[%s (%s) saved to %s]", kind, mime, path))
			}
		case kind == "resource" && jx.Map(part, "resource") != nil:
			res := jx.Map(part, "resource")
			if res["text"] != nil {
				out = append(out, jx.Text(res["text"]))
			} else {
				out = append(out, fmt.Sprintf("[resource %s]", jx.Text(res["uri"])))
			}
		case kind == "resource_link":
			out = append(out, fmt.Sprintf("[resource %s]", jx.Text(part["uri"])))
		default:
			raw, _ := json.Marshal(part)
			out = append(out, string(raw))
		}
	}
	if len(out) == 0 && result["structuredContent"] != nil {
		raw, _ := json.MarshalIndent(result["structuredContent"], "", " ")
		out = append(out, string(raw))
	}
	return strings.Join(out, "\n")
}

func orEmpty(v any) any {
	if v == nil {
		return ""
	}
	return v
}
