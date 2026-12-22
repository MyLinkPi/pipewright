package sshtunnel

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huangchengsir/pipewright/internal/target"
)

// forward 是一条已就绪的隧道转发面:实际监听端点 + 全部 listener 的收尾。
type forward struct {
	endpoint   string // 实际监听 host:port(bind_port=0 时为内核/远端分配的端口)
	actualPort int
	closers    []io.Closer
	// dead 非 nil 时,转发面内部死亡(vpn 包泵故障等)向其发送错误并等待外层
	// 重连 —— 端口转发无此通道:按连接粒度死亡,不影响 ssh 连接活性。
	dead chan error
	// errTrack 记录逐连接 Dial 失败(不改变隧道 active 状态,但须可观测):
	// 写限流日志 + 供心跳状态文件上报 LastError;nil 表示不跟踪。
	errTrack *connErrorTracker
}

// forwardErrLogInterval 是逐连接失败写日志的最小间隔(状态始终保留最近一次原因)。
const forwardErrLogInterval = 5 * time.Second

// connErrorTracker 并发安全地保存最近一次连接失败原因,并对日志限流:
// 首条失败立即写日志,窗口内后续失败只累计次数,下个窗口首条日志附带省略条数。
type connErrorTracker struct {
	mu         sync.Mutex
	logger     *log.Logger
	interval   time.Duration
	lastLog    time.Time
	suppressed int
	msg        string
}

func (t *connErrorTracker) report(msg string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.msg = msg
	if t.logger == nil {
		return
	}
	now := time.Now()
	if !t.lastLog.IsZero() && now.Sub(t.lastLog) < t.interval {
		t.suppressed++
		return
	}
	if t.suppressed > 0 {
		t.logger.Printf("[tunnel] %s(期间另有 %d 次同类失败未重复记录)", msg, t.suppressed)
		t.suppressed = 0
	} else {
		t.logger.Printf("[tunnel] %s", msg)
	}
	t.lastLog = now
}

func (t *connErrorTracker) current() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.msg
}

func (t *connErrorTracker) reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.msg = ""
}

// lastConnError 返回当前未恢复的最近一次逐连接失败原因(空串 = 无)。
func (f *forward) lastConnError() string { return f.errTrack.current() }

// dialFailMessage 格式化逐连接 Dial 失败原因:保留 sshd 拒绝详情(绝不含凭据),
// 压缩换行并截断,防止污染单行日志或撑大状态文件。
func dialFailMessage(side, dest string, err error) string {
	reason := strings.Join(strings.Fields(err.Error()), " ")
	if len(reason) > 300 {
		reason = reason[:300]
	}
	if strings.Contains(reason, "administratively prohibited") {
		return fmt.Sprintf("%s连接 %s 被 sshd 拒绝(administratively prohibited):请检查 sshd AllowTcpForwarding/PermitOpen 限制", side, dest)
	}
	return fmt.Sprintf("%s连接 %s 失败:%s", side, dest, reason)
}

func (f *forward) close() {
	for i := len(f.closers) - 1; i >= 0; i-- {
		_ = f.closers[i].Close()
	}
}

// fail 上报转发面内部故障(非阻塞;守望循环收到后走重连)。
func (f *forward) fail(err error) {
	if f.dead != nil {
		select {
		case f.dead <- err:
		default:
		}
	}
}

// startForward 按模式建立转发面(local:本机 listen + 远端 Dial;remote:远端
// Listen + 本机 Dial;dynamic:本机 listen 充 SOCKS5;vpn:点对点 tun)。
func startForward(client target.SSHClient, t *Tunnel, logger *log.Logger) (*forward, error) {
	switch t.Mode {
	case ModeLocal:
		return startLocalForward(client, t, logger)
	case ModeRemote:
		return startRemoteForward(client, t, logger)
	case ModeDynamic:
		return startDynamicForward(client, t)
	case ModeVPN:
		return startVPNForward(client, t)
	default:
		return nil, fmt.Errorf("未知隧道模式 %q", t.Mode)
	}
}

