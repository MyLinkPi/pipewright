package hookinvocation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Store 读写 hook_invocations;NewStore 无 init 副作用。
type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// storedTimeLayout 是固定宽度 UTC 时间格式:列类型为 TEXT/VARCHAR,排序、游标比较与
// 保留期 cutoff 都按字典序进行,变长 RFC3339Nano(省略末尾零)会破坏时间顺序。
const storedTimeLayout = "2006-01-02T15:04:05.000000000Z"

func formatStoredTime(t time.Time) string { return t.UTC().Format(storedTimeLayout) }

var _ Recorder = (*Store)(nil)

// Begin 在外部动作前写入 running。写入失败只记日志并返回 nil,调用方可继续原 Hook。
func (s *Store) Begin(ctx context.Context, in Input) *Invocation {
	started := in.StartedAt.UTC()
	if started.IsZero() {
		started = time.Now().UTC()
	}
	in.StartedAt = started
	id := uuid.NewString()
	if !s.insert(ctx, id, in, StatusRunning, nil, "", &started) {
		return nil
	}
	return &Invocation{id: id, store: s, startedAt: started}
}

// Skip 记录一次明确未执行的调用;reason 必须非空。
func (s *Store) Skip(ctx context.Context, in Input, reason string) {
	if strings.TrimSpace(reason) == "" {
		reason = "skipped"
	}
	in.Context = withContextValue(in.Context, "skipReason", reason)
	now := in.StartedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	in.StartedAt = now
	_ = s.insert(ctx, uuid.NewString(), in, StatusSkipped, nil, "", &now)
}

