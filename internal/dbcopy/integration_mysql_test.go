// integration_mysql_test.go:真实 MySQL 上的复制/同步流程回环——走完整领域链路(登记
// 实例 → svc.Create/Sync → 后台 dump/回放 → 轮询终态):同实例改名复制、同步刷新、
// 覆盖复制、部分表复制;另设 PIPEWRIGHT_TEST_MYSQL_DSN2 时再验跨实例复制与同步
// (两实例默认时区不同才有意义:TIMESTAMP 瞬时不漂移)。测试自建自清临时库,不触碰
// 既有数据:
//
//	PIPEWRIGHT_TEST_MYSQL_DSN   源实例(须有建库权限;DSN 带密码——平台不允许登记空密码实例)
//	PIPEWRIGHT_TEST_MYSQL_DSN2  可选:另一实例,作为跨实例复制的目标
package dbcopy

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"

	"github.com/huangchengsir/pipewright/internal/dbadmin"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/vault"
)

func TestMySQLCopySyncRoundtrip(t *testing.T) {
	dsn, dsn2 := os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN"), os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN2")
	if dsn == "" {
		t.Skip("PIPEWRIGHT_TEST_MYSQL_DSN 未设置,跳过真实 MySQL 回环")
	}
	ctx := context.Background()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	srcDB, dstDB, overDB, partDB, xDB := "pwcopy_src_"+suffix, "pwcopy_dst_"+suffix, "pwcopy_over_"+suffix,
		"pwcopy_part_"+suffix, "pwcopy_x_"+suffix

	// 直连(建库/造数/核对/清理用;不经平台)。
	connect := func(dsnX string) *sql.DB {
		cfg, err := mysql.ParseDSN(dsnX)
		if err != nil {
			t.Fatalf("解析 DSN: %v", err)
		}
		cfg.MultiStatements, cfg.DBName = true, ""
		db, err := sql.Open("mysql", cfg.FormatDSN())
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if err := db.Ping(); err != nil {
			t.Fatalf("ping: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	raw := connect(dsn)
	execOn := func(db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	mustExec := func(query string, args ...any) { execOn(raw, query, args...) }

	// 平台侧:登记实例并解锁写模式。
	store := storetest.OpenDB(t)
	t.Cleanup(func() { _ = store.Close() })
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 7)
	}
	dba := dbadmin.New(store, vault.New(store, &key))
	register := func(dsnX string) *dbadmin.Instance {
		cfg, err := mysql.ParseDSN(dsnX)
		if err != nil {
			t.Fatalf("解析 DSN: %v", err)
		}
		host, portStr, err := net.SplitHostPort(cfg.Addr)
		if err != nil {
			t.Fatalf("DSN 地址: %v", err)
		}
		port, _ := strconv.Atoi(portStr)
		inst, err := dba.Create(ctx, dbadmin.CreateInput{
			Name: "回环测试 " + portStr, Engine: dbadmin.EngineMySQL, Host: host, Port: port,
			Username: cfg.User, Password: cfg.Passwd,
		})
		if err != nil {
			t.Fatalf("登记实例: %v", err)
		}
		if _, err := dba.SetReadOnly(ctx, inst.ID, false); err != nil {
			t.Fatalf("解锁: %v", err)
		}
		return inst
	}
	inst := register(dsn)
	svc := New(store, dba, Options{Logf: func(string, ...any) {}})

	// waitDone 轮询到终态;失败即带上任务错误信息终止。
	waitDone := func(id string) *Job {
		t.Helper()
		deadline := time.Now().Add(120 * time.Second)
		for time.Now().Before(deadline) {
			j, err := svc.Get(ctx, id)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			if j.Status != "running" {
				if j.Status != "completed" {
					t.Fatalf("任务失败: %s", j.Error)
				}
				return j
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatalf("任务 %s 超时", id)
		return nil
	}
	count := func(db *sql.DB, database, table string) int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM `"+database+"`.`"+table+"`").Scan(&n); err != nil {
			t.Fatalf("count %s.%s: %v", database, table, err)
		}
		return n
	}
	exists := func(db *sql.DB, database, table string) bool {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?`, database, table).Scan(&n); err != nil {
			t.Fatalf("exists: %v", err)
		}
		return n > 0
	}
	// timestamps 取 parent 表的 (id, UNIX_TIMESTAMP(created_at)):UNIX_TIMESTAMP 与会话时区
	// 无关,是跨实例核对「同一时刻」的独立口径。
	timestamps := func(db *sql.DB, database string) string {
		t.Helper()
		rows, err := db.QueryContext(ctx,
			"SELECT id, UNIX_TIMESTAMP(created_at) FROM `"+database+"`.`parent` ORDER BY id")
		if err != nil {
			t.Fatalf("timestamps: %v", err)
		}
		var out []string
		for rows.Next() {
			var id int
			var ts int64
			if err := rows.Scan(&id, &ts); err != nil {
				t.Fatalf("timestamps: %v", err)
			}
			out = append(out, strconv.Itoa(id)+"@"+strconv.FormatInt(ts, 10))
		}
		_ = rows.Close()
		return strings.Join(out, ",")
	}
	collation := func(db *sql.DB, database string) string {
		t.Helper()
		var cs, coll string
		if err := db.QueryRowContext(ctx,
			`SELECT default_character_set_name, default_collation_name FROM information_schema.schemata WHERE schema_name = ?`, database).
			Scan(&cs, &coll); err != nil {
			t.Fatalf("collation: %v", err)
		}
		return cs + "/" + coll
	}
	checkCopy := func(label string, db *sql.DB, database string, withChildren bool) {
		t.Helper()
		want := 3
		if label == "首次复制" {
			want = 2
		} else if label == "跨实例同步" {
			want = 4 // 同步前源库又加了一行
		}
		if got := count(db, database, "parent"); got != want {
			t.Errorf("%s: parent=%d 行, want %d", label, got, want)
		}
		if got, want := timestamps(db, database), timestamps(raw, srcDB); got != want {
			t.Errorf("%s: TIMESTAMP 时刻不符(时区漂移)\n src=%s\n dst=%s", label, want, got)
		}
		if !withChildren {
			return
		}
		if got := count(db, database, "child"); got != 1 {
			t.Errorf("%s: child=%d 行, want 1", label, got)
		}
		if got := count(db, database, "v_parent"); got != want {
			t.Errorf("%s: 视图 v_parent=%d 行, want %d", label, got, want)
		}
		var payload []byte
		if err := db.QueryRowContext(ctx, "SELECT payload FROM `"+database+"`.`child` WHERE id = 10").Scan(&payload); err != nil {
			t.Fatalf("%s: 二进制列: %v", label, err)
		}
		if string(payload) != "\xde\xad\xbe\xef" {
			t.Errorf("%s: 二进制往返不符: %x", label, payload)
		}
	}

	// ── 源库造数:库级排序规则取服务器默认(与平台建库口径 utf8mb4_unicode_ci 不同,
	// 用来验证目标库继承源库的库级属性)。────────────────────────────────────────
	mustExec("CREATE DATABASE `" + srcDB + "` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci")
	mustExec("CREATE TABLE `" + srcDB + "`.`parent` (id INT PRIMARY KEY, name VARCHAR(64), created_at TIMESTAMP NOT NULL)")
	mustExec("CREATE TABLE `" + srcDB + "`.`child` (id INT PRIMARY KEY, pid INT, payload BLOB, CONSTRAINT fk_p FOREIGN KEY (pid) REFERENCES `" + srcDB + "`.`parent`(id))")
	mustExec("CREATE VIEW `" + srcDB + "`.`v_parent` AS SELECT id, name, created_at FROM `" + srcDB + "`.`parent`")
	mustExec("INSERT INTO `" + srcDB + "`.`parent` VALUES (1,'a','2026-01-02 03:04:05'), (2,'b','2038-01-18 15:14:07')")
	mustExec("INSERT INTO `" + srcDB + "`.`child` VALUES (10,1,X'DEADBEEF')")
	t.Cleanup(func() {
		for _, db := range []string{srcDB, dstDB, overDB, partDB} {
			_, _ = raw.Exec("DROP DATABASE IF EXISTS `" + db + "`")
		}
	})

	// ── 同实例改名复制 ─────────────────────────────────────────────────────────
	job, err := svc.Create(ctx, CreateInput{
		SourceInstanceID: inst.ID, SourceDatabase: srcDB, TargetInstanceID: inst.ID, TargetDatabase: dstDB,
	})
	if err != nil {
		t.Fatalf("创建复制: %v", err)
	}
	waitDone(job.ID)
	checkCopy("首次复制", raw, dstDB, true)
	if got, want := collation(raw, dstDB), collation(raw, srcDB); got != want {
		t.Errorf("目标库未继承源库的库级字符集/排序规则: dst=%s src=%s", got, want)
	}

	// ── 同步:源库新增行 + 目标库私建表 → 刷新后行随源、私建表被清 ─────────────
	mustExec("INSERT INTO `" + srcDB + "`.`parent` VALUES (3,'c',NOW())")
	mustExec("CREATE TABLE `" + dstDB + "`.`target_only` (id INT)")
	synced, err := svc.Sync(ctx, job.ID)
	if err != nil {
		t.Fatalf("同步: %v", err)
	}
	waitDone(synced.ID)
	checkCopy("同步", raw, dstDB, true)
	if exists(raw, dstDB, "target_only") {
		t.Error("同步未清掉目标库私建表")
	}

	// ── 覆盖复制:目标库已存在 → 拒绝;确认覆盖 → 清空重建 ────────────────────
	mustExec("CREATE DATABASE `" + overDB + "`")
	mustExec("CREATE TABLE `" + overDB + "`.`junk` (id INT)")
	if _, err := svc.Create(ctx, CreateInput{
		SourceInstanceID: inst.ID, SourceDatabase: srcDB, TargetInstanceID: inst.ID, TargetDatabase: overDB,
	}); !errors.Is(err, ErrTargetExists) {
		t.Fatalf("目标库已存在且未确认覆盖: err = %v, want ErrTargetExists", err)
	}
	if !exists(raw, overDB, "junk") {
		t.Fatal("被拒绝的复制不应动目标库")
	}
	over, err := svc.Create(ctx, CreateInput{
		SourceInstanceID: inst.ID, SourceDatabase: srcDB, TargetInstanceID: inst.ID, TargetDatabase: overDB,
		Overwrite: true,
	})
	if err != nil {
		t.Fatalf("覆盖复制: %v", err)
	}
	waitDone(over.ID)
	checkCopy("覆盖复制", raw, overDB, true)
	if exists(raw, overDB, "junk") {
		t.Error("覆盖复制未清掉目标库原有对象")
	}
	if got, want := collation(raw, overDB), collation(raw, srcDB); got != want {
		t.Errorf("覆盖复制后目标库字符集/排序规则 dst=%s src=%s(既有库保持原样,不应被改坏)", got, want)
	}

	// ── 部分表复制:仅 parent,child/视图不随迁 ────────────────────────────────
	part, err := svc.Create(ctx, CreateInput{
		SourceInstanceID: inst.ID, SourceDatabase: srcDB, TargetInstanceID: inst.ID, TargetDatabase: partDB,
		Tables: []string{"parent"},
	})
	if err != nil {
		t.Fatalf("部分表复制: %v", err)
	}
	waitDone(part.ID)
	checkCopy("部分表", raw, partDB, false)
	if exists(raw, partDB, "child") || exists(raw, partDB, "v_parent") {
		t.Error("部分表复制不应携带未选表/视图")
	}

	// ── 跨实例(另一实例的默认会话时区与源不同)──────────────────────────────────
	if dsn2 == "" {
		return
	}
	raw2 := connect(dsn2)
	inst2 := register(dsn2)
	t.Cleanup(func() { _, _ = raw2.Exec("DROP DATABASE IF EXISTS `" + xDB + "`") })
	xcopy, err := svc.Create(ctx, CreateInput{
		SourceInstanceID: inst.ID, SourceDatabase: srcDB, TargetInstanceID: inst2.ID, TargetDatabase: xDB,
	})
	if err != nil {
		t.Fatalf("跨实例复制: %v", err)
	}
	waitDone(xcopy.ID)
	checkCopy("跨实例复制", raw2, xDB, true)
	if got, want := collation(raw2, xDB), collation(raw, srcDB); got != want {
		t.Errorf("跨实例: 目标库字符集/排序规则 dst=%s src=%s", got, want)
	}
	mustExec("INSERT INTO `" + srcDB + "`.`parent` VALUES (4,'d','2026-06-01 00:00:00')")
	xsync, err := svc.Sync(ctx, xcopy.ID)
	if err != nil {
		t.Fatalf("跨实例同步: %v", err)
	}
	waitDone(xsync.ID)
	checkCopy("跨实例同步", raw2, xDB, true)

	// 复制记录共 4 条(同实例复制/覆盖/部分表 + 跨实例;同步重跑同一记录不另立行),
	// 且全部落在终态。
	jobs, err := svc.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var statuses []string
	for _, j := range jobs {
		statuses = append(statuses, j.SourceDatabase+"→"+j.TargetDatabase+":"+j.Status)
	}
	sort.Strings(statuses)
	if len(jobs) != 4 {
		t.Errorf("复制记录共 %d 条, want 4", len(jobs))
	}
	for _, s := range statuses {
		if !strings.HasSuffix(s, ":completed") {
			t.Errorf("记录未落终态 completed: %s", s)
		}
	}
}
