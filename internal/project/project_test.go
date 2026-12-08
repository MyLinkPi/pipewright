package project

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/vault"
)

// testMasterKey 返回确定性测试用 master key。
func testMasterKey() *[32]byte {
	var k [32]byte
	for i := range k {
		k[i] = byte(i + 11)
	}
	return &k
}

// testDB 打开临时 SQLite(含全部迁移),返回 *sql.DB。
func testDB(t *testing.T) *sql.DB {
	return storetest.OpenDB(t)
}

// stubProber 是可编程的远端探测器(避免测试触网)。
type stubProber struct {
	branch       string
	err          error
	calls        int
	lastUsername string
	lastTo       string // 最近一次的 token(用于断言不为空 / 进程内取用)
}

func (s *stubProber) Probe(_ context.Context, _ /*repoURL*/ string, cred vault.GitAuth) (string, error) {
	s.calls++
	s.lastUsername = cred.Username
	s.lastTo = cred.Secret
	return s.branch, s.err
}

// newCred 在 vault 建一个 git_token 凭据,返回 id。
func newCred(t *testing.T, v vault.Vault, secret string) string {
	t.Helper()
	c, err := v.Create(vault.CreateInput{Name: "ci token", Type: vault.TypeGitToken, Secret: secret})
	if err != nil {
		t.Fatalf("vault.Create: %v", err)
	}
	return c.ID
}

