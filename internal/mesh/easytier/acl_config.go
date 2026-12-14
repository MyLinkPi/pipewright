// acl_config.go 负责把身份组(ACL group)配置落成 easytier-core 可加载的 TOML 片段。
//
// EasyTier 的身份组没有命令行旗子,只能经配置文件声明([acl.acl_v1.group] 的 members /
// declares)。监督器在每次拉起子进程前把该段写入 <NetworkDir 或 DataDir>/acl-groups.toml,
// 并以 --config-file 传入:命令行参数会合并进文件配置并覆盖,所以文件里只放 ACL 段,
// 其余设置照旧走命令行(仍是单网络实例)。组被清空后该文件随即删除,不把组密钥明文
// 留在盘上(见 syncAclConfig)。
//
// 密钥纪律:group_secret 明文落盘(0600),绝不入日志 —— easytier-core 启动时会把合并后的
// 整份配置打进 stdout,监督器经 Config.sensitive() 逐行打码(见 supervisor_log.go)。
package easytier

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// AclGroupSecret 是一个已知的身份组及其共享密钥(EasyTier declares 项):本机所属的组
// 用它生成身份证明,其余组用它校验对端身份。须与集群内其他节点的组定义一致。
type AclGroupSecret struct {
	Name   string
	Secret string
}

// aclConfigFileName 是 ACL 配置片段的文件名(落在实例目录下)。
const aclConfigFileName = "acl-groups.toml"

// hasAclGroups 报告是否启用身份组(任一列表非空即需要配置文件)。
func (c Config) hasAclGroups() bool {
	return len(c.AclGroups) > 0 || len(c.AclGroupSecrets) > 0
}

// aclConfigDir 是配置片段所在目录:有实例目录用实例目录,否则回落数据目录;都没有
// 返回空串(Start 据此拒绝启动)。
func (c Config) aclConfigDir() string {
	if c.NetworkDir != "" {
		return c.NetworkDir
	}
	return c.DataDir
}

func (c Config) aclConfigPath() string {
	return filepath.Join(c.aclConfigDir(), aclConfigFileName)
}

// renderAclConfig 生成只含 ACL 身份组段的 TOML。members 必须写在 declares 之前
// (TOML 的数组表会结束当前表);declares 含全部已知组,不只是本机所属的组。
func (c Config) renderAclConfig() string {
	var b strings.Builder
	b.WriteString("# 由 pipewright 生成:身份组(ACL group)配置,保存配置时会被覆盖。\n")
	fmt.Fprintf(&b, "[acl.acl_v1.group]\nmembers = %s\n\n", tomlArray(c.AclGroups))
	for _, g := range c.AclGroupSecrets {
		fmt.Fprintf(&b, "[[acl.acl_v1.group.declares]]\ngroup_name = %s\ngroup_secret = %s\n\n",
			tomlString(g.Name), tomlString(g.Secret))
	}
	return b.String()
}

func tomlArray(items []string) string {
	quoted := make([]string, 0, len(items))
	for _, it := range items {
		quoted = append(quoted, tomlString(it))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// tomlString 生成 TOML 基本字符串。控制字符由上层归一化拒绝;这里仍转义常见的
// 几个,保证任何输入都不会写出坏 TOML。
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// tomlEscapeBody 返回 TOML 基本字符串的转义体(不含包裹引号):core 打印的是解析后再
// 序列化的配置,日志打码要按这个形态匹配(sensitive() 同时纳入原文与转义体)。
func tomlEscapeBody(s string) string {
	quoted := tomlString(s)
	if len(quoted) < 2 {
		return s
	}
	return quoted[1 : len(quoted)-1]
}

// writeAclConfig 把 ACL 段落盘(0600:含组密钥明文)。内容未变则不重写;有变化时
// 先写临时文件再 rename 原子替换,子进程不会读到半截配置。
func (s *Supervisor) writeAclConfig() error {
	path := s.cfg.aclConfigPath()
	content := s.cfg.renderAclConfig()
	if old, err := os.ReadFile(path); err == nil && string(old) == content {
		return nil
	}
	if err := os.MkdirAll(s.cfg.aclConfigDir(), 0o755); err != nil {
		return fmt.Errorf("easytier: 创建配置目录: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return fmt.Errorf("easytier: 写入身份组配置: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("easytier: 替换身份组配置: %w", err)
	}
	return nil
}

// syncAclConfig 让磁盘上的身份组配置与当前配置一致:启用 → 写入(0600);未启用 → 删掉
// 上一版本留在目录里的文件(里面是组密钥明文,不再使用就不留盘)。子进程启动前调用。
func (s *Supervisor) syncAclConfig() error {
	if s.cfg.hasAclGroups() {
		return s.writeAclConfig()
	}
	if s.cfg.aclConfigDir() == "" {
		return nil
	}
	if err := os.Remove(s.cfg.aclConfigPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		// 删除失败不阻断组网(文件本身 0600),但明文残留必须可见。
		log.Printf("easytier: 清理身份组配置失败(组密钥明文可能残留): %v", err)
	}
	return nil
}
