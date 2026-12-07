// diskadmin_test.go — 离线单测:fake Runner 注入(不触网),覆盖拓扑解析/保护标记、
// 各操作守卫(解锁闸门/系统盘/挂载态/确认文本)与命令构造(parted/mkfs/LVM/fstab 链路)。
package diskadmin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/huangchengsir/pipewright/internal/target"
)

// ── 测试夹具 ─────────────────────────────────────────────────────────────────

// fakeRunner 记录全部命令;同名命令可排队多次响应(queues 优先,耗尽后粘住最后一条
// —— 模拟「守卫采集 + 轮询采集」的多次调用),否则查 outputs/fails。
type fakeRunner struct {
	mu         sync.Mutex
	calls      []string
	stdins     []string          // 与 WithStdin 调用一一对应的 stdin 内容
	stdinByKey map[string]string // 命令 → 最近一次喂入的 stdin
	queues     map[string][]*target.ExecResult
	sticky     map[string]*target.ExecResult
	outputs    map[string]*target.ExecResult
	fails      map[string]error
	failPrefix map[string]error // 带时间戳的路径失败注入(前缀匹配)
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		stdinByKey: map[string]string{},
		queues:     map[string][]*target.ExecResult{},
		sticky:     map[string]*target.ExecResult{},
		outputs:    map[string]*target.ExecResult{},
		fails:      map[string]error{},
		failPrefix: map[string]error{},
	}
}

func cmdKey(cmd []string) string { return strings.Join(cmd, " ") }

func (f *fakeRunner) Run(_ context.Context, _ string, cmd []string) (*target.ExecResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, cmdKey(cmd))
	return f.dispatch(cmdKey(cmd))
}

func (f *fakeRunner) RunWithStdin(_ context.Context, _ string, cmd []string, stdin io.Reader) (*target.ExecResult, error) {
	b, _ := io.ReadAll(stdin)
	f.mu.Lock()
	defer f.mu.Unlock()
	key := cmdKey(cmd)
	f.calls = append(f.calls, key)
	f.stdins = append(f.stdins, string(b))
	f.stdinByKey[key] = string(b)
	return f.dispatch(key)
}

func (f *fakeRunner) dispatch(key string) (*target.ExecResult, error) {
	if q := f.queues[key]; len(q) > 0 {
		r := q[0]
		f.queues[key] = q[1:]
		f.sticky[key] = r
		return r, nil
	}
	if r, ok := f.sticky[key]; ok {
		return r, nil
	}
	if err, ok := f.fails[key]; ok {
		return nil, err
	}
	for prefix, err := range f.failPrefix {
		if strings.HasPrefix(key, prefix) {
			return nil, err
		}
	}
	if r, ok := f.outputs[key]; ok {
		return r, nil
	}
	return &target.ExecResult{}, nil
}

func (f *fakeRunner) called(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == key {
			return true
		}
	}
	return false
}

func (f *fakeRunner) lastStdin() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.stdins) == 0 {
		return ""
	}
	return f.stdins[len(f.stdins)-1]
}

// stdinFor 返回 key 命令最近一次喂入的 stdin(从未带 stdin 调用返回空)。
func (f *fakeRunner) stdinFor(key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stdinByKey[key]
}

// firstIndex 返回首个等于 key 或以 key 起头的调用序号(无则 -1),用于断言命令先后。
func (f *fakeRunner) firstIndex(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.calls {
		if strings.HasPrefix(c, key) {
			return i
		}
	}
	return -1
}

// fakeServers 仅实现 Get(Topology 用;其余方法继承 nil 接口,测试不触)。
type fakeServers struct {
	target.Service
	user string
}

func (fs *fakeServers) Get(_ context.Context, _ string) (*target.Server, error) {
	return &target.Server{ID: "s1", Name: "srv", User: fs.user}, nil
}

func newTestService(fr *fakeRunner, user string) Service {
	return New(&fakeServers{user: user}, WithRunner(fr))
}

// sampleScript 返回一次拓扑采集脚本的完整 stdout(__VDB_PTTYPE__/__VDB_CHILDREN__
// 占位符用于生成「vdb 已有分区」变体;均为裸 JSON 值,不加引号)。
func sampleScript(vdbPTType, vdbChildren string) string {
	lsblk := `{
 "blockdevices": [
  {"path":"/dev/vda","name":"vda","type":"disk","size":21474836480,"fstype":null,"mountpoints":[],"uuid":null,"serial":"VG01","model":"Virtio","ro":false,"pttype":"gpt","pkname":null,"children":[
   {"path":"/dev/vda1","name":"vda1","type":"part","size":268435456,"fstype":"vfat","mountpoints":["/boot/efi"],"uuid":"U1","ro":false,"pttype":null,"pkname":"vda"},
   {"path":"/dev/vda2","name":"vda2","type":"part","size":1073741824,"fstype":"ext4","mountpoints":["/boot"],"uuid":"U2","ro":false,"pttype":null,"pkname":"vda"},
   {"path":"/dev/vda3","name":"vda3","type":"part","size":19327352832,"fstype":"LVM2_member","mountpoints":[],"uuid":"U3","ro":false,"pttype":null,"pkname":"vda","children":[
    {"path":"/dev/mapper/rootvg-root","name":"rootvg-root","type":"lvm","size":10737418240,"fstype":"ext4","mountpoints":["/"],"uuid":"R1","ro":false,"pkname":"vda3"},
    {"path":"/dev/mapper/rootvg-data","name":"rootvg-data","type":"lvm","size":5368709120,"fstype":"ext4","mountpoints":["/data"],"uuid":"R2","ro":false,"pkname":"vda3"}]}]},
  {"path":"/dev/vdb","name":"vdb","type":"disk","size":107374182400,"fstype":null,"mountpoints":[],"uuid":null,"ro":false,"pttype":__VDB_PTTYPE__,"pkname":null,"children":__VDB_CHILDREN__},
  {"path":"/dev/vdc","name":"vdc","type":"disk","size":107374182400,"fstype":null,"mountpoints":[],"uuid":null,"ro":false,"pttype":"gpt","pkname":null,"children":[
   {"path":"/dev/vdc1","name":"vdc1","type":"part","size":53687091200,"fstype":"ext4","mountpoints":["/mnt/data1"],"uuid":"C1","ro":false,"pkname":"vdc"},
   {"path":"/dev/vdc2","name":"vdc2","type":"part","size":53687091200,"fstype":"xfs","mountpoints":[],"uuid":"C2","ro":false,"pkname":"vdc"}]},
  {"path":"/dev/vdd","name":"vdd","type":"disk","size":107374182400,"fstype":null,"mountpoints":[],"uuid":null,"ro":false,"pttype":"gpt","pkname":null,"children":[
   {"path":"/dev/vdd1","name":"vdd1","type":"part","size":53687091200,"fstype":"btrfs","mountpoints":["/mnt/b1"],"uuid":"D1","ro":false,"pkname":"vdd"}]},
  {"path":"/dev/vde","name":"vde","type":"disk","size":53687091200,"fstype":"LVM2_member","mountpoints":[],"uuid":"E1","ro":false,"pttype":null,"pkname":null,"children":[
   {"path":"/dev/mapper/datavg-lv1","name":"datavg-lv1","type":"lvm","size":10737418240,"fstype":"ext4","mountpoints":[],"uuid":"L1","ro":false,"pkname":"vde"}]}
 ]}`
	pvs := `{"report":[{"pv":[{"pv_name":"/dev/vda3","vg_name":"rootvg","pv_size":"19327352832B","pv_free":"3221225472B"},{"pv_name":"/dev/vde","vg_name":"datavg","pv_size":"53687091200B","pv_free":"42949672960B"}]}]}`
	vgs := `{"report":[{"vg":[{"vg_name":"rootvg","vg_size":"19327352832B","vg_free":"3221225472B","pv_count":"1","lv_count":"2"},{"vg_name":"datavg","vg_size":"53687091200B","vg_free":"42949672960B","pv_count":"1","lv_count":"1"}]}]}`
	lvs := `{"report":[{"lv":[{"lv_name":"root","vg_name":"rootvg","lv_path":"/dev/rootvg/root","lv_size":"10737418240B","lv_attr":"-wi-ao----","lv_active":"active"},{"lv_name":"data","vg_name":"rootvg","lv_path":"/dev/rootvg/data","lv_size":"5368709120B","lv_attr":"-wi-ao----","lv_active":"active"},{"lv_name":"lv1","vg_name":"datavg","lv_path":"/dev/datavg/lv1","lv_size":"10737418240B","lv_attr":"-wi-a-----","lv_active":"active"}]}]}`
	df := `Filesystem 1024-blocks Used Available Capacity Mounted on
/dev/mapper/rootvg-root 10485760000 5242880000 5242880000 50% /
/dev/mapper/rootvg-data 5368709120 2147483648 3221225472 40% /data
/dev/vdc1 53687091200 26843545600 26843545600 50% /mnt/data1
/dev/vdd1 53687091200 26843545600 26843545600 50% /mnt/b1`
	tools := `parted ok
partx ok
mkfs.ext4 ok
mkfs.xfs ok
mkfs.btrfs ok
e2fsck ok
resize2fs ok
xfs_growfs ok
btrfs ok
pvs ok
findmnt ok`
	var b strings.Builder
	b.WriteString("##PW:lsblk\n" + lsblk + "\n")
	b.WriteString("##PW:pvs\n" + pvs + "\n")
	b.WriteString("##PW:vgs\n" + vgs + "\n")
	b.WriteString("##PW:lvs\n" + lvs + "\n")
	b.WriteString("##PW:df\n" + df + "\n")
	b.WriteString("##PW:tools\n" + tools + "\n")
	out := b.String()
	out = strings.ReplaceAll(out, "__VDB_PTTYPE__", vdbPTType)
	out = strings.ReplaceAll(out, "__VDB_CHILDREN__", vdbChildren)
	return out
}

