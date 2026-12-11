package sql

import (
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"

	"github.com/ABDULRAIYAAN/vaultdb/internal/store"
)

func TestParseOffset(t *testing.T) {
	cases := []struct {
		q             string
		limit, offset int
	}{
		{`SELECT * FROM t`, -1, 0},
		{`SELECT * FROM t LIMIT 10 OFFSET 20`, 10, 20},
		{`SELECT * FROM t OFFSET 20 LIMIT 10`, 10, 20}, // either order, as in Postgres
		{`SELECT * FROM t OFFSET 3`, -1, 3},            // no LIMIT: everything after the first 3
		{`select * from t limit 0 offset 0`, 0, 0},
		{`SELECT * FROM t ORDER BY a DESC OFFSET 1`, -1, 1},
		{`SELECT * FROM t WHERE a = 1 OFFSET 2`, -1, 2},
		{`SELECT a, COUNT(*) FROM t GROUP BY a HAVING COUNT(*) > 1 OFFSET 1 LIMIT 1`, 1, 1},
	}
	for _, c := range cases {
		st, err := Parse(c.q)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.q, err)
		}
		sel := st.(Select)
		if sel.Limit != c.limit || sel.Offset != c.offset {
			t.Errorf("%s: LIMIT %d OFFSET %d, want LIMIT %d OFFSET %d", c.q, sel.Limit, sel.Offset, c.limit, c.offset)
		}
	}

	// OFFSET is a word, not a keyword, so it still works as a column name,
	// and right after a table it means OFFSET, not an alias.
	st, err := Parse(`SELECT offset FROM t WHERE offset > 1 ORDER BY offset`)
	if err != nil {
		t.Fatal(err)
	}
	if sel := st.(Select); sel.Items[0].Column != "offset" || sel.OrderBy != "offset" || sel.Offset != 0 {
		t.Errorf("column called offset parsed as %+v", sel)
	}
	st, err = Parse(`SELECT * FROM t AS offset`)
	if err != nil || st.(Select).Alias != "offset" {
		t.Errorf("AS offset: %+v, %v", st, err)
	}
	if st, err := Parse(`SELECT * FROM t OFFSET 4`); err != nil || st.(Select).Alias != "" || st.(Select).Offset != 4 {
		t.Errorf("FROM t OFFSET 4: %+v, %v", st, err)
	}

	bad := map[string]string{
		`SELECT * FROM t OFFSET`:               "OFFSET needs a whole number, found end of query",
		`SELECT * FROM t OFFSET ten`:           "OFFSET needs a whole number",
		`SELECT * FROM t OFFSET -1`:            "OFFSET needs a whole number",
		`SELECT * FROM t OFFSET 1.5`:           "OFFSET needs a whole number",
		`SELECT * FROM t LIMIT 2 OFFSET x`:     "OFFSET needs a whole number",
		`SELECT * FROM t OFFSET 1 OFFSET 2`:    "after the end",
		`SELECT * FROM t LIMIT 1 LIMIT 2`:      "after the end",
		`SELECT * FROM t OFFSET 1 WHERE a = 1`: "after the end",
	}
	for q, want := range bad {
		if _, err := Parse(q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) error = %v, want it to mention %q", q, err, want)
		}
	}
}

func TestOffset(t *testing.T) {
	e := setup(t) // ids -5, 1, 2, 3; gpa NULL, 3.2, 3.6, 3.9
	cases := []struct {
		q    string
		want [][]any
	}{
		{`SELECT id FROM students OFFSET 1`, [][]any{{int64(1)}, {int64(2)}, {int64(3)}}},
		{`SELECT id FROM students LIMIT 2 OFFSET 1`, [][]any{{int64(1)}, {int64(2)}}},
		{`SELECT id FROM students OFFSET 1 LIMIT 2`, [][]any{{int64(1)}, {int64(2)}}},
		{`SELECT id FROM students LIMIT 10 OFFSET 3`, [][]any{{int64(3)}}},
		{`SELECT id FROM students OFFSET 4`, nil}, // exactly the end
		{`SELECT id FROM students OFFSET 100`, nil},
		{`SELECT id FROM students LIMIT 0 OFFSET 1`, nil},
		{`SELECT id FROM students OFFSET 0`, [][]any{{int64(-5)}, {int64(1)}, {int64(2)}, {int64(3)}}},
		// OFFSET runs after WHERE and ORDER BY.
		{`SELECT name FROM students WHERE gpa IS NOT NULL ORDER BY gpa DESC OFFSET 1`, [][]any{{"Sara"}, {"Ali"}}},
		{`SELECT name FROM students WHERE id > 0 ORDER BY name LIMIT 1 OFFSET 1`, [][]any{{"Raiyaan"}}},
		// An aggregate without GROUP BY gives one row, which OFFSET 1 skips.
		{`SELECT COUNT(*) FROM students OFFSET 1`, nil},
		{`SELECT COUNT(*) FROM students OFFSET 0 LIMIT 1`, [][]any{{int64(4)}}},
		// With DISTINCT, OFFSET counts distinct rows: active is TRUE, TRUE,
		// FALSE, FALSE in id order, so the distinct values are FALSE, TRUE.
		{`SELECT DISTINCT active FROM students ORDER BY active OFFSET 1`, [][]any{{true}}},
		{`SELECT DISTINCT active FROM students ORDER BY active LIMIT 1 OFFSET 1`, [][]any{{true}}},
		{`SELECT DISTINCT active FROM students OFFSET 2`, nil},
	}
	for _, c := range cases {
		if got := rows(t, e, c.q); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s\n got %v\nwant %v", c.q, got, c.want)
		}
	}

	// A column can be called offset and used like any other.
	mustExec(t, e, `CREATE TABLE log (id INT PRIMARY KEY, offset INT)`)
	mustExec(t, e, `INSERT INTO log VALUES (1, 30), (2, 10), (3, 20)`)
	if got, want := rows(t, e, `SELECT offset FROM log WHERE offset > 5 ORDER BY offset OFFSET 1`), [][]any{{int64(20)}, {int64(30)}}; !reflect.DeepEqual(got, want) {
		t.Errorf("column called offset: got %v, want %v", got, want)
	}
}

