// integration_pg_fidelity_test.go:真实 PostgreSQL 上的协议子集 dump → 回放保真回环,
// 覆盖 integration_pg_test.go 没碰的形态:各类取值(数组/json/jsonb/区间/无穷时刻/
// NaN/大对象/特殊字符)、生成列、视图套视图、同实例两库(回放目标是另一个库)与跨实例
// (另一实例的默认时区不同)。会清空两端数据库的全部用户对象——只可指向一次性测试库:
//
//	PIPEWRIGHT_TEST_PG_SRC_DSN  源库(测试在其中造数)
//	PIPEWRIGHT_TEST_PG_DST_DSN  回放目标(与源同实例的不同库,或另一实例)
//	PIPEWRIGHT_TEST_PG_X_DSN    可选:第三端,验证跨实例(默认时区不同才有意义)
package dbbackup

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/huangchengsir/pipewright/internal/backup"
)

// pgFidelityDB 打开 simple_protocol 连接,并把影响文本形态的会话设置钉成 UTC/ISO:
// 摘要比对与两端服务器的默认时区/日期风格无关。
func pgFidelityDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("解析 DSN: %v", err)
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["TimeZone"] = "UTC"
	cfg.RuntimeParams["DateStyle"] = "ISO, MDY"
	cfg.RuntimeParams["IntervalStyle"] = "postgres"
	cfg.RuntimeParams["extra_float_digits"] = "3"
	db := sql.OpenDB(stdlib.GetConnector(*cfg))
	if err := db.Ping(); err != nil {
		t.Fatalf("连接 %s: %v", cfg.Host, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// pgDigest 报告关系的规范化摘要:行按内容哈希排序后聚合(与行序、会话时区无关)。
func pgDigest(t *testing.T, db *sql.DB, rel string) string {
	t.Helper()
	var n int
	var sum string
	if err := db.QueryRow(fmt.Sprintf(
		`SELECT count(*), coalesce(string_agg(md5(row(t.*)::text), ',' ORDER BY md5(row(t.*)::text)), '') FROM %s t`, rel)).
		Scan(&n, &sum); err != nil {
		t.Fatalf("digest %s: %v", rel, err)
	}
	return fmt.Sprintf("%d:%x", n, len(sum))
}

func TestPGDumpReplayFidelity(t *testing.T) {
	srcDSN, dstDSN, xDSN := os.Getenv("PIPEWRIGHT_TEST_PG_SRC_DSN"), os.Getenv("PIPEWRIGHT_TEST_PG_DST_DSN"), os.Getenv("PIPEWRIGHT_TEST_PG_X_DSN")
	if srcDSN == "" || dstDSN == "" {
		t.Skip("PIPEWRIGHT_TEST_PG_SRC_DSN / PIPEWRIGHT_TEST_PG_DST_DSN 未设置,跳过真实 PostgreSQL 保真回环")
	}
	ctx := context.Background()
	s, d := pgFidelityDB(t, srcDSN), pgFidelityDB(t, dstDSN)

	exec := func(db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	for _, db := range []*sql.DB{s, d} {
		exec(db, `DROP SCHEMA IF EXISTS s1 CASCADE`)
		exec(db, `DROP SCHEMA IF EXISTS public CASCADE`)
		exec(db, `CREATE SCHEMA public`)
	}

	big := strings.Repeat("it's \\ \"quoted\" 中文🚀\n", 90000) // ~4MB,进 TOAST
	for _, q := range []string{
		`CREATE SCHEMA s1`,
		`CREATE TABLE t_types (
		   id serial PRIMARY KEY,
		   c_small smallint, c_int integer, c_big bigint, c_num numeric(30,10), c_real real, c_dbl double precision,
		   c_bool boolean, c_char char(10), c_varchar varchar(255), c_text text, c_bytea bytea,
		   c_date date, c_time time, c_timetz timetz, c_ts timestamp, c_tstz timestamptz, c_ts6 timestamp(6),
		   c_iv interval, c_uid uuid, c_inet inet, c_cidr cidr, c_mac macaddr, c_bit bit(12), c_varbit varbit(64),
		   c_money money, c_xml xml, c_json json, c_jsonb jsonb, c_tsvector tsvector, c_range int4range,
		   c_arr text[], c_iarr integer[][], c_null_arr text[],
		   c_coll text COLLATE "en-x-icu")`, // 列级排序规则(与库默认不同)
		`CREATE TABLE t_gen (id int PRIMARY KEY, a int, b int, s int GENERATED ALWAYS AS (a + b) STORED, v text GENERATED ALWAYS AS (a::text || '-' || b::text) STORED)`,
		`CREATE TABLE t_parent (id int PRIMARY KEY, code text NOT NULL UNIQUE)`,
		`CREATE TABLE t_child (id serial PRIMARY KEY, parent_id int REFERENCES t_parent(id) ON DELETE CASCADE, amount numeric(10,2) NOT NULL DEFAULT 0 CHECK (amount >= 0))`,
		`CREATE TABLE s1.z_base (id int PRIMARY KEY, v int)`,
		`CREATE TABLE t_toast (id int PRIMARY KEY, txt text, data bytea)`,
	} {
		exec(s, q)
	}
	exec(s, `INSERT INTO t_types (c_small, c_int, c_big, c_num, c_real, c_dbl, c_bool, c_char, c_varchar, c_text, c_bytea,
			c_date, c_time, c_timetz, c_ts, c_tstz, c_ts6, c_iv, c_uid, c_inet, c_cidr, c_mac, c_bit, c_varbit,
			c_money, c_xml, c_json, c_jsonb, c_tsvector, c_range, c_arr, c_iarr, c_null_arr)
		VALUES (-32768, -2147483648, -9223372036854775808, -12345678901234.5678901234, 1.5, 0.1, true, 'abc', 'héllo 中文🚀',
			E'it''s \\ "quoted"\nline2\r', '\xdeadbeef00',
			'2026-01-02', '12:34:56.789', '12:34:56.789+05:30', '2026-01-02 03:04:05.123456', '2026-01-02 03:04:05.123456+08', '1000-01-01 00:00:00',
			'1 day 02:03:04.000005', '6f5c3b2a-1111-2222-3333-444455556666', '192.0.2.1/24', '2001:db8::/32', '08:00:2b:01:02:03', B'101000000001', B'1',
			'-1234.56', '<root a="1">中文</root>', '{"k": [1, 2, null], "s": "x\"y中文"}', '{"k": [1, 2, null], "s": "x\"y中文"}', 'a:1A quick:2B fox:3', '[10,20)',
			ARRAY['a', NULL, 'b,c', E'x"y'], ARRAY[[1,2],[3,NULL]], ARRAY['z',NULL])`)
	exec(s, `INSERT INTO t_types (c_small, c_int, c_big, c_num, c_real, c_dbl, c_bool, c_char, c_varchar, c_text, c_bytea,
			c_date, c_time, c_timetz, c_ts, c_tstz, c_ts6, c_iv, c_uid, c_inet, c_cidr, c_mac, c_bit, c_varbit,
			c_money, c_xml, c_json, c_jsonb, c_tsvector, c_range, c_arr, c_iarr)
		VALUES (32767, 2147483647, 9223372036854775807, 'NaN'::numeric, 'Infinity'::real, '-Infinity'::double precision, false, '', '', '', '\x',
			'5874897-12-31', '24:00:00', '24:00:00-08', 'infinity', '-infinity', '294276-12-31 23:59:59.999999',
			'178000000 years', '00000000-0000-0000-0000-000000000000', '0.0.0.0/0', '0.0.0.0/0', '00:00:00:00:00:00', B'000000000000', B''::varbit,
			'92233720368547758.07', '<a/>', '[]', '{"n": null}', '', 'empty', '{}', '{{}}')`)
	exec(s, `INSERT INTO t_types (c_int) VALUES (1), (2)`) // 默认值 NULL 的行
	exec(s, `UPDATE t_types SET c_coll = c_text || id::text WHERE id = 1`)
	exec(s, `INSERT INTO t_gen VALUES (1, 2, 3, DEFAULT, DEFAULT), (2, -1, NULL, DEFAULT, DEFAULT)`)
	exec(s, `INSERT INTO t_parent VALUES (1, 'alpha'), (2, 'beta'), (3, 'Gamma')`)
	exec(s, `INSERT INTO t_child (parent_id, amount) VALUES (1, 10.50), (3, 0)`)
	exec(s, `INSERT INTO s1.z_base VALUES (1, 21), (2, -1)`)
	exec(s, `INSERT INTO t_toast VALUES (1, $1, $2), (2, repeat('x', 100), '\x00ff')`, big, []byte(strings.Repeat("\x00\x01\xff", 700000)))
	// 视图:a_top 依赖字典序靠后的 z_base2;m_mid 依赖 a_top;s1.v_s1 与 z_base2 跨 schema。
	for _, q := range []string{
		`CREATE VIEW z_base2 AS SELECT id, v * 2 AS dbl FROM s1.z_base`,
		`CREATE VIEW a_top AS SELECT id, dbl FROM z_base2`,
		`CREATE VIEW m_mid AS SELECT a.id, p.code FROM a_top a JOIN t_parent p ON p.id = a.id`,
		`CREATE VIEW s1.v_s1 AS SELECT * FROM s1.z_base`,
	} {
		exec(s, q)
	}

	var buf strings.Builder
	if err := DumpPostgresDatabase(ctx, s, nil, &buf); err != nil {
		t.Fatalf("dump: %v", err)
	}
	whole := buf.String()

	replay := func(label, dsn, dumpText string) *sql.DB {
		t.Helper()
		db := pgFidelityDB(t, dsn)
		if err := ClearPostgresDatabase(ctx, db); err != nil {
			t.Fatalf("%s: 清库: %v", label, err)
		}
		if err := backup.ReplayChunkedSQL(db, strings.NewReader(dumpText)); err != nil {
			t.Fatalf("%s: 回放失败: %v", label, err)
		}
		return db
	}
	rels := []string{"t_types", "t_gen", "t_parent", "t_child", "s1.z_base", "t_toast", "a_top", "z_base2", "m_mid", "s1.v_s1"}
	check := func(label string, db *sql.DB) {
		t.Helper()
		for _, rel := range rels {
			if got, want := pgDigest(t, db, rel), pgDigest(t, s, rel); got != want {
				t.Errorf("%s: %s 摘要不符\n src=%s\n dst=%s", label, rel, want, got)
			}
		}
	}
	dst := replay("同实例两库", dstDSN, whole)
	check("同实例两库", dst)
	// 生成列在目标库仍随基列派生。
	exec(dst, `UPDATE t_gen SET a = 10 WHERE id = 1`)
	var gen string
	if err := dst.QueryRow(`SELECT s || '/' || v FROM t_gen WHERE id = 1`).Scan(&gen); err != nil {
		t.Fatalf("生成列取值: %v", err)
	}
	if gen != "13/10-3" {
		t.Errorf("生成列派生值 = %q, want 13/10-3", gen)
	}
	exec(dst, `UPDATE t_gen SET a = 2 WHERE id = 1`)
	// CHECK 约束随表定义带走:复制件拒绝源库同样拒绝的行。
	if _, err := dst.Exec(`INSERT INTO t_child (parent_id, amount) VALUES (1, -1)`); err == nil {
		t.Error("CHECK 约束丢失: 负数金额在复制件里插入成功")
		exec(dst, `DELETE FROM t_child WHERE amount < 0`)
	}
	// 列级排序规则随建表语句输出(否则列落到库默认排序规则,文本比较语义改变)。
	const pickColl = `SELECT co.collname FROM pg_attribute a JOIN pg_collation co ON co.oid = a.attcollation
		WHERE a.attrelid = 'public.t_types'::regclass AND a.attname = 'c_coll'`
	var wantColl, gotColl string
	if err := s.QueryRow(pickColl).Scan(&wantColl); err != nil {
		t.Fatalf("取源库列排序规则: %v", err)
	}
	if err := dst.QueryRow(pickColl).Scan(&gotColl); err != nil {
		t.Fatalf("取目标库列排序规则: %v(列丢失?)", err)
	}
	if gotColl != wantColl || wantColl != "en-x-icu" {
		t.Errorf("列级排序规则: dst=%q src=%q, want en-x-icu", gotColl, wantColl)
	}

	if xDSN != "" {
		x := replay("跨实例", xDSN, whole)
		check("跨实例", x)
	}
}