// baseScript 是基线拓扑(vdb 空盘无分区表)。
func baseScript() string { return sampleScript("null", "[]") }

// protectedRootScript 把 vdc2 变成挂载 /boot/backup 的 ext4 末分区(protected),
// 可选让 sfdisk 出现在工具探测里,用于系统分区扩容测试。
func protectedRootScript(sfdisk bool) string {
	out := strings.Replace(baseScript(),
		`"path":"/dev/vdc2","name":"vdc2","type":"part","size":53687091200,"fstype":"xfs","mountpoints":[]`,
		`"path":"/dev/vdc2","name":"vdc2","type":"part","size":53687091200,"fstype":"ext4","mountpoints":["/boot/backup"]`, 1)
	if sfdisk {
		out = strings.Replace(out, "partx ok\n", "partx ok\nsfdisk ok\n", 1)
	}
	return out
}

// withVdbPartScript 是 vdb 已有 1 分区的变体(waitChildrenAppear 轮询用;PTType 为
// JSON 字符串须自带引号)。
func withVdbPartScript() string {
	return sampleScript(`"gpt"`, `[{"path":"/dev/vdb1","name":"vdb1","type":"part","size":107374182400,"fstype":null,"mountpoints":[],"uuid":"B1","ro":false,"pkname":"vdb"}]`)
}

// seedCollect 给 fake 掮入 collect 响应队列(首条守卫用基线,后续轮询用变体)。
func seedCollect(fr *fakeRunner, outs ...string) {
	key := cmdKey(topologyCollectArgs())
	q := fr.queues[key]
	for _, o := range outs {
		q = append(q, &target.ExecResult{Stdout: o})
	}
	fr.queues[key] = q
}

// unlocked 解锁并忽略返回。
func unlock(svc Service) { _ = svc.Unlock("s1") }

// ── 纯函数测试 ───────────────────────────────────────────────────────────────

func TestParseTopology(t *testing.T) {
	topo := parseTopology(baseScript())
	if len(topo.Devices) != 5 {
		t.Fatalf("整盘数 = %d,期望 5", len(topo.Devices))
	}
	if len(topo.LVs) != 3 || len(topo.VGs) != 2 || len(topo.PVs) != 2 {
		t.Fatalf("LVM 视图解析异常: lv=%d vg=%d pv=%d", len(topo.LVs), len(topo.VGs), len(topo.PVs))
	}
	// LV ↔ 树匹配回填 fstype/dm 路径。
	lv1 := topo.findLV("/dev/datavg/lv1")
	if lv1 == nil || lv1.FSType != "ext4" || !lv1.Active {
		t.Fatalf("datavg/lv1 回填异常: %+v", lv1)
	}
	root := topo.findLV("/dev/rootvg/root")
	if root == nil || !root.Protected || root.FSType != "ext4" {
		t.Fatalf("root LV 应受保护且 fstype 回填: %+v", root)
	}
	// 保护传播:根 LV → VG rootvg → PV vda3 → vda 整盘。
	if vg := topo.findVG("rootvg"); !vg.Protected {
		t.Fatal("rootvg 应受保护")
	}
	if pv := topo.findPV("/dev/vda3"); !pv.Protected {
		t.Fatal("vda3(PV)应受保护")
	}
	if d := topo.findDevice("/dev/vda"); !d.Protected {
		t.Fatal("系统盘 vda 应受保护")
	}
	if d := topo.findDevice("/dev/vda2"); !d.Protected {
		t.Fatal("/boot 分区应受保护")
	}
	if d := topo.findDevice("/dev/vde"); d.Protected {
		t.Fatal("数据盘 vde(datavg)不应受保护")
	}
	// df 用量回填。
	if d := topo.findDevice("/dev/vdc1"); d.UsedBytes != 26843545600 {
		t.Fatalf("vdc1 已用 = %d,期望 26843545600", d.UsedBytes)
	}
	// 工具探测。
	if !(topo.Tools.Parted && topo.Tools.LVM && topo.Tools.Findmnt && topo.Tools.Btrfs) {
		t.Fatalf("工具探测异常: %+v", topo.Tools)
	}
}

func TestParseTopologyNoLVM(t *testing.T) {
	// lvm2 缺失:tools 段无 pvs,LVM 视图为空但设备树正常。
	out := strings.ReplaceAll(baseScript(), "pvs ok\n", "")
	topo := parseTopology(out)
	if topo.Tools.LVM {
		t.Fatal("pvs 缺失应判定 LVM 不可用")
	}
	if len(topo.LVs) != 0 || len(topo.Devices) != 5 {
		t.Fatalf("LVM 视图应为空、设备树正常: lv=%d devs=%d", len(topo.LVs), len(topo.Devices))
	}
}

