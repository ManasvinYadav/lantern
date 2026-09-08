package main

import (
	"database/sql"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

// ---------------------------------------------------------------------------
// Retention rollups
// ---------------------------------------------------------------------------
//
// Retention used to be a straight delete: past LANTERN_RETENTION_DAYS, a
// service's history was gone, and with it any way to answer "what was our
// uptime last quarter". Keeping the raw rows instead is not an option — a
// service checked every 10 seconds writes 260k rows a month, per service.
//
// So: before the delete, fold each hour into one row. An hour becomes a count
// of checks by outcome plus a latency average, which is all an uptime figure
// or a long-range graph actually needs, at roughly 1/360th of the rows. The
// raw events still disappear on schedule; what survives is the shape of them.
//
// Rollups are computed from events that are *about to be* deleted, in the same
// hourly janitor pass, so the two can never disagree about what was covered.

const rollupSchema = `
CREATE TABLE IF NOT EXISTS status_rollups (
    service_name TEXT    NOT NULL,
    hour_start   TEXT    NOT NULL,
    up_count     INTEGER NOT NULL DEFAULT 0,
    down_count   INTEGER NOT NULL DEFAULT 0,
    degraded_count INTEGER NOT NULL DEFAULT 0,
    other_count  INTEGER NOT NULL DEFAULT 0,
    avg_latency_ms INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (service_name, hour_start)
);

CREATE INDEX IF NOT EXISTS idx_status_rollups_service
    ON status_rollups(service_name, hour_start);
`

// rollupRetentionDays is how long folded history is kept — two years, which
// makes "uptime last year" answerable while still bounding the table. At one
// row per service per hour that is ~17k rows per service, against the ~2.6M
// raw events the same period would have held at a 10s interval.
const rollupRetentionDays = 730

// rollupBefore folds every status_event older than cutoff into hourly rows.
//
// Idempotent: re-running over the same window recomputes the same aggregates
// and upserts them, so a janitor pass that fails halfway can simply run again.
// Called immediately before the matching DELETE, inside cleanupRetention.
func rollupBefore(db *sql.DB, cutoff time.Time) error {
	// strftime groups by hour in SQLite without pulling rows into Go. The
	// aggregate is computed and written in one statement per pass rather than
	// one per hour, because a month of backlog on first upgrade is otherwise
	// 720 round trips per service.
	_, err := db.Exec(`
INSERT INTO status_rollups
    (service_name, hour_start, up_count, down_count, degraded_count, other_count, avg_latency_ms)
SELECT
    service_name,
    strftime('%Y-%m-%dT%H:00:00Z', timestamp) AS hour_start,
    SUM(CASE WHEN status = 'up' THEN 1 ELSE 0 END),
    SUM(CASE WHEN status = 'down' THEN 1 ELSE 0 END),
    SUM(CASE WHEN status = 'degraded' THEN 1 ELSE 0 END),
    SUM(CASE WHEN status NOT IN ('up','down','degraded') THEN 1 ELSE 0 END),
    CAST(COALESCE(AVG(NULLIF(latency_ms, 0)), 0) AS INTEGER)
FROM status_events
WHERE timestamp < ?
GROUP BY service_name, hour_start
ON CONFLICT(service_name, hour_start) DO UPDATE SET
    up_count       = excluded.up_count,
    down_count     = excluded.down_count,
    degraded_count = excluded.degraded_count,
    other_count    = excluded.other_count,
    avg_latency_ms = excluded.avg_latency_ms`,
		cutoff.UTC().Format(time.RFC3339))
	return err
}

// purgeRollupsBefore drops rollups older than the long-term horizon. Without
// this the "cheap" table is still unbounded, just slowly.
func purgeRollupsBefore(db *sql.DB, cutoff time.Time) {
	if _, err := db.Exec(`DELETE FROM status_rollups WHERE hour_start < ?`,
		cutoff.UTC().Format("2006-01-02T15:00:00Z")); err != nil {
		log.Printf("rollup purge failed: %v", err)
	}
}

// RollupPoint is one hour of folded history, as the API reports it.
type RollupPoint struct {
	HourStart    string  `json:"hour_start"`
	UpCount      int     `json:"up_count"`
	DownCount    int     `json:"down_count"`
	DegradedCnt  int     `json:"degraded_count"`
	OtherCount   int     `json:"other_count"`
	AvgLatencyMs int     `json:"avg_latency_ms"`
	UptimePct    float64 `json:"uptime_pct"`
}

// fetchRollups returns a service's folded history, newest hour last.
func fetchRollups(db *sql.DB, service string, since time.Time, limit int) ([]RollupPoint, error) {
	rows, err := db.Query(`
SELECT hour_start, up_count, down_count, degraded_count, other_count, avg_latency_ms
FROM status_rollups
WHERE service_name = ? AND hour_start >= ?
ORDER BY hour_start ASC
LIMIT ?`, service, since.UTC().Format("2006-01-02T15:00:00Z"), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []RollupPoint{}
	for rows.Next() {
		var p RollupPoint
		if err := rows.Scan(&p.HourStart, &p.UpCount, &p.DownCount, &p.DegradedCnt,
			&p.OtherCount, &p.AvgLatencyMs); err != nil {
			continue
		}
		// Same convention as the live uptime figure: "up" over everything that
		// was actually a check. An hour with no checks reports 0 rather than
		// dividing by zero.
		total := p.UpCount + p.DownCount + p.DegradedCnt + p.OtherCount
		if total > 0 {
			p.UptimePct = float64(p.UpCount) / float64(total) * 100
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// handleGetRollups handles GET /api/services/{name}/rollups?days=N.
//
// Answers the question the retention window used to make unanswerable: what
// did this service's uptime look like over a range longer than the raw history
// is kept for.
func handleGetRollups(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSpace(mux.Vars(r)["name"])

		// Default a month; cap at the horizon the rollups themselves are kept
		// for, so a caller-supplied range can never ask for unbounded rows.
		days := 30
		if v := r.URL.Query().Get("days"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				days = n
			}
		}
		if days > rollupRetentionDays {
			days = rollupRetentionDays
		}

		since := time.Now().UTC().AddDate(0, 0, -days)
		// One row per hour, so the row cap follows from the day cap.
		points, err := fetchRollups(db, name, since, days*24+24)
		if err != nil {
			log.Printf("handleGetRollups: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"service_name": name,
			"days":         days,
			"points":       points,
		})
	}
}
