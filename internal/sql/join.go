package sql

import (
	"fmt"
	"math"
	"strings"
)

// Joins
//
//	SELECT s.name, e.course
//	FROM students s JOIN enrollments e ON e.student_id = s.id
//	WHERE e.grade >= 50
//
// A join reads each table once and glues rows together side by side, so a
// joined row is just a longer row: the columns of students, then the columns
// of enrollments. Everything after that (WHERE, GROUP BY, ORDER BY, DISTINCT,
// LIMIT) is the same code a single-table SELECT uses, run over a made-up
// schema whose columns are called "s.id", "s.name", ..., "e.course".
//
// To get there, every column name in the query is first resolved to one of
// those full names: "s.name" is checked against the table called s, and a
// plain "course" is looked up in every table and must be in exactly one of
// them. After that, the rest of the executor never sees a short name.
//
// How the rows are found, for each JOIN in order:
//
//  1. Push conditions down. WHERE (and ON) are split at their top-level ANDs.
//     A piece that only uses one table, like e.grade >= 50, is handed to that
//     table's own read, so the planner can use the primary key or an index
//     for it and fewer rows reach the join. The whole condition is still
//     checked on every joined row afterwards, so this can only save work.
//     The one exception is the right side of a LEFT JOIN: a WHERE piece about
//     that table must see the NULL rows the join adds, so it is not pushed.
//  2. Hash join. If ON contains "a.x = b.y" with b the table being joined and
//     a one of the tables before it, the new table's rows are put in a hash
//     map by y, and each row so far only looks up its own x in the map,
//     instead of being tried against every row. That turns n * m checks into
//     about n + m. NULL never equals anything, so NULL keys are left out.
//     When the new table's side of that equality is its primary key, or has
//     an index, and the rows so far hold at most 1,000 different values for
//     it, the table isn't even read in full: "b.y IN (those values)" is added
//     to its pushed conditions, and the planner turns that into one key
//     lookup per value. So joining 100 orders to 20,000 customers reads 100
//     customers, not 20,000.
//  3. Otherwise (ON is something like a.start < b.end) every pair is tried.
//
// For a LEFT JOIN, a row that found no partner is kept once, with NULL in
// every column of the new table.

// maxJoinRows stops a join that would produce more rows than any sane query
// needs, such as two big tables joined on a condition that is almost always
// true, before it uses up the server's memory.
var maxJoinRows = 1_000_000

// maxLookupValues is how many different join values a lookup join fetches
// one by one. Past that, reading the whole table once is about as fast.
const maxLookupValues = 1000

// joinSource is one table in a joined SELECT.
type joinSource struct {
	table string  // the stored table
	name  string  // what the query calls it: its alias, or the table's name
	s     *schema // the table's own schema
	first int     // where its columns start in a joined row
	left  bool    // reached by a LEFT JOIN, so its columns can be NULL
	on    Expr    // the JOIN's condition, with full column names (nil for the first table)
}

// joinPlan is a joined SELECT, checked and ready to run.
type joinPlan struct {
	sources  []joinSource
	s        *schema  // the joined row: every table's columns, named "name.col"
	sel      Select   // the query with every column name resolved to "name.col"
	headings []string // the result's column headings (see joinHeadings)
	pushed   []Expr   // per table: the conditions read with it (plain names), or nil
	keys     []*equiKey
	lookup   []string // per table: its hash join column, if rows can be fetched by it (see lookupColumn)
}

// equiKey is the "a.x = b.y" in an ON that a hash join can use. Both are
// positions in the joined row: left in an earlier table, right in the new one.
type equiKey struct{ left, right int }

