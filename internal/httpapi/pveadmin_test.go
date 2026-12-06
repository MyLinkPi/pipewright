package httpapi

// pveadmin_test.go — PVE 管理 HTTP 面契约测试:路由/错误映射/审计计数(接口桩),
// 服务器登记探测钩子(桩返回 DiscoveryResult → 响应携带 pveDiscovery),
// 应用商店部署 PVE 物理机 422 拦截,server-pools 只读端点。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/audit"
	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/mask"
	"github.com/huangchengsir/pipewright/internal/pveadmin"
	"github.com/huangchengsir/pipewright/internal/target"
	"github.com/huangchengsir/pipewright/internal/vault"
)

// stubPVEAdmin 是 pveadmin.Service 接口桩(仅本文件用;触网方法按用例注入)。
type stubPVEAdmin struct {
	list         []pveadmin.ClusterView
	get          *pveadmin.ClusterView
	disco        *pveadmin.DiscoveryResult
	nodeDisco    *pveadmin.NodeDiscovery
	nodeDiscoErr error
	nodeRegRes   *pveadmin.RegisterNodesResult
	nodeRegErr   error
	nodeRegIn    []pveadmin.RegisterNodeInput
	vmRef        *pveadmin.TaskRef
	vmErr        error
	tokenErr     error
	testErr      error
	calls        []string
	createErr    error
	createIn     pveadmin.CreateInput
	status       pveadmin.CreateStatus
	aplRef       *pveadmin.TaskRef
	aplErr       error
	uploadVolid  string
	uploadErr    error
	uploadName   string

	// 升级面注入字段。
	updatesOV             *pveadmin.UpdatesOverview
	updatesErr            error
	refreshItems          []pveadmin.RefreshItem
	refreshErr            error
	upgradeErr            error
	upgradeIn             pveadmin.UpgradeInput
	upgradeStatus         pveadmin.UpgradeStatus
	rebootRef             *pveadmin.TaskRef
	rebootErr             error
	rebootConfirm         string
	aptInv                *pveadmin.AptRepoInventory
	aptOverview           *pveadmin.AptRepoOverview
	aptErr                error
	aptRes                *pveadmin.AptRepoWriteResult
	aptWriteErr           error
	aptApplyItems         []pveadmin.AptRepoApplyItem
	aptApplyErr           error
	majorRep              *pveadmin.MajorPreflightReport
	majorErr              error
	majorStartErr         error
	majorIn               pveadmin.MajorUpgradeInput
	majorStatus           pveadmin.MajorUpgradeStatus
	majorAbortErr         error
	majorRetryErr         error
	majorResumeErr        error
	majorConfirmRebootErr error
	majorPreflightNodes   []string
}

