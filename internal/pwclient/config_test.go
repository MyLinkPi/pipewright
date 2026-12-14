// config_test.go 覆盖配置归一化/持久化/导出导入的关键行为(纯文件操作,不触网)。
package pwclient

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestNormalizeValidatesAndFillsDefaults(t *testing.T) {
	// 非法 CIDR / 非法虚拟 IP 必须报错并带回原值(管理员/GUI 手输须即时反馈)。
	if _, err := Normalize(Config{Routes: []string{"192.168.30.0/24", "10.0.0.1/8", "not-a-cidr"}}); err == nil || !strings.Contains(err.Error(), "not-a-cidr") {
		t.Fatalf("invalid cidr should error with value: %v", err)
	}
	if _, err := Normalize(Config{Join: JoinConfig{VirtualIP: "999.1.2.3"}}); err == nil {
		t.Fatal("invalid virtual ip should error")
	}

	cfg, err := Normalize(Config{
		Join:   JoinConfig{NetworkName: " net ", NetworkSecret: " sec ", Peers: []string{" tcp://1.2.3.4:11010 ", "", "tcp://1.2.3.4:11010"}},
		Routes: []string{" 10.5.0.0/16 ", "10.5.0.0/16", ""},
	})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if cfg.Join.NetworkName != "net" || cfg.Join.NetworkSecret != "sec" {
		t.Fatalf("trim failed: %+v", cfg.Join)
	}
	if len(cfg.Join.Peers) != 1 || len(cfg.Routes) != 1 || cfg.Routes[0] != "10.5.0.0/16" {
		t.Fatalf("dedupe failed: peers=%v routes=%v", cfg.Join.Peers, cfg.Routes)
	}
	if cfg.EasyTier.RPCAddr != "127.0.0.1:15889" {
		t.Fatalf("rpc default not filled: %q", cfg.EasyTier.RPCAddr)
	}

	// SOCKS5:启用且未填端口 → 默认 1080;非法端口报错;关闭时端口保留。
	s5, serr := Normalize(Config{Socks5: Socks5Config{Enabled: true}})
	if serr != nil || s5.Socks5.Port != socks5DefaultPort {
		t.Fatalf("socks5 default port: %d err=%v", s5.Socks5.Port, serr)
	}
	if _, err := Normalize(Config{Socks5: Socks5Config{Enabled: true, Port: 70000}}); err == nil || !strings.Contains(err.Error(), "70000") {
		t.Fatalf("invalid socks5 port should error: %v", err)
	}
	kept := Config{Socks5: Socks5Config{Enabled: false, Port: 1080}}
	if out, _ := Normalize(kept); out.Socks5.Port != 1080 {
		t.Fatalf("disabled socks5 should keep port: %+v", out.Socks5)
	}
}

func TestStoreRoundtrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	store := &Store{Path: path}

	// 文件不存在 = 未配置态,非错误。
	if cfg, err := store.Load(); err != nil || cfg.Configured() {
		t.Fatalf("missing file should be zero config: %+v err=%v", cfg, err)
	}

	in := Config{
		Enabled: true,
		Join: JoinConfig{NetworkName: "prod", NetworkSecret: "s3cr3t",
			Peers: []string{"tcp://10.0.0.1:11010"}, Hostname: "my-pc"},
		Routes: []string{"192.168.30.0/24"},
	}
	if err := store.Save(in); err != nil {
		t.Fatalf("save: %v", err)
	}
	out, err := store.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !out.Enabled || out.Join.NetworkName != "prod" || out.Join.NetworkSecret != "s3cr3t" ||
		len(out.Join.Peers) != 1 || len(out.Routes) != 1 || !out.Configured() {
		t.Fatalf("roundtrip mismatch: %+v", out)
	}
	// 0600 权限(含明文密钥)。Windows/NTFS 不映射 Unix 权限位,仅非 Windows 校验。
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("config perm should be 0600: %v %v", fi.Mode().Perm(), err)
		}
	}
}