// planJoin loads the tables, resolves every name and works out the plan. Like
// a single-table SELECT, it reports a bad table or column name before any row
// is read, so a typo is caught even on empty tables.
func (e *Executor) planJoin(sel Select) (*joinPlan, error) {
	p := &joinPlan{s: &schema{}}
	add := func(table, alias string, left bool, on Expr) error {
		name := alias
		if name == "" {
			name = table
		}
		for _, src := range p.sources {
			if src.name == name {
				if alias == "" {
					return fmt.Errorf("table %s is used twice; give one of them an alias, like JOIN %s AS other", table, table)
				}
				return fmt.Errorf("the name %s is used for two tables in FROM", name)
			}
		}
		s, err := e.loadSchema(table)
		if err != nil {
			return err
		}
		src := joinSource{table: table, name: name, s: s, first: len(p.s.Columns), left: left, on: on}
		for _, c := range s.Columns {
			p.s.Columns = append(p.s.Columns, column{Name: name + "." + c.Name, Type: c.Type})
		}
		p.sources = append(p.sources, src)
		return nil
	}
	if err := add(sel.Table, sel.Alias, false, nil); err != nil {
		return nil, err
	}
	for _, j := range sel.Joins {
		if err := add(j.Table, j.Alias, j.Left, j.On); err != nil {
			return nil, err
		}
	}

	var err error
	if p.sel, err = mapSelect(sel, p.resolver(len(p.sources))); err != nil {
		return nil, err
	}
	p.headings = joinHeadings(p.sel, p.s)
	p.sel.Joins = nil // their ON conditions live in the sources, resolved below
	for i := 1; i < len(p.sources); i++ {
		src := &p.sources[i]
		// ON can use the tables joined so far and this one, not later ones:
		// when this ON runs, the later tables have not been read yet.
		if src.on, err = mapColumns(src.on, p.resolver(i+1)); err != nil {
			return nil, fmt.Errorf("ON of JOIN %s: %w", src.table, err)
		}
	}
	if err := checkGrouping(p.sel); err != nil {
		return nil, err
	}
	if err := checkDistinctOrder(p.sel); err != nil {
		return nil, err
	}

	// Push single-table conditions down to that table's read.
	p.pushed = make([]Expr, len(p.sources))
	p.keys = make([]*equiKey, len(p.sources))
	p.lookup = make([]string, len(p.sources))
	push := func(i int, cond Expr) {
		plain, _ := mapColumns(cond, func(name string) (string, error) {
			return strings.TrimPrefix(name, p.sources[i].name+"."), nil
		})
		p.pushed[i] = and(p.pushed[i], plain)
	}
	if !e.noJoinShortcuts {
		for _, cond := range conjuncts(p.sel.Where, nil) {
			if i := p.owner(cond); i >= 0 && !p.sources[i].left {
				push(i, cond)
			}
		}
	}
	for i := 1; i < len(p.sources) && !e.noJoinShortcuts; i++ {
		src := p.sources[i]
		for _, cond := range conjuncts(src.on, nil) {
			if p.owner(cond) == i {
				push(i, cond) // safe for LEFT JOIN too: a row that fails it can never match
				continue
			}
			// Use the first equality, or a later one that can look rows up
			// by key if the first can't.
			if k := p.equiKey(i, cond); k != nil && (p.keys[i] == nil || p.lookup[i] == "") {
				p.keys[i] = k
				p.lookup[i] = p.lookupColumn(i, k)
			}
		}
		// A comparison between types that can never be equal is a mistake
		// in the query. A hash join would quietly find no matches, so it is
		// reported here instead, before any row is read.
		if k := p.keys[i]; k != nil {
			l, r := p.s.Columns[k.left], p.s.Columns[k.right]
			if !comparableTypes(l.Type, r.Type) {
				return nil, fmt.Errorf("ON of JOIN %s: cannot compare %s (%s) with %s (%s)", src.table, l.Name, l.Type, r.Name, r.Type)
			}
		}
	}
	return p, nil
}

// joinHeadings names the result columns the way a single-table query would,
// "course" rather than "e.course", unless two of them would then look the
// same: SELECT a.name, b.name shows "a.name" and "b.name", and SELECT * shows
// "s.id" and "e.id" when both tables have an id.
func joinHeadings(sel Select, s *schema) []string {
	short := func(full string) string { return full[strings.IndexByte(full, '.')+1:] }
	var full, plain []string
	if len(sel.Items) == 0 {
		for _, c := range s.Columns {
			full = append(full, c.Name)
			plain = append(plain, short(c.Name))
		}
	} else {
		for _, it := range sel.Items {
			full = append(full, it.Name())
			if it.Agg != nil {
				agg := *it.Agg
				if agg.Column != "" {
					agg.Column = short(agg.Column)
				}
				plain = append(plain, agg.Name())
			} else {
				plain = append(plain, short(it.Column))
			}
		}
	}
	count := map[string]int{}
	for _, h := range plain {
		count[h]++
	}
	for i, h := range plain {
		if count[h] > 1 {
			plain[i] = full[i]
		}
	}
	return plain
}

