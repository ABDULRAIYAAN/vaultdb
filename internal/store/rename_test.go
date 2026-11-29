package store

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ABDULRAIYAAN/vaultdb/internal/aol"
)

func TestRename(t *testing.T) {
	c := newClock()
	s := memStore(c)
	s.Set("draft", "hello")
	if ok, err := s.Rename("draft", "final", false); !ok || err != nil {
		t.Fatalf("Rename = %v, %v", ok, err)
	}
	if s.Exists("draft") || s.Len() != 1 {
		t.Fatal("the old name is still there")
	}
	if v, _ := s.Get("final"); v != "hello" {
		t.Fatalf("final = %q", v)
	}

	// An existing new name is replaced, value and expiry both.
	s.SetWith("final2", "old", SetOptions{TTL: time.Minute})
	s.Rename("final", "final2", false)
	if v, _ := s.Get("final2"); v != "hello" {
		t.Fatalf("final2 = %q", v)
	}
	if _, has, _ := s.TTL("final2"); has {
		t.Fatal("the replaced key's expiry was kept")
	}

	// The expiry moves with the value, to the same moment.
	s.SetWith("session", "abc", SetOptions{TTL: 30 * time.Second})
	c.advance(10 * time.Second)
	s.Rename("session", "session:renamed", false)
	if left, has, _ := s.TTL("session:renamed"); !has || left != 20*time.Second {
		t.Fatalf("TTL after rename = %v, %v; want 20s", left, has)
	}
	if _, has, _ := s.TTL("session"); has {
		t.Fatal("the old name kept a deadline")
	}
	c.advance(20 * time.Second)
	if s.Exists("session:renamed") {
		t.Fatal("the renamed key outlived its deadline")
	}

	// A missing or expired key can't be renamed, and nothing is touched.
	s.Set("target", "keep")
	if ok, err := s.Rename("nope", "target", false); ok || err != ErrNoSuchKey {
		t.Fatalf("Rename of a missing key = %v, %v", ok, err)
	}
	s.SetWith("brief", "x", SetOptions{TTL: time.Second})
	c.advance(time.Second)
	if ok, err := s.Rename("brief", "target", false); ok || err != ErrNoSuchKey {
		t.Fatalf("Rename of an expired key = %v, %v", ok, err)
	}
	if v, _ := s.Get("target"); v != "keep" {
		t.Fatalf("target = %q after refused renames", v)
	}

	// Renaming a key to itself changes nothing.
	s.SetWith("self", "v", SetOptions{TTL: time.Hour})
	if ok, err := s.Rename("self", "self", false); !ok || err != nil {
		t.Fatalf("Rename to itself = %v, %v", ok, err)
	}
	if v, _ := s.Get("self"); v != "v" {
		t.Fatalf("self = %q", v)
	}
	if _, has, _ := s.TTL("self"); !has {
		t.Fatal("renaming a key to itself lost its expiry")
	}

	if _, err := s.Rename("", "x", false); err != ErrEmptyKey {
		t.Fatalf("empty key: err = %v", err)
	}
	if _, err := s.Rename("self", "", false); err != ErrEmptyKey {
		t.Fatalf("empty new key: err = %v", err)
	}
	if !s.Exists("self") {
		t.Fatal("a refused rename deleted the key")
	}
}

func TestRenameNX(t *testing.T) {
	c := newClock()
	s := memStore(c)
	s.Set("a", "1")
	s.Set("b", "2")
	if ok, err := s.Rename("a", "b", true); ok || err != nil {
		t.Fatalf("RenameNX onto an existing key = %v, %v", ok, err)
	}
	if va, _ := s.Get("a"); va != "1" {
		t.Fatalf("a = %q after a refused RenameNX", va)
	}
	if vb, _ := s.Get("b"); vb != "2" {
		t.Fatalf("b = %q after a refused RenameNX", vb)
	}
	if ok, err := s.Rename("a", "c", true); !ok || err != nil {
		t.Fatalf("RenameNX onto a new key = %v, %v", ok, err)
	}
	// An expired new name counts as missing.
	s.SetWith("gone", "x", SetOptions{TTL: time.Second})
	c.advance(time.Second)
	if ok, _ := s.Rename("c", "gone", true); !ok {
		t.Fatal("RenameNX refused because of an expired key")
	}
	if v, _ := s.Get("gone"); v != "1" {
		t.Fatalf("gone = %q", v)
	}
	// To itself: the new name exists (it's the old one), so no.
	if ok, err := s.Rename("gone", "gone", true); ok || err != nil {
		t.Fatalf("RenameNX to itself = %v, %v", ok, err)
	}
	// A missing key is still an error, not a 0.
	if _, err := s.Rename("nope", "fresh", true); err != ErrNoSuchKey {
		t.Fatalf("RenameNX of a missing key: err = %v", err)
	}
}

