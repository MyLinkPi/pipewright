// nodes.go — PVE 集群节点发现与登记(集群管理页「登记新增机器」按钮)。
//
// 发现:经 PVE API /cluster/status 取集群真实节点列表(权威源,防前端选型数据过期,
// aliyunecs.Import 同形),与池内已登记机器比对,逐节点标注 registered/attachable/
// missing;附池内种子机凭据供前端预填新节点。
//
// 登记:逐台幂等归池(OnServerRegistered 兄弟节点循环同形)——池内已有→跳过;池外按
// host 命中既有 standard 服务器→SetPlacement 归池(凭据沿用原机器);都没有→Create
// 占位(kind=pve_node)。单台失败隔离不中断整批,返回逐台结果(aliyunecs.Import 同形)。
//
// 纪律:登记是平台侧写操作,不触 PVE 写面,不受 readonly 闸门限制(readonly 只闸电源/
// 建机/升级);凭据明文绝不进日志/审计/错误体;错误体只含节点名/地址与人话。
package pveadmin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/huangchengsir/pipewright/internal/target"
)

// 节点登记状态(发现结果 NodeCandidate.Status)。
const (
	NodeRegistered = "registered" // 已在本集群池内(kind=pve_node)
	NodeAttachable = "attachable" // 池外已有同 host 的 standard 服务器,可归池
	NodeMissing    = "missing"    // 未登记,需新建
)

// 登记动作(逐台结果 RegisterNodeItem.Action)。
const (
	NodeActionCreated  = "created"  // 新建占位机器
	NodeActionAttached = "attached" // 既有服务器归池
	NodeActionExists   = "exists"   // 池内已有,幂等跳过
)

// maxRegisterNodes 是单次登记节点上限(与建机批量同量级)。
const maxRegisterNodes = 50

// NodeCandidate 是发现得到的一个集群节点及其登记状态。
type NodeCandidate struct {
	Name       string `json:"name"`
	Addr       string `json:"addr"` // 节点 IP(/cluster/status 的 ip 字段)
	Online     bool   `json:"online"`
	Status     string `json:"status"` // registered | attachable | missing
	ServerID   string `json:"serverId,omitempty"`
	ServerName string `json:"serverName,omitempty"`
	ServerHost string `json:"serverHost,omitempty"`
}

// NodeSeed 是池内种子机的登记默认值(供前端预填新节点 SSH 用户/端口/凭据)。
type NodeSeed struct {
	User             string `json:"user"`
	Port             int    `json:"port"`
	CredentialID     string `json:"credentialId"`
	CredentialName   string `json:"credentialName"`
	SudoCredentialID string `json:"sudoCredentialId,omitempty"`
}

// NodeDiscovery 是一次节点发现的结果(Source 固定 api;Seed 池空时为 null,始终出字段)。
type NodeDiscovery struct {
	Source string          `json:"source"`
	Seed   *NodeSeed       `json:"seed"`
	Nodes  []NodeCandidate `json:"nodes"`
}

// RegisterNodeInput 是登记一个节点的入参。attachable 路径只用 Name/Host 定位既有
// 服务器(凭据沿用原机器,User/CredentialID 忽略);missing 路径需 User/CredentialID 齐全。
type RegisterNodeInput struct {
	Name             string `json:"name"`
	Host             string `json:"host"`
	Port             int    `json:"port"` // <=0 → 22(本层归一后再落库)
	User             string `json:"user"`
	CredentialID     string `json:"credentialId"`
	SudoCredentialID string `json:"sudoCredentialId,omitempty"`
}

// RegisterNodeItem 是逐台登记结果(Error 为人话,绝不含凭据)。
type RegisterNodeItem struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	ServerID string `json:"serverId,omitempty"`
	Action   string `json:"action"` // created | attached | exists
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
}

// RegisterNodesResult 是批量登记汇总(单台失败计入 Failed,整体仍 200)。
type RegisterNodesResult struct {
	Items  []RegisterNodeItem `json:"items"`
	Total  int                `json:"total"`
	OK     int                `json:"ok"`
	Failed int                `json:"failed"`
}

