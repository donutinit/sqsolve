# 11. Backups, recovery and automation

## 1. Objectives

| Objective | Default value | Configurable |
|---|---|---|
| RPO (maximum loss) | Activity-based mode (the default): the check interval, 15 min by default, plus the duration of the backup; 24 h with the daily preset; 4 h with the "every 4 hours" presets (§10) | Yes, per library |
| RTO (restoring a library) | Duration of `pg_restore` plus under 1 min of swap | No. Durations by size: to be confirmed (PoC-10 has only one small sample); in the 1.2.2 acceptance a replacement of a test library took 10 to 11 s (`docs/acceptance/1.2.2.md`) |
| Verification | Level 1 on every backup; level 2 weekly on the newest verified backup of each library | No: the weekly schedule is fixed (§12); level 2 can also be run by hand on any backup |
| Most recent verified backup | Never older than 48 h on active libraries (otherwise the `backup.stale` alert) | Yes |

## 2. Protection layers

| Layer | What it protects | In sqsolve |
|---|---|---|
| L1. Logical backups per library on the `backups` volume | Human error, logical corruption, granular restore | Yes |
| L2. Encrypted offsite copy with restic | Loss of the server or of the backups disk | No (§9); on the roadmap (`docs/20-roadmap.md`) |
| L3. PITR with pgBackRest (continuous WAL) | Loss of minutes, not hours | No; a long-term roadmap item (`docs/20-roadmap.md`) |
| L4. Host file system snapshots (ZFS, Btrfs) | The whole host, at block level | No: operational recommendation, outside sqsolve |
| L5. Recovery kit and control plane backup | Rebuild sqsolve on another server | Yes |

Documented recommendation: the `backups` volume on a different disk or pool than `pgdata`, and
at least one copy outside the building, which sqsolve does not make (NAS replication or another
tool of the host, §9).

## 3. Backups volume layout

```
/backups/
  .sqsolve-volume                    marker: {"instance_id": "...", "volume": "backups", "created_at": "..."}
  libraries/
    client_x/
      2026/10/
        client_x_20261018T070000Z_01JB....backup
        client_x_20261018T070000Z_01JB....manifest.json
  _system/
    sqsolve-state-20261018T040000Z.db    daily SQLite copy (VACUUM INTO); the newest 30 are kept
    audit-202610.jsonl                    audit log of the month (control plane backup)
  _import/                                folder for importing external files
```

Every path in the catalog is relative to the volume and names a `.backup` file under `libraries/`,
with its manifest next to it under the same name (`<name>.manifest.json`). sqsolve only reads,
restores, downloads or deletes a backup whose path is clean (no `..`, not absolute) and stays on the
volume once its symlinks are resolved (`fsx.Confined`). A row that does not meet that is never
rewritten or deleted automatically: it is blocked (`SQS-B043`), reported at every start and by the
catalog check as one critical `backup.path_invalid` event, and an administrator reviews it
(`docs/runbooks/invalid-backup-path.md`). A blocked backup does not count as verified for any safety
rule: the latest verified backup, the verified backups retention keeps, the guard on the newest
usable backup, the final backup a purge needs, the backup that covers a previous state before it is
dropped (§7.4) and the backup the activity gate compares with (§10) all skip it.

A path that cannot be checked is blocked too, for as long as the check fails (`SQS-B045`): a
disk error (an I/O error, a folder sqsolve may not enter, a stale mount, a file where a folder
should be) stops `fsx.Confined` before it can say where the path leads, also while it follows a
symlink of the path. A symlink that leads nowhere (its target does not exist, passes through a
file or loops) is not on the volume (`SQS-B043`). Nothing is known about such a backup, so it is
not read, restored, downloaded or deleted, it does not count as verified for the same safety
rules, and retention leaves it alone. The row is not rewritten and cannot be removed with
`sqsolve catalog forget` (`SQS-B044`): the backup may be intact. It counts again,
with no other step, as soon as the check works. Every start and the catalog check report such
rows in one `backup.path_unchecked` event (error) with the first cause. The check of a start
runs in the background, so the panel does not wait for it; it only reports, and every operation
checks the path of its own backup.

A manifest is read only when it is a complete version 1 manifest
(`api/schemas/manifest.v1.json`): `manifest_version` 1, valid IDs, a valid slug, a known kind, a
`file` that is the base name of a `.backup` file, a size and a SHA-256; otherwise `SQS-B042`.
Rebuilding the catalog adds a manifest only when it is valid, stays on the volume and names its
own backup file (`x.manifest.json` next to `x.backup`); the rest are skipped with a warning in
the job log. A library the catalog does not know is registered as `purged` without a policy of
its own. Manifests do not record the policy or the pins of the installation that wrote them, so a
rebuilt backup is not pinned, and retention keeps every backup of such a library until a policy
is saved for it (§6).

Permissions: directories 0700 and files 0600 for the sqsolve UID. The marker is written by
`sqsolve-init` (ADR 0023) and checked before every write (RNF-FIA-04): if the volume is not
mounted, the path exists empty inside the container and writing there would fill the container
layer or the wrong disk. It is also checked before retention or a delete by hand removes a
backup: on an empty folder the files are not there to remove, and recording them as removed
would leave them on the disk, outside the catalog, once it is mounted again. And it is checked
before a backup is taken as proof for a drop, since on an empty folder the path of every backup
still checks (a path that does not exist is not one that leaves the volume): the purge of a
library in the trash stops at `check_backup` with the error of the marker, before its journal
(§7.8), and a previous state is kept (§7.4).

## 4. Backup procedure

Job `backup.create`. Before its first step it checks that the library is `active` or
`maintenance` (`SQS-B003`) and that the backups volume carries its marker (otherwise a critical
`storage.volume_missing` event and `SQS-S001`), and emits `backup.started`. A restore of the
same library never runs at the same time: the per-library lock keeps them apart (§11). Steps
(each is recorded in `job_steps`):

1. **prepare**: the database exists (`SQS-B002`); free space on the backups volume greater than
   or equal to `max(1.5 × size of the newest verified backup, 0.5 × pg_database_size)` (with no
   verified backup, `0.5 × pg_database_size`), otherwise `SQS-B012`.
2. **dump**: on the control connection the database's activity mark is read first (`07` §7),
   outside any transaction; then `BEGIN ISOLATION LEVEL REPEATABLE READ, READ ONLY` and
   `SELECT pg_export_snapshot()`. The mark is stored with the backup (`activity_mark`) and in the
   manifest. Reading it before the snapshot means a write that lands in between is in the dump
   and not in the mark, so the activity gate (§10) backs up once more; in the other order the
   write would be counted in the mark, missing from the dump, and never backed up. Then
   `pg_dump --dbname=<slug> --format=custom --quote-all-identifiers --snapshot=<id>
   --lock-wait-timeout=60000 --file=<path>.partial` (60 s; default `pg_dump` compression, the
   only one sqsolve uses: [PoC-04](acceptance/resolve-21.2.2.md) also tried a separate zstd dump). Credentials through a temporary 0600
   `PGPASSFILE` in the container's `/tmp` (tmpfs), deleted when finished. While `pg_dump` runs,
   in the snapshot's transaction: `SELECT count(*)` for each `public` table listed in the
   catalog (sanitized identifiers; for libraries with more than 10 million estimated rows,
   estimates from `pg_class.reltuples` are used and the manifest says so) and the schema
   fingerprint (`07` §9); then `COMMIT`.
3. **seal**: `fsync` the file, `rename` to `.backup`, `fsync` the directory; SHA-256 of the
   file; `pg_restore --list` reads its header (versions, compression); write the manifest with
   the same atomic pattern; record in the catalog with state `ok`.
4. **verify_l1**: recompute SHA-256 reading from disk and `pg_restore --list` without errors;
   `verify_status = l1_ok`. If it fails: state `failed`, file and manifest deleted, event
   `backup.failed`. A new backup whose check cannot finish (the job was cancelled) is discarded
   with its job. On success the library's schema fingerprint is recorded and the
   `backup.succeeded` event goes out (to the channels whose rules match it, §13).
5. **retention**: the retention of the library (§6) runs at once.

sqsolve makes no offsite copy (§9).

Impact on Resolve: `pg_dump` takes `ACCESS SHARE` locks, which only conflict with DDL (`ALTER`,
`DROP`, `TRUNCATE`). If Resolve requests an exclusive lock during the backup, it waits, and so
do the queries that arrive behind it. Whether this happens in practice is not validated: PoC-10,
which measures it, has not been run. The guide recommends scheduling backups outside Resolve
version upgrade hours.

## 5. Verification

