package easytier

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRPCAddrReachable 验证端口实测:监听中 → nil;端口未监听 → 报错(可落日志归因);
// 空地址 → 报错。
func TestRPCAddrReachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听:%v", err)
	}
	defer ln.Close()
	if err := RPCAddrReachable(ln.Addr().String()); err != nil {
		t.Fatalf("监听口应可达:%v", err)
	}
	addr := ln.Addr().String()
	ln.Close() // 腾出口后应立即变为不可连
	if err := RPCAddrReachable(addr); err == nil {
		t.Fatal("已关端口应报不可达")
	}
	if err := RPCAddrReachable(""); err == nil {
		t.Fatal("空地址应报错")
	}
}

// TestParseHelpFlags 验证 --help 输出 → 旗子集合解析:官方复数形态优先,历史单数兼容,
// 缺失/探测失败为不支持(保守)。
func TestParseHelpFlags(t *testing.T) {
	cases := []struct {
		name string
		out  string
		ok   bool
		want helpFlags
	}{
		{"官方复数", "--proxy-networks <CIDR>...\n--manual-routes <CIDR>... \n--socks5 <PORT>", true,
			helpFlags{proxyNetwork: "--proxy-networks", manualRoutes: true, socks5: true}},
		{"历史单数无socks5", "  --proxy-network <CIDR>", true,
			helpFlags{proxyNetwork: "--proxy-network"}},
		{"两者都没有", "--network-name <NAME>", true, helpFlags{}},
		{"安全模式", "--secure-mode [<SECURE_MODE>]", true, helpFlags{secureMode: true}},
		{"中转模式", "--disable-p2p [<DISABLE_P2P>]", true, helpFlags{disableP2P: true}},
		{"探测失败", "--proxy-networks whatever", false, helpFlags{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseHelpFlags(c.out, c.ok); got != c.want {
				t.Fatalf("parseHelpFlags = %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestBuildArgs 验证参数组装:基础参数序、DHCP/静态 IP 分支、peers、子网代理按探测到的
// 旗子名逐值重复传、manual-routes 逐值重复传且仅在支持时传递、socks5 仅在支持时传递。
func TestBuildArgs(t *testing.T) {
	base := Config{
		NetworkName:   "net",
		NetworkSecret: "sec",
		RPCAddr:       "127.0.0.1:15888",
		Hostname:      "h1",
		VirtualIP:     "10.1.1.5",
		Peers:         []string{"tcp://1.2.3.4:11010", ""},
		ProxyNetworks: []string{"192.168.30.0/24", ""},
		ManualRoutes:  []string{"10.5.0.0/16"},
		Socks5Port:    1080,
	}
	got := buildArgs(base, helpFlags{proxyNetwork: "--proxy-networks", manualRoutes: true, socks5: true})
	want := []string{
		"--network-name", "net",
		"--rpc-portal", "127.0.0.1:15888",
		"--hostname", "h1",
		"--private-mode", "true",
		"--network-secret", "sec",
		"-i", "10.1.1.5",
		"-p", "tcp://1.2.3.4:11010",
		"--proxy-networks", "192.168.30.0/24",
		"--manual-routes", "10.5.0.0/16",
		"--socks5", "1080",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildArgs = %v, want %v", got, want)
	}

	// DHCP 分支 + 单数旗子兼容 + 不支持 manual-routes/socks5 时忽略。
	dhcp := base
	dhcp.VirtualIP = ""
	got = buildArgs(dhcp, helpFlags{proxyNetwork: "--proxy-network"})
	if !containsPair(got, "--dhcp", "") {
		t.Fatalf("dhcp 分支缺少 --dhcp: %v", got)
	}
	if containsPair(got, "-i", "10.1.1.5") {
		t.Fatalf("dhcp 分支不应传静态 IP: %v", got)
	}
	if !containsPair(got, "--proxy-network", "192.168.30.0/24") {
		t.Fatalf("应按探测旗子名单数传参: %v", got)
	}
	if containsPair(got, "--proxy-networks", "192.168.30.0/24") {
		t.Fatalf("单数旗子形态下不应出现复数参数: %v", got)
	}
	assertFlagAbsent(t, got, "--manual-routes", "manual-routes 不支持时不应传参")
	assertFlagAbsent(t, got, "--socks5", "socks5 不支持时不应传参")

	// 未知子网代理旗子(二进制不支持)→ 不传代理参数;socks5 关闭(0)→ 不传。
	noSocks := base
	noSocks.Socks5Port = 0
	got = buildArgs(noSocks, helpFlags{})
	assertFlagAbsent(t, got, "--proxy-network", "不支持子网代理时不应传参")
	assertFlagAbsent(t, got, "--socks5", "socks5 关闭时不应传参")
}

// TestBuildArgsListenWss443 验证 wss 443 监听:启用时显式传全量监听集(保留 tcp/udp
// 11010 与默认 wss 11012,新增 443),关闭时不传 --listeners(EasyTier 默认监听)。
func TestBuildArgsListenWss443(t *testing.T) {
	on := Config{NetworkName: "net", NetworkSecret: "sec", RPCAddr: "127.0.0.1:15888",
		Hostname: "h1", ListenWss443: true}
	got := buildArgs(on, helpFlags{})
	for _, l := range []string{
		"tcp://0.0.0.0:11010",
		"udp://0.0.0.0:11010",
		"wss://0.0.0.0:11012",
		"wss://0.0.0.0:443",
	} {
		if !containsPair(got, "--listeners", l) {
			t.Fatalf("启用 wss 443 应传 --listeners %s:%v", l, got)
		}
	}
	if n := countFlag(got, "--listeners"); n != 4 {
		t.Fatalf("--listeners 应恰好 4 条(全量替换语义),got %d:%v", n, got)
	}

	off := on
	off.ListenWss443 = false
	got = buildArgs(off, helpFlags{})
	assertFlagAbsent(t, got, "--listeners", "关闭时应保持 EasyTier 默认监听(不传旗子)")
}

// TestBuildArgsSecureModeAuthForms 验证 Secure Mode 与两种入网认证组合的传参:
// 长期密钥形态显式 --secure-mode true;凭据形态由 --credential 隐含(同样带
// --secure-mode),且两种形态都只出现一次(重复布尔旗子会被 clap 拒绝)。服务端开启
// Secure Mode 后客户端必须同模式,否则数据面会被对端丢弃。
func TestBuildArgsSecureModeAuthForms(t *testing.T) {
	flags := helpFlags{}

	// 长期密钥 + Secure Mode。
	got := buildArgs(Config{NetworkName: "net", RPCAddr: "127.0.0.1:15888", Hostname: "h1",
		NetworkSecret: "sec", SecureMode: true}, flags)
	if !containsPair(got, "--secure-mode", "true") {
		t.Fatalf("长期密钥形态应传 --secure-mode true:%v", got)
	}
	if n := countFlag(got, "--secure-mode"); n != 1 {
		t.Fatalf("--secure-mode 应恰好出现一次,got %d:%v", n, got)
	}

	// 凭据形态:隐含 Secure Mode,不重复追加。
	got = buildArgs(Config{NetworkName: "net", RPCAddr: "127.0.0.1:15888", Hostname: "h1",
		Credential: "CRED", SecureMode: true}, flags)
	if !containsPair(got, "--secure-mode", "true") || !containsPair(got, "--credential", "CRED") {
		t.Fatalf("凭据形态应传 --secure-mode true 与 --credential:%v", got)
	}
	if n := countFlag(got, "--secure-mode"); n != 1 {
		t.Fatalf("凭据形态 --secure-mode 不应重复,got %d:%v", n, got)
	}

	// 未开启:不传参(兼容尚未切换 Secure Mode 的服务端)。
	got = buildArgs(Config{NetworkName: "net", RPCAddr: "127.0.0.1:15888", Hostname: "h1",
		NetworkSecret: "sec"}, flags)
	assertFlagAbsent(t, got, "--secure-mode", "未开启 Secure Mode 时不应传参")
}

func countFlag(args []string, flag string) int {
	n := 0
	for _, a := range args {
		if a == flag {
			n++
		}
	}
	return n
}

func assertFlagAbsent(t *testing.T, args []string, flag, msg string) {
	t.Helper()
	for _, a := range args {
		if strings.HasPrefix(a, flag) {
			t.Fatalf("%s: %v", msg, args)
		}
	}
}

func containsPair(args []string, flag, val string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && (val == "" || args[i+1] == val) {
			return true
		}
	}
	return false
}

// TestLocateExeAdjacent 验证发行包布局:exe 同级 bin/ 下的二进制可被定位
// (免首连下载的关键回退路径;dataDir 未落盘时也能直接用随包二进制)。
func TestLocateExeAdjacent(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skipf("取自身路径失败:%v", err)
	}
	adj := filepath.Join(filepath.Dir(exe), "bin", CoreBinary())
	if err := os.MkdirAll(filepath.Dir(adj), 0o755); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(adj) }()
	if err := os.WriteFile(adj, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := Locate("", t.TempDir(), CoreBinary()); got != adj {
		t.Fatalf("Locate 未命中 exe 同级 bin:got %q, want %q", got, adj)
	}
}

// TestBuildArgsPrivateMode 验证私有模式无条件传参:不随 --help 探测结果变化、与
// 其它配置无关(安全默认);且必须显式带值 "true" —— v2.6.4 的布尔旗子是
// <PRIVATE_MODE> 取值形(possible values true/false),裸旗子会被 clap 拒绝、
// easytier-core 秒退(2026-10-27 线上事故根因)。
func TestBuildArgsPrivateMode(t *testing.T) {
	cfg := Config{NetworkName: "net", RPCAddr: "127.0.0.1:15888", Hostname: "h1"}
	for _, flags := range []helpFlags{{}, {socks5: true, manualRoutes: true}} {
		if !containsPair(buildArgs(cfg, flags), "--private-mode", "true") {
			t.Fatalf("私有模式应无条件以显式值启用(flags=%+v):%v", flags, buildArgs(cfg, flags))
		}
	}
}

// TestBuildArgsStrictEmptyRoutes 验证空列表的两种语义:Strict 时传裸 --manual-routes
// (值可选 = 拒绝全部子网代理通告,fail-closed);非 Strict 不传参(平台中枢接受全部)。
func TestBuildArgsStrictEmptyRoutes(t *testing.T) {
	base := Config{NetworkName: "net", RPCAddr: "127.0.0.1:15888", Hostname: "h1", Socks5Port: 1080, StrictManualRoutes: true}
	flags := helpFlags{manualRoutes: true, socks5: true}

	strict := buildArgs(base, flags)
	hasFlag := false
	for _, a := range strict {
		if a == "--manual-routes" {
			hasFlag = true
		}
	}
	if !hasFlag {
		t.Fatalf("Strict 空列表应传裸旗子(不带值):%v", strict)
	}
	// 裸旗子后紧跟 --socks5:clap 可选值遇 - 前缀旗子即终止,顺序合法。
	for i, a := range strict {
		if a == "--manual-routes" && i+1 < len(strict) && !strings.HasPrefix(strict[i+1], "-") {
			t.Fatalf("裸 --manual-routes 后不应跟值:%v", strict)
		}
	}

	base.StrictManualRoutes = false
	loose := buildArgs(base, flags)
	for _, a := range loose {
		if a == "--manual-routes" {
			t.Fatalf("非 Strict 空列表不应传 --manual-routes:%v", loose)
		}
	}
}

// TestBuildArgsExitNodes 验证出口节点传参:逐值重复传(序即优先级)、EnableExitNode
// 单独成参、不支持的二进制不传参。
func TestBuildArgsExitNodes(t *testing.T) {
	cfg := Config{
		NetworkName: "net", RPCAddr: "127.0.0.1:15888", Hostname: "h1",
		Socks5Port: 1080, ExitNodes: []string{"10.126.126.2", "10.126.126.3"}, EnableExitNode: true,
	}
	got := buildArgs(cfg, helpFlags{socks5: true, exitNodes: true, enableExitNode: true})
	if !containsPair(got, "--exit-nodes", "10.126.126.2") || !containsPair(got, "--exit-nodes", "10.126.126.3") {
		t.Fatalf("出口节点应逐值传:%v", got)
	}
	if !containsPair(got, "--enable-exit-node", "true") {
		t.Fatalf("EnableExitNode 应传参:%v", got)
	}
	// 顺序即优先级:第一个出口在第二个之前。
	first, second := -1, -1
	for i, a := range got {
		if a == "10.126.126.2" {
			first = i
		}
		if a == "10.126.126.3" {
			second = i
		}
	}
	if first < 0 || second < 0 || first > second {
		t.Fatalf("出口节点顺序应保留:%v", got)
	}

	old := buildArgs(cfg, helpFlags{socks5: true}) // 旧二进制:两个旗子都不支持
	for _, a := range old {
		if a == "--exit-nodes" || a == "--enable-exit-node" {
			t.Fatalf("不支持的旗子不应传参:%v", old)
		}
	}
}

// TestSupervisorStopReapsChild 验证 Stop 返回时托管子进程已退出并被回收:
// 升级替换 easytier 二进制/服务交回 SCM 前依赖该保证,否则孤儿进程继续占用文件。
// Windows 无进程间信号,Stop 走直接 Kill;Unix 走 SIGINT 温和退出。用 /bin/sleep
// 作被托管进程(任意参数均立即退出/被信号终止,不依赖具体旗子语义)。
func TestSupervisorStopReapsChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix 语义路径;Windows 由交叉编译+svc 集成验证")
	}
	sup := New(Config{Mode: "managed", NetworkName: "net", Hostname: "t", CorePath: "/bin/sleep", RPCAddr: "127.0.0.1:15999"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sup.Start(ctx); err != nil {
		t.Fatalf("Start:%v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for sup.Snapshot().Running && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	sup.Stop()
	if run := sup.Snapshot(); run.Running {
		t.Fatalf("Stop 返回后子进程应已回收: %+v", run)
	}
	// 不应再拉起新进程(监督循环已退)。
	time.Sleep(300 * time.Millisecond)
	if run := sup.Snapshot(); run.Running {
		t.Fatalf("Stop 后不应重启子进程: %+v", run)
	}
}

// TestSupervisorStopWaitNoChild Stop 未启动/收养态不阻塞。
func TestSupervisorStopNoChild(t *testing.T) {
	done := make(chan struct{})
	go func() {
		New(Config{Mode: "managed", NetworkName: "net"}).Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("未启动过子进程的 Stop 不应等待")
	}
}

// TestSupervisorStopKillsStubbornChild 验证兜底强杀:子进程忽略 SIGINT 时,Stop
// 等待超时后必须 Kill 并回收 —— 否则遗留无人监管的孤儿占用二进制/端口,
// 违背「返回时已回收」契约(升级换二进制/服务交回 SCM 均依赖此保证)。
func TestSupervisorStopKillsStubbornChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 路径 stopSignal 即 Kill,无温和信号失败场景")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("无 sh")
	}
	grace := stopReapGrace
	stopReapGrace = 300 * time.Millisecond
	defer func() { stopReapGrace = grace }()

	sup := New(Config{Mode: "managed", NetworkName: "net", Hostname: "t",
		CorePath: sh, RPCAddr: "127.0.0.1:15998"})
	sup.argsFn = func() []string {
		return []string{"-c", `trap '' INT TERM; while :; do sleep 0.1; done`}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := sup.Start(ctx); err != nil {
		t.Fatalf("Start:%v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !sup.Snapshot().Running && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	done := make(chan struct{})
	go func() { sup.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop 应在超时兜底强杀后返回")
	}
	// 子进程须真正终止并被回收:回收后 wait 已清掉进程表项,signal 0 报 ESRCH。
	pid := sup.PID()
	if pid <= 0 {
		t.Fatal("未记录子进程 PID")
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		// syscall.Kill 无 Windows 定义(该用例在 Windows 已 Skip,但裸引用会破坏
		// 整个测试包的 win32 编译),故经 os.FindProcess + Signal(0) 等价探测。
		if p, err := os.FindProcess(pid); err == nil {
			if err := p.Signal(syscall.Signal(0)); err != nil {
				return // 进程已不存在:强杀生效且已回收
			}
		} else {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("子进程 %d 在 Stop 返回后仍存活", pid)
}

// TestBuildArgsNetworkDirRemoved 验证不再传 --network-directory:v2.6.4 已移除该旗子,
// 传入即 clap 报错秒退。NetworkDir 仍作子进程 cwd(见 Config 注释),但绝不出现在
// 命令行参数里。
func TestBuildArgsNetworkDirRemoved(t *testing.T) {
	cfg := Config{NetworkName: "net", RPCAddr: "127.0.0.1:15890", Hostname: "h-px",
		NetworkDir: `C:\et\proxy-1081`}
	for _, flags := range []helpFlags{{}, {socks5: true}} {
		got := buildArgs(cfg, flags)
		for _, a := range got {
			if strings.HasPrefix(a, "--network-directory") {
				t.Fatalf("--network-directory 已在 v2.6.4 移除,不应传参:%v", got)
			}
		}
	}
}

// TestBuildArgsRelayOnly 验证中转模式:开启时传 --disable-p2p true(仅连接配置的对端,
// 其余节点经中继 —— 受限网络防 P2P 直连被断网);关闭时不传(保留打洞直连)。
func TestBuildArgsRelayOnly(t *testing.T) {
	on := Config{NetworkName: "net", NetworkSecret: "sec", RPCAddr: "127.0.0.1:15888",
		Hostname: "h1", RelayOnly: true}
	got := buildArgs(on, helpFlags{})
	if !containsPair(got, "--disable-p2p", "true") {
		t.Fatalf("中转模式应传 --disable-p2p true:%v", got)
	}

	off := on
	off.RelayOnly = false
	got = buildArgs(off, helpFlags{})
	assertFlagAbsent(t, got, "--disable-p2p", "关闭时应保留 P2P 直连(不传旗子)")
}

// TestBuildArgsAclGroups 验证身份组传参:启用时追加 --config-file(落在实例目录,无实例
// 目录回落数据目录)与 --disable-env-parsing(组密钥按字面值,不被 ${VAR} 展开);
// 未启用时两个旗子都不传(平台节点与旧配置的命令行保持不变)。
func TestBuildArgsAclGroups(t *testing.T) {
	on := Config{NetworkName: "net", NetworkSecret: "sec", RPCAddr: "127.0.0.1:15888",
		Hostname: "h1", DataDir: "/data",
		AclGroups:       []string{"admin"},
		AclGroupSecrets: []AclGroupSecret{{Name: "admin", Secret: "admin-pw"}}}
	got := buildArgs(on, helpFlags{})
	if !containsPair(got, "--config-file", filepath.Join("/data", aclConfigFileName)) {
		t.Fatalf("无实例目录应回落数据目录:%v", got)
	}
	if !slices.Contains(got, "--disable-env-parsing") {
		t.Fatalf("启用身份组应传 --disable-env-parsing:%v", got)
	}

	on.NetworkDir = "/data/easytier"
	got = buildArgs(on, helpFlags{})
	if !containsPair(got, "--config-file", filepath.Join("/data/easytier", aclConfigFileName)) {
		t.Fatalf("有实例目录应用实例目录:%v", got)
	}

	off := on
	off.AclGroups, off.AclGroupSecrets = nil, nil
	got = buildArgs(off, helpFlags{})
	assertFlagAbsent(t, got, "--config-file", "未启用身份组不应传配置文件")
	assertFlagAbsent(t, got, "--disable-env-parsing", "未启用身份组不应传 --disable-env-parsing")
}

// TestSupervisorStartAclRequiresDir 验证启用身份组但没有目录可放配置文件时 Start 直接
// 报错(不进入监督循环)。该校验先于能力探测,不触碰二进制。
func TestSupervisorStartAclRequiresDir(t *testing.T) {
	sup := New(Config{Mode: "managed", NetworkName: "net", CorePath: "/nonexistent/easytier-core",
		AclGroups:       []string{"admin"},
		AclGroupSecrets: []AclGroupSecret{{Name: "admin", Secret: "admin-pw"}}})
	err := sup.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "身份组") {
		t.Fatalf("缺目录应报可读错误: %v", err)
	}
	if sup.Snapshot().Running {
		t.Fatal("不应拉起子进程")
	}
}
