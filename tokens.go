package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

// ---------------------------------------------------------------------------
// Scoped API token management
// ---------------------------------------------------------------------------
//
// Per-service tokens have existed since Phase 2, but nothing could create one:
// the documented procedure was to open the SQLite file with sqlite3 and insert
// a row by hand — and, once tokens started being stored as SHA-256, to hash
// the value yourself first. A credential nobody can mint is a credential
// nobody uses, which pushed people toward the installation-wide
// LANTERN_AUTH_TOKEN for jobs that only ever speak for one service.
//
// These routes live under /api/admin/, which already carries exactly the gate
// they need: isAdminOnlyEndpoint refuses scoped tokens (a token must never
// mint another token), roleAllows refuses viewers, and isProtectedEndpoint
// keeps them off an anonymous token-mode install. Owner-only is deliberately
// *not* applied — an admin configures the installation, and a machine
// credential for one service is configuration. Minting a human account stays
// owner-only.

// tokenPlaintextBytes is the entropy of a generated token. 32 bytes, hex
// encoded, matching session tokens.
const tokenPlaintextBytes = 32

// APIToken is one row of api_tokens as the management API reports it. The
// token itself is deliberately absent: it is stored hashed and is shown
// exactly once, in the response to the call that created it.
type APIToken struct {
	ID          string `json:"id"`
	ServiceName string `json:"service_name"`
	Label       string `json:"label,omitempty"`
	CreatedAt   string `json:"created_at"`
	LastUsedAt  string `json:"last_used_at,omitempty"`
}

// newPublicID mints the short opaque identifier the API addresses a row by.
// Separate from the token hash on purpose: the hash is a credential verifier
// and must not be handed to a client just so it can name a row.
func newPublicID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// backfillTokenIDs gives pre-v0.72.0 rows — including any inserted by hand
// with sqlite3 — a public id, so they appear in the management list and can be
// revoked from the UI rather than only from a shell.
func backfillTokenIDs(db *sql.DB) {
	rows, err := db.Query(`SELECT token FROM api_tokens WHERE token_id IS NULL OR token_id = ''`)
	if err != nil {
		return
	}
	var hashes []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err == nil {
			hashes = append(hashes, h)
		}
	}
	rows.Close()

	for _, h := range hashes {
		id, err := newPublicID()
		if err != nil {
			return
		}
		if _, err := db.Exec(`UPDATE api_tokens SET token_id = ? WHERE token = ?`, id, h); err != nil {
			log.Printf("tokens: could not backfill id for a token row: %v", err)
		}
	}
}

// tokenLastUsedResolution is how stale the recorded last-use may be. The
// figure is there to answer "is anything still using this token", which a
// minute's imprecision does not affect.
const tokenLastUsedResolution = time.Minute

// touchTokenLastUsed records that a scoped token authenticated a request, so
// the management list can show which tokens are live and which are forgotten.
//
// prev is the value already read by the caller's lookup, so the common case
// costs no extra query and no write at all: this runs on every request a token
// makes, and a token usually belongs to a job on a 10-second interval, so an
// unconditional UPDATE here would be a write per check per token.
//
// Best-effort: a failure must never fail the request that already succeeded.
func touchTokenLastUsed(db *sql.DB, tokenHash, prev string) {
	now := time.Now().UTC()
	if prev != "" {
		if t, err := time.Parse(time.RFC3339, prev); err == nil &&
			now.Sub(t) < tokenLastUsedResolution {
			return
		}
	}
	if _, err := db.Exec(`UPDATE api_tokens SET last_used_at = ? WHERE token = ?`,
		now.Format(time.RFC3339), tokenHash); err != nil {
		log.Printf("tokens: could not record last use: %v", err)
	}
}

