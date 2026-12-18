// SPDX-License-Identifier: AGPL-3.0-only

package core_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/jobs"
	"github.com/donutinit/sqsolve/internal/pg"
	"github.com/donutinit/sqsolve/internal/secrets"
	"github.com/donutinit/sqsolve/internal/store"
)

// refusedLogin fails the test unless role cannot log in to db because it is
// NOLOGIN, which is what a Resolve trying to reconnect gets.
func (e *env) refusedLogin(role string, pass secrets.String, db string) {
	e.t.Helper()
	conn, err := e.c.ConnectTCP(e.ctx, role, pass, db)
	if err == nil {
		conn.Close(e.ctx)
		e.t.Fatalf("%s logged in to %s while the library is locked", role, db)
	}
	if !strings.Contains(err.Error(), "is not permitted to log in") {
		e.t.Fatalf("%s on %s: want a NOLOGIN refusal, got %v", role, db, err)
	}
}

// revokedStays fails the test if a revoked member can log in to db.
func (e *env) revokedStays(role string, pass secrets.String, db string) {
	e.t.Helper()
	conn, err := e.c.ConnectTCP(e.ctx, role, pass, db)
	if err == nil {
		conn.Close(e.ctx)
		e.t.Fatalf("the revoked role %s logged in to %s", role, db)
	}
	if !strings.Contains(err.Error(), "is not permitted to log in") && !strings.Contains(err.Error(), "pg_hba.conf rejects connection") {
		e.t.Fatalf("%s on %s: %v", role, db, err)
	}
	pool, err := e.svc.PG.Pool()
	if err != nil {
		e.t.Fatal(err)
	}
	var login bool
	if err := pool.QueryRow(e.ctx, `SELECT rolcanlogin FROM pg_roles WHERE rolname = $1`, role).Scan(&login); err != nil || login {
		e.t.Fatalf("the revoked role %s has LOGIN %v (%v)", role, login, err)
	}
}

