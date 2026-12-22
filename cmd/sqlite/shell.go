package main

// A small interactive shell: it reads statements and dot commands from a
// reader, runs them and prints the rows in one of the usual modes. It is not a
// full replacement for the C shell, but it covers the work a person does at a
// prompt, including on z/OS where the C shell is not always available.

import (
	"bufio"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ccw-1/sqlite"
)

type shellMode int

const (
	modeList shellMode = iota
	modeColumn
	modeCSV
	modeJSON
	modeLine
	modeQuote
	modeInsert
)

type shell struct {
	db        *sqlite.DB
	out       io.Writer
	mode      shellMode
	headers   bool
	changes   bool
	timer     bool
	width     []int
	output    io.WriteCloser
	outputSet bool
}

func newShell(db *sqlite.DB, out io.Writer) *shell {
	return &shell{db: db, out: out, mode: modeList}
}

// runShell reads statements until the input ends or a quit command is seen.
func runShell(db *sqlite.DB, in io.Reader, out io.Writer, interactive bool) error {
	sh := newShell(db, out)
	defer sh.closeOutput()
	br := bufio.NewReader(in)
	var pending strings.Builder
	prompt := func(cont bool) {
		if !interactive {
			return
		}
		if cont {
			fmt.Fprint(out, "   ...> ")
		} else {
			fmt.Fprint(out, "sqlite> ")
		}
	}
	prompt(false)
	for {
		line, err := br.ReadString('\n')
		if err != nil && line == "" {
			if err == io.EOF {
				break
			}
			return err
		}
		trimmed := strings.TrimSpace(line)
		if pending.Len() == 0 && strings.HasPrefix(trimmed, ".") {
			quit, derr := sh.dot(trimmed)
			if derr != nil {
				fmt.Fprintln(sh.out, "Error:", derr)
			}
			if quit {
				return nil
			}
			if err == io.EOF {
				break
			}
			prompt(false)
			continue
		}
		if pending.Len() == 0 && (trimmed == "" || strings.HasPrefix(trimmed, "--")) {
			if err == io.EOF {
				break
			}
			prompt(false)
			continue
		}
		pending.WriteString(line)
		if !statementComplete(pending.String()) {
			if err == io.EOF {
				break
			}
			prompt(true)
			continue
		}
		sql := strings.TrimSpace(pending.String())
		sql = strings.TrimRight(strings.TrimSpace(sql), ";")
		pending.Reset()
		if err := sh.run(sql); err != nil {
			fmt.Fprintln(sh.out, "Error:", err)
		}
		if err == io.EOF {
			break
		}
		prompt(false)
	}
	if rest := strings.TrimSpace(pending.String()); rest != "" {
		if err := sh.run(rest); err != nil {
			fmt.Fprintln(sh.out, "Error:", err)
		}
	}
	return nil
}

func (sh *shell) closeOutput() {
	if sh.outputSet && sh.output != nil {
		sh.output.Close()
		sh.output = nil
		sh.outputSet = false
	}
}

func (sh *shell) writer() io.Writer {
	if sh.output != nil {
		return sh.output
	}
	return sh.out
}

// statementComplete reports whether the text holds a complete statement, which
// is a semicolon outside strings, quoted names and comments.
func statementComplete(s string) bool {
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			q := c
			i++
			for i < len(s) {
				if s[i] == q {
					if i+1 < len(s) && s[i+1] == q {
						i += 2
						continue
					}
					break
				}
				i++
			}
			if i >= len(s) {
				return false
			}
		case c == '[':
			for i < len(s) && s[i] != ']' {
				i++
			}
			if i >= len(s) {
				return false
			}
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			i += 2
			for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
				i++
			}
			i++
		case c == '(':
			depth++
		case c == ')':
			if depth > 0 {
				depth--
			}
		case c == ';' && depth == 0:
			return true
		}
	}
	return false
}

