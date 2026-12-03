package store

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ABDULRAIYAAN/vaultdb/internal/aol"
)

// snapshot is everything a store holds in memory, expired keys included,
// so two snapshots are equal only if nothing at all changed.
type snapshot struct {
	data      map[string]string
	expires   map[string]int64
	liveBytes int64
}

func snap(s *Store) snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sn := snapshot{data: map[string]string{}, expires: map[string]int64{}, liveBytes: s.liveBytes}
	s.data.Ascend("", "", func(k, v string) bool {
		sn.data[k] = v
		return true
	})
	for k, at := range s.expires {
		sn.expires[k] = at
	}
	return sn
}

func TestAtomicallyRunsAndPersistsAsOneRecord(t *testing.T) {
	c := newClock()
	path := filepath.Join(t.TempDir(), "tx.log")
	opts := Options{Sync: true, Now: c.now}
	s, _ := mustOpen(t, path, opts)
	s.MSet(kvs("from", "100", "to", "0", "old", "x"))
	before := s.Stats().LogBytes

	err := s.Atomically(func(tx *Store) {
		if n, err := tx.IncrBy("from", -30); n != 70 || err != nil {
			t.Errorf("IncrBy in tx = %d, %v", n, err)
		}
		if n, err := tx.IncrBy("to", 30); n != 30 || err != nil {
			t.Errorf("IncrBy in tx = %d, %v", n, err)
		}
		// Later commands see what earlier ones did.
		if v, _ := tx.Get("from"); v != "70" {
			t.Errorf("Get in tx after IncrBy = %q", v)
		}
		tx.Expire("to", time.Minute)
		tx.MSet(kvs("a", "1", "b", "2")) // a batch inside the group
		tx.Delete("old")
		// A command failing on its own doesn't stop the others.
		if _, err := tx.Rename("missing", "x", false); err != ErrNoSuchKey {
			t.Errorf("Rename of a missing key in tx: err = %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}

	// SET from, SET to, EXPIRE to, SET a, SET b, DEL old: one batch.
	want := []aol.Record{
		{Op: aol.OpSet, Key: "from", Value: "70"},
		{Op: aol.OpSet, Key: "to", Value: "30"},
		{Op: aol.OpExpire, Key: "to", Value: deadlineString(c.now().Add(time.Minute).UnixMilli())},
		{Op: aol.OpSet, Key: "a", Value: "1"},
		{Op: aol.OpSet, Key: "b", Value: "2"},
		{Op: aol.OpDelete, Key: "old"},
	}
	v, err := aol.BatchValue(want)
	if err != nil {
		t.Fatal(err)
	}
	if grew, size := s.Stats().LogBytes-before, aol.RecordSize("", v); grew != size {
		t.Fatalf("log grew by %d bytes, want one batch of %d", grew, size)
	}

	check := func(s *Store, when string) {
		t.Helper()
		vals, _ := s.MGet([]string{"from", "to", "a", "b", "old"})
		if !reflect.DeepEqual(vals, []string{"70", "30", "1", "2", ""}) {
			t.Fatalf("%s: values %q", when, vals)
		}
		if left, has, _ := s.TTL("to"); !has || left != time.Minute {
			t.Fatalf("%s: TTL(to) = %v, %v", when, left, has)
		}
	}
	check(s, "after the transaction")
	live := s.Stats().LiveBytes
	s.Close()

	s, _ = mustOpen(t, path, opts)
	check(s, "after a restart")
	if got := s.Stats().LiveBytes; got != live {
		t.Errorf("LiveBytes after restart = %d, want %d", got, live)
	}
	if _, err := s.Compact(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, _ = mustOpen(t, path, opts)
	defer s.Close()
	check(s, "after compaction and a restart")
}

func TestAtomicallyWritesOnlyWhatChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tx.log")
	s, _ := mustOpen(t, path, manualOpts())
	defer s.Close()
	s.Set("k", "v")

	// Reads only: nothing to log.
	before := s.Stats().LogBytes
	s.Atomically(func(tx *Store) {
		tx.Get("k")
		tx.MGet([]string{"k", "x"})
		tx.Delete("missing")
	})
	if got := s.Stats().LogBytes; got != before {
		t.Fatalf("a read-only transaction grew the log by %d bytes", got-before)
	}

	// One change: a plain record, not a batch of one.
	s.Atomically(func(tx *Store) { tx.Set("k", "w") })
	if grew := s.Stats().LogBytes - before; grew != aol.RecordSize("k", "w") {
		t.Fatalf("one SET in a transaction grew the log by %d bytes", grew)
	}
}

// When the log write at the end fails, memory goes back exactly to how it
// was, even after a CLEAR, and the log doesn't grow.
func TestAtomicallyRollsBackWhenCommitFails(t *testing.T) {
	c := newClock()
	path := filepath.Join(t.TempDir(), "tx.log")
	s, _ := mustOpen(t, path, Options{Sync: true, Now: c.now})
	defer s.Close()
	s.MSet(kvs("a", "1", "b", "2", "n", "5"))
	s.Expire("a", time.Minute)
	s.SetWith("gone", "x", SetOptions{TTL: time.Second})
	c.advance(2 * time.Second) // gone is expired but still in memory
	before, logBefore := snap(s), s.Stats().LogBytes

	half := strings.Repeat("x", aol.MaxFieldSize/2)
	err := s.Atomically(func(tx *Store) {
		tx.IncrBy("n", 10)
		tx.Persist("a")
		tx.Rename("b", "c", false)
		tx.Clear()
		tx.Set("big1", half) // each fits alone, but not both in one batch
		tx.Set("big2", half)
		tx.Expire("big1", time.Hour)
	})
	if err != aol.ErrTooLarge {
		t.Fatalf("Atomically over the batch limit: err = %v", err)
	}
	if after := snap(s); !reflect.DeepEqual(after, before) {
		t.Fatalf("memory after a failed commit:\n got %+v\nwant %+v", after, before)
	}
	if got := s.Stats().LogBytes; got != logBefore {
		t.Fatalf("a failed commit grew the log by %d bytes", got-logBefore)
	}
	// The store works normally afterwards, and a restart agrees with it.
	if err := s.Set("after", "ok"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, _ := mustOpen(t, path, Options{Sync: true, Now: c.now})
	defer s2.Close()
	vals, _ := s2.MGet([]string{"a", "b", "n", "after", "big1"})
	if !reflect.DeepEqual(vals, []string{"1", "2", "5", "ok", ""}) {
		t.Fatalf("after restart: %q", vals)
	}
}

func TestAtomicallyRollsBackOnPanic(t *testing.T) {
	s := New()
	s.Set("k", "before")
	before := snap(s)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the panic didn't reach the caller")
			}
		}()
		s.Atomically(func(tx *Store) {
			tx.Set("k", "during")
			tx.Set("other", "x")
			panic("boom")
		})
	}()
	if after := snap(s); !reflect.DeepEqual(after, before) {
		t.Fatalf("memory after a panic: %+v", after)
	}
	// The lock was released and the store left transaction mode.
	if err := s.Set("k", "after"); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Get("k"); v != "after" {
		t.Fatalf("Get = %q", v)
	}
}

func TestTxUsedAfterItEndsPanics(t *testing.T) {
	s := New()
	var kept *Store
	s.Atomically(func(tx *Store) { kept = tx })
	defer func() {
		if r := recover(); r != ErrTxEnded {
			t.Fatalf("recover() = %v, want ErrTxEnded", r)
		}
	}()
	kept.Set("k", "v")
}

// Time stands still inside a transaction: a key whose deadline passes while
// it runs is still there for every command in it.
func TestAtomicallyFreezesTheClock(t *testing.T) {
	c := newClock()
	s := memStore(c)
	s.SetWith("k", "v", SetOptions{TTL: 10 * time.Second})
	s.Atomically(func(tx *Store) {
		c.advance(time.Minute)
		if v, err := tx.Get("k"); v != "v" || err != nil {
			t.Errorf("Get in tx after the deadline = %q, %v", v, err)
		}
		if left, has, _ := tx.TTL("k"); !has || left != 10*time.Second {
			t.Errorf("TTL in tx = %v, %v", left, has)
		}
	})
	if s.Exists("k") {
		t.Fatal("k still exists after the transaction, a minute past its deadline")
	}
}

func TestCompactRefusedInTx(t *testing.T) {
	s, _ := mustOpen(t, filepath.Join(t.TempDir(), "tx.log"), manualOpts())
	defer s.Close()
	s.Atomically(func(tx *Store) {
		tx.Set("k", "v")
		if _, err := tx.Compact(); err != ErrInTx {
			t.Errorf("Compact in tx: err = %v", err)
		}
	})
	if v, _ := s.Get("k"); v != "v" {
		t.Fatalf("Get = %q", v)
	}
}

// A single value over the record limit is refused inside a transaction the
// same as outside, and only that command fails.
func TestTxRefusesTooLargeRecord(t *testing.T) {
	s, _ := mustOpen(t, filepath.Join(t.TempDir(), "tx.log"), manualOpts())
	defer s.Close()
	huge := strings.Repeat("x", aol.MaxFieldSize+1)
	err := s.Atomically(func(tx *Store) {
		if err := tx.Set("huge", huge); err != aol.ErrTooLarge {
			t.Errorf("Set of a huge value in tx: err = %v", err)
		}
		tx.Set("small", "ok")
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.Exists("huge") || !s.Exists("small") {
		t.Fatal("wrong keys after the transaction")
	}
}

// A crash part way through writing a transaction loses all of it, never
// part of it.
func TestAtomicallyCrashIsAllOrNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crash.log")
	s, _ := mustOpen(t, path, manualOpts())
	s.MSet(kvs("from", "100", "to", "0", "log", ""))
	good := s.Stats().LogBytes
	s.Atomically(func(tx *Store) {
		tx.IncrBy("from", -40)
		tx.IncrBy("to", 40)
		tx.Append("log", "moved 40;")
		tx.Expire("log", time.Hour)
	})
	end := s.Stats().LogBytes
	s.Close()

	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for cut := good + 1; cut < end; cut++ {
		if err := os.WriteFile(path, full[:cut], 0o644); err != nil {
			t.Fatal(err)
		}
		s, info := mustOpen(t, path, manualOpts())
		vals, _ := s.MGet([]string{"from", "to", "log"})
		_, has, _ := s.TTL("log")
		s.Close()
		if !reflect.DeepEqual(vals, []string{"100", "0", ""}) || has || info.TornBytes != cut-good {
			t.Fatalf("cut at %d of %d: %q, deadline %v, torn %d", cut, end, vals, has, info.TornBytes)
		}
	}
	if err := os.WriteFile(path, full, 0o644); err != nil {
		t.Fatal(err)
	}
	s, _ = mustOpen(t, path, manualOpts())
	defer s.Close()
	if vals, _ := s.MGet([]string{"from", "to", "log"}); !reflect.DeepEqual(vals, []string{"60", "40", "moved 40;"}) {
		t.Fatalf("whole log: %q", vals)
	}
}

// Transfers read two balances and write both back, which is only safe if
// nothing else runs in between. Many run at once while readers check the
// total never changes; at the end every transfer must have landed.
func TestAtomicallyIsolatesTransfers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race.log")
	s, _ := mustOpen(t, path, Options{AutoCompact: true, CompactMinBytes: 4 << 10})
	s.MSet(kvs("x", "1000", "y", "1000"))

	var readers sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan string, 16)
	for r := 0; r < 4; r++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				vals, _ := s.MGet([]string{"x", "y"})
				a, _ := strconv.Atoi(vals[0])
				b, _ := strconv.Atoi(vals[1])
				if a+b != 2000 {
					errs <- fmt.Sprintf("MGet saw x=%s y=%s", vals[0], vals[1])
					return
				}
			}
		}()
	}
	var writers sync.WaitGroup
	for w := 0; w < 8; w++ {
		writers.Add(1)
		go func(w int) {
			defer writers.Done()
			from, to := "x", "y"
			if w%2 == 1 {
				from, to = to, from
			}
			for i := 0; i < 60; i++ {
				err := s.Atomically(func(tx *Store) {
					// A plain read-then-write, which races without the
					// transaction holding the lock throughout.
					a, _ := tx.Get(from)
					b, _ := tx.Get(to)
					na, _ := strconv.Atoi(a)
					nb, _ := strconv.Atoi(b)
					tx.Set(from, strconv.Itoa(na-1))
					tx.Set(to, strconv.Itoa(nb+1))
				})
				if err != nil {
					errs <- err.Error()
					return
				}
			}
		}(w)
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if s.Stats().Compactions == 0 {
		t.Error("the test never compacted; make CompactMinBytes smaller")
	}
	// Four writers each way moved 60 apiece, so it nets out.
	check := func(when string) {
		vals, _ := s.MGet([]string{"x", "y"})
		if vals[0] != "1000" || vals[1] != "1000" {
			t.Fatalf("%s: x=%s y=%s, want 1000 each", when, vals[0], vals[1])
		}
	}
	check("after the transfers")
	s.Close()
	s, _ = mustOpen(t, path, manualOpts())
	defer s.Close()
	check("after a restart")
}

func TestAtomicallyInMemory(t *testing.T) {
	s := New()
	s.Set("k", "1")
	if err := s.Atomically(func(tx *Store) {
		tx.IncrBy("k", 1)
		tx.Clear()
		tx.Set("j", "x")
	}); err != nil {
		t.Fatal(err)
	}
	if s.Exists("k") || !s.Exists("j") || s.Len() != 1 {
		t.Fatalf("keys after the transaction: %v", s.Keys())
	}
}
