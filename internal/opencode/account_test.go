package opencode

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/jx"
)

// console fakes OpenCode Console and OpenCode Go on one address, as they share an origin.
type console struct {
	srv       *httptest.Server
	mu        sync.Mutex
	polls     int
	refreshes int
	revoked   bool
	seen      []http.Header
}

func newConsole(t *testing.T) *console {
	t.Helper()
	t.Setenv("FREEFLIGHT_HOME", t.TempDir())
	t.Setenv(KeyEnv, "")
	c := &console{}
	c.srv = httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.srv.Close)
	t.Setenv("FREEFLIGHT_OPENCODE_CONSOLE", c.srv.URL+"/console")
	t.Setenv("FREEFLIGHT_OPENCODE_BASE", c.srv.URL+"/inference/go")
	old := pollUnit
	pollUnit = time.Millisecond
	t.Cleanup(func() { pollUnit = old })
	return c
}

func (c *console) serve(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = append(c.seen, r.Header.Clone())
	body := map[string]any{}
	_ = json.NewDecoder(r.Body).Decode(&body)
	send := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch r.URL.Path {
	case "/console/auth/device/code":
		if body["client_id"] != clientID {
			send(400, map[string]any{"error": "invalid_client"})
			return
		}
		send(200, map[string]any{"device_code": "dev-1", "user_code": "ABCD-EFGH", "expires_in": 600, "interval": 1,
			"verification_uri_complete": "/console/device?code=ABCD-EFGH"})
	case "/console/auth/device/token":
		switch body["grant_type"] {
		case "urn:ietf:params:oauth:grant-type:device_code":
			c.polls++
			switch c.polls {
			case 1:
				send(400, map[string]any{"error": "authorization_pending"})
			case 2:
				send(400, map[string]any{"error": "slow_down"})
			default:
				send(200, map[string]any{"access_token": "acc-1", "refresh_token": "ref-1", "expires_in": 3600,
					"org_id": "org-b"})
			}
		case "refresh_token":
			if c.revoked || body["refresh_token"] == "" {
				send(400, map[string]any{"error": "invalid_grant"})
				return
			}
			c.refreshes++
			send(200, map[string]any{"access_token": "acc-new", "refresh_token": "ref-new", "expires_in": 3600})
		}
	case "/console/api/user":
		send(200, map[string]any{"id": "u1", "email": "me@example.com"})
	case "/console/api/orgs":
		send(200, []any{map[string]any{"id": "org-a", "name": "Alpha"}, map[string]any{"id": "org-b", "name": "Beta"}})
	case "/inference/go/v1/usage":
		send(200, map[string]any{"usage": map[string]any{
			"rolling": map[string]any{"status": "ok", "percent": 42, "resetsAt": "2026-12-13T15:00:00Z"},
			"weekly":  map[string]any{"status": "rate-limited", "percent": 100, "resetsAt": "2026-12-15T00:00:00Z"},
			"monthly": map[string]any{"status": "ok", "percent": 7, "resetsAt": "2027-01-01T00:00:00Z"}}})
	case "/console/api/policies/current-budgets":
		send(200, []any{map[string]any{"ruleID": "r1", "limitDollars": 50, "spentDollars": 12.4, "scope": "each",
			"per": "set", "coverage": "all", "models": []any{}, "vendors": []any{}, "picked": false, "shared": false,
			"resetsAt": "2027-01-01T00:00:00Z"}})
	default:
		send(404, map[string]any{})
	}
}

