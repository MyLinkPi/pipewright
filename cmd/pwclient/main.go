// pwclient 是 pipewright 集群客户端:Windows 以托盘 + WebView2 主窗口 + 后台 Windows 服务
// 常驻组网(EasyTier 托管子进程 + 可限定网段路由);Linux/macOS 以系统浏览器承载同一套 Web
// 界面(无托盘),后台常驻服务经 systemd(Linux)/launchd(macOS),未装服务时 UI 前台自跑核心。
//
// 子命令:
//
//	pwclient                  启动客户端界面(Windows:托盘 + 主窗口;其他:前台 + 浏览器)
//	pwclient ui               同上(--no-open 仅打印界面地址、--ui-listen 指定监听地址)
//	pwclient service run      作为后台服务运行(Linux systemd/macOS launchd 调起;数据面 + IPC)
//	pwclient service install  安装并启动服务(Windows 需管理员/UAC;Linux/macOS 需 root)
//	pwclient service start    启动服务
//	pwclient service stop     停止服务
//	pwclient service uninstall 卸载服务
//	pwclient console          前台直跑核心(调试;不经服务,需管理员创建虚拟网卡)
//	pwclient status           打印运行状态(经服务 IPC)
//	pwclient doctor           环境自检(目录/配置/二进制/服务/链路逐项排查)
//	pwclient upgrade [--check] [--tag vX.Y.Z] [--force] [--unstable]
//	                          检查并升级到最新版(替换程序 + 重启服务;--unstable 接受预发布 beta/rc)
//	pwclient version          版本信息
//
// 数据目录:env PIPEWRIGHT_CLIENT_DATA 覆盖,默认 %ProgramData%\pipewright-client
// (config.yaml / bin/easytier-*.exe / logs/ / ipc.json / ui.json / upgrade-status.json)。
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/huangchengsir/pipewright/internal/mesh/easytier"
	"github.com/huangchengsir/pipewright/internal/pwclient"
	"github.com/huangchengsir/pipewright/internal/version"
)

// startMinimized 为 true 时托盘形态启动(不弹主窗口;由 --minimized 触发,开机
// 自启命令携带,双击启动不带)。
var startMinimized bool