// resolver turns the column names in a query into full "name.col" names,
// looking only at the first n tables.
func (p *joinPlan) resolver(n int) func(string) (string, error) {
	return func(name string) (string, error) {
		if dot := strings.IndexByte(name, '.'); dot >= 0 {
			tab, col := name[:dot], name[dot+1:]
			for i, src := range p.sources {
				if src.name != tab {
					continue
				}
				if src.s.index(col) < 0 {
					return "", fmt.Errorf("table %s has no column %s", src.table, col)
				}
				if i >= n {
					return "", fmt.Errorf("%s is joined after this condition, so it cannot be used here yet", tab)
				}
				return name, nil
			}
			for _, src := range p.sources {
				if src.table == tab {
					return "", fmt.Errorf("table %s is called %s in this query, so write %s.%s", tab, src.name, src.name, col)
				}
			}
			return "", fmt.Errorf("unknown table %s in %s", tab, name)
		}
		var found []string
		for _, src := range p.sources[:n] {
			if src.s.index(name) >= 0 {
				found = append(found, src.name)
			}
		}
		switch len(found) {
		case 0:
			for _, src := range p.sources[n:] {
				if src.s.index(name) >= 0 {
					return "", fmt.Errorf("column %s is in %s, which is joined after this condition", name, src.name)
				}
			}
			return "", fmt.Errorf("unknown column %s", name)
		case 1:
			return found[0] + "." + name, nil
		}
		return "", fmt.Errorf("column %s is ambiguous: it is in %s; write %s.%s", name, strings.Join(found, " and "), found[0], name)
	}
}

// owner is the one table every column in cond belongs to, or -1 if cond
// uses no column or columns of more than one table.
func (p *joinPlan) owner(cond Expr) int {
	owner := -1
	for _, name := range columnNames(cond, nil) {
		i := p.sourceOf(p.s.index(name))
		if owner >= 0 && i != owner {
			return -1
		}
		owner = i
	}
	return owner
}

// sourceOf is the table a joined-row position belongs to.
func (p *joinPlan) sourceOf(col int) int {
	for i := len(p.sources) - 1; i > 0; i-- {
		if col >= p.sources[i].first {
			return i
		}
	}
	return 0
}

// equiKey returns cond as a hash join key for table i, if it is "x = y" with
// one column from table i and the other from a table before it.
func (p *joinPlan) equiKey(i int, cond Expr) *equiKey {
	b, ok := cond.(Binary)
	if !ok || b.Op != "=" {
		return nil
	}
	l, ok1 := b.Left.(ColumnRef)
	r, ok2 := b.Right.(ColumnRef)
	if !ok1 || !ok2 {
		return nil
	}
	li, ri := p.s.index(l.Name), p.s.index(r.Name)
	if p.sourceOf(li) == i {
		li, ri = ri, li
	}
	if p.sourceOf(ri) != i || p.sourceOf(li) >= i {
		return nil
	}
	return &equiKey{left: li, right: ri}
}

// lookupColumn is the name (in table i) of a hash join's column if the
// planner can fetch rows by it: the primary key or an indexed column.
func (p *joinPlan) lookupColumn(i int, k *equiKey) string {
	src := p.sources[i]
	col := src.s.Columns[k.right-src.first]
	if col.PK {
		return col.Name
	}
	for _, ix := range src.s.Indexes {
		if ix.Column == col.Name {
			return col.Name
		}
	}
	return ""
}

