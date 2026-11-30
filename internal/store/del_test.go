package store

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ABDULRAIYAAN/vaultdb/internal/aol"
)

func TestDeleteManyAndCountExisting(t *testing.T) {
	c := newClock()
	s := memStore(c)
	s.MSet(kvs("a", "1", "b", "2", "c", "3", "keep", "4"))
	s.SetWith("brief", "x", SetOptions{TTL: time.Second})

	// EXISTS counts a repeated key every time, like Redis.
	if n := s.CountExisting([]string{"a", "b", "missing", "a", "brief"}); n != 4 {
		t.Fatalf("CountExisting = %d, want 4", n)
	}
	if n := s.CountExisting([]string{"", "nobody"}); n != 0 {
		t.Fatalf("CountExisting of missing keys = %d", n)
	}

	c.advance(time.Second)
	if n := s.CountExisting([]string{"brief"}); n != 0 {
		t.Fatal("CountExisting saw an expired key")
	}

	// DEL counts a repeated key once, and missing, expired and empty keys
	// not at all.
	n, err := s.DeleteMany([]string{"a", "b", "a", "missing", "brief", "", "c"})
	if n != 3 || err != nil {
		t.Fatalf("DeleteMany = %d, %v; want 3, nil", n, err)
	}
	if s.CountExisting([]string{"a", "b", "c", "brief"}) != 0 || s.Len() != 1 {
		t.Fatalf("after DeleteMany: %v left", s.Keys())
	}
	if v, _ := s.Get("keep"); v != "4" {
		t.Fatalf("keep = %q", v)
	}

	// Nothing to delete, nothing done.
	if n, err := s.DeleteMany([]string{"a", "b"}); n != 0 || err != nil {
		t.Fatalf("DeleteMany of gone keys = %d, %v", n, err)
	}
	if n, err := s.DeleteMany(nil); n != 0 || err != nil {
		t.Fatalf("DeleteMany(nil) = %d, %v", n, err)
	}
}

func TestDeleteManySurvivesRestartAndCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "del.log")
	s, _ := mustOpen(t, path, manualOpts())
	at := time.Now().Add(time.Hour).UnixMilli()
	s.MSet(kvs("a", "1", "b", "22", "c", "333", "solo", "x", "keep", "k"))
	s.SetWith("ttl", "t", SetOptions{At: time.UnixMilli(at)})
	s.SetWith("ttl-kept", "t", SetOptions{At: time.UnixMilli(at)})

	// Several keys go to the log as one batch of DELs, with each key once
	// and the missing ones left out.
	before := s.Stats().LogBytes
	if n, _ := s.DeleteMany([]string{"a", "missing", "ttl", "a", "c"}); n != 3 {
		t.Fatalf("DeleteMany = %d, want 3", n)
	}
	v, _ := aol.BatchValue([]aol.Record{
		{Op: aol.OpDelete, Key: "a"}, {Op: aol.OpDelete, Key: "ttl"}, {Op: aol.OpDelete, Key: "c"},
	})
	if grew := s.Stats().LogBytes - before; grew != aol.RecordSize("", v) {
		t.Fatalf("DEL of 3 keys grew the log by %d bytes, want one batch of %d", grew, aol.RecordSize("", v))
	}

	// One key that exists is a plain DEL, not a batch of one.
	before = s.Stats().LogBytes
	if n, _ := s.DeleteMany([]string{"solo", "a"}); n != 1 {
		t.Fatalf("DeleteMany = %d, want 1", n)
	}
	if grew := s.Stats().LogBytes - before; grew != aol.RecordSize("solo", "") {
		t.Fatalf("DEL of 1 live key grew the log by %d, want a plain DEL", grew)
	}

	// No key that exists: nothing written.
	before = s.Stats().LogBytes
	s.DeleteMany([]string{"a", "solo", "never"})
	if s.Stats().LogBytes != before {
		t.Fatal("a DEL that deleted nothing grew the log")
	}
	live := s.Stats().LiveBytes
	s.Close()

	check := func(s *Store, when string) {
		t.Helper()
		if n := s.CountExisting([]string{"a", "c", "ttl", "solo"}); n != 0 {
			t.Errorf("%s: %d deleted keys came back", when, n)
		}
		if vals, _ := s.MGet([]string{"b", "keep", "ttl-kept"}); vals[0] != "22" || vals[1] != "k" || vals[2] != "t" {
			t.Errorf("%s: kept keys = %q", when, vals)
		}
		if got, has, _ := s.Deadline("ttl-kept"); !has || got.UnixMilli() != at {
			t.Errorf("%s: ttl-kept deadline = %v, %v", when, got.UnixMilli(), has)
		}
		if s.Len() != 3 {
			t.Errorf("%s: %d keys, want 3", when, s.Len())
		}
	}

	s, info := mustOpen(t, path, manualOpts())
	check(s, "after restart")
	if got := s.Stats().LiveBytes; got != live {
		t.Errorf("LiveBytes after replay = %d, before close %d", got, live)
	}
	// The MSET, two SETEXs, the DEL batch and the plain DEL.
	if info.Records != 5 {
		t.Errorf("replayed %d records, want 5", info.Records)
	}
	s.Compact()
	if got := fileSize(t, path); got != live {
		t.Errorf("compacted log is %d bytes, LiveBytes said %d", got, live)
	}
	s.Close()
	s, _ = mustOpen(t, path, manualOpts())
	defer s.Close()
	check(s, "after compaction and restart")
}

