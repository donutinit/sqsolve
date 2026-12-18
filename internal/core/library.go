// SPDX-License-Identifier: AGPL-3.0-only

package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/events"
	"github.com/donutinit/sqsolve/internal/jobs"
	"github.com/donutinit/sqsolve/internal/pg"
	"github.com/donutinit/sqsolve/internal/scheduler"
	"github.com/donutinit/sqsolve/internal/secrets"
	"github.com/donutinit/sqsolve/internal/store"
	"github.com/donutinit/sqsolve/internal/ulid"
)

// State of a library (docs 07 §4).
type State string

// States.
const (
	StateProvisioning State = "provisioning"
	StateAwaitingInit State = "awaiting_init"
	StateInitExpired  State = "init_expired"
	StateActive       State = "active"
	StateMaintenance  State = "maintenance"
	StateRestoring    State = "restoring"
	StateTrashed      State = "trashed"
	StatePurged       State = "purged"
	StateMissing      State = "missing"
)

// Label returns the display label of a state.
func (s State) Label() string {
	switch s {
	case StateProvisioning:
		return "Preparing"
	case StateAwaitingInit:
		return "Waiting for Resolve"
	case StateInitExpired:
		return "Initialization expired"
	case StateActive:
		return "Active"
	case StateMaintenance:
		return "In maintenance"
	case StateRestoring:
		return "Restoring"
	case StateTrashed:
		return "In the trash"
	case StatePurged:
		return "Purged"
	case StateMissing:
		return "No database on the server"
	}
	return string(s)
}

// Tone is the status color family for the UI.
func (s State) Tone() string {
	switch s {
	case StateActive:
		return "ok"
	case StateAwaitingInit, StateProvisioning, StateRestoring:
		return "run"
	case StateMaintenance, StateInitExpired:
		return "warn"
	case StateTrashed, StatePurged:
		return "off"
	case StateMissing:
		return "bad"
	}
	return "off"
}

// Strategies of creation.
const (
	StrategyResolve   = "resolve"   // E1: Resolve creates the database during a window
	StrategyPrecreate = "precreate" // E0: sqsolve creates an empty database (experimental)
	StrategyRestore   = "restore"   // created from a backup
)

// Library is a managed Resolve project library.
type Library struct {
	ID                   string
	Slug                 string
	DisplayName          string
	State                State
	DBName               string
	OwnerRole            string
	Strategy             string
	InitWindowExpiresAt  *time.Time
	InitTableCount       int
	ResolveVersion       string
	Fingerprint          string
	TableCount           int
	FingerprintCheckedAt *time.Time
	ConnLimit            int
	Notes                string
	TrashDB              string
	PrevDB               string
	PrevExpiresAt        *time.Time
	PrevBackupID         string
	CreatedAt            time.Time
	UpdatedAt            time.Time
	TrashedAt            *time.Time
	PurgeAfter           *time.Time
	PurgedAt             *time.Time
	// RestoreLockJob, RestoreLockType and RestoreLockAt name the restore by
	// replacing or the revert that swapped the database and left the library
	// locked: in maintenance, its roles NOLOGIN, until an administrator
	// reopens it after every workstation closed its projects (ADR 0031).
	RestoreLockJob  string
	RestoreLockType string
	RestoreLockAt   *time.Time
}

// RestoreLocked reports whether the library is locked after a restore by
// replacing or a revert (ADR 0031). Such a library is in maintenance, and
// every step that would open it to its roles opens it in maintenance
// instead, until ReopenAfterRestore.
func (l *Library) RestoreLocked() bool { return l.RestoreLockJob != "" }

// StatusLabel is the label of the state shown to people: a library locked
// after a restore is told apart from one an administrator put in
// maintenance.
func (l *Library) StatusLabel() string {
	if l.RestoreLocked() && l.State == StateMaintenance {
		return "Locked after restore"
	}
	return l.State.Label()
}

// Live reports whether the library has a live database that Resolve uses.
func (l *Library) Live() bool {
	return l.State == StateActive || l.State == StateMaintenance || l.State == StateRestoring
}

const libCols = `id, slug, display_name, state, db_name, owner_role, creation_strategy, init_window_expires_at, init_table_count,
	resolve_version, schema_fingerprint, schema_table_count, fingerprint_checked_at, connection_limit, notes, trash_db_name,
	prev_db_name, prev_expires_at, prev_backup_id, created_at, updated_at, trashed_at, purge_after, purged_at,
	restore_lock_job, restore_lock_type, restore_lock_at`

func scanLibrary(row interface{ Scan(...any) error }) (*Library, error) {
	var l Library
	var state, created, updated, lockAt string
	var initExp, fpAt, prevExp, trashed, purgeAfter, purged sql.NullString
	err := row.Scan(&l.ID, &l.Slug, &l.DisplayName, &state, &l.DBName, &l.OwnerRole, &l.Strategy, &initExp, &l.InitTableCount,
		&l.ResolveVersion, &l.Fingerprint, &l.TableCount, &fpAt, &l.ConnLimit, &l.Notes, &l.TrashDB,
		&l.PrevDB, &prevExp, &l.PrevBackupID, &created, &updated, &trashed, &purgeAfter, &purged,
		&l.RestoreLockJob, &l.RestoreLockType, &lockAt)
	if err != nil {
		return nil, err
	}
	l.State = State(state)
	l.InitWindowExpiresAt = store.NullT(initExp)
	l.FingerprintCheckedAt = store.NullT(fpAt)
	l.PrevExpiresAt = store.NullT(prevExp)
	l.CreatedAt = store.ParseT(created)
	l.UpdatedAt = store.ParseT(updated)
	l.TrashedAt = store.NullT(trashed)
	l.PurgeAfter = store.NullT(purgeAfter)
	l.PurgedAt = store.NullT(purged)
	l.RestoreLockAt = store.NullT(sql.NullString{String: lockAt, Valid: lockAt != ""})
	return &l, nil
}

// ErrLibraryNotFound is returned for unknown libraries.
var ErrLibraryNotFound = errors.New("SQS-L002 library not found")