// lookupValues lists the different non-NULL values at position col of rows,
// as literals for an IN list on a column of type typ. It returns false if
// there are more than maxLookupValues, or a value that a key lookup can't
// find exactly: a FLOAT with a fraction can never equal an INT, so it is
// skipped, but a whole FLOAT past 2^53 is equal (as SQL compares them) to
// several INTs, and a lookup would only find one of them.
func lookupValues(rows [][]any, col int, typ Type) ([]Expr, bool) {
	seen := map[any]bool{}
	var list []Expr
	for _, r := range rows {
		v := r[col]
		if v == nil || seen[hashKey(v)] {
			continue
		}
		seen[hashKey(v)] = true
		if f, ok := v.(float64); ok && typ == TypeInt {
			if f != math.Trunc(f) {
				continue
			}
			if math.Abs(f) > 1<<53 {
				return nil, false
			}
			v = int64(f)
		}
		if len(list) == maxLookupValues {
			return nil, false
		}
		list = append(list, Literal{Value: v})
	}
	return list, true
}

func comparableTypes(a, b Type) bool {
	numeric := func(t Type) bool { return t == TypeInt || t == TypeFloat }
	return a == b || numeric(a) && numeric(b)
}

// hashKey is the map key for a join value. Numbers go in as float64, so the
// INT 2 and the FLOAT 2.0, which are equal in SQL, land in the same bucket.
// Two huge INTs can share a bucket after rounding; that only costs an extra
// ON check, which then tells them apart.
func hashKey(v any) any {
	if f, ok := toFloat(v); ok {
		return f
	}
	return v
}

// selectJoin runs a SELECT with JOINs.
func (e *Executor) selectJoin(sel Select) (Result, error) {
	p, err := e.planJoin(sel)
	if err != nil {
		return Result{}, err
	}
	rows, err := e.joinRows(p)
	if err != nil {
		return Result{}, err
	}
	res, err := finishSelect(p.sel, p.s, rows)
	if err != nil {
		return Result{}, err
	}
	res.Columns = p.headings
	return res, nil
}

// joinRows reads every table and glues the rows together.
func (e *Executor) joinRows(p *joinPlan) ([]storedRow, error) {
	width := len(p.s.Columns)
	first := p.sources[0]
	base, err := e.matchingRows(first.table, first.s, p.pushed[0])
	if err != nil {
		return nil, err
	}
	cur := make([][]any, len(base))
	for n, r := range base {
		cur[n] = make([]any, width)
		copy(cur[n], r.vals)
	}

	for i := 1; i < len(p.sources); i++ {
		src := p.sources[i]
		filter, read := p.pushed[i], true
		if name := p.lookup[i]; name != "" {
			col := src.s.Columns[src.s.index(name)]
			if list, ok := lookupValues(cur, p.keys[i].left, col.Type); ok {
				if len(list) == 0 {
					read = false // nothing to join with: every row so far has NULL there
				}
				filter = and(filter, In{Expr: ColumnRef{Name: name}, List: list})
			}
		}
		var right []storedRow
		if read {
			if right, err = e.matchingRows(src.table, src.s, filter); err != nil {
				return nil, err
			}
		}
		var buckets map[any][]int
		if k := p.keys[i]; k != nil {
			buckets = make(map[any][]int, len(right))
			for n, r := range right {
				if v := r.vals[k.right-src.first]; v != nil {
					buckets[hashKey(v)] = append(buckets[hashKey(v)], n)
				}
			}
		}
		var next [][]any
		scratch := make([]any, width)
		try := func(l []any, r storedRow) (bool, error) {
			copy(scratch, l)
			copy(scratch[src.first:], r.vals)
			v, err := eval(src.on, p.s, scratch)
			if err != nil || v != true {
				return false, err
			}
			if len(next) >= maxJoinRows {
				return false, fmt.Errorf("the join makes more than %d rows; add a condition to ON or WHERE", maxJoinRows)
			}
			next = append(next, append([]any(nil), scratch...))
			return true, nil
		}
		for _, l := range cur {
			matched := false
			if k := p.keys[i]; k != nil {
				if v := l[k.left]; v != nil {
					for _, n := range buckets[hashKey(v)] {
						ok, err := try(l, right[n])
						if err != nil {
							return nil, err
						}
						matched = matched || ok
					}
				}
			} else {
				for _, r := range right {
					ok, err := try(l, r)
					if err != nil {
						return nil, err
					}
					matched = matched || ok
				}
			}
			if !matched && src.left {
				if len(next) >= maxJoinRows {
					return nil, fmt.Errorf("the join makes more than %d rows; add a condition to ON or WHERE", maxJoinRows)
				}
				next = append(next, l) // the new table's columns are still NULL
			}
		}
		cur = next
	}

	out := make([]storedRow, 0, len(cur))
	for _, vals := range cur {
		if p.sel.Where != nil {
			v, err := eval(p.sel.Where, p.s, vals)
			if err != nil {
				return nil, err
			}
			if v != true {
				continue
			}
		}
		out = append(out, storedRow{vals: vals})
	}
	return out, nil
}

