package server

// General server behaviour: query-responder election, serving under a
// base-dir, and response headers. (Sharing has its own test files.)

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"ttyserve/internal/auth"
	"ttyserve/internal/config"
	"ttyserve/internal/session"
)

// readRole waits for this connection's role frame and reports whether it is the
// designated query responder.
func readRole(t *testing.T, c *websocket.Conn) bool {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = c.SetReadDeadline(deadline)
		_, data, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("read role: %v", err)
		}
		if len(data) >= 2 && data[0] == srvRole {
			return data[1] == '1'
		}
	}
	t.Fatal("no role frame received")
	return false
}

// Exactly one attached viewer may answer terminal capability queries. If they
// all answer, the program consumes one reply and every surplus reply lands at
// the shell prompt as phantom input — text nobody typed, plus a bell. This is
// the regression guard for that bug.
func TestExactlyOneQueryResponderPerSession(t *testing.T) {
	ts, _ := newTestServer(t)
	sid := aliceSession(t, ts)

	a := dialWS(t, ts, "alice", sid)
	if !readRole(t, a) {
		t.Fatal("the first viewer must be the responder")
	}
	b := dialWS(t, ts, "alice", sid) // same user, second browser
	if readRole(t, b) {
		t.Fatal("SECURITY/CORRECTNESS: a second viewer must NOT also answer queries")
	}
	c := dialWS(t, ts, "alice", sid) // and a third
	if readRole(t, c) {
		t.Fatal("a third viewer must not answer queries either")
	}
}

// If the responder leaves, a survivor must be promoted — otherwise nobody
// answers and programs that block waiting for a reply would hang.
func TestResponderPromotedWhenItLeaves(t *testing.T) {
	ts, _ := newTestServer(t)
	sid := aliceSession(t, ts)

	a := dialWS(t, ts, "alice", sid)
	if !readRole(t, a) {
		t.Fatal("first viewer should be the responder")
	}
	b := dialWS(t, ts, "alice", sid)
	if readRole(t, b) {
		t.Fatal("second viewer should start silent")
	}

	a.Close() // the responder goes away

	// b must be promoted: a second role frame arrives saying "you answer now".
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		_ = b.SetReadDeadline(deadline)
		_, data, err := b.ReadMessage()
		if err != nil {
			t.Fatalf("read after promotion: %v", err)
		}
		if len(data) >= 2 && data[0] == srvRole && data[1] == '1' {
			return // promoted
		}
	}
	t.Fatal("surviving viewer was never promoted — queries would go unanswered")
}

// A lone viewer must always be the responder, both on first connect and after
// reconnecting, or a single user's terminal would stop answering queries.
func TestSoloViewerIsAlwaysResponder(t *testing.T) {
	ts, _ := newTestServer(t)
	sid := aliceSession(t, ts)

	a := dialWS(t, ts, "alice", sid)
	if !readRole(t, a) {
		t.Fatal("a lone viewer must be the responder")
	}
	a.Close()
	time.Sleep(200 * time.Millisecond)

	b := dialWS(t, ts, "alice", sid)
	if !readRole(t, b) {
		t.Fatal("after the only viewer reconnects it must be the responder again")
	}
}

// --- base-dir ---

func baseDirServer(t *testing.T, base string) *httptest.Server {
	t.Helper()
	cfg := config.Default()
	cfg.Command = "/bin/bash"
	cfg.BaseDir = base
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	a, err := auth.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(cfg)
	srv, err := New(cfg, a, mgr)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); mgr.Shutdown() })
	return ts
}

func get(t *testing.T, url string) *http.Response {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestBaseDirRouting(t *testing.T) {
	ts := baseDirServer(t, "/apps/term/") // normalized to /apps/term

	cases := []struct {
		path string
		want int
	}{
		{"/apps/term/", http.StatusOK},
		{"/apps/term/static/app.js", http.StatusOK},
		{"/apps/term/healthz", http.StatusOK},
		{"/apps/term/sessions", http.StatusOK},
		{"/", http.StatusNotFound},              // the root no longer serves the app
		{"/static/app.js", http.StatusNotFound}, // nor its assets
		{"/apps/termx/", http.StatusNotFound},   // a prefix match must end at a segment
		{"/apps/", http.StatusNotFound},
		{"/apps/term/nope", http.StatusNotFound},
	}
	for _, c := range cases {
		resp := get(t, ts.URL+c.path)
		resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("GET %s = %d, want %d", c.path, resp.StatusCode, c.want)
		}
	}
}

