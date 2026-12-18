// SPDX-License-Identifier: AGPL-3.0-only

package core_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/jobs"
	"github.com/donutinit/sqsolve/internal/pg"
	"github.com/donutinit/sqsolve/internal/secrets"
	"github.com/donutinit/sqsolve/internal/store"
)

// K-19: the catalog shows a library in a state that takes connections only
// once its pg_hba.conf lines are in force (docs 07 §4, docs 10 §2).

// hbaLine reports whether pg_hba.conf has lines for the database db.
func (e *env) hbaLine(db string) bool {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.c.ConfDir, "pg_hba.conf"))
	if err != nil {
		e.t.Fatal(err)
	}
	return strings.Contains(string(b), "\t\""+db+"\"\t")
}

// recordStates keeps every state the catalog gives a library from now on,
// in order.
func (e *env) recordStates() (seen func(id string) []string) {
	e.t.Helper()
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS seen_states(seq INTEGER PRIMARY KEY AUTOINCREMENT, library_id TEXT, state TEXT)`,
		`CREATE TRIGGER IF NOT EXISTS seen_states AFTER UPDATE OF state ON libraries BEGIN INSERT INTO seen_states(library_id, state) VALUES (NEW.id, NEW.state); END`,
	} {
		if _, err := e.svc.DB.ExecContext(e.ctx, q); err != nil {
			e.t.Fatal(err)
		}
	}
	return func(id string) []string {
		e.t.Helper()
		rows, err := e.svc.DB.QueryContext(e.ctx, `SELECT state FROM seen_states WHERE library_id = ? ORDER BY seq`, id)
		if err != nil {
			e.t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var st string
			rows.Scan(&st)
			out = append(out, st)
		}
		return out
	}
}

// waitStep waits until j runs the step named step.
func (e *env) waitStep(j *jobs.Job, step string) {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		got, err := e.svc.Jobs.Get(e.ctx, j.ID)
		if err == nil && got.CurrentStep == step && got.State == jobs.Running {
			return
		}
		if err == nil && got.State.Finished() || time.Now().After(deadline) {
			e.t.Fatalf("job %s never ran its step %s: %+v %v", j.ID, step, got, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestNewLibraryStateWaitsForItsAccess: a creation job that cannot rewrite
// pg_hba.conf yet (the lock is held) has not made the library awaiting_init
// or active. Before 1.3.0 it had, one step before the rewrite.
func TestNewLibraryStateWaitsForItsAccess(t *testing.T) {
	e := newQuietEnv(t)
	for _, c := range []struct {
		strategy string
		after    core.State
	}{
		{core.StrategyResolve, core.StateAwaitingInit},
		{core.StrategyPrecreate, core.StateActive},
	} {
		e.subtest(t, c.strategy, func(t *testing.T) {
			slug := "order_" + c.strategy
			release := e.svc.HoldHBA()
			var once sync.Once
			defer once.Do(release)
			l, j, err := e.svc.CreateLibrary(e.ctx, admin, core.CreateInput{DisplayName: slug, Slug: slug, Strategy: c.strategy})
			if err != nil {
				t.Fatal(err)
			}
			e.waitStep(j, "network_access")
			if st := e.lib(l.ID).State; st != core.StateProvisioning {
				t.Fatalf("the library is %s while its pg_hba.conf lines are not in force", st)
			}
			if e.hbaLine(l.DBName) {
				t.Fatal("pg_hba.conf was rewritten while its lock was held")
			}
			once.Do(release)
			e.wait(j, jobs.Succeeded)
			if st := e.lib(l.ID).State; st != c.after || !e.hbaLine(l.DBName) {
				t.Fatalf("after the job: %s, lines %v", st, e.hbaLine(l.DBName))
			}
			pass, err := e.svc.RevealPassword(e.ctx, admin, l.ID, "")
			if err != nil {
				t.Fatal(err)
			}
			db := "postgres"
			if c.strategy == core.StrategyPrecreate {
				db = l.DBName
			}
			if err := e.reach(l.OwnerRole, pass, db); err != nil {
				t.Fatalf("the library is %s but refuses its role: %v", c.after, err)
			}
		})
	}
}

// opening is what a test saw when openAccess had put the lines of a library
// in force and had not recorded its new state yet.
type opening struct {
	state core.State
	line  bool
	reach error
}

// watchOpenings records an opening for every openAccess until the test ends.
func (e *env) watchOpenings(t *testing.T) (take func(id string) []opening) {
	t.Helper()
	var mu sync.Mutex
	seen := map[string][]opening{}
	restore := core.SetAccessOpenedHook(func(id string) {
		ctx := context.WithoutCancel(e.ctx)
		o := opening{reach: errors.New("not tried")}
		l, err := e.svc.Library(ctx, id)
		if err == nil {
			o.state = l.State
			b, _ := os.ReadFile(filepath.Join(e.c.ConfDir, "pg_hba.conf"))
			o.line = strings.Contains(string(b), "\t\""+l.DBName+"\"\t")
			var pass secrets.String
			if pass, err = e.svc.RevealPassword(ctx, admin, id, ""); err == nil {
				db := "postgres"
				if d, _ := e.svc.PG.Database(ctx, l.DBName); d != nil {
					db = l.DBName
				}
				err = e.reach(l.OwnerRole, pass, db)
			}
			o.reach = err
		}
		mu.Lock()
		seen[id] = append(seen[id], o)
		mu.Unlock()
	})
	t.Cleanup(restore)
	return func(id string) []opening {
		mu.Lock()
		defer mu.Unlock()
		out := seen[id]
		delete(seen, id)
		return out
	}
}

// TestLibrariesAreReachableBeforeTheirStateSaysSo: every operation that
// makes a library take connections (creation with both strategies, restore
// as new, recreate, recovery from the trash, reopening the initialization
// window) has its pg_hba.conf lines written, loaded and letting its role in
// while the catalog still shows the state before, and records the new state
// after.
func TestLibrariesAreReachableBeforeTheirStateSaysSo(t *testing.T) {
	e := newQuietEnv(t)
	ctx := e.ctx
	take := e.watchOpenings(t)
	opened := func(t *testing.T, id string, before, after core.State) {
		t.Helper()
		obs := take(id)
		if len(obs) != 1 || obs[0].state != before || !obs[0].line || obs[0].reach != nil {
			t.Fatalf("when its lines were put in force: %+v, want once in state %s with its lines letting its role in", obs, before)
		}
		if st := e.lib(id).State; st != after {
			t.Fatalf("state after: %s, want %s", st, after)
		}
	}

	var l *core.Library
	e.subtest(t, "create, initialization window", func(t *testing.T) {
		l, _ = e.createActive("open_resolve")
		// createActive waited for the job and saw awaiting_init.
		opened(t, l.ID, core.StateProvisioning, core.StateActive)
	})
	e.subtest(t, "create, empty database", func(t *testing.T) {
		p, j, err := e.svc.CreateLibrary(ctx, admin, core.CreateInput{DisplayName: "E0", Slug: "open_precreate", Strategy: core.StrategyPrecreate})
		if err != nil {
			t.Fatal(err)
		}
		e.wait(j, jobs.Succeeded)
		opened(t, p.ID, core.StateProvisioning, core.StateActive)
	})
	b := e.firstBackup(l)
	e.subtest(t, "restore as new", func(t *testing.T) {
		n, j, err := e.svc.RestoreAsNew(ctx, admin, b.ID, "open_copy", "Copy")
		if err != nil {
			t.Fatal(err)
		}
		e.wait(j, jobs.Succeeded)
		opened(t, n.ID, core.StateProvisioning, core.StateActive)
	})
	e.subtest(t, "recovery from the trash", func(t *testing.T) {
		tj, err := e.svc.Trash(ctx, admin, l.ID, l.Slug)
		if err != nil {
			t.Fatal(err)
		}
		e.wait(tj, jobs.Succeeded)
		uj, err := e.svc.RestoreFromTrash(ctx, admin, l.ID)
		if err != nil {
			t.Fatal(err)
		}
		e.wait(uj, jobs.Succeeded)
		opened(t, l.ID, core.StateTrashed, core.StateActive)
	})
	e.subtest(t, "recreate", func(t *testing.T) {
		e.quiesce()
		e.lose(e.lib(l.ID), true)
		if st := e.lib(l.ID).State; st != core.StateMissing {
			t.Fatalf("state %s", st)
		}
		j, err := e.svc.Recreate(ctx, admin, l.ID, "", l.Slug)
		if err != nil {
			t.Fatal(err)
		}
		e.wait(j, jobs.Succeeded)
		opened(t, l.ID, core.StateMissing, core.StateActive)
	})
	e.subtest(t, "reopen the initialization window", func(t *testing.T) {
		w, j, err := e.svc.CreateLibrary(ctx, admin, core.CreateInput{DisplayName: "Window", Slug: "open_window"})
		if err != nil {
			t.Fatal(err)
		}
		e.wait(j, jobs.Succeeded)
		opened(t, w.ID, core.StateProvisioning, core.StateAwaitingInit)
		e.svc.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
		e.svc.WatchInit(ctx)
		e.svc.Now = nil
		if st := e.lib(w.ID).State; st != core.StateInitExpired || e.hbaLine(w.DBName) {
			t.Fatalf("expired window: %s, lines %v", st, e.hbaLine(w.DBName))
		}
		if err := e.svc.ReopenInitWindow(ctx, admin, w.ID); err != nil {
			t.Fatal(err)
		}
		opened(t, w.ID, core.StateInitExpired, core.StateAwaitingInit)
	})
}

// TestNewLibraryWhoseAccessFails: a creation whose rewrite of pg_hba.conf
// fails, or whose state cannot be recorded once its lines are in force,
// never shows the library in a state that takes connections, takes its
// lines back and rolls back what it created, with the failed result of its
// audit entry.
func TestNewLibraryWhoseAccessFails(t *testing.T) {
	e := newQuietEnv(t)
	ctx := e.ctx
	seen := e.recordStates()
	su, err := e.c.Connect(ctx, "postgres", e.c.SuperPass, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer su.Close(context.WithoutCancel(ctx))
	gone := func(t *testing.T, l *core.Library) {
		t.Helper()
		// The worker records the final state of the job before its audit
		// result; wait for the worker to be done with both.
		e.quiesce()
		if got := seen(l.ID); len(got) != 1 || got[0] != string(core.StatePurged) {
			t.Fatalf("states the catalog showed: %v", got)
		}
		if e.hbaLine(l.DBName) {
			t.Fatal("the lines of a library that was rolled back stay")
		}
		if ok, err := e.svc.PG.RoleExists(ctx, l.OwnerRole); err != nil || ok {
			t.Fatalf("its role is left: %v %v", ok, err)
		}
		if db, err := e.svc.PG.Database(ctx, l.DBName); err != nil || db != nil {
			t.Fatalf("its database is left: %+v %v", db, err)
		}
		if _, outcomes := e.auditOf(l.ID, "library.create", nil); outcomes != "accepted failed" {
			t.Fatalf("audit outcomes %q", outcomes)
		}
	}

	e.subtest(t, "reload", func(t *testing.T) {
		const grant = `GRANT EXECUTE ON FUNCTION pg_catalog.pg_reload_conf() TO sqsolve_admin`
		if _, err := su.Exec(ctx, `REVOKE EXECUTE ON FUNCTION pg_catalog.pg_reload_conf() FROM sqsolve_admin`); err != nil {
			t.Fatal(err)
		}
		defer su.Exec(context.WithoutCancel(ctx), grant)
		l, j, err := e.svc.CreateLibrary(ctx, admin, core.CreateInput{DisplayName: "No reload", Slug: "fail_reload"})
		if err != nil {
			t.Fatal(err)
		}
		e.failsWith(j, "SQS-P043", "SQS-P043 could not reload PostgreSQL: ")
		gone(t, l)
		if _, err := su.Exec(ctx, grant); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.SyncHBA(ctx); err != nil || e.svc.HBAProblem() != nil {
			t.Fatalf("the next rewrite: %v %v", err, e.svc.HBAProblem())
		}
	})

	e.subtest(t, "state", func(t *testing.T) {
		take := e.watchOpenings(t)
		if _, err := e.svc.DB.ExecContext(ctx, `CREATE TRIGGER refuse_open BEFORE UPDATE OF state ON libraries
			WHEN NEW.state IN ('awaiting_init', 'active') BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
			t.Fatal(err)
		}
		defer e.svc.DB.ExecContext(context.WithoutCancel(ctx), `DROP TRIGGER refuse_open`)
		for _, strategy := range []string{core.StrategyResolve, core.StrategyPrecreate} {
			l, j, err := e.svc.CreateLibrary(ctx, admin, core.CreateInput{DisplayName: "No state", Slug: "fail_" + strategy, Strategy: strategy})
			if err != nil {
				t.Fatal(err)
			}
			e.failsWith(j, "SQS-X900", "disk I/O error")
			if obs := take(l.ID); len(obs) != 1 || !obs[0].line || obs[0].reach != nil || obs[0].state != core.StateProvisioning {
				t.Fatalf("%s: when its lines were in force: %+v", strategy, obs)
			}
			gone(t, l)
		}
	})
}

