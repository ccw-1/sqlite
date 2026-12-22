package sqlite

import (
	"encoding/gob"
	"io"
	"os"
)

type rawGroupRow struct {
	Rowid int64
	Vals  []Value
}

type rawGroupSpill struct {
	files    []*os.File
	encoders []*gob.Encoder
	paths    []string
	parts    int
}

func newRawGroupSpill(parts int, dir string) (*rawGroupSpill, error) {
	s := &rawGroupSpill{parts: parts}
	for i := 0; i < parts; i++ {
		f, err := os.CreateTemp(dir, "sqlite-rawgroup-*")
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

func (s *rawGroupSpill) write(key string, rowid int64, vals []Value) error {
	part := groupPart(key, s.parts)
	return s.encoders[part].Encode(&rawGroupRow{Rowid: rowid, Vals: vals})
}

func (s *rawGroupSpill) each(part int, fn func(rawGroupRow) error) error {
	f := s.files[part]
	if _, err := f.Seek(0, 0); err != nil {
		return err
	}
	dec := gob.NewDecoder(f)
	for {
		var row rawGroupRow
		err := dec.Decode(&row)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := fn(row); err != nil {
			return err
		}
	}
}

func (s *rawGroupSpill) close() {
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
