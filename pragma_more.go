package sqlite

import "strings"

var pragmaFunctionNames = []string{
	"abs", "acos", "acosh", "asin", "asinh", "atan", "atan2", "atanh", "ceil",
	"ceiling", "char", "coalesce", "concat", "concat_ws", "cos", "cosh", "count",
	"decimal", "decimal_add", "decimal_cmp", "decimal_mul", "decimal_sub", "decimal_sum",
	"median", "percentile", "percentile_cont", "percentile_disc",
	"date", "datetime", "degrees", "exp", "floor", "ln", "log", "log10", "log2",
	"mod", "pi", "pow", "power", "radians", "sin", "sinh", "sqrt", "tan", "tanh",
	"trunc", "group_concat", "hex", "highlight", "ifnull", "iif", "instr", "json", "json_array",
	"json_each", "json_extract", "json_group_array", "json_group_object", "json_insert",
	"json_object", "json_patch", "json_pretty", "json_quote", "json_remove",
	"json_replace", "json_set", "json_array_insert", "json_tree", "json_type", "json_valid", "jsonb",
	"jsonb_array_insert",
	"jsonb_array", "jsonb_extract", "jsonb_group_array", "jsonb_group_object",
	"jsonb_insert", "jsonb_object", "jsonb_patch", "jsonb_remove", "jsonb_replace",
	"jsonb_set", "julianday", "length", "lower", "ltrim", "max", "min", "nullif",
	"printf", "quote", "random", "randomblob", "rank", "replace", "round", "rtrim",
	"sign", "snippet", "string_agg", "substr", "sum", "time", "timediff", "total", "trim", "typeof",
	"unhex", "unicode", "unistr", "unistr_quote", "unixepoch", "upper", "zeroblob",
	"substring", "strftime", "format", "glob", "like", "likelihood", "likely", "unlikely",
	"base64", "base85", "bm25", "is_base85", "regexp", "regexpi", "sha1", "sha1b", "sha3",
	"ieee754", "ieee754_mantissa", "ieee754_exponent", "ieee754_to_blob",
	"ieee754_from_blob", "ieee754_to_int", "ieee754_from_int", "ieee754_inc",
	"strtod", "subtype", "sqlite_log", "sqlite_offset", "decimal_exp", "decimal_pow2",
	// Names that work here but were missing from the list, so a client probing
	// function_list took them for absent: the JSON arrow operators, the JSON
	// error helper, the byte length, the if alias, the compile option helpers,
	// the current time keywords and the module helpers.
	"->", "->>", "json_error_position", "octet_length", "if",
	"sqlite_compileoption_get", "sqlite_compileoption_used",
	"current_date", "current_time", "current_timestamp",
	"fts5_source_id", "rtreecheck", "rtreenode", "rtreedepth",
	"sha1_query", "sha3_agg", "sha3_query", "stmtrand",
	"avg", "changes", "total_changes", "last_insert_rowid", "sqlite_version", "sqlite_source_id",
	"json_array_length", "row_number", "dense_rank", "percent_rank", "cume_dist", "ntile",
	"lag", "lead", "first_value", "last_value", "nth_value",
}

var pragmaSupportedNames = []string{
	"application_id", "auto_vacuum", "busy_timeout", "cache_size", "collation_list",
	"compile_options", "data_version", "database_list", "encoding", "foreign_key_check",
	"foreign_key_list", "foreign_keys", "freelist_count", "function_list", "index_info",
	"index_list", "index_xinfo", "integrity_check", "journal_mode", "journal_size_limit",
	"locking_mode", "max_page_count", "mmap_size", "module_list", "optimize", "page_count",
	"page_size", "pragma_list", "query_only", "quick_check", "recursive_triggers",
	"schema_version", "secure_delete", "synchronous", "table_info", "table_list",
	"table_xinfo", "temp_store", "trusted_schema", "user_version", "wal_autocheckpoint",
	"wal_checkpoint", "writable_schema", "analysis_limit", "automatic_index",
	"cache_spill", "case_sensitive_like", "cell_size_check",
	"checkpoint_fullfsync", "count_changes", "default_cache_size",
	"defer_foreign_keys", "empty_result_callbacks", "full_column_names",
	"fullfsync", "hard_heap_limit", "ignore_check_constraints",
	"legacy_alter_table", "read_uncommitted", "reverse_unordered_selects",
	"short_column_names", "shrink_memory", "soft_heap_limit",
	"temp_store_directory", "threads", "incremental_vacuum",
}

// pragmaFunctionList reports every function with the arity a client needs to call
// it. narg is the exact argument count, or -(minimum+1) for a variadic function,
// which is how the C library encodes it; -1 means "any number, including none".
func pragmaFunctionList() *Rows {
	data := make([][]Value, 0, len(pragmaFunctionNames))
	seen := make(map[string]bool, len(pragmaFunctionNames))
	for _, n := range pragmaFunctionNames {
		key := strings.ToLower(n)
		if seen[key] {
			continue
		}
		seen[key] = true
		data = append(data, []Value{Text(n), Int(1), Text("s"), Text("utf8"),
			Int(int64(functionArity(key))), Int(0)})
	}
	return &Rows{cols: []string{"name", "builtin", "type", "enc", "narg", "flags"}, data: data}
}

// functionArity returns the argument count recorded for a function name. Only the
// functions whose arity is fixed are listed; everything else reports -1, which
// means any number of arguments.
func functionArity(name string) int {
	if a, ok := functionArities[name]; ok {
		return a
	}
	return -1
}

