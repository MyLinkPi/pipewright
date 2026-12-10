package dbcopy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite" // ConnectBackup 桩返回内存 sqlite 句柄(执行 seam 不触网)

	"github.com/huangchengsir/pipewright/internal/dbadmin"
	"github.com/huangchengsir/pipewright/internal/storetest"
)

// stubDBA 是 dbadmin.Service 的测试桩:只实现 dbcopy 用到的方法,其余经接口嵌入
// 缺席即 panic(测试不应触达)。连接返回内存 sqlite 句柄供 seam 忽略。
type stubDBA struct {
	dbadmin.Service
	instances map[string]*dbadmin.Instance
	databases map[string][]string            // instanceID → 库名
	tables    map[string][]dbadmin.TableInfo // instanceID/db → 表
	created   []string                       // CreateDatabase 调用记录
}

func newStubDBA() *stubDBA {
	return &stubDBA{
		instances: map[string]*dbadmin.Instance{
			"src": {ID: "src", Name: "源", Engine: dbadmin.EngineMySQL},
			"tgt": {ID: "tgt", Name: "目标", Engine: dbadmin.EngineMySQL},
		},
		databases: map[string][]string{"src": {"app"}, "tgt": {}},
		tables: map[string][]dbadmin.TableInfo{
			"src/app": {{Ref: "users", Name: "users"}, {Ref: "orders", Name: "orders"}},
		},
	}
}

func (s *stubDBA) Get(_ context.Context, id string) (*dbadmin.Instance, error) {
	if inst, ok := s.instances[id]; ok {
		return inst, nil
	}
	return nil, fmt.Errorf("stub: instance %s not found", id)
}

func (s *stubDBA) ListDatabases(_ context.Context, id string) ([]dbadmin.DatabaseInfo, error) {
	out := []dbadmin.DatabaseInfo{}
	for _, name := range s.databases[id] {
		out = append(out, dbadmin.DatabaseInfo{Name: name})
	}
	return out, nil
}

func (s *stubDBA) ListTables(_ context.Context, id, db string) ([]dbadmin.TableInfo, error) {
	return s.tables[id+"/"+db], nil
}

func (s *stubDBA) CreateDatabase(_ context.Context, id, name string) error {
	s.created = append(s.created, id+"/"+name)
	s.databases[id] = append(s.databases[id], name)
	return nil
}

// CreateDatabaseLike 与 CreateDatabase 同款记账(库级属性继承由 dbadmin 自测)。
func (s *stubDBA) CreateDatabaseLike(_ context.Context, _, _, id, name string) error {
	return s.CreateDatabase(context.Background(), id, name)
}

func (s *stubDBA) ConnectBackup(_ context.Context, _, _ string) (*sql.DB, error) {
	return sql.Open("sqlite", ":memory:")
}

// okSeams 是成功路径的执行桩:dump 写一句 SQL,replay 读尽管道,clear 记录调用。
func okSeams(cleared *bool) Options {
	return Options{
		Logf: func(string, ...any) {},
		Dump: func(_ context.Context, _ *sql.DB, _ DumpRequest, w io.Writer) error {
			_, err := io.WriteString(w, "SELECT 1;\n")
			return err
		},
		Clear: func(_ context.Context, _ string, _ *sql.DB) error {
			if cleared != nil {
				*cleared = true
			}
			return nil
		},
		Replay: func(_ *sql.DB, r io.Reader) error {
			_, err := io.Copy(io.Discard, r)
			return err
		},
	}
}

// waitJob 轮询等待任务终态(异步 goroutine 完成;桩执行很快,5 秒足够)。
func waitJob(t *testing.T, s *Service, id string) *Job {
	t.Helper()
	return waitJobTimeout(t, s, id, 5*time.Second)
}

