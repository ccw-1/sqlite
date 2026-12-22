package sqlite

import (
	"strconv"
	"strings"
)

// explainIndexedINGroupSort handles ORDER BY <IN column>,<sort keys> where the
// first sort column is the IN column. C scans the index in group-key order,
// sorts each group in a sorter, and flushes the sorter through a Gosub when
// the group changes.
func (db *DB) explainIndexedINGroupSort(stmt string) ([][]Value, bool) {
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
	if colPart == "" || tblPart == "" || strings.ContainsAny(tblPart, " \t,()") {
		return nil, false
	}
	oi := indexSQLKeyword(where, " ORDER BY ")
	if oi < 0 {
		return nil, false
	}
	orderPart := strings.TrimSpace(where[oi+len(" ORDER BY "):])
	where = strings.TrimSpace(where[:oi])
	if orderPart == "" {
		return nil, false
	}
	var limit, offset int64
	var limitParam, offsetParam int
	hasLimit, hasOffset := false, false
	if at := indexSQLKeyword(orderPart, " LIMIT "); at >= 0 {
		limitPart := strings.TrimSpace(orderPart[at+len(" LIMIT "):])
		orderPart = strings.TrimSpace(orderPart[:at])
		if limitPart == "" {
			return nil, false
		}
		nextParam := 1
		parseOperand := func(raw string) (int64, int, bool) {
			raw = strings.TrimSpace(raw)
			if raw == "?" {
				p := nextParam
				nextParam++
				return 0, p, true
			}
			if raw == "" || strings.ContainsAny(raw, "? ") {
				return 0, 0, false
			}
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return 0, 0, false
			}
			return v, 0, true
		}
		if comma := strings.Index(limitPart, ","); comma >= 0 {
			left := strings.TrimSpace(limitPart[:comma])
			right := strings.TrimSpace(limitPart[comma+1:])
			if left == "" || right == "" || strings.Contains(right, ",") {
				return nil, false
			}
			off, offParam, ok1 := parseOperand(left)
			lim, limParam, ok2 := parseOperand(right)
			if !ok1 || !ok2 {
				return nil, false
			}
			limit, limitParam = lim, limParam
			offset, offsetParam = off, offParam
			hasOffset = true
		} else if at := indexSQLKeyword(limitPart, " OFFSET "); at >= 0 {
			left := strings.TrimSpace(limitPart[:at])
			right := strings.TrimSpace(limitPart[at+len(" OFFSET "):])
			if left == "" || right == "" {
				return nil, false
			}
			lim, limParam, ok1 := parseOperand(left)
			off, offParam, ok2 := parseOperand(right)
			if !ok1 || !ok2 {
				return nil, false
			}
			limit, limitParam = lim, limParam
			offset, offsetParam = off, offParam
			hasOffset = true
		} else {
			v, p, ok := parseOperand(limitPart)
			if !ok {
				return nil, false
			}
			limit, limitParam = v, p
		}
		hasLimit = true
	}
	if orderPart == "" {
		return nil, false
	}
	if indexSQLKeyword(where, " AND ") >= 0 || indexSQLKeyword(where, " NOT IN ") >= 0 {
		return nil, false
	}
	ii := indexSQLKeyword(where, " IN ")
	if ii <= 0 {
		return nil, false
	}
	inName := strings.TrimSpace(where[:ii])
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
	if err != nil || tab == nil || tab.Virtual || tab.WithoutRowid {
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
	if idx == nil || len(idx.Columns) == 0 {
		return nil, false
	}
	colPos := func(col int) int {
		if col < 0 || col >= len(tab.Columns) {
			return -1
		}
		for i, name := range idx.Columns {
			if foldName(name) == foldName(tab.Columns[col].Name) {
				return i
			}
		}
		return -1
	}
	resolve := func(name string) int {
		if dot := strings.LastIndex(name, "."); dot >= 0 {
			name = name[dot+1:]
		}
		name = strings.Trim(strings.TrimSpace(name), `"`+"`"+`[]`)
		for i, c := range tab.Columns {
			if foldName(c.Name) == foldName(name) {
				return i
			}
		}
		return -1
	}
	inCol := resolve(inName)
	if inCol < 0 || inCol == tab.RowidAlias || colPos(inCol) != 0 {
		return nil, false
	}
	var src []int
	if colPart == "*" {
		for i := range tab.Columns {
			src = append(src, i)
		}
	} else {
		seen := map[int]bool{}
		for _, raw := range splitSQLList(colPart) {
			at := resolve(raw)
			if at < 0 || at == tab.RowidAlias || colPos(at) < 0 || seen[at] {
				return nil, false
			}
			seen[at] = true
			src = append(src, at)
		}
	}
	if len(src) == 0 {
		return nil, false
	}
	var order []int
	var orderDesc []bool
	seenOrder := map[int]bool{}
	for _, raw := range splitSQLList(orderPart) {
		raw = strings.TrimSpace(raw)
		upper := strings.ToUpper(raw)
		termDesc := false
		if strings.HasSuffix(upper, " DESC") {
			termDesc = true
			raw = strings.TrimSpace(raw[:len(raw)-len(" DESC")])
		} else if strings.HasSuffix(upper, " ASC") {
			raw = strings.TrimSpace(raw[:len(raw)-len(" ASC")])
		}
		at := resolve(raw)
		if at < 0 || colPos(at) < 0 || seenOrder[at] {
			return nil, false
		}
		seenOrder[at] = true
		order = append(order, at)
		orderDesc = append(orderDesc, termDesc)
	}
	if len(order) < 2 || order[0] != inCol {
		return nil, false
	}
	groupN := 0
	for i, c := range order {
		if colPos(c) != i || orderDesc[i] != orderDesc[0] {
			break
		}
		groupN++
	}
	if groupN == 0 || groupN >= len(order) {
		return nil, false
	}
	sortCols := order[groupN:]
	// The sort keys must be projected; the group keys are read separately.
	for _, c := range sortCols {
		found := false
		for _, sc := range src {
			if sc == c {
				found = true
				break
			}
		}
		if !found {
			return nil, false
		}
	}
	nkey := len(sortCols)
	ncol := len(src)
	groupKeyStart := int64(5)
	sortKeyStart := groupKeyStart + int64(groupN)
	nonKeyStart := sortKeyStart + int64(nkey)
	recordLen := int64(ncol)
	recordReg := sortKeyStart + int64(nkey+ncol)
	savedReg := recordReg + 1
	returnReg := savedReg + int64(groupN)
	pseudoReg := returnReg + 1
	pseudoCount := int64(nkey + ncol + 1)
	keyCols := len(idx.Columns) + 1
	keyFmt := "k(" + strconv.Itoa(keyCols) + strings.Repeat(",", keyCols) + ")"
	keyDirs := make([]string, nkey)
	for i := 0; i < nkey; i++ {
		if orderDesc[groupN+i] {
			keyDirs[i] = "-B"
		} else {
			keyDirs[i] = "B"
		}
	}
	sortFmt := "k(" + strconv.Itoa(nkey) + "," + strings.Join(keyDirs, ",") + ")"
	compareFmt := "k(" + strconv.Itoa(groupN+nkey) + "," + strings.TrimSuffix(strings.Repeat("B,", groupN+nkey), ",") + ")"
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	sortKey := map[int]int{}
	for i, c := range sortCols {
		sortKey[c] = i
	}
	nonKeyIndex := map[int]int{}
	n := 0
	for _, c := range src {
		if _, ok := sortKey[c]; !ok {
			nonKeyIndex[c] = n
			n++
		}
	}
	affCode := "C"
	switch tab.Columns[inCol].affinity {
	case affText:
		affCode = "B"
	case affBlob:
		affCode = "A"
	}
	if hasLimit {
		return db.explainIndexedINGroupTopN(tab, idx, inCol, src, order, orderDesc, groupN, sortCols, list, keyFmt, sortFmt, affCode, limit, limitParam, offset, offsetParam, hasOffset), true
	}
	data := [][]Value{
		row(0, "Init", 0, 0, 0, Null(), 0, "Start at 0"),
		row(1, "SorterOpen", 1, int64(ncol), 0, Text(sortFmt), 0, ""),
		row(2, "OpenRead", 2, int64(idx.RootPage), 0, Text(keyFmt), 2,
			"root="+strconv.FormatInt(int64(idx.RootPage), 10)+" iDb=0; "+idx.Name),
		row(3, "BeginSubrtn", 0, 2, 0, Null(), 0, "r[2]=NULL"),
	}
	onceAt := 4
	data = append(data,
		row(onceAt, "Once", 0, 0, 0, Null(), 0, ""),
		row(5, "OpenEphemeral", 3, 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
	)
	for j, lit := range list {
		a := 6 + 3*j
		data = append(data,
			row(a, lit.op, lit.p1, 3, lit.p3, lit.p4, 0, "r[3]="+lit.text),
			row(a+1, "MakeRecord", 3, 1, 4, Text(explainINAffinity(tab.Columns[inCol].affinity)), 0, "r[4]=mkrec(r[3])"),
			row(a+2, "IdxInsert", 3, 4, 3, Int(1), 0, "key=r[4]"),
		)
	}
	nullAt := 6 + 3*len(list)
	retAt := nullAt + 1
	data = append(data,
		row(nullAt, "NullRow", 3, 0, 0, Null(), 0, ""),
		row(retAt, "Return", 2, int64(onceAt), 1, Null(), 0, ""),
	)
	data[onceAt][3] = Int(int64(retAt))
	rewindOp, nextOp := "Rewind", "Next"
	seekOp, idxOp := "SeekGE", "IdxGT"
	if orderDesc[0] {
		rewindOp, nextOp = "Last", "Prev"
		seekOp, idxOp = "SeekLE", "IdxLT"
	}
	rewindAt := len(data)
	data = append(data, row(rewindAt, rewindOp, 3, 0, 0, Null(), 0, ""))
	loopAt := len(data)
	data = append(data,
		row(loopAt, "Column", 3, 0, 1, Null(), 0, "r[1]= cursor 3 column 0"),
		row(loopAt+1, "IsNull", 1, 0, 0, Null(), 0, ""),
		row(loopAt+2, "Affinity", 1, 1, 0, Text(affCode), 0, "affinity(r[1])"),
		row(loopAt+3, seekOp, 2, 0, 1, Int(1), 0, "key=r[1]"),
	)
	bodyAt := len(data)
	data = append(data, row(bodyAt, idxOp, 2, 0, 1, Int(1), 0, "key=r[1]"))
	at := bodyAt + 1
	for _, c := range src {
		if _, ok := sortKey[c]; ok {
			continue
		}
		pos := colPos(c)
		reg := nonKeyStart + int64(nonKeyIndex[c])
		data = append(data, row(at, "Column", 2, int64(pos), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 2 column "+strconv.Itoa(pos)))
		at++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(at, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			at++
		}
	}
	for i := 0; i < groupN; i++ {
		pos := colPos(order[i])
		reg := groupKeyStart + int64(i)
		data = append(data, row(at, "Column", 2, int64(pos), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 2 column "+strconv.Itoa(pos)))
		at++
		if tab.Columns[order[i]].affinity == affReal {
			data = append(data, row(at, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			at++
		}
	}
	for j, c := range sortCols {
		pos := colPos(c)
		reg := sortKeyStart + int64(j)
		data = append(data, row(at, "Column", 2, int64(pos), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]= cursor 2 column "+strconv.Itoa(pos)))
		at++
		if tab.Columns[c].affinity == affReal {
			data = append(data, row(at, "RealAffinity", reg, 0, 0, Null(), 0, ""))
			at++
		}
	}
	recFrom := "r[" + strconv.FormatInt(sortKeyStart, 10) + ".." + strconv.FormatInt(sortKeyStart+recordLen-1, 10) + "]"
	data = append(data, row(at, "MakeRecord", sortKeyStart, recordLen, recordReg, Null(), 0,
		"r["+strconv.FormatInt(recordReg, 10)+"]=mkrec("+recFrom+")"))
	at++
	seqAt := at
	data = append(data, row(at, "SequenceTest", 1, 0, 0, Null(), 0,
		"if( cursor[1].ctr++ ) pc = "))
	at++
	compareComment := "r[" + strconv.FormatInt(savedReg, 10) + "]"
	groupComment := "r[" + strconv.FormatInt(groupKeyStart, 10) + "]"
	if groupN > 1 {
		compareComment = "r[" + strconv.FormatInt(savedReg, 10) + ".." + strconv.FormatInt(savedReg+int64(groupN)-1, 10) + "]"
		groupComment = "r[" + strconv.FormatInt(groupKeyStart, 10) + ".." + strconv.FormatInt(groupKeyStart+int64(groupN)-1, 10) + "]"
	}
	data = append(data, row(at, "Compare", savedReg, groupKeyStart, int64(groupN), Text(compareFmt), 0,
		compareComment+" <-> "+groupComment))
	at++
	jumpAt := at
	data = append(data, row(at, "Jump", 0, 0, 0, Null(), 0, ""))
	at++
	gosubAt := at
	data = append(data, row(at, "Gosub", returnReg, 0, 0, Null(), 0, ""))
	at++
	data = append(data, row(at, "ResetSorter", 1, 0, 0, Null(), 0, ""))
	at++
	moveAt := at
	moveComment := "r[" + strconv.FormatInt(savedReg, 10) + "]=r[" + strconv.FormatInt(groupKeyStart, 10) + "]"
	if groupN > 1 {
		moveComment = "r[" + strconv.FormatInt(savedReg, 10) + ".." + strconv.FormatInt(savedReg+int64(groupN)-1, 10) + "]=r[" + strconv.FormatInt(groupKeyStart, 10) + ".." + strconv.FormatInt(groupKeyStart+int64(groupN)-1, 10) + "]"
	}
	data = append(data, row(at, "Move", groupKeyStart, savedReg, int64(groupN), Null(), 0, moveComment))
	at++
	insertAt := at
	data = append(data,
		row(at, "SorterInsert", 1, recordReg, sortKeyStart, Int(recordLen), 0,
			"key=r["+strconv.FormatInt(recordReg, 10)+"]"),
		row(at+1, nextOp, 2, int64(bodyAt), 0, Null(), 0, ""),
		row(at+2, nextOp, 3, int64(loopAt), 0, Null(), 0, ""),
	)
	afterLoops := at + 3
	flushGosubAt := afterLoops
	data = append(data,
		row(flushGosubAt, "Gosub", returnReg, 0, 0, Null(), 0, ""),
		row(flushGosubAt+1, "Goto", 0, 0, 0, Null(), 0, ""),
	)
	subAt := flushGosubAt + 2
	data = append(data,
		row(subAt, "Once", 0, 0, 0, Null(), 0, ""),
		row(subAt+1, "OpenPseudo", 4, pseudoReg, pseudoCount, Null(), 0,
			strconv.FormatInt(pseudoCount, 10)+" columns in r["+strconv.FormatInt(pseudoReg, 10)+"]"),
	)
	sortAt := subAt + 2
	data = append(data, row(sortAt, "SorterSort", 1, 0, 0, Null(), 0, ""))
	dataAt := sortAt + 1
	data = append(data, row(dataAt, "SorterData", 1, pseudoReg, 4, Null(), 0,
		"r["+strconv.FormatInt(pseudoReg, 10)+"]=data"))
	at = dataAt + 1
	for i := len(src) - 1; i >= 0; i-- {
		c := src[i]
		field := 0
		if j, ok := sortKey[c]; ok {
			field = j
		} else {
			field = nkey + nonKeyIndex[c]
		}
		reg := sortKeyStart + int64(nkey+i)
		data = append(data, row(at, "Column", 4, int64(field), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+tab.Columns[c].Name))
		at++
	}
	outStart := sortKeyStart + int64(nkey)
	out := "output=r[" + strconv.FormatInt(outStart, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outStart, 10) + ".." + strconv.FormatInt(outStart+int64(ncol)-1, 10) + "]"
	}
	resultAt := at
	data = append(data,
		row(resultAt, "ResultRow", outStart, int64(ncol), 0, Null(), 0, out),
		row(resultAt+1, "SorterNext", 1, int64(dataAt), 0, Null(), 0, ""),
	)
	returnAt := resultAt + 2
	haltAt := returnAt + 1
	txAt := haltAt + 1
	data = append(data,
		row(returnAt, "Return", returnReg, 0, 0, Null(), 0, ""),
		row(haltAt, "Halt", 0, 0, 0, Null(), 0, ""),
		row(txAt, "Transaction", 0, 0, 1, Text("0"), 1, "usesStmtJournal=0"),
		row(txAt+1, "Goto", 0, 1, 0, Null(), 0, ""),
	)
	// Patch addresses.
	data[0][3] = Int(int64(txAt))
	data[0][7] = Text("Start at " + strconv.Itoa(txAt))
	data[rewindAt][3] = Int(int64(afterLoops))
	data[loopAt+1][3] = Int(int64(afterLoops - 1))
	data[loopAt+1][7] = Text("if r[1]==NULL goto " + strconv.Itoa(afterLoops-1))
	data[loopAt+3][3] = Int(int64(afterLoops - 1))
	data[bodyAt][3] = Int(int64(afterLoops - 1))
	data[seqAt][3] = Int(int64(moveAt))
	data[seqAt][7] = Text("if( cursor[1].ctr++ ) pc = " + strconv.Itoa(moveAt))
	data[jumpAt][2] = Int(int64(gosubAt))
	data[jumpAt][3] = Int(int64(insertAt))
	data[jumpAt][4] = Int(int64(gosubAt))
	data[gosubAt][3] = Int(int64(subAt))
	data[flushGosubAt][3] = Int(int64(subAt))
	data[flushGosubAt+1][3] = Int(int64(haltAt))
	data[subAt][3] = Int(int64(sortAt))
	data[sortAt][3] = Int(int64(haltAt))
	return data, true
}
