// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/store"
)

// K-15: a route that reads the catalog answers 500 when that read fails,
// because it is a failure of sqsolve and not a refusal of the request (422),
// and 404 with the code of what is missing for a library, backup, job or
// credential that does not exist (docs 10 §1). The routes are taken from
// Register, so a new route that is not listed here fails the test.

// routePattern matches the routes added in Register.
var routePattern = regexp.MustCompile(`m\.HandleFunc\("([A-Z]+ /api/v1/[^"]*)"`)

// registeredRoutes returns the method and pattern of every route of the
// API, as written in api.go.
func registeredRoutes(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("api.go")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range routePattern.FindAllStringSubmatch(string(src), -1) {
		out = append(out, m[1])
	}
	if len(out) < 30 {
		t.Fatalf("only %d routes found in api.go: %v", len(out), out)
	}
	return out
}

// routesWithoutCatalogRead never answer a problem for the catalog: health
// and the status answer states and counts (an unreadable catalog is part of
// them), and the version reads no table.
var routesWithoutCatalogRead = map[string]bool{
	"GET /api/v1/system/health":  true,
	"GET /api/v1/system/status":  true,
	"GET /api/v1/system/version": true,
}

const policyBody = `{"enabled":true,"mode":"cron","cron":"0 3 * * *","timezone":"UTC","keep_last":3,"min_verified":1}`

