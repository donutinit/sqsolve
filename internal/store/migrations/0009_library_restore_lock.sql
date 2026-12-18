-- SPDX-License-Identifier: AGPL-3.0-only
-- A library whose database a restore by replacing or a revert swapped stays in maintenance, with
-- its roles NOLOGIN, until an administrator reopens it and confirms that every workstation closed
-- its projects (ADR 0031): a Resolve that still had a project open cannot reconnect and save its
-- old changes into the restored data. The columns name the job that locked it, its type and when.
-- Empty for libraries that are not locked.
ALTER TABLE libraries ADD COLUMN restore_lock_job TEXT NOT NULL DEFAULT '';
ALTER TABLE libraries ADD COLUMN restore_lock_type TEXT NOT NULL DEFAULT '';
ALTER TABLE libraries ADD COLUMN restore_lock_at TEXT NOT NULL DEFAULT '';
