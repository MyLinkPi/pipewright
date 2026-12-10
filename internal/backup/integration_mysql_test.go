// integration_mysql_test.go:真实 MySQL 上的协议 dump → 回放回环(整库回放到空库 /
// 再回放到既有库 / 清库后回放 / 部分表 / 跨实例)。回归点:值类型保真(整数/定点/浮点/
// BIT/字符与二进制/时间日期含零日期/ENUM/SET/JSON)、自增续号与 0 值主键、生成列、外键
// 与 CHECK、视图依赖序与引用函数的视图、触发器(同事件多触发器次序)、例程、会话时区
// (TIMESTAMP 跨实例不漂移)、大批量与大行;另有两个专项:dump 中途的并发写入(一致性
// 快照)、源连接会话默认值与约定不符(字符集/sql_mode/时区规范化)。
//
// 仅在 PIPEWRIGHT_TEST_MYSQL_DSN 设置时运行(须有建库权限;测试自建自清临时库):
//
//	PIPEWRIGHT_TEST_MYSQL_DSN   源库与同实例回环目标
//	PIPEWRIGHT_TEST_MYSQL_DSN2  可选:另一实例,验证跨实例复制(时区不同才有意义)。设了它还会
//	                            跑实例级回环——把源实例的全部库(含 mysql 系统库)灌进该实例,
//	                            只可指向一次性实例
package backup

import (
	"bytes"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

// 结构对比时的两处规范化(见 showCreate):自增续号、列级 CHARACTER SET 子句。
var (
	autoIncRe       = regexp.MustCompile(` AUTO_INCREMENT=\d+`)
	charsetClauseRe = regexp.MustCompile(` CHARACTER SET \w+`)
)

// myOpen 打开测试连接(parseTime 与平台连接同口径:生产连接 ParseTime=true)。
func myOpen(t *testing.T, dsn, dbName string, multi, parseTime bool) *sql.DB {
	t.Helper()
	return myOpenCfg(t, dsn, func(cfg *mysql.Config) {
		cfg.DBName, cfg.MultiStatements, cfg.ParseTime, cfg.Loc = dbName, multi, parseTime, time.UTC
		if !parseTime {
			// 摘要连接:会话时区固定 UTC,且写进连接参数——每条池内连接建连即生效,
			// 不依赖「SET 恰好落在同一条连接上」。
			cfg.Params = map[string]string{"time_zone": "'+00:00'"}
		}
	})
}

// myOpenCfg 按自定义配置打开连接。
func myOpenCfg(t *testing.T, dsn string, mutate func(*mysql.Config)) *sql.DB {
	t.Helper()
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("解析 DSN: %v", err)
	}
	mutate(cfg)
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// rawValue 把摘要连接扫出的值规范化为文本(与 dump 侧格式化互不依赖)。
func rawValue(v any) string {
	switch val := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		return fmt.Sprintf("b%d:%s", len(val), string(val))
	default:
		return fmt.Sprintf("%T:%v", val, val)
	}
}

// tableDigest 报告表的规范化摘要:全列按文本取值、行排序后哈希(与行序、会话时区无关)。
func tableDigest(t *testing.T, db *sql.DB, schema, table string) string {
	t.Helper()
	rows, err := db.Query(
		`SELECT column_name FROM information_schema.columns WHERE table_schema = ? AND table_name = ? ORDER BY ordinal_position`, schema, table)
	if err != nil {
		t.Fatalf("列(%s.%s): %v", schema, table, err)
	}
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatalf("列(%s.%s): %v", schema, table, err)
		}
		cols = append(cols, quoteMySQLIdent(c))
	}
	_ = rows.Close()

	data, err := db.Query("SELECT " + strings.Join(cols, ",") + " FROM " + qualifiedRef(schema, table))
	if err != nil {
		t.Fatalf("读(%s.%s): %v", schema, table, err)
	}
	defer func() { _ = data.Close() }()
	var lines []string
	for data.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := data.Scan(ptrs...); err != nil {
			t.Fatalf("扫(%s.%s): %v", schema, table, err)
		}
		parts := make([]string, len(vals))
		for i, v := range vals {
			parts[i] = rawValue(v)
		}
		lines = append(lines, strings.Join(parts, "\x1f"))
	}
	if err := data.Err(); err != nil {
		t.Fatalf("读(%s.%s): %v", schema, table, err)
	}
	sort.Strings(lines)
	sum := sha1.Sum([]byte(strings.Join(lines, "\x1e")))
	return fmt.Sprintf("%s/%d", hex.EncodeToString(sum[:]), len(lines))
}

