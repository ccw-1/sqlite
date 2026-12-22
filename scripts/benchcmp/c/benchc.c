/*
** Cross-engine benchmark, C side.
**
** Build with scripts/benchcmp.sh, which links this file against the SQLite
** amalgamation. It runs the same workloads as main.go so the two engines can
** be compared with identical SQL and statement counts.
*/
#include <sqlite3.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

static double now_ns(void) {
  struct timespec ts;
  clock_gettime(CLOCK_MONOTONIC, &ts);
  return (double)ts.tv_sec * 1e9 + (double)ts.tv_nsec;
}

static void die(sqlite3 *db, int rc, const char *what) {
  if (rc != SQLITE_OK && rc != SQLITE_DONE && rc != SQLITE_ROW) {
    fprintf(stderr, "%s: %s\n", what, db ? sqlite3_errmsg(db) : "?");
    exit(1);
  }
}

static void exec(sqlite3 *db, const char *sql) {
  char *err = 0;
  if (sqlite3_exec(db, sql, 0, 0, &err) != SQLITE_OK) {
    fprintf(stderr, "exec %s: %s\n", sql, err ? err : "?");
    exit(1);
  }
}

static void setup_rows(sqlite3 *db, int n) {
  sqlite3_stmt *st = 0;
  exec(db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)");
  exec(db, "BEGIN");
  die(db, sqlite3_prepare_v2(db, "INSERT INTO t VALUES(NULL,?,?)", -1, &st, 0), "prepare insert");
  for (int i = 0; i < n; i++) {
    sqlite3_bind_text(st, 1, "some value", -1, SQLITE_STATIC);
    sqlite3_bind_double(st, 2, (double)i);
    die(db, sqlite3_step(st), "step insert");
    sqlite3_reset(st);
  }
  sqlite3_finalize(st);
  exec(db, "COMMIT");
}