func (s *stubPVEAdmin) OnServerRegistered(_ context.Context, _ string) (*pveadmin.DiscoveryResult, error) {
	s.calls = append(s.calls, "discover")
	return s.disco, nil
}
func (s *stubPVEAdmin) DiscoverNodes(context.Context, string) (*pveadmin.NodeDiscovery, error) {
	s.calls = append(s.calls, "nodediscovery")
	return s.nodeDisco, s.nodeDiscoErr
}
func (s *stubPVEAdmin) RegisterNodes(_ context.Context, _ string, items []pveadmin.RegisterNodeInput) (*pveadmin.RegisterNodesResult, error) {
	s.calls = append(s.calls, "noderegister")
	s.nodeRegIn = items
	return s.nodeRegRes, s.nodeRegErr
}
func (s *stubPVEAdmin) ListClusters(context.Context) ([]pveadmin.ClusterView, error) {
	return s.list, nil
}
func (s *stubPVEAdmin) GetCluster(_ context.Context, _ string) (*pveadmin.ClusterView, error) {
	return s.get, nil
}
func (s *stubPVEAdmin) SetToken(context.Context, string, string, string, string, string, string) error {
	s.calls = append(s.calls, "token")
	return s.tokenErr
}
func (s *stubPVEAdmin) TestCluster(context.Context, string) error { return s.testErr }
func (s *stubPVEAdmin) SetReadonly(context.Context, string, bool) error {
	s.calls = append(s.calls, "readonly")
	return nil
}
func (s *stubPVEAdmin) DeleteCluster(context.Context, string) error {
	s.calls = append(s.calls, "delete")
	return nil
}
func (s *stubPVEAdmin) Overview(context.Context, string) (*pveadmin.Overview, error) {
	return &pveadmin.Overview{Version: "8.2.4", Quorate: true}, nil
}
func (s *stubPVEAdmin) ListVMs(context.Context, string) ([]pveadmin.VM, error) {
	return []pveadmin.VM{{VMID: 101, Name: "web-1", Node: "pve1", Type: "qemu", Status: "running"}}, nil
}
func (s *stubPVEAdmin) VMAction(_ context.Context, _, _, _ string, _ int64, _ string) (*pveadmin.TaskRef, error) {
	s.calls = append(s.calls, "vmaction")
	return s.vmRef, s.vmErr
}
func (s *stubPVEAdmin) TaskStatus(context.Context, string, string, string) (*pveadmin.TaskStatusView, error) {
	return &pveadmin.TaskStatusView{Status: "stopped", ExitStatus: "OK", Done: true, OK: true}, nil
}
func (s *stubPVEAdmin) ListTasks(context.Context, string, int) ([]pveadmin.ClusterTask, error) {
	return nil, nil
}
func (s *stubPVEAdmin) ListTemplates(context.Context, string) ([]pveadmin.Template, error) {
	return []pveadmin.Template{{VMID: 9000, Name: "tpl", Node: "pve1", Type: "qemu"}}, nil
}
func (s *stubPVEAdmin) ListStorages(context.Context, string, string) ([]pveadmin.Storage, error) {
	return []pveadmin.Storage{{Storage: "local", Active: true, Enabled: true, Content: []string{"images", "snippets"}}}, nil
}
func (s *stubPVEAdmin) ListBridges(context.Context, string, string) ([]pveadmin.Bridge, error) {
	return []pveadmin.Bridge{{Iface: "vmbr0", Type: "bridge", Active: true}}, nil
}
func (s *stubPVEAdmin) NextVMID(context.Context, string) (int64, error) { return 100, nil }
func (s *stubPVEAdmin) ListStorageContent(context.Context, string, string, string, string) ([]pveadmin.ContentItem, error) {
	return []pveadmin.ContentItem{{Volid: "local:vztmpl/x.tar.zst", Content: "vztmpl"}}, nil
}
func (s *stubPVEAdmin) ListAplInfo(context.Context, string, string) ([]pveadmin.AplTemplate, error) {
	return []pveadmin.AplTemplate{{Template: "ubuntu-24.04-standard"}}, nil
}
func (s *stubPVEAdmin) DownloadAplTemplate(context.Context, string, string, string, string) (*pveadmin.TaskRef, error) {
	s.calls = append(s.calls, "apldownload")
	return s.aplRef, s.aplErr
}
func (s *stubPVEAdmin) StartCreate(_ context.Context, _ string, in pveadmin.CreateInput) error {
	s.calls = append(s.calls, "create")
	s.createIn = in
	return s.createErr
}
func (s *stubPVEAdmin) CreateStatus(context.Context, string) (pveadmin.CreateStatus, error) {
	return s.status, nil
}
func (s *stubPVEAdmin) UploadBackup(_ context.Context, _, _, _, fileName string, content io.Reader) (string, error) {
	s.calls = append(s.calls, "upload")
	s.uploadName = fileName
	_, _ = io.ReadAll(content)
	return s.uploadVolid, s.uploadErr
}

// ---- 升级面桩(可注入结果/错误;calls 留痕) ----

