package sqlite

// valueArena hands out rows of Values that stay valid for the life of the
// arena. Chunks never move, so a slice handed out once keeps pointing at the
// same memory while later rows are added.
type valueArena struct {
	chunks  [][]Value
	cur     []Value
	curPos  int
	maxSize int
}

func (a *valueArena) alloc(n int) []Value {
	if n <= 0 {
		n = 1
	}
	if a.maxSize == 0 {
		a.maxSize = 1024
	}
	if a.cur == nil || a.curPos+n > len(a.cur) {
		size := a.maxSize
		if n > size {
			size = n
		}
		a.cur = make([]Value, size)
		a.chunks = append(a.chunks, a.cur)
		a.curPos = 0
	}
	out := a.cur[a.curPos : a.curPos+n : a.curPos+n]
	a.curPos += n
	return out
}

// copyOf appends a copy of vals to the arena.
func (a *valueArena) copyOf(vals []Value) []Value {
	out := a.alloc(len(vals))
	copy(out, vals)
	return out
}
