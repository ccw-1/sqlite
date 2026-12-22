package sqlite

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// Full text auxiliary functions (bm25, highlight, snippet).
//
// SQLite passes these the full text table as the first argument, for example
// bm25(ft) or highlight(ft, 1, '[', ']'). The table name is a token, not a
// value, so the resolver records it on the function node and the query setup
// attaches the MATCH query and corpus statistics before rows are read.

// ftsPhraseSpec is one phrase of the query, in query order.
type ftsPhraseSpec struct {
	words  []string
	prefix bool
}

// ftsCorpus holds the statistics bm25 needs for the whole table.
type ftsCorpus struct {
	docs   int
	tokens int
	df     []int
}

// ftsAuxSpec is attached to a bm25, highlight or snippet call.
type ftsAuxSpec struct {
	kind        string
	offset      int
	width       int
	hidesText   bool
	contentless bool
	phrases     []ftsPhraseSpec
	corpus      *ftsCorpus
	tok         *ftsTokenizer
}

// isForeignFTSAuxFunc reports a name that belongs to the fts3 and fts4 modules rather than
// to fts5: offsets, matchinfo and the optimize function. This SQLite's fts5 registers bm25,
// highlight and snippet only, and answers these three with "unable to use function ... in
// the requested context", which is the message to give here as well.
func isForeignFTSAuxFunc(name string) bool {
	switch strings.ToLower(name) {
	case "offsets", "matchinfo", "optimize":
		return true
	}
	return false
}

func isFTSAuxFunc(name string) bool {
	switch strings.ToLower(name) {
	case "bm25", "highlight", "snippet":
		return true
	}
	return false
}

func ftsCollectPhrases(q *ftsQuery, out *[]ftsPhraseSpec) {
	if q == nil {
		return
	}
	if q.op == 0 {
		if q.term != nil && len(q.term.words) > 0 {
			*out = append(*out, ftsPhraseSpec{words: q.term.words, prefix: q.term.prefix})
		}
		return
	}
	if q.op == '!' {
		// fts5 clears the position lists of the NOT side, so it never
		// contributes a phrase frequency.
		return
	}
	ftsCollectPhrases(q.left, out)
	ftsCollectPhrases(q.right, out)
}

func ftsPhraseAt(toks []ftsTok, ph ftsPhraseSpec, i int) bool {
	if i+len(ph.words) > len(toks) {
		return false
	}
	for j, w := range ph.words {
		if j == len(ph.words)-1 && ph.prefix {
			if !strings.HasPrefix(toks[i+j].word, w) {
				return false
			}
			continue
		}
		if toks[i+j].word != w {
			return false
		}
	}
	return true
}

// ftsInst is one phrase occurrence. start is a token position in the column.
type ftsInst struct {
	phrase int
	col    int
	start  int
	size   int
}

func ftsInstances(cols [][]ftsTok, phrases []ftsPhraseSpec) []ftsInst {
	var out []ftsInst
	for c, toks := range cols {
		for pi, ph := range phrases {
			for i := 0; i+len(ph.words) <= len(toks); i++ {
				if ftsPhraseAt(toks, ph, i) {
					out = append(out, ftsInst{phrase: pi, col: c, start: i, size: len(ph.words)})
				}
			}
		}
	}
	// fts5 reports instances in position order, and the snippet scoring
	// depends on that order.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].col != out[j].col {
			return out[i].col < out[j].col
		}
		if out[i].start != out[j].start {
			return out[i].start < out[j].start
		}
		return out[i].phrase < out[j].phrase
	})
	return out
}

// ftsRowColumns tokenizes the full text columns of one relation row.
func ftsRowColumns(vals []Value, offset, width int, tk *ftsTokenizer) [][]ftsTok {
	if tk == nil {
		tk = ftsDefaultTokenizer()
	}
	cols := make([][]ftsTok, width)
	for c := 0; c < width; c++ {
		cols[c] = tk.spans(ftsColumnText(vals, offset+c))
	}
	return cols
}

// ftsSpecColumns reads the text columns of one row for an auxiliary function,
// using the hidden stored text of a contentless or external content table.
func ftsSpecColumns(spec *ftsAuxSpec, vals []Value) [][]ftsTok {
	off := spec.offset
	if spec.hidesText {
		off += spec.width
	}
	return ftsRowColumns(vals, off, spec.width, spec.tok)
}

