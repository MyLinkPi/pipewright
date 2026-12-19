package projectpurge

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/servicereg"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/target"
)

// ---------- 测试替身 ----------

// fakeProjects 用真实 project.Service 删除(复用其事务清理),Get 直接读 projects 行。
type fakeProjects struct{ db *sql.DB }

func (f fakeProjects) Get(ctx context.Context, id string) (*project.Project, error) {
	var p project.Project
	err := f.db.QueryRowContext(ctx, `SELECT id, name, repo_url FROM projects WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.RepoURL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, project.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (f fakeProjects) Delete(ctx context.Context, id string) error {
	return project.New(f.db, nil, nil).Delete(ctx, id)
}

// fakeRefs 是流水线绑定引用的内存替身(项目 id → refs)。
type fakeRefs struct{ byProject map[string][]string }

func (f fakeRefs) RegServiceRefs(_ context.Context, projectID string) ([]string, error) {
	return f.byProject[projectID], nil
}

func (f fakeRefs) RegServiceRefsByProject(_ context.Context) (map[string][]string, error) {
	return f.byProject, nil
}

// fakeRegistry 是服务注册的内存替身:记录被删服务,并在删除后从列表移除(模拟行已删)。
type fakeRegistry struct {
	services  []servicereg.ServiceWithDomain
	instances map[string][]servicereg.Instance
	deleted   []string
}

func (f *fakeRegistry) ListServices(_ context.Context) ([]servicereg.ServiceWithDomain, error) {
	return f.services, nil
}

func (f *fakeRegistry) ListInstances(_ context.Context, serviceID string) ([]servicereg.Instance, error) {
	return f.instances[serviceID], nil
}

func (f *fakeRegistry) DeleteService(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	out := f.services[:0]
	for _, s := range f.services {
		if s.ID != id {
			out = append(out, s)
		}
	}
	f.services = out
	return nil
}

// fakeTargets 是目标机的内存替身:记录全部命令,支持按机器注入失败、按容器名决定是否存在。
type fakeTargets struct {
	servers          map[string]*target.Server
	existing         map[string]bool
	mounts           map[string]string   // 容器名 → docker inspect .Mounts JSON
	anonymous        map[string]bool     // 卷名 → 挂载时是否未指定源(即 docker rm -v 会删除的匿名卷)
	labels           map[string]bool     // 卷名 → docker volume inspect 返回的 Labels 是否带匿名卷标签
	containerVolumes map[string][]string // 容器名 → 关联卷名(rm -v 时仅删除匿名卷)
	volumes          map[string]bool     // 当前存在的卷名
	vanishOnRm       map[string]bool     // 容器名 → rm 报错且容器恰好消失(模拟阶段一之后被外部删除)
	rmFails          map[string]bool     // 容器名 → rm 报错但容器仍在
	failServer       string
	getErrs          map[string]error // 按机器注入 Get 错误(模拟 DB 瞬时故障,区别于已注销)
	cmds             []string
}

func (f *fakeTargets) Get(_ context.Context, id string) (*target.Server, error) {
	if err := f.getErrs[id]; err != nil {
		return nil, err
	}
	srv, ok := f.servers[id]
	if !ok {
		return nil, target.ErrNotFound
	}
	return srv, nil
}

func (f *fakeTargets) Exec(_ context.Context, serverID string, cmd []string) (*target.ExecResult, error) {
	f.cmds = append(f.cmds, serverID+" "+strings.Join(cmd, " "))
	if f.failServer != "" && serverID == f.failServer {
		return nil, errors.New("ssh 连接失败")
	}
	if len(cmd) >= 2 && cmd[0] == "docker" {
		switch cmd[1] {
		case "ps":
			// 与真实 docker 一致:name filter 按正则匹配容器名。
			re, rerr := regexp.Compile(strings.TrimPrefix(cmd[len(cmd)-1], "name="))
			if rerr != nil {
				return nil, rerr
			}
			for name, exists := range f.existing {
				if exists && re.MatchString(name) {
					return &target.ExecResult{Stdout: "container-id\n", ExitCode: 0}, nil
				}
			}
			return &target.ExecResult{Stdout: "", ExitCode: 0}, nil
		case "inspect":
			name := cmd[len(cmd)-1]
			if mounts, ok := f.mounts[name]; ok {
				return &target.ExecResult{Stdout: mounts, ExitCode: 0}, nil
			}
			return &target.ExecResult{Stdout: "[]\n", ExitCode: 0}, nil
		case "rm":
			name := cmd[len(cmd)-1]
			if f.vanishOnRm[name] {
				// 与真实 docker 一致:容器不存在时 rm 以非零退出并报 No such container。
				f.existing[name] = false
				return &target.ExecResult{
					Stderr: "Error response from daemon: No such container: " + name, ExitCode: 1,
				}, nil
			}
			if f.rmFails[name] {
				return &target.ExecResult{
					Stderr: "Error response from daemon: removal of container " + name + " is already in progress", ExitCode: 1,
				}, nil
			}
			removeVolumes := false
			for _, arg := range cmd[2 : len(cmd)-1] {
				if arg == "-v" {
					removeVolumes = true
				}
			}
			f.existing[name] = false
			if removeVolumes {
				for _, vol := range f.containerVolumes[name] {
					// 与 docker rm -v 语义一致:只删匿名卷,具名卷保留。
					if f.anonymous[vol] {
						delete(f.volumes, vol)
					}
				}
			}
		case "volume":
			if len(cmd) >= 3 && cmd[2] == "inspect" {
				lines := []string{}
				for _, name := range cmd[5:] {
					if f.labels[name] {
						lines = append(lines, `{"com.docker.volume.anonymous":""}`)
					} else {
						lines = append(lines, "{}")
					}
				}
				return &target.ExecResult{Stdout: strings.Join(lines, "\n") + "\n", ExitCode: 0}, nil
			}
			if len(cmd) >= 3 && cmd[2] == "ls" {
				names := []string{}
				for name, exists := range f.volumes {
					if exists {
						names = append(names, name)
					}
				}
				return &target.ExecResult{Stdout: strings.Join(names, "\n") + "\n", ExitCode: 0}, nil
			}
		}
	}
	return &target.ExecResult{Stdout: "", ExitCode: 0}, nil
}

// ---------- fixture ----------

type fixture struct {
	t           *testing.T
	db          *sql.DB
	projA       string // 被删除的项目
	projB       string // 另一个项目(与 A 共用 svc-2)
	svc         *Service
	reg         *fakeRegistry
	tgt         *fakeTargets
	mirrorCalls []string
	gcCalls     int
}

func mustExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", q, err)
	}
	return n
}

func seedProject(t *testing.T, db *sql.DB, name, repoURL string) string {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	credID := uuid.NewString()
	mustExec(t, db,
		`INSERT INTO credentials (id, name, type, scope, ciphertext, masked_value, created_at, updated_at)
		 VALUES (?, 'c', 'git_token', '', X'00', 'm', ?, ?)`, credID, now, now)
	projID := uuid.NewString()
	mustExec(t, db,
		`INSERT INTO projects (id, name, repo_url, default_branch, credential_id, created_at, updated_at)
		 VALUES (?, ?, ?, 'main', ?, ?, ?)`, projID, name, repoURL, credID, now, now)
	return projID
}

// setup 搭一个「项目 A 绑两个服务(svc-1 独占 / svc-2 与项目 B 共用)+ 一次部署历史 + 项目级通知」的场景。
func setup(t *testing.T) *fixture {
	t.Helper()
	db := storetest.OpenDB(t)
	f := &fixture{t: t, db: db}

	f.projA = seedProject(t, db, "shop", "https://g/a.git")
	f.projB = seedProject(t, db, "other", "https://g/b.git")

	// 一次终态运行 + 部署记录 + 日志(部署历史正是旧实现删除失败的触发条件)。
	mustExec(t, db,
		`INSERT INTO pipeline_runs (id, project_id, status, created_at) VALUES ('run-1', ?, 'success', '2026-01-01T00:00:00Z')`,
		f.projA)
	mustExec(t, db,
		`INSERT INTO deploy_targets (id, run_id, server_id, server_name, status, message, started_at)
		 VALUES ('dt-1', 'run-1', 'srv-1', 'web-1', 'success', '', '2026-01-01T00:00:00Z')`)
	mustExec(t, db,
		`INSERT INTO run_logs (id, run_id, seq, ts, stream, step_ordinal, text)
		 VALUES ('log-1', 'run-1', 1, '2026-01-01T00:00:00Z', 'stdout', -1, 'hello')`)

	// 通知:一个渠道 + 项目级路由/模板(应随勾选清理)+ 全局路由/模板(绝不能动)。
	mustExec(t, db,
		`INSERT INTO notification_channels (id, name, type, enabled, config_json, created_at, updated_at)
		 VALUES ('ch-1', 'feishu', 'webhook', 1, '{}', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	mustExec(t, db,
		`INSERT INTO notification_routes (id, project_id, event, channel_id, enabled, created_at)
		 VALUES ('route-proj', ?, 'build_failed', 'ch-1', 1, '2026-01-01T00:00:00Z')`, f.projA)
	mustExec(t, db,
		`INSERT INTO notification_routes (id, project_id, event, channel_id, enabled, created_at)
		 VALUES ('route-global', NULL, 'build_failed', 'ch-1', 1, '2026-01-01T00:00:00Z')`)
	mustExec(t, db,
		`INSERT INTO notification_templates (id, project_id, event, channel_id, title_template, body_template, created_at)
		 VALUES ('tpl-proj', ?, 'build_failed', NULL, 't', 'b', '2026-01-01T00:00:00Z')`, f.projA)
	mustExec(t, db,
		`INSERT INTO notification_templates (id, project_id, event, channel_id, title_template, body_template, created_at)
		 VALUES ('tpl-global', NULL, 'build_failed', NULL, 't', 'b', '2026-01-01T00:00:00Z')`)

	f.reg = &fakeRegistry{
		services: []servicereg.ServiceWithDomain{
			{RegisteredService: servicereg.RegisteredService{ID: "svc-1", Name: "shop"}, BaseDomain: "example.com"},
			{RegisteredService: servicereg.RegisteredService{ID: "svc-2", Name: "api"}, BaseDomain: "example.com"},
		},
		instances: map[string][]servicereg.Instance{
			"svc-1": {
				{ID: "i-1", ServiceID: "svc-1", ServerID: "srv-1", Container: "web-1"},
				{ID: "i-2", ServiceID: "svc-1", ServerID: "", Container: "legacy-c"}, // 遗留行:无法定位
				{ID: "i-3", ServiceID: "svc-1", ServerID: "srv-1", Container: ""},    // 非容器实例
			},
			"svc-2": {
				{ID: "i-4", ServiceID: "svc-2", ServerID: "srv-2", Container: "api-1"},
			},
		},
	}
	f.tgt = &fakeTargets{
		servers: map[string]*target.Server{
			"srv-1": {ID: "srv-1", Name: "web-1"},
			"srv-2": {ID: "srv-2", Name: "web-2"},
		},
		existing: map[string]bool{"web-1": true, "api-1": true},
	}

	f.svc = New(Deps{
		DB:        db,
		Projects:  fakeProjects{db: db},
		Pipelines: fakeRefs{byProject: map[string][]string{f.projA: {"svc-1", "svc-2"}, f.projB: {"svc-2"}}},
		Registry:  f.reg,
		Targets:   f.tgt,
		Mirror: func(_ context.Context, repoURL string) {
			f.mirrorCalls = append(f.mirrorCalls, repoURL)
		},
		GC: func(_ context.Context) (int, error) {
			f.gcCalls++
			return 3, nil
		},
	})
	return f
}

// ---------- 测试 ----------

// TestPreview 验证影响预览:必清项计数、独占/共用服务判定、仅独占服务的容器可定位、无法定位的实例给 warning。
func TestPreview(t *testing.T) {
	f := setup(t)
	pv, err := f.svc.Preview(context.Background(), f.projA)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if pv.ProjectName != "shop" {
		t.Fatalf("projectName = %q, want shop", pv.ProjectName)
	}
	if pv.Platform.Runs != 1 || pv.Platform.DeployTargets != 1 || pv.Platform.RunLogs != 1 {
		t.Fatalf("平台计数不对: %+v", pv.Platform)
	}
	if pv.Platform.Routes != 1 || pv.Platform.Templates != 1 {
		t.Fatalf("通知计数不对: %+v", pv.Platform)
	}
	if len(pv.Services) != 2 {
		t.Fatalf("应解析出 2 个服务, got %d: %+v", len(pv.Services), pv.Services)
	}
	byID := map[string]ServiceImpact{}
	for _, s := range pv.Services {
		byID[s.ID] = s
	}
	if !byID["svc-1"].Exclusive {
		t.Fatalf("svc-1 应为独占: %+v", byID["svc-1"])
	}
	if byID["svc-2"].Exclusive {
		t.Fatalf("svc-2 被项目 B 引用,不应为独占: %+v", byID["svc-2"])
	}
	if len(byID["svc-2"].ReferencedBy) != 1 || byID["svc-2"].ReferencedBy[0].Name != "other" {
		t.Fatalf("svc-2 应列出引用方项目 other: %+v", byID["svc-2"].ReferencedBy)
	}
	if byID["svc-1"].FQDN != "shop.example.com" {
		t.Fatalf("svc-1 FQDN = %q", byID["svc-1"].FQDN)
	}
	if len(pv.Containers) != 1 || pv.Containers[0].Container != "web-1" || pv.Containers[0].ServerName != "web-1" {
		t.Fatalf("只应列出独占服务的可定位容器 web-1: %+v", pv.Containers)
	}
	if len(pv.Warnings) < 2 {
		t.Fatalf("应至少给出 2 条无法定位/非容器 warning: %+v", pv.Warnings)
	}
	if pv.RepoMirror.Shared {
		t.Fatalf("repo_url 未被其它项目共用,不应标 Shared")
	}
}

// TestExecuteDefaultOptionsOnlyDeletesPlatformData 验证全不勾选时只删平台数据:
// 服务、容器、项目级通知、镜像、制品全部保持原样。
func TestExecuteDefaultOptionsOnlyDeletesPlatformData(t *testing.T) {
	f := setup(t)
	mustExec(t, f.db,
		`INSERT INTO pipeline_configs (project_id, spec_json, spec_yaml, status, created_at, updated_at)
		 VALUES (?, '{}', '', 'draft', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`, f.projA)
	res, err := f.svc.Execute(context.Background(), f.projA, Options{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM projects WHERE id = ?`, f.projA); n != 0 {
		t.Fatalf("项目应已删除")
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM deploy_targets WHERE run_id = 'run-1'`); n != 0 {
		t.Fatalf("部署记录应随项目清理")
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM run_logs WHERE run_id = 'run-1'`); n != 0 {
		t.Fatalf("运行日志应随项目清理")
	}
	if len(f.reg.deleted) != 0 {
		t.Fatalf("未勾选服务清理,不应删服务: %v", f.reg.deleted)
	}
	if len(f.tgt.cmds) != 0 {
		t.Fatalf("未勾选容器清理,不应向目标机发命令: %v", f.tgt.cmds)
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM notification_routes WHERE project_id = ?`, f.projA); n != 1 {
		t.Fatalf("未勾选通知清理,项目级路由应保留")
	}
	if len(f.mirrorCalls) != 0 || f.gcCalls != 0 {
		t.Fatalf("未勾选镜像/制品,不应触发: mirror=%v gc=%d", f.mirrorCalls, f.gcCalls)
	}
	if res.Cleaned.PipelineConfigs != 1 || res.Cleaned.Runs != 1 || res.Cleaned.DeployTargets != 1 {
		t.Fatalf("结果明细应回填平台计数: %+v", res.Cleaned)
	}
}

// TestExecuteDeletesExclusiveServiceAndContainers 验证勾选服务+容器:独占服务被删、其容器被删,
// 共用服务被跳过并在结果中说明(不删服务、也不删它的容器)。
func TestExecuteDeletesExclusiveServiceAndContainers(t *testing.T) {
	f := setup(t)
	res, err := f.svc.Execute(context.Background(), f.projA, Options{Services: true, Containers: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(f.reg.deleted) != 1 || f.reg.deleted[0] != "svc-1" {
		t.Fatalf("只应删除独占服务 svc-1, got %v", f.reg.deleted)
	}
	joined := strings.Join(f.tgt.cmds, "\n")
	if !strings.Contains(joined, "srv-1 docker rm -f web-1") {
		t.Fatalf("应删除 srv-1 上的 web-1, cmds = %v", f.tgt.cmds)
	}
	if strings.Contains(joined, "api-1") {
		t.Fatalf("共用服务的容器不应清理, cmds = %v", f.tgt.cmds)
	}
	if len(res.Cleaned.Services) != 1 || res.Cleaned.Services[0] != "shop.example.com" {
		t.Fatalf("已删服务明细不对: %+v", res.Cleaned.Services)
	}
	if len(res.Cleaned.Containers) != 1 || !res.Cleaned.Containers[0].Removed {
		t.Fatalf("容器结果不对: %+v", res.Cleaned.Containers)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Kind != "service" || res.Skipped[0].ID != "svc-2" {
		t.Fatalf("应跳过共用服务 svc-2: %+v", res.Skipped)
	}
	if len(res.Skipped[0].ReferencedBy) != 1 || res.Skipped[0].ReferencedBy[0].Name != "other" {
		t.Fatalf("跳过原因应列出引用方项目: %+v", res.Skipped[0])
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM projects WHERE id = ?`, f.projA); n != 0 {
		t.Fatalf("项目应已删除")
	}
}

// TestExecuteAbortsOnContainerFailure 验证容器清理失败即中止:平台数据与服务都不动(可重试)。
func TestExecuteAbortsOnContainerFailure(t *testing.T) {
	f := setup(t)
	f.tgt.failServer = "srv-1"

	_, err := f.svc.Execute(context.Background(), f.projA, Options{Services: true, Containers: true})
	if !errors.Is(err, ErrContainerCleanupFailed) {
		t.Fatalf("err = %v, want ErrContainerCleanupFailed", err)
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM projects WHERE id = ?`, f.projA); n != 1 {
		t.Fatalf("容器清理失败时项目必须仍在")
	}
	if len(f.reg.deleted) != 0 {
		t.Fatalf("容器清理失败时不应删服务: %v", f.reg.deleted)
	}
}

// TestExecuteRejectsContainersWithoutServices 验证勾了容器却没勾服务被拒(网关会指向已删端点)。
func TestExecuteRejectsContainersWithoutServices(t *testing.T) {
	f := setup(t)
	if _, err := f.svc.Execute(context.Background(), f.projA, Options{Containers: true}); !errors.Is(err, ErrInvalidOptions) {
		t.Fatalf("err = %v, want ErrInvalidOptions", err)
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM projects WHERE id = ?`, f.projA); n != 1 {
		t.Fatalf("非法选项不应删除项目")
	}
}

// TestExecuteAnonymousVolumesAddsRmVolumesFlag 验证勾选匿名卷清理时容器删除带 -v
// (只清匿名卷;具名卷由 docker 语义保留),且在结果中标记已清理。
func TestExecuteAnonymousVolumesAddsRmVolumesFlag(t *testing.T) {
	f := setup(t)
	f.tgt.mounts = map[string]string{
		"web-1": `[{"Type":"volume","Name":"anon-a"},{"Type":"volume","Name":"pw-web-1__data"},{"Type":"bind","Name":"","Source":"/tmp","Destination":"/tmp"}]`,
	}
	f.tgt.anonymous = map[string]bool{"anon-a": true}
	f.tgt.labels = map[string]bool{"anon-a": true}
	f.tgt.containerVolumes = map[string][]string{"web-1": {"anon-a", "pw-web-1__data"}}
	f.tgt.volumes = map[string]bool{"anon-a": true, "pw-web-1__data": true}
	res, err := f.svc.Execute(context.Background(), f.projA, Options{
		Services: true, Containers: true, AnonymousVolumes: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	joined := strings.Join(f.tgt.cmds, "\n")
	if !strings.Contains(joined, "srv-1 docker rm -f -v web-1") {
		t.Fatalf("勾选匿名卷清理应执行 docker rm -f -v web-1, cmds = %v", f.tgt.cmds)
	}
	// 存在性只在阶段一探测一次:阶段二直接据此删除,不再重复 docker ps。
	if n := strings.Count(joined, "srv-1 docker ps -aq"); n != 1 {
		t.Fatalf("每个容器应只探测一次存在性, got %d 次, cmds = %v", n, f.tgt.cmds)
	}
	if !res.Cleaned.AnonymousVolumesCleaned || !res.Cleaned.AnonymousVolumesRequested {
		t.Fatalf("成功删除容器且勾选匿名卷清理时应标记已清理: %+v", res.Cleaned)
	}
	if len(res.Cleaned.AnonymousVolumes) != 1 || res.Cleaned.AnonymousVolumes[0].Volume != "anon-a" || !res.Cleaned.AnonymousVolumes[0].Removed {
		t.Fatalf("回执应只列出并确认删除匿名卷 anon-a: %+v", res.Cleaned.AnonymousVolumes)
	}
	if !f.tgt.volumes["pw-web-1__data"] {
		t.Fatalf("具名卷必须保留: %v", f.tgt.volumes)
	}
	if !strings.Contains(joined, "docker inspect --format {{json .Mounts}} web-1") ||
		!strings.Contains(joined, "docker volume inspect --format {{json .Labels}} anon-a pw-web-1__data") {
		t.Fatalf("应先采集容器匿名卷再删除, cmds = %v", f.tgt.cmds)
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM projects WHERE id = ?`, f.projA); n != 0 {
		t.Fatalf("项目应已删除")
	}
}

// TestExecuteAnonymousVolumesWithoutContainersRejected 验证勾匿名卷清理却没勾容器清理被拒:
// 匿名卷清理依附于容器删除,不能单独执行。
func TestExecuteAnonymousVolumesWithoutContainersRejected(t *testing.T) {
	f := setup(t)
	for _, opt := range []Options{
		{AnonymousVolumes: true},
		{Services: true, AnonymousVolumes: true},
	} {
		if _, err := f.svc.Execute(context.Background(), f.projA, opt); !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("opt %+v err = %v, want ErrInvalidOptions", opt, err)
		}
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM projects WHERE id = ?`, f.projA); n != 1 {
		t.Fatalf("非法选项不应删除项目")
	}
	if len(f.tgt.cmds) != 0 || len(f.reg.deleted) != 0 {
		t.Fatalf("非法选项不应动目标机或服务: cmds=%v deleted=%v", f.tgt.cmds, f.reg.deleted)
	}
}

// TestExecuteContainersOnlyKeepsRmFlagsWithoutVolumes 验证未勾匿名卷清理时命令不带 -v
// (具名卷与匿名卷都保留),结果也不报 AnonymousVolumesCleaned。
func TestExecuteContainersOnlyKeepsRmFlagsWithoutVolumes(t *testing.T) {
	f := setup(t)
	res, err := f.svc.Execute(context.Background(), f.projA, Options{Services: true, Containers: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	joined := strings.Join(f.tgt.cmds, "\n")
	if !strings.Contains(joined, "srv-1 docker rm -f web-1") || strings.Contains(joined, "docker rm -f -v") {
		t.Fatalf("未勾匿名卷清理时不应带 -v, cmds = %v", f.tgt.cmds)
	}
	if res.Cleaned.AnonymousVolumesCleaned {
		t.Fatalf("未勾匿名卷清理不应标记 AnonymousVolumesCleaned: %+v", res.Cleaned)
	}
}

// TestExecuteAnonymousVolumesContainerAlreadyGoneNotCleaned 验证容器已不存在时幂等通过,
// 不误报匿名卷已清理。
func TestExecuteAnonymousVolumesContainerAlreadyGoneNotCleaned(t *testing.T) {
	f := setup(t)
	f.tgt.existing = map[string]bool{}
	res, err := f.svc.Execute(context.Background(), f.projA, Options{
		Services: true, Containers: true, AnonymousVolumes: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Cleaned.AnonymousVolumesCleaned {
		t.Fatalf("容器已不存在时不应标记 AnonymousVolumesCleaned: %+v", res.Cleaned)
	}
	if strings.Contains(strings.Join(f.tgt.cmds, "\n"), "docker rm") {
		t.Fatalf("容器已不存在时不应发删除命令: %v", f.tgt.cmds)
	}
	if strings.Contains(strings.Join(f.tgt.cmds, "\n"), "docker inspect") {
		t.Fatalf("容器已不存在时不应再 inspect 匿名卷: %v", f.tgt.cmds)
	}
	if !res.Cleaned.AnonymousVolumesRequested || len(res.Cleaned.AnonymousVolumes) != 0 {
		t.Fatalf("容器已不存在时回执应为空列表且 Requested=true: %+v", res.Cleaned)
	}
	goneWarned := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "web-1") && strings.Contains(w, "已不存在") {
			goneWarned = true
			break
		}
	}
	if !goneWarned {
		t.Fatalf("容器已不存在、匿名卷无法定位时应给出明确告警: %+v", res.Warnings)
	}
}

// TestExecuteAnonymousVolumesNoneFound 验证容器只有具名卷 / 绑定挂载时,
// 回执明确说明未发现匿名卷,而不是含糊的「如有」。
func TestExecuteAnonymousVolumesNoneFound(t *testing.T) {
	f := setup(t)
	f.tgt.mounts = map[string]string{
		"web-1": `[{"Type":"volume","Name":"pw-web-1__data"},{"Type":"bind","Name":"","Source":"/tmp","Destination":"/tmp"}]`,
	}
	f.tgt.containerVolumes = map[string][]string{"web-1": {"pw-web-1__data"}}
	f.tgt.volumes = map[string]bool{"pw-web-1__data": true}
	res, err := f.svc.Execute(context.Background(), f.projA, Options{
		Services: true, Containers: true, AnonymousVolumes: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !res.Cleaned.AnonymousVolumesRequested || len(res.Cleaned.AnonymousVolumes) != 0 {
		t.Fatalf("不应误报匿名卷: %+v", res.Cleaned)
	}
	if res.Cleaned.AnonymousVolumesCleaned {
		t.Fatalf("没有匿名卷时不应标记已清理: %+v", res.Cleaned)
	}
	if !f.tgt.volumes["pw-web-1__data"] {
		t.Fatalf("具名卷必须保留: %v", f.tgt.volumes)
	}
}

// TestExecuteAnonymousVolumesDetectsLegacyUnlabeledVolumes 验证 Engine 23.0 之前创建、没有匿名卷标签的
// 匿名卷也能靠「Docker 自动生成的 64 位十六进制 ID」识别,不再漏报(docker rm -v 照样会删它);
// 同时验证误判方向是安全的:用户手工起的 64 位十六进制卷名虽会被列出,但 rm -v 不会删它,复核后如实标为未删除。
func TestExecuteAnonymousVolumesDetectsLegacyUnlabeledVolumes(t *testing.T) {
	f := setup(t)
	legacyID := strings.Repeat("ab", 32)                 // 旧引擎创建的匿名卷:64 位十六进制 ID,无标签
	userNamedID := strings.Repeat("0123456789abcdef", 4) // 恰好也是 64 位十六进制的用户命名卷
	f.tgt.mounts = map[string]string{
		"web-1": `[{"Type":"volume","Name":"` + legacyID + `"},{"Type":"volume","Name":"` + userNamedID + `"}]`,
	}
	f.tgt.anonymous = map[string]bool{legacyID: true} // 没有设置 labels:模拟无标签的旧匿名卷
	f.tgt.containerVolumes = map[string][]string{"web-1": {legacyID, userNamedID}}
	f.tgt.volumes = map[string]bool{legacyID: true, userNamedID: true}

	res, err := f.svc.Execute(context.Background(), f.projA, Options{
		Services: true, Containers: true, AnonymousVolumes: true,
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(res.Cleaned.AnonymousVolumes) != 2 {
		t.Fatalf("无标签的旧匿名卷与 64 位十六进制命名卷都应列入回执: %+v", res.Cleaned.AnonymousVolumes)
	}
	removed := map[string]bool{}
	for _, v := range res.Cleaned.AnonymousVolumes {
		removed[v.Volume] = v.Removed
	}
	if !removed[legacyID] {
		t.Fatalf("无标签的旧匿名卷应被识别并确认删除: %+v", res.Cleaned.AnonymousVolumes)
	}
	if removed[userNamedID] || !f.tgt.volumes[userNamedID] {
		t.Fatalf("用户命名的卷不会被 rm -v 删除,复核应标为未删除且卷仍在: %+v volumes=%v", res.Cleaned.AnonymousVolumes, f.tgt.volumes)
	}
	if f.tgt.volumes[legacyID] {
		t.Fatalf("无标签的旧匿名卷应已被 rm -v 删除: %v", f.tgt.volumes)
	}
	if strings.Contains(strings.Join(f.tgt.cmds, "\n"), "docker volume inspect") {
		t.Fatalf("两个卷都是自动生成 ID 形态,无需再查标签: %v", f.tgt.cmds)
	}
}

// TestExecuteContainerVanishesBeforeRemovalIsIdempotent 验证阶段一确认存在、删除前恰好消失的容器
// (--rm 容器退出 / 外部删除)按幂等通过:不阻断项目删除,回执如实标注「已不存在」并附告警。
func TestExecuteContainerVanishesBeforeRemovalIsIdempotent(t *testing.T) {
	f := setup(t)
	f.tgt.vanishOnRm = map[string]bool{"web-1": true}

	res, err := f.svc.Execute(context.Background(), f.projA, Options{Services: true, Containers: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(res.Cleaned.Containers) != 1 || res.Cleaned.Containers[0].Removed {
		t.Fatalf("容器在删除前消失应记 Removed=false(不是本次删掉的): %+v", res.Cleaned.Containers)
	}
	vanishWarned := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "web-1") && strings.Contains(w, "已不在目标机") {
			vanishWarned = true
			break
		}
	}
	if !vanishWarned {
		t.Fatalf("容器在删除前消失应给出告警: %+v", res.Warnings)
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM projects WHERE id = ?`, f.projA); n != 0 {
		t.Fatalf("容器已消失不应阻断项目删除")
	}
	if len(f.reg.deleted) != 1 || f.reg.deleted[0] != "svc-1" {
		t.Fatalf("容器已消失不应阻断服务清理: %v", f.reg.deleted)
	}
}

// TestExecuteAbortsWhenContainerRemovalFails 验证 rm 报错且容器仍在时阻断整次删除
// (平台数据与服务都不动,可重试),不会被误当成「容器已消失」放行。
func TestExecuteAbortsWhenContainerRemovalFails(t *testing.T) {
	f := setup(t)
	f.tgt.rmFails = map[string]bool{"web-1": true}

	_, err := f.svc.Execute(context.Background(), f.projA, Options{Services: true, Containers: true})
	if !errors.Is(err, ErrContainerCleanupFailed) {
		t.Fatalf("err = %v, want ErrContainerCleanupFailed", err)
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM projects WHERE id = ?`, f.projA); n != 1 {
		t.Fatalf("容器删除失败时项目必须仍在")
	}
	if len(f.reg.deleted) != 0 {
		t.Fatalf("容器删除失败时不应删服务: %v", f.reg.deleted)
	}
}

// TestExecuteDeletesProjectNotificationsKeepsGlobal 验证通知清理只删项目级,全局行保留。
func TestExecuteDeletesProjectNotificationsKeepsGlobal(t *testing.T) {
	f := setup(t)
	res, err := f.svc.Execute(context.Background(), f.projA, Options{Notifications: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Cleaned.Routes != 1 || res.Cleaned.Templates != 1 {
		t.Fatalf("应各删 1 行: %+v", res.Cleaned)
	}
	if len(res.Cleaned.NotificationItems) != 2 {
		t.Fatalf("回执应列出 2 条通知明细: %+v", res.Cleaned.NotificationItems)
	}
	byID := map[string]NotificationItem{}
	for _, it := range res.Cleaned.NotificationItems {
		byID[it.ID] = it
	}
	if r := byID["route-proj"]; r.Kind != "route" || r.Event != "build_failed" || r.ChannelID != "ch-1" || r.ChannelName != "feishu" {
		t.Fatalf("通知路由回执不对: %+v", r)
	}
	if tp := byID["tpl-proj"]; tp.Kind != "template" || tp.Event != "build_failed" {
		t.Fatalf("通知模板回执不对: %+v", tp)
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM notification_routes WHERE project_id IS NULL`); n != 1 {
		t.Fatalf("全局路由必须保留")
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM notification_templates WHERE project_id IS NULL`); n != 1 {
		t.Fatalf("全局模板必须保留")
	}
}

// TestExecuteMirrorAndArtifactsBestEffort 验证镜像回收与制品 GC 被触发并回填明细。
func TestExecuteMirrorAndArtifactsBestEffort(t *testing.T) {
	f := setup(t)
	res, err := f.svc.Execute(context.Background(), f.projA, Options{RepoMirror: true, Artifacts: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(f.mirrorCalls) != 1 || f.mirrorCalls[0] != "https://g/a.git" {
		t.Fatalf("镜像回收应按 repo_url 触发一次: %v", f.mirrorCalls)
	}
	if !res.Cleaned.MirrorRemoved || f.gcCalls != 1 || res.Cleaned.GCRemoved != 3 {
		t.Fatalf("镜像/制品明细不对: %+v (gcCalls=%d)", res.Cleaned, f.gcCalls)
	}
}

// TestExecuteRejectsActiveRuns 验证有进行中运行的项目在动远端之前就被拒绝。
func TestExecuteRejectsActiveRuns(t *testing.T) {
	f := setup(t)
	mustExec(t, f.db, `UPDATE pipeline_runs SET status = 'running' WHERE id = 'run-1'`)

	_, err := f.svc.Execute(context.Background(), f.projA, Options{Services: true, Containers: true})
	if !errors.Is(err, project.ErrProjectHasActiveRuns) {
		t.Fatalf("err = %v, want ErrProjectHasActiveRuns", err)
	}
	if len(f.tgt.cmds) != 0 {
		t.Fatalf("有活跃运行不应动目标机: %v", f.tgt.cmds)
	}
}

// TestExecuteContainerAlreadyGoneIsIdempotent 验证目标机上容器已不存在时视为已清理(不报错)。
func TestExecuteContainerAlreadyGoneIsIdempotent(t *testing.T) {
	f := setup(t)
	f.tgt.existing = map[string]bool{}

	res, err := f.svc.Execute(context.Background(), f.projA, Options{Services: true, Containers: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(res.Cleaned.Containers) != 1 || res.Cleaned.Containers[0].Removed {
		t.Fatalf("容器已不存在应记 Removed=false: %+v", res.Cleaned.Containers)
	}
	if strings.Contains(strings.Join(f.tgt.cmds, "\n"), "docker rm -f") {
		t.Fatalf("容器不存在时不应发删除命令: %v", f.tgt.cmds)
	}
}

// TestExecuteSkipsContainerOnMissingServer 验证目标机已注销时跳过该容器(warning 级,不阻断)。
func TestExecuteSkipsContainerOnMissingServer(t *testing.T) {
	f := setup(t)
	delete(f.tgt.servers, "srv-1")

	res, err := f.svc.Execute(context.Background(), f.projA, Options{Services: true, Containers: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	found := false
	for _, sk := range res.Skipped {
		if sk.Kind == "container" && sk.Reason == "server_not_found" {
			found = true
		}
	}
	if !found {
		t.Fatalf("应跳过服务器已注销的容器: %+v", res.Skipped)
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM projects WHERE id = ?`, f.projA); n != 0 {
		t.Fatalf("项目应已删除")
	}
}

// TestPreviewUnknownProject 验证未知项目返回 project.ErrNotFound(映射 404)。
func TestPreviewUnknownProject(t *testing.T) {
	f := setup(t)
	if _, err := f.svc.Preview(context.Background(), "nope"); !errors.Is(err, project.ErrNotFound) {
		t.Fatalf("err = %v, want project.ErrNotFound", err)
	}
}

// TestExecuteAbortsOnServerLookupError 验证查询目标机出错(非「已注销」,如 DB 瞬时故障)时
// 按失败阻断:绝不能当 server_not_found 跳过后继续删服务/项目(容器会从此无法定位)。
func TestExecuteAbortsOnServerLookupError(t *testing.T) {
	f := setup(t)
	f.tgt.getErrs = map[string]error{"srv-1": errors.New("database is locked")}

	_, err := f.svc.Execute(context.Background(), f.projA, Options{Services: true, Containers: true})
	if !errors.Is(err, ErrContainerCleanupFailed) {
		t.Fatalf("err = %v, want ErrContainerCleanupFailed", err)
	}
	if n := count(t, f.db, `SELECT COUNT(1) FROM projects WHERE id = ?`, f.projA); n != 1 {
		t.Fatalf("查询目标机失败时项目必须仍在")
	}
	if len(f.reg.deleted) != 0 {
		t.Fatalf("查询目标机失败时不应删服务: %v", f.reg.deleted)
	}
}

// TestExecuteContainerNameWithDotMatchesExactly 验证含 "." 的容器名按精确名匹配:
// 目标容器已不存在而形近容器(appXv1)存在时,不得误判存在并发 rm(幂等语义)。
func TestExecuteContainerNameWithDotMatchesExactly(t *testing.T) {
	f := setup(t)
	f.reg.instances["svc-1"][0].Container = "app.v1"
	f.tgt.existing = map[string]bool{"appXv1": true} // 形近容器,正则 "." 通配会误命中

	res, err := f.svc.Execute(context.Background(), f.projA, Options{Services: true, Containers: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(strings.Join(f.tgt.cmds, "\n"), "docker rm -f") {
		t.Fatalf("精确容器不存在时不应发删除命令: %v", f.tgt.cmds)
	}
	if len(res.Cleaned.Containers) != 1 || res.Cleaned.Containers[0].Removed {
		t.Fatalf("应记 Removed=false(幂等通过): %+v", res.Cleaned.Containers)
	}
}

// TestExecuteMirrorSharedNotReportedRemoved 验证镜像被其它项目共用时,结果不误报「已回收」
// (cleaner 对共用 repo_url 实际不删镜像)。
func TestExecuteMirrorSharedNotReportedRemoved(t *testing.T) {
	f := setup(t)
	mustExec(t, f.db, `UPDATE projects SET repo_url = 'https://g/a.git' WHERE id = ?`, f.projB)

	res, err := f.svc.Execute(context.Background(), f.projA, Options{RepoMirror: true})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Cleaned.MirrorRemoved {
		t.Fatalf("共用镜像不应回报 MirrorRemoved=true: %+v", res.Cleaned)
	}
}