// waitJobTimeout 同 waitJob,时限由调用方定(真实库的集成测试用:dump/回放走真网络)。
func waitJobTimeout(t *testing.T, s *Service, id string, limit time.Duration) *Job {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		j, err := s.Get(context.Background(), id)
		if err != nil {
			t.Fatalf("get job: %v", err)
		}
		if j.Status != "running" {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s 未在时限内到达终态", id)
	return nil
}

// seedJob 直插一条记录(同步/删除/孤儿测试的前置)。
func seedJob(t *testing.T, db *sql.DB, id, status, tablesJSON string) {
	t.Helper()
	if _, err := db.Exec(
		`INSERT INTO db_copy_jobs (id, source_instance_id, source_database, target_instance_id, target_database, tables, status, phase, error, created_at, finished_at)
		 VALUES (?, 'src', 'app', 'tgt', 'app_copy', ?, ?, '', '', '2026-01-01T00:00:00Z', '')`,
		id, tablesJSON, status); err != nil {
		t.Fatalf("seed job: %v", err)
	}
}

func TestValidDBName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"app_copy", true}, {"App-2", true}, {"a", true},
		{"", false}, {"bad name", false}, {"库", false}, {"a.b", false},
		{strings.Repeat("a", 64), false}, {strings.Repeat("a", 63), true},
	}
	for _, c := range cases {
		if got := validDBName(c.name); got != c.want {
			t.Errorf("validDBName(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestNormalizeTables(t *testing.T) {
	got := normalizeTables(dbadmin.EngineMySQL, []string{" b ", "a", "b", "", "  "})
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("normalizeTables = %v, want [a b]", got)
	}
	if got := normalizeTables(dbadmin.EngineMySQL, nil); len(got) != 0 {
		t.Fatalf("normalizeTables(nil) = %v, want empty", got)
	}
	// PG 裸表名归 public(与 TableInfo.Ref / dump 侧同规范形);已带 schema 的原样。
	got = normalizeTables(dbadmin.EnginePostgres, []string{"users", " s1.orders ", "public.users"})
	if len(got) != 2 || got[0] != "public.users" || got[1] != "s1.orders" {
		t.Fatalf("normalizeTables(pg) = %v, want [public.users s1.orders]", got)
	}
	// MySQL 不做归一(表名可含点以外的任意字符,引用即裸名)。
	if got := normalizeTables(dbadmin.EngineMySQL, []string{"users"}); len(got) != 1 || got[0] != "users" {
		t.Fatalf("normalizeTables(mysql) = %v, want [users]", got)
	}
}

// TestCreateValidation 创建复制的校验分支(不触网)。
func TestCreateValidation(t *testing.T) {
	base := CreateInput{
		SourceInstanceID: "src", SourceDatabase: "app",
		TargetInstanceID: "tgt", TargetDatabase: "app_copy",
	}
	cases := []struct {
		name   string
		mutate func(*stubDBA, *CreateInput)
		want   error
	}{
		{"缺源实例", func(_ *stubDBA, in *CreateInput) { in.SourceInstanceID = "" }, ErrInvalidInput},
		{"目标库名非法", func(_ *stubDBA, in *CreateInput) { in.TargetDatabase = "bad name!" }, ErrInvalidInput},
		{"源实例不存在", func(_ *stubDBA, in *CreateInput) { in.SourceInstanceID = "ghost" }, ErrNotFound},
		{"目标实例不存在", func(_ *stubDBA, in *CreateInput) { in.TargetInstanceID = "ghost" }, ErrNotFound},
		{"引擎不一致", func(s *stubDBA, _ *CreateInput) { s.instances["tgt"].Engine = dbadmin.EnginePostgres }, ErrEngineMismatch},
		{"目标只读", func(s *stubDBA, _ *CreateInput) { s.instances["tgt"].ReadOnly = true }, ErrReadonly},
		{"源库不存在", func(_ *stubDBA, in *CreateInput) { in.SourceDatabase = "ghost" }, ErrInvalidInput},
		{"目标库已存在", func(s *stubDBA, _ *CreateInput) { s.databases["tgt"] = []string{"app_copy"} }, ErrTargetExists},
		{"同实例同库自毁", func(_ *stubDBA, in *CreateInput) { in.TargetInstanceID = "src"; in.TargetDatabase = "app" }, ErrInvalidInput},
		{"勾选表不存在", func(_ *stubDBA, in *CreateInput) { in.Tables = []string{"ghost"} }, ErrInvalidInput},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := storetest.OpenDB(t)
			t.Cleanup(func() { _ = db.Close() })
			stub := newStubDBA()
			in := base
			c.mutate(stub, &in)
			s := New(db, stub, okSeams(nil))
			if _, err := s.Create(context.Background(), in); !errors.Is(err, c.want) {
				t.Fatalf("Create err = %v, want %v", err, c.want)
			}
		})
	}
}

