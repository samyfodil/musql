package cli

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/tursodatabase/libsql-client-go/libsql"
	"golang.org/x/term"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/samyfodil/musql/cloud/gen/cloud/v1"
	"github.com/samyfodil/musql/cloud/internal/terminal"
	"github.com/samyfodil/musql/engine"
)

// shell opens a database over Hrana with a short-lived token and runs the
// SQL argument, a piped script, or the REPL.
func (a *app) shell(ctx context.Context, args []string) error {
	d, err := a.get(ctx, args[0])
	if err != nil {
		return err
	}
	tok, err := a.dbToken(ctx, d)
	if err != nil {
		return err
	}
	conn, err := libsql.NewConnector(d.Url, libsql.WithAuthToken(tok))
	if err != nil {
		return err
	}
	db := sql.OpenDB(conn)
	defer db.Close()
	return a.runShell(ctx, db, args[1:], fmt.Sprintf("Connected to %s/%s.", d.Org, d.Name))
}

// runShell runs the SQL argument, a piped script, or the REPL on db, the REPL
// greeting with banner.
func (a *app) runShell(ctx context.Context, db *sql.DB, script []string, banner string) error {
	sh := &Shell{DB: db, Out: a.env.Stdout, Mode: "table"}
	if a.json {
		sh.Mode = "json"
	}
	switch {
	case len(script) == 1:
		return sh.Script(ctx, script[0])
	case !a.env.Interactive:
		// Piped input is read as typed lines, dot-commands and all, and goes on
		// past an error as C's shell does; the exit status still says one failed.
		if _, err := sh.run(ctx, &readerLines{r: bufio.NewReader(a.env.Stdin)}, a.env.Stderr, true); err != nil {
			return err
		}
		if sh.failed > 0 {
			return fmt.Errorf("%d error(s) in the input", sh.failed)
		}
		return nil
	}
	old, err := term.MakeRaw(a.env.StdinFd)
	if err != nil {
		return err
	}
	defer term.Restore(a.env.StdinFd, old)
	defer consoleVT(a.env.StdoutFd)()
	keys := newKeyPump(a.env.Stdin)
	sh.Interrupts = keys.watch
	t := terminal.NewTerminal(struct {
		io.Reader
		io.Writer
	}{&keyReader{r: keys}, a.env.Stdout}, "")
	t.History = loadHistory(filepath.Join(a.env.Dir, "history"))
	sh.Out = t
	fmt.Fprintf(t, "%s End statements with ;  .help for commands.\n", banner)
	return sh.REPL(ctx, sizedTerminal{t, a.env.StdoutFd}, t)
}

// sizedTerminal is the line editor fitted to the terminal before each line:
// it wraps what is typed at the width it was given, 80 columns unless told
// (#101), and the window may have been resized since the last line.
type sizedTerminal struct {
	*terminal.Terminal
	fd int
}

func (t sizedTerminal) ReadLine() (string, error) {
	if w, h, err := term.GetSize(t.fd); err == nil {
		t.SetSize(w, h)
	}
	return t.Terminal.ReadLine()
}

// dbToken mints a one-hour token for d: full access when the caller's role
// allows it, else read-only.
func (a *app) dbToken(ctx context.Context, d *v1.Database) (string, error) {
	exp := timestamppb.New(time.Now().Add(time.Hour))
	req := &v1.CreateTokenRequest{Org: d.Org, Name: d.Name, Access: v1.Access_ACCESS_FULL, ExpiresAt: exp}
	r, err := a.services.db.CreateToken(ctx, connect.NewRequest(req))
	if connect.CodeOf(err) == connect.CodePermissionDenied {
		req.Access = v1.Access_ACCESS_READ_ONLY
		r, err = a.services.db.CreateToken(ctx, connect.NewRequest(req))
	}
	if err != nil {
		return "", err
	}
	return r.Msg.Token, nil
}

// LineReader is what the REPL reads from: a terminal with editing and
// history, or plain lines.
type LineReader interface {
	ReadLine() (string, error)
	SetPrompt(string)
}

// Shell runs SQL and dot-commands against a database and prints results.
type Shell struct {
	DB    *sql.DB
	Out   io.Writer
	Mode  string // table, csv or json
	Timer bool   // print each statement's run time
	// NoHeaders drops the column names from table and csv output (.headers off).
	NoHeaders bool
	reads     int // .read files open, one inside another
	failed    int // statements and dot-commands that reported an error
	// out is the file .output or .once sends results to, and stdout the
	// writer Out was before it; once ends it after the next statement.
	out    *os.File
	stdout io.Writer
	once   bool
	// Interrupts, when set, makes a Ctrl+C call cancel while a statement
	// runs, until the func it returns is called.
	Interrupts func(cancel context.CancelFunc) (stop func())
}