func (s *Store) insert(ctx context.Context, id string, in Input, status string, response map[string]any, errText string, finished *time.Time) bool {
	if s == nil || s.db == nil {
		return false
	}
	writeCtx, cancel := limitedContext(ctx)
	defer cancel()

	started := in.StartedAt.UTC()
	if started.IsZero() {
		started = time.Now().UTC()
	}
	attempt := in.Attempt
	if attempt < 1 {
		attempt = 1
	}
	var project any
	if strings.TrimSpace(in.ProjectID) != "" {
		project = in.ProjectID
	}
	request := copyMap(in.Request)
	if len(in.RawHeaders) > 0 {
		request["headers"] = in.RawHeaders
	}
	requestJSON, _ := limitedJSON(request)
	contextJSON, _ := limitedJSON(in.Context)
	responseJSON := "{}"
	if response != nil {
		responseJSON, _ = limitedJSON(response)
	}
	raw, encoding, size, truncated := limitBody(in.RawBody)
	var finishedAt any
	if finished != nil {
		finishedAt = formatStoredTime(*finished)
	}
	now := formatStoredTime(time.Now())
	_, err := s.db.ExecContext(writeCtx, `INSERT INTO hook_invocations
		(id, parent_id, project_id, run_id, stage_id, stage_name, job_id, type, status,
		 correlation_id, attempt, context_json, request_json, response_json,
		 raw_body, raw_body_encoding, raw_body_size, raw_body_truncated, error,
		 started_at, finished_at, duration_ms, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, in.ParentID, project, in.RunID, in.StageID, in.StageName, in.JobID, in.Type, status,
		in.CorrelationID, attempt, contextJSON, requestJSON, responseJSON,
		raw, encoding, size, boolInt(truncated), truncateString(errText, MaxErrorBytes),
		formatStoredTime(started), finishedAt, durationMS(started, finished), now, now)
	if err != nil {
		log.Printf("[hookinvocation] 写调用记录失败(type=%s): %v", in.Type, err)
		return false
	}
	return true
}

// Finish 回填终态;nil receiver 安全,记录失败不影响原 Hook。
func (i *Invocation) Finish(ctx context.Context, status string, response map[string]any, errText string) {
	i.FinishAt(ctx, status, response, errText, time.Now())
}

// FinishAt 使用生产者已知的真实完成时间回填,适用于批量路由后补记的逐渠道调用。
func (i *Invocation) FinishAt(ctx context.Context, status string, response map[string]any, errText string, finished time.Time) {
	if i == nil || i.store == nil {
		return
	}
	switch status {
	case StatusSuccess, StatusFailed, StatusPartialFailed, StatusSkipped, StatusUnknown:
	default:
		status = StatusUnknown
	}
	if status == StatusFailed && strings.TrimSpace(errText) == "" {
		errText = "hook failed"
	}
	writeCtx, cancel := limitedContext(ctx)
	defer cancel()
	now := finished.UTC()
	responseJSON := "{}"
	if response != nil {
		responseJSON, _ = limitedJSON(response)
	}
	_, err := i.store.db.ExecContext(writeCtx, `UPDATE hook_invocations
		SET status = ?, response_json = ?, error = ?, finished_at = ?, duration_ms = ?, updated_at = ?
		WHERE id = ?`,
		status, responseJSON, truncateString(errText, MaxErrorBytes),
		formatStoredTime(now), durationMS(i.startedAt, &now), formatStoredTime(time.Now()), i.id)
	if err != nil {
		log.Printf("[hookinvocation] 回填调用结果失败(id=%s): %v", i.id, err)
	}
}

func (i *Invocation) Succeed(ctx context.Context, response map[string]any) {
	i.Finish(ctx, StatusSuccess, response, "")
}

// Discard 删除尚未完成且决定不保留的调试记录(如被限频的验签失败请求)。
func (i *Invocation) Discard(ctx context.Context) {
	if i == nil || i.store == nil {
		return
	}
	writeCtx, cancel := limitedContext(ctx)
	defer cancel()
	if _, err := i.store.db.ExecContext(writeCtx, `DELETE FROM hook_invocations WHERE id = ? AND status = ?`, i.id, StatusRunning); err != nil {
		log.Printf("[hookinvocation] 删除限频调用记录失败(id=%s): %v", i.id, err)
	}
}

// SetRunID 在调用创建运行后回填关联 id;nil 安全。
func (i *Invocation) SetRunID(ctx context.Context, runID string) {
	if i == nil || i.store == nil || runID == "" {
		return
	}
	writeCtx, cancel := limitedContext(ctx)
	defer cancel()
	if _, err := i.store.db.ExecContext(writeCtx, `UPDATE hook_invocations SET run_id = ?, updated_at = ? WHERE id = ?`,
		runID, formatStoredTime(time.Now()), i.id); err != nil {
		log.Printf("[hookinvocation] 更新关联运行失败(id=%s): %v", i.id, err)
	}
}

// SetCorrelation 在获得远端任务 id 后补充关联键;nil 安全。
func (i *Invocation) SetCorrelation(ctx context.Context, correlationID string) {
	if i == nil || i.store == nil || correlationID == "" {
		return
	}
	writeCtx, cancel := limitedContext(ctx)
	defer cancel()
	if _, err := i.store.db.ExecContext(writeCtx, `UPDATE hook_invocations SET correlation_id = ?, updated_at = ? WHERE id = ?`,
		correlationID, formatStoredTime(time.Now()), i.id); err != nil {
		log.Printf("[hookinvocation] 更新 correlation 失败(id=%s): %v", i.id, err)
	}
}

func (i *Invocation) Fail(ctx context.Context, err error, response map[string]any) {
	text := ""
	if err != nil {
		text = err.Error()
	}
	i.Finish(ctx, StatusFailed, response, text)
}

func limitedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

func withContextValue(in map[string]any, key string, value any) map[string]any {
	out := copyMap(in)
	out[key] = value
	return out
}

func copyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	return out
}

func limitedJSON(v any) (string, bool) {
	if v == nil {
		return "{}", false
	}
	b, err := json.Marshal(sanitizeValue(v))
	if err != nil {
		return `{}`, false
	}
	if len(b) <= MaxJSONBytes {
		return string(b), false
	}
	preview := truncateString(string(b), MaxJSONBytes-160)
	wrapper, _ := json.Marshal(map[string]any{
		"_truncated": true, "originalBytes": len(b), "preview": preview,
	})
	return string(wrapper), true
}

// sanitizeValue 按键名清除凭据/签名,并保留其存在性;RawBody 不经此函数(按原字节保存)。
func sanitizeValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, child := range val {
			if sensitiveKey(k) {
				if _, isBool := child.(bool); isBool || child == nil || child == "" {
					out[k] = child
				} else {
					out[k] = "[MASKED]"
				}
				continue
			}
			out[k] = sanitizeValue(child)
		}
		return out
	case map[string]string:
		out := make(map[string]any, len(val))
		for k, child := range val {
			if sensitiveKey(k) {
				out[k] = "[MASKED]"
			} else {
				out[k] = child
			}
		}
		return out
	case map[string][]string:
		out := make(map[string][]string, len(val))
		for k, child := range val {
			if sensitiveKey(k) {
				out[k] = []string{"[MASKED]"}
			} else {
				out[k] = append([]string(nil), child...)
			}
		}
		return out
	case []string:
		out := make([]string, len(val))
		copy(out, val)
		return out
	case []any:
		out := make([]any, len(val))
		for i, child := range val {
			out[i] = sanitizeValue(child)
		}
		return out
	default:
		return v
	}
}

func sensitiveKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "actionurl" || k == "signedurl" || k == "approvalurl" {
		return true
	}
	for _, part := range []string{"authorization", "cookie", "password", "secret", "signature", "token"} {
		if strings.Contains(k, part) {
			return true
		}
	}
	return false
}

func limitBody(body []byte) (stored []byte, encoding string, size int64, truncated bool) {
	size = int64(len(body))
	if len(body) == 0 {
		return nil, "", 0, false
	}
	if len(body) > MaxRawBodyBytes {
		body = body[:MaxRawBodyBytes]
		truncated = true
	}
	stored = append([]byte(nil), body...)
	if utf8.Valid(stored) {
		return stored, "utf-8", size, truncated
	}
	return stored, "base64", size, truncated
}

func truncateString(s string, limit int) string {
	if limit <= 0 || len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func durationMS(start time.Time, end *time.Time) int64 {
	if end == nil || end.Before(start) {
		return 0
	}
	return end.Sub(start).Milliseconds()
}

// InvocationByCorrelation 按 correlation 找最近一条进行中记录,供共享构建终态补记。
func (s *Store) InvocationByCorrelation(ctx context.Context, correlationID string) *Invocation {
	if s == nil || correlationID == "" {
		return nil
	}
	var id, startedAt string
	err := s.db.QueryRowContext(ctx, `SELECT id, started_at FROM hook_invocations
		WHERE correlation_id = ? ORDER BY started_at DESC LIMIT 1`, correlationID).Scan(&id, &startedAt)
	if err != nil {
		return nil
	}
	started, err := parseTime(startedAt)
	if err != nil {
		return nil
	}
	return &Invocation{id: id, store: s, startedAt: started}
}

// List 按项目稳定倒序分页;列表不加载 request/raw_body 大字段,只带 response 供提取结果码。
func (s *Store) List(ctx context.Context, f ListFilter) (*ListResult, error) {
	if strings.TrimSpace(f.ProjectID) == "" {
		return nil, errors.New("hookinvocation: project id required")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 30
	}
	if limit > 100 {
		limit = 100
	}
	conds := []string{"project_id = ?"}
	args := []any{f.ProjectID}
	if f.Type != "" {
		conds = append(conds, "type = ?")
		args = append(args, f.Type)
	}
	if f.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, f.Status)
	}
	if f.RunID != "" {
		conds = append(conds, "run_id = ?")
		args = append(args, f.RunID)
	}
	if f.ParentID != "" {
		conds = append(conds, "parent_id = ?")
		args = append(args, f.ParentID)
	}
	if f.Before != "" {
		var ts string
		err := s.db.QueryRowContext(ctx, `SELECT started_at FROM hook_invocations WHERE id = ? AND project_id = ?`, f.Before, f.ProjectID).Scan(&ts)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// 游标失效/不属于项目:从头开始,不把其他项目的时间戳当游标。
		case err != nil:
			return nil, fmt.Errorf("hookinvocation: resolve cursor: %w", err)
		default:
			conds = append(conds, "(started_at < ? OR (started_at = ? AND id < ?))")
			args = append(args, ts, ts, f.Before)
		}
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, `SELECT `+listColumns.selectList()+`
		FROM hook_invocations WHERE `+strings.Join(conds, " AND ")+`
		ORDER BY started_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("hookinvocation: list: %w", err)
	}
	defer func() { _ = rows.Close() }()

	items := make([]Record, 0, limit)
	for rows.Next() {
		rec, err := scanRecord(rows, listColumns)
		if err != nil {
			return nil, err
		}
		items = append(items, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hookinvocation: iterate: %w", err)
	}
	res := &ListResult{Items: items}
	if len(items) > limit {
		res.Items = items[:limit]
		res.NextBefore = res.Items[len(res.Items)-1].ID
	}
	return res, nil
}

// Get 返回项目内单条完整记录;跨项目 id 与不存在同返回 sql.ErrNoRows。
func (s *Store) Get(ctx context.Context, projectID, id string) (*Record, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+detailColumns.selectList()+`
		FROM hook_invocations WHERE id = ? AND project_id = ?`, id, projectID)
	return scanRecord(row, detailColumns)
}

