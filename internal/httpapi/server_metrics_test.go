package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/target"
	"github.com/huangchengsir/pipewright/internal/vault"
)

// --- 纯函数解析器单测(AC:健壮容错,空/格式异常 → 不 panic、false) ---

func TestParseLoadavg(t *testing.T) {
	cases := []struct {
		in   string
		want float64
		ok   bool
	}{
		{"0.42 0.35 0.30 1/234 5678\n", 0.42, true},
		{"1.00 0.50 0.10 2/300 999", 1.00, true},
		{"", 0, false},
		{"garbage", 0, false},
		{"  \n ", 0, false},
	}
	for _, c := range cases {
		v, ok := parseLoadavg(c.in)
		if ok != c.ok || (ok && v != c.want) {
			t.Fatalf("parseLoadavg(%q) = %v,%v want %v,%v", c.in, v, ok, c.want, c.ok)
		}
	}
}

func TestParseUptimeLoadavg(t *testing.T) {
	cases := []struct {
		in   string
		want float64
		ok   bool
	}{
		{"12:00  up 5 days,  load averages: 1.23 1.10 1.05", 1.23, true},   // macOS
		{"12:00:00 up 1 day,  load average: 0.50, 0.40, 0.30", 0.50, true}, // Linux
		{"no load info here", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		v, ok := parseUptimeLoadavg(c.in)
		if ok != c.ok || (ok && v != c.want) {
			t.Fatalf("parseUptimeLoadavg(%q) = %v,%v want %v,%v", c.in, v, ok, c.want, c.ok)
		}
	}
}

func TestParseFreeBytes(t *testing.T) {
	out := "              total        used        free      shared  buff/cache   available\n" +
		"Mem:    17179869184  4123456789  1000000000   100000   500000000  12000000000\n" +
		"Swap:    2147483648           0  2147483648\n"
	used, usedWithCache, total, ok := parseFreeBytes(out)
	// used = 「used」列(不含缓存);usedWithCache = total - free(含页缓存)。
	if !ok || total != 17179869184 || used != 4123456789 || usedWithCache != 17179869184-1000000000 {
		t.Fatalf("parseFreeBytes = %d,%d,%d,%v", used, usedWithCache, total, ok)
	}
	if _, _, _, ok := parseFreeBytes(""); ok {
		t.Fatalf("empty should be false")
	}
	if _, _, _, ok := parseFreeBytes("no mem line here\n"); ok {
		t.Fatalf("no Mem line should be false")
	}
}

func TestParseSwapBytes(t *testing.T) {
	out := "" +
		"              total        used        free\n" +
		"Mem:    8054091776  2855583744  1000000000\n" +
		"Swap:   2147483648   536870912  1610612736\n"
	used, total, ok := parseSwapBytes(out)
	if !ok || total != 2147483648 || used != 536870912 {
		t.Fatalf("parseSwapBytes = %d,%d,%v", used, total, ok)
	}
	// 未配置 swap:total=0 仍算成功。
	if u, tt, ok := parseSwapBytes("Swap:   0   0   0\n"); !ok || u != 0 || tt != 0 {
		t.Fatalf("zero swap should be ok with 0/0, got %d,%d,%v", u, tt, ok)
	}
	// 无 Swap 行 → false。
	if _, _, ok := parseSwapBytes("Mem:  1 2 3\n"); ok {
		t.Fatalf("no swap line should be false")
	}
}

func TestParseDmidecodeMemBytes(t *testing.T) {
	// 现版本 dmidecode:二进制单位 GiB;含一个未装设备(应跳过)。
	out := "" +
		"Memory Device\n\tSize: 8 GiB\n\tLocator: DIMM 0\n" +
		"Memory Device\n\tSize: No Module Installed\n\tLocator: DIMM 1\n"
	got, ok := parseDmidecodeMemBytes(out)
	if !ok || got != 8*1024*1024*1024 {
		t.Fatalf("parseDmidecodeMemBytes(GiB) = %d,%v want %d", got, ok, int64(8*1024*1024*1024))
	}

	// 旧版 dmidecode:十进制 MB,多条相加。
	out2 := "\tSize: 4096 MB\n\tSize: 4096 MB\n"
	got2, ok2 := parseDmidecodeMemBytes(out2)
	if !ok2 || got2 != 2*4096*1000*1000 {
		t.Fatalf("parseDmidecodeMemBytes(MB) = %d,%v", got2, ok2)
	}

	// 全部未装 / 空 → false(上层留 0 不展示)。
	if _, ok := parseDmidecodeMemBytes("Memory Device\n\tSize: No Module Installed\n"); ok {
		t.Fatalf("no installed module should be false")
	}
	if _, ok := parseDmidecodeMemBytes(""); ok {
		t.Fatalf("empty should be false")
	}
}

func TestParseDfRows(t *testing.T) {
	// df -B1 (bytes):多文件系统(真实盘 + tmpfs + nfs + snap loop + docker overlay
	// + /boot、/boot/efi 引导分区),只有真实盘应保留,根分区即使在 overlay/tmpfs 上
	// 也算系统盘。
	out := "Filesystem      1B-blocks         Used    Available Use% Mounted on\n" +
		"/dev/sda1   494384795648  123456789012  370927006636  25% /\n" +
		"tmpfs         4136650752       1234567     4135416185   1% /dev/shm\n" +
		"/dev/sdb1  2000000000000 1000000000000 1000000000000  50% /data\n" +
		"192.168.1.100:/export  999999999999  1  999999999998  1% /mnt/nfs\n" +
		"/dev/loop0       99999999     1     99999998  1% /snap/core20/1974\n" +
		"overlay      494384795648  123456789012  370927006636  25% /var/lib/docker/overlay2/x/merged\n" +
		"/dev/nvme0n1p1  536870912  311951360  224919552  59% /boot/efi\n" +
		"/dev/nvme0n1p2  2046820352  250612736  1691373568  13% /boot\n"
	rows := parseDfRows(out, 1)
	if len(rows) != 2 {
		t.Fatalf("parseDfRows should keep only real disks, got %d rows: %+v", len(rows), rows)
	}
	if rows[0].device != "/dev/sda1" || rows[0].mount != "/" ||
		rows[0].total != 494384795648 || rows[0].used != 123456789012 {
		t.Fatalf("root row wrong: %+v", rows[0])
	}
	if rows[1].device != "/dev/sdb1" || rows[1].mount != "/data" || rows[1].total != 2000000000000 {
		t.Fatalf("data row wrong: %+v", rows[1])
	}

	// 同一设备多挂载(btrfs 子卷 / bind mount)只保留首个挂载点。
	dup := "Filesystem 1B-blocks Used Available Use% Mounted on\n" +
		"/dev/sda2 1000 400 600 40% /data2\n" +
		"/dev/sda2 1000 400 600 40% /data2-subvol\n" +
		"/dev/sda3 2000 800 1200 40% /home\n"
	if rows := parseDfRows(dup, 1); len(rows) != 2 || rows[0].mount != "/data2" || rows[1].mount != "/home" {
		t.Fatalf("duplicate mounts should dedupe by device: %+v", rows)
	}

	// 根挂载点恒为系统盘:容器内 overlay 根 / 无盘站 nfs 根 / live 系统 tmpfs 根都保留。
	for _, dev := range []string{"overlay", "192.168.1.100:/export", "tmpfs"} {
		rootOnly := "Filesystem 1B-blocks Used Available Use% Mounted on\n" +
			dev + " 1000 400 600 40% /\n"
		if rows := parseDfRows(rootOnly, 1); len(rows) != 1 || rows[0].mount != "/" {
			t.Fatalf("root on %q should be kept: %+v", dev, rows)
		}
	}

	// df -k (KiB) → ×1024
	outK := "Filesystem 1024-blocks    Used Available Capacity Mounted on\n" +
		"/dev/disk1   1000000  400000    600000      40% /\n"
	rowsK := parseDfRows(outK, 1024)
	if len(rowsK) != 1 || rowsK[0].total != 1000000*1024 || rowsK[0].used != 400000*1024 {
		t.Fatalf("parseDfRows kib = %+v", rowsK)
	}

	// folded long device name (data on its own line)
	outFold := "Filesystem                 1B-blocks         Used    Available Use% Mounted on\n" +
		"/dev/mapper/very-long-name\n" +
		"            494384795648  123456789012  370927006636  25% /\n"
	rowsF := parseDfRows(outFold, 1)
	if len(rowsF) != 1 || rowsF[0].device != "/dev/mapper/very-long-name" ||
		rowsF[0].total != 494384795648 || rowsF[0].used != 123456789012 {
		t.Fatalf("parseDfRows folded = %+v", rowsF)
	}

	// macOS autofs 的 0 块 map 行(total=0)与垃圾行被丢弃,真实 APFS 卷保留。
	mac := "Filesystem   1024-blocks      Used Available Capacity iused ifree %iused  Mounted on\n" +
		"/dev/disk3s1s1      487559968  31446976  456112992     7%  524175 9122259     1%   /\n" +
		"map auto_home              0         0          0   100%        0       0     0   /System/Volumes/home\n" +
		"/dev/disk3s5        487559968 250454064  237105904    52% 1292761 4719673    22%   /System/Volumes/Data\n"
	rowsM := parseDfRows(mac, 1024)
	if len(rowsM) != 2 || rowsM[0].mount != "/" || rowsM[1].mount != "/System/Volumes/Data" {
		t.Fatalf("mac rows wrong: %+v", rowsM)
	}

	// 空输出 / 仅表头 → nil。
	if rows := parseDfRows("", 1); rows != nil {
		t.Fatalf("empty df should be nil, got %+v", rows)
	}
	if rows := parseDfRows("Filesystem 1B-blocks Used Available Use% Mounted on\n", 1); rows != nil {
		t.Fatalf("header-only df should be nil, got %+v", rows)
	}
}

func TestParseInt(t *testing.T) {
	cases := map[string]struct {
		v  int
		ok bool
	}{
		"8\n":   {8, true},
		"  16 ": {16, true},
		"":      {0, false},
		"x":     {0, false},
		"-1":    {0, false},
	}
	for in, want := range cases {
		v, ok := parseInt(in)
		if ok != want.ok || (ok && v != want.v) {
			t.Fatalf("parseInt(%q) = %d,%v want %d,%v", in, v, ok, want.v, want.ok)
		}
	}
}

// --- 合并采集脚本与分段(1 台 = 1 次 SSH 连接的核心) ---

func TestMetricsCollectScript(t *testing.T) {
	base := metricsCollectArgs(false, false)
	if len(base) != 3 || base[0] != "sh" || base[1] != "-c" {
		t.Fatalf("collect args should be sh -c script: %v", base)
	}
	script := base[2]
	for _, want := range []string{
		`cat /proc/loadavg 2>/dev/null || uptime`,
		`nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null`,
		`free -b 2>/dev/null`,
		`df -B1 2>/dev/null`,
		`df -k 2>/dev/null`,
		metricMarker + secLoadavg, metricMarker + secCores, metricMarker + secMemory,
		metricMarker + secDiskB, metricMarker + secDiskK, metricMarker + secEnd,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "dmidecode") {
		t.Fatalf("non-probe script should not contain dmidecode:\n%s", script)
	}
	// 非 GPU/NPU 机型脚本**绝不含** nvtop / npu-smi(老行为逐字不变)。
	if strings.Contains(script, "nvtop") || strings.Contains(script, "npu-smi") {
		t.Fatalf("non-gpu script should not contain nvtop/npu-smi:\n%s", script)
	}

	// 探测版:追加 dmidecode 段,其余不变。
	probe := metricsCollectArgs(true, false)
	if !strings.Contains(probe[2], `dmidecode -t 17 2>/dev/null`) ||
		!strings.Contains(probe[2], metricMarker+secPhysMem) {
		t.Fatalf("probe script missing dmidecode section:\n%s", probe[2])
	}
	if strings.Contains(probe[2], "nvtop") || strings.Contains(probe[2], "npu-smi") {
		t.Fatalf("probe-only script should not contain nvtop/npu-smi:\n%s", probe[2])
	}

	// GPU/NPU 版:追加 nvtop / npu-smi / nvidia-smi 三段(各带 timeout 兜底),且与 dmidecode 段互不干扰。
	gpuScript := metricsCollectArgs(false, true)[2]
	if !strings.Contains(gpuScript, metricMarker+secGpu) || !strings.Contains(gpuScript, `timeout 3 nvtop -s 2>/dev/null`) ||
		!strings.Contains(gpuScript, metricMarker+secNpu) || !strings.Contains(gpuScript, `timeout 3 npu-smi info 2>/dev/null`) ||
		!strings.Contains(gpuScript, metricMarker+secNvSmi) || !strings.Contains(gpuScript, `timeout 2 `+nvidiaSMIQuery+` 2>/dev/null`) {
		t.Fatalf("gpu script missing nvtop/npu-smi/nvidia-smi sections:\n%s", gpuScript)
	}
	if strings.Contains(gpuScript, "dmidecode") {
		t.Fatalf("gpu-only script should not contain dmidecode:\n%s", gpuScript)
	}
	both := metricsCollectArgs(true, true)[2]
	if !strings.Contains(both, "dmidecode") || !strings.Contains(both, "nvtop -s") {
		t.Fatalf("probe+gpu script should carry both sections:\n%s", both)
	}
}

func TestSplitMetricSections(t *testing.T) {
	out := metricMarker + secLoadavg + "\n0.42 0.35 0.30 1/234 5678\n" +
		metricMarker + secMemory + "\nMem: 1 2 3\nSwap: 0 0 0\n" +
		metricMarker + secCores + "\n" + // 空段(命令缺失的常态)
		metricMarker + secEnd + "\n"
	sections := splitMetricSections(out)
	if got := sections[secLoadavg]; got != "0.42 0.35 0.30 1/234 5678\n" {
		t.Fatalf("loadavg section = %q", got)
	}
	if got := sections[secMemory]; got != "Mem: 1 2 3\nSwap: 0 0 0\n" {
		t.Fatalf("memory section = %q", got)
	}
	if v, ok := sections[secCores]; !ok || v != "" {
		t.Fatalf("cores should be present-but-empty, got %q,%v", v, ok)
	}
	// 无标记的前导内容丢弃;空输出 → 空表。
	if s := splitMetricSections("junk\n" + metricMarker + secLoadavg + "\n1\n"); s[secLoadavg] != "1\n" {
		t.Fatalf("prefix junk should be dropped: %q", s[secLoadavg])
	}
	if len(splitMetricSections("")) != 0 {
		t.Fatalf("empty output should give empty map")
	}
}

// --- GPU 段解析(nvtop -s;多卡 + NVIDIA/AMD 字段差异)---

// nvidiaGPUSample 是 `nvtop -s` 的 NVIDIA 输出样例(两张卡,证明支持多卡;含 processes
// 明细 —— 本需求不展示进程,解析时应被忽略)。
const nvidiaGPUSample = `[
  {
    "device_name": "NVIDIA CMP 40HX",
    "gpu_clock": "300MHz",
    "mem_clock": "405MHz",
    "temp": "37C",
    "fan_speed": "36%",
    "power_draw": "13W",
    "gpu_util": "0%",
    "encode": "0%",
    "decode": "0%",
    "mem_util": "82%",
    "mem_total": "8589934592",
    "mem_used": "7120289792",
    "mem_free": "1469644800",
    "processes" : [
      {
        "pid": "1158",
        "cmdline": "./llama-server -m qwen3-reranker-8b-q4_k_m.gguf --port 11437 --reranking --ctx-size 4096 --host 0.0.0.0 -ub 2048",
        "kind": "compute",
        "user": "xufan",
        "gpu_usage": null,
        "gpu_mem_bytes_alloc": "6694109184",
        "gpu_mem_usage": "78%",
        "encode": null,
        "decode": null
      }
    ]
  },
  {
    "device_name": "NVIDIA CMP 40HX",
    "gpu_clock": "1560MHz",
    "mem_clock": "1000MHz",
    "temp": "61C",
    "fan_speed": "N/A",
    "power_draw": "95W",
    "gpu_util": "97%",
    "encode": "12%",
    "decode": "0%",
    "mem_util": "41%",
    "mem_total": "8589934592",
    "mem_used": "3520289792",
    "mem_free": "5069644800",
    "processes": []
  }
]`

// amdGPUSample 是 `nvtop -s` 的 AMD 输出样例:无 mem_total/mem_used/mem_free,也无
// encode/decode(这些字段在 DTO 里应为 null,显存退化到 mem_util 百分比)。
const amdGPUSample = `[
  {
    "device_name": "AMD Instinct MI60 / MI50",
    "gpu_clock": "926MHz",
    "mem_clock": "350MHz",
    "temp": "44C",
    "fan_speed": "14%",
    "power_draw": "19W",
    "gpu_util": "0%",
    "mem_util": "0%"
  }
]`

func TestParseNVTopNum(t *testing.T) {
	cases := map[string]struct {
		v  float64
		ok bool
	}{
		"926MHz": {926, true},
		"350MHz": {350, true},
		"44C":    {44, true},
		"14%":    {14, true},
		"19W":    {19, true},
		"0%":     {0, true},
		" 82% ":  {82, true},
		"N/A":    {0, false},
		"":       {0, false},
		"-1W":    {0, false},
		"MHz":    {0, false},
	}
	for in, want := range cases {
		v, ok := parseNVTopNum(in)
		if ok != want.ok || (ok && v != want.v) {
			t.Fatalf("parseNVTopNum(%q) = %v,%v want %v,%v", in, v, ok, want.v, want.ok)
		}
	}
}

func TestParseNVTopBytes(t *testing.T) {
	cases := map[string]struct {
		v  int64
		ok bool
	}{
		"8589934592":   {8589934592, true},
		"0":            {0, true},
		" 1469644800 ": {1469644800, true},
		"":             {0, false},
		"N/A":          {0, false},
		"8GiB":         {0, false},
		"-1":           {0, false},
	}
	for in, want := range cases {
		v, ok := parseNVTopBytes(in)
		if ok != want.ok || (ok && v != want.v) {
			t.Fatalf("parseNVTopBytes(%q) = %v,%v want %v,%v", in, v, ok, want.v, want.ok)
		}
	}
}

func TestGPUFromSections(t *testing.T) {
	// NVIDIA 双卡:多卡顺序即 index;显存字节与编解码均有值;processes 明细被忽略。
	m := gpuFromSections(map[string]string{secGpu: nvidiaGPUSample})
	if m == nil || len(m.Devices) != 2 {
		t.Fatalf("nvidia devices = %+v, want 2 cards", m)
	}
	d0, d1 := m.Devices[0], m.Devices[1]
	if d0.Index != 0 || d0.Name != "NVIDIA CMP 40HX" {
		t.Fatalf("card 0 identity wrong: %+v", d0)
	}
	if d0.GpuUtil == nil || *d0.GpuUtil != 0 || d0.MemUtil == nil || *d0.MemUtil != 82 {
		t.Fatalf("card 0 util wrong: %+v", d0)
	}
	if d0.MemTotalBytes == nil || *d0.MemTotalBytes != 8589934592 ||
		d0.MemUsedBytes == nil || *d0.MemUsedBytes != 7120289792 ||
		d0.MemFreeBytes == nil || *d0.MemFreeBytes != 1469644800 {
		t.Fatalf("card 0 memory wrong: %+v", d0)
	}
	if d0.TempC == nil || *d0.TempC != 37 || d0.FanSpeedPct == nil || *d0.FanSpeedPct != 36 ||
		d0.PowerDrawW == nil || *d0.PowerDrawW != 13 ||
		d0.GpuClockMHz == nil || *d0.GpuClockMHz != 300 || d0.MemClockMHz == nil || *d0.MemClockMHz != 405 {
		t.Fatalf("card 0 telemetry wrong: %+v", d0)
	}
	if d0.EncodeUtil == nil || *d0.EncodeUtil != 0 || d0.DecodeUtil == nil || *d0.DecodeUtil != 0 {
		t.Fatalf("card 0 codec wrong: %+v", d0)
	}
	if d1.Index != 1 || d1.GpuUtil == nil || *d1.GpuUtil != 97 {
		t.Fatalf("card 1 wrong: %+v", d1)
	}
	// "N/A" 的风扇 → 该字段 null,同一张卡的其它字段照常。
	if d1.FanSpeedPct != nil {
		t.Fatalf("card 1 fan should be null on N/A: %+v", d1.FanSpeedPct)
	}
	if d1.TempC == nil || *d1.TempC != 61 {
		t.Fatalf("card 1 temp wrong: %+v", d1)
	}

	// AMD 单卡:显存字节与编解码缺失 → null;mem_util 百分比兜底。
	amd := gpuFromSections(map[string]string{secGpu: amdGPUSample})
	if amd == nil || len(amd.Devices) != 1 {
		t.Fatalf("amd devices = %+v, want 1 card", amd)
	}
	a := amd.Devices[0]
	if a.Name != "AMD Instinct MI60 / MI50" || a.MemUtil == nil || *a.MemUtil != 0 {
		t.Fatalf("amd card wrong: %+v", a)
	}
	if a.MemTotalBytes != nil || a.MemUsedBytes != nil || a.MemFreeBytes != nil {
		t.Fatalf("amd has no memory bytes → all null: %+v", a)
	}
	if a.EncodeUtil != nil || a.DecodeUtil != nil {
		t.Fatalf("amd has no codec util → null: %+v", a)
	}
	if a.TempC == nil || *a.TempC != 44 || a.PowerDrawW == nil || *a.PowerDrawW != 19 {
		t.Fatalf("amd telemetry wrong: %+v", a)
	}

	// 前后夹带噪声文本仍能解析(回退到首个 [ 到末个 ] 的片段)。
	noisy := gpuFromSections(map[string]string{secGpu: "warning: no display\n" + amdGPUSample + "\nsome trailing note\n"})
	if noisy == nil || len(noisy.Devices) != 1 {
		t.Fatalf("noisy output should still parse: %+v", noisy)
	}

	// 进程 cmdline 里出现 `]`:整串解析路径不受影响(不靠括号猜边界)。
	bracket := `[{"device_name":"NVIDIA A100","gpu_util":"50%","processes":[{"cmdline":"python -c print([1,2])"}]}]`
	if got := gpuFromSections(map[string]string{secGpu: bracket}); got == nil || len(got.Devices) != 1 ||
		got.Devices[0].GpuUtil == nil || *got.Devices[0].GpuUtil != 50 {
		t.Fatalf("cmdline containing brackets should parse: %+v", got)
	}

	// 空段(未装 nvtop / 命令失败)/ 空数组 / 垃圾 → nil(该维度不可用,不报错)。
	for _, bad := range []string{"", "\n", "[]", "nvtop: command not found", "[not json]"} {
		if got := gpuFromSections(map[string]string{secGpu: bad}); got != nil {
			t.Fatalf("gpu section %q should degrade to nil, got %+v", bad, got)
		}
	}
	if gpuFromSections(map[string]string{}) != nil {
		t.Fatalf("missing gpu section should be nil")
	}
}

// --- 假远端机:按合并脚本回一份带 ##PW: 标记的完整 stdout ---

// fakeMetricsHost 是一台假远端机的各采集段内容(段空 = 该命令在远端缺失/失败 → 指标 null)。
// 回退逻辑(cat || uptime、nproc || getconf、df -B1 || df -k)在远端脚本里执行,假机给的
// 段内容即「回退后的最终产物」。
type fakeMetricsHost struct {
	loadavg string
	cores   string
	memory  string
	diskB   string
	diskK   string
	phys    string
	gpu     string
	npu     string
	nvsmi   string
}

// linuxFakeHost:全命令可用(真 Linux 形态)。df 列出所有文件系统:两块真实盘 +
// tmpfs/nfs/snap/docker 等伪文件系统(解析层应只保留真实盘)。
var linuxFakeHost = fakeMetricsHost{
	loadavg: "0.42 0.35 0.30 1/234 5678\n",
	cores:   "8\n",
	memory:  "              total        used        free\nMem:    17179869184  4123456789  1000000000\n",
	diskB: "Filesystem      1B-blocks         Used    Available Use% Mounted on\n" +
		"/dev/sda1   494384795648  123456789012  370927006636  25% /\n" +
		"tmpfs         4136650752       1234567     4135416185   1% /dev/shm\n" +
		"/dev/sdb1  2000000000000 1000000000000 1000000000000  50% /data\n" +
		"192.168.1.100:/export  999999999999  1  999999999998  1% /mnt/nfs\n" +
		"/dev/loop0       99999999     1     99999998  1% /snap/core20/1974\n",
}

// gpuFakeHost:同 linuxFakeHost,但装了 nvtop 并能回显卡 JSON(两张 NVIDIA 卡)。
var gpuFakeHost = func() fakeMetricsHost {
	h := linuxFakeHost
	h.gpu = nvidiaGPUSample + "\n"
	return h
}()

// fakeMetricsStdout 把假机段内容拼成合并脚本输出。dmidecode / nvtop 段仅当脚本带上对应
// 命令时才输出,与真脚本行为一致(非 GPU 机型脚本不含 nvtop → 不出 GPU 段);end 标记收尾
// (脚本恒 0 退出)。
func fakeMetricsStdout(script string, h fakeMetricsHost) string {
	var b strings.Builder
	sec := func(name, content string) {
		b.WriteString(metricMarker)
		b.WriteString(name)
		b.WriteString("\n")
		b.WriteString(content)
	}
	sec(secLoadavg, h.loadavg)
	sec(secCores, h.cores)
	sec(secMemory, h.memory)
	sec(secDiskB, h.diskB)
	sec(secDiskK, h.diskK)
	if strings.Contains(script, "dmidecode") {
		sec(secPhysMem, h.phys)
	}
	if strings.Contains(script, "nvtop") {
		sec(secGpu, h.gpu)
	}
	if strings.Contains(script, "npu-smi") {
		sec(secNpu, h.npu)
	}
	if strings.Contains(script, "nvidia-smi") {
		sec(secNvSmi, h.nvsmi)
	}
	b.WriteString(metricMarker + secEnd + "\n")
	return b.String()
}

// scriptFakeExec 造 ExecResult:合并采集命令(sh -c)→ 假机输出;其它命令 → 127。
func scriptFakeExec(cmd []string, h fakeMetricsHost) *target.ExecResult {
	if len(cmd) == 3 && cmd[0] == "sh" && cmd[1] == "-c" {
		return &target.ExecResult{Stdout: fakeMetricsStdout(cmd[2], h), ExitCode: 0}
	}
	return &target.ExecResult{Stderr: "command not found", ExitCode: 127}
}

type cmdDialer struct {
	// fn 按命令(合并采集即 sh -c 脚本)路由 stdout / exitCode。
	fn func(cmd []string) (*target.ExecResult, error)
}

func (d cmdDialer) Run(_ context.Context, _ string, _ target.SSHConfig, cmd []string) (*target.ExecResult, error) {
	return d.fn(cmd)
}

func (d cmdDialer) RunStream(_ context.Context, _ string, _ target.SSHConfig, _ []string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func (d cmdDialer) RunInteractive(_ context.Context, _ string, _ target.SSHConfig, _ []string) (target.Session, error) {
	return nil, nil
}

func (d cmdDialer) RunWithStdin(_ context.Context, _ string, _ target.SSHConfig, cmd []string, _ io.Reader) (*target.ExecResult, error) {
	return d.fn(cmd)
}

// linuxLikeDialer 模拟一台 Linux 服务器:loadavg/nproc/free/df 全可回显。
func linuxLikeDialer() cmdDialer {
	return cmdDialer{fn: func(cmd []string) (*target.ExecResult, error) {
		return scriptFakeExec(cmd, linuxFakeHost), nil
	}}
}

// macLikeDialer 模拟 macOS:无 /proc/loadavg(uptime 回退)、无 nproc(getconf 回退)、
// 无 free(memory null)、df -B1 不识别(df -k 回退)—— 段内容即脚本回退后的产物。
// df -k 同样列所有文件系统:含 autofs 的 0 块 map 行(应被过滤)。
func macLikeDialer() cmdDialer {
	h := fakeMetricsHost{
		loadavg: "12:00  up 5 days, load averages: 1.23 1.10 1.05\n",
		cores:   "10\n",
		diskK: "Filesystem 1024-blocks Used Available Capacity Mounted on\n" +
			"/dev/disk1 1000000 400000 600000 40% /\n" +
			"map auto_home 0 0 0 100% /System/Volumes/home\n",
	}
	return cmdDialer{fn: func(cmd []string) (*target.ExecResult, error) {
		return scriptFakeExec(cmd, h), nil
	}}
}

// resetMetricsCacheForTest 清包级全局缓存(快照 + dmidecode 探测),保证用例互不串扰。
func resetMetricsCacheForTest(t *testing.T) {
	t.Helper()
	resetMetricsSnapshotCache()
	physMemMu.Lock()
	physMemCache = map[string]physMemEntry{}
	physMemMu.Unlock()
	t.Cleanup(resetMetricsSnapshotCache)
}

// newMetricsTestService 造真 target.Service(内存库 + 假拨号器 + 真保险库凭据)并登记一台
// 服务器,返回 (svc, noVaultSvc, serverID):noVaultSvc 同库但保险库未配,专测定位类错误。
func newMetricsTestService(t *testing.T, dialer target.SSHDialer) (svc, noVaultSvc target.Service, id string) {
	t.Helper()
	st := testStoreAuth(t)
	v := vault.New(st.DB, testMasterKey())
	svc = target.New(st.DB, v, dialer)
	cred, err := v.Create(vault.CreateInput{Name: "ssh", Type: vault.TypeSSHKey, Secret: "pw"})
	if err != nil {
		t.Fatalf("create credential: %v", err)
	}
	srv, err := svc.Create(context.Background(), target.CreateInput{
		Name: "m1", Host: "127.0.0.1", User: "root", CredentialID: cred.ID,
	})
	if err != nil {
		t.Fatalf("create server: %v", err)
	}
	noVaultSvc = target.New(st.DB, nil, dialer)
	return svc, noVaultSvc, srv.ID
}

// --- HTTP 端点集成测试(经真 router + 认证;冷启动路径) ---

func TestServerMetricsLinux(t *testing.T) {
	resetMetricsCacheForTest(t)
	srv, client, csrf := setupServerAPI(t, linuxLikeDialer())
	credID := newSSHCredAPI(t, client, srv.URL, csrf, "pw")
	id := createServerAPI(t, client, srv.URL, csrf, credID)

	resp, _ := client.Get(srv.URL + "/api/servers/" + id + "/metrics")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, raw)
	}
	var out serverMetricsDTO
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v: %s", err, raw)
	}
	if !out.Reachable {
		t.Fatalf("want reachable true: %+v", out)
	}
	if out.CPU == nil || out.CPU.Loadavg1 == nil || *out.CPU.Loadavg1 != 0.42 {
		t.Fatalf("cpu loadavg wrong: %+v", out.CPU)
	}
	if out.CPU.Cores == nil || *out.CPU.Cores != 8 {
		t.Fatalf("cores wrong: %+v", out.CPU)
	}
	if out.Memory == nil || out.Memory.TotalBytes != 17179869184 || out.Memory.UsedBytes != 4123456789 {
		t.Fatalf("memory wrong: %+v", out.Memory)
	}
	if out.Disk == nil || out.Disk.Path != "/" || out.Disk.TotalBytes != 494384795648 || out.Disk.UsedBytes != 123456789012 {
		t.Fatalf("disk wrong: %+v", out.Disk)
	}
	// 多盘:两块真实盘按 df 顺序;tmpfs/nfs/snap 等伪文件系统被过滤。
	if len(out.Disks) != 2 {
		t.Fatalf("disks should list real disks only: %+v", out.Disks)
	}
	if out.Disks[0].Path != "/" || out.Disks[0].TotalBytes != 494384795648 {
		t.Fatalf("disks[0] wrong: %+v", out.Disks[0])
	}
	if out.Disks[1].Path != "/data" || out.Disks[1].TotalBytes != 2000000000000 || out.Disks[1].UsedBytes != 1000000000000 {
		t.Fatalf("disks[1] wrong: %+v", out.Disks[1])
	}
	if out.CollectedAt == "" {
		t.Fatalf("collectedAt empty")
	}
}