func TestOffsetGroups(t *testing.T) {
	e := setupGroups(t) // depts: NULL (1 row), eng (3), sales (2)
	cases := []struct {
		q    string
		want [][]any
	}{
		// OFFSET counts groups, not the rows inside them.
		{`SELECT dept, COUNT(*) FROM staff GROUP BY dept OFFSET 1`, [][]any{{"eng", int64(3)}, {"sales", int64(2)}}},
		{`SELECT dept, COUNT(*) FROM staff GROUP BY dept ORDER BY COUNT(*) DESC LIMIT 1 OFFSET 1`, [][]any{{"sales", int64(2)}}},
		{`SELECT dept FROM staff GROUP BY dept HAVING COUNT(*) > 1 OFFSET 1`, [][]any{{"sales"}}},
		{`SELECT dept FROM staff GROUP BY dept OFFSET 3`, nil},
		// DISTINCT over groups: four (dept, year) groups, but only two years.
		{`SELECT DISTINCT year FROM staff GROUP BY dept, year ORDER BY year OFFSET 1`, [][]any{{int64(2025)}}},
	}
	for _, c := range cases {
		if got := rows(t, e, c.q); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s\n got %v\nwant %v", c.q, got, c.want)
		}
	}
}

func TestOffsetJoin(t *testing.T) {
	e := joinSetup(t)
	q := `SELECT s.name, e.grade FROM students s JOIN enrollments e ON e.student_id = s.id ORDER BY grade DESC LIMIT 2 OFFSET 1`
	if got, want := rows(t, e, q), [][]any{{"Ali", int64(80)}, {"Ali", int64(45)}}; !reflect.DeepEqual(got, want) {
		t.Errorf("%s\n got %v\nwant %v", q, got, want)
	}
	// The alias rule: "students OFFSET 1" is an offset, not a table alias.
	q = `SELECT name FROM students OFFSET 3`
	if got, want := rows(t, e, q), [][]any{{"Nobody"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("%s\n got %v\nwant %v", q, got, want)
	}
}

func TestExplainOffset(t *testing.T) {
	e := setup(t)
	cases := []struct{ q, want string }{
		{`EXPLAIN SELECT * FROM students ORDER BY name LIMIT 10 OFFSET 20`,
			"1. full scan of students\n2. sort by name\n3. skip the first 20\n4. keep the next 10"},
		{`EXPLAIN SELECT * FROM students OFFSET 5`,
			"1. full scan of students\n2. skip the first 5"},
		{`EXPLAIN SELECT * FROM students LIMIT 3 OFFSET 0`,
			"1. full scan of students\n2. keep the first 3"},
	}
	for _, c := range cases {
		if got := mustExec(t, e, c.q).Message; got != c.want {
			t.Errorf("%s\n got %q\nwant %q", c.q, got, c.want)
		}
	}
}

// TestOffsetPages reads a result one page at a time, for every page size, and
// checks the pages put back together are exactly the whole result: no row
// skipped, none repeated. It also checks random LIMIT/OFFSET pairs against
// slicing the whole result by hand. Plain, DISTINCT and GROUP BY queries go
// through different code, so all three are covered.
func TestOffsetPages(t *testing.T) {
	e := NewExecutor(store.New())
	mustExec(t, e, `CREATE TABLE n (id INT PRIMARY KEY, grp INT, v TEXT)`)
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 47; i++ {
		mustExec(t, e, fmt.Sprintf(`INSERT INTO n VALUES (%d, %d, 'v%d')`, i, rng.Intn(9), rng.Intn(20)))
	}
	queries := []string{
		`SELECT id, v FROM n ORDER BY v`,
		`SELECT DISTINCT v FROM n ORDER BY v DESC`,
		`SELECT grp, COUNT(*) FROM n GROUP BY grp`,
		`SELECT DISTINCT COUNT(*) FROM n GROUP BY grp ORDER BY COUNT(*)`,
	}
	for _, q := range queries {
		all := rows(t, e, q)
		for size := 1; size <= len(all)+1; size++ {
			var joined [][]any
			for off := 0; ; off += size {
				got := rows(t, e, fmt.Sprintf("%s LIMIT %d OFFSET %d", q, size, off))
				if len(got) == 0 {
					break
				}
				if off > len(all) {
					t.Fatalf("%s LIMIT %d OFFSET %d: still returning rows past the end: %v", q, size, off, got)
				}
				joined = append(joined, got...)
			}
			if !reflect.DeepEqual(joined, all) {
				t.Fatalf("%s in pages of %d:\n got %v\nwant %v", q, size, joined, all)
			}
		}
		for i := 0; i < 50; i++ {
			off, lim := rng.Intn(len(all)+3), rng.Intn(len(all)+3)-1
			lo, hi := min(off, len(all)), len(all)
			if lim >= 0 {
				hi = min(lo+lim, hi)
			}
			want := all[lo:hi]
			suffix := fmt.Sprintf(" OFFSET %d", off)
			if lim >= 0 {
				suffix = fmt.Sprintf(" LIMIT %d", lim) + suffix
			}
			got := rows(t, e, q+suffix)
			if len(want) == 0 {
				want = nil
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s%s\n got %v\nwant %v", q, suffix, got, want)
			}
		}
	}
}
