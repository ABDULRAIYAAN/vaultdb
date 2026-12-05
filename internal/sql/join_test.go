package sql

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/ABDULRAIYAAN/vaultdb/internal/store"
)

func joinSetup(t *testing.T) *Executor {
	t.Helper()
	e := NewExecutor(store.New())
	mustExec(t, e, `CREATE TABLE students (id INT PRIMARY KEY, name TEXT, dept TEXT)`)
	mustExec(t, e, `CREATE TABLE enrollments (id INT PRIMARY KEY, student_id INT, course TEXT, grade INT)`)
	mustExec(t, e, `CREATE TABLE courses (code TEXT PRIMARY KEY, title TEXT, credits FLOAT)`)
	mustExec(t, e, `INSERT INTO students VALUES (1, 'Ali', 'cs'), (2, 'Sara', 'math'), (3, 'Raiyaan', 'cs'), (4, 'Nobody', NULL)`)
	mustExec(t, e, `INSERT INTO enrollments VALUES
		(10, 1, 'db', 80), (11, 1, 'os', 45), (12, 3, 'db', 95),
		(13, 9, 'ai', 70), (14, NULL, 'db', 60), (15, 2, 'ml', NULL)`)
	mustExec(t, e, `INSERT INTO courses VALUES ('db', 'Databases', 4), ('os', 'Operating Systems', 3.5), ('ai', 'AI', 3)`)
	return e
}

