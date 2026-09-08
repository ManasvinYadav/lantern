package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/mux"
)

// asUser returns r with the session-user context the handlers read, as
// authMiddleware would have set it.
func asUser(r *http.Request, username string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), sessionUserKey, username))
}

// ---------------------------------------------------------------------------
// TOTP
// ---------------------------------------------------------------------------

// RFC 6238 Appendix B, SHA-1 rows. The RFC prints 8-digit codes; Lantern uses
// 6, which is the same value truncated to its last six digits. Getting the
// counter arithmetic or the dynamic truncation subtly wrong still produces
// plausible-looking six-digit codes, so this is checked against the published
// vectors rather than against Lantern's own output.
func TestTOTPMatchesRFC6238Vectors(t *testing.T) {
	// "12345678901234567890" in base32.
	const secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	raw, err := totpEncoding.DecodeString(secret)
	if err != nil {
		t.Fatalf("decode secret: %v", err)
	}

	for _, c := range []struct {
		unix int64
		want string // last 6 digits of the RFC's 8-digit value
	}{
		{59, "287082"},         // 94287082
		{1111111109, "081804"}, // 07081804
		{1111111111, "050471"}, // 14050471
		{1234567890, "005924"}, // 89005924
		{2000000000, "279037"}, // 69279037
	} {
		got := totpCodeAt(raw, time.Unix(c.unix, 0))
		if got != c.want {
			t.Errorf("totpCodeAt(T=%d) = %s, want %s", c.unix, got, c.want)
		}
	}
}

func TestTOTPVerifyAcceptsDriftAndRejectsEverythingElse(t *testing.T) {
	const secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	raw, _ := totpEncoding.DecodeString(secret)
	now := time.Now()

	// One step either side must work: a phone whose clock is 20 seconds out
	// shows a code the server would otherwise refuse.
	for _, offset := range []time.Duration{-totpPeriod, 0, totpPeriod} {
		code := totpCodeAt(raw, now.Add(offset))
		if !totpVerify(secret, code) {
			t.Errorf("code for offset %v was rejected", offset)
		}
	}
	// Two steps out must not.
	if totpVerify(secret, totpCodeAt(raw, now.Add(3*totpPeriod))) {
		t.Error("a code three steps in the future was accepted")
	}
	for _, bad := range []string{"", "000", "abcdef", "1234567", " "} {
		if totpVerify(secret, bad) {
			t.Errorf("malformed code %q was accepted", bad)
		}
	}
	if totpVerify("not base32 $$$", totpCodeAt(raw, now)) {
		t.Error("an undecodable secret verified")
	}
}

// Enrolment is two steps on purpose: POST hands back a secret but must leave
// 2FA off, or a mistyped scan locks the account out at the next login.
func TestTOTPEnrolmentNeedsAWorkingCodeBeforeItTakesEffect(t *testing.T) {
	db := newTestDB(t)

	rec := httptest.NewRecorder()
	handlePostTOTP(db, &Config{})(rec,
		asUser(httptest.NewRequest(http.MethodPost, "/api/auth/totp", nil), "owner"))
	if rec.Code != http.StatusOK {
		t.Fatalf("enrol start = %d (%s)", rec.Code, rec.Body.String())
	}
	var start totpStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &start); err != nil {
		t.Fatal(err)
	}
	if start.Secret == "" || !start.Pending || start.Enabled {
		t.Fatalf("enrol start = %+v, want a secret, pending, and not yet enabled", start)
	}
	if totpRequired(db, "owner") {
		t.Error("2FA took effect before the code was confirmed")
	}
	if !strings.Contains(start.URI, "otpauth://totp/") || !strings.Contains(start.URI, start.Secret) {
		t.Errorf("otpauth uri = %q, want a scannable URI carrying the secret", start.URI)
	}

	// A wrong code must not enable it.
	rec = httptest.NewRecorder()
	handlePutTOTP(db)(rec, asUser(httptest.NewRequest(http.MethodPut, "/api/auth/totp",
		strings.NewReader(`{"code":"000000"}`)), "owner"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("confirm with a wrong code = %d, want 401", rec.Code)
	}
	if totpRequired(db, "owner") {
		t.Fatal("2FA was enabled by a code that did not verify")
	}

	// The right one must.
	raw, _ := totpEncoding.DecodeString(start.Secret)
	body := fmt.Sprintf(`{"code":%q}`, totpCodeAt(raw, time.Now()))
	rec = httptest.NewRecorder()
	handlePutTOTP(db)(rec, asUser(httptest.NewRequest(http.MethodPut, "/api/auth/totp",
		strings.NewReader(body)), "owner"))
	if rec.Code != http.StatusOK {
		t.Fatalf("confirm = %d (%s)", rec.Code, rec.Body.String())
	}
	if !totpRequired(db, "owner") {
		t.Error("2FA is still off after a confirmed enrolment")
	}
}

