// SPDX-License-Identifier: AGPL-3.0-only

package web_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/pg"
)

// The page of a library in the trash lists the databases of its role that
// stop its purge (SQS-L046), read without changing anything, and marks the
// invalid ones; the notice goes once they are dropped. The page of a backup
// names the database it was taken from, which is how an administrator finds
// the backup that covers a previous state (docs/runbooks/blocked-purge.md).
func TestTrashedLibraryPageListsWhatStopsItsPurge(t *testing.T) {
	a, srv, c := fxPGPanel(t)
	ctx := context.Background()
	boss, tok := jobsLogin(t, srv, "boss", jobsAdminPass)
	l := fxActiveLibrary(t, a, c, boss, tok, "Hermes", "hermes", func(conn *pgx.Conn) {
		if _, err := conn.Exec(ctx, `CREATE TABLE "SM_Project"(id serial primary key, name text)`); err != nil {
			t.Fatal(err)
		}
	})
	j, err := a.Svc.Trash(ctx, audit.System, l.ID, l.Slug)
	if err != nil {
		t.Fatal(err)
	}
	waitJob(t, a, j.ID)
	base := "/libraries/" + l.ID
	if page := boss.page(base); !strings.Contains(page, "In the trash") || strings.Contains(page, "The purge waits") {
		t.Fatal("a library in the trash that nothing stops shows the notice, or is not in the trash")
	}

	orphan := pg.PrevDB(l.Slug, time.Now().Add(-48*time.Hour))
	for _, name := range []string{orphan, "hermes_extra"} {
		if err := a.PG.CreateDatabase(ctx, name, l.OwnerRole); err != nil {
			t.Fatal(err)
		}
	}
	super, err := c.Connect(ctx, "postgres", c.SuperPass, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	defer super.Close(ctx)
	if _, err := super.Exec(ctx, `UPDATE pg_database SET datconnlimit = -2 WHERE datname = $1`, orphan); err != nil {
		t.Fatal(err)
	}
	want := `<div class="flash warn" role="status">The purge waits: the library user still owns <code>` + orphan +
		`</code> (invalid: an interrupted DROP DATABASE left it), <code>hermes_extra</code>, which the purge does not drop.`
	if page := boss.page(base); !strings.Contains(page, want) || !strings.Contains(page, "docs/runbooks/blocked-purge.md") {
		t.Fatalf("the page lacks %q", want)
	}
	for _, name := range []string{orphan, "hermes_extra"} {
		if err := a.PG.DropDatabase(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	if page := boss.page(base); strings.Contains(page, "The purge waits") {
		t.Fatal("the notice stays once the databases are dropped")
	}

	bs, err := a.Svc.Backups(ctx, core.BackupFilter{LibraryID: l.ID, Statuses: []string{core.BackupOK}})
	if err != nil || len(bs) == 0 {
		t.Fatalf("backups %d %v", len(bs), err)
	}
	if page := boss.page("/backups/" + bs[0].ID); !strings.Contains(page, `<dt>Database</dt><dd class="mono break small">hermes</dd>`) {
		t.Fatal("the backup page does not name its database")
	}
}
