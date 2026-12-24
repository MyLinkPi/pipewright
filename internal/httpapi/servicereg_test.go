package httpapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/appstore"
	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/servicereg"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/target"
)

// fakeSRSealer 是明文透传的假保险库。
type fakeSRSealer struct{}

func (fakeSRSealer) SealSecret(p []byte) ([]byte, error) { return p, nil }
func (fakeSRSealer) OpenSecret(s []byte) ([]byte, error) { return s, nil }

// setupServiceRegServer 构造挂了服务注册 + 应用商店的测试 server(admin/testpass)。
func setupServiceRegServer(t *testing.T) (*httptest.Server, *store.Store, *fakeSRTarget) {
	t.Helper()
	st := testStoreAuth(t)
	ft := &fakeSRTarget{}
	srSvc := servicereg.New(st.DB, ft, fakeSRSealer{})
	appSvc := appstore.New(st.DB)
	if err := appSvc.EnsureBuiltins(t.Context()); err != nil {
		t.Fatalf("seed builtins: %v", err)
	}
	authSvc := auth.NewService(st.DB, nil)
	if err := authSvc.Bootstrap("admin", "testpass", ""); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	srv := httptest.NewServer(New(testWebFSAuth(), authSvc,
		WithServiceReg(srSvc), WithAppStore(appSvc), WithServers(ft)))
	t.Cleanup(srv.Close)
	return srv, st, ft
}

// fakeSRTarget 是实现完整 target.Service 的假目标机(捕获 Exec/Upload;Get 返回占位主机)。
type fakeSRTarget struct {
	execCalls [][]string
	uploads   []string
	// uploadBodies 记录上传内容(应用商店部署测试断言注入后的 compose 文本)。
	uploadBodies []string
}

// DockerLogin 满足 target.Service 接口(部署私有仓库登录追加);测试桩不触网,直接成功。
func (f *fakeSRTarget) DockerLogin(context.Context, string, string, string) error { return nil }

// Dial / DialDirect 满足 target.Service 接口(0099 SSH 隧道追加);测试桩不建连。
func (f *fakeSRTarget) Dial(context.Context, string) (target.SSHClient, error) {
	return nil, nil
}
func (f *fakeSRTarget) DialDirect(context.Context, string, int, string, string) (target.SSHClient, error) {
	return nil, nil
}

// SetPlacement / ListPools 满足 target.Service 接口(0084 服务器池追加);测试桩不落库。
func (f *fakeSRTarget) SetPlacement(context.Context, string, string, string) error { return nil }
func (f *fakeSRTarget) ListPools(context.Context) ([]*target.ServerPool, error)    { return nil, nil }

func (f *fakeSRTarget) Get(_ context.Context, id string) (*target.Server, error) {
	return &target.Server{ID: id, Name: "srv-" + id}, nil
}
func (f *fakeSRTarget) Exec(ctx context.Context, _ string, cmd []string) (*target.ExecResult, error) {
	f.execCalls = append(f.execCalls, cmd)
	// compose CLI 探测:v2 版本命令返回 0,其余默认 0。
	return &target.ExecResult{ExitCode: 0}, nil
}

// ExecWithStdin 满足 target.Service 接口(sudo -S 追加);servicereg 不用 stdin,转发 Exec 语义。
func (f *fakeSRTarget) ExecWithStdin(ctx context.Context, _ string, cmd []string, stdin io.Reader) (*target.ExecResult, error) {
	_, _ = io.Copy(io.Discard, stdin)
	return f.Exec(ctx, "", cmd)
}
func (f *fakeSRTarget) Upload(ctx context.Context, _ string, content io.Reader, remotePath string) error {
	f.uploads = append(f.uploads, remotePath)
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, content)
	f.uploadBodies = append(f.uploadBodies, buf.String())
	return nil
}
func (f *fakeSRTarget) Download(ctx context.Context, _ string, _ string, w io.Writer) (int64, error) {
	return 0, nil
}
func (f *fakeSRTarget) List(context.Context) ([]*target.Server, error) { return nil, nil }
func (f *fakeSRTarget) Create(context.Context, target.CreateInput) (*target.Server, error) {
	return nil, nil
}
func (f *fakeSRTarget) Update(context.Context, string, target.UpdateInput) (*target.Server, error) {
	return nil, nil
}
func (f *fakeSRTarget) Delete(context.Context, string) error                     { return nil }
func (f *fakeSRTarget) Test(context.Context, string) (*target.TestResult, error) { return nil, nil }
func (f *fakeSRTarget) ExecStream(context.Context, string, []string) (io.ReadCloser, error) {
	return nil, nil
}
func (f *fakeSRTarget) ExecInteractive(context.Context, string, []string) (target.Session, error) {
	return nil, nil
}

