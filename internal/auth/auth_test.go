package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ttyserve/internal/config"
)

func testAuth(t *testing.T, mode config.PersistenceMode, users bool) *Authenticator {
	t.Helper()
	cfg := config.Default()
	cfg.SessionPersistence = true
	cfg.PersistenceMode = mode
	if users {
		cfg.Users = []config.User{{Name: "alice", Password: "apass"}, {Name: "bob", Password: "bpass"}}
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func req(user, pass string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	if user != "" {
		r.SetBasicAuth(user, pass)
	}
	return r
}

// Configured users must gate access in short_term mode — the DEFAULT
// persistence mode. Previously they were ignored entirely there, so a config
// that looked authenticated served terminals to anyone, and any share link
// became a bearer token to a live shell.
func TestShortTermHonorsConfiguredUsers(t *testing.T) {
	a := testAuth(t, config.PersistShortTerm, true)

	if _, err := a.Authenticate(req("", "")); err != ErrUnauthorized {
		t.Errorf("no credentials must be rejected, got %v", err)
	}
	if _, err := a.Authenticate(req("alice", "wrong")); err != ErrUnauthorized {
		t.Errorf("wrong password must be rejected, got %v", err)
	}
	if _, err := a.Authenticate(req("nobody", "apass")); err != ErrUnauthorized {
		t.Errorf("unknown user must be rejected, got %v", err)
	}
	id, err := a.Authenticate(req("alice", "apass"))
	if err != nil {
		t.Fatalf("valid credentials rejected: %v", err)
	}
	if id.Key == "" || len(id.SetCookies) == 0 {
		t.Fatal("expected a cookie identity for an authenticated short_term request")
	}
}

// Without users configured, short_term stays open (unchanged behaviour): the
// gate only exists when the operator asked for it.
func TestShortTermWithoutUsersStaysOpen(t *testing.T) {
	a := testAuth(t, config.PersistShortTerm, false)
	id, err := a.Authenticate(req("", ""))
	if err != nil {
		t.Fatalf("short_term without users must not require auth: %v", err)
	}
	if !strings.HasPrefix(id.Key, "cookie:") {
		t.Fatalf("expected a cookie identity, got %q", id.Key)
	}
	if strings.Contains(id.Key, "|user:") {
		t.Fatal("identity must not be user-bound when no users are configured")
	}
}

// A browser cookie outlives basic-auth credentials by weeks, so the identity
// must bind BOTH: otherwise a second user logging in on the same browser
// inherits the first user's sessions.
func TestShortTermIdentityIsPerUserNotPerBrowser(t *testing.T) {
	a := testAuth(t, config.PersistShortTerm, true)

	first, err := a.Authenticate(req("alice", "apass"))
	if err != nil {
		t.Fatal(err)
	}
	// Replay alice's cookie, but authenticated as bob (same browser).
	r := req("bob", "bpass")
	r.AddCookie(&http.Cookie{Name: a.cfg.CookieName, Value: first.SetCookies[0].Value})
	second, err := a.Authenticate(r)
	if err != nil {
		t.Fatal(err)
	}
	if second.Key == first.Key {
		t.Fatal("SECURITY: a different user on the same browser cookie got the same identity")
	}

	// Same user + same cookie must be stable, or tabs would be lost on reload.
	r2 := req("alice", "apass")
	r2.AddCookie(&http.Cookie{Name: a.cfg.CookieName, Value: first.SetCookies[0].Value})
	again, err := a.Authenticate(r2)
	if err != nil {
		t.Fatal(err)
	}
	if again.Key != first.Key {
		t.Fatalf("same user+cookie must be a stable identity: %q vs %q", again.Key, first.Key)
	}
}

// proxy_header mode: users are an additional door. The header stays
// authoritative for identity, but a configured user list must not be ignored.
func TestProxyHeaderHonorsConfiguredUsers(t *testing.T) {
	a := testAuth(t, config.PersistProxyHeader, true)

	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-User", "alice")
	if _, err := a.Authenticate(r); err != ErrUnauthorized {
		t.Errorf("proxy_header with users must require basic auth, got %v", err)
	}

	r2 := httptest.NewRequest("GET", "/", nil)
	r2.Header.Set("X-Forwarded-User", "alice")
	r2.SetBasicAuth("alice", "apass")
	id, err := a.Authenticate(r2)
	if err != nil {
		t.Fatalf("valid credentials rejected: %v", err)
	}
	if id.Key != "header:alice" {
		t.Fatalf("header must remain authoritative for identity, got %q", id.Key)
	}

	// Still fails closed when the proxy forgot the header.
	r3 := httptest.NewRequest("GET", "/", nil)
	r3.SetBasicAuth("alice", "apass")
	if _, err := a.Authenticate(r3); err != ErrNoIdentityHeader {
		t.Errorf("missing identity header must fail closed, got %v", err)
	}
}

// user mode is unchanged: credentials ARE the identity.
func TestUserModeUnchanged(t *testing.T) {
	a := testAuth(t, config.PersistByUser, true)
	if _, err := a.Authenticate(req("", "")); err != ErrUnauthorized {
		t.Errorf("user mode must require credentials, got %v", err)
	}
	id, err := a.Authenticate(req("bob", "bpass"))
	if err != nil {
		t.Fatal(err)
	}
	if id.Key != "user:bob" {
		t.Fatalf("expected user:bob, got %q", id.Key)
	}
}

func embedAuth(t *testing.T, on bool) *Authenticator {
	t.Helper()
	cfg := config.Default()
	cfg.SessionPersistence = true
	cfg.PersistenceMode = config.PersistShortTerm
	cfg.AllowCrossSiteEmbed = on
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// load builds a page-load request carrying the given Fetch Metadata.
func load(dest, site string) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	if dest != "" {
		r.Header.Set("Sec-Fetch-Dest", dest)
		r.Header.Set("Sec-Fetch-Site", site)
	}
	return r
}

func names(cs []*http.Cookie) string {
	var n []string
	for _, c := range cs {
		n = append(n, c.Name)
	}
	return strings.Join(n, ",")
}

// Which cookie a new visitor gets, by context. Only cross-site frames (and the
// ambiguous self-navigating frame) get the embed cookie; everything else keeps
// today's ordinary cookie, and with the option off nothing changes at all.
func TestEmbedCookieChoice(t *testing.T) {
	on, off := embedAuth(t, true), embedAuth(t, false)
	cases := []struct {
		name       string
		a          *Authenticator
		dest, site string
		want       string
	}{
		{"direct visit", on, "document", "none", "ttyserve_session"},
		{"no Fetch Metadata (old browser)", on, "", "", "ttyserve_session"},
		{"same-site frame (a *.bose.dev parent)", on, "iframe", "same-site", "ttyserve_session"},
		{"cross-site frame", on, "iframe", "cross-site", "ttyserve_session_embed"},
		{"frame navigating itself: browser picks", on, "iframe", "same-origin", "ttyserve_session,ttyserve_session_embed"},
		{"cross-site frame, option OFF", off, "iframe", "cross-site", "ttyserve_session"},
	}
	for _, c := range cases {
		id, err := c.a.Authenticate(load(c.dest, c.site))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := names(id.SetCookies); got != c.want {
			t.Errorf("%s: issued %q, want %q", c.name, got, c.want)
		}
	}
}

// The embed cookie must carry exactly what browsers need to accept it inside a
// cross-site frame; the ordinary cookie must stay exactly as it was.
func TestEmbedCookieAttributes(t *testing.T) {
	a := embedAuth(t, true)
	id, _ := a.Authenticate(load("iframe", "cross-site"))
	e := id.SetCookies[0]
	if e.SameSite != http.SameSiteNoneMode || !e.Secure || !e.Partitioned || !e.HttpOnly || e.Path != "" {
		t.Fatalf("embed cookie attributes wrong: %+v", e)
	}
	// Serialized, as the browser will see it.
	line := e.String()
	for _, want := range []string{"SameSite=None", "Secure", "Partitioned", "HttpOnly"} {
		if !strings.Contains(line, want) {
			t.Errorf("Set-Cookie %q lacks %s", line, want)
		}
	}

	id, _ = a.Authenticate(load("document", "none"))
	o := id.SetCookies[0]
	if o.SameSite != http.SameSiteLaxMode || o.Partitioned || o.Secure != a.cfg.CookieSecure {
		t.Fatalf("ordinary cookie must be unchanged: %+v", o)
	}
}

// An embed cookie is honoured on later requests (fetches and the websocket
// carry no frame signal), refreshed as an embed cookie — and ignored entirely
// once the option is switched off.
func TestEmbedCookieIsReadBack(t *testing.T) {
	a := embedAuth(t, true)
	first, _ := a.Authenticate(load("iframe", "cross-site"))
	c := first.SetCookies[0]

	r := httptest.NewRequest("GET", "/sessions", nil) // a fetch from inside the frame
	r.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	again, _ := a.Authenticate(r)
	if again.Key != first.Key {
		t.Fatal("the embed cookie must keep the same identity across requests")
	}
	if got := again.SetCookies[0]; got.Name != "ttyserve_session_embed" || !got.Partitioned {
		t.Fatalf("refresh must keep the embed cookie's attributes: %+v", got)
	}

	b := embedAuth(t, false)
	b.secret = a.secret // same signing key, so only the option differs
	off, _ := b.Authenticate(r)
	if off.Key == first.Key {
		t.Fatal("with the option off, the embed cookie must not be honoured")
	}
}

// After a restart the per-process secret is new, so the frame's embed cookie no
// longer verifies and a fetch/websocket (no frame signal) must mint a new
// identity. It must come back as an embed cookie: an ordinary Lax cookie is
// dropped inside a cross-site frame, giving every request a fresh identity and
// the client an endless reconnect loop.
func TestStaleEmbedCookieReissuedAsEmbed(t *testing.T) {
	old := embedAuth(t, true)
	first, _ := old.Authenticate(load("iframe", "cross-site"))
	stale := first.SetCookies[0]

	restarted := embedAuth(t, true) // fresh random secret
	for _, path := range []string{"/sessions", "/ws"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Sec-Fetch-Dest", "empty")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.AddCookie(&http.Cookie{Name: stale.Name, Value: stale.Value})
		id, err := restarted.Authenticate(r)
		if err != nil {
			t.Fatal(err)
		}
		if id.Key == first.Key {
			t.Fatal("a cookie signed by another process must not be honoured")
		}
		if got := names(id.SetCookies); got != "ttyserve_session_embed" || !id.SetCookies[0].Partitioned {
			t.Errorf("%s: re-minted %q, want the embed cookie", path, got)
		}
	}

	// Stale cookies of both kinds (a frame that once got both): both re-minted.
	r := httptest.NewRequest("GET", "/sessions", nil)
	r.AddCookie(&http.Cookie{Name: "ttyserve_session", Value: stale.Value})
	r.AddCookie(&http.Cookie{Name: stale.Name, Value: stale.Value})
	id, _ := restarted.Authenticate(r)
	if got := names(id.SetCookies); got != "ttyserve_session,ttyserve_session_embed" {
		t.Errorf("both stale: re-minted %q", got)
	}

	// A stale ORDINARY cookie alone (direct visit) stays ordinary.
	r = httptest.NewRequest("GET", "/sessions", nil)
	r.AddCookie(&http.Cookie{Name: "ttyserve_session", Value: stale.Value})
	id, _ = restarted.Authenticate(r)
	if got := names(id.SetCookies); got != "ttyserve_session" {
		t.Errorf("stale ordinary: re-minted %q", got)
	}
}

// The guest cookie (public share links) gets the same treatment, and signing in
// clears both variants — the partitioned one with the attribute that targets
// its jar.
func TestGuestEmbedCookie(t *testing.T) {
	a := embedAuth(t, true)
	tok, cs := a.NewGuestToken(load("iframe", "cross-site"))
	if names(cs) != "ttyserve_session_guest_embed" || !cs[0].Partitioned {
		t.Fatalf("guest in a cross-site frame got %q", names(cs))
	}
	r := httptest.NewRequest("GET", "/sessions", nil)
	r.AddCookie(&http.Cookie{Name: cs[0].Name, Value: cs[0].Value})
	if got, ok := a.GuestToken(r); !ok || got != tok {
		t.Fatal("embed guest cookie must be read back")
	}
	clear := a.ClearGuestCookies()
	if names(clear) != "ttyserve_session_guest,ttyserve_session_guest_embed" || !clear[1].Partitioned || clear[1].MaxAge >= 0 {
		t.Fatalf("sign-in must clear both guest cookies: %+v", clear)
	}
	if n := names(embedAuth(t, false).ClearGuestCookies()); n != "ttyserve_session_guest" {
		t.Fatalf("with the option off only the ordinary guest cookie is touched, got %q", n)
	}
}
