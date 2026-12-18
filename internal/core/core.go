// SPDX-License-Identifier: AGPL-3.0-only

// Package core holds the domain services of sqsolve: libraries, credentials,
// backups, verification, retention and restores. Resolve databases are a
// black box (ADR 0007): only catalog queries, row counts and pg_dump or
// pg_restore touch them.
package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/config"
	"github.com/donutinit/sqsolve/internal/events"
	"github.com/donutinit/sqsolve/internal/execx"
	"github.com/donutinit/sqsolve/internal/jobs"
	"github.com/donutinit/sqsolve/internal/pg"
	"github.com/donutinit/sqsolve/internal/pgconf"
	"github.com/donutinit/sqsolve/internal/scheduler"
	"github.com/donutinit/sqsolve/internal/secrets"
	"github.com/donutinit/sqsolve/internal/store"
)

// Service is the domain service.
type Service struct {
	Cfg        *config.Config
	DB         *store.DB
	PG         *pg.Client
	Exec       *execx.Runner
	Box        *secrets.Box
	Jobs       *jobs.Manager
	Sched      *scheduler.Scheduler
	Events     *events.Recorder
	Audit      *audit.Log
	Log        *slog.Logger
	InstanceID string
	Now        func() time.Time

	activity activityCache
	hbaMu    sync.Mutex
	hbaLive  string // pg_hba.conf this process last got PostgreSQL to load; guarded by hbaMu
	// hbaErr is what HBAProblem returns. It is set with hbaMu held, so the
	// results land in the order the rewrites ran, and read under hbaErrMu
	// alone, so the dashboard does not wait for a rewrite in progress.
	hbaErrMu sync.Mutex
	hbaErr   error
	stableMu sync.Mutex
	stable   map[string]int
	warned   map[string]bool
	// settingsErr is the error of the last read of the stored settings (nil
	// after one that succeeded), so that a failure is logged when it starts
	// and when it ends, not at every request. Guarded by settingsMu.
	settingsMu  sync.Mutex
	settingsErr error
}

// Settings are the runtime settings editable in the UI.
type Settings struct {
	AdvertisedHost      string         `json:"advertised_host"`
	DefaultPolicy       Policy         `json:"default_policy"`
	InitWindowMinutes   int            `json:"init_window_minutes"`
	TrashDays           int            `json:"trash_days"`
	PrevDays            int            `json:"prev_days"`
	MaintenanceDBAccess bool           `json:"maintenance_db_access"`
	RequireTLS          bool           `json:"require_tls"`
	StaleHours          int            `json:"stale_hours"`
	ImportMaxMB         int            `json:"import_max_mb"`
	ExperimentalKeys    bool           `json:"experimental_resolvedbkey"`
	ExperimentalExports bool           `json:"experimental_exports"`
	TOTPRequiredAdmins  bool           `json:"totp_required_admins"`
	InstanceName        string         `json:"instance_name"`
	Extra               map[string]any `json:"extra,omitempty"`
}

// How many of the most recent backups the factory policies keep. In activity
// mode, 96 are one day of changes every 15 minutes; in cron mode, where a
// backup is taken hours apart, the daily ones already cover more than that.
const (
	KeepLastActivity = 96
	KeepLastCron     = 10
)

// DefaultSettings for a new installation.
func DefaultSettings(tz string) Settings {
	return Settings{
		DefaultPolicy: Policy{
			Enabled: true, Mode: ModeActivity, CheckMinutes: 15, Cron: ActivityCron(15), Timezone: tz,
			KeepLast: KeepLastActivity, KeepDaily: 14, KeepWeekly: 8, KeepMonthly: 12, MinVerified: 1,
		},
		InitWindowMinutes:   60,
		TrashDays:           30,
		PrevDays:            7,
		MaintenanceDBAccess: true,
		StaleHours:          48,
		ImportMaxMB:         20480,
		InstanceName:        "sqsolve",
	}
}

const settingsKey = "runtime"

// MaxRetentionDays caps the trash and previous-state periods: ten years, far
// below what overflows a time.Duration.
const MaxRetentionDays = 3650