func TestIsCriticalMount(t *testing.T) {
	cases := map[string]bool{
		"/": true, "/boot": true, "/boot/efi": true, "/var/lib/docker": true,
		"/home": false, "/data": false, "/mnt/x": false, "/database": false,
	}
	for m, want := range cases {
		if got := isCriticalMount(m); got != want {
			t.Fatalf("isCriticalMount(%q) = %v,期望 %v", m, got, want)
		}
	}
}

func TestPartitionNumber(t *testing.T) {
	cases := []struct {
		name, parent string
		want         int
	}{
		{"sdb3", "sdb", 3},
		{"nvme0n1p2", "nvme0n1", 2},
		{"md126p5", "md126", 5},
	}
	for _, c := range cases {
		d := &BlockDevice{Name: c.name, Parent: c.parent}
		if n, err := partitionNumber(d); err != nil || n != c.want {
			t.Fatalf("partitionNumber(%s) = %d,%v;期望 %d", c.name, n, err, c.want)
		}
	}
	if _, err := partitionNumber(&BlockDevice{Name: "sr0", Parent: ""}); err == nil {
		t.Fatal("无后缀分区号应报错")
	}
}

func TestParseSizeSpec(t *testing.T) {
	if s, _ := parseSizeSpec("100%"); s != "100%" {
		t.Fatal("100% 应通过")
	}
	if s, _ := parseSizeSpec("10GiB"); s != "10GiB" {
		t.Fatal("10GiB 应通过")
	}
	for _, bad := range []string{"", "0GiB", "10GB", "-5GiB", "10 GiB", "50%"} {
		if _, err := parseSizeSpec(bad); err == nil {
			t.Fatalf("%q 应被拒绝", bad)
		}
	}
}

func TestFstabFilter(t *testing.T) {
	content := "# /etc/fstab\nUUID=old /mnt/keep ext4 defaults 0 2\nUUID=x /mnt/data xfs defaults 0 0\n"
	if !fstabHasMountpoint(content, "/mnt/data") {
		t.Fatal("应识别已有条目")
	}
	next, removed := fstabWithoutMountpoint(content, "/mnt/data")
	if !removed || strings.Contains(next, "UUID=x") || !strings.Contains(next, "/mnt/keep") {
		t.Fatalf("移除结果异常: %q removed=%v", next, removed)
	}
	if _, removed := fstabWithoutMountpoint(content, "/mnt/none"); removed {
		t.Fatal("不存在条目不应移除")
	}
}

// ── 闸门与守卫测试 ───────────────────────────────────────────────────────────

func TestReadonlyGate(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	err := svc.CreatePartition(context.Background(), "s1", PartitionCreateInput{Device: "/dev/vdb", SizeSpec: "100%", MakeLabel: true})
	if !errors.Is(err, ErrReadonly) {
		t.Fatalf("未解锁应拒绝: %v", err)
	}
}

func TestCreatePartitionGuards(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())

	// 系统盘拒绝。
	err := svc.CreatePartition(context.Background(), "s1", PartitionCreateInput{Device: "/dev/vda", SizeSpec: "100%"})
	if !errors.Is(err, ErrProtectedDevice) {
		t.Fatalf("系统盘应拒绝: %v", err)
	}
	// 无分区表但未显式确认建标签。
	err = svc.CreatePartition(context.Background(), "s1", PartitionCreateInput{Device: "/dev/vdb", SizeSpec: "100%"})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("空盘未确认建标签应拒绝: %v", err)
	}
	// 非整盘。
	err = svc.CreatePartition(context.Background(), "s1", PartitionCreateInput{Device: "/dev/vdc2", SizeSpec: "100%", MakeLabel: true})
	if !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("非整盘应拒绝: %v", err)
	}
}

func TestCreatePartitionSuccess(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	// 守卫采集(基线)→ 分区命令 → 轮询采集(变体,出现 vdb1)。
	seedCollect(fr, baseScript(), withVdbPartScript())
	if err := svc.CreatePartition(context.Background(), "s1", PartitionCreateInput{Device: "/dev/vdb", SizeSpec: "100%", MakeLabel: true}); err != nil {
		t.Fatalf("空盘初始化应成功: %v", err)
	}
	for _, want := range []string{
		"parted -s /dev/vdb -- mklabel gpt",
		"parted -s /dev/vdb -- mkpart primary 1MiB 100%",
		"partx -u /dev/vdb",
	} {
		if !fr.called(want) {
			t.Fatalf("缺少命令: %s;实际: %v", want, fr.calls)
		}
	}
}

func TestDeletePartitionGuards(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	ctx := context.Background()

	// 确认文本不符。
	err := svc.DeletePartition(ctx, "s1", PartitionDeleteInput{Partition: "/dev/vdc2", Confirm: "/dev/vdc1"})
	if !errors.Is(err, ErrConfirmMismatch) {
		t.Fatalf("确认不符应拒绝: %v", err)
	}
	// 已挂载分区。
	err = svc.DeletePartition(ctx, "s1", PartitionDeleteInput{Partition: "/dev/vdc1", Confirm: "/dev/vdc1"})
	if !errors.Is(err, ErrDeviceBusy) {
		t.Fatalf("已挂载应拒绝: %v", err)
	}
	// 系统分区。
	err = svc.DeletePartition(ctx, "s1", PartitionDeleteInput{Partition: "/dev/vda2", Confirm: "/dev/vda2"})
	if !errors.Is(err, ErrProtectedDevice) {
		t.Fatalf("系统分区应拒绝: %v", err)
	}
	// PV 分区(vda3 同属受保护 VG,双重拒绝均合法)。
	err = svc.DeletePartition(ctx, "s1", PartitionDeleteInput{Partition: "/dev/vda3", Confirm: "/dev/vda3"})
	if !errors.Is(err, ErrProtectedDevice) && !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("PV/系统分区应拒绝: %v", err)
	}
}

func TestDeletePartitionSuccess(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	if err := svc.DeletePartition(context.Background(), "s1", PartitionDeleteInput{Partition: "/dev/vdc2", Confirm: "/dev/vdc2"}); err != nil {
		t.Fatalf("删除未挂载分区应成功: %v", err)
	}
	if !fr.called("parted -s /dev/vdc -- rm 2") {
		t.Fatalf("缺少 parted rm 命令;实际: %v", fr.calls)
	}
}

func TestFormatGuards(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	ctx := context.Background()

	err := svc.Format(ctx, "s1", FormatInput{Target: "/dev/vdc1", FSType: "xfs", Confirm: "/dev/vdc1"})
	if !errors.Is(err, ErrDeviceBusy) {
		t.Fatalf("已挂载应拒绝: %v", err)
	}
	err = svc.Format(ctx, "s1", FormatInput{Target: "/dev/vdc2", FSType: "xfs", Confirm: "wrong"})
	if !errors.Is(err, ErrConfirmMismatch) {
		t.Fatalf("确认不符应拒绝: %v", err)
	}
	err = svc.Format(ctx, "s1", FormatInput{Target: "/dev/vdc2", FSType: "ntfs", Confirm: "/dev/vdc2"})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("不支持的 fs 应拒绝: %v", err)
	}
}

func TestFormatSuccess(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	err := svc.Format(context.Background(), "s1", FormatInput{Target: "/dev/vdc2", FSType: "xfs", Label: "data", Confirm: "/dev/vdc2"})
	if err != nil {
		t.Fatalf("格式化应成功: %v", err)
	}
	if !fr.called("mkfs.xfs -f /dev/vdc2 -L data") {
		t.Fatalf("mkfs 命令异常: %v", fr.calls)
	}
}

