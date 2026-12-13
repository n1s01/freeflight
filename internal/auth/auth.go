// Package auth is Sign in with ChatGPT (OpenAI's self-serve flow for open-source, locally run apps), the saved API
// keys, and the HTTP helpers the sign-in uses.
//
// The first sign-in registers this app with client_id=dynamic_agent_client; OpenAI returns an issued client ID
// bound to the user and workspace, which every later sign-in and refresh uses. Credentials live in
// $FREEFLIGHT_HOME/auth.json, written atomically with mode 0600. Tokens are never logged or printed.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/n1s01/freeflight/internal/fsx"
	"github.com/n1s01/freeflight/internal/jx"
	"github.com/n1s01/freeflight/internal/version"
)

const (
	AgentName       = "Freeflight"
	DynamicClientID = "dynamic_agent_client"
	Resource        = "https://api.openai.com/v1"
	PlanScope       = "chatgpt.tokens.use.direct"
	Scope           = "openid profile email offline_access resource.invoke " + PlanScope
	CallbackPath    = "/auth/callback"
	DefaultPort     = 1455
	UsageURL        = "https://chatgpt.com/settings/usage"
	refreshMarginS  = 300 // refresh this close to expiry so no request starts with a token about to lapse
)

// Refresh errors after which the token set is unusable: clear it and sign in again with the issued client ID.
var terminalRefreshErrors = map[string]bool{"invalid_grant": true, "invalid_refresh_token": true,
	"token_expired": true, "refresh_token_expired": true, "refresh_token_invalidated": true,
	"refresh_token_reused": true}

// Error is a sign-in or refresh problem; temporary unless NeedLogin is set.
type Error struct {
	Msg       string
	NeedLogin bool
}

func (e *Error) Error() string { return e.Msg }

func authErr(format string, a ...any) error { return &Error{Msg: fmt.Sprintf(format, a...)} }
func needLogin(format string, a ...any) error {
	return &Error{Msg: fmt.Sprintf(format, a...), NeedLogin: true}
}

// IsNeedLogin reports whether err says the person has to sign in again.
func IsNeedLogin(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.NeedLogin
}

// Base is the sign-in service; the variable exists for tests.
func Base() string {
	if b := os.Getenv("FREEFLIGHT_AUTH_BASE"); b != "" {
		return strings.TrimRight(b, "/")
	}
	return "https://auth.openai.com"
}

func b64url(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b64url(b)
}

// JWTClaims decodes a token's payload without verifying it (see CheckIDToken).
func JWTClaims(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil, authErr("malformed ID token")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil, authErr("malformed ID token (%v)", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, authErr("malformed ID token (%v)", err)
	}
	return claims, nil
}

// ErrorCode is the code in a service's error body: {"error": {"code"|"type"}}, {"error": "x"} or {"code"}.
func ErrorCode(body string) string {
	var data map[string]any
	if json.Unmarshal([]byte(body), &data) != nil || data == nil {
		return ""
	}
	switch e := data["error"].(type) {
	case map[string]any:
		if c := jx.Str(e, "code"); c != "" {
			return c
		}
		return jx.Str(e, "type")
	case string:
		return e
	}
	return jx.Str(data, "code")
}

// HTTPError is a non-2xx answer from one of the helpers below.
type HTTPError struct {
	Status int
	Body   string
	Header http.Header
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

var client = &http.Client{}

func do(req *http.Request, timeout time.Duration) ([]byte, error) {
	req.Header.Set("User-Agent", version.UserAgent)
	c := *client
	c.Timeout = timeout
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, &HTTPError{Status: resp.StatusCode, Body: string(raw), Header: resp.Header}
	}
	return raw, nil
}

