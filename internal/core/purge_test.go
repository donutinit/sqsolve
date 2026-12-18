// SPDX-License-Identifier: AGPL-3.0-only

package core_test

// The purge checks the other databases of the library role before it
// journals or drops anything, goes on when the purge of expired items already
// dropped and forgot its previous state, and records that previous state in
// its journal, so a purge cut before dropping it leaves the library in the
// trash instead of reporting SQS-L046 at every start (docs 11 §7.8). It drops
// the orphan previous states of the library with a backup of each one; the
// purge of expired items does not queue a purge that other databases stop,
// and says so once (K-12 of 1.2.6).

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/events"
	"github.com/donutinit/sqsolve/internal/jobs"
	"github.com/donutinit/sqsolve/internal/pg"
	"github.com/donutinit/sqsolve/internal/store"
)

// trashedWithPrev creates an active library with a backup, replaces it from
// that backup, which keeps a previous state covered by a verified backup of
// its own, and moves it to the trash.
func (e *env) trashedWithPrev(slug string) *core.Library {
	e.t.Helper()
	l, _ := e.createActive(slug)
	b := e.firstBackup(l)
	e.idle()
	j, err := e.svc.RestoreReplace(e.ctx, admin, b.ID, slug, true)
	if err != nil {
		e.t.Fatal(err)
	}
	e.wait(j, jobs.Succeeded)
	e.idle()
	tj, err := e.svc.Trash(e.ctx, admin, l.ID, slug)
	if err != nil {
		e.t.Fatal(err)
	}
	e.wait(tj, jobs.Succeeded)
	l = e.lib(l.ID)
	if l.PrevDB == "" || l.TrashDB == "" || e.db(l.PrevDB) == nil || e.db(l.TrashDB) == nil {
		e.t.Fatalf("%s: previous state %q, trash %q", slug, l.PrevDB, l.TrashDB)
	}
	if pb, err := e.svc.Backup(e.ctx, l.PrevBackupID); err != nil || !pb.Verified() || pb.SourceDB != l.PrevDB {
		e.t.Fatalf("%s: the previous state %s has no verified backup of its own: %+v %v", slug, l.PrevDB, pb, err)
	}
	return l
}

// stillOwns is the SQS-L046 error of a purge that the databases names of the
// library role stop.
func stillOwns(role string, names ...string) string {
	return "SQS-L046 role " + role + " still owns: " + strings.Join(names, ", ") +
		"; the purge does not drop them: review each one and drop it or give it another owner before purging"
}

// invalidNote follows the name of an invalid database in SQS-L046.
const invalidNote = " (invalid: an interrupted DROP DATABASE left it)"

// invalidate marks name invalid (datconnlimit -2), as an interrupted DROP
// DATABASE leaves it.
func (e *env) invalidate(name string) {
	e.t.Helper()
	su, err := e.c.Connect(e.ctx, "postgres", e.c.SuperPass, "postgres")
	if err != nil {
		e.t.Fatal(err)
	}
	defer su.Close(e.ctx)
	if _, err := su.Exec(e.ctx, `UPDATE pg_database SET datconnlimit = -2 WHERE datname = $1`, name); err != nil {
		e.t.Fatal(err)
	}
	if e.db(name) != nil {
		e.t.Fatalf("%s is still usable", name)
	}
}

// taken reports whether a database, in any state, has that name.
func (e *env) taken(name string) bool {
	e.t.Helper()
	ok, err := e.svc.PG.DatabaseNameTaken(e.ctx, name)
	if err != nil {
		e.t.Fatal(err)
	}
	return ok
}

// orphanPrev creates, owned by the role of l, a previous-state database with
// a table that no row names, as older versions or a cut leave it: closed to
// connections, with the name of a swap made at t.
func (e *env) orphanPrev(l *core.Library, t time.Time) string {
	e.t.Helper()
	name := pg.PrevDB(l.Slug, t)
	if err := e.svc.PG.CreateDatabase(e.ctx, name, l.OwnerRole); err != nil {
		e.t.Fatal(err)
	}
	su, err := e.c.Connect(e.ctx, "postgres", e.c.SuperPass, name)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := su.Exec(e.ctx, `CREATE TABLE "SM_Project" (id serial primary key, name text); INSERT INTO "SM_Project"(name) SELECT 'p' || g FROM generate_series(1, 20) g`); err != nil {
		e.t.Fatal(err)
	}
	su.Close(e.ctx)
	if err := e.svc.PG.SetAllowConnections(e.ctx, name, false); err != nil {
		e.t.Fatal(err)
	}
	return name
}

