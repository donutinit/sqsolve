# 19. Risks

Probability (P) and impact (I): H high, M medium, L low. Reviewed with each release; this review
is for 1.3.0 (2026-12-17).

## 1. Technical and compatibility

| ID | Risk | P | I | Mitigation | Early signal |
|---|---|---|---|---|---|
| T-01 | Resolve changes its behaviour with PostgreSQL in a new version | M | H | Black box (ADR 0007); compatibility script within 14 days; upgrade window; `pre_upgrade` backups | Release notes that mention Project Server or libraries |
| T-02 | Resolve requires superuser or being the database owner | M | M | Strategy E1, confirmed in PoC-01 with 21.1.1 (owner = library role, renames with superuser over the socket) | PoC-01 |
| T-03 | Resolve 20.3.x fails with PostgreSQL 18 | M | M | None in place: sqsolve ships PostgreSQL 18 only and 20.3.x has not been tested (PoC-02 not run for it) | PoC-02 |
| T-04 | The `.resolvedbkey` format is closed or changes | H | L | sqsolve does not generate access keys; the panel gives the connection values to type in Resolve | PoC-05 |
| T-05 | With a project left open, Resolve reconnects after a replace or revert and saves its pending changes into the restored library | M | H | Seen in PoC-09 and on screen in the 1.2.2 acceptance. Since 1.3.0 (ADR 0031) the roles of the library are `NOLOGIN` from the lock of the swap on and the library stays locked after the replace or revert until an administrator reopens it, confirming that every workstation closed its projects or quit Resolve; the lock survives restarts and failures. The confirmation is the administrator's word: a workstation that keeps the project open through the reopening can still save its old edits, so the replace and revert pages still ask to close the project on every workstation first; "as new" mode by default. In the 1.3.0 acceptance (Resolve Studio 21.2.2, macOS and Linux) the lock refused every save during the lock, and a workstation that kept its project open without saving wrote its old edits after a reopening confirmed without asking it | PoC-09, `acceptance/1.2.2.md`, `acceptance/1.3.0.md` |
| T-06 | Libraries restored from the same backup get mixed up in Resolve (repeated internal identifiers) | L | M | The 21.2.2 run checked that a project added to the copy stayed out of the original | PoC-04 |
| T-07 | `pg_dump` blocks Resolve during schema changes | L | M | `--lock-wait-timeout`; scheduling outside working hours. The measurement of PoC-10 was not run | `log_lock_waits` |
| T-08 | Docker hides the source IP and network rules are useless | M | M | PoC-08: on the LAN the workstation's IP is visible with Docker on TrueNAS; through TrueNAS's Tailscale app every connection arrives from the container's address (README, "Network rules"). Other VPNs untested | PoC-08 |
| T-09 | A logic error in retention deletes needed backups | L | H | Pure function with property tests; `min_verified`; preview; two-phase deletion; pinning | Tests |
| T-10 | Power outage in the middle of the swap | L | H | Step journal and recovery table (11 §7.3); fault injection tests | Fault tests |
| T-11 | Full disk on `pgdata` stops PostgreSQL | M | H | Alerts at 80 % and 90 %; every restore, test restore (L2), recreation and export checks the free space first and refuses without it | Space indicator |
| T-12 | SQLite corruption | L | M | WAL, daily copies in `backups/_system`, catalog rebuild from manifests | Daily `PRAGMA integrity_check` |
| T-13 | Collation changes with a new image | L | H | `builtin` provider (PoC-01 step 7) and collation version indicator | Collation indicator |
| T-14 | Collaboration fails because of the workstations' network and the server gets the blame | H | L | Editors guide with ports. PoC-07 tested SSH forwards only and there is no `sqsolve-check` tool (`20-roadmap.md`) | User reports |
| T-15 | Change in the official PostgreSQL image (paths, entrypoint), or an installation that stays on an old PostgreSQL minor because its copy of the compose file pins the digest | L | M | Pinned digest; Dependabot opens a weekly pull request for each new `postgres:18.x-trixie` (7-day cooldown) and the full CI, including the smoke test with the reference compose, runs on it; `make pg-image-check` keeps the `Dockerfile` and `deploy/compose.yaml` equal; the release notes give the new `image:` line and the user guide says to apply it | Dependabot pull request |
| T-16 | A new version of Resolve changes the `.drp` or `.drx` format and the export produces files that import badly | M | M | Off by default; schema contract that turns it off by itself (`SQS-E001`); `SQS-E004` guards; per-version verification kit (`22` §6); "no guarantee" notice | New unregistered fingerprint |

