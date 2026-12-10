// replay_mysql.go:MySQL 模式的恢复回放——先清空现有对象(dump 自带 DROP,这一步
// 兜住「备份之后新建的表」),再按语句块分批 Exec(dump 内的 PWSTMT-ATOM 标记
// 保证触发器等含内部分号的服务端 DDL 不被行尾分号误切)。
package backup

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/go-sql-driver/mysql"
)

// replayMySQLDump 按 DSN 打开多语句连接,清空现库后回放 dump 文件。
func replayMySQLDump(dsn, dumpPath string) error {
	if strings.TrimSpace(dsn) == "" {
		return fmt.Errorf("backup: mysql 恢复需要 DSN")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return fmt.Errorf("backup: parse dsn: %w", err)
	}
	cfg.ClientFoundRows = true
	cfg.MultiStatements = true
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	if err := db.Ping(); err != nil {
		return fmt.Errorf("backup: ping mysql: %w", err)
	}
	if err := DropAllObjects(db); err != nil {
		return err
	}
	f, err := os.Open(dumpPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return ReplayChunkedSQL(db, f)
}

// DropAllObjects 删除当前库的全部触发器/视图/基表/例程(外键约束关闭下任意顺序)。
// 平台恢复兜底与数据库同步清库(internal/dbcopy)共用。
func DropAllObjects(db *sql.DB) error {
	conn, err := db.Conn(context.Background())
	if err != nil {
		return fmt.Errorf("backup: pin clear connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return dropAllObjects(context.Background(), conn)
}

// dropAllObjects 在钉住的连接上清库:FOREIGN_KEY_CHECKS 是会话变量,经 *sql.DB 池逐句
// 执行时 SET 与后续 DROP 可能落在不同连接上。
func dropAllObjects(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS=0"); err != nil {
		return fmt.Errorf("backup: disable fk checks: %w", err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "SET FOREIGN_KEY_CHECKS=1") }()

	rows, err := conn.QueryContext(ctx, "SHOW TRIGGERS")
	if err != nil {
		return fmt.Errorf("backup: show triggers: %w", err)
	}
	cols, _ := rows.Columns()
	idx := -1
	for i, c := range cols {
		if c == "Trigger" {
			idx = i
			break
		}
	}
	var triggers []string
	if idx >= 0 {
		vals := make([]sql.RawBytes, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err == nil && vals[idx] != nil {
				triggers = append(triggers, string(vals[idx]))
			}
		}
	}
	_ = rows.Close()
	for _, t := range triggers {
		if _, err := conn.ExecContext(ctx, "DROP TRIGGER IF EXISTS "+quoteMySQLIdent(t)); err != nil {
			return fmt.Errorf("backup: drop trigger %s: %w", t, err)
		}
	}

	rows, err = conn.QueryContext(ctx,
		`SELECT table_name, table_type FROM information_schema.tables WHERE table_schema = DATABASE()`)
	if err != nil {
		return fmt.Errorf("backup: list tables: %w", err)
	}
	var views, tables []string
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			_ = rows.Close()
			return err
		}
		if typ == "VIEW" {
			views = append(views, name)
		} else {
			tables = append(tables, name)
		}
	}
	_ = rows.Close()
	// 先视图后表:视图依赖基表,先删表会因依赖报错(FK 关闭不影响视图依赖)。
	for _, v := range views {
		if _, err := conn.ExecContext(ctx, "DROP VIEW IF EXISTS "+quoteMySQLIdent(v)); err != nil {
			return fmt.Errorf("backup: drop view %s: %w", v, err)
		}
	}
	for _, t := range tables {
		if _, err := conn.ExecContext(ctx, "DROP TABLE IF EXISTS "+quoteMySQLIdent(t)); err != nil {
			return fmt.Errorf("backup: drop table %s: %w", t, err)
		}
	}

	// 残留例程(同步场景:上次复制之后新建的过程/函数,dump 的 DROP 段兜不住)。
	rows, err = conn.QueryContext(ctx,
		`SELECT routine_name, routine_type FROM information_schema.routines WHERE routine_schema = DATABASE()`)
	if err != nil {
		return fmt.Errorf("backup: list routines: %w", err)
	}
	type routine struct{ name, typ string }
	var routines []routine
	for rows.Next() {
		var r routine
		if err := rows.Scan(&r.name, &r.typ); err != nil {
			_ = rows.Close()
			return err
		}
		routines = append(routines, r)
	}
	_ = rows.Close()
	for _, r := range routines {
		kind := "PROCEDURE"
		if strings.EqualFold(r.typ, "FUNCTION") {
			kind = "FUNCTION"
		}
		if _, err := conn.ExecContext(ctx, "DROP "+kind+" IF EXISTS "+quoteMySQLIdent(r.name)); err != nil {
			return fmt.Errorf("backup: drop routine %s: %w", r.name, err)
		}
	}
	return nil
}

