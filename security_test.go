package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// Scoped API tokens
// ---------------------------------------------------------------------------

// A scoped token used to be refused only on an explicit deny-list
// (isAdminOnlyEndpoint), so every per-service route that list forgot was
// reachable with any service's token. DELETE /api/services/{other} was the
// expensive one: it wipes every row for a service it was never issued for.
func TestScopedTokenCannotReachAnotherService(t *testing.T) {
	db := newTestDB(t)
	const raw = "scoped-token-for-webapp"
	if _, err := db.Exec(`INSERT INTO api_tokens (token, service_name) VALUES (?, ?)`,
		hashSessionToken(raw), "webapp"); err != nil {
		t.Fatalf("seed api_tokens: %v", err)
	}
	cfg := &Config{AuthToken: "admin-token"}

	// Routes this token must not reach, each of which used to answer 200.
	denied := []struct{ method, path string }{
		{http.MethodDelete, "/api/services/database"},       // wipes another service
		{http.MethodPost, "/api/services/database/check"},   // probes another service
		{http.MethodGet, "/api/services/database/metadata"}, // another service's container internals
		{http.MethodGet, "/api/services/database/history"},  // another service's history
		{http.MethodPost, "/api/banner"},                    // speaks for the whole installation
		{http.MethodDelete, "/api/banner"},                  // ditto
		{http.MethodGet, "/api/diagnostics"},                // every service's diagnostic dumps
		{http.MethodGet, "/api/activity"},                   // every service's activity
		{http.MethodGet, "/api/webhooks/deliveries"},        // webhook delivery errors
		{http.MethodPut, "/api/notifications/schedule"},     // global quiet hours
	}
	for _, d := range denied {
		req := httptest.NewRequest(d.method, d.path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		authMiddleware(db, cfg, newLoginThrottle(), okHandler()).ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s = %d, want 403 for a token scoped to another service",
				d.method, d.path, rec.Code)
		}
	}
}

// The allow-list must not have closed the routes a scoped token exists for.
func TestScopedTokenStillReachesItsOwnService(t *testing.T) {
	db := newTestDB(t)
	const raw = "scoped-token-for-webapp"
	if _, err := db.Exec(`INSERT INTO api_tokens (token, service_name) VALUES (?, ?)`,
		hashSessionToken(raw), "webapp"); err != nil {
		t.Fatalf("seed api_tokens: %v", err)
	}
	cfg := &Config{AuthToken: "admin-token"}

	allowed := []struct{ method, path string }{
		{http.MethodPost, "/api/status"},      // body carries the service name
		{http.MethodPost, "/api/diagnostics"}, // ditto
		{http.MethodPut, "/api/services/webapp/maintenance"},
		{http.MethodPut, "/api/services/webapp/monitor"},
		{http.MethodPost, "/api/services/webapp/docker/restart"},
		{http.MethodGet, "/api/services/webapp/history"},
	}
	for _, a := range allowed {
		req := httptest.NewRequest(a.method, a.path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		authMiddleware(db, cfg, newLoginThrottle(), okHandler()).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s %s = %d, want 200 for the token's own service", a.method, a.path, rec.Code)
		}
	}
}

// ---------------------------------------------------------------------------
// Env credentials
// ---------------------------------------------------------------------------

// subtle.ConstantTimeCompare returns 1 for two empty slices, so a
// LANTERN_AUTH_USER with no LANTERN_AUTH_PASS accepted an empty password and
// handed back the owner role. loadConfig now refuses that combination
// outright; this pins the middleware half of the fix, which is what actually
// stops a Config built by hand (or by a test) from re-opening the hole.
func TestEmptyEnvPasswordNeverAuthenticates(t *testing.T) {
	db := newTestDB(t)
	cfg := &Config{AuthUser: "admin", AuthPass: "", AuthEnabled: true}

	req := httptest.NewRequest(http.MethodGet, "/api/services", nil)
	req.SetBasicAuth("admin", "")
	rec := httptest.NewRecorder()
	authMiddleware(db, cfg, newLoginThrottle(), okHandler()).ServeHTTP(rec, req)

	if rec.Code == http.StatusOK {
		t.Fatal("an empty env password authenticated; it must never grant a session")
	}
}

