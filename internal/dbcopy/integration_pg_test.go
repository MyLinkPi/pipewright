// integration_pg_test.go:真实 PostgreSQL 复制/同步回环(整库复制 → 同步刷新 →
// 覆盖复制 → 部分表复制)。仅在 PIPEWRIGHT_TEST_PG_DSN 指向可建库的测试实例时运行。
//
// 目标实例:另设 PIPEWRIGHT_TEST_PG_DSN2(第二个实例)则全程跨实例复制;不设则
// 目标与源同实例(改名复制)。两种走的是同一段编排,只是目标实例 ID 不同。
// 测试自建自清临时库,不触碰既有数据;连接一律经 dbadmin 受控出口(与生产同路径)。
//
// 用例里的取值核对(日期/区间/浮点/时间戳)与大表复制只有在「源实例配了非默认设置」
// 时才验得出问题:datestyle 非 ISO、intervalstyle 非 postgres、statement_timeout 很短
// (dump 会话不固定这些设置时,跨实例复制会把值读错、大表 dump 会被取消)。
package dbcopy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/huangchengsir/pipewright/internal/dbadmin"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/vault"
)

// pgTestInstance 登记一个指向 DSN 的 PostgreSQL 实例并解锁写模式。
func pgTestInstance(t *testing.T, dba dbadmin.Service, dsn string) *dbadmin.Instance {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("解析 DSN: %v", err)
	}
	inst, err := dba.Create(context.Background(), dbadmin.CreateInput{
		Name: "PG 回环 " + strconv.Itoa(int(cfg.Port)), Engine: dbadmin.EnginePostgres,
		Host: cfg.Host, Port: int(cfg.Port), Username: cfg.User, Password: cfg.Password,
	})
	if err != nil {
		t.Fatalf("登记实例: %v", err)
	}
	if _, err := dba.SetReadOnly(context.Background(), inst.ID, false); err != nil {
		t.Fatalf("解锁: %v", err)
	}
	return inst
}