// splitStatements cuts a script at the semicolons that end a statement.
func splitStatements(script string) []string {
	var out []string
	start := 0
	depth := 0
	for i := 0; i < len(script); i++ {
		c := script[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			q := c
			i++
			for i < len(script) && script[i] != q {
				i++
			}
		case c == '[':
			for i < len(script) && script[i] != ']' {
				i++
			}
		case c == '-' && i+1 < len(script) && script[i+1] == '-':
			for i < len(script) && script[i] != '\n' {
				i++
			}
		case c == '(':
			depth++
		case c == ')':
			if depth > 0 {
				depth--
			}
		case c == ';' && depth == 0:
			if s := strings.TrimSpace(script[start:i]); s != "" {
				out = append(out, s)
			}
			start = i + 1
		}
	}
	if s := strings.TrimSpace(script[start:]); s != "" {
		out = append(out, s)
	}
	return out
}

// run executes one statement and prints its rows.
func (sh *shell) run(sql string) error {
	start := nowMillis()
	if returnsRows(sql) {
		rows, err := sh.db.Query(sql)
		if err != nil {
			return err
		}
		defer rows.Close()
		if err := sh.printRows(rows); err != nil {
			return err
		}
	} else {
		res, err := sh.db.Exec(sql)
		if err != nil {
			return err
		}
		if sh.changes {
			fmt.Fprintf(sh.writer(), "changes: %d\n", res.RowsAffected)
		}
	}
	if sh.timer {
		fmt.Fprintf(sh.writer(), "Run Time: real %.3f\n", float64(nowMillis()-start)/1000)
	}
	return nil
}