// A borrowed session is the thing 2FA exists to stop, so it must not be
// enough on its own to take 2FA back off.
func TestTOTPCannotBeDisabledWithTheSessionAlone(t *testing.T) {
	db := newTestDB(t)
	seedUser(t, db, "owner", "correct horse battery", roleOwner)

	secret := enableTOTP(t, db, "owner")
	raw, _ := totpEncoding.DecodeString(secret)
	goodCode := totpCodeAt(raw, time.Now())

	for _, c := range []struct {
		name string
		body string
	}{
		{"no password or code", `{}`},
		{"right password, no code", `{"password":"correct horse battery"}`},
		{"wrong password, right code", fmt.Sprintf(`{"password":"nope","code":%q}`, goodCode)},
	} {
		rec := httptest.NewRecorder()
		handleDeleteTOTP(db)(rec, asUser(httptest.NewRequest(http.MethodDelete, "/api/auth/totp",
			strings.NewReader(c.body)), "owner"))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: delete = %d, want 401", c.name, rec.Code)
		}
		if !totpRequired(db, "owner") {
			t.Fatalf("%s: 2FA was removed", c.name)
		}
	}

	rec := httptest.NewRecorder()
	handleDeleteTOTP(db)(rec, asUser(httptest.NewRequest(http.MethodDelete, "/api/auth/totp",
		strings.NewReader(fmt.Sprintf(`{"password":"correct horse battery","code":%q}`,
			totpCodeAt(raw, time.Now())))), "owner"))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete with both = %d (%s)", rec.Code, rec.Body.String())
	}
	if totpRequired(db, "owner") {
		t.Error("2FA survived a valid removal")
	}
}

// The login route must ask for the code rather than either letting the
// password through on its own or reporting it as a bad password.
func TestLoginChallengesForTOTPAndRefusesAWrongCode(t *testing.T) {
	db := newTestDB(t)
	seedUser(t, db, "owner", "correct horse battery", roleOwner)
	secret := enableTOTP(t, db, "owner")
	raw, _ := totpEncoding.DecodeString(secret)

	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
		req.RemoteAddr = "10.0.0.7:1234"
		handlePostLogin(db, newLoginThrottle())(rec, req)
		return rec
	}

	rec := post(`{"username":"owner","password":"correct horse battery"}`)
	if rec.Code != totpChallengeStatus {
		t.Fatalf("password-only login = %d, want %d", rec.Code, totpChallengeStatus)
	}
	if len(rec.Result().Cookies()) > 0 {
		t.Fatal("a session cookie was issued before the second factor was presented")
	}
	var challenge map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &challenge)
	if challenge["totp_required"] != true {
		t.Errorf("challenge body = %v, want totp_required", challenge)
	}

	if rec := post(`{"username":"owner","password":"correct horse battery","totp":"000000"}`); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong code = %d, want 401", rec.Code)
	}

	rec = post(fmt.Sprintf(`{"username":"owner","password":"correct horse battery","totp":%q}`,
		totpCodeAt(raw, time.Now())))
	if rec.Code != http.StatusOK {
		t.Fatalf("login with a valid code = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(rec.Result().Cookies()) == 0 {
		t.Error("no session cookie after a complete login")
	}
}