// Library returns one library by id. Any error other than ErrLibraryNotFound
// is a failure of the catalog (store.Failed).
func (s *Service) Library(ctx context.Context, id string) (*Library, error) {
	l, err := scanLibrary(s.DB.QueryRowContext(ctx, `SELECT `+libCols+` FROM libraries WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrLibraryNotFound
	}
	return l, store.ReadError(err)
}

// LibraryBySlug returns the non-purged library with that slug.
func (s *Service) LibraryBySlug(ctx context.Context, slug string) (*Library, error) {
	l, err := scanLibrary(s.DB.QueryRowContext(ctx, `SELECT `+libCols+` FROM libraries WHERE slug = ? AND state <> 'purged'`, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrLibraryNotFound
	}
	return l, store.ReadError(err)
}

// ListOptions filter libraries.
type ListOptions struct {
	States         []State
	IncludePurged  bool
	IncludeTrashed bool
}

// Libraries lists libraries. By default it hides purged ones.
func (s *Service) Libraries(ctx context.Context, o ListOptions) ([]*Library, error) {
	q := `SELECT ` + libCols + ` FROM libraries WHERE 1=1`
	var args []any
	if len(o.States) > 0 {
		q += ` AND state IN (?` + strings.Repeat(",?", len(o.States)-1) + `)`
		for _, st := range o.States {
			args = append(args, string(st))
		}
	} else if !o.IncludePurged {
		q += ` AND state <> 'purged'`
	}
	q += ` ORDER BY display_name COLLATE NOCASE, slug`
	rows, err := s.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, store.ReadError(err)
	}
	defer rows.Close()
	var out []*Library
	for rows.Next() {
		l, err := scanLibrary(rows)
		if err != nil {
			return nil, store.ReadError(err)
		}
		out = append(out, l)
	}
	return out, store.ReadError(rows.Err())
}

// setState records the state of a library. A library locked after a restore
// (ADR 0031) that would become active becomes maintenance instead: only
// ReopenAfterRestore opens it.
func (s *Service) setState(ctx context.Context, id string, st State) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE libraries SET state = CASE WHEN ? = 'active' AND restore_lock_job <> '' THEN 'maintenance' ELSE ? END, updated_at = ? WHERE id = ?`,
		string(st), string(st), store.NowT(), id)
	return err
}

// ValidateDisplayName checks the visible name.
func ValidateDisplayName(n string) (string, error) {
	n = strings.TrimSpace(n)
	if n == "" || utf8.RuneCountInString(n) > 80 {
		return "", errors.New("SQS-L003 the display name must be 1 to 80 characters long")
	}
	for _, r := range n {
		if r < 0x20 || r == 0x7f {
			return "", errors.New("SQS-L003 the display name cannot contain control characters")
		}
	}
	return n, nil
}

// SuggestSlug turns a display name into a valid slug.
func SuggestSlug(name string) string {
	repl := strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n", "Á", "a", "É", "e", "Í", "i", "Ó", "o", "Ú", "u", "Ñ", "n")
	name = strings.ToLower(repl.Replace(name))
	var b strings.Builder
	lastUnderscore := false
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastUnderscore = false
		default:
			if !lastUnderscore && b.Len() > 0 {
				b.WriteByte('_')
				lastUnderscore = true
			}
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" || out[0] < 'a' || out[0] > 'z' {
		out = "library_" + out
	}
	if len(out) > 40 {
		out = strings.TrimRight(out[:40], "_")
	}
	for len(out) < 3 {
		out += "_x"
	}
	for _, p := range []string{"pg_", "sqsolve", "template", "postgres"} {
		if strings.HasPrefix(out, p) {
			out = "lib_" + out
			if len(out) > 40 {
				out = out[:40]
			}
		}
	}
	return strings.TrimRight(out, "_")
}

// CreateInput describes a new library.
type CreateInput struct {
	DisplayName string
	Slug        string
	Strategy    string
	Notes       string
}

// SlugAvailable checks the catalog and the server.
func (s *Service) SlugAvailable(ctx context.Context, slug string) error {
	if err := pg.ValidateSlug(slug); err != nil {
		return err
	}
	// A catalog that cannot be read says nothing about the identifier.
	if _, err := s.LibraryBySlug(ctx, slug); err == nil {
		return fmt.Errorf("SQS-L004 a library with identifier %q already exists", slug)
	} else if !errors.Is(err, ErrLibraryNotFound) {
		return err
	}
	if taken, err := s.PG.DatabaseNameTaken(ctx, slug); err != nil {
		return err
	} else if taken {
		return fmt.Errorf("SQS-L005 a database %q already exists on the server (you can adopt it from Maintenance)", slug)
	}
	if ok, err := s.PG.RoleExists(ctx, slug); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("SQS-L006 a role %q already exists on the server", slug)
	}
	return nil
}

// CreateLibrary registers a library and enqueues its creation.
func (s *Service) CreateLibrary(ctx context.Context, by audit.Actor, in CreateInput) (*Library, *jobs.Job, error) {
	name, err := ValidateDisplayName(in.DisplayName)
	if err != nil {
		return nil, nil, err
	}
	if in.Strategy == "" {
		in.Strategy = StrategyResolve
	}
	if in.Strategy != StrategyResolve && in.Strategy != StrategyPrecreate {
		return nil, nil, errors.New("SQS-L007 unknown creation strategy")
	}
	if err := s.SlugAvailable(ctx, in.Slug); err != nil {
		return nil, nil, err
	}
	id := ulid.New()
	now := store.NowT()
	_, err = s.DB.ExecContext(ctx, `INSERT INTO libraries(id, slug, display_name, state, db_name, owner_role, creation_strategy, notes, created_at, updated_at)
		VALUES (?, ?, ?, 'provisioning', ?, ?, ?, ?, ?, ?)`, id, in.Slug, name, in.Slug, in.Slug, in.Strategy, strings.TrimSpace(in.Notes), now, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, nil, fmt.Errorf("SQS-L004 a library with identifier %q already exists", in.Slug)
		}
		return nil, nil, err
	}
	j, err := s.Jobs.Enqueue(ctx, JobLibraryCreate, id, map[string]string{"library_id": id}, by,
		jobs.Audited("library.create", "library", id, map[string]any{"slug": in.Slug, "name": name, "strategy": in.Strategy}))
	if err != nil {
		return nil, nil, s.forgetProvisioning(ctx, id, err)
	}
	l, err := s.Library(ctx, id)
	return l, j, err
}

