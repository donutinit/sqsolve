// SPDX-License-Identifier: AGPL-3.0-only

package core_test

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/events"
	"github.com/donutinit/sqsolve/internal/jobs"
)

// errLost stands for a connection that broke after PostgreSQL applied a
// statement and before its answer arrived: it is not PostgreSQL's answer.
var errLost = errors.New("unexpected EOF")

// loseAnswer makes the first rename whose new name starts with prefix return
// errLost after it took effect; with blind, the lookup that follows fails too.
func loseAnswer(prefix string, blind bool) (restore func(), hit *atomic.Bool) {
	hit = new(atomic.Bool)
	return core.SetFaultHook(func(point string) error {
		if name, ok := strings.CutPrefix(point, "rename.answer "); ok && strings.HasPrefix(name, prefix) && hit.CompareAndSwap(false, true) {
			return errLost
		}
		if blind && point == "rename.lookup" && hit.Load() {
			return errors.New("lookup refused")
		}
		return nil
	}), hit
}

// K-20: the answer to the rename of a delete is lost after PostgreSQL moved
// the database to the trash. The names show it moved: the delete goes on
// and records the library in the trash, instead of undoing the lock and
// leaving the data under a trash name the catalog does not know.
func TestTrashRenameAnswerLost(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, _ := e.createActive("lost_trash")
	e.firstBackup(l)
	e.idle()
	restore, hit := loseAnswer("lost_trash__trash_", false)
	defer restore()
	j, err := e.svc.Trash(ctx, admin, l.ID, l.Slug)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(j, jobs.Succeeded)
	if !hit.Load() {
		t.Fatal("the rename to the trash did not reach its fault point")
	}
	got := e.lib(l.ID)
	if got.State != core.StateTrashed || got.TrashDB == "" || e.db(got.TrashDB) == nil || e.db(l.DBName) != nil {
		t.Fatalf("after the lost answer: state %s trash %q", got.State, got.TrashDB)
	}
	if logs := e.jobLogs(j); !strings.Contains(logs, "The rename to "+got.TrashDB+" returned an error (unexpected EOF), but the database is already under that name; the deletion goes on") {
		t.Fatalf("the job log does not report the lost answer:\n%s", logs)
	}
	uj, err := e.svc.RestoreFromTrash(ctx, admin, l.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(uj, jobs.Succeeded)
	if got := e.lib(l.ID); got.State != core.StateActive {
		t.Fatalf("not recovered from the trash: %s", got.State)
	}
}

// When the names cannot be looked up either, nothing is undone: the job
// fails with SQS-L083 and stays pending, the library keeps its lock, and the
// next start records the move.
func TestTrashRenameUnknownIsLeftToReconciliation(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, pass := e.createActive("unk_trash")
	e.firstBackup(l)
	e.idle()
	restore, _ := loseAnswer("unk_trash__trash_", true)
	j, err := e.svc.Trash(ctx, admin, l.ID, l.Slug)
	if err != nil {
		t.Fatal(err)
	}
	got := e.failsWith(j, "SQS-L083", "SQS-L083 could not tell whether the database unk_trash was moved to the trash as unk_trash__trash_")
	restore()
	if !strings.Contains(got.ErrorDetail, "(unexpected EOF); it stays closed and reconciliation at the next start of sqsolve completes or undoes the move") {
		t.Fatalf("detail %q", got.ErrorDetail)
	}
	if e.pendingFlag(j.ID) != 1 {
		t.Fatal("the undecided delete is not pending")
	}
	if e.canLogin(l.OwnerRole) {
		t.Fatal("the lock of an undecided delete was undone")
	}
	if err := e.reach(l.OwnerRole, pass, l.DBName); err == nil {
		t.Fatal("a workstation reaches a library whose delete is undecided")
	}
	notes := e.start()
	after := e.lib(l.ID)
	if after.State != core.StateTrashed || !strings.HasPrefix(after.TrashDB, "unk_trash__trash_") || e.db(after.TrashDB) == nil {
		t.Fatalf("the move was not recorded: state %s trash %q\n%s", after.State, after.TrashDB, notes)
	}
	if !strings.Contains(notes, "unk_trash: completed the move to the trash") || e.pendingFlag(j.ID) != 0 {
		t.Fatalf("notes:\n%s", notes)
	}
}

// A lost answer to a rename PostgreSQL refused is told apart too: the
// database is still under its name, so the lock is undone as before.
func TestTrashRenameLostButNotDone(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, pass := e.createActive("nodo_trash")
	e.firstBackup(l)
	e.idle()
	// A lost answer before the server applied the rename: the database
	// keeps its name. The fault point comes after the rename, so a session
	// that blocks it stands in for a rename that did not happen.
	hold, err := e.c.Connect(ctx, "postgres", e.c.SuperPass, l.DBName)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close(ctx)
	restore, _ := loseAnswer("nodo_trash__trash_", false)
	defer restore()
	j, err := e.svc.Trash(ctx, admin, l.ID, l.Slug)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(j, jobs.Failed)
	hold.Close(ctx)
	got := e.lib(l.ID)
	if got.State != core.StateActive || e.db(l.DBName) == nil {
		t.Fatalf("after a rename that did not happen: %s", got.State)
	}
	if err := e.reach(l.OwnerRole, pass, l.DBName); err != nil {
		t.Fatalf("the lock was not undone: %v", err)
	}
	if e.pendingFlag(j.ID) != 0 {
		t.Fatal("a delete that did not move anything is pending")
	}
}

// K-20 in a replacement: the answer to the second rename is lost after it
// took effect. The swap counts as done: the library gets the restored data
// and is locked (ADR 0031), instead of a put-back that fails and a cleanup
// that drops the restored database.
func TestSwapRenameAnswerLost(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, pass := e.createActive("lost_swap")
	b := e.firstBackup(l)
	e.idle()
	if _, err := e.connect(l.OwnerRole, pass, l.DBName).Exec(ctx, `INSERT INTO "SM_Project"(name) VALUES ('after the backup')`); err != nil {
		t.Fatal(err)
	}
	hit := new(atomic.Bool)
	defer core.SetFaultHook(func(point string) error {
		if point == "rename.answer lost_swap" && hit.CompareAndSwap(false, true) {
			return errLost
		}
		return nil
	})()
	rj, err := e.svc.RestoreReplace(ctx, admin, b.ID, l.Slug, true)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(rj, jobs.Succeeded)
	if !hit.Load() {
		t.Fatal("the second rename did not reach its fault point")
	}
	got := e.lockedBy(l.ID, rj)
	if got.PrevDB == "" || e.db(got.PrevDB) == nil {
		t.Fatalf("the previous state is not kept: %q", got.PrevDB)
	}
	if logs := e.jobLogs(rj); !strings.Contains(logs, "returned an error (unexpected EOF), but it took effect; the swap is done") {
		t.Fatalf("the job log does not report the lost answer:\n%s", logs)
	}
	if err := e.svc.ReopenAfterRestore(ctx, admin, l.ID, true); err != nil {
		t.Fatal(err)
	}
	if n := e.count(l.OwnerRole, pass, l.DBName, "SM_Project"); n != 50 {
		t.Fatalf("%d projects, want the 50 of the backup", n)
	}
}

// When the first rename of a swap cannot be told apart, the swap stops where
// it is: the job fails with SQS-R067 and stays pending, every database is
// kept and the library stays closed; the next start completes the swap from
// its journal and locks the library.
func TestSwapRenameUnknownIsLeftToReconciliation(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l, pass := e.createActive("unk_swap")
	b := e.firstBackup(l)
	e.idle()
	restore, _ := loseAnswer("unk_swap__prev_", true)
	rj, err := e.svc.RestoreReplace(ctx, admin, b.ID, l.Slug, true)
	if err != nil {
		t.Fatal(err)
	}
	got := e.failsWith(rj, "SQS-R067", "SQS-R067 could not tell whether unk_swap was renamed to unk_swap__prev_")
	restore()
	if !strings.Contains(got.ErrorDetail, "the library stays closed to its workstations and reconciliation at the next start of sqsolve completes or undoes the swap") {
		t.Fatalf("detail %q", got.ErrorDetail)
	}
	lib := e.lib(l.ID)
	if lib.State != core.StateRestoring || lib.PrevDB == "" || e.db(lib.PrevDB) == nil || e.canLogin(l.OwnerRole) {
		t.Fatalf("after the undecided rename: state %s prev %q login %v", lib.State, lib.PrevDB, e.canLogin(l.OwnerRole))
	}
	if e.pendingFlag(rj.ID) != 1 {
		t.Fatal("the undecided swap is not pending")
	}
	if ev, _ := e.svc.Events.Latest(ctx, events.RestoreFailed, l.ID); ev == nil || !strings.Contains(ev.Message, "SQS-R067") {
		t.Fatalf("event %+v", ev)
	}
	notes := e.start()
	e.lockedBy(l.ID, rj)
	if !strings.Contains(notes, "unk_swap: completed the interrupted swap; the library stays locked until an administrator reopens it") {
		t.Fatalf("notes:\n%s", notes)
	}
	if err := e.svc.ReopenAfterRestore(ctx, admin, l.ID, true); err != nil {
		t.Fatal(err)
	}
	if n := e.count(l.OwnerRole, pass, l.DBName, "SM_Project"); n != 50 {
		t.Fatalf("%d projects after the completed swap", n)
	}
}