func ftsColumnText(vals []Value, i int) string {
	if i < 0 || i >= len(vals) {
		return ""
	}
	return funcBytesText(vals[i])
}

func ftsDocSize(cols [][]ftsTok) int {
	n := 0
	for _, c := range cols {
		n += len(c)
	}
	return n
}

// ftsCorpusStats walks the relation rows once to build bm25 statistics.
func ftsCorpusStats(rows [][]Value, spec *ftsAuxSpec) *ftsCorpus {
	corpus := &ftsCorpus{docs: len(rows), df: make([]int, len(spec.phrases))}
	for _, vals := range rows {
		cols := ftsSpecColumns(spec, vals)
		corpus.tokens += ftsDocSize(cols)
		seen := make([]bool, len(spec.phrases))
		for _, inst := range ftsInstances(cols, spec.phrases) {
			seen[inst.phrase] = true
		}
		for i, ok := range seen {
			if ok {
				corpus.df[i]++
			}
		}
	}
	return corpus
}

// prepareFTSAux attaches query and corpus context to the auxiliary functions
// of a statement whose relations are ready.
func (db *DB) prepareFTSAux(q *selectQuery, ts []joinTable) {
	var nodes []qexpr
	for i := range q.items {
		collectFTSNodes(q.items[i].expr, &nodes)
	}
	collectFTSNodes(q.where, &nodes)
	for _, e := range q.group {
		collectFTSNodes(e, &nodes)
	}
	collectFTSNodes(q.having, &nodes)
	for i := range q.order {
		collectFTSNodes(q.order[i].expr, &nodes)
	}
	for i := range q.from {
		collectFTSNodes(q.from[i].on, &nodes)
	}
	if len(nodes) == 0 {
		return
	}
	patterns := map[int]string{}
	collectFTSMatchPatterns(q.where, patterns)
	for _, n := range nodes {
		table := ""
		kind := "bm25"
		switch x := n.(type) {
		case *funcExpr:
			if !isFTSAuxFunc(x.name) || x.ftsTable == "" {
				continue
			}
			table = x.ftsTable
			kind = strings.ToLower(x.name)
		case *qcol:
			if x.rankTable == "" {
				continue
			}
			table = x.rankTable
		default:
			continue
		}
		jt := findJoinTable(ts, table)
		if jt == nil || !jt.fts {
			continue
		}
		spec := &ftsAuxSpec{kind: kind, offset: jt.offset, width: len(jt.names), tok: jt.ftsTok,
			hidesText: jt.ftsHides, contentless: jt.ftsContentless}
		if spec.tok == nil {
			spec.tok = ftsDefaultTokenizer()
		}
		if pat, ok := patterns[jt.offset]; ok {
			if query, err := parseFTSQueryTok(pat, spec.tok); err == nil {
				ftsCollectPhrases(query, &spec.phrases)
			}
		}
		if spec.kind == "bm25" && len(spec.phrases) > 0 {
			spec.corpus = ftsCorpusStats(jt.rows, spec)
		}
		if x, ok := n.(*qcol); ok {
			x.ftsRank = spec
		} else {
			n.(*funcExpr).ftsAux = spec
		}
	}
}

