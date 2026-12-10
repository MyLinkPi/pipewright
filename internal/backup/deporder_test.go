package backup

import (
	"fmt"
	"testing"
	"time"
)

func TestDependencyOrder(t *testing.T) {
	cases := []struct {
		name string
		keys []string
		deps map[string][]string
		want []string
	}{
		{"无依赖保持入参次序", []string{"a", "b", "c"}, nil, []string{"a", "b", "c"}},
		{"被依赖者在前", []string{"a_top", "m_mid", "z_base"},
			map[string][]string{"a_top": {"z_base"}, "m_mid": {"a_top"}},
			[]string{"z_base", "a_top", "m_mid"}},
		{"只在本批内的名字算依赖", []string{"a", "b"},
			map[string][]string{"a": {"elsewhere"}},
			[]string{"a", "b"}},
		{"指向自己的条目不算依赖边", []string{"v", "w"},
			map[string][]string{"v": {"v", "w"}},
			[]string{"w", "v"}},
		{"环:剩余部分按入参次序输出,不丢不挂", []string{"x", "y", "z"},
			map[string][]string{"x": {"y"}, "y": {"x"}},
			[]string{"z", "x", "y"}},
	}
	for _, c := range cases {
		got := DependencyOrder(c.keys, c.deps)
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s:\n got %v\nwant %v", c.name, got, c.want)
		}
	}
}

func TestMysqlViewRefs(t *testing.T) {
	// SHOW CREATE VIEW 把标识符规范成反引号形式。是否带库名前缀取决于会话:连接选了视图
	// 所在库(平台备份/复制)时同库引用不带库名;未选库(实例级 dump)时全部带库名前缀。
	for _, tc := range []struct{ name, ddl string }{
		{"选了视图所在库",
			"CREATE ALGORITHM=UNDEFINED DEFINER=`u`@`h` SQL SECURITY DEFINER VIEW `a_top` AS " +
				"select `z_base`.`id` AS `id`,`m_mid`.`n` AS `n` from (`z_base` `b` join `m_mid`)"},
		{"未选库", "CREATE ALGORITHM=UNDEFINED DEFINER=`u`@`h` SQL SECURITY DEFINER VIEW `db`.`a_top` AS " +
			"select `db`.`z_base`.`id` AS `id`,`db`.`m_mid`.`n` AS `n` from (`db`.`z_base` `b` join `db`.`m_mid`)"},
	} {
		got := mysqlViewRefs(tc.ddl)
		for _, want := range []string{"a_top", "z_base", "m_mid"} {
			if !got[want] {
				t.Errorf("%s: mysqlViewRefs 漏了对象 %q: %v", tc.name, want, got)
			}
		}
		// `表或别名`.`列` 的后半段是列名:漏掉就会把同名的另一个视图当成依赖。
		// (隐式别名 `z_base` `b` 的 b 分不清,留在结果里——只是保守的误判。)
		if !got["b"] {
			t.Errorf("%s: 隐式别名应保守保留: %v", tc.name, got)
		}
		for _, col := range []string{"id", "n"} {
			if got[col] {
				t.Errorf("%s: mysqlViewRefs 把列名 %q 当成了对象引用: %v", tc.name, col, got)
			}
		}
	}
}

func TestOrderMySQLViews(t *testing.T) {
	ddls := map[string]string{
		"a_top":  "CREATE VIEW `a_top` AS select `m_mid`.`n` AS `n` from `m_mid`",
		"z_base": "CREATE VIEW `z_base` AS select 1 AS `x`",
		"m_mid":  "CREATE VIEW `m_mid` AS select `z_base`.`id` AS `id` from `z_base`",
		// 字符串字面量里恰好含 `z_base`:文本识别分不清,会当成引用。这只是保守的误判——
		// 让 solo 排在 z_base 之后,不影响正确性(与注明的 best-effort 一致)。
		"solo": "CREATE VIEW `solo` AS select 'literal `z_base`' AS `v`",
	}
	// 输入乱序;输出按字典序起排,被依赖者(z_base)最先,依赖链 a_top ← m_mid ← z_base 依次靠后。
	if got, want := fmt.Sprint(orderMySQLViews([]string{"solo", "m_mid", "a_top", "z_base"}, ddls)),
		fmt.Sprint([]string{"z_base", "m_mid", "solo", "a_top"}); got != want {
		t.Errorf("orderMySQLViews:\n got %s\nwant %s", got, want)
	}
	// 无字面量干扰时,不依赖任何视图的 solo 保持字典序最前。
	ddls["solo"] = "CREATE VIEW `solo` AS select 1 AS `v`"
	if got, want := fmt.Sprint(orderMySQLViews([]string{"solo", "m_mid", "a_top", "z_base"}, ddls)),
		fmt.Sprint([]string{"solo", "z_base", "m_mid", "a_top"}); got != want {
		t.Errorf("orderMySQLViews(无字面量干扰):\n got %s\nwant %s", got, want)
	}
	// 列名恰好是另一个视图名:不是依赖,两个视图各按字典序,互不牵制。
	ddls = map[string]string{
		"a_low": "CREATE VIEW `a_low` AS select `t`.`z_top` AS `z_top` from `t`",
		"z_top": "CREATE VIEW `z_top` AS select 1 AS `x`",
	}
	if got, want := fmt.Sprint(orderMySQLViews([]string{"a_low", "z_top"}, ddls)),
		fmt.Sprint([]string{"a_low", "z_top"}); got != want {
		t.Errorf("orderMySQLViews(列名撞视图名):\n got %s\nwant %s", got, want)
	}
}

func TestFormatMySQLValueZeroDate(t *testing.T) {
	// 驱动把零日期扫成 Go 零值 time.Time:须回写零日期,不能写成 0001-01-01。
	if got, want := formatMySQLValue(time.Time{}, false), "'0000-00-00 00:00:00'"; got != want {
		t.Errorf("零日期渲染 = %s, want %s", got, want)
	}
	if got, want := formatMySQLValue(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), false), "'2026-01-02 03:04:05'"; got != want {
		t.Errorf("普通时间渲染 = %s, want %s", got, want)
	}
}
