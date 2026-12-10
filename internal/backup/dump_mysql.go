// dump_mysql.go:MySQL 纯 Go SQL dump(备份侧)与分块回放(恢复侧)。
// 不依赖 mysqldump 二进制(容器/瘦控制机不可假设其存在):
// information_schema 枚举 → SHOW CREATE / catalog 重建 DDL → 分批 INSERT。
// 回放侧开着 FOREIGN_KEY_CHECKS=0 吃任意建表顺序;连接须 multiStatements=true。
//
// 导出面(供 internal/dbbackup 做实例级备份;平台自身备份走 Service.dumpMySQL):
//   - DumpMySQLAll:服务器级连接上 dump 全部可 dump 库(含 CREATE DATABASE/USE 段)
//   - DumpMySQLDatabase:绑定库连接上 dump 单库(非限定引用,供 internal/dbcopy 改名复制)
//   - ReplayChunkedSQL:按 PWSTMT-ATOM 标记感知的分块回放(引擎无关,PG 子集 dump 同用)
package backup

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
)

// dumpMySQL 把平台库全量 dump 为 SQL 文本(DDL + 数据 + 触发器)。
func (s *Service) dumpMySQL(ctx context.Context, w io.Writer) error {
	return dumpPlatformDatabase(ctx, s.db, w)
}

// dumpPlatformDatabase 在绑定平台库的连接池上把该库整体 dump 进 w:定时备份与恢复前的
// 安全备份(restore.safetyBackupMySQL)共用——同一个 dump 会话(规范化 + 一致性快照),
// 两份产物才同构、回放口径才一致。会话设置在 close() 里还原,连接可以来自共享池。
func dumpPlatformDatabase(ctx context.Context, db *sql.DB, w io.Writer) error {
	d, err := newMysqlDumper(ctx, db, w)
	if err != nil {
		return err
	}
	defer d.close()
	schema, err := d.currentSchema(ctx)
	if err != nil {
		return err
	}
	return d.dumpWhole(ctx, schema)
}

// DumpMySQLAll 在服务器级连接(未选库)上 dump 全部可 dump 的库:每库一段
// CREATE DATABASE IF NOT EXISTS + USE,库内容与平台库同构。
// 跳过 information_schema/performance_schema/sys(不可 dump 的系统库);包含 mysql。
// 供 internal/dbbackup 做 MySQL 实例备份(连接由 dbadmin.ConnectBackup 提供)。
func DumpMySQLAll(ctx context.Context, db *sql.DB, w io.Writer) error {
	d, err := newMysqlDumper(ctx, db, w)
	if err != nil {
		return err
	}
	defer d.close()
	if err := d.writeHeader(); err != nil {
		return err
	}
	rows, err := d.db.QueryContext(ctx,
		`SELECT schema_name FROM information_schema.schemata WHERE schema_name NOT IN ('information_schema','performance_schema','sys') ORDER BY schema_name`)
	if err != nil {
		return fmt.Errorf("backup: list schemata: %w", err)
	}
	var schemas []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			_ = rows.Close()
			return err
		}
		schemas = append(schemas, s)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, s := range schemas {
		var name, ddl string
		if err := d.db.QueryRowContext(ctx, "SHOW CREATE DATABASE "+quoteMySQLIdent(s)).Scan(&name, &ddl); err != nil {
			return fmt.Errorf("backup: show create database %s: %w", s, err)
		}
		// SHOW CREATE 产物是 "CREATE DATABASE `x` ...";插入 IF NOT EXISTS 保回放幂等。
		ddl = strings.Replace(ddl, "CREATE DATABASE ", "CREATE DATABASE IF NOT EXISTS ", 1)
		if err := d.printf(atomStart+"\n%s;\nUSE %s;\n"+atomEnd+"\n\n", ddl, quoteMySQLIdent(s)); err != nil {
			return err
		}
		if err := d.dumpSchema(ctx, s); err != nil {
			return err
		}
	}
	return d.writeFooter()
}

// mysqlQuerier 是 dump 会话的查询面(*sql.DB 与钉住的 *sql.Conn 均满足)。
type mysqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// dumpSessionSQLMode 是 dump 会话与回放头部共用的 sql_mode(mysqldump 同款):去掉
// STRICT_*、NO_ZERO_DATE、ANSI_QUOTES、ONLY_FULL_GROUP_BY 等——源库在宽松模式下写入的
// 零日期/零月日、'0000-00-00' 默认值、非聚合列的视图才能原样回放;NO_AUTO_VALUE_ON_ZERO
// 让自增列的 0 值行按 0 写入而不是另取新号(0 值主键行及其外键引用才不散架)。
const dumpSessionSQLMode = "NO_AUTO_VALUE_ON_ZERO"