// Visiting the base dir without its trailing slash redirects to it, keeping
// the query string (a share link like ?share=TOKEN must survive), and the
// Location is relative so a proxy prefix in front of base-dir also survives.
func TestBaseDirRedirectKeepsQuery(t *testing.T) {
	ts := baseDirServer(t, "/apps/term")
	resp := get(t, ts.URL+"/apps/term?share=abc&x=1")
	resp.Body.Close()
	if resp.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("status %d, want 301", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "term/?share=abc&x=1" {
		t.Fatalf("Location = %q, want relative %q", loc, "term/?share=abc&x=1")
	}
	// ...which a browser resolves to the app root.
	u, _ := resp.Request.URL.Parse(resp.Header.Get("Location"))
	if u.Path != "/apps/term/" {
		t.Fatalf("resolves to %q", u.Path)
	}
}

// The page and its websocket work end to end under the prefix, and the
// session cookie is scoped to the base dir (not "/", where other apps live).
func TestBaseDirEndToEnd(t *testing.T) {
	ts := baseDirServer(t, "ttyserve")
	resp := get(t, ts.URL+"/ttyserve/")
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `src="static/app.js`) {
		t.Fatal("index should reference its assets relatively")
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		cookie = c
	}
	if cookie == nil {
		t.Fatal("no session cookie set")
	}
	if cookie.Path != "" && cookie.Path != "/ttyserve" && cookie.Path != "/ttyserve/" {
		t.Fatalf("cookie path %q leaks outside the base dir", cookie.Path)
	}

	u := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ttyserve/ws"
	h := http.Header{}
	h.Set("Cookie", cookie.Name+"="+cookie.Value)
	c, r, err := websocket.DefaultDialer.Dial(u, h)
	if err != nil {
		code := 0
		if r != nil {
			code = r.StatusCode
		}
		t.Fatalf("websocket under base dir: %v (%d)", err, code)
	}
	defer c.Close()
	out := collect(c)
	_ = c.WriteMessage(websocket.BinaryMessage, append([]byte{msgInput}, []byte("echo BASE_OK\n")...))
	if !out.waitFor("BASE_OK", 3e9) {
		t.Fatalf("terminal under base dir did not respond: %q", out.text())
	}
}

// --- response headers ---

// Referrer-Policy must be set on every response. A share link carries its token
// in the URL, so without this a click on a link in terminal output would hand
// the token to a third-party site in the Referer header.
func TestReferrerPolicyHeader(t *testing.T) {
	ts := publicServer(t, config.PublicShareAll)
	for _, path := range []string{"/", "/healthz", "/static/app.js", "/sessions"} {
		req, _ := http.NewRequest("GET", ts.URL+path, nil)
		req.SetBasicAuth("alice", "apass")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got := resp.Header.Get("Referrer-Policy")
		resp.Body.Close()
		if got != "no-referrer" {
			t.Errorf("%s: Referrer-Policy = %q, want no-referrer", path, got)
		}
	}
}

// --- cross-site write protection ---

func originServer(t *testing.T, allow ...string) *httptest.Server {
	t.Helper()
	cfg := config.Default()
	cfg.Command = "/bin/bash"
	cfg.AllowOrigins = allow
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	a, err := auth.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(cfg)
	srv, err := New(cfg, a, mgr)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() { ts.Close(); mgr.Shutdown() })
	return ts
}

func send(t *testing.T, ts *httptest.Server, method, path, origin string) int {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(`{}`))
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// Writes from another site are refused (CSRF); the app's own writes, writes
// from listed origins, and non-browser clients (no Origin) pass; reads are
// never affected.
func TestCrossOriginWritesRefused(t *testing.T) {
	ts := originServer(t)
	self := ts.URL // same host as the server, as the app's own pages are
	for _, c := range []struct {
		method, path, origin string
		want                 int
	}{
		{"POST", "/sessions", "https://evil.example", http.StatusForbidden},
		{"POST", "/sessions", "null", http.StatusForbidden}, // sandboxed frame / opaque origin
		{"PUT", "/sessions/order", "https://evil.example", http.StatusForbidden},
		{"DELETE", "/sessions/x", "https://evil.example", http.StatusForbidden},
		{"PATCH", "/sessions/x", "https://evil.example", http.StatusForbidden},
		{"POST", "/sessions", self, http.StatusCreated},             // the app itself
		{"POST", "/sessions", "", http.StatusCreated},               // curl, scripts
		{"GET", "/sessions", "https://evil.example", http.StatusOK}, // reads untouched
	} {
		if got := send(t, ts, c.method, c.path, c.origin); got != c.want {
			t.Errorf("%s %s Origin=%q -> %d, want %d", c.method, c.path, c.origin, got, c.want)
		}
	}

	// An origin listed in allow-origins is let through, same as the websocket.
	listed := originServer(t, "https://parent.example")
	if got := send(t, listed, "POST", "/sessions", "https://parent.example"); got != http.StatusCreated {
		t.Errorf("listed origin refused: %d", got)
	}
}