// MaxStaleHours caps the hours without a backup before the warning (ten
// years) and MaxImportMB the maximum upload (1 TiB), far below what
// overflows the duration and the byte count computed from them.
const (
	MaxStaleHours = MaxRetentionDays * 24
	MaxImportMB   = 1 << 20
)

// safeSettings stand in for the stored settings while they cannot be read
// (docs 08 §4). They are the factory settings except where a factory value
// could weaken what an administrator configured: the second factor is
// required of administrators; the trash and previous-state periods are the
// longest allowed, so nothing is deleted earlier than configured; and the
// default policy keeps the most backups a policy can keep (every value at
// the maximum Policy.Validate accepts), so a library that takes it as its
// own meanwhile loses no backup the stored one would keep. The experimental
// features stay off. "TLS only" and the access to the maintenance database
// have no safe value: pg_hba.conf is not rewritten without the stored
// settings (SQS-P044). Nothing stores these values: SaveSettings refuses
// while the stored settings cannot be read (SQS-C036).
func safeSettings(tz string) Settings {
	st := DefaultSettings(tz)
	st.TOTPRequiredAdmins = true
	st.TrashDays, st.PrevDays = MaxRetentionDays, MaxRetentionDays
	p := &st.DefaultPolicy
	p.KeepLast, p.KeepDaily, p.KeepWeekly, p.KeepMonthly, p.MinVerified = 1000, 1000, 1000, 1000, 100
	return st
}

// errSettingsUnreadable starts the error of a read of the stored settings
// that failed.
var errSettingsUnreadable = errors.New("SQS-C035 the stored settings could not be read")

// Settings returns the runtime settings with defaults filled in or, while
// the stored settings cannot be read, safeSettings. Use LoadSettings where
// the answer must not come from the stand-in: a change of the settings
// (UpdateSettings) or a page that shows them.
func (s *Service) Settings(ctx context.Context) Settings {
	st, _ := s.storedSettings(ctx)
	return st
}

// LoadSettings is Settings with the error (SQS-C035, with the cause) of a
// read of the stored settings that failed, when it returns safeSettings.
func (s *Service) LoadSettings(ctx context.Context) (Settings, error) {
	st, err := s.storedSettings(ctx)
	if err != nil {
		return st, fmt.Errorf("%w: %w", errSettingsUnreadable, err)
	}
	return st, nil
}

// AdminSecondFactorRequired reports whether administrators must have a
// second factor ("Second factor required for administrators", docs 08 §4).
// While the stored settings cannot be read it is required, and err
// (SQS-C037) refuses what would relax it: removing an administrator's second
// factor.
func (s *Service) AdminSecondFactorRequired(ctx context.Context) (bool, error) {
	st, err := s.LoadSettings(ctx)
	if err != nil {
		return true, fmt.Errorf("SQS-C037 an administrator's second factor is not removed while the stored settings cannot be read, since it counts as required until they can: %w", err)
	}
	return st.TOTPRequiredAdmins, nil
}

// storedSettings is Settings with the cause of a read of the stored
// settings that failed, when it returns safeSettings. Every read goes
// through it, so the start and the end of a failure are logged once.
func (s *Service) storedSettings(ctx context.Context) (Settings, error) {
	st, err := s.readSettings(ctx)
	s.noteSettingsRead(ctx, err)
	if err != nil {
		return safeSettings(s.Cfg.Location.String()), err
	}
	return st, nil
}

// noteSettingsRead logs a failed read of the stored settings when it differs
// from the last one, and the first read that succeeds after one that failed.
// A read that failed because its caller gave up (a closed request, a stopping
// job) says nothing about the stored settings and is not recorded.
func (s *Service) noteSettingsRead(ctx context.Context, err error) {
	if err != nil && ctx.Err() != nil {
		return
	}
	if err != nil {
		err = fmt.Errorf("%w: %w", errSettingsUnreadable, err)
	}
	s.settingsMu.Lock()
	prev := s.settingsErr
	s.settingsErr = err
	s.settingsMu.Unlock()
	if s.Log == nil {
		return
	}
	switch {
	case err != nil && (prev == nil || prev.Error() != err.Error()):
		s.Log.Error("the stored settings cannot be read: until they can, sqsolve requires a second factor of administrators, keeps the trash and previous states for 3650 days, gives a library that becomes active the largest retention and saves no settings", "err", err)
	case err == nil && prev != nil:
		s.Log.Info("the stored settings can be read again")
	}
}

