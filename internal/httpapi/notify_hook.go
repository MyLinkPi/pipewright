package httpapi

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/approval"
	"github.com/huangchengsir/pipewright/internal/hookinvocation"
	"github.com/huangchengsir/pipewright/internal/notify"
	"github.com/huangchengsir/pipewright/internal/run"
)

// NewNotifyHook 把 run.Service + notify.Service 适配为 run.WorkerPool 的 best-effort 通知钩子。
// 可选 recorder 记录事件路由和逐渠道真实结果;nil 时行为不变。
func NewNotifyHook(runs run.Service, notifySvc notify.Service, secretSrc *RunSecretSource, recorders ...hookinvocation.Recorder) func(ctx context.Context, runID, finalStatus string) {
	var recorder hookinvocation.Recorder
	if len(recorders) > 0 {
		recorder = recorders[0]
	}
	return func(ctx context.Context, runID, finalStatus string) {
		if runs == nil || notifySvc == nil {
			return
		}
		// best-effort:自带超时;父 ctx 取消(停机)时一并取消。
		hookCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		var (
			projectID, projectName, branch, commit, errorSummary string
			durationMs                                           int64
		)
		if r, err := runs.Get(hookCtx, runID); err != nil {
			log.Printf("[notify] run %s: 取运行元数据失败(用降级 vars):%v", runID, err)
		} else {
			projectID = r.ProjectID
			projectName = r.ProjectName
			branch = r.Trigger.Branch
			commit = r.Trigger.Commit
			durationMs = runDurationMs(r)
			// errorSummary 出网脱敏(红线修):先用该 run 真实凭据 Masker 替换(项目/registry/secret
			// 变量的明文),再过 notify 的关键字/形态正则兜底——双层确保通知正文绝无明文凭据。
			errorSummary = maskerFor(hookCtx, secretSrc, runID).Scrub(notify.SummarizeFailure(r.FailureLog))
		}
		event, ok := eventForStatus(finalStatus)
		input := hookinvocation.Input{
			Type: hookinvocation.TypeRunNotify, ProjectID: projectID, RunID: runID,
			ParentID: hookinvocation.ParentID(ctx),
			Context:  map[string]any{"event": event, "finalStatus": finalStatus},
		}
		if !ok {
			input.Context["event"] = ""
			hookinvocation.Skip(hookCtx, recorder, input, "no_event_for_status")
			return // 无对应事件:不发。
		}

		vars := notify.TemplateVars{
			Project:      projectName,
			Branch:       branch,
			Commit:       notify.ShortCommit(commit),
			Status:       finalStatus,
			Event:        event,
			RunID:        runID,
			ErrorSummary: errorSummary,
		}
		if durationMs > 0 {
			vars.DurationMs = strconv.FormatInt(durationMs, 10)
		}
		input.Request = notifyVarsRequest(vars)
		inv := hookinvocation.Begin(hookCtx, recorder, input)
		routeNotifyAndRecord(hookCtx, recorder, notifySvc, inv, projectID, event, vars)
	}
}

// approvalLinkTTL 是签名审批链接的有效期(审批人节奏可较慢,与门兜底超时一致)。
const approvalLinkTTL = 24 * time.Hour

// NewApprovalNotifier 构造审批门「需要审批」通知钩子(供 main 注入 NewApprovalGate)。
// 可选 recorder 记录异步路由及逐渠道结果;签名链接/token 不进入记录。
func NewApprovalNotifier(notifySvc notify.Service, signer *approval.Signer, publicURL func(context.Context) string, runs run.Service, recorders ...hookinvocation.Recorder) ApprovalNotifier {
	if notifySvc == nil || signer == nil || !signer.Enabled() || publicURL == nil {
		return nil
	}
	var recorder hookinvocation.Recorder
	if len(recorders) > 0 {
		recorder = recorders[0]
	}
	return func(ctx context.Context, projectID, projectName, runID, stageID string) {
		base := strings.TrimRight(strings.TrimSpace(publicURL(ctx)), "/")
		input := hookinvocation.Input{
			Type: hookinvocation.TypeApprovalNotify, ProjectID: projectID, RunID: runID, StageID: stageID,
			Context: map[string]any{"event": notify.EventApprovalRequired, "status": "waiting_approval"},
		}
		if base == "" {
			hookinvocation.Skip(ctx, recorder, input, "public_url_not_configured")
			return
		}
		token := signer.Sign(runID, stageID, time.Now().Add(approvalLinkTTL))
		if token == "" {
			hookinvocation.Skip(ctx, recorder, input, "approval_link_unavailable")
			return
		}
		link := base + "/approvals?token=" + url.QueryEscape(token)

		vars := notify.TemplateVars{
			Project:   projectName,
			Status:    "waiting_approval",
			Event:     notify.EventApprovalRequired,
			RunID:     runID,
			ActionURL: link,
		}
		if runs != nil {
			if r, err := runs.Get(ctx, runID); err == nil && r != nil {
				vars.Branch = r.Trigger.Branch
				vars.Commit = notify.ShortCommit(r.Trigger.Commit)
				if len(r.Trigger.Params) > 0 {
					vars.Params = r.Trigger.Params
				}
			}
			if reports, rerr := runs.ListTestReports(ctx, runID); rerr == nil {
				var b strings.Builder
				for i, tr := range reports {
					if i > 0 {
						b.WriteString(";")
					}
					fmt.Fprintf(&b, "%s:%d 通过/%d 失败/%d 跳过", tr.StageName, tr.Passed, tr.Failed, tr.Skipped)
					if tr.GateReason != "" {
						b.WriteString("(")
						b.WriteString(tr.GateReason)
						b.WriteString(")")
					}
				}
				if b.Len() > 0 {
					vars.TestSummary = b.String()
					vars.ReportURL = base + "/runs/" + runID
				}
			}
		}
		input.Request = notifyVarsRequest(vars)
		inv := hookinvocation.Begin(ctx, recorder, input)

		// 异步发:门随后阻塞等待决定,通知不应拖慢进入等待。脱离父 ctx + 30s 超时。
		go func() {
			hookCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			defer func() {
				if rec := recover(); rec != nil {
					inv.Fail(hookCtx, fmt.Errorf("approval notify panic: %v", rec), nil)
					panic(rec)
				}
			}()
			routeNotifyAndRecord(hookCtx, recorder, notifySvc, inv, projectID, notify.EventApprovalRequired, vars)
		}()
	}
}