// functionArities holds the arity of every function that does not take an
// arbitrary number of arguments, encoded as the exact count or -(minimum+1).
var functionArities = map[string]int{
	"abs": 1, "changes": 0, "char": -1, "coalesce": -2, "concat": -1,
	"current_date": 0, "current_time": 0, "current_timestamp": 0,
	"date": -1, "datetime": -1, "julianday": -1, "unixepoch": -1, "strftime": -2,
	"timediff": 2, "hex": 1, "unhex": -2, "if": 3, "iif": 3,
	"ifnull": 2, "nullif": 2, "instr": 2, "length": 1, "octet_length": 1,
	"lower": 1, "upper": 1, "ltrim": -2, "rtrim": -2, "trim": -2,
	"printf": -2, "format": -2, "quote": 1, "random": 0, "randomblob": -2,
	"replace": 3, "round": -2, "sign": 1, "substr": -3, "substring": -3,
	"typeof": 1, "unicode": 1, "unistr": 1, "unistr_quote": 1, "zeroblob": 1,
	"last_insert_rowid": 0, "total_changes": 0, "sqlite_version": 0,
	"sqlite_source_id": 0, "sqlite_compileoption_get": 1,
	"sqlite_compileoption_used": 1, "json": 1, "json_valid": -1,
	"json_type": -2, "json_array": -1, "json_object": -1, "json_quote": 1,
	"json_extract": -2, "json_array_length": -1, "json_error_position": 1,
	"json_patch": 2, "json_remove": -2, "json_set": -3, "json_insert": -3,
	"json_replace": -3, "json_pretty": -1, "jsonb": 1, "jsonb_extract": -2,
	"like": -3, "glob": -3, "soundex": 1, "sqlite_offset": 1, "subtype": 1,
	"ceil": 1, "ceiling": 1, "floor": 1, "trunc": 1, "sqrt": 1, "exp": 1,
	"ln": 1, "log": -2, "log10": 1, "log2": 1, "pow": 2, "power": 2,
	"mod": 2, "pi": 0, "degrees": 1, "radians": 1, "acos": 1, "asin": 1,
	"atan": -1, "atan2": 2, "cos": 1, "sin": 1, "tan": 1, "cosh": 1,
	"sinh": 1, "tanh": 1, "acosh": 1, "asinh": 1, "atanh": 1,
	"rtreecheck": 1, "fts5_source_id": 0, "rtreenode": 2, "rtreedepth": 1, "bm25": -1, "highlight": -4,
	"snippet": -4, "matchinfo": -1, "offsets": -1, "optimize": -1,
	"unknown": -1, "load_extension": -1, "stmtrand": 0, "sqlite_log": 2,
}

func pragmaNameList(names []string) *Rows {
	data := make([][]Value, len(names))
	for i, n := range names {
		data[i] = []Value{Text(n)}
	}
	return &Rows{cols: []string{"name"}, data: data}
}

func pragmaCollationList() *Rows {
	data := [][]Value{{Int(0), Text("decimal")}, {Int(1), Text("BINARY")}, {Int(2), Text("NOCASE")}, {Int(3), Text("RTRIM")}, {Int(4), Text("uint")}}
	for i, name := range userCollationNames() {
		data = append(data, []Value{Int(int64(5 + i)), Text(name)})
	}
	return &Rows{cols: []string{"seq", "name"}, data: data}
}

// compileOptionList is what PRAGMA compile_options reports and what
// sqlite_compileoption_used answers from. It names the features this engine
// really has, which is how a client decides whether it may use them: an fts5 or
// r-tree table used to be accepted here while sqlite_compileoption_used said the
// feature was missing.
var compileOptionList = []string{
	"DEFAULT_CACHE_SIZE=-2000",
	"DEFAULT_FILE_FORMAT=4",
	"DEFAULT_JOURNAL_SIZE_LIMIT=-1",
	"DEFAULT_MMAP_SIZE=0",
	"DEFAULT_PAGE_SIZE=4096",
	"DEFAULT_SYNCHRONOUS=2",
	"DEFAULT_WAL_AUTOCHECKPOINT=1000",
	"ENABLE_DBPAGE_VTAB",
	"ENABLE_DBSTAT_VTAB",
	"ENABLE_FTS3",
	"ENABLE_FTS4",
	"ENABLE_FTS5",
	"ENABLE_JSON1",
	"ENABLE_MATH_FUNCTIONS",
	"ENABLE_PERCENTILE",
	"ENABLE_RTREE",
	"ENABLE_SOUNDEX",
	"ENABLE_ZIPFILE",
	"MAX_ATTACHED=10",
	"THREADSAFE=1",
}

func pragmaCompileOptions() *Rows {
	data := make([][]Value, len(compileOptionList))
	for i, opt := range compileOptionList {
		data[i] = []Value{Text(opt)}
	}
	return &Rows{cols: []string{"compile_options"}, data: data}
}

func compileOptionUsed(name string) bool {
	name = strings.TrimPrefix(strings.ToUpper(name), "SQLITE_")
	for _, opt := range compileOptionList {
		if strings.EqualFold(name, opt) {
			return true
		}
		if i := strings.IndexByte(opt, '='); i >= 0 && strings.EqualFold(name, opt[:i]) {
			return true
		}
	}
	return false
}

func pragmaBoolValue(s string) (int64, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "on", "true", "yes":
		return 1, true
	case "off", "false", "no":
		return 0, true
	}
	return 0, false
}
