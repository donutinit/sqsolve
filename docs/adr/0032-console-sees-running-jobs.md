# ADR 0032. A console process sees the jobs the server runs through a heartbeat

**Status:** Accepted (2026-12-18), Diego's decision. Proposed on 2026-12-17. Replaces point 5 of
ADR 0029; the definition of `jobs.Unique` (ADR 0028) does not change.

**Context.** Known issue K-03: a console process (`sqsolve restore --replace`, `sqsolve
backup`) runs no jobs, so it counted only queued jobs as holding a unique identity. A
replacement asked from the console while the server already ran the same replacement queued a
second job, which ran a second backup and a second swap on the result of the first. Counting
every `running` row instead would let a row left `running` by a server that stopped hold the
identity until the next start (ADR 0029, alternatives).

**Decision.**

1. The process that runs jobs writes a heartbeat on every job it runs (`jobs.heartbeat_at`,
   migration 0008): when the job starts and every 10 seconds while it runs.
2. In a process that runs no jobs, a `running` job holds its unique identity while its heartbeat
   is fresh (less than 45 seconds old). The same request joins it, different parameters get
   `SQS-J005`, exactly as for a queued job. A running job whose heartbeat stopped (the server
   stopped or was cut) holds nothing; the next start marks it interrupted as before.
3. The server keeps its own rule: it knows which jobs it runs and does not read heartbeats.
4. `sqsolve restore --replace` says when it joined a job that was already queued or running
   ("this request joined it and queued nothing") and follows it with `--wait`.

**Alternatives.** Ask the server through its API from the console: the console works without
the server and without a token. A lock file: a second mechanism beside the catalog, and one
more file to clean after a cut. A longer staleness window: a cut server would block a console
request for longer; a shorter one: a busy server could miss a beat under load.

**Consequences.** One more write every 10 seconds per running job in SQLite. A console request
made in the first 45 seconds after the server was cut joins the interrupted job instead of
queuing a new one; the next start of the server marks that job interrupted and it can be asked
again. A version before 1.3.0 refuses a catalog with migration 0008 (`SQS-X012`), so going back
needs the copy of the catalog taken before the upgrade (`docs/runbooks/upgrade.md`). The tests are
`TestConsoleSeesTheJobTheServerRuns` (jobs), `TestRestoreNote` (CLI) and `TestConsoleReplaceJoinsTheJobTheServerRuns`
(core, with PostgreSQL: a console process with its own connection to the catalog joins the
replacement the server is running).