func TestMountGuards(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	ctx := context.Background()

	// 系统目录内。
	err := svc.Mount(ctx, "s1", MountInput{Target: "/dev/vdc2", Mountpoint: "/var/data"})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("系统目录应拒绝: %v", err)
	}
	// 挂载点被占。
	err = svc.Mount(ctx, "s1", MountInput{Target: "/dev/vdc2", Mountpoint: "/mnt/data1"})
	if !errors.Is(err, ErrMountpointTaken) {
		t.Fatalf("挂载点被占应拒绝: %v", err)
	}
	// 目标已挂载。
	err = svc.Mount(ctx, "s1", MountInput{Target: "/dev/vdc1", Mountpoint: "/mnt/data2"})
	if !errors.Is(err, ErrAlreadyMounted) {
		t.Fatalf("已挂载目标应拒绝: %v", err)
	}
}

func TestMountSuccessPersistsFstab(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	fr.outputs[cmdKey([]string{"cat", fstabPath})] = &target.ExecResult{Stdout: "UUID=old /mnt/keep ext4 defaults 0 2\n"}
	fr.outputs[cmdKey([]string{"blkid", "-s", "UUID", "-o", "value", "/dev/vdc2"})] = &target.ExecResult{Stdout: "C2\n"}

	err := svc.Mount(context.Background(), "s1", MountInput{Target: "/dev/vdc2", Mountpoint: "/mnt/data2"})
	if err != nil {
		t.Fatalf("挂载应成功: %v", err)
	}
	for _, want := range []string{
		"mkdir -p /mnt/data2",
		"mount /dev/vdc2 /mnt/data2",
		"findmnt --verify --tab-file /etc/fstab",
		"findmnt --verify --tab-file /etc/.fstab.pw-tmp",
		"cp -a /etc/fstab /etc/fstab.bak-pw-",
	} {
		if !fr.called(want) && !containsPrefix(fr, want) {
			t.Fatalf("缺少命令: %s;实际: %v", want, fr.calls)
		}
	}
	stdin := fr.lastStdin()
	if !strings.Contains(stdin, "UUID=C2 /mnt/data2 xfs defaults 0 0") || !strings.Contains(stdin, "UUID=old /mnt/keep") {
		t.Fatalf("fstab 新内容异常:\n%s", stdin)
	}
}

// containsPrefix 处理带时间戳的备份文件名。
func containsPrefix(fr *fakeRunner, prefix string) bool {
	fr.mu.Lock()
	defer fr.mu.Unlock()
	for _, c := range fr.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// touchedTable 报告是否跑过任何会改写分区表/内核分区视图的命令(扩容的改表链路)。
func touchedTable(fr *fakeRunner) bool {
	return containsPrefix(fr, "parted ---pretend-input-tty") || containsPrefix(fr, "partx -u")
}

func TestMountFstabVerifyFailure(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	fr.outputs[cmdKey([]string{"blkid", "-s", "UUID", "-o", "value", "/dev/vdc2"})] = &target.ExecResult{Stdout: "C2\n"}
	// 原 fstab 校验通过、新文件校验失败 → 放弃提交。
	fr.fails[cmdKey([]string{"findmnt", "--verify", "--tab-file", fstabTmpPath})] = errors.New("bad")

	err := svc.Mount(context.Background(), "s1", MountInput{Target: "/dev/vdc2", Mountpoint: "/mnt/data2"})
	if !errors.Is(err, ErrFstabVerify) {
		t.Fatalf("校验失败应报 ErrFstabVerify: %v", err)
	}
	if containsPrefix(fr, "mv -f /etc/.fstab.pw-tmp") {
		t.Fatal("校验失败绝不应提交 fstab")
	}
}

func TestUnmountGuardAndSuccess(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	ctx := context.Background()

	// 系统挂载点拒绝。
	err := svc.Unmount(ctx, "s1", UnmountInput{Mountpoint: "/boot"})
	if !errors.Is(err, ErrProtectedDevice) {
		t.Fatalf("系统挂载点应拒绝: %v", err)
	}
	// 未挂载。
	err = svc.Unmount(ctx, "s1", UnmountInput{Mountpoint: "/mnt/none"})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("未挂载应拒绝: %v", err)
	}
	// 正常卸载:fstab 里已有条目应被移除。
	fr.outputs[cmdKey([]string{"cat", fstabPath})] = &target.ExecResult{
		Stdout: "UUID=C1 /mnt/data1 ext4 defaults 0 2\nUUID=old /mnt/keep ext4 defaults 0 2\n",
	}
	if err := svc.Unmount(ctx, "s1", UnmountInput{Mountpoint: "/mnt/data1", RemoveDir: true}); err != nil {
		t.Fatalf("卸载应成功: %v", err)
	}
	if !fr.called("umount /mnt/data1") || !fr.called("rmdir /mnt/data1") {
		t.Fatalf("卸载命令异常: %v", fr.calls)
	}
	stdin := fr.lastStdin()
	if strings.Contains(stdin, "/mnt/data1") || !strings.Contains(stdin, "UUID=old /mnt/keep") {
		t.Fatalf("fstab 移除结果异常:\n%s", stdin)
	}
}

func TestShrinkGuards(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	ctx := context.Background()

	// XFS 不支持缩容。
	err := svc.ShrinkPartition(ctx, "s1", ShrinkInput{Target: "/dev/vdc2", TargetGiB: 10, Confirm: "/dev/vdc2"})
	if !errors.Is(err, ErrFSTypeUnsupported) {
		t.Fatalf("xfs 缩容应拒绝: %v", err)
	}
	// ext4 已挂载。
	err = svc.ShrinkPartition(ctx, "s1", ShrinkInput{Target: "/dev/vdc1", TargetGiB: 30, Confirm: "/dev/vdc1"})
	if !errors.Is(err, ErrDeviceBusy) {
		t.Fatalf("ext4 已挂载缩容应拒绝: %v", err)
	}
	// btrfs 目标小于已用。
	err = svc.ShrinkPartition(ctx, "s1", ShrinkInput{Target: "/dev/vdd1", TargetGiB: 10, Confirm: "/dev/vdd1"})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("btrfs 目标过小应拒绝: %v", err)
	}
}

func TestShrinkBtrfsSuccess(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	err := svc.ShrinkPartition(context.Background(), "s1", ShrinkInput{Target: "/dev/vdd1", TargetGiB: 40, Confirm: "/dev/vdd1"})
	if err != nil {
		t.Fatalf("btrfs 在线缩容应成功: %v", err)
	}
	for _, want := range []string{
		"btrfs filesystem resize 42949672960 /mnt/b1",
		"parted -s /dev/vdd -- resizepart 1 40GiB",
		"btrfs filesystem resize max /mnt/b1",
	} {
		if !fr.called(want) {
			t.Fatalf("缺少命令: %s;实际: %v", want, fr.calls)
		}
	}
}

