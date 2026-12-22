/* Hold a WAL read or write transaction open for a while, then report what it saw.
**
** Usage: walholder DB SECONDS [read|write]
**
** In write mode it takes a write transaction, inserts a row nothing has committed yet, sleeps
** and commits, printing "holding" before the sleep and "committed" after. The tests use that to
** check that this engine neither reads the uncommitted row nor loses the committed one.
**
** Opens the database, starts a read transaction with a query, prints "holding", waits,
** then runs the same query again inside that transaction and prints both counts. Used by
** TestCReaderBlocksOurWALWriter: a C read transaction must block this engine's writer
** rather than be corrupted by it, and the C reader must see one stable snapshot.
*/
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include "sqlite3.h"

static int count_rows(sqlite3 *db, const char *sql, long long *out, char *err, int nerr) {
  sqlite3_stmt *st = 0;
  int rc = sqlite3_prepare_v2(db, sql, -1, &st, 0);
  if (rc != SQLITE_OK) { snprintf(err, nerr, "%s", sqlite3_errmsg(db)); return rc; }
  long long n = 0;
  while ((rc = sqlite3_step(st)) == SQLITE_ROW) n += sqlite3_column_int64(st, 0);
  if (rc != SQLITE_DONE) { snprintf(err, nerr, "%s", sqlite3_errmsg(db)); sqlite3_finalize(st); return rc; }
  sqlite3_finalize(st);
  *out = n;
  return SQLITE_OK;
}

int main(int argc, char **argv) {
  if (argc < 3 || argc > 4) { fprintf(stderr, "usage: walholder DB SECONDS [read|write]\n"); return 2; }
  int writeMode = (argc == 4 && strcmp(argv[3], "write") == 0);
  int idleMode = (argc == 4 && strcmp(argv[3], "idle") == 0);
  int pollMode = (argc == 4 && strcmp(argv[3], "poll") == 0);
  sqlite3 *db = 0;
  if (sqlite3_open_v2(argv[1], &db, SQLITE_OPEN_READWRITE, 0) != SQLITE_OK) {
    fprintf(stderr, "open: %s\n", sqlite3_errmsg(db));
    return 1;
  }
  char err[512] = {0};
  long long first = 0, second = 0;
  if (idleMode || pollMode) {
    /* Read once so the WAL and -shm are created, then hold the database open without a
     * transaction: the -shm stays mapped and this process takes no read or write lock. In poll
     * mode each later read is a new transaction, so it sees commits made in between. */
    int rounds = pollMode ? atoi(argv[2]) : 1;
    int i;
    for (i = 0; i < rounds; i++) {
      if (count_rows(db, "SELECT count(*) FROM t", &first, err, sizeof err) != SQLITE_OK) {
        fprintf(stderr, "poll read: %s\n", err);
        return 1;
      }
      printf("count %lld\n", first);
      fflush(stdout);
      if (pollMode) sleep(1);
    }
    if (!pollMode) {
      printf("holding\n");
      fflush(stdout);
      int isecs = atoi(argv[2]);
      if (isecs > 0) sleep(isecs);
    }
    sqlite3_close(db);
    return 0;
  }
  if (writeMode) {
    /* A write transaction with a row that is not committed until the sleep is over. */
    if (sqlite3_exec(db, "BEGIN IMMEDIATE", 0, 0, 0) != SQLITE_OK) {
      fprintf(stderr, "begin: %s\n", sqlite3_errmsg(db));
      return 1;
    }
    if (sqlite3_exec(db, "INSERT INTO t VALUES(2000,'c-uncommitted')", 0, 0, 0) != SQLITE_OK) {
      fprintf(stderr, "insert: %s\n", sqlite3_errmsg(db));
      return 1;
    }
    printf("holding\n");
    fflush(stdout);
    int wsecs = atoi(argv[2]);
    if (wsecs > 0) sleep(wsecs);
    if (sqlite3_exec(db, "COMMIT", 0, 0, 0) != SQLITE_OK) {
      fprintf(stderr, "commit: %s\n", sqlite3_errmsg(db));
      return 1;
    }
    printf("committed\n");
    sqlite3_close(db);
    return 0;
  }
  sqlite3_exec(db, "BEGIN", 0, 0, 0);
  if (count_rows(db, "SELECT count(*) FROM t", &first, err, sizeof err) != SQLITE_OK) {
    fprintf(stderr, "first read: %s\n", err);
    return 1;
  }
  printf("holding\n");
  fflush(stdout);
  int secs = atoi(argv[2]);
  if (secs > 0) sleep(secs);
  if (count_rows(db, "SELECT count(*) FROM t", &second, err, sizeof err) != SQLITE_OK) {
    fprintf(stderr, "second read: %s\n", err);
    return 1;
  }
  if (sqlite3_exec(db, "COMMIT", 0, 0, 0) != SQLITE_OK) {
    fprintf(stderr, "commit: %s\n", sqlite3_errmsg(db));
    return 1;
  }
  printf("rows %lld %lld\n", first, second);
  sqlite3_close(db);
  return 0;
}