// loginSR 登录拿 CSRF(复用 loginWithClient:从 Set-Cookie 提取)。
func loginSR(t *testing.T, srvURL string) (*http.Client, string) {
	t.Helper()
	client := newTestClient(t)
	return client, loginWithClient(t, client, srvURL)
}

func TestServiceRegDomainAndServiceFlow(t *testing.T) {
	srv, _, ft := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	// 注册基域(未配网关 → 纯配置态,无 SSH 命令)。
	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/domains", csrf,
		`{"baseDomain":"EFG.COM"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("注册基域:%d", resp.StatusCode)
	}
	var dom struct {
		ID         string `json:"id"`
		BaseDomain string `json:"baseDomain"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dom)
	resp.Body.Close()
	if dom.BaseDomain != "efg.com" {
		t.Fatalf("基域应小写归一:%q", dom.BaseDomain)
	}
	if len(ft.execCalls) != 0 {
		t.Fatalf("未配网关不应编排:%v", ft.execCalls)
	}

	// 注册服务。
	body := `{"domainId":"` + dom.ID + `","name":"abc","protocol":"http","upstreamKind":"container","upstream":"web","upstreamPort":8080}`
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services", csrf, body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("注册服务:%d", resp.StatusCode)
	}
	resp.Body.Close()

	// 列表应含 FQDN。
	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/servicereg/services", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("列表:%d", resp.StatusCode)
	}
	var list struct {
		Items []struct {
			FQDN string `json:"fqdn"`
		} `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if len(list.Items) != 1 || list.Items[0].FQDN != "abc.efg.com" {
		t.Fatalf("服务列表不符:%+v", list.Items)
	}

	// 重复基域 → 409。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/domains", csrf, `{"baseDomain":"efg.com"}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("重复基域应 409:%d", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestServiceRegPathAndStatic:子路径 + 静态托管 —— ensure 放行静态无端口、同 FQDN 不同
// path 共存、相同 path 409 path_taken、列表回显 path/stripPathPrefix。
func TestServiceRegPathAndStatic(t *testing.T) {
	srv, _, ft := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/domains", csrf, `{"baseDomain":"efg.com"}`)
	var dom struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dom)
	resp.Body.Close()

	// ensure 静态服务(无端口):deploy_static 节点「一键生成」的请求形态。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services/ensure", csrf,
		`{"domainId":"`+dom.ID+`","name":"app","protocol":"http","upstreamKind":"static"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ensure 静态服务:%d", resp.StatusCode)
	}
	resp.Body.Close()

	// 同 FQDN /api 反代(剥离前缀)共存。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services", csrf,
		`{"domainId":"`+dom.ID+`","name":"app","path":"/api","protocol":"http","upstreamKind":"address","upstream":"10.0.0.9","upstreamPort":9000,"stripPathPrefix":true}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("同 FQDN /api 服务应共存:%d", resp.StatusCode)
	}
	resp.Body.Close()

	// 相同 path → 409 path_taken。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services", csrf,
		`{"domainId":"`+dom.ID+`","name":"app","protocol":"http","upstreamKind":"static"}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("根路径重复应 409:%d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "path_taken") {
		t.Fatalf("错误码应为 path_taken:%s", body)
	}

	// 列表回显 path / stripPathPrefix / kind。
	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/servicereg/services", "", "")
	var list struct {
		Items []struct {
			FQDN            string `json:"fqdn"`
			Path            string `json:"path"`
			UpstreamKind    string `json:"upstreamKind"`
			StripPathPrefix bool   `json:"stripPathPrefix"`
		} `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if len(list.Items) != 2 {
		t.Fatalf("应 2 个服务:%+v", list.Items)
	}
	for _, it := range list.Items {
		if it.Path == "/api" {
			if !it.StripPathPrefix || it.UpstreamKind != "address" {
				t.Fatalf("/api 服务回显不符:%+v", it)
			}
		} else if it.Path != "" || it.UpstreamKind != "static" {
			t.Fatalf("静态服务回显不符:%+v", it)
		}
	}
	if len(ft.execCalls) != 0 {
		t.Fatalf("未配网关不应编排:%v", ft.execCalls)
	}
}

