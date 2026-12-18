// Package hookinvocation 记录流水线生命周期 Hook 的逐次调用,供项目内调试与排障。
//
// 它只做观测:记录失败绝不改变原 Hook 的行为。webhook_deliveries 仍是独立的幂等账本,
// 本包不参与去重,也不以 (runId,type) 伪造 exactly-once。
package hookinvocation

import (
	"context"
	"time"
)

// Hook 类型(稳定枚举;界面筛选与持久化共用)。
const (
	TypeWebhookReceive       = "webhook.receive"
	TypeStagePost            = "stage.post"
	TypeStageNotify          = "stage.notify"
	TypeTerminalDispatch     = "run.terminal.dispatch"
	TypeRunNotify            = "run.notify"
	TypeNotificationDelivery = "notification.delivery"
	TypeRunPRStatus          = "run.pr_status"
	TypeRunChain             = "run.chain"
	TypeRunDiagnose          = "run.diagnose"
	TypeDeployDiagnose       = "deploy.diagnose"
	TypeApprovalGate         = "approval.gate"
	TypeApprovalNotify       = "approval.notify"
	TypeMeshTrigger          = "mesh.trigger"
	TypeMeshSharedBuild      = "mesh.shared_build"
)

// 调用状态。
const (
	StatusRunning       = "running"
	StatusSuccess       = "success"
	StatusFailed        = "failed"
	StatusPartialFailed = "partial_failed"
	StatusSkipped       = "skipped"
	StatusUnknown       = "unknown"
)

// 原始内容上限。超限时保存前缀并显式标记,绝不无界复制请求/响应。
const (
	MaxRawBodyBytes = 64 << 10
	MaxJSONBytes    = 64 << 10
	MaxErrorBytes   = 8 << 10
)

// Input 是一次调用的初始信息。ProjectID 可空(无法归属项目的调用不进入项目页);
// RawHeaders 会先脱敏再序列化;RawBody 原样按字节截断保存。
type Input struct {
	Type          string
	ProjectID     string
	RunID         string
	StageID       string
	StageName     string
	JobID         string
	ParentID      string
	CorrelationID string
	Attempt       int
	Context       map[string]any
	Request       map[string]any
	RawHeaders    map[string][]string
	RawBody       []byte
	StartedAt     time.Time
}

// Invocation 是 Begin 返回的进行中调用;nil 可安全调用 Finish/Succeed/Fail。
type Invocation struct {
	id        string
	store     *Store
	startedAt time.Time
}

// ID 返回调用 id;nil 返回空串,便于父记录关联。
func (i *Invocation) ID() string {
	if i == nil {
		return ""
	}
	return i.id
}

// Recorder 是生产者依赖的最小接口,便于测试注入;*Store 实现。
type Recorder interface {
	Begin(ctx context.Context, in Input) *Invocation
	Skip(ctx context.Context, in Input, reason string)
}

// Begin 允许生产者省略 recorder;nil 时安全返回 nil。
func Begin(ctx context.Context, rec Recorder, in Input) *Invocation {
	if rec == nil {
		return nil
	}
	return rec.Begin(ctx, in)
}

// Skip 允许生产者省略 recorder。
func Skip(ctx context.Context, rec Recorder, in Input, reason string) {
	if rec != nil {
		rec.Skip(ctx, in, reason)
	}
}

type parentIDKey struct{}

// WithParentID 把组合调用的父 id 放入 ctx,供下游生产者建立父子关系。
func WithParentID(ctx context.Context, id string) context.Context {
	if ctx == nil || id == "" {
		return ctx
	}
	return context.WithValue(ctx, parentIDKey{}, id)
}

// ParentID 读取当前组合调用的父 id;无则空。
func ParentID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(parentIDKey{}).(string)
	return id
}

// Record 是单次调用的完整读模型。
type Record struct {
	ID               string
	ParentID         string
	ProjectID        string
	RunID            string
	StageID          string
	StageName        string
	JobID            string
	Type             string
	Status           string
	CorrelationID    string
	Attempt          int
	Context          map[string]any
	Request          map[string]any
	Response         map[string]any
	RawBody          []byte
	RawBodyEncoding  string
	RawBodySize      int64
	RawBodyTruncated bool
	Error            string
	StartedAt        time.Time
	FinishedAt       *time.Time
	DurationMS       int64
}

// ListFilter 是项目内列表筛选;ProjectID 必填。
type ListFilter struct {
	ProjectID string
	Type      string
	Status    string
	RunID     string
	ParentID  string
	Before    string
	Limit     int
}

// ListResult 是稳定游标分页结果。
type ListResult struct {
	Items      []Record
	NextBefore string
}
