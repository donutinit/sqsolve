// SPDX-License-Identifier: AGPL-3.0-only

package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/donutinit/sqsolve/internal/audit"
	"github.com/donutinit/sqsolve/internal/drp"
	"github.com/donutinit/sqsolve/internal/store"
)

// Errors of the experimental export (ADR 0019, docs 22 §8).
var (
	ErrExportsDisabled   = errors.New("SQS-E002 experimental export is disabled; an administrator can enable it in Settings")
	ErrExportUnavailable = errors.New("SQS-E005 the library is not available for export")
)

// OpenExport opens a read-only export session on a library. The caller must
// Close it. It fails when the feature is off, the library is not live or its
// schema is not the one the exporter knows.
func (s *Service) OpenExport(ctx context.Context, l *Library) (*drp.Session, error) {
	if !s.Settings(ctx).ExperimentalExports {
		return nil, ErrExportsDisabled
	}
	if l.State != StateActive && l.State != StateMaintenance {
		return nil, fmt.Errorf("%w: it is in state %s", ErrExportUnavailable, l.State.Label())
	}
	conn, err := s.PG.ConnectDB(ctx, l.DBName)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrExportUnavailable, err)
	}
	// drp.Open owns conn from here on, also when it fails.
	return drp.Open(ctx, conn)
}

// AuditExport records a download in the audit log. The download is not
// served when it returns an error (audit.ErrUnavailable).
func (s *Service) AuditExport(ctx context.Context, by audit.Actor, l *Library, sess *drp.Session, kind, id string, info *drp.ExportInfo) error {
	return s.Audit.Require(ctx, by, "library.export", "library", l.ID, audit.OK, map[string]any{
		"kind": kind, "id": id, "name": info.Name, "files": info.Files, "bytes": info.Bytes,
		"fingerprint": sess.Fingerprint, "verified": sess.KnownOK, "notes": info.Notes,
	})
}

// ExportStatus maps an export error to an HTTP status: 500 for a failure of
// the catalog (store.Failed), which is no refusal.
func ExportStatus(err error) int {
	switch {
	case errors.Is(err, ErrExportsDisabled), errors.Is(err, ErrExportNotReady):
		return 409
	case errors.Is(err, drp.ErrNotFound):
		return 404
	case errors.Is(err, ErrExportUnavailable), errors.Is(err, audit.ErrUnavailable):
		return 503
	case store.Failed(err):
		return 500
	}
	return 422
}

// ExportError returns the error a reader of the experimental export gets for
// err. A failed connection to PostgreSQL names the socket path, the
// sqsolve_admin role and the database: the whole text goes to the process
// log, and only a reader with the diagnostics permission (full) gets it;
// everyone else gets the message up to the driver's text (pg.Public, docs 08
// §5). Any other error comes back unchanged and is not logged. where is the
// request path. Take the HTTP status from err (ExportStatus), not from the
// result: the result of a hidden error no longer wraps the sentinels.
func (s *Service) ExportError(err error, where string, full bool) error {
	return s.ReaderError(err, "export", full, "path", where)
}