// returnsRows reports whether a statement produces a result set.
func returnsRows(sql string) bool {
	s := strings.TrimSpace(sql)
	for {
		i := 0
		for i < len(s) && (s[i] == '(' || s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		s = strings.TrimSpace(s[i:])
		if hasPrefixWord(s, "EXPLAIN") {
			return true
		}
		return hasPrefixWord(s, "SELECT") || hasPrefixWord(s, "WITH") ||
			hasPrefixWord(s, "VALUES") || hasPrefixWord(s, "PRAGMA") ||
			hasPrefixWord(s, "TABLE")
	}
}

func hasPrefixWord(s, word string) bool {
	if len(s) < len(word) || !strings.EqualFold(s[:len(word)], word) {
		return false
	}
	if len(s) == len(word) {
		return true
	}
	c := s[len(word)]
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '(' || c == ';'
}

func (sh *shell) printRows(rows *sqlite.Rows) error {
	w := sh.writer()
	cols := rows.Columns()
	var all [][]string
	for rows.Next() {
		vals := rows.Values()
		line := make([]string, len(vals))
		for i, v := range vals {
			line[i] = sh.format(v, sh.mode != modeQuote)
		}
		all = append(all, line)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	switch sh.mode {
	case modeJSON:
		return sh.printJSON(w, cols, all)
	case modeLine:
		for i, line := range all {
			if i > 0 {
				fmt.Fprintln(w)
			}
			for j, c := range cols {
				fmt.Fprintf(w, "%s = %s\n", c, line[j])
			}
		}
		return nil
	case modeInsert:
		table := "t"
		for _, line := range all {
			vals := make([]string, len(line))
			copy(vals, line)
			fmt.Fprintf(w, "INSERT INTO %s VALUES(%s);\n", table, strings.Join(vals, ","))
		}
		return nil
	}
	widths := make([]int, len(cols))
	for i, c := range cols {
		widths[i] = len(c)
	}
	for _, line := range all {
		for i, f := range line {
			if i < len(widths) && len(f) > widths[i] {
				widths[i] = len(f)
			}
		}
	}
	if sh.mode == modeColumn || sh.mode == modeQuote {
		for i := range widths {
			if i < len(sh.width) && absInt(sh.width[i]) > 0 {
				widths[i] = absInt(sh.width[i])
			}
		}
	}
	if sh.headers && sh.mode != modeCSV {
		if sh.mode == modeColumn || sh.mode == modeQuote {
			fmt.Fprintln(w, sh.columnLine(cols, widths, nil))
		} else {
			fmt.Fprintln(w, strings.Join(cols, "|"))
		}
	}
	for _, line := range all {
		switch sh.mode {
		case modeCSV:
			fields := make([]string, len(line))
			for i, f := range line {
				fields[i] = csvField(f)
			}
			fmt.Fprintln(w, strings.Join(fields, ","))
		case modeColumn, modeQuote:
			fmt.Fprintln(w, sh.columnLine(line, widths, sh.width))
		default:
			fmt.Fprintln(w, strings.Join(line, "|"))
		}
	}
	return nil
}

func (sh *shell) columnLine(fields []string, widths []int, spec []int) string {
	var b strings.Builder
	for i, f := range fields {
		w := 10
		if i < len(widths) {
			w = widths[i]
		}
		if len(f) > w {
			f = f[:w]
		}
		right := i < len(spec) && spec[i] < 0
		if right {
			for k := len(f); k < w; k++ {
				b.WriteByte(' ')
			}
		}
		b.WriteString(f)
		if !right {
			for k := len(f); k < w; k++ {
				b.WriteByte(' ')
			}
		}
		if i+1 < len(fields) {
			b.WriteString("  ")
		}
	}
	return strings.TrimRight(b.String(), " ")
}

func (sh *shell) printJSON(w io.Writer, cols []string, rows [][]string) error {
	fmt.Fprint(w, "[")
	for i, line := range rows {
		if i > 0 {
			fmt.Fprint(w, ",")
		}
		fmt.Fprint(w, "{")
		for j, c := range cols {
			if j > 0 {
				fmt.Fprint(w, ",")
			}
			fmt.Fprintf(w, "%q:", c)
			if j < len(line) {
				fmt.Fprintf(w, "%q", line[j])
			} else {
				fmt.Fprint(w, `""`)
			}
		}
		fmt.Fprint(w, "}")
	}
	fmt.Fprintln(w, "]")
	return nil
}

func csvField(s string) string {
	if !strings.ContainsAny(s, ",\"\n\r") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// format renders a value. The second argument is false in quote mode, where a
// text value is written as a SQL literal instead of bare text.
func (sh *shell) format(v sqlite.Value, bare bool) string {
	switch v.Kind {
	case sqlite.KindNull:
		if bare {
			return ""
		}
		return "NULL"
	case sqlite.KindInt:
		return strconv.FormatInt(v.Int, 10)
	case sqlite.KindFloat:
		s := strconv.FormatFloat(v.Float, 'g', -1, 64)
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return s
	case sqlite.KindText:
		s := v.Text(sqlite.EncUTF8)
		if bare {
			return s
		}
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	default:
		if bare {
			return string(v.Bytes)
		}
		return "X'" + strings.ToUpper(hexString(v.Bytes)) + "'"
	}
}

func hexString(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&0xf])
	}
	return string(out)
}