func TestCreatePassesGiteeUsernameToProber(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	pr := &stubProber{branch: "main"}
	svc := New(db, v, pr)
	cred, err := v.Create(vault.CreateInput{
		Name: "gitee token", Type: vault.TypeGitToken, Username: "actual-account", Secret: "token-value",
	})
	if err != nil {
		t.Fatalf("vault.Create: %v", err)
	}

	_, err = svc.Create(context.Background(), CreateInput{
		Name: "org repo", RepoURL: "https://gitee.com/university-org/private-repo.git", CredentialID: cred.ID,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if pr.lastUsername != "actual-account" {
		t.Fatalf("prober username = %q, want actual-account", pr.lastUsername)
	}
}

func TestCreateAndList(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	pr := &stubProber{branch: "develop"}
	svc := New(db, v, pr)
	credID := newCred(t, v, "ghp_secrettoken123")

	p, err := svc.Create(context.Background(), CreateInput{
		Name:         "shop",
		RepoURL:      "https://gitee.com/acme/shop.git",
		CredentialID: credID,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if p.DefaultBranch != "develop" {
		t.Fatalf("defaultBranch = %q, want探测到的 develop", p.DefaultBranch)
	}
	if p.CredentialName != "ci token" {
		t.Fatalf("credentialName = %q, want join 出 ci token", p.CredentialName)
	}
	if pr.lastTo != "ghp_secrettoken123" {
		t.Fatalf("prober 未收到 vault 取出的明文 token")
	}

	list, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != p.ID {
		t.Fatalf("List 结果异常: %+v", list)
	}
}

func TestCreateExplicitDefaultBranchWins(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{branch: "main"})
	credID := newCred(t, v, "tok")

	p, err := svc.Create(context.Background(), CreateInput{
		Name: "x", RepoURL: "https://gitee.com/a/b.git", CredentialID: credID, DefaultBranch: "release",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if p.DefaultBranch != "release" {
		t.Fatalf("显式 defaultBranch 应优先, got %q", p.DefaultBranch)
	}
}

func TestCreateMissingCredential(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{branch: "main"})

	_, err := svc.Create(context.Background(), CreateInput{
		Name: "x", RepoURL: "https://gitee.com/a/b.git", CredentialID: "no-such-id",
	})
	if !errors.Is(err, ErrCredentialNotFound) {
		t.Fatalf("err = %v, want ErrCredentialNotFound", err)
	}
}

func TestCreateVaultUnconfigured(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, nil) // 未配置 master key
	svc := New(db, v, &stubProber{branch: "main"})

	_, err := svc.Create(context.Background(), CreateInput{
		Name: "x", RepoURL: "https://gitee.com/a/b.git", CredentialID: "any",
	})
	if !errors.Is(err, ErrVaultUnconfigured) {
		t.Fatalf("err = %v, want ErrVaultUnconfigured", err)
	}
}

func TestCreateCredentialError(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{err: ErrCredentialError})
	credID := newCred(t, v, "badtoken")

	_, err := svc.Create(context.Background(), CreateInput{
		Name: "x", RepoURL: "https://gitee.com/a/b.git", CredentialID: credID,
	})
	if !errors.Is(err, ErrCredentialError) {
		t.Fatalf("err = %v, want ErrCredentialError", err)
	}
}

func TestCreateRepoUnreachable(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{err: ErrRepoUnreachable})
	credID := newCred(t, v, "tok")

	_, err := svc.Create(context.Background(), CreateInput{
		Name: "x", RepoURL: "https://bad.invalid/a/b.git", CredentialID: credID,
	})
	if !errors.Is(err, ErrRepoUnreachable) {
		t.Fatalf("err = %v, want ErrRepoUnreachable", err)
	}
}

func TestValidation(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{})
	ctx := context.Background()

	cases := []struct {
		name string
		in   CreateInput
		want error
	}{
		{"empty name", CreateInput{RepoURL: "u", CredentialID: "c"}, ErrEmptyName},
		{"empty repo", CreateInput{Name: "n", CredentialID: "c"}, ErrEmptyRepoURL},
		{"empty cred", CreateInput{Name: "n", RepoURL: "u"}, ErrEmptyCredentialID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Create(ctx, tc.in); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestUpdateRename(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{branch: "main"})
	credID := newCred(t, v, "tok")
	p, _ := svc.Create(context.Background(), CreateInput{Name: "old", RepoURL: "https://g/a.git", CredentialID: credID})

	newName := "renamed"
	updated, err := svc.Update(context.Background(), p.ID, UpdateInput{Name: &newName})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Name != "renamed" {
		t.Fatalf("name = %q, want renamed", updated.Name)
	}
}

// TestUpdatePRStatusEnabledRoundTrip 断言 pr_status_enabled 经 Update 设置后能从 Get 读回,
// 且默认 false、可关回、与无关字段更新互不串扰。
func TestUpdatePRStatusEnabledRoundTrip(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{branch: "main"})
	credID := newCred(t, v, "tok")
	p, err := svc.Create(context.Background(), CreateInput{Name: "x", RepoURL: "https://gitee.com/a/b.git", CredentialID: credID})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// 默认应为 false。
	if p.PRStatusEnabled {
		t.Fatalf("新建项目 PRStatusEnabled 应默认 false, got true")
	}

	// 开启 → Get 读回应为 true。
	on := true
	updated, err := svc.Update(context.Background(), p.ID, UpdateInput{PRStatusEnabled: &on})
	if err != nil {
		t.Fatalf("Update on: %v", err)
	}
	if !updated.PRStatusEnabled {
		t.Fatalf("Update 后返回的 PRStatusEnabled 应为 true")
	}
	got, err := svc.Get(context.Background(), p.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.PRStatusEnabled {
		t.Fatalf("Get 读回的 PRStatusEnabled 应为 true(持久化失败)")
	}

	// 更新无关字段(改名)不应影响已开启的 PR 状态开关。
	newName := "renamed"
	updated, err = svc.Update(context.Background(), p.ID, UpdateInput{Name: &newName})
	if err != nil {
		t.Fatalf("Update rename: %v", err)
	}
	if !updated.PRStatusEnabled {
		t.Fatalf("更新无关字段不应清除 PRStatusEnabled,got false")
	}

	// 关回 → false。
	off := false
	updated, err = svc.Update(context.Background(), p.ID, UpdateInput{PRStatusEnabled: &off})
	if err != nil {
		t.Fatalf("Update off: %v", err)
	}
	if updated.PRStatusEnabled {
		t.Fatalf("关闭后 PRStatusEnabled 应为 false")
	}
}

func TestUpdateRebindCredentialReprobes(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	pr := &stubProber{branch: "main"}
	svc := New(db, v, pr)
	credID := newCred(t, v, "tok1")
	p, _ := svc.Create(context.Background(), CreateInput{Name: "x", RepoURL: "https://g/a.git", CredentialID: credID})

	cred2 := newCred(t, v, "tok2")
	callsBefore := pr.calls
	if _, err := svc.Update(context.Background(), p.ID, UpdateInput{CredentialID: &cred2}); err != nil {
		t.Fatalf("Update rebind: %v", err)
	}
	if pr.calls != callsBefore+1 {
		t.Fatalf("改绑凭据应重新探测一次, calls before=%d after=%d", callsBefore, pr.calls)
	}
	if pr.lastTo != "tok2" {
		t.Fatalf("改绑后应使用新凭据明文, got token mismatch")
	}
}

func TestDeleteAndNotFound(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{branch: "main"})
	credID := newCred(t, v, "tok")
	p, _ := svc.Create(context.Background(), CreateInput{Name: "x", RepoURL: "https://g/a.git", CredentialID: credID})

	if err := svc.Delete(context.Background(), p.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := svc.Delete(context.Background(), p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("再删 err = %v, want ErrNotFound", err)
	}
	if _, err := svc.Get(context.Background(), p.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get 已删 err = %v, want ErrNotFound", err)
	}
}

// TestDeleteRejectedWithActiveRuns 验证有 queued/running 运行的项目拒绝删除(409 语义)。
func TestDeleteRejectedWithActiveRuns(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{branch: "main"})
	credID := newCred(t, v, "tok")
	p, _ := svc.Create(context.Background(), CreateInput{Name: "x", RepoURL: "https://g/a.git", CredentialID: credID})

	// 注入一条 running 运行。
	if _, err := db.Exec(
		`INSERT INTO pipeline_runs (id, project_id, status, created_at) VALUES (?, ?, 'running', ?)`,
		"run-1", p.ID, "2026-01-01T00:00:00Z",
	); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if err := svc.Delete(context.Background(), p.ID); !errors.Is(err, ErrProjectHasActiveRuns) {
		t.Fatalf("有活跃运行删项目 err = %v, want ErrProjectHasActiveRuns", err)
	}

	// 终态运行不阻止删除。
	if _, err := db.Exec(`UPDATE pipeline_runs SET status = 'success' WHERE id = 'run-1'`); err != nil {
		t.Fatalf("update run: %v", err)
	}
	if err := svc.Delete(context.Background(), p.ID); err != nil {
		t.Fatalf("无活跃运行应可删, err = %v", err)
	}
}

// TestDeleteCleansDeployTargetsAndRunLogs 验证删除项目时连带清掉未配 ON DELETE CASCADE 的
// 运行子表:deploy_targets(RESTRICT 外键,不清会让级联删 run 直接失败)与 run_logs(无外键,不清留孤儿)。
func TestDeleteCleansDeployTargetsAndRunLogs(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{branch: "main"})
	credID := newCred(t, v, "tok")
	p, err := svc.Create(context.Background(), CreateInput{Name: "x", RepoURL: "https://g/a.git", CredentialID: credID})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 一条终态运行 + 一行部署记录 + 一行日志(部署历史正是此前删除失败的触发条件)。
	if _, err := db.Exec(
		`INSERT INTO pipeline_runs (id, project_id, status, created_at) VALUES ('run-1', ?, 'success', '2026-01-01T00:00:00Z')`,
		p.ID,
	); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO deploy_targets (id, run_id, server_id, server_name, status, message, started_at)
		 VALUES ('dt-1', 'run-1', 'srv-1', 'web-1', 'success', '', '2026-01-01T00:00:00Z')`,
	); err != nil {
		t.Fatalf("insert deploy_target: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO run_logs (id, run_id, seq, ts, stream, step_ordinal, text)
		 VALUES ('log-1', 'run-1', 1, '2026-01-01T00:00:00Z', 'stdout', -1, 'hello')`,
	); err != nil {
		t.Fatalf("insert run_log: %v", err)
	}

	if err := svc.Delete(context.Background(), p.ID); err != nil {
		t.Fatalf("有部署历史应可删, err = %v", err)
	}

	for _, tc := range []struct{ name, sql string }{
		{"projects", `SELECT COUNT(1) FROM projects WHERE id = ?`},
		{"pipeline_runs", `SELECT COUNT(1) FROM pipeline_runs WHERE project_id = ?`},
		{"deploy_targets", `SELECT COUNT(1) FROM deploy_targets WHERE run_id = 'run-1'`},
		{"run_logs", `SELECT COUNT(1) FROM run_logs WHERE run_id = 'run-1'`},
	} {
		var n int
		var qerr error
		if tc.name == "projects" || tc.name == "pipeline_runs" {
			qerr = db.QueryRow(tc.sql, p.ID).Scan(&n)
		} else {
			qerr = db.QueryRow(tc.sql).Scan(&n)
		}
		if qerr != nil {
			t.Fatalf("count %s: %v", tc.name, qerr)
		}
		if n != 0 {
			t.Fatalf("%s 应已清空, 剩余 %d 行", tc.name, n)
		}
	}
}