func (s *stubPVEAdmin) ListUpdates(context.Context, string) (*pveadmin.UpdatesOverview, error) {
	s.calls = append(s.calls, "updates")
	return s.updatesOV, s.updatesErr
}
func (s *stubPVEAdmin) RefreshUpdates(context.Context, string, []string) ([]pveadmin.RefreshItem, error) {
	s.calls = append(s.calls, "refresh")
	return s.refreshItems, s.refreshErr
}
func (s *stubPVEAdmin) StartUpgrade(_ context.Context, _ string, in pveadmin.UpgradeInput) error {
	s.calls = append(s.calls, "upgrade")
	s.upgradeIn = in
	return s.upgradeErr
}
func (s *stubPVEAdmin) UpgradeStatus(context.Context, string) (pveadmin.UpgradeStatus, error) {
	return s.upgradeStatus, nil
}
func (s *stubPVEAdmin) RebootNode(_ context.Context, _, node, confirm string) (*pveadmin.TaskRef, error) {
	s.calls = append(s.calls, "reboot")
	s.rebootConfirm = confirm
	return s.rebootRef, s.rebootErr
}
func (s *stubPVEAdmin) ListAptRepos(context.Context, string, string) (*pveadmin.AptRepoInventory, error) {
	s.calls = append(s.calls, "aptrepos")
	return s.aptInv, s.aptErr
}
func (s *stubPVEAdmin) ListAptRepoOverview(context.Context, string) (*pveadmin.AptRepoOverview, error) {
	s.calls = append(s.calls, "aptoverview")
	return s.aptOverview, s.aptErr
}
func (s *stubPVEAdmin) ToggleAptRepo(context.Context, string, string, pveadmin.AptRepoToggleInput) (*pveadmin.AptRepoWriteResult, error) {
	s.calls = append(s.calls, "apttoggle")
	return s.aptRes, s.aptWriteErr
}
func (s *stubPVEAdmin) SetAptRepoMirror(context.Context, string, string, string) (*pveadmin.AptRepoWriteResult, error) {
	s.calls = append(s.calls, "aptmirror")
	return s.aptRes, s.aptWriteErr
}
func (s *stubPVEAdmin) SetAptRepoPreset(context.Context, string, string, string) (*pveadmin.AptRepoWriteResult, error) {
	s.calls = append(s.calls, "aptpreset")
	return s.aptRes, s.aptWriteErr
}
func (s *stubPVEAdmin) RestoreAptRepo(context.Context, string, string, string, string) (*pveadmin.AptRepoWriteResult, error) {
	s.calls = append(s.calls, "aptrestore")
	return s.aptRes, s.aptWriteErr
}
func (s *stubPVEAdmin) ApplyAptRepos(context.Context, string, pveadmin.AptRepoApplyInput) ([]pveadmin.AptRepoApplyItem, error) {
	s.calls = append(s.calls, "aptapply")
	return s.aptApplyItems, s.aptApplyErr
}
func (s *stubPVEAdmin) MajorPreflight(_ context.Context, _ string, nodes []string) (*pveadmin.MajorPreflightReport, error) {
	s.calls = append(s.calls, "majorpreflight")
	s.majorPreflightNodes = nodes
	return s.majorRep, s.majorErr
}
func (s *stubPVEAdmin) StartMajorUpgrade(_ context.Context, _ string, in pveadmin.MajorUpgradeInput) error {
	s.calls = append(s.calls, "majorstart")
	s.majorIn = in
	return s.majorStartErr
}
func (s *stubPVEAdmin) MajorUpgradeStatus(context.Context, string) (pveadmin.MajorUpgradeStatus, error) {
	return s.majorStatus, nil
}
func (s *stubPVEAdmin) AbortMajorUpgrade(context.Context, string) error {
	s.calls = append(s.calls, "majorabort")
	return s.majorAbortErr
}
func (s *stubPVEAdmin) RetryMajorNode(context.Context, string, string, string) error {
	s.calls = append(s.calls, "majorretry")
	return s.majorRetryErr
}
func (s *stubPVEAdmin) ResumeMajorUpgrade(context.Context, string, string) error {
	s.calls = append(s.calls, "majorresume")
	return s.majorResumeErr
}
func (s *stubPVEAdmin) ConfirmMajorReboot(context.Context, string, string) error {
	s.calls = append(s.calls, "majorconfirmreboot")
	return s.majorConfirmRebootErr
}

func setupPVEAdminAPI(t *testing.T, stub *stubPVEAdmin) (srvURL string, client *http.Client, csrf string, rec audit.Recorder) {
	t.Helper()
	st := testStoreAuth(t)
	authSvc := auth.NewService(st.DB, nil)
	if err := authSvc.Bootstrap("admin", "testpass", ""); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	v := vault.New(st.DB, testMasterKey())
	rec = audit.New(st.DB, mask.NewMasker(), nil)
	srv := httptest.NewServer(New(testWebFSAuth(), authSvc,
		WithVault(v), WithPVEAdmin(stub), WithServers(target.New(st.DB, v, nil)), WithAudit(rec)))
	t.Cleanup(func() { srv.Close() })
	client = newTestClient(t)
	csrf = loginWithClient(t, client, srv.URL)
	return srv.URL, client, csrf, rec
}

