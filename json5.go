package sqlite

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
)

type json5Parser struct {
	s string
	i int
}

func json5ToJSON(s string) (string, error) {
	p := &json5Parser{s: s}
	p.space()
	v, err := p.value()
	if err != nil {
		return "", err
	}
	p.space()
	if p.i != len(p.s) {
		return "", fmt.Errorf("trailing JSON5 data")
	}
	return v, nil
}

func (p *json5Parser) space() {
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

func (p *json5Parser) value() (string, error) {
	p.space()
	if p.i >= len(p.s) {
		return "", fmt.Errorf("unexpected end of JSON5")
	}
	switch c := p.s[p.i]; {
	case c == '{':
		return p.object()
	case c == '[':
		return p.array()
	case c == '"' || c == '\'':
		s, err := p.str()
		if err != nil {
			return "", err
		}
		b, _ := json.Marshal(s)
		return string(b), nil
	case c == '+' || c == '-' || c == '.' || c >= '0' && c <= '9':
		return p.number()
	default:
		start := p.i
		for p.i < len(p.s) && isJSON5Word(p.s[p.i]) {
			p.i++
		}
		if start == p.i {
			return "", fmt.Errorf("bad JSON5 value")
		}
		word := p.s[start:p.i]
		switch word {
		case "true", "false", "null":
			return word, nil
		case "Infinity":
			return "9e999", nil
		case "NaN":
			return "null", nil
		}
		return "", fmt.Errorf("bad JSON5 value %q", word)
	}
}

func isJSON5Word(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

func (p *json5Parser) object() (string, error) {
	p.i++
	var b strings.Builder
	b.WriteByte('{')
	first := true
	for {
		p.space()
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			b.WriteByte('}')
			return b.String(), nil
		}
		if !first {
			if p.i >= len(p.s) || p.s[p.i] != ',' {
				return "", fmt.Errorf("expected , in JSON5 object")
			}
			p.i++
			p.space()
			if p.i < len(p.s) && p.s[p.i] == '}' {
				p.i++
				b.WriteByte('}')
				return b.String(), nil
			}
		}
		first = false
		var key string
		var err error
		if p.i < len(p.s) && (p.s[p.i] == '"' || p.s[p.i] == '\'') {
			key, err = p.str()
		} else {
			start := p.i
			for p.i < len(p.s) && isJSON5Word(p.s[p.i]) {
				p.i++
			}
			if start == p.i {
				return "", fmt.Errorf("bad JSON5 object key")
			}
			key = p.s[start:p.i]
		}
		if err != nil {
			return "", err
		}
		p.space()
		if p.i >= len(p.s) || p.s[p.i] != ':' {
			return "", fmt.Errorf("expected : in JSON5 object")
		}
		p.i++
		val, err := p.value()
		if err != nil {
			return "", err
		}
		kb, _ := json.Marshal(key)
		if !first {
			// comma was consumed above, but first is false now
		}
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		b.Write(kb)
		b.WriteByte(':')
		b.WriteString(val)
	}
}

func (p *json5Parser) array() (string, error) {
	p.i++
	var b strings.Builder
	b.WriteByte('[')
	first := true
	for {
		p.space()
		if p.i < len(p.s) && p.s[p.i] == ']' {
			p.i++
			b.WriteByte(']')
			return b.String(), nil
		}
		if !first {
			if p.i >= len(p.s) || p.s[p.i] != ',' {
				return "", fmt.Errorf("expected , in JSON5 array")
			}
			p.i++
			p.space()
			if p.i < len(p.s) && p.s[p.i] == ']' {
				p.i++
				b.WriteByte(']')
				return b.String(), nil
			}
		}
		first = false
		v, err := p.value()
		if err != nil {
			return "", err
		}
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		b.WriteString(v)
	}
}

func (p *json5Parser) str() (string, error) {
	q := p.s[p.i]
	p.i++
	var b strings.Builder
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c == q {
			p.i++
			return b.String(), nil
		}
		if c == '\\' {
			p.i++
			if p.i >= len(p.s) {
				return "", fmt.Errorf("bad JSON5 escape")
			}
			e := p.s[p.i]
			p.i++
			switch e {
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case 'v':
				b.WriteByte('\v')
			case '0':
				b.WriteByte(0)
			case 'x':
				if p.i+2 > len(p.s) {
					return "", fmt.Errorf("bad JSON5 hex escape")
				}
				n, err := strconv.ParseUint(p.s[p.i:p.i+2], 16, 8)
				if err != nil {
					return "", fmt.Errorf("bad JSON5 hex escape")
				}
				b.WriteByte(byte(n))
				p.i += 2
			case 'u':
				if p.i+4 > len(p.s) {
					return "", fmt.Errorf("bad JSON5 unicode escape")
				}
				n, err := strconv.ParseUint(p.s[p.i:p.i+4], 16, 16)
				if err != nil {
					return "", fmt.Errorf("bad JSON5 unicode escape")
				}
				b.WriteRune(rune(n))
				p.i += 4
			case '\n':
				// line continuation
			case '\r':
				if p.i < len(p.s) && p.s[p.i] == '\n' {
					p.i++
				}
			default:
				b.WriteByte(e)
			}
			continue
		}
		b.WriteByte(c)
		p.i++
	}
	return "", fmt.Errorf("unterminated JSON5 string")
}

func (p *json5Parser) number() (string, error) {
	start := p.i
	if p.s[p.i] == '+' || p.s[p.i] == '-' {
		p.i++
	}
	neg := p.s[start] == '-'
	if p.i+1 < len(p.s) && p.s[p.i] == '0' && (p.s[p.i+1] == 'x' || p.s[p.i+1] == 'X') {
		p.i += 2
		hstart := p.i
		for p.i < len(p.s) && isHex(p.s[p.i]) {
			p.i++
		}
		if hstart == p.i {
			return "", fmt.Errorf("bad JSON5 hex number")
		}
		z := new(big.Int)
		if _, ok := z.SetString(p.s[hstart:p.i], 16); !ok {
			return "", fmt.Errorf("bad JSON5 hex number")
		}
		if neg {
			z.Neg(z)
		}
		return z.String(), nil
	}
	for p.i < len(p.s) {
		c := p.s[p.i]
		if c >= '0' && c <= '9' || c == '.' || c == 'e' || c == 'E' || (c == '+' || c == '-') && p.i > start && (p.s[p.i-1] == 'e' || p.s[p.i-1] == 'E') {
			p.i++
			continue
		}
		break
	}
	txt := p.s[start:p.i]
	if strings.HasPrefix(txt, "+") {
		txt = txt[1:]
	}
	if strings.HasPrefix(txt, ".") {
		txt = "0" + txt
	}
	if strings.HasSuffix(txt, ".") {
		txt += "0"
	}
	if txt == "-" || txt == "" {
		return "", fmt.Errorf("bad JSON5 number")
	}
	return txt, nil
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}