func TestJoin(t *testing.T) {
	e := joinSetup(t)
	cases := []struct {
		q    string
		want [][]any
	}{
		// Inner join: one row per matching pair, in the first table's order.
		{`SELECT s.name, e.course FROM students s JOIN enrollments e ON e.student_id = s.id`,
			[][]any{{"Ali", "db"}, {"Ali", "os"}, {"Sara", "ml"}, {"Raiyaan", "db"}}},
		{`SELECT name, course FROM students INNER JOIN enrollments ON student_id = students.id`,
			[][]any{{"Ali", "db"}, {"Ali", "os"}, {"Sara", "ml"}, {"Raiyaan", "db"}}},
		{`SELECT s.name, e.course FROM students AS s JOIN enrollments AS e ON s.id = e.student_id`,
			[][]any{{"Ali", "db"}, {"Ali", "os"}, {"Sara", "ml"}, {"Raiyaan", "db"}}},
		// LEFT JOIN keeps students with no enrollment, with NULLs.
		{`SELECT s.name, e.course FROM students s LEFT JOIN enrollments e ON e.student_id = s.id`,
			[][]any{{"Ali", "db"}, {"Ali", "os"}, {"Sara", "ml"}, {"Raiyaan", "db"}, {"Nobody", nil}}},
		{`SELECT s.name, e.course FROM students s LEFT OUTER JOIN enrollments e ON e.student_id = s.id`,
			[][]any{{"Ali", "db"}, {"Ali", "os"}, {"Sara", "ml"}, {"Raiyaan", "db"}, {"Nobody", nil}}},
		// The classic "who has no enrollment": WHERE on the right side of a
		// LEFT JOIN must see the NULL rows, so it can't be pushed down.
		{`SELECT s.name FROM students s LEFT JOIN enrollments e ON e.student_id = s.id WHERE e.id IS NULL`,
			[][]any{{"Nobody"}}},
		// A condition in ON only limits which rows match; a LEFT JOIN still
		// keeps every student. The same condition in WHERE drops them.
		{`SELECT s.name, e.course FROM students s LEFT JOIN enrollments e ON e.student_id = s.id AND e.grade >= 80`,
			[][]any{{"Ali", "db"}, {"Sara", nil}, {"Raiyaan", "db"}, {"Nobody", nil}}},
		{`SELECT s.name, e.course FROM students s LEFT JOIN enrollments e ON e.student_id = s.id WHERE e.grade >= 80`,
			[][]any{{"Ali", "db"}, {"Raiyaan", "db"}}},
		// A condition on the left table inside a LEFT JOIN's ON doesn't drop
		// left rows either.
		{`SELECT s.name, e.course FROM students s LEFT JOIN enrollments e ON e.student_id = s.id AND s.dept = 'math'`,
			[][]any{{"Ali", nil}, {"Sara", "ml"}, {"Raiyaan", nil}, {"Nobody", nil}}},
		// WHERE on each table, plus ORDER BY and LIMIT over the joined rows.
		{`SELECT s.name, e.grade FROM students s JOIN enrollments e ON e.student_id = s.id
			WHERE s.dept = 'cs' AND e.grade > 50 ORDER BY e.grade DESC`,
			[][]any{{"Raiyaan", int64(95)}, {"Ali", int64(80)}}},
		{`SELECT s.name, e.grade FROM students s JOIN enrollments e ON e.student_id = s.id ORDER BY grade LIMIT 2`,
			[][]any{{"Sara", nil}, {"Ali", int64(45)}}},
		// Three tables; TEXT keys; a NULL student_id never matches.
		{`SELECT s.name, c.title FROM enrollments e JOIN students s ON s.id = e.student_id JOIN courses c ON c.code = e.course`,
			[][]any{{"Ali", "Databases"}, {"Ali", "Operating Systems"}, {"Raiyaan", "Databases"}}},
		{`SELECT e.id, s.name, c.title FROM enrollments e LEFT JOIN students s ON s.id = e.student_id LEFT JOIN courses c ON c.code = e.course`,
			[][]any{
				{int64(10), "Ali", "Databases"}, {int64(11), "Ali", "Operating Systems"},
				{int64(12), "Raiyaan", "Databases"}, {int64(13), nil, "AI"},
				{int64(14), nil, "Databases"}, {int64(15), "Sara", nil}}},
		// A later ON can use any table joined before it.
		{`SELECT s.name FROM students s JOIN enrollments e ON e.student_id = s.id JOIN courses c ON c.code = e.course AND c.credits > 3.5 AND s.dept = 'cs'`,
			[][]any{{"Ali"}, {"Raiyaan"}}},
		// Aggregates and GROUP BY work on joined rows, with short or full names.
		{`SELECT dept, COUNT(*), MAX(e.grade) FROM students s JOIN enrollments e ON e.student_id = s.id GROUP BY s.dept`,
			[][]any{{"cs", int64(3), int64(95)}, {"math", int64(1), nil}}},
		{`SELECT s.name, COUNT(e.id) FROM students s LEFT JOIN enrollments e ON e.student_id = s.id GROUP BY name ORDER BY COUNT(e.id) DESC LIMIT 3`,
			[][]any{{"Ali", int64(2)}, {"Raiyaan", int64(1)}, {"Sara", int64(1)}}},
		{`SELECT c.title, AVG(grade) FROM courses c JOIN enrollments e ON e.course = c.code GROUP BY c.title HAVING COUNT(*) > 1`,
			[][]any{{"Databases", 235.0 / 3}}},
		{`SELECT COUNT(*) FROM students s JOIN enrollments e ON e.student_id = s.id`, [][]any{{int64(4)}}},
		{`SELECT DISTINCT e.course FROM students s JOIN enrollments e ON e.student_id = s.id ORDER BY e.course`,
			[][]any{{"db"}, {"ml"}, {"os"}}},
		// Self join: needs aliases. Pairs of students in the same department.
		{`SELECT a.name, b.name FROM students a JOIN students b ON a.dept = b.dept AND a.id < b.id`,
			[][]any{{"Ali", "Raiyaan"}}},
		// No equality in ON: every pair is tried.
		{`SELECT s.name, e.id FROM students s JOIN enrollments e ON e.grade > 90 AND s.id >= 3`,
			[][]any{{"Raiyaan", int64(12)}, {"Nobody", int64(12)}}},
		// INT = FLOAT compares as numbers, and a hash join must agree.
		{`SELECT s.name, c.code FROM students s JOIN courses c ON c.credits = s.id`,
			[][]any{{"Raiyaan", "ai"}, {"Nobody", "db"}}},
		// Empty results and empty tables.
		{`SELECT s.name FROM students s JOIN enrollments e ON e.student_id = s.id WHERE s.id = 99`, nil},
		{`SELECT s.name FROM students s JOIN enrollments e ON e.student_id = s.id AND 1 = 2`, nil},
	}
	for _, c := range cases {
		for _, shortcuts := range []bool{true, false} {
			e.noJoinShortcuts = !shortcuts
			got := rows(t, e, c.q)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("%s (shortcuts %v)\n  got  %v\n  want %v", c.q, shortcuts, got, c.want)
			}
		}
	}
}

