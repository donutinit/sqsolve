# Runbook: restore a backup and revert

When: a project, or the whole library, was deleted or broken, and there is a verified backup.

## A. Recover a project without touching the library

1. Backups, open the backup from the date you want. Verification must say "Checksum and index OK"
   or "Test restore OK".
2. "Export .drp and .drx", "Prepare the export". The export is experimental and off by default:
   if the page says so, enable it in Settings, General, Experimental. Wait for the job to finish
   (the job page shows it; a backup of several GB takes minutes).
3. Go back to the export page: download the project's `.drp` or the grades' `.drx`. Import them
   in Resolve. Expected: Resolve opens the project or applies the grade.
4. "Close and delete the temporary database".

If you would rather have that day's whole library next to the current one: "Restore", "As a new
library", another identifier, "Restore as new". Expected: it appears as Active with its own
password; connect it from Resolve with Connect.

## B. Replace the library with a backup

1. Ask everyone to close the project in Resolve (or quit Resolve) on every workstation of that
   library, and not to open it again until you reopen the library (step 5). "Close open
   sessions" in step 3 does not replace this: Resolve shows nothing when its sessions are closed,
   reconnects on its own, and its next save writes its pending changes into the restored library
   (PoC-09, `docs/acceptance/1.2.2.md`). The library stays locked after the swap, so no
   workstation can reconnect until you reopen it (ADR 0031), but a project left open still holds
   the old edits in memory and can save them once the library is reopened.
2. Backups, open the backup, "Restore", the card "Replace" followed by the library's name.
3. Type the identifier to confirm and "Replace library". Without "Close open sessions" the job
   waits up to 10 minutes for the sessions to close and then fails with `SQS-R020`. Expected:
   one job with the steps "Check space", "Check", "Pre-restore backup", "Restore" (into a
   separate database), "Compare with the manifest", "Wait for sessions to close", "Lock
   connections", "Swap databases" and "Lock until reopened".
   Its log ends with "Backed up the previous state ..." and it ends as "Succeeded". The library
   shows "Locked after restore", whether it was active or in maintenance, and the dashboard's
   Attention block lists it.
   Pressing "Replace library" again while that job is queued or running opens the same job;
   with another backup or the other choice of "Close open sessions" it is refused with
   `SQS-J005` until the job ends.
4. Check with every workstation that the projects of this library are closed, or Resolve quit,
   since the restore.
5. Reopen the library (section D).
6. Ask everyone to open the project again in Resolve; the library entry and its password do not
   change. Expected: the projects as they were in the backup.