func handleGetAPITokens(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := db.Query(`
SELECT COALESCE(token_id,''), service_name, COALESCE(label,''),
       COALESCE(created_at,''), COALESCE(last_used_at,'')
FROM api_tokens ORDER BY service_name COLLATE NOCASE, created_at`)
		if err != nil {
			log.Printf("handleGetAPITokens: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		defer rows.Close()

		out := []APIToken{}
		for rows.Next() {
			var t APIToken
			if err := rows.Scan(&t.ID, &t.ServiceName, &t.Label, &t.CreatedAt, &t.LastUsedAt); err != nil {
				continue
			}
			out = append(out, t)
		}
		if err := rows.Err(); err != nil {
			log.Printf("handleGetAPITokens rows: %v", err)
		}
		writeJSON(w, http.StatusOK, out)
	}
}

type createTokenRequest struct {
	ServiceName string `json:"service_name"`
	Label       string `json:"label"`
}

// handlePostAPIToken mints a scoped token and returns its plaintext exactly
// once. Only the SHA-256 is stored, so a lost token is replaced, not recovered
// — which is also why the response says so.
func handlePostAPIToken(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req createTokenRequest
		if !decodeJSONBody(w, r, maxConfigBody, &req) {
			return
		}
		req.ServiceName = strings.TrimSpace(req.ServiceName)
		req.Label = strings.TrimSpace(req.Label)

		if err := validateServiceName(req.ServiceName); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if len(req.Label) > 64 {
			writeError(w, http.StatusBadRequest, "Label must be 64 characters or fewer.")
			return
		}

		buf := make([]byte, tokenPlaintextBytes)
		if _, err := rand.Read(buf); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not generate a token.")
			return
		}
		plaintext := hex.EncodeToString(buf)

		id, err := newPublicID()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not generate a token.")
			return
		}

		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := db.Exec(`
INSERT INTO api_tokens (token, service_name, created_at, token_id, label)
VALUES (?, ?, ?, ?, ?)`,
			hashSessionToken(plaintext), req.ServiceName, now, id, nullIfEmpty(req.Label)); err != nil {
			log.Printf("handlePostAPIToken: %v", err)
			writeError(w, http.StatusInternalServerError, "Could not create the token.")
			return
		}

		// The service name, never the token — the audit log is readable by
		// anyone who can read the audit log.
		recordAudit(db, r, "api_token_create", req.ServiceName, true, "label="+req.Label)

		writeJSON(w, http.StatusCreated, map[string]any{
			"id":           id,
			"service_name": req.ServiceName,
			"label":        req.Label,
			"created_at":   now,
			// Shown once. Only the hash is stored.
			"token": plaintext,
			"note":  "Copy this now — it is stored hashed and cannot be shown again.",
		})
	}
}

func handleDeleteAPIToken(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(mux.Vars(r)["id"])
		if id == "" {
			writeError(w, http.StatusBadRequest, "A token id is required.")
			return
		}

		var service string
		if err := db.QueryRow(`SELECT service_name FROM api_tokens WHERE token_id = ?`, id).
			Scan(&service); err != nil {
			writeError(w, http.StatusNotFound, "No such token.")
			return
		}
		if _, err := db.Exec(`DELETE FROM api_tokens WHERE token_id = ?`, id); err != nil {
			log.Printf("handleDeleteAPIToken: %v", err)
			writeError(w, http.StatusInternalServerError, "Could not revoke the token.")
			return
		}
		recordAudit(db, r, "api_token_revoke", service, true, "")
		writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "id": id})
	}
}

// ---------------------------------------------------------------------------
// Session management
// ---------------------------------------------------------------------------
//
// Sessions last 30 days and, before v0.72.0, could only be ended by signing
// out on the device holding them — there was no way to see that an old laptop
// still had one, and no way to end it. A password change rotated them all,
// which is a blunt instrument for "I signed in at a friend's house once".
//
// These act only on the caller's own sessions. Ending someone *else's* session
// is account management and stays where it is: disable the account, or reset
// its password, both of which already revoke.

// SessionInfo is one of the caller's sessions.
type SessionInfo struct {
	ID        string `json:"id"`
	Current   bool   `json:"current"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt int64  `json:"expires_at"`
	LastSeen  int64  `json:"last_seen_at,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
	IP        string `json:"ip,omitempty"`
}

func backfillSessionIDs(db *sql.DB) {
	rows, err := db.Query(`SELECT token_hash FROM sessions WHERE session_id IS NULL OR session_id = ''`)
	if err != nil {
		return
	}
	var hashes []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err == nil {
			hashes = append(hashes, h)
		}
	}
	rows.Close()

	for _, h := range hashes {
		id, err := newPublicID()
		if err != nil {
			return
		}
		if _, err := db.Exec(`UPDATE sessions SET session_id = ? WHERE token_hash = ?`, id, h); err != nil {
			log.Printf("sessions: could not backfill id: %v", err)
		}
	}
}

