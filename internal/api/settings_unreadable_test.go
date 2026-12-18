// SPDX-License-Identifier: AGPL-3.0-only

package api

import (
	"context"
	"testing"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/auth"
)

// K-13: while the stored settings could not be read, the API took the
// factory settings, which do not require a second factor of administrators,
// and let an administrator's browser session without one through. Now the
// second factor counts as required until the settings can be read again;
// API tokens and other roles are not affected (docs 08 §4).
func TestAPIAdminSessionNeedsSecondFactorWhileTheSettingsCannotBeRead(t *testing.T) {
	e := apiServer(t)
	operator := e.as(t, "olga", auth.RoleOperator)
	ctx := context.Background()
	st := e.a.Svc.Settings(ctx)
	st.TOTPRequiredAdmins = true
	if err := e.a.Svc.SaveSettings(ctx, audit.System, st); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `UPDATE settings SET value = '{' WHERE key = 'runtime'`)
	wantProblem(t, "administrator session", e.call(t, "GET", "/api/v1/libraries", "cookie", "", false), 403,
		"SQS-A051 the second factor is required for administrators on this installation: enable it in the panel before continuing")
	if r := e.call(t, "GET", "/api/v1/libraries", e.admin, "", false); r.status != 200 {
		t.Errorf("administrator token: %d %s", r.status, r.body)
	}
	if r := operator.call(t, "GET", "/api/v1/libraries", "cookie", "", false); r.status != 200 {
		t.Errorf("operator session: %d %s", r.status, r.body)
	}

	// Stored settings that can be read again and do not require it let the
	// session through again.
	st.TOTPRequiredAdmins = false
	if err := e.a.DB.SetSetting(ctx, "runtime", st, "test"); err != nil {
		t.Fatal(err)
	}
	if r := e.call(t, "GET", "/api/v1/libraries", "cookie", "", false); r.status != 200 {
		t.Errorf("administrator session once the settings can be read: %d %s", r.status, r.body)
	}
}
