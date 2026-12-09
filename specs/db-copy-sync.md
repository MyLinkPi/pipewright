# 数据库复制与同步(db copy & sync)

> 状态:已实现。相关:`internal/dbcopy`(领域)、`internal/backup`(MySQL dump/回放)、`internal/dbbackup`(PG 子集 dump)、`/databases` 页复制页签(`web/src/components/dbcopy/CopyPanel.vue`)。

## 语义

数据库管理页(admin)可把一个 **DATABASE 整体复制成一个新的 DATABASE**:

- **复制**:源库 → 新库,**同实例或跨实例**(须同引擎:MySQL→MySQL、PostgreSQL→PG);目标库不存在时创建,**已存在则拒绝**(复制语义 = 建新库)。范围可选整库(结构+数据+视图/触发器/例程)或勾选部分基表。
- **同步**:对已建立的复制对**手动重新全量同步**——清空目标库全部对象后按源库现状重建(破坏性刷新,UI 强确认)。同步重跑同一记录,不另立新行;无定时/实时增量同步(明确不做)。
- **异步任务范式同 dbbackup**:持久化记录(`db_copy_jobs`,running/completed/failed)+ 后台 goroutine + 库级读写互斥(源库共享读、目标库独占写)+ 前端 2s 轮询;`phase` 列给出进度提示(preparing/clearing/dumping/replaying)。

## 执行流

```
复制: 建库(dbadmin.CreateDatabase) ─┐
同步: 清库(MySQL DropAllObjects / PG ClearPostgresDatabase) ─┤
     源连接 ConnectBackup(srcID, srcDB) ── dump ── io.Pipe ── ReplayChunkedSQL ── 目标连接 ConnectBackup(tgtID, tgtDB)
```

- dump/回放连接经 `dbadmin.ConnectBackup` 受控出口(multiStatements / simple_protocol、宽超时);密码进程内即用即弃,绝不进响应/日志/审计。
- **io.Pipe 流式衔接,不落临时盘**;回放先失败时关闭读端解除 dump 写阻塞。单次任务硬超时 2 小时。
- MySQL dump 走 `backup.DumpMySQLDatabase`(绑定库连接、**非限定引用**,天然支持改名复制);PG 走 `dbbackup.DumpPostgresDatabase`(子集保真,口径同协议备份)。
- PG dump 的可回放性依赖三件事(缺一则回放必败):**序列显式重建**(serial 列默认值按名引用序列,且 DROP TABLE 会连带删掉属表序列,故属表序列排在建表块内 DROP 之后;identity 随建表重建并输出 `SEQUENCE NAME`;已取号序列 `setval` 接续)、**取值走服务端文本输出**(除 bytea 外 `col::text`,由 PG 自己的输出函数给出可解析形态;bytea 用 `decode(hex)`——E'' 转义串里 `\x` 只吃 1–2 位十六进制)、**DROP TABLE … CASCADE**(回放到既有库时依赖该表的视图会挡住删表)。
- 服务重启时 running 记录置 failed(`New()` 清理),手动重新同步即可。

## 端点(admin 组)

| 端点 | 作用 |
|---|---|
| `POST /api/db-copies` | body `{sourceInstanceId, sourceDatabase, targetInstanceId, targetDatabase, tables?[]}` → running 记录;同步校验后异步执行(`tables` 为 PG 时可传 `schema.name` 或裸名,裸名归 `public`) |
| `GET /api/db-copies` | 复制对列表(新→老) |
| `GET /api/db-copies/{id}` | 单条记录(轮询) |
| `POST /api/db-copies/{id}/sync` | 重新全量同步(目标库须存在且可写) |
| `DELETE /api/db-copies/{id}` | 删除记录(**不动目标库**;running 拒绝) |

错误映射:输入非法/引擎不一致 → 400(`dbcopy_invalid_input` / `dbcopy_engine_mismatch`);记录或实例不存在 → 404;源库或目标库被其他复制/同步占用 → 409 `dbcopy_busy`;目标实例只读 → 403 `dbcopy_readonly`(提示先解锁);服务未装配 → 503。审计 `dbcopy.create/sync/delete`(只记目标与规模,绝无密码/SQL 文本)。实例删除时级联清理引用该实例的记录(挂既有 DELETE handler,best-effort)。

## 保真边界与取舍

