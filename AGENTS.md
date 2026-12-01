# sqsolve

Work only on requested changes. Read the affected [documentation](docs/README.md) and [ADRs](docs/adr/README.md) first. If a decision no longer holds, propose a new ADR instead of changing it silently.

## Data and process safety

- Resolve tables are a black box. Only the catalog queries and counts in [the PostgreSQL guide](docs/07-libraries-and-postgresql.md) and the bounded export read in `internal/drp` (ADR 0019) are allowed. Do not extend that read without a new ADR.
- Treat Resolve behavior as unverified unless the [PoCs](docs/02-proofs-of-concept.md) or [acceptance records](docs/README.md) cover it. Go or PostgreSQL tests alone do not validate Resolve behavior.
- No destructive operation without a prior backup, confirmation and an audit entry. Write important files via `internal/fsx`: `.partial`, `fsync`, rename, then directory `fsync`.
- Parameterize SQL. Validate identifiers with the approved regex and quote them with `pgx.Identifier.Sanitize`; never concatenate raw user text into SQL.
- In shipped code, launch processes only via `internal/execx` with `exec.CommandContext` and an argument array. No `sh -c`. Use a temporary `PGPASSFILE` for passwords. Cancel only children launched by the same job; never use `pkill` or signal unrelated PIDs.
- Keep secrets out of logs, arguments and long-lived environment variables. Redact secret fields in `slog`. Reveal secrets in the panel or API only with the required permission and an audit entry (ADR 0021).

## Code and verification

- Use stable Go with `CGO_ENABLED=0` and packages under `internal/`. Use `net/http`, `html/template`, `log/slog`, standard forms and our own `app.js`. No web frameworks, third-party JS or Node. New dependencies require approval and an ADR.
- Use English for code, docs, UI, errors, logs and commits. For UI changes follow the [UI checklist](docs/ui/checklist.md) and update its counts.
- Follow [Contributing](CONTRIBUTING.md): run `make check` and the affected PostgreSQL integration tests (`make test-integration`), cover new behavior and expected error codes and messages, and update the affected docs.
- Review [known issues](docs/19-risks.md#5-known-issues) and the [roadmap](docs/20-roadmap.md); remove only the entries the change actually resolves.
- Commit or push only on request, with a short one-line English message and no trailers. Only the owner changes repository or GHCR package visibility. See [release rules](docs/17-ci-cd-and-releases.md).
