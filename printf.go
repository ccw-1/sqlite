package sqlite

import (
	"fmt"
	"strconv"
	"strings"
)

func printfInt(v Value) int64 {
	switch v.Kind {
	case KindInt:
		return v.Int
	case KindFloat:
		return int64(v.Float)
	case KindText, KindBlob:
		return int64(castRealValue(v))
	}
	return 0
}

func printfString(v Value) string {
	if v.Kind == KindNull {
		return ""
	}
	// The C library reads these operands as C strings, so the text stops at the
	// first NUL for %s, %z, %q, %Q, %w and %c.
	s := funcBytesText(v)
	if i := strings.IndexByte(s, 0); i >= 0 {
		s = s[:i]
	}
	return s
}

func printfPad(s, flags string, width int) string {
	if width <= 0 || len(s) >= width {
		return s
	}
	pad := strings.Repeat(" ", width-len(s))
	if strings.Contains(flags, "-") {
		return s + pad
	}
	return pad + s
}

func printfFunc(args []Value) (Value, error) {
	if len(args) < 1 {
		return Value{}, fmt.Errorf("%w: printf arity", ErrSyntax)
	}
	if args[0].Kind == KindNull {
		return Null(), nil
	}
	format := funcBytesText(args[0])
	var b strings.Builder
	ai := 1
	next := func() Value {
		if ai < len(args) {
			v := args[ai]
			ai++
			return v
		}
		return Null()
	}
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			b.WriteByte(format[i])
			continue
		}
		i++
		if i >= len(format) {
			b.WriteByte('%')
			break
		}
		if format[i] == '%' {
			b.WriteByte('%')
			continue
		}
		flags := ""
		bang := false
		for i < len(format) && strings.ContainsRune("-+ 0#!,", rune(format[i])) {
			if format[i] == '!' {
				bang = true
			} else if format[i] != ',' {
				flags += string(format[i])
			}
			i++
		}
		width := 0
		if i < len(format) && format[i] == '*' {
			width = int(printfInt(next()))
			if width < 0 {
				flags += "-"
				width = -width
			}
			i++
		} else {
			start := i
			for i < len(format) && format[i] >= '0' && format[i] <= '9' {
				i++
			}
			if i > start {
				width, _ = strconv.Atoi(format[start:i])
			}
		}
		prec := -1
		if i < len(format) && format[i] == '.' {
			i++
			if i < len(format) && format[i] == '*' {
				prec = int(printfInt(next()))
				if prec < 0 {
					prec = -1
				}
				i++
			} else {
				start := i
				for i < len(format) && format[i] >= '0' && format[i] <= '9' {
					i++
				}
				prec = 0
				if i > start {
					prec, _ = strconv.Atoi(format[start:i])
				}
			}
		}
		if i >= len(format) {
			break
		}
		verb := format[i]
		spec := "%" + flags
		if width > 0 {
			spec += strconv.Itoa(width)
		}
		if prec >= 0 {
			spec += "." + strconv.Itoa(prec)
		}
		v := next()
		switch verb {
		case 'd', 'i':
			b.WriteString(fmt.Sprintf(spec+"d", printfInt(v)))
		case 'u':
			b.WriteString(fmt.Sprintf(spec+"d", uint64(printfInt(v))))
		case 'x', 'X', 'o':
			b.WriteString(fmt.Sprintf(spec+string(verb), uint64(printfInt(v))))
		case 'p':
			s := strconv.FormatUint(uint64(printfInt(v)), 16)
			s = strings.ToUpper(s)
			if width > len(s) && strings.Contains(flags, "0") {
				s = strings.Repeat("0", width-len(s)) + s
				width = 0
			}
			b.WriteString(printfPad(s, flags, width))
		case 'f', 'e', 'E', 'g', 'G':
			f := castRealValue(v)
			if bang {
				bp := prec
				if bp < 0 {
					bp = 6
				}
				out := formatRealBang(f, byte(verb), bp)
				if !strings.HasPrefix(out, "-") {
					if strings.Contains(flags, "+") {
						out = "+" + out
					} else if strings.Contains(flags, " ") {
						out = " " + out
					}
				}
				if verb == 'E' || verb == 'G' {
					out = strings.ToUpper(out)
				}
				b.WriteString(printfPad(out, flags, width))
			} else {
				p := prec
				if p < 0 {
					p = 6
				}
				out := printfReal(f, byte(verb), p, strings.Contains(flags, "#"))
				if verb == 'E' || verb == 'G' {
					out = strings.ToUpper(out)
				}
				if !strings.HasPrefix(out, "-") {
					if strings.Contains(flags, "+") {
						out = "+" + out
					} else if strings.Contains(flags, " ") {
						out = " " + out
					}
				}
				if strings.Contains(flags, "0") {
					b.WriteString(printfPadZero(out, width))
				} else {
					b.WriteString(printfPad(out, flags, width))
				}
			}
		case 's', 'z':
			s := printfString(v)
			if prec >= 0 && prec < len(s) {
				s = s[:prec]
			}
			b.WriteString(printfPad(s, flags, width))
		case 'q':
			if v.Kind == KindNull {
				s := "(NULL)"
				b.WriteString(printfPad(s, flags, width))
			} else {
				s := strings.ReplaceAll(printfString(v), "'", "''")
				b.WriteString(printfPad(s, flags, width))
			}
		case 'Q':
			if v.Kind == KindNull {
				b.WriteString(printfPad("NULL", flags, width))
			} else {
				s := "'" + strings.ReplaceAll(printfString(v), "'", "''") + "'"
				b.WriteString(printfPad(s, flags, width))
			}
		case 'w':
			if v.Kind == KindNull {
				b.WriteString(printfPad("(NULL)", flags, width))
			} else {
				s := strings.ReplaceAll(printfString(v), "\"", "\"\"")
				b.WriteString(printfPad(s, flags, width))
			}
		case 'c':
			s := printfString(v)
			ch := ""
			if s != "" {
				ch = s[:1]
			}
			b.WriteString(printfPad(ch, flags, width))
		case 'n':
			// SQLite's %n consumes an argument and prints nothing.
		default:
			// Unknown conversions print nothing.
		}
	}
	return Text(b.String()), nil
}
