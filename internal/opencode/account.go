package opencode

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/n1s01/freeflight/internal/auth"
	"github.com/n1s01/freeflight/internal/jx"
)

// The OpenCode account sign-in is the device flow OpenCode's own client uses against OpenCode Console: the service
// shows a code, the person confirms it in a browser, and the access token then stands in for the key everywhere,
// with the workspace named in a header.
const (
	DefaultConsole = "https://opencode.ai/console"
	clientID       = "opencode-cli"
	storeKey       = "opencode"
	// OrgHeader names the workspace of a sign-in on requests to OpenCode Go
	OrgHeader = "x-opencode-org-id"
	// a token this close to its end is refreshed first, so it does not run out in the middle of a request
	refreshMargin = time.Minute
)

// pollUnit is one second of the service's poll interval; tests shorten it.
var pollUnit = time.Second

// ErrSignedOut: the service no longer honours the sign-in; only a new one recovers.
var ErrSignedOut = errors.New("the OpenCode sign-in has expired or was revoked; run `freeflight login opencode`")

// Console is OpenCode Console's address. The variable exists for tests.
func Console() string {
	if b := os.Getenv("FREEFLIGHT_OPENCODE_CONSOLE"); b != "" {
		return strings.TrimRight(b, "/")
	}
	return DefaultConsole
}

// Cred is what signs one request to OpenCode Go.
type Cred struct {
	Token string
	Org   string // the workspace of a sign-in; "" with a key
	Kind  string // "api_key", "signin" or "" when there is nothing
}

// Account is the saved sign-in, or nil.
func Account() map[string]any {
	acct, _ := auth.NewStore().Load()[storeKey].(map[string]any)
	if jx.Str(acct, "refresh") == "" {
		return nil
	}
	return acct
}

// Connected reports a key or a sign-in.
func Connected() bool { return auth.APIKey(KeyEnv) != "" || Account() != nil }

// Credential picks what signs the next request: a key in the environment is the most deliberate choice, then the
// sign-in, then a saved key. force refreshes the sign-in's token even when it looks valid (after a 401).
func Credential(force bool) (Cred, error) {
	if k := os.Getenv(KeyEnv); k != "" {
		return Cred{Token: k, Kind: "api_key"}, nil
	}
	if acct := Account(); acct != nil {
		tok, err := accessToken(force)
		if err != nil {
			return Cred{}, err
		}
		return Cred{Token: tok, Org: jx.Str(acct, "org_id"), Kind: "signin"}, nil
	}
	if k := auth.APIKey(KeyEnv); k != "" {
		return Cred{Token: k, Kind: "api_key"}, nil
	}
	return Cred{}, nil
}

func expiresAt(acct map[string]any) time.Time {
	f, _ := jx.Float(acct["expires"])
	return time.Unix(int64(f), 0)
}

func accessToken(force bool) (string, error) {
	acct := Account()
	if acct == nil {
		return "", &auth.Error{Msg: ErrSignedOut.Error(), NeedLogin: true}
	}
	if !force && time.Until(expiresAt(acct)) > refreshMargin {
		return jx.Str(acct, "access"), nil
	}
	used := jx.Str(acct, "access")
	var out string
	err := auth.NewStore().Update(func(data map[string]any) error {
		cur, _ := data[storeKey].(map[string]any)
		if jx.Str(cur, "refresh") == "" {
			return ErrSignedOut
		}
		// another process may have refreshed while this one waited for the lock
		if jx.Str(cur, "access") != used && time.Until(expiresAt(cur)) > refreshMargin {
			out = jx.Str(cur, "access")
			return nil
		}
		tok, err := auth.PostJSON(serverOf(cur)+"/auth/device/token", map[string]any{
			"grant_type": "refresh_token", "refresh_token": jx.Str(cur, "refresh"), "client_id": clientID,
		}, 30*time.Second)
		if err != nil {
			var he *auth.HTTPError
			if errors.As(err, &he) && (he.Status == 400 || he.Status == 401) &&
				strings.Contains(he.Body, "invalid_grant") {
				delete(data, storeKey)
				_ = auth.NewStore().Save(data)
				return ErrSignedOut
			}
			return err
		}
		if err := applyToken(cur, tok); err != nil {
			return err
		}
		out = jx.Str(cur, "access")
		return nil
	})
	if errors.Is(err, ErrSignedOut) {
		return "", &auth.Error{Msg: ErrSignedOut.Error(), NeedLogin: true}
	}
	return out, err
}

