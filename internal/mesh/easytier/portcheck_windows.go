//go:build windows

// portcheck_windows.go Windows 占用进程反查:netstat -ano -p tcp 找 LISTENING 的
// PID,tasklist 反查进程名。均为系统自带工具;任一步失败安静放弃(best-effort)。
package easytier

import (
	"os/exec"
	"strconv"
	"strings"
)

// occupantTCP 返回占用 port 的进程描述「name.exe(pid)」;查不到返回空串。
func occupantTCP(port int) string {
	out, err := exec.Command("netstat", "-ano", "-p", "tcp").Output()
	if err != nil {
		return ""
	}
	for _, pid := range netstatListeningPIDs(string(out), port) {
		if name := tasklistProcessName(pid); name != "" {
			return name + "(pid " + strconv.Itoa(pid) + ")"
		}
	}
	return ""
}

// netstatListeningPIDs 从 netstat -ano -p tcp 输出提取 LISTENING 于 port 的 PID 列表。
// 行形如:TCP    0.0.0.0:443    0.0.0.0:0    LISTENING    1234(IPv6 行本地地址为 [::]:443)。
func netstatListeningPIDs(raw string, port int) []int {
	var pids []int
	for _, line := range strings.Split(raw, "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) < 5 || !strings.EqualFold(f[0], "TCP") || !strings.EqualFold(f[3], "LISTENING") {
			continue
		}
		i := strings.LastIndexByte(f[1], ':')
		if i < 0 {
			continue
		}
		p, err := strconv.Atoi(f[1][i+1:])
		if err != nil || p != port {
			continue
		}
		if pid, err := strconv.Atoi(f[4]); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// tasklistProcessName 经 tasklist CSV 输出取 pid 的进程名;查询失败/未命中返回空。
func tasklistProcessName(pid int) string {
	out, err := exec.Command("tasklist", "/FI", "PID eq "+strconv.Itoa(pid), "/FO", "CSV", "/NH").Output()
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(out))
	if line == "" || strings.Contains(line, "INFO:") { // /NH 下无匹配输出「INFO: No tasks...」
		return ""
	}
	if name, _, ok := strings.Cut(line, ","); ok {
		return strings.Trim(name, `"`)
	}
	return ""
}