type scanner interface{ Scan(dest ...any) error }

var (
	// 列表只多读 response(提取结果码);request/raw_body 仅详情下发。
	listColumns   = scanColumns{response: true}
	detailColumns = scanColumns{request: true, response: true, rawBody: true}
)

// scanColumns 选择随行读取的大字段;SELECT 列序与 scanRecord 的扫描顺序都由它决定。
type scanColumns struct {
	request, response, rawBody bool
}

func (c scanColumns) selectList() string {
	cols := "id, parent_id, project_id, run_id, stage_id, stage_name, job_id, type, status, correlation_id, attempt, context_json"
	if c.request {
		cols += ", request_json"
	}
	if c.response {
		cols += ", response_json"
	}
	if c.rawBody {
		cols += ", raw_body, raw_body_encoding"
	}
	return cols + ", raw_body_size, raw_body_truncated, error, started_at, finished_at, duration_ms"
}

func scanRecord(sc scanner, c scanColumns) (*Record, error) {
	var (
		rec          Record
		project      sql.NullString
		attempt      int
		truncated    int
		finished     sql.NullString
		ctxJSON      string
		requestJSON  string
		responseJSON string
		startedAt    string
	)
	dest := []any{&rec.ID, &rec.ParentID, &project, &rec.RunID, &rec.StageID, &rec.StageName, &rec.JobID,
		&rec.Type, &rec.Status, &rec.CorrelationID, &attempt, &ctxJSON}
	if c.request {
		dest = append(dest, &requestJSON)
	}
	if c.response {
		dest = append(dest, &responseJSON)
	}
	if c.rawBody {
		dest = append(dest, &rec.RawBody, &rec.RawBodyEncoding)
	}
	dest = append(dest, &rec.RawBodySize, &truncated, &rec.Error, &startedAt, &finished, &rec.DurationMS)
	if err := sc.Scan(dest...); err != nil {
		return nil, err
	}
	if project.Valid {
		rec.ProjectID = project.String
	}
	rec.Attempt = attempt
	rec.RawBodyTruncated = truncated != 0
	started, err := parseTime(startedAt)
	if err != nil {
		return nil, err
	}
	rec.StartedAt = started
	rec.Context = map[string]any{}
	_ = json.Unmarshal([]byte(ctxJSON), &rec.Context)
	if rec.Context == nil {
		rec.Context = map[string]any{}
	}
	rec.Request = map[string]any{}
	rec.Response = map[string]any{}
	if c.request {
		_ = json.Unmarshal([]byte(requestJSON), &rec.Request)
		if rec.Request == nil {
			rec.Request = map[string]any{}
		}
	}
	if c.response {
		_ = json.Unmarshal([]byte(responseJSON), &rec.Response)
		if rec.Response == nil {
			rec.Response = map[string]any{}
		}
	}
	if finished.Valid && finished.String != "" {
		t, err := parseTime(finished.String)
		if err != nil {
			return nil, err
		}
		rec.FinishedAt = &t
	}
	return &rec, nil
}

func parseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// MarkInterrupted 在进程启动时把上次进程遗留的 running 记为 unknown,而非猜测失败。
func (s *Store) MarkInterrupted(ctx context.Context) error {
	now := formatStoredTime(time.Now())
	_, err := s.db.ExecContext(ctx, `UPDATE hook_invocations
		SET status = ?, error = ?, finished_at = COALESCE(finished_at, ?), updated_at = ? WHERE status = ?`,
		StatusUnknown, "进程重启前未记录调用结果", now, now, StatusRunning)
	return err
}

// Prune 按年龄和每项目保留数清理调用记录;分批执行,不触碰 webhook_deliveries。
func (s *Store) Prune(ctx context.Context, now time.Time, maxAgeDays, keepPerProject int) (int, error) {
	if maxAgeDays <= 0 && keepPerProject <= 0 {
		return 0, nil
	}
	toDelete := map[string]bool{}
	if maxAgeDays > 0 {
		cutoff := formatStoredTime(now.UTC().AddDate(0, 0, -maxAgeDays))
		rows, err := s.db.QueryContext(ctx, `SELECT id FROM hook_invocations WHERE started_at < ?`, cutoff)
		if err != nil {
			return 0, fmt.Errorf("hookinvocation: prune age: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return 0, err
			}
			toDelete[id] = true
		}
		_ = rows.Close()
	}
	if keepPerProject > 0 {
		rows, err := s.db.QueryContext(ctx, `SELECT id, project_id, status FROM hook_invocations
			WHERE project_id IS NOT NULL ORDER BY project_id, started_at DESC, id DESC`)
		if err != nil {
			return 0, fmt.Errorf("hookinvocation: prune rank: %w", err)
		}
		rank := map[string]int{}
		for rows.Next() {
			var id, projectID, status string
			if err := rows.Scan(&id, &projectID, &status); err != nil {
				_ = rows.Close()
				return 0, err
			}
			rank[projectID]++
			if rank[projectID] > keepPerProject && status != StatusRunning {
				toDelete[id] = true
			}
		}
		_ = rows.Close()
	}
	ids := make([]string, 0, len(toDelete))
	for id := range toDelete {
		ids = append(ids, id)
	}
	deleted := 0
	for start := 0; start < len(ids); start += 500 {
		end := start + 500
		if end > len(ids) {
			end = len(ids)
		}
		if err := s.deleteBatch(ctx, ids[start:end]); err != nil {
			return deleted, err
		}
		deleted += end - start
	}
	return deleted, nil
}

func (s *Store) deleteBatch(ctx context.Context, ids []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM hook_invocations WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