// DiscoverNodes 经 PVE API 发现集群节点并比对登记状态(见 Service 接口注释)。
func (s *service) DiscoverNodes(ctx context.Context, id string) (*NodeDiscovery, error) {
	cl, c, err := s.clientFor(ctx, id)
	if err != nil {
		return nil, err
	}
	ctx2, cancel := context.WithTimeout(ctx, pveRequestTimeout*2)
	defer cancel()
	var entries []apiClusterStatusEntry
	if err := c.Get(ctx2, "/api2/json/cluster/status", &entries); err != nil {
		return nil, err
	}
	poolID, err := s.clusterPoolID(ctx, cl)
	if err != nil {
		return nil, err
	}
	all, err := s.servers.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("pveadmin: list servers: %w", err)
	}
	var poolServers []*target.Server
	byHost := make(map[string]*target.Server, len(all))
	byID := make(map[string]*target.Server, len(all))
	for _, sv := range all {
		byID[sv.ID] = sv
		if sv.PoolID == poolID && sv.IsPVENode() {
			poolServers = append(poolServers, sv)
		}
		if sv.Host != "" {
			byHost[sv.Host] = sv
		}
	}
	out := &NodeDiscovery{Source: "api", Nodes: []NodeCandidate{}}
	if len(poolServers) > 0 {
		seed := poolServers[0]
		out.Seed = &NodeSeed{
			User: seed.User, Port: seed.Port, CredentialID: seed.CredentialID,
			CredentialName: seed.CredentialName, SudoCredentialID: seed.SudoCredentialID,
		}
	}
	for _, e := range entries {
		if e.Type != "node" || e.Name == "" {
			continue
		}
		nc := NodeCandidate{Name: e.Name, Addr: e.IP, Online: bool(e.Online), Status: NodeMissing}
		// 两级匹配:先轻量精确(名字/host/IP,覆盖按 IP 或同名登记的多数机器,免触网);
		// 未命中再复用 nodeServerID 的稳健解析(节点网卡地址集 + 登记 hostname DNS 求交 +
		// SSH hostname 兜底)——覆盖按 hostname/DDNS 登记、服务器名与节点名不同、多 NIC 的
		// 机器(与升级/建机定位节点同一解析器,避免 hostname 登记的机器被误判未登记)。
		sv := matchNodeServer(poolServers, e.Name, e.IP)
		if sv == nil {
			if id, merr := s.nodeServerID(ctx, cl, e.Name); merr == nil {
				sv = byID[id]
			}
		}
		if sv != nil {
			nc.Status = NodeRegistered
			nc.ServerID, nc.ServerName, nc.ServerHost = sv.ID, sv.Name, sv.Host
		} else if asv := attachableByHost(byHost, e.IP, e.Name); asv != nil {
			nc.Status = NodeAttachable
			nc.ServerID, nc.ServerName, nc.ServerHost = asv.ID, asv.Name, asv.Host
		}
		out.Nodes = append(out.Nodes, nc)
	}
	sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].Name < out.Nodes[j].Name })
	return out, nil
}

// RegisterNodes 批量登记节点入集群池(见 Service 接口注释)。
func (s *service) RegisterNodes(ctx context.Context, id string, items []RegisterNodeInput) (*RegisterNodesResult, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: 登记节点列表为空", ErrInvalidInput)
	}
	if len(items) > maxRegisterNodes {
		return nil, fmt.Errorf("%w: 单次最多登记 %d 个节点", ErrInvalidInput, maxRegisterNodes)
	}
	cl, err := s.clusterByID(ctx, id)
	if err != nil {
		return nil, err
	}
	poolID, err := s.clusterPoolID(ctx, cl)
	if err != nil {
		return nil, err
	}
	all, err := s.servers.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("pveadmin: list servers: %w", err)
	}
	// 池内查重表 + 全量 byHost:逐台登记后动态更新,避免同批重复建/重复归池。
	poolByHost := make(map[string]*target.Server)
	poolByName := make(map[string]*target.Server)
	byHost := make(map[string]*target.Server, len(all))
	for _, sv := range all {
		if sv.PoolID == poolID && sv.IsPVENode() {
			poolByHost[sv.Host] = sv
			poolByName[sv.Name] = sv
		}
		if sv.Host != "" {
			byHost[sv.Host] = sv
		}
	}
	res := &RegisterNodesResult{Items: make([]RegisterNodeItem, 0, len(items)), Total: len(items)}
	for _, in := range items {
		item := s.registerOneNode(ctx, poolID, in, poolByHost, poolByName, byHost)
		res.Items = append(res.Items, item)
		if item.OK {
			res.OK++
		} else {
			res.Failed++
		}
	}
	return res, nil
}

