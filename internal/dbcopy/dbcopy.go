// Package dbcopy 实现已登记数据库实例间的库级复制与同步——功能长在 /databases
// 页的复制页签,不建任何新管理面。
//
//   - 复制:源库 → 新库(同实例或跨实例,同引擎),整库或勾选部分基表;
//     目标库不存在时创建,已存在则拒绝(复制语义 = 建新库)。
//   - 同步:对已建立的复制对手动重新全量同步——清空目标库对象后按源库现状
//     重建(破坏性刷新,UI 强确认);重跑同一记录,不另立新行。
//
// 执行范式仿 internal/dbbackup:持久化记录(running/completed/failed)+ 后台
// goroutine + 库级读写互斥(源库共享读、目标库独占写)+ 前端轮询。dump/回放经
// dbadmin.ConnectBackup 受控连接,io.Pipe 流式衔接不落临时盘;密码绝不进响应/
// 日志/审计。服务重启时 running 记录置 failed,手动重新同步即可。
package dbcopy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/huangchengsir/pipewright/internal/dbadmin"
)

// 领域错误。
var (
	ErrInvalidInput   = errors.New("dbcopy: invalid input")
	ErrNotFound       = errors.New("dbcopy: job or instance not found")
	ErrBusy           = errors.New("dbcopy: the source or target database is in use by another copy/sync")
	ErrReadonly       = errors.New("dbcopy: target instance is read-only, unlock before copy/sync")
	ErrEngineMismatch = errors.New("dbcopy: source and target engines differ")
	// ErrTargetExists 目标库已存在且未确认覆盖:前端据此弹危险确认,确认后带
	// overwrite 重试(清空重建,语义同首次同步)。
	ErrTargetExists = errors.New("dbcopy: target database already exists")
)

// Job 是一个复制对的运行记录(同步重跑同一行)。
type Job struct {
	ID               string   `json:"id"`
	SourceInstanceID string   `json:"sourceInstanceId"`
	SourceDatabase   string   `json:"sourceDatabase"`
	TargetInstanceID string   `json:"targetInstanceId"`
	TargetDatabase   string   `json:"targetDatabase"`
	Tables           []string `json:"tables"` // 空 = 整库
	Status           string   `json:"status"` // running|completed|failed
	Phase            string   `json:"phase"`  // preparing|clearing|dumping|replaying(终态空)
	Error            string   `json:"error"`
	CreatedAt        string   `json:"createdAt"`
	FinishedAt       string   `json:"finishedAt"`
}

// CreateInput 是创建复制的入参。
type CreateInput struct {
	SourceInstanceID string
	SourceDatabase   string
	TargetInstanceID string
	TargetDatabase   string
	Tables           []string // 空 = 整库
	// Overwrite 目标库已存在时清空重建(等价于对该目标做首次同步;UI 强确认后
	// 才置 true)。false 时目标已存在 → ErrTargetExists。
	Overwrite bool
}

// DumpRequest 是单库 dump 的执行参数(seam 入参)。
type DumpRequest struct {
	Engine       string
	Schema       string   // 源库名
	TargetSchema string   // 目标库名(MySQL 视图限定名改写用;PG 不需要)
	Tables       []string // 空 = 整库
}

// Options 装配参数。
type Options struct {
	Logf func(format string, args ...any)
	// 执行 seam:nil = 默认协议实现;测试注入桩,不触网。
	Dump   func(ctx context.Context, db *sql.DB, req DumpRequest, w io.Writer) error
	Clear  func(ctx context.Context, engine string, db *sql.DB) error
	Replay func(db *sql.DB, r io.Reader) error
}

// Service 是数据库复制/同步领域服务。
type Service struct {
	db  *sql.DB
	dba dbadmin.Service
	opt Options

	mu       sync.Mutex
	inflight map[string]*dbLock // "instanceID/database" → 占用计数(空的条目即删除)
}

// dbLock 是单个库上的占用计数:作为复制/同步的源 = 读(可共享,同一源可并行
// 复制到多个目标);作为目标 = 写(独占)。写碰写、写碰读、读碰写均视为冲突——
// 否则会从「正在被另一个任务写入的半成品库」dump 出不一致的快照。
type dbLock struct {
	readers, writers int
}