// dot runs a command that starts with a dot. It reports whether to quit.
func (sh *shell) dot(line string) (bool, error) {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false, nil
	}
	cmd := strings.ToLower(fields[0])
	args := fields[1:]
	switch cmd {
	case ".quit", ".exit":
		return true, nil
	case ".help":
		fmt.Fprint(sh.writer(), helpText)
		return false, nil
	case ".version":
		fmt.Fprintf(sh.writer(), "sqlite (Go) %s, file format target SQLite 3.54.1 (3054001)\n", sqlite.Version)
		return false, nil
	case ".tables":
		names, err := sh.db.TableNames()
		if err != nil {
			return false, err
		}
		pat := ""
		if len(args) > 0 {
			pat = strings.ToLower(args[0])
		}
		var keep []string
		for _, n := range names {
			if pat == "" || strings.Contains(strings.ToLower(n), strings.Trim(pat, "*")) {
				keep = append(keep, n)
			}
		}
		sort.Strings(keep)
		for i := 0; i < len(keep); i += 4 {
			line := ""
			for j := i; j < i+4 && j < len(keep); j++ {
				line += fmt.Sprintf("%-20s", keep[j])
			}
			fmt.Fprintln(sh.writer(), strings.TrimRight(line, " "))
		}
		return false, nil
	case ".schema":
		sql, err := sh.schemaSQL(args)
		if err != nil {
			return false, err
		}
		fmt.Fprint(sh.writer(), sql)
		return false, nil
	case ".dump":
		w := bufio.NewWriter(sh.writer())
		if err := sh.db.Dump(w, args); err != nil {
			return false, err
		}
		if err := w.Flush(); err != nil {
			return false, err
		}
		return false, nil
	case ".checkpoint":
		return false, sh.db.Checkpoint()
	case ".mode":
		if len(args) == 0 {
			fmt.Fprintln(sh.writer(), "current mode:", sh.modeName())
			return false, nil
		}
		switch strings.ToLower(args[0]) {
		case "list":
			sh.mode = modeList
		case "column":
			sh.mode = modeColumn
		case "csv":
			sh.mode = modeCSV
		case "json":
			sh.mode = modeJSON
		case "line":
			sh.mode = modeLine
		case "quote":
			sh.mode = modeQuote
		case "insert":
			sh.mode = modeInsert
		default:
			return false, fmt.Errorf("unknown mode %q", args[0])
		}

		return false, nil
	case ".headers":
		sh.headers = truthy(args)
		return false, nil
	case ".changes":
		sh.changes = truthy(args)
		return false, nil
	case ".timer":
		sh.timer = truthy(args)
		return false, nil
	case ".width":
		sh.width = sh.width[:0]
		for _, a := range args {
			n, err := strconv.Atoi(a)
			if err != nil {
				return false, err
			}
			sh.width = append(sh.width, n)
		}
		return false, nil
	case ".shell", ".system":
		if len(args) == 0 {
			return false, fmt.Errorf("%s needs a command", cmd)
		}
		execCmd := exec.Command(args[0], args[1:]...)
		execCmd.Stdout = sh.writer()
		execCmd.Stderr = sh.writer()
		return false, execCmd.Run()
	case ".timeout":
		if len(args) == 0 {
			return false, fmt.Errorf(".timeout needs a value")
		}
		n, err := strconv.Atoi(args[0])
		if err != nil {
			return false, err
		}
		_, err = sh.db.Exec("PRAGMA busy_timeout = " + strconv.Itoa(n))
		return false, err
	case ".read":
		if len(args) == 0 {
			return false, fmt.Errorf(".read needs a file name")
		}
		data, err := os.ReadFile(args[0])
		if err != nil {
			return false, err
		}
		for _, stmt := range splitStatements(string(data)) {
			if err := sh.run(stmt); err != nil {
				return false, err
			}
		}
		return false, nil
	case ".import":
		return false, sh.importFile(args)
	case ".backup":
		if len(args) != 1 {
			return false, fmt.Errorf(".backup needs a file name")
		}
		if err := sh.db.BackupTo(args[0]); err != nil {
			return false, err
		}
		fmt.Fprintf(sh.writer(), "backup written to %s\n", args[0])
		return false, nil
	case ".restore":
		if len(args) != 1 {
			return false, fmt.Errorf(".restore needs a file name")
		}
		if err := sh.restore(args[0]); err != nil {
			return false, err
		}
		fmt.Fprintf(sh.writer(), "restored from %s\n", args[0])
		return false, nil
	case ".output", ".once":
		if len(args) == 0 || strings.EqualFold(args[0], "stdout") {
			sh.closeOutput()
			return false, nil
		}
		sh.closeOutput()
		f, err := os.Create(args[0])
		if err != nil {
			return false, err
		}
		sh.output = f
		sh.outputSet = true
		return false, nil
	}
	fmt.Fprintf(sh.writer(), "Unknown command: %s. Enter .help for help\n", fields[0])
	return false, nil
}