// PostForm posts urlencoded fields and decodes the JSON answer.
func PostForm(u string, fields map[string]string, timeout time.Duration) (map[string]any, error) {
	form := url.Values{}
	for k, v := range fields {
		form.Set(k, v)
	}
	req, err := http.NewRequest("POST", u, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	raw, err := do(req, timeout)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if strings.TrimSpace(string(raw)) == "" {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// PostJSON posts body as JSON and decodes the JSON answer.
func PostJSON(u string, body map[string]any, timeout time.Duration) (map[string]any, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", u, strings.NewReader(string(data)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	raw, err := do(req, timeout)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if strings.TrimSpace(string(raw)) == "" {
		return out, nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetJSON fetches and decodes a JSON document, with a bearer token when one is given.
func GetJSON(u, token string, timeout time.Duration) (any, error) {
	h := map[string]string{}
	if token != "" {
		h["Authorization"] = "Bearer " + token
	}
	return GetJSONWith(u, h, timeout)
}

// GetJSONWith fetches and decodes a JSON document, sending headers.
func GetJSONWith(u string, headers map[string]string, timeout time.Duration) (any, error) {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	raw, err := do(req, timeout)
	if err != nil {
		return nil, err
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ---- store ------------------------------------------------------------------------------------------------------ //

// Store is auth.json: {"active": <subject>, "accounts": {<subject>: record}, "api_keys": {...}}.
type Store struct {
	Root string
	Path string
}

// NewStore is the store in $FREEFLIGHT_HOME.
func NewStore() *Store { return StoreAt(fsx.Home()) }

// StoreAt is the store in root.
func StoreAt(root string) *Store { return &Store{Root: root, Path: filepath.Join(root, "auth.json")} }

// Load reads auth.json; a missing file is empty.
func (s *Store) Load() map[string]any {
	data := fsx.ReadObject(s.Path)
	if _, ok := data["active"]; !ok {
		data["active"] = nil
	}
	if _, ok := data["accounts"].(map[string]any); !ok {
		data["accounts"] = map[string]any{}
	}
	return data
}

// Save writes auth.json privately.
func (s *Store) Save(data map[string]any) error {
	raw, err := fsx.Marshal(data, 1)
	if err != nil {
		return err
	}
	return fsx.WritePrivate(s.Path, append(raw, '\n'))
}

// HostID is an opaque, stable, per-install ID (urn:uuid form), created once before the first sign-in.
func (s *Store) HostID() string {
	path := filepath.Join(s.Root, "host_id")
	if raw, err := os.ReadFile(path); err == nil {
		v := strings.TrimSpace(string(raw))
		if strings.HasPrefix(v, "urn:uuid:") {
			return v
		}
	}
	v := "urn:uuid:" + NewUUID()
	_ = fsx.WritePrivate(path, []byte(v+"\n"))
	return v
}

func active(data map[string]any) map[string]any {
	id, _ := data["active"].(string)
	if id == "" {
		return nil
	}
	acct, _ := jx.Map(data, "accounts")[id].(map[string]any)
	return acct
}

// Active is the account in use, or nil.
func (s *Store) Active() map[string]any { return active(s.Load()) }

// HasLogin reports a ChatGPT sign-in that can use the plan.
func (s *Store) HasLogin() bool {
	a := s.Active()
	return a != nil && jx.Str(a, "refresh_token") != "" && jx.Truthy(a["plan_usage"])
}

// APIKeys are the keys saved with `freeflight login <provider>`, by the variable they stand in for.
func (s *Store) APIKeys() map[string]string {
	out := map[string]string{}
	for k, v := range jx.Map(s.Load(), "api_keys") {
		if str, ok := v.(string); ok && str != "" {
			out[k] = str
		}
	}
	return out
}

// Update changes auth.json under its lock, so two processes refreshing a token do not lose each other's write.
func (s *Store) Update(change func(data map[string]any) error) error {
	lock, err := fsx.LockFile(filepath.Join(s.Root, "auth.lock"))
	if err != nil {
		return err
	}
	defer lock.Unlock()
	data := s.Load()
	if err := change(data); err != nil {
		return err
	}
	return s.Save(data)
}

// SetAPIKey saves a key under name, or removes it with "". Returns whether anything changed.
func (s *Store) SetAPIKey(name, value string) (bool, error) {
	lock, err := fsx.LockFile(filepath.Join(s.Root, "auth.lock"))
	if err != nil {
		return false, err
	}
	defer lock.Unlock()
	data := s.Load()
	keys, _ := data["api_keys"].(map[string]any)
	if keys == nil {
		keys = map[string]any{}
	}
	if value == "" {
		if _, ok := keys[name]; !ok {
			return false, nil
		}
		delete(keys, name)
	} else {
		keys[name] = value
	}
	data["api_keys"] = keys
	return true, s.Save(data)
}

// AccessToken is a valid access token for the active account, refreshed when near expiry (or when forced).
func (s *Store) AccessToken(force bool) (string, error) {
	acct := s.Active()
	if acct == nil || jx.Str(acct, "refresh_token") == "" {
		return "", needLogin("not signed in with ChatGPT; run `freeflight login`")
	}
	exp, _ := jx.Float(acct["expires_at"])
	if !force && exp-refreshMarginS > float64(time.Now().Unix()) {
		return jx.Str(acct, "access_token"), nil
	}
	seen := jx.Str(acct, "access_token")
	// Refresh tokens rotate, and a race between two processes invalidates one of them.
	lock, err := fsx.LockFile(filepath.Join(s.Root, "auth.lock"))
	if err != nil {
		return "", authErr("token refresh failed (%v)", err)
	}
	defer lock.Unlock()
	data := s.Load()
	acct = active(data)
	if acct == nil || jx.Str(acct, "refresh_token") == "" {
		return "", needLogin("not signed in with ChatGPT; run `freeflight login`")
	}
	exp, _ = jx.Float(acct["expires_at"])
	fresh := exp-refreshMarginS > float64(time.Now().Unix())
	if fresh && (!force || jx.Str(acct, "access_token") != seen) {
		return jx.Str(acct, "access_token"), nil
	}
	token, err := PostForm(Base()+"/api/accounts/oauth/token", map[string]string{
		"grant_type": "refresh_token", "client_id": jx.Str(acct, "client_id"),
		"refresh_token": jx.Str(acct, "refresh_token"), "resource": Resource}, 60*time.Second)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) {
			code := ErrorCode(he.Body)
			if terminalRefreshErrors[code] {
				clearTokens(acct)
				_ = s.Save(data)
				return "", needLogin("the ChatGPT sign-in is no longer valid (%s); run `freeflight login`", code)
			}
			if code == "" {
				code = "no error code"
			}
			return "", authErr("token refresh failed (HTTP %d, %s)", he.Status, code)
		}
		return "", authErr("token refresh failed (%T)", err)
	}
	if err := applyTokenResponse(acct, token); err != nil {
		return "", err
	}
	if err := s.Save(data); err != nil {
		return "", err
	}
	return jx.Str(acct, "access_token"), nil
}

func clearTokens(acct map[string]any) {
	for _, k := range []string{"access_token", "refresh_token", "id_token", "expires_at"} {
		delete(acct, k)
	}
}

// applyTokenResponse replaces access token, expiry, scopes and (rotated) refresh token together.
func applyTokenResponse(acct, token map[string]any) error {
	for _, f := range []string{"access_token", "refresh_token", "expires_in"} {
		if !jx.Truthy(token[f]) {
			return authErr("token response is missing %s", f)
		}
	}
	scopes := strings.Fields(jx.Str(token, "scope"))
	if len(scopes) == 0 {
		for _, s := range jx.List(acct, "scopes") {
			if str, ok := s.(string); ok {
				scopes = append(scopes, str)
			}
		}
	}
	plan := false
	sc := make([]any, len(scopes))
	for i, s := range scopes {
		sc[i] = s
		plan = plan || s == PlanScope
	}
	expiresIn, _ := jx.Float(token["expires_in"])
	tt := jx.Str(token, "token_type")
	if tt == "" {
		tt = "Bearer"
	}
	acct["access_token"] = token["access_token"]
	acct["refresh_token"] = token["refresh_token"]
	acct["token_type"] = tt
	acct["expires_at"] = float64(time.Now().Unix()) + expiresIn
	acct["scopes"] = sc
	acct["plan_usage"] = plan
	acct["saved_at"] = time.Now().UTC().Format("2006-01-02T15:04:05Z")
	if jx.Truthy(token["id_token"]) {
		acct["id_token"] = token["id_token"]
	}
	return nil
}

// ---- sign-in ---------------------------------------------------------------------------------------------------- //

// CheckIDToken validates the ID token's claims. It comes straight from the token endpoint over TLS, which OpenID
// Connect Core (3.1.3.7) accepts in place of checking the signature.
func CheckIDToken(idToken, clientID, nonce string) (map[string]any, error) {
	claims, err := JWTClaims(idToken)
	if err != nil {
		return nil, err
	}
	if jx.Str(claims, "iss") != Base() {
		return nil, authErr("ID token issuer does not match")
	}
	found := false
	switch aud := claims["aud"].(type) {
	case string:
		found = aud == clientID
	case []any:
		for _, a := range aud {
			found = found || a == clientID
		}
	}
	if !found {
		return nil, authErr("ID token audience does not match the issued client ID")
	}
	if exp, _ := jx.Float(claims["exp"]); exp < float64(time.Now().Unix()-60) {
		return nil, authErr("ID token has expired")
	}
	if jx.Str(claims, "nonce") != nonce {
		return nil, authErr("ID token nonce does not match this sign-in")
	}
	if jx.Str(claims, "sub") == "" {
		return nil, authErr("ID token has no subject")
	}
	return claims, nil
}

// LoginOptions tune Login.
type LoginOptions struct {
	NewAccount  bool
	Port        int
	OpenBrowser func(string) // nil: the system browser
	Notify      func(string)
	Timeout     time.Duration
}

// OpenURL opens u in the system browser.
func OpenURL(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	_ = cmd.Start()
}

const callbackPage = "<!doctype html><meta charset=utf-8><title>Freeflight</title>" +
	"<body style='font-family:system-ui;padding:3em'><p>%s</p></body>"

// Login runs the browser sign-in. Returns the account record and whether it was the first sign-in.
func Login(store *Store, opt LoginOptions) (map[string]any, bool, error) {
	if opt.Port == 0 {
		opt.Port = DefaultPort
	}
	if opt.Timeout == 0 {
		opt.Timeout = 10 * time.Minute
	}
	if opt.Notify == nil {
		opt.Notify = func(s string) { fmt.Println(s) }
	}
	hostID := store.HostID()
	var existing map[string]any
	if !opt.NewAccount {
		existing = store.Active()
	}
	reauth := existing != nil && jx.Str(existing, "client_id") != ""
	clientID := DynamicClientID
	if reauth {
		clientID = jx.Str(existing, "client_id")
	}
	verifierRaw := make([]byte, 32)
	_, _ = rand.Read(verifierRaw)
	verifier := b64url(verifierRaw)
	state, nonce := randomToken(32), randomToken(32)

	// The listener is started before the browser opens; only the port may vary.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", opt.Port))
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, false, err
		}
	}
	port := ln.Addr().(*net.TCPAddr).Port
	redirect := fmt.Sprintf("http://127.0.0.1:%d%s", port, CallbackPath) // 127.0.0.1, never localhost
	result := make(chan url.Values, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		page := func(status int, text string) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(status)
			fmt.Fprintf(w, callbackPage, text)
		}
		if r.URL.Path != CallbackPath {
			page(404, "Not found.")
			return
		}
		q := r.URL.Query()
		if q.Get("state") != state { // validate state before anything else
			page(400, "This sign-in link does not match the pending Freeflight sign-in.")
			return
		}
		switch {
		case q.Get("error") != "":
			page(400, "ChatGPT was not connected. You can close this window.")
		case q.Get("code") == "":
			page(400, "The callback did not contain an authorization code.")
			q = url.Values{"error": {"missing_code"}}
		default:
			page(200, "Signed in. You can close this window and return to the terminal.")
		}
		select {
		case result <- q:
		default:
		}
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	sum := sha256.Sum256([]byte(verifier))
	params := url.Values{"client_id": {clientID}, "response_type": {"code"}, "redirect_uri": {redirect},
		"scope": {Scope}, "resource": {Resource}, "state": {state}, "nonce": {nonce},
		"code_challenge": {b64url(sum[:])}, "code_challenge_method": {"S256"}, "ext_agent_host_id": {hostID}}
	if reauth {
		if e := jx.Str(existing, "email"); e != "" {
			params.Set("login_hint", e)
		}
	} else {
		params.Set("agent_name_hint", AgentName) // first registration only
	}
	u := Base() + "/api/accounts/authorize?" + params.Encode()
	opt.Notify("Continue with ChatGPT in your browser. If it does not open, visit:\n" + u)
	if opt.OpenBrowser != nil {
		opt.OpenBrowser(u)
	} else {
		OpenURL(u)
	}
	var q url.Values
	select {
	case q = <-result:
	case <-time.After(opt.Timeout):
		return nil, false, authErr("timed out waiting for the browser sign-in")
	}
	if e := q.Get("error"); e != "" {
		return nil, false, authErr("ChatGPT sign-in was not completed (%s)", e)
	}
	issued := q.Get("client_id")
	if reauth {
		if issued != "" && issued != clientID {
			return nil, false, authErr("the callback returned a different client ID than this registration; not saved")
		}
		issued = clientID
	} else if issued == "" || issued == DynamicClientID {
		return nil, false, authErr("registration incomplete: the callback did not contain an issued client ID")
	}
	token, err := PostForm(Base()+"/api/accounts/oauth/token", map[string]string{
		"grant_type": "authorization_code", "client_id": issued, "code": q.Get("code"),
		"code_verifier": verifier, "redirect_uri": redirect, "resource": Resource}, 60*time.Second)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) {
			code := ErrorCode(he.Body)
			if code == "" {
				code = "no error code"
			}
			return nil, false, authErr("code exchange failed (HTTP %d, %s); run `freeflight login` again", he.Status, code)
		}
		return nil, false, authErr("code exchange failed (%v)", err)
	}
	if jx.Str(token, "id_token") == "" {
		return nil, false, authErr("token response did not contain an ID token")
	}
	claims, err := CheckIDToken(jx.Str(token, "id_token"), issued, nonce)
	if err != nil {
		return nil, false, err
	}
	sub := jx.Str(claims, "sub")
	if reauth && jx.Str(existing, "subject") != "" && sub != jx.Str(existing, "subject") {
		return nil, false, authErr("signed in as a different account; use `freeflight login --new-account` to add it")
	}
	data := store.Load()
	accounts := jx.Map(data, "accounts")
	acct, _ := accounts[sub].(map[string]any)
	if acct == nil {
		acct = map[string]any{}
	}
	first := jx.Str(acct, "client_id") == ""
	acct["subject"] = sub
	acct["email"] = claims["email"]
	acct["issuer"] = claims["iss"]
	acct["client_id"] = issued
	acct["ext_agent_host_id"] = hostID
	if err := applyTokenResponse(acct, token); err != nil {
		return nil, false, err
	}
	accounts[sub] = acct
	data["active"] = sub
	if err := store.Save(data); err != nil {
		return nil, false, err
	}
	return acct, first, nil
}