// forgetProvisioning removes the row of a new library whose job could not be
// queued (for example without its audit entry), so the same request can be
// made again; nothing else exists for it yet. cause is returned.
//
// Enqueue can also fail once its transaction is committed (the request was
// cancelled before the job was read back): the job is queued then and needs
// its row, so a library that has a job is kept.
func (s *Service) forgetProvisioning(ctx context.Context, id string, cause error) error {
	c := context.WithoutCancel(ctx)
	var queued int
	if err := s.DB.QueryRowContext(c, `SELECT count(*) FROM jobs WHERE library_id = ?`, id).Scan(&queued); err != nil {
		s.Log.Error("could not tell whether the job of a new library was queued; its row was kept", "library", id, "err", err)
		return cause
	}
	if queued > 0 {
		return cause
	}
	if _, err := s.DB.ExecContext(c, `DELETE FROM backup_policies WHERE library_id = ?`, id); err != nil {
		s.Log.Error("could not remove the policy of a library that was not queued", "library", id, "err", err)
	}
	if _, err := s.DB.ExecContext(c, `DELETE FROM libraries WHERE id = ? AND state = 'provisioning'`, id); err != nil {
		s.Log.Error("could not remove a library that was not queued", "library", id, "err", err)
	}
	return cause
}

// creationCancelled settles a library whose creation (library.create) or
// restore as a new library (restore.new) was cancelled while queued. Only
// its catalog row exists, nothing on the server, and the row would stay
// "provisioning", with its identifier taken, until the next start: it is
// purged, as a creation that failed is. If this write fails, the next start
// does it (reconciliation of a library left provisioning).
func (s *Service) creationCancelled(ctx context.Context, j *jobs.Job) {
	if j.LibraryID == "" {
		return
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE libraries SET state = 'purged', purged_at = ?, notes = notes || ? WHERE id = ? AND state = 'provisioning'`,
		store.NowT(), "\n[creation cancelled before it started]", j.LibraryID); err != nil {
		s.Log.Error("could not purge a library whose creation was cancelled; the next start does it", "library", j.LibraryID, "job", j.ID, "err", err)
	}
}

func (s *Service) runLibraryCreate(ctx context.Context, r *jobs.Run) error {
	l, err := s.Library(ctx, r.Job.LibraryID)
	if err != nil {
		return err
	}
	if l.State != StateProvisioning {
		return fmt.Errorf("SQS-L010 the library is not being prepared (%s)", l.State.Label())
	}
	createdRole, createdDB := false, false
	// rollback drops only what this run created.
	rollback := func(cause error) error {
		c := context.WithoutCancel(ctx)
		if createdDB {
			s.PG.DropDatabase(c, l.DBName)
		}
		if createdRole {
			s.PG.DropRole(c, l.OwnerRole)
		}
		s.DB.ExecContext(c, `UPDATE library_credentials SET revoked_at = ? WHERE library_id = ?`, store.NowT(), l.ID)
		s.DB.ExecContext(c, `UPDATE libraries SET state = 'purged', purged_at = ?, notes = notes || ? WHERE id = ?`, store.NowT(), "\n[creation failed] "+cause.Error(), l.ID)
		s.SyncHBA(c)
		return cause
	}
	err = r.Step("validate", func() error {
		if db, err := s.PG.Database(ctx, l.DBName); err != nil {
			return err
		} else if db != nil {
			return fmt.Errorf("SQS-L005 a database %q already exists on the server", l.DBName)
		}
		if ok, err := s.PG.RoleExists(ctx, l.OwnerRole); err != nil {
			return err
		} else if ok {
			return fmt.Errorf("SQS-L006 a role %q already exists on the server", l.OwnerRole)
		}
		return nil
	})
	if err != nil {
		return rollback(err)
	}
	r.Progress(20)
	err = r.Step("create_role", func() error {
		pass := secrets.GeneratePassword(24)
		v, err := pg.ScramVerifier(pass)
		if err != nil {
			return err
		}
		if err := s.PG.CreateLibraryRole(ctx, l.OwnerRole, pg.RoleOptions{Verifier: v, Login: true, CreateDB: l.Strategy == StrategyResolve, ConnLimit: -1}); err != nil {
			return err
		}
		createdRole = true
		_, err = s.addCredential(ctx, l.ID, "owner", l.OwnerRole, "", pass)
		r.Infof("Role %s created", l.OwnerRole)
		return err
	})
	if err != nil {
		return rollback(err)
	}
	r.Progress(50)
	if l.Strategy == StrategyPrecreate {
		err = r.Step("create_database", func() error {
			if err := s.createDatabase(ctx, l.DBName, l.OwnerRole); err != nil {
				return err
			}
			createdDB = true
			return s.PG.SecureDatabase(ctx, l.DBName, []string{l.OwnerRole})
		})
		if err != nil {
			return rollback(err)
		}
	}
	r.Progress(80)
	// The role and, with E0, the database are ready: the library's
	// pg_hba.conf lines are put in force before the catalog makes it active
	// (E0) or opens its window (E1), so a client that connects as soon as it
	// sees that state is let in (openAccess, K-19).
	err = r.Step("network_access", func() error {
		if l.Strategy == StrategyPrecreate {
			if err := s.openAccess(ctx, l.ID, func() error {
				_, err := s.DB.ExecContext(ctx, `UPDATE libraries SET state = 'active', updated_at = ? WHERE id = ?`, store.NowT(), l.ID)
				return err
			}); err != nil {
				return err
			}
			return s.ensurePolicy(ctx, l.ID)
		}
		var exp time.Time
		if err := s.openAccess(ctx, l.ID, func() error {
			exp = s.now().Add(time.Duration(s.Settings(ctx).InitWindowMinutes) * time.Minute)
			_, err := s.DB.ExecContext(ctx, `UPDATE libraries SET state = 'awaiting_init', init_window_expires_at = ?, init_table_count = -1, updated_at = ? WHERE id = ?`,
				store.T(exp), store.NowT(), l.ID)
			return err
		}); err != nil {
			return err
		}
		r.Infof("Initialization window open until %s", exp.In(s.Cfg.Location).Format("15:04"))
		return nil
	})
	if err != nil {
		return rollback(err)
	}
	s.Events.Emit(ctx, events.Event{Type: events.LibraryCreated, LibraryID: l.ID, JobID: r.Job.ID,
		Message: fmt.Sprintf("Created library %q", l.DisplayName)})
	r.SetResult(map[string]string{"library_id": l.ID})
	return nil
}

// ReopenInitWindow lets Resolve initialize the library again.
func (s *Service) ReopenInitWindow(ctx context.Context, by audit.Actor, id string) error {
	l, err := s.Library(ctx, id)
	if err != nil {
		return err
	}
	if l.State != StateInitExpired && l.State != StateAwaitingInit {
		return errors.New("SQS-L011 the library is not waiting for initialization")
	}
	return s.Audit.Do(ctx, by, "library.init_window", "library", id, nil, func() error {
		if err := s.PG.SetRoleCreateDB(ctx, l.OwnerRole, true); err != nil {
			return err
		}
		// The lines of an expired window are back in force before the
		// catalog says the window is open (openAccess, K-19).
		err := s.openAccess(ctx, id, func() error {
			exp := s.now().Add(time.Duration(s.Settings(ctx).InitWindowMinutes) * time.Minute)
			_, err := s.DB.ExecContext(ctx, `UPDATE libraries SET state = 'awaiting_init', init_window_expires_at = ?, init_table_count = -1, updated_at = ? WHERE id = ?`, store.T(exp), store.NowT(), id)
			return err
		})
		if err != nil && l.State == StateInitExpired {
			// The library keeps its state: an expired window does not keep
			// CREATEDB, which nothing takes back in that state.
			err = errors.Join(err, s.PG.SetRoleCreateDB(context.WithoutCancel(ctx), l.OwnerRole, false))
		}
		return err
	})
}

// WatchInit checks libraries waiting for Resolve to create their database.
func (s *Service) WatchInit(ctx context.Context) {
	libs, err := s.Libraries(ctx, ListOptions{States: []State{StateAwaitingInit}})
	if err != nil {
		return
	}
	for _, l := range libs {
		if err := s.checkInit(ctx, l); err != nil {
			s.Log.Warn("watching initialization", "library", l.Slug, "err", err)
		}
	}
}

func (s *Service) checkInit(ctx context.Context, l *Library) error {
	if l.InitWindowExpiresAt != nil && s.now().After(*l.InitWindowExpiresAt) {
		if err := s.PG.SetRoleCreateDB(ctx, l.OwnerRole, false); err != nil {
			return err
		}
		if err := s.setState(ctx, l.ID, StateInitExpired); err != nil {
			return err
		}
		s.Events.Emit(ctx, events.Event{Type: events.LibraryInitExpired, Severity: events.Warning, LibraryID: l.ID,
			Message: fmt.Sprintf("The window to initialize %q from Resolve expired; you can reopen it", l.DisplayName)})
		// An expired window takes no connections: its pg_hba.conf lines go.
		return s.SyncHBA(ctx)
	}
	db, err := s.PG.Database(ctx, l.DBName)
	if err != nil {
		return err
	}
	if db == nil {
		s.warnMisnamed(ctx, l)
		return nil
	}
	if db.Owner != l.OwnerRole {
		return fmt.Errorf("database %s is owned by %s, not %s", l.DBName, db.Owner, l.OwnerRole)
	}
	conn, err := s.PG.ConnectDB(ctx, l.DBName)
	if err != nil {
		return err
	}
	fp, err := pg.SchemaFingerprint(ctx, conn)
	conn.Close(context.Background())
	if err != nil || fp.Tables == 0 {
		return err
	}
	// Wait until the table count is stable for three checks in a row.
	s.stableMu.Lock()
	if s.stable == nil {
		s.stable = map[string]int{}
	}
	if fp.Tables != l.InitTableCount {
		s.stable[l.ID] = 0
		s.stableMu.Unlock()
		_, err := s.DB.ExecContext(ctx, `UPDATE libraries SET init_table_count = ? WHERE id = ?`, fp.Tables, l.ID)
		return err
	}
	s.stable[l.ID]++
	n := s.stable[l.ID]
	s.stableMu.Unlock()
	if n < 2 {
		return nil
	}
	return s.activate(ctx, l, fp)
}

// MisnamedDatabases lists databases the library role created with a name
// other than the expected one, which happens when the name typed in Resolve
// is not exactly the identifier.
func (s *Service) MisnamedDatabases(ctx context.Context, l *Library) []string {
	owned, err := s.PG.DatabasesOwnedBy(ctx, l.OwnerRole)
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range owned {
		if d != l.DBName && !pg.IsAuxiliary(d) {
			out = append(out, d)
		}
	}
	return out
}

func (s *Service) warnMisnamed(ctx context.Context, l *Library) {
	for _, d := range s.MisnamedDatabases(ctx, l) {
		key := l.ID + "/" + d
		s.stableMu.Lock()
		if s.warned == nil {
			s.warned = map[string]bool{}
		}
		seen := s.warned[key]
		s.warned[key] = true
		s.stableMu.Unlock()
		if seen {
			continue
		}
		s.Events.Emit(ctx, events.Event{Type: events.LibraryExtraDatabase, Severity: events.Warning, LibraryID: l.ID,
			Message: fmt.Sprintf("Resolve created the database %q, but the library must be named exactly %q. Create it again in Resolve with that name", d, l.DBName)})
	}
}

func (s *Service) activate(ctx context.Context, l *Library, fp pg.Fingerprint) error {
	if err := s.PG.SetRoleCreateDB(ctx, l.OwnerRole, false); err != nil {
		return err
	}
	roles, err := s.activeRoles(ctx, l.ID)
	if err != nil {
		return err
	}
	if err := s.PG.SecureDatabase(ctx, l.DBName, roles); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE libraries SET state = 'active', schema_fingerprint = ?, schema_table_count = ?, fingerprint_checked_at = ?,
		init_window_expires_at = NULL, updated_at = ? WHERE id = ?`, fp.Hash, fp.Tables, store.NowT(), store.NowT(), l.ID)
	if err != nil {
		return err
	}
	if extra, err := s.PG.DatabasesOwnedBy(ctx, l.OwnerRole); err == nil {
		for _, d := range extra {
			if d != l.DBName {
				s.Events.Emit(ctx, events.Event{Type: events.LibraryExtraDatabase, Severity: events.Warning, LibraryID: l.ID,
					Message: fmt.Sprintf("Role %s created another database during the window: %s. Check it on the server", l.OwnerRole, d)})
			}
		}
	}
	if err := s.ensurePolicy(ctx, l.ID); err != nil {
		return err
	}
	s.stableMu.Lock()
	delete(s.stable, l.ID)
	s.stableMu.Unlock()
	s.Events.Emit(ctx, events.Event{Type: events.LibraryActivated, LibraryID: l.ID,
		Message: fmt.Sprintf("Resolve initialized %q; the library is active", l.DisplayName), Data: map[string]any{"tables": fp.Tables}})
	_, err = s.Jobs.Enqueue(ctx, JobBackupCreate, l.ID, BackupParams{Kind: KindManual}, audit.System, jobs.UniqueAny())
	return err
}