// createServerAPIGPU 同 createServerAPI(登记一台 127.0.0.1 的服务器),但带 gpu 开关。
func createServerAPIGPU(t *testing.T, client *http.Client, srvURL, csrf, credID string, gpu bool) string {
	t.Helper()
	body := `{"name":"gpu1","host":"127.0.0.1","port":22,"user":"deploy","credentialId":"` + credID + `","gpu":` + strconv.FormatBool(gpu) + `}`
	resp := doJSON(t, client, http.MethodPost, srvURL+"/api/servers", csrf, body)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var s map[string]any
	_ = json.Unmarshal(raw, &s)
	id, _ := s["id"].(string)
	if id == "" {
		t.Fatalf("create server failed: %s", raw)
	}
	if s["gpu"] != gpu {
		t.Fatalf("create 响应 gpu = %v, want %v: %s", s["gpu"], gpu, raw)
	}
	return id
}

// TestServerMetricsGPU 验证 GPU 机型的显卡段采集与非 GPU 机型的不采集。
// 假机只在脚本含 nvtop 时回 GPU 段,故「非 GPU 机型 gpu == nil」同时证明其脚本没跑 nvtop。
func TestServerMetricsGPU(t *testing.T) {
	resetMetricsCacheForTest(t)
	srv, client, csrf := setupServerAPI(t, cmdDialer{fn: func(cmd []string) (*target.ExecResult, error) {
		return scriptFakeExec(cmd, gpuFakeHost), nil
	}})
	credID := newSSHCredAPI(t, client, srv.URL, csrf, "pw")
	gpuID := createServerAPIGPU(t, client, srv.URL, csrf, credID, true)
	plainID := createServerAPI(t, client, srv.URL, csrf, credID)

	// GPU 机型:CPU/内存/磁盘照常 + gpu 两卡解析成功。
	resp, _ := client.Get(srv.URL + "/api/servers/" + gpuID + "/metrics")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, raw)
	}
	var out serverMetricsDTO
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v: %s", err, raw)
	}
	if !out.Reachable || out.CPU == nil || out.Disk == nil {
		t.Fatalf("base metrics should stay intact: %+v", out)
	}
	if out.GPU == nil || len(out.GPU.Devices) != 2 || out.GPU.Kind != "gpu" {
		t.Fatalf("gpu metrics missing or wrong kind: %+v", out.GPU)
	}
	dev := out.GPU.Devices[1]
	if dev.Index != 1 || dev.GpuUtil == nil || *dev.GpuUtil != 97 ||
		dev.MemTotalBytes == nil || *dev.MemTotalBytes != 8589934592 {
		t.Fatalf("gpu card wrong: %+v", dev)
	}

	// 非 GPU 机型:不拼 nvtop 段 → gpu null(其余指标照常)。
	resp2, _ := client.Get(srv.URL + "/api/servers/" + plainID + "/metrics")
	raw2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	var out2 serverMetricsDTO
	if err := json.Unmarshal(raw2, &out2); err != nil {
		t.Fatalf("unmarshal: %v: %s", err, raw2)
	}
	if !out2.Reachable || out2.CPU == nil {
		t.Fatalf("plain host metrics should stay intact: %+v", out2)
	}
	if out2.GPU != nil {
		t.Fatalf("non-gpu server must not collect gpu metrics: %+v", out2.GPU)
	}
}

