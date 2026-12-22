/* shmprobe: hold a write-ahead-log database open and copy its -shm region.
 *
 * Usage: shmprobe DATABASE OUT
 *
 * The copy is a research fixture for the -shm reader. The C library writes the
 * region in native byte order (it is a memory-mapped structure, not a file
 * format), so a reader must use the byte order of the host it runs on.
 */
#include "sqlite3.h"
#include <stdio.h>
#include <stdlib.h>

int main(int argc, char **argv) {
    sqlite3 *db = NULL;
    char *err = NULL;
    char path[1024];
    int keep;
    if (argc < 3) return 2;
    keep = (argc > 3);
    snprintf(path, sizeof path, "%s-shm", argv[1]);
    if (!keep) {
        remove(argv[1]); remove(path);
    }
    if (sqlite3_open(argv[1], &db) != SQLITE_OK) return 3;
    if (!keep) {
        const char *setup =
            "PRAGMA journal_mode=WAL;"
            "CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT);"
            "INSERT INTO t VALUES(1,'x'),(2,'y'),(3,'z');";
        if (sqlite3_exec(db, setup, NULL, NULL, &err) != SQLITE_OK) {
            fprintf(stderr, "%s\n", err ? err : "setup failed");
            return 4;
        }
    }
    /* Hold a read statement open so the region stays mapped and read marks are set. */
    sqlite3_stmt *st = NULL;
    if (sqlite3_prepare_v2(db, "SELECT count(*) FROM t", -1, &st, NULL) != SQLITE_OK) return 5;
    sqlite3_step(st);
    FILE *f = fopen(path, "rb");
    if (!f) { perror("shm"); return 6; }
    FILE *out = fopen(argv[2], "wb");
    if (!out) return 7;
    unsigned char buf[4096];
    size_t n;
    while ((n = fread(buf, 1, sizeof buf, f)) > 0) fwrite(buf, 1, n, out);
    fclose(out);
    fclose(f);
    sqlite3_finalize(st);
    sqlite3_close(db);
    return 0;
}
