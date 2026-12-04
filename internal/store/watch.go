package store

import "errors"

// Watching keys (WATCH)
//
// A transaction holds the write lock while it runs, but a client usually
// decides what to put in it after reading something first: read a balance,
// check it's big enough, then queue the transfer. Between that read and
// EXEC another client can change the balance, and the transfer would run
// on a number that's no longer true. WATCH closes that gap the way Redis
// does: it doesn't lock anything, it just notices. If any watched key was
// changed after it was watched, EXEC runs nothing, and the client reads
// again and retries.
//
// How the store notices: it keeps a version number for every key that at
// least one Watch is looking at, and nothing for any other key. apply bumps
// it on every write that touches the key (SET, DEL, EXPIRE, PERSIST, each
// key in a batch), whether the write comes from a plain command, MSET, or
// another client's transaction.
// A Watch remembers the version it saw for each of its keys, and Changed
// compares. Writing the same value back still counts as a change, the same
// as Redis.
//
// A key that runs out of time is not written to, so the version alone
// misses it. A Watch also remembers whether each key was live when it was
// watched, and Changed treats a key that was live then and isn't now as
// changed. A key that had already expired when it was watched is gone
// either way, so its expiry isn't a change. The same check covers CLEAR:
// every watched key that existed is gone afterwards, and the only way back
// is a write, which bumps the version. So CLEAR needs no hook of its own.
//
// Watches have to be released (Release), or their keys stay in the version
// map. The engine releases a session's watch on EXEC, DISCARD, UNWATCH and
// when the client disconnects.

// MaxWatchedKeys is the most keys one Watch can hold. Each costs memory in
// the store until it's released, so one client can't grow it without end.
const MaxWatchedKeys = 10000

// ErrTooManyWatched is returned by Add when a Watch would go over
// MaxWatchedKeys.
var ErrTooManyWatched = errors.New("too many watched keys")

// watchedKey is the store's record of one key that is being watched.
type watchedKey struct {
	refs    int    // how many Watches hold it
	version uint64 // bumped on every write to the key
}

// seenKey is what a Watch saw when it started watching a key.
type seenKey struct {
	version uint64
	live    bool
}

// Watch is a set of keys a client is watching. It's not safe to use from
// more than one goroutine; each client has its own.
type Watch struct {
	s    *Store
	keys map[string]seenKey
}

// NewWatch starts an empty Watch on s.
func (s *Store) NewWatch() *Watch {
	return &Watch{s: s, keys: map[string]seenKey{}}
}

// Add starts watching keys. Watching a key twice keeps what was seen the
// first time, so a change in between still counts. Nothing is added if any
// key is empty or the Watch would go over MaxWatchedKeys.
func (w *Watch) Add(keys ...string) error {
	fresh := 0
	seen := map[string]bool{}
	for _, k := range keys {
		if k == "" {
			return ErrEmptyKey
		}
		if _, ok := w.keys[k]; !ok && !seen[k] {
			seen[k] = true
			fresh++
		}
	}
	if len(w.keys)+fresh > MaxWatchedKeys {
		return ErrTooManyWatched
	}
	s := w.s
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.nowMs()
	for _, k := range keys {
		if _, ok := w.keys[k]; ok {
			continue
		}
		wk := s.watched[k]
		if wk == nil {
			wk = &watchedKey{}
			s.watched[k] = wk
		}
		wk.refs++
		_, present := s.data.Get(k)
		w.keys[k] = seenKey{version: wk.version, live: present && !s.expired(k, now)}
	}
	return nil
}

// Len is how many keys w is watching.
func (w *Watch) Len() int { return len(w.keys) }

// Release stops watching every key. It's safe to call more than once, and
// w can be used again with Add afterwards.
func (w *Watch) Release() {
	if len(w.keys) == 0 {
		return
	}
	s := w.s
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range w.keys {
		if wk := s.watched[k]; wk != nil {
			if wk.refs--; wk.refs <= 0 {
				delete(s.watched, k)
			}
		}
	}
	w.keys = map[string]seenKey{}
}

// Changed reports whether any key w watches was written to, or ran out of
// time, since it was watched. Called on the tx Store inside Atomically, the
// answer can't go stale before the transaction runs, since nobody else can
// write until it's over; that's how EXEC uses it.
func (s *Store) Changed(w *Watch) bool {
	if w.s.state != s.state {
		panic("store: Changed called with a Watch from another store")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := s.nowMs()
	for k, seen := range w.keys {
		if wk := s.watched[k]; wk == nil || wk.version != seen.version {
			return true
		}
		if seen.live {
			if _, present := s.data.Get(k); !present || s.expired(k, now) {
				return true
			}
		}
	}
	return false
}

// touch bumps key's version if anyone is watching it. Caller holds the
// write lock.
func (s *Store) touch(key string) {
	if wk := s.watched[key]; wk != nil {
		wk.version++
	}
}

// watchedCount is how many keys are being watched, by anyone. For INFO.
func (s *Store) watchedCount() int { return len(s.watched) }