// Logout revokes the refresh token, then clears the tokens. Keeps the issued client ID and the host ID. Returns
// whether revocation was confirmed.
func Logout(store *Store) bool {
	data := store.Load()
	acct := active(data)
	if acct == nil || jx.Str(acct, "refresh_token") == "" {
		return true
	}
	revoked := false
	for attempt := 0; attempt < 3; attempt++ {
		conf, err := GetJSON(Base()+"/.well-known/openid-configuration", "", 60*time.Second)
		if err == nil {
			endpoint := jx.Str(conf.(map[string]any), "revocation_endpoint")
			_, err = PostForm(endpoint, map[string]string{"token": jx.Str(acct, "refresh_token"),
				"token_type_hint": "refresh_token", "client_id": jx.Str(acct, "client_id")}, 60*time.Second)
			if err == nil {
				revoked = true
				break
			}
		}
		var he *HTTPError
		if errors.As(err, &he) && he.Status < 500 {
			break
		}
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	clearTokens(acct)
	_ = store.Save(data)
	return revoked
}

// NewUUID is a random version-4 UUID in canonical form.
func NewUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// HexID is 32 random hex digits (a uuid4().hex).
func HexID() string { return strings.ReplaceAll(NewUUID(), "-", "") }

// CanonicalUUID turns a 32-hex-digit ID into the dashed form; anything else comes back as it is.
func CanonicalUUID(id string) string {
	if len(id) == 32 && !strings.Contains(id, "-") {
		return id[0:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
	}
	return id
}

// APIKey is the key named envName: from the environment, else the one saved under that name with `freeflight login
// <provider>`.
func APIKey(envName string) string {
	if envName == "" {
		return ""
	}
	if v := os.Getenv(envName); v != "" {
		return v
	}
	return NewStore().APIKeys()[envName]
}
