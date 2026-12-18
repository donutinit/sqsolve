# Resolve Studio 21.2.2 build 9 on macOS and Linux

2026-12-17. Partial compatibility run against sqsolve at `d0944fe` (same application as
1.2.5), PostgreSQL 18.7 built locally, macOS 26.3 arm64 and Fedora Linux 45 x86_64. Both
Resolve instances reported `21.2.2.9`. All projects used generated media. The temporary server
used sqsolve's initialization, panel and jobs on Linux. PostgreSQL listened on loopback.
The Mac reached it through SSH. No production library was used for the tests.

**Operator guidance.** Save and close every project before maintenance, replace or revert.
Use sqsolve's "Restore as new" for a copy. A positive return from Resolve's save API or a
success dialog from its Restore did not establish that the operation finished without errors.

See the [release note review](../compat/21.2.2.md) for the vendor summary.

## Maintenance with a project open (PoC-09 step 4)

Linux opened "Clone marker" in `sqclone`. In the panel, enable maintenance without "Also
close open sessions". Add a timeline marker, call `SaveProject`, then `CloseProject`.
PostgreSQL rejected new connections with `role "sqclone" is not permitted to log in`.
The panel could still back up the library and run an L2 test restore.

| Marker frame | Conditions | Result after reopening in Resolve |
|---|---|---|
| 16 | Maintenance, immediate close, then switch back to the library while still in maintenance | Save and close returned true. Resolve logged connection failures and exited with SIGSEGV during the switch. After reopening the library and restarting Resolve the marker was absent |
| 32 | Normal access, immediate close | Present |
| 40 | Maintenance, wait one second between save and close, reopen access before switching back | Present |
| 48 | Maintenance, immediate close, reopen access before switching back | Save and close returned true. Resolve showed "Critical Error Saving Project". "Export Changes & Reload" led to "Unable to Export Project". After restarting Resolve only 32 and 40 remained |
| 56 | Normal access, immediate close | 32, 40 and 56 present |

These observations do not establish the cause of the crash or a safe delay. An open PostgreSQL
session does not guarantee that Resolve can finish saving with new logins blocked. The
read-only database experiment remains open. See [proposed ADR 0030](../adr/0030-maintenance-saves.md).

## Creation, access and collaboration (PoC-01, 06 and 07)

- The Mac used Project Manager, Network, Create during the initialization window for
  `sqdec17`. Resolve first connected to `postgres`. sqsolve activated the library and took its
  first backup. Linux used Connect with a per-person credential. Both workstations negotiated
  SCRAM and TLS 1.3 with the generated certificate. Both made new connections after enabling
  "TLS only". The Activity tab showed two distinct Resolve application names. Both clients
  appeared on loopback, so this run cannot validate IP-based rules.
- Each workstation created a project, imported a three-second ProRes clip, made a 72-frame
  timeline and saved it. The other workstation opened it by name, including accents.
  The list returned by the Mac scripting API initially omitted the Linux project. Loading it
  by name worked. Ownership of newly created schema objects was not checked.
- The Mac enabled Multiple User Collaboration on "Two seats". Resolve logged TCP listeners
  on 50059 (Mac) and 50060 (Linux) and a handshake acknowledgement. Separate SSH forwards
  carried these ports between workstations. Linux could see the Mac's selected bin, but adding
  a subfolder failed with "Items are locked by other machine". After the Mac selected the root,
  Linux added the subfolder and the Mac saw it after refreshing. Both sides sent and received
  an Edit Suite Chat message and saw the other editor's timeline marker.
- Still open are direct LAN and VPN tests, packet capture and blocked-port behavior, exclusive
  timeline editing, the free edition, Windows and an unaided first-time operator.

## Backup and restore (PoC-04)

1. sqsolve backed up the two projects, passed L2 and restored them as `sqclone`. Linux opened
   the copy and imported "Clone marker" only there. The original listed "Two seats" and
   neither library listed the other's extra project.
2. With projects closed, replace in `sqclone` from its baseline backup
   `01MA34ZSS3YFEK7S2VKHN1P672` removed "Clone marker" from the list. Linux opened "Linux
   edit". Revert brought "Clone marker" back and Linux opened its timeline. Each operation
   followed an L2-verified safety backup. The audit export contained `accepted` and `ok` for
   both `restore.replace` and `restore.revert`.
