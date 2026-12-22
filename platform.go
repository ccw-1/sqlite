//go:build !zos

package sqlite

// prepareDBFile and checkDBFileTag are no-ops outside z/OS.
func prepareDBFile(string) error  { return nil }
func checkDBFileTag(string) error { return nil }
