# Using the database/sql driver

The package registers one database/sql driver named `sqlite`. Import it for
its side effects, then open a file path or `:memory:` with `sql.Open`:

```go
import (
	"database/sql"

	_ "github.com/ccw-1/sqlite"
)

db, err := sql.Open("sqlite", "contacts.db")
```

The engine creates a missing database file on first use. The driver supports
`Exec`, `Query`, `QueryRow`, `Prepare`, `Begin`, `BeginTx`, context methods,
named parameters, column metadata, `LastInsertId`, `RowsAffected` and
`:memory:`. It uses one engine per absolute path, so connections that share a
DSN share the same database.

## Complete program

```go
package main

import (
	"database/sql"
	"fmt"
	"log"

	_ "github.com/ccw-1/sqlite"
)

type Contact struct {
	ID    int64
	Name  string
	Phone string
	Email string
}

func main() {
	// Opens contacts.db, creating the file on first use.
	db, err := sql.Open("sqlite", "contacts.db")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec("PRAGMA foreign_keys = ON"); err != nil {
		log.Fatal(err)
	}

	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS contacts (
		id    INTEGER PRIMARY KEY,
		name  TEXT NOT NULL,
		phone TEXT NOT NULL,
		email TEXT
	)`); err != nil {
		log.Fatal(err)
	}

	// Insert with placeholders, never with string formatting.
	res, err := db.Exec("INSERT INTO contacts (name, phone, email) VALUES (?, ?, ?)",
		"Alice Ng", "555-0101", "alice@example.com")
	if err != nil {
		log.Fatal(err)
	}
	id, _ := res.LastInsertId()
	fmt.Println("inserted id:", id)

	// Several inserts in one transaction.
	tx, err := db.Begin()
	if err != nil {
		log.Fatal(err)
	}
	stmt, err := tx.Prepare("INSERT INTO contacts (name, phone, email) VALUES (?, ?, ?)")
	if err != nil {
		log.Fatal(err)
	}
	for _, c := range []Contact{
		{Name: "Bob Ferraro", Phone: "555-0143", Email: "bob@example.com"},
		{Name: "Carol Whitfield", Phone: "555-0188", Email: "carol@example.com"},
	} {
		if _, err := stmt.Exec(c.Name, c.Phone, c.Email); err != nil {
			tx.Rollback()
			log.Fatal(err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		log.Fatal(err)
	}

	// Query many rows.
	rows, err := db.Query("SELECT id, name, phone FROM contacts ORDER BY name")
	if err != nil {
		log.Fatal(err)
	}
	for rows.Next() {
		var c Contact
		if err := rows.Scan(&c.ID, &c.Name, &c.Phone); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%d  %-24s %s\n", c.ID, c.Name, c.Phone)
	}
	if err := rows.Err(); err != nil {
		log.Fatal(err)
	}
	rows.Close()

	// Query one row.
	var count int
	if err := db.QueryRow("SELECT count(*) FROM contacts").Scan(&count); err != nil {
		log.Fatal(err)
	}
	fmt.Println("contacts:", count)

	// A row that doesn't exist.
	var name string
	err = db.QueryRow("SELECT name FROM contacts WHERE id = ?", 99).Scan(&name)
	if err == sql.ErrNoRows {
		fmt.Println("no contact with id 99")
	}

	// Look up a phone number by name.
	var phone string
	if err := db.QueryRow("SELECT phone FROM contacts WHERE name = ?", "Bob Ferraro").Scan(&phone); err != nil {
		log.Fatal(err)
	}
	fmt.Println("Bob Ferraro:", phone)

	// Update and delete.
	res, _ = db.Exec("UPDATE contacts SET phone = ? WHERE name = ?", "555-0199", "Alice Ng")
	n, _ := res.RowsAffected()
	fmt.Println("updated:", n)
	res, _ = db.Exec("DELETE FROM contacts WHERE name = 'Carol Whitfield'")
	n, _ = res.RowsAffected()
	fmt.Println("deleted:", n)

	var version string
	db.QueryRow("SELECT sqlite_version()").Scan(&version)
	fmt.Println("SQLite version:", version)
}
```

## Expected output

```text
inserted id: 1
1  Alice Ng                 555-0101
2  Bob Ferraro              555-0143
3  Carol Whitfield          555-0188
contacts: 3
no contact with id 99
Bob Ferraro: 555-0143
updated: 1
deleted: 1
SQLite version: 3.54.1
```

The identifiers and row values reflect the inserts above. `LastInsertId`
returns the rowid assigned by the most recent insert.

## Notes

- Use placeholders for values. The driver binds `?`, `?NNN`, `:name`, `@name`
  and `$name` parameters.
- `sql.Open` validates the DSN but does not open the file until the first
  operation. `Ping` opens it eagerly.
- The database file is a normal SQLite 3.54.1 file. The C SQLite library can
  open the same file.
- z/OS requires a binary-tagged database file. Creating the file through this
  package sets the tag; a file copied from another system must be tagged
  binary before opening.
- The driver is pure Go. Importing both this package and another package that
  registers the same driver name will panic at startup.
