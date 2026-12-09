//go:build linux

package easytier

import "testing"

// TestListeningInodes 用 /proc/net/tcp 实录样例验证解析:443(0x1BB)的 LISTEN 表项
// 应取到 inode,非 LISTEN、端口不符、表头行均过滤。
//
// 样本格式说明:内核把 tx_queue:rx_queue 与 tr:tm->when 各输出为**单个** token
// (形如 00:00000000),数据行的空格分词共 10 列到 inode(f[9])。此前凭记忆伪造的
// 样本把 tr:tm 拆成两个 token,inode 错位到 f[10],CI(Linux)首跑即暴露 —— 该
// 测试带 linux 构建标签,Windows 开发机本地不执行,样本必须严格贴合格式。
func TestListeningInodes(t *testing.T) {
	raw := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:01BB 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 40573 1 0000000000000000 100 0 0 10 0
   1: 0100007F:2AF8 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 51244 1 0000000000000000 20 4 30 10 -1
   2: 0100007F:01BB 0100007F:CAF3 01 00000000:00000000 02:000C1EB6 00000000     0        0 61234 2 0000000000000000 20 4 27 10 -1
`
	got := listeningInodes([]string{raw}, 443)
	if len(got) != 1 {
		t.Fatalf("listeningInodes(443) = %v, want 仅 40573", got)
	}
	if _, ok := got["40573"]; !ok {
		t.Fatalf("listeningInodes(443) 未含 inode 40573: %v", got)
	}
	// 0x2AF8 = 11000:回环上的另一 LISTEN 表项应独立命中。
	if p := listeningInodes([]string{raw}, 11000); len(p) != 1 {
		t.Fatalf("listeningInodes(11000) = %v, want 仅 51244", p)
	} else if _, ok := p["51244"]; !ok {
		t.Fatalf("listeningInodes(11000) 未含 inode 51244: %v", p)
	}
	if p := listeningInodes([]string{raw}, 9999); len(p) != 0 {
		t.Fatalf("listeningInodes(9999) = %v, want 空", p)
	}
}