// newMysqlDumper 钉住一条连接作为整个 dump 的会话并固定会话设置——会话级设置只对
// 单条连接成立,经由 *sql.DB 池内换连接即失效:
//   - 字符集 utf8mb4:取值按 utf8mb4 回传(连接默认字符集若是 latin1 等,库里更宽的
//     字符在回传时就被替换成 '?');
//   - time_zone = UTC:TIMESTAMP 取值文本与服务器/会话默认时区无关(回放头部同样置
//     UTC,跨时区实例之间复制/恢复时刻不漂移;与 mysqldump --tz-utc 同语义);
//   - sql_mode 规范化:SHOW CREATE 按会话 sql_mode 渲染标识符(ANSI_QUOTES 下输出
//     CREATE TABLE "x" 这样的双引号标识符),须与回放会话取同一套才互认;
//   - 一致性快照(InnoDB):全部表读同一时间点,并发写入下不会拷出互相矛盾的父子数据
//     (与 mysqldump --single-transaction 同语义;dump 期间的源库 DDL 会等到 dump 结束)。
//
// 连接可能来自平台自己的共享连接池(平台备份走 Service.dumpMySQL):改过的会话设置在
// close() 里还原后才归还,否则非严格的 sql_mode、UTC 时区、utf8mb4 会泄漏给池内下一位
// 使用者(截断不再报错、TIMESTAMP 读写偏移)。
func newMysqlDumper(ctx context.Context, db *sql.DB, w io.Writer) (*mysqlDumper, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("backup: pin dump connection: %w", err)
	}
	d := &mysqlDumper{db: conn, conn: conn, w: w}
	// 先存原值:此后任何一步失败都经 close() 还原后再归还连接。
	if _, err := conn.ExecContext(ctx, dumpSessionSaveSQL); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("backup: save dump session defaults: %w", err)
	}
	for _, q := range []string{
		"SET NAMES utf8mb4",
		"SET SESSION time_zone = '+00:00'",
		"SET SESSION sql_mode = '" + dumpSessionSQLMode + "'",
		// 不带 SESSION:只作用于下面这一笔快照事务,不改会话默认的隔离级别。
		"SET TRANSACTION ISOLATION LEVEL REPEATABLE READ",
		"START TRANSACTION WITH CONSISTENT SNAPSHOT",
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			d.close()
			return nil, fmt.Errorf("backup: prepare dump session: %w", err)
		}
	}
	return d, nil
}

// dumpSessionSaveSQL / dumpSessionRestoreSQL 存取 dump 会话改动之前的会话级设置。原值
// 存进用户变量而不是读回 Go 再拼进 SQL:服务端给的值原样回去,不经手。
const dumpSessionSaveSQL = "SET @PW_OLD_SQL_MODE = @@session.sql_mode, @PW_OLD_TIME_ZONE = @@session.time_zone, " +
	"@PW_OLD_CS_CLIENT = @@session.character_set_client, @PW_OLD_CS_CONNECTION = @@session.character_set_connection, " +
	"@PW_OLD_CS_RESULTS = @@session.character_set_results, @PW_OLD_COLLATION = @@session.collation_connection"

const dumpSessionRestoreSQL = "SET SESSION sql_mode = @PW_OLD_SQL_MODE, time_zone = @PW_OLD_TIME_ZONE, " +
	"character_set_client = @PW_OLD_CS_CLIENT, character_set_connection = @PW_OLD_CS_CONNECTION, " +
	"character_set_results = @PW_OLD_CS_RESULTS, collation_connection = @PW_OLD_COLLATION"

const dumpSessionClearSQL = "SET @PW_OLD_SQL_MODE = NULL, @PW_OLD_TIME_ZONE = NULL, @PW_OLD_CS_CLIENT = NULL, " +
	"@PW_OLD_CS_CONNECTION = NULL, @PW_OLD_CS_RESULTS = NULL, @PW_OLD_COLLATION = NULL"

// close 结束 dump 会话:回滚只读的快照事务(无副作用)、还原改过的会话设置,再归还连接。
// 用 Background:dump 因 ctx 取消而中止时同样要把连接收拾干净。
func (d *mysqlDumper) close() {
	_, _ = d.conn.ExecContext(context.Background(), "ROLLBACK")
	_, _ = d.conn.ExecContext(context.Background(), dumpSessionRestoreSQL)
	_, _ = d.conn.ExecContext(context.Background(), dumpSessionClearSQL)
	_ = d.conn.Close()
}

