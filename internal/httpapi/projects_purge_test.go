package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/identity"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/projectpurge"
	"github.com/huangchengsir/pipewright/internal/servicereg"
	"github.com/huangchengsir/pipewright/internal/target"
	"github.com/huangchengsir/pipewright/internal/vault"
)

// ---------- 清理编排的窄接口替身 ----------

type purgeRegistryStub struct {
	services  []servicereg.ServiceWithDomain
	instances map[string][]servicereg.Instance
	deleted   []string
}

func (s *purgeRegistryStub) ListServices(_ context.Context) ([]servicereg.ServiceWithDomain, error) {
	return s.services, nil
}

func (s *purgeRegistryStub) ListInstances(_ context.Context, serviceID string) ([]servicereg.Instance, error) {
	return s.instances[serviceID], nil
}

func (s *purgeRegistryStub) DeleteService(_ context.Context, id string) error {
	s.deleted = append(s.deleted, id)
	out := s.services[:0]
	for _, svc := range s.services {
		if svc.ID != id {
			out = append(out, svc)
		}
	}
	s.services = out
	return nil
}

type purgeTargetsStub struct {
	servers          map[string]*target.Server
	existing         map[string]bool
	mounts           map[string]string   // 容器名 → docker inspect .Mounts JSON
	anonymous        map[string]bool     // 卷名 → 挂载时是否未指定源(即 docker rm -v 会删除的匿名卷)
	labels           map[string]bool     // 卷名 → docker volume inspect 返回的 Labels 是否带匿名卷标签
	containerVolumes map[string][]string // 容器名 → 关联卷名(rm -v 时仅删除匿名卷)
	volumes          map[string]bool     // 当前存在的卷名
	fail             bool
	cmds             []string
}

func (s *purgeTargetsStub) Get(_ context.Context, id string) (*target.Server, error) {
	srv, ok := s.servers[id]
	if !ok {
		return nil, target.ErrNotFound
	}
	return srv, nil
}

func (s *purgeTargetsStub) Exec(_ context.Context, serverID string, cmd []string) (*target.ExecResult, error) {
	s.cmds = append(s.cmds, serverID+" "+strings.Join(cmd, " "))
	if s.fail {
		return nil, target.ErrUnreachable
	}
	if len(cmd) >= 2 && cmd[0] == "docker" {
		switch cmd[1] {
		case "ps":
			name := strings.TrimSuffix(strings.TrimPrefix(cmd[len(cmd)-1], "name=^"), "$")
			if s.existing[name] {
				return &target.ExecResult{Stdout: "cid\n", ExitCode: 0}, nil
			}
		case "inspect":
			name := cmd[len(cmd)-1]
			if mounts, ok := s.mounts[name]; ok {
				return &target.ExecResult{Stdout: mounts, ExitCode: 0}, nil
			}
			return &target.ExecResult{Stdout: "[]\n", ExitCode: 0}, nil
		case "rm":
			name := cmd[len(cmd)-1]
			removeVolumes := false
			for _, arg := range cmd[2 : len(cmd)-1] {
				if arg == "-v" {
					removeVolumes = true
				}
			}
			s.existing[name] = false
			if removeVolumes {
				for _, vol := range s.containerVolumes[name] {
					// 与 docker rm -v 语义一致:只删匿名卷,具名卷保留。
					if s.anonymous[vol] {
						delete(s.volumes, vol)
					}
				}
			}
		case "volume":
			if len(cmd) >= 3 && cmd[2] == "inspect" {
				lines := []string{}
				for _, name := range cmd[5:] {
					if s.labels[name] {
						lines = append(lines, `{"com.docker.volume.anonymous":""}`)
					} else {
						lines = append(lines, "{}")
					}
				}
				return &target.ExecResult{Stdout: strings.Join(lines, "\n") + "\n", ExitCode: 0}, nil
			}
			if len(cmd) >= 3 && cmd[2] == "ls" {
				names := []string{}
				for name, exists := range s.volumes {
					if exists {
						names = append(names, name)
					}
				}
				return &target.ExecResult{Stdout: strings.Join(names, "\n") + "\n", ExitCode: 0}, nil
			}
		}
	}
	return &target.ExecResult{ExitCode: 0}, nil
}

// ---------- fixture ----------

type purgeFixture struct {
	srv    *httptest.Server
	client *http.Client
	csrf   string
	db     *sql.DB
	projID string
	reg    *purgeRegistryStub
	tgt    *purgeTargetsStub
}

