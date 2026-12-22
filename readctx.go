package sqlite

// A read context.
//
// A statement reads through a pinned page generation: the pages a commit overwrites are
// recorded in the generation the statement pinned before the commit runs, so a cursor that
// pinned it keeps reading the state it started in, including pages it had not read yet.
// That is what a streamed result set needs, and it is why the page count a statement sees
// belongs to the context rather than to the handle, which a writer advances.
//
// Today the generic Rows API materialises its result, so the pin lives only for the
// statement. Holding it for the life of the rows is the next step.

// readCtx is the read state of one execution.
type readCtx struct {
	db *DB
	// gen is the pinned generation, or nil when the handle has no generation store.
	gen *pageGen
	// pages is the page count of the state this context reads.
	pages int
	// pinned tracks whether gen's reference is still held.
	pinned bool
}

// pinRead takes a read context for one statement.
func (db *DB) pinRead() *readCtx {
	rc := &readCtx{db: db, pages: db.filePages}
	if db.gens != nil {
		rc.gen = db.gens.pin()
		rc.pinned = true
	}
	return rc
}

// release drops the pin. It is safe to call twice.
func (rc *readCtx) release() {
	if rc == nil || !rc.pinned {
		return
	}
	rc.pinned = false
	rc.db.gens.unpin(rc.gen)
}

// pageView returns a page as of this context. A page the context's generation does not hold
// is unchanged since the pin, so the ordinary path serves it.
func (rc *readCtx) pageView(pgno uint32) ([]byte, error) {
	if rc == nil {
		return nil, errf("nil read context")
	}
	if pgno < 1 || int(pgno) > rc.pages {
		return nil, errf("page %d out of range (this statement sees %d pages)", pgno, rc.pages)
	}
	return rc.db.pageViewGen(pgno, rc.gen)
}

// pageView is the cursor's way to a page: through its context when it has one.
func (c *TableCursor) pageView(pgno uint32) ([]byte, error) {
	if c.rc != nil {
		return c.rc.pageView(pgno)
	}
	return c.db.pageView(pgno)
}

// newTableCursorIn opens a cursor that reads through rc.
func (db *DB) newTableCursorIn(root uint32, rc *readCtx) (*TableCursor, error) {
	c, err := db.NewTableCursor(root)
	if err != nil {
		return nil, err
	}
	c.rc = rc
	return c, nil
}
