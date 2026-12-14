// 本文件负责把 easytier-core 的完整命令行与子进程 stdout/stderr 透传到平台日志
// (pwclient log / 控制台日志),密钥与凭据在落日志前打码。

package easytier

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
)

// maskArgFlags 是值需打码的敏感旗子(小写比较):组网密钥、临时凭据。身份组的密钥不在
// 命令行上(--config-file 的值只是路径),由 sensitive() 全文打码覆盖。
var maskArgFlags = map[string]bool{
	"--network-secret": true,
	"--credential":     true,
}

const (
	maskPlaceholder = "***"
	maskKeep        = 4
)

// maskSecret 保留长凭据首尾各 4 个字符便于核对,中间统一打码;
// 过短的值全部打码,避免只遮一个字符时几乎暴露完整凭据。
func maskSecret(secret string) string {
	runes := []rune(secret)
	if len(runes) <= 2*maskKeep {
		return maskPlaceholder
	}
	return string(runes[:maskKeep]) + maskPlaceholder + string(runes[len(runes)-maskKeep:])
}

// sensitive 返回配置中不得明文落日志的敏感值(密钥/凭据/组密钥)。
// 值里的引号/反斜杠/换行进 core 打印的配置会变成转义形态(原文匹配不到),故同时纳入
// TOML/JSON 同款的转义体;不含需转义字符时两者相同,只收一份。
func (c Config) sensitive() []string {
	var out []string
	add := func(s string) {
		if len(s) < 4 { // 过短值参与全文替换易误伤普通输出
			return
		}
		out = append(out, s)
		if esc := tomlEscapeBody(s); esc != s {
			out = append(out, esc)
		}
	}
	add(c.NetworkSecret)
	add(c.Credential)
	// 组密钥会被 easytier-core 随启动时的整份配置打进 stdout,同样逐行打码。
	for _, g := range c.AclGroupSecrets {
		add(g.Secret)
	}
	return out
}

// maskArgs 生成打码后的命令行(逐参数,含二进制路径):敏感旗子的值保留首尾、中间打码;
// 同时把值串内残留的敏感明文(如凭据内嵌于其他参数值)一并替换。
func maskArgs(cfg Config, args []string) []string {
	secrets := cfg.sensitive()
	out := make([]string, 0, len(args))
	maskNext := false
	for _, a := range args {
		if maskNext {
			out = append(out, maskSecret(a))
			maskNext = false
			continue
		}
		if name, value, ok := strings.Cut(a, "="); ok && maskArgFlags[strings.ToLower(name)] {
			out = append(out, name+"="+maskSecret(value))
			continue
		}
		if maskArgFlags[strings.ToLower(a)] {
			out = append(out, a)
			maskNext = true
			continue
		}
		out = append(out, maskValue(a, secrets))
	}
	return out
}

// maskValue 把字符串里出现的敏感明文替换为保留首尾的部分掩码。
func maskValue(s string, secrets []string) string {
	for _, sec := range secrets {
		if strings.Contains(s, sec) {
			s = strings.ReplaceAll(s, sec, maskSecret(sec))
		}
	}
	return s
}

// stdioPipe 是一路子进程输出的日志管道:write 已交给 cmd 作其继承副本,closeWrite
// 关闭本进程持的那份(必须在 Start 之后调);读端由 scanOutput 在 EOF 后关闭。
// 零值(管道创建失败)安全。
type stdioPipe struct {
	write *os.File
}

func (p stdioPipe) closeWrite() {
	if p.write != nil {
		_ = p.write.Close()
	}
}

// logPipe 为 cmd 的一路输出(stdout/stderr)建立打码日志管道并挂到 cmd 上;失败时
// 返回错误且该路输出保持丢弃(行为等同改造前)。sink 非 nil 时逐行收到**已打码**
// 的内容(监督器据此提取 TUN/DHCP 失败行;日志落盘与状态展示共用同一份打码结果)。
func logPipe(cmd *exec.Cmd, desc string, cfg Config, sink func(string)) (stdioPipe, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return stdioPipe{}, fmt.Errorf("easytier: 创建 %s 日志管道:%w", desc, err)
	}
	go scanOutput(pr, desc, cfg.sensitive(), sink)
	if desc == "stderr" {
		cmd.Stderr = pw
	} else {
		cmd.Stdout = pw
	}
	return stdioPipe{write: pw}, nil
}

// scanOutput 扫读管道并逐行打码落日志(不截断,保留完整输出;行尾换行由 log
// 自带)。写端的全部副本(子进程继承的那份由 OS 随其退出关闭)关闭后读到 EOF
// 退出;自己持的读端在退出时关闭。超 64KB 默认上限的长行经 Buffer 放宽到 1MB。
func scanOutput(pr *os.File, desc string, secrets []string, sink func(string)) {
	defer pr.Close()
	sc := bufio.NewScanner(pr)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			masked := maskValue(line, secrets)
			log.Printf("easytier-core(%s): %s", desc, masked)
			if sink != nil {
				sink(masked)
			}
		}
	}
}

// coreTunFailureLine 判定一行子进程输出是否为 TUN/DHCP 建链失败。只收 EasyTier
// 实际会打的三类错误行(小写匹配),避免把 "tun device created" 之类信息行误报成故障。
func coreTunFailureLine(line string) bool {
	l := strings.ToLower(line)
	return strings.Contains(l, "dhcp apply failed") ||
		strings.Contains(l, "failed to create native interface") ||
		strings.Contains(l, "failed to create tun")
}

// tailAbbrev 保留尾部 n 个字符(错误详情通常写在行尾),超长时加省略前缀。
func tailAbbrev(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return "…" + string(r[len(r)-n:])
}
