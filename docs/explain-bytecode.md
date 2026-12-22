# EXPLAIN bytecode fidelity

`EXPLAIN` answers with this engine's instruction stream. For supported shapes,
`TestExplainPlainScanMatchesC` compares that stream field for field with the C
shell's VDBE program over the same file. The test normalizes only the
`Transaction` P3 field, which varies with the file's schema objects.

## Coverage

The comparison covers 2654 statements on the local 3.56 and 3.54 oracles and
1597 statements on pok56's 3.48 oracle. The 3.48 oracle loads Real and Int64
literals through P4, so 174 literal forms are gated off there. The 3.56-only
preupdate hook, IN-copy affinity, and rowid compound-key collation markers are
enabled from the oracle's version and compile options, not hard-coded.

## Supported emitters

The emitters accept only measured shapes and return false for everything else.
The main families are:

- Plain table scans, projections, filtered scans, rowid scans and rowid ranges.
- Rowid equality, IN/NOT IN, BETWEEN, null tests, truth tests and arithmetic
  predicates.
- Integer, Int64, Real, String8, Blob and Null literals, including hex and
  signed integers, with C-compatible literal deduplication.
- LIKE/GLOB patterns and ESCAPE literals in a separate literal pool from
  ordinary literals.
- Index equality and range scans, covering and non-covering, forward and
  reverse, with residual predicates and index-supplied ORDER BY.
- Multi-column index prefixes, suffix equalities, one- and two-sided ranges,
  BETWEEN, null keys, REAL affinity and covering projections.
- Single and multiple indexed IN lists, including first-column IN, suffix
  equality and range suffixes, constant IN/suffix predicates and up to eight
  IN lists.
- IN and NOT IN residual predicates, including NULL-containing lists, multiple
  lists, ephemeral-index subroutines and two-value BitAnd null propagation.
- Sorter plans, top-N LIMIT/OFFSET, parameter limits, and prefix-grouped
  sorters for ORDER BY on the IN column plus non-prefix sort keys.
- Plain INSERT, DELETE without WHERE, UPDATE without WHERE, rowid-targeted
  UPDATE/DELETE, and UPDATE/DELETE with an unindexed equality predicate.
- Nested-loop joins over an inner index and compound SELECT arms.

## Register and encoding rules

The comparison established these rules:

- `OpenRead` P4 is the highest column index read plus one, not the table's
  column count.
- An `INTEGER PRIMARY KEY` column is read with `Rowid`, because the record does
  not store it.
- A `ResultRow` comment for one column is `output=r[1]`, not `output=r[1..1]`.
- A column the index holds is read from the index cursor, not the table.
- Cursor 1 is reserved for the sorter. An index-supplied ORDER BY opens its
  index on cursor 2 and emits `Noop 1 (nkey+ncol+1)` in place of `SorterOpen`.
- A sorter record holds sort keys first, then non-key outputs. Reads from the
  pseudo cursor run from the highest register down.
- `OpenPseudo` P3 is `nkey+ncol+1`.
- Real and Int64 literals use P1/P3 low and high 32-bit halves on 3.54 and
  3.56. The 3.48 oracle uses P4, so those forms are version-gated.
- The shell aligns its opcode column by name length, and its P4 column may be
  empty, so the parser cannot use fixed offsets. A wide P4 value may overflow
  into the P5 column.

## Fallback policy

An emitter returns false unless it recognizes the complete shape. The caller
then uses the engine's sketch. This keeps unknown or unmeasured bytecode out of
the comparison. The remaining fallbacks include sorter shapes the emitters do
not model, some REAL first-column IN forms on older oracle versions, and
planner shapes that need an automatic index or a different join order.

## Running the comparison

```sh
SQLITE3="$HOME/sqlite/sqlite3" TMPDIR="$HOME/tmp" \
  go test -run TestExplainPlainScanMatchesC .
```

The test gates version-specific forms through `oracleAtLeast`,
`oracleHasCompileOption`, `oracleHasFunction`, and `oracleFTS5`. It also splits
the shell's wide P4 group when a long index key description pushes the numeric
P5 value into the same whitespace-delimited field.
