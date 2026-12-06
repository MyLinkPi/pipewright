package pveadmin

// nodes_test.go — 节点发现(分类 registered/attachable/missing + 种子凭据)与批量登记
// (created/attached/exists 三路径、单台失败隔离、批次上限、无池/未配 Token 报错)。
// 复用 pveadmin_test.go 的 fakeTarget/fakePVEClient/newTestService/seedCluster/seedReadyToken。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/target"
)

// clusterStatusFixture 构造 /cluster/status 响应(1 个 cluster 条目 + 若干 node 条目)。
func clusterStatusFixture(nodes ...apiClusterStatusEntry) []apiClusterStatusEntry {
	return append([]apiClusterStatusEntry{{Type: "cluster", Name: "pve-prod", Quorate: true}}, nodes...)
}

func TestDiscoverNodes(t *testing.T) {
	s, ft, _, fc := newTestService(t)
	ctx := context.Background()
	cl := seedCluster(t, s)
	seedReadyToken(t, s, cl.ID)
	poolID, _, err := s.ensurePool(ctx, cl.ID, cl.Name)
	if err != nil {
		t.Fatalf("ensurePool: %v", err)
	}
	// 池内已登记 pve1;池外 standard 服务器 host=10.1.0.12(可归池);pve3 未登记。
	ft.servers["s1"] = &target.Server{ID: "s1", Name: "pve1", Host: "10.1.0.11", Port: 22, User: "root",
		CredentialID: "c1", CredentialName: "prod-key", SudoCredentialID: "sudo1", PoolID: poolID, Kind: target.KindPVENode}
	ft.servers["s2"] = &target.Server{ID: "s2", Name: "db-legacy", Host: "10.1.0.12", Port: 22, User: "root",
		CredentialID: "c2", PoolID: target.DefaultPoolID, Kind: target.KindStandard}

	// 屏蔽真实 DNS:未命中节点(pve2/pve3)会走 nodeServerID 兜底,注入保持测试封闭且快。
	orig := dnsLookupHost
	dnsLookupHost = func(context.Context, string) ([]string, error) { return nil, errors.New("no dns") }
	defer func() { dnsLookupHost = orig }()
	fc.getFn = func(path string) (any, error) {
		if strings.HasSuffix(path, "/cluster/status") {
			return clusterStatusFixture(
				apiClusterStatusEntry{Type: "node", Name: "pve1", IP: "10.1.0.11", Online: true},
				apiClusterStatusEntry{Type: "node", Name: "pve2", IP: "10.1.0.12", Online: true},
				apiClusterStatusEntry{Type: "node", Name: "pve3", IP: "10.1.0.13", Online: false},
			), nil
		}
		return nil, fmt.Errorf("unexpected %s", path)
	}

	d, err := s.DiscoverNodes(ctx, cl.ID)
	if err != nil {
		t.Fatalf("DiscoverNodes: %v", err)
	}
	if d.Source != "api" || d.Seed == nil {
		t.Fatalf("discovery = %+v", d)
	}
	if d.Seed.User != "root" || d.Seed.Port != 22 || d.Seed.CredentialID != "c1" ||
		d.Seed.CredentialName != "prod-key" || d.Seed.SudoCredentialID != "sudo1" {
		t.Fatalf("seed = %+v", d.Seed)
	}
	if len(d.Nodes) != 3 {
		t.Fatalf("nodes = %d, want 3", len(d.Nodes))
	}
	byName := map[string]NodeCandidate{}
	for _, n := range d.Nodes {
		byName[n.Name] = n
	}
	if byName["pve1"].Status != NodeRegistered || byName["pve1"].ServerID != "s1" {
		t.Fatalf("pve1 = %+v", byName["pve1"])
	}
	if byName["pve2"].Status != NodeAttachable || byName["pve2"].ServerID != "s2" || byName["pve2"].ServerHost != "10.1.0.12" {
		t.Fatalf("pve2 = %+v", byName["pve2"])
	}
	if byName["pve3"].Status != NodeMissing || byName["pve3"].Addr != "10.1.0.13" || byName["pve3"].Online {
		t.Fatalf("pve3 = %+v", byName["pve3"])
	}
}

