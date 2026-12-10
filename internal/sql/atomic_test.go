package sql

import (
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/ABDULRAIYAAN/vaultdb/internal/aol"
	"github.com/ABDULRAIYAAN/vaultdb/internal/store"
)

func openStore(t *testing.T, path string) (*store.Store, store.OpenInfo) {
	t.Helper()
	st, info, err := store.Open(path, store.Options{Sync: true}) // no auto-compaction
	if err != nil {
		t.Fatal(err)
	}
	return st, info
}

// sqlKeys lists every key SQL has written, to check nothing was left over.
func sqlKeys(st *store.Store) []string {
	pairs, _ := st.Prefix("sql:", 0)
	keys := make([]string, len(pairs))
	for i, kv := range pairs {
		keys[i] = kv.Key
	}
	return keys
}

// Every writing statement reaches the log as one record, however many rows
// and index entries it touches, so a crash keeps all of it or none of it.
func TestWriteStatementIsOneLogRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "atomic.log")
	st, _ := openStore(t, path)
	e := NewExecutor(st)

	var values []string
	for i := 1; i <= 50; i++ {
		tag := "even"
		if i%2 == 1 {
			tag = "odd"
		}
		values = append(values, "("+strconv.Itoa(i)+", '"+tag+"')")
	}
	statements := []string{
		`CREATE TABLE items (id INT PRIMARY KEY, tag TEXT)`,
		`INSERT INTO items VALUES ` + strings.Join(values, ", "), // 50 rows
		`CREATE INDEX by_tag ON items (tag)`,                     // 50 index entries
		`UPDATE items SET tag = 'small' WHERE id <= 10`,          // 10 rows, 20 index changes
		`DELETE FROM items WHERE id > 40`,                        // 10 rows and their entries
		`CREATE TABLE scratch (a INT, b TEXT)`,
		`INSERT INTO scratch VALUES (1, 'x'), (2, 'y'), (3, 'z')`, // rows and the row id counter
		`DROP TABLE scratch`,
	}
	for _, q := range statements {
		mustExec(t, e, q)
	}
	// Reads and failed statements add nothing.
	rows(t, e, `SELECT COUNT(*) FROM items`)
	rows(t, e, `EXPLAIN SELECT * FROM items WHERE tag = 'odd'`)
	if _, err := e.Exec(`INSERT INTO items VALUES (1, 'taken')`); err == nil {
		t.Fatal("duplicate primary key was accepted")
	}
	st.Close()

	st, info := openStore(t, path)
	defer st.Close()
	if info.Records != len(statements) {
		t.Errorf("log records = %d, want %d (one per writing statement)", info.Records, len(statements))
	}
	e = NewExecutor(st)
	want := [][]any{{"even", int64(15)}, {"odd", int64(15)}, {"small", int64(10)}}
	if got := rows(t, e, `SELECT tag, COUNT(*) FROM items WHERE tag IN ('odd', 'even', 'small') GROUP BY tag`); !reflect.DeepEqual(got, want) {
		t.Errorf("after restart: %v, want %v", got, want)
	}
	if got := rows(t, e, `SHOW TABLES`); !reflect.DeepEqual(got, [][]any{{"items"}}) {
		t.Errorf("tables after restart: %v", got)
	}
}

// An INSERT whose second row can't be written leaves no first row, no
// index entry and no used row id, in memory or in the log. Before writing
// statements ran as one transaction, the first row stayed behind.
func TestFailedInsertLeavesNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a value over the 64 MB record limit")
	}
	path := filepath.Join(t.TempDir(), "atomic.log")
	st, _ := openStore(t, path)
	e := NewExecutor(st)
	mustExec(t, e, `CREATE TABLE notes (tag TEXT, body TEXT)`)
	mustExec(t, e, `CREATE INDEX by_tag ON notes (tag)`)
	before := sqlKeys(st)

	_, err := e.Exec(`INSERT INTO notes VALUES ('a', 'small'), ('b', '` + strings.Repeat("x", aol.MaxFieldSize) + `')`)
	if !errors.Is(err, aol.ErrTooLarge) {
		t.Fatalf("err = %v, want %v", err, aol.ErrTooLarge)
	}
	check := func(st *store.Store) {
		t.Helper()
		if got := sqlKeys(st); !reflect.DeepEqual(got, before) {
			t.Errorf("keys = %v, want %v", got, before)
		}
	}
	check(st)
	st.Close()

	st, _ = openStore(t, path)
	defer st.Close()
	check(st)
	e = NewExecutor(st)
	mustExec(t, e, `INSERT INTO notes VALUES ('a', 'first')`)
	if got, _ := st.Get("sql:seq:notes"); got != "1" {
		t.Errorf("row id = %q, want 1", got)
	}
}

// Each row fits in a record, but the statement as a whole is more than one
// batch record can hold. It is refused as a whole instead of half saved.
func TestStatementTooLargeForOneRecord(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a statement over the 64 MB record limit")
	}
	path := filepath.Join(t.TempDir(), "atomic.log")
	st, _ := openStore(t, path)
	e := NewExecutor(st)
	mustExec(t, e, `CREATE TABLE blobs (id INT PRIMARY KEY, body TEXT)`)
	half := strings.Repeat("x", aol.MaxFieldSize/2)

	_, err := e.Exec(`INSERT INTO blobs VALUES (1, '` + half + `'), (2, '` + half + `')`)
	if !errors.Is(err, aol.ErrTooLarge) || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("err = %v, want a refusal wrapping %v", err, aol.ErrTooLarge)
	}
	if got := rows(t, e, `SELECT COUNT(*) FROM blobs`); !reflect.DeepEqual(got, [][]any{{int64(0)}}) {
		t.Errorf("rows in memory after the refusal: %v", got)
	}
	st.Close()

	st, info := openStore(t, path)
	defer st.Close()
	if info.Records != 1 {
		t.Errorf("log records = %d, want 1 (only CREATE TABLE)", info.Records)
	}
	// The store still takes writes after a refused statement.
	e = NewExecutor(st)
	mustExec(t, e, `INSERT INTO blobs VALUES (1, 'small')`)
}