func signIn(t *testing.T) map[string]any {
	t.Helper()
	var page, code string
	acct, err := SignIn(func(p, c string) { page, code = p, c }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if code != "ABCD-EFGH" || !strings.HasSuffix(page, "/console/device?code=ABCD-EFGH") {
		t.Fatalf("shown %q %q", page, code)
	}
	return acct
}

func TestSignInWaitsForTheConfirmationAndSavesTheWorkspace(t *testing.T) {
	c := newConsole(t)
	acct := signIn(t)
	if c.polls != 3 {
		t.Fatalf("polled %d times, want 3 (pending, slow_down, token)", c.polls)
	}
	if jx.Str(acct, "email") != "me@example.com" || jx.Str(acct, "org_id") != "org-b" ||
		jx.Str(acct, "org_name") != "Beta" {
		t.Fatalf("account %v", acct)
	}
	saved := Account()
	if jx.Str(saved, "access") != "acc-1" || jx.Str(saved, "refresh") != "ref-1" || !Connected() {
		t.Fatalf("saved %v", saved)
	}
	cred, err := Credential(false)
	if err != nil || cred != (Cred{Token: "acc-1", Org: "org-b", Kind: "signin"}) {
		t.Fatalf("credential %+v, %v", cred, err)
	}
}

func TestCredentialOrderAndRefresh(t *testing.T) {
	c := newConsole(t)
	if _, err := auth.NewStore().SetAPIKey(KeyEnv, "saved-key"); err != nil {
		t.Fatal(err)
	}
	if cred, _ := Credential(false); cred.Kind != "api_key" || cred.Token != "saved-key" {
		t.Fatalf("before sign-in: %+v", cred)
	}
	signIn(t)
	if cred, _ := Credential(false); cred.Kind != "signin" {
		t.Fatalf("the sign-in comes before a saved key: %+v", cred)
	}
	t.Setenv(KeyEnv, "env-key")
	if cred, _ := Credential(false); cred.Token != "env-key" {
		t.Fatalf("a key in the environment comes first: %+v", cred)
	}
	t.Setenv(KeyEnv, "")

	// a token near its end is refreshed before use, and the rotated refresh token is kept
	_ = auth.NewStore().Update(func(d map[string]any) error {
		d[storeKey].(map[string]any)["expires"] = float64(time.Now().Unix() + 10)
		return nil
	})
	cred, err := Credential(false)
	if err != nil || cred.Token != "acc-new" || c.refreshes != 1 || jx.Str(Account(), "refresh") != "ref-new" {
		t.Fatalf("refresh: %+v %v (refreshes %d)", cred, err, c.refreshes)
	}
	if _, err := Credential(true); err != nil || c.refreshes != 2 {
		t.Fatalf("forced refresh: %v (refreshes %d)", err, c.refreshes)
	}

	c.revoked = true
	_, err = Credential(true)
	if !auth.IsNeedLogin(err) || !strings.Contains(err.Error(), "login opencode") {
		t.Fatalf("revoked: %v", err)
	}
	if Account() != nil {
		t.Fatal("a revoked sign-in stays saved")
	}
	if cred, _ := Credential(false); cred.Token != "saved-key" {
		t.Fatalf("after sign-out the saved key is used again: %+v", cred)
	}
}

func TestUsageReadsAllowanceAndBudgets(t *testing.T) {
	c := newConsole(t)
	signIn(t)
	c.seen = nil
	u, err := FetchUsage()
	if err != nil {
		t.Fatal(err)
	}
	if len(u.Meters) != 3 || u.Meters[0].Percent != 42 || !u.Meters[1].Limited || len(u.Budgets) != 1 ||
		u.Budgets[0].Spent != 12.4 || u.Problem != "" {
		t.Fatalf("usage %+v", u)
	}
	if c.seen[0].Get("Authorization") != "Bearer acc-1" || c.seen[0].Get(OrgHeader) != "org-b" ||
		c.seen[1].Get("x-org-id") != "org-b" {
		t.Fatalf("headers %v", c.seen)
	}
	now := time.Date(2026, 12, 13, 12, 30, 0, 0, time.UTC)
	text := ""
	for _, r := range u.Rows(now) {
		text += r[0] + ": " + r[1] + "\n"
	}
	for _, want := range []string{"5-hour: 42% used · resets in 2h 30m", "Weekly: limit reached",
		"Budget: $12.40 of $50.00 (your spend this month)", "/console/org-b/activity/overview"} {
		if !strings.Contains(text, want) {
			t.Fatalf("rows lack %q:\n%s", want, text)
		}
	}
}

func TestUsageWithAKeySkipsBudgets(t *testing.T) {
	c := newConsole(t)
	t.Setenv(KeyEnv, "env-key")
	u, err := FetchUsage()
	if err != nil || len(u.Meters) != 3 || len(u.Budgets) != 0 || u.Page != "" {
		t.Fatalf("%+v %v", u, err)
	}
	if len(c.seen) != 1 || c.seen[0].Get(OrgHeader) != "" {
		t.Fatalf("requests %v", c.seen)
	}
}

func TestSignOutForgetsTheSignIn(t *testing.T) {
	newConsole(t)
	signIn(t)
	if !SignOut() || Account() != nil || Connected() || SignOut() {
		t.Fatal("sign-out")
	}
}
