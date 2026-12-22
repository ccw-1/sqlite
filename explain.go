package sqlite

import (
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type explainLine struct {
	parent int
	detail string
}

// ExplainQueryPlan returns the id/parent/notused/detail rows for
// EXPLAIN QUERY PLAN. It describes the access path this engine selects.
func (db *DB) ExplainQueryPlan(sql string) (*Rows, error) {
	s := strings.TrimSpace(sql)
	if !hasWordAt(s, 0, "EXPLAIN") {
		return nil, fmt.Errorf("%w: expected EXPLAIN", ErrSyntax)
	}
	i := skipSpace(s, len("EXPLAIN"))
	if hasWordAt(s, i, "QUERY") {
		i = skipSpace(s, i+len("QUERY"))
		if !hasWordAt(s, i, "PLAN") {
			return nil, fmt.Errorf("%w: expected PLAN after QUERY", ErrSyntax)
		}
		i = skipSpace(s, i+len("PLAN"))
	} else if hasWordAt(s, i, "PLAN") {
		i = skipSpace(s, i+len("PLAN"))
	} else {
		return nil, fmt.Errorf("%w: EXPLAIN bytecode is not implemented", ErrUnsupported)
	}
	stmt := strings.TrimSpace(s[i:])
	if stmt == "" {
		return nil, fmt.Errorf("%w: EXPLAIN QUERY PLAN needs a statement", ErrSyntax)
	}
	lines, err := db.explainPlan(stmt)
	if err != nil {
		return nil, err
	}
	var data [][]Value
	for id, ln := range lines {
		data = append(data, []Value{Int(int64(id)), Int(int64(ln.parent)), Int(0), Text(ln.detail)})
	}
	return &Rows{cols: []string{"id", "parent", "notused", "detail"}, data: data}, nil
}

func (db *DB) explainPlan(stmt string) ([]explainLine, error) {
	if hasWordAt(stmt, 0, "WITH") {
		expanded, err := db.expandCTE(stmt)
		if err != nil {
			return nil, err
		}
		return db.explainPlan(expanded)
	}
	if _, _, ok := splitTopLevelCompound(stmt); ok {
		body, _, _ := splitCompoundTail(stmt)
		parts, _, _ := splitTopLevelCompound(body)
		var out []explainLine
		for _, part := range parts {
			lines, err := db.explainPlan(part)
			if err != nil {
				return nil, err
			}
			out = append(out, lines...)
		}
		return out, nil
	}
	if !startsWithSelect(stmt) {
		return nil, fmt.Errorf("%w: EXPLAIN QUERY PLAN statement", ErrUnsupported)
	}
	q, err := parseSelect(stmt)
	if err != nil {
		return nil, err
	}
	if len(q.from) == 0 {
		return []explainLine{{parent: 0, detail: "SCAN CONSTANT ROW"}}, nil
	}
	ts, err := db.loadFrom(q)
	if err != nil {
		return nil, err
	}
	if err := q.resolveJoin(ts); err != nil {
		return nil, err
	}
	ts, err = db.reorderCommaJoin(q, ts)
	if err != nil {
		return nil, err
	}
	var out []explainLine
	orderPrefixServed := 0
	groupCovered := false
	for i := range ts {
		name := ts[i].alias
		if name == "" && q.from[i].table != "" {
			name = q.from[i].table
		}
		if name == "" {
			name = fmt.Sprintf("subquery-%d", i+1)
		}
		detail := "SCAN " + name
		if ts[i].tab != nil {
			if i == 0 {
				if _, mm, ok := db.minMaxIndexInfo(q, ts[i].tab); ok {
					if mm != nil {
						out = append(out, explainLine{parent: 0, detail: "SEARCH " + name + " USING COVERING INDEX " + mm.Name})
					} else {
						out = append(out, explainLine{parent: 0, detail: "SEARCH " + name})
					}
					continue
				}
				if _, ok := rowidOrderTerm(q, ts[i].tab); ok {
					// A table scan supplies the rowid order; keep scanning.
					orderPrefixServed = len(q.order)
				}
				key := pkPrefixValues(ts[i].tab, q.where)
				if _, prefix, _ := pkOrderDirectionFrom(ts[i].tab, q.order, len(key)); prefix > 0 {
					// A WITHOUT ROWID table is stored in primary key order, so the scan
					// supplies that many leading terms of the order, counted from the key
					// columns the WHERE pins.
					orderPrefixServed = prefix
				}
				if len(key) > 0 {
					// The WHERE pins a leading run of a WITHOUT ROWID table's key, so the
					// plan is a primary-key seek, as the C library names it.
					var cols []string
					for k := 0; k < len(key) && k < len(ts[i].tab.PKOrder); k++ {
						cols = append(cols, ts[i].tab.PKOrder[k]+"=?")
					}
					detail = "SEARCH " + name + " USING PRIMARY KEY (" + strings.Join(cols, " AND ") + ")"
				}
				if gp := db.chooseGroupIndex(q, ts[i].tab); gp != nil {
					detail = describeIndexPlan(name, gp, true)
					groupCovered = true
					out = append(out, explainLine{parent: 0, detail: detail})
					continue
				}
				plan, _ := db.chooseIndex(q, ts[i].tab)
				if plan != nil && len(plan.or) > 0 {
					out = append(out, db.describeOrPlan(name, plan)...)
					orderPrefixServed = 0
					continue
				}
				switch {
				case plan != nil && plan.idx != nil:
					detail = describeIndexPlan(name, plan, false)
					orderPrefixServed = plan.orderPrefix
				default:
					// Without a usable index the executor still seeks the table b-tree
					// when the WHERE bounds the rowid. The C library names the comparison
					// the bound came from, so a range reads (rowid>?) and an equality
					// (rowid=?).
					if r, ok := rowidBounds(ts[i].tab, q.where); ok {
						detail = "SEARCH " + name + " USING INTEGER PRIMARY KEY (" + rowidBoundTerms(r) + ")"
					}
				}
			} else if probe, err := db.findJoinProbe(ts, i, q.from[i].on, q.where, q.from[i].indexedBy, q.from[i].notIndexed); err == nil && probe != nil {
				if probe.rowid {
					detail = "SEARCH " + name + " USING INTEGER PRIMARY KEY (rowid=?)"
				} else if probe.idx != nil {
					// The C library names a covering index only when the index
					// holds every column the query reads from this relation.
					detail = "SEARCH " + name + " USING "
					if relationIndexCovers(q, ts[i].tab, name, ts[i].offset, probe.idx) {
						detail += "COVERING "
					}
					detail += "INDEX " + probe.idx.Name
					if len(probe.idx.Columns) > 0 {
						detail += " (" + probe.idx.Columns[0] + "=?)"
					}
				}
			} else if q.from[i].indexedBy == "" && !q.from[i].notIndexed && db.pragmaIntValue("automatic_index") != 0 {
				auto := findAutoJoinKey(ts, i, q.from[i].on)
				if auto == nil {
					auto = findAutoJoinKey(ts, i, q.where)
				}
				if auto != nil && auto.col >= 0 && ts[i].tab != nil && auto.col < len(ts[i].tab.Columns) {
					col := ts[i].tab.Columns[auto.col].Name
					out = append(out, explainLine{parent: 0, detail: "BLOOM FILTER ON " + name + " (" + col + "=?)"})
					detail = "SEARCH " + name + " USING AUTOMATIC COVERING INDEX (" + col + "=?)"
				}
			}
		}
		out = append(out, explainLine{parent: 0, detail: detail})
	}
	if len(q.group) > 0 && !groupCovered {
		out = append(out, explainLine{parent: 0, detail: "USE TEMP B-TREE FOR GROUP BY"})
	}
	if q.distinct && !groupCovered {
		out = append(out, explainLine{parent: 0, detail: "USE TEMP B-TREE FOR DISTINCT"})
	}
	if len(q.order) > orderPrefixServed {
		// The C library names the last term when the index supplies the other
		// terms and only that one is sorted.
		detail := "USE TEMP B-TREE FOR ORDER BY"
		if orderPrefixServed > 0 && len(q.order)-orderPrefixServed == 1 {
			detail = "USE TEMP B-TREE FOR LAST TERM OF ORDER BY"
		}
		out = append(out, explainLine{parent: 0, detail: detail})
	}
	return out, nil
}

// Explain returns this engine's instruction stream for a statement. The column
// shape matches SQLite's EXPLAIN, but the opcodes are this engine's own and are
// not the VDBE bytecode of the C library.
func (db *DB) ExplainSQL(sql string) (*Rows, error) {
	s := strings.TrimSpace(sql)
	if !hasWordAt(s, 0, "EXPLAIN") {
		return nil, fmt.Errorf("%w: expected EXPLAIN", ErrSyntax)
	}
	i := skipSpace(s, len("EXPLAIN"))
	if hasWordAt(s, i, "QUERY") || hasWordAt(s, i, "PLAN") {
		return db.ExplainQueryPlan(s)
	}
	stmt := strings.TrimSpace(s[i:])
	if stmt == "" {
		return nil, fmt.Errorf("%w: EXPLAIN needs a statement", ErrSyntax)
	}
	// A plain scan of one table with no WHERE, ORDER BY or other clause has an instruction
	// sequence the C library fixes exactly, so emit that sequence rather than a generic
	// sketch. Any other statement falls back to the sketch below.
	if data, ok := db.explainPlainScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainRowidNullTest(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainSorterGroupCount(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainRowidGroupCount(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainTableAggregate(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainCountStar(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainDerivedScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainLikeScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainArithScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainInScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainBetweenScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainRowidBetweenScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainParenBoolScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainFilteredScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainOrScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainTruthTestScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainTableNullTests(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainNullTestScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainLimitedScan(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainIndexScanIN(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainIndexedINLoop(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainIndexedINGroupSort(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainIndexedINSort(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainMultiIndexEquality(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainIndexEquality(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainIndexOrder(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainSorterOrder(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainTopNLimit(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainInsertValues(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainDeleteRowid(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainUpdateRowid(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainCompoundScans(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainUnionAllScans(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainNestedLoopJoin(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainDeleteWhere(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainUpdateWhere(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainDeleteAll(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	if data, ok := db.explainUpdateAll(stmt); ok {
		return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
	}
	// A plain scan of one table with no WHERE, ORDER BY or other clause has an instruction
	// sequence the C library fixes exactly, so emit that sequence rather than a generic
	// sketch. Any other statement falls back to the sketch below.
	lines, err := db.explainPlan(stmt)
	if err != nil {
		if !startsWithSelect(stmt) {
			return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: [][]Value{{Int(0), Text("Init"), Int(0), Int(0), Int(0), Null(), Int(0), Text("statement")}, {Int(1), Text("Halt"), Int(0), Int(0), Int(0), Null(), Int(0), Text("")}}}, nil
		}
		return nil, err
	}
	var data [][]Value
	addr := 0
	add := func(opcode string, p1, p2 int64, comment string) {
		data = append(data, []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(0), Null(), Int(0), Text(comment)})
		addr++
	}
	add("Init", 0, 0, "")
	for _, ln := range lines {
		switch {
		case strings.HasPrefix(ln.detail, "SCAN "):
			add("OpenRead", 0, 0, ln.detail)
			add("Rewind", 0, 0, "")
		case strings.HasPrefix(ln.detail, "SEARCH "):
			add("OpenRead", 0, 0, ln.detail)
			add("SeekGE", 0, 0, ln.detail)
		case strings.HasPrefix(ln.detail, "USE TEMP B-TREE FOR ORDER BY"):
			add("SorterOpen", 0, 0, ln.detail)
		case strings.HasPrefix(ln.detail, "USE TEMP B-TREE FOR"):
			add("OpenEphemeral", 0, 0, ln.detail)
		default:
			add("Explain", 0, 0, ln.detail)
		}
	}
	add("ResultRow", 0, 0, "")
	add("Halt", 0, 0, "")
	return &Rows{cols: []string{"addr", "opcode", "p1", "p2", "p3", "p4", "p5", "comment"}, data: data}, nil
}

// explainLimitedScan builds the instruction list of a table scan that stops after a LIMIT:
//
//	0 Init         0 <transaction>
//	1 Integer      <n> 1 0                r[1]=<n>; LIMIT counter
//	2 OpenRead     0 <root> 0 <width>
//	3 Rewind       0 <halt>
//	4 Column       0 <column> <register>  registers start at r[2], because the counter holds r[1]
//	  ResultRow    2 <ncol>
//	  DecrJumpZero 1 <halt>               if (--r[1])==0 goto <halt>
//	  Next         0 4 0                  1
//	  Halt
//	  Transaction  0 0 1 0                1  usesStmtJournal=0
//	  Goto         0 1
//
// An offset, a negative limit, or a covering index changes the plan, so those fall back to the
// sketch.
func (db *DB) explainLimitedScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tail := strings.TrimSpace(rest[fi+len(" FROM "):])
	li := strings.Index(strings.ToUpper(tail), " LIMIT ")
	if li < 0 {
		return nil, false
	}
	tblPart := strings.TrimSpace(tail[:li])
	limitText := strings.TrimSpace(tail[li+len(" LIMIT "):])
	haveOffset := false
	var offsetVal int64
	if oi := strings.Index(strings.ToUpper(limitText), " OFFSET "); oi >= 0 {
		offText := strings.TrimSpace(limitText[oi+len(" OFFSET "):])
		limitText = strings.TrimSpace(limitText[:oi])
		if offText == "" || strings.Trim(offText, "0123456789") != "" {
			return nil, false
		}
		v, err := strconv.ParseInt(offText, 10, 32)
		if err != nil {
			return nil, false
		}
		haveOffset, offsetVal = true, v
	}
	if limitText == "" || strings.Trim(limitText, "0123456789") != "" {
		return nil, false
	}
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	limit, err := strconv.ParseInt(limitText, 10, 32)
	if err != nil {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	// A covering index changes this scan into an index scan, which has its own shape.
	if indexes, err := db.Indexes(); err == nil {
		cover := 0
		var coverIdx *Index
		for _, ix := range indexes {
			if foldName(ix.TblName) != foldName(tab.Name) || ix.Partial || ix.HasExpr {
				continue
			}
			holds := true
			for _, c := range src {
				found := false
				for _, name := range ix.Columns {
					if foldName(name) == foldName(tab.Columns[c].Name) {
						found = true
						break
					}
				}
				if !found {
					holds = false
					break
				}
			}
			if holds {
				cover++
				coverIdx = ix
			}
		}
		if cover == 1 {
			return db.explainCoveringIndexLimit(tab, coverIdx, src, limit)
		}
		if cover > 1 {
			return nil, false
		}
	}
	ncol := len(src)
	width := scanWidth(tab, src)
	if haveOffset {
		// The offset form names three counters first: r[1] the limit, r[2] the offset, r[3] their
		// sum, then the outputs from r[4]. IfPos skips rows before a result, and Next returns to
		// the IfPos so the skip runs for every row.
		halt := 11 + ncol
		txAddr := halt + 1
		row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
			return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
		}
		data := [][]Value{
			row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
			row(1, "Integer", limit, 1, 0, Null(), 0, "r[1]="+strconv.FormatInt(limit, 10)+"; LIMIT counter"),
			row(2, "Integer", offsetVal, 2, 0, Null(), 0, "r[2]="+strconv.FormatInt(offsetVal, 10)),
			row(3, "MustBeInt", 2, 0, 0, Null(), 0, "OFFSET counter"),
			row(4, "OffsetLimit", 1, 3, 2, Null(), 0,
				"if r[1]>0 then r[3]=r[1]+max(0,r[2]) else r[3]=(-1); LIMIT+OFFSET"),
			row(5, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
				"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
			row(6, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
			row(7, "IfPos", 2, int64(10+ncol), 1, Null(), 0,
				"if r[2]>0 then r[2]-=1, goto "+strconv.Itoa(10+ncol)+"; OFFSET"),
		}
		for i, c := range src {
			reg := int64(4 + i)
			if c == tab.RowidAlias {
				data = append(data, row(8+i, "Rowid", 0, reg, 0, Null(), 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
				continue
			}
			data = append(data, row(8+i, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		out := "output=r[4]"
		if ncol > 1 {
			out = "output=r[4.." + strconv.Itoa(ncol+3) + "]"
		}
		data = append(data, row(8+ncol, "ResultRow", 4, int64(ncol), 0, Null(), 0, out))
		data = append(data, row(9+ncol, "DecrJumpZero", 1, int64(halt), 0, Null(), 0,
			"if (--r[1])==0 goto "+strconv.Itoa(halt)))
		data = append(data, row(10+ncol, "Next", 0, 7, 0, Null(), 1, ""))
		data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
		data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
		data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
		return data, true
	}
	halt := 7 + ncol
	txAddr := halt + 1
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Integer", limit, 1, 0, Null(), 0, "r[1]="+strconv.FormatInt(limit, 10)+"; LIMIT counter"),
		row(2, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(3, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
	}
	for i, c := range src {
		reg := int64(2 + i)
		if c == tab.RowidAlias {
			data = append(data, row(4+i, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			continue
		}
		data = append(data, row(4+i, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	out := "output=r[2]"
	if ncol > 1 {
		out = "output=r[2.." + strconv.Itoa(ncol+1) + "]"
	}
	data = append(data, row(4+ncol, "ResultRow", 2, int64(ncol), 0, Null(), 0, out))
	data = append(data, row(5+ncol, "DecrJumpZero", 1, int64(halt), 0, Null(), 0,
		"if (--r[1])==0 goto "+strconv.Itoa(halt)))
	data = append(data, row(6+ncol, "Next", 0, 4, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainFilteredScan builds the instruction list of a plain scan with one unindexed comparison
// against a literal:
//
//	0 Init         0 <transaction>
//	1 OpenRead     0 <root> 0 <width>    root=<root> iDb=0; <table>
//	2 Rewind       0 <halt>
//	3 Column       0 <predicate column> 1  r[1]= cursor 0 column <predicate>
//	4 Ne|Lt|Le|Ge|Gt|Eq  2 <next> 1 BINARY-8  81  if r[1] <not-op> r[2] goto <next>
//	  Column/Rowid  0 <column> <3+i>
//	  ResultRow    3 <ncol>
//	  Next         0 3 0                  1
//	  Halt
//	  Transaction  0 0 1 0                1  usesStmtJournal=0
//	  Integer/String8  <literal> 2        r[2]=<literal>
//	  Goto         0 1
//
// The comparison is inverted, because the jump skips the row when the predicate is false. The
// literal is loaded after the transaction, where the library puts constants the scan uses. An
// index on the table, a rowid predicate, a NULL, an expression, or a real literal falls back to the
// sketch: an index changes the plan and the others use different opcodes.
// parseBinaryArith parses a `column <op> integer` arithmetic expression, without a comparison.
func parseBinaryArith(left string, tab *Table) (col int, arithName, arithOp string, lit explainSimpleLit, ok bool) {
	left = strings.TrimSpace(left)
	for i := 0; i < len(left); i++ {
		c := left[i]
		if c != '+' && c != '-' && c != '*' && c != '/' && c != '%' {
			continue
		}
		colName := strings.TrimSpace(left[:i])
		raw := strings.TrimSpace(left[i+1:])
		if colName == "" {
			return 0, "", "", explainSimpleLit{}, false
		}
		lit, ok := parseExplainSimpleLit(raw)
		if !ok {
			return 0, "", "", explainSimpleLit{}, false
		}
		if dot := strings.LastIndex(colName, "."); dot >= 0 {
			colName = colName[dot+1:]
		}
		colName = strings.Trim(colName, `"`+"`"+`[]`)
		if colName == "" || strings.ContainsAny(colName, " ()+*'=") {
			return 0, "", "", explainSimpleLit{}, false
		}
		col = -1
		for j, c := range tab.Columns {
			if foldName(c.Name) == foldName(colName) {
				col = j
				break
			}
		}
		if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
			return 0, "", "", explainSimpleLit{}, false
		}
		switch c {
		case '+':
			arithName, arithOp = "Add", "+"
		case '-':
			arithName, arithOp = "Subtract", "-"
		case '*':
			arithName, arithOp = "Multiply", "*"
		case '/':
			arithName, arithOp = "Divide", "/"
		case '%':
			arithName, arithOp = "Remainder", "%"
		}
		return col, arithName, arithOp, lit, true
	}
	return 0, "", "", explainSimpleLit{}, false
}

func (db *DB) explainFilteredScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	// Split the conjunction at top-level ANDs, keeping a BETWEEN's bounds together.
	parts := splitAndWithBetween(where)
	type pred struct {
		col       int
		rowid     bool
		op        string
		opcode    string
		comment   string
		nullTest  bool
		nullOp    string
		nullEqual bool
		truth     bool
		truthP3   int64
		distinct  bool
		between   bool
		lo, hi    explainSimpleLit
		litReg2   int64
		inList    []explainSimpleLit
		inNot     bool
		inSubReg  int64
		inRecReg  int64
		inColReg  int64
		inCopyReg int64
		inBitReg  int64
		inFlagReg int64
		inCursor  int64
		arith     bool
		unary     bool
		arithName string
		arithOp   string
		constOp   string
		constP1   int64
		constP3   int64
		constP4   Value
		constText string
		constReg  int64
		litOp     string
		litP1     int64
		litP3     int64
		litP4     Value
		litText   string
		colReg    int64
		litReg    int64
		jump      int64
	}
	ops := []struct{ sql, opcode, comment string }{
		{">=", "Lt", "<"}, {"<=", "Gt", ">"}, {"<>", "Eq", "=="}, {"!=", "Eq", "=="},
		{"=", "Ne", "!="}, {">", "Le", "<="}, {"<", "Ge", ">="},
	}
	var preds []pred
	for _, part := range parts {
		upper := strings.ToUpper(strings.TrimSpace(part))
		nullSuffix := ""
		nullOp := ""
		nullEqual := false
		truth := false
		truthP3 := int64(0)
		switch {
		case strings.HasSuffix(upper, " IS NOT DISTINCT FROM NULL"):
			nullSuffix = strings.TrimSpace(part)[:len(strings.TrimSpace(part))-len(" IS NOT DISTINCT FROM NULL")]
			nullOp = "NotNull"
		case strings.HasSuffix(upper, " IS DISTINCT FROM NULL"):
			nullSuffix = strings.TrimSpace(part)[:len(strings.TrimSpace(part))-len(" IS DISTINCT FROM NULL")]
			nullOp = "IsNull"
			nullEqual = true
		case strings.HasSuffix(upper, " IS NOT TRUE"):
			nullSuffix = strings.TrimSpace(part)[:len(strings.TrimSpace(part))-len(" IS NOT TRUE")]
			nullOp = "If"
			truth = true
		case strings.HasSuffix(upper, " IS NOT FALSE"):
			nullSuffix = strings.TrimSpace(part)[:len(strings.TrimSpace(part))-len(" IS NOT FALSE")]
			nullOp = "IfNot"
			truth = true
		case strings.HasSuffix(upper, " IS TRUE"):
			nullSuffix = strings.TrimSpace(part)[:len(strings.TrimSpace(part))-len(" IS TRUE")]
			nullOp = "IfNot"
			truth = true
			truthP3 = 1
		case strings.HasSuffix(upper, " IS FALSE"):
			nullSuffix = strings.TrimSpace(part)[:len(strings.TrimSpace(part))-len(" IS FALSE")]
			nullOp = "If"
			truth = true
			truthP3 = 1
		case strings.HasSuffix(upper, " IS NOT NULL"):
			nullSuffix = strings.TrimSpace(part)[:len(strings.TrimSpace(part))-len(" IS NOT NULL")]
			nullOp = "IsNull"
			nullEqual = true
		case strings.HasSuffix(upper, " IS NULL"):
			nullSuffix = strings.TrimSpace(part)[:len(strings.TrimSpace(part))-len(" IS NULL")]
			nullOp = "NotNull"
		}
		if nullOp != "" {
			colName := strings.TrimSpace(nullSuffix)
			if dot := strings.LastIndex(colName, "."); dot >= 0 {
				colName = colName[dot+1:]
			}
			colName = strings.Trim(colName, `"`+"`"+`[]`)
			if colName == "" || strings.ContainsAny(colName, " ()+*'=") {
				return nil, false
			}
			p := pred{nullTest: true, nullOp: nullOp, nullEqual: nullEqual, truth: truth, truthP3: truthP3, col: -1}
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(colName) {
					p.col = i
					break
				}
			}
			if p.col < 0 || p.col == tab.RowidAlias || tab.Columns[p.col].Collate != "" {
				return nil, false
			}
			preds = append(preds, p)
			continue
		}
		if ii := indexFold(part, " IN "); ii > 0 {
			notIn := indexFold(part, " NOT IN ") >= 0
			name := strings.TrimSpace(part[:ii])
			rhs := strings.TrimSpace(part[ii+len(" IN "):])
			if notIn {
				name = strings.TrimSpace(part[:indexFold(part, " NOT IN ")])
				rhs = strings.TrimSpace(part[indexFold(part, " NOT IN ")+len(" NOT IN "):])
			}
			if len(rhs) < 2 || rhs[0] != '(' || rhs[len(rhs)-1] != ')' {
				return nil, false
			}
			var list []explainSimpleLit
			for _, raw := range splitSQLList(rhs[1 : len(rhs)-1]) {
				lit, ok := parseExplainSimpleLit(strings.TrimSpace(raw))
				if !ok || lit.op == "" {
					return nil, false
				}
				list = append(list, lit)
			}
			if len(list) < 2 {
				return nil, false
			}
			if dot := strings.LastIndex(name, "."); dot >= 0 {
				name = name[dot+1:]
			}
			name = strings.Trim(name, `"`+"`"+`[]`)
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return nil, false
			}
			for _, p := range preds {
				if p.arith {
					return nil, false
				}
			}
			preds = append(preds, pred{col: col, op: "IN", inList: list, inNot: notIn})
			continue
		}
		if bi := indexFold(part, " BETWEEN "); bi > 0 {
			if indexFold(part, " NOT BETWEEN ") >= 0 {
				return nil, false
			}
			name := strings.TrimSpace(part[:bi])
			rest := strings.TrimSpace(part[bi+len(" BETWEEN "):])
			ai := indexFold(rest, " AND ")
			if ai <= 0 || indexFold(rest[ai+len(" AND "):], " AND ") >= 0 {
				return nil, false
			}
			lo, ok1 := parseExplainSimpleLit(strings.TrimSpace(rest[:ai]))
			hi, ok2 := parseExplainSimpleLit(strings.TrimSpace(rest[ai+len(" AND "):]))
			if !ok1 || !ok2 || lo.op == "" || hi.op == "" {
				return nil, false
			}
			if dot := strings.LastIndex(name, "."); dot >= 0 {
				name = name[dot+1:]
			}
			name = strings.Trim(name, `"`+"`"+`[]`)
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return nil, false
			}
			preds = append(preds, pred{col: col, op: "BETWEEN", between: true, lo: lo, hi: hi})
			continue
		}
		if di := indexFold(part, " IS NOT DISTINCT FROM "); di > 0 {
			name := strings.TrimSpace(part[:di])
			if dot := strings.LastIndex(name, "."); dot >= 0 {
				name = name[dot+1:]
			}
			name = strings.Trim(name, `"`+"`"+`[]`)
			raw := strings.TrimSpace(part[di+len(" IS NOT DISTINCT FROM "):])
			lit, ok := parseExplainSimpleLit(raw)
			if !ok {
				return nil, false
			}
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return nil, false
			}
			if lit.op == "Null" {
				preds = append(preds, pred{nullTest: true, nullOp: "IsNull", nullEqual: true, col: col})
				continue
			}
			preds = append(preds, pred{col: col, op: "!=", opcode: "Ne", comment: "!=", distinct: true,
				litOp: lit.op, litP1: lit.p1, litP3: lit.p3, litP4: lit.p4, litText: lit.text})
			continue
		}
		if di := indexFold(part, " IS DISTINCT FROM "); di > 0 {
			name := strings.TrimSpace(part[:di])
			if dot := strings.LastIndex(name, "."); dot >= 0 {
				name = name[dot+1:]
			}
			name = strings.Trim(name, `"`+"`"+`[]`)
			raw := strings.TrimSpace(part[di+len(" IS DISTINCT FROM "):])
			lit, ok := parseExplainSimpleLit(raw)
			if !ok {
				return nil, false
			}
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return nil, false
			}
			if lit.op == "Null" {
				preds = append(preds, pred{nullTest: true, nullOp: "NotNull", col: col})
				continue
			}
			preds = append(preds, pred{col: col, op: "=", opcode: "Eq", comment: "==", distinct: true,
				litOp: lit.op, litP1: lit.p1, litP3: lit.p3, litP4: lit.p4, litText: lit.text})
			continue
		}
		at := -1
		var op, opcode, commentOp string
		for i := 0; i < len(part) && at < 0; i++ {
			for _, cand := range ops {
				if strings.HasPrefix(part[i:], cand.sql) {
					at, op, opcode, commentOp = i, cand.sql, cand.opcode, cand.comment
					break
				}
			}
		}
		if at < 0 {
			return nil, false
		}
		colName := strings.TrimSpace(part[:at])
		raw := strings.TrimSpace(part[at+len(op):])
		if raw == "" || strings.ContainsAny(raw, " ()+") {
			return nil, false
		}
		p := pred{op: op, opcode: opcode, comment: commentOp, col: -1}
		if ac, an, ao, cl, ok := parseBinaryArith(colName, tab); ok {
			p.arith = true
			p.col = ac
			p.arithName = an
			p.arithOp = ao
			p.constOp = cl.op
			p.constP1 = cl.p1
			p.constP3 = cl.p3
			p.constP4 = cl.p4
			p.constText = cl.text
		} else if strings.HasPrefix(strings.TrimSpace(colName), "-") {
			name := strings.TrimSpace(strings.TrimSpace(colName)[1:])
			if dot := strings.LastIndex(name, "."); dot >= 0 {
				name = name[dot+1:]
			}
			name = strings.Trim(name, `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return nil, false
			}
			p.arith = true
			p.unary = true
			p.col = col
			p.arithName = "Subtract"
			p.arithOp = "-"
			p.constOp = "Integer"
			p.constP1 = 0
			p.constP4 = Null()
			p.constText = "0"
		} else {
			if dot := strings.LastIndex(colName, "."); dot >= 0 {
				colName = colName[dot+1:]
			}
			colName = strings.Trim(colName, `"`+"`"+`[]`)
			if colName == "" {
				return nil, false
			}
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(colName) {
					p.col = i
					break
				}
			}
			isRowid := foldName(colName) == "rowid" || foldName(colName) == "_rowid_" || foldName(colName) == "oid"
			if p.col >= 0 && p.col == tab.RowidAlias {
				isRowid = true
			}
			if p.col < 0 && !isRowid {
				return nil, false
			}
			p.rowid = isRowid
			if !isRowid && (p.col == tab.RowidAlias || tab.Columns[p.col].Collate != "") {
				return nil, false
			}
		}
		if p.rowid || p.arith {
			// The rowid and arithmetic branches keep their original integer
			// literal shape; the wider forms are covered only for plain columns.
			digits := strings.TrimPrefix(raw, "-")
			if digits == "" || strings.Trim(digits, "0123456789") != "" {
				return nil, false
			}
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || v < -1<<31 || v > 1<<31-1 {
				return nil, false
			}
			p.litOp = "Integer"
			p.litP1 = v
			p.litText = raw
		} else {
			lit, ok := parseExplainSimpleLit(raw)
			if !ok {
				return nil, false
			}
			p.litOp = lit.op
			p.litP1 = lit.p1
			p.litP3 = lit.p3
			p.litP4 = lit.p4
			p.litText = lit.text
		}
		preds = append(preds, p)
	}
	// The library evaluates a rowid predicate first, because a range on the rowid can end the
	// scan; the other predicates keep their order. One rowid predicate is covered.
	rowidAt := -1
	for i := range preds {
		if preds[i].rowid {
			if rowidAt >= 0 {
				return nil, false
			}
			rowidAt = i
		}
	}
	ordered := make([]pred, 0, len(preds))
	if rowidAt >= 0 {
		ordered = append(ordered, preds[rowidAt])
	}
	for i := range preds {
		if i != rowidAt {
			ordered = append(ordered, preds[i])
		}
	}
	// Registers: the rowid predicate takes r[1] for its literal and r[2] for the rowid. The
	// non-rowid predicates share r[1] (or r[3] after a rowid predicate) for their column, and
	// take one literal register each after it. The outputs follow the literals.
	hasRowid := rowidAt >= 0
	hasIN := false
	for _, p := range ordered {
		if p.inList != nil {
			hasIN = true
		}
	}
	if hasRowid && hasIN {
		return nil, false
	}
	if hasRowid {
		for _, p := range ordered {
			if p.between {
				return nil, false
			}
		}
	}
	hasArith := false
	nonRowid := 0
	litCount := 0
	for _, p := range ordered {
		if p.arith {
			hasArith = true
		}
		if !p.rowid {
			nonRowid++
			if p.arith {
				litCount += 2
			} else if !p.nullTest {
				litCount++
			}
		}
	}
	if hasRowid && hasArith {
		// The seek forms do not carry an arithmetic column register.
		return nil, false
	}
	outBase := int64(2 + litCount)
	if !hasRowid {
		// The library caches a column it has already loaded and a constant it has already
		// emitted, so a repeated column or literal keeps its register.
		nextReg := int64(2)
		arithColReg := int64(0)
		constRegs := map[string]int64{}
		litRegs := map[int64]bool{}
		betweenReserved := false
		inSeen := false
		afterINCol := int64(0)
		nextINCursor := int64(1)
		lastINNot := false
		allocConst := func(op, text string) int64 {
			key := op + "|" + text
			if reg, ok := constRegs[key]; ok {
				return reg
			}
			reg := nextReg
			constRegs[key] = reg
			litRegs[reg] = true
			nextReg++
			return reg
		}
		for i := range ordered {
			if ordered[i].nullTest {
				ordered[i].colReg = 1
				if inSeen {
					ordered[i].colReg = afterINCol
				}
				continue
			}
			if ordered[i].inList != nil {
				if len(ordered[i].inList) >= 3 {
					ordered[i].inCursor = nextINCursor
					nextINCursor++
				}
				if ordered[i].inNot {
					if len(ordered[i].inList) == 2 {
						ordered[i].colReg = 1
						if inSeen {
							ordered[i].colReg = afterINCol
						}
						ordered[i].inBitReg = nextReg
						nextReg++
						ordered[i].litReg = allocConst(ordered[i].inList[0].op, ordered[i].inList[0].text)
						ordered[i].litReg2 = allocConst(ordered[i].inList[1].op, ordered[i].inList[1].text)
						if i+1 < len(ordered) {
							afterINCol = ordered[i].inBitReg
						}
					} else {
						if !inSeen {
							ordered[i].inSubReg = nextReg
							ordered[i].litReg = ordered[i].inSubReg + 1
							ordered[i].inRecReg = ordered[i].inSubReg + 2
							ordered[i].inFlagReg = 1
						} else if lastINNot {
							ordered[i].litReg = afterINCol
							ordered[i].inFlagReg = nextReg
							ordered[i].inSubReg = nextReg + 1
							ordered[i].inRecReg = nextReg + 2
						} else {
							ordered[i].inSubReg = nextReg
							ordered[i].litReg = ordered[i].inSubReg + 1
							ordered[i].inRecReg = ordered[i].inSubReg + 2
							ordered[i].inFlagReg = afterINCol
						}
						nextReg = ordered[i].inRecReg + 1
						ordered[i].inColReg = nextReg
						ordered[i].colReg = nextReg
						nextReg++
						if db.ExplainINCopyAffinity && tab.Columns[ordered[i].col].affinity != affBlob {
							ordered[i].inCopyReg = nextReg
							nextReg++
						}
						if inSeen || i+1 < len(ordered) {
							afterINCol = nextReg
							nextReg++
						}
					}
				} else {
					if len(ordered[i].inList) == 2 {
						ordered[i].colReg = 1
						if inSeen {
							ordered[i].colReg = afterINCol
						}
						ordered[i].litReg = allocConst(ordered[i].inList[0].op, ordered[i].inList[0].text)
						ordered[i].litReg2 = allocConst(ordered[i].inList[1].op, ordered[i].inList[1].text)
					} else {
						if !inSeen {
							if nextReg == 2 {
								ordered[i].inSubReg = 1
								ordered[i].litReg = 2
								ordered[i].inRecReg = 3
								nextReg = 4
							} else {
								ordered[i].inSubReg = nextReg
								ordered[i].litReg = nextReg + 1
								ordered[i].inRecReg = nextReg + 2
								nextReg += 3
							}
						} else {
							ordered[i].inSubReg = afterINCol
							ordered[i].litReg = ordered[i].inSubReg + 1
							ordered[i].inRecReg = ordered[i].inSubReg + 2
							nextReg = ordered[i].inSubReg + 3
						}
						ordered[i].inColReg = nextReg
						ordered[i].colReg = nextReg
						nextReg++
						if db.ExplainINCopyAffinity && tab.Columns[ordered[i].col].affinity != affBlob {
							ordered[i].inCopyReg = nextReg
							nextReg++
						}
					}
					if i+1 < len(ordered) {
						afterINCol = nextReg
						nextReg++
					}
				}
				inSeen = true
				lastINNot = ordered[i].inNot
				continue
			}
			if ordered[i].between {
				if !betweenReserved {
					nextReg++ // C reserves one register before the first BETWEEN.
					betweenReserved = true
				}
				ordered[i].colReg = 1
				ordered[i].litReg = allocConst(ordered[i].lo.op, ordered[i].lo.text)
				ordered[i].litReg2 = allocConst(ordered[i].hi.op, ordered[i].hi.text)
				continue
			}
			if ordered[i].arith {
				if ordered[i].unary {
					ordered[i].constReg = allocConst(ordered[i].constOp, ordered[i].constText)
				}
				if arithColReg == 0 {
					arithColReg = nextReg
					nextReg++
				}
				ordered[i].colReg = arithColReg
				if !ordered[i].unary {
					ordered[i].constReg = allocConst(ordered[i].constOp, ordered[i].constText)
				}
				ordered[i].litReg = allocConst(ordered[i].litOp, ordered[i].litText)
				continue
			}
			ordered[i].colReg = 1
			if inSeen {
				ordered[i].colReg = afterINCol
			}
			ordered[i].litReg = allocConst(ordered[i].litOp, ordered[i].litText)
		}
		outBase = nextReg
		litCount = len(litRegs)
	} else {
		colReg := int64(3)
		litReg := int64(4)
		outBase = 3
		if nonRowid > 0 {
			outBase = int64(4 + litCount)
		}
		for i := range ordered {
			if ordered[i].rowid {
				ordered[i].litReg = 1
				ordered[i].colReg = 2
				continue
			}
			ordered[i].colReg = colReg
			if !ordered[i].nullTest {
				ordered[i].litReg = litReg
				litReg++
			}
		}
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	ncol := len(src)
	realOuts := 0
	for _, c := range src {
		if c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
			realOuts++
		}
	}
	realProbes := 0
	for _, p := range ordered {
		if !p.rowid && tab.Columns[p.col].affinity == affReal {
			realProbes++
		}
	}
	width := scanWidth(tab, append(append([]int{}, src...), func() []int {
		var cols []int
		for _, p := range ordered {
			if !p.rowid {
				cols = append(cols, p.col)
			}
		}
		return cols
	}()...))
	// Rowid equality is a point lookup: the rowid literal is loaded before the loop and
	// SeekRowid jumps to Halt when the row is absent, so there is no Next.
	if hasRowid && ordered[0].op == "=" {
		eqOutBase := int64(2)
		if nonRowid > 0 {
			eqOutBase = int64(3 + litCount)
		}
		eqOutStart := 4 + 2*nonRowid + realProbes
		eqResult := eqOutStart + ncol + realOuts
		eqHalt := eqResult + 1
		eqTx := eqHalt + 1
		lit := eqTx + 1
		eqLitReg := int64(3)
		for i := 1; i < len(ordered); i++ {
			if !ordered[i].nullTest {
				ordered[i].litReg = eqLitReg
				eqLitReg++
			}
		}
		row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
			return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
		}
		rp := ordered[0]
		data := [][]Value{
			row(0, "Init", 0, int64(eqTx), 0, Null(), 0, "Start at "+strconv.Itoa(eqTx)),
			row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
				"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
			row(2, rp.litOp, rp.litP1, 1, rp.litP3, rp.litP4, 0, "r[1]="+rp.litText),
			row(3, "SeekRowid", 0, int64(eqHalt), 1, Null(), 0, "intkey=r[1]"),
		}
		probeAddr := 4
		for _, p := range ordered[1:] {
			a := probeAddr
			probe := 0
			if tab.Columns[p.col].affinity == affReal {
				probe = 1
			}
			if p.nullTest {
				p5 := int64(128)
				if probe != 0 {
					p5 = 0
				}
				data = append(data, row(a, "Column", 0, int64(p.col), 2, Null(), p5,
					"r[2]= cursor 0 column "+strconv.Itoa(p.col)))
				if probe != 0 {
					data = append(data, row(a+1, "RealAffinity", 2, 0, 0, Null(), 0, ""))
				}
				sym := "!="
				if p.nullEqual {
					sym = "=="
				}
				data = append(data, row(a+1+probe, p.nullOp, 2, int64(eqHalt), 0, Null(), 0,
					"if r[2]"+sym+"NULL goto "+strconv.Itoa(eqHalt)))
				probeAddr += 2 + probe
				continue
			}
			data = append(data, row(a, "Column", 0, int64(p.col), 2, Null(), 0,
				"r[2]= cursor 0 column "+strconv.Itoa(p.col)))
			if probe != 0 {
				data = append(data, row(a+1, "RealAffinity", 2, 0, 0, Null(), 0, ""))
			}
			p5 := int64(81)
			switch tab.Columns[p.col].affinity {
			case affText:
				p5 = 82
			case affNumeric:
				p5 = 83
			case affInteger:
				p5 = 84
			case affReal:
				p5 = 85
			}
			data = append(data, row(a+1+probe, p.opcode, p.litReg, int64(eqHalt), 2, Text("BINARY-8"), p5,
				"if r[2]"+p.comment+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(eqHalt)))
			probeAddr += 2 + probe
		}
		addrOut := eqOutStart
		for i, c := range src {
			reg := eqOutBase + int64(i)
			if c == tab.RowidAlias {
				data = append(data, row(addrOut, "Rowid", 0, reg, 0, Null(), 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
				addrOut++
				continue
			}
			data = append(data, row(addrOut, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
			addrOut++
			if tab.Columns[c].affinity == affReal {
				data = append(data, row(addrOut, "RealAffinity", reg, 0, 0, Null(), 0, ""))
				addrOut++
			}
		}
		eqOut := "output=r[" + strconv.FormatInt(eqOutBase, 10) + "]"
		if ncol > 1 {
			eqOut = "output=r[" + strconv.FormatInt(eqOutBase, 10) + ".." + strconv.FormatInt(eqOutBase+int64(ncol)-1, 10) + "]"
		}
		data = append(data, row(eqResult, "ResultRow", eqOutBase, int64(ncol), 0, Null(), 0, eqOut))
		data = append(data, row(eqHalt, "Halt", 0, 0, 0, Null(), 0, ""))
		data = append(data, row(eqTx, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
		for _, p := range ordered[1:] {
			if p.nullTest {
				continue
			}
			data = append(data, row(lit, p.litOp, p.litP1, p.litReg, p.litP3, p.litP4, 0,
				"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
			lit++
		}
		data = append(data, row(lit, "Goto", 0, 1, 0, Null(), 0, ""))
		return data, true
	}
	// A lower bound on the rowid starts the scan at the seek key instead of rewinding. The rowid
	// literal takes r[1], the non-rowid predicates share r[2], their literals take r[3] upward,
	// and the outputs follow the literals (or start at r[2] when there is no other predicate).
	if hasRowid && (ordered[0].op == ">" || ordered[0].op == ">=") {
		seekOp := "SeekGT"
		if ordered[0].op == ">=" {
			seekOp = "SeekGE"
		}
		seekOutBase := int64(2)
		if nonRowid > 0 {
			seekOutBase = int64(3 + litCount)
		}
		seekOutStart := 3 + 2*nonRowid + realProbes
		seekResult := seekOutStart + ncol + realOuts
		seekNext := seekResult + 1
		seekHalt := seekNext + 1
		seekTx := seekHalt + 1
		seekRowidLit := seekTx + 1
		lit := seekRowidLit + 1
		seekColReg := int64(2)
		seekLitReg := int64(3)
		for i := 1; i < len(ordered); i++ {
			if !ordered[i].nullTest {
				ordered[i].litReg = seekLitReg
				seekLitReg++
			}
		}
		row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
			return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
		}
		data := [][]Value{
			row(0, "Init", 0, int64(seekTx), 0, Null(), 0, "Start at "+strconv.Itoa(seekTx)),
			row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
				"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
			row(2, seekOp, 0, int64(seekHalt), 1, Null(), 0, "key=r[1]; pk"),
		}
		probeAddr := 3
		for _, p := range ordered[1:] {
			a := probeAddr
			probe := 0
			if tab.Columns[p.col].affinity == affReal {
				probe = 1
			}
			if p.nullTest {
				p5 := int64(128)
				if probe != 0 {
					p5 = 0
				}
				data = append(data, row(a, "Column", 0, int64(p.col), seekColReg, Null(), p5,
					"r[2]= cursor 0 column "+strconv.Itoa(p.col)))
				if probe != 0 {
					data = append(data, row(a+1, "RealAffinity", seekColReg, 0, 0, Null(), 0, ""))
				}
				sym := "!="
				if p.nullEqual {
					sym = "=="
				}
				data = append(data, row(a+1+probe, p.nullOp, seekColReg, int64(seekNext), 0, Null(), 0,
					"if r[2]"+sym+"NULL goto "+strconv.Itoa(seekNext)))
				probeAddr += 2 + probe
				continue
			}
			data = append(data, row(a, "Column", 0, int64(p.col), seekColReg, Null(), 0,
				"r[2]= cursor 0 column "+strconv.Itoa(p.col)))
			if probe != 0 {
				data = append(data, row(a+1, "RealAffinity", seekColReg, 0, 0, Null(), 0, ""))
			}
			p5 := int64(81)
			switch tab.Columns[p.col].affinity {
			case affText:
				p5 = 82
			case affNumeric:
				p5 = 83
			case affInteger:
				p5 = 84
			case affReal:
				p5 = 85
			}
			data = append(data, row(a+1+probe, p.opcode, p.litReg, int64(seekNext), seekColReg, Text("BINARY-8"), p5,
				"if r[2]"+p.comment+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(seekNext)))
			probeAddr += 2 + probe
		}
		addrOut := seekOutStart
		for i, c := range src {
			reg := seekOutBase + int64(i)
			if c == tab.RowidAlias {
				data = append(data, row(addrOut, "Rowid", 0, reg, 0, Null(), 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
				addrOut++
				continue
			}
			data = append(data, row(addrOut, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
			addrOut++
			if tab.Columns[c].affinity == affReal {
				data = append(data, row(addrOut, "RealAffinity", reg, 0, 0, Null(), 0, ""))
				addrOut++
			}
		}
		seekOut := "output=r[" + strconv.FormatInt(seekOutBase, 10) + "]"
		if ncol > 1 {
			seekOut = "output=r[" + strconv.FormatInt(seekOutBase, 10) + ".." + strconv.FormatInt(seekOutBase+int64(ncol)-1, 10) + "]"
		}
		data = append(data, row(seekResult, "ResultRow", seekOutBase, int64(ncol), 0, Null(), 0, seekOut))
		data = append(data, row(seekNext, "Next", 0, 3, 0, Null(), 0, ""))
		data = append(data, row(seekHalt, "Halt", 0, 0, 0, Null(), 0, ""))
		data = append(data, row(seekTx, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
		rp := ordered[0]
		data = append(data, row(seekRowidLit, rp.litOp, rp.litP1, 1, rp.litP3, rp.litP4, 0, "r[1]="+rp.litText))
		for _, p := range ordered[1:] {
			if p.nullTest {
				continue
			}
			data = append(data, row(lit, p.litOp, p.litP1, p.litReg, p.litP3, p.litP4, 0,
				"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
			lit++
		}
		data = append(data, row(lit, "Goto", 0, 1, 0, Null(), 0, ""))
		return data, true
	}
	// Addresses: OpenRead at 1, Rewind at 2, then two instructions per predicate, the outputs,
	// ResultRow, Next, Halt, Transaction, the non-rowid literals, Goto.
	addr := 3
	if hasRowid {
		addr++ // the rowid literal is loaded before the loop
	}
	predAddr := make([]int, len(ordered))
	for i := range ordered {
		predAddr[i] = addr
		if ordered[i].inList != nil {
			if ordered[i].inNot {
				if len(ordered[i].inList) == 2 {
					addr += 8
				} else {
					addr += 18 + 3*len(ordered[i].inList)
					if ordered[i].inCopyReg != 0 {
						addr += 2
					}
				}
			} else if len(ordered[i].inList) == 2 {
				addr += 4
			} else {
				addr += 9 + 3*len(ordered[i].inList)
				if ordered[i].inCopyReg != 0 {
					addr += 2
				}
			}
		} else if ordered[i].between {
			addr += 3
		} else if ordered[i].arith {
			addr += 3
		} else {
			addr += 2
		}
		if !ordered[i].rowid && tab.Columns[ordered[i].col].affinity == affReal {
			addr++
		}
	}
	outStart := addr
	resultAt := outStart + ncol + realOuts
	nextAt := resultAt + 1
	halt := nextAt + 1
	txAddr := halt + 1
	litAt := txAddr + 1
	gotoAddr := litAt + litCount
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
	}
	// The rowid literal is loaded before the loop.
	if hasRowid {
		rp := ordered[0]
		data = append(data, row(3, rp.litOp, rp.litP1, rp.litReg, rp.litP3, rp.litP4, 0,
			"r["+strconv.FormatInt(rp.litReg, 10)+"]="+rp.litText))
	}
	for i, p := range ordered {
		a := predAddr[i]
		if p.rowid {
			data = append(data, row(a, "Rowid", 0, p.colReg, 0, Null(), 0,
				"r["+strconv.FormatInt(p.colReg, 10)+"]= rowid of 0"))
			target := nextAt
			if p.op == "<" || p.op == "<=" {
				target = halt
			}
			data = append(data, row(a+1, p.opcode, p.litReg, int64(target), p.colReg, Null(), 83,
				"if r["+strconv.FormatInt(p.colReg, 10)+"]"+p.comment+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(target)))
			continue
		}
		if p.inList != nil {
			aff := tab.Columns[p.col].affinity
			probe := 0
			if aff == affReal {
				probe = 1
			}
			if p.inNot {
				trueCode := int64(65)
				switch aff {
				case affText:
					trueCode = 66
				case affNumeric:
					trueCode = 67
				case affInteger:
					trueCode = 68
				case affReal:
					if db.ExplainINCopyAffinity {
						trueCode = 67
					} else {
						trueCode = 69
					}
				}
				if len(p.inList) == 2 {
					skipAt := a + 7 + probe
					outTarget := outStart
					if i+1 < len(ordered) {
						outTarget = predAddr[i+1]
					}
					data = append(data,
						row(a, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
						row(a+1, "Column", 0, int64(p.col), p.colReg, Null(), 0,
							"r["+strconv.FormatInt(p.colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)),
					)
					if probe != 0 {
						data = append(data, row(a+2, "RealAffinity", p.colReg, 0, 0, Null(), 0, ""))
					}
					data = append(data,
						row(a+2+probe, "BitAnd", p.colReg, p.colReg, p.inBitReg, Null(), 0,
							"r["+strconv.FormatInt(p.inBitReg, 10)+"]=r["+strconv.FormatInt(p.colReg, 10)+"]&r["+strconv.FormatInt(p.colReg, 10)+"]"),
						row(a+3+probe, "Eq", p.colReg, int64(skipAt), p.litReg, Text("BINARY-8"), trueCode,
							"if r["+strconv.FormatInt(p.litReg, 10)+"]==r["+strconv.FormatInt(p.colReg, 10)+"] goto "+strconv.Itoa(skipAt)),
						row(a+4+probe, "Eq", p.colReg, int64(skipAt), p.litReg2, Text("BINARY-8"), trueCode,
							"if r["+strconv.FormatInt(p.litReg2, 10)+"]==r["+strconv.FormatInt(p.colReg, 10)+"] goto "+strconv.Itoa(skipAt)),
						row(a+5+probe, "IsNull", p.inBitReg, int64(nextAt), 0, Null(), 0,
							"if r["+strconv.FormatInt(p.inBitReg, 10)+"]==NULL goto "+strconv.Itoa(nextAt)),
						row(a+6+probe, "Goto", 0, int64(outTarget), 0, Null(), 0, "end IN expr"),
						row(a+7+probe, "Goto", 0, int64(nextAt), 0, Null(), 0, ""),
					)
					continue
				}
				n := len(p.inList)
				onceAt := a + 2
				retAt := a + 5 + 3*n
				outAt := a + 18 + 3*n + probe
				if p.inCopyReg != 0 {
					outAt += 2
				}
				data = append(data,
					row(a, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
					row(a+1, "BeginSubrtn", 0, p.inSubReg, 0, Null(), 0,
						"r["+strconv.FormatInt(p.inSubReg, 10)+"]=NULL"),
					row(onceAt, "Once", 0, int64(retAt), 0, Null(), 0, ""),
					row(a+3, "OpenEphemeral", p.inCursor, 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
				)
				recP4 := Text(explainINAffinity(aff))
				for j, lit := range p.inList {
					at := a + 4 + 3*j
					data = append(data,
						row(at, lit.op, lit.p1, p.litReg, lit.p3, lit.p4, 0,
							"r["+strconv.FormatInt(p.litReg, 10)+"]="+lit.text),
						row(at+1, "MakeRecord", p.litReg, 1, p.inRecReg, recP4, 0,
							"r["+strconv.FormatInt(p.inRecReg, 10)+"]=mkrec(r["+strconv.FormatInt(p.litReg, 10)+"])"),
						row(at+2, "IdxInsert", p.inCursor, p.inRecReg, p.litReg, Int(1), 0,
							"key=r["+strconv.FormatInt(p.inRecReg, 10)+"]"),
					)
				}
				data = append(data,
					row(a+4+3*n, "NullRow", p.inCursor, 0, 0, Null(), 0, ""),
					row(retAt, "Return", p.inSubReg, int64(onceAt), 1, Null(), 0, ""),
					row(a+6+3*n, "Integer", 0, p.inFlagReg, 0, Null(), 0,
						"r["+strconv.FormatInt(p.inFlagReg, 10)+"]=0"),
					row(a+7+3*n, "Rewind", p.inCursor, int64(a+9+3*n), 0, Null(), 0, ""),
					row(a+8+3*n, "Column", p.inCursor, 0, p.inFlagReg, Null(), 128,
						"r["+strconv.FormatInt(p.inFlagReg, 10)+"]=first_entry_in("+strconv.FormatInt(p.inCursor, 10)+")"),
					row(a+9+3*n, "Column", 0, int64(p.col), p.colReg, Null(), 0,
						"r["+strconv.FormatInt(p.colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)),
				)
				probeAt := a + 10 + 3*n
				if probe != 0 {
					data = append(data, row(probeAt, "RealAffinity", p.colReg, 0, 0, Null(), 0, ""))
					probeAt++
				}
				probeReg := p.colReg
				if p.inCopyReg != 0 {
					data = append(data,
						row(probeAt, "Copy", p.colReg, p.inCopyReg, 0, Null(), 0,
							"r["+strconv.FormatInt(p.inCopyReg, 10)+"]=r["+strconv.FormatInt(p.colReg, 10)+"]"),
						row(probeAt+1, "Affinity", p.inCopyReg, 1, 0, Text(explainINAffinity(aff)), 0,
							"affinity(r["+strconv.FormatInt(p.inCopyReg, 10)+"])"),
					)
					probeReg = p.inCopyReg
					probeAt += 2
				}
				keyReg := p.colReg + 1
				if p.inCopyReg != 0 {
					keyReg = p.inCopyReg + 1
				}
				data = append(data,
					row(probeAt, "IsNull", probeReg, int64(probeAt+3), 0, Null(), 0,
						"if r["+strconv.FormatInt(probeReg, 10)+"]==NULL goto "+strconv.Itoa(probeAt+3)),
					row(probeAt+1, "Found", p.inCursor, int64(outAt-1), probeReg, Int(1), 0,
						"key=r["+strconv.FormatInt(probeReg, 10)+"]"),
					row(probeAt+2, "NotNull", p.inFlagReg, int64(outAt), 0, Null(), 0,
						"if r["+strconv.FormatInt(p.inFlagReg, 10)+"]!=NULL goto "+strconv.Itoa(outAt)),
					row(probeAt+3, "Rewind", p.inCursor, int64(outAt), 0, Null(), 0, ""),
					row(probeAt+4, "Column", p.inCursor, 0, keyReg, Null(), 0,
						"r["+strconv.FormatInt(keyReg, 10)+"]= cursor "+strconv.FormatInt(p.inCursor, 10)+" column 0"),
					row(probeAt+5, "Ne", probeReg, int64(outAt), keyReg, Text("BINARY-8"), 0,
						"if r["+strconv.FormatInt(keyReg, 10)+"]!=r["+strconv.FormatInt(probeReg, 10)+"] goto "+strconv.Itoa(outAt)),
					row(probeAt+6, "Goto", 0, int64(nextAt), 0, Null(), 0, "end IN expr"),
					row(probeAt+7, "Goto", 0, int64(nextAt), 0, Null(), 0, ""),
				)
				continue
			}
			if len(p.inList) == 2 {
				trueCode := int64(65)
				cmpCode := int64(81)
				switch aff {
				case affText:
					trueCode, cmpCode = 66, 82
				case affNumeric:
					trueCode, cmpCode = 67, 83
				case affInteger:
					trueCode, cmpCode = 68, 84
				case affReal:
					if db.ExplainINCopyAffinity {
						trueCode, cmpCode = 67, 83
					} else {
						trueCode, cmpCode = 69, 85
					}
				}
				trueTarget := outStart
				if i+1 < len(ordered) {
					trueTarget = predAddr[i+1]
				}
				data = append(data,
					row(a, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
					row(a+1, "Column", 0, int64(p.col), p.colReg, Null(), 0,
						"r["+strconv.FormatInt(p.colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)),
				)
				if probe != 0 {
					data = append(data, row(a+2, "RealAffinity", p.colReg, 0, 0, Null(), 0, ""))
				}
				data = append(data,
					row(a+2+probe, "Eq", p.colReg, int64(trueTarget), p.litReg, Text("BINARY-8"), trueCode,
						"if r["+strconv.FormatInt(p.litReg, 10)+"]==r["+strconv.FormatInt(p.colReg, 10)+"] goto "+strconv.Itoa(trueTarget)),
					row(a+3+probe, "Ne", p.colReg, int64(nextAt), p.litReg2, Text("BINARY-8"), cmpCode,
						"if r["+strconv.FormatInt(p.litReg2, 10)+"]!=r["+strconv.FormatInt(p.colReg, 10)+"] goto "+strconv.Itoa(nextAt)+"; end IN expr"),
				)
				continue
			}
			n := len(p.inList)
			onceAt := a + 2
			retAt := a + 5 + 3*n
			data = append(data,
				row(a, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
				row(a+1, "BeginSubrtn", 0, p.inSubReg, 0, Null(), 0,
					"r["+strconv.FormatInt(p.inSubReg, 10)+"]=NULL"),
				row(onceAt, "Once", 0, int64(retAt), 0, Null(), 0, ""),
				row(a+3, "OpenEphemeral", p.inCursor, 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
			)
			recP4 := Text(explainINAffinity(aff))
			for j, lit := range p.inList {
				at := a + 4 + 3*j
				data = append(data,
					row(at, lit.op, lit.p1, p.litReg, lit.p3, lit.p4, 0,
						"r["+strconv.FormatInt(p.litReg, 10)+"]="+lit.text),
					row(at+1, "MakeRecord", p.litReg, 1, p.inRecReg, recP4, 0,
						"r["+strconv.FormatInt(p.inRecReg, 10)+"]=mkrec(r["+strconv.FormatInt(p.litReg, 10)+"])"),
					row(at+2, "IdxInsert", p.inCursor, p.inRecReg, p.litReg, Int(1), 0,
						"key=r["+strconv.FormatInt(p.inRecReg, 10)+"]"),
				)
			}
			data = append(data,
				row(a+4+3*n, "NullRow", p.inCursor, 0, 0, Null(), 0, ""),
				row(retAt, "Return", p.inSubReg, int64(onceAt), 1, Null(), 0, ""),
				row(a+6+3*n, "Column", 0, int64(p.col), p.colReg, Null(), 0,
					"r["+strconv.FormatInt(p.colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)),
			)
			probeAt := a + 7 + 3*n
			if probe != 0 {
				data = append(data, row(probeAt, "RealAffinity", p.colReg, 0, 0, Null(), 0, ""))
				probeAt++
			}
			probeReg := p.colReg
			if p.inCopyReg != 0 {
				data = append(data,
					row(probeAt, "Copy", p.colReg, p.inCopyReg, 0, Null(), 0,
						"r["+strconv.FormatInt(p.inCopyReg, 10)+"]=r["+strconv.FormatInt(p.colReg, 10)+"]"),
					row(probeAt+1, "Affinity", p.inCopyReg, 1, 0, Text(explainINAffinity(aff)), 0,
						"affinity(r["+strconv.FormatInt(p.inCopyReg, 10)+"])"),
				)
				probeReg = p.inCopyReg
				probeAt += 2
			}
			data = append(data,
				row(probeAt, "IsNull", probeReg, int64(nextAt), 0, Null(), 0,
					"if r["+strconv.FormatInt(probeReg, 10)+"]==NULL goto "+strconv.Itoa(nextAt)),
				row(probeAt+1, "NotFound", p.inCursor, int64(nextAt), probeReg, Int(1), 0,
					"key=r["+strconv.FormatInt(probeReg, 10)+"]; end IN expr"),
			)
			continue
		}
		if p.nullTest {
			probe := 0
			p5 := int64(128)
			if tab.Columns[p.col].affinity == affReal {
				probe = 1
				p5 = 0
			}
			if p.truth {
				p5 = 0
			}
			data = append(data, row(a, "Column", 0, int64(p.col), p.colReg, Null(), p5,
				"r["+strconv.FormatInt(p.colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)))
			if probe != 0 && tab.Columns[p.col].affinity == affReal {
				data = append(data, row(a+1, "RealAffinity", p.colReg, 0, 0, Null(), 0, ""))
			}
			if p.truth {
				data = append(data, row(a+1+probe, p.nullOp, p.colReg, int64(nextAt), p.truthP3, Null(), 0, ""))
				continue
			}
			sym := "!="
			if p.nullEqual {
				sym = "=="
			}
			data = append(data, row(a+1+probe, p.nullOp, p.colReg, int64(nextAt), 0, Null(), 0,
				"if r["+strconv.FormatInt(p.colReg, 10)+"]"+sym+"NULL goto "+strconv.Itoa(nextAt)))
			continue
		}
		probe := 0
		if tab.Columns[p.col].affinity == affReal {
			probe = 1
		}
		if p.between {
			probe := 0
			if tab.Columns[p.col].affinity == affReal {
				probe = 1
			}
			data = append(data, row(a, "Column", 0, int64(p.col), p.colReg, Null(), 0,
				"r["+strconv.FormatInt(p.colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)))
			if probe != 0 {
				data = append(data, row(a+1, "RealAffinity", p.colReg, 0, 0, Null(), 0, ""))
			}
			p5 := int64(81)
			switch tab.Columns[p.col].affinity {
			case affText:
				p5 = 82
			case affNumeric:
				p5 = 83
			case affInteger:
				p5 = 84
			case affReal:
				p5 = 85
			}
			data = append(data,
				row(a+1+probe, "Lt", p.litReg, int64(nextAt), p.colReg, Text("BINARY-8"), p5,
					"if r["+strconv.FormatInt(p.colReg, 10)+"]<r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(nextAt)),
				row(a+2+probe, "Gt", p.litReg2, int64(nextAt), p.colReg, Text("BINARY-8"), p5,
					"if r["+strconv.FormatInt(p.colReg, 10)+"]>r["+strconv.FormatInt(p.litReg2, 10)+"] goto "+strconv.Itoa(nextAt)),
			)
			continue
		}
		if p.arith {
			data = append(data, row(a, "Column", 0, int64(p.col), p.colReg, Null(), 0,
				"r["+strconv.FormatInt(p.colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)))
			if probe != 0 {
				data = append(data, row(a+1, "RealAffinity", p.colReg, 0, 0, Null(), 0, ""))
			}
			comment := "r[1]=r[" + strconv.FormatInt(p.colReg, 10) + "]" + p.arithOp +
				"r[" + strconv.FormatInt(p.constReg, 10) + "]"
			p1, p2 := p.constReg, p.colReg
			if p.unary {
				comment = "r[1]=r[" + strconv.FormatInt(p.constReg, 10) + "]-r[" +
					strconv.FormatInt(p.colReg, 10) + "]"
				p1, p2 = p.colReg, p.constReg
			} else if p.arithOp == "+" || p.arithOp == "*" {
				comment = "r[1]=r[" + strconv.FormatInt(p.constReg, 10) + "]" + p.arithOp +
					"r[" + strconv.FormatInt(p.colReg, 10) + "]"
			}
			data = append(data, row(a+1+probe, p.arithName, p1, p2, 1, Null(), 0, comment))
			data = append(data, row(a+2+probe, p.opcode, p.litReg, int64(nextAt), 1, Null(), 80,
				"if r[1]"+p.comment+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(nextAt)))
			continue
		}
		data = append(data, row(a, "Column", 0, int64(p.col), p.colReg, Null(), 0,
			"r["+strconv.FormatInt(p.colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)))
		if probe != 0 {
			data = append(data, row(a+1, "RealAffinity", p.colReg, 0, 0, Null(), 0, ""))
		}
		p5 := int64(81)
		switch tab.Columns[p.col].affinity {
		case affText:
			p5 = 82
		case affNumeric:
			p5 = 83
		case affInteger:
			p5 = 84
		case affReal:
			p5 = 85
		}
		if p.distinct {
			trueCode := int64(65)
			switch tab.Columns[p.col].affinity {
			case affText:
				trueCode = 66
			case affNumeric:
				trueCode = 67
			case affInteger:
				trueCode = 68
			case affReal:
				trueCode = 69
			}
			p5 = 128 + trueCode
		}
		data = append(data, row(a+1+probe, p.opcode, p.litReg, int64(nextAt), p.colReg, Text("BINARY-8"), p5,
			"if r["+strconv.FormatInt(p.colReg, 10)+"]"+p.comment+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(nextAt)))
	}
	addrOut := outStart
	for i, c := range src {
		reg := outBase + int64(i)
		if c == tab.RowidAlias {
			data = append(data, row(addrOut, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			addrOut++
			continue
		}
		data = append(data, row(addrOut, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		addrOut++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(addrOut, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			addrOut++
		}
	}
	out := "output=r[" + strconv.FormatInt(outBase, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outBase, 10) + ".." + strconv.FormatInt(outBase+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(resultAt, "ResultRow", outBase, int64(ncol), 0, Null(), 0, out))
	nextP5 := int64(1)
	if hasRowid {
		nextP5 = 0
	}
	data = append(data, row(nextAt, "Next", 0, int64(predAddr[0]), 0, Null(), nextP5, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	if hasRowid {
		lit := litAt
		for _, p := range ordered {
			if p.rowid || p.nullTest {
				continue
			}
			data = append(data, row(lit, p.litOp, p.litP1, p.litReg, p.litP3, p.litP4, 0,
				"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
			lit++
		}
	} else {
		type litVal struct {
			op   string
			p1   int64
			p3   int64
			p4   Value
			text string
		}
		lits := map[int64]litVal{}
		for _, p := range ordered {
			if p.nullTest {
				continue
			}
			if p.inList != nil {
				if len(p.inList) == 2 {
					lits[p.litReg] = litVal{op: p.inList[0].op, p1: p.inList[0].p1, p3: p.inList[0].p3, p4: p.inList[0].p4, text: p.inList[0].text}
					lits[p.litReg2] = litVal{op: p.inList[1].op, p1: p.inList[1].p1, p3: p.inList[1].p3, p4: p.inList[1].p4, text: p.inList[1].text}
				}
				continue
			}
			if p.between {
				lits[p.litReg] = litVal{op: p.lo.op, p1: p.lo.p1, p3: p.lo.p3, p4: p.lo.p4, text: p.lo.text}
				lits[p.litReg2] = litVal{op: p.hi.op, p1: p.hi.p1, p3: p.hi.p3, p4: p.hi.p4, text: p.hi.text}
				continue
			}
			if p.arith {
				lits[p.constReg] = litVal{op: p.constOp, p1: p.constP1, p3: p.constP3, p4: p.constP4, text: p.constText}
			}
			lits[p.litReg] = litVal{op: p.litOp, p1: p.litP1, p3: p.litP3, p4: p.litP4, text: p.litText}
		}
		lit := litAt
		for reg := int64(2); reg < outBase; reg++ {
			lv, ok := lits[reg]
			if !ok {
				continue
			}
			data = append(data, row(lit, lv.op, lv.p1, reg, lv.p3, lv.p4, 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+lv.text))
			lit++
		}
	}
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainParenBoolScan builds the instruction list of a conjunction whose children are simple
// predicates or parenthesised OR groups:
//
//	(c = 5 OR b = 'x') AND c > 10
//	0 Init ...
//	1 OpenRead ...
//	2 Rewind ...
//	3 Column c r[1]
//	4 Eq 2 <group true> ...     if r[1]==r[2] goto <next child>
//	5 Column b r[1]
//	6 Ne 3 <next> ...           if r[1]!=r[3] goto <next>
//	7 Column c r[1]             <- next child starts here
//	8 Le 4 <next> ...           if r[1]<=r[4] goto <next>
//	9 Column b r[5]
//	  ResultRow ...
//
// An OR group that is not the last AND child jumps to the next child when a term is true, and to
// Next when its last term is false. The last AND child jumps to the output when true. A bare
// predicate child jumps to Next when false. A parenthesised single predicate is just a predicate.
//
// Scope: top-level AND of simple predicates and parenthesised OR groups, no OR outside a group,
// no nesting, no index and no rowid predicate.
func (db *DB) explainParenBoolScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	type pred struct {
		col       int
		posOp     string
		invOp     string
		nullTest  bool
		nullOp    string
		arith     bool
		unary     bool
		arithName string
		arithOp   string
		constOp   string
		constP1   int64
		constP4   Value
		constText string
		constReg  int64
		litOp     string
		litP1     int64
		litP4     Value
		litText   string
		colReg    int64
		litReg    int64
	}
	ops := []struct{ sql, pos, inv string }{
		{">=", "Ge", "Lt"}, {"<=", "Le", "Gt"}, {"<>", "Ne", "Eq"}, {"!=", "Ne", "Eq"},
		{"=", "Eq", "Ne"}, {">", "Gt", "Le"}, {"<", "Lt", "Ge"},
	}
	parseAtom := func(part string) (pred, bool) {
		part = strings.TrimSpace(part)
		upper := strings.ToUpper(part)
		nullOp := ""
		nullLen := 0
		switch {
		case strings.HasSuffix(upper, " IS NOT NULL"):
			nullOp, nullLen = "NotNull", len(" IS NOT NULL")
		case strings.HasSuffix(upper, " IS NULL"):
			nullOp, nullLen = "IsNull", len(" IS NULL")
		}
		if nullOp != "" {
			colName := strings.TrimSpace(part[:len(part)-nullLen])
			if dot := strings.LastIndex(colName, "."); dot >= 0 {
				colName = colName[dot+1:]
			}
			colName = strings.Trim(colName, `"`+"`"+`[]`)
			if colName == "" || strings.ContainsAny(colName, " ()+*'=") {
				return pred{}, false
			}
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(colName) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return pred{}, false
			}
			return pred{col: col, nullTest: true, nullOp: nullOp}, true
		}
		at := -1
		var pos, inv string
		opLen := 0
		for i := 0; i < len(part) && at < 0; i++ {
			for _, cand := range ops {
				if strings.HasPrefix(part[i:], cand.sql) {
					at, pos, inv, opLen = i, cand.pos, cand.inv, len(cand.sql)
					break
				}
			}
		}
		if at < 0 {
			return pred{}, false
		}
		colName := strings.TrimSpace(part[:at])
		raw := strings.TrimSpace(part[at+opLen:])
		if dot := strings.LastIndex(colName, "."); dot >= 0 {
			colName = colName[dot+1:]
		}
		colName = strings.Trim(colName, `"`+"`"+`[]`)
		if colName == "" || raw == "" || strings.ContainsAny(raw, " ()+") {
			return pred{}, false
		}
		col := -1
		for i, c := range tab.Columns {
			if foldName(c.Name) == foldName(colName) {
				col = i
				break
			}
		}
		if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
			return pred{}, false
		}
		p := pred{col: col, posOp: pos, invOp: inv}
		if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' && !strings.Contains(raw[1:len(raw)-1], "'") {
			p.litOp = "String8"
			p.litP4 = Text(raw[1 : len(raw)-1])
			p.litText = raw
			return p, true
		}
		digits := strings.TrimPrefix(raw, "-")
		if digits == "" || strings.Trim(digits, "0123456789") != "" {
			return pred{}, false
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < -1<<31 || v > 1<<31-1 {
			return pred{}, false
		}
		p.litOp = "Integer"
		p.litP1 = v
		p.litText = raw
		return p, true
	}
	// stripOuter returns the inside of a parenthesised group when the outer pair encloses the
	// whole string.
	stripOuter := func(s string) (string, bool) {
		s = strings.TrimSpace(s)
		if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
			return "", false
		}
		depth := 0
		for i := 0; i < len(s); i++ {
			switch s[i] {
			case '\'':
				j := i + 1
				for j < len(s) && s[j] != '\'' {
					j++
				}
				i = j
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 && i != len(s)-1 {
					return "", false
				}
			}
		}
		if depth != 0 {
			return "", false
		}
		return s[1 : len(s)-1], true
	}
	splitTop := func(s, word string) []string {
		var out []string
		depth := 0
		start := 0
		for i := 0; i < len(s); i++ {
			switch s[i] {
			case '\'':
				j := i + 1
				for j < len(s) && s[j] != '\'' {
					j++
				}
				i = j
			case '(':
				depth++
			case ')':
				depth--
			default:
				if depth == 0 && i+len(word) <= len(s) && strings.EqualFold(s[i:i+len(word)], word) {
					out = append(out, strings.TrimSpace(s[start:i]))
					start = i + len(word)
					i += len(word) - 1
				}
			}
		}
		out = append(out, strings.TrimSpace(s[start:]))
		return out
	}
	type child struct {
		group bool
		leaf  pred
		terms [][]pred
	}
	var children []child
	hasParen := false
	for _, part := range splitSQLAnd(where) {
		inner, grouped := stripOuter(part)
		if grouped {
			hasParen = true
			orParts := splitTop(inner, " OR ")
			var terms [][]pred
			for _, op := range orParts {
				var term []pred
				for _, ap := range splitSQLAnd(op) {
					p, ok := parseAtom(ap)
					if !ok {
						return nil, false
					}
					term = append(term, p)
				}
				if len(term) == 0 {
					return nil, false
				}
				terms = append(terms, term)
			}
			if len(terms) == 1 {
				if len(terms[0]) == 1 {
					children = append(children, child{leaf: terms[0][0]})
					continue
				}
				// The library reorders a parenthesised conjunction, so leave it to the
				// sketch rather than guess its order.
				return nil, false
			}
			children = append(children, child{group: true, terms: terms})
			continue
		}
		if len(splitTop(part, " OR ")) > 1 {
			return nil, false
		}
		p, ok := parseAtom(part)
		if !ok {
			return nil, false
		}
		children = append(children, child{leaf: p})
	}
	if !hasParen {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	ncol := len(src)
	realOuts := 0
	for _, c := range src {
		if c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
			realOuts++
		}
	}
	leafProbe := func(p pred) int {
		if p.col >= 0 && tab.Columns[p.col].affinity == affReal {
			return 1
		}
		return 0
	}
	litCount := 0
	for _, c := range children {
		if c.group {
			for _, term := range c.terms {
				for _, p := range term {
					if !p.nullTest {
						litCount++
					}
				}
			}
		} else if !c.leaf.nullTest {
			litCount++
		}
	}
	outBase := int64(2 + litCount)
	width := scanWidth(tab, append(append([]int{}, src...), func() []int {
		var cols []int
		for _, c := range children {
			if c.group {
				for _, term := range c.terms {
					for _, p := range term {
						cols = append(cols, p.col)
					}
				}
			} else {
				cols = append(cols, c.leaf.col)
			}
		}
		return cols
	}()...))
	starts := make([]int, len(children))
	addr := 3
	for i, c := range children {
		starts[i] = addr
		if c.group {
			for _, term := range c.terms {
				for _, p := range term {
					addr += 2 + leafProbe(p)
				}
			}
		} else {
			addr += 2 + leafProbe(c.leaf)
		}
	}
	outStart := addr
	resultAt := outStart + ncol + realOuts
	nextAt := resultAt + 1
	halt := nextAt + 1
	txAddr := halt + 1
	litAt := txAddr + 1
	gotoAddr := litAt + litCount
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
	}
	nextLit := int64(2)
	assign := func(p *pred) {
		if !p.nullTest {
			p.litReg = nextLit
			nextLit++
		}
	}
	for i := range children {
		if children[i].group {
			for ti := range children[i].terms {
				for pj := range children[i].terms[ti] {
					assign(&children[i].terms[ti][pj])
				}
			}
		} else {
			assign(&children[i].leaf)
		}
	}
	emitLeaf := func(a int, p pred, target int, positive bool) {
		probe := leafProbe(p)
		if p.nullTest {
			p5 := int64(128)
			if probe != 0 {
				p5 = 0
			}
			data = append(data, row(a, "Column", 0, int64(p.col), 1, Null(), p5,
				"r[1]= cursor 0 column "+strconv.Itoa(p.col)))
			if probe != 0 {
				data = append(data, row(a+1, "RealAffinity", 1, 0, 0, Null(), 0, ""))
			}
			op, sym := p.nullOp, "=="
			if op == "NotNull" {
				sym = "!="
			}
			if !positive {
				if p.nullOp == "IsNull" {
					op, sym = "NotNull", "!="
				} else {
					op, sym = "IsNull", "=="
				}
			}
			data = append(data, row(a+1+probe, op, 1, int64(target), 0, Null(), 0,
				"if r[1]"+sym+"NULL goto "+strconv.Itoa(target)))
			return
		}
		data = append(data, row(a, "Column", 0, int64(p.col), 1, Null(), 0,
			"r[1]= cursor 0 column "+strconv.Itoa(p.col)))
		if probe != 0 {
			data = append(data, row(a+1, "RealAffinity", 1, 0, 0, Null(), 0, ""))
		}
		if positive {
			p5 := int64(65)
			switch tab.Columns[p.col].affinity {
			case affText:
				p5 = 66
			case affNumeric:
				p5 = 67
			case affInteger:
				p5 = 68
			case affReal:
				p5 = 69
			}
			data = append(data, row(a+1+probe, p.posOp, p.litReg, int64(target), 1, Text("BINARY-8"), p5,
				"if r[1]"+explainCompareSymbol(p.posOp)+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(target)))
			return
		}
		p5 := int64(81)
		switch tab.Columns[p.col].affinity {
		case affText:
			p5 = 82
		case affNumeric:
			p5 = 83
		case affInteger:
			p5 = 84
		case affReal:
			p5 = 85
		}
		data = append(data, row(a+1+probe, p.invOp, p.litReg, int64(target), 1, Text("BINARY-8"), p5,
			"if r[1]"+explainCompareSymbol(p.invOp)+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(target)))
	}
	for i, c := range children {
		lastChild := i == len(children)-1
		if !c.group {
			emitLeaf(starts[i], c.leaf, nextAt, false)
			continue
		}
		trueTarget := outStart
		if !lastChild {
			trueTarget = starts[i+1]
		}
		termStart := starts[i]
		for ti, term := range c.terms {
			lastTerm := ti == len(c.terms)-1
			a := termStart
			for j, p := range term {
				lastInTerm := j == len(term)-1
				if lastInTerm && !lastTerm {
					emitLeaf(a, p, trueTarget, true)
					a += 2 + leafProbe(p)
					continue
				}
				target := nextAt
				if !lastTerm {
					target = termStart + 2*len(term)
				}
				emitLeaf(a, p, target, false)
				a += 2 + leafProbe(p)
			}
			termStart = a
		}
	}
	addrOut := outStart
	for i, c := range src {
		reg := outBase + int64(i)
		if c == tab.RowidAlias {
			data = append(data, row(addrOut, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			addrOut++
			continue
		}
		data = append(data, row(addrOut, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		addrOut++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(addrOut, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			addrOut++
		}
	}
	out := "output=r[" + strconv.FormatInt(outBase, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outBase, 10) + ".." + strconv.FormatInt(outBase+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(resultAt, "ResultRow", outBase, int64(ncol), 0, Null(), 0, out))
	data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	lit := litAt
	for _, c := range children {
		if c.group {
			for _, term := range c.terms {
				for _, p := range term {
					if p.nullTest {
						continue
					}
					if p.litOp == "String8" {
						data = append(data, row(lit, "String8", 0, p.litReg, 0, p.litP4, 0,
							"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
					} else {
						data = append(data, row(lit, "Integer", p.litP1, p.litReg, 0, Null(), 0,
							"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
					}
					lit++
				}
			}
			continue
		}
		p := c.leaf
		if p.nullTest {
			continue
		}
		if p.litOp == "String8" {
			data = append(data, row(lit, "String8", 0, p.litReg, 0, p.litP4, 0,
				"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
		} else {
			data = append(data, row(lit, "Integer", p.litP1, p.litReg, 0, Null(), 0,
				"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
		}
		lit++
	}
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainArithScan builds the instruction list of a plain scan with one arithmetic predicate:
//
//	0 Init         0 <transaction>
//	1 OpenRead     0 <root> 0 <width>
//	2 Rewind       0 <halt>
//	3 Column       0 <column> 2            r[2]= cursor 0 column <column>
//	4 Add          3 2 1                  r[1]=r[3]+r[2]
//	5 Le           4 <next> 1              80  if r[1]<=r[4] goto <next>
//	6 Column       0 <column> 5            r[5]= cursor 0 column <column>
//	  ResultRow    5 <ncol>
//	  Next         0 3 0                  1
//	  Halt
//	  Transaction  0 0 1 0                1  usesStmtJournal=0
//	  Integer      1 3 0                  r[3]=1
//	  Integer      5 4 0                  r[4]=5
//	  Goto         0 1
//
// A unary minus uses Subtract with a zero constant in r[2] and the column in r[3]. Arithmetic
// comparisons carry P5 80 and no P4. Scope is one predicate of the form `column <op> literal
// <comparison> literal`, or `-column <comparison> literal`, with integer literals and an
// unindexed non-rowid column.
func (db *DB) explainArithScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	// Find the comparison operator at top level.
	cmpOps := []struct{ sql, inv, sym string }{
		{">=", "Lt", "<"}, {"<=", "Gt", ">"}, {"<>", "Eq", "=="}, {"!=", "Eq", "=="},
		{"=", "Ne", "!="}, {">", "Le", "<="}, {"<", "Ge", ">="},
	}
	at := -1
	cmpOp := ""
	cmpSym := ""
	cmpLen := 0
	depth := 0
	for i := 0; i < len(where); i++ {
		switch where[i] {
		case '\'':
			j := i + 1
			for j < len(where) && where[j] != '\'' {
				j++
			}
			i = j
		case '(':
			depth++
		case ')':
			depth--
		default:
			if depth != 0 {
				continue
			}
			for _, cand := range cmpOps {
				if strings.HasPrefix(where[i:], cand.sql) {
					at, cmpOp, cmpSym, cmpLen = i, cand.inv, cand.sym, len(cand.sql)
					break
				}
			}
			if at >= 0 {
				i = len(where)
			}
		}
	}
	if at <= 0 {
		return nil, false
	}
	left := strings.TrimSpace(where[:at])
	right := strings.TrimSpace(where[at+cmpLen:])
	if left == "" || right == "" || strings.ContainsAny(right, " ()+") {
		return nil, false
	}
	parseLit := func(raw string) (explainSimpleLit, bool) {
		return parseExplainSimpleLit(raw)
	}
	lit, ok := parseLit(right)
	if !ok {
		return nil, false
	}
	litOp, litP1, litP3, litP4, litText := lit.op, lit.p1, lit.p3, lit.p4, lit.text
	unary := false
	unaryCol := ""
	binary := false
	arithOp := ""
	arithName := ""
	colName := ""
	constOp, constP1, constP3, constP4, constText := "", int64(0), int64(0), Value{}, ""
	if strings.HasPrefix(left, "-") {
		unary = true
		unaryCol = strings.TrimSpace(left[1:])
		colName = unaryCol
	} else {
		for i := 0; i < len(left); i++ {
			c := left[i]
			if c == '+' || c == '-' || c == '*' || c == '/' || c == '%' {
				colName = strings.TrimSpace(left[:i])
				raw := strings.TrimSpace(left[i+1:])
				cl, ok := parseLit(raw)
				if !ok || colName == "" {
					return nil, false
				}
				switch c {
				case '+':
					arithName, arithOp = "Add", "+"
				case '-':
					arithName, arithOp = "Subtract", "-"
				case '*':
					arithName, arithOp = "Multiply", "*"
				case '/':
					arithName, arithOp = "Divide", "/"
				case '%':
					arithName, arithOp = "Remainder", "%"
				}
				constOp, constP1, constP3, constP4, constText = cl.op, cl.p1, cl.p3, cl.p4, cl.text
				binary = true
				break
			}
		}
	}
	if !unary && !binary {
		return nil, false
	}
	if dot := strings.LastIndex(colName, "."); dot >= 0 {
		colName = colName[dot+1:]
	}
	colName = strings.Trim(colName, `"`+"`"+`[]`)
	if colName == "" || strings.ContainsAny(colName, " ()+*'=") {
		return nil, false
	}
	col := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(colName) {
			col = i
			break
		}
	}
	if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	ncol := len(src)
	realOuts := 0
	for _, c := range src {
		if c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
			realOuts++
		}
	}
	realProbe := 0
	if tab.Columns[col].affinity == affReal {
		realProbe = 1
	}
	width := scanWidth(tab, append(append([]int{}, src...), col))
	outBase := int64(5)
	outStart := 6 + realProbe
	resultAt := outStart + ncol + realOuts
	nextAt := resultAt + 1
	halt := nextAt + 1
	txAddr := halt + 1
	constAt := txAddr + 1
	litAt := txAddr + 2
	gotoAddr := txAddr + 3
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
	}
	colReg := int64(2)
	if unary {
		colReg = 3
	}
	data = append(data, row(3, "Column", 0, int64(col), colReg, Null(), 0,
		"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(col)))
	if realProbe != 0 {
		data = append(data, row(4, "RealAffinity", colReg, 0, 0, Null(), 0, ""))
	}
	if unary {
		data = append(data, row(4+realProbe, "Subtract", 3, 2, 1, Null(), 0, "r[1]=r[2]-r[3]"))
	} else {
		comment := "r[1]=r[2]" + arithOp + "r[3]"
		if arithOp == "+" || arithOp == "*" {
			comment = "r[1]=r[3]" + arithOp + "r[2]"
		}
		data = append(data, row(4+realProbe, arithName, 3, 2, 1, Null(), 0, comment))
	}
	data = append(data, row(5+realProbe, cmpOp, 4, int64(nextAt), 1, Null(), 80,
		"if r[1]"+cmpSym+"r[4] goto "+strconv.Itoa(nextAt)))
	addr := outStart
	for i, c := range src {
		reg := outBase + int64(i)
		if c == tab.RowidAlias {
			data = append(data, row(addr, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			addr++
			continue
		}
		data = append(data, row(addr, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		addr++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(addr, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			addr++
		}
	}
	out := "output=r[5]"
	if ncol > 1 {
		out = "output=r[5.." + strconv.Itoa(4+ncol) + "]"
	}
	data = append(data, row(resultAt, "ResultRow", outBase, int64(ncol), 0, Null(), 0, out))
	data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	if unary {
		data = append(data, row(constAt, "Integer", 0, 2, 0, Null(), 0, "r[2]=0"))
	} else {
		data = append(data, row(constAt, constOp, constP1, 3, constP3, constP4, 0, "r[3]="+constText))
	}
	data = append(data, row(litAt, litOp, litP1, 4, litP3, litP4, 0, "r[4]="+litText))
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainOrScan builds the instruction list of a plain scan with a disjunction of simple
// comparisons on unindexed columns:
//
//	0 Init         0 <transaction>
//	1 OpenRead     0 <root> 0 <width>
//	2 Rewind       0 <halt>
//	3 Column       0 <column> 1            r[1]= cursor 0 column <column>
//	4 <positive op>  2 <outputs> 1 BINARY-8  65/66  if r[1] <op> r[2] goto <outputs>
//	  Column       0 <column> 1            r[1]= cursor 0 column <column>
//	  <inverse op> <litReg> <next> 1 BINARY-8  81/82  if r[1] <inv> r[<litReg>] goto <next>
//	  Column       0 <column> <outBase+i>
//	  ResultRow    <outBase> <ncol>
//	  Next         0 3 0                  1
//	  Halt
//	  Transaction  0 0 1 0                1  usesStmtJournal=0
//	  <literal>    <litReg>
//	  Goto         0 1
//
// Every predicate but the last jumps to the output when it is true; the last jumps to Next when it
// is false. The jump-on-true opcodes carry 65 (66 for a TEXT column) in P5, and the final one the
// usual 81 (82 for TEXT). Columns share r[1], literals take r[2] upward, and outputs follow.
//
// Scope is two or more comparisons on unindexed non-rowid columns with integer or text literals.
// An index, a rowid predicate, a NULL, a real, or an AND falls back to the sketch.
func (db *DB) explainOrScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	// Split the disjunction at top-level ORs, leaving quoted text alone.
	var orParts []string
	depth := 0
	start := 0
	for i := 0; i < len(where); i++ {
		switch where[i] {
		case '\'':
			j := i + 1
			for j < len(where) && where[j] != '\'' {
				j++
			}
			i = j
		case '(':
			depth++
		case ')':
			depth--
		default:
			if depth == 0 && i+4 <= len(where) && strings.EqualFold(where[i:i+4], " OR ") {
				orParts = append(orParts, strings.TrimSpace(where[start:i]))
				start = i + 4
				i += 3
			}
		}
	}
	if depth != 0 {
		return nil, false
	}
	orParts = append(orParts, strings.TrimSpace(where[start:]))
	if len(orParts) < 2 {
		return nil, false
	}
	type pred struct {
		col       int
		posOp     string
		invOp     string
		nullTest  bool
		nullOp    string
		arith     bool
		unary     bool
		arithName string
		arithOp   string
		constOp   string
		constP1   int64
		constP3   int64
		constP4   Value
		constText string
		constReg  int64
		litOp     string
		litP1     int64
		litP3     int64
		litP4     Value
		litText   string
		colReg    int64
		litReg    int64
	}
	ops := []struct{ sql, pos, inv string }{
		{">=", "Ge", "Lt"}, {"<=", "Le", "Gt"}, {"<>", "Ne", "Eq"}, {"!=", "Ne", "Eq"},
		{"=", "Eq", "Ne"}, {">", "Gt", "Le"}, {"<", "Lt", "Ge"},
	}
	parseAtom := func(part string) (pred, bool) {
		upper := strings.ToUpper(strings.TrimSpace(part))
		nullOp := ""
		nullLen := 0
		switch {
		case strings.HasSuffix(upper, " IS NOT NULL"):
			nullOp, nullLen = "NotNull", len(" IS NOT NULL")
		case strings.HasSuffix(upper, " IS NULL"):
			nullOp, nullLen = "IsNull", len(" IS NULL")
		}
		if nullOp != "" {
			colName := strings.TrimSpace(strings.TrimSpace(part)[:len(strings.TrimSpace(part))-nullLen])
			if dot := strings.LastIndex(colName, "."); dot >= 0 {
				colName = colName[dot+1:]
			}
			colName = strings.Trim(colName, `"`+"`"+`[]`)
			if colName == "" || strings.ContainsAny(colName, " ()+*'=") {
				return pred{}, false
			}
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(colName) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return pred{}, false
			}
			return pred{col: col, nullTest: true, nullOp: nullOp}, true
		}
		at := -1
		var pos, inv string
		opLen := 0
		for i := 0; i < len(part) && at < 0; i++ {
			for _, cand := range ops {
				if strings.HasPrefix(part[i:], cand.sql) {
					at, pos, inv, opLen = i, cand.pos, cand.inv, len(cand.sql)
					break
				}
			}
		}
		if at < 0 {
			return pred{}, false
		}
		colName := strings.TrimSpace(part[:at])
		raw := strings.TrimSpace(part[at+opLen:])
		if raw == "" || strings.ContainsAny(raw, " ()+") {
			return pred{}, false
		}
		p := pred{posOp: pos, invOp: inv}
		if ac, an, ao, cl, ok := parseBinaryArith(colName, tab); ok {
			p.arith = true
			p.col = ac
			p.arithName = an
			p.arithOp = ao
			p.constOp = cl.op
			p.constP1 = cl.p1
			p.constP3 = cl.p3
			p.constP4 = cl.p4
			p.constText = cl.text
		} else if strings.HasPrefix(strings.TrimSpace(colName), "-") {
			name := strings.TrimSpace(strings.TrimSpace(colName)[1:])
			if dot := strings.LastIndex(name, "."); dot >= 0 {
				name = name[dot+1:]
			}
			name = strings.Trim(name, `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return pred{}, false
			}
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return pred{}, false
			}
			p.arith = true
			p.unary = true
			p.col = col
			p.arithName = "Subtract"
			p.arithOp = "-"
			p.constOp = "Integer"
			p.constP1 = 0
			p.constP4 = Null()
			p.constText = "0"
		} else {
			if dot := strings.LastIndex(colName, "."); dot >= 0 {
				colName = colName[dot+1:]
			}
			colName = strings.Trim(colName, `"`+"`"+`[]`)
			if colName == "" {
				return pred{}, false
			}
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(colName) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return pred{}, false
			}
			p.col = col
		}
		lit, ok := parseExplainSimpleLit(raw)
		if !ok {
			return pred{}, false
		}
		p.litOp = lit.op
		p.litP1 = lit.p1
		p.litP3 = lit.p3
		p.litP4 = lit.p4
		p.litText = lit.text
		return p, true
	}
	var terms [][]pred
	total := 0
	for _, part := range orParts {
		// Parentheses around a conjunction are redundant at this level: SQL evaluates AND
		// before OR, so strip them before splitting the term.
		part = strings.TrimSpace(part)
		if len(part) >= 2 && part[0] == '(' && part[len(part)-1] == ')' {
			depth := 0
			enclosed := true
			for i := 0; i < len(part); i++ {
				switch part[i] {
				case '\'':
					j := i + 1
					for j < len(part) && part[j] != '\'' {
						j++
					}
					i = j
				case '(':
					depth++
				case ')':
					depth--
					if depth == 0 && i != len(part)-1 {
						enclosed = false
					}
				}
			}
			if depth == 0 && enclosed {
				part = strings.TrimSpace(part[1 : len(part)-1])
			}
		}
		atomParts := splitSQLAnd(part)
		var term []pred
		for _, ap := range atomParts {
			p, ok := parseAtom(ap)
			if !ok {
				return nil, false
			}
			term = append(term, p)
		}
		if len(term) == 0 {
			return nil, false
		}
		terms = append(terms, term)
		total += len(term)
	}
	if total < 2 {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	ncol := len(src)
	realOuts := 0
	for _, c := range src {
		if c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
			realOuts++
		}
	}
	probe := func(p pred) int {
		if p.col >= 0 && tab.Columns[p.col].affinity == affReal {
			return 1
		}
		return 0
	}
	width := scanWidth(tab, append(append([]int{}, src...), func() []int {
		var cols []int
		for _, term := range terms {
			for _, p := range term {
				cols = append(cols, p.col)
			}
		}
		return cols
	}()...))
	nextReg := int64(2)
	arithColReg := int64(0)
	constRegs := map[string]int64{}
	litRegs := map[int64]bool{}
	allocConst := func(op, text string) int64 {
		key := op + "|" + text
		if reg, ok := constRegs[key]; ok {
			return reg
		}
		reg := nextReg
		constRegs[key] = reg
		litRegs[reg] = true
		nextReg++
		return reg
	}
	for i := range terms {
		for j := range terms[i] {
			p := &terms[i][j]
			if p.nullTest {
				p.colReg = 1
				continue
			}
			if p.arith {
				if p.unary {
					p.constReg = allocConst(p.constOp, p.constText)
				}
				if arithColReg == 0 {
					arithColReg = nextReg
					nextReg++
				}
				p.colReg = arithColReg
				if !p.unary {
					p.constReg = allocConst(p.constOp, p.constText)
				}
				p.litReg = allocConst(p.litOp, p.litText)
				continue
			}
			p.colReg = 1
			p.litReg = allocConst(p.litOp, p.litText)
		}
	}
	litCount := len(litRegs)
	outBase := nextReg
	termStart := make([]int, len(terms))
	addr := 3
	for i, term := range terms {
		termStart[i] = addr
		for _, p := range term {
			if p.arith {
				addr += 3
			} else {
				addr += 2
			}
			addr += probe(p)
		}
	}
	outStart := addr
	resultAt := outStart + ncol + realOuts
	nextAt := resultAt + 1
	halt := nextAt + 1
	txAddr := halt + 1
	litAt := txAddr + 1
	gotoAddr := litAt + litCount
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
	}
	for i, term := range terms {
		lastTerm := i == len(terms)-1
		a := termStart[i]
		for j, p := range term {
			lastInTerm := j == len(term)-1
			if p.nullTest {
				pr := probe(p)
				p5 := int64(128)
				if pr != 0 {
					p5 = 0
				}
				data = append(data, row(a, "Column", 0, int64(p.col), 1, Null(), p5,
					"r[1]= cursor 0 column "+strconv.Itoa(p.col)))
				if pr != 0 {
					data = append(data, row(a+1, "RealAffinity", 1, 0, 0, Null(), 0, ""))
				}
				if lastInTerm && !lastTerm {
					op, sym := p.nullOp, "=="
					if op == "NotNull" {
						sym = "!="
					}
					data = append(data, row(a+1+pr, op, 1, int64(outStart), 0, Null(), 0,
						"if r[1]"+sym+"NULL goto "+strconv.Itoa(outStart)))
					a += 2 + pr
					continue
				}
				op := "NotNull"
				sym := "!="
				if p.nullOp == "NotNull" {
					op, sym = "IsNull", "=="
				}
				target := nextAt
				if !lastTerm {
					target = termStart[i+1]
				}
				data = append(data, row(a+1+pr, op, 1, int64(target), 0, Null(), 0,
					"if r[1]"+sym+"NULL goto "+strconv.Itoa(target)))
				a += 2 + pr
				continue
			}
			if p.arith {
				pr := probe(p)
				data = append(data, row(a, "Column", 0, int64(p.col), p.colReg, Null(), 0,
					"r["+strconv.FormatInt(p.colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)))
				if pr != 0 {
					data = append(data, row(a+1, "RealAffinity", p.colReg, 0, 0, Null(), 0, ""))
				}
				comment := "r[1]=r[" + strconv.FormatInt(p.colReg, 10) + "]" + p.arithOp +
					"r[" + strconv.FormatInt(p.constReg, 10) + "]"
				p1, p2 := p.constReg, p.colReg
				if p.unary {
					comment = "r[1]=r[" + strconv.FormatInt(p.constReg, 10) + "]-r[" +
						strconv.FormatInt(p.colReg, 10) + "]"
					p1, p2 = p.colReg, p.constReg
				} else if p.arithOp == "+" || p.arithOp == "*" {
					comment = "r[1]=r[" + strconv.FormatInt(p.constReg, 10) + "]" + p.arithOp +
						"r[" + strconv.FormatInt(p.colReg, 10) + "]"
				}
				data = append(data, row(a+1+pr, p.arithName, p1, p2, 1, Null(), 0, comment))
				target := nextAt
				positive := lastInTerm && !lastTerm
				if !lastTerm {
					target = termStart[i+1]
				}
				if positive {
					target = outStart
					data = append(data, row(a+2+pr, p.posOp, p.litReg, int64(target), 1, Null(), 64,
						"if r[1]"+explainCompareSymbol(p.posOp)+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(target)))
				} else {
					data = append(data, row(a+2+pr, p.invOp, p.litReg, int64(target), 1, Null(), 80,
						"if r[1]"+explainCompareSymbol(p.invOp)+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(target)))
				}
				a += 3 + pr
				continue
			}
			pr := probe(p)
			data = append(data, row(a, "Column", 0, int64(p.col), 1, Null(), 0,
				"r[1]= cursor 0 column "+strconv.Itoa(p.col)))
			if pr != 0 {
				data = append(data, row(a+1, "RealAffinity", 1, 0, 0, Null(), 0, ""))
			}
			if lastInTerm && !lastTerm {
				p5 := int64(65)
				switch tab.Columns[p.col].affinity {
				case affText:
					p5 = 66
				case affNumeric:
					p5 = 67
				case affInteger:
					p5 = 68
				case affReal:
					p5 = 69
				}
				data = append(data, row(a+1+pr, p.posOp, p.litReg, int64(outStart), 1, Text("BINARY-8"), p5,
					"if r[1]"+explainCompareSymbol(p.posOp)+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(outStart)))
				a += 2 + pr
				continue
			}
			p5 := int64(81)
			switch tab.Columns[p.col].affinity {
			case affText:
				p5 = 82
			case affNumeric:
				p5 = 83
			case affInteger:
				p5 = 84
			case affReal:
				p5 = 85
			}
			target := nextAt
			if !lastTerm {
				target = termStart[i+1]
			}
			data = append(data, row(a+1+pr, p.invOp, p.litReg, int64(target), 1, Text("BINARY-8"), p5,
				"if r[1]"+explainCompareSymbol(p.invOp)+"r["+strconv.FormatInt(p.litReg, 10)+"] goto "+strconv.Itoa(target)))
			a += 2 + pr
		}
	}
	addrOut := outStart
	for i, c := range src {
		reg := outBase + int64(i)
		if c == tab.RowidAlias {
			data = append(data, row(addrOut, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			addrOut++
			continue
		}
		data = append(data, row(addrOut, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		addrOut++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(addrOut, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			addrOut++
		}
	}
	out := "output=r[" + strconv.FormatInt(outBase, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outBase, 10) + ".." + strconv.FormatInt(outBase+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(resultAt, "ResultRow", outBase, int64(ncol), 0, Null(), 0, out))
	data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	type litVal struct {
		op   string
		p1   int64
		p3   int64
		p4   Value
		text string
	}
	lits := map[int64]litVal{}
	for _, term := range terms {
		for _, p := range term {
			if p.nullTest {
				continue
			}
			if p.arith {
				lits[p.constReg] = litVal{op: p.constOp, p1: p.constP1, p3: p.constP3, p4: p.constP4, text: p.constText}
			}
			lits[p.litReg] = litVal{op: p.litOp, p1: p.litP1, p3: p.litP3, p4: p.litP4, text: p.litText}
		}
	}
	lit := litAt
	for reg := int64(2); reg < outBase; reg++ {
		lv, ok := lits[reg]
		if !ok {
			continue
		}
		data = append(data, row(lit, lv.op, lv.p1, reg, lv.p3, lv.p4, 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+lv.text))
		lit++
	}
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// indexFold is strings.Index with a case-insensitive needle.
func indexFold(s, sub string) int {
	return strings.Index(strings.ToUpper(s), strings.ToUpper(sub))
}

// explainCompareSymbol returns the operator a comparison opcode spells in the library's
// EXPLAIN comment.
func explainCompareSymbol(op string) string {
	switch op {
	case "Eq":
		return "=="
	case "Ne":
		return "!="
	case "Lt":
		return "<"
	case "Le":
		return "<="
	case "Gt":
		return ">"
	case "Ge":
		return ">="
	}
	return op
}

// explainBetweenScan builds the instruction list of a plain scan with a single BETWEEN predicate
// on an unindexed column:
//
//	0 Init         0 <transaction>
//	1 OpenRead     0 <root> 0 <width>
//	2 Rewind       0 <halt>
//	3 Column       0 <column> 1            r[1]= cursor 0 column <column>
//	4 Lt           3 <next> 1 BINARY-8  81/82  if r[1]<r[3] goto <next>
//	5 Gt           4 <next> 1 BINARY-8  81/82  if r[1]>r[4] goto <next>
//	6 Column       0 <column> 5           r[5]= cursor 0 column <column>
//	  ResultRow    5 <ncol>
//	  Next         0 3 0                  1
//	  Halt
//	  Transaction  0 0 1 0                1  usesStmtJournal=0
//	  <lower>      3
//	  <upper>      4
//	  Goto         0 1
//
// BETWEEN leaves r[2] unused: the bounds take r[3] and r[4], and the outputs start at r[5]. Both
// jumps go to Next. The comparison P5 is 82 for a TEXT-affinity column and 81 otherwise.
//
// Scope is one BETWEEN on an unindexed non-rowid column with integer or text bounds. A further
// AND/OR, an index, a rowid column, a NULL, or a real falls back to the sketch.
func (db *DB) explainBetweenScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	bi := indexFold(where, " BETWEEN ")
	if bi <= 0 {
		return nil, false
	}
	colName := strings.TrimSpace(where[:bi])
	bounds := strings.TrimSpace(where[bi+len(" BETWEEN "):])
	if dot := strings.LastIndex(colName, "."); dot >= 0 {
		colName = colName[dot+1:]
	}
	colName = strings.Trim(colName, `"`+"`"+`[]`)
	if colName == "" || strings.ContainsAny(colName, " ()+*'=") {
		return nil, false
	}
	col := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(colName) {
			col = i
			break
		}
	}
	if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
		return nil, false
	}
	// A BETWEEN on a column that leads an index uses that index, which the
	// multi-column emitter covers. Otherwise C scans the table even when the
	// table has indexes on other columns.
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) && len(ix.Columns) > 0 && foldName(ix.Columns[0]) == foldName(colName) {
				return nil, false
			}
		}
	}
	// The bounds are one lower and one upper literal joined by AND.
	ai := indexFold(bounds, " AND ")
	if ai <= 0 || indexFold(bounds[ai+len(" AND "):], " AND ") >= 0 {
		return nil, false
	}
	loRaw := strings.TrimSpace(bounds[:ai])
	hiRaw := strings.TrimSpace(bounds[ai+len(" AND "):])
	type bound struct {
		op   string
		p1   int64
		p3   int64
		p4   Value
		text string
	}
	parse := func(raw string) (bound, bool) {
		lit, ok := parseExplainSimpleLit(raw)
		if !ok {
			return bound{}, false
		}
		return bound{op: lit.op, p1: lit.p1, p3: lit.p3, p4: lit.p4, text: lit.text}, true
	}
	lo, ok := parse(loRaw)
	if !ok {
		return nil, false
	}
	hi, ok := parse(hiRaw)
	if !ok {
		return nil, false
	}
	sameBounds := lo.op == hi.op && lo.text == hi.text
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	ncol := len(src)
	realOuts := 0
	for _, c := range src {
		if c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
			realOuts++
		}
	}
	aff := tab.Columns[col].affinity
	realProbe := 0
	if aff == affReal {
		realProbe = 1
	}
	// If an index covers the projection, C scans that index rather than the
	// table, so the table-scan shape is not the one to emit.
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) != foldName(tab.Name) {
				continue
			}
			covered := true
			for _, c := range src {
				if c == tab.RowidAlias {
					continue
				}
				found := false
				for _, name := range ix.Columns {
					if foldName(name) == foldName(tab.Columns[c].Name) {
						found = true
						break
					}
				}
				if !found {
					covered = false
					break
				}
			}
			if covered {
				return nil, false
			}
		}
	}
	outBase := int64(5)
	if sameBounds {
		outBase = 4
	}
	width := scanWidth(tab, append(append([]int{}, src...), col))
	nextAt := 7 + ncol + realProbe + realOuts
	halt := 8 + ncol + realProbe + realOuts
	txAddr := 9 + ncol + realProbe + realOuts
	loAt := 10 + ncol + realProbe + realOuts
	gotoAddr := 12 + ncol + realProbe + realOuts
	if sameBounds {
		gotoAddr = loAt + 1
	}
	p5 := int64(81)
	switch aff {
	case affText:
		p5 = 82
	case affNumeric:
		p5 = 83
	case affInteger:
		p5 = 84
	case affReal:
		p5 = 85
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
		row(3, "Column", 0, int64(col), 1, Null(), 0,
			"r[1]= cursor 0 column "+strconv.Itoa(col)),
	}
	if realProbe != 0 {
		data = append(data, row(4, "RealAffinity", 1, 0, 0, Null(), 0, ""))
	}
	data = append(data,
		row(4+realProbe, "Lt", 3, int64(nextAt), 1, Text("BINARY-8"), p5,
			"if r[1]<r[3] goto "+strconv.Itoa(nextAt)),
		row(5+realProbe, "Gt", 4, int64(nextAt), 1, Text("BINARY-8"), p5,
			"if r[1]>r[4] goto "+strconv.Itoa(nextAt)),
	)
	if sameBounds {
		data[5+realProbe][2] = Int(3)
		data[5+realProbe][7] = Text("if r[1]>r[3] goto " + strconv.Itoa(nextAt))
	}
	addr := 6 + realProbe
	for i, c := range src {
		reg := outBase + int64(i)
		if c == tab.RowidAlias {
			data = append(data, row(addr, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			addr++
			continue
		}
		data = append(data, row(addr, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		addr++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(addr, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			addr++
		}
	}
	out := "output=r[" + strconv.FormatInt(outBase, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outBase, 10) + ".." + strconv.FormatInt(outBase+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(addr, "ResultRow", outBase, int64(ncol), 0, Null(), 0, out))
	data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	for i, b := range []bound{lo, hi} {
		if sameBounds && i == 1 {
			break
		}
		addr := loAt + i
		reg := int64(3 + i)
		data = append(data, row(addr, b.op, b.p1, reg, b.p3, b.p4, 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+b.text))
	}
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainRowidBetweenScan builds the instruction list of a rowid BETWEEN
// predicate. The lower bound seeks the table b-tree, the upper bound is compared
// against the rowid, and the outputs start at r[4].
func (db *DB) explainRowidBetweenScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " 	,()") {
		return nil, false
	}
	bi := indexFold(where, " BETWEEN ")
	if bi <= 0 {
		return nil, false
	}
	keyName := strings.Trim(strings.TrimSpace(where[:bi]), `"`+"`"+`[]`)
	if keyName == "" || strings.ContainsAny(keyName, " 	.()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || len(tab.Columns) == 0 || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	rowidName := foldName(keyName) == "rowid" || foldName(keyName) == "_rowid_" || foldName(keyName) == "oid"
	if tab.RowidAlias >= 0 && foldName(keyName) == foldName(tab.Columns[tab.RowidAlias].Name) {
		rowidName = true
	}
	if !rowidName {
		return nil, false
	}
	bounds := strings.TrimSpace(where[bi+len(" BETWEEN "):])
	ai := indexFold(bounds, " AND ")
	if ai <= 0 || indexFold(bounds[ai+len(" AND "):], " AND ") >= 0 {
		return nil, false
	}
	lo, ok := parseExplainSimpleLit(strings.TrimSpace(bounds[:ai]))
	if !ok {
		return nil, false
	}
	hi, ok := parseExplainSimpleLit(strings.TrimSpace(bounds[ai+len(" AND "):]))
	if !ok {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	ncol := len(src)
	realOuts := 0
	for _, c := range src {
		if c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
			realOuts++
		}
	}
	width := scanWidth(tab, src)
	resultAt := 6 + ncol + realOuts
	nextAt := resultAt + 1
	halt := nextAt + 1
	txAddr := halt + 1
	loAt := txAddr + 1
	gotoAddr := loAt + 1
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2, "SeekGE", 0, int64(halt), 1, Null(), 0, "key=r[1]; pk"),
		row(3, hi.op, hi.p1, 2, hi.p3, hi.p4, 0, "r[2]="+hi.text),
		row(4, "Rowid", 0, 3, 0, Null(), 0, "r[3]= rowid of 0"),
		row(5, "Gt", 2, int64(halt), 3, Null(), 83, "if r[3]>r[2] goto "+strconv.Itoa(halt)),
	}
	addr := 6
	for i, c := range src {
		reg := int64(4 + i)
		if c == tab.RowidAlias {
			data = append(data, row(addr, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			addr++
			continue
		}
		data = append(data, row(addr, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		addr++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(addr, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			addr++
		}
	}
	out := "output=r[4]"
	if ncol > 1 {
		out = "output=r[4.." + strconv.Itoa(ncol+3) + "]"
	}
	data = append(data,
		row(resultAt, "ResultRow", 4, int64(ncol), 0, Null(), 0, out),
		row(nextAt, "Next", 0, 4, 0, Null(), 0, ""),
		row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
		row(loAt, lo.op, lo.p1, 1, lo.p3, lo.p4, 0, "r[1]="+lo.text),
		row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	return data, true
}

// explainInScan builds the instruction list of a plain scan with an IN literal list on an
// unindexed column. The library uses three shapes:
//
// One value: a single Ne jumps to Next, outputs start at r[3]:
//
//	Column  0 <column> 1
//	Ne      2 <next> 1 BINARY-8 81/82
//
// Two values: a Noop opens the expression, Eq on the first value jumps to the output, Ne on the
// second jumps to Next, outputs start at r[4]:
//
//	Noop    0 0 0 0  begin IN expr
//	Column  0 <column> 1
//	Eq      1 <outputs> 2 BINARY-8 65/66   if r[2]==r[1] goto <outputs>
//	Ne      1 <next> 3 BINARY-8 81/82     if r[3]!=r[1] goto <next>; end IN expr
//
// Three or more: a subroutine fills an ephemeral index once, then the scan probes it:
//
//	Noop    0 0 0 0  begin IN expr
//	BeginSubrtn 0 1 0  r[1]=NULL
//	Once    0 <return>
//	OpenEphemeral 1 1 0 k(1,B)  nColumn=1; RHS of IN operator
//	<literal> 2; MakeRecord 2 1 3 A/B; IdxInsert 1 3 2 1  (once per value)
//	NullRow 1
//	Return  1 5 1
//	Column  0 <column> 4
//	IsNull  4 <next>
//	NotFound 1 <next> 4 1  key=r[4]; end IN expr
//
// Scope: one IN on an unindexed non-rowid column, integer or text literals, no other predicate.
func explainINAffinity(aff affinity) string {
	switch aff {
	case affText:
		return "B"
	case affNumeric:
		return "C"
	case affInteger:
		return "D"
	case affReal:
		return "C"
	default:
		return "A"
	}
}

func (db *DB) explainInScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	negate := false
	ii := indexFold(where, " NOT IN ")
	opLen := len(" NOT IN ")
	if ii > 0 {
		negate = true
	} else {
		ii = indexFold(where, " IN ")
		opLen = len(" IN ")
	}
	if ii <= 0 {
		return nil, false
	}
	colName := strings.TrimSpace(where[:ii])
	rhs := strings.TrimSpace(where[ii+opLen:])
	if dot := strings.LastIndex(colName, "."); dot >= 0 {
		colName = colName[dot+1:]
	}
	colName = strings.Trim(colName, `"`+"`"+`[]`)
	if colName == "" || strings.ContainsAny(colName, " ()+*'=") {
		return nil, false
	}
	if len(rhs) < 2 || rhs[0] != '(' || rhs[len(rhs)-1] != ')' {
		return nil, false
	}
	inside := rhs[1 : len(rhs)-1]
	if strings.TrimSpace(inside) == "" {
		return nil, false
	}
	col := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(colName) {
			col = i
			break
		}
	}
	isRowid := col >= 0 && col == tab.RowidAlias
	if col < 0 && tab.RowidAlias >= 0 &&
		(foldName(colName) == "rowid" || foldName(colName) == "_rowid_" || foldName(colName) == "oid") {
		isRowid = true
		col = tab.RowidAlias
	}
	if col < 0 || tab.Columns[col].Collate != "" {
		return nil, false
	}
	type item struct {
		op   string
		p1   int64
		p3   int64
		p4   Value
		text string
	}
	var items []item
	for _, part := range splitSQLList(inside) {
		raw := strings.TrimSpace(part)
		lit, ok := parseExplainSimpleLit(raw)
		if !ok {
			return nil, false
		}
		items = append(items, item{op: lit.op, p1: lit.p1, p3: lit.p3, p4: lit.p4, text: lit.text})
	}
	if len(items) == 0 {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	ncol := len(src)
	realOuts := 0
	for _, c := range src {
		if c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
			realOuts++
		}
	}
	aff := tab.Columns[col].affinity
	realProbe := 0
	if aff == affReal {
		realProbe = 1
	}
	width := scanWidth(tab, append(append([]int{}, src...), col))
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	copyIN := db.ExplainINCopyAffinity && aff != affBlob
	p5cmp, p5true := int64(81), int64(65)
	switch aff {
	case affText:
		p5cmp, p5true = 82, 66
	case affNumeric:
		p5cmp, p5true = 83, 67
	case affInteger:
		p5cmp, p5true = 84, 68
	case affReal:
		if db.ExplainINCopyAffinity {
			p5cmp, p5true = 83, 67
		} else {
			p5cmp, p5true = 85, 69
		}
	}
	if len(items) == 1 && aff == affReal {
		p5cmp = 85
	}
	emitOutputs := func(data [][]Value, start int, base int64) [][]Value {
		addr := start
		for i, c := range src {
			reg := base + int64(i)
			if c == tab.RowidAlias {
				data = append(data, row(addr, "Rowid", 0, reg, 0, Null(), 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
				addr++
				continue
			}
			data = append(data, row(addr, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
			addr++
			if tab.Columns[c].affinity == affReal {
				data = append(data, row(addr, "RealAffinity", reg, 0, 0, Null(), 0, ""))
				addr++
			}
		}
		out := "output=r[" + strconv.FormatInt(base, 10) + "]"
		if ncol > 1 {
			out = "output=r[" + strconv.FormatInt(base, 10) + ".." + strconv.FormatInt(base+int64(ncol)-1, 10) + "]"
		}
		data = append(data, row(addr, "ResultRow", base, int64(ncol), 0, Null(), 0, out))
		return data
	}
	emitTail := func(data [][]Value, nextAt int) [][]Value {
		halt := nextAt + 1
		txAddr := nextAt + 2
		data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
		data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
		data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
		return data
	}
	k := len(items)
	if isRowid {
		if negate {
			switch k {
			case 1:
				outBase := int64(3)
				outStart := 5
				resultAt := outStart + ncol + realOuts
				nextAt := resultAt + 1
				halt := nextAt + 1
				txAddr := halt + 1
				litAt := txAddr + 1
				gotoAddr := litAt + 1
				data := [][]Value{
					row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
					row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
						"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
					row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
					row(3, "Rowid", 0, 1, 0, Null(), 0, "r[1]="+tab.Name+".rowid"),
					row(4, "Eq", 2, int64(nextAt), 1, Null(), 84, "if r[1]==r[2] goto "+strconv.Itoa(nextAt)),
				}
				data = emitOutputs(data, outStart, outBase)
				data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
				data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
				data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
				data = append(data, row(litAt, items[0].op, items[0].p1, 2, items[0].p3, items[0].p4, 0, "r[2]="+items[0].text))
				data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
				return data, true
			case 2:
				same := items[0].op == items[1].op && items[0].text == items[1].text
				nulls := 0
				if items[0].op == "Null" {
					nulls++
				}
				if items[1].op == "Null" {
					nulls++
				}
				extra := nulls
				outBase := int64(5)
				if same {
					outBase = 4
				}
				outStart := 11 + extra
				nextAt := 12 + ncol + extra
				halt := 13 + ncol + extra
				txAddr := 14 + ncol + extra
				lit1At := 15 + ncol + extra
				lit2At := 16 + ncol + extra
				gotoAddr := 17 + ncol + extra
				data := [][]Value{
					row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
					row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
						"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
					row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
					row(3, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
					row(4, "Rowid", 0, 1, 0, Null(), 0, "r[1]="+tab.Name+".rowid"),
					row(5, "BitAnd", 1, 1, 2, Null(), 0, "r[2]=r[1]&r[1]"),
				}
				addr := 6
				for i, it := range items {
					reg := int64(3 + i)
					if same {
						reg = 3
					}
					if it.op == "Null" {
						data = append(data, row(addr, "BitAnd", 2, reg, 2, Null(), 0,
							"r[2]=r[2]&r["+strconv.FormatInt(reg, 10)+"]"))
						addr++
					}
					data = append(data, row(addr, "Eq", 1, int64(10+extra), reg, Null(), 68,
						"if r["+strconv.FormatInt(reg, 10)+"]==r[1] goto "+strconv.Itoa(10+extra)))
					addr++
				}
				data = append(data,
					row(addr, "IsNull", 2, int64(nextAt), 0, Null(), 0, "if r[2]==NULL goto "+strconv.Itoa(nextAt)),
					row(addr+1, "Goto", 0, int64(outStart), 0, Null(), 0, "end IN expr"),
					row(addr+2, "Goto", 0, int64(nextAt), 0, Null(), 0, ""),
				)
				data = emitOutputs(data, outStart, outBase)
				data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
				data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
				data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
				data = append(data, row(lit1At, items[0].op, items[0].p1, 3, items[0].p3, items[0].p4, 0, "r[3]="+items[0].text))
				if same {
					data = append(data, row(lit2At, "Goto", 0, 1, 0, Null(), 0, ""))
				} else {
					data = append(data, row(lit2At, items[1].op, items[1].p1, 4, items[1].p3, items[1].p4, 0, "r[4]="+items[1].text))
					data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
				}
				return data, true
			default:
				outBase := int64(7)
				outStart := 20 + 3*k
				copyShift := 0
				keyReg := int64(6)
				if copyIN {
					copyShift = 2
					outBase = 8
					outStart = 20 + 3*k + copyShift
					keyReg = 7
				}
				nextAt := outStart + ncol + 1 + realOuts
				halt := nextAt + 1
				txAddr := halt + 1
				gotoAddr := txAddr + 1
				data := [][]Value{
					row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
					row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
						"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
					row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
					row(3, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
					row(4, "BeginSubrtn", 0, 2, 0, Null(), 0, "r[2]=NULL"),
					row(5, "Once", 0, int64(8+3*k), 0, Null(), 0, ""),
					row(6, "OpenEphemeral", 1, 1, 0, Text("k(1,)"), 0, "nColumn=1; RHS of IN operator"),
				}
				for i, it := range items {
					a := 7 + 3*i
					data = append(data, row(a, it.op, it.p1, 3, it.p3, it.p4, 0, "r[3]="+it.text))
					data = append(data, row(a+1, "MakeRecord", 3, 1, 4, Text("D"), 0, "r[4]=mkrec(r[3])"))
					data = append(data, row(a+2, "IdxInsert", 1, 4, 3, Int(1), 0, "key=r[4]"))
				}
				data = append(data,
					row(7+3*k, "NullRow", 1, 0, 0, Null(), 0, ""),
					row(8+3*k, "Return", 2, 5, 1, Null(), 0, ""),
					row(9+3*k, "Integer", 0, 1, 0, Null(), 0, "r[1]=0"),
					row(10+3*k, "Rewind", 1, int64(12+3*k), 0, Null(), 0, ""),
					row(11+3*k, "Column", 1, 0, 1, Null(), 128, "r[1]=first_entry_in(1)"),
					row(12+3*k, "Rowid", 0, 5, 0, Null(), 0, "r[5]="+tab.Name+".rowid"),
				)
				if copyIN {
					data = append(data,
						row(13+3*k, "Copy", 5, 6, 0, Null(), 0, "r[6]=r[5]"),
						row(14+3*k, "Affinity", 6, 1, 0, Text(explainINAffinity(tab.Columns[col].affinity)), 0, "affinity(r[6])"),
						row(13+3*k+copyShift, "Found", 1, int64(19+3*k+copyShift), 6, Int(1), 0, "key=r[6]"),
						row(14+3*k+copyShift, "NotNull", 1, int64(20+3*k+copyShift), 0, Null(), 0, "if r[1]!=NULL goto "+strconv.Itoa(20+3*k+copyShift)),
						row(15+3*k+copyShift, "Rewind", 1, int64(20+3*k+copyShift), 0, Null(), 0, ""),
						row(16+3*k+copyShift, "Column", 1, 0, keyReg, Null(), 0, "r["+strconv.FormatInt(keyReg, 10)+"]= cursor 1 column 0"),
						row(17+3*k+copyShift, "Ne", 6, int64(20+3*k+copyShift), keyReg, Null(), 0,
							"if r["+strconv.FormatInt(keyReg, 10)+"]!=r[6] goto "+strconv.Itoa(20+3*k+copyShift)),
						row(18+3*k+copyShift, "Goto", 0, int64(nextAt), 0, Null(), 0, "end IN expr"),
						row(19+3*k+copyShift, "Goto", 0, int64(nextAt), 0, Null(), 0, ""),
					)
				} else {
					data = append(data,
						row(13+3*k, "Found", 1, int64(19+3*k), 5, Int(1), 0, "key=r[5]"),
						row(14+3*k, "NotNull", 1, int64(20+3*k), 0, Null(), 0, "if r[1]!=NULL goto "+strconv.Itoa(20+3*k)),
						row(15+3*k, "Rewind", 1, int64(20+3*k), 0, Null(), 0, ""),
						row(16+3*k, "Column", 1, 0, 6, Null(), 0, "r[6]= cursor 1 column 0"),
						row(17+3*k, "Ne", 5, int64(20+3*k), 6, Null(), 0,
							"if r[6]!=r[5] goto "+strconv.Itoa(20+3*k)),
						row(18+3*k, "Goto", 0, int64(nextAt), 0, Null(), 0, "end IN expr"),
						row(19+3*k, "Goto", 0, int64(nextAt), 0, Null(), 0, ""),
					)
				}
				data = emitOutputs(data, outStart, outBase)
				data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
				data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
				data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
				data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
				return data, true
			}
		}
		if k == 1 {
			outBase := int64(2)
			outStart := 4
			resultAt := outStart + ncol + realOuts
			halt := resultAt + 1
			txAddr := halt + 1
			gotoAddr := txAddr + 1
			data := [][]Value{
				row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
				row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
					"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
				row(2, items[0].op, items[0].p1, 1, items[0].p3, items[0].p4, 0, "r[1]="+items[0].text),
				row(3, "SeekRowid", 0, int64(halt), 1, Null(), 0, "intkey=r[1]"),
			}
			data = emitOutputs(data, outStart, outBase)
			data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
			data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
			data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
			return data, true
		}
		outBase := int64(5)
		outStart := 11 + 3*k
		nextAt := outStart + ncol + 1 + realOuts
		halt := nextAt + 1
		txAddr := halt + 1
		gotoAddr := txAddr + 1
		data := [][]Value{
			row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
			row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
				"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
			row(2, "BeginSubrtn", 0, 2, 0, Null(), 0, "r[2]=NULL"),
			row(3, "Once", 0, int64(6+3*k), 0, Null(), 0, ""),
			row(4, "OpenEphemeral", 1, 1, 0, Text("k(1,)"), 0, "nColumn=1; RHS of IN operator"),
		}
		for i, it := range items {
			a := 5 + 3*i
			data = append(data, row(a, it.op, it.p1, 3, it.p3, it.p4, 0, "r[3]="+it.text))
			data = append(data, row(a+1, "MakeRecord", 3, 1, 4, Text("D"), 0, "r[4]=mkrec(r[3])"))
			data = append(data, row(a+2, "IdxInsert", 1, 4, 3, Int(1), 0, "key=r[4]"))
		}
		data = append(data,
			row(5+3*k, "NullRow", 1, 0, 0, Null(), 0, ""),
			row(6+3*k, "Return", 2, 3, 1, Null(), 0, ""),
			row(7+3*k, "Rewind", 1, int64(halt), 0, Null(), 0, ""),
			row(8+3*k, "Column", 1, 0, 1, Null(), 0, "r[1]= cursor 1 column 0"),
			row(9+3*k, "IsNull", 1, int64(nextAt), 0, Null(), 0, "if r[1]==NULL goto "+strconv.Itoa(nextAt)),
			row(10+3*k, "SeekRowid", 0, int64(nextAt), 1, Null(), 0, "intkey=r[1]"),
		)
		data = emitOutputs(data, outStart, outBase)
		data = append(data, row(nextAt, "Next", 1, int64(8+3*k), 0, Null(), 0, ""))
		data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
		data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
		data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
		return data, true
	}
	var data [][]Value
	switch k {
	case 1:
		outBase := int64(3)
		nextAt := 6 + ncol + realProbe + realOuts
		halt := 7 + ncol + realProbe + realOuts
		txAddr := 8 + ncol + realProbe + realOuts
		litAt := 9 + ncol + realProbe + realOuts
		gotoAddr := 10 + ncol + realProbe + realOuts
		opcode, sym := "Ne", "!="
		if negate {
			opcode, sym = "Eq", "=="
		}
		data = append(data,
			row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
			row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
				"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
			row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
			row(3, "Column", 0, int64(col), 1, Null(), 0, "r[1]= cursor 0 column "+strconv.Itoa(col)),
		)
		if realProbe != 0 {
			data = append(data, row(4, "RealAffinity", 1, 0, 0, Null(), 0, ""))
		}
		data = append(data, row(4+realProbe, opcode, 2, int64(nextAt), 1, Text("BINARY-8"), p5cmp,
			"if r[1]"+sym+"r[2] goto "+strconv.Itoa(nextAt)))
		data = emitOutputs(data, 5+realProbe, outBase)
		data = emitTail(data, nextAt)
		data = append(data, row(litAt, items[0].op, items[0].p1, 2, items[0].p3, items[0].p4, 0,
			"r[2]="+items[0].text))
		data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
		return data, true
	case 2:
		same := items[0].op == items[1].op && items[0].text == items[1].text
		secondReg := int64(3)
		if same {
			secondReg = 2
		}
		if negate {
			nulls := 0
			if items[0].op == "Null" {
				nulls++
			}
			if items[1].op == "Null" {
				nulls++
			}
			extra := nulls
			outBase := int64(5)
			if same {
				outBase = 4
			}
			outStart := 11 + extra + realProbe
			nextAt := 12 + ncol + extra + realProbe + realOuts
			halt := 13 + ncol + extra + realProbe + realOuts
			txAddr := 14 + ncol + extra + realProbe + realOuts
			lit1At := 15 + ncol + extra + realProbe + realOuts
			lit2At := 16 + ncol + extra + realProbe + realOuts
			gotoAddr := 17 + ncol + extra + realProbe + realOuts
			data = append(data,
				row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
				row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
					"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
				row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
				row(3, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
				row(4, "Column", 0, int64(col), 1, Null(), 0, "r[1]= cursor 0 column "+strconv.Itoa(col)),
			)
			if realProbe != 0 {
				data = append(data, row(5, "RealAffinity", 1, 0, 0, Null(), 0, ""))
			}
			data = append(data, row(5+realProbe, "BitAnd", 1, 1, 2, Null(), 0, "r[2]=r[1]&r[1]"))
			addr := 6 + realProbe
			for i, it := range items {
				reg := int64(3 + i)
				if same {
					reg = 3
				}
				if it.op == "Null" {
					data = append(data, row(addr, "BitAnd", 2, reg, 2, Null(), 0,
						"r[2]=r[2]&r["+strconv.FormatInt(reg, 10)+"]"))
					addr++
				}
				data = append(data, row(addr, "Eq", 1, int64(10+extra+realProbe), reg, Text("BINARY-8"), p5true,
					"if r["+strconv.FormatInt(reg, 10)+"]==r[1] goto "+strconv.Itoa(10+extra+realProbe)))
				addr++
			}
			data = append(data,
				row(addr, "IsNull", 2, int64(nextAt), 0, Null(), 0, "if r[2]==NULL goto "+strconv.Itoa(nextAt)),
				row(addr+1, "Goto", 0, int64(outStart), 0, Null(), 0, "end IN expr"),
				row(addr+2, "Goto", 0, int64(nextAt), 0, Null(), 0, ""),
			)
			data = emitOutputs(data, outStart, outBase)
			data = emitTail(data, nextAt)
			data = append(data, row(lit1At, items[0].op, items[0].p1, 3, items[0].p3, items[0].p4, 0, "r[3]="+items[0].text))
			if same {
				data = append(data, row(lit2At, "Goto", 0, 1, 0, Null(), 0, ""))
			} else {
				data = append(data, row(lit2At, items[1].op, items[1].p1, 4, items[1].p3, items[1].p4, 0, "r[4]="+items[1].text))
				data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
			}
			return data, true
		}
		outBase := int64(4)
		if same {
			outBase = 3
		}
		outStart := 7 + realProbe
		nextAt := 8 + ncol + realProbe + realOuts
		halt := 9 + ncol + realProbe + realOuts
		txAddr := 10 + ncol + realProbe + realOuts
		lit1At := 11 + ncol + realProbe + realOuts
		lit2At := 12 + ncol + realProbe + realOuts
		gotoAddr := 13 + ncol + realProbe + realOuts
		data = append(data,
			row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
			row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
				"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
			row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
			row(3, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
			row(4, "Column", 0, int64(col), 1, Null(), 0, "r[1]= cursor 0 column "+strconv.Itoa(col)),
		)
		if realProbe != 0 {
			data = append(data, row(5, "RealAffinity", 1, 0, 0, Null(), 0, ""))
		}
		data = append(data,
			row(5+realProbe, "Eq", 1, int64(outStart), 2, Text("BINARY-8"), p5true,
				"if r[2]==r[1] goto "+strconv.Itoa(outStart)),
			row(6+realProbe, "Ne", 1, int64(nextAt), secondReg, Text("BINARY-8"), p5cmp,
				"if r["+strconv.FormatInt(secondReg, 10)+"]!="+"r[1] goto "+strconv.Itoa(nextAt)+"; end IN expr"),
		)
		data = emitOutputs(data, outStart, outBase)
		data = emitTail(data, nextAt)
		data = append(data, row(lit1At, items[0].op, items[0].p1, 2, items[0].p3, items[0].p4, 0, "r[2]="+items[0].text))
		if same {
			data = append(data, row(lit2At, "Goto", 0, 1, 0, Null(), 0, ""))
		} else {
			data = append(data, row(lit2At, items[1].op, items[1].p1, 3, items[1].p3, items[1].p4, 0, "r[3]="+items[1].text))
			data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
		}
		return data, true
	default:
		if negate {
			// The NOT IN form keeps the ephemeral index and probes it with Found. The register
			// layout is its own: r[1] holds the first-entry flag, r[5] the column, r[6] a
			// scanned key, and the outputs start at r[7].
			retAt := 8 + 3*k
			outBase := int64(7)
			outStart := 21 + 3*k + realProbe
			copyShift := 0
			keyReg := int64(6)
			if copyIN {
				copyShift = 2
				outBase = 8
				outStart = 21 + 3*k + copyShift + realProbe
				keyReg = 7
			}
			nextAt := outStart + ncol + 1 + realOuts
			halt := nextAt + 1
			txAddr := halt + 1
			gotoAddr := txAddr + 1
			recP4 := Text(explainINAffinity(tab.Columns[col].affinity))
			data = append(data,
				row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
				row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
					"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
				row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
				row(3, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
				row(4, "BeginSubrtn", 0, 2, 0, Null(), 0, "r[2]=NULL"),
				row(5, "Once", 0, int64(retAt), 0, Null(), 0, ""),
				row(6, "OpenEphemeral", 1, 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
			)
			for i, it := range items {
				a := 7 + 3*i
				data = append(data, row(a, it.op, it.p1, 3, it.p3, it.p4, 0, "r[3]="+it.text))
				data = append(data, row(a+1, "MakeRecord", 3, 1, 4, recP4, 0, "r[4]=mkrec(r[3])"))
				data = append(data, row(a+2, "IdxInsert", 1, 4, 3, Int(1), 0, "key=r[4]"))
			}
			data = append(data,
				row(7+3*k, "NullRow", 1, 0, 0, Null(), 0, ""),
				row(8+3*k, "Return", 2, 5, 1, Null(), 0, ""),
				row(9+3*k, "Integer", 0, 1, 0, Null(), 0, "r[1]=0"),
				row(10+3*k, "Rewind", 1, int64(12+3*k), 0, Null(), 0, ""),
				row(11+3*k, "Column", 1, 0, 1, Null(), 128, "r[1]=first_entry_in(1)"),
				row(12+3*k, "Column", 0, int64(col), 5, Null(), 0, "r[5]= cursor 0 column "+strconv.Itoa(col)),
			)
			probeAt := 13 + 3*k
			if realProbe != 0 {
				data = append(data, row(probeAt, "RealAffinity", 5, 0, 0, Null(), 0, ""))
				probeAt++
			}
			if copyIN {
				data = append(data,
					row(probeAt, "Copy", 5, 6, 0, Null(), 0, "r[6]=r[5]"),
					row(probeAt+1, "Affinity", 6, 1, 0, Text(explainINAffinity(tab.Columns[col].affinity)), 0, "affinity(r[6])"),
					row(probeAt+2, "IsNull", 6, int64(probeAt+3+copyShift), 0, Null(), 0, "if r[6]==NULL goto "+strconv.Itoa(probeAt+3+copyShift)),
					row(probeAt+1+copyShift, "Found", 1, int64(probeAt+7+copyShift), 6, Int(1), 0, "key=r[6]"),
					row(probeAt+2+copyShift, "NotNull", 1, int64(probeAt+8+copyShift), 0, Null(), 0, "if r[1]!=NULL goto "+strconv.Itoa(probeAt+8+copyShift)),
					row(probeAt+3+copyShift, "Rewind", 1, int64(probeAt+8+copyShift), 0, Null(), 0, ""),
					row(probeAt+4+copyShift, "Column", 1, 0, keyReg, Null(), 0, "r["+strconv.FormatInt(keyReg, 10)+"]= cursor 1 column 0"),
					row(probeAt+5+copyShift, "Ne", 6, int64(probeAt+8+copyShift), keyReg, Text("BINARY-8"), 0,
						"if r["+strconv.FormatInt(keyReg, 10)+"]!=r[6] goto "+strconv.Itoa(probeAt+8+copyShift)),
					row(probeAt+6+copyShift, "Goto", 0, int64(nextAt), 0, Null(), 0, "end IN expr"),
					row(probeAt+7+copyShift, "Goto", 0, int64(nextAt), 0, Null(), 0, ""),
				)
			} else {
				data = append(data,
					row(probeAt, "IsNull", 5, int64(probeAt+3), 0, Null(), 0, "if r[5]==NULL goto "+strconv.Itoa(probeAt+3)),
					row(probeAt+1, "Found", 1, int64(probeAt+7), 5, Int(1), 0, "key=r[5]"),
					row(probeAt+2, "NotNull", 1, int64(probeAt+8), 0, Null(), 0, "if r[1]!=NULL goto "+strconv.Itoa(probeAt+8)),
					row(probeAt+3, "Rewind", 1, int64(probeAt+8), 0, Null(), 0, ""),
					row(probeAt+4, "Column", 1, 0, 6, Null(), 0, "r[6]= cursor 1 column 0"),
					row(probeAt+5, "Ne", 5, int64(probeAt+8), 6, Text("BINARY-8"), 0,
						"if r[6]!=r[5] goto "+strconv.Itoa(probeAt+8)),
					row(probeAt+6, "Goto", 0, int64(nextAt), 0, Null(), 0, "end IN expr"),
					row(probeAt+7, "Goto", 0, int64(nextAt), 0, Null(), 0, ""),
				)
			}
			data = emitOutputs(data, outStart, outBase)
			data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
			data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
			data = append(data, row(txAddr, "Transaction", 0, 0, 4, Text("0"), 1, "usesStmtJournal=0"))
			data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
			return data, true
		}
		outBase := int64(5)
		outStart := 12 + 3*k + realProbe
		if copyIN {
			outBase = 6
			outStart = 14 + 3*k + realProbe
		}
		nextAt := outStart + ncol + 1 + realOuts
		halt := nextAt + 1
		txAddr := halt + 1
		gotoAddr := txAddr + 1
		retAt := 8 + 3*k
		data = append(data,
			row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
			row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
				"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
			row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
			row(3, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
			row(4, "BeginSubrtn", 0, 1, 0, Null(), 0, "r[1]=NULL"),
			row(5, "Once", 0, int64(retAt), 0, Null(), 0, ""),
			row(6, "OpenEphemeral", 1, 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
		)
		recP4 := Text(explainINAffinity(tab.Columns[col].affinity))
		for i, it := range items {
			a := 7 + 3*i
			data = append(data, row(a, it.op, it.p1, 2, it.p3, it.p4, 0, "r[2]="+it.text))
			data = append(data, row(a+1, "MakeRecord", 2, 1, 3, recP4, 0, "r[3]=mkrec(r[2])"))
			data = append(data, row(a+2, "IdxInsert", 1, 3, 2, Int(1), 0, "key=r[3]"))
		}
		data = append(data,
			row(7+3*k, "NullRow", 1, 0, 0, Null(), 0, ""),
			row(8+3*k, "Return", 1, 5, 1, Null(), 0, ""),
			row(9+3*k, "Column", 0, int64(col), 4, Null(), 0, "r[4]= cursor 0 column "+strconv.Itoa(col)),
		)
		probeAt := 10 + 3*k
		if realProbe != 0 {
			data = append(data, row(probeAt, "RealAffinity", 4, 0, 0, Null(), 0, ""))
			probeAt++
		}
		if copyIN {
			data = append(data,
				row(probeAt, "Copy", 4, 5, 0, Null(), 0, "r[5]=r[4]"),
				row(probeAt+1, "Affinity", 5, 1, 0, Text(explainINAffinity(tab.Columns[col].affinity)), 0,
					"affinity(r[5])"),
				row(probeAt+2, "IsNull", 5, int64(nextAt), 0, Null(), 0, "if r[5]==NULL goto "+strconv.Itoa(nextAt)),
				row(probeAt+3, "NotFound", 1, int64(nextAt), 5, Int(1), 0, "key=r[5]; end IN expr"),
			)
		} else {
			data = append(data,
				row(probeAt, "IsNull", 4, int64(nextAt), 0, Null(), 0, "if r[4]==NULL goto "+strconv.Itoa(nextAt)),
				row(probeAt+1, "NotFound", 1, int64(nextAt), 4, Int(1), 0, "key=r[4]; end IN expr"),
			)
		}
		data = emitOutputs(data, outStart, outBase)
		data = emitTail(data, nextAt)
		data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
		return data, true
	}
}

// splitSQLList splits a comma-separated list at top-level commas, leaving quoted text alone.
func splitSQLList(s string) []string {
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			j := i + 1
			for j < len(s) && s[j] != '\'' {
				j++
			}
			i = j
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

// splitSQLAnd splits a conjunction at top-level ANDs, leaving quoted text and parenthesised
// groups alone.
func splitSQLAnd(s string) []string {
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			j := i + 1
			for j < len(s) && s[j] != '\'' {
				j++
			}
			i = j
		case '(':
			depth++
		case ')':
			depth--
		default:
			if depth == 0 && i+5 <= len(s) && strings.EqualFold(s[i:i+5], " AND ") {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 5
				i += 4
			}
		}
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out
}

// splitAndWithBetween joins the upper bound of a BETWEEN to its lower-bound term
// after splitSQLAnd has split on the AND between them. Other ANDs stay split.
func splitAndWithBetween(s string) []string {
	raw := splitSQLAnd(s)
	out := make([]string, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		cur := raw[i]
		upper := strings.ToUpper(cur)
		if strings.Contains(upper, " BETWEEN ") && !strings.Contains(upper, " NOT BETWEEN ") && i+1 < len(raw) {
			cur += " AND " + raw[i+1]
			i++
		}
		out = append(out, cur)
	}
	return out
}

// explainLikeScan builds the instruction list of a plain scan with a LIKE or GLOB predicate:
//
//	0 Init         0 <transaction>
//	1 OpenRead     0 <root> 0 <width>
//	2 Rewind       0 <halt>
//	3 Column       0 <column> 3            r[3]= cursor 0 column <column>
//	4 Function     1 2 1 like(2)/glob(2)  r[1]=func(r[2..3])
//	5 IfNot        1 <next> 1
//	6 Column       0 <column> 4            r[4]= cursor 0 column <column>
//	  ResultRow    4 <ncol>
//	  Next         0 3 0                  1
//	  Halt
//	  Transaction  0 0 1 0                1  usesStmtJournal=0
//	  String8      0 2 0 <pattern>         r[2]='<pattern>'
//	  Goto         0 1
//
// The pattern literal takes r[2], the column r[3], the function result r[1], and the outputs start
// at r[4]. Scope is one LIKE or GLOB on an unindexed non-rowid column with a text pattern, no
// ESCAPE clause and no other predicate.
func (db *DB) explainLikeScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	fn := ""
	op := ""
	negate := false
	at := indexFold(where, " NOT LIKE ")
	if at > 0 {
		fn, op, negate = "like", " NOT LIKE ", true
	} else {
		at = indexFold(where, " NOT GLOB ")
		if at > 0 {
			fn, op, negate = "glob", " NOT GLOB ", true
		} else {
			at = indexFold(where, " LIKE ")
			if at > 0 {
				fn, op = "like", " LIKE "
			} else {
				at = indexFold(where, " GLOB ")
				if at > 0 {
					fn, op = "glob", " GLOB "
				}
			}
		}
	}
	if at <= 0 {
		return nil, false
	}
	colName := strings.TrimSpace(where[:at])
	pat := strings.TrimSpace(where[at+len(op):])
	escape := ""
	if ei := indexFold(pat, " ESCAPE "); ei > 0 {
		escape = strings.TrimSpace(pat[ei+len(" ESCAPE "):])
		pat = strings.TrimSpace(pat[:ei])
		if len(escape) < 2 || escape[0] != '\'' || escape[len(escape)-1] != '\'' ||
			strings.Contains(escape[1:len(escape)-1], "'") {
			return nil, false
		}
	}
	if dot := strings.LastIndex(colName, "."); dot >= 0 {
		colName = colName[dot+1:]
	}
	colName = strings.Trim(colName, `"`+"`"+`[]`)
	if colName == "" || strings.ContainsAny(colName, " ()+*'=") {
		return nil, false
	}
	patLit, ok := parseExplainSimpleLit(pat)
	if !ok {
		return nil, false
	}
	col := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(colName) {
			col = i
			break
		}
	}
	if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	ncol := len(src)
	realOuts := 0
	for _, c := range src {
		if c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
			realOuts++
		}
	}
	realProbe := 0
	if tab.Columns[col].affinity == affReal {
		realProbe = 1
	}
	width := scanWidth(tab, append(append([]int{}, src...), col))
	nextAt := 7 + ncol + realProbe + realOuts
	halt := 8 + ncol + realProbe + realOuts
	txAddr := 9 + ncol + realProbe + realOuts
	litAt := 10 + ncol + realProbe + realOuts
	gotoAddr := 11 + ncol + realProbe + realOuts
	if escape != "" {
		gotoAddr++
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	outBase := int64(4)
	fnP1 := int64(1)
	fnText := fn + "(2)"
	fnComment := "r[1]=func(r[2..3])"
	if escape != "" {
		outBase = 5
		fnP1 = 5
		fnText = fn + "(3)"
		fnComment = "r[1]=func(r[2..4])"
	}
	jump := "IfNot"
	if negate {
		jump = "If"
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
		row(3, "Column", 0, int64(col), 3, Null(), 0,
			"r[3]= cursor 0 column "+strconv.Itoa(col)),
	}
	if realProbe != 0 {
		data = append(data, row(4, "RealAffinity", 3, 0, 0, Null(), 0, ""))
	}
	data = append(data,
		row(4+realProbe, "Function", fnP1, 2, 1, Text(fnText), 0, fnComment),
		row(5+realProbe, jump, 1, int64(nextAt), 1, Null(), 0, ""),
	)
	addr := 6 + realProbe
	for i, c := range src {
		reg := outBase + int64(i)
		if c == tab.RowidAlias {
			data = append(data, row(addr, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			addr++
			continue
		}
		data = append(data, row(addr, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		addr++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(addr, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			addr++
		}
	}
	out := "output=r[" + strconv.FormatInt(outBase, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outBase, 10) + ".." + strconv.FormatInt(outBase+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(addr, "ResultRow", outBase, int64(ncol), 0, Null(), 0, out))
	data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(litAt, patLit.op, patLit.p1, 2, patLit.p3, patLit.p4, 0, "r[2]="+patLit.text))
	if escape != "" {
		data = append(data, row(litAt+1, "String8", 0, 4, 0, Text(escape[1:len(escape)-1]), 0, "r[4]="+escape))
	}
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// groupColFor returns the column index a GROUP BY item names, or -1.
func (db *DB) explainSorterGroupCount(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tail := strings.TrimSpace(rest[fi+len(" FROM "):])
	gi := indexFold(tail, " GROUP BY ")
	if gi < 0 {
		return nil, false
	}
	tblPart := strings.TrimSpace(tail[:gi])
	groupPart, havingExpr, orderPart := splitGroupOrderHaving(strings.TrimSpace(tail[gi+len(" GROUP BY "):]))
	multiOrder := strings.Contains(groupPart, ",") && orderPart != ""
	ordered := false
	orderDesc := false
	if orderPart != "" && !multiOrder {
		if strings.HasSuffix(strings.ToUpper(orderPart), " DESC") {
			orderDesc = true
			orderPart = strings.TrimSpace(orderPart[:len(orderPart)-len(" DESC")])
		}
		if strings.HasSuffix(strings.ToUpper(orderPart), " ASC") {
			orderPart = strings.TrimSpace(orderPart[:len(orderPart)-len(" ASC")])
		}
		if !strings.EqualFold(plainColumnName(orderPart), plainColumnName(groupPart)) {
			return nil, false
		}
		ordered = true
	}
	tableName, ok := groupTableName(tblPart)
	if !ok || tableName == "" {
		return nil, false
	}
	if strings.ContainsAny(groupPart, "\t()") {
		return nil, false
	}
	if !strings.Contains(groupPart, ",") && strings.Contains(groupPart, " ") {
		return nil, false
	}
	tab, err := db.Table(tableName)
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	items := splitSQLList(colPart)
	if len(items) < 2 && !strings.Contains(groupPart, ",") {
		return nil, false
	}
	if strings.Contains(groupPart, ",") {
		names := splitSQLList(groupPart)
		if len(names) < 2 {
			return nil, false
		}
		groupCols := make([]int, len(names))
		for i, name := range names {
			col := groupColFor(tab, name)
			if col < 0 && isRowidPseudo(plainColumnName(name)) {
				if tab.RowidAlias >= 0 {
					col = tab.RowidAlias
				} else {
					col = rowidKeyCol
				}
			}
			if col < 0 && col != rowidKeyCol {
				return nil, false
			}
			groupCols[i] = col
		}
		aggStart := len(items)
		for i := len(items) - 1; i >= 0; i-- {
			if _, ok := parseGroupAggs(items[i:i+1], tab); ok {
				aggStart = i
			} else {
				break
			}
		}
		if aggStart == len(items) {
			return nil, false
		}
		aggItems, ok := parseGroupAggs(items[aggStart:], tab)
		if !ok || len(aggItems) == 0 {
			return nil, false
		}
		var orderDirs []int
		if orderPart != "" {
			orderItems := splitSQLList(orderPart)
			if len(orderItems) != len(names) {
				return nil, false
			}
			orderDirs = make([]int, len(names))
			for i, item := range orderItems {
				item = strings.TrimSpace(item)
				dir := 1
				upper := strings.ToUpper(item)
				if strings.HasSuffix(upper, " DESC") {
					dir = -1
					item = strings.TrimSpace(item[:len(item)-len(" DESC")])
				} else if strings.HasSuffix(upper, " ASC") {
					item = strings.TrimSpace(item[:len(item)-len(" ASC")])
				}
				col := groupColFor(tab, item)
				if col < 0 && isRowidPseudo(plainColumnName(item)) {
					if tab.RowidAlias >= 0 {
						col = tab.RowidAlias
					} else {
						col = rowidKeyCol
					}
				}
				if col != groupCols[i] {
					return nil, false
				}
				orderDirs[i] = dir
			}
			ordered = true
		}
		var outKeys []int
		for _, item := range items[:aggStart] {
			col := groupColFor(tab, item)
			if col < 0 && isRowidPseudo(plainColumnName(item)) {
				if tab.RowidAlias >= 0 {
					col = tab.RowidAlias
				} else {
					col = rowidKeyCol
				}
			}
			if col < 0 && col != rowidKeyCol {
				return nil, false
			}
			at := -1
			for i, gc := range groupCols {
				if gc == col {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			outKeys = append(outKeys, at)
		}
		hasRowidKey := false
		for _, col := range groupCols {
			if (tab.RowidAlias >= 0 && col == tab.RowidAlias) || (tab.RowidAlias < 0 && col == rowidKeyCol) {
				hasRowidKey = true
				break
			}
		}
		if hasRowidKey {
			if len(outKeys) != len(groupCols) {
				return nil, false
			}
			for i := range outKeys {
				if outKeys[i] != i {
					return nil, false
				}
			}
			if ordered && !((tab.RowidAlias >= 0 && groupCols[0] == tab.RowidAlias) ||
				(tab.RowidAlias < 0 && groupCols[0] == rowidKeyCol)) {
				return nil, false
			}
			return db.explainRowidMultiKeyGroupCount(tab, groupCols, aggItems, ordered, orderDirs, havingExpr)
		}
		return db.explainMultiKeyGroupCount(tab, groupCols, outKeys, aggItems, ordered, orderDirs, havingExpr)
	}
	if len(items) > 2 {
		gc := groupColFor(tab, items[0])
		if gc < 0 {
			return nil, false
		}
		return db.explainSorterGroupMulti(items, tab, gc, groupPart, ordered, orderDesc, havingExpr)
	}
	name := plainColumnName(items[0])
	groupCol := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(name) {
			groupCol = i
			break
		}
	}
	if groupCol < 0 || groupCol == tab.RowidAlias || tab.Columns[groupCol].Collate != "" {
		return nil, false
	}
	if foldName(plainColumnName(groupPart)) != foldName(name) {
		return nil, false
	}
	aggItem := strings.TrimSpace(items[1])
	aggFn := ""
	aggCol := -1
	distinct := false
	if strings.ReplaceAll(strings.ToLower(aggItem), " ", "") == "count(*)" {
		aggFn = "count"
	} else {
		open := strings.Index(aggItem, "(")
		if open <= 0 || !strings.HasSuffix(aggItem, ")") {
			return nil, false
		}
		aggFn = strings.ToLower(strings.TrimSpace(aggItem[:open]))
		switch aggFn {
		case "count", "sum", "avg", "total", "min", "max":
		default:
			return nil, false
		}
		arg := strings.TrimSpace(aggItem[open+1 : len(aggItem)-1])
		if len(arg) >= 9 && strings.EqualFold(arg[:9], "DISTINCT ") {
			distinct = true
			arg = strings.TrimSpace(arg[9:])
		}
		if arg == "" || strings.ContainsAny(arg, " ,*()") {
			return nil, false
		}
		argName := plainColumnName(arg)
		if tab.RowidAlias >= 0 && isRowidPseudo(argName) {
			aggCol = tab.RowidAlias
		} else {
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(argName) {
					aggCol = i
					break
				}
			}
		}
		if aggCol == tab.RowidAlias || (tab.RowidAlias < 0 && isRowidPseudo(argName)) {
			return db.explainSorterGroupMulti(items, tab, groupCol, groupPart, ordered, orderDesc, havingExpr)
		}
		if aggCol < 0 {
			return nil, false
		}
	}
	extraRec := 0
	if aggCol >= 0 && aggCol != groupCol {
		extraRec = 1
	}
	recordCols := 1 + extraRec
	recordBase := 8 + recordCols
	recordReg := recordBase + recordCols
	pseudoReg := recordReg
	if recordCols == 1 {
		pseudoReg = recordBase
	}
	aggInputReg := recordReg + extraRec
	accumReg := 8 + extraRec
	collShift := 0
	if aggFn == "min" || aggFn == "max" {
		collShift = 1
	}
	sorterCur, pseudoCur := int64(1), int64(2)
	if distinct {
		sorterCur, pseudoCur = 2, 3
	}
	outBase := 11 + 3*extraRec + collShift
	if distinct {
		outBase++
	}
	width := scanWidth(tab, func() []int {
		cols := []int{groupCol}
		if aggCol >= 0 {
			cols = append(cols, aggCol)
		}
		return cols
	}())
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	groupKey := Text("k(1,B)")
	if orderDesc {
		groupKey = Text("k(1,-B)")
	}
	data := [][]Value{
		row(0, "Init", 0, 0, 0, Null(), 0, ""),
		row(1, "SorterOpen", sorterCur, int64(recordCols), 0, groupKey, 0, ""),
		row(2, "Integer", 0, 2, 0, Null(), 0, "r[2]=0; clear abort flag"),
		row(3, "Null", 0, 5, 5, Null(), 0, "r[5..5]=NULL"),
		row(4, "Gosub", 4, 0, 0, Null(), 0, ""),
		row(5, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(6, "Rewind", 0, 0, 0, Null(), 0, ""),
	}
	for i := 0; i < recordCols; i++ {
		col := groupCol
		if i == 1 {
			col = aggCol
		}
		data = append(data, row(7+i, "Column", 0, int64(col), int64(recordBase+i), Null(), 0,
			"r["+strconv.Itoa(recordBase+i)+"]= cursor 0 column "+strconv.Itoa(col)))
	}
	data = append(data,
		row(7+recordCols, "MakeRecord", int64(recordBase), int64(recordCols), int64(recordReg), Null(), 0,
			"r["+strconv.Itoa(recordReg)+"]=mkrec("+compoundRange(recordBase, recordCols)+")"),
		row(8+recordCols, "SorterInsert", sorterCur, int64(recordReg), 0, Null(), 0,
			"key=r["+strconv.Itoa(recordReg)+"]"),
		row(9+recordCols, "Next", 0, 7, 0, Null(), 1, ""),
		row(10+recordCols, "OpenPseudo", pseudoCur, int64(pseudoReg), int64(recordCols), Null(), 0,
			strconv.Itoa(recordCols)+" columns in r["+strconv.Itoa(pseudoReg)+"]"),
		row(11+recordCols, "SorterSort", sorterCur, 0, 0, Null(), 0, "GROUP BY sort"),
		row(12+recordCols, "SorterData", sorterCur, int64(pseudoReg), pseudoCur, Null(), 0,
			"r["+strconv.Itoa(pseudoReg)+"]=data"),
		row(13+recordCols, "Column", pseudoCur, 0, 6, Null(), 0, "r[6]= cursor "+strconv.FormatInt(pseudoCur, 10)+" column 0"),
		row(14+recordCols, "Compare", 5, 6, 1, groupKey, 0, "r[5] <-> r[6]"),
	)
	idxJump := 15 + recordCols
	idxGosubOut := 16 + recordCols
	idxIfPosAbort := 18 + recordCols
	idxGosubReset := 19 + recordCols
	data = append(data,
		row(idxJump, "Jump", int64(idxGosubOut), 0, int64(idxGosubOut), Null(), 0, ""),
		row(idxGosubOut, "Gosub", 3, 0, 0, Null(), 0, "output one row of 1"),
		row(idxGosubOut+1, "Move", 6, 5, 1, Null(), 0, "r[5]=r[6]"),
		row(idxIfPosAbort, "IfPos", 2, 0, 0, Null(), 0, ""),
		row(idxGosubReset, "Gosub", 4, 0, 0, Null(), 0, "reset accumulator 1"),
	)
	addr := idxGosubReset + 1
	aggStartAddr := addr
	aggP4 := Text(aggFn + "(1)")
	aggP5 := int64(1)
	aggP2 := int64(aggInputReg)
	aggComment := "accum=r[" + strconv.Itoa(accumReg) + "] step(r[" + strconv.Itoa(aggInputReg) + "])"
	if aggCol < 0 {
		aggP4 = Text("count(0)")
		aggP5 = 0
		aggP2 = 0
		aggComment = "accum=r[8] step(r[0])"
	}
	if distinct {
		data = append(data, row(addr, "Column", pseudoCur, int64(extraRec), int64(aggInputReg), Null(), 0,
			"r["+strconv.Itoa(aggInputReg)+"]="+tab.Name+"."+tab.Columns[aggCol].Name))
		data = append(data,
			row(addr+1, "Found", 1, int64(addr+5+collShift), int64(aggInputReg), Int(1), 0,
				"key=r["+strconv.Itoa(aggInputReg)+"]"),
			row(addr+2, "MakeRecord", int64(aggInputReg), 1, int64(aggInputReg+1), Null(), 0,
				"r["+strconv.Itoa(aggInputReg+1)+"]=mkrec(r["+strconv.Itoa(aggInputReg)+"])"),
			row(addr+3, "IdxInsert", 1, int64(aggInputReg+1), int64(aggInputReg), Int(1), 16,
				"key=r["+strconv.Itoa(aggInputReg+1)+"]"),
		)
		addr += 4
		if aggFn == "min" || aggFn == "max" {
			collP1 := int64(aggInputReg + 1)
			if distinct {
				collP1++
			}
			data = append(data, row(addr, "CollSeq", collP1, 0, 0, Text("BINARY-8"), 0, ""))
			addr++
		}
		data = append(data, row(addr, "AggStep", 0, int64(aggInputReg), int64(accumReg), aggP4, 1,
			"accum=r["+strconv.Itoa(accumReg)+"] step(r["+strconv.Itoa(aggInputReg)+"])"))
		addr++
		ifP1 := int64(1)
		if aggFn == "min" || aggFn == "max" {
			ifP1 = int64(aggInputReg + 1)
			if distinct {
				ifP1++
			}
		}
		data = append(data,
			row(addr, "If", ifP1, int64(addr+2), 0, Null(), 0, ""),
			row(addr+1, "Column", pseudoCur, 0, 7, Null(), 0,
				"r[7]="+tab.Name+"."+tab.Columns[groupCol].Name),
			row(addr+2, "Integer", 1, 1, 0, Null(), 0, "r[1]=1; indicate data in accumulator 1"),
		)
		addr += 3
	} else {
		if aggCol >= 0 {
			data = append(data, row(addr, "Column", pseudoCur, int64(extraRec), int64(aggInputReg), Null(), 0,
				"r["+strconv.Itoa(aggInputReg)+"]="+tab.Name+"."+tab.Columns[aggCol].Name))
			addr++
		}
		if aggFn == "min" || aggFn == "max" {
			data = append(data, row(addr, "CollSeq", int64(aggInputReg+1), 0, 0, Text("BINARY-8"), 0, ""))
			addr++
		}
		if aggCol < 0 {
			data = append(data, row(addr, "AggStep", 0, aggP2, int64(accumReg), aggP4, aggP5, aggComment))
		} else {
			data = append(data, row(addr, "AggStep", 0, aggP2, int64(accumReg), aggP4, aggP5, aggComment))
		}
		addr++
		ifP1 := int64(1)
		if aggFn == "min" || aggFn == "max" {
			ifP1 = int64(aggInputReg + 1)
		}
		data = append(data,
			row(addr, "If", ifP1, int64(addr+2), 0, Null(), 0, ""),
			row(addr+1, "Column", pseudoCur, 0, 7, Null(), 0,
				"r[7]="+tab.Name+"."+tab.Columns[groupCol].Name),
			row(addr+2, "Integer", 1, 1, 0, Null(), 0, "r[1]=1; indicate data in accumulator 1"),
		)
		addr += 3
	}
	idxGosubFinal := addr + 1
	idxGotoFinal := addr + 2
	data = append(data,
		row(addr, "SorterNext", sorterCur, int64(12+recordCols), 0, Null(), 0, ""),
		row(idxGosubFinal, "Gosub", 3, 0, 0, Null(), 0, "output final row of 1"),
		row(idxGotoFinal, "Goto", 0, 0, 0, Null(), 0, ""),
		row(addr+3, "Integer", 1, 2, 0, Null(), 0, "r[2]=1; set abort flag"),
		row(addr+4, "Return", 3, 0, 0, Null(), 0, ""),
	)
	addr += 5
	idxIfPosEntry := addr
	data = append(data,
		row(addr, "IfPos", 1, 0, 0, Null(), 0,
			"if r[1]>0 then r[1]-=0, goto "+strconv.Itoa(addr+2)+"; Groupby result generator entry point 1"),
		row(addr+1, "Return", 3, 0, 0, Null(), 0, ""),
	)
	aggFinal := addr + 2
	aggFinalP2 := int64(0)
	if aggCol >= 0 {
		aggFinalP2 = 1
	}
	data = append(data, row(aggFinal, "AggFinal", int64(accumReg), aggFinalP2, 0, aggP4, 0,
		"accum=r["+strconv.Itoa(accumReg)+"] N="+strconv.FormatInt(aggFinalP2, 10)))
	addr = aggFinal + 1
	if extraRec == 0 {
		data = append(data, row(addr, "Copy", 7, int64(outBase), 1, Null(), 0,
			"r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+1)+"]=r[7.."+strconv.Itoa(accumReg)+"]"))
		addr++
	} else {
		data = append(data,
			row(addr, "Copy", 7, int64(outBase), 0, Null(), 0, "r["+strconv.Itoa(outBase)+"]=r[7]"),
			row(addr+1, "Copy", int64(accumReg), int64(outBase+1), 0, Null(), 0,
				"r["+strconv.Itoa(outBase+1)+"]=r["+strconv.Itoa(accumReg)+"]"),
		)
		addr += 2
	}
	data = append(data,
		row(addr, "ResultRow", int64(outBase), 2, 0, Null(), 0,
			"output=r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+1)+"]"),
		row(addr+1, "Return", 3, 0, 0, Null(), 0, "end groupby result generator 1"),
		row(addr+2, "Null", 0, 7, int64(accumReg), Null(), 0,
			"r[7.."+strconv.Itoa(accumReg)+"]=NULL"),
	)
	idxNullReset := addr + 2
	addr += 3
	if distinct {
		data = append(data, row(addr, "OpenEphemeral", 1, 0, 0, Text("k(1,B)"), 0, "nColumn=0"))
		addr++
	}
	data = append(data,
		row(addr, "Integer", 0, 1, 0, Null(), 0, "r[1]=0; indicate accumulator 1 empty"),
		row(addr+1, "Return", 4, 0, 0, Null(), 0, ""),
		row(addr+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(addr+3, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"),
		row(addr+4, "Null", 0, 5, 5, Null(), 0, "r[5..5]=NULL"),
		row(addr+5, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	halt := addr + 2
	txAddr := addr + 3
	// Patch the addresses that point forward.
	data[0][3] = Int(int64(txAddr))
	data[0][7] = Text("Start at " + strconv.Itoa(txAddr))
	data[4][3] = Int(int64(idxNullReset))
	data[6][3] = Int(int64(10 + recordCols))
	data[11+recordCols][3] = Int(int64(halt))
	data[idxJump][2] = Int(int64(idxGosubOut))
	data[idxJump][3] = Int(int64(aggStartAddr))
	data[idxJump][4] = Int(int64(idxGosubOut))
	data[idxGosubOut][3] = Int(int64(idxIfPosEntry))
	data[idxIfPosAbort][3] = Int(int64(halt))
	data[idxIfPosAbort][7] = Text("if r[2]>0 then r[2]-=0, goto " + strconv.Itoa(halt) + "; check abort flag")
	data[idxGosubReset][3] = Int(int64(idxNullReset))
	data[idxGosubFinal][3] = Int(int64(idxIfPosEntry))
	data[idxGotoFinal][3] = Int(int64(halt))
	data[idxIfPosEntry][3] = Int(int64(aggFinal))
	if ordered {
		data = shiftSorterGroupOrder(data, distinct, 1, func() int64 {
			if distinct {
				return 3
			}
			return 2
		}())
	}
	if havingExpr != "" {
		if distinct {
			return nil, false
		}
		spec, ok := parseHaving(havingExpr, items[1], tab)
		if !ok {
			return nil, false
		}
		return applyHaving(data, spec)
	}
	return data, true
}

// shiftSorterGroupOrder adds the Noop the library puts in front of a sorted GROUP BY when
// ORDER BY matches the grouping key. The sorter cursor moves from 1 to 2, the pseudo cursor from
// 2 to 3, and every address after Init moves by one.
func shiftSorterGroupOrder(data [][]Value, distinct bool, aggs int, pseudoCur int64) [][]Value {
	out := make([][]Value, 0, len(data)+1)
	bump := func(s string) string {
		re := regexp.MustCompile(`goto ([0-9]+)`)
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			var n int
			fmt.Sscanf(m, "goto %d", &n)
			return "goto " + strconv.Itoa(n+1)
		})
		re = regexp.MustCompile(`Start at ([0-9]+)`)
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			var n int
			fmt.Sscanf(m, "Start at %d", &n)
			return "Start at " + strconv.Itoa(n+1)
		})
		s = strings.ReplaceAll(s, "cursor "+strconv.FormatInt(pseudoCur, 10),
			"cursor "+strconv.FormatInt(pseudoCur+1, 10))
		return s
	}
	for i, r := range data {
		if len(r) < 8 {
			out = append(out, r)
			continue
		}
		nr := make([]Value, len(r))
		copy(nr, r)
		if i > 0 {
			nr[0] = Int(nr[0].Int + 1)
		}
		op := nr[1].Text(EncUTF8)
		switch op {
		case "Init", "Rewind", "Gosub", "IfPos", "Next", "If":
			nr[3] = Int(nr[3].Int + 1)
		case "Goto":
			if nr[3].Int > 1 {
				nr[3] = Int(nr[3].Int + 1)
			}
		case "Jump":
			nr[2] = Int(nr[2].Int + 1)
			nr[3] = Int(nr[3].Int + 1)
			nr[4] = Int(nr[4].Int + 1)
		case "SorterOpen", "SorterInsert":
			nr[2] = Int(nr[2].Int + 1)
		case "SorterNext":
			nr[2] = Int(nr[2].Int + 1)
			nr[3] = Int(nr[3].Int + 1)
		case "SorterSort":
			nr[2] = Int(nr[2].Int + 1)
			nr[3] = Int(nr[3].Int + 1)
		case "OpenPseudo":
			nr[2] = Int(nr[2].Int + 1)
		case "SorterData":
			nr[2] = Int(nr[2].Int + 1)
			nr[4] = Int(nr[4].Int + 1)
		case "Column":
			if nr[2].Int == pseudoCur {
				nr[2] = Int(pseudoCur + 1)
			}
		case "Found":
			nr[2] = Int(nr[2].Int + 1)
			nr[3] = Int(nr[3].Int + 1)
		case "IdxInsert", "OpenEphemeral":
			nr[2] = Int(nr[2].Int + 1)
		}
		nr[7] = Text(bump(nr[7].Text(EncUTF8)))
		out = append(out, nr)
	}
	noop := []Value{Int(1), Text("Noop"), Int(1), Int(int64(aggs + 3)), Int(0), Null(), Int(0), Text("")}
	return append(out[:1], append([][]Value{noop}, out[1:]...)...)
}

// plainColumnName returns the column part of a possibly table-qualified name,
// with identifier quotes removed.
func plainColumnName(s string) string {
	s = strings.TrimSpace(s)
	quote := byte(0)
	lastDot := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if (quote == '[' && c == ']') || (quote != '[' && c == quote) {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '`', '[':
			quote = c
		case '.':
			lastDot = i
		}
	}
	if lastDot >= 0 {
		s = strings.TrimSpace(s[lastDot+1:])
	}
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '`' && s[len(s)-1] == '`') ||
			(s[0] == '[' && s[len(s)-1] == ']') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func isRowidPseudo(name string) bool {
	switch foldName(name) {
	case "rowid", "_rowid_", "oid":
		return true
	}
	return false
}

// groupTableName extracts the table name from a GROUP BY FROM clause, accepting
// an optional alias: t, t x or t AS x.
func splitGroupOrderHaving(s string) (group, having, order string) {
	if oi := indexFold(s, " ORDER BY "); oi >= 0 {
		order = strings.TrimSpace(s[oi+len(" ORDER BY "):])
		s = strings.TrimSpace(s[:oi])
	}
	if hi := indexFold(s, " HAVING "); hi >= 0 {
		having = strings.TrimSpace(s[hi+len(" HAVING "):])
		s = strings.TrimSpace(s[:hi])
	}
	return strings.TrimSpace(s), having, order
}

func groupTableName(s string) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(s))
	if len(fields) == 1 {
		return strings.Trim(fields[0], `"`+"`"+`[]`), true
	}
	if len(fields) == 2 {
		return strings.Trim(fields[0], `"`+"`"+`[]`), true
	}
	if len(fields) == 3 && strings.EqualFold(fields[1], "AS") {
		return strings.Trim(fields[0], `"`+"`"+`[]`), true
	}
	return "", false
}

func groupColFor(tab *Table, item string) int {
	name := plainColumnName(item)
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(name) {
			return i
		}
	}
	return -1
}

type groupAgg struct {
	fn       string
	col      int
	distinct bool
}

// rowidAggCol marks an aggregate argument that is a rowid pseudonym on a table
// without an INTEGER PRIMARY KEY alias. count(*) uses col -1.
const rowidAggCol = -2

// rowidKeyCol marks a rowid pseudonym used as a grouping key on a table without
// an INTEGER PRIMARY KEY alias.
const rowidKeyCol = -3

// parseGroupAggs parses the aggregate items of a grouped projection. count(*) has col -1.
func parseGroupAggs(items []string, tab *Table) ([]groupAgg, bool) {
	var aggs []groupAgg
	for _, item := range items {
		item = strings.TrimSpace(item)
		if strings.ReplaceAll(strings.ToLower(item), " ", "") == "count(*)" {
			aggs = append(aggs, groupAgg{fn: "count", col: -1})
			continue
		}
		open := strings.Index(item, "(")
		if open <= 0 || !strings.HasSuffix(item, ")") {
			return nil, false
		}
		fn := strings.ToLower(strings.TrimSpace(item[:open]))
		switch fn {
		case "count", "sum", "avg", "total", "min", "max":
		default:
			return nil, false
		}
		arg := strings.TrimSpace(item[open+1 : len(item)-1])
		distinct := false
		if len(arg) >= 9 && strings.EqualFold(arg[:9], "DISTINCT ") {
			distinct = true
			arg = strings.TrimSpace(arg[9:])
		}
		if arg == "" || strings.ContainsAny(arg, " ,*()") {
			return nil, false
		}
		argName := plainColumnName(arg)
		col := -1
		if isRowidPseudo(argName) {
			if tab.RowidAlias >= 0 {
				col = tab.RowidAlias
			} else {
				col = rowidAggCol
			}
		} else {
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(argName) {
					col = i
					break
				}
			}
		}
		if col < 0 && col != rowidAggCol {
			return nil, false
		}
		aggs = append(aggs, groupAgg{fn: fn, col: col, distinct: distinct})
	}
	return aggs, true
}

// havingSpec is the comparison a HAVING clause applies to the single aggregate.
type havingSpec struct {
	opcode  string
	comment string
	value   int64
	accum   int64
	litReg  int64
}

func parseHavingExpr(s string, tab *Table) (groupAgg, havingSpec, bool) {
	ops := []struct{ sql, opcode, comment string }{
		{">=", "Lt", "<"}, {"<=", "Gt", ">"}, {"<>", "Eq", "=="}, {"!=", "Eq", "=="},
		{"=", "Ne", "!="}, {">", "Le", "<="}, {"<", "Ge", ">="},
	}
	at := -1
	var op, opcode, comment string
	for i := 0; i < len(s) && at < 0; i++ {
		for _, cand := range ops {
			if strings.HasPrefix(s[i:], cand.sql) {
				at, op, opcode, comment = i, cand.sql, cand.opcode, cand.comment
				break
			}
		}
	}
	if at < 0 {
		return groupAgg{}, havingSpec{}, false
	}
	left := strings.TrimSpace(s[:at])
	right := strings.TrimSpace(s[at+len(op):])
	if left == "" || right == "" {
		return groupAgg{}, havingSpec{}, false
	}
	v, err := strconv.ParseInt(right, 10, 64)
	if err != nil {
		return groupAgg{}, havingSpec{}, false
	}
	lhs, ok := parseGroupAggs([]string{left}, tab)
	if !ok || len(lhs) != 1 {
		return groupAgg{}, havingSpec{}, false
	}
	return lhs[0], havingSpec{opcode: opcode, comment: comment, value: v, accum: -1, litReg: -1}, true
}

func parseHaving(s string, aggItem string, tab *Table) (havingSpec, bool) {
	lhs, spec, ok := parseHavingExpr(s, tab)
	if !ok {
		return havingSpec{}, false
	}
	rhs, ok := parseGroupAggs([]string{aggItem}, tab)
	if !ok || len(rhs) != 1 || lhs != rhs[0] {
		return havingSpec{}, false
	}
	return spec, true
}

var addrOperands = map[string][]int{
	"Init": {3}, "Gosub": {3}, "Rewind": {3}, "Next": {3}, "SorterNext": {3},
	"SorterSort": {3}, "IfPos": {3}, "If": {3}, "Goto": {3}, "Jump": {2, 3, 4},
	"Found": {3}, "SeekRowid": {3}, "SeekGE": {3}, "SeekGT": {3}, "SeekLE": {3},
	"SeekLT": {3}, "IsNull": {3}, "NotNull": {3}, "Once": {3},
	"Eq": {3}, "Ne": {3}, "Lt": {3}, "Le": {3}, "Gt": {3}, "Ge": {3},
}

// insertRows inserts instructions after the old row index named by each key. It returns the
// new rows and the old-to-new row index map.
func insertRows(rows [][]Value, inserts map[int][][]Value) ([][]Value, map[int]int) {
	oldToNew := map[int]int{}
	out := make([][]Value, 0, len(rows)+len(inserts))
	for i, r := range rows {
		oldToNew[i] = len(out)
		out = append(out, r)
		out = append(out, inserts[i]...)
	}
	return out, oldToNew
}

func remapExplainComment(s string, oldToNew map[int]int) string {
	remap := func(prefix string) string {
		re := regexp.MustCompile(prefix + `([0-9]+)`)
		return re.ReplaceAllStringFunc(s, func(m string) string {
			var n int
			fmt.Sscanf(m, prefix+"%d", &n)
			if nn, ok := oldToNew[n]; ok {
				return prefix + strconv.Itoa(nn)
			}
			return m
		})
	}
	s = remap("goto ")
	s = remap("Start at ")
	return s
}

// applyHaving adds the result-generator comparison and literal of a single-aggregate HAVING
// clause to an already emitted grouped query.
func applyHaving(rows [][]Value, spec havingSpec) ([][]Value, bool) {
	firstAggFinal, aggFinal, resultRow := -1, -1, -1
	for i, r := range rows {
		if len(r) < 8 {
			continue
		}
		switch r[1].Text(EncUTF8) {
		case "AggFinal":
			if firstAggFinal < 0 {
				firstAggFinal = i
			}
			aggFinal = i
		case "ResultRow":
			if resultRow < 0 {
				resultRow = i
			}
		}
	}
	if firstAggFinal < 0 || aggFinal < 0 || resultRow < aggFinal {
		return nil, false
	}
	entryTarget := -1
	if firstAggFinal > 0 && rows[firstAggFinal-1][1].Text(EncUTF8) == "Return" {
		// A grouped result generator skips back to its entry Return.
		entryTarget = firstAggFinal - 1
	} else {
		// A non-grouped aggregate skips forward past ResultRow.
		entryTarget = resultRow + 1
	}
	if entryTarget < 0 || entryTarget >= len(rows) {
		return nil, false
	}
	accum := spec.accum
	if accum < 0 {
		accum = rows[aggFinal][2].Int
	}
	outBase := rows[resultRow][2].Int
	litReg := outBase
	if accum+2 > litReg {
		litReg = accum + 2
	}
	// C caches literal registers. Reuse one with the same value, otherwise allocate
	// after the existing literals and at or above outBase.
	maxLitReg := int64(-1)
	reuse := false
	for _, r := range rows {
		if len(r) < 8 {
			continue
		}
		op := r[1].Text(EncUTF8)
		if op != "Integer" && op != "String8" {
			continue
		}
		comment := r[7].Text(EncUTF8)
		if strings.Contains(comment, ";") || !strings.HasPrefix(comment, "r[") {
			continue
		}
		if r[3].Int > maxLitReg {
			maxLitReg = r[3].Int
		}
		if op == "Integer" && r[2].Int == spec.value && r[3].Int >= 0 {
			litReg = r[3].Int
			reuse = true
		}
	}
	if !reuse && maxLitReg+1 > litReg {
		litReg = maxLitReg + 1
	}
	if !reuse && spec.litReg >= 0 {
		litReg = spec.litReg
	}
	newOutBase := outBase
	if litReg+1 > newOutBase {
		newOutBase = litReg + 1
	}
	delta := newOutBase - outBase
	for i := aggFinal + 1; i < resultRow; i++ {
		if rows[i][1].Text(EncUTF8) != "Copy" {
			continue
		}
		dst := rows[i][3].Int + delta
		src := rows[i][2].Int
		n := rows[i][4].Int
		rows[i][3] = Int(dst)
		if n == 0 {
			rows[i][7] = Text("r[" + strconv.FormatInt(dst, 10) + "]=r[" + strconv.FormatInt(src, 10) + "]")
		} else {
			rows[i][7] = Text("r[" + strconv.FormatInt(dst, 10) + ".." + strconv.FormatInt(dst+n, 10) +
				"]=r[" + strconv.FormatInt(src, 10) + ".." + strconv.FormatInt(src+n, 10) + "]")
		}
	}
	rows[resultRow][2] = Int(newOutBase)
	nOut := rows[resultRow][3].Int
	if nOut == 1 {
		rows[resultRow][7] = Text("output=r[" + strconv.FormatInt(newOutBase, 10) + "]")
	} else {
		rows[resultRow][7] = Text("output=r[" + strconv.FormatInt(newOutBase, 10) + ".." +
			strconv.FormatInt(newOutBase+nOut-1, 10) + "]")
	}
	// The literal goes just before the final Goto, after any predicate literals.
	if len(rows) < 2 || rows[len(rows)-1][1].Text(EncUTF8) != "Goto" {
		return nil, false
	}
	litAt := len(rows) - 2
	inserts := map[int][][]Value{
		aggFinal: {{
			Int(0), Text(spec.opcode), Int(litReg), Int(0), Int(accum), Null(), Int(80), Text(""),
		}},
	}
	if !reuse {
		inserts[litAt] = [][]Value{{
			Int(0), Text("Integer"), Int(spec.value), Int(litReg), Int(0), Null(), Int(0),
			Text("r[" + strconv.FormatInt(litReg, 10) + "]=" + strconv.FormatInt(spec.value, 10)),
		}}
	}
	out, oldToNew := insertRows(rows, inserts)
	// Remap the original rows' address operands and comments.
	for oldIdx, r := range rows {
		newIdx := oldToNew[oldIdx]
		op := r[1].Text(EncUTF8)
		for _, pos := range addrOperands[op] {
			if target, ok := oldToNew[int(out[newIdx][pos].Int)]; ok {
				out[newIdx][pos] = Int(int64(target))
			}
		}
		out[newIdx][0] = Int(int64(newIdx))
		out[newIdx][7] = Text(remapExplainComment(out[newIdx][7].Text(EncUTF8), oldToNew))
	}
	// The inserted comparison jumps over the result row to the Return.
	cmpIdx := oldToNew[aggFinal] + 1
	target := oldToNew[entryTarget]
	out[cmpIdx][3] = Int(int64(target))
	out[cmpIdx][7] = Text("if r[" + strconv.FormatInt(accum, 10) + "]" + spec.comment +
		"r[" + strconv.FormatInt(litReg, 10) + "] goto " + strconv.Itoa(target))
	// The inserted literal has no address operands; update its address.
	if !reuse {
		litIdx := oldToNew[litAt] + 1
		out[litIdx][0] = Int(int64(litIdx))
	}
	out[cmpIdx][0] = Int(int64(cmpIdx))
	return out, true
}

// explainRowidMultiKeyGroupCount builds the direct rowid-group program used when the
// first GROUP BY key is the table's rowid alias.
func (db *DB) explainRowidMultiKeyGroupCount(tab *Table, groupCols []int, aggs []groupAgg, ordered bool, orderDirs []int, havingExpr string) ([][]Value, bool) {
	nkeys := len(groupCols)
	origN := len(aggs)
	if nkeys < 2 || origN == 0 {
		return nil, false
	}
	isRowidKey := func(col int) bool {
		return (tab.RowidAlias >= 0 && col == tab.RowidAlias) || (tab.RowidAlias < 0 && col == rowidKeyCol)
	}
	hasRowidKey := false
	for _, col := range groupCols {
		if isRowidKey(col) {
			hasRowidKey = true
			break
		}
	}
	if !hasRowidKey {
		return nil, false
	}
	// C evaluates each distinct aggregate expression once.
	var unique []groupAgg
	mapping := make([]int, origN)
	index := map[string]int{}
	for i, a := range aggs {
		key := a.fn + ":" + strconv.Itoa(a.col) + ":" + strconv.FormatBool(a.distinct)
		if at, ok := index[key]; ok {
			mapping[i] = at
			continue
		}
		index[key] = len(unique)
		unique = append(unique, a)
		mapping[i] = len(unique) - 1
	}
	aggs = unique
	nAgg := len(aggs)
	rowidDistinct := origN == 1 && aggs[0].distinct
	if rowidDistinct {
		aggs[0].distinct = false
	}
	distinctCount := 0
	for _, a := range aggs {
		if a.distinct {
			distinctCount++
		}
	}
	distinct := distinctCount > 0
	keyOutBase := 2*nkeys + 5
	keyLoadBase := nkeys + 5
	nonKeyCols := map[int]bool{}
	for _, a := range aggs {
		if a.col < 0 {
			continue
		}
		inKeys := false
		for _, col := range groupCols {
			if col == a.col {
				inKeys = true
				break
			}
		}
		if !inKeys {
			nonKeyCols[a.col] = true
		}
	}
	accumBase := keyOutBase + nkeys + len(nonKeyCols)
	inputReg := accumBase + nAgg
	hasInput := false
	anyColl := false
	steps := 0
	for _, a := range aggs {
		if a.col >= 0 || a.col == rowidAggCol {
			hasInput = true
			steps += 2
		} else {
			steps++
		}
		if a.fn == "min" || a.fn == "max" {
			anyColl = true
			steps++
		}
		if a.distinct {
			steps += 3
		}
	}
	outBase := accumBase + 1
	if hasInput {
		outBase = inputReg + 1
		if anyColl {
			outBase++
		}
	}
	if distinct {
		outBase++
	}
	type run struct{ start, length, pos int }
	var runs []run
	for i := 0; i < origN; {
		first := mapping[i]
		j := i
		for j+1 < origN && mapping[j+1] == mapping[j]+1 {
			j++
		}
		runs = append(runs, run{start: first, length: j - i + 1, pos: i})
		i = j + 1
	}
	compareAt := 7 + nkeys
	jumpAt := compareAt + 1
	gosubAt := compareAt + 2
	moveAt := compareAt + 3
	ifPosAt := compareAt + 4
	resetGosubAt := compareAt + 5
	aggInputAt := compareAt + 6
	aggSeqEnd := aggInputAt + steps
	ifAt := aggSeqEnd
	keyOutAt := ifAt + 1
	integerAt := keyOutAt + nkeys
	nextAt := integerAt + 1
	gosubFinalAt := nextAt + 1
	gotoFinalAt := nextAt + 2
	abortAt := nextAt + 3
	returnAt := nextAt + 4
	ifPosEntryAt := nextAt + 5
	entryReturnAt := nextAt + 6
	aggFinalAt := nextAt + 7
	copyAt := aggFinalAt + nAgg
	contiguous := accumBase == keyOutBase+nkeys
	copyCount := len(runs)
	if contiguous && len(runs) > 0 && runs[0].start == 0 && runs[0].pos == 0 {
		copyCount = len(runs)
	} else {
		copyCount++
	}
	resultRowAt := copyAt + copyCount
	resultReturnAt := resultRowAt + 1
	resetNullAt := resultReturnAt + 1
	resetExtra := distinctCount
	if rowidDistinct {
		resetExtra = 1
	}
	resetIntAt := resetNullAt + resetExtra + 1
	resetReturnAt := resetIntAt + 1
	haltAt := resetReturnAt + 1
	txAt := haltAt + 1
	tailNullAt := txAt + 1
	gotoAt := tailNullAt + 1
	keyDesc := "k(" + strconv.Itoa(nkeys)
	for i := 0; i < nkeys; i++ {
		if i < len(orderDirs) && orderDirs[i] < 0 {
			keyDesc += ",-B"
		} else {
			keyDesc += ",B"
		}
	}
	keyDesc += ")"
	scanOp, nextOp := "Rewind", "Next"
	if ordered && len(orderDirs) > 0 && orderDirs[0] < 0 {
		scanOp, nextOp = "Last", "Prev"
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	widthCols := make([]int, 0, len(groupCols)+len(aggs))
	for _, col := range groupCols {
		if col >= 0 {
			widthCols = append(widthCols, col)
		}
	}
	for _, a := range aggs {
		if a.col >= 0 {
			widthCols = append(widthCols, a.col)
		}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAt), 0, Null(), 0, "Start at "+strconv.Itoa(txAt)),
		row(1, "Noop", int64(1+distinctCount)+boolInt(rowidDistinct), int64(nkeys+len(nonKeyCols)), 0, Null(), 0, ""),
		row(2, "Integer", 0, 2, 0, Null(), 0, "r[2]=0; clear abort flag"),
		row(3, "Null", 0, 5, int64(4+nkeys), Null(), 0, "r[5.."+strconv.Itoa(4+nkeys)+"]=NULL"),
		row(4, "Gosub", 4, int64(resetNullAt), 0, Null(), 0, ""),
		row(5, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(scanWidth(tab, widthCols))), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(6, scanOp, 0, int64(nextAt+1), 0, Null(), 0, ""),
	}
	for i, col := range groupCols {
		if isRowidKey(col) {
			data = append(data, row(7+i, "Rowid", 0, int64(keyLoadBase+i), 0, Null(), 0,
				"r["+strconv.Itoa(keyLoadBase+i)+"]="+tab.Name+".rowid"))
			continue
		}
		data = append(data, row(7+i, "Column", 0, int64(col), int64(keyLoadBase+i), Null(), 0,
			"r["+strconv.Itoa(keyLoadBase+i)+"]= cursor 0 column "+strconv.Itoa(col)))
	}
	data = append(data,
		row(compareAt, "Compare", 5, int64(keyLoadBase), int64(nkeys), Text(keyDesc), 0,
			"r[5.."+strconv.Itoa(4+nkeys)+"] <-> r["+strconv.Itoa(keyLoadBase)+".."+strconv.Itoa(keyLoadBase+nkeys-1)+"]"),
		row(jumpAt, "Jump", int64(gosubAt), int64(aggInputAt), int64(gosubAt), Null(), 0, ""),
		row(gosubAt, "Gosub", 3, int64(ifPosEntryAt), 0, Null(), 0, "output one row of 1"),
		row(moveAt, "Move", int64(keyLoadBase), 5, int64(nkeys), Null(), 0,
			"r[5.."+strconv.Itoa(4+nkeys)+"]=r["+strconv.Itoa(keyLoadBase)+".."+strconv.Itoa(keyLoadBase+nkeys-1)+"]"),
		row(ifPosAt, "IfPos", 2, int64(haltAt), 0, Null(), 0,
			"if r[2]>0 then r[2]-=0, goto "+strconv.Itoa(haltAt)+"; check abort flag"),
		row(resetGosubAt, "Gosub", 4, int64(resetNullAt), 0, Null(), 0, "reset accumulator 1"),
	)
	addr := aggInputAt
	distinctSeen := 0
	for i, a := range aggs {
		if a.col == rowidAggCol || (tab.RowidAlias >= 0 && a.col == tab.RowidAlias) {
			data = append(data, row(addr, "Rowid", 0, int64(inputReg), 0, Null(), 0,
				"r["+strconv.Itoa(inputReg)+"]="+tab.Name+".rowid"))
			addr++
		} else if a.col >= 0 {
			data = append(data, row(addr, "Column", 0, int64(a.col), int64(inputReg), Null(), 0,
				"r["+strconv.Itoa(inputReg)+"]= cursor 0 column "+strconv.Itoa(a.col)))
			addr++
		}
		if a.distinct {
			distinctSeen++
			coll := a.fn == "min" || a.fn == "max"
			aggStepAt := addr + 3
			if coll {
				aggStepAt++
			}
			data = append(data,
				row(addr, "Found", int64(distinctSeen), int64(aggStepAt+1), int64(inputReg), Int(1), 0,
					"key=r["+strconv.Itoa(inputReg)+"]"),
				row(addr+1, "MakeRecord", int64(inputReg), 1, int64(inputReg+1), Null(), 0,
					"r["+strconv.Itoa(inputReg+1)+"]=mkrec(r["+strconv.Itoa(inputReg)+"])"),
				row(addr+2, "IdxInsert", int64(distinctSeen), int64(inputReg+1), int64(inputReg), Int(1), 16,
					"key=r["+strconv.Itoa(inputReg+1)+"]"))
			addr += 3
		}
		if a.fn == "min" || a.fn == "max" {
			collP1 := int64(inputReg + 1)
			if distinct {
				collP1++
			}
			data = append(data, row(addr, "CollSeq", collP1, 0, 0, Text("BINARY-8"), 0, ""))
			addr++
		}
		if a.col >= 0 || a.col == rowidAggCol {
			data = append(data, row(addr, "AggStep", 0, int64(inputReg), int64(accumBase+i), Text(a.fn+"(1)"), 1,
				"accum=r["+strconv.Itoa(accumBase+i)+"] step(r["+strconv.Itoa(inputReg)+"])"))
		} else {
			data = append(data, row(addr, "AggStep", 0, 0, int64(accumBase+i), Text("count(0)"), 0,
				"accum=r["+strconv.Itoa(accumBase+i)+"] step(r[0])"))
		}
		addr++
	}
	ifP1 := int64(1)
	if anyColl {
		ifP1 = int64(inputReg + 1)
		if distinct {
			ifP1++
		}
	}
	data = append(data, row(ifAt, "If", ifP1, int64(integerAt), 0, Null(), 0, ""))
	for i, col := range groupCols {
		if isRowidKey(col) {
			data = append(data, row(keyOutAt+i, "Rowid", 0, int64(keyOutBase+i), 0, Null(), 0,
				"r["+strconv.Itoa(keyOutBase+i)+"]="+tab.Name+".rowid"))
			continue
		}
		data = append(data, row(keyOutAt+i, "Column", 0, int64(col), int64(keyOutBase+i), Null(), 0,
			"r["+strconv.Itoa(keyOutBase+i)+"]= cursor 0 column "+strconv.Itoa(col)))
	}
	data = append(data,
		row(integerAt, "Integer", 1, 1, 0, Null(), 0, "r[1]=1; indicate data in accumulator 1"),
		row(nextAt, nextOp, 0, 7, 0, Null(), 1, ""),
		row(gosubFinalAt, "Gosub", 3, int64(ifPosEntryAt), 0, Null(), 0, "output final row of 1"),
		row(gotoFinalAt, "Goto", 0, int64(haltAt), 0, Null(), 0, ""),
		row(abortAt, "Integer", 1, 2, 0, Null(), 0, "r[2]=1; set abort flag"),
		row(returnAt, "Return", 3, 0, 0, Null(), 0, ""),
		row(ifPosEntryAt, "IfPos", 1, int64(aggFinalAt), 0, Null(), 0,
			"if r[1]>0 then r[1]-=0, goto "+strconv.Itoa(aggFinalAt)+"; Groupby result generator entry point 1"),
		row(entryReturnAt, "Return", 3, 0, 0, Null(), 0, ""),
	)
	for i, a := range aggs {
		p2 := int64(1)
		p4 := a.fn + "(1)"
		if a.col == -1 {
			p2 = 0
			p4 = "count(0)"
		}
		data = append(data, row(aggFinalAt+i, "AggFinal", int64(accumBase+i), p2, 0, Text(p4), 0,
			"accum=r["+strconv.Itoa(accumBase+i)+"] N="+strconv.FormatInt(p2, 10)))
	}
	copyRows := [][]Value{}
	copyAddr := copyAt
	runStart := 0
	if contiguous && len(runs) > 0 && runs[0].start == 0 && runs[0].pos == 0 {
		length := nkeys + runs[0].length
		copyRows = append(copyRows, row(copyAddr, "Copy", int64(keyOutBase), int64(outBase), int64(length-1), Null(), 0,
			"r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+length-1)+"]=r["+strconv.Itoa(keyOutBase)+".."+strconv.Itoa(keyOutBase+length-1)+"]"))
		copyAddr++
		runStart = 1
	} else {
		copyRows = append(copyRows, row(copyAddr, "Copy", int64(keyOutBase), int64(outBase), int64(nkeys-1), Null(), 0,
			"r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+nkeys-1)+"]=r["+strconv.Itoa(keyOutBase)+".."+strconv.Itoa(keyOutBase+nkeys-1)+"]"))
		copyAddr++
	}
	for _, r := range runs[runStart:] {
		dst := outBase + nkeys + r.pos
		src := accumBase + r.start
		if r.length == 1 {
			copyRows = append(copyRows, row(copyAddr, "Copy", int64(src), int64(dst), 0, Null(), 0,
				"r["+strconv.Itoa(dst)+"]=r["+strconv.Itoa(src)+"]"))
		} else {
			copyRows = append(copyRows, row(copyAddr, "Copy", int64(src), int64(dst), int64(r.length-1), Null(), 0,
				"r["+strconv.Itoa(dst)+".."+strconv.Itoa(dst+r.length-1)+"]=r["+strconv.Itoa(src)+".."+strconv.Itoa(src+r.length-1)+"]"))
		}
		copyAddr++
	}
	data = append(data, copyRows...)
	outComment := "output=r[" + strconv.Itoa(outBase) + ".." + strconv.Itoa(outBase+nkeys+origN-1) + "]"
	if nkeys+origN == 1 {
		outComment = "output=r[" + strconv.Itoa(outBase) + "]"
	}
	data = append(data,
		row(resultRowAt, "ResultRow", int64(outBase), int64(nkeys+origN), 0, Null(), 0, outComment),
		row(resultReturnAt, "Return", 3, 0, 0, Null(), 0, "end groupby result generator 1"),
		row(resetNullAt, "Null", 0, int64(keyOutBase), int64(accumBase+nAgg-1), Null(), 0,
			"r["+strconv.Itoa(keyOutBase)+".."+strconv.Itoa(accumBase+nAgg-1)+"]=NULL"),
	)
	for i := 0; i < distinctCount; i++ {
		data = append(data, row(resetNullAt+1+i, "OpenEphemeral", int64(i+1), 0, 0, Text("k(1,B)"), 0, "nColumn=0"))
	}
	if rowidDistinct {
		data = append(data, row(resetNullAt+1, "Noop", 0, 0, 0, Null(), 0, ""))
	}
	data = append(data,
		row(resetIntAt, "Integer", 0, 1, 0, Null(), 0, "r[1]=0; indicate accumulator 1 empty"),
		row(resetReturnAt, "Return", 4, 0, 0, Null(), 0, ""),
		row(haltAt, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAt, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
		row(tailNullAt, "Null", 0, 5, int64(4+nkeys), Null(), 0,
			"r[5.."+strconv.Itoa(4+nkeys)+"]=NULL"),
		row(gotoAt, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	if ordered {
		data = shiftRowidGroupOrder(data, int64(nkeys+nAgg+3))
	}
	if havingExpr != "" {
		lhs, spec, ok := parseHavingExpr(havingExpr, tab)
		if !ok {
			return nil, false
		}
		at := -1
		for i, a := range aggs {
			if a.fn == lhs.fn && a.col == lhs.col && a.distinct == lhs.distinct {
				at = i
				break
			}
		}
		if at < 0 {
			return nil, false
		}
		spec.accum = int64(accumBase + at)
		return applyHaving(data, spec)
	}
	return data, true
}

// explainMultiKeyGroupCount builds the sorter program for
// SELECT <keys>, count(*) FROM t GROUP BY <keys> with two or more keys.
// explainMultiKeyGroupCount builds the sorter program for
// SELECT <keys>, <aggregates> FROM t GROUP BY <keys> with two or more keys.
func (db *DB) explainMultiKeyGroupCount(tab *Table, groupCols, outKeys []int, aggs []groupAgg, ordered bool, orderDirs []int, havingExpr string) ([][]Value, bool) {
	nkeys := len(groupCols)
	outN := len(outKeys)
	origN := len(aggs)
	if nkeys < 2 || origN == 0 {
		return nil, false
	}
	// C evaluates each distinct aggregate expression once and copies the
	// accumulator to every output that uses it.
	var unique []groupAgg
	mapping := make([]int, origN)
	aggIndex := map[string]int{}
	for i, a := range aggs {
		key := a.fn + ":" + strconv.Itoa(a.col) + ":" + strconv.FormatBool(a.distinct)
		if at, ok := aggIndex[key]; ok {
			mapping[i] = at
			continue
		}
		aggIndex[key] = len(unique)
		unique = append(unique, a)
		mapping[i] = len(unique) - 1
	}
	aggs = unique
	nAgg := len(aggs)
	rowidDistinct := origN == 1 && aggs[0].distinct && tab.RowidAlias >= 0 && aggs[0].col == tab.RowidAlias
	if rowidDistinct {
		aggs[0].distinct = false
	}
	distinctCount := 0
	for _, a := range aggs {
		if a.distinct {
			if a.col < 0 {
				return nil, false
			}
			distinctCount++
		}
	}
	distinct := distinctCount > 0
	// The record holds the grouping keys first, then each aggregated column that
	// is not already a key, in first-use order.
	recordColsList := append([]int(nil), groupCols...)
	recIndex := func(col int) int {
		for i, c := range recordColsList {
			if c == col {
				return i
			}
		}
		return -1
	}
	aggRec := make([]int, nAgg)
	for i, a := range aggs {
		if a.col == rowidAggCol {
			at := recIndex(rowidKeyCol)
			if at < 0 {
				recordColsList = append(recordColsList, rowidKeyCol)
				at = len(recordColsList) - 1
			}
			aggRec[i] = at
			continue
		}
		if a.col < 0 {
			aggRec[i] = -1
			continue
		}
		at := recIndex(a.col)
		if at < 0 {
			recordColsList = append(recordColsList, a.col)
			at = len(recordColsList) - 1
		}
		aggRec[i] = at
	}
	type run struct{ start, length, pos int }
	var runs []run
	for i := 0; i < origN; {
		first := mapping[i]
		j := i
		for j+1 < origN && mapping[j+1] == mapping[j]+1 {
			j++
		}
		runs = append(runs, run{start: first, length: j - i + 1, pos: i})
		i = j + 1
	}
	for _, col := range recordColsList {
		if col == rowidKeyCol {
			continue
		}
		if col < 0 || col >= len(tab.Columns) || tab.Columns[col].Collate != "" {
			return nil, false
		}
	}
	recordCols := len(recordColsList)
	keyOutBase := 2*nkeys + 5
	hasInput := false
	anyColl := false
	steps := 0
	for _, a := range aggs {
		if a.col >= 0 || a.col == rowidAggCol {
			hasInput = true
			steps += 2
		} else {
			steps++
		}
		if a.fn == "min" || a.fn == "max" {
			anyColl = true
			steps++
		}
		if a.distinct {
			steps += 3
		}
	}
	layoutN := outN
	if ordered {
		layoutN = nkeys
	}
	nonKeyCols := recordCols - nkeys
	keySet := map[int]bool{}
	for _, key := range outKeys {
		keySet[key] = true
	}
	for _, a := range aggs {
		if a.col == rowidAggCol {
			for i, col := range groupCols {
				if col == rowidKeyCol || (tab.RowidAlias >= 0 && col == tab.RowidAlias) {
					keySet[i] = true
				}
			}
			continue
		}
		if a.col < 0 {
			continue
		}
		for i, col := range groupCols {
			if col == a.col {
				keySet[i] = true
			}
		}
	}
	keySetN := len(keySet)
	keyOutN := keySetN
	if keyOutN < layoutN {
		keyOutN = layoutN
	}
	accumBase := keyOutBase + keyOutN + nonKeyCols
	recordBase := accumBase + nAgg
	recordReg := recordBase + recordCols
	pseudoReg := recordReg
	keyLoadBase := nkeys + 5
	inputReg := recordReg + 1
	outBase := recordReg + 1
	if hasInput {
		outBase = inputReg + 1
		if anyColl {
			outBase++
		}
	}
	if distinct {
		outBase++
	}
	contiguous := accumBase == keyOutBase+outN
	copyCount := len(runs)
	if outN > 0 {
		copyCount++
		if contiguous && len(runs) > 0 && runs[0].start == 0 && runs[0].pos == 0 {
			copyCount = len(runs)
		}
	}
	cursorDistinct := distinctCount
	if rowidDistinct {
		cursorDistinct = 1
	}
	sorterCur, pseudoCur := int64(1), int64(2)
	if cursorDistinct > 0 {
		sorterCur, pseudoCur = int64(cursorDistinct+1), int64(cursorDistinct+2)
	}
	firstKey := 13 + recordCols
	compareAt := firstKey + nkeys
	jumpAt := compareAt + 1
	gosubAt := compareAt + 2
	moveAt := compareAt + 3
	ifPosAt := compareAt + 4
	resetGosubAt := compareAt + 5
	aggInputAt := compareAt + 6
	aggSeqEnd := aggInputAt + steps
	ifAt := -1
	keyOutAt := -1
	integerAt := aggSeqEnd
	if layoutN > 0 {
		ifAt = aggSeqEnd
		keyOutAt = ifAt + 1
		integerAt = keyOutAt + layoutN
	}
	sorterNextAt := integerAt + 1
	gosubFinalAt := integerAt + 2
	gotoFinalAt := integerAt + 3
	abortAt := integerAt + 4
	returnAt := integerAt + 5
	ifPosEntryAt := integerAt + 6
	entryReturnAt := integerAt + 7
	aggFinalAt := integerAt + 8
	copyAt := aggFinalAt + nAgg
	resultRowAt := copyAt + copyCount
	resultReturnAt := resultRowAt + 1
	resetNullAt := resultReturnAt + 1
	resetExtra := distinctCount
	if rowidDistinct {
		resetExtra = 1
	}
	resetIntAt := resetNullAt + resetExtra + 1
	resetReturnAt := resetIntAt + 1
	haltAt := resetReturnAt + 1
	txAt := haltAt + 1
	tailNullAt := txAt + 1
	gotoAt := tailNullAt + 1
	keyDesc := "k(" + strconv.Itoa(nkeys)
	for i := 0; i < nkeys; i++ {
		if i < len(orderDirs) && orderDirs[i] < 0 {
			keyDesc += ",-B"
		} else {
			keyDesc += ",B"
		}
	}
	keyDesc += ")"
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAt), 0, Null(), 0, "Start at "+strconv.Itoa(txAt)),
		row(1, "SorterOpen", sorterCur, int64(recordCols), 0, Text(keyDesc), 0, ""),
		row(2, "Integer", 0, 2, 0, Null(), 0, "r[2]=0; clear abort flag"),
		row(3, "Null", 0, 5, int64(4+nkeys), Null(), 0,
			"r[5.."+strconv.Itoa(4+nkeys)+"]=NULL"),
		row(4, "Gosub", 4, int64(resetNullAt), 0, Null(), 0, ""),
		row(5, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(scanWidth(tab, func() []int {
			var cols []int
			for _, col := range recordColsList {
				if col >= 0 {
					cols = append(cols, col)
				}
			}
			return cols
		}()))), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(6, "Rewind", 0, int64(10+recordCols), 0, Null(), 0, ""),
	}
	for i, col := range recordColsList {
		if col == rowidKeyCol || (tab.RowidAlias >= 0 && col == tab.RowidAlias) {
			data = append(data, row(7+i, "Rowid", 0, int64(recordBase+i), 0, Null(), 0,
				"r["+strconv.Itoa(recordBase+i)+"]="+tab.Name+".rowid"))
			continue
		}
		data = append(data, row(7+i, "Column", 0, int64(col), int64(recordBase+i), Null(), 0,
			"r["+strconv.Itoa(recordBase+i)+"]= cursor 0 column "+strconv.Itoa(col)))
	}
	data = append(data,
		row(7+recordCols, "MakeRecord", int64(recordBase), int64(recordCols), int64(recordReg), Null(), 0,
			"r["+strconv.Itoa(recordReg)+"]=mkrec("+compoundRange(recordBase, recordCols)+")"),
		row(8+recordCols, "SorterInsert", sorterCur, int64(recordReg), 0, Null(), 0,
			"key=r["+strconv.Itoa(recordReg)+"]"),
		row(9+recordCols, "Next", 0, 7, 0, Null(), 1, ""),
		row(10+recordCols, "OpenPseudo", pseudoCur, int64(pseudoReg), int64(recordCols), Null(), 0,
			strconv.Itoa(recordCols)+" columns in r["+strconv.Itoa(pseudoReg)+"]"),
		row(11+recordCols, "SorterSort", sorterCur, int64(haltAt), 0, Null(), 0, "GROUP BY sort"),
		row(12+recordCols, "SorterData", sorterCur, int64(pseudoReg), pseudoCur, Null(), 0,
			"r["+strconv.Itoa(pseudoReg)+"]=data"),
	)
	for i := 0; i < nkeys; i++ {
		data = append(data, row(firstKey+i, "Column", pseudoCur, int64(i), int64(keyLoadBase+i), Null(), 0,
			"r["+strconv.Itoa(keyLoadBase+i)+"]= cursor "+strconv.FormatInt(pseudoCur, 10)+" column "+strconv.Itoa(i)))
	}
	data = append(data,
		row(compareAt, "Compare", 5, int64(keyLoadBase), int64(nkeys), Text(keyDesc), 0,
			"r[5.."+strconv.Itoa(4+nkeys)+"] <-> r["+strconv.Itoa(keyLoadBase)+".."+strconv.Itoa(keyLoadBase+nkeys-1)+"]"),
		row(jumpAt, "Jump", int64(gosubAt), int64(aggInputAt), int64(gosubAt), Null(), 0, ""),
		row(gosubAt, "Gosub", 3, int64(ifPosEntryAt), 0, Null(), 0, "output one row of 1"),
		row(moveAt, "Move", int64(keyLoadBase), 5, int64(nkeys), Null(), 0,
			"r[5.."+strconv.Itoa(4+nkeys)+"]=r["+strconv.Itoa(keyLoadBase)+".."+strconv.Itoa(keyLoadBase+nkeys-1)+"]"),
		row(ifPosAt, "IfPos", 2, int64(haltAt), 0, Null(), 0,
			"if r[2]>0 then r[2]-=0, goto "+strconv.Itoa(haltAt)+"; check abort flag"),
		row(resetGosubAt, "Gosub", 4, int64(resetNullAt), 0, Null(), 0, "reset accumulator 1"),
	)
	addr := aggInputAt
	distinctSeen := 0
	for i, a := range aggs {
		if aggRec[i] >= 0 {
			comment := ""
			if recordColsList[aggRec[i]] == rowidKeyCol ||
				(tab.RowidAlias >= 0 && recordColsList[aggRec[i]] == tab.RowidAlias) {
				comment = "r[" + strconv.Itoa(inputReg) + "]=" + tab.Name + ".rowid"
			} else {
				comment = "r[" + strconv.Itoa(inputReg) + "]=" + tab.Name + "." + tab.Columns[recordColsList[aggRec[i]]].Name
			}
			data = append(data, row(addr, "Column", pseudoCur, int64(aggRec[i]), int64(inputReg), Null(), 0, comment))
			addr++
		}
		coll := a.fn == "min" || a.fn == "max"
		if a.distinct {
			distinctSeen++
			aggStepAt := addr + 3
			if coll {
				aggStepAt++
			}
			data = append(data,
				row(addr, "Found", int64(distinctSeen), int64(aggStepAt+1), int64(inputReg), Int(1), 0,
					"key=r["+strconv.Itoa(inputReg)+"]"),
				row(addr+1, "MakeRecord", int64(inputReg), 1, int64(inputReg+1), Null(), 0,
					"r["+strconv.Itoa(inputReg+1)+"]=mkrec(r["+strconv.Itoa(inputReg)+"])"),
				row(addr+2, "IdxInsert", int64(distinctSeen), int64(inputReg+1), int64(inputReg), Int(1), 16,
					"key=r["+strconv.Itoa(inputReg+1)+"]"))
			addr += 3
		}
		if coll {
			collP1 := int64(inputReg + 1)
			if distinct {
				collP1++
			}
			data = append(data, row(addr, "CollSeq", collP1, 0, 0, Text("BINARY-8"), 0, ""))
			addr++
		}
		if aggRec[i] >= 0 {
			data = append(data, row(addr, "AggStep", 0, int64(inputReg), int64(accumBase+i), Text(a.fn+"(1)"), 1,
				"accum=r["+strconv.Itoa(accumBase+i)+"] step(r["+strconv.Itoa(inputReg)+"])"))
		} else {
			data = append(data, row(addr, "AggStep", 0, 0, int64(accumBase+i), Text("count(0)"), 0,
				"accum=r["+strconv.Itoa(accumBase+i)+"] step(r[0])"))
		}
		addr++
	}
	if layoutN > 0 {
		ifP1 := int64(1)
		if anyColl {
			ifP1 = int64(inputReg + 1)
			if distinct {
				ifP1++
			}
		}
		data = append(data, row(ifAt, "If", ifP1, int64(integerAt), 0, Null(), 0, ""))
	}
	keyOutList := outKeys
	if ordered && outN < nkeys {
		keyOutList = make([]int, nkeys)
		for i := range keyOutList {
			keyOutList[i] = i
		}
	}
	for i, key := range keyOutList {
		col := groupCols[key]
		if col == rowidKeyCol || (tab.RowidAlias >= 0 && col == tab.RowidAlias) {
			data = append(data, row(keyOutAt+i, "Rowid", 0, int64(keyOutBase+i), 0, Null(), 0,
				"r["+strconv.Itoa(keyOutBase+i)+"]="+tab.Name+".rowid"))
			continue
		}
		data = append(data, row(keyOutAt+i, "Column", pseudoCur, int64(key), int64(keyOutBase+i), Null(), 0,
			"r["+strconv.Itoa(keyOutBase+i)+"]="+tab.Name+"."+tab.Columns[col].Name))
	}
	data = append(data,
		row(integerAt, "Integer", 1, 1, 0, Null(), 0, "r[1]=1; indicate data in accumulator 1"),
		row(sorterNextAt, "SorterNext", sorterCur, int64(12+recordCols), 0, Null(), 0, ""),
		row(gosubFinalAt, "Gosub", 3, int64(ifPosEntryAt), 0, Null(), 0, "output final row of 1"),
		row(gotoFinalAt, "Goto", 0, int64(haltAt), 0, Null(), 0, ""),
		row(abortAt, "Integer", 1, 2, 0, Null(), 0, "r[2]=1; set abort flag"),
		row(returnAt, "Return", 3, 0, 0, Null(), 0, ""),
		row(ifPosEntryAt, "IfPos", 1, int64(aggFinalAt), 0, Null(), 0,
			"if r[1]>0 then r[1]-=0, goto "+strconv.Itoa(aggFinalAt)+"; Groupby result generator entry point 1"),
		row(entryReturnAt, "Return", 3, 0, 0, Null(), 0, ""),
	)
	for i, a := range aggs {
		p2 := int64(1)
		p4 := a.fn + "(1)"
		if aggRec[i] < 0 {
			p2 = 0
			p4 = "count(0)"
		}
		data = append(data, row(aggFinalAt+i, "AggFinal", int64(accumBase+i), p2, 0, Text(p4), 0,
			"accum=r["+strconv.Itoa(accumBase+i)+"] N="+strconv.FormatInt(p2, 10)))
	}
	copyRows := [][]Value{}
	copyAddr := copyAt
	runStart := 0
	if outN > 0 {
		if contiguous && len(runs) > 0 && runs[0].start == 0 && runs[0].pos == 0 {
			length := outN + runs[0].length
			copyRows = append(copyRows, row(copyAddr, "Copy", int64(keyOutBase), int64(outBase), int64(length-1), Null(), 0,
				"r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+length-1)+"]=r["+strconv.Itoa(keyOutBase)+".."+strconv.Itoa(keyOutBase+length-1)+"]"))
			copyAddr++
			runStart = 1
		} else {
			keyCopy := "r[" + strconv.Itoa(outBase) + ".." + strconv.Itoa(outBase+outN-1) + "]=r[" +
				strconv.Itoa(keyOutBase) + ".." + strconv.Itoa(keyOutBase+outN-1) + "]"
			if outN == 1 {
				keyCopy = "r[" + strconv.Itoa(outBase) + "]=r[" + strconv.Itoa(keyOutBase) + "]"
			}
			copyRows = append(copyRows, row(copyAddr, "Copy", int64(keyOutBase), int64(outBase), int64(outN-1), Null(), 0, keyCopy))
			copyAddr++
		}
	}
	for _, r := range runs[runStart:] {
		dst := outBase + outN + r.pos
		src := accumBase + r.start
		if r.length == 1 {
			copyRows = append(copyRows, row(copyAddr, "Copy", int64(src), int64(dst), 0, Null(), 0,
				"r["+strconv.Itoa(dst)+"]=r["+strconv.Itoa(src)+"]"))
		} else {
			copyRows = append(copyRows, row(copyAddr, "Copy", int64(src), int64(dst), int64(r.length-1), Null(), 0,
				"r["+strconv.Itoa(dst)+".."+strconv.Itoa(dst+r.length-1)+"]=r["+strconv.Itoa(src)+".."+strconv.Itoa(src+r.length-1)+"]"))
		}
		copyAddr++
	}
	data = append(data, copyRows...)
	outComment := "output=r[" + strconv.Itoa(outBase) + ".." + strconv.Itoa(outBase+outN+origN-1) + "]"
	if outN+origN == 1 {
		outComment = "output=r[" + strconv.Itoa(outBase) + "]"
	}
	data = append(data,
		row(resultRowAt, "ResultRow", int64(outBase), int64(outN+origN), 0, Null(), 0, outComment),
		row(resultReturnAt, "Return", 3, 0, 0, Null(), 0, "end groupby result generator 1"),
		row(resetNullAt, "Null", 0, int64(keyOutBase), int64(accumBase+nAgg-1), Null(), 0,
			"r["+strconv.Itoa(keyOutBase)+".."+strconv.Itoa(accumBase+nAgg-1)+"]=NULL"),
	)
	for i := 0; i < distinctCount; i++ {
		data = append(data, row(resetNullAt+1+i, "OpenEphemeral", int64(i+1), 0, 0, Text("k(1,B)"), 0, "nColumn=0"))
	}
	if rowidDistinct {
		data = append(data, row(resetNullAt+1, "Noop", 0, 0, 0, Null(), 0, ""))
	}
	data = append(data,
		row(resetIntAt, "Integer", 0, 1, 0, Null(), 0, "r[1]=0; indicate accumulator 1 empty"),
		row(resetReturnAt, "Return", 4, 0, 0, Null(), 0, ""),
		row(haltAt, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAt, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
		row(tailNullAt, "Null", 0, 5, int64(4+nkeys), Null(), 0,
			"r[5.."+strconv.Itoa(4+nkeys)+"]=NULL"),
		row(gotoAt, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	if ordered {
		noopAggs := nkeys + outN + nAgg - 2
		data = shiftSorterGroupOrder(data, distinct || rowidDistinct, noopAggs, pseudoCur)
	}
	if havingExpr != "" {
		lhs, spec, ok := parseHavingExpr(havingExpr, tab)
		if !ok {
			return nil, false
		}
		at := -1
		for i, a := range aggs {
			if a.fn == lhs.fn && a.col == lhs.col && a.distinct == lhs.distinct {
				at = i
				break
			}
		}
		if at < 0 {
			return nil, false
		}
		spec.accum = int64(accumBase + at)
		if !hasInput {
			spec.litReg = int64(outBase + 1)
		}
		return applyHaving(data, spec)
	}
	return data, true
}

// explainSorterGroupMulti builds the instruction list of a non-rowid GROUP BY with several
// aggregates over the grouping column. Accumulators use r[8] upward, the aggregate input register
// is 9+n, and the outputs start at n+10.
func (db *DB) explainSorterGroupMulti(items []string, tab *Table, groupCol int,
	groupPart string, ordered, orderDesc bool, havingExpr string) ([][]Value, bool) {
	if groupCol < 0 || groupCol == tab.RowidAlias || tab.Columns[groupCol].Collate != "" {
		return nil, false
	}
	if foldName(plainColumnName(groupPart)) != foldName(tab.Columns[groupCol].Name) {
		return nil, false
	}
	aggs, ok := parseGroupAggs(items[1:], tab)
	if !ok || len(aggs) == 0 {
		return nil, false
	}
	for _, a := range aggs {
		if a.col == rowidAggCol && (a.fn == "min" || a.fn == "max") {
			return nil, false
		}
	}
	origN := len(aggs)
	var unique []groupAgg
	var mapping []int
	index := map[string]int{}
	for _, a := range aggs {
		key := a.fn + ":" + strconv.Itoa(a.col) + ":" + strconv.FormatBool(a.distinct)
		if at, ok := index[key]; ok {
			mapping = append(mapping, at)
			continue
		}
		index[key] = len(unique)
		unique = append(unique, a)
		mapping = append(mapping, len(unique)-1)
	}
	n := len(unique)
	// A rowid is unique within a group, so a lone DISTINCT on a rowid alias or
	// pseudonym is redundant. The library drops the ephemeral index and leaves a Noop
	// in reset. With another DISTINCT aggregate it keeps one ephemeral index per call.
	cursorDistinct := 0
	for _, a := range unique {
		if a.distinct {
			cursorDistinct++
		}
	}
	rowidDistinct := false
	if len(unique) == 1 && unique[0].distinct && (unique[0].col == rowidAggCol ||
		(tab.RowidAlias >= 0 && unique[0].col == tab.RowidAlias)) {
		unique[0].distinct = false
		rowidDistinct = true
	}
	distinctCount := 0
	for _, a := range unique {
		if a.distinct {
			distinctCount++
		}
	}
	distinct := distinctCount > 0
	// The sorter record holds the group key and every other column an aggregate reads.
	recordColsList := []int{groupCol}
	colIndex := map[int]int{groupCol: 0}
	for _, a := range unique {
		if a.col == -1 {
			continue
		}
		if _, seen := colIndex[a.col]; !seen {
			colIndex[a.col] = len(recordColsList)
			recordColsList = append(recordColsList, a.col)
		}
	}
	recordCols := len(recordColsList)
	extraRec := recordCols - 1
	recordBase := 7 + recordCols + n
	recordReg := recordBase + recordCols
	pseudoReg := recordReg
	if recordCols == 1 {
		pseudoReg = recordBase
	}
	accumBase := 8 + extraRec
	inputReg := pseudoReg + 1
	sorterCur, pseudoCur := int64(1), int64(2)
	if cursorDistinct > 0 {
		sorterCur, pseudoCur = int64(cursorDistinct+1), int64(cursorDistinct+2)
	}
	hasColl := false
	for _, a := range aggs {
		if a.fn == "min" || a.fn == "max" {
			hasColl = true
		}
	}
	outBase := recordBase + recordCols + 2
	if recordCols == 1 {
		outBase = recordBase + 2
	}
	if distinct {
		outBase++
	}
	if hasColl {
		outBase++
	}
	var widthCols []int
	for _, col := range recordColsList {
		if col >= 0 {
			widthCols = append(widthCols, col)
		}
	}
	width := scanWidth(tab, widthCols)
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	groupKey := Text("k(1,B)")
	if orderDesc {
		groupKey = Text("k(1,-B)")
	}
	data := [][]Value{
		row(0, "Init", 0, 0, 0, Null(), 0, ""),
		row(1, "SorterOpen", sorterCur, int64(recordCols), 0, groupKey, 0, ""),
		row(2, "Integer", 0, 2, 0, Null(), 0, "r[2]=0; clear abort flag"),
		row(3, "Null", 0, 5, 5, Null(), 0, "r[5..5]=NULL"),
		row(4, "Gosub", 4, 0, 0, Null(), 0, ""),
		row(5, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(6, "Rewind", 0, int64(10+recordCols), 0, Null(), 0, ""),
	}
	for i, col := range recordColsList {
		if col == rowidAggCol || (tab.RowidAlias >= 0 && col == tab.RowidAlias) {
			data = append(data, row(7+i, "Rowid", 0, int64(recordBase+i), 0, Null(), 0,
				"r["+strconv.Itoa(recordBase+i)+"]="+tab.Name+".rowid"))
			continue
		}
		data = append(data, row(7+i, "Column", 0, int64(col), int64(recordBase+i), Null(), 0,
			"r["+strconv.Itoa(recordBase+i)+"]= cursor 0 column "+strconv.Itoa(col)))
	}
	data = append(data,
		row(7+recordCols, "MakeRecord", int64(recordBase), int64(recordCols), int64(recordReg), Null(), 0,
			"r["+strconv.Itoa(recordReg)+"]=mkrec("+compoundRange(recordBase, recordCols)+")"),
		row(8+recordCols, "SorterInsert", sorterCur, int64(recordReg), 0, Null(), 0,
			"key=r["+strconv.Itoa(recordReg)+"]"),
		row(9+recordCols, "Next", 0, 7, 0, Null(), 1, ""),
		row(10+recordCols, "OpenPseudo", pseudoCur, int64(pseudoReg), int64(recordCols), Null(), 0,
			strconv.Itoa(recordCols)+" columns in r["+strconv.Itoa(pseudoReg)+"]"),
		row(11+recordCols, "SorterSort", sorterCur, 0, 0, Null(), 0, "GROUP BY sort"),
		row(12+recordCols, "SorterData", sorterCur, int64(pseudoReg), pseudoCur, Null(), 0,
			"r["+strconv.Itoa(pseudoReg)+"]=data"),
		row(13+recordCols, "Column", pseudoCur, 0, 6, Null(), 0, "r[6]= cursor "+strconv.FormatInt(pseudoCur, 10)+" column 0"),
		row(14+recordCols, "Compare", 5, 6, 1, groupKey, 0, "r[5] <-> r[6]"),
	)
	idxJump := 15 + recordCols
	idxGosubOut := 16 + recordCols
	idxIfPosAbort := 18 + recordCols
	idxGosubReset := 19 + recordCols
	data = append(data,
		row(idxJump, "Jump", int64(idxGosubOut), 0, int64(idxGosubOut), Null(), 0, ""),
		row(idxGosubOut, "Gosub", 3, 0, 0, Null(), 0, "output one row of 1"),
		row(idxGosubOut+1, "Move", 6, 5, 1, Null(), 0, "r[5]=r[6]"),
		row(idxIfPosAbort, "IfPos", 2, 0, 0, Null(), 0, ""),
		row(idxGosubReset, "Gosub", 4, 0, 0, Null(), 0, "reset accumulator 1"),
	)
	addr := idxGosubReset + 1
	aggStartAddr := addr
	lastColl := false
	distinctSeen := 0
	for i, a := range unique {
		if a.distinct {
			distinctSeen++
			foundTarget := addr + 5
			if a.fn == "min" || a.fn == "max" {
				foundTarget++
			}
			comment := ""
			if a.col == rowidAggCol {
				comment = "r[" + strconv.Itoa(inputReg) + "]=" + tab.Name + ".rowid"
			} else {
				comment = "r[" + strconv.Itoa(inputReg) + "]=" + tab.Name + "." + tab.Columns[a.col].Name
				if a.col == tab.RowidAlias {
					comment = "r[" + strconv.Itoa(inputReg) + "]=" + tab.Name + ".rowid"
				}
			}
			data = append(data, row(addr, "Column", pseudoCur, int64(colIndex[a.col]), int64(inputReg), Null(), 0, comment))
			data = append(data,
				row(addr+1, "Found", int64(distinctSeen), int64(foundTarget), int64(inputReg), Int(1), 0,
					"key=r["+strconv.Itoa(inputReg)+"]"),
				row(addr+2, "MakeRecord", int64(inputReg), 1, int64(inputReg+1), Null(), 0,
					"r["+strconv.Itoa(inputReg+1)+"]=mkrec(r["+strconv.Itoa(inputReg)+"])"),
				row(addr+3, "IdxInsert", int64(distinctSeen), int64(inputReg+1), int64(inputReg), Int(1), 16,
					"key=r["+strconv.Itoa(inputReg+1)+"]"),
			)
			addr += 4
		} else if a.col >= 0 || a.col == rowidAggCol {
			comment := ""
			if a.col == rowidAggCol {
				comment = "r[" + strconv.Itoa(inputReg) + "]=" + tab.Name + ".rowid"
			} else {
				comment = "r[" + strconv.Itoa(inputReg) + "]=" + tab.Name + "." + tab.Columns[a.col].Name
				if a.col == tab.RowidAlias {
					comment = "r[" + strconv.Itoa(inputReg) + "]=" + tab.Name + ".rowid"
				}
			}
			data = append(data, row(addr, "Column", pseudoCur, int64(colIndex[a.col]), int64(inputReg), Null(), 0, comment))
			addr++
		}
		if a.fn == "min" || a.fn == "max" {
			lastColl = true
			collP1 := int64(inputReg + 1)
			if distinct {
				collP1++
			}
			data = append(data, row(addr, "CollSeq", collP1, 0, 0, Text("BINARY-8"), 0, ""))
			addr++
		}
		p2 := int64(0)
		p4 := Text("count(0)")
		p5 := int64(0)
		comment := "accum=r[" + strconv.Itoa(accumBase+i) + "] step(r[0])"
		if a.col >= 0 || a.col == rowidAggCol {
			p2 = int64(inputReg)
			p4 = Text(a.fn + "(1)")
			p5 = 1
			comment = "accum=r[" + strconv.Itoa(accumBase+i) + "] step(r[" + strconv.Itoa(inputReg) + "])"
		}
		data = append(data, row(addr, "AggStep", 0, p2, int64(accumBase+i), p4, p5, comment))
		addr++
	}
	ifP1 := int64(1)
	if lastColl {
		ifP1 = int64(inputReg + 1)
		if distinct {
			ifP1++
		}
	}
	data = append(data,
		row(addr, "If", ifP1, int64(addr+2), 0, Null(), 0, ""),
		row(addr+1, "Column", pseudoCur, 0, 7, Null(), 0, "r[7]="+tab.Name+"."+tab.Columns[groupCol].Name),
		row(addr+2, "Integer", 1, 1, 0, Null(), 0, "r[1]=1; indicate data in accumulator 1"),
	)
	addr += 3
	gosubFinal := addr + 1
	gotoFinal := addr + 2
	data = append(data,
		row(addr, "SorterNext", sorterCur, int64(12+recordCols), 0, Null(), 0, ""),
		row(gosubFinal, "Gosub", 3, 0, 0, Null(), 0, "output final row of 1"),
		row(gotoFinal, "Goto", 0, 0, 0, Null(), 0, ""),
		row(addr+3, "Integer", 1, 2, 0, Null(), 0, "r[2]=1; set abort flag"),
		row(addr+4, "Return", 3, 0, 0, Null(), 0, ""),
	)
	addr += 5
	ifPosEntry := addr
	data = append(data,
		row(addr, "IfPos", 1, 0, 0, Null(), 0,
			"if r[1]>0 then r[1]-=0, goto "+strconv.Itoa(addr+2)+"; Groupby result generator entry point 1"),
		row(addr+1, "Return", 3, 0, 0, Null(), 0, ""),
	)
	aggFinal := addr + 2
	for i, a := range unique {
		p2 := int64(1)
		p4 := Text(a.fn + "(1)")
		if a.col == -1 {
			p2 = 0
			p4 = Text("count(0)")
		}
		data = append(data, row(aggFinal+i, "AggFinal", int64(accumBase+i), p2, 0, p4, 0,
			"accum=r["+strconv.Itoa(accumBase+i)+"] N="+strconv.FormatInt(p2, 10)))
	}
	type run struct{ start, length, pos int }
	var runs []run
	for i := 0; i < origN; {
		start := mapping[i]
		j := i
		for j+1 < origN && mapping[j+1] == mapping[j]+1 {
			j++
		}
		runs = append(runs, run{start: start, length: j - i + 1, pos: i})
		i = j + 1
	}
	copyAt := aggFinal + n
	startRun := 0
	if extraRec == 0 && len(runs) > 0 && runs[0].start == 0 && runs[0].pos == 0 {
		// The group key and the first accumulator run are contiguous, so one Copy moves both.
		length := runs[0].length
		data = append(data, row(copyAt, "Copy", 7, int64(outBase), int64(length), Null(), 0,
			"r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+length)+"]=r[7.."+strconv.Itoa(7+length)+"]"))
		copyAt++
		startRun = 1
	} else {
		data = append(data, row(copyAt, "Copy", 7, int64(outBase), 0, Null(), 0,
			"r["+strconv.Itoa(outBase)+"]=r[7]"))
		copyAt++
	}
	for _, r := range runs[startRun:] {
		dst := outBase + 1 + r.pos
		src := accumBase + r.start
		if r.length == 1 {
			data = append(data, row(copyAt, "Copy", int64(src), int64(dst), 0, Null(), 0,
				"r["+strconv.Itoa(dst)+"]=r["+strconv.Itoa(src)+"]"))
		} else {
			data = append(data, row(copyAt, "Copy", int64(src), int64(dst), int64(r.length-1), Null(), 0,
				"r["+strconv.Itoa(dst)+".."+strconv.Itoa(dst+r.length-1)+"]=r["+strconv.Itoa(src)+".."+strconv.Itoa(src+r.length-1)+"]"))
		}
		copyAt++
	}
	data = append(data,
		row(copyAt, "ResultRow", int64(outBase), int64(origN+1), 0, Null(), 0,
			"output=r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+origN)+"]"),
		row(copyAt+1, "Return", 3, 0, 0, Null(), 0, "end groupby result generator 1"),
		row(copyAt+2, "Null", 0, 7, int64(7+n+extraRec), Null(), 0,
			"r[7.."+strconv.Itoa(7+n+extraRec)+"]=NULL"),
	)
	addr = copyAt + 3
	if distinct {
		for i := 0; i < distinctCount; i++ {
			data = append(data, row(addr, "OpenEphemeral", int64(i+1), 0, 0, Text("k(1,B)"), 0, "nColumn=0"))
			addr++
		}
	}
	if rowidDistinct {
		data = append(data, row(addr, "Noop", 0, 0, 0, Null(), 0, ""))
		addr++
	}
	data = append(data,
		row(addr, "Integer", 0, 1, 0, Null(), 0, "r[1]=0; indicate accumulator 1 empty"),
		row(addr+1, "Return", 4, 0, 0, Null(), 0, ""),
		row(addr+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(addr+3, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"),
		row(addr+4, "Null", 0, 5, 5, Null(), 0, "r[5..5]=NULL"),
		row(addr+5, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	halt := addr + 2
	txAddr := addr + 3
	data[0][3] = Int(int64(txAddr))
	data[0][7] = Text("Start at " + strconv.Itoa(txAddr))
	data[4][3] = Int(int64(copyAt + 2))
	data[6][3] = Int(int64(10 + recordCols))
	data[11+recordCols][3] = Int(int64(halt))
	data[idxJump][2] = Int(int64(idxGosubOut))
	data[idxJump][3] = Int(int64(aggStartAddr))
	data[idxJump][4] = Int(int64(idxGosubOut))
	data[idxGosubOut][3] = Int(int64(ifPosEntry))
	data[idxIfPosAbort][3] = Int(int64(halt))
	data[idxIfPosAbort][7] = Text("if r[2]>0 then r[2]-=0, goto " + strconv.Itoa(halt) + "; check abort flag")
	data[idxGosubReset][3] = Int(int64(copyAt + 2))
	data[gosubFinal][3] = Int(int64(ifPosEntry))
	data[gotoFinal][3] = Int(int64(halt))
	data[ifPosEntry][3] = Int(int64(aggFinal))
	if ordered {
		data = shiftSorterGroupOrder(data, false, origN, pseudoCur)
	}
	if havingExpr != "" {
		lhs, spec, ok := parseHavingExpr(havingExpr, tab)
		if !ok {
			return nil, false
		}
		at := -1
		for i, a := range unique {
			if a == lhs || (rowidDistinct && lhs.distinct && a.fn == lhs.fn && a.col == lhs.col) {
				at = i
				break
			}
		}
		if at < 0 {
			return nil, false
		}
		spec.accum = int64(accumBase) + int64(at)
		return applyHaving(data, spec)
	}
	return data, true
}

// explainRowidGroupCount builds the instruction list of SELECT <rowid>, count(*) FROM t
// GROUP BY <rowid>. The table is already in rowid order, so the library needs no sorter and uses
// the group-by result generator directly.
func (db *DB) explainRowidGroupCount(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tail := strings.TrimSpace(rest[fi+len(" FROM "):])
	gi := indexFold(tail, " GROUP BY ")
	if gi < 0 {
		return nil, false
	}
	tblPart := strings.TrimSpace(tail[:gi])
	groupPart, havingExpr, orderPart := splitGroupOrderHaving(strings.TrimSpace(tail[gi+len(" GROUP BY "):]))
	ordered := false
	orderDesc := false
	if orderPart != "" {
		if strings.HasSuffix(strings.ToUpper(orderPart), " DESC") {
			orderDesc = true
			orderPart = strings.TrimSpace(orderPart[:len(orderPart)-len(" DESC")])
		}
		if strings.HasSuffix(strings.ToUpper(orderPart), " ASC") {
			orderPart = strings.TrimSpace(orderPart[:len(orderPart)-len(" ASC")])
		}
		if !strings.EqualFold(plainColumnName(orderPart), plainColumnName(groupPart)) {
			return nil, false
		}
		ordered = true
	}
	tableName, ok := groupTableName(tblPart)
	if !ok || tableName == "" || strings.ContainsAny(groupPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(tableName)
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	items := splitSQLList(colPart)
	if len(items) < 2 {
		return nil, false
	}
	name := plainColumnName(items[0])
	groupKeyName := plainColumnName(groupPart)
	if tab.RowidAlias < 0 {
		if !isRowidPseudo(name) || !isRowidPseudo(groupKeyName) {
			return nil, false
		}
	} else {
		rowidName := tab.Columns[tab.RowidAlias].Name
		if isRowidPseudo(name) {
			name = rowidName
		}
		if foldName(name) != foldName(rowidName) {
			return nil, false
		}
		if isRowidPseudo(groupKeyName) {
			groupKeyName = rowidName
		}
		if foldName(groupKeyName) != foldName(name) {
			return nil, false
		}
	}
	if len(items) > 2 {
		return db.explainRowidGroupMulti(items, tab, groupPart, ordered, orderDesc, havingExpr)
	}
	aggItem := strings.TrimSpace(items[1])
	aggFn := ""
	aggCol := -1
	rowidAgg := false
	rowidDistinct := false
	if strings.ReplaceAll(strings.ToLower(aggItem), " ", "") == "count(*)" {
		aggFn = "count"
	} else {
		open := strings.Index(aggItem, "(")
		if open <= 0 || !strings.HasSuffix(aggItem, ")") {
			return nil, false
		}
		aggFn = strings.ToLower(strings.TrimSpace(aggItem[:open]))
		switch aggFn {
		case "count", "sum", "avg", "total", "min", "max":
		default:
			return nil, false
		}
		arg := strings.TrimSpace(aggItem[open+1 : len(aggItem)-1])
		if len(arg) >= 9 && strings.EqualFold(arg[:9], "DISTINCT ") {
			// A rowid group has one row, so DISTINCT is redundant.
			rowidDistinct = true
			arg = strings.TrimSpace(arg[9:])
		}
		if arg == "" || strings.ContainsAny(arg, " ,*()") {
			return nil, false
		}
		argName := plainColumnName(arg)
		if isRowidPseudo(argName) {
			if tab.RowidAlias >= 0 {
				aggCol = tab.RowidAlias
			} else if aggFn == "min" || aggFn == "max" {
				return nil, false
			} else {
				rowidAgg = true
			}
		} else {
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(argName) {
					aggCol = i
					break
				}
			}
		}
		if aggCol < 0 && !rowidAgg {
			return nil, false
		}
	}
	if tab.RowidAlias >= 0 && aggCol == tab.RowidAlias {
		return db.explainRowidGroupMulti(items, tab, groupPart, ordered, orderDesc, havingExpr)
	}
	if rowidAgg {
		return db.explainRowidGroupMulti(items, tab, groupPart, ordered, orderDesc, havingExpr)
	}
	hasAgg := aggCol >= 0
	coll := aggFn == "min" || aggFn == "max"
	aggStep := 14
	if hasAgg {
		aggStep++
	}
	if coll {
		aggStep++
	}
	aggFinal := aggStep + 11
	halt := aggFinal + 7
	if hasAgg && !rowidAgg {
		halt++
	}
	txAddr := halt + 1
	if rowidDistinct {
		halt++
		txAddr++
	}
	outBase := 9
	if rowidAgg {
		outBase = 10
	} else if hasAgg {
		outBase = 11
	}
	if coll {
		outBase++
	}
	accumReg := int64(8)
	if hasAgg && !rowidAgg {
		accumReg = 9
	}
	inputReg := int64(10)
	if rowidAgg {
		inputReg = 9
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	scanOp, nextOp := "Rewind", "Next"
	groupKey := Text("k(1,B)")
	if orderDesc {
		scanOp, nextOp = "Last", "Prev"
		groupKey = Text("k(1,-B)")
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Noop", int64(1+boolInt(rowidDistinct)), int64(1+boolInt(hasAgg && !rowidAgg)), 0, Null(), 0, ""),
		row(2, "Integer", 0, 2, 0, Null(), 0, "r[2]=0; clear abort flag"),
		row(3, "Null", 0, 5, 5, Null(), 0, "r[5..5]=NULL"),
		row(4, "Gosub", 4, int64(aggFinal+4+int(boolInt(hasAgg && !rowidAgg))), 0, Null(), 0, ""),
		row(5, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(func() int {
			if aggCol < 0 {
				return 0
			}
			return scanWidth(tab, []int{aggCol})
		}())), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(6, scanOp, 0, int64(aggStep+5), 0, Null(), 0, ""),
		row(7, "Rowid", 0, 6, 0, Null(), 0, "r[6]="+tab.Name+".rowid"),
		row(8, "Compare", 5, 6, 1, groupKey, 0, "r[5] <-> r[6]"),
		row(9, "Jump", 10, 14, 10, Null(), 0, ""),
		row(10, "Gosub", 3, int64(aggFinal-2), 0, Null(), 0, "output one row of 1"),
		row(11, "Move", 6, 5, 1, Null(), 0, "r[5]=r[6]"),
		row(12, "IfPos", 2, int64(halt), 0, Null(), 0,
			"if r[2]>0 then r[2]-=0, goto "+strconv.Itoa(halt)+"; check abort flag"),
		row(13, "Gosub", 4, int64(aggFinal+4+int(boolInt(hasAgg && !rowidAgg))), 0, Null(), 0, "reset accumulator 1"),
	}
	addr := 14
	if rowidAgg {
		data = append(data, row(addr, "Rowid", 0, inputReg, 0, Null(), 0,
			"r["+strconv.FormatInt(inputReg, 10)+"]="+tab.Name+".rowid"))
		addr++
	} else if hasAgg {
		data = append(data, row(addr, "Column", 0, int64(aggCol), inputReg, Null(), 0,
			"r["+strconv.FormatInt(inputReg, 10)+"]= cursor 0 column "+strconv.Itoa(aggCol)))
		addr++
	}
	if coll {
		data = append(data, row(addr, "CollSeq", 11, 0, 0, Text("BINARY-8"), 0, ""))
		addr++
	}
	aggP4 := Text("count(0)")
	aggP5 := int64(0)
	aggP2 := int64(0)
	aggComment := "accum=r[8] step(r[0])"
	aggFinalP2 := int64(0)
	aggFinalComment := "accum=r[8] N=0"
	if rowidAgg {
		aggP4 = Text(aggFn + "(1)")
		aggP5 = 1
		aggP2 = inputReg
		aggComment = "accum=r[8] step(r[" + strconv.FormatInt(inputReg, 10) + "])"
		aggFinalP2 = 1
		aggFinalComment = "accum=r[8] N=1"
	} else if hasAgg {
		aggP4 = Text(aggFn + "(1)")
		aggP5 = 1
		aggP2 = inputReg
		aggComment = "accum=r[9] step(r[10])"
		aggFinalP2 = 1
		aggFinalComment = "accum=r[9] N=1"
	}
	data = append(data, row(addr, "AggStep", 0, aggP2, accumReg, aggP4, aggP5, aggComment))
	addr++
	ifP1 := int64(1)
	if coll {
		ifP1 = 11
	}
	data = append(data,
		row(addr, "If", ifP1, int64(addr+2), 0, Null(), 0, ""),
		row(addr+1, "Rowid", 0, 7, 0, Null(), 0, "r[7]="+tab.Name+".rowid"),
		row(addr+2, "Integer", 1, 1, 0, Null(), 0, "r[1]=1; indicate data in accumulator 1"),
	)
	addr += 3
	data = append(data,
		row(addr, nextOp, 0, 7, 0, Null(), 1, ""),
		row(addr+1, "Gosub", 3, int64(aggFinal-2), 0, Null(), 0, "output final row of 1"),
		row(addr+2, "Goto", 0, int64(halt), 0, Null(), 0, ""),
		row(addr+3, "Integer", 1, 2, 0, Null(), 0, "r[2]=1; set abort flag"),
		row(addr+4, "Return", 3, 0, 0, Null(), 0, ""),
	)
	addr += 5
	data = append(data,
		row(addr, "IfPos", 1, int64(aggFinal), 0, Null(), 0,
			"if r[1]>0 then r[1]-=0, goto "+strconv.Itoa(aggFinal)+"; Groupby result generator entry point 1"),
		row(addr+1, "Return", 3, 0, 0, Null(), 0, ""),
		row(aggFinal, "AggFinal", accumReg, aggFinalP2, 0, aggP4, 0, aggFinalComment),
	)
	addr = aggFinal + 1
	if !hasAgg {
		data = append(data, row(addr, "Copy", 7, 9, 1, Null(), 0, "r[9..10]=r[7..8]"))
		addr++
	} else if rowidAgg {
		data = append(data, row(addr, "Copy", 7, int64(outBase), 1, Null(), 0,
			"r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+1)+"]=r[7..8]"))
		addr++
	} else {
		data = append(data,
			row(addr, "Copy", 7, int64(outBase), 0, Null(), 0, "r["+strconv.Itoa(outBase)+"]=r[7]"),
			row(addr+1, "Copy", accumReg, int64(outBase+1), 0, Null(), 0,
				"r["+strconv.Itoa(outBase+1)+"]=r["+strconv.Itoa(int(accumReg))+"]"),
		)
		addr += 2
	}
	data = append(data,
		row(addr, "ResultRow", int64(outBase), 2, 0, Null(), 0,
			"output=r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+1)+"]"),
		row(addr+1, "Return", 3, 0, 0, Null(), 0, "end groupby result generator 1"),
		row(addr+2, "Null", 0, 7, accumReg, Null(), 0,
			"r[7.."+strconv.Itoa(int(accumReg))+"]=NULL"),
	)
	extra := 0
	if rowidDistinct {
		data = append(data, row(addr+3, "Noop", 0, 0, 0, Null(), 0, ""))
		extra = 1
	}
	data = append(data,
		row(addr+3+extra, "Integer", 0, 1, 0, Null(), 0, "r[1]=0; indicate accumulator 1 empty"),
		row(addr+4+extra, "Return", 4, 0, 0, Null(), 0, ""),
		row(addr+5+extra, "Halt", 0, 0, 0, Null(), 0, ""),
		row(addr+6+extra, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"),
		row(addr+7+extra, "Null", 0, 5, 5, Null(), 0, "r[5..5]=NULL"),
		row(addr+8+extra, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	if ordered {
		data = shiftRowidGroupOrder(data, 4)
	}
	if havingExpr != "" {
		if rowidDistinct {
			return nil, false
		}
		spec, ok := parseHaving(havingExpr, items[1], tab)
		if !ok {
			return nil, false
		}
		return applyHaving(data, spec)
	}
	return data, true
}

// explainRowidGroupMulti builds a rowid GROUP BY with several aggregates. The rowid supplies
// the group key directly, so no sorter is needed. Accumulators start at 8 plus the number of
// aggregates that read a column, and all of those aggregates share one input register.
func (db *DB) explainRowidGroupMulti(items []string, tab *Table, groupPart string,
	ordered, orderDesc bool, havingExpr string) ([][]Value, bool) {
	if len(items) < 2 {
		return nil, false
	}
	aggs, ok := parseGroupAggs(items[1:], tab)
	if !ok || len(aggs) == 0 {
		return nil, false
	}
	allCountStar := true
	for _, a := range aggs {
		if a.fn != "count" || a.col != -1 || a.distinct {
			allCountStar = false
		}
	}
	if allCountStar {
		return db.explainRowidCountStarMulti(aggs, tab, ordered, orderDesc, havingExpr)
	}
	// The library evaluates each distinct aggregate expression once and copies the
	// accumulator to every output that uses it.
	var unique []groupAgg
	var mapping []int
	index := map[string]int{}
	for _, a := range aggs {
		key := a.fn + ":" + strconv.Itoa(a.col) + ":" + strconv.FormatBool(a.distinct)
		if at, ok := index[key]; ok {
			mapping = append(mapping, at)
			continue
		}
		index[key] = len(unique)
		unique = append(unique, a)
		mapping = append(mapping, len(unique)-1)
	}
	inputCount, inputSteps, collCount, distinctCount := 0, 0, 0, 0
	var aggCols []int
	colSeen := map[int]bool{}
	for _, a := range unique {
		if a.col == rowidAggCol || (tab.RowidAlias >= 0 && a.col == tab.RowidAlias) {
			inputSteps++
		} else if a.col >= 0 {
			inputSteps++
			if !colSeen[a.col] {
				colSeen[a.col] = true
				inputCount++
				aggCols = append(aggCols, a.col)
			}
		}
		if a.fn == "min" || a.fn == "max" {
			collCount++
		}
		if a.distinct {
			distinctCount++
		}
	}
	rowidDistinct := false
	if len(unique) == 1 && unique[0].distinct && (unique[0].col == rowidAggCol ||
		(tab.RowidAlias >= 0 && unique[0].col == tab.RowidAlias)) {
		unique[0].distinct = false
		rowidDistinct = true
		distinctCount--
	}
	n := len(aggs)
	u := len(unique)
	accumBase := 8 + inputCount
	inputReg := accumBase + u
	collReg := inputReg + 1
	outBase := inputReg + 1
	if collCount > 0 {
		outBase++
	}
	if distinctCount > 0 && u > 1 {
		outBase++
	}
	steps := u + inputSteps + collCount + 3*distinctCount
	afterSteps := 14 + steps
	aggFinal := afterSteps + 10
	type run struct{ start, length, pos int }
	var runs []run
	for i := 0; i < n; {
		start := mapping[i]
		j := i
		for j+1 < n && mapping[j+1] == mapping[j]+1 {
			j++
		}
		runs = append(runs, run{start: start, length: j - i + 1, pos: i})
		i = j + 1
	}
	combinedCopy := len(aggCols) == 0 && len(runs) > 0 && runs[0].start == 0 && runs[0].pos == 0
	resultRow := aggFinal + u + 1 + len(runs)
	if combinedCopy {
		resultRow--
	}
	resetAddr := resultRow + 2
	halt := resultRow + 5 + distinctCount
	if rowidDistinct {
		halt++
	}
	txAddr := halt + 1
	width := scanWidth(tab, aggCols)
	scanOp, nextOp := "Rewind", "Next"
	groupKey := Text("k(1,B)")
	if orderDesc {
		scanOp, nextOp = "Last", "Prev"
		groupKey = Text("k(1,-B)")
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	noopP2 := int64(inputCount + 1)
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Noop", int64(distinctCount+1)+boolInt(rowidDistinct), noopP2, 0, Null(), 0, ""),
		row(2, "Integer", 0, 2, 0, Null(), 0, "r[2]=0; clear abort flag"),
		row(3, "Null", 0, 5, 5, Null(), 0, "r[5..5]=NULL"),
		row(4, "Gosub", 4, int64(resetAddr), 0, Null(), 0, ""),
		row(5, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(6, scanOp, 0, int64(afterSteps+4), 0, Null(), 0, ""),
		row(7, "Rowid", 0, 6, 0, Null(), 0, "r[6]="+tab.Name+".rowid"),
		row(8, "Compare", 5, 6, 1, groupKey, 0, "r[5] <-> r[6]"),
		row(9, "Jump", 10, 14, 10, Null(), 0, ""),
		row(10, "Gosub", 3, int64(aggFinal-2), 0, Null(), 0, "output one row of 1"),
		row(11, "Move", 6, 5, 1, Null(), 0, "r[5]=r[6]"),
		row(12, "IfPos", 2, int64(halt), 0, Null(), 0,
			"if r[2]>0 then r[2]-=0, goto "+strconv.Itoa(halt)+"; check abort flag"),
		row(13, "Gosub", 4, int64(resetAddr), 0, Null(), 0, "reset accumulator 1"),
	}
	addr := 14
	distinctSeen := 0
	for i, a := range unique {
		aggStart := addr
		block := 1
		if a.col >= 0 || a.col == rowidAggCol {
			block++
		}
		if a.distinct {
			block += 3
		}
		if a.fn == "min" || a.fn == "max" {
			block++
		}
		if a.col == rowidAggCol || (tab.RowidAlias >= 0 && a.col == tab.RowidAlias) {
			data = append(data, row(addr, "Rowid", 0, int64(inputReg), 0, Null(), 0,
				"r["+strconv.Itoa(inputReg)+"]="+tab.Name+".rowid"))
			addr++
		} else if a.col >= 0 {
			data = append(data, row(addr, "Column", 0, int64(a.col), int64(inputReg), Null(), 0,
				"r["+strconv.Itoa(inputReg)+"]= cursor 0 column "+strconv.Itoa(a.col)))
			addr++
		}
		if a.distinct {
			distinctSeen++
			data = append(data,
				row(addr, "Found", int64(distinctSeen), int64(aggStart+block), int64(inputReg), Int(1), 0,
					"key=r["+strconv.Itoa(inputReg)+"]"),
				row(addr+1, "MakeRecord", int64(inputReg), 1, int64(inputReg+1), Null(), 0,
					"r["+strconv.Itoa(inputReg+1)+"]=mkrec(r["+strconv.Itoa(inputReg)+"])"),
				row(addr+2, "IdxInsert", int64(distinctSeen), int64(inputReg+1), int64(inputReg), Int(1), 16,
					"key=r["+strconv.Itoa(inputReg+1)+"]"),
			)
			addr += 3
		}
		if a.fn == "min" || a.fn == "max" {
			collP1 := int64(collReg)
			if a.distinct {
				collP1++
			}
			data = append(data, row(addr, "CollSeq", collP1, 0, 0, Text("BINARY-8"), 0, ""))
			addr++
		}
		if a.fn == "count" && a.col == -1 {
			data = append(data, row(addr, "AggStep", 0, 0, int64(accumBase+i), Text("count(0)"), 0,
				"accum=r["+strconv.Itoa(accumBase+i)+"] step(r[0])"))
		} else {
			data = append(data, row(addr, "AggStep", 0, int64(inputReg), int64(accumBase+i), Text(a.fn+"(1)"), 1,
				"accum=r["+strconv.Itoa(accumBase+i)+"] step(r["+strconv.Itoa(inputReg)+"])"))
		}
		addr++
	}
	ifP1 := int64(1)
	if collCount > 0 {
		ifP1 = int64(collReg)
		if distinctCount > 0 {
			ifP1++
		}
	}
	data = append(data,
		row(addr, "If", ifP1, int64(addr+2), 0, Null(), 0, ""),
		row(addr+1, "Rowid", 0, 7, 0, Null(), 0, "r[7]="+tab.Name+".rowid"),
		row(addr+2, "Integer", 1, 1, 0, Null(), 0, "r[1]=1; indicate data in accumulator 1"),
		row(addr+3, nextOp, 0, 7, 0, Null(), 1, ""),
		row(addr+4, "Gosub", 3, int64(aggFinal-2), 0, Null(), 0, "output final row of 1"),
		row(addr+5, "Goto", 0, int64(halt), 0, Null(), 0, ""),
		row(addr+6, "Integer", 1, 2, 0, Null(), 0, "r[2]=1; set abort flag"),
		row(addr+7, "Return", 3, 0, 0, Null(), 0, ""),
		row(addr+8, "IfPos", 1, int64(aggFinal), 0, Null(), 0,
			"if r[1]>0 then r[1]-=0, goto "+strconv.Itoa(aggFinal)+"; Groupby result generator entry point 1"),
		row(addr+9, "Return", 3, 0, 0, Null(), 0, ""),
	)
	addr += 10
	for i, a := range unique {
		if a.fn == "count" && a.col == -1 {
			data = append(data, row(addr, "AggFinal", int64(accumBase+i), 0, 0, Text("count(0)"), 0,
				"accum=r["+strconv.Itoa(accumBase+i)+"] N=0"))
		} else {
			data = append(data, row(addr, "AggFinal", int64(accumBase+i), 1, 0, Text(a.fn+"(1)"), 0,
				"accum=r["+strconv.Itoa(accumBase+i)+"] N=1"))
		}
		addr++
	}
	startRun := 0
	if combinedCopy {
		length := runs[0].length
		data = append(data, row(addr, "Copy", 7, int64(outBase), int64(length), Null(), 0,
			"r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+length)+"]=r[7.."+strconv.Itoa(7+length)+"]"))
		addr++
		startRun = 1
	} else {
		data = append(data, row(addr, "Copy", 7, int64(outBase), 0, Null(), 0,
			"r["+strconv.Itoa(outBase)+"]=r[7]"))
		addr++
	}
	for _, r := range runs[startRun:] {
		dst := outBase + 1 + r.pos
		src := accumBase + r.start
		if r.length == 1 {
			data = append(data, row(addr, "Copy", int64(src), int64(dst), 0, Null(), 0,
				"r["+strconv.Itoa(dst)+"]=r["+strconv.Itoa(src)+"]"))
		} else {
			data = append(data, row(addr, "Copy", int64(src), int64(dst), int64(r.length-1), Null(), 0,
				"r["+strconv.Itoa(dst)+".."+strconv.Itoa(dst+r.length-1)+"]=r["+strconv.Itoa(src)+".."+strconv.Itoa(src+r.length-1)+"]"))
		}
		addr++
	}
	data = append(data,
		row(addr, "ResultRow", int64(outBase), int64(n+1), 0, Null(), 0,
			"output=r["+strconv.Itoa(outBase)+".."+strconv.Itoa(outBase+n)+"]"),
		row(addr+1, "Return", 3, 0, 0, Null(), 0, "end groupby result generator 1"),
		row(addr+2, "Null", 0, 7, int64(accumBase+u-1), Null(), 0,
			"r[7.."+strconv.Itoa(accumBase+u-1)+"]=NULL"),
	)
	addr += 3
	for i := 1; i <= distinctCount; i++ {
		data = append(data, row(addr, "OpenEphemeral", int64(i), 0, 0, Text("k(1,B)"), 0, "nColumn=0"))
		addr++
	}
	if rowidDistinct {
		data = append(data, row(addr, "Noop", 0, 0, 0, Null(), 0, ""))
		addr++
	}
	data = append(data,
		row(addr, "Integer", 0, 1, 0, Null(), 0, "r[1]=0; indicate accumulator 1 empty"),
		row(addr+1, "Return", 4, 0, 0, Null(), 0, ""),
		row(addr+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(addr+3, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"),
		row(addr+4, "Null", 0, 5, 5, Null(), 0, "r[5..5]=NULL"),
		row(addr+5, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	if ordered {
		data = shiftRowidGroupOrder(data, int64(n+3))
	}
	if havingExpr != "" {
		lhs, spec, ok := parseHavingExpr(havingExpr, tab)
		if !ok {
			return nil, false
		}
		at := -1
		for i, a := range unique {
			if a == lhs || (rowidDistinct && lhs.distinct && a.fn == lhs.fn && a.col == lhs.col) {
				at = i
				break
			}
		}
		if at < 0 {
			return nil, false
		}
		spec.accum = int64(accumBase) + int64(at)
		return applyHaving(data, spec)
	}
	return data, true
}

func (db *DB) explainRowidCountStarMulti(aggs []groupAgg, tab *Table, ordered, orderDesc bool, havingExpr string) ([][]Value, bool) {
	k := len(aggs)
	if k < 2 {
		return nil, false
	}
	accumBase := 8
	aggFinal := 25
	resultRow := 26 + k
	resetAddr := 28 + k
	halt := 31 + k
	txAddr := 32 + k
	scanOp, nextOp := "Rewind", "Next"
	groupKey := Text("k(1,B)")
	if orderDesc {
		scanOp, nextOp = "Last", "Prev"
		groupKey = Text("k(1,-B)")
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Noop", 1, 1, 0, Null(), 0, ""),
		row(2, "Integer", 0, 2, 0, Null(), 0, "r[2]=0; clear abort flag"),
		row(3, "Null", 0, 5, 5, Null(), 0, "r[5..5]=NULL"),
		row(4, "Gosub", 4, int64(resetAddr), 0, Null(), 0, ""),
		row(5, "OpenRead", 0, int64(tab.RootPage), 0, Text("0"), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(6, scanOp, 0, int64(19), 0, Null(), 0, ""),
		row(7, "Rowid", 0, 6, 0, Null(), 0, "r[6]="+tab.Name+".rowid"),
		row(8, "Compare", 5, 6, 1, groupKey, 0, "r[5] <-> r[6]"),
		row(9, "Jump", 10, 14, 10, Null(), 0, ""),
		row(10, "Gosub", 3, int64(aggFinal-2), 0, Null(), 0, "output one row of 1"),
		row(11, "Move", 6, 5, 1, Null(), 0, "r[5]=r[6]"),
		row(12, "IfPos", 2, int64(halt), 0, Null(), 0,
			"if r[2]>0 then r[2]-=0, goto "+strconv.Itoa(halt)+"; check abort flag"),
		row(13, "Gosub", 4, int64(resetAddr), 0, Null(), 0, "reset accumulator 1"),
		row(14, "AggStep", 0, 0, int64(accumBase), Text("count(0)"), 0,
			"accum=r["+strconv.Itoa(accumBase)+"] step(r[0])"),
		row(15, "If", 1, 17, 0, Null(), 0, ""),
		row(16, "Rowid", 0, 7, 0, Null(), 0, "r[7]="+tab.Name+".rowid"),
		row(17, "Integer", 1, 1, 0, Null(), 0, "r[1]=1; indicate data in accumulator 1"),
		row(18, nextOp, 0, 7, 0, Null(), 1, ""),
		row(19, "Gosub", 3, int64(aggFinal-2), 0, Null(), 0, "output final row of 1"),
		row(20, "Goto", 0, int64(halt), 0, Null(), 0, ""),
		row(21, "Integer", 1, 2, 0, Null(), 0, "r[2]=1; set abort flag"),
		row(22, "Return", 3, 0, 0, Null(), 0, ""),
		row(23, "IfPos", 1, int64(aggFinal), 0, Null(), 0,
			"if r[1]>0 then r[1]-=0, goto "+strconv.Itoa(aggFinal)+"; Groupby result generator entry point 1"),
		row(24, "Return", 3, 0, 0, Null(), 0, ""),
		row(25, "AggFinal", int64(accumBase), 0, 0, Text("count(0)"), 0,
			"accum=r["+strconv.Itoa(accumBase)+"] N=0"),
		row(26, "Copy", 7, 9, 1, Null(), 0, "r[9..10]=r[7..8]"),
	}
	for i := 1; i < k; i++ {
		data = append(data, row(26+i, "Copy", int64(accumBase), int64(10+i), 0, Null(), 0,
			"r["+strconv.Itoa(10+i)+"]=r["+strconv.Itoa(accumBase)+"]"))
	}
	data = append(data,
		row(resultRow, "ResultRow", 9, int64(k+1), 0, Null(), 0,
			"output=r[9.."+strconv.Itoa(9+k)+"]"),
		row(resultRow+1, "Return", 3, 0, 0, Null(), 0, "end groupby result generator 1"),
		row(resultRow+2, "Null", 0, 7, int64(accumBase), Null(), 0,
			"r[7.."+strconv.Itoa(accumBase)+"]=NULL"),
		row(resultRow+3, "Integer", 0, 1, 0, Null(), 0, "r[1]=0; indicate accumulator 1 empty"),
		row(resultRow+4, "Return", 4, 0, 0, Null(), 0, ""),
		row(resultRow+5, "Halt", 0, 0, 0, Null(), 0, ""),
		row(resultRow+6, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"),
		row(resultRow+7, "Null", 0, 5, 5, Null(), 0, "r[5..5]=NULL"),
		row(resultRow+8, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	if ordered {
		data = shiftRowidGroupOrder(data, int64(k+3))
	}
	if havingExpr != "" {
		lhs, spec, ok := parseHavingExpr(havingExpr, tab)
		if !ok || lhs.fn != "count" || lhs.col != -1 || lhs.distinct {
			return nil, false
		}
		spec.accum = int64(accumBase)
		return applyHaving(data, spec)
	}
	return data, true
}

// shiftRowidGroupOrder adds the Noop the library puts in front of a rowid GROUP BY when the
// ORDER BY matches the grouping key, and moves every address by one.
func shiftRowidGroupOrder(data [][]Value, noopP2 int64) [][]Value {
	out := make([][]Value, 0, len(data)+1)
	bump := func(s string) string {
		re := regexp.MustCompile(`goto ([0-9]+)`)
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			var n int
			fmt.Sscanf(m, "goto %d", &n)
			return "goto " + strconv.Itoa(n+1)
		})
		re = regexp.MustCompile(`Start at ([0-9]+)`)
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			var n int
			fmt.Sscanf(m, "Start at %d", &n)
			return "Start at " + strconv.Itoa(n+1)
		})
		return s
	}
	for i, r := range data {
		if len(r) < 8 {
			out = append(out, r)
			continue
		}
		nr := make([]Value, len(r))
		copy(nr, r)
		if i > 0 {
			nr[0] = Int(nr[0].Int + 1)
		}
		op := nr[1].Text(EncUTF8)
		switch op {
		case "Init", "Rewind", "Last", "Gosub", "IfPos", "Next", "Prev", "If", "SorterSort", "SorterNext":
			nr[3] = Int(nr[3].Int + 1)
		case "Found":
			nr[2] = Int(nr[2].Int + 1)
			nr[3] = Int(nr[3].Int + 1)
		case "IdxInsert", "OpenEphemeral":
			nr[2] = Int(nr[2].Int + 1)
		case "Goto":
			if nr[3].Int > 1 {
				nr[3] = Int(nr[3].Int + 1)
			}
		case "Jump":
			nr[2] = Int(nr[2].Int + 1)
			nr[3] = Int(nr[3].Int + 1)
			nr[4] = Int(nr[4].Int + 1)
		}
		nr[7] = Text(bump(nr[7].Text(EncUTF8)))
		if i == 1 && op == "Noop" {
			nr[2] = Int(nr[2].Int + 1)
		}
		out = append(out, nr)
	}
	noop := []Value{Int(1), Text("Noop"), Int(1), Int(noopP2), Int(0), Null(), Int(0), Text("")}
	return append(out[:1], append([][]Value{noop}, out[1:]...)...)
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// explainCountStar builds the instruction list of count(*) over a plain table or a derived table:
//
//	SELECT count(*) FROM t
//	0 Init 0 7; 1 OpenRead 1 <root> 0 1; 2 Count 1 1; 3 Close 1; 4 Copy 1 2;
//	5 ResultRow 2 1; 6 Halt; 7 Transaction; 8 Goto
//
//	SELECT count(*) FROM (SELECT b FROM t WHERE c > 5)
//	0 Init 0 12
//	1 Null 0 1 1 0                  r[1..1]=NULL
//	2 OpenRead 1 <root> 0 <width>
//	3 Rewind 1 <halt>
//	4 Column 1 <col> 2
//	5 Le 3 <next> 2 BINARY-8 81
//	6 AggStep 0 0 1 count(0)         accum=r[1] step(r[0])
//	7 Next 1 4 0 1
//	8 AggFinal 1 0 0 count(0)        accum=r[1] N=0
//	9 Copy 1 4 0                    r[4]=r[1]
//	10 ResultRow 4 1
//	11 Halt
//	12 Transaction
//	13 Integer 5 3
//	14 Goto
//
// The aggregate uses r[1], predicate columns share r[2], literals take r[3] upward, and the
// result register follows the literals. A derived table with no predicate uses the Count opcode
// on cursor 2 instead.
func (db *DB) explainTableAggregate(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tail := strings.TrimSpace(rest[fi+len(" FROM "):])
	havingExpr := ""
	if hi := indexFold(tail, " HAVING "); hi >= 0 {
		havingExpr = strings.TrimSpace(tail[hi+len(" HAVING "):])
		tail = strings.TrimSpace(tail[:hi])
	}
	if havingExpr != "" && indexFold(havingExpr, " ORDER BY ") >= 0 {
		return nil, false
	}
	if strings.HasPrefix(tail, "(") {
		if havingExpr != "" {
			return nil, false
		}
		depth := 0
		end := -1
		for i := 0; i < len(tail); i++ {
			switch tail[i] {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					end = i
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			return nil, false
		}
		trailing := strings.TrimSpace(tail[end+1:])
		if trailing != "" {
			if hasWordAt(trailing, 0, "AS") {
				trailing = strings.TrimSpace(trailing[len("AS"):])
			}
			if trailing == "" || strings.ContainsAny(trailing, " \t,()") {
				return nil, false
			}
		}
		inner := strings.TrimSpace(tail[1:end])
		if !hasWordAt(inner, 0, "SELECT") {
			return nil, false
		}
		innerRest := strings.TrimSpace(inner[len("SELECT"):])
		innerFrom := strings.Index(strings.ToUpper(innerRest), " FROM ")
		if innerFrom < 0 {
			return nil, false
		}
		innerCols := strings.TrimSpace(innerRest[:innerFrom])
		innerTail := strings.TrimSpace(innerRest[innerFrom+len(" FROM "):])
		innerTbl := innerTail
		innerWhere := ""
		if wi := indexFold(innerTail, " WHERE "); wi >= 0 {
			innerTbl = strings.TrimSpace(innerTail[:wi])
			innerWhere = strings.TrimSpace(innerTail[wi+len(" WHERE "):])
		}
		if innerTbl == "" || strings.ContainsAny(innerTbl, " \t,()") {
			return nil, false
		}
		// Map the inner output names back to the columns the outer aggregate arguments name.
		syntheticCols := colPart
		if innerCols != "*" {
			innerNames := map[string]string{}
			for _, item := range splitSQLList(innerCols) {
				fields := strings.Fields(strings.TrimSpace(item))
				if len(fields) == 1 {
					innerNames[foldName(strings.Trim(fields[0], `"`+"`"+`[]`))] = strings.Trim(fields[0], `"`+"`"+`[]`)
					continue
				}
				if len(fields) == 2 {
					innerNames[foldName(strings.Trim(fields[1], `"`+"`"+`[]`))] = strings.Trim(fields[0], `"`+"`"+`[]`)
					continue
				}
				if len(fields) == 3 && strings.EqualFold(fields[1], "AS") {
					innerNames[foldName(strings.Trim(fields[2], `"`+"`"+`[]`))] = strings.Trim(fields[0], `"`+"`"+`[]`)
					continue
				}
				return nil, false
			}
			var outer []string
			for _, item := range splitSQLList(colPart) {
				item = strings.TrimSpace(item)
				open := strings.Index(item, "(")
				if open <= 0 || !strings.HasSuffix(item, ")") {
					return nil, false
				}
				fn := strings.TrimSpace(item[:open])
				arg := strings.TrimSpace(item[open+1 : len(item)-1])
				actual, ok := innerNames[foldName(plainColumnName(arg))]
				if !ok {
					return nil, false
				}
				outer = append(outer, fn+"("+actual+")")
			}
			syntheticCols = strings.Join(outer, ", ")
		}
		synthetic := "SELECT " + syntheticCols + " FROM " + innerTbl
		if innerWhere != "" {
			synthetic += " WHERE " + innerWhere
		}
		data, ok := db.explainTableAggregate(synthetic)
		if !ok {
			return nil, false
		}
		for _, r := range data {
			if len(r) < 8 {
				continue
			}
			op := r[1].Text(EncUTF8)
			switch op {
			case "OpenRead", "Rewind", "Column", "Rowid", "Next", "SeekRowid", "SeekGE", "SeekGT", "SeekLE", "SeekLT":
				if r[2].Int == 0 {
					r[2] = Int(1)
				}
			}
			if c := r[7].Text(EncUTF8); strings.Contains(c, "cursor 0") {
				r[7] = Text(strings.ReplaceAll(c, "cursor 0", "cursor 1"))
			}
		}
		return data, true
	}
	tblPart := tail
	where := ""
	if wi := indexFold(tail, " WHERE "); wi >= 0 {
		tblPart = strings.TrimSpace(tail[:wi])
		where = strings.TrimSpace(tail[wi+len(" WHERE "):])
	}
	tableName, ok := groupTableName(tblPart)
	if !ok || tableName == "" {
		return nil, false
	}
	tab, err := db.Table(tableName)
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	type agg struct {
		fn       string
		col      int
		distinct bool
	}
	var aggs []agg
	for _, item := range splitSQLList(colPart) {
		item = strings.TrimSpace(item)
		open := strings.Index(item, "(")
		if open <= 0 || !strings.HasSuffix(item, ")") {
			return nil, false
		}
		fn := strings.ToLower(strings.TrimSpace(item[:open]))
		switch fn {
		case "count", "sum", "avg", "total", "min", "max":
		default:
			return nil, false
		}
		arg := strings.TrimSpace(item[open+1 : len(item)-1])
		distinct := false
		if len(arg) >= 9 && strings.EqualFold(arg[:9], "DISTINCT ") {
			distinct = true
			arg = strings.TrimSpace(arg[9:])
		}
		if fn == "count" && arg == "*" {
			if distinct {
				return nil, false
			}
			aggs = append(aggs, agg{fn: fn, col: -1})
			continue
		}
		if arg == "" || strings.ContainsAny(arg, " ,*()") {
			return nil, false
		}
		argName := plainColumnName(arg)
		col := -1
		if isRowidPseudo(argName) {
			col = rowidAggCol
		} else {
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(argName) {
					col = i
					break
				}
			}
		}
		if col == tab.RowidAlias {
			col = rowidAggCol
		}
		if col < 0 && col != rowidAggCol {
			return nil, false
		}
		aggs = append(aggs, agg{fn: fn, col: col, distinct: distinct})
	}
	if len(aggs) == 0 {
		return nil, false
	}
	origN := len(aggs)
	allCountStar := true
	for _, a := range aggs {
		if a.col != -1 {
			allCountStar = false
		}
	}
	if allCountStar && havingExpr == "" && origN == 1 {
		return nil, false
	}
	// C evaluates each distinct aggregate expression once and copies the
	// accumulator to every output that uses it.
	var unique []agg
	mapping := make([]int, origN)
	aggIndex := map[string]int{}
	for i, a := range aggs {
		key := a.fn + ":" + strconv.Itoa(a.col) + ":" + strconv.FormatBool(a.distinct)
		if at, ok := aggIndex[key]; ok {
			mapping[i] = at
			continue
		}
		aggIndex[key] = len(unique)
		unique = append(unique, a)
		mapping[i] = len(unique) - 1
	}
	aggs = unique
	type pred struct {
		col      int
		nullTest bool
		nullOp   string
		nullEq   bool
		opcode   string
		comment  string
		litOp    string
		litP1    int64
		litP4    Value
		litText  string
		litReg   int64
	}
	ops := []struct{ sql, opcode, comment string }{
		{">=", "Lt", "<"}, {"<=", "Gt", ">"}, {"<>", "Eq", "=="}, {"!=", "Eq", "=="},
		{"=", "Ne", "!="}, {">", "Le", "<="}, {"<", "Ge", ">="},
	}
	var preds []pred
	if where != "" {
		for _, part := range splitSQLAnd(where) {
			upper := strings.ToUpper(strings.TrimSpace(part))
			nullOp := ""
			nullEq := false
			nullLen := 0
			switch {
			case strings.HasSuffix(upper, " IS NOT NULL"):
				nullOp, nullEq, nullLen = "IsNull", true, len(" IS NOT NULL")
			case strings.HasSuffix(upper, " IS NULL"):
				nullOp, nullLen = "NotNull", len(" IS NULL")
			}
			if nullOp != "" {
				colName := strings.TrimSpace(strings.TrimSpace(part)[:len(strings.TrimSpace(part))-nullLen])
				if dot := strings.LastIndex(colName, "."); dot >= 0 {
					colName = colName[dot+1:]
				}
				colName = strings.Trim(colName, `"`+"`"+`[]`)
				col := -1
				for i, c := range tab.Columns {
					if foldName(c.Name) == foldName(colName) {
						col = i
						break
					}
				}
				if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
					return nil, false
				}
				preds = append(preds, pred{col: col, nullTest: true, nullOp: nullOp, nullEq: nullEq})
				continue
			}
			at := -1
			opcode, commentOp := "", ""
			opLen := 0
			for i := 0; i < len(part) && at < 0; i++ {
				for _, cand := range ops {
					if strings.HasPrefix(part[i:], cand.sql) {
						at, opcode, commentOp, opLen = i, cand.opcode, cand.comment, len(cand.sql)
						break
					}
				}
			}
			if at < 0 {
				return nil, false
			}
			colName := strings.TrimSpace(part[:at])
			raw := strings.TrimSpace(part[at+opLen:])
			if dot := strings.LastIndex(colName, "."); dot >= 0 {
				colName = colName[dot+1:]
			}
			colName = strings.Trim(colName, `"`+"`"+`[]`)
			if colName == "" || raw == "" || strings.ContainsAny(raw, " ()+") {
				return nil, false
			}
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(colName) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return nil, false
			}
			p := pred{col: col, opcode: opcode, comment: commentOp}
			if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' && !strings.Contains(raw[1:len(raw)-1], "'") {
				p.litOp = "String8"
				p.litP4 = Text(raw[1 : len(raw)-1])
				p.litText = raw
			} else {
				digits := strings.TrimPrefix(raw, "-")
				if digits == "" || strings.Trim(digits, "0123456789") != "" {
					return nil, false
				}
				v, err := strconv.ParseInt(raw, 10, 64)
				if err != nil || v < -1<<31 || v > 1<<31-1 {
					return nil, false
				}
				p.litOp = "Integer"
				p.litP1 = v
				p.litText = raw
			}
			preds = append(preds, p)
		}
	}
	n := len(aggs)
	litCount := 0
	for _, p := range preds {
		if !p.nullTest {
			litCount++
		}
	}
	inputCols := map[int]bool{}
	for _, a := range aggs {
		if a.col != -1 {
			inputCols[a.col] = true
		}
	}
	// A lone DISTINCT on a rowid is redundant. C keeps one prefix instruction but uses
	// Noop instead of an ephemeral index and skips the Found/IdxInsert probe.
	rowidDistinct := n == 1 && aggs[0].distinct && aggs[0].col == rowidAggCol
	if rowidDistinct {
		aggs[0].distinct = false
	}
	distinctCount := 0
	for _, a := range aggs {
		if a.distinct {
			distinctCount++
		}
	}
	prefixCount := distinctCount
	if rowidDistinct {
		prefixCount = 1
	}
	accumBase := int64(1 + len(inputCols))
	colReg := accumBase + int64(n)
	litBase := colReg + 1
	mkrecReg := litBase + int64(litCount)
	outBase := mkrecReg
	if len(inputCols) == 0 && litCount == 0 {
		outBase = colReg
	}
	if distinctCount > 0 {
		outBase++
	}
	width := scanWidth(tab, func() []int {
		var cols []int
		for _, a := range aggs {
			if a.col >= 0 {
				cols = append(cols, a.col)
			}
		}
		for _, p := range preds {
			cols = append(cols, p.col)
		}
		return cols
	}())
	start := 4 + prefixCount + 2*len(preds)
	addr := start
	for _, a := range aggs {
		if a.col == -1 {
			addr++
			continue
		}
		addr++
		if a.distinct {
			addr += 3
		}
		if a.fn == "min" || a.fn == "max" {
			addr++
		}
		addr++
	}
	nextAt := addr
	aggFinal := nextAt + 1
	type run struct{ start, length, pos int }
	var runs []run
	for i := 0; i < origN; {
		first := mapping[i]
		j := i
		for j+1 < origN && mapping[j+1] == mapping[j]+1 {
			j++
		}
		runs = append(runs, run{start: first, length: j - i + 1, pos: i})
		i = j + 1
	}
	copyAt := aggFinal + n
	resultAt := copyAt + len(runs)
	halt := resultAt + 1
	txAddr := halt + 1
	litAt := txAddr + 1
	gotoAddr := litAt + litCount
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	nullComment := "r[1.." + strconv.FormatInt(colReg-1, 10) + "]=NULL"
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Null", 0, 1, colReg-1, Null(), 0, nullComment),
	}
	if rowidDistinct {
		data = append(data, row(2, "Noop", 1, 0, 0, Null(), 0, ""))
	} else {
		for i := 0; i < distinctCount; i++ {
			data = append(data, row(2+i, "OpenEphemeral", int64(i+1), 0, 0, Text("k(1,B)"), 0, "nColumn=0"))
		}
	}
	openAt := 2 + prefixCount
	data = append(data,
		row(openAt, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(openAt+1, "Rewind", 0, int64(aggFinal), 0, Null(), 0, ""),
	)
	litReg := litBase
	for i, p := range preds {
		a := 4 + prefixCount + 2*i
		if p.nullTest {
			data = append(data, row(a, "Column", 0, int64(p.col), colReg, Null(), 128,
				"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)))
			sym := "!="
			if p.nullEq {
				sym = "=="
			}
			data = append(data, row(a+1, p.nullOp, colReg, int64(nextAt), 0, Null(), 0,
				"if r["+strconv.FormatInt(colReg, 10)+"]"+sym+"NULL goto "+strconv.Itoa(nextAt)))
			continue
		}
		data = append(data, row(a, "Column", 0, int64(p.col), colReg, Null(), 0,
			"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)))
		p5 := int64(81)
		if tab.Columns[p.col].affinity == affText {
			p5 = 82
		}
		preds[i].litReg = litReg
		data = append(data, row(a+1, p.opcode, litReg, int64(nextAt), colReg, Text("BINARY-8"), p5,
			"if r["+strconv.FormatInt(colReg, 10)+"]"+p.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(nextAt)))
		litReg++
	}
	addr = start
	distinctSeen := 0
	for i, a := range aggs {
		accum := accumBase + int64(i)
		if a.col == -1 {
			data = append(data, row(addr, "AggStep", 0, 0, accum, Text("count(0)"), 0,
				"accum=r["+strconv.FormatInt(accum, 10)+"] step(r[0])"))
			addr++
			continue
		}
		if a.col == rowidAggCol {
			data = append(data, row(addr, "Rowid", 0, colReg, 0, Null(), 0,
				"r["+strconv.FormatInt(colReg, 10)+"]="+tab.Name+".rowid"))
		} else {
			data = append(data, row(addr, "Column", 0, int64(a.col), colReg, Null(), 0,
				"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(a.col)))
		}
		addr++
		if a.distinct {
			distinctSeen++
			foundTarget := addr + 4
			if a.fn == "min" || a.fn == "max" {
				foundTarget++
			}
			data = append(data,
				row(addr, "Found", int64(distinctSeen), int64(foundTarget), colReg, Int(1), 0,
					"key=r["+strconv.FormatInt(colReg, 10)+"]"),
				row(addr+1, "MakeRecord", colReg, 1, mkrecReg, Null(), 0,
					"r["+strconv.FormatInt(mkrecReg, 10)+"]=mkrec(r["+strconv.FormatInt(colReg, 10)+"])"),
				row(addr+2, "IdxInsert", int64(distinctSeen), mkrecReg, colReg, Int(1), 16,
					"key=r["+strconv.FormatInt(mkrecReg, 10)+"]"),
			)
			addr += 3
		}
		if a.fn == "min" || a.fn == "max" {
			data = append(data, row(addr, "CollSeq", 0, 0, 0, Text("BINARY-8"), 0, ""))
			addr++
		}
		data = append(data, row(addr, "AggStep", 0, colReg, accum, Text(a.fn+"(1)"), 1,
			"accum=r["+strconv.FormatInt(accum, 10)+"] step(r["+strconv.FormatInt(colReg, 10)+"])"))
		addr++
	}
	data = append(data, row(nextAt, "Next", 0, int64(4+prefixCount), 0, Null(), 1, ""))
	for i, a := range aggs {
		accum := accumBase + int64(i)
		if a.col == -1 {
			data = append(data, row(aggFinal+i, "AggFinal", accum, 0, 0, Text("count(0)"), 0,
				"accum=r["+strconv.FormatInt(accum, 10)+"] N=0"))
			continue
		}
		data = append(data, row(aggFinal+i, "AggFinal", accum, 1, 0, Text(a.fn+"(1)"), 0,
			"accum=r["+strconv.FormatInt(accum, 10)+"] N=1"))
	}
	for _, r := range runs {
		dst := outBase + int64(r.pos)
		src := accumBase + int64(r.start)
		if r.length == 1 {
			data = append(data, row(copyAt, "Copy", src, dst, 0, Null(), 0,
				"r["+strconv.FormatInt(dst, 10)+"]=r["+strconv.FormatInt(src, 10)+"]"))
		} else {
			data = append(data, row(copyAt, "Copy", src, dst, int64(r.length-1), Null(), 0,
				"r["+strconv.FormatInt(dst, 10)+".."+strconv.FormatInt(dst+int64(r.length)-1, 10)+
					"]=r["+strconv.FormatInt(src, 10)+".."+strconv.FormatInt(src+int64(r.length)-1, 10)+"]"))
		}
		copyAt++
	}
	out := "output=r[" + strconv.Itoa(int(outBase)) + "]"
	if origN > 1 {
		out = "output=r[" + strconv.Itoa(int(outBase)) + ".." + strconv.Itoa(int(outBase)+origN-1) + "]"
	}
	data = append(data,
		row(resultAt, "ResultRow", outBase, int64(origN), 0, Null(), 0, out),
		row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
	)
	lit := litAt
	for _, p := range preds {
		if p.nullTest {
			continue
		}
		if p.litOp == "String8" {
			data = append(data, row(lit, "String8", 0, p.litReg, 0, p.litP4, 0,
				"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
		} else {
			data = append(data, row(lit, "Integer", p.litP1, p.litReg, 0, Null(), 0,
				"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
		}
		lit++
	}
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	if havingExpr != "" {
		lhs, spec, ok := parseHavingExpr(havingExpr, tab)
		if !ok {
			return nil, false
		}
		lhsCol := lhs.col
		if tab.RowidAlias >= 0 && lhsCol == tab.RowidAlias {
			lhsCol = rowidAggCol
		}
		at := -1
		for i, a := range aggs {
			if a.fn == lhs.fn && a.col == lhsCol &&
				(a.distinct == lhs.distinct || rowidDistinct && lhs.distinct) {
				at = i
				break
			}
		}
		if at < 0 {
			return nil, false
		}
		spec.accum = accumBase + int64(at)
		return applyHaving(data, spec)
	}
	return data, true
}

// explainCountStar builds the instruction list of count(*) over a plain table or a derived table:
//
//	SELECT count(*) FROM t
//	0 Init 0 7; 1 OpenRead 1 <root> 0 1; 2 Count 1 1; 3 Close 1; 4 Copy 1 2;
//	5 ResultRow 2 1; 6 Halt; 7 Transaction; 8 Goto
//
//	SELECT count(*) FROM (SELECT b FROM t WHERE c > 5)
//	0 Init 0 12
//	1 Null 0 1 1 0                  r[1..1]=NULL
//	2 OpenRead 1 <root> 0 <width>
//	3 Rewind 1 <halt>
//	4 Column 1 <col> 2
//	5 Le 3 <next> 2 BINARY-8 81
//	6 AggStep 0 0 1 count(0)         accum=r[1] step(r[0])
//	7 Next 1 4 0 1
//	8 AggFinal 1 0 0 count(0)        accum=r[1] N=0
//	9 Copy 1 4 0                    r[4]=r[1]
//	10 ResultRow 4 1
//	11 Halt
//	12 Transaction
//	13 Integer 5 3
//	14 Goto
//
// The aggregate uses r[1], predicate columns share r[2], literals take r[3] upward, and the
// result register follows the literals. A derived table with no predicate uses the Count opcode
// on cursor 2 instead.
func (db *DB) explainCountStar(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	target := strings.TrimSpace(rest[fi+len(" FROM "):])
	if strings.ReplaceAll(strings.ToLower(colPart), " ", "") != "count(*)" {
		return nil, false
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	// A plain table count uses the Count opcode.
	if !strings.HasPrefix(target, "(") {
		tableName, ok := groupTableName(target)
		if !ok || tableName == "" {
			return nil, false
		}
		tab, err := db.Table(tableName)
		if err != nil || tab == nil || tab.Virtual {
			return nil, false
		}
		if indexes, err := db.Indexes(); err == nil {
			for _, ix := range indexes {
				if foldName(ix.TblName) == foldName(tab.Name) {
					return nil, false
				}
			}
		}
		return [][]Value{
			row(0, "Init", 0, 7, 0, Null(), 0, "Start at 7"),
			row(1, "OpenRead", 1, int64(tab.RootPage), 0, Text("1"), 0,
				"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0"),
			row(2, "Count", 1, 1, 0, Null(), 0, "r[1]=count()"),
			row(3, "Close", 1, 0, 0, Null(), 0, ""),
			row(4, "Copy", 1, 2, 0, Null(), 0, "r[2]=r[1]"),
			row(5, "ResultRow", 2, 1, 0, Null(), 0, "output=r[2]"),
			row(6, "Halt", 0, 0, 0, Null(), 0, ""),
			row(7, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"),
			row(8, "Goto", 0, 1, 0, Null(), 0, ""),
		}, true
	}
	// Find the matching parenthesis and ignore a trailing alias.
	depth := 0
	end := -1
	for i := 0; i < len(target); i++ {
		switch target[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return nil, false
	}
	inner := strings.TrimSpace(target[1:end])
	trailing := strings.TrimSpace(target[end+1:])
	if trailing != "" {
		if hasWordAt(trailing, 0, "AS") {
			trailing = strings.TrimSpace(trailing[len("AS"):])
		}
		if trailing == "" || strings.ContainsAny(trailing, " \t,()") {
			return nil, false
		}
	}
	if !hasWordAt(inner, 0, "SELECT") {
		return nil, false
	}
	innerRest := strings.TrimSpace(inner[len("SELECT"):])
	innerFrom := strings.Index(strings.ToUpper(innerRest), " FROM ")
	if innerFrom < 0 {
		return nil, false
	}
	innerCols := strings.TrimSpace(innerRest[:innerFrom])
	tail := strings.TrimSpace(innerRest[innerFrom+len(" FROM "):])
	wi := indexFold(tail, " WHERE ")
	tblPart := tail
	where := ""
	if wi >= 0 {
		tblPart = strings.TrimSpace(tail[:wi])
		where = strings.TrimSpace(tail[wi+len(" WHERE "):])
	}
	if innerCols == "" || tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	if where == "" {
		// The library counts the derived table's b-tree directly.
		return [][]Value{
			row(0, "Init", 0, 7, 0, Null(), 0, "Start at 7"),
			row(1, "OpenRead", 2, int64(tab.RootPage), 0, Text("1"), 0,
				"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0"),
			row(2, "Count", 2, 1, 0, Null(), 0, "r[1]=count()"),
			row(3, "Close", 2, 0, 0, Null(), 0, ""),
			row(4, "Copy", 1, 2, 0, Null(), 0, "r[2]=r[1]"),
			row(5, "ResultRow", 2, 1, 0, Null(), 0, "output=r[2]"),
			row(6, "Halt", 0, 0, 0, Null(), 0, ""),
			row(7, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"),
			row(8, "Goto", 0, 1, 0, Null(), 0, ""),
		}, true
	}
	type pred struct {
		col      int
		nullTest bool
		nullOp   string
		nullEq   bool
		opcode   string
		comment  string
		litOp    string
		litP1    int64
		litP4    Value
		litText  string
		litReg   int64
	}
	ops := []struct{ sql, opcode, comment string }{
		{">=", "Lt", "<"}, {"<=", "Gt", ">"}, {"<>", "Eq", "=="}, {"!=", "Eq", "=="},
		{"=", "Ne", "!="}, {">", "Le", "<="}, {"<", "Ge", ">="},
	}
	var preds []pred
	for _, part := range splitSQLAnd(where) {
		upper := strings.ToUpper(strings.TrimSpace(part))
		nullOp := ""
		nullEq := false
		nullLen := 0
		switch {
		case strings.HasSuffix(upper, " IS NOT NULL"):
			nullOp, nullEq, nullLen = "IsNull", true, len(" IS NOT NULL")
		case strings.HasSuffix(upper, " IS NULL"):
			nullOp, nullLen = "NotNull", len(" IS NULL")
		}
		if nullOp != "" {
			colName := strings.TrimSpace(strings.TrimSpace(part)[:len(strings.TrimSpace(part))-nullLen])
			if dot := strings.LastIndex(colName, "."); dot >= 0 {
				colName = colName[dot+1:]
			}
			colName = strings.Trim(colName, `"`+"`"+`[]`)
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(colName) {
					col = i
					break
				}
			}
			if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
				return nil, false
			}
			preds = append(preds, pred{col: col, nullTest: true, nullOp: nullOp, nullEq: nullEq})
			continue
		}
		at := -1
		opcode, commentOp := "", ""
		opLen := 0
		for i := 0; i < len(part) && at < 0; i++ {
			for _, cand := range ops {
				if strings.HasPrefix(part[i:], cand.sql) {
					at, opcode, commentOp, opLen = i, cand.opcode, cand.comment, len(cand.sql)
					break
				}
			}
		}
		if at < 0 {
			return nil, false
		}
		colName := strings.TrimSpace(part[:at])
		raw := strings.TrimSpace(part[at+opLen:])
		if dot := strings.LastIndex(colName, "."); dot >= 0 {
			colName = colName[dot+1:]
		}
		colName = strings.Trim(colName, `"`+"`"+`[]`)
		if colName == "" || raw == "" || strings.ContainsAny(raw, " ()+") {
			return nil, false
		}
		col := -1
		for i, c := range tab.Columns {
			if foldName(c.Name) == foldName(colName) {
				col = i
				break
			}
		}
		if col < 0 || col == tab.RowidAlias || tab.Columns[col].Collate != "" {
			return nil, false
		}
		p := pred{col: col, opcode: opcode, comment: commentOp}
		if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' && !strings.Contains(raw[1:len(raw)-1], "'") {
			p.litOp = "String8"
			p.litP4 = Text(raw[1 : len(raw)-1])
			p.litText = raw
		} else {
			digits := strings.TrimPrefix(raw, "-")
			if digits == "" || strings.Trim(digits, "0123456789") != "" {
				return nil, false
			}
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || v < -1<<31 || v > 1<<31-1 {
				return nil, false
			}
			p.litOp = "Integer"
			p.litP1 = v
			p.litText = raw
		}
		preds = append(preds, p)
	}
	if len(preds) == 0 {
		return nil, false
	}
	litCount := 0
	for i := range preds {
		if !preds[i].nullTest {
			litCount++
		}
	}
	outReg := int64(3 + litCount)
	width := scanWidth(tab, func() []int {
		var cols []int
		for _, p := range preds {
			cols = append(cols, p.col)
		}
		return cols
	}())
	nextAt := 5 + 2*len(preds)
	halt := 9 + 2*len(preds)
	txAddr := 10 + 2*len(preds)
	litAt := txAddr + 1
	gotoAddr := litAt + litCount
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Null", 0, 1, 1, Null(), 0, "r[1..1]=NULL"),
		row(2, "OpenRead", 1, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(3, "Rewind", 1, int64(6+2*len(preds)), 0, Null(), 0, ""),
	}
	litReg := int64(3)
	for i, p := range preds {
		a := 4 + 2*i
		if p.nullTest {
			data = append(data, row(a, "Column", 1, int64(p.col), 2, Null(), 128,
				"r[2]= cursor 1 column "+strconv.Itoa(p.col)))
			sym := "!="
			if p.nullEq {
				sym = "=="
			}
			data = append(data, row(a+1, p.nullOp, 2, int64(nextAt), 0, Null(), 0,
				"if r[2]"+sym+"NULL goto "+strconv.Itoa(nextAt)))
			continue
		}
		data = append(data, row(a, "Column", 1, int64(p.col), 2, Null(), 0,
			"r[2]= cursor 1 column "+strconv.Itoa(p.col)))
		p5 := int64(81)
		if tab.Columns[p.col].affinity == affText {
			p5 = 82
		}
		preds[i].litReg = litReg
		data = append(data, row(a+1, p.opcode, litReg, int64(nextAt), 2, Text("BINARY-8"), p5,
			"if r[2]"+p.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(nextAt)))
		litReg++
	}
	data = append(data,
		row(4+2*len(preds), "AggStep", 0, 0, 1, Text("count(0)"), 0, "accum=r[1] step(r[0])"),
		row(nextAt, "Next", 1, 4, 0, Null(), 1, ""),
		row(6+2*len(preds), "AggFinal", 1, 0, 0, Text("count(0)"), 0, "accum=r[1] N=0"),
		row(7+2*len(preds), "Copy", 1, outReg, 0, Null(), 0, "r["+strconv.FormatInt(outReg, 10)+"]=r[1]"),
		row(8+2*len(preds), "ResultRow", outReg, 1, 0, Null(), 0, "output=r["+strconv.FormatInt(outReg, 10)+"]"),
		row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
	)
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	lit := litAt
	for _, p := range preds {
		if p.nullTest {
			continue
		}
		if p.litOp == "String8" {
			data = append(data, row(lit, "String8", 0, p.litReg, 0, p.litP4, 0,
				"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
		} else {
			data = append(data, row(lit, "Integer", p.litP1, p.litReg, 0, Null(), 0,
				"r["+strconv.FormatInt(p.litReg, 10)+"]="+p.litText))
		}
		lit++
	}
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainDerivedScan builds the instruction list of SELECT <columns> FROM (<plain scan>), which the
// library flattens into the outer query. The inner table takes cursor 1 because the derived table is
// the outer query's first relation, and the outer projection reads the inner columns, including an
// alias or the rowid alias:
//
//	0 Init         0 <transaction>
//	1 OpenRead     1 <root> 0 <width>    root=<root> iDb=0; <table>
//	2 Rewind       1 <halt>                                    (or Integer and SeekRowid)
//	3 Column       1 <column> <register>
//	  ResultRow    <first> <ncol>
//	  Next         1 3 0 1
//	  Halt
//	  Transaction  0 0 1 0               1  usesStmtJournal=0
//	  Goto         0 1
//
// The outer query must be a plain projection of the derived columns, and the inner query a plain
// scan of one table, optionally with a rowid equality. The inner table must have no index, because
// an index would change the plan the flattening produces.
func (db *DB) explainDerivedScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false
	}
	outerCols := strings.TrimSpace(rest[:fi])
	from := strings.TrimSpace(rest[fi+len(" FROM "):])
	if !strings.HasPrefix(from, "(") {
		return nil, false
	}
	depth := 0
	end := -1
	for i := 0; i < len(from); i++ {
		switch from[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return nil, false
	}
	inner := strings.TrimSpace(from[1:end])
	trailing := strings.TrimSpace(from[end+1:])
	alias := ""
	if trailing != "" {
		if hasWordAt(trailing, 0, "AS") {
			trailing = strings.TrimSpace(trailing[len("AS"):])
		}
		if trailing == "" || strings.ContainsAny(trailing, " \t,()") {
			return nil, false
		}
		alias = strings.Trim(trailing, `"`+"`"+`[]`)
	}
	if strings.Contains(strings.ToUpper(inner), " FROM (") {
		return nil, false
	}
	type innerCol struct {
		col  int
		name string
	}
	// A derived table that is a filtered plain scan is a coroutine-free flattened subplan. The
	// library opens the table on cursor 1 instead of 0 and keeps the same registers. The outer
	// projection may name any of the inner columns in any order.
	if strings.Contains(strings.ToUpper(inner), " WHERE ") {
		rest := strings.TrimSpace(inner[len("SELECT"):])
		fi := strings.Index(strings.ToUpper(rest), " FROM ")
		if fi >= 0 {
			colPart := strings.TrimSpace(rest[:fi])
			tail := strings.TrimSpace(rest[fi+len(" FROM "):])
			wi := indexFold(tail, " WHERE ")
			if wi > 0 {
				tblPart := strings.TrimSpace(tail[:wi])
				where := strings.TrimSpace(tail[wi+len(" WHERE "):])
				tab, _, _, src, names, ok := parseDerivedInner(db, "SELECT "+colPart+" FROM "+tblPart)
				if ok {
					var innerCols []innerCol
					for i, c := range src {
						innerCols = append(innerCols, innerCol{col: c, name: names[i]})
					}
					resolve := func(ref string) (int, bool) {
						ref = strings.TrimSpace(ref)
						if dot := strings.Index(ref, "."); dot >= 0 {
							if alias == "" || !strings.EqualFold(strings.Trim(ref[:dot], `"`+"`"+`[]`), alias) {
								return 0, false
							}
							ref = ref[dot+1:]
						}
						ref = strings.Trim(ref, `"`+"`"+`[]`)
						at := -1
						for i, ic := range innerCols {
							if foldName(ic.name) == foldName(ref) {
								if at >= 0 {
									return 0, false
								}
								at = i
							}
						}
						if at < 0 {
							return 0, false
						}
						return at, true
					}
					var out []int
					if outerCols == "*" {
						for i := range innerCols {
							out = append(out, i)
						}
					} else {
						for _, ref := range strings.Split(outerCols, ",") {
							at, ok := resolve(ref)
							if !ok {
								return nil, false
							}
							out = append(out, at)
						}
					}
					var projected []string
					for _, i := range out {
						projected = append(projected, tab.Columns[innerCols[i].col].Name)
					}
					innerSQL := "SELECT " + strings.Join(projected, ", ") + " FROM " + tblPart + " WHERE " + where
					if data, ok := db.explainFilteredScan(innerSQL); ok {
						for _, r := range data {
							if len(r) < 8 {
								continue
							}
							op := r[1].Text(EncUTF8)
							switch op {
							case "OpenRead", "Rewind", "Column", "Rowid", "Next", "SeekRowid", "SeekGE", "SeekGT", "SeekLE", "SeekLT":
								if r[2].Int == 0 {
									r[2] = Int(1)
								}
							}
							if c := r[7].Text(EncUTF8); strings.Contains(c, "cursor 0") {
								r[7] = Text(strings.ReplaceAll(c, "cursor 0", "cursor 1"))
							}
						}
						return data, true
					}
				}
			}
		}
	}
	var innerCols []innerCol
	tab, hasKey, key, src, names, ok := parseDerivedInner(db, inner)
	if !ok {
		return nil, false
	}
	for i, c := range src {
		innerCols = append(innerCols, innerCol{col: c, name: names[i]})
	}
	// Resolve the outer projection against the inner output names.
	resolve := func(ref string) (int, bool) {
		ref = strings.TrimSpace(ref)
		if dot := strings.Index(ref, "."); dot >= 0 {
			if alias == "" || !strings.EqualFold(strings.Trim(ref[:dot], `"`+"`"+`[]`), alias) {
				return 0, false
			}
			ref = ref[dot+1:]
		}
		ref = strings.Trim(ref, `"`+"`"+`[]`)
		at := -1
		for i, ic := range innerCols {
			if foldName(ic.name) == foldName(ref) {
				if at >= 0 {
					return 0, false
				}
				at = i
			}
		}
		if at < 0 {
			return 0, false
		}
		return at, true
	}
	var out []int
	if outerCols == "*" {
		for i := range innerCols {
			out = append(out, i)
		}
	} else {
		for _, ref := range strings.Split(outerCols, ",") {
			at, ok := resolve(ref)
			if !ok {
				return nil, false
			}
			out = append(out, at)
		}
	}
	var cols []int
	for _, i := range out {
		cols = append(cols, innerCols[i].col)
	}
	ncol := len(cols)
	width := scanWidth(tab, cols)
	first := int64(1)
	if hasKey {
		first = 2
	}
	halt := 5 + ncol
	txAddr := halt + 1
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 1, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
	}
	addr := 2
	if hasKey {
		data = append(data, row(addr, "Integer", key, 1, 0, Null(), 0, "r[1]="+strconv.FormatInt(key, 10)))
		addr++
		data = append(data, row(addr, "SeekRowid", 1, int64(halt), 1, Null(), 0, "intkey=r[1]"))
		addr++
	} else {
		data = append(data, row(addr, "Rewind", 1, int64(halt), 0, Null(), 0, ""))
		addr++
	}
	for _, c := range cols {
		reg := first
		first++
		if c == tab.RowidAlias {
			data = append(data, row(addr, "Rowid", 1, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			addr++
			continue
		}
		data = append(data, row(addr, "Column", 1, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		addr++
	}
	lastReg := first - 1
	outComment := "output=r[" + strconv.FormatInt(first-int64(ncol), 10) + "]"
	if ncol > 1 {
		outComment = "output=r[" + strconv.FormatInt(first-int64(ncol), 10) + ".." + strconv.FormatInt(lastReg, 10) + "]"
	}
	data = append(data, row(addr, "ResultRow", first-int64(ncol), int64(ncol), 0, Null(), 0, outComment))
	addr++
	if !hasKey {
		data = append(data, row(addr, "Next", 1, 3, 0, Null(), 1, ""))
		addr++
	}
	data = append(data, row(addr, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// parseDerivedInner parses the plain scan inside a derived table, returning the table, an optional
// rowid equality, the selected columns and their output names.
func parseDerivedInner(db *DB, inner string) (*Table, bool, int64, []int, []string, bool) {
	if !hasWordAt(inner, 0, "SELECT") {
		return nil, false, 0, nil, nil, false
	}
	rest := strings.TrimSpace(inner[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false, 0, nil, nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM "):])
	hasKey := false
	var key int64
	if wi := strings.Index(strings.ToUpper(tblPart), " WHERE "); wi >= 0 {
		where := strings.TrimSpace(tblPart[wi+len(" WHERE "):])
		tblPart = strings.TrimSpace(tblPart[:wi])
		eq := strings.Index(where, "=")
		if eq < 0 {
			return nil, false, 0, nil, nil, false
		}
		name := strings.ToLower(strings.Trim(strings.TrimSpace(where[:eq]), `"`+"`"+`[]`))
		if name != "rowid" && name != "_rowid_" && name != "oid" {
			return nil, false, 0, nil, nil, false
		}
		rhs := strings.TrimSpace(where[eq+1:])
		digits := strings.TrimPrefix(rhs, "-")
		if digits == "" || strings.Trim(digits, "0123456789") != "" {
			return nil, false, 0, nil, nil, false
		}
		v, err := strconv.ParseInt(rhs, 10, 64)
		if err != nil || v < -1<<31 || v > 1<<31-1 {
			return nil, false, 0, nil, nil, false
		}
		hasKey, key = true, v
	}
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false, 0, nil, nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false, 0, nil, nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false, 0, nil, nil, false
			}
		}
	}
	var src []int
	var names []string
	if colPart == "*" {
		for i, c := range tab.Columns {
			src = append(src, i)
			names = append(names, c.Name)
		}
	} else {
		for _, item := range strings.Split(colPart, ",") {
			fields := strings.Fields(strings.TrimSpace(item))
			if len(fields) == 0 || len(fields) > 3 {
				return nil, false, 0, nil, nil, false
			}
			colName := strings.Trim(fields[0], `"`+"`"+`[]`)
			outName := colName
			if len(fields) == 3 && strings.EqualFold(fields[1], "AS") {
				outName = strings.Trim(fields[2], `"`+"`"+`[]`)
			} else if len(fields) == 2 {
				outName = strings.Trim(fields[1], `"`+"`"+`[]`)
			} else if len(fields) == 3 {
				return nil, false, 0, nil, nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(colName) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false, 0, nil, nil, false
			}
			src = append(src, at)
			names = append(names, outName)
		}
	}
	return tab, hasKey, key, src, names, true
}

// explainRowidNullTest builds the instruction list of a rowid IS NULL or
// IS NOT NULL test. The rowid is never NULL, so the C library loads 0 or 1 into
// r[1] and guards the scan with IfNot; the output registers start at r[2].
func (db *DB) explainRowidNullTest(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	upper := strings.ToUpper(where)
	notNull := false
	var keyName string
	switch {
	case strings.HasSuffix(upper, " IS NOT NULL"):
		keyName = strings.TrimSpace(where[:len(where)-len(" IS NOT NULL")])
		notNull = true
	case strings.HasSuffix(upper, " IS NULL"):
		keyName = strings.TrimSpace(where[:len(where)-len(" IS NULL")])
	default:
		return nil, false
	}
	keyName = strings.Trim(keyName, `"`+"`"+`[]`)
	if keyName == "" || strings.ContainsAny(keyName, " \t.()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || len(tab.Columns) == 0 || tab.Virtual {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	rowidName := foldName(keyName) == "rowid" || foldName(keyName) == "_rowid_" || foldName(keyName) == "oid"
	if tab.RowidAlias >= 0 && foldName(keyName) == foldName(tab.Columns[tab.RowidAlias].Name) {
		rowidName = true
	}
	if !rowidName {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	ncol := len(src)
	width := scanWidth(tab, src)
	resultAt := 4 + ncol
	nextAt := resultAt + 1
	halt := nextAt + 1
	txAddr := halt + 1
	intAt := txAddr + 1
	gotoAddr := intAt + 1
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "IfNot", 1, int64(halt), 1, Null(), 0, ""),
		row(2, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(3, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
	}
	for i, c := range src {
		reg := int64(2 + i)
		if c == tab.RowidAlias {
			data = append(data, row(4+i, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			continue
		}
		data = append(data, row(4+i, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	out := "output=r[2]"
	if ncol > 1 {
		out = "output=r[2.." + strconv.Itoa(ncol+1) + "]"
	}
	flag := int64(0)
	if notNull {
		flag = 1
	}
	data = append(data,
		row(resultAt, "ResultRow", 2, int64(ncol), 0, Null(), 0, out),
		row(nextAt, "Next", 0, 4, 0, Null(), 1, ""),
		row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
		row(intAt, "Integer", flag, 1, 0, Null(), 0, "r[1]="+strconv.FormatInt(flag, 10)),
		row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	return data, true
}

// explainNullTestScan builds the instruction list of a plain scan with a single IS NULL or
// IS NOT NULL predicate:
//
//	0 Init         0 <transaction>
//	1 OpenRead     0 <root> 0 <width>
//	2 Rewind       0 <halt>
//	3 Column       0 <column> 1 128        r[1]= cursor 0 column <column>
//	4 NotNull      1 <next> 0              if r[1]!=NULL goto <next>   (IS NULL)
//	  IsNull       1 <next> 0              if r[1]==NULL goto <next>   (IS NOT NULL)
//	5 Column       0 <column> <2+i>
//	  ResultRow    2 <ncol>
//	  Next         0 3 0                   1
//	  Halt
//	  Transaction  0 0 1 0                  1  usesStmtJournal=0
//	  Goto         0 1
//
// The predicate column uses one register, so the outputs start at r[2]. An index on the table, a
// rowid predicate, or a second condition falls back to the sketch.
// explainIndexNullScan builds the covering-index scan for a single IS NULL or
// IS NOT NULL predicate on a non-leading index column.
func (db *DB) explainIndexNullScan(tab *Table, idx *Index, predCol int, src []int, notNull bool, hasLimit bool, limitVal int64, hasOffset bool, offsetVal int64, hasOrder bool, orderN int, orderReverse bool) ([][]Value, bool) {
	pos := -1
	for i, name := range idx.Columns {
		if foldName(name) == foldName(tab.Columns[predCol].Name) {
			pos = i
			break
		}
	}
	if pos <= 0 {
		return nil, false
	}
	ncol := len(src)
	if ncol == 0 {
		return nil, false
	}
	idxCur := int64(1)
	headExtra := 0
	if hasOrder {
		idxCur = 2
		headExtra = 1
	}
	limitZero := hasLimit && limitVal == 0
	extraHead := 0
	regShift := 0
	if hasLimit {
		extraHead = 1
		regShift = 1
		if hasOffset {
			extraHead = 4
			regShift = 3
		}
		if limitZero {
			extraHead++
		}
	}
	predReg := int64(1 + regShift)
	outReg := int64(2 + regShift)
	openAt := 1 + headExtra + extraHead
	predAt := openAt + 2
	testAt := predAt + 1
	ifShift := 0
	if hasOffset {
		ifShift = 1
	}
	resultAt := testAt + 1 + ifShift + ncol
	decrAt := resultAt
	if hasLimit {
		decrAt = resultAt + 1
	}
	nextAt := decrAt + 1
	halt := nextAt + 1
	txAddr := halt + 1
	gotoAddr := txAddr + 1
	keyCols := len(idx.Columns) + 1
	keyFmt := "k(" + strconv.Itoa(keyCols) + strings.Repeat(",", keyCols) + ")"
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	opcode, comment := "NotNull", "if r["+strconv.FormatInt(predReg, 10)+"]!=NULL goto "
	if notNull {
		opcode, comment = "IsNull", "if r["+strconv.FormatInt(predReg, 10)+"]==NULL goto "
	}
	preBase := 1 + headExtra
	pre := make([][]Value, 0, extraHead)
	if hasLimit {
		pre = append(pre, row(preBase, "Integer", limitVal, 1, 0, Null(), 0,
			"r[1]="+strconv.FormatInt(limitVal, 10)+"; LIMIT counter"))
		if limitZero {
			pre = append(pre, row(preBase+len(pre), "Goto", 0, int64(halt), 0, Null(), 0, ""))
		}
		if hasOffset {
			pre = append(pre,
				row(preBase+len(pre), "Integer", offsetVal, 2, 0, Null(), 0,
					"r[2]="+strconv.FormatInt(offsetVal, 10)),
				row(preBase+len(pre)+1, "MustBeInt", 2, 0, 0, Null(), 0, "OFFSET counter"),
				row(preBase+len(pre)+2, "OffsetLimit", 1, 3, 2, Null(), 0,
					"if r[1]>0 then r[3]=r[1]+max(0,r[2]) else r[3]=(-1); LIMIT+OFFSET"),
			)
		}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
	}
	if hasOrder {
		data = append(data, row(1, "Noop", 1, int64(orderN+ncol+1), 0, Null(), 0, ""))
	}
	data = append(data, pre...)
	rewindP3 := int64(1)
	if hasLimit {
		rewindP3 = 2
		if hasOffset {
			rewindP3 = 4
		}
	}
	walk, step := "Rewind", "Next"
	if orderReverse {
		walk, step = "Last", "Prev"
	}
	data = append(data,
		row(openAt, "OpenRead", idxCur, int64(idx.RootPage), 0, Text(keyFmt), 0,
			"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name),
		row(openAt+1, walk, idxCur, int64(halt), rewindP3, Int(0), 0, ""),
		row(predAt, "Column", idxCur, int64(pos), predReg, Null(), 128,
			"r["+strconv.FormatInt(predReg, 10)+"]= cursor "+strconv.FormatInt(idxCur, 10)+" column "+strconv.Itoa(pos)),
		row(testAt, opcode, predReg, int64(nextAt), 0, Null(), 0, comment+strconv.Itoa(nextAt)),
	)
	if hasOffset {
		data = append(data, row(testAt+1, "IfPos", 2, int64(nextAt), 1, Null(), 0,
			"if r[2]>0 then r[2]-=1, goto "+strconv.Itoa(nextAt)+"; OFFSET"))
	}
	for i, c := range src {
		out := outReg + int64(i)
		addr := resultAt - ncol + i
		if c == tab.RowidAlias {
			data = append(data, row(addr, "IdxRowid", idxCur, out, 0, Null(), 0,
				"r["+strconv.FormatInt(out, 10)+"]=rowid; "+tab.Name+".rowid"))
			continue
		}
		at := -1
		for j, name := range idx.Columns {
			if foldName(name) == foldName(tab.Columns[c].Name) {
				at = j
				break
			}
		}
		if at < 0 {
			return nil, false
		}
		data = append(data, row(addr, "Column", idxCur, int64(at), out, Null(), 0,
			"r["+strconv.FormatInt(out, 10)+"]= cursor "+strconv.FormatInt(idxCur, 10)+" column "+strconv.Itoa(at)))
	}
	out := "output=r[" + strconv.FormatInt(outReg, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outReg, 10) + ".." + strconv.FormatInt(outReg+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(resultAt, "ResultRow", outReg, int64(ncol), 0, Null(), 0, out))
	if hasLimit {
		data = append(data, row(decrAt, "DecrJumpZero", 1, int64(halt), 0, Null(), 0,
			"if (--r[1])==0 goto "+strconv.Itoa(halt)))
	}
	data = append(data,
		row(nextAt, step, idxCur, int64(predAt), 0, Null(), 1, ""),
		row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
		row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	return data, true
}

// explainIndexNullOrder builds a non-covering index scan for a single
// non-leading IS NULL predicate whose ORDER BY the index supplies.
func (db *DB) explainIndexNullOrder(tab *Table, idx *Index, predCol int, src []int, hasLimit bool, limitVal int64, hasOffset bool, offsetVal int64, orderN int, reverse bool) ([][]Value, bool) {
	pos := -1
	for i, name := range idx.Columns {
		if foldName(name) == foldName(tab.Columns[predCol].Name) {
			pos = i
			break
		}
	}
	if pos <= 0 {
		return nil, false
	}
	ncol := len(src)
	if ncol == 0 {
		return nil, false
	}
	limitZero := hasLimit && limitVal == 0
	extraHead := 0
	regShift := 0
	if hasLimit {
		extraHead = 1
		regShift = 1
		if hasOffset {
			extraHead = 4
			regShift = 3
		}
		if limitZero {
			extraHead++
		}
	}
	predReg := int64(1 + regShift)
	outReg := int64(2 + regShift)
	openTable := 2 + extraHead
	openIndex := openTable + 1
	rewindAt := openIndex + 1
	deferredAt := rewindAt + 1
	predAt := deferredAt + 1
	testAt := predAt + 1
	ifShift := 0
	if hasOffset {
		ifShift = 1
	}
	resultAt := testAt + 1 + ifShift + ncol
	decrAt := resultAt
	if hasLimit {
		decrAt = resultAt + 1
	}
	nextAt := decrAt + 1
	halt := nextAt + 1
	txAddr := halt + 1
	gotoAddr := txAddr + 1
	keyCols := len(idx.Columns) + 1
	keyFmt := "k(" + strconv.Itoa(keyCols) + strings.Repeat(",", keyCols) + ")"
	width := scanWidth(tab, append(append([]int{}, src...), predCol))
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	preBase := 2
	pre := make([][]Value, 0, extraHead)
	if hasLimit {
		pre = append(pre, row(preBase, "Integer", limitVal, 1, 0, Null(), 0,
			"r[1]="+strconv.FormatInt(limitVal, 10)+"; LIMIT counter"))
		if limitZero {
			pre = append(pre, row(preBase+len(pre), "Goto", 0, int64(halt), 0, Null(), 0, ""))
		}
		if hasOffset {
			pre = append(pre,
				row(preBase+len(pre), "Integer", offsetVal, 2, 0, Null(), 0,
					"r[2]="+strconv.FormatInt(offsetVal, 10)),
				row(preBase+len(pre)+1, "MustBeInt", 2, 0, 0, Null(), 0, "OFFSET counter"),
				row(preBase+len(pre)+2, "OffsetLimit", 1, 3, 2, Null(), 0,
					"if r[1]>0 then r[3]=r[1]+max(0,r[2]) else r[3]=(-1); LIMIT+OFFSET"),
			)
		}
	}
	rewindP3 := int64(1)
	if hasLimit {
		rewindP3 = 2
		if hasOffset {
			rewindP3 = 4
		}
	}
	walk, step := "Rewind", "Next"
	if reverse {
		walk, step = "Last", "Prev"
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Noop", 1, int64(orderN+ncol+1), 0, Null(), 0, ""),
	}
	data = append(data, pre...)
	data = append(data,
		row(openTable, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(openIndex, "OpenRead", 2, int64(idx.RootPage), 0, Text(keyFmt), 0,
			"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name),
		row(rewindAt, walk, 2, int64(halt), rewindP3, Int(0), 0, ""),
		row(deferredAt, "DeferredSeek", 2, 0, 0, Null(), 0, "Move 0 to 2.rowid if needed"),
		row(predAt, "Column", 2, int64(pos), predReg, Null(), 128,
			"r["+strconv.FormatInt(predReg, 10)+"]= cursor 2 column "+strconv.Itoa(pos)),
		row(testAt, "NotNull", predReg, int64(nextAt), 0, Null(), 0,
			"if r["+strconv.FormatInt(predReg, 10)+"]!=NULL goto "+strconv.Itoa(nextAt)),
	)
	if hasOffset {
		data = append(data, row(testAt+1, "IfPos", 2, int64(nextAt), 1, Null(), 0,
			"if r[2]>0 then r[2]-=1, goto "+strconv.Itoa(nextAt)+"; OFFSET"))
	}
	for i, c := range src {
		out := outReg + int64(i)
		addr := resultAt - ncol + i
		if c == tab.RowidAlias {
			data = append(data, row(addr, "IdxRowid", 2, out, 0, Null(), 0,
				"r["+strconv.FormatInt(out, 10)+"]=rowid; "+tab.Name+".rowid"))
			continue
		}
		at := -1
		for j, name := range idx.Columns {
			if foldName(name) == foldName(tab.Columns[c].Name) {
				at = j
				break
			}
		}
		if at >= 0 {
			data = append(data, row(addr, "Column", 2, int64(at), out, Null(), 0,
				"r["+strconv.FormatInt(out, 10)+"]= cursor 2 column "+strconv.Itoa(at)))
			continue
		}
		data = append(data, row(addr, "Column", 0, int64(c), out, Null(), 0,
			"r["+strconv.FormatInt(out, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	out := "output=r[" + strconv.FormatInt(outReg, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outReg, 10) + ".." + strconv.FormatInt(outReg+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(resultAt, "ResultRow", outReg, int64(ncol), 0, Null(), 0, out))
	if hasLimit {
		data = append(data, row(decrAt, "DecrJumpZero", 1, int64(halt), 0, Null(), 0,
			"if (--r[1])==0 goto "+strconv.Itoa(halt)))
	}
	data = append(data,
		row(nextAt, step, 2, int64(deferredAt), 0, Null(), 1, ""),
		row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
		row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	return data, true
}

// explainTableNullTests builds a table scan for two or more IS NULL or
// IS NOT NULL predicates. C uses this shape when an index cannot cover the
// projection, or when the table has no usable index.
func (db *DB) explainTableNullTests(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " 	,()") {
		return nil, false
	}
	orderText := ""
	if oi := indexFold(where, " ORDER BY "); oi >= 0 {
		orderText = strings.TrimSpace(where[oi+len(" ORDER BY "):])
		where = strings.TrimSpace(where[:oi])
	}
	limitSource := where
	if orderText != "" {
		limitSource = orderText
	}
	hasLimit := false
	limitVal := int64(0)
	hasOffset := false
	offsetVal := int64(0)
	if li := indexFold(limitSource, " LIMIT "); li >= 0 {
		limText := strings.TrimSpace(limitSource[li+len(" LIMIT "):])
		limitSource = strings.TrimSpace(limitSource[:li])
		if orderText != "" {
			orderText = limitSource
		} else {
			where = limitSource
		}
		if limText == "" {
			return nil, false
		}
		if strings.Contains(limText, ",") {
			parts := strings.Split(limText, ",")
			if len(parts) != 2 {
				return nil, false
			}
			ov, err1 := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
			lv, err2 := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
			if err1 != nil || err2 != nil || ov < 0 {
				return nil, false
			}
			limitVal, offsetVal, hasOffset = lv, ov, true
		} else {
			parts := strings.Fields(limText)
			if len(parts) == 3 && strings.EqualFold(parts[1], "OFFSET") {
				lv, err1 := strconv.ParseInt(parts[0], 10, 64)
				ov, err2 := strconv.ParseInt(parts[2], 10, 64)
				if err1 != nil || err2 != nil || ov < 0 {
					return nil, false
				}
				limitVal, offsetVal, hasOffset = lv, ov, true
			} else if len(parts) == 1 {
				lv, err := strconv.ParseInt(parts[0], 10, 64)
				if err != nil {
					return nil, false
				}
				limitVal = lv
			} else {
				return nil, false
			}
		}
		hasLimit = true
	}
	var order []string
	var orderDesc []bool
	if orderText != "" {
		for _, term := range strings.Split(orderText, ",") {
			fields := strings.Fields(term)
			if len(fields) == 0 || len(fields) > 2 {
				return nil, false
			}
			desc := false
			if len(fields) == 2 {
				if strings.EqualFold(fields[1], "DESC") {
					desc = true
				} else if !strings.EqualFold(fields[1], "ASC") {
					return nil, false
				}
			}
			name := strings.Trim(fields[0], `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			order = append(order, name)
			orderDesc = append(orderDesc, desc)
		}
		if len(order) == 0 {
			return nil, false
		}
	}
	terms := splitSQLAnd(where)
	if len(terms) < 1 {
		return nil, false
	}
	type nullPred struct {
		col     int
		notNull bool
	}
	var preds []nullPred
	for _, term := range terms {
		upper := strings.ToUpper(strings.TrimSpace(term))
		notNull := false
		var name string
		if strings.HasSuffix(upper, " IS NOT NULL") {
			notNull = true
			name = strings.TrimSpace(term[:len(term)-len(" IS NOT NULL")])
		} else if strings.HasSuffix(upper, " IS NULL") {
			name = strings.TrimSpace(term[:len(term)-len(" IS NULL")])
		} else {
			return nil, false
		}
		name = strings.Trim(name, `"`+"`"+`[]`)
		if name == "" || strings.ContainsAny(name, " ()+*'=") {
			return nil, false
		}
		preds = append(preds, nullPred{col: -1, notNull: notNull})
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	for i := range preds {
		preds[i].col = -1
		name := strings.TrimSpace(terms[i])
		if preds[i].notNull {
			name = strings.TrimSpace(name[:len(name)-len(" IS NOT NULL")])
		} else {
			name = strings.TrimSpace(name[:len(name)-len(" IS NULL")])
		}
		name = strings.Trim(name, `"`+"`"+`[]`)
		for ci, c := range tab.Columns {
			if foldName(c.Name) == foldName(name) {
				preds[i].col = ci
				break
			}
		}
		if preds[i].col < 0 {
			return nil, false
		}
	}
	if tab.RowidAlias >= 0 {
		for _, p := range preds {
			if p.col == tab.RowidAlias {
				return nil, false
			}
		}
	}
	hasOrder := len(order) > 0
	orderReverse := false
	if hasOrder {
		seenRowid := false
		for i, name := range order {
			if isRowidName(name) {
				if seenRowid && orderReverse != orderDesc[i] {
					return nil, false
				}
				seenRowid = true
				orderReverse = orderDesc[i]
				continue
			}
			col := -1
			for ci, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = ci
					break
				}
			}
			if col < 0 {
				return nil, false
			}
			if col == tab.RowidAlias {
				if seenRowid && orderReverse != orderDesc[i] {
					return nil, false
				}
				seenRowid = true
				orderReverse = orderDesc[i]
				continue
			}
			constant := false
			for _, p := range preds {
				if p.col == col && !p.notNull {
					constant = true
					break
				}
			}
			if !constant {
				return nil, false
			}
		}
	}
	allNull := true
	for _, p := range preds {
		if p.notNull {
			allNull = false
			break
		}
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) != foldName(tab.Name) || len(ix.Columns) == 0 {
				continue
			}
			if allNull {
				for _, p := range preds {
					if !p.notNull && foldName(ix.Columns[0]) == foldName(tab.Columns[p.col].Name) {
						return nil, false
					}
				}
				continue
			}
			for _, p := range preds {
				if !p.notNull && foldName(ix.Columns[0]) == foldName(tab.Columns[p.col].Name) {
					return nil, false
				}
			}
		}
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			if isRowidName(name) {
				src = append(src, tab.RowidAlias)
				continue
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	// A covering index that contains every predicate column can answer this
	// without the table. Leave that shape to the index emitters.
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) != foldName(tab.Name) {
				continue
			}
			covered := true
			for _, p := range preds {
				found := false
				for _, name := range ix.Columns {
					if foldName(name) == foldName(tab.Columns[p.col].Name) {
						found = true
						break
					}
				}
				if !found {
					covered = false
					break
				}
			}
			if covered {
				for _, c := range src {
					if c == tab.RowidAlias {
						continue
					}
					found := false
					for _, name := range ix.Columns {
						if foldName(name) == foldName(tab.Columns[c].Name) {
							found = true
							break
						}
					}
					if !found {
						covered = false
						break
					}
				}
			}
			if covered {
				return nil, false
			}
		}
	}
	ncol := len(src)
	npred := len(preds)
	headExtra := 0
	if hasOrder {
		headExtra = 1
	}
	limitZero := hasLimit && limitVal == 0
	extraHead := 0
	if hasLimit {
		extraHead = 1
		if hasOffset {
			extraHead = 4
		}
		if limitZero {
			extraHead++
		}
	}
	regShift := 0
	if hasLimit {
		regShift = 1
		if hasOffset {
			regShift = 3
		}
	}
	predReg := int64(1 + regShift)
	outReg := int64(2 + regShift)
	resultAt := 3 + headExtra + extraHead + 2*npred + ncol
	if hasOffset {
		resultAt++
	}
	decrAt := resultAt
	if hasLimit {
		decrAt = resultAt + 1
	}
	nextAt := decrAt + 1
	halt := nextAt + 1
	txAddr := halt + 1
	gotoAddr := txAddr + 1
	widthCols := append(append([]int{}, src...), preds[0].col)
	for _, p := range preds[1:] {
		widthCols = append(widthCols, p.col)
	}
	width := scanWidth(tab, widthCols)
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	preBase := 1 + headExtra
	pre := make([][]Value, 0, extraHead)
	if hasLimit {
		pre = append(pre, row(preBase, "Integer", limitVal, 1, 0, Null(), 0,
			"r[1]="+strconv.FormatInt(limitVal, 10)+"; LIMIT counter"))
		if limitZero {
			pre = append(pre, row(preBase+len(pre), "Goto", 0, int64(halt), 0, Null(), 0, ""))
		}
		if hasOffset {
			pre = append(pre,
				row(preBase+len(pre), "Integer", offsetVal, 2, 0, Null(), 0,
					"r[2]="+strconv.FormatInt(offsetVal, 10)),
				row(preBase+len(pre)+1, "MustBeInt", 2, 0, 0, Null(), 0, "OFFSET counter"),
				row(preBase+len(pre)+2, "OffsetLimit", 1, 3, 2, Null(), 0,
					"if r[1]>0 then r[3]=r[1]+max(0,r[2]) else r[3]=(-1); LIMIT+OFFSET"),
			)
		}
	}
	openAt := 1 + headExtra + extraHead
	bodyFirst := openAt + 2
	walk, step := "Rewind", "Next"
	if orderReverse {
		walk, step = "Last", "Prev"
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
	}
	if hasOrder {
		data = append(data, row(1, "Noop", 1, int64(len(order)+ncol+1), 0, Null(), 0, ""))
	}
	data = append(data, pre...)
	data = append(data,
		row(openAt, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(openAt+1, walk, 0, int64(halt), 0, Null(), 0, ""),
	)
	for i, p := range preds {
		addr := bodyFirst + 2*i
		data = append(data, row(addr, "Column", 0, int64(p.col), predReg, Null(), 128,
			"r["+strconv.FormatInt(predReg, 10)+"]= cursor 0 column "+strconv.Itoa(p.col)))
		opcode, comment := "NotNull", "if r["+strconv.FormatInt(predReg, 10)+"]!=NULL goto "
		if p.notNull {
			opcode, comment = "IsNull", "if r["+strconv.FormatInt(predReg, 10)+"]==NULL goto "
		}
		data = append(data, row(addr+1, opcode, predReg, int64(nextAt), 0, Null(), 0,
			comment+strconv.Itoa(nextAt)))
	}
	if hasOffset {
		addr := bodyFirst + 2*npred
		data = append(data, row(addr, "IfPos", 2, int64(nextAt), 1, Null(), 0,
			"if r[2]>0 then r[2]-=1, goto "+strconv.Itoa(nextAt)+"; OFFSET"))
	}
	for i, c := range src {
		reg := outReg + int64(i)
		addr := resultAt - ncol + i
		if c == tab.RowidAlias {
			data = append(data, row(addr, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			continue
		}
		data = append(data, row(addr, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	out := "output=r[" + strconv.FormatInt(outReg, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outReg, 10) + ".." + strconv.FormatInt(outReg+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(resultAt, "ResultRow", outReg, int64(ncol), 0, Null(), 0, out))
	if hasLimit {
		data = append(data, row(decrAt, "DecrJumpZero", 1, int64(halt), 0, Null(), 0,
			"if (--r[1])==0 goto "+strconv.Itoa(halt)))
	}
	data = append(data,
		row(nextAt, step, 0, int64(bodyFirst), 0, Null(), 1, ""),
		row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
		row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	return data, true
}

func (db *DB) explainNullTestScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	orderText := ""
	if oi := indexFold(where, " ORDER BY "); oi >= 0 {
		orderText = strings.TrimSpace(where[oi+len(" ORDER BY "):])
		where = strings.TrimSpace(where[:oi])
	}
	limitSource := where
	if orderText != "" {
		limitSource = orderText
	}
	hasLimit := false
	limitVal := int64(0)
	hasOffset := false
	offsetVal := int64(0)
	if li := indexFold(limitSource, " LIMIT "); li >= 0 {
		limText := strings.TrimSpace(limitSource[li+len(" LIMIT "):])
		limitSource = strings.TrimSpace(limitSource[:li])
		if orderText != "" {
			orderText = limitSource
		} else {
			where = limitSource
		}
		if limText == "" {
			return nil, false
		}
		if strings.Contains(limText, ",") {
			parts := strings.Split(limText, ",")
			if len(parts) != 2 {
				return nil, false
			}
			ov, err1 := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
			lv, err2 := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
			if err1 != nil || err2 != nil || ov < 0 {
				return nil, false
			}
			limitVal, offsetVal, hasOffset = lv, ov, true
		} else {
			parts := strings.Fields(limText)
			if len(parts) == 3 && strings.EqualFold(parts[1], "OFFSET") {
				lv, err1 := strconv.ParseInt(parts[0], 10, 64)
				ov, err2 := strconv.ParseInt(parts[2], 10, 64)
				if err1 != nil || err2 != nil || ov < 0 {
					return nil, false
				}
				limitVal, offsetVal, hasOffset = lv, ov, true
			} else if len(parts) == 1 {
				lv, err := strconv.ParseInt(parts[0], 10, 64)
				if err != nil {
					return nil, false
				}
				limitVal = lv
			} else {
				return nil, false
			}
		}
		hasLimit = true
	}
	var order []string
	var orderDesc []bool
	if orderText != "" {
		for _, term := range strings.Split(orderText, ",") {
			fields := strings.Fields(term)
			if len(fields) == 0 || len(fields) > 2 {
				return nil, false
			}
			desc := false
			if len(fields) == 2 {
				if strings.EqualFold(fields[1], "DESC") {
					desc = true
				} else if !strings.EqualFold(fields[1], "ASC") {
					return nil, false
				}
			}
			name := strings.Trim(fields[0], `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			order = append(order, name)
			orderDesc = append(orderDesc, desc)
		}
		if len(order) == 0 {
			return nil, false
		}
	}
	upper := strings.ToUpper(where)
	notNull := false
	var colName string
	if strings.HasSuffix(upper, " IS NOT NULL") {
		notNull = true
		colName = strings.TrimSpace(where[:len(where)-len(" IS NOT NULL")])
	} else if strings.HasSuffix(upper, " IS NULL") {
		colName = strings.TrimSpace(where[:len(where)-len(" IS NULL")])
	} else {
		return nil, false
	}
	if dot := strings.LastIndex(colName, "."); dot >= 0 {
		colName = colName[dot+1:]
	}
	colName = strings.Trim(colName, `"`+"`"+`[]`)
	if colName == "" {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	predCol := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(colName) {
			predCol = i
			break
		}
	}
	if predCol < 0 || predCol == tab.RowidAlias {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			if isRowidName(name) {
				src = append(src, tab.RowidAlias)
				continue
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	ncol := len(src)
	orderForIndex := func(ix *Index) (bool, bool, bool) {
		expected := 0
		dir := 0
		nonConstant := 0
		for i, name := range order {
			col := -1
			for ci, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = ci
					break
				}
			}
			if col < 0 {
				return false, false, false
			}
			if col == predCol {
				continue
			}
			pos := -1
			for pi, iname := range ix.Columns {
				if foldName(iname) == foldName(tab.Columns[col].Name) {
					pos = pi
					break
				}
			}
			if pos != expected {
				return false, false, false
			}
			d := 1
			if orderDesc[i] {
				d = -1
			}
			if dir == 0 {
				dir = d
			} else if dir != d {
				return false, false, false
			}
			expected++
			nonConstant++
		}
		if dir == 0 {
			dir = 1
		}
		return nonConstant > 0, dir < 0, true
	}
	if indexes, err := db.Indexes(); err == nil {
		var coverIdx *Index
		var orderIdx *Index
		orderReverse := false
		for _, ix := range indexes {
			if foldName(ix.TblName) != foldName(tab.Name) {
				continue
			}
			predPos := -1
			for i, name := range ix.Columns {
				if foldName(name) == foldName(colName) {
					predPos = i
					break
				}
			}
			if predPos < 0 {
				continue
			}
			if predPos == 0 && !notNull {
				// The multi-column index emitter covers a leading IS NULL test.
				return nil, false
			}
			if len(order) > 0 && !notNull && !ix.Partial && !ix.HasExpr {
				nonConstant, rev, ok := orderForIndex(ix)
				if ok && nonConstant {
					if orderIdx != nil {
						return nil, false
					}
					orderIdx = ix
					orderReverse = rev
				}
			}
			covered := true
			for _, c := range src {
				if c == tab.RowidAlias {
					continue
				}
				found := false
				for _, name := range ix.Columns {
					if foldName(name) == foldName(tab.Columns[c].Name) {
						found = true
						break
					}
				}
				if !found {
					covered = false
					break
				}
			}
			if !covered {
				continue
			}
			if predPos == 0 {
				// A covering IS NOT NULL test on the leading column uses the
				// multi-column index range emitter.
				return nil, false
			}
			if coverIdx != nil {
				return nil, false
			}
			coverIdx = ix
		}
		if coverIdx != nil {
			if len(order) == 0 {
				return db.explainIndexNullScan(tab, coverIdx, predCol, src, notNull, hasLimit, limitVal, hasOffset, offsetVal, false, 0, false)
			}
			if notNull {
				return nil, false
			}
			_, rev, ok := orderForIndex(coverIdx)
			if !ok {
				return nil, false
			}
			return db.explainIndexNullScan(tab, coverIdx, predCol, src, notNull, hasLimit, limitVal, hasOffset, offsetVal, true, len(order), rev)
		}
		if orderIdx != nil {
			return db.explainIndexNullOrder(tab, orderIdx, predCol, src, hasLimit, limitVal, hasOffset, offsetVal, len(order), orderReverse)
		}
	}
	if hasLimit || len(order) > 0 {
		return nil, false
	}
	width := scanWidth(tab, append(append([]int{}, src...), predCol))
	halt := 7 + ncol
	txAddr := halt + 1
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	opcode, comment := "NotNull", "if r[1]!=NULL goto "
	if notNull {
		opcode, comment = "IsNull", "if r[1]==NULL goto "
	}
	nextAt := 6 + ncol
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
		row(3, "Column", 0, int64(predCol), 1, Null(), 128, "r[1]= cursor 0 column "+strconv.Itoa(predCol)),
		row(4, opcode, 1, int64(nextAt), 0, Null(), 0, comment+strconv.Itoa(nextAt)),
	}
	for i, c := range src {
		reg := int64(2 + i)
		if c == tab.RowidAlias {
			data = append(data, row(5+i, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			continue
		}
		data = append(data, row(5+i, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	out := "output=r[2]"
	if ncol > 1 {
		out = "output=r[2.." + strconv.Itoa(ncol+1) + "]"
	}
	data = append(data, row(5+ncol, "ResultRow", 2, int64(ncol), 0, Null(), 0, out))
	data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// scanWidth is the width the library writes in OpenRead's P4 for a table scan: the highest record
// column read plus one, or zero when the scan reads only the rowid alias, which the record does not
// store. That is why SELECT of an INTEGER PRIMARY KEY column alone reports 0.
func scanWidth(tab *Table, cols []int) int {
	width := 0
	for _, c := range cols {
		if tab != nil && c == tab.RowidAlias {
			continue
		}
		if c+1 > width {
			width = c + 1
		}
	}
	return width
}

// explainCoveringIndexLimit builds the instruction list of a LIMIT over an index that holds every
// selected column, so the table is never opened:
//
//	0 Init         0 <transaction>
//	1 Integer      <n> 1 0                r[1]=<n>; LIMIT counter
//	2 OpenRead     1 <iroot> 0 k(N,,..)    root=<iroot> iDb=0; <index>
//	3 Rewind       1 <halt> 2              (P3 is 2 under a LIMIT)
//	4 Column       1 <key position> <2+i>
//	  ResultRow    2 <ncol>
//	  DecrJumpZero 1 <halt>                if (--r[1])==0 goto <halt>
//	  Next         1 4 0                   1
//	  Halt
//	  Transaction  0 0 1 0                 1  usesStmtJournal=0
//	  Goto         0 1
func (db *DB) explainCoveringIndexLimit(tab *Table, idx *Index, src []int, limit int64) ([][]Value, bool) {
	ncol := len(src)
	keyCols := len(idx.Columns) + 1
	keyFmt := "k(" + strconv.Itoa(keyCols) + strings.Repeat(",", keyCols) + ")"
	halt := 7 + ncol
	txAddr := halt + 1
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Integer", limit, 1, 0, Null(), 0, "r[1]="+strconv.FormatInt(limit, 10)+"; LIMIT counter"),
		row(2, "OpenRead", 1, int64(idx.RootPage), 0, Text(keyFmt), 0,
			"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name),
		row(3, "Rewind", 1, int64(halt), 2, Int(0), 0, ""),
	}
	for i, c := range src {
		at := 0
		for j, name := range idx.Columns {
			if foldName(name) == foldName(tab.Columns[c].Name) {
				at = j
				break
			}
		}
		reg := int64(2 + i)
		data = append(data, row(4+i, "Column", 1, int64(at), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(at)))
	}
	out := "output=r[2]"
	if ncol > 1 {
		out = "output=r[2.." + strconv.Itoa(ncol+1) + "]"
	}
	data = append(data, row(4+ncol, "ResultRow", 2, int64(ncol), 0, Null(), 0, out))
	data = append(data, row(5+ncol, "DecrJumpZero", 1, int64(halt), 0, Null(), 0,
		"if (--r[1])==0 goto "+strconv.Itoa(halt)))
	data = append(data, row(6+ncol, "Next", 1, 4, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainPlainScan builds the instruction list of `SELECT <columns> FROM <table>`, optionally
// restricted to one row by `WHERE <rowid> = <integer>`. The C library fixes both shapes:
//
//	0 Init         0 <transaction>       Start at <transaction>
//	1 OpenRead     0 <root> 0 <width>    root=<root> iDb=0; <table>
//	2 Integer      <value> 1             r[1]=<value>          (rowid equality only)
//	3 SeekRowid    0 <halt> 1            intkey=r[1]
//	   Rewind      0 <halt>                                    (a plain scan instead)
//	3 Column       0 <column> <register> r[<register>]= cursor 0 column <column>
//	  ResultRow    <first> <ncol>        output=r[<first>..]
//	  Next         0 <first instruction> 1
//	  Halt
//	  Transaction  0 0 1 0               1  usesStmtJournal=0
//	  Goto         0 1
//
// Registers are numbered by output position, shifted by one when a rowid equality holds the key
// in r[1]; a column instruction names the column in the row's record, and an INTEGER PRIMARY KEY
// is read with Rowid because the record does not store it.
// explainSimpleLit is a literal the plain-scan emitters can load in one
// instruction. Real literals use P1/P3 for the low and high 32 bits of the
// IEEE-754 value, as the C library does.
type explainSimpleLit struct {
	op      string
	p1      int64
	p2      int64
	p3      int64
	p4      Value
	text    string
	comment string
}

func parseExplainSimpleLit(raw string) (explainSimpleLit, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return explainSimpleLit{}, false
	}
	if strings.EqualFold(raw, "NULL") {
		return explainSimpleLit{op: "Null", p2: 1, p4: Null(), text: "NULL", comment: "r[1]=NULL"}, true
	}
	if raw[0] == '\'' {
		if len(raw) < 2 || raw[len(raw)-1] != '\'' {
			return explainSimpleLit{}, false
		}
		inner := raw[1 : len(raw)-1]
		if strings.Contains(inner, "'") {
			return explainSimpleLit{}, false
		}
		return explainSimpleLit{op: "String8", p2: 1, p4: Text(inner), text: raw, comment: "r[1]=" + raw}, true
	}
	if len(raw) >= 3 && (raw[0] == 'x' || raw[0] == 'X') && raw[1] == '\'' && raw[len(raw)-1] == '\'' {
		digits := raw[2 : len(raw)-1]
		if len(digits) == 0 || len(digits)%2 != 0 {
			return explainSimpleLit{}, false
		}
		b, err := hex.DecodeString(digits)
		if err != nil {
			return explainSimpleLit{}, false
		}
		text := string(b) + " (len=" + strconv.Itoa(len(b)) + ")"
		return explainSimpleLit{op: "Blob", p1: int64(len(b)), p2: 1, p4: Blob(b),
			text: text, comment: "r[1]=" + text}, true
	}
	num := raw
	neg := false
	if num[0] == '+' || num[0] == '-' {
		neg = num[0] == '-'
		num = strings.TrimSpace(num[1:])
	}
	if num == "" {
		return explainSimpleLit{}, false
	}
	intLit := func(v int64) explainSimpleLit {
		text := strconv.FormatInt(v, 10)
		if v >= -1<<31+1 && v <= 1<<31-1 {
			return explainSimpleLit{op: "Integer", p1: v, p2: 1, p4: Null(), text: text, comment: "r[1]=" + text}
		}
		return explainSimpleLit{
			op:      "Int64",
			p1:      int64(int32(v & 0xffffffff)),
			p2:      1,
			p3:      int64(int32(v >> 32)),
			p4:      Null(),
			text:    text,
			comment: "r[1]=" + text,
		}
	}
	if strings.HasPrefix(num, "0x") || strings.HasPrefix(num, "0X") {
		uv, err := strconv.ParseUint(num[2:], 16, 64)
		if err != nil {
			return explainSimpleLit{}, false
		}
		n := int64(uv)
		if neg {
			n = -n
		}
		if uv <= 1<<31-1 {
			text := strconv.FormatInt(n, 10)
			return explainSimpleLit{op: "Integer", p1: n, p2: 1, p4: Null(), text: text, comment: "r[1]=" + text}, true
		}
		text := strconv.FormatInt(n, 10)
		return explainSimpleLit{
			op:      "Int64",
			p1:      int64(int32(n & 0xffffffff)),
			p2:      1,
			p3:      int64(int32(n >> 32)),
			p4:      Null(),
			text:    text,
			comment: "r[1]=" + text,
		}, true
	}
	if strings.Trim(num, "0123456789") == "" {
		v, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			return explainSimpleLit{}, false
		}
		if neg {
			v = -v
		}
		return intLit(v), true
	}
	if !strings.ContainsAny(num, ".eE") {
		return explainSimpleLit{}, false
	}
	f, err := strconv.ParseFloat(num, 64)
	if err != nil {
		return explainSimpleLit{}, false
	}
	if neg {
		f = -f
	}
	bits := math.Float64bits(f)
	text := strconv.FormatFloat(f, 'g', 16, 64)
	return explainSimpleLit{
		op:      "Real",
		p1:      int64(int32(bits & 0xffffffff)),
		p2:      1,
		p3:      int64(int32(bits >> 32)),
		p4:      Null(),
		text:    text,
		comment: "r[1]=" + text,
	}, true
}

func (db *DB) explainPlainScan(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM "):])
	// An optional "WHERE <rowid column> = <literal>" pins one row with SeekRowid.
	haveKey := false
	var keyLit explainSimpleLit
	var keyExtra *explainSimpleLit
	var keyName string
	if wi := strings.Index(strings.ToUpper(tblPart), " WHERE "); wi >= 0 {
		where := strings.TrimSpace(tblPart[wi+len(" WHERE "):])
		tblPart = strings.TrimSpace(tblPart[:wi])
		eq := strings.Index(where, "=")
		if eq < 0 {
			return nil, false
		}
		keyName = strings.Trim(strings.TrimSpace(where[:eq]), `"`+"`"+`[]`)
		rhs := strings.TrimSpace(where[eq+1:])
		if strings.HasPrefix(rhs, "~") {
			inner, ok := parseExplainSimpleLit(strings.TrimSpace(rhs[1:]))
			if !ok || inner.op != "Integer" {
				return nil, false
			}
			keyLit = explainSimpleLit{op: "BitNot", p1: 2, p2: 1, p4: Null(), comment: "r[1]= ~r[2]"}
			keyExtra = &inner
			haveKey = true
		} else {
			lit, ok := parseExplainSimpleLit(rhs)
			if !ok {
				return nil, false
			}
			keyLit, haveKey = lit, true
		}
	}
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || len(tab.Columns) == 0 || tab.Virtual {
		return nil, false
	}
	if haveKey {
		// The left side must name the rowid: one of its three names, or the column declared
		// INTEGER PRIMARY KEY.
		isRowidName := foldName(keyName) == "rowid" || foldName(keyName) == "_rowid_" || foldName(keyName) == "oid"
		isAlias := tab.RowidAlias >= 0 && foldName(keyName) == foldName(tab.Columns[tab.RowidAlias].Name)
		if !isRowidName && !isAlias {
			return nil, false
		}
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			idx := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					idx = i
					break
				}
			}
			if idx < 0 {
				return nil, false
			}
			src = append(src, idx)
		}
	}
	// When exactly one index holds every selected column, the library scans that index and never
	// opens the table: cursor 1, the index key format in P4, and every column read from the index.
	// With more than one candidate the choice is the planner's, so the sketch answers instead.
	if !haveKey {
		var cover *Index
		if indexes, err := db.Indexes(); err == nil {
			for _, ix := range indexes {
				if foldName(ix.TblName) != foldName(tab.Name) || ix.Partial || ix.HasExpr {
					continue
				}
				holds := true
				for _, c := range src {
					found := false
					for _, name := range ix.Columns {
						if foldName(name) == foldName(tab.Columns[c].Name) {
							found = true
							break
						}
					}
					if !found {
						holds = false
						break
					}
				}
				if !holds {
					continue
				}
				if cover != nil {
					cover = nil
					break
				}
				cover = ix
			}
		}
		if cover != nil {
			keyCols := len(cover.Columns) + 1
			keyFmt := "k(" + strconv.Itoa(keyCols) + strings.Repeat(",", keyCols) + ")"
			realOuts := 0
			for _, c := range src {
				if c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
					realOuts++
				}
			}
			halt := 5 + len(src) + realOuts
			txAddr := halt + 1
			rw := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
				return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
			}
			outRows := [][]Value{
				rw(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
				rw(1, "OpenRead", 1, int64(cover.RootPage), 0, Text(keyFmt), 0,
					"root="+strconv.Itoa(int(cover.RootPage))+" iDb=0; "+cover.Name),
				rw(2, "Rewind", 1, int64(halt), 1, Int(0), 0, ""),
			}
			addrOut := 3
			for i, c := range src {
				at := 0
				for j, name := range cover.Columns {
					if foldName(name) == foldName(tab.Columns[c].Name) {
						at = j
						break
					}
				}
				reg := int64(1 + i)
				outRows = append(outRows, rw(addrOut, "Column", 1, int64(at), reg, Null(), 0,
					"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(at)))
				addrOut++
				if tab.Columns[c].affinity == affReal {
					outRows = append(outRows, rw(addrOut, "RealAffinity", reg, 0, 0, Null(), 0, ""))
					addrOut++
				}
			}
			comment := "output=r[1]"
			if len(src) > 1 {
				comment = "output=r[1.." + strconv.Itoa(len(src)) + "]"
			}
			outRows = append(outRows, rw(addrOut, "ResultRow", 1, int64(len(src)), 0, Null(), 0, comment))
			addrOut++
			outRows = append(outRows, rw(addrOut, "Next", 1, 3, 0, Null(), 1, ""))
			outRows = append(outRows, rw(halt, "Halt", 0, 0, 0, Null(), 0, ""))
			outRows = append(outRows, rw(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
			outRows = append(outRows, rw(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
			return outRows, true
		}
	}
	ncol := len(src)
	root := strconv.Itoa(int(tab.RootPage))
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	first := int64(1) // the first output register
	if haveKey {
		first = 2 // r[1] holds the key
		if keyExtra != nil {
			first = 3 // r[2] holds the constant the key is built from
		}
	}
	realOuts := 0
	for _, c := range src {
		if c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
			realOuts++
		}
	}
	last := 3 + ncol + realOuts // the address of ResultRow
	if haveKey {
		last = 4 + ncol + realOuts // Integer and SeekRowid sit between OpenRead and the columns
	}
	halt := last + 1
	if !haveKey {
		halt = last + 2 // Next sits between ResultRow and Halt
	}
	txAddr := halt + 1
	width := scanWidth(tab, src)
	var data [][]Value
	data = append(data, row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)))
	data = append(data, row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
		"root="+root+" iDb=0; "+tab.Name))
	if haveKey {
		data = append(data, row(2, keyLit.op, keyLit.p1, keyLit.p2, keyLit.p3, keyLit.p4, 0, keyLit.comment))
		data = append(data, row(3, "SeekRowid", 0, int64(halt), 1, Null(), 0, "intkey=r[1]"))
	} else {
		data = append(data, row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""))
	}
	colAddr := 3
	if haveKey {
		colAddr = 4
	}
	for i, c := range src {
		reg := first + int64(i)
		if c == tab.RowidAlias {
			data = append(data, row(colAddr, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			colAddr++
			continue
		}
		data = append(data, row(colAddr, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		colAddr++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(colAddr, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			colAddr++
		}
	}
	out := "output=r[" + strconv.FormatInt(first, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(first, 10) + ".." + strconv.FormatInt(first+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(last, "ResultRow", first, int64(ncol), 0, Null(), 0, out))
	if !haveKey {
		data = append(data, row(last+1, "Next", 0, 3, 0, Null(), 1, ""))
	}
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	if keyExtra != nil {
		data = append(data, row(txAddr+1, keyExtra.op, keyExtra.p1, 2, keyExtra.p3, keyExtra.p4, 0, "r[2]="+keyExtra.text))
		data = append(data, row(txAddr+2, "Goto", 0, 1, 0, Null(), 0, ""))
	} else {
		data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	}
	return data, true
}

// explainMultiIndexEquality builds the instruction list of equality on a prefix
// of a multi-column index. The C library loads one key register per constrained
// column, seeks with the whole prefix, and reads the remaining index columns from
// the index cursor before it reads the table columns.
func sameExplainLit(a, b explainSimpleLit) bool {
	return a.op == b.op && a.p1 == b.p1 && a.p3 == b.p3 && a.text == b.text
}

func (db *DB) explainMultiIndexEquality(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	where := strings.TrimSpace(rest[wi+len(" WHERE "):])
	hasLimit := false
	limitVal := int64(0)
	limitZero := false
	hasOffset := false
	offsetVal := int64(0)
	parseLimit := func(text string) (string, bool) {
		li := indexFold(text, " LIMIT ")
		if li < 0 {
			return text, true
		}
		limText := strings.TrimSpace(text[li+len(" LIMIT "):])
		text = strings.TrimSpace(text[:li])
		if limText == "" {
			return "", false
		}
		hasOffset = false
		offsetVal = 0
		upper := strings.ToUpper(limText)
		if strings.Contains(upper, " OFFSET ") {
			parts := strings.Fields(limText)
			if len(parts) != 3 || !strings.EqualFold(parts[1], "OFFSET") {
				return "", false
			}
			lv, err1 := strconv.ParseInt(parts[0], 10, 64)
			ov, err2 := strconv.ParseInt(parts[2], 10, 64)
			if err1 != nil || err2 != nil {
				return "", false
			}
			limitVal, offsetVal = lv, ov
			hasOffset = true
		} else if strings.Contains(limText, ",") {
			parts := strings.Split(limText, ",")
			if len(parts) != 2 {
				return "", false
			}
			ov, err1 := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
			lv, err2 := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
			if err1 != nil || err2 != nil {
				return "", false
			}
			limitVal, offsetVal = lv, ov
			hasOffset = true
		} else {
			lv, err := strconv.ParseInt(limText, 10, 64)
			if err != nil {
				return "", false
			}
			limitVal = lv
		}
		hasLimit = true
		limitZero = limitVal == 0
		return text, true
	}
	var order []string
	var orderDesc []bool
	if oi := indexFold(where, " ORDER BY "); oi >= 0 {
		orderPart := strings.TrimSpace(where[oi+len(" ORDER BY "):])
		where = strings.TrimSpace(where[:oi])
		if rest, ok := parseLimit(orderPart); !ok {
			return nil, false
		} else {
			orderPart = rest
		}
		for _, term := range strings.Split(orderPart, ",") {
			fields := strings.Fields(term)
			if len(fields) == 0 || len(fields) > 2 {
				return nil, false
			}
			desc := false
			if len(fields) == 2 {
				if strings.EqualFold(fields[1], "DESC") {
					desc = true
				} else if !strings.EqualFold(fields[1], "ASC") {
					return nil, false
				}
			}
			name := strings.Trim(fields[0], `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			order = append(order, name)
			orderDesc = append(orderDesc, desc)
		}
		if len(order) == 0 {
			return nil, false
		}
	}
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	if rest, ok := parseLimit(where); !ok {
		return nil, false
	} else {
		where = rest
	}
	terms := splitAndWithBetween(where)
	type keyTerm struct {
		pos         int
		op          string
		lit         explainSimpleLit
		between     bool
		notNull     bool
		nullTest    bool
		like        bool
		glob        bool
		not         bool
		escape      *explainSimpleLit
		boolTest    bool
		boolOp      string
		boolP3      int64
		distinct    bool
		distinctNot bool
		inList      []explainSimpleLit
		inNot       bool
		inSubReg    int64
		inCursor    int64
		inLitReg    int64
		inRecReg    int64
		inColReg    int64
		inBitReg    int64
		inFlagReg   int64
		inKeyReg    int64
	}
	var allTerms []keyTerm
	for _, part := range terms {
		part = strings.TrimSpace(part)
		op := ""
		name := ""
		var lit explainSimpleLit
		notNull := false
		nullTest := false
		notFlag := false
		var inList []explainSimpleLit
		inNotFlag := false
		upper := strings.ToUpper(part)
		var escapeLit *explainSimpleLit
		if ei := indexFold(part, " ESCAPE "); ei > 0 {
			esc, ok := parseExplainSimpleLit(strings.TrimSpace(part[ei+len(" ESCAPE "):]))
			if !ok || esc.op == "Null" {
				return nil, false
			}
			escapeLit = &esc
			part = strings.TrimSpace(part[:ei])
			upper = strings.ToUpper(part)
		}
		if bi := indexFold(part, " BETWEEN "); bi > 0 {
			name := strings.TrimSpace(part[:bi])
			if strings.HasSuffix(strings.ToUpper(name), " NOT") {
				return nil, false
			}
			name = strings.Trim(name, `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			bounds := strings.TrimSpace(part[bi+len(" BETWEEN "):])
			pieces := strings.Split(bounds, " AND ")
			if len(pieces) != 2 {
				return nil, false
			}
			lo, ok1 := parseExplainSimpleLit(strings.TrimSpace(pieces[0]))
			hi, ok2 := parseExplainSimpleLit(strings.TrimSpace(pieces[1]))
			if !ok1 || !ok2 || lo.op == "Null" || hi.op == "Null" {
				return nil, false
			}
			pos := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					pos = i
					break
				}
			}
			if pos < 0 {
				return nil, false
			}
			allTerms = append(allTerms,
				keyTerm{pos: pos, op: ">=", lit: lo, between: true},
				keyTerm{pos: pos, op: "<=", lit: hi, between: true})
			continue
		}
		if di := indexFold(part, " IS NOT DISTINCT FROM "); di > 0 {
			op = "DISTINCT"
			name = strings.Trim(strings.TrimSpace(part[:di]), `"`+"`"+`[]`)
			lit, _ = parseExplainSimpleLit(strings.TrimSpace(part[di+len(" IS NOT DISTINCT FROM "):]))
			if name == "" || lit.op == "" {
				return nil, false
			}
			notNull = true
		} else if di := indexFold(part, " IS DISTINCT FROM "); di > 0 {
			op = "DISTINCT"
			name = strings.Trim(strings.TrimSpace(part[:di]), `"`+"`"+`[]`)
			lit, _ = parseExplainSimpleLit(strings.TrimSpace(part[di+len(" IS DISTINCT FROM "):]))
			if name == "" || lit.op == "" {
				return nil, false
			}
			notNull = true
		} else if strings.HasSuffix(upper, " IS TRUE") {
			op = "BOOL"
			name = strings.Trim(strings.TrimSpace(part[:len(part)-len(" IS TRUE")]), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			notNull = true
		} else if strings.HasSuffix(upper, " IS NOT TRUE") {
			op = "BOOL"
			name = strings.Trim(strings.TrimSpace(part[:len(part)-len(" IS NOT TRUE")]), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			notNull = true
		} else if strings.HasSuffix(upper, " IS FALSE") {
			op = "BOOL"
			name = strings.Trim(strings.TrimSpace(part[:len(part)-len(" IS FALSE")]), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			notNull = true
		} else if strings.HasSuffix(upper, " IS NOT FALSE") {
			op = "BOOL"
			name = strings.Trim(strings.TrimSpace(part[:len(part)-len(" IS NOT FALSE")]), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			notNull = true
		} else if strings.HasSuffix(upper, " IS NOT NULL") {
			op = ">"
			name = strings.Trim(strings.TrimSpace(part[:len(part)-len(" IS NOT NULL")]), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			lit = explainSimpleLit{op: "Null", p1: 0, p3: 0, p4: Null(), text: "NULL"}
			notNull = true
			nullTest = true
		} else if strings.HasSuffix(upper, " IS NULL") {
			op = "="
			name = strings.Trim(strings.TrimSpace(part[:len(part)-len(" IS NULL")]), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			lit = explainSimpleLit{op: "Null", p1: 0, p3: 0, p4: Null(), text: "NULL"}
			nullTest = true
		} else if ii := indexFold(part, " NOT IN "); ii > 0 {
			name = strings.Trim(strings.TrimSpace(part[:ii]), `"`+"`"+`[]`)
			rhs := strings.TrimSpace(part[ii+len(" NOT IN "):])
			if name == "" || len(rhs) < 2 || rhs[0] != '(' || rhs[len(rhs)-1] != ')' {
				return nil, false
			}
			items := splitSQLList(strings.TrimSpace(rhs[1 : len(rhs)-1]))
			if len(items) == 0 {
				return nil, false
			}
			for _, item := range items {
				v, ok := parseExplainSimpleLit(strings.TrimSpace(item))
				if !ok || v.op == "" {
					return nil, false
				}
				inList = append(inList, v)
			}
			if len(inList) == 1 {
				lit = inList[0]
				op = "<>"
				inList = nil
			} else {
				inNotFlag = true
			}
		} else if ii := indexFold(part, " IN "); ii > 0 {
			name = strings.Trim(strings.TrimSpace(part[:ii]), `"`+"`"+`[]`)
			rhs := strings.TrimSpace(part[ii+len(" IN "):])
			if name == "" || len(rhs) < 2 || rhs[0] != '(' || rhs[len(rhs)-1] != ')' {
				return nil, false
			}
			items := splitSQLList(strings.TrimSpace(rhs[1 : len(rhs)-1]))
			if len(items) == 0 {
				return nil, false
			}
			for _, item := range items {
				v, ok := parseExplainSimpleLit(strings.TrimSpace(item))
				if !ok || v.op == "" {
					return nil, false
				}
				inList = append(inList, v)
			}
			if len(inList) == 1 {
				lit = inList[0]
				op = "="
				inList = nil
			}
		} else if li := indexFold(part, " NOT LIKE "); li > 0 {
			op = "LIKE"
			name = strings.Trim(strings.TrimSpace(part[:li]), `"`+"`"+`[]`)
			lit, _ = parseExplainSimpleLit(strings.TrimSpace(part[li+len(" NOT LIKE "):]))
			notFlag = true
			if lit.op == "" || lit.op == "Null" {
				return nil, false
			}
		} else if li := indexFold(part, " LIKE "); li > 0 {
			op = "LIKE"
			name = strings.Trim(strings.TrimSpace(part[:li]), `"`+"`"+`[]`)
			lit, _ = parseExplainSimpleLit(strings.TrimSpace(part[li+len(" LIKE "):]))
			if lit.op == "" || lit.op == "Null" {
				return nil, false
			}
		} else if li := indexFold(part, " NOT GLOB "); li > 0 {
			op = "GLOB"
			name = strings.Trim(strings.TrimSpace(part[:li]), `"`+"`"+`[]`)
			lit, _ = parseExplainSimpleLit(strings.TrimSpace(part[li+len(" NOT GLOB "):]))
			notFlag = true
			if lit.op == "" || lit.op == "Null" {
				return nil, false
			}
		} else if li := indexFold(part, " GLOB "); li > 0 {
			op = "GLOB"
			name = strings.Trim(strings.TrimSpace(part[:li]), `"`+"`"+`[]`)
			lit, _ = parseExplainSimpleLit(strings.TrimSpace(part[li+len(" GLOB "):]))
			if lit.op == "" || lit.op == "Null" {
				return nil, false
			}
		} else {
			at := -1
			for _, cand := range []string{">=", "<=", ">", "<", "="} {
				if i := strings.Index(part, cand); i > 0 {
					op = cand
					at = i
					break
				}
			}
			if at <= 0 || at+len(op) >= len(part) {
				return nil, false
			}
			if strings.ContainsAny(part[:at], "<>=!") || strings.ContainsAny(part[at+len(op):], "=") {
				return nil, false
			}
			name = strings.Trim(strings.TrimSpace(part[:at]), `"`+"`"+`[]`)
			rhs := strings.TrimSpace(part[at+len(op):])
			if name == "" || rhs == "" {
				return nil, false
			}
			ok := false
			lit, ok = parseExplainSimpleLit(rhs)
			if !ok || lit.op == "Null" {
				return nil, false
			}
		}
		pos := -1
		for i, c := range tab.Columns {
			if foldName(c.Name) == foldName(name) {
				pos = i
				break
			}
		}
		if pos < 0 {
			return nil, false
		}
		kt := keyTerm{pos: pos, op: op, lit: lit, notNull: notNull, nullTest: nullTest,
			like: op == "LIKE" || op == "GLOB", glob: op == "GLOB", not: notFlag, escape: escapeLit, inList: inList, inNot: inNotFlag}
		if op == "DISTINCT" {
			kt.distinctNot = strings.Contains(strings.ToUpper(part), " IS NOT DISTINCT FROM ")
			if lit.op == "Null" {
				kt.nullTest = true
				kt.notNull = !kt.distinctNot
			} else {
				kt.distinct = true
			}
		}
		if op == "BOOL" {
			kt.boolTest = true
			switch {
			case strings.HasSuffix(upper, " IS TRUE"):
				kt.boolOp, kt.boolP3 = "IfNot", 1
			case strings.HasSuffix(upper, " IS NOT FALSE"):
				kt.boolOp, kt.boolP3 = "IfNot", 0
			case strings.HasSuffix(upper, " IS FALSE"):
				kt.boolOp, kt.boolP3 = "If", 1
			default:
				kt.boolOp, kt.boolP3 = "If", 0
			}
		}
		allTerms = append(allTerms, kt)
	}
	if len(allTerms) == 0 {
		return nil, false
	}
	indexes, err := db.Indexes()
	if err != nil {
		return nil, false
	}
	rangeCols := make(map[int]bool)
	equalityCols := make(map[int]bool)
	for _, kt := range allTerms {
		if kt.op == "" || kt.op == "=" {
			equalityCols[kt.pos] = true
		} else {
			rangeCols[kt.pos] = true
		}
	}
	for pos := range rangeCols {
		delete(equalityCols, pos)
	}
	var idx *Index
	for _, ix := range indexes {
		if foldName(ix.TblName) != foldName(tab.Name) || ix.Partial || ix.HasExpr || len(ix.Columns) < 2 {
			continue
		}
		constantNames := make(map[string]bool)
		for pos := range equalityCols {
			constantNames[foldName(tab.Columns[pos].Name)] = true
		}
		constantPrefix := 0
		for constantPrefix < len(ix.Columns) && constantNames[foldName(ix.Columns[constantPrefix])] {
			constantPrefix++
		}
		if len(order) > 0 {
			expected := constantPrefix
			ok := true
			for _, name := range order {
				if constantNames[foldName(name)] {
					continue
				}
				if expected >= len(ix.Columns) || foldName(ix.Columns[expected]) != foldName(name) ||
					len(ix.Desc) > expected && ix.Desc[expected] ||
					len(ix.Collations) > expected && ix.Collations[expected] != "" && !strings.EqualFold(ix.Collations[expected], "BINARY") {
					ok = false
					break
				}
				expected++
			}
			if !ok {
				continue
			}
		}
		if len(ix.Collations) == len(ix.Columns) {
			bad := false
			for _, c := range ix.Collations {
				if c != "" && !strings.EqualFold(c, "BINARY") {
					bad = true
					break
				}
			}
			if bad {
				continue
			}
		}
		if len(ix.Desc) == len(ix.Columns) {
			bad := false
			for _, d := range ix.Desc {
				if d {
					bad = true
					break
				}
			}
			if bad {
				continue
			}
		}
		ixPos := make(map[int]int, len(ix.Columns))
		for i, name := range ix.Columns {
			for ci, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					ixPos[ci] = i
					break
				}
			}
		}
		ixEquality := make(map[int]bool, len(ix.Columns))
		for _, kt := range allTerms {
			if pos, ok := ixPos[kt.pos]; ok && kt.inList == nil && (kt.op == "" || kt.op == "=") {
				ixEquality[pos] = true
			}
		}
		positions := map[int]bool{}
		for _, kt := range allTerms {
			pos, ok := ixPos[kt.pos]
			if !ok {
				continue
			}
			if kt.inList != nil {
				canKey := true
				for i := 0; i < pos; i++ {
					if !ixEquality[i] {
						canKey = false
						break
					}
				}
				if !canKey {
					continue
				}
			}
			positions[pos] = true
		}
		if len(positions) == 0 || len(positions) > len(ix.Columns) {
			continue
		}
		prefix := true
		for i := 0; i < len(positions); i++ {
			if !positions[i] {
				prefix = false
				break
			}
		}
		if !prefix {
			continue
		}
		if idx != nil {
			return nil, false
		}
		idx = ix
	}
	if idx == nil {
		return nil, false
	}
	keyPos := make(map[int]int, len(idx.Columns))
	for i, name := range idx.Columns {
		for ci, c := range tab.Columns {
			if foldName(c.Name) == foldName(name) {
				keyPos[ci] = i
				break
			}
		}
	}
	equalityKey := make(map[int]bool)
	for _, kt := range allTerms {
		if pos, ok := keyPos[kt.pos]; ok && kt.inList == nil && (kt.op == "" || kt.op == "=") {
			equalityKey[pos] = true
		}
	}
	canKeyIN := func(pos int) bool {
		for i := 0; i < pos; i++ {
			if !equalityKey[i] {
				return false
			}
		}
		return true
	}
	var keyTerms, extraTerms []keyTerm
	for _, kt := range allTerms {
		if pos, ok := keyPos[kt.pos]; ok {
			if kt.inList != nil && !canKeyIN(pos) {
				extraTerms = append(extraTerms, kt)
			} else {
				keyTerms = append(keyTerms, kt)
			}
		} else {
			extraTerms = append(extraTerms, kt)
		}
	}
	equality := make(map[int]keyTerm)
	var lower, upper *keyTerm
	rangeAt := -1
	for _, kt := range keyTerms {
		if kt.op == "" || kt.op == "=" {
			continue
		}
		pos := keyPos[kt.pos]
		if rangeAt < 0 || pos < rangeAt {
			rangeAt = pos
		}
	}
	for _, kt := range keyTerms {
		pos := keyPos[kt.pos]
		switch kt.op {
		case "", "=":
			if _, dup := equality[pos]; dup {
				return nil, false
			}
			equality[pos] = kt
		case ">", ">=":
			if kt.lit.op == "Null" && !kt.notNull {
				return nil, false
			}
			if pos != rangeAt {
				if kt.nullTest && pos > rangeAt {
					continue
				}
				return nil, false
			}
			if lower != nil {
				return nil, false
			}
			cp := kt
			lower = &cp
		case "<", "<=":
			if kt.lit.op == "Null" && !kt.notNull {
				return nil, false
			}
			if pos != rangeAt {
				if kt.nullTest && pos > rangeAt {
					continue
				}
				return nil, false
			}
			if upper != nil {
				return nil, false
			}
			cp := kt
			upper = &cp
		default:
			return nil, false
		}
	}
	rangeLowerOp := ""
	if rangeAt >= 0 {
		if _, dup := equality[rangeAt]; dup {
			return nil, false
		}
		ordered := make([]keyTerm, 0, rangeAt+1)
		for i := 0; i < rangeAt; i++ {
			kt, ok := equality[i]
			if !ok {
				return nil, false
			}
			ordered = append(ordered, kt)
		}
		// C checks residual index columns before residual table columns.
		extraTerms = extraTerms[:0]
		for pos := rangeAt + 1; pos < len(idx.Columns); pos++ {
			for _, kt := range allTerms {
				if keyPos[kt.pos] == pos && (kt.op == "" || kt.op == "=" || kt.nullTest || kt.inList != nil) {
					extraTerms = append(extraTerms, kt)
				}
			}
		}
		for _, kt := range allTerms {
			if _, inIndex := keyPos[kt.pos]; !inIndex {
				extraTerms = append(extraTerms, kt)
			}
		}
		if lower != nil {
			ordered = append(ordered, *lower)
			rangeLowerOp = lower.op
		} else {
			ordered = append(ordered, keyTerm{pos: keyTerms[0].pos, op: "=",
				lit: explainSimpleLit{op: "Null", p1: 0, p3: 0, p4: Null(), text: "NULL"}})
		}
		keyTerms = ordered
	} else {
		if len(equality) != len(keyTerms) {
			return nil, false
		}
		ordered := make([]keyTerm, len(keyTerms))
		for pos, kt := range equality {
			if pos < 0 || pos >= len(ordered) {
				return nil, false
			}
			ordered[pos] = kt
		}
		for i := range ordered {
			if ordered[i].lit.op == "" {
				return nil, false
			}
		}
		keyTerms = ordered
	}
	// Reject literal/affinity combinations whose C program needs an extra
	// Affinity or RealAffinity instruction.
	for _, kt := range keyTerms {
		if kt.lit.op == "Null" {
			continue
		}
		aff := tab.Columns[kt.pos].affinity
		switch aff {
		case affText:
			if kt.lit.op != "String8" && kt.lit.op != "Blob" {
				return nil, false
			}
		case affNumeric, affInteger, affReal:
			if kt.lit.op == "String8" || kt.lit.op == "Int64" {
				return nil, false
			}
		}
	}
	// C emits an IN/NOT IN list containing NULL before the other residuals
	// when the IN column is part of the selected index. For other columns C
	// keeps the textual order.
	indexedCol := func(pos int) bool {
		if pos < 0 || pos >= len(tab.Columns) {
			return false
		}
		name := tab.Columns[pos].Name
		for _, col := range idx.Columns {
			if foldName(col) == foldName(name) {
				return true
			}
		}
		return false
	}
	frontINAt := -1
	for i, ex := range extraTerms {
		if ex.inList == nil {
			continue
		}
		if indexedCol(ex.pos) {
			if frontINAt >= 0 {
				return nil, false
			}
			frontINAt = i
		}
	}
	if frontINAt > 0 {
		ex := extraTerms[frontINAt]
		copy(extraTerms[1:frontINAt+1], extraTerms[0:frontINAt])
		extraTerms[0] = ex
	}
	inCount := 0
	for i, ex := range extraTerms {
		if ex.inList != nil {
			inCount++
			if len(ex.inList) == 2 && len(extraTerms) > 1 {
				if ex.pos < 0 {
					return nil, false
				}
				for j, other := range extraTerms {
					if j == i {
						continue
					}
					if other.inList != nil && len(other.inList) < 2 {
						return nil, false
					}
					if other.pos < 0 {
						return nil, false
					}
				}
				continue
			}
			if len(ex.inList) < 3 {
				if len(extraTerms) != 1 {
					return nil, false
				}
				continue
			}
			for j, other := range extraTerms {
				if j == i {
					continue
				}
				if other.inList != nil {
					if len(other.inList) < 2 {
						return nil, false
					}
					continue
				}
				if j > i && (other.like || other.between) {
					for k := i + 1; k < len(extraTerms); k++ {
						if k == j {
							continue
						}
						if extraTerms[k].like || extraTerms[k].between {
							if other.between && extraTerms[k].between &&
								(k == j+1 || k == j-1) {
								continue
							}
							return nil, false
						}
					}
				}
			}
			continue
		}
		if ex.nullTest {
			continue
		}
		if ex.lit.op == "Null" {
			return nil, false
		}
		if ex.like || ex.boolTest || ex.distinct {
			continue
		}
		aff := tab.Columns[ex.pos].affinity
		if aff == affText && ex.lit.op != "String8" && ex.lit.op != "Blob" {
			return nil, false
		}
		if (aff == affNumeric || aff == affInteger || aff == affReal) && (ex.lit.op == "String8" || ex.lit.op == "Int64") {
			return nil, false
		}
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			if isRowidName(name) {
				src = append(src, tab.RowidAlias)
				continue
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	indexPos := func(col int) int {
		for i, name := range idx.Columns {
			if col >= 0 && foldName(name) == foldName(tab.Columns[col].Name) {
				return i
			}
		}
		return -1
	}
	constantCols := make(map[int]bool)
	if rangeAt < 0 {
		for _, kt := range keyTerms {
			if kt.op == "" || kt.op == "=" {
				constantCols[kt.pos] = true
			}
		}
	} else {
		for i := 0; i < rangeAt && i < len(keyTerms); i++ {
			kt := keyTerms[i]
			if kt.op == "" || kt.op == "=" {
				constantCols[kt.pos] = true
			}
		}
	}
	for _, ex := range extraTerms {
		if ex.op == "" || ex.op == "=" {
			constantCols[ex.pos] = true
		}
	}
	dir := 0
	expectedPos := len(keyTerms)
	if rangeAt >= 0 {
		expectedPos = rangeAt
	}
	for i, name := range order {
		col := -1
		for ci, c := range tab.Columns {
			if foldName(c.Name) == foldName(name) {
				col = ci
				break
			}
		}
		if col >= 0 && constantCols[col] {
			continue
		}
		d := 1
		if orderDesc[i] {
			d = -1
		}
		if dir == 0 {
			dir = d
		} else if dir != d {
			return nil, false
		}
		if col < 0 || indexPos(col) != expectedPos {
			return nil, false
		}
		expectedPos++
	}
	reverse := dir < 0
	covering := len(src) > 0 && len(extraTerms) == 0
	if len(src) > 0 && !covering && rangeAt >= 0 {
		ok := true
		for _, ex := range extraTerms {
			if indexPos(ex.pos) < 0 {
				ok = false
				break
			}
		}
		covering = ok
	}
	for _, c := range src {
		if c != tab.RowidAlias && indexPos(c) < 0 {
			covering = false
			break
		}
	}
	type affinityRun struct {
		start int
		count int
		code  string
	}
	var affinityRuns []affinityRun
	prefixN := len(keyTerms)
	if rangeAt >= 0 {
		prefixN = rangeAt
	}
	firstNull, lastNull := -1, -1
	for i := 0; i < prefixN; i++ {
		if keyTerms[i].lit.op == "Null" {
			if firstNull < 0 {
				firstNull = i
			}
			lastNull = i
		}
	}
	rangeNull := rangeAt >= 0 && rangeAt < len(keyTerms) && keyTerms[rangeAt].lit.op == "Null" && keyTerms[rangeAt].notNull
	if rangeNull && !reverse {
		if firstNull < 0 {
			firstNull = rangeAt
		}
		lastNull = rangeAt
	}
	if firstNull >= 0 {
		codes := ""
		for i := firstNull; i <= lastNull; i++ {
			if keyTerms[i].lit.op != "Null" {
				codes += "A"
				continue
			}
			switch tab.Columns[keyTerms[i].pos].affinity {
			case affText:
				codes += "B"
			case affNumeric, affInteger, affReal:
				codes += "C"
			default:
				codes += "A"
			}
		}
		lead, trail := 0, len(codes)
		for lead < trail && codes[lead] == 'A' {
			lead++
		}
		for trail > lead && codes[trail-1] == 'A' {
			trail--
		}
		if trail > lead {
			affinityRuns = append(affinityRuns, affinityRun{start: firstNull + lead + 1, count: trail - lead, code: codes[lead:trail]})
		}
	}
	affN := len(affinityRuns)
	var rangeAffinity *affinityRun
	if reverse && rangeNull {
		code := ""
		switch tab.Columns[keyTerms[rangeAt].pos].affinity {
		case affText:
			code = "B"
		case affNumeric, affInteger, affReal:
			code = "C"
		}
		if code != "" {
			rangeAffinity = &affinityRun{start: rangeAt + 1, count: 1, code: code}
		}
	}
	rangeAffN := 0
	if rangeAffinity != nil {
		rangeAffN = 1
	}
	lastKeyNull := false
	if rangeAt >= 0 {
		lastKeyNull = rangeAt < len(keyTerms) && keyTerms[rangeAt].lit.op == "Null"
	} else {
		lastKeyNull = len(keyTerms) > 0 && keyTerms[len(keyTerms)-1].lit.op == "Null"
	}
	ncol := len(src)
	k := len(keyTerms)
	realOut := 0
	for _, c := range src {
		if c >= 0 && c != tab.RowidAlias && tab.Columns[c].affinity == affReal {
			realOut++
		}
	}
	extraN := len(extraTerms)
	addrShift := 0
	indexCursor := int64(1)
	if len(order) > 0 {
		addrShift = 1
		indexCursor = 2
	}
	regShift := 0
	tailShift := 0
	ifShift := 0
	if hasLimit {
		tailShift = 1
		if hasOffset {
			regShift = 3
			ifShift = 1
			addrShift += 4
			if limitZero {
				addrShift++
			}
		} else {
			regShift = 1
			addrShift++
			if limitZero {
				addrShift++
			}
		}
	}
	type twoValuePlan struct {
		active    bool
		col       []int64
		lit       []int64
		in1       []int64
		in2       []int64
		inSub     []int64
		cursor    []int64
		inFlag    []int64
		inKey     []int64
		bit       []int64
		aux       []int64
		aux2      []int64
		txLits    []explainSimpleLit
		txRegs    []int64
		dedupLits []explainSimpleLit
		dedupRegs []int64
		extraRegs int
	}
	two := twoValuePlan{}
	if inCount > 0 {
		two.active = true
		n := len(extraTerms)
		two.col = make([]int64, n)
		two.lit = make([]int64, n)
		two.in1 = make([]int64, n)
		two.in2 = make([]int64, n)
		two.inSub = make([]int64, n)
		two.cursor = make([]int64, n)
		two.inFlag = make([]int64, n)
		two.inKey = make([]int64, n)
		two.bit = make([]int64, n)
		two.aux = make([]int64, n)
		two.aux2 = make([]int64, n)
		for i := range two.lit {
			two.lit[i] = -1
		}
		base := int64(k + 2 + regShift)
		nextReg := base
		sharedCol := int64(k + 1 + regShift)
		curCol := sharedCol
		inSeen := false
		positiveIN := false
		freshDone := false
		betweenGapReg := int64(0)
		betweenGapRecUsed := false
		bitGapUsed := false
		ephBlock := int64(0)
		lastWasIN := false
		lastWasNegative := false
		allocLit := func(lit explainSimpleLit) int64 {
			for i, prev := range two.dedupLits {
				if sameExplainLit(prev, lit) {
					return two.dedupRegs[i]
				}
			}
			reg := nextReg
			nextReg++
			two.dedupLits = append(two.dedupLits, lit)
			two.dedupRegs = append(two.dedupRegs, reg)
			two.txLits = append(two.txLits, lit)
			two.txRegs = append(two.txRegs, reg)
			return reg
		}
		allocAuxLit := func(lit explainSimpleLit) int64 {
			reg := nextReg
			nextReg++
			two.txLits = append(two.txLits, lit)
			two.txRegs = append(two.txRegs, reg)
			return reg
		}
		ensureCol := func() {
			if inSeen && positiveIN && !freshDone {
				curCol = nextReg
				nextReg++
				freshDone = true
			}
		}
		for i := 0; i < len(extraTerms); i++ {
			ex := extraTerms[i]
			if ex.inList != nil {
				firstIN := !inSeen
				if len(ex.inList) >= 3 {
					if ex.inNot {
						if firstIN && i == 0 {
							two.inFlag[i] = int64(k + 1 + regShift)
							two.inSub[i] = int64(k + 2 + regShift)
							two.in1[i] = int64(k + 3 + regShift)
							two.in2[i] = two.in1[i] + 1
							two.col[i] = two.in1[i] + 2
							nextReg += 5
						} else if lastWasIN && !lastWasNegative {
							two.inFlag[i] = nextReg
							two.inSub[i] = two.inFlag[i] + 1
							two.in1[i] = two.inSub[i] + 1
							two.in2[i] = two.inSub[i] + 2
							two.col[i] = two.inSub[i] + 3
							nextReg = two.col[i] + 2
						} else {
							two.inFlag[i] = nextReg
							two.inSub[i] = two.inFlag[i] + 1
							two.in1[i] = curCol
							if betweenGapReg != 0 && !betweenGapRecUsed {
								two.in2[i] = betweenGapReg
								two.col[i] = two.inSub[i] + 1
								betweenGapRecUsed = true
							} else {
								two.in2[i] = two.inSub[i] + 1
								two.col[i] = two.inSub[i] + 2
							}
							nextReg = two.col[i] + 2
						}
						two.inKey[i] = two.col[i] + 1
						if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
							two.inKey[i] = two.col[i] + 2
							nextReg++
						}
						two.cursor[i] = indexCursor + 1 + ephBlock
						ephBlock++
						inSeen = true
						positiveIN = false
						freshDone = false
						curCol = two.inKey[i]
						lastWasIN = true
						lastWasNegative = true
						continue
					}
					if firstIN && i == 0 {
						two.inSub[i] = int64(k + 1 + regShift)
						two.in1[i] = int64(k + 2 + regShift)
						two.in2[i] = two.in1[i] + 1
						two.col[i] = two.in1[i] + 2
						nextReg += 3
					} else if !lastWasIN || lastWasNegative {
						two.inSub[i] = nextReg
						two.in1[i] = curCol
						if betweenGapReg != 0 && !betweenGapRecUsed {
							two.in2[i] = betweenGapReg
							two.col[i] = two.inSub[i] + 1
							nextReg = two.col[i] + 1
							betweenGapRecUsed = true
						} else {
							two.in2[i] = two.inSub[i] + 1
							two.col[i] = two.inSub[i] + 2
							nextReg += 3
						}
					} else {
						two.inSub[i] = nextReg
						two.in1[i] = two.inSub[i] + 1
						two.in2[i] = two.inSub[i] + 2
						two.col[i] = two.inSub[i] + 3
						nextReg += 4
					}
					if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
						nextReg++
					}
					two.cursor[i] = indexCursor + 1 + ephBlock
					ephBlock++
					inSeen = true
					positiveIN = true
					freshDone = false
					curCol = two.col[i]
					lastWasIN = true
					lastWasNegative = false
					continue
				}
				if !firstIN {
					ensureCol()
				}
				inSeen = true
				two.col[i] = curCol
				if ex.inNot {
					if betweenGapReg != 0 && !bitGapUsed {
						two.bit[i] = betweenGapReg
						bitGapUsed = true
					} else {
						two.bit[i] = nextReg
						nextReg++
					}
					two.in1[i] = allocLit(ex.inList[0])
					two.in2[i] = allocLit(ex.inList[1])
					curCol = two.bit[i]
					positiveIN = false
					lastWasNegative = true
				} else {
					positiveIN = true
					freshDone = false
					two.in1[i] = allocLit(ex.inList[0])
					two.in2[i] = allocLit(ex.inList[1])
					curCol = two.col[i]
					lastWasNegative = false
				}
				lastWasIN = true
				continue
			}
			if ex.like {
				ensureCol()
				lastWasIN = false
				lastWasNegative = false
				two.col[i] = curCol
				two.lit[i] = allocAuxLit(ex.lit)
				two.aux[i] = nextReg
				nextReg++
				if ex.escape != nil {
					two.aux2[i] = allocAuxLit(*ex.escape)
				}
				continue
			}
			if ex.between {
				if ex.op != ">=" {
					continue
				}
				if i+1 >= len(extraTerms) || !extraTerms[i+1].between || extraTerms[i+1].op != "<=" {
					return nil, false
				}
				ensureCol()
				lastWasIN = false
				lastWasNegative = false
				col := curCol
				nextReg++
				if betweenGapReg == 0 {
					betweenGapReg = nextReg - 1
				}
				lower := allocLit(ex.lit)
				upper := allocLit(extraTerms[i+1].lit)
				two.col[i] = col
				two.lit[i] = lower
				two.col[i+1] = col
				two.lit[i+1] = upper
				i++
				continue
			}
			ensureCol()
			lastWasIN = false
			lastWasNegative = false
			two.col[i] = curCol
			if !ex.nullTest && !ex.boolTest {
				two.lit[i] = allocLit(ex.lit)
			}
		}
		two.extraRegs = int(nextReg - base)
	}
	nullExtraN, likeExtraN := 0, 0
	betweenPairs := 0
	extraRegCount := 0
	literalInstrCount := 0
	betweenGapUsed := false
	inInstrExtra := 0
	inSeen := false
	inNotSeen := false
	inColDone := false
	for i := 0; i < len(extraTerms); i++ {
		ex := extraTerms[i]
		if ex.inList != nil {
			inSeen = true
			if ex.inNot {
				inNotSeen = true
				if len(ex.inList) == 2 {
					extraRegCount += 3
					inInstrExtra += 6
					for _, lit := range ex.inList {
						if lit.op == "Null" {
							inInstrExtra++
						}
					}
					literalInstrCount += 2
				} else {
					extraRegCount += 5
					if betweenGapUsed {
						extraRegCount--
					}
					inInstrExtra += 16 + 3*len(ex.inList)
					if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
						extraRegCount++
						inInstrExtra += 2
					}
				}
			} else if len(ex.inList) == 2 {
				extraRegCount += 2
				inInstrExtra += 2
				literalInstrCount += 2
			} else {
				extraRegCount += 3
				if betweenGapUsed {
					extraRegCount--
				}
				inInstrExtra += 7 + 3*len(ex.inList)
				if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
					extraRegCount++
					inInstrExtra += 2
				}
			}
			continue
		}
		if inSeen {
			if ex.like {
				if !inColDone {
					if !inNotSeen {
						extraRegCount++
					}
					inColDone = true
				}
				likeExtraN++
				extraRegCount += 2
				literalInstrCount++
				if ex.escape != nil {
					extraRegCount++
					literalInstrCount++
				}
				continue
			}
			if ex.between {
				if ex.op == ">=" {
					betweenPairs++
					if !inColDone {
						if !inNotSeen {
							extraRegCount++
						}
						inColDone = true
					}
					if !betweenGapUsed {
						extraRegCount++
						betweenGapUsed = true
					}
					litCount := 2
					if i+1 < len(extraTerms) && extraTerms[i+1].between && extraTerms[i+1].op == "<=" &&
						sameExplainLit(ex.lit, extraTerms[i+1].lit) {
						litCount = 1
					}
					extraRegCount += litCount
					literalInstrCount += litCount
					i++
				}
				continue
			}
			if !inColDone {
				if !inNotSeen {
					extraRegCount++
				}
				inColDone = true
			}
			if !ex.nullTest && !ex.boolTest {
				extraRegCount++
				literalInstrCount++
			}
			continue
		}
		if ex.like {
			likeExtraN++
			extraRegCount += 2
			literalInstrCount++
			if ex.escape != nil {
				extraRegCount++
				literalInstrCount++
			}
			continue
		}
		if ex.nullTest {
			nullExtraN++
			continue
		}
		if ex.between {
			if ex.op == ">=" {
				betweenPairs++
				if !betweenGapUsed {
					extraRegCount++
					betweenGapUsed = true
				}
				litCount := 2
				if i+1 < len(extraTerms) && extraTerms[i+1].between && extraTerms[i+1].op == "<=" &&
					sameExplainLit(ex.lit, extraTerms[i+1].lit) {
					litCount = 1
				}
				extraRegCount += litCount
				literalInstrCount += litCount
				i++
			}
			continue
		}
		if ex.boolTest {
			continue
		}
		extraRegCount++
		literalInstrCount++
	}
	if two.active {
		extraRegCount = two.extraRegs
		literalInstrCount = len(two.txLits)
		inInstrExtra = 0
		nullExtraN, likeExtraN, betweenPairs = 0, 0, 0
		for _, ex := range extraTerms {
			if ex.inList != nil {
				if ex.inNot {
					if len(ex.inList) == 2 {
						inInstrExtra += 6
						for _, lit := range ex.inList {
							if lit.op == "Null" {
								inInstrExtra++
							}
						}
					} else {
						inInstrExtra += 16 + 3*len(ex.inList)
						if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
							inInstrExtra += 2
						}
					}
				} else if len(ex.inList) == 2 {
					inInstrExtra += 2
				} else {
					inInstrExtra += 7 + 3*len(ex.inList)
					if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
						inInstrExtra += 2
					}
				}
			}
			if ex.nullTest {
				nullExtraN++
			}
			if ex.like {
				likeExtraN++
			}
			if ex.between && ex.op == ">=" {
				betweenPairs++
			}
		}
	}
	realExtra := 0
	for _, ex := range extraTerms {
		if ex.between && ex.op == "<=" {
			continue
		}
		if ex.pos >= 0 && ex.pos < len(tab.Columns) && tab.Columns[ex.pos].affinity == affReal {
			realExtra++
		}
	}
	extraInstr := 2*extraN - betweenPairs + likeExtraN + realExtra + inInstrExtra
	if nullExtraN > 0 && !covering && len(order) == 0 && rangeAt >= 0 {
		return nil, false
	}
	first := int64(k + 1 + regShift)
	if extraN > 0 {
		first = int64(k + 2 + regShift + extraRegCount)
	}
	keyCols := len(idx.Columns) + 1
	keyFmt := "k(" + strconv.Itoa(keyCols) + strings.Repeat(",", keyCols) + ")"
	keyComment := "key=r[" + strconv.Itoa(1+regShift) + "]"
	if k > 1 {
		keyComment = "key=r[" + strconv.Itoa(1+regShift) + ".." + strconv.Itoa(k+regShift) + "]"
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	appendLimit := func(data [][]Value, halt int) [][]Value {
		if !hasLimit {
			return data
		}
		intAddr, gotoAddr := 1, 2
		if len(order) > 0 {
			intAddr, gotoAddr = 2, 3
		}
		data = append(data, row(intAddr, "Integer", limitVal, 1, 0, Null(), 0,
			"r[1]="+strconv.FormatInt(limitVal, 10)+"; LIMIT counter"))
		if limitZero {
			data = append(data, row(gotoAddr, "Goto", 0, int64(halt), 0, Null(), 0, ""))
		}
		if hasOffset {
			addr := intAddr + 1
			if limitZero {
				addr++
			}
			data = append(data,
				row(addr, "Integer", offsetVal, 2, 0, Null(), 0,
					"r[2]="+strconv.FormatInt(offsetVal, 10)),
				row(addr+1, "MustBeInt", 2, 0, 0, Null(), 0, "OFFSET counter"),
				row(addr+2, "OffsetLimit", 1, 3, 2, Null(), 0,
					"if r[1]>0 then r[3]=r[1]+max(0,r[2]) else r[3]=(-1); LIMIT+OFFSET"),
			)
		}
		return data
	}
	decrRow := func(resultAt, halt int) []Value {
		return row(resultAt+1, "DecrJumpZero", 1, int64(halt), 0, Null(), 0,
			"if (--r[1])==0 goto "+strconv.Itoa(halt))
	}
	ifPosRow := func(addr, nextAt int) []Value {
		return row(addr, "IfPos", 2, int64(nextAt), 1, Null(), 0,
			"if r[2]>0 then r[2]-=1, goto "+strconv.Itoa(nextAt)+"; OFFSET")
	}
	emitExtra := func(data [][]Value, addr int, ex keyTerm, litReg, colReg int64, nextAt int) [][]Value {
		if ex.distinct {
			if pos := indexPos(ex.pos); pos >= 0 {
				data = append(data, row(addr, "Column", indexCursor, int64(pos), colReg, Null(), 0,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
			} else {
				data = append(data, row(addr, "Column", 0, int64(ex.pos), colReg, Null(), 0,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(ex.pos)))
			}
			addr++
			if tab.Columns[ex.pos].affinity == affReal {
				data = append(data, row(addr, "RealAffinity", colReg, 0, 0, Null(), 0, ""))
				addr++
			}
			p5 := int64(193)
			switch tab.Columns[ex.pos].affinity {
			case affText:
				p5 = 194
			case affNumeric:
				p5 = 195
			case affInteger:
				p5 = 196
			case affReal:
				p5 = 197
			}
			opcode := "Eq"
			sym := "=="
			if ex.distinctNot {
				opcode = "Ne"
				sym = "!="
			}
			data = append(data, row(addr, opcode, litReg, int64(nextAt), colReg, Text("BINARY-8"), p5,
				"if r["+strconv.FormatInt(colReg, 10)+"]"+sym+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(nextAt)))
			return data
		}
		if ex.boolTest {
			if pos := indexPos(ex.pos); pos >= 0 {
				data = append(data, row(addr, "Column", indexCursor, int64(pos), colReg, Null(), 0,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
			} else {
				data = append(data, row(addr, "Column", 0, int64(ex.pos), colReg, Null(), 0,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(ex.pos)))
			}
			addr++
			if tab.Columns[ex.pos].affinity == affReal {
				data = append(data, row(addr, "RealAffinity", colReg, 0, 0, Null(), 0, ""))
				addr++
			}
			data = append(data, row(addr, ex.boolOp, colReg, int64(nextAt), ex.boolP3, Null(), 0, ""))
			return data
		}
		if ex.like {
			resultReg := int64(k + 1 + regShift)
			patternReg := litReg
			escapeReg := colReg + 1
			if pos := indexPos(ex.pos); pos >= 0 {
				data = append(data, row(addr, "Column", indexCursor, int64(pos), colReg, Null(), 0,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
			} else {
				data = append(data, row(addr, "Column", 0, int64(ex.pos), colReg, Null(), 0,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(ex.pos)))
			}
			addr++
			if tab.Columns[ex.pos].affinity == affReal {
				data = append(data, row(addr, "RealAffinity", colReg, 0, 0, Null(), 0, ""))
				addr++
			}
			fn := "like"
			if ex.glob {
				fn = "glob"
			}
			nargs := int64(2)
			p1 := int64(1)
			lastReg := colReg
			if ex.escape != nil {
				nargs = 3
				p1 = 5
				lastReg = escapeReg
			}
			data = append(data, row(addr, "Function", p1, patternReg, resultReg, Text(fn+"("+strconv.FormatInt(nargs, 10)+")"), 0,
				"r["+strconv.FormatInt(resultReg, 10)+"]=func(r["+strconv.FormatInt(patternReg, 10)+".."+strconv.FormatInt(lastReg, 10)+"])"))
			addr++
			opcode := "IfNot"
			if ex.not {
				opcode = "If"
			}
			data = append(data, row(addr, opcode, resultReg, int64(nextAt), 1, Null(), 0, ""))
			return data
		}
		if ex.nullTest {
			colP5 := int64(128)
			if tab.Columns[ex.pos].affinity == affReal {
				colP5 = 0
			}
			if pos := indexPos(ex.pos); pos >= 0 {
				data = append(data, row(addr, "Column", indexCursor, int64(pos), colReg, Null(), colP5,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
			} else {
				data = append(data, row(addr, "Column", 0, int64(ex.pos), colReg, Null(), colP5,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(ex.pos)))
			}
			addr++
			if tab.Columns[ex.pos].affinity == affReal {
				data = append(data, row(addr, "RealAffinity", colReg, 0, 0, Null(), 0, ""))
				addr++
			}
			opcode, comment := "NotNull", "if r["+strconv.FormatInt(colReg, 10)+"]!=NULL goto "
			if ex.notNull {
				opcode, comment = "IsNull", "if r["+strconv.FormatInt(colReg, 10)+"]==NULL goto "
			}
			data = append(data, row(addr, opcode, colReg, int64(nextAt), 0, Null(), 0,
				comment+strconv.Itoa(nextAt)))
			return data
		}
		if !ex.between || ex.op != "<=" {
			if pos := indexPos(ex.pos); pos >= 0 {
				data = append(data, row(addr, "Column", indexCursor, int64(pos), colReg, Null(), 0,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
			} else {
				data = append(data, row(addr, "Column", 0, int64(ex.pos), colReg, Null(), 0,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(ex.pos)))
			}
			addr++
			if tab.Columns[ex.pos].affinity == affReal {
				data = append(data, row(addr, "RealAffinity", colReg, 0, 0, Null(), 0, ""))
				addr++
			}
		}
		p5 := int64(81)
		switch tab.Columns[ex.pos].affinity {
		case affText:
			p5 = 82
		case affNumeric:
			p5 = 83
		case affInteger:
			p5 = 84
		case affReal:
			p5 = 85
		}
		opcode := "Ne"
		switch ex.op {
		case "", "=":
			opcode = "Ne"
		case ">":
			opcode = "Le"
		case ">=":
			opcode = "Lt"
		case "<":
			opcode = "Ge"
		case "<=":
			opcode = "Gt"
		case "<>":
			opcode = "Eq"
		default:
			return nil
		}
		comment := "if r[" + strconv.FormatInt(colReg, 10) + "]!=" + "r[" + strconv.FormatInt(litReg, 10) + "] goto "
		switch opcode {
		case "Le":
			comment = "if r[" + strconv.FormatInt(colReg, 10) + "]<=" + "r[" + strconv.FormatInt(litReg, 10) + "] goto "
		case "Lt":
			comment = "if r[" + strconv.FormatInt(colReg, 10) + "]<" + "r[" + strconv.FormatInt(litReg, 10) + "] goto "
		case "Ge":
			comment = "if r[" + strconv.FormatInt(colReg, 10) + "]>=" + "r[" + strconv.FormatInt(litReg, 10) + "] goto "
		case "Gt":
			comment = "if r[" + strconv.FormatInt(colReg, 10) + "]>" + "r[" + strconv.FormatInt(litReg, 10) + "] goto "
		case "Eq":
			comment = "if r[" + strconv.FormatInt(colReg, 10) + "]==" + "r[" + strconv.FormatInt(litReg, 10) + "] goto "
		}
		data = append(data, row(addr, opcode, litReg, int64(nextAt), colReg, Text("BINARY-8"), p5,
			comment+strconv.Itoa(nextAt)))
		return data
	}
	emitExtraLike := func(data [][]Value, addr int, ex keyTerm, resultReg, patternReg, colReg, escapeReg int64, nextAt int) [][]Value {
		if pos := indexPos(ex.pos); pos >= 0 {
			data = append(data, row(addr, "Column", indexCursor, int64(pos), colReg, Null(), 0,
				"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
		} else {
			data = append(data, row(addr, "Column", 0, int64(ex.pos), colReg, Null(), 0,
				"r["+strconv.FormatInt(colReg, 10)+"]= cursor 0 column "+strconv.Itoa(ex.pos)))
		}
		addr++
		if tab.Columns[ex.pos].affinity == affReal {
			data = append(data, row(addr, "RealAffinity", colReg, 0, 0, Null(), 0, ""))
			addr++
		}
		fn := "like"
		if ex.glob {
			fn = "glob"
		}
		nargs := int64(2)
		p1 := int64(1)
		lastReg := colReg
		if ex.escape != nil {
			nargs = 3
			p1 = 5
			lastReg = escapeReg
		}
		data = append(data, row(addr, "Function", p1, patternReg, resultReg, Text(fn+"("+strconv.FormatInt(nargs, 10)+")"), 0,
			"r["+strconv.FormatInt(resultReg, 10)+"]=func(r["+strconv.FormatInt(patternReg, 10)+".."+strconv.FormatInt(lastReg, 10)+"])"))
		addr++
		opcode := "IfNot"
		if ex.not {
			opcode = "If"
		}
		data = append(data, row(addr, opcode, resultReg, int64(nextAt), 1, Null(), 0, ""))
		return data
	}

	emitInExtra := func(data [][]Value, addr int, ex keyTerm, nextAt int) [][]Value {
		colReg := int64(k + 1 + regShift)
		aff := tab.Columns[ex.pos].affinity
		if len(ex.inList) == 2 {
			lit1 := int64(k + 2 + regShift)
			lit2 := lit1 + 1
			if two.active {
				colReg = ex.inColReg
				lit1 = ex.inLitReg
				lit2 = ex.inRecReg
			}
			p5true := int64(65)
			p5cmp := int64(81)
			switch aff {
			case affText:
				p5true, p5cmp = 66, 82
			case affNumeric:
				p5true, p5cmp = 67, 83
			case affInteger:
				p5true, p5cmp = 68, 84
			case affReal:
				if db.ExplainINCopyAffinity {
					p5true, p5cmp = 67, 83
				} else {
					p5true, p5cmp = 69, 85
				}
			}
			inCur := int64(0)
			if indexPos(ex.pos) >= 0 {
				inCur = indexCursor
			}
			data = append(data,
				row(addr, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
				row(addr+1, "Column", inCur, int64(ex.pos), colReg, Null(), 0,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(inCur, 10)+" column "+strconv.Itoa(ex.pos)),
			)
			at := addr + 2
			if aff == affReal {
				data = append(data, row(at, "RealAffinity", colReg, 0, 0, Null(), 0, ""))
				at++
			}
			outAt := at + 2
			data = append(data,
				row(at, "Eq", colReg, int64(outAt), lit1, Text("BINARY-8"), p5true,
					"if r["+strconv.FormatInt(lit1, 10)+"]==r["+strconv.FormatInt(colReg, 10)+"] goto "+strconv.Itoa(outAt)),
				row(at+1, "Ne", colReg, int64(nextAt), lit2, Text("BINARY-8"), p5cmp,
					"if r["+strconv.FormatInt(lit2, 10)+"]!=r["+strconv.FormatInt(colReg, 10)+"] goto "+strconv.Itoa(nextAt)+"; end IN expr"),
			)
			return data
		}
		n := len(ex.inList)
		cursor := indexCursor + 1
		if ex.inCursor != 0 {
			cursor = ex.inCursor
		}
		subReg := ex.inSubReg
		litReg := ex.inLitReg
		recReg := ex.inRecReg
		inColReg := ex.inColReg
		retAt := addr + 5 + 3*n
		inCur := int64(0)
		if indexPos(ex.pos) >= 0 {
			inCur = indexCursor
		}
		data = append(data,
			row(addr, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
			row(addr+1, "BeginSubrtn", 0, subReg, 0, Null(), 0,
				"r["+strconv.FormatInt(subReg, 10)+"]=NULL"),
			row(addr+2, "Once", 0, int64(retAt), 0, Null(), 0, ""),
			row(addr+3, "OpenEphemeral", cursor, 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
		)
		recP4 := Text(explainINAffinity(aff))
		for i, it := range ex.inList {
			a := addr + 4 + 3*i
			data = append(data,
				row(a, it.op, it.p1, litReg, it.p3, it.p4, 0, "r["+strconv.FormatInt(litReg, 10)+"]="+it.text),
				row(a+1, "MakeRecord", litReg, 1, recReg, recP4, 0,
					"r["+strconv.FormatInt(recReg, 10)+"]=mkrec(r["+strconv.FormatInt(litReg, 10)+"])"),
				row(a+2, "IdxInsert", cursor, recReg, litReg, Int(1), 0,
					"key=r["+strconv.FormatInt(recReg, 10)+"]"),
			)
		}
		data = append(data,
			row(addr+4+3*n, "NullRow", cursor, 0, 0, Null(), 0, ""),
			row(addr+5+3*n, "Return", subReg, int64(addr+2), 1, Null(), 0, ""),
			row(addr+6+3*n, "Column", inCur, int64(ex.pos), inColReg, Null(), 0,
				"r["+strconv.FormatInt(inColReg, 10)+"]= cursor "+strconv.FormatInt(inCur, 10)+" column "+strconv.Itoa(ex.pos)),
		)
		at := addr + 7 + 3*n
		if aff == affReal {
			data = append(data, row(at, "RealAffinity", inColReg, 0, 0, Null(), 0, ""))
			at++
		}
		copyIN := db.ExplainINCopyAffinity && aff != affBlob
		probeReg := inColReg
		if copyIN {
			copyReg := inColReg + 1
			data = append(data,
				row(at, "Copy", inColReg, copyReg, 0, Null(), 0,
					"r["+strconv.FormatInt(copyReg, 10)+"]=r["+strconv.FormatInt(inColReg, 10)+"]"),
				row(at+1, "Affinity", copyReg, 1, 0, Text(explainINAffinity(aff)), 0,
					"affinity(r["+strconv.FormatInt(copyReg, 10)+"])"),
			)
			at += 2
			probeReg = copyReg
		}
		data = append(data,
			row(at, "IsNull", probeReg, int64(nextAt), 0, Null(), 0,
				"if r["+strconv.FormatInt(probeReg, 10)+"]==NULL goto "+strconv.Itoa(nextAt)),
			row(at+1, "NotFound", cursor, int64(nextAt), probeReg, Int(1), 0,
				"key=r["+strconv.FormatInt(probeReg, 10)+"]; end IN expr"),
		)
		return data
	}
	emitNotInExtra := func(data [][]Value, addr int, ex keyTerm, nextAt int) [][]Value {
		aff := tab.Columns[ex.pos].affinity
		trueCode := int64(65)
		switch aff {
		case affText:
			trueCode = 66
		case affNumeric:
			trueCode = 67
		case affInteger:
			trueCode = 68
		case affReal:
			if db.ExplainINCopyAffinity {
				trueCode = 67
			} else {
				trueCode = 69
			}
		}
		if len(ex.inList) == 2 {
			colReg := int64(k + 1 + regShift)
			bitReg := int64(k + 2 + regShift)
			lit1 := int64(k + 3 + regShift)
			lit2 := lit1 + 1
			if two.active {
				colReg = ex.inColReg
				bitReg = ex.inBitReg
				lit1 = ex.inLitReg
				lit2 = ex.inRecReg
			}
			inCur := int64(0)
			if indexPos(ex.pos) >= 0 {
				inCur = indexCursor
			}
			data = append(data,
				row(addr, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
				row(addr+1, "Column", inCur, int64(ex.pos), colReg, Null(), 0,
					"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(inCur, 10)+" column "+strconv.Itoa(ex.pos)),
			)
			at := addr + 2
			if aff == affReal {
				data = append(data, row(at, "RealAffinity", colReg, 0, 0, Null(), 0, ""))
				at++
			}
			null1 := ex.inList[0].op == "Null"
			null2 := ex.inList[1].op == "Null"
			extraNull := 0
			if null1 {
				extraNull++
			}
			if null2 {
				extraNull++
			}
			skipAt := addr + 7 + extraNull
			outAt := addr + 8 + extraNull
			if aff == affReal {
				skipAt++
				outAt++
			}
			data = append(data,
				row(at, "BitAnd", colReg, colReg, bitReg, Null(), 0,
					"r["+strconv.FormatInt(bitReg, 10)+"]=r["+strconv.FormatInt(colReg, 10)+"]&r["+strconv.FormatInt(colReg, 10)+"]"),
			)
			at++
			if null1 {
				data = append(data,
					row(at, "BitAnd", bitReg, lit1, bitReg, Null(), 0,
						"r["+strconv.FormatInt(bitReg, 10)+"]=r["+strconv.FormatInt(bitReg, 10)+"]&r["+strconv.FormatInt(lit1, 10)+"]"),
				)
				at++
			}
			data = append(data,
				row(at, "Eq", colReg, int64(skipAt), lit1, Text("BINARY-8"), trueCode,
					"if r["+strconv.FormatInt(lit1, 10)+"]==r["+strconv.FormatInt(colReg, 10)+"] goto "+strconv.Itoa(skipAt)),
			)
			at++
			if null2 {
				data = append(data,
					row(at, "BitAnd", bitReg, lit2, bitReg, Null(), 0,
						"r["+strconv.FormatInt(bitReg, 10)+"]=r["+strconv.FormatInt(bitReg, 10)+"]&r["+strconv.FormatInt(lit2, 10)+"]"),
				)
				at++
			}
			data = append(data,
				row(at, "Eq", colReg, int64(skipAt), lit2, Text("BINARY-8"), trueCode,
					"if r["+strconv.FormatInt(lit2, 10)+"]==r["+strconv.FormatInt(colReg, 10)+"] goto "+strconv.Itoa(skipAt)),
				row(at+1, "IsNull", bitReg, int64(nextAt), 0, Null(), 0,
					"if r["+strconv.FormatInt(bitReg, 10)+"]==NULL goto "+strconv.Itoa(nextAt)),
				row(at+2, "Goto", 0, int64(outAt), 0, Null(), 0, "end IN expr"),
				row(at+3, "Goto", 0, int64(nextAt), 0, Null(), 0, ""),
			)
			return data
		}
		n := len(ex.inList)
		cursor := indexCursor + 1
		if ex.inCursor != 0 {
			cursor = ex.inCursor
		}
		subReg := ex.inSubReg
		flagReg := ex.inFlagReg
		litReg := ex.inLitReg
		recReg := ex.inRecReg
		colReg := ex.inColReg
		copyIN := db.ExplainINCopyAffinity && aff != affBlob
		extra := 0
		if aff == affReal {
			extra++
		}
		if copyIN {
			extra += 2
		}
		keyReg := colReg + 1
		probeReg := colReg
		if copyIN {
			keyReg = colReg + 2
			probeReg = colReg + 1
		}
		outAt := addr + 18 + 3*n + extra
		retAt := addr + 5 + 3*n
		inCur := int64(0)
		if indexPos(ex.pos) >= 0 {
			inCur = indexCursor
		}
		recP4 := Text(explainINAffinity(aff))
		data = append(data,
			row(addr, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
			row(addr+1, "BeginSubrtn", 0, subReg, 0, Null(), 0,
				"r["+strconv.FormatInt(subReg, 10)+"]=NULL"),
			row(addr+2, "Once", 0, int64(retAt), 0, Null(), 0, ""),
			row(addr+3, "OpenEphemeral", cursor, 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
		)
		for i, it := range ex.inList {
			a := addr + 4 + 3*i
			data = append(data,
				row(a, it.op, it.p1, litReg, it.p3, it.p4, 0, "r["+strconv.FormatInt(litReg, 10)+"]="+it.text),
				row(a+1, "MakeRecord", litReg, 1, recReg, recP4, 0,
					"r["+strconv.FormatInt(recReg, 10)+"]=mkrec(r["+strconv.FormatInt(litReg, 10)+"])"),
				row(a+2, "IdxInsert", cursor, recReg, litReg, Int(1), 0,
					"key=r["+strconv.FormatInt(recReg, 10)+"]"),
			)
		}
		at := addr + 4 + 3*n
		data = append(data,
			row(at, "NullRow", cursor, 0, 0, Null(), 0, ""),
			row(at+1, "Return", subReg, int64(addr+2), 1, Null(), 0, ""),
			row(at+2, "Integer", 0, flagReg, 0, Null(), 0, "r["+strconv.FormatInt(flagReg, 10)+"]=0"),
			row(at+3, "Rewind", cursor, int64(at+5), 0, Null(), 0, ""),
			row(at+4, "Column", cursor, 0, flagReg, Null(), 128,
				"r["+strconv.FormatInt(flagReg, 10)+"]=first_entry_in("+strconv.FormatInt(cursor, 10)+")"),
			row(at+5, "Column", inCur, int64(ex.pos), colReg, Null(), 0,
				"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(inCur, 10)+" column "+strconv.Itoa(ex.pos)),
		)
		at += 6
		if aff == affReal {
			data = append(data, row(at, "RealAffinity", colReg, 0, 0, Null(), 0, ""))
			at++
		}
		if copyIN {
			copyReg := colReg + 1
			data = append(data,
				row(at, "Copy", colReg, copyReg, 0, Null(), 0,
					"r["+strconv.FormatInt(copyReg, 10)+"]=r["+strconv.FormatInt(colReg, 10)+"]"),
				row(at+1, "Affinity", copyReg, 1, 0, Text(explainINAffinity(aff)), 0,
					"affinity(r["+strconv.FormatInt(copyReg, 10)+"])"),
			)
			at += 2
		}
		data = append(data,
			row(at, "IsNull", probeReg, int64(at+3), 0, Null(), 0,
				"if r["+strconv.FormatInt(probeReg, 10)+"]==NULL goto "+strconv.Itoa(at+3)),
			row(at+1, "Found", cursor, int64(at+7), probeReg, Int(1), 0,
				"key=r["+strconv.FormatInt(probeReg, 10)+"]"),
			row(at+2, "NotNull", flagReg, int64(outAt), 0, Null(), 0,
				"if r["+strconv.FormatInt(flagReg, 10)+"]!=NULL goto "+strconv.Itoa(outAt)),
			row(at+3, "Rewind", cursor, int64(outAt), 0, Null(), 0, ""),
			row(at+4, "Column", cursor, 0, keyReg, Null(), 0,
				"r["+strconv.FormatInt(keyReg, 10)+"]= cursor "+strconv.FormatInt(cursor, 10)+" column 0"),
			row(at+5, "Ne", probeReg, int64(outAt), keyReg, Text("BINARY-8"), 0,
				"if r["+strconv.FormatInt(keyReg, 10)+"]!=r["+strconv.FormatInt(probeReg, 10)+"] goto "+strconv.Itoa(outAt)),
			row(at+6, "Goto", 0, int64(nextAt), 0, Null(), 0, "end IN expr"),
			row(at+7, "Goto", 0, int64(nextAt), 0, Null(), 0, ""),
		)
		return data
	}

	emitExtraTerms := func(data [][]Value, addr, nextAt int) ([][]Value, int) {
		regIdx := 0
		betweenGapUsed := false
		betweenGapReg := int64(0)
		var betweenLit explainSimpleLit
		var betweenLowerReg int64
		haveBetweenLit := false
		inSeen := false
		inNotSeen := false
		inColReg := int64(0)
		inKeyReg := int64(0)
		if two.active {
			for i, ex := range extraTerms {
				realCol := ex.pos >= 0 && ex.pos < len(tab.Columns) && tab.Columns[ex.pos].affinity == affReal
				if ex.inList != nil {
					ex.inSubReg = two.inSub[i]
					ex.inCursor = two.cursor[i]
					ex.inFlagReg = two.inFlag[i]
					ex.inKeyReg = two.inKey[i]
					ex.inColReg = two.col[i]
					ex.inLitReg = two.in1[i]
					ex.inRecReg = two.in2[i]
					ex.inBitReg = two.bit[i]
					if ex.inNot {
						data = emitNotInExtra(data, addr, ex, nextAt)
						if len(ex.inList) == 2 {
							addr += 8
							for _, lit := range ex.inList {
								if lit.op == "Null" {
									addr++
								}
							}
						} else {
							addr += 18 + 3*len(ex.inList)
							if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
								addr += 2
							}
						}
					} else {
						data = emitInExtra(data, addr, ex, nextAt)
						if len(ex.inList) == 2 {
							addr += 4
						} else {
							addr += 9 + 3*len(ex.inList)
							if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
								addr += 2
							}
						}
					}
					if realCol {
						addr++
					}
					continue
				}
				if ex.like {
					data = emitExtraLike(data, addr, ex, two.col[i], two.lit[i], two.aux[i], two.aux2[i], nextAt)
					addr += 3
					if realCol {
						addr++
					}
					continue
				}
				if ex.between {
					data = emitExtra(data, addr, ex, two.lit[i], two.col[i], nextAt)
					if ex.op == ">=" {
						addr += 2
						if realCol {
							addr++
						}
					} else {
						addr++
					}
					continue
				}
				data = emitExtra(data, addr, ex, two.lit[i], two.col[i], nextAt)
				addr += 2
				if realCol {
					addr++
				}
			}
			return data, addr
		}
		for ei, ex := range extraTerms {
			realCol := ex.pos >= 0 && ex.pos < len(tab.Columns) && tab.Columns[ex.pos].affinity == affReal
			if ex.inList != nil {
				inSeen = true
				if ex.inNot {
					inNotSeen = true
					inCopy := db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob
					if ei == 0 {
						ex.inFlagReg = int64(k + 1 + regShift)
						ex.inSubReg = int64(k + 2 + regShift)
						ex.inLitReg = int64(k + 3 + regShift)
						ex.inRecReg = ex.inLitReg + 1
						ex.inColReg = ex.inLitReg + 2
						ex.inKeyReg = ex.inColReg + 1
						if inCopy {
							ex.inKeyReg = ex.inColReg + 2
						}
						inKeyReg = ex.inKeyReg
					} else {
						ex.inFlagReg = int64(k + 2 + regShift + regIdx)
						ex.inSubReg = ex.inFlagReg + 1
						ex.inLitReg = int64(k + 1 + regShift)
						if betweenGapUsed {
							ex.inRecReg = betweenGapReg
							ex.inColReg = ex.inSubReg + 1
							ex.inKeyReg = ex.inSubReg + 2
							if inCopy {
								ex.inKeyReg = ex.inSubReg + 3
							}
						} else {
							ex.inRecReg = ex.inSubReg + 1
							ex.inColReg = ex.inSubReg + 2
							ex.inKeyReg = ex.inSubReg + 3
							if inCopy {
								ex.inKeyReg = ex.inSubReg + 4
							}
						}
						inKeyReg = ex.inKeyReg
					}
				} else if ei == 0 {
					ex.inSubReg = int64(k + 1 + regShift)
					ex.inLitReg = int64(k + 2 + regShift)
					ex.inRecReg = ex.inLitReg + 1
					ex.inColReg = ex.inLitReg + 2
				} else {
					ex.inSubReg = int64(k + 2 + regShift + regIdx)
					ex.inLitReg = int64(k + 1 + regShift)
					if betweenGapUsed {
						ex.inRecReg = betweenGapReg
						ex.inColReg = ex.inSubReg + 1
					} else {
						ex.inRecReg = ex.inSubReg + 1
						ex.inColReg = ex.inSubReg + 2
					}
				}
				if ex.inNot {
					data = emitNotInExtra(data, addr, ex, nextAt)
					if len(ex.inList) == 2 {
						addr += 8
						for _, lit := range ex.inList {
							if lit.op == "Null" {
								addr++
							}
						}
						regIdx += 3
					} else {
						addr += 18 + 3*len(ex.inList)
						regIdx += 5
						if betweenGapUsed {
							regIdx--
						}
						if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
							addr += 2
							regIdx++
						}
					}
				} else {
					data = emitInExtra(data, addr, ex, nextAt)
					if len(ex.inList) == 2 {
						addr += 4
						regIdx += 2
					} else {
						addr += 9 + 3*len(ex.inList)
						regIdx += 3
						if betweenGapUsed {
							regIdx--
						}
						if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
							addr += 2
							regIdx++
						}
					}
				}
				if realCol {
					addr++
				}
				continue
			}
			if inSeen {
				if ex.like {
					if inColReg == 0 {
						if inNotSeen {
							inColReg = inKeyReg
						} else {
							inColReg = int64(k + 2 + regShift + regIdx)
							regIdx++
						}
					}
					resultReg := inColReg
					patternReg := int64(k + 2 + regShift + regIdx)
					regIdx++
					colReg := int64(k + 2 + regShift + regIdx)
					regIdx++
					escapeReg := int64(0)
					if ex.escape != nil {
						escapeReg = int64(k + 2 + regShift + regIdx)
						regIdx++
					}
					data = emitExtraLike(data, addr, ex, resultReg, patternReg, colReg, escapeReg, nextAt)
					addr += 3
					if realCol {
						addr++
					}
					continue
				}
				if ex.between {
					if ex.op == ">=" {
						if inColReg == 0 {
							if inNotSeen {
								inColReg = inKeyReg
							} else {
								inColReg = int64(k + 2 + regShift + regIdx)
								regIdx++
							}
						}
						if !betweenGapUsed {
							regIdx++
							betweenGapUsed = true
						}
						litReg := int64(k + 2 + regShift + regIdx)
						regIdx++
						betweenLit = ex.lit
						betweenLowerReg = litReg
						haveBetweenLit = true
						data = emitExtra(data, addr, ex, litReg, inColReg, nextAt)
						addr += 2
						if realCol {
							addr++
						}
						continue
					}
					litReg := betweenLowerReg
					if !haveBetweenLit || !sameExplainLit(betweenLit, ex.lit) {
						litReg = int64(k + 2 + regShift + regIdx)
						regIdx++
					}
					haveBetweenLit = false
					data = emitExtra(data, addr, ex, litReg, inColReg, nextAt)
					addr++
					continue
				}
				if inColReg == 0 {
					if inNotSeen {
						inColReg = inKeyReg
					} else {
						inColReg = int64(k + 2 + regShift + regIdx)
						regIdx++
					}
				}
				if ex.nullTest || ex.boolTest {
					data = emitExtra(data, addr, ex, 0, inColReg, nextAt)
					addr += 2
					if realCol {
						addr++
					}
					continue
				}
				litReg := int64(k + 2 + regShift + regIdx)
				regIdx++
				data = emitExtra(data, addr, ex, litReg, inColReg, nextAt)
				addr += 2
				if realCol {
					addr++
				}
				continue
			}
			if ex.distinct {
				litReg := int64(k + 2 + regShift + regIdx)
				data = emitExtra(data, addr, ex, litReg, int64(k+1+regShift), nextAt)
				regIdx++
				addr += 2
				if realCol {
					addr++
				}
				continue
			}
			if ex.boolTest {
				data = emitExtra(data, addr, ex, 0, int64(k+1+regShift), nextAt)
				addr += 2
				if realCol {
					addr++
				}
				continue
			}
			if ex.like {
				litReg := int64(k + 2 + regShift + regIdx)
				colReg := litReg + 1
				data = emitExtra(data, addr, ex, litReg, colReg, nextAt)
				regIdx += 2
				if ex.escape != nil {
					regIdx++
				}
				addr += 3
				if realCol {
					addr++
				}
				continue
			}
			if ex.nullTest {
				data = emitExtra(data, addr, ex, 0, int64(k+1+regShift), nextAt)
				addr += 2
				if realCol {
					addr++
				}
				continue
			}
			if ex.between {
				if ex.op == ">=" {
					if !betweenGapUsed {
						regIdx++
						betweenGapUsed = true
						betweenGapReg = int64(k + 2 + regShift + regIdx - 1)
					}
					litReg := int64(k + 2 + regShift + regIdx)
					betweenLit = ex.lit
					betweenLowerReg = litReg
					haveBetweenLit = true
					data = emitExtra(data, addr, ex, litReg, int64(k+1+regShift), nextAt)
					regIdx++
					addr += 2
					if realCol {
						addr++
					}
					continue
				}
				if haveBetweenLit && sameExplainLit(betweenLit, ex.lit) {
					data = emitExtra(data, addr, ex, betweenLowerReg, int64(k+1+regShift), nextAt)
					addr++
					continue
				}
				haveBetweenLit = false
				litReg := int64(k + 2 + regShift + regIdx)
				data = emitExtra(data, addr, ex, litReg, int64(k+1+regShift), nextAt)
				regIdx++
				addr++
				continue
			}
			litReg := int64(k + 2 + regShift + regIdx)
			data = emitExtra(data, addr, ex, litReg, int64(k+1+regShift), nextAt)
			regIdx++
			addr += 2
			if realCol {
				addr++
			}
		}
		return data, addr
	}
	if covering {
		if reverse {
			if rangeAt < 0 {
				litStart := 2 + addrShift
				seekAt := litStart + k + affN
				idxAt := seekAt + 1
				colStart := idxAt + 1
				resultAt := colStart + ifShift + realOut + ncol
				nextAt := resultAt + 1 + tailShift
				halt := nextAt + 1
				txAddr := halt + 1
				gotoAddr := txAddr + 1
				data := [][]Value{
					row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
					row(1, "Noop", 1, int64(ncol+len(order)+1), 0, Null(), 0, ""),
				}
				data = appendLimit(data, halt)
				data = append(data, row(1+addrShift, "OpenRead", indexCursor, int64(idx.RootPage), 0, Text(keyFmt), 2,
					"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name))
				for i, kt := range keyTerms {
					reg := int64(1 + i + regShift)
					data = append(data, row(litStart+i, kt.lit.op, kt.lit.p1, reg, kt.lit.p3, kt.lit.p4, 0,
						"r["+strconv.FormatInt(reg, 10)+"]="+kt.lit.text))
				}
				for i, run := range affinityRuns {
					comment := "affinity(r[" + strconv.Itoa(run.start+regShift) + "])"
					if run.count > 1 {
						comment = "affinity(r[" + strconv.Itoa(run.start+regShift) + ".." + strconv.Itoa(run.start+run.count-1+regShift) + "])"
					}
					data = append(data, row(litStart+k+i, "Affinity", int64(run.start+regShift), int64(run.count), 0, Text(run.code), 0, comment))
				}
				data = append(data,
					row(seekAt, "SeekLE", indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment),
					row(idxAt, "IdxLT", indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment),
				)
				if hasOffset {
					data = append(data, ifPosRow(colStart, nextAt))
				}
				outAddr := colStart + ifShift
				for i, c := range src {
					out := first + int64(i)
					if c == tab.RowidAlias {
						data = append(data, row(outAddr, "IdxRowid", indexCursor, out, 0, Null(), 0,
							"r["+strconv.FormatInt(out, 10)+"]=rowid; "+tab.Name+".rowid"))
						outAddr++
						continue
					}
					pos := indexPos(c)
					if pos < 0 {
						return nil, false
					}
					data = append(data, row(outAddr, "Column", indexCursor, int64(pos), out, Null(), 0,
						"r["+strconv.FormatInt(out, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
					outAddr++
					if tab.Columns[c].affinity == affReal {
						data = append(data, row(outAddr, "RealAffinity", out, 0, 0, Null(), 0, ""))
						outAddr++
					}
				}
				out := "output=r[" + strconv.FormatInt(first, 10) + "]"
				if ncol > 1 {
					out = "output=r[" + strconv.FormatInt(first, 10) + ".." + strconv.FormatInt(first+int64(ncol)-1, 10) + "]"
				}
				data = append(data, row(resultAt, "ResultRow", first, int64(ncol), 0, Null(), 0, out))
				if hasLimit {
					data = append(data, decrRow(resultAt, halt))
				}
				data = append(data,
					row(nextAt, "Prev", indexCursor, int64(idxAt), 0, Null(), 0, ""),
					row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
					row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
					row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""),
				)
				return data, true
			}
			p := rangeAt
			litStart := 2 + addrShift
			affPos := litStart + p
			if upper != nil {
				affPos++
			}
			seekAt := affPos + affN
			idxAt := seekAt + 2 + rangeAffN
			colStart := idxAt + 1
			resultAt := colStart + ifShift + realOut + extraInstr + ncol
			nextAt := resultAt + 1 + tailShift
			halt := nextAt + 1
			txAddr := halt + 1
			gotoAddr := txAddr + 1 + literalInstrCount
			data := [][]Value{
				row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
			}
			if len(order) > 0 {
				data = append(data, row(1, "Noop", 1, int64(ncol+len(order)+1), 0, Null(), 0, ""))
			}
			data = appendLimit(data, halt)
			data = append(data, row(1+addrShift, "OpenRead", indexCursor, int64(idx.RootPage), 0, Text(keyFmt), 0,
				"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name))
			for i := 0; i < p; i++ {
				kt := keyTerms[i]
				reg := int64(1 + i + regShift)
				data = append(data, row(litStart+i, kt.lit.op, kt.lit.p1, reg, kt.lit.p3, kt.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+kt.lit.text))
			}
			reg := int64(k + regShift)
			if upper != nil {
				data = append(data, row(litStart+p, upper.lit.op, upper.lit.p1, reg, upper.lit.p3, upper.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+upper.lit.text))
			}
			for i, run := range affinityRuns {
				comment := "affinity(r[" + strconv.Itoa(run.start+regShift) + "])"
				if run.count > 1 {
					comment = "affinity(r[" + strconv.Itoa(run.start+regShift) + ".." + strconv.Itoa(run.start+run.count-1+regShift) + "])"
				}
				data = append(data, row(affPos+i, "Affinity", int64(run.start+regShift), int64(run.count), 0, Text(run.code), 0, comment))
			}
			if upper != nil {
				seekOp := "SeekLE"
				if upper.op == "<" {
					seekOp = "SeekLT"
				}
				data = append(data, row(seekAt, seekOp, indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment))
			} else if p > 0 {
				seekComment := "key=r[" + strconv.Itoa(1+regShift) + "]"
				if p > 1 {
					seekComment = "key=r[" + strconv.Itoa(1+regShift) + ".." + strconv.Itoa(p+regShift) + "]"
				}
				data = append(data, row(seekAt, "SeekLE", indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(p)), 0, seekComment))
			} else {
				data = append(data, row(seekAt, "Last", indexCursor, int64(halt), int64(1+regShift), Int(0), 0, ""))
			}
			if lower != nil {
				data = append(data, row(seekAt+1, lower.lit.op, lower.lit.p1, reg, lower.lit.p3, lower.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+lower.lit.text))
			} else {
				data = append(data, row(seekAt+1, "Null", 0, reg, 0, Null(), 0,
					"r["+strconv.FormatInt(reg, 10)+"]=NULL"))
			}
			if rangeAffinity != nil {
				data = append(data, row(seekAt+2, "Affinity", int64(rangeAffinity.start+regShift), int64(rangeAffinity.count), 0, Text(rangeAffinity.code), 0,
					"affinity(r["+strconv.Itoa(rangeAffinity.start+regShift)+"])"))
			}
			idxOp := "IdxLE"
			if lower != nil && lower.op == ">=" {
				idxOp = "IdxLT"
			}
			data = append(data, row(idxAt, idxOp, indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment))
			addr := colStart
			data, addr = emitExtraTerms(data, addr, nextAt)
			if hasOffset {
				data = append(data, ifPosRow(addr, nextAt))
				addr += ifShift
			}
			for i, c := range src {
				out := first + int64(i)
				if c == tab.RowidAlias {
					data = append(data, row(addr, "IdxRowid", indexCursor, out, 0, Null(), 0,
						"r["+strconv.FormatInt(out, 10)+"]=rowid; "+tab.Name+".rowid"))
					addr++
					continue
				}
				pos := indexPos(c)
				if pos < 0 {
					return nil, false
				}
				data = append(data, row(addr, "Column", indexCursor, int64(pos), out, Null(), 0,
					"r["+strconv.FormatInt(out, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
				addr++
				if tab.Columns[c].affinity == affReal {
					data = append(data, row(addr, "RealAffinity", out, 0, 0, Null(), 0, ""))
					addr++
				}
			}
			out := "output=r[" + strconv.FormatInt(first, 10) + "]"
			if ncol > 1 {
				out = "output=r[" + strconv.FormatInt(first, 10) + ".." + strconv.FormatInt(first+int64(ncol)-1, 10) + "]"
			}
			data = append(data, row(resultAt, "ResultRow", first, int64(ncol), 0, Null(), 0, out))
			if hasLimit {
				data = append(data, decrRow(resultAt, halt))
			}
			data = append(data,
				row(nextAt, "Prev", indexCursor, int64(idxAt), 0, Null(), 0, ""),
				row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
				row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
			)
			litIdx := 0
			for i := range extraTerms {
				ex := &extraTerms[i]
				if ex.nullTest {
					continue
				}
				reg := int64(k + 2 + litIdx + regShift)
				data = append(data, row(txAddr+1+litIdx, ex.lit.op, ex.lit.p1, reg, ex.lit.p3, ex.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+ex.lit.text))
				litIdx++
			}
			data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
			return data, true
		}
		if rangeAt >= 0 {
			p := rangeAt
			litStart := 2 + addrShift
			seekAt := litStart + k + affN
			hasIdx := true
			idxAt := seekAt + 1
			if upper != nil {
				idxAt = seekAt + 2
			} else if p == 0 {
				hasIdx = false
			}
			colStart := seekAt + 1
			if hasIdx {
				colStart = idxAt + 1
			}
			resultAt := colStart + ifShift + realOut + extraInstr + ncol
			nextAt := resultAt + 1 + tailShift
			halt := nextAt + 1
			txAddr := halt + 1
			gotoAddr := txAddr + 1 + literalInstrCount
			data := [][]Value{
				row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
			}
			if len(order) > 0 {
				data = append(data, row(1, "Noop", 1, int64(ncol+len(order)+1), 0, Null(), 0, ""))
			}
			data = appendLimit(data, halt)
			data = append(data, row(1+addrShift, "OpenRead", indexCursor, int64(idx.RootPage), 0, Text(keyFmt), 0,
				"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name))
			for i, kt := range keyTerms {
				reg := int64(1 + i + regShift)
				data = append(data, row(litStart+i, kt.lit.op, kt.lit.p1, reg, kt.lit.p3, kt.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+kt.lit.text))
			}
			for i, run := range affinityRuns {
				comment := "affinity(r[" + strconv.Itoa(run.start+regShift) + "])"
				if run.count > 1 {
					comment = "affinity(r[" + strconv.Itoa(run.start+regShift) + ".." + strconv.Itoa(run.start+run.count-1+regShift) + "])"
				}
				data = append(data, row(litStart+k+i, "Affinity", int64(run.start+regShift), int64(run.count), 0, Text(run.code), 0, comment))
			}
			seekOp := "SeekGE"
			if lower == nil || lower.op == ">" {
				seekOp = "SeekGT"
			}
			data = append(data, row(seekAt, seekOp, indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment))
			if upper != nil {
				reg := int64(k + regShift)
				data = append(data, row(seekAt+1, upper.lit.op, upper.lit.p1, reg, upper.lit.p3, upper.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+upper.lit.text))
			}
			if hasIdx {
				idxOp := "IdxGT"
				idxP4 := p
				idxComment := "key=r[" + strconv.Itoa(1+regShift) + "]"
				if p > 1 {
					idxComment = "key=r[" + strconv.Itoa(1+regShift) + ".." + strconv.Itoa(p+regShift) + "]"
				}
				if upper != nil {
					idxP4 = k
					idxComment = keyComment
					if upper.op == "<" {
						idxOp = "IdxGE"
					}
				}
				data = append(data, row(idxAt, idxOp, indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(idxP4)), 0, idxComment))
			}
			addr := colStart
			data, addr = emitExtraTerms(data, addr, nextAt)
			if hasOffset {
				data = append(data, ifPosRow(addr, nextAt))
				addr += ifShift
			}
			for i, c := range src {
				out := first + int64(i)
				if c == tab.RowidAlias {
					data = append(data, row(addr, "IdxRowid", indexCursor, out, 0, Null(), 0,
						"r["+strconv.FormatInt(out, 10)+"]=rowid; "+tab.Name+".rowid"))
					addr++
					continue
				}
				pos := indexPos(c)
				if pos < 0 {
					return nil, false
				}
				data = append(data, row(addr, "Column", indexCursor, int64(pos), out, Null(), 0,
					"r["+strconv.FormatInt(out, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
				addr++
				if tab.Columns[c].affinity == affReal {
					data = append(data, row(addr, "RealAffinity", out, 0, 0, Null(), 0, ""))
					addr++
				}
			}
			out := "output=r[" + strconv.FormatInt(first, 10) + "]"
			if ncol > 1 {
				out = "output=r[" + strconv.FormatInt(first, 10) + ".." + strconv.FormatInt(first+int64(ncol)-1, 10) + "]"
			}
			nextP2 := int64(idxAt)
			nextP3 := int64(0)
			if !hasIdx {
				nextP2 = int64(seekAt + 1)
			} else if p > 0 {
				nextP3 = int64(p - 1)
			}
			data = append(data, row(resultAt, "ResultRow", first, int64(ncol), 0, Null(), 0, out))
			if hasLimit {
				data = append(data, decrRow(resultAt, halt))
			}
			data = append(data,
				row(nextAt, "Next", indexCursor, nextP2, nextP3, Null(), 0, ""),
				row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
				row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
			)
			litIdx := 0
			for i := range extraTerms {
				ex := &extraTerms[i]
				if ex.nullTest {
					continue
				}
				reg := int64(k + 2 + litIdx + regShift)
				data = append(data, row(txAddr+1+litIdx, ex.lit.op, ex.lit.p1, reg, ex.lit.p3, ex.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+ex.lit.text))
				litIdx++
			}
			data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
			return data, true
		}
		seekAt := 2 + k + addrShift + affN
		colStart := seekAt + 2
		resultAt := colStart + ifShift + realOut + ncol
		nextAt := resultAt + 1 + tailShift
		halt := nextAt + 1
		txAddr := halt + 1
		gotoAddr := txAddr + 1
		data := [][]Value{
			row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		}
		if len(order) > 0 {
			data = append(data, row(1, "Noop", 1, int64(ncol+len(order)+1), 0, Null(), 0, ""))
		}
		data = appendLimit(data, halt)
		data = append(data, row(1+addrShift, "OpenRead", indexCursor, int64(idx.RootPage), 0, Text(keyFmt), 2,
			"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name))
		for i, kt := range keyTerms {
			reg := int64(1 + i + regShift)
			data = append(data, row(2+i+addrShift, kt.lit.op, kt.lit.p1, reg, kt.lit.p3, kt.lit.p4, 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+kt.lit.text))
		}
		for i, run := range affinityRuns {
			comment := "affinity(r[" + strconv.Itoa(run.start+regShift) + "])"
			if run.count > 1 {
				comment = "affinity(r[" + strconv.Itoa(run.start+regShift) + ".." + strconv.Itoa(run.start+run.count-1+regShift) + "])"
			}
			data = append(data, row(2+addrShift+k+i, "Affinity", int64(run.start+regShift), int64(run.count), 0, Text(run.code), 0, comment))
		}
		data = append(data,
			row(seekAt, "SeekGE", indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment),
			row(seekAt+1, "IdxGT", indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment),
		)
		if hasOffset {
			data = append(data, ifPosRow(colStart, nextAt))
		}
		outAddr := colStart + ifShift
		for i, c := range src {
			out := first + int64(i)
			if c == tab.RowidAlias {
				data = append(data, row(outAddr, "IdxRowid", indexCursor, out, 0, Null(), 0,
					"r["+strconv.FormatInt(out, 10)+"]=rowid; "+tab.Name+".rowid"))
				outAddr++
				continue
			}
			pos := indexPos(c)
			if pos < 0 {
				return nil, false
			}
			data = append(data, row(outAddr, "Column", indexCursor, int64(pos), out, Null(), 0,
				"r["+strconv.FormatInt(out, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
			outAddr++
			if tab.Columns[c].affinity == affReal {
				data = append(data, row(outAddr, "RealAffinity", out, 0, 0, Null(), 0, ""))
				outAddr++
			}
		}
		out := "output=r[" + strconv.FormatInt(first, 10) + "]"
		if ncol > 1 {
			out = "output=r[" + strconv.FormatInt(first, 10) + ".." + strconv.FormatInt(first+int64(ncol)-1, 10) + "]"
		}
		nextP3 := int64(k - 1)
		if lastKeyNull {
			nextP3 = 0
		}
		if len(order) > 0 {
			nextP3 = 0
			if !lastKeyNull && rangeAt < 0 && k == len(idx.Columns) {
				nextP3 = 1
			}
		}
		data = append(data, row(resultAt, "ResultRow", first, int64(ncol), 0, Null(), 0, out))
		if hasLimit {
			data = append(data, decrRow(resultAt, halt))
		}
		data = append(data,
			row(nextAt, "Next", indexCursor, int64(seekAt+1), nextP3, Null(), 0, ""),
			row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
			row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
			row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""),
		)
		return data, true
	}
	var tableCols []int
	for _, c := range src {
		if c == tab.RowidAlias || indexPos(c) >= 0 {
			continue
		}
		tableCols = append(tableCols, c)
	}
	widthCols := append(append([]int{}, tableCols...), keyTerms[0].pos)
	for _, kt := range keyTerms[1:] {
		widthCols = append(widthCols, kt.pos)
	}
	for _, ex := range extraTerms {
		if indexPos(ex.pos) < 0 {
			widthCols = append(widthCols, ex.pos)
		}
	}
	width := scanWidth(tab, widthCols)
	hasIdx := true
	var seekAt, idxAt, deferredAt int
	if reverse {
		litStart := 3 + addrShift
		if rangeAt < 0 {
			seekAt = litStart + k + affN
			idxAt = seekAt + 1
			deferredAt = idxAt + 1
		} else {
			p := rangeAt
			affPos := litStart + p
			if upper != nil {
				affPos++
			}
			seekAt = affPos + affN
			idxAt = seekAt + 2 + rangeAffN
			deferredAt = idxAt + 1
		}
	} else {
		seekAt = 3 + k + addrShift + affN
		idxAt = seekAt + 1
		deferredAt = idxAt + 1
		if rangeAt >= 0 {
			if upper != nil {
				idxAt = seekAt + 2
				deferredAt = idxAt + 1
			} else if rangeAt == 0 {
				hasIdx = false
				deferredAt = seekAt + 1
			}
		}
	}
	colStart := deferredAt + 1
	resultAt := colStart + ifShift + realOut + extraInstr + ncol
	nextAt := resultAt + 1 + tailShift
	halt := nextAt + 1
	txAddr := halt + 1
	gotoAddr := txAddr + 1 + literalInstrCount
	openP5 := int64(2)
	if rangeAt >= 0 {
		openP5 = 0
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
	}
	if len(order) > 0 {
		data = append(data, row(1, "Noop", 1, int64(ncol+len(order)+1), 0, Null(), 0, ""))
	}
	data = appendLimit(data, halt)
	data = append(data,
		row(1+addrShift, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2+addrShift, "OpenRead", indexCursor, int64(idx.RootPage), 0, Text(keyFmt), openP5,
			"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name),
	)
	litStart := 3 + addrShift
	if reverse {
		if rangeAt < 0 {
			for i, kt := range keyTerms {
				reg := int64(1 + i + regShift)
				data = append(data, row(litStart+i, kt.lit.op, kt.lit.p1, reg, kt.lit.p3, kt.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+kt.lit.text))
			}
		} else {
			for i := 0; i < rangeAt; i++ {
				kt := keyTerms[i]
				reg := int64(1 + i + regShift)
				data = append(data, row(litStart+i, kt.lit.op, kt.lit.p1, reg, kt.lit.p3, kt.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+kt.lit.text))
			}
		}
	} else {
		for i, kt := range keyTerms {
			reg := int64(1 + i + regShift)
			data = append(data, row(litStart+i, kt.lit.op, kt.lit.p1, reg, kt.lit.p3, kt.lit.p4, 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+kt.lit.text))
		}
	}
	if !reverse {
		for i, run := range affinityRuns {
			comment := "affinity(r[" + strconv.Itoa(run.start+regShift) + "])"
			if run.count > 1 {
				comment = "affinity(r[" + strconv.Itoa(run.start+regShift) + ".." + strconv.Itoa(run.start+run.count-1+regShift) + "])"
			}
			data = append(data, row(litStart+k+i, "Affinity", int64(run.start+regShift), int64(run.count), 0, Text(run.code), 0, comment))
		}
	} else if rangeAt < 0 {
		for i, run := range affinityRuns {
			comment := "affinity(r[" + strconv.Itoa(run.start+regShift) + "])"
			if run.count > 1 {
				comment = "affinity(r[" + strconv.Itoa(run.start+regShift) + ".." + strconv.Itoa(run.start+run.count-1+regShift) + "])"
			}
			data = append(data, row(litStart+k+i, "Affinity", int64(run.start+regShift), int64(run.count), 0, Text(run.code), 0, comment))
		}
	}
	nextOpcode := "Next"
	nextP2 := int64(idxAt)
	nextP3 := int64(k - 1)
	if lastKeyNull {
		nextP3 = 0
	}
	if reverse {
		nextOpcode = "Prev"
		nextP2 = int64(idxAt)
		nextP3 = 0
		if rangeAt < 0 {
			data = append(data,
				row(seekAt, "SeekLE", indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment),
				row(idxAt, "IdxLT", indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment),
				row(deferredAt, "DeferredSeek", indexCursor, 0, 0, Null(), 0,
					"Move 0 to "+strconv.FormatInt(indexCursor, 10)+".rowid if needed"),
			)
		} else {
			reg := int64(k + regShift)
			affPos := litStart + rangeAt
			if upper != nil {
				affPos++
			}
			if upper != nil {
				data = append(data, row(litStart+rangeAt, upper.lit.op, upper.lit.p1, reg, upper.lit.p3, upper.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+upper.lit.text))
			}
			for i, run := range affinityRuns {
				comment := "affinity(r[" + strconv.Itoa(run.start+regShift) + "])"
				if run.count > 1 {
					comment = "affinity(r[" + strconv.Itoa(run.start+regShift) + ".." + strconv.Itoa(run.start+run.count-1+regShift) + "])"
				}
				data = append(data, row(affPos+i, "Affinity", int64(run.start+regShift), int64(run.count), 0, Text(run.code), 0, comment))
			}
			if upper != nil {
				seekOp := "SeekLE"
				if upper.op == "<" {
					seekOp = "SeekLT"
				}
				data = append(data, row(seekAt, seekOp, indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment))
			} else if rangeAt > 0 {
				seekComment := "key=r[" + strconv.Itoa(1+regShift) + "]"
				if rangeAt > 1 {
					seekComment = "key=r[" + strconv.Itoa(1+regShift) + ".." + strconv.Itoa(rangeAt+regShift) + "]"
				}
				data = append(data, row(seekAt, "SeekLE", indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(rangeAt)), 0, seekComment))
			} else {
				data = append(data, row(seekAt, "Last", indexCursor, int64(halt), int64(1+regShift), Int(0), 0, ""))
			}
			if lower != nil {
				data = append(data, row(seekAt+1, lower.lit.op, lower.lit.p1, reg, lower.lit.p3, lower.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+lower.lit.text))
			} else {
				data = append(data, row(seekAt+1, "Null", 0, reg, 0, Null(), 0,
					"r["+strconv.FormatInt(reg, 10)+"]=NULL"))
			}
			if rangeAffinity != nil {
				data = append(data, row(seekAt+2, "Affinity", int64(rangeAffinity.start+regShift), int64(rangeAffinity.count), 0, Text(rangeAffinity.code), 0,
					"affinity(r["+strconv.Itoa(rangeAffinity.start+regShift)+"])"))
			}
			idxOp := "IdxLE"
			if lower != nil && lower.op == ">=" {
				idxOp = "IdxLT"
			}
			data = append(data, row(idxAt, idxOp, indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(k)), 0, keyComment))
			data = append(data, row(deferredAt, "DeferredSeek", indexCursor, 0, 0, Null(), 0,
				"Move 0 to "+strconv.FormatInt(indexCursor, 10)+".rowid if needed"))
		}
	} else {
		seekOp := "SeekGE"
		seekP4 := k
		seekComment := keyComment
		idxOp := "IdxGT"
		idxP4 := k
		idxComment := keyComment
		if rangeAt >= 0 {
			if rangeLowerOp == ">" || rangeLowerOp == "" {
				seekOp = "SeekGT"
			}
			if upper != nil {
				idxP4 = k
				idxComment = keyComment
				if upper.op == "<" {
					idxOp = "IdxGE"
				} else {
					idxOp = "IdxGT"
				}
			} else {
				idxP4 = rangeAt
				if rangeAt == 1 {
					idxComment = "key=r[" + strconv.Itoa(1+regShift) + "]"
				} else {
					idxComment = "key=r[" + strconv.Itoa(1+regShift) + ".." + strconv.Itoa(rangeAt+regShift) + "]"
				}
			}
			if rangeAt == 0 {
				nextP3 = 0
			} else {
				nextP3 = int64(rangeAt - 1)
			}
			if !hasIdx {
				nextP2 = int64(deferredAt)
			}
		}
		if lastKeyNull {
			nextP3 = 0
		}
		if len(order) > 0 {
			nextP3 = 0
			if !lastKeyNull && rangeAt < 0 && k == len(idx.Columns) {
				nextP3 = 1
			}
		}
		data = append(data, row(seekAt, seekOp, indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(seekP4)), 0, seekComment))
		if upper != nil {
			reg := int64(k + regShift)
			data = append(data, row(seekAt+1, upper.lit.op, upper.lit.p1, reg, upper.lit.p3, upper.lit.p4, 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+upper.lit.text))
		}
		if hasIdx {
			data = append(data, row(idxAt, idxOp, indexCursor, int64(halt), int64(1+regShift), Text(strconv.Itoa(idxP4)), 0, idxComment))
		}
		data = append(data, row(deferredAt, "DeferredSeek", indexCursor, 0, 0, Null(), 0,
			"Move 0 to "+strconv.FormatInt(indexCursor, 10)+".rowid if needed"))
	}
	addr := colStart
	data, addr = emitExtraTerms(data, addr, nextAt)
	if hasOffset {
		data = append(data, ifPosRow(addr, nextAt))
		addr += ifShift
	}
	for i, c := range src {
		out := first + int64(i)
		if c == tab.RowidAlias {
			data = append(data, row(addr, "IdxRowid", indexCursor, out, 0, Null(), 0,
				"r["+strconv.FormatInt(out, 10)+"]=rowid; "+tab.Name+".rowid"))
			addr++
			continue
		}
		if pos := indexPos(c); pos >= 0 {
			data = append(data, row(addr, "Column", indexCursor, int64(pos), out, Null(), 0,
				"r["+strconv.FormatInt(out, 10)+"]= cursor "+strconv.FormatInt(indexCursor, 10)+" column "+strconv.Itoa(pos)))
			addr++
			if tab.Columns[c].affinity == affReal {
				data = append(data, row(addr, "RealAffinity", out, 0, 0, Null(), 0, ""))
				addr++
			}
			continue
		}
		data = append(data, row(addr, "Column", 0, int64(c), out, Null(), 0,
			"r["+strconv.FormatInt(out, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		addr++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(addr, "RealAffinity", out, 0, 0, Null(), 0, ""))
			addr++
		}
	}
	out := "output=r[" + strconv.FormatInt(first, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(first, 10) + ".." + strconv.FormatInt(first+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(resultAt, "ResultRow", first, int64(ncol), 0, Null(), 0, out))
	if hasLimit {
		data = append(data, decrRow(resultAt, halt))
	}
	data = append(data,
		row(nextAt, nextOpcode, indexCursor, nextP2, nextP3, Null(), 0, ""),
		row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
	)
	litRegIdx, litInstrIdx := 0, 0
	if two.active {
		for i, lit := range two.txLits {
			reg := two.txRegs[i]
			data = append(data, row(txAddr+1+i, lit.op, lit.p1, reg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+lit.text))
		}
		litInstrIdx = len(two.txLits)
	} else {
		betweenGapUsed = false
		var betweenLit explainSimpleLit
		haveBetweenLit := false
		betweenLowerReg := int64(0)
		litInSeen := false
		litInNotSeen := false
		litInColDone := false
		for i := 0; i < len(extraTerms); i++ {
			ex := &extraTerms[i]
			if ex.inList != nil {
				litInSeen = true
				if ex.inNot {
					litInNotSeen = true
				}
				if len(ex.inList) == 2 {
					base := 0
					if ex.inNot {
						base = 1
					}
					for i, it := range ex.inList {
						reg := int64(k + 2 + regShift + litRegIdx + base + i)
						data = append(data, row(txAddr+1+litInstrIdx, it.op, it.p1, reg, it.p3, it.p4, 0,
							"r["+strconv.FormatInt(reg, 10)+"]="+it.text))
						litInstrIdx++
					}
					litRegIdx += 2 + base
				} else if ex.inNot {
					litRegIdx += 5
					if betweenGapUsed {
						litRegIdx--
					}
					if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
						litRegIdx++
					}
				} else {
					litRegIdx += 3
					if betweenGapUsed {
						litRegIdx--
					}
					if db.ExplainINCopyAffinity && tab.Columns[ex.pos].affinity != affBlob {
						litRegIdx++
					}
				}
				continue
			}
			if litInSeen {
				if ex.like {
					if !litInColDone {
						if !litInNotSeen {
							litRegIdx++
						}
						litInColDone = true
					}
					reg := int64(k + 2 + regShift + litRegIdx)
					litRegIdx++
					litRegIdx++
					data = append(data, row(txAddr+1+litInstrIdx, ex.lit.op, ex.lit.p1, reg, ex.lit.p3, ex.lit.p4, 0,
						"r["+strconv.FormatInt(reg, 10)+"]="+ex.lit.text))
					litInstrIdx++
					if ex.escape != nil {
						escReg := int64(k + 2 + regShift + litRegIdx)
						litRegIdx++
						data = append(data, row(txAddr+1+litInstrIdx, ex.escape.op, ex.escape.p1, escReg, ex.escape.p3, ex.escape.p4, 0,
							"r["+strconv.FormatInt(escReg, 10)+"]="+ex.escape.text))
						litInstrIdx++
					}
					continue
				}
				if ex.between {
					if ex.op == ">=" {
						if !litInColDone {
							if !litInNotSeen {
								litRegIdx++
							}
							litInColDone = true
						}
						if !betweenGapUsed {
							litRegIdx++
							betweenGapUsed = true
						}
						reg := int64(k + 2 + regShift + litRegIdx)
						litRegIdx++
						data = append(data, row(txAddr+1+litInstrIdx, ex.lit.op, ex.lit.p1, reg, ex.lit.p3, ex.lit.p4, 0,
							"r["+strconv.FormatInt(reg, 10)+"]="+ex.lit.text))
						litInstrIdx++
						betweenLit = ex.lit
						betweenLowerReg = reg
						haveBetweenLit = true
						continue
					}
					reg := betweenLowerReg
					if !haveBetweenLit || !sameExplainLit(betweenLit, ex.lit) {
						reg = int64(k + 2 + regShift + litRegIdx)
						litRegIdx++
					}
					haveBetweenLit = false
					data = append(data, row(txAddr+1+litInstrIdx, ex.lit.op, ex.lit.p1, reg, ex.lit.p3, ex.lit.p4, 0,
						"r["+strconv.FormatInt(reg, 10)+"]="+ex.lit.text))
					litInstrIdx++
					continue
				}
				if !litInColDone {
					if !litInNotSeen {
						litRegIdx++
					}
					litInColDone = true
				}
				if ex.nullTest || ex.boolTest {
					continue
				}
				reg := int64(k + 2 + regShift + litRegIdx)
				data = append(data, row(txAddr+1+litInstrIdx, ex.lit.op, ex.lit.p1, reg, ex.lit.p3, ex.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+ex.lit.text))
				litRegIdx++
				litInstrIdx++
				continue
			}
			if ex.like {
				reg := int64(k + 2 + regShift + litRegIdx)
				data = append(data, row(txAddr+1+litInstrIdx, ex.lit.op, ex.lit.p1, reg, ex.lit.p3, ex.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+ex.lit.text))
				litInstrIdx++
				if ex.escape != nil {
					escReg := int64(k + 2 + regShift + litRegIdx + 2)
					data = append(data, row(txAddr+1+litInstrIdx, ex.escape.op, ex.escape.p1, escReg, ex.escape.p3, ex.escape.p4, 0,
						"r["+strconv.FormatInt(escReg, 10)+"]="+ex.escape.text))
					litInstrIdx++
				}
				litRegIdx += 2
				if ex.escape != nil {
					litRegIdx++
				}
				continue
			}
			if ex.nullTest || ex.boolTest {
				continue
			}
			if ex.between {
				if ex.op == ">=" {
					if !betweenGapUsed {
						litRegIdx++
						betweenGapUsed = true
					}
					reg := int64(k + 2 + regShift + litRegIdx)
					data = append(data, row(txAddr+1+litInstrIdx, ex.lit.op, ex.lit.p1, reg, ex.lit.p3, ex.lit.p4, 0,
						"r["+strconv.FormatInt(reg, 10)+"]="+ex.lit.text))
					litRegIdx++
					litInstrIdx++
					betweenLit = ex.lit
					haveBetweenLit = true
					continue
				}
				if haveBetweenLit && sameExplainLit(betweenLit, ex.lit) {
					continue
				}
				haveBetweenLit = false
				reg := int64(k + 2 + regShift + litRegIdx)
				data = append(data, row(txAddr+1+litInstrIdx, ex.lit.op, ex.lit.p1, reg, ex.lit.p3, ex.lit.p4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+ex.lit.text))
				litRegIdx++
				litInstrIdx++
				continue
			}
			reg := int64(k + 2 + regShift + litRegIdx)
			data = append(data, row(txAddr+1+litInstrIdx, ex.lit.op, ex.lit.p1, reg, ex.lit.p3, ex.lit.p4, 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+ex.lit.text))
			litRegIdx++
			litInstrIdx++
		}
	}
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainIndexEquality builds the instruction list of a statement that reaches one row through a
// single column index compared for equality, the shape the C library fixes:
//
//	0 Init         0 <transaction>       Start at <transaction>
//	1 OpenRead     0 <root> 0 <width>    root=<root> iDb=0; <table>
//	2 OpenRead     1 <iroot> 0 k(2,,) 2  root=<iroot> iDb=0; <index>
//	3 String8      0 1 0 <text>          r[1]='<text>'      (Integer for a number)
//	4 SeekGE       1 <halt> 1 1          key=r[1]
//	5 IdxGT        1 <halt> 1 1          key=r[1]
//	6 DeferredSeek 1 0 0                  Move 0 to 1.rowid if needed
//	7 Column       0 <column> <register>
//	  ResultRow    <first> <ncol>
//	  Next         1 5 1
//	  Halt
//	  Transaction  0 0 1 0               1  usesStmtJournal=0
//	  Goto         0 1
func (db *DB) explainIndexEquality(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tblPart := strings.TrimSpace(rest[fi+len(" FROM "):])
	wi := strings.Index(strings.ToUpper(tblPart), " WHERE ")
	if wi < 0 {
		return nil, false
	}
	where := strings.TrimSpace(tblPart[wi+len(" WHERE "):])
	tblPart = strings.TrimSpace(tblPart[:wi])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	eq := strings.Index(where, "=")
	if eq < 0 {
		return nil, false
	}
	keyName := strings.Trim(strings.TrimSpace(where[:eq]), `"`+"`"+`[]`)
	rhs := strings.TrimSpace(where[eq+1:])
	if keyName == "" || strings.ContainsAny(keyName, " ()+*'") || rhs == "" {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	keyCol := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(keyName) {
			keyCol = i
			break
		}
	}
	if keyCol < 0 {
		return nil, false
	}
	lit, ok := parseExplainSimpleLit(rhs)
	if !ok {
		return nil, false
	}
	keyAffinity := tab.Columns[keyCol].affinity
	// A numeric literal compared with a TEXT-affinity index key is converted
	// with an Affinity instruction before the seek. A text literal is converted
	// for NUMERIC, INTEGER and REAL keys. A NULL key first tests for NULL and
	// then applies the affinity of the index column. REAL keys also need
	// RealAffinity after every index-column read.
	extra := 0
	affinityCode := ""
	numericLit := lit.op == "Integer" || lit.op == "Real" || lit.op == "Int64"
	if lit.op == "Null" {
		switch keyAffinity {
		case affText:
			extra, affinityCode = 2, "B"
		case affNumeric, affInteger, affReal:
			extra, affinityCode = 2, "C"
		case affBlob:
			extra = 1
		default:
			return nil, false
		}
	} else if numericLit && keyAffinity == affText {
		extra, affinityCode = 1, "B"
	} else if lit.op == "String8" && (keyAffinity == affNumeric || keyAffinity == affInteger || keyAffinity == affReal) {
		extra, affinityCode = 1, "C"
	}
	// One single column index over the compared column, BINARY and ascending, so the key format
	// is the column plus the rowid.
	indexes, err := db.Indexes()
	if err != nil {
		return nil, false
	}
	var idx *Index
	for _, ix := range indexes {
		if foldName(ix.TblName) != foldName(tab.Name) || ix.Partial || ix.HasExpr || len(ix.Columns) != 1 {
			continue
		}
		if foldName(ix.Columns[0]) != foldName(keyName) {
			continue
		}
		if len(ix.Collations) == 1 && ix.Collations[0] != "" && !strings.EqualFold(ix.Collations[0], "BINARY") {
			continue
		}
		if len(ix.Desc) == 1 && ix.Desc[0] {
			continue
		}
		idx = ix
		break
	}
	if idx == nil {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'=") {
				return nil, false
			}
			if isRowidName(name) {
				src = append(src, tab.RowidAlias)
				continue
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	covering := len(src) > 0
	for _, c := range src {
		if c != keyCol && c != tab.RowidAlias {
			covering = false
			break
		}
	}
	realAffinity := keyAffinity == affReal
	realCount := 0
	if realAffinity {
		for _, c := range src {
			if c == keyCol {
				realCount++
			}
		}
	}
	ncol := len(src)
	first := int64(2) // r[1] holds the key
	halt := 9 + ncol + extra + realCount
	txAddr := halt + 1
	var tableCols []int
	for _, c := range src {
		if c == tab.RowidAlias || foldName(tab.Columns[c].Name) == foldName(idx.Columns[0]) {
			continue
		}
		tableCols = append(tableCols, c)
	}
	widthCols := append(append([]int{}, tableCols...), keyCol)
	width := scanWidth(tab, widthCols)
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	if covering {
		ncol := len(src)
		reg := int64(1)
		first := int64(2)
		seekAt := 3 + extra
		colStart := seekAt + 2
		resultAt := colStart + ncol + realCount
		nextAt := resultAt + 1
		halt := nextAt + 1
		txAddr := halt + 1
		gotoAddr := txAddr + 1
		data := [][]Value{
			row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
			row(1, "OpenRead", 1, int64(idx.RootPage), 0, Text("k(2,,)"), 2,
				"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name),
			row(2, lit.op, lit.p1, reg, lit.p3, lit.p4, 0, lit.comment),
		}
		if lit.op == "Null" {
			data = append(data, row(3, "IsNull", 1, int64(halt), 0, Null(), 0, "if r[1]==NULL goto "+strconv.Itoa(halt)))
			if affinityCode != "" {
				data = append(data, row(4, "Affinity", 1, 1, 0, Text(affinityCode), 0, "affinity(r[1])"))
			}
		} else if extra != 0 {
			data = append(data, row(3, "Affinity", 1, 1, 0, Text(affinityCode), 0, "affinity(r[1])"))
		}
		data = append(data,
			row(seekAt, "SeekGE", 1, int64(halt), reg, Text("1"), 0, "key=r[1]"),
			row(seekAt+1, "IdxGT", 1, int64(halt), reg, Text("1"), 0, "key=r[1]"),
		)
		addr := colStart
		for i, c := range src {
			out := first + int64(i)
			if c == tab.RowidAlias {
				data = append(data, row(addr, "IdxRowid", 1, out, 0, Null(), 0,
					"r["+strconv.FormatInt(out, 10)+"]=rowid; "+tab.Name+".rowid"))
				addr++
				continue
			}
			data = append(data, row(addr, "Column", 1, 0, out, Null(), 0,
				"r["+strconv.FormatInt(out, 10)+"]= cursor 1 column 0"))
			addr++
			if realAffinity {
				data = append(data, row(addr, "RealAffinity", out, 0, 0, Null(), 0, ""))
				addr++
			}
		}
		out := "output=r[" + strconv.FormatInt(first, 10) + "]"
		if ncol > 1 {
			out = "output=r[" + strconv.FormatInt(first, 10) + ".." + strconv.FormatInt(first+int64(ncol)-1, 10) + "]"
		}
		data = append(data,
			row(resultAt, "ResultRow", first, int64(ncol), 0, Null(), 0, out),
			row(nextAt, "Next", 1, int64(seekAt+1), 1, Null(), 0, ""),
			row(halt, "Halt", 0, 0, 0, Null(), 0, ""),
			row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
			row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""),
		)
		return data, true
	}
	seekAt := 4 + extra
	reg := int64(1)
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2, "OpenRead", 1, int64(idx.RootPage), 0, Text("k(2,,)"), 2,
			"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name),
		row(3, lit.op, lit.p1, reg, lit.p3, lit.p4, 0, lit.comment),
	}
	if lit.op == "Null" {
		data = append(data, row(4, "IsNull", 1, int64(halt), 0, Null(), 0, "if r[1]==NULL goto "+strconv.Itoa(halt)))
		if affinityCode != "" {
			data = append(data, row(5, "Affinity", 1, 1, 0, Text(affinityCode), 0, "affinity(r[1])"))
		}
	} else if extra != 0 {
		data = append(data, row(4, "Affinity", 1, 1, 0, Text(affinityCode), 0, "affinity(r[1])"))
	}
	data = append(data,
		row(seekAt, "SeekGE", 1, int64(halt), reg, Text("1"), 0, "key=r[1]"),
		row(seekAt+1, "IdxGT", 1, int64(halt), reg, Text("1"), 0, "key=r[1]"),
		row(seekAt+2, "DeferredSeek", 1, 0, 0, Null(), 0, "Move 0 to 1.rowid if needed"),
	)
	addr := 7 + extra
	for i, c := range src {
		out := first + int64(i)
		if c == tab.RowidAlias {
			data = append(data, row(addr, "IdxRowid", 1, out, 0, Null(), 0,
				"r["+strconv.FormatInt(out, 10)+"]=rowid; "+tab.Name+".rowid"))
			addr++
			continue
		}
		// The indexed column's value is already in the index key, so the library reads it from
		// the index cursor (1) instead of the table.
		if c >= 0 && foldName(tab.Columns[c].Name) == foldName(idx.Columns[0]) {
			data = append(data, row(addr, "Column", 1, 0, out, Null(), 0,
				"r["+strconv.FormatInt(out, 10)+"]= cursor 1 column 0"))
			addr++
			if realAffinity {
				data = append(data, row(addr, "RealAffinity", out, 0, 0, Null(), 0, ""))
				addr++
			}
			continue
		}
		data = append(data, row(addr, "Column", 0, int64(c), out, Null(), 0,
			"r["+strconv.FormatInt(out, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		addr++
	}
	out := "output=r[" + strconv.FormatInt(first, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(first, 10) + ".." + strconv.FormatInt(first+int64(ncol)-1, 10) + "]"
	}
	resultAt := 7 + extra + ncol + realCount
	nextAt := resultAt + 1
	data = append(data, row(resultAt, "ResultRow", first, int64(ncol), 0, Null(), 0, out))
	data = append(data, row(nextAt, "Next", 1, int64(seekAt+1), 1, Null(), 0, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainIndexOrder builds the instruction list of a statement whose ORDER BY an index supplies, so
// no sorter runs:
//
//	0 Init         0 <transaction>       Start at <transaction>
//	1 Noop         1 <nkey+ncol+1>       the sorter cursor is reserved and left unused
//	2 OpenRead     0 <root> 0 <width>    root=<root> iDb=0; <table>      (unless every column is in the index)
//	3 OpenRead     2 <iroot> 0 k(N,,..)  root=<iroot> iDb=0; <index>
//	4 Rewind       2 <halt> 1
//	5 DeferredSeek 2 0 0                 Move 0 to 2.rowid if needed
//	  Column       <cursor> <column> <register>
//	  ResultRow    1 <ncol>
//	  Next         2 <first body> 0      1
//	  Halt
//	  Transaction  0 0 1 0               1  usesStmtJournal=0
//	  Goto         0 1
//
// Cursor 1 is the sorter the planner always reserves for an ORDER BY, so the index cursor is 2 even
// though no sorter runs; the Noop sits where the SorterOpen would have been and carries the sorter's
// record width, nkey+ncol+1, which is measurable by varying the query. The key format in OpenRead's P4
// names one field per key column, which is the index columns plus the rowid.
func (db *DB) explainIndexOrder(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	up := strings.ToUpper(rest)
	fi := strings.Index(up, " FROM ")
	if fi < 0 {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tail := strings.TrimSpace(rest[fi+len(" FROM "):])
	oi := strings.Index(strings.ToUpper(tail), " ORDER BY ")
	if oi < 0 {
		return nil, false
	}
	tblPart := strings.TrimSpace(tail[:oi])
	orderPart := strings.TrimSpace(tail[oi+len(" ORDER BY "):])
	// Only a plain table and plain ascending column names are covered; anything else, including a
	// trailing LIMIT or a DESC term, falls back to the sketch.
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	// Every term may be DESC, which walks the index backwards with Last and Prev; a mixture is a
	// different plan and falls back.
	haveLimit := false
	var limitVal int64
	if li := strings.Index(strings.ToUpper(orderPart), " LIMIT "); li >= 0 {
		limText := strings.TrimSpace(orderPart[li+len(" LIMIT "):])
		orderPart = strings.TrimSpace(orderPart[:li])
		if limText == "" || strings.Trim(limText, "0123456789") != "" {
			return nil, false
		}
		v, err := strconv.ParseInt(limText, 10, 32)
		if err != nil {
			return nil, false
		}
		haveLimit, limitVal = true, v
	}
	upperOrder := strings.ToUpper(orderPart)
	desc := strings.Contains(upperOrder, " DESC")
	if desc && strings.Count(upperOrder, " DESC") != strings.Count(orderPart, ",")+1 {
		return nil, false
	}
	orderPart = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(upperOrder, " DESC", ""), " ASC", ""))
	if strings.Contains(orderPart, " LIMIT") {
		return nil, false
	}
	var order []string
	for _, name := range strings.Split(orderPart, ",") {
		name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
		if name == "" || strings.ContainsAny(name, " ()+*'") {
			return nil, false
		}
		order = append(order, name)
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual || tab.RowidAlias >= 0 && foldName(order[0]) == foldName(tab.Columns[tab.RowidAlias].Name) {
		return nil, false
	}
	// An index whose leading columns are exactly the ORDER BY terms, ascending and BINARY, supplies
	// the order.
	indexes, err := db.Indexes()
	if err != nil {
		return nil, false
	}
	var idx *Index
	for _, ix := range indexes {
		if foldName(ix.TblName) != foldName(tab.Name) || ix.Partial || ix.HasExpr || len(ix.Columns) < len(order) {
			continue
		}
		ok := true
		for i, name := range order {
			if foldName(ix.Columns[i]) != foldName(name) {
				ok = false
				break
			}
			if len(ix.Desc) > i && ix.Desc[i] {
				ok = false
				break
			}
			if len(ix.Collations) > i && ix.Collations[i] != "" && !strings.EqualFold(ix.Collations[i], "BINARY") {
				ok = false
				break
			}
		}
		if ok {
			idx = ix
			break
		}
	}
	if idx == nil {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	// A column the index holds is read from the index cursor; the table is opened only when some
	// selected column is not in the index.
	indexPos := map[string]int{}
	for i, name := range idx.Columns {
		indexPos[foldName(name)] = i
	}
	fromIndex := make([]bool, len(src))
	needTable := false
	for i, c := range src {
		if _, ok := indexPos[foldName(tab.Columns[c].Name)]; ok {
			fromIndex[i] = true
			continue
		}
		needTable = true
	}
	ncol := len(src)
	nkey := len(order)
	var orderTableCols []int
	for i, c := range src {
		if !fromIndex[i] {
			orderTableCols = append(orderTableCols, c)
		}
	}
	width := scanWidth(tab, orderTableCols)
	// The key format names one field per key column: the index columns plus the rowid.
	keyCols := len(idx.Columns) + 1
	keyFmt := "k(" + strconv.Itoa(keyCols) + strings.Repeat(",", keyCols) + ")"
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	// Addresses: 0 Init, 1 Noop, then the opens, the rewind, the optional deferred seek, the columns,
	// ResultRow, Next, Halt, Transaction, Goto.
	first := int64(1) // the first output register
	addr := 2
	if haveLimit {
		first = 2 // r[1] holds the LIMIT counter
		addr++    // the Integer that loads it
	}
	if needTable {
		addr++
	}
	idxCur := int64(2)
	addr++ // the index open
	rewindAddr := addr
	addr++
	body := addr
	if needTable {
		addr++ // DeferredSeek
	}
	colAddr := addr
	addr += ncol
	resultAddr := addr
	addr++
	decrAddr := -1
	if haveLimit {
		decrAddr = addr
		addr++
	}
	nextAddr := addr
	addr++
	halt := addr
	txAddr := halt + 1
	var data [][]Value
	data = append(data, row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)))
	data = append(data, row(1, "Noop", 1, int64(nkey+ncol+1), 0, Null(), 0, ""))
	// The index open follows the table open when the table is opened at all, and both follow the
	// Integer that loads the limit counter.
	idxOpen := 2
	if haveLimit {
		data = append(data, row(2, "Integer", limitVal, 1, 0, Null(), 0,
			"r[1]="+strconv.FormatInt(limitVal, 10)+"; LIMIT counter"))
		idxOpen++
	}
	if needTable {
		data = append(data, row(idxOpen, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name))
		idxOpen++
	}
	data = append(data, row(idxOpen, "OpenRead", idxCur, int64(idx.RootPage), 0, Text(keyFmt), 0,
		"root="+strconv.Itoa(int(idx.RootPage))+" iDb=0; "+idx.Name))
	// A rewind on the index cursor carries an integer 0 in P4; a table rewind leaves P4 empty.
	// A backward walk starts at the last entry and steps with Prev.
	walk, step := "Rewind", "Next"
	if desc {
		walk, step = "Last", "Prev"
	}
	// A rewind under a LIMIT carries 2 in P3; without one it carries 1.
	rewindP3 := int64(1)
	if haveLimit {
		rewindP3 = 2
	}
	data = append(data, row(rewindAddr, walk, idxCur, int64(halt), rewindP3, Int(0), 0, ""))
	if needTable {
		data = append(data, row(body, "DeferredSeek", idxCur, 0, 0, Null(), 0, "Move 0 to 2.rowid if needed"))
	}
	for i, c := range src {
		reg := first + int64(i)
		if fromIndex[i] {
			at := indexPos[foldName(tab.Columns[c].Name)]
			data = append(data, row(colAddr+i, "Column", idxCur, int64(at), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 2 column "+strconv.Itoa(at)))
			continue
		}
		data = append(data, row(colAddr+i, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	out := "output=r[" + strconv.FormatInt(first, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(first, 10) + ".." + strconv.FormatInt(first+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(resultAddr, "ResultRow", first, int64(ncol), 0, Null(), 0, out))
	if haveLimit {
		data = append(data, row(decrAddr, "DecrJumpZero", 1, int64(halt), 0, Null(), 0,
			"if (--r[1])==0 goto "+strconv.Itoa(halt)))
	}
	data = append(data, row(nextAddr, step, idxCur, int64(body), 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainSorterOrder builds the instruction list of a statement whose ORDER BY needs a sorter:
//
//	0 Init         0 <transaction>
//	1 SorterOpen   1 <nkey+ncol+1> 0 k(<nkey>,B,..)
//	2 OpenRead     0 <root> 0 <width>
//	3 Rewind       0 <pseudo open>
//	  Column/Rowid <output columns into r[nkey+1..]>
//	  Column/Rowid <sort keys into r[1..nkey]>
//	  MakeRecord   1 <nkey+ncol> <nkey+ncol+1>
//	  SorterInsert 1 <record> 1 <nkey+ncol>
//	  Next         0 <first body> 0       1
//	  OpenPseudo   2 <record+1> <nkey+ncol+1>
//	  SorterSort   1 <halt> 0
//	  SorterData   1 <record+1> 2
//	  Column       2 <nkey+i> <nkey+1+i>
//	  ResultRow    <nkey+1> <ncol>
//	  SorterNext   1 <sorter data> 0
//	  Halt
//	  Transaction  0 0 1 0                1  usesStmtJournal=0
//	  Goto         0 1
//
// The register plan is the library's: the sort keys take r[1] upward, the outputs follow them, the
// record is built one register past the outputs, and the pseudo cursor reads it one past that. The
// record width, nkey+ncol, is what SorterInsert names in P4 and what OpenPseudo counts in P3.
func (db *DB) explainSorterOrder(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tail := strings.TrimSpace(rest[fi+len(" FROM "):])
	oi := strings.Index(strings.ToUpper(tail), " ORDER BY ")
	if oi < 0 {
		return nil, false
	}
	tblPart := strings.TrimSpace(tail[:oi])
	orderPart := strings.TrimSpace(tail[oi+len(" ORDER BY "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	upper := strings.ToUpper(orderPart)
	if strings.Contains(upper, " LIMIT") {
		return nil, false
	}
	var order []int
	var orderDesc []bool
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	for _, name := range strings.Split(orderPart, ",") {
		name = strings.TrimSpace(name)
		desc := false
		upperName := strings.ToUpper(name)
		if strings.HasSuffix(upperName, " DESC") {
			desc = true
			name = strings.TrimSpace(name[:len(name)-len(" DESC")])
		} else if strings.HasSuffix(upperName, " ASC") {
			name = strings.TrimSpace(name[:len(name)-len(" ASC")])
		}
		name = strings.Trim(name, `"`+"`"+`[]`)
		orderDesc = append(orderDesc, desc)
		if name == "" || strings.ContainsAny(name, " ()+*'") {
			return nil, false
		}
		at := -1
		for i, c := range tab.Columns {
			if foldName(c.Name) == foldName(name) {
				at = i
				break
			}
		}
		if at < 0 {
			return nil, false
		}
		order = append(order, at)
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	// A covering index makes the library scan the index instead of the table, which is a different
	// shape; leave those statements to the sketch.
	//
	// An index whose leftmost column is the first sort term also changes the plan: the library walks
	// that index and sorts within equal keys (or reads a prefix), which is not a pure sorter. Leave
	// those to the index ORDER BY emitter or the sketch.
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) != foldName(tab.Name) || ix.Partial || ix.HasExpr {
				continue
			}
			if len(ix.Columns) > 0 && len(order) > 0 && foldName(ix.Columns[0]) == foldName(tab.Columns[order[0]].Name) {
				return nil, false
			}
			covers := true
			for _, c := range src {
				held := false
				for _, name := range ix.Columns {
					if foldName(name) == foldName(tab.Columns[c].Name) {
						held = true
						break
					}
				}
				if !held {
					covers = false
					break
				}
			}
			if covers {
				return nil, false
			}
		}
	}
	// The sort keys take r[1] upward. An output that is one of the keys does not get a register of
	// its own before the sort: the library reads it back from the pseudo cursor instead, which is
	// why the record holds the keys first and the other outputs after them.
	keyPos := make([]int, len(src))
	recordLen := len(order)
	for i := range src {
		keyPos[i] = -1
		for j, c := range order {
			if c == src[i] {
				keyPos[i] = j
				break
			}
		}
		if keyPos[i] < 0 {
			recordLen++
		}
	}
	ncol, nkey := len(src), len(order)
	width := scanWidth(tab, append(append([]int{}, src...), order...))
	rec := int64(nkey + ncol + 1) // the record register, one past the outputs
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	body := 4
	reads := nkey
	for i := range src {
		if keyPos[i] < 0 {
			reads++
		}
	}
	makeAt := body + reads
	insertAt := makeAt + 1
	nextAt := insertAt + 1
	pseudoAt := nextAt + 1
	sortAt := pseudoAt + 1
	dataAt := sortAt + 1
	pseudoColAt := dataAt + 1
	resultAt := pseudoColAt + ncol
	nextSortAt := resultAt + 1
	halt := nextSortAt + 1
	txAddr := halt + 1
	var keyOrder []string
	for _, desc := range orderDesc {
		if desc {
			keyOrder = append(keyOrder, "-B")
			continue
		}
		keyOrder = append(keyOrder, "B")
	}
	sortFmt := "k(" + strconv.Itoa(nkey) + "," + strings.Join(keyOrder, ",") + ")"
	var data [][]Value
	data = append(data, row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)))
	data = append(data, row(1, "SorterOpen", 1, rec, 0, Text(sortFmt), 0, ""))
	data = append(data, row(2, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
		"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name))
	data = append(data, row(3, "Rewind", 0, int64(pseudoAt), 0, Null(), 0, ""))
	read := func(at, reg, col int) {
		// A column that is the rowid alias is read with Rowid, because the record does not store it.
		if col == tab.RowidAlias {
			data = append(data, row(at, "Rowid", 0, int64(reg), 0, Null(), 0,
				"r["+strconv.Itoa(reg)+"]="+tab.Name+".rowid"))
			return
		}
		data = append(data, row(at, "Column", 0, int64(col), int64(reg), Null(), 0,
			"r["+strconv.Itoa(reg)+"]= cursor 0 column "+strconv.Itoa(col)))
	}
	// The build loop reads the outputs that are not keys first, in select order, then the keys in
	// ORDER BY order; a key's register is r[1+j], an output's is r[nkey+1+i].
	at := body
	for i, c := range src {
		if keyPos[i] >= 0 {
			continue
		}
		read(at, nkey+1+i, c)
		at++
	}
	for j, c := range order {
		read(at, 1+j, c)
		at++
	}
	recFrom := "r[1]"
	if recordLen > 1 {
		recFrom = "r[1.." + strconv.Itoa(recordLen) + "]"
	}
	data = append(data, row(makeAt, "MakeRecord", 1, int64(recordLen), rec, Null(), 0,
		"r["+strconv.FormatInt(rec, 10)+"]=mkrec("+recFrom+")"))
	data = append(data, row(insertAt, "SorterInsert", 1, rec, 1, Int(int64(recordLen)), 0,
		"key=r["+strconv.FormatInt(rec, 10)+"]"))
	data = append(data, row(nextAt, "Next", 0, int64(body), 0, Null(), 1, ""))
	data = append(data, row(pseudoAt, "OpenPseudo", 2, rec+1, rec, Null(), 0,
		strconv.FormatInt(rec, 10)+" columns in r["+strconv.FormatInt(rec+1, 10)+"]"))
	data = append(data, row(sortAt, "SorterSort", 1, int64(halt), 0, Null(), 0, ""))
	data = append(data, row(dataAt, "SorterData", 1, rec+1, 2, Null(), 0,
		"r["+strconv.FormatInt(rec+1, 10)+"]=data"))
	// The reads from the pseudo cursor follow the record, not the select list: the keys that are
	// also output come first, in ORDER BY order, then the other outputs in select order.
	type pseudoRead struct{ field, reg, col int }
	var pseudo []pseudoRead
	for j, c := range order {
		for i, sc := range src {
			if sc == c {
				pseudo = append(pseudo, pseudoRead{j, nkey + 1 + i, sc})
				break
			}
		}
	}
	nonKey := 0
	for i, sc := range src {
		if keyPos[i] < 0 {
			pseudo = append(pseudo, pseudoRead{nkey + nonKey, nkey + 1 + i, sc})
			nonKey++
		}
	}
	// The library walks the pseudo cursor's reads from the highest register down, which is the
	// reverse of the record order it built; measured with SELECT *, SELECT b, c and a single output.
	sort.Slice(pseudo, func(i, j int) bool { return pseudo[i].reg > pseudo[j].reg })
	for i, pr := range pseudo {
		data = append(data, row(pseudoColAt+i, "Column", 2, int64(pr.field), int64(pr.reg), Null(), 0,
			"r["+strconv.Itoa(pr.reg)+"]="+tab.Columns[pr.col].Name))
	}
	out := "output=r[" + strconv.Itoa(nkey+1) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.Itoa(nkey+1) + ".." + strconv.Itoa(nkey+ncol) + "]"
	}
	data = append(data, row(resultAt, "ResultRow", int64(nkey+1), int64(ncol), 0, Null(), 0, out))
	data = append(data, row(nextSortAt, "SorterNext", 1, int64(dataAt), 0, Null(), 0, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainTopNLimit builds the instruction list of `ORDER BY <one key> LIMIT <n>` when no index
// supplies the order. The library keeps only the n smallest rows in an ephemeral index:
//
//	0 Init           0 <transaction>
//	1 OpenEphemeral  1 <nkey+ncol+2> 0 k(<nkey>,B)   nColumn=<nkey+ncol+2>
//	2 Integer        <n> 1 0                          r[1]=<n>; LIMIT counter
//	3 OpenRead       0 <root> 0 <width>
//	4 Rewind         0 <sort>
//	5 Column         0 <key> 2                        r[2]= cursor 0 column <key>
//	6 Sequence       1 3 0                            r[3]=cursor[1].ctr++
//	7 IfNotZero      1 <outputs> 0                    if r[1]!=0 then r[1]--, goto <outputs>
//	8 Last           1 0 0
//	9 IdxLE          1 <scan next> 2 1               key=r[2]
//	10 Delete        1 0 0
//	  Column         0 <output> <4+i>
//	  MakeRecord     2 <nkey+ncol+1> <rec>           r[<rec>]=mkrec(r[2..<rec-1>])
//	  IdxInsert      1 <rec> 2 <nkey+ncol+1>         key=r[<rec>]
//	  Next           0 5 0                           1
//	  Sort           1 <halt> 0
//	  Column         1 <nkey+1+i> <4+i>              r[<4+i>]=<column>
//	  ResultRow      4 <ncol>
//	  Next           1 <first result> 0
//	  Halt
//	  Transaction    0 0 1 0                          1  usesStmtJournal=0
//	  Goto           0 1
//
// The sequence breaks ties between equal keys so a row stays identifiable, and the record holds the
// key, the sequence and the outputs. One ascending key and no offset are covered; a second key
// changes the shape, and a descending key changes the comparison.
func (db *DB) explainTopNLimit(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	if fi < 0 {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	tail := strings.TrimSpace(rest[fi+len(" FROM "):])
	oi := strings.Index(strings.ToUpper(tail), " ORDER BY ")
	li := strings.Index(strings.ToUpper(tail), " LIMIT ")
	if oi < 0 || li < 0 || li < oi {
		return nil, false
	}
	tblPart := strings.TrimSpace(tail[:oi])
	orderPart := strings.TrimSpace(tail[oi+len(" ORDER BY ") : li])
	limText := strings.TrimSpace(tail[li+len(" LIMIT "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	if limText == "" || strings.Trim(limText, "0123456789") != "" {
		return nil, false
	}
	limit, err := strconv.ParseInt(limText, 10, 32)
	if err != nil {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	// The sort keys: one column each, with an optional direction.
	var keys []int
	var keyDesc []bool
	var keyFmt []string
	for _, name := range strings.Split(orderPart, ",") {
		name = strings.TrimSpace(name)
		desc := false
		upperName := strings.ToUpper(name)
		if strings.HasSuffix(upperName, " DESC") {
			desc = true
			name = strings.TrimSpace(name[:len(name)-len(" DESC")])
		} else if strings.HasSuffix(upperName, " ASC") {
			name = strings.TrimSpace(name[:len(name)-len(" ASC")])
		}
		name = strings.Trim(name, `"`+"`"+`[]`)
		at := -1
		for i, c := range tab.Columns {
			if foldName(c.Name) == foldName(name) {
				at = i
				break
			}
		}
		if at < 0 {
			return nil, false
		}
		keys = append(keys, at)
		keyDesc = append(keyDesc, desc)
		if desc {
			keyFmt = append(keyFmt, "-B")
		} else {
			keyFmt = append(keyFmt, "B")
		}
	}
	if len(keys) == 0 {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" || strings.ContainsAny(name, " ()+*'") {
				return nil, false
			}
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					at = i
					break
				}
			}
			if at < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	// An index the library can walk, or one that covers the statement, changes the plan.
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) != foldName(tab.Name) || ix.Partial || ix.HasExpr {
				continue
			}
			if len(ix.Columns) > 0 && foldName(ix.Columns[0]) == foldName(tab.Columns[keys[0]].Name) {
				return nil, false
			}
			holds := true
			for _, c := range src {
				found := false
				for _, name := range ix.Columns {
					if foldName(name) == foldName(tab.Columns[c].Name) {
						found = true
						break
					}
				}
				if !found {
					holds = false
					break
				}
			}
			if holds {
				return nil, false
			}
		}
	}
	// An output that is a sort key is not stored after the keys; it is read back from the ephemeral
	// index's key fields. The other outputs follow the keys and the sequence.
	keyPos := make([]int, len(src))
	nonKey := 0
	for i, c := range src {
		keyPos[i] = -1
		for j, k := range keys {
			if c == k {
				keyPos[i] = j
				break
			}
		}
		if keyPos[i] < 0 {
			nonKey++
		}
	}
	nkey := len(keys)
	ncol := len(src)
	rec := int64(nkey + ncol + 3)
	width := scanWidth(tab, append(append([]int{}, src...), keys...))
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	outStart := 5 + nkey + 5 // keys, Sequence, IfNotZero, Last, IdxLE, Delete
	makeAt := outStart + nonKey
	insertAt := makeAt + 1
	scanNext := insertAt + 1
	sortAt := scanNext + 1
	resultStart := sortAt + 1
	resultRowAt := resultStart + ncol
	resultNextAt := resultRowAt + 1
	halt := resultNextAt + 1
	txAddr := halt + 1
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenEphemeral", 1, int64(nkey+ncol+1), 0,
			Text("k("+strconv.Itoa(nkey)+","+strings.Join(keyFmt, ",")+")"), 0,
			"nColumn="+strconv.Itoa(nkey+ncol+1)),
		row(2, "Integer", limit, 1, 0, Null(), 0, "r[1]="+strconv.FormatInt(limit, 10)+"; LIMIT counter"),
		row(3, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(width)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(4, "Rewind", 0, int64(sortAt), 0, Null(), 0, ""),
	}
	for i, k := range keys {
		data = append(data, row(5+i, "Column", 0, int64(k), int64(2+i), Null(), 0,
			"r["+strconv.Itoa(2+i)+"]= cursor 0 column "+strconv.Itoa(k)))
	}
	seqReg := int64(2 + nkey)
	data = append(data, row(5+nkey, "Sequence", 1, seqReg, 0, Null(), 0,
		"r["+strconv.FormatInt(seqReg, 10)+"]=cursor[1].ctr++"))
	data = append(data, row(6+nkey, "IfNotZero", 1, int64(outStart), 0, Null(), 0,
		"if r[1]!=0 then r[1]--, goto "+strconv.Itoa(outStart)))
	data = append(data, row(7+nkey, "Last", 1, 0, 0, Null(), 0, ""))
	keyComment := "key=r[2]"
	if nkey > 1 {
		keyComment = "key=r[2.." + strconv.Itoa(nkey+1) + "]"
	}
	data = append(data, row(8+nkey, "IdxLE", 1, int64(scanNext), 2, Int(int64(nkey)), 0, keyComment))
	data = append(data, row(9+nkey, "Delete", 1, 0, 0, Null(), 0, ""))
	// The outputs that are not keys are stored after the keys and the sequence.
	at := outStart
	for i, c := range src {
		if keyPos[i] >= 0 {
			continue
		}
		reg := int64(nkey + 3 + i)
		if c == tab.RowidAlias {
			data = append(data, row(at, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+tab.Name+".rowid"))
			at++
			continue
		}
		data = append(data, row(at, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		at++
	}
	recordLen := nkey + 1 + nonKey
	data = append(data, row(makeAt, "MakeRecord", 2, int64(recordLen), rec, Null(), 0,
		"r["+strconv.FormatInt(rec, 10)+"]=mkrec(r[2.."+strconv.Itoa(recordLen+1)+"])"))
	data = append(data, row(insertAt, "IdxInsert", 1, rec, 2, Int(int64(recordLen)), 0,
		"key=r["+strconv.FormatInt(rec, 10)+"]"))
	data = append(data, row(scanNext, "Next", 0, 5, 0, Null(), 1, ""))
	data = append(data, row(sortAt, "Sort", 1, int64(halt), 0, Null(), 0, ""))
	// The reads back run from the highest register down. A key output reads its key field; any
	// other output reads the field after the keys and the sequence.
	type resultRead struct{ field, reg, col int }
	var reads []resultRead
	nonKeySeen := 0
	for i, c := range src {
		field := keyPos[i]
		if field < 0 {
			field = nkey + 1 + nonKeySeen
			nonKeySeen++
		}
		reads = append(reads, resultRead{field, nkey + 3 + i, c})
	}
	sort.Slice(reads, func(i, j int) bool { return reads[i].reg > reads[j].reg })
	for i, rr := range reads {
		data = append(data, row(resultStart+i, "Column", 1, int64(rr.field), int64(rr.reg), Null(), 0,
			"r["+strconv.Itoa(rr.reg)+"]="+tab.Columns[rr.col].Name))
	}
	firstReg := nkey + 3
	out := "output=r[" + strconv.Itoa(firstReg) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.Itoa(firstReg) + ".." + strconv.Itoa(firstReg+ncol-1) + "]"
	}
	data = append(data, row(resultRowAt, "ResultRow", int64(firstReg), int64(ncol), 0, Null(), 0, out))
	data = append(data, row(resultNextAt, "Next", 1, int64(resultStart), 0, Null(), 0, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainDeleteAll builds the instruction list of DELETE FROM <table> with no WHERE, for a plain
// rowid table with no index: the library truncates the table instead of scanning it:
//
//	0 Init         0 3
//	1 Clear        <root> 0 -1 <table> 0
//	2 Halt
//	3 Transaction  0 1 1 0            1  usesStmtJournal=0
//	4 Goto         0 1
func (db *DB) explainDeleteAll(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	rest := strings.TrimSpace(s)
	upper := strings.ToUpper(rest)
	if !strings.HasPrefix(upper, "DELETE FROM ") {
		return nil, false
	}
	tblPart := strings.TrimSpace(rest[len("DELETE FROM "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual || tab.RowidAlias >= 0 {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	return [][]Value{
		row(0, "Init", 0, 3, 0, Null(), 0, "Start at 3"),
		row(1, "Clear", int64(tab.RootPage), 0, -1, Text(tab.Name), 0, ""),
		row(2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(3, "Transaction", 0, 1, 1, Text("0"), 1, "usesStmtJournal=0"),
		row(4, "Goto", 0, 1, 0, Null(), 0, ""),
	}, true
}

func explainAffinityString(tab *Table) string {
	var b strings.Builder
	for _, c := range tab.Columns {
		switch c.affinity {
		case affText:
			b.WriteByte('B')
		case affNumeric:
			b.WriteByte('C')
		case affInteger:
			b.WriteByte('D')
		case affReal:
			b.WriteByte('E')
		default:
			b.WriteByte(' ')
		}
	}
	return strings.TrimRight(b.String(), " ")
}

// explainUpdateAll builds the instruction list of UPDATE <table> SET <column> = <literal> with no
// WHERE, for a plain rowid table with no index and no constraint:
//
//	0 Init         0 <transaction>
//	1 Null         0 1 2 0                r[1..2]=NULL
//	2 Noop         1 0 1 0
//	3 OpenWrite    0 <root> 0 <ncol>
//	4 Rewind       0 <halt>
//	5 Rowid        0 2 0                  r[2]= rowid of 0
//	6 IsNull       2 <halt> 0             if r[2]==NULL goto <halt>
//	  Column       0 <column> <3+i>       one per unchanged column, in table order
//	  Integer/String8/Null  <register>    the assigned column's new value
//	  MakeRecord   3 <ncol> 1             r[1]=mkrec(r[3..<ncol+2>])
//	  Insert       0 1 2 <table>          7  intkey=r[2] data=r[1]
//	  Next         0 5 0                  1
//	  Halt
//	  Transaction  0 1 1 0                1  usesStmtJournal=0
//	  Goto         0 1
//
// One assignment only; expressions, several assignments, an index, a constraint or a rowid alias
// fall back to the sketch.
func (db *DB) explainUpdateAll(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "UPDATE") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("UPDATE"):])
	si := strings.Index(strings.ToUpper(rest), " SET ")
	if si < 0 {
		return nil, false
	}
	tblPart := strings.TrimSpace(rest[:si])
	setPart := strings.TrimSpace(rest[si+len(" SET "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	eq := strings.Index(setPart, "=")
	if eq < 0 {
		return nil, false
	}
	colName := strings.Trim(strings.TrimSpace(setPart[:eq]), `"`+"`"+`[]`)
	raw := strings.TrimSpace(setPart[eq+1:])
	if colName == "" || strings.ContainsAny(colName, " ()+*'") || strings.Contains(raw, ",") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual || tab.RowidAlias >= 0 {
		return nil, false
	}
	assigned := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(colName) {
			assigned = i
			break
		}
		if c.NotNull || c.PK || c.Unique || c.Autoincrement || c.Default != "" || c.Check != "" {
			return nil, false
		}
	}
	if assigned < 0 {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	var opcode string
	var p1 int64
	var p4 Value
	var text string
	if strings.EqualFold(raw, "NULL") {
		opcode, text = "Null", "NULL"
	} else if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' && !strings.Contains(raw[1:len(raw)-1], "'") {
		text = raw[1 : len(raw)-1]
		opcode, p4 = "String8", Text(text)
		text = "'" + text + "'"
	} else {
		digits := strings.TrimPrefix(raw, "-")
		if digits == "" || strings.Trim(digits, "0123456789") != "" {
			return nil, false
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < -1<<31 || v > 1<<31-1 {
			return nil, false
		}
		opcode, p1, text = "Integer", v, strconv.FormatInt(v, 10)
	}
	ncol := len(tab.Columns)
	halt := 10 + ncol
	if db.ExplainPreupdateHook {
		halt++
	}
	txAddr := halt + 1
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Null", 0, 1, 2, Null(), 0, "r[1..2]=NULL"),
		row(2, "Noop", 1, 0, 1, Null(), 0, ""),
		row(3, "OpenWrite", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(ncol)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(4, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
		row(5, "Rowid", 0, 2, 0, Null(), 0, "r[2]= rowid of 0"),
		row(6, "IsNull", 2, int64(halt), 0, Null(), 0, "if r[2]==NULL goto "+strconv.Itoa(halt)),
	}
	for i, c := range tab.Columns {
		reg := int64(3 + i)
		if i == assigned {
			comment := "r[" + strconv.FormatInt(reg, 10) + "]=" + text
			if opcode == "String8" {
				data = append(data, row(7+i, "String8", 0, reg, 0, p4, 0, comment))
				continue
			}
			data = append(data, row(7+i, opcode, p1, reg, 0, Null(), 0, comment))
			continue
		}
		data = append(data, row(7+i, "Column", 0, int64(i), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(i)))
		_ = c
	}
	mrP4 := Null()
	if db.ExplainPreupdateHook {
		mrP4 = Text(explainAffinityString(tab))
	}
	data = append(data, row(7+ncol, "MakeRecord", 3, int64(ncol), 1, mrP4, 0,
		"r[1]=mkrec(r[3.."+strconv.Itoa(ncol+2)+"])"))
	addr := 8 + ncol
	if db.ExplainPreupdateHook {
		data = append(data, row(addr, "Delete", 0, 68, 2, Text(tab.Name), 2, ""))
		addr++
	}
	data = append(data, row(addr, "Insert", 0, 1, 2, Text(tab.Name), 7,
		"intkey=r[2] data=r[1]"))
	addr++
	data = append(data, row(addr, "Next", 0, 5, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 1, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainRowidWhere reads the " WHERE <rowid> = <integer>" tail of a DML statement. Only the three
// rowid names are accepted: a table with a rowid alias is refused by the callers anyway.
func explainRowidWhere(tail string) (int64, bool, bool) {
	wi := strings.Index(strings.ToUpper(tail), " WHERE ")
	if wi < 0 {
		return 0, false, true
	}
	where := strings.TrimSpace(tail[wi+len(" WHERE "):])
	eq := strings.Index(where, "=")
	if eq < 0 {
		return 0, false, false
	}
	name := strings.ToLower(strings.Trim(strings.TrimSpace(where[:eq]), `"`+"`"+`[]`))
	if name != "rowid" && name != "_rowid_" && name != "oid" {
		return 0, false, false
	}
	rhs := strings.TrimSpace(where[eq+1:])
	digits := strings.TrimPrefix(rhs, "-")
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return 0, false, false
	}
	v, err := strconv.ParseInt(rhs, 10, 64)
	if err != nil || v < -1<<31 || v > 1<<31-1 {
		return 0, false, false
	}
	return v, true, true
}

// explainDeleteRowid builds DELETE FROM <table> WHERE rowid = <n>:
//
//	0 Init         0 8
//	1 Null         0 1 0                r[1]=NULL
//	2 OpenWrite    0 <root> 0 <ncol>
//	3 Integer      <n> 2 0              r[2]=<n>
//	4 SeekRowid    0 7 2                intkey=r[2]
//	5 Rowid        0 3 0                r[3]=<t>.rowid
//	6 Delete       0 1 0 <table>        0
//	7 Halt
//	8 Transaction  0 1 1 0              1  usesStmtJournal=0
//	9 Goto         0 1
func (db *DB) explainDeleteRowid(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	upper := strings.ToUpper(s)
	if !strings.HasPrefix(upper, "DELETE FROM ") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("DELETE FROM "):])
	key, hasWhere, ok := explainRowidWhere(rest)
	if !ok || !hasWhere {
		return nil, false
	}
	tblPart := strings.TrimSpace(rest[:strings.Index(strings.ToUpper(rest), " WHERE ")])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual || tab.RowidAlias >= 0 {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	return [][]Value{
		row(0, "Init", 0, 8, 0, Null(), 0, "Start at 8"),
		row(1, "Null", 0, 1, 0, Null(), 0, "r[1]=NULL"),
		row(2, "OpenWrite", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(len(tab.Columns))), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(3, "Integer", key, 2, 0, Null(), 0, "r[2]="+strconv.FormatInt(key, 10)),
		row(4, "SeekRowid", 0, 7, 2, Null(), 0, "intkey=r[2]"),
		row(5, "Rowid", 0, 3, 0, Null(), 0, "r[3]="+tab.Name+".rowid"),
		row(6, "Delete", 0, 1, 0, Text(tab.Name), 0, ""),
		row(7, "Halt", 0, 0, 0, Null(), 0, ""),
		row(8, "Transaction", 0, 1, 1, Text("0"), 1, "usesStmtJournal=0"),
		row(9, "Goto", 0, 1, 0, Null(), 0, ""),
	}, true
}

// explainUpdateRowid builds UPDATE <table> SET <column> = <literal> WHERE rowid = <n>. The key goes
// in the register one past the record and the literal is compared with the rowid directly:
//
//	0 Init         0 <transaction>
//	1 Null         0 1 2 0                r[1..2]=NULL
//	2 Noop         1 0 1 0
//	3 OpenWrite    0 <root> 0 <ncol>
//	4 Integer      <n> <ncol+3> 0         r[<ncol+3>]=<n>
//	5 SeekRowid    0 <halt> <ncol+3>      intkey=r[<ncol+3>]
//	6 Rowid        0 2 0                  r[2]= rowid of 0
//	7 IsNull       2 <halt> 0             if r[2]==NULL goto <halt>
//	  Column       0 <column> <3+i>
//	  MakeRecord   3 <ncol> 1             r[1]=mkrec(r[3..])
//	  Insert       0 1 2 <table>          5  intkey=r[2] data=r[1]
//	  Halt
//	  Transaction  0 1 1 0                1  usesStmtJournal=0
//	  Goto         0 1
func (db *DB) explainUpdateRowid(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "UPDATE") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("UPDATE"):])
	si := strings.Index(strings.ToUpper(rest), " SET ")
	if si < 0 {
		return nil, false
	}
	tblPart := strings.TrimSpace(rest[:si])
	setPart := strings.TrimSpace(rest[si+len(" SET "):])
	wi := strings.Index(strings.ToUpper(setPart), " WHERE ")
	if wi < 0 {
		return nil, false
	}
	key, hasWhere, ok := explainRowidWhere(setPart[wi:])
	if !ok || !hasWhere {
		return nil, false
	}
	setPart = strings.TrimSpace(setPart[:wi])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	eq := strings.Index(setPart, "=")
	if eq < 0 {
		return nil, false
	}
	colName := strings.Trim(strings.TrimSpace(setPart[:eq]), `"`+"`"+`[]`)
	raw := strings.TrimSpace(setPart[eq+1:])
	if colName == "" || strings.ContainsAny(colName, " ()+*'") || strings.Contains(raw, ",") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual || tab.RowidAlias >= 0 {
		return nil, false
	}
	assigned := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(colName) {
			assigned = i
			break
		}
		if c.NotNull || c.PK || c.Unique || c.Autoincrement || c.Default != "" || c.Check != "" {
			return nil, false
		}
	}
	if assigned < 0 {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	var opcode string
	var p1 int64
	var p4 Value
	var text string
	if strings.EqualFold(raw, "NULL") {
		opcode, text = "Null", "NULL"
	} else if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' && !strings.Contains(raw[1:len(raw)-1], "'") {
		text = raw[1 : len(raw)-1]
		opcode, p4 = "String8", Text(text)
		text = "'" + text + "'"
	} else {
		digits := strings.TrimPrefix(raw, "-")
		if digits == "" || strings.Trim(digits, "0123456789") != "" {
			return nil, false
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < -1<<31 || v > 1<<31-1 {
			return nil, false
		}
		opcode, p1, text = "Integer", v, strconv.FormatInt(v, 10)
	}
	ncol := len(tab.Columns)
	keyReg := int64(ncol + 3)
	halt := 10 + ncol
	if db.ExplainPreupdateHook {
		halt++
	}
	txAddr := halt + 1
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Null", 0, 1, 2, Null(), 0, "r[1..2]=NULL"),
		row(2, "Noop", 1, 0, 1, Null(), 0, ""),
		row(3, "OpenWrite", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(ncol)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(4, "Integer", key, keyReg, 0, Null(), 0, "r["+strconv.FormatInt(keyReg, 10)+"]="+strconv.FormatInt(key, 10)),
		// A missing row jumps to the IsNull after the key load, at address 7; the IsNull itself
		// targets Halt, which is where a row that does not exist ends up either way.
		row(5, "SeekRowid", 0, 7, keyReg, Null(), 0,
			"intkey=r["+strconv.FormatInt(keyReg, 10)+"]"),
		row(6, "Rowid", 0, 2, 0, Null(), 0, "r[2]= rowid of 0"),
		row(7, "IsNull", 2, int64(halt), 0, Null(), 0, "if r[2]==NULL goto "+strconv.Itoa(halt)),
	}
	for i := range tab.Columns {
		reg := int64(3 + i)
		if i == assigned {
			comment := "r[" + strconv.FormatInt(reg, 10) + "]=" + text
			if opcode == "String8" {
				data = append(data, row(8+i, "String8", 0, reg, 0, p4, 0, comment))
				continue
			}
			data = append(data, row(8+i, opcode, p1, reg, 0, Null(), 0, comment))
			continue
		}
		data = append(data, row(8+i, "Column", 0, int64(i), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(i)))
	}
	mrP4 := Null()
	if db.ExplainPreupdateHook {
		mrP4 = Text(explainAffinityString(tab))
	}
	data = append(data, row(8+ncol, "MakeRecord", 3, int64(ncol), 1, mrP4, 0,
		"r[1]=mkrec(r[3.."+strconv.Itoa(ncol+2)+"])"))
	addr := 9 + ncol
	if db.ExplainPreupdateHook {
		data = append(data, row(addr, "Delete", 0, 68, 2, Text(tab.Name), 0, ""))
		addr++
	}
	data = append(data, row(addr, "Insert", 0, 1, 2, Text(tab.Name), 5,
		"intkey=r[2] data=r[1]"))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 1, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainInsertValues builds the instruction list of INSERT INTO <table> VALUES (...) for a plain
// rowid table with no index, no constraints and no trigger:
//
//	0 Init         0 <transaction>
//	1 OpenWrite    0 <root> 0 <ncol>     root=<root> iDb=0; <table>
//	  Integer      <value> <register>    r[<register>]=<value>
//	  String8      0 <register> 0 <text> r[<register>]='<text>'
//	  Null         0 <register>          r[<register>]=NULL
//	  NewRowid     0 1                   r[1]=rowid
//	  MakeRecord   2 <nvalues> <n+2>     r[<n+2>]=mkrec(r[2..<n+1>])
//	  Insert       0 <record> 1 <table>  57  intkey=r[1] data=r[<record>]
//	  Halt
//	  Transaction  0 1 1 0               1  usesStmtJournal=0
//	  Goto         0 1
//
// A column list, an expression, a real literal, a constraint, an index or a rowid alias changes what
// the library emits, so each falls back to the sketch.
func (db *DB) explainInsertValues(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "INSERT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("INSERT"):])
	if !hasWordAt(rest, 0, "INTO") {
		return nil, false
	}
	rest = strings.TrimSpace(rest[len("INTO"):])
	vi := strings.Index(strings.ToUpper(rest), " VALUES")
	if vi < 0 {
		return nil, false
	}
	tblPart := strings.TrimSpace(rest[:vi])
	valsPart := strings.TrimSpace(rest[vi+len(" VALUES"):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	if len(valsPart) < 2 || valsPart[0] != '(' || valsPart[len(valsPart)-1] != ')' {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual || tab.RowidAlias >= 0 {
		return nil, false
	}
	for _, c := range tab.Columns {
		if c.NotNull || c.PK || c.Unique || c.Autoincrement || c.Default != "" || c.Check != "" {
			return nil, false
		}
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	// Split on commas that are not inside a quoted literal.
	var lits []string
	inner := valsPart[1 : len(valsPart)-1]
	start, quoted := 0, false
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '\'':
			quoted = !quoted
		case ',':
			if !quoted {
				lits = append(lits, strings.TrimSpace(inner[start:i]))
				start = i + 1
			}
		}
	}
	if quoted {
		return nil, false
	}
	lits = append(lits, strings.TrimSpace(inner[start:]))
	if len(lits) != len(tab.Columns) {
		return nil, false
	}
	type lit struct {
		opcode string
		p1     int64
		p4     Value
		text   string
	}
	parsed := make([]lit, 0, len(lits))
	for _, raw := range lits {
		if strings.EqualFold(raw, "NULL") {
			parsed = append(parsed, lit{opcode: "Null", text: "NULL"})
			continue
		}
		if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' && !strings.Contains(raw[1:len(raw)-1], "'") {
			text := raw[1 : len(raw)-1]
			parsed = append(parsed, lit{opcode: "String8", p4: Text(text), text: "'" + text + "'"})
			continue
		}
		digits := strings.TrimPrefix(raw, "-")
		if digits == "" || strings.Trim(digits, "0123456789") != "" {
			return nil, false
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < -1<<31 || v > 1<<31-1 {
			return nil, false
		}
		parsed = append(parsed, lit{opcode: "Integer", p1: v, text: strconv.FormatInt(v, 10)})
	}
	nval := len(parsed)
	rec := int64(nval + 2)
	halt := 5 + nval
	txAddr := halt + 1
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenWrite", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(len(tab.Columns))), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
	}
	for i, l := range parsed {
		reg := int64(2 + i)
		comment := "r[" + strconv.FormatInt(reg, 10) + "]=" + l.text
		if l.opcode == "String8" {
			data = append(data, row(2+i, "String8", 0, reg, 0, l.p4, 0, comment))
			continue
		}
		data = append(data, row(2+i, l.opcode, l.p1, reg, 0, Null(), 0, comment))
	}
	data = append(data, row(2+nval, "NewRowid", 0, 1, 0, Null(), 0, "r[1]=rowid"))
	data = append(data, row(3+nval, "MakeRecord", 2, int64(nval), rec, Null(), 0,
		"r["+strconv.FormatInt(rec, 10)+"]=mkrec(r[2.."+strconv.FormatInt(rec-1, 10)+"])"))
	data = append(data, row(4+nval, "Insert", 0, rec, 1, Text(tab.Name), 57,
		"intkey=r[1] data=r["+strconv.FormatInt(rec, 10)+"]"))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 1, 1, Text("0"), 1, "usesStmtJournal=0"))
	data = append(data, row(txAddr+1, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainPredicate reads "<column> = <literal>" for the DML scanners. Text and integer literals
// are covered; a NULL, an expression or a column name on the right falls back, because the library
// uses IsNull or a different instruction for those.
func explainPredicate(text string, tab *Table) (col int, opcode string, p1 int64, p4 Value, shown string, ok bool) {
	eq := strings.Index(text, "=")
	if eq < 0 {
		return 0, "", 0, Value{}, "", false
	}
	name := strings.Trim(strings.TrimSpace(text[:eq]), `"`+"`"+`[]`)
	raw := strings.TrimSpace(text[eq+1:])
	if name == "" || strings.ContainsAny(name, " ()+*'") || raw == "" {
		return 0, "", 0, Value{}, "", false
	}
	col = -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(name) {
			col = i
			break
		}
	}
	if col < 0 {
		return 0, "", 0, Value{}, "", false
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' && !strings.Contains(raw[1:len(raw)-1], "'") {
		return col, "String8", 0, Text(raw[1 : len(raw)-1]), raw, true
	}
	digits := strings.TrimPrefix(raw, "-")
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return 0, "", 0, Value{}, "", false
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < -1<<31 || v > 1<<31-1 {
		return 0, "", 0, Value{}, "", false
	}
	return col, "Integer", v, Null(), raw, true
}

// explainPredicateLiteral appends the instruction that loads a predicate's literal at the end of
// the statement, where the library puts constants used only by the scan.
func explainPredicateLiteral(data [][]Value, addr int, opcode string, p1 int64, p4 Value, reg int64, shown string) [][]Value {
	comment := "r[" + strconv.FormatInt(reg, 10) + "]=" + shown
	if opcode == "String8" {
		return append(data, []Value{Int(int64(addr)), Text(opcode), Int(0), Int(reg), Int(0), p4, Int(0), Text(comment)})
	}
	return append(data, []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(reg), Int(0), Null(), Int(0), Text(comment)})
}

// explainDeleteWhere builds DELETE FROM <table> WHERE <column> = <literal> over an unindexed
// column:
//
//	0 Init         0 10
//	1 Null         0 1 0                r[1]=NULL
//	2 OpenWrite    0 <root> 0 <ncol>
//	3 Rewind       0 9 0
//	4 Column       0 <pred> 2            r[2]= cursor 0 column <pred>
//	5 Ne           3 8 2 BINARY-8        81  if r[2]!=r[3] goto 8
//	6 Rowid        0 4 0                 r[4]=<t>.rowid
//	7 Delete       0 1 0 <table>         2
//	8 Next         0 4 0                 1
//	9 Halt
//	10 Transaction 0 1 2 0               1  usesStmtJournal=0
//	11 <literal>   3
//	12 Goto        0 1
//
// The literal follows the transaction because the scan uses it, and the registers do not depend on
// the column count: r[2] holds the column and r[3] the literal.
func (db *DB) explainDeleteWhere(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	upper := strings.ToUpper(s)
	if !strings.HasPrefix(upper, "DELETE FROM ") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("DELETE FROM "):])
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if wi < 0 {
		return nil, false
	}
	tblPart := strings.TrimSpace(rest[:wi])
	pred := strings.TrimSpace(rest[wi+len(" WHERE "):])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual || tab.RowidAlias >= 0 {
		return nil, false
	}
	col, opcode, p1, p4, shown, ok := explainPredicate(pred, tab)
	if !ok {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, 10, 0, Null(), 0, "Start at 10"),
		row(1, "Null", 0, 1, 0, Null(), 0, "r[1]=NULL"),
		row(2, "OpenWrite", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(len(tab.Columns))), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(3, "Rewind", 0, 9, 0, Null(), 0, ""),
		row(4, "Column", 0, int64(col), 2, Null(), 0, "r[2]= cursor 0 column "+strconv.Itoa(col)),
		row(5, "Ne", 3, 8, 2, Text("BINARY-8"), 81, "if r[2]!=r[3] goto 8"),
		row(6, "Rowid", 0, 4, 0, Null(), 0, "r[4]="+tab.Name+".rowid"),
		row(7, "Delete", 0, 1, 0, Text(tab.Name), 2, ""),
		row(8, "Next", 0, 4, 0, Null(), 1, ""),
		row(9, "Halt", 0, 0, 0, Null(), 0, ""),
		row(10, "Transaction", 0, 1, 2, Text("0"), 1, "usesStmtJournal=0"),
	}
	data = explainPredicateLiteral(data, 11, opcode, p1, p4, 3, shown)
	data = append(data, row(12, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainUpdateWhere builds UPDATE <table> SET <column> = <literal> WHERE <column> = <literal> over
// an unindexed column. The predicate column and its literal follow the record block, so their
// registers are ncol+3 and ncol+4; the assigned literal sits in the column's place in the record:
//
//	0 Init         0 <transaction>
//	1 Null         0 1 2 0                r[1..2]=NULL
//	2 Noop         1 0 1 0
//	3 OpenWrite    0 <root> 0 <ncol>
//	4 Rewind       0 <halt>
//	5 Column       0 <pred> <ncol+3>      r[<ncol+3>]= cursor 0 column <pred>
//	6 Ne           <ncol+4> <next> <ncol+3> BINARY-8  81  if r[<ncol+3>]!=r[<ncol+4>] goto <next>
//	7 Rowid        0 2 0                  r[2]= rowid of 0
//	8 IsNull       2 <halt> 0
//	  Column       0 <column> <3+i>
//	  MakeRecord   3 <ncol> 1             r[1]=mkrec(r[3..])
//	  Insert       0 1 2 <table>          7  intkey=r[2] data=r[1]
//	  Next         0 5 0                  1
//	  Halt
//	  Transaction  0 1 2 0                1  usesStmtJournal=0
//	  <literal>    <ncol+4>
//	  Goto         0 1
func (db *DB) explainUpdateWhere(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "UPDATE") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("UPDATE"):])
	si := strings.Index(strings.ToUpper(rest), " SET ")
	if si < 0 {
		return nil, false
	}
	tblPart := strings.TrimSpace(rest[:si])
	setPart := strings.TrimSpace(rest[si+len(" SET "):])
	wi := strings.Index(strings.ToUpper(setPart), " WHERE ")
	if wi < 0 {
		return nil, false
	}
	pred := strings.TrimSpace(setPart[wi+len(" WHERE "):])
	setPart = strings.TrimSpace(setPart[:wi])
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	eq := strings.Index(setPart, "=")
	if eq < 0 {
		return nil, false
	}
	colName := strings.Trim(strings.TrimSpace(setPart[:eq]), `"`+"`"+`[]`)
	raw := strings.TrimSpace(setPart[eq+1:])
	if colName == "" || strings.ContainsAny(colName, " ()+*'") || strings.Contains(raw, ",") {
		return nil, false
	}
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual || tab.RowidAlias >= 0 {
		return nil, false
	}
	predCol, popcode, pp1, pp4, pshown, ok := explainPredicate(pred, tab)
	if !ok {
		return nil, false
	}
	assigned := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(colName) {
			assigned = i
			break
		}
		if c.NotNull || c.PK || c.Unique || c.Autoincrement || c.Default != "" || c.Check != "" {
			return nil, false
		}
	}
	if assigned < 0 {
		return nil, false
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(tab.Name) {
				return nil, false
			}
		}
	}
	// The assigned value: a text, integer or NULL literal.
	var aopcode string
	var ap1 int64
	var ap4 Value
	var ashown string
	if strings.EqualFold(raw, "NULL") {
		aopcode, ashown = "Null", "NULL"
	} else if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' && !strings.Contains(raw[1:len(raw)-1], "'") {
		text := raw[1 : len(raw)-1]
		aopcode, ap4, ashown = "String8", Text(text), raw
	} else {
		digits := strings.TrimPrefix(raw, "-")
		if digits == "" || strings.Trim(digits, "0123456789") != "" {
			return nil, false
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < -1<<31 || v > 1<<31-1 {
			return nil, false
		}
		aopcode, ap1, ashown = "Integer", v, strconv.FormatInt(v, 10)
	}
	ncol := len(tab.Columns)
	predReg := int64(ncol + 3)
	litReg := int64(ncol + 4)
	preExtra := 0
	if db.ExplainPreupdateHook {
		preExtra = 1
	}
	nextAt := 11 + ncol + preExtra
	halt := 12 + ncol + preExtra
	txAddr := 13 + ncol + preExtra
	litAddr := 14 + ncol + preExtra
	gotoAddr := 15 + ncol + preExtra
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Null", 0, 1, 2, Null(), 0, "r[1..2]=NULL"),
		row(2, "Noop", 1, 0, 1, Null(), 0, ""),
		row(3, "OpenWrite", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(ncol)), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(4, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
		row(5, "Column", 0, int64(predCol), predReg, Null(), 0,
			"r["+strconv.FormatInt(predReg, 10)+"]= cursor 0 column "+strconv.Itoa(predCol)),
		row(6, "Ne", litReg, int64(nextAt), predReg, Text("BINARY-8"), 81,
			"if r["+strconv.FormatInt(predReg, 10)+"]!=r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(nextAt)),
		row(7, "Rowid", 0, 2, 0, Null(), 0, "r[2]= rowid of 0"),
		row(8, "IsNull", 2, int64(halt), 0, Null(), 0, "if r[2]==NULL goto "+strconv.Itoa(halt)),
	}
	for i := range tab.Columns {
		reg := int64(3 + i)
		if i == assigned {
			if aopcode == "String8" {
				data = append(data, row(9+i, "String8", 0, reg, 0, ap4, 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+ashown))
				continue
			}
			if aopcode == "Null" {
				data = append(data, row(9+i, "Null", 0, reg, 0, Null(), 0,
					"r["+strconv.FormatInt(reg, 10)+"]=NULL"))
				continue
			}
			data = append(data, row(9+i, "Integer", ap1, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+ashown))
			continue
		}
		data = append(data, row(9+i, "Column", 0, int64(i), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(i)))
	}
	mrP4 := Null()
	if db.ExplainPreupdateHook {
		mrP4 = Text(explainAffinityString(tab))
	}
	data = append(data, row(9+ncol, "MakeRecord", 3, int64(ncol), 1, mrP4, 0,
		"r[1]=mkrec(r[3.."+strconv.Itoa(ncol+2)+"])"))
	addr := 10 + ncol
	if db.ExplainPreupdateHook {
		data = append(data, row(addr, "Delete", 0, 68, 2, Text(tab.Name), 2, ""))
		addr++
	}
	data = append(data, row(addr, "Insert", 0, 1, 2, Text(tab.Name), 7,
		"intkey=r[2] data=r[1]"))
	data = append(data, row(nextAt, "Next", 0, 5, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 1, 2, Text("0"), 1, "usesStmtJournal=0"))
	data = explainPredicateLiteral(data, litAddr, popcode, pp1, pp4, litReg, pshown)
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainNestedLoopJoin builds the instruction list of a two-table join that the library answers
// with a nested loop over an index on the second table's join column:
//
//	0 Init         0 <transaction>
//	1 OpenRead     0 <outer root> 0 <outer width>
//	2 OpenRead     1 <inner root> 0 <inner width>
//	3 OpenRead     2 <index root> 0 k(2,,) 2
//	4 Rewind       0 <halt>
//	5 Column       0 <outer key> 1           r[1]= cursor 0 column <outer key>
//	6 IsNull       1 <outer next> 0          if r[1]==NULL goto <outer next>
//	7 SeekGE       2 <outer next> 1 1        key=r[1]
//	8 IdxGT        2 <outer next> 1 1        key=r[1]
//	9 DeferredSeek 2 0 1                     Move 1 to 2.rowid if needed
//	  Column       <cursor> <column> <2+i>
//	  ResultRow    2 <ncol>
//	  Next         2 <first inner> 1
//	  Next         0 <first outer body> 0    1
//	  Halt
//	  Transaction  0 0 3 0                   1  usesStmtJournal=0
//	  Goto         0 1
//
// Both tables must be plain rowid tables, the inner join column must have exactly one single-column
// BINARY ascending index, the outer one must have none, and the join columns must carry no affinity,
// which is what keeps the comparison free of conversion opcodes. Every selected column is qualified
// by its table.
func (db *DB) explainNestedLoopJoin(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	if !hasWordAt(s, 0, "SELECT") {
		return nil, false
	}
	rest := strings.TrimSpace(s[len("SELECT"):])
	fi := strings.Index(strings.ToUpper(rest), " FROM ")
	wi := strings.Index(strings.ToUpper(rest), " WHERE ")
	if fi < 0 || wi < 0 || wi < fi {
		return nil, false
	}
	colPart := strings.TrimSpace(rest[:fi])
	fromPart := strings.TrimSpace(rest[fi+len(" FROM ") : wi])
	wherePart := strings.TrimSpace(rest[wi+len(" WHERE "):])
	// Two comma-separated tables, no aliases. The cursor number follows the written order (0 and 1)
	// even when the planner loops over the second table first.
	parts := strings.Split(fromPart, ",")
	if len(parts) != 2 {
		return nil, false
	}
	firstName := strings.TrimSpace(parts[0])
	secondName := strings.TrimSpace(parts[1])
	if firstName == "" || secondName == "" || strings.ContainsAny(firstName, " \t()") || strings.ContainsAny(secondName, " \t()") {
		return nil, false
	}
	first, err := db.Table(strings.Trim(firstName, `"`+"`"+`[]`))
	if err != nil || first == nil || first.Virtual || first.RowidAlias >= 0 {
		return nil, false
	}
	second, err := db.Table(strings.Trim(secondName, `"`+"`"+`[]`))
	if err != nil || second == nil || second.Virtual || second.RowidAlias >= 0 {
		return nil, false
	}
	type side struct {
		tab   *Table
		cur   int64
		key   int
		index *Index
	}
	sides := map[string]*side{
		foldName(first.Name):  {tab: first, cur: 0, key: -1},
		foldName(second.Name): {tab: second, cur: 1, key: -1},
	}
	// The WHERE clause is one equality of a column from each table, and optionally simple
	// predicates on either table joined by AND.
	whereParts := splitSQLAnd(wherePart)
	if len(whereParts) == 0 || len(whereParts) > 3 {
		return nil, false
	}
	eqPart := whereParts[0]
	extraParts := whereParts[1:]
	eq := strings.Index(eqPart, "=")
	if eq < 0 {
		return nil, false
	}
	for _, ref := range []string{eqPart[:eq], eqPart[eq+1:]} {
		parts := strings.SplitN(strings.TrimSpace(ref), ".", 2)
		if len(parts) != 2 {
			return nil, false
		}
		sd, ok := sides[foldName(strings.Trim(parts[0], `"`+"`"+`[]`))]
		if !ok {
			return nil, false
		}
		col := -1
		for i, c := range sd.tab.Columns {
			if foldName(c.Name) == foldName(strings.Trim(parts[1], `"`+"`"+`[]`)) {
				col = i
				break
			}
		}
		if col < 0 || sd.key >= 0 {
			return nil, false
		}
		sd.key = col
	}
	for _, sd := range sides {
		if sd.key < 0 || sd.tab.Columns[sd.key].Type != "" {
			return nil, false
		}
	}
	// A usable index is one single-column BINARY ascending index on the join column; at most one
	// per table, otherwise the choice is the planner's.
	indexes, err := db.Indexes()
	if err != nil {
		return nil, false
	}
	for _, ix := range indexes {
		if ix.Partial || ix.HasExpr || len(ix.Columns) != 1 {
			continue
		}
		if len(ix.Desc) == 1 && ix.Desc[0] {
			continue
		}
		if len(ix.Collations) == 1 && ix.Collations[0] != "" && !strings.EqualFold(ix.Collations[0], "BINARY") {
			continue
		}
		for _, sd := range sides {
			if foldName(ix.TblName) == foldName(sd.tab.Name) && foldName(ix.Columns[0]) == foldName(sd.tab.Columns[sd.key].Name) {
				if sd.index != nil {
					return nil, false
				}
				sd.index = ix
			}
		}
	}
	firstSide := sides[foldName(first.Name)]
	secondSide := sides[foldName(second.Name)]
	// The indexed table is the inner one. With an index on both, the library keeps the written
	// order; with one only on the first table, the second table becomes the outer loop.
	var outer, inner *side
	switch {
	case secondSide.index != nil:
		outer, inner = firstSide, secondSide
	case firstSide.index != nil:
		outer, inner = secondSide, firstSide
	default:
		return nil, false
	}
	type extraPred struct {
		sd      *side
		col     int
		outer   bool
		opcode  string
		litOp   string
		litP1   int64
		litP4   Value
		litText string
		litReg  int64
	}
	ops := []struct{ sql, inv string }{
		{">=", "Lt"}, {"<=", "Gt"}, {"<>", "Eq"}, {"!=", "Eq"},
		{"=", "Ne"}, {">", "Le"}, {"<", "Ge"},
	}
	var extras []*extraPred
	for _, extraPart := range extraParts {
		at := -1
		inv := ""
		opLen := 0
		for i := 0; i < len(extraPart) && at < 0; i++ {
			for _, cand := range ops {
				if strings.HasPrefix(extraPart[i:], cand.sql) {
					at, inv, opLen = i, cand.inv, len(cand.sql)
					break
				}
			}
		}
		if at < 0 {
			return nil, false
		}
		refParts := strings.SplitN(strings.TrimSpace(extraPart[:at]), ".", 2)
		if len(refParts) != 2 {
			return nil, false
		}
		sd, ok := sides[foldName(strings.Trim(refParts[0], `"`+"`"+`[]`))]
		if !ok {
			return nil, false
		}
		colName := strings.Trim(refParts[1], `"`+"`"+`[]`)
		col := -1
		for i, c := range sd.tab.Columns {
			if foldName(c.Name) == foldName(colName) {
				col = i
				break
			}
		}
		if col < 0 || col == sd.key || col == sd.tab.RowidAlias || sd.tab.Columns[col].Collate != "" {
			return nil, false
		}
		raw := strings.TrimSpace(extraPart[at+opLen:])
		ep := &extraPred{sd: sd, col: col, outer: sd == outer, opcode: inv}
		if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' && !strings.Contains(raw[1:len(raw)-1], "'") {
			ep.litOp = "String8"
			ep.litP4 = Text(raw[1 : len(raw)-1])
			ep.litText = raw
		} else {
			digits := strings.TrimPrefix(raw, "-")
			if digits == "" || strings.Trim(digits, "0123456789") != "" {
				return nil, false
			}
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || v < -1<<31 || v > 1<<31-1 {
				return nil, false
			}
			ep.litOp = "Integer"
			ep.litP1 = v
			ep.litText = raw
		}
		extras = append(extras, ep)
	}
	var outerExtra, innerExtra *extraPred
	for _, ep := range extras {
		if ep.outer {
			if outerExtra != nil {
				return nil, false
			}
			outerExtra = ep
			ep.litReg = 2
		} else {
			if innerExtra != nil {
				return nil, false
			}
			innerExtra = ep
		}
	}
	if outerExtra != nil {
		if innerExtra != nil {
			innerExtra.litReg = 4
		}
	} else if innerExtra != nil {
		innerExtra.litReg = 3
	}
	// Selected columns, qualified by table. A star expands in written order.
	type outCol struct {
		tab *Table
		col int
		cur int64
	}
	var out []outCol
	resolve := func(ref string) (outCol, bool) {
		parts := strings.SplitN(strings.TrimSpace(ref), ".", 2)
		if len(parts) != 2 {
			return outCol{}, false
		}
		sd, ok := sides[foldName(strings.Trim(parts[0], `"`+"`"+`[]`))]
		if !ok {
			return outCol{}, false
		}
		for i, c := range sd.tab.Columns {
			if foldName(c.Name) == foldName(strings.Trim(parts[1], `"`+"`"+`[]`)) {
				return outCol{tab: sd.tab, col: i, cur: sd.cur}, true
			}
		}
		return outCol{}, false
	}
	if colPart == "*" {
		for _, sd := range []*side{firstSide, secondSide} {
			for i := range sd.tab.Columns {
				out = append(out, outCol{tab: sd.tab, col: i, cur: sd.cur})
			}
		}
	} else {
		for _, ref := range strings.Split(colPart, ",") {
			oc, ok := resolve(ref)
			if !ok {
				return nil, false
			}
			out = append(out, oc)
		}
	}
	width := func(sd *side) int {
		cols := []int{sd.key}
		for _, ep := range extras {
			if ep.sd == sd {
				cols = append(cols, ep.col)
			}
		}
		for _, oc := range out {
			if oc.cur == sd.cur {
				cols = append(cols, oc.col)
			}
		}
		return scanWidth(sd.tab, cols)
	}
	outerWidth, innerWidth := width(outer), width(inner)
	ncol := len(out)
	outerNext := 12 + ncol + 2*len(extras)
	innerNext := 11 + ncol + 2*len(extras)
	halt := 13 + ncol + 2*len(extras)
	txAddr := 14 + ncol + 2*len(extras)
	keyReg := int64(1)
	outBase := int64(2)
	if outerExtra != nil {
		// The outer predicate takes r[1] and r[2], so the join key moves to r[3].
		keyReg = 3
		outBase = 4
	}
	if innerExtra != nil {
		outBase = 4
		if outerExtra != nil {
			// With both predicates the outer one's column register is reused for the inner
			// predicate, and the outputs move to r[5].
			outBase = 5
		}
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", outer.cur, int64(outer.tab.RootPage), 0, Text(strconv.Itoa(outerWidth)), 0,
			"root="+strconv.Itoa(int(outer.tab.RootPage))+" iDb=0; "+outer.tab.Name),
		row(2, "OpenRead", inner.cur, int64(inner.tab.RootPage), 0, Text(strconv.Itoa(innerWidth)), 0,
			"root="+strconv.Itoa(int(inner.tab.RootPage))+" iDb=0; "+inner.tab.Name),
		row(3, "OpenRead", 2, int64(inner.index.RootPage), 0, Text("k(2,,)"), 2,
			"root="+strconv.Itoa(int(inner.index.RootPage))+" iDb=0; "+inner.index.Name),
		row(4, "Rewind", outer.cur, int64(halt), 0, Null(), 0, ""),
	}
	addr := 5
	if outerExtra != nil {
		p5 := int64(81)
		if outerExtra.sd.tab.Columns[outerExtra.col].affinity == affText {
			p5 = 82
		}
		data = append(data,
			row(addr, "Column", outer.cur, int64(outerExtra.col), 1, Null(), 0,
				"r[1]= cursor "+strconv.FormatInt(outer.cur, 10)+" column "+strconv.Itoa(outerExtra.col)),
			row(addr+1, outerExtra.opcode, 2, int64(outerNext), 1, Text("BINARY-8"), p5,
				"if r[1]"+explainCompareSymbol(outerExtra.opcode)+"r[2] goto "+strconv.Itoa(outerNext)),
		)
		addr += 2
	}
	keyAddr := addr
	data = append(data,
		row(keyAddr, "Column", outer.cur, int64(outer.key), keyReg, Null(), 0,
			"r["+strconv.FormatInt(keyReg, 10)+"]= cursor "+strconv.FormatInt(outer.cur, 10)+" column "+strconv.Itoa(outer.key)),
		row(keyAddr+1, "IsNull", keyReg, int64(outerNext), 0, Null(), 0,
			"if r["+strconv.FormatInt(keyReg, 10)+"]==NULL goto "+strconv.Itoa(outerNext)),
	)
	seekAddr := keyAddr + 2
	idxGTAddr := keyAddr + 3
	data = append(data,
		row(seekAddr, "SeekGE", 2, int64(outerNext), keyReg, Int(1), 0,
			"key=r["+strconv.FormatInt(keyReg, 10)+"]"),
		row(idxGTAddr, "IdxGT", 2, int64(outerNext), keyReg, Int(1), 0,
			"key=r["+strconv.FormatInt(keyReg, 10)+"]"),
		row(idxGTAddr+1, "DeferredSeek", 2, 0, inner.cur, Null(), 0,
			"Move "+strconv.FormatInt(inner.cur, 10)+" to 2.rowid if needed"),
	)
	addr = idxGTAddr + 2
	if innerExtra != nil {
		p5 := int64(81)
		if innerExtra.sd.tab.Columns[innerExtra.col].affinity == affText {
			p5 = 82
		}
		colReg := int64(2)
		if outerExtra != nil {
			colReg = 1
		}
		data = append(data,
			row(addr, "Column", inner.cur, int64(innerExtra.col), colReg, Null(), 0,
				"r["+strconv.FormatInt(colReg, 10)+"]= cursor "+strconv.FormatInt(inner.cur, 10)+" column "+strconv.Itoa(innerExtra.col)),
			row(addr+1, innerExtra.opcode, innerExtra.litReg, int64(innerNext), colReg, Text("BINARY-8"), p5,
				"if r["+strconv.FormatInt(colReg, 10)+"]"+explainCompareSymbol(innerExtra.opcode)+"r["+strconv.FormatInt(innerExtra.litReg, 10)+"] goto "+strconv.Itoa(innerNext)),
		)
		addr += 2
	}
	outStart := addr
	for i, oc := range out {
		reg := outBase + int64(i)
		data = append(data, row(outStart+i, "Column", oc.cur, int64(oc.col), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor "+strconv.FormatInt(oc.cur, 10)+" column "+strconv.Itoa(oc.col)))
	}
	outComment := "output=r[" + strconv.FormatInt(outBase, 10) + "]"
	if ncol > 1 {
		outComment = "output=r[" + strconv.FormatInt(outBase, 10) + ".." + strconv.FormatInt(outBase+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(outStart+ncol, "ResultRow", outBase, int64(ncol), 0, Null(), 0, outComment))
	data = append(data, row(innerNext, "Next", 2, int64(idxGTAddr), 1, Null(), 0, ""))
	data = append(data, row(outerNext, "Next", outer.cur, 5, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 3, Text("0"), 1, "usesStmtJournal=0"))
	gotoAddr := txAddr + 1
	var litOrder []*extraPred
	if outerExtra != nil {
		litOrder = append(litOrder, outerExtra)
	}
	if innerExtra != nil {
		litOrder = append(litOrder, innerExtra)
	}
	for _, ep := range litOrder {
		data = append(data, row(gotoAddr, ep.litOp, ep.litP1, ep.litReg, 0, ep.litP4, 0,
			"r["+strconv.FormatInt(ep.litReg, 10)+"]="+ep.litText))
		gotoAddr++
	}
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainCompoundRightRowid builds a one-column compound whose right input is a rowid. The right
// coroutine needs no sorter: it yields rowids directly. Its output register is 8 when the left
// input is also a rowid and 11 when the left input is sorted. The operator tail is the rowid-left
// tail, and the output comparison keys have no B because the values are rowids.
func (db *DB) explainCompoundRightRowid(op string, left *Table, leftCols []int, leftNames []string,
	right *Table, rightCols []int, rightNames []string, leftRowid bool,
	leftFilter, rightFilter *armFilter, desc bool) ([][]Value, bool) {
	n := len(leftCols)
	leftF, rightF := 0, 0
	if leftFilter != nil {
		leftF = 1
	}
	if rightFilter != nil {
		rightF = 1
	}
	if !leftRowid && leftFilter != nil && len(leftCols) == 1 &&
		leftFilter.opcode == "Ne" && leftFilter.col == leftCols[0] {
		return nil, false
	}
	leftOut := 6 + n + 2*leftF
	rightOut := 6 + 2*n + 2*(leftF+rightF)
	outA := 16 + 2*n + 2*(leftF+rightF)
	if !leftRowid {
		leftOut = 6 + 2*n + 2*leftF
		rightOut = 8 + 3*n + 2*(leftF+rightF)
		outA = 22 + 3*n + 2*(leftF+rightF)
	}
	outB := outA + 8
	compare := outA + 32
	switch op {
	case "INTERSECT":
		compare = outA + 13
	case "EXCEPT":
		compare = outA + 17
	}
	txAddr := compare + 3
	leftWidth := scanWidth(left, leftCols)
	rightWidth := scanWidth(right, rightCols)
	if leftFilter != nil {
		leftWidth = scanWidth(left, append(append([]int{}, leftCols...), leftFilter.col))
	}
	if rightFilter != nil {
		rightWidth = scanWidth(right, append(append([]int{}, rightCols...), rightFilter.col))
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, 0, 0, Null(), 0, ""),
		row(1, "Integer", 0, 1, 0, Null(), 0, "r[1]=0"),
	}
	rightStart := 9 + n + 2*leftF
	if !leftRowid {
		rightStart = 15 + 2*n + 2*leftF
	}
	leftTemp, leftLit := int64(leftOut-2), int64(leftOut-1)
	if !leftRowid {
		leftTemp, leftLit = int64(4+n+2*leftF), int64(5+n+2*leftF)
	}
	leftScan, leftNext := "Rewind", "Next"
	rightScan, rightNext := "Rewind", "Next"
	if desc {
		if leftRowid {
			leftScan, leftNext = "Last", "Prev"
		}
		rightScan, rightNext = "Last", "Prev"
	}
	if leftRowid {
		data = append(data,
			row(2, "InitCoroutine", int64(2+n), int64(rightStart), 3, Null(), 0, "SUBR: next-A"),
			row(3, "Noop", 2, int64(2*n+1), 0, Null(), 0, ""),
			row(4, "OpenRead", 1, int64(left.RootPage), 0, Text(strconv.Itoa(leftWidth)), 0,
				"root="+strconv.Itoa(int(left.RootPage))+" iDb=0; "+left.Name),
			row(5, leftScan, 1, int64(8+n+2*leftF), 0, Null(), 0, ""),
		)
		if leftFilter != nil {
			leftFilter.tempReg, leftFilter.litReg = leftTemp, leftLit
			nextAddr := int64(7 + n + 2*leftF)
			data = append(data,
				row(6, "Column", 1, int64(leftFilter.col), leftTemp, Null(), 0,
					"r["+strconv.FormatInt(leftTemp, 10)+"]= cursor 1 column "+strconv.Itoa(leftFilter.col)),
				row(7, leftFilter.opcode, leftLit, nextAddr, leftTemp, Text("BINARY-8"), leftFilter.p5,
					"if r["+strconv.FormatInt(leftTemp, 10)+"]"+leftFilter.comment+"r["+strconv.FormatInt(leftLit, 10)+"] goto "+strconv.FormatInt(nextAddr, 10)),
			)
		}
		for i, col := range leftCols {
			reg := int64(leftOut + i)
			at := 6 + 2*leftF + i
			if col == left.RowidAlias {
				data = append(data, row(at, "Rowid", 1, reg, 0, Null(), 0,
					"r["+strconv.Itoa(int(reg))+"]="+left.Name+".rowid"))
				continue
			}
			data = append(data, row(at, "Column", 1, int64(col), reg, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]= cursor 1 column "+strconv.Itoa(col)))
		}
		data = append(data,
			row(6+n+2*leftF, "Yield", int64(2+n), 0, 0, Null(), 0, ""),
			row(7+n+2*leftF, leftNext, 1, 6, 0, Null(), 1, ""),
			row(8+n+2*leftF, "EndCoroutine", int64(2+n), 0, 0, Null(), 0, ""),
		)
	} else {
		leftPrep := int64(6 + n + 2*leftF)
		leftRecord := int64(6 + 3*n + 2*leftF)
		leftPseudo := leftRecord + 1
		data = append(data,
			row(2, "InitCoroutine", int64(2+n), int64(rightStart), 3, Null(), 0, "SUBR: next-A"),
			row(3, "SorterOpen", 2, int64(2*n+1), 0, Text(compoundKDir(n, desc)), 0, ""),
			row(4, "OpenRead", 1, int64(left.RootPage), 0, Text(strconv.Itoa(leftWidth)), 0,
				"root="+strconv.Itoa(int(left.RootPage))+" iDb=0; "+left.Name),
			row(5, "Rewind", 1, int64(9+n+2*leftF), 0, Null(), 0, ""),
		)
		if leftFilter != nil {
			leftFilter.tempReg, leftFilter.litReg = leftTemp, leftLit
			nextAddr := int64(8 + n + 2*leftF)
			data = append(data,
				row(6, "Column", 1, int64(leftFilter.col), leftTemp, Null(), 0,
					"r["+strconv.FormatInt(leftTemp, 10)+"]= cursor 1 column "+strconv.Itoa(leftFilter.col)),
				row(7, leftFilter.opcode, leftLit, nextAddr, leftTemp, Text("BINARY-8"), leftFilter.p5,
					"if r["+strconv.FormatInt(leftTemp, 10)+"]"+leftFilter.comment+"r["+strconv.FormatInt(leftLit, 10)+"] goto "+strconv.FormatInt(nextAddr, 10)),
			)
		}
		for i, col := range leftCols {
			reg := leftPrep + int64(i)
			data = append(data, row(6+2*leftF+i, "Column", 1, int64(col), reg, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]= cursor 1 column "+strconv.Itoa(col)))
		}
		data = append(data,
			row(6+n+2*leftF, "MakeRecord", leftPrep, int64(n), leftRecord, Null(), 0,
				"r["+strconv.Itoa(int(leftRecord))+"]=mkrec("+compoundRange(int(leftPrep), n)+")"),
			row(7+n+2*leftF, "SorterInsert", 2, leftRecord, leftPrep, Int(int64(n)), 0,
				"key=r["+strconv.Itoa(int(leftRecord))+"]"),
			row(8+n+2*leftF, "Next", 1, 6, 0, Null(), 1, ""),
			row(9+n+2*leftF, "OpenPseudo", 3, leftPseudo, int64(2*n+1), Null(), 0,
				strconv.Itoa(2*n+1)+" columns in r["+strconv.Itoa(int(leftPseudo))+"]"),
			row(10+n+2*leftF, "SorterSort", 2, int64(14+2*n+2*leftF), 0, Null(), 0, ""),
			row(11+n+2*leftF, "SorterData", 2, leftPseudo, 3, Null(), 0,
				"r["+strconv.Itoa(int(leftPseudo))+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(leftOut + i)
			data = append(data, row(12+n+2*leftF+(n-1-i), "Column", 3, int64(i), reg, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]="+leftNames[i]))
		}
		data = append(data,
			row(12+2*n+2*leftF, "Yield", int64(2+n), 0, 0, Null(), 0, ""),
			row(13+2*n+2*leftF, "SorterNext", 2, int64(11+n+2*leftF), 0, Null(), 0, ""),
			row(14+2*n+2*leftF, "EndCoroutine", int64(2+n), 0, 0, Null(), 0, ""),
		)
	}
	noopP1 := int64(4)
	if leftRowid {
		noopP1 = 3
	}
	rightTemp, rightLit := int64(rightOut-2), int64(rightOut-1)
	data = append(data,
		row(rightStart, "InitCoroutine", int64(3+n), int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
		row(rightStart+1, "Noop", noopP1, int64(2*n+1), 0, Null(), 0, ""),
		row(rightStart+2, "OpenRead", 0, int64(right.RootPage), 0, Text(strconv.Itoa(rightWidth)), 0,
			"root="+strconv.Itoa(int(right.RootPage))+" iDb=0; "+right.Name),
		row(rightStart+3, rightScan, 0, int64(rightStart+6+n+2*rightF), 0, Null(), 0, ""),
	)
	if rightFilter != nil {
		rightFilter.tempReg, rightFilter.litReg = rightTemp, rightLit
		nextAddr := int64(rightStart + 5 + n + 2*rightF)
		data = append(data,
			row(rightStart+4, "Column", 0, int64(rightFilter.col), rightTemp, Null(), 0,
				"r["+strconv.FormatInt(rightTemp, 10)+"]= cursor 0 column "+strconv.Itoa(rightFilter.col)),
			row(rightStart+5, rightFilter.opcode, rightLit, nextAddr, rightTemp, Text("BINARY-8"), rightFilter.p5,
				"if r["+strconv.FormatInt(rightTemp, 10)+"]"+rightFilter.comment+"r["+strconv.FormatInt(rightLit, 10)+"] goto "+strconv.FormatInt(nextAddr, 10)),
		)
	}
	for i, col := range rightCols {
		reg := int64(rightOut + i)
		at := rightStart + 4 + 2*rightF + i
		if col == right.RowidAlias {
			data = append(data, row(at, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]="+right.Name+".rowid"))
			continue
		}
		data = append(data, row(at, "Column", 0, int64(col), reg, Null(), 0,
			"r["+strconv.Itoa(int(reg))+"]= cursor 0 column "+strconv.Itoa(col)))
	}
	data = append(data,
		row(rightStart+4+n+2*rightF, "Yield", int64(3+n), 0, 0, Null(), 0, ""),
		row(rightStart+5+n+2*rightF, rightNext, 0, int64(rightStart+4), 0, Null(), 1, ""),
		row(rightStart+6+n+2*rightF, "EndCoroutine", int64(3+n), 0, 0, Null(), 0, ""),
	)
	leftKey := Text(compoundK(n))
	if leftRowid {
		if db.ExplainRowidKeyCollation {
			leftKey = Text("k(" + strconv.Itoa(n) + "," + strings.TrimSuffix(strings.Repeat("B,", n), ",") + ")")
		} else {
			leftKey = Text("k(" + strconv.Itoa(n) + "," + strings.Repeat(",B", n-1) + ")")
		}
	}
	copyComment := func(dst, src int) string {
		if n == 1 {
			return "r[" + strconv.Itoa(dst) + "]=r[" + strconv.Itoa(src) + "]"
		}
		return "r[" + strconv.Itoa(dst) + ".." + strconv.Itoa(dst+n-1) + "]=r[" +
			strconv.Itoa(src) + ".." + strconv.Itoa(src+n-1) + "]"
	}
	data = append(data,
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "IfNot", 1, int64(outA+4), 0, Null(), 0, ""),
		row(outA+2, "Compare", int64(leftOut), 2, int64(n), leftKey, 0,
			compoundRange(leftOut, n)+" <-> "+compoundRange(2, n)),
		row(outA+3, "Jump", int64(outA+4), int64(outA+7), int64(outA+4), Null(), 0, ""),
		row(outA+4, "Copy", int64(leftOut), 2, int64(n-1), Null(), 0, copyComment(2, leftOut)),
		row(outA+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
		row(outA+6, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0,
			"output="+compoundRange(leftOut, n)),
		row(outA+7, "Return", int64(4+n), 0, 0, Null(), 0, ""),
	)
	if op == "UNION" {
		data = append(data,
			row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
			row(outB+1, "IfNot", 1, int64(outB+4), 0, Null(), 0, ""),
			row(outB+2, "Compare", int64(rightOut), 2, int64(n), leftKey, 0,
				compoundRange(rightOut, n)+" <-> "+compoundRange(2, n)),
			row(outB+3, "Jump", int64(outB+4), int64(outB+7), int64(outB+4), Null(), 0, ""),
			row(outB+4, "Copy", int64(rightOut), 2, int64(n-1), Null(), 0, copyComment(2, rightOut)),
			row(outB+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
			row(outB+6, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0,
				"output="+compoundRange(rightOut, n)),
			row(outB+7, "Return", int64(5+n), 0, 0, Null(), 0, ""),
		)
	}
	switch op {
	case "UNION":
		eofA := outB + 8
		eofB := eofA + 4
		data = append(data,
			row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
			row(eofA+1, "Gosub", int64(5+n), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofA+2, "Yield", int64(3+n), int64(compare+2), 0, Null(), 0, "next-B"),
			row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
			row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(eofB+1, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+2, "Yield", int64(2+n), int64(compare+2), 0, Null(), 0, "next-A"),
			row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
			row(eofB+4, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+5, "Yield", int64(2+n), int64(eofA+1), 0, Null(), 0, "next-A"),
			row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+7, "Gosub", int64(5+n), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofB+8, "Yield", int64(3+n), int64(eofB+1), 0, Null(), 0, "next-B"),
			row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+10, "Yield", int64(2+n), int64(eofA+2), 0, Null(), 0, "next-A"),
			row(eofB+11, "Yield", int64(3+n), int64(eofB+1), 0, Null(), 0, "next-B"),
			row(compare, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(compare+1, "Jump", int64(eofB+4), int64(eofB+5), int64(eofB+7), Null(), 0, ""),
			row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "INTERSECT":
		t := outA + 8
		data = append(data,
			row(t, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(t+1, "Yield", int64(2+n), int64(t+7), 0, Null(), 0, "next-A"),
			row(t+2, "Goto", 0, int64(t+5), 0, Null(), 0, ""),
			row(t+3, "Yield", int64(2+n), int64(t+7), 0, Null(), 0, "next-A"),
			row(t+4, "Yield", int64(3+n), int64(t+7), 0, Null(), 0, "next-B"),
			row(t+5, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinal(n)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(t+6, "Jump", int64(t+1), int64(t), int64(t+4), Null(), 0, ""),
			row(t+7, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "EXCEPT":
		b := outA + 8
		data = append(data,
			row(b, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(b+1, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+2, "Yield", int64(2+n), int64(b+11), 0, Null(), 0, "next-A"),
			row(b+3, "Goto", 0, int64(b+1), 0, Null(), 0, ""),
			row(b+4, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+5, "Yield", int64(2+n), int64(b+11), 0, Null(), 0, "next-A"),
			row(b+6, "Goto", 0, int64(b+9), 0, Null(), 0, ""),
			row(b+7, "Yield", int64(2+n), int64(b+11), 0, Null(), 0, "next-A"),
			row(b+8, "Yield", int64(3+n), int64(b+1), 0, Null(), 0, "next-B"),
			row(b+9, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinal(n)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(b+10, "Jump", int64(b+4), int64(b+5), int64(b+8), Null(), 0, ""),
			row(b+11, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	}
	data[0] = row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr))
	data = append(data, row(txAddr, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"))
	litAddr := txAddr + 1
	for _, f := range []*armFilter{leftFilter, rightFilter} {
		if f == nil {
			continue
		}
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainCompoundSortedLeft builds the compound shape used when the left column is not a rowid
// alias. Both inputs go through a sorter; the coroutines use cursors 2 and 4, pseudo cursors 3 and
// 5, output registers 8 and 12, and the operator tail starts seven instructions later than the
// rowid-left shape.
func (db *DB) explainCompoundSortedLeft(op string, left *Table, leftCols []int, leftNames []string,
	right *Table, rightCols []int, rightNames []string, leftFilter, rightFilter *armFilter,
	rightDirect, desc bool) ([][]Value, bool) {
	n := len(leftCols)
	leftF, rightF := 0, 0
	if leftFilter != nil {
		leftF = 1
	}
	if rightFilter != nil {
		rightF = 1
	}
	leftPrep := 6 + n + 2*leftF
	leftRecord := 6 + 3*n + 2*leftF
	leftPseudo := leftRecord + 1
	leftOut := 6 + 2*n + 2*leftF
	rightStart := 15 + 2*n + 2*leftF
	rightPrep := 8 + 3*n + 2*(leftF+rightF)
	rightRecord := rightPrep + 2*n
	rightPseudo := rightRecord + 1
	rightOut := rightPrep + n
	outA := 28 + 4*n + 2*(leftF+rightF)
	if rightDirect {
		rightOut = leftPseudo + 3
		outA = rightStart + 9 + n
	}
	outB := outA + 8
	eofA := outB + 8
	eofB := eofA + 4
	compare := outA + 32
	switch op {
	case "INTERSECT":
		compare = outA + 13
	case "EXCEPT":
		compare = outA + 17
	}
	txAddr := compare + 3
	leftWidth := scanWidth(left, leftCols)
	rightWidth := scanWidth(right, rightCols)
	if leftFilter != nil {
		leftWidth = scanWidth(left, append(append([]int{}, leftCols...), leftFilter.col))
	}
	if rightFilter != nil {
		rightWidth = scanWidth(right, append(append([]int{}, rightCols...), rightFilter.col))
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	leftTemp, leftLit := int64(leftPrep-2), int64(leftPrep-1)
	rightTemp, rightLit := int64(rightPrep-2), int64(rightPrep-1)
	if rightDirect {
		rightTemp, rightLit = int64(leftPseudo+1), int64(leftPseudo+2)
	}
	data := [][]Value{
		row(0, "Init", 0, 0, 0, Null(), 0, ""),
		row(1, "Integer", 0, 1, 0, Null(), 0, "r[1]=0"),
		row(2, "InitCoroutine", int64(2+n), int64(rightStart), 3, Null(), 0, "SUBR: next-A"),
		row(3, "SorterOpen", 2, int64(2*n+1), 0, Text(compoundKDir(n, desc)), 0, ""),
		row(4, "OpenRead", 1, int64(left.RootPage), 0, Text(strconv.Itoa(leftWidth)), 0,
			"root="+strconv.Itoa(int(left.RootPage))+" iDb=0; "+left.Name),
		row(5, "Rewind", 1, int64(9+n+2*leftF), 0, Null(), 0, ""),
	}
	if leftFilter != nil {
		leftFilter.tempReg, leftFilter.litReg = leftTemp, leftLit
		nextAddr := int64(8 + n + 2*leftF)
		data = append(data,
			row(6, "Column", 1, int64(leftFilter.col), leftTemp, Null(), 0,
				"r["+strconv.FormatInt(leftTemp, 10)+"]= cursor 1 column "+strconv.Itoa(leftFilter.col)),
			row(7, leftFilter.opcode, leftLit, nextAddr, leftTemp, Text("BINARY-8"), leftFilter.p5,
				"if r["+strconv.FormatInt(leftTemp, 10)+"]"+leftFilter.comment+"r["+strconv.FormatInt(leftLit, 10)+"] goto "+strconv.FormatInt(nextAddr, 10)),
		)
	}
	for i, col := range leftCols {
		reg := int64(leftPrep + i)
		data = append(data, row(6+2*leftF+i, "Column", 1, int64(col), reg, Null(), 0,
			"r["+strconv.Itoa(int(reg))+"]= cursor 1 column "+strconv.Itoa(col)))
	}
	data = append(data,
		row(6+n+2*leftF, "MakeRecord", int64(leftPrep), int64(n), int64(leftRecord), Null(), 0,
			"r["+strconv.Itoa(leftRecord)+"]=mkrec("+compoundRange(leftPrep, n)+")"),
		row(7+n+2*leftF, "SorterInsert", 2, int64(leftRecord), int64(leftPrep), Int(int64(n)), 0,
			"key=r["+strconv.Itoa(leftRecord)+"]"),
		row(8+n+2*leftF, "Next", 1, 6, 0, Null(), 1, ""),
		row(9+n+2*leftF, "OpenPseudo", 3, int64(leftPseudo), int64(2*n+1), Null(), 0,
			strconv.Itoa(2*n+1)+" columns in r["+strconv.Itoa(leftPseudo)+"]"),
		row(10+n+2*leftF, "SorterSort", 2, int64(14+2*n+2*leftF), 0, Null(), 0, ""),
		row(11+n+2*leftF, "SorterData", 2, int64(leftPseudo), 3, Null(), 0,
			"r["+strconv.Itoa(leftPseudo)+"]=data"),
	)
	for i := n - 1; i >= 0; i-- {
		reg := int64(leftOut + i)
		data = append(data, row(12+n+2*leftF+(n-1-i), "Column", 3, int64(i), reg, Null(), 0,
			"r["+strconv.Itoa(int(reg))+"]="+leftNames[i]))
	}
	data = append(data,
		row(12+2*n+2*leftF, "Yield", int64(2+n), 0, 0, Null(), 0, ""),
		row(13+2*n+2*leftF, "SorterNext", 2, int64(11+n+2*leftF), 0, Null(), 0, ""),
		row(14+2*n+2*leftF, "EndCoroutine", int64(2+n), 0, 0, Null(), 0, ""),
	)
	if rightDirect {
		rightFilter.tempReg, rightFilter.litReg = rightTemp, rightLit
		data = append(data,
			row(rightStart, "InitCoroutine", int64(3+n), int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "Noop", 4, int64(2*n+1), 0, Null(), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.RootPage), 0, Text(strconv.Itoa(rightWidth)), 0,
				"root="+strconv.Itoa(int(right.RootPage))+" iDb=0; "+right.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+8+n), 0, Null(), 0, ""),
			row(rightStart+4, "Column", 0, int64(rightFilter.col), rightTemp, Null(), 0,
				"r["+strconv.FormatInt(rightTemp, 10)+"]= cursor 0 column "+strconv.Itoa(rightFilter.col)),
			row(rightStart+5, rightFilter.opcode, rightLit, int64(rightStart+7+n), rightTemp, Text("BINARY-8"), rightFilter.p5,
				"if r["+strconv.FormatInt(rightTemp, 10)+"]"+rightFilter.comment+"r["+strconv.FormatInt(rightLit, 10)+"] goto "+strconv.FormatInt(int64(rightStart+7+n), 10)),
		)
		for i, col := range rightCols {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+6+i, "Column", 0, int64(col), reg, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]= cursor 0 column "+strconv.Itoa(col)))
		}
		data = append(data,
			row(rightStart+6+n, "Yield", int64(3+n), 0, 0, Null(), 0, ""),
			row(rightStart+7+n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+8+n, "EndCoroutine", int64(3+n), 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data,
			row(rightStart, "InitCoroutine", int64(3+n), int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "SorterOpen", 4, int64(2*n+1), 0, Text(compoundKDir(n, desc)), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.RootPage), 0, Text(strconv.Itoa(rightWidth)), 0,
				"root="+strconv.Itoa(int(right.RootPage))+" iDb=0; "+right.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+7+n+2*rightF), 0, Null(), 0, ""),
		)
		if rightFilter != nil {
			rightFilter.tempReg, rightFilter.litReg = rightTemp, rightLit
			nextAddr := int64(rightStart + 6 + n + 2*rightF)
			data = append(data,
				row(rightStart+4, "Column", 0, int64(rightFilter.col), rightTemp, Null(), 0,
					"r["+strconv.FormatInt(rightTemp, 10)+"]= cursor 0 column "+strconv.Itoa(rightFilter.col)),
				row(rightStart+5, rightFilter.opcode, rightLit, nextAddr, rightTemp, Text("BINARY-8"), rightFilter.p5,
					"if r["+strconv.FormatInt(rightTemp, 10)+"]"+rightFilter.comment+"r["+strconv.FormatInt(rightLit, 10)+"] goto "+strconv.FormatInt(nextAddr, 10)),
			)
		}
		for i, col := range rightCols {
			reg := int64(rightPrep + i)
			at := rightStart + 4 + 2*rightF + i
			if col == right.RowidAlias {
				data = append(data, row(at, "Rowid", 0, reg, 0, Null(), 0,
					"r["+strconv.Itoa(int(reg))+"]="+right.Name+".rowid"))
				continue
			}
			data = append(data, row(at, "Column", 0, int64(col), reg, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]= cursor 0 column "+strconv.Itoa(col)))
		}
		data = append(data,
			row(rightStart+4+n+2*rightF, "MakeRecord", int64(rightPrep), int64(n), int64(rightRecord), Null(), 0,
				"r["+strconv.Itoa(rightRecord)+"]=mkrec("+compoundRange(rightPrep, n)+")"),
			row(rightStart+5+n+2*rightF, "SorterInsert", 4, int64(rightRecord), int64(rightPrep), Int(int64(n)), 0,
				"key=r["+strconv.Itoa(rightRecord)+"]"),
			row(rightStart+6+n+2*rightF, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+7+n+2*rightF, "OpenPseudo", 5, int64(rightPseudo), int64(2*n+1), Null(), 0,
				strconv.Itoa(2*n+1)+" columns in r["+strconv.Itoa(rightPseudo)+"]"),
			row(rightStart+8+n+2*rightF, "SorterSort", 4, int64(rightStart+12+2*n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+9+n+2*rightF, "SorterData", 4, int64(rightPseudo), 5, Null(), 0,
				"r["+strconv.Itoa(rightPseudo)+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+10+n+2*rightF+(n-1-i), "Column", 5, int64(i), reg, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]="+rightNames[i]))
		}
		data = append(data,
			row(rightStart+10+2*n+2*rightF, "Yield", int64(3+n), 0, 0, Null(), 0, ""),
			row(rightStart+11+2*n+2*rightF, "SorterNext", 4, int64(rightStart+9+n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+12+2*n+2*rightF, "EndCoroutine", int64(3+n), 0, 0, Null(), 0, ""),
		)
	}
	outComment := func(base int) string {
		if n == 1 {
			return "output=r[" + strconv.Itoa(base) + "]"
		}
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	copyComment := func(dst, src int) string {
		if n == 1 {
			return "r[" + strconv.Itoa(dst) + "]=r[" + strconv.Itoa(src) + "]"
		}
		return "r[" + strconv.Itoa(dst) + ".." + strconv.Itoa(dst+n-1) + "]=r[" +
			strconv.Itoa(src) + ".." + strconv.Itoa(src+n-1) + "]"
	}
	data = append(data,
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "IfNot", 1, int64(outA+4), 0, Null(), 0, ""),
		row(outA+2, "Compare", int64(leftOut), 2, int64(n), Text(compoundK(n)), 0,
			compoundRange(leftOut, n)+" <-> "+compoundRange(2, n)),
		row(outA+3, "Jump", int64(outA+4), int64(outA+7), int64(outA+4), Null(), 0, ""),
		row(outA+4, "Copy", int64(leftOut), 2, int64(n-1), Null(), 0, copyComment(2, leftOut)),
		row(outA+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
		row(outA+6, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+7, "Return", int64(4+n), 0, 0, Null(), 0, ""),
	)
	if op == "UNION" {
		data = append(data,
			row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
			row(outB+1, "IfNot", 1, int64(outB+4), 0, Null(), 0, ""),
			row(outB+2, "Compare", int64(rightOut), 2, int64(n), Text(compoundK(n)), 0,
				compoundRange(rightOut, n)+" <-> "+compoundRange(2, n)),
			row(outB+3, "Jump", int64(outB+4), int64(outB+7), int64(outB+4), Null(), 0, ""),
			row(outB+4, "Copy", int64(rightOut), 2, int64(n-1), Null(), 0, copyComment(2, rightOut)),
			row(outB+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
			row(outB+6, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
			row(outB+7, "Return", int64(5+n), 0, 0, Null(), 0, ""),
		)
	}
	switch op {
	case "UNION":
		data = append(data,
			row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
			row(eofA+1, "Gosub", int64(5+n), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofA+2, "Yield", int64(3+n), int64(compare+2), 0, Null(), 0, "next-B"),
			row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
			row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(eofB+1, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+2, "Yield", int64(2+n), int64(compare+2), 0, Null(), 0, "next-A"),
			row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
			row(eofB+4, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+5, "Yield", int64(2+n), int64(eofA+1), 0, Null(), 0, "next-A"),
			row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+7, "Gosub", int64(5+n), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofB+8, "Yield", int64(3+n), int64(eofB+1), 0, Null(), 0, "next-B"),
			row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+10, "Yield", int64(2+n), int64(eofA+2), 0, Null(), 0, "next-A"),
			row(eofB+11, "Yield", int64(3+n), int64(eofB+1), 0, Null(), 0, "next-B"),
			row(compare, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(compare+1, "Jump", int64(eofB+4), int64(eofB+5), int64(eofB+7), Null(), 0, ""),
			row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "INTERSECT":
		t := outA + 8
		data = append(data,
			row(t, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(t+1, "Yield", int64(2+n), int64(t+7), 0, Null(), 0, "next-A"),
			row(t+2, "Goto", 0, int64(t+5), 0, Null(), 0, ""),
			row(t+3, "Yield", int64(2+n), int64(t+7), 0, Null(), 0, "next-A"),
			row(t+4, "Yield", int64(3+n), int64(t+7), 0, Null(), 0, "next-B"),
			row(t+5, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinal(n)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(t+6, "Jump", int64(t+1), int64(t), int64(t+4), Null(), 0, ""),
			row(t+7, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "EXCEPT":
		b := outA + 8
		data = append(data,
			row(b, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(b+1, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+2, "Yield", int64(2+n), int64(b+11), 0, Null(), 0, "next-A"),
			row(b+3, "Goto", 0, int64(b+1), 0, Null(), 0, ""),
			row(b+4, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+5, "Yield", int64(2+n), int64(b+11), 0, Null(), 0, "next-A"),
			row(b+6, "Goto", 0, int64(b+9), 0, Null(), 0, ""),
			row(b+7, "Yield", int64(2+n), int64(b+11), 0, Null(), 0, "next-A"),
			row(b+8, "Yield", int64(3+n), int64(b+1), 0, Null(), 0, "next-B"),
			row(b+9, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinal(n)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(b+10, "Jump", int64(b+4), int64(b+5), int64(b+8), Null(), 0, ""),
			row(b+11, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	}
	data[0] = row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr))
	data = append(data, row(txAddr, "Transaction", 0, 0, 5, Text("0"), 1, "usesStmtJournal=0"))
	litAddr := txAddr + 1
	for _, f := range []*armFilter{leftFilter, rightFilter} {
		if f == nil {
			continue
		}
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainCompoundMixedDirect builds a compound with one direct multi-column equality arm and
// one sorter arm. The direct arm is the left one when leftDirect is true.
func (db *DB) explainCompoundMixedDirect(op string, left *Table, leftCols []int, leftNames []string,
	leftFilters []*armFilter, leftFilter *armFilter, right *Table, rightCols []int, rightNames []string,
	rightFilters []*armFilter, rightFilter *armFilter, desc, leftDirect bool) ([][]Value, bool) {
	n := len(leftCols)
	leftCor, rightCor := int64(n+2), int64(n+3)
	leftF, rightF := 0, 0
	if leftFilter != nil {
		leftF = 1
	}
	if rightFilter != nil {
		rightF = 1
	}
	outA := 22 + 5*n + 2*(leftF+rightF)
	outB := outA + 8
	eofA := outB + 8
	eofB := eofA + 4
	compare := eofB + 12
	switch op {
	case "INTERSECT":
		compare = outA + 13
	case "EXCEPT":
		compare = outA + 17
	}
	txAddr := compare + 3
	leftPrep, leftOut := 6+n+2*leftF, 6+2*n+2*leftF
	leftRecord, leftPseudo := 6+3*n+2*leftF, 7+3*n+2*leftF
	rightPrep, rightOut := 7+3*n+2*(leftF+rightF), 7+4*n+2*(leftF+rightF)
	rightRecord, rightPseudo := rightPrep+2*n, rightPrep+2*n+1
	rightStart := 15 + 2*n + 2*leftF
	leftTemp, leftLitBase := 6+n, 7+n
	rightTemp := leftPseudo + 1
	litKey := func(f *armFilter) string {
		return f.litOp + "|" + strconv.FormatInt(f.litP1, 10) + "|" + f.litText
	}
	litRegs := map[string]int64{}
	if leftDirect {
		for i, f := range leftFilters {
			litRegs[litKey(f)] = int64(leftLitBase + i)
		}
		if rightFilter != nil {
			if reg, ok := litRegs[litKey(rightFilter)]; ok {
				rightFilter.shared, rightFilter.litReg = true, reg
			} else {
				rightFilter.shared = false
			}
		}
	} else if leftFilter != nil {
		litRegs[litKey(leftFilter)] = int64(leftLitBase)
	}
	rightLocal := make([]bool, len(rightFilters))
	if leftDirect {
		leftOut = 7 + 2*n
		localCount := rightF
		if rightFilter != nil && rightFilter.shared {
			localCount--
		}
		rightPrep = leftOut + n + rightF + localCount
		rightRecord = rightPrep + 2*n
		rightPseudo = rightRecord + 1
		rightOut = rightPrep + n
		rightStart = 9 + 3*n
	} else {
		local := 0
		for i, f := range rightFilters {
			if reg, ok := litRegs[litKey(f)]; ok {
				rightFilters[i].litReg = reg
				rightFilters[i].shared = true
				continue
			}
			rightLocal[i] = true
			rightFilters[i].shared = false
			rightFilters[i].litReg = int64(rightTemp + 1 + local)
			litRegs[litKey(f)] = rightFilters[i].litReg
			local++
		}
		rightOut = rightTemp + 1 + local
	}
	if leftFilter != nil {
		leftFilter.tempReg, leftFilter.litReg = int64(6+n), int64(7+n)
	}
	if rightFilter != nil {
		filterTemp := leftOut + n + rightF - 1
		rightFilter.tempReg = int64(filterTemp)
		if !rightFilter.shared {
			rightFilter.litReg = int64(filterTemp + 1)
		}
	}
	leftWidth := scanWidth(left, leftCols)
	rightWidth := scanWidth(right, rightCols)
	if leftDirect {
		cols := append([]int{}, leftCols...)
		for _, f := range leftFilters {
			cols = append(cols, f.col)
		}
		leftWidth = scanWidth(left, cols)
	} else {
		cols := append([]int{}, rightCols...)
		for _, f := range rightFilters {
			cols = append(cols, f.col)
		}
		rightWidth = scanWidth(right, cols)
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	copyComment := func(dst, src int) string {
		if n == 1 {
			return "r[" + strconv.Itoa(dst) + "]=r[" + strconv.Itoa(src) + "]"
		}
		return "r[" + strconv.Itoa(dst) + ".." + strconv.Itoa(dst+n-1) + "]=r[" +
			strconv.Itoa(src) + ".." + strconv.Itoa(src+n-1) + "]"
	}
	outComment := func(base int) string {
		if n == 1 {
			return "output=r[" + strconv.Itoa(base) + "]"
		}
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Integer", 0, 1, 0, Null(), 0, "r[1]=0"),
	}
	if leftDirect {
		data = append(data,
			row(2, "InitCoroutine", leftCor, int64(rightStart), 3, Null(), 0, "SUBR: next-A"),
			row(3, "Noop", 2, int64(2*n+1), 0, Null(), 0, ""),
			row(4, "OpenRead", 1, int64(left.RootPage), 0, Text(strconv.Itoa(leftWidth)), 0,
				"root="+strconv.Itoa(int(left.RootPage))+" iDb=0; "+left.Name),
			row(5, "Rewind", 1, int64(rightStart-1), 0, Null(), 0, ""),
		)
		for i, f := range leftFilters {
			litReg := int64(leftLitBase + i)
			at := 6 + 2*i
			data = append(data,
				row(at, "Column", 1, int64(f.col), int64(leftTemp), Null(), 0,
					"r["+strconv.Itoa(leftTemp)+"]= cursor 1 column "+strconv.Itoa(f.col)),
				row(at+1, f.opcode, litReg, int64(7+3*n), int64(leftTemp), Text("BINARY-8"), f.p5,
					"if r["+strconv.Itoa(leftTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(7+3*n)),
			)
		}
		for i, c := range leftCols {
			reg := int64(leftOut + i)
			data = append(data, row(6+2*n+i, "Column", 1, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(6+3*n, "Yield", leftCor, 0, 0, Null(), 0, ""),
			row(7+3*n, "Next", 1, 6, 0, Null(), 1, ""),
			row(8+3*n, "EndCoroutine", leftCor, 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data,
			row(2, "InitCoroutine", leftCor, int64(rightStart), 3, Null(), 0, "SUBR: next-A"),
			row(3, "SorterOpen", 2, int64(2*n+1), 0, Text(compoundKDir(n, desc)), 0, ""),
			row(4, "OpenRead", 1, int64(left.RootPage), 0, Text(strconv.Itoa(leftWidth)), 0,
				"root="+strconv.Itoa(int(left.RootPage))+" iDb=0; "+left.Name),
			row(5, "Rewind", 1, int64(9+n+2*leftF), 0, Null(), 0, ""),
		)
		if leftFilter != nil {
			f := leftFilter
			data = append(data,
				row(6, "Column", 1, int64(f.col), f.tempReg, Null(), 0,
					"r["+strconv.FormatInt(f.tempReg, 10)+"]= cursor 1 column "+strconv.Itoa(f.col)),
				row(7, f.opcode, f.litReg, int64(8+n+2*leftF), f.tempReg, Text("BINARY-8"), f.p5,
					"if r["+strconv.FormatInt(f.tempReg, 10)+"]"+f.comment+"r["+strconv.FormatInt(f.litReg, 10)+"] goto "+strconv.Itoa(8+n+2*leftF)),
			)
		}
		for i, c := range leftCols {
			reg := int64(leftPrep + i)
			data = append(data, row(6+2*leftF+i, "Column", 1, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(6+n+2*leftF, "MakeRecord", int64(leftPrep), int64(n), int64(leftRecord), Null(), 0,
				"r["+strconv.Itoa(leftRecord)+"]=mkrec("+compoundRange(leftPrep, n)+")"),
			row(7+n+2*leftF, "SorterInsert", 2, int64(leftRecord), int64(leftPrep), Int(int64(n)), 0,
				"key=r["+strconv.Itoa(leftRecord)+"]"),
			row(8+n+2*leftF, "Next", 1, 6, 0, Null(), 1, ""),
			row(9+n+2*leftF, "OpenPseudo", 3, int64(leftPseudo), int64(2*n+1), Null(), 0,
				strconv.Itoa(2*n+1)+" columns in r["+strconv.Itoa(leftPseudo)+"]"),
			row(10+n+2*leftF, "SorterSort", 2, int64(14+2*n+2*leftF), 0, Null(), 0, ""),
			row(11+n+2*leftF, "SorterData", 2, int64(leftPseudo), 3, Null(), 0,
				"r["+strconv.Itoa(leftPseudo)+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(leftOut + i)
			data = append(data, row(12+n+2*leftF+(n-1-i), "Column", 3, int64(i), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+leftNames[i]))
		}
		data = append(data,
			row(12+2*n+2*leftF, "Yield", leftCor, 0, 0, Null(), 0, ""),
			row(13+2*n+2*leftF, "SorterNext", 2, int64(11+n+2*leftF), 0, Null(), 0, ""),
			row(14+2*n+2*leftF, "EndCoroutine", leftCor, 0, 0, Null(), 0, ""),
		)
	}
	if leftDirect {
		data = append(data,
			row(rightStart, "InitCoroutine", rightCor, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "SorterOpen", 3, int64(2*n+1), 0, Text(compoundKDir(n, desc)), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.RootPage), 0, Text(strconv.Itoa(rightWidth)), 0,
				"root="+strconv.Itoa(int(right.RootPage))+" iDb=0; "+right.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+7+n+2*rightF), 0, Null(), 0, ""),
		)
		if rightFilter != nil {
			f := rightFilter
			data = append(data,
				row(rightStart+4, "Column", 0, int64(f.col), f.tempReg, Null(), 0,
					"r["+strconv.FormatInt(f.tempReg, 10)+"]= cursor 0 column "+strconv.Itoa(f.col)),
				row(rightStart+5, f.opcode, f.litReg, int64(rightStart+6+n+2*rightF), f.tempReg, Text("BINARY-8"), f.p5,
					"if r["+strconv.FormatInt(f.tempReg, 10)+"]"+f.comment+"r["+strconv.FormatInt(f.litReg, 10)+"] goto "+strconv.Itoa(rightStart+6+n+2*rightF)),
			)
		}
		for i, c := range rightCols {
			reg := int64(rightPrep + i)
			data = append(data, row(rightStart+4+2*rightF+i, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(rightStart+4+n+2*rightF, "MakeRecord", int64(rightPrep), int64(n), int64(rightRecord), Null(), 0,
				"r["+strconv.Itoa(rightRecord)+"]=mkrec("+compoundRange(rightPrep, n)+")"),
			row(rightStart+5+n+2*rightF, "SorterInsert", 3, int64(rightRecord), int64(rightPrep), Int(int64(n)), 0,
				"key=r["+strconv.Itoa(rightRecord)+"]"),
			row(rightStart+6+n+2*rightF, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+7+n+2*rightF, "OpenPseudo", 4, int64(rightPseudo), int64(2*n+1), Null(), 0,
				strconv.Itoa(2*n+1)+" columns in r["+strconv.Itoa(rightPseudo)+"]"),
			row(rightStart+8+n+2*rightF, "SorterSort", 3, int64(rightStart+12+2*n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+9+n+2*rightF, "SorterData", 3, int64(rightPseudo), 4, Null(), 0,
				"r["+strconv.Itoa(rightPseudo)+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+10+n+2*rightF+(n-1-i), "Column", 4, int64(i), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+rightNames[i]))
		}
		data = append(data,
			row(rightStart+10+2*n+2*rightF, "Yield", rightCor, 0, 0, Null(), 0, ""),
			row(rightStart+11+2*n+2*rightF, "SorterNext", 3, int64(rightStart+9+n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+12+2*n+2*rightF, "EndCoroutine", rightCor, 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data,
			row(rightStart, "InitCoroutine", rightCor, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "Noop", 4, int64(2*n+1), 0, Null(), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.RootPage), 0, Text(strconv.Itoa(rightWidth)), 0,
				"root="+strconv.Itoa(int(right.RootPage))+" iDb=0; "+right.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+6+3*n), 0, Null(), 0, ""),
		)
		for i, f := range rightFilters {
			litReg := rightFilters[i].litReg
			at := rightStart + 4 + 2*i
			data = append(data,
				row(at, "Column", 0, int64(f.col), int64(rightTemp), Null(), 0,
					"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(f.col)),
				row(at+1, f.opcode, litReg, int64(rightStart+5+3*n), int64(rightTemp), Text("BINARY-8"), f.p5,
					"if r["+strconv.Itoa(rightTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(rightStart+5+3*n)),
			)
		}
		for i, c := range rightCols {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+4+2*n+i, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(rightStart+4+3*n, "Yield", rightCor, 0, 0, Null(), 0, ""),
			row(rightStart+5+3*n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+6+3*n, "EndCoroutine", rightCor, 0, 0, Null(), 0, ""),
		)
	}
	data = append(data,
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "IfNot", 1, int64(outA+4), 0, Null(), 0, ""),
		row(outA+2, "Compare", int64(leftOut), 2, int64(n), Text(compoundK(n)), 0,
			compoundRange(leftOut, n)+" <-> "+compoundRange(2, n)),
		row(outA+3, "Jump", int64(outA+4), int64(outA+7), int64(outA+4), Null(), 0, ""),
		row(outA+4, "Copy", int64(leftOut), 2, int64(n-1), Null(), 0, copyComment(2, leftOut)),
		row(outA+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
		row(outA+6, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+7, "Return", int64(n+4), 0, 0, Null(), 0, ""),
	)
	if op == "UNION" {
		data = append(data,
			row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
			row(outB+1, "IfNot", 1, int64(outB+4), 0, Null(), 0, ""),
			row(outB+2, "Compare", int64(rightOut), 2, int64(n), Text(compoundK(n)), 0,
				compoundRange(rightOut, n)+" <-> "+compoundRange(2, n)),
			row(outB+3, "Jump", int64(outB+4), int64(outB+7), int64(outB+4), Null(), 0, ""),
			row(outB+4, "Copy", int64(rightOut), 2, int64(n-1), Null(), 0, copyComment(2, rightOut)),
			row(outB+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
			row(outB+6, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
			row(outB+7, "Return", int64(n+5), 0, 0, Null(), 0, ""),
		)
	}
	switch op {
	case "UNION":
		data = append(data,
			row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
			row(eofA+1, "Gosub", int64(n+5), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofA+2, "Yield", rightCor, int64(compare+2), 0, Null(), 0, "next-B"),
			row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
			row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(eofB+1, "Gosub", int64(n+4), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+2, "Yield", leftCor, int64(compare+2), 0, Null(), 0, "next-A"),
			row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
			row(eofB+4, "Gosub", int64(n+4), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+5, "Yield", leftCor, int64(eofA+1), 0, Null(), 0, "next-A"),
			row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+7, "Gosub", int64(n+5), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofB+8, "Yield", rightCor, int64(eofB+1), 0, Null(), 0, "next-B"),
			row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+10, "Yield", leftCor, int64(eofA+2), 0, Null(), 0, "next-A"),
			row(eofB+11, "Yield", rightCor, int64(eofB+1), 0, Null(), 0, "next-B"),
			row(compare, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(compare+1, "Jump", int64(eofB+4), int64(eofB+5), int64(eofB+7), Null(), 0, ""),
			row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "INTERSECT":
		t := outA + 8
		data = append(data,
			row(t, "Gosub", int64(n+4), int64(outA+1), 0, Null(), 0, "out-A"),
			row(t+1, "Yield", leftCor, int64(t+7), 0, Null(), 0, "next-A"),
			row(t+2, "Goto", 0, int64(t+5), 0, Null(), 0, ""),
			row(t+3, "Yield", leftCor, int64(t+7), 0, Null(), 0, "next-A"),
			row(t+4, "Yield", rightCor, int64(t+7), 0, Null(), 0, "next-B"),
			row(t+5, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(t+6, "Jump", int64(t+1), int64(t), int64(t+4), Null(), 0, ""),
			row(t+7, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "EXCEPT":
		b := outA + 8
		data = append(data,
			row(b, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(b+1, "Gosub", int64(n+4), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+2, "Yield", leftCor, int64(b+11), 0, Null(), 0, "next-A"),
			row(b+3, "Goto", 0, int64(b+1), 0, Null(), 0, ""),
			row(b+4, "Gosub", int64(n+4), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+5, "Yield", leftCor, int64(b+11), 0, Null(), 0, "next-A"),
			row(b+6, "Goto", 0, int64(b+9), 0, Null(), 0, ""),
			row(b+7, "Yield", leftCor, int64(b+11), 0, Null(), 0, "next-A"),
			row(b+8, "Yield", rightCor, int64(b+1), 0, Null(), 0, "next-B"),
			row(b+9, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(b+10, "Jump", int64(b+4), int64(b+5), int64(b+8), Null(), 0, ""),
			row(b+11, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	}
	data = append(data, row(txAddr, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"))
	litAddr := txAddr + 1
	if !leftDirect && leftFilter != nil {
		f := leftFilter
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	if leftDirect {
		for i, f := range leftFilters {
			litReg := int64(leftLitBase + i)
			data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
				"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
			litAddr++
		}
	} else {
		for i, f := range rightFilters {
			if !rightLocal[i] {
				continue
			}
			litReg := f.litReg
			data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
				"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
			litAddr++
		}
	}
	if leftDirect && rightFilter != nil && !rightFilter.shared {
		f := rightFilter
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainCompoundFilteredMulti builds a compound whose arms carry conjunctions of predicates.
// Both arms sort, and each arm uses one temporary for all of its predicates.
func (db *DB) explainCompoundFilteredMulti(op string, left *Table, leftCols []int, leftNames []string,
	leftFilters []*armFilter, right *Table, rightCols []int, rightNames []string,
	rightFilters []*armFilter, desc bool) ([][]Value, bool) {
	n := len(leftCols)
	leftF, rightF := len(leftFilters), len(rightFilters)
	leftTemp := 6 + n
	leftLitBase := leftTemp + 1
	leftPrep := 6 + n
	if leftF > 0 {
		leftPrep += leftF + 1
	}
	leftRecord, leftPseudo := leftPrep+2*n, leftPrep+2*n+1
	leftOut := leftPrep + n
	rightTemp := leftPseudo + 1
	litKey := func(f *armFilter) string {
		return f.litOp + "|" + strconv.FormatInt(f.litP1, 10) + "|" + f.litText
	}
	litRegs := map[string]int64{}
	for i, f := range leftFilters {
		litRegs[litKey(f)] = int64(leftLitBase + i)
	}
	rightLitRegs := make([]int64, rightF)
	rightLocal := make([]bool, rightF)
	local := 0
	for i, f := range rightFilters {
		if reg, ok := litRegs[litKey(f)]; ok {
			rightLitRegs[i] = reg
			continue
		}
		reg := int64(rightTemp + 1 + local)
		rightLitRegs[i] = reg
		rightLocal[i] = true
		litRegs[litKey(f)] = reg
		local++
	}
	rightPrep := leftPseudo + 1
	if rightF > 0 {
		rightPrep = rightTemp + local + 1
	}
	rightRecord, rightPseudo := rightPrep+2*n, rightPrep+2*n+1
	rightOut := rightPrep + n
	rightStart := 15 + 2*n + 2*leftF
	outA := 28 + 4*n + 2*(leftF+rightF)
	outB := outA + 8
	eofA := outB + 8
	eofB := eofA + 4
	compare := eofB + 12
	switch op {
	case "INTERSECT":
		compare = outA + 13
	case "EXCEPT":
		compare = outA + 17
	}
	txAddr := compare + 3
	leftCor, rightCor := int64(2+n), int64(3+n)
	leftWidth := scanWidth(left, leftCols)
	rightWidth := scanWidth(right, rightCols)
	if leftF > 0 {
		cols := append([]int{}, leftCols...)
		for _, f := range leftFilters {
			cols = append(cols, f.col)
		}
		leftWidth = scanWidth(left, cols)
	}
	if rightF > 0 {
		cols := append([]int{}, rightCols...)
		for _, f := range rightFilters {
			cols = append(cols, f.col)
		}
		rightWidth = scanWidth(right, cols)
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	copyComment := func(dst, src int) string {
		if n == 1 {
			return "r[" + strconv.Itoa(dst) + "]=r[" + strconv.Itoa(src) + "]"
		}
		return "r[" + strconv.Itoa(dst) + ".." + strconv.Itoa(dst+n-1) + "]=r[" +
			strconv.Itoa(src) + ".." + strconv.Itoa(src+n-1) + "]"
	}
	outComment := func(base int) string {
		if n == 1 {
			return "output=r[" + strconv.Itoa(base) + "]"
		}
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Integer", 0, 1, 0, Null(), 0, "r[1]=0"),
		row(2, "InitCoroutine", leftCor, int64(rightStart), 3, Null(), 0, "SUBR: next-A"),
		row(3, "SorterOpen", 2, int64(2*n+1), 0, Text(compoundKDir(n, desc)), 0, ""),
		row(4, "OpenRead", 1, int64(left.RootPage), 0, Text(strconv.Itoa(leftWidth)), 0,
			"root="+strconv.Itoa(int(left.RootPage))+" iDb=0; "+left.Name),
		row(5, "Rewind", 1, int64(9+n+2*leftF), 0, Null(), 0, ""),
	}
	for i, f := range leftFilters {
		litReg := int64(leftLitBase + i)
		f.tempReg, f.litReg = int64(leftTemp), litReg
		at := 6 + 2*i
		data = append(data,
			row(at, "Column", 1, int64(f.col), int64(leftTemp), Null(), 0,
				"r["+strconv.Itoa(leftTemp)+"]= cursor 1 column "+strconv.Itoa(f.col)),
			row(at+1, f.opcode, litReg, int64(8+n+2*leftF), int64(leftTemp), Text("BINARY-8"), f.p5,
				"if r["+strconv.Itoa(leftTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(8+n+2*leftF)),
		)
	}
	for i, c := range leftCols {
		reg := int64(leftPrep + i)
		data = append(data, row(6+2*leftF+i, "Column", 1, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(6+n+2*leftF, "MakeRecord", int64(leftPrep), int64(n), int64(leftRecord), Null(), 0,
			"r["+strconv.Itoa(leftRecord)+"]=mkrec("+compoundRange(leftPrep, n)+")"),
		row(7+n+2*leftF, "SorterInsert", 2, int64(leftRecord), int64(leftPrep), Int(int64(n)), 0,
			"key=r["+strconv.Itoa(leftRecord)+"]"),
		row(8+n+2*leftF, "Next", 1, 6, 0, Null(), 1, ""),
		row(9+n+2*leftF, "OpenPseudo", 3, int64(leftPseudo), int64(2*n+1), Null(), 0,
			strconv.Itoa(2*n+1)+" columns in r["+strconv.Itoa(leftPseudo)+"]"),
		row(10+n+2*leftF, "SorterSort", 2, int64(14+2*n+2*leftF), 0, Null(), 0, ""),
		row(11+n+2*leftF, "SorterData", 2, int64(leftPseudo), 3, Null(), 0,
			"r["+strconv.Itoa(leftPseudo)+"]=data"),
	)
	for i := n - 1; i >= 0; i-- {
		reg := int64(leftOut + i)
		data = append(data, row(12+n+2*leftF+(n-1-i), "Column", 3, int64(i), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+leftNames[i]))
	}
	data = append(data,
		row(12+2*n+2*leftF, "Yield", leftCor, 0, 0, Null(), 0, ""),
		row(13+2*n+2*leftF, "SorterNext", 2, int64(11+n+2*leftF), 0, Null(), 0, ""),
		row(14+2*n+2*leftF, "EndCoroutine", leftCor, 0, 0, Null(), 0, ""),
		row(rightStart, "InitCoroutine", rightCor, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
		row(rightStart+1, "SorterOpen", 4, int64(2*n+1), 0, Text(compoundKDir(n, desc)), 0, ""),
		row(rightStart+2, "OpenRead", 0, int64(right.RootPage), 0, Text(strconv.Itoa(rightWidth)), 0,
			"root="+strconv.Itoa(int(right.RootPage))+" iDb=0; "+right.Name),
		row(rightStart+3, "Rewind", 0, int64(rightStart+7+n+2*rightF), 0, Null(), 0, ""),
	)
	for i, f := range rightFilters {
		litReg := rightLitRegs[i]
		f.tempReg, f.litReg = int64(rightTemp), litReg
		at := rightStart + 4 + 2*i
		data = append(data,
			row(at, "Column", 0, int64(f.col), int64(rightTemp), Null(), 0,
				"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(f.col)),
			row(at+1, f.opcode, litReg, int64(rightStart+6+n+2*rightF), int64(rightTemp), Text("BINARY-8"), f.p5,
				"if r["+strconv.Itoa(rightTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(rightStart+6+n+2*rightF)),
		)
	}
	for i, c := range rightCols {
		reg := int64(rightPrep + i)
		data = append(data, row(rightStart+4+2*rightF+i, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(rightStart+4+n+2*rightF, "MakeRecord", int64(rightPrep), int64(n), int64(rightRecord), Null(), 0,
			"r["+strconv.Itoa(rightRecord)+"]=mkrec("+compoundRange(rightPrep, n)+")"),
		row(rightStart+5+n+2*rightF, "SorterInsert", 4, int64(rightRecord), int64(rightPrep), Int(int64(n)), 0,
			"key=r["+strconv.Itoa(rightRecord)+"]"),
		row(rightStart+6+n+2*rightF, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
		row(rightStart+7+n+2*rightF, "OpenPseudo", 5, int64(rightPseudo), int64(2*n+1), Null(), 0,
			strconv.Itoa(2*n+1)+" columns in r["+strconv.Itoa(rightPseudo)+"]"),
		row(rightStart+8+n+2*rightF, "SorterSort", 4, int64(rightStart+12+2*n+2*rightF), 0, Null(), 0, ""),
		row(rightStart+9+n+2*rightF, "SorterData", 4, int64(rightPseudo), 5, Null(), 0,
			"r["+strconv.Itoa(rightPseudo)+"]=data"),
	)
	for i := n - 1; i >= 0; i-- {
		reg := int64(rightOut + i)
		data = append(data, row(rightStart+10+n+2*rightF+(n-1-i), "Column", 5, int64(i), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+rightNames[i]))
	}
	data = append(data,
		row(rightStart+10+2*n+2*rightF, "Yield", rightCor, 0, 0, Null(), 0, ""),
		row(rightStart+11+2*n+2*rightF, "SorterNext", 4, int64(rightStart+9+n+2*rightF), 0, Null(), 0, ""),
		row(rightStart+12+2*n+2*rightF, "EndCoroutine", rightCor, 0, 0, Null(), 0, ""),
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "IfNot", 1, int64(outA+4), 0, Null(), 0, ""),
		row(outA+2, "Compare", int64(leftOut), 2, int64(n), Text(compoundK(n)), 0,
			compoundRange(leftOut, n)+" <-> "+compoundRange(2, n)),
		row(outA+3, "Jump", int64(outA+4), int64(outA+7), int64(outA+4), Null(), 0, ""),
		row(outA+4, "Copy", int64(leftOut), 2, int64(n-1), Null(), 0, copyComment(2, leftOut)),
		row(outA+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
		row(outA+6, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+7, "Return", int64(4+n), 0, 0, Null(), 0, ""),
	)
	if op == "UNION" {
		data = append(data,
			row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
			row(outB+1, "IfNot", 1, int64(outB+4), 0, Null(), 0, ""),
			row(outB+2, "Compare", int64(rightOut), 2, int64(n), Text(compoundK(n)), 0,
				compoundRange(rightOut, n)+" <-> "+compoundRange(2, n)),
			row(outB+3, "Jump", int64(outB+4), int64(outB+7), int64(outB+4), Null(), 0, ""),
			row(outB+4, "Copy", int64(rightOut), 2, int64(n-1), Null(), 0, copyComment(2, rightOut)),
			row(outB+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
			row(outB+6, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
			row(outB+7, "Return", int64(5+n), 0, 0, Null(), 0, ""),
		)
	}
	switch op {
	case "UNION":
		data = append(data,
			row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
			row(eofA+1, "Gosub", int64(5+n), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofA+2, "Yield", rightCor, int64(compare+2), 0, Null(), 0, "next-B"),
			row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
			row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(eofB+1, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+2, "Yield", leftCor, int64(compare+2), 0, Null(), 0, "next-A"),
			row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
			row(eofB+4, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+5, "Yield", leftCor, int64(eofA+1), 0, Null(), 0, "next-A"),
			row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+7, "Gosub", int64(5+n), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofB+8, "Yield", rightCor, int64(eofB+1), 0, Null(), 0, "next-B"),
			row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+10, "Yield", leftCor, int64(eofA+2), 0, Null(), 0, "next-A"),
			row(eofB+11, "Yield", rightCor, int64(eofB+1), 0, Null(), 0, "next-B"),
			row(compare, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(compare+1, "Jump", int64(eofB+4), int64(eofB+5), int64(eofB+7), Null(), 0, ""),
			row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "INTERSECT":
		t := outA + 8
		data = append(data,
			row(t, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(t+1, "Yield", leftCor, int64(t+7), 0, Null(), 0, "next-A"),
			row(t+2, "Goto", 0, int64(t+5), 0, Null(), 0, ""),
			row(t+3, "Yield", leftCor, int64(t+7), 0, Null(), 0, "next-A"),
			row(t+4, "Yield", rightCor, int64(t+7), 0, Null(), 0, "next-B"),
			row(t+5, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(t+6, "Jump", int64(t+1), int64(t), int64(t+4), Null(), 0, ""),
			row(t+7, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "EXCEPT":
		b := outA + 8
		data = append(data,
			row(b, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(b+1, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+2, "Yield", leftCor, int64(b+11), 0, Null(), 0, "next-A"),
			row(b+3, "Goto", 0, int64(b+1), 0, Null(), 0, ""),
			row(b+4, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+5, "Yield", leftCor, int64(b+11), 0, Null(), 0, "next-A"),
			row(b+6, "Goto", 0, int64(b+9), 0, Null(), 0, ""),
			row(b+7, "Yield", leftCor, int64(b+11), 0, Null(), 0, "next-A"),
			row(b+8, "Yield", rightCor, int64(b+1), 0, Null(), 0, "next-B"),
			row(b+9, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(b+10, "Jump", int64(b+4), int64(b+5), int64(b+8), Null(), 0, ""),
			row(b+11, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	}
	data = append(data, row(txAddr, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"))
	litAddr := txAddr + 1
	for _, f := range leftFilters {
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	for i, f := range rightFilters {
		if !rightLocal[i] {
			continue
		}
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainCompoundDirectMulti builds a UNION/INTERSECT/EXCEPT whose two arms pin every output
// column with an equality. Both arms scan directly, and the operator tail merges the streams.
func (db *DB) explainCompoundDirectMulti(op string, left *Table, leftCols []int, leftNames []string,
	leftFilters []*armFilter, right *Table, rightCols []int, rightNames []string,
	rightFilters []*armFilter, desc bool) ([][]Value, bool) {
	n := len(leftCols)
	leftTemp, leftLitBase := 6+n, 7+n
	leftOut := 7 + 2*n
	rightTemp := leftOut + n
	litKey := func(f *armFilter) string {
		return f.litOp + "|" + strconv.FormatInt(f.litP1, 10) + "|" + f.litText
	}
	litRegs := map[string]int64{}
	for i, f := range leftFilters {
		litRegs[litKey(f)] = int64(leftLitBase + i)
	}
	rightLitRegs := make([]int64, n)
	rightLocal := make([]bool, n)
	local := 0
	for i, f := range rightFilters {
		if reg, ok := litRegs[litKey(f)]; ok {
			rightLitRegs[i] = reg
			continue
		}
		reg := int64(rightTemp + 1 + local)
		rightLitRegs[i] = reg
		rightLocal[i] = true
		litRegs[litKey(f)] = reg
		local++
	}
	rightOut := rightTemp + 1 + local
	leftCor, rightCor := int64(n+2), int64(n+3)
	rightStart := 9 + 3*n
	outA := 16 + 6*n
	outB := outA + 8
	eofA := outB + 8
	eofB := eofA + 4
	compare := eofB + 12
	switch op {
	case "INTERSECT":
		compare = outA + 13
	case "EXCEPT":
		compare = outA + 17
	}
	txAddr := compare + 3
	leftWidth := scanWidth(left, append(append([]int{}, leftCols...), func() []int {
		var cols []int
		for _, f := range leftFilters {
			cols = append(cols, f.col)
		}
		return cols
	}()...))
	rightWidth := scanWidth(right, append(append([]int{}, rightCols...), func() []int {
		var cols []int
		for _, f := range rightFilters {
			cols = append(cols, f.col)
		}
		return cols
	}()...))
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	copyComment := func(dst, src int) string {
		if n == 1 {
			return "r[" + strconv.Itoa(dst) + "]=r[" + strconv.Itoa(src) + "]"
		}
		return "r[" + strconv.Itoa(dst) + ".." + strconv.Itoa(dst+n-1) + "]=r[" +
			strconv.Itoa(src) + ".." + strconv.Itoa(src+n-1) + "]"
	}
	outComment := func(base int) string {
		if n == 1 {
			return "output=r[" + strconv.Itoa(base) + "]"
		}
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "Integer", 0, 1, 0, Null(), 0, "r[1]=0"),
		row(2, "InitCoroutine", leftCor, int64(rightStart), 3, Null(), 0, "SUBR: next-A"),
		row(3, "Noop", 2, int64(2*n+1), 0, Null(), 0, ""),
		row(4, "OpenRead", 1, int64(left.RootPage), 0, Text(strconv.Itoa(leftWidth)), 0,
			"root="+strconv.Itoa(int(left.RootPage))+" iDb=0; "+left.Name),
		row(5, "Rewind", 1, int64(rightStart-1), 0, Null(), 0, ""),
	}
	for i, f := range leftFilters {
		litReg := int64(leftLitBase + i)
		at := 6 + 2*i
		data = append(data,
			row(at, "Column", 1, int64(f.col), int64(leftTemp), Null(), 0,
				"r["+strconv.Itoa(leftTemp)+"]= cursor 1 column "+strconv.Itoa(f.col)),
			row(at+1, f.opcode, litReg, int64(7+3*n), int64(leftTemp), Text("BINARY-8"), f.p5,
				"if r["+strconv.Itoa(leftTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(7+3*n)),
		)
	}
	for i, c := range leftCols {
		reg := int64(leftOut + i)
		data = append(data, row(6+2*n+i, "Column", 1, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(6+3*n, "Yield", leftCor, 0, 0, Null(), 0, ""),
		row(7+3*n, "Next", 1, 6, 0, Null(), 1, ""),
		row(8+3*n, "EndCoroutine", leftCor, 0, 0, Null(), 0, ""),
		row(rightStart, "InitCoroutine", rightCor, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
		row(rightStart+1, "Noop", 3, int64(2*n+1), 0, Null(), 0, ""),
		row(rightStart+2, "OpenRead", 0, int64(right.RootPage), 0, Text(strconv.Itoa(rightWidth)), 0,
			"root="+strconv.Itoa(int(right.RootPage))+" iDb=0; "+right.Name),
		row(rightStart+3, "Rewind", 0, int64(rightStart+6+3*n), 0, Null(), 0, ""),
	)
	for i, f := range rightFilters {
		litReg := rightLitRegs[i]
		at := rightStart + 4 + 2*i
		data = append(data,
			row(at, "Column", 0, int64(f.col), int64(rightTemp), Null(), 0,
				"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(f.col)),
			row(at+1, f.opcode, litReg, int64(rightStart+5+3*n), int64(rightTemp), Text("BINARY-8"), f.p5,
				"if r["+strconv.Itoa(rightTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(rightStart+5+3*n)),
		)
	}
	for i, c := range rightCols {
		reg := int64(rightOut + i)
		data = append(data, row(rightStart+4+2*n+i, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(rightStart+4+3*n, "Yield", rightCor, 0, 0, Null(), 0, ""),
		row(rightStart+5+3*n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
		row(rightStart+6+3*n, "EndCoroutine", rightCor, 0, 0, Null(), 0, ""),
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "IfNot", 1, int64(outA+4), 0, Null(), 0, ""),
		row(outA+2, "Compare", int64(leftOut), 2, int64(n), Text(compoundK(n)), 0,
			compoundRange(leftOut, n)+" <-> "+compoundRange(2, n)),
		row(outA+3, "Jump", int64(outA+4), int64(outA+7), int64(outA+4), Null(), 0, ""),
		row(outA+4, "Copy", int64(leftOut), 2, int64(n-1), Null(), 0, copyComment(2, leftOut)),
		row(outA+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
		row(outA+6, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+7, "Return", int64(n+4), 0, 0, Null(), 0, ""),
	)
	if op == "UNION" {
		data = append(data,
			row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
			row(outB+1, "IfNot", 1, int64(outB+4), 0, Null(), 0, ""),
			row(outB+2, "Compare", int64(rightOut), 2, int64(n), Text(compoundK(n)), 0,
				compoundRange(rightOut, n)+" <-> "+compoundRange(2, n)),
			row(outB+3, "Jump", int64(outB+4), int64(outB+7), int64(outB+4), Null(), 0, ""),
			row(outB+4, "Copy", int64(rightOut), 2, int64(n-1), Null(), 0, copyComment(2, rightOut)),
			row(outB+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
			row(outB+6, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
			row(outB+7, "Return", int64(n+5), 0, 0, Null(), 0, ""),
		)
	}
	switch op {
	case "UNION":
		data = append(data,
			row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
			row(eofA+1, "Gosub", int64(n+5), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofA+2, "Yield", rightCor, int64(compare+2), 0, Null(), 0, "next-B"),
			row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
			row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(eofB+1, "Gosub", int64(n+4), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+2, "Yield", leftCor, int64(compare+2), 0, Null(), 0, "next-A"),
			row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
			row(eofB+4, "Gosub", int64(n+4), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+5, "Yield", leftCor, int64(eofA+1), 0, Null(), 0, "next-A"),
			row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+7, "Gosub", int64(n+5), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofB+8, "Yield", rightCor, int64(eofB+1), 0, Null(), 0, "next-B"),
			row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+10, "Yield", leftCor, int64(eofA+2), 0, Null(), 0, "next-A"),
			row(eofB+11, "Yield", rightCor, int64(eofB+1), 0, Null(), 0, "next-B"),
			row(compare, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(compare+1, "Jump", int64(eofB+4), int64(eofB+5), int64(eofB+7), Null(), 0, ""),
			row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "INTERSECT":
		t := outA + 8
		data = append(data,
			row(t, "Gosub", int64(n+4), int64(outA+1), 0, Null(), 0, "out-A"),
			row(t+1, "Yield", leftCor, int64(t+7), 0, Null(), 0, "next-A"),
			row(t+2, "Goto", 0, int64(t+5), 0, Null(), 0, ""),
			row(t+3, "Yield", leftCor, int64(t+7), 0, Null(), 0, "next-A"),
			row(t+4, "Yield", rightCor, int64(t+7), 0, Null(), 0, "next-B"),
			row(t+5, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(t+6, "Jump", int64(t+1), int64(t), int64(t+4), Null(), 0, ""),
			row(t+7, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "EXCEPT":
		b := outA + 8
		data = append(data,
			row(b, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(b+1, "Gosub", int64(n+4), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+2, "Yield", leftCor, int64(b+11), 0, Null(), 0, "next-A"),
			row(b+3, "Goto", 0, int64(b+1), 0, Null(), 0, ""),
			row(b+4, "Gosub", int64(n+4), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+5, "Yield", leftCor, int64(b+11), 0, Null(), 0, "next-A"),
			row(b+6, "Goto", 0, int64(b+9), 0, Null(), 0, ""),
			row(b+7, "Yield", leftCor, int64(b+11), 0, Null(), 0, "next-A"),
			row(b+8, "Yield", rightCor, int64(b+1), 0, Null(), 0, "next-B"),
			row(b+9, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(b+10, "Jump", int64(b+4), int64(b+5), int64(b+8), Null(), 0, ""),
			row(b+11, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	}
	data = append(data, row(txAddr, "Transaction", 0, 0, 6, Text("0"), 1, "usesStmtJournal=0"))
	litAddr := txAddr + 1
	for i, f := range leftFilters {
		litReg := int64(leftLitBase + i)
		data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
		litAddr++
	}
	for i, f := range rightFilters {
		if !rightLocal[i] {
			continue
		}
		litReg := rightLitRegs[i]
		data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// explainCompoundScans builds the instruction list of a two-way UNION, INTERSECT or EXCEPT
// between a rowid column and a non-rowid column. The library uses two coroutines: the left one
// yields rowids, the right one sorts its column and yields values, and the operator's tail merges
// the two streams. The shape is fixed for a single output column; anything else falls back.
func (db *DB) explainCompoundScans(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	upper := strings.ToUpper(s)
	op := ""
	sep := ""
	for _, cand := range []struct{ word, name string }{
		{" UNION ", "UNION"}, {" INTERSECT ", "INTERSECT"}, {" EXCEPT ", "EXCEPT"},
	} {
		if strings.Contains(upper, cand.word) {
			op, sep = cand.name, cand.word
			break
		}
	}
	if op == "" || strings.Contains(upper, " UNION ALL ") {
		return nil, false
	}
	at := strings.Index(upper, sep)
	if at < 0 {
		return nil, false
	}
	order := ""
	if oi := indexFold(s, " ORDER BY "); oi >= 0 {
		order = strings.TrimSpace(s[oi+len(" ORDER BY "):])
		s = strings.TrimSpace(s[:oi])
		upper = strings.ToUpper(s)
		if strings.Contains(upper, " ORDER BY ") {
			return nil, false
		}
	}
	parts := []string{s[:at], s[at+len(sep):]}
	parseArm := func(raw string) (*Table, []int, []string, *armFilter, []*armFilter, bool) {
		raw = strings.TrimSpace(raw)
		if !hasWordAt(raw, 0, "SELECT") {
			return nil, nil, nil, nil, nil, false
		}
		rest := strings.TrimSpace(raw[len("SELECT"):])
		fi := strings.Index(strings.ToUpper(rest), " FROM ")
		if fi < 0 {
			return nil, nil, nil, nil, nil, false
		}
		colPart := strings.TrimSpace(rest[:fi])
		tblPart := strings.TrimSpace(rest[fi+len(" FROM "):])
		var where string
		if wi := indexFold(tblPart, " WHERE "); wi >= 0 {
			where = strings.TrimSpace(tblPart[wi+len(" WHERE "):])
			tblPart = strings.TrimSpace(tblPart[:wi])
		}
		if colPart == "" || tblPart == "" || strings.ContainsAny(colPart, "()+") || strings.ContainsAny(tblPart, " \t,()") {
			return nil, nil, nil, nil, nil, false
		}
		tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
		if err != nil || tab == nil || tab.Virtual {
			return nil, nil, nil, nil, nil, false
		}
		var cols []int
		var names []string
		for _, name := range strings.Split(colPart, ",") {
			name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
			if name == "" {
				return nil, nil, nil, nil, nil, false
			}
			col := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(name) {
					col = i
					break
				}
			}
			if col < 0 {
				if tab.RowidAlias >= 0 && (foldName(name) == "rowid" || foldName(name) == "_rowid_" || foldName(name) == "oid") {
					col = tab.RowidAlias
					name = tab.Columns[col].Name
				} else {
					return nil, nil, nil, nil, nil, false
				}
			}
			cols = append(cols, col)
			names = append(names, name)
		}
		var filter *armFilter
		var filters []*armFilter
		if where != "" {
			parts := splitAND(where)
			if len(parts) > 1 {
				for _, part := range parts {
					f, ok := parseArmFilter(part, tab)
					if !ok {
						return nil, nil, nil, nil, nil, false
					}
					filters = append(filters, f)
				}
			} else {
				var ok bool
				filter, ok = parseArmFilter(where, tab)
				if !ok {
					return nil, nil, nil, nil, nil, false
				}
			}
		}
		return tab, cols, names, filter, filters, true
	}
	left, leftCols, leftNames, leftFilter, leftFilters, ok := parseArm(parts[0])
	if !ok {
		return nil, false
	}
	right, rightCols, rightNames, rightFilter, rightFilters, ok := parseArm(parts[1])
	if !ok || len(leftCols) != len(rightCols) {
		return nil, false
	}
	orderDesc := false
	if order != "" {
		// A compound already produces its rows in key order. ORDER BY on the first output
		// column only changes the direction of the sorter keys.
		if strings.HasSuffix(strings.ToUpper(order), " DESC") {
			orderDesc = true
			order = strings.TrimSpace(order[:len(order)-len(" DESC")])
		}
		order = strings.TrimSpace(order)
		if strings.HasSuffix(strings.ToUpper(order), " ASC") {
			order = strings.TrimSpace(order[:len(order)-len(" ASC")])
		}
		if strings.ContainsAny(order, " \t,") {
			return nil, false
		}
		order = strings.Trim(order, `"`+"`"+`[]`)
		if order != "1" && !strings.EqualFold(order, leftNames[0]) {
			return nil, false
		}
	}
	if len(leftFilters) > 0 || len(rightFilters) > 0 {
		direct := func(cols []int, filters []*armFilter) bool {
			if len(cols) < 2 || len(filters) != len(cols) {
				return false
			}
			for i := range cols {
				if filters[i].opcode != "Ne" || filters[i].col != cols[i] {
					return false
				}
			}
			return true
		}
		leftDirect := direct(leftCols, leftFilters)
		rightDirect := direct(rightCols, rightFilters)
		if leftDirect && rightDirect {
			return db.explainCompoundDirectMulti(op, left, leftCols, leftNames, leftFilters,
				right, rightCols, rightNames, rightFilters, orderDesc)
		}
		if leftDirect && len(rightFilters) == 0 {
			if rightFilter != nil && rightFilter.opcode == "Ne" && rightFilter.col == rightCols[0] {
				return nil, false
			}
			return db.explainCompoundMixedDirect(op, left, leftCols, leftNames, leftFilters, nil,
				right, rightCols, rightNames, nil, rightFilter, orderDesc, true)
		}
		if rightDirect && len(leftFilters) == 0 {
			if leftFilter != nil && leftFilter.opcode == "Ne" && leftFilter.col == leftCols[0] {
				return nil, false
			}
			return db.explainCompoundMixedDirect(op, left, leftCols, leftNames, nil, leftFilter,
				right, rightCols, rightNames, rightFilters, nil, orderDesc, false)
		}
		lf, rf := leftFilters, rightFilters
		if len(lf) == 0 && leftFilter != nil {
			lf = []*armFilter{leftFilter}
		}
		if len(rf) == 0 && rightFilter != nil {
			rf = []*armFilter{rightFilter}
		}
		for _, c := range leftCols {
			if c == left.RowidAlias {
				return nil, false
			}
		}
		for _, c := range rightCols {
			if c == right.RowidAlias {
				return nil, false
			}
		}
		return db.explainCompoundFilteredMulti(op, left, leftCols, leftNames, lf,
			right, rightCols, rightNames, rf, orderDesc)
	}
	if indexes, err := db.Indexes(); err == nil {
		for _, ix := range indexes {
			if foldName(ix.TblName) == foldName(left.Name) || foldName(ix.TblName) == foldName(right.Name) {
				return nil, false
			}
		}
	}
	if rightCols[0] == right.RowidAlias {
		return db.explainCompoundRightRowid(op, left, leftCols, leftNames, right,
			rightCols, rightNames, leftCols[0] == left.RowidAlias, leftFilter, rightFilter, orderDesc)
	}
	// The rowid-left shape supports any number of columns; the sorted-left shape is covered for
	// one column.
	rightDirect := rightFilter != nil && rightFilter.opcode == "Ne" &&
		len(rightCols) == 1 && rightFilter.col == rightCols[0]
	leftDirect := leftCols[0] == left.RowidAlias ||
		(len(leftCols) == 1 && leftFilter != nil && leftFilter.opcode == "Ne" && leftFilter.col == leftCols[0])
	if leftDirect {
		for _, c := range rightCols {
			if c == right.RowidAlias {
				return nil, false
			}
		}
		return db.explainCompoundRowidLeft(op, left, leftCols, leftNames, right, rightCols, rightNames,
			leftFilter, rightFilter, rightDirect, orderDesc)
	}
	for _, c := range rightCols {
		if c == right.RowidAlias {
			return nil, false
		}
	}
	return db.explainCompoundSortedLeft(op, left, leftCols, leftNames, right, rightCols, rightNames,
		leftFilter, rightFilter, rightDirect, orderDesc)
}

// compoundK renders the sorter's key description: k(n,B,B) for n key columns.
func compoundK(n int) string {
	return "k(" + strconv.Itoa(n) + "," + strings.TrimSuffix(strings.Repeat("B,", n), ",") + ")"
}

// compoundKFinal renders the merge comparison description, which has one more key column than
// the sorter: k(n+1,B,B,).
func compoundKFinal(n int) string {
	return "k(" + strconv.Itoa(n+1) + "," + strings.Repeat("B,", n) + ")"
}

// compoundKDir renders a sorter key whose first column may be descending.
func compoundKDir(n int, desc bool) string {
	if !desc {
		return compoundK(n)
	}
	return "k(" + strconv.Itoa(n) + ",-B" + strings.Repeat(",B", n-1) + ")"
}

// compoundKFinalDir renders the merge comparison description for a descending first output.
func compoundKFinalDir(n int, desc bool) string {
	if !desc {
		return compoundKFinal(n)
	}
	return "k(" + strconv.Itoa(n+1) + ",-B," + strings.Repeat("B,", n-1) + ")"
}

func compoundRange(base, n int) string {
	if n == 1 {
		return "r[" + strconv.Itoa(base) + "]"
	}
	return "r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
}

// explainCompoundRowidLeft builds the compound shape for a rowid left column and any number of
// additional columns. The left coroutine yields the rowid and the other columns; the right
// coroutine sorts its columns. Register bases and addresses follow the column count.
func (db *DB) explainCompoundRowidLeft(op string, left *Table, leftCols []int, leftNames []string,
	right *Table, rightCols []int, rightNames []string, leftFilter, rightFilter *armFilter,
	rightDirect, desc bool) ([][]Value, bool) {
	n := len(leftCols)
	leftF, rightF := 0, 0
	if leftFilter != nil {
		leftF = 1
	}
	if rightFilter != nil {
		rightF = 1
	}
	leftOut := 6 + n + 2*leftF
	rightPrep := 6 + 2*n + 2*(leftF+rightF)
	rightRecord := rightPrep + 2*n
	rightPseudo := rightRecord + 1
	rightOut := rightPrep + n
	rightStart := 9 + n + 2*leftF
	outA := 22 + 3*n + 2*(leftF+rightF)
	if rightDirect {
		rightOut = leftOut + 3
		outA = rightStart + 9 + n
	}
	outB := outA + 8
	leftWidth := scanWidth(left, leftCols)
	rightWidth := scanWidth(right, rightCols)
	if leftFilter != nil {
		leftWidth = scanWidth(left, append(append([]int{}, leftCols...), leftFilter.col))
	}
	if rightFilter != nil {
		rightWidth = scanWidth(right, append(append([]int{}, rightCols...), rightFilter.col))
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	var compare int
	switch op {
	case "UNION":
		eofA := outB + 8
		eofB := eofA + 4
		compare = eofB + 12
	case "INTERSECT":
		compare = outA + 13
	case "EXCEPT":
		compare = outA + 17
	}
	leftTemp, leftLit := int64(6+n), int64(6+n+1)
	rightTemp, rightLit := int64(rightPrep-2), int64(rightPrep-1)
	leftScan, leftNext := "Rewind", "Next"
	if desc {
		leftScan, leftNext = "Last", "Prev"
	}
	if rightDirect {
		rightTemp, rightLit = int64(leftOut+1), int64(leftOut+2)
	}
	data := [][]Value{
		row(0, "Init", 0, 0, 0, Null(), 0, ""),
		row(1, "Integer", 0, 1, 0, Null(), 0, "r[1]=0"),
		row(2, "InitCoroutine", int64(2+n), int64(rightStart), 3, Null(), 0, "SUBR: next-A"),
		row(3, "Noop", 2, int64(2*n+1), 0, Null(), 0, ""),
		row(4, "OpenRead", 1, int64(left.RootPage), 0, Text(strconv.Itoa(leftWidth)), 0,
			"root="+strconv.Itoa(int(left.RootPage))+" iDb=0; "+left.Name),
		row(5, leftScan, 1, int64(8+n+2*leftF), 0, Null(), 0, ""),
	}
	if leftFilter != nil {
		leftFilter.tempReg, leftFilter.litReg = leftTemp, leftLit
		nextAddr := int64(7 + n + 2*leftF)
		data = append(data,
			row(6, "Column", 1, int64(leftFilter.col), leftTemp, Null(), 0,
				"r["+strconv.FormatInt(leftTemp, 10)+"]= cursor 1 column "+strconv.Itoa(leftFilter.col)),
			row(7, leftFilter.opcode, leftLit, nextAddr, leftTemp, Text("BINARY-8"), leftFilter.p5,
				"if r["+strconv.FormatInt(leftTemp, 10)+"]"+leftFilter.comment+"r["+strconv.FormatInt(leftLit, 10)+"] goto "+strconv.FormatInt(nextAddr, 10)),
		)
	}
	for i, col := range leftCols {
		reg := int64(leftOut + i)
		at := 6 + 2*leftF + i
		if col == left.RowidAlias {
			data = append(data, row(at, "Rowid", 1, reg, 0, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]="+left.Name+".rowid"))
			continue
		}
		data = append(data, row(at, "Column", 1, int64(col), reg, Null(), 0,
			"r["+strconv.Itoa(int(reg))+"]= cursor 1 column "+strconv.Itoa(col)))
	}
	data = append(data,
		row(6+n+2*leftF, "Yield", int64(2+n), 0, 0, Null(), 0, ""),
		row(7+n+2*leftF, leftNext, 1, 6, 0, Null(), 1, ""),
		row(8+n+2*leftF, "EndCoroutine", int64(2+n), 0, 0, Null(), 0, ""),
	)
	if rightDirect {
		rightFilter.tempReg, rightFilter.litReg = rightTemp, rightLit
		data = append(data,
			row(rightStart, "InitCoroutine", int64(3+n), int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "Noop", 3, int64(2*n+1), 0, Null(), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.RootPage), 0, Text(strconv.Itoa(rightWidth)), 0,
				"root="+strconv.Itoa(int(right.RootPage))+" iDb=0; "+right.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+8+n), 0, Null(), 0, ""),
			row(rightStart+4, "Column", 0, int64(rightFilter.col), rightTemp, Null(), 0,
				"r["+strconv.FormatInt(rightTemp, 10)+"]= cursor 0 column "+strconv.Itoa(rightFilter.col)),
			row(rightStart+5, rightFilter.opcode, rightLit, int64(rightStart+7+n), rightTemp, Text("BINARY-8"), rightFilter.p5,
				"if r["+strconv.FormatInt(rightTemp, 10)+"]"+rightFilter.comment+"r["+strconv.FormatInt(rightLit, 10)+"] goto "+strconv.FormatInt(int64(rightStart+7+n), 10)),
		)
		for i, col := range rightCols {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+6+i, "Column", 0, int64(col), reg, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]= cursor 0 column "+strconv.Itoa(col)))
		}
		data = append(data,
			row(rightStart+6+n, "Yield", int64(3+n), 0, 0, Null(), 0, ""),
			row(rightStart+7+n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+8+n, "EndCoroutine", int64(3+n), 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data,
			row(rightStart, "InitCoroutine", int64(3+n), int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "SorterOpen", 3, int64(2*n+1), 0, Text(compoundKDir(n, desc)), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.RootPage), 0, Text(strconv.Itoa(rightWidth)), 0,
				"root="+strconv.Itoa(int(right.RootPage))+" iDb=0; "+right.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+7+n+2*rightF), 0, Null(), 0, ""),
		)
		if rightFilter != nil {
			rightFilter.tempReg, rightFilter.litReg = rightTemp, rightLit
			nextAddr := int64(rightStart + 6 + n + 2*rightF)
			data = append(data,
				row(rightStart+4, "Column", 0, int64(rightFilter.col), rightTemp, Null(), 0,
					"r["+strconv.FormatInt(rightTemp, 10)+"]= cursor 0 column "+strconv.Itoa(rightFilter.col)),
				row(rightStart+5, rightFilter.opcode, rightLit, nextAddr, rightTemp, Text("BINARY-8"), rightFilter.p5,
					"if r["+strconv.FormatInt(rightTemp, 10)+"]"+rightFilter.comment+"r["+strconv.FormatInt(rightLit, 10)+"] goto "+strconv.FormatInt(nextAddr, 10)),
			)
		}
		for i, col := range rightCols {
			reg := int64(rightPrep + i)
			at := rightStart + 4 + 2*rightF + i
			if col == right.RowidAlias {
				data = append(data, row(at, "Rowid", 0, reg, 0, Null(), 0,
					"r["+strconv.Itoa(int(reg))+"]="+right.Name+".rowid"))
				continue
			}
			data = append(data, row(at, "Column", 0, int64(col), reg, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]= cursor 0 column "+strconv.Itoa(col)))
		}
		data = append(data,
			row(rightStart+4+n+2*rightF, "MakeRecord", int64(rightPrep), int64(n), int64(rightRecord), Null(), 0,
				"r["+strconv.Itoa(rightRecord)+"]=mkrec("+compoundRange(rightPrep, n)+")"),
			row(rightStart+5+n+2*rightF, "SorterInsert", 3, int64(rightRecord), int64(rightPrep), Int(int64(n)), 0,
				"key=r["+strconv.Itoa(rightRecord)+"]"),
			row(rightStart+6+n+2*rightF, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+7+n+2*rightF, "OpenPseudo", 4, int64(rightPseudo), int64(2*n+1), Null(), 0,
				strconv.Itoa(2*n+1)+" columns in r["+strconv.Itoa(rightPseudo)+"]"),
			row(rightStart+8+n+2*rightF, "SorterSort", 3, int64(rightStart+12+2*n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+9+n+2*rightF, "SorterData", 3, int64(rightPseudo), 4, Null(), 0,
				"r["+strconv.Itoa(rightPseudo)+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+10+n+2*rightF+(n-1-i), "Column", 4, int64(i), reg, Null(), 0,
				"r["+strconv.Itoa(int(reg))+"]="+rightNames[i]))
		}
		data = append(data,
			row(rightStart+10+2*n+2*rightF, "Yield", int64(3+n), 0, 0, Null(), 0, ""),
			row(rightStart+11+2*n+2*rightF, "SorterNext", 3, int64(rightStart+9+n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+12+2*n+2*rightF, "EndCoroutine", int64(3+n), 0, 0, Null(), 0, ""),
		)
	}
	outComment := func(base int) string {
		if n == 1 {
			return "output=r[" + strconv.Itoa(base) + "]"
		}
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	copyComment := func(dst, src int) string {
		if n == 1 {
			return "r[" + strconv.Itoa(dst) + "]=r[" + strconv.Itoa(src) + "]"
		}
		return "r[" + strconv.Itoa(dst) + ".." + strconv.Itoa(dst+n-1) + "]=r[" +
			strconv.Itoa(src) + ".." + strconv.Itoa(src+n-1) + "]"
	}
	data = append(data,
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "IfNot", 1, int64(outA+4), 0, Null(), 0, ""),
		row(outA+2, "Compare", int64(leftOut), 2, int64(n), Text(compoundK(n)), 0,
			compoundRange(leftOut, n)+" <-> "+compoundRange(2, n)),
		row(outA+3, "Jump", int64(outA+4), int64(outA+7), int64(outA+4), Null(), 0, ""),
		row(outA+4, "Copy", int64(leftOut), 2, int64(n-1), Null(), 0, copyComment(2, leftOut)),
		row(outA+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
		row(outA+6, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+7, "Return", int64(4+n), 0, 0, Null(), 0, ""),
	)
	if op == "UNION" {
		data = append(data,
			row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
			row(outB+1, "IfNot", 1, int64(outB+4), 0, Null(), 0, ""),
			row(outB+2, "Compare", int64(rightOut), 2, int64(n), Text(compoundK(n)), 0,
				compoundRange(rightOut, n)+" <-> "+compoundRange(2, n)),
			row(outB+3, "Jump", int64(outB+4), int64(outB+7), int64(outB+4), Null(), 0, ""),
			row(outB+4, "Copy", int64(rightOut), 2, int64(n-1), Null(), 0, copyComment(2, rightOut)),
			row(outB+5, "Integer", 1, 1, 0, Null(), 0, "r[1]=1"),
			row(outB+6, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
			row(outB+7, "Return", int64(5+n), 0, 0, Null(), 0, ""),
		)
	}
	txAddr := compare + 3
	switch op {
	case "UNION":
		eofA := outB + 8
		eofB := eofA + 4
		data = append(data,
			row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
			row(eofA+1, "Gosub", int64(5+n), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofA+2, "Yield", int64(3+n), int64(compare+2), 0, Null(), 0, "next-B"),
			row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
			row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(eofB+1, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+2, "Yield", int64(2+n), int64(compare+2), 0, Null(), 0, "next-A"),
			row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
			row(eofB+4, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(eofB+5, "Yield", int64(2+n), int64(eofA+1), 0, Null(), 0, "next-A"),
			row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+7, "Gosub", int64(5+n), int64(outB+1), 0, Null(), 0, "out-B"),
			row(eofB+8, "Yield", int64(3+n), int64(eofB+1), 0, Null(), 0, "next-B"),
			row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
			row(eofB+10, "Yield", int64(2+n), int64(eofA+2), 0, Null(), 0, "next-A"),
			row(eofB+11, "Yield", int64(3+n), int64(eofB+1), 0, Null(), 0, "next-B"),
			row(compare, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinalDir(n, desc)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(compare+1, "Jump", int64(eofB+4), int64(eofB+5), int64(eofB+7), Null(), 0, ""),
			row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "INTERSECT":
		t := outA + 8
		data = append(data,
			row(t, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(t+1, "Yield", int64(2+n), int64(t+7), 0, Null(), 0, "next-A"),
			row(t+2, "Goto", 0, int64(t+5), 0, Null(), 0, ""),
			row(t+3, "Yield", int64(2+n), int64(t+7), 0, Null(), 0, "next-A"),
			row(t+4, "Yield", int64(3+n), int64(t+7), 0, Null(), 0, "next-B"),
			row(t+5, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinal(n)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(t+6, "Jump", int64(t+1), int64(t), int64(t+4), Null(), 0, ""),
			row(t+7, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	case "EXCEPT":
		b := outA + 8
		data = append(data,
			row(b, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
			row(b+1, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+2, "Yield", int64(2+n), int64(b+11), 0, Null(), 0, "next-A"),
			row(b+3, "Goto", 0, int64(b+1), 0, Null(), 0, ""),
			row(b+4, "Gosub", int64(4+n), int64(outA+1), 0, Null(), 0, "out-A"),
			row(b+5, "Yield", int64(2+n), int64(b+11), 0, Null(), 0, "next-A"),
			row(b+6, "Goto", 0, int64(b+9), 0, Null(), 0, ""),
			row(b+7, "Yield", int64(2+n), int64(b+11), 0, Null(), 0, "next-A"),
			row(b+8, "Yield", int64(3+n), int64(b+1), 0, Null(), 0, "next-B"),
			row(b+9, "Compare", int64(leftOut), int64(rightOut), int64(n), Text(compoundKFinal(n)), 0,
				compoundRange(leftOut, n)+" <-> "+compoundRange(rightOut, n)),
			row(b+10, "Jump", int64(b+4), int64(b+5), int64(b+8), Null(), 0, ""),
			row(b+11, "Halt", 0, 0, 0, Null(), 0, ""),
		)
	}
	data[0] = row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr))
	data = append(data, row(txAddr, "Transaction", 0, 0, 5, Text("0"), 1, "usesStmtJournal=0"))
	litAddr := txAddr + 1
	for _, f := range []*armFilter{leftFilter, rightFilter} {
		if f == nil {
			continue
		}
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

func (a unionArm) allFilters() []*armFilter {
	if len(a.filters) > 0 {
		return a.filters
	}
	if a.filter != nil {
		return []*armFilter{a.filter}
	}
	return nil
}

type unionArm struct {
	tab     *Table
	src     []int
	wide    int
	hasKey  bool
	key     int64
	filter  *armFilter
	filters []*armFilter
}

type armFilter struct {
	col     int
	opcode  string
	comment string
	litOp   string
	litP1   int64
	litP4   Value
	litText string
	litReg  int64
	tempReg int64
	p5      int64
	shared  bool
}

// splitAND splits a conjunction at top-level AND keywords, leaving quoted text alone.
func splitAND(s string) []string {
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			j := i + 1
			for j < len(s) && s[j] != '\'' {
				j++
			}
			i = j
		case '(':
			depth++
		case ')':
			depth--
		default:
			if depth == 0 && i+5 <= len(s) && strings.EqualFold(s[i:i+5], " AND ") {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 5
				i += 4
			}
		}
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out
}

// parseArmFilter reads the one-comparison predicate a compound arm may carry. It accepts a
// non-rowid column and an integer or string literal; anything else belongs to the sketch.
func parseArmFilter(where string, tab *Table) (*armFilter, bool) {
	where = strings.TrimSpace(where)
	if where == "" || strings.Contains(strings.ToUpper(where), " AND ") || strings.ContainsAny(where, "()+") {
		return nil, false
	}
	ops := []struct{ sql, opcode, comment string }{
		{">=", "Lt", "<"}, {"<=", "Gt", ">"}, {"<>", "Eq", "=="}, {"!=", "Eq", "=="},
		{"=", "Ne", "!="}, {">", "Le", "<="}, {"<", "Ge", ">="},
	}
	at := -1
	var op, opcode, comment string
	for i := 0; i < len(where) && at < 0; i++ {
		for _, cand := range ops {
			if strings.HasPrefix(where[i:], cand.sql) {
				at, op, opcode, comment = i, cand.sql, cand.opcode, cand.comment
				break
			}
		}
	}
	if at < 0 {
		return nil, false
	}
	name := strings.TrimSpace(where[:at])
	if dot := strings.LastIndex(name, "."); dot >= 0 {
		name = name[dot+1:]
	}
	name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
	rhs := strings.TrimSpace(where[at+len(op):])
	if name == "" || rhs == "" || foldName(name) == "rowid" || foldName(name) == "_rowid_" || foldName(name) == "oid" {
		return nil, false
	}
	f := &armFilter{opcode: opcode, comment: comment, col: -1}
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(name) {
			f.col = i
			break
		}
	}
	if f.col < 0 || f.col == tab.RowidAlias || tab.Columns[f.col].Collate != "" {
		return nil, false
	}
	f.p5 = 81
	if tab.Columns[f.col].affinity == affText {
		f.p5 = 82
	}
	switch {
	case len(rhs) >= 2 && rhs[0] == '\'' && rhs[len(rhs)-1] == '\'':
		if strings.Contains(rhs[1:len(rhs)-1], "'") {
			return nil, false
		}
		f.litOp, f.litP4 = "String8", Text(rhs[1:len(rhs)-1])
		f.litText = rhs
	case strings.Trim(strings.TrimPrefix(rhs, "-"), "0123456789") == "":
		v, err := strconv.ParseInt(rhs, 10, 64)
		if err != nil || v < -1<<31 || v > 1<<31-1 {
			return nil, false
		}
		f.litOp, f.litP1, f.litP4 = "Integer", v, Null()
		f.litText = rhs
	default:
		return nil, false
	}
	return f, true
}

// explainUnionAllScans builds the instruction list of two plain scans joined by UNION ALL:
//
//	0 Init         0 <transaction>
//	1 OpenRead     1 <root1> 0 <width1>   root=<root1> iDb=0; <t1>
//	2 Rewind       1 <second>
//	  Column       1 <column> <1+i>
//	  ResultRow    1 <ncol>
//	  Next         1 <first column> 0     1
//	  OpenRead     0 <root2> 0 <width2>   root=<root2> iDb=0; <t2>
//	  Rewind       0 <halt>
//	  Column       0 <column> <1+i>
//	  ResultRow    1 <ncol>
//	  Next         0 <first column> 0     1
//	  Halt
//	  Transaction  0 0 2 0               1  usesStmtJournal=0
//	  Goto         0 1
//
// The first arm uses cursor 1 and the second cursor 0, and both arms write the output registers
// from r[1]. The two arms must have the same number of columns and no predicate, index-assisted
// scan, order or limit: a compound that needs any of those is composed from subplans, which this
// emitter does not model.
func (db *DB) explainUnionAllScans(stmt string) ([][]Value, bool) {
	s := strings.TrimSuffix(strings.TrimSpace(stmt), ";")
	order := ""
	orderDesc := false
	if oi := indexFold(s, " ORDER BY "); oi >= 0 {
		order = strings.TrimSpace(s[oi+len(" ORDER BY "):])
		s = strings.TrimSpace(s[:oi])
		if strings.HasSuffix(strings.ToUpper(order), " DESC") {
			orderDesc = true
			order = strings.TrimSpace(order[:len(order)-len(" DESC")])
		}
		if strings.HasSuffix(strings.ToUpper(order), " ASC") {
			order = strings.TrimSpace(order[:len(order)-len(" ASC")])
		}
		if order == "" || strings.ContainsAny(order, " \t,") {
			return nil, false
		}
		order = strings.Trim(order, `"`+"`"+`[]`)
	}
	upper := strings.ToUpper(s)
	sep := " UNION ALL "
	if strings.Count(upper, sep) < 1 {
		return nil, false
	}
	var parts []string
	for rest := s; ; {
		at := indexFold(rest, sep)
		if at < 0 {
			parts = append(parts, rest)
			break
		}
		parts = append(parts, rest[:at])
		rest = rest[at+len(sep):]
	}
	if len(parts) < 2 {
		return nil, false
	}
	// arms carries the parsed arm shape for this statement.
	parse := func(text string) (unionArm, bool) {
		var a unionArm
		text = strings.TrimSpace(text)
		if !hasWordAt(text, 0, "SELECT") {
			return a, false
		}
		rest := strings.TrimSpace(text[len("SELECT"):])
		fi := strings.Index(strings.ToUpper(rest), " FROM ")
		if fi < 0 {
			return a, false
		}
		colPart := strings.TrimSpace(rest[:fi])
		tblPart := strings.TrimSpace(rest[fi+len(" FROM "):])
		var where string
		if wi := indexFold(tblPart, " WHERE "); wi >= 0 {
			where = strings.TrimSpace(tblPart[wi+len(" WHERE "):])
			tblPart = strings.TrimSpace(tblPart[:wi])
		}
		if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
			return a, false
		}
		tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
		if err != nil || tab == nil || tab.Virtual {
			return a, false
		}
		// An index would give the arm a different scan, so leave it to the sketch.
		if indexes, err := db.Indexes(); err == nil {
			for _, ix := range indexes {
				if foldName(ix.TblName) == foldName(tab.Name) {
					return a, false
				}
			}
		}
		if where != "" {
			if andParts := splitAND(where); len(andParts) > 1 {
				for _, part := range andParts {
					f, ok := parseArmFilter(part, tab)
					if !ok {
						return a, false
					}
					a.filters = append(a.filters, f)
				}
			} else {
				if strings.ContainsAny(where, "()+") {
					return a, false
				}
				ops := []struct{ sql, opcode, comment string }{
					{">=", "Lt", "<"}, {"<=", "Gt", ">"}, {"<>", "Eq", "=="}, {"!=", "Eq", "=="},
					{"=", "Ne", "!="}, {">", "Le", "<="}, {"<", "Ge", ">="},
				}
				at := -1
				var op, opcode, comment string
				for i := 0; i < len(where) && at < 0; i++ {
					for _, cand := range ops {
						if strings.HasPrefix(where[i:], cand.sql) {
							at, op, opcode, comment = i, cand.sql, cand.opcode, cand.comment
							break
						}
					}
				}
				if at < 0 {
					return a, false
				}
				name := strings.TrimSpace(where[:at])
				if dot := strings.LastIndex(name, "."); dot >= 0 {
					name = name[dot+1:]
				}
				name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
				rhs := strings.TrimSpace(where[at+len(op):])
				if name == "" || rhs == "" {
					return a, false
				}
				if foldName(name) == "rowid" || foldName(name) == "_rowid_" || foldName(name) == "oid" {
					if op != "=" || strings.Trim(strings.TrimPrefix(rhs, "-"), "0123456789") != "" {
						return a, false
					}
					v, err := strconv.ParseInt(rhs, 10, 64)
					if err != nil || v < -1<<31 || v > 1<<31-1 {
						return a, false
					}
					a.hasKey, a.key = true, v
				} else {
					f := &armFilter{opcode: opcode, comment: comment, col: -1}
					for i, c := range tab.Columns {
						if foldName(c.Name) == foldName(name) {
							f.col = i
							break
						}
					}
					if f.col < 0 || f.col == tab.RowidAlias || tab.Columns[f.col].Collate != "" {
						return a, false
					}
					f.p5 = 81
					if tab.Columns[f.col].affinity == affText {
						f.p5 = 82
					}
					switch {
					case len(rhs) >= 2 && rhs[0] == '\'' && rhs[len(rhs)-1] == '\'':
						if strings.Contains(rhs[1:len(rhs)-1], "'") {
							return a, false
						}
						f.litOp, f.litP4 = "String8", Text(rhs[1:len(rhs)-1])
						f.litText = rhs
					case strings.Trim(strings.TrimPrefix(rhs, "-"), "0123456789") == "":
						v, err := strconv.ParseInt(rhs, 10, 64)
						if err != nil || v < -1<<31 || v > 1<<31-1 {
							return a, false
						}
						f.litOp, f.litP1, f.litP4 = "Integer", v, Null()
						f.litText = rhs
					default:
						return a, false
					}
					a.filter = f
				}
			}
		}
		var src []int
		if colPart == "*" {
			for i := range tab.Columns {
				src = append(src, i)
			}
		} else {
			for _, name := range strings.Split(colPart, ",") {
				name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
				if name == "" || strings.ContainsAny(name, " ()+*'") {
					return a, false
				}
				at := -1
				for i, c := range tab.Columns {
					if foldName(c.Name) == foldName(name) {
						at = i
						break
					}
				}
				if at < 0 {
					return a, false
				}
				src = append(src, at)
			}
		}
		a.tab, a.src, a.wide = tab, src, scanWidth(tab, src)
		if a.filter != nil {
			cols := append(append([]int{}, src...), a.filter.col)
			a.wide = scanWidth(tab, cols)
		}
		if len(a.filters) > 0 {
			cols := append([]int{}, src...)
			for _, f := range a.filters {
				cols = append(cols, f.col)
			}
			a.wide = scanWidth(tab, cols)
		}
		return a, true
	}
	arms := make([]unionArm, 0, len(parts))
	for _, part := range parts {
		a, ok := parse(part)
		if !ok {
			return nil, false
		}
		arms = append(arms, a)
	}
	ncol := len(arms[0].src)
	for _, a := range arms[1:] {
		if len(a.src) != ncol {
			return nil, false
		}
	}
	if order != "" {
		// UNION ALL ORDER BY sorts every arm and merges the sorted streams. Only an ordering on
		// the first output column is covered; the other forms need their own measured shapes.
		firstName := arms[0].tab.Columns[arms[0].src[0]].Name
		if order != "1" && !strings.EqualFold(order, firstName) {
			return nil, false
		}
		if len(arms) != 2 {
			return nil, false
		}
		if unionAllDirectFirst(arms, ncol) {
			return db.explainUnionAllOrderDirectFirst(arms, ncol, orderDesc), true
		}
		if leftDirect, ok := unionAllSingleDirect(arms, ncol); ok {
			return db.explainUnionAllOrderSingleMixed(arms, ncol, orderDesc, leftDirect), true
		}
		if len(arms[0].filters) > 0 || len(arms[1].filters) > 0 {
			if unionAllDirectMulti(arms, ncol) {
				return db.explainUnionAllOrderDirectMulti(arms, ncol, orderDesc), true
			}
			if leftMulti, ok := unionAllDirectSingle(arms, ncol); ok {
				return db.explainUnionAllOrderDirectSingle(arms, ncol, orderDesc, leftMulti), true
			}
			if leftDirect, ok := unionAllMixedDirect(arms, ncol); ok {
				return db.explainUnionAllOrderMixed(arms, ncol, orderDesc, leftDirect), true
			}
			for _, a := range arms {
				if a.hasKey {
					return nil, false
				}
				for _, c := range a.src {
					if c == a.tab.RowidAlias {
						return nil, false
					}
				}
			}
			return db.explainUnionAllOrderFiltered(arms, ncol, orderDesc), true
		}
		directRowid := true
		for _, a := range arms {
			if a.src[0] != a.tab.RowidAlias {
				directRowid = false
			}
		}
		if directRowid {
			for _, a := range arms {
				if a.hasKey {
					return nil, false
				}
			}
			return db.explainUnionAllOrderRowid(arms, ncol, orderDesc), true
		}
		for _, a := range arms {
			if a.hasKey {
				return nil, false
			}
			for _, c := range a.src {
				if c == a.tab.RowidAlias {
					return nil, false
				}
			}
		}
		return db.explainUnionAllOrder(arms, ncol, orderDesc), true
	}
	// The first arm's key takes r[1] and moves the outputs to r[2]. Filters in the first arm
	// take r[1] as their temporary and literals from r[2], and move the outputs above the
	// literals. Later filters reuse r[1] after a filtered first arm, or the register after the
	// outputs otherwise. Literals take the following registers in arm order.
	for _, a := range arms {
		if a.hasKey && len(a.allFilters()) > 0 {
			return nil, false
		}
	}
	outReg := int64(1)
	if arms[0].hasKey {
		outReg = 2
	}
	firstFilters := arms[0].allFilters()
	firstFiltered := len(firstFilters) > 0
	litKey := func(f *armFilter) string {
		return f.litOp + "|" + strconv.FormatInt(f.litP1, 10) + "|" + f.litText
	}
	litRegs := map[string]int64{}
	uniqueFirst := 0
	for _, f := range firstFilters {
		key := litKey(f)
		if reg, ok := litRegs[key]; ok {
			f.shared, f.litReg = true, reg
			continue
		}
		f.tempReg, f.litReg = 1, int64(2+uniqueFirst)
		litRegs[key] = f.litReg
		uniqueFirst++
	}
	if firstFiltered {
		outReg = int64(uniqueFirst + 2)
	}
	laterLit := outReg + int64(ncol)
	litReg := laterLit + 1
	for i := range arms {
		fs := arms[i].allFilters()
		if len(fs) == 0 || i == 0 {
			continue
		}
		for _, f := range fs {
			key := litKey(f)
			if reg, ok := litRegs[key]; ok {
				f.shared, f.litReg = true, reg
				if firstFiltered {
					f.tempReg = 1
				} else {
					f.tempReg = laterLit
				}
				continue
			}
			if firstFiltered {
				f.tempReg, f.litReg = 1, laterLit
				laterLit++
			} else {
				f.tempReg, f.litReg = laterLit, litReg
				litReg++
			}
			litRegs[key] = f.litReg
		}
	}
	last := len(arms) - 1
	starts := make([]int, len(arms))
	halt := 1
	for i, a := range arms {
		starts[i] = halt
		halt += ncol + 4 + 2*len(a.allFilters())
	}
	txAddr := halt + 1
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	out := "output=r[" + strconv.FormatInt(outReg, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outReg, 10) + ".." + strconv.FormatInt(outReg+int64(ncol)-1, 10) + "]"
	}
	data := [][]Value{row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr))}
	for i, a := range arms {
		cur := int64(last - i)
		start := starts[i]
		next := int64(halt)
		if i < last {
			next = int64(starts[i+1])
		}
		data = append(data, row(start, "OpenRead", cur, int64(a.tab.RootPage), 0, Text(strconv.Itoa(a.wide)), 0,
			"root="+strconv.Itoa(int(a.tab.RootPage))+" iDb=0; "+a.tab.Name))
		addr := start + 1
		if a.hasKey {
			keyReg := int64(1)
			if i > 0 {
				keyReg = outReg + int64(ncol) + int64(i-1)
			}
			data = append(data, row(addr, "Integer", a.key, keyReg, 0, Null(), 0,
				"r["+strconv.FormatInt(keyReg, 10)+"]="+strconv.FormatInt(a.key, 10)))
			addr++
			data = append(data, row(addr, "SeekRowid", cur, next, keyReg, Null(), 0,
				"intkey=r["+strconv.FormatInt(keyReg, 10)+"]"))
			addr++
		} else {
			data = append(data, row(addr, "Rewind", cur, next, 0, Null(), 0, ""))
			addr++
		}
		colStart := addr
		fs := a.allFilters()
		if len(fs) > 0 {
			filterNext := int64(colStart + 2*len(fs) + ncol + 1)
			for _, f := range fs {
				data = append(data, row(addr, "Column", cur, int64(f.col), f.tempReg, Null(), 0,
					"r["+strconv.FormatInt(f.tempReg, 10)+"]= cursor "+strconv.FormatInt(cur, 10)+" column "+strconv.Itoa(f.col)))
				addr++
				data = append(data, row(addr, f.opcode, f.litReg, filterNext, f.tempReg, Text("BINARY-8"), f.p5,
					"if r["+strconv.FormatInt(f.tempReg, 10)+"]"+f.comment+"r["+strconv.FormatInt(f.litReg, 10)+"] goto "+strconv.FormatInt(filterNext, 10)))
				addr++
			}
		}
		for j, c := range a.src {
			reg := outReg + int64(j)
			if c == a.tab.RowidAlias {
				data = append(data, row(addr, "Rowid", cur, reg, 0, Null(), 0,
					"r["+strconv.FormatInt(reg, 10)+"]="+a.tab.Name+".rowid"))
				addr++
				continue
			}
			data = append(data, row(addr, "Column", cur, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor "+strconv.FormatInt(cur, 10)+" column "+strconv.Itoa(c)))
			addr++
		}
		data = append(data, row(addr, "ResultRow", outReg, int64(ncol), 0, Null(), 0, out))
		addr++
		if !a.hasKey {
			data = append(data, row(addr, "Next", cur, int64(colStart), 0, Null(), 1, ""))
		}
	}
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 2, Text("0"), 1, "usesStmtJournal=0"))
	litAddr := txAddr + 1
	for _, a := range arms {
		for _, f := range a.allFilters() {
			if f.shared {
				continue
			}
			data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
				"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
			litAddr++
		}
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}

// unionAllDirectMulti reports whether both arms of a UNION ALL ORDER BY have one equality
// predicate for every output column, in select-list order. The C library then scans both arms
// directly and merges them without a sorter.
func unionAllDirectMulti(arms []unionArm, n int) bool {
	if n < 2 {
		return false
	}
	for _, a := range arms {
		if len(a.filters) != n {
			return false
		}
		for i, f := range a.filters {
			if f.opcode != "Ne" || f.col != a.src[i] {
				return false
			}
		}
	}
	return true
}

// unionAllMixedDirect reports whether one arm is a direct multi-column equality scan and the
// other arm has no predicate. The boolean result says whether the direct arm is the left one.
func unionAllMixedDirect(arms []unionArm, n int) (bool, bool) {
	if n < 2 {
		return false, false
	}
	direct := func(a unionArm) bool {
		if len(a.filters) != n {
			return false
		}
		for i, f := range a.filters {
			if f.opcode != "Ne" || f.col != a.src[i] {
				return false
			}
		}
		return true
	}
	leftDirect := direct(arms[0])
	rightDirect := direct(arms[1])
	if leftDirect == rightDirect {
		return false, false
	}
	directArm, other := arms[0], arms[1]
	if rightDirect {
		directArm, other = arms[1], arms[0]
	}
	if len(other.filters) > 0 {
		return false, false
	}
	if other.filter != nil && other.filter.opcode == "Ne" && other.filter.col == other.src[0] {
		return false, false
	}
	_ = directArm
	return leftDirect, true
}

// explainUnionAllOrderFiltered builds the sorter-backed UNION ALL ORDER BY shape when an arm
// carries a conjunction of predicates. Each arm uses one temporary for all of its predicates,
// and the literal registers follow the temporaries.
func (db *DB) explainUnionAllOrderFiltered(arms []unionArm, n int, desc bool) [][]Value {
	left, right := arms[0], arms[1]
	leftF, rightF := len(left.allFilters()), len(right.allFilters())
	leftPrep := 5 + leftF
	if leftF > 0 {
		leftPrep++
	}
	leftRecord, leftPseudo := leftPrep+n+1, leftPrep+n+2
	leftOut := leftPrep + 1
	rightTemp := 0
	rightPrep := leftPseudo + 1
	litKey := func(f *armFilter) string {
		return f.litOp + "|" + strconv.FormatInt(f.litP1, 10) + "|" + f.litText
	}
	litRegs := map[string]int64{}
	for i, f := range left.allFilters() {
		litRegs[litKey(f)] = int64(6 + i)
	}
	rightLitRegs := make([]int64, rightF)
	rightLocal := make([]bool, rightF)
	local := 0
	if rightF > 0 {
		rightTemp = leftPseudo + 1
		for i, f := range right.allFilters() {
			if reg, ok := litRegs[litKey(f)]; ok {
				rightLitRegs[i] = reg
				continue
			}
			reg := int64(rightTemp + 1 + local)
			rightLitRegs[i] = reg
			rightLocal[i] = true
			litRegs[litKey(f)] = reg
			local++
		}
		rightPrep = rightTemp + local + 1
	}
	rightRecord, rightPseudo := rightPrep+n+1, rightPrep+n+2
	rightOut := rightPrep + 1
	rightStart := 14 + 2*n + 2*leftF
	outA := 27 + 4*n + 2*(leftF+rightF)
	outB := outA + 3
	eofA := outB + 3
	eofB := eofA + 4
	compare := eofB + 12
	txAddr := compare + 3
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	outComment := func(base int) string {
		if n == 1 {
			return "output=r[" + strconv.Itoa(base) + "]"
		}
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
		row(2, "SorterOpen", 2, int64(n+2), 0, Text(compoundKDir(1, desc)), 0, ""),
		row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
			"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
		row(4, "Rewind", 1, int64(8+n+2*leftF), 0, Null(), 0, ""),
	}
	for i, f := range left.allFilters() {
		litReg := int64(6 + i)
		f.tempReg, f.litReg = 5, litReg
		at := 5 + 2*i
		data = append(data,
			row(at, "Column", 1, int64(f.col), 5, Null(), 0,
				"r[5]= cursor 1 column "+strconv.Itoa(f.col)),
			row(at+1, f.opcode, litReg, int64(7+n+2*leftF), 5, Text("BINARY-8"), f.p5,
				"if r[5]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(7+n+2*leftF)),
		)
	}
	for i := n - 1; i >= 0; i-- {
		c := left.src[i]
		reg := int64(leftPrep + i)
		data = append(data, row(5+2*leftF+(n-1-i), "Column", 1, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(5+n+2*leftF, "MakeRecord", int64(leftPrep), int64(n), int64(leftRecord), Null(), 0,
			"r["+strconv.Itoa(leftRecord)+"]=mkrec("+compoundRange(leftPrep, n)+")"),
		row(6+n+2*leftF, "SorterInsert", 2, int64(leftRecord), int64(leftPrep), Int(int64(n)), 0,
			"key=r["+strconv.Itoa(leftRecord)+"]"),
		row(7+n+2*leftF, "Next", 1, 5, 0, Null(), 1, ""),
		row(8+n+2*leftF, "OpenPseudo", 3, int64(leftPseudo), int64(n+2), Null(), 0,
			strconv.Itoa(n+2)+" columns in r["+strconv.Itoa(leftPseudo)+"]"),
		row(9+n+2*leftF, "SorterSort", 2, int64(13+2*n+2*leftF), 0, Null(), 0, ""),
		row(10+n+2*leftF, "SorterData", 2, int64(leftPseudo), 3, Null(), 0,
			"r["+strconv.Itoa(leftPseudo)+"]=data"),
	)
	for i := n - 1; i >= 0; i-- {
		reg := int64(leftOut + i)
		name := left.tab.Columns[left.src[i]].Name
		data = append(data, row(11+n+2*leftF+(n-1-i), "Column", 3, int64(i), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+name))
	}
	data = append(data,
		row(11+2*n+2*leftF, "Yield", 1, 0, 0, Null(), 0, ""),
		row(12+2*n+2*leftF, "SorterNext", 2, int64(10+n+2*leftF), 0, Null(), 0, ""),
		row(13+2*n+2*leftF, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
		row(rightStart+1, "SorterOpen", 4, int64(n+2), 0, Text(compoundKDir(1, desc)), 0, ""),
		row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
			"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
		row(rightStart+3, "Rewind", 0, int64(rightStart+7+n+2*rightF), 0, Null(), 0, ""),
	)
	for i, f := range right.allFilters() {
		litReg := rightLitRegs[i]
		f.tempReg, f.litReg = int64(rightTemp), litReg
		at := rightStart + 4 + 2*i
		data = append(data,
			row(at, "Column", 0, int64(f.col), int64(rightTemp), Null(), 0,
				"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(f.col)),
			row(at+1, f.opcode, litReg, int64(rightStart+6+n+2*rightF), int64(rightTemp), Text("BINARY-8"), f.p5,
				"if r["+strconv.Itoa(rightTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(rightStart+6+n+2*rightF)),
		)
	}
	for i := n - 1; i >= 0; i-- {
		c := right.src[i]
		reg := int64(rightPrep + i)
		data = append(data, row(rightStart+4+2*rightF+(n-1-i), "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(rightStart+4+n+2*rightF, "MakeRecord", int64(rightPrep), int64(n), int64(rightRecord), Null(), 0,
			"r["+strconv.Itoa(rightRecord)+"]=mkrec("+compoundRange(rightPrep, n)+")"),
		row(rightStart+5+n+2*rightF, "SorterInsert", 4, int64(rightRecord), int64(rightPrep), Int(int64(n)), 0,
			"key=r["+strconv.Itoa(rightRecord)+"]"),
		row(rightStart+6+n+2*rightF, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
		row(rightStart+7+n+2*rightF, "OpenPseudo", 5, int64(rightPseudo), int64(n+2), Null(), 0,
			strconv.Itoa(n+2)+" columns in r["+strconv.Itoa(rightPseudo)+"]"),
		row(rightStart+8+n+2*rightF, "SorterSort", 4, int64(rightStart+12+2*n+2*rightF), 0, Null(), 0, ""),
		row(rightStart+9+n+2*rightF, "SorterData", 4, int64(rightPseudo), 5, Null(), 0,
			"r["+strconv.Itoa(rightPseudo)+"]=data"),
	)
	for i := n - 1; i >= 0; i-- {
		reg := int64(rightOut + i)
		name := right.tab.Columns[right.src[i]].Name
		data = append(data, row(rightStart+10+n+2*rightF+(n-1-i), "Column", 5, int64(i), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+name))
	}
	data = append(data,
		row(rightStart+10+2*n+2*rightF, "Yield", 2, 0, 0, Null(), 0, ""),
		row(rightStart+11+2*n+2*rightF, "SorterNext", 4, int64(rightStart+9+n+2*rightF), 0, Null(), 0, ""),
		row(rightStart+12+2*n+2*rightF, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+2, "Return", 3, 0, 0, Null(), 0, ""),
		row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
		row(outB+1, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
		row(outB+2, "Return", 4, 0, 0, Null(), 0, ""),
		row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
		row(eofA+1, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofA+2, "Yield", 2, int64(compare+2), 0, Null(), 0, "next-B"),
		row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
		row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
		row(eofB+1, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+2, "Yield", 1, int64(compare+2), 0, Null(), 0, "next-A"),
		row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
		row(eofB+4, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+5, "Yield", 1, int64(eofA+1), 0, Null(), 0, "next-A"),
		row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+7, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofB+8, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+10, "Yield", 1, int64(eofA+2), 0, Null(), 0, "next-A"),
		row(eofB+11, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(compare, "Compare", int64(leftOut), int64(rightOut), 1, Text(compoundKFinalDir(1, desc)), 0,
			"r["+strconv.Itoa(leftOut)+"] <-> r["+strconv.Itoa(rightOut)+"]"),
		row(compare+1, "Jump", int64(eofB+4), int64(eofB+4), int64(eofB+7), Null(), 0, ""),
		row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 2, Text("0"), 1, "usesStmtJournal=0"),
	)
	litAddr := txAddr + 1
	for _, f := range left.allFilters() {
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	for i, f := range right.allFilters() {
		if !rightLocal[i] {
			continue
		}
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data
}

// explainUnionAllOrderMixed builds the UNION ALL ORDER BY shape with one direct arm and one
// sorter arm. The direct arm is the left one when leftDirect is true.
func (db *DB) explainUnionAllOrderMixed(arms []unionArm, n int, desc, leftDirect bool) [][]Value {
	left, right := arms[0], arms[1]
	leftF, rightF := 0, 0
	if left.filter != nil {
		leftF = 1
	}
	if right.filter != nil {
		rightF = 1
	}
	litKey := func(f *armFilter) string {
		return f.litOp + "|" + strconv.FormatInt(f.litP1, 10) + "|" + f.litText
	}
	litRegs := map[string]int64{}
	if leftDirect {
		for i, f := range left.filters {
			litRegs[litKey(f)] = int64(6 + i)
		}
		if right.filter != nil {
			if reg, ok := litRegs[litKey(right.filter)]; ok {
				right.filter.shared, right.filter.litReg = true, reg
			} else {
				right.filter.shared = false
			}
		}
	} else if left.filter != nil {
		litRegs[litKey(left.filter)] = 6
	}
	leftPrep, leftOut := 5, 6+2*leftF
	leftRecord, leftPseudo := leftPrep+n+1+2*leftF, leftPrep+n+2+2*leftF
	rightPrep, rightOut := 8+n+2*(leftF+rightF), 9+n+2*(leftF+rightF)
	rightRecord, rightPseudo := rightPrep+n+1, rightPrep+n+2
	rightStart := 14 + 2*n + 2*leftF
	rightTemp := 0
	if left.filter != nil {
		left.filter.tempReg, left.filter.litReg = 5, 6
	}
	if leftDirect {
		leftOut = 6 + n
		rightLocalCount := rightF
		if right.filter != nil && right.filter.shared {
			rightLocalCount--
		}
		rightPrep = leftOut + n + rightF + rightLocalCount
		rightRecord = rightPrep + n + 1
		rightPseudo = rightRecord + 1
		rightOut = rightPrep + 1
		rightStart = 8 + 3*n
	} else {
		rightTemp = leftPseudo + 1
		rightOut = rightTemp + 1 + n
	}
	outA := 21 + 5*n + 2*(leftF+rightF)
	rightLocal := make([]bool, len(right.filters))
	if !leftDirect {
		local := 0
		for i, f := range right.filters {
			if reg, ok := litRegs[litKey(f)]; ok {
				rightLocal[i] = false
				right.filters[i].litReg = reg
				right.filters[i].shared = true
				continue
			}
			rightLocal[i] = true
			right.filters[i].shared = false
			right.filters[i].litReg = int64(rightTemp + 1 + local)
			litRegs[litKey(f)] = right.filters[i].litReg
			local++
		}
		rightOut = rightTemp + 1 + local
	}
	if leftDirect && right.filter != nil {
		filterTemp := leftOut + n + rightF - 1
		right.filter.tempReg = int64(filterTemp)
		if !right.filter.shared {
			right.filter.litReg = int64(filterTemp + 1)
		}
	}
	outB := outA + 3
	eofA := outB + 3
	eofB := eofA + 4
	compare := eofB + 12
	txAddr := compare + 3
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	outComment := func(base int) string {
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr))}
	if leftDirect {
		data = append(data,
			row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
			row(2, "Noop", 2, int64(n+2), 0, Null(), 0, ""),
			row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
				"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
			row(4, "Rewind", 1, int64(rightStart-1), 0, Null(), 0, ""),
		)
		for i, f := range left.filters {
			litReg := int64(6 + i)
			at := 5 + 2*i
			data = append(data,
				row(at, "Column", 1, int64(f.col), 5, Null(), 0,
					"r[5]= cursor 1 column "+strconv.Itoa(f.col)),
				row(at+1, f.opcode, litReg, int64(6+3*n), 5, Text("BINARY-8"), f.p5,
					"if r[5]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(6+3*n)),
			)
		}
		for i, c := range left.src {
			reg := int64(leftOut + i)
			data = append(data, row(5+2*n+i, "Column", 1, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(5+3*n, "Yield", 1, 0, 0, Null(), 0, ""),
			row(6+3*n, "Next", 1, 5, 0, Null(), 1, ""),
			row(7+3*n, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data,
			row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
			row(2, "SorterOpen", 2, int64(n+2), 0, Text(compoundKDir(1, desc)), 0, ""),
			row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
				"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
			row(4, "Rewind", 1, int64(8+n+2*leftF), 0, Null(), 0, ""),
		)
		if left.filter != nil {
			f := left.filter
			data = append(data,
				row(5, "Column", 1, int64(f.col), f.tempReg, Null(), 0,
					"r["+strconv.FormatInt(f.tempReg, 10)+"]= cursor 1 column "+strconv.Itoa(f.col)),
				row(6, f.opcode, f.litReg, int64(7+n+2*leftF), f.tempReg, Text("BINARY-8"), f.p5,
					"if r["+strconv.FormatInt(f.tempReg, 10)+"]"+f.comment+"r["+strconv.FormatInt(f.litReg, 10)+"] goto "+strconv.Itoa(7+n+2*leftF)),
			)
		}
		for i := n - 1; i >= 0; i-- {
			c := left.src[i]
			reg := int64(leftPrep + 2*leftF + i)
			data = append(data, row(5+2*leftF+(n-1-i), "Column", 1, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(5+n+2*leftF, "MakeRecord", int64(leftPrep+2*leftF), int64(n), int64(leftRecord), Null(), 0,
				"r["+strconv.Itoa(leftRecord)+"]=mkrec("+compoundRange(leftPrep+2*leftF, n)+")"),
			row(6+n+2*leftF, "SorterInsert", 2, int64(leftRecord), int64(leftPrep+2*leftF), Int(int64(n)), 0,
				"key=r["+strconv.Itoa(leftRecord)+"]"),
			row(7+n+2*leftF, "Next", 1, 5, 0, Null(), 1, ""),
			row(8+n+2*leftF, "OpenPseudo", 3, int64(leftPseudo), int64(n+2), Null(), 0,
				strconv.Itoa(n+2)+" columns in r["+strconv.Itoa(leftPseudo)+"]"),
			row(9+n+2*leftF, "SorterSort", 2, int64(13+2*n+2*leftF), 0, Null(), 0, ""),
			row(10+n+2*leftF, "SorterData", 2, int64(leftPseudo), 3, Null(), 0,
				"r["+strconv.Itoa(leftPseudo)+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(leftOut + i)
			name := left.tab.Columns[left.src[i]].Name
			data = append(data, row(11+n+2*leftF+(n-1-i), "Column", 3, int64(i), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+name))
		}
		data = append(data,
			row(11+2*n+2*leftF, "Yield", 1, 0, 0, Null(), 0, ""),
			row(12+2*n+2*leftF, "SorterNext", 2, int64(10+n+2*leftF), 0, Null(), 0, ""),
			row(13+2*n+2*leftF, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		)
	}
	if leftDirect {
		data = append(data,
			row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "SorterOpen", 3, int64(n+2), 0, Text(compoundKDir(1, desc)), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
				"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+7+n+2*rightF), 0, Null(), 0, ""),
		)
		if right.filter != nil {
			f := right.filter
			data = append(data,
				row(rightStart+4, "Column", 0, int64(f.col), f.tempReg, Null(), 0,
					"r["+strconv.FormatInt(f.tempReg, 10)+"]= cursor 0 column "+strconv.Itoa(f.col)),
				row(rightStart+5, f.opcode, f.litReg, int64(rightStart+6+n+2*rightF), f.tempReg, Text("BINARY-8"), f.p5,
					"if r["+strconv.FormatInt(f.tempReg, 10)+"]"+f.comment+"r["+strconv.FormatInt(f.litReg, 10)+"] goto "+strconv.Itoa(rightStart+6+n+2*rightF)),
			)
		}
		for i := n - 1; i >= 0; i-- {
			c := right.src[i]
			reg := int64(rightPrep + i)
			data = append(data, row(rightStart+4+2*rightF+(n-1-i), "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(rightStart+4+n+2*rightF, "MakeRecord", int64(rightPrep), int64(n), int64(rightRecord), Null(), 0,
				"r["+strconv.Itoa(rightRecord)+"]=mkrec("+compoundRange(rightPrep, n)+")"),
			row(rightStart+5+n+2*rightF, "SorterInsert", 3, int64(rightRecord), int64(rightPrep), Int(int64(n)), 0,
				"key=r["+strconv.Itoa(rightRecord)+"]"),
			row(rightStart+6+n+2*rightF, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+7+n+2*rightF, "OpenPseudo", 4, int64(rightPseudo), int64(n+2), Null(), 0,
				strconv.Itoa(n+2)+" columns in r["+strconv.Itoa(rightPseudo)+"]"),
			row(rightStart+8+n+2*rightF, "SorterSort", 3, int64(rightStart+12+2*n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+9+n+2*rightF, "SorterData", 3, int64(rightPseudo), 4, Null(), 0,
				"r["+strconv.Itoa(rightPseudo)+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(rightOut + i)
			name := right.tab.Columns[right.src[i]].Name
			data = append(data, row(rightStart+10+n+2*rightF+(n-1-i), "Column", 4, int64(i), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+name))
		}
		data = append(data,
			row(rightStart+10+2*n+2*rightF, "Yield", 2, 0, 0, Null(), 0, ""),
			row(rightStart+11+2*n+2*rightF, "SorterNext", 3, int64(rightStart+9+n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+12+2*n+2*rightF, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data,
			row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "Noop", 4, int64(n+2), 0, Null(), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
				"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+6+3*n), 0, Null(), 0, ""),
		)
		for i, f := range right.filters {
			litReg := right.filters[i].litReg
			at := rightStart + 4 + 2*i
			data = append(data,
				row(at, "Column", 0, int64(f.col), int64(rightTemp), Null(), 0,
					"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(f.col)),
				row(at+1, f.opcode, litReg, int64(rightStart+5+3*n), int64(rightTemp), Text("BINARY-8"), f.p5,
					"if r["+strconv.Itoa(rightTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(rightStart+5+3*n)),
			)
		}
		for i, c := range right.src {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+4+2*n+i, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(rightStart+4+3*n, "Yield", 2, 0, 0, Null(), 0, ""),
			row(rightStart+5+3*n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+6+3*n, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		)
	}
	data = append(data,
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+2, "Return", 3, 0, 0, Null(), 0, ""),
		row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
		row(outB+1, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
		row(outB+2, "Return", 4, 0, 0, Null(), 0, ""),
		row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
		row(eofA+1, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofA+2, "Yield", 2, int64(compare+2), 0, Null(), 0, "next-B"),
		row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
		row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
		row(eofB+1, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+2, "Yield", 1, int64(compare+2), 0, Null(), 0, "next-A"),
		row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
		row(eofB+4, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+5, "Yield", 1, int64(eofA+1), 0, Null(), 0, "next-A"),
		row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+7, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofB+8, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+10, "Yield", 1, int64(eofA+2), 0, Null(), 0, "next-A"),
		row(eofB+11, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(compare, "Compare", int64(leftOut), int64(rightOut), 1, Text(compoundKFinalDir(1, desc)), 0,
			"r["+strconv.Itoa(leftOut)+"] <-> r["+strconv.Itoa(rightOut)+"]"),
		row(compare+1, "Jump", int64(eofB+4), int64(eofB+4), int64(eofB+7), Null(), 0, ""),
		row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 2, Text("0"), 1, "usesStmtJournal=0"),
	)
	litAddr := txAddr + 1
	if !leftDirect && left.filter != nil {
		f := left.filter
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	directFilters := left.filters
	if !leftDirect {
		directFilters = right.filters
	}
	for i, f := range directFilters {
		litReg := int64(6 + i)
		if !leftDirect {
			if !rightLocal[i] {
				continue
			}
			litReg = f.litReg
		}
		data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
		litAddr++
	}
	if leftDirect && right.filter != nil && !right.filter.shared {
		f := right.filter
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data
}

// unionAllSingleDirect reports whether one arm pins only its first output column and the
// other arm must sort. The other arm may carry a filter, but it must not be a direct shape.
func unionAllSingleDirect(arms []unionArm, n int) (bool, bool) {
	if n < 2 {
		return false, false
	}
	direct := func(a unionArm) bool {
		return a.filter != nil && len(a.filters) == 0 && a.filter.opcode == "Ne" && a.filter.col == a.src[0]
	}
	directMulti := func(a unionArm) bool {
		if len(a.filters) != n {
			return false
		}
		for i, f := range a.filters {
			if f.opcode != "Ne" || f.col != a.src[i] {
				return false
			}
		}
		return true
	}
	leftDirect, rightDirect := direct(arms[0]), direct(arms[1])
	if leftDirect == rightDirect {
		return false, false
	}
	if leftDirect && directMulti(arms[1]) || rightDirect && directMulti(arms[0]) {
		return false, false
	}
	return leftDirect, true
}

// explainUnionAllOrderSingleMixed builds the UNION ALL ORDER BY shape with one direct
// first-output arm and one sorter arm.
func (db *DB) explainUnionAllOrderSingleMixed(arms []unionArm, n int, desc, leftDirect bool) [][]Value {
	left, right := arms[0], arms[1]
	leftF, rightF := len(left.allFilters()), len(right.allFilters())
	litKey := func(f *armFilter) string {
		return f.litOp + "|" + strconv.FormatInt(f.litP1, 10) + "|" + f.litText
	}
	litRegs := map[string]int64{}
	leftTemp := 5
	leftOut := 7
	leftPrep := 5
	leftRecord, leftPseudo := 0, 0
	rightStart := n + 10
	if !leftDirect {
		leftPrep = 5 + leftF
		if leftF > 0 {
			leftPrep++
		}
		leftRecord, leftPseudo = leftPrep+n+1, leftPrep+n+2
		leftOut = leftPrep + 1
		rightStart = 14 + 2*n + 2*leftF
		for i, f := range left.allFilters() {
			litRegs[litKey(f)] = int64(6 + i)
		}
	} else {
		litRegs[litKey(left.filter)] = 6
	}
	rightTemp := leftPseudo + 1
	if leftDirect {
		rightTemp = leftOut + n
	}
	rightPrep := leftPseudo + 1
	rightLocal := make([]bool, rightF)
	if rightF > 0 {
		local := 0
		for i, f := range right.allFilters() {
			if reg, ok := litRegs[litKey(f)]; ok {
				f.litReg = reg
				f.shared = true
				continue
			}
			rightLocal[i] = true
			f.shared = false
			f.litReg = int64(rightTemp + 1 + local)
			litRegs[litKey(f)] = f.litReg
			local++
		}
		if leftDirect {
			rightPrep = rightTemp + local + 1
		} else {
			rightPrep = rightTemp + local + 1
		}
	} else if leftDirect {
		rightPrep = leftOut + n
	}
	rightRecord, rightPseudo := rightPrep+n+1, rightPrep+n+2
	rightOut := rightPrep + 1
	if !leftDirect {
		rightOut = rightTemp + 1
		if rightF > 0 && !rightLocal[0] {
			rightOut = rightTemp + 1
		} else if rightF > 0 {
			rightOut = rightTemp + 2
		}
	}
	outA := 23 + 3*n + 2*rightF
	if !leftDirect {
		outA = 23 + 3*n + 2*leftF
	}
	outB := outA + 3
	eofA := outB + 3
	eofB := eofA + 4
	compare := eofB + 12
	txAddr := compare + 3
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	outComment := func(base int) string {
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr))}
	if leftDirect {
		data = append(data,
			row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
			row(2, "Noop", 2, int64(n+2), 0, Null(), 0, ""),
			row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
				"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
			row(4, "Rewind", 1, int64(rightStart-1), 0, Null(), 0, ""),
			row(5, "Column", 1, int64(left.filter.col), int64(leftTemp), Null(), 0,
				"r["+strconv.Itoa(leftTemp)+"]= cursor 1 column "+strconv.Itoa(left.filter.col)),
			row(6, left.filter.opcode, 6, int64(8+n), int64(leftTemp), Text("BINARY-8"), left.filter.p5,
				"if r["+strconv.Itoa(leftTemp)+"]"+left.filter.comment+"r[6] goto "+strconv.Itoa(8+n)),
		)
		for i, c := range left.src {
			reg := int64(leftOut + i)
			data = append(data, row(7+i, "Column", 1, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(7+n, "Yield", 1, 0, 0, Null(), 0, ""),
			row(8+n, "Next", 1, 5, 0, Null(), 1, ""),
			row(9+n, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data,
			row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
			row(2, "SorterOpen", 2, int64(n+2), 0, Text(compoundKDir(1, desc)), 0, ""),
			row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
				"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
			row(4, "Rewind", 1, int64(8+n+2*leftF), 0, Null(), 0, ""),
		)
		for i, f := range left.allFilters() {
			litReg := int64(6 + i)
			at := 5 + 2*i
			data = append(data,
				row(at, "Column", 1, int64(f.col), 5, Null(), 0,
					"r[5]= cursor 1 column "+strconv.Itoa(f.col)),
				row(at+1, f.opcode, litReg, int64(7+n+2*leftF), 5, Text("BINARY-8"), f.p5,
					"if r[5]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(7+n+2*leftF)),
			)
		}
		for i := n - 1; i >= 0; i-- {
			c := left.src[i]
			reg := int64(leftPrep + i)
			data = append(data, row(5+2*leftF+(n-1-i), "Column", 1, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(5+n+2*leftF, "MakeRecord", int64(leftPrep), int64(n), int64(leftRecord), Null(), 0,
				"r["+strconv.Itoa(leftRecord)+"]=mkrec("+compoundRange(leftPrep, n)+")"),
			row(6+n+2*leftF, "SorterInsert", 2, int64(leftRecord), int64(leftPrep), Int(int64(n)), 0,
				"key=r["+strconv.Itoa(leftRecord)+"]"),
			row(7+n+2*leftF, "Next", 1, 5, 0, Null(), 1, ""),
			row(8+n+2*leftF, "OpenPseudo", 3, int64(leftPseudo), int64(n+2), Null(), 0,
				strconv.Itoa(n+2)+" columns in r["+strconv.Itoa(leftPseudo)+"]"),
			row(9+n+2*leftF, "SorterSort", 2, int64(13+2*n+2*leftF), 0, Null(), 0, ""),
			row(10+n+2*leftF, "SorterData", 2, int64(leftPseudo), 3, Null(), 0,
				"r["+strconv.Itoa(leftPseudo)+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(leftOut + i)
			name := left.tab.Columns[left.src[i]].Name
			data = append(data, row(11+n+2*leftF+(n-1-i), "Column", 3, int64(i), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+name))
		}
		data = append(data,
			row(11+2*n+2*leftF, "Yield", 1, 0, 0, Null(), 0, ""),
			row(12+2*n+2*leftF, "SorterNext", 2, int64(10+n+2*leftF), 0, Null(), 0, ""),
			row(13+2*n+2*leftF, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		)
	}
	if leftDirect {
		data = append(data,
			row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "SorterOpen", 3, int64(n+2), 0, Text(compoundKDir(1, desc)), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
				"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+7+n+2*rightF), 0, Null(), 0, ""),
		)
		for i, f := range right.allFilters() {
			litReg := f.litReg
			at := rightStart + 4 + 2*i
			data = append(data,
				row(at, "Column", 0, int64(f.col), int64(rightTemp), Null(), 0,
					"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(f.col)),
				row(at+1, f.opcode, litReg, int64(rightStart+6+n+2*rightF), int64(rightTemp), Text("BINARY-8"), f.p5,
					"if r["+strconv.Itoa(rightTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(rightStart+6+n+2*rightF)),
			)
		}
		for i := n - 1; i >= 0; i-- {
			c := right.src[i]
			reg := int64(rightPrep + i)
			data = append(data, row(rightStart+4+2*rightF+(n-1-i), "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(rightStart+4+n+2*rightF, "MakeRecord", int64(rightPrep), int64(n), int64(rightRecord), Null(), 0,
				"r["+strconv.Itoa(rightRecord)+"]=mkrec("+compoundRange(rightPrep, n)+")"),
			row(rightStart+5+n+2*rightF, "SorterInsert", 3, int64(rightRecord), int64(rightPrep), Int(int64(n)), 0,
				"key=r["+strconv.Itoa(rightRecord)+"]"),
			row(rightStart+6+n+2*rightF, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+7+n+2*rightF, "OpenPseudo", 4, int64(rightPseudo), int64(n+2), Null(), 0,
				strconv.Itoa(n+2)+" columns in r["+strconv.Itoa(rightPseudo)+"]"),
			row(rightStart+8+n+2*rightF, "SorterSort", 3, int64(rightStart+12+2*n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+9+n+2*rightF, "SorterData", 3, int64(rightPseudo), 4, Null(), 0,
				"r["+strconv.Itoa(rightPseudo)+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(rightOut + i)
			name := right.tab.Columns[right.src[i]].Name
			data = append(data, row(rightStart+10+n+2*rightF+(n-1-i), "Column", 4, int64(i), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+name))
		}
		data = append(data,
			row(rightStart+10+2*n+2*rightF, "Yield", 2, 0, 0, Null(), 0, ""),
			row(rightStart+11+2*n+2*rightF, "SorterNext", 3, int64(rightStart+9+n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+12+2*n+2*rightF, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data,
			row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "Noop", 4, int64(n+2), 0, Null(), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
				"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+n+8), 0, Null(), 0, ""),
			row(rightStart+4, "Column", 0, int64(right.filter.col), int64(rightTemp), Null(), 0,
				"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(right.filter.col)),
			row(rightStart+5, right.filter.opcode, right.filter.litReg, int64(rightStart+n+7), int64(rightTemp), Text("BINARY-8"), right.filter.p5,
				"if r["+strconv.Itoa(rightTemp)+"]"+right.filter.comment+"r["+strconv.FormatInt(right.filter.litReg, 10)+"] goto "+strconv.Itoa(rightStart+n+7)),
		)
		for i, c := range right.src {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+6+i, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(rightStart+6+n, "Yield", 2, 0, 0, Null(), 0, ""),
			row(rightStart+7+n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+8+n, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		)
	}
	data = append(data,
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+2, "Return", 3, 0, 0, Null(), 0, ""),
		row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
		row(outB+1, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
		row(outB+2, "Return", 4, 0, 0, Null(), 0, ""),
		row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
		row(eofA+1, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofA+2, "Yield", 2, int64(compare+2), 0, Null(), 0, "next-B"),
		row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
		row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
		row(eofB+1, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+2, "Yield", 1, int64(compare+2), 0, Null(), 0, "next-A"),
		row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
		row(eofB+4, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+5, "Yield", 1, int64(eofA+1), 0, Null(), 0, "next-A"),
		row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+7, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofB+8, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+10, "Yield", 1, int64(eofA+2), 0, Null(), 0, "next-A"),
		row(eofB+11, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(compare, "Compare", int64(leftOut), int64(rightOut), 1, Text(compoundKFinalDir(1, desc)), 0,
			"r["+strconv.Itoa(leftOut)+"] <-> r["+strconv.Itoa(rightOut)+"]"),
		row(compare+1, "Jump", int64(eofB+4), int64(eofB+4), int64(eofB+7), Null(), 0, ""),
		row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 2, Text("0"), 1, "usesStmtJournal=0"),
	)
	litAddr := txAddr + 1
	if leftDirect {
		f := left.filter
		data = append(data, row(litAddr, f.litOp, f.litP1, 6, 0, f.litP4, 0, "r[6]="+f.litText))
		litAddr++
	} else {
		for i, f := range left.allFilters() {
			if f.shared {
				continue
			}
			litReg := int64(6 + i)
			data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
				"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
			litAddr++
		}
	}
	if !leftDirect && right.filter != nil && !right.filter.shared {
		f := right.filter
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	if leftDirect {
		for _, f := range right.allFilters() {
			if f.shared {
				continue
			}
			litReg := f.litReg
			data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
				"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
			litAddr++
		}
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data
}

// unionAllDirectFirst reports whether both arms pin their first output column with one
// equality. Both arms then scan directly, because the first output is constant.
func unionAllDirectFirst(arms []unionArm, n int) bool {
	if n < 2 {
		return false
	}
	for _, a := range arms {
		if a.filter == nil || len(a.filters) != 0 || a.filter.opcode != "Ne" || a.filter.col != a.src[0] {
			return false
		}
	}
	return true
}

// explainUnionAllOrderDirectFirst builds the direct two-arm merge where both arms pin only
// their first output column.
func (db *DB) explainUnionAllOrderDirectFirst(arms []unionArm, n int, desc bool) [][]Value {
	left, right := arms[0], arms[1]
	leftLit, rightLit := int64(6), int64(0)
	leftOut := 7
	rightTemp := leftOut + n
	shared := left.filter.litOp == right.filter.litOp && left.filter.litP1 == right.filter.litP1 &&
		left.filter.litText == right.filter.litText
	rightOut := rightTemp + 2
	if shared {
		rightLit = leftLit
		rightOut = rightTemp + 1
	} else {
		rightLit = int64(rightTemp + 1)
	}
	rightStart := n + 10
	outA := 2*n + 19
	outB := outA + 3
	eofA := outB + 3
	eofB := eofA + 4
	compare := eofB + 12
	txAddr := compare + 3
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	outComment := func(base int) string {
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
		row(2, "Noop", 2, int64(n+2), 0, Null(), 0, ""),
		row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
			"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
		row(4, "Rewind", 1, int64(rightStart-1), 0, Null(), 0, ""),
		row(5, "Column", 1, int64(left.filter.col), 5, Null(), 0,
			"r[5]= cursor 1 column "+strconv.Itoa(left.filter.col)),
		row(6, left.filter.opcode, leftLit, int64(8+n), 5, Text("BINARY-8"), left.filter.p5,
			"if r[5]"+left.filter.comment+"r["+strconv.FormatInt(leftLit, 10)+"] goto "+strconv.Itoa(8+n)),
	}
	for i, c := range left.src {
		reg := int64(leftOut + i)
		data = append(data, row(7+i, "Column", 1, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(7+n, "Yield", 1, 0, 0, Null(), 0, ""),
		row(8+n, "Next", 1, 5, 0, Null(), 1, ""),
		row(9+n, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
		row(rightStart+1, "Noop", 3, int64(n+2), 0, Null(), 0, ""),
		row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
			"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
		row(rightStart+3, "Rewind", 0, int64(rightStart+n+8), 0, Null(), 0, ""),
		row(rightStart+4, "Column", 0, int64(right.filter.col), int64(rightTemp), Null(), 0,
			"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(right.filter.col)),
		row(rightStart+5, right.filter.opcode, rightLit, int64(rightStart+n+7), int64(rightTemp), Text("BINARY-8"), right.filter.p5,
			"if r["+strconv.Itoa(rightTemp)+"]"+right.filter.comment+"r["+strconv.FormatInt(rightLit, 10)+"] goto "+strconv.Itoa(rightStart+n+7)),
	)
	for i, c := range right.src {
		reg := int64(rightOut + i)
		data = append(data, row(rightStart+6+i, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(rightStart+6+n, "Yield", 2, 0, 0, Null(), 0, ""),
		row(rightStart+7+n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
		row(rightStart+8+n, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+2, "Return", 3, 0, 0, Null(), 0, ""),
		row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
		row(outB+1, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
		row(outB+2, "Return", 4, 0, 0, Null(), 0, ""),
		row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
		row(eofA+1, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofA+2, "Yield", 2, int64(compare+2), 0, Null(), 0, "next-B"),
		row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
		row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
		row(eofB+1, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+2, "Yield", 1, int64(compare+2), 0, Null(), 0, "next-A"),
		row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
		row(eofB+4, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+5, "Yield", 1, int64(eofA+1), 0, Null(), 0, "next-A"),
		row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+7, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofB+8, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+10, "Yield", 1, int64(eofA+2), 0, Null(), 0, "next-A"),
		row(eofB+11, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(compare, "Compare", int64(leftOut), int64(rightOut), 1, Text(compoundKFinalDir(1, desc)), 0,
			"r["+strconv.Itoa(leftOut)+"] <-> r["+strconv.Itoa(rightOut)+"]"),
		row(compare+1, "Jump", int64(eofB+4), int64(eofB+4), int64(eofB+7), Null(), 0, ""),
		row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 2, Text("0"), 1, "usesStmtJournal=0"),
	)
	litAddr := txAddr + 1
	data = append(data,
		row(litAddr, left.filter.litOp, left.filter.litP1, leftLit, 0, left.filter.litP4, 0,
			"r["+strconv.FormatInt(leftLit, 10)+"]="+left.filter.litText))
	litAddr++
	if !shared {
		data = append(data, row(litAddr, right.filter.litOp, right.filter.litP1, rightLit, 0, right.filter.litP4, 0,
			"r["+strconv.FormatInt(rightLit, 10)+"]="+right.filter.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data
}

// unionAllDirectSingle reports whether one arm pins every output column and the other arm
// pins the first output column. Both arms then scan directly, because the first output is
// constant in the second arm and the ORDER BY only needs that column.
func unionAllDirectSingle(arms []unionArm, n int) (bool, bool) {
	if n < 2 {
		return false, false
	}
	directMulti := func(a unionArm) bool {
		if len(a.filters) != n {
			return false
		}
		for i, f := range a.filters {
			if f.opcode != "Ne" || f.col != a.src[i] {
				return false
			}
		}
		return true
	}
	directSingle := func(a unionArm) bool {
		return a.filter != nil && len(a.filters) == 0 && a.filter.opcode == "Ne" && a.filter.col == a.src[0]
	}
	leftMulti, rightMulti := directMulti(arms[0]), directMulti(arms[1])
	leftSingle, rightSingle := directSingle(arms[0]), directSingle(arms[1])
	if leftMulti && rightSingle {
		return true, true
	}
	if rightMulti && leftSingle {
		return false, true
	}
	return false, false
}

// explainUnionAllOrderDirectSingle builds the direct two-arm merge where one arm pins every
// output column and the other pins the first output column.
func (db *DB) explainUnionAllOrderDirectSingle(arms []unionArm, n int, desc, leftMulti bool) [][]Value {
	left, right := arms[0], arms[1]
	leftTemp, leftLitBase := 5, 6
	leftOut := 6 + n
	rightTemp := leftOut + n
	if !leftMulti {
		leftOut = 7
		rightTemp = leftOut + n
	}
	litKey := func(f *armFilter) string {
		return f.litOp + "|" + strconv.FormatInt(f.litP1, 10) + "|" + f.litText
	}
	litRegs := map[string]int64{}
	leftFilters := left.filters
	if !leftMulti {
		leftFilters = []*armFilter{left.filter}
	}
	for i, f := range leftFilters {
		litRegs[litKey(f)] = int64(leftLitBase + i)
	}
	rightFilters := right.filters
	if leftMulti {
		rightFilters = []*armFilter{right.filter}
	}
	rightLitRegs := make([]int64, len(rightFilters))
	rightLocal := make([]bool, len(rightFilters))
	local := 0
	for i, f := range rightFilters {
		if reg, ok := litRegs[litKey(f)]; ok {
			rightLitRegs[i] = reg
			continue
		}
		reg := int64(rightTemp + 1 + local)
		rightLitRegs[i] = reg
		rightLocal[i] = true
		litRegs[litKey(f)] = reg
		local++
	}
	rightOut := rightTemp + 1 + local
	rightStart := 3*n + 8
	if !leftMulti {
		rightStart = n + 10
	}
	outA := rightStart + n + 9
	if !leftMulti {
		outA = rightStart + 3*n + 7
	}
	outB := outA + 3
	eofA := outB + 3
	eofB := eofA + 4
	compare := eofB + 12
	txAddr := compare + 3
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	outComment := func(base int) string {
		if n == 1 {
			return "output=r[" + strconv.Itoa(base) + "]"
		}
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr))}
	// Left arm.
	leftSingle := !leftMulti
	data = append(data,
		row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
		row(2, "Noop", 2, int64(n+2), 0, Null(), 0, ""),
		row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
			"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
	)
	if leftSingle {
		data = append(data,
			row(4, "Rewind", 1, int64(rightStart-1), 0, Null(), 0, ""),
			row(5, "Column", 1, int64(leftFilters[0].col), int64(leftTemp), Null(), 0,
				"r["+strconv.Itoa(leftTemp)+"]= cursor 1 column "+strconv.Itoa(leftFilters[0].col)),
			row(6, leftFilters[0].opcode, int64(leftLitBase), int64(8+n), int64(leftTemp), Text("BINARY-8"), leftFilters[0].p5,
				"if r["+strconv.Itoa(leftTemp)+"]"+leftFilters[0].comment+"r["+strconv.Itoa(leftLitBase)+"] goto "+strconv.Itoa(8+n)),
		)
		for i, c := range left.src {
			reg := int64(leftOut + i)
			data = append(data, row(7+i, "Column", 1, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(7+n, "Yield", 1, 0, 0, Null(), 0, ""),
			row(8+n, "Next", 1, 5, 0, Null(), 1, ""),
			row(9+n, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data, row(4, "Rewind", 1, int64(rightStart-1), 0, Null(), 0, ""))
		for i, f := range leftFilters {
			litReg := int64(leftLitBase + i)
			at := 5 + 2*i
			data = append(data,
				row(at, "Column", 1, int64(f.col), int64(leftTemp), Null(), 0,
					"r["+strconv.Itoa(leftTemp)+"]= cursor 1 column "+strconv.Itoa(f.col)),
				row(at+1, f.opcode, litReg, int64(6+3*n), int64(leftTemp), Text("BINARY-8"), f.p5,
					"if r["+strconv.Itoa(leftTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(6+3*n)),
			)
		}
		for i, c := range left.src {
			reg := int64(leftOut + i)
			data = append(data, row(5+2*n+i, "Column", 1, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(5+3*n, "Yield", 1, 0, 0, Null(), 0, ""),
			row(6+3*n, "Next", 1, 5, 0, Null(), 1, ""),
			row(7+3*n, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		)
	}
	// Right arm.
	data = append(data,
		row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
		row(rightStart+1, "Noop", 3, int64(n+2), 0, Null(), 0, ""),
		row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
			"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
	)
	if leftMulti {
		// The right arm has one predicate on its first output column.
		f := right.filter
		litReg := rightLitRegs[0]
		data = append(data,
			row(rightStart+3, "Rewind", 0, int64(rightStart+n+8), 0, Null(), 0, ""),
			row(rightStart+4, "Column", 0, int64(f.col), int64(rightTemp), Null(), 0,
				"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(f.col)),
			row(rightStart+5, f.opcode, litReg, int64(rightStart+n+7), int64(rightTemp), Text("BINARY-8"), f.p5,
				"if r["+strconv.Itoa(rightTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(rightStart+n+7)),
		)
		for i, c := range right.src {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+6+i, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(rightStart+6+n, "Yield", 2, 0, 0, Null(), 0, ""),
			row(rightStart+7+n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+8+n, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data, row(rightStart+3, "Rewind", 0, int64(rightStart+6+3*n), 0, Null(), 0, ""))
		for i, f := range rightFilters {
			litReg := rightLitRegs[i]
			at := rightStart + 4 + 2*i
			data = append(data,
				row(at, "Column", 0, int64(f.col), int64(rightTemp), Null(), 0,
					"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(f.col)),
				row(at+1, f.opcode, litReg, int64(rightStart+5+3*n), int64(rightTemp), Text("BINARY-8"), f.p5,
					"if r["+strconv.Itoa(rightTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(rightStart+5+3*n)),
			)
		}
		for i, c := range right.src {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+4+2*n+i, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(rightStart+4+3*n, "Yield", 2, 0, 0, Null(), 0, ""),
			row(rightStart+5+3*n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+6+3*n, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		)
	}
	data = append(data,
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+2, "Return", 3, 0, 0, Null(), 0, ""),
		row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
		row(outB+1, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
		row(outB+2, "Return", 4, 0, 0, Null(), 0, ""),
		row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
		row(eofA+1, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofA+2, "Yield", 2, int64(compare+2), 0, Null(), 0, "next-B"),
		row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
		row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
		row(eofB+1, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+2, "Yield", 1, int64(compare+2), 0, Null(), 0, "next-A"),
		row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
		row(eofB+4, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+5, "Yield", 1, int64(eofA+1), 0, Null(), 0, "next-A"),
		row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+7, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofB+8, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+10, "Yield", 1, int64(eofA+2), 0, Null(), 0, "next-A"),
		row(eofB+11, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(compare, "Compare", int64(leftOut), int64(rightOut), 1, Text(compoundKFinalDir(1, desc)), 0,
			"r["+strconv.Itoa(leftOut)+"] <-> r["+strconv.Itoa(rightOut)+"]"),
		row(compare+1, "Jump", int64(eofB+4), int64(eofB+4), int64(eofB+7), Null(), 0, ""),
		row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 2, Text("0"), 1, "usesStmtJournal=0"),
	)
	litAddr := txAddr + 1
	// The left arm's literals come first.
	if leftMulti {
		for i, f := range leftFilters {
			litReg := int64(leftLitBase + i)
			data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
				"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
			litAddr++
		}
	} else {
		f := left.filter
		data = append(data, row(litAddr, f.litOp, f.litP1, int64(leftLitBase), 0, f.litP4, 0,
			"r["+strconv.Itoa(leftLitBase)+"]="+f.litText))
		litAddr++
	}
	for i, f := range rightFilters {
		if !rightLocal[i] {
			continue
		}
		litReg := rightLitRegs[i]
		data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data
}

// explainUnionAllOrderDirectMulti builds the direct two-arm merge used when every output
// column is pinned by an equality. The literals are shared when both arms use the same values.
func (db *DB) explainUnionAllOrderDirectMulti(arms []unionArm, n int, desc bool) [][]Value {
	left, right := arms[0], arms[1]
	leftTemp, leftLitBase := 5, 6
	leftOut := 6 + n
	rightTemp := leftOut + n
	litKey := func(f *armFilter) string {
		return f.litOp + "|" + strconv.FormatInt(f.litP1, 10) + "|" + f.litText
	}
	litRegs := map[string]int64{}
	for i, f := range left.filters {
		litRegs[litKey(f)] = int64(leftLitBase + i)
	}
	rightLitRegs := make([]int64, n)
	rightLocal := make([]bool, n)
	local := 0
	for i, f := range right.filters {
		if reg, ok := litRegs[litKey(f)]; ok {
			rightLitRegs[i] = reg
			continue
		}
		reg := int64(rightTemp + 1 + local)
		rightLitRegs[i] = reg
		rightLocal[i] = true
		litRegs[litKey(f)] = reg
		local++
	}
	rightOut := rightTemp + 1 + local
	rightStart := 8 + 3*n
	outA := 15 + 6*n
	outB := outA + 3
	eofA := outB + 3
	eofB := eofA + 4
	compare := eofB + 12
	txAddr := compare + 3
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	outComment := func(base int) string {
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr))}
	// Left arm.
	data = append(data,
		row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
		row(2, "Noop", 2, int64(n+2), 0, Null(), 0, ""),
		row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
			"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
		row(4, "Rewind", 1, int64(rightStart-1), 0, Null(), 0, ""),
	)
	for i, f := range left.filters {
		litReg := int64(leftLitBase + i)
		at := 5 + 2*i
		data = append(data,
			row(at, "Column", 1, int64(f.col), int64(leftTemp), Null(), 0,
				"r["+strconv.Itoa(leftTemp)+"]= cursor 1 column "+strconv.Itoa(f.col)),
			row(at+1, f.opcode, litReg, int64(6+3*n), int64(leftTemp), Text("BINARY-8"), f.p5,
				"if r["+strconv.Itoa(leftTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(6+3*n)),
		)
	}
	for i, c := range left.src {
		reg := int64(leftOut + i)
		data = append(data, row(5+2*n+i, "Column", 1, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(5+3*n, "Yield", 1, 0, 0, Null(), 0, ""),
		row(6+3*n, "Next", 1, 5, 0, Null(), 1, ""),
		row(7+3*n, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
	)
	// Right arm.
	data = append(data,
		row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
		row(rightStart+1, "Noop", 3, int64(n+2), 0, Null(), 0, ""),
		row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
			"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
		row(rightStart+3, "Rewind", 0, int64(rightStart+6+3*n), 0, Null(), 0, ""),
	)
	for i, f := range right.filters {
		litReg := rightLitRegs[i]
		at := rightStart + 4 + 2*i
		data = append(data,
			row(at, "Column", 0, int64(f.col), int64(rightTemp), Null(), 0,
				"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(f.col)),
			row(at+1, f.opcode, litReg, int64(rightStart+5+3*n), int64(rightTemp), Text("BINARY-8"), f.p5,
				"if r["+strconv.Itoa(rightTemp)+"]"+f.comment+"r["+strconv.FormatInt(litReg, 10)+"] goto "+strconv.Itoa(rightStart+5+3*n)),
		)
	}
	for i, c := range right.src {
		reg := int64(rightOut + i)
		data = append(data, row(rightStart+4+2*n+i, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(rightStart+4+3*n, "Yield", 2, 0, 0, Null(), 0, ""),
		row(rightStart+5+3*n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
		row(rightStart+6+3*n, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+2, "Return", 3, 0, 0, Null(), 0, ""),
		row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
		row(outB+1, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
		row(outB+2, "Return", 4, 0, 0, Null(), 0, ""),
		row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
		row(eofA+1, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofA+2, "Yield", 2, int64(compare+2), 0, Null(), 0, "next-B"),
		row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
		row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
		row(eofB+1, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+2, "Yield", 1, int64(compare+2), 0, Null(), 0, "next-A"),
		row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
		row(eofB+4, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+5, "Yield", 1, int64(eofA+1), 0, Null(), 0, "next-A"),
		row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+7, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofB+8, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+10, "Yield", 1, int64(eofA+2), 0, Null(), 0, "next-A"),
		row(eofB+11, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(compare, "Compare", int64(leftOut), int64(rightOut), 1, Text(compoundKFinalDir(1, desc)), 0,
			"r["+strconv.Itoa(leftOut)+"] <-> r["+strconv.Itoa(rightOut)+"]"),
		row(compare+1, "Jump", int64(eofB+4), int64(eofB+4), int64(eofB+7), Null(), 0, ""),
		row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 2, Text("0"), 1, "usesStmtJournal=0"),
	)
	litAddr := txAddr + 1
	for i, f := range left.filters {
		litReg := int64(leftLitBase + i)
		data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
		litAddr++
	}
	for i, f := range right.filters {
		if !rightLocal[i] {
			continue
		}
		litReg := rightLitRegs[i]
		data = append(data, row(litAddr, f.litOp, f.litP1, litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data
}

// explainUnionAllOrder builds the instruction list for UNION ALL ... ORDER BY on the first
// output column. Each arm sorts its rows, and a merge coroutine emits the two sorted streams in
// order. Ties do not need a deterministic order, so the merge compares only the first column.
func (db *DB) explainUnionAllOrder(arms []unionArm, n int, desc bool) [][]Value {
	left, right := arms[0], arms[1]
	leftDirect := n == 1 && left.filter != nil && left.filter.opcode == "Ne" && left.filter.col == left.src[0]
	rightDirect := n == 1 && right.filter != nil && right.filter.opcode == "Ne" && right.filter.col == right.src[0]
	leftF, rightF := 0, 0
	if left.filter != nil {
		leftF = 1
	}
	if right.filter != nil {
		rightF = 1
	}
	leftPrep, leftOut := 5, 6+2*leftF
	leftRecord, leftPseudo := leftPrep+n+1+2*leftF, leftPrep+n+2+2*leftF
	if leftDirect {
		leftOut = 7
		left.filter.tempReg, left.filter.litReg = 5, 6
	} else if left.filter != nil {
		left.filter.tempReg, left.filter.litReg = 5, 6
	}
	rightPrep, rightOut := 8+n+2*(leftF+rightF), 9+n+2*(leftF+rightF)
	rightRecord, rightPseudo := rightPrep+n+1, rightPrep+n+2
	rightStart := 14 + 2*n + 2*leftF
	if leftDirect {
		rightStart = n + 10
	}
	outA := 27 + 4*n + 2*(leftF+rightF)
	switch {
	case leftDirect && rightDirect:
		outA = 19 + 2*n
	case leftDirect:
		outA = 23 + 3*n + 2*rightF
	case rightDirect:
		outA = 23 + 3*n + 2*leftF
	}
	if rightDirect {
		base := leftPseudo
		if leftDirect {
			base = leftOut
		}
		right.filter.tempReg = int64(base + 1)
		right.filter.litReg = int64(base + 2)
		rightOut = base + 3
		rightPrep, rightRecord, rightPseudo = 0, 0, 0
	} else {
		if leftDirect {
			rightPrep = leftOut + 1 + 2*rightF
			rightRecord = rightPrep + n + 1
			rightPseudo = rightRecord + 1
			rightOut = rightPrep + 1
		}
		if right.filter != nil {
			right.filter.tempReg = int64(rightPrep - 2)
			right.filter.litReg = int64(rightPrep - 1)
		}
	}
	outB := outA + 3
	eofA := outB + 3
	eofB := eofA + 4
	compare := eofB + 12
	txAddr := compare + 3
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	outComment := func(base int) string {
		if n == 1 {
			return "output=r[" + strconv.Itoa(base) + "]"
		}
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr))}
	// Left arm.
	if leftDirect {
		f := left.filter
		data = append(data,
			row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
			row(2, "Noop", 2, int64(n+2), 0, Null(), 0, ""),
			row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
				"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
			row(4, "Rewind", 1, int64(rightStart-1), 0, Null(), 0, ""),
			row(5, "Column", 1, int64(f.col), f.tempReg, Null(), 0,
				"r["+strconv.FormatInt(f.tempReg, 10)+"]= cursor 1 column "+strconv.Itoa(f.col)),
			row(6, f.opcode, f.litReg, int64(1+n+7), f.tempReg, Text("BINARY-8"), f.p5,
				"if r["+strconv.FormatInt(f.tempReg, 10)+"]"+f.comment+"r["+strconv.FormatInt(f.litReg, 10)+"] goto "+strconv.Itoa(1+n+7)),
		)
		for i, c := range left.src {
			reg := int64(leftOut + i)
			data = append(data, row(7+i, "Column", 1, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(7+n, "Yield", 1, 0, 0, Null(), 0, ""),
			row(8+n, "Next", 1, 5, 0, Null(), 1, ""),
			row(9+n, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data,
			row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
			row(2, "SorterOpen", 2, int64(n+2), 0, Text(compoundKDir(1, desc)), 0, ""),
			row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
				"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
			row(4, "Rewind", 1, int64(8+n+2*leftF), 0, Null(), 0, ""),
		)
		if left.filter != nil {
			f := left.filter
			data = append(data,
				row(5, "Column", 1, int64(f.col), f.tempReg, Null(), 0,
					"r["+strconv.FormatInt(f.tempReg, 10)+"]= cursor 1 column "+strconv.Itoa(f.col)),
				row(6, f.opcode, f.litReg, int64(7+n+2*leftF), f.tempReg, Text("BINARY-8"), f.p5,
					"if r["+strconv.FormatInt(f.tempReg, 10)+"]"+f.comment+"r["+strconv.FormatInt(f.litReg, 10)+"] goto "+strconv.Itoa(7+n+2*leftF)),
			)
		}
		for i := n - 1; i >= 0; i-- {
			c := left.src[i]
			reg := int64(leftPrep + 2*leftF + i)
			data = append(data, row(5+2*leftF+(n-1-i), "Column", 1, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(5+n+2*leftF, "MakeRecord", int64(leftPrep+2*leftF), int64(n), int64(leftRecord), Null(), 0,
				"r["+strconv.Itoa(leftRecord)+"]=mkrec("+compoundRange(leftPrep+2*leftF, n)+")"),
			row(6+n+2*leftF, "SorterInsert", 2, int64(leftRecord), int64(leftPrep+2*leftF), Int(int64(n)), 0,
				"key=r["+strconv.Itoa(leftRecord)+"]"),
			row(7+n+2*leftF, "Next", 1, 5, 0, Null(), 1, ""),
			row(8+n+2*leftF, "OpenPseudo", 3, int64(leftPseudo), int64(n+2), Null(), 0,
				strconv.Itoa(n+2)+" columns in r["+strconv.Itoa(leftPseudo)+"]"),
			row(9+n+2*leftF, "SorterSort", 2, int64(13+2*n+2*leftF), 0, Null(), 0, ""),
			row(10+n+2*leftF, "SorterData", 2, int64(leftPseudo), 3, Null(), 0,
				"r["+strconv.Itoa(leftPseudo)+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(leftOut + i)
			name := left.tab.Columns[left.src[i]].Name
			data = append(data, row(11+n+2*leftF+(n-1-i), "Column", 3, int64(i), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+name))
		}
		data = append(data,
			row(11+2*n+2*leftF, "Yield", 1, 0, 0, Null(), 0, ""),
			row(12+2*n+2*leftF, "SorterNext", 2, int64(10+n+2*leftF), 0, Null(), 0, ""),
			row(13+2*n+2*leftF, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		)
	}
	// Right arm.
	sorterCur, pseudoCur := int64(4), int64(5)
	if leftDirect {
		sorterCur, pseudoCur = 3, 4
	}
	if rightDirect {
		f := right.filter
		noop := int64(4)
		if leftDirect {
			noop = 3
		}
		data = append(data,
			row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "Noop", noop, int64(n+2), 0, Null(), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
				"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+n+8), 0, Null(), 0, ""),
			row(rightStart+4, "Column", 0, int64(f.col), f.tempReg, Null(), 0,
				"r["+strconv.FormatInt(f.tempReg, 10)+"]= cursor 0 column "+strconv.Itoa(f.col)),
			row(rightStart+5, f.opcode, f.litReg, int64(rightStart+n+7), f.tempReg, Text("BINARY-8"), f.p5,
				"if r["+strconv.FormatInt(f.tempReg, 10)+"]"+f.comment+"r["+strconv.FormatInt(f.litReg, 10)+"] goto "+strconv.Itoa(rightStart+n+7)),
		)
		for i, c := range right.src {
			reg := int64(rightOut + i)
			data = append(data, row(rightStart+6+i, "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(rightStart+6+n, "Yield", 2, 0, 0, Null(), 0, ""),
			row(rightStart+7+n, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+8+n, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		)
	} else {
		data = append(data,
			row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
			row(rightStart+1, "SorterOpen", sorterCur, int64(n+2), 0, Text(compoundKDir(1, desc)), 0, ""),
			row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
				"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
			row(rightStart+3, "Rewind", 0, int64(rightStart+7+n+2*rightF), 0, Null(), 0, ""),
		)
		if right.filter != nil {
			f := right.filter
			data = append(data,
				row(rightStart+4, "Column", 0, int64(f.col), f.tempReg, Null(), 0,
					"r["+strconv.FormatInt(f.tempReg, 10)+"]= cursor 0 column "+strconv.Itoa(f.col)),
				row(rightStart+5, f.opcode, f.litReg, int64(rightStart+6+n+2*rightF), f.tempReg, Text("BINARY-8"), f.p5,
					"if r["+strconv.FormatInt(f.tempReg, 10)+"]"+f.comment+"r["+strconv.FormatInt(f.litReg, 10)+"] goto "+strconv.Itoa(rightStart+6+n+2*rightF)),
			)
		}
		for i := n - 1; i >= 0; i-- {
			c := right.src[i]
			reg := int64(rightPrep + i)
			data = append(data, row(rightStart+4+2*rightF+(n-1-i), "Column", 0, int64(c), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
		}
		data = append(data,
			row(rightStart+4+n+2*rightF, "MakeRecord", int64(rightPrep), int64(n), int64(rightRecord), Null(), 0,
				"r["+strconv.Itoa(rightRecord)+"]=mkrec("+compoundRange(rightPrep, n)+")"),
			row(rightStart+5+n+2*rightF, "SorterInsert", sorterCur, int64(rightRecord), int64(rightPrep), Int(int64(n)), 0,
				"key=r["+strconv.Itoa(rightRecord)+"]"),
			row(rightStart+6+n+2*rightF, "Next", 0, int64(rightStart+4), 0, Null(), 1, ""),
			row(rightStart+7+n+2*rightF, "OpenPseudo", pseudoCur, int64(rightPseudo), int64(n+2), Null(), 0,
				strconv.Itoa(n+2)+" columns in r["+strconv.Itoa(rightPseudo)+"]"),
			row(rightStart+8+n+2*rightF, "SorterSort", sorterCur, int64(rightStart+12+2*n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+9+n+2*rightF, "SorterData", sorterCur, int64(rightPseudo), pseudoCur, Null(), 0,
				"r["+strconv.Itoa(rightPseudo)+"]=data"),
		)
		for i := n - 1; i >= 0; i-- {
			reg := int64(rightOut + i)
			name := right.tab.Columns[right.src[i]].Name
			data = append(data, row(rightStart+10+n+2*rightF+(n-1-i), "Column", pseudoCur, int64(i), reg, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+name))
		}
		data = append(data,
			row(rightStart+10+2*n+2*rightF, "Yield", 2, 0, 0, Null(), 0, ""),
			row(rightStart+11+2*n+2*rightF, "SorterNext", sorterCur, int64(rightStart+9+n+2*rightF), 0, Null(), 0, ""),
			row(rightStart+12+2*n+2*rightF, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		)
	}
	data = append(data,
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+2, "Return", 3, 0, 0, Null(), 0, ""),
		row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
		row(outB+1, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
		row(outB+2, "Return", 4, 0, 0, Null(), 0, ""),
		row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
		row(eofA+1, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofA+2, "Yield", 2, int64(compare+2), 0, Null(), 0, "next-B"),
		row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
		row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
		row(eofB+1, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+2, "Yield", 1, int64(compare+2), 0, Null(), 0, "next-A"),
		row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
		row(eofB+4, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+5, "Yield", 1, int64(eofA+1), 0, Null(), 0, "next-A"),
		row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+7, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofB+8, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+10, "Yield", 1, int64(eofA+2), 0, Null(), 0, "next-A"),
		row(eofB+11, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(compare, "Compare", int64(leftOut), int64(rightOut), 1, Text(compoundKFinalDir(1, desc)), 0,
			"r["+strconv.Itoa(leftOut)+"] <-> r["+strconv.Itoa(rightOut)+"]"),
		row(compare+1, "Jump", int64(eofB+4), int64(eofB+4), int64(eofB+7), Null(), 0, ""),
		row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 2, Text("0"), 1, "usesStmtJournal=0"),
	)
	litAddr := txAddr + 1
	for _, f := range []*armFilter{left.filter, right.filter} {
		if f == nil {
			continue
		}
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data
}

func (db *DB) explainUnionAllOrderRowid(arms []unionArm, n int, desc bool) [][]Value {
	left, right := arms[0], arms[1]
	leftF, rightF := 0, 0
	if left.filter != nil {
		leftF = 1
	}
	if right.filter != nil {
		rightF = 1
	}
	leftOut, rightOut := 5+2*leftF, 5+n+2*(leftF+rightF)
	rightStart := 8 + n + 2*leftF
	outA := 15 + 2*n + 2*(leftF+rightF)
	leftTemp, leftLit := 5, 6
	rightTemp, rightLit := rightOut-2, rightOut-1
	outB := outA + 3
	eofA := outB + 3
	eofB := eofA + 4
	compare := eofB + 12
	txAddr := compare + 3
	scan, next := "Rewind", "Next"
	if desc {
		scan, next = "Last", "Prev"
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	outComment := func(base int) string {
		if n == 1 {
			return "output=r[" + strconv.Itoa(base) + "]"
		}
		return "output=r[" + strconv.Itoa(base) + ".." + strconv.Itoa(base+n-1) + "]"
	}
	data := [][]Value{row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr))}
	// The left coroutine starts at 1 and the right at rightStart. InitCoroutine P2 for the left
	// points at the right coroutine.
	data = append(data,
		row(1, "InitCoroutine", 1, int64(rightStart), 2, Null(), 0, "SUBR: next-A"),
		row(2, "Noop", 2, int64(n+2), 0, Null(), 0, ""),
		row(3, "OpenRead", 1, int64(left.tab.RootPage), 0, Text(strconv.Itoa(left.wide)), 0,
			"root="+strconv.Itoa(int(left.tab.RootPage))+" iDb=0; "+left.tab.Name),
		row(4, scan, 1, int64(7+n+2*leftF), 0, Null(), 0, ""),
	)
	if left.filter != nil {
		left.filter.tempReg, left.filter.litReg = int64(leftTemp), int64(leftLit)
		nextAddr := int64(6 + n + 2*leftF)
		data = append(data,
			row(5, "Column", 1, int64(left.filter.col), int64(leftTemp), Null(), 0,
				"r["+strconv.Itoa(leftTemp)+"]= cursor 1 column "+strconv.Itoa(left.filter.col)),
			row(6, left.filter.opcode, int64(leftLit), nextAddr, int64(leftTemp), Text("BINARY-8"), left.filter.p5,
				"if r["+strconv.Itoa(leftTemp)+"]"+left.filter.comment+"r["+strconv.Itoa(leftLit)+"] goto "+strconv.FormatInt(nextAddr, 10)),
		)
	}
	for i, c := range left.src {
		reg := int64(leftOut + i)
		at := 5 + 2*leftF + i
		if c == left.tab.RowidAlias {
			data = append(data, row(at, "Rowid", 1, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+left.tab.Name+".rowid"))
			continue
		}
		data = append(data, row(at, "Column", 1, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(5+n+2*leftF, "Yield", 1, 0, 0, Null(), 0, ""),
		row(6+n+2*leftF, next, 1, 5, 0, Null(), 1, ""),
		row(7+n+2*leftF, "EndCoroutine", 1, 0, 0, Null(), 0, ""),
		row(rightStart, "InitCoroutine", 2, int64(compare-2), int64(rightStart+1), Null(), 0, "SUBR: next-B"),
		row(rightStart+1, "Noop", 3, int64(n+2), 0, Null(), 0, ""),
		row(rightStart+2, "OpenRead", 0, int64(right.tab.RootPage), 0, Text(strconv.Itoa(right.wide)), 0,
			"root="+strconv.Itoa(int(right.tab.RootPage))+" iDb=0; "+right.tab.Name),
		row(rightStart+3, scan, 0, int64(rightStart+6+n+2*rightF), 0, Null(), 0, ""),
	)
	if right.filter != nil {
		right.filter.tempReg, right.filter.litReg = int64(rightTemp), int64(rightLit)
		nextAddr := int64(rightStart + 5 + n + 2*rightF)
		data = append(data,
			row(rightStart+4, "Column", 0, int64(right.filter.col), int64(rightTemp), Null(), 0,
				"r["+strconv.Itoa(rightTemp)+"]= cursor 0 column "+strconv.Itoa(right.filter.col)),
			row(rightStart+5, right.filter.opcode, int64(rightLit), nextAddr, int64(rightTemp), Text("BINARY-8"), right.filter.p5,
				"if r["+strconv.Itoa(rightTemp)+"]"+right.filter.comment+"r["+strconv.Itoa(rightLit)+"] goto "+strconv.FormatInt(nextAddr, 10)),
		)
	}
	for i, c := range right.src {
		reg := int64(rightOut + i)
		at := rightStart + 4 + 2*rightF + i
		if c == right.tab.RowidAlias {
			data = append(data, row(at, "Rowid", 0, reg, 0, Null(), 0,
				"r["+strconv.FormatInt(reg, 10)+"]="+right.tab.Name+".rowid"))
			continue
		}
		data = append(data, row(at, "Column", 0, int64(c), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 0 column "+strconv.Itoa(c)))
	}
	data = append(data,
		row(rightStart+4+n+2*rightF, "Yield", 2, 0, 0, Null(), 0, ""),
		row(rightStart+5+n+2*rightF, next, 0, int64(rightStart+4), 0, Null(), 1, ""),
		row(rightStart+6+n+2*rightF, "EndCoroutine", 2, 0, 0, Null(), 0, ""),
		row(outA, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-A"),
		row(outA+1, "ResultRow", int64(leftOut), int64(n), 0, Null(), 0, outComment(leftOut)),
		row(outA+2, "Return", 3, 0, 0, Null(), 0, ""),
		row(outB, "Noop", 0, 0, 0, Null(), 0, "SUBR: out-B"),
		row(outB+1, "ResultRow", int64(rightOut), int64(n), 0, Null(), 0, outComment(rightOut)),
		row(outB+2, "Return", 4, 0, 0, Null(), 0, ""),
		row(eofA, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-A"),
		row(eofA+1, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofA+2, "Yield", 2, int64(compare+2), 0, Null(), 0, "next-B"),
		row(eofA+3, "Goto", 0, int64(eofA+1), 0, Null(), 0, ""),
		row(eofB, "Noop", 0, 0, 0, Null(), 0, "SUBR: eof-B"),
		row(eofB+1, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+2, "Yield", 1, int64(compare+2), 0, Null(), 0, "next-A"),
		row(eofB+3, "Goto", 0, int64(eofB+1), 0, Null(), 0, ""),
		row(eofB+4, "Gosub", 3, int64(outA+1), 0, Null(), 0, "out-A"),
		row(eofB+5, "Yield", 1, int64(eofA+1), 0, Null(), 0, "next-A"),
		row(eofB+6, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+7, "Gosub", 4, int64(outB+1), 0, Null(), 0, "out-B"),
		row(eofB+8, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(eofB+9, "Goto", 0, int64(compare), 0, Null(), 0, ""),
		row(eofB+10, "Yield", 1, int64(eofA+2), 0, Null(), 0, "next-A"),
		row(eofB+11, "Yield", 2, int64(eofB+1), 0, Null(), 0, "next-B"),
		row(compare, "Compare", int64(leftOut), int64(rightOut), 1, Text(compoundKFinalDir(1, desc)), 0,
			"r["+strconv.Itoa(leftOut)+"] <-> r["+strconv.Itoa(rightOut)+"]"),
		row(compare+1, "Jump", int64(eofB+4), int64(eofB+4), int64(eofB+7), Null(), 0, ""),
		row(compare+2, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAddr, "Transaction", 0, 0, 2, Text("0"), 1, "usesStmtJournal=0"),
	)
	litAddr := txAddr + 1
	for _, f := range []*armFilter{left.filter, right.filter} {
		if f == nil {
			continue
		}
		data = append(data, row(litAddr, f.litOp, f.litP1, f.litReg, 0, f.litP4, 0,
			"r["+strconv.FormatInt(f.litReg, 10)+"]="+f.litText))
		litAddr++
	}
	data = append(data, row(litAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data
}

// describeIndexPlan renders an index access path the way the C shell does: a
// full index scan when no bound applies, otherwise the first constrained
// column with the comparison shape.
// rowidBoundTerms renders a rowid bound the way the C library's query planner does: an equality
// reads "rowid=?", one bound reads "rowid>?" or "rowid<?", and two bounds read
// "rowid>? AND rowid<?" (the library does not show whether a bound is inclusive).
func rowidBoundTerms(r rowidRangeSpec) string {
	switch {
	case r.in:
		return "rowid=?"
	case r.hasLo && r.hasHi && r.lo == r.hi && r.loInc && r.hiInc:
		return "rowid=?"
	case r.hasLo && r.hasHi:
		return "rowid>? AND rowid<?"
	case r.hasLo:
		return "rowid>?"
	}
	return "rowid<?"
}

// describeOrPlan renders an OR plan. When every branch searches the same index the C library
// prints one search, because the plan visits one value per branch; otherwise it prints a
// MULTI-INDEX OR with one numbered index line per branch.
func (db *DB) describeOrPlan(name string, plan *indexPlan) []explainLine {
	sameIndex := true
	pointOnly := true
	for _, sub := range plan.or {
		if sub.idx != plan.or[0].idx {
			sameIndex = false
		}
		if sub.lo != nil || sub.hi != nil {
			pointOnly = false
		}
	}
	if sameIndex && pointOnly {
		return []explainLine{{parent: 0, detail: describeIndexPlan(name, plan.or[0], false)}}
	}
	lines := []explainLine{{parent: 0, detail: "MULTI-INDEX OR"}}
	for i, sub := range plan.or {
		parent := len(lines)
		lines = append(lines, explainLine{parent: 0, detail: "INDEX " + strconv.Itoa(i+1)})
		lines = append(lines, explainLine{parent: parent + 1, detail: describeIndexPlan(name, sub, false)})
	}
	return lines
}

func describeIndexPlan(name string, plan *indexPlan, group bool) string {
	if plan == nil || plan.idx == nil {
		return "SCAN " + name
	}
	prefix := "SCAN "
	if len(plan.prefix) > 0 || plan.rangeCol >= 0 {
		prefix = "SEARCH "
	}
	detail := prefix + name + " USING "
	// The C shell names a covering index when the plan needs no table row
	// (a bound or a group), and a plain index scan when it is used for order.
	if plan.cover && (len(plan.prefix) > 0 || plan.rangeCol >= 0 || group) {
		detail += "COVERING "
	}
	detail += "INDEX " + plan.idx.Name
	// Every leading column the plan pins is named in index order: equality
	// prefixes first, then an IN column, then a range and any equality after
	// it.
	type planTerm struct {
		pos  int
		text string
	}
	var terms []planTerm
	for i := 0; i < len(plan.prefix) && i < len(plan.idx.Columns); i++ {
		terms = append(terms, planTerm{i, plan.idx.Columns[i] + "=?"})
	}
	if len(plan.points) > 0 && plan.pointsCol >= 0 && plan.pointsCol < len(plan.idx.Columns) {
		terms = append(terms, planTerm{plan.pointsCol, plan.idx.Columns[plan.pointsCol] + "=?"})
	}
	if plan.rangeCol >= 0 && plan.rangeCol < len(plan.idx.Columns) &&
		(len(plan.points) == 0 || plan.rangeCol != plan.pointsCol) {
		col := plan.idx.Columns[plan.rangeCol]
		switch {
		case plan.lo != nil && plan.hi != nil:
			terms = append(terms, planTerm{plan.rangeCol, col + ">?"}, planTerm{plan.rangeCol, col + "<?"})
		case plan.lo != nil:
			terms = append(terms, planTerm{plan.rangeCol, col + ">?"})
		case plan.hi != nil:
			terms = append(terms, planTerm{plan.rangeCol, col + "<?"})
		}
	}
	for _, pos := range plan.extraEq {
		if pos >= 0 && pos < len(plan.idx.Columns) {
			terms = append(terms, planTerm{pos, plan.idx.Columns[pos] + "=?"})
		}
	}
	sort.SliceStable(terms, func(i, j int) bool { return terms[i].pos < terms[j].pos })
	if len(terms) > 0 {
		parts := make([]string, len(terms))
		for i, term := range terms {
			parts[i] = term.text
		}
		detail += " (" + strings.Join(parts, " AND ") + ")"
	}
	_ = group
	return detail
}

// relationIndexCovers reports whether idx holds every column the query reads
// from one relation of a join, which is what makes the C library call a probe a
// covering one.
func relationIndexCovers(q *selectQuery, tab *Table, alias string, offset int, idx *Index) bool {
	if tab == nil || idx == nil || len(idx.cols) == 0 {
		return false
	}
	covered := make(map[int]bool, len(idx.cols))
	for _, c := range idx.cols {
		if c < 0 || c >= len(tab.Columns) {
			return false
		}
		covered[c] = true
	}
	if tab.WithoutRowid {
		for _, name := range tab.PKOrder {
			if c := columnIndex(tab, name); c >= 0 {
				covered[c] = true
			}
		}
	}
	ok := true
	check := func(e qexpr) {
		if e == nil || !ok {
			return
		}
		walkColumnExprs(e, func(c *qcol) {
			if !ok || c.idx < offset || c.idx >= offset+len(tab.Columns) {
				return
			}
			if c.table != "" && !strings.EqualFold(c.table, alias) && !strings.EqualFold(c.table, tab.Name) {
				return
			}
			// The rowid alias is the index's row pointer, so it costs
			// nothing to read.
			if c.idx-offset == tab.RowidAlias {
				return
			}
			if !covered[c.idx-offset] {
				ok = false
			}
		})
	}
	for _, it := range q.items {
		check(it.expr)
	}
	check(q.where)
	return ok
}

// btoi returns 1 for true and 0 for false, for address arithmetic.
func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
