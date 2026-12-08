//go:build windows

package easytier

import (
	"os"
	"testing"
)

// TestNetstatListeningPIDs 用 netstat -ano -p tcp 实录样例验证解析(IPv4/IPv6 行、
// 非 LISTENING 行、端口不符行均应正确过滤)。
func TestNetstatListeningPIDs(t *testing.T) {
	raw := `
活动连接

  协议  本地地址          外部地址          状态           PID
  TCP    0.0.0.0:443             0.0.0.0:0              LISTENING       4896
  TCP    0.0.0.0:11010           0.0.0.0:0              LISTENING       17284
  TCP    [::]:443                [::]:0                 LISTENING       4896
  TCP    192.168.1.5:443         192.168.1.9:52341      ESTABLISHED     4896
  TCP    127.0.0.1:8443          0.0.0.0:0              LISTENING       912
`
	got := netstatListeningPIDs(raw, 443)
	if len(got) != 2 || got[0] != 4896 || got[1] != 4896 {
		t.Fatalf("netstatListeningPIDs(443) = %v, want [4896 4896]", got)
	}
	if p := netstatListeningPIDs(raw, 8443); len(p) != 1 || p[0] != 912 {
		t.Fatalf("netstatListeningPIDs(8443) = %v, want [912]", p)
	}
	if p := netstatListeningPIDs(raw, 9999); len(p) != 0 {
		t.Fatalf("netstatListeningPIDs(9999) = %v, want 空", p)
	}
}

// TestTasklistProcessNameLive tasklist 为系统自带,用当前测试进程 PID 实查:应返回
// 非空进程名(go test 的可执行名)。
func TestTasklistProcessNameLive(t *testing.T) {
	name := tasklistProcessName(os.Getpid())
	if name == "" {
		t.Fatal("tasklistProcessName(自身 pid) 返回空")
	}
}