func TestGrowPartitionGuards(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	ctx := context.Background()

	// 非末分区(vdc2 是最后一个 → 用 vdc1 试)。
	_, err := svc.GrowPartition(ctx, "s1", "/dev/vdc1")
	if !errors.Is(err, ErrNotLastPartition) {
		t.Fatalf("非末分区应拒绝: %v", err)
	}
	// XFS 未挂载不可扩,且必须在动分区表之前拒绝。
	_, err = svc.GrowPartition(ctx, "s1", "/dev/vdc2")
	if !errors.Is(err, ErrMountRequired) {
		t.Fatalf("xfs 未挂载扩容应拒绝: %v", err)
	}
	if containsPrefix(fr, "parted ") {
		t.Fatalf("文件系统预检失败不应触碰分区表: %v", fr.calls)
	}

	// 缺 resize2fs:同样在动分区表之前拒绝。
	fr = newFakeRunner()
	svc = newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, strings.Replace(protectedRootScript(true), "resize2fs ok\n", "", 1))
	if _, err := svc.GrowPartition(ctx, "s1", "/dev/vdc2"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("缺 resize2fs 应拒绝: %v", err)
	}
	if containsPrefix(fr, "parted ") || containsPrefix(fr, "sh -c umask 077; sfdisk -d") {
		t.Fatalf("文件系统预检失败不应备份或改动分区表: %v", fr.calls)
	}

	// 分区号最大但盘上位置不在最后(1 号分区延伸得更远):以盘上为准拒绝,且不备份。
	fr = newFakeRunner()
	svc = newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, protectedRootScript(true))
	seedLayout(fr, "/dev/vdc", partedLayoutOut("/dev/vdc", "gpt", vdcDiskSectors,
		"1:104857600s:209715166s:104857567s:ext4::",
		"2:2048s:157286399s:157286352s:ext4::"))
	if _, err := svc.GrowPartition(ctx, "s1", "/dev/vdc2"); !errors.Is(err, ErrNotLastPartition) {
		t.Fatalf("盘上非末分区应拒绝: %v", err)
	}
	if containsPrefix(fr, "sfdisk -d") || containsPrefix(fr, "parted ---pretend-input-tty") {
		t.Fatalf("非末分区不应备份或改表: %v", fr.calls)
	}
}

// ── 扩容夹具:vdc/vdd 盘均 209715200s(100GiB);vdc2 自 104857600s 起,扩前止于
// 157286399s(25GiB),扩后止于 209715166s(GPT 末尾可用扇区);vdd1 自 2048s 起。──

const (
	vdcDiskSectors  = 209715200
	vdc2Start       = 104857600
	vdc2EndBefore   = 157286399
	vdc2EndAfter    = 209715166
	vdc2BytesBefore = (vdc2EndBefore - vdc2Start + 1) * 512
	vdc2BytesAfter  = (vdc2EndAfter - vdc2Start + 1) * 512
	vdd1EndBefore   = 104857599
	vdd1EndAfter    = 209715166
	vdd1BytesBefore = (vdd1EndBefore - 2048 + 1) * 512
	vdd1BytesAfter  = (vdd1EndAfter - 2048 + 1) * 512
)

// partedLayoutArgs 是只读的盘上布局查询命令。
func partedLayoutArgs(disk string) []string {
	return []string{"parted", "-s", "-m", disk, "--", "unit", "s", "print"}
}

// partedLayoutOut 生成布局查询的 stdout(整盘 diskSectors 个扇区、label 分区表类型 —— 用
// parted 的叫法,MBR 是 msdos(lsblk 的 PTTYPE 才叫 dos);分区行原样拼接)。
func partedLayoutOut(disk, label string, diskSectors uint64, parts ...string) string {
	out := fmt.Sprintf("BYT;\n%s:%ds:virtio:512:512:%s:Virtio disk:;\n", disk, diskSectors, label)
	for _, p := range parts {
		out += p + ";\n"
	}
	return out
}

// vdcLayout:vdc 两分区(GPT),vdc2 止于 end2。
func vdcLayout(end2 uint64) string {
	return partedLayoutOut("/dev/vdc", "gpt", vdcDiskSectors,
		"1:2048s:104857599s:104855552s:ext4::",
		fmt.Sprintf("2:%ds:%ds:%ds:ext4::", vdc2Start, end2, end2-vdc2Start+1))
}

// vddLayout:vdd 单分区(MBR),vdd1 止于 end1。
func vddLayout(end1 uint64) string {
	return partedLayoutOut("/dev/vdd", "msdos", vdcDiskSectors,
		fmt.Sprintf("1:2048s:%ds:%ds:btrfs::", end1, end1-2048+1))
}

// seedLayout 给 disk 的布局查询排队响应(扩前 → 扩后;耗尽后粘住最后一条)。
func seedLayout(fr *fakeRunner, disk string, outs ...string) {
	key := cmdKey(partedLayoutArgs(disk))
	q := fr.queues[key]
	for _, o := range outs {
		q = append(q, &target.ExecResult{Stdout: o})
	}
	fr.queues[key] = q
}

// withPartSize 把拓扑脚本里分区 path 的容量改成 size 字节(模拟内核认出扩容后的分区;
// 可叠加调用)。
func withPartSize(script, path string, size uint64) string {
	i := strings.Index(script, `"path":"`+path+`","name":"`)
	if i < 0 {
		panic("夹具里找不到分区 " + path)
	}
	const lead = `"size":`
	j := strings.Index(script[i:], lead)
	if j < 0 {
		panic("夹具里 " + path + " 没有 size 字段")
	}
	j += i + len(lead)
	k := strings.Index(script[j:], ",")
	return script[:j] + strconv.FormatUint(size, 10) + script[j+k:]
}

// withDiskPTType 把拓扑脚本里整盘 path 的分区表类型改成 pttype。
func withDiskPTType(script, path, pttype string) string {
	i := strings.Index(script, `"path":"`+path+`"`)
	if i < 0 {
		panic("夹具里找不到整盘 " + path)
	}
	j := strings.Index(script[i:], `"pttype":"gpt"`)
	if j < 0 {
		panic("夹具里 " + path + " 不是 gpt")
	}
	return script[:i+j] + `"pttype":"` + pttype + `"` + script[i+j+len(`"pttype":"gpt"`):]
}

// growResizeKey / growGptFixKey 是改表两条命令的 fake 键。
func growResizeKey(disk string, num int) string {
	return cmdKey([]string{"parted", "---pretend-input-tty", disk, "--", "resizepart", strconv.Itoa(num), "100%"})
}

func growGptFixKey(disk string) string {
	return cmdKey([]string{"parted", "---pretend-input-tty", disk, "--", "print"})
}

