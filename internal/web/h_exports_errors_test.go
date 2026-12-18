// SPDX-License-Identifier: AGPL-3.0-only

package web_test

import (
	"context"
	"html"
	"strings"
	"testing"
	"time"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/store"
)

// K-18: the export page of a backup and GET /api/v1/backups/{id}/export
// show a viewer the short error of a failed preparation, with its code, and
// an error that an earlier version stored whole as SQS-B095: never the
// output of pg_restore, the name of the temporary database or the socket
// path.
func TestBackupExportPageShowsAShortError(t *testing.T) {
	a, srv, _ := jobsPanel(t)
	ctx := context.Background()
	fxViewer(t, a)
	l := fxLibrary(t, a, "apolo", core.StateActive)
	b := fxBackup(t, a, l.ID, core.BackupOK, core.VerifyL1OK, time.Now().Add(-time.Hour))
	st := a.Svc.Settings(ctx)
	st.ExperimentalExports = true
	if err := a.Svc.SaveSettings(ctx, audit.System, st); err != nil {
		t.Fatal(err)
	}
	eve, _ := jobsLogin(t, srv, "eve", fxViewerPass)
	sock := a.Cfg.PGSocket
	internals := []string{"sqsolve_export_w1", sock, ".s.PGSQL", "pg_restore: ", "sqsolve_admin"}
	const short = "SQS-B092 the backup could not be restored into the temporary database: pg_restore exited with code 1; its output is in the sqsolve log"
	const earlier = "SQS-B095 the error of this preparation was stored by an earlier version of sqsolve and is not shown; prepare the export again"
	for _, c := range []struct{ stored, shown string }{
		{short, short},
		{"SQS-R010 pg_restore failed: pg_restore exited with code 1: pg_restore: error: connection to server on socket \"" + sock +
			"/.s.PGSQL.5432\" failed: FATAL:  database \"sqsolve_export_w1\" does not exist", earlier},
	} {
		if _, err := a.DB.ExecContext(ctx, `DELETE FROM export_workspaces`); err != nil {
			t.Fatal(err)
		}
		if _, err := a.DB.ExecContext(ctx, `INSERT INTO export_workspaces(id, backup_id, db_name, job_id, state, error, created_at, expires_at)
			VALUES ('W1', ?, 'sqsolve_export_w1', '', 'failed', ?, ?, ?)`, b, c.stored, store.T(time.Now().Add(-time.Hour)), store.T(time.Now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
		page := html.UnescapeString(eve.page("/backups/" + b + "/export"))
		if !strings.Contains(page, "The last preparation failed: "+c.shown) || namesInternals(page, internals...) != "" {
			t.Errorf("the export page shows a viewer %q for %q, or names %q", c.shown, c.stored, namesInternals(page, internals...))
		}
		_, _, body := eve.do("GET", "/api/v1/backups/"+b+"/export", nil)
		if !strings.Contains(body, `"error": "`+c.shown+`"`) || namesInternals(body, internals...) != "" {
			t.Errorf("GET /api/v1/backups/{id}/export for a viewer, stored %q: names %q\n%s", c.stored, namesInternals(body, internals...), body)
		}
	}
}