func TestDiscoverNodesNotReady(t *testing.T) {
	s, _, _, _ := newTestService(t)
	cl := seedCluster(t, s) // state created,无 Token
	if _, err := s.DiscoverNodes(context.Background(), cl.ID); !errors.Is(err, ErrClusterNotReady) {
		t.Fatalf("not ready err = %v, want ErrClusterNotReady", err)
	}
}

func TestDiscoverNodesNoPool(t *testing.T) {
	s, _, _, fc := newTestService(t)
	ctx := context.Background()
	cl := seedCluster(t, s)
	seedReadyToken(t, s, cl.ID)
	fc.getFn = func(path string) (any, error) {
		if strings.HasSuffix(path, "/cluster/status") {
			return clusterStatusFixture(apiClusterStatusEntry{Type: "node", Name: "pve1", IP: "10.1.0.11", Online: true}), nil
		}
		return nil, fmt.Errorf("unexpected %s", path)
	}
	if _, err := s.DiscoverNodes(ctx, cl.ID); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("no pool err = %v, want ErrInvalidInput", err)
	}
}

// TestDiscoverNodesHostnameRegistered 回归:按 hostname/DDNS 登记、服务器名与节点名
// 不同的机器(如 9600kf / 9600kf.mylinkpi.cn ↔ 节点 xufan-9600kf)不得被误判未登记。
// 轻量精确匹配未命中 → 复用 nodeServerID 经登记域名 DNS 解析与节点地址集求交命中。
func TestDiscoverNodesHostnameRegistered(t *testing.T) {
	s, ft, _, fc := newTestService(t)
	ctx := context.Background()
	cl := seedCluster(t, s)
	seedReadyToken(t, s, cl.ID)
	poolID, _, err := s.ensurePool(ctx, cl.ID, cl.Name)
	if err != nil {
		t.Fatalf("ensurePool: %v", err)
	}
	ft.servers["s1"] = &target.Server{ID: "s1", Name: "9600kf", Host: "9600kf.mylinkpi.cn", Port: 22,
		User: "root", CredentialID: "c1", PoolID: poolID, Kind: target.KindPVENode}
	orig := dnsLookupHost
	dnsLookupHost = func(_ context.Context, host string) ([]string, error) {
		if host == "9600kf.mylinkpi.cn" {
			return []string{"192.168.75.119"}, nil
		}
		return nil, errors.New("no dns")
	}
	defer func() { dnsLookupHost = orig }()
	fc.getFn = func(path string) (any, error) {
		if strings.Contains(path, "/cluster/status") {
			return clusterStatusFixture(apiClusterStatusEntry{Type: "node", Name: "xufan-9600kf", IP: "192.168.75.119", Online: true}), nil
		}
		if strings.HasSuffix(path, "/network") {
			return []map[string]any{{"iface": "vmbr0", "type": "bridge", "address": "192.168.75.119", "active": 1}}, nil
		}
		return nil, fmt.Errorf("unexpected %s", path)
	}
	d, err := s.DiscoverNodes(ctx, cl.ID)
	if err != nil {
		t.Fatalf("DiscoverNodes: %v", err)
	}
	if len(d.Nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(d.Nodes))
	}
	if n := d.Nodes[0]; n.Status != NodeRegistered || n.ServerID != "s1" || n.ServerHost != "9600kf.mylinkpi.cn" {
		t.Fatalf("hostname-registered node misclassified: %+v", n)
	}
}

