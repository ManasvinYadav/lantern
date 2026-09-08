package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/mux"
)

// int() truncates toward zero, so a certificate that expired less than 24
// hours ago produced daysLeft == 0 and was classified "critical" — the
// service was degraded rather than down for the entire first day of expiry,
// which is exactly when every browser has already stopped trusting it.
func TestCertExpiryWithinTheLastDayCountsAsExpired(t *testing.T) {
	cases := []struct {
		name string
		in   time.Duration
		want string
	}{
		{"expired 8 hours ago", -8 * time.Hour, certStatusExpired},
		{"expired 1 minute ago", -1 * time.Minute, certStatusExpired},
		{"expired 3 days ago", -72 * time.Hour, certStatusExpired},
		{"expires in 3 days", 72 * time.Hour, certStatusCritical},
		{"expires in 20 days", 20 * 24 * time.Hour, certStatusWarning},
		{"expires in 90 days", 90 * 24 * time.Hour, certStatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Mirrors the computation in monitorPool.worker.
			days := certDaysRemaining(time.Now().Add(c.in))
			if got := certStatusFor(days); got != c.want {
				t.Errorf("certStatusFor(%d days) = %q, want %q", days, got, c.want)
			}
		})
	}
}

// A service name is attacker-influenced (POST /api/status accepts any name)
// and lands in a Prometheus label. Go's %q emits \x07 and é escapes,
// neither of which the exposition format defines — one such name made the
// whole page unparseable, taking every other service's metrics with it.
func TestEscapeMetricLabel(t *testing.T) {
	cases := []struct{ in, want string }{
		{`plain`, `plain`},
		{`with "quotes"`, `with \"quotes\"`},
		{`back\slash`, `back\\slash`},
		{"new\nline", `new\nline`},
		// Non-ASCII passes through: the exposition format is UTF-8 and only
		// the three characters above need escaping.
		{"café", "café"},
	}
	for _, c := range cases {
		if got := escapeMetricLabel(c.in); got != c.want {
			t.Errorf("escapeMetricLabel(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// The badge label was truncated with a byte slice, so a name whose 40-byte
// boundary fell mid-character produced invalid UTF-8 and an SVG that no
// renderer would draw.
func TestBadgeLabelTruncationKeepsValidUTF8(t *testing.T) {
	db := newTestDB(t)
	// 60 multi-byte characters: the old label[:40] cut through one of them.
	name := strings.Repeat("é", 60)
	if _, err := db.Exec(
		`INSERT INTO status_events (service_name, status, message, timestamp) VALUES (?, 'up', '', ?)`,
		name, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatalf("seed status_events: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/badge/x.svg", nil)
	req = mux.SetURLVars(req, map[string]string{"service": name})
	rec := httptest.NewRecorder()
	handleBadge(db).ServeHTTP(rec, req)

	body := rec.Body.String()
	if !utf8.ValidString(body) {
		t.Fatal("badge SVG is not valid UTF-8; a multi-byte name was sliced mid-character")
	}
	if rec.Code != http.StatusOK {
		t.Errorf("badge returned %d, want 200", rec.Code)
	}
}

// A pushed timestamp is client-supplied. A far-future one made the service
// permanently non-stale (runStaleChecker measures against now) and pinned it
// into every uptime window with no way to age out.
func TestParseTimestampRejectsTheFuture(t *testing.T) {
	before := time.Now().UTC()
	got := parseTimestamp("9999-01-01T00:00:00Z")
	if got.After(before.Add(time.Hour)) {
		t.Errorf("parseTimestamp accepted a year-9999 timestamp: %v", got)
	}

	// Ordinary clock skew between a reporter and the server is still honoured.
	skewed := time.Now().UTC().Add(2 * time.Minute).Truncate(time.Second)
	if got := parseTimestamp(skewed.Format(time.RFC3339)); !got.Equal(skewed) {
		t.Errorf("parseTimestamp(%v) = %v, want it preserved within the skew allowance", skewed, got)
	}

	// And a normal past timestamp is untouched.
	past := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	if got := parseTimestamp(past.Format(time.RFC3339)); !got.Equal(past) {
		t.Errorf("parseTimestamp(%v) = %v, want it preserved", past, got)
	}
}

// A retention window of 0 deletes every row on the next hourly sweep, and a
// negative one produces an invalid SQLite modifier that silently disables
// retention. "0 means keep forever" is a common enough assumption that this
// arrived as total, silent data loss.
func TestRetentionDaysIsClamped(t *testing.T) {
	for _, in := range []string{"0", "-5"} {
		t.Setenv("LANTERN_RETENTION_DAYS", in)
		cfg := loadConfig()
		if cfg.RetentionDays < 1 {
			t.Errorf("LANTERN_RETENTION_DAYS=%s produced RetentionDays=%d, which erases history",
				in, cfg.RetentionDays)
		}
	}
	t.Setenv("LANTERN_RETENTION_DAYS", "7")
	if cfg := loadConfig(); cfg.RetentionDays != 7 {
		t.Errorf("a valid retention window was not honoured: got %d, want 7", cfg.RetentionDays)
	}
}
