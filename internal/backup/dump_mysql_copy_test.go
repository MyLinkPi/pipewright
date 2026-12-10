package backup

import (
	"strings"
	"testing"
	"time"
)

// TestStripMySQLForeignKeys 部分表复制剔除建表 DDL 外键子句(含尾逗号修复)。
func TestStripMySQLForeignKeys(t *testing.T) {
	cases := []struct {
		name, ddl, want string
	}{
		{
			name: "末行外键删除并修复尾逗号",
			ddl:  "CREATE TABLE `child` (\n  `id` int NOT NULL,\n  `pid` int DEFAULT NULL,\n  PRIMARY KEY (`id`),\n  CONSTRAINT `fk_p` FOREIGN KEY (`pid`) REFERENCES `parent` (`id`)\n) ENGINE=InnoDB",
			want: "CREATE TABLE `child` (\n  `id` int NOT NULL,\n  `pid` int DEFAULT NULL,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB",
		},
		{
			name: "中间外键删除不影响其余行",
			ddl:  "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  CONSTRAINT `fk_a` FOREIGN KEY (`id`) REFERENCES `a` (`id`),\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB",
			want: "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB",
		},
		{
			name: "无外键原样返回",
			ddl:  "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB",
			want: "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB",
		},
		{
			name: "CHECK 约束保留",
			ddl:  "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  CONSTRAINT `chk` CHECK ((`id` > 0))\n) ENGINE=InnoDB",
			want: "CREATE TABLE `t` (\n  `id` int NOT NULL,\n  CONSTRAINT `chk` CHECK ((`id` > 0))\n) ENGINE=InnoDB",
		},
	}
	for _, c := range cases {
		if got := stripMySQLForeignKeys(c.ddl); got != c.want {
			t.Errorf("%s:\ngot:\n%s\nwant:\n%s", c.name, got, c.want)
		}
	}
}

// TestRewriteViewSchema 视图体源库限定名改写(改名复制)。
func TestRewriteViewSchema(t *testing.T) {
	cases := []struct {
		name, ddl, src, tgt, want string
	}{
		{
			name: "限定引用改写",
			ddl:  "CREATE VIEW `v` AS select `src`.`t`.`id` AS `id` from `src`.`t`",
			src:  "src", tgt: "dst",
			want: "CREATE VIEW `v` AS select `dst`.`t`.`id` AS `id` from `dst`.`t`",
		},
		{name: "同名不改", ddl: "select `src`.`t`", src: "src", tgt: "src", want: "select `src`.`t`"},
		{name: "空目标不改", ddl: "select `src`.`t`", src: "src", tgt: "", want: "select `src`.`t`"},
		{name: "空源不改", ddl: "select `t`", src: "", tgt: "dst", want: "select `t`"},
	}
	for _, c := range cases {
		if got := rewriteViewSchema(c.ddl, c.src, c.tgt); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

// TestMySQLDumperRef bound 模式输出非限定名(复制),否则库限定名(服务器级备份)。
func TestMySQLDumperRef(t *testing.T) {
	bound := &mysqlDumper{bound: true}
	if got := bound.ref("db", "t"); got != "`t`" {
		t.Fatalf("bound ref = %q, want `t`", got)
	}
	server := &mysqlDumper{}
	if got := server.ref("db", "t"); got != "`db`.`t`" {
		t.Fatalf("server ref = %q, want `db`.`t`", got)
	}
	// 内嵌反引号双写。
	if got := bound.ref("db", "a`b"); !strings.Contains(got, "a``b") {
		t.Fatalf("bound ref 未双写反引号:%q", got)
	}
}

// TestStripMySQLDefiner 复制模式去除视图/例程 DDL 的 DEFINER(跨实例时目标未必有该账号)。
func TestStripMySQLDefiner(t *testing.T) {
	cases := []struct {
		name, ddl, want string
	}{
		{
			name: "视图",
			ddl:  "CREATE ALGORITHM=UNDEFINED DEFINER=`app`@`10.%` SQL SECURITY DEFINER VIEW `v` AS select `s`.`t`.`id` AS `id` from `s`.`t`",
			want: "CREATE ALGORITHM=UNDEFINED SQL SECURITY DEFINER VIEW `v` AS select `s`.`t`.`id` AS `id` from `s`.`t`",
		},
		{
			name: "存储过程(只替换语句头的 DEFINER;体内同形字符串不受影响)",
			ddl:  "CREATE DEFINER=`root`@`localhost` PROCEDURE `p`() BEGIN SELECT 'DEFINER=`x`@`y` kept'; END",
			want: "CREATE PROCEDURE `p`() BEGIN SELECT 'DEFINER=`x`@`y` kept'; END",
		},
		{name: "无 DEFINER 原样", ddl: "CREATE VIEW `v` AS SELECT 1", want: "CREATE VIEW `v` AS SELECT 1"},
	}
	for _, c := range cases {
		if got := stripMySQLDefiner(c.ddl); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

// TestFormatMySQLValueTime 时间列必须渲染为带引号字面量(连接 ParseTime=true,
// DATETIME/TIMESTAMP 扫出 time.Time;未处理会产出未加引号文本 → 回放 1064)。
func TestFormatMySQLValueTime(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"datetime", time.Date(2026, 12, 9, 21, 24, 6, 0, time.UTC), "'2026-12-09 21:24:06'"},
		{"fractional", time.Date(2026, 12, 9, 21, 24, 6, 123456000, time.UTC), "'2026-12-09 21:24:06.123456'"},
		{"date", time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), "'2026-12-09 00:00:00'"},
		{"int64", int64(42), "42"},
		{"float", 1.5, "1.5"},
		{"nil", nil, "NULL"},
	}
	for _, c := range cases {
		if got := formatMySQLValue(c.in, false); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	if got := formatMySQLValue([]byte{0x01, 0xff}, true); got != "X'01ff'" {
		t.Errorf("binary: got %s", got)
	}
}
