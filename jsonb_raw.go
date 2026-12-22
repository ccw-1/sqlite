package sqlite

import (
	"encoding/json"
	"fmt"
)

// jsonbFromTextRaw builds JSONB from strict JSON text while preserving object
// order and the original spelling of strings and numbers.
func jsonbFromTextRaw(s string) ([]byte, error) {
	if !json.Valid([]byte(s)) {
		return nil, fmt.Errorf("not strict JSON")
	}
	p := &jsonbRawParser{s: s}
	p.space()
	b, err := p.value()
	if err != nil {
		return nil, err
	}
	p.space()
	if p.i != len(p.s) {
		return nil, fmt.Errorf("trailing JSON data")
	}
	return b, nil
}

type jsonbRawParser struct {
	s string
	i int
}

func (p *jsonbRawParser) space() {
	for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t' || p.s[p.i] == '\n' || p.s[p.i] == '\r') {
		p.i++
	}
}

func (p *jsonbRawParser) value() ([]byte, error) {
	p.space()
	if p.i >= len(p.s) {
		return nil, fmt.Errorf("unexpected end of JSON")
	}
	switch p.s[p.i] {
	case '{':
		return p.object()
	case '[':
		return p.array()
	case '"':
		return p.str()
	case 't':
		p.i += 4
		return []byte{1}, nil
	case 'f':
		p.i += 5
		return []byte{2}, nil
	case 'n':
		p.i += 4
		return []byte{0}, nil
	default:
		return p.number(), nil
	}
}

func (p *jsonbRawParser) object() ([]byte, error) {
	p.i++
	var payload []byte
	p.space()
	if p.i < len(p.s) && p.s[p.i] == '}' {
		p.i++
		return jsonbHeader(12, 0), nil
	}
	for {
		p.space()
		if p.i >= len(p.s) || p.s[p.i] != '"' {
			return nil, fmt.Errorf("expected object key")
		}
		k, err := p.str()
		if err != nil {
			return nil, err
		}
		p.space()
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return nil, fmt.Errorf("expected :")
		}
		p.i++
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		payload = append(payload, k...)
		payload = append(payload, v...)
		p.space()
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			continue
		}
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			break
		}
		return nil, fmt.Errorf("expected , or }")
	}
	return append(jsonbHeader(12, len(payload)), payload...), nil
}

func (p *jsonbRawParser) array() ([]byte, error) {
	p.i++
	var payload []byte
	p.space()
	if p.i < len(p.s) && p.s[p.i] == ']' {
		p.i++
		return jsonbHeader(11, 0), nil
	}
	for {
		v, err := p.value()
		if err != nil {
			return nil, err
		}
		payload = append(payload, v...)
		p.space()
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			continue
		}
		if p.i < len(p.s) && p.s[p.i] == ']' {
			p.i++
			break
		}
		return nil, fmt.Errorf("expected , or ]")
	}
	return append(jsonbHeader(11, len(payload)), payload...), nil
}

func (p *jsonbRawParser) str() ([]byte, error) {
	start := p.i + 1
	p.i++
	escaped := false
	for p.i < len(p.s) {
		if p.s[p.i] == '\\' {
			escaped = true
			p.i += 2
			continue
		}
		if p.s[p.i] == '"' {
			payload := p.s[start:p.i]
			p.i++
			typ := byte(7)
			if escaped {
				typ = 8
			}
			return append(jsonbHeader(typ, len(payload)), payload...), nil
		}
		p.i++
	}
	return nil, fmt.Errorf("unterminated string")
}

func (p *jsonbRawParser) number() []byte {
	start := p.i
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == ',' || c == ']' || c == '}' || c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			break
		}
		p.i++
	}
	txt := p.s[start:p.i]
	typ := byte(3)
	for i := 0; i < len(txt); i++ {
		if txt[i] == '.' || txt[i] == 'e' || txt[i] == 'E' {
			typ = 5
			break
		}
	}
	return append(jsonbHeader(typ, len(txt)), txt...)
}
