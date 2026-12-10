# 数据库复制与同步(db copy & sync)

> 状态:已实现。相关:`internal/dbcopy`(领域)、`internal/backup`(MySQL dump/回放)、`internal/dbbackup`(PG 子集 dump)、`/databases` 页复制页签(`web/src/components/dbcopy/CopyPanel.vue`)。

## 语义

数据库管理页(admin)可把一个 **DATABASE 整体复制成一个新的 DATABASE**:

- **复制**:源库 → 目标库,**同实例或跨实例**(须同引擎:MySQL→MySQL、PostgreSQL→PG);目标库不存在时创建,**已存在时返回 `dbcopy_target_exists`**,前端弹危险确认后带 `overwrite=true` 重试(清空重建,等价于对该目标做首次同步)。范围可选整库(结构+数据+视图/触发器/例程)或勾选部分基表。
- **同步**:对已建立的复制对**手动重新全量同步**——清空目标库全部对象后按源库现状重建(破坏性刷新,UI 强确认)。同步重跑同一记录,不另立新行;无定时/实时增量同步(明确不做)。
- **异步任务范式同 dbbackup**:持久化记录(`db_copy_jobs`,running/completed/failed)+ 后台 goroutine + 库级读写互斥(源库共享读、目标库独占写)+ 前端 2s 轮询;`phase` 列给出进度提示(preparing/clearing/dumping/replaying)。

## 执行流

```
复制: 建库(dbadmin.CreateDatabaseLike,带源库库级属性) ─┐
覆盖复制/同步: 清库(MySQL DropAllObjects / PG ClearPostgresDatabase) ─┤
     源连接 ConnectBackup(srcID, srcDB) ── dump ── io.Pipe ── ReplayChunkedSQL ── 目标连接 ConnectBackup(tgtID, tgtDB)
```

- dump/回放连接经 `dbadmin.ConnectBackup` 受控出口(multiStatements / simple_protocol、宽超时);密码进程内即用即弃,绝不进响应/日志/审计。
- **io.Pipe 流式衔接,不落临时盘**;回放先失败时关闭读端解除 dump 写阻塞。单次任务硬超时 2 小时。
- MySQL dump 走 `backup.DumpMySQLDatabase`(绑定库连接、**非限定引用**,天然支持改名复制);PG 走 `dbbackup.DumpPostgresDatabase`(子集保真,口径同协议备份)。
- **dump 全程读同一时间点的快照**:dump 钉住一条连接并在其上开只读快照事务(MySQL `START TRANSACTION WITH CONSISTENT SNAPSHOT`、PG `REPEATABLE READ READ ONLY`,与 `mysqldump --single-transaction` / pg_dump 同语义)。逐语句各自 autocommit 时,并发写入会拷出互相矛盾的父子数据(子表读完、父行被删 → 复制件里留下孤儿)。代价:dump 期间的源库 DDL 等到 dump 结束;MySQL 的快照只覆盖 InnoDB,MyISAM 等非事务引擎的表不在同一时间点。
- **会话规范化**(会话级设置只对执行它的那条连接生效,故 dump 与回放各自钉住连接):
  - MySQL 两端统一 `utf8mb4`、`time_zone = UTC`(TIMESTAMP 跨时区实例不漂移)、`sql_mode = NO_AUTO_VALUE_ON_ZERO`(零日期、0 值自增行、非聚合列视图原样回放;标识符一律反引号形态),回放期间关闭外键/唯一性检查。回放头部把原值存进 `@OLD_*`、尾部还原;中途失败也先还原再归还连接,不把 `FOREIGN_KEY_CHECKS = 0` 泄漏给池内下一位使用者。dump 会话同理:改过的 sql_mode/时区/字符集在结束时还原后才归还连接(平台备份的连接取自平台自己的共享连接池,不还原则非严格 sql_mode、UTC 时区会泄漏给平台的后续写入);隔离级别只作用于快照事务本身,不动会话默认值。
  - PG 备份会话(`ConnectBackup`)固定 `datestyle = ISO,MDY`、`intervalstyle = postgres`、`extra_float_digits = 3`、`statement_timeout = 0`:取值的文本形态与实例/库/角色的默认设置无关,长表不被默认超时打断。
