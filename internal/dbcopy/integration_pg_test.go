// integration_pg_test.go:真实 PostgreSQL 复制/同步回环(整库复制 → 同步刷新 →
// 部分表复制)。仅在 PIPEWRIGHT_TEST_PG_DSN 指向可建库的测试实例时运行。
//
// 目标实例:另设 PIPEWRIGHT_TEST_PG_DSN2(第二个实例)则全程跨实例复制;不设则
// 目标与源同实例(改名复制)。两种走的是同一段编排,只是目标实例 ID 不同。
// 测试自建自清临时库,不触碰既有数据;连接一律经 dbadmin 受控出口(与生产同路径)。
package dbcopy

import (
	"context"
	"database/sql"
	"os"
	"strconv"
	"strings"
	"testing"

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
	srcDB, dstDB, partDB := "pwcopy_src_"+suffix, "pwcopy_dst_"+suffix, "pwcopy_part_"+suffix

	// 连接池须先关:DROP DATABASE 要求无活动连接。
	var pools []*sql.DB
	closePools := func() {
		for _, p := range pools {
			_ = p.Close()
		}
		pools = nil
	}
	t.Cleanup(func() {
		closePools()
		_ = store.Close()
		_ = dba.DropDatabase(ctx, srcInst.ID, srcDB)
		for _, name := range []string{dstDB, partDB} {
			_ = dba.DropDatabase(ctx, tgtInst.ID, name)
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
		if done := waitJob(t, svc, job.ID); done.Status != "completed" {
			t.Fatalf("%s失败: %s", what, done.Error)
		}
	}

	// 上次中断的残留先清掉(复制要求目标库不存在),再建源库造数。
	for _, name := range []string{dstDB, partDB} {
		_ = dba.DropDatabase(ctx, tgtInst.ID, name)
	}
	if err := dba.CreateDatabase(ctx, srcInst.ID, srcDB); err != nil {
		t.Fatalf("建源库: %v", err)
	}
	src := connect(srcInst.ID, srcDB)
	exec(src, `CREATE TABLE parent (id serial PRIMARY KEY, name text NOT NULL, meta jsonb, created timestamptz DEFAULT now(), payload bytea)`)
	exec(src, `INSERT INTO parent (name, meta, payload) VALUES ('a', '{"k": [1, 2], "v": null}'::jsonb, '\xdeadbeef'), ('引号''与\反斜杠', NULL, NULL)`)
	exec(src, `CREATE TABLE child (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, pid int REFERENCES parent(id), note text)`)
	exec(src, `INSERT INTO child (pid, note) OVERRIDING SYSTEM VALUE VALUES (1, 'x'), (2, 'y')`)
	exec(src, `CREATE VIEW v_parent AS SELECT id, name FROM parent`)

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
