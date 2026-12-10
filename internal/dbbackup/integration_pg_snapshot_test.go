// integration_pg_snapshot_test.go:真实 PostgreSQL 上 dump 的一致性快照回归。与
// integration_pg_fidelity_test.go 同一组 env(会清空两端数据库的用户对象,只可指向一次性
// 测试库):
//
//	PIPEWRIGHT_TEST_PG_SRC_DSN  源库(测试在其中造数)
//	PIPEWRIGHT_TEST_PG_DST_DSN  回放目标
package dbbackup

import (
	"context"
	"database/sql"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/backup"
)

// pauseWriter 首次写出含 marker 的数据块之前暂停 dump(关 reached 通知,等 resume)。
type pauseWriter struct {
	w       io.Writer
	marker  string
	reached chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (p *pauseWriter) Write(b []byte) (int, error) {
	if strings.Contains(string(b), p.marker) {
		p.once.Do(func() {
			close(p.reached)
			<-p.resume
		})
	}
	return p.w.Write(b)
}

// TestPGDumpConsistentSnapshot:dump 进行中源库被并发修改(父行与子行在同一事务里一起
// 删除),dump 须取同一时间点的快照——逐语句各自 autocommit 会拷出「子表有、父表无」的
// 孤儿。
func TestPGDumpConsistentSnapshot(t *testing.T) {
	srcDSN, dstDSN := os.Getenv("PIPEWRIGHT_TEST_PG_SRC_DSN"), os.Getenv("PIPEWRIGHT_TEST_PG_DST_DSN")
	if srcDSN == "" || dstDSN == "" {
		t.Skip("PIPEWRIGHT_TEST_PG_SRC_DSN / PIPEWRIGHT_TEST_PG_DST_DSN 未设置,跳过真实 PostgreSQL 回环")
	}
	ctx := context.Background()
	s, d := pgFidelityDB(t, srcDSN), pgFidelityDB(t, dstDSN)
	exec := func(db *sql.DB, query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	for _, db := range []*sql.DB{s, d} {
		exec(db, `DROP SCHEMA IF EXISTS snap CASCADE`)
	}
	exec(s, `CREATE SCHEMA snap`)
	// 字典序 c 在 p 之前:dump 先读完子表 c,再轮到父表 p。
	exec(s, `CREATE TABLE snap.p (id int PRIMARY KEY)`)
	exec(s, `CREATE TABLE snap.c (id int PRIMARY KEY, pid int NOT NULL REFERENCES snap.p (id))`)
	exec(s, `INSERT INTO snap.p VALUES (1)`)
	exec(s, `INSERT INTO snap.c VALUES (100, 1)`)

	var buf strings.Builder
	pauser := &pauseWriter{w: &buf, marker: `CREATE TABLE "snap"."p"`, reached: make(chan struct{}), resume: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- DumpPostgresDatabase(ctx, s, nil, pauser) }()
	select {
	case <-pauser.reached:
	case <-time.After(60 * time.Second):
		close(pauser.resume)
		t.Fatal("dump 未到达父表(标记未命中?)")
	}

	// 子表已 dump 完:此刻在另一事务里把父子行一起删掉(源库自身始终一致)。
	tx, err := pgFidelityDB(t, srcDSN).BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM snap.c WHERE id = 100`); err != nil {
		t.Fatalf("并发删子行: %v", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM snap.p WHERE id = 1`); err != nil {
		t.Fatalf("并发删父行: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	close(pauser.resume)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("dump: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("dump 未结束")
	}

	count := func(db *sql.DB, rel string) int {
		var n int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+rel).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", rel, err)
		}
		return n
	}
	if cN, pN := count(s, "snap.c"), count(s, "snap.p"); cN != 0 || pN != 0 {
		t.Fatalf("并发删除未生效: 源库 c=%d p=%d", cN, pN)
	}
	if err := backup.ReplayChunkedSQL(d, strings.NewReader(buf.String())); err != nil {
		t.Fatalf("回放: %v", err)
	}
	cN, pN := count(d, "snap.c"), count(d, "snap.p")
	if (cN == 1) != (pN == 1) {
		t.Fatalf("dump 不是同一时间点的快照: 子表 %d 行、父表 %d 行(拷出了引用不存在父行的孤儿)", cN, pN)
	}
}
