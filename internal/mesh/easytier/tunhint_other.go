//go:build !linux

package easytier

// TunReadinessHint 在非 Linux 平台不做判断:Windows/macOS 的 TUN 由系统驱动提供,
// 不受容器能力位模型影响。
func TunReadinessHint() string { return "" }
