package sqlite

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
)

func appendHashValue(dst []byte, v Value) []byte {
	switch v.Kind {
	case KindNull:
		return append(dst, 'N')
	case KindInt:
		dst = append(dst, 'I')
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(v.Int))
		return append(dst, b[:]...)
	case KindFloat:
		dst = append(dst, 'F')
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], math.Float64bits(v.Float))
		return append(dst, b[:]...)
	case KindText:
		dst = append(dst, 'T')
		dst = append(dst, strconv.Itoa(len(v.Bytes))...)
		dst = append(dst, ':')
		return append(dst, v.Bytes...)
	case KindBlob:
		dst = append(dst, 'B')
		dst = append(dst, strconv.Itoa(len(v.Bytes))...)
		dst = append(dst, ':')
		return append(dst, v.Bytes...)
	}
	return dst
}

type sha3AggState struct {
	data []byte
	size int
	err  error
}

func (a *sha3AggState) Step(args []Value) error {
	if a.err != nil {
		return nil
	}
	if len(args) == 0 {
		a.err = fmt.Errorf("%w: sha3_agg arity", ErrSyntax)
		return nil
	}
	a.data = appendHashValue(a.data, args[0])
	if len(args) > 1 {
		if args[1].Kind == KindNull {
			a.size = 256
		} else if args[1].Kind == KindInt {
			a.size = int(args[1].Int)
		} else {
			a.err = fmt.Errorf("%w: sha3_agg size", ErrSyntax)
		}
	}
	return nil
}

func (a *sha3AggState) Final() (Value, error) {
	if a.err != nil {
		return Value{}, a.err
	}
	bits := a.size
	if bits == 0 {
		bits = 256
	}
	if bits != 224 && bits != 256 && bits != 384 && bits != 512 {
		return Value{}, fmt.Errorf("%w: sha3 size %d", ErrUnsupported, bits)
	}
	return Blob(sha3SumBits(a.data, bits)), nil
}

func (db *DB) hashQueryFunction(name string, args []Value) (Value, error) {
	if len(args) < 1 || len(args) > 2 {
		return Value{}, fmt.Errorf("%w: %s arity", ErrSyntax, name)
	}
	if args[0].Kind == KindNull {
		return Null(), nil
	}
	bits := 256
	if name == "sha3_query" && len(args) == 2 {
		if args[1].Kind == KindNull {
			return Null(), nil
		}
		if args[1].Kind != KindInt {
			return Value{}, fmt.Errorf("%w: sha3 size", ErrUnsupported)
		}
		bits = int(args[1].Int)
		if bits != 224 && bits != 256 && bits != 384 && bits != 512 {
			return Value{}, fmt.Errorf("%w: sha3 size %d", ErrUnsupported, bits)
		}
	}
	sqlText := funcBytesText(args[0])
	stmts := splitHashStatements(sqlText)
	var buf []byte
	for _, stmt := range stmts {
		exec := strings.TrimRight(strings.TrimSpace(stmt), "; \t\r\n")
		if exec == "" {
			continue
		}
		buf = append(buf, 'S')
		buf = append(buf, strconv.Itoa(len(stmt))...)
		buf = append(buf, ':')
		buf = append(buf, stmt...)
		rows, err := db.query(exec)
		if err != nil {
			return Value{}, err
		}
		for rows.Next() {
			buf = append(buf, 'R')
			for _, v := range rows.Values() {
				buf = appendHashValue(buf, v)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return Value{}, err
		}
		rows.Close()
	}
	if name == "sha1_query" {
		sum := sha1SumBytes(buf)
		return Text(hex.EncodeToString(sum)), nil
	}
	return Blob(sha3SumBits(buf, bits)), nil
}

func splitHashStatements(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'', '"', '`':
			q := s[i]
			i++
			for i < len(s) {
				if s[i] == q {
					if i+1 < len(s) && s[i+1] == q {
						i += 2
						continue
					}
					break
				}
				i++
			}
		case '-':
			if i+1 < len(s) && s[i+1] == '-' {
				for i < len(s) && s[i] != '\n' {
					i++
				}
			}
		case '/':
			if i+1 < len(s) && s[i+1] == '*' {
				i += 2
				for i+1 < len(s) && !(s[i] == '*' && s[i+1] == '/') {
					i++
				}
				i++
			}
		case ';':
			out = append(out, s[start:i+1])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