type mysqlDumper struct {
	db   mysqlQuerier
	conn *sql.Conn
	w    io.Writer
	// bound = dump 连接已绑定目标库:对象引用输出非限定名(回放连接同样绑定
	// 目标库,天然支持改名复制);false = 服务器级连接,输出 `库`.`对象` 限定名。
	bound bool
	// viewTargetSchema 非空时把视图体中 `源库`. 限定引用改写为该库名(改名复制)。
	viewTargetSchema string
	// stripFKs = 部分表复制:剔除建表 DDL 中的外键子句(引用表可能未选)。
	stripFKs bool
}

// ref 输出对象引用:bound 模式用非限定名,否则 `schema`.`obj` 限定名。
func (d *mysqlDumper) ref(schema, obj string) string {
	if d.bound {
		return quoteMySQLIdent(obj)
	}
	return qualifiedRef(schema, obj)
}

// DatabaseDumpOptions 控制单库复制 dump 的范围与视图改写。
type DatabaseDumpOptions struct {
	// Tables 非空 = 仅复制这些基表(跳过视图/触发器/例程,并剔除建表 DDL 的外键子句)。
	Tables []string
	// ViewTargetSchema 非空时把视图体中 `源库`. 限定引用改写为该库名(改名复制场景)。
	ViewTargetSchema string
}

// DumpMySQLDatabase 在已绑定 schema 的连接上 dump 单库:非限定引用、无 CREATE
// DATABASE/USE 段,回放到另一绑定连接即完成(改名)复制。整库 = 基表+视图+触发器+
// 例程;部分表 = 仅所选基表。供 internal/dbcopy 复用。
func DumpMySQLDatabase(ctx context.Context, db *sql.DB, schema string, opt DatabaseDumpOptions, w io.Writer) error {
	d, err := newMysqlDumper(ctx, db, w)
	if err != nil {
		return err
	}
	defer d.close()
	d.bound, d.viewTargetSchema, d.stripFKs = true, opt.ViewTargetSchema, len(opt.Tables) > 0
	if err := d.writeHeader(); err != nil {
		return err
	}
	if len(opt.Tables) == 0 {
		if err := d.dumpSchema(ctx, schema); err != nil {
			return err
		}
	} else {
		tables, _, err := d.listTables(ctx, schema)
		if err != nil {
			return err
		}
		existing := make(map[string]bool, len(tables))
		for _, t := range tables {
			existing[t] = true
		}
		sorted := append([]string(nil), opt.Tables...)
		sort.Strings(sorted)
		for _, t := range sorted {
			if !existing[t] {
				return fmt.Errorf("backup: 表 %s.%s 不存在(或非基表)", schema, t)
			}
			if err := d.dumpTable(ctx, schema, t); err != nil {
				return err
			}
		}
	}
	return d.writeFooter()
}

// stripMySQLForeignKeys 剔除 SHOW CREATE TABLE 产物中的外键子句(部分表复制时
// 引用表可能未选)。服务端生成格式每条 CONSTRAINT 独占一行;删除后须去掉末条
// 定义行残留的尾逗号。纯函数,单测覆盖。
func stripMySQLForeignKeys(ddl string) string {
	lines := strings.Split(ddl, "\n")
	kept := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "CONSTRAINT ") && strings.Contains(t, "FOREIGN KEY") {
			continue
		}
		kept = append(kept, ln)
	}
	// 从尾部找闭合括号前的最后一条定义行,去掉残留尾逗号。
	for i := len(kept) - 1; i >= 0; i-- {
		t := strings.TrimSpace(kept[i])
		if strings.HasPrefix(t, ")") {
			continue
		}
		kept[i] = strings.TrimSuffix(strings.TrimRight(kept[i], " \t"), ",")
		break
	}
	return strings.Join(kept, "\n")
}

// rewriteViewSchema 把视图体中 `源库`. 限定引用改写为目标库名(best-effort:
// 字符串字面量恰好含同形文本时也会被替换,概率极低,spec 注明边界)。
func rewriteViewSchema(ddl, sourceSchema, targetSchema string) string {
	if sourceSchema == "" || targetSchema == "" || sourceSchema == targetSchema {
		return ddl
	}
	return strings.ReplaceAll(ddl, quoteMySQLIdent(sourceSchema)+".", quoteMySQLIdent(targetSchema)+".")
}

