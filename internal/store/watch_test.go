package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// watching starts a Watch on keys, failing the test if Add does.
func watching(t *testing.T, s *Store, keys ...string) *Watch {
	t.Helper()
	w := s.NewWatch()
	if err := w.Add(keys...); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestWatchSeesWrites(t *testing.T) {
	c := newClock()
	s := memStore(c)
	s.Set("a", "1")
	s.Set("b", "1")
	s.Set("gone", "x")
	s.Set("other", "x")

	// Each write below must mark its watch as changed, and nothing else.
	writes := []struct {
		name string
		key  string
		do   func()
	}{
		{"SET", "a", func() { s.Set("a", "2") }},
		{"SET same value", "b", func() { s.Set("b", "1") }},
		{"create", "new", func() { s.Set("new", "1") }},
		{"DEL", "gone", func() { s.Delete("gone") }},
		{"INCRBY", "n", func() { s.IncrBy("n", 5) }},
		{"EXPIRE", "a", func() { s.Expire("a", time.Hour) }},
		{"PERSIST", "a", func() { s.Persist("a") }},
		{"MSET", "m2", func() { s.MSet([]KV{{"m1", "1"}, {"m2", "2"}}) }},
		{"RENAME from", "r1", func() { s.Rename("r1", "r2", false) }},
		{"RENAME to", "r4", func() { s.Rename("r3", "r4", false) }},
		{"COPY to", "cp", func() { s.Copy("other", "cp", false) }},
		{"APPEND", "other", func() { s.Append("other", "y") }},
	}
	s.Set("a", "0")
	s.Set("r1", "x")
	s.Set("r3", "x")
	for _, wr := range writes {
		w := watching(t, s, wr.key)
		bystander := watching(t, s, "untouched")
		if s.Changed(w) {
			t.Fatalf("%s: changed before the write", wr.name)
		}
		wr.do()
		if !s.Changed(w) {
			t.Errorf("%s: write to %q not noticed", wr.name, wr.key)
		}
		if s.Changed(bystander) {
			t.Errorf("%s: a watch on another key saw a change", wr.name)
		}
		w.Release()
		bystander.Release()
	}
	if n := s.Stats().WatchedKeys; n != 0 {
		t.Fatalf("%d keys still watched after every Watch was released", n)
	}
}

func TestWatchIgnoresWritesThatChangeNothing(t *testing.T) {
	s := New()
	s.Set("k", "v")
	s.Set("taken", "v")
	w := watching(t, s, "missing", "k")
	// None of these write anything, so nothing is changed.
	s.Delete("missing")
	s.Expire("missing", time.Second)
	s.Persist("k")               // has no expiry
	s.Rename("k", "taken", true) // RENAMENX onto a taken name
	s.Copy("missing", "k", true) // nothing to copy
	s.SetWith("k", "new", SetOptions{IfMissing: true})
	if s.Changed(w) {
		t.Fatal("writes that changed nothing marked the watch")
	}
}

func TestWatchExpiry(t *testing.T) {
	c := newClock()
	s := memStore(c)
	s.Set("live", "1")
	s.Expire("live", time.Second)
	s.Set("dead", "1")
	s.Expire("dead", time.Second)
	c.advance(500 * time.Millisecond)
	w := watching(t, s, "live")
	c.advance(time.Second) // both past their deadline now
	dw := watching(t, s, "dead")
	if !s.Changed(w) {
		t.Fatal("a key that expired after WATCH wasn't seen as changed")
	}
	// Writes reap expired keys, but dropping a dead key isn't a change.
	for i := 0; i < 100; i++ {
		s.Set(fmt.Sprint("x", i), "1")
	}
	if s.Changed(dw) {
		t.Fatal("a key already expired when watched counted as changed")
	}
	// Bringing it back is.
	s.Set("dead", "again")
	if !s.Changed(dw) {
		t.Fatal("setting an expired watched key wasn't seen")
	}
}

func TestWatchClear(t *testing.T) {
	s := New()
	s.Set("k", "v")
	w := watching(t, s, "k")
	missing := watching(t, s, "nothing-here")
	s.Clear()
	if !s.Changed(w) {
		t.Fatal("CLEAR didn't change a watched key that existed")
	}
	if s.Changed(missing) {
		t.Fatal("CLEAR changed a watched key that didn't exist")
	}
	// The same inside a transaction, which swaps the tree instead.
	s.Set("k", "v")
	w2 := watching(t, s, "k")
	s.Atomically(func(tx *Store) { tx.Clear() })
	if !s.Changed(w2) {
		t.Fatal("CLEAR inside a transaction didn't change a watched key")
	}
}

func TestWatchSeesOtherTransactions(t *testing.T) {
	s := New()
	s.Set("k", "1")
	w := watching(t, s, "k")
	s.Atomically(func(tx *Store) {
		if tx.Changed(w) {
			t.Error("Changed true before anything was written")
		}
		tx.IncrBy("k", 1)
		if !tx.Changed(w) {
			t.Error("Changed inside the writing transaction missed its own write")
		}
	})
	if !s.Changed(w) {
		t.Fatal("a transaction's write wasn't seen")
	}
}

func TestWatchRefsAndRelease(t *testing.T) {
	s := New()
	a := watching(t, s, "k", "k", "j") // the same key twice is one key
	b := watching(t, s, "k")
	if a.Len() != 2 || s.Stats().WatchedKeys != 2 {
		t.Fatalf("Len %d, watched %d, want 2 and 2", a.Len(), s.Stats().WatchedKeys)
	}
	a.Release()
	a.Release() // twice is fine
	if n := s.Stats().WatchedKeys; n != 1 {
		t.Fatalf("after releasing a: %d keys watched, want 1 (b still has k)", n)
	}
	s.Set("k", "v")
	if !s.Changed(b) {
		t.Fatal("b stopped seeing k when a let go of it")
	}
	if s.Changed(a) {
		t.Fatal("a released Watch reports a change")
	}
	b.Release()
	if n := s.Stats().WatchedKeys; n != 0 {
		t.Fatalf("%d keys watched after both released", n)
	}
	// A released Watch can be used again, and starts fresh.
	if err := a.Add("k"); err != nil {
		t.Fatal(err)
	}
	if s.Changed(a) {
		t.Fatal("re-watched key counts the change from before")
	}

	// Watching again keeps the first version seen.
	c := watching(t, s, "w")
	s.Set("w", "1")
	c.Add("w")
	if !s.Changed(c) {
		t.Fatal("watching a key again forgot the change in between")
	}
}

func TestWatchAddErrors(t *testing.T) {
	s := New()
	w := s.NewWatch()
	if err := w.Add("ok", ""); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("empty key: %v", err)
	}
	if w.Len() != 0 || s.Stats().WatchedKeys != 0 {
		t.Fatal("a failed Add watched some keys")
	}
	keys := make([]string, MaxWatchedKeys)
	for i := range keys {
		keys[i] = strconv.Itoa(i)
	}
	if err := w.Add(keys...); err != nil {
		t.Fatal(err)
	}
	if err := w.Add(keys[0]); err != nil {
		t.Fatalf("re-watching a key at the limit: %v", err)
	}
	if err := w.Add("one-more"); !errors.Is(err, ErrTooManyWatched) {
		t.Fatalf("over the limit: %v", err)
	}
	if w.Len() != MaxWatchedKeys {
		t.Fatalf("Len %d after a refused Add", w.Len())
	}
}

