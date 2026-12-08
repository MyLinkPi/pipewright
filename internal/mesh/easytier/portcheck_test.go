package easytier

import (
	"net"
	"testing"
)

// TestProbeTCPInUse 核心语义:被监听端口探测为不可用且 reason=in_use。占住通配地址
// 的临时端口再探测 0.0.0.0 同端口 —— 地址重叠,绑定必冲突(Windows/Linux 同语义)。
func TestProbeTCPInUse(t *testing.T) {
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port

	p := ProbeTCP(port)
	if p.Available {
		t.Fatalf("ProbeTCP(被占端口 %d) 误报可用: %+v", port, p)
	}
	if p.Reason != "in_use" {
		t.Fatalf("reason = %q, want in_use (%+v)", p.Reason, p)
	}
}

// TestProbeTCPFreePort 从临时监听取一个已释放端口探测:应当 Available(极端情形下
// 被系统复用,重取一次)。
func TestProbeTCPFreePort(t *testing.T) {
	for range 3 {
		l, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		if p := ProbeTCP(port); p.Available {
			return
		}
	}
	t.Fatal("连续 3 次取临时端口均探测为不可用")
}
