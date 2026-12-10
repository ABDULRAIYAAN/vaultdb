package store

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// RollbackTo puts back exactly what changed since the savepoint (values,
// deadlines, deleted keys, a batch taken apart), keeps what came before
// it, and leaves the rolled-back records out of the log.
func TestRollbackToSavepoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sp.log")
	s, _ := mustOpen(t, path, manualOpts())
	s.MSet(kvs("a", "1", "b", "2", "gone", "x"))
	s.Expire("b", time.Hour)

	var inside snapshot
	err := s.Atomically(func(tx *Store) {
		tx.Set("before", "kept")
		tx.IncrBy("a", 10)
		inside = snap(tx)

		sp := tx.Savepoint()
		tx.Set("a", "changed")
		tx.Persist("b")
		tx.Delete("gone")
		tx.MSet(kvs("new1", "x", "new2", "y"))
		tx.Expire("before", time.Minute)
		tx.RollbackTo(sp)
		if got := snap(tx); !reflect.DeepEqual(got, inside) {
			t.Errorf("after RollbackTo:\n got %+v\nwant %+v", got, inside)
		}
		tx.RollbackTo(sp) // again: nothing left to undo

		tx.Set("after", "kept too")
	})
	if err != nil {
		t.Fatal(err)
	}
	want := snap(s)
	if v, _ := s.Get("a"); v != "11" || !s.Exists("gone") || s.Exists("new1") || !s.Exists("after") {
		t.Fatalf("wrong data after the transaction: %+v", want)
	}
	s.Close()

	// The log holds only what was kept.
	s, _ = mustOpen(t, path, manualOpts())
	defer s.Close()
	if got := snap(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("after reopening:\n got %+v\nwant %+v", got, want)
	}
}

// Savepoints nest: rolling back to an inner one keeps what the outer one
// covers, and rolling back to the outer one afterwards undoes the rest.
func TestNestedSavepoints(t *testing.T) {
	s := New()
	s.Atomically(func(tx *Store) {
		outer := tx.Savepoint()
		tx.Set("x", "1")
		inner := tx.Savepoint()
		tx.Set("x", "2")
		tx.Set("y", "2")
		tx.RollbackTo(inner)
		if v, _ := tx.Get("x"); v != "1" || tx.Exists("y") {
			t.Errorf("after inner rollback: x = %q, y exists = %v", v, tx.Exists("y"))
		}
		tx.RollbackTo(outer)
		if tx.Exists("x") {
			t.Error("x still there after outer rollback")
		}
		tx.RollbackTo(inner) // past it already: a no-op, not a panic
		tx.Set("z", "3")
	})
	if s.Exists("x") || s.Exists("y") || !s.Exists("z") {
		t.Fatal("wrong keys after the transaction")
	}
}

// A rollback that undoes a CLEAR brings the old data set back.
func TestRollbackToUndoesClear(t *testing.T) {
	s := New()
	s.MSet(kvs("a", "1", "b", "2"))
	s.Atomically(func(tx *Store) {
		sp := tx.Savepoint()
		tx.Clear()
		tx.Set("c", "3")
		tx.RollbackTo(sp)
	})
	if vals, _ := s.MGet([]string{"a", "b", "c"}); !reflect.DeepEqual(vals, []string{"1", "2", ""}) {
		t.Fatalf("after rolling back a CLEAR: %q", vals)
	}
}

func TestSavepointOutsideTxPanics(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if r := recover(); r != ErrNotInTx {
				t.Errorf("%s: recovered %v, want ErrNotInTx", name, r)
			}
		}()
		fn()
	}
	s := New()
	mustPanic("Savepoint", func() { s.Savepoint() })

	var sp Savepoint
	s.Atomically(func(tx *Store) { sp = tx.Savepoint() })
	mustPanic("RollbackTo outside", func() { s.RollbackTo(sp) })
	s.Atomically(func(tx *Store) {
		mustPanic("RollbackTo from another tx", func() { tx.RollbackTo(sp) })
	})
}
