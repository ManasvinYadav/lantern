package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Two-factor authentication (TOTP, RFC 6238)
// ---------------------------------------------------------------------------
//
// A password is the only thing between a stolen credential and every service
// on the network Lantern can see — the container list, the internal hostnames
// its HTTP monitors probe, the webhook URLs, the Docker restart endpoint. On
// an installation that is reachable from outside the LAN, that is worth a
// second factor.
//
// Implemented here rather than pulled in: TOTP is HMAC-SHA1 over a counter and
// three lines of truncation, all of it in the standard library. A dependency
// would be more code to audit than the algorithm.
//
// Enrolment is deliberately two steps — POST /api/auth/totp returns a secret
// and its otpauth:// URI but does not enable anything; PUT with a working code
// is what turns it on. Enabling on the first call would let a mistyped scan
// lock the account out, and the operator would find out at their next login.
//
// Deliberately no recovery codes. The escape hatch is LANTERN_DISABLE_TOTP=1
// on the process, because whoever runs Lantern already has the host — a set of
// codes to store somewhere would be a second secret to lose, protecting
// against a case that cannot happen for a self-hosted service.

const totpSchema = `
CREATE TABLE IF NOT EXISTS user_totp (
    username     TEXT PRIMARY KEY,
    secret       TEXT NOT NULL,
    enabled      INTEGER NOT NULL DEFAULT 0,
    confirmed_at DATETIME
);
`

const (
	// totpSecretBytes is 20, the SHA-1 block size RFC 4226 recommends, and
	// what every authenticator app expects.
	totpSecretBytes = 20
	totpDigits      = 6
	totpPeriod      = 30 * time.Second
	// totpSkew accepts the adjacent steps either side of now. Phone clocks
	// drift, and one step is 30 seconds; rejecting a code the user can see on
	// their screen is the fastest way to make them turn 2FA off.
	totpSkew = 1
)

// totpDisabled is the operator's way back in after losing an authenticator.
// Read once at startup: flipping it at runtime would be a way to bypass 2FA
// without restarting, which rather defeats it.
var totpDisabled = func() bool {
	if os.Getenv("LANTERN_DISABLE_TOTP") != "" {
		log.Printf("LANTERN_DISABLE_TOTP is set: two-factor authentication is bypassed for every account")
		return true
	}
	return false
}()

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// totpCodeAt computes the code for one time step.
func totpCodeAt(secret []byte, t time.Time) string {
	counter := uint64(t.Unix()) / uint64(totpPeriod.Seconds())
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], counter)

	mac := hmac.New(sha1.New, secret)
	mac.Write(buf[:])
	sum := mac.Sum(nil)

	// RFC 4226 dynamic truncation: the low nibble of the last byte picks the
	// offset of the 4 bytes to read, and the top bit of those is masked off so
	// the result is unambiguously positive.
	offset := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[offset]&0x7f) << 24) |
		(uint32(sum[offset+1]) << 16) |
		(uint32(sum[offset+2]) << 8) |
		uint32(sum[offset+3])

	mod := uint32(1)
	for i := 0; i < totpDigits; i++ {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", totpDigits, code%mod)
}

// totpVerify reports whether code is valid for secret right now, allowing
// totpSkew steps of clock drift either way.
func totpVerify(secretB32, code string) bool {
	code = strings.TrimSpace(code)
	if len(code) != totpDigits {
		return false
	}
	secret, err := totpEncoding.DecodeString(strings.ToUpper(strings.TrimSpace(secretB32)))
	if err != nil || len(secret) == 0 {
		return false
	}
	now := time.Now()
	for i := -totpSkew; i <= totpSkew; i++ {
		want := totpCodeAt(secret, now.Add(time.Duration(i)*totpPeriod))
		// Constant time so a wrong code cannot be narrowed digit by digit.
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			return true
		}
	}
	return false
}

// totpSecretFor returns a user's stored secret and whether 2FA is switched on.
func totpSecretFor(db *sql.DB, username string) (secret string, enabled bool) {
	var on int
	if err := db.QueryRow(
		`SELECT secret, enabled FROM user_totp WHERE username = ? COLLATE NOCASE`,
		username).Scan(&secret, &on); err != nil {
		return "", false
	}
	return secret, on == 1
}

// totpRequired reports whether this account must present a code to log in.
func totpRequired(db *sql.DB, username string) bool {
	if totpDisabled {
		return false
	}
	_, enabled := totpSecretFor(db, username)
	return enabled
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

type totpStatusResponse struct {
	Enabled bool   `json:"enabled"`
	Pending bool   `json:"pending"`
	Bypass  bool   `json:"bypassed"`
	Secret  string `json:"secret,omitempty"`
	URI     string `json:"otpauth_uri,omitempty"`
}

// handleGetTOTP reports the caller's own 2FA state. Never returns the secret
// of an already-enabled enrolment: once it is on, the secret has served its
// purpose and re-showing it would turn a borrowed session into a permanent
// second factor of the attacker's own.
func handleGetTOTP(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, _ := r.Context().Value(sessionUserKey).(string)
		if user == "" {
			writeError(w, http.StatusUnauthorized, "Sign in first.")
			return
		}
		secret, enabled := totpSecretFor(db, user)
		writeJSON(w, http.StatusOK, totpStatusResponse{
			Enabled: enabled,
			Pending: secret != "" && !enabled,
			Bypass:  totpDisabled,
		})
	}
}

