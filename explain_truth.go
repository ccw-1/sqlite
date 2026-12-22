package sqlite

import (
	"strconv"
	"strings"
)

// explainTruthTestScan builds the instruction list of one IS TRUE/FALSE or
// IS [NOT] DISTINCT FROM predicate on an unindexed non-rowid column.
func (db *DB) explainTruthTestScan(stmt string) ([][]Value, bool) {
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
	tab, err := db.Table(strings.Trim(tblPart, "\"`[]"))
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
	upper := strings.ToUpper(where)
	kind := ""
	colName := ""
	rhs := ""
	switch {
	case strings.HasSuffix(upper, " IS NOT DISTINCT FROM NULL"):
		kind, colName = "notDistinctNull", strings.TrimSpace(where[:len(where)-len(" IS NOT DISTINCT FROM NULL")])
	case strings.HasSuffix(upper, " IS DISTINCT FROM NULL"):
		kind, colName = "distinctNull", strings.TrimSpace(where[:len(where)-len(" IS DISTINCT FROM NULL")])
	case strings.Contains(upper, " IS NOT DISTINCT FROM "):
		at := indexFold(where, " IS NOT DISTINCT FROM ")
		kind, colName, rhs = "notDistinct", strings.TrimSpace(where[:at]), strings.TrimSpace(where[at+len(" IS NOT DISTINCT FROM "):])
	case strings.Contains(upper, " IS DISTINCT FROM "):
		at := indexFold(where, " IS DISTINCT FROM ")
		kind, colName, rhs = "distinct", strings.TrimSpace(where[:at]), strings.TrimSpace(where[at+len(" IS DISTINCT FROM "):])
	case strings.HasSuffix(upper, " IS NOT TRUE"):
		kind, colName = "notTrue", strings.TrimSpace(where[:len(where)-len(" IS NOT TRUE")])
	case strings.HasSuffix(upper, " IS NOT FALSE"):
		kind, colName = "notFalse", strings.TrimSpace(where[:len(where)-len(" IS NOT FALSE")])
	case strings.HasSuffix(upper, " IS TRUE"):
		kind, colName = "true", strings.TrimSpace(where[:len(where)-len(" IS TRUE")])
	case strings.HasSuffix(upper, " IS FALSE"):
		kind, colName = "false", strings.TrimSpace(where[:len(where)-len(" IS FALSE")])
	default:
		return nil, false
	}
	if dot := strings.LastIndex(colName, "."); dot >= 0 {
		colName = colName[dot+1:]
	}
	colName = strings.Trim(colName, "\"`[]")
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
	var lit explainSimpleLit
	if kind == "distinct" || kind == "notDistinct" {
		var ok bool
		lit, ok = parseExplainSimpleLit(rhs)
		if !ok || lit.op == "" {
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
			name = strings.Trim(strings.TrimSpace(name), "\"`[]")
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
	outBase := int64(2)
	hasLit := kind == "distinct" || kind == "notDistinct"
	if hasLit {
		outBase = 3
	}
	outStart := 5 + realProbe
	resultAt := outStart + ncol + realOuts
	nextAt := resultAt + 1
	halt := nextAt + 1
	txAddr := halt + 1
	litAt := txAddr + 1
	gotoAddr := txAddr + 1
	if hasLit {
		gotoAddr = txAddr + 2
	}
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, int64(txAddr), 0, Null(), 0, "Start at "+strconv.Itoa(txAddr)),
		row(1, "OpenRead", 0, int64(tab.RootPage), 0, Text(strconv.Itoa(scanWidth(tab, append(append([]int{}, src...), col)))), 0,
			"root="+strconv.Itoa(int(tab.RootPage))+" iDb=0; "+tab.Name),
		row(2, "Rewind", 0, int64(halt), 0, Null(), 0, ""),
	}
	colP5 := int64(0)
	if (kind == "distinctNull" || kind == "notDistinctNull") && realProbe == 0 {
		colP5 = 128
	}
	data = append(data, row(3, "Column", 0, int64(col), 1, Null(), colP5,
		"r[1]= cursor 0 column "+strconv.Itoa(col)))
	if realProbe != 0 {
		data = append(data, row(4, "RealAffinity", 1, 0, 0, Null(), 0, ""))
	}
	trueCode := int64(65)
	switch aff {
	case affText:
		trueCode = 66
	case affNumeric:
		trueCode = 67
	case affInteger:
		trueCode = 68
	case affReal:
		trueCode = 69
	}
	switch kind {
	case "true":
		data = append(data, row(4+realProbe, "IfNot", 1, int64(nextAt), 1, Null(), 0, ""))
	case "false":
		data = append(data, row(4+realProbe, "If", 1, int64(nextAt), 1, Null(), 0, ""))
	case "notTrue":
		data = append(data, row(4+realProbe, "If", 1, int64(nextAt), 0, Null(), 0, ""))
	case "notFalse":
		data = append(data, row(4+realProbe, "IfNot", 1, int64(nextAt), 0, Null(), 0, ""))
	case "distinctNull":
		data = append(data, row(4+realProbe, "IsNull", 1, int64(nextAt), 0, Null(), 0,
			"if r[1]==NULL goto "+strconv.Itoa(nextAt)))
	case "notDistinctNull":
		data = append(data, row(4+realProbe, "NotNull", 1, int64(nextAt), 0, Null(), 0,
			"if r[1]!=NULL goto "+strconv.Itoa(nextAt)))
	case "distinct":
		data = append(data, row(4+realProbe, "Eq", 2, int64(nextAt), 1, Text("BINARY-8"), 128+trueCode,
			"if r[1]==r[2] goto "+strconv.Itoa(nextAt)))
	case "notDistinct":
		data = append(data, row(4+realProbe, "Ne", 2, int64(nextAt), 1, Text("BINARY-8"), 128+trueCode,
			"if r[1]!=r[2] goto "+strconv.Itoa(nextAt)))
	}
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
	out := "output=r[" + strconv.FormatInt(outBase, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outBase, 10) + ".." + strconv.FormatInt(outBase+int64(ncol)-1, 10) + "]"
	}
	data = append(data, row(addr, "ResultRow", outBase, int64(ncol), 0, Null(), 0, out))
	data = append(data, row(nextAt, "Next", 0, 3, 0, Null(), 1, ""))
	data = append(data, row(halt, "Halt", 0, 0, 0, Null(), 0, ""))
	data = append(data, row(txAddr, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"))
	if hasLit {
		data = append(data, row(litAt, lit.op, lit.p1, 2, lit.p3, lit.p4, 0, "r[2]="+lit.text))
	}
	data = append(data, row(gotoAddr, "Goto", 0, 1, 0, Null(), 0, ""))
	return data, true
}