| Level | What it does | When |
|---|---|---|
| L1 | SHA-256 matches the manifest; `pg_restore --list` reads the index | After every backup and before every restore |
| L2 | Restores into `sqsolve_verify_<id8>` with `--no-owner --no-privileges --single-transaction --exit-on-error`; compares per-table counts and fingerprint with the manifest; drops the database | Weekly (Sunday 05:00, `system.verify_all`) for the newest verified backup of each library in `active` or `maintenance`; by hand on any backup |
| L3 | Drill with Resolve: a human restores a backup as a new library, opens it in Resolve and checks a project | By hand; quarterly is recommended. sqsolve does not schedule, remind or record it |

The verification database has `CONNECTION LIMIT 2` (the restore and the comparison) and no
library role can enter (it is not in `pg_hba.conf`).

### 5.1 Outcomes

Only a **verdict** on the content of a backup sets `verify_status = failed` (which makes it
unusable for restores and drops it from "latest verified"):

- the SHA-256 or the size does not match the manifest;
- the manifest or the file is gone, or the manifest is not valid JSON or not a valid version 1
  manifest (`SQS-B042`), while the backups volume carries its marker;
- `pg_restore` starts and exits with an error reading the archive;
- the test restore fails on the content of the archive, or the restored structure or row counts
  differ from the manifest (`SQS-R011`, `SQS-R012`).

A verification that **could not run** is no verdict: not enough space on the database volume
(`SQS-B022`), the job cancelled or the container restarted, the backups volume without its
marker, PostgreSQL unreachable or refusing the session (connections, disk full, memory), or
`pg_restore` that cannot be started. Then `verify_status` stays as it was, the reason is recorded
in `verify_detail` ("The last verification could not run: ..."), a `backup.verify_skipped`
warning is emitted (never `backup.verify_failed`) and the job ends with `SQS-B070` (or as
cancelled). This holds wherever the level 1 check runs: in a verification job, before a
restore, a recreation or an export from a backup. The backup can still be restored.

### 5.2 Space on the database volume

Every operation that restores a backup into a new database checks the database volume first,
with one helper and the same estimate: the database size recorded in the manifest plus a fifth
(indexes being built, WAL), or four times the archive when the manifest has no size.

| Operation | Space required | When it is missing |
|---|---|---|
| L2 verification | Estimate | Not run, `SQS-B070` with `SQS-B022` (§5.1) |
| Restore as a new library | Estimate | `SQS-B022`; the new library is rolled back |
| Restore by replacing | Estimate (the live database is kept as the previous state by renaming it, so it keeps the space it already takes) | `SQS-B022`; the library is not touched |
| Recreate a missing library | Estimate | `SQS-B022` |
| Export from a backup (workspace) | Estimate | `SQS-B022`; the workspace is marked failed |

When the volume cannot be measured, the operation is tried anyway.

## 6. Retention

Per-library policy:

```
keep_last      = 96   # the N most recent with state ok, not counting pre_restore ones
keep_daily     = 14   # the most recent of each of the last N days
keep_weekly    = 8    # the most recent of each of the last N ISO weeks
keep_monthly   = 12   # the most recent of each of the last N months
min_verified   = 1    # never end up with fewer than N backups with a correct L1 or L2 verification
```

These are the factory values of the activity-based mode: 96 backups are one full day of changes
every 15 minutes, and more days when nobody works around the clock. The setup wizard sets
`keep_last = 10` for its cron presets. Up to 1.3.0 the factory value was 10 in both modes, which
at 15 minutes is two and a half hours; an installation keeps the numbers it has stored, and each
library the policy it has, until an administrator changes them.

A day, week or month counts only if it has a backup: a library nobody touches keeps its last ones.

A library gets a policy of its own when it becomes active (the default policy of Settings,
General, unless one was saved before, §10), when it is restored as new (a copy of the policy of
the library the backup came from) or when one is saved in its Schedule tab or through the API. A
library without one (not active yet, or registered by the catalog rebuild, §3) has none of its
backups expired: the default policy is what a new library starts with, not a decision about the
backups an earlier installation kept. Its Schedule tab says so, the retention job names it in its
log when it has backups (one not active yet has none, and is not named), and the leftovers of its
failed backups (step 5) are still cleaned.

Algorithm (`Retain` in `internal/core/retention.go`, a pure function with property tests):

1. Candidates: `ok` backups of the library. A blocked backup (`SQS-B043`, or `SQS-B045` while
   its path cannot be checked, §3) is not one: it takes none of the places of the policy, so a
   readable backup never expires in its stead, and it is never expired.
2. Keep: pinned ones; those of kind `pre_restore`, `pre_delete` and `pre_upgrade` under 30 days
   old; those that satisfy some `keep_*` rule. `keep_last` counts the most recent **by insertion
   order** in the catalog (the SQLite row order), which a clock that jumps cannot change: after
   the clock goes back, the backup just taken is still among the newest. Days, weeks and months
   use `started_at` in the policy's time zone. A `pre_restore` backup takes none of the
   `keep_last` places: every replace or revert leaves two (§7.2, §7.4), so the N places go to
   the N most recent backups of the other kinds and restores cannot push those out. `keep_last`
   also keeps a `pre_restore` backup while fewer than N backups of other kinds are newer than it
   (every one of them while the library has fewer than N backups of other kinds), so no backup
   that the count of every kind kept expires. Past its 30 days a `pre_restore` backup expires
   once N backups of other kinds are newer, unless it is pinned, is the most recent backup of a
   day, week or month that is kept, or `min_verified` needs it; a library that takes no new
   backups keeps it. `pre_delete` and `pre_upgrade` backups take `keep_last` places like any
   other. Days, weeks and months count every kind, `pre_restore` included.
3. If after that fewer than `min_verified` verified ones remain, keep the most recent verified
   ones (by insertion order) until it is met. Backups of the live database count first: a
   backup of a previous state (`source_db` `<slug>__prev_*`, taken before it is dropped) holds
   an older state and only counts when the live database has too few. Telling them apart needs
   the library's database name: if it cannot be read, retention of that library stops with that
   error and deletes nothing.
4. The rest expire and are deleted in two phases: first the file and the manifest are removed
   and their folder is synced (`fsx.RemoveFiles`), then the row becomes `deleted` (reason
   `retention`), and one `backup.expired` event says how many went. A
   folder that cannot be synced leaves the row as it was and the deletion fails, so a power cut
   never brings back files the catalog calls deleted; the next attempt syncs the folder again
   even if the files are already gone. Housekeeping removes `deleted` rows after 365 days, except
   rows an export workspace or a previous state still uses. Each deletion has its audit entry,
   written before the files go (ADR 0026, docs 08 §9): `backup.expire`, actor `system`, target
   the backup, with `library_id`, `kind`, `started_at` and `file_path`; `accepted`, then `ok` or
   `failed` with the error. Without the `accepted` entry the backup is kept, files and row, the
   failure is logged, and the next run deletes it. A deletion whose result entry cannot be written
   is done and counted, and that is logged too. The backups deleted by hand have their own entry
   (`backup.delete`).
5. `failed` and `interrupted` backups: their leftovers are deleted immediately; the row stays
   30 days, and goes only once the removal of its leftovers is durable. They hold no usable
   backup, so this cleaning has no audit entry. They are listed before
   step 4 deletes anything: if the list cannot be read, retention of that library stops with
   that error and deletes nothing.

Retention runs only on this installation's backups volume. Without its marker (`SQS-S001`, a
disk that is not mounted), with an unreadable marker (`SQS-S002`), another installation's
(`SQS-S003`) or this installation's marker of another volume (`SQS-S019`), it deletes nothing
and records nothing deleted, failed rows included: the `system.retention` job fails with that
code (`job.failed`), and Retry or the next run applies it once the volume is back; the retention
step of a backup job fails the same way.

Retention takes no library lock. Instead, an expired backup that a queued or running restore
(new, replace, recreate), verification or export from a backup is going to read is kept until
the next run, so a job never finds its backup deleted under it.

The Schedule tab of a library shows the effect of its saved policy today (how many backups are
kept and how many the next pass deletes), computed with the same function. For a library without
a policy of its own it shows what the default policy would keep and delete once saved there.
There is no preview of other values before they are saved, and no API endpoint for it.

The **newest verified backup** of a library (the one Recreate uses by default, the weekly
verification checks, the panel shows and the manual-delete guard protects) is the newest usable
verified backup of its live database. A backup of one of its auxiliary databases (`<slug>__...`:
previous state, trash) only counts when there is no other; imported backups count normally.
Telling them apart needs the library's database name: when it cannot be read, the lookup fails
with that error instead of answering a backup of an auxiliary database.