func TestMySQLDumpReplayRoundtrip(t *testing.T) {
	dsn, dsn2 := os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN"), os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN2")
	if dsn == "" {
		t.Skip("PIPEWRIGHT_TEST_MYSQL_DSN 未设置,跳过真实 MySQL 回环")
	}
	ctx := context.Background()
	const srcSchema, dstSchema, partSchema, xSchema = "pw_dump_src", "pw_dump_dst", "pw_dump_part", "pw_dump_x"
	admin := myOpen(t, dsn, "", true, false)
	exec := func(db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec: %v\n%s", query, err)
		}
	}
	for _, name := range []string{srcSchema, dstSchema, partSchema} {
		exec(admin, "DROP DATABASE IF EXISTS `"+name+"`")
	}
	exec(admin, "CREATE DATABASE `"+srcSchema+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci")
	exec(admin, "CREATE DATABASE `"+dstSchema+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci") // 回放目标按源库的库级属性建(库级属性随建库走,见 dbcopy)
	t.Cleanup(func() {
		for _, name := range []string{srcSchema, dstSchema, partSchema} {
			_, _ = admin.Exec("DROP DATABASE IF EXISTS `" + name + "`")
		}
	})
	srcRaw, dstRaw := myOpen(t, dsn, srcSchema, false, false), myOpen(t, dsn, dstSchema, false, false)
	src := myOpen(t, dsn, srcSchema, true, true)
	scalar := func(db *sql.DB, q string, args ...any) string {
		t.Helper()
		var v sql.NullString
		if err := db.QueryRow(q, args...).Scan(&v); err != nil {
			t.Fatalf("query: %v\n%s", err, q)
		}
		return v.String
	}

	// ── 源库造数 ─────────────────────────────────────────────────────────────
	blob := func(n int, seed int64) []byte {
		r := rand.New(rand.NewSource(seed))
		b := make([]byte, n)
		r.Read(b)
		for i := 0; i < n; i += 4096 {
			b[i] = 0 // 掺 NUL:首字节与中间都覆盖
		}
		return b
	}
	const pad = "0123456789abcdef"
	bigText := func(n int) string {
		var b strings.Builder
		for b.Len() < n {
			b.WriteString("it's \\ \"quoted\" 中文🚀\n\r\t")
			b.WriteString(pad)
		}
		out := []rune(b.String())
		return string(out[:n/16]) // 以 rune 截断,不切碎多字节字符
	}
	for _, q := range []string{
		"CREATE TABLE t_types (" +
			" id INT UNSIGNED AUTO_INCREMENT PRIMARY KEY," +
			" c_tinyint TINYINT, c_smallint SMALLINT, c_mediumint MEDIUMINT, c_int INT, c_bigint BIGINT," +
			" c_utinyint TINYINT UNSIGNED, c_usmallint SMALLINT UNSIGNED, c_ubigint BIGINT UNSIGNED," +
			" c_decimal DECIMAL(30,10), c_float FLOAT, c_double DOUBLE," +
			" c_bit1 BIT(1), c_bit8 BIT(8), c_bit16 BIT(16), c_bit32 BIT(32), c_bit64 BIT(64)," +
			" c_char CHAR(10), c_varchar VARCHAR(255), c_text TEXT, c_medium MEDIUMTEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin," +
			" c_binary BINARY(8), c_varbinary VARBINARY(100), c_blob BLOB, c_longblob LONGBLOB," +
			" c_date DATE, c_datetime DATETIME, c_dt6 DATETIME(6)," +
			" c_ts TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, c_ts6 TIMESTAMP(6) NULL," +
			" c_time TIME, c_time6 TIME(6), c_year YEAR," +
			" c_enum ENUM('small','medium','large'), c_set SET('a','b','c','d')," +
			" c_json JSON, c_bool BOOLEAN)",
		"CREATE TABLE t_ai (id INT AUTO_INCREMENT PRIMARY KEY, v VARCHAR(16))",
		"CREATE TABLE t_ai_child (id INT PRIMARY KEY, aid INT NOT NULL, CONSTRAINT fk_ai_child FOREIGN KEY (aid) REFERENCES t_ai (id))",
		"CREATE TABLE t_gen (id INT PRIMARY KEY, a INT, b INT, s INT GENERATED ALWAYS AS (a + b) STORED, v VARCHAR(64) GENERATED ALWAYS AS (CONCAT(a, '-', b)) VIRTUAL, KEY idx_s (s))",
		"CREATE TABLE t_parent (id INT PRIMARY KEY, code VARCHAR(32) NOT NULL, UNIQUE KEY uk_code (code), KEY idx_code (code))",
		"CREATE TABLE t_child (id INT AUTO_INCREMENT PRIMARY KEY, parent_id INT NOT NULL, amount DECIMAL(10,2) NOT NULL DEFAULT 0," +
			" CONSTRAINT fk_child_parent FOREIGN KEY (parent_id) REFERENCES t_parent (id) ON DELETE CASCADE, CONSTRAINT chk_amount CHECK (amount >= 0))",
		"CREATE TABLE t_defaults (id INT PRIMARY KEY AUTO_INCREMENT, created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP," +
			" updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP, note VARCHAR(100) NOT NULL DEFAULT 'none')",
		"CREATE TABLE t_charset (id INT PRIMARY KEY, gbk VARCHAR(50) CHARACTER SET gbk, latin VARCHAR(50) CHARACTER SET latin1," +
			" bin VARCHAR(50) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin, cmt VARCHAR(20) COMMENT '列注释') COMMENT='表注释' ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci",
		"CREATE TABLE t_part (id INT, region VARCHAR(10), v INT, PRIMARY KEY (id, region)) PARTITION BY HASH(id) PARTITIONS 2",
		"CREATE TABLE t_bulk (id INT PRIMARY KEY, pad VARCHAR(255))",
		"CREATE TABLE t_big (id INT PRIMARY KEY, txt LONGTEXT, data LONGBLOB)",
		"CREATE TABLE t_audit (id INT AUTO_INCREMENT PRIMARY KEY, note VARCHAR(200))",
		// 空间类型(内部格式 = 4 字节 SRID + WKB 的二进制;列类型不是 blob)。
		"CREATE TABLE t_geo (id INT PRIMARY KEY, g GEOMETRY NOT NULL, p POINT SRID 4326 NOT NULL, ls LINESTRING, pg POLYGON)",
	} {
		exec(src, q)
	}
	// 不可见列(MySQL 8.0.23+):SELECT * 不带它,取数必须显式列名才不会整列丢失。
	var major, minor, patch int
	if _, err := fmt.Sscanf(scalar(src, "SELECT VERSION()"), "%d.%d.%d", &major, &minor, &patch); err == nil &&
		(major > 8 || (major == 8 && (minor > 0 || patch >= 23))) {
		exec(src, "CREATE TABLE t_inv (id INT PRIMARY KEY, secret VARCHAR(20) INVISIBLE, visible VARCHAR(20))")
		exec(src, "INSERT INTO t_inv (id, secret, visible) VALUES (1, 'hidden', 'shown')")
	}
	const insertTypes = "INSERT INTO t_types (c_tinyint, c_smallint, c_mediumint, c_int, c_bigint, c_utinyint, c_usmallint, c_ubigint, c_decimal, c_float, c_double," +
		" c_bit1, c_bit8, c_bit16, c_bit32, c_bit64, c_char, c_varchar, c_text, c_medium, c_binary, c_varbinary, c_blob, c_longblob," +
		" c_date, c_datetime, c_dt6, c_ts, c_ts6, c_time, c_time6, c_year, c_enum, c_set, c_json, c_bool) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)"
	for _, s := range []struct {
		query string
		args  []any
	}{
		{insertTypes, []any{int8(-128), -32768, -8388608, -2147483648, int64(-9223372036854775808), 255, 65535, uint64(18446744073709551615),
			"-12345678901234.5678901234", 1.5, 0.1,
			[]byte{1}, []byte{0xAA}, []byte{0x00, 0xFF}, []byte{0, 0, 1, 2}, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFE},
			"abc", "héllo 中文🚀", "it's \\ \"quoted\"\nline2\r\n\x00end -- PWSTMT-ATOM-END", "CaseSensitive",
			[]byte("bin\x00\x01"), []byte{0x00}, []byte(blob(2048, 1)), blob(65536, 2),
			"2026-01-02", "2026-01-02 03:04:05", "2026-01-02 03:04:05.123456", "2038-01-18 15:14:07", "1999-12-31 23:59:59.000001",
			"-838:59:59", "838:59:58.999999", 2026, "medium", "a,c", `{"k": [1, 2, 3], "s": "x\"y"}`, true}},
		{insertTypes, []any{127, 32767, 8388607, 2147483647, int64(9223372036854775807), 0, 0, uint64(0),
			"999999999999999999.9999999999", -3.402823466e38, 1.7976931348623157e308,
			[]byte{0}, []byte{0}, []byte{0}, []byte{0}, []byte{0},
			"", "", "", "", []byte{0, 0, 0, 0, 0, 0, 0, 0}, []byte{}, []byte{}, []byte{},
			"1000-01-01", "9999-12-31 23:59:59", "1000-01-01 00:00:00.000001", "2000-02-29 12:00:00", "2038-01-19 03:14:07.999999",
			"00:00:00", "-00:00:00.000001", 1901, "large", "a,b,c,d", `[]`, false}},
		{"INSERT INTO t_types (c_enum, c_set) VALUES ('medium', '')", nil},
		{"INSERT INTO t_types (c_year) VALUES (2155)", nil},
		{"INSERT INTO t_types () VALUES ()", nil},
		{"INSERT INTO t_parent (id, code) VALUES (1,'alpha'), (2,'beta'), (3,'Gamma')", nil},
		{"INSERT INTO t_child (parent_id, amount) VALUES (1, 10.5), (2, 0), (3, 0)", nil},
		{"INSERT INTO t_defaults (note) VALUES ('default'), ('x')", nil},
		{"INSERT INTO t_charset VALUES (1, '中文', 'café', 'AbC', '备注'), (2, '', '', '', '')", nil},
		{"INSERT INTO t_part VALUES (1, 'eu', 10), (2, 'us', 20), (3, 'eu', 30)", nil},
		{"INSERT INTO t_audit (note) VALUES ('manual')", nil},
		{"INSERT INTO t_geo VALUES (1, ST_GeomFromText('POINT(1 2)', 0), ST_GeomFromText('POINT(30 10)', 4326), ST_GeomFromText('LINESTRING(0 0, 1 1, 2 2)', 0), ST_GeomFromText('POLYGON((0 0, 4 0, 4 4, 0 4, 0 0))', 0))", nil},
		{"INSERT INTO t_geo VALUES (2, ST_GeomFromText('POINT(39.9 116.4)', 4326), ST_GeomFromText('POINT(42.36 -71.06)', 4326), ST_GeomFromText('LINESTRING(3 0, 3 3, 3 5)', 4326), ST_GeomFromText('POLYGON((0 0, 4 0, 4 4, 0 4, 0 0),(1 1, 1 2, 2 2, 2 1, 1 1))', 4326))", nil},
	} {
		exec(src, s.query, s.args...)
	}
	// 大批量(多批次)与大行(单行超批次上限)。
	for i := 1; i <= 450; i++ {
		exec(src, "INSERT INTO t_bulk VALUES (?, ?)", i, fmt.Sprintf("row-%03d %s", i, pad))
	}
	for _, r := range []struct {
		id   int
		text string
		data []byte
	}{
		{1, bigText(2 << 20), blob(3<<20, 7)},
		{2, bigText(9 << 20), blob(12<<20, 8)},
	} {
		exec(src, "INSERT INTO t_big VALUES (?, ?, ?)", r.id, r.text, r.data)
	}

	// 视图:a_top 依赖字典序靠后的 z_base2;m_mid 依赖 a_top;v_func 引用函数。
	for _, q := range []string{
		"CREATE FUNCTION dbl(n INT) RETURNS INT DETERMINISTIC RETURN n * 2",
		"CREATE PROCEDURE p_total(IN factor INT, OUT total INT) BEGIN DECLARE acc INT DEFAULT 0; SELECT SUM(a) * factor INTO acc FROM t_gen; SET total = acc; END",
		"CREATE PROCEDURE p_msg(OUT msg VARCHAR(64)) BEGIN SET msg = 'semi;colon -- PWSTMT-ATOM-END'; IF 1 THEN SET msg = CONCAT(msg, '!'); END IF; END",
		"CREATE VIEW z_base2 AS SELECT id, a + b AS sum FROM t_gen",
		"CREATE VIEW a_top AS SELECT s.id, s.sum FROM z_base2 s",
		"CREATE VIEW m_mid AS SELECT a.id, p.code FROM a_top a JOIN t_parent p ON p.id = a.id",
		"CREATE DEFINER=CURRENT_USER VIEW v_def AS SELECT id, code FROM t_parent",
		"CREATE VIEW v_func AS SELECT id, dbl(a) AS d FROM t_gen",
		"CREATE VIEW v_types AS SELECT * FROM t_types",
		// 触发器:同事件两个触发器且创建序与字典序相反(次序须保真)、另一事件的触发器
		// 夹在中间(分组互不干扰)、BEGIN…END 体。
		"CREATE TRIGGER b_before BEFORE INSERT ON t_ai FOR EACH ROW SET NEW.v = NEW.v",
		"CREATE TRIGGER z_first AFTER INSERT ON t_ai FOR EACH ROW INSERT INTO t_audit (note) VALUES (CONCAT('first:', NEW.id))",
		"CREATE TRIGGER a_second AFTER INSERT ON t_ai FOR EACH ROW INSERT INTO t_audit (note) VALUES (CONCAT('second:', NEW.id))",
		"CREATE TRIGGER trg_parent_before_update BEFORE UPDATE ON t_parent FOR EACH ROW BEGIN IF NEW.code <> OLD.code THEN SET NEW.code = UPPER(NEW.code); END IF; END",
		// 例程/触发器体里以 `源库`.`表` 全限定引用本库:改名复制后须指向目标库,而不是继续
		// 读写源库。
		fmt.Sprintf("CREATE PROCEDURE p_self(OUT n INT) SELECT COUNT(*) INTO n FROM `%s`.`t_parent`", srcSchema),
		fmt.Sprintf("CREATE TRIGGER trg_self AFTER INSERT ON t_parent FOR EACH ROW INSERT INTO `%s`.`t_audit` (note) VALUES ('from trigger')", srcSchema),
	} {
		exec(src, q)
	}

	// 需放宽 sql_mode 的造数:自增列 0 值行、零日期/零月日(NO_ZERO_DATE/NO_ZERO_IN_DATE 关)。
	relaxed, err := src.Conn(ctx)
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	for _, q := range []string{
		"SET SESSION sql_mode = 'NO_AUTO_VALUE_ON_ZERO'",
		"INSERT INTO t_ai (id, v) VALUES (0, 'zero'), (1, 'one'), (2, 'two'), (3, 'three'), (4, 'four'), (5, 'five')",
		"INSERT INTO t_ai_child VALUES (1, 0), (2, 3)",
		"INSERT INTO t_gen VALUES (1, 2, 3, DEFAULT, DEFAULT), (2, -1, 1, DEFAULT, DEFAULT), (3, NULL, 5, DEFAULT, DEFAULT)",
		"INSERT INTO t_types (c_year, c_enum) VALUES (0, 'small')", // 零年份
		"SET SESSION sql_mode = ''",
		"CREATE TABLE t_zero (id INT PRIMARY KEY, d DATE NOT NULL DEFAULT '0000-00-00', dt DATETIME NOT NULL DEFAULT '0000-00-00 00:00:00', ts TIMESTAMP NULL)",
		"INSERT INTO t_zero VALUES (1, '0000-00-00', '0000-00-00 00:00:00', NULL), (2, '1990-00-00', '2024-05-00 12:30:00', '2024-05-00 12:30:00'), (3, '2024-02-30', '2024-02-30 00:00:00', NULL), (4, '0000-00-00', '0000-00-00 00:00:00', '2038-01-19 03:14:07')",
	} {
		if _, err := relaxed.ExecContext(ctx, q); err != nil {
			t.Fatalf("放宽造数: %v\n%s", err, q)
		}
	}
	_ = relaxed.Close()
	// 监控类客户端常查 I_S,这里也顺手读一下(真实环境常态);然后删行留洞:下一个自增号
	// 是 6 而最大已存值是 3——目标库续号须是 6,不能塌回 4。
	var cached int
	if err := srcRaw.QueryRow("SELECT AUTO_INCREMENT FROM information_schema.tables WHERE table_schema = ? AND table_name = 't_ai'", srcSchema).Scan(&cached); err != nil {
		t.Fatalf("读自增计数: %v", err)
	}
	exec(src, "DELETE FROM t_ai WHERE id IN (4, 5)")

	// ── 核对工具 ─────────────────────────────────────────────────────────────
	listTables := func(db *sql.DB, schema, typ string) string {
		return scalar(db, `SELECT GROUP_CONCAT(table_name ORDER BY table_name SEPARATOR ',') FROM information_schema.tables
			WHERE table_schema = ? AND table_type = ?`, schema, typ)
	}
	triggerLayout := func(db *sql.DB, schema string) string {
		rows, err := db.Query(`SELECT trigger_name, event_manipulation, event_object_table, action_timing, action_order
			FROM information_schema.triggers WHERE trigger_schema = ? ORDER BY event_object_table, action_timing, event_manipulation, action_order`, schema)
		if err != nil {
			t.Fatalf("触发器: %v", err)
		}
		var lines []string
		for rows.Next() {
			var name, event, table, timing, order string
			if err := rows.Scan(&name, &event, &table, &timing, &order); err != nil {
				t.Fatalf("触发器: %v", err)
			}
			lines = append(lines, strings.Join([]string{table, timing, event, order, name}, "|"))
		}
		_ = rows.Close()
		return strings.Join(lines, "\n")
	}
	routineNames := func(db *sql.DB, schema string) string {
		return scalar(db, `SELECT GROUP_CONCAT(CONCAT(routine_type, ':', routine_name) ORDER BY routine_name SEPARATOR ',')
			FROM information_schema.routines WHERE routine_schema = ?`, schema)
	}
	// showCreate 取表/视图的 SHOW CREATE 产物(视图是 4 列,按列位取第 2 列的 DDL)并做两处
	// 规范化:AUTO_INCREMENT=N(探针取号会让两库计数不同;续号另由 probeAuto 核对)与列级
	// CHARACTER SET(用 dump 文本建的列带 COLLATE 子句,数据字典会标成「显式字符集」,
	// SHOW CREATE 因而多打印一份 CHARACTER SET;mysqldump 产物回灌后同样如此,与列实际
	// 字符集无关)。
	showCreate := func(db *sql.DB, schema, obj string) string {
		t.Helper()
		rows, err := db.Query("SHOW CREATE TABLE " + qualifiedRef(schema, obj))
		if err != nil {
			t.Fatalf("show create %s: %v", obj, err)
		}
		cols, _ := rows.Columns()
		vals := make([]sql.RawBytes, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if !rows.Next() {
			t.Fatalf("show create %s: %v", obj, rows.Err())
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("show create %s: %v", obj, err)
		}
		_ = rows.Close()
		return charsetClauseRe.ReplaceAllString(autoIncRe.ReplaceAllString(string(vals[1]), ""), "")
	}
	// probeAuto 在目标库取一个号并清场,返回取到的号与同事件触发器的触发次序。
	probeAuto := func(db *sql.DB, schema string) (int, []string) {
		t.Helper()
		var auditBefore int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + qualifiedRef(schema, "t_audit")).Scan(&auditBefore); err != nil {
			t.Fatalf("审计行数: %v", err)
		}
		res, err := db.Exec("INSERT INTO " + qualifiedRef(schema, "t_ai") + " (v) VALUES ('probe')")
		if err != nil {
			t.Fatalf("取号: %v", err)
		}
		id, _ := res.LastInsertId()
		rows, err := db.Query("SELECT note FROM "+qualifiedRef(schema, "t_audit")+" ORDER BY id LIMIT 18446744073709551615 OFFSET ?", auditBefore)
		if err != nil {
			t.Fatalf("审计: %v", err)
		}
		var notes []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatalf("审计: %v", err)
			}
			notes = append(notes, n)
		}
		_ = rows.Close()
		exec(db, "DELETE FROM "+qualifiedRef(schema, "t_ai")+" WHERE v = 'probe'")
		exec(db, "DELETE FROM "+qualifiedRef(schema, "t_audit")+" WHERE id > ?", auditBefore)
		return int(id), notes
	}
	// check 比对目标库与源库:基表与视图数据摘要、触发器/例程清单。
	check := func(label string, dstRaw *sql.DB, dstSchema string, views bool) {
		t.Helper()
		for _, typ := range []string{"BASE TABLE", "VIEW"} {
			if typ == "VIEW" && !views {
				continue
			}
			for _, tb := range strings.Split(listTables(srcRaw, srcSchema, typ), ",") {
				want := tableDigest(t, srcRaw, srcSchema, tb)
				if got := tableDigest(t, dstRaw, dstSchema, tb); got != want {
					t.Errorf("%s: %s %s 数据摘要不符\n src=%s\n dst=%s", label, typ, tb, want, got)
				}
			}
		}
		if views {
			// 结构等价:每张表/视图的 SHOW CREATE 产物逐字一致(AUTO_INCREMENT=N 除外——
			// 探针取号会让两库计数不同)。
			for _, typ := range []string{"BASE TABLE", "VIEW"} {
				for _, obj := range strings.Split(listTables(srcRaw, srcSchema, typ), ",") {
					if got, want := showCreate(dstRaw, dstSchema, obj), showCreate(srcRaw, srcSchema, obj); got != want {
						t.Errorf("%s: %s %s 结构不符\n src:\n%s\n dst:\n%s", label, typ, obj, want, got)
					}
				}
			}
			if got, want := triggerLayout(dstRaw, dstSchema), triggerLayout(srcRaw, srcSchema); got != want {
				t.Errorf("%s: 触发器布局不符\n src:\n%s\ndst:\n%s", label, want, got)
			}
			if got, want := routineNames(dstRaw, dstSchema), routineNames(srcRaw, srcSchema); got != want {
				t.Errorf("%s: 例程清单 dst=%q src=%q", label, got, want)
			}
			if got, want := scalar(dstRaw, `SELECT COUNT(*) FROM information_schema.referential_constraints WHERE constraint_schema = ?`, dstSchema),
				scalar(srcRaw, `SELECT COUNT(*) FROM information_schema.referential_constraints WHERE constraint_schema = ?`, srcSchema); got != want {
				t.Errorf("%s: 外键数 dst=%s src=%s", label, got, want)
			}
		}
	}
	dump := func(opt DatabaseDumpOptions) string {
		t.Helper()
		var b strings.Builder
		if err := DumpMySQLDatabase(ctx, src, srcSchema, opt, &b); err != nil {
			t.Fatalf("dump: %v", err)
		}
		return b.String()
	}
	replay := func(label, dsnX, schema, dumpText string) {
		t.Helper()
		dst := myOpen(t, dsnX, schema, true, true)
		if err := ReplayChunkedSQL(dst, strings.NewReader(dumpText)); err != nil {
			t.Fatalf("%s: 回放失败: %v", label, err)
		}
		_ = dst.Close()
	}

	// ── 整库:回放到空库(复制路径)────────────────────────────────────────────
	whole := dump(DatabaseDumpOptions{ViewTargetSchema: dstSchema})
	if line := firstLineWith(whole, "DEFINER="); line != "" {
		t.Errorf("复制 dump 仍带 DEFINER:%s", line)
	}
	if strings.Contains(whole, "`"+srcSchema+"`.") {
		t.Errorf("改名复制 dump 仍含源库限定引用:%s", firstLineWith(whole, "`"+srcSchema+"`."))
	}
	replay("空库", dsn, dstSchema, whole)
	check("空库", dstRaw, dstSchema, true)
	if id, notes := probeAuto(dstRaw, dstSchema); id != 6 || strings.Join(notes, ",") != "first:6,second:6" {
		t.Errorf("空库: 取号 = %d, 触发器次序 = %v; want 6 [first:6 second:6]", id, notes)
	}
	// 例程/触发器体内的 `源库`.`表` 全限定自引用:改名复制后须读写目标库。给目标库
	// 单独加一行,p_self 数到 4(源库只有 3)即证明它读的是目标库;该行同时触发 trg_self。
	selfConn, err := dstRaw.Conn(ctx)
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	if _, err := selfConn.ExecContext(ctx, "INSERT INTO t_parent (id, code) VALUES (99, 'dst-only')"); err != nil {
		t.Fatalf("目标库插行: %v", err)
	}
	if _, err := selfConn.ExecContext(ctx, "CALL p_self(@n)"); err != nil {
		t.Fatalf("调用 p_self: %v(自引用未改指目标库?)", err)
	}
	var selfN int
	if err := selfConn.QueryRowContext(ctx, "SELECT @n").Scan(&selfN); err != nil {
		t.Fatalf("取 p_self 返回: %v", err)
	}
	_ = selfConn.Close()
	if selfN != 4 {
		t.Errorf("p_self 数到 %d 行, want 4(例程体的 `源库`.`表` 自引用未改指目标库)", selfN)
	}
	if got := scalar(dstRaw, "SELECT note FROM t_audit WHERE note = 'from trigger'"); got != "from trigger" {
		t.Errorf("触发器体的 `源库`.`表` 自引用未改指目标库:t_audit 里没有 'from trigger'")
	}
	if got := scalar(srcRaw, "SELECT COUNT(*) FROM t_audit WHERE note = 'from trigger'"); got != "0" {
		t.Errorf("触发器把行写进了源库:t_audit 多出 %s 行", got)
	}
	exec(dstRaw, "DELETE FROM t_parent WHERE id = 99")
	exec(dstRaw, "DELETE FROM t_audit WHERE note = 'from trigger'")
	// 例程可用:过程体内分号/标记文本回放后语义不变(用户变量是会话级,钉在同一连接上)。
	// t_gen 的 a 列为 2、-1、NULL → SUM = 1,乘 2 得 2。
	callConn, err := dstRaw.Conn(ctx)
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	if _, err := callConn.ExecContext(ctx, "CALL p_total(2, @t)"); err != nil {
		t.Fatalf("调用过程: %v", err)
	}
	if _, err := callConn.ExecContext(ctx, "CALL p_msg(@m)"); err != nil {
		t.Fatalf("调用过程: %v", err)
	}
	var total int
	var msg string
	if err := callConn.QueryRowContext(ctx, "SELECT @t, @m").Scan(&total, &msg); err != nil {
		t.Fatalf("取过程返回: %v", err)
	}
	_ = callConn.Close()
	if total != 2 || msg != "semi;colon -- PWSTMT-ATOM-END!" {
		t.Errorf("例程返回 total=%d msg=%q", total, msg)
	}
	// 生成列与 CHECK、触发器仍在生效。
	if _, err := dstRaw.Exec("UPDATE t_gen SET a = 10 WHERE id = 1"); err != nil {
		t.Fatalf("生成列表更新: %v", err)
	}
	if got := scalar(dstRaw, "SELECT CONCAT(s, '/', v) FROM t_gen WHERE id = 1"); got != "13/10-3" {
		t.Errorf("生成列派生值 = %q, want 13/10-3", got)
	}
	if _, err := dstRaw.Exec("INSERT INTO t_child (parent_id, amount) VALUES (1, -1)"); err == nil {
		t.Error("CHECK 约束丢失:负数金额插入成功")
	}
	exec(dstRaw, "UPDATE t_parent SET code = 'lower' WHERE id = 3")
	if got := scalar(dstRaw, "SELECT code FROM t_parent WHERE id = 3"); got != "LOWER" {
		t.Errorf("BEFORE UPDATE 触发器未生效: code = %q", got)
	}
	// 把上面的探针改动还原,后续阶段继续以源库为准核对。
	exec(dstRaw, "UPDATE t_gen SET a = 2 WHERE id = 1")
	exec(dstRaw, "UPDATE t_parent SET code = 'Gamma' WHERE id = 3")

	// ── 同一份 dump 再回放一次(恢复到既有库)──────────────────────────────────
	replay("既有库", dsn, dstSchema, whole)
	check("既有库", dstRaw, dstSchema, true)
	if id, notes := probeAuto(dstRaw, dstSchema); id != 6 || len(notes) != 2 {
		t.Errorf("既有库: 取号 = %d, 触发器 = %v; want 6 [两个]", id, notes)
	}

	// ── 清库(含目标库私建对象)后回放(同步路径)────────────────────────────────
	exec(dstRaw, "CREATE TABLE t_leftover (id INT)")
	exec(dstRaw, "CREATE VIEW v_leftover AS SELECT 1 AS x")
	exec(dstRaw, "CREATE TRIGGER trg_leftover AFTER INSERT ON t_leftover FOR EACH ROW SET @x = 1")
	exec(dstRaw, "CREATE PROCEDURE p_leftover() SELECT 1")
	clearConn := myOpen(t, dsn, dstSchema, true, true)
	if err := DropAllObjects(clearConn); err != nil {
		t.Fatalf("清库: %v", err)
	}
	if got := strings.Join([]string{listTables(dstRaw, dstSchema, "BASE TABLE"), listTables(dstRaw, dstSchema, "VIEW"),
		triggerLayout(dstRaw, dstSchema), routineNames(dstRaw, dstSchema)}, "|"); got != "|||" {
		t.Fatalf("清库后仍残留对象:%q", got)
	}
	replay("清库后", dsn, dstSchema, whole)
	check("清库后", dstRaw, dstSchema, true)
	if got := listTables(dstRaw, dstSchema, "VIEW"); strings.Contains(got, "leftover") {
		t.Errorf("清库后回放:残留视图仍在:%s", got)
	}

	// ── 部分表:仅所选基表,外键子句剔除,无视图/触发器/例程 ─────────────────────
	exec(admin, "DROP DATABASE IF EXISTS `"+partSchema+"`")
	exec(admin, "CREATE DATABASE `"+partSchema+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci")
	partRaw := myOpen(t, dsn, partSchema, false, false)
	replay("部分表", dsn, partSchema, dump(DatabaseDumpOptions{Tables: []string{"t_child", "t_zero", "t_gen", "t_types", "t_parent"}}))
	if got, want := listTables(partRaw, partSchema, "BASE TABLE"), "t_child,t_gen,t_parent,t_types,t_zero"; got != want {
		t.Errorf("部分表: 基表 = %q, want %q", got, want)
	}
	if got := strings.Join([]string{listTables(partRaw, partSchema, "VIEW"), triggerLayout(partRaw, partSchema), routineNames(partRaw, partSchema)}, "|"); got != "||" {
		t.Errorf("部分表: 不应携带视图/触发器/例程:%q", got)
	}
	for _, tb := range []string{"t_child", "t_gen", "t_types", "t_parent", "t_zero"} {
		if got, want := tableDigest(t, partRaw, partSchema, tb), tableDigest(t, srcRaw, srcSchema, tb); got != want {
			t.Errorf("部分表: %s 数据摘要不符\n src=%s\n dst=%s", tb, want, got)
		}
	}
	if got := scalar(partRaw, `SELECT COUNT(*) FROM information_schema.referential_constraints WHERE constraint_schema = ?`, partSchema); got != "0" {
		t.Errorf("部分表: 外键应全部剔除,现有 %s 条", got)
	}
	if _, err := partRaw.Exec("INSERT INTO t_child (parent_id) VALUES (999)"); err != nil {
		t.Errorf("部分表: 外键子句未剔除,%v", err)
	}
	// 零日期默认值随 DDL 保真(插入需放宽会话 sql_mode,与回放头部同口径)。
	zeroConn, err := partRaw.Conn(ctx)
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	if _, err := zeroConn.ExecContext(ctx, "SET SESSION sql_mode = ''"); err != nil {
		t.Fatalf("放宽 sql_mode: %v", err)
	}
	if _, err := zeroConn.ExecContext(ctx, "INSERT INTO t_zero VALUES (9, DEFAULT, DEFAULT, NULL)"); err != nil {
		t.Errorf("部分表: 零日期默认值未保真,%v", err)
	}
	_ = zeroConn.Close()

	// ── 回放中途失败:头部改过的会话设置须还原后再归还连接 ─────────────────────
	leak := myOpen(t, dsn, dstSchema, true, true)
	fresh := myOpenCfg(t, dsn, func(cfg *mysql.Config) { // 会话全用实例默认值的参照连接
		cfg.DBName, cfg.ParseTime = dstSchema, true
	})
	sessionState := func(db *sql.DB) string {
		var fk, uq int
		var tz, mode string
		if err := db.QueryRow("SELECT @@session.foreign_key_checks, @@session.unique_checks, @@session.time_zone, @@session.sql_mode").
			Scan(&fk, &uq, &tz, &mode); err != nil {
			t.Fatalf("读会话设置: %v", err)
		}
		return fmt.Sprintf("fk=%d uq=%d tz=%s sql_mode=%s", fk, uq, tz, mode)
	}
	// 头部 + 一句必败的语句(没走到尾部的还原语句)。
	badDump := strings.SplitN(whole, "\n\n", 2)[0] + "\n\nINSERT INTO `no_such_table` VALUES (1);\n"
	if err := ReplayChunkedSQL(leak, strings.NewReader(badDump)); err == nil {
		t.Fatal("坏 dump 应回放失败")
	}
	if got, want := sessionState(leak), sessionState(fresh); got != want {
		t.Errorf("回放失败后会话设置泄漏给了池内连接:\n got %s\nwant %s", got, want)
	}

	// ── 跨实例(另一实例的默认会话时区与源不同):TIMESTAMP 瞬时不漂移 ───────────
	if dsn2 != "" {
		admin2 := myOpen(t, dsn2, "", true, false)
		exec(admin2, "DROP DATABASE IF EXISTS `"+xSchema+"`")
		exec(admin2, "CREATE DATABASE `"+xSchema+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci")
		t.Cleanup(func() { _, _ = admin2.Exec("DROP DATABASE IF EXISTS `" + xSchema + "`") })
		xRaw := myOpen(t, dsn2, xSchema, false, false)
		replay("跨实例", dsn2, xSchema, dump(DatabaseDumpOptions{ViewTargetSchema: xSchema}))
		check("跨实例", xRaw, xSchema, true)
		if id, notes := probeAuto(xRaw, xSchema); id != 6 || len(notes) != 2 {
			t.Errorf("跨实例: 取号 = %d, 触发器 = %v; want 6 [两个]", id, notes)
		}
		// 目标实例上不存在源库:例程体的自引用若未改写,调用即报表不存在。
		selfConn, err := xRaw.Conn(ctx)
		if err != nil {
			t.Fatalf("pin: %v", err)
		}
		var selfN int
		if _, err := selfConn.ExecContext(ctx, "CALL p_self(@n)"); err != nil {
			t.Errorf("跨实例调用 p_self: %v", err)
		} else if err := selfConn.QueryRowContext(ctx, "SELECT @n").Scan(&selfN); err != nil || selfN != 3 {
			t.Errorf("跨实例 p_self 数到 %d, %v; want 3", selfN, err)
		}
		_ = selfConn.Close()
	}
}

// pauseBeforeWriter 首次写出含 marker 的数据块之前暂停 dump(关 reached 通知,等 resume),
// 供测试在 dump 中途制造并发写入。
type pauseBeforeWriter struct {
	w       io.Writer
	marker  string
	reached chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (p *pauseBeforeWriter) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte(p.marker)) {
		p.once.Do(func() {
			close(p.reached)
			<-p.resume
		})
	}
	return p.w.Write(b)
}

