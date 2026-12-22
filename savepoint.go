package sqlite

import (
	"fmt"
)

type txSnapshot struct {
	pages        map[uint32][]byte
	dirty        map[uint32]bool
	isNew        map[uint32]bool
	original     map[uint32][]byte
	freed        map[uint32]bool
	next         uint32
	hdr          Header
	lastRowid    int64
	indexRebuild map[*Index]*Table
	wrDeleted    map[*Table]map[string]bool
	trimTo       uint32

	tables          map[string]*Table
	views           map[string]*View
	blocked         map[string]bool
	nextRow         map[uint32]int64
	indexesAll      []*Index
	indexesByTable  map[string][]*Index
	dirtyIndexes    map[*Index]*Table
	skipIndex       map[string]bool
	triggersAll     []*Trigger
	triggersByTable map[string][]*Trigger
	activeTriggers  map[string]bool
	zipBackups      map[string][]byte
}

type sqlSavepoint struct {
	name string
	snap txSnapshot
}

func clonePageMap(in map[uint32][]byte) map[uint32][]byte {
	out := make(map[uint32][]byte, len(in))
	for k, v := range in {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

func cloneBoolMap(in map[uint32]bool) map[uint32]bool {
	out := make(map[uint32]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneTableRefs(in map[*Index]*Table) map[*Index]*Table {
	out := make(map[*Index]*Table, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneWRDeleted(in map[*Table]map[string]bool) map[*Table]map[string]bool {
	out := make(map[*Table]map[string]bool, len(in))
	for k, v := range in {
		m := make(map[string]bool, len(v))
		for x, y := range v {
			m[x] = y
		}
		out[k] = m
	}
	return out
}

func (t *Tx) snapshots() txSnapshot {
	w := t.w
	s := txSnapshot{
		pages: clonePageMap(w.pages), dirty: cloneBoolMap(w.dirty), isNew: cloneBoolMap(w.isNew),
		original: clonePageMap(w.original), freed: cloneBoolMap(w.freed), next: w.next,
		hdr: w.hdr, lastRowid: w.lastRowid, indexRebuild: cloneTableRefs(w.indexRebuild),
		wrDeleted: cloneWRDeleted(w.wrDeleted), trimTo: w.trimTo,
		tables: make(map[string]*Table, len(t.tables)), views: make(map[string]*View, len(t.views)),
		blocked: make(map[string]bool, len(t.blocked)), nextRow: make(map[uint32]int64, len(t.nextRow)),
		indexesAll: append([]*Index(nil), t.indexesAll...), indexesByTable: make(map[string][]*Index, len(t.indexesByTable)),
		dirtyIndexes: cloneTableRefs(t.dirtyIndexes), skipIndex: make(map[string]bool, len(t.skipIndex)),
		triggersAll: append([]*Trigger(nil), t.triggersAll...), triggersByTable: make(map[string][]*Trigger, len(t.triggersByTable)),
		activeTriggers: make(map[string]bool, len(t.activeTriggers)),
		zipBackups:     cloneZipBackups(t.zipBackups),
	}
	for k, v := range t.tables {
		s.tables[k] = v
	}
	for k, v := range t.views {
		s.views[k] = v
	}
	for k, v := range t.blocked {
		s.blocked[k] = v
	}
	for k, v := range t.nextRow {
		s.nextRow[k] = v
	}
	for k, v := range t.indexesByTable {
		s.indexesByTable[k] = append([]*Index(nil), v...)
	}
	for k, v := range t.skipIndex {
		s.skipIndex[k] = v
	}
	for k, v := range t.triggersByTable {
		s.triggersByTable[k] = append([]*Trigger(nil), v...)
	}
	for k, v := range t.activeTriggers {
		s.activeTriggers[k] = v
	}
	return s
}

func (t *Tx) restoreSnapshot(s txSnapshot) {
	w := t.w
	w.pages = clonePageMap(s.pages)
	w.parsed = make(map[uint32]*wpPage)
	w.parsedIndex = make(map[uint32]*wpIndexPage)
	w.dirty = cloneBoolMap(s.dirty)
	w.isNew = cloneBoolMap(s.isNew)
	w.original = clonePageMap(s.original)
	w.freed = cloneBoolMap(s.freed)
	w.next = s.next
	w.hdr = s.hdr
	w.lastRowid = s.lastRowid
	w.indexRebuild = cloneTableRefs(s.indexRebuild)
	w.wrDeleted = cloneWRDeleted(s.wrDeleted)
	w.trimTo = s.trimTo
	t.tables = make(map[string]*Table, len(s.tables))
	for k, v := range s.tables {
		t.tables[k] = v
	}
	t.views = make(map[string]*View, len(s.views))
	for k, v := range s.views {
		t.views[k] = v
	}
	t.blocked = make(map[string]bool, len(s.blocked))
	for k, v := range s.blocked {
		t.blocked[k] = v
	}
	t.nextRow = make(map[uint32]int64, len(s.nextRow))
	for k, v := range s.nextRow {
		t.nextRow[k] = v
	}
	t.indexesAll = append([]*Index(nil), s.indexesAll...)
	t.indexesByTable = make(map[string][]*Index, len(s.indexesByTable))
	for k, v := range s.indexesByTable {
		t.indexesByTable[k] = append([]*Index(nil), v...)
	}
	t.dirtyIndexes = cloneTableRefs(s.dirtyIndexes)
	t.skipIndex = make(map[string]bool, len(s.skipIndex))
	for k, v := range s.skipIndex {
		t.skipIndex[k] = v
	}
	t.triggersAll = append([]*Trigger(nil), s.triggersAll...)
	t.triggersByTable = make(map[string][]*Trigger, len(s.triggersByTable))
	for k, v := range s.triggersByTable {
		t.triggersByTable[k] = append([]*Trigger(nil), v...)
	}
	t.activeTriggers = make(map[string]bool, len(s.activeTriggers))
	t.zipBackups = cloneZipBackups(s.zipBackups)
	for k, v := range s.activeTriggers {
		t.activeTriggers[k] = v
	}
}

func (t *Tx) savepoint(name string) error {
	if t.done {
		return ErrDone
	}
	t.savepoints = append(t.savepoints, sqlSavepoint{name: name, snap: t.snapshots()})
	return nil
}

func (t *Tx) findSavepoint(name string) int {
	for i := len(t.savepoints) - 1; i >= 0; i-- {
		if foldName(t.savepoints[i].name) == foldName(name) {
			return i
		}
	}
	return -1
}

func (t *Tx) releaseSavepoint(name string) error {
	if t.done {
		return ErrDone
	}
	i := t.findSavepoint(name)
	if i < 0 {
		return fmt.Errorf("%w: no such savepoint: %s", ErrNoTable, name)
	}
	t.savepoints = t.savepoints[:i]
	return nil
}

func (t *Tx) rollbackToSavepoint(name string) error {
	if t.done {
		return ErrDone
	}
	i := t.findSavepoint(name)
	if i < 0 {
		return fmt.Errorf("%w: no such savepoint: %s", ErrNoTable, name)
	}
	t.restoreZipBackupsSnapshot(t.savepoints[i].snap.zipBackups)
	t.restoreSnapshot(t.savepoints[i].snap)
	t.savepoints = t.savepoints[:i+1]
	return nil
}
