package sqlite

import (
	"fmt"
	"strings"
)

// jsonbFromJSON5Raw builds JSONB from JSON5 while preserving the original
// spelling of numbers and strings. JSON5-only escapes use JSONB type 9.
func jsonbFromJSON5Raw(s string) ([]byte, error) {
	p := &json5RawParser{s: s}
	b, err := p.value()
	if err != nil {
		return nil, err
	}
	p.space()
	if p.i != len(p.s) {
		return nil, fmt.Errorf("trailing JSON5 data")
	}
	return b, nil
}

type json5RawParser struct {
	s string
	i int
}

func (p *json5RawParser) space() {
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			p.i++
			continue
		}
		if c == '/' && p.i+1 < len(p.s) && p.s[p.i+1] == '/' {
			p.i += 2
			for p.i < len(p.s) && p.s[p.i] != '\n' {
				p.i++
			}
			continue
		}
		if c == '/' && p.i+1 < len(p.s) && p.s[p.i+1] == '*' {
			p.i += 2
			for p.i+1 < len(p.s) && !(p.s[p.i] == '*' && p.s[p.i+1] == '/') {
				p.i++
			}
			if p.i+1 < len(p.s) {
				p.i += 2
			}
			continue
		}
		break
	}
}

func (p *json5RawParser) value() ([]byte, error) {
	p.space()
	if p.i >= len(p.s) {
		return nil, fmt.Errorf("unexpected end of JSON5")
	}
	switch c := p.s[p.i]; {
	case c == '{':
		return p.object()
	case c == '[':
		return p.array()
	case c == '"' || c == '\'':
		return p.str(c)
	case c == 't' && strings.HasPrefix(p.s[p.i:], "true"):
		p.i += 4
		return []byte{1}, nil
	case c == 'f' && strings.HasPrefix(p.s[p.i:], "false"):
		p.i += 5
		return []byte{2}, nil
	case c == 'n' && strings.HasPrefix(p.s[p.i:], "null"):
		p.i += 4
		return []byte{0}, nil
	case c == 'N' && strings.HasPrefix(p.s[p.i:], "NaN"):
		p.i += 3
		return []byte{0}, nil
	case c == 'I' && strings.HasPrefix(p.s[p.i:], "Infinity"):
		p.i += 8
		return append(jsonbHeader(5, 5), "9e999"...), nil
	case c == '-' && strings.HasPrefix(p.s[p.i:], "-Infinity"):
		p.i += 9
		return append(jsonbHeader(5, 6), "-9e999"...), nil
	case c == '+' || c == '-' || c == '.' || c >= '0' && c <= '9':
		return p.number()
	}
	return nil, fmt.Errorf("unexpected JSON5 value")
}

func (p *json5RawParser) object() ([]byte, error) {
	p.i++
	var payload []byte
	for {
		p.space()
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			break
		}
		var key []byte
		var err error
		if p.i < len(p.s) && (p.s[p.i] == '"' || p.s[p.i] == '\'') {
			key, err = p.str(p.s[p.i])
		} else {
			key, err = p.identKey()
		}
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
		payload = append(payload, key...)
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

func (p *json5RawParser) array() ([]byte, error) {
	p.i++
	var payload []byte
	for {
		p.space()
		if p.i < len(p.s) && p.s[p.i] == ']' {
			p.i++
			break
		}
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

func (p *json5RawParser) str(quote byte) ([]byte, error) {
	p.i++
	start := p.i
	escaped := false
	json5Escape := false
	for p.i < len(p.s) {
		if p.s[p.i] == '\\' {
			escaped = true
			if p.i+1 < len(p.s) {
				switch p.s[p.i+1] {
				case 'x', 'v', '0', '\'':
					json5Escape = true
				}
			}
			p.i += 2
			continue
		}
		if p.s[p.i] == quote {
			payload := p.s[start:p.i]
			p.i++
			typ := byte(7)
			if json5Escape {
				typ = 9
			} else if escaped {
				typ = 8
			}
			return append(jsonbHeader(typ, len(payload)), payload...), nil
		}
		p.i++
	}
	return nil, fmt.Errorf("unterminated string")
}

func (p *json5RawParser) identKey() ([]byte, error) {
	start := p.i
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= 0x80 {
			p.i++
			continue
		}
		break
	}
	if start == p.i {
		return nil, fmt.Errorf("expected key")
	}
	key := p.s[start:p.i]
	return append(jsonbHeader(7, len(key)), key...), nil
}

func (p *json5RawParser) number() ([]byte, error) {
	start := p.i
	if p.s[p.i] == '+' {
		p.i++
	}
	if p.i < len(p.s) && p.s[p.i] == '-' {
		p.i++
	}
	if p.i+1 < len(p.s) && p.s[p.i] == '0' && (p.s[p.i+1] == 'x' || p.s[p.i+1] == 'X') {
		p.i += 2
		for p.i < len(p.s) && isHex(p.s[p.i]) {
			p.i++
		}
		txt := p.s[start:p.i]
		if strings.HasPrefix(txt, "+") {
			txt = txt[1:]
		}
		return append(jsonbHeader(4, len(txt)), txt...), nil
	}
	digits := 0
	for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
		p.i++
		digits++
	}
	if p.i < len(p.s) && p.s[p.i] == '.' {
		p.i++
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
			digits++
		}
	}
	if digits == 0 {
		return nil, fmt.Errorf("bad number")
	}
	if p.i < len(p.s) && (p.s[p.i] == 'e' || p.s[p.i] == 'E') {
		p.i++
		if p.i < len(p.s) && (p.s[p.i] == '+' || p.s[p.i] == '-') {
			p.i++
		}
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
		}
	}
	txt := p.s[start:p.i]
	if strings.HasPrefix(txt, "+") {
		txt = txt[1:]
	}
	typ := byte(3)
	if strings.ContainsAny(txt, ".eE") {
		typ = 5
	}
	body := txt
	skip := 0
	if strings.HasPrefix(body, "-") {
		skip = 1
	}
	if len(body) > skip && body[skip] == '.' || len(body) > skip && body[len(body)-1] == '.' {
		typ = 6
	}
	return append(jsonbHeader(typ, len(body)), body...), nil
}
