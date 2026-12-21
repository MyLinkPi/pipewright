package httpapi

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/hookinvocation"
	"github.com/huangchengsir/pipewright/internal/project"
)

// hookInvocationSummaryDTO 是列表/子调用使用的轻量摘要;原始 Body/请求/响应只在详情下发。
type hookInvocationSummaryDTO struct {
	ID               string         `json:"id"`
	ParentID         *string        `json:"parentId"`
	RunID            *string        `json:"runId"`
	StageID          *string        `json:"stageId"`
	StageName        *string        `json:"stageName"`
	JobID            *string        `json:"jobId"`
	Type             string         `json:"type"`
	Status           string         `json:"status"`
	CorrelationID    *string        `json:"correlationId"`
	Attempt          int            `json:"attempt"`
	Context          map[string]any `json:"context"`
	Error            *string        `json:"error"`
	StartedAt        string         `json:"startedAt"`
	FinishedAt       *string        `json:"finishedAt"`
	DurationMS       *int64         `json:"durationMs"`
	RawBodySize      int64          `json:"rawBodySize"`
	RawBodyTruncated bool           `json:"rawBodyTruncated"`
	// Outcome 是「结果」列直接展示的结果码,仅在后端写明了处理结果时下发:webhook.receive 的
	// accepted / duplicate / no_branch_match …(失败时为错误码),或其它类型显式跳过的原因。
	Outcome *string `json:"outcome,omitempty"`
	// Webhook 仅 webhook.receive 有:触发分支与提交。
	Webhook *hookWebhookSummaryDTO `json:"webhook,omitempty"`
}

// hookWebhookSummaryDTO 是 webhook.receive 的触发引用;原始 response 仍只在详情下发。
type hookWebhookSummaryDTO struct {
	Branch *string `json:"branch,omitempty"`
	Commit *string `json:"commit,omitempty"`
}

type hookInvocationListDTO struct {
	Items      []hookInvocationSummaryDTO `json:"items"`
	NextBefore *string                    `json:"nextBefore"`
}

type hookInvocationDetailDTO struct {
	hookInvocationSummaryDTO
	Request         map[string]any `json:"request"`
	Response        map[string]any `json:"response"`
	RawBodyText     *string        `json:"rawBodyText,omitempty"`
	RawBodyBase64   *string        `json:"rawBodyBase64,omitempty"`
	RawBodyEncoding string         `json:"rawBodyEncoding"`
}