Deleting a backup by hand follows the same idea: the newest verified backup of a library cannot
be deleted in any state from which it can still be restored or recreated, that is, every state
except `purged` (a `missing` library needs it to be recreated). It is refused with the same codes
as retention while the backups volume is not this installation's, before its audit entry, and
with the error of the lookup when the newest verified backup cannot be told.

## 7. Restore

### 7.1 Modes

| Mode | Risk | Typical use |
|---|---|---|
| As a new library | None to the active one | Recover a project: open the copy in Resolve, export `.drp` and import it into the original |
| Replace | Changes after the backup are lost (reversible for 7 days) | The active library is damaged or everything must go back |
| Download | None | Restore the `pg_dump` archive with `pg_restore` somewhere else; Resolve on macOS reported success despite ownership errors (PoC-04). Use sqsolve for a new library |

### 7.2 Replacement by swap

```mermaid
stateDiagram-v2
  [*] --> checks
  checks --> pre_backup: L1 OK, space, versions
  pre_backup --> restoring: pre_restore backup of the active one
  restoring --> verifying: pg_restore into slug__restore_id
  verifying --> waiting_sessions: counts and fingerprint match
  waiting_sessions --> blocking: no sessions or terminating them was requested
  blocking --> swap_1: journal, roles NOLOGIN, ALLOW_CONNECTIONS false and terminate sessions
  swap_1 --> swap_2: record slug__prev_mark in the catalog, RENAME active to it
  swap_2 --> locked: RENAME restored to slug
  locked --> prev_backup: maintenance with the restore lock (ADR 0031), members' role, fingerprint
  prev_backup --> done: verified backup of slug__prev_mark itself
  checks --> failed
  restoring --> cleanup_failed
  verifying --> cleanup_failed
  waiting_sessions --> cleanup_failed: 10 min without draining
  blocking --> cleanup_failed: roles not NOLOGIN (SQS-R063) or another failure
  swap_2 --> cleanup_failed: RENAME failed, original put back
  swap_1 --> pending: a rename that cannot be told done or not (SQS-R067)
  swap_2 --> pending: a rename that cannot be told done or not (SQS-R067)
  locked --> pending: the lock after the swap failed (SQS-R054)
  cleanup_failed --> failed: DROP slug__restore_id if this job created it, access of the state before
  pending --> [*]: reconciliation at the next start (§7.3)
  done --> [*]
  failed --> [*]
```

The `locked` state is the step "Lock until reopened" (`lock_after_swap`) on the job page; jobs
of earlier versions show it as "Reopen".

Safety rules of the swap (ADR 0024, ADR 0031):

- The job re-validates at run time what the request checked (state `active` or `maintenance`);
  a stale job fails with `SQS-R003` and touches nothing. Every failure path drops only the
  `__restore` database this job created. A replacement has the unique job identity of ADR 0028
  (ADR 0029): a second request with the same backup and the same choice for the open sessions
  while one is queued or running returns the same job; one with another backup or the other
  choice is refused with `SQS-J005`, which names the job that holds the library. The console
  sees the replacement the server is running through its heartbeat (ADR 0032, §11). The state is
  checked first: during the swap itself the library is `restoring` and any new request gets
  `SQS-R003`.
- The lock is never taken without its journal: if the journal cannot be written, the job fails
  with `SQS-R057` before locking anything (the same applies to revert).
- Every step of a job is stored before it runs, and a journal must land on the row of its step:
  a step row that cannot be stored stops the job with `SQS-J040` before the step
  does anything, and a journal that changes no row or fails is `SQS-J041`. The journal of the
  copy being restored is required before the copy is created (`SQS-R059`), and so is the one
  written between the two renames: without it the original goes back under its name and the
  job fails with `SQS-R059`. Only the note that both renames are done is not required, because
  the journal of the second rename already describes that state to reconciliation.
- Before the first rename the catalog already points `prev_db_name` at the name the original
  is about to take, so a swap that stops halfway never leaves the original untracked. If the
  second rename fails the original goes back under its name and the catalog gets its earlier
  previous state back. If putting it back fails too, the library is marked `missing`, the error
  is `SQS-R053` naming the database that holds the original, and **Revert** puts it back (§7.4).
- **Lock after the swap (ADR 0031).** The lock of the swap sets every role of the library
  `NOLOGIN` first; if it cannot, the job fails with `SQS-R063`, nothing is swapped and the library
  gets back the access of its state. Then the database stops accepting connections and its
  sessions are closed. After the second rename the library does not reopen: it ends in
  `maintenance` with a restore lock that names the job (`restore_lock_job`, `restore_lock_type`,
  `restore_lock_at`), shown as "Locked after restore". Its roles stay `NOLOGIN` from the lock of
  the swap on, so a Resolve that kept a project open cannot log in again and save its old edits
  into the restored data; the restored database accepts `sqsolve_admin`, so backups, a later
  replace or revert, delete and export keep working, as in maintenance (ADR 0024). This applies
  whether the library was `active` or in `maintenance` before.