func collectFTSNodes(e qexpr, out *[]qexpr) {
	switch x := e.(type) {
	case nil:
		return
	case *funcExpr:
		*out = append(*out, x)
		for _, a := range x.args {
			collectFTSNodes(a, out)
		}
	case *qcol:
		*out = append(*out, x)
	case *qbin:
		collectFTSNodes(x.left, out)
		collectFTSNodes(x.right, out)
	case *qarith:
		collectFTSNodes(x.left, out)
		collectFTSNodes(x.right, out)
	case *qbit:
		collectFTSNodes(x.left, out)
		collectFTSNodes(x.right, out)
	case *qconcat:
		collectFTSNodes(x.left, out)
		collectFTSNodes(x.right, out)
	case *qneg:
		collectFTSNodes(x.e, out)
	case *qnot:
		collectFTSNodes(x.e, out)
	case *qisnull:
		collectFTSNodes(x.e, out)
	case *qisbool:
		collectFTSNodes(x.e, out)
	case *qcast:
		collectFTSNodes(x.e, out)
	case *qcollate:
		collectFTSNodes(x.e, out)
	case *qlike:
		collectFTSNodes(x.left, out)
		collectFTSNodes(x.pattern, out)
		collectFTSNodes(x.escape, out)
	case *qbetween:
		collectFTSNodes(x.left, out)
		collectFTSNodes(x.lo, out)
		collectFTSNodes(x.hi, out)
	case *qcase:
		collectFTSNodes(x.base, out)
		collectFTSNodes(x.els, out)
		for _, w := range x.whens {
			collectFTSNodes(w.when, out)
			collectFTSNodes(w.then, out)
		}
	case *inExpr:
		collectFTSNodes(x.left, out)
		for _, a := range x.list {
			collectFTSNodes(a, out)
		}
	case *qmatches:
		collectFTSNodes(x.left, out)
		collectFTSNodes(x.pattern, out)
	case *windowExpr:
		for _, a := range x.args {
			collectFTSNodes(a, out)
		}
		collectFTSNodes(x.filter, out)
	}
}

func collectFTSMatchPatterns(e qexpr, out map[int]string) {
	switch x := e.(type) {
	case nil:
		return
	case *qmatches:
		if x.valid {
			if lit, ok := x.pattern.(*qlit); ok && lit.v.Kind != KindNull {
				out[x.relOffset] = lit.v.Text(EncUTF8)
			}
			collectFTSMatchPatterns(x.left, out)
			collectFTSMatchPatterns(x.pattern, out)
			return
		}
		collectFTSMatchPatterns(x.left, out)
		collectFTSMatchPatterns(x.pattern, out)
	case *qbin:
		collectFTSMatchPatterns(x.left, out)
		collectFTSMatchPatterns(x.right, out)
	case *qnot:
		collectFTSMatchPatterns(x.e, out)
	case *qarith:
		collectFTSMatchPatterns(x.left, out)
		collectFTSMatchPatterns(x.right, out)
	case *qbit:
		collectFTSMatchPatterns(x.left, out)
		collectFTSMatchPatterns(x.right, out)
	case *qconcat:
		collectFTSMatchPatterns(x.left, out)
		collectFTSMatchPatterns(x.right, out)
	case *qisnull:
		collectFTSMatchPatterns(x.e, out)
	case *qisbool:
		collectFTSMatchPatterns(x.e, out)
	case *qcast:
		collectFTSMatchPatterns(x.e, out)
	case *qcollate:
		collectFTSMatchPatterns(x.e, out)
	case *qlike:
		collectFTSMatchPatterns(x.left, out)
		collectFTSMatchPatterns(x.pattern, out)
	case *qbetween:
		collectFTSMatchPatterns(x.left, out)
		collectFTSMatchPatterns(x.lo, out)
		collectFTSMatchPatterns(x.hi, out)
	case *qcase:
		collectFTSMatchPatterns(x.base, out)
		collectFTSMatchPatterns(x.els, out)
		for _, w := range x.whens {
			collectFTSMatchPatterns(w.when, out)
			collectFTSMatchPatterns(w.then, out)
		}
	}
}

func ftsClampedInt(v Value) int64 {
	n, err := valueInt(v)
	if err != nil {
		return 0
	}
	return n
}