const exportSample = `join:
  networkName: prod-net
  networkSecret: topsecret
  secureMode: true
  peers:
    - tcp://1.2.3.4:11010
    - udp://5.6.7.8:11010
routes:
  - 192.168.30.0/24
  - 10.5.0.0/16
export:
  from: node-a
  nodeId: abc
  platformVersion: v1.2.3
`

func TestImportExport(t *testing.T) {
	join, routes, meta, err := ImportExport([]byte(exportSample))
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if join.NetworkName != "prod-net" || join.NetworkSecret != "topsecret" || len(join.Peers) != 2 {
		t.Fatalf("join mismatch: %+v", join)
	}
	// secureMode 字段客户端不消费(始终安全模式),导出文件带该字段也不影响导入。
	if len(routes) != 2 || meta.From != "node-a" || meta.PlatformVersion != "v1.2.3" {
		t.Fatalf("routes/meta mismatch: %v %+v", routes, meta)
	}

	// 缺密钥 → 明确报错。
	bad := strings.Replace(exportSample, "topsecret", "", 1)
	if _, _, _, err := ImportExport([]byte(bad)); err == nil || !strings.Contains(err.Error(), "密钥") {
		t.Fatalf("missing secret should error: %v", err)
	}
	// 非法网段 → 带原值报错。
	badRoutes := strings.Replace(exportSample, "10.5.0.0/16", "10.5.0.0/99", 1)
	if _, _, _, err := ImportExport([]byte(badRoutes)); err == nil || !strings.Contains(err.Error(), "10.5.0.0/99") {
		t.Fatalf("invalid route should error: %v", err)
	}
}

// TestCredentialJoin 验证临时凭据形态的配置与导入:credential 与 networkSecret 任一
// 即算配置完整;导出文件凭据形态可导入;两者皆缺报错;导入合并与回显存在性。
func TestCredentialJoin(t *testing.T) {
	// Configured:仅凭据即可。
	if !(Config{Join: JoinConfig{NetworkName: "n", Credential: "CRED", Peers: []string{"tcp://1.1.1.1:11010"}}}).Configured() {
		t.Fatal("仅凭据应视为已配置完整")
	}
	if (Config{Join: JoinConfig{NetworkName: "n", Peers: []string{"tcp://1.1.1.1:11010"}}}).Configured() {
		t.Fatal("密钥与凭据皆缺不应视为已配置")
	}

	// 导入:凭据形态(join.credential 替代 networkSecret)。
	credYAML := `join:
  networkName: prod-net
  credential: CRED-BASE64-KEY
  peers:
    - tcp://1.2.3.4:11010
routes:
  - 192.168.30.0/24
`
	join, routes, _, err := ImportExport([]byte(credYAML))
	if err != nil {
		t.Fatalf("凭据形态导入失败:%v", err)
	}
	if join.Credential != "CRED-BASE64-KEY" || join.NetworkSecret != "" || len(routes) != 1 {
		t.Fatalf("join 解析异常:%+v routes=%v", join, routes)
	}

	// 两者皆缺 → 报错(文案含凭据)。
	if _, _, _, err := ImportExport([]byte("join:\n  networkName: n\n  peers: []\n")); err == nil || !strings.Contains(err.Error(), "凭据") {
		t.Fatalf("缺认证应报错:%v", err)
	}

	// ImportJoin 合并:凭据落库,回显 hasCredential(内容绝不回显)。
	dir := t.TempDir()
	rt := NewRuntime(&Store{Path: filepath.Join(dir, "config.yaml")}, dir)
	rt.newDownloader = nil
	cfg, err := rt.ImportJoin([]byte(credYAML), true)
	if err != nil {
		t.Fatalf("import join: %v", err)
	}
	if !cfg.Configured() || cfg.Join.Credential != "CRED-BASE64-KEY" {
		t.Fatalf("导入后配置异常:%+v", cfg.Join)
	}
	view := toConfigView(cfg)
	if !view.Join.HasCredential || view.Join.HasSecret {
		t.Fatalf("回显存在性异常:%+v", view.Join)
	}

	// IPC 配置写入口:credential 只写不读(空串 = 保持)。
	if err := rt.SaveConfig(Config{Enabled: true, Join: JoinConfig{
		NetworkName: "n", NetworkSecret: "sec", Peers: []string{"tcp://1.1.1.1:11010"},
	}}); err != nil {
		t.Fatalf("save: %v", err)
	}
	saved, _ := rt.LoadConfig()
	saved.Join.Credential = "NEW-CRED"
	if err := rt.SaveConfig(saved); err != nil {
		t.Fatalf("save credential: %v", err)
	}
	reloaded, _ := rt.LoadConfig()
	if reloaded.Join.Credential != "NEW-CRED" || reloaded.Join.NetworkSecret != "sec" {
		t.Fatalf("凭据与密钥应可并存落盘:%+v", reloaded.Join)
	}
}