// TestCreateCompletes 成功路径:建库 → dump → 回放 → completed。
func TestCreateCompletes(t *testing.T) {
	db := storetest.OpenDB(t)
	t.Cleanup(func() { _ = db.Close() })
	stub := newStubDBA()
	s := New(db, stub, okSeams(nil))
	job, err := s.Create(context.Background(), CreateInput{
		SourceInstanceID: "src", SourceDatabase: "app",
		TargetInstanceID: "tgt", TargetDatabase: "app_copy", Tables: []string{"users"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if job.Status != "running" {
		t.Fatalf("初始状态 = %s, want running", job.Status)
	}
	done := waitJob(t, s, job.ID)
	if done.Status != "completed" || done.Error != "" || done.Phase != "" {
		t.Fatalf("终态 = %+v, want completed/无错误/无阶段", done)
	}
	if len(stub.created) != 1 || stub.created[0] != "tgt/app_copy" {
		t.Fatalf("建库调用 = %v, want [tgt/app_copy]", stub.created)
	}
	if len(done.Tables) != 1 || done.Tables[0] != "users" {
		t.Fatalf("表清单 = %v, want [users]", done.Tables)
	}
}

// TestCreateOverwrite 目标库已存在 + overwrite:清空重建(不建库),终态 completed。
func TestCreateOverwrite(t *testing.T) {
	db := storetest.OpenDB(t)
	t.Cleanup(func() { _ = db.Close() })
	stub := newStubDBA()
	stub.databases["tgt"] = []string{"app_copy"}
	cleared := false
	s := New(db, stub, okSeams(&cleared))
	job, err := s.Create(context.Background(), CreateInput{
		SourceInstanceID: "src", SourceDatabase: "app",
		TargetInstanceID: "tgt", TargetDatabase: "app_copy", Overwrite: true,
	})
	if err != nil {
		t.Fatalf("Create(overwrite): %v", err)
	}
	done := waitJob(t, s, job.ID)
	if done.Status != "completed" || !cleared {
		t.Fatalf("终态 = %+v(cleared=%v), want completed 且已清库", done, cleared)
	}
	if len(stub.created) != 0 {
		t.Fatalf("覆盖复制不应建库:%v", stub.created)
	}
}

// TestCreateReplayFails 回放失败 → failed;dump 侧管道写被读端关闭解除阻塞。
func TestCreateReplayFails(t *testing.T) {
	db := storetest.OpenDB(t)
	t.Cleanup(func() { _ = db.Close() })
	opt := okSeams(nil)
	opt.Dump = func(_ context.Context, _ *sql.DB, _ DumpRequest, w io.Writer) error {
		_, err := io.WriteString(w, strings.Repeat("x", 1<<20))
		return err
	}
	opt.Replay = func(_ *sql.DB, _ io.Reader) error { return errors.New("boom") }
	s := New(db, newStubDBA(), opt)
	job, err := s.Create(context.Background(), CreateInput{
		SourceInstanceID: "src", SourceDatabase: "app",
		TargetInstanceID: "tgt", TargetDatabase: "app_copy",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	done := waitJob(t, s, job.ID)
	if done.Status != "failed" || !strings.Contains(done.Error, "回放失败") {
		t.Fatalf("终态 = %+v, want failed 且含回放失败", done)
	}
}

// TestSyncCompletes 同步:清库 → dump → 回放,重跑同一记录。
func TestSyncCompletes(t *testing.T) {
	db := storetest.OpenDB(t)
	t.Cleanup(func() { _ = db.Close() })
	stub := newStubDBA()
	stub.databases["tgt"] = []string{"app_copy"}
	seedJob(t, db, "dbc-1", "completed", `["users"]`)
	cleared := false
	s := New(db, stub, okSeams(&cleared))
	job, err := s.Sync(context.Background(), "dbc-1")
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if job.Status != "running" {
		t.Fatalf("初始状态 = %s, want running", job.Status)
	}
	done := waitJob(t, s, "dbc-1")
	if done.Status != "completed" || !cleared {
		t.Fatalf("终态 = %+v(cleared=%v), want completed 且已清库", done, cleared)
	}
	if len(stub.created) != 0 {
		t.Fatalf("同步不应建库:%v", stub.created)
	}
}

// TestSyncValidation 同步的校验分支。
func TestSyncValidation(t *testing.T) {
	cases := []struct {
		name   string
		status string
		mutate func(*stubDBA)
		want   error
	}{
		{"运行中拒绝", "running", nil, ErrBusy},
		{"目标库已删", "completed", func(s *stubDBA) { s.databases["tgt"] = nil }, ErrInvalidInput},
		{"目标只读", "completed", func(s *stubDBA) { s.instances["tgt"].ReadOnly = true }, ErrReadonly},
		{"源实例已删", "completed", func(s *stubDBA) { delete(s.instances, "src") }, ErrNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := storetest.OpenDB(t)
			t.Cleanup(func() { _ = db.Close() })
			stub := newStubDBA()
			stub.databases["tgt"] = []string{"app_copy"}
			if c.mutate != nil {
				c.mutate(stub)
			}
			s := New(db, stub, okSeams(nil))
			// running 行须在 New 之后插入(New 会把重启遗留的 running 置 failed)。
			seedJob(t, db, "dbc-1", c.status, "")
			if _, err := s.Sync(context.Background(), "dbc-1"); !errors.Is(err, c.want) {
				t.Fatalf("Sync err = %v, want %v", err, c.want)
			}
		})
	}
}

// TestBusyMutex 库级读写互斥:目标库独占、源库共享;写碰写、写碰读、读碰写均冲突。
func TestBusyMutex(t *testing.T) {
	db := storetest.OpenDB(t)
	t.Cleanup(func() { _ = db.Close() })
	s := New(db, newStubDBA(), okSeams(nil))
	a, b, c := dbKey("src", "app"), dbKey("tgt", "app_copy"), dbKey("tgt", "other")
	releaseAB, ok := s.acquire(a, b)
	if !ok {
		t.Fatal("首次 acquire 应成功")
	}
	// 目标库正被写:不能再当别人的源(否则会 dump 到半成品),也不能再被写。
	if _, ok := s.acquire(b, c); ok {
		t.Fatal("正被写入的库不得作为源")
	}
	if _, ok := s.acquire(dbKey("tgt", "other2"), b); ok {
		t.Fatal("正被写入的库不得再被写")
	}
	// 同一源可并行复制到多个目标(读共享)。
	releaseAC, ok := s.acquire(a, c)
	if !ok {
		t.Fatal("同一源并行复制应放行")
	}
	// 源库正被读:不能当别人的目标。
	if _, ok := s.acquire(c, a); ok {
		t.Fatal("正被读取的库不得作为目标")
	}
	releaseAB()
	releaseAC()
	releaseBC, ok := s.acquire(b, c)
	if !ok {
		t.Fatal("全部释放后应可占用")
	}
	s.mu.Lock()
	locked := len(s.inflight)
	s.mu.Unlock()
	if locked != 2 {
		t.Fatalf("占用 b、c 期间 inflight = %d 项, want 2", locked)
	}
	releaseBC()
	s.mu.Lock()
	locked = len(s.inflight)
	s.mu.Unlock()
	if locked != 0 {
		t.Fatalf("全部释放后 inflight 残留 %d 项", locked)
	}
}

// TestBusyWhileRunning 任务进行中持锁:以「正被写入的库」为源 → ErrBusy;
// 同源并行 → 放行;任务结束后锁释放。
func TestBusyWhileRunning(t *testing.T) {
	db := storetest.OpenDB(t)
	t.Cleanup(func() { _ = db.Close() })
	gate := make(chan struct{})
	opt := okSeams(nil)
	opt.Dump = func(_ context.Context, _ *sql.DB, req DumpRequest, _ io.Writer) error {
		if req.TargetSchema == "app_copy" {
			<-gate // 首个任务挂起,持续持有 tgt/app_copy 的写锁
		}
		return nil
	}
	s := New(db, newStubDBA(), opt)
	ctx := context.Background()
	first, err := s.Create(ctx, CreateInput{
		SourceInstanceID: "src", SourceDatabase: "app", TargetInstanceID: "tgt", TargetDatabase: "app_copy",
	})
	if err != nil {
		t.Fatalf("首个任务: %v", err)
	}
	// 等首个任务过了建库阶段、进入 dump/回放(此时它正持有 tgt/app_copy 的写锁)。
	deadline := time.Now().Add(3 * time.Second)
	for {
		j, err := s.Get(ctx, first.ID)
		if err != nil {
			t.Fatal(err)
		}
		if j.Phase == "dumping" || j.Phase == "replaying" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("首个任务未进入 dump 阶段: %+v", j)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := s.Create(ctx, CreateInput{
		SourceInstanceID: "tgt", SourceDatabase: "app_copy", TargetInstanceID: "tgt", TargetDatabase: "other",
	}); !errors.Is(err, ErrBusy) {
		t.Fatalf("以正被写入的库为源 err = %v, want ErrBusy", err)
	}
	second, err := s.Create(ctx, CreateInput{
		SourceInstanceID: "src", SourceDatabase: "app", TargetInstanceID: "tgt", TargetDatabase: "other",
	})
	if err != nil {
		t.Fatalf("同源并行复制应放行: %v", err)
	}
	close(gate)
	for _, id := range []string{first.ID, second.ID} {
		if done := waitJob(t, s, id); done.Status != "completed" {
			t.Fatalf("任务 %s 终态 = %s(%s)", id, done.Status, done.Error)
		}
	}
	// 终态落库与 release() 之间有极短窗口:重试到锁可用为止。
	retryUntil := time.Now().Add(3 * time.Second)
	for {
		third, err := s.Create(ctx, CreateInput{
			SourceInstanceID: "tgt", SourceDatabase: "app_copy", TargetInstanceID: "tgt", TargetDatabase: "final",
		})
		if err == nil {
			if done := waitJob(t, s, third.ID); done.Status != "completed" {
				t.Fatalf("任务结束后复制终态 = %s(%s)", done.Status, done.Error)
			}
			return
		}
		if !errors.Is(err, ErrBusy) || time.Now().After(retryUntil) {
			t.Fatalf("任务结束后应可从该库复制: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSyncSameDatabaseGuard 同实例同名的记录(只有数据被异常改动才会出现)不得
// 同步——同步会先清库,等同清空源库自身。
func TestSyncSameDatabaseGuard(t *testing.T) {
	db := storetest.OpenDB(t)
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(
		`INSERT INTO db_copy_jobs (id, source_instance_id, source_database, target_instance_id, target_database, tables, status, phase, error, created_at, finished_at)
		 VALUES ('dbc-same', 'src', 'app', 'src', 'app', '', 'completed', '', '', '2026-01-01T00:00:00Z', '')`); err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleared := false
	s := New(db, newStubDBA(), okSeams(&cleared))
	if _, err := s.Sync(context.Background(), "dbc-same"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("同库同步 err = %v, want ErrInvalidInput", err)
	}
	if cleared {
		t.Fatal("同库同步不得进入清库")
	}
}

// TestOrphanCleanup 重启遗留 running 记录置 failed。
func TestOrphanCleanup(t *testing.T) {
	db := storetest.OpenDB(t)
	t.Cleanup(func() { _ = db.Close() })
	seedJob(t, db, "dbc-orphan", "running", "")
	s := New(db, newStubDBA(), okSeams(nil))
	j, err := s.Get(context.Background(), "dbc-orphan")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if j.Status != "failed" || j.Error == "" {
		t.Fatalf("孤儿记录 = %+v, want failed 且带中断说明", j)
	}
}

// TestDelete 删除记录:running 拒绝;级联按实例清理。
func TestDelete(t *testing.T) {
	db := storetest.OpenDB(t)
	t.Cleanup(func() { _ = db.Close() })
	s := New(db, newStubDBA(), okSeams(nil))
	seedJob(t, db, "dbc-run", "running", "")
	if err := s.Delete(context.Background(), "dbc-run"); !errors.Is(err, ErrBusy) {
		t.Fatalf("Delete running err = %v, want ErrBusy", err)
	}
	seedJob(t, db, "dbc-done", "completed", "")
	if err := s.Delete(context.Background(), "dbc-done"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(context.Background(), "dbc-done"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后 Get err = %v, want ErrNotFound", err)
	}
	seedJob(t, db, "dbc-cascade", "completed", "")
	if err := s.DeleteForInstance(context.Background(), "tgt"); err != nil {
		t.Fatalf("DeleteForInstance: %v", err)
	}
	if _, err := s.Get(context.Background(), "dbc-cascade"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("级联后 Get err = %v, want ErrNotFound", err)
	}
}