- **MySQL dump 次序**:基表 → 例程 → 视图(依赖序,见下)→ 触发器(同表同定时同事件按 `ACTION_ORDER`)。
- PG dump 的可回放性依赖三件事(缺一则回放必败):**序列显式重建**(serial 列默认值按名引用序列,且 DROP TABLE 会连带删掉属表序列,故属表序列排在建表块内 DROP 之后;identity 随建表重建并输出 `SEQUENCE NAME`;已取号序列 `setval` 接续)、**取值走服务端文本输出**(除 bytea 外 `col::text`,由 PG 自己的输出函数给出可解析形态;bytea 用 `decode(hex)`——E'' 转义串里 `\x` 只吃 1–2 位十六进制)、**DROP TABLE … CASCADE**(回放到既有库时依赖该表的视图会挡住删表)。
- 服务重启时 running 记录置 failed(`New()` 清理),手动重新同步即可。

## 端点(admin 组)

| 端点 | 作用 |
|---|---|
| `POST /api/db-copies` | body `{sourceInstanceId, sourceDatabase, targetInstanceId, targetDatabase, tables?[], overwrite?}` → running 记录;同步校验后异步执行(`tables` 为 PG 时可传 `schema.name` 或裸名,裸名归 `public`;`overwrite=true` 表示清空已存在的目标库重建) |
| `GET /api/db-copies` | 复制对列表(新→老) |
| `GET /api/db-copies/{id}` | 单条记录(轮询) |
| `POST /api/db-copies/{id}/sync` | 重新全量同步(目标库须存在且可写) |
| `DELETE /api/db-copies/{id}` | 删除记录(**不动目标库**;running 拒绝) |

错误映射:输入非法/引擎不一致 → 400(`dbcopy_invalid_input` / `dbcopy_engine_mismatch`);记录或实例不存在 → 404;目标库已存在且未确认覆盖 → 409 `dbcopy_target_exists`;源库或目标库被其他复制/同步占用 → 409 `dbcopy_busy`;目标实例只读 → 403 `dbcopy_readonly`(提示先解锁);服务未装配 → 503。审计 `dbcopy.create/sync/delete`(只记目标与规模,绝无密码/SQL 文本;create 记 `overwrite` 标记)。实例删除时级联清理引用该实例的记录(挂既有 DELETE handler,best-effort)。

## 保真边界与取舍