// explainJoin describes how a joined SELECT would run.
func (e *Executor) explainJoin(sel Select) ([]string, error) {
	p, err := e.planJoin(sel)
	if err != nil {
		return nil, err
	}
	var steps []string
	for i, src := range p.sources {
		label := src.table
		if src.name != src.table {
			label += " as " + src.name
		}
		a := planAccess(src.table, src.s, p.pushed[i])
		step := a.describe(label)
		if name := p.lookup[i]; name != "" && a.kind != noRows {
			// Plan with a stand-in value to see how the lookup would go.
			col := src.s.Columns[src.s.index(name)]
			stand := map[Type]any{TypeInt: int64(0), TypeFloat: 0.0, TypeText: "", TypeBool: false}[col.Type]
			la := planAccess(src.table, src.s, and(p.pushed[i], In{Expr: ColumnRef{Name: name}, List: []Expr{Literal{Value: stand}}}))
			if la.kind == keyLookup && la.col == name {
				by := "primary key"
				if la.index != "" {
					by = "index " + la.index
				}
				step = fmt.Sprintf("lookup %s by %s: %s = %s, for each different value (up to %d)",
					label, by, name, p.s.Columns[p.keys[i].left].Name, maxLookupValues)
			}
		}
		if p.pushed[i] != nil && a.kind != noRows {
			step += ", keeping rows where " + exprString(p.pushed[i])
		}
		steps = append(steps, step)
		if i == 0 {
			continue
		}
		kind := "join"
		if src.left {
			kind = "left join"
		}
		if k := p.keys[i]; k != nil {
			step = fmt.Sprintf("hash %s on %s = %s", kind, p.s.Columns[k.left].Name, p.s.Columns[k.right].Name)
		} else {
			step = fmt.Sprintf("%s by trying every pair of rows", kind)
		}
		step += ", ON " + exprString(src.on)
		if src.left {
			step += "; rows with no match get NULLs for " + src.name
		}
		steps = append(steps, step)
	}
	if p.sel.Where != nil {
		steps = append(steps, "filter joined rows: "+exprString(p.sel.Where))
	}
	return append(steps, selectSteps(p.sel)...), nil
}

// and joins two conditions with AND; nil means no condition.
func and(a, b Expr) Expr {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	}
	return Binary{Op: "AND", Left: a, Right: b}
}

// mapColumns returns ex with every column name replaced by f's answer. The
// columns inside aggregates (in HAVING) are replaced too.
func mapColumns(ex Expr, f func(string) (string, error)) (Expr, error) {
	var err error
	mapAll := func(list []Expr) []Expr {
		out := make([]Expr, len(list))
		for i, item := range list {
			if err == nil {
				out[i], err = mapColumns(item, f)
			}
		}
		return out
	}
	switch x := ex.(type) {
	case ColumnRef:
		name, err := f(x.Name)
		return ColumnRef{Name: name}, err
	case AggregateRef:
		if x.Agg.Column != "" {
			x.Agg.Column, err = f(x.Agg.Column)
		}
		return x, err
	case Binary:
		parts := mapAll([]Expr{x.Left, x.Right})
		return Binary{Op: x.Op, Left: parts[0], Right: parts[1]}, err
	case Not:
		parts := mapAll([]Expr{x.Expr})
		return Not{Expr: parts[0]}, err
	case IsNull:
		parts := mapAll([]Expr{x.Expr})
		return IsNull{Expr: parts[0], Negate: x.Negate}, err
	case In:
		parts := mapAll(append([]Expr{x.Expr}, x.List...))
		return In{Expr: parts[0], List: parts[1:], Negate: x.Negate}, err
	case Like:
		parts := mapAll([]Expr{x.Expr, x.Pattern})
		return Like{Expr: parts[0], Pattern: parts[1], Negate: x.Negate}, err
	case Between:
		parts := mapAll([]Expr{x.Expr, x.Low, x.High})
		return Between{Expr: parts[0], Low: parts[1], High: parts[2], Negate: x.Negate}, err
	}
	return ex, nil
}