If the job fails before or at "Swap databases" with any code other than `SQS-R053` or `SQS-R067`:
the original library is still in place and usable; check the job log and `sqsolve doctor`.
`SQS-L052` means a session sqsolve cannot close (a superuser's) is connected: close it and run the
restore again. `SQS-R063` means the library's roles could not be set `NOLOGIN` before the swap:
nothing was swapped and the library keeps its access; fix the cause the detail names (usually
PostgreSQL) and run the restore again.

If the job fails with `SQS-R054` (swapped, but locking the library after the swap failed): the
restored data is in place and the library stays closed to its workstations. Fix the cause the
detail names and restart sqsolve: reconciliation at the start completes the lock. Expected: the
library shows "Locked after restore"; then follow steps 4 to 6. Turning maintenance on and off
does not reopen it.

If the job fails with `SQS-R067` (the connection to PostgreSQL broke during a rename of the swap
and sqsolve could not tell whether the rename took effect): nothing was dropped and the library
stays "Restoring", closed to its workstations. Once Health shows PostgreSQL answering, restart
sqsolve: reconciliation completes or undoes the swap from its journal. Expected: the library
shows "Locked after restore" (the swap was completed: follow steps 4 to 6), or it is back as it
was before the replacement (the swap was undone: replace again if you still want to).

If the job fails with `SQS-R053` (the swap stopped halfway and the original could not be put
back): nothing was dropped. The library shows "No database on the server" and the error names
the database holding the original (`<identifier>__prev_<mark>`). Use section C: Revert puts it
back under the library's name.

If Activity shows a "reconciliation pending" warning (`library.reconcile_pending`) after a
restart: sqsolve was stopped during a restore, revert, delete, recovery from the trash or
recreate and could not settle it at start. Nothing was changed or deleted: the library keeps its
state (usually "Restoring") and the databases the warning lists are kept. Fix what the warning
names (for example close the session that refused the rename) and restart sqsolve; every start
tries again. Expected: the warning stops and the library is Active (or in the trash, for a delete
or for a recovery that had not moved its database back), or "Locked after restore" for a swap
that reconciliation completed: follow steps 4 to 6.

If the log says "Could not back up the previous state": the replacement worked, but the
previous version is only covered by the pre-restore backup. It is kept (not deleted when it
expires) until a backup of it succeeds; fix the cause (usually space on the backups volume)
and the next nightly purge job takes that backup before deleting it.

## C. Revert a replacement

Up to 7 days afterwards (Settings, General, "Previous state after restore (days)"):

1. Ask everyone to close the project in Resolve, as in section B step 1: a revert always closes
   the open sessions, and a project left open can save its pending changes into the reverted
   library once it is reopened.
2. Library, Danger zone tab, "Revert the last restore", "Revert". Type the identifier and
   "Revert".
3. Expected: a job that swaps back; the library has the data it had before the replacement and
   shows "Locked after restore", as after a replacement. The version you leave is backed up and
   kept, so the revert can be reverted too. The failures of section B apply the same way.
4. Check with every workstation that the projects of this library are closed, or Resolve quit,
   and reopen the library (section D).
5. Ask everyone to open the project again in Resolve.

For a library in "No database on the server" that still has a previous version (after an
`SQS-R053`, or if its database was lost), the same Revert renames the previous version back to
the library's name and the library is locked after the restore: reopen it as in section D. The
library page offers it next to "Recreate from the last backup"; Recreate restores the last
verified backup instead (a library that was not locked comes back Active).

The previous version is deleted when its period expires only if there is a verified backup of
it; otherwise it is kept and a "previous state kept" warning (`SQS-R055`) appears in Activity.

## D. Reopen a library locked after a restore

After a replacement or a revert the library stays "Locked after restore" (ADR 0031): its credentials
cannot log in, so a Resolve that kept a project open cannot save its old edits into the restored
data. Backups, another replacement or revert, delete and export keep working meanwhile. A restart
of sqsolve does not reopen it.

What Resolve Studio 21.2.2 did on macOS and Linux in the 1.3.0 acceptance
([record](../acceptance/1.3.0.md)): a workstation that saved while the library was locked showed
"Critical Error Saving Project" ("Reload Current", "Export Changes & Reload"), although the save
call of its scripting API returned success. "Reload Current" then gave "Unable to Open Project",
and closing the project brought the first message back, so that workstation cannot close the
project until the library is reopened. "Export Changes & Reload" failed too ("Unable to Export
Project", no file written), so the edits that workstation had not saved cannot be kept from
there. The same happened on TrueNAS with a workstation on the LAN. A workstation that did not try
to save during the lock showed nothing at all, and its first save after the reopening wrote its
old edits into the restored data.

1. Make sure every workstation closed the projects of this library, or quit Resolve, since the
   restore. sqsolve cannot check this. A workstation showing "Critical Error Saving Project" cannot
   close the project: quit Resolve there, forcing it to quit if the message keeps coming back. Ask
   every workstation, also those that show no message: one that still has a project open through
   the reopening saves its old edits into the restored data.
2. Library, Danger zone tab, "Reopen after the restore". Tick "Every workstation closed the
   projects of this library, or quit Resolve, since the restore" and "Reopen". From the API, with
   an administrator's token and the `admin` scope: `POST /api/v1/libraries/{id}/maintenance` with
   `{"enabled": false, "projects_closed": true}`.
3. Expected: the library is Active and the dashboard's Attention block no longer lists it. The audit
   log has a `library.maintenance` entry with the job that locked it and `projects_closed`.
   Workstations with an active credential connect again; revoked ones stay out.

`SQS-R064`: the confirmation was missing, or maintenance was turned off the usual way (the API
without `projects_closed`); nothing changed. `SQS-R066`: the library changed while it was being
reopened (for example a newer restore locked it again); it stays locked: open its page again and
check which job locked it. `SQS-R065`: the library is not locked after a restore (for example it
is in the trash); nothing changed.

## From the console

```
docker compose exec sqsolve sqsolve backup list <identifier>
docker compose exec sqsolve sqsolve restore <backup-id> --new <new-identifier> --wait
docker compose exec sqsolve sqsolve restore <backup-id> --replace --confirm <identifier> --wait
```

Close the projects first, as in section B step 1. If the server is already running the same
replacement, the command says "The same replacement is already running as job <id>; this request
joined it and queued nothing." and, with `--wait`, follows that job; with another backup or another
choice of `--terminate` it ends with `SQS-J005`. After a replacement the library stays locked:
reopen it in the panel or the API (section D); the console has no command for it. `sqsolve library
list` shows it as "Locked after restore".
