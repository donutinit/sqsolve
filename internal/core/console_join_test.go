// SPDX-License-Identifier: AGPL-3.0-only

package core_test

import (
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/events"
	"github.com/donutinit/sqsolve/internal/jobs"
	"github.com/donutinit/sqsolve/internal/scheduler"
	"github.com/donutinit/sqsolve/internal/store"
)

// console opens the catalog of e the way `sqsolve restore` does from the
// console of the container: its own connection to the SQLite file and a job
// manager that runs no jobs.
func (e *env) console() *core.Service {
	e.t.Helper()
	db, err := store.Open(e.ctx, filepath.Join(e.svc.Cfg.AppDir, "s.db"), "")
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { db.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ev := events.NewRecorder(db, events.NewBus(), log)
	jm := jobs.NewManager(db, ev, events.NewBus(), log, 2, 1)
	s := &core.Service{Cfg: e.svc.Cfg, DB: db, PG: e.svc.PG, Exec: e.svc.Exec, Box: e.svc.Box, Jobs: jm,
		Sched: scheduler.New(db, jm, ev, log), Events: ev, Audit: audit.New(db), Log: log, InstanceID: e.svc.InstanceID}
	s.Register()
	return s
}

// K-03, ADR 0032: while the server runs a replacement (held inside its
// backup before the restore), the same replacement asked from the console
// joins it instead of queuing a second job, and the other choice for the
// open sessions is refused with SQS-J005. Only one backup before the
// replacement is taken.
func TestConsoleReplaceJoinsTheJobTheServerRuns(t *testing.T) {
	e := newQuietEnv(t)
	ctx := e.ctx
	l, _ := e.createActive("cons_join")
	b := e.firstBackup(l)
	e.quiesce()
	con := e.console()

	h := holdNextBackup()
	defer h.remove()
	defer h.release()
	r1, err := e.svc.RestoreReplace(ctx, admin, b.ID, l.Slug, true)
	if err != nil {
		t.Fatal(err)
	}
	h.wait(t)
	same, err := con.RestoreReplace(ctx, audit.CLI, b.ID, l.Slug, true)
	if err != nil || same.ID != r1.ID || same.State != jobs.Running {
		t.Fatalf("the same replacement from the console while the server runs it: %+v %v", same, err)
	}
	_, err = con.RestoreReplace(ctx, audit.CLI, b.ID, l.Slug, false)
	if !errors.Is(err, jobs.ErrConflict) || err.Error() != "SQS-J005 another job of this type is already queued or running for this library with different parameters; wait for it or cancel it (job "+r1.ID+")" {
		t.Fatalf("the other choice for the open sessions from the console: %v", err)
	}
	h.release()
	e.wait(r1, jobs.Succeeded)
	list, err := e.svc.Jobs.List(ctx, jobs.Filter{LibraryID: l.ID, Type: core.JobRestoreReplace})
	if err != nil || len(list) != 1 {
		t.Fatalf("%d replacements (%v)", len(list), err)
	}
	n := 0
	bs, _ := e.svc.Backups(ctx, core.BackupFilter{LibraryID: l.ID, Statuses: []string{core.BackupOK}})
	for _, x := range bs {
		if x.Kind == core.KindPreRestore && x.SourceDB == l.DBName {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d backups before the replacement", n)
	}
}