// TestMySQLDumpConsistentSnapshot:复制进行中源库被并发修改(父行与子行在同一事务里
// 一起删除),dump 须取同一时间点的快照——逐表各自取快照会拷出「子表有、父表无」的孤儿。
func TestMySQLDumpConsistentSnapshot(t *testing.T) {
	dsn := os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("PIPEWRIGHT_TEST_MYSQL_DSN 未设置,跳过真实 MySQL 回环")
	}
	ctx := context.Background()
	const srcSchema, dstSchema = "pw_snap_src", "pw_snap_dst"
	admin := myOpen(t, dsn, "", true, false)
	exec := func(db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	for _, name := range []string{srcSchema, dstSchema} {
		exec(admin, "DROP DATABASE IF EXISTS `"+name+"`")
		exec(admin, "CREATE DATABASE `"+name+"`")
	}
	t.Cleanup(func() {
		for _, name := range []string{srcSchema, dstSchema} {
			_, _ = admin.Exec("DROP DATABASE IF EXISTS `" + name + "`")
		}
	})
	src := myOpen(t, dsn, srcSchema, true, true)
	// 字典序 c 在 p 之前:dump 先读完子表 c,再轮到父表 p。
	exec(src, "CREATE TABLE p (id INT PRIMARY KEY) ENGINE=InnoDB")
	exec(src, "CREATE TABLE c (id INT PRIMARY KEY, pid INT NOT NULL, CONSTRAINT fk_c_p FOREIGN KEY (pid) REFERENCES p (id)) ENGINE=InnoDB")
	exec(src, "INSERT INTO p VALUES (1)")
	exec(src, "INSERT INTO c VALUES (100, 1)")

	var buf strings.Builder
	pauser := &pauseBeforeWriter{w: &buf, marker: "CREATE TABLE `p`", reached: make(chan struct{}), resume: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- DumpMySQLDatabase(ctx, src, srcSchema, DatabaseDumpOptions{}, pauser) }()
	select {
	case <-pauser.reached:
	case <-time.After(60 * time.Second):
		close(pauser.resume)
		t.Fatal("dump 未到达父表(标记未命中?)")
	}

	// 子表已 dump 完:此刻在另一事务里把父子行一起删掉(源库自身始终一致)。
	writer := myOpen(t, dsn, srcSchema, false, false)
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM c WHERE id = 100"); err != nil {
		t.Fatalf("并发删子行: %v", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM p WHERE id = 1"); err != nil {
		t.Fatalf("并发删父行: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	close(pauser.resume)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("dump: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("dump 未结束")
	}

	count := func(db *sql.DB, schema, table string) int {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM " + qualifiedRef(schema, table)).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	if cN, pN := count(src, srcSchema, "c"), count(src, srcSchema, "p"); cN != 0 || pN != 0 {
		t.Fatalf("并发删除未生效: 源库 c=%d p=%d", cN, pN)
	}
	dst := myOpen(t, dsn, dstSchema, true, true)
	if err := ReplayChunkedSQL(dst, strings.NewReader(buf.String())); err != nil {
		t.Fatalf("回放: %v", err)
	}
	cN, pN := count(dst, dstSchema, "c"), count(dst, dstSchema, "p")
	if (cN == 1) != (pN == 1) {
		t.Fatalf("dump 不是同一时间点的快照: 子表 %d 行、父表 %d 行(拷出了引用不存在父行的孤儿)", cN, pN)
	}
}

// TestMySQLDumpSessionNormalize:dump 用的源连接带着与约定不符的会话默认值(字符集
// latin1、sql_mode 含 ANSI_QUOTES、时区 -05:00),dump 会话仍自行规范化——SHOW CREATE
// 产物是反引号标识符、取值按 utf8mb4 回传、TIMESTAMP 按 UTC 取文本。
func TestMySQLDumpSessionNormalize(t *testing.T) {
	dsn := os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("PIPEWRIGHT_TEST_MYSQL_DSN 未设置,跳过真实 MySQL 回环")
	}
	ctx := context.Background()
	const srcSchema, dstSchema = "pw_sess_src", "pw_sess_dst"
	admin := myOpen(t, dsn, "", true, false)
	exec := func(db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	for _, name := range []string{srcSchema, dstSchema} {
		exec(admin, "DROP DATABASE IF EXISTS `"+name+"`")
		exec(admin, "CREATE DATABASE `"+name+"`")
	}
	t.Cleanup(func() {
		for _, name := range []string{srcSchema, dstSchema} {
			_, _ = admin.Exec("DROP DATABASE IF EXISTS `" + name + "`")
		}
	})
	// 造数走 utf8mb4 连接(经 latin1 连接发中文会以乱码入库)。
	seed := myOpen(t, dsn, srcSchema, true, true)
	exec(seed, "CREATE TABLE `t` (`id` INT PRIMARY KEY, `note` VARCHAR(100), `ts` TIMESTAMP NULL)")
	exec(seed, "CREATE VIEW `v` AS SELECT `id` FROM `t`")
	exec(seed, "INSERT INTO `t` VALUES (1, '中文🚀 ''quoted''', '2026-01-02 03:04:05')")

	dumpSrc := myOpenCfg(t, dsn, func(cfg *mysql.Config) {
		cfg.DBName, cfg.MultiStatements, cfg.ParseTime, cfg.Loc = srcSchema, true, true, time.UTC
		cfg.Collation = "latin1_swedish_ci"
		cfg.Params = map[string]string{"sql_mode": "'ANSI_QUOTES,STRICT_TRANS_TABLES'", "time_zone": "'-05:00'"}
	})
	// 佐证前提:这条连接上 SHOW CREATE 输出的是双引号标识符(否则本用例测不到东西)。
	var name, rawDDL string
	if err := dumpSrc.QueryRow("SHOW CREATE TABLE `t`").Scan(&name, &rawDDL); err != nil {
		t.Fatalf("show create: %v", err)
	}
	if !strings.Contains(rawDDL, `CREATE TABLE "t"`) {
		t.Fatalf("前提不成立: ANSI_QUOTES 会话下 SHOW CREATE 未输出双引号标识符: %q", rawDDL)
	}

	var buf strings.Builder
	if err := DumpMySQLDatabase(ctx, dumpSrc, srcSchema, DatabaseDumpOptions{}, &buf); err != nil {
		t.Fatalf("dump: %v", err)
	}
	dump := buf.String()
	if line := firstLineWith(dump, `CREATE TABLE "`); line != "" {
		t.Errorf("dump 产物仍是会话 sql_mode 的双引号标识符: %s", line)
	}
	if line := firstLineWith(dump, "DEFINER="); line != "" {
		t.Errorf("dump 产物仍带 DEFINER: %s", line)
	}
	dst := myOpen(t, dsn, dstSchema, true, true)
	if err := ReplayChunkedSQL(dst, strings.NewReader(dump)); err != nil {
		t.Fatalf("回放: %v", err)
	}
	srcRaw, dstRaw := myOpen(t, dsn, srcSchema, false, false), myOpen(t, dsn, dstSchema, false, false)
	for _, tb := range []string{"t", "v"} {
		if got, want := tableDigest(t, dstRaw, dstSchema, tb), tableDigest(t, srcRaw, srcSchema, tb); got != want {
			t.Errorf("%s 摘要不符(字符集/时区未规范化)\n src=%s\n dst=%s", tb, want, got)
		}
	}
	var note string
	if err := dstRaw.QueryRow("SELECT note FROM `t` WHERE id = 1").Scan(&note); err != nil {
		t.Fatalf("取 note: %v", err)
	}
	if note != "中文🚀 'quoted'" {
		t.Errorf("note 往返不符: %q", note)
	}
}

// failingWriter 模拟备份文件写不下去(dump 中途出错)。
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrShortWrite }

// TestMySQLDumpSessionRestore:dump 会话改过的会话级设置用完须还原。连接可能来自共享连接
// 池(平台备份走的就是平台自己的池):不还原则非严格的 sql_mode、UTC 时区、utf8mb4 泄漏给
// 池内下一位使用者——截断不再报错、TIMESTAMP 读写偏移。
func TestMySQLDumpSessionRestore(t *testing.T) {
	dsn := os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("PIPEWRIGHT_TEST_MYSQL_DSN 未设置,跳过 dump 会话还原回归")
	}
	ctx := context.Background()
	const schema = "pw_sess_restore"
	admin := myOpen(t, dsn, "", true, false)
	exec := func(db *sql.DB, query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	exec(admin, "DROP DATABASE IF EXISTS `"+schema+"`")
	exec(admin, "CREATE DATABASE `"+schema+"`")
	t.Cleanup(func() { exec(admin, "DROP DATABASE IF EXISTS `"+schema+"`") })
	exec(admin, "CREATE TABLE `"+schema+"`.`t` (id INT PRIMARY KEY, v VARCHAR(16))")

	// 池里自始至终只有一条连接:在它上面设置一组与 dump 约定明显不同的会话值。
	pool := myOpen(t, dsn, schema, false, true)
	onConn := func(query string) string {
		t.Helper()
		conn, err := pool.Conn(ctx)
		if err != nil {
			t.Fatalf("pin: %v", err)
		}
		defer conn.Close()
		if query == "STATE" {
			var state string
			if err := conn.QueryRowContext(ctx, "SELECT CONCAT_WS('|', @@session.sql_mode, @@session.time_zone, "+
				"@@session.character_set_client, @@session.character_set_connection, IFNULL(@@session.character_set_results, 'NULL'), "+
				"@@session.collation_connection, @@session.transaction_isolation, @@session.foreign_key_checks)").Scan(&state); err != nil {
				t.Fatalf("读会话设置: %v", err)
			}
			return state
		}
		if _, err := conn.ExecContext(ctx, query); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
		return ""
	}
	onConn("SET SESSION sql_mode = 'STRICT_TRANS_TABLES,ANSI_QUOTES', time_zone = '+05:00'")
	// 隔离级别用语句形式设置:多赋值 SET 里的枚举值只认连字符写法(READ-COMMITTED)。
	onConn("SET SESSION TRANSACTION ISOLATION LEVEL READ COMMITTED")
	onConn("SET NAMES latin1")
	before := onConn("STATE")
	for _, want := range []string{"ANSI_QUOTES", "+05:00", "latin1", "READ-COMMITTED"} {
		if !strings.Contains(before, want) {
			t.Fatalf("前置的会话设置未生效(%s 不在其中): %s", want, before)
		}
	}

	var buf strings.Builder
	if err := DumpMySQLDatabase(ctx, pool, schema, DatabaseDumpOptions{}, &buf); err != nil {
		t.Fatalf("dump: %v", err)
	}
	if after := onConn("STATE"); after != before {
		t.Errorf("dump 之后会话设置没有还原:\n got %s\nwant %s", after, before)
	}
	// dump 中途出错(写不下去)同样经 close() 归还连接:会话设置须原样。
	if err := DumpMySQLDatabase(ctx, pool, schema, DatabaseDumpOptions{}, failingWriter{}); err == nil {
		t.Fatal("写入失败时 dump 应报错")
	}
	if after := onConn("STATE"); after != before {
		t.Errorf("dump 出错后会话设置没有还原:\n got %s\nwant %s", after, before)
	}
}