// npuSMIRealSample 取自华为昇腾 910B4 服务器(Server10)的真实 `npu-smi info` 输出片段
// (截取前两张卡 + 末尾进程表,验证进程区行不会被误解析为设备)。
const npuSMIRealSample = `+------------------------------------------------------------------------------------------------------------------+
| npu-smi 26.2.rc1                            Version: 26.2.rc1                                                    |
+---------------------------+---------------+----------------------------------------------------------------------+
| NPU   Name                | Health        | Power(W)             Temp(C)                 Hugepages-Usage(page)   |
| Chip                      | Bus-Id        | AICore(%)            Memory-Usage(MB)        HBM-Usage(MB)           |
+===========================+===============+======================================================================+
| 0     910B4               | OK            | 88.2                 37                      0    / 0                |
| 0                         | 0000:C1:00.0  | 0                    0    / 0                2894 / 32768            |
+===========================+===============+======================================================================+
| 1     910B4               | OK            | 86.4                 36                      0    / 0                |
| 0                         | 0000:C2:00.0  | 42                   512  / 65536          2659 / 32768            |
+===========================+===============+======================================================================+
+---------------------------+---------------+----------------------------------------------------------------------+
| NPU     Chip              | Process id    | Process name       | Process memory(MB)    | Process id in container |
+===========================+===============+======================================================================+
| 0     0                   | 123456        | python3            | 1024                  | 123456                  |
| No running processes found in NPU 1                                                                              |
+===========================+===============+======================================================================+
`

