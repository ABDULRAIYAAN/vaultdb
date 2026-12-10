package engine

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ABDULRAIYAAN/vaultdb/internal/aol"
	"github.com/ABDULRAIYAAN/vaultdb/internal/store"
)

// table is how a one-column, one-row SELECT reply looks.
func table(col, val string) string {
	w := len(col)
	if len(val) > w {
		w = len(val)
	}
	line := "+" + strings.Repeat("-", w+2) + "+"
	return fmt.Sprintf("%s\n| %-*s |\n%s\n| %-*s |\n%s\n(1 row)", line, w, col, line, w, val, line)
}

// SQL statements queue and run like any other command, mixed with
// key-value commands, and each one sees what the earlier ones did.
func TestMultiWithSQL(t *testing.T) {
	s := New(store.New()).NewSession()
	runSteps(t, s, []step{
		{`CREATE TABLE stock (item TEXT PRIMARY KEY, qty INT)`, `OK, table stock created`},
		{`INSERT INTO stock VALUES ('pen', 10), ('ink', 3)`, `OK, 2 rows inserted`},
		{`MULTI`, `OK`},
		{`CREATE TABLE orders (id INT PRIMARY KEY, item TEXT, n INT)`, `QUEUED`},
		{`INSERT INTO orders VALUES (1, 'pen', 2)`, `QUEUED`},
		{`UPDATE stock SET qty = 8 WHERE item = 'pen'`, `QUEUED`},
		{`INCR orders:count`, `QUEUED`},
		{`SELECT qty FROM stock WHERE item = 'pen'`, `QUEUED`},
		{`explain SELECT * FROM orders WHERE id = 1`, `QUEUED`},
		{`EXEC`, strings.Join([]string{
			"1) OK, table orders created",
			"2) OK, 1 row inserted",
			"3) OK, 1 row updated",
			"4) (integer) 1",
			"5) " + strings.ReplaceAll(table("qty", "8"), "\n", "\n   "),
			"6) 1. lookup orders by primary key: id = 1 (1 key)",
			"   2. filter rows: id = 1",
		}, "\n")},
		{`SELECT COUNT(*) FROM orders`, table("count", "1")},
		{`SELECT qty FROM stock WHERE item = 'pen'`, table("qty", "8")},
	})
}

// A statement that fails when it runs (a missing table, a duplicate key)
// gets an error in its slot, and the rest of the group still runs, the
// same as a key-value command that fails.
func TestSQLRunTimeErrorInMulti(t *testing.T) {
	s := New(store.New()).NewSession()
	runSteps(t, s, []step{
		{`CREATE TABLE t (id INT PRIMARY KEY)`, `OK, table t created`},
		{`INSERT INTO t VALUES (1)`, `OK, 1 row inserted`},
		{`MULTI`, `OK`},
		{`INSERT INTO t VALUES (2)`, `QUEUED`},
		{`INSERT INTO missing VALUES (1)`, `QUEUED`}, // only known to be wrong when it runs
		{`INSERT INTO t VALUES (3), (1)`, `QUEUED`},  // row 2 clashes, so row 1 must not stay
		{`INSERT INTO t VALUES (4)`, `QUEUED`},
		{`EXEC`, "1) OK, 1 row inserted\n" +
			"2) (error) table missing does not exist\n" +
			"3) (error) row 2: a row with id = 1 already exists\n" +
			"4) OK, 1 row inserted"},
		{`SELECT COUNT(*) FROM t`, table("count", "3")},
		{`SELECT COUNT(*) FROM t WHERE id = 3`, table("count", "0")},
	})
}