// New 构造服务,并把重启遗留的 running 记录置 failed(进程内 goroutine 已随重启消亡)。
func New(db *sql.DB, dba dbadmin.Service, opt Options) *Service {
	if opt.Logf == nil {
		opt.Logf = log.Printf
	}
	if opt.Dump == nil {
		opt.Dump = defaultDump
	}
	if opt.Clear == nil {
		opt.Clear = defaultClear
	}
	if opt.Replay == nil {
		opt.Replay = defaultReplay
	}
	s := &Service{db: db, dba: dba, opt: opt, inflight: map[string]*dbLock{}}
	if _, err := db.Exec(
		`UPDATE db_copy_jobs SET status = 'failed', phase = '', error = '服务重启,任务中断(可重新同步)', finished_at = ? WHERE status = 'running'`,
		time.Now().UTC().Format(time.RFC3339)); err != nil {
		s.logf("清理重启遗留任务失败:%v", err)
	}
	return s
}

func (s *Service) logf(format string, args ...any) { s.opt.Logf("[dbcopy] "+format, args...) }

// validDBName 建库名白名单(与 dbadmin.validateDatabaseName 同规则:防奇怪字符进 DDL)。
func validDBName(name string) bool {
	if name == "" || len(name) > 63 {
		return false
	}
	for _, r := range name {
		ok := r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if !ok {
			return false
		}
	}
	return true
}

// normalizeTables 去空白、去重、排序(空入参 = 整库);PG 裸表名归 public——校验
// (比对 TableInfo.Ref)、落库与 dump 侧规整(backup 侧 pgTableKey)用同一规范形。
func normalizeTables(engine string, in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range in {
		t = strings.TrimSpace(t)
		if engine == dbadmin.EnginePostgres && t != "" && !strings.Contains(t, ".") {
			t = "public." + t
		}
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// databaseExists 报告实例上库是否存在。
func (s *Service) databaseExists(ctx context.Context, instanceID, database string) (bool, error) {
	dbs, err := s.dba.ListDatabases(ctx, instanceID)
	if err != nil {
		return false, fmt.Errorf("枚举数据库失败: %w", err)
	}
	for _, d := range dbs {
		if d.Name == database {
			return true, nil
		}
	}
	return false, nil
}

// validateTables 校验勾选表均为源库现有基表(按 TableInfo.Ref 匹配)。
func (s *Service) validateTables(ctx context.Context, instanceID, database string, tables []string) error {
	if len(tables) == 0 {
		return nil
	}
	infos, err := s.dba.ListTables(ctx, instanceID, database)
	if err != nil {
		return fmt.Errorf("枚举源库表失败: %w", err)
	}
	allowed := make(map[string]bool, len(infos))
	for _, t := range infos {
		allowed[t.Ref] = true
	}
	for _, t := range tables {
		if !allowed[t] {
			return fmt.Errorf("%w: 源库中不存在表 %s", ErrInvalidInput, t)
		}
	}
	return nil
}

// dbKey 是库级互斥键。
func dbKey(instanceID, database string) string { return instanceID + "/" + database }

// acquire 以「读源库 + 写目标库」一次性占用两把库锁(要么全占、要么不占);
// 任一冲突 → 不占用并返回 false。
func (s *Service) acquire(srcKey, dstKey string) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	src, dst := s.inflight[srcKey], s.inflight[dstKey]
	if (src != nil && src.writers > 0) || (dst != nil && (dst.writers > 0 || dst.readers > 0)) {
		return nil, false
	}
	if src == nil {
		src = &dbLock{}
		s.inflight[srcKey] = src
	}
	if dst == nil {
		dst = &dbLock{}
		s.inflight[dstKey] = dst
	}
	src.readers++
	dst.writers++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		src.readers--
		dst.writers--
		if *src == (dbLock{}) {
			delete(s.inflight, srcKey)
		}
		if *dst == (dbLock{}) {
			delete(s.inflight, dstKey)
		}
	}, true
}