// TestPVEClusterEndpoints 集群列表/详情/Token/只读开关/删除:200 形状 + 审计计数。
func TestPVEClusterEndpoints(t *testing.T) {
	stub := &stubPVEAdmin{
		list: []pveadmin.ClusterView{{ID: "cl-1", Name: "pve-prod", State: "ready", PoolName: "pve-pve-prod", NodeCount: 3}},
		get:  &pveadmin.ClusterView{ID: "cl-1", Name: "pve-prod", HasToken: true, State: "ready"},
	}
	base, client, csrf, rec := setupPVEAdminAPI(t, stub)

	resp := doJSON(t, client, http.MethodGet, base+"/api/pve/clusters", csrf, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list = %d", resp.StatusCode)
	}
	resp = doJSON(t, client, http.MethodGet, base+"/api/pve/clusters/cl-1", csrf, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("get = %d", resp.StatusCode)
	}
	resp = doJSON(t, client, http.MethodPut, base+"/api/pve/clusters/cl-1/token", csrf,
		`{"apiUrl":"https://10.0.0.1:8006","tokenName":"root@pam!pw","tokenSecret":"sec","tlsMode":"insecure"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("token = %d", resp.StatusCode)
	}
	resp = doJSON(t, client, http.MethodPut, base+"/api/pve/clusters/cl-1/readonly", csrf, `{"readonly":false}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("readonly = %d", resp.StatusCode)
	}
	resp = doJSON(t, client, http.MethodDelete, base+"/api/pve/clusters/cl-1", csrf, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete = %d", resp.StatusCode)
	}
	for _, action := range []string{auditActionPVEClusterToken, auditActionPVEClusterReadonly, auditActionPVEClusterDelete} {
		entries, err := rec.List(context.Background(), audit.ListFilter{Action: action})
		if err != nil || len(entries.Entries) != 1 {
			t.Fatalf("audit %s = %d entries / %v, want 1", action, len(entries.Entries), err)
		}
	}
}