func TestGrowProtectedPartition(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	before := withPartSize(protectedRootScript(true), "/dev/vdc2", vdc2BytesBefore)
	seedCollect(fr, before, withPartSize(before, "/dev/vdc2", vdc2BytesAfter)) // 守卫 → 扩后内核视角
	seedLayout(fr, "/dev/vdc", vdcLayout(vdc2EndBefore), vdcLayout(vdc2EndAfter))
	ctx := context.Background()

	res, err := svc.GrowPartition(ctx, "s1", "/dev/vdc2")
	if err != nil {
		t.Fatalf("系统末分区扩容应成功: %v", err)
	}
	if res == nil || !res.Protected || !strings.HasPrefix(res.BackupPath, "/root/.pipewright-parttable-") {
		t.Fatalf("应返回保护标记与备份路径: %+v", res)
	}
	if !containsPrefix(fr, "test -s /root/.pipewright-parttable-") {
		t.Fatalf("缺少备份校验命令;实际: %v", fr.calls)
	}
	// 改表链路:备份 → 修 GPT(答 Fix)→ 扩分区(答 Yes)→ 扩文件系统。-s 脚本模式对提问
	// 一律按否定回答,挂载中的分区永远扩不了,绝不能再走回去。
	gptFix, resize := growGptFixKey("/dev/vdc"), growResizeKey("/dev/vdc", 2)
	if got := fr.stdinFor(gptFix); got != "Fix\nFix\n" {
		t.Fatalf("GPT 修复应答异常: %q", got)
	}
	if got := fr.stdinFor(resize); got != "Yes\n100%\n" {
		t.Fatalf("扩分区应答异常: %q", got)
	}
	last := -1
	for _, key := range []string{"sh -c umask 077; sfdisk -d", gptFix, resize, "resize2fs /dev/vdc2"} {
		i := fr.firstIndex(key)
		if i <= last {
			t.Fatalf("命令 %s 缺失或顺序不对;实际: %v", key, fr.calls)
		}
		last = i
	}
	if containsPrefix(fr, "parted -s /dev/vdc -- resizepart") {
		t.Fatalf("不应再用 -s 脚本模式扩分区: %v", fr.calls)
	}
}

// TestGrowMBRSkipsGptFix:非 GPT 盘不跑 GPT 修复那一步,直接扩分区。
func TestGrowMBRSkipsGptFix(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	before := withPartSize(withDiskPTType(baseScript(), "/dev/vdd", "dos"), "/dev/vdd1", vdd1BytesBefore)
	seedCollect(fr, before, withPartSize(before, "/dev/vdd1", vdd1BytesAfter))
	seedLayout(fr, "/dev/vdd", vddLayout(vdd1EndBefore), vddLayout(vdd1EndAfter))

	if _, err := svc.GrowPartition(context.Background(), "s1", "/dev/vdd1"); err != nil {
		t.Fatalf("MBR 末分区扩容应成功: %v", err)
	}
	if fr.called(growGptFixKey("/dev/vdd")) {
		t.Fatalf("MBR 盘不应跑 GPT 修复: %v", fr.calls)
	}
	if got := fr.stdinFor(growResizeKey("/dev/vdd", 1)); got != "Yes\n100%\n" {
		t.Fatalf("扩分区应答异常: %q", got)
	}
	if !fr.called("btrfs filesystem resize max /mnt/b1") {
		t.Fatalf("缺少文件系统扩容: %v", fr.calls)
	}
}

// TestGrowKernelLagThenPartx:改表后内核仍按旧容量识别(parted 老版本不会原地改尺寸),
// partx -u --nr 补上并确认生效后才扩文件系统。
func TestGrowKernelLagThenPartx(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	before := withPartSize(withDiskPTType(baseScript(), "/dev/vdd", "dos"), "/dev/vdd1", vdd1BytesBefore)
	seedCollect(fr, before, before, withPartSize(before, "/dev/vdd1", vdd1BytesAfter)) // 守卫 → 滞后 → 跟上
	seedLayout(fr, "/dev/vdd", vddLayout(vdd1EndBefore), vddLayout(vdd1EndAfter))

	if _, err := svc.GrowPartition(context.Background(), "s1", "/dev/vdd1"); err != nil {
		t.Fatalf("内核经 partx 跟上后扩容应成功: %v", err)
	}
	resize, partx, growFS := growResizeKey("/dev/vdd", 1), "partx -u --nr 1 /dev/vdd", "btrfs filesystem resize max /mnt/b1"
	last := -1
	for _, key := range []string{resize, partx, growFS} {
		i := fr.firstIndex(key)
		if i <= last {
			t.Fatalf("命令 %s 缺失或顺序不对;实际: %v", key, fr.calls)
		}
		last = i
	}
}

// TestGrowNoRoomSkipsTableWrite:末分区已贴着盘尾 → 不备份、不改表,只补文件系统
// (上次停在「分区已扩、文件系统未扩」后重试即补齐,幂等)。
func TestGrowNoRoomSkipsTableWrite(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, withPartSize(protectedRootScript(true), "/dev/vdc2", vdc2BytesAfter)) // 内核已与盘上一致
	seedLayout(fr, "/dev/vdc", vdcLayout(vdc2EndAfter))

	res, err := svc.GrowPartition(context.Background(), "s1", "/dev/vdc2")
	if err != nil {
		t.Fatalf("贴着盘尾的末分区应直接补文件系统: %v", err)
	}
	if res.BackupPath != "" {
		t.Fatalf("未改表不应产生备份: %+v", res)
	}
	for _, prefix := range []string{"sfdisk -d", "parted ---pretend-input-tty", "partx -u"} {
		if containsPrefix(fr, prefix) {
			t.Fatalf("贴着盘尾不应改表(%s): %v", prefix, fr.calls)
		}
	}
	if !fr.called("resize2fs /dev/vdc2") {
		t.Fatalf("应补齐文件系统: %v", fr.calls)
	}
}

// TestGrowKernelNeverUpdated:分区表扩了但内核始终认不出新容量 → 报错,绝不带着旧尺寸
// 去扩文件系统(resize2fs 会「无事可做」并以 0 退出,假成功)。
func TestGrowKernelNeverUpdated(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, withPartSize(protectedRootScript(true), "/dev/vdc2", vdc2BytesBefore))
	seedLayout(fr, "/dev/vdc", vdcLayout(vdc2EndBefore), vdcLayout(vdc2EndAfter))
	// partx 也救不回来(按 runner 层的包装形态注入):失败原因要带进人话错误,且 runner
	// 已包过的 ErrExec 前缀不再重复一遍。
	fr.fails["partx -u --nr 2 /dev/vdc"] = fmt.Errorf("%w: partx 退出码 1\nstderr: partx: no such partition", ErrExec)

	_, err := svc.GrowPartition(context.Background(), "s1", "/dev/vdc2")
	if !errors.Is(err, ErrExec) || !strings.Contains(err.Error(), "重启") {
		t.Fatalf("内核未识别新容量应报错并提示重启: %v", err)
	}
	if !strings.Contains(err.Error(), ";partx 同步内核失败: partx 退出码 1\nstderr: partx: no such partition") {
		t.Fatalf("应带上 partx 失败原因: %v", err)
	}
	if n := strings.Count(err.Error(), ErrExec.Error()); n != 1 {
		t.Fatalf("ErrExec 前缀应只出现一次,得 %d 次: %v", n, err)
	}
	if !fr.called("partx -u --nr 2 /dev/vdc") {
		t.Fatalf("应先尝试 partx 同步内核: %v", fr.calls)
	}
	if containsPrefix(fr, "resize2fs") {
		t.Fatalf("内核未认出新容量时不得扩文件系统: %v", fr.calls)
	}
}

func TestPartxNote(t *testing.T) {
	if got := partxNote(nil); got != "" {
		t.Fatalf("未失败应返回空: %q", got)
	}
	if got := partxNote(fmt.Errorf("%w: partx 退出码 1\nstderr: boom", ErrExec)); got != ";partx 同步内核失败: partx 退出码 1\nstderr: boom" {
		t.Fatalf("应去掉 runner 已带的 ErrExec 前缀: %q", got)
	}
	if got := partxNote(errors.New("raw")); got != ";partx 同步内核失败: raw" {
		t.Fatalf("非 ErrExec 错误应原样带入: %q", got)
	}
}