// catalogFailures holds, for every route that reads the catalog, the tables
// whose loss it must answer with 500. A table is lost by renaming it, so
// SQLite answers "no such table" to every read and write of it.
var catalogFailures = []struct {
	route, method, path, body string
	tables                    []string
}{
	{"GET /api/v1/libraries", "GET", "/api/v1/libraries", "", []string{"libraries"}},
	{"POST /api/v1/libraries", "POST", "/api/v1/libraries", `{"display_name":"New","slug":"new_lib"}`, []string{"libraries"}},
	{"GET /api/v1/libraries/{id}", "GET", "/api/v1/libraries/L1", "", []string{"libraries"}},
	{"PATCH /api/v1/libraries/{id}", "PATCH", "/api/v1/libraries/L1", `{"notes":"lost"}`, []string{"libraries"}},
	{"DELETE /api/v1/libraries/{id}", "DELETE", "/api/v1/libraries/L1", `{"confirm":"lib"}`, []string{"libraries", "jobs"}},
	{"POST /api/v1/libraries/{id}/maintenance", "POST", "/api/v1/libraries/L1/maintenance", `{"enabled":true}`, []string{"libraries"}},
	{"GET /api/v1/libraries/{id}/connection", "GET", "/api/v1/libraries/L1/connection", "", []string{"libraries", "library_credentials"}},
	{"POST /api/v1/libraries/{id}/connection/reveal", "POST", "/api/v1/libraries/L1/connection/reveal", "", []string{"libraries", "library_credentials"}},
	{"GET /api/v1/libraries/{id}/sessions", "GET", "/api/v1/libraries/L1/sessions", "", []string{"libraries"}},
	{"GET /api/v1/libraries/{id}/backup-policy", "GET", "/api/v1/libraries/L1/backup-policy", "", []string{"libraries", "backup_policies"}},
	{"PUT /api/v1/libraries/{id}/backup-policy", "PUT", "/api/v1/libraries/L1/backup-policy", policyBody, []string{"libraries", "backup_policies"}},
	{"GET /api/v1/libraries/{id}/backups", "GET", "/api/v1/libraries/L1/backups", "", []string{"libraries", "backups"}},
	{"POST /api/v1/libraries/{id}/backups", "POST", "/api/v1/libraries/L1/backups", "", []string{"libraries", "jobs"}},
	{"GET /api/v1/libraries/{id}/projects", "GET", "/api/v1/libraries/L1/projects", "", []string{"libraries"}},
	{"GET /api/v1/libraries/{id}/projects/{pid}/export", "GET", "/api/v1/libraries/L1/projects/P1/export", "", []string{"libraries"}},
	{"GET /api/v1/libraries/{id}/grades", "GET", "/api/v1/libraries/L1/grades", "", []string{"libraries"}},
	{"GET /api/v1/libraries/{id}/grades/{sid}/export", "GET", "/api/v1/libraries/L1/grades/S1/export", "", []string{"libraries"}},
	{"GET /api/v1/libraries/{id}/grades/albums/{vid}/export", "GET", "/api/v1/libraries/L1/grades/albums/V1/export", "", []string{"libraries"}},
	{"GET /api/v1/backups", "GET", "/api/v1/backups", "", []string{"backups"}},
	{"GET /api/v1/backups/{id}", "GET", "/api/v1/backups/B1", "", []string{"backups"}},
	{"POST /api/v1/backups/{id}/verify", "POST", "/api/v1/backups/B1/verify", "", []string{"backups", "jobs"}},
	{"POST /api/v1/backups/{id}/restore", "POST", "/api/v1/backups/B1/restore", `{"mode":"new","slug":"copy","display_name":"Copy"}`, []string{"backups", "libraries"}},
	{"POST /api/v1/backups/{id}/restore", "POST", "/api/v1/backups/B1/restore", `{"mode":"replace","confirm":"lib"}`, []string{"backups", "libraries", "jobs"}},
	{"GET /api/v1/backups/{id}/download", "GET", "/api/v1/backups/B1/download", "", []string{"backups"}},
	{"GET /api/v1/backups/{id}/export", "GET", "/api/v1/backups/B1/export", "", []string{"backups", "export_workspaces"}},
	{"POST /api/v1/backups/{id}/export", "POST", "/api/v1/backups/B1/export", "", []string{"backups", "export_workspaces"}},
	{"DELETE /api/v1/backups/{id}/export", "DELETE", "/api/v1/backups/B1/export", "", []string{"backups", "export_workspaces"}},
	{"GET /api/v1/backups/{id}/export/projects/{pid}", "GET", "/api/v1/backups/B1/export/projects/P1", "", []string{"backups", "export_workspaces"}},
	{"GET /api/v1/backups/{id}/export/grades/{sid}", "GET", "/api/v1/backups/B1/export/grades/S1", "", []string{"backups", "export_workspaces"}},
	{"GET /api/v1/backups/{id}/export/grades/albums/{vid}", "GET", "/api/v1/backups/B1/export/grades/albums/V1", "", []string{"backups", "export_workspaces"}},
	{"GET /api/v1/jobs", "GET", "/api/v1/jobs", "", []string{"jobs"}},
	{"GET /api/v1/jobs/{id}", "GET", "/api/v1/jobs/J1", "", []string{"jobs", "job_steps"}},
	{"GET /api/v1/jobs/{id}/logs", "GET", "/api/v1/jobs/J1/logs", "", []string{"jobs", "job_logs"}},
	{"POST /api/v1/jobs/{id}/cancel", "POST", "/api/v1/jobs/J1/cancel", "", []string{"jobs"}},
	{"GET /api/v1/events", "GET", "/api/v1/events", "", []string{"events"}},
	{"GET /api/v1/audit", "GET", "/api/v1/audit", "", []string{"audit_log"}},
}

const (
	l002 = "SQS-L002 library not found"
	l030 = "SQS-L030 credential not found"
	b001 = "SQS-B001 backup not found"
	j002 = "SQS-J002 job not found"
)

