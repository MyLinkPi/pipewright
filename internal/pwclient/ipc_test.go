// ipc_test.go 覆盖 IPC 通道:token 鉴权、配置读写(密钥绝不回显)、导入、状态快照。
// 使用真实 loopback 监听(StartIPC 绑 127.0.0.1:0),下载器置 nil 防止触网。
package pwclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/mesh/easytier"
	"github.com/huangchengsir/pipewright/internal/version"
)

func newTestRuntime(t *testing.T) (*Runtime, string) {
	t.Helper()
	dir := t.TempDir()
	rt := NewRuntime(&Store{Path: filepath.Join(dir, "config.yaml")}, dir)
	rt.newDownloader = nil
	return rt, dir
}

func TestIPCTokenAndEndpoints(t *testing.T) {
	rt, dir := newTestRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := StartIPC(ctx, dir, rt); err != nil {
		t.Fatalf("start ipc: %v", err)
	}

	// 错误 token → 403;无 token → 403。
	cli, err := DialIPC(dir)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	bad := &IPCClient{Base: cli.Base, Token: "wrong-token", HTTP: cli.HTTP}
	if _, err := bad.Status(ctx); err == nil || !strings.Contains(err.Error(), "鉴权失败") {
		t.Fatalf("wrong token should fail: %v", err)
	}
	noTok := &IPCClient{Base: cli.Base, Token: "", HTTP: cli.HTTP}
	if _, err := noTok.Status(ctx); err == nil {
		t.Fatal("missing token should fail")
	}

	// 初始状态:未配置。
	snap, err := cli.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if snap.Configured || snap.Enabled {
		t.Fatalf("fresh state should be unconfigured: %+v", snap)
	}

	// 写配置(enabled + routes);GET 回显密钥只报存在性。
	enabled := true
	routes := []string{"192.168.30.0/24"}
	secret := "topsecret"
	view, err := cli.PutConfig(ctx, ConfigSetRequest{
		Enabled:       &enabled,
		NetworkName:   strPtr("prod-net"),
		NetworkSecret: &secret,
		Peers:         &[]string{"tcp://1.2.3.4:11010"},
		Routes:        &routes,
	})
	if err != nil {
		t.Fatalf("put config: %v", err)
	}
	if !view.Enabled || view.Join.NetworkName != "prod-net" || !view.Join.HasSecret {
		t.Fatalf("view mismatch: %+v", view)
	}
	if len(view.Routes) != 1 || view.Routes[0] != "192.168.30.0/24" {
		t.Fatalf("routes view: %v", view.Routes)
	}
	// 回显体里绝无密钥明文。
	raw, _ := getRaw(cli, "/api/config")
	if strings.Contains(raw, "topsecret") {
		t.Fatalf("config view leaks secret: %s", raw)
	}

	// 导入:替换 join 与 routes,enabled 自动置 true。
	view, err = cli.Import(ctx, exportSample, true)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if view.Join.NetworkName != "prod-net" || len(view.Routes) != 2 || !view.Enabled {
		t.Fatalf("import view: %+v", view)
	}
	// 导入后密钥更新为导出文件里的值(只写不读)。
	cfg, _ := rt.LoadConfig()
	if cfg.Join.NetworkSecret != "topsecret" || cfg.Join.Peers[0] != "tcp://1.2.3.4:11010" {
		t.Fatalf("import persisted wrong: %+v", cfg.Join)
	}

	// 断开:enabled=false。
	disabled := false
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{Enabled: &disabled}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if cfg, _ := rt.LoadConfig(); cfg.Enabled {
		t.Fatal("disable not persisted")
	}

	// SOCKS5:部分更新(启用+端口)→ 回显生效;关闭后端口保留;非法端口报错。
	on, port := true, 1080
	view, err = cli.PutConfig(ctx, ConfigSetRequest{Socks5Enabled: &on, Socks5Port: &port})
	if err != nil {
		t.Fatalf("socks5 put: %v", err)
	}
	if !view.Socks5.Enabled || view.Socks5.Port != 1080 {
		t.Fatalf("socks5 view: %+v", view.Socks5)
	}
	off := false
	view, err = cli.PutConfig(ctx, ConfigSetRequest{Socks5Enabled: &off})
	if err != nil || view.Socks5.Enabled || view.Socks5.Port != 1080 {
		t.Fatalf("socks5 off should keep port: %+v err=%v", view.Socks5, err)
	}
	badPort := 99999
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{Socks5Enabled: &on, Socks5Port: &badPort}); err == nil {
		t.Fatal("invalid socks5 port should error")
	}

	// 多出口代理:保存列表 → 回显与状态;端口重复被归一化拦截。
	proxies := []ProxyConfig{
		{Port: 1081, ExitNodes: []string{"10.126.126.2"}},
		{Port: 1082, ExitNodes: []string{"10.126.126.3", "10.126.126.4"}},
	}
	view, err = cli.PutConfig(ctx, ConfigSetRequest{Socks5Proxies: &proxies})
	if err != nil {
		t.Fatalf("proxies put: %v", err)
	}
	if len(view.Proxies) != 2 || view.Proxies[0].Port != 1081 || len(view.Proxies[1].ExitNodes) != 2 {
		t.Fatalf("proxies view: %+v", view.Proxies)
	}
	snap, err = cli.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if len(snap.Proxies) != 2 || snap.Proxies[0].Port != 1081 || len(snap.Proxies[0].ExitNodes) != 1 {
		t.Fatalf("proxies snapshot: %+v", snap.Proxies)
	}
	dup := []ProxyConfig{{Port: 1081}, {Port: 1081}}
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{Socks5Proxies: &dup}); err == nil {
		t.Fatal("duplicate proxy port should error")
	}
	empty := []ProxyConfig{}
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{Socks5Proxies: &empty}); err != nil {
		t.Fatalf("clear proxies: %v", err)
	}
	if cfg, _ := rt.LoadConfig(); len(cfg.Proxies) != 0 {
		t.Fatalf("proxies should be cleared: %+v", cfg.Proxies)
	}

	// 阿里云安全组:AK + 多组保存 → 回显(AK 非机密明文、SK 只报存在性);SK 空串 =
	// 保持;不完整的组行被归一化拦截;清空组保留 AK。
	akID, akSK := "LTAI-test", "sk-test"
	groups := []AliyunGroupConfig{
		{RegionID: "cn-hangzhou", SecurityGroupID: "sg-1", Description: "pw"},
		{RegionID: "cn-shanghai", SecurityGroupID: "sg-2", Description: "pw"},
	}
	view, err = cli.PutConfig(ctx, ConfigSetRequest{AliyunAccessKeyID: &akID,
		AliyunAccessKeySecret: &akSK, AliyunGroups: &groups})
	if err != nil {
		t.Fatalf("aliyun put: %v", err)
	}
	if view.Aliyun.AccessKeyID != "LTAI-test" || !view.Aliyun.HasSecret || len(view.Aliyun.Groups) != 2 {
		t.Fatalf("aliyun view: %+v", view.Aliyun)
	}
	raw, _ = getRaw(cli, "/api/config")
	if strings.Contains(raw, "sk-test") {
		t.Fatalf("config view leaks aliyun secret: %s", raw)
	}
	newAK, emptySK := "LTAI-2", ""
	view, err = cli.PutConfig(ctx, ConfigSetRequest{AliyunAccessKeyID: &newAK, AliyunAccessKeySecret: &emptySK})
	if err != nil || !view.Aliyun.HasSecret || view.Aliyun.AccessKeyID != "LTAI-2" {
		t.Fatalf("空 SK 应保持已存: %+v err=%v", view.Aliyun, err)
	}
	if cfg, _ := rt.LoadConfig(); cfg.Aliyun.AccessKeySecret != "sk-test" {
		t.Fatal("SK 被空串意外清除")
	}
	badGroups := []AliyunGroupConfig{{RegionID: "cn-hangzhou"}}
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{AliyunGroups: &badGroups}); err == nil {
		t.Fatal("不完整的安全组行应报错")
	}
	emptyGroups := []AliyunGroupConfig{}
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{AliyunGroups: &emptyGroups}); err != nil {
		t.Fatalf("清空安全组: %v", err)
	}
	if cfg, _ := rt.LoadConfig(); len(cfg.Aliyun.Groups) != 0 || cfg.Aliyun.AccessKeyID != "LTAI-2" {
		t.Fatalf("组应被清空且 AK 保留: %+v", cfg.Aliyun)
	}

	// 日志环:写两条,尾部可见。
	_, _ = rt.LogWriter().Write([]byte("line-1\nline-2\n"))
	var logs map[string]any
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, cli.Base+"/api/logs?n=10", nil)
	req.Header.Set("Authorization", "Bearer "+cli.Token)
	resp, err := cli.HTTP.Do(req)
	if err != nil {
		t.Fatalf("logs: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(resp.Body).Decode(&logs); err != nil {
		t.Fatalf("logs decode: %v", err)
	}
	lines, _ := logs["lines"].([]any)
	if len(lines) == 0 || !strings.Contains(lines[len(lines)-1].(string), "line-2") {
		t.Fatalf("log tail wrong: %v", lines)
	}
}