// UpdateInput changes editable properties.
type UpdateInput struct {
	DisplayName    string
	Notes          string
	ResolveVersion string
	ConnLimit      int
}

// UpdateLibrary edits a library.
func (s *Service) UpdateLibrary(ctx context.Context, by audit.Actor, id string, in UpdateInput) error {
	l, err := s.Library(ctx, id)
	if err != nil {
		return err
	}
	name, err := ValidateDisplayName(in.DisplayName)
	if err != nil {
		return err
	}
	if in.ConnLimit < -1 || in.ConnLimit > 1000 {
		return errors.New("SQS-L012 invalid connection limit (-1 for unlimited, up to 1000)")
	}
	rv := strings.TrimSpace(in.ResolveVersion)
	if len(rv) > 20 {
		return errors.New("SQS-L013 Resolve version too long")
	}
	if len(in.Notes) > 10000 {
		return errors.New("SQS-L014 notes too long")
	}
	// The connection limit lives on the roles in PostgreSQL, so the entry
	// goes first (ADR 0026).
	return s.Audit.Do(ctx, by, "library.update", "library", id, map[string]any{"name": name, "resolve_version": rv, "connection_limit": in.ConnLimit}, func() error {
		if in.ConnLimit != l.ConnLimit && l.Live() {
			if err := s.applyConnLimit(ctx, l, in.ConnLimit); err != nil {
				return err
			}
		}
		_, err := s.DB.ExecContext(ctx, `UPDATE libraries SET display_name = ?, notes = ?, resolve_version = ?, connection_limit = ?, updated_at = ? WHERE id = ?`,
			name, in.Notes, rv, in.ConnLimit, store.NowT(), id)
		return err
	})
}

