package easytier

import "testing"

// TestCoreTunFailureLine 只认 EasyTier 的 TUN/DHCP 失败行,信息行不得误报。
func TestCoreTunFailureLine(t *testing.T) {
	failures := []string{
		"ERROR easytier::gateway::dhcp: DHCP apply failed previous=None next=Some(10.126.126.7/24) err=failed to create tun device: Operation not permitted",
		"failed to create native interface error=Permission denied",
		"Failed to create TUN device: /dev/net/tun",
	}
	for _, line := range failures {
		if !coreTunFailureLine(line) {
			t.Fatalf("应识别为 TUN/DHCP 失败:%q", line)
		}
	}
	infos := []string{
		"tun device created: tun0",
		"DHCP address changed: 10.126.126.7/24",
		"peer connected: 10.126.126.1",
	}
	for _, line := range infos {
		if coreTunFailureLine(line) {
			t.Fatalf("信息行被误判为失败:%q", line)
		}
	}
}

// TestTailAbbrev 超长时保留尾部(错误详情在行尾),按字符截断不切坏多字节。
func TestTailAbbrev(t *testing.T) {
	if got := tailAbbrev("short", 10); got != "short" {
		t.Fatalf("短串不应截断,得到 %q", got)
	}
	if got := tailAbbrev("0123456789", 4); got != "…6789" {
		t.Fatalf("应保留尾部 4 字符,得到 %q", got)
	}
	if got := tailAbbrev("错误发生在尾部", 2); got != "…尾部" {
		t.Fatalf("中文按字符截断,得到 %q", got)
	}
}