func TestNPUFromSections(t *testing.T) {
	m := gpuFromSections(map[string]string{secNpu: npuSMIRealSample})
	if m == nil || m.Kind != "npu" || len(m.Devices) != 2 {
		t.Fatalf("want 2 NPU devices with kind=npu, got %+v", m)
	}
	d0 := m.Devices[0]
	if d0.Index != 0 || d0.Name != "Ascend 910B4" {
		t.Fatalf("device0 identity wrong: %+v", d0)
	}
	if d0.GpuUtil == nil || *d0.GpuUtil != 0 || d0.TempC == nil || *d0.TempC != 37 ||
		d0.PowerDrawW == nil || *d0.PowerDrawW != 88.2 {
		t.Fatalf("device0 util/temp/power wrong: %+v", d0)
	}
	// 显存优先取 HBM(2894/32768 MB),而非全 0 的 Memory-Usage 列。
	wantTotal := int64(32768) * npuMBBytes
	wantUsed := int64(2894) * npuMBBytes
	if d0.MemTotalBytes == nil || *d0.MemTotalBytes != wantTotal ||
		d0.MemUsedBytes == nil || *d0.MemUsedBytes != wantUsed ||
		d0.MemFreeBytes == nil || *d0.MemFreeBytes != wantTotal-wantUsed ||
		d0.MemUtil == nil || *d0.MemUtil < 8.83 || *d0.MemUtil > 8.84 {
		t.Fatalf("device0 HBM memory wrong: %+v", d0)
	}
	if d0.FanSpeedPct != nil || d0.GpuClockMHz != nil || d0.EncodeUtil != nil {
		t.Fatalf("unsupported NPU fields must stay nil: %+v", d0)
	}
	d1 := m.Devices[1]
	if d1.GpuUtil == nil || *d1.GpuUtil != 42 || d1.MemUsedBytes == nil || *d1.MemUsedBytes != int64(2659)*npuMBBytes {
		t.Fatalf("device1 should use HBM and AICore=42 (not Memory-Usage): %+v", d1)
	}

	// nvtop 段有效时优先 nvtop,忽略 npu 段。
	both := gpuFromSections(map[string]string{secGpu: nvidiaGPUSample, secNpu: npuSMIRealSample})
	if both == nil || both.Kind != "gpu" || len(both.Devices) != 2 {
		t.Fatalf("nvtop must take precedence over npu-smi: %+v", both)
	}
	// nvtop 段存在但无卡("[]")时同样回退 npu-smi。
	fallback := gpuFromSections(map[string]string{secGpu: "[]", secNpu: npuSMIRealSample})
	if fallback == nil || fallback.Kind != "npu" || len(fallback.Devices) != 2 {
		t.Fatalf("should fall back to npu-smi when nvtop returns []: %+v", fallback)
	}
	// 高负载显存达到 5 位数时固定列宽会挤掉斜杠前的空格(`32139/ 32768`,Server10 实测触发过整批解析为 nil)。
	squeezed := strings.Replace(npuSMIRealSample,
		`0                    0    / 0                2894 / 32768`,
		`0                    0    / 0                32139/ 32768`, 1)
	ms := gpuFromSections(map[string]string{secNpu: squeezed})
	if ms == nil || len(ms.Devices) != 2 || ms.Devices[0].MemUsedBytes == nil ||
		*ms.Devices[0].MemUsedBytes != int64(32139)*npuMBBytes {
		t.Fatalf("should parse squeezed HBM column without space before slash: %+v", ms)
	}

	// 空 / 纯进程表 / 乱文本 → nil。
	for _, bad := range []string{"", "   \n", "| NPU   Name | Health | Power |\n| Chip | Bus-Id | AICore(%) |"} {
		if got := gpuFromSections(map[string]string{secNpu: bad}); got != nil {
			t.Fatalf("bad npu section %q should give nil, got %+v", bad, got)
		}
	}
}