// registerOneNode 登记单台节点(幂等三路径),并把成功结果回写查重表供同批后续去重。
func (s *service) registerOneNode(ctx context.Context, poolID string, in RegisterNodeInput, poolByHost, poolByName, byHost map[string]*target.Server) RegisterNodeItem {
	name := strings.TrimSpace(in.Name)
	host := strings.TrimSpace(in.Host)
	item := RegisterNodeItem{Name: name, Host: host}
	if name == "" || host == "" {
		item.Error = "节点名与地址不能为空"
		return item
	}
	// 1) 池内已有 → 幂等跳过。
	if sv := poolByHost[host]; sv != nil {
		item.OK, item.Action, item.ServerID = true, NodeActionExists, sv.ID
		return item
	}
	if sv := poolByName[name]; sv != nil {
		item.OK, item.Action, item.ServerID = true, NodeActionExists, sv.ID
		return item
	}
	// 2) 池外按 host 命中既有 standard 服务器 → 归池(凭据沿用原机器)。
	if sv := byHost[host]; sv != nil && !sv.IsPVENode() {
		if err := s.servers.SetPlacement(ctx, sv.ID, poolID, target.KindPVENode); err != nil {
			item.Error = registerNodeErr(err)
			return item
		}
		item.OK, item.Action, item.ServerID = true, NodeActionAttached, sv.ID
		sv.PoolID, sv.Kind = poolID, target.KindPVENode
		poolByHost[sv.Host] = sv
		poolByName[sv.Name] = sv
		return item
	}
	// 3) 新建占位(kind=pve_node)。用户/凭据/端口前置校验(逐台中文人话),再落库。
	user := strings.TrimSpace(in.User)
	credID := strings.TrimSpace(in.CredentialID)
	if user == "" {
		item.Error = "SSH 用户不能为空"
		return item
	}
	if credID == "" {
		item.Error = "未选择 SSH 凭据"
		return item
	}
	port := in.Port
	if port <= 0 {
		port = target.DefaultPort
	}
	if port < 1 || port > 65535 {
		item.Error = "SSH 端口须在 1..65535"
		return item
	}
	created, err := s.servers.Create(ctx, target.CreateInput{
		Name: name, Host: host, Port: port, User: user, CredentialID: credID,
		SudoCredentialID: strings.TrimSpace(in.SudoCredentialID),
		PoolID:           poolID, Kind: target.KindPVENode,
	})
	if err != nil {
		item.Error = registerNodeErr(err)
		return item
	}
	item.OK, item.Action, item.ServerID = true, NodeActionCreated, created.ID
	poolByHost[host] = created
	poolByName[name] = created
	byHost[host] = created
	return item
}

// clusterPoolID 取集群关联服务器池 id(无池 → ErrInvalidInput;登记/发现的前提)。
func (s *service) clusterPoolID(ctx context.Context, cl *Cluster) (string, error) {
	var poolID string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM server_pools WHERE cluster_id = ?`, cl.ID).Scan(&poolID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && poolID == "") {
		return "", fmt.Errorf("%w: 集群 %s 无关联服务器池,无法登记节点", ErrInvalidInput, cl.Name)
	}
	if err != nil {
		return "", fmt.Errorf("pveadmin: query pool: %w", err)
	}
	return poolID, nil
}

// matchNodeServer 在池内候选里按节点名/地址轻量匹配登记机器(名字或 host 精确命中;
// 不做 DNS/SSH 扇出,保证发现预览快)。
func matchNodeServer(pool []*target.Server, name, ip string) *target.Server {
	for _, sv := range pool {
		if sv.Name == name || sv.Host == name || (ip != "" && sv.Host == ip) {
			return sv
		}
	}
	return nil
}

// attachableByHost 在全量 byHost 表里找可归池的既有 standard 服务器(按 IP 或节点名;
// pve_node 不在此路径——它要么已在本池被判 registered,要么属其它集群,不偷池)。
func attachableByHost(byHost map[string]*target.Server, ip, name string) *target.Server {
	if ip != "" {
		if sv := byHost[ip]; sv != nil && !sv.IsPVENode() {
			return sv
		}
	}
	if sv := byHost[name]; sv != nil && !sv.IsPVENode() {
		return sv
	}
	return nil
}

// registerNodeErr 把 target 登记错误映射为中文人话(逐台结果用;绝不含凭据)。
func registerNodeErr(err error) string {
	switch {
	case errors.Is(err, target.ErrEmptyName):
		return "节点名称不能为空"
	case errors.Is(err, target.ErrEmptyHost):
		return "节点地址不能为空"
	case errors.Is(err, target.ErrEmptyUser):
		return "SSH 用户不能为空"
	case errors.Is(err, target.ErrEmptyCredentialID):
		return "未选择 SSH 凭据"
	case errors.Is(err, target.ErrInvalidPort):
		return "SSH 端口须在 1..65535"
	case errors.Is(err, target.ErrCredentialNotFound):
		return "引用的凭据不存在(可能已被删除)"
	case errors.Is(err, target.ErrCredentialTypeMismatch):
		return "凭据类型与用途不符"
	case errors.Is(err, target.ErrVaultUnconfigured):
		return "保险库未配置 master key"
	case errors.Is(err, target.ErrPoolNotFound):
		return "服务器池不存在"
	default:
		msg := strings.TrimPrefix(err.Error(), "target: ")
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return msg
	}
}
