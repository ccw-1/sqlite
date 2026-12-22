package sqlite

import (
	"strconv"
	"strings"
)

// explainIndexedINGroupTopN builds the per-group top-N program C uses for
// ORDER BY <group prefix>,<sort keys> LIMIT n. The caller has verified the
// IN-list and covering-index shape.
func (db *DB) explainIndexedINGroupTopN(tab *Table, idx *Index, inCol int, src, order []int, orderDesc []bool, groupN int, sortCols []int, list []explainSimpleLit, keyFmt, sortFmt, affCode string, limit int64, limitParam int, offset int64, offsetParam int, hasOffset bool) [][]Value {
	_ = order
	_ = orderDesc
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
	nkey, ncol := len(sortCols), len(src)
	groupKeyStart := int64(6)
	inColReg, subReg, litReg, recReg, totalReg := int64(2), int64(3), int64(4), int64(5), int64(1)
	if hasOffset {
		groupKeyStart = 8
		inColReg, subReg, litReg, recReg, totalReg = 4, 5, 6, 7, 3
	}
	sortKeyStart := groupKeyStart + int64(groupN)
	seqReg := sortKeyStart + int64(nkey)
	nonKeyStart := seqReg + 1
	nonKeyCount := ncol - nkey
	recordLen := int64(nkey + 1 + nonKeyCount)
	recordReg := sortKeyStart + int64(nkey+ncol+1)
	savedReg := recordReg + 1
	returnReg := savedReg + int64(groupN)
	topCount := recordLen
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
	compareFmt := "k(" + strconv.Itoa(groupN+nkey) + "," + strings.TrimSuffix(strings.Repeat("B,", groupN+nkey), ",") + ")"
	row := func(addr int, opcode string, p1, p2, p3 int64, p4 Value, p5 int64, comment string) []Value {
		return []Value{Int(int64(addr)), Text(opcode), Int(p1), Int(p2), Int(p3), p4, Int(p5), Text(comment)}
	}
	data := [][]Value{
		row(0, "Init", 0, 0, 0, Null(), 0, "Start at 0"),
		row(1, "OpenEphemeral", 1, topCount, 0, Text(sortFmt), 0,
			"nColumn="+strconv.FormatInt(topCount, 10)),
	}
	zeroGotoAt, paramIfNotAt := -1, -1
	if limitParam != 0 {
		data = append(data,
			row(len(data), "Variable", int64(limitParam), 1, 0, Null(), 0,
				"r[1]=parameter("+strconv.Itoa(limitParam)+")"),
			row(len(data)+1, "MustBeInt", 1, 0, 0, Null(), 0, "LIMIT counter"),
		)
		paramIfNotAt = len(data)
		data = append(data, row(len(data), "IfNot", 1, 0, 0, Null(), 0, ""))
	} else {
		data = append(data, row(len(data), "Integer", limit, 1, 0, Null(), 0,
			"r[1]="+strconv.FormatInt(limit, 10)+"; LIMIT counter"))
		if limit == 0 {
			zeroGotoAt = len(data)
			data = append(data, row(len(data), "Goto", 0, 0, 0, Null(), 0, ""))
		}
	}
	if hasOffset {
		if offsetParam != 0 {
			data = append(data,
				row(len(data), "Variable", int64(offsetParam), 2, 0, Null(), 0,
					"r[2]=parameter("+strconv.Itoa(offsetParam)+")"),
				row(len(data)+1, "MustBeInt", 2, 0, 0, Null(), 0, "OFFSET counter"),
			)
		} else {
			data = append(data,
				row(len(data), "Integer", offset, 2, 0, Null(), 0,
					"r[2]="+strconv.FormatInt(offset, 10)),
				row(len(data)+1, "MustBeInt", 2, 0, 0, Null(), 0, "OFFSET counter"),
			)
		}
		data = append(data, row(len(data), "OffsetLimit", 1, 3, 2, Null(), 0,
			"if r[1]>0 then r[3]=r[1]+max(0,r[2]) else r[3]=(-1); LIMIT+OFFSET"))
	}
	data = append(data, row(len(data), "OpenRead", 2, int64(idx.RootPage), 0, Text(keyFmt), 2,
		"root="+strconv.FormatInt(int64(idx.RootPage), 10)+" iDb=0; "+idx.Name))
	beginAt := len(data)
	data = append(data, row(beginAt, "BeginSubrtn", 0, subReg, 0, Null(), 0,
		"r["+strconv.FormatInt(subReg, 10)+"]=NULL"))
	onceAt := len(data)
	data = append(data,
		row(onceAt, "Once", 0, 0, 0, Null(), 0, ""),
		row(onceAt+1, "OpenEphemeral", 3, 1, 0, Text("k(1,B)"), 0, "nColumn=1; RHS of IN operator"),
	)
	for j, lit := range list {
		a := onceAt + 2 + 3*j
		data = append(data,
			row(a, lit.op, lit.p1, litReg, lit.p3, lit.p4, 0,
				"r["+strconv.FormatInt(litReg, 10)+"]="+lit.text),
			row(a+1, "MakeRecord", litReg, 1, recReg, Text(explainINAffinity(tab.Columns[inCol].affinity)), 0,
				"r["+strconv.FormatInt(recReg, 10)+"]=mkrec(r["+strconv.FormatInt(litReg, 10)+"])"),
			row(a+2, "IdxInsert", 3, recReg, litReg, Int(1), 0,
				"key=r["+strconv.FormatInt(recReg, 10)+"]"),
		)
	}
	nullAt := onceAt + 2 + 3*len(list)
	retAt := nullAt + 1
	data = append(data,
		row(nullAt, "NullRow", 3, 0, 0, Null(), 0, ""),
		row(retAt, "Return", subReg, int64(onceAt), 1, Null(), 0, ""),
	)
	data[onceAt][3] = Int(int64(retAt))
	rewindOp, nextOp := "Rewind", "Next"
	seekOp, idxOp := "SeekGE", "IdxGT"
	if len(orderDesc) > 0 && orderDesc[0] {
		rewindOp, nextOp = "Last", "Prev"
		seekOp, idxOp = "SeekLE", "IdxLT"
	}
	rewindAt := len(data)
	data = append(data, row(rewindAt, rewindOp, 3, 0, 0, Null(), 0, ""))
	loopAt := len(data)
	data = append(data,
		row(loopAt, "Column", 3, 0, inColReg, Null(), 0,
			"r["+strconv.FormatInt(inColReg, 10)+"]= cursor 3 column 0"),
		row(loopAt+1, "IsNull", inColReg, 0, 0, Null(), 0, ""),
		row(loopAt+2, "Affinity", inColReg, 1, 0, Text(affCode), 0,
			"affinity(r["+strconv.FormatInt(inColReg, 10)+"])"),
		row(loopAt+3, seekOp, 2, 0, inColReg, Int(1), 0,
			"key=r["+strconv.FormatInt(inColReg, 10)+"]"),
	)
	bodyAt := len(data)
	data = append(data, row(bodyAt, idxOp, 2, 0, inColReg, Int(1), 0,
		"key=r["+strconv.FormatInt(inColReg, 10)+"]"))
	at := bodyAt + 1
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
	data = append(data, row(at, "Sequence", 1, seqReg, 0, Null(), 0,
		"r["+strconv.FormatInt(seqReg, 10)+"]=cursor[1].ctr++"))
	at++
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
	recFrom := "r[" + strconv.FormatInt(sortKeyStart, 10) + ".." + strconv.FormatInt(sortKeyStart+recordLen-1, 10) + "]"
	data = append(data, row(at, "MakeRecord", sortKeyStart, recordLen, recordReg, Null(), 0,
		"r["+strconv.FormatInt(recordReg, 10)+"]=mkrec("+recFrom+")"))
	at++
	ifNotSeqAt := at
	data = append(data, row(at, "IfNot", seqReg, 0, 0, Null(), 0, ""))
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
	limitCheckAt := at
	data = append(data, row(at, "IfNot", totalReg, 0, 0, Null(), 0, ""))
	at++
	moveComment := "r[" + strconv.FormatInt(savedReg, 10) + "]=r[" + strconv.FormatInt(groupKeyStart, 10) + "]"
	if groupN > 1 {
		moveComment = "r[" + strconv.FormatInt(savedReg, 10) + ".." + strconv.FormatInt(savedReg+int64(groupN)-1, 10) + "]=r[" + strconv.FormatInt(groupKeyStart, 10) + ".." + strconv.FormatInt(groupKeyStart+int64(groupN)-1, 10) + "]"
	}
	moveAt := at
	data = append(data, row(at, "Move", groupKeyStart, savedReg, int64(groupN), Null(), 0, moveComment))
	at++
	ifNotZeroAt := at
	data = append(data,
		row(at, "IfNotZero", totalReg, 0, 0, Null(), 0, ""),
		row(at+1, "Last", 1, 0, 0, Null(), 0, ""),
	)
	idxLEAt := at + 2
	data = append(data, row(idxLEAt, "IdxLE", 1, 0, sortKeyStart, Int(int64(nkey)), 0, ""))
	deleteAt := idxLEAt + 1
	data = append(data, row(deleteAt, "Delete", 1, 0, 0, Null(), 0, ""))
	insertAt := deleteAt + 1
	data = append(data,
		row(insertAt, "IdxInsert", 1, recordReg, sortKeyStart, Int(recordLen), 0,
			"key=r["+strconv.FormatInt(recordReg, 10)+"]"),
		row(insertAt+1, nextOp, 2, int64(bodyAt), 0, Null(), 0, ""),
		row(insertAt+2, nextOp, 3, int64(loopAt), 0, Null(), 0, ""),
	)
	afterLoops := insertAt + 3
	flushGosubAt := afterLoops
	data = append(data,
		row(flushGosubAt, "Gosub", returnReg, 0, 0, Null(), 0, ""),
		row(flushGosubAt+1, "Goto", 0, 0, 0, Null(), 0, ""),
	)
	flushAt := flushGosubAt + 2
	sortAt := flushAt
	sortLoop := sortAt + 1
	data = append(data, row(sortAt, "Sort", 1, 0, 0, Null(), 0, ""))
	at = sortLoop
	ifPosAt := -1
	if hasOffset {
		ifPosAt = at
		data = append(data,
			row(at, "IfPos", 2, 0, 1, Null(), 0, ""),
			row(at+1, "AddImm", 1, -1, 0, Null(), 0, "r[1]=r[1]+-1"),
		)
		at += 2
	}
	for i := len(src) - 1; i >= 0; i-- {
		c := src[i]
		field := 0
		if j, ok := sortKey[c]; ok {
			field = j
		} else {
			field = nkey + 1 + nonKeyIndex[c]
		}
		reg := nonKeyStart + int64(i)
		data = append(data, row(at, "Column", 1, int64(field), reg, Null(), 0,
			"r["+strconv.FormatInt(reg, 10)+"]="+tab.Columns[c].Name))
		at++
	}
	outStart := nonKeyStart
	out := "output=r[" + strconv.FormatInt(outStart, 10) + "]"
	if ncol > 1 {
		out = "output=r[" + strconv.FormatInt(outStart, 10) + ".." + strconv.FormatInt(outStart+int64(ncol)-1, 10) + "]"
	}
	resultAt := at
	nextSortAt := sortLoop
	if hasOffset {
		nextSortAt = ifPosAt
	}
	data = append(data,
		row(resultAt, "ResultRow", outStart, int64(ncol), 0, Null(), 0, out),
		row(resultAt+1, "Next", 1, int64(nextSortAt), 0, Null(), 0, ""),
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
	data[loopAt+1][7] = Text("if r[" + strconv.FormatInt(inColReg, 10) + "]==NULL goto " + strconv.Itoa(afterLoops-1))
	data[loopAt+3][3] = Int(int64(afterLoops - 1))
	data[bodyAt][3] = Int(int64(afterLoops - 1))
	data[ifNotSeqAt][3] = Int(int64(moveAt))
	data[jumpAt][2] = Int(int64(gosubAt))
	data[jumpAt][3] = Int(int64(ifNotZeroAt))
	data[jumpAt][4] = Int(int64(gosubAt))
	data[gosubAt][3] = Int(int64(flushAt))
	data[limitCheckAt][3] = Int(int64(haltAt))
	data[ifNotZeroAt][3] = Int(int64(insertAt))
	data[ifNotZeroAt][7] = Text("if r[" + strconv.FormatInt(totalReg, 10) + "]!=0 then r[" + strconv.FormatInt(totalReg, 10) + "]--, goto " + strconv.Itoa(insertAt))
	idxLETarget := afterLoops - 2
	sortPrefix := true
	for i, c := range sortCols {
		if colPos(c) != groupN+i || orderDesc[groupN+i] != orderDesc[0] {
			sortPrefix = false
			break
		}
	}
	if sortPrefix {
		idxLETarget = afterLoops - 1
	}
	data[idxLEAt][3] = Int(int64(idxLETarget))
	data[idxLEAt][7] = Text("key=r[" + strconv.FormatInt(sortKeyStart, 10) + "]")
	if nkey > 1 {
		data[idxLEAt][7] = Text("key=r[" + strconv.FormatInt(sortKeyStart, 10) + ".." + strconv.FormatInt(sortKeyStart+int64(nkey)-1, 10) + "]")
	}
	data[flushGosubAt][3] = Int(int64(flushAt))
	data[flushGosubAt+1][3] = Int(int64(haltAt))
	data[sortAt][3] = Int(int64(haltAt))
	if zeroGotoAt >= 0 {
		data[zeroGotoAt][3] = Int(int64(haltAt))
	}
	if paramIfNotAt >= 0 {
		data[paramIfNotAt][3] = Int(int64(haltAt))
	}
	if ifPosAt >= 0 {
		data[ifPosAt][3] = Int(int64(resultAt + 1))
		data[ifPosAt][7] = Text("if r[2]>0 then r[2]-=1, goto " + strconv.Itoa(resultAt+1) + "; OFFSET")
	}
	return data
}