// handlePostTOTP starts enrolment: mints a secret and hands back the
// otpauth:// URI to scan. Does not enable anything — see handlePutTOTP.
func handlePostTOTP(db *sql.DB, cfg *Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, _ := r.Context().Value(sessionUserKey).(string)
		if user == "" {
			writeError(w, http.StatusUnauthorized, "Sign in first.")
			return
		}
		if _, enabled := totpSecretFor(db, user); enabled {
			writeError(w, http.StatusConflict,
				"Two-factor authentication is already on for this account. Turn it off before enrolling again.")
			return
		}

		buf := make([]byte, totpSecretBytes)
		if _, err := rand.Read(buf); err != nil {
			log.Printf("handlePostTOTP: %v", err)
			writeError(w, http.StatusInternalServerError, "Could not generate a secret.")
			return
		}
		secret := totpEncoding.EncodeToString(buf)

		// Replaces any half-finished enrolment: a user who scanned a code and
		// never confirmed it should be able to start over.
		if _, err := db.Exec(`
INSERT INTO user_totp (username, secret, enabled, confirmed_at) VALUES (?, ?, 0, NULL)
ON CONFLICT(username) DO UPDATE SET secret = excluded.secret, enabled = 0, confirmed_at = NULL`,
			user, secret); err != nil {
			log.Printf("handlePostTOTP store: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}

		// The issuer is what the authenticator app shows next to the code, so
		// an operator with two Lanterns can tell them apart by their status
		// page titles.
		issuer := "Lantern"
		var title sql.NullString
		if err := db.QueryRow(`SELECT title FROM status_page_branding WHERE id = 1`).Scan(&title); err == nil {
			if t := strings.TrimSpace(title.String); t != "" {
				issuer = t
			}
		}
		uri := fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s&algorithm=SHA1&digits=%d&period=%d",
			url.PathEscape(issuer), url.PathEscape(user), secret, url.QueryEscape(issuer),
			totpDigits, int(totpPeriod.Seconds()))

		recordAudit(db, r, "totp_enroll_start", user, true, "")
		writeJSON(w, http.StatusOK, totpStatusResponse{
			Enabled: false,
			Pending: true,
			Bypass:  totpDisabled,
			Secret:  secret,
			URI:     uri,
		})
	}
}

type totpConfirmRequest struct {
	Code string `json:"code"`
}

// handlePutTOTP confirms an enrolment with a working code and switches 2FA on.
func handlePutTOTP(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, _ := r.Context().Value(sessionUserKey).(string)
		if user == "" {
			writeError(w, http.StatusUnauthorized, "Sign in first.")
			return
		}
		secret, enabled := totpSecretFor(db, user)
		if secret == "" {
			writeError(w, http.StatusBadRequest, "Start enrolment first.")
			return
		}
		if enabled {
			writeJSON(w, http.StatusOK, totpStatusResponse{Enabled: true, Bypass: totpDisabled})
			return
		}

		var req totpConfirmRequest
		if !decodeJSONBody(w, r, 1024, &req) {
			return
		}
		if !totpVerify(secret, req.Code) {
			recordAudit(db, r, "totp_enroll_confirm", user, false, "code did not verify")
			writeError(w, http.StatusUnauthorized,
				"That code did not match. Check your device's clock is correct and try the next one.")
			return
		}

		if _, err := db.Exec(
			`UPDATE user_totp SET enabled = 1, confirmed_at = CURRENT_TIMESTAMP WHERE username = ? COLLATE NOCASE`,
			user); err != nil {
			log.Printf("handlePutTOTP enable: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		recordAudit(db, r, "totp_enroll_confirm", user, true, "enabled")
		writeJSON(w, http.StatusOK, totpStatusResponse{Enabled: true, Bypass: totpDisabled})
	}
}

type totpDisableRequest struct {
	Password string `json:"password"`
	Code     string `json:"code"`
}

// handleDeleteTOTP turns 2FA off for the caller's own account.
//
// Requires the current password *and* a current code: a borrowed session is
// exactly the thing the second factor exists to stop, so it must not be enough
// on its own to remove it.
func handleDeleteTOTP(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, _ := r.Context().Value(sessionUserKey).(string)
		if user == "" {
			writeError(w, http.StatusUnauthorized, "Sign in first.")
			return
		}
		secret, enabled := totpSecretFor(db, user)

		var req totpDisableRequest
		if !decodeJSONBody(w, r, 1024, &req) {
			return
		}

		if enabled {
			if _, ok := verifyCredentials(db, user, req.Password); !ok {
				recordAudit(db, r, "totp_disable", user, false, "password did not verify")
				writeError(w, http.StatusUnauthorized, "That password is not correct.")
				return
			}
			if !totpVerify(secret, req.Code) {
				recordAudit(db, r, "totp_disable", user, false, "code did not verify")
				writeError(w, http.StatusUnauthorized, "That code did not match.")
				return
			}
		}

		if _, err := db.Exec(`DELETE FROM user_totp WHERE username = ? COLLATE NOCASE`, user); err != nil {
			log.Printf("handleDeleteTOTP: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		recordAudit(db, r, "totp_disable", user, true, "")
		writeJSON(w, http.StatusOK, totpStatusResponse{Enabled: false, Bypass: totpDisabled})
	}
}

// totpChallengeStatus is the HTTP status a login returns when the password was
// right but a code is still needed. 401 would be indistinguishable from a bad
// password to the UI; 428 Precondition Required says exactly what it means.
const totpChallengeStatus = http.StatusPreconditionRequired