3. The Mac's Back Up produced a custom 1.16-0 gzip archive (bundled pg_dump 18.4).
   sqsolve imported it, verified it at L2 and restored it as `sqfrommac`. Linux opened
   "Two seats" with markers at frames 12 and 24. On Linux, Back Up failed without
   `/usr/bin/pg_dump`. Supplying PostgreSQL 18.7 at that path in a temporary mount namespace
   produced another custom 1.16-0 gzip archive.
4. The Mac's Restore used a sqsolve gzip backup (copied with a
   `.resolve.backup` suffix) and a separate custom zstd dump from pg_dump 18.7. Each target
   had a fresh role and initialization window. Both reported "Restore Successful". Each
   pg_restore logged 150 ignored errors assigning ownership to the source role. Both
   libraries opened. The gzip copy matched the source manifest's schema and row counts.
   The zstd copy opened "Café Mac" with 27 markers. This does not prove lossless exchange.
   Do not grant extra privileges to suppress these errors.

## Hot backup and experimental export

- One small-library sample only (PoC-10). Each workstation added and saved 27 markers in a
  different project during overlapping editing sessions. Both had save calls overlapping the
  backup. All 54 markers were present on reopening the live projects. The manifest of
  `01MA3583Z2G5ZM1K6X08SQ1B4C` reports 24,303,295 database bytes, 648,136 archive bytes and
  177 ms from start to finish. L2 passed. No large-library or lock-wait measurements.
- The fingerprint matched the 21.1.1 entry. TestCorpus exported both original projects from
  the copy. Linux imported the generated "Árbol Linux" as "Clone marker" with its 72-frame
  timeline. The native project XML declared `21.2.2.0009`, the generated file
  `21.1.1.0010`. Both declared project version 17. The canonical comparison and grade
  import remain open. Keep the registry unchanged.
- This run did not exercise an upgrade from older Resolve versions, Project Server keys,
  other PostgreSQL majors, the two-hour retention exercise or a complete release acceptance.
  At the time of the Resolve tests, the reference Compose pinned PostgreSQL 18.6.

## Local release checks

The real Resolve tests preceded the two wording changes. After rebuilding the binary with
Go 1.27.5 and CGO disabled, the lab restarted on the same volumes. Both panel pages returned
HTTP 200 with the new warnings. The audit entries remained available and the server repeated
L2 verification of the last clone backup successfully.

The local PostgreSQL 18.7 build was mounted at `/usr/pgsql-18` for the Go suites. With only
`SQSOLVE_TEST_PG_BIN` pointing to a temporary path, `TestBinDirPrefersTheEnvironment` failed
when it replaced that variable and looked for an installation at a standard path. The test
and its fallback behavior were left unchanged.

### Patch 1.2.6

These checks used synthetic data on Linux, separately from the Resolve session above.

- Go 1.27.5 passed `make check` and `make test-integration` across 23 packages, all six
  fuzz targets at 10 seconds each, `make tidy-check` and `make pg-image-check`. The
  failure scenarios passed 68 of 68. The nightly fuzz runs for December 11 through 17
  passed on the original commit.
- The first Docker build used Go 1.27.4. govulncheck reported six reachable standard library
  vulnerabilities in the extracted binary. After updating the builder to 1.27.5, it found
  none reachable in the source or in the binaries extracted from the linux/amd64 and
  linux/arm64 images. Only linux/amd64 was run.
- Rootless Docker ran the Compose walkthrough with PostgreSQL 18.7 as UID/GID 1000 and
  568. Both passed all 17 checks, including L2 verification, restore as a copy, restart and
  session persistence. The ports were bound to loopback. This did not test a NAS deployment.
- In headless Chrome, cancelling the maintenance prompt left the library active. Accepting
  switched it to maintenance. Reopening returned it to active without a prompt.
- A separate run as UID/GID 568 started from a local build of tag `v1.2.5` with PostgreSQL
  18.6. After the verified backup and test restore, the same volumes were used with the
  candidate and PostgreSQL 18.7, then with 1.2.5 and PostgreSQL 18.7. All 500 synthetic rows
  and the panel session survived both transitions. The doctor checks and a new backup
  succeeded after each transition.

GitHub CI, signature and SBOM verification are separate from this local run.