// 升级检查端点:服务侧返回 UpdateInfo;快照带客户端版本/路径。
func TestIPCUpgradeCheck(t *testing.T) {
	rt, dir := newTestRuntime(t)
	rt.checkUpgrade = func(context.Context, bool) version.UpdateInfo {
		return version.UpdateInfo{Current: "v1.0.0", Latest: "v1.1.0", UpdateAvailable: true}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := StartIPC(ctx, dir, rt); err != nil {
		t.Fatalf("start ipc: %v", err)
	}
	cli, err := DialIPC(dir)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	info, err := cli.CheckUpgrade(ctx, false)
	if err != nil {
		t.Fatalf("check upgrade: %v", err)
	}
	if info.Latest != "v1.1.0" || !info.UpdateAvailable || info.Current != "v1.0.0" {
		t.Fatalf("升级检查回显不符: %+v", info)
	}

	snap, err := cli.Status(ctx)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if snap.ClientVersion != version.Version {
		t.Errorf("快照客户端版本 = %q,期望 %q", snap.ClientVersion, version.Version)
	}
	if snap.ClientPath == "" {
		t.Errorf("快照应带服务 exe 路径")
	}
}

func TestIPCInfoRemovedOnShutdown(t *testing.T) {
	rt, dir := newTestRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := StartIPC(ctx, dir, rt); err != nil {
		t.Fatalf("start ipc: %v", err)
	}
	infoPath := filepath.Join(dir, "ipc.json")
	if _, err := os.Stat(infoPath); err != nil {
		t.Fatalf("ipc.json should exist: %v", err)
	}
	cancel()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(infoPath); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("ipc.json should be removed after shutdown")
}

func getRaw(cli *IPCClient, path string) (string, error) {
	req, _ := http.NewRequest(http.MethodGet, cli.Base+path, nil)
	req.Header.Set("Authorization", "Bearer "+cli.Token)
	resp, err := cli.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	blob, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(blob), nil
}

func strPtr(s string) *string { return &s }

// TestIPCConfigViewJSONContract 锁定配置回显的 JSON 键名(与 StatusSnapshot 一致的小驼峰)
// 且密钥永不外泄 —— 新界面按这些键名渲染「配置总览」与逐项编辑表单。
func TestIPCConfigViewJSONContract(t *testing.T) {
	rt, dir := newTestRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := StartIPC(ctx, dir, rt); err != nil {
		t.Fatalf("start ipc: %v", err)
	}
	cli, err := DialIPC(dir)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	enabled := true
	relayOnly := true
	port := 1080
	exits := []string{"10.126.14.2"}
	proxies := []ProxyConfig{{Port: 1081, ExitNodes: []string{"10.126.14.2"}}}
	secret, akSK := "top-secret", "sk-secret"
	groups := []AliyunGroupConfig{{RegionID: "cn-hangzhou", SecurityGroupID: "sg-1", Description: "pw"}}
	aclGroups := []string{"admin"}
	aclSecrets := []GroupSecret{{Name: "admin", Secret: "acl-secret-value"}, {Name: "guest", Secret: "guest-acl-pw"}}
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{
		Enabled:               &enabled,
		NetworkName:           strPtr("net"),
		NetworkSecret:         &secret,
		RelayOnly:             &relayOnly,
		Groups:                &aclGroups,
		GroupSecrets:          &aclSecrets,
		Socks5Enabled:         &enabled,
		Socks5Port:            &port,
		Socks5ExitNodes:       &exits,
		Socks5Proxies:         &proxies,
		AliyunAccessKeyID:     strPtr("LTAI-x"),
		AliyunAccessKeySecret: &akSK,
		AliyunGroups:          &groups,
	}); err != nil {
		t.Fatalf("put config: %v", err)
	}

	raw, err := getRaw(cli, "/api/config")
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	for _, want := range []string{
		`"socks5":{"enabled":true,"port":1080,"exitNodes":["10.126.14.2"]}`,
		`"port":1081`,
		`"regionId":"cn-hangzhou"`,
		`"binDir":`,
		`"rpcAddr":`,
		`"relayOnly":true`,
		`"groups":["admin"]`,
		`"groupSecrets":[{"name":"admin","hasSecret":true},{"name":"guest","hasSecret":true}]`,
	} {
		if !strings.Contains(raw, want) {
			t.Fatalf("配置回显缺键 %s: %s", want, raw)
		}
	}
	for _, leak := range []string{`"Enabled"`, `"Port"`, `"ExitNodes"`, `"BinDir"`, `"RPCAddr"`, `"RegionID"`, `"HasSecret"`,
		"top-secret", "sk-secret", "acl-secret-value", "guest-acl-pw"} {
		if strings.Contains(raw, leak) {
			t.Fatalf("配置回显出现不应有的键/密钥 %q: %s", leak, raw)
		}
	}
}