func (sh *shell) modeName() string {
	switch sh.mode {
	case modeColumn:
		return "column"
	case modeCSV:
		return "csv"
	case modeJSON:
		return "json"
	case modeLine:
		return "line"
	case modeInsert:
		return "insert"
	}
	return "list"
}

func truthy(args []string) bool {
	if len(args) == 0 {
		return true
	}
	switch strings.ToLower(args[0]) {
	case "on", "yes", "true", "1":
		return true
	}
	return false
}

// schemaSQL returns the CREATE statements of the schema, optionally for the
// tables named.
func (sh *shell) schemaSQL(args []string) (string, error) {
	var sql string
	if len(args) == 0 {
		rows, err := sh.db.Query("SELECT sql FROM sqlite_master WHERE sql IS NOT NULL AND name NOT LIKE 'sqlite_%' ORDER BY name")
		if err != nil {
			return "", err
		}
		defer rows.Close()
		for rows.Next() {
			v := rows.Values()
			if len(v) > 0 && v[0].Kind == sqlite.KindText {
				sql += v[0].Text(sqlite.EncUTF8) + ";\n"
			}
		}
		return sql, rows.Err()
	}
	for _, name := range args {
		rows, err := sh.db.Query("SELECT sql FROM sqlite_master WHERE sql IS NOT NULL AND (name = " + sqlLiteral(name) + " OR tbl_name = " + sqlLiteral(name) + ") ORDER BY name")
		if err != nil {
			return "", err
		}
		for rows.Next() {
			v := rows.Values()
			if len(v) > 0 && v[0].Kind == sqlite.KindText {
				sql += v[0].Text(sqlite.EncUTF8) + ";\n"
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", err
		}
		rows.Close()
	}
	return sql, nil
}

func sqlLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

const helpText = `.help               show this text
.dump [TABLE...]    write the schema and rows as SQL
.mode MODE          list, column, csv, json, line, insert
.headers on|off     show column names
.changes on|off     report the rows a statement changed
.timer on|off       report how long a statement took
.width N...         column widths for column mode
.timeout MS         busy timeout for locked databases
.shell CMD...       run a shell command
.width N...         column widths, negative N aligns right
.tables [PATTERN]   list the tables
.schema [TABLE...]  show the CREATE statements
.read FILE          run the statements of a file
.import [OPTS] FILE [TABLE]
                    read a delimited text file into a table
                    (--csv, --ascii, --separator S, --skip N, --headers)
.backup FILE        write a consistent copy of the database
.restore FILE       load a database's schema and rows into this one
.output FILE|stdout send output to a file
.checkpoint         write the write-ahead log into the database
.version            show the engine version
.quit               leave the shell`

// nowMillis is the wall clock in milliseconds, used by .timer.
func nowMillis() int64 { return time.Now().UnixMilli() }

// importArgs holds the parsed arguments of .import.
type importArgs struct {
	file    string
	table   string
	sep     string
	skip    int
	headers bool
}

// parseImport reads ".import [--csv|--ascii|--separator S|--skip N|--headers]
// FILE TABLE".
func parseImport(args []string) (importArgs, error) {
	out := importArgs{sep: "|"}
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--csv":
			out.sep = ","
		case a == "--ascii":
			out.sep = "\x1f"
		case a == "--headers":
			out.headers = true
		case a == "--separator" || a == "-separator":
			if i+1 >= len(args) {
				return out, fmt.Errorf("--separator needs a value")
			}
			i++
			out.sep = args[i]
		case a == "--skip":
			if i+1 >= len(args) {
				return out, fmt.Errorf("--skip needs a count")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil {
				return out, err
			}
			out.skip = n
		case strings.HasPrefix(a, "-"):
			return out, fmt.Errorf("unknown option %q", a)
		default:
			rest = append(rest, a)
		}
	}
	if len(rest) < 1 || len(rest) > 2 {
		return out, fmt.Errorf(".import needs FILE [TABLE]")
	}
	out.file = rest[0]
	if len(rest) == 2 {
		out.table = rest[1]
	}
	return out, nil
}