// TestServiceRegCertPEMNeverLeaked:基域列表响应绝不含 PEM 内容(证书经进程内 UploadCert 种入,
// 模拟证书管理页同步后的形态)。
func TestServiceRegCertPEMNeverLeaked(t *testing.T) {
	srv, st, _ := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/domains", csrf, `{"baseDomain":"efg.com"}`)
	var dom struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dom)
	resp.Body.Close()

	// 进程内种入证书(证书管理 CertSink 同链路;HTTP 上传端点已随脚本上传体系下线)。
	srSvc := servicereg.New(st.DB, &fakeSRTarget{}, fakeSRSealer{})
	certPEM, keyPEM := srSelfSignedCert(t, "*.efg.com")
	if _, err := srSvc.UploadCert(t.Context(), dom.ID, certPEM, keyPEM); err != nil {
		t.Fatalf("UploadCert: %v", err)
	}

	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/servicereg/domains", "", "")
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	resp.Body.Close()
	if strings.Contains(buf.String(), "BEGIN") {
		t.Fatalf("基域列表泄漏 PEM: %s", buf.String())
	}
	if !strings.Contains(buf.String(), `"hasCert":true`) {
		t.Fatalf("列表应反映证书就绪: %s", buf.String())
	}
}

// TestAppStoreListAndDeploy:内置模板列表 + 部署链路(自动生成 secret 一次性返回)。
func TestAppStoreListAndDeploy(t *testing.T) {
	srv, _, ft := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodGet, srv.URL+"/api/ops/apps", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("模板列表:%d", resp.StatusCode)
	}
	var list struct {
		Items []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Builtin bool   `json:"builtin"`
			Params  []struct {
				Name string `json:"name"`
			} `json:"params"`
		} `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if len(list.Items) < 6 {
		t.Fatalf("应至少 6 个内置模板:%d", len(list.Items))
	}
	var mysqlID string
	for _, it := range list.Items {
		if it.Name == "mysql" {
			mysqlID = it.ID
		}
	}
	if mysqlID == "" {
		t.Fatal("缺 mysql 模板")
	}

	// 部署(端口自定义,密码自动生成)。
	body := `{"templateId":"` + mysqlID + `","params":{"port":"13306"}}`
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servers/srv1/apps/deploy", csrf, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("部署:%d", resp.StatusCode)
	}
	var dep struct {
		OK     bool              `json:"ok"`
		Name   string            `json:"name"`
		Error  string            `json:"error"`
		Params map[string]string `json:"params"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dep)
	resp.Body.Close()
	if !dep.OK || dep.Error != "" {
		t.Fatalf("部署失败:%+v", dep)
	}
	if dep.Params["root_password"] == "" || dep.Params["port"] != "13306" {
		t.Fatalf("参数回显不符:%+v", dep.Params)
	}
	// 部署命令:mkdir → Upload compose → compose up -d(项目名 = 模板名)。
	joined := srJoinCmds(ft)
	for _, want := range []string{
		"mkdir -p /opt/pipewright/stacks/mysql",
		"docker compose -p mysql -f /opt/pipewright/stacks/mysql/docker-compose.yml up -d",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("缺命令 %q:\n%s", want, joined)
		}
	}
	// 内置模板删除 → 拒绝。
	resp = doJSON(t, client, http.MethodDelete, srv.URL+"/api/ops/apps/"+mysqlID, csrf, "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("删内置模板应 400:%d", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestAppStoreOptionsParamContract:params.options 白名单下拉契约 —— 内置 postgres 模板
// 响应带 options(含 pgvector);自定义模板创建请求的 options 落库并原样回显(DTO 双向不断链)。
func TestAppStoreOptionsParamContract(t *testing.T) {
	srv, _, _ := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodGet, srv.URL+"/api/ops/apps", "", "")
	var list struct {
		Items []struct {
			Name   string `json:"name"`
			Params []struct {
				Name    string   `json:"name"`
				Options []string `json:"options"`
			} `json:"params"`
		} `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	var pgOpts []string
	for _, it := range list.Items {
		if it.Name == "postgres" {
			for _, p := range it.Params {
				if p.Name == "image" {
					pgOpts = p.Options
				}
			}
		}
	}
	if len(pgOpts) == 0 || !slices.Contains(pgOpts, "pgvector/pgvector:pg16") {
		t.Fatalf("postgres image 参数应带 options 白名单(含 pgvector):%v", pgOpts)
	}

	// 自定义模板带 options:创建请求 → 落库 → 响应原样回显。
	body := `{"name":"opt-rt","displayName":"回环","composeYaml":"services:\n  a:\n    image: {{flavor}}\n","params":[{"name":"flavor","type":"string","default":"a","options":["a","b"]}]}`
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/ops/apps", csrf, body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("创建 options 模板:%d", resp.StatusCode)
	}
	var created struct {
		Params []struct {
			Name    string   `json:"name"`
			Options []string `json:"options"`
		} `json:"params"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if len(created.Params) != 1 || created.Params[0].Name != "flavor" ||
		!slices.Equal(created.Params[0].Options, []string{"a", "b"}) {
		t.Fatalf("options 应原样回显:%+v", created.Params)
	}
}

// TestAppStoreDeployResourceLimits:部署携带 cpus/memory → 注入 compose 的
// deploy.resources.limits(上传体可断言);非法值 → 400,不执行任何部署命令。
func TestAppStoreDeployResourceLimits(t *testing.T) {
	srv, _, ft := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodGet, srv.URL+"/api/ops/apps", "", "")
	var list struct {
		Items []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	var redisID string
	for _, it := range list.Items {
		if it.Name == "redis" {
			redisID = it.ID
		}
	}
	if redisID == "" {
		t.Fatal("缺 redis 模板")
	}

	// 非法 CPU 上限 → 400 且无任何 SSH 命令。
	before := len(ft.execCalls)
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servers/srv1/apps/deploy", csrf,
		`{"templateId":"`+redisID+`","params":{},"cpus":"abc"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法 cpus 应 400:%d", resp.StatusCode)
	}
	resp.Body.Close()
	if len(ft.execCalls) != before {
		t.Fatalf("非法参数不应触机:多了 %v", ft.execCalls[before:])
	}

	// 合法限制 → 上传的 compose 含 deploy.resources.limits。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servers/srv1/apps/deploy", csrf,
		`{"templateId":"`+redisID+`","params":{},"cpus":"1.0","memory":"256m"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("部署:%d", resp.StatusCode)
	}
	var dep struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dep)
	resp.Body.Close()
	if !dep.OK {
		t.Fatalf("部署失败:%s", dep.Error)
	}
	if len(ft.uploadBodies) == 0 {
		t.Fatal("应有 compose 上传")
	}
	// 部署成功后还会上传参数边车(.appstore-params.json),定位 compose 上传体而非取最后一个。
	uploaded := ""
	for _, b := range ft.uploadBodies {
		if strings.Contains(b, "services:") {
			uploaded = b
		}
	}
	if uploaded == "" {
		t.Fatalf("未找到 compose 上传体:%v", ft.uploadBodies)
	}
	for _, want := range []string{"limits:", "cpus", "1.0", "memory", "256m"} {
		if !strings.Contains(uploaded, want) {
			t.Fatalf("上传的 compose 缺 %q:\n%s", want, uploaded)
		}
	}
}