// A crash part way through writing a multi-key DEL keeps every key, never
// some of them.
func TestDeleteManyCrashIsAllOrNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crash.log")
	s, _ := mustOpen(t, path, manualOpts())
	s.MSet(kvs("user:1:name", "raiyaan", "user:1:email", "r@example.com"))
	s.SetWith("user:1:session", "abc", SetOptions{TTL: time.Hour})
	keys := []string{"user:1:name", "user:1:email", "user:1:session"}
	good := s.Stats().LogBytes
	s.DeleteMany(keys)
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
		n := s.CountExisting(keys)
		_, hasTTL, _ := s.TTL("user:1:session")
		s.Close()
		if n != len(keys) || !hasTTL || info.TornBytes != cut-good {
			t.Fatalf("cut at %d of %d: %d of %d keys left, ttl=%v, torn %d", cut, end, n, len(keys), hasTTL, info.TornBytes)
		}
	}
	// And the whole record deletes them all.
	os.WriteFile(path, full, 0o644)
	s, _ = mustOpen(t, path, manualOpts())
	defer s.Close()
	if n := s.CountExisting(keys); n != 0 || s.Len() != 0 {
		t.Fatalf("full log: %d keys left", s.Len())
	}
}

// Each key fits in its own DEL, but a batch holding two of them doesn't.
// The delete is refused whole, rather than split into records that a crash
// could separate.
func TestDeleteManyTooLarge(t *testing.T) {
	s := New()
	a := strings.Repeat("a", aol.MaxFieldSize/2)
	b := strings.Repeat("b", aol.MaxFieldSize/2)
	s.MSet(kvs(a, "1"))
	s.MSet(kvs(b, "2"))
	if n, err := s.DeleteMany([]string{a, b}); n != 0 || err != aol.ErrTooLarge {
		t.Fatalf("DeleteMany over the batch limit = %d, %v", n, err)
	}
	if s.CountExisting([]string{a, b}) != 2 {
		t.Fatal("a refused DEL deleted some keys")
	}
	// One at a time is fine.
	if n, err := s.DeleteMany([]string{a}); n != 1 || err != nil {
		t.Fatalf("DeleteMany of one big key = %d, %v", n, err)
	}
}

// Writers keep creating a group of keys with MSET and deleting it with one
// DEL, while readers check with EXISTS that they always see all of the
// group or none of it.
func TestDeleteManyIsAtomicForReaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race.log")
	s, _ := mustOpen(t, path, Options{AutoCompact: true, CompactMinBytes: 4 << 10})
	const group = 5
	keys := make([]string, group)
	pairs := make([]KV, group)
	for i := range keys {
		keys[i] = "part" + strconv.Itoa(i)
		pairs[i] = KV{Key: keys[i], Value: "v"}
	}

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
				if n := s.CountExisting(keys); n != 0 && n != group {
					errs <- fmt.Sprintf("EXISTS saw %d of the %d keys", n, group)
					return
				}
			}
		}()
	}
	var writers sync.WaitGroup
	var mu sync.Mutex
	deleted := 0
	for w := 0; w < 4; w++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := 0; i < 120; i++ {
				if err := s.MSet(pairs); err != nil {
					errs <- err.Error()
					return
				}
				n, err := s.DeleteMany(keys)
				if err != nil {
					errs <- err.Error()
					return
				}
				// Another writer may have deleted the group first, but a
				// DEL never takes only part of it.
				if n != 0 && n != group {
					errs <- fmt.Sprintf("DEL deleted %d of the %d keys", n, group)
					return
				}
				mu.Lock()
				deleted += n
				mu.Unlock()
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if deleted == 0 {
		t.Fatal("no DEL ever deleted anything")
	}
	if s.Stats().Compactions == 0 {
		t.Error("the test never compacted; make CompactMinBytes smaller")
	}
	if s.CountExisting(keys) != 0 {
		t.Fatal("keys left after every writer deleted them")
	}
	s.Close()

	s, _ = mustOpen(t, path, manualOpts())
	defer s.Close()
	if s.Len() != 0 {
		t.Fatalf("after restart: %v", s.Keys())
	}
}