// enableTOTP puts an account straight into the enrolled state and returns its
// secret, so tests about login do not have to re-run enrolment.
func enableTOTP(t *testing.T, db *sql.DB, username string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	handlePostTOTP(db, &Config{})(rec,
		asUser(httptest.NewRequest(http.MethodPost, "/api/auth/totp", nil), username))
	if rec.Code != http.StatusOK {
		t.Fatalf("enrol start for %s = %d (%s)", username, rec.Code, rec.Body.String())
	}
	var resp totpStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE user_totp SET enabled = 1 WHERE username = ?`, username)
	return resp.Secret
}

// ---------------------------------------------------------------------------
// Scoped API tokens
// ---------------------------------------------------------------------------

// The plaintext is shown exactly once and never stored, so the list route
// must not be able to hand it back and the row must hold only the hash.
func TestAPITokenPlaintextIsShownOnceAndStoredHashed(t *testing.T) {
	db := newTestDB(t)

	rec := httptest.NewRecorder()
	handlePostAPIToken(db)(rec, asUser(httptest.NewRequest(http.MethodPost, "/api/admin/tokens",
		strings.NewReader(`{"service_name":"api","label":"CI"}`)), "owner"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (%s)", rec.Code, rec.Body.String())
	}
	var created struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Token == "" || created.ID == "" {
		t.Fatalf("create response = %s, want an id and a plaintext token", rec.Body.String())
	}

	var stored string
	if err := db.QueryRow(`SELECT token FROM api_tokens WHERE token_id = ?`, created.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == created.Token {
		t.Error("the token was stored in plaintext")
	}
	if stored != hashSessionToken(created.Token) {
		t.Error("the stored value is not the token's hash")
	}

	rec = httptest.NewRecorder()
	handleGetAPITokens(db)(rec, asUser(httptest.NewRequest(http.MethodGet, "/api/admin/tokens", nil), "owner"))
	if strings.Contains(rec.Body.String(), created.Token) {
		t.Error("the list route handed the plaintext token back")
	}

	// And it authenticates, which is the whole point.
	if svc, ok := lookupScopedToken(db, created.Token); !ok || svc != "api" {
		t.Errorf("lookupScopedToken = %q,%v, want api,true", svc, ok)
	}
}

func TestAPITokenDeleteRevokesIt(t *testing.T) {
	db := newTestDB(t)

	rec := httptest.NewRecorder()
	handlePostAPIToken(db)(rec, asUser(httptest.NewRequest(http.MethodPost, "/api/admin/tokens",
		strings.NewReader(`{"service_name":"api"}`)), "owner"))
	var created struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	req := mux.SetURLVars(httptest.NewRequest(http.MethodDelete, "/api/admin/tokens/"+created.ID, nil),
		map[string]string{"id": created.ID})
	rec = httptest.NewRecorder()
	handleDeleteAPIToken(db)(rec, asUser(req, "owner"))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d (%s)", rec.Code, rec.Body.String())
	}
	if _, ok := lookupScopedToken(db, created.Token); ok {
		t.Error("a deleted token still authenticates")
	}
}

func TestAPITokenRejectsAnInvalidServiceName(t *testing.T) {
	db := newTestDB(t)
	for _, name := range []string{"", "  ", "has/slash", "nul\x00byte", strings.Repeat("x", maxServiceNameLen+1)} {
		rec := httptest.NewRecorder()
		body, _ := json.Marshal(map[string]string{"service_name": name})
		handlePostAPIToken(db)(rec, asUser(httptest.NewRequest(http.MethodPost, "/api/admin/tokens",
			bytes.NewReader(body)), "owner"))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("create with service_name %q = %d, want 400", name, rec.Code)
		}
	}
}

// ---------------------------------------------------------------------------
// Session management
// ---------------------------------------------------------------------------

// "Sign out everywhere else" must keep the tab it was issued from, and must
// not reach another account's sessions.
func TestSignOutEverywhereElseKeepsTheCurrentSessionAndSparesOtherUsers(t *testing.T) {
	db := newTestDB(t)

	mine, _, err := createSession(db, "owner", httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	other, _, _ := createSession(db, "owner", httptest.NewRequest(http.MethodGet, "/", nil))
	theirs, _, _ := createSession(db, "someone-else", httptest.NewRequest(http.MethodGet, "/", nil))

	req := asUser(httptest.NewRequest(http.MethodDelete, "/api/auth/sessions", nil), "owner")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: mine})
	rec := httptest.NewRecorder()
	handleDeleteSession(db)(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke others = %d (%s)", rec.Code, rec.Body.String())
	}

	alive := func(token string) bool {
		var n int
		_ = db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token_hash = ?`, hashSessionToken(token)).Scan(&n)
		return n == 1
	}
	if !alive(mine) {
		t.Error("the caller's own session was revoked")
	}
	if alive(other) {
		t.Error("the caller's other session survived")
	}
	if !alive(theirs) {
		t.Error("another account's session was revoked")
	}
}