// ---------------------------------------------------------------------------
// Basic Auth throttling
// ---------------------------------------------------------------------------

// The login throttle only ever guarded POST /api/auth/login, so password
// guessing over Basic Auth against any other gated route was unlimited.
func TestBasicAuthIsThrottled(t *testing.T) {
	db := newTestDB(t)
	if err := writeCredentials(db, "owner", "correct-horse-battery"); err != nil {
		t.Fatalf("seed credentials: %v", err)
	}
	refreshCredentialState(db)
	t.Cleanup(func() { credentialsPresent.Store(false) })

	cfg := &Config{}
	throttle := newLoginThrottle()
	handler := authMiddleware(db, cfg, throttle, okHandler())

	var lastCode int
	for i := 0; i < maxLoginFailures+1; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/services", nil)
		req.RemoteAddr = "203.0.113.9:5555"
		req.SetBasicAuth("owner", "wrong-guess")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		lastCode = rec.Code
	}
	if lastCode != http.StatusTooManyRequests {
		t.Errorf("after %d bad Basic Auth attempts the response was %d, want 429",
			maxLoginFailures+1, lastCode)
	}

	// The lockout must be shared with the login route, not per-handler.
	if blocked, _ := throttle.blocked(&http.Request{RemoteAddr: "203.0.113.9:5555"}); !blocked {
		t.Error("throttle did not record the Basic Auth failures")
	}
}

// ---------------------------------------------------------------------------
// Secret redaction
// ---------------------------------------------------------------------------

// A webhook URL is the credential. net/url stamps it into *url.Error, which
// was stored verbatim in webhook_deliveries.error and served by
// GET /api/activity and GET /api/webhooks/deliveries.
func TestRedactURLErrorDropsTheURL(t *testing.T) {
	const secret = "https://discord.com/api/webhooks/123456789/xX-super-secret-token"
	err := &url.Error{
		Op:  "Post",
		URL: secret,
		Err: errors.New("dial tcp 1.2.3.4:443: connect: connection refused"),
	}

	got := redactURLError(err)
	if strings.Contains(got, secret) || strings.Contains(got, "xX-super-secret-token") {
		t.Fatalf("redactURLError leaked the URL: %q", got)
	}
	if !strings.Contains(got, "connection refused") {
		t.Errorf("redactURLError dropped the cause, leaving %q — the whole point is a usable message", got)
	}
}

// A non-URL error must survive unchanged: the redaction is targeted, not a
// blanket scrub that would make every other failure undiagnosable.
func TestRedactURLErrorPassesThroughOtherErrors(t *testing.T) {
	if got := redactURLError(errors.New("database is locked")); got != "database is locked" {
		t.Errorf("redactURLError(plain error) = %q, want it unchanged", got)
	}
}

// ---------------------------------------------------------------------------
// Endpoint gates
// ---------------------------------------------------------------------------

// Both webhook sub-routes and the activity feed carry delivery errors and
// probe messages. They were matched by exact path, so /api/webhooks/deliveries
// fell through every gate.
func TestWebhookAndActivityRoutesAreGated(t *testing.T) {
	for _, path := range []string{"/api/webhooks", "/api/webhooks/deliveries"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if !isAdminOnlyEndpoint(req) {
			t.Errorf("isAdminOnlyEndpoint(GET %s) = false, want true", path)
		}
		if !isProtectedEndpoint(req) {
			t.Errorf("isProtectedEndpoint(GET %s) = false, want true", path)
		}
	}

	// The activity feed stays readable by a viewer — it is the dashboard's own
	// feed — but must not be anonymous on a token-mode install.
	act := httptest.NewRequest(http.MethodGet, "/api/activity", nil)
	if !isProtectedEndpoint(act) {
		t.Error("isProtectedEndpoint(GET /api/activity) = false, want true")
	}
	if isAdminOnlyEndpoint(act) {
		t.Error("isAdminOnlyEndpoint(GET /api/activity) = true; a viewer should still see the feed")
	}

	// Container internals are the same class of data the /docker/ guard covers.
	meta := httptest.NewRequest(http.MethodGet, "/api/services/nginx/metadata", nil)
	if !isProtectedEndpoint(meta) {
		t.Error("isProtectedEndpoint(GET /api/services/{name}/metadata) = false, want true")
	}
}