type hookInvocationDetailResultDTO struct {
	Item     hookInvocationDetailDTO    `json:"item"`
	Children []hookInvocationSummaryDTO `json:"children"`
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func toHookInvocationSummaryDTO(r *hookinvocation.Record) hookInvocationSummaryDTO {
	dto := hookInvocationSummaryDTO{
		ID: r.ID, ParentID: nullableString(r.ParentID), RunID: nullableString(r.RunID),
		StageID: nullableString(r.StageID), StageName: nullableString(r.StageName), JobID: nullableString(r.JobID),
		Type: r.Type, Status: r.Status, CorrelationID: nullableString(r.CorrelationID), Attempt: r.Attempt,
		Context: r.Context, StartedAt: r.StartedAt.UTC().Format(time.RFC3339Nano),
		RawBodySize: r.RawBodySize, RawBodyTruncated: r.RawBodyTruncated,
		Outcome: nullableString(invocationOutcome(r)),
	}
	if r.Type == hookinvocation.TypeWebhookReceive {
		wh := &hookWebhookSummaryDTO{
			Branch: nullableString(responseString(r.Response, "branch")),
			Commit: nullableString(responseString(r.Response, "commit")),
		}
		if wh.Branch != nil || wh.Commit != nil {
			dto.Webhook = wh
		}
	}
	if r.Context == nil {
		dto.Context = map[string]any{}
	}
	if r.Error != "" {
		dto.Error = &r.Error
	}
	if r.FinishedAt != nil {
		finished := r.FinishedAt.UTC().Format(time.RFC3339Nano)
		dto.FinishedAt = &finished
		dto.DurationMS = &r.DurationMS
	}
	return dto
}

// invocationOutcome 提取列表「结果」列的结果码:response.outcome(webhook.receive 的处理结果)优先,
// 其次 response.errorCode(验签失败等)与 response.reason(未路由/全部渠道跳过等),再退到
// context.skipReason(显式跳过);都没有返回空,DTO 不下发该字段。
func invocationOutcome(r *hookinvocation.Record) string {
	for _, key := range []string{"outcome", "errorCode", "reason"} {
		if v := responseString(r.Response, key); v != "" {
			return v
		}
	}
	if r.Status == hookinvocation.StatusSkipped {
		v, _ := r.Context["skipReason"].(string)
		return strings.TrimSpace(v)
	}
	return ""
}

func responseString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func toHookInvocationDetailDTO(r *hookinvocation.Record) hookInvocationDetailDTO {
	dto := hookInvocationDetailDTO{
		hookInvocationSummaryDTO: toHookInvocationSummaryDTO(r),
		Request:                  r.Request, Response: r.Response, RawBodyEncoding: r.RawBodyEncoding,
	}
	if dto.Request == nil {
		dto.Request = map[string]any{}
	}
	if dto.Response == nil {
		dto.Response = map[string]any{}
	}
	if len(r.RawBody) > 0 {
		if r.RawBodyEncoding == "base64" {
			encoded := base64.StdEncoding.EncodeToString(r.RawBody)
			dto.RawBodyBase64 = &encoded
		} else {
			text := string(r.RawBody)
			dto.RawBodyText = &text
		}
	}
	return dto
}

func makeListHookInvocationsHandler(store *hookinvocation.Store, projects project.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeError(w, http.StatusServiceUnavailable, "hook_invocations_unavailable", "Hook 调用记录服务未初始化")
			return
		}
		projectID := strings.TrimSpace(chi.URLParam(r, "id"))
		if projectID == "" {
			writeError(w, http.StatusNotFound, "project_not_found", "项目不存在")
			return
		}
		if projects != nil {
			if _, err := projects.Get(r.Context(), projectID); err != nil {
				writeError(w, http.StatusNotFound, "project_not_found", "项目不存在")
				return
			}
		}
		q := r.URL.Query()
		res, err := store.List(r.Context(), hookinvocation.ListFilter{
			ProjectID: projectID,
			Type:      strings.TrimSpace(q.Get("type")),
			Status:    strings.TrimSpace(q.Get("status")),
			RunID:     strings.TrimSpace(q.Get("runId")),
			Before:    strings.TrimSpace(q.Get("before")),
			Limit:     atoiDefault(q.Get("limit"), 0),
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "服务器内部错误")
			return
		}
		items := make([]hookInvocationSummaryDTO, 0, len(res.Items))
		for i := range res.Items {
			items = append(items, toHookInvocationSummaryDTO(&res.Items[i]))
		}
		writeJSON(w, http.StatusOK, hookInvocationListDTO{Items: items, NextBefore: nullableString(res.NextBefore)})
	}
}

func makeGetHookInvocationHandler(store *hookinvocation.Store, projects project.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if store == nil {
			writeError(w, http.StatusServiceUnavailable, "hook_invocations_unavailable", "Hook 调用记录服务未初始化")
			return
		}
		projectID := strings.TrimSpace(chi.URLParam(r, "id"))
		if projectID == "" {
			writeError(w, http.StatusNotFound, "project_not_found", "项目不存在")
			return
		}
		if projects != nil {
			if _, err := projects.Get(r.Context(), projectID); err != nil {
				writeError(w, http.StatusNotFound, "project_not_found", "项目不存在")
				return
			}
		}
		id := strings.TrimSpace(chi.URLParam(r, "invocationId"))
		item, err := store.Get(r.Context(), projectID, id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeError(w, http.StatusNotFound, "hook_invocation_not_found", "Hook 调用记录不存在")
				return
			}
			writeError(w, http.StatusInternalServerError, "internal", "服务器内部错误")
			return
		}
		children, err := store.List(r.Context(), hookinvocation.ListFilter{
			ProjectID: projectID, ParentID: item.ID, Limit: 200,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "服务器内部错误")
			return
		}
		childItems := make([]hookInvocationSummaryDTO, 0, len(children.Items))
		for i := range children.Items {
			childItems = append(childItems, toHookInvocationSummaryDTO(&children.Items[i]))
		}
		writeJSON(w, http.StatusOK, hookInvocationDetailResultDTO{
			Item: toHookInvocationDetailDTO(item), Children: childItems,
		})
	}
}