The [21.2.2 run](acceptance/resolve-21.2.2.md) also found two risks for editors.
During maintenance a successful save call can be followed by missing changes. Close projects
first, even when leaving sessions connected. Resolve's Restore may ignore ownership errors
and report success. Restore copies with sqsolve.

## 2. Security

| ID | Risk | P | I | Mitigation |
|---|---|---|---|---|
| S-01 | Someone exposes 5432 to the Internet | M | H | Documentation, strong passwords and SCRAM, network rules. The panel does not warn when the advertised address is public |
| S-02 | SQL or command injection in sqsolve | L | H | Controls T-06 and T-07 of `08-security.md`; role without superuser; fuzzing |
| S-03 | Loss of the master key | M | M | Mandatory recovery kit; the libraries remain safe; documented credential rotation |
| S-04 | Supply chain of Go or of the base image | L | H | Closed dependency list, 7-day wait (also Dependabot's cooldown; a Go module or a base image that fixes a vulnerability may be taken sooner, `17-ci-cd-and-releases.md` §7), `govulncheck` on the source and on the binary inside the image, pinned digest, SBOM, signatures; images are published only after CI passes |
| S-05 | A compromised workstation leaks a library password | M | M | Per-person credentials that are revoked one by one, rotation of the library password, network rules. Per-person credentials have not been tested with Resolve (PoC-01 step 5) |

## 3. Legal

| ID | Risk | P | I | Mitigation |
|---|---|---|---|---|
| J-01 | Improper use of Blackmagic trademarks | L | M | Own name; descriptive use; independence notice (18 §4) |
| J-02 | Publicly describing the `.resolvedbkey` format | L | M | Only observation of files generated by the user; legal consultation before publishing anything about it; no distribution of Blackmagic files |
| J-03 | Unintentionally distributing the Resolve schema (fixtures, templates, PoC logs) | L | M | Synthetic fixtures; templates local only; PoC logs outside the repo; review in PR |
| J-04 | Confusion with Studio Server | L | L | No copying of text or design; own documentation |
| J-05 | License incompatibility of dependencies | L | M | License review of the SBOM in CI |

## 4. Operational and project

| ID | Risk | P | I | Mitigation |
|---|---|---|---|---|
| O-01 | A single maintainer | H | M | Complete documentation, simple stack, ADRs, instructions for agents in `AGENTS.md` |
| O-02 | Limited access to hardware and licenses to test Resolve | M | M | PoCs concentrated in sessions; short compatibility script; community reports in a fixed format |
| O-03 | Growing scope (media modules, desktop clients) | M | M | Scope in `03-product.md`; everything new goes through ADR and roadmap |
| O-04 | Users who do not test their restores | H | H | Weekly test restore (L2) of the latest verified backup of each library (`system.verify_all`, Sundays at 05:00). There is no reminder of the L3 drill |
| O-05 | The administrator uses the `latest` tag and receives a major version without reading the notes | M | M | The documentation uses version tags. sqsolve does not ask for confirmation before a new major version migrates SQLite |

## 5. Known issues

Behavior of 1.3.0 that is known to be wrong or weaker than it should be. None of them affects the
safety of backups, restores or recovery. Other documents cite them by ID.

| ID | Behavior in 1.3.0 | Effect |
|---|---|---|
| K-21 | The error and the log of a backup, import, verification or restore job can carry the output of `pg_dump` or `pg_restore` (database and role names, the socket path), and every role can read job pages and `GET /api/v1/jobs/{id}/logs` (`08-security.md` §5). The export from a backup stores a short coded error since 1.3.0 (`SQS-B092` to `SQS-B095`) | Internal names can be shown to a viewer; no secret is |
| K-22 | When reconciliation at a start adopts the database of a `missing` library that is on the server again, it records the library `active` before the rewrite of `pg_hba.conf` at the end of that start (creation, restore as new, recreate, recovery from the trash and the initialization window wait for the lines since 1.3.0) | A workstation that connects in that moment of the start is refused once |
| K-23 | A stored settings value that does not decode can only be replaced by putting back a copy of the catalog (the daily `_system` copy or the one taken before an upgrade); the dates and policies recorded while the settings could not be read (3650 days, the largest retention) stay after the read works again (`08-security.md` §4) | Later catalog changes are lost with the copy; a library trashed, replaced or activated meanwhile keeps the longer dates until an administrator changes them |
