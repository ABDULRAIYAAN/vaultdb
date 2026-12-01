package store

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ABDULRAIYAAN/vaultdb/internal/aol"
)

func TestCopy(t *testing.T) {
	c := newClock()
	s := memStore(c)
	s.Set("template", "hello")
	if ok, err := s.Copy("template", "draft", false); !ok || err != nil {
		t.Fatalf("Copy = %v, %v", ok, err)
	}
	vals, found := s.MGet([]string{"template", "draft"})
	if vals[0] != "hello" || vals[1] != "hello" || !found[0] || !found[1] {
		t.Fatalf("after copy: %q %v", vals, found)
	}

	// The copy is its own key: changing one leaves the other alone.
	s.Append("draft", " world")
	if v, _ := s.Get("template"); v != "hello" {
		t.Fatalf("template = %q after changing the copy", v)
	}

	// The expiry is copied, to the same moment, and the source keeps it.
	s.SetWith("session", "abc", SetOptions{TTL: 30 * time.Second})
	c.advance(10 * time.Second)
	s.Copy("session", "session:copy", false)
	for _, k := range []string{"session", "session:copy"} {
		if left, has, _ := s.TTL(k); !has || left != 20*time.Second {
			t.Fatalf("TTL %s after copy = %v, %v; want 20s", k, left, has)
		}
	}
	c.advance(20 * time.Second)
	if s.Exists("session") || s.Exists("session:copy") {
		t.Fatal("a key outlived its deadline")
	}

	// A missing or expired source copies nothing.
	s.Set("target", "keep")
	if ok, err := s.Copy("nope", "target", true); ok || err != nil {
		t.Fatalf("Copy of a missing key = %v, %v", ok, err)
	}
	s.SetWith("brief", "x", SetOptions{TTL: time.Second})
	c.advance(time.Second)
	if ok, err := s.Copy("brief", "target", true); ok || err != nil {
		t.Fatalf("Copy of an expired key = %v, %v", ok, err)
	}
	if v, _ := s.Get("target"); v != "keep" {
		t.Fatalf("target = %q after copies of nothing", v)
	}

	if _, err := s.Copy("template", "template", true); err != ErrSameKey {
		t.Fatalf("Copy to itself: err = %v", err)
	}
	if _, err := s.Copy("", "x", false); err != ErrEmptyKey {
		t.Fatalf("empty key: err = %v", err)
	}
	if _, err := s.Copy("template", "", false); err != ErrEmptyKey {
		t.Fatalf("empty destination: err = %v", err)
	}
}

func TestCopyReplace(t *testing.T) {
	c := newClock()
	s := memStore(c)
	s.Set("src", "new")
	s.SetWith("dst", "old", SetOptions{TTL: time.Minute})

	// Without replace, an existing destination wins and keeps its expiry.
	if ok, err := s.Copy("src", "dst", false); ok || err != nil {
		t.Fatalf("Copy onto an existing key = %v, %v", ok, err)
	}
	if v, _ := s.Get("dst"); v != "old" {
		t.Fatalf("dst = %q after a refused copy", v)
	}
	if _, has, _ := s.TTL("dst"); !has {
		t.Fatal("a refused copy removed dst's expiry")
	}

	// With replace, the value and the expiry both go: src has none.
	if ok, err := s.Copy("src", "dst", true); !ok || err != nil {
		t.Fatalf("Copy with replace = %v, %v", ok, err)
	}
	if v, _ := s.Get("dst"); v != "new" {
		t.Fatalf("dst = %q after replace", v)
	}
	if _, has, _ := s.TTL("dst"); has {
		t.Fatal("the replaced key's expiry was kept")
	}

	// An expired destination counts as missing, so no replace is needed.
	s.SetWith("gone", "x", SetOptions{TTL: time.Second})
	c.advance(time.Second)
	if ok, _ := s.Copy("src", "gone", false); !ok {
		t.Fatal("Copy refused because of an expired key")
	}
	if v, _ := s.Get("gone"); v != "new" {
		t.Fatalf("gone = %q", v)
	}
}

