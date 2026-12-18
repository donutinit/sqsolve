// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"database/sql"
	"errors"

	"modernc.org/sqlite"
)

// ErrCatalog is what errors.Is finds in a read of the catalog that failed
// for a reason other than a missing row (ReadError). It only marks the
// error, whose text stays the cause's.
var ErrCatalog = errors.New("the catalog could not be read")

type readError struct{ err error }

func (e *readError) Error() string   { return e.err.Error() }
func (e *readError) Unwrap() []error { return []error{e.err, ErrCatalog} }

// ReadError marks err, the error of a read of the catalog, as a failure of
// the catalog (Failed). Its text is unchanged and errors.Is and errors.As
// still find the cause. nil, sql.ErrNoRows and an error already marked come
// back as they are.
func ReadError(err error) error {
	if err == nil || errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrCatalog) {
		return err
	}
	return &readError{err}
}

// Failed reports whether err is a failure of the catalog itself, a failure
// of sqsolve and not a refusal of a request (docs 10 §1): a read marked by
// ReadError (a row that cannot be scanned included), or an error of SQLite
// on any statement, a read or a write.
func Failed(err error) bool {
	var se *sqlite.Error
	return errors.Is(err, ErrCatalog) || errors.As(err, &se)
}
