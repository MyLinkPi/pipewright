package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/pveadmin"
	"github.com/huangchengsir/pipewright/internal/runner"
	"github.com/huangchengsir/pipewright/internal/target"
)

// trimPtr 对非 nil 的字符串指针做 TrimSpace(nil 保持 nil = 不修改;空串 = 清除绑定)。
func trimPtr(p *string) *string {
	if p == nil {
		return nil
	}
	s := strings.TrimSpace(*p)
	return &s
}

// serverJumpDTO 是跳板链中一跳的响应体(仅 ID 引用,无明文)。
type serverJumpDTO struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	User         string `json:"user"`
	CredentialID string `json:"credentialId"`
}

// serverDTO 是服务器对外响应体(冻结契约;camelCase;无明文/无私钥/无口令)。
type serverDTO struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	User           string `json:"user"`
	CredentialID   string `json:"credentialId"`
	CredentialName string `json:"credentialName"`
	// SudoCredentialID 是可选的 sudo_password 凭据引用(空 = 不使用密码 sudo;仅展示引用,无明文)。
	SudoCredentialID   string `json:"sudoCredentialId"`
	SudoCredentialName string `json:"sudoCredentialName"`
	// Jumps 是可选 SSH 跳板链(按连接顺序;空数组 = 直连)。
	Jumps     []serverJumpDTO `json:"jumps"`
	Labels    string          `json:"labels"`
	MaxBuilds int             `json:"maxBuilds"`
	Priority  int             `json:"priority"`
	// Gpu 标记该机带显卡/NPU:开启后多机状态总览额外经 `nvtop -s`(优先)或 `npu-smi info`(回退)采集指标(纯监控开关)。
	Gpu bool `json:"gpu"`
	// SharedBuild 标记该机为集群级共享构建机(0086):集群中经 build ACL 授权的对端环境
	// 可用 `peer:<本端名>` 选择器把构建任务派到该机(与本端任务同一 FIFO 排队;本端构建/
	// 部署不变,对端只能构建)。要求 labels 非空。
	SharedBuild bool `json:"sharedBuild"`
	// PoolID/PoolName/Kind 是系统管理放置字段(0084 服务器池;kind=pve_node 的机器
	// 不允许作为构建/部署/应用部署目标,前端目标选择器按 kind 过滤)。
	PoolID    string `json:"poolId"`
	PoolName  string `json:"poolName"`
	Kind      string `json:"kind"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

// toServerDTO 把领域 Server 转为契约 DTO。
func toServerDTO(s *target.Server) serverDTO {
	jumps := make([]serverJumpDTO, 0, len(s.Jumps))
	for _, j := range s.Jumps {
		jumps = append(jumps, serverJumpDTO{
			Host:         j.Host,
			Port:         j.Port,
			User:         j.User,
			CredentialID: j.CredentialID,
		})
	}
	return serverDTO{
		ID:                 s.ID,
		Name:               s.Name,
		Host:               s.Host,
		Port:               s.Port,
		User:               s.User,
		CredentialID:       s.CredentialID,
		CredentialName:     s.CredentialName,
		SudoCredentialID:   s.SudoCredentialID,
		SudoCredentialName: s.SudoCredentialName,
		Jumps:              jumps,
		Labels:             s.Labels,
		MaxBuilds:          s.MaxBuilds,
		Priority:           s.Priority,
		Gpu:                s.Gpu,
		SharedBuild:        s.SharedBuild,
		PoolID:             s.PoolID,
		PoolName:           s.PoolName,
		Kind:               s.Kind,
		CreatedAt:          s.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:          s.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

// serverTestDTO 是测试连接响应体(冻结契约)。error 失败时为人读串、成功时为 null。
type serverTestDTO struct {
	OK        bool    `json:"ok"`
	LatencyMs int64   `json:"latencyMs"`
	Output    string  `json:"output"`
	Error     *string `json:"error"`
}

// serverJumpInput 是创建/更新请求体中一跳的入参形态(仅 ID 引用,无明文)。
type serverJumpInput struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	User         string `json:"user"`
	CredentialID string `json:"credentialId"`
}

// toDomainJumps 把请求体的跳板链转为领域入参。
func toDomainJumps(in []serverJumpInput) []target.ServerJump {
	out := make([]target.ServerJump, len(in))
	for i, j := range in {
		out[i] = target.ServerJump{
			Host:         j.Host,
			Port:         j.Port,
			User:         j.User,
			CredentialID: j.CredentialID,
		}
	}
	return out
}

// writeServerError 把领域错误映射为契约错误码/状态码;绝不回显明文/私钥/口令/栈。
func writeServerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, target.ErrVaultUnconfigured):
		writeError(w, http.StatusServiceUnavailable, "vault_unconfigured", "保险库未配置 master key,无法取 SSH 凭据")
	case errors.Is(err, target.ErrNotFound):
		writeError(w, http.StatusNotFound, "server_not_found", "服务器不存在")
	case errors.Is(err, target.ErrCredentialNotFound):
		writeError(w, http.StatusUnprocessableEntity, "credential_error", "引用的 SSH 凭据不存在")
	case errors.Is(err, target.ErrCredentialTypeMismatch):
		writeError(w, http.StatusUnprocessableEntity, "credential_error", "凭据类型与用途不符(sudo 凭据须为「sudo 密码」类型;跳板凭据须为「SSH 密钥」或「SSH 密码」类型)")
	case errors.Is(err, target.ErrEmptyName):
		writeError(w, http.StatusBadRequest, "invalid_server", "服务器名称不能为空")
	case errors.Is(err, target.ErrEmptyHost):
		writeError(w, http.StatusBadRequest, "invalid_server", "主机地址不能为空")
	case errors.Is(err, target.ErrEmptyUser):
		writeError(w, http.StatusBadRequest, "invalid_server", "登录用户不能为空")
	case errors.Is(err, target.ErrEmptyCredentialID):
		writeError(w, http.StatusBadRequest, "invalid_server", "请选择 SSH 凭据")
	case errors.Is(err, target.ErrInvalidPort):
		writeError(w, http.StatusBadRequest, "invalid_server", "端口必须在 1..65535 之间")
	case errors.Is(err, target.ErrInvalidJump):
		writeError(w, http.StatusBadRequest, "invalid_server", "跳板配置无效:每跳需主机、用户与 SSH 凭据,端口 1..65535,最多 5 跳")
	case errors.Is(err, target.ErrSharedNeedsLabels):
		writeError(w, http.StatusBadRequest, "invalid_server", "开启集群共享构建机前需先打构建机标签(对端环境靠标签选中该机)")
	default:
		// 内部错误:不泄漏细节。
		writeError(w, http.StatusInternalServerError, "internal", "服务器内部错误")
	}
}

// validateRunnerPoolFields 校验构建机池写入字段(FR-8-19):标签字符集/规模(runner 域规则)、
// 槽位 0..64、优先级 0..100。返回的错误文案直接面向用户(写入 400)。
func validateRunnerPoolFields(labels string, maxBuilds, priority int) error {
	if err := runner.ValidateLabels(labels); err != nil {
		return errors.New("标签非法:应为逗号分隔的 tag 或 k=v 项(如 linux,arch=arm64),每项字母数字开头、可含 . _ -")
	}
	if maxBuilds < 0 || maxBuilds > 64 {
		return errors.New("并发构建槽位必须在 0..64 之间(0 = 用全局默认)")
	}
	if priority < 0 || priority > 100 {
		return errors.New("调度优先级必须在 0..100 之间(数值越大越优先)")
	}
	return nil
}

// makeListServersHandler 返回 GET /api/servers handler → { items: [...] }。
func makeListServersHandler(svc target.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务器服务未初始化")
			return
		}
		servers, err := svc.List(r.Context())
		if err != nil {
			writeServerError(w, err)
			return
		}
		out := make([]serverDTO, 0, len(servers))
		for _, s := range servers {
			out = append(out, toServerDTO(s))
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": out})
	}
}

// makeGetServerHandler 返回 GET /api/servers/{id} handler。
func makeGetServerHandler(svc target.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务器服务未初始化")
			return
		}
		s, err := svc.Get(r.Context(), chi.URLParam(r, "id"))
		if err != nil {
			writeServerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, toServerDTO(s))
	}
}

// makeCreateServerHandler 返回 POST /api/servers handler。
// makeCreateServerHandler 返回 POST /api/servers handler。pves 非 nil 时登记成功后
// 同步触发 PVE 探测(25s 上限、响应结束不中断;探测尽力而为:失败仅不加 pveDiscovery
// 字段,绝不令登记失败——对齐 appstore 自动登记链路的容错语义)。
func makeCreateServerHandler(svc target.Service, pves pveadmin.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务器服务未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
		var req struct {
			Name             string            `json:"name"`
			Host             string            `json:"host"`
			Port             int               `json:"port"`
			User             string            `json:"user"`
			CredentialID     string            `json:"credentialId"`
			SudoCredentialID string            `json:"sudoCredentialId"`
			Jumps            []serverJumpInput `json:"jumps"`
			Labels           string            `json:"labels"`
			MaxBuilds        int               `json:"maxBuilds"`
			Priority         int               `json:"priority"`
			Gpu              bool              `json:"gpu"`
			SharedBuild      bool              `json:"sharedBuild"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		if err := validateRunnerPoolFields(req.Labels, req.MaxBuilds, req.Priority); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_server", err.Error())
			return
		}
		s, err := svc.Create(r.Context(), target.CreateInput{
			Name:             req.Name,
			Host:             req.Host,
			Port:             req.Port,
			User:             req.User,
			CredentialID:     req.CredentialID,
			SudoCredentialID: strings.TrimSpace(req.SudoCredentialID),
			Jumps:            toDomainJumps(req.Jumps),
			Labels:           req.Labels,
			MaxBuilds:        req.MaxBuilds,
			Priority:         req.Priority,
			Gpu:              req.Gpu,
			SharedBuild:      req.SharedBuild,
		})
		if err != nil {
			writeServerError(w, err)
			return
		}
		// PVE 探测(尽力而为):非 PVE / 探测不可达 → pveDiscovery 缺省(null)。
		var disco *pveadmin.DiscoveryResult
		if pves != nil {
			pctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 25*time.Second)
			d, derr := pves.OnServerRegistered(pctx, s.ID)
			cancel()
			if derr == nil {
				disco = d
			}
			if disco != nil {
				// 探测会改放置字段(归池/kind),重取一次让响应反映纳管后状态。
				if fresh, gerr := svc.Get(r.Context(), s.ID); gerr == nil {
					s = fresh
				}
			}
		}
		writeJSON(w, http.StatusCreated, struct {
			serverDTO
			PVEDiscovery *pveadmin.DiscoveryResult `json:"pveDiscovery"`
		}{toServerDTO(s), disco})
	}
}