// mysqlDefinerRe 匹配 SHOW CREATE 产物里的 DEFINER=`用户`@`主机` 子句。
var mysqlDefinerRe = regexp.MustCompile("DEFINER\\s*=\\s*`[^`]*`\\s*@\\s*`[^`]*`\\s*")

// stripMySQLDefiner 去除视图/例程 DDL 的 DEFINER 子句(仅复制模式):跨实例复制时
// 目标服务器上未必存在该账号,带 DEFINER 回放会报 1449;去掉后属主即回放账号
// (触发器本就按 information_schema 重建、不带 DEFINER,口径一致)。备份路径不动。
// 只替换首个匹配:SHOW CREATE 产物的 DEFINER 子句必在语句头(CREATE / ALGORITHM 之后),
// 例程体内恰好同形的字符串字面量不受影响。
func stripMySQLDefiner(ddl string) string {
	loc := mysqlDefinerRe.FindStringIndex(ddl)
	if loc == nil {
		return ddl
	}
	return ddl[:loc[0]] + ddl[loc[1]:]
}

func (d *mysqlDumper) printf(format string, args ...any) error {
	_, err := fmt.Fprintf(d.w, format, args...)
	return err
}

// currentSchema 取连接当前库名(平台备份的连接带 DBName)。
func (d *mysqlDumper) currentSchema(ctx context.Context) (string, error) {
	var schema sql.NullString
	if err := d.db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&schema); err != nil || !schema.Valid {
		return "", fmt.Errorf("backup: connection has no current database: %v", err)
	}
	return schema.String, nil
}

// dumpWhole 平台自身备份:单库全量(表/视图/触发器/例程)。
func (d *mysqlDumper) dumpWhole(ctx context.Context, schema string) error {
	if err := d.writeHeader(); err != nil {
		return err
	}
	if err := d.dumpSchema(ctx, schema); err != nil {
		return err
	}
	return d.writeFooter()
}

// writeHeader 输出回放会话设置(mysqldump 同款;原值存进用户变量,writeFooter 还原):
// 外键/唯一性检查关闭(任意建表序回放)、时区 UTC、sql_mode 规范化(见 dumpSessionSQLMode)。
// 都是会话级设置——回放须经 ReplayChunkedSQL 在钉住的连接上执行才全程有效。
func (d *mysqlDumper) writeHeader() error {
	_, err := fmt.Fprint(d.w, "SET NAMES utf8mb4;\n"+
		"SET @OLD_UNIQUE_CHECKS = @@UNIQUE_CHECKS, UNIQUE_CHECKS = 0;\n"+
		"SET @OLD_FOREIGN_KEY_CHECKS = @@FOREIGN_KEY_CHECKS, FOREIGN_KEY_CHECKS = 0;\n"+
		"SET @OLD_TIME_ZONE = @@TIME_ZONE, TIME_ZONE = '+00:00';\n"+
		"SET @OLD_SQL_MODE = @@SQL_MODE, SQL_MODE = '"+dumpSessionSQLMode+"';\n\n")
	return err
}

func (d *mysqlDumper) writeFooter() error {
	_, err := fmt.Fprint(d.w, "\nSET TIME_ZONE = @OLD_TIME_ZONE;\n"+
		"SET SQL_MODE = @OLD_SQL_MODE;\n"+
		"SET FOREIGN_KEY_CHECKS = @OLD_FOREIGN_KEY_CHECKS;\n"+
		"SET UNIQUE_CHECKS = @OLD_UNIQUE_CHECKS;\n")
	return err
}

// dumpSchema 输出单个库,次序与 mysqldump 一致:基表(名字序,含数据)→ 例程 → 视图 →
// 触发器。视图可能引用存储函数(建视图时即校验函数存在,1305),故例程在前;视图内部
// 按依赖序(见 dumpViews);触发器最后。
func (d *mysqlDumper) dumpSchema(ctx context.Context, schema string) error {
	tables, views, err := d.listTables(ctx, schema)
	if err != nil {
		return err
	}
	// 基表按名字序建(外键约束关闭,顺序无碍)。
	sorted := append([]string(nil), tables...)
	sort.Strings(sorted)
	for _, t := range sorted {
		if err := d.dumpTable(ctx, schema, t); err != nil {
			return err
		}
	}
	if err := d.dumpRoutines(ctx, schema); err != nil {
		return err
	}
	if err := d.dumpViews(ctx, schema, views); err != nil {
		return err
	}
	return d.dumpTriggers(ctx, schema)
}