func TestJoinHeadings(t *testing.T) {
	e := joinSetup(t)
	cases := []struct {
		q    string
		want []string
	}{
		{`SELECT s.name, e.course, grade FROM students s JOIN enrollments e ON e.student_id = s.id`, []string{"name", "course", "grade"}},
		// Both tables have an id, so * says which is which.
		{`SELECT * FROM students s JOIN enrollments e ON e.student_id = s.id`,
			[]string{"s.id", "name", "dept", "e.id", "student_id", "course", "grade"}},
		{`SELECT a.name, b.name FROM students a JOIN students b ON a.id = b.id`, []string{"a.name", "b.name"}},
		{`SELECT COUNT(*), AVG(e.grade) FROM students s JOIN enrollments e ON e.student_id = s.id`, []string{"count", "avg(grade)"}},
		{`SELECT MAX(a.id), MAX(b.id) FROM students a JOIN students b ON a.id = b.id`, []string{"max(a.id)", "max(b.id)"}},
		// A qualified name in a one-table query gets the plain heading.
		{`SELECT students.name FROM students`, []string{"name"}},
		{`SELECT s.dept, COUNT(*) FROM students s GROUP BY dept`, []string{"dept", "count"}},
	}
	for _, c := range cases {
		if got := mustExec(t, e, c.q).Columns; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s\n  got  %q\n  want %q", c.q, got, c.want)
		}
	}
}

