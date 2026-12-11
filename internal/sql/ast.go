package sql

import "strings"

// The AST ("abstract syntax tree") is what a query means, with the spelling
// thrown away. "select NAME  from Students" and "SELECT name FROM students"
// both become Select{Columns: [name], Table: students}.

// Statement is any complete SQL command.
type Statement interface{ stmt() }

// Type is a column's data type.
type Type string

const (
	TypeInt   Type = "INT"
	TypeFloat Type = "FLOAT"
	TypeText  Type = "TEXT"
	TypeBool  Type = "BOOL"
)

// ColumnDef is one column in CREATE TABLE.
type ColumnDef struct {
	Name       string
	Type       Type
	PrimaryKey bool
}

// CreateTable: CREATE TABLE students (id INT PRIMARY KEY, name TEXT)
type CreateTable struct {
	Table   string
	Columns []ColumnDef
}

// DropTable: DROP TABLE students
type DropTable struct{ Table string }

// ShowTables: SHOW TABLES
type ShowTables struct{}

// CreateIndex: CREATE INDEX by_dept ON staff (dept). A secondary index keeps
// a sorted list of (value, row) pairs for one column, so the planner can find
// the rows with dept = 'eng' without reading the whole table.
type CreateIndex struct {
	Name, Table, Column string
}

// DropIndex: DROP INDEX by_dept. Index names are unique across all tables.
type DropIndex struct{ Name string }

// ShowIndexes: SHOW INDEXES
type ShowIndexes struct{}

// Insert: INSERT INTO students (id, name) VALUES (1, 'Ali'), (2, 'Sara')
type Insert struct {
	Table   string
	Columns []string // empty means "all columns, in table order"
	Rows    [][]Expr
}

// Select: SELECT name, age FROM students WHERE age > 20 ORDER BY age DESC LIMIT 5
//
// The select list can hold plain columns, aggregate functions, or both. With
// aggregates and no GROUP BY, all matching rows become one result row. With
// GROUP BY, rows that share the same values in the GROUP BY columns become
// one result row each:
//
//	SELECT dept, COUNT(*), AVG(gpa) FROM students GROUP BY dept
//
// A plain column next to an aggregate must be listed in GROUP BY, otherwise
// there is no single value to show for it (which row's name goes next to
// SUM(gpa)?). The parser enforces that.
//
// HAVING filters groups the way WHERE filters rows, and can use aggregates:
//
//	SELECT dept, COUNT(*) FROM students GROUP BY dept HAVING COUNT(*) >= 2
//
// DISTINCT drops result rows that are exact copies of an earlier one:
//
//	SELECT DISTINCT dept FROM students
//
// OFFSET skips rows before LIMIT starts counting, which is how a result is
// read one page at a time:
//
//	SELECT name FROM students ORDER BY id LIMIT 10 OFFSET 20   -- page 3
//
// JOIN adds more tables, each matched to the rows so far by its ON condition:
//
//	SELECT s.name, e.course FROM students s JOIN enrollments e ON e.student_id = s.id
//
// Column names may then be written as table.column (or alias.column), and
// must be, when two of the tables have a column with the same name.
type Select struct {
	Distinct bool         // SELECT DISTINCT: keep only the first of identical result rows
	Items    []SelectItem // empty means *
	Table    string
	Alias    string     // FROM students s: the name the rest of the query uses for Table, or ""
	Joins    []Join     // the tables after the first one, in the order written
	Where    Expr       // nil means every row
	GroupBy  []string   // empty means no grouping
	Having   Expr       // nil means keep every group
	OrderBy  string     // a column to sort by, or ""
	OrderAgg *Aggregate // ORDER BY COUNT(*): sort groups by an aggregate instead
	Desc     bool
	Limit    int // -1 means no limit
	Offset   int // rows to skip before LIMIT starts counting; 0 skips none
}

// Join is one "[INNER | LEFT] JOIN table [alias] ON condition" in a SELECT.
//
// An inner join keeps each pair of rows (one from the tables so far, one from
// Table) for which On is TRUE. A LEFT join also keeps a row from the tables so
// far that matched nothing, with NULL in every column of Table.
type Join struct {
	Left  bool // LEFT JOIN (or LEFT OUTER JOIN)
	Table string
	Alias string // "" means the table is called by its own name
	On    Expr
}

// SelectItem is one entry in a select list: either a plain column or an
// aggregate function (Agg is set and Column is empty).
type SelectItem struct {
	Column string
	Agg    *Aggregate
}

// Name is the item's column heading in a result.
func (it SelectItem) Name() string {
	if it.Agg != nil {
		return it.Agg.Name()
	}
	return it.Column
}

