package easytier

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestRenderAclConfig 验证 ACL 段的 TOML 形态:members 在 declares 之前(数组表会结束
// 当前表),declares 含全部已知组(不只是本机所属的组)。
func TestRenderAclConfig(t *testing.T) {
	cfg := Config{
		AclGroups:       []string{"admin", "dev"},
		AclGroupSecrets: []AclGroupSecret{{Name: "admin", Secret: "admin-pw"}, {Name: "guest", Secret: "guest-pw"}},
	}
	want := `# 由 pipewright 生成:身份组(ACL group)配置,保存配置时会被覆盖。
[acl.acl_v1.group]
members = ["admin", "dev"]

[[acl.acl_v1.group.declares]]
group_name = "admin"
group_secret = "admin-pw"

[[acl.acl_v1.group.declares]]
group_name = "guest"
group_secret = "guest-pw"

`
	if got := cfg.renderAclConfig(); got != want {
		t.Fatalf("renderAclConfig =\n%s\nwant\n%s", got, want)
	}

	// 只声明已知组、不加入任何组:members 写成空数组(EasyTier 允许 members/declares 缺省)。
	declareOnly := Config{AclGroupSecrets: []AclGroupSecret{{Name: "guest", Secret: "guest-pw"}}}
	got := declareOnly.renderAclConfig()
	if !strings.Contains(got, "members = []") || strings.Contains(got, `"admin"`) {
		t.Fatalf("仅声明形态不符:\n%s", got)
	}
}

// TestTomlString 验证 TOML 基本字符串转义:引号/反斜杠/换行等必须转义,否则写出坏 TOML。
func TestTomlString(t *testing.T) {
	for in, want := range map[string]string{
		"plain":  `"plain"`,
		`a"b`:    `"a\"b"`,
		`a\b`:    `"a\\b"`,
		"a\tb":   `"a\tb"`,
		"a\nb":   `"a\nb"`,
		"中文组":    `"中文组"`,
		"a$b${}": `"a$b${}"`, // $ 原样写出:由 --disable-env-parsing 保证不被环境变量展开
	} {
		if got := tomlString(in); got != want {
			t.Errorf("tomlString(%q) = %s, want %s", in, got, want)
		}
	}
}

// TestAclConfigPath 验证配置片段的落点:有实例目录用实例目录(多实例各自一份),
// 否则回落数据目录;两者皆空返回空目录(Start 据此拒绝启动)。
func TestAclConfigPath(t *testing.T) {
	if got := (Config{NetworkDir: "/d/easytier", DataDir: "/d"}).aclConfigPath(); got != filepath.Join("/d/easytier", "acl-groups.toml") {
		t.Fatalf("实例目录优先: %q", got)
	}
	if got := (Config{DataDir: "/d"}).aclConfigPath(); got != filepath.Join("/d", "acl-groups.toml") {
		t.Fatalf("回落数据目录: %q", got)
	}
	if got := (Config{}).aclConfigDir(); got != "" {
		t.Fatalf("无目录应返回空串: %q", got)
	}
	if (Config{}).hasAclGroups() {
		t.Fatal("未配置身份组不应启用")
	}
	if !(Config{AclGroupSecrets: []AclGroupSecret{{Name: "g", Secret: "s"}}}).hasAclGroups() {
		t.Fatal("仅声明已知组也应启用(需要配置文件)")
	}
}

// TestWriteAclConfig 验证落盘:内容与渲染一致、0600(含组密钥明文)、内容未变不重写、
// 内容变化原子替换且不留临时文件。
func TestWriteAclConfig(t *testing.T) {
	dir := t.TempDir()
	sup := New(Config{DataDir: dir,
		AclGroups:       []string{"admin"},
		AclGroupSecrets: []AclGroupSecret{{Name: "admin", Secret: "admin-pw"}},
	})
	if err := sup.writeAclConfig(); err != nil {
		t.Fatalf("writeAclConfig: %v", err)
	}
	path := filepath.Join(dir, aclConfigFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取: %v", err)
	}
	if string(raw) != sup.cfg.renderAclConfig() {
		t.Fatalf("落盘内容与渲染不一致:\n%s", raw)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	// Windows/NTFS 不映射 Unix 权限位,仅非 Windows 校验。
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("含组密钥明文应为 0600: %v", fi.Mode().Perm())
	}

	before := fi.ModTime()
	time.Sleep(20 * time.Millisecond)
	if err := sup.writeAclConfig(); err != nil {
		t.Fatalf("重复写入: %v", err)
	}
	if after, err := os.Stat(path); err != nil || !after.ModTime().Equal(before) {
		t.Fatalf("内容未变不应重写: before=%v err=%v", before, err)
	}

	sup.cfg.AclGroups = []string{"admin", "dev"}
	sup.cfg.AclGroupSecrets = append(sup.cfg.AclGroupSecrets, AclGroupSecret{Name: "dev", Secret: "dev-pw"})
	if err := sup.writeAclConfig(); err != nil {
		t.Fatalf("变更写入: %v", err)
	}
	if raw, err = os.ReadFile(path); err != nil || !strings.Contains(string(raw), `group_name = "dev"`) {
		t.Fatalf("变更未落盘: %s err=%v", raw, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("替换后不应残留临时文件: %v err=%v", entries, err)
	}
}

// TestSyncAclConfig 验证配置片段与当前配置同步:启用 → 落盘;组被清空 → 删除
// (组密钥明文不留盘);文件本就不存在时幂等;没有目录(不落盘)的实例不报错。
func TestSyncAclConfig(t *testing.T) {
	dir := t.TempDir()
	sup := New(Config{DataDir: dir,
		AclGroups:       []string{"admin"},
		AclGroupSecrets: []AclGroupSecret{{Name: "admin", Secret: "admin-pw"}},
	})
	if err := sup.syncAclConfig(); err != nil {
		t.Fatalf("启用时同步: %v", err)
	}
	path := filepath.Join(dir, aclConfigFileName)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("启用时应落盘: %v", err)
	}

	// 组被清空:上一版的明文文件必须删除。
	sup.cfg.AclGroups, sup.cfg.AclGroupSecrets = nil, nil
	if err := sup.syncAclConfig(); err != nil {
		t.Fatalf("清空后同步: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("清空身份组后应删除配置文件: %v", err)
	}

	// 幂等:文件已不存在时再同步不报错。
	if err := sup.syncAclConfig(); err != nil {
		t.Fatalf("重复同步: %v", err)
	}

	// 没有目录可放(如外部模式):不落盘、不报错。
	if err := New(Config{}).syncAclConfig(); err != nil {
		t.Fatalf("无目录同步: %v", err)
	}
}
