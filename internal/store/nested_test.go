package store

import (
	"path/filepath"
	"testing"
)

// Atomically called on a tx Store joins the running transaction: fn gets
// the same tx, savepoints taken around it still work, and everything goes
// to the log as the outer group's one record.
func TestAtomicallyInsideTransactionJoinsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested.log")
	s, _ := mustOpen(t, path, manualOpts())

	err := s.Atomically(func(tx *Store) {
		tx.Set("outer", "1")

		sp := tx.Savepoint()
		if err := tx.Atomically(func(inner *Store) {
			if inner != tx {
				t.Error("the inner transaction should get the outer tx Store")
			}
			inner.Set("undone", "x")
		}); err != nil {
			t.Errorf("inner Atomically: %v", err)
		}
		if v, _ := tx.Get("undone"); v != "x" {
			t.Errorf("outer group should see the inner write, got %q", v)
		}
		tx.RollbackTo(sp)

		if err := tx.Atomically(func(inner *Store) { inner.Set("inner", "2") }); err != nil {
			t.Errorf("inner Atomically: %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	// The store is out of transaction mode and works normally afterwards.
	if err := s.Set("later", "3"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, info := mustOpen(t, path, manualOpts())
	defer s.Close()
	if info.Records != 2 {
		t.Errorf("log records = %d, want 2 (the group's batch and the later SET)", info.Records)
	}
	for k, want := range map[string]string{"outer": "1", "inner": "2", "later": "3"} {
		if got, err := s.Get(k); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", k, got, err, want)
		}
	}
	if _, err := s.Get("undone"); err != ErrNotFound {
		t.Errorf("rolled-back key is still there (err %v)", err)
	}
}

// If the outer group is abandoned (here by a panic), what the inner one
// did is undone with it.
func TestNestedAtomicallyRollsBackWithOuter(t *testing.T) {
	s := New()
	s.Set("k", "old")
	func() {
		defer func() { recover() }()
		s.Atomically(func(tx *Store) {
			tx.Atomically(func(inner *Store) {
				inner.Set("k", "new")
				inner.Set("extra", "1")
			})
			panic("give up")
		})
	}()
	if v, _ := s.Get("k"); v != "old" {
		t.Errorf("k = %q, want old", v)
	}
	if _, err := s.Get("extra"); err != ErrNotFound {
		t.Errorf("extra should not exist (err %v)", err)
	}
}

// A tx Store kept past the end of its transaction still refuses to be used,
// through Atomically too.
func TestNestedAtomicallyAfterEndPanics(t *testing.T) {
	s := New()
	var kept *Store
	s.Atomically(func(tx *Store) { kept = tx })
	defer func() {
		if r := recover(); r != ErrTxEnded {
			t.Errorf("recover() = %v, want ErrTxEnded", r)
		}
	}()
	kept.Atomically(func(*Store) {})
}