// The session id is opaque, but a leaked one must still not let its holder
// end somebody else's session.
func TestRevokingASessionByIDIsScopedToTheCaller(t *testing.T) {
	db := newTestDB(t)
	theirs, _, _ := createSession(db, "someone-else", httptest.NewRequest(http.MethodGet, "/", nil))

	var id string
	if err := db.QueryRow(`SELECT session_id FROM sessions WHERE token_hash = ?`,
		hashSessionToken(theirs)).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if id == "" {
		t.Fatal("createSession did not record a session_id")
	}

	req := mux.SetURLVars(httptest.NewRequest(http.MethodDelete, "/api/auth/sessions/"+id, nil),
		map[string]string{"id": id})
	rec := httptest.NewRecorder()
	handleDeleteSession(db)(rec, asUser(req, "owner"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-account revoke = %d, want 404", rec.Code)
	}
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE session_id = ?`, id).Scan(&n)
	if n != 1 {
		t.Error("another account's session was ended by id")
	}
}

func TestSessionListReportsOnlyTheCallersOwn(t *testing.T) {
	db := newTestDB(t)
	mine, _, _ := createSession(db, "owner", httptest.NewRequest(http.MethodGet, "/", nil))
	_, _, _ = createSession(db, "someone-else", httptest.NewRequest(http.MethodGet, "/", nil))

	req := asUser(httptest.NewRequest(http.MethodGet, "/api/auth/sessions", nil), "owner")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: mine})
	rec := httptest.NewRecorder()
	handleGetSessions(db)(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d (%s)", rec.Code, rec.Body.String())
	}

	var sessions []SessionInfo
	if err := json.Unmarshal(rec.Body.Bytes(), &sessions); err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("sessions = %d, want only the caller's own", len(sessions))
	}
	if !sessions[0].Current {
		t.Error("the caller's own session is not marked current")
	}
	// The token hash is a credential verifier; it must not be in the payload.
	if strings.Contains(rec.Body.String(), hashSessionToken(mine)) {
		t.Error("the session list leaked a token hash")
	}
}

// ---------------------------------------------------------------------------
// Service dependencies
// ---------------------------------------------------------------------------

func setDependency(t *testing.T, db *sql.DB, service, parent string) int {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"parent": parent})
	req := mux.SetURLVars(
		httptest.NewRequest(http.MethodPut, "/api/services/"+service+"/dependency", bytes.NewReader(body)),
		map[string]string{"name": service})
	rec := httptest.NewRecorder()
	handlePutServiceDependency(db)(rec, asUser(req, "owner"))
	return rec.Code
}

// A cycle would make the alert-time ancestor walk unbounded, so it is refused
// where the edge is written rather than papered over at read time.
func TestDependencyCyclesAreRefused(t *testing.T) {
	db := newTestDB(t)

	if code := setDependency(t, db, "container", "host"); code != http.StatusOK {
		t.Fatalf("container -> host = %d", code)
	}
	if code := setDependency(t, db, "host", "router"); code != http.StatusOK {
		t.Fatalf("host -> router = %d", code)
	}

	// Direct self-reference.
	if code := setDependency(t, db, "router", "router"); code != http.StatusConflict {
		t.Errorf("router -> router = %d, want 409", code)
	}
	// Indirect, three levels up.
	if code := setDependency(t, db, "router", "container"); code != http.StatusConflict {
		t.Errorf("router -> container (closes the loop) = %d, want 409", code)
	}
	if parentOf(db, "router") != "" {
		t.Error("the cyclic edge was persisted anyway")
	}
	// The legitimate edge still goes in.
	if code := setDependency(t, db, "router", "internet"); code != http.StatusOK {
		t.Errorf("router -> internet = %d, want 200", code)
	}
}

// The suppression rule walks ancestors, not just the immediate parent: when
// the router is down the host is down too, and the host being down is exactly
// what a container's immediate-parent check would be looking at.
func TestDownstreamOfOutageWalksTheWholeChain(t *testing.T) {
	db := newTestDB(t)
	setDependency(t, db, "container", "host")
	setDependency(t, db, "host", "router")

	record := func(service, status string) {
		mustExec(t, db, `INSERT INTO status_events (service_name, status, message, timestamp) VALUES (?,?,?,?)`,
			service, status, "", time.Now().UTC().Format(time.RFC3339))
	}

	record("router", "up")
	record("host", "up")
	if down, _ := downstreamOfOutage(db, "container"); down {
		t.Error("suppressed with every ancestor up")
	}

	// The grandparent goes down; the parent has not been re-checked yet.
	record("router", "down")
	down, culprit := downstreamOfOutage(db, "container")
	if !down || culprit != "router" {
		t.Errorf("downstreamOfOutage = %v,%q, want true,router", down, culprit)
	}

	// A service with no parent is never suppressed.
	if down, _ := downstreamOfOutage(db, "router"); down {
		t.Error("a root service was suppressed")
	}
}

// A cycle written straight into the database (by hand, or by an older build)
// must not spin the walk.
func TestDownstreamOfOutageSurvivesAHandWrittenCycle(t *testing.T) {
	db := newTestDB(t)
	for _, e := range [][2]string{{"a", "b"}, {"b", "c"}, {"c", "a"}} {
		mustExec(t, db, `INSERT INTO service_dependencies (service_name, parent_name) VALUES (?,?)`, e[0], e[1])
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		downstreamOfOutage(db, "a")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("downstreamOfOutage did not terminate on a cyclic chain")
	}
}

func TestClearingADependency(t *testing.T) {
	db := newTestDB(t)
	setDependency(t, db, "container", "host")
	if parentOf(db, "container") != "host" {
		t.Fatal("the edge was not written")
	}
	if code := setDependency(t, db, "container", ""); code != http.StatusOK {
		t.Fatalf("clear = %d", code)
	}
	if parentOf(db, "container") != "" {
		t.Error("the edge survived being cleared")
	}
}

// ---------------------------------------------------------------------------
// Retention rollups
// ---------------------------------------------------------------------------

// Retention used to delete history outright. Rolling it up first is what makes
// "uptime last quarter" answerable on an instance that only keeps 30 days of
// raw events, so the aggregate has to survive the delete and add up.
func TestRollupFoldsAnHourAndSurvivesTheRetentionDelete(t *testing.T) {
	db := newTestDB(t)

	// 08:00–08:59 on a fixed day: 8 up, 2 down, latencies 100 and 200.
	base := time.Date(2024, 3, 1, 8, 0, 0, 0, time.UTC)
	for i := 0; i < 10; i++ {
		status, latency := "up", 100
		if i >= 8 {
			status, latency = "down", 200
		}
		mustExec(t, db,
			`INSERT INTO status_events (service_name, status, message, timestamp, latency_ms) VALUES (?,?,?,?,?)`,
			"svc", status, "", base.Add(time.Duration(i)*time.Minute).Format(time.RFC3339), latency)
	}
	// One event in the next hour, to prove the grouping is per hour.
	mustExec(t, db,
		`INSERT INTO status_events (service_name, status, message, timestamp, latency_ms) VALUES (?,?,?,?,?)`,
		"svc", "up", "", base.Add(90*time.Minute).Format(time.RFC3339), 50)

	cutoff := base.Add(3 * time.Hour)
	if err := rollupBefore(db, cutoff); err != nil {
		t.Fatalf("rollupBefore: %v", err)
	}
	mustExec(t, db, `DELETE FROM status_events WHERE timestamp < ?`, cutoff.Format(time.RFC3339))

	points, err := fetchRollups(db, "svc", base.Add(-time.Hour), 100)
	if err != nil {
		t.Fatalf("fetchRollups: %v", err)
	}
	if len(points) != 2 {
		t.Fatalf("points = %d, want one per hour", len(points))
	}
	first := points[0]
	if first.UpCount != 8 || first.DownCount != 2 {
		t.Errorf("first hour = %d up / %d down, want 8/2", first.UpCount, first.DownCount)
	}
	if first.UptimePct != 80 {
		t.Errorf("uptime = %v%%, want 80", first.UptimePct)
	}
	// (100*8 + 200*2) / 10 = 120
	if first.AvgLatencyMs != 120 {
		t.Errorf("avg latency = %d, want 120", first.AvgLatencyMs)
	}
}

// The janitor can die halfway and run again, so folding the same window twice
// must not double the counts.
func TestRollupIsIdempotent(t *testing.T) {
	db := newTestDB(t)
	base := time.Date(2024, 3, 1, 8, 0, 0, 0, time.UTC)
	for i := 0; i < 4; i++ {
		mustExec(t, db,
			`INSERT INTO status_events (service_name, status, message, timestamp) VALUES (?,?,?,?)`,
			"svc", "up", "", base.Add(time.Duration(i)*time.Minute).Format(time.RFC3339))
	}
	cutoff := base.Add(time.Hour)

	for i := 0; i < 3; i++ {
		if err := rollupBefore(db, cutoff); err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
	}

	points, _ := fetchRollups(db, "svc", base.Add(-time.Hour), 10)
	if len(points) != 1 || points[0].UpCount != 4 {
		t.Fatalf("points = %+v, want a single hour with 4 up", points)
	}
}

func TestPurgeRollupsDropsOnlyWhatIsPastTheHorizon(t *testing.T) {
	db := newTestDB(t)
	old := time.Now().UTC().AddDate(0, 0, -(rollupRetentionDays + 10))
	recent := time.Now().UTC().AddDate(0, 0, -1)
	for _, ts := range []time.Time{old, recent} {
		mustExec(t, db,
			`INSERT INTO status_rollups (service_name, hour_start, up_count) VALUES (?,?,?)`,
			"svc", ts.Format("2006-01-02T15:00:00Z"), 1)
	}

	purgeRollupsBefore(db, time.Now().UTC().AddDate(0, 0, -rollupRetentionDays))

	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM status_rollups`).Scan(&n)
	if n != 1 {
		t.Errorf("rollups = %d, want only the recent one retained", n)
	}
}