// importFile reads a delimited text file into a table, creating the table with
// text columns when it does not exist, which is what the C shell does.
func (sh *shell) importFile(args []string) error {
	opt, err := parseImport(args)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(opt.file)
	if err != nil {
		return err
	}
	rows, err := splitDelimited(string(data), opt.sep)
	if err != nil {
		return err
	}
	if opt.skip > 0 {
		if opt.skip >= len(rows) {
			return nil
		}
		rows = rows[opt.skip:]
	}
	table := opt.table
	if table == "" {
		// The table name defaults to the file's base name without extension,
		// as the C shell does.
		base := strings.TrimSuffix(filepath.Base(opt.file), filepath.Ext(opt.file))
		table = base
	}
	if len(rows) == 0 {
		return nil
	}
	width := 0
	for _, r := range rows {
		if len(r) > width {
			width = len(r)
		}
	}
	// Does the table exist?
	exists := false
	names, err := sh.db.TableNames()
	if err != nil {
		return err
	}
	for _, n := range names {
		if strings.EqualFold(n, table) {
			exists = true
			break
		}
	}
	if !exists {
		cols := make([]string, width)
		for i := range cols {
			name := "c" + strconv.Itoa(i)
			if opt.headers && len(rows) > 0 && i < len(rows[0]) && strings.TrimSpace(rows[0][i]) != "" {
				name = rows[0][i]
			}
			cols[i] = quoteIdent(name) + " TEXT"
		}
		if _, err := sh.db.Exec("CREATE TABLE " + quoteIdent(table) + "(" + strings.Join(cols, ", ") + ")"); err != nil {
			return err
		}
		if opt.headers {
			rows = rows[1:]
		}
	}
	marks := make([]string, width)
	for i := range marks {
		marks[i] = "?"
	}
	stmt := "INSERT INTO " + quoteIdent(table) + " VALUES(" + strings.Join(marks, ",") + ")"
	tx, err := sh.db.Begin()
	if err != nil {
		return err
	}
	inserted := 0
	for _, r := range rows {
		vals := make([]any, width)
		for i := 0; i < width; i++ {
			if i < len(r) {
				vals[i] = r[i]
			} else {
				vals[i] = nil
			}
		}
		if _, err := tx.ExecArgs(stmt, vals...); err != nil {
			tx.Rollback()
			return err
		}
		inserted++
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	fmt.Fprintf(sh.writer(), "%d rows imported into %s\n", inserted, table)
	return nil
}

// splitDelimited cuts a text file into rows of fields. A CSV file honours
// quotes; any other separator splits on the separator and on newlines.
func splitDelimited(text, sep string) ([][]string, error) {
	if sep == "," {
		r := csv.NewReader(strings.NewReader(text))
		r.FieldsPerRecord = -1
		return r.ReadAll()
	}
	var out [][]string
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		line = strings.TrimSuffix(line, "\r")
		out = append(out, strings.Split(line, sep))
	}
	return out, nil
}

// quoteIdent quotes a name for SQL.
func quoteIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// restore copies the schema and rows of another database into this one by
// replaying its SQL dump. It is not a page image copy, so objects that already
// exist here are left alone.
func (sh *shell) restore(path string) error {
	src, err := sqlite.Open(path)
	if err != nil {
		return err
	}
	var b strings.Builder
	err = src.Dump(&b, nil)
	src.Close()
	if err != nil {
		return err
	}
	for _, stmt := range splitStatements(b.String()) {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(stmt)), "PRAGMA ") {
			continue
		}
		if _, err := sh.db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// absInt returns the magnitude of an int.
func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