// TestMySQLPlatformBackupRestores:平台自身在 MySQL 模式下的两份备份——定时备份
// (Service.dumpMySQL)与恢复前的安全备份(restore.safetyBackupMySQL)——都走同一个 dump 会话。
// 安全备份按 DSN 自开连接:不经 newMysqlDumper 的产物按 DSN 的会话默认值渲染——TIMESTAMP
// 是会话时区的文本而回放头部按 UTC 解释(时区非 UTC 时恢复回来整体偏移)、中文经 latin1
// 连接变成 '?'。这里在源库上就地破坏后按平台恢复口径回放两份产物,核对摘要回到破坏之前。
func TestMySQLPlatformBackupRestores(t *testing.T) {
	dsn := os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("PIPEWRIGHT_TEST_MYSQL_DSN 未设置,跳过平台备份回环")
	}
	ctx := context.Background()
	const schema = "pw_safety_src"
	admin := myOpen(t, dsn, "", true, false)
	exec := func(db *sql.DB, query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	exec(admin, "DROP DATABASE IF EXISTS `"+schema+"`")
	exec(admin, "CREATE DATABASE `"+schema+"`")
	t.Cleanup(func() { exec(admin, "DROP DATABASE IF EXISTS `"+schema+"`") })
	seed := myOpen(t, dsn, schema, true, true)
	for _, q := range []string{
		// 生成列与时间无关:依赖会话时区的生成列(date(ts) 等)按 UTC 重算,是另一条边界
		//(见 specs/db-copy-sync.md「已验证范围」下一条),不混进这里。
		"CREATE TABLE `t` (`id` INT PRIMARY KEY, `note` VARCHAR(100), `ts` TIMESTAMP NULL, `dbl` INT GENERATED ALWAYS AS (`id` * 2) STORED)",
		"CREATE TABLE `z_base` (`id` INT PRIMARY KEY, `v` INT)",
		"CREATE VIEW `z_v` AS SELECT `id`, `v` * 2 AS `dbl` FROM `z_base`",
		"CREATE VIEW `a_v` AS SELECT `id` FROM `z_v`",
		"INSERT INTO `t` (`id`, `note`, `ts`) VALUES (1, '中文🚀', '2026-01-02 03:04:05'), (2, NULL, NULL)",
		"INSERT INTO `z_base` VALUES (1, 21)",
	} {
		exec(seed, q)
	}

	// 安全备份用的 DSN 带一组与 dump 约定不符的会话默认值(非 UTC 时区、latin1)。
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("解析 DSN: %v", err)
	}
	cfg.DBName, cfg.Collation = schema, "latin1_swedish_ci"
	cfg.Params = map[string]string{"time_zone": "'-05:00'"}
	safetyDSN := cfg.FormatDSN()
	// 佐证前提:这条连接的会话默认值确实与约定不符(否则本用例测不到东西)。
	premise, err := sql.Open("mysql", safetyDSN)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	var tz, cs string
	if err := premise.QueryRow("SELECT @@session.time_zone, @@session.character_set_client").Scan(&tz, &cs); err != nil {
		t.Fatalf("读会话默认值: %v", err)
	}
	_ = premise.Close()
	if tz != "-05:00" || cs != "latin1" {
		t.Fatalf("前提不成立: 会话默认值 tz=%s charset=%s, want -05:00 / latin1", tz, cs)
	}

	digest := func() string {
		t.Helper()
		raw := myOpen(t, dsn, schema, false, false)
		var sum string
		for _, obj := range []string{"t", "z_base", "z_v", "a_v"} {
			sum += obj + "=" + tableDigest(t, raw, schema, obj) + "\n"
		}
		return sum
	}
	before := digest()

	// 两份产物:恢复前的安全备份(落盘的 SQL 文件)、定时备份(进归档的数据库快照)。
	safetyPath, err := safetyBackupMySQL(RestoreOptions{MySQLDSN: safetyDSN, DataDir: t.TempDir()}, "")
	if err != nil {
		t.Fatalf("安全备份: %v", err)
	}
	if _, err := os.Stat(safetyPath); err != nil {
		t.Fatalf("安全备份文件: %v", err)
	}
	platform := myOpen(t, dsn, schema, false, true) // 平台自己的连接池
	var scheduled strings.Builder
	if err := New(platform, Options{Driver: "mysql", Logf: t.Logf}).dumpMySQL(ctx, &scheduled); err != nil {
		t.Fatalf("定时备份 dump: %v", err)
	}
	scheduledPath := filepath.Join(t.TempDir(), "db.snapshot")
	if err := os.WriteFile(scheduledPath, []byte(scheduled.String()), 0o600); err != nil {
		t.Fatalf("写定时备份: %v", err)
	}

	for _, dump := range []struct{ label, path string }{
		{"安全备份", safetyPath},
		{"定时备份", scheduledPath},
	} {
		// 现库出问题(改值、删行、视图丢失),按平台恢复口径(清库后回放)恢复。
		for _, q := range []string{
			"UPDATE `t` SET `note` = 'broken', `ts` = '2020-06-06 06:06:06' WHERE `id` = 1",
			"DELETE FROM `z_base`",
			"DROP VIEW `a_v`",
		} {
			exec(seed, q)
		}
		if err := replayMySQLDump(safetyDSN, dump.path); err != nil {
			t.Fatalf("回放%s: %v", dump.label, err)
		}
		if after := digest(); after != before {
			t.Errorf("从%s恢复后与破坏之前不符(时区/字符集未规范化)\n want %s\n got %s", dump.label, before, after)
		}
	}
}