// makeUpdateServerHandler 返回 PUT /api/servers/{id} handler。
func makeUpdateServerHandler(svc target.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务器服务未初始化")
			return
		}
		id := chi.URLParam(r, "id")
		r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
		var req struct {
			Name             *string            `json:"name"`
			Host             *string            `json:"host"`
			Port             *int               `json:"port"`
			User             *string            `json:"user"`
			CredentialID     *string            `json:"credentialId"`
			SudoCredentialID *string            `json:"sudoCredentialId"`
			Jumps            *[]serverJumpInput `json:"jumps"`
			Labels           *string            `json:"labels"`
			MaxBuilds        *int               `json:"maxBuilds"`
			Priority         *int               `json:"priority"`
			Gpu              *bool              `json:"gpu"`
			SharedBuild      *bool              `json:"sharedBuild"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		// 只校验显式传入的构建机池字段(部分更新语义)。
		if req.Labels != nil || req.MaxBuilds != nil || req.Priority != nil {
			labels := ""
			if req.Labels != nil {
				labels = *req.Labels
			}
			maxBuilds, priority := 0, 0
			if req.MaxBuilds != nil {
				maxBuilds = *req.MaxBuilds
			}
			if req.Priority != nil {
				priority = *req.Priority
			}
			if err := validateRunnerPoolFields(labels, maxBuilds, priority); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_server", err.Error())
				return
			}
		}
		// Jumps:请求体未带 = 不修改;带了(含空数组)= 整体替换。
		var jumps *[]target.ServerJump
		if req.Jumps != nil {
			dj := toDomainJumps(*req.Jumps)
			jumps = &dj
		}
		s, err := svc.Update(r.Context(), id, target.UpdateInput{
			Name:             req.Name,
			Host:             req.Host,
			Port:             req.Port,
			User:             req.User,
			CredentialID:     req.CredentialID,
			SudoCredentialID: trimPtr(req.SudoCredentialID),
			Jumps:            jumps,
			Labels:           req.Labels,
			MaxBuilds:        req.MaxBuilds,
			Priority:         req.Priority,
			Gpu:              req.Gpu,
			SharedBuild:      req.SharedBuild,
		})
		if err != nil {
			writeServerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, toServerDTO(s))
	}
}

// makeDeleteServerHandler 返回 DELETE /api/servers/{id} handler。
func makeDeleteServerHandler(svc target.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务器服务未初始化")
			return
		}
		if err := svc.Delete(r.Context(), chi.URLParam(r, "id")); err != nil {
			writeServerError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// makeTestServerHandler 返回 POST /api/servers/{id}/test handler。
// 经 SSH 实连跑只读探测命令;失败映射为 200 + ok=false + 人读 error(绝不含凭据明文)。
// 仅服务器/凭据不存在、保险库未配置等定位类错误才走 writeServerError(404/422/503)。
func makeTestServerHandler(svc target.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务器服务未初始化")
			return
		}
		res, err := svc.Test(r.Context(), chi.URLParam(r, "id"))
		if err != nil {
			writeServerError(w, err)
			return
		}
		var errStr *string
		if res.Err != "" {
			s := res.Err
			errStr = &s
		}
		writeJSON(w, http.StatusOK, serverTestDTO{
			OK:        res.OK,
			LatencyMs: res.LatencyMs,
			Output:    res.Output,
			Error:     errStr,
		})
	}
}