// Create 校验并登记复制任务,异步执行,立即返回记录(前端轮询状态)。
func (s *Service) Create(ctx context.Context, in CreateInput) (*Job, error) {
	in.SourceInstanceID = strings.TrimSpace(in.SourceInstanceID)
	in.SourceDatabase = strings.TrimSpace(in.SourceDatabase)
	in.TargetInstanceID = strings.TrimSpace(in.TargetInstanceID)
	in.TargetDatabase = strings.TrimSpace(in.TargetDatabase)
	if in.SourceInstanceID == "" || in.SourceDatabase == "" || in.TargetInstanceID == "" {
		return nil, fmt.Errorf("%w: 源实例/源库/目标实例均必填", ErrInvalidInput)
	}
	if !validDBName(in.TargetDatabase) {
		return nil, fmt.Errorf("%w: 目标库名仅允许字母/数字/_/-,不超过 63 字符", ErrInvalidInput)
	}
	// 自毁防护:同实例同名 = 覆盖/清空源库自身(overwrite 也绝不放过)。
	if in.SourceInstanceID == in.TargetInstanceID && in.SourceDatabase == in.TargetDatabase {
		return nil, fmt.Errorf("%w: 源与目标为同一个库", ErrInvalidInput)
	}
	src, err := s.dba.Get(ctx, in.SourceInstanceID)
	if err != nil {
		return nil, fmt.Errorf("%w: 源实例不存在", ErrNotFound)
	}
	tgt, err := s.dba.Get(ctx, in.TargetInstanceID)
	if err != nil {
		return nil, fmt.Errorf("%w: 目标实例不存在", ErrNotFound)
	}
	if src.Engine != tgt.Engine {
		return nil, fmt.Errorf("%w: %s → %s", ErrEngineMismatch, src.Engine, tgt.Engine)
	}
	if tgt.ReadOnly {
		return nil, ErrReadonly
	}
	exists, err := s.databaseExists(ctx, in.SourceInstanceID, in.SourceDatabase)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: 源库 %s 不存在", ErrInvalidInput, in.SourceDatabase)
	}
	exists, err = s.databaseExists(ctx, in.TargetInstanceID, in.TargetDatabase)
	if err != nil {
		return nil, err
	}
	if exists && !in.Overwrite {
		return nil, fmt.Errorf("%w: 目标库 %s 已存在", ErrTargetExists, in.TargetDatabase)
	}
	tables := normalizeTables(src.Engine, in.Tables)
	if err := s.validateTables(ctx, in.SourceInstanceID, in.SourceDatabase, tables); err != nil {
		return nil, err
	}

	release, ok := s.acquire(dbKey(in.SourceInstanceID, in.SourceDatabase), dbKey(in.TargetInstanceID, in.TargetDatabase))
	if !ok {
		return nil, ErrBusy
	}
	phase := "preparing"
	if in.Overwrite {
		phase = "clearing"
	}
	job := &Job{
		ID:               "dbc-" + uuid.NewString(),
		SourceInstanceID: in.SourceInstanceID, SourceDatabase: in.SourceDatabase,
		TargetInstanceID: in.TargetInstanceID, TargetDatabase: in.TargetDatabase,
		Tables: tables, Status: "running", Phase: phase,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := s.insert(job); err != nil {
		release()
		return nil, err
	}
	// 与请求生命周期解耦:页面关闭不中断复制。
	go s.run(job, src.Engine, in.Overwrite, release)
	return job, nil
}