// TestServiceRegGatewayUpgradeImage:POST /api/servicereg/gateway/upgrade-image ——
// 未配网关 → 400;配好网关 → 200 + 逐台结果(fake 全 exit 0、stdout 空:容器创建引用
// 空串 ≠ 期望引用 → 判 changed,走 rm + apply 重建),断言期望镜像已 pull。
func TestServiceRegGatewayUpgradeImage(t *testing.T) {
	srv, _, ft := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/gateway/upgrade-image", csrf, `{}`)
	if resp.StatusCode != http.StatusBadRequest {
		resp.Body.Close()
		t.Fatalf("未配网关应 400, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doJSON(t, client, http.MethodPut, srv.URL+"/api/servicereg/settings", csrf, `{"serverId":"srv1"}`)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("配置网关失败:%d %s", resp.StatusCode, raw)
	}
	resp.Body.Close()

	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/gateway/upgrade-image", csrf, `{}`)
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("升级应 200, got %d body=%s", resp.StatusCode, raw)
	}
	var out servicereg.GatewayImageUpgradeResult
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("解码:%v", err)
	}
	if out.Image == "" || len(out.Results) != 1 {
		t.Fatalf("聚合结果不符:%s", raw)
	}
	if !out.Results[0].OK || !out.Results[0].Changed || out.Results[0].ServerID != "srv1" {
		t.Fatalf("srv1 应升级成功且有变化:%s", raw)
	}
	pulled := false
	for _, c := range ft.execCalls {
		if strings.HasPrefix(strings.Join(c, " "), "docker pull "+out.Image) {
			pulled = true
		}
	}
	if !pulled {
		t.Fatalf("应 pull 期望镜像 %s:%v", out.Image, ft.execCalls)
	}
}

