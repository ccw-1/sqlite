package sqlite

import (
	"strconv"
	"strings"
)

// explainIndexScanIN handles a single IN list on a REAL index column when a
// covering index is narrower than the table. C scans the index and evaluates
// the IN expression inline instead of probing the index.
func (db *DB) explainIndexScanIN(stmt string) ([][]Value, bool) {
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
	if tblPart == "" || strings.ContainsAny(tblPart, " \t,()") || colPart == "" {
		return nil, false
	}
	if indexSQLKeyword(where, " AND ") >= 0 || indexSQLKeyword(where, " ORDER BY ") >= 0 ||
		indexSQLKeyword(where, " LIMIT ") >= 0 || indexSQLKeyword(where, " NOT IN ") >= 0 {
		return nil, false
	}
	ii := indexSQLKeyword(where, " IN ")
	if ii <= 0 {
		return nil, false
	}
	name := strings.TrimSpace(where[:ii])
	rhs := strings.TrimSpace(where[ii+len(" IN "):])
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
	tab, err := db.Table(strings.Trim(tblPart, `"`+"`"+`[]`))
	if err != nil || tab == nil || tab.Virtual {
		return nil, false
	}
	indexes, err := db.Indexes()
	if err != nil {
		return nil, false
	}
	var idx *Index
	for _, cand := range indexes {
		if cand == nil || foldName(cand.TblName) != foldName(tab.Name) {
			continue
		}
		if idx != nil {
			return nil, false
		}
		idx = cand
	}
	if idx == nil || len(idx.Columns) == 0 || len(idx.Columns) >= len(tab.Columns) {
		return nil, false
	}
	if dot := strings.LastIndex(name, "."); dot >= 0 {
		name = name[dot+1:]
	}
	name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
	col := -1
	for i, c := range tab.Columns {
		if foldName(c.Name) == foldName(name) {
			col = i
			break
		}
	}
	if col < 0 || col == tab.RowidAlias || tab.Columns[col].affinity != affReal {
		return nil, false
	}
	colPos := func(col int) int {
		for i, name := range idx.Columns {
			if col >= 0 && col < len(tab.Columns) && foldName(name) == foldName(tab.Columns[col].Name) {
				return i
			}
		}
		return -1
	}
	inPos := colPos(col)
	if inPos <= 0 {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		for _, raw := range splitSQLList(colPart) {
			nm := strings.TrimSpace(raw)
			if dot := strings.LastIndex(nm, "."); dot >= 0 {
				nm = nm[dot+1:]
			}
			nm = strings.Trim(strings.TrimSpace(nm), `"`+"`"+`[]`)
			at := -1
			for i, c := range tab.Columns {
				if foldName(c.Name) == foldName(nm) {
					at = i
					break
				}
			}
			if at < 0 || colPos(at) < 0 {
				return nil, false
			}
			src = append(src, at)
		}
	}
	if len(src) == 0 {
		return nil, false
	}
	aff := tab.Columns[col].affinity
	copyIN := db.ExplainINCopyAffinity && aff != affBlob
	keyCols := len(idx.Columns) + 1
	keyFmt := "k(" + strconv.Itoa(keyCols) + strings.Repeat(",", keyCols) + ")"
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, 0, 0, Null(), 0, "Start at 0"),
		row(1, "OpenRead", 1, int64(idx.RootPage), 0, Text(keyFmt), 0,
			"root="+strconv.FormatInt(int64(idx.RootPage), 10)+" iDb=0; "+idx.Name),
		row(2, "Rewind", 1, 0, 1, Null(), 0, ""),
	}
	addr := 3
	outBase := int64(0)
	litLoads := [][2]int64{}
	if len(list) == 2 {
		outBase = 4
		trueCode, cmpCode := int64(67), int64(83)
		if !db.ExplainINCopyAffinity {
			trueCode, cmpCode = 69, 85
		}
		data = append(data,
			row(addr, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
			row(addr+1, "Column", 1, int64(inPos), 1, Null(), 0,
				"r[1]= cursor 1 column "+strconv.Itoa(inPos)),
			row(addr+2, "RealAffinity", 1, 0, 0, Null(), 0, ""),
			row(addr+3, "Eq", 1, 0, 2, Text("BINARY-8"), trueCode,
				"if r[2]==r[1] goto "),
			row(addr+4, "Ne", 1, 0, 3, Text("BINARY-8"), cmpCode,
				"if r[3]!=r[1] goto "),
		)
		litLoads = append(litLoads, [2]int64{2, 0}, [2]int64{3, 1})
		addr += 5
	} else {
		outBase = 5
		if copyIN {
			outBase = 6
		}
		data = append(data,
			row(addr, "Noop", 0, 0, 0, Null(), 0, "begin IN expr"),
			row(addr+1, "BeginSubrtn", 0, 1, 0, Null(), 0, "r[1]=NULL"),
		)
		onceAt := addr + 2
		data = append(data,
			row(onceAt, "Once", 0, 0, 0, Null(), 0, ""),
			row(addr+3, "OpenEphemeral", 2, 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
		)
		for j, lit := range list {
			a := addr + 4 + 3*j
			data = append(data,
				row(a, lit.op, lit.p1, 2, lit.p3, lit.p4, 0, "r[2]="+lit.text),
				row(a+1, "MakeRecord", 2, 1, 3, Text(explainINAffinity(aff)), 0, "r[3]=mkrec(r[2])"),
				row(a+2, "IdxInsert", 2, 3, 2, Int(1), 0, "key=r[3]"),
			)
		}
		nullAt := addr + 4 + 3*len(list)
		retAt := nullAt + 1
		data = append(data,
			row(nullAt, "NullRow", 2, 0, 0, Null(), 0, ""),
			row(retAt, "Return", 1, int64(onceAt), 1, Null(), 0, ""),
			row(retAt+1, "Column", 1, int64(inPos), 4, Null(), 0,
				"r[4]= cursor 1 column "+strconv.Itoa(inPos)),
			row(retAt+2, "RealAffinity", 4, 0, 0, Null(), 0, ""),
		)
		data[onceAt][3] = Int(int64(retAt))
		probeAt := retAt + 3
		probeReg := int64(4)
		if copyIN {
			data = append(data,
				row(probeAt, "Copy", 4, 5, 0, Null(), 0, "r[5]=r[4]"),
				row(probeAt+1, "Affinity", 5, 1, 0, Text(explainINAffinity(aff)), 0, "affinity(r[5])"),
			)
			probeReg = 5
			probeAt += 2
		}
		data = append(data,
			row(probeAt, "IsNull", probeReg, 0, 0, Null(), 0,
				"if r["+strconv.FormatInt(probeReg, 10)+"]==NULL goto "),
			row(probeAt+1, "NotFound", 2, 0, probeReg, Int(1), 0,
				"key=r["+strconv.FormatInt(probeReg, 10)+"]; end IN expr"),
		)
		addr = probeAt + 2
	}
	outStart := addr
	for i, c := range src {
		pos := colPos(c)
		reg := outBase + int64(i)
		data = append(data, row(addr, "Column", 1, int64(pos), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 1 column "+strconv.Itoa(pos)))
		addr++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(addr, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			addr++
		}
	}
	out := "output=r[" + strconv.FormatInt(outBase, 10) + "]"
	if len(src) > 1 {
		out = "output=r[" + strconv.FormatInt(outBase, 10) + ".." + strconv.FormatInt(outBase+int64(len(src))-1, 10) + "]"
	}
	data = append(data, row(addr, "ResultRow", outBase, int64(len(src)), 0, Null(), 0, out))
	addr++
	nextAt := addr
	data = append(data,
		row(nextAt, "Next", 1, 3, 0, Null(), 1, ""),
		row(nextAt+1, "Halt", 0, 0, 0, Null(), 0, ""),
		row(nextAt+2, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
	)
	for _, ll := range litLoads {
		lit := list[ll[1]]
		data = append(data, row(len(data), lit.op, lit.p1, ll[0], lit.p3, lit.p4, 0,
			"r["+strconv.FormatInt(ll[0], 10)+"]="+lit.text))
	}
	data = append(data, row(len(data), "Goto", 0, 1, 0, Null(), 0, ""))
	// Patch addresses.
	data[0][3] = Int(int64(nextAt + 2))
	data[0][7] = Text("Start at " + strconv.Itoa(nextAt+2))
	data[2][3] = Int(int64(nextAt + 1))
	data[2][5] = Int(0)
	data[2][7] = Text("")
	if len(list) == 2 {
		data[outStart-2][3] = Int(int64(outStart))
		data[outStart-2][7] = Text("if r[2]==r[1] goto " + strconv.Itoa(outStart))
		data[outStart-1][3] = Int(int64(nextAt))
		data[outStart-1][7] = Text("if r[3]!=r[1] goto " + strconv.Itoa(nextAt) + "; end IN expr")
	} else {
		// IsNull/NotFound are the two instructions before the output block.
		data[outStart-2][3] = Int(int64(nextAt))
		data[outStart-1][3] = Int(int64(nextAt))
		data[outStart-2][7] = Text("if r[" + strconv.FormatInt(data[outStart-2][2].Int, 10) + "]==NULL goto " + strconv.Itoa(nextAt))
		data[outStart-1][7] = Text("key=r[" + strconv.FormatInt(data[outStart-1][4].Int, 10) + "]; end IN expr")
	}
	return data, true
}