func (e *env) lockedBy(id string, j *jobs.Job) *core.Library {
	e.t.Helper()
	l, err := e.svc.Library(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	if l.State != core.StateMaintenance || l.RestoreLockJob != j.ID || l.RestoreLockType != j.Type || l.RestoreLockAt == nil ||
		!l.RestoreLocked() || l.StatusLabel() != "Locked after restore" {
		e.t.Fatalf("not locked by %s %s: %+v", j.Type, j.ID, l)
	}
	return l
}

// T-05 (ADR 0031): after a restore by replacing or a revert the library stays
// locked: a workstation that kept the project open loses its session and
// cannot log in again, so it cannot save its old changes into the restored
// data, until an administrator reopens the library confirming that every
// workstation closed its projects. Revoked members stay revoked, a restart
// keeps the lock and backups go on meanwhile.
func TestReplaceAndRevertLockTheLibraryUntilReopened(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, pass := e.createActive("lock_lib")
	base := e.firstBackup(l)
	ana, err := e.svc.AddMember(ctx, admin, l.ID, "ana")
	if err != nil {
		t.Fatal(err)
	}
	anaPass, _ := e.svc.RevealPassword(ctx, admin, l.ID, ana.ID)
	bea, err := e.svc.AddMember(ctx, admin, l.ID, "bea")
	if err != nil {
		t.Fatal(err)
	}
	beaPass, _ := e.svc.RevealPassword(ctx, admin, l.ID, bea.ID)
	if err := e.svc.RevokeMember(ctx, admin, l.ID, bea.ID); err != nil {
		t.Fatal(err)
	}

	// A workstation saved after the backup and keeps its session open.
	ws := e.connect(l.OwnerRole, pass, l.DBName)
	defer ws.Close(ctx)
	if _, err := ws.Exec(ctx, `INSERT INTO "SM_Project"(name) VALUES ('after the backup')`); err != nil {
		t.Fatal(err)
	}
	rj, err := e.svc.RestoreReplace(ctx, admin, base.ID, "lock_lib", true)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(rj, jobs.Succeeded)
	if _, err := ws.Exec(ctx, `INSERT INTO "SM_Project"(name) VALUES ('old session')`); err == nil {
		t.Fatal("the session opened before the replacement still writes")
	}
	e.lockedBy(l.ID, rj)
	e.refusedLogin(l.OwnerRole, pass, l.DBName)
	e.refusedLogin(ana.PGRole, anaPass, l.DBName)
	e.refusedLogin(l.OwnerRole, pass, "postgres")

	// Leaving maintenance without the confirmation is refused, and so is the
	// reopening without it.
	want := "SQS-R064 lock_lib is locked after a restore (job " + rj.ID + "): confirm that every workstation closed the projects of this library, or quit Resolve, before reopening it"
	if _, err := e.svc.SetMaintenance(ctx, admin, l.ID, false, false); err == nil || err.Error() != want {
		t.Fatalf("maintenance off: %v", err)
	}
	if err := e.svc.ReopenAfterRestore(ctx, admin, l.ID, false); err == nil || err.Error() != want {
		t.Fatalf("reopen without confirmation: %v", err)
	}
	if err := e.svc.Reopen(ctx, admin, l.ID, false); err == nil || err.Error() != want {
		t.Fatalf("reopen without confirmation: %v", err)
	}
	if _, err := e.svc.SetMaintenance(ctx, admin, l.ID, true, false); err == nil || !strings.HasPrefix(err.Error(), "SQS-L015 ") {
		t.Fatalf("maintenance on while locked: %v", err)
	}

	// A restart keeps it locked, and backups go on.
	e.svc.Reconcile(ctx, nil)
	e.lockedBy(l.ID, rj)
	e.refusedLogin(l.OwnerRole, pass, l.DBName)
	bj, err := e.svc.BackupNow(ctx, admin, l.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(bj, jobs.Succeeded)

	if err := e.svc.ReopenAfterRestore(ctx, admin, l.ID, true); err != nil {
		t.Fatal(err)
	}
	got, _ := e.svc.Library(ctx, l.ID)
	if got.State != core.StateActive || got.RestoreLocked() || got.RestoreLockAt != nil || got.StatusLabel() != "Active" {
		t.Fatalf("after reopening: %+v", got)
	}
	// The old edit is not in the restored data, and the people with an
	// active credential log in again; the revoked one does not.
	if n := e.count(l.OwnerRole, pass, l.DBName, "SM_Project"); n != 50 {
		t.Fatalf("%d projects after the replacement, want the 50 of the backup", n)
	}
	e.connect(ana.PGRole, anaPass, l.DBName).Close(ctx)
	e.revokedStays(bea.PGRole, beaPass, l.DBName)
	entries, outcomes := e.auditOf(l.ID, "library.maintenance", nil)
	if outcomes != "accepted ok" {
		t.Fatalf("audit outcomes %q", outcomes)
	}
	d := entries[0].Details
	if d["projects_closed"] != true || d["restore_lock_job"] != rj.ID || d["restore_lock_type"] != core.JobRestoreReplace || d["on"] != false {
		t.Fatalf("audit details %+v", d)
	}
	if err := e.svc.ReopenAfterRestore(ctx, admin, l.ID, true); err == nil || err.Error() != "SQS-R065 lock_lib is not locked after a restore (state Active); nothing was changed" {
		t.Fatalf("second reopening: %v", err)
	}

	// A revert locks it again, under its own job.
	vj, err := e.svc.Revert(ctx, admin, l.ID, "lock_lib")
	if err != nil {
		t.Fatal(err)
	}
	e.wait(vj, jobs.Succeeded)
	e.lockedBy(l.ID, vj)
	e.refusedLogin(l.OwnerRole, pass, l.DBName)
	e.refusedLogin(ana.PGRole, anaPass, l.DBName)
	if err := e.svc.Reopen(ctx, admin, l.ID, true); err != nil {
		t.Fatal(err)
	}
	if n := e.count(l.OwnerRole, pass, l.DBName, "SM_Project"); n != 51 {
		t.Fatalf("%d projects after the revert, want 51", n)
	}
	e.revokedStays(bea.PGRole, beaPass, l.DBName)
}

// The roles are NOLOGIN from the lock of the swap on: in the moment between
// the second rename and the end of the job, when the restored database already
// has the library's name, no workstation can log in to it.
func TestNoLoginBetweenTheSwapAndTheLock(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, pass := e.createActive("lock_window")
	base := e.firstBackup(l)
	var mu sync.Mutex
	var during error
	checked := false
	defer core.SetFaultHook(func(point string) error {
		if point != "swap.lock_after" {
			return nil
		}
		conn, err := e.c.ConnectTCP(ctx, l.OwnerRole, pass, l.DBName)
		if err == nil {
			conn.Close(ctx)
		}
		mu.Lock()
		during, checked = err, true
		mu.Unlock()
		return nil
	})()
	rj, err := e.svc.RestoreReplace(ctx, admin, base.ID, "lock_window", true)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(rj, jobs.Succeeded)
	mu.Lock()
	defer mu.Unlock()
	if !checked {
		t.Fatal("the fault point after the swap was not reached")
	}
	if during == nil || !strings.Contains(during.Error(), "is not permitted to log in") {
		t.Fatalf("a workstation could log in right after the swap: %v", during)
	}
	e.lockedBy(l.ID, rj)
}

// A replacement that cannot set the roles NOLOGIN stops before anything is
// swapped, and the library keeps its data and its access.
func TestReplaceStopsWhenTheRolesCannotBeLocked(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, pass := e.createActive("lock_fail")
	base := e.firstBackup(l)
	defer core.SetFault("swap.lock_roles", errors.New("injected"))()
	rj, err := e.svc.RestoreReplace(ctx, admin, base.ID, "lock_fail", true)
	if err != nil {
		t.Fatal(err)
	}
	got := e.wait(rj, jobs.Failed)
	if got.ErrorCode != "SQS-R063" || !strings.HasPrefix(got.ErrorDetail, "SQS-R063 the roles of lock_fail could not be set NOLOGIN, so nothing was swapped: injected") {
		t.Fatalf("error %s %q", got.ErrorCode, got.ErrorDetail)
	}
	after, _ := e.svc.Library(ctx, l.ID)
	if after.State != core.StateActive || after.RestoreLocked() || after.PrevDB != "" {
		t.Fatalf("library after the failed lock: %+v", after)
	}
	e.connect(l.OwnerRole, pass, l.DBName).Close(ctx)
}

// A cut after the lock of a swap set the roles NOLOGIN but before the first
// rename: nothing was swapped, so reconciliation gives the library back the
// access of its state. A cut after the renames leaves it locked under the
// interrupted job (the swap is completed, ADR 0031).
func TestReconcileLockOfASwap(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, pass := e.createActive("lock_cut")
	e.firstBackup(l)
	prev := pg.PrevDB(l.Slug, time.Now())
	if _, err := e.svc.PG.SetRolesLogin(ctx, []string{l.OwnerRole}, false); err != nil {
		t.Fatal(err)
	}
	e.svc.PG.SetAllowConnections(ctx, l.DBName, false)
	e.svc.DB.ExecContext(ctx, `UPDATE libraries SET state = 'restoring' WHERE id = ?`, l.ID)
	insertRunning(e, "JCUT1", core.JobRestoreReplace, l.ID,
		`{"live":"`+l.DBName+`","prev":"`+prev+`","restored":"`+pg.RestoreDB(l.Slug, "cut1")+`","phase":"lock","state_before":"active"}`)
	interrupted, err := e.svc.Jobs.MarkInterrupted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Reconcile(ctx, interrupted)
	got, _ := e.svc.Library(ctx, l.ID)
	if got.State != core.StateActive || got.RestoreLocked() {
		t.Fatalf("after a cut at the lock: %+v", got)
	}
	e.connect(l.OwnerRole, pass, l.DBName).Close(ctx)

	// Both renames done, the job cut before it locked the library: the
	// reconciliation locks it under that job, roles NOLOGIN.
	restored := pg.RestoreDB(l.Slug, "cut2")
	if err := e.svc.PG.CreateDatabase(ctx, restored, l.OwnerRole); err != nil {
		t.Fatal(err)
	}
	e.svc.PG.SetAllowConnections(ctx, l.DBName, false)
	if err := e.svc.PG.RenameDatabase(ctx, l.DBName, prev); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.PG.RenameDatabase(ctx, restored, l.DBName); err != nil {
		t.Fatal(err)
	}
	e.svc.DB.ExecContext(ctx, `UPDATE libraries SET state = 'restoring' WHERE id = ?`, l.ID)
	insertRunning(e, "JCUT2", core.JobRestoreReplace, l.ID,
		`{"live":"`+l.DBName+`","prev":"`+prev+`","restored":"`+restored+`","phase":"swapped","state_before":"active"}`)
	interrupted, err = e.svc.Jobs.MarkInterrupted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Reconcile(ctx, interrupted)
	e.lockedBy(l.ID, &jobs.Job{ID: "JCUT2", Type: core.JobRestoreReplace})
	e.refusedLogin(l.OwnerRole, pass, l.DBName)
	if db, _ := e.svc.PG.Database(ctx, prev); db == nil {
		t.Fatal("the previous state was dropped")
	}
}

// insertRunning stores a running job with one step carrying journal, as a
// process cut in the middle of it leaves it.
func insertRunning(e *env, id, typ, libraryID, journal string) {
	e.t.Helper()
	now := store.NowT()
	if _, err := e.svc.DB.ExecContext(e.ctx, `INSERT INTO jobs(id, type, library_id, state, scheduled_for, created_at, started_at, created_by_type) VALUES (?, ?, ?, 'running', ?, ?, ?, 'user')`,
		id, typ, libraryID, now, now, now); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.svc.DB.ExecContext(e.ctx, `INSERT INTO job_steps(job_id, seq, name, state, started_at, data) VALUES (?, 1, 'swap', 'running', ?, ?)`, id, now, journal); err != nil {
		e.t.Fatal(err)
	}
}

// A library deleted while locked after a restore comes back from the trash
// still locked, and one that loses its database while locked comes back
// locked when it is recreated.
func TestTheLockSurvivesTrashAndRecreate(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, pass := e.createActive("lock_keep")
	base := e.firstBackup(l)
	rj, err := e.svc.RestoreReplace(ctx, admin, base.ID, "lock_keep", true)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(rj, jobs.Succeeded)
	tj, err := e.svc.Trash(ctx, admin, l.ID, "lock_keep")
	if err != nil {
		t.Fatal(err)
	}
	e.wait(tj, jobs.Succeeded)
	uj, err := e.svc.RestoreFromTrash(ctx, admin, l.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(uj, jobs.Succeeded)
	e.lockedBy(l.ID, rj)
	e.refusedLogin(l.OwnerRole, pass, l.DBName)

	// The database disappears; the recreated library is still locked.
	if err := e.svc.PG.DropDatabase(ctx, l.DBName); err != nil {
		t.Fatal(err)
	}
	e.svc.Reconcile(ctx, nil)
	if got, _ := e.svc.Library(ctx, l.ID); got.State != core.StateMissing {
		t.Fatalf("state %s", got.State)
	}
	cj, err := e.svc.Recreate(ctx, admin, l.ID, base.ID, "lock_keep")
	if err != nil {
		t.Fatal(err)
	}
	e.wait(cj, jobs.Succeeded)
	e.lockedBy(l.ID, rj)
	e.refusedLogin(l.OwnerRole, pass, l.DBName)
	if err := e.svc.ReopenAfterRestore(ctx, audit.Actor{Type: "user", ID: "U1", Name: "diego"}, l.ID, true); err != nil {
		t.Fatal(err)
	}
	e.connect(l.OwnerRole, pass, l.DBName).Close(ctx)
}