// listTables 返回指定库的基表与视图。
func (d *mysqlDumper) listTables(ctx context.Context, schema string) (tables, views []string, err error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT table_name, table_type FROM information_schema.tables WHERE table_schema = ?`, schema)
	if err != nil {
		return nil, nil, fmt.Errorf("backup: list tables: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return nil, nil, err
		}
		if typ == "VIEW" {
			views = append(views, name)
		} else if !mysqlProtectedTables[name] || schema != "mysql" {
			tables = append(tables, name)
		}
	}
	return tables, views, rows.Err()
}

// mysqlProtectedTables 是 mysql 库里服务器自管的持久化统计表:MySQL 8.0 对它们的
// DDL/DML 一律报 3554「Access to system table … is rejected」。dump 自带 DROP TABLE,
// 不剔除则实例恢复走到 mysql 库就中途失败,排在它之后的目标库全部恢复不到;统计
// 由 InnoDB 自行重算,备份/复制都不需要这两张表。
var mysqlProtectedTables = map[string]bool{
	"innodb_index_stats": true,
	"innodb_table_stats": true,
}

// quoteMySQLIdent 反引号引用标识符(内部反引号双写)。
func quoteMySQLIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// atomStart/atomEnd 是回放器的语句原子边界标记:两条标记之间的内容属于同一条
// 服务端生成 DDL(触发器/过程体内含分号,不能按行尾分号切分语句)。
// ReplayChunkedSQL 按此标记切分;PG 子集 dump(internal/dbbackup)沿用同一约定。
const (
	atomStart = "-- PWSTMT-ATOM-START"
	atomEnd   = "-- PWSTMT-ATOM-END"
)

// qualifiedRef 输出 `schema`.`obj` 限定名(SHOW CREATE / SELECT 均可跨库使用)。
func qualifiedRef(schema, obj string) string {
	return quoteMySQLIdent(schema) + "." + quoteMySQLIdent(obj)
}

// InsertBatchMaxBytes 是单条多行 INSERT 的目标上限:除 200 行外再按字节兜底,
// 保证每条语句远低于 MySQL max_allowed_packet / 驱动 maxAllowedPacket,回放器
// 因而无需在语句中间切块(切开的 INSERT 是非法 SQL,会报 1064)。
const InsertBatchMaxBytes = 8 << 20

// dumpTable 输出单表:DROP + CREATE + 数据 INSERT。DDL 用 PWSTMT-ATOM 标记包裹
// (回放器据此切分语句块:服务端生成的 DDL 内部可能含分号,不能按行尾分号切)。
func (d *mysqlDumper) dumpTable(ctx context.Context, schema, table string) error {
	ref := d.ref(schema, table)
	ddl, err := d.showCreateDDL(ctx, "SHOW CREATE TABLE "+ref, "Create Table")
	if err != nil {
		return fmt.Errorf("backup: show create %s: %w", table, err)
	}
	if d.stripFKs {
		ddl = stripMySQLForeignKeys(ddl)
	}
	if err := d.printf(atomStart+"\nDROP TABLE IF EXISTS %s;\n%s;\n"+atomEnd+"\n\n", ref, ddl); err != nil {
		return err
	}

	cols, err := d.tableColumns(ctx, schema, table)
	if err != nil {
		return err
	}
	// 生成列由表达式派生,INSERT 不得显式赋值(3105):列清单与取值一并跳过。
	insertable := make([]mysqlColumn, 0, len(cols))
	for _, c := range cols {
		if !c.generated {
			insertable = append(insertable, c)
		}
	}
	if len(insertable) == 0 {
		return nil
	}
	colRefs := make([]string, len(insertable))
	selRefs := make([]string, len(insertable))
	for i, c := range insertable {
		colRefs[i] = quoteMySQLIdent(c.name)
		selRefs[i] = colRefs[i]
		if c.temporal {
			// 时间日期列取服务端文本直出:连接带 ParseTime=true,零日期('0000-00-00')、
			// 零月日('2024-05-00')这类宽松模式下写入的值经驱动变成 time.Time 会被
			// 归一化(零日期成 0001-01-01、零月日被进位成别的日期),文本才保真。
			selRefs[i] = "CAST(" + colRefs[i] + " AS CHAR)"
		}
	}
	colList := strings.Join(colRefs, ",")

	rows, err := d.db.QueryContext(ctx, "SELECT "+strings.Join(selRefs, ",")+" FROM "+ref)
	if err != nil {
		return fmt.Errorf("backup: select %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	values := make([]any, len(insertable))
	ptrs := make([]any, len(insertable))
	for i := range values {
		ptrs[i] = &values[i]
	}
	var batch []string
	batchBytes := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := d.printf("INSERT INTO %s (%s) VALUES\n%s;\n", ref, colList, strings.Join(batch, ",\n")); err != nil {
			return err
		}
		batch = batch[:0]
		batchBytes = 0
		return nil
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return fmt.Errorf("backup: scan %s: %w", table, err)
		}
		parts := make([]string, len(insertable))
		for i := range values {
			parts[i] = formatMySQLValue(values[i], insertable[i].binary)
		}
		row := "(" + strings.Join(parts, ",") + ")"
		batch = append(batch, row)
		batchBytes += len(row)
		if len(batch) >= 200 || batchBytes >= InsertBatchMaxBytes {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := flush(); err != nil {
		return err
	}
	return d.printf("\n")
}

// mysqlColumn 是取数所需的列元数据。
type mysqlColumn struct {
	name      string
	binary    bool // 二进制列:值走 X'..' 十六进制字面量
	temporal  bool // DATE/DATETIME/TIMESTAMP/TIME/YEAR:取值转服务端文本
	generated bool // 生成列(VIRTUAL/STORED):INSERT 不得显式赋值
}

// tableColumns 返回列元数据(按序位)。
func (d *mysqlDumper) tableColumns(ctx context.Context, schema, table string) ([]mysqlColumn, error) {
	rows, err := d.db.QueryContext(ctx,
		`SELECT column_name, data_type, IFNULL(extra, '') FROM information_schema.columns WHERE table_schema = ? AND table_name = ? ORDER BY ordinal_position`, schema, table)
	if err != nil {
		return nil, fmt.Errorf("backup: columns %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	var cols []mysqlColumn
	for rows.Next() {
		var c mysqlColumn
		var dataType, extra string
		if err := rows.Scan(&c.name, &dataType, &extra); err != nil {
			return nil, err
		}
		switch dataType {
		case "binary", "varbinary", "blob", "tinyblob", "mediumblob", "longblob":
			c.binary = true
		case "date", "datetime", "timestamp", "time", "year":
			c.temporal = true
		}
		// 生成列的 EXTRA:MySQL 为 VIRTUAL GENERATED / STORED GENERATED,MariaDB 为
		// VIRTUAL(旧版 PERSISTENT)/ STORED GENERATED。只认这几个精确值——DEFAULT_GENERATED
		// 表示默认值是表达式(CURRENT_TIMESTAMP 等),列本身照常可写。
		switch extra {
		case "VIRTUAL GENERATED", "STORED GENERATED", "VIRTUAL", "PERSISTENT":
			c.generated = true
		}
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

// showCreateDDL 执行 SHOW CREATE 语句并按列名取出 DDL 列。SHOW CREATE 的列集随对象
// 与版本漂移(视图是 View / Create View / character_set_client / collation_connection
// 四列),按列位或按「恰好两列」扫描在真实服务器上直接报列数不符。
func (d *mysqlDumper) showCreateDDL(ctx context.Context, cmd, ddlCol string) (string, error) {
	res, err := d.db.QueryContext(ctx, cmd)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Close() }()
	cols, cerr := res.Columns()
	if cerr != nil {
		return "", cerr
	}
	idx := -1
	for i, c := range cols {
		if c == ddlCol {
			idx = i
			break
		}
	}
	if idx < 0 {
		return "", fmt.Errorf("%q column missing", ddlCol)
	}
	vals := make([]sql.RawBytes, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if !res.Next() {
		return "", res.Err()
	}
	if err := res.Scan(ptrs...); err != nil {
		return "", err
	}
	if vals[idx] == nil {
		return "", nil
	}
	return string(vals[idx]), nil
}

// dumpViews 按依赖序输出视图(被引用的视图先建):每个视图 DROP VIEW + CREATE(SHOW
// CREATE TABLE 对视图同样适用)。
func (d *mysqlDumper) dumpViews(ctx context.Context, schema string, views []string) error {
	ddls := make(map[string]string, len(views))
	for _, v := range views {
		ddl, err := d.showCreateDDL(ctx, "SHOW CREATE TABLE "+d.ref(schema, v), "Create View")
		if err != nil {
			return fmt.Errorf("backup: show create view %s: %w", v, err)
		}
		ddls[v] = ddl
	}
	for _, v := range orderMySQLViews(views, ddls) {
		ddl := ddls[v]
		if d.bound {
			ddl = stripMySQLDefiner(rewriteViewSchema(ddl, schema, d.viewTargetSchema))
		}
		if err := d.printf(atomStart+"\nDROP VIEW IF EXISTS %s;\n%s;\n"+atomEnd+"\n\n", d.ref(schema, v), ddl); err != nil {
			return err
		}
	}
	return nil
}

// mysqlViewRefs 列出 SHOW CREATE VIEW 产物里反引号包起来的对象名(表/视图及其别名)。
// MySQL 把标识符规范成反引号形式:`表或别名`.`列` 的后半段是列名,不是对象引用——不排除
// 的话,列名恰好是另一个视图名时会被当成依赖(保守的误判:至多多排一次序)。隐式别名、
// 字符串字面量里的反引号同样分不清;与字面量凑成环时退回字典序,由服务器报错。
//
// 产物是否带库名前缀取决于会话:连接选了视图所在库(平台备份/复制)时同库引用不带库名;
// 服务器级连接未选库(实例级 dump)时全部带库名——此时 `库`.`表或视图` 的后半段是对象,
// `库`.`表或别名`.`列` 的末段才是列名。
func mysqlViewRefs(ddl string) map[string]bool {
	refs := map[string]bool{}
	// 视图自己的名字在头部的 VIEW 与 AS 之间:带库名前缀时取出该库名,否则是空串。
	schema := ""
	if i := strings.Index(ddl, "VIEW `"); i >= 0 {
		base := i + len("VIEW ")
		if j := strings.Index(ddl[base:], " AS "); j >= 0 {
			if k := strings.LastIndex(ddl[base:base+j], "`.`"); k > 0 {
				schema = ddl[base+1 : base+k]
			}
		}
	}
	prev := "" // 上一个反引号标识符(仅当它紧挨着一个 `.` 时有意义)
	for i := 0; i < len(ddl); {
		start := strings.IndexByte(ddl[i:], '`')
		if start < 0 {
			break
		}
		start += i
		end := strings.IndexByte(ddl[start+1:], '`')
		if end < 0 {
			break
		}
		end += start + 1
		name := ddl[start+1 : end]
		isColumn := strings.HasSuffix(ddl[:start], "`.") && prev != schema
		if !isColumn && !strings.HasSuffix(ddl[:start], "AS ") {
			refs[name] = true
		}
		prev = name
		i = end + 1
	}
	return refs
}

