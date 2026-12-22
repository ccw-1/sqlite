package sqlite

import (
	"strconv"
	"strings"
)

type indexStat struct {
	rows int64
	avg  []int64
}

// loadIndexStats returns the ANALYZE statistics, cached per file change counter so a
// statement does not scan sqlite_stat1 again. Any commit advances the counter, so a
// write or an ANALYZE on this file invalidates the cache.
func (db *DB) loadIndexStats() map[string]*indexStat {
	if db.indexStatsValid && db.indexStatsCounter == db.hdr.FileChangeCounter &&
		db.indexStatsCookie == db.hdr.SchemaCookie {
		return db.indexStats
	}
	stats := db.readIndexStats()
	db.indexStats = stats
	db.indexStatsCounter = db.hdr.FileChangeCounter
	db.indexStatsCookie = db.hdr.SchemaCookie
	db.indexStatsValid = true
	return stats
}

func (db *DB) readIndexStats() map[string]*indexStat {
	tab, err := db.tableLookup("sqlite_stat1")
	if err != nil || tab == nil || tab.RootPage == 0 {
		return nil
	}
	out := make(map[string]*indexStat)
	_ = db.scanTable(tab, func(rowid int64, vals []Value) error {
		if len(vals) < 3 || vals[1].Kind == KindNull {
			return nil
		}
		name := foldName(vals[1].Text(EncUTF8))
		fields := strings.Fields(vals[2].Text(EncUTF8))
		if len(fields) == 0 {
			return nil
		}
		st := &indexStat{}
		if n, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
			st.rows = n
		}
		for _, f := range fields[1:] {
			n, err := strconv.ParseInt(f, 10, 64)
			if err != nil {
				n = 1
			}
			st.avg = append(st.avg, n)
		}
		out[name] = st
		return nil
	})
	return out
}

func indexPlanEstimate(plan *indexPlan, st *indexStat) int64 {
	if st == nil || st.rows <= 0 {
		return -1
	}
	est := st.rows
	if len(plan.points) > 0 && plan.pointsCol >= 0 && plan.pointsCol < len(st.avg) {
		// An IN list seeks one value at a time. sqlite_stat1 gives the
		// average number of rows per distinct prefix through that column.
		est = st.avg[plan.pointsCol] * int64(len(plan.points))
	} else if len(plan.prefix) > 0 && len(plan.prefix) <= len(st.avg) {
		est = st.avg[len(plan.prefix)-1]
	} else if plan.rangeCol >= 0 {
		// A range is much less selective than an equality. Dividing by
		// the number of distinct values makes a range on a high-cardinality
		// column look artificially cheap and can beat an equality on
		// another index. C uses a fixed fraction for a range. Two bounds
		// are more selective than one.
		if plan.lo != nil && plan.hi != nil {
			est = st.rows / 16
		} else {
			est = st.rows / 4
		}
	}
	if est < 1 {
		est = 1
	}
	return est
}