// TestMySQLDumpAllReplay:实例级备份路径回归——全库 dump(服务器级连接)→ 整份回放到另一
// 实例的服务器级连接(与 dbbackup.restoreMySQL 同口径)。该路径与数据库复制共用 dumper/
// 回放器,会话规范化、视图依赖序、例程前置、生成列、时间列文本直出须同样成立。回放会把
// 源实例的全部库(含 mysql 系统库)灌进目标实例,DSN2 只可指向一次性实例。
func TestMySQLDumpAllReplay(t *testing.T) {
	dsn, dsn2 := os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN"), os.Getenv("PIPEWRIGHT_TEST_MYSQL_DSN2")
	if dsn == "" || dsn2 == "" {
		t.Skip("PIPEWRIGHT_TEST_MYSQL_DSN / PIPEWRIGHT_TEST_MYSQL_DSN2 未设置,跳过实例级回环")
	}
	ctx := context.Background()
	const schema = "pw_all_src"
	admin, admin2 := myOpen(t, dsn, "", true, false), myOpen(t, dsn2, "", true, false)
	exec := func(db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	exec(admin, "DROP DATABASE IF EXISTS `"+schema+"`")
	exec(admin2, "DROP DATABASE IF EXISTS `"+schema+"`")
	exec(admin, "CREATE DATABASE `"+schema+"`")
	t.Cleanup(func() {
		exec(admin, "DROP DATABASE IF EXISTS `"+schema+"`")
		exec(admin2, "DROP DATABASE IF EXISTS `"+schema+"`")
	})
	ref := func(obj string) string { return qualifiedRef(schema, obj) }
	for _, q := range []string{
		"CREATE TABLE " + ref("a_event") + " (id INT AUTO_INCREMENT PRIMARY KEY, at TIMESTAMP NOT NULL, ts DATETIME(6), note VARCHAR(64), day DATE GENERATED ALWAYS AS (date(at)) STORED)",
		"CREATE TABLE " + ref("z_base") + " (id INT PRIMARY KEY, v INT)",
		"CREATE VIEW " + ref("a_dep") + " AS SELECT v FROM " + ref("z_base"),
		"CREATE FUNCTION " + ref("dbl") + " (n INT) RETURNS INT DETERMINISTIC RETURN n * 2",
		"CREATE VIEW " + ref("v_fn") + " AS SELECT id, " + ref("dbl") + "(v) AS d FROM " + ref("z_base"),
		// 视图套视图,字典序正好倒挂。未选库的会话里 SHOW CREATE VIEW 产物带库名前缀
		// (`库`.`视图`、`库`.`表`.`列`),依赖识别须认得这一形态。
		"CREATE VIEW " + ref("z_v") + " AS SELECT id, v * 2 AS dbl FROM " + ref("z_base"),
		"CREATE VIEW " + ref("m_v") + " AS SELECT id FROM " + ref("z_v") + " WHERE dbl > 0",
		"CREATE VIEW " + ref("a_v") + " AS SELECT id FROM " + ref("m_v"),
		"CREATE TRIGGER " + ref("trg") + " BEFORE INSERT ON " + ref("a_event") + " FOR EACH ROW SET NEW.note = CONCAT('evt:', COALESCE(NEW.note, ''))",
	} {
		exec(admin, q)
	}
	relaxed, err := admin.Conn(ctx)
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	execConn := func(query string) {
		t.Helper()
		if _, err := relaxed.ExecContext(ctx, query); err != nil {
			t.Fatalf("exec: %v\n%s", err, query)
		}
	}
	execConn("SET SESSION time_zone = '+00:00', sql_mode = 'NO_AUTO_VALUE_ON_ZERO'")
	execConn("INSERT INTO " + ref("a_event") + " (id, at, ts) VALUES (0, '2026-01-02 03:04:05', '2026-01-02 03:04:05.123456'), (1, '0000-00-00 00:00:00', NULL)")
	execConn("INSERT INTO " + ref("z_base") + " VALUES (1, 21), (2, -1)")
	_ = relaxed.Close()

	var buf strings.Builder
	if err := DumpMySQLAll(ctx, myOpen(t, dsn, "", true, true), &buf); err != nil {
		t.Fatalf("dump all: %v", err)
	}
	all := buf.String()
	if !strings.Contains(all, "CREATE DATABASE IF NOT EXISTS `"+schema+"`") || !strings.Contains(all, "USE `"+schema+"`;") {
		t.Fatalf("实例级 dump 缺建库/USE 段:\n%s", firstLineWith(all, schema))
	}
	if err := ReplayChunkedSQL(myOpen(t, dsn2, "", true, true), strings.NewReader(all)); err != nil {
		t.Fatalf("整份回放: %v", err)
	}
	srcRaw, dstRaw := myOpen(t, dsn, schema, false, false), myOpen(t, dsn2, schema, false, false)
	for _, obj := range []string{"a_event", "z_base", "a_dep", "v_fn", "z_v", "m_v", "a_v"} {
		if got, want := tableDigest(t, dstRaw, schema, obj), tableDigest(t, srcRaw, schema, obj); got != want {
			t.Errorf("实例级回环: %s 摘要不符\n src=%s\n dst=%s", obj, want, got)
		}
	}
	// 系统库同样整库回放:授权表内容须与源实例一致(回放把源实例的 mysql 库灌了过来)。
	mysqlSrc, mysqlDst := myOpen(t, dsn, "mysql", false, false), myOpen(t, dsn2, "mysql", false, false)
	for _, obj := range []string{"user", "db", "global_grants", "tables_priv"} {
		if got, want := tableDigest(t, mysqlDst, "mysql", obj), tableDigest(t, mysqlSrc, "mysql", obj); got != want {
			t.Errorf("实例级回环: mysql.%s 摘要不符\n src=%s\n dst=%s", obj, want, got)
		}
	}
	// 时刻(与两端服务器默认时区无关的 UNIX_TIMESTAMP)、生成列、触发器派生值逐一核对。
	pick := "SELECT CONCAT(UNIX_TIMESTAMP(at), '/', day, '/', note, '/', IFNULL(ts, 'NULL')) FROM " +
		qualifiedRef(schema, "a_event") + " WHERE id = 0"
	var got, want string
	if err := dstRaw.QueryRow(pick).Scan(&got); err != nil {
		t.Fatalf("取值(dst): %v", err)
	}
	if err := srcRaw.QueryRow(pick).Scan(&want); err != nil {
		t.Fatalf("取值(src): %v", err)
	}
	if got != want || !strings.HasPrefix(got, "1767323045/2026-01-02/evt:/2026-01-02 03:04:05.123456") {
		t.Errorf("实例级回环: 时刻/生成列/触发器/微秒不符\n src=%q\n dst=%q", want, got)
	}
}

// firstLineWith 返回 text 中第一条含 sub 的行(过长截断;无则空串)。
func firstLineWith(text, sub string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, sub) {
			if len(line) > 160 {
				return line[:160] + "…"
			}
			return line
		}
	}
	return ""
}
