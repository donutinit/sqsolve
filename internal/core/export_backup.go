// SPDX-License-Identifier: AGPL-3.0-only

package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/drp"
	"github.com/donutinit/sqsolve/internal/execx"
	"github.com/donutinit/sqsolve/internal/jobs"
	"github.com/donutinit/sqsolve/internal/pg"
	"github.com/donutinit/sqsolve/internal/store"
	"github.com/donutinit/sqsolve/internal/ulid"
)

// Export of .drp and .drx from a backup (docs 22 §7): a job restores the
// archive into a temporary database and, while that workspace lives, the
// export session reads it exactly like a live library. The library itself is
// never touched, so a single project or grade can be recovered from any
// backup without a restore.

// ExportWorkspaceTTL is how long a prepared workspace stays, counted from
// its last use.
const ExportWorkspaceTTL = 2 * time.Hour

// ErrExportNotReady is returned while no workspace is ready for the backup.
var ErrExportNotReady = errors.New("SQS-E007 the backup is not prepared for export; prepare it first")

// Workspace states.
const (
	WorkspacePreparing = "preparing"
	WorkspaceReady     = "ready"
	WorkspaceFailed    = "failed"
	WorkspaceClosed    = "closed"
)

// ExportWorkspace is the temporary database of a backup export.
type ExportWorkspace struct {
	ID        string    `json:"id"`
	BackupID  string    `json:"backup_id"`
	DBName    string    `json:"-"`
	JobID     string    `json:"job_id"`
	State     string    `json:"state"`
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Live reports whether the workspace is being prepared or ready, and not expired.
func (w *ExportWorkspace) Live(now time.Time) bool {
	return w != nil && (w.State == WorkspaceReady || w.State == WorkspacePreparing) && now.Before(w.ExpiresAt)
}

// ExportWorkspaceParams of backup.export.
type ExportWorkspaceParams struct {
	WorkspaceID string `json:"workspace_id"`
}

const workspaceCols = `id, backup_id, db_name, job_id, state, error, created_at, expires_at`

func scanWorkspace(row interface{ Scan(...any) error }) (*ExportWorkspace, error) {
	var w ExportWorkspace
	var created, expires string
	if err := row.Scan(&w.ID, &w.BackupID, &w.DBName, &w.JobID, &w.State, &w.Error, &created, &expires); err != nil {
		return nil, err
	}
	w.CreatedAt, w.ExpiresAt = store.ParseT(created), store.ParseT(expires)
	if w.State == WorkspaceFailed {
		w.Error = shownWorkspaceError(w.Error)
	}
	return &w, nil
}

// The error of a failed preparation is stored in its workspace, which every
// reader sees (the export page, GET /api/v1/backups/{id}/export), and is the
// error of its job (its page, the job.failed event): a short text with its
// code. The whole cause, with the output of pg_restore, the name of the
// temporary database or the socket path, goes only to the sqsolve log
// (docs 08 §5).

// errExportStopped is the error of a preparation cancelled while queued or
// while running, or cut by a stop of sqsolve.
var errExportStopped = errors.New("SQS-B094 the preparation of the export was cancelled or stopped before it finished")

// errWorkspaceCreate is the shown error of a temporary database that could
// not be created: the SQLSTATE of PostgreSQL's refusal, whose message can
// name the database, or the public text of a failed connection.
func errWorkspaceCreate(cause error) error {
	why := "the cause is in the sqsolve log"
	var pe *pgconn.PgError
	if text, hidden := pg.Public(cause); hidden {
		why = text
	} else if errors.As(cause, &pe) {
		why = "PostgreSQL answered with SQLSTATE " + pe.Code + " (its message is in the sqsolve log)"
	}
	return fmt.Errorf("SQS-B093 the temporary database could not be created: %s", why)
}

// errWorkspaceRestore is the shown error of a pg_restore into the temporary
// database that failed: its exit code, not its output. An error of sqsolve
// before pg_restore runs (the path of the backup, the program) is shown as
// it is.
func errWorkspaceRestore(cause error) error {
	var run *execx.Error
	if errors.As(cause, &run) {
		return fmt.Errorf("SQS-B092 the backup could not be restored into the temporary database: pg_restore exited with code %d; its output is in the sqsolve log", run.ExitCode)
	}
	text, _ := pg.Public(cause)
	return errors.New(text)
}

// shownWorkspaceError is the error of a failed workspace as it is shown.
// Versions before 1.3.0 stored the whole error of the temporary restore: the
// output of pg_restore (SQS-R010) or the message of PostgreSQL (with its
// SQLSTATE in parentheses), which can name the temporary database or the
// socket. Such a text is not shown; the texts stored now never have either
// form.
func shownWorkspaceError(stored string) string {
	if strings.HasPrefix(stored, "SQS-R010 ") || strings.Contains(stored, "(SQLSTATE ") {
		return "SQS-B095 the error of this preparation was stored by an earlier version of sqsolve and is not shown; prepare the export again"
	}
	return stored
}

// BackupExportWorkspace returns the latest workspace of a backup, or nil.
func (s *Service) BackupExportWorkspace(ctx context.Context, backupID string) (*ExportWorkspace, error) {
	w, err := scanWorkspace(s.DB.QueryRowContext(ctx, `SELECT `+workspaceCols+` FROM export_workspaces WHERE backup_id = ? ORDER BY created_at DESC LIMIT 1`, backupID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return w, store.ReadError(err)
}

func (s *Service) workspace(ctx context.Context, id string) (*ExportWorkspace, error) {
	w, err := scanWorkspace(s.DB.QueryRowContext(ctx, `SELECT `+workspaceCols+` FROM export_workspaces WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("SQS-E007 export space %s does not exist", id)
	}
	return w, err
}

// PrepareBackupExport enqueues the restore of a backup into a workspace. A
// workspace that is already live is returned as is.
func (s *Service) PrepareBackupExport(ctx context.Context, by audit.Actor, backupID string) (*ExportWorkspace, *jobs.Job, error) {
	if !s.Settings(ctx).ExperimentalExports {
		return nil, nil, ErrExportsDisabled
	}
	b, err := s.Backup(ctx, backupID)
	if err != nil {
		return nil, nil, err
	}
	if !b.Usable() {
		return nil, nil, errors.New("SQS-E005 the backup is not available (it failed or was deleted)")
	}
	// A workspace that cannot be read may be live: no second one is made.
	w, err := s.BackupExportWorkspace(ctx, backupID)
	if err != nil {
		return nil, nil, err
	}
	if w.Live(s.now()) {
		j, _ := s.Jobs.Get(ctx, w.JobID)
		return w, j, nil
	}
	w = &ExportWorkspace{ID: ulid.New(), BackupID: b.ID, State: WorkspacePreparing, CreatedAt: s.now(), ExpiresAt: s.now().Add(ExportWorkspaceTTL)}
	w.DBName = pg.ExportDB(ulid.Short(w.ID))
	// The row exists before the job: a dispatcher that starts the job at
	// once must find its workspace.
	_, err = s.DB.ExecContext(ctx, `INSERT INTO export_workspaces(`+workspaceCols+`) VALUES (?, ?, ?, '', ?, '', ?, ?)`,
		w.ID, w.BackupID, w.DBName, w.State, store.T(w.CreatedAt), store.T(w.ExpiresAt))
	if err != nil {
		return nil, nil, err
	}
	j, err := s.Jobs.Enqueue(ctx, JobBackupExport, b.LibraryID, ExportWorkspaceParams{WorkspaceID: w.ID}, by, jobs.Priority(50),
		jobs.Audited("backup.export_prepare", "backup", b.ID, map[string]any{"workspace": w.ID}))
	if err != nil {
		s.DB.ExecContext(context.WithoutCancel(ctx), `DELETE FROM export_workspaces WHERE id = ?`, w.ID)
		return nil, nil, err
	}
	if f := hookExportEnqueued.Load(); f != nil {
		(*f)(j.ID)
	}
	w.JobID = j.ID
	if _, err := s.DB.ExecContext(ctx, `UPDATE export_workspaces SET job_id = ? WHERE id = ?`, w.JobID, w.ID); err != nil {
		return nil, nil, err
	}
	return w, j, nil
}

func (s *Service) runBackupExport(ctx context.Context, r *jobs.Run) error {
	var p ExportWorkspaceParams
	r.Params(&p)
	w, err := s.workspace(ctx, p.WorkspaceID)
	if err != nil {
		return err
	}
	b, err := s.Backup(ctx, w.BackupID)
	if err != nil {
		return err
	}
	// fail stores shown, or the public text of cause, in the workspace and
	// returns it as the job's error; cause goes whole to the sqsolve log.
	fail := func(cause, shown error) error {
		c := context.WithoutCancel(ctx)
		s.PG.DropDatabase(c, w.DBName)
		switch {
		case ctx.Err() != nil:
			shown = errExportStopped
		case shown == nil:
			text, _ := pg.Public(cause)
			shown = errors.New(text)
		}
		if shown.Error() != cause.Error() {
			s.Log.Warn("backup export: the preparation failed", "workspace", w.ID, "job", r.Job.ID, "backup", b.ID, "err", cause)
		}
		s.DB.ExecContext(c, `UPDATE export_workspaces SET state = 'failed', error = ? WHERE id = ?`, shown.Error(), w.ID)
		return shown
	}
	if b.Status != BackupOK {
		return fail(fmt.Errorf("SQS-B021 the backup is not available (%s)", b.Status), nil)
	}
	if err := r.Step("space", func() error { return s.checkRestoreSpace(b, "the export workspace") }); err != nil {
		return fail(err, nil)
	}
	if err := r.Step("verify_l1", func() error { return s.verifyL1(ctx, b.ID) }); err != nil {
		return fail(err, nil)
	}
	r.Progress(15)
	var shown error
	err = r.Step("temporary_restore", func() error {
		if err := s.PG.CreateDatabase(ctx, w.DBName, pg.AdminRole); err != nil {
			shown = errWorkspaceCreate(err)
			return err
		}
		s.PG.SetDatabaseConnLimit(ctx, w.DBName, 4)
		if err := s.pgRestoreBackup(ctx, b, w.DBName, ""); err != nil {
			shown = errWorkspaceRestore(err)
			return err
		}
		return nil
	})
	if err != nil {
		return fail(err, shown)
	}
	expires := s.now().Add(ExportWorkspaceTTL)
	s.DB.ExecContext(ctx, `UPDATE export_workspaces SET state = 'ready', expires_at = ? WHERE id = ?`, store.T(expires), w.ID)
	r.Infof("Backup ready to export until %s", expires.In(s.Cfg.Location).Format("15:04"))
	return nil
}

// exportCancelled settles the workspace of an export job cancelled while it
// was queued: nothing was created for it, and a workspace left preparing
// would answer every new request with that job until it expired.
func (s *Service) exportCancelled(ctx context.Context, j *jobs.Job) {
	var p ExportWorkspaceParams
	if err := json.Unmarshal(j.Params, &p); err != nil || p.WorkspaceID == "" {
		return
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE export_workspaces SET state = 'failed', error = ? WHERE id = ? AND state = 'preparing'`,
		errExportStopped.Error(), p.WorkspaceID); err != nil {
		s.Log.Error("could not settle the workspace of a cancelled export; it expires in two hours", "workspace", p.WorkspaceID, "job", j.ID, "err", err)
	}
}

// OpenBackupExport opens an export session on the ready workspace of a
// backup and extends its life. The caller must Close the session.
func (s *Service) OpenBackupExport(ctx context.Context, backupID string) (*drp.Session, *ExportWorkspace, error) {
	if !s.Settings(ctx).ExperimentalExports {
		return nil, nil, ErrExportsDisabled
	}
	w, err := s.BackupExportWorkspace(ctx, backupID)
	if err != nil {
		return nil, nil, err
	}
	if w == nil || w.State != WorkspaceReady || !s.now().Before(w.ExpiresAt) {
		return nil, w, ErrExportNotReady
	}
	conn, err := s.PG.ConnectDB(ctx, w.DBName)
	if err != nil {
		return nil, w, fmt.Errorf("%w: %w", ErrExportUnavailable, err)
	}
	s.DB.ExecContext(ctx, `UPDATE export_workspaces SET expires_at = ? WHERE id = ?`, store.T(s.now().Add(ExportWorkspaceTTL)), w.ID)
	sess, err := drp.Open(ctx, conn)
	return sess, w, err
}

// CloseBackupExport drops the workspace of a backup, if any.
func (s *Service) CloseBackupExport(ctx context.Context, by audit.Actor, backupID string) error {
	w, err := s.BackupExportWorkspace(ctx, backupID)
	if err != nil || w == nil || w.State == WorkspaceClosed {
		return err
	}
	return s.Audit.Do(ctx, by, "backup.export_close", "backup", backupID, map[string]any{"workspace": w.ID}, func() error {
		return s.closeWorkspace(ctx, w)
	})
}

func (s *Service) closeWorkspace(ctx context.Context, w *ExportWorkspace) error {
	if err := s.PG.DropDatabase(ctx, w.DBName); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE export_workspaces SET state = 'closed' WHERE id = ?`, w.ID)
	return err
}

// PurgeExportWorkspaces drops the workspaces whose time ran out and returns
// how many it closed.
func (s *Service) PurgeExportWorkspaces(ctx context.Context) int {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+workspaceCols+` FROM export_workspaces WHERE state IN ('preparing', 'ready') AND expires_at < ?`, store.T(s.now()))
	if err != nil {
		return 0
	}
	var due []*ExportWorkspace
	for rows.Next() {
		if w, err := scanWorkspace(rows); err == nil {
			due = append(due, w)
		}
	}
	rows.Close()
	n := 0
	for _, w := range due {
		if s.closeWorkspace(ctx, w) == nil {
			n++
		}
	}
	return n
}

// AuditBackupExport records a download from a backup in the audit log. The
// download is not served when it returns an error (audit.ErrUnavailable).
func (s *Service) AuditBackupExport(ctx context.Context, by audit.Actor, b *Backup, sess *drp.Session, kind, id string, info *drp.ExportInfo) error {
	return s.Audit.Require(ctx, by, "backup.export", "backup", b.ID, audit.OK, map[string]any{
		"library_id": b.LibraryID, "kind": kind, "id": id, "name": info.Name, "files": info.Files, "bytes": info.Bytes,
		"fingerprint": sess.Fingerprint, "verified": sess.KnownOK, "notes": info.Notes,
	})
}
