package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestInTxWaitsForAnotherWriter: a transaction that reads and then writes has
// to survive another process writing in between. That is most of Ark's
// mutations (allocating a task number reads first) against anything that
// syncs on its own, such as `ark thread watch`. Under SQLite's default
// deferred transactions the write fails at once with "database is locked".
func TestInTxWaitsForAnotherWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ark.db")
	open := func() *sql.DB {
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		return d
	}
	one, two := open(), open()
	ctx := context.Background()
	if _, err := one.Exec(`CREATE TABLE n (v INTEGER)`); err != nil {
		t.Fatal(err)
	}
	next := func(tx *sql.Tx, afterRead func()) error {
		var v int
		if err := tx.QueryRow(`SELECT COALESCE(MAX(v), 0) + 1 FROM n`).Scan(&v); err != nil {
			return err
		}
		afterRead()
		_, err := tx.Exec(`INSERT INTO n VALUES (?)`, v)
		return err
	}

	other := make(chan error, 1)
	err := InTx(ctx, one, func(tx *sql.Tx) error {
		return next(tx, func() {
			go func() {
				other <- InTx(ctx, two, func(tx *sql.Tx) error { return next(tx, func() {}) })
			}()
			// Long enough for the other writer to finish if nothing holds it
			// back, which is the failure; it is normally still waiting.
			select {
			case err := <-other:
				other <- err
			case <-time.After(200 * time.Millisecond):
			}
		})
	})
	if err != nil {
		t.Errorf("the first writer: %v", err)
	}
	if err := <-other; err != nil {
		t.Errorf("the second writer: %v", err)
	}
	var rows, distinct int
	if err := one.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT v) FROM n`).Scan(&rows, &distinct); err != nil {
		t.Fatal(err)
	}
	if rows != 2 || distinct != 2 {
		t.Errorf("%d rows, %d distinct; want 2 and 2", rows, distinct)
	}
}

func TestIsBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ark.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	impatient, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer impatient.Close()

	err = InTx(context.Background(), d, func(*sql.Tx) error {
		return InTx(context.Background(), impatient, func(*sql.Tx) error { return nil })
	})
	if !IsBusy(err) {
		t.Errorf("IsBusy(%v) = false for a held lock", err)
	}
	if IsBusy(nil) || IsBusy(errors.New("disk on fire")) {
		t.Error("IsBusy claims errors that are not about locks")
	}
}