// orderMySQLViews 按依赖序排列视图:被引用的视图排在引用它的视图之前,其余保持字典序。
// 字典序输出时 a_v 引用 z_v 会因对象尚不存在而失败(1356)。识别不出依赖的环(理论上
// 只来自视图体里的字面量/别名恰好撞了视图名)退回字典序,由服务器报错。
func orderMySQLViews(views []string, ddls map[string]string) []string {
	sorted := append([]string(nil), views...)
	sort.Strings(sorted)
	deps := make(map[string][]string, len(sorted))
	for _, v := range sorted {
		for name := range mysqlViewRefs(ddls[v]) {
			if _, isView := ddls[name]; isView && name != v {
				deps[v] = append(deps[v], name)
			}
		}
	}
	return DependencyOrder(sorted, deps)
}

// mysqlTriggerRow 是触发器 catalog 行(用于完整重建 CREATE TRIGGER)。
type mysqlTriggerRow struct {
	Name, Event, Table, Timing, Statement string
}

// dumpTriggers 输出指定库全部触发器。用 information_schema 重建完整 CREATE 语句
// (SHOW CREATE TRIGGER 的 DDL 列位随版本漂移且带 DEFINER——重建产物无 DEFINER,
// 回放到任何账号都成立)。同一表同一定时同一事件下的多个触发器按 ACTION_ORDER
// 排列:回放即按此序逐个重建,触发次序才与源库一致(按名字序会让先写/后写对调)。
func (d *mysqlDumper) dumpTriggers(ctx context.Context, schema string) error {
	rows, err := d.db.QueryContext(ctx,
		`SELECT trigger_name, event_manipulation, event_object_table, action_timing, action_statement
		 FROM information_schema.triggers WHERE trigger_schema = ?
		 ORDER BY event_object_table, action_timing, event_manipulation, action_order`, schema)
	if err != nil {
		return fmt.Errorf("backup: list triggers: %w", err)
	}
	var trigs []mysqlTriggerRow
	for rows.Next() {
		var t mysqlTriggerRow
		if err := rows.Scan(&t.Name, &t.Event, &t.Table, &t.Timing, &t.Statement); err != nil {
			_ = rows.Close()
			return err
		}
		trigs = append(trigs, t)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, t := range trigs {
		body := t.Statement
		if d.bound {
			// 改名复制:触发器体里的 `源库`.`表` 全限定自引用改指目标库(同例程)。
			body = rewriteViewSchema(body, schema, d.viewTargetSchema)
		}
		stmt := fmt.Sprintf("CREATE TRIGGER %s %s %s ON %s FOR EACH ROW %s",
			quoteMySQLIdent(t.Name), t.Timing, t.Event, d.ref(schema, t.Table), body)
		if err := d.printf(atomStart+"\nDROP TRIGGER IF EXISTS %s;\n%s;\n"+atomEnd+"\n\n", d.ref(schema, t.Name), stmt); err != nil {
			return err
		}
	}
	return nil
}

// dumpRoutines 输出指定库全部存储过程/函数(SHOW CREATE 的 DDL 列按列名定位,
// 不依赖列位;产物不含 DEFINER)。
func (d *mysqlDumper) dumpRoutines(ctx context.Context, schema string) error {
	rows, err := d.db.QueryContext(ctx,
		`SELECT routine_name, routine_type FROM information_schema.routines WHERE routine_schema = ? ORDER BY routine_name`, schema)
	if err != nil {
		return fmt.Errorf("backup: list routines: %w", err)
	}
	type routine struct{ name, typ string }
	var list []routine
	for rows.Next() {
		var r routine
		if err := rows.Scan(&r.name, &r.typ); err != nil {
			_ = rows.Close()
			return err
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	for _, r := range list {
		showCmd := "SHOW CREATE PROCEDURE "
		ddlCol := "Create Procedure"
		dropCmd := "PROCEDURE"
		if strings.EqualFold(r.typ, "FUNCTION") {
			showCmd = "SHOW CREATE FUNCTION "
			ddlCol = "Create Function"
			dropCmd = "FUNCTION"
		}
		ddl, err := d.showCreateDDL(ctx, showCmd+d.ref(schema, r.name), ddlCol)
		if err != nil {
			return fmt.Errorf("backup: show create routine %s: %w", r.name, err)
		}
		if ddl == "" {
			continue // 无法取得 DDL(权限不足等)→ 跳过该例程,dump 继续
		}
		if d.bound {
			// 改名复制:例程体里的 `源库`.`表` 全限定自引用改指目标库(否则复制件上的
			// 过程会继续读写源库)。
			ddl = stripMySQLDefiner(rewriteViewSchema(ddl, schema, d.viewTargetSchema))
		}
		if err := d.printf(atomStart+"\nDROP %s IF EXISTS %s;\n%s;\n"+atomEnd+"\n\n", dropCmd, d.ref(schema, r.name), ddl); err != nil {
			return err
		}
	}
	return nil
}

// formatMySQLValue 把扫描出的值渲染为 SQL 字面量;二进制列走十六进制。
func formatMySQLValue(v any, binary bool) string {
	switch val := v.(type) {
	case nil:
		return "NULL"
	case []byte:
		if binary {
			return fmt.Sprintf("X'%x'", val)
		}
		return quoteMySQLString(string(val))
	case string:
		return quoteMySQLString(val)
	case bool:
		if val {
			return "1"
		}
		return "0"
	case time.Time:
		// 连接带 ParseTime=true:DATE/DATETIME/TIMESTAMP 扫出 time.Time,必须加引号
		// 渲染成字面量(否则 %v 产出 "2026-12-09 21:24:06 +0000 UTC" → 1064)。
		// 连接 Loc=UTC,按扫描出的钟面值回写即与原值一致;小数秒去尾零。
		// 驱动把零日期('0000-00-00…')扫成 Go 零值:原样回写零日期,不能写成 0001-01-01。
		if val.IsZero() {
			return "'0000-00-00 00:00:00'"
		}
		return quoteMySQLString(val.Format("2006-01-02 15:04:05.999999"))
	default:
		return fmt.Sprintf("%v", val)
	}
}

// quoteMySQLString 渲染带引号的字符串字面量(反斜杠/引号/控制字符转义)。
func quoteMySQLString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case 0:
			b.WriteString(`\0`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '"':
			b.WriteString(`\"`)
		case 0x1a:
			b.WriteString(`\Z`)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('\'')
	return b.String()
}
