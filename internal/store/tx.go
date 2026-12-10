package store

import (
	"errors"
	"time"

	"github.com/ABDULRAIYAAN/vaultdb/internal/aol"
	"github.com/ABDULRAIYAAN/vaultdb/internal/btree"
)

// Transactions
//
// Atomically runs a group of commands as one unit, which is what MULTI/EXEC
// is built on. It holds the write lock for the whole group and hands the
// caller a second Store over the same data (tx) whose lock does nothing,
// so every ordinary method (Set, IncrBy, Rename, ...) works inside it
// unchanged. Three things are different while it runs:
//
//   - Writes don't go to the log one by one. Each is applied to memory, so
//     later commands in the group see it, and its record is kept back. At
//     the end all of them go to the log as one OpBatch record (or a plain
//     record if there is only one), so a crash keeps the whole group or
//     none of it, the same guarantee MSET has.
//   - Before each change, the old value and deadline of the key it touches
//     are saved. If the final log write fails (disk full, or the group adds
//     up to more than a batch can hold), they are put back, so memory never
//     holds a change the log doesn't, and the group leaves no trace.
//   - The clock is frozen at the moment the group starts. Every command in
//     it sees the same "now", so a key can't expire half way through, and
//     EXPIRE k 10 in the first command and TTL k in the last agree.
//
// No other client can read or write while the group runs, because it holds
// the write lock. That keeps groups short in practice: they are a handful
// of commands queued by MULTI, not long-running work.

// ErrTxEnded is the panic value when a tx Store is used after Atomically
// has returned. Without the check it would read and write with no lock.
var ErrTxEnded = errors.New("store: transaction used after it ended")

// ErrInTx is returned by Compact inside a transaction. Rewriting the log
// then would save changes the transaction might still undo.
var ErrInTx = errors.New("can't compact inside a transaction")

// txState is one running transaction.
type txState struct {
	recs []aol.Record // changes waiting for the log, in order, never a batch
	undo []undoEntry  // how to put memory back, applied last to first
}

// undoEntry is what one change replaced: either one key's old value and
// deadline, or, for a CLEAR, the whole data set.
type undoEntry struct {
	key         string
	value       string
	existed     bool
	deadline    int64
	hasDeadline bool

	cleared   bool
	data      *btree.BTree
	expires   map[string]int64
	liveBytes int64
}

// txLock is the lock of a tx Store. The real lock is already held, so it
// does nothing, except refuse to be used once the transaction is over.
type txLock struct {
	st *state
	tx *txState
}

func (l txLock) check() {
	if l.st.tx != l.tx {
		panic(ErrTxEnded)
	}
}

func (l txLock) Lock()    { l.check() }
func (l txLock) Unlock()  {}
func (l txLock) RLock()   { l.check() }
func (l txLock) RUnlock() {}