// setupPurgeServer 起一个带 project + pipeline + projectpurge 的测试 server,并种好:
// 一个项目(绑定独占服务 svc-1)+ 一次终态运行 + 部署记录 + 项目级通知路由。
func setupPurgeServer(t *testing.T) *purgeFixture {
	t.Helper()
	st := testStoreAuth(t)
	svc := auth.NewService(st.DB, nil)
	if err := svc.Bootstrap("admin", "testpass", ""); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	v := vault.New(st.DB, testMasterKey())
	psvc := project.New(st.DB, v, stubProber{branch: "main"})
	pipes := pipeline.New(st.DB)

	f := &purgeFixture{db: st.DB, projID: "proj-1"}
	f.reg = &purgeRegistryStub{
		services: []servicereg.ServiceWithDomain{
			{RegisteredService: servicereg.RegisteredService{ID: "svc-1", Name: "shop"}, BaseDomain: "example.com"},
		},
		instances: map[string][]servicereg.Instance{
			"svc-1": {{ID: "i-1", ServiceID: "svc-1", ServerID: "srv-1", Container: "web-1"}},
		},
	}
	f.tgt = &purgeTargetsStub{
		servers:  map[string]*target.Server{"srv-1": {ID: "srv-1", Name: "web-1"}},
		existing: map[string]bool{"web-1": true},
		mounts: map[string]string{
			"web-1": `[{"Type":"volume","Name":"anon-1"},{"Type":"volume","Name":"pw-web-1__data"}]`,
		},
		anonymous:        map[string]bool{"anon-1": true},
		labels:           map[string]bool{"anon-1": true},
		containerVolumes: map[string][]string{"web-1": {"anon-1", "pw-web-1__data"}},
		volumes:          map[string]bool{"anon-1": true, "pw-web-1__data": true},
	}

	purge := projectpurge.New(projectpurge.Deps{
		DB:        st.DB,
		Projects:  psvc,
		Pipelines: pipes,
		Registry:  f.reg,
		Targets:   f.tgt,
	})
	f.srv = httptest.NewServer(New(testWebFSAuth(), svc,
		WithVault(v), WithProjects(psvc), WithPipelines(pipes), WithProjectPurge(purge)))
	t.Cleanup(f.srv.Close)
	f.client = newTestClient(t)
	f.csrf = loginWithClient(t, f.client, f.srv.URL)

	now := "2026-01-01T00:00:00Z"
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := st.DB.Exec(q, args...); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	exec(`INSERT INTO credentials (id, name, type, scope, ciphertext, masked_value, created_at, updated_at)
	      VALUES ('cred-1', 'c', 'git_token', '', X'00', 'm', ?, ?)`, now, now)
	exec(`INSERT INTO projects (id, name, repo_url, default_branch, credential_id, created_at, updated_at)
	      VALUES (?, 'shop', 'https://g/a.git', 'main', 'cred-1', ?, ?)`, f.projID, now, now)
	// 流水线部署节点绑定服务 svc-1(决定服务归属)。
	exec(`INSERT INTO pipeline_configs (project_id, spec_json, spec_yaml, status, created_at, updated_at)
	      VALUES (?, ?, '', 'draft', ?, ?)`,
		f.projID,
		`{"stages":[{"id":"s1","name":"源","kind":"source","jobs":[{"id":"j1","name":"src","type":"git_source","config":{}}]},`+
			`{"id":"s2","name":"部署","kind":"deploy","jobs":[{"id":"j2","name":"d","type":"deploy","config":{"regServiceId":"svc-1"}}]}]}`,
		now, now)
	exec(`INSERT INTO pipeline_runs (id, project_id, status, created_at) VALUES ('run-1', ?, 'success', ?)`, f.projID, now)
	exec(`INSERT INTO deploy_targets (id, run_id, server_id, server_name, status, message, started_at)
	      VALUES ('dt-1', 'run-1', 'srv-1', 'web-1', 'success', '', ?)`, now)
	exec(`INSERT INTO notification_channels (id, name, type, enabled, config_json, created_at, updated_at)
	      VALUES ('ch-1', 'feishu', 'webhook', 1, '{}', ?, ?)`, now, now)
	exec(`INSERT INTO notification_routes (id, project_id, event, channel_id, enabled, created_at)
	      VALUES ('route-proj', ?, 'build_failed', 'ch-1', 1, ?)`, f.projID, now)
	return f
}

func (f *purgeFixture) projectCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.db.QueryRow(`SELECT COUNT(1) FROM projects WHERE id = ?`, f.projID).Scan(&n); err != nil {
		t.Fatalf("count projects: %v", err)
	}
	return n
}

// ---------- 测试 ----------