// replayLineMaxBytes 是回放器单行(一行 = 一个行元组)的上限。批次按 InsertBatchMaxBytes
// 分批,但单个行的二进制值走十六进制会翻倍,理论上可远超批次上限;取与服务端默认
// max_allowed_packet(64MB)同级,超出即属异常数据,宁可报错不可静默截断。
const replayLineMaxBytes = 64 << 20

// ReplayChunkedSQL 逐行读 SQL dump,在语句边界(非 ATOM 区内行尾分号)切块 Exec,
// 供平台 MySQL 恢复与实例级回放(internal/dbbackup;PG 子集 dump 同用此约定)复用。
// 连接须 multiStatements(MySQL)/simple_protocol(PG)。
//
// 只在语句边界执行、绝不在语句中间按体积切块:切开的 INSERT 是非法 SQL(1064)。
// 单条语句的体积由 dump 侧分批保证(见 backup.InsertBatchMaxBytes)。
func ReplayChunkedSQL(db *sql.DB, r io.Reader) error {
	// 整份回放钉在同一连接上:dump 头部的会话级 SET(time_zone / SQL_MODE /
	// FOREIGN_KEY_CHECKS)只对执行它的那条连接生效——经池逐句执行时一旦换到别的
	// 连接,这些设置就悄悄失效(外键检查、时区、sql_mode 一半生效一半失效且无报错)。
	conn, err := db.Conn(context.Background())
	if err != nil {
		return fmt.Errorf("backup: pin replay connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	headerSeen, err := replayChunkedSQL(context.Background(), conn, r)
	if err != nil && headerSeen {
		// 回放中途失败(没走到尾部的还原语句):把头部改过的会话设置还原后再归还连接,
		// 免得 FOREIGN_KEY_CHECKS=0、时区、sql_mode 泄漏给池内下一位使用者。头部只执行了
		// 一部分时,尚未存进 @OLD_* 的项是 NULL,IFNULL 退回当前值(等价于不动)。
		_, _ = conn.ExecContext(context.Background(),
			"SET FOREIGN_KEY_CHECKS = IFNULL(@OLD_FOREIGN_KEY_CHECKS, @@session.foreign_key_checks), "+
				"UNIQUE_CHECKS = IFNULL(@OLD_UNIQUE_CHECKS, @@session.unique_checks), "+
				"TIME_ZONE = IFNULL(@OLD_TIME_ZONE, @@session.time_zone), "+
				"SQL_MODE = IFNULL(@OLD_SQL_MODE, @@session.sql_mode)")
	}
	return err
}

// replayChunkedSQL 返回值 headerSeen 报告是否执行过带会话设置保存(@OLD_*)的 dump 头部。
func replayChunkedSQL(ctx context.Context, conn *sql.Conn, r io.Reader) (headerSeen bool, err error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), replayLineMaxBytes)

	var chunk strings.Builder
	inAtom := false
	lineNo := 0
	execChunk := func() error {
		stmt := strings.TrimRight(chunk.String(), "\n")
		chunk.Reset()
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			return nil
		}
		if strings.Contains(stmt, "@OLD_") {
			headerSeen = true
		}
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("backup: replay near line %d: %w", lineNo, err)
		}
		return nil
	}
	for scanner.Scan() {
		lineNo++
		line := scanner.Text()
		switch line {
		case atomStart:
			inAtom = true
		case atomEnd:
			inAtom = false
		}
		chunk.WriteString(line)
		chunk.WriteByte('\n')
		if !inAtom && strings.HasSuffix(line, ";") {
			if err := execChunk(); err != nil {
				return headerSeen, err
			}
		}
	}
	if errors.Is(scanner.Err(), bufio.ErrTooLong) {
		return headerSeen, fmt.Errorf("backup: read dump: 单行数据超过 %d MB 上限(超大二进制行?)", replayLineMaxBytes>>20)
	}
	if err := scanner.Err(); err != nil {
		return headerSeen, fmt.Errorf("backup: read dump: %w", err)
	}
	if inAtom {
		return headerSeen, fmt.Errorf("backup: dump 以未闭合的 %s 结束(文件损坏?)", atomStart)
	}
	return headerSeen, execChunk() // 尾块(无行尾分号的收尾语句)
}