// TestClientArgsAlwaysSecureMode 验证客户端固定安全模式:无论导入文件是否带
// secureMode、写 true 还是写 false,主实例参数都必须含 --secure-mode true。
// 服务端开启 Secure Mode 后,旧模式客户端会握手成功但数据包被丢弃 —— 配置不允许关闭。
func TestClientArgsAlwaysSecureMode(t *testing.T) {
	cases := map[string]string{
		"无字段": `join:
  networkName: n
  networkSecret: s
  peers:
    - tcp://1.1.1.1:11010
`,
		"显式 false": `join:
  networkName: n
  networkSecret: s
  secureMode: false
  peers:
    - tcp://1.1.1.1:11010
`,
		"显式 true": `join:
  networkName: n
  networkSecret: s
  secureMode: true
  peers:
    - tcp://1.1.1.1:11010
`,
		"临时凭据": `join:
  networkName: n
  credential: CRED
  peers:
    - tcp://1.1.1.1:11010
`,
	}
	dir := t.TempDir()
	rt := NewRuntime(&Store{Path: filepath.Join(dir, "config.yaml")}, dir)
	rt.newDownloader = nil
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			join, _, _, err := ImportExport([]byte(raw))
			if err != nil {
				t.Fatalf("import: %v", err)
			}
			cfg := Config{Enabled: true, Join: join, EasyTier: EasyTierConfig{RPCAddr: "127.0.0.1:15889"}}
			args := rt.mainEasyTierConfig(cfg, "").Args()
			if !hasSecureModeArg(args) {
				t.Fatalf("配置 %q 下未生成 --secure-mode true:%v", name, args)
			}
		})
	}
}

// hasSecureModeArg 报告参数里是否带 --secure-mode true。
func hasSecureModeArg(args []string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--secure-mode" && args[i+1] == "true" {
			return true
		}
	}
	return false
}