// TestProjectPurgePreview 验证影响预览接口:平台计数、绑定服务与可定位容器。
func TestProjectPurgePreview(t *testing.T) {
	f := setupPurgeServer(t)

	resp := doJSON(t, f.client, http.MethodGet, f.srv.URL+"/api/projects/"+f.projID+"/purge-preview", f.csrf, "")
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("preview status = %d, want 200: %s", resp.StatusCode, raw)
	}
	var pv struct {
		ProjectName string `json:"projectName"`
		Platform    struct {
			PipelineConfigs int `json:"pipelineConfigs"`
			Runs            int `json:"runs"`
			DeployTargets   int `json:"deployTargets"`
			Routes          int `json:"routes"`
		} `json:"platform"`
		Services []struct {
			ID        string `json:"id"`
			Exclusive bool   `json:"exclusive"`
		} `json:"services"`
		Containers []struct {
			Container string `json:"container"`
		} `json:"containers"`
	}
	if err := json.Unmarshal(raw, &pv); err != nil {
		t.Fatalf("decode preview: %v (%s)", err, raw)
	}
	if pv.ProjectName != "shop" {
		t.Fatalf("projectName = %q", pv.ProjectName)
	}
	if pv.Platform.PipelineConfigs != 1 || pv.Platform.Runs != 1 || pv.Platform.DeployTargets != 1 || pv.Platform.Routes != 1 {
		t.Fatalf("平台计数不对: %+v", pv.Platform)
	}
	if len(pv.Services) != 1 || pv.Services[0].ID != "svc-1" || !pv.Services[0].Exclusive {
		t.Fatalf("服务解析不对: %+v", pv.Services)
	}
	if len(pv.Containers) != 1 || pv.Containers[0].Container != "web-1" {
		t.Fatalf("容器解析不对: %+v", pv.Containers)
	}
	if n := f.projectCount(t); n != 1 {
		t.Fatalf("预览是只读,项目不应被删")
	}
}

// TestProjectDeleteWithPurgeReturnsDetail 验证带勾选项删除:200 + 明细,服务被删、容器被删、项目被删。
func TestProjectDeleteWithPurgeReturnsDetail(t *testing.T) {
	f := setupPurgeServer(t)

	resp := doJSON(t, f.client, http.MethodDelete, f.srv.URL+"/api/projects/"+f.projID, f.csrf,
		`{"purge":{"services":true,"containers":true,"notifications":true}}`)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d, want 200: %s", resp.StatusCode, raw)
	}
	var res struct {
		Cleaned struct {
			Services   []string `json:"services"`
			Containers []struct {
				Container string `json:"container"`
				Removed   bool   `json:"removed"`
			} `json:"containers"`
			PipelineConfigs   int                             `json:"pipelineConfigs"`
			Runs              int                             `json:"runs"`
			Routes            int                             `json:"routes"`
			NotificationItems []projectpurge.NotificationItem `json:"notificationItems"`
		} `json:"cleaned"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode result: %v (%s)", err, raw)
	}
	if len(res.Cleaned.Services) != 1 || res.Cleaned.Services[0] != "shop.example.com" {
		t.Fatalf("已删服务明细不对: %+v", res.Cleaned.Services)
	}
	if len(res.Cleaned.Containers) != 1 || res.Cleaned.Containers[0].Container != "web-1" || !res.Cleaned.Containers[0].Removed {
		t.Fatalf("容器明细不对: %+v", res.Cleaned.Containers)
	}
	if res.Cleaned.Routes != 1 {
		t.Fatalf("应清理 1 条项目级通知路由, got %d", res.Cleaned.Routes)
	}
	if res.Cleaned.PipelineConfigs != 1 || res.Cleaned.Runs != 1 {
		t.Fatalf("回执平台计数不对: %+v", res.Cleaned)
	}
	if len(res.Cleaned.NotificationItems) != 1 || res.Cleaned.NotificationItems[0].ID != "route-proj" || res.Cleaned.NotificationItems[0].Event != "build_failed" {
		t.Fatalf("通知回执明细不对: %+v", res.Cleaned.NotificationItems)
	}
	if len(f.reg.deleted) != 1 || f.reg.deleted[0] != "svc-1" {
		t.Fatalf("服务应被删除: %v", f.reg.deleted)
	}
	if !strings.Contains(strings.Join(f.tgt.cmds, "\n"), "docker rm -f web-1") {
		t.Fatalf("应删除目标机容器: %v", f.tgt.cmds)
	}
	if n := f.projectCount(t); n != 0 {
		t.Fatalf("项目应已删除")
	}
}

// TestProjectDeletePurgeContainerFailureAborts 验证容器清理失败 → 409 purge_failed,项目与服务都还在。
func TestProjectDeletePurgeContainerFailureAborts(t *testing.T) {
	f := setupPurgeServer(t)
	f.tgt.fail = true

	resp := doJSON(t, f.client, http.MethodDelete, f.srv.URL+"/api/projects/"+f.projID, f.csrf,
		`{"purge":{"services":true,"containers":true}}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 409: %s", resp.StatusCode, raw)
	}
	assertErrCode(t, resp, "purge_failed")
	if n := f.projectCount(t); n != 1 {
		t.Fatalf("容器清理失败时项目必须仍在")
	}
	if len(f.reg.deleted) != 0 {
		t.Fatalf("容器清理失败时不应删服务: %v", f.reg.deleted)
	}
}