func TestRegisterNodes(t *testing.T) {
	s, ft, _, _ := newTestService(t)
	ctx := context.Background()
	cl := seedCluster(t, s)
	poolID, _, err := s.ensurePool(ctx, cl.ID, cl.Name)
	if err != nil {
		t.Fatalf("ensurePool: %v", err)
	}
	ft.servers["s1"] = &target.Server{ID: "s1", Name: "pve1", Host: "10.1.0.11", Port: 22, User: "root",
		CredentialID: "c1", PoolID: poolID, Kind: target.KindPVENode}
	ft.servers["s2"] = &target.Server{ID: "s2", Name: "db-legacy", Host: "10.1.0.12", Port: 22, User: "root",
		CredentialID: "c2", Labels: "linux", MaxBuilds: 3, PoolID: target.DefaultPoolID, Kind: target.KindStandard}

	res, err := s.RegisterNodes(ctx, cl.ID, []RegisterNodeInput{
		{Name: "pve1", Host: "10.1.0.11"},                                             // exists(池内已有)
		{Name: "pve2", Host: "10.1.0.12"},                                             // attached(池外归池)
		{Name: "pve3", Host: "10.1.0.13", Port: 22, User: "root", CredentialID: "c1"}, // created
		{Name: "bad", Host: "10.1.0.14"},                                              // 缺用户/凭据 → 单台失败
	})
	if err != nil {
		t.Fatalf("RegisterNodes: %v", err)
	}
	if res.Total != 4 || res.OK != 3 || res.Failed != 1 {
		t.Fatalf("totals = %+v", res)
	}
	items := map[string]RegisterNodeItem{}
	for _, it := range res.Items {
		items[it.Name] = it
	}
	if items["pve1"].Action != NodeActionExists || !items["pve1"].OK || items["pve1"].ServerID != "s1" {
		t.Fatalf("pve1 item = %+v", items["pve1"])
	}
	if items["pve2"].Action != NodeActionAttached || !items["pve2"].OK || items["pve2"].ServerID != "s2" {
		t.Fatalf("pve2 item = %+v", items["pve2"])
	}
	if items["pve3"].Action != NodeActionCreated || !items["pve3"].OK || items["pve3"].ServerID == "" {
		t.Fatalf("pve3 item = %+v", items["pve3"])
	}
	if items["bad"].OK || items["bad"].Error == "" {
		t.Fatalf("bad item should fail with error: %+v", items["bad"])
	}
	// attached 归池且清构建池字段。
	if sv, _ := ft.Get(ctx, "s2"); !sv.IsPVENode() || sv.PoolID != poolID || sv.Labels != "" || sv.MaxBuilds != 0 {
		t.Fatalf("attached placement = %+v", sv)
	}
	// created 归池 kind=pve_node。
	if sv, _ := ft.Get(ctx, items["pve3"].ServerID); !sv.IsPVENode() || sv.PoolID != poolID || sv.Host != "10.1.0.13" {
		t.Fatalf("created placement = %+v", sv)
	}
}

func TestRegisterNodesIdempotentSameBatch(t *testing.T) {
	s, ft, _, _ := newTestService(t)
	ctx := context.Background()
	cl := seedCluster(t, s)
	if _, _, err := s.ensurePool(ctx, cl.ID, cl.Name); err != nil {
		t.Fatalf("ensurePool: %v", err)
	}
	// 同批两次提交同一新节点:第一次 created,第二次 exists(查重表动态更新)。
	res, err := s.RegisterNodes(ctx, cl.ID, []RegisterNodeInput{
		{Name: "pve9", Host: "10.1.0.19", User: "root", CredentialID: "c1"},
		{Name: "pve9", Host: "10.1.0.19", User: "root", CredentialID: "c1"},
	})
	if err != nil {
		t.Fatalf("RegisterNodes: %v", err)
	}
	if res.OK != 2 || res.Failed != 0 {
		t.Fatalf("totals = %+v", res)
	}
	if res.Items[0].Action != NodeActionCreated || res.Items[1].Action != NodeActionExists {
		t.Fatalf("actions = %s / %s", res.Items[0].Action, res.Items[1].Action)
	}
	// 只建了一台机器行。
	count := 0
	for _, sv := range ft.servers {
		if sv.Host == "10.1.0.19" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("created %d rows for same host, want 1", count)
	}
}

func TestRegisterNodesBatchLimits(t *testing.T) {
	s, _, _, _ := newTestService(t)
	ctx := context.Background()
	cl := seedCluster(t, s)
	if _, err := s.RegisterNodes(ctx, cl.ID, nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty err = %v, want ErrInvalidInput", err)
	}
	items := make([]RegisterNodeInput, maxRegisterNodes+1)
	if _, err := s.RegisterNodes(ctx, cl.ID, items); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("over cap err = %v, want ErrInvalidInput", err)
	}
}

func TestRegisterNodesNoPool(t *testing.T) {
	s, _, _, _ := newTestService(t)
	cl := seedCluster(t, s) // 无池
	_, err := s.RegisterNodes(context.Background(), cl.ID, []RegisterNodeInput{{Name: "pve1", Host: "10.1.0.11", User: "root", CredentialID: "c1"}})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("no pool err = %v, want ErrInvalidInput", err)
	}
}
