package store

import (
	"errors"

	"github.com/ABDULRAIYAAN/vaultdb/internal/aol"
)

// Copying keys
//
// Copy puts a copy of a key's value, and its deadline if it has one, under a
// second name (COPY). Unlike Rename, the source stays where it is, so only
// one key changes and the whole copy is a single log record: a SET of the
// destination, or a SETEX carrying the source's absolute deadline, so the
// copy expires at the same moment as the original rather than starting a
// fresh countdown.
//
// A plain SET already clears any deadline the destination had (see apply),
// so with replace the old destination is gone, value and expiry both,
// without a separate DEL record.

// ErrSameKey is returned by Copy when the source and destination are the
// same key. Redis treats this as an error too: there is nothing to copy.
var ErrSameKey = errors.New("source and destination are the same key")

// Copy stores a copy of key's value and deadline under dst, and reports
// whether it did. It reports false, writing nothing, if key is missing or
// expired, or if dst already exists and replace is false. An expired dst
// counts as missing. With replace, whatever dst held is overwritten,
// including its deadline.
func (s *Store) Copy(key, dst string, replace bool) (bool, error) {
	if key == "" || dst == "" {
		return false, ErrEmptyKey
	}
	if key == dst {
		return false, ErrSameKey
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.liveLocked(key) {
		return false, nil
	}
	// liveLocked also frees an expired dst, which then counts as missing.
	if s.liveLocked(dst) && !replace {
		return false, nil
	}

	v, _ := s.data.Get(key)
	rec := aol.Record{Op: aol.OpSet, Key: dst, Value: v}
	if at, ok := s.expires[key]; ok {
		rec = aol.Record{Op: aol.OpSetExpire, Key: dst, Value: aol.SetExpireValue(at, v)}
	}
	if err := s.write(rec); err != nil {
		return false, err
	}
	return true, nil
}