func TestRuntimeImportJoin(t *testing.T) {
	dir := t.TempDir()
	rt := NewRuntime(&Store{Path: filepath.Join(dir, "config.yaml")}, dir)
	rt.newDownloader = nil // 测试不触网

	// 导入(并集模式):既有 routes 与导出 routes 合并去重,enabled 置 true。
	if err := rt.SaveConfig(Config{
		Enabled: false,
		Join:    JoinConfig{NetworkName: "old", NetworkSecret: "old-secret"},
		Routes:  []string{"10.5.0.0/16"},
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	cfg, err := rt.ImportJoin([]byte(exportSample), false)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if !cfg.Enabled || cfg.Join.NetworkName != "prod-net" || cfg.Join.NetworkSecret != "topsecret" {
		t.Fatalf("join not replaced: %+v", cfg)
	}
	if len(cfg.Routes) != 2 { // 10.5.0.0/16(既有)+ 192.168.30.0/24(导出)
		t.Fatalf("routes union: %v", cfg.Routes)
	}

	// 覆盖模式:routes 以导出文件为准。
	cfg2, err := rt.ImportJoin([]byte(exportSample), true)
	if err != nil || len(cfg2.Routes) != 2 {
		t.Fatalf("replace mode: %v err=%v", cfg2.Routes, err)
	}
	// 密钥只写不读:LoadConfig 返回明文(服务内使用),IPC 层的 toConfigView 才脱敏。
	view := toConfigView(cfg2)
	if view.Join.HasSecret != true {
		t.Fatalf("view should report hasSecret")
	}
	if !view.Join.SecureMode {
		t.Fatal("view 应回显 secureMode")
	}
}

// TestNormalizeSocks5ExitNodes 验证出口节点归一化:非法 IP 报错、去重保序、空白剔除。
func TestNormalizeSocks5ExitNodes(t *testing.T) {
	cfg, err := Normalize(Config{Socks5: Socks5Config{Enabled: true,
		ExitNodes: []string{" 10.126.126.2 ", "", "10.126.126.2", "10.126.126.3"}}})
	if err != nil {
		t.Fatalf("归一化失败:%v", err)
	}
	want := []string{"10.126.126.2", "10.126.126.3"}
	if len(cfg.Socks5.ExitNodes) != len(want) {
		t.Fatalf("exitNodes = %v, want %v", cfg.Socks5.ExitNodes, want)
	}
	for i := range want {
		if cfg.Socks5.ExitNodes[i] != want[i] {
			t.Fatalf("exitNodes[%d] = %q, want %q", i, cfg.Socks5.ExitNodes[i], want[i])
		}
	}
	if _, err := Normalize(Config{Socks5: Socks5Config{Enabled: true, ExitNodes: []string{"10.0.0.0/8"}}}); err == nil {
		t.Fatal("CIDR 形式的出口节点应报错(须为虚拟 IP)")
	}
}

// TestNormalizeProxies 验证多出口代理归一化:出口去重保序、端口冲突/重复/越界报错。
func TestNormalizeProxies(t *testing.T) {
	cfg, err := Normalize(Config{Socks5: Socks5Config{Enabled: true, Port: 1080},
		Proxies: []ProxyConfig{
			{Port: 1081, ExitNodes: []string{" 10.126.126.2 ", "10.126.126.2", "10.126.126.3"}},
			{Port: 1082},
		}})
	if err != nil {
		t.Fatalf("归一化失败:%v", err)
	}
	if len(cfg.Proxies) != 2 {
		t.Fatalf("proxies = %+v", cfg.Proxies)
	}
	want := []string{"10.126.126.2", "10.126.126.3"}
	if len(cfg.Proxies[0].ExitNodes) != len(want) || cfg.Proxies[0].ExitNodes[0] != want[0] || cfg.Proxies[0].ExitNodes[1] != want[1] {
		t.Fatalf("proxy0 exits = %v, want %v", cfg.Proxies[0].ExitNodes, want)
	}
	if len(cfg.Proxies[1].ExitNodes) != 0 {
		t.Fatalf("proxy1 exits should be empty: %v", cfg.Proxies[1].ExitNodes)
	}

	cases := []struct {
		name    string
		proxies []ProxyConfig
	}{
		{"端口重复", []ProxyConfig{{Port: 1081}, {Port: 1081}}},
		{"端口越界", []ProxyConfig{{Port: 0}}},
		{"端口超上限", []ProxyConfig{{Port: 70000}}},
		{"与主 SOCKS5 冲突", []ProxyConfig{{Port: 1080}}},
		{"出口非法 IP", []ProxyConfig{{Port: 1081, ExitNodes: []string{"not-an-ip"}}}},
	}
	for _, tc := range cases {
		base := Config{Socks5: Socks5Config{Enabled: true, Port: 1080}, Proxies: tc.proxies}
		if _, err := Normalize(base); err == nil {
			t.Fatalf("%s 应报错", tc.name)
		}
	}

	// 主 SOCKS5 未启用时不视为冲突(端口当前未占用)。
	if _, err := Normalize(Config{Socks5: Socks5Config{Enabled: false, Port: 1080},
		Proxies: []ProxyConfig{{Port: 1080}}}); err != nil {
		t.Fatalf("主代理停用时同端口不应报错:%v", err)
	}
}

func TestNormalizeAliyun(t *testing.T) {
	// 合法:trim、丢全空行、按 (regionId, sgId) 去重。
	cfg, err := Normalize(Config{Aliyun: AliyunConfig{
		AccessKeyID: " ak ", AccessKeySecret: " sk ",
		Groups: []AliyunGroupConfig{
			{RegionID: " cn-hangzhou ", SecurityGroupID: " sg-1 ", Description: " pw "},
			{}, // 全空行丢弃
			{RegionID: "cn-hangzhou", SecurityGroupID: "sg-1", Description: "dup"}, // 同组去重
			{RegionID: "cn-shanghai", SecurityGroupID: "sg-2", Description: "pw"},
		},
	}})
	if err != nil {
		t.Fatalf("归一化失败:%v", err)
	}
	if !cfg.AliyunReady() {
		t.Fatal("应视为已配置完整")
	}
	if cfg.Aliyun.AccessKeyID != "ak" || cfg.Aliyun.AccessKeySecret != "sk" {
		t.Fatalf("AK 应去空白:%+v", cfg.Aliyun)
	}
	if len(cfg.Aliyun.Groups) != 2 || cfg.Aliyun.Groups[0].SecurityGroupID != "sg-1" || cfg.Aliyun.Groups[0].Description != "pw" {
		t.Fatalf("groups = %+v", cfg.Aliyun.Groups)
	}

	cases := []struct {
		name   string
		aliyun AliyunConfig
	}{
		{"半行缺描述", AliyunConfig{AccessKeyID: "ak", AccessKeySecret: "sk",
			Groups: []AliyunGroupConfig{{RegionID: "cn-hangzhou", SecurityGroupID: "sg-1"}}}},
		{"配组缺 AK", AliyunConfig{AccessKeySecret: "sk",
			Groups: []AliyunGroupConfig{{RegionID: "cn-hangzhou", SecurityGroupID: "sg-1", Description: "pw"}}}},
		{"配组缺 SK", AliyunConfig{AccessKeyID: "ak",
			Groups: []AliyunGroupConfig{{RegionID: "cn-hangzhou", SecurityGroupID: "sg-1", Description: "pw"}}}},
	}
	for _, tc := range cases {
		if _, err := Normalize(Config{Aliyun: tc.aliyun}); err == nil {
			t.Fatalf("%s 应报错", tc.name)
		}
	}

	// 组为空时 AK 残留不拦(先填一半的场景);零值配置不 ready。
	cfg, err = Normalize(Config{Aliyun: AliyunConfig{AccessKeyID: "ak"}})
	if err != nil {
		t.Fatalf("空组 + 半 AK 不应报错:%v", err)
	}
	if cfg.AliyunReady() {
		t.Fatal("缺组/缺 SK 不应 ready")
	}
	if cfg, err := Normalize(Config{}); err != nil || cfg.AliyunReady() {
		t.Fatalf("零值配置应通过且不 ready:%v", err)
	}
}

// TestClientArgsRelayOnly 验证中转模式传参:join.relayOnly 开启 → easytier 参数含
// --disable-p2p true(仅连接配置的对端,其余节点经中继);默认关闭不传。
func TestClientArgsRelayOnly(t *testing.T) {
	dir := t.TempDir()
	rt := NewRuntime(&Store{Path: filepath.Join(dir, "config.yaml")}, dir)
	rt.newDownloader = nil
	base := Config{Enabled: true, EasyTier: EasyTierConfig{RPCAddr: "127.0.0.1:15889"},
		Join: JoinConfig{NetworkName: "n", NetworkSecret: "s", Peers: []string{"tcp://1.1.1.1:11010"}}}

	on := base
	on.Join.RelayOnly = true
	args := rt.mainEasyTierConfig(on, "").Args()
	found := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--disable-p2p" && args[i+1] == "true" {
			found = true
		}
	}
	if !found {
		t.Fatalf("relayOnly 开启应传 --disable-p2p true:%v", args)
	}

	args = rt.mainEasyTierConfig(base, "").Args()
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--disable-p2p" {
			t.Fatalf("默认关闭不应传 --disable-p2p:%v", args)
		}
	}
}

