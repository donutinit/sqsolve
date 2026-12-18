// SPDX-License-Identifier: AGPL-3.0-only

package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/core"
	"github.com/donutinit/sqsolve/internal/jobs"
	"github.com/donutinit/sqsolve/internal/store"
)

// K-16: the job page offers Cancel for a queued job of any type (restores
// by replacing, reverts, recreations, the library jobs and the upgrade
// window included) to whoever may start its operation, the same check as
// the route; once such a job runs, only the types that can be cancelled
// while they run keep the button. The API job object says the same in
// "cancellable".
func TestJobPageOffersCancelForQueuedJobs(t *testing.T) {
	a, srv, admin := jobsPanel(t)
	ctx := context.Background()
	boss, bossTok := jobsLogin(t, srv, "boss", jobsAdminPass)
	op, opTok := jobsLogin(t, srv, "op", jobsOpPass)
	button := func(id string) string { return `action="/jobs/` + id + `/cancel"` }
	running := func(id string) {
		t.Helper()
		if _, err := a.DB.ExecContext(ctx, `UPDATE jobs SET state = 'running', started_at = ? WHERE id = ?`, store.NowT(), id); err != nil {
			t.Fatal(err)
		}
	}
	apiCancellable := func(id string) any {
		t.Helper()
		_, _, body := boss.do("GET", "/api/v1/jobs/"+id, nil)
		var out struct {
			Job map[string]any `json:"job"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("job %s: %v\n%s", id, err, body)
		}
		return out.Job["cancellable"]
	}
	for _, typ := range []string{core.JobRestoreReplace, core.JobRestoreRevert, core.JobRestoreRecreate, core.JobLibraryCreate,
		core.JobLibraryDelete, core.JobLibraryUntrash, core.JobLibraryPurge, core.JobUpgradeWindow} {
		j, err := a.Jobs.Enqueue(ctx, typ, "LIB-"+typ, nil, admin)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(boss.page("/jobs/"+j.ID), button(j.ID)) {
			t.Errorf("no Cancel for a queued %s", typ)
		}
		if apiCancellable(j.ID) != true {
			t.Errorf("the API says a queued %s cannot be cancelled", typ)
		}
		// The operator may not start these operations: no button, and the
		// route refuses it.
		if strings.Contains(op.page("/jobs/"+j.ID), button(j.ID)) {
			t.Errorf("Cancel offered to an operator for a queued %s", typ)
		}
		running(j.ID)
		if strings.Contains(boss.page("/jobs/"+j.ID), button(j.ID)) {
			t.Errorf("Cancel offered for a running %s, which cannot be cancelled while it runs", typ)
		}
		if apiCancellable(j.ID) != false {
			t.Errorf("the API says a running %s can be cancelled", typ)
		}
	}
	// A type that can be cancelled while it runs keeps its button, for the
	// operator too, who may start it.
	b, _ := a.Jobs.Enqueue(ctx, core.JobBackupCreate, "LIB1", core.BackupParams{Kind: core.KindManual}, admin)
	for _, state := range []string{"queued", "running"} {
		if state == "running" {
			running(b.ID)
		}
		if !strings.Contains(op.page("/jobs/"+b.ID), button(b.ID)) {
			t.Errorf("no Cancel for the operator on a %s backup", state)
		}
	}

	// Cancelling from the page: a queued revert ends cancelled before it
	// starts, with the entries of job.cancel (accepted first, ADR 0026) and
	// the result of restore.revert; the page then offers no Cancel but the
	// way back to the operation.
	rv, err := a.Jobs.Enqueue(ctx, core.JobRestoreRevert, "LIB2", core.RestoreParams{TerminateSessions: true}, admin,
		jobs.Audited("restore.revert", "library", "LIB2", map[string]any{"prev": "lib2__prev_x"}))
	if err != nil {
		t.Fatal(err)
	}
	if st, _, _ := op.do("POST", "/jobs/"+rv.ID+"/cancel", url.Values{"csrf": {opTok}}); st != http.StatusForbidden {
		t.Fatalf("operator cancel of a queued revert: %d", st)
	}
	if _, loc, msg := fxPost(boss, "/jobs/"+rv.ID+"/cancel", url.Values{"csrf": {bossTok}}); loc != "/jobs/"+rv.ID || msg != "Cancellation requested." {
		t.Fatalf("cancel of a queued revert: %s %q", loc, msg)
	}
	g, _ := a.Jobs.Get(ctx, rv.ID)
	if g.State != jobs.Cancelled || g.StartedAt != nil {
		t.Fatalf("queued revert after cancel: %+v", g)
	}
	es := auditEntries(t, a, "job.cancel")
	if len(es) != 3 || es[0].Outcome != audit.OK || es[1].Outcome != audit.Accepted || es[0].TargetID != rv.ID || es[1].TargetID != rv.ID ||
		es[0].Details["type"] != core.JobRestoreRevert || es[2].Outcome != audit.Denied {
		t.Fatalf("job.cancel audit %+v", es)
	}
	if rs := auditEntries(t, a, "restore.revert"); len(rs) != 2 || rs[0].Outcome != audit.Failed || rs[0].Details["state"] != string(jobs.Cancelled) ||
		rs[1].Outcome != audit.Accepted {
		t.Fatalf("restore.revert audit %+v", rs)
	}
	page := boss.page("/jobs/" + rv.ID)
	if strings.Contains(page, button(rv.ID)) || !strings.Contains(page, `href="/libraries/LIB2/revert"`) {
		t.Fatal("the page of the cancelled revert offers Cancel or not the way back to the revert")
	}
}