// TestOpenAccessAfterAFailureAndARestart: openAccess with a commit that
// fails takes the lines back at once; one cut between the lines and the
// commit (a stop of sqsolve) leaves them until the next start, whose
// reconciliation rolls the creation back and rewrites pg_hba.conf without
// them.
func TestOpenAccessAfterAFailureAndARestart(t *testing.T) {
	e := newQuietEnv(t)
	ctx := e.ctx
	// A library being created, as the job leaves it after create_role.
	const id, slug = "LCUT", "cut_open"
	now := store.NowT()
	pass := secrets.GeneratePassword(24)
	v, err := pg.ScramVerifier(pass)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.PG.CreateLibraryRole(ctx, slug, pg.RoleOptions{Verifier: v, Login: true, CreateDB: true, ConnLimit: -1}); err != nil {
		t.Fatal(err)
	}
	enc, err := e.svc.Box.Seal(pass, "library_credentials.password_enc.CCUT")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO libraries(id, slug, display_name, state, db_name, owner_role, creation_strategy, created_at, updated_at)
			VALUES (?, ?, 'Cut', 'provisioning', ?, ?, 'resolve', ?, ?)`, []any{id, slug, slug, slug, now, now}},
		{`INSERT INTO library_credentials(id, library_id, kind, pg_role, password_enc, created_at) VALUES ('CCUT', ?, 'owner', ?, ?, ?)`, []any{id, slug, enc, now}},
		{`INSERT INTO jobs(id, type, library_id, state, scheduled_for, created_at, created_by_type) VALUES ('JCUT', 'library.create', ?, 'running', ?, ?, 'user')`, []any{id, now, now}},
	} {
		if _, err := e.svc.DB.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}

	refused := errors.New("disk I/O error")
	if err := e.svc.OpenAccess(ctx, id, func() error { return refused }); err != refused {
		t.Fatalf("a commit that fails: %v", err)
	}
	if e.hbaLine(slug) || e.reach(slug, pass, "postgres") == nil || e.svc.HBAProblem() != nil {
		t.Fatalf("after a commit that failed: lines %v, problem %v", e.hbaLine(slug), e.svc.HBAProblem())
	}
	if st := e.lib(id).State; st != core.StateProvisioning {
		t.Fatalf("state %s", st)
	}

	// The cut: the lines are in force and nothing recorded the new state.
	if err := e.svc.OpenAccess(ctx, id, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !e.hbaLine(slug) {
		t.Fatal("no lines in force")
	}
	if err := e.reach(slug, pass, "postgres"); err != nil {
		t.Fatalf("the lines in force refuse the role: %v", err)
	}
	interrupted, err := e.svc.Jobs.MarkInterrupted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	notes := e.svc.Reconcile(ctx, interrupted)
	if !strings.Contains(strings.Join(notes, "\n"), "creation of "+slug+" interrupted; rolled back") {
		t.Fatalf("notes: %v", notes)
	}
	if st := e.lib(id).State; st != core.StatePurged {
		t.Fatalf("after the restart: %s", st)
	}
	if e.hbaLine(slug) {
		t.Fatal("the lines of the cut creation stay after the restart")
	}
	if ok, err := e.svc.PG.RoleExists(ctx, slug); err != nil || ok {
		t.Fatalf("role left: %v %v", ok, err)
	}
}