// SetMaintenance closes or reopens a library to its workstations (ADR 0024):
// maintenance sets every library role NOLOGIN and keeps the database open, so
// sqsolve_admin can still back it up, restore it or delete it. Sessions that
// are already open keep working unless terminate is set (PoC-09). A session
// that cannot be listed or closed leaves the library in maintenance and is
// reported (SQS-L082) with the number that were closed.
func (s *Service) SetMaintenance(ctx context.Context, by audit.Actor, id string, on, terminate bool) (int, error) {
	l, err := s.Library(ctx, id)
	if err != nil {
		return 0, err
	}
	if on && l.State != StateActive || !on && l.State != StateMaintenance {
		return 0, fmt.Errorf("SQS-L015 cannot change maintenance in state %s", l.State.Label())
	}
	if !on && l.RestoreLocked() {
		return 0, errRestoreLocked(l)
	}
	st, typ, msg := StateActive, events.LibraryMaintenanceOff, "Connections reopened for %q"
	if on {
		st, typ, msg = StateMaintenance, events.LibraryMaintenanceOn, "%q is in maintenance: it does not accept new connections"
	}
	n := 0
	// left is the error of sessions that could not be closed: the library is
	// in maintenance all the same, so its event is still emitted.
	var left error
	details := map[string]any{"on": on, "terminate_sessions": terminate}
	err = s.Audit.Do(ctx, by, "library.maintenance", "library", id, details, func() error {
		if _, err := s.applyAccess(ctx, l, st); err != nil {
			// Put back the access of the state the library stays in.
			s.applyAccess(context.WithoutCancel(ctx), l, l.State)
			return err
		}
		var closeErr error
		if on && terminate {
			n, closeErr = s.terminateRoleSessions(ctx, l)
		}
		details["terminated"] = n
		if err := s.setState(ctx, id, st); err != nil {
			// The catalog keeps the state it had, and so does the access.
			s.applyAccess(context.WithoutCancel(ctx), l, l.State)
			return err
		}
		if closeErr != nil {
			left = fmt.Errorf("SQS-L082 %s is in maintenance and does not accept new connections, but its open sessions could not all be closed (%d closed); close the others from the Activity tab: %w", l.Slug, n, closeErr)
			return left
		}
		return nil
	})
	if err != nil && err != left {
		return 0, err
	}
	s.Events.Emit(ctx, events.Event{Type: typ, LibraryID: id, Message: fmt.Sprintf(msg, l.DisplayName)})
	return n, err
}

// errRestoreLocked refuses to reopen a library locked after a restore without
// the confirmation that every workstation closed its projects (ADR 0031).
func errRestoreLocked(l *Library) error {
	return fmt.Errorf("SQS-R064 %s is locked after a restore (job %s): confirm that every workstation closed the projects of this library, or quit Resolve, before reopening it", l.Slug, l.RestoreLockJob)
}

