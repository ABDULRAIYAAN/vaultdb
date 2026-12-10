package engine

import (
	"fmt"
	"strings"

	"github.com/ABDULRAIYAAN/vaultdb/internal/parser"
	"github.com/ABDULRAIYAAN/vaultdb/internal/sql"
	"github.com/ABDULRAIYAAN/vaultdb/internal/store"
)

// Sessions and transactions
//
// A Session is one client's conversation with the engine: the shell has
// one, and the server gives each connection its own. It exists for
// MULTI/EXEC, the one feature that needs to remember something between
// lines:
//
//	MULTI       start queuing: from now on, commands reply QUEUED
//	...         instead of running
//	EXEC        run everything queued as one transaction and reply with
//	            each command's reply, in order
//	DISCARD     throw the queue away instead
//
// EXEC runs the queue through store.Atomically, so no other client can see
// or change anything until the whole group is done, and the group goes to
// the log as one record, so a crash keeps all of it or none of it. A
// command that fails while running (RENAME of a missing key, INCR on text)
// just gets an error in its slot, and the rest still run, like in Redis.
// A command that is wrong before it runs (an unknown name, bad quotes, a
// command that can't be in a transaction) is refused when it's queued, and
// then EXEC discards the whole transaction instead of running part of what
// was meant.
//
// WATCH is the other half. A client usually reads something before it
// decides what to queue, and another client can change it in between.
//
//	WATCH k ...  remember these keys; if any of them is written to (or
//	             runs out of time) before EXEC, EXEC runs nothing and
//	             replies (nil), so the client can read again and retry
//	UNWATCH      forget them
//
// The check happens inside the same store.Atomically call that runs the
// queue, so no write can slip in between the check and the run. EXEC and
// DISCARD forget the watched keys either way, like in Redis.
//
// SQL statements can be queued too, mixed freely with key-value commands:
//
//	MULTI
//	INSERT INTO orders VALUES (7, 'pen', 2)
//	UPDATE stock SET qty = 8 WHERE item = 'pen'
//	INCR orders:count
//	EXEC
//
// Tables are ordinary keys in the store, so the same Atomically call covers
// them: every row, index entry and schema change of the whole group goes to
// the log as one record, later statements see what earlier ones wrote, and
// a SELECT in the group sees the tables as they are at that point of it.
// Two things are extra for SQL:
//
//   - A statement is checked (parsed) when it's queued, so a typo spoils
//     the transaction the same way an unknown command does. Whether the
//     table or column exists is only known when it runs, since an earlier
//     statement in the group may create it.
//   - A statement that fails while running undoes its own writes, through a
//     store savepoint, and the rest of the group still runs. One statement
//     can write many keys, and it must not leave part of them behind.
//
// While a group with SQL in it runs, it also holds the SQL executor's lock,
// so it never lands in the middle of another client's statement.

// MaxQueued is the most commands one MULTI can queue. Each is kept in
// memory until EXEC, so without a limit one client could grow the queue
// until the server runs out.
const MaxQueued = 10000

// txCommands is every key-value command that can be queued. SQL statements
// can be queued too (see above). Vector commands keep extra state of their
// own outside the store (the HNSW graph), which a transaction couldn't
// undo, so they aren't on it, and neither are CLEAR and COMPACT.
var txCommands = map[string]bool{
	"SET": true, "GET": true, "GETDEL": true, "GETEX": true,
	"MSET": true, "MSETNX": true, "MGET": true,
	"RENAME": true, "RENAMENX": true, "COPY": true, "DEL": true,
	"INCR": true, "DECR": true, "INCRBY": true, "DECRBY": true, "INCRBYFLOAT": true,
	"APPEND": true, "SETRANGE": true, "STRLEN": true, "GETRANGE": true,
	"EXISTS": true, "EXPIRE": true, "PEXPIRE": true, "EXPIREAT": true, "PEXPIREAT": true,
	"EXPIRETIME": true, "PEXPIRETIME": true, "TTL": true, "PTTL": true, "PERSIST": true,
	"KEYS": true, "SCAN": true, "PREFIX": true, "COUNT": true, "INFO": true, "HELP": true,
	"UNWATCH": true, // allowed, like in Redis, but EXEC unwatches anyway
}