// purge queues the purge of l, confirmed as the panel does.
func (e *env) purge(l *core.Library) *jobs.Job {
	e.t.Helper()
	j, err := e.svc.Purge(e.ctx, admin, l.ID, l.Slug)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

// stepNames lists the steps a job ran, in order.
func (e *env) stepNames(j *jobs.Job) []string {
	e.t.Helper()
	steps, err := e.svc.Jobs.Steps(e.ctx, j.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, s := range steps {
		out = append(out, s.Name)
	}
	return out
}

// purgedForGood checks that l is recorded purged, its roles and its
// databases are gone and its backups are kept.
func (e *env) purgedForGood(l *core.Library, notes string) {
	e.t.Helper()
	got := e.lib(l.ID)
	exists, err := e.svc.PG.RoleExists(e.ctx, l.OwnerRole)
	if err != nil {
		e.t.Fatal(err)
	}
	if got.State != core.StatePurged || got.TrashDB != "" || exists {
		e.t.Fatalf("%s: state %s, trash %q, role kept %v\n%s", l.Slug, got.State, got.TrashDB, exists, notes)
	}
	for _, name := range []string{l.PrevDB, l.TrashDB} {
		if name != "" && e.db(name) != nil {
			e.t.Fatalf("%s: %s is still on the server\n%s", l.Slug, name, notes)
		}
	}
	if bs, _ := e.svc.Backups(e.ctx, core.BackupFilter{LibraryID: l.ID, Statuses: []string{core.BackupOK}}); len(bs) == 0 {
		e.t.Fatalf("%s: the backups were lost", l.Slug)
	}
}

// keptInTheTrash checks that a purge that stopped left l in the trash with
// its roles and with the databases it had, and that its job j does not wait
// for reconciliation.
func (e *env) keptInTheTrash(l *core.Library, j *jobs.Job) {
	e.t.Helper()
	got := e.lib(l.ID)
	exists, err := e.svc.PG.RoleExists(e.ctx, l.OwnerRole)
	if err != nil {
		e.t.Fatal(err)
	}
	if got.State != core.StateTrashed || got.TrashDB != l.TrashDB || got.PrevDB != l.PrevDB || !exists {
		e.t.Fatalf("%s changed: state %s, trash %q, previous state %q, role kept %v", l.Slug, got.State, got.TrashDB, got.PrevDB, exists)
	}
	if l.TrashDB != "" && e.db(l.TrashDB) == nil {
		e.t.Fatalf("%s: the trash database %s was dropped", l.Slug, l.TrashDB)
	}
	if e.pendingFlag(j.ID) != 0 {
		e.t.Fatalf("%s: a purge that dropped nothing waits for reconciliation", l.Slug)
	}
}

// A database of the library role that the purge does not drop itself stops
// it before its journal and before any drop, so the library can still be
// recovered from the trash; so does a lookup that fails. A previous state
// that an interrupted DROP DATABASE left invalid is such a database, since
// the purge never drops it. A database that appears after the check is still
// caught right before the roles are dropped.
func TestPurgeChecksTheRoleBeforeAnyDrop(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	exact := func(j *jobs.Job, want string) {
		t.Helper()
		if got := e.failsWith(j, "SQS-L046", want); got.ErrorDetail != want {
			t.Fatalf("detail %q, want %q", got.ErrorDetail, want)
		}
	}
	noJournal := func(j *jobs.Job) {
		t.Helper()
		if steps := e.stepNames(j); slices.Contains(steps, "journal") {
			t.Fatalf("the purge journaled before it stopped: %v", steps)
		}
	}

	// Another database of the role: the previous state and the trash database
	// stay, and the library comes back from the trash.
	a := e.trashedWithPrev("pc_owned")
	if err := e.svc.PG.CreateDatabase(ctx, "pc_owned_extra", a.OwnerRole); err != nil {
		t.Fatal(err)
	}
	j := e.purge(a)
	exact(j, stillOwns(a.OwnerRole, "pc_owned_extra"))
	e.keptInTheTrash(a, j)
	noJournal(j)
	if e.db(a.PrevDB) == nil {
		t.Fatalf("the previous state %s was dropped", a.PrevDB)
	}
	uj, err := e.svc.RestoreFromTrash(ctx, admin, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(uj, jobs.Succeeded)
	// It was deleted while locked after its replacement, so it comes back
	// locked (ADR 0031).
	if got := e.lib(a.ID); got.State != core.StateMaintenance || !got.RestoreLocked() || got.PrevDB != a.PrevDB {
		t.Fatalf("not recovered: state %s, previous state %q", got.State, got.PrevDB)
	}

	// The lookup fails: SQS-L047 with nothing dropped and nothing left for
	// reconciliation.
	b := e.trashed("pc_lookup")
	restore := core.SetFault("purge.owned_check", errors.New("lookup refused"))
	j = e.purge(b)
	e.failsWith(j, "SQS-L047", "the purge stopped before it finished: could not list the databases of "+b.OwnerRole+": lookup refused")
	restore()
	e.keptInTheTrash(b, j)
	noJournal(j)
	j = e.purge(b)
	e.wait(j, jobs.Succeeded)
	e.purgedForGood(b, "")

	// A previous state left invalid (datconnlimit -2) by an interrupted DROP
	// DATABASE: reported before the trash database is dropped.
	c := e.trashedWithPrev("pc_invalid")
	su, err := e.c.Connect(ctx, "postgres", e.c.SuperPass, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer su.Close(ctx)
	if _, err := su.Exec(ctx, `UPDATE pg_database SET datconnlimit = -2 WHERE datname = $1`, c.PrevDB); err != nil {
		t.Fatal(err)
	}
	j = e.purge(c)
	exact(j, stillOwns(c.OwnerRole, c.PrevDB+invalidNote))
	e.keptInTheTrash(c, j)
	noJournal(j)
	// What the administrator does: drop it by hand, then purge again.
	if err := e.svc.PG.DropDatabase(ctx, c.PrevDB); err != nil {
		t.Fatal(err)
	}
	j = e.purge(c)
	e.wait(j, jobs.Succeeded)
	e.purgedForGood(c, "")

	// A database created between the check and the role drop: SQS-L046 right
	// before the roles are dropped, and again at the check of the next purge.
	d := e.trashed("pc_late")
	restore = core.SetFaultHook(func(point string) error {
		if point == "purge.drop" {
			if err := e.svc.PG.CreateDatabase(ctx, "pc_late_extra", d.OwnerRole); err != nil {
				t.Error(err)
			}
		}
		return nil
	})
	j = e.purge(d)
	exact(j, stillOwns(d.OwnerRole, "pc_late_extra"))
	restore()
	if exists, _ := e.svc.PG.RoleExists(ctx, d.OwnerRole); e.db(d.TrashDB) != nil || !exists || e.lib(d.ID).State != core.StateTrashed || e.pendingFlag(j.ID) != 0 {
		t.Fatalf("after SQS-L046 at the role drop: trash kept %v, role kept %v, state %s, pending %d",
			e.db(d.TrashDB) != nil, exists, e.lib(d.ID).State, e.pendingFlag(j.ID))
	}
	j = e.purge(d)
	exact(j, stillOwns(d.OwnerRole, "pc_late_extra"))
	noJournal(j)
	if err := e.svc.PG.DropDatabase(ctx, "pc_late_extra"); err != nil {
		t.Fatal(err)
	}
	j = e.purge(d)
	e.wait(j, jobs.Succeeded)
	e.purgedForGood(d, "")
}

// The purge of expired items drops an expired previous state and forgets it
// without the library's lock: a purge that finds its previous state already
// gone and forgotten goes on. One whose catalog write fails after the
// drop still stops with SQS-L047 and is finished by the next start.
func TestPurgeAcceptsAPreviousStateAlreadyForgotten(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	exec := func(q string) {
		t.Helper()
		if _, err := e.svc.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	// The row is forgotten right after the purge read it (the trigger runs
	// when its journal is written), as the pass does.
	a := e.trashedWithPrev("pf_forgot")
	if err := e.svc.PG.DropDatabase(ctx, a.PrevDB); err != nil {
		t.Fatal(err)
	}
	exec(`CREATE TRIGGER forgot AFTER UPDATE OF data ON job_steps WHEN NEW.data LIKE '%purge_of%' BEGIN UPDATE libraries SET prev_db_name = '', prev_expires_at = NULL, prev_backup_id = '' WHERE prev_db_name <> ''; END`)
	j := e.purge(a)
	got := e.wait(j, jobs.Succeeded)
	exec(`DROP TRIGGER forgot`)
	e.purgedForGood(a, "")
	if e.pendingFlag(got.ID) != 0 {
		t.Fatal("a purge that finished waits for reconciliation")
	}

	// The catalog write fails: the row still names the dropped previous
	// state.
	b := e.trashedWithPrev("pf_fault")
	exec(`CREATE TRIGGER fault BEFORE UPDATE OF prev_db_name ON libraries BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
	j = e.purge(b)
	got = e.failsWith(j, "SQS-L047", "the purge stopped before it finished: the previous state "+b.PrevDB+" was dropped, but the catalog still names it")
	exec(`DROP TRIGGER fault`)
	if !strings.Contains(got.ErrorDetail, "reconciliation finishes it at the next start of sqsolve") || e.pendingFlag(got.ID) != 1 {
		t.Fatalf("not pending reconciliation: %q, pending %d", got.ErrorDetail, e.pendingFlag(got.ID))
	}
	if l := e.lib(b.ID); e.db(b.PrevDB) != nil || e.db(b.TrashDB) == nil || l.State != core.StateTrashed {
		t.Fatalf("previous state kept %v, trash kept %v, state %s", e.db(b.PrevDB) != nil, e.db(b.TrashDB) != nil, l.State)
	}
	notes := e.start()
	for _, want := range []string{
		"pf_fault: the purge stopped before dropping " + b.TrashDB + "; the library stays in the trash",
		"pf_fault: forgot its previous state " + b.PrevDB + ", which is no longer on the server",
	} {
		if !strings.Contains(notes, want) {
			t.Fatalf("notes lack %q:\n%s", want, notes)
		}
	}
	if e.pendingFlag(got.ID) != 0 || e.lib(b.ID).PrevDB != "" {
		t.Fatalf("pending %d, previous state %q\n%s", e.pendingFlag(got.ID), e.lib(b.ID).PrevDB, notes)
	}
	j = e.purge(b)
	e.wait(j, jobs.Succeeded)
	e.purgedForGood(b, notes)
}

// When the trash period and the previous-state period of a library end
// before the same pass, the pass drops the previous state before it queues
// the purge, which then has no previous state to drop and succeeds.
func TestPurgeExpiredWithTrashAndPreviousStateDueTogether(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l := e.trashedWithPrev("px_both")
	due := store.T(time.Now().Add(-time.Hour))
	if _, err := e.svc.DB.ExecContext(ctx, `UPDATE libraries SET purge_after = ?, prev_expires_at = ? WHERE id = ?`, due, due, l.ID); err != nil {
		t.Fatal(err)
	}
	pj, err := e.svc.Jobs.Enqueue(ctx, core.JobPurgeExpired, "", nil, admin)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(pj, jobs.Succeeded)
	list, err := e.svc.Jobs.List(ctx, jobs.Filter{Type: core.JobLibraryPurge, LibraryID: l.ID})
	if err != nil || len(list) != 1 {
		t.Fatalf("purges queued by the pass: %d %v", len(list), err)
	}
	purge := e.wait(list[0], jobs.Succeeded)
	logs := e.jobLogs(pj)
	e.purgedForGood(l, logs)
	if !strings.Contains(logs, "Deleted previous state "+l.PrevDB) {
		t.Fatalf("the pass did not drop the previous state:\n%s", logs)
	}
	if steps := e.stepNames(purge); slices.Contains(steps, "drop_previous_state") {
		t.Fatalf("the purge queued by the pass dropped the previous state too: %v", steps)
	}
	if failed, _ := e.svc.Jobs.List(ctx, jobs.Filter{States: []jobs.State{jobs.Failed}, LibraryID: l.ID}); len(failed) != 0 {
		t.Fatalf("failed jobs: %s %s", failed[0].Type, failed[0].ErrorDetail)
	}
	if e.pendingFlag(purge.ID) != 0 {
		t.Fatal("the purge waits for reconciliation")
	}
}

// The purge of a library whose time in the trash ended is queued with its
// audit entry (actor system, ADR 0026) and its result follows. Without the
// entry nothing is queued: the pass warns with SQS-X040 and the library stays
// in the trash with its database until a later pass.
func TestAutomaticPurgeIsAudited(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l := e.trashed("pa_audit")
	due := store.T(time.Now().Add(-time.Hour))
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.svc.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE libraries SET purge_after = ? WHERE id = ?`, due, l.ID)
	pass := func() *jobs.Job {
		t.Helper()
		pj, err := e.svc.Jobs.Enqueue(ctx, core.JobPurgeExpired, "", nil, admin)
		if err != nil {
			t.Fatal(err)
		}
		return e.wait(pj, jobs.Succeeded)
	}
	purges := func() []*jobs.Job {
		t.Helper()
		list, err := e.svc.Jobs.List(ctx, jobs.Filter{Type: core.JobLibraryPurge, LibraryID: l.ID})
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	entries := func() []audit.Entry {
		t.Helper()
		list, err := e.svc.Audit.List(ctx, 0, 200, l.ID)
		if err != nil {
			t.Fatal(err)
		}
		var out []audit.Entry
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].Action == "library.purge" {
				out = append(out, list[i])
			}
		}
		return out
	}

	exec(`CREATE TRIGGER purge_entry_down BEFORE INSERT ON audit_log WHEN NEW.action = 'library.purge' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
	logs := e.jobLogs(pass())
	if want := "warn: Could not queue the purge of pa_audit: SQS-X040 the audit log could not be written, so the action was not done: "; !strings.Contains(logs, want) ||
		!strings.Contains(logs, "disk I/O error") {
		t.Fatalf("the pass log lacks %q:\n%s", want, logs)
	}
	if got := e.lib(l.ID); len(purges()) != 0 || got.State != core.StateTrashed || e.db(l.TrashDB) == nil || len(entries()) != 0 {
		t.Fatalf("without its entry: %d purge jobs, state %s, %d entries", len(purges()), got.State, len(entries()))
	}
	exec(`DROP TRIGGER purge_entry_down`)

	pass()
	ps := purges()
	if len(ps) != 1 || ps[0].CreatedBy != audit.System {
		t.Fatalf("purge jobs %+v", ps)
	}
	p := e.wait(ps[0], jobs.Succeeded)
	e.purgedForGood(l, e.jobLogs(p))
	es := entries()
	if len(es) != 2 {
		t.Fatalf("entries %+v", es)
	}
	if a := es[0]; a.Actor != audit.System || a.Outcome != audit.Accepted || a.TargetType != "library" || a.Details["job_id"] != p.ID ||
		a.Details["slug"] != l.Slug || a.Details["purge_after"] != due {
		t.Fatalf("accepted entry %+v", a)
	}
	if r := es[1]; r.Actor != audit.System || r.Outcome != audit.OK || r.Details["job_id"] != p.ID || r.Details["state"] != "succeeded" {
		t.Fatalf("result entry %+v", r)
	}
}

// A purge of a library in the trash without a trash database, cut while its
// previous state is still on the server, leaves the library in the trash at
// the next start instead of reporting SQS-L046 at every start,
// whether its journal names the previous state or, written up to 1.2.3, only
// the catalog does. A database of the role that is neither is reported once
// with SQS-L046 and leaves the library in the trash (K-12 of 1.2.6: it was
// reported at every start).
func TestInterruptedPurgeWithItsPreviousStateOnTheServer(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	for _, c := range []struct {
		slug, job string
		named     bool
	}{
		{"pi_named", "JPNAMED", true},
		{"pi_older", "JPOLDER", false},
	} {
		// A library replaced, lost (its live database is gone) and deleted:
		// in the trash with its previous state and no trash database.
		l, _ := e.createActive(c.slug)
		b := e.firstBackup(l)
		e.idle()
		rj, err := e.svc.RestoreReplace(ctx, admin, b.ID, c.slug, true)
		if err != nil {
			t.Fatal(err)
		}
		e.wait(rj, jobs.Succeeded)
		e.lose(e.lib(l.ID), false)
		tj, err := e.svc.Trash(ctx, admin, l.ID, c.slug)
		if err != nil {
			t.Fatal(err)
		}
		e.wait(tj, jobs.Succeeded)
		l = e.lib(l.ID)
		if l.State != core.StateTrashed || l.TrashDB != "" || l.PrevDB == "" || e.db(l.PrevDB) == nil {
			t.Fatalf("%s: state %s, trash %q, previous state %q", c.slug, l.State, l.TrashDB, l.PrevDB)
		}
		journal := fmt.Sprintf(`{"purge_of":%q,"trash_db":""}`, l.ID)
		if c.named {
			journal = fmt.Sprintf(`{"purge_of":%q,"trash_db":"","prev_db":%q}`, l.ID, l.PrevDB)
		}
		e.interruptedJob(c.job, core.JobLibraryPurge, l.ID, "drop_previous_state", journal)
		notes := e.start()
		if !strings.Contains(notes, c.slug+": the purge stopped before dropping "+l.PrevDB+"; the library stays in the trash") || strings.Contains(notes, "SQS-L046") {
			t.Fatalf("%s: notes:\n%s", c.slug, notes)
		}
		if got := e.lib(l.ID); e.pendingFlag(c.job) != 0 || got.State != core.StateTrashed || got.PrevDB != l.PrevDB || e.db(l.PrevDB) == nil {
			t.Fatalf("%s: pending %d, state %s, previous state %q\n%s", c.slug, e.pendingFlag(c.job), got.State, got.PrevDB, notes)
		}
		if ev, err := e.svc.Events.Latest(ctx, "library.reconcile_pending", l.ID); err != nil || ev != nil {
			t.Fatalf("%s: warning %+v %v", c.slug, ev, err)
		}
		if notes := e.start(); strings.Contains(notes, c.slug) {
			t.Fatalf("%s: the next start reports it again:\n%s", c.slug, notes)
		}
		j := e.purge(l)
		e.wait(j, jobs.Succeeded)
		e.purgedForGood(l, "")
	}

	// Its trash database is gone and the role owns another database:
	// reconciliation reports SQS-L046 once, with the warning that names that
	// database, and leaves the library in the trash instead of failing at
	// every start; the next purge finishes it once a person dealt with it.
	l := e.trashed("pr_late")
	if err := e.svc.PG.DropDatabase(ctx, l.TrashDB); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.PG.CreateDatabase(ctx, "pr_late_extra", l.OwnerRole); err != nil {
		t.Fatal(err)
	}
	e.interruptedJob("JPLATE", core.JobLibraryPurge, l.ID, "drop_roles", fmt.Sprintf(`{"purge_of":%q,"trash_db":%q}`, l.ID, l.TrashDB))
	notes := e.start()
	if want := "pr_late: the interrupted purge cannot finish: " + stillOwns("pr_late", "pr_late_extra") + ". The library stays in the trash; the next purge finishes it"; !strings.Contains(notes, want) {
		t.Fatalf("notes lack %q:\n%s", want, notes)
	}
	if exists, _ := e.svc.PG.RoleExists(ctx, l.OwnerRole); e.pendingFlag("JPLATE") != 0 || !exists || e.lib(l.ID).State != core.StateTrashed {
		t.Fatalf("pending %d, role kept %v, state %s", e.pendingFlag("JPLATE"), exists, e.lib(l.ID).State)
	}
	if ev, err := e.svc.Events.Latest(ctx, "library.reconcile_pending", l.ID); err != nil || ev != nil {
		t.Fatalf("warning %+v %v", ev, err)
	}
	if ev, err := e.svc.Events.Latest(ctx, "library.purge_blocked", l.ID); err != nil || ev == nil || ev.Severity != events.Warning ||
		!strings.Contains(ev.Message, "pr_late_extra") {
		t.Fatalf("purge_blocked %+v %v", ev, err)
	}
	if notes := e.start(); strings.Contains(notes, "pr_late") {
		t.Fatalf("the next start reports it again:\n%s", notes)
	}
	j := e.purge(l)
	e.failsWith(j, "SQS-L046", stillOwns("pr_late", "pr_late_extra"))
	if err := e.svc.PG.DropDatabase(ctx, "pr_late_extra"); err != nil {
		t.Fatal(err)
	}
	j = e.purge(l)
	e.wait(j, jobs.Succeeded)
	e.purgedForGood(l, notes)
}

// The purge drops the previous states of the library that no row names
// (orphans, left by older versions or by a cut) as it drops the one the
// catalog names: each only with a verified backup of that database itself,
// taken first, and before the previous state the catalog names. One that
// cannot be backed up stops the purge with SQS-R055 before any drop: the
// library stays in the trash with its databases, nothing waits for
// reconciliation, and the next purge goes on (K-12 of 1.2.6: SQS-L046 at
// every pass).
func TestPurgeDropsOrphanPreviousStatesWithTheirOwnBackup(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l := e.trashedWithPrev("po_orphan")
	orphan := e.orphanPrev(l, time.Now().Add(-48*time.Hour))

	restore := core.SetFault("backup.count", errors.New("count refused"))
	defer restore()
	j := e.purge(l)
	e.failsWith(j, "SQS-R055", "SQS-R055 "+orphan+" has no verified backup of its own and one could not be taken now (SQS-B011 row count: count refused); it was kept")
	restore()
	e.keptInTheTrash(l, j)
	if e.db(orphan) == nil || e.db(l.PrevDB) == nil {
		t.Fatalf("dropped after a failed backup: orphan kept %v, previous state kept %v", e.db(orphan) != nil, e.db(l.PrevDB) != nil)
	}

	j = e.purge(l)
	done := e.wait(j, jobs.Succeeded)
	logs := e.jobLogs(done)
	e.purgedForGood(l, logs)
	if e.taken(orphan) {
		t.Fatalf("the orphan %s is still on the server", orphan)
	}
	var cover *core.Backup
	bs, err := e.svc.Backups(ctx, core.BackupFilter{LibraryID: l.ID, Statuses: []string{core.BackupOK}})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bs {
		if b.SourceDB == orphan {
			cover = b
		}
	}
	if cover == nil || !cover.Verified() || cover.Kind != core.KindPreRestore {
		t.Fatalf("no verified backup of %s: %+v", orphan, cover)
	}
	for _, want := range []string{"info: Backed up " + orphan + " before deleting it", "info: Deleted " + orphan + ", a previous state nobody was using anymore"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("the purge log lacks %q:\n%s", want, logs)
		}
	}
	steps := strings.Join(e.stepNames(done), ",")
	if !strings.Contains(steps, "journal,drop_orphan_previous_state,drop_previous_state,drop_database,drop_roles") {
		t.Fatalf("steps %s", steps)
	}
}

// The purge of expired items checks the databases of the role of a library
// whose time in the trash ended before it queues its purge, without changing
// anything. While one that the purge does not drop stops it (an orphan
// previous state left invalid by an interrupted DROP DATABASE, then also a
// database created by hand), nothing is queued: no failed job and no audit
// entry at every pass, and one library.purge_blocked warning per change that
// names them and says what to do; the page of the library lists them. A
// purge by hand still fails with SQS-L046 and changes nothing. The first
// pass after the administrator dropped them queues the purge, which
// succeeds (K-12 of 1.2.6: a failed purge job and its entries at every pass).
func TestAutomaticPurgeWaitsWhileOtherDatabasesStopIt(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	l := e.trashed("pw_wait")
	due := store.T(time.Now().Add(-time.Hour))
	if _, err := e.svc.DB.ExecContext(ctx, `UPDATE libraries SET purge_after = ? WHERE id = ?`, due, l.ID); err != nil {
		t.Fatal(err)
	}
	orphan := e.orphanPrev(l, time.Now().Add(-72*time.Hour))
	e.invalidate(orphan)
	pass := func() string {
		t.Helper()
		pj, err := e.svc.Jobs.Enqueue(ctx, core.JobPurgeExpired, "", nil, admin)
		if err != nil {
			t.Fatal(err)
		}
		return e.jobLogs(e.wait(pj, jobs.Succeeded))
	}
	purges := func() []*jobs.Job {
		t.Helper()
		list, err := e.svc.Jobs.List(ctx, jobs.Filter{Type: core.JobLibraryPurge, LibraryID: l.ID})
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	warnings := func() []events.Event {
		t.Helper()
		list, err := e.svc.Events.List(ctx, events.Filter{LibraryID: l.ID, TypePrefix: "library.purge_blocked"})
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	entries := func() int {
		t.Helper()
		list, err := e.svc.Audit.List(ctx, 0, 200, l.ID)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, en := range list {
			if en.Action == "library.purge" {
				n++
			}
		}
		return n
	}

	for i := range 2 {
		logs := pass()
		if want := "warn: Not purging pw_wait yet: " + stillOwns(l.OwnerRole, orphan+invalidNote); !strings.Contains(logs, want) {
			t.Fatalf("pass %d: the log lacks %q:\n%s", i, want, logs)
		}
		if len(purges()) != 0 || entries() != 0 {
			t.Fatalf("pass %d: %d purge jobs, %d audit entries", i, len(purges()), entries())
		}
		ws := warnings()
		if len(ws) != 1 || ws[0].Severity != events.Warning || !strings.Contains(ws[0].Message, orphan+invalidNote) ||
			!strings.Contains(ws[0].Message, "docs/runbooks/blocked-purge.md") || fmt.Sprint(ws[0].Data["invalid"]) != "["+orphan+"]" {
			t.Fatalf("pass %d: warnings %+v", i, ws)
		}
	}
	if got := e.svc.PurgeBlockers(ctx, e.lib(l.ID)); !slices.Equal(got, []core.PurgeBlocker{{Name: orphan, Invalid: true}}) {
		t.Fatalf("blockers shown %+v", got)
	}

	// Another database: a second warning, which names both.
	if err := e.svc.PG.CreateDatabase(ctx, "pw_wait_extra", l.OwnerRole); err != nil {
		t.Fatal(err)
	}
	pass()
	ws := warnings()
	if len(ws) != 2 || fmt.Sprint(ws[0].Data["databases"]) != "["+orphan+" pw_wait_extra]" || len(purges()) != 0 {
		t.Fatalf("after a change: warnings %+v, %d purge jobs", ws, len(purges()))
	}
	pass()
	if len(warnings()) != 2 {
		t.Fatal("the same block was reported again")
	}

	j := e.purge(l)
	got := e.failsWith(j, "SQS-L046", stillOwns(l.OwnerRole, orphan+invalidNote, "pw_wait_extra"))
	if got.ErrorDetail != stillOwns(l.OwnerRole, orphan+invalidNote, "pw_wait_extra") {
		t.Fatalf("detail %q", got.ErrorDetail)
	}
	e.keptInTheTrash(l, j)

	// What the administrator does (docs/runbooks/blocked-purge.md).
	for _, name := range []string{orphan, "pw_wait_extra"} {
		if err := e.svc.PG.DropDatabase(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	if logs := pass(); strings.Contains(logs, "pw_wait") {
		t.Fatalf("the pass still reports the library:\n%s", logs)
	}
	var auto *jobs.Job
	for _, p := range purges() {
		if p.ID != j.ID {
			auto = p
		}
	}
	if auto == nil || auto.CreatedBy != audit.System {
		t.Fatalf("no purge queued by the pass: %+v", purges())
	}
	e.purgedForGood(l, e.jobLogs(e.wait(auto, jobs.Succeeded)))
	if len(warnings()) != 2 {
		t.Fatal("a warning after the block was lifted")
	}
}

// A purge whose DROP DATABASE was interrupted leaves that database invalid.
// Reconciliation drops nothing and settles at the first start, leaving the
// library in the trash, instead of reporting SQS-L046 at every start. The
// next purge drops an invalid trash database, covered by the verified final
// backup it checks first; an invalid previous state waits for an
// administrator, with the warning, and a purge by hand stops with SQS-L046
// until it is dropped (K-12 of 1.2.6).
func TestInterruptedPurgeLeavesAnInvalidDatabase(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	settled := func(l *core.Library, job, want string) {
		t.Helper()
		notes := e.start()
		if !strings.Contains(notes, want) || strings.Contains(notes, "SQS-L046") {
			t.Fatalf("%s: notes lack %q:\n%s", l.Slug, want, notes)
		}
		if got := e.lib(l.ID); e.pendingFlag(job) != 0 || got.State != core.StateTrashed || got.TrashDB != l.TrashDB || !e.taken(l.TrashDB) {
			t.Fatalf("%s: pending %d, state %s, trash %q\n%s", l.Slug, e.pendingFlag(job), got.State, got.TrashDB, notes)
		}
		if ev, err := e.svc.Events.Latest(ctx, "library.reconcile_pending", l.ID); err != nil || ev != nil {
			t.Fatalf("%s: warning %+v %v", l.Slug, ev, err)
		}
		if notes := e.start(); strings.Contains(notes, l.Slug) {
			t.Fatalf("%s: the next start reports it again:\n%s", l.Slug, notes)
		}
	}

	// The trash database.
	a := e.trashed("pv_trash")
	e.invalidate(a.TrashDB)
	e.interruptedJob("JPVTRASH", core.JobLibraryPurge, a.ID, "drop_database", fmt.Sprintf(`{"purge_of":%q,"trash_db":%q}`, a.ID, a.TrashDB))
	settled(a, "JPVTRASH", "pv_trash: the purge stopped while dropping "+a.TrashDB+
		", which an interrupted DROP DATABASE left invalid; the library stays in the trash and the next purge drops it")
	if got := e.svc.PurgeBlockers(ctx, e.lib(a.ID)); got != nil {
		t.Fatalf("an invalid trash database is shown as a blocker: %+v", got)
	}
	if ev, err := e.svc.Events.Latest(ctx, "library.purge_blocked", a.ID); err != nil || ev != nil {
		t.Fatalf("warning %+v %v", ev, err)
	}
	j := e.purge(a)
	e.wait(j, jobs.Succeeded)
	e.purgedForGood(a, "")
	if e.taken(a.TrashDB) {
		t.Fatalf("%s is still on the server", a.TrashDB)
	}

	// An orphan previous state the journal names.
	b := e.trashed("pv_orphan")
	orphan := e.orphanPrev(b, time.Now().Add(-72*time.Hour))
	e.invalidate(orphan)
	e.interruptedJob("JPVORPHAN", core.JobLibraryPurge, b.ID, "drop_orphan_previous_state",
		fmt.Sprintf(`{"purge_of":%q,"trash_db":%q,"orphan_prev":[%q]}`, b.ID, b.TrashDB, orphan))
	settled(b, "JPVORPHAN", "pv_orphan: the purge stopped while dropping "+orphan+
		", which an interrupted DROP DATABASE left invalid; the library stays in the trash until an administrator drops it by hand")
	if ev, err := e.svc.Events.Latest(ctx, "library.purge_blocked", b.ID); err != nil || ev == nil || !strings.Contains(ev.Message, orphan+invalidNote) {
		t.Fatalf("warning %+v %v", ev, err)
	}
	j = e.purge(b)
	e.failsWith(j, "SQS-L046", stillOwns(b.OwnerRole, orphan+invalidNote))
	e.keptInTheTrash(b, j)
	if err := e.svc.PG.DropDatabase(ctx, orphan); err != nil {
		t.Fatal(err)
	}
	j = e.purge(b)
	e.wait(j, jobs.Succeeded)
	e.purgedForGood(b, "")
}

// The expiry of a previous state and the sweep of an orphan previous state
// each write their audit entry (actor system, target the library) before the
// drop: accepted, with the database and the verified backup of it that
// covers it, then ok. Without the accepted entry nothing is dropped: the
// database stays, the catalog still names it, a library.prev_kept warning
// says why, and the next pass drops it (K-14 of 1.2.6).
func TestAutomaticPreviousStateDropsAreAudited(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := e.svc.DB.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	l, _ := e.createActive("ap_audit")
	b := e.firstBackup(l)
	e.idle()
	rj, err := e.svc.RestoreReplace(ctx, admin, b.ID, l.Slug, true)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(rj, jobs.Succeeded)
	e.idle()
	l = e.lib(l.ID)
	prev, cover := l.PrevDB, l.PrevBackupID
	if prev == "" || cover == "" {
		t.Fatalf("previous state %q, backup %q", prev, cover)
	}
	orphan := e.orphanPrev(l, time.Now().Add(-30*24*time.Hour))
	due := store.T(time.Now().Add(-time.Hour))
	exec(`UPDATE libraries SET prev_expires_at = ? WHERE id = ?`, due, l.ID)
	pass := func() string {
		t.Helper()
		pj, err := e.svc.Jobs.Enqueue(ctx, core.JobPurgeExpired, "", nil, admin)
		if err != nil {
			t.Fatal(err)
		}
		return e.jobLogs(e.wait(pj, jobs.Succeeded))
	}
	entries := func(action string) []audit.Entry {
		t.Helper()
		list, err := e.svc.Audit.List(ctx, 0, 200, l.ID)
		if err != nil {
			t.Fatal(err)
		}
		var out []audit.Entry
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].Action == action {
				out = append(out, list[i])
			}
		}
		return out
	}

	exec(`CREATE TRIGGER prev_entry_down BEFORE INSERT ON audit_log WHEN NEW.action IN ('library.prev_expire', 'library.prev_sweep') BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
	logs := pass()
	for _, name := range []string{prev, orphan} {
		if want := "warn: Keeping " + name + ": SQS-X040 the audit log could not be written, so the action was not done: "; !strings.Contains(logs, want) {
			t.Fatalf("the pass log lacks %q:\n%s", want, logs)
		}
		if e.db(name) == nil {
			t.Fatalf("%s was dropped without its audit entry", name)
		}
	}
	if got := e.lib(l.ID); got.PrevDB != prev || got.PrevBackupID != cover {
		t.Fatalf("the catalog forgot the previous state: %q %q", got.PrevDB, got.PrevBackupID)
	}
	if ev, err := e.svc.Events.Latest(ctx, "library.prev_kept", l.ID); err != nil || ev == nil || !strings.Contains(ev.Message, "SQS-X040") {
		t.Fatalf("warning %+v %v", ev, err)
	}
	if n := len(entries("library.prev_expire")) + len(entries("library.prev_sweep")); n != 0 {
		t.Fatalf("%d entries", n)
	}
	exec(`DROP TRIGGER prev_entry_down`)

	logs = pass()
	for _, name := range []string{prev, orphan} {
		if e.taken(name) {
			t.Fatalf("%s is still on the server:\n%s", name, logs)
		}
	}
	if got := e.lib(l.ID); got.PrevDB != "" {
		t.Fatalf("the catalog still names %q", got.PrevDB)
	}
	check := func(action, name, backupID string, extra map[string]any) {
		t.Helper()
		es := entries(action)
		if len(es) != 2 {
			t.Fatalf("%s: entries %+v", action, es)
		}
		for i, outcome := range []string{audit.Accepted, audit.OK} {
			en := es[i]
			if en.Actor != audit.System || en.Outcome != outcome || en.TargetType != "library" || en.TargetID != l.ID ||
				en.Details["slug"] != l.Slug || en.Details["database"] != name || en.Details["backup_id"] != backupID {
				t.Fatalf("%s %s entry %+v", action, outcome, en)
			}
			for k, v := range extra {
				if en.Details[k] != v {
					t.Fatalf("%s %s entry: %s = %v, want %v", action, outcome, k, en.Details[k], v)
				}
			}
		}
	}
	check("library.prev_expire", prev, cover, map[string]any{"expired_at": due})
	sweep := entries("library.prev_sweep")
	id, _ := sweep[len(sweep)-1].Details["backup_id"].(string)
	ob, err := e.svc.Backup(ctx, id)
	if err != nil || ob.SourceDB != orphan || !ob.Verified() {
		t.Fatalf("the backup that covers %s: %+v %v", orphan, ob, err)
	}
	check("library.prev_sweep", orphan, id, nil)
}
