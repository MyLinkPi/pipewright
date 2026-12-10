package dbbackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestPGTableKey 表引用规整(裸名归 public,与 dbadmin 引用约定一致)。
func TestPGTableKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"users", "public.users"},
		{"public.users", "public.users"},
		{"s1.t", "s1.t"},
	}
	for _, c := range cases {
		if got := pgTableKey(c.in); got != c.want {
			t.Errorf("pgTableKey(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// ── 桩:按查询内容返回预制行(不触网;pg_catalog SQL 本身由 PGlite 真库探针验证)──

// stubRows 是 pgRows 的最小实现。
type stubRows struct {
	rows [][]any
	i    int
}

func (r *stubRows) Next() bool {
	if r.i >= len(r.rows) {
		return false
	}
	r.i++
	return true
}

func (r *stubRows) Scan(dest ...any) error {
	row := r.rows[r.i-1]
	for i, d := range dest {
		if i >= len(row) {
			return fmt.Errorf("stub: 第 %d 列缺值", i)
		}
		if err := stubAssign(d, row[i]); err != nil {
			return err
		}
	}
	return nil
}

func (r *stubRows) Err() error   { return nil }
func (r *stubRows) Close() error { return nil }

func stubAssign(dest, v any) error {
	switch d := dest.(type) {
	case *any: // 取数行的通用目标(渲染输入)
		*d = v
	case *string:
		s, ok := v.(string)
		if !ok {
			return fmt.Errorf("stub: %T 不是 string", v)
		}
		*d = s
	case *bool:
		b, ok := v.(bool)
		if !ok {
			return fmt.Errorf("stub: %T 不是 bool", v)
		}
		*d = b
	case *int64:
		n, ok := v.(int64)
		if !ok {
			return fmt.Errorf("stub: %T 不是 int64", v)
		}
		*d = n
	case *sql.NullString:
		s, ok := v.(sql.NullString)
		if !ok {
			return fmt.Errorf("stub: %T 不是 NullString", v)
		}
		*d = s
	case *sql.NullInt64:
		n, ok := v.(sql.NullInt64)
		if !ok {
			return fmt.Errorf("stub: %T 不是 NullInt64", v)
		}
		*d = n
	default:
		return fmt.Errorf("stub: 不支持的目标类型 %T", dest)
	}
	return nil
}

// pgStub 按查询特征分派预制行,并记录取数 SELECT(供断言列形态)。
type pgStub struct {
	seqErr   error              // 非空 = 序举序列查询返回该错误
	schemas  [][]any            // dumpSchemas 行
	tables   [][]any            // dumpTables 行
	seqs     [][]any            // loadSequences 行
	cols     map[string][][]any // schema.table → tableColumns 行(带 $1/$2 参数)
	fks      map[string][][]any // schema.table → collectForeignKeys 行(带参数)
	views    [][]any            // dumpViews 行
	viewDeps [][]any            // viewDeps 行(视图 → 视图 引用边)
	data     map[string][][]any // 表限定名 → 数据行
	selects  []string           // 取数 SELECT(断言 ::text 列形态)
}

func (s *pgStub) Query(_ context.Context, q string, args ...any) (pgRows, error) {
	tableOf := func() string { return fmt.Sprint(args[0]) + "." + fmt.Sprint(args[1]) }
	switch {
	case strings.Contains(q, "JOIN pg_sequences s"):
		if s.seqErr != nil {
			return nil, s.seqErr
		}
		return &stubRows{rows: s.seqs}, nil
	case strings.Contains(q, "SELECT DISTINCT n.nspname"):
		return &stubRows{rows: s.schemas}, nil
	case strings.Contains(q, "pg_attrdef"):
		return &stubRows{rows: s.cols[tableOf()]}, nil
	case strings.Contains(q, "FROM pg_index x"):
		return &stubRows{}, nil
	case strings.Contains(q, "FROM pg_constraint con"):
		return &stubRows{rows: s.fks[tableOf()]}, nil
	case strings.Contains(q, "JOIN pg_rewrite rw"):
		return &stubRows{rows: s.viewDeps}, nil
	case strings.Contains(q, "relkind = 'v'"):
		return &stubRows{rows: s.views}, nil
	case strings.Contains(q, "c.relkind IN ('r','p') AND n.nspname NOT IN"):
		return &stubRows{rows: s.tables}, nil
	case strings.HasPrefix(q, `SELECT "`):
		s.selects = append(s.selects, q)
		return &stubRows{rows: s.data[q[strings.LastIndex(q, ` FROM `)+len(` FROM `):]]}, nil
	}
	return nil, fmt.Errorf("stub: 未识别的查询:\n%s", q)
}

// seqRow 生成 loadSequences 结果行(参数顺序 = SELECT 列序)。
func seqRow(schema, name, typ string, last sql.NullInt64, ownSchema, ownTable, ownColumn, identity sql.NullString) []any {
	return []any{schema, name, typ, int64(1), int64(1), int64(2147483647), int64(1), false, int64(1), last,
		ownSchema, ownTable, ownColumn, identity}
}

func ns(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
func ni(v int64) sql.NullInt64   { return sql.NullInt64{Int64: v, Valid: true} }

// newPGStub 是一份固定目录的库:schema s1;public.t_a(serial + bytea + text)、
// public.t_b(GENERATED ALWAYS identity,外键指向 t_a)、s1.t_c(含 STORED 生成列);独立
// 序列 free_seq;视图 v_a 与「a_top 依赖 z_base」。列行的末位是 attgenerated 标记
// (空 = 普通列)。
func newPGStub() *pgStub {
	null := sql.NullString{}
	return &pgStub{
		seqs: [][]any{
			seqRow("public", "free_seq", "bigint", sql.NullInt64{}, null, null, null, null),
			seqRow("public", "t_a_id_seq", "integer", ni(5), ns("public"), ns("t_a"), ns("id"), null),
			seqRow("public", "t_b_id_seq", "integer", ni(3), ns("public"), ns("t_b"), ns("id"), ns("a")),
		},
		schemas: [][]any{{"s1"}},
		tables:  [][]any{{"public", "t_a"}, {"public", "t_b"}, {"s1", "t_c"}},
		cols: map[string][][]any{
			"public.t_a": {
				{"id", "integer", true, ns("nextval('t_a_id_seq'::regclass)"), false, "", null},
				{"body", "bytea", false, null, true, "", null},
				{"note", "text", false, null, false, "", null},
			},
			"public.t_b": {
				{"id", "integer", true, null, false, "", null},
				{"pid", "integer", false, null, false, "", null},
				// 列级排序规则与类型默认不同 → 建表输出 COLLATE。
				{"name", "character varying(64)", false, null, false, "", ns(`"en-x-icu"`)},
			},
			"s1.t_c": {
				{"id", "bigint", true, null, false, "", null},
				{"v", "text", false, null, false, "", null},
				// 生成列:表达式存放在默认值槽位,带 attgenerated = s 标记。
				{"twice", "text", false, ns("v || v"), false, "s", null},
			},
		},
		// 约束行:name | def | 引用表 schema | 引用表 | 类型(f = 外键,c = CHECK)。
		fks: map[string][][]any{
			"public.t_b": {
				{"t_b_pid_fkey", "FOREIGN KEY (pid) REFERENCES public.t_a(id)", ns("public"), ns("t_a"), "f"},
				{"t_b_name_check", "CHECK ((length((name)::text) > 0))", null, null, "c"},
			},
		},
		views: [][]any{
			{"public", "a_top", "SELECT * FROM public.z_base;"},
			{"public", "v_a", "SELECT id, name\n FROM public.t_a;"},
			{"public", "z_base", "SELECT * FROM public.t_a;"},
		},
		// a_top 依赖字典序靠后的 z_base。
		viewDeps: [][]any{{"public", "a_top", "public", "z_base"}},
		data: map[string][][]any{
			`"public"."t_a"`: {{int64(1), []byte{0xde, 0xad}, "x"}},
			`"public"."t_b"`: {{int64(1), int64(1), "n"}},
			`"s1"."t_c"`:     {{int64(7), "c"}},
		},
	}
}

func dumpWithStub(t *testing.T, stub *pgStub, tables []string) string {
	t.Helper()
	var b strings.Builder
	if err := dumpPostgresDatabase(context.Background(), stub, tables, &b); err != nil {
		t.Fatalf("dump: %v", err)
	}
	return b.String()
}

// mustOrder 断言若干片段按序出现(缺一或乱序即失败)。
func mustOrder(t *testing.T, dump string, parts ...string) {
	t.Helper()
	pos := 0
	for _, p := range parts {
		i := strings.Index(dump[pos:], p)
		if i < 0 {
			t.Fatalf("dump 缺少片段(或次序不对)%q;此前已匹配到偏移 %d\n%s", p, pos, dump)
		}
		pos += i + len(p)
	}
}

func TestRenderPGSequence(t *testing.T) {
	got := renderPGSequence(pgSequence{Schema: "public", Name: "s", DataType: "integer",
		Start: 10, Min: 5, Max: 100, Inc: 5, Cache: 20, Cycle: true})
	want := `CREATE SEQUENCE IF NOT EXISTS "public"."s" AS integer INCREMENT BY 5 MINVALUE 5 MAXVALUE 100 START WITH 10 CACHE 20 CYCLE;`
	if got != want {
		t.Fatalf("renderPGSequence:\n got %s\nwant %s", got, want)
	}
	if got := pgRegclassName(`od"d`, `x'y`); got != `"od""d"."x''y"` {
		t.Fatalf("pgRegclassName = %q", got)
	}
}

func TestRenderPGColumnIdentity(t *testing.T) {
	cases := []struct {
		name string
		in   pgColumn
		want string
	}{
		{"普通默认值", pgColumn{Name: "id", Type: "integer", NotNull: true, HasDef: true, Default: "nextval('s')"},
			`"id" integer DEFAULT nextval('s') NOT NULL`},
		{"ALWAYS 带序列名", pgColumn{Name: "id", Type: "integer", NotNull: true, Identity: "a", IdentitySeq: `"public"."t_id_seq"`},
			`"id" integer GENERATED ALWAYS AS IDENTITY (SEQUENCE NAME "public"."t_id_seq") NOT NULL`},
		{"BY DEFAULT 无序列名", pgColumn{Name: "id", Type: "bigint", Identity: "d"},
			`"id" bigint GENERATED BY DEFAULT AS IDENTITY`},
		{"identity 取代列默认值", pgColumn{Name: "id", Type: "integer", Identity: "a", HasDef: true, Default: "nextval('x')"},
			`"id" integer GENERATED ALWAYS AS IDENTITY`},
	}
	for _, c := range cases {
		if got := renderPGColumn(c.in); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
}

func TestPGDumpWholeDatabaseStructure(t *testing.T) {
	stub := newPGStub()
	dump := dumpWithStub(t, stub, nil)

	mustOrder(t, dump,
		`CREATE SCHEMA IF NOT EXISTS "s1";`,
		// 独立序列在表之前;从未取号(未用过)的序列不 setval。
		`CREATE SEQUENCE IF NOT EXISTS "public"."free_seq" AS bigint INCREMENT BY 1 MINVALUE 1 MAXVALUE 2147483647 START WITH 1 CACHE 1 NO CYCLE;`,
		// 属表序列在建表块内、DROP TABLE 之后(DROP 会连带删掉属表序列)。
		`DROP TABLE IF EXISTS "public"."t_a" CASCADE;`,
		`CREATE SEQUENCE IF NOT EXISTS "public"."t_a_id_seq" AS integer`,
		`CREATE TABLE "public"."t_a" (`,
		`CREATE TABLE "public"."t_b" (`,
		// 表建完才输出归属与取值。
		`ALTER SEQUENCE "public"."t_a_id_seq" OWNED BY "public"."t_a"."id";`,
		`SELECT setval('"public"."t_a_id_seq"', 5, true);`,
		`SELECT setval('"public"."t_b_id_seq"', 3, true);`,
		// 视图按依赖序:z_base 先于依赖它的 a_top(字典序恰好相反)。
		`CREATE OR REPLACE VIEW "public"."v_a"`,
		`CREATE OR REPLACE VIEW "public"."z_base"`,
		`CREATE OR REPLACE VIEW "public"."a_top"`,
	)
	// identity 序列随建表自动创建,不得显式 CREATE SEQUENCE。
	if strings.Contains(dump, `CREATE SEQUENCE IF NOT EXISTS "public"."t_b_id_seq"`) {
		t.Error("identity 内部序列不应显式创建")
	}
	if strings.Contains(dump, `setval('"public"."free_seq"'`) {
		t.Error("从未取号的序列不应 setval")
	}
	if !strings.Contains(dump, `"id" integer GENERATED ALWAYS AS IDENTITY (SEQUENCE NAME "public"."t_b_id_seq") NOT NULL`) {
		t.Error("identity 列未按 identity 子句渲染")
	}
	// 生成列渲染成 GENERATED ALWAYS AS (…) STORED,不是 DEFAULT(默认表达式不能引用其他列)。
	if !strings.Contains(dump, `"twice" text GENERATED ALWAYS AS (v || v) STORED`) {
		t.Error("生成列未按 GENERATED ALWAYS AS … STORED 渲染")
	}
	if strings.Contains(dump, "DEFAULT (v || v)") {
		t.Error("生成列被当成 DEFAULT 渲染")
	}
	// 取值:除 bytea 外一律 ::text;bytea 取原始字节。
	wantSelects := []string{
		`SELECT "id"::text,"body","note"::text FROM "public"."t_a"`,
		`SELECT "id"::text,"pid"::text,"name"::text FROM "public"."t_b"`,
		`SELECT "id"::text,"v"::text FROM "s1"."t_c"`,
	}
	if fmt.Sprint(stub.selects) != fmt.Sprint(wantSelects) {
		t.Fatalf("取数 SELECT 形态不符:\n got %q\nwant %q", stub.selects, wantSelects)
	}
	// GENERATED ALWAYS 自增列的表,数据回放须声明覆盖;其余表不带。
	if !strings.Contains(dump, `INSERT INTO "public"."t_b" ("id","pid","name") OVERRIDING SYSTEM VALUE VALUES`) {
		t.Error("identity ALWAYS 表的数据 INSERT 缺 OVERRIDING SYSTEM VALUE")
	}
	if !strings.Contains(dump, `INSERT INTO "public"."t_a" ("id","body","note") VALUES`) {
		t.Error("普通表的 INSERT 不应带覆盖声明")
	}
	if !strings.Contains(dump, `(1,decode('dead', 'hex'),'x')`) {
		t.Error("bytea 未按 decode() 渲染")
	}
	if !strings.Contains(dump, "ALTER TABLE \"public\".\"t_b\" ADD CONSTRAINT \"t_b_pid_fkey\" FOREIGN KEY (pid) REFERENCES public.t_a(id);") {
		t.Error("外键段缺失")
	}
	// CHECK 约束不随索引走,须单独输出;列级排序规则随建表语句输出。
	if !strings.Contains(dump, `ALTER TABLE "public"."t_b" ADD CONSTRAINT "t_b_name_check" CHECK ((length((name)::text) > 0));`) {
		t.Error("CHECK 约束段缺失")
	}
	if !strings.Contains(dump, `"name" character varying(64) COLLATE "en-x-icu"`) {
		t.Error("列级排序规则未输出 COLLATE 子句")
	}
}

func TestPGDumpSubset(t *testing.T) {
	stub := newPGStub()
	// 裸名归 public;只选 t_b。
	dump := dumpWithStub(t, stub, []string{"t_b"})

	if strings.Contains(dump, "t_a\") CASCADE") || strings.Contains(dump, "t_c") || strings.Contains(dump, `CREATE OR REPLACE VIEW`) {
		t.Fatalf("部分表复制不应携带未选表/视图:\n%s", dump)
	}
	if strings.Contains(dump, "CREATE SCHEMA") {
		t.Error("没有选中表的 schema 不应创建")
	}
	if strings.Contains(dump, `"t_b_pid_fkey"`) {
		t.Error("指向未选表的外键应跳过")
	}
	// 选中表自己的 CHECK 约束照常带走(只在本表内,不依赖未选表)。
	if !strings.Contains(dump, `ADD CONSTRAINT "t_b_name_check" CHECK`) {
		t.Error("部分表复制丢了选中表的 CHECK 约束")
	}
	// 属表未选的序列不输出;选中表的 identity 序列仍 setval;选中 schema 的独立序列保留。
	if strings.Contains(dump, "t_a_id_seq") {
		t.Error("未选表的属表序列不应输出")
	}
	if !strings.Contains(dump, `SELECT setval('"public"."t_b_id_seq"', 3, true);`) || !strings.Contains(dump, `"public"."free_seq"`) {
		t.Error("选中表序列 / 所在 schema 的独立序列应保留")
	}
	if len(stub.selects) != 1 || !strings.Contains(stub.selects[0], `"public"."t_b"`) {
		t.Fatalf("部分表复制只应读取选中表数据:%q", stub.selects)
	}
}

// TestPGDumpOldServerNoSequences PG 10 之前无 pg_sequences(42P01):按旧行为跳过序列,
// 其余照常输出,不构成回归。
func TestPGDumpOldServerNoSequences(t *testing.T) {
	stub := newPGStub()
	stub.seqErr = &pgconn.PgError{Code: "42P01", Message: `relation "pg_sequences" does not exist`}
	dump := dumpWithStub(t, stub, nil)
	if strings.Contains(dump, "SEQUENCE") || strings.Contains(dump, "AS IDENTITY") {
		t.Fatalf("旧版服务器不应输出序列语句:\n%s", dump)
	}
	if !strings.Contains(dump, "CREATE TABLE \"public\".\"t_b\" (") {
		t.Fatal("跳过序列后表仍应输出")
	}
	// 其他错误如实上报。
	stub.seqErr = errors.New("boom")
	var b strings.Builder
	if err := dumpPostgresDatabase(context.Background(), stub, nil, &b); err == nil || !strings.Contains(err.Error(), "枚举序列失败") {
		t.Fatalf("序列枚举失败应报错, got %v", err)
	}
}