func TestPostgresCopySyncRoundtrip(t *testing.T) {
	dsn := os.Getenv("PIPEWRIGHT_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("PIPEWRIGHT_TEST_PG_DSN 未设置,跳过真实 PostgreSQL 回环")
	}
	ctx := context.Background()

	store := storetest.OpenDB(t)
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 7)
	}
	dba := dbadmin.New(store, vault.New(store, &key))
	srcInst := pgTestInstance(t, dba, dsn)
	tgtInst := srcInst // 默认同实例改名复制
	if dsn2 := os.Getenv("PIPEWRIGHT_TEST_PG_DSN2"); dsn2 != "" {
		tgtInst = pgTestInstance(t, dba, dsn2)
	}
	svc := New(store, dba, Options{Logf: func(string, ...any) {}})

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	srcDB, dstDB, partDB, overDB := "pwcopy_src_"+suffix, "pwcopy_dst_"+suffix, "pwcopy_part_"+suffix, "pwcopy_over_"+suffix

	// 连接池须先关:DROP DATABASE 要求无活动连接。
	var pools []*sql.DB
	closePools := func() {
		for _, p := range pools {
			_ = p.Close()
		}
		pools = nil
	}
	// dropDatabase 经备份会话删库:该会话不继承实例的语句超时(实例配了很短的
	// statement_timeout 时,普通管理连接删一个上百 MB 的库会被取消,清理静默失败,
	// 临时库越积越多)。
	dropDatabase := func(instanceID, name string) {
		conn, err := dba.ConnectBackup(ctx, instanceID, "postgres")
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.ExecContext(ctx, `DROP DATABASE IF EXISTS "`+name+`"`)
	}
	t.Cleanup(func() {
		closePools()
		_ = store.Close()
		dropDatabase(srcInst.ID, srcDB)
		for _, name := range []string{dstDB, partDB, overDB} {
			dropDatabase(tgtInst.ID, name)
		}
	})
	connect := func(instanceID, database string) *sql.DB {
		t.Helper()
		db, err := dba.ConnectBackup(ctx, instanceID, database)
		if err != nil {
			t.Fatalf("连接 %s: %v", database, err)
		}
		pools = append(pools, db)
		return db
	}
	exec := func(db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	scalar := func(db *sql.DB, query string, args ...any) string {
		t.Helper()
		var v string
		if err := db.QueryRowContext(ctx, query, args...).Scan(&v); err != nil {
			t.Fatalf("query: %v\n%s", err, query)
		}
		return v
	}
	count := func(db *sql.DB, table string) string {
		t.Helper()
		return scalar(db, `SELECT count(*)::text FROM `+table)
	}
	exists := func(db *sql.DB, rel string) bool {
		t.Helper()
		return scalar(db, `SELECT (to_regclass($1) IS NOT NULL)::text`, rel) == "true"
	}
	run := func(job *Job, what string) {
		t.Helper()
		// 真实库上的 dump/回放走真网络(含 40 万行大表),时限放宽。
		if done := waitJobTimeout(t, svc, job.ID, 180*time.Second); done.Status != "completed" {
			t.Fatalf("%s失败: %s", what, done.Error)
		}
	}

	// dbAttrs 报告库级属性:编码 | LC_COLLATE | LC_CTYPE | 区域设置提供方 | 区域设置
	// (提供方与区域设置经 to_jsonb 读取,新旧版本通吃)。
	dbAttrs := func(db *sql.DB, name string) string {
		t.Helper()
		return scalar(db, `SELECT pg_encoding_to_char(d.encoding) || '|' || d.datcollate || '|' || d.datctype || '|' ||
			coalesce(to_jsonb(d) ->> 'datlocprovider', 'c') || '|' ||
			coalesce(to_jsonb(d) ->> 'daticulocale', to_jsonb(d) ->> 'datlocale', '')
			FROM pg_database d WHERE d.datname = $1`, name)
	}

	// 上次中断的残留先清掉(复制要求目标库不存在),再建源库造数。
	dropDatabase(srcInst.ID, srcDB)
	for _, name := range []string{dstDB, partDB, overDB} {
		dropDatabase(tgtInst.ID, name)
	}
	// 源库带非默认的库级属性(ICU 区域设置;实例不支持 ICU 时退到普通建库):复制件须继承。
	maint := connect(srcInst.ID, "postgres")
	srcCreated := false
	if scalar(maint, `SELECT (count(*) > 0)::text FROM pg_collation WHERE collprovider = 'i'`) == "true" {
		if _, err := maint.ExecContext(ctx, fmt.Sprintf(
			`CREATE DATABASE "%s" TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER icu ICU_LOCALE 'en-US' LC_COLLATE 'C' LC_CTYPE 'C'`, srcDB)); err == nil {
			srcCreated = true
		}
	}
	if !srcCreated {
		if err := dba.CreateDatabase(ctx, srcInst.ID, srcDB); err != nil {
			t.Fatalf("建源库: %v", err)
		}
	}
	src := connect(srcInst.ID, srcDB)
	exec(src, `CREATE TABLE parent (id serial PRIMARY KEY, name text NOT NULL, meta jsonb, created timestamptz DEFAULT now(), payload bytea)`)
	exec(src, `INSERT INTO parent (name, meta, payload) VALUES ('a', '{"k": [1, 2], "v": null}'::jsonb, '\xdeadbeef'), ('引号''与\反斜杠', NULL, NULL)`)
	exec(src, `CREATE TABLE child (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, pid int REFERENCES parent(id), note text)`)
	exec(src, `INSERT INTO child (pid, note) OVERRIDING SYSTEM VALUE VALUES (1, 'x'), (2, 'y')`)
	exec(src, `CREATE VIEW v_parent AS SELECT id, name FROM parent`)
	// 取值形态随会话设置而变的类型、生成列、视图套视图、大表(验语句超时不会被继承)。
	exec(src, `CREATE TABLE t_vals (id int PRIMARY KEY, d date, iv interval, dbl double precision, n numeric, ts timestamp, ts6 timestamp(6), f real)`)
	exec(src, `INSERT INTO t_vals VALUES
		(1, '2026-01-02', '1 day 02:03:04.000005', 0.1, '-12345678901234.5678901234', '2026-01-02 03:04:05', '1000-01-01 00:00:00.123456', 1.5),
		(2, '1990-05-06', '-178000000 years', 1.7976931348623157e308, 'NaN'::numeric, 'infinity'::timestamp, NULL, 'Infinity'::real)`)
	exec(src, `CREATE TABLE t_gen (id int PRIMARY KEY, a int, s int GENERATED ALWAYS AS (a * 2) STORED)`)
	exec(src, `INSERT INTO t_gen VALUES (1, 21, DEFAULT), (2, -1, DEFAULT)`)
	exec(src, `CREATE TABLE z_base (id int PRIMARY KEY, v int)`)
	exec(src, `INSERT INTO z_base VALUES (1, 1), (2, 2)`)
	exec(src, `CREATE VIEW a_top AS SELECT v * 10 AS v10 FROM z_base`) // 依赖字典序靠后的 z_base
	exec(src, `CREATE VIEW m_mid AS SELECT v10 FROM a_top`)
	exec(src, `CREATE TABLE t_big AS SELECT g AS id, repeat('x', 200) AS pad FROM generate_series(1, 800000) g`)

	// ── 整库复制 ──────────────────────────────────────────────────────────────
	job, err := svc.Create(ctx, CreateInput{
		SourceInstanceID: srcInst.ID, SourceDatabase: srcDB,
		TargetInstanceID: tgtInst.ID, TargetDatabase: dstDB,
	})
	if err != nil {
		t.Fatalf("创建复制: %v", err)
	}
	run(job, "整库复制")
	dst := connect(tgtInst.ID, dstDB)
	if got := count(dst, "parent"); got != "2" {
		t.Fatalf("目标 parent 行数 = %s, want 2", got)
	}
	if got := count(dst, "child"); got != "2" {
		t.Fatalf("目标 child 行数 = %s, want 2", got)
	}
	if got := count(dst, "v_parent"); got != "2" {
		t.Fatalf("视图未复制: %s 行", got)
	}
	if got := scalar(dst, `SELECT meta::text FROM parent WHERE id = 1`); got != `{"k": [1, 2], "v": null}` {
		t.Fatalf("jsonb 往返不符: %s", got)
	}
	if got := scalar(dst, `SELECT encode(payload, 'hex') FROM parent WHERE id = 1`); got != "deadbeef" {
		t.Fatalf("bytea 往返不符: %s", got)
	}
	if got := scalar(dst, `SELECT name FROM parent WHERE id = 2`); got != "引号'与\\反斜杠" {
		t.Fatalf("文本往返不符: %q", got)
	}
	if scalar(dst, `SELECT (created IS NOT NULL)::text FROM parent WHERE id = 1`) != "true" {
		t.Fatal("时间戳默认值列往返后为 NULL")
	}
	// 库级属性随建库继承。
	if got, want := dbAttrs(dst, dstDB), dbAttrs(maint, srcDB); got != want {
		t.Errorf("目标库未继承源库的库级属性:\n dst=%s\n src=%s", got, want)
	}
	// 日期/区间/浮点/数值/时间戳逐项一致(两端会话都已固定 ISO,与实例默认风格无关)。
	const pickVals = `SELECT string_agg(row(t.*)::text, '|' ORDER BY id) FROM t_vals t`
	if got, want := scalar(dst, pickVals), scalar(src, pickVals); got != want {
		t.Errorf("取值形态敏感的列往返不符:\n src=%s\n dst=%s", want, got)
	}
	if got := scalar(dst, `SELECT s::text FROM t_gen WHERE id = 1`); got != "42" {
		t.Errorf("生成列派生值 = %s, want 42", got)
	}
	if got := scalar(dst, `SELECT string_agg(v10::text, ',' ORDER BY v10) FROM m_mid`); got != "10,20" {
		t.Errorf("视图套视图(依赖序)m_mid = %s, want 10,20", got)
	}
	if got := count(dst, "t_big"); got != "800000" {
		t.Errorf("大表 t_big = %s 行, want 800000(dump 被语句超时取消?)", got)
	}
	// 序列接续:serial 与 GENERATED ALWAYS 自增列的新行取号须接在复制数据之后。
	if got := scalar(dst, `INSERT INTO parent (name) VALUES ('new') RETURNING id::text`); got != "3" {
		t.Fatalf("serial 取号 = %s, want 3", got)
	}
	if got := scalar(dst, `INSERT INTO child (pid, note) VALUES (NULL, 'z') RETURNING id::text`); got != "3" {
		t.Fatalf("identity 取号 = %s, want 3", got)
	}
	// 外键仍在。
	if _, err := dst.ExecContext(ctx, `INSERT INTO child (pid, note) OVERRIDING SYSTEM VALUE VALUES (9999, 'nope')`); err == nil {
		t.Fatal("外键 child.pid → parent.id 丢失")
	}

	// ── 同步:源库改数据/加表,目标库被改过并私建对象 → 刷新后与源一致 ──────────
	exec(src, `INSERT INTO parent (name) VALUES ('synced')`) // 源 parent:1,2,3('synced')
	exec(src, `CREATE TABLE added_later (id serial PRIMARY KEY, v text)`)
	exec(dst, `CREATE TABLE target_only (id int)`)
	exec(dst, `UPDATE parent SET name = 'stale' WHERE id = 1`)
	synced, err := svc.Sync(ctx, job.ID)
	if err != nil {
		t.Fatalf("同步: %v", err)
	}
	run(synced, "同步")
	if got := count(dst, "parent"); got != "3" {
		t.Fatalf("同步后 parent = %s 行, want 3(按源库现状)", got)
	}
	if got := scalar(dst, `SELECT name FROM parent WHERE id = 1`); got != "a" {
		t.Fatalf("同步未按源库刷新: name = %q", got)
	}
	if got := count(dst, "child"); got != "2" {
		t.Fatalf("同步后 child = %s 行, want 2(目标库多出的行被清除)", got)
	}
	if exists(dst, "public.target_only") {
		t.Fatal("同步未清掉目标库私建表")
	}
	if !exists(dst, "public.added_later") {
		t.Fatal("同步未带上源库新增的表")
	}
	if got := count(dst, "v_parent"); got != "3" {
		t.Fatalf("同步后视图 v_parent = %s 行, want 3", got)
	}
	if got := scalar(dst, `INSERT INTO parent (name) VALUES ('post') RETURNING id::text`); got != "4" {
		t.Fatalf("同步后 serial 取号 = %s, want 4", got)
	}

	// ── 覆盖复制:目标库已存在 → 拒绝;确认覆盖 → 清空重建 ────────────────────
	if err := dba.CreateDatabase(ctx, tgtInst.ID, overDB); err != nil {
		t.Fatalf("建覆盖目标库: %v", err)
	}
	exec(connect(tgtInst.ID, overDB), `CREATE TABLE junk (id int)`)
	if _, err := svc.Create(ctx, CreateInput{
		SourceInstanceID: srcInst.ID, SourceDatabase: srcDB, TargetInstanceID: tgtInst.ID, TargetDatabase: overDB,
	}); !errors.Is(err, ErrTargetExists) {
		t.Fatalf("目标库已存在且未确认覆盖: err = %v, want ErrTargetExists", err)
	}
	over, err := svc.Create(ctx, CreateInput{
		SourceInstanceID: srcInst.ID, SourceDatabase: srcDB, TargetInstanceID: tgtInst.ID, TargetDatabase: overDB,
		Overwrite: true,
	})
	if err != nil {
		t.Fatalf("覆盖复制: %v", err)
	}
	run(over, "覆盖复制")
	odb := connect(tgtInst.ID, overDB)
	if exists(odb, "public.junk") {
		t.Error("覆盖复制未清掉目标库原有对象")
	}
	if got := count(odb, "parent"); got != "3" {
		t.Errorf("覆盖复制后 parent = %s 行, want 3", got)
	}

	// ── 部分表复制:仅 parent,child/视图/其余表不随迁 ──────────────────────────
	part, err := svc.Create(ctx, CreateInput{
		SourceInstanceID: srcInst.ID, SourceDatabase: srcDB,
		TargetInstanceID: tgtInst.ID, TargetDatabase: partDB, Tables: []string{"parent"},
	})
	if err != nil {
		t.Fatalf("部分表复制: %v", err)
	}
	run(part, "部分表复制")
	pdb := connect(tgtInst.ID, partDB)
	if got := count(pdb, "parent"); got != "3" {
		t.Fatalf("部分表 parent = %s 行, want 3", got)
	}
	if exists(pdb, "public.child") || exists(pdb, "public.v_parent") || exists(pdb, "public.added_later") {
		t.Fatal("部分表复制不应携带未选表/视图")
	}
	if got := scalar(pdb, `INSERT INTO parent (name) VALUES ('part') RETURNING id::text`); got != "4" {
		t.Fatalf("部分表复制后 serial 取号 = %s, want 4", got)
	}
}