// ---------------------------------------------------------------------------
// Client IP behind a proxy
// ---------------------------------------------------------------------------

// X-Forwarded-For is attacker-controlled unless the immediate peer is known to
// be a proxy that rewrites it. Trusting it unconditionally would give every
// request its own login-throttle bucket.
func TestClientIPIgnoresForwardedHeadersFromUntrustedPeers(t *testing.T) {
	orig := trustedProxyNets
	t.Cleanup(func() { trustedProxyNets = orig })
	trustedProxyNets = nil

	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "203.0.113.9:5555"
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	r.Header.Set("X-Real-IP", "5.6.7.8")
	if got := clientIP(r); got != "203.0.113.9" {
		t.Errorf("clientIP = %q, want the peer address, not the forged header", got)
	}
}

func TestClientIPWalksTheChainFromTheTrustedEnd(t *testing.T) {
	orig := trustedProxyNets
	t.Cleanup(func() { trustedProxyNets = orig })
	trustedProxyNets = parseTrustedProxies("10.0.0.0/8, 172.18.0.2")

	for _, c := range []struct {
		name       string
		remote     string
		forwarded  string
		realIP     string
		wantClient string
	}{
		{
			name: "one proxy hop", remote: "10.0.0.5:443",
			forwarded: "198.51.100.7", wantClient: "198.51.100.7",
		},
		{
			// The client sent its own X-Forwarded-For and the proxy appended
			// to it. Only the appended end is evidence.
			name: "client-supplied prefix is ignored", remote: "10.0.0.5:443",
			forwarded: "1.2.3.4, 198.51.100.7", wantClient: "198.51.100.7",
		},
		{
			name: "two of our own proxies chained", remote: "10.0.0.5:443",
			forwarded: "198.51.100.7, 172.18.0.2", wantClient: "198.51.100.7",
		},
		{
			name: "bare IP entry in the allowlist", remote: "172.18.0.2:443",
			forwarded: "198.51.100.7", wantClient: "198.51.100.7",
		},
		{
			name: "trusted peer that forwards nothing", remote: "10.0.0.5:443",
			wantClient: "10.0.0.5",
		},
		{
			name: "trusted peer using X-Real-IP", remote: "10.0.0.5:443",
			realIP: "198.51.100.7", wantClient: "198.51.100.7",
		},
		{
			// Garbage in the chain means nothing below it can be attributed.
			name: "unparseable hop", remote: "10.0.0.5:443",
			forwarded: "not-an-ip, 172.18.0.2", wantClient: "10.0.0.5",
		},
		{
			name: "every hop is ours", remote: "10.0.0.5:443",
			forwarded: "10.0.0.9, 172.18.0.2", wantClient: "10.0.0.5",
		},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		if c.forwarded != "" {
			r.Header.Set("X-Forwarded-For", c.forwarded)
		}
		if c.realIP != "" {
			r.Header.Set("X-Real-IP", c.realIP)
		}
		if got := clientIP(r); got != c.wantClient {
			t.Errorf("%s: clientIP = %q, want %q", c.name, got, c.wantClient)
		}
	}
}

