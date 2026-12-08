//go:build linux

// portcheck_linux.go Linux 占用进程反查:/proc/net/tcp(6)LISTEN 表按端口取 inode,
// 再经 /proc/<pid>/fd 的 socket:[inode] 链接定位进程(同 stale_linux 的纯 /proc 路线,
// 不依赖 ss/netstat 是否安装)。任一步失败安静放弃(best-effort,只影响提示详略)。
package easytier

import (
	"os"
	"strconv"
	"strings"
)

// occupantTCP 返回占用 port 的进程描述「name(pid)」;查不到返回空串。
func occupantTCP(port int) string {
	var raws []string
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		if b, err := os.ReadFile(f); err == nil {
			raws = append(raws, string(b))
		}
	}
	inodes := listeningInodes(raws, port)
	if len(inodes) == 0 {
		return ""
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue // /proc 下非 pid 目录(如 self、irq)
		}
		fds, err := os.ReadDir("/proc/" + e.Name() + "/fd")
		if err != nil {
			continue // 无权限读他人 fd(非同 uid)属常态,跳过
		}
		for _, fd := range fds {
			link, err := os.Readlink("/proc/" + e.Name() + "/fd/" + fd.Name())
			if err != nil || !strings.HasPrefix(link, "socket:[") {
				continue
			}
			if _, ok := inodes[strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")]; ok {
				comm := e.Name()
				if b, err := os.ReadFile("/proc/" + e.Name() + "/comm"); err == nil {
					comm = strings.TrimSpace(string(b))
				}
				return comm + "(pid " + e.Name() + ")"
			}
		}
	}
	return ""
}

// listeningInodes 从 /proc/net/tcp(6)原文按端口收集 LISTEN 套接字 inode 集合。
// 行字段序:sl local_address rem_address st tx:rx tr:tm->when retrnsmt uid timeout inode。
func listeningInodes(raws []string, port int) map[string]struct{} {
	inodes := make(map[string]struct{})
	for _, raw := range raws {
		for _, line := range strings.Split(raw, "\n")[1:] { // 首行是表头
			f := strings.Fields(line)
			if len(f) < 10 || f[3] != "0A" { // 0A = LISTEN
				continue
			}
			addr := f[1]
			i := strings.LastIndexByte(addr, ':')
			if i < 0 {
				continue
			}
			p, err := strconv.ParseInt(addr[i+1:], 16, 32)
			if err != nil || int(p) != port {
				continue
			}
			inodes[f[9]] = struct{}{}
		}
	}
	return inodes
}
