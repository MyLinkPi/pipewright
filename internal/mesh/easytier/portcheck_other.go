//go:build !linux && !windows

// portcheck_other.go 非 Linux/Windows 平台的占用进程反查占位:探测器的绑定/分类逻辑
// 跨平台,仅进程反查无统一实现,返回空(best-effort 语义,只影响提示详略)。
package easytier

func occupantTCP(port int) string { return "" }