// A rename is one batch record: the DEL and the SET (or SETEX, with the
// deadline) together. It comes back after a restart, survives compaction,
// and keeps LiveBytes exact throughout. Refused renames write nothing.
func TestRenameSurvivesRestartAndCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rename.log")
	s, _ := mustOpen(t, path, manualOpts())
	at := time.Now().Add(time.Hour).UnixMilli()
	s.Set("plain", "p")
	s.SetWith("ttl", "t", SetOptions{At: time.UnixMilli(at)})
	s.SetWith("dst", "will be replaced", SetOptions{TTL: time.Hour})

	before := s.Stats().LogBytes
	s.Rename("ttl", "dst", false)
	v, _ := aol.BatchValue([]aol.Record{
		{Op: aol.OpDelete, Key: "ttl"},
		{Op: aol.OpSetExpire, Key: "dst", Value: aol.SetExpireValue(at, "t")},
	})
	if grew := s.Stats().LogBytes - before; grew != aol.RecordSize("", v) {
		t.Fatalf("rename grew the log by %d bytes, want one batch of %d", grew, aol.RecordSize("", v))
	}
	s.Rename("plain", "moved", true)

	// None of these write anything.
	before = s.Stats().LogBytes
	s.Rename("missing", "x", false)
	s.Rename("moved", "moved", false)
	s.Rename("moved", "dst", true)
	if s.Stats().LogBytes != before {
		t.Fatal("a rename that changed nothing grew the log")
	}
	live := s.Stats().LiveBytes
	s.Close()

	check := func(s *Store, when string) {
		t.Helper()
		if v, _ := s.Get("moved"); v != "p" {
			t.Errorf("%s: moved = %q", when, v)
		}
		if v, _ := s.Get("dst"); v != "t" {
			t.Errorf("%s: dst = %q", when, v)
		}
		if got, has, _ := s.Deadline("dst"); !has || got.UnixMilli() != at {
			t.Errorf("%s: dst deadline = %v, %v; want %d", when, got.UnixMilli(), has, at)
		}
		if _, has, _ := s.Deadline("moved"); has {
			t.Errorf("%s: moved has a deadline", when)
		}
		if s.Exists("plain") || s.Exists("ttl") || s.Len() != 2 {
			t.Errorf("%s: old names left behind, %d keys", when, s.Len())
		}
	}

	s, info := mustOpen(t, path, manualOpts())
	check(s, "after restart")
	if got := s.Stats().LiveBytes; got != live {
		t.Errorf("LiveBytes after replay = %d, before close %d", got, live)
	}
	// plain, ttl, dst, and the two renames.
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

// A crash part way through writing a rename keeps the key under its old
// name, never under both names or neither.
func TestRenameCrashIsAllOrNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crash.log")
	s, _ := mustOpen(t, path, manualOpts())
	s.SetWith("job:queued", "payload", SetOptions{TTL: time.Hour})
	good := s.Stats().LogBytes
	s.Rename("job:queued", "job:running", false)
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
		vals, found := s.MGet([]string{"job:queued", "job:running"})
		_, hasTTL, _ := s.TTL("job:queued")
		s.Close()
		if vals[0] != "payload" || found[1] || !hasTTL || info.TornBytes != cut-good {
			t.Fatalf("cut at %d of %d: queued=%q running found=%v ttl=%v torn %d",
				cut, end, vals[0], found[1], hasTTL, info.TornBytes)
		}
	}
	// And the whole record moves it.
	os.WriteFile(path, full, 0o644)
	s, _ = mustOpen(t, path, manualOpts())
	defer s.Close()
	if v, _ := s.Get("job:running"); v != "payload" || s.Exists("job:queued") {
		t.Fatalf("full log: running = %q, queued exists = %v", v, s.Exists("job:queued"))
	}
}