// TestStoreRoundtripRelayOnly 配置文件回环:relayOnly 经 Save/Load 不丢。
func TestStoreRoundtripRelayOnly(t *testing.T) {
	dir := t.TempDir()
	st := &Store{Path: filepath.Join(dir, "config.yaml")}
	cfg := Config{Enabled: true,
		Join: JoinConfig{NetworkName: "n", NetworkSecret: "s", Peers: []string{"tcp://1.1.1.1:11010"}, RelayOnly: true}}
	if err := st.Save(cfg); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := st.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !got.Join.RelayOnly {
		t.Fatalf("relayOnly 回环丢失: %+v", got.Join)
	}
}

// TestNormalizeAclGroups 验证身份组归一化:去空白/去空项/去重保序;所属组缺密钥、
// 行缺字段、同名密钥不一致、组名含空白或超长、密钥过短或含控制字符均带原值报错
// (EasyTier 对缺密钥的组静默忽略,必须在保存时拦下)。
func TestNormalizeAclGroups(t *testing.T) {
	cfg, err := Normalize(Config{Join: JoinConfig{
		Groups:       []string{" admin ", "dev", "admin", ""},
		GroupSecrets: []GroupSecret{{Name: " admin ", Secret: " admin-pw "}, {Name: "dev", Secret: "dev-pw"}, {Name: "guest", Secret: "guest-pw"}, {}},
	}})
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if got := cfg.Join.Groups; !reflect.DeepEqual(got, []string{"admin", "dev"}) {
		t.Fatalf("groups = %v", got)
	}
	// declares 含全部已知组(含本机未加入的 guest),空行丢弃。
	if len(cfg.Join.GroupSecrets) != 3 || cfg.Join.GroupSecrets[0] != (GroupSecret{Name: "admin", Secret: "admin-pw"}) {
		t.Fatalf("groupSecrets = %+v", cfg.Join.GroupSecrets)
	}

	cases := []struct {
		name string
		join JoinConfig
		want string
	}{
		{"所属组缺密钥", JoinConfig{Groups: []string{"admin"}}, "所属组「admin」缺少组密钥"},
		{"密钥行缺组名", JoinConfig{GroupSecrets: []GroupSecret{{Secret: "admin-pw"}}}, "缺少组名"},
		{"密钥行缺密钥", JoinConfig{GroupSecrets: []GroupSecret{{Name: "admin"}}}, "组「admin」缺少组密钥"},
		{"同名密钥不一致", JoinConfig{GroupSecrets: []GroupSecret{{Name: "admin", Secret: "admin-pw"}, {Name: "admin", Secret: "other-pw"}}}, "密钥不一致"},
		{"组名含空白", JoinConfig{GroupSecrets: []GroupSecret{{Name: "ad min", Secret: "admin-pw"}}}, "不能包含空白"},
		{"组名超长", JoinConfig{GroupSecrets: []GroupSecret{{Name: strings.Repeat("a", 65), Secret: "admin-pw"}}}, "超长"},
		{"密钥过短", JoinConfig{GroupSecrets: []GroupSecret{{Name: "admin", Secret: "abc"}}}, "至少 4 个字符"},
		{"密钥含控制字符", JoinConfig{GroupSecrets: []GroupSecret{{Name: "admin", Secret: "admin\x01pw"}}}, "控制字符"},
	}
	for _, tc := range cases {
		_, err := Normalize(Config{Join: tc.join})
		if err == nil || !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s 应报错含 %q: %v", tc.name, tc.want, err)
		}
	}

	// 未配置身份组:零值通过且归一为空列表。
	zero, err := Normalize(Config{})
	if err != nil || len(zero.Join.Groups) != 0 || len(zero.Join.GroupSecrets) != 0 {
		t.Fatalf("零值配置应通过且无身份组: %+v err=%v", zero.Join, err)
	}
}

