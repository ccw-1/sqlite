package sqlite

import (
	"encoding/gob"
	"hash/fnv"
	"io"
	"os"
)

type aggSnapshot struct {
	Count, N, SumI int64
	SumF           float64
	AllInt         bool
	HasBest        bool
	Best           Value
	Concat         string
	HasConcat      bool
	LeadSep        string
	Items          []concatItem
	Seen           []string
	JSONVals       []Value
	JSONKeys       []Value
}

type groupSnapshot struct {
	Key   []Value
	First []Value
	Accs  []aggSnapshot
}

type groupSpill struct {
	files    []*os.File
	encoders []*gob.Encoder
	paths    []string
	parts    int
}

func newGroupSpill(parts int, dir string) (*groupSpill, error) {
	s := &groupSpill{parts: parts}
	for i := 0; i < parts; i++ {
		f, err := os.CreateTemp(dir, "sqlite-group-*")
		if err != nil {
			s.close()
			return nil, err
		}
		s.files = append(s.files, f)
		s.encoders = append(s.encoders, gob.NewEncoder(f))
		s.paths = append(s.paths, f.Name())
	}
	return s, nil
}

func groupPart(key string, parts int) int {
	h := fnv.New32a()
	h.Write([]byte(key))
	return int(h.Sum32() % uint32(parts))
}

func (b *groupBuilder) spillAll() error {
	if len(b.groups) == 0 {
		return nil
	}
	if b.spill == nil {
		s, err := newGroupSpill(64, b.db.tempStoreDir)
		if err != nil {
			return err
		}
		b.spill = s
	}
	for _, g := range b.groups {
		if err := b.spill.write(g, b.specs); err != nil {
			return err
		}
	}
	b.groups = nil
	b.byKey = make(map[string]*groupData)
	// The integer-key map has to be cleared as well: its groups went to the spill file, so
	// a later row for one of those keys must start a new group rather than add to a group
	// nothing reads any more.
	if b.byInt != nil {
		b.byInt = make(map[int64]*groupData)
	}
	return nil
}

func (s *groupSpill) write(g *groupData, specs []*aggExpr) error {
	snap := groupSnapshot{Key: g.key}
	if g.first != nil {
		snap.First = g.first.vals
	}
	for _, spec := range specs {
		a := g.accs[spec]
		if a == nil {
			snap.Accs = append(snap.Accs, aggSnapshot{AllInt: true})
			continue
		}
		snap.Accs = append(snap.Accs, aggSnapshot{
			Count: a.count, N: a.n, SumI: a.sumI, SumF: a.sumF,
			AllInt: a.allInt, HasBest: a.hasBest, Best: a.best,
			Concat: a.concat, HasConcat: a.hasConcat, LeadSep: a.leadSep,
			Items:    append([]concatItem(nil), a.items...),
			Seen:     mapKeys(a.seen),
			JSONVals: append([]Value(nil), a.jsonVals...),
			JSONKeys: append([]Value(nil), a.jsonKeys...),
		})
	}
	part := groupPart(groupKey(g.key), s.parts)
	return s.encoders[part].Encode(&snap)
}

func (s *groupSpill) merge(specs []*aggExpr) ([]*groupData, error) {
	if err := s.flush(); err != nil {
		return nil, err
	}
	byKey := make(map[string]*groupData)
	var groups []*groupData
	for _, f := range s.files {
		if _, err := f.Seek(0, 0); err != nil {
			return nil, err
		}
		dec := gob.NewDecoder(f)
		for {
			var snap groupSnapshot
			err := dec.Decode(&snap)
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			key := groupKey(snap.Key)
			g := byKey[key]
			if g == nil {
				g = &groupData{key: snap.Key, accs: make(map[*aggExpr]*aggState), agg: make(map[*aggExpr]Value)}
				if snap.First != nil {
					g.first = &groupRow{vals: snap.First}
				}
				for _, spec := range specs {
					g.accs[spec] = &aggState{spec: spec, allInt: true}
				}
				byKey[key] = g
				groups = append(groups, g)
			}
			for i, spec := range specs {
				if i >= len(snap.Accs) {
					continue
				}
				a := g.accs[spec]
				s := snap.Accs[i]
				a.count += s.Count
				a.n += s.N
				a.sumI += s.SumI
				a.sumF += s.SumF
				a.allInt = a.allInt && s.AllInt
				a.jsonVals = append(a.jsonVals, s.JSONVals...)
				a.jsonKeys = append(a.jsonKeys, s.JSONKeys...)
				if len(s.Seen) > 0 {
					if a.seen == nil {
						a.seen = make(map[string]bool)
					}
					for _, key := range s.Seen {
						a.seen[key] = true
					}
				}
				if len(s.Items) > 0 {
					a.items = append(a.items, s.Items...)
					a.hasConcat = true
				} else if s.HasConcat {
					if !a.hasConcat {
						a.concat, a.leadSep, a.hasConcat = s.Concat, s.LeadSep, true
					} else {
						a.concat += s.LeadSep + s.Concat
					}
				}
				if s.HasBest {
					if !a.hasBest {
						a.best, a.hasBest = s.Best, true
					} else if spec.name == "min" {
						if compareValues(s.Best, a.best) < 0 {
							a.best = s.Best
						}
					} else if compareValues(s.Best, a.best) > 0 {
						a.best = s.Best
					}
				}
			}
		}
	}
	return groups, nil
}

func (s *groupSpill) flush() error { return nil }

func (s *groupSpill) close() {
	for _, f := range s.files {
		if f != nil {
			f.Close()
		}
	}
	for _, p := range s.paths {
		os.Remove(p)
	}
	s.files = nil
	s.encoders = nil
	s.paths = nil
}

func (db *DB) SetGroupSpillGroups(n int) {
	if n < 0 {
		n = 0
	}
	db.groupSpillGroups = n
}

func mapKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
