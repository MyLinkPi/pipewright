// mesh_admin_test.go 覆盖集群管理面聚合(overview)的关键正确性:节点表只含对端,
// 本节点自身行(历史发现循环误登记)与虚拟 IP 冲突行不外显。
package httpapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/huangchengsir/pipewright/internal/artifactstore"
	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/mesh"
	"github.com/huangchengsir/pipewright/internal/mesh/easytier"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/pushsource"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/vault"
)

// fakeMeshRuntime 注入可控 EasyTier 状态(overview 聚合的数据源;其余视图零值)。
type fakeMeshRuntime struct{ status *easytier.Status }

func (f *fakeMeshRuntime) EasyTierStatus(context.Context) *easytier.Status { return f.status }
func (f *fakeMeshRuntime) SupervisorSnapshot() easytier.Runtime            { return easytier.Runtime{} }
func (f *fakeMeshRuntime) ExternalMode() bool                              { return false }
func (f *fakeMeshRuntime) Binaries() easytier.BinStatus                    { return easytier.BinStatus{} }
func (f *fakeMeshRuntime) TriggerDownload() error                          { return nil }
func (f *fakeMeshRuntime) CredentialProvider() easytier.CredentialIssuer   { return nil }

// TestMeshOverviewExcludesSelf 验证集群页节点表不含本节点自身:EasyTier 链路表恒不含
// 本机,自身行(node_id 即本机的误登记行,或虚拟 IP 与本机相同的冲突行)永不匹配
// 链路 → 恒显离线;overview 按 node_id 与虚拟 IP 双重识别并排除。
func TestMeshOverviewExcludesSelf(t *testing.T) {
	st := testStoreAuth(t)
	svc := auth.NewService(st.DB, nil)
	if err := svc.Bootstrap("admin", "testpass", ""); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	v := vault.New(st.DB, testMasterKey())
	psvc := project.New(st.DB, v, stubProber{branch: "main"})
	rsvc := run.New(st.DB)
	pool := run.NewWorkerPool(rsvc)
	pool.Start()
	t.Cleanup(func() { pool.Stop(context.Background()) })

	meshSvc := mesh.New(st.DB, v)
	revs := pushsource.New(st.DB)
	blobs, err := artifactstore.New(t.TempDir())
	if err != nil {
		t.Fatalf("artifactstore: %v", err)
	}
	receiver := mesh.NewReceiver(psvc, blobs, nil, revs)
	runtime := &fakeMeshRuntime{status: &easytier.Status{
		OK:     true,
		SelfIP: "10.1.1.1",
		Links:  []easytier.Link{{VirtualIP: "10.1.1.2", Hostname: "beta", LatencyMS: 5}},
	}}
	deps := NewMeshDeps(meshSvc, receiver, mesh.NewClient(meshSvc), psvc, rsvc, pool,
		nil, nil, nil, nil, revs, nil, 8080).WithRuntime(runtime)
	srv := httptest.NewServer(New(testWebFSAuth(), svc,
		WithVault(v), WithProjects(psvc), WithRuns(rsvc, pool), WithMesh(deps)))
	t.Cleanup(srv.Close)

	settings := enableMesh(t, meshSvc)

	// 三类登记行:本机自身(node_id 相同)、虚拟 IP 冲突(IP 与本机相同)、正常对端。
	if err := meshSvc.ApplyHello(context.Background(), "10.1.1.1", mesh.HelloInfo{
		NodeID: settings.NodeID, Name: "self-ghost", PublicKey: settings.PublicKey, APIPort: 8080,
	}); err != nil {
		t.Fatalf("apply self hello: %v", err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("genkey: %v", err)
	}
	if err := meshSvc.ApplyHello(context.Background(), "10.1.1.1", mesh.HelloInfo{
		NodeID: "peer-conflict", Name: "conflict", PublicKey: hex.EncodeToString(pub), APIPort: 8080,
	}); err != nil {
		t.Fatalf("apply conflict hello: %v", err)
	}
	registerPeer(t, meshSvc, "beta") // 10.1.1.2 / peer-beta,有链路

	client := newTestClient(t)
	csrf := loginWithClient(t, client, srv.URL)
	resp := doJSON(t, client, http.MethodGet, srv.URL+"/api/mesh/overview", csrf, "")
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("overview status = %d, want 200", resp.StatusCode)
	}
	var out struct {
		Peers []struct {
			NodeID   string  `json:"nodeId"`
			Online   bool    `json:"online"`
			LinkType string  `json:"linkType"`
			Latency  float64 `json:"latencyMs"`
		} `json:"peers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode overview: %v", err)
	}
	if len(out.Peers) != 1 || out.Peers[0].NodeID != "peer-beta" {
		t.Fatalf("peers = %+v, want 仅 beta(自身行与 IP 冲突行都应排除)", out.Peers)
	}
	if p := out.Peers[0]; !p.Online || p.LinkType != "p2p" || p.Latency != 5 {
		t.Fatalf("beta 行状态错误(应在线 p2p 5ms):%+v", p)
	}
}

// TestMeshClientConfigExportSecureMode 验证导出文件携带 Secure Mode 开关:
// pwclient 必须与服务端同模式组网,否则旧握手客户端虽显示在线但数据面被丢弃。
func TestMeshClientConfigExportSecureMode(t *testing.T) {
	srv, meshSvc, _ := setupCredServer(t)
	ctx := context.Background()
	enabled, name, secret := true, "prod-net", "topsecret"
	peers := []string{"tcp://1.2.3.4:11010"}

	save := func(secure bool) {
		t.Helper()
		if _, err := meshSvc.SaveSettings(ctx, mesh.SaveSettingsInput{
			Enabled: &enabled, SecureMode: &secure, NetworkName: &name,
			NetworkSecret: &secret, Peers: &peers,
		}); err != nil {
			t.Fatalf("save settings(secure=%t): %v", secure, err)
		}
	}
	// 登录一次,后续复用会话 cookie。
	client := newTestClient(t)
	_ = loginAs(t, client, srv.URL, "admin", "testpass")

	fetch := func() clientConfigExport {
		t.Helper()
		resp, err := client.Get(srv.URL + "/api/mesh/client-config")
		if err != nil {
			t.Fatalf("export: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("export status = %d: %s", resp.StatusCode, raw)
		}
		var doc clientConfigExport
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("decode yaml: %v\n%s", err, raw)
		}
		return doc
	}

	save(true)
	doc := fetch()
	if !doc.Join.SecureMode || doc.Join.NetworkName != name || doc.Join.NetworkSecret != secret {
		t.Fatalf("开启 Secure Mode 导出异常:%+v", doc.Join)
	}

	// 关闭后导出也应同步为 false(客户端据此回到旧模式,避免错误开启后连不上旧服务端)。
	save(false)
	if doc := fetch(); doc.Join.SecureMode {
		t.Fatalf("关闭 Secure Mode 后导出仍为 true:%+v", doc.Join)
	}
}

// TestMeshSettingsListenWss443 覆盖 wss 443 监听设置链路:PUT/GET 回读、翻转前的
// 443 探测守卫(不可绑定 409 拒绝、可绑定放行)、已开启状态重存不重复拦截。
func TestMeshSettingsListenWss443(t *testing.T) {
	srv, _, _ := setupCredServer(t)
	client := newTestClient(t)
	csrf := loginWithClient(t, client, srv.URL)

	put := func(on bool, probe easytier.PortProbe) *http.Response {
		t.Helper()
		old := probeTCPPort
		probeTCPPort = func(int) easytier.PortProbe { return probe }
		t.Cleanup(func() { probeTCPPort = old })
		return doJSON(t, client, http.MethodPut, srv.URL+"/api/mesh/settings", csrf,
			fmt.Sprintf(`{"listenWss443": %t}`, on))
	}

	// 翻转 false→true 且探测不可用:409,设置未落库。
	resp := put(true, easytier.PortProbe{Available: false, Reason: "in_use", Detail: "nginx(pid 1)"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("探测不可用时 status = %d, want 409", resp.StatusCode)
	}
	resp.Body.Close()
	get := func() bool {
		t.Helper()
		r := doJSON(t, client, http.MethodGet, srv.URL+"/api/mesh/settings", csrf, "")
		defer r.Body.Close()
		var out struct {
			ListenWss443 bool `json:"listenWss443"`
		}
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatalf("decode settings: %v", err)
		}
		return out.ListenWss443
	}
	if get() {
		t.Fatal("409 拒绝后 listenWss443 不应落库")
	}

	// 探测通过:保存成功且回读为 true。
	resp = put(true, easytier.PortProbe{Available: true})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("探测可用时 status = %d, want 200", resp.StatusCode)
	}
	if !get() {
		t.Fatal("保存成功后 listenWss443 应回读为 true")
	}

	// 已开启状态下重存 true(其他字段场景):不再探测、不再拦截(探测仅翻转时执行)。
	resp = put(true, easytier.PortProbe{Available: false, Reason: "in_use"})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("已开启重存 status = %d, want 200(不重复拦截)", resp.StatusCode)
	}

	// 关闭恒放行(无探测语义)。
	resp = put(false, easytier.PortProbe{})
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || get() {
		t.Fatalf("关闭应直接生效: status=%d", resp.StatusCode)
	}
}

// TestMeshWss443Check 端点回显探测结果(前端勾选时的即时预检数据源)。
func TestMeshWss443Check(t *testing.T) {
	srv, _, _ := setupCredServer(t)
	client := newTestClient(t)
	csrf := loginWithClient(t, client, srv.URL)

	old := probeTCPPort
	probeTCPPort = func(int) easytier.PortProbe {
		return easytier.PortProbe{Available: false, Reason: "in_use", Detail: "nginx(pid 1)"}
	}
	t.Cleanup(func() { probeTCPPort = old })

	resp := doJSON(t, client, http.MethodGet, srv.URL+"/api/mesh/wss443-check", csrf, "")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("wss443-check status = %d, want 200", resp.StatusCode)
	}
	var out struct {
		Available bool   `json:"available"`
		Reason    string `json:"reason"`
		Detail    string `json:"detail"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode wss443-check: %v", err)
	}
	if out.Available || out.Reason != "in_use" || out.Detail != "nginx(pid 1)" {
		t.Fatalf("wss443-check = %+v, want 不可用+占用详情", out)
	}
}
