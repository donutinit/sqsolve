// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"modernc.org/sqlite"
)

// Failed tells a failure of the catalog from everything else (docs 10 §1,
// K-15): a read marked by ReadError, whatever its cause, and any error of
// SQLite, a read or a write; never a missing row, an error of sqsolve's own
// rules or nil.
func TestFailedTellsCatalogFailures(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "s.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	noTable := db.QueryRowContext(ctx, `SELECT count(*) FROM gone`).Scan(&n)
	_, write := db.ExecContext(ctx, `INSERT INTO gone VALUES (1)`)
	var id int
	if _, err := db.ExecContext(ctx, `CREATE TABLE t (v TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES ('garbled')`); err != nil {
		t.Fatal(err)
	}
	scan := db.QueryRowContext(ctx, `SELECT v FROM t`).Scan(&id)
	noRow := db.QueryRowContext(ctx, `SELECT 1 FROM t WHERE v = 'none'`).Scan(&id)
	refusal := errors.New("SQS-L015 cannot change maintenance in state Active")

	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"missing table", noTable, true},
		{"failed write", write, true},
		{"wrapped SQLite error", fmt.Errorf("SQS-L056 the library could not be recorded in the trash: %w", write), true},
		{"row that cannot be scanned, unmarked", scan, false},
		{"row that cannot be scanned, marked", ReadError(scan), true},
		{"marked and wrapped", fmt.Errorf("context: %w", ReadError(scan)), true},
		{"missing row", noRow, false},
		{"missing row, marked", ReadError(noRow), false},
		{"refusal", refusal, false},
		{"nil", nil, false},
	} {
		if got := Failed(c.err); got != c.want {
			t.Errorf("%s: Failed(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}

	// The mark changes neither the text nor what errors.Is and errors.As find.
	if noTable == nil || scan == nil {
		t.Fatalf("no errors to mark: %v %v", noTable, scan)
	}
	m := ReadError(noTable)
	var se *sqlite.Error
	if m.Error() != noTable.Error() || !errors.Is(m, ErrCatalog) || !errors.Is(m, noTable) || !errors.As(m, &se) {
		t.Fatalf("marked %q: %v", m, se)
	}
	if ReadError(m) != m || ReadError(nil) != nil || ReadError(noRow) != noRow || !errors.Is(ReadError(noRow), sql.ErrNoRows) {
		t.Fatal("ReadError marks an error twice, or marks nil or a missing row")
	}
}