func TestJoinErrors(t *testing.T) {
	e := joinSetup(t)
	mustExec(t, e, `CREATE TABLE empty (id INT PRIMARY KEY, x TEXT)`)
	cases := []struct{ q, want string }{
		{`SELECT id FROM students s JOIN enrollments e ON e.student_id = s.id`, "column id is ambiguous: it is in s and e; write s.id"},
		{`SELECT s.nope FROM students s JOIN enrollments e ON e.student_id = s.id`, "table students has no column nope"},
		{`SELECT nope FROM students s JOIN enrollments e ON e.student_id = s.id`, "unknown column nope"},
		{`SELECT x.name FROM students s JOIN enrollments e ON e.student_id = s.id`, "unknown table x in x.name"},
		{`SELECT students.name FROM students s JOIN enrollments e ON e.student_id = s.id`, "table students is called s in this query, so write s.name"},
		{`SELECT * FROM students JOIN students ON id = id`, "table students is used twice"},
		{`SELECT * FROM students a JOIN enrollments a ON a.id = 1`, "the name a is used for two tables"},
		{`SELECT * FROM students s JOIN missing m ON m.id = s.id`, "table missing does not exist"},
		// ON can't look ahead at a table that hasn't been joined yet.
		{`SELECT * FROM students s JOIN enrollments e ON c.code = e.course JOIN courses c ON c.code = e.course`, "c is joined after this condition"},
		{`SELECT * FROM students s JOIN enrollments e ON title = e.course JOIN courses c ON c.code = e.course`, "column title is in c, which is joined after this condition"},
		// Errors are found even when no row is read.
		{`SELECT * FROM empty x JOIN students s ON s.name = x.nope`, "table empty has no column nope"},
		{`SELECT * FROM empty x JOIN students s ON s.id = x.x`, "cannot compare x.x (TEXT) with s.id (INT)"},
		// GROUP BY rules, once names are resolved.
		{`SELECT s.name, COUNT(*) FROM students s JOIN enrollments e ON e.student_id = s.id GROUP BY dept`, "column s.name must be listed in GROUP BY"},
		{`SELECT s.name, COUNT(*) FROM students s JOIN enrollments e ON e.student_id = s.id`, "must be listed in GROUP BY"},
		{`SELECT DISTINCT s.name FROM students s JOIN enrollments e ON e.student_id = s.id ORDER BY e.grade`, "ORDER BY e.grade must be in the select list"},
		{`SELECT SUM(s.name) FROM students s JOIN enrollments e ON e.student_id = s.id`, "SUM needs an INT or FLOAT column"},
		// Single-table queries with qualified names.
		{`SELECT x.name FROM students`, "unknown table x in x.name"},
		{`SELECT students.name FROM students s`, "table students is called s in this query, so write s.name"},
		{`SELECT s.dept, name FROM students s GROUP BY dept`, "column name must be listed in GROUP BY"},
		{`UPDATE students SET dept = 'x' WHERE s.id = 1`, "unknown table s in s.id"},
		{`DELETE FROM students WHERE enrollments.id = 1`, "unknown table enrollments"},
		// Syntax.
		{`SELECT * FROM students s RIGHT JOIN enrollments e ON s.id = e.student_id`, "swap the two tables and use LEFT JOIN"},
		{`SELECT * FROM students s FULL JOIN enrollments e ON s.id = e.student_id`, "FULL JOIN is not supported"},
		{`SELECT * FROM students s CROSS JOIN enrollments e`, "CROSS JOIN is not supported"},
		{`SELECT * FROM students s JOIN enrollments e`, "expected ON"},
		{`SELECT * FROM students s LEFT enrollments e ON 1 = 1`, "expected JOIN after LEFT"},
		{`SELECT * FROM students s JOIN enrollments e ON s.id = e.student_id GROUP BY`, "expected column name"},
		{`CREATE TABLE t (a.b INT)`, "column name cannot contain a dot"},
		{`INSERT INTO s.t VALUES (1)`, "table name cannot contain a dot"},
		{`SELECT * FROM s.t`, "table name cannot contain a dot"},
		{`UPDATE students SET s.dept = 'x'`, "column name cannot contain a dot"},
	}
	for _, c := range cases {
		_, err := e.Exec(c.q)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s\n  got  %v\n  want an error containing %q", c.q, err, c.want)
		}
	}
}

// TestJoinRowLimit checks a runaway join stops with an error instead of
// filling memory.
func TestJoinRowLimit(t *testing.T) {
	e := joinSetup(t)
	defer func(n int) { maxJoinRows = n }(maxJoinRows)
	maxJoinRows = 5
	// 4 + 3 + 2 + 1 = 10 pairs, over the limit of 5.
	_, err := e.Exec(`SELECT * FROM students a JOIN students b ON a.id <= b.id`)
	if err == nil || !strings.Contains(err.Error(), "more than 5 rows") {
		t.Fatalf("got %v, want the row limit error", err)
	}
	// LEFT JOIN's unmatched rows count too.
	_, err = e.Exec(`SELECT * FROM students a JOIN students b ON a.id = b.id LEFT JOIN enrollments e ON e.id = 0`)
	if err != nil {
		t.Fatalf("4 rows is under the limit: %v", err)
	}
	maxJoinRows = 3
	_, err = e.Exec(`SELECT * FROM students a LEFT JOIN enrollments e ON e.id = 0`)
	if err == nil || !strings.Contains(err.Error(), "more than 3 rows") {
		t.Fatalf("got %v, want the row limit error", err)
	}
	maxJoinRows = 4
	mustExec(t, e, `SELECT * FROM students a JOIN students b ON a.id = b.id`) // exactly at the limit
}

