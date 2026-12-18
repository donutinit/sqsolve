// SPDX-License-Identifier: AGPL-3.0-only

package web_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/donutinit/sqsolve/internal/app"
	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/auth"
	"github.com/donutinit/sqsolve/internal/core"
)

// unreadable is the read error of stored settings replaced by "{".
const unreadable = "SQS-C035 the stored settings could not be read: unexpected end of JSON input"

// breakStoredSettings replaces the stored settings with a value that does
// not decode, as a damaged row or a value written by another version would.
func breakStoredSettings(t *testing.T, a *app.App) {
	t.Helper()
	if _, err := a.DB.ExecContext(context.Background(), `UPDATE settings SET value = '{' WHERE key = 'runtime'`); err != nil {
		t.Fatal(err)
	}
}

func rawSettings(t *testing.T, a *app.App) string {
	t.Helper()
	var v string
	if err := a.DB.QueryRowContext(context.Background(), `SELECT value FROM settings WHERE key = 'runtime'`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// enrollInPanel enables a second factor for the account signed in on b, as
// the enrollment page does, and returns the CSRF token of the session.
func enrollInPanel(t *testing.T, b *browser) string {
	t.Helper()
	page := b.page("/account/totp")
	m := regexp.MustCompile(`name="secret" value="([A-Z2-7]+)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("enrollment page without a secret:\n%s", page[:min(len(page), 1500)])
	}
	tok := csrf(t, page)
	code, _ := auth.TOTPCode(m[1], auth.Counter(time.Now()))
	if st, _, body := b.do("POST", "/account/totp/enable", url.Values{"csrf": {tok}, "secret": {m[1]}, "code": {code}}); st != http.StatusOK || !strings.Contains(body, "Recovery codes") {
		t.Fatalf("enable: %d", st)
	}
	return tok
}

// K-13: while the stored settings could not be read, the panel took the
// factory settings, which do not require a second factor of administrators:
// an administrator without one was not sent to enroll, and any
// administrator's second factor could be removed. Now it counts as required
// until the settings can be read, and removing an administrator's is refused
// with SQS-C037.
func TestUnreadableSettingsKeepTheSecondFactorRequired(t *testing.T) {
	a, srv := sqliteApp(t)
	ctx := context.Background()
	a.Auth.CreateUser(ctx, audit.System, "boss", "", "tungsten light 3200K", auth.RoleAdmin)
	boss2, _ := a.Auth.CreateUser(ctx, audit.System, "boss2", "", "daylight 5600K!", auth.RoleAdmin)
	op, _ := a.Auth.CreateUser(ctx, audit.System, "op", "", "reference monitor 709", auth.RoleOperator)
	for _, who := range []struct{ name, pass string }{{"boss2", "daylight 5600K!"}, {"op", "reference monitor 709"}} {
		_, p, _, err := a.Auth.Login(ctx, who.name, who.pass, "10.0.0.5", "")
		if err != nil {
			t.Fatal(err)
		}
		secret, _ := a.Auth.BeginTOTP(p.User)
		code, _ := auth.TOTPCode(secret, auth.Counter(time.Now()))
		if _, err := a.Auth.EnableTOTP(ctx, p, secret, code); err != nil {
			t.Fatal(err)
		}
	}
	st := a.Svc.Settings(ctx)
	st.TOTPRequiredAdmins = true
	if err := a.Svc.SaveSettings(ctx, audit.System, st); err != nil {
		t.Fatal(err)
	}
	breakStoredSettings(t, a)

	b, loc := signIn(t, srv, "boss", "tungsten light 3200K")
	if loc != "/account/totp" {
		t.Fatalf("administrator without a second factor landed on %q while the settings cannot be read", loc)
	}
	for _, p := range []string{"/", "/settings", "/account", "/health"} {
		if st, loc, _ := b.do("GET", p, nil); st != http.StatusSeeOther || loc != "/account/totp" {
			t.Errorf("GET %s: %d %s", p, st, loc)
		}
	}
	if page := b.page("/account/totp"); !strings.Contains(page, "The stored settings cannot be read, so the second factor is required for administrators until they can") {
		t.Errorf("the enrollment page does not say why:\n%s", page[:min(len(page), 1500)])
	}
	tok := enrollInPanel(t, b)

	// Nobody removes an administrator's second factor meanwhile, their own
	// or another's; an operator's can still be removed.
	const kept = "SQS-C037 an administrator's second factor is not removed while the stored settings cannot be read, since it counts as required until they can: " + unreadable
	if _, loc, msg := fxPost(b, "/account/totp/disable", url.Values{"csrf": {tok}}); loc != "/account" || msg != kept {
		t.Errorf("removing one's own second factor: %s %q", loc, msg)
	}
	if _, loc, msg := fxPost(b, "/settings/users/"+boss2.ID+"/totp", url.Values{"csrf": {tok}}); loc != "/settings?tab=users" || msg != kept {
		t.Errorf("removing another administrator's second factor: %s %q", loc, msg)
	}
	for _, id := range []string{boss2.ID} {
		if u, _ := a.Auth.UserByID(ctx, id); !u.TOTPEnabled {
			t.Fatal("an administrator's second factor was removed")
		}
	}
	if u, _ := a.Auth.UserByName(ctx, "boss"); !u.TOTPEnabled {
		t.Fatal("the administrator's own second factor was removed")
	}
	if _, _, msg := fxPost(b, "/settings/users/"+op.ID+"/totp", url.Values{"csrf": {tok}}); msg != "Second factor disabled for that user." {
		t.Errorf("removing an operator's second factor: %q", msg)
	}
	if es := auditEntries(t, a, "auth.totp_disable"); len(es) != 1 || es[0].TargetID != op.ID {
		t.Errorf("second factor removals recorded: %+v", es)
	}

	// Once the stored settings can be read again and do not require it, an
	// administrator's second factor can be removed again.
	st.TOTPRequiredAdmins = false
	if err := a.DB.SetSetting(ctx, "runtime", st, "test"); err != nil {
		t.Fatal(err)
	}
	if _, _, msg := fxPost(b, "/settings/users/"+boss2.ID+"/totp", url.Values{"csrf": {tok}}); msg != "Second factor disabled for that user." {
		t.Errorf("removing another administrator's second factor once the settings can be read: %q", msg)
	}
}

// K-13: Settings, General showed the factory values while the stored
// settings could not be read, and saving the page stored them. Now the tab
// says why, offers no form, and a save is refused with SQS-C036, leaving the
// stored settings and the audit log as they were. Once the settings can be
// read again the form is back with the stored values.
func TestUnreadableSettingsAreNotShownNorReplaced(t *testing.T) {
	a, srv, _ := jobsPanel(t)
	ctx := context.Background()
	st := a.Svc.Settings(ctx)
	st.InstanceName, st.TrashDays, st.PrevDays, st.DefaultPolicy.KeepDaily = "Studio B", 60, 30, 90
	if err := a.Svc.SaveSettings(ctx, audit.System, st); err != nil {
		t.Fatal(err)
	}
	boss, _ := jobsLogin(t, srv, "boss", jobsAdminPass)
	tok := enrollInPanel(t, boss)
	op, _ := jobsLogin(t, srv, "op", jobsOpPass)
	breakStoredSettings(t, a)
	before := len(auditEntries(t, a, "settings.update"))

	for who, b := range map[string]*browser{"boss": boss, "op": op} {
		page := b.page("/settings")
		if !strings.Contains(page, html.EscapeString(unreadable)+". Until they can be read, a second factor is required of administrators, the trash and previous states are kept for 3650 days") {
			t.Errorf("%s: the general tab does not say why:\n%s", who, page)
		}
		for _, field := range []string{`action="/settings/general"`, `name="trash_days"`, `name="name"`, `name="totp_required"`} {
			if strings.Contains(page, field) {
				t.Errorf("%s: the general tab offers %s while the settings cannot be read", who, field)
			}
		}
	}
	// What the page showed in 1.2.6: the factory values, saved as they were.
	form := url.Values{"csrf": {tok}, "name": {"sqsolve"}, "host": {""}, "init_window": {"60"}, "trash_days": {"30"},
		"prev_days": {"7"}, "stale_hours": {"48"}, "import_max_mb": {"20480"}, "maintenance_db": {"on"},
		"default_mode": {"activity"}, "default_check_minutes": {"15"}, "keep_last": {"10"}, "keep_daily": {"14"}, "keep_weekly": {"8"}, "keep_monthly": {"12"}}
	want := "SQS-C036 the settings were not saved: the stored settings must be read first, so that the factory values never replace them: " + unreadable
	if st, loc, msg := fxPost(boss, "/settings/general", form); st != http.StatusSeeOther || loc != "/settings" || msg != want {
		t.Fatalf("save over unreadable settings: %d %s %q", st, loc, msg)
	}
	if raw := rawSettings(t, a); raw != "{" {
		t.Fatalf("the stored settings were replaced: %s", raw)
	}
	if n := len(auditEntries(t, a, "settings.update")); n != before {
		t.Fatalf("a refused save was recorded: %d entries, %d before", n, before)
	}

	// The settings can be read again: the form is back with the stored values.
	if err := a.DB.SetSetting(ctx, "runtime", st, "test"); err != nil {
		t.Fatal(err)
	}
	page := boss.page("/settings")
	for _, want := range []string{`name="name" value="Studio B"`, `name="trash_days" value="60"`, `name="prev_days" value="30"`, `name="keep_daily" value="90"`} {
		if !strings.Contains(page, want) {
			t.Errorf("the general tab lacks %s once the settings can be read", want)
		}
	}
	if strings.Contains(page, "Until they can be read") {
		t.Error("the general tab still reports the read error")
	}
}

// K-13: the setup wizard stored its choices over settings it could not read.
// Now it checks them before the administrator is created, so a refusal
// spends neither the installation code nor the account.
func TestSetupRefusesWhileTheSettingsCannotBeRead(t *testing.T) {
	ctx := context.Background()
	a, srv := sqliteApp(t)
	if err := a.DB.SetSetting(ctx, "runtime", core.DefaultSettings("UTC"), "test"); err != nil {
		t.Fatal(err)
	}
	breakStoredSettings(t, a)
	a.PrepareInstallCode(ctx)
	code := a.InstallCode()
	b := newBrowser(t, srv)
	form := url.Values{"csrf": {csrf(t, b.page("/setup"))}, "code": {code}, "username": {"diego"}, "password": {jobsAdminPass},
		"password2": {jobsAdminPass}, "host": {"192.168.1.10"}, "name": {"Studio"}, "preset": {"daily"}}
	st, loc, _ := b.do("POST", "/setup", form)
	if st != http.StatusSeeOther || !strings.HasPrefix(loc, "/setup?") {
		t.Fatalf("setup over unreadable settings: %d %s", st, loc)
	}
	if f := flashOf(b); f != "SQS-C036 the settings were not saved: the stored settings must be read first, so that the factory values never replace them: "+unreadable {
		t.Fatalf("notice %q", f)
	}
	if has, err := a.Auth.HasAdmin(ctx); err != nil || has {
		t.Fatalf("the administrator was created: %v %v", has, err)
	}
	if a.InstallCode() != code {
		t.Fatal("a refused setup spent the installation code")
	}
	if raw := rawSettings(t, a); raw != "{" {
		t.Fatalf("the stored settings were replaced: %s", raw)
	}
	if err := a.DB.SetSetting(ctx, "runtime", core.DefaultSettings("UTC"), "test"); err != nil {
		t.Fatal(err)
	}
	if _, loc, _ := b.do("POST", "/setup", form); loc != "/setup/kit" {
		t.Fatalf("setup once the settings can be read: %s", loc)
	}
	if got := a.Svc.Settings(ctx); got.AdvertisedHost != "192.168.1.10" || got.InstanceName != "Studio" || got.DefaultPolicy.Cron != "0 2 * * *" {
		t.Fatalf("settings of the setup were not stored: %+v", got)
	}
}

// K-13: a failed read of the stored settings was not reported anywhere. Now
// the dashboard lists it under Attention, the Health page and sqsolve doctor
// fail the "Stored settings" check with the cause, and the diagnostic bundle
// carries the error instead of factory values; all of it until a read
// succeeds again.
func TestUnreadableSettingsAreReported(t *testing.T) {
	a, srv, _ := jobsPanel(t)
	ctx := context.Background()
	if err := a.Svc.SaveSettings(ctx, audit.System, a.Svc.Settings(ctx)); err != nil {
		t.Fatal(err)
	}
	boss, _ := jobsLogin(t, srv, "boss", jobsAdminPass)
	enrollInPanel(t, boss)
	op, _ := jobsLogin(t, srv, "op", jobsOpPass)
	const attention = "The stored settings cannot be read: a second factor is required of administrators and nothing in Settings can be saved"
	check := func(name string) app.Check {
		for _, c := range app.Doctor(ctx, a) {
			if c.Name == name {
				return c
			}
		}
		t.Fatalf("doctor has no %q check", name)
		return app.Check{}
	}
	if c := check("Stored settings"); c.Status != "ok" || c.Detail != "readable" {
		t.Fatalf("stored settings check while they can be read: %+v", c)
	}
	breakStoredSettings(t, a)
	if c := check("Stored settings"); c.Status != "fail" || c.Detail != unreadable ||
		c.Hint != "until they can be read, sqsolve applies safe values and saves no settings; the user guide says what to do (Troubleshooting, SQS-C035)" {
		t.Fatalf("stored settings check while they cannot be read: %+v", c)
	}
	for who, b := range map[string]*browser{"boss": boss, "op": op} {
		if page := b.page("/"); !strings.Contains(page, html.EscapeString(attention)) {
			t.Errorf("%s: the dashboard does not list the problem", who)
		}
		if page := b.page("/health"); !strings.Contains(page, "Stored settings") || !strings.Contains(page, html.EscapeString(unreadable)) {
			t.Errorf("%s: the Health page does not show the check", who)
		}
	}
	resp, err := boss.c.Get(srv.URL + "/settings/diagnostics")
	if err != nil {
		t.Fatal(err)
	}
	bundle, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(bundle), int64(len(bundle)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Name != "settings.json" {
			continue
		}
		rc, _ := f.Open()
		var got map[string]any
		json.NewDecoder(rc).Decode(&got)
		rc.Close()
		if len(got) != 1 || got["error"] != unreadable {
			t.Errorf("settings.json of the bundle: %v", got)
		}
	}

	// Reads work again: the problem is gone everywhere.
	if err := a.DB.SetSetting(ctx, "runtime", core.DefaultSettings("UTC"), "test"); err != nil {
		t.Fatal(err)
	}
	if c := check("Stored settings"); c.Status != "ok" {
		t.Fatalf("stored settings check after the recovery: %+v", c)
	}
	if page := boss.page("/"); strings.Contains(page, html.EscapeString(attention)) {
		t.Error("the dashboard still lists the problem")
	}
}