// TestProjectDeletePurgeInvalidOptions 验证勾容器不勾服务 → 400 invalid_purge_options,项目不动。
func TestProjectDeletePurgeInvalidOptions(t *testing.T) {
	f := setupPurgeServer(t)

	resp := doJSON(t, f.client, http.MethodDelete, f.srv.URL+"/api/projects/"+f.projID, f.csrf,
		`{"purge":{"containers":true}}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	assertErrCode(t, resp, "invalid_purge_options")
	if n := f.projectCount(t); n != 1 {
		t.Fatalf("非法选项不应删除项目")
	}
}

// TestProjectDeletePurgeAnonymousVolumes 验证匿名卷清理选项传递到 docker rm -v 并在结果标记。
func TestProjectDeletePurgeAnonymousVolumes(t *testing.T) {
	f := setupPurgeServer(t)

	resp := doJSON(t, f.client, http.MethodDelete, f.srv.URL+"/api/projects/"+f.projID, f.csrf,
		`{"purge":{"services":true,"containers":true,"anonymousVolumes":true}}`)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d, want 200: %s", resp.StatusCode, raw)
	}
	var res struct {
		Cleaned struct {
			AnonymousVolumesCleaned bool `json:"anonymousVolumesCleaned"`
			AnonymousVolumes        []struct {
				ServerName string `json:"serverName"`
				Container  string `json:"container"`
				Volume     string `json:"volume"`
				Removed    bool   `json:"removed"`
			} `json:"anonymousVolumes"`
		} `json:"cleaned"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode result: %v (%s)", err, raw)
	}
	if !res.Cleaned.AnonymousVolumesCleaned {
		t.Fatalf("结果应标记 anonymousVolumesCleaned=true: %s", raw)
	}
	if len(res.Cleaned.AnonymousVolumes) != 1 || res.Cleaned.AnonymousVolumes[0].Volume != "anon-1" ||
		!res.Cleaned.AnonymousVolumes[0].Removed {
		t.Fatalf("回执应逐个列出匿名卷及删除结果: %s", raw)
	}
	if !strings.Contains(strings.Join(f.tgt.cmds, "\n"), "docker rm -f -v web-1") {
		t.Fatalf("应执行 docker rm -f -v 清理匿名卷: %v", f.tgt.cmds)
	}
	if n := f.projectCount(t); n != 0 {
		t.Fatalf("项目应已删除")
	}
}

// TestProjectDeletePurgeAnonymousVolumesWithoutContainers 验证勾匿名卷却不勾容器 → 400,项目不动。
func TestProjectDeletePurgeAnonymousVolumesWithoutContainers(t *testing.T) {
	f := setupPurgeServer(t)

	resp := doJSON(t, f.client, http.MethodDelete, f.srv.URL+"/api/projects/"+f.projID, f.csrf,
		`{"purge":{"services":true,"anonymousVolumes":true}}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	assertErrCode(t, resp, "invalid_purge_options")
	if n := f.projectCount(t); n != 1 {
		t.Fatalf("非法选项不应删除项目")
	}
	if len(f.tgt.cmds) != 0 || len(f.reg.deleted) != 0 {
		t.Fatalf("非法选项不应动目标机或服务: cmds=%v deleted=%v", f.tgt.cmds, f.reg.deleted)
	}
}

// TestProjectDeleteWithEmptyPurgeKeeps204 验证全不勾(空 purge 对象)保持旧契约 204 且只删平台数据。
func TestProjectDeleteWithEmptyPurgeKeeps204(t *testing.T) {
	f := setupPurgeServer(t)

	resp := doJSON(t, f.client, http.MethodDelete, f.srv.URL+"/api/projects/"+f.projID, f.csrf, `{"purge":{}}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", resp.StatusCode)
	}
	if n := f.projectCount(t); n != 0 {
		t.Fatalf("项目应已删除")
	}
	if len(f.reg.deleted) != 0 || len(f.tgt.cmds) != 0 {
		t.Fatalf("全不勾不应动服务与容器: deleted=%v cmds=%v", f.reg.deleted, f.tgt.cmds)
	}
}

