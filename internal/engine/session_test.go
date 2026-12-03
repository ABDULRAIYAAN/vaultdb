package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/ABDULRAIYAAN/vaultdb/internal/parser"
	"github.com/ABDULRAIYAAN/vaultdb/internal/store"
)

type step struct{ in, want string }

func runSteps(t *testing.T, s *Session, steps []step) {
	t.Helper()
	for _, st := range steps {
		if got := s.ExecuteLine(st.in); got != st.want {
			t.Errorf("%s\n got: %s\nwant: %s", st.in, got, st.want)
		}
	}
}

func TestMultiExec(t *testing.T) {
	e := New(store.New())
	s := e.NewSession()
	runSteps(t, s, []step{
		{`MSET from 100 to 0`, `OK`},
		{`MULTI`, `OK`},
		{`DECRBY from 30`, `QUEUED`},
		{`INCRBY to 30`, `QUEUED`},
		{`multi`, `(error) MULTI calls can't be nested`}, // doesn't end or spoil it
		{``, ``},
		{`MGET from to`, `QUEUED`},
		{`RENAME missing x`, `QUEUED`}, // fails when it runs, not when queued
		{`SET greeting "hello world"`, `QUEUED`},
		{`exec`, "1) (integer) 70\n2) (integer) 30\n3) 1) \"70\"\n   2) \"30\"\n4) (error) no such key\n5) OK"},
		{`GET greeting`, `"hello world"`},
		{`EXEC`, `(error) EXEC without MULTI`},
		{`DISCARD`, `(error) DISCARD without MULTI`},
		{`MULTI extra`, `(error) usage: MULTI`},
	})
	if s.InTransaction() {
		t.Fatal("still in a transaction after EXEC")
	}
}

func TestMultiSeesItsOwnWrites(t *testing.T) {
	s := New(store.New()).NewSession()
	runSteps(t, s, []step{
		{`MULTI`, `OK`},
		{`SET k 1`, `QUEUED`},
		{`INCR k`, `QUEUED`},
		{`APPEND k 0`, `QUEUED`},
		{`GET k`, `QUEUED`},
		{`EXPIRE k 100`, `QUEUED`},
		{`TTL k`, `QUEUED`},
		{`EXEC`, "1) OK\n2) (integer) 2\n3) (integer) 2\n4) \"20\"\n5) (integer) 1\n6) (integer) 100"},
	})
}

func TestDiscard(t *testing.T) {
	s := New(store.New()).NewSession()
	runSteps(t, s, []step{
		{`SET k before`, `OK`},
		{`MULTI`, `OK`},
		{`SET k after`, `QUEUED`},
		{`DEL k`, `QUEUED`},
		{`DISCARD`, `OK`},
		{`GET k`, `"before"`},
		{`MULTI`, `OK`},
		{`EXEC`, `(empty)`},
	})
}

// A command that is wrong before it runs spoils the whole transaction, so
// EXEC runs none of it rather than the part that happened to be right.
func TestRefusedCommandAbortsExec(t *testing.T) {
	const discarded = " (the transaction will be discarded)"
	const abort = "(error) EXECABORT the transaction was discarded because a command in it was refused"
	for _, bad := range []step{
		{`FLY away`, `(error) unknown command "FLY", type HELP for the list` + discarded},
		{`SET k "unclosed`, `(error) unclosed quote` + discarded},
		{`SELECT * FROM t`, `(error) SQL can't be used inside MULTI` + discarded},
		{`VADD docs a "[1, 2]"`, `(error) VADD can't be used inside MULTI` + discarded},
		{`CLEAR`, `(error) CLEAR can't be used inside MULTI` + discarded},
		{`COMPACT`, `(error) COMPACT can't be used inside MULTI` + discarded},
	} {
		s := New(store.New()).NewSession()
		runSteps(t, s, []step{
			{`SET k before`, `OK`},
			{`MULTI`, `OK`},
			{`SET k after`, `QUEUED`},
			bad,
			{`SET j x`, `QUEUED`}, // still queuing afterwards, like Redis
			{`EXEC`, abort},
			{`GET k`, `"before"`},
			{`EXISTS j`, `(integer) 0`},
		})
	}
}

func TestManagedKeysInMulti(t *testing.T) {
	s := New(store.New()).NewSession()
	runSteps(t, s, []step{
		{`MULTI`, `OK`},
		{`SET sql:students x`, `QUEUED`},
		{`SET ok 1`, `QUEUED`},
		{`EXEC`, "1) " + managedError + "\n2) OK"},
		{`EXISTS sql:students`, `(integer) 0`},
	})
}

func TestMultiQueueLimit(t *testing.T) {
	s := New(store.New()).NewSession()
	s.ExecuteLine("MULTI")
	for i := 0; i < MaxQueued; i++ {
		if got := s.ExecuteLine("INCR n"); got != "QUEUED" {
			t.Fatalf("command %d: %s", i, got)
		}
	}
	if got := s.ExecuteLine("INCR n"); !strings.Contains(got, "at most") {
		t.Fatalf("one over the limit: %s", got)
	}
	if got := s.ExecuteLine("EXEC"); !strings.HasPrefix(got, "(error) EXECABORT") {
		t.Fatalf("EXEC after the limit: %s", got)
	}
}

// Every command that can be queued is one Execute knows, so none of them
// gets "unknown command" when EXEC runs it.
func TestTxCommandsAreKnown(t *testing.T) {
	e := New(store.New())
	for name := range txCommands {
		if got := e.Execute(parser.Command{Name: name}); strings.Contains(got, "unknown command") {
			t.Errorf("%s is queueable but Execute says: %s", name, got)
		}
	}
}

// Sessions are separate: one client's MULTI doesn't queue another's
// commands, and a transaction's writes all reach the log together.
func TestSessionsAreSeparateAndExecPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tx.log")
	st, _, err := store.Open(path, store.Options{Sync: true})
	if err != nil {
		t.Fatal(err)
	}
	e := New(st)
	a, b := e.NewSession(), e.NewSession()
	runSteps(t, a, []step{{`MULTI`, `OK`}, {`SET x 1`, `QUEUED`}})
	runSteps(t, b, []step{{`SET y 2`, `OK`}, {`GET x`, `(nil)`}})
	before := st.Stats().LogBytes
	runSteps(t, a, []step{{`SET z 3`, `QUEUED`}, {`EXEC`, "1) OK\n2) OK"}})
	if st.Stats().LogBytes == before {
		t.Fatal("EXEC wrote nothing to the log")
	}
	st.Close()

	st, _, err = store.Open(path, store.Options{Sync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	runSteps(t, New(st).NewSession(), []step{{`MGET x y z`, "1) \"1\"\n2) \"2\"\n3) \"3\""}})
}