// HasAggregates reports whether any select list entry is an aggregate.
func (s Select) HasAggregates() bool {
	for _, it := range s.Items {
		if it.Agg != nil {
			return true
		}
	}
	return false
}

// Aggregate is one function in a select list that boils many rows down to
// one value: COUNT(*), COUNT(col), SUM(col), AVG(col), MIN(col) or MAX(col).
// With Distinct, each different value is only used once, so
// COUNT(DISTINCT dept) is the number of different departments.
type Aggregate struct {
	Func     string // COUNT, SUM, AVG, MIN or MAX
	Column   string // "" means * (only for COUNT)
	Distinct bool   // COUNT(DISTINCT col): skip values already seen
}

// Name is the aggregate's column heading in a result: "count" for COUNT(*),
// otherwise like "avg(gpa)" or "count(distinct dept)".
func (a Aggregate) Name() string {
	if a.Column == "" {
		return "count"
	}
	if a.Distinct {
		return strings.ToLower(a.Func) + "(distinct " + a.Column + ")"
	}
	return strings.ToLower(a.Func) + "(" + a.Column + ")"
}

// Assignment is one "col = value" inside UPDATE ... SET.
type Assignment struct {
	Column string
	Value  Expr
}

// Update: UPDATE students SET age = 21 WHERE id = 1
type Update struct {
	Table string
	Set   []Assignment
	Where Expr
}

// Delete: DELETE FROM students WHERE id = 1
type Delete struct {
	Table string
	Where Expr
}

// Explain: EXPLAIN SELECT * FROM students WHERE id > 5. Instead of running
// the statement, it shows how it would run: which rows it reads from the
// store, and what it does with them after.
type Explain struct{ Stmt Statement }

func (CreateTable) stmt() {}
func (DropTable) stmt()   {}
func (ShowTables) stmt()  {}
func (CreateIndex) stmt() {}
func (DropIndex) stmt()   {}
func (ShowIndexes) stmt() {}
func (Insert) stmt()      {}
func (Select) stmt()      {}
func (Update) stmt()      {}
func (Delete) stmt()      {}
func (Explain) stmt()     {}

// Expr is anything that produces a value: a literal, a column, or a
// comparison like age > 20 AND name = 'Ali'.
type Expr interface{ expr() }

// Literal is a fixed value written in the query. Value is one of:
// nil (NULL), int64, float64, string or bool.
type Literal struct{ Value any }

// ColumnRef is a column name used inside an expression. It may be qualified
// with a table or alias, like "s.name".
type ColumnRef struct{ Name string }

// Binary is "Left Op Right". Op is one of = != < <= > >= AND OR.
type Binary struct {
	Op          string
	Left, Right Expr
}

// Not is NOT Expr.
type Not struct{ Expr Expr }

// IsNull is "Expr IS NULL" or, with Negate, "Expr IS NOT NULL".
type IsNull struct {
	Expr   Expr
	Negate bool
}

// In is "Expr IN (a, b, c)" or, with Negate, "Expr NOT IN (...)". It is true
// when Expr equals one of the list values. Like "=", it follows the NULL
// rules of standard SQL: a NULL on the left, or no match in a list that holds
// a NULL, gives NULL rather than FALSE.
type In struct {
	Expr   Expr
	List   []Expr // never empty
	Negate bool
}

// Like is "Expr LIKE pattern" or, with Negate, "Expr NOT LIKE pattern". In the
// pattern % stands for any run of characters (even none), _ for exactly one
// character, and a backslash makes the next character mean itself, so '50\%'
// only matches the text 50%. Matching is case-sensitive.
type Like struct {
	Expr    Expr
	Pattern Expr
	Negate  bool
}

// Between is "Expr BETWEEN Low AND High" or, with Negate, "Expr NOT BETWEEN
// Low AND High". Both ends are included, so "age BETWEEN 18 AND 21" keeps 18,
// 19, 20 and 21. It means exactly "Expr >= Low AND Expr <= High", NULL rules
// included: a NULL anywhere makes the answer NULL, unless the other end
// already rules the value out (5 BETWEEN NULL AND 3 is FALSE).
type Between struct {
	Expr, Low, High Expr
	Negate          bool
}

// AggregateRef is an aggregate used inside an expression, like COUNT(*) in
// "HAVING COUNT(*) > 1". The parser only allows it in HAVING; the executor
// replaces it with the group's value before evaluating.
type AggregateRef struct{ Agg Aggregate }

func (Literal) expr()      {}
func (ColumnRef) expr()    {}
func (Binary) expr()       {}
func (Not) expr()          {}
func (IsNull) expr()       {}
func (In) expr()           {}
func (Like) expr()         {}
func (Between) expr()      {}
func (AggregateRef) expr() {}