// TestStoreRoundtripAclGroups 配置文件回环:所属组与组密钥经 Save/Load 不丢。
func TestStoreRoundtripAclGroups(t *testing.T) {
	dir := t.TempDir()
	st := &Store{Path: filepath.Join(dir, "config.yaml")}
	secrets := []GroupSecret{{Name: "admin", Secret: "admin-pw"}, {Name: "guest", Secret: "guest-pw"}}
	if err := st.Save(Config{Enabled: true, Join: JoinConfig{
		NetworkName: "n", NetworkSecret: "s", Peers: []string{"tcp://1.1.1.1:11010"},
		Groups:       []string{"admin"},
		GroupSecrets: secrets,
	}}); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := st.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !reflect.DeepEqual(got.Join.Groups, []string{"admin"}) || !reflect.DeepEqual(got.Join.GroupSecrets, secrets) {
		t.Fatalf("身份组回环不符: %+v", got.Join)
	}
}

// TestImportExportAclGroups 验证导出文件携带身份组时可导入(组随 join 段落地);
// 所属组缺密钥的导出文件在导入时即报错,不会静默丢组。
func TestImportExportAclGroups(t *testing.T) {
	withGroups := strings.Replace(exportSample, "routes:",
		"  groups:\n    - admin\n  groupSecrets:\n    - name: admin\n      secret: admin-pw\nroutes:", 1)
	join, _, _, err := ImportExport([]byte(withGroups))
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if !reflect.DeepEqual(join.Groups, []string{"admin"}) || !reflect.DeepEqual(join.GroupSecrets, []GroupSecret{{Name: "admin", Secret: "admin-pw"}}) {
		t.Fatalf("join 身份组不符: %+v", join)
	}

	missingSecret := strings.Replace(exportSample, "routes:", "  groups:\n    - admin\nroutes:", 1)
	if _, _, _, err := ImportExport([]byte(missingSecret)); err == nil || !strings.Contains(err.Error(), "所属组「admin」缺少组密钥") {
		t.Fatalf("所属组缺密钥应报错: %v", err)
	}
}

