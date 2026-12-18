# ADR 0030. Close Resolve projects before maintenance

**Status** Proposed (2026-12-17). Clarifies the operator guidance in ADR 0024.

**Context.** The [21.2.2 run](../acceptance/resolve-21.2.2.md) showed that a project can
need new connections to finish saving. Two edits were absent on reopening despite successful
save calls while the library was in maintenance.

**Decision proposed.** Keep the role and database rules of ADR 0024. Ask operators to have
all editors save and close their projects before enabling maintenance, including when existing
sessions will stay connected. Reopen the library before editors reconnect.

**Alternative.** Waiting a fixed time after saving has no established safety guarantee.
A count of open sessions cannot establish whether a workstation has pending changes.

**Consequences.** The panel warns the operator and, with JavaScript enabled, asks for
confirmation before enabling maintenance. It cannot verify that editors closed every
project. The API and database rules stay the same. Backups and restores still work.