- **同引擎限制**:跨引擎(MySQL↔PG)不做类型映射,显式拒绝。
- **PG 协议子集保真**(同备份口径):schema/序列(serial 属表序列、identity 自增列)/表(列/NOT NULL/默认值)/PK/UNIQUE/索引/外键/视图/数据;**不含**函数/触发器/扩展/分区细节/自定义类型(enum/domain/复合类型,引用它们的表回放会失败)/物化视图/RLS 策略。`CACHE > 1` 的序列按磁盘 `last_value` 接续,恢复后跳过未用窗口(pg_dump 同语义)。
- **PG 回放到既有库是覆盖语义**:`DROP TABLE … CASCADE` 连带删除依赖该表的既有视图(dump 内的视图在末尾重建,表间外键在外键段重建);备份里没有的视图会被清掉。实例级协议备份按 `-- PWDB:` 段标记逐库回放。
- **部分表仅基表**:跳过视图/触发器/例程;MySQL 剔除建表 DDL 外键子句(`stripMySQLForeignKeys`),PG 跳过引用未选表的外键并只带「隶属选中表的序列 + 选中表所在 schema 的独立序列」——目标库自洽,不残留悬空约束。
- **MySQL 视图体改写**:SHOW CREATE VIEW 产物含 `` `源库`. `` 限定引用,按目标库名做字符串替换(best-effort:字符串字面量恰好含同形文本时也会被替换,概率极低)。
- **MySQL 跨实例复制去 DEFINER**:视图/例程 DDL 语句头的 `DEFINER=…` 子句被去掉(只替换首个匹配,例程体内同形文本不动)——目标实例上未必存在该账号,带着回放会报 1449;去掉后属主即回放账号。备份路径不变。
- **同步为破坏性全量刷新**:不做自动 pre_restore 安全备份(目标本身是派生副本,源库才是真源);UI 确认弹窗明示「目标库后续修改会丢失」。清库兜住「上次复制之后新建的对象」(dump 自带 DROP 只覆盖本次产物)。
- **只读纪律**:目标实例只读拒绝复制/同步(源实例只读无碍,dump 是读操作);解锁走实例既有 readonly 开关(审计)。
- **库级读写互斥**:源库共享读(同一源可并行复制到多个目标)、目标库独占写;写碰写/写碰读/读碰写均 409——否则会从「正被另一个任务写入的半成品库」dump 出不一致快照。与 dbbackup 的实例级互斥相互独立(跨功能并发不协调,同既有各管理面之间的口径)。同步另有自毁防护:同实例同名的记录直接拒绝。

## 实现位置

- 领域:`internal/dbcopy/dbcopy.go`(Job/Create/Sync/List/Get/Delete/级联)、`run.go`(执行流与默认 seam;Options 可注入桩测试)。
- dump/清库扩展:`internal/backup/dump_mysql.go`(DumpMySQLDatabase/引用模式/stripMySQLForeignKeys/rewriteViewSchema/stripMySQLDefiner)、`replay_mysql.go`(DropAllObjects 导出+例程清理)、`internal/dbbackup/dump_sql.go`(DumpPostgresDatabase 导出+表过滤、序列/identity、取值文本化、`-- PWDB:` 段标记、ClearPostgresDatabase)。
- 迁移:`internal/store/migrations/{sqlite,mysql}/0123_db_copy_jobs.sql`。
- HTTP:`internal/httpapi/dbcopy.go`(mountDBCopy,requireAdmin 组);装配 `cmd/pipewright/main.go` + `httpapi.WithDBCopy`。
- 前端:`web/src/api/dbCopy.ts`、`components/dbcopy/CopyPanel.vue`、`views/Databases.vue` 复制页签;i18n `dbCopy.*` 八语。
- 测试(不触网):`internal/dbcopy/dbcopy_test.go`(校验分支/生命周期/读写互斥/孤儿/级联/自毁防护)、`internal/backup/dump_mysql_copy_test.go`、`internal/dbbackup/dump_sql_copy_test.go`(桩 queryer 校验 dump 文本结构:序列次序/`::text` 取数/OVERRIDING/部分表过滤/42P01 回退)、`internal/httpapi/dbcopy_test.go`(错误映射 + 路由级冒烟)、`web/src/api/dbCopy.test.ts`。
- 测试(env 门控,需真实库,自建自清临时库):`internal/dbcopy/integration_mysql_test.go`(`PIPEWRIGHT_TEST_MYSQL_DSN`)、`internal/dbcopy/integration_pg_test.go`(`PIPEWRIGHT_TEST_PG_DSN`,另设 `PIPEWRIGHT_TEST_PG_DSN2` 则跨实例)、`internal/dbbackup/integration_pg_test.go`(`PIPEWRIGHT_TEST_PG_SRC_DSN` + `PIPEWRIGHT_TEST_PG_DST_DSN`,会清空两端的用户对象,只可指向一次性测试库)。