// notFoundCases holds, for every route that names a library, a backup, a
// job or a credential, a request for one that does not exist.
var notFoundCases = []struct {
	route, method, path, body, detail string
}{
	{"GET /api/v1/libraries/{id}", "GET", "/api/v1/libraries/NOPE", "", l002},
	{"PATCH /api/v1/libraries/{id}", "PATCH", "/api/v1/libraries/NOPE", `{"notes":"x"}`, l002},
	{"DELETE /api/v1/libraries/{id}", "DELETE", "/api/v1/libraries/NOPE", `{"confirm":"nope"}`, l002},
	{"POST /api/v1/libraries/{id}/maintenance", "POST", "/api/v1/libraries/NOPE/maintenance", `{"enabled":true}`, l002},
	{"GET /api/v1/libraries/{id}/connection", "GET", "/api/v1/libraries/NOPE/connection", "", l002},
	{"GET /api/v1/libraries/{id}/connection", "GET", "/api/v1/libraries/L1/connection?credential=NOPE", "", l030},
	{"GET /api/v1/libraries/{id}/connection", "GET", "/api/v1/libraries/L2/connection", "", l030},
	{"POST /api/v1/libraries/{id}/connection/reveal", "POST", "/api/v1/libraries/NOPE/connection/reveal", "", l002},
	{"POST /api/v1/libraries/{id}/connection/reveal", "POST", "/api/v1/libraries/L1/connection/reveal?credential=NOPE", "", l030},
	{"POST /api/v1/libraries/{id}/connection/reveal", "POST", "/api/v1/libraries/L2/connection/reveal", "", l030},
	{"GET /api/v1/libraries/{id}/sessions", "GET", "/api/v1/libraries/NOPE/sessions", "", l002},
	{"GET /api/v1/libraries/{id}/backup-policy", "GET", "/api/v1/libraries/NOPE/backup-policy", "", l002},
	{"PUT /api/v1/libraries/{id}/backup-policy", "PUT", "/api/v1/libraries/NOPE/backup-policy", policyBody, l002},
	{"GET /api/v1/libraries/{id}/backups", "GET", "/api/v1/libraries/NOPE/backups", "", l002},
	{"POST /api/v1/libraries/{id}/backups", "POST", "/api/v1/libraries/NOPE/backups", "", l002},
	{"GET /api/v1/libraries/{id}/projects", "GET", "/api/v1/libraries/NOPE/projects", "", l002},
	{"GET /api/v1/libraries/{id}/projects/{pid}/export", "GET", "/api/v1/libraries/NOPE/projects/P1/export", "", l002},
	{"GET /api/v1/libraries/{id}/grades", "GET", "/api/v1/libraries/NOPE/grades", "", l002},
	{"GET /api/v1/libraries/{id}/grades/{sid}/export", "GET", "/api/v1/libraries/NOPE/grades/S1/export", "", l002},
	{"GET /api/v1/libraries/{id}/grades/albums/{vid}/export", "GET", "/api/v1/libraries/NOPE/grades/albums/V1/export", "", l002},
	{"GET /api/v1/backups/{id}", "GET", "/api/v1/backups/NOPE", "", b001},
	{"POST /api/v1/backups/{id}/verify", "POST", "/api/v1/backups/NOPE/verify", "", b001},
	{"POST /api/v1/backups/{id}/restore", "POST", "/api/v1/backups/NOPE/restore", `{"mode":"new","slug":"copy","display_name":"Copy"}`, b001},
	{"POST /api/v1/backups/{id}/restore", "POST", "/api/v1/backups/NOPE/restore", `{"mode":"replace","confirm":"lib"}`, b001},
	{"GET /api/v1/backups/{id}/download", "GET", "/api/v1/backups/NOPE/download", "", b001},
	{"GET /api/v1/backups/{id}/export", "GET", "/api/v1/backups/NOPE/export", "", b001},
	{"POST /api/v1/backups/{id}/export", "POST", "/api/v1/backups/NOPE/export", "", b001},
	{"DELETE /api/v1/backups/{id}/export", "DELETE", "/api/v1/backups/NOPE/export", "", b001},
	{"GET /api/v1/backups/{id}/export/projects/{pid}", "GET", "/api/v1/backups/NOPE/export/projects/P1", "", b001},
	{"GET /api/v1/backups/{id}/export/grades/{sid}", "GET", "/api/v1/backups/NOPE/export/grades/S1", "", b001},
	{"GET /api/v1/backups/{id}/export/grades/albums/{vid}", "GET", "/api/v1/backups/NOPE/export/grades/albums/V1", "", b001},
	{"GET /api/v1/jobs/{id}", "GET", "/api/v1/jobs/NOPE", "", j002},
	{"GET /api/v1/jobs/{id}/logs", "GET", "/api/v1/jobs/NOPE/logs", "", j002},
	{"POST /api/v1/jobs/{id}/cancel", "POST", "/api/v1/jobs/NOPE/cancel", "", j002},
}

