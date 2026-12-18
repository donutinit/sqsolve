// SPDX-License-Identifier: AGPL-3.0-only

package core_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/events"
	"github.com/donutinit/sqsolve/internal/execx"
	"github.com/donutinit/sqsolve/internal/jobs"
)

// syncBuffer is a log destination shared with the job goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// pgRestoreFailed is what a preparation whose pg_restore exited with code 1
// stores and shows.
const pgRestoreFailed = "SQS-B092 the backup could not be restored into the temporary database: pg_restore exited with code 1; its output is in the sqsolve log"

// K-18: a preparation of an export from a backup whose pg_restore fails
// stores in its workspace, which every reader sees (the export page,
// GET /api/v1/backups/{id}/export), and returns as the error of its job (its
// page, the job.failed event and the notifications) a short text with its
// code: neither the output of pg_restore, nor the name of the temporary
// database, nor the socket path. That output goes whole to the sqsolve log,
// with the workspace and the job. The temporary database is dropped and the
// "backup.export_prepare" entry gets its failed result with the code. First
// with a pg_restore that prints the arguments it got (the database and the
// socket, as a failed connection of the real one does), then with the real
// one on an archive cut short whose checksum the catalog and the manifest
// agree with.
func TestExportPreparationHidesThePgRestoreOutput(t *testing.T) {
	e := newQuietEnv(t)
	ctx := e.ctx
	l, pass := e.createActive("prepout")
	conn := e.connect(l.OwnerRole, pass, l.DBName)
	if _, err := conn.Exec(ctx, `INSERT INTO "Sm2TiItem"(project, payload) SELECT g % 50, jsonb_build_object('x', md5(g::text)) FROM generate_series(1, 50000) g`); err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx)
	e.firstBackup(l)
	e.quiesce()
	bj, err := e.svc.BackupNow(ctx, admin, l.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(bj, jobs.Succeeded)
	e.quiesce()
	b := e.okBackups(l.ID)[0]
	st := e.svc.Settings(ctx)
	st.ExperimentalExports = true
	if err := e.svc.SaveSettings(ctx, admin, st); err != nil {
		t.Fatal(err)
	}
	var logged syncBuffer
	savedLog := e.svc.Log
	e.svc.Log = slog.New(slog.NewTextHandler(&logged, nil))
	defer func() { e.svc.Log = savedLog }()

	prepareFails := func(t *testing.T, output string) {
		t.Helper()
		ws, j, err := e.svc.PrepareBackupExport(ctx, admin, b.ID)
		if err != nil {
			t.Fatal(err)
		}
		g := e.wait(j, jobs.Failed)
		e.quiesce()
		internals := []string{ws.DBName, e.c.SocketDir, ".s.PGSQL", "pg_restore: ", "sqsolve_admin"}
		hidden := func(what, text string) {
			t.Helper()
			for _, s := range internals {
				if strings.Contains(text, s) {
					t.Errorf("%s names %q: %s", what, s, text)
				}
			}
		}
		if g.ErrorCode != "SQS-B092" || g.ErrorDetail != pgRestoreFailed {
			t.Errorf("job error %s %q", g.ErrorCode, g.ErrorDetail)
		}
		got, _ := e.svc.BackupExportWorkspace(ctx, b.ID)
		if got == nil || got.ID != ws.ID || got.State != core.WorkspaceFailed || got.Error != pgRestoreFailed {
			t.Errorf("workspace %+v", got)
		}
		wj, _ := json.Marshal(got)
		hidden("the workspace in the API", string(wj))
		hidden("the job error", g.ErrorDetail)
		logs, _ := e.svc.Jobs.Logs(ctx, j.ID, 0)
		for _, line := range logs {
			hidden("the job log", line.Message)
		}
		for _, ev := range e.eventsOf(events.JobFailed, l.ID) {
			if ev.JobID == j.ID {
				hidden("the job.failed event", ev.Message)
				if !strings.Contains(ev.Message, pgRestoreFailed) {
					t.Errorf("job.failed event %q", ev.Message)
				}
			}
		}
		if e.db(ws.DBName) != nil {
			t.Errorf("the temporary database %s was left behind", ws.DBName)
		}
		log := logged.String()
		if !strings.Contains(log, "backup export: the preparation failed") || !strings.Contains(log, "workspace="+ws.ID) ||
			!strings.Contains(log, "job="+j.ID) || !strings.Contains(log, output) {
			t.Errorf("the sqsolve log does not have the whole cause %q:\n%s", output, log)
		}
		if es, outcomes := e.auditOf(b.ID, "backup.export_prepare", nil); !strings.HasSuffix(outcomes, "accepted failed") ||
			es[len(es)-1].Details["error_code"] != "SQS-B092" {
			t.Errorf("backup.export_prepare audit %s %+v", outcomes, es)
		}
	}

	t.Run("output with internal names", func(t *testing.T) {
		dir := t.TempDir()
		real := filepath.Join(e.c.BinDir, "pg_restore")
		script := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = --list ]; then exec \"" + real + "\" \"$@\"; fi\ndone\n" +
			"echo \"pg_restore: error: could not restore with $*\" >&2\nexit 1\n"
		if err := os.WriteFile(filepath.Join(dir, "pg_restore"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		saved := e.svc.Exec
		e.svc.Exec = execx.NewRunner(dir)
		defer func() { e.svc.Exec = saved }()
		prepareFails(t, "pg_restore: error: could not restore with --host="+e.c.SocketDir)
	})

	t.Run("archive cut short", func(t *testing.T) {
		abs := mustAbs(e.svc, b)
		full, err := os.ReadFile(abs)
		if err != nil {
			t.Fatal(err)
		}
		cut := full[:len(full)*6/10]
		if err := os.WriteFile(abs, cut, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(cut)
		hexSum := hex.EncodeToString(sum[:])
		mp := strings.TrimSuffix(abs, ".backup") + ".manifest.json"
		m, err := core.ReadManifest(mp)
		if err != nil {
			t.Fatal(err)
		}
		m.SHA256, m.Size = hexSum, int64(len(cut))
		mb, _ := json.Marshal(m)
		if err := os.WriteFile(mp, mb, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.DB.ExecContext(ctx, `UPDATE backups SET sha256 = ?, size_bytes = ? WHERE id = ?`, hexSum, len(cut), b.ID); err != nil {
			t.Fatal(err)
		}
		prepareFails(t, "pg_restore: error: ")
	})
}

// K-18: a workspace that an earlier version left failed keeps the whole
// error in the catalog (the output of pg_restore, or the message of
// PostgreSQL that names the temporary database); it is shown with SQS-B095
// instead. The texts stored now, and the public text of a failed connection
// that 1.2 already stored, are shown as they are.
func TestEarlierWorkspaceErrorsAreNotShown(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, _ := e.createActive("prepold")
	b := e.firstBackup(l)
	const legacy = "SQS-B095 the error of this preparation was stored by an earlier version of sqsolve and is not shown; prepare the export again"
	for stored, shown := range map[string]string{
		"SQS-R010 pg_restore failed: pg_restore exited with code 1: pg_restore: error: connection to server on socket \"/run/postgresql/.s.PGSQL.5432\" failed": legacy,
		"ERROR: database \"sqsolve_export_01jb7y6z\" already exists (SQLSTATE 42P04)":                                                                           legacy,
		"the connection to PostgreSQL failed (the cause is in the sqsolve log)":                                                                                 "the connection to PostgreSQL failed (the cause is in the sqsolve log)",
		"SQS-B022 not enough space on the database volume for the export workspace: 2.0 GB needed, 1.0 GB free":                                                 "SQS-B022 not enough space on the database volume for the export workspace: 2.0 GB needed, 1.0 GB free",
		pgRestoreFailed: pgRestoreFailed,
		"SQS-B093 the temporary database could not be created: PostgreSQL answered with SQLSTATE 42P04 (its message is in the sqsolve log)": "SQS-B093 the temporary database could not be created: PostgreSQL answered with SQLSTATE 42P04 (its message is in the sqsolve log)",
	} {
		if _, err := e.svc.DB.ExecContext(ctx, `DELETE FROM export_workspaces`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.DB.ExecContext(ctx, `INSERT INTO export_workspaces(id, backup_id, db_name, job_id, state, error, created_at, expires_at)
			VALUES ('W1', ?, 'sqsolve_export_w1', '', 'failed', ?, '2026-12-01T00:00:00Z', '2026-12-01T02:00:00Z')`, b.ID, stored); err != nil {
			t.Fatal(err)
		}
		if ws, err := e.svc.BackupExportWorkspace(ctx, b.ID); err != nil || ws.Error != shown {
			t.Errorf("stored %q: shown %+v %v", stored, ws, err)
		}
	}
}
