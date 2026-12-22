package sqlite

import (
	"strings"
	"testing"
)

func TestAffinityOfTypeMatchesFold(t *testing.T) {
	// The allocation-free scan must agree with the string based rule for every
	// declared type spelling SQLite accepts.
	ref := func(decl string) affinity {
		n := strings.ToUpper(decl)
		switch {
		case strings.Contains(n, "INT"):
			return affInteger
		case strings.Contains(n, "CHAR"), strings.Contains(n, "CLOB"), strings.Contains(n, "TEXT"):
			return affText
		case strings.Contains(n, "BLOB"), n == "":
			return affBlob
		case strings.Contains(n, "REAL"), strings.Contains(n, "FLOA"), strings.Contains(n, "DOUB"):
			return affReal
		}
		return affNumeric
	}
	types := []string{
		"", "INT", "INTEGER", "TINYINT", "BIG INT", "UNSIGNED BIG INT",
		"CHARACTER(20)", "VARCHAR(255)", "NCHAR(55)", "NATIVE CHARACTER(70)",
		"NVARCHAR(100)", "TEXT", "CLOB", "BLOB", "BLOB(10)", "REAL",
		"REAL(10,2)", "DOUBLE", "DOUBLE PRECISION", "FLOAT", "NUMERIC",
		"DECIMAL(10,5)", "BOOLEAN", "DATE", "DATETIME", "STRING", "VARYING",
		"int", "integer", "tExT", "bLoB", "dOuBlE pReCiSiOn", "int2", "charint",
		"NUMINT", "doUBLE", "floating", "clobber", "REALLY", "timestamp",
	}
	for _, typ := range types {
		if got, want := affinityOfType(typ), ref(typ); got != want {
			t.Errorf("affinityOfType(%q) = %v, want %v", typ, got, want)
		}
	}
	if affinityOfType("VARCHAR") != affText || affinityOfType("DECIMAL") != affNumeric {
		t.Fatal("prefixes resolved wrongly")
	}
}