// Sync 对已有复制对重新全量同步(清空目标库后按源库重建),重跑同一记录。
func (s *Service) Sync(ctx context.Context, id string) (*Job, error) {
	job, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if job.Status == "running" {
		return nil, ErrBusy
	}
	// 自毁防护:同实例同名 = 清空源库自身(只有记录被异常改动才会出现)。
	if job.SourceInstanceID == job.TargetInstanceID && job.SourceDatabase == job.TargetDatabase {
		return nil, fmt.Errorf("%w: 源与目标为同一个库", ErrInvalidInput)
	}
	src, err := s.dba.Get(ctx, job.SourceInstanceID)
	if err != nil {
		return nil, fmt.Errorf("%w: 源实例不存在(可能已删除)", ErrNotFound)
	}
	tgt, err := s.dba.Get(ctx, job.TargetInstanceID)
	if err != nil {
		return nil, fmt.Errorf("%w: 目标实例不存在(可能已删除)", ErrNotFound)
	}
	if src.Engine != tgt.Engine {
		return nil, fmt.Errorf("%w: %s → %s", ErrEngineMismatch, src.Engine, tgt.Engine)
	}
	if tgt.ReadOnly {
		return nil, ErrReadonly
	}
	exists, err := s.databaseExists(ctx, job.SourceInstanceID, job.SourceDatabase)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: 源库 %s 不存在", ErrInvalidInput, job.SourceDatabase)
	}
	exists, err = s.databaseExists(ctx, job.TargetInstanceID, job.TargetDatabase)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: 目标库 %s 不存在(可能已删除;请重新复制)", ErrInvalidInput, job.TargetDatabase)
	}
	if err := s.validateTables(ctx, job.SourceInstanceID, job.SourceDatabase, job.Tables); err != nil {
		return nil, err
	}

	release, ok := s.acquire(dbKey(job.SourceInstanceID, job.SourceDatabase), dbKey(job.TargetInstanceID, job.TargetDatabase))
	if !ok {
		return nil, ErrBusy
	}
	job.Status, job.Phase, job.Error, job.FinishedAt = "running", "clearing", "", ""
	if _, err := s.db.ExecContext(ctx,
		`UPDATE db_copy_jobs SET status = 'running', phase = 'clearing', error = '', finished_at = '' WHERE id = ?`, job.ID); err != nil {
		release()
		return nil, fmt.Errorf("dbcopy: 登记同步失败: %w", err)
	}
	go s.run(job, src.Engine, true, release)
	return job, nil
}

// jobColumns 是记录读写共用的列序。
const jobColumns = `id, source_instance_id, source_database, target_instance_id, target_database, tables, status, phase, error, created_at, finished_at`

// scanJob 扫一行记录(tables JSON 反序列化)。
func scanJob(scan func(dest ...any) error) (*Job, error) {
	var j Job
	var tablesJSON string
	if err := scan(&j.ID, &j.SourceInstanceID, &j.SourceDatabase, &j.TargetInstanceID, &j.TargetDatabase,
		&tablesJSON, &j.Status, &j.Phase, &j.Error, &j.CreatedAt, &j.FinishedAt); err != nil {
		return nil, err
	}
	if tablesJSON != "" {
		if err := json.Unmarshal([]byte(tablesJSON), &j.Tables); err != nil {
			return nil, fmt.Errorf("dbcopy: 解析表清单失败: %w", err)
		}
	}
	return &j, nil
}

// insert 登记新记录。
func (s *Service) insert(j *Job) error {
	tablesJSON := ""
	if len(j.Tables) > 0 {
		b, err := json.Marshal(j.Tables)
		if err != nil {
			return fmt.Errorf("dbcopy: 序列化表清单失败: %w", err)
		}
		tablesJSON = string(b)
	}
	if _, err := s.db.Exec(
		`INSERT INTO db_copy_jobs (`+jobColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, j.SourceInstanceID, j.SourceDatabase, j.TargetInstanceID, j.TargetDatabase,
		tablesJSON, j.Status, j.Phase, j.Error, j.CreatedAt, j.FinishedAt); err != nil {
		return fmt.Errorf("dbcopy: 登记复制失败: %w", err)
	}
	return nil
}

// List 列全部复制对(新→老)。
func (s *Service) List(ctx context.Context) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobColumns+` FROM db_copy_jobs ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("dbcopy: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []Job{}
	for rows.Next() {
		j, err := scanJob(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// Get 取单条记录。
func (s *Service) Get(ctx context.Context, id string) (*Job, error) {
	j, err := scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM db_copy_jobs WHERE id = ?`, id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return j, nil
}

// Delete 删除复制记录(不动目标库;running 拒绝)。
func (s *Service) Delete(ctx context.Context, id string) error {
	j, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if j.Status == "running" {
		return ErrBusy
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM db_copy_jobs WHERE id = ?`, id)
	return err
}

// DeleteForInstance 实例删除时的级联清理(源或目标引用该实例的记录;httpapi 删除实例时调用)。
func (s *Service) DeleteForInstance(ctx context.Context, instanceID string) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM db_copy_jobs WHERE source_instance_id = ? OR target_instance_id = ?`, instanceID, instanceID)
	return err
}