// A viewer is read-only, but changing your own password is every role's
// business — isOwnerOnlyEndpoint's comment says so, while the viewer gate
// reused isAdminOnlyEndpoint and refused it.
func TestViewerMayChangeOwnPassword(t *testing.T) {
	req := httptest.NewRequest(http.MethodPut, "/api/auth/credentials", nil)
	if !roleAllows(roleViewer, req) {
		t.Error("a viewer cannot change their own password")
	}
	// But still not anyone else's account, nor the secret-bearing reads.
	for _, path := range []string{"/api/admin/users", "/api/backup", "/api/config/export"} {
		if roleAllows(roleViewer, httptest.NewRequest(http.MethodGet, path, nil)) {
			t.Errorf("a viewer may reach %s", path)
		}
	}
}

// ---------------------------------------------------------------------------
// CORS
// ---------------------------------------------------------------------------

// AllowedOrigins was "*" across the whole router, so on the default
// credential-free install any page the operator visited could read and drive
// their Lantern. The anonymous surface keeps the wildcard; nothing else does.
func TestCORSPublicSurfaceOnly(t *testing.T) {
	public := []string{"/api/public/services", "/api/badge/web.svg", "/metrics"}
	for _, p := range public {
		if !isPublicCORSPath(p) {
			t.Errorf("isPublicCORSPath(%q) = false, want true", p)
		}
	}
	private := []string{"/api/services", "/api/services/web/metadata", "/api/backup", "/api/admin/users", "/"}
	for _, p := range private {
		if isPublicCORSPath(p) {
			t.Errorf("isPublicCORSPath(%q) = true — that origin check is the whole gate", p)
		}
	}
}

// A webhook target is POSTed to by the dispatcher with no further checks, so
// the scheme is the one thing that must be validated at the trust boundary.
// Private and loopback addresses are deliberately allowed: a self-hosted
// Gotify on a LAN address is the normal homelab configuration.
func TestValidateWebhookURL(t *testing.T) {
	valid := []string{
		"https://discord.com/api/webhooks/1/abc",
		"http://192.168.1.10:8080/message", // self-hosted Gotify — must stay allowed
		"http://gotify.lan/message",
	}
	for _, u := range valid {
		if err := validateWebhookURL(u); err != nil {
			t.Errorf("validateWebhookURL(%q) = %v, want nil", u, err)
		}
	}
	invalid := []string{
		"file:///etc/passwd",
		"gopher://127.0.0.1:2375/_GET%20/containers/json",
		"ftp://example.com/x",
		"https://", // no host
		"not a url at all",
	}
	for _, u := range invalid {
		if err := validateWebhookURL(u); err == nil {
			t.Errorf("validateWebhookURL(%q) = nil, want an error", u)
		}
	}
}

// A status message is whatever a push client sent. Excel and friends execute
// a cell that begins =, +, - or @ the moment the operator opens their own
// export.
func TestCSVSafeNeutralisesFormulas(t *testing.T) {
	for _, in := range []string{`=HYPERLINK("http://evil/")`, `+1+1`, `-2+3`, `@SUM(A1)`} {
		got := csvSafe(in)
		if got == in {
			t.Errorf("csvSafe(%q) left the formula intact", in)
		}
		if !strings.HasSuffix(got, in) {
			t.Errorf("csvSafe(%q) = %q, want the original text preserved after the guard", in, got)
		}
	}
	// Ordinary messages are untouched — the export stays readable.
	for _, in := range []string{"HTTP 200 in 41ms", "", "connection refused"} {
		if got := csvSafe(in); got != in {
			t.Errorf("csvSafe(%q) = %q, want it unchanged", in, got)
		}
	}
}
