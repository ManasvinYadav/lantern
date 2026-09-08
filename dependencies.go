package main

import (
	"database/sql"
	"log"
	"net/http"
	"strings"

	"github.com/gorilla/mux"
)

// ---------------------------------------------------------------------------
// Service dependencies
// ---------------------------------------------------------------------------
//
// When the router goes down, everything behind it goes down, and Lantern used
// to say so fifteen times. The useful alert is the first one; the rest are
// noise that trains an operator to ignore the channel.
//
// A dependency names a service's parent. If the parent is down at the moment a
// child's own outage would alert, the child's alert is suppressed — the parent
// already said it. Nothing else changes: the child still records its status,
// still shows red on the dashboard, still counts against its own uptime. This
// is an alerting rule, not a status rule, because "is it up" and "should I be
// told" are different questions and conflating them would make the dashboard
// lie about the child.
//
// Deliberately one parent per service rather than a general graph. A homelab
// dependency is a chain — internet, router, host, container — and the moment
// it is a set, the suppression rule needs a policy (all parents? any?) that
// nobody wants to configure.

const dependencySchema = `
CREATE TABLE IF NOT EXISTS service_dependencies (
    service_name TEXT PRIMARY KEY,
    parent_name  TEXT NOT NULL,
    updated_at   DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_service_dependencies_parent
    ON service_dependencies(parent_name);
`

// maxDependencyDepth bounds the parent walk. A cycle is refused when the edge
// is written, but a database edited by hand can still contain one, and a
// background worker must not spin on it.
const maxDependencyDepth = 16

// parentOf returns a service's configured parent, or "" if it has none.
func parentOf(db *sql.DB, service string) string {
	var parent string
	if err := db.QueryRow(
		`SELECT parent_name FROM service_dependencies WHERE service_name = ? COLLATE NOCASE`,
		service).Scan(&parent); err != nil {
		return ""
	}
	return parent
}

// currentStatus reports a service's most recent recorded status, by insertion
// order — the same ordering the dampener uses, so a backfilled timestamp
// cannot reorder the answer.
func currentStatus(db *sql.DB, service string) string {
	var s string
	if err := db.QueryRow(
		`SELECT status FROM status_events WHERE service_name = ? ORDER BY id DESC LIMIT 1`,
		service).Scan(&s); err != nil {
		return ""
	}
	return s
}

// downstreamOfOutage reports whether any ancestor of service is currently
// down, which is the condition for suppressing service's own alert.
//
// Walks the chain rather than checking only the immediate parent: if the
// router is down and the host that depends on it is also down, a container on
// that host should still be suppressed, and its immediate parent being "down"
// is exactly what we would otherwise be alerting about.
func downstreamOfOutage(db *sql.DB, service string) (bool, string) {
	seen := map[string]bool{strings.ToLower(service): true}
	cur := service

	for i := 0; i < maxDependencyDepth; i++ {
		parent := parentOf(db, cur)
		if parent == "" {
			return false, ""
		}
		if seen[strings.ToLower(parent)] {
			log.Printf("dependencies: cycle detected at %q; stopping the walk", parent)
			return false, ""
		}
		seen[strings.ToLower(parent)] = true

		if currentStatus(db, parent) == "down" {
			return true, parent
		}
		cur = parent
	}
	log.Printf("dependencies: chain from %q exceeded %d levels; stopping the walk", service, maxDependencyDepth)
	return false, ""
}

// wouldCycle reports whether making parent the parent of service closes a
// loop. Checked when the edge is written, so the walk at alert time is a
// safeguard rather than the defence.
func wouldCycle(db *sql.DB, service, parent string) bool {
	if strings.EqualFold(service, parent) {
		return true
	}
	cur := parent
	for i := 0; i < maxDependencyDepth; i++ {
		next := parentOf(db, cur)
		if next == "" {
			return false
		}
		if strings.EqualFold(next, service) {
			return true
		}
		cur = next
	}
	// Too deep to prove acyclic: refuse rather than persist something the
	// alert-time walk will have to bail out of.
	return true
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

type dependencyRequest struct {
	Parent string `json:"parent"`
}

type dependencyResponse struct {
	ServiceName string `json:"service_name"`
	Parent      string `json:"parent"`
}

func handleGetServiceDependency(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSpace(mux.Vars(r)["name"])
		writeJSON(w, http.StatusOK, dependencyResponse{
			ServiceName: name,
			Parent:      parentOf(db, name),
		})
	}
}

// handlePutServiceDependency sets or clears a service's parent. An empty
// parent clears it, matching how alert routes are cleared.
func handlePutServiceDependency(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSpace(mux.Vars(r)["name"])
		if err := validateServiceName(name); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		var req dependencyRequest
		if !decodeJSONBody(w, r, maxConfigBody, &req) {
			return
		}
		parent := strings.TrimSpace(req.Parent)

		if parent == "" {
			if _, err := db.Exec(
				`DELETE FROM service_dependencies WHERE service_name = ? COLLATE NOCASE`, name); err != nil {
				log.Printf("handlePutServiceDependency delete: %v", err)
				writeError(w, http.StatusInternalServerError, "database error")
				return
			}
			recordAudit(db, r, "dependency_change", name, true, "cleared")
			writeJSON(w, http.StatusOK, dependencyResponse{ServiceName: name, Parent: ""})
			return
		}

		if err := validateServiceName(parent); err != nil {
			writeError(w, http.StatusBadRequest, "parent: "+err.Error())
			return
		}
		if wouldCycle(db, name, parent) {
			writeError(w, http.StatusConflict,
				"That would make a service depend on itself, directly or through its parents.")
			return
		}

		if _, err := db.Exec(`
INSERT INTO service_dependencies (service_name, parent_name, updated_at)
VALUES (?, ?, CURRENT_TIMESTAMP)
ON CONFLICT(service_name) DO UPDATE SET parent_name = excluded.parent_name,
                                        updated_at = CURRENT_TIMESTAMP`,
			name, parent); err != nil {
			log.Printf("handlePutServiceDependency upsert: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		recordAudit(db, r, "dependency_change", name, true, "parent="+parent)
		writeJSON(w, http.StatusOK, dependencyResponse{ServiceName: name, Parent: parent})
	}
}

// handleGetDependencies lists every configured edge, for the settings view.
func handleGetDependencies(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := db.Query(
			`SELECT service_name, parent_name FROM service_dependencies ORDER BY service_name COLLATE NOCASE`)
		if err != nil {
			log.Printf("handleGetDependencies: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		defer rows.Close()

		out := []dependencyResponse{}
		for rows.Next() {
			var d dependencyResponse
			if err := rows.Scan(&d.ServiceName, &d.Parent); err != nil {
				continue
			}
			out = append(out, d)
		}
		if err := rows.Err(); err != nil {
			log.Printf("handleGetDependencies rows: %v", err)
		}
		writeJSON(w, http.StatusOK, out)
	}
}