// 型号含空格(如 `Atlas 300I Duo`)时不能被截断成首词;已带系列名的型号不再补 Ascend 前缀。
func TestNPUHeadRowDeviceNameWithSpaces(t *testing.T) {
	cells := splitNPURow("| 0     Atlas 300I Duo      | OK            | 45.0                 40                      0    / 0                |")
	name, power, temp, powerOK, tempOK, ok := npuHeadRow(cells)
	if !ok || name != "Atlas 300I Duo" || !powerOK || power != 45 || !tempOK || temp != 40 {
		t.Fatalf("head row parse wrong: name=%q power=%v/%v temp=%v/%v ok=%v", name, power, powerOK, temp, tempOK, ok)
	}
	// 纯型号仍补厂商前缀。
	if name, _, _, _, _, ok := npuHeadRow(splitNPURow("| 1     910B4      | OK | 88.2   37   0 / 0 |")); !ok || name != "Ascend 910B4" {
		t.Fatalf("numeric model should be prefixed with Ascend, got %q ok=%v", name, ok)
	}
}

// nvidiaSMISample 取自 comfyui01 的真实 `nvidia-smi --query-gpu=...` 输出(单卡 RTX 2080 Ti)
// 加一张数据中心卡(风扇 N/A)验证多卡与缺项降级。
const nvidiaSMISample = `NVIDIA GeForce RTX 2080 Ti, 0, 22528, 160, 21841, 27, 28, 6.27, 300, 405, 0, 0
NVIDIA A100-SXM4-80GB, 97, 81920, 71202, 10718, 61, [N/A], 95.50, 1560, 1215, 12, 0
`

