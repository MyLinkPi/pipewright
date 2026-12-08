// portcheck.go TCP 端口可绑定性探测:保存 wss 443 监听设置前的预检,防止把必败
// 配置落库(easytier-core 绑定失败 → supervisor 退避重启循环)。探测与 easytier-core
// 子进程同用户执行,权限语义一致(Linux <1024 非 root 在此即暴露)。
package easytier

import (
	"errors"
	"net"
	"strconv"
	"strings"
	"syscall"
)

// PortProbe 是一次 TCP 端口探测的结果。
type PortProbe struct {
	// Available 为 true 表示端口当前可绑定(探测即绑即关,存在极小竞态窗口)。
	Available bool
	// Reason 是不可用原因代号:in_use(被占用)| permission(无绑定权限)| error(其他)。
	Reason string
	// Detail 是不可用时的补充说明(占用进程或原始错误文本)。
	Detail string
}

// ProbeTCP 探测 0.0.0.0:port 能否绑定:net.Listen 即绑即关;错误按语义分类,
// in_use 时 best-effort 反查占用进程(平台相关实现,查不到仅报「已占用」)。
func ProbeTCP(port int) PortProbe {
	l, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(port)))
	if err == nil {
		_ = l.Close()
		return PortProbe{Available: true}
	}
	msg := strings.ToLower(err.Error())
	p := PortProbe{Reason: "error", Detail: err.Error()}
	switch {
	case errors.Is(err, syscall.EADDRINUSE) || strings.Contains(msg, "in use") ||
		strings.Contains(msg, "only one usage of each socket address"):
		p.Reason = "in_use"
		p.Detail = occupantTCP(port) // 查不到为空,前端只显示「已被占用」
	case errors.Is(err, syscall.EACCES) || strings.Contains(msg, "permission") ||
		strings.Contains(msg, "forbidden") || strings.Contains(msg, "access"):
		p.Reason = "permission"
	}
	return p
}
