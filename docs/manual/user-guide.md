# User guide

Everything an administrator needs to install, run and recover sqsolve. The README is the short
version; this is the long one. Error codes are listed in [errors.md](errors.md); step-by-step
procedures with expected output are in the [runbooks](../runbooks).

## Contents

1. [How it is built](#how-it-is-built)
2. [Requirements](#requirements)
3. [Installation](#installation)
4. [First start](#first-start)
5. [Libraries and Resolve workstations](#libraries-and-resolve-workstations)
6. [Backups](#backups)
7. [Restore](#restore)
8. [Access and security per library](#access-and-security-per-library)
9. [Panel users, notifications and API](#panel-users-notifications-and-api)
10. [Export projects and grades](#export-projects-and-grades)
11. [Console](#console)
12. [Updating](#updating)
13. [Moving to another server or recovering from a disaster](#moving-to-another-server-or-recovering-from-a-disaster)
14. [Troubleshooting](#troubleshooting)

## How it is built

```
 Resolve workstations ──TCP 5432──▶ postgres   (official PostgreSQL 18 image)
                                        ▲ internal socket
 Browser ───────────────HTTPS 9432──▶ sqsolve    (panel, API, backups, jobs)
                                        │
             volumes: db (SSD) · app (SSD) · backups (another disk)
```

- **postgres**: the official `postgres:18.7-trixie` image, pinned by digest. Workstations connect
  here.
- **sqsolve**: a single Go binary on that same image, so `pg_dump` and `pg_restore` always match
  the server version. Runs unprivileged, with a read-only file system and no Linux capabilities.
  Talks to PostgreSQL only through the internal socket.
- **sqsolve-init**: runs once at every start, without network. Prepares folders, permissions,
  secrets and the PostgreSQL configuration, then exits.

Three folders of yours (ADR 0018):

| Volume | Inside the containers | What it holds | Where to put it |
|---|---|---|---|
| db | `/var/lib/postgresql` | PostgreSQL data and the configuration sqsolve generates | SSD |
| app | `/var/lib/sqsolve` | Catalog, panel users, secrets and the panel certificate | SSD |
| backups | `/backups` | Backups, manifests and catalog copies | **Another disk**, so data and backups are not lost together |

## Requirements

- Linux with Docker Engine and Docker Compose v2, on `amd64` or `arm64`. A NAS that accepts
  Compose works (TrueNAS with "Install via YAML", Portainer, Unraid), as does any Linux server.
- Ports 5432 (workstations) and 9432 (panel) free on that machine.
- Workstations on the same LAN or connected through the studio VPN. **Never publish 5432 or
  9432 to the Internet.**
- Space: your libraries in `db`, plus several times their compressed size in `backups`,
  depending on how many backups you keep.

Tested in CI with Docker Compose on Ubuntu, with user 1000 and with 568 (the TrueNAS apps
user). On TrueNAS itself: tested on TrueNAS 25.10 as a Custom App.

## Installation

### 1. Create the folders

Three empty folders: two on SSD and the backups one preferably on another disk. For example:

```
/mnt/ssd/sqsolve/db
/mnt/ssd/sqsolve/app
/mnt/disks/sqsolve-backups
```

On TrueNAS use one dataset per folder. The tested preset is **Generic** (POSIX permissions).
With other presets the dataset uses NFSv4 ACLs: `sqsolve-init` checks that the PostgreSQL folder
ends up with the permissions PostgreSQL demands and, if not, stops with error `SQS-C054`; it also
checks that the secret files keep their restrictive modes and, if an ACL widens them, stops with
`SQS-C085`.

### 2. Adjust the compose file

Copy [`deploy/compose.yaml`](../../deploy/compose.yaml) and change only this:

1. The three paths in the `x-volumes` block, only the part before the colon. Each is written
   once there and the services use it.
2. `TZ`, your time zone (for example `America/Mexico_City`). Backup schedules use this zone.
3. The image version in `x-sqsolve`, only if you want to pin one. With `1` you receive every
   1.x release and TrueNAS tells you with "Update available"; with an exact version (`1.2.1`)
   nothing changes until you change it. Do not use `edge`: it is the latest of `main`,
   unreleased.
4. If port 5432 is already taken on the host (it happens on Synology), publish it only on the
   LAN IP: `"192.168.1.10:5432:5432"`.

If your NAS requires another user for apps (568 on TrueNAS), change **all three** together:
`SQSOLVE_UID`, `SQSOLVE_GID` and the `user:` line of the `sqsolve` service. If they do not match,
sqsolve refuses to start and tells you which one to change (error `SQS-C053`).

### 3. Bring it up

```
docker compose -f compose.yaml up -d
docker compose -f compose.yaml ps
```

On TrueNAS: Apps, "Install via YAML", paste the edited file. The app gets a "Web UI" button
that opens the panel and a notes card with the essentials. TrueNAS keeps the file as data: if
you edit the app later you will see it without comments, with every value written out where it
is used and the keys in alphabetical order. That is normal.

### 4. Find the installation code

```
docker compose -f compose.yaml logs sqsolve
```

You will see a box with a code like `ABCDE-FGHJK`. It only works until you create the first
administrator; if you restart the container before that, a new one is printed.

## First start

1. Open `https://<server-ip>:9432`. The browser will warn that the certificate is not trusted:
   that is normal, sqsolve signed it itself. Accept the warning. Later you can upload your own
   certificate in Settings.
2. The wizard asks for:
   - the installation code;
   - your username and a password of at least 8 characters;
   - **the address workstations use** to reach the server (its LAN IP or a host name). It is
     the one shown in the connection instructions;
   - the installation name (shown in the panel and in notifications);
   - the default backup schedule for new libraries: activity-based (recommended), daily at
     02:00, every 4 hours from 09:00 to 21:00 Monday to Saturday, or every 4 hours every day.
     Each library can be changed later (Schedule tab), and the default for new libraries in
     Settings, General.
3. **Download the recovery kit** and keep it off the server (password manager, a USB stick in a
   drawer). It holds the master key that encrypts the library passwords. Without it, on another
   server you recover the projects but the workstations need new passwords. You can download it
   again in Settings.

Optional: second factor (TOTP) in "My account" (your name in the menu); Settings can make it
mandatory for administrators. The panel is always HTTPS.

## Libraries and Resolve workstations

### Create a library

1. Dashboard, "New library". Type a name (for example "Client X, season 2"). sqsolve proposes an
   identifier (`client_x_season_2`): lowercase, digits and underscore, 3 to 40 characters. The
   identifier is the database and user name in PostgreSQL and does not change later; the visible
   name does.
2. An **initialization window** of 60 minutes opens. On **one workstation only**:
   - open Resolve's Project Manager and add a network (PostgreSQL) project library with
     **Create**;
   - as the library name type **exactly the identifier**;
   - as location, the server IP or host name (no port);
   - the user and password the panel shows ("Reveal password" is recorded in the audit log).
3. Resolve creates the database and its tables. sqsolve detects it within seconds, closes the
   window, removes the permission to create databases and takes the first backup. The library
   becomes "Active".

If a different name was typed in Resolve, the panel tells you which database was created and
which one it expected. If the window expires, "Open another window".

The exact names of buttons and fields change between Resolve versions. "Create" from the
Project Manager worked on Linux with Studio 21.1.1 and on macOS with Studio 21.2.2.
Linux joined the latter library with "Connect" and a per-person credential.

### Connect the other workstations

On each workstation: add the network library with **Connect** and the same data. The
"Instructions to share" link on the Connection tab of each library opens a page ready to print
or send, without the password. Resolve does not ask for the port: it uses 5432. For live
collaboration every workstation needs Resolve Studio on the same version and TCP ports 50059 to
50314 open **between workstations** (that traffic does not go through sqsolve). Chat and bin
locking worked in the [two-workstation test](../acceptance/resolve-21.2.2.md) over SSH
forwards. Check the connection between editors on your network.

### Maintenance, trash and purge

- **Maintenance**. Save and close all projects on every workstation first. With JavaScript
  enabled, the panel asks you to confirm this before starting maintenance. The API does
  not prompt you. Maintenance prevents new logins. Resolve may need a new connection to
  finish a save even when "Also close open sessions" is off. In testing, edits were missing
  after reopening the project. Wait for the administrator to reopen the library before
  reconnecting. If sqsolve cannot close requested sessions, it reports `SQS-L082` and the
  library stays in maintenance. Close the remaining sessions from the Activity tab.
  Backups, restore by replacement, revert, delete and export keep working because
  sqsolve can still reach the database. Reopening
  enables only the users whose credential is active: a revoked person stays out.
- **Delete**: takes a final backup, moves the library to the trash for 30 days and takes it off
  the network. It can be brought back from the trash.
- **Purge**: drops the database and its users for good (backups stay according to retention).
  Asks you to type the identifier. If the library user still owns another database, the purge
  does not drop it and waits: the library page lists it, a "purge waits" warning names it once,
  and the daily purge runs again once you have dealt with it (`docs/runbooks/blocked-purge.md`).

## Backups

- **Activity-based by default**: every 15 minutes sqsolve checks whether the library changed
  since the last backup and only then backs up. While someone works you get one per check; if
  nobody touches it, none, and the last one still counts as current. If you prefer fixed hours,
  each library accepts a cron expression (Schedule tab). Settings, General, "Default policy for
  new libraries" sets what a new library starts with: activity-based with its interval or a cron
  expression, and the retention. Small random offset per library so they do not all start at
  once. Also "Back up now".
- Each backup is a `pg_dump` in custom format taken from a consistent snapshot of the database,
  with exact row counts in that same snapshot, a SHA-256 checksum and a JSON manifest next to it.
  It is written as `.partial` first and only renamed when complete.
- **Verification**: every backup is checked when it finishes (checksum and readable index). Every
  Sunday at 05:00 a **test restore** of the latest backup of each library runs in a temporary
  database and compares structure and rows with the manifest. You can request it by hand on any
  backup. Only a real fault marks a backup as failed (checksum that does not match, archive that
  cannot be read, test restore that does not match). When a verification cannot run (not enough
  space on the database disk, cancelled, a restart, PostgreSQL unavailable) the backup keeps its
  state and can still be restored: its page shows why the last verification did not run and a
  `backup.verify_skipped` warning is recorded.
- **Activity-based backups** compare with the newest **verified** backup: if the last one failed
  its verification, the next check backs up again even when nothing changed.
- **Retention** per library: by default the last 10, the newest of each of the last 14 days, 8
  weeks and 12 months that have a backup, and the last verified one is never deleted. "The last
  10" are counted in the order the backups were taken, so a clock change cannot delete the
  backup just taken. Pinned backups are never deleted, those taken before a restore, a delete or
  a Resolve upgrade are kept for 30 days, and a backup a restore, verification or export is
  about to use is kept until a later run. The backups taken before a restore do not count among
  the last 10 (every replacement or revert adds two: one before the swap and one of the previous
  version right after it), so several restores in a row do not push your regular backups out.
  After their 30 days they are deleted once 10 newer backups of other kinds exist, unless the
  daily, weekly or monthly rules keep them. The Schedule tab shows how many backups the saved
  policy keeps and how many the next pass would delete. A library without a policy of its own,
  such as one rebuilt from the backups volume, keeps all its backups until one is saved in its
  Schedule tab, which says so. Every backup retention deletes is in the audit log
  (`backup.expire`, actor "system"), and so are the previous versions kept after a restore that
  sqsolve deletes when their days are over. By hand you can delete any backup except
  a pinned one (unpin it first) and the newest verified one of a library that still exists (even
  if its database is missing: it is the one used to recreate it).
- **Protection timeline**: every library is a track and every backup a marker (tall if the test
  restore passed, medium if checksum and index passed, dotted if unverified, a red cross if it
  failed). The amber band marks time without a verified backup (48 hours by default), unless the
  library has not changed since the last one: then it is still protected.
- **On disk**: `backups/libraries/<identifier>/<year>/<month>/<identifier>_<date>_<id>.backup`
  plus its `.manifest.json`. They are standard files: `pg_restore` can read them even if sqsolve
  is gone.
- **Export from a backup**: on any backup's page, "Export .drp and .drx" restores it into a
  temporary database and lets you download projects and grades exactly as they were that day,
  without touching the library (experimental; enable it in Settings).
- **Download** a backup from its page. **Import** one from elsewhere (another server, the
  official Project Server, a download): upload it from "Import", or copy it to `backups/_import/`
  and pick it from the list (better for multi-GB files). sqsolve imported and verified a backup
  from Resolve Studio 21.2.2 on macOS. Project Server files remain unverified.
  For a new library use "Restore as new" in sqsolve. Resolve's own Restore can report success
  despite ownership errors. Wait until the copy has finished. A file that is still growing
  is refused (`SQS-B071`). Every import reads the whole archive before cataloguing it, so a
  file cut short or damaged is refused too (`SQS-B072`). The file in `_import/` is never moved during the import; if you tick "Delete
  the original from the import folder when done" it is removed only once the backup is in the
  catalog (without writing the data twice), so a power cut in the middle never costs you your
  only copy. If you replace or change that file while it is being imported, it is not deleted
  (you get a warning), and a change that would alter what is being catalogued stops the import
  (`SQS-B074`).

If the backups disk gets unmounted, sqsolve notices (every volume carries a marker) and does not
write backups into the wrong empty folder. Nor does it delete any: retention waits (its job fails
with `SQS-S001` until the disk is back) and deleting a backup by hand is refused with the same
code, so the panel never calls a backup deleted while its file is still on the disk.

## Restore

From a backup's page, "Restore":

- **As a new library** (recommended): creates another library with its own user and password.
  The original is untouched. Use it to recover a deleted project without affecting anyone.
- **Replace** and the library's name (button "Replace library"): first backs up the library as
  it is now, restores into a separate database, compares it with the manifest, waits up to 10
  minutes for the open sessions to close (or closes them if you tick "Close open sessions") and
  swaps the databases. The previous version is kept for 7 days to **revert** from the Danger zone
  tab.
  Asks you to type the identifier. Important: ask anyone with a project of the library open to
  close it, or quit Resolve, first, and to open it again only after the library is reopened.
  Resolve shows nothing when its sessions are closed: it reconnects on its own after the swap,
  its next save writes the changes it has pending into the restored library, and the open
  project can keep showing the previous state until it is reopened (PoC-09,
  [acceptance 1.2.2](../acceptance/1.2.2.md)). The same applies to a revert, which always closes
  the open sessions.

**Locked after the restore.** After a replacement or a revert the library stays locked: it shows
"Locked after restore" in the list, on its page and on the dashboard, and no workstation can
connect to it, so none can save old edits into the restored data. A workstation that tries to
save meanwhile shows "Critical Error Saving Project" and cannot close the project until the
library is reopened: quit Resolve there, forcing it to quit if the message comes back. Its
"Export Changes & Reload" fails too, so the edits it had not saved are lost (Resolve Studio
21.2.2, [1.3.0 acceptance](../acceptance/1.3.0.md)). A workstation that did not try to
save shows nothing, and its first save after the reopening writes its old edits into the restored
data, so ask every workstation. Backups, another replacement or revert, delete and export keep
working, and a restart of sqsolve does not reopen it. Once every workstation has closed the
projects of the library, or quit Resolve, an administrator opens the Danger zone tab, "Reopen
after the restore", ticks "Every workstation closed the projects of this library, or quit
Resolve, since the restore" and selects "Reopen" (from the API:
`POST /api/v1/libraries/{id}/maintenance` with `{"enabled": false, "projects_closed": true}`).
Without that tick it is refused (`SQS-R064`). sqsolve cannot check the statement: a project
still open through the reopening can save its old edits, so ask first. Reopening makes the
library Active, also if it was in maintenance before the restore; users whose credential was
revoked stay out. Editors: wait until the administrator reopens the library, then open the
project; it shows the restored contents. A restore as a new library is not locked.

Right after the swap sqsolve also backs up the previous version itself, so whatever was saved
while the restore ran is in a backup too; a previous version is never deleted (when it expires,
or when a newer restore replaces it) without a verified backup of it.

Before creating any database, every restore (and a recreation or an export from a backup)
checks that the database disk has room for the restored copy (`SQS-B022`). When replacing, the
current library stays where it is as the previous version, so only the restored copy needs free
space; keep in mind that both use the disk until the previous version expires.

A job that is still queued can be cancelled from its page, whatever its type: a replacement,
revert, recreate or delete cancelled before it starts leaves the library as it was. Once it is
running, only backups, verifications, imports, exports, restores as a new library and the
database optimization can be cancelled.

If sqsolve or the server die mid-restore, at start the job journal is read and the library is
left in a consistent state. If that start cannot settle it (PostgreSQL not answering yet, a
rename refused), nothing is changed or deleted, a "reconciliation pending" warning in Activity
says why, and every start tries again. A swap that start completes leaves the library locked, as
a finished one does. If the connection to PostgreSQL breaks during a rename and sqsolve cannot
tell whether it took effect (`SQS-R067`), it changes nothing more, the library stays closed and
the next start completes or undoes the swap. If the swap ever stops halfway and the original
cannot be put back under its name (error `SQS-R053`), the library shows "No database on the
server" and its Revert puts the original back (locked, as after any revert).

## Access and security per library

- **One password per person** (Access tab, "Credential for a person"): creates users like
  `client_x_season_2__maria`. What that person creates belongs to the library, and you can revoke
  them without changing everybody's password. Revoking also closes their open sessions; if they
  cannot be closed the panel says so (`SQS-L081`): the person cannot connect again, but a Resolve
  still connected with that user keeps working until it disconnects or you close that session
  ("Close" in the Activity tab, or maintenance with "Also close open sessions"). The Linux workstation
  used a per-person credential to create and save a project in the 21.2.2 test.
- **Change password** (Access tab): the workstations using it will have to type the new one.
- **Allowed networks** (Access tab): limit the networks that can reach that library (for example
  `192.168.10.0/24`). Without rules, any address that reaches the port can connect. On the LAN
  PostgreSQL sees each workstation's real IP; with the TrueNAS Tailscale app everything that
  comes through the VPN arrives with the Tailscale container's IP (`172.16.10.1` in the test
  installation), so that is the address to allow.
- **Sessions** (Activity tab, "Active sessions"): who is connected now, from where and whether
  the connection is encrypted; "Close" terminates a session.
- **Connection limit** (library settings): the most sessions each user of the library (the
  owner and every person) can open; -1 is unlimited. sqsolve's own connections for backups and
  checks do not count, so a busy library can always be backed up.
- **TLS only** (Settings, General, Security): rejects unencrypted Resolve connections. Resolve
  uses TLS on its own when the server offers it, and sqsolve always does; verified with Resolve
  21.1.1 on Linux, also with the mode on. It is the recommended option, but it is not known how
  every Resolve version on macOS and Windows implements it: before enabling it, check that your
  workstations show as encrypted in Sessions and test a new connection afterwards. If a
  workstation can no longer connect, turn it off. If `pg_hba.conf` cannot be rewritten, the save
  shows the error, the setting stays stored and the dashboard shows "The last change of the
  PostgreSQL access rules (pg_hba.conf) did not take effect" until a rewrite succeeds: save the
  settings again or use Settings, Maintenance, "Regenerate pg_hba.conf".
- The administrative PostgreSQL users (`postgres` and `sqsolve_admin`) do not accept network
  connections, only the internal socket.
- Library passwords are stored encrypted with the master key and shown only to administrators;
  every reveal is recorded in the audit log.

## Panel users, notifications and API

- **Roles**: administrator (everything), operator (create, verify and download backups, restore
  as a new library, export, cancel jobs and read the audit log) and viewer (read only). Settings,
  Users.
- **Sign in**: username and password (at least 8 characters, not a common password such as
  `password` or `12345678`). After signing in, the panel only takes you back to pages of this
  same server.
- **Second factor** TOTP with 10 recovery codes, in My account. With "Second factor required for
  administrators" (Settings, General, Security) on, an administrator without it is taken
  straight to the page that enables it after the password, and cannot use the panel until it
  is done. Nobody can remove an administrator's second factor from the panel while the option
  is on; if one loses their phone and recovery codes, `sqsolve admin disable-totp <user>` in the
  container console removes it and they enroll again at their next sign in. While sqsolve cannot
  read its stored settings (`SQS-C035`, see Troubleshooting) it counts the option as on.
- **Lockout**: ten wrong passwords in a row lock the account for 15 minutes; after that it
  works again on its own. During the lock only signing in with the password is refused: panels
  already open and API tokens keep working. To unlock sooner: `sqsolve admin unlock <user>` from
  the container console. Trying again during the lock adds no wait after the unlock. The Users
  table shows "Locked" while it lasts.
- **Password changes** close your other sessions. API tokens keep working; revoke them in
  My account if the password leaked.
- **Notifications**: Settings, Notifications: webhook, ntfy or email (SMTP). sqsolve sends nothing
  off the server until you add a channel.
- **Activity**: events and a hash-chained audit log, exportable as JSONL.
- **Health**: PostgreSQL, space of every volume, certificates and the server's databases.
- **REST API** at `/api/v1`, with tokens you create in My account (scopes: read, backup, restore,
  export, admin). Errors in RFC 9457 format. Examples:

```
TOKEN=sqs_...
curl -k -H "Authorization: Bearer $TOKEN" https://server:9432/api/v1/libraries
curl -k -X POST -H "Authorization: Bearer $TOKEN" https://server:9432/api/v1/libraries/<id>/backups
curl -k -H "Authorization: Bearer $TOKEN" https://server:9432/api/v1/jobs/<id>
```

`GET /api/v1/system/health` needs no token and answers 503 when something is critical: PostgreSQL
not answering or a different cluster from the one sqsolve knows, the backups volume not mounted
or not this installation's, a volume at 90 % or more, or a library whose last verified backup is
older than the stale threshold of Settings (an untouched library is not stale). Point an
external uptime monitor at it. It shows states and counts only, never names or paths; the fields
are in [13-observability.md](../13-observability.md) §3.

## Export projects and grades

Experimental and off by default (Settings, General, Experimental). The Export tab of a library
and the "Export .drp and .drx" page of a backup produce `.drp` files (a complete project, without
stills) and `.drx` files (a grade: node tree and thumbnail of a still) by reading the library,
without opening Resolve. It reads tables Blackmagic does not document: **no guarantee**. Import
every file into Resolve before trusting it. Details in
[22-project-and-grade-export.md](../22-project-and-grade-export.md).

The catalog has two views, Projects and Stills, each with a search box. In Projects, the still
count of a row takes you straight to that project's stills, expanded; in Stills, search by
project, album or still label and the matching albums open on their own.

## Console

Inside the container (actions are recorded in the audit log with actor "console"):

```
docker compose exec sqsolve sqsolve doctor                     # checks everything and says what to do
docker compose exec sqsolve sqsolve library list
docker compose exec sqsolve sqsolve backup create <identifier> --wait
docker compose exec sqsolve sqsolve backup list <identifier>
docker compose exec sqsolve sqsolve restore <backup-id> --new <new-identifier> --wait
docker compose exec sqsolve sqsolve admin list
docker compose exec sqsolve sqsolve admin reset-password <user>
docker compose exec sqsolve sqsolve admin disable-totp <user>
docker compose exec sqsolve sqsolve admin unlock <user>         # lifts a lock before its 15 minutes
docker compose exec sqsolve sqsolve catalog rebuild --wait     # rebuilds the catalog from the manifests
docker compose exec sqsolve sqsolve catalog forget <backup-id> # removes a blocked row after review (no file is touched)
docker compose exec sqsolve sqsolve audit verify
```

`sqsolve help` lists every command. `sqsolve restore <backup-id> --replace --confirm <identifier>`
replaces from the console: if the server is already running the same replacement it joins that
job ("this request joined it and queued nothing"), and it reminds you that the library stays
locked afterwards, to be reopened in the panel or the API. `library list` shows such a library
as "Locked after restore".

## Updating

1. First, back everything up (or confirm in the panel that everything has a recent verified
   backup).
2. With the `1` tag, pulling the new image is enough for every 1.x release; with an exact
   version, change the tag in the compose file first. Then:

```
docker compose pull
docker compose up -d
```

On TrueNAS, with `1`, the app shows "Update available" for every 1.x release and the Update
button does the same as those two commands. TrueNAS compares images with the registry once a
day, so the notice can take up to 24 hours; to skip the wait, from the NAS console:
`sudo midclt call app.image.op.check_update` forces the check, or directly
`sudo midclt call -j app.pull_images sqsolve '{"redeploy": true}'`, which is the Update button.
A change of PostgreSQL major version never arrives through the `1` tag, and sqsolve does not
automate that migration (ADR 0017; see the [roadmap](../20-roadmap.md)).

An installation with a series tag (`1.1`, `1.2`) only receives the fixes of that series. Move
it to `1` once: with Docker Compose, edit the `x-sqsolve` line; on TrueNAS, edit the app and
replace `sqsolve:1.2` (or `sqsolve:1.1`) with `sqsolve:1` everywhere it appears, which is three
times (`x-sqsolve` and the `image` of `sqsolve-init` and of `sqsolve`), then save.

`sqsolve-init` runs again and regenerates the configuration. If the new version changes the
catalog, sqsolve saves a copy first in `app/state-backups/`. To go back, return to the previous
version; if it already migrated, restore that copy.

### Verify the image (optional)

The images of every release (tags `vX.Y.Z`) are signed by the project's CI with cosign, keyless.
To check that the image you are about to run was built by this repository's workflow, use cosign
3 or newer (cosign 2 does not find the signature):

```
cosign verify ghcr.io/donutinit/sqsolve:X.Y.Z \
  --certificate-identity-regexp 'https://github.com/donutinit/sqsolve/.github/workflows/image.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Replace `X.Y.Z` with the exact version you are installing. A `1` or `1.2` tag points to the same
image as the latest release it covers, so it verifies too. The command fails if the image is not signed by that
workflow; images tagged `edge` are not signed.

### PostgreSQL minor updates

The `postgres` image in your compose file is pinned by digest (`postgres:18.7-trixie@sha256:...`)
and **updating sqsolve does not change it**: Docker only pulls the images your file names. A
PostgreSQL minor release carries security fixes, and a rebuild of the same version carries the
security updates of its Debian base, so when the notes of a sqsolve release say that it pins a new
PostgreSQL minor version or a rebuilt image, update it too:

1. Save and close all projects, then back up the libraries. PostgreSQL will restart.
2. Replace the `image:` line of the `postgres` service with the one in the same release's compose
   file (`sqsolve-X.Y.Z-compose.yaml`, attached to the release on GitHub), or paste that whole file
   and set again your paths, `TZ` and user, and change its `x-sqsolve` line back to `1` (the
   release file pins the exact version).
3. `docker compose pull`, then `docker compose up -d`. On TrueNAS edit the app's YAML and press
   Update.

A minor update needs no migration of your libraries. sqsolve does not automate a change of
PostgreSQL major version (ADR 0017).

## Moving to another server or recovering from a disaster

You need **the copy of the backups volume** and **the recovery kit**.

1. On the new server, install as in [Installation](#installation), but mount the copy of the
   backups as the `backups` volume and leave `db` and `app` empty. If sqsolve runs with another
   UID there, add `SQSOLVE_FIX_PERMS: "true"` to `sqsolve-init` for that first start.
2. `sqsolve-init` recognizes the volume, adopts the identity of the previous installation and
   marks the new `db` and `app` volumes with it.
3. In the wizard choose "Recover an existing installation", type the installation code and paste
   the master key from the kit. sqsolve restores its catalog from `_system` and restarts.
4. Every library shows "No database on the server": type its identifier and "Recreate from the
   last backup". With the same master key, workstations keep their password. If a library's
   database comes back by itself (a disk mounted again), sqsolve makes it active again at the
   next start instead, once it has checked that the database has tables; an empty database with
   its name is left alone and a warning says so.

Without the kit, install from scratch, run `sqsolve catalog rebuild` to see the backups and
restore them as new libraries (with new passwords). Verified end to end on 2026-10-19
([acceptance record](../acceptance/1.0.md)). The rebuilt libraries keep all their backups until
you save a policy in their Schedule tab; the backups volume does not record the old policies or
pins, so pin first any backup you want to keep.

## Troubleshooting

First: `docker compose exec sqsolve sqsolve doctor` and the Health page. Errors carry an
`SQS-...` code that also appears in the API; all of them are listed in [errors.md](errors.md).

| What happens | Why | What to do |
|---|---|---|
| The installation code does not appear | There is already an administrator, or you looked at another container's log | `docker compose logs sqsolve`. If there is an administrator and you cannot log in: `sqsolve admin reset-password` |
| `SQS-C053` at start | `user:` of the `sqsolve` service does not match `SQSOLVE_UID`/`SQSOLVE_GID` | Put the same numbers in the three places and bring it up again |
| `SQS-S004` warning in `sqsolve-init` | The backups folder has files that are not sqsolve's | Mount an empty folder. If it really is the right one, `SQSOLVE_BACKUPS_ADOPT: "true"` for one start |
| `SQS-S014` warning in `sqsolve-init`, critical "backups volume is not available" | The backups disk is not mounted (Docker left an empty folder in its place) | Mount it and `docker compose up -d`. If it is a new, empty disk, `SQSOLVE_BACKUPS_ADOPT: "true"` for one start. The libraries keep working meanwhile; no backups are written or deleted (retention and Delete answer `SQS-S001`) |
| `SQS-S003` | That backups volume belongs to another installation | Check that you mounted the right folder |
| `SQS-S011` or `SQS-S012` in `sqsolve-init` | The `db` folder is another installation's, or it is empty while sqsolve already has its catalog (the disk is not mounted) | Mount the right disk. If the cluster was lost on purpose and you will recreate the libraries from backups, `SQSOLVE_DB_ADOPT: "true"` for one start |
| `SQS-S019` in `sqsolve-init` | The host paths of the volumes are swapped (for example `db` and `backups` exchanged): a folder holds another volume of this installation | Fix the three paths in the compose file and bring it up again |
| `SQS-S013` in `sqsolve-init` | The `app` folder is empty while `db` and `backups` belong to an installation | Mount the right disk; see the recovery runbook before using `SQSOLVE_APP_ADOPT` |
| `SQS-S020`, event `postgres.cluster_changed` | PostgreSQL is a different cluster from the one sqsolve knows (the `db` volume changed); sqsolve holds the libraries and runs no jobs | Mount the right `db` folder. If the change is intended, set `SQSOLVE_PG_ACCEPT_SYSTEM_ID` on the `sqsolve` service to the identifier in the message and restart |
| `SQS-C085` in `sqsolve-init`, or `SQS-C010` at the start of `sqsolve` (also for `app/tls/panel.key`, or `SQS-C101` when uploading a panel certificate) | An ACL on the volume gives the secret files a wider access than their modes | Remove the ACL of the three folders (on TrueNAS, "Strip ACL" on each dataset) and start again; see [12-deployment.md](../12-deployment.md), "Permissions and ACLs" |
| Permission errors after changing user or copying folders | Owners do not match | Add `SQSOLVE_FIX_PERMS: "true"` to the `sqsolve-init` service, bring it up once and remove it |
| `SQS-C054` in `sqsolve-init`, or PostgreSQL restarts with `mkdir: cannot create directory '/var/lib/postgresql/18': Permission denied` or `data directory ... has invalid permissions` | The `db` folder uses NFSv4 ACLs and does not keep the permissions PostgreSQL demands | Create the `db` folder on a dataset with POSIX permissions (on TrueNAS, the Generic preset) |
| `port is already allocated` on 5432 | Another PostgreSQL on the host (Synology) | Publish `"LAN-IP:5432:5432"` |
| Resolve does not connect | Network, firewall, address or network rule | From the workstation, reach `IP:5432`; check the advertised address in Settings and the library's network rules; the `postgres` log says why it refused (`pg_hba.conf rejects connection for host ...`) |
| Refusals with a `172.x` IP in the `postgres` log | Your Docker rewrites the source IP | Network rules do not see the workstation's real IP: remove them or allow that network |
| The library does not activate | The name in Resolve was not the identifier, or the window expired | The panel shows the database that was created; reopen the window and create with the exact name |
| `SQS-R020` when replacing | Sessions on that library were still open after 10 minutes | Ask everyone to close the project in Resolve and replace again. "Close open sessions" does not wait, but read [Restore](#restore) first |
| Workstations cannot connect after a replacement or a revert; the library shows "Locked after restore" | The library stays locked after every replacement and revert until an administrator reopens it ([Restore](#restore)) | Once every workstation closed the projects of the library, or quit Resolve: Danger zone, "Reopen after the restore", tick the confirmation and "Reopen" |
| `SQS-R064` when reopening | The library is locked after a restore and the confirmation that every workstation closed its projects was missing (or maintenance was turned off the usual way); nothing changed | Make sure every workstation closed the projects, then use "Reopen after the restore" with the tick (API: `"projects_closed": true`) |
| `SQS-R066` when reopening | The library changed while it was being reopened (for example a newer restore locked it again); it stays locked | Open the library again and check which job locked it before reopening |
| `SQS-R063` when replacing or reverting | The library's roles could not be set `NOLOGIN` before the swap; nothing was swapped and the library keeps its access | Fix the cause the detail names (usually PostgreSQL) and run it again |
| `SQS-R054` when replacing or reverting | The databases were swapped but locking the library afterwards failed; the restored data is in place and the library stays closed | Fix the cause and restart sqsolve: the start completes the lock. Then reopen the library as above |
| `SQS-R067` when replacing or reverting, `SQS-L083` when deleting | The connection to PostgreSQL broke during a rename and sqsolve could not tell whether it took effect; nothing more was changed and the library stays closed | Once PostgreSQL answers again, restart sqsolve: the start completes or undoes the swap or the move to the trash. A completed swap leaves the library locked |
| `SQS-J005` when replacing or recreating | A job of that operation is already queued or running for that library with another backup or another choice of "Close open sessions" | Open the job named in the message from the Jobs page and wait for it to end, then start the operation again. A replacement that is waiting for open sessions goes on when they close and ends after 10 minutes if they do not |
| `SQS-B012` | No space on the backups disk | Free space or adjust retention |
| `SQS-B022` | No room on the database disk for a restored copy | Free space on the `db` volume (for example, purge the trash or an old previous version); a verification that hit it was only skipped |
| `SQS-B045`, or an event "could not be checked" | A disk error (an I/O error, a folder without permission, a stale mount) stopped the check of where a backup file is; until it works sqsolve does not read that backup or count it as verified, and retention leaves it alone | Fix the backups volume (mount, permissions, disk) and run Settings, Maintenance, "Check the catalog"; do not remove the row |
| `SQS-B070` | A verification could not run (the detail says why) | Nothing is wrong with the backup; fix the cause and verify again |
| `SQS-B071` / `SQS-B072` on import | The file was still being copied, or it is cut short or damaged | Wait for the copy to finish, or copy it again, and import it again |
| `SQS-B092` to `SQS-B095` when preparing an export from a backup | The backup could not be restored into the temporary database (B092), that database could not be created (B093), the preparation was cancelled or sqsolve stopped (B094), or the error was stored by an earlier version (B095) | Prepare the export again; an administrator finds the whole cause in the sqsolve log (`backup export: the preparation failed`) |
| `SQS-B073` on import | The archive could not be read (the import was cancelled or `pg_restore` could not run); the detail says why | Import it again; if it repeats, run `sqsolve doctor` |
| `SQS-B074` on import | The file in `_import/` changed while it was imported; nothing was imported and the file stays there | Wait until nothing writes to it and import it again |
| `SQS-L046` when purging, or a "purge waits" warning | The library user still owns another database the purge does not drop (for example, one created with the wrong name, or one marked invalid, which an interrupted `DROP DATABASE` left). Nothing was dropped: the library is still in the trash with its database, and the daily purge waits | Follow `docs/runbooks/blocked-purge.md`: check that database, drop it by hand (or give it another owner if you want to keep it), then purge again or wait for the next daily purge |
| `SQS-L081` when revoking a person | sqsolve could not list or close that person's open sessions (the detail says why); the revocation itself is done | The person cannot connect again. A session of that user still listed in the Activity tab keeps working until that workstation disconnects or you close it there ("Close"); maintenance with "Also close open sessions" closes it too |
| `SQS-P044` | sqsolve could not read its stored settings (the detail says why), so it did not rewrite `pg_hba.conf`: with the factory defaults it would turn "TLS only" off and open the maintenance database. The access rules in force stay as they were | Fix the cause (`SQS-C035` below), then use Settings, Maintenance, "Regenerate pg_hba.conf" or restart sqsolve |
| "The stored settings cannot be read" on the dashboard; `SQS-C035` on the Health page ("Stored settings") or in `sqsolve doctor` | sqsolve cannot read its stored settings: the detail is a SQLite error (disk, permissions, a damaged database) or a value that does not decode (damaged, or written by a newer version of sqsolve). Meanwhile it applies safe values: a second factor is required of administrators, the trash and previous states are kept for 3650 days, a library that becomes active gets a policy that keeps the most backups, and nothing in Settings, General can be saved | For a SQLite error, fix the `app` volume (`sqsolve doctor`, "SQLite" and "Application volume"). After going back from a newer version, run that version again. A damaged value is only replaced by putting back a copy of the catalog (a daily one in `backups/_system`, or the one taken before an upgrade), as the [upgrade runbook](../runbooks/upgrade.md) does for a rollback; changes since that copy are lost. The problem clears at the first read that works. Then review what was done meanwhile: a library moved to the trash keeps its purge date 3650 days ahead ("Purge now" removes it sooner), and a library that became active keeps the policy it got (Schedule tab) |
| `SQS-C036` when saving Settings, General or in the setup wizard | The stored settings cannot be read (`SQS-C035`): saving would replace them with the factory values. Nothing was saved | Fix the cause of `SQS-C035` and save again |
| `SQS-C037` when removing a second factor | The stored settings cannot be read, so the second factor counts as required for administrators | Fix the cause of `SQS-C035`; for a lost second factor, `sqsolve admin disable-totp <user>` |
| `SQS-L082` when putting a library in maintenance | Some open sessions could not be listed or closed (the detail says why); the library is in maintenance | Close the sessions that are left from the Activity tab |
| `SQS-L056` when deleting | sqsolve could not record the deletion in its catalog (for example, no space left on the `app` volume) | Fix the cause. If the message says the database is kept under a trash name, restart sqsolve: the start records the move and the library appears in the trash. Otherwise nothing changed: delete it again |
| `SQS-L058` when recovering from the trash | The recovery stopped after it started moving the database back (the detail says why) | Fix the cause and restart sqsolve: the start finishes the recovery, or leaves the library in the trash if its database was not moved, and you can recover it again |
| `SQS-A003` | Too many login attempts | Wait the time shown |
| `SQS-A004` | Ten wrong passwords in a row: the account is locked for 15 minutes | Wait 15 minutes, or `sqsolve admin unlock <user>` from the container console. Open panels and API tokens keep working meanwhile |
| `SQS-A050` | The server is checking too many passwords at once (a burst of sign ins) | Try again in a few seconds |
| Every page sends you to "Enable second factor" | "Second factor required for administrators" is on, or the stored settings cannot be read (the page says so), and your account has none | Enable it there; the API answers `SQS-A051` to that session until you do |
| `SQS-A040` when removing a second factor | It is required for administrators on this installation | Turn the option off first, or use `sqsolve admin disable-totp <user>` for a lost one |
| Lost second factor | | `sqsolve admin disable-totp <user>` |
| The panel says "PostgreSQL not responding" | The `postgres` container is stopped or restarting | `docker compose ps` and `docker compose logs postgres`; sqsolve reconnects on its own |
| An error ends in "the connection to PostgreSQL failed (the cause is in the sqsolve log)" | sqsolve could not connect to PostgreSQL; only an administrator sees the driver's text in the panel | An administrator reads it on the Health page or in `docker compose logs sqsolve` |

If you need help, Settings, Maintenance has a diagnostic bundle without secrets.