// TestProjectDeleteWithReceiptReturnsPlatformDetail 验证即使没有额外清理项,
// 带 receipt=true 也返回 200 与平台数据清理回执(不再是无明细的 204)。
func TestProjectDeleteWithReceiptReturnsPlatformDetail(t *testing.T) {
	f := setupPurgeServer(t)

	resp := doJSON(t, f.client, http.MethodDelete, f.srv.URL+"/api/projects/"+f.projID, f.csrf,
		`{"purge":{},"receipt":true}`)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, raw)
	}
	var res struct {
		Cleaned struct {
			PipelineConfigs int      `json:"pipelineConfigs"`
			Runs            int      `json:"runs"`
			DeployTargets   int      `json:"deployTargets"`
			RunLogs         int      `json:"runLogs"`
			Services        []string `json:"services"`
			Containers      []any    `json:"containers"`
		} `json:"cleaned"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode receipt: %v (%s)", err, raw)
	}
	if res.Cleaned.PipelineConfigs != 1 || res.Cleaned.Runs != 1 || res.Cleaned.DeployTargets != 1 || res.Cleaned.RunLogs != 0 {
		t.Fatalf("平台数据回执计数不对: %+v", res.Cleaned)
	}
	if len(res.Cleaned.Services) != 0 || len(res.Cleaned.Containers) != 0 {
		t.Fatalf("未勾选额外清理项不应清理服务/容器: %+v", res.Cleaned)
	}
	if len(f.reg.deleted) != 0 || len(f.tgt.cmds) != 0 {
		t.Fatalf("未勾选额外清理项不应动服务与容器: deleted=%v cmds=%v", f.reg.deleted, f.tgt.cmds)
	}
	if n := f.projectCount(t); n != 0 {
		t.Fatalf("项目应已删除")
	}
}

// TestProjectPurgePreviewForbiddenForMember 验证 purge-preview 与删除同为管理员专属:
// 普通用户(member)不在 memberGate 白名单内,默认拒绝 403。
func TestProjectPurgePreviewForbiddenForMember(t *testing.T) {
	f := setupPurgeServer(t)
	registerMember(t, identity.New(f.db), "purge_member", "password123")
	mc := newTestClient(t)
	csrf := loginAs(t, mc, f.srv.URL, "purge_member", "password123")

	resp := doJSON(t, mc, http.MethodGet, f.srv.URL+"/api/projects/"+f.projID+"/purge-preview", csrf, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("member preview status = %d, want 403: %s", resp.StatusCode, raw)
	}
	if n := f.projectCount(t); n != 1 {
		t.Fatalf("预览是只读,项目不应被删")
	}
}

// TestPurgeAuditDetailMarksRemovalStatus 验证审计明细能区分「本次删除」与「本就不存在 / 未确认删除」,
// 事后仅凭审计日志也能核对哪些容器和匿名卷是真的删掉了。
func TestPurgeAuditDetailMarksRemovalStatus(t *testing.T) {
	detail := purgeAuditDetail(
		projectpurge.Options{Services: true, Containers: true, AnonymousVolumes: true},
		&projectpurge.Result{
			Cleaned: projectpurge.Cleaned{
				Containers: []projectpurge.ContainerResult{
					{ServerID: "srv-1", ServerName: "web-1", Container: "web-1", Removed: true},
					{ServerID: "srv-1", ServerName: "web-1", Container: "old-1", Removed: false},
				},
				AnonymousVolumes: []projectpurge.AnonymousVolumeResult{
					{ServerID: "srv-1", ServerName: "web-1", Container: "web-1", Volume: "vol-a", Removed: true},
					{ServerID: "srv-1", ServerName: "web-1", Container: "old-1", Volume: "vol-b", Removed: false},
				},
			},
		},
	)
	containers, ok := detail["containers"].([]string)
	if !ok || len(containers) != 2 ||
		containers[0] != "web-1@web-1:removed" || containers[1] != "old-1@web-1:absent" {
		t.Fatalf("容器审计条目应带删除状态: %#v", detail["containers"])
	}
	volumes, ok := detail["anonymousVolumes"].([]string)
	if !ok || len(volumes) != 2 ||
		volumes[0] != "vol-a@web-1:web-1:removed" || volumes[1] != "vol-b@web-1:old-1:unconfirmed" {
		t.Fatalf("匿名卷审计条目应带删除状态: %#v", detail["anonymousVolumes"])
	}
}