// A copy is one record: a SET, or a SETEX carrying the source's deadline.
// It comes back after a restart, survives compaction, and keeps LiveBytes
// exact. Copies that change nothing write nothing.
func TestCopySurvivesRestartAndCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "copy.log")
	s, _ := mustOpen(t, path, manualOpts())
	at := time.Now().Add(time.Hour).UnixMilli()
	s.Set("plain", "p")
	s.SetWith("ttl", "t", SetOptions{At: time.UnixMilli(at)})
	s.SetWith("dst", "will be replaced", SetOptions{TTL: time.Hour})

	before := s.Stats().LogBytes
	s.Copy("ttl", "dst", true)
	want := aol.RecordSize("dst", aol.SetExpireValue(at, "t"))
	if grew := s.Stats().LogBytes - before; grew != want {
		t.Fatalf("copy grew the log by %d bytes, want one SETEX of %d", grew, want)
	}
	before = s.Stats().LogBytes
	s.Copy("plain", "plain2", false)
	if grew := s.Stats().LogBytes - before; grew != aol.RecordSize("plain2", "p") {
		t.Fatalf("copy grew the log by %d bytes, want one SET", grew)
	}

	// None of these write anything.
	before = s.Stats().LogBytes
	s.Copy("missing", "x", true)
	s.Copy("plain", "plain2", false)
	s.Copy("plain", "plain", true)
	if s.Stats().LogBytes != before {
		t.Fatal("a copy that changed nothing grew the log")
	}
	live := s.Stats().LiveBytes
	s.Close()

	check := func(s *Store, when string) {
		t.Helper()
		vals, _ := s.MGet([]string{"plain", "plain2", "ttl", "dst"})
		if vals[0] != "p" || vals[1] != "p" || vals[2] != "t" || vals[3] != "t" {
			t.Errorf("%s: values = %q", when, vals)
		}
		for _, k := range []string{"ttl", "dst"} {
			if got, has, _ := s.Deadline(k); !has || got.UnixMilli() != at {
				t.Errorf("%s: %s deadline = %v, %v; want %d", when, k, got.UnixMilli(), has, at)
			}
		}
		if _, has, _ := s.Deadline("plain2"); has {
			t.Errorf("%s: plain2 has a deadline", when)
		}
		if s.Len() != 4 {
			t.Errorf("%s: %d keys, want 4", when, s.Len())
		}
	}

	s, info := mustOpen(t, path, manualOpts())
	check(s, "after restart")
	if got := s.Stats().LiveBytes; got != live {
		t.Errorf("LiveBytes after replay = %d, before close %d", got, live)
	}
	// plain, ttl, dst, and the two copies.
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

// A crash part way through writing a copy leaves the destination as it
// was, and the source is never touched.
func TestCopyCrashLeavesDestinationAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crash.log")
	s, _ := mustOpen(t, path, manualOpts())
	s.SetWith("config:v2", "new settings", SetOptions{TTL: time.Hour})
	s.Set("config:live", "old settings")
	good := s.Stats().LogBytes
	s.Copy("config:v2", "config:live", true)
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
		vals, _ := s.MGet([]string{"config:v2", "config:live"})
		_, srcTTL, _ := s.TTL("config:v2")
		_, dstTTL, _ := s.TTL("config:live")
		s.Close()
		if vals[0] != "new settings" || vals[1] != "old settings" || !srcTTL || dstTTL ||
			info.TornBytes != cut-good {
			t.Fatalf("cut at %d of %d: values %q, ttl src=%v dst=%v, torn %d",
				cut, end, vals, srcTTL, dstTTL, info.TornBytes)
		}
	}
	os.WriteFile(path, full, 0o644)
	s, _ = mustOpen(t, path, manualOpts())
	defer s.Close()
	if v, _ := s.Get("config:live"); v != "new settings" {
		t.Fatalf("full log: config:live = %q", v)
	}
	if _, has, _ := s.TTL("config:live"); !has {
		t.Fatal("full log: the copy lost its expiry")
	}
}

// Many callers race to COPY their own key onto one name without REPLACE.
// Exactly one wins, the name holds the winner's value, and every source is
// still there.
func TestCopyOneWinner(t *testing.T) {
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
			ok, err := s.Copy("claim"+strconv.Itoa(c), "leader", false)
			if err != nil {
				t.Error(err)
			}
			won[c] = ok
		}(c)
	}
	wg.Wait()
	winner := -1
	for c, ok := range won {
		if !s.Exists("claim" + strconv.Itoa(c)) {
			t.Errorf("caller %d's source is gone", c)
		}
		if ok {
			if winner >= 0 {
				t.Fatalf("callers %d and %d both won", winner, c)
			}
			winner = c
		}
	}
	if winner < 0 {
		t.Fatal("nobody won")
	}
	if v, _ := s.Get("leader"); v != strconv.Itoa(winner) || s.Len() != callers+1 {
		t.Fatalf("leader = %q, winner %d, %d keys", v, winner, s.Len())
	}
}
