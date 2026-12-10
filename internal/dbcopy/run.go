// run.go:复制/同步执行主体——(建库|清库)→ 源库 dump → io.Pipe 流式回放到目标库。
// dump 与回放并发衔接,不落临时盘;任一侧失败即终止并写回终态。
package dbcopy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/huangchengsir/pipewright/internal/backup"
	"github.com/huangchengsir/pipewright/internal/dbadmin"
	"github.com/huangchengsir/pipewright/internal/dbbackup"
)

// runTimeout 单次复制/同步的总时限(防僵尸任务;大库放宽到小时级)。
const runTimeout = 2 * time.Hour

// defaultDump 按引擎走协议 dump(连接由 dbadmin.ConnectBackup 提供,已绑定源库)。
func defaultDump(ctx context.Context, db *sql.DB, req DumpRequest, w io.Writer) error {
	switch req.Engine {
	case dbadmin.EngineMySQL:
		return backup.DumpMySQLDatabase(ctx, db, req.Schema, backup.DatabaseDumpOptions{
			Tables: req.Tables, ViewTargetSchema: req.TargetSchema,
		}, w)
	case dbadmin.EnginePostgres:
		return dbbackup.DumpPostgresDatabase(ctx, db, req.Tables, w)
	default:
		return fmt.Errorf("%w: 未知引擎 %q", ErrInvalidInput, req.Engine)
	}
}

// defaultClear 清空目标库现有对象(同步前置;dump 自带 DROP 兜不住复制后新建的对象)。
func defaultClear(ctx context.Context, engine string, db *sql.DB) error {
	switch engine {
	case dbadmin.EngineMySQL:
		return backup.DropAllObjects(db)
	case dbadmin.EnginePostgres:
		return dbbackup.ClearPostgresDatabase(ctx, db)
	default:
		return fmt.Errorf("%w: 未知引擎 %q", ErrInvalidInput, engine)
	}
}

// defaultReplay 分块回放(PWSTMT-ATOM 标记感知;连接须 multiStatements/simple_protocol)。
func defaultReplay(db *sql.DB, r io.Reader) error { return backup.ReplayChunkedSQL(db, r) }

// run 执行任务并写回终态。clearFirst=true 先清库(同步/覆盖复制),false 先建库(新建复制)。
func (s *Service) run(job *Job, engine string, clearFirst bool, release func()) {
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()

	err := s.execute(ctx, job, engine, clearFirst)
	job.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	job.Phase = ""
	if err != nil {
		job.Status, job.Error = "failed", err.Error()
		s.logf("复制/同步失败(%s → %s):%v", job.SourceDatabase, job.TargetDatabase, err)
	} else {
		job.Status, job.Error = "completed", ""
		s.logf("复制/同步完成:%s.%s → %s.%s", job.SourceInstanceID, job.SourceDatabase, job.TargetInstanceID, job.TargetDatabase)
	}
	if _, uerr := s.db.Exec(
		`UPDATE db_copy_jobs SET status = ?, phase = '', error = ?, finished_at = ? WHERE id = ?`,
		job.Status, job.Error, job.FinishedAt, job.ID); uerr != nil {
		s.logf("更新复制记录失败(%s):%v", job.ID, uerr)
	}
}

// setPhase 推进进度提示(best-effort,失败不阻断执行)。
func (s *Service) setPhase(id, phase string) {
	if _, err := s.db.Exec(`UPDATE db_copy_jobs SET phase = ? WHERE id = ?`, phase, id); err != nil {
		s.logf("更新阶段失败(%s):%v", id, err)
	}
}

// execute 执行主体。连接均为短连接,用完即关。
func (s *Service) execute(ctx context.Context, job *Job, engine string, clearFirst bool) error {
	if clearFirst {
		s.setPhase(job.ID, "clearing")
		conn, err := s.dba.ConnectBackup(ctx, job.TargetInstanceID, job.TargetDatabase)
		if err != nil {
			return fmt.Errorf("连接目标实例失败: %w", err)
		}
		err = s.opt.Clear(ctx, engine, conn)
		_ = conn.Close()
		if err != nil {
			return fmt.Errorf("清空目标库失败: %w", err)
		}
	} else {
		s.setPhase(job.ID, "preparing")
		// 新建的目标库按源库的库级属性建(字符集/排序规则/编码/区域设置):表级属性随
		// DDL 原样带走,但日后在复制件里新建的对象以库级属性为默认值。同步/覆盖不动
		// 既有目标库。
		if err := s.dba.CreateDatabaseLike(ctx,
			job.SourceInstanceID, job.SourceDatabase, job.TargetInstanceID, job.TargetDatabase); err != nil {
			return fmt.Errorf("创建目标库失败: %w", err)
		}
	}

	s.setPhase(job.ID, "dumping")
	srcConn, err := s.dba.ConnectBackup(ctx, job.SourceInstanceID, job.SourceDatabase)
	if err != nil {
		return fmt.Errorf("连接源实例失败: %w", err)
	}
	defer func() { _ = srcConn.Close() }()
	tgtConn, err := s.dba.ConnectBackup(ctx, job.TargetInstanceID, job.TargetDatabase)
	if err != nil {
		return fmt.Errorf("连接目标实例失败: %w", err)
	}
	defer func() { _ = tgtConn.Close() }()

	pr, pw := io.Pipe()
	dumpDone := make(chan error, 1)
	go func() {
		err := s.opt.Dump(ctx, srcConn, DumpRequest{
			Engine: engine, Schema: job.SourceDatabase, TargetSchema: job.TargetDatabase, Tables: job.Tables,
		}, pw)
		_ = pw.CloseWithError(err)
		dumpDone <- err
	}()

	s.setPhase(job.ID, "replaying")
	replayErr := s.opt.Replay(tgtConn, pr)
	// 回放先失败时关闭读端,解除 dump goroutine 的管道写阻塞。
	_ = pr.CloseWithError(replayErr)
	dumpErr := <-dumpDone
	if replayErr != nil {
		return fmt.Errorf("回放失败: %w", replayErr)
	}
	if dumpErr != nil && !errors.Is(dumpErr, io.ErrClosedPipe) {
		return fmt.Errorf("导出失败: %w", dumpErr)
	}
	return nil
}