- **同引擎限制**:跨引擎(MySQL↔PG)不做类型映射,显式拒绝。
- **库级属性随源库**:建目标库时带上源库的库级属性——MySQL 默认字符集/排序规则,PG 编码与区域设置(`TEMPLATE template0`;libc / ICU / builtin 提供方)。它决定「日后在库里新建对象」的默认值与文本排序规则。属性取不到或目标实例不支持(跨版本的排序规则、跨平台的区域设置)时逐级回落到更朴素的写法,最后回落平台默认口径,不让复制因此失败;表级属性随建表语句原样带走。
- **单条语句有上限**:回放只在语句边界切块,绝不在语句中间按体积切(切开的 INSERT 是非法 SQL)。单条多行 INSERT 由 dump 侧按 200 行 / 8MB(`InsertBatchMaxBytes`)分批;单个行(二进制走十六进制会翻倍)超过 64MB 直接报错,不静默截断。
- **已验证范围**:MySQL 8.0.36、PostgreSQL 17.2(各双实例、时区/区域设置不同)。MariaDB、MySQL 5.7、更早的 PG 只有代码路径上的兼容处理,未实测。
- **依赖会话时区的 STORED 生成列按 UTC 重算**:两端统一 UTC 让 TIMESTAMP 的时刻跨时区实例不漂移,但 `date(ts)`、`date_format(ts, …)` 这类依赖会话时区的表达式,STORED 生成列的值是回放(INSERT)那一刻在 UTC 下算出来的(生成列不能显式赋值,只能重算)——源库的行是在非 UTC 会话下写入时,复制件里这一列与源库不同(`mysqldump --tz-utc` 同此行为)。VIRTUAL 生成列随读取时的会话计算,不受影响。
- **PG 协议子集保真**(同备份口径):schema/序列(serial 属表序列、identity 自增列)/表(列/NOT NULL/默认值/生成列/列级排序规则/CHECK)/PK/UNIQUE/索引/外键/视图/数据;**不含**函数/触发器/扩展/分区细节/自定义类型(enum/domain/复合类型,引用它们的表回放会失败)/物化视图/RLS 策略/对象与列注释。PK/UNIQUE 以唯一索引重建(功能等价,但不是约束:`information_schema.table_constraints` 里查不到,`ON CONFLICT ON CONSTRAINT` 语法不可用)。`CACHE > 1` 的序列按磁盘 `last_value` 接续,恢复后跳过未用窗口(pg_dump 同语义)。
- **PG 回放到既有库是覆盖语义**:`DROP TABLE … CASCADE` 连带删除依赖该表的既有视图(dump 内的视图在末尾重建,表间外键在外键段重建);备份里没有的视图会被清掉。实例级协议备份按 `-- PWDB:` 段标记逐库回放。
- **部分表仅基表**:跳过视图/触发器/例程;MySQL 剔除建表 DDL 外键子句(`stripMySQLForeignKeys`),PG 跳过引用未选表的外键并只带「隶属选中表的序列 + 选中表所在 schema 的独立序列」——目标库自洽,不残留悬空约束。
- **MySQL 自引用改写**:视图体、例程体、触发器体里 `` `源库`. `` 限定的自引用按目标库名做字符串替换(best-effort:字符串字面量恰好含同形文本时也会被替换,概率极低)。不改写的话,改名复制件上的过程/触发器会继续读写源库。
- **平台自身的 MySQL 备份走同一套**:定时备份(`Service.dumpMySQL`)与恢复前的安全备份(`restore.safetyBackupMySQL`)都经 `dumpPlatformDatabase` 进同一个 dump 会话。安全备份按 DSN 自开连接,不经 dump 会话的产物按 DSN 的会话默认值渲染——TIMESTAMP 是默认时区的文本而回放头部按 UTC 解释(服务器时区非 UTC 时恢复回来整体偏移),中文经 latin1 连接变成 `?`。
- **视图依赖序**:被引用的视图先建。PG 查系统目录(`pg_depend` ⋈ `pg_rewrite`);MySQL 的数据字典没有覆盖各版本/分支的等价物,按 SHOW CREATE VIEW 产物文本识别引用——连接选了视图所在库(平台备份、复制)时同库引用不带库名,服务器级连接未选库(实例级备份)时全部带库名前缀(`` `库`.`视图` ``、`` `库`.`表`.`列` ``),两种形态都要认。`表或别名`.`列` 的后半段与 `AS` 之后的别名不算引用;隐式别名、字符串字面量里的反引号分不清,属保守的误判(至多多排一次序),凑成环时退回字典序由服务器报错。
- **MySQL 行保真**:生成列不写 INSERT(显式写入即 3105,回放后自动派生);时间日期列用 `CAST(col AS CHAR)` 取服务端文本(经驱动的 `time.Time` 往返会把零日期归一成 0001-01-01、零月日进位成别的日期),TIMESTAMP 按会话 UTC 渲染。`mysql.innodb_table_stats` / `innodb_index_stats` 是系统内部表(对它们 DDL 报 3554),实例级 dump 跳过——实例恢复此前在这里整份必败。
- **PG 行保真**:生成列(`GENERATED ALWAYS AS … STORED`)随建表语句重建、不写 INSERT(显式写入即 428C9);CHECK 约束、列级排序规则(`COLLATE`)随建表语句输出。
- **不随复制带走**:MySQL 的事件(EVENT);PG 见上面的子集清单(函数/触发器/扩展/自定义类型等)——引用了它们的对象会让回放直接失败并报错,不引用的则是静默缺失。
- **MySQL 跨实例复制去 DEFINER**:视图/例程 DDL 语句头的 `DEFINER=…` 子句被去掉(只替换首个匹配,例程体内同形文本不动)——目标实例上未必存在该账号,带着回放会报 1449;去掉后属主即回放账号。备份路径不变。
- **同步/覆盖复制为破坏性全量刷新**:不做自动 pre_restore 安全备份(目标本身是派生副本,源库才是真源);UI 确认弹窗明示「目标库后续修改会丢失」。清库兜住「上次复制之后新建的对象」(dump 自带 DROP 只覆盖本次产物)。自毁防护:同实例同库(源 = 目标)在创建与同步两侧都直接拒绝,覆盖模式也不例外。
- **只读纪律**:目标实例只读拒绝复制/同步(源实例只读无碍,dump 是读操作);解锁走实例既有 readonly 开关(审计)。
- **库级读写互斥**:源库共享读(同一源可并行复制到多个目标)、目标库独占写;写碰写/写碰读/读碰写均 409——否则会从「正被另一个任务写入的半成品库」dump 出不一致快照。与 dbbackup 的实例级互斥相互独立(跨功能并发不协调,同既有各管理面之间的口径)。同步另有自毁防护:同实例同名的记录直接拒绝。

