package sqlite

import (
	"math/big"
	"strings"
)

func decimalRatText(s string) *big.Rat {
	s = strings.TrimSpace(s)
	if s == "" {
		return new(big.Rat)
	}
	n := numericPrefixLen(s)
	if n == 0 {
		return new(big.Rat)
	}
	if r, ok := new(big.Rat).SetString(s[:n]); ok {
		return r
	}
	return new(big.Rat)
}

func decimalCompareText(a, b string) int {
	return decimalRatText(a).Cmp(decimalRatText(b))
}

func decimalCanonical(s string) string {
	return decimalRatText(s).RatString()
}

func uintCompare(a, b string) int {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		if isDigit(a[i]) && isDigit(b[j]) {
			ie, je := i, j
			for ie < len(a) && isDigit(a[ie]) {
				ie++
			}
			for je < len(b) && isDigit(b[je]) {
				je++
			}
			as, bs := strings.TrimLeft(a[i:ie], "0"), strings.TrimLeft(b[j:je], "0")
			if len(as) != len(bs) {
				if len(as) < len(bs) {
					return -1
				}
				return 1
			}
			if c := strings.Compare(as, bs); c != 0 {
				return c
			}
			i, j = ie, je
			continue
		}
		if a[i] != b[j] {
			if a[i] < b[j] {
				return -1
			}
			return 1
		}
		i++
		j++
	}
	switch {
	case i < len(a):
		return 1
	case j < len(b):
		return -1
	}
	return 0
}

func uintCanonical(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if !isDigit(s[i]) {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := i
		for j < len(s) && isDigit(s[j]) {
			j++
		}
		d := strings.TrimLeft(s[i:j], "0")
		if d == "" {
			d = "0"
		}
		b.WriteString(d)
		i = j
	}
	return b.String()
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