// TestIPCAclGroups 覆盖身份组的 IPC 行为:保存 → 回显(仅组名与密钥存在性)与状态;
// 空密钥 = 保持同名已存密钥;所属组缺密钥被拦;清空;重新导入未携带组的导出文件时
// 保留本机组、携带时以文件为准。
func TestIPCAclGroups(t *testing.T) {
	rt, dir := newTestRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := StartIPC(ctx, dir, rt); err != nil {
		t.Fatalf("start ipc: %v", err)
	}
	cli, err := DialIPC(dir)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	secret := "acl-secret-value"
	members := []string{"admin"}
	secrets := []GroupSecret{{Name: "admin", Secret: secret}, {Name: "guest", Secret: "guest-acl-pw"}}
	view, err := cli.PutConfig(ctx, ConfigSetRequest{Groups: &members, GroupSecrets: &secrets})
	if err != nil {
		t.Fatalf("put groups: %v", err)
	}
	wantView := []groupSecretView{{Name: "admin", HasSecret: true}, {Name: "guest", HasSecret: true}}
	if len(view.Join.Groups) != 1 || view.Join.Groups[0] != "admin" || !reflect.DeepEqual(view.Join.GroupSecrets, wantView) {
		t.Fatalf("回显不符: %+v", view.Join)
	}
	raw, _ := getRaw(cli, "/api/config")
	if strings.Contains(raw, secret) || strings.Contains(raw, "guest-acl-pw") {
		t.Fatalf("配置回显泄露组密钥: %s", raw)
	}
	snap, err := cli.Status(ctx)
	if err != nil || len(snap.Join.Groups) != 1 || snap.Join.Groups[0] != "admin" {
		t.Fatalf("状态快照身份组不符: %+v err=%v", snap.Join, err)
	}

	// 空密钥 = 保持同名已存密钥(改所属组不必重填密钥)。
	members = []string{"admin", "guest"}
	noSecrets := []GroupSecret{{Name: "admin"}, {Name: "guest"}}
	if view, err = cli.PutConfig(ctx, ConfigSetRequest{Groups: &members, GroupSecrets: &noSecrets}); err != nil || len(view.Join.Groups) != 2 {
		t.Fatalf("保持已存密钥: %+v err=%v", view.Join, err)
	}
	if cfg, _ := rt.LoadConfig(); !reflect.DeepEqual(cfg.Join.GroupSecrets, secrets) {
		t.Fatalf("空密钥不应清除已存密钥: %+v", cfg.Join.GroupSecrets)
	}

	// 新增密钥行但没填密钥、且无同名已存密钥:被拦。
	orphan, orphanRows := []string{"admin", "dev"}, []GroupSecret{{Name: "admin"}, {Name: "dev"}}
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{Groups: &orphan, GroupSecrets: &orphanRows}); err == nil ||
		!strings.Contains(err.Error(), "组「dev」缺少组密钥") {
		t.Fatalf("缺密钥的新组应报错: %v", err)
	}
	// 所属组不在已知组里(只提交 groups):同样被拦。
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{Groups: &orphan}); err == nil ||
		!strings.Contains(err.Error(), "所属组「dev」缺少组密钥") {
		t.Fatalf("所属组缺密钥应报错: %v", err)
	}

	// 清空。
	empty, emptyRows := []string{}, []GroupSecret{}
	if view, err = cli.PutConfig(ctx, ConfigSetRequest{Groups: &empty, GroupSecrets: &emptyRows}); err != nil ||
		len(view.Join.Groups) != 0 || len(view.Join.GroupSecrets) != 0 {
		t.Fatalf("清空身份组: %+v err=%v", view.Join, err)
	}

	// 重新导入:导出文件未携带组 → 保留本机组;携带 → 以文件为准。
	members, secrets = []string{"admin"}, []GroupSecret{{Name: "admin", Secret: secret}}
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{Groups: &members, GroupSecrets: &secrets}); err != nil {
		t.Fatalf("恢复身份组: %v", err)
	}
	if _, err := cli.Import(ctx, exportSample, true); err != nil {
		t.Fatalf("import: %v", err)
	}
	if cfg, _ := rt.LoadConfig(); !reflect.DeepEqual(cfg.Join.Groups, members) || !reflect.DeepEqual(cfg.Join.GroupSecrets, secrets) {
		t.Fatalf("未携带组的导出文件不应清空本机组: %+v", cfg.Join)
	}
	withGroups := strings.Replace(exportSample, "routes:",
		"  groups:\n    - dev\n  groupSecrets:\n    - name: dev\n      secret: dev-pw-1\nroutes:", 1)
	view, err = cli.Import(ctx, withGroups, true)
	if err != nil || len(view.Join.Groups) != 1 || view.Join.Groups[0] != "dev" || len(view.Join.GroupSecrets) != 1 {
		t.Fatalf("携带组的导出文件应以文件为准: %+v err=%v", view.Join, err)
	}
}