// ---------------------------------------------------------------------------
// Monitor pool
// ---------------------------------------------------------------------------

// Four fixed workers and a 10s check timeout is 24 checks a minute, whatever
// is configured. A saturated pool has to grow, or healthy services queue
// behind timeouts and report stale.
//
// One standing worker, held inside a probe that will not return, and a second
// check that has to complete anyway.
func TestMonitorPoolGrowsWhenEveryWorkerIsBusy(t *testing.T) {
	db := newTestDB(t)

	hang := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-hang
	}))
	defer hung.Close()
	defer close(hang)

	answered := make(chan struct{}, 1)
	quick := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case answered <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer quick.Close()

	p := newMonitorPool(db, &Config{}, newWebhookDispatcher(db, 1), newWSHub(), 1)

	p.enqueue(monitorCheckJob{serviceName: "stuck", monitorType: "http", target: hung.URL})

	// Wait for the standing worker to actually be inside the probe, so the
	// next enqueue is genuinely hitting a saturated pool.
	deadline := time.Now().Add(5 * time.Second)
	for p.busy.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the standing worker never became busy")
		}
		time.Sleep(2 * time.Millisecond)
	}

	p.enqueue(monitorCheckJob{serviceName: "healthy", monitorType: "http", target: quick.URL})

	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("the second check never ran: it was queued behind a probe that had not returned")
	}
}

// A pool built with no workers is deliberately inert — the test scheduler uses
// one to capture jobs without executing them — so it must never overflow.
func TestAWorkerlessPoolNeverRunsJobs(t *testing.T) {
	p := &monitorPool{jobs: make(chan monitorCheckJob, 4)}
	p.enqueue(monitorCheckJob{serviceName: "svc", monitorType: "tcp", target: "127.0.0.1:1"})
	if len(p.jobs) != 1 {
		t.Fatalf("queued = %d, want the job held, not executed", len(p.jobs))
	}
	if p.workers.Load() != 0 {
		t.Errorf("workers = %d, want 0", p.workers.Load())
	}
}

// ---------------------------------------------------------------------------
// Webhook delivery
// ---------------------------------------------------------------------------

// A shared queue meant one dead endpoint filled all 256 slots with jobs
// waiting on a 10s timeout, and healthy channels were dropped behind it.
func TestWebhookChannelsQueueIndependently(t *testing.T) {
	db := newTestDB(t)
	d := newWebhookDispatcher(db, 1)

	seen := map[string]bool{}
	for channel := range alertChannels {
		q, ok := d.queues[channel]
		if !ok {
			t.Fatalf("no queue for channel %q", channel)
		}
		if seen[fmt.Sprintf("%p", q)] {
			t.Fatalf("channel %q shares its queue with another channel", channel)
		}
		seen[fmt.Sprintf("%p", q)] = true
	}
}

// A transient 500 is worth retrying; a 404 is a revoked webhook and retrying
// it just delays every alert queued behind it on that channel.
func TestWebhookRetriesTransientFailuresButNotRejections(t *testing.T) {
	db := newTestDB(t)
	orig := webhookRetryBackoff
	t.Cleanup(func() { webhookRetryBackoff = orig })
	webhookRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}

	for _, c := range []struct {
		name         string
		status       int
		wantAttempts int
	}{
		{"server error", http.StatusInternalServerError, 3},
		{"rate limited", http.StatusTooManyRequests, 3},
		{"not found", http.StatusNotFound, 1},
		{"unauthorized", http.StatusUnauthorized, 1},
	} {
		attempts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.WriteHeader(c.status)
		}))

		d := newWebhookDispatcher(db, 1)
		d.deliver(webhookJob{channel: "generic", url: srv.URL, payload: []byte(`{}`), service: "svc"})
		srv.Close()

		if attempts != c.wantAttempts {
			t.Errorf("%s: %d attempts, want %d", c.name, attempts, c.wantAttempts)
		}
	}
}

