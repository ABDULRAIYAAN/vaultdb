package store

import (
	"errors"

	"github.com/ABDULRAIYAAN/vaultdb/internal/aol"
)

// Renaming keys
//
// Rename moves a key's value, and its deadline if it has one, to a new name
// (RENAME, RENAMENX). It is a delete and a set that have to happen
// together, and it gets the same all-or-nothing treatment as MSET:
//
//   - In memory, it runs under one write lock, so no other client ever sees
//     the value under both names, or under neither.
//   - On disk, the DEL of the old name and the SET (or SETEX) of the new one
//     go to the log as one OpBatch record. Written as two records, a crash
//     between them could leave the value under both names, or, written the
//     other way round, lose it entirely.
//
// No new record type is needed: replay unpacks the batch and applies the two
// changes with the code that already handles them.

// ErrNoSuchKey is returned by Rename when the key to rename is missing or
// expired. It is an error rather than a false, like Redis, because there is
// nothing sensible to rename.
var ErrNoSuchKey = errors.New("no such key")

// Rename moves key's value and deadline to newKey, replacing whatever
// newKey held (value and deadline both), and reports whether it did. With
// onlyIfMissing (RENAMENX) it does nothing and reports false if newKey
// already exists.
//
// Renaming a key to itself writes nothing: it reports true, or false with
// onlyIfMissing (the new name exists, since it is the old one), the same as
// Redis.
//
// A value close to the size limit can be too big for the batch that holds
// it together with both names and its deadline. Then nothing is written and
// the error is aol.ErrTooLarge, rather than splitting the rename into two
// records that a crash could separate.
func (s *Store) Rename(key, newKey string, onlyIfMissing bool) (bool, error) {
	if key == "" || newKey == "" {
		return false, ErrEmptyKey
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.liveLocked(key) {
		return false, ErrNoSuchKey
	}
	if key == newKey {
		return !onlyIfMissing, nil
	}
	// liveLocked also frees an expired newKey, which then counts as missing.
	if s.liveLocked(newKey) && onlyIfMissing {
		return false, nil
	}

	v, _ := s.data.Get(key)
	set := aol.Record{Op: aol.OpSet, Key: newKey, Value: v}
	if at, ok := s.expires[key]; ok {
		set = aol.Record{Op: aol.OpSetExpire, Key: newKey, Value: aol.SetExpireValue(at, v)}
	}
	// The DEL goes first. Either order gives the same result, since the two
	// keys differ, but this way a reader of the log sees the move in the
	// order it reads naturally.
	batch, err := aol.BatchValue([]aol.Record{{Op: aol.OpDelete, Key: key}, set})
	if err != nil {
		return false, err
	}
	if err := s.write(aol.Record{Op: aol.OpBatch, Value: batch}); err != nil {
		return false, err
	}
	return true, nil
}
