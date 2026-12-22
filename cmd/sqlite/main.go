// Command sqlite is the front end and shell for github.com/ccw-1/sqlite.
//
// With no subcommand it opens a shell on the database: statements are run and
// their rows printed, and the usual dot commands (help, tables, schema, dump,
// mode, headers, read, output, timeout, checkpoint, quit) are available. A
// string after the database name runs the statements and prints the rows.
package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/ccw-1/sqlite"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	first := os.Args[1]
	switch first {
	case "-version", "--version", "version":
		fmt.Printf("sqlite (Go) %s, file format target SQLite 3.54.1 (3054001)\n", sqlite.Version)
		return
	case "-help", "--help", "-h":
		usage()
		return
	}
	if len(os.Args) == 2 {
		// "sqlite DB" opens a shell on the database.
		os.Exit(shellMain(first))
	}
	if !isSubcommand(first) {
		// "sqlite DB SQL..." runs the statements and prints their rows.
		os.Exit(printMain(first, strings.Join(os.Args[2:], " ")))
	}
	path := os.Args[2]
	args := os.Args[3:]
	switch first {
	case "shell":
		os.Exit(shellMain(path))
	case "create":
		db, err := sqlite.Create(path, sqlite.Options{})
		check(err)
		defer db.Close()
		check(createAll(db, args))
	case "tables":
		db, err := sqlite.Open(path)
		check(err)
		defer db.Close()
		names, err := db.TableNames()
		check(err)
		for _, n := range names {
			fmt.Println(n)
		}
	case "dump":
		db, err := sqlite.Open(path)
		check(err)
		defer db.Close()
		w := bufio.NewWriter(os.Stdout)
		check(db.Dump(w, args))
		check(w.Flush())
	case "checkpoint":
		db, err := sqlite.Open(path)
		check(err)
		defer db.Close()
		check(db.Checkpoint())
	case "insert":
		if len(args) < 1 {
			usage()
		}
		db, err := sqlite.Open(path)
		check(err)
		defer db.Close()
		stmt := "INSERT INTO " + quote(args[0])
		if len(args) > 1 {
			stmt += " VALUES (" + strings.Join(args[1:], ",") + ")"
		} else {
			stmt += " DEFAULT VALUES"
		}
		res, err := db.Exec(stmt)
		check(err)
		if res.LastInsertRowid != 0 {
			fmt.Println(res.LastInsertRowid)
		}
	case "exec", "sql":
		os.Exit(printMain(path, strings.Join(args, " ")))
	default:
		usage()
	}
}

// openOrCreate opens a database, creating the file when it does not exist yet,
// which is what the C shell does.
func openOrCreate(path string) *sqlite.DB {
	db, err := sqlite.Open(path)
	if err == nil {
		return db
	}
	db, err = sqlite.Create(path, sqlite.Options{})
	check(err)
	return db
}

// shellMain runs the interactive shell over stdin and stdout.
func shellMain(path string) int {
	db := openOrCreate(path)
	defer db.Close()
	return runInteractive(db, os.Stdin, os.Stdout, os.Stderr, isTerminal(os.Stdin))
}

// printMain runs the statements of a string and prints their rows.
func printMain(path, script string) int {
	db := openOrCreate(path)
	defer db.Close()
	return runScript(db, script, os.Stdout, os.Stderr)
}

func createAll(db *sqlite.DB, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("create needs a CREATE TABLE statement")
	}
	sql := strings.Join(args, " ")
	for _, s := range strings.Split(sql, ";") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, err := db.CreateTable(s); err != nil {
			return err
		}
	}
	return nil
}

func quote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "sqlite:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage:
  sqlite -version
  sqlite DB                        open a shell on the database
  sqlite DB 'SELECT ...'           run statements and print the rows
  sqlite DB shell                  the same as "sqlite DB"
  sqlite DB tables                 list the tables
  sqlite DB dump [TABLE...]        write the schema and rows as SQL
  sqlite DB checkpoint             write the write-ahead log into the database
  sqlite DB create 'CREATE ...'    create tables
  sqlite DB insert TABLE VALUE...  insert one row
  sqlite DB exec 'SQL'             run statements without printing rows`)
	os.Exit(2)
}

// isSubcommand reports whether an argument names a subcommand rather than SQL.
func isSubcommand(s string) bool {
	switch s {
	case "create", "tables", "dump", "checkpoint", "insert", "exec", "sql", "shell":
		return true
	}
	return false
}

// isTerminal reports whether the reader is a terminal, which decides whether the
// shell prints prompts.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// runInteractive runs the shell over the given streams and returns an exit code.
func runInteractive(db *sqlite.DB, in io.Reader, out, errOut io.Writer, interactive bool) int {
	if err := runShell(db, in, out, interactive); err != nil {
		fmt.Fprintln(errOut, "sqlite:", err)
		return 1
	}
	return 0
}

// runScript runs the statements of a string and prints their rows.
func runScript(db *sqlite.DB, script string, out, errOut io.Writer) int {
	sh := newShell(db, out)
	code := 0
	for _, stmt := range splitStatements(script) {
		if err := sh.run(stmt); err != nil {
			fmt.Fprintln(errOut, "Error:", err)
			code = 1
		}
	}
	return code
}
