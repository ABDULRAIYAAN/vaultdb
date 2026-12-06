package engine

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ABDULRAIYAAN/vaultdb/internal/parser"
	"github.com/ABDULRAIYAAN/vaultdb/internal/store"
)

func run(t *testing.T, e *Engine, line string) string {
	t.Helper()
	cmd, err := parser.Parse(line)
	if err != nil {
		t.Fatalf("Parse(%q): %v", line, err)
	}
	return e.Execute(cmd)
}

func TestSession(t *testing.T) {
	e := New(store.New())
	steps := []struct{ in, want string }{
		{`GET name`, `(nil)`},
		{`SET name raiyaan`, `OK`},
		{`GET name`, `"raiyaan"`},
		{`SET bio "CS student at Taylor's"`, `OK`},
		{`GET bio`, `"CS student at Taylor's"`},
		{`EXISTS name`, `(integer) 1`},
		{`COUNT`, `(integer) 2`},
		{`KEYS`, "1) \"bio\"\n2) \"name\""},
		{`DEL name`, `(integer) 1`},
		{`DEL name`, `(integer) 0`},
		{`EXISTS name`, `(integer) 0`},
		{`CLEAR`, `OK`},
		{`KEYS`, `(empty)`},
		{`INFO`, "mode: in-memory (nothing saved)\nkeys: 0"},
		{`COMPACT`, "(error) nothing to compact: the database is in-memory"},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
}

func TestErrors(t *testing.T) {
	e := New(store.New())
	cases := map[string]string{
		`SET onlykey`: `(error) usage: SET <key> <value> [EX <seconds> | PX <ms> | EXAT <unix-seconds> | PXAT <unix-ms> | KEEPTTL] [NX | XX] [GET]`,
		`GET`:         `(error) usage: GET <key>`,
		`SET "" v`:    `(error) key must not be empty`,
		`FLY away`:    `(error) unknown command "FLY", type HELP for the list`,
	}
	for in, want := range cases {
		if got := run(t, e, in); got != want {
			t.Errorf("%s\n got: %s\nwant: %s", in, got, want)
		}
	}
}

func TestPersistentEngine(t *testing.T) {
	path := t.TempDir() + "/vaultdb.log"
	s, _, err := store.Open(path, store.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	e := New(s)
	run(t, e, `SET name raiyaan`)
	run(t, e, `SET x 1`)
	run(t, e, `DEL x`)
	s.Close()

	s2, _, err := store.Open(path, store.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	e2 := New(s2)
	if got := run(t, e2, `GET name`); got != `"raiyaan"` {
		t.Fatalf("GET name after restart = %s", got)
	}
	if got := run(t, e2, `INFO`); !strings.HasPrefix(got, "mode: persistent") {
		t.Fatalf("INFO = %s", got)
	}
	if got := run(t, e2, `COMPACT`); !strings.HasPrefix(got, "OK, log shrank from") {
		t.Fatalf("COMPACT = %s", got)
	}
}

func TestScanAndPrefix(t *testing.T) {
	e := New(store.New())
	for _, kv := range [][2]string{
		{"user:1", "raiyaan"}, {"user:2", "ali"}, {"user:10", "sara"},
		{"users", "x"}, {"order:1", "pizza"}, {"apple", "red"}, {"mango", "yellow"},
	} {
		run(t, e, "SET "+kv[0]+" "+kv[1])
	}
	cases := []struct{ in, want string }{
		{`PREFIX user:`, "1) \"user:1\" => \"raiyaan\"\n2) \"user:10\" => \"sara\"\n3) \"user:2\" => \"ali\""},
		{`PREFIX user: 2`, "1) \"user:1\" => \"raiyaan\"\n2) \"user:10\" => \"sara\"\n... more results (showing 2; add a bigger limit to see more)"},
		{`PREFIX zzz`, `(empty)`},
		{`SCAN a n`, "1) \"apple\" => \"red\"\n2) \"mango\" => \"yellow\""},
		{`SCAN "" b`, "1) \"apple\" => \"red\""},
		{`SCAN users ""`, "1) \"users\" => \"x\""},
		{`SCAN "" "" 1`, "1) \"apple\" => \"red\"\n... more results (showing 1; add a bigger limit to see more)"},
		{`SCAN a`, "(error) usage: SCAN <from> <to> [limit]   (use \"\" for no start or no end)"},
		{`PREFIX user: 0`, `(error) limit must be a positive whole number, got "0"`},
		{`PREFIX user: ten`, `(error) limit must be a positive whole number, got "ten"`},
	}
	for _, c := range cases {
		if got := run(t, e, c.in); got != c.want {
			t.Errorf("%s\n got: %s\nwant: %s", c.in, got, c.want)
		}
	}
}

func TestExecuteLineRoutesSQL(t *testing.T) {
	e := New(store.New())
	steps := []struct{ in, want string }{
		{`create table t (id INT PRIMARY KEY, name TEXT)`, "OK, table t created"},
		{`INSERT INTO t VALUES (1, 'Ali')`, "OK, 1 row inserted"},
		{`SELECT name FROM t`, "+-------+\n| name  |\n+-------+\n| 'Ali' |\n+-------+\n(1 row)"},
		{`SELECT * FROM missing`, "(error) table missing does not exist"},
		{`explain SELECT name FROM t WHERE id = 1`, "1. lookup t by primary key: id = 1 (1 key)\n2. filter rows: id = 1"},
		{`CREATE TABLE pets (id INT PRIMARY KEY, owner INT, name TEXT)`, "OK, table pets created"},
		{`INSERT INTO pets VALUES (7, 1, 'Milo')`, "OK, 1 row inserted"},
		{`SELECT t.name, p.name FROM t JOIN pets p ON p.owner = t.id`,
			"+--------+--------+\n| t.name | p.name |\n+--------+--------+\n| 'Ali'  | 'Milo' |\n+--------+--------+\n(1 row)"},
		{`SET plain value`, "OK"},
		{`GET plain`, `"value"`},
		{`   `, ""},
	}
	for _, s := range steps {
		if got := e.ExecuteLine(s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
}

func TestVectorCommands(t *testing.T) {
	e := New(store.New())
	steps := []struct{ in, want string }{
		{`VCREATE docs 3`, "OK, collection docs created (3 dimensions, COSINE, HNSW index)"},
		{`VADD docs car "[1, 0, 0]" "The car broke down"`, "(integer) 1"},
		{`VADD docs vehicle "[0.9, 0.1, 0]" "My vehicle stopped working"`, "(integer) 1"},
		{`VADD docs cake "[0, 0, 1]" "I love chocolate cake"`, "(integer) 1"},
		{`VADD docs cake "[0, 0.1, 1]" "I love chocolate cake"`, "(integer) 0"},
		{`VSEARCH docs "[1, 0.05, 0]" 2`, "1) \"car\"  distance 0.0012  \"The car broke down\"\n2) \"vehicle\"  distance 0.0018  \"My vehicle stopped working\""},
		{`VGET docs car`, "vector: [1, 0, 0]\ntext: \"The car broke down\""},
		{`VCOLLECTIONS`, "1) docs  3 dims, COSINE, HNSW index, 3 vectors"},
		{`VDEL docs cake`, "(integer) 1"},
		{`VADD docs x "[1, 2]"`, "(error) collection docs holds 3-dimensional vectors, got 2 numbers"},
		{`VSEARCH nope "[1]"`, "(error) vector collection nope does not exist (create it with VCREATE)"},
		{`VCREATE bad 3 MANHATTAN`, "(error) unknown metric \"MANHATTAN\" (use COSINE or L2)"},
		{`SET vec:item:docs:car hacked`, "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"},
		{`DEL sql:schema:t`, "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"},
		{`VDROP docs`, "OK, collection docs dropped (2 vectors deleted)"},
		{`VCREATE docs 2 L2 FLAT`, "OK, collection docs created (2 dimensions, L2, FLAT index)"},
		{`VCREATE x 2 L2 TREE`, "(error) unknown index \"TREE\" (use HNSW or FLAT)"},
		{`CLEAR`, "OK"},
		{`VCOLLECTIONS`, "(empty)"},
	}
	for _, s := range steps {
		if got := e.ExecuteLine(s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
}

func TestExpiryCommands(t *testing.T) {
	e := New(store.New())
	steps := []struct{ in, want string }{
		{`SET session abc`, "OK"},
		{`TTL session`, "(integer) -1"},
		{`TTL missing`, "(integer) -2"},
		{`PTTL missing`, "(integer) -2"},
		{`EXPIRE session 100`, "(integer) 1"},
		{`TTL session`, "(integer) 100"},
		{`INFO`, "mode: in-memory (nothing saved)\nkeys: 1\nkeys with an expiry: 1"},
		{`EXPIRE missing 100`, "(integer) 0"},
		{`PERSIST session`, "(integer) 1"},
		{`PERSIST session`, "(integer) 0"},
		{`TTL session`, "(integer) -1"},
		{`PEXPIRE session 90000`, "(integer) 1"},
		{`TTL session`, "(integer) 90"},
		{`SET session new`, "OK"},
		{`TTL session`, "(integer) -1"},
		{`EXPIRE session 0`, "(integer) 1"},
		{`GET session`, "(nil)"},
		{`SET k v`, "OK"},
		{`EXPIRE k -5`, "(integer) 1"},
		{`EXISTS k`, "(integer) 0"},
		{`EXPIRE k`, "(error) usage: EXPIRE <key> <seconds> [NX | XX | GT | LT]"},
		{`PEXPIRE k`, "(error) usage: PEXPIRE <key> <milliseconds> [NX | XX | GT | LT]"},
		{`TTL`, "(error) usage: TTL <key>"},
		{`PERSIST`, "(error) usage: PERSIST <key>"},
		{`EXPIRE k soon`, "(error) seconds must be a whole number"},
		{`EXPIRE k 99999999999`, "(error) time to live is too long (the limit is 100 years)"},
		{`EXPIRE sql:schema:t 10`, "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"},
		{`PERSIST vec:x`, "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}

	// With the real clock: a key given 1 ms is gone a little later.
	run(t, e, `SET blink x`)
	if got := run(t, e, `PEXPIRE blink 1`); got != "(integer) 1" {
		t.Fatalf("PEXPIRE blink 1 = %s", got)
	}
	time.Sleep(20 * time.Millisecond)
	for in, want := range map[string]string{`GET blink`: "(nil)", `TTL blink`: "(integer) -2", `KEYS`: "(empty)"} {
		if got := run(t, e, in); got != want {
			t.Errorf("%s after expiry = %s, want %s", in, got, want)
		}
	}
}

func TestSetOptions(t *testing.T) {
	e := New(store.New())
	const managedErr = "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"
	steps := []struct{ in, want string }{
		{`SET otp 481516 EX 30`, "OK"},
		{`TTL otp`, "(integer) 30"},
		{`SET otp 123456 KEEPTTL`, "OK"},
		{`TTL otp`, "(integer) 30"},
		{`GET otp`, `"123456"`},
		{`SET otp plain`, "OK"},
		{`TTL otp`, "(integer) -1"},
		{`SET cache v px 90000`, "OK"}, // options are case-insensitive
		{`TTL cache`, "(integer) 90"},
		{`SET lock alice NX EX 10`, "OK"},
		{`SET lock bob EX 10 NX`, "(nil)"}, // any order
		{`GET lock`, `"alice"`},
		{`SET lock carol XX KEEPTTL`, "OK"},
		{`TTL lock`, "(integer) 10"},
		{`SET ghost x XX`, "(nil)"},
		{`EXISTS ghost`, "(integer) 0"},
		{`SET "with space" "a b" ex 5`, "OK"},
		{`TTL "with space"`, "(integer) 5"},

		{`SET k v EX`, "(error) EX needs a number of seconds"},
		{`SET k v PX`, "(error) PX needs a number of milliseconds"},
		{`SET k v EX 0`, "(error) EX must be a whole number of seconds above zero"},
		{`SET k v EX -5`, "(error) EX must be a whole number of seconds above zero"},
		{`SET k v PX soon`, "(error) PX must be a whole number of milliseconds above zero"},
		{`SET k v EX 99999999999`, "(error) time to live is too long (the limit is 100 years)"},
		{`SET k v EX 10 PX 100`, "(error) SET takes only one of EX, PX, EXAT, PXAT and KEEPTTL"},
		{`SET k v EX 10 KEEPTTL`, "(error) SET takes only one of EX, PX, EXAT, PXAT and KEEPTTL"},
		{`SET k v NX XX`, "(error) SET takes only one of NX and XX"},
		{`SET k v NX NX`, "(error) SET takes only one of NX and XX"},
		{`SET k v 10`, `(error) unknown SET option "10" (expected EX, PX, EXAT, PXAT, KEEPTTL, NX, XX or GET)`},
		{`EXISTS k`, "(integer) 0"},
		{`SET sql:row:t:1 x EX 10`, managedErr},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}

	// With the real clock: SET ... PX 1 is gone a little later.
	if got := run(t, e, `SET blink x PX 1`); got != "OK" {
		t.Fatalf("SET blink x PX 1 = %s", got)
	}
	time.Sleep(20 * time.Millisecond)
	if got := run(t, e, `GET blink`); got != "(nil)" {
		t.Fatalf("GET blink after expiry = %s", got)
	}
	if got := run(t, e, `SET blink y NX`); got != "OK" {
		t.Fatalf("SET NX on an expired key = %s, want OK", got)
	}
}

func TestAbsoluteExpiryAndSetGet(t *testing.T) {
	e := New(store.New())
	const managedErr = "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"
	// A deadline an hour from now, on a whole second so EXAT and PXAT agree.
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	sec, ms := strconv.FormatInt(at.Unix(), 10), strconv.FormatInt(at.UnixMilli(), 10)
	steps := []struct{ in, want string }{
		{`SET otp 481516 EXAT ` + sec, "OK"},
		{`EXPIRETIME otp`, "(integer) " + sec},
		{`PEXPIRETIME otp`, "(integer) " + ms},
		{`TTL otp`, "(integer) 3600"},
		{`SET otp 123456 pxat ` + ms, "OK"},
		{`PEXPIRETIME otp`, "(integer) " + ms},
		{`EXPIRETIME missing`, "(integer) -2"},
		{`SET plain v`, "OK"},
		{`EXPIRETIME plain`, "(integer) -1"},
		{`EXPIREAT plain ` + sec, "(integer) 1"},
		{`EXPIRETIME plain`, "(integer) " + sec},
		{`PEXPIREAT plain ` + strconv.FormatInt(at.UnixMilli()+1500, 10), "(integer) 1"},
		{`EXPIRETIME plain`, "(integer) " + strconv.FormatInt(at.Unix()+1, 10)}, // 1.5 s later rounds down
		{`PEXPIRETIME plain`, "(integer) " + strconv.FormatInt(at.UnixMilli()+1500, 10)},
		{`EXPIREAT missing ` + sec, "(integer) 0"},
		{`EXISTS missing`, "(integer) 0"},
		// A moment that has already come deletes the key.
		{`EXPIREAT plain 1`, "(integer) 1"},
		{`EXISTS plain`, "(integer) 0"},
		{`SET k v`, "OK"},
		{`PEXPIREAT k -99`, "(integer) 1"},
		{`EXISTS k`, "(integer) 0"},
		{`SET old v`, "OK"},
		{`SET old new EXAT 1`, "OK"},
		{`EXISTS old`, "(integer) 0"},
		{`SET gone v PXAT 1`, "OK"},
		{`EXISTS gone`, "(integer) 0"},

		// GET replies with the value from before.
		{`SET counter 1 GET`, "(nil)"},
		{`SET counter 2 GET`, `"1"`},
		{`SET counter 3 get EX 60`, `"2"`},
		{`TTL counter`, "(integer) 60"},
		{`SET counter 4 NX GET`, `"3"`}, // NX says no, the old value still comes back
		{`GET counter`, `"3"`},
		{`SET nobody x XX GET`, "(nil)"},
		{`EXISTS nobody`, "(integer) 0"},
		{`SET counter 5 GET KEEPTTL`, `"3"`},
		{`TTL counter`, "(integer) 60"},
		{`SET counter 6 GET EXAT 1`, `"5"`},
		{`GET counter`, "(nil)"},

		{`SET k v EXAT`, "(error) EXAT needs a number of Unix seconds"},
		{`SET k v PXAT soon`, "(error) PXAT must be a whole number of Unix milliseconds above zero"},
		{`SET k v EXAT 0`, "(error) EXAT must be a whole number of Unix seconds above zero"},
		{`SET k v EXAT 99999999999`, "(error) time to live is too long (the limit is 100 years)"},
		{`SET k v EXAT 9223372036854775807`, "(error) time to live is too long (the limit is 100 years)"},
		{`SET k v EX 10 EXAT ` + sec, "(error) SET takes only one of EX, PX, EXAT, PXAT and KEEPTTL"},
		{`SET k v PXAT ` + ms + ` KEEPTTL`, "(error) SET takes only one of EX, PX, EXAT, PXAT and KEEPTTL"},
		{`SET k v GET GET`, "(error) SET takes GET only once"},
		{`EXPIREAT k 99999999999`, "(error) time to live is too long (the limit is 100 years)"},
		{`EXPIREAT k soon`, "(error) the time must be a whole number (a Unix time in seconds)"},
		{`PEXPIREAT k`, "(error) usage: PEXPIREAT <key> <unix-ms> [NX | XX | GT | LT]"},
		{`EXPIRETIME`, "(error) usage: EXPIRETIME <key>"},
		{`EXISTS k`, "(integer) 0"},
		{`EXPIREAT sql:schema:t ` + sec, managedErr},
		{`PEXPIREAT vec:x ` + ms, managedErr},
		{`SET sql:row:t:1 x GET`, managedErr},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}

	// With the real clock: a deadline 30 ms ahead passes.
	soon := strconv.FormatInt(time.Now().Add(30*time.Millisecond).UnixMilli(), 10)
	if got := run(t, e, `SET blink x PXAT `+soon); got != "OK" {
		t.Fatalf("SET blink x PXAT %s = %s", soon, got)
	}
	if got := run(t, e, `GET blink`); got != `"x"` {
		t.Fatalf("GET blink before its deadline = %s", got)
	}
	time.Sleep(50 * time.Millisecond)
	if got := run(t, e, `GET blink`); got != "(nil)" {
		t.Fatalf("GET blink after its deadline = %s", got)
	}
}

func TestGetDelAndGetEx(t *testing.T) {
	e := New(store.New())
	const managedErr = "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	sec, ms := strconv.FormatInt(at.Unix(), 10), strconv.FormatInt(at.UnixMilli(), 10)
	steps := []struct{ in, want string }{
		{`SET code 481516`, "OK"},
		{`GETDEL code`, `"481516"`},
		{`GETDEL code`, "(nil)"},
		{`EXISTS code`, "(integer) 0"},
		{`getdel missing`, "(nil)"},

		{`SET session abc`, "OK"},
		{`GETEX session`, `"abc"`},
		{`TTL session`, "(integer) -1"},
		{`GETEX session EX 60`, `"abc"`},
		{`TTL session`, "(integer) 60"},
		{`GETEX session px 1500`, `"abc"`},
		{`TTL session`, "(integer) 2"},
		{`GETEX session EXAT ` + sec, `"abc"`},
		{`EXPIRETIME session`, "(integer) " + sec},
		{`GETEX session PXAT ` + ms, `"abc"`},
		{`PEXPIRETIME session`, "(integer) " + ms},
		{`GETEX session PERSIST`, `"abc"`},
		{`TTL session`, "(integer) -1"},
		{`GETEX session persist`, `"abc"`},
		{`GETEX session EXAT 1`, `"abc"`}, // already past: read, then gone
		{`EXISTS session`, "(integer) 0"},
		{`GETEX session EX 60`, "(nil)"},
		{`GETEX missing`, "(nil)"},

		{`GETDEL`, "(error) usage: GETDEL <key>"},
		{`GETDEL a b`, "(error) usage: GETDEL <key>"},
		{`GETEX`, "(error) usage: GETEX <key> [EX <seconds> | PX <ms> | EXAT <unix-seconds> | PXAT <unix-ms> | PERSIST]"},
		{`GETEX k EX`, "(error) EX needs a number of seconds"},
		{`GETEX k PXAT soon`, "(error) PXAT must be a whole number of Unix milliseconds above zero"},
		{`GETEX k EX 0`, "(error) EX must be a whole number of seconds above zero"},
		{`GETEX k EX 99999999999`, "(error) time to live is too long (the limit is 100 years)"},
		{`GETEX k EXAT 9223372036854775807`, "(error) time to live is too long (the limit is 100 years)"},
		{`GETEX k EX 10 PERSIST`, "(error) GETEX takes only one of EX, PX, EXAT, PXAT and PERSIST"},
		{`GETEX k PERSIST PERSIST`, "(error) GETEX takes only one of EX, PX, EXAT, PXAT and PERSIST"},
		{`GETEX k KEEPTTL`, `(error) unknown GETEX option "KEEPTTL" (expected EX, PX, EXAT, PXAT or PERSIST)`},

		// Managed keys: GETDEL and GETEX with an option would change them,
		// a bare GETEX is only a read.
		{`GETDEL sql:schema:t`, managedErr},
		{`GETEX vec:x EX 10`, managedErr},
		{`GETEX sql:schema:t PERSIST`, managedErr},
		{`GETEX sql:schema:t`, "(nil)"},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}

	// With the real clock: a GETEX PX deadline passes.
	run(t, e, `SET blink x`)
	if got := run(t, e, `GETEX blink PX 30`); got != `"x"` {
		t.Fatalf("GETEX blink PX 30 = %s", got)
	}
	time.Sleep(50 * time.Millisecond)
	if got := run(t, e, `GET blink`); got != "(nil)" {
		t.Fatalf("GET blink after its GETEX deadline = %s", got)
	}
}

func TestExpireOptions(t *testing.T) {
	// A clock that stands still, so "the same deadline" really is the same
	// millisecond from one command to the next.
	now := time.Now().Truncate(time.Second)
	s, _, err := store.Open(filepath.Join(t.TempDir(), "opts.log"), store.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := New(s)
	const managedErr = "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"
	later := now.Add(time.Hour)
	sec := strconv.FormatInt(later.Unix(), 10)
	steps := []struct{ in, want string }{
		{`SET k v`, "OK"},
		{`EXPIRE k 100 XX`, "(integer) 0"}, // no expiry yet
		{`TTL k`, "(integer) -1"},
		{`EXPIRE k 100 GT`, "(integer) 0"}, // no expiry is "never", nothing is later
		{`EXPIRE k 100 NX`, "(integer) 1"},
		{`TTL k`, "(integer) 100"},
		{`EXPIRE k 50 NX`, "(integer) 0"},
		{`EXPIRE k 50 gt`, "(integer) 0"},
		{`EXPIRE k 100 GT`, "(integer) 0"}, // equal is not later
		{`EXPIRE k 200 GT`, "(integer) 1"},
		{`TTL k`, "(integer) 200"},
		{`EXPIRE k 300 LT`, "(integer) 0"},
		{`EXPIRE k 150 lt xx`, "(integer) 1"},
		{`TTL k`, "(integer) 150"},
		{`PEXPIRE k 140000 XX LT`, "(integer) 1"},
		{`PTTL k`, "(integer) 140000"},
		{`EXPIREAT k ` + sec + ` GT`, "(integer) 1"},
		{`EXPIRETIME k`, "(integer) " + sec},
		{`PEXPIREAT k 1 GT`, "(integer) 0"}, // the past is never later
		{`EXISTS k`, "(integer) 1"},
		{`PEXPIREAT k 1 LT`, "(integer) 1"}, // but always sooner: deletes it
		{`EXISTS k`, "(integer) 0"},
		{`EXPIRE k 100 LT`, "(integer) 0"}, // missing key

		{`SET p v`, "OK"},
		{`EXPIRE p 100 LT`, "(integer) 1"}, // anything is sooner than never
		{`TTL p`, "(integer) 100"},
		{`PERSIST p`, "(integer) 1"},
		{`EXPIRE p 0 NX`, "(integer) 1"},
		{`EXISTS p`, "(integer) 0"},

		{`EXPIRE k 10 NX XX`, "(error) NX can't be used with XX, GT or LT"},
		{`EXPIRE k 10 GT NX`, "(error) NX can't be used with XX, GT or LT"},
		{`PEXPIREAT k 10 nx lt`, "(error) NX can't be used with XX, GT or LT"},
		{`EXPIRE k 10 GT LT`, "(error) GT and LT can't be used together"},
		{`EXPIRE k 10 XX XX`, "(error) EXPIRE takes XX only once"},
		{`EXPIREAT k 10 KEEPTTL`, `(error) unknown EXPIREAT option "KEEPTTL" (expected NX, XX, GT or LT)`},
		{`EXPIRE k soon NX`, "(error) seconds must be a whole number"},
		{`EXPIRE k 99999999999 GT`, "(error) time to live is too long (the limit is 100 years)"},
		{`EXPIREAT`, "(error) usage: EXPIREAT <key> <unix-seconds> [NX | XX | GT | LT]"},
		{`EXPIRE sql:schema:t 10 LT`, managedErr},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
}

func TestCounters(t *testing.T) {
	e := New(store.New())
	const managedErr = "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"
	steps := []struct{ in, want string }{
		{`INCR views`, "(integer) 1"},
		{`INCR views`, "(integer) 2"},
		{`incrby views 10`, "(integer) 12"},
		{`DECR views`, "(integer) 11"},
		{`DECRBY views 20`, "(integer) -9"},
		{`INCRBY views -1`, "(integer) -10"},
		{`DECRBY views -10`, "(integer) 0"},
		{`GET views`, `"0"`},
		{`DECR stock`, "(integer) -1"},

		// The expiry is kept, like Redis.
		{`SET rate 5 EX 60`, "OK"},
		{`INCR rate`, "(integer) 6"},
		{`TTL rate`, "(integer) 60"},

		{`SET name raiyaan`, "OK"},
		{`INCR name`, "(error) value is not an integer or out of range"},
		{`SET n 05`, "OK"},
		{`INCR n`, "(error) value is not an integer or out of range"},
		{`SET max 9223372036854775807`, "OK"},
		{`INCR max`, "(error) increment or decrement would overflow"},
		{`GET max`, `"9223372036854775807"`},
		{`SET min -9223372036854775807`, "OK"},
		{`DECR min`, "(integer) -9223372036854775808"},
		{`DECR min`, "(error) increment or decrement would overflow"},
		{`DECRBY zero -9223372036854775808`, "(error) increment or decrement would overflow"},
		{`INCRBY zero -9223372036854775808`, "(integer) -9223372036854775808"},

		{`INCR`, "(error) usage: INCR <key>"},
		{`INCR a b`, "(error) usage: INCR <key>"},
		{`DECR`, "(error) usage: DECR <key>"},
		{`INCRBY a`, "(error) usage: INCRBY <key> <n>"},
		{`DECRBY a 1 2`, "(error) usage: DECRBY <key> <n>"},
		{`INCRBY a 1.5`, "(error) the amount must be a whole number that fits in 64 bits"},
		{`DECRBY a 9223372036854775808`, "(error) the amount must be a whole number that fits in 64 bits"},
		{`INCR ""`, "(error) key must not be empty"},

		{`INCR sql:schema:t`, managedErr},
		{`DECRBY vec:x 1`, managedErr},

		{`INCRBYFLOAT price 10.50`, `"10.5"`},
		{`incrbyfloat price 0.1`, `"10.6"`},
		{`INCRBYFLOAT price -5.6`, `"5"`},
		{`INCR price`, "(integer) 6"},
		{`INCRBYFLOAT price 5.0e3`, `"5006"`},
		{`INCRBYFLOAT price -1e4`, `"-4994"`},
		{`SET rate2 1.5 EX 60`, "OK"},
		{`INCRBYFLOAT rate2 1`, `"2.5"`},
		{`TTL rate2`, "(integer) 60"},
		{`INCRBYFLOAT name 1`, "(error) value is not a valid float"},
		{`SET inf inf`, "OK"},
		{`INCRBYFLOAT inf 1`, "(error) value is not a valid float"},
		{`SET big 1` + strings.Repeat("0", 308), "OK"},
		{`INCRBYFLOAT big 1e308`, "(error) increment would produce NaN or Infinity"},
		{`INCRBYFLOAT a`, "(error) usage: INCRBYFLOAT <key> <n>"},
		{`INCRBYFLOAT a 1 2`, "(error) usage: INCRBYFLOAT <key> <n>"},
		{`INCRBYFLOAT a abc`, "(error) the amount must be a decimal number, like 2.5 or -1e3"},
		{`INCRBYFLOAT a nan`, "(error) the amount must be a decimal number, like 2.5 or -1e3"},
		{`INCRBYFLOAT a 1e400`, "(error) the amount must be a decimal number, like 2.5 or -1e3"},
		{`INCRBYFLOAT "" 1`, "(error) key must not be empty"},
		{`INCRBYFLOAT sql:schema:t 1`, managedErr},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
}

func TestStringCommands(t *testing.T) {
	e := New(store.New())
	const managedErr = "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"
	steps := []struct{ in, want string }{
		{`APPEND log "started"`, "(integer) 7"},
		{`append log "; loaded 3 keys"`, "(integer) 22"},
		{`GET log`, `"started; loaded 3 keys"`},
		{`STRLEN log`, "(integer) 22"},
		{`STRLEN missing`, "(integer) 0"},
		{`APPEND log ""`, "(integer) 22"},
		{`APPEND new ""`, "(integer) 0"},
		{`EXISTS new`, "(integer) 1"},
		{`SET cafe café`, "OK"},
		{`STRLEN cafe`, "(integer) 5"},

		{`SET s "This is a string"`, "OK"},
		{`GETRANGE s 0 3`, `"This"`},
		{`GETRANGE s -3 -1`, `"ing"`},
		{`GETRANGE s 0 -1`, `"This is a string"`},
		{`getrange s 10 100`, `"string"`},
		{`GETRANGE s 5 4`, `""`},
		{`GETRANGE missing 0 -1`, `""`},

		// The expiry is kept, and APPEND on a number still leaves INCR working.
		{`SET n 4 EX 60`, "OK"},
		{`APPEND n 2`, "(integer) 2"},
		{`INCR n`, "(integer) 43"},
		{`TTL n`, "(integer) 60"},

		// SETRANGE: the Redis docs examples, padding, and the no-op cases.
		{`SET key1 "Hello World"`, "OK"},
		{`SETRANGE key1 6 Redis`, "(integer) 11"},
		{`GET key1`, `"Hello Redis"`},
		{`setrange key2 6 Redis`, "(integer) 11"},
		{`GET key2`, `"\x00\x00\x00\x00\x00\x00Redis"`},
		{`SETRANGE key1 0 ""`, "(integer) 11"},
		{`SETRANGE nothing 4 ""`, "(integer) 0"},
		{`EXISTS nothing`, "(integer) 0"},
		{`SET m 100 EX 60`, "OK"},
		{`SETRANGE m 0 4`, "(integer) 3"},
		{`INCR m`, "(integer) 401"},
		{`TTL m`, "(integer) 60"},

		{`APPEND a`, "(error) usage: APPEND <key> <text>"},
		{`SETRANGE a 0`, "(error) usage: SETRANGE <key> <offset> <text>"},
		{`SETRANGE a 0 b c`, "(error) usage: SETRANGE <key> <offset> <text>"},
		{`SETRANGE a x b`, "(error) the offset must be a whole number, like 0 or 6"},
		{`SETRANGE a 1.5 b`, "(error) the offset must be a whole number, like 0 or 6"},
		{`SETRANGE a -1 b`, "(error) offset is out of range"},
		{`SETRANGE a 9223372036854775807 b`, "(error) key or value larger than 67108864 bytes"},
		{`SETRANGE "" 0 x`, "(error) key must not be empty"},
		{`SETRANGE sql:schema:t 0 x`, managedErr},
		{`SETRANGE vec:x 0 x`, managedErr},
		{`APPEND a b c`, "(error) usage: APPEND <key> <text>"},
		{`STRLEN`, "(error) usage: STRLEN <key>"},
		{`STRLEN a b`, "(error) usage: STRLEN <key>"},
		{`GETRANGE s 0`, "(error) usage: GETRANGE <key> <start> <end>"},
		{`GETRANGE s 0 1.5`, "(error) start and end must be whole numbers, like 0 and -1"},
		{`GETRANGE s x 1`, "(error) start and end must be whole numbers, like 0 and -1"},
		{`GETRANGE s 0 99999999999999999999`, "(error) start and end must be whole numbers, like 0 and -1"},
		{`APPEND "" x`, "(error) key must not be empty"},
		{`APPEND sql:schema:t x`, managedErr},
		{`APPEND vec:x x`, managedErr},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
}

func TestMultiKeyCommands(t *testing.T) {
	e := New(store.New())
	const managedErr = "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"
	steps := []struct{ in, want string }{
		{`MSET name raiyaan uni "Taylor's" empty ""`, "OK"},
		{`MGET name missing empty uni`, "1) \"raiyaan\"\n2) (nil)\n3) \"\"\n4) \"Taylor's\""},
		{`mget name`, `1) "raiyaan"`},
		{`MSET k 1 k 2`, "OK"},
		{`GET k`, `"2"`},

		// MSET drops an expiry, like SET.
		{`SET otp 1234 EX 60`, "OK"},
		{`MSET otp 5678 x y`, "OK"},
		{`TTL otp`, "(integer) -1"},

		// MSETNX: all or nothing.
		{`MSETNX seat1 ali seat2 ali`, "(integer) 1"},
		{`MSETNX seat3 sara seat2 sara`, "(integer) 0"},
		{`MGET seat1 seat2 seat3`, "1) \"ali\"\n2) \"ali\"\n3) (nil)"},
		{`msetnx seat3 sara`, "(integer) 1"},

		{`MSET`, "(error) usage: MSET <key> <value> [<key> <value> ...]"},
		{`MSET a`, "(error) usage: MSET <key> <value> [<key> <value> ...]"},
		{`MSET a 1 b`, "(error) usage: MSET <key> <value> [<key> <value> ...]"},
		{`MSETNX a`, "(error) usage: MSETNX <key> <value> [<key> <value> ...]"},
		{`MGET`, "(error) usage: MGET <key> [<key> ...]"},
		{`MSET a 1 "" 2`, "(error) key must not be empty"},
		{`MSETNX "" 2`, "(error) key must not be empty"},
		{`EXISTS a`, "(integer) 0"},
		// A managed key anywhere in the list refuses the whole command.
		{`MSET a 1 sql:schema:t x`, managedErr},
		{`MSETNX a 1 vec:x x`, managedErr},
		{`EXISTS a`, "(integer) 0"},
		// Reading managed keys is fine, as with GET. A value (not a key) that
		// looks managed is just a value.
		{`MSET a sql:x`, "OK"},
		{`MGET a sql:schema:t`, "1) \"sql:x\"\n2) (nil)"},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
}

func TestRenameCommands(t *testing.T) {
	e := New(store.New())
	const managedErr = "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"
	steps := []struct{ in, want string }{
		{`SET draft hello`, "OK"},
		{`RENAME draft final`, "OK"},
		{`GET draft`, "(nil)"},
		{`GET final`, `"hello"`},
		{`rename final final`, "OK"},
		{`GET final`, `"hello"`},

		// The expiry moves with the value; the replaced key's is dropped.
		{`SET session abc EX 60`, "OK"},
		{`SET keep x EX 999`, "OK"},
		{`RENAME session keep`, "OK"},
		{`TTL keep`, "(integer) 60"},
		{`TTL session`, "(integer) -2"},
		{`RENAME final keep`, "OK"},
		{`TTL keep`, "(integer) -1"},

		{`SET a 1`, "OK"},
		{`RENAMENX a keep`, "(integer) 0"},
		{`GET a`, `"1"`},
		{`RENAMENX a b`, "(integer) 1"},
		{`RENAMENX b b`, "(integer) 0"},
		{`MGET a b`, "1) (nil)\n2) \"1\""},

		{`RENAME missing x`, "(error) no such key"},
		{`RENAMENX missing x`, "(error) no such key"},
		{`RENAME b ""`, "(error) key must not be empty"},
		{`RENAME`, "(error) usage: RENAME <key> <newkey>"},
		{`RENAME a`, "(error) usage: RENAME <key> <newkey>"},
		{`RENAMENX a b c`, "(error) usage: RENAMENX <key> <newkey>"},
		// Managed keys can't be renamed, or renamed onto.
		{`RENAME b sql:schema:t`, managedErr},
		{`RENAMENX vec:x b`, managedErr},
		{`GET b`, `"1"`},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
}

func TestCopyCommand(t *testing.T) {
	e := New(store.New())
	const managedErr = "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"
	const usageErr = "(error) usage: COPY <key> <newkey> [REPLACE]"
	steps := []struct{ in, want string }{
		{`SET template hello`, "OK"},
		{`COPY template draft`, "(integer) 1"},
		{`MGET template draft`, "1) \"hello\"\n2) \"hello\""},
		{`APPEND draft !`, "(integer) 6"},
		{`GET template`, `"hello"`},

		// Without REPLACE an existing key is left alone; with it, replaced.
		{`COPY template draft`, "(integer) 0"},
		{`GET draft`, `"hello!"`},
		{`copy template draft replace`, "(integer) 1"},
		{`GET draft`, `"hello"`},

		// The expiry is copied; a replaced key's own expiry is dropped.
		{`SET session abc EX 60`, "OK"},
		{`COPY session backup`, "(integer) 1"},
		{`TTL backup`, "(integer) 60"},
		{`TTL session`, "(integer) 60"},
		{`SET keep x EX 999`, "OK"},
		{`COPY template keep REPLACE`, "(integer) 1"},
		{`TTL keep`, "(integer) -1"},

		{`COPY missing x`, "(integer) 0"},
		{`EXISTS x`, "(integer) 0"},
		{`COPY template template`, "(error) source and destination are the same key"},
		{`COPY template ""`, "(error) key must not be empty"},
		{`COPY`, usageErr},
		{`COPY template`, usageErr},
		{`COPY template x NOW`, usageErr},
		{`COPY template x REPLACE extra`, usageErr},

		// Copying into a managed key is refused; out of one is only a read.
		{`CREATE TABLE t (id INT PRIMARY KEY)`, "OK, table t created"},
		{`COPY template sql:schema:t REPLACE`, managedErr},
		{`COPY template vec:docs`, managedErr},
		{`COPY sql:schema:t schema-copy`, "(integer) 1"},
		{`EXISTS schema-copy`, "(integer) 1"},
	}
	for _, s := range steps {
		if got := e.ExecuteLine(s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
}

func TestMultiKeyDelAndExists(t *testing.T) {
	e := New(store.New())
	const managedErr = "(error) keys starting with sql: or vec: are managed by SQL and vector commands; use those instead"
	steps := []struct{ in, want string }{
		{`MSET a 1 b 2 c 3`, "OK"},
		{`SET session abc EX 60`, "OK"},
		// EXISTS counts every key it's given, repeats included, like Redis.
		{`EXISTS a b missing`, "(integer) 2"},
		{`exists a a a`, "(integer) 3"},
		{`EXISTS missing nobody`, "(integer) 0"},
		{`EXISTS session`, "(integer) 1"},

		// DEL counts each key it actually deleted, once.
		{`DEL a b a missing`, "(integer) 2"},
		{`MGET a b c`, "1) (nil)\n2) (nil)\n3) \"3\""},
		{`del c session`, "(integer) 2"},
		{`DEL c session`, "(integer) 0"},
		{`COUNT`, "(integer) 0"},

		{`DEL`, "(error) usage: DEL <key> [<key> ...]"},
		{`EXISTS`, "(error) usage: EXISTS <key> [<key> ...]"},

		// A managed key anywhere in a DEL refuses all of it, so x stays.
		// Reading managed keys with EXISTS is fine, as with GET.
		{`CREATE TABLE t (id INT PRIMARY KEY)`, "OK, table t created"},
		{`SET x 1`, "OK"},
		{`DEL x sql:schema:t`, managedErr},
		{`DEL vec:docs x`, managedErr},
		{`EXISTS x sql:schema:t`, "(integer) 2"},
	}
	for _, s := range steps {
		if got := e.ExecuteLine(s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
}

func TestKeysPattern(t *testing.T) {
	e := New(store.New())
	for _, line := range []string{
		`MSET user:1:name ali user:1:age 20 user:2:name sara order:7 x "a*b" y`,
		`CREATE TABLE t (id INT PRIMARY KEY)`,
	} {
		if got := e.ExecuteLine(line); strings.HasPrefix(got, "(error)") {
			t.Fatalf("%s: %s", line, got)
		}
	}
	steps := []struct{ in, want string }{
		{`KEYS user:*:name`, "1) \"user:1:name\"\n2) \"user:2:name\""},
		{`KEYS user:?:age`, `1) "user:1:age"`},
		{`KEYS [ou]*[0-9]`, `1) "order:7"`},
		{`KEYS user:[^1]:*`, `1) "user:2:name"`},
		{`KEYS a\*b`, `1) "a*b"`},
		{`KEYS "a\\*b"`, `1) "a*b"`},
		{`KEYS order:7`, `1) "order:7"`},
		{`KEYS missing*`, `(empty)`},
		{`KEYS sql:*`, `1) "sql:schema:t"`},
		{`KEYS user:[z-a]`, `(error) bad pattern "user:[z-a]": range z-a is backwards, write a-z`},
		{`KEYS user:[1`, `(error) bad pattern "user:[1": [ is never closed with ]`},
		{`KEYS user:\`, `(error) bad pattern "user:\\": it ends with a lone \`},
		{`KEYS a b`, `(error) usage: KEYS [pattern]`},
	}
	for _, s := range steps {
		if got := run(t, e, s.in); got != s.want {
			t.Errorf("%s\n got: %s\nwant: %s", s.in, got, s.want)
		}
	}
	// A transaction sees KEYS with a pattern too.
	s := e.NewSession()
	for _, line := range []string{`MULTI`, `SET user:3:name omar`, `KEYS user:*:name`} {
		s.ExecuteLine(line)
	}
	want := "1) OK\n2) 1) \"user:1:name\"\n   2) \"user:2:name\"\n   3) \"user:3:name\""
	if got := s.ExecuteLine(`EXEC`); got != want {
		t.Errorf("EXEC\n got: %s\nwant: %s", got, want)
	}
}