func main() {
	args := os.Args[1:]
	// --minimized 可出现在任意位置(含与子命令并存);从位置参数中摘除。
	filtered := args[:0]
	for _, a := range args {
		if a == "--minimized" || a == "-minimized" {
			startMinimized = true
			continue
		}
		filtered = append(filtered, a)
	}
	args = filtered
	// 尽力清理上次升级留下的 .old-* / .new-*(运行中的旧镜像仍占用时删除失败,忽略)。
	if exe, err := os.Executable(); err == nil {
		pwclient.CleanupStaleExecutables(filepath.Dir(exe), filepath.Base(exe))
	}
	cmd := "tray"
	if len(args) > 0 {
		cmd = args[0]
	}
	if cmd != "tray" {
		// 文本子命令接回终端输出(GUI 子系统默认无控制台句柄)。
		attachParentConsole()
	}
	switch cmd {
	case "tray":
		runTray()
	case "ui":
		runUICmd(args[1:])
	case "service":
		serviceCmd(args[1:])
	case "console":
		runConsole()
	case "status":
		runStatus()
	case "doctor":
		runDoctor()
	case "upgrade":
		runUpgrade(args[1:])
	case "version", "-v", "--version":
		info := version.Get()
		fmt.Printf("pwclient %s (commit %s, %s, %s/%s)\n", info.Version, info.Commit, info.Date, info.Platform, info.GoVersion)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知子命令:%s\n\n", cmd)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Print(`pwclient — pipewright 集群客户端(Windows / Linux / macOS)

用法:
  pwclient                     启动客户端界面(Windows:托盘 + 主窗口;Linux/macOS:前台 + 浏览器)
  pwclient ui                  同上(可加 --no-open 仅打印界面地址、--ui-listen 127.0.0.1:18080)
  pwclient service install     安装并启动后台服务(需管理员)
  pwclient service start       启动后台服务
  pwclient service stop        停止服务
  pwclient service uninstall   卸载服务
  pwclient console             前台直跑核心(调试,需管理员)
  pwclient status              查看运行状态
  pwclient doctor             环境自检
  pwclient upgrade             检查并升级到最新版(可加 --check 仅检查、--tag vX.Y.Z 指定版本、--unstable 接受预发布)
  pwclient version             版本信息

数据目录(PIPEWRIGHT_CLIENT_DATA 可覆盖):
  ` + dataDir() + "\n")
}

// dataDir 解析数据目录(env 覆盖 > 平台默认)。
func dataDir() string {
	if d := strings.TrimSpace(os.Getenv("PIPEWRIGHT_CLIENT_DATA")); d != "" {
		return d
	}
	return pwclient.DefaultDataDir()
}

// core 是一次核心装配的句柄(console 与服务形态共用;GUI 一律经 IPC 间接使用)。
type core struct {
	rt     *pwclient.Runtime
	cancel context.CancelFunc
	// stopWait 在核心彻底退出(对账循环收尾停掉全部托管 EasyTier 子进程并确保回收)
	// 后关闭;服务停止分支等它落定再向 SCM 报 Stopped,避免孤儿子进程占用二进制文件。
	stopWait chan struct{}
}

// pwclientLogRotateBytes 是日志文件的轮转阈值(超 10MB 时启动一轮换:旧日志改名为 .1,
// 新日志从空文件开始;单文件保留,防无限追加撑盘)。
const pwclientLogRotateBytes = 10 << 20

// openRotatedLog 打开日志文件(追加);已存在且超过轮转阈值时先把旧文件改名为 <name>.1
// (覆盖更旧的 .1)再开新文件。改名/清理失败不阻断——退化为继续追加旧文件。
func openRotatedLog(path string) (*os.File, error) {
	if fi, err := os.Stat(path); err == nil && fi.Size() >= pwclientLogRotateBytes {
		_ = os.Remove(path + ".1")
		if rerr := os.Rename(path, path+".1"); rerr != nil {
			log.Printf("[pwclient] 轮转日志失败(继续追加旧文件):%v", rerr)
		}
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// runCore 装配并启动核心运行时 + IPC:日志写文件与进程内日志环(console 形态另回显终端)。
func runCore(runningAs string) (*core, error) {
	dir := dataDir()
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o755); err != nil {
		return nil, fmt.Errorf("创建数据目录失败:%w", err)
	}
	store := &pwclient.Store{Path: filepath.Join(dir, "config.yaml")}
	rt := pwclient.NewRuntime(store, dir)
	rt.SetServiceInfo(pwclient.ServiceInfo{RunningAs: runningAs, PID: os.Getpid()})

	writers := []io.Writer{rt.LogWriter()}
	if f, err := openRotatedLog(filepath.Join(dir, "logs", "pwclient.log")); err == nil {
		writers = append(writers, f)
	} else {
		log.Printf("[pwclient] 打开日志文件失败(仅用内存日志):%v", err)
	}
	if runningAs == "console" {
		writers = append(writers, os.Stderr)
	}
	log.SetOutput(io.MultiWriter(writers...))
	log.SetPrefix("")
	log.Printf("[pwclient] 核心启动(形态 %s,数据目录 %s)", runningAs, dir)

	ctx, cancel := context.WithCancel(context.Background())
	rt.Start(ctx)
	if _, err := pwclient.StartIPC(ctx, dir, rt); err != nil {
		cancel()
		return nil, fmt.Errorf("启动服务通道失败:%w", err)
	}
	stopWait := make(chan struct{})
	go func() {
		<-ctx.Done()
		rt.WaitStop()
		close(stopWait)
	}()
	return &core{rt: rt, cancel: cancel, stopWait: stopWait}, nil
}

// runConsole 前台直跑(调试形态):Ctrl+C 退出。
func runConsole() {
	c, err := runCore("console")
	if err != nil {
		fmt.Fprintln(os.Stderr, "启动失败:", err)
		os.Exit(1)
	}
	fmt.Println("pwclient 核心已在前台运行(Ctrl+C 退出)。数据目录:", dataDir())
	waitInterrupt()
	c.cancel()
	// 与 UI/服务形态同款:等托管子进程回收落定再退出进程,否则遗留孤儿 core。
	select {
	case <-c.stopWait:
	case <-time.After(15 * time.Second):
		log.Println("[pwclient] 等待核心退出超时,强制退出")
	}
}

// waitInterrupt 阻塞到 Ctrl+C / SIGTERM。
func waitInterrupt() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
}

// runStatus 打印状态快照(经服务 IPC;服务未运行时给出指引)。
func runStatus() {
	cli, err := pwclient.DialIPC(dataDir())
	if err != nil {
		fmt.Println("服务通道不可用(服务未运行?)。可运行:pwclient service install")
		os.Exit(1)
	}
	snap, err := cli.Status(context.Background())
	if err != nil {
		fmt.Println("读取状态失败:", err)
		os.Exit(1)
	}
	printSnapshot(snap)
}

func printSnapshot(snap *pwclient.StatusSnapshot) {
	state := "未配置"
	switch {
	case !snap.Configured:
		state = "未配置(请导入 pipewright-client.yaml)"
	case snap.Supervisor.Running && snap.EasyTier.SelfIP != "":
		state = "已连接 " + snap.EasyTier.SelfIP
	case snap.Enabled:
		state = "连接中…" + errSuffix(snap)
	default:
		state = "已断开"
	}
	fmt.Println("状态:      ", state)
	fmt.Println("网络:      ", orDash(snap.Join.NetworkName))
	if snap.Join.HasCredential {
		fmt.Println("入网认证:   临时凭据(Secure Mode;过期/撤销后需重新签发导入)")
	} else {
		fmt.Println("入网认证:   长期密钥(network secret)+ Secure Mode")
	}
	fmt.Println("对端地址:  ", strings.Join(snap.Join.Peers, ", "))
	if len(snap.Join.Groups) > 0 {
		fmt.Println("身份组:    ", strings.Join(snap.Join.Groups, ", "), "(平台节点需配置相同的组才会识别)")
	}
	if n := len(snap.EasyTier.Links); n > 0 {
		fmt.Printf("集群链路:   %d 个对端在线\n", n)
		for _, l := range snap.EasyTier.Links {
			fmt.Printf("  %-16s %-20s 延迟 %6.0fms  %s\n", l.VirtualIP, l.Hostname, l.LatencyMS,
				linkKind(l.Relay, l.RelayVia, l.Tunnel))
		}
	}
	if len(snap.EasyTier.ProxyCIDRs) > 0 {
		fmt.Println("通告网段:  ", strings.Join(snap.EasyTier.ProxyCIDRs, ", "))
	}
	for _, pr := range snap.EasyTier.ProxyRoutes {
		via := pr.ViaName
		if via == "" {
			via = pr.ViaIP
		}
		line := fmt.Sprintf("  网段 %-18s 经 %s(%s) 转发", pr.CIDR, via, pr.ViaIP)
		// 同网段多通告者互为备份:主网关失联后 EasyTier 自动切到备用(秒级)。
		if backups := viaLabels(pr.Vias[1:]); len(backups) > 0 {
			line += "(备:" + strings.Join(backups, ", ") + ")"
		}
		fmt.Println(line)
	}
	if len(snap.Routes) > 0 {
		fmt.Println("本机路由:  ", strings.Join(snap.Routes, ", "), "(仅这些网段)")
	} else if snap.Configured {
		fmt.Println("本机路由:   不路由任何通告网段(留空;要访问的网段请加入列表)")
	}
	if snap.Socks5.Enabled {
		fmt.Println("本地代理:   socks5://127.0.0.1:" + strconv.Itoa(snap.Socks5.Port) + "(应用代理指向此地址即经集群访问)")
		if len(snap.Socks5.ExitNodes) > 0 {
			fmt.Println("代理出口:   " + strings.Join(snap.Socks5.ExitNodes, ", ") + "(序即优先级)")
		}
	}
	for _, p := range snap.Proxies {
		exit := "无出口(仅虚拟网)"
		if len(p.ExitNodes) > 0 {
			exit = "出口 " + strings.Join(p.ExitNodes, "/")
		}
		state := "启动中"
		if p.LastErr != "" {
			state = "错误:" + firstLine(p.LastErr)
		} else if p.Running {
			state = "运行中"
		}
		fmt.Printf("多出口代理: 127.0.0.1:%d(%s,%s)\n", p.Port, exit, state)
	}
	fmt.Println("EasyTier:  ", binState(snap))
	fmt.Println("客户端版本:  ", orDash(snap.ClientVersion))
}

// linkKind 返回链路的直连/中继描述(与 GUI 对端列表一致)。
func linkKind(relay bool, relayVia, tunnel string) string {
	if relay {
		if relayVia == "" {
			relayVia = "?"
		}
		return "中继 via " + relayVia
	}
	if tunnel == "" {
		tunnel = "?"
	}
	return "直连 " + tunnel
}

// viaLabels 组装通告网关标签 "name(ip)"(无名字时仅 ip),空列表返回 nil。
func viaLabels(vias []easytier.ProxyRouteVia) []string {
	var labels []string
	for _, v := range vias {
		if v.Name != "" {
			labels = append(labels, v.Name+"("+v.IP+")")
		} else {
			labels = append(labels, v.IP)
		}
	}
	return labels
}

func errSuffix(snap *pwclient.StatusSnapshot) string {
	if msg := snap.EasyTier.Err; msg != "" {
		return " [" + firstLine(msg) + "]"
	}
	if msg := snap.Supervisor.LastErr; msg != "" {
		return " [" + firstLine(msg) + "]"
	}
	return ""
}

func binState(snap *pwclient.StatusSnapshot) string {
	b := snap.Binaries
	switch {
	case b.Downloading:
		return "正在下载…"
	case b.CorePath == "":
		return "未就位" + func() string {
			if b.LastErr != "" {
				return "(" + firstLine(b.LastErr) + ")"
			}
			return "(启用后自动下载)"
		}()
	default:
		if b.Version != "" {
			return b.Version
		}
		return "已就位 " + b.CorePath
	}
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "—"
	}
	return s
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return s
}

// runDoctor 环境自检:逐项检查并给出修复指引,全部通过时退出码 0。
func runDoctor() {
	dir := dataDir()
	ok := true
	check := func(name string, pass bool, detail, fix string) {
		mark := "✓"
		if !pass {
			mark = "✗"
			ok = false
		}
		fmt.Printf("%s %s:%s\n", mark, name, func() string {
			if detail != "" {
				return " " + detail
			}
			return ""
		}())
		if !pass && fix != "" {
			fmt.Println("    修复建议:", fix)
		}
	}

	// 1. 数据目录可写。
	if err := os.MkdirAll(dir, 0o755); err != nil {
		check("数据目录", false, err.Error(), "检查 "+dir+" 的权限")
		return
	}
	probe := filepath.Join(dir, ".doctor-probe")
	if err := os.WriteFile(probe, []byte("x"), 0o600); err != nil {
		check("数据目录可写", false, dir, "以管理员运行或调整目录权限")
	} else {
		_ = os.Remove(probe)
		check("数据目录可写", true, dir, "")
	}

	// 2. 配置加载。
	store := &pwclient.Store{Path: filepath.Join(dir, "config.yaml")}
	cfg, err := store.Load()
	if err != nil {
		check("配置文件", false, firstLine(err.Error()), "修正 config.yaml")
	} else if !cfg.Configured() {
		check("配置文件", false, "尚未导入集群配置", "托盘「集群配置」粘贴导入(平台「导出客户端配置」复制全文)")
	} else {
		check("配置文件", true, "网络 "+cfg.Join.NetworkName+",peers "+strings.Join(cfg.Join.Peers, ","), "")
	}

	// 3. 服务与 IPC。
	cli, ipcErr := pwclient.DialIPC(dir)
	if ipcErr != nil {
		check("后台服务", false, "服务通道不可用", "pwclient service install")
	} else {
		check("后台服务", true, "IPC 就绪", "")
		snap, err := cli.Status(context.Background())
		if err != nil {
			check("运行状态", false, firstLine(err.Error()), "")
		} else {
			detail := "核心运行中"
			if snap.EasyTier.SelfIP != "" {
				detail += ",虚拟 IP " + snap.EasyTier.SelfIP
			}
			if snap.EasyTier.Err != "" {
				check("运行状态", false, firstLine(snap.EasyTier.Err), "检查 easytier 二进制版本(需 v2.1+,支持 --proxy-networks/--manual-routes)")
			} else {
				check("运行状态", true, detail, "")
			}
			check("EasyTier 二进制", snap.Binaries.CorePath != "" || snap.Binaries.Downloading,
				binState(snap), "托盘「下载」或检查网络/镜像(PIPEWRIGHT_RELEASE_MIRROR)")
			if snap.Socks5.Enabled {
				addr := fmt.Sprintf("127.0.0.1:%d", snap.Socks5.Port)
				conn, derr := net.DialTimeout("tcp", addr, 2*time.Second)
				listening := derr == nil
				if listening {
					_ = conn.Close()
				}
				check("SOCKS5 监听", listening, addr,
					"组网未就绪或二进制不支持 --socks5(pwclient doctor 的运行状态项会给出原因)")
			}
			for _, p := range snap.Proxies {
				addr := fmt.Sprintf("127.0.0.1:%d", p.Port)
				conn, derr := net.DialTimeout("tcp", addr, 2*time.Second)
				listening := derr == nil
				if listening {
					_ = conn.Close()
				}
				detail := addr
				if len(p.ExitNodes) > 0 {
					detail += " → " + strings.Join(p.ExitNodes, "/")
				}
				check("多出口代理 "+strconv.Itoa(p.Port), listening, detail,
					"组网未就绪;持续失败看托盘日志(二进制需支持 --exit-nodes)")
			}
		}
	}
	doctorPlatformExtra(check)

	if !ok {
		os.Exit(1)
	}
	fmt.Println("自检通过。")
}

// checkFn 是 doctor 的检查项签名(平台扩展点复用)。
type checkFn func(name string, pass bool, detail, fix string)