// notifyVarsRequest 只保存调试所需的变量;ActionURL 由记录器按键名脱敏。
func notifyVarsRequest(vars notify.TemplateVars) map[string]any {
	return map[string]any{
		"event": vars.Event, "status": vars.Status, "project": vars.Project,
		"branch": vars.Branch, "commit": vars.Commit, "durationMs": vars.DurationMs,
		"errorSummary": vars.ErrorSummary, "actionUrl": vars.ActionURL,
		"testSummary": vars.TestSummary, "reportUrl": vars.ReportURL,
	}
}

// routeNotifyAndRecord 执行路由并回填父/子记录;不改变原通知 best-effort 语义。
func routeNotifyAndRecord(ctx context.Context, rec hookinvocation.Recorder, svc notify.Service, inv *hookinvocation.Invocation, projectID, event string, vars notify.TemplateVars) {
	detailed, ok := svc.(notify.RouteDetailService)
	if !ok {
		err := svc.RouteEventForProject(ctx, projectID, event, vars)
		if err != nil {
			inv.Fail(ctx, err, map[string]any{"deliveryResultsAvailable": false})
			return
		}
		inv.Succeed(ctx, map[string]any{"deliveryResultsAvailable": false})
		return
	}
	report, err := detailed.RouteEventForProjectDetailed(ctx, projectID, event, vars)
	if err != nil {
		inv.Fail(ctx, err, map[string]any{"deliveryResultsAvailable": true})
		return
	}
	status, response, errText := notifyReportResult(report)
	inv.Finish(ctx, status, response, errText)
	recordNotifyDeliveries(ctx, rec, inv.ID(), projectID, event, report)
}

func notifyReportResult(report *notify.RouteReport) (string, map[string]any, string) {
	if report == nil {
		return hookinvocation.StatusUnknown, map[string]any{"deliveryResultsAvailable": false}, ""
	}
	deliveries := make([]map[string]any, 0, len(report.Deliveries))
	success, failed, skipped := 0, 0, 0
	var firstErr string
	for _, d := range report.Deliveries {
		deliveries = append(deliveries, map[string]any{
			"channelId": d.ChannelID, "status": d.Status, "reason": d.Reason,
			"error": d.Error, "durationMs": d.DurationMS,
		})
		switch d.Status {
		case "success":
			success++
		case "failed":
			failed++
			if firstErr == "" {
				firstErr = d.Error
			}
		default:
			skipped++
		}
	}
	response := map[string]any{"scope": report.Scope, "deliveries": deliveries, "deliveryResultsAvailable": true}
	if report.RouteError != "" {
		response["reason"] = "route_query_failed"
		return hookinvocation.StatusFailed, response, report.RouteError
	}
	if len(report.Deliveries) == 0 {
		response["reason"] = "no_routes"
		return hookinvocation.StatusSkipped, response, ""
	}
	switch {
	case failed > 0 && success > 0:
		return hookinvocation.StatusPartialFailed, response, firstErr
	case failed > 0:
		return hookinvocation.StatusFailed, response, firstErr
	case success == 0:
		response["reason"] = "all_channels_skipped"
		return hookinvocation.StatusSkipped, response, ""
	default:
		return hookinvocation.StatusSuccess, response, ""
	}
}

func recordNotifyDeliveries(ctx context.Context, rec hookinvocation.Recorder, parentID, projectID, event string, report *notify.RouteReport) {
	if report == nil {
		return
	}
	for _, d := range report.Deliveries {
		status := d.Status
		if status == "skipped" {
			status = hookinvocation.StatusSkipped
		}
		child := hookinvocation.Begin(ctx, rec, hookinvocation.Input{
			Type: hookinvocation.TypeNotificationDelivery, ParentID: parentID, ProjectID: projectID,
			CorrelationID: parentID, StartedAt: d.StartedAt,
			Context: map[string]any{"event": event, "scope": report.Scope, "reason": d.Reason},
			Request: map[string]any{"channelId": d.ChannelID},
		})
		child.FinishAt(ctx, status, map[string]any{"channelId": d.ChannelID, "reason": d.Reason}, d.Error, d.FinishedAt)
	}
}

// eventForStatus 把 run 终态映射为冻结的通知事件;无对应事件返回 ("", false)。
func eventForStatus(status string) (string, bool) {
	switch status {
	case run.StatusSuccess:
		return notify.EventBuildSucceeded, true
	case run.StatusFailed:
		return notify.EventBuildFailed, true
	case run.StatusPartialFailed:
		return notify.EventDeployFailed, true
	case run.StatusRolledBack:
		return notify.EventRollback, true
	default:
		return "", false
	}
}

// runDurationMs 计算运行耗时(毫秒);缺 StartedAt/FinishedAt 时返回 0(payload 据此省略)。
func runDurationMs(r *run.Run) int64 {
	if r == nil || r.StartedAt == nil || r.FinishedAt == nil {
		return 0
	}
	d := r.FinishedAt.Sub(*r.StartedAt)
	if d <= 0 {
		return 0
	}
	return d.Milliseconds()
}
