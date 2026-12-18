// SPDX-License-Identifier: AGPL-3.0-only

package web_test

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/store"
)

// A library locked after a restore (ADR 0031) says so on its page, its badge
// and in the list; the panel reopens it only with the box that confirms
// every workstation closed its projects, and the reopening has its audit
// entries and gives the roles their login back.
func TestLibraryLockedAfterRestoreWithPostgreSQL(t *testing.T) {
	a, srv, c := fxPGPanel(t)
	ctx := context.Background()
	boss, tok := jobsLogin(t, srv, "boss", jobsAdminPass)
	l := fxActiveLibrary(t, a, c, boss, tok, "Hera", "hera", func(conn *pgx.Conn) {
		if _, err := conn.Exec(ctx, `CREATE TABLE "SM_Project"(id serial primary key, name text)`); err != nil {
			t.Fatal(err)
		}
	})
	base := "/libraries/" + l.ID
	// The state a replacement leaves: maintenance with the lock, roles
	// NOLOGIN.
	fxSet(t, a, "libraries", l.ID, "state = 'maintenance', restore_lock_job = 'JLOCK1', restore_lock_type = ?, restore_lock_at = ?", core.JobRestoreReplace, store.NowT())
	if _, err := a.Svc.PG.SetRolesLogin(ctx, []string{l.OwnerRole}, false); err != nil {
		t.Fatal(err)
	}
	page := boss.page(base)
	for _, want := range []string{
		`Locked after a restore (job <a href="/jobs/JLOCK1" class="mono">JLOCK1</a>`,
		"Reopen it once every workstation closed the projects of this library or quit Resolve.",
		`A workstation that shows "Critical Error Saving Project" cannot close the project while the library is locked: quit Resolve there.`,
		"Locked after restore",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("library page does not say %q", want)
		}
	}
	if strings.Contains(page, "In maintenance: it does not accept new connections.") {
		t.Fatal("the locked library is shown as plain maintenance")
	}
	if list := boss.page("/libraries"); !strings.Contains(list, "Locked after restore") {
		t.Fatal("the list does not show the lock")
	}
	danger := boss.page(base + "?tab=danger")
	if !strings.Contains(danger, "Reopen after the restore") || !strings.Contains(danger, `<input type="checkbox" name="projects_closed" required>`) ||
		strings.Contains(danger, "Reopen connections") {
		t.Fatal("the danger zone does not ask for the confirmation")
	}

	// Without the box: refused, nothing changes.
	if _, loc, msg := fxPost(boss, base+"/maintenance", url.Values{"csrf": {tok}, "on": {"0"}}); loc != base ||
		msg != "SQS-R064 hera is locked after a restore (job JLOCK1): confirm that every workstation closed the projects of this library, or quit Resolve, before reopening it" {
		t.Fatalf("reopen without the box: %s %q", loc, msg)
	}
	if got, _ := a.Svc.Library(ctx, l.ID); got.State != core.StateMaintenance || !got.RestoreLocked() {
		t.Fatalf("after the refused reopening: %+v", got)
	}
	pw := fxReveal(t, a, l.ID, "")
	if conn, err := fxConnect(t, c, l.OwnerRole, pw, l.DBName); err == nil {
		conn.Close(ctx)
		t.Fatal("a workstation connects to the locked library")
	}
	if _, _, msg := fxPost(boss, base+"/maintenance", url.Values{"csrf": {tok}, "on": {"1"}}); msg != "SQS-L015 cannot change maintenance in state In maintenance" {
		t.Fatalf("maintenance on a locked library: %q", msg)
	}

	// With the box: reopened.
	if _, loc, msg := fxPost(boss, base+"/maintenance", url.Values{"csrf": {tok}, "on": {"0"}, "projects_closed": {"on"}}); loc != base || msg != "Connections reopened." {
		t.Fatalf("reopen: %s %q", loc, msg)
	}
	got, _ := a.Svc.Library(ctx, l.ID)
	if got.State != core.StateActive || got.RestoreLocked() {
		t.Fatalf("after reopening: %+v", got)
	}
	conn, err := fxConnect(t, c, l.OwnerRole, pw, l.DBName)
	if err != nil {
		t.Fatalf("no connection after reopening: %v", err)
	}
	conn.Close(ctx)
	entries := auditEntries(t, a, "library.maintenance")
	if len(entries) != 2 || entries[0].Outcome != "ok" || entries[1].Outcome != "accepted" ||
		entries[1].Details["projects_closed"] != true || entries[1].Details["restore_lock_job"] != "JLOCK1" {
		t.Fatalf("reopen audit: %+v", entries)
	}
	if page := boss.page(base); strings.Contains(page, "Locked after") {
		t.Fatal("the page still shows the lock")
	}
}