// Session runs one client's commands. It is not safe to use from more than
// one goroutine at a time; each client should have its own.
type Session struct {
	eng    *Engine
	multi  bool         // between MULTI and EXEC/DISCARD
	queue  []queued     // what EXEC will run
	failed bool         // a command was refused while queuing
	watch  *store.Watch // keys WATCHed since the last EXEC, DISCARD or UNWATCH
}

// queued is one line waiting for EXEC: a key-value command, or a SQL
// statement kept as typed (sql is then not empty).
type queued struct {
	cmd parser.Command
	sql string
}

// NewSession starts a session on e.
func (e *Engine) NewSession() *Session {
	return &Session{eng: e}
}

// Close forgets the session's watched keys. Call it when the client goes
// away, or the store keeps tracking keys nobody is watching any more. The
// session can still be used afterwards.
func (s *Session) Close() {
	s.unwatch()
	s.reset()
}

// InTransaction reports whether MULTI has been called and not yet ended by
// EXEC or DISCARD. The shell uses it to change its prompt.
func (s *Session) InTransaction() bool { return s.multi }

// ExecuteLine runs one line, or queues it inside MULTI.
func (s *Session) ExecuteLine(line string) string {
	fields := strings.Fields(line)
	first := ""
	if len(fields) > 0 {
		first = strings.ToUpper(fields[0])
	}
	switch first {
	case "MULTI", "EXEC", "DISCARD":
		if len(fields) != 1 {
			return usage(first)
		}
		return s.control(first)
	case "WATCH", "UNWATCH":
		if !s.multi {
			return s.watchCommand(line)
		}
		// Inside MULTI: WATCH is refused and UNWATCH queued, by enqueue.
	}
	if !s.multi {
		return s.eng.ExecuteLine(line)
	}
	return s.enqueue(line, first)
}

// control handles MULTI, EXEC and DISCARD.
func (s *Session) control(name string) string {
	switch {
	case name == "MULTI" && s.multi:
		return "(error) MULTI calls can't be nested"
	case name == "MULTI":
		s.multi = true
		return "OK"
	case !s.multi:
		return "(error) " + name + " without MULTI"
	case name == "DISCARD":
		s.unwatch()
		s.reset()
		return "OK"
	}
	queue, failed, w := s.queue, s.failed, s.watch
	s.reset()
	defer s.unwatch() // after execAll, which needs the watch to check it
	if failed {
		return "(error) EXECABORT the transaction was discarded because a command in it was refused"
	}
	return s.eng.execAll(queue, w)
}

// watchCommand runs WATCH or UNWATCH outside MULTI.
func (s *Session) watchCommand(line string) string {
	cmd, err := parser.Parse(line)
	if err != nil {
		return "(error) " + err.Error()
	}
	if cmd.Name == "UNWATCH" {
		if len(cmd.Args) != 0 {
			return usage("UNWATCH")
		}
		s.unwatch()
		return "OK"
	}
	if len(cmd.Args) == 0 {
		return usage("WATCH <key> [key ...]")
	}
	if s.watch == nil {
		s.watch = s.eng.store.NewWatch()
	}
	switch err := s.watch.Add(cmd.Args...); err {
	case nil:
		return "OK"
	case store.ErrTooManyWatched:
		return fmt.Sprintf("(error) a client can watch at most %d keys", store.MaxWatchedKeys)
	default:
		return "(error) " + err.Error()
	}
}

// unwatch forgets every watched key.
func (s *Session) unwatch() {
	if s.watch != nil {
		s.watch.Release()
		s.watch = nil
	}
}