// TestServiceRegInstanceFlow:实例 CRUD + 摘挂(未配网关 → 配置态,无 SSH 命令)。
func TestServiceRegInstanceFlow(t *testing.T) {
	srv, _, ft := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/domains", csrf, `{"baseDomain":"efg.com"}`)
	var dom struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dom)
	resp.Body.Close()
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services", csrf,
		`{"domainId":"`+dom.ID+`","name":"abc","protocol":"http","upstreamKind":"container","upstream":"web","upstreamPort":8080}`)
	var created struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()

	// 列表:集群模型不自动建实例(实例 = 服务器+端口,由部署自动注册或人工添加)。
	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/servicereg/services/"+created.ID+"/instances", "", "")
	var list struct {
		Items []struct {
			ID        string `json:"id"`
			ServerID  string `json:"serverId"`
			Container string `json:"container"`
			HostPort  int    `json:"hostPort"`
			Attached  bool   `json:"attached"`
		} `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if len(list.Items) != 0 {
		t.Fatalf("集群模型创建服务不应自动建实例:%+v", list.Items)
	}

	// 加实例(server 必填;缺 server → 400)+ 摘挂 + 删除。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services/"+created.ID+"/instances", csrf,
		`{"container":"web-2","port":9090}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("缺 serverId 应 400:%d", resp.StatusCode)
	}
	resp.Body.Close()
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services/"+created.ID+"/instances", csrf,
		`{"serverId":"srv-2","container":"web-2","port":9090,"hostPort":20002}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("加实例:%d", resp.StatusCode)
	}
	resp.Body.Close()
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services/"+created.ID+"/instances", csrf,
		`{"serverId":"srv-2","container":"web-2","port":0}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("同服务器重名实例应 409:%d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/servicereg/services/"+created.ID+"/instances", "", "")
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	var inst2 string
	for _, it := range list.Items {
		if it.Container == "web-2" {
			inst2 = it.ID
		}
	}
	if inst2 == "" {
		t.Fatalf("实例未落库:%+v", list.Items)
	}
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/instances/"+inst2+"/attached", csrf, `{"attached":false}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("摘除:%d", resp.StatusCode)
	}
	resp.Body.Close()

	// 服务列表带回实例数(含 detached;前端徽标直显)。
	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/servicereg/services", "", "")
	var svcList struct {
		Items []struct {
			ID            string `json:"id"`
			InstanceCount int    `json:"instanceCount"`
		} `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&svcList)
	resp.Body.Close()
	for _, s := range svcList.Items {
		if s.ID == created.ID && s.InstanceCount != 1 {
			t.Fatalf("摘除后实例数应仍计 1(含 detached),得 %d", s.InstanceCount)
		}
	}

	resp = doJSON(t, client, http.MethodDelete, srv.URL+"/api/servicereg/instances/"+inst2, csrf, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("删除:%d", resp.StatusCode)
	}
	resp.Body.Close()

	// 未配网关:全程无编排命令。
	if len(ft.execCalls) != 0 {
		t.Fatalf("未配网关不应编排:%v", ft.execCalls)
	}
}

// TestServiceRegEnsureService:「一键生成」幂等注册 —— 首保创建、重复 ensure 复用同一服务。
func TestServiceRegEnsureService(t *testing.T) {
	srv, _, _ := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/domains", csrf, `{"baseDomain":"efg.com"}`)
	var dom struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dom)
	resp.Body.Close()

	body := `{"domainId":"` + dom.ID + `","name":"shop","upstreamKind":"container","upstreamPort":8080}`
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services/ensure", csrf, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("首保 ensure:%d", resp.StatusCode)
	}
	var first struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&first)
	resp.Body.Close()

	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services/ensure", csrf, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("重复 ensure:%d", resp.StatusCode)
	}
	var second struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&second)
	resp.Body.Close()
	if first.ID == "" || first.ID != second.ID {
		t.Fatalf("重复 ensure 应复用同一服务:%q vs %q", first.ID, second.ID)
	}
}

// TestServiceRegAliases:多子域名 —— ensure 带别名创建/刷新,列表回显 aliases/fqdns;
// 别名撞既有域名 → 409 fqdn_taken;非法别名 → 400。
func TestServiceRegAliases(t *testing.T) {
	srv, _, _ := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/domains", csrf, `{"baseDomain":"efg.com"}`)
	var dom struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dom)
	resp.Body.Close()

	// ensure 带别名(含大写与空项 → 归一化)。
	body := `{"domainId":"` + dom.ID + `","name":"api","aliases":["API-V2",""],"upstreamKind":"container","upstreamPort":8080}`
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services/ensure", csrf, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("首保 ensure 带别名:%d", resp.StatusCode)
	}
	resp.Body.Close()

	// 列表回显 aliases / fqdns(主 FQDN 在前)。
	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/servicereg/services", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("列表:%d", resp.StatusCode)
	}
	var list struct {
		Items []struct {
			Aliases []string `json:"aliases"`
			FQDNs   []string `json:"fqdns"`
		} `json:"items"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if len(list.Items) != 1 {
		t.Fatalf("服务列表不符:%+v", list.Items)
	}
	got := list.Items[0]
	if len(got.Aliases) != 1 || got.Aliases[0] != "api-v2" {
		t.Fatalf("别名应归一为 [api-v2]:%v", got.Aliases)
	}
	if len(got.FQDNs) != 2 || got.FQDNs[0] != "api.efg.com" || got.FQDNs[1] != "api-v2.efg.com" {
		t.Fatalf("fqdns 应主名在前:%v", got.FQDNs)
	}

	// 别名撞既有主名 → 409 fqdn_taken。
	body = `{"domainId":"` + dom.ID + `","name":"shop","aliases":["api"],"upstreamKind":"container","upstreamPort":8080}`
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services", csrf, body)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("别名撞主名应 409:%d", resp.StatusCode)
	}
	resp.Body.Close()

	// 非法别名 → 400。
	body = `{"domainId":"` + dom.ID + `","name":"shop","aliases":["Bad_Domain"],"upstreamKind":"container","upstreamPort":8080}`
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services", csrf, body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法别名应 400:%d", resp.StatusCode)
	}
	resp.Body.Close()
}