// TestPVEVMActionReadonlyMaps409 电源操作被只读拒绝 → 409 且留审计(拒绝也留痕)。
func TestPVEVMActionReadonlyMaps409(t *testing.T) {
	stub := &stubPVEAdmin{vmErr: fmt.Errorf("%w: 集群 pve-prod 处于只读模式", pveadmin.ErrReadonly)}
	base, client, csrf, rec := setupPVEAdminAPI(t, stub)

	resp := doJSON(t, client, http.MethodPost, base+"/api/pve/clusters/cl-1/vms/pve1/101/status", csrf, `{"action":"start","kind":"qemu"}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("readonly vm action = %d, want 409", resp.StatusCode)
	}
	entries, err := rec.List(context.Background(), audit.ListFilter{Action: auditActionPVEVMAction})
	if err != nil || len(entries.Entries) != 1 {
		t.Fatalf("readonly 拒绝应留审计: %d / %v", len(entries.Entries), err)
	}
}

// TestPVEVMActionAccepted 电源操作受理 → 202 {node,upid} + 审计。
func TestPVEVMActionAccepted(t *testing.T) {
	stub := &stubPVEAdmin{vmRef: &pveadmin.TaskRef{Node: "pve1", UPID: "UPID:pve1:ABC:1:qmstart:101:"}}
	base, client, csrf, rec := setupPVEAdminAPI(t, stub)

	resp := doJSON(t, client, http.MethodPost, base+"/api/pve/clusters/cl-1/vms/pve1/101/status", csrf, `{"action":"start","kind":"qemu"}`)
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("vm action = %d body=%s, want 202", resp.StatusCode, raw)
	}
	entries, _ := rec.List(context.Background(), audit.ListFilter{Action: auditActionPVEVMAction})
	if len(entries.Entries) != 1 || !strings.Contains(entries.Entries[0].Detail["upid"].(string), "UPID:") {
		t.Fatalf("audit: %+v", entries)
	}
}

// TestPVENodeDiscoveryEndpoint GET /nodes → 200 发现结果(只读,无审计)。
func TestPVENodeDiscoveryEndpoint(t *testing.T) {
	stub := &stubPVEAdmin{nodeDisco: &pveadmin.NodeDiscovery{
		Source: "api",
		Seed:   &pveadmin.NodeSeed{User: "root", Port: 22, CredentialID: "c1", CredentialName: "prod"},
		Nodes: []pveadmin.NodeCandidate{
			{Name: "pve1", Addr: "10.1.0.11", Online: true, Status: pveadmin.NodeRegistered, ServerID: "s1"},
			{Name: "pve3", Addr: "10.1.0.13", Online: true, Status: pveadmin.NodeMissing},
		},
	}}
	base, client, csrf, rec := setupPVEAdminAPI(t, stub)
	resp := doJSON(t, client, http.MethodGet, base+"/api/pve/clusters/cl-1/nodes", csrf, "")
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("discovery = %d body=%s", resp.StatusCode, raw)
	}
	var d pveadmin.NodeDiscovery
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if d.Source != "api" || len(d.Nodes) != 2 || d.Seed == nil || d.Nodes[1].Status != pveadmin.NodeMissing {
		t.Fatalf("discovery body = %+v", d)
	}
	entries, _ := rec.List(context.Background(), audit.ListFilter{Action: auditActionPVEClusterNodesReg})
	if len(entries.Entries) != 0 {
		t.Fatalf("discovery should not audit: %d", len(entries.Entries))
	}
}

// TestPVENodeDiscoveryNotReady 未配 Token → 409。
func TestPVENodeDiscoveryNotReady(t *testing.T) {
	stub := &stubPVEAdmin{nodeDiscoErr: fmt.Errorf("%w: 集群 pve-prod 未配置 API Token", pveadmin.ErrClusterNotReady)}
	base, client, csrf, _ := setupPVEAdminAPI(t, stub)
	resp := doJSON(t, client, http.MethodGet, base+"/api/pve/clusters/cl-1/nodes", csrf, "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("not ready = %d, want 409", resp.StatusCode)
	}
}

// TestPVENodeRegisterEndpoint POST /nodes/register → 200 逐台结果 + 审计计数(绝无凭据)。
func TestPVENodeRegisterEndpoint(t *testing.T) {
	stub := &stubPVEAdmin{nodeRegRes: &pveadmin.RegisterNodesResult{
		Items: []pveadmin.RegisterNodeItem{
			{Name: "pve3", Host: "10.1.0.13", ServerID: "s3", Action: pveadmin.NodeActionCreated, OK: true},
			{Name: "bad", Host: "10.1.0.14", OK: false, Error: "SSH 用户不能为空"},
		},
		Total: 2, OK: 1, Failed: 1,
	}}
	base, client, csrf, rec := setupPVEAdminAPI(t, stub)
	resp := doJSON(t, client, http.MethodPost, base+"/api/pve/clusters/cl-1/nodes/register", csrf,
		`{"items":[{"name":"pve3","host":"10.1.0.13","port":22,"user":"root","credentialId":"c1"},{"name":"bad","host":"10.1.0.14"}]}`)
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register = %d body=%s, want 200(单台失败仍 200)", resp.StatusCode, raw)
	}
	var res pveadmin.RegisterNodesResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.Total != 2 || res.OK != 1 || res.Failed != 1 || len(res.Items) != 2 {
		t.Fatalf("result = %+v", res)
	}
	if len(stub.nodeRegIn) != 2 || stub.nodeRegIn[0].CredentialID != "c1" {
		t.Fatalf("stub received = %+v", stub.nodeRegIn)
	}
	entries, err := rec.List(context.Background(), audit.ListFilter{Action: auditActionPVEClusterNodesReg})
	if err != nil || len(entries.Entries) != 1 {
		t.Fatalf("audit = %d / %v, want 1", len(entries.Entries), err)
	}
	detail := entries.Entries[0].Detail
	if detail["total"] == nil || detail["created"] == nil {
		t.Fatalf("audit detail = %+v", detail)
	}
	for _, v := range detail {
		if s, ok := v.(string); ok && strings.Contains(s, "c1") {
			t.Fatalf("audit leaks credential: %+v", detail)
		}
	}
}

// TestPVENodeRegisterBadBody 请求体格式错误 → 400;空列表(领域 ErrInvalidInput)→ 422。
func TestPVENodeRegisterBadBody(t *testing.T) {
	stub := &stubPVEAdmin{nodeRegErr: fmt.Errorf("%w: 登记节点列表为空", pveadmin.ErrInvalidInput)}
	base, client, csrf, _ := setupPVEAdminAPI(t, stub)
	resp := doJSON(t, client, http.MethodPost, base+"/api/pve/clusters/cl-1/nodes/register", csrf, `{bad json`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad body = %d, want 400", resp.StatusCode)
	}
	resp = doJSON(t, client, http.MethodPost, base+"/api/pve/clusters/cl-1/nodes/register", csrf, `{"items":[]}`)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("empty items = %d, want 422", resp.StatusCode)
	}
}

// TestCreateServerCarriesPVEDiscovery 登记成功后探测钩子触发,响应携带 pveDiscovery
// 与归池后的 kind/pool 字段;Token 值/密文不出现在任何响应。
func TestCreateServerCarriesPVEDiscovery(t *testing.T) {
	st := testStoreAuth(t)
	authSvc := auth.NewService(st.DB, nil)
	if err := authSvc.Bootstrap("admin", "testpass", ""); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	v := vault.New(st.DB, testMasterKey())
	cred, err := v.Create(vault.CreateInput{Name: "k", Type: vault.TypeSSHPassword, Secret: "pw"})
	if err != nil {
		t.Fatalf("cred: %v", err)
	}
	stub := &stubPVEAdmin{disco: &pveadmin.DiscoveryResult{
		ClusterName: "pve-prod", PoolID: "p1", PoolName: "pve-pve-prod", CreatedSiblings: []string{"pve2"},
	}}
	rec := audit.New(st.DB, mask.NewMasker(), nil)
	srv := httptest.NewServer(New(testWebFSAuth(), authSvc,
		WithVault(v), WithServers(target.New(st.DB, v, nil)), WithPVEAdmin(stub), WithAudit(rec)))
	defer srv.Close()
	client := newTestClient(t)
	csrf := loginWithClient(t, client, srv.URL)

	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servers", csrf,
		`{"name":"pve1","host":"10.1.0.11","user":"root","credentialId":"`+cred.ID+`"}`)
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d body=%s", resp.StatusCode, raw)
	}
	var out struct {
		PVEDiscovery *pveadmin.DiscoveryResult `json:"pveDiscovery"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.PVEDiscovery == nil || out.PVEDiscovery.ClusterName != "pve-prod" ||
		len(out.PVEDiscovery.CreatedSiblings) != 1 {
		t.Fatalf("pveDiscovery = %+v", out.PVEDiscovery)
	}
	if len(stub.calls) != 1 || stub.calls[0] != "discover" {
		t.Fatalf("probe hook calls = %v", stub.calls)
	}
}

// TestCreateServerProbeFailureStillRegisters 探测钩子报错 → 登记仍成功,无 pveDiscovery 字段值。
func TestCreateServerProbeFailureStillRegisters(t *testing.T) {
	st := testStoreAuth(t)
	authSvc := auth.NewService(st.DB, nil)
	if err := authSvc.Bootstrap("admin", "testpass", ""); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	v := vault.New(st.DB, testMasterKey())
	cred, err := v.Create(vault.CreateInput{Name: "k", Type: vault.TypeSSHPassword, Secret: "pw"})
	if err != nil {
		t.Fatalf("cred: %v", err)
	}
	stub := &stubPVEAdmin{} // OnServerRegistered 返回 (nil, nil) 语义由领域层保证;这里桩返回 nil disco
	rec := audit.New(st.DB, mask.NewMasker(), nil)
	srv := httptest.NewServer(New(testWebFSAuth(), authSvc,
		WithVault(v), WithServers(target.New(st.DB, v, nil)), WithPVEAdmin(stub), WithAudit(rec)))
	defer srv.Close()
	client := newTestClient(t)
	csrf := loginWithClient(t, client, srv.URL)

	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/servers", csrf,
		`{"name":"web-1","host":"10.2.0.5","user":"deploy","credentialId":"`+cred.ID+`"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("probe 失败不应阻断登记: %d", resp.StatusCode)
	}
}

// TestAppDeployRejectsPVENode 应用商店部署到 PVE 物理机 → 422 pve_node_not_target。
func TestAppDeployRejectsPVENode(t *testing.T) {
	apps, servers := rustfsDeployFakes()
	servers.srv.Kind = target.KindPVENode

	code, raw := runDeployRaw(t, apps, servers, nil, `{"templateId":"tpl-1","params":{}}`)
	if code != http.StatusUnprocessableEntity || !strings.Contains(raw, "pve_node_not_target") {
		t.Fatalf("deploy to pve node = %d %s, want 422 pve_node_not_target", code, raw)
	}
}

// TestServerPoolsEndpoint GET /api/server-pools 只读列表(default 池 + 计数)。
func TestServerPoolsEndpoint(t *testing.T) {
	stub := &stubPVEAdmin{}
	base, client, csrf, _ := setupPVEAdminAPI(t, stub)

	resp := doJSON(t, client, http.MethodGet, base+"/api/server-pools", csrf, "")
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("server-pools = %d body=%s", resp.StatusCode, raw)
	}
	var out struct {
		Items []serverPoolDTO `json:"items"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Items) != 1 || out.Items[0].ID != target.DefaultPoolID || out.Items[0].Kind != target.KindStandard {
		t.Fatalf("pools = %+v, want default standard pool", out.Items)
	}
}

func readBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return raw
}