// enqueue checks one line typed inside MULTI and queues it.
func (s *Session) enqueue(line, first string) string {
	if sqlStarts[first] {
		if _, err := sql.Parse(line); err != nil {
			return s.refuse(err.Error())
		}
		return s.add(queued{sql: line})
	}
	cmd, err := parser.Parse(line)
	if err != nil {
		return s.refuse(err.Error())
	}
	if cmd.Name == "" {
		return "" // a blank line, the same as outside MULTI
	}
	if !txCommands[cmd.Name] {
		if notInTx[cmd.Name] {
			return s.refuse(cmd.Name + " can't be used inside MULTI")
		}
		return s.refuse(fmt.Sprintf("unknown command %q, type HELP for the list", cmd.Name))
	}
	return s.add(queued{cmd: cmd})
}

// add queues one checked line, unless the queue is full.
func (s *Session) add(q queued) string {
	if len(s.queue) >= MaxQueued {
		return s.refuse(fmt.Sprintf("a transaction can hold at most %d commands", MaxQueued))
	}
	s.queue = append(s.queue, q)
	return "QUEUED"
}

// notInTx is the commands that exist but can't be queued, so they get a
// clearer error than "unknown command".
var notInTx = map[string]bool{
	"CLEAR": true, "COMPACT": true, "WATCH": true,
	"VCREATE": true, "VDROP": true, "VADD": true, "VGET": true, "VDEL": true,
	"VSEARCH": true, "VCOLLECTIONS": true,
}

// refuse answers a line that can't be queued and marks the transaction so
// EXEC will discard it.
func (s *Session) refuse(msg string) string {
	s.failed = true
	return "(error) " + msg + " (the transaction will be discarded)"
}

func (s *Session) reset() {
	s.multi, s.queue, s.failed = false, nil, false
}

// execAll runs cmds as one transaction and lists their replies. If w is
// set and one of its keys has changed, it runs nothing and replies (nil).
func (e *Engine) execAll(cmds []queued, w *store.Watch) string {
	if len(cmds) == 0 && w == nil {
		return "(empty)"
	}
	replies := make([]string, len(cmds))
	aborted := false
	var err error
	run := func() {
		err = e.store.Atomically(func(tx *store.Store) {
			if w != nil && tx.Changed(w) {
				aborted = true
				return
			}
			// Key-value commands and SQL use nothing but the store, so an
			// engine over tx runs them unchanged.
			te := &Engine{store: tx, sql: sql.NewExecutor(tx)}
			for i, c := range cmds {
				if c.sql == "" {
					replies[i] = te.Execute(c.cmd)
					continue
				}
				sp := tx.Savepoint()
				res, err := te.sql.Exec(c.sql)
				if err != nil {
					tx.RollbackTo(sp)
					replies[i] = "(error) " + err.Error()
					continue
				}
				replies[i] = sql.FormatTable(res)
			}
		})
	}
	if hasSQL(cmds) {
		e.sql.Exclusive(run)
	} else {
		run()
	}
	switch {
	case err != nil:
		return "(error) the transaction failed and nothing was changed: " + err.Error()
	case aborted:
		return "(nil)" // like Redis: a watched key changed, so nothing ran
	case len(cmds) == 0:
		return "(empty)"
	}
	return numberedList(replies)
}

// hasSQL reports whether any of cmds is a SQL statement.
func hasSQL(cmds []queued) bool {
	for _, c := range cmds {
		if c.sql != "" {
			return true
		}
	}
	return false
}

// numberedList shows replies as 1) 2) 3) ..., indenting the later lines of
// a reply that has several (like MGET's) so they line up under its first.
func numberedList(replies []string) string {
	var b strings.Builder
	for i, r := range replies {
		if i > 0 {
			b.WriteByte('\n')
		}
		prefix := fmt.Sprintf("%d) ", i+1)
		indent := strings.Repeat(" ", len(prefix))
		for j, line := range strings.Split(r, "\n") {
			if j == 0 {
				b.WriteString(prefix + line)
			} else {
				b.WriteString("\n" + indent + line)
			}
		}
	}
	return b.String()
}