func TestQualifiedSingleTable(t *testing.T) {
	e := joinSetup(t)
	cases := []struct {
		q    string
		want [][]any
	}{
		{`SELECT students.name FROM students WHERE students.id = 2`, [][]any{{"Sara"}}},
		{`SELECT s.name FROM students s WHERE s.dept = 'cs' ORDER BY s.name DESC`, [][]any{{"Raiyaan"}, {"Ali"}}},
		{`SELECT s.dept, COUNT(*) FROM students s WHERE s.dept IS NOT NULL GROUP BY dept HAVING COUNT(s.id) > 1`, [][]any{{"cs", int64(2)}}},
		{`SELECT DISTINCT dept FROM students s ORDER BY s.dept`, [][]any{{nil}, {"cs"}, {"math"}}},
	}
	for _, c := range cases {
		if got := rows(t, e, c.q); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s\n  got  %v\n  want %v", c.q, got, c.want)
		}
	}
	mustExec(t, e, `UPDATE students SET dept = 'ai' WHERE students.id = 3`)
	mustExec(t, e, `DELETE FROM students WHERE students.name = 'Nobody'`)
	if got := rows(t, e, `SELECT id, dept FROM students`); !reflect.DeepEqual(got, [][]any{
		{int64(1), "cs"}, {int64(2), "math"}, {int64(3), "ai"}}) {
		t.Errorf("after UPDATE and DELETE: %v", got)
	}
	got := mustExec(t, e, `EXPLAIN SELECT s.name FROM students s WHERE s.id = 1`).Message
	if want := "1. lookup students by primary key: id = 1 (1 key)\n2. filter rows: id = 1"; got != want {
		t.Errorf("EXPLAIN:\n%s\nwant\n%s", got, want)
	}
}

func TestJoinExplain(t *testing.T) {
	e := joinSetup(t)
	mustExec(t, e, `CREATE INDEX by_student ON enrollments (student_id)`)
	cases := []struct{ q, want string }{
		{`EXPLAIN SELECT s.name, e.course FROM students s JOIN enrollments e ON e.student_id = s.id`,
			"1. full scan of students as s\n" +
				"2. lookup enrollments as e by index by_student: student_id = s.id, for each different value (up to 1000)\n" +
				"3. hash join on s.id = e.student_id, ON e.student_id = s.id"},
		{`EXPLAIN SELECT s.name FROM enrollments e JOIN students s ON s.id = e.student_id WHERE e.grade > 50`,
			"1. full scan of enrollments as e, keeping rows where grade > 50\n" +
				"2. lookup students as s by primary key: id = e.student_id, for each different value (up to 1000)\n" +
				"3. hash join on e.student_id = s.id, ON s.id = e.student_id\n" +
				"4. filter joined rows: e.grade > 50"},
		// No index on course: the table is read once and hashed.
		{`EXPLAIN SELECT c.title FROM courses c JOIN enrollments e ON e.course = c.code`,
			"1. full scan of courses as c\n" +
				"2. full scan of enrollments as e\n" +
				"3. hash join on c.code = e.course, ON e.course = c.code"},
		// Single-table pieces of WHERE and ON are read with their table, so
		// the planner can use the primary key or an index for them.
		{`EXPLAIN SELECT s.name, e.course FROM students s LEFT JOIN enrollments e ON e.student_id = s.id AND e.student_id IN (1, 2)
			WHERE s.id >= 2 AND e.grade > 50 ORDER BY e.grade DESC LIMIT 3`,
			"1. range scan of students as s by primary key: id >= 2, keeping rows where id >= 2\n" +
				"2. lookup enrollments as e by index by_student: student_id IN (1, 2) (2 values), keeping rows where student_id IN (1, 2)\n" +
				"3. hash left join on s.id = e.student_id, ON e.student_id = s.id AND e.student_id IN (1, 2); rows with no match get NULLs for e\n" +
				"4. filter joined rows: s.id >= 2 AND e.grade > 50\n" +
				"5. sort by e.grade DESC\n" +
				"6. keep the first 3"},
		{`EXPLAIN SELECT a.name FROM students a JOIN students b ON a.id < b.id WHERE b.id = 9`,
			"1. full scan of students as a\n" +
				"2. lookup students as b by primary key: id = 9 (1 key), keeping rows where id = 9\n" +
				"3. join by trying every pair of rows, ON a.id < b.id\n" +
				"4. filter joined rows: b.id = 9"},
		{`EXPLAIN SELECT dept, COUNT(*) FROM students JOIN enrollments ON student_id = students.id GROUP BY dept`,
			"1. full scan of students\n" +
				"2. lookup enrollments by index by_student: student_id = students.id, for each different value (up to 1000)\n" +
				"3. hash join on students.id = enrollments.student_id, ON enrollments.student_id = students.id\n" +
				"4. group by students.dept"},
	}
	for _, c := range cases {
		if got := mustExec(t, e, c.q).Message; got != c.want {
			t.Errorf("%s\n  got\n%s\n  want\n%s", c.q, got, c.want)
		}
	}
	if _, err := e.Exec(`EXPLAIN SELECT nope FROM students s JOIN enrollments e ON e.student_id = s.id`); err == nil {
		t.Error("EXPLAIN of a join with a bad column should fail")
	}
}