## 实现位置

- 领域:`internal/dbcopy/dbcopy.go`(Job/Create/Sync/List/Get/Delete/级联)、`run.go`(执行流与默认 seam;Options 可注入桩测试)。
- dump/清库扩展:`internal/backup/dump_mysql.go`(DumpMySQLDatabase / dump 会话钉住与规范化 / 一致性快照 / 引用模式 / stripMySQLForeignKeys / rewriteViewSchema / stripMySQLDefiner / mysqlViewRefs+orderMySQLViews)、`replay_mysql.go`(DropAllObjects 导出+例程清理;ReplayChunkedSQL 钉住连接、失败后还原会话)、`restore.go`(safetyBackupMySQL 走 dumpPlatformDatabase)、`deporder.go`(DependencyOrder,MySQL/PG 共用的稳定拓扑排序)、`internal/dbbackup/dump_sql.go`(DumpPostgresDatabase 导出+表过滤、序列/identity、取值文本化、pinPGDump 快照、视图依赖序、生成列/CHECK/排序规则、`-- PWDB:` 段标记、ClearPostgresDatabase)、`internal/dbadmin/browse.go`(CreateDatabaseLike)、`internal/dbadmin/conn.go`(备份会话的 DSN 参数)。
- 迁移:`internal/store/migrations/{sqlite,mysql}/0123_db_copy_jobs.sql`。
- HTTP:`internal/httpapi/dbcopy.go`(mountDBCopy,requireAdmin 组);装配 `cmd/pipewright/main.go` + `httpapi.WithDBCopy`。
- 前端:`web/src/api/dbCopy.ts`、`components/dbcopy/CopyPanel.vue`、`views/Databases.vue` 复制页签;i18n `dbCopy.*`(简中 + 英文,含覆盖确认文案)。
- 测试(不触网):`internal/dbcopy/dbcopy_test.go`(校验分支/生命周期/读写互斥/孤儿/级联/自毁防护)、`internal/backup/dump_mysql_copy_test.go`、`internal/backup/deporder_test.go`(拓扑排序 / 视图引用识别的两种产物形态 / 零日期渲染)、`internal/dbadmin/database_like_test.go`、`internal/dbbackup/dump_sql_copy_test.go`(桩 queryer 校验 dump 文本结构:序列次序/`::text` 取数/OVERRIDING/部分表过滤/42P01 回退)、`internal/httpapi/dbcopy_test.go`(错误映射 + 路由级冒烟)、`web/src/api/dbCopy.test.ts`。
- 测试(env 门控,需真实库;不设则跳过)。这些回环是逐项修复的回归锚点——撤销任一项修复(时区/字符集/sql_mode/快照/视图序/生成列/会话还原…)都应使其中某个测试报红:
  - `internal/backup/integration_mysql_test.go`:`PIPEWRIGHT_TEST_MYSQL_DSN`(须有建库权限,DSN 带密码——平台不允许空密码实例)。dump → 回放的值保真、会话规范化、并发写入下的一致性快照、dump 会话用完还原会话设置、平台自身两份备份(定时备份 + 恢复前安全备份)的就地破坏后恢复;另设 `PIPEWRIGHT_TEST_MYSQL_DSN2` 时加验跨实例与**实例级**回环——后者把源实例的全部库(含 `mysql` 系统库)灌进第二实例,DSN2 只可指向一次性实例。
  - `internal/dbcopy/integration_mysql_test.go`:`PIPEWRIGHT_TEST_MYSQL_DSN`(+ 可选 `PIPEWRIGHT_TEST_MYSQL_DSN2` 跨实例);`internal/dbcopy/integration_pg_test.go`:`PIPEWRIGHT_TEST_PG_DSN`(+ 可选 `PIPEWRIGHT_TEST_PG_DSN2`)。走完整领域链路:同实例改名复制、同步、覆盖复制、部分表、库级属性继承、大表。
  - `internal/dbbackup/integration_pg_test.go`、`integration_pg_fidelity_test.go`、`integration_pg_snapshot_test.go`:`PIPEWRIGHT_TEST_PG_SRC_DSN` + `PIPEWRIGHT_TEST_PG_DST_DSN`(会清空两端数据库的全部用户对象,只可指向一次性测试库),可选 `PIPEWRIGHT_TEST_PG_X_DSN` 加验跨实例。