func TestChangedWrongStorePanics(t *testing.T) {
	w := New().NewWatch()
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	New().Changed(w)
}

func TestWatchWritesNothingToTheLog(t *testing.T) {
	// A persistent store tracks watches the same way, and they cost nothing
	// on disk: the log is identical with and without them.
	dir := t.TempDir()
	a, _, err := Open(filepath.Join(dir, "a.log"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, _, err := Open(filepath.Join(dir, "b.log"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	w := watching(t, a, "k")
	for _, s := range []*Store{a, b} {
		s.Set("k", "1")
		s.MSet([]KV{{"k", "2"}, {"j", "3"}})
		s.Atomically(func(tx *Store) { tx.IncrBy("k", 1) })
	}
	if !a.Changed(w) {
		t.Fatal("write not seen on a persistent store")
	}
	if a.Stats().LogBytes != b.Stats().LogBytes {
		t.Fatalf("watching changed the log: %d vs %d bytes", a.Stats().LogBytes, b.Stats().LogBytes)
	}
}

// TestWatchOptimisticCounter is the pattern WATCH exists for: read, decide,
// then write only if nobody wrote in between, else try again. Many
// goroutines add to one counter this way with a plain GET and SET (no
// INCR), and no update may be lost.
func TestWatchOptimisticCounter(t *testing.T) {
	s := New()
	s.Set("n", "0")
	const workers, each = 8, 200
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			w := s.NewWatch()
			for i := 0; i < each; {
				w.Add("n")
				v, _ := s.Get("n")
				n, _ := strconv.Atoi(v)
				ok := false
				s.Atomically(func(tx *Store) {
					if tx.Changed(w) {
						return
					}
					tx.Set("n", strconv.Itoa(n+1))
					ok = true
				})
				w.Release()
				if ok {
					i++
				}
			}
		}(g)
	}
	wg.Wait()
	if v, _ := s.Get("n"); v != strconv.Itoa(workers*each) {
		t.Fatalf("counter is %s, want %d: an update was lost", v, workers*each)
	}
	if n := s.Stats().WatchedKeys; n != 0 {
		t.Fatalf("%d keys still watched", n)
	}
}