// A value at the size limit, with a deadline, fits in its own SETEX but not
// in a batch that also holds both names. The rename is refused whole.
func TestRenameTooLarge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.log")
	s, _ := mustOpen(t, path, manualOpts())
	defer s.Close()
	big := strings.Repeat("x", aol.MaxFieldSize-aol.DeadlineSize)
	if _, err := s.SetWith("big", big, SetOptions{TTL: time.Hour}); err != nil {
		t.Fatal(err)
	}
	s.Set("other", "o")
	if ok, err := s.Rename("big", "other", false); ok || err != aol.ErrTooLarge {
		t.Fatalf("Rename of a huge value = %v, %v", ok, err)
	}
	if v, _ := s.Get("other"); v != "o" || !s.Exists("big") {
		t.Fatal("a refused rename changed something")
	}
}

// One value is passed around a ring of keys by many goroutines at once,
// each renaming it one step on whenever it finds it. Readers check with
// MGET that it is always under exactly one name. A rename that a reader
// could see half done would show it under two names, or none.
func TestRenameIsAtomicForReaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "race.log")
	s, _ := mustOpen(t, path, Options{AutoCompact: true, CompactMinBytes: 4 << 10})
	const slots, laps = 8, 30
	names := make([]string, slots)
	for i := range names {
		names[i] = "slot" + strconv.Itoa(i)
	}
	s.Set(names[0], "baton")

	countFound := func() int {
		_, found := s.MGet(names)
		n := 0
		for _, f := range found {
			if f {
				n++
			}
		}
		return n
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
				if n := countFound(); n != 1 {
					errs <- fmt.Sprintf("MGet saw the value under %d names", n)
					return
				}
			}
		}()
	}
	var moves sync.WaitGroup
	var mu sync.Mutex
	moved := 0
	for w := 0; w < slots; w++ {
		moves.Add(1)
		go func(w int) {
			defer moves.Done()
			// Worker w only moves the value from slot w to slot w+1, so
			// the ring only turns when the value reaches it.
			for done := 0; done < laps; {
				ok, err := s.Rename(names[w], names[(w+1)%slots], false)
				switch {
				case err == ErrNoSuchKey:
					runtime.Gosched() // not here yet; let the others run
					continue
				case err != nil:
					errs <- err.Error()
					return
				case ok:
					done++
					mu.Lock()
					moved++
					mu.Unlock()
				}
			}
		}(w)
	}
	moves.Wait()
	close(stop)
	readers.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if moved != slots*laps {
		t.Fatalf("%d moves, want %d", moved, slots*laps)
	}
	if s.Stats().Compactions == 0 {
		t.Error("the test never compacted; make CompactMinBytes smaller")
	}
	// Each worker moved it laps times, so it went round that many times and is
	// back where it started.
	if v, _ := s.Get(names[0]); v != "baton" || countFound() != 1 {
		t.Fatalf("after the race: slot0 = %q, found under %d names", v, countFound())
	}
	s.Close()

	s, _ = mustOpen(t, path, manualOpts())
	defer s.Close()
	if v, _ := s.Get(names[0]); v != "baton" || countFound() != 1 || s.Len() != 1 {
		t.Fatalf("after restart: slot0 = %q, found under %d names, %d keys", v, countFound(), s.Len())
	}
}

// Many callers race to RENAMENX their own key onto one name. Exactly one
// wins, and every loser still has its key.
func TestRenameNXOneWinner(t *testing.T) {
	s := New()
	const callers = 16
	for c := 0; c < callers; c++ {
		s.Set("claim"+strconv.Itoa(c), strconv.Itoa(c))
	}
	won := make([]bool, callers)
	var wg sync.WaitGroup
	for c := 0; c < callers; c++ {
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			ok, err := s.Rename("claim"+strconv.Itoa(c), "leader", true)
			if err != nil {
				t.Error(err)
			}
			won[c] = ok
		}(c)
	}
	wg.Wait()
	winner := -1
	for c, ok := range won {
		if ok {
			if winner >= 0 {
				t.Fatalf("callers %d and %d both won", winner, c)
			}
			winner = c
		} else if !s.Exists("claim" + strconv.Itoa(c)) {
			t.Errorf("caller %d lost and its key is gone", c)
		}
	}
	if winner < 0 {
		t.Fatal("nobody won")
	}
	if v, _ := s.Get("leader"); v != strconv.Itoa(winner) || s.Len() != callers {
		t.Fatalf("leader = %q, winner %d, %d keys", v, winner, s.Len())
	}
}
