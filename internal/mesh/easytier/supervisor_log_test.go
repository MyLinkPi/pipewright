package easytier

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
)

// TestMaskArgs 验证命令行打码:组网密钥/凭据保留首尾、中间打码(分离与内联两种形态),
// 其余参数(网络名、peers、网段…)原样保留 —— 日志要能看到完整命令。
func TestMaskArgs(t *testing.T) {
	cfg := Config{NetworkSecret: "super-secret", Credential: "cred-token"}
	in := []string{
		"/usr/bin/easytier-core",
		"--network-name", "mynet",
		"--network-secret", "super-secret",
		"--credential", "cred-token",
		"--network-secret=inline=secret",
		"-p", "tcp://1.2.3.4:11010",
		"--manual-routes", "10.5.0.0/16",
	}
	got := maskArgs(cfg, in)
	want := []string{
		"/usr/bin/easytier-core",
		"--network-name", "mynet",
		"--network-secret", "supe***cret",
		"--credential", "cred***oken",
		"--network-secret=inli***cret",
		"-p", "tcp://1.2.3.4:11010",
		"--manual-routes", "10.5.0.0/16",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("maskArgs = %v, want %v", got, want)
	}

	// 参数值内嵌敏感明文(如密钥出现在路径/其他值里)也要被替换。
	got = maskArgs(cfg, []string{"--hostname", "host-super-secret"})
	if strings.Contains(strings.Join(got, ""), "super-secret") {
		t.Fatalf("内嵌密钥未打码:%v", got)
	}
}

// TestScanOutputMasksSecrets 验证子进程输出逐行进日志且密钥明文被打码(含 stderr
// 文本里带凭据的场景)。
func TestScanOutputMasksSecrets(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer log.SetOutput(os.Stderr)

	secrets := Config{NetworkSecret: "super-secret", Credential: "cred-token"}.sensitive()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	done := make(chan struct{})
	var sunk []string
	go func() {
		scanOutput(pr, "stderr", secrets, func(line string) { sunk = append(sunk, line) })
		close(done)
	}()

	_, _ = pw.WriteString("tunnel: established to peer super-secret\n")
	_, _ = pw.WriteString("credential cred-token rejected\n")
	_ = pw.Close() // 触发读端 EOF,scanOutput 退出
	<-done

	out := buf.String()
	if strings.Contains(out, "super-secret") || strings.Contains(out, "cred-token") {
		t.Fatalf("日志泄漏敏感明文:%s", out)
	}
	for _, want := range []string{"easytier-core(stderr): tunnel: established to peer supe***cret", "easytier-core(stderr): credential cred***oken rejected"} {
		if !strings.Contains(out, want) {
			t.Fatalf("缺少打码行 %q,got:%s", want, out)
		}
	}
	// sink 与日志共用同一份打码结果(状态展示不得比日志更泄露)。
	if len(sunk) != 2 || strings.Contains(strings.Join(sunk, "\n"), "super-secret") || strings.Contains(strings.Join(sunk, "\n"), "cred-token") {
		t.Fatalf("sink 行数/打码不符:%v", sunk)
	}
}

// TestMaskSecret 验证短值完整隐藏,长值仅保留可核对的首尾。
func TestMaskSecret(t *testing.T) {
	for secret, want := range map[string]string{
		"":           "***",
		"abc":        "***",
		"12345678":   "***",
		"123456789":  "1234***6789",
		"密钥abc密钥xyz": "密钥ab***钥xyz",
	} {
		if got := maskSecret(secret); got != want {
			t.Errorf("maskSecret(%q) = %q, want %q", secret, got, want)
		}
	}
}

// TestSensitiveSkipsShort 验证过短值不参与全文替换(易误伤普通输出),仅靠旗子级打码。
func TestSensitiveSkipsShort(t *testing.T) {
	got := Config{NetworkSecret: "abc"}.sensitive()
	if len(got) != 0 {
		t.Fatalf("短密钥不应进全文替换列表:%v", got)
	}
}

// TestSensitiveIncludesGroupSecrets 验证组密钥进全文打码列表:easytier-core 启动时会把
// 含 group_secret 的整份配置打进 stdout;过短值同样跳过。
func TestSensitiveIncludesGroupSecrets(t *testing.T) {
	cfg := Config{AclGroupSecrets: []AclGroupSecret{
		{Name: "admin", Secret: "admin-group-pw"},
		{Name: "dev", Secret: "abc"},
	}}
	got := cfg.sensitive()
	if len(got) != 1 || got[0] != "admin-group-pw" {
		t.Fatalf("sensitive = %v", got)
	}
	line := maskValue(`group_secret = "admin-group-pw"`, got)
	if strings.Contains(line, "admin-group-pw") {
		t.Fatalf("组密钥未打码:%s", line)
	}
}

// TestSensitiveIncludesEscapedForm 验证含引号/反斜杠的密钥按打印形态也打码:core 打印的
// 是解析后再序列化的配置(引号/反斜杠已转义),只收原文会漏打。
func TestSensitiveIncludesEscapedForm(t *testing.T) {
	cfg := Config{AclGroupSecrets: []AclGroupSecret{
		{Name: "g", Secret: `ab"cd\ef`},
	}}
	got := cfg.sensitive()
	line := maskValue(`group_secret = "ab\"cd\\ef"`, got)
	if strings.Contains(line, `ab\"cd\\ef`) {
		t.Fatalf("转义形态的组密钥未打码:%s", line)
	}
}
