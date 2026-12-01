//go:build linux

// tunhint_linux.go 诊断「托管 EasyTier 拿不到虚拟 IP」的宿主侧前置条件。
//
// EasyTier 的 DHCP 地址最终要写进 TUN;TUN 创建失败只记它自己的日志(进程不退出、
// 对端连接与路由表照常),平台侧看到的就是「进程运行中 + 有通告网段 + 本机虚拟 IP
// 恒为空」。这里把隐藏的一半(设备/能力)提前判定成人话,直达集群页。
package easytier

import "os"

// TunReadinessHint 返回「当前环境无法创建 TUN」的可读原因(空 = 未见明显问题)。
//
// 容器部署的两个硬前提:
//   - /dev/net/tun 必须挂载进容器;
//   - 进程须持有 CAP_NET_ADMIN。注意 Docker 的 cap_add 对 **非 root** 用户无效:
//     内核在 execve 时会清掉 permitted/effective,只有 ambient 能力能跨 exec 保留。
//     因此 nonroot 容器需以 root 运行(compose: user: "0:0"),或为 easytier-core
//     设置 file capability(运行时下载的二进制通常做不到,首选 root)。
func TunReadinessHint() string {
	_, devErr := os.Stat("/dev/net/tun")
	return tunReadinessHint(os.Geteuid(), devErr == nil, readProcStatus())
}

// readProcStatus 读 /proc/self/status(能力位);不可读时返回空串,按能力缺失处理。
func readProcStatus() string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return ""
	}
	return string(b)
}