func TestNvidiaSMIFromSections(t *testing.T) {
	// 旧版 nvtop 不支持 -s(段空)+ 无 npu → 回退 nvidia-smi 成功。
	m := gpuFromSections(map[string]string{secGpu: "", secNpu: "", secNvSmi: nvidiaSMISample})
	if m == nil || m.Kind != "gpu" || len(m.Devices) != 2 {
		t.Fatalf("want 2 GPU devices from nvidia-smi, got %+v", m)
	}
	d0 := m.Devices[0]
	mib := int64(1024 * 1024)
	if d0.Index != 0 || d0.Name != "NVIDIA GeForce RTX 2080 Ti" ||
		d0.GpuUtil == nil || *d0.GpuUtil != 0 ||
		d0.MemTotalBytes == nil || *d0.MemTotalBytes != 22528*mib ||
		d0.MemUsedBytes == nil || *d0.MemUsedBytes != 160*mib ||
		d0.MemFreeBytes == nil || *d0.MemFreeBytes != 21841*mib ||
		d0.TempC == nil || *d0.TempC != 27 ||
		d0.FanSpeedPct == nil || *d0.FanSpeedPct != 28 ||
		d0.PowerDrawW == nil || *d0.PowerDrawW != 6.27 ||
		d0.GpuClockMHz == nil || *d0.GpuClockMHz != 300 ||
		d0.MemClockMHz == nil || *d0.MemClockMHz != 405 ||
		d0.EncodeUtil == nil || *d0.EncodeUtil != 0 ||
		d0.DecodeUtil == nil || *d0.DecodeUtil != 0 {
		t.Fatalf("device0 fields wrong: %+v", d0)
	}
	if d0.MemUtil == nil || *d0.MemUtil < 0.70 || *d0.MemUtil > 0.72 {
		t.Fatalf("device0 memUtil should be computed from used/total: %v", d0.MemUtil)
	}
	d1 := m.Devices[1]
	if d1.GpuUtil == nil || *d1.GpuUtil != 97 || d1.FanSpeedPct != nil ||
		d1.PowerDrawW == nil || *d1.PowerDrawW != 95.5 ||
		d1.EncodeUtil == nil || *d1.EncodeUtil != 12 {
		t.Fatalf("device1 fields wrong (fan should be null for [N/A]): %+v", d1)
	}

	// 优先级:nvtop > npu-smi > nvidia-smi。
	if got := gpuFromSections(map[string]string{
		secGpu: nvidiaGPUSample, secNpu: npuSMIRealSample, secNvSmi: nvidiaSMISample,
	}); got == nil || got.Kind != "gpu" || len(got.Devices) != 2 || got.Devices[0].Name != "NVIDIA CMP 40HX" {
		t.Fatalf("nvtop must win over npu/nvidia-smi: %+v", got)
	}
	if got := gpuFromSections(map[string]string{
		secGpu: "Unhandled error in getopt missing argument", secNpu: npuSMIRealSample, secNvSmi: nvidiaSMISample,
	}); got == nil || got.Kind != "npu" || len(got.Devices) != 2 {
		t.Fatalf("npu-smi should win over nvidia-smi: %+v", got)
	}
	// 空 / 报错文本 / 非 CSV 行 → nil。
	for _, bad := range []string{"", "  \n", "NVIDIA-SMI has failed because it couldn't communicate with the NVIDIA driver.\n"} {
		if got := gpuFromSections(map[string]string{secNvSmi: bad}); got != nil {
			t.Fatalf("bad nvidiasmi section %q should give nil, got %+v", bad, got)
		}
	}
}