// readSettings reads the stored settings and fills in the defaults.
func (s *Service) readSettings(ctx context.Context) (Settings, error) {
	def := DefaultSettings(s.Cfg.Location.String())
	cur := def
	ok, err := s.DB.GetSetting(ctx, settingsKey, &cur)
	if err != nil || !ok {
		// Settings never saved are the factory ones (a new installation).
		return def, err
	}
	// A default policy stored without an expression was written by 1.2.3 or
	// earlier (the "Schedule (cron)" field saved empty in activity mode) and
	// has been read as the factory policy ever since. It still is: the
	// retention numbers stored with it were never in effect nor shown, and
	// every library that becomes active takes the default policy as its own.
	// SaveSettings no longer stores such a policy.
	dp := &cur.DefaultPolicy
	if dp.Cron == "" {
		*dp = def.DefaultPolicy
	}
	if dp.CheckMinutes == 0 {
		dp.CheckMinutes = def.DefaultPolicy.CheckMinutes
	}
	// In activity mode the expression is the check cadence, as SetPolicy
	// stores it for a library; one stored there by 1.2.1 to 1.2.3 never ran.
	if dp.Adaptive() {
		dp.Cron = dp.EffectiveCron()
	}
	if cur.InitWindowMinutes <= 0 {
		cur.InitWindowMinutes = def.InitWindowMinutes
	}
	if cur.TrashDays <= 0 {
		cur.TrashDays = def.TrashDays
	}
	if cur.PrevDays <= 0 {
		cur.PrevDays = def.PrevDays
	}
	// Values stored before SaveSettings capped them must not overflow the
	// durations computed from them.
	cur.TrashDays = min(cur.TrashDays, MaxRetentionDays)
	cur.PrevDays = min(cur.PrevDays, MaxRetentionDays)
	if cur.StaleHours <= 0 {
		cur.StaleHours = def.StaleHours
	}
	if cur.ImportMaxMB <= 0 {
		cur.ImportMaxMB = def.ImportMaxMB
	}
	cur.StaleHours = min(cur.StaleHours, MaxStaleHours)
	cur.ImportMaxMB = min(cur.ImportMaxMB, MaxImportMB)
	if cur.InstanceName == "" {
		cur.InstanceName = def.InstanceName
	}
	return cur, nil
}

// ValidateAdvertisedHost checks the address the workstations use to reach
// the server: an IP or a name, without a port, a scheme or a path.
func ValidateAdvertisedHost(host string) error {
	if strings.ContainsAny(host, " /\\:\"'<>") {
		return errors.New("SQS-C030 invalid advertised address: type only the IP or the name, without a port")
	}
	return nil
}

// refuseSave is the error of a change of the settings that was not saved
// because the stored ones could not be read (err, SQS-C035).
func refuseSave(err error) error {
	return fmt.Errorf("SQS-C036 the settings were not saved: the stored settings must be read first, so that the factory values never replace them: %w", err)
}

// SettingsWritable returns nil when the stored settings can be read, and
// otherwise the error that UpdateSettings and SaveSettings return then
// (SQS-C036). A form that does more than change the settings (the setup
// wizard) checks it first.
func (s *Service) SettingsWritable(ctx context.Context) error {
	if _, err := s.LoadSettings(ctx); err != nil {
		return refuseSave(err)
	}
	return nil
}

// UpdateSettings applies change to the stored settings and saves the result
// as SaveSettings does. Every form that changes some settings goes through
// it: without the stored settings it refuses (SQS-C036) instead of saving
// the stand-in values over them.
func (s *Service) UpdateSettings(ctx context.Context, by audit.Actor, change func(*Settings)) error {
	st, err := s.LoadSettings(ctx)
	if err != nil {
		return refuseSave(err)
	}
	change(&st)
	return s.SaveSettings(ctx, by, st)
}