const (
	prompt     = "musql> "
	contPrompt = "   ...> "
)

// REPL reads statements until .quit or end of input; errors are printed to
// errw and do not stop it.
func (s *Shell) REPL(ctx context.Context, in LineReader, errw io.Writer) error {
	defer s.endOutput()
	_, err := s.run(ctx, in, errw, false)
	return err
}

// run is REPL, reporting whether a .quit ended it. With finish, a statement
// left unterminated at the end of input runs, as the last one of a file
// does.
func (s *Shell) run(ctx context.Context, in LineReader, errw io.Writer, finish bool) (quit bool, err error) {
	var buf strings.Builder
	in.SetPrompt(prompt)
	for {
		// Interrupted as a whole (Ctrl+C on piped input): the rest is not run.
		if err := ctx.Err(); err != nil {
			return false, err
		}
		line, err := in.ReadLine()
		if errors.Is(err, io.EOF) {
			if finish && strings.TrimSpace(buf.String()) != "" {
				if err := s.Script(ctx, buf.String()); err != nil {
					s.report(errw, err)
				}
				s.endOnce()
			}
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if buf.Len() == 0 && strings.HasPrefix(strings.TrimSpace(line), ".") {
			quit, err := s.meta(ctx, strings.TrimSpace(line), errw)
			if err != nil {
				s.report(errw, err)
			}
			if quit {
				return true, nil
			}
			continue
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
		if !Complete(buf.String()) {
			if strings.TrimSpace(buf.String()) == "" {
				buf.Reset()
			} else {
				in.SetPrompt(contPrompt)
			}
			continue
		}
		if err := s.Script(ctx, buf.String()); err != nil {
			s.report(errw, err)
		}
		s.endOnce()
		buf.Reset()
		in.SetPrompt(prompt)
	}
}

// Complete reports whether text ends with a finished statement, the way C's
// shell decides whether to read another line.
func Complete(text string) bool { return engine.Complete(text) }

// Script runs every statement in text, stopping at the first error.
func (s *Shell) Script(ctx context.Context, text string) error {
	stmts, err := engine.SplitStatements(text)
	if err != nil {
		// Text that does not tokenize gets the server's own error for it.
		return s.Exec(ctx, text)
	}
	for _, st := range stmts {
		if err := s.Exec(ctx, st); err != nil {
			return err
		}
	}
	return nil
}

// Exec runs one statement and prints its rows, if it has any.
func (s *Shell) Exec(ctx context.Context, stmt string, args ...any) error {
	if s.Interrupts != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		defer s.Interrupts(cancel)()
	}
	if s.Timer {
		defer func(start time.Time) {
			fmt.Fprintf(s.Out, "Run Time: real %.3f\n", time.Since(start).Seconds())
		}(time.Now())
	}
	rows, err := s.DB.QueryContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	var data [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		data = append(data, vals)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(cols) == 0 {
		return nil
	}
	return s.print(cols, data)
}

func (s *Shell) print(cols []string, data [][]any) error {
	switch s.Mode {
	case "csv":
		w := csv.NewWriter(s.Out)
		if !s.NoHeaders {
			w.Write(cols)
		}
		for _, r := range data {
			rec := make([]string, len(r))
			for i, v := range r {
				if v != nil {
					rec[i] = cell(v)
				}
			}
			w.Write(rec)
		}
		w.Flush()
		return w.Error()
	case "json":
		return writeRowsJSON(s.Out, cols, data)
	}
	rows := make([][]string, len(data))
	for i, r := range data {
		rows[i] = make([]string, len(r))
		for j, v := range r {
			rows[i][j] = cell(v)
		}
	}
	writeTableHeader(s.Out, cols, rows, !s.NoHeaders)
	return nil
}

func cell(v any) string {
	switch v := v.(type) {
	case nil:
		return "NULL"
	case float64:
		return engine.FormatReal(v)
	case []byte:
		return string(v)
	case time.Time:
		return v.Format(time.RFC3339Nano)
	}
	return fmt.Sprint(v)
}

// writeRowsJSON prints rows as an array of objects, keys in column order.
func writeRowsJSON(w io.Writer, cols []string, data [][]any) error {
	var b strings.Builder
	b.WriteString("[")
	for i, r := range data {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n  {")
		for j, v := range r {
			if j > 0 {
				b.WriteString(", ")
			}
			k, err := json.Marshal(cols[j])
			if err != nil {
				return err
			}
			if bs, ok := v.([]byte); ok {
				v = string(bs)
			}
			val, err := json.Marshal(v)
			if err != nil {
				return err
			}
			b.Write(k)
			b.WriteString(": ")
			b.Write(val)
		}
		b.WriteString("}")
	}
	if len(data) > 0 {
		b.WriteString("\n")
	}
	b.WriteString("]\n")
	_, err := io.WriteString(w, b.String())
	return err
}

const helpText = `.tables              list tables and views
.schema [table]      show CREATE statements
.mode table|csv|json output format
.headers on|off      show column names in table and csv output
.timer on|off        print each statement's run time
.read FILE           run the SQL and dot-commands in FILE
.output [FILE]       send results to FILE, or stdout without one (off: nowhere)
.once FILE           send the next statement's results to FILE
.quit                leave the shell
`

// readsMax bounds .read files open inside one another, so a file that reads
// itself stops.
const readsMax = 16

// Meta runs a dot-command.
func (s *Shell) Meta(ctx context.Context, line string) (quit bool, err error) {
	return s.meta(ctx, line, s.Out)
}

// meta is Meta, the errors of a .read file's statements printed to errw.
func (s *Shell) meta(ctx context.Context, line string, errw io.Writer) (quit bool, err error) {
	f := strings.Fields(line)
	cmd, ok := dotCommand(f[0])
	if !ok {
		return false, fmt.Errorf("unknown command or invalid arguments:  %q. Enter \".help\" for help", f[0][1:])
	}
	switch cmd {
	case "exit", "quit":
		return true, nil
	case "read":
		name := strings.TrimSpace(strings.TrimPrefix(line, f[0]))
		if len(name) >= 2 && (name[0] == '"' || name[0] == '\'') && name[len(name)-1] == name[0] {
			name = name[1 : len(name)-1]
		}
		if name == "" {
			return false, errors.New("usage: .read FILE")
		}
		return s.read(ctx, name, errw)
	case "output", "once":
		name := strings.TrimSpace(strings.TrimPrefix(line, f[0]))
		if len(name) >= 2 && (name[0] == '"' || name[0] == '\'') && name[len(name)-1] == name[0] {
			name = name[1 : len(name)-1]
		}
		if cmd == "once" && name == "" {
			return false, errors.New("usage: .once FILE")
		}
		return false, s.output(name, cmd == "once", errw)
	case "help":
		io.WriteString(s.Out, helpText)
	case "tables":
		saved := s.Mode
		defer func() { s.Mode = saved }()
		s.Mode = "table"
		return false, s.listTables(ctx)
	case "schema":
		q := `SELECT sql || ';' FROM sqlite_schema WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%'`
		var args []any
		if len(f) > 1 {
			q += ` AND tbl_name = ?`
			args = append(args, f[1])
		}
		rows, err := s.DB.QueryContext(ctx, q+` ORDER BY tbl_name, type DESC, name`, args...)
		if err != nil {
			return false, err
		}
		defer rows.Close()
		for rows.Next() {
			var sqlText string
			if err := rows.Scan(&sqlText); err != nil {
				return false, err
			}
			fmt.Fprintln(s.Out, sqlText)
		}
		return false, rows.Err()
	case "mode":
		if len(f) != 2 || (f[1] != "table" && f[1] != "csv" && f[1] != "json") {
			return false, errors.New("usage: .mode table|csv|json")
		}
		s.Mode = f[1]
	case "timer":
		if len(f) != 2 || (f[1] != "on" && f[1] != "off") {
			return false, errors.New("usage: .timer on|off")
		}
		s.Timer = f[1] == "on"
	case "headers":
		if len(f) != 2 {
			return false, errors.New("Usage: .headers on|off")
		}
		on, err := boolValue(f[1])
		s.NoHeaders = !on
		return false, err
	}
	return false, nil
}

// dotCommands lists the commands in the order the sqlite3 shell tries them,
// each with the shortest prefix that selects it there: earlier commands win
// ties (.he is .headers, .hel is .help), and some need more letters because
// C SQLite has commands of its own ahead of them (.s is .scanstats).
var dotCommands = []struct {
	name string
	min  int
}{
	{"exit", 2}, {"headers", 1}, {"help", 3}, {"mode", 1}, {"output", 1},
	{"once", 2}, {"quit", 1}, {"read", 3}, {"schema", 3}, {"tables", 2},
	{"timer", 5},
}

func dotCommand(word string) (string, bool) {
	word = strings.TrimPrefix(word, ".")
	for _, c := range dotCommands {
		if len(word) >= c.min && strings.HasPrefix(c.name, word) {
			return c.name, true
		}
	}
	return "", false
}

// boolValue reads on/yes/off/no or a number as the sqlite3 shell does; text
// that is none of them is off, with a complaint.
func boolValue(arg string) (bool, error) {
	if n, err := strconv.ParseInt(arg, 0, 64); err == nil {
		return uint32(n) != 0, nil
	}
	switch strings.ToLower(arg) {
	case "on", "yes":
		return true, nil
	case "off", "no":
		return false, nil
	}
	return false, fmt.Errorf("ERROR: Not a boolean value: %q. Assuming \"no\".", arg)
}

// output sends results to name, as the sqlite3 shell's .output does: a file,
// created or truncated; stdout, or no name, for where they went first; stderr,
// for errw; off, for nowhere. With once, only the next statement's results.
func (s *Shell) output(name string, once bool, errw io.Writer) error {
	s.endOutput()
	switch name {
	case "", "stdout":
		return nil
	case "stderr":
		s.stdout, s.Out = s.Out, errw
	case "off":
		s.stdout, s.Out = s.Out, io.Discard
	default:
		f, err := os.Create(name)
		if err != nil {
			return err
		}
		s.stdout, s.Out, s.out = s.Out, f, f
	}
	s.once = once
	return nil
}

// endOnce ends a .once redirection after the statement it was for.
func (s *Shell) endOnce() {
	if s.once {
		s.endOutput()
	}
}

// endOutput sends results back to where they went before .output or .once,
// closing the file they went to.
func (s *Shell) endOutput() {
	if s.out != nil {
		s.out.Close()
		s.out = nil
	}
	if s.stdout != nil {
		s.Out, s.stdout = s.stdout, nil
	}
	s.once = false
}

// read runs the SQL and dot-commands in the file name, as typed at the
// prompt; a .quit there ends the shell.
func (s *Shell) read(ctx context.Context, name string, errw io.Writer) (quit bool, err error) {
	if s.reads >= readsMax {
		return false, fmt.Errorf(".read %s: more than %d files open one inside another", name, readsMax)
	}
	b, err := os.ReadFile(name)
	if err != nil {
		return false, err
	}
	s.reads++
	defer func() { s.reads-- }()
	return s.run(ctx, &fileLines{lines: strings.Split(string(b), "\n")}, errw, true)
}

// fileLines reads a file's lines as the REPL reads typed ones.
type fileLines struct{ lines []string }

func (f *fileLines) ReadLine() (string, error) {
	if len(f.lines) == 0 {
		return "", io.EOF
	}
	line := strings.TrimSuffix(f.lines[0], "\r")
	f.lines = f.lines[1:]
	return line, nil
}

func (f *fileLines) SetPrompt(string) {}

// readerLines reads piped input's lines as the REPL reads typed ones.
type readerLines struct{ r *bufio.Reader }

func (l *readerLines) ReadLine() (string, error) {
	line, err := l.r.ReadString('\n')
	if err == io.EOF && line != "" {
		err = nil
	}
	return strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"), err
}

func (l *readerLines) SetPrompt(string) {}

func (s *Shell) report(errw io.Writer, err error) {
	s.failed++
	fmt.Fprintf(errw, "Error: %v\n", err)
}

func (s *Shell) listTables(ctx context.Context) error {
	rows, err := s.DB.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type IN ('table','view') AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return err
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(names) > 0 {
		fmt.Fprintln(s.Out, strings.Join(names, "  "))
	}
	return nil
}

// fileHistory is a terminal history kept in a file, newest last.
type fileHistory struct {
	path  string
	lines []string
}

const historyMax = 1000

func loadHistory(path string) *fileHistory {
	h := &fileHistory{path: path}
	f, err := os.Open(path)
	if err != nil {
		return h
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		h.lines = append(h.lines, sc.Text())
	}
	return h
}

func (h *fileHistory) Add(entry string) {
	if strings.TrimSpace(entry) == "" {
		return
	}
	h.lines = append(h.lines, entry)
	if len(h.lines) > historyMax {
		h.lines = h.lines[len(h.lines)-historyMax:]
	}
	// History is a convenience: failing to save it must not stop the shell.
	os.WriteFile(h.path, []byte(strings.Join(h.lines, "\n")+"\n"), 0o600)
}

func (h *fileHistory) Len() int { return len(h.lines) }

// At is 0 for the newest entry.
func (h *fileHistory) At(idx int) string { return h.lines[len(h.lines)-1-idx] }