// TestIPCStatusSnapshotJSONContract 端到端钉死 /api/status 的 JSON 键名(前端按此渲染)。
// 曾因前端把组网状态写成 easyTier(后端恒为 easytier)而整体读空:状态永远
// 「连接中…」、虚拟 IP 为空、在线对端 0 —— 所以整棵键路径都要与声明对齐,在此钉死。
// easytier 三路查询用 2026-10-29 Windows 实录用例注入(不触真机 CLI)。
func TestIPCStatusSnapshotJSONContract(t *testing.T) {
	rt, dir := newTestRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt.status = easytier.NewStatusProviderWithRunner(fakeEasyTierCLI(t))
	if err := rt.store.Save(Config{Enabled: true, Join: JoinConfig{NetworkName: "net", NetworkSecret: "s"}}); err != nil {
		t.Fatalf("seed config: %v", err)
	}
	if _, err := StartIPC(ctx, dir, rt); err != nil {
		t.Fatalf("start ipc: %v", err)
	}
	cli, err := DialIPC(dir)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	var payload map[string]any
	// Get 为 stale-while-revalidate:首次回空快照并后台采集,轮询至采集完成。
	var got map[string]struct{}
	for i := 0; i < 100; i++ {
		raw, err := getRaw(cli, "/api/status")
		if err != nil {
			t.Fatalf("get status: %v", err)
		}
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("解析状态快照: %v", err)
		}
		if strings.Contains(raw, `"easyTier"`) {
			t.Fatalf("状态快照出现前端未使用的键 easyTier: %s", raw)
		}
		got = map[string]struct{}{}
		collectJSONKeys("", payload, got)
		// 采齐的信号:嵌套结构都展开(空数组时只有父键)。
		_, viasOK := got["easytier.proxyRoutes.vias.ip"]
		_, linksOK := got["easytier.links.virtualIp"]
		if viasOK && linksOK {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, want := range statusSnapshotKeys {
		if _, ok := got[want]; !ok {
			t.Fatalf("状态快照缺键 %s(前端会静默读空),实际键集:%v", want, sortedKeys(got))
		}
	}
}

// statusSnapshotKeys 是 webclient/src/api/types.ts StatusSnapshot 声明的全部键路径
// (含嵌套)。改任一侧键名必须同步,否则本用例红。
var statusSnapshotKeys = []string{
	"configured", "enabled", "join", "routes", "socks5", "proxies", "supervisor",
	"easytier", "binaries", "service", "clientVersion", "clientPath", "securityGroup",
	"join.networkName", "join.hasSecret", "join.hasCredential", "join.secureMode",
	"join.peers", "join.virtualIp", "join.hostname", "join.groups",
	"socks5.exitNodes", "socks5.enabled", "socks5.port",
	"supervisor.running", "supervisor.lastErr", "supervisor.restarts", "supervisor.startedAt", "supervisor.adopted",
	"easytier.ok", "easytier.err", "easytier.selfIp", "easytier.hostname", "easytier.version",
	"easytier.links", "easytier.proxyCidrs", "easytier.proxyRoutes",
	"easytier.links.peerId", "easytier.links.virtualIp", "easytier.links.hostname", "easytier.links.version",
	"easytier.links.latencyMs", "easytier.links.lossRate", "easytier.links.rxBytes", "easytier.links.txBytes",
	"easytier.links.tunnel", "easytier.links.relay", "easytier.links.relayVia",
	"easytier.proxyRoutes.vias", "easytier.proxyRoutes.vias.ip", "easytier.proxyRoutes.vias.name",
	"easytier.proxyRoutes.vias.relay", "easytier.proxyRoutes.vias.relayVia",
	"binaries.corePath", "binaries.cliPath", "binaries.version", "binaries.downloading", "binaries.lastErr",
	"service.runningAs", "service.pid",
	"securityGroup.configured", "securityGroup.accessKeyId", "securityGroup.hasSecret",
	"securityGroup.groups", "securityGroup.lastIp", "securityGroup.lastRun",
	"securityGroup.lastErr", "securityGroup.results",
}

func fakeEasyTierCLI(t *testing.T) func(context.Context, []string) ([]byte, error) {
	t.Helper()
	responses := map[string]string{
		"node info": `{"peer_id":723949080,"ipv4_addr":"10.126.126.7/24","hostname":"DESKTOP-C3D6OPL","version":"2.6.4-8428a89d","config":"hostname = \"x\""}`,
		// 实录形态:本机行 cost=Local(应被剔除)、直连对端 p2p、中继对端 relay(N)。
		"peer list": `[
			{"cidr":"10.126.126.7/24","ipv4":"10.126.126.7","hostname":"DESKTOP-C3D6OPL","cost":"Local","lat_ms":"-","tunnel_proto":"-","id":"723949080","version":"2.6.4-8428a89d"},
			{"cidr":"10.126.126.1/24","ipv4":"10.126.126.1","hostname":"Shanghai01","cost":"p2p","lat_ms":"17.04","loss_rate":"0.0%","rx_bytes":"31.36 kB","tx_bytes":"35.17 kB","tunnel_proto":"tcp","id":"322781623","version":"2.6.4-8428a89d"},
			{"cidr":"10.126.126.3/24","ipv4":"10.126.126.3","hostname":"zhijiang","cost":"relay(2)","lat_ms":"18.00","loss_rate":"0.0%","rx_bytes":"0 B","tx_bytes":"0 B","tunnel_proto":"","id":"4243914704","version":"2.6.4-8428a89d"}
		]`,
		"route list": `[{"ipv4":"10.126.126.3/24","hostname":"zhijiang","proxy_cidrs":"10.101.16.35","next_hop_ipv4":"10.126.126.1/24","next_hop_hostname":"Shanghai01","path_len":2}]`,
	}
	return func(_ context.Context, args []string) ([]byte, error) {
		for i, a := range args {
			if a != "node" && a != "peer" && a != "route" {
				continue
			}
			verb := a + " " + args[i+1]
			if out, ok := responses[verb]; ok {
				return []byte(out), nil
			}
		}
		return nil, errors.New("unexpected easytier-cli query")
	}
}

// collectJSONKeys 递归收集 JSON 对象的键路径(数组取其元素展开,键路径不含量下标)。
func collectJSONKeys(prefix string, v any, out map[string]struct{}) {
	switch t := v.(type) {
	case map[string]any:
		for k, sub := range t {
			path := k
			if prefix != "" {
				path = prefix + "." + k
			}
			out[path] = struct{}{}
			collectJSONKeys(path, sub, out)
		}
	case []any:
		for _, sub := range t {
			collectJSONKeys(prefix, sub, out)
		}
	}
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestIPCPutConfigPartialUpdate 验证单项修改只提交变更字段时其余配置保持不变。
func TestIPCPutConfigPartialUpdate(t *testing.T) {
	rt, dir := newTestRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := StartIPC(ctx, dir, rt); err != nil {
		t.Fatalf("start ipc: %v", err)
	}
	cli, err := DialIPC(dir)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	name, host := "net-a", "host-a"
	peers := []string{"tcp://1.2.3.4:11010"}
	routes := []string{"10.0.0.0/8"}
	if _, err := cli.PutConfig(ctx, ConfigSetRequest{
		NetworkName: &name, Hostname: &host, Peers: &peers, Routes: &routes,
	}); err != nil {
		t.Fatalf("seed config: %v", err)
	}

	newHost := "host-b"
	view, err := cli.PutConfig(ctx, ConfigSetRequest{Hostname: &newHost})
	if err != nil {
		t.Fatalf("partial put: %v", err)
	}
	if view.Join.Hostname != "host-b" {
		t.Fatalf("hostname 未更新: %+v", view.Join)
	}
	if view.Join.NetworkName != "net-a" || len(view.Join.Peers) != 1 || view.Join.Peers[0] != "tcp://1.2.3.4:11010" {
		t.Fatalf("未提交字段被意外改动: %+v", view.Join)
	}
	if len(view.Routes) != 1 || view.Routes[0] != "10.0.0.0/8" {
		t.Fatalf("routes 被意外改动: %v", view.Routes)
	}
}

// TestIPCLogsSince 验证日志增量端点:首拉 reset + 后续只返回新增行。
func TestIPCLogsSince(t *testing.T) {
	rt, dir := newTestRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := StartIPC(ctx, dir, rt); err != nil {
		t.Fatalf("start ipc: %v", err)
	}
	cli, err := DialIPC(dir)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_, _ = rt.LogWriter().Write([]byte("a\nb\n"))
	chunk, err := cli.LogsSince(ctx, 0, 10)
	if err != nil {
		t.Fatalf("logs since: %v", err)
	}
	if !chunk.Reset || chunk.NextSeq < 2 || len(chunk.Lines) != 2 || chunk.Lines[0] != "a" || chunk.Lines[1] != "b" {
		t.Fatalf("首拉不符: %+v", chunk)
	}
	_, _ = rt.LogWriter().Write([]byte("c\n"))
	next, err := cli.LogsSince(ctx, chunk.NextSeq, 10)
	if err != nil {
		t.Fatalf("logs since 2: %v", err)
	}
	if next.Reset || len(next.Lines) != 1 || next.Lines[0] != "c" {
		t.Fatalf("增量不符: %+v", next)
	}
}

// TestIPCUpgradeStatus 验证升级进度端点:文件缺失返回空阶段,写入后回显。
func TestIPCUpgradeStatus(t *testing.T) {
	rt, dir := newTestRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := StartIPC(ctx, dir, rt); err != nil {
		t.Fatalf("start ipc: %v", err)
	}
	cli, err := DialIPC(dir)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	st, err := cli.UpgradeStatus(ctx)
	if err != nil || st.Phase != "" {
		t.Fatalf("缺失状态文件应返回空阶段: %+v err=%v", st, err)
	}
	if err := WriteUpgradeStatus(dir, UpgradeStatus{Phase: UpgradePhaseDownloading, Target: "v9.9.9"}); err != nil {
		t.Fatalf("write status: %v", err)
	}
	st, err = cli.UpgradeStatus(ctx)
	if err != nil || st.Phase != UpgradePhaseDownloading || st.Target != "v9.9.9" {
		t.Fatalf("升级状态回显不符: %+v err=%v", st, err)
	}
}
