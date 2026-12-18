# ADR 0031. A library stays locked after a replace or a revert until it is reopened

**Status:** Accepted (2026-12-18), Diego's decision, with the Resolve record of the 1.3.0
acceptance (`docs/acceptance/1.3.0.md`). Proposed on 2026-12-17. Changes the last step of ADR 0010
("reopen") and the access a swap leaves under ADR 0024.

**Context.** Risk T-05: with a project left open, Resolve reconnects on its own after a restore
by replacing or a revert and saves the edits it holds in memory into the restored library
(PoC-09, the 1.2.2 acceptance). Since 1.2.2 the replace and revert pages ask to close the
project on every workstation first, but nothing enforced it: the swap ended by reopening the
library (roles `LOGIN`, database open), so a workstation that had not closed its project wrote
its old state over the restored data within seconds. The swap closed the database before the
renames, but the roles kept `LOGIN` while the restored database already had the library's
name.

**Decision.**

1. The lock of a swap (replace and revert) sets every role of the library `NOLOGIN`
   (`SQS-R063` if it cannot, and nothing is swapped), then closes the database and its sessions
   as before.
2. After the swap the library does not reopen: it ends in state `maintenance` with a restore
   lock that names the job (`restore_lock_job`, `restore_lock_type`, `restore_lock_at`, migration
   0009). A revert of a `missing` library (its previous state put back under its name) ends the
   same way. The library page and list, the API (`restore_lock`, `state_label` "Locked after
   restore") and the Attention list of the dashboard and `GET /api/v1/system/status` show it. Backups, a later replace or revert, delete and export keep working,
   as in maintenance (ADR 0024).
3. The lock survives a restart, a cut and a failure: reconciliation applies the access of the
   state (`maintenance`), a swap it completes from its journal ends locked under the interrupted
   job, and a swap whose lock after it could not be written stays pending (`jobs.ErrUnsettled`)
   with its roles `NOLOGIN` instead of being reopened. A library deleted, or recreated after its
   database was lost, while locked comes back locked. A replace whose lock fails before the
   point of no return gives the library back the access of its previous state.
4. Only an explicit reopening ends the lock: an administrator with `library.maintenance`
   confirms that every workstation closed the projects of the library, or quit Resolve, since
   the restore (`projects_closed`; without it `SQS-R064`). It is audited (`library.maintenance`
   with `restore_lock_job`, `restore_lock_type` and `projects_closed`) before it is done, and it
   gives `LOGIN` back only to roles whose credential is active (ADR 0024). Turning maintenance
   off the usual way is refused with `SQS-R064` while the lock is on. A reopening that finds the
   library changed meanwhile changes nothing (`SQS-R066`).
5. A restore as a new library and a recreate of a library that was not locked are not locked:
   no workstation had a project of that database open.

**Alternatives.** A fixed wait before reopening: there is no time after which Resolve gives up
its pending edits. Counting sessions: Resolve reconnects after the swap, so a count taken
before or after says nothing about edits held in memory. Closing only the database: the restored
database is created open and gets the library's name, and the 1.2.6 rule (ADR 0030) is that
maintenance blocks roles, not the database. Reopening on a timer or on the next start: it would
reopen a library while a forgotten workstation still holds the project.

**Consequences.** After every replace and revert an administrator has to reopen the library;
the catalog of 1.3.0 is migrated (0009), and the catalog copy that a rollback to an earlier
version needs has no lock, so the libraries locked at that moment are reopened, with the
confirmation, before going back;
workstations cannot connect until then; Resolve Studio 21.2.2 showed "Critical Error Saving
Project" on a save during the lock and could not close the project until the reopening, so such a
workstation quits Resolve (`docs/acceptance/1.3.0.md`). The confirmation is a statement of the administrator: sqsolve
cannot verify that every workstation closed its projects, and a workstation that keeps a project
open through the reopening can still write its old edits (the guidance to close projects on every
workstation stays). The API keeps `POST /libraries/{id}/maintenance`; a client that turned
maintenance off with `{"enabled": false}` gets `SQS-R064` for a locked library until it sends
`projects_closed`. The tests are `TestReplaceAndRevertLockTheLibraryUntilReopened`,
`TestNoLoginBetweenTheSwapAndTheLock`, `TestReplaceStopsWhenTheRolesCannotBeLocked`,
`TestReconcileLockOfASwap` and `TestTheLockSurvivesTrashAndRecreate` (core, PostgreSQL),
`TestLibraryLockedAfterRestoreWithPostgreSQL` (panel) and `TestAPILibraryLifecycleWithPostgreSQL`
(API). What Resolve does against the lock is recorded in the 1.3.0 acceptance.