// --- 工具 -----------------------------------------------------------------

func srJoinCmds(ft *fakeSRTarget) string {
	var b strings.Builder
	for _, c := range ft.execCalls {
		b.WriteString(strings.Join(c, " "))
		b.WriteString("\n")
	}
	return b.String()
}

func srSelfSignedCert(t *testing.T, cn string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

// TestServiceRegDisableBufferingAPI 验证 disableBuffering 创建入参、DTO 回显与 PUT 局部更新。
func TestServiceRegDisableBufferingAPI(t *testing.T) {
	srv, _, _ := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/domains", csrf, `{"baseDomain":"sse.example.com"}`)
	var dom struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dom)
	resp.Body.Close()

	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services", csrf,
		`{"domainId":"`+dom.ID+`","name":"events","protocol":"http","upstreamKind":"address","upstream":"10.0.0.5","upstreamPort":8080,"disableBuffering":true}`)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("创建免缓冲服务:%d %s", resp.StatusCode, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()

	readFlag := func() bool {
		t.Helper()
		r := doJSON(t, client, http.MethodGet, srv.URL+"/api/servicereg/services", "", "")
		defer r.Body.Close()
		var list struct {
			Items []struct {
				ID               string `json:"id"`
				DisableBuffering bool   `json:"disableBuffering"`
			} `json:"items"`
		}
		_ = json.NewDecoder(r.Body).Decode(&list)
		for _, it := range list.Items {
			if it.ID == created.ID {
				return it.DisableBuffering
			}
		}
		t.Fatalf("列表未找到服务 %s", created.ID)
		return false
	}
	if !readFlag() {
		t.Fatalf("创建后列表应回显 disableBuffering=true")
	}
	resp = doJSON(t, client, http.MethodPut, srv.URL+"/api/servicereg/services/"+created.ID, csrf, `{"disableBuffering":false}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("更新 disableBuffering:%d", resp.StatusCode)
	}
	if readFlag() {
		t.Fatalf("PUT 后 disableBuffering 应为 false")
	}
}

// TestServiceRegClientMaxBodySizeAPI 验证网关设置接口 clientMaxBodySize 的写入、回显与非法值拒绝。
func TestServiceRegClientMaxBodySizeAPI(t *testing.T) {
	srv, _, _ := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodPut, srv.URL+"/api/servicereg/settings", csrf, `{"clientMaxBodySize":"2g"}`)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("保存 clientMaxBodySize:%d %s", resp.StatusCode, body)
	}
	var st struct {
		ClientMaxBodySize string `json:"clientMaxBodySize"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st.ClientMaxBodySize != "2g" {
		t.Fatalf("PUT 应回显 2g,得 %q", st.ClientMaxBodySize)
	}

	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/servicereg/settings", "", "")
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if st.ClientMaxBodySize != "2g" {
		t.Fatalf("GET 应回读 2g,得 %q", st.ClientMaxBodySize)
	}

	resp = doJSON(t, client, http.MethodPut, srv.URL+"/api/servicereg/settings", csrf, `{"clientMaxBodySize":"1m; bad"}`)
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("非法 clientMaxBodySize 不应返回 200")
	}
}