// Success on a retry must be recorded as a success, once — not as one row per
// attempt, and not as the failure the first attempt was.
func TestWebhookRecordsOneRowForARetriedDelivery(t *testing.T) {
	db := newTestDB(t)
	orig := webhookRetryBackoff
	t.Cleanup(func() { webhookRetryBackoff = orig })
	webhookRetryBackoff = []time.Duration{time.Millisecond, time.Millisecond}

	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts < 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	d := newWebhookDispatcher(db, 1)
	d.deliver(webhookJob{channel: "generic", url: srv.URL, payload: []byte(`{}`),
		service: "svc", oldStatus: "up", newStatus: "down"})

	var rows, successes int
	_ = db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(success),0) FROM webhook_deliveries`).Scan(&rows, &successes)
	if rows != 1 {
		t.Errorf("delivery rows = %d, want exactly 1 for one job", rows)
	}
	if successes != 1 {
		t.Errorf("recorded success = %d, want 1 — it did eventually deliver", successes)
	}
}

// ---------------------------------------------------------------------------
// Docker container resolution
// ---------------------------------------------------------------------------

// fakeDockerDaemon serves a fixed /containers/json listing.
func fakeDockerDaemon(t *testing.T, containers []DockerContainerSummary) *dockerTarget {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/containers/json") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(containers)
	}))
	t.Cleanup(srv.Close)
	return &dockerTarget{baseURL: srv.URL, client: srv.Client()}
}

// Two Compose projects on one host routinely both have a service called "db",
// and the caller of this is /docker/restart. Whichever the daemon happened to
// list first used to win, silently.
func TestFindDockerContainerRefusesAnAmbiguousMatch(t *testing.T) {
	dt := fakeDockerDaemon(t, []DockerContainerSummary{
		{ID: "aaa", Names: []string{"/projectA-db-1"}, Labels: map[string]string{"com.docker.compose.service": "db"}},
		{ID: "bbb", Names: []string{"/projectB-db-1"}, Labels: map[string]string{"com.docker.compose.service": "db"}},
	})

	withDockerClient(t, dt, func() {
		got, err := findDockerContainer(dt.client, "db")
		if err == nil {
			t.Fatalf("ambiguous match returned %+v with no error", got)
		}
		if got != nil {
			t.Error("a container was returned alongside the ambiguity error")
		}
		for _, want := range []string{"projectA-db-1", "projectB-db-1"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not name candidate %q", err.Error(), want)
			}
		}
	})
}

func TestFindDockerContainerRefusesAnAmbiguousAffixMatch(t *testing.T) {
	dt := fakeDockerDaemon(t, []DockerContainerSummary{
		{ID: "aaa", Names: []string{"/web-app"}},
		{ID: "bbb", Names: []string{"/worker-app"}},
	})
	withDockerClient(t, dt, func() {
		if got, err := findDockerContainer(dt.client, "app"); err == nil {
			t.Fatalf("ambiguous suffix match returned %+v with no error", got)
		}
	})
}

// The unambiguous tiers must keep working, including an exact name that also
// happens to affix-match something else.
func TestFindDockerContainerStillResolvesUnambiguously(t *testing.T) {
	dt := fakeDockerDaemon(t, []DockerContainerSummary{
		{ID: "aaa", Names: []string{"/plex"}},
		{ID: "bbb", Names: []string{"/media-plex"}},
		{ID: "ccc", Names: []string{"/projectA-db-1"}, Labels: map[string]string{"com.docker.compose.service": "db"}},
	})

	withDockerClient(t, dt, func() {
		for _, c := range []struct{ query, wantID string }{
			{"plex", "aaa"},       // exact name wins over the suffix match
			{"media-plex", "bbb"}, // exact
			{"db", "ccc"},         // sole compose-label match
			{"nothing-here", ""},  // no match at all is not an error
		} {
			got, err := findDockerContainer(dt.client, c.query)
			if err != nil {
				t.Errorf("%q: %v", c.query, err)
				continue
			}
			switch {
			case c.wantID == "" && got != nil:
				t.Errorf("%q matched %s, want no match", c.query, got.ID)
			case c.wantID != "" && (got == nil || got.ID != c.wantID):
				t.Errorf("%q = %v, want %s", c.query, got, c.wantID)
			}
		}
	})
}

// When the router goes down, everything behind it goes down, and Lantern used
// to say so fifteen times. End to end: the child's outage records and shows
// red, but only the parent's alert is sent.
func TestChildOutageIsNotAlertedWhileItsParentIsDown(t *testing.T) {
	db := newTestDB(t)

	var hits int32
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	mustExec(t, db, `INSERT INTO webhook_configs (channel, url) VALUES (?, ?)`, "generic", srv.URL)

	d := newWebhookDispatcher(db, 1)
	cfg := &Config{}
	hub := newWSHub()
	setDependency(t, db, "container", "router")

	ingest := func(service, status string) {
		if _, err := ingestStatusEvent(db, cfg, d, hub, service, status, "", time.Now().UTC(), 0); err != nil {
			t.Fatalf("ingest %s=%s: %v", service, status, err)
		}
	}

	// Two "up" events each, so shouldNotify sees a real edge on the third.
	ingest("router", "up")
	ingest("router", "up")
	ingest("container", "up")
	ingest("container", "up")

	// The router falls over. Two consecutive downs is what confirms an
	// outage (see shouldNotify), and that second one is the alert.
	ingest("router", "down")
	ingest("router", "down")
	waitForDeliveries(t, db, 1)

	// The container follows it down. That one is a consequence.
	ingest("container", "down")
	ingest("container", "down")

	// It must still be recorded as down — this is an alerting rule, not a
	// status rule; the dashboard must not lie about the child.
	if got := currentStatus(db, "container"); got != "down" {
		t.Errorf("container status = %q, want down — suppression must not touch the recorded status", got)
	}

	// Give a stray delivery time to arrive before concluding none did.
	time.Sleep(300 * time.Millisecond)
	var rows int
	_ = db.QueryRow(`SELECT COUNT(*) FROM webhook_deliveries`).Scan(&rows)
	if rows != 1 {
		t.Errorf("deliveries = %d, want 1 (the router's) — the child's outage should have been suppressed", rows)
	}
}

// And with no parent configured, the same sequence alerts twice.
func TestBothOutagesAlertWithoutADependency(t *testing.T) {
	db := newTestDB(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	mustExec(t, db, `INSERT INTO webhook_configs (channel, url) VALUES (?, ?)`, "generic", srv.URL)

	d := newWebhookDispatcher(db, 1)
	cfg := &Config{}
	hub := newWSHub()

	for _, svc := range []string{"router", "container"} {
		for i := 0; i < 2; i++ {
			if _, err := ingestStatusEvent(db, cfg, d, hub, svc, "up", "", time.Now().UTC(), 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, svc := range []string{"router", "container"} {
		for i := 0; i < 2; i++ {
			if _, err := ingestStatusEvent(db, cfg, d, hub, svc, "down", "", time.Now().UTC(), 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	waitForDeliveries(t, db, 2)
}

func waitForDeliveries(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM webhook_deliveries`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("deliveries = %d after 5s, want %d", n, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// Service names
// ---------------------------------------------------------------------------

// POST /api/status creates a service by naming it, and nothing checked the
// name. A slash made /api/services/{name}/... unroutable, so the service could
// never afterwards be edited or deleted.
func TestServiceNameValidation(t *testing.T) {
	for _, c := range []struct {
		name string
		ok   bool
	}{
		{"plex", true},
		{"projectA-db-1", true},
		{"web.example.com", true},
		{"café-ütf8", true},
		{"", false},
		{"   ", false},
		{"a/b", false},
		{`a\b`, false},
		{"tab\there", false},
		{"nul\x00byte", false},
		{"newline\nhere", false},
		{strings.Repeat("x", maxServiceNameLen), true},
		{strings.Repeat("x", maxServiceNameLen+1), false},
	} {
		err := validateServiceName(c.name)
		if c.ok && err != nil {
			t.Errorf("validateServiceName(%q) = %v, want accepted", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("validateServiceName(%q) was accepted, want rejected", c.name)
		}
	}
}

// And the ingest route actually applies it, rather than creating a service
// nothing can address afterwards.
func TestPostStatusRejectsAnUnroutableServiceName(t *testing.T) {
	db := newTestDB(t)
	h := handlePostStatus(db, &Config{}, newWebhookDispatcher(db, 1), newWSHub())

	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/api/status",
		strings.NewReader(`{"service_name":"evil/../name","status":"up"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("post = %d (%s), want 400", rec.Code, rec.Body.String())
	}
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM status_events`).Scan(&n)
	if n != 0 {
		t.Error("the event was recorded despite the name being rejected")
	}
}

// The session list answers "which of my devices is this", and a 140-character
// UA string answers it worse than "Firefox on Android" does.
func TestShortUserAgent(t *testing.T) {
	for _, c := range []struct{ ua, want string }{
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/148.0.0.0 Safari/537.36", "Chrome on macOS"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36 Edg/120.0.0.0", "Edge on Windows"},
		{"Mozilla/5.0 (Android 14; Mobile; rv:121.0) Gecko/121.0 Firefox/121.0", "Firefox on Android"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1", "Safari on iPhone"},
		{"curl/8.7.1", "curl"},
		{"Go-http-client/1.1", "Go client"},
		{"", ""},
	} {
		if got := shortUserAgent(c.ua); got != c.want {
			t.Errorf("shortUserAgent(%.40q) = %q, want %q", c.ua, got, c.want)
		}
	}

	// Anything unrecognised is shown, but bounded.
	long := strings.Repeat("z", 200)
	if got := shortUserAgent(long); utf8.RuneCountInString(got) > 61 {
		t.Errorf("unrecognised agent rendered %d runes, want it bounded", utf8.RuneCountInString(got))
	}
}

// A token usually belongs to a job on a 10-second interval, so recording its
// last use unconditionally would be a database write per check per token.
func TestTokenLastUsedIsThrottledButStillRecorded(t *testing.T) {
	db := newTestDB(t)

	rec := httptest.NewRecorder()
	handlePostAPIToken(db)(rec, asUser(httptest.NewRequest(http.MethodPost, "/api/admin/tokens",
		strings.NewReader(`{"service_name":"api"}`)), "owner"))
	var created struct{ Token string }
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	read := func() string {
		var v sql.NullString
		_ = db.QueryRow(`SELECT last_used_at FROM api_tokens WHERE service_name = ?`, "api").Scan(&v)
		return v.String
	}

	if read() != "" {
		t.Fatal("a freshly created token already has a last-used time")
	}
	if _, ok := lookupScopedToken(db, created.Token); !ok {
		t.Fatal("the token did not authenticate")
	}
	first := read()
	if first == "" {
		t.Fatal("the first use was not recorded")
	}

	// A second use inside the resolution window must not write again.
	mustExec(t, db, `UPDATE api_tokens SET last_used_at = ? WHERE service_name = ?`,
		time.Now().UTC().Format(time.RFC3339), "api")
	marker := read()
	for i := 0; i < 3; i++ {
		lookupScopedToken(db, created.Token)
	}
	if read() != marker {
		t.Error("last_used_at was rewritten inside the throttle window")
	}

	// Once it is stale, the next use does write.
	stale := time.Now().UTC().Add(-2 * tokenLastUsedResolution).Format(time.RFC3339)
	mustExec(t, db, `UPDATE api_tokens SET last_used_at = ? WHERE service_name = ?`, stale, "api")
	lookupScopedToken(db, created.Token)
	if read() == stale {
		t.Error("a stale last_used_at was not refreshed")
	}
}
