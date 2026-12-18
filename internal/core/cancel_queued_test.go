// SPDX-License-Identifier: AGPL-3.0-only

package core_test

import (
	"strings"
	"testing"
	"time"

	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/jobs"
)

// K-16: a queued job of any type can be cancelled from the panel and the
// API. A destructive job (restore by replacing, revert, recreate, move to
// the trash, recover from it, purge) cancelled before it starts leaves its
// library as it was: state, database, rows, roles, previous state and trash
// database; its own audit entry gets its result. The requests that prepared
// something when they were queued give it up: a library being created or
// restored as new is purged at once, its identifier free again, and the
// workspace of an export from a backup fails with SQS-B094, so a new
// preparation can be asked for at once instead of in two hours. A restart
// after the cancellations changes none of it.
func TestQueuedJobsCancelledBeforeTheyStart(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	// Libraries in the states each operation needs, while jobs still run.
	live, pass := e.createActive("cq_live")
	b := e.firstBackup(live)
	rj, err := e.svc.RestoreReplace(ctx, admin, b.ID, live.Slug, true)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(rj, jobs.Succeeded)
	// Reopened after the lock the replacement left (ADR 0031).
	if err := e.svc.ReopenAfterRestore(ctx, admin, live.ID, true); err != nil {
		t.Fatal(err)
	}
	live = e.lib(live.ID)
	if live.PrevDB == "" {
		t.Fatal("no previous state to revert to")
	}
	rows := e.count(live.OwnerRole, pass, live.DBName, "SM_Project")
	gone, _ := e.createActive("cq_gone")
	gb := e.firstBackup(gone)
	e.lose(gone, false)
	bin := e.trashed("cq_bin")
	st := e.svc.Settings(ctx)
	st.ExperimentalExports = true
	if err := e.svc.SaveSettings(ctx, admin, st); err != nil {
		t.Fatal(err)
	}
	e.quiesce()
	// From here on no job starts: every job below is cancelled while queued.
	e.svc.Jobs.Shutdown(10 * time.Second)

	type seen struct {
		state         core.State
		prev, trash   string
		prevExp       string
		updated       time.Time
		db, prevDB    bool
		trashDB       bool
		ownerCanLogin bool
	}
	look := func(l *core.Library) seen {
		t.Helper()
		g := e.lib(l.ID)
		s := seen{state: g.State, prev: g.PrevDB, trash: g.TrashDB, updated: g.UpdatedAt, db: e.db(g.DBName) != nil}
		if g.PrevExpiresAt != nil {
			s.prevExp = g.PrevExpiresAt.String()
		}
		if g.PrevDB != "" {
			s.prevDB = e.db(g.PrevDB) != nil
		}
		if g.TrashDB != "" {
			s.trashDB = e.db(g.TrashDB) != nil
		}
		if ok, _ := e.svc.PG.RoleExists(ctx, g.OwnerRole); ok {
			s.ownerCanLogin = e.canLogin(g.OwnerRole)
		}
		return s
	}
	cancelQueued := func(what string, j *jobs.Job, err error) *jobs.Job {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if g, _ := e.svc.Jobs.Get(ctx, j.ID); g.State != jobs.Queued || !g.Cancellable {
			t.Fatalf("%s: not a queued job that can be cancelled: %+v", what, g)
		}
		if err := e.svc.Jobs.Cancel(ctx, j.ID); err != nil {
			t.Fatalf("cancel %s: %v", what, err)
		}
		g, _ := e.svc.Jobs.Get(ctx, j.ID)
		if g.State != jobs.Cancelled || g.StartedAt != nil {
			t.Fatalf("%s after the cancel: %+v", what, g)
		}
		if steps, _ := e.svc.Jobs.Steps(ctx, j.ID); len(steps) != 0 {
			t.Fatalf("%s ran steps: %+v", what, steps)
		}
		return g
	}

	liveBefore, goneBefore, binBefore := look(live), look(gone), look(bin)
	j, err := e.svc.RestoreReplace(ctx, admin, b.ID, live.Slug, true)
	cancelQueued("restore by replacing", j, err)
	j, err = e.svc.Revert(ctx, admin, live.ID, live.Slug)
	cancelQueued("revert", j, err)
	j, err = e.svc.Trash(ctx, admin, live.ID, live.Slug)
	cancelQueued("move to the trash", j, err)
	j, err = e.svc.Recreate(ctx, admin, gone.ID, gb.ID, gone.Slug)
	cancelQueued("recreate", j, err)
	j, err = e.svc.Purge(ctx, admin, bin.ID, bin.Slug)
	cancelQueued("purge", j, err)
	j, err = e.svc.RestoreFromTrash(ctx, admin, bin.ID)
	cancelQueued("recover from the trash", j, err)

	untouched := func() {
		t.Helper()
		for _, c := range []struct {
			l      *core.Library
			before seen
		}{{live, liveBefore}, {gone, goneBefore}, {bin, binBefore}} {
			if got := look(c.l); got != c.before {
				t.Fatalf("%s changed: %+v, before %+v", c.l.Slug, got, c.before)
			}
		}
		if n := e.count(live.OwnerRole, pass, live.DBName, "SM_Project"); n != rows {
			t.Fatalf("%s has %d rows, had %d", live.Slug, n, rows)
		}
	}
	untouched()
	if liveBefore.state != core.StateActive || !liveBefore.db || !liveBefore.prevDB || goneBefore.state != core.StateMissing || goneBefore.db ||
		binBefore.state != core.StateTrashed || !binBefore.trashDB {
		t.Fatalf("the libraries are not in the states the test needs: %+v %+v %+v", liveBefore, goneBefore, binBefore)
	}
	// The job's own entry records that it ended cancelled.
	if es, outcomes := e.auditOf(live.ID, "restore.replace", nil); outcomes != "accepted ok accepted failed" || es[3].Details["state"] != string(jobs.Cancelled) {
		t.Fatalf("restore.replace audit %s %+v", outcomes, es)
	}

	// A creation cancelled while queued: the library is purged at once and
	// nothing was created on the server; its identifier can be used again.
	nl, nj, err := e.svc.CreateLibrary(ctx, admin, core.CreateInput{DisplayName: "Never", Slug: "cq_new"})
	cancelQueued("create", nj, err)
	cl, cj, err := e.svc.RestoreAsNew(ctx, admin, b.ID, "cq_copy", "Copy")
	cancelQueued("restore as new", cj, err)
	for _, l := range []*core.Library{nl, cl} {
		g := e.lib(l.ID)
		if g.State != core.StatePurged || g.PurgedAt == nil || !strings.HasSuffix(g.Notes, "[creation cancelled before it started]") {
			t.Fatalf("%s after its cancelled creation: %+v", l.Slug, g)
		}
		if ok, _ := e.svc.PG.RoleExists(ctx, l.OwnerRole); ok || e.db(l.DBName) != nil {
			t.Fatalf("%s: a role or a database exists for a creation that never ran", l.Slug)
		}
		if err := e.svc.SlugAvailable(ctx, l.Slug); err != nil {
			t.Fatalf("%s: the identifier stays taken: %v", l.Slug, err)
		}
	}
	if _, outcomes := e.auditOf(nl.ID, "library.create", nil); outcomes != "accepted failed" {
		t.Fatalf("library.create audit %s", outcomes)
	}

	// An export cancelled while queued: its workspace fails with SQS-B094
	// and the next request prepares a new one.
	ws, xj, err := e.svc.PrepareBackupExport(ctx, admin, b.ID)
	cancelQueued("prepare an export", xj, err)
	if got, _ := e.svc.BackupExportWorkspace(ctx, b.ID); got.ID != ws.ID || got.State != core.WorkspaceFailed ||
		got.Error != "SQS-B094 the preparation of the export was cancelled or stopped before it finished" {
		t.Fatalf("workspace of a cancelled export: %+v", got)
	}
	ws2, xj2, err := e.svc.PrepareBackupExport(ctx, admin, b.ID)
	if err != nil || ws2.ID == ws.ID || xj2.ID == xj.ID || ws2.State != core.WorkspacePreparing {
		t.Fatalf("a new preparation after a cancelled one: %v %+v", err, ws2)
	}
	cancelQueued("prepare the export again", xj2, nil)

	// A restart: reconciliation finds nothing to do with any of it.
	e.svc.Reconcile(ctx, nil)
	untouched()
	for _, l := range []*core.Library{nl, cl} {
		if g := e.lib(l.ID); g.State != core.StatePurged {
			t.Fatalf("%s after a restart: %s", l.Slug, g.State)
		}
	}
}