// catalogEnv is an API with a library L1 that has its owner credential C1 and
// a verified backup B1, a library L2 without credentials, a queued job J1 and
// the experimental export turned on, so that every route gets as far as the
// catalog read under test.
func catalogEnv(t *testing.T) *apiEnv {
	t.Helper()
	e := apiServer(t)
	e.seedLibrary(t, "L1", "lib", "Lib", core.StateActive)
	e.seedLibrary(t, "L2", "bare", "Bare", core.StateActive)
	e.seedCredential(t, "C1", "L1", "owner", "lib", "silver halide 400")
	e.seedBackup(t, "B1", "L1", core.BackupOK, time.Now().Add(-time.Hour))
	now := store.NowT()
	e.exec(t, `INSERT INTO jobs(id, type, library_id, state, scheduled_for, created_at, created_by_type) VALUES ('J1', 'backup.create', 'L1', 'queued', ?, ?, 'system')`, now, now)
	e.enableExports(t)
	return e
}

func TestAPIEveryRouteIsCovered(t *testing.T) {
	failing, missing := map[string]bool{}, map[string]bool{}
	for _, c := range catalogFailures {
		failing[c.route] = true
	}
	for _, c := range notFoundCases {
		missing[c.route] = true
	}
	for _, route := range registeredRoutes(t) {
		if routesWithoutCatalogRead[route] {
			continue
		}
		if !failing[route] {
			t.Errorf("%s: no case of a catalog that cannot be read", route)
		}
		if strings.Contains(route, "{id}") && !missing[route] {
			t.Errorf("%s: no case of what it names not existing", route)
		}
	}
}

func TestAPIRoutesWhenTheCatalogCannotBeRead(t *testing.T) {
	e := catalogEnv(t)
	for _, c := range catalogFailures {
		for _, table := range c.tables {
			what := c.method + " " + c.path + " " + c.body + " without " + table
			e.exec(t, `ALTER TABLE `+table+` RENAME TO gone`)
			r := e.call(t, c.method, c.path, e.admin, c.body, false)
			e.exec(t, `ALTER TABLE gone RENAME TO `+table)
			if r.status != 500 || r.problem.Status != 500 || r.problem.Title != "Internal Server Error" || r.problem.Type != "about:blank" ||
				r.problem.Code != "" || r.problem.Instance != c.path || !strings.Contains(r.problem.Detail, "no such table: "+table) {
				t.Errorf("%s: %d %s", what, r.status, r.body)
			}
			if strings.Contains(r.body, "silver") {
				t.Errorf("%s: the password went out: %s", what, r.body)
			}
		}
	}
	// No reveal was done without the catalog.
	for _, en := range e.entries(t, "L1") {
		if en.Action == "library.credential_reveal" {
			t.Errorf("a reveal was recorded: %+v", en)
		}
	}
}

func TestAPIRoutesForWhatDoesNotExist(t *testing.T) {
	e := catalogEnv(t)
	for _, c := range notFoundCases {
		what := c.method + " " + c.path + " " + c.body
		r := e.call(t, c.method, c.path, e.admin, c.body, false)
		wantProblem(t, what, r, 404, c.detail)
		if r.problem.Title != "Not Found" || r.problem.Type != "/docs/errors/"+c.detail[:8] || r.problem.Instance != strings.Split(c.path, "?")[0] {
			t.Errorf("%s: %+v", what, r.problem)
		}
	}
	for _, en := range append(e.entries(t, "L1"), e.entries(t, "L2")...) {
		if en.Action == "library.credential_reveal" {
			t.Errorf("a reveal was recorded: %+v", en)
		}
	}
}