// shortUserAgent keeps a recognisable fragment of the User-Agent — enough to
// tell a phone from a laptop — without storing the full fingerprinting string.
func shortUserAgent(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return ""
	}

	// The question this list answers is "which of my devices is this, and can
	// I stop worrying about it" — and a 140-character UA string answers it
	// worse than "Firefox on Android" does. The raw value is what is stored;
	// this is only how it is shown.
	//
	// Checked most-specific first, because these strings nest: Edge claims to
	// be Chrome, Chrome claims to be Safari, and nearly everything claims to
	// be Mozilla.
	browser := ""
	for _, c := range []struct{ needle, name string }{
		{"Edg/", "Edge"},
		{"OPR/", "Opera"},
		{"Vivaldi", "Vivaldi"},
		{"Brave", "Brave"},
		{"Firefox/", "Firefox"},
		{"Chrome/", "Chrome"},
		{"Safari/", "Safari"},
		{"curl/", "curl"},
		{"Wget/", "wget"},
		{"python-requests", "python-requests"},
		{"Go-http-client", "Go client"},
	} {
		if strings.Contains(ua, c.needle) {
			browser = c.name
			break
		}
	}

	platform := ""
	for _, c := range []struct{ needle, name string }{
		{"Android", "Android"},
		{"iPhone", "iPhone"},
		{"iPad", "iPad"},
		{"Mac OS X", "macOS"},
		{"Macintosh", "macOS"},
		{"Windows", "Windows"},
		{"CrOS", "ChromeOS"},
		{"Linux", "Linux"},
	} {
		if strings.Contains(ua, c.needle) {
			platform = c.name
			break
		}
	}

	switch {
	case browser != "" && platform != "":
		return browser + " on " + platform
	case browser != "":
		return browser
	case platform != "":
		return platform
	}
	// Something unrecognised: show it, but bounded — this string came off the
	// wire and is rendered in the dashboard.
	if len(ua) > 60 {
		return ua[:60] + "\u2026"
	}
	return ua
}

func handleGetSessions(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, _ := r.Context().Value(sessionUserKey).(string)
		if user == "" {
			// Basic Auth and the admin token authenticate without a session,
			// so there is nothing of the caller's to list.
			writeJSON(w, http.StatusOK, []SessionInfo{})
			return
		}

		currentHash := ""
		if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
			currentHash = hashSessionToken(c.Value)
		}

		rows, err := db.Query(`
SELECT token_hash, COALESCE(session_id,''), created_at, expires_at,
       COALESCE(last_seen_at,0), COALESCE(user_agent,''), COALESCE(created_ip,'')
FROM sessions WHERE username = ? COLLATE NOCASE ORDER BY created_at DESC`, user)
		if err != nil {
			log.Printf("handleGetSessions: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		defer rows.Close()

		out := []SessionInfo{}
		for rows.Next() {
			var s SessionInfo
			var hash string
			if err := rows.Scan(&hash, &s.ID, &s.CreatedAt, &s.ExpiresAt,
				&s.LastSeen, &s.UserAgent, &s.IP); err != nil {
				continue
			}
			s.Current = hash != "" && hash == currentHash
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			log.Printf("handleGetSessions rows: %v", err)
		}
		writeJSON(w, http.StatusOK, out)
	}
}

// handleDeleteSession revokes one of the caller's own sessions, or — with no
// id — every session except the one making the request.
func handleDeleteSession(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, _ := r.Context().Value(sessionUserKey).(string)
		if user == "" {
			writeError(w, http.StatusBadRequest, "Sign in to manage your sessions.")
			return
		}

		currentHash := ""
		if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
			currentHash = hashSessionToken(c.Value)
		}

		id := strings.TrimSpace(mux.Vars(r)["id"])
		if id == "" {
			// "Sign out everywhere else": the caller keeps the tab they are in.
			res, err := db.Exec(
				`DELETE FROM sessions WHERE username = ? COLLATE NOCASE AND token_hash <> ?`,
				user, currentHash)
			if err != nil {
				log.Printf("handleDeleteSession (all): %v", err)
				writeError(w, http.StatusInternalServerError, "Could not end those sessions.")
				return
			}
			n, _ := res.RowsAffected()
			recordAudit(db, r, "session_revoke_others", user, true, "")
			writeJSON(w, http.StatusOK, map[string]any{"revoked": n})
			return
		}

		// Scoped to the caller's own rows: the id is opaque, but a stolen one
		// must still not let its holder end somebody else's session.
		res, err := db.Exec(
			`DELETE FROM sessions WHERE session_id = ? AND username = ? COLLATE NOCASE`, id, user)
		if err != nil {
			log.Printf("handleDeleteSession: %v", err)
			writeError(w, http.StatusInternalServerError, "Could not end that session.")
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeError(w, http.StatusNotFound, "No such session.")
			return
		}
		recordAudit(db, r, "session_revoke", user, true, "")
		writeJSON(w, http.StatusOK, map[string]any{"revoked": 1, "id": id})
	}
}
