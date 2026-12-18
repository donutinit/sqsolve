// SPDX-License-Identifier: AGPL-3.0-only

package core

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// breakSettings replaces the stored settings with a value that does not
// decode, as a damaged row or a value written by another version would.
func breakSettings(t *testing.T, s *Service, value string) {
	t.Helper()
	if _, err := s.DB.ExecContext(context.Background(), `UPDATE settings SET value = ? WHERE key = ?`, value, settingsKey); err != nil {
		t.Fatal(err)
	}
}

// storedRaw returns the stored settings as they are in SQLite.
func storedRaw(t *testing.T, s *Service) string {
	t.Helper()
	var v string
	if err := s.DB.QueryRowContext(context.Background(), `SELECT value FROM settings WHERE key = ?`, settingsKey).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// customSettings stores settings that differ from the factory ones in every
// field that a fallback could get wrong.
func customSettings(t *testing.T, s *Service) Settings {
	t.Helper()
	ctx := context.Background()
	st := s.Settings(ctx)
	st.InstanceName, st.TrashDays, st.PrevDays, st.StaleHours = "Studio B", 60, 30, 24
	st.TOTPRequiredAdmins, st.ExperimentalExports = false, true
	st.DefaultPolicy.KeepLast, st.DefaultPolicy.KeepDaily = 40, 90
	if err := s.SaveSettings(ctx, bkActor, st); err != nil {
		t.Fatal(err)
	}
	return s.Settings(ctx)
}

// K-13: while the stored settings cannot be read, Settings answered the
// factory settings, which do not require a second factor of administrators
// and keep the trash and previous states for fewer days than an
// administrator may have configured. Now LoadSettings says why with
// SQS-C035, and the values that stand in (safeSettings) never weaken the
// configuration.
func TestUnreadableSettingsFallBackToSafeValues(t *testing.T) {
	ctx := context.Background()
	s, _, _ := auditedCatalog(t)
	customSettings(t, s)
	for _, bad := range []struct{ value, cause string }{
		{"{", "unexpected end of JSON input"},
		{`{"trash_days":"ninety"}`, "json: cannot unmarshal string into Go struct field Settings.trash_days of type int"},
	} {
		breakSettings(t, s, bad.value)
		got, err := s.LoadSettings(ctx)
		if want := "SQS-C035 the stored settings could not be read: " + bad.cause; err == nil || err.Error() != want {
			t.Fatalf("%s: read error %v, want %q", bad.value, err, want)
		}
		if got.DefaultPolicy.Timezone != "UTC" || got.InstanceName != "sqsolve" || got.StaleHours != 48 {
			t.Errorf("%s: the stand-in is not based on the factory settings: %+v", bad.value, got)
		}
		if !got.TOTPRequiredAdmins || got.TrashDays != MaxRetentionDays || got.PrevDays != MaxRetentionDays || got.ExperimentalExports || got.ExperimentalKeys {
			t.Errorf("%s: unsafe stand-in %+v", bad.value, got)
		}
		if p := got.DefaultPolicy; p.KeepLast != 1000 || p.KeepDaily != 1000 || p.KeepWeekly != 1000 || p.KeepMonthly != 1000 || p.MinVerified != 100 || !p.Enabled {
			t.Errorf("%s: default policy of the stand-in %+v", bad.value, p)
		}
		if st := s.Settings(ctx); !st.TOTPRequiredAdmins || st.TrashDays != MaxRetentionDays {
			t.Errorf("%s: Settings does not answer the stand-in: %+v", bad.value, st)
		}
		if req, err := s.AdminSecondFactorRequired(ctx); !req || err == nil ||
			err.Error() != "SQS-C037 an administrator's second factor is not removed while the stored settings cannot be read, since it counts as required until they can: SQS-C035 the stored settings could not be read: "+bad.cause {
			t.Errorf("%s: second factor required %v, %v", bad.value, req, err)
		}
	}
}

// The stand-in keeps the most backups a policy can keep: every value is the
// largest one Validate accepts, so retention with it never deletes a backup
// that a stored default policy would keep.
func TestSafeDefaultPolicyIsTheLargestValidOne(t *testing.T) {
	p := safeSettings("UTC").DefaultPolicy
	if err := p.Validate(); err != nil {
		t.Fatalf("the safe default policy is not valid: %v", err)
	}
	for name, more := range map[string]func(*Policy){
		"keep_last": func(p *Policy) { p.KeepLast++ }, "keep_daily": func(p *Policy) { p.KeepDaily++ },
		"keep_weekly": func(p *Policy) { p.KeepWeekly++ }, "keep_monthly": func(p *Policy) { p.KeepMonthly++ },
		"min_verified": func(p *Policy) { p.MinVerified++ },
	} {
		q := p
		more(&q)
		if q.Validate() == nil {
			t.Errorf("%s of the safe default policy is not the largest valid value", name)
		}
	}
	if d := DefaultSettings("UTC"); d.TOTPRequiredAdmins || d.TrashDays != 30 || d.PrevDays != 7 {
		t.Errorf("the factory settings changed: %+v", d)
	}
}

// K-13: SaveSettings read the current settings to compare them and, while
// they could not be read, stored whatever it was given: the factory values a
// form had been filled with. Now it refuses with SQS-C036, stores nothing and
// writes no audit entry; once the settings can be read again it saves.
func TestSaveSettingsRefusesWithoutTheStoredSettings(t *testing.T) {
	ctx := context.Background()
	s, _, _ := auditedCatalog(t)
	want := customSettings(t, s)
	_, before := auditTrail(t, s)
	breakSettings(t, s, "{")
	err := s.SaveSettings(ctx, bkActor, DefaultSettings("UTC"))
	if msg := "SQS-C036 the settings were not saved: the stored settings must be read first, so that the factory values never replace them: " +
		"SQS-C035 the stored settings could not be read: unexpected end of JSON input"; err == nil || err.Error() != msg {
		t.Fatalf("save over unreadable settings: %v, want %q", err, msg)
	}
	if raw := storedRaw(t, s); raw != "{" {
		t.Fatalf("the stored settings were replaced: %s", raw)
	}
	if _, after := auditTrail(t, s); after != before {
		t.Fatalf("a refused save left audit entries: %q, before %q", after, before)
	}
	if err := s.UpdateSettings(ctx, bkActor, func(st *Settings) { st.InstanceName = "Other" }); err == nil || !strings.HasPrefix(err.Error(), "SQS-C036 ") {
		t.Fatalf("update over unreadable settings: %v", err)
	}
	if err := s.SettingsWritable(ctx); err == nil || !strings.HasPrefix(err.Error(), "SQS-C036 ") {
		t.Fatalf("writable over unreadable settings: %v", err)
	}
	if raw := storedRaw(t, s); raw != "{" {
		t.Fatalf("the stored settings were replaced by an update: %s", raw)
	}

	// Recovery: the stored settings can be read again and changes go on
	// from them, not from the factory values.
	if err := s.DB.SetSetting(ctx, settingsKey, want, "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.SettingsWritable(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSettings(ctx, bkActor, func(st *Settings) { st.InstanceName = "Studio C" }); err != nil {
		t.Fatal(err)
	}
	got := s.Settings(ctx)
	if got.InstanceName != "Studio C" || got.TrashDays != 60 || got.PrevDays != 30 || got.DefaultPolicy.KeepDaily != 90 || !got.ExperimentalExports {
		t.Fatalf("after the update: %+v", got)
	}
	if es, _ := auditTrail(t, s); es[len(es)-1].Action != "settings.update" || es[len(es)-1].Details["instance_name"] != "Studio C" {
		t.Fatalf("last audit entry %+v", es[len(es)-1])
	}
}

// A failed read is logged once, not at every request, until a read succeeds;
// the recovery is logged once too. A read that fails because its caller gave
// up (a closed request) fails closed for that caller and is neither logged
// nor taken for a problem of the stored settings.
func TestUnreadableSettingsAreLoggedOnce(t *testing.T) {
	ctx := context.Background()
	s, _, _ := auditedCatalog(t)
	var buf bytes.Buffer
	s.Log = slog.New(slog.NewJSONHandler(&buf, nil))
	want := customSettings(t, s)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := s.LoadSettings(cancelled); err == nil || !got.TOTPRequiredAdmins {
		t.Fatalf("a cancelled read: %v %+v", err, got)
	}
	breakSettings(t, s, "{")
	for range 3 {
		s.Settings(ctx)
		s.AdminSecondFactorRequired(ctx)
	}
	s.LoadSettings(cancelled)
	breakSettings(t, s, `{"prev_days":[]}`)
	s.Settings(ctx)
	s.Settings(ctx)
	if err := s.DB.SetSetting(ctx, settingsKey, want, "test"); err != nil {
		t.Fatal(err)
	}
	s.Settings(ctx)
	s.Settings(ctx)
	var lines []string
	for _, raw := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var ln map[string]any
		if err := json.Unmarshal([]byte(raw), &ln); err != nil {
			t.Fatalf("log line %q: %v", raw, err)
		}
		e, _ := ln["err"].(string)
		lines = append(lines, strings.TrimSpace(ln["level"].(string)+" "+ln["msg"].(string)+" "+e))
	}
	const msg = "the stored settings cannot be read: until they can, sqsolve requires a second factor of administrators, keeps the trash and previous states for 3650 days, gives a library that becomes active the largest retention and saves no settings"
	wantLines := []string{
		"ERROR " + msg + " SQS-C035 the stored settings could not be read: unexpected end of JSON input",
		"ERROR " + msg + " SQS-C035 the stored settings could not be read: json: cannot unmarshal array into Go struct field Settings.prev_days of type int",
		"INFO the stored settings can be read again",
	}
	if strings.Join(lines, "\n") != strings.Join(wantLines, "\n") {
		t.Fatalf("log:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(wantLines, "\n"))
	}
}

// K-13, deletion times: the previous state of a replace is kept for the
// stored number of days, and while the settings cannot be read for the
// longest period (3650 days), never for the factory 7 days.
func TestPreviousStateKeptForTheLongestPeriodWithoutTheSettings(t *testing.T) {
	ctx := context.Background()
	s, l, _ := auditedCatalog(t)
	customSettings(t, s)
	expiry := func() time.Duration {
		t.Helper()
		got, err := s.Library(ctx, l.ID)
		if err != nil || got.PrevExpiresAt == nil {
			t.Fatalf("library %+v %v", got, err)
		}
		return time.Until(*got.PrevExpiresAt)
	}
	if err := s.recordPrev(ctx, l.ID, "lib__prev_202612170000", "B1"); err != nil {
		t.Fatal(err)
	}
	if d := expiry(); d < 29*24*time.Hour || d > 30*24*time.Hour {
		t.Fatalf("previous state kept for %v with the stored 30 days", d)
	}
	breakSettings(t, s, "{")
	if err := s.recordPrev(ctx, l.ID, "lib__prev_202612170001", "B1"); err != nil {
		t.Fatal(err)
	}
	if d := expiry(); d < (MaxRetentionDays-1)*24*time.Hour {
		t.Fatalf("previous state kept for %v without the stored settings", d)
	}
}

// K-13, retention: a library that becomes active while the settings cannot
// be read takes as its own policy the safe default policy, which keeps every
// backup the stored one would keep, never the factory retention.
func TestPolicyTakenWithoutTheSettingsKeepsEveryBackup(t *testing.T) {
	ctx := context.Background()
	s, l, _ := auditedCatalog(t)
	customSettings(t, s)
	breakSettings(t, s, "{")
	if own, err := s.HasOwnPolicy(ctx, l.ID); err != nil || own {
		t.Fatalf("the library already has a policy: %v %v", own, err)
	}
	if err := s.ensurePolicy(ctx, l.ID); err != nil {
		t.Fatal(err)
	}
	p, err := s.Policy(ctx, l.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p.KeepLast != 1000 || p.KeepDaily != 1000 || p.KeepWeekly != 1000 || p.KeepMonthly != 1000 || p.MinVerified != 100 || !p.Enabled {
		t.Fatalf("policy taken without the stored settings: %+v", p)
	}
	var stored int
	s.DB.QueryRowContext(ctx, `SELECT keep_daily FROM backup_policies WHERE library_id = ?`, l.ID).Scan(&stored)
	if stored != 1000 {
		t.Fatalf("stored keep_daily %d", stored)
	}
}
