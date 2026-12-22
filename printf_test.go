package sqlite

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestPrintfSQLite(t *testing.T) {
	if !oracleAtLeast(t, 3, 54) {
		t.Skip("oracle is older than 3.54")
	}

	path := filepath.Join(t.TempDir(), "p.db")
	db, err := Create(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queries := []string{
		"SELECT printf('%d',12.9), printf('%d','12abc'), printf('%d',x'3132'), printf('%u',-1), printf('%u','-1')",
		"SELECT printf('%x',255), printf('%X',255), printf('%o',8), printf('%p',255), printf('%p',NULL)",
		"SELECT printf('%s','abc'), printf('%s',12), printf('%s',NULL), printf('%z','abc')",
		"SELECT printf('%q','a''b'), printf('%Q','a''b'), printf('%w','a\"b'), printf('%q',NULL), printf('%Q',NULL), printf('%w',NULL)",
		"SELECT printf('%c',65), printf('%c','abc'), printf('%c',12), printf('%n'), printf('%%')",
		"SELECT printf('%5s','ab'), printf('%-5s','ab'), printf('%.1s','abc'), printf('%05d',-12), printf('%+d',12), printf('% d',12), printf('%#x',255)",
		"SELECT printf('%f',1.5), printf('%.2f',1.5), printf('%e',1.5), printf('%g',1.5), printf('%!g',1.5), printf('%!.17g',1.0/3), printf('%!.17g',0.1)",
		"SELECT printf('%*d',5,12), printf('%.*f',2,1.5), printf('%d %d',1,2,3)",
		"SELECT printf('%!.2f',1.005), printf('%!.2f',2.675), printf('%!.0f',2.5), printf('%!.6f',1.0/3), printf('%!.17f',0.1)",
		"SELECT printf('%!.2e',1.005), printf('%!.3e',12345.0), printf('%!.0e',2.5), printf('%!.17e',1.0/3), printf('%!e',1.5)",
		"SELECT printf('%!.2g',1.005), printf('%!.3g',12345.0), printf('%!.0g',2.5), printf('%!g',1.0/3), printf('%!.17g',1.0/3)",
		"SELECT printf('%!f',1.5), printf('%!f',2.0), printf('%!#.2f',2.0), printf('%!+.2f',2.0)",
		// Sixteen significant digits, rounded away from zero, then zero padded.
		"SELECT printf('%.0f',0.5), printf('%.0f',1.5), printf('%.0f',2.5), printf('%.0f',0.4), printf('%.1f',0.25), printf('%.1f',0.35)",
		"SELECT printf('%.3e',1234.5), printf('%.2e',1.235), printf('%.2e',1.245), printf('%.2f',1.005), printf('%.2f',2.675)",
		"SELECT printf('%.17g',0.1), printf('%.16g',1.0/3), printf('%.17g',1.0/3), printf('%.20g',1.0/3), printf('%.10g',0.1)",
		"SELECT printf('%.17f',0.1), printf('%.20f',0.1), printf('%.17e',0.1), printf('%.19g',0.1)",
		"SELECT printf('%f|%e|%g|',0.0,0.0,0.0), printf('%.0f|%.0e|%.0g|',0.0,0.0,0.0)",
		"SELECT printf('%#g|%#.0f|%#.0e|',1.0,1.0,1.0), printf('%+.2f|% .2f|%-8.2f|%08.2f|',0.0,0.0,1.5,-1.5)",
		"SELECT printf('%g|%g|%g|%g|',1e-5,1e-4,123456.0,1234567.0), printf('%.3g|%.3g|%.3g|',0.0001234,0.00001234,1234567.0)",
		"SELECT printf('%5.1f|%-8.3e|',2.25,-1234.5678), printf('%f',-0.0), printf('%.17g|%.17g|',9223372036854775807.0,0.5)",
		"SELECT printf('%e|%.2e|',1e-300,1e-300), printf('%020.5f|',-3.25), length(printf('%f',1e300))",
		"SELECT printf('%c|',0), printf('%s|%z|',x'610062',x'61'), printf('%q|%Q|',x'61',1.5), printf('%.2s|','\u00e9\u00e9')",
	}
	for _, q := range queries {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		got := strings.TrimSpace(rowsText(collect(t, rows)))
		want := strings.TrimSpace(runSQLite(t, path, q+";"))
		if got != want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", q, got, want)
		}
	}
}