// TestGrowTableWriteFailures:GPT 修复失败 / parted 退出 0 却没写表,都在动文件系统前拦下。
func TestGrowTableWriteFailures(t *testing.T) {
	ctx := context.Background()
	before := withPartSize(protectedRootScript(true), "/dev/vdc2", vdc2BytesBefore)

	// GPT 修复失败:不扩分区、不扩文件系统。
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, before)
	seedLayout(fr, "/dev/vdc", vdcLayout(vdc2EndBefore))
	fr.fails[growGptFixKey("/dev/vdc")] = errors.New("parted exit 1")
	if _, err := svc.GrowPartition(ctx, "s1", "/dev/vdc2"); !errors.Is(err, ErrExec) {
		t.Fatalf("GPT 修复失败应报 ErrExec: %v", err)
	}
	if fr.called(growResizeKey("/dev/vdc", 2)) || containsPrefix(fr, "resize2fs") {
		t.Fatalf("GPT 修复失败后不应继续扩分区: %v", fr.calls)
	}

	// 盘上结束扇区没变(parted 不检查写表结果,退出 0 不代表写成功)。
	fr = newFakeRunner()
	svc = newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, before, withPartSize(before, "/dev/vdc2", vdc2BytesAfter))
	seedLayout(fr, "/dev/vdc", vdcLayout(vdc2EndBefore))
	if _, err := svc.GrowPartition(ctx, "s1", "/dev/vdc2"); !errors.Is(err, ErrExec) || !strings.Contains(err.Error(), "未改动分区表") {
		t.Fatalf("分区表未变应报错: %v", err)
	}
	if containsPrefix(fr, "resize2fs") {
		t.Fatalf("分区表未变时不得扩文件系统: %v", fr.calls)
	}
}

func TestParseDiskLayout(t *testing.T) {
	out := "BYT;\n" +
		"/dev/sda:419430400s:scsi:512:4096:gpt:VMware Virtual disk:;\n" +
		"1:2048s:1048575s:1048528s:vfat:boot, esp:EFI:Service;\n" +
		"2:1048576s:209715166s:208666591s:ext4::;\n"
	l, ok := parseDiskLayout(out)
	if !ok || l.diskSectors != 419430400 || l.sectorSize != 512 {
		t.Fatalf("整盘行解析异常: %+v ok=%v", l, ok)
	}
	if l.end(2) != 209715166 || l.end(1) != 1048575 || len(l.parts) != 2 {
		t.Fatalf("分区行解析异常(分区名含冒号不应受影响): %+v", l)
	}
	if l.isLast(1) || !l.isLast(2) {
		t.Fatalf("末分区判定异常: %+v", l)
	}
	if l.roomAfter(2) != (419430400-1-209715166)*512 || l.sizeBytes(2) != 208666591*512 {
		t.Fatalf("余量/容量计算异常: room=%d size=%d", l.roomAfter(2), l.sizeBytes(2))
	}
	// 读不到:空输出 / 无整盘行 / parted 报错文本。
	for _, bad := range []string{"", "BYT;\n2:2048s:157286399s:157286352s:ext4::;\n", "Error: /dev/sda: unrecognised disk label\n"} {
		if _, ok := parseDiskLayout(bad); ok {
			t.Fatalf("不应解析成功: %q", bad)
		}
	}
	// 乱序分区行(end < start)丢弃,不让容量计算无符号下溢。
	if l2, ok := parseDiskLayout("BYT;\n/dev/sda:1000s:scsi:512:512:gpt:X:;\n" +
		"1:100s:900s:801s:ext4::;\n2:900s:100s:1s:ext4::;\n"); !ok || len(l2.parts) != 1 || l2.end(1) != 900 {
		t.Fatalf("乱序分区行应被丢弃: %+v ok=%v", l2, ok)
	}
	// 越界与极值:结束扇区贴着/超出盘尾或取到 MaxUint64 时余量为 0,不发生无符号回绕。
	extreme := diskLayout{diskSectors: 1000, sectorSize: 512, parts: map[int][2]uint64{
		1: {100, math.MaxUint64}, // end+1 会回绕成 0 的那一格
		2: {100, 999},            // 恰在盘尾最后一个扇区
		3: {100, 1000},           // 越界
	}}
	for num := 1; num <= 3; num++ {
		if room := extreme.roomAfter(num); room != 0 {
			t.Fatalf("分区 %d 余量应为 0,得 %d", num, room)
		}
	}
}

func TestGrowProtectedPartitionBackups(t *testing.T) {
	ctx := context.Background()

	// 缺 sfdisk:拒绝扩容且绝不触碰分区表。
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, protectedRootScript(false))
	if _, err := svc.GrowPartition(ctx, "s1", "/dev/vdc2"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("缺 sfdisk 应拒绝: %v", err)
	}
	if touchedTable(fr) {
		t.Fatalf("备份不可用不应改动分区表: %v", fr.calls)
	}

	// 分区表备份写失败:拒绝扩容。
	fr = newFakeRunner()
	svc = newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, protectedRootScript(true))
	fr.failPrefix["sh -c umask 077; sfdisk -d"] = errors.New("sfdisk failed")
	if _, err := svc.GrowPartition(ctx, "s1", "/dev/vdc2"); !errors.Is(err, ErrExec) {
		t.Fatalf("备份失败应拒绝: %v", err)
	}
	if touchedTable(fr) {
		t.Fatalf("备份失败不应改动分区表: %v", fr.calls)
	}

	// 备份为空:拒绝扩容。
	fr = newFakeRunner()
	svc = newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, protectedRootScript(true))
	fr.failPrefix["test -s /root/.pipewright-parttable-"] = errors.New("empty backup")
	if _, err := svc.GrowPartition(ctx, "s1", "/dev/vdc2"); !errors.Is(err, ErrExec) {
		t.Fatalf("备份为空应拒绝: %v", err)
	}
	if touchedTable(fr) {
		t.Fatalf("备份为空不应改动分区表: %v", fr.calls)
	}

	// 系统分区但非末分区仍拒绝(备份步骤不会执行)。
	fr = newFakeRunner()
	svc = newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, protectedRootScript(true))
	if _, err := svc.GrowPartition(ctx, "s1", "/dev/vda1"); !errors.Is(err, ErrNotLastPartition) {
		t.Fatalf("系统盘非末分区仍应拒绝: %v", err)
	}
}

// ── LVM 测试 ─────────────────────────────────────────────────────────────────

