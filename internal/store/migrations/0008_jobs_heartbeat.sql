-- SPDX-License-Identifier: AGPL-3.0-only
-- The server writes the time of a running job's heartbeat when it starts the job and every few
-- seconds while it runs it (ADR 0032). A console process, which runs no jobs, counts a running
-- job as held for jobs.Unique only while its heartbeat is recent, so `sqsolve restore --replace`
-- joins the replacement the server is running instead of queueing a second one. Empty for jobs
-- of earlier versions and for the jobs that have not started.
ALTER TABLE jobs ADD COLUMN heartbeat_at TEXT NOT NULL DEFAULT '';