int main(int argc, char **argv) {
  if (argc < 4) {
    fprintf(stderr, "usage: benchc WORKLOAD DB N\n");
    return 2;
  }
  const char *work = argv[1];
  const char *path = argv[2];
  int n = atoi(argv[3]);

  /* Start from an empty database file. */
  remove(path);
  remove("-wal");
  char wpath[4096];
  snprintf(wpath, sizeof(wpath), "%s-wal", path);
  remove(wpath);

  sqlite3 *db = 0;
  if (sqlite3_open(path, &db) != SQLITE_OK) {
    fprintf(stderr, "open: %s\n", sqlite3_errmsg(db));
    return 1;
  }
  sqlite3_busy_timeout(db, 5000);

  double t0 = 0, t1 = 0;
  volatile long long sink = 0;

  if (strcmp(work, "insert") == 0) {
    exec(db, "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL)");
    sqlite3_stmt *st = 0;
    exec(db, "BEGIN");
    die(db, sqlite3_prepare_v2(db, "INSERT INTO t VALUES(NULL,?,?)", -1, &st, 0), "prepare");
    t0 = now_ns();
    for (int i = 0; i < n; i++) {
      sqlite3_bind_text(st, 1, "some value", -1, SQLITE_STATIC);
      sqlite3_bind_double(st, 2, (double)i);
      die(db, sqlite3_step(st), "step");
      sqlite3_reset(st);
    }
    t1 = now_ns();
    exec(db, "COMMIT");
    sqlite3_finalize(st);
  } else if (strcmp(work, "scan") == 0) {
    setup_rows(db, n);
    sqlite3_stmt *st = 0;
    die(db, sqlite3_prepare_v2(db, "SELECT a,b,c FROM t", -1, &st, 0), "prepare");
    t0 = now_ns();
    while (sqlite3_step(st) == SQLITE_ROW) {
      sink += sqlite3_column_int64(st, 0);
      sink += sqlite3_column_bytes(st, 1);
      sink += (long long)sqlite3_column_double(st, 2);
    }
    t1 = now_ns();
    sqlite3_finalize(st);
  } else if (strcmp(work, "scanstream") == 0) {
    /* The same scan. The C library steps rows one at a time, so "scan" is already the lazy
    ** shape on this side: "scanstream" exists to compare it with the Go engine's lazy path,
    ** QueryStream, instead of with the API that materialises its result. */
    setup_rows(db, n);
    sqlite3_stmt *st = 0;
    die(db, sqlite3_prepare_v2(db, "SELECT a,b,c FROM t", -1, &st, 0), "prepare");
    t0 = now_ns();
    while (sqlite3_step(st) == SQLITE_ROW) {
      sink += sqlite3_column_int64(st, 0);
      sink += sqlite3_column_bytes(st, 1);
      sink += (long long)sqlite3_column_double(st, 2);
    }
    t1 = now_ns();
    sqlite3_finalize(st);
  } else if (strcmp(work, "lookup") == 0) {
    setup_rows(db, n);
    exec(db, "CREATE INDEX ti ON t(c)");
    sqlite3_stmt *st = 0;
    die(db, sqlite3_prepare_v2(db, "SELECT b FROM t WHERE c=?", -1, &st, 0), "prepare");
    t0 = now_ns();
    for (int i = 0; i < n; i++) {
      sqlite3_bind_double(st, 1, (double)(i % n));
      if (sqlite3_step(st) == SQLITE_ROW) sink += sqlite3_column_bytes(st, 0);
      sqlite3_reset(st);
    }
    t1 = now_ns();
    sqlite3_finalize(st);
  } else if (strcmp(work, "update") == 0) {
    setup_rows(db, n);
    sqlite3_stmt *st = 0;
    exec(db, "BEGIN");
    die(db, sqlite3_prepare_v2(db, "UPDATE t SET b=? WHERE a=?", -1, &st, 0), "prepare");
    t0 = now_ns();
    for (int i = 0; i < n; i++) {
      sqlite3_bind_text(st, 1, "changed", -1, SQLITE_STATIC);
      sqlite3_bind_int64(st, 2, (sqlite3_int64)(i + 1));
      die(db, sqlite3_step(st), "step");
      sqlite3_reset(st);
    }
    t1 = now_ns();
    exec(db, "COMMIT");
    sqlite3_finalize(st);
  } else if (strcmp(work, "join") == 0) {
    sqlite3_stmt *st = 0;
    exec(db, "CREATE TABLE u(k INTEGER PRIMARY KEY, x REAL)");
    exec(db, "CREATE TABLE v(k INTEGER PRIMARY KEY, x REAL)");
    exec(db, "BEGIN");
    die(db, sqlite3_prepare_v2(db, "INSERT INTO u VALUES(?,?)", -1, &st, 0), "prepare u");
    for (int i = 0; i < n; i++) {
      sqlite3_bind_int64(st, 1, i + 1);
      sqlite3_bind_double(st, 2, (double)i);
      die(db, sqlite3_step(st), "step u");
      sqlite3_reset(st);
    }
    sqlite3_finalize(st);
    die(db, sqlite3_prepare_v2(db, "INSERT INTO v VALUES(?,?)", -1, &st, 0), "prepare v");
    for (int i = 0; i < n; i++) {
      sqlite3_bind_int64(st, 1, i + 1);
      sqlite3_bind_double(st, 2, (double)i * 2);
      die(db, sqlite3_step(st), "step v");
      sqlite3_reset(st);
    }
    sqlite3_finalize(st);
    exec(db, "COMMIT");
    die(db, sqlite3_prepare_v2(db,
        "SELECT count(*), sum(v.x) FROM u JOIN v ON v.k=u.k", -1, &st, 0), "prepare join");
    t0 = now_ns();
    while (sqlite3_step(st) == SQLITE_ROW) {
      sink += sqlite3_column_int64(st, 0);
      sink += (long long)sqlite3_column_double(st, 1);
    }
    t1 = now_ns();
    sqlite3_finalize(st);
  } else if (strcmp(work, "group") == 0) {
    setup_rows(db, n);
    sqlite3_stmt *st = 0;
    die(db, sqlite3_prepare_v2(db,
        "SELECT CAST(c AS INTEGER)%10, count(*), sum(c) FROM t GROUP BY 1", -1, &st, 0), "prepare");
    t0 = now_ns();
    while (sqlite3_step(st) == SQLITE_ROW) {
      sink += sqlite3_column_int64(st, 1);
      sink += (long long)sqlite3_column_double(st, 2);
    }
    t1 = now_ns();
    sqlite3_finalize(st);
  } else if (strcmp(work, "order") == 0) {
    setup_rows(db, n);
    sqlite3_stmt *st = 0;
    die(db, sqlite3_prepare_v2(db, "SELECT a,b,c FROM t ORDER BY b, a LIMIT 100", -1, &st, 0), "prepare");
    t0 = now_ns();
    while (sqlite3_step(st) == SQLITE_ROW) sink += sqlite3_column_int64(st, 0);
    t1 = now_ns();
    sqlite3_finalize(st);
  } else {
    fprintf(stderr, "unknown workload %s\n", work);
    return 2;
  }

  if (sink == 42) fprintf(stderr, " ");
  printf("%.0f\n", t1 - t0);
  sqlite3_close(db);
  return 0;
}