// Atomically runs fn as one transaction. fn gets tx, a Store to do its
// reads and writes through; it must not keep tx or use it after returning,
// or use s itself (that would wait forever for the lock fn's group holds).
//
// A command inside fn that fails on its own (a missing key for RENAME, a
// value that isn't a number for INCR) just reports its error to fn, like
// it would outside a transaction, and the others still happen. That's how
// Redis's EXEC works too. The error Atomically returns is about the group
// as a whole: if it isn't nil, the log write at the end failed and nothing
// fn did was kept, in memory or on disk.
//
// Called on a tx Store, Atomically joins the transaction that is already
// running: fn gets the same tx, its changes are kept or undone with the
// rest of that group, and it returns nil. That lets code that wants to be
// atomic on its own (a SQL statement) run unchanged inside MULTI. Starting
// a second transaction there instead would take over the first one's
// bookkeeping and leave it unable to commit or roll back.
func (s *Store) Atomically(fn func(tx *Store)) (err error) {
	if l, ok := s.mu.(txLock); ok {
		l.check()
		fn(s)
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	t := &txState{}
	frozen := s.now()
	clock := s.now
	s.tx = t
	s.now = func() time.Time { return frozen }
	done := false
	defer func() {
		// Also runs if fn panics, so the store is never left half changed
		// or stuck in transaction mode.
		s.tx = nil
		s.now = clock
		if !done {
			s.rollbackLocked(t)
		}
	}()

	fn(&Store{mu: txLock{st: s.state, tx: t}, state: s.state})

	s.tx = nil
	if err := s.commitLocked(t.recs); err != nil {
		return err
	}
	done = true
	s.now = clock
	// The same housekeeping write does after each record, once for the
	// whole group.
	s.reapSomeLocked()
	if s.shouldAutoCompact() {
		s.lastCompactErr = s.compactLocked()
	}
	return nil
}

// stageLocked applies r to memory and keeps it for the log, saving what it
// replaces first. It's write's job inside a transaction. A batch (from
// MSET, RENAME, DEL k1 k2...) is taken apart, since a batch can't hold
// another batch and the whole group becomes one batch at the end anyway.
func (s *Store) stageLocked(r aol.Record) error {
	// The same size check the log does on Append, so a command that would
	// fail outside a transaction fails inside one too, instead of sinking
	// the whole group at the end.
	if s.log != nil && (len(r.Key) > aol.MaxFieldSize || len(r.Value) > aol.MaxFieldSize) {
		return aol.ErrTooLarge
	}
	recs := []aol.Record{r}
	if r.Op == aol.OpBatch {
		var err error
		if recs, err = aol.SplitBatch(r.Value); err != nil {
			return err
		}
	}
	t := s.tx
	for _, sub := range recs {
		if sub.Op == aol.OpClear {
			// apply would empty the tree in place, and the old one is
			// needed to undo. Swap in new, empty ones instead.
			t.undo = append(t.undo, undoEntry{cleared: true, data: s.data, expires: s.expires, liveBytes: s.liveBytes})
			s.data = btree.New(btree.DefaultDegree)
			s.expires = map[string]int64{}
			s.liveBytes = int64(aol.FileHeaderSize)
		} else {
			u := undoEntry{key: sub.Key}
			u.value, u.existed = s.data.Get(sub.Key)
			u.deadline, u.hasDeadline = s.expires[sub.Key]
			t.undo = append(t.undo, u)
			s.apply(sub)
		}
		t.recs = append(t.recs, sub)
	}
	return nil
}

// rollbackLocked puts memory back the way it was before t started.
func (s *Store) rollbackLocked(t *txState) {
	s.undoLocked(t, 0)
}

// undoLocked puts memory back the way it was when t had n undo entries,
// newest change first, and forgets the entries it used.
func (s *Store) undoLocked(t *txState, n int) {
	for i := len(t.undo) - 1; i >= n; i-- {
		u := t.undo[i]
		if u.cleared {
			s.data, s.expires, s.liveBytes = u.data, u.expires, u.liveBytes
			continue
		}
		s.drop(u.key)
		if u.existed {
			s.data.Set(u.key, u.value)
			s.liveBytes += aol.RecordSize(u.key, u.value)
			if u.hasDeadline {
				s.setDeadline(u.key, u.deadline)
			}
		}
	}
	t.undo = t.undo[:n]
}

// commitLocked writes a transaction's records to the log as one record.
// Memory already has them. An in-memory store has nothing to write.
func (s *Store) commitLocked(recs []aol.Record) error {
	if s.log == nil || len(recs) == 0 {
		return nil
	}
	if len(recs) == 1 {
		return s.log.Append(recs[0])
	}
	v, err := aol.BatchValue(recs)
	if err != nil {
		return err
	}
	return s.log.Append(aol.Record{Op: aol.OpBatch, Value: v})
}

// Savepoints
//
// A command inside a transaction that fails on its own leaves the rest of
// the group running. That's fine for key-value commands, which either make
// their one change or none. A SQL statement can make many (an INSERT writes
// a row and its index entries for every row it adds), and if one of those
// fails part way, the statement must not leave the others behind. Savepoint
// marks where the group is, and RollbackTo puts memory back to that mark
// and drops the records staged since, so the statement leaves no trace and
// the commands before and after it are kept.

// Savepoint is a point inside a running transaction to roll back to.
type Savepoint struct {
	tx   *txState
	undo int
	recs int
}

// ErrNotInTx is the panic value when Savepoint is called on a Store that
// isn't the tx Store of a running transaction.
var ErrNotInTx = errors.New("store: savepoint outside a transaction")

// Savepoint marks the current point of the transaction s belongs to. Call
// it only on the tx Store that Atomically hands to fn.
func (s *Store) Savepoint() Savepoint {
	l, ok := s.mu.(txLock)
	if !ok {
		panic(ErrNotInTx)
	}
	l.check()
	return Savepoint{tx: l.tx, undo: len(l.tx.undo), recs: len(l.tx.recs)}
}

// RollbackTo undoes every change made since sp, in memory, and drops their
// records so they never reach the log. Changes before sp are kept. Rolling
// back to the same savepoint again, or to an earlier one afterwards, works;
// a savepoint from another transaction panics.
func (s *Store) RollbackTo(sp Savepoint) {
	l, ok := s.mu.(txLock)
	if !ok || l.tx != sp.tx {
		panic(ErrNotInTx)
	}
	l.check()
	t := l.tx
	if sp.undo > len(t.undo) || sp.recs > len(t.recs) {
		return // already rolled back past this point
	}
	s.undoLocked(t, sp.undo)
	t.recs = t.recs[:sp.recs]
}