// mapSelect returns sel with every column name outside the JOINs replaced
// by f's answer: the select list, WHERE, GROUP BY, HAVING and ORDER BY.
func mapSelect(sel Select, f func(string) (string, error)) (Select, error) {
	var err error
	name := func(n string) string {
		if n == "" || err != nil { // "" is COUNT(*) or no ORDER BY
			return n
		}
		n, err = f(n)
		return n
	}
	out := sel
	out.Items = make([]SelectItem, len(sel.Items))
	for i, it := range sel.Items {
		if it.Agg != nil {
			agg := *it.Agg
			agg.Column = name(agg.Column)
			it.Agg = &agg
		}
		it.Column = name(it.Column)
		out.Items[i] = it
	}
	out.GroupBy = make([]string, len(sel.GroupBy))
	for i, g := range sel.GroupBy {
		out.GroupBy[i] = name(g)
	}
	if len(sel.GroupBy) == 0 {
		out.GroupBy = nil
	}
	out.OrderBy = name(sel.OrderBy)
	if sel.OrderAgg != nil {
		agg := *sel.OrderAgg
		agg.Column = name(agg.Column)
		out.OrderAgg = &agg
	}
	if err != nil {
		return out, err
	}
	if out.Where, err = mapColumns(sel.Where, f); err != nil {
		return out, err
	}
	out.Having, err = mapColumns(sel.Having, f)
	return out, err
}

// columnNames lists every column name an expression uses, aggregates included.
func columnNames(ex Expr, out []string) []string {
	mapColumns(ex, func(name string) (string, error) {
		out = append(out, name)
		return name, nil
	})
	return out
}

// qualified reports whether a SELECT has JOINs or a column written as
// table.column. Those can only be checked against the GROUP BY rules once
// the executor knows which table each name belongs to.
func (s Select) qualified() bool {
	if len(s.Joins) > 0 {
		return true
	}
	names := append([]string{s.OrderBy}, s.GroupBy...)
	for _, it := range s.Items {
		names = append(names, it.Column)
		if it.Agg != nil {
			names = append(names, it.Agg.Column)
		}
	}
	if s.OrderAgg != nil {
		names = append(names, s.OrderAgg.Column)
	}
	names = columnNames(s.Having, columnNames(s.Where, names))
	for _, n := range names {
		if strings.Contains(n, ".") {
			return true
		}
	}
	return false
}

// singleTable removes the table name (or alias) from qualified column names
// in a statement on one table, so "students.gpa" becomes "gpa". A qualifier
// that names some other table is an error.
func singleTable(table, alias string) func(string) (string, error) {
	return func(name string) (string, error) {
		dot := strings.IndexByte(name, '.')
		if dot < 0 {
			return name, nil
		}
		tab := name[:dot]
		switch {
		case alias != "" && tab == alias, alias == "" && tab == table:
			return name[dot+1:], nil
		case tab == table:
			return "", fmt.Errorf("table %s is called %s in this query, so write %s.%s", table, alias, alias, name[dot+1:])
		}
		return "", fmt.Errorf("unknown table %s in %s", tab, name)
	}
}

// resolveSingle prepares a SELECT on one table: qualified names lose their
// table name, and the GROUP BY rules the parser skipped are checked.
func resolveSingle(sel Select) (Select, error) {
	if !sel.qualified() {
		return sel, nil
	}
	out, err := mapSelect(sel, singleTable(sel.Table, sel.Alias))
	if err != nil {
		return out, err
	}
	if err := checkGrouping(out); err != nil {
		return out, err
	}
	return out, checkDistinctOrder(out)
}
