# Runbook: a purge that waits (`SQS-L046`)

When: a `library.purge_blocked` warning ("The purge of "<name>" waits: its role <role> still owns
..."), the notice "The purge waits" on the page of a library in the trash, a purge that stops
with `SQS-L046`, or the line `Not purging <identifier> yet` in the log of the daily "Purge
expired" job.

What it means: the purge of a library in the trash drops its trash database, its previous state
and its orphan previous states (each one only with a verified backup of that database), and then
its PostgreSQL roles. A role that still owns any other database cannot be dropped, and sqsolve
does not drop a database the purge did not plan to drop (`docs/07-libraries-and-postgresql.md`
§10, `docs/11-backups-and-automation.md` §7.8). Two kinds of database stop it:

- one created by hand, or with the wrong name during the initialization window;
- a previous state (`<identifier>__prev_<yyyymmddhhmm>`) that an interrupted `DROP DATABASE`
  left **invalid**. PostgreSQL marks such a database invalid (`datconnlimit = -2`): it can no
  longer be opened, backed up or renamed, only dropped, and its data can only come back from a
  backup taken before.

While one of them exists the daily purge (04:20) is not queued, so no job fails and no audit
entry is written every day; the warning is sent once, and again only if the list changes. The
library stays in the trash with its backups, and "Recover" still works while its trash database
is there. An invalid trash database that the library itself names is not on the list: the purge
drops it, after it checks the verified final backup.

1. Read the names in the warning (Activity > Events, `data.databases`, and `data.invalid` for the
   invalid ones) or on the library page. The Health page lists every database of the server with
   its owner; an invalid one has the badge "Invalid: an interrupted DROP left it; drop it".
2. Open a console as the PostgreSQL superuser. It asks for the superuser password, which is in
   the file `db/sqsolve/superuser_password` on the host:

   ```
   docker compose exec postgres psql -U postgres -d postgres
   ```

3. List the databases of the library role and confirm which are invalid:

   ```sql
   SELECT d.datname, d.datconnlimit = -2 AS invalid, d.datallowconn
   FROM pg_database d JOIN pg_roles r ON r.oid = d.datdba
   WHERE r.rolname = '<role>'
   ORDER BY 1;
   ```

   Expected: the trash database of the library (`<identifier>__trash_<stamp>`, which the purge
   drops itself) and the names of the warning, with `invalid` = `t` for the invalid ones.
4. An invalid previous state: find the backup that covers it before you drop it. sqsolve takes a
   verified backup of every previous state right after the swap that creates it. In the library's
   Backups tab, look for a verified backup of type "Before restore" taken at the time in the name
   (UTC) and open it: its "Database" line must be exactly that name. The log of the restore or
   revert job that created it also says `Backed up the previous state <name>`, and the log of a
   job that later backed it up before deleting it says `Backed up <name> before deleting it`.
   With that backup, drop the database:

   ```sql
   DROP DATABASE "<identifier>__prev_<yyyymmddhhmm>";
   ```

   Without such a backup, the data of that previous state is already lost: PostgreSQL can neither
   open nor back up an invalid database, so dropping it removes nothing more. Write that down
   before you drop it.
5. Any other database: an invalid one can only be dropped, as in step 4. For a valid one, find
   out what it holds before anything else. To keep it, give it another owner, and the purge no
   longer counts it:

   ```sql
   ALTER DATABASE "<name>" OWNER TO postgres;
   ```

   To discard it, keep a copy first if it may hold anything of value. A database closed to
   connections must be opened for the copy (`ALTER DATABASE "<name>" ALLOW_CONNECTIONS true;`),
   then, from the host (`pg_dump` asks for the same password):

   ```
   docker compose exec postgres pg_dump -U postgres -Fc -d "<name>" -f /tmp/<name>.dump
   docker compose cp postgres:/tmp/<name>.dump ./<name>.dump
   ```

   and drop it with `DROP DATABASE "<name>";`.
6. Run the query of step 3 again. Expected: only the trash database of the library, or no row
   when the library had none.
7. Purge from the library page ("Purge now", typing the identifier) or wait for the next daily
   pass. Expected: a `library.purged` event and no new `library.purge_blocked` warning. The audit
   log keeps the purge (`library.purge`) and its result; your own `DROP DATABASE` and
   `ALTER DATABASE` statements are not in it, so record them in your notes.

sqsolve does not do steps 4 and 5 itself: an invalid database cannot be backed up, so dropping it
cannot follow the rule that a database goes only with a verified backup of its own, and a
database it did not create is the administrator's decision.