- **Reopen after the restore.** Only an explicit reopening ends the lock: an administrator with
  `library.maintenance` confirms that every workstation closed the projects of the library, or
  quit Resolve, since the restore (the panel's Danger zone, or `POST
  /api/v1/libraries/{id}/maintenance` with `{"enabled": false, "projects_closed": true}`). Without
  the confirmation, and when maintenance is turned off the usual way, the answer is `SQS-R064`
  and nothing changes. The reopening is audited first (`library.maintenance` with `on` false,
  `restore_lock_job`, `restore_lock_type` and `projects_closed` true, then `ok` or `failed`); it
  gives `LOGIN` back only to roles whose credential is active (a revoked member stays `NOLOGIN`)
  and makes the library `active`. A library that is not in maintenance under a restore lock (for
  example one in the trash) gives `SQS-R065`; one that a newer restore locked again meanwhile, or
  that changed state, gives `SQS-R066` and stays locked.
  sqsolve cannot verify the confirmation: it is a statement of the administrator.
- The lock survives a restart, a cut and a failure. A library deleted while locked comes back
  locked from the trash, and one recreated after its database was lost while locked comes back
  locked too. A restore as a new library is not locked.
- If the renames succeeded but the lock after them fails, the job fails with `SQS-R054` and stays
  pending reconciliation (§8): the restored data is in place, the roles stay `NOLOGIN` and the
  next start completes the lock from the journal instead of reopening the library.
- **A rename whose answer is lost (K-20).** When a rename of the swap returns an error that is
  not PostgreSQL's own answer (the connection broke, so the server may have applied it), the job
  looks up the names: the new name taken and the old one free means it took effect, and the swap
  goes on with a warning in the job log; the opposite means it did not, and the job undoes as for
  a refused rename. If the names cannot tell, the job changes nothing more, keeps every database
  and the library `restoring` and closed, and fails with `SQS-R067` (a critical `restore.failed`
  event); it stays pending reconciliation and the next start completes or undoes the swap from
  its journal (§7.3).
- The members' per-database role (`ALTER ROLE ... IN DATABASE ... SET role`) belongs to the old
  database's identity, so it is set again on the new one after every swap, revert and recreate.
- **Backup of the previous state.** The `pre_restore` backup is taken before the lock, so it
  misses what editors saved while the restore ran; those edits exist only in `slug__prev_mark`.
  Right after the swap, when nobody can write to it any more, sqsolve takes a verified backup of
  `slug__prev_mark` itself (it opens that database only for the dump: `pg_hba.conf` has no line
  for it, so only `sqsolve_admin` reaches it through the local socket) and records it as the
  backup that covers the previous state. Taking the `pre_restore` backup after the lock instead
  would keep the library closed for the whole dump; this way there is no extra downtime, only a
  longer job. If this backup fails the job still succeeds with a warning, and the previous state
  is kept until a backup of it succeeds.

SQL steps of the swap (as `sqsolve_admin`, which acts as owner of the library's databases
through its membership in the library role, `07` §3 and PoC-01):

```sql
ALTER ROLE client_x NOLOGIN;  -- and every member role with an active credential
ALTER DATABASE client_x ALLOW_CONNECTIONS false;
SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'client_x';
ALTER DATABASE client_x RENAME TO client_x__prev_202610181930;
ALTER DATABASE client_x__restore_7f3a91c2 RENAME TO client_x;
REVOKE CONNECT ON DATABASE client_x FROM PUBLIC;
GRANT CONNECT, TEMP ON DATABASE client_x TO client_x;
ALTER DATABASE client_x ALLOW_CONNECTIONS true;
-- the roles stay NOLOGIN until an administrator reopens the library (ADR 0031)
```

`ALTER DATABASE ... RENAME` cannot be run inside a transaction together with the other rename,
which is why the journal exists.

Verified on 2026-10-19 (PoC-09, `docs/poc/poc-09-forced-disconnect.md`): with "terminate
sessions", Resolve 21.1.1 reconnects on its own to the restored database and keeps saving the
project it had in memory. That is why the guide asks to close the project before replacing and
open it again only after the library is reopened. The lock after the swap (ADR 0031,
`docs/19-risks.md` T-05) refuses that reconnection until an administrator reopens the library.
Seen on 2026-12-17 (`docs/acceptance/1.3.0.md`, Resolve Studio 21.2.2 on macOS and Linux): a save
during the lock returns success to the scripting API but fails ("not permitted to log in" in the
Resolve log) and shows "Critical Error Saving Project"; "Reload Current" then fails with "Unable to
Open Project" and closing the project brings the first message back, so that workstation has to
quit Resolve. A workstation that kept a project open without saving during the lock shows nothing,
and its first save after the reopening wrote its old edits into the restored data. On 2026-12-18
the same happened on TrueNAS 25.10.7 with a Linux workstation on the LAN, where "Export Changes &
Reload" failed too ("Unable to Export Project").

Seen on screen on 2026-10-26 (acceptance 1.2.2, Resolve 21.1.1 on Linux): Resolve shows no
dialog, its next save writes its pending changes into the restored database (or fails on a
foreign key and reloads the project), and without that reload the old contents stay on screen
until the project is reopened. A revert behaves the same. The replace and revert pages always
ask to close the project in Resolve on every workstation first. Those observations predate the
lock after the swap.

### 7.3 Recovery after a cut during the swap

On startup, for each interrupted `restore.replace` or `restore.revert` (the journal is written
before the lock and before each rename), the databases that exist are observed:

| `slug` exists | `slug__prev_mark` exists | `slug__restore_id` exists | Action |
|---|---|---|---|
| Yes | No | Yes | No rename happened (the cut may have been during the lock): drop `__restore`, give back the earlier previous state in the catalog, give `slug` back the state it had before the swap and the access of that state (the roles the lock set `NOLOGIN` get `LOGIN` back unless it was maintenance), mark failed |
| No | Yes | Yes | Cut between renames: complete the rename of `__restore` to `slug`, lock the library after the restore (ADR 0031), mark succeeded with a notice |
| Yes | Yes | No | Swap done: lock the library after the restore (ADR 0031: `maintenance`, roles `NOLOGIN`, grants, members' role), mark succeeded |
| No | Yes | No | Anomalous: rename `__prev` to `slug`, give back the earlier previous state in the catalog and the state before the swap with its access, mark failed and critical alert |

A swap that reconciliation finds done, or completes, ends as the job would have: the library is
in `maintenance` with a restore lock that names the interrupted job, and stays closed to its
workstations until an administrator reopens it (§7.2). The note says so. If that lock cannot be
written, the swap is not settled (see below): the roles stay `NOLOGIN` and the next start tries
again. The same applies to a job that failed with `SQS-R054` or `SQS-R067` (§7.2), which stays
pending reconciliation like an interrupted one.

No case drops `slug` or `slug__prev_mark`. For a revert, the "restored" column is the `__prev`
being brought back. A swap is settled when a row of the table applied, or when `slug` and
`slug__prev_mark` are not on the server and no rename was planned yet (journaled while restoring the
copy) or none of its databases is left: the library then becomes `missing` and the copy, if any, is
a leftover the sweep drops. If the databases cannot be checked, a rename fails, or only the database
the swap was bringing in is left after a rename was planned (no row covers it), or the lock after a
completed swap cannot be written, the swap is not settled: nothing is changed and the job stays
pending reconciliation (§8), so every start tries it again. Until then:

- the library keeps its state and its access as the cut left them (usually `restoring`);
- the sweep of `__restore_*` databases keeps every database the journal names: the restored copy
  may be the half of the swap needed to finish it by hand. A `__prev` it names is never dropped
  either (`SQS-R090`, §7.4);
- every start writes a note and a `library.reconcile_pending` warning event that says why the
  swap is not settled and which databases are kept.

To settle it, fix the cause (for example close the session that refuses the rename) or bring the
databases by hand to a row of the table, and restart sqsolve.

A journal tried again at a later start (also one an earlier start settled but could not record
as settled) never undoes what was done with the library since. It is settled without changing
anything when a newer restore, revert, delete, recreate or recovery from the trash of the library
succeeded or is itself pending (so a purge that stopped with the trash database still there is
settled by a later recovery that moved that database back, instead of reporting `SQS-L046` for
the library's own database), and, for a swap, when the library is no longer `restoring`: a
pending swap leaves it `restoring`, which every other operation refuses, so a library in any
other state moved on (for example it was put in maintenance or moved to the trash). The one
exception is a lock after the swap (`SQS-R054`) that recorded the library `maintenance` with its
restore lock before another part of it failed: the next start settles the swap as moved on and
applies the access of `maintenance`, so the library stays locked (ADR 0031). A delete,
a recreate or a recovery from the trash tried again only acts on the state the library has then
(§7.7, §7.8). If the pending jobs themselves cannot be read, reconciliation keeps every
`__restore_*` database, leaves every library that is `restoring` as it is, forgets no previous
state, and raises a `library.reconcile_pending` warning without a library; every start tries
again.

After that, reconciliation applies to every library without a pending journal the access its
state promises (ADR 0024), so a library locked by a cut during a delete or a revert is usable
again. A library still `restoring` goes back to the state its swap journal recorded
(`maintenance` stays `maintenance`, closed to its roles; otherwise `active`), or becomes
`missing` with a `library.missing` event when its database is not on the server. A library with
a restore lock never becomes `active` this way: it stays in `maintenance`, with its roles
`NOLOGIN`, until an administrator reopens it (ADR 0031).

### 7.4 Revert

For 7 days (configurable), "Revert" performs the inverse swap: the current active one becomes
`slug__prev_<new mark>` and the previous `__prev` goes back to `slug`. It also leaves a prior
`pre_restore` backup and, after the swap, a verified backup of the new `__prev` itself. It is
available for libraries in `active` or `maintenance` and in `missing`: there, with no database
to swap with, it renames the `__prev` back to `slug` (the way out of `SQS-R053`). Otherwise it
fails with `SQS-R051`. A second request while one is queued or running returns the same job.
Its lock, the lock after it and the reopening are those of a replacement (§7.2, ADR 0031): a
revert, also of a `missing` library, ends in `maintenance`, locked after the restore, until an
administrator reopens it.

A `__prev` database is dropped only with a **verified backup of that database itself**: the one
taken after its swap, unless it is blocked (§3), or one taken right then (the database is opened to
`sqsolve_admin` for the dump and closed again). If neither is possible it is kept, the job logs
`SQS-R055` and a `library.prev_kept` warning event is emitted. While the backups volume is not this
installation's (§3) no backup is looked at or taken: the `__prev` is kept, with the error of the
marker (`SQS-S001` when it is missing) in place of `SQS-R055`. This applies to:

- the expiry job, for libraries in `active`, `maintenance` or `trashed` (a `missing` library's
  `__prev` may be the only copy of its latest data and is kept). It reads the library again
  before dropping and clears `prev_db_name` only if it still names the same database, so it never
  undoes a revert that ran in between; when it cannot clear it, the job logs a warning that the
  database was dropped but the catalog could not be updated, and the next pass or the next start
  clears it. For a library in the trash whose purge is due in the same pass, it runs before that
  purge is queued;
- the `__prev` superseded by a newer restore;
- the purge of a library in the trash, which first checks the role's other databases (§7.8),
  handles its previous states (the orphans described below, then the one the catalog names)
  before it drops the trash database, and stops before that drop if one cannot be backed up;
- orphan `__prev` databases owned by the role of a library in `active` or `maintenance` that no
  row points to (left by older versions or by a cut), once older than the retention for previous
  states (3650 days while the stored settings cannot be read, `08-security.md` §4). Only the
  names sqsolve gives (`<slug>__prev_<yyyymmddhhmm>`) count as orphans; the purge handles those
  of a library in the trash, whatever their age.

The expiry and the orphan sweep are drops sqsolve makes on its own, outside any job someone
asked for, so each has its audit entry (ADR 0026, docs 08 §9): `library.prev_expire` for the
expiry, `library.prev_sweep` for an orphan, actor `system`, target the library, with `slug`,
`database` and `backup_id` (the verified backup of that database that covers it; the expiry
adds `expired_at`). The entry is written once the database is known to be there and covered,
right before the `DROP DATABASE`: `accepted`, then `ok` or `failed` with the error. Without the
`accepted` entry nothing is dropped: the `__prev` is kept with `SQS-X040` and a
`library.prev_kept` warning, the catalog still names it, and the next pass tries again. A drop
whose result entry cannot be written (`SQS-X041`) is done and logged as a warning. The other
drops are steps of a job that has its own entries (`restore.replace`, `restore.revert`,
`library.purge`).

None of them drops a `__prev` that the journal of a restore or revert still pending
reconciliation names (§7.3): it is kept with `SQS-R090` and a `library.prev_kept` warning until
a start settles that journal. If the pending jobs or their journals cannot be read, the `__prev`
is kept too (`SQS-R091`). Nor do they drop, or count as dropped, a `__prev` that an interrupted
`DROP DATABASE` left invalid (`07` §10): it is kept with `SQS-R062` and a `library.prev_kept`
warning, the expiry does not forget it, and an administrator drops it by hand
(`runbooks/blocked-purge.md`). These checks come before the audit entry, so a kept `__prev`
leaves no entry.

At every start, reconciliation forgets a previous state whose database is no longer on the
server (for example after a revert of a `missing` library cut after its rename, which leaves the
library adopted with its former `__prev`): it clears `prev_db_name` only if it still names that
database, with a note, so Revert is no longer offered just to fail with `SQS-R031`. An invalid
database still holds the name and keeps it; a check that fails, a library with a pending journal
(a swap records its previous state before the rename that creates it) or pending jobs that
cannot be read change nothing.

These backups are of kind `pre_restore` (protected 30 days by retention and outside the
`keep_last` count, §6) and record the `__prev` name as their source database, so they never
count as the activity reference of the live library (ADR 0022).

### 7.5 Backup compatibility

Before restoring, the manifest is compared with the server:

| Situation | Result |
|---|---|
| Backup's `pg_dump` of a higher major version than `pg_restore` | Rejected by the L1 check that runs before every restore: `pg_restore` cannot read the archive (`SQS-B020` with `SQS-B041` in the detail) |
| Backup's PostgreSQL older than the current one | Allowed |
| Backup fingerprint differs from the active library's | Notice on the restore page: "This backup has a different structure than the current library: it probably comes from another Resolve version (declared: ...). Workstations with a newer version will upgrade it when opening it, and the older version will stop opening those projects." A replacement also logs a warning in its job |
| Imported backup | sqsolve writes its manifest from `pg_restore --list` and the SHA-256, without fingerprint or counts, so L2 only checks that it restores and marks it "partial verification" (§7.6) |

### 7.6 Import

A file in `_import/` (copied there or uploaded) goes through these steps. A name that is not in
the folder stops the job with `SQS-B055`, and one that leads out of it through a symlink with
`SQS-B051`, before anything is read:

1. **read**: its size and modification time must stay the same for 3 seconds (a file still
   being copied grows: `SQS-B071`); then `pg_restore --list` reads its index.
2. **copy**: the file is placed in the library folder as `.partial` and sealed (`fsync`,
   `rename`). The source in `_import/` is never moved: until the backup is in the catalog it may
   be the only copy, and recovery after a cut deletes every `.partial` in the library folders.
   With "delete the original" a hard link (same volume) replaces the copy, so no data is written
   twice; when the link is not possible the file is copied.
3. **full_read**: `pg_restore --file=/dev/null` reads every block of the copy, data included, so
   a file cut short or damaged after its index is refused (`SQS-B072`) and nothing is
   catalogued. A read that cannot run (cancelled, tool missing) is `SQS-B073`.
4. With a hard link the copy shares the source's data, so before cataloguing it must still be
   the file that settled in step 1 (same file, size and modification time); a write into the
   source during the import refuses it (`SQS-B074`), removes the link and leaves the file in
   `_import/`.
5. The manifest is written and the backup catalogued as `ok` with `verify_status = l1_ok`
   (checksum and a full read). The manifest has no counts or fingerprint, so an L2 verification
   of an imported backup ends `partial`, never `l2_ok` (§7.5). Only then, with "delete the
   original", the name in `_import/` is removed, and only if it is still the file that was
   imported (`os.SameFile`, same size and modification time). A file the user replaced or wrote
   to during the import is kept, with a warning in the job log and a
   `backup.import_source_kept` warning event.

### 7.7 Recreate a missing library

A library is `missing` when its database is not on the server (another server, a volume not
mounted). "Recreate from the last backup" asks for the identifier like the other destructive
actions. A second request with the same backup while one is queued or running returns the same
job; one with another backup is refused with `SQS-J005`, which names the job that holds the
library (ADR 0028). The job
re-validates that the library is still `missing` (`SQS-R040`) and that no database has its name
(`SQS-R052`, left untouched); it drops on failure only the database it created, and if that drop
fails the job error says so after the cause (check that database before recreating again). It
recreates the roles of active credentials that are gone with the library's connection limit,
restores, applies the access of `active` (including the members' per-database role) and keeps
tracking a `__prev` that is still on the server (a check of the `__prev` that fails keeps it
tracked, with a warning in the job log). A library that lost its database while locked after a
restore comes back locked: in `maintenance`, its roles `NOLOGIN`, until an administrator reopens
it (§7.2, ADR 0031); one that was not locked comes back `active`.

At every start, reconciliation looks at a database with the name of a `missing` library and the
library's role as owner before adopting it: it connects and reads its structure. A database that
does not accept connections (a `__prev`, which sqsolve closes, put back under the name by a revert
cut after its rename; or one closed by a version before ADR 0024) is opened for this check only,
like the backup of a closed previous state: a `missing` library has no lines in `pg_hba.conf`, so
only `sqsolve_admin` reaches it. A database that is not adopted always ends closed to connections,
also when the check is cut by an error, and one found open (a check cut by a hard kill leaves it
open, or it was opened by hand) is closed again after its check at every start; this is reversible
and harmless, because a `missing` library has no lines in `pg_hba.conf`. Only a database with
tables, or an empty one of a library that never had tables (not used by Resolve yet), returns the
library to `active` with its normal access, a `library.found` event and its lines in `pg_hba.conf`.
A database that is empty while the library had tables (for example a recreate cut during
`pg_restore` whose drop also failed), or that cannot be inspected, is neither adopted nor dropped:
it is kept, because it may hold data of the library, and the library stays `missing`, with a note in
the reconciliation log and a warning `library.missing` event that says why. An invalid database (a
`DROP DATABASE` cut halfway) counts as no database, with a note: PostgreSQL can no longer open it
and only allows dropping it.

Recreate refuses a name that is taken (`SQS-R052`), so look at a database that was kept before
doing anything with it. Its size is on the Health page. From the server console,
`docker compose exec postgres psql -U postgres -d postgres` asks for the superuser password (the
file `db/sqsolve/superuser_password` on the host); `\l+ <slug>` shows its size and
`SELECT datname, datallowconn FROM pg_database WHERE datname = '<slug>';` shows whether it
accepts connections. If it does not, `ALTER DATABASE <slug> ALLOW_CONNECTIONS true;` opens it,
then `\c <slug>` and `\dt+` list its tables and their sizes; close it again afterwards with
`ALTER DATABASE <slug> ALLOW_CONNECTIONS false;` (workstations cannot reach it while the library
is `missing`, because it has no `pg_hba.conf` lines; if you forget, sqsolve closes it at its next
start). sqsolve checks it again at every start.

Right before creating the database the job checks again that the name is free and journals
that it is about to create it; after the comparison it journals that the database is verified.
If a cut interrupts a recreate before that, reconciliation drops the database only if it is
the one journaled, owned by the library's role and empty (`pg_restore` runs in a single
transaction, so a cut during the restore leaves no tables); the library stays `missing` and can
be recreated again. Without this, the empty database would be adopted as an active library. If
the cut came after `pg_restore` committed but before the comparison, the database has tables: it
is kept and adopted as active without the comparison (it is the restored backup; a test restore
of that backup can be run by hand). If the check cannot finish (the database cannot be reached
or inspected, or the drop fails), the database is kept, the library is left as it is (`missing`)
with a note and a `library.reconcile_pending` warning, and the job stays pending reconciliation:
every start runs the same check again until it finishes (§8). If the journal itself cannot be
written, the job stops with `SQS-R058` before creating anything.

Every lookup and write of a recreate is checked: a role lookup, the storage of a
new password or a member's grant that fails stops the job with `SQS-R061` before the database is
created. Once the database is restored, a failure while activating the library (its access, its
state, its policy, `pg_hba.conf`) never ends as success: the job fails with `SQS-R060`, stays
pending reconciliation, and the next start adopts the restored database as described above.

### 7.8 Delete, recover and purge

Delete (`library.delete`) re-validates the state at run time (`SQS-L041`); for a `missing`
library whose own database came back it stops with `SQS-L050`. A library with a database gets a
final backup first (kind `pre_delete`; a purge needs it verified, `SQS-L045`). It writes its
journal before the lock and stops with `SQS-L053` without locking anything if it cannot (and
with `SQS-L055`, lock undone, if the journal of the move cannot be written); until the rename to
`slug__trash_<mark>` (the point of no return), any failure gives the library back the access of
its state (`LOGIN` for active credentials, database open; `NOLOGIN` in maintenance). Sessions of
a superuser cannot be closed by `sqsolve_admin`: that is logged, and if one is still connected
the rename fails with `SQS-L052` and the lock is undone. A rename that returns an error which is
not PostgreSQL's own answer (the connection broke, so the server may have applied it; K-20) is
looked up by name: the database under its trash name and the old name free means it moved, and
the delete goes on with a warning in the job log; the opposite means it did not, and the lock is
undone. If the names cannot tell, nothing more is changed: the library stays closed, the job
fails with `SQS-L083` and stays pending reconciliation, and the next start completes or undoes
the move from its journal as after a cut. After a cut, reconciliation undoes the
lock only when it could check that the database was not moved, and completes the move to the
trash when it finds the database under its trash name. If the check fails, or the move it finds
cannot be recorded in the catalog, nothing is changed and the job stays pending reconciliation:
the library keeps its state and its lock (it is not reported `missing` while its data sits under
the trash name), a `library.reconcile_pending` warning says so, and every start tries again until
the library ends `trashed` with its trash database or gets its access back (§8). The job itself
follows the same rule: if the catalog refuses to record the move once the database is under its
trash name, the job fails with `SQS-L056`, keeps the lock and stays pending reconciliation, and
the next start records the move, with a `library.trashed` event that gives the purge date. Until
then the library keeps its state, with its database under the trash name. A library without a
database (`missing`, or one whose initialization window created none) that cannot be recorded in
the trash gets its access back, also with `SQS-L056`, and can be deleted again. A lookup that
fails (whether Resolve created a database during the initialization window, whether a role still
exists) or a role whose `CREATEDB` cannot be removed stops the delete with that error before the
rename, so the library keeps the access of its state: a failed lookup is never read as "no
database" or "role gone".

Recover from the trash (`library.untrash`) re-validates the state (`SQS-L042`), that the trash
database still exists (`SQS-L051`) and that no database has the library's name (`SQS-L005`, also
an invalid one an interrupted `DROP DATABASE` left, which would refuse the rename); a lookup that
fails stops it with that error, with nothing renamed and no journal. It writes its
journal before renaming the trash database back and stops with `SQS-L057`, with
nothing renamed, if it cannot. From then on any failure, a refused rename included (its answer may
have been lost after PostgreSQL committed it), fails the job with `SQS-L058` and leaves it pending
reconciliation, as a stop does. The next start finishes it from its journal: if the trash database
is still there, the library stays in the trash and can be recovered again; if the database is back
under the library's name, the library is recorded active and gets its access and its backup schedule
back, and a `library.restored_from_trash` event says so. A library deleted while locked after a
restore comes back locked, by the job or by reconciliation: in `maintenance`, its roles `NOLOGIN`,
until an administrator reopens it (§7.2, ADR 0031). If neither is on the server, or a check or a
write fails at the start, nothing more is changed and the job stays pending, with a
`library.reconcile_pending` warning at every start. A library in the trash without a database has
nothing to move back and writes no journal.

Delete, recover and purge have the unique job identity of ADR 0028 (ADR 0029): a second
request while one is queued or running returns the same job and writes no audit entry of its
own. The state is checked before the queue, so once the running job has changed the state of
the library a new request is refused with `SQS-L041`, `SQS-L042` or `SQS-L044`, as after it
ends. A purge started by hand and the purge of expired trash (§12) are one job, whichever was
queued first. The purge of expired trash is queued with its own audit entry (`library.purge`,
actor `system`, docs 08 §9), so the job has an `accepted` entry and a result whoever queued it;
without that entry it is not queued, the pass logs a warning with `SQS-X040` and the library
stays in the trash until a later pass. Before it queues one, the pass checks the databases of the
library role, read only, as the purge does (below): while one that the purge does not drop stops
it, the pass queues nothing, so there is no failed job and no audit entry at every pass. It logs
`Not purging <slug> yet` with the `SQS-L046` text and emits a `library.purge_blocked` warning
that names those databases (`data.databases`, the invalid ones in `data.invalid`) and points to
`runbooks/blocked-purge.md`, once per change: not again while the newest such warning of the
library names the same databases (events are kept 180 days, so a block that lasts longer is
reported again). The page of the library lists them in the "In the trash" card. Every pass
checks again, so the first pass after an administrator dropped them, or gave them another owner,
queues the purge. A check that cannot look does not hold the purge back, since nothing is known
to stop it: it is logged, and the purge checks again when it runs (`SQS-L047` if it still cannot
look). A purge asked by hand is not held back: it runs and stops with `SQS-L046`.

Purge (`library.purge`) of a library with a trash database first checks its final backup
(`check_backup`): without a verified one that is not blocked it stops with `SQS-L045`, and while
the backups volume is not this installation's (§3) with the error of the marker, both before
anything is journaled or dropped. It then checks that the library's role owns no database other
than the ones the purge drops itself: the trash database the catalog names (in any condition: one
that an interrupted `DROP DATABASE` left invalid is dropped too, covered by the final backup just
checked), the previous state the catalog names and the orphan previous states, `__prev` databases
with the names sqsolve gives (`<slug>__prev_<yyyymmddhhmm>`) that no row points to, while
PostgreSQL can open them. Any other one is a manual decision (for example a database created
with the wrong name during the initialization window, or a previous state that an interrupted
`DROP DATABASE` left invalid, which sqsolve never drops, `07` §10): the purge stops with
`SQS-L046` before anything is journaled or dropped, and the library stays in the trash with its
database, where it can still be recovered. The error names each database, marks the invalid ones
(`invalid: an interrupted DROP DATABASE left it`) and says to review each one and drop it or give
it another owner; `runbooks/blocked-purge.md` has the steps. If the check cannot look, the purge
stops with `SQS-L047`, also with nothing dropped.
It then journals what it is about to drop, the trash database, the previous state and the orphan
previous states (`SQS-L047` without the journal), drops the orphan previous states, the previous
state, the trash database and the roles, and records the library `purged` (credentials revoked,
state and schedules) in one transaction. Each previous state goes only with a verified backup of
that database itself, taken right then when there is none (§7.4); one that cannot be backed up
stops the purge with `SQS-R055` (or the error of the marker) before the trash database is
dropped, and the library stays in the trash without waiting for reconciliation; the next purge
goes on from there. Every lookup and write is checked, and the role's databases are listed again
right before the roles are dropped: one that appeared meanwhile stops the purge with `SQS-L046`
and the roles are kept. A failure after a drop, or while the roles are dropped (also for a
library that had no database to drop), never ends as success: the job fails with `SQS-L047` and
stays pending reconciliation, and the next start finishes it from its journal (the roles are
dropped and the library is recorded `purged`; a purge cut before it dropped a previous state or
the trash database leaves the library in the trash, where it can be purged again). A journal
written by 1.2.3 or earlier does not name the previous state, and one written by 1.2.6 or earlier
names no orphan; reconciliation also looks at the previous state the catalog names.
Reconciliation never drops anything for a purge and settles it at the first start it can check:
a database the journal names that an interrupted `DROP DATABASE` left invalid leaves the library
in the trash (the next purge drops an invalid trash database; an invalid previous state waits for
an administrator, with the `library.purge_blocked` warning), and so does another database of the
role found once those are gone: the note gives the `SQS-L046` text, the warning names that
database, and the next purge finishes the job once it is dealt with. Neither is reported again
at the next start. The backups are always kept. Running the purge again also finishes it. The
purge of expired items (§12) drops an expired previous state before it queues the purge of the
same library, and a purge that finds its previous state already dropped and forgotten (the
expiry runs without the library's lock) goes on.

## 8. Failures and interruptions

| Failure | Detection | Handling |
|---|---|---|
| Power cut during `pg_dump` | On startup: job `running`, `.partial` file | Job `interrupted`, delete `.partial`, event; the next schedule runs normally or by the missed-runs policy. On a backups volume that is not this installation's (another installation's, or a disk that is not mounted) the backup is recorded `interrupted` and no file is touched: the reconciliation note gives the code of the volume, and retention cleans the leftovers once the volume is back (§6) |
| Cancel or graceful stop during a backup | The job's context | Leftovers deleted, backup `interrupted`; no `backup.failed` event (the job ends `cancelled` or `interrupted`) |
| Cut during L2 verification | `sqsolve_verify_*` database without a live job | `DROP DATABASE ... WITH (FORCE)`; the backup keeps its verification status (§5.1) |
| Verification that cannot run (no space, cancelled, server or tool unavailable) | Error class (§5.1) | `verify_status` unchanged, reason in `verify_detail`, `backup.verify_skipped` warning, job `SQS-B070` |
| Cut during an import | `.partial` in a library folder | Deleted; the source in `_import/` was never moved (§7.6) |
| Cut during restore before the swap | `__restore_*` without a live job | Drop it; the active one was not touched |
| Cut during the swap | Journal | Table in §7.3 |
| Cut during the lock of a delete or a revert | Journal written before the lock | The lock is undone; reconciliation applies to every library the access of its state (ADR 0024) |
| Cut during a recovery from the trash | Journal written before the rename | Trash database still there: the library stays in the trash. Database back under the library's name: the recovery is completed (active, access and backup schedule) (§7.8) |
| Cut during a recreate before its comparison | Journal written before creating the database | Cut during `pg_restore`: the empty database it created is dropped and the library stays `missing`. Cut after `pg_restore` committed: the database has tables and is kept and adopted without the comparison. Check not finished: kept, library left `missing`, tried again at every start (§7.7) |
| A delete, a recovery from the trash, a recreate or a purge that fails after its irreversible step | The job fails (`SQS-L056`, `SQS-L058`, `SQS-R060`, `SQS-L047`) and stays pending reconciliation | The next start records the move to the trash, finishes the recovery from the trash (or leaves the library in the trash if its database was not moved), adopts the restored database, or finishes the purge from its journal; a purge whose `DROP DATABASE` was interrupted (an invalid database) or whose role owns another database leaves the library in the trash, settled, with a `library.purge_blocked` warning when an administrator has to act (§7.7, §7.8) |
| A replace or revert whose lock after the swap fails, or one of whose renames, or the rename of a delete to the trash, returns an error that is not PostgreSQL's answer and the names cannot tell whether it took effect (K-20) | The job fails (`SQS-R054`, `SQS-R067`, `SQS-L083`) and stays pending reconciliation | Nothing more is changed and the library stays closed to its workstations; the next start completes the lock after the swap, completes or undoes the swap, or completes or undoes the move to the trash from its journal (§7.2, §7.3, §7.8) |
| A journal that reconciliation cannot settle (a check fails, a rename or a catalog write is refused, a swap state no rule covers, a recovery from the trash that finds neither its trash database nor one of the library under its name) | The interrupted restore, revert, delete, recovery from the trash, recreate or purge stays pending reconciliation; the 90-day job purge keeps it | Nothing is changed: the library keeps its state and access, the databases its journal names are kept (the `__restore_*` sweep skips them, a `__prev` is kept with `SQS-R090`, or `SQS-R091` when the pending jobs cannot be read), note and warning `library.reconcile_pending` at every start; every start tries again until it is settled, and a journal whose library moved on since is settled without changes (§7.3, §7.7, §7.8) |
| The jobs pending reconciliation cannot be read | Reading them at a start fails | Every `__restore_*` database is kept, libraries left `restoring` stay so, no previous state is forgotten; warning `library.reconcile_pending` without a library; tried again at every start (§7.3) |
| A database with the name of a `missing` library is on the server | Reconciliation at every start connects and reads its structure (a database closed to connections is opened for the check) | Adopted (`active`, `library.found`) only when it has tables or the library never had any; otherwise kept, neither adopted nor dropped, closed to connections (also when found open), warning `library.missing` (§7.7) |
| The previous state of a library is no longer on the server | Reconciliation at every start | `prev_db_name` cleared with a note, unless an invalid database holds the name, the check fails or the library has a pending journal (§7.4) |
| Disk full | The `prepare` step, or a `pg_dump` write error | Delete `.partial`; `SQS-B012` from `prepare` (`SQS-B010` when `pg_dump` runs out of space); `backup.failed` event; backups outside retention are never deleted to make room |
| Backups volume missing | Marker | Do not write or delete; critical `storage.volume_missing`; backup jobs and the retention job fail with `SQS-S001` and a manual delete is refused with it, so no backup is recorded deleted while its files are on the unmounted disk; nothing is dropped on the strength of a backup it cannot see: a purge stops with it at `check_backup`, before its journal, and a `__prev` is kept with it and a `library.prev_kept` warning (§3, §7.4, §7.8); an upload to the import folder from the panel is refused with it before anything is written, so it cannot fill the empty mount point |
| A disk error stops the check of a backup path (I/O error, a folder without permission, a stale mount) | `fsx.Confined` returns the error, at every use of the backup, at every start and in the catalog check | Blocked while it lasts (`SQS-B045`): not read, not the latest verified backup, out of retention, not the final backup of a purge (`SQS-L045`); `backup.path_unchecked` (error); the row is not rewritten and counts again when the check works (§3) |
| PostgreSQL down | The health monitor's check (every 5 s) or the job's connection | Critical `postgres.down` (and `postgres.up` when it answers again); the job fails with `SQS-P001`; there is no automatic retry: the next scheduled run or Retry |
| `pg_dump` waits for a lock for more than 60 s | Exit code and message | `failed` with `SQS-B010`; there is no automatic retry: the next scheduled run or Retry backs it up |
| Incompatible restore | §7.5 | Rejected before touching anything |
| Tampered backup file | SHA-256 | `verify_status = failed`; the backup can no longer be restored (`SQS-R001`) and there is no override |

## 9. Offsite copies

sqsolve does not make offsite copies: there is no restic integration, no remote destination
and no remote retention or check. An encrypted off-site copy with restic is on the roadmap
(`docs/20-roadmap.md`). Until then the `backups` volume is copied with the tools of the host
(NAS replication, snapshots sent elsewhere, another backup tool); each backup is a file with its
manifest next to it (§3). A backup file brought back from such a copy goes into the catalog
through `_import/` and the normal import (§7.6).

## 10. Scheduler

- Two modes per library (ADR 0022). **Activity-based**, the default mode on new installations: the
  scheduler wakes every 5, 10, 15, 30 or 60 minutes and backs up only if the activity mark changed
  since the newest usable verified backup of the live database (`ok` and `l1_ok`, `l2_ok` or
  `partial`, and not blocked, §3): a backup that failed its verification, was never verified or is
  blocked does not close the gate, so an unchanged library still gets a good backup. With no such
  backup, the check backs up. The check is stored in the policy (`last_check_at`, `last_check_same`)
  and produces no job or event. **Cron**: 5-field expressions in the policy's time zone, plus
  presets on the library page: "daily at HH:00" (`0 HH * * *`, 02:00 by default), "every 4 hours
  from 09:00 to 21:00, Monday to Saturday" (`0 9-21/4 * * 1-6`), "every 4 hours" (`0 */4 * * *`) and
  "every hour" (`0 * * * *`). The setup wizard offers the activity-based mode (selected), daily at
  02:00, the Monday to Saturday preset and every 4 hours. Settings, General sets the same two modes
  for the default policy of new libraries: activity-based with its interval, or a cron expression
  (without the presets). A library without a policy of its own takes the default one when it becomes
  active and keeps its policy from then on: changing the default does not change it.
- A verified backup whose mark matches the current one remains valid even if old: it does not
  trigger `backup.stale` or paint an amber band on the protection timeline.
- `backup.stale` only counts as recent a verified backup dated up to now (5 minutes of
  tolerance): one dated in the future, left by a clock that went back, says nothing about its
  real age, and the warning then says to check the server clock.
- Fixed offset per library of 0 to 5 min (a hash of the ID) so everything does not launch at
  once. The system jobs of §12 have no offset.
- Missed runs: a run that comes due late (the server was down) is enqueued once when it is less
  than `misfire_window_minutes` late: 12 h for cron backups, 24 h for activity checks and for the
  system jobs. Later than that, that run is skipped and a `backup.missed` error event is
  recorded (also for a system job); the schedule moves on to its next run.
- Daylight saving changes: Go's `time.Location` is used; a time that does not exist is skipped
  and one that repeats runs once.

## 11. Job queue

```mermaid
stateDiagram-v2
  [*] --> queued
  queued --> running: free worker and locks available
  queued --> cancelled: cancel (any type)
  running --> succeeded
  running --> failed
  running --> cancelled: cancel (if the type allows it while running)
  running --> interrupted: process restart or graceful stop
  failed --> queued: retry if idempotent
  interrupted --> queued: retry if idempotent
  cancelled --> queued: retry if idempotent
  succeeded --> [*]
  cancelled --> [*]
```

- Priority: `restore.*` 100, the Resolve upgrade window 95, creating, deleting and recovering a
  library 90, manual `backup.create` 80, import, catalog rebuild and a verification started from
  the panel 60, scheduled and automatic backups and an export from a backup 50, purge 40, other
  `backup.verify` jobs (weekly, API) 30, retention and control plane backup 20, optimization,
  catalog check and purge of expired items 10, housekeeping 5.
- Per-library locks: write mode (restores, and creating, deleting, recovering and purging a
  library) excludes everything; read mode (backup, verification, import, export from a backup)
  admits other reads. System jobs take no library lock. Heavy jobs (backups, verifications,
  restores, imports, exports, delete, optimization) also need a free heavy slot.
- Cancel while queued: a queued job of any type can be cancelled (the panel offers it on the
  job page, `cancellable` is `true` in the API). It never starts: a destructive job (restore by
  replacing, revert, recreate, move to the trash, recover from it, purge) cancelled while queued
  leaves its library as it was, and the entry of its own action gets its result (`failed`, state
  `cancelled`). What the request prepared is given up at once: a library whose creation or
  restore as a new library was cancelled is purged ("[creation cancelled before it started]" in
  its notes; nothing was created on the server and its identifier is free again; if that write
  fails, the next start purges it like any library left being prepared), and the workspace of a
  cancelled export from a backup fails with `SQS-B094`, so the export can be prepared again at
  once.
- Cancel while running: `backup.create`, `backup.verify`, `backup.export`, `backup.import`,
  `restore.new` and `system.vacuum`. Not while running (`SQS-J003`, `409` in the API):
  `restore.replace`, `restore.revert`, `restore.recreate`, the library jobs (create, delete,
  recover, purge) and the other system jobs. A backup cut by a cancel or a graceful stop ends
  `interrupted`, without a `backup.failed` event. A job that has already ended is not
  cancelled: `SQS-J006` (`409` in the API).
- Who may cancel or retry: whoever may start the operation of the job's type (its `Action`):
  `backup.create` for a backup, `restore.replace` for a restore by replacing and a recreate,
  `library.delete` for trash, recover and purge, administrators for system jobs. The panel and
  the API refuse the rest with `SQS-A030` and record a `denied` entry; `job.cancel` and
  `job.retry` (old and new job) are audited.
- Retry policy: only idempotent, non-destructive types are queued again with their original
  parameters: `backup.create`, `backup.verify`, `backup.export`, `backup.import`, and the system
  jobs retention, verification of the latest backups, optimization, control plane backup,
  catalog check and rebuild, purge of expired items and housekeeping. `library.create`,
  `library.delete`, `library.untrash`, `library.purge`, `restore.new`, `restore.replace`,
  `restore.revert`, `restore.recreate` and the upgrade window are refused with `SQS-J030`: the
  job page links to the page where the operation starts, which asks for its confirmation
  again. Stored parameters that do not decode give `SQS-J031`.
- Graceful stop (`SIGTERM`): the panel stops (up to 10 s), then the jobs (cancellable ones are
  cancelled and end as `interrupted` with `SQS-J010`, like after a crash, so they can be
  retried), then the notifications, so the `job.interrupted` events go out. The jobs and the
  notifications share 100 s; the notifications keep at least 10 s of it. All of it fits in the
  120 s `stop_grace_period` of the compose file.
- The final state of a job is written with up to 5 attempts (0.1 s, 0.5 s, 2 s and 5 s apart),
  never on the cancelled job context. If it still fails, the row stays `running` until the next
  start marks it `interrupted`; meanwhile it does not hold back new runs of the same type and
  library (schedules keep creating jobs).
- Heartbeat (ADR 0032): the server writes `heartbeat_at` on every job it runs when the job starts
  and every 10 s while it runs; a write that fails is logged and the next tick tries again. The
  server itself does not read it: it knows which jobs it runs. A console process runs no jobs, so
  for a unique job (ADR 0028, ADR 0029) it counts a `running` row as holding the identity only
  while its heartbeat is less than 45 s old: `sqsolve restore --replace` repeated while the
  server runs the same replacement joins that job, and with other parameters it gets `SQS-J005`,
  as for a queued job. A row whose heartbeat stopped (the server stopped or was cut) holds
  nothing; the next start marks it `interrupted`. A console request made in the first 45 s after
  the server was cut joins the interrupted job instead of queueing a new one; ask again after
  the next start.
- The dispatcher reads the queue 50 rows at a time and skips blocked jobs (library locked, heavy
  slot taken), so a full page of blocked jobs does not starve runnable ones further down. A
  panic in the dispatcher or the scheduler is logged, recorded as a critical
  `system.internal_error` event and the loop goes on; a schedule that panics moves on to its
  next run.
- Job and log history: 90 days (events: 180 days), removed by housekeeping (§12). An
  interrupted restore, revert, delete, recovery from the trash, recreate or purge that
  reconciliation has not settled yet is kept past that until it is settled (§8).

## 12. Default maintenance jobs

The schedules are fixed (they cannot be edited in the panel) and run in the time zone of `TZ`
(UTC by default). When `TZ` changes, the next start moves them to the new zone; a run that was
already due is still made, or reported as missed, before the schedule goes on in the new zone.
Administrators can run retention, the weekly verification, optimization, the control plane
backup and the catalog check by hand from Settings, Maintenance.

| Job | Schedule |
|---|---|
| Retention for every library with a policy of its own (§6) | Daily 04:00 and after every backup |
| L2 verification of the newest verified backup of each library | Sunday 05:00 |
| `VACUUM (ANALYZE)` per library (`vacuumdb --analyze --skip-locked`) | Sunday 03:00 |
| Schema fingerprint | Every 5 min |
| Volume space | Every 5 min |
| Catalog and file consistency | Daily 04:30 |
| Control plane backup (SQLite copy, the newest 30 kept, and the audit log of the month, also of the previous one on the first three days) | Daily 04:15 |
| Housekeeping: jobs older than 90 days, events older than 180 days, expired export workspaces, rows of backups deleted more than a year ago, audit chain and SQLite integrity checks, `backup.stale` warnings | Daily 04:45 |
| Purge of expired trash and `__prev` | Daily 04:20 |
| Certificates about to expire (the self-generated panel certificate is renewed first) | At start and every 24 hours |
| Rotation of the `sqsolve_admin` password | No scheduled job; by hand only (docs 08 §6) |

## 13. Notifications

- Channels: webhook, ntfy and email (SMTP). SMTP and ntfy have not been tested against real
  servers, only against local test servers in the unit tests.
- Rules, per channel: event type patterns separated by commas (`*`, `backup.*`,
  `backup.failed, storage.low`) and a minimum severity.
- A new channel starts with the pattern `*` and the minimum severity `error`: `error` and
  `critical` events of every type. Warnings such as `backup.stale` only go out if the severity
  is lowered.
- Grouping, per channel: events with the same type, library and discriminator (the job type of
  `job.*` events, the volume of space events, the account and address of `auth.*` events, the
  certificate of `tls.expiring`, the kind of `backup.missed`, the loop of
  `system.internal_error`, when the event carries them) are delivered once per 30 min
  window. Within the window an event more severe than any delivered in it (a space warning that
  becomes an error) is always delivered. `postgres.up` ends the window of `postgres.down` (even
  on a channel that does not send info events), so a new outage is delivered at once; the
  summary of `postgres.down` events held in that window goes out before `postgres.up`. When a
  window ends with held events, a summary goes out: the latest one with "N more like this". A
  graceful stop sends the summaries of open windows.
- A failed delivery is tried again after 10 s, 1 min, 10 min and 1 h; the channel shows its
  last error. Test sends a `system.test` event at once.
- Webhook and ntfy URLs that point to loopback, private or link-local addresses are saved with a
  warning (`SQS-N042`, docs 08 T-16).
- Webhook: the JSON payload of docs 10 §5, signed with HMAC-SHA256 (`X-Sqsolve-Signature`) when
  the channel has a secret; redirects are not followed.
- Email: subject `[<instance name>] <severity>: <message>` (the message cut at 120 characters),
  plain text body with the message and the time. STARTTLS by default, direct TLS or none.
- ntfy: title `[<instance name>] <severity>`, priority by severity (info 3, warning 4, error and
  critical 5), the event type as tag, and a link to the job when the panel address is known.
