// SPDX-License-Identifier: AGPL-3.0-only

package core_test

import (
	"strings"
	"testing"
	"time"

	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/jobs"
	"github.com/donutinit/sqsolve/internal/pg"
)

// K-13, deletion times against PostgreSQL: while the stored settings cannot
// be read, the factory periods (7 days for a previous state, 30 in the
// trash) used to stand in for the stored ones (here 30 and 60). Now nothing
// is deleted earlier than configured: the sweep keeps an orphan previous
// state younger than the stored period, and a replace and a move to the
// trash schedule their deletion 3650 days ahead, the longest period.
func TestUnreadableSettingsNeverBringDeletionsForward(t *testing.T) {
	e := newEnv(t)
	ctx := e.ctx
	st := e.svc.Settings(ctx)
	st.TrashDays, st.PrevDays = 60, 30
	if err := e.svc.SaveSettings(ctx, admin, st); err != nil {
		t.Fatal(err)
	}
	l, _ := e.createActive("unread_del")
	b := e.firstBackup(l)
	e.idle()
	orphan := pg.PrevDB(l.Slug, time.Now().Add(-10*24*time.Hour))
	if err := e.svc.PG.CreateDatabase(ctx, orphan, l.OwnerRole); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.PG.SetAllowConnections(ctx, orphan, false); err != nil {
		t.Fatal(err)
	}
	e.catalogExec(`UPDATE settings SET value = '{' WHERE key = 'runtime'`)
	longest := time.Duration(core.MaxRetentionDays-1) * 24 * time.Hour

	pj, err := e.svc.Jobs.Enqueue(ctx, core.JobPurgeExpired, "", nil, admin)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(pj, jobs.Succeeded)
	if e.db(orphan) == nil {
		t.Fatal("an orphan previous state younger than the stored period was dropped while the settings could not be read")
	}

	j, err := e.svc.RestoreReplace(ctx, admin, b.ID, l.Slug, true)
	if err != nil {
		t.Fatal(err)
	}
	e.wait(j, jobs.Succeeded)
	e.idle()
	got := e.lib(l.ID)
	if got.PrevDB == "" || got.PrevExpiresAt == nil || time.Until(*got.PrevExpiresAt) < longest {
		t.Fatalf("previous state %q kept until %v while the settings could not be read", got.PrevDB, got.PrevExpiresAt)
	}

	tj, err := e.svc.Trash(ctx, admin, l.ID, l.Slug)
	if err != nil {
		t.Fatal(err)
	}
	// The job itself ends failed: without the stored settings pg_hba.conf
	// is not rewritten after the move (SQS-P044), as before this change.
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if got, err := e.svc.Jobs.Get(ctx, tj.ID); err == nil && got.State.Finished() {
			if got.State != jobs.Succeeded && !strings.HasPrefix(got.ErrorDetail, "SQS-P044 ") {
				t.Fatalf("trash job ended %s: %s", got.State, got.ErrorDetail)
			}
			break
		}
	}
	got = e.lib(l.ID)
	if got.State != core.StateTrashed || got.PurgeAfter == nil || time.Until(*got.PurgeAfter) < longest {
		t.Fatalf("library %s in the trash until %v while the settings could not be read", got.State, got.PurgeAfter)
	}
}