func (e *funcExpr) evalFTSAux(rowid int64, vals []Value) (Value, error) {
	spec := e.ftsAux
	args := make([]Value, len(e.args)-1)
	for i, a := range e.args[1:] {
		v, err := a.eval(rowid, vals)
		if err != nil {
			return Value{}, err
		}
		args[i] = v
	}
	// bm25 scores the indexed text, highlight and snippet mark the content
	// columns the query projects. For a contentless table the two differ, and
	// highlight and snippet return NULL.
	stored := ftsSpecColumns(spec, vals)
	cols := ftsRowColumns(vals, spec.offset, spec.width, spec.tok)
	switch spec.kind {
	case "bm25":
		return ftsBM25(spec, stored, args), nil
	case "highlight":
		if spec.contentless {
			return Null(), nil
		}
		if len(args) != 3 {
			return Value{}, fmt.Errorf("%w: wrong number of arguments to function highlight()", ErrSyntax)
		}
		col := int(ftsClampedInt(args[0]))
		if col < 0 || col >= spec.width || args[1].Kind == KindNull || args[2].Kind == KindNull {
			return Text(""), nil
		}
		text := ftsColumnText(vals, spec.offset+col)
		toks := cols[col]
		if len(toks) == 0 {
			return Text(text), nil
		}
		insts := ftsInstances(cols, spec.phrases)
		runs := ftsRunIntervals(insts, col)
		out := ftsRenderRuns(text, toks, runs, 0, len(toks)-1,
			args[1].Text(EncUTF8), args[2].Text(EncUTF8))
		return Text(out + text[toks[len(toks)-1].end:]), nil
	case "snippet":
		if len(args) != 5 {
			return Value{}, fmt.Errorf("%w: wrong number of arguments to function snippet()", ErrSyntax)
		}
		if col := ftsClampedInt(args[0]); col >= int64(spec.width) {
			return Value{}, fmt.Errorf("snippet() column %d is out of range", col)
		}
		if spec.contentless {
			return Null(), nil
		}
		return Text(ftsSnippet(spec, vals, cols, args)), nil
	}
	return Null(), nil
}

func ftsBM25(spec *ftsAuxSpec, cols [][]ftsTok, args []Value) Value {
	if spec.corpus == nil || spec.corpus.docs == 0 || spec.corpus.tokens == 0 {
		return Float(0)
	}
	freq := make([]float64, len(spec.phrases))
	for _, inst := range ftsInstances(cols, spec.phrases) {
		w := 1.0
		if inst.col < len(args) && args[inst.col].Kind != KindNull {
			if f, err := valueFloat(args[inst.col]); err == nil {
				w = f
			}
		}
		freq[inst.phrase] += w
	}
	const k1 = 1.2
	const b = 0.75
	D := float64(ftsDocSize(cols))
	n := float64(spec.corpus.docs)
	avgdl := float64(spec.corpus.tokens) / n
	score := 0.0
	for i := range spec.phrases {
		if freq[i] == 0 {
			continue
		}
		nHit := float64(spec.corpus.df[i])
		idf := math.Log((n - nHit + 0.5) / (nHit + 0.5))
		if idf <= 0 {
			idf = 1e-6
		}
		score += idf * (freq[i] * (k1 + 1.0)) / (freq[i] + k1*(1.0-b+b*D/avgdl))
	}
	return Float(-score)
}

// ftsRunIntervals merges the phrase instances of one column into runs of token
// positions. Instances merge only when they overlap or touch, so two phrases
// that happen to sit next to each other stay separate runs, as in fts5.
func ftsRunIntervals(insts []ftsInst, col int) [][2]int {
	var raw [][2]int
	for _, inst := range insts {
		if inst.col != col {
			continue
		}
		raw = append(raw, [2]int{inst.start, inst.start + inst.size - 1})
	}
	sort.Slice(raw, func(i, j int) bool {
		if raw[i][0] != raw[j][0] {
			return raw[i][0] < raw[j][0]
		}
		return raw[i][1] < raw[j][1]
	})
	var runs [][2]int
	for _, r := range raw {
		if n := len(runs); n > 0 && r[0] <= runs[n-1][1] {
			if r[1] > runs[n-1][1] {
				runs[n-1][1] = r[1]
			}
			continue
		}
		runs = append(runs, r)
	}
	return runs
}

// ftsRenderRuns copies the tokens from..to and wraps each run in markers.
func ftsRenderRuns(text string, toks []ftsTok, runs [][2]int, from, to int, open, close string) string {
	if to < from || from >= len(toks) {
		return ""
	}
	var b strings.Builder
	cursor := toks[from].start
	for _, run := range runs {
		start, end := run[0], run[1]
		if end < from || start > to {
			continue
		}
		if start < from {
			start = from
		}
		if end > to {
			end = to
		}
		b.WriteString(text[cursor:toks[start].start])
		b.WriteString(open)
		b.WriteString(text[toks[start].start:toks[end].end])
		b.WriteString(close)
		cursor = toks[end].end
	}
	b.WriteString(text[cursor:toks[to].end])
	return b.String()
}