// TestClientArgsAclGroups 验证身份组经配置文件传给 easytier:启用时参数含 --config-file
// (落在数据目录)与 --disable-env-parsing;未启用时不传(命令行与以前完全一致)。
func TestClientArgsAclGroups(t *testing.T) {
	dir := t.TempDir()
	rt := NewRuntime(&Store{Path: filepath.Join(dir, "config.yaml")}, dir)
	rt.newDownloader = nil
	base := Config{Enabled: true, EasyTier: EasyTierConfig{RPCAddr: "127.0.0.1:15889"},
		Join: JoinConfig{NetworkName: "n", NetworkSecret: "s", Peers: []string{"tcp://1.1.1.1:11010"}}}

	on := base
	on.Join.Groups = []string{"admin"}
	on.Join.GroupSecrets = []GroupSecret{{Name: "admin", Secret: "admin-pw"}}
	args := rt.mainEasyTierConfig(on, "").Args()
	found := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--config-file" && args[i+1] == filepath.Join(dir, "acl-groups.toml") {
			found = true
		}
	}
	if !found || !slices.Contains(args, "--disable-env-parsing") {
		t.Fatalf("启用身份组应经 --config-file 传配置文件:%v", args)
	}

	for _, a := range rt.mainEasyTierConfig(base, "").Args() {
		if a == "--config-file" || a == "--disable-env-parsing" {
			t.Fatalf("未启用身份组不应传配置文件相关旗子")
		}
	}
}