func TestServerMetricsNPU(t *testing.T) {
	resetMetricsCacheForTest(t)
	h := linuxFakeHost
	h.npu = npuSMIRealSample
	srv, client, csrf := setupServerAPI(t, cmdDialer{fn: func(cmd []string) (*target.ExecResult, error) {
		return scriptFakeExec(cmd, h), nil
	}})
	credID := newSSHCredAPI(t, client, srv.URL, csrf, "pw")
	npuID := createServerAPIGPU(t, client, srv.URL, csrf, credID, true)
	plainID := createServerAPI(t, client, srv.URL, csrf, credID)

	resp, _ := client.Get(srv.URL + "/api/servers/" + npuID + "/metrics")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var out serverMetricsDTO
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !out.Reachable || out.GPU == nil || out.GPU.Kind != "npu" || len(out.GPU.Devices) != 2 {
		t.Fatalf("NPU metrics missing: %+v", out)
	}

	resp2, _ := client.Get(srv.URL + "/api/servers/" + plainID + "/metrics")
	raw2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	var out2 serverMetricsDTO
	_ = json.Unmarshal(raw2, &out2)
	if out2.GPU != nil {
		t.Fatalf("non-gpu server must not run npu-smi: %+v", out2.GPU)
	}
}

func TestServerMetricsMacFallback(t *testing.T) {
	resetMetricsCacheForTest(t)
	srv, client, csrf := setupServerAPI(t, macLikeDialer())
	credID := newSSHCredAPI(t, client, srv.URL, csrf, "pw")
	id := createServerAPI(t, client, srv.URL, csrf, credID)

	resp, _ := client.Get(srv.URL + "/api/servers/" + id + "/metrics")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, raw)
	}
	var out serverMetricsDTO
	_ = json.Unmarshal(raw, &out)
	if !out.Reachable {
		t.Fatalf("want reachable true: %+v", out)
	}
	// loadavg via uptime fallback
	if out.CPU == nil || out.CPU.Loadavg1 == nil || *out.CPU.Loadavg1 != 1.23 {
		t.Fatalf("cpu loadavg fallback wrong: %+v", out.CPU)
	}
	// cores via getconf fallback
	if out.CPU.Cores == nil || *out.CPU.Cores != 10 {
		t.Fatalf("cores fallback wrong: %+v", out.CPU)
	}
	// free missing → memory null (AC: 该指标 null 不报错)
	if out.Memory != nil {
		t.Fatalf("memory should be null on macOS: %+v", out.Memory)
	}
	// df -k fallback
	if out.Disk == nil || out.Disk.TotalBytes != 1000000*1024 || out.Disk.UsedBytes != 400000*1024 {
		t.Fatalf("disk fallback wrong: %+v", out.Disk)
	}
	// autofs 的 0 块 map 行被过滤,只剩真实卷。
	if len(out.Disks) != 1 || out.Disks[0].Path != "/" {
		t.Fatalf("mac disks wrong: %+v", out.Disks)
	}
}

func TestServerMetricsUnreachableNot500(t *testing.T) {
	// dialer 返回不可达错误 → reachable:false + 人读 error,200 不 500。
	dialer := cmdDialer{fn: func(_ []string) (*target.ExecResult, error) {
		return nil, target.ErrUnreachable
	}}
	resetMetricsCacheForTest(t)
	srv, client, csrf := setupServerAPI(t, dialer)
	credID := newSSHCredAPI(t, client, srv.URL, csrf, "pw")
	id := createServerAPI(t, client, srv.URL, csrf, credID)

	resp, _ := client.Get(srv.URL + "/api/servers/" + id + "/metrics")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (not 500): %s", resp.StatusCode, raw)
	}
	var out serverMetricsDTO
	_ = json.Unmarshal(raw, &out)
	if out.Reachable {
		t.Fatalf("want reachable false")
	}
	if out.Error == "" {
		t.Fatalf("want human error")
	}
	if out.CPU != nil || out.Memory != nil || out.Disk != nil {
		t.Fatalf("metrics should be null when unreachable: %+v", out)
	}
}

func TestServerMetricsNotFound(t *testing.T) {
	resetMetricsCacheForTest(t)
	srv, client, csrf := setupServerAPI(t, linuxLikeDialer())
	_ = csrf
	resp, _ := client.Get(srv.URL + "/api/servers/does-not-exist/metrics")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", resp.StatusCode, raw)
	}
}

func TestServerMetricsRequiresAuth(t *testing.T) {
	resetMetricsCacheForTest(t)
	srv, _, _ := setupServerAPI(t, linuxLikeDialer())
	// 不带 session 的裸客户端。
	bare := &http.Client{}
	resp, _ := bare.Get(srv.URL + "/api/servers/x/metrics")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("metrics status = %d, want 401: %s", resp.StatusCode, raw)
	}
	resp2, _ := bare.Get(srv.URL + "/api/servers/metrics")
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("batch metrics status = %d, want 401", resp2.StatusCode)
	}
}

