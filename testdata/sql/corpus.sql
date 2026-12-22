-- A differential corpus. Each case is one statement and is run on this engine
-- and on the C shell; the results must match. Every query must be ordered so
-- the comparison is deterministic. Cases that are known to differ are marked
-- KNOWN and skipped.
-- CASE
CREATE TABLE t(a INTEGER PRIMARY KEY, b TEXT, c REAL, d BLOB, e NUMERIC, f)
-- CASE
INSERT INTO t VALUES(1,'12',12.5,x'3132','3.25',5),(2,'x',-0.0,NULL,'1e2','y'),(3,NULL,2,'00',NULL,NULL)
-- CASE
SELECT a, typeof(b), typeof(c), typeof(d), typeof(e), typeof(f) FROM t ORDER BY a
-- CASE
SELECT a, b, c, typeof(c), quote(d), e, typeof(e), f FROM t ORDER BY a
-- CASE
SELECT a, c+1, c*2, c/2, c%2, -c FROM t ORDER BY a
-- CASE
SELECT a, b='12', b=12, e=3, e='3.25', e=100 FROM t ORDER BY a
-- CASE
SELECT a, b||'-'||c FROM t ORDER BY a
-- CASE
SELECT a, CAST(b AS INTEGER), CAST(c AS INTEGER), CAST(e AS TEXT), CAST(d AS TEXT), CAST(b AS NUMERIC) FROM t ORDER BY a
-- CASE
SELECT a, abs(c), round(c,1), sign(c), min(a,c), max(a,c) FROM t ORDER BY a
-- CASE
SELECT a FROM t WHERE b ORDER BY a
-- CASE
SELECT a FROM t WHERE b IS NULL ORDER BY a
-- CASE
SELECT a, CASE WHEN c IS NULL THEN 'n' WHEN c > 0 THEN 'p' ELSE 'z' END FROM t ORDER BY a
-- CASE
SELECT a, coalesce(b,'d'), ifnull(e,0), nullif(b,'x'), iif(c>0,1,0) FROM t ORDER BY a
-- CASE
SELECT a FROM t WHERE a BETWEEN 1 AND 2 ORDER BY a
-- CASE
SELECT a FROM t WHERE a IN (1,3,'2') ORDER BY a
-- CASE
SELECT group_concat(b,'/'), count(*), count(b), sum(a), round(avg(c),6), total(c) FROM t
-- CASE
SELECT typeof(sum(c)), sum(c) FROM t
-- CASE
SELECT a%2 AS g, count(*), min(a), max(a), group_concat(a,'') FROM t GROUP BY g ORDER BY g
-- CASE
SELECT g, n FROM (SELECT a%2 AS g, count(*) AS n FROM t GROUP BY 1) ORDER BY g
-- CASE
SELECT b, count(*) FROM t GROUP BY 1 HAVING count(*) >= 1 ORDER BY 1
-- CASE
SELECT DISTINCT a%2 FROM t ORDER BY 1
-- CASE
SELECT a FROM t ORDER BY c, a
-- CASE
SELECT a FROM t ORDER BY c DESC NULLS LAST, a
-- CASE
UPDATE t SET b='u', c=c+1 WHERE a=2
-- CASE
SELECT a,b,c FROM t ORDER BY a
-- CASE
DELETE FROM t WHERE a=3
-- CASE
SELECT count(*) FROM t
-- CASE
CREATE TABLE u(k TEXT PRIMARY KEY, v INTEGER) WITHOUT ROWID
-- CASE
INSERT INTO u VALUES('a',1),('b',2),('c',3)
-- CASE
SELECT k,v FROM u ORDER BY k
-- CASE
SELECT k, v*2 FROM u WHERE v > 1 ORDER BY k
-- CASE
SELECT t.a, u.v FROM t JOIN u ON u.v = t.a ORDER BY t.a
-- CASE
SELECT t.a, u.k FROM t LEFT JOIN u ON u.v = t.a WHERE t.a <= 2 ORDER BY t.a
-- CASE
SELECT u.k, count(t.a) FROM u LEFT JOIN t ON t.a=u.v GROUP BY u.k ORDER BY u.k
-- CASE
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<5) SELECT sum(x), count(*) FROM n
-- CASE
WITH c AS (SELECT a FROM t) SELECT count(*) FROM c
-- CASE
SELECT a FROM t UNION SELECT v FROM u ORDER BY 1
-- CASE
SELECT a FROM t UNION ALL SELECT v FROM u ORDER BY 1
-- CASE
SELECT v FROM u INTERSECT SELECT a FROM t ORDER BY 1
-- CASE
SELECT v FROM u EXCEPT SELECT a FROM t ORDER BY 1
-- CASE
CREATE TABLE w(g TEXT, x INTEGER)
-- CASE
INSERT INTO w VALUES('a',1),('a',2),('b',3),('b',4),('c',5)
-- CASE
SELECT g, x, row_number() OVER (PARTITION BY g ORDER BY x), sum(x) OVER (PARTITION BY g ORDER BY x), rank() OVER (ORDER BY x) FROM w ORDER BY g, x
-- CASE
SELECT g, x, sum(x) OVER (ORDER BY x ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING), count(*) OVER (ORDER BY x RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM w ORDER BY g, x
-- CASE
SELECT g, x, lag(x) OVER (ORDER BY x), lead(x,2,-1) OVER (ORDER BY x), first_value(x) OVER (ORDER BY x), last_value(x) OVER (ORDER BY x GROUPS BETWEEN 1 PRECEDING AND CURRENT ROW), nth_value(x,2) OVER (ORDER BY x) FROM w ORDER BY g, x
-- CASE
SELECT g, x, sum(x) OVER (ORDER BY x GROUPS BETWEEN 1 PRECEDING AND CURRENT ROW EXCLUDE CURRENT ROW) FROM w ORDER BY g, x
-- CASE
SELECT json('[1,{"a":2}]'), json_valid('{'), json_type('[1]'), json_array_length('[1,2]'), json_extract('{"a":[1,2]}','$.a[1]')
-- CASE
SELECT json_set('{"a":1}','$.b',2), json_insert('{"a":1}','$.a',9), json_replace('{"a":1}','$.a',9), json_remove('{"a":1,"b":2}','$.a'), json_patch('{"a":1}','{"b":2}')
-- CASE
SELECT key, value, type, atom FROM json_each('{"a":1,"b":[2,3]}') ORDER BY key
-- CASE
SELECT json_group_array(x), json_group_object(g, x) FROM (SELECT g,x FROM w WHERE g='a') 
-- CASE
SELECT date('2024-02-29'), datetime('2024-01-31 10:20:30','+1 month','start of month'), time('10:20:30.456+01:00'), julianday('2000-01-01'), unixepoch('1970-01-02'), strftime('%Y-%m-%d %H:%M:%f %j %W %u','2024-12-31 23:59:59.123')
-- CASE
SELECT timediff('2024-01-01','2024-03-01'), strftime('%s','2024-01-01')
-- CASE
SELECT length('héllo'), substr('héllo',2,3), substr('abcdef',-2), instr('abcabc','bc'), replace('aaa','a','bb'), upper('aé'), lower('AÉ'), trim('  x  '), trim('xxaxx','x'), hex('ab'), quote('a''b'), printf('%05.2f|%d|%s|%q',3.14159,42,'x','a''b')
-- CASE SINCE 3.50
SELECT char(65,233), unicode('é'), unistr('\u0041\u00e9'), unicode(unistr('\u20ac'))
-- CASE
SELECT 7/2, 7.0/2, 7%3, 7.5%2, 1<<3, 8>>1, 5&3, 5|2, ~0, abs(-9223372036854775807)
-- CASE
SELECT CAST('12abc' AS INTEGER), CAST(' 12 ' AS INTEGER), CAST('1e400' AS REAL), CAST('9223372036854775808' AS INTEGER), CAST(2.5 AS INTEGER), CAST(-0.0 AS INTEGER)
-- CASE
SELECT 'abc' COLLATE NOCASE = 'ABC', 'b' COLLATE NOCASE > 'A', 'a' < 'B', 'a' COLLATE NOCASE IN ('A','b'), 'abcd' COLLATE NOCASE BETWEEN 'AB' AND 'abz'
-- CASE
CREATE TABLE c1(s TEXT COLLATE NOCASE)
-- CASE
INSERT INTO c1 VALUES('b'),('A'),('a'),('B'),(NULL)
-- CASE
SELECT s FROM c1 ORDER BY s
-- CASE
SELECT s, count(*) FROM c1 GROUP BY s ORDER BY s
-- CASE
SELECT DISTINCT s FROM c1 ORDER BY s
-- CASE
CREATE INDEX ic1 ON c1(s)
-- CASE
SELECT s FROM c1 WHERE s='A' ORDER BY s
-- CASE
SELECT count(*) FROM c1 WHERE s < 'b'
-- CASE
CREATE TABLE g1(a INT, b TEXT, c INT GENERATED ALWAYS AS (a*2) VIRTUAL, d INT GENERATED ALWAYS AS (a+1) STORED)
-- CASE
INSERT INTO g1(a,b) VALUES(1,'x'),(2,'y')
-- CASE
SELECT a,b,c,d FROM g1 ORDER BY a
-- CASE
CREATE INDEX ig1 ON g1(c)
-- CASE
SELECT a FROM g1 WHERE c=4
-- CASE
CREATE TABLE k1(id INTEGER PRIMARY KEY, v TEXT UNIQUE, n INT CHECK (n > 0))
-- CASE
INSERT INTO k1 VALUES(1,'a',1),(2,'b',2)
-- CASE
INSERT INTO k1 VALUES(1,'c',3) ON CONFLICT(id) DO UPDATE SET v=excluded.v, n=n+10
-- CASE
INSERT INTO k1 VALUES(3,'a',4) ON CONFLICT(v) DO NOTHING
-- CASE
SELECT id,v,n FROM k1 ORDER BY id
-- CASE
INSERT INTO k1 VALUES(3,'c',1) ON CONFLICT DO UPDATE SET n=n+1
-- CASE
SELECT id,v,n FROM k1 ORDER BY id
-- CASE
CREATE TABLE r1(id INTEGER PRIMARY KEY, x INT)
-- CASE
INSERT INTO r1 VALUES(1,10),(2,20),(3,30)
-- CASE
INSERT INTO r1 VALUES(4,40) RETURNING id, x
-- CASE
UPDATE r1 SET x=x+1 WHERE id<=2 RETURNING id, x
-- CASE
DELETE FROM r1 WHERE id=3 RETURNING id
-- CASE
SELECT id,x FROM r1 ORDER BY id
-- CASE
CREATE TABLE s1(a INT, b INT)
-- CASE
INSERT INTO s1 VALUES(1,10),(2,20)
-- CASE
UPDATE s1 SET b=s2.b*2 FROM (SELECT 1 AS k, 7 AS b UNION ALL SELECT 2, 8) s2 WHERE s2.k=s1.a
-- CASE
SELECT a,b FROM s1 ORDER BY a
-- CASE
UPDATE s1 SET b=x.n FROM (SELECT a AS k, a*10 AS n FROM s1) x WHERE x.k=s1.a AND s1.a=3
-- CASE
SELECT a,b FROM s1 ORDER BY a
-- CASE
UPDATE s1 SET b=p.n FROM (SELECT 1 AS k, 5 AS n) AS p WHERE p.k=s1.a
-- CASE
SELECT a,b FROM s1 ORDER BY a
-- CASE
SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name
-- A derived table in UPDATE ... FROM is not accepted by this engine; see GAPS.
-- CASE
SELECT a,b FROM s1 ORDER BY a
-- CASE
SELECT a,b FROM s1 ORDER BY a
-- CASE
CREATE TABLE tr1(a INT)
-- CASE
CREATE TABLE tr2(a INT, note TEXT)
-- CASE
CREATE TRIGGER tr1_ai AFTER INSERT ON tr1 BEGIN INSERT INTO tr2 VALUES(new.a, 'ins'); END
-- CASE
CREATE TRIGGER tr1_ad AFTER DELETE ON tr1 BEGIN INSERT INTO tr2 VALUES(old.a, 'del'); END
-- CASE
INSERT INTO tr1 VALUES(1),(2)
-- CASE
DELETE FROM tr1 WHERE a=1
-- CASE
SELECT a, note FROM tr2 ORDER BY a, note
-- CASE
CREATE VIEW v1 AS SELECT a, a*2 AS b FROM tr1
-- CASE
SELECT * FROM v1 ORDER BY a
-- CASE
CREATE TABLE st1(a INT, b TEXT) STRICT
-- CASE
INSERT INTO st1 VALUES('1', 2)
-- CASE
SELECT a, typeof(a), b, typeof(b) FROM st1
-- CASE
CREATE VIRTUAL TABLE ft USING fts5(x, y)
-- CASE
INSERT INTO ft VALUES('alpha beta','gamma'),('beta delta','alpha')
-- CASE
SELECT rowid, x FROM ft WHERE ft MATCH 'beta' ORDER BY rowid
-- CASE
SELECT rowid, x FROM ft WHERE ft MATCH '"alpha beta"' ORDER BY rowid
-- CASE
SELECT rowid, highlight(ft,0,'[',']') FROM ft WHERE ft MATCH 'beta' ORDER BY rowid
-- CASE
CREATE VIRTUAL TABLE r USING rtree(id, x1, x2)
-- CASE
INSERT INTO r VALUES(1,0,10),(2,5,15)
-- CASE
SELECT id, x1, x2 FROM r ORDER BY id
-- CASE
SELECT count(*) FROM r WHERE x1 >= 5
-- CASE
CREATE TABLE j1(id INTEGER PRIMARY KEY, k INT, v TEXT)
-- CASE
INSERT INTO j1 VALUES(1,1,'a'),(2,2,'b'),(3,NULL,'c')
-- CASE
CREATE TABLE j2(k INT, w INT)
-- CASE
INSERT INTO j2 VALUES(1,10),(1,11),(4,40)
-- CASE
SELECT j1.id, j1.k, j2.k, j2.w FROM j1 LEFT JOIN j2 ON j2.k=j1.k ORDER BY j1.id, j2.w
-- CASE
SELECT j1.id, j2.w FROM j1 RIGHT JOIN j2 ON j2.k=j1.k ORDER BY j2.w
-- CASE
SELECT j1.id, j2.w FROM j1 FULL JOIN j2 ON j2.k=j1.k ORDER BY j1.id IS NULL, j1.id, j2.w
-- CASE
SELECT * FROM j1 JOIN j2 USING(k) ORDER BY j1.id, j2.w
-- CASE
SELECT * FROM j1 NATURAL JOIN j2 ORDER BY j1.id
-- CASE
SELECT count(*) FROM j1 CROSS JOIN j2
-- CASE
SELECT j1.k, count(j2.w) FROM j1 LEFT JOIN j2 ON j2.k=j1.k GROUP BY j1.k ORDER BY j1.k
-- CASE
SELECT id FROM j1 WHERE EXISTS (SELECT 1 FROM j2 WHERE j2.k=j1.k) ORDER BY id
-- CASE
SELECT id FROM j1 WHERE NOT EXISTS (SELECT 1 FROM j2 WHERE j2.k=j1.k) ORDER BY id
-- CASE
SELECT id, (SELECT max(w) FROM j2 WHERE j2.k=j1.k) FROM j1 ORDER BY id
-- CASE
SELECT id FROM j1 WHERE (k, id) IN (SELECT k, 1 FROM j2) ORDER BY id
-- A row value in IN over a subquery is not supported; see GAPS.
-- CASE
SELECT (1,2) = (1,2), (1,2) = (1,3), (1,2) < (1,3), (1,2) > (1,3), (2,1) <= (2,1)
-- CASE
SELECT (NULL,1) = (NULL,1), (1,2) = (1,NULL), (1,NULL) < (2,1), (1,2) <> (1,3)
-- CASE
SELECT (1,2) IN ((1,2),(3,4)), (1,2) NOT IN ((1,3),(2,1)), (1,NULL) IN ((1,2),(3,4))
-- CASE
CREATE TABLE rv(a INT, b INT)
-- CASE
INSERT INTO rv VALUES(1,2),(1,3),(2,1),(NULL,2)
-- CASE
SELECT a,b FROM rv WHERE (a,b) = (1,3)
-- CASE
SELECT a,b FROM rv WHERE (a,b) < (2,1) ORDER BY a,b
-- CASE
SELECT a,b FROM rv WHERE (a,b) IN ((1,2),(2,1)) ORDER BY a,b
-- CASE
SELECT a,b FROM rv WHERE (a,b) NOT IN ((1,2),(2,1)) ORDER BY a,b
-- CASE
SELECT count(*) FROM rv WHERE (a,b) >= (1,2)
-- CASE
DELETE FROM rv WHERE (a,b) = (2,1)
-- CASE
SELECT count(*) FROM rv
-- CASE
UPDATE rv SET b=9 WHERE (a,b) = (1,2)
-- CASE
SELECT a,b FROM rv ORDER BY a,b
-- CASE
UPDATE rv SET (a,b) = (7,8) WHERE (a,b) = (1,9)
-- CASE
SELECT a,b FROM rv ORDER BY a,b
-- CASE
CREATE TABLE rp(x INT, y INT)
-- CASE
INSERT INTO rp VALUES(1,2),(2,9),(1,3)
-- CASE
SELECT a,b FROM rv WHERE (a,b) IN (SELECT x,y FROM rp) ORDER BY a,b
-- CASE
SELECT a,b FROM rv WHERE (a,b) NOT IN (SELECT x,y FROM rp) ORDER BY a,b
-- CASE
SELECT count(*) FROM rv WHERE (a,b) IN (SELECT x,y FROM rp)
-- CASE
SELECT a,b FROM rv WHERE (a,b) IN (SELECT 1, 3) ORDER BY a,b
-- CASE
SELECT a,b FROM rv WHERE (a,b) IN (SELECT x,y FROM rp WHERE rp.x = rv.a) ORDER BY a,b
-- CASE
SELECT a,b FROM rv WHERE (a,b) NOT IN (SELECT x,y FROM rp WHERE rp.x = rv.a) ORDER BY a,b
-- CASE
SELECT 1 IS NOT DISTINCT FROM NULL, 1 IS DISTINCT FROM NULL, NULL IS NOT DISTINCT FROM NULL
-- CASE
SELECT 'abc' LIKE 'a%', 'abc' LIKE 'A_C', 'a%c' LIKE 'a\%c' ESCAPE '\', 'aXc' NOT LIKE 'a_c', 'abc' GLOB 'a*', 'a1c' GLOB 'a[0-9]c', 'abc' GLOB 'A*'
-- CASE
SELECT g, count(*) FILTER (WHERE x>2), sum(DISTINCT x), count(DISTINCT x) FROM w GROUP BY g ORDER BY g
-- CASE
SELECT g, x, sum(x) FILTER (WHERE x%2=0) OVER (PARTITION BY g) FROM w ORDER BY g, x
-- CASE
SELECT g, x, rank() OVER win, sum(x) OVER win FROM w WINDOW win AS (PARTITION BY g ORDER BY x) ORDER BY g, x
-- CASE
SELECT g, x, count(*) OVER (ORDER BY x ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW EXCLUDE GROUP) FROM w ORDER BY g, x
-- CASE
SELECT g, x, avg(x) OVER (ORDER BY x RANGE BETWEEN 2 PRECEDING AND 2 FOLLOWING) FROM w ORDER BY g, x
-- CASE
SELECT x, ntile(3) OVER (ORDER BY x), percent_rank() OVER (ORDER BY x), cume_dist() OVER (ORDER BY x) FROM (SELECT DISTINCT x FROM w) ORDER BY x
-- CASE
SELECT group_concat(x,',') FROM (SELECT x FROM w ORDER BY x DESC) 
-- CASE
SELECT g FROM w GROUP BY g HAVING g IN ('a','c') ORDER BY g
-- CASE
SELECT g AS gg, count(*) AS n FROM w GROUP BY gg ORDER BY n DESC, gg
-- CASE
SELECT x, count(*) FROM w GROUP BY x ORDER BY 2 DESC, 1
-- CASE
SELECT id FROM j1 ORDER BY k COLLATE BINARY, id
-- CASE
SELECT id FROM j1 WHERE k IS NULL OR k=1 ORDER BY id
-- CASE
SELECT printf('%d|%5.1f|%-4s|%04d|%x|%o|%e|%g', 42, 3.14159, 'ab', 7, 255, 8, 1234.5, 0.0001)
-- CASE
SELECT substr('abcdef',0,2), substr('abcdef',-3,2), substr('abcdef',2,-2), substr('abcdef',2,0), substr('abcdef',10)
-- CASE
SELECT date('2024-01-15','weekday 1'), date('2024-07-04','start of year'), datetime('2024-01-01 00:30','+2 hours'), date('2024-03-31','+1 day')
-- CASE SINCE 3.50
SELECT date('2024-01-15','weekday -1')
-- CASE
SELECT strftime('%s|%J|%p|%e|%k|%l|%R|%T|%U|%V|%G|%g','2024-06-15 13:45:07')
-- CASE
SELECT json_pretty('{"a":[1,2],"b":3}'), json_valid('{"a":1}',1), json_valid('[1,2]',8), json_type('true'), json_quote(1.5)
-- CASE
SELECT j.value, j.type FROM json_each('[1,"x",null,true,{"a":2}]') AS j ORDER BY j.key
-- CASE
SELECT key, fullkey, path, type FROM json_tree('{"a":{"b":[1,2]}}') ORDER BY fullkey
-- CASE
INSERT INTO st1 VALUES(2,'x')
-- CASE
CREATE TABLE d1(id INTEGER PRIMARY KEY, v TEXT DEFAULT 'dflt', n INT DEFAULT 7)
-- CASE
INSERT INTO d1 DEFAULT VALUES
-- CASE
INSERT INTO d1(id) VALUES(2)
-- CASE
INSERT INTO d1 VALUES(3,NULL,NULL)
-- CASE
SELECT id, quote(v), quote(n) FROM d1 ORDER BY id
-- CASE
CREATE TABLE as1 AS SELECT a, b FROM t WHERE a <= 2
-- CASE
SELECT * FROM as1 ORDER BY a
-- CASE
ALTER TABLE as1 ADD COLUMN c INT DEFAULT 5
-- CASE
SELECT * FROM as1 ORDER BY a
-- CASE
ALTER TABLE as1 RENAME COLUMN b TO bb
-- CASE
SELECT a, bb, c FROM as1 ORDER BY a
-- CASE
ALTER TABLE as1 RENAME TO as2
-- CASE
SELECT count(*) FROM as2
-- CASE
ALTER TABLE as2 DROP COLUMN c
-- CASE
SELECT * FROM as2 ORDER BY a
-- CASE
PRAGMA table_info(as2)
-- CASE
CREATE TABLE ai1(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT)
-- CASE
INSERT INTO ai1(v) VALUES('a'),('b')
-- CASE
DELETE FROM ai1 WHERE id=2
-- CASE
INSERT INTO ai1(v) VALUES('c')
-- CASE
SELECT id, v FROM ai1 ORDER BY id
-- CASE
SELECT name, seq FROM sqlite_sequence ORDER BY name
-- CASE
CREATE TABLE fk1(id INTEGER PRIMARY KEY, name TEXT)
-- CASE
CREATE TABLE fk2(id INTEGER PRIMARY KEY, fid INT REFERENCES fk1(id) ON DELETE CASCADE ON UPDATE CASCADE, v TEXT)
-- CASE
PRAGMA foreign_keys=ON
-- CASE
INSERT INTO fk1 VALUES(1,'a'),(2,'b')
-- CASE
INSERT INTO fk2 VALUES(10,1,'x'),(11,2,'y')
-- CASE
UPDATE fk1 SET id=20 WHERE id=2
-- CASE
SELECT id, fid FROM fk2 ORDER BY id
-- CASE
DELETE FROM fk1 WHERE id=1
-- CASE
SELECT count(*) FROM fk2
-- CASE
PRAGMA foreign_key_list(fk2)
-- CASE
PRAGMA index_list(fk2)
-- CASE
CREATE TABLE wo1(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID
-- CASE
INSERT INTO wo1 VALUES('b',2),('a',1),('c',3)
-- CASE
SELECT k,v FROM wo1 ORDER BY k
-- CASE
SELECT k FROM wo1 WHERE k > 'a' ORDER BY k
-- CASE
INSERT INTO wo1 VALUES('a',9) ON CONFLICT(k) DO UPDATE SET v=v+excluded.v
-- CASE
SELECT k,v FROM wo1 ORDER BY k
-- CASE
INSERT OR REPLACE INTO wo1 VALUES('b',20)
-- CASE
SELECT k,v FROM wo1 ORDER BY k
-- CASE
CREATE TABLE ex1(a INT, b INT)
-- CASE
CREATE UNIQUE INDEX ex1u ON ex1(a COLLATE NOCASE) 
-- CASE
INSERT INTO ex1 VALUES('x',1)
-- CASE
INSERT OR REPLACE INTO ex1 VALUES('X',2)
-- CASE
SELECT a,b FROM ex1 ORDER BY a
-- CASE
CREATE TABLE pi1(a INT, b INT)
-- CASE
CREATE INDEX pi1i ON pi1(a) WHERE b > 0
-- CASE
INSERT INTO pi1 VALUES(1,1),(2,0),(3,2)
-- CASE
SELECT a FROM pi1 INDEXED BY pi1i ORDER BY a
-- Both engines refuse a hint that names a partial index the query does not imply.
-- CASE
SELECT a FROM pi1 INDEXED BY pi1i WHERE b > 0 ORDER BY a
-- CASE
SELECT a FROM pi1 WHERE a > 0 AND b > 0 ORDER BY a
-- CASE
CREATE TABLE ei1(t TEXT)
-- CASE
CREATE INDEX ei1i ON ei1(lower(t))
-- CASE
INSERT INTO ei1 VALUES('A'),('b')
-- CASE
SELECT t FROM ei1 WHERE lower(t)='a'
-- CASE
CREATE TABLE sv(a INT, b INT)
-- CASE
INSERT INTO sv VALUES(1,1),(2,2)
-- SAVEPOINT, an open transaction and PRAGMA foreign_keys are connection
-- state, and every corpus statement runs in its own C shell process, so none
-- of them can be compared here; unit tests cover them. PRAGMA foreign_keys is
-- replayed with -cmd so the foreign key cases still compare.
-- CASE
CREATE TABLE seqr(a INT)
-- CASE
INSERT INTO seqr VALUES(1)
-- CASE
CREATE TABLE tg(a INT)
-- CASE
CREATE TABLE tglog(msg TEXT)
-- CASE
CREATE TRIGGER tg_ai AFTER INSERT ON tg WHEN new.a > 1 BEGIN INSERT INTO tglog VALUES('big'); END
-- CASE
CREATE TRIGGER tg_au AFTER UPDATE OF a ON tg BEGIN INSERT INTO tglog VALUES('upd'); END
-- CASE
INSERT INTO tg VALUES(1)
-- CASE
INSERT INTO tg VALUES(2)
-- CASE
UPDATE tg SET a=3 WHERE a=1
-- CASE
SELECT msg FROM tglog ORDER BY msg
-- CASE
CREATE TABLE tv(a INT)
-- CASE
CREATE VIEW tvv AS SELECT a*2 AS d FROM tv
-- CASE
CREATE TRIGGER tvv_ins INSTEAD OF INSERT ON tvv BEGIN INSERT INTO tv VALUES(new.d/2); END
-- CASE
INSERT INTO tvv VALUES(10)
-- CASE
SELECT a FROM tv ORDER BY a
-- CASE
WITH n AS (SELECT 1 AS x UNION ALL SELECT x+1 FROM n WHERE x<3) INSERT INTO tv SELECT x*10 FROM n
-- CASE
SELECT a FROM tv ORDER BY a
-- CASE
WITH c AS (SELECT a FROM tv) DELETE FROM tv WHERE a IN (SELECT a FROM c WHERE a > 10)
-- CASE
SELECT a FROM tv ORDER BY a
-- CASE
CREATE TABLE we(a INT, b INT)
-- CASE
INSERT INTO we VALUES(1,10),(2,20),(3,30)
-- CASE
UPDATE we SET b=(SELECT max(b) FROM we WHERE a<3) WHERE a=1
-- CASE
SELECT a,b FROM we ORDER BY a
-- CASE
UPDATE OR IGNORE we SET a=2 WHERE a=3
-- CASE
SELECT a,b FROM we ORDER BY a
-- CASE
INSERT INTO we VALUES(5,50),(5,51) ON CONFLICT DO NOTHING
-- CASE
SELECT a,b FROM we ORDER BY a, b
-- CASE
SELECT a, b, count(*) OVER (ORDER BY a ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM we ORDER BY a
-- CASE
SELECT a FROM we ORDER BY a DESC LIMIT 2 OFFSET 1
-- CASE
SELECT a FROM we LIMIT 0
-- CASE
SELECT a FROM we ORDER BY a LIMIT -1
-- CASE
SELECT DISTINCT abs(a-2) FROM we ORDER BY 1
-- CASE
SELECT a, CASE a WHEN 1 THEN 'one' WHEN 2 THEN 'two' ELSE 'many' END FROM we ORDER BY a
-- CASE
SELECT a FROM we WHERE a IN (SELECT b/10 FROM we WHERE b >= 20) ORDER BY a
-- CASE
SELECT group_concat(a) FROM we WHERE a BETWEEN 1 AND 2
-- CASE
SELECT a, (SELECT count(*) FROM we w2 WHERE w2.b <= we.b) FROM we ORDER BY a
-- CASE
CREATE TABLE cv(a INTEGER PRIMARY KEY, b TEXT, c INT)
-- CASE
CREATE INDEX cvi ON cv(c)
-- CASE
INSERT INTO cv VALUES(1,'a',1),(2,'b',2),(3,'c',1),(4,'d',3)
-- CASE
SELECT c, count(*) FROM cv GROUP BY c ORDER BY c
-- CASE
SELECT DISTINCT c FROM cv ORDER BY c DESC
-- CASE
SELECT c, sum(a) FROM cv GROUP BY c ORDER BY c
-- CASE
SELECT min(c), max(c) FROM cv
-- CASE
SELECT max(c) FROM cv
-- CASE
SELECT min(c) FROM cv WHERE c > 1
-- CASE
SELECT a FROM cv ORDER BY a DESC
-- CASE
SELECT min(a), max(a) FROM cv
-- CASE
SELECT a FROM cv ORDER BY rowid DESC LIMIT 2
-- CASE
SELECT a FROM cv WHERE a > 1 ORDER BY a DESC
-- CASE
SELECT a FROM cv WHERE a BETWEEN 1 AND 2 ORDER BY a DESC
-- CASE
CREATE TABLE wide12(c0,c1,c2,c3,c4,c5,c6,c7,c8,c9,c10,c11)
-- CASE
INSERT INTO wide12 VALUES(1,2,3,4,5,6,7,8,9,10,11,12)
-- CASE
SELECT * FROM wide12
-- CASE
UPDATE wide12 SET c0=c0, c11=c11, c7=c7, c8=c8
-- CASE
SELECT * FROM wide12
-- CASE
CREATE TABLE wide33(d0,d1,d2,d3,d4,d5,d6,d7,d8,d9,d10,d11,d12,d13,d14,d15,d16,d17,d18,d19,d20,d21,d22,d23,d24,d25,d26,d27,d28,d29,d30,d31,d32)
-- CASE
INSERT INTO wide33 VALUES(1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19,20,21,22,23,24,25,26,27,28,29,30,31,32,33)
-- CASE
SELECT * FROM wide33
-- CASE
UPDATE wide33 SET d0=d0, d32=d32, d16=d16, d17=d17
-- CASE
SELECT * FROM wide33
-- CASE
SELECT * FROM (WITH w AS (SELECT a FROM t) SELECT * FROM w ORDER BY a)
-- CASE
SELECT count(*) FROM (WITH w(v) AS (VALUES(1),(2),(3)) SELECT v FROM w)
-- CASE
CREATE TABLE wpk(k TEXT PRIMARY KEY, v INT) WITHOUT ROWID
-- CASE
INSERT INTO wpk VALUES('b',2),('a',1),('c',3)
-- CASE
SELECT k, v FROM wpk WHERE k = 'b'
-- CASE
SELECT k, v FROM wpk ORDER BY k DESC
-- CASE
SELECT * FROM wpk WHERE k = 'a' ORDER BY v