// When a statement fails part way through its writes, the savepoint takes
// back the ones it already made: the row before the bad one, its index
// entry, and the automatic row id. Commands before and after it are kept,
// in memory and in the log.
func TestSQLStatementRollsBackItsOwnWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a value over the 64 MB record limit")
	}
	path := filepath.Join(t.TempDir(), "sqltx.log")
	st, _, err := store.Open(path, store.Options{Sync: true})
	if err != nil {
		t.Fatal(err)
	}
	s := New(st).NewSession()
	runSteps(t, s, []step{
		{`CREATE TABLE notes (tag TEXT, body TEXT)`, `OK, table notes created`},
		{`CREATE INDEX by_tag ON notes (tag)`, `OK, index by_tag created on notes (tag) with 0 entries`},
		{`MULTI`, `OK`},
		{`SET before 1`, `QUEUED`},
		{`INSERT INTO notes VALUES ('a', 'small'), ('b', '` + strings.Repeat("x", aol.MaxFieldSize) + `')`, `QUEUED`},
		{`SET after 1`, `QUEUED`},
		{`EXEC`, "1) OK\n2) (error) " + aol.ErrTooLarge.Error() + "\n3) OK"},
	})
	check := func(s *Session) {
		t.Helper()
		runSteps(t, s, []step{
			{`SELECT COUNT(*) FROM notes`, table("count", "0")},
			{`KEYS sql:*`, `1) "sql:schema:notes"`}, // no row, index entry or row id left
			{`MGET before after`, "1) \"1\"\n2) \"1\""},
		})
	}
	check(s)
	st.Close()

	st, _, err = store.Open(path, store.Options{Sync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s = New(st).NewSession()
	check(s)
	// The automatic row id starts again from 1.
	runSteps(t, s, []step{
		{`INSERT INTO notes VALUES ('a', 'first')`, `OK, 1 row inserted`},
		{`GET sql:seq:notes`, `"1"`},
	})
}

// A whole group of SQL statements reaches the log together, and a
// restart brings back all of it.
func TestSQLInMultiPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sqltx.log")
	st, _, err := store.Open(path, store.Options{Sync: true})
	if err != nil {
		t.Fatal(err)
	}
	s := New(st).NewSession()
	runSteps(t, s, []step{
		{`MULTI`, `OK`},
		{`CREATE TABLE a (id INT PRIMARY KEY, v TEXT)`, `QUEUED`},
		{`CREATE INDEX by_v ON a (v)`, `QUEUED`},
		{`INSERT INTO a VALUES (1, 'x'), (2, 'y'), (3, 'x')`, `QUEUED`},
		{`DELETE FROM a WHERE id = 2`, `QUEUED`},
		{`EXEC`, "1) OK, table a created\n2) OK, index by_v created on a (v) with 0 entries\n3) OK, 3 rows inserted\n4) OK, 1 row deleted"},
	})
	st.Close()

	st, _, err = store.Open(path, store.Options{Sync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	runSteps(t, New(st).NewSession(), []step{
		{`SELECT COUNT(*) FROM a WHERE v = 'x'`, table("count", "2")},
		{`EXPLAIN SELECT * FROM a WHERE v = 'x'`, "1. lookup a by index by_v: v = 'x' (1 value)\n2. filter rows: v = 'x'"},
	})
}

// WATCH covers SQL too: if a watched key changed, none of the queued
// statements run.
func TestWatchWithSQL(t *testing.T) {
	e := New(store.New())
	a, b := e.NewSession(), e.NewSession()
	runSteps(t, a, []step{
		{`CREATE TABLE t (id INT PRIMARY KEY)`, `OK, table t created`},
		{`SET version 1`, `OK`},
		{`WATCH version`, `OK`},
		{`MULTI`, `OK`},
		{`INSERT INTO t VALUES (1)`, `QUEUED`},
	})
	runSteps(t, b, []step{{`INCR version`, `(integer) 2`}})
	runSteps(t, a, []step{
		{`EXEC`, `(nil)`},
		{`SELECT COUNT(*) FROM t`, table("count", "0")},
	})
}

// Plain INSERTs and INSERTs inside MULTI race for the same primary keys.
// Each key must be inserted exactly once: a transaction must never land
// between another client's "is this key free?" check and its write.
func TestSQLInMultiDoesNotInterleaveWithStatements(t *testing.T) {
	e := New(store.New())
	if got := e.ExecuteLine(`CREATE TABLE t (id INT PRIMARY KEY, who TEXT)`); got != `OK, table t created` {
		t.Fatal(got)
	}
	const keys, workers = 5000, 8
	var mu sync.Mutex
	wins := map[int]int{}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			s := e.NewSession()
			defer s.Close()
			for k := 0; k < keys; k++ {
				ins := fmt.Sprintf(`INSERT INTO t VALUES (%d, 'w%d')`, k, w)
				var reply string
				if w%2 == 0 {
					reply = s.ExecuteLine(ins)
				} else {
					s.ExecuteLine(`MULTI`)
					s.ExecuteLine(`SET touched yes`)
					s.ExecuteLine(ins)
					reply = s.ExecuteLine(`EXEC`)
				}
				if strings.Contains(reply, "1 row inserted") {
					mu.Lock()
					wins[k]++
					mu.Unlock()
				}
			}
		}(w)
	}
	wg.Wait()
	for k := 0; k < keys; k++ {
		if wins[k] != 1 {
			t.Errorf("key %d was inserted %d times", k, wins[k])
		}
	}
	if got := e.ExecuteLine(`SELECT COUNT(*) FROM t`); got != table("count", fmt.Sprint(keys)) {
		t.Errorf("row count:\n%s", got)
	}
}