// SaveSettings validates and stores settings. It refuses (SQS-C036) while
// the stored settings cannot be read: whoever filled st may have started from
// the stand-in values. When "TLS only" or the access
// to the maintenance database changed, or the last rewrite of pg_hba.conf did
// not take effect (HBAProblem), pg_hba.conf is rewritten afterwards under its
// own audit entry (syncHBAAfter): an error returned at that point is the
// rewrite's, and the settings stay stored. Saving the same settings again
// therefore retries a rewrite that failed.
func (s *Service) SaveSettings(ctx context.Context, by audit.Actor, st Settings) error {
	st.AdvertisedHost = strings.TrimSpace(st.AdvertisedHost)
	if err := ValidateAdvertisedHost(st.AdvertisedHost); err != nil {
		return err
	}
	if err := st.DefaultPolicy.Validate(); err != nil {
		return err
	}
	// As SetPolicy does for a library: in activity mode the stored
	// expression is the check cadence. An empty one would be read back as
	// "no default policy", and a typed one would sit there without effect.
	if st.DefaultPolicy.Adaptive() {
		st.DefaultPolicy.Cron = st.DefaultPolicy.EffectiveCron()
	}
	if st.InitWindowMinutes < 5 || st.InitWindowMinutes > 24*60 {
		return errors.New("SQS-C031 the initialization window must be between 5 and 1440 minutes")
	}
	if st.TrashDays < 1 || st.PrevDays < 1 || st.TrashDays > MaxRetentionDays || st.PrevDays > MaxRetentionDays {
		return fmt.Errorf("SQS-C032 retention periods must be between 1 and %d days", MaxRetentionDays)
	}
	if st.StaleHours < 1 || st.StaleHours > MaxStaleHours {
		return fmt.Errorf("SQS-C033 the hours without a backup before the warning must be between 1 and %d", MaxStaleHours)
	}
	if st.ImportMaxMB < 1 || st.ImportMaxMB > MaxImportMB {
		return fmt.Errorf("SQS-C034 the maximum upload must be between 1 and %d MB", MaxImportMB)
	}
	old, err := s.LoadSettings(ctx)
	if err != nil {
		return refuseSave(err)
	}
	err = s.DB.Tx(ctx, func(tx *sql.Tx) error {
		if err := s.DB.SetSettingTx(ctx, tx, settingsKey, st, by.Name); err != nil {
			return err
		}
		// Every setting as saved (none is a secret), so the entries show
		// what each save changed.
		return s.Audit.RecordTx(ctx, tx, by, "settings.update", "settings", settingsKey, audit.OK, map[string]any{
			"instance_name": st.InstanceName, "advertised_host": st.AdvertisedHost, "default_policy": st.DefaultPolicy,
			"init_window_minutes": st.InitWindowMinutes, "trash_days": st.TrashDays, "prev_days": st.PrevDays,
			"stale_hours": st.StaleHours, "import_max_mb": st.ImportMaxMB, "require_tls": st.RequireTLS,
			"maintenance_db_access": st.MaintenanceDBAccess, "totp_required_admins": st.TOTPRequiredAdmins,
			"experimental_exports": st.ExperimentalExports, "experimental_resolvedbkey": st.ExperimentalKeys,
		})
	})
	if err != nil {
		return err
	}
	if old.RequireTLS != st.RequireTLS || old.MaintenanceDBAccess != st.MaintenanceDBAccess || s.HBAProblem() != nil {
		return s.syncHBAAfter(ctx, by, "settings.update", "settings", settingsKey, map[string]any{
			"require_tls": st.RequireTLS, "maintenance_db_access": st.MaintenanceDBAccess,
		})
	}
	return nil
}

// SyncHBA regenerates pg_hba.conf from the catalog, validates it and reloads
// PostgreSQL. A failed validation restores the previous file, and its error
// says when that failed too. Without the stored settings nothing is written
// (SQS-P044). The file is only taken as applied once a reload in this process
// succeeded, so after a failed validation query or reload (or a restart) the
// next sync validates and reloads again even if the file on disk did not
// change (docs 08 §7).
// Its result is what HBAProblem reports until the next rewrite.
func (s *Service) SyncHBA(ctx context.Context) error {
	s.hbaMu.Lock()
	defer s.hbaMu.Unlock()
	_, err := s.syncHBALocked(ctx, "")
	return err
}

