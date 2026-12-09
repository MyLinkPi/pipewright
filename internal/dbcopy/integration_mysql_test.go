// integration_mysql_test.go:真实 MySQL 复制/同步回环(整库 → 改名复制 → 同步刷新 →
// 部分表复制)。仅在 PIPEWRIGHT_TEST_MYSQL_DSN 指向可建库的测试实例时运行
// (沿用 storetest 跨方言门控惯例);测试自建自清临时库,不触碰既有数据。
package dbcopy

import (
	"context"
	"database/sql"
	"net"
	"os"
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
	dsn := os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("PIPEWRIGHT_TEST_MYSQL_DSN 未设置,跳过真实 MySQL 回环")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("解析 DSN: %v", err)
	}
	host, portStr, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		t.Fatalf("DSN 地址: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	// 直连(建库/造数/核对/清理用;不经平台)。
	cfg.MultiStatements = true
	cfg.DBName = ""
	raw, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := raw.Ping(); err != nil {
		t.Fatalf("ping: %v", err)
	}

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	srcDB, dstDB, partDB := "pwcopy_src_"+suffix, "pwcopy_dst_"+suffix, "pwcopy_part_"+suffix
	t.Cleanup(func() {
		for _, db := range []string{srcDB, dstDB, partDB} {
			_, _ = raw.Exec("DROP DATABASE IF EXISTS `" + db + "`")
		}
	})

	mustExec := func(query string, args ...any) {
		t.Helper()
		if _, err := raw.Exec(query, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	mustExec("CREATE DATABASE `" + srcDB + "` CHARACTER SET utf8mb4")
	mustExec("CREATE TABLE `" + srcDB + "`.`parent` (id INT PRIMARY KEY, name VARCHAR(64))")
	mustExec("CREATE TABLE `" + srcDB + "`.`child` (id INT PRIMARY KEY, pid INT, payload BLOB, CONSTRAINT fk_p FOREIGN KEY (pid) REFERENCES `" + srcDB + "`.`parent`(id))")
	mustExec("CREATE VIEW `" + srcDB + "`.`v_parent` AS SELECT id, name FROM `" + srcDB + "`.`parent`")
	mustExec("INSERT INTO `" + srcDB + "`.`parent` VALUES (1,'a'),(2,'b')")
	mustExec("INSERT INTO `" + srcDB + "`.`child` VALUES (10,1,X'DEADBEEF')")

	// 平台侧:登记实例(同实例复制)并解锁写模式。
	store := storetest.OpenDB(t)
	t.Cleanup(func() { _ = store.Close() })
	var key [32]byte
	for i := range key {
		key[i] = byte(i + 7)
	}
	dba := dbadmin.New(store, vault.New(store, &key))
	inst, err := dba.Create(context.Background(), dbadmin.CreateInput{
		Name: "回环测试", Engine: dbadmin.EngineMySQL, Host: host, Port: port,
		Username: cfg.User, Password: cfg.Passwd,
	})
	if err != nil {
		t.Fatalf("登记实例: %v", err)
	}
	if _, err := dba.SetReadOnly(context.Background(), inst.ID, false); err != nil {
		t.Fatalf("解锁: %v", err)
	}
	svc := New(store, dba, Options{Logf: func(string, ...any) {}})

	waitDone := func(id string) *Job {
		t.Helper()
		deadline := time.Now().Add(120 * time.Second)
		for time.Now().Before(deadline) {
			j, err := svc.Get(context.Background(), id)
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
	count := func(db, table string) int {
		t.Helper()
		var n int
		if err := raw.QueryRow("SELECT COUNT(*) FROM `" + db + "`.`" + table + "`").Scan(&n); err != nil {
			t.Fatalf("count %s.%s: %v", db, table, err)
		}
		return n
	}
	exists := func(db, table string) bool {
		t.Helper()
		var n int
		if err := raw.QueryRow(
			`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?`, db, table).Scan(&n); err != nil {
			t.Fatalf("exists: %v", err)
		}
		return n > 0
	}

	// ── 整库复制(同实例改名)──────────────────────────────────────────────────
	job, err := svc.Create(context.Background(), CreateInput{
		SourceInstanceID: inst.ID, SourceDatabase: srcDB,
		TargetInstanceID: inst.ID, TargetDatabase: dstDB,
	})
	if err != nil {
		t.Fatalf("创建复制: %v", err)
	}
	waitDone(job.ID)
	if count(dstDB, "parent") != 2 || count(dstDB, "child") != 1 {
		t.Fatalf("目标行数不符: parent=%d child=%d", count(dstDB, "parent"), count(dstDB, "child"))
	}
	if count(dstDB, "v_parent") != 2 {
		t.Fatal("视图未复制")
	}
	var payload []byte
	if err := raw.QueryRow("SELECT payload FROM `" + dstDB + "`.`child` WHERE id = 10").Scan(&payload); err != nil {
		t.Fatalf("二进制列: %v", err)
	}
	if string(payload) != "\xde\xad\xbe\xef" {
		t.Fatalf("二进制往返不符: %x", payload)
	}

	// ── 同步:源库新增行 + 目标库私建表 → 刷新后行随源、私建表被清 ─────────────
	mustExec("INSERT INTO `" + srcDB + "`.`parent` VALUES (3,'c')")
	mustExec("CREATE TABLE `" + dstDB + "`.`target_only` (id INT)")
	synced, err := svc.Sync(context.Background(), job.ID)
	if err != nil {
		t.Fatalf("同步: %v", err)
	}
	waitDone(synced.ID)
	if count(dstDB, "parent") != 3 {
		t.Fatalf("同步后 parent=%d, want 3", count(dstDB, "parent"))
	}
	if exists(dstDB, "target_only") {
		t.Fatal("同步未清掉目标库私建表")
	}

	// ── 部分表复制:仅 parent,child/视图不随迁 ────────────────────────────────
	part, err := svc.Create(context.Background(), CreateInput{
		SourceInstanceID: inst.ID, SourceDatabase: srcDB,
		TargetInstanceID: inst.ID, TargetDatabase: partDB, Tables: []string{"parent"},
	})
	if err != nil {
		t.Fatalf("部分表复制: %v", err)
	}
	waitDone(part.ID)
	if count(partDB, "parent") != 3 {
		t.Fatalf("部分表 parent=%d, want 3", count(partDB, "parent"))
	}
	if exists(partDB, "child") || exists(partDB, "v_parent") {
		t.Fatal("部分表复制不应携带未选表/视图")
	}
	// 外键子句已剔除:child 不存在时 parent 仍可写。
	mustExec("INSERT INTO `" + partDB + "`.`parent` VALUES (4,'d')")
}