func TestAllServerMetricsBatchIndependent(t *testing.T) {
	// 批量端点逐台独立:可回显的 Linux 正常,失败仅落在该台(不 500、不连累其它台)。
	resetMetricsCacheForTest(t)
	srv, client, csrf := setupServerAPI(t, linuxLikeDialer())
	credID := newSSHCredAPI(t, client, srv.URL, csrf, "pw")
	_ = createServerAPI(t, client, srv.URL, csrf, credID) // s1 (host 127.0.0.1)

	resp, _ := client.Get(srv.URL + "/api/servers/metrics")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("batch status = %d, want 200: %s", resp.StatusCode, raw)
	}
	var body struct {
		Items []serverMetricsDTO `json:"items"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal: %v: %s", err, raw)
	}
	if len(body.Items) != 1 {
		t.Fatalf("want 1 item, got %d", len(body.Items))
	}
	if !body.Items[0].Reachable || body.Items[0].Disk == nil {
		t.Fatalf("item should be reachable with disk: %+v", body.Items[0])
	}
}

// --- 快照缓存(stale-while-revalidate,单飞)单测 ---

func TestSnapshotServerMetricsCache(t *testing.T) {
	resetMetricsCacheForTest(t)

	// 可注入时钟:TTL 过期路径不靠真实睡眠。用原子变量 —— 后台刷新 goroutine 也会读时钟。
	base := time.Unix(1_700_000_000, 0)
	var nowNano atomic.Int64
	nowNano.Store(base.UnixNano())
	metricsNow = func() time.Time { return time.Unix(0, nowNano.Load()) }
	t.Cleanup(func() { metricsNow = time.Now })

	var calls atomic.Int32
	dialer := cmdDialer{fn: func(cmd []string) (*target.ExecResult, error) {
		calls.Add(1)
		return scriptFakeExec(cmd, linuxFakeHost), nil
	}}
	svc, _, id := newMetricsTestService(t, dialer)
	ctx := context.Background()

	// 冷启动:同步采集一次。
	dto, err := snapshotServerMetrics(ctx, svc, id)
	if err != nil || !dto.Reachable {
		t.Fatalf("cold collect: err=%v reachable=%v error=%q", err, dto.Reachable, dto.Error)
	}
	if calls.Load() != 1 {
		t.Fatalf("cold collect should SSH once, got %d", calls.Load())
	}

	// TTL 内:命中缓存,0 SSH。
	if _, err := snapshotServerMetrics(ctx, svc, id); err != nil {
		t.Fatalf("warm hit: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("warm hit should not SSH, got %d calls", calls.Load())
	}

	// 过期:立即回旧值 + 后台单飞刷新(等钩子确认完成)。
	refreshDone := make(chan struct{}, 8)
	metricsRefreshed = func() { refreshDone <- struct{}{} }
	t.Cleanup(func() { metricsRefreshed = nil })
	nowNano.Store(base.Add(11 * time.Second).UnixNano())
	if _, err := snapshotServerMetrics(ctx, svc, id); err != nil {
		t.Fatalf("stale serve: %v", err)
	}
	select {
	case <-refreshDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("background refresh did not finish in time")
	}
	if calls.Load() != 2 {
		t.Fatalf("stale should trigger exactly one background refresh, got %d calls", calls.Load())
	}

	// 刷新后再次过期:两次(并发)请求只触发一次刷新 —— 单飞。
	nowNano.Store(nowNano.Load() + (11 * time.Second).Nanoseconds())
	_, _ = snapshotServerMetrics(ctx, svc, id)
	_, _ = snapshotServerMetrics(ctx, svc, id)
	select {
	case <-refreshDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("single-flight refresh did not finish")
	}
	// 不该有多余的第二次刷新。
	select {
	case <-refreshDone:
		t.Fatalf("single-flight violated: more than one refresh")
	case <-time.After(200 * time.Millisecond):
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 SSH calls total, got %d", calls.Load())
	}
}

func TestSnapshotServerMetricsLocateErrorNotCached(t *testing.T) {
	resetMetricsCacheForTest(t)
	// 保险库未配(vault=nil)→ 定位类错误:每次冷启动同步返回、不入缓存 ——
	// 这样单台端点能持续把该错误映射为 503,而不是吃过期的 200。
	_, noVault, id := newMetricsTestService(t, linuxLikeDialer())
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := snapshotServerMetrics(ctx, noVault, id); !errors.Is(err, target.ErrVaultUnconfigured) {
			t.Fatalf("call %d: want ErrVaultUnconfigured, got %v", i, err)
		}
	}
	metricsSnapMu.Lock()
	n := len(metricsSnapshots)
	metricsSnapMu.Unlock()
	if n != 0 {
		t.Fatalf("locate error should not be cached, %d entries", n)
	}
}

// --- 本机(控制节点)指标:同款脚本、本地执行 ---

// withLocalMetricsRun 注入本机采集执行器(不依赖真 sh),测毕自动还原。
func withLocalMetricsRun(t *testing.T, fn func(context.Context, []string) (string, error)) {
	t.Helper()
	old := localMetricsRun
	localMetricsRun = fn
	t.Cleanup(func() { localMetricsRun = old })
}

// TestCollectLocalMetrics 本机采集:与远程同款脚本(纯静态、最小子集),本地执行后逐段解析。
func TestCollectLocalMetrics(t *testing.T) {
	var gotArgs []string
	withLocalMetricsRun(t, func(_ context.Context, args []string) (string, error) {
		gotArgs = args
		return fakeMetricsStdout(args[2], linuxFakeHost), nil
	})

	out := collectLocalMetrics(context.Background())
	if !out.Reachable || out.Error != "" {
		t.Fatalf("want reachable, no error: %+v", out)
	}
	if out.ServerID != localHostServerID {
		t.Fatalf("serverId = %q, want %q", out.ServerID, localHostServerID)
	}
	if out.CollectedAt == "" {
		t.Fatalf("collectedAt should be set")
	}
	if out.CPU == nil || out.CPU.Loadavg1 == nil || *out.CPU.Loadavg1 != 0.42 {
		t.Fatalf("cpu loadavg wrong: %+v", out.CPU)
	}
	if out.CPU.Cores == nil || *out.CPU.Cores != 8 {
		t.Fatalf("cpu cores wrong: %+v", out.CPU)
	}
	if out.Memory == nil || out.Memory.TotalBytes != 17179869184 {
		t.Fatalf("memory wrong: %+v", out.Memory)
	}
	if out.Disk == nil || out.Disk.TotalBytes != 494384795648 {
		t.Fatalf("disk wrong: %+v", out.Disk)
	}
	// 本机不采集 GPU / 物理内存(无 GPU 登记开关,取最小子集)。
	if out.GPU != nil {
		t.Fatalf("local metrics must not collect gpu: %+v", out.GPU)
	}
	if out.Memory.PhysicalTotalBytes != 0 {
		t.Fatalf("local metrics must not probe physical memory: %+v", out.Memory)
	}
	// 脚本形态:`sh -c <静态脚本>`,且不含 dmidecode / nvtop 段。
	if len(gotArgs) != 3 || gotArgs[0] != "sh" || gotArgs[1] != "-c" {
		t.Fatalf("local command should be sh -c <script>, got %v", gotArgs)
	}
	if strings.Contains(gotArgs[2], "dmidecode") || strings.Contains(gotArgs[2], "nvtop") {
		t.Fatalf("local script must stay minimal (no dmidecode/nvtop): %s", gotArgs[2])
	}
}

// TestCollectLocalMetricsUnavailable 本机命令无法启动(如 Windows 无 sh)→ reachable:false + 人读错误,
// 各指标 null(不 500、不 panic)。
func TestCollectLocalMetricsUnavailable(t *testing.T) {
	withLocalMetricsRun(t, func(_ context.Context, _ []string) (string, error) {
		return "", exec.ErrNotFound
	})

	out := collectLocalMetrics(context.Background())
	if out.Reachable {
		t.Fatalf("want unreachable: %+v", out)
	}
	if out.Error == "" {
		t.Fatalf("want human error")
	}
	if out.CPU != nil || out.Memory != nil || out.Disk != nil {
		t.Fatalf("metrics should be null when unavailable: %+v", out)
	}
}

// TestHumanLocalMetricsError 三种失败形态映射为人读文案。
func TestHumanLocalMetricsError(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "本机采集超时"},
		{exec.ErrNotFound, "本机不可用:缺少 sh 命令(仅支持类 Unix 控制节点)"},
		{errors.New("boom"), "本机采集失败:无法执行采集命令"},
	}
	for _, c := range cases {
		if got := humanLocalMetricsError(c.err); got != c.want {
			t.Fatalf("humanLocalMetricsError(%v) = %q want %q", c.err, got, c.want)
		}
	}
}

// TestLocalMetricsEndpoint HTTP 契约:认证可访问、返回本机 DTO;未认证 → 401。
func TestLocalMetricsEndpoint(t *testing.T) {
	withLocalMetricsRun(t, func(_ context.Context, args []string) (string, error) {
		return fakeMetricsStdout(args[2], linuxFakeHost), nil
	})
	srv, client, _ := setupServerAPI(t, linuxLikeDialer())

	resp, _ := client.Get(srv.URL + "/api/system/metrics")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, raw)
	}
	var out serverMetricsDTO
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v: %s", err, raw)
	}
	if out.ServerID != localHostServerID || !out.Reachable || out.CPU == nil || out.Disk == nil {
		t.Fatalf("local metrics contract wrong: %+v", out)
	}

	// 未认证 → 401(与其余 /api 一致)。
	bare := &http.Client{}
	resp2, _ := bare.Get(srv.URL + "/api/system/metrics")
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", resp2.StatusCode)
	}
}