// hbaState reports whether the libraries in state st have pg_hba.conf lines.
func hbaState(st State) bool {
	switch st {
	case StateAwaitingInit, StateActive, StateMaintenance, StateRestoring:
		return true
	}
	return false
}

// syncHBALocked is SyncHBA with hbaMu held. The library whose id is open gets
// its lines whatever its state (openAccess). It returns the server's time
// just before the reload it asked for, or the zero time when the file in
// force was already the one generated.
func (s *Service) syncHBALocked(ctx context.Context, open string) (reloadedAt time.Time, err error) {
	defer func() { s.setHBAProblem(err) }()
	// The factory defaults turn "TLS only" off and open the maintenance
	// database: without the stored settings nothing is rewritten.
	st, err := s.storedSettings(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("SQS-P044 the stored settings could not be read, so pg_hba.conf was not rewritten: %w", err)
	}
	libs, err := s.Libraries(ctx, ListOptions{})
	if err != nil {
		return time.Time{}, err
	}
	var hl []pgconf.HBALibrary
	for _, l := range libs {
		if l.ID != open && !hbaState(l.State) {
			continue
		}
		creds, err := s.Credentials(ctx, l.ID)
		if err != nil {
			return time.Time{}, err
		}
		var roles []string
		for _, c := range creds {
			if c.RevokedAt == nil {
				roles = append(roles, c.PGRole)
			}
		}
		rules, err := s.NetworkRules(ctx, l.ID)
		if err != nil {
			return time.Time{}, err
		}
		var cidrs []string
		for _, r := range rules {
			cidrs = append(cidrs, r.CIDR)
		}
		hl = append(hl, pgconf.HBALibrary{DB: l.DBName, Roles: roles, CIDRs: cidrs})
	}
	content, err := pgconf.HBA(pgconf.HBAOptions{Libraries: hl, MaintenanceDB: st.MaintenanceDBAccess, RequireTLS: st.RequireTLS})
	if err != nil {
		return time.Time{}, err
	}
	changed, err := pgconf.WriteHBA(s.Cfg.PGConfDir(), content)
	if err != nil {
		return time.Time{}, fmt.Errorf("SQS-P041 could not write pg_hba.conf: %w", err)
	}
	if !changed && s.hbaLive == content {
		return time.Time{}, nil
	}
	// Until a reload succeeds nobody knows which rules are in force.
	s.hbaLive = ""
	if errs, err := s.PG.HBAErrors(ctx); err == nil && len(errs) > 0 {
		err := fmt.Errorf("SQS-P042 generated pg_hba.conf is not valid: %s", strings.Join(errs, "; "))
		if rerr := pgconf.RestorePreviousHBA(s.Cfg.PGConfDir()); rerr != nil {
			return time.Time{}, fmt.Errorf("%w. The previous pg_hba.conf could not be put back, so the rejected file stays on disk: %w", err, rerr)
		}
		return time.Time{}, err
	} else if err != nil {
		return time.Time{}, err
	}
	at, err := s.PG.ReloadConfAt(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("SQS-P043 could not reload PostgreSQL: %w", err)
	}
	s.hbaLive = content
	return at, nil
}

// openAccess makes the library whose id it gets reachable in the order a
// client can rely on (K-19, docs 07 §4): first its pg_hba.conf lines are
// written, validated and loaded, as SyncHBA does but whatever the library's
// state, and only then commit gives it, in the catalog, the state that takes
// connections. The caller has its roles and, when it has one, its database
// ready before. hbaMu is held throughout, so no other rewrite reads the
// catalog in between and drops the lines. A rewrite that fails runs nothing
// and the library keeps its state without lines; a commit that fails rewrites
// the file from the catalog again, so the lines go with the state that did
// not change.
func (s *Service) openAccess(ctx context.Context, id string, commit func() error) error {
	s.hbaMu.Lock()
	defer s.hbaMu.Unlock()
	at, err := s.syncHBALocked(ctx, id)
	if err != nil {
		return err
	}
	if !at.IsZero() {
		s.waitHBALoaded(ctx, at)
	}
	if f := hookAccessOpened.Load(); f != nil {
		(*f)(id)
	}
	if err := commit(); err != nil {
		if _, serr := s.syncHBALocked(context.WithoutCancel(ctx), ""); serr != nil {
			s.Log.Warn("the state of a library that was being opened could not be recorded, and its pg_hba.conf lines could not be taken back",
				"library", id, "err", serr)
		}
		return err
	}
	return nil
}