// ftsSentenceStarts lists token positions that begin a sentence. A token
// starts a sentence when the text before it, after skipping whitespace, ends
// with a colon or full stop, and at least one whitespace character was
// skipped.
func ftsSentenceStarts(text string, toks []ftsTok) []int {
	var out []int
	for i, t := range toks {
		if i == 0 {
			out = append(out, 0)
			continue
		}
		j := t.start - 1
		for j >= 0 {
			switch text[j] {
			case ' ', '\t', '\n', '\r':
				j--
				continue
			}
			break
		}
		if j != t.start-1 && j >= 0 && (text[j] == '.' || text[j] == ':') {
			out = append(out, i)
		}
	}
	return out
}

// ftsSnippetScore scores the window that begins at token iPos.
func ftsSnippetScore(cols [][]ftsTok, insts []ftsInst, col, iPos, nToken int) (score, adj int) {
	seen := make(map[int]bool, 8)
	iFirst := -1
	iLast := 0
	for _, inst := range insts {
		if inst.col != col || inst.start < iPos || inst.start >= iPos+nToken {
			continue
		}
		if seen[inst.phrase] {
			score++
		} else {
			score += 1000
			seen[inst.phrase] = true
		}
		if iFirst < 0 {
			iFirst = inst.start
		}
		iLast = inst.start + inst.size
	}
	if iFirst < 0 {
		return 0, 0
	}
	n := len(cols[col])
	adj = iFirst - (nToken-(iLast-iFirst))/2
	if adj+nToken > n {
		adj = n - nToken
	}
	if adj < 0 {
		adj = 0
	}
	return score, adj
}

func ftsSnippet(spec *ftsAuxSpec, vals []Value, cols [][]ftsTok, args []Value) string {
	colArg := ftsClampedInt(args[0])
	open := funcBytesText(args[1])
	close := funcBytesText(args[2])
	ellipsis := funcBytesText(args[3])
	ntoken := ftsClampedInt(args[4])
	if ntoken < 0 {
		ntoken = 0
	}
	if ntoken > 64 {
		ntoken = 64
	}
	n := int(ntoken)
	if n == 0 {
		return ellipsis
	}
	insts := ftsInstances(cols, spec.phrases)
	bestCol := 0
	if colArg >= 0 {
		bestCol = int(colArg)
	}
	bestScore := 0
	bestStart := 0
	colSize := 0
	for i := 0; i < spec.width; i++ {
		if colArg >= 0 && int64(i) != colArg {
			continue
		}
		docsize := len(cols[i])
		text := ftsColumnText(vals, spec.offset+i)
		firsts := ftsSentenceStarts(text, cols[i])
		for _, inst := range insts {
			if inst.col != i {
				continue
			}
			io := inst.start
			if io > docsize {
				continue
			}
			score, adj := ftsSnippetScore(cols, insts, i, io, n)
			if score > bestScore {
				bestScore = score
				bestCol = i
				bestStart = adj
				colSize = docsize
			}
			if len(firsts) > 0 && docsize > n {
				jj := 0
				for jj < len(firsts)-1 && !(firsts[jj+1] > io) {
					jj++
				}
				if firsts[jj] < io {
					s2, _ := ftsSnippetScore(cols, insts, i, firsts[jj], n)
					if firsts[jj] == 0 {
						s2 += 120
					} else {
						s2 += 100
					}
					if s2 > bestScore {
						bestScore = s2
						bestCol = i
						bestStart = firsts[jj]
						colSize = docsize
					}
				}
			}
		}
	}
	if colSize == 0 {
		colSize = len(cols[bestCol])
	}
	text := ftsColumnText(vals, spec.offset+bestCol)
	toks := cols[bestCol]
	rangeEnd := bestStart + n - 1
	var b strings.Builder
	if bestStart > 0 {
		b.WriteString(ellipsis)
	}
	to := rangeEnd
	if to > len(toks)-1 {
		to = len(toks) - 1
	}
	if bestStart <= to {
		runs := ftsRunIntervals(insts, bestCol)
		b.WriteString(ftsRenderRuns(text, toks, runs, bestStart, to, open, close))
	}
	if rangeEnd >= colSize-1 {
		if to >= 0 && to < len(toks) {
			b.WriteString(text[toks[to].end:])
		}
	} else {
		b.WriteString(ellipsis)
	}
	return b.String()
}