// startLocalForward(-L):本机监听 bind,连接经远端 sshd 转发到 dest(远端侧可达)。
// 单条连接远端 Dial 失败不影响 ssh 活性(不触发重连),但记录限流日志 + 最近错误原因。
func startLocalForward(client target.SSHClient, t *Tunnel, logger *log.Logger) (*forward, error) {
	ln, err := net.Listen("tcp", bindAddr(t))
	if err != nil {
		return nil, fmt.Errorf("本地监听 %s 失败:%v", bindAddr(t), err)
	}
	dest := net.JoinHostPort(t.DestHost, strconv.Itoa(t.DestPort))
	tr := &connErrorTracker{logger: logger, interval: forwardErrLogInterval}
	go acceptLoop(ln, func(c net.Conn) {
		remote, err := client.Dial("tcp", dest)
		if err != nil {
			tr.report(dialFailMessage("远端", dest, err))
			_ = c.Close()
			return
		}
		tr.reset()
		pipeBoth(c, remote)
	})
	return newForward(ln, tr), nil
}

// startRemoteForward(-R):请求远端 sshd 监听 bind,远端连接回传后在本机连 dest
// (本机侧可达)。绑定 0.0.0.0 需目标机 sshd 开启 GatewayPorts,否则被降级/拒绝。
func startRemoteForward(client target.SSHClient, t *Tunnel, logger *log.Logger) (*forward, error) {
	ln, err := client.Listen("tcp", bindAddr(t))
	if err != nil {
		return nil, fmt.Errorf("远端监听 %s 请求失败(绑定 0.0.0.0 需 sshd 开启 GatewayPorts):%v", bindAddr(t), err)
	}
	dest := net.JoinHostPort(t.DestHost, strconv.Itoa(t.DestPort))
	tr := &connErrorTracker{logger: logger, interval: forwardErrLogInterval}
	go acceptLoop(ln, func(c net.Conn) {
		local, err := net.Dial("tcp", dest)
		if err != nil {
			tr.report(dialFailMessage("本地", dest, err))
			_ = c.Close()
			return
		}
		tr.reset()
		pipeBoth(c, local)
	})
	return newForward(ln, tr), nil
}

// startDynamicForward(-D):本机监听 bind 充当 SOCKS5 入口;每条 SOCKS CONNECT
// 经远端 sshd 连接目标(域名由远端解析,同 ssh -D)。无认证、仅 CONNECT——仅本机
// 使用,bind 默认 127.0.0.1(防代理裸奔)。
func startDynamicForward(client target.SSHClient, t *Tunnel) (*forward, error) {
	ln, err := net.Listen("tcp", bindAddr(t))
	if err != nil {
		return nil, fmt.Errorf("本地监听 %s 失败:%v", bindAddr(t), err)
	}
	go acceptLoop(ln, func(c net.Conn) {
		serveSOCKS5(c, client)
	})
	return newForward(ln, nil), nil
}

// newForward 从 listener 提取实际端点(x/crypto 的远端 listener 同样以 *net.TCPAddr
// 汇报 sshd 实际绑定地址)。
func newForward(ln net.Listener, tr *connErrorTracker) *forward {
	f := &forward{closers: []io.Closer{ln}, errTrack: tr}
	if ta, ok := ln.Addr().(*net.TCPAddr); ok {
		f.actualPort = ta.Port
		host := ta.IP.String()
		if host == "" || host == "<nil>" {
			host = "127.0.0.1"
		}
		f.endpoint = net.JoinHostPort(host, strconv.Itoa(ta.Port))
	} else {
		f.endpoint = ln.Addr().String()
	}
	return f
}

// bindAddr 是监听地址(bind_port=0 = 自动分配)。
func bindAddr(t *Tunnel) string {
	host := t.BindHost
	if host == "" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, strconv.Itoa(t.BindPort))
}

// acceptLoop 持续接收连接并逐连接开 goroutine 处理;listener 关闭即退出,
// 瞬时错误小睡重试(不因一阵 EMFILE 就整条转发面静默死亡)。
func acceptLoop(ln net.Listener, handle func(net.Conn)) {
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go handle(c)
	}
}

// pipeBoth 双向搬运字节,任一侧结束即关闭两侧(隧道转发的全双工管道)。
func pipeBoth(a, b net.Conn) {
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	done := make(chan struct{}, 1)
	go func() {
		_, _ = io.Copy(a, b)
		done <- struct{}{}
	}()
	_, _ = io.Copy(b, a)
	<-done
}
