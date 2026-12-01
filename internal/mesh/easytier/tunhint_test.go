package easytier

import (
	"strings"
	"testing"
)

// TestTunReadinessHint 覆盖容器里拿不到虚拟 IP 的三种典型环境缺陷,以及两类正常环境。
func TestTunReadinessHint(t *testing.T) {
	const capNetAdminBit = "0000000000001000" // 1 << 12
	cases := []struct {
		name      string
		uid       int
		tunDevice bool
		status    string
		want      string // 期望提示包含的关键字("" = 应无提示)
	}{
		{
			name: "缺 /dev/net/tun", uid: 0, tunDevice: false,
			status: "CapEff:\t" + capNetAdminBit + "\n",
			want:   "/dev/net/tun",
		},
		{
			name: "root 有 NET_ADMIN 正常", uid: 0, tunDevice: true,
			status: "CapEff:\t" + capNetAdminBit + "\nCapAmb:\t0000000000000000\n",
			want:   "",
		},
		{
			name: "root 无 NET_ADMIN(容器 cap_drop)", uid: 0, tunDevice: true,
			status: "CapEff:\t0000000000000000\n",
			want:   "CAP_NET_ADMIN",
		},
		{
			name: "非 root 且无 ambient(仅 cap_add)", uid: 1000, tunDevice: true,
			status: "CapEff:\t" + capNetAdminBit + "\nCapAmb:\t0000000000000000\n",
			want:   "非 root",
		},
		{
			name: "非 root 有 ambient 正常", uid: 1000, tunDevice: true,
			status: "CapEff:\t" + capNetAdminBit + "\nCapAmb:\t" + capNetAdminBit + "\n",
			want:   "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tunReadinessHint(tc.uid, tc.tunDevice, tc.status)
			if tc.want == "" {
				if got != "" {
					t.Fatalf("期望无提示,得到 %q", got)
				}
				return
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("提示 %q 不含关键字 %q", got, tc.want)
			}
		})
	}
}

func TestCapabilityMask(t *testing.T) {
	status := "Name:\tpipewright\nCapInh:\t0000000000000000\nCapEff:\t000001ffffffffff\nCapBnd:\t000001ffffffffff\nCapAmb:\t0000000000000000\n"
	if got := capabilityMask(status, "CapEff"); got == 0 {
		t.Fatal("CapEff 解析失败")
	}
	if got := capabilityMask(status, "CapAmb"); got != 0 {
		t.Fatalf("CapAmb 应为 0,得到 %#x", got)
	}
	if got := capabilityMask(status, "CapPrm"); got != 0 {
		t.Fatal("缺失的键应返回 0")
	}
	// 无 NET_ADMIN 的位图(默认 Docker nonroot 形态)。
	if hasCap(capabilityMask("CapEff:\t00000000a80425fb\n", "CapEff")) {
		t.Fatal("默认能力位不应含 CAP_NET_ADMIN")
	}
	if !hasCap(1 << 12) {
		t.Fatal("1<<12 应判定为 CAP_NET_ADMIN")
	}
}