// ReopenAfterRestore ends the lock that a restore by replacing or a revert
// left on a library (ADR 0031) and opens it to its workstations, as leaving
// maintenance does: LOGIN again for the roles whose credential is active, a
// revoked member stays NOLOGIN. projectsClosed is the administrator's
// confirmation that every workstation closed the library's projects since the
// restore (or quit Resolve); without it nothing changes (SQS-R064). The audit
// entry goes first (ADR 0026), with the job that locked the library.
func (s *Service) ReopenAfterRestore(ctx context.Context, by audit.Actor, id string, projectsClosed bool) error {
	l, err := s.Library(ctx, id)
	if err != nil {
		return err
	}
	if !l.RestoreLocked() || l.State != StateMaintenance {
		return fmt.Errorf("SQS-R065 %s is not locked after a restore (state %s); nothing was changed", l.Slug, l.State.Label())
	}
	if !projectsClosed {
		return errRestoreLocked(l)
	}
	details := map[string]any{"on": false, "restore_lock_job": l.RestoreLockJob, "restore_lock_type": l.RestoreLockType, "projects_closed": true}
	err = s.Audit.Do(ctx, by, "library.maintenance", "library", id, details, func() error {
		open := *l
		open.RestoreLockJob, open.RestoreLockType, open.RestoreLockAt = "", "", nil
		if _, err := s.applyAccess(ctx, &open, StateActive); err != nil {
			s.applyAccess(context.WithoutCancel(ctx), l, StateMaintenance)
			return err
		}
		// Only the lock that was confirmed: a newer restore that locked the
		// library again meanwhile keeps it locked.
		res, err := s.DB.ExecContext(ctx, `UPDATE libraries SET state = 'active', restore_lock_job = '', restore_lock_type = '', restore_lock_at = '', updated_at = ?
			WHERE id = ? AND state = 'maintenance' AND restore_lock_job = ?`, store.NowT(), id, l.RestoreLockJob)
		if err == nil {
			if n, _ := res.RowsAffected(); n != 1 {
				err = fmt.Errorf("SQS-R066 %s changed while it was being reopened; it stays locked, look at it again", l.Slug)
			}
		}
		if err != nil {
			s.applyAccess(context.WithoutCancel(ctx), l, StateMaintenance)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.Events.Emit(ctx, events.Event{Type: events.LibraryMaintenanceOff, LibraryID: id,
		Message: fmt.Sprintf("Connections reopened for %q after its restore; the administrator confirmed that every workstation closed its projects", l.DisplayName)})
	return nil
}

// Reopen opens a library in maintenance to its workstations: SetMaintenance
// off, or ReopenAfterRestore for one locked after a restore, which needs
// projectsClosed.
func (s *Service) Reopen(ctx context.Context, by audit.Actor, id string, projectsClosed bool) error {
	l, err := s.Library(ctx, id)
	if err != nil {
		return err
	}
	if l.RestoreLocked() {
		return s.ReopenAfterRestore(ctx, by, id, projectsClosed)
	}
	_, err = s.SetMaintenance(ctx, by, id, false, false)
	return err
}

// applyAccess makes PostgreSQL grant what state st promises (ADR 0024), so it
// is also the compensation of any step that locked a library. It is
// idempotent and applies every part even if one fails:
//
//   - maintenance: the roles with an active credential cannot log in; the
//     database accepts connections (sqsolve_admin works on it).
//   - active: those roles log in and the database accepts connections.
//   - awaiting_init, init_expired, missing: those roles log in (the owner keeps
//     CREATEDB while the initialization window is open).
//
// For a live database it also repeats the grants and the per-database role of
// the members, which stay behind when another database takes the name. Revoked
// credentials never get LOGIN back. A library locked after a restore gets the
// access of maintenance when st is active. It returns the roles whose login
// changed.
func (s *Service) applyAccess(ctx context.Context, l *Library, st State) ([]string, error) {
	if st == StateActive && l.RestoreLocked() {
		// Locked after a restore (ADR 0031): only ReopenAfterRestore opens it.
		st = StateMaintenance
	}
	switch st {
	case StateActive, StateMaintenance, StateAwaitingInit, StateInitExpired, StateMissing:
	default:
		return nil, nil
	}
	creds, err := s.Credentials(ctx, l.ID)
	if err != nil {
		return nil, err
	}
	var roles, members []string
	for _, c := range creds {
		if c.RevokedAt != nil {
			continue
		}
		roles = append(roles, c.PGRole)
		if c.Kind == "member" {
			members = append(members, c.PGRole)
		}
	}
	changed, loginErr := s.PG.SetRolesLogin(ctx, roles, st != StateMaintenance)
	errs := []error{loginErr}
	switch st {
	case StateActive, StateMaintenance:
		errs = append(errs, s.PG.SecureDatabase(ctx, l.DBName, roles))
		for _, m := range members {
			errs = append(errs, s.PG.SetRoleDefaultRole(ctx, m, l.DBName, l.OwnerRole))
		}
		// In maintenance the database is opened only once every role is
		// NOLOGIN: a role that kept LOGIN must not find it open.
		if st == StateMaintenance && loginErr != nil {
			kept := fmt.Errorf("SQS-L054 not every library role of %s could be set NOLOGIN, so the connections of its database were left as they were", l.Slug)
			return changed, errors.Join(append([]error{kept}, errs...)...)
		}
		errs = append(errs, s.PG.SetAllowConnections(ctx, l.DBName, true))
	case StateAwaitingInit:
		errs = append(errs, s.PG.SetRoleCreateDB(ctx, l.OwnerRole, true))
	}
	return changed, errors.Join(errs...)
}

// terminateRoleSessions ends the sessions of the library roles on its
// database, revoked credentials included. Sessions of sqsolve itself (a
// backup running in maintenance) are kept.
func (s *Service) terminateRoleSessions(ctx context.Context, l *Library) (int, error) {
	roles, err := s.sessionRoles(ctx, l.ID)
	if err != nil {
		return 0, err
	}
	return s.endRoleSessions(ctx, l.DBName, roles)
}

// endRoleSessions ends the sessions of roles on db. It returns how many it
// ended and the first error; a session that cannot be ended does not stop
// the others, and one that ended on its own meanwhile is not an error.
func (s *Service) endRoleSessions(ctx context.Context, db string, roles []string) (int, error) {
	ss, err := s.PG.Sessions(ctx, db)
	if ferr := fault("sessions.list"); ferr != nil {
		err = ferr
	}
	if err != nil {
		return 0, err
	}
	n := 0
	var first error
	for _, x := range ss {
		if !slices.Contains(roles, x.User) {
			continue
		}
		// The fault takes the place of the call, so the session it reports
		// as not closed stays open.
		ok, err := false, fault("sessions.terminate")
		if err == nil {
			ok, err = s.PG.TerminateSession(ctx, db, x.PID, roles)
		}
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		if ok {
			n++
		}
	}
	return n, first
}

// closeSessions ends every session on db before it is renamed. sqsolve_admin
// cannot end a superuser's session (42501): that is reported and not fatal,
// and the rename that follows fails cleanly if the session is still there.
func (s *Service) closeSessions(ctx context.Context, r *jobs.Run, db string) error {
	n, err := s.PG.TerminateAll(ctx, db)
	if n > 0 {
		r.Warnf("Terminated %d sessions", n)
	}
	if pg.IsCode(err, "42501") {
		r.Warnf("Some sessions could not be closed because they belong to a superuser: %v", err)
		return nil
	}
	return err
}

// renameDB renames a database. A session still connected to it (one sqsolve
// cannot close) gives a clear error instead of PostgreSQL's.
func (s *Service) renameDB(ctx context.Context, from, to string) error {
	err := s.PG.RenameDatabase(ctx, from, to)
	if ferr := fault("rename.answer " + to); ferr != nil {
		// A test loses the answer: the rename happened or not, as above.
		err = ferr
	}
	if pg.IsCode(err, "55006") {
		return fmt.Errorf("SQS-L052 the database %s still has sessions sqsolve cannot close (for example a superuser session); close them and try again: %w", from, err)
	}
	return err
}

// renameOutcome tells whether a rename of from to to that returned err took
// effect (K-20). PostgreSQL's own answer (pg.IsServerError) means it did not:
// the statement was refused and rolled back. Any other error may have come
// after the server applied it (the connection broke before its answer), so
// the names are looked up: to taken and from free means it did, the opposite
// that it did not. known is false when the lookup fails or finds neither
// case; the caller then changes nothing more and leaves the decision to
// reconciliation, which looks again at the next start.
func (s *Service) renameOutcome(ctx context.Context, from, to string, err error) (done, known bool) {
	if err == nil {
		return true, true
	}
	if pg.IsServerError(err) {
		return false, true
	}
	c := context.WithoutCancel(ctx)
	toTaken, err1 := s.PG.DatabaseNameTaken(c, to)
	fromTaken, err2 := s.PG.DatabaseNameTaken(c, from)
	if ferr := fault("rename.lookup"); ferr != nil {
		err1 = ferr
	}
	if err1 != nil || err2 != nil {
		return false, false
	}
	switch {
	case toTaken && !fromTaken:
		return true, true
	case fromTaken && !toTaken:
		return false, true
	}
	return false, false
}

// Sessions lists sessions of a library.
func (s *Service) Sessions(ctx context.Context, id string) ([]pg.Session, error) {
	l, err := s.Library(ctx, id)
	if err != nil {
		return nil, err
	}
	if !l.Live() && l.State != StateAwaitingInit {
		return nil, nil
	}
	return s.PG.Sessions(ctx, l.DBName)
}

// TerminateSession ends one session of a library role, revoked credentials
// included.
func (s *Service) TerminateSession(ctx context.Context, by audit.Actor, id string, pid int32) error {
	l, err := s.Library(ctx, id)
	if err != nil {
		return err
	}
	roles, err := s.sessionRoles(ctx, id)
	if err != nil {
		return err
	}
	return s.Audit.Do(ctx, by, "library.session_terminate", "library", id, map[string]any{"pid": pid}, func() error {
		ok, err := s.PG.TerminateSession(ctx, l.DBName, pid, roles)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("SQS-L016 the session no longer exists or does not belong to this library")
		}
		return nil
	})
}

// FingerprintAll refreshes the schema fingerprint of live libraries.
func (s *Service) FingerprintAll(ctx context.Context) {
	libs, err := s.Libraries(ctx, ListOptions{States: []State{StateActive, StateMaintenance}})
	if err != nil {
		return
	}
	for _, l := range libs {
		conn, err := s.PG.ConnectDB(ctx, l.DBName)
		if err != nil {
			continue
		}
		fp, err := pg.SchemaFingerprint(ctx, conn)
		conn.Close(context.Background())
		if err != nil {
			continue
		}
		s.recordFingerprint(ctx, l, fp, "")
	}
}

func (s *Service) recordFingerprint(ctx context.Context, l *Library, fp pg.Fingerprint, jobID string) {
	if fp.Hash != "" && l.Fingerprint != "" && fp.Hash != l.Fingerprint {
		s.Events.Emit(ctx, events.Event{Type: events.LibrarySchemaChanged, Severity: events.Warning, LibraryID: l.ID, JobID: jobID,
			Message: fmt.Sprintf("The structure of %q changed (%d tables). A workstation with another Resolve version probably upgraded it", l.DisplayName, fp.Tables),
			Data:    map[string]any{"before": l.Fingerprint, "after": fp.Hash, "tables_before": l.TableCount, "tables_after": fp.Tables}})
	}
	s.DB.ExecContext(ctx, `UPDATE libraries SET schema_fingerprint = ?, schema_table_count = ?, fingerprint_checked_at = ? WHERE id = ?`,
		fp.Hash, fp.Tables, store.NowT(), l.ID)
	l.Fingerprint, l.TableCount = fp.Hash, fp.Tables
}

// Backup policy modes (ADR 0022).
const (
	// ModeCron runs a backup at every tick of the cron expression.
	ModeCron = "cron"
	// ModeActivity checks every CheckMinutes and backs up only when the
	// library's rows changed since the last successful backup.
	ModeActivity = "activity"
)

// ActivityCron is the check cadence of a policy in activity mode.
func ActivityCron(minutes int) string { return fmt.Sprintf("*/%d * * * *", minutes) }

// Policy is the backup policy of a library.
type Policy struct {
	Enabled      bool   `json:"enabled"`
	Mode         string `json:"mode"`
	CheckMinutes int    `json:"check_minutes"`
	Cron         string `json:"cron"`
	Timezone     string `json:"timezone"`
	KeepLast     int    `json:"keep_last"`
	KeepDaily    int    `json:"keep_daily"`
	KeepWeekly   int    `json:"keep_weekly"`
	KeepMonthly  int    `json:"keep_monthly"`
	MinVerified  int    `json:"min_verified"`
	// LastCheckAt and LastCheckSame describe the last activity check in
	// activity mode: when it ran and whether it found the library unchanged.
	LastCheckAt   *time.Time `json:"last_check_at,omitempty"`
	LastCheckSame bool       `json:"last_check_same"`
}

// Adaptive reports whether the policy backs up according to activity.
func (p Policy) Adaptive() bool { return p.Mode == ModeActivity }

// EffectiveCron is the expression the scheduler runs: the check cadence in
// activity mode, the user's expression otherwise.
func (p Policy) EffectiveCron() string {
	if p.Adaptive() {
		return ActivityCron(p.CheckMinutes)
	}
	return p.Cron
}

// Validate checks a policy.
func (p Policy) Validate() error {
	switch p.Mode {
	case "", ModeCron:
	case ModeActivity:
		switch p.CheckMinutes {
		case 5, 10, 15, 30, 60:
		default:
			return errors.New("SQS-B090 activity-based mode checks every 5, 10, 15, 30 or 60 minutes")
		}
	default:
		return errors.New("SQS-B091 unknown schedule mode")
	}
	if _, err := validateCron(p.EffectiveCron(), p.Timezone); err != nil {
		return err
	}
	// An expression that was typed is checked even when the mode does not
	// run it (activity), so it never sits in the policy without effect.
	if p.Cron != "" && p.Cron != p.EffectiveCron() {
		if _, err := validateCron(p.Cron, p.Timezone); err != nil {
			return err
		}
	}
	for _, v := range []int{p.KeepLast, p.KeepDaily, p.KeepWeekly, p.KeepMonthly} {
		if v < 0 || v > 1000 {
			return errors.New("SQS-B030 retention values must be between 0 and 1000")
		}
	}
	if p.KeepLast+p.KeepDaily+p.KeepWeekly+p.KeepMonthly == 0 {
		return errors.New("SQS-B031 retention must keep at least one backup")
	}
	if p.MinVerified < 1 || p.MinVerified > 100 {
		return errors.New("SQS-B032 keep at least one verified backup (1 to 100)")
	}
	return nil
}

// Policy returns the backup policy of a library: its own, or the default
// policy of Settings while it has none (a library not active yet, or one
// the catalog rebuild registered). Retention applies only a policy of the
// library's own (retainLibrary).
func (s *Service) Policy(ctx context.Context, libraryID string) (Policy, error) {
	p, own, err := s.policyRow(ctx, libraryID)
	if err == nil && !own {
		return s.Settings(ctx).DefaultPolicy, nil
	}
	return p, err
}

// HasOwnPolicy reports whether a library has a backup policy of its own.
func (s *Service) HasOwnPolicy(ctx context.Context, libraryID string) (bool, error) {
	_, own, err := s.policyRow(ctx, libraryID)
	return own, err
}

// policyRow reads the backup_policies row of a library; own is false when
// there is none.
func (s *Service) policyRow(ctx context.Context, libraryID string) (p Policy, own bool, err error) {
	var lastCheck sql.NullString
	err = s.DB.QueryRowContext(ctx, `SELECT enabled, schedule_cron, timezone, keep_last, keep_daily, keep_weekly, keep_monthly, min_verified,
		mode, check_minutes, last_check_at, last_check_same FROM backup_policies WHERE library_id = ?`, libraryID).
		Scan(&p.Enabled, &p.Cron, &p.Timezone, &p.KeepLast, &p.KeepDaily, &p.KeepWeekly, &p.KeepMonthly, &p.MinVerified,
			&p.Mode, &p.CheckMinutes, &lastCheck, &p.LastCheckSame)
	if errors.Is(err, sql.ErrNoRows) {
		return Policy{}, false, nil
	}
	p.LastCheckAt = store.NullT(lastCheck)
	return p, err == nil, store.ReadError(err)
}

// SetPolicy stores the policy and updates the schedules.
func (s *Service) SetPolicy(ctx context.Context, by audit.Actor, libraryID string, p Policy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	l, err := s.Library(ctx, libraryID)
	if err != nil {
		return err
	}
	if p.Mode == "" {
		p.Mode = ModeCron
	}
	// In activity mode the stored expression is the check cadence, so the
	// schedule and the "next runs" preview agree. A missed check is no
	// loss: the next one backs up if anything changed.
	misfire := 12 * time.Hour
	if p.Adaptive() {
		p.Cron = p.EffectiveCron()
		misfire = 24 * time.Hour
	}
	save := func() error {
		_, err := s.DB.ExecContext(ctx, `INSERT INTO backup_policies(library_id, enabled, schedule_cron, timezone, keep_last, keep_daily, keep_weekly, keep_monthly, min_verified, mode, check_minutes, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(library_id) DO UPDATE SET enabled = excluded.enabled, schedule_cron = excluded.schedule_cron, timezone = excluded.timezone,
			keep_last = excluded.keep_last, keep_daily = excluded.keep_daily, keep_weekly = excluded.keep_weekly, keep_monthly = excluded.keep_monthly,
			min_verified = excluded.min_verified, mode = excluded.mode, check_minutes = excluded.check_minutes, updated_at = excluded.updated_at`,
			libraryID, p.Enabled, p.Cron, p.Timezone, p.KeepLast, p.KeepDaily, p.KeepWeekly, p.KeepMonthly, p.MinVerified, p.Mode, p.CheckMinutes, store.NowT())
		if err != nil {
			return err
		}
		enabled := p.Enabled && (l.State == StateActive || l.State == StateMaintenance)
		return s.Sched.Upsert(ctx, ScheduleBackup, libraryID, p.Cron, p.Timezone, enabled, misfire)
	}
	// The policy and its schedule are two writes, so the entry goes first
	// (ADR 0026). sqsolve setting the default policy of a library has no
	// actor and no entry.
	if by.Type == "" {
		return save()
	}
	return s.Audit.Do(ctx, by, "library.policy", "library", libraryID, map[string]any{"policy": p}, save)
}

func (s *Service) ensurePolicy(ctx context.Context, libraryID string) error {
	p, err := s.Policy(ctx, libraryID)
	if err != nil {
		return err
	}
	// In activity mode the expression is not run, and a default policy
	// stored by 1.2.1 may carry one that was never checked: the library
	// gets the cadence of its mode, never no policy at all.
	if p.Adaptive() {
		p.Cron = ""
	}
	return s.SetPolicy(ctx, audit.Actor{}, libraryID, p)
}

func validateCron(cron, tz string) (*time.Location, error) { return scheduler.Validate(cron, tz) }
