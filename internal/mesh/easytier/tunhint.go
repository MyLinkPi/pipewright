// tunhint.go 是 TUN 前置条件诊断的平台无关部分(测试可在任意平台跑)。
package easytier

import (
	"strconv"
	"strings"
)

// capNetAdmin 是 CAP_NET_ADMIN 的能力位号(linux/capability.h)。
const capNetAdmin = 12

// tunReadinessHint 是 TunReadinessHint 的纯函数形态(单测注入 uid/设备/能力表)。
// uid/能力表的判定规则见 tunhint_linux.go 的容器部署说明。
func tunReadinessHint(uid int, tunDevice bool, procStatus string) string {
	if !tunDevice {
		return "未找到 /dev/net/tun:容器请挂载该设备(compose: devices: /dev/net/tun:/dev/net/tun);裸机请确认已加载 tun 模块"
	}
	eff := capabilityMask(procStatus, "CapEff")
	amb := capabilityMask(procStatus, "CapAmb")
	if uid != 0 {
		// 非 root:自身 CapEff 有也不够 —— exec easytier-core 时会被内核清掉;
		// 只有 ambient 能力会随 execve 保留给子进程。
		if !hasCap(amb) {
			return "当前以非 root 用户运行且无 CAP_NET_ADMIN(execve 会丢掉 cap_add 授予的能力):容器请加 user: \"0:0\" 以 root 运行,或为 easytier-core 设置 file capability"
		}
		return ""
	}
	if !hasCap(eff) && !hasCap(amb) {
		return "当前进程无 CAP_NET_ADMIN:容器需授予该能力(compose: cap_add: NET_ADMIN)"
	}
	return ""
}

// capabilityMask 从 /proc/self/status 取指定键的 16 进制位图("CapEff:" / "CapAmb:")。
func capabilityMask(status, key string) uint64 {
	for _, line := range strings.Split(status, "\n") {
		rest, ok := strings.CutPrefix(line, key+":")
		if !ok {
			continue
		}
		v, err := strconv.ParseUint(strings.TrimSpace(rest), 16, 64)
		if err != nil {
			return 0
		}
		return v
	}
	return 0
}

func hasCap(mask uint64) bool { return mask&(1<<capNetAdmin) != 0 }