// countingStore counts how a table's rows are read.
type countingStore struct {
	*store.Store
	gets, scans int
}

func (c *countingStore) Get(key string) (string, error) {
	if strings.HasPrefix(key, rowPrefix+"big:") {
		c.gets++
	}
	return c.Store.Get(key)
}

func (c *countingStore) Prefix(prefix string, limit int) ([]store.KV, bool) {
	if strings.HasPrefix(prefix, rowPrefix+"big:") {
		c.scans++
	}
	return c.Store.Prefix(prefix, limit)
}

// TestLookupJoin checks a join on the primary key fetches just the rows it
// needs instead of reading the whole table, and falls back to one full read
// when there are too many different values to look up.
func TestLookupJoin(t *testing.T) {
	cs := &countingStore{Store: store.New()}
	e := NewExecutor(cs)
	mustExec(t, e, `CREATE TABLE big (id INT PRIMARY KEY, v TEXT)`)
	mustExec(t, e, `CREATE TABLE small (id INT PRIMARY KEY, big_id INT, f FLOAT)`)
	for i := 0; i < 2000; i++ {
		mustExec(t, e, fmt.Sprintf(`INSERT INTO big VALUES (%d, 'v%d')`, i, i))
	}
	mustExec(t, e, `INSERT INTO small VALUES (1, 5, 7.0), (2, 5, 7.5), (3, 1999, NULL), (4, NULL, 9.0), (5, 4000, 100000000000000000000.0)`)

	cs.gets, cs.scans = 0, 0 // INSERT looked up every key it wrote
	got := rows(t, e, `SELECT s.id, b.v FROM small s LEFT JOIN big b ON b.id = s.big_id`)
	want := [][]any{{int64(1), "v5"}, {int64(2), "v5"}, {int64(3), "v1999"}, {int64(4), nil}, {int64(5), nil}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if cs.scans != 0 || cs.gets != 3 { // 5, 1999 and 4000, each once
		t.Errorf("read big with %d full scans and %d lookups, want 0 and 3", cs.scans, cs.gets)
	}

	// A FLOAT with a fraction is skipped, a whole one is looked up as an INT.
	cs.gets, cs.scans = 0, 0
	got = rows(t, e, `SELECT s.id, b.v FROM small s JOIN big b ON b.id = s.f WHERE s.id < 5`)
	if want := [][]any{{int64(1), "v7"}, {int64(4), "v9"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if cs.scans != 0 || cs.gets != 2 {
		t.Errorf("read big with %d full scans and %d lookups, want 0 and 2", cs.scans, cs.gets)
	}
	// 1e20 is a whole number, but too big to be sure a lookup finds every
	// INT that compares equal to it, so the table is read instead.
	cs.gets, cs.scans = 0, 0
	rows(t, e, `SELECT s.id FROM small s JOIN big b ON b.id = s.f`)
	if cs.scans != 1 || cs.gets != 0 {
		t.Errorf("read big with %d full scans and %d lookups, want 1 and 0", cs.scans, cs.gets)
	}

	// Only NULLs to look up: big isn't read at all.
	cs.gets, cs.scans = 0, 0
	got = rows(t, e, `SELECT s.id, b.v FROM small s LEFT JOIN big b ON b.id = s.big_id WHERE s.id = 4`)
	if want := [][]any{{int64(4), nil}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if cs.scans != 0 || cs.gets != 0 {
		t.Errorf("read big with %d full scans and %d lookups, want none", cs.scans, cs.gets)
	}

	// More than maxLookupValues different values: one full read.
	cs.gets, cs.scans = 0, 0
	got = rows(t, e, `SELECT COUNT(*) FROM big a JOIN big b ON b.id = a.id`)
	if !reflect.DeepEqual(got, [][]any{{int64(2000)}}) {
		t.Fatalf("got %v", got)
	}
	if cs.scans != 2 || cs.gets != 0 {
		t.Errorf("read big with %d full scans and %d lookups, want 2 and 0", cs.scans, cs.gets)
	}
}

// TestJoinShortcutsRandom runs random joins twice, once with the hash join
// and pushed-down conditions and once trying every pair of rows and checking
// everything at the end, and checks both give the same rows. The tables have
// NULLs, repeated join values, INT and FLOAT keys that are sometimes equal,
// and an index the pushed conditions can use.
func TestJoinShortcutsRandom(t *testing.T) {
	e := NewExecutor(store.New())
	mustExec(t, e, `CREATE TABLE a (id INT PRIMARY KEY, k INT, t TEXT)`)
	mustExec(t, e, `CREATE TABLE b (id INT PRIMARY KEY, ak INT, f FLOAT, t TEXT)`)
	mustExec(t, e, `CREATE TABLE c (name TEXT PRIMARY KEY, bid INT, k INT)`)
	mustExec(t, e, `CREATE INDEX by_ak ON b (ak)`)
	rng := rand.New(rand.NewSource(11))
	small := func() string {
		if rng.Intn(6) == 0 {
			return "NULL"
		}
		return fmt.Sprint(rng.Intn(8))
	}
	float := func() string {
		switch rng.Intn(4) {
		case 0:
			return "NULL"
		case 1:
			return fmt.Sprint(rng.Intn(8)) + ".5"
		}
		return fmt.Sprint(rng.Intn(8)) + ".0"
	}
	text := func() string {
		if rng.Intn(6) == 0 {
			return "NULL"
		}
		return "'" + string("xyz"[rng.Intn(3)]) + "'"
	}
	for i := 0; i < 30; i++ {
		mustExec(t, e, fmt.Sprintf(`INSERT INTO a VALUES (%d, %s, %s)`, i, small(), text()))
		mustExec(t, e, fmt.Sprintf(`INSERT INTO b VALUES (%d, %s, %s, %s)`, i, small(), float(), text()))
		mustExec(t, e, fmt.Sprintf(`INSERT INTO c VALUES ('n%d', %s, %s)`, i, small(), small()))
	}

	cond := func(table string, cols ...string) string {
		col := table + "." + cols[rng.Intn(len(cols))]
		ops := []string{"=", "<", ">=", "!="}
		switch rng.Intn(4) {
		case 0:
			return col + " IS NULL"
		case 1:
			return col + " IS NOT NULL"
		case 2:
			if strings.HasSuffix(col, ".t") {
				return col + " IN ('x', 'z')"
			}
			return fmt.Sprintf("%s IN (%d, %d, NULL)", col, rng.Intn(8), rng.Intn(8))
		}
		if strings.HasSuffix(col, ".t") {
			return col + " " + ops[rng.Intn(len(ops))] + " 'y'"
		}
		return fmt.Sprintf("%s %s %d", col, ops[rng.Intn(len(ops))], rng.Intn(8))
	}
	joinKind := func() string {
		if rng.Intn(2) == 0 {
			return "LEFT JOIN"
		}
		return "JOIN"
	}
	on := func(eq string, extra ...string) string {
		parts := []string{eq}
		if rng.Intn(3) == 0 {
			parts[0] = strings.Replace(eq, "=", []string{"<", ">=", "!="}[rng.Intn(3)], 1) // no equality: every pair
		}
		for _, x := range extra {
			if rng.Intn(3) == 0 {
				parts = append(parts, x)
			}
		}
		rng.Shuffle(len(parts), func(i, j int) { parts[i], parts[j] = parts[j], parts[i] })
		return strings.Join(parts, " AND ")
	}
	where := func(conds ...string) string {
		var parts []string
		for _, c := range conds {
			if rng.Intn(3) == 0 {
				parts = append(parts, c)
			}
		}
		if len(parts) == 0 {
			return ""
		}
		if len(parts) > 1 && rng.Intn(4) == 0 {
			return " WHERE " + parts[0] + " OR " + strings.Join(parts[1:], " AND ")
		}
		return " WHERE " + strings.Join(parts, " AND ")
	}

	sorted := func(r [][]any) []string {
		out := make([]string, len(r))
		for i, row := range r {
			out[i] = valuesKey(row)
		}
		sort.Strings(out)
		return out
	}
	for i := 0; i < 600; i++ {
		var q string
		eqAB := []string{"b.ak = a.k", "a.k = b.f", "b.f = a.id", "a.t = b.t", "b.id = a.k"}[rng.Intn(5)]
		switch rng.Intn(5) {
		case 0:
			// FLOAT values looked up in an INT primary key: x.5 can't match.
			q = fmt.Sprintf(`SELECT * FROM b %s a ON %s%s`, joinKind(),
				on("a.id = b.f", cond("a", "k", "t"), "b.ak = a.k"),
				where(cond("a", "k"), cond("b", "ak", "id"), "a.id IS NULL"))
		case 1, 2:
			q = fmt.Sprintf(`SELECT * FROM a %s b ON %s%s`, joinKind(),
				on(eqAB, cond("b", "ak", "f", "t"), cond("a", "k", "t"), "a.id < b.id"),
				where(cond("a", "id", "k", "t"), cond("b", "ak", "f", "t"), "b.id IS NULL", "a.k = b.ak"))
		default:
			q = fmt.Sprintf(`SELECT * FROM a %s b ON %s %s c ON %s%s`, joinKind(),
				on(eqAB, cond("b", "ak", "f")), joinKind(),
				on([]string{"c.bid = b.id", "c.k = a.k", "c.k = b.f"}[rng.Intn(3)], cond("c", "k"), cond("a", "t")),
				where(cond("a", "id", "k"), cond("b", "ak", "id"), cond("c", "k", "bid"), "c.name IS NULL"))
		}
		e.noJoinShortcuts = false
		fast, err1 := e.Exec(q)
		e.noJoinShortcuts = true
		slow, err2 := e.Exec(q)
		if err1 != nil || err2 != nil {
			t.Fatalf("%s\n  errors: %v / %v", q, err1, err2)
		}
		if !reflect.DeepEqual(sorted(fast.Rows), sorted(slow.Rows)) {
			t.Fatalf("%s\n  with shortcuts: %d rows %v\n  without:        %d rows %v", q, len(fast.Rows), fast.Rows, len(slow.Rows), slow.Rows)
		}
	}
}
