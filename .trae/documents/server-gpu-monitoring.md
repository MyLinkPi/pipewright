# GPU / NPU 机型监控:服务器算力卡开关 + 多机状态总览显卡指标(nvtop -s / npu-smi info)

## 概要(Summary)

服务器登记/编辑新增 **「GPU / NPU 机型」勾选**(`servers.gpu`)。勾选后,多机状态总览
([ServerStatus.vue](file:///c:/Users/xufan/Trae/pipewright/web/src/views/ServerStatus.vue))的该台卡片
额外展示**每张算力卡**的利用率 / 显存 / 温度 / 功耗 / 风扇 / 时钟(NVIDIA 另有编码/解码),
数据经目标机上的 `nvtop -s`(JSON 输出,GPU)采集,**NPU 机回退 `npu-smi info`**(华为昇腾文本表),
旧版 nvtop 不支持 `-s`(如 3.0.2)时 **GPU 再回退 `nvidia-smi --query-gpu=...`**(CSV),
**支持多卡 / 多设备**,GPU 侧 NVIDIA 与 AMD 通用。

范围边界(有意不做):GPU 指标**只实时展示**,不落库、不进异常检测规则与历史趋势
(`metric_samples` / 趋势图 / 采样器不变);**不展示每卡进程明细**(nvtop JSON 里的 `processes`
字段解析时忽略);不因勾选改变构建机池 / 部署目标选择(调度仍看 labels/槽位/优先级)。

## 现状分析(Current State)

- 采集:[server_metrics.go](file:///c:/Users/xufan/Trae/pipewright/internal/httpapi/server_metrics.go)
  每台**一次** SSH 连接跑一个**纯静态** `sh -c` 合并脚本(`##PW:<段名>` 标记行分段,AC-SEC-02 无注入面):
  `cat /proc/loadavg || uptime`、`nproc || getconf`、`free -b`、`df -B1 /`、`df -k /`,解析层逐段取值;
  某段缺失/异常 → 该维度 null,不报错、不连累其它维度。整体 10s 超时,包级 TTL 10s 快照缓存
  (stale-while-revalidate + 单飞),HTTP 单台/批量端点、异常检测采集器、历史采样器共享。
- 展示:[ServerMetricsCard.vue](file:///c:/Users/xufan/Trae/pipewright/web/src/components/ops/ServerMetricsCard.vue)
  用 `dl` 逐行渲染 CPU / 内存 / 交换 / 磁盘;前端 12s 轮询批量端点。
- 登记:`servers` 表为原生 SQL + `scanServer` 手工映射([target.go](file:///c:/Users/xufan/Trae/pipewright/internal/target/target.go)),
  布尔列先例 `pac_enabled`(INTEGER/TINYINT 0/1,扫成 int 再 `!= 0`);迁移要求 sqlite/mysql 成对
  (`migrate_mysql_test.go` 强制版本集一致)。
- nvtop 输出:AMD 无 `mem_total/mem_used/mem_free` 与 `encode/decode`;NVIDIA 全有,且带 `processes` 明细。
  值多为带单位字符串("926MHz" / "44C" / "14%" / "19W"),显存字节是纯十进制串。
- npu-smi 输出(`npu-smi info`,需目标机已装驱动工具,通常需 root):ASCII 表格,每个设备两行
  (首行 NPU ID/型号/健康/功耗/温度/Hugepages,次行 Chip/Bus-Id/AICore/Memory-Usage/HBM-Usage),
  其后是进程区;型号可能是单 token(`910B4`)或含空格(`Atlas 300I Duo`)。

## 修改方案(Proposed Changes)

### 1. 数据:`servers.gpu`

- 迁移 `0071_servers_gpu.sql`(sqlite `INTEGER NOT NULL DEFAULT 0` / mysql `TINYINT NOT NULL DEFAULT 0`)。
- `target.Server.Gpu bool`、`CreateInput.Gpu`、`UpdateInput.Gpu *bool`;INSERT/SELECT/UPDATE/`scanServer` 逐点串联。
- DTO `serverDTO.gpu`(camelCase),创建/更新请求体 `gpu` / `gpu?`(部分更新语义)。
- 前端 `Server.gpu: boolean`、`CreateServerInput.gpu?`、`UpdateServerInput.gpu?`。

### 2. 采集:合并脚本新增 `##PW:gpu` / `##PW:npu` / `##PW:nvsmi` 段(仅勾选机型)

`metricsCollectArgs(probePhys, gpu)` 在 `gpu == true` 时追加:

```
echo "##PW:gpu"
timeout 3 nvtop -s 2>/dev/null
echo "##PW:npu"
timeout 3 npu-smi info 2>/dev/null
echo "##PW:nvsmi"
timeout 2 nvidia-smi --query-gpu=name,utilization.gpu,memory.total,memory.used,memory.free,temperature.gpu,fan.speed,power.draw,clocks.current.graphics,clocks.current.memory,utilization.encoder,utilization.decoder --format=csv,noheader,nounits 2>/dev/null
```

> **华为昇腾 NPU 扩展(2026-12)**:复用同一 `servers.gpu` 开关(设置页文案改为「GPU / NPU 机型」),
> 不新增数据库字段。解析时 `nvtop -s` 优先,返回空/`[]`/解析失败时回退解析 `##PW:npu` 段并置
> `gpu.kind = "npu"`(`nvtop` 命中时为 `"gpu"`)。普通 GPU 机无 `npu-smi` 会立即退出(127)只留空段;
> NPU 机无 `nvtop` 同理,两段各 `timeout 4` 最坏合计 8s 仍在 10s 总预算内。
>
> `npu-smi info` 解析规则:每个设备由相邻两行组成——首行 `| <NPU ID> <Name> | <Health> | <Power(W)> <Temp(C)> <Hugepages...> |`,
> 次行 `| <Chip> | <Bus-Id> | <AICore%> <MemUsed> / <MemTotal> <HBMUsed> / <HBMTotal> |`。
> 映射为现有 `GpuDeviceMetric`:`gpuUtil` ← AICore%,`tempC` / `powerDrawW` ← 温度/功耗,显存优先取
> **HBM 用量**(总量为 0 时退回 Memory-Usage),MB 按 MiB(1024²)换算为字节并计算 `memUtil` 与
> `memFreeBytes`;风扇/时钟/编解码保持 `null`。表头与进程区因首格非数字/列格式不符自然跳过;
> `Name` 为 ID 之后的整段型号,纯数字型号补前缀(如 `Ascend 910B4`),已带系列名的(如 `Atlas 300I Duo`)
> 原样保留;`index` 为输出顺序 0..N-1。前端 `kind === 'npu'`
> 时区块标签显示 `NPU` / `NPU({n} 颗)`,其余进度条与读数组件完全复用。

两个关键取舍:

- **各段 `timeout` 兜底(3+3+2)**:驱动异常时工具可能长时间卡住,不设上限会把整台机的 CPU/内存/磁盘
  一起拖进 10s 总超时(该台显示「采集超时」,丢掉全部指标);有上限则最坏只是算力卡段为空。
  三段最坏合计 8s,仍在 10s 总预算内。`timeout` 缺失(核心工具被裁)同样只让该段为空 ——
  降级为「不可用」,其余维度不受影响。
- **旧版 nvtop 回退 nvidia-smi**:nvtop 3.x 等旧版不支持 `-s`(退出码 1,报 `getopt` 错误),
  `##PW:gpu` 段为空 → 依次回退 `npu-smi info`、`nvidia-smi --query-gpu=...`。查询字段:
  `name,utilization.gpu,memory.total/used/free,temperature.gpu,fan.speed,power.draw,
  clocks.current.graphics/memory,utilization.encoder/decoder`(`--format=csv,noheader,nounits`);
  MiB 按 1024² 换算字节,`[N/A]` 字段解析为 null,`kind` 仍为 `"gpu"`;nvidia-smi 输出按行解析,
  名称含逗号时按右侧 11 列对齐。
- **`metricsOutMax` 64KiB → 256KiB**:nvtop JSON 含每进程 `cmdline`(解析层不用,但远端无法剔除),
  截断会打断 JSON。磁盘/内存段在算力卡段之前,真被截断也只损失算力卡一行。

采集前 `svc.Get(ctx, id)` 读一次登记信息拿 `Gpu` 开关(本地库读,便宜);定位类错误语义与原来
从 `Exec` 内部抛出时一致(单台端点仍映射 422/503)。

### 3. 解析:多卡 + 双厂商 / NPU 容错

- `gpuFromSections`:先 `nvtopFromSection`(JSON),为空 / `[]` / 解析失败再 `npuFromSection`
  (`npu-smi info` 文本表),再不行回退 `nvidiaSMIFromSection`(CSV);`gpuMetric.kind` 标记来源
  (`"gpu"` / `"npu"`,nvidia-smi 来源为 `"gpu"`)。
- `parseNVTopDevices`:取**首个 `[` 到末个 `]`** 之间的片段反序列化(容忍命令夹带的提示文本);
  空 / `[]` / 解析失败 → 不可用。
- `parseNVTopNum`(前缀数字,忽略单位后缀,`N/A`/空/负数 → null)、`parseNVTopBytes`(纯整数,AMD 空串 → null)。
- NPU:`splitNPURow` 拆表行 → `npuHeadRow`(首格数字 + 功率/温度列)+ `npuChipRow`
  (AICore%、Memory-Usage、HBM-Usage 三段);设备名取 ID 之后的整段,纯数字型号补 `Ascend ` 前缀;
  MB 按 MiB 换算,显存优先 HBM、总量为 0 退回 Memory-Usage,风扇/时钟/编解码恒 `null`。
- DTO(`gpuMetric{kind, devices[]}`,字段全指针 —— 厂商差异即 null):`index/name/gpuUtil/memUtil/memTotalBytes/
  memUsedBytes/memFreeBytes/tempC/fanSpeedPct/powerDrawW/gpuClockMhz/memClockMhz/encodeUtil/decodeUtil`。
  至少解析出 1 张卡/设备才把 `gpu` 挂到 `serverMetricsDTO`(否则 `null` = 卡片「不可用」)。

### 4. 前端

- 登记/编辑弹窗加「GPU / NPU 机型」勾选(含 hint:GPU 需 nvtop、NPU 需 npu-smi;纯监控不改调度),
  列表行加 `🎮 GPU` 徽标。
- 卡片新 prop `gpu?: boolean`(`ServerStatus` 从登记列表注入):仅勾选机型渲染算力卡区块,每张卡一小块
  —— `#index device_name` → 两条**带可见标签**的细进度条(利用率 / 显存,>90 红 / >75 黄)→
  显存字节行(仅 NVIDIA 有;AMD 靠百分比条)→ 遥测行(温度/功耗/风扇/时钟;编码/解码仅 >0 时显示)。
  显存百分比有字节口径时按 used/total 精算(与展示的字节一致,可能与 nvtop 的 `mem_util` 差 1% 取整),
  AMD 退回 `mem_util`。`kind === 'npu'` 时区块标签显示 `NPU` / `NPU({n} 颗)`,其余进度条与读数组件完全复用。
  `metrics.gpu === null` → 「不可用(未安装 nvtop / npu-smi 或未检出设备)」。
- i18n en / zh-CN 双语(`opsServer.metrics.gpu*` / `npu*` + `settingsServers.fieldGpu*`/`gpuHint`/`gpuBadge`),
  `keyParity.test.ts` 保证键对齐。

## 测试

- Go:`server_metrics_test.go` —— 脚本断言(非 GPU/NPU 机型不含 nvtop / npu-smi;勾选机型含
  `timeout 4 nvtop -s` 与 `timeout 4 npu-smi info`,与 dmidecode 段互不干扰)、
  `parseNVTopNum`/`parseNVTopBytes` 表驱动、`gpuFromSections`(NVIDIA 双卡含 `processes`、
  AMD 缺项全 null、噪音容忍、空/`[]`/垃圾 → nil)、`TestNPUFromSections`(真实 910B4 样例两设备、
  HBM 优先、进程区跳过、nvtop 优先 / `[]` 回退、坏输入 nil)、`TestNPUHeadRowDeviceNameWithSpaces`
  (含空格型号不截断)、HTTP 集成(GPU 机型两卡、NPU 机型 `kind=npu` 两设备且 CPU/内存/磁盘照常;
  非勾选机型 `gpu == nil` —— 假机只在脚本含 nvtop/npu-smi 时回段,故同时证明其脚本没跑这两段)。
- Go:`servers_test.go` 契约往返(缺省 false / 勾选创建 / 显式 false 关闭 / 不带字段不修改)、
  `target_test.go` 领域往返(`*bool` 部分更新)。
- 前端:`ServerMetricsCard.test.ts` 多卡渲染 / AMD 百分比兜底 / 无卡「不可用」/ 非勾选机型不渲染 /
  NPU 标签与 HBM 百分比、无风扇与 MHz 噪声。

## 已知限制

- GPU 需目标机已安装 `nvtop`;NPU 需 `npu-smi` 且通常要 root。未装 / 权限不足(读不到 DRM/NVML 或
  设备节点)/ 无设备 → 该行「不可用」,不报错。
- 显存字节口径仅 NVIDIA 与 NPU(HBM / Memory-Usage)有;AMD 只有 `mem_util` 百分比。
- NPU 只映射利用率 / 显存 / 温度 / 功耗;风扇 / 时钟 / 编解码恒为 null(前端自然不渲染这些行)。