// TestDeleteCredentialRestrictedWhileReferenced 验证 FK RESTRICT:被项目引用的凭据不可删。
func TestDeleteCredentialRestrictedWhileReferenced(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	svc := New(db, v, &stubProber{branch: "main"})
	credID := newCred(t, v, "tok")
	if _, err := svc.Create(context.Background(), CreateInput{Name: "x", RepoURL: "https://g/a.git", CredentialID: credID}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// vault.Delete 直接 DELETE credentials,应被外键 RESTRICT 阻止(返回错误)。
	if err := v.Delete(credID); err == nil {
		t.Fatalf("删除仍被引用的凭据应失败(FK RESTRICT),但成功了")
	}
}

// TestTestCloneSuccessAndFailure 覆盖 test-clone 的成功与失败路径(stub)。
func TestTestCloneSuccessAndFailure(t *testing.T) {
	db := testDB(t)
	v := vault.New(db, testMasterKey())
	credID := newCred(t, v, "tok")

	okSvc := New(db, v, &stubProber{branch: "main"})
	res, err := okSvc.TestClone(context.Background(), "https://g/a.git", credID)
	if err != nil {
		t.Fatalf("TestClone ok: %v", err)
	}
	if res.DefaultBranch != "main" {
		t.Fatalf("defaultBranch = %q, want main", res.DefaultBranch)
	}

	badSvc := New(db, v, &stubProber{err: ErrRepoUnreachable})
	if _, err := badSvc.TestClone(context.Background(), "https://bad.invalid/a.git", credID); !errors.Is(err, ErrRepoUnreachable) {
		t.Fatalf("err = %v, want ErrRepoUnreachable", err)
	}
}

// TestRealLsRemoteSkipped 真实网络 ls-remote 成功路径需真实 repo+token,CI 不便:跳过。
// 失败路径(坏 URL / 无效凭据)已由真实 go-git prober 在 prober_test.go 覆盖。
func TestRealLsRemoteSkipped(t *testing.T) {
	t.Skip("真实私有仓库 ls-remote 成功路径需真实 repo+token,CI 不便;失败路径见 prober_test.go")
}

func TestNormalizePacFile(t *testing.T) {
	ok := []string{"", "  ", ".pipewright.yml", "ci/pipeline.yml", ".pipewright.staging.yml", " .pipewright.yml "}
	for _, in := range ok {
		f, err := NormalizePacFile(in)
		if err != nil {
			t.Fatalf("合法路径 %q 不应报错: %v", in, err)
		}
		if f != strings.TrimSpace(in) {
			t.Fatalf("规范化应只 trim: %q → %q", in, f)
		}
	}
	bad := []string{"/abs/path.yml", `C:\ci\p.yml`, `\\srv\share\p.yml`, "../secret.yml", "ci/../p.yml", "~/p.yml", `ci\p.yml`, "ci//p.yml", "ci/./p.yml"}
	for _, in := range bad {
		if _, err := NormalizePacFile(in); !errors.Is(err, ErrInvalidPacFile) {
			t.Fatalf("非法路径 %q 应返回 ErrInvalidPacFile,得到 %v", in, err)
		}
	}
	if _, err := NormalizePacFile(strings.Repeat("a", PacFileMax+1)); !errors.Is(err, ErrInvalidPacFile) {
		t.Fatalf("超长路径应返回 ErrInvalidPacFile")
	}
	if got := EffectivePacFile(""); got != DefaultPacFile {
		t.Fatalf("空配置应回默认文件,得到 %q", got)
	}
	if got := EffectivePacFile("ci/p.yml"); got != "ci/p.yml" {
		t.Fatalf("非空配置应原样生效,得到 %q", got)
	}
}
