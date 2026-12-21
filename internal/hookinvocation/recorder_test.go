package hookinvocation_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/hookinvocation"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/storetest"
)

func seedProject(t *testing.T, db *sql.DB) string {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	credID, projectID := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(`INSERT INTO credentials (id, name, type, scope, ciphertext, masked_value, created_at, updated_at)
		VALUES (?, 'c', 'git_token', '', X'00', 'm', ?, ?)`, credID, now, now); err != nil {
		t.Fatalf("seed credential: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO projects (id, name, repo_url, default_branch, credential_id, created_at, updated_at)
		VALUES (?, 'p', 'https://example.com/p.git', 'main', ?, ?, ?)`, projectID, credID, now, now); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	return projectID
}

func TestRecorderLifecycleAndMasking(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		projectID := seedProject(t, st.DB)
		svc := hookinvocation.NewStore(st.DB)
		body := bytes.Repeat([]byte("a"), hookinvocation.MaxRawBodyBytes+17)
		inv := svc.Begin(ctx, hookinvocation.Input{
			Type: hookinvocation.TypeWebhookReceive, ProjectID: projectID, RunID: "run-1",
			Context: map[string]any{"provider": "github"},
			Request: map[string]any{"event": "push"},
			RawHeaders: map[string][]string{
				"Authorization":       {"Bearer should-not-persist"},
				"X-Hub-Signature-256": {"sha256=should-not-persist"},
				"Content-Type":        {"application/json"},
			},
			RawBody: body,
		})
		if inv == nil {
			t.Fatal("Begin returned nil")
		}
		inv.Succeed(ctx, map[string]any{"accepted": true, "runId": "run-1"})

		got, err := svc.Get(ctx, projectID, inv.ID())
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Status != hookinvocation.StatusSuccess || got.RunID != "run-1" {
			t.Fatalf("unexpected status/run: %s/%s", got.Status, got.RunID)
		}
		if got.RawBodySize != int64(len(body)) || !got.RawBodyTruncated || len(got.RawBody) != hookinvocation.MaxRawBodyBytes {
			t.Fatalf("raw body not capped: size=%d truncated=%v stored=%d", got.RawBodySize, got.RawBodyTruncated, len(got.RawBody))
		}
		headers, ok := got.Request["headers"].(map[string]any)
		if !ok {
			t.Fatalf("headers missing: %#v", got.Request)
		}
		if !maskedHeader(headers, "Authorization") || !maskedHeader(headers, "X-Hub-Signature-256") {
			t.Fatalf("sensitive headers leaked: %#v", headers)
		}
		if got.Response["runId"] != "run-1" {
			t.Fatalf("response not loaded: %#v", got.Response)
		}

		list, err := svc.List(ctx, hookinvocation.ListFilter{ProjectID: projectID})
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(list.Items) != 1 || len(list.Items[0].RawBody) != 0 {
			t.Fatalf("list should be lightweight: %#v", list.Items)
		}
		// 列表不带 request/raw_body,但带 response 供「结果」列提取处理结果。
		if list.Items[0].Response["runId"] != "run-1" || len(list.Items[0].Request) != 0 {
			t.Fatalf("list should carry response only: request=%#v response=%#v", list.Items[0].Request, list.Items[0].Response)
		}
		if _, err := svc.Get(ctx, "other-project", inv.ID()); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("cross-project Get err = %v, want no rows", err)
		}
	})
}

func maskedHeader(headers map[string]any, name string) bool {
	values, ok := headers[name].([]any)
	return ok && len(values) == 1 && values[0] == "[MASKED]"
}

func TestSkipInterruptedAndPrune(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		projectID := seedProject(t, st.DB)
		svc := hookinvocation.NewStore(st.DB)
		svc.Skip(ctx, hookinvocation.Input{Type: hookinvocation.TypeRunChain, ProjectID: projectID, RunID: "r1"}, "upstream_not_success")
		svc.Begin(ctx, hookinvocation.Input{Type: hookinvocation.TypeRunDiagnose, ProjectID: projectID, RunID: "r2"})
		second := svc.Begin(ctx, hookinvocation.Input{Type: hookinvocation.TypeRunChain, ProjectID: projectID, RunID: "r3"})
		second.Succeed(ctx, map[string]any{"accepted": true})

		if err := svc.MarkInterrupted(ctx); err != nil {
			t.Fatalf("MarkInterrupted: %v", err)
		}
		list, err := svc.List(ctx, hookinvocation.ListFilter{ProjectID: projectID, Status: hookinvocation.StatusUnknown})
		if err != nil || len(list.Items) != 1 {
			t.Fatalf("interrupted list = %#v, %v", list, err)
		}
		skip, err := svc.List(ctx, hookinvocation.ListFilter{ProjectID: projectID, Status: hookinvocation.StatusSkipped})
		if err != nil || len(skip.Items) != 1 || skip.Items[0].Context["skipReason"] != "upstream_not_success" {
			t.Fatalf("skip list = %#v, %v", skip, err)
		}

		old := time.Now().AddDate(0, 0, -40)
		svc.Skip(ctx, hookinvocation.Input{Type: hookinvocation.TypeStagePost, ProjectID: projectID, StartedAt: old}, "old")
		n, err := svc.Prune(ctx, time.Now(), 30, 2)
		if err != nil {
			t.Fatalf("Prune: %v", err)
		}
		if n != 2 {
			t.Fatalf("Prune deleted %d, want old + over-rank = 2", n)
		}
		list, err = svc.List(ctx, hookinvocation.ListFilter{ProjectID: projectID})
		if err != nil || len(list.Items) != 2 {
			t.Fatalf("after prune list = %#v, %v", list, err)
		}
	})
}

func TestListOrdersFixedWidthTimestampsAndCursor(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		ctx := context.Background()
		projectID := seedProject(t, st.DB)
		svc := hookinvocation.NewStore(st.DB)
		base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		// 同一秒内零纳秒与带纳秒:变长 RFC3339Nano 会把 ".500Z" 排在 "Z" 之前,必须固定宽度。
		first := svc.Begin(ctx, hookinvocation.Input{
			Type: hookinvocation.TypeStagePost, ProjectID: projectID, StartedAt: base,
		})
		second := svc.Begin(ctx, hookinvocation.Input{
			Type: hookinvocation.TypeStagePost, ProjectID: projectID, StartedAt: base.Add(500 * time.Millisecond),
		})
		if first == nil || second == nil {
			t.Fatal("Begin returned nil")
		}
		first.Succeed(ctx, nil)
		second.Succeed(ctx, nil)

		page, err := svc.List(ctx, hookinvocation.ListFilter{ProjectID: projectID, Limit: 1})
		if err != nil || len(page.Items) != 1 || page.Items[0].ID != second.ID() {
			t.Fatalf("newest page = %#v, %v; want %s", page, err, second.ID())
		}
		if page.NextBefore != second.ID() {
			t.Fatalf("nextBefore = %q, want %s", page.NextBefore, second.ID())
		}
		next, err := svc.List(ctx, hookinvocation.ListFilter{ProjectID: projectID, Limit: 1, Before: page.NextBefore})
		if err != nil || len(next.Items) != 1 || next.Items[0].ID != first.ID() {
			t.Fatalf("older page = %#v, %v; want %s", next, err, first.ID())
		}
	})
}