// hookAccessOpened runs in openAccess once the pg_hba.conf lines of the
// library are in force and before its state is recorded (tests).
var hookAccessOpened atomic.Pointer[func(id string)]

// hbaLoadWait bounds how long openAccess waits for PostgreSQL to load a
// rewritten pg_hba.conf.
const hbaLoadWait = 5 * time.Second

// waitHBALoaded waits until PostgreSQL has loaded the configuration files it
// was asked to reload at at: pg_reload_conf only signals the postmaster,
// which loads pg_hba.conf on its own a moment later. A load that cannot be
// confirmed in time is logged and the caller goes on, as it did before it
// waited.
func (s *Service) waitHBALoaded(ctx context.Context, at time.Time) {
	deadline := time.Now().Add(hbaLoadWait)
	for {
		loaded, err := s.PG.ConfLoadedSince(ctx, at)
		if loaded {
			return
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			s.Log.Warn("could not confirm that PostgreSQL loaded the rewritten pg_hba.conf", "err", err)
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// syncHBAAfter rewrites pg_hba.conf for a change whose own audit entry is
// already closed (the settings, the addition of a member), under an entry of
// its own (ADR 0026, docs 08 §9): accepted first, and without it the file is
// not rewritten (SQS-X040); then ok, or failed with the error. cause is the
// action of that change, which is not undone when the rewrite fails.
func (s *Service) syncHBAAfter(ctx context.Context, by audit.Actor, cause, targetType, targetID string, details map[string]any) error {
	details["cause"] = cause
	ran := false
	err := s.Audit.Do(ctx, by, "postgres.hba", targetType, targetID, details, func() error {
		ran = true
		return s.SyncHBA(ctx)
	})
	if !ran && err != nil {
		// The change is stored and not in force, as after a failed rewrite.
		// Taken after any rewrite in progress, which may predate the change.
		s.hbaMu.Lock()
		s.setHBAProblem(err)
		s.hbaMu.Unlock()
	}
	return err
}

// HBAProblem returns why the pg_hba.conf in force may not match the catalog
// and the settings: the error of the last rewrite in this process when it
// failed, or when it was not run for want of its audit entry (SQS-X040). It
// is nil after a rewrite that took effect, and before the first one; every
// start rewrites the file (reconciliation, step 5).
func (s *Service) HBAProblem() error {
	s.hbaErrMu.Lock()
	defer s.hbaErrMu.Unlock()
	return s.hbaErr
}

func (s *Service) setHBAProblem(err error) {
	s.hbaErrMu.Lock()
	s.hbaErr = err
	s.hbaErrMu.Unlock()
}

// ReaderError returns the error a reader of the panel, the API, an event or
// a stored result gets for err (docs 08 §5). A failed connection to
// PostgreSQL names the socket path, the sqsolve_admin role and the database:
// the whole text goes to the process log, in a WARN line that starts with
// what and carries attrs, and only a reader with the diagnostics permission
// (full) gets it; everyone else gets the text up to the driver's part
// (pg.Public). Any other error comes back unchanged and is not logged. The
// result of a hidden error no longer wraps the sentinels: take an HTTP status
// from err.
func (s *Service) ReaderError(err error, what string, full bool, attrs ...any) error {
	text, hidden := pg.Public(err)
	if !hidden {
		return err
	}
	s.Log.Warn(what+": the connection to PostgreSQL failed", append(attrs, "err", err)...)
	if full {
		return err
	}
	return errors.New(text)
}

// AdvertisedHost returns the address workstations should use.
func (s *Service) AdvertisedHost(ctx context.Context) string {
	if h := s.Settings(ctx).AdvertisedHost; h != "" {
		return h
	}
	if s.Cfg.AdvertisedHost != "" {
		return s.Cfg.AdvertisedHost
	}
	return ""
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