// TestServiceRegServiceClientMaxBodySizeAPI 服务级最大请求体创建、列表回显与 PUT 置空恢复默认。
func TestServiceRegServiceClientMaxBodySizeAPI(t *testing.T) {
	srv, _, _ := setupServiceRegServer(t)
	client, csrf := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/domains", csrf, `{"baseDomain":"up.example.com"}`)
	var dom struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&dom)
	resp.Body.Close()

	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services", csrf,
		`{"domainId":"`+dom.ID+`","name":"upload","protocol":"http","upstreamKind":"address","upstream":"10.0.0.5","upstreamPort":8080,"clientMaxBodySize":"2g"}`)
	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("创建服务级 body 上限服务:%d %s", resp.StatusCode, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()

	readVal := func() string {
		t.Helper()
		r := doJSON(t, client, http.MethodGet, srv.URL+"/api/servicereg/services", "", "")
		defer r.Body.Close()
		var list struct {
			Items []struct {
				ID                string `json:"id"`
				ClientMaxBodySize string `json:"clientMaxBodySize"`
			} `json:"items"`
		}
		_ = json.NewDecoder(r.Body).Decode(&list)
		for _, it := range list.Items {
			if it.ID == created.ID {
				return it.ClientMaxBodySize
			}
		}
		t.Fatalf("列表未找到 %s", created.ID)
		return ""
	}
	if got := readVal(); got != "2g" {
		t.Fatalf("列表应回显 clientMaxBodySize=2g,得 %q", got)
	}

	resp = doJSON(t, client, http.MethodPut, srv.URL+"/api/servicereg/services/"+created.ID, csrf, `{"clientMaxBodySize":""}`)
	resp.Body.Close()
	if got := readVal(); got != "" {
		t.Fatalf("PUT 置空后应恢复跟随网关(''),得 %q", got)
	}

	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/servicereg/services", csrf,
		`{"domainId":"`+dom.ID+`","name":"bad","protocol":"http","upstreamKind":"address","upstream":"10.0.0.5","upstreamPort":8080,"clientMaxBodySize":"1m; bad"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法服务级 body 上限应 400,得 %d", resp.StatusCode)
	}
}