func TestLVGrowProtected(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript(), baseScript())
	ctx := context.Background()

	// 系统 LV(rootvg-root 挂载在 /)允许扩容,扩前备份 VG 元数据。
	res, err := svc.LVGrow(ctx, "s1", LVGrowInput{Path: "/dev/rootvg/root", UseAllFree: true})
	if err != nil {
		t.Fatalf("系统 LV 扩容应成功: %v", err)
	}
	if res == nil || !res.Protected || !strings.HasPrefix(res.BackupPath, "/root/.pipewright-vgcfg-") {
		t.Fatalf("应返回保护标记与备份路径: %+v", res)
	}
	for _, prefix := range []string{
		"sh -c umask 077; vgcfgbackup -f",
		"test -s /root/.pipewright-vgcfg-",
	} {
		if !containsPrefix(fr, prefix) {
			t.Fatalf("缺少备份命令 %s;实际: %v", prefix, fr.calls)
		}
	}
	for _, want := range []string{
		"lvextend -l +100%FREE /dev/rootvg/root",
		"resize2fs /dev/mapper/rootvg-root",
	} {
		if !fr.called(want) {
			t.Fatalf("缺少命令: %s;实际: %v", want, fr.calls)
		}
	}

	// vgcfgbackup 失败:拒绝扩容且绝不触碰 LV。
	fr = newFakeRunner()
	svc = newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	fr.failPrefix["sh -c umask 077; vgcfgbackup -f"] = errors.New("vgcfgbackup failed")
	if _, err := svc.LVGrow(ctx, "s1", LVGrowInput{Path: "/dev/rootvg/root", UseAllFree: true}); !errors.Is(err, ErrExec) {
		t.Fatalf("VG 元数据备份失败应拒绝: %v", err)
	}
	if fr.called("lvextend -l +100%FREE /dev/rootvg/root") {
		t.Fatalf("备份失败不应改动 LV: %v", fr.calls)
	}

	// 缺 resize2fs:文件系统预检失败,不得 lvextend 或备份。
	fr = newFakeRunner()
	svc = newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, strings.Replace(baseScript(), "resize2fs ok\n", "", 1))
	if _, err := svc.LVGrow(ctx, "s1", LVGrowInput{Path: "/dev/rootvg/root", UseAllFree: true}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("缺 resize2fs 应拒绝: %v", err)
	}
	if fr.called("lvextend -l +100%FREE /dev/rootvg/root") || containsPrefix(fr, "sh -c umask 077; vgcfgbackup -f") {
		t.Fatalf("文件系统预检失败不应备份或改动 LV: %v", fr.calls)
	}
}

func TestLVMGuards(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	ctx := context.Background()

	// PVCreate:有文件系统的未挂载设备。
	err := svc.PVCreate(ctx, "s1", "/dev/vdc2")
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("有 fs 设备建 PV 应拒绝: %v", err)
	}
	// PVRemove:PV 属于 VG。
	err = svc.PVRemove(ctx, "s1", RemoveTargetInput{Target: "/dev/vda3", Confirm: "/dev/vda3"})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("在组 PV 移除应拒绝: %v", err)
	}
	// VGReduce:PV 有已分配 extent(vda3 free 3G < size 18G)。
	err = svc.VGReduce(ctx, "s1", VGReduceInput{Name: "rootvg", Device: "/dev/vda3", Confirm: "/dev/vda3"})
	if !errors.Is(err, ErrDeviceBusy) {
		t.Fatalf("有分配 extent 的摘盘应拒绝: %v", err)
	}
	// VGRemove:VG 内有 LV。
	err = svc.VGRemove(ctx, "s1", RemoveConfirmInput{Name: "datavg", Confirm: "datavg"})
	if !errors.Is(err, ErrDeviceBusy) {
		t.Fatalf("非空 VG 移除应拒绝: %v", err)
	}
	// LVRemove:系统 LV。
	err = svc.LVRemove(ctx, "s1", RemoveTargetInput{Target: "/dev/rootvg/root", Confirm: "/dev/rootvg/root"})
	if !errors.Is(err, ErrProtectedDevice) {
		t.Fatalf("系统 LV 移除应拒绝: %v", err)
	}
}

func TestLVMOperations(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	ctx := context.Background()

	// 空盘建 PV。
	if err := svc.PVCreate(ctx, "s1", "/dev/vdb"); err != nil {
		t.Fatalf("空盘建 PV 应成功: %v", err)
	}
	if !fr.called("pvcreate /dev/vdb") {
		t.Fatalf("pvcreate 命令异常: %v", fr.calls)
	}
	// LV 扩容用尽剩余。
	if _, err := svc.LVGrow(ctx, "s1", LVGrowInput{Path: "/dev/datavg/lv1", UseAllFree: true}); err != nil {
		t.Fatalf("LV 扩容应成功: %v", err)
	}
	if !fr.called("lvextend -l +100%FREE /dev/datavg/lv1") {
		t.Fatalf("lvextend 命令异常: %v", fr.calls)
	}
	// ext4 LV 离线缩容链路。
	err := svc.LVShrink(ctx, "s1", ShrinkInput{Target: "/dev/datavg/lv1", TargetGiB: 5, Confirm: "/dev/datavg/lv1"})
	if err != nil {
		t.Fatalf("LV 缩容应成功: %v", err)
	}
	for _, want := range []string{
		"e2fsck -f /dev/datavg/lv1",
		"resize2fs /dev/datavg/lv1 4G",
		"lvreduce --yes -L 5G /dev/datavg/lv1",
		"resize2fs /dev/datavg/lv1",
	} {
		if !fr.called(want) {
			t.Fatalf("缺少命令: %s;实际: %v", want, fr.calls)
		}
	}
}

func TestLVCreateWithFormatMount(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, baseScript())
	fr.outputs[cmdKey([]string{"blkid", "-s", "UUID", "-o", "value", "/dev/datavg/newlv"})] = &target.ExecResult{Stdout: "NEW1\n"}

	err := svc.LVCreate(context.Background(), "s1", LVCreateInput{
		VG: "datavg", Name: "newlv", UseAllFree: true, FSType: "ext4", Mountpoint: "/mnt/newlv",
	})
	if err != nil {
		t.Fatalf("建 LV+格式化+挂载应成功: %v", err)
	}
	for _, want := range []string{
		"lvcreate -n newlv -l 100%FREE datavg",
		"mkfs.ext4 -F /dev/datavg/newlv",
		"mount /dev/datavg/newlv /mnt/newlv",
	} {
		if !fr.called(want) {
			t.Fatalf("缺少命令: %s;实际: %v", want, fr.calls)
		}
	}
	if !strings.Contains(fr.lastStdin(), "UUID=NEW1 /mnt/newlv ext4 defaults 0 2") {
		t.Fatalf("fstab 条目异常:\n%s", fr.lastStdin())
	}
}

func TestTopologyView(t *testing.T) {
	fr := newFakeRunner()
	seedCollect(fr, baseScript())
	svc := newTestService(fr, "root")
	topo, err := svc.Topology(context.Background(), "s1")
	if err != nil {
		t.Fatalf("Topology 应成功: %v", err)
	}
	if topo.LoginUser != "root" || !topo.Privileged || topo.Unlocked {
		t.Fatalf("登录/提权/解锁状态异常: %+v", topo)
	}
	// 解锁后视图翻转。
	svc.Unlock("s1")
	topo, _ = svc.Topology(context.Background(), "s1")
	if !topo.Unlocked || topo.UnlockExpiresAt == "" {
		t.Fatal("解锁后状态应可见")
	}
	svc.Lock("s1")
	topo, _ = svc.Topology(context.Background(), "s1")
	if topo.Unlocked {
		t.Fatal("回锁后状态应翻转")
	}
}

func TestLvmMissing(t *testing.T) {
	fr := newFakeRunner()
	svc := newTestService(fr, "root")
	unlock(svc)
	seedCollect(fr, strings.ReplaceAll(baseScript(), "pvs ok\n", ""))
	err := svc.PVCreate(context.Background(), "s1", "/dev/vdb")
	if !errors.Is(err, ErrLvmMissing) {
		t.Fatalf("缺 lvm2 应报 ErrLvmMissing: %v", err)
	}
}
