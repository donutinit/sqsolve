// SPDX-License-Identifier: AGPL-3.0-only

package core

import (
	"testing"
	"time"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/events"
	"github.com/donutinit/sqsolve/internal/store"
)

// Every backup that retention deletes has its audit entry (actor system,
// target the backup) written before its files go: accepted, then ok, with the
// library, the kind, the date and the file. Without the accepted entry the
// backup is kept, files and row, and the next run deletes it; the
// backup.expired event still counts what went. A deletion whose result
// cannot be written is done and counted (K-14 of 1.2.6).
func TestRetentionDeletionsAreAudited(t *testing.T) {
	e := newBkEnv(t)
	ctx := e.ctx
	exec := func(q string) {
		t.Helper()
		if _, err := e.svc.DB.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	entries := func(id string) []audit.Entry {
		t.Helper()
		list, err := e.svc.Audit.List(ctx, 0, 100, id)
		if err != nil {
			t.Fatal(err)
		}
		var out []audit.Entry
		for i := len(list) - 1; i >= 0; i-- {
			out = append(out, list[i])
		}
		return out
	}
	expired := func() []events.Event {
		t.Helper()
		evs, err := e.svc.Events.List(ctx, events.Filter{TypePrefix: events.BackupExpired})
		if err != nil {
			t.Fatal(err)
		}
		return evs
	}
	l := e.library("ret_audit", StateActive)
	e.policy(l, 1, 1)
	now := time.Now()
	old := e.backup(l, bkOpt{started: now.Add(-48 * time.Hour), kind: KindManual})
	newer := e.backup(l, bkOpt{started: now.Add(-time.Hour)})

	exec(`CREATE TRIGGER expire_entry_down BEFORE INSERT ON audit_log WHEN NEW.action = 'backup.expire' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
	if n, err := e.svc.applyRetention(ctx, l.ID); err != nil || n != 0 {
		t.Fatalf("without its entry: %d %v", n, err)
	}
	if b, _ := e.svc.Backup(ctx, old.ID); b.Status != BackupOK || !onDisk(mustAbs(e.svc, b)) || !onDisk(manifestPath(mustAbs(e.svc, b))) {
		t.Fatalf("deleted without its audit entry: %+v", b)
	}
	if es := entries(old.ID); len(es) != 0 || len(expired()) != 0 {
		t.Fatalf("entries %+v, %d events", es, len(expired()))
	}
	exec(`DROP TRIGGER expire_entry_down`)

	if n, err := e.svc.applyRetention(ctx, l.ID); err != nil || n != 1 {
		t.Fatalf("the next run: %d %v", n, err)
	}
	if b, _ := e.svc.Backup(ctx, old.ID); b.Status != BackupDeleted || onDisk(mustAbs(e.svc, b)) {
		t.Fatalf("not deleted: %+v", b)
	}
	es := entries(old.ID)
	if len(es) != 2 {
		t.Fatalf("entries %+v", es)
	}
	for i, outcome := range []string{audit.Accepted, audit.OK} {
		en := es[i]
		if en.Actor != audit.System || en.Action != "backup.expire" || en.Outcome != outcome || en.TargetType != "backup" ||
			en.Details["library_id"] != l.ID || en.Details["kind"] != KindManual || en.Details["started_at"] != store.T(old.StartedAt) ||
			en.Details["file_path"] != old.FilePath {
			t.Fatalf("%s entry %+v", outcome, en)
		}
	}
	if evs := expired(); len(evs) != 1 || evs[0].Data["count"] != float64(1) {
		t.Fatalf("backup.expired events %+v", evs)
	}

	// The result entry cannot be written: the deletion is done and counted.
	e.backup(l, bkOpt{started: now})
	exec(`CREATE TRIGGER expire_result_down BEFORE INSERT ON audit_log WHEN NEW.action = 'backup.expire' AND NEW.outcome = 'ok' BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`)
	if n, err := e.svc.applyRetention(ctx, l.ID); err != nil || n != 1 {
		t.Fatalf("without its result entry: %d %v", n, err)
	}
	if b, _ := e.svc.Backup(ctx, newer.ID); b.Status != BackupDeleted || onDisk(mustAbs(e.svc, b)) {
		t.Fatalf("not deleted: %+v", b)
	}
	if es := entries(newer.ID); len(es) != 1 || es[0].Outcome != audit.Accepted {
		t.Fatalf("entries %+v", es)
	}
	if len(expired()) != 2 {
		t.Fatal("the deletion was not announced")
	}
}