func applyToken(acct, tok map[string]any) error {
	access, refresh := jx.Str(tok, "access_token"), jx.Str(tok, "refresh_token")
	if access == "" || refresh == "" {
		return &auth.Error{Msg: "OpenCode Console answered without a token."}
	}
	life, _ := jx.Float(tok["expires_in"])
	acct["access"], acct["refresh"] = access, refresh
	acct["expires"] = float64(time.Now().Unix()) + life
	if org := jx.Str(tok, "org_id"); org != "" && org != jx.Str(acct, "org_id") {
		acct["org_id"], acct["org_name"] = org, org
	}
	return nil
}

func serverOf(acct map[string]any) string {
	if s := jx.Str(acct, "server"); s != "" {
		return strings.TrimRight(s, "/")
	}
	return Console()
}

// SignIn runs the device flow: show tells the person the page and the code, open opens the page (nil: no
// browser). The account is saved and returned.
func SignIn(show func(page, code string), open func(string)) (map[string]any, error) {
	server := Console()
	dev, err := auth.PostJSON(server+"/auth/device/code",
		map[string]any{"client_id": clientID, "supports_org_scope": true}, 30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("could not start the sign-in: %w", err)
	}
	code, device := jx.Str(dev, "user_code"), jx.Str(dev, "device_code")
	page, err := verificationPage(server, jx.Str(dev, "verification_uri_complete"))
	if err != nil || device == "" {
		return nil, &auth.Error{Msg: "OpenCode Console sent an unusable sign-in request."}
	}
	show(page, code)
	if open != nil {
		open(page)
	}
	interval, _ := jx.Float(dev["interval"])
	if interval < 1 {
		interval = 5
	}
	life, _ := jx.Float(dev["expires_in"])
	if life <= 0 {
		life = 600
	}
	deadline := time.Now().Add(time.Duration(life) * pollUnit)
	wait := time.Duration(interval) * pollUnit
	for {
		time.Sleep(wait)
		if time.Now().After(deadline) {
			return nil, &auth.Error{Msg: "The sign-in code expired before it was confirmed."}
		}
		tok, err := auth.PostJSON(server+"/auth/device/token", map[string]any{
			"grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": device,
			"client_id": clientID,
		}, 30*time.Second)
		var he *auth.HTTPError
		if errors.As(err, &he) {
			tok = map[string]any{"error": auth.ErrorCode(he.Body)}
			if tok["error"] == "" {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		}
		switch jx.Str(tok, "error") {
		case "":
			return finish(server, tok)
		case "authorization_pending":
			continue
		case "slow_down":
			wait += 5 * pollUnit
			continue
		default:
			return nil, &auth.Error{Msg: "The sign-in was not completed: " + jx.Str(tok, "error") + "."}
		}
	}
}

// verificationPage keeps the page on http(s): it is opened in a browser, so another scheme would run something else.
func verificationPage(server, raw string) (string, error) {
	base, err := url.Parse(server + "/")
	if err != nil {
		return "", err
	}
	u, err := base.Parse(raw)
	if err != nil || raw == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("bad verification page")
	}
	return u.String(), nil
}

func finish(server string, tok map[string]any) (map[string]any, error) {
	acct := map[string]any{"server": server}
	if err := applyToken(acct, tok); err != nil {
		return nil, err
	}
	bearer := map[string]string{"Authorization": "Bearer " + jx.Str(acct, "access")}
	user, err := auth.GetJSONWith(server+"/api/user", bearer, 30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("signed in, but the account could not be read: %w", err)
	}
	acct["email"] = jx.Str(asMap(user), "email")
	orgsRaw, err := auth.GetJSONWith(server+"/api/orgs", bearer, 30*time.Second)
	if err != nil {
		return nil, fmt.Errorf("signed in, but the workspaces could not be read: %w", err)
	}
	orgs := jx.Maps(orgsRaw)
	want := jx.Str(tok, "org_id")
	var org map[string]any
	if want == "" {
		// the same choice OpenCode makes when the sign-in names no workspace: the first by name
		sort.SliceStable(orgs, func(i, j int) bool { return jx.Str(orgs[i], "name") < jx.Str(orgs[j], "name") })
		if len(orgs) > 0 {
			org = orgs[0]
		}
	} else {
		for _, o := range orgs {
			if jx.Str(o, "id") == want {
				org = o
			}
		}
		if org == nil {
			return nil, &auth.Error{Msg: "OpenCode Console named a workspace it does not list: " + want}
		}
	}
	if org != nil {
		acct["org_id"], acct["org_name"] = jx.Str(org, "id"), jx.Str(org, "name")
	}
	err = auth.NewStore().Update(func(data map[string]any) error { data[storeKey] = acct; return nil })
	return acct, err
}

// SignOut forgets the sign-in here. Returns whether there was one.
func SignOut() bool {
	had := false
	_ = auth.NewStore().Update(func(data map[string]any) error {
		_, had = data[storeKey]
		delete(data, storeKey)
		return nil
	})
	return had
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }

// ---- usage ------------------------------------------------------------------------------------------------------ //

// Meter is one window of the Go allowance.
type Meter struct {
	Name     string
	Percent  float64
	Limited  bool
	ResetsAt time.Time
}

// Budget is a monthly spend limit the workspace sets.
type Budget struct {
	Limit, Spent float64
	Scope        string // "each" or "combined"
	ResetsAt     time.Time
}

// Usage is what the service reports about the allowance and spend.
type Usage struct {
	Meters  []Meter // empty: no Go subscription in this workspace
	Budgets []Budget
	Page    string // the usage page in Console, for a sign-in
	Problem string // a part that could not be read
}

var meterNames = [][2]string{{"rolling", "5-hour"}, {"weekly", "Weekly"}, {"monthly", "Monthly"}}

// FetchUsage asks the service for the allowance windows and, with a sign-in, the spend against budgets.
func FetchUsage() (*Usage, error) {
	c, err := Credential(false)
	if err != nil {
		return nil, err
	}
	if c.Kind == "" {
		return nil, &auth.Error{Msg: "OpenCode Go is not connected; run `freeflight login opencode`."}
	}
	u := &Usage{}
	h := map[string]string{"Authorization": "Bearer " + c.Token}
	if c.Org != "" {
		h[OrgHeader] = c.Org
	}
	raw, err := auth.GetJSONWith(Base()+"/v1/usage", h, 15*time.Second)
	var he *auth.HTTPError
	switch {
	case errors.As(err, &he) && he.Status == 403:
	case err != nil:
		u.Problem = "allowance: " + err.Error()
	default:
		windows := jx.Map(asMap(raw), "usage")
		for _, n := range meterNames {
			w := jx.Map(windows, n[0])
			if w == nil {
				continue
			}
			p, _ := jx.Float(w["percent"])
			at, _ := time.Parse(time.RFC3339, jx.Str(w, "resetsAt"))
			u.Meters = append(u.Meters, Meter{Name: n[1], Percent: p, Limited: jx.Str(w, "status") == "rate-limited",
				ResetsAt: at})
		}
	}
	if c.Kind != "signin" {
		return u, nil
	}
	acct := Account()
	server := serverOf(acct)
	u.Page = server + "/" + url.PathEscape(c.Org) + "/activity/overview"
	ch := map[string]string{"Authorization": "Bearer " + c.Token, "x-org-id": c.Org}
	raw, err = auth.GetJSONWith(server+"/api/policies/current-budgets", ch, 15*time.Second)
	switch {
	case errors.As(err, &he) && (he.Status == 403 || he.Status == 404):
	case err != nil:
		if u.Problem != "" {
			u.Problem += "; "
		}
		u.Problem += "budgets: " + err.Error()
	default:
		for _, b := range jx.Maps(raw) {
			limit, _ := jx.Float(b["limitDollars"])
			spent, _ := jx.Float(b["spentDollars"])
			at, _ := time.Parse(time.RFC3339, jx.Str(b, "resetsAt"))
			u.Budgets = append(u.Budgets, Budget{Limit: limit, Spent: spent, Scope: jx.Str(b, "scope"), ResetsAt: at})
		}
	}
	return u, nil
}

// Rows are the usage as label/value pairs for a table.
func (u *Usage) Rows(now time.Time) [][2]string {
	var rows [][2]string
	for _, m := range u.Meters {
		v := fmt.Sprintf("%.0f%% used", m.Percent)
		if m.Limited {
			v = "limit reached"
		}
		if !m.ResetsAt.IsZero() {
			v += " · resets in " + until(m.ResetsAt.Sub(now))
		}
		rows = append(rows, [2]string{m.Name, v})
	}
	for _, b := range u.Budgets {
		who := "your spend"
		if b.Scope == "combined" {
			who = "workspace spend"
		}
		rows = append(rows, [2]string{"Budget", fmt.Sprintf("$%.2f of $%.2f (%s this month)", b.Spent, b.Limit, who)})
	}
	if len(u.Meters) == 0 && u.Problem == "" {
		rows = append(rows, [2]string{"Go", "no OpenCode Go subscription in this workspace"})
	}
	if u.Page != "" {
		rows = append(rows, [2]string{"Details", u.Page})
	}
	if u.Problem != "" {
		rows = append(rows, [2]string{"Unavailable", u.Problem})
	}
	return rows
}

func until(d time.Duration) string {
	if d < time.Minute {
		return "under a minute"
	}
	d = d.Round(time.Minute)
	days, hours, mins := int(d.Hours())/24, int(d.Hours())%24, int(d.Minutes())%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	}
	return fmt.Sprintf("%dm", mins)
}
