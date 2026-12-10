package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/dbadmin"
	"github.com/huangchengsir/pipewright/internal/dbcopy"
)

// TestWriteDBCopyError 领域错误 → HTTP 状态码与错误码映射。
func TestWriteDBCopyError(t *testing.T) {
	cases := []struct {
		err      error
		wantCode int
		wantErr  string
	}{
		{fmt.Errorf("%w: 目标库名非法", dbcopy.ErrInvalidInput), http.StatusBadRequest, "dbcopy_invalid_input"},
		{dbcopy.ErrEngineMismatch, http.StatusBadRequest, "dbcopy_engine_mismatch"},
		{fmt.Errorf("%w: 目标库 app 已存在", dbcopy.ErrTargetExists), http.StatusConflict, "dbcopy_target_exists"},
		{dbcopy.ErrNotFound, http.StatusNotFound, "dbcopy_not_found"},
		{dbcopy.ErrBusy, http.StatusConflict, "dbcopy_busy"},
		{dbcopy.ErrReadonly, http.StatusForbidden, "dbcopy_readonly"},
		{fmt.Errorf("other"), http.StatusInternalServerError, "dbcopy_internal"},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		writeDBCopyError(w, c.err)
		if w.Code != c.wantCode {
			t.Errorf("%v: status = %d, want %d", c.err, w.Code, c.wantCode)
		}
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%v: 响应非 JSON: %v", c.err, err)
		}
		if body.Error.Code != c.wantErr {
			t.Errorf("%v: code = %s, want %s", c.err, body.Error.Code, c.wantErr)
		}
	}
}

// routeStubDBA 是路由级冒烟用的 dbadmin 桩(不触网):只实现复制路径会碰到的方法。
type routeStubDBA struct {
	dbadmin.Service
	dbs     []string
	created []string
}

func (s *routeStubDBA) Get(_ context.Context, id string) (*dbadmin.Instance, error) {
	if id != "inst-1" {
		return nil, errors.New("stub: not found")
	}
	return &dbadmin.Instance{ID: id, Name: "m1", Engine: dbadmin.EngineMySQL}, nil
}

func (s *routeStubDBA) ListDatabases(_ context.Context, _ string) ([]dbadmin.DatabaseInfo, error) {
	out := make([]dbadmin.DatabaseInfo, 0, len(s.dbs))
	for _, d := range s.dbs {
		out = append(out, dbadmin.DatabaseInfo{Name: d})
	}
	return out, nil
}

func (s *routeStubDBA) ListTables(_ context.Context, _, _ string) ([]dbadmin.TableInfo, error) {
	return []dbadmin.TableInfo{{Name: "users", Ref: "users"}}, nil
}

func (s *routeStubDBA) CreateDatabase(_ context.Context, _, name string) error {
	s.dbs = append(s.dbs, name)
	s.created = append(s.created, name)
	return nil
}

func (s *routeStubDBA) CreateDatabaseLike(ctx context.Context, _, _, id, name string) error {
	return s.CreateDatabase(ctx, id, name)
}

func (s *routeStubDBA) ConnectBackup(_ context.Context, _, _ string) (*sql.DB, error) {
	return sql.Open("sqlite", ":memory:")
}

// TestDBCopyRoutes /api/db-copies 的路由级冒烟:鉴权门禁、挂载与 JSON 字段映射、
// 请求体上限、记录寻址、同步入口、服务未装配 503。
func TestDBCopyRoutes(t *testing.T) {
	st := testStoreAuth(t)
	authSvc := auth.NewService(st.DB, nil)
	if err := authSvc.Bootstrap("admin", "testpass", ""); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	dba := &routeStubDBA{dbs: []string{"app"}}
	svc := dbcopy.New(st.DB, dba, dbcopy.Options{
		Logf:   func(string, ...any) {},
		Dump:   func(context.Context, *sql.DB, dbcopy.DumpRequest, io.Writer) error { return nil },
		Clear:  func(context.Context, string, *sql.DB) error { return nil },
		Replay: func(*sql.DB, io.Reader) error { return nil },
	})
	srv := httptest.NewServer(New(testWebFSAuth(), authSvc, WithDBCopy(svc)))
	t.Cleanup(srv.Close)

	// 未登录 → 401(受保护组)。
	resp, err := http.Get(srv.URL + "/api/db-copies")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未登录访问 = %d, want 401", resp.StatusCode)
	}

	client := newTestClient(t)
	csrf := loginWithClient(t, client, srv.URL)

	// 列表:空数组(非 null,前端直接遍历)。
	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/db-copies", "", "")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(raw)) != "[]" {
		t.Fatalf("列表 = %d %s, want 200 []", resp.StatusCode, raw)
	}

	wantError := func(resp *http.Response, code int, errCode string) {
		t.Helper()
		defer resp.Body.Close()
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("响应非 JSON: %v", err)
		}
		if resp.StatusCode != code || body.Error.Code != errCode {
			t.Fatalf("status=%d code=%s, want %d %s", resp.StatusCode, body.Error.Code, code, errCode)
		}
	}
	// 校验失败 → 400。
	wantError(doJSON(t, client, http.MethodPost, srv.URL+"/api/db-copies", csrf, `{}`),
		http.StatusBadRequest, "dbcopy_invalid_input")
	// 超过请求体上限 → 400。
	wantError(doJSON(t, client, http.MethodPost, srv.URL+"/api/db-copies", csrf,
		`{"tables":["`+strings.Repeat("a", 1<<20)+`"]}`), http.StatusBadRequest, "dbcopy_invalid_input")
	// 记录不存在 → 404。
	wantError(doJSON(t, client, http.MethodDelete, srv.URL+"/api/db-copies/dbc-nope", csrf, ""),
		http.StatusNotFound, "dbcopy_not_found")

	// 创建:JSON 字段映射 + 建库调用 + 异步终态 + 同步入口。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/db-copies", csrf,
		`{"sourceInstanceId":"inst-1","sourceDatabase":"app","targetInstanceId":"inst-1","targetDatabase":"app_copy","tables":["users"]}`)
	var job struct {
		ID     string   `json:"id"`
		Status string   `json:"status"`
		Tables []string `json:"tables"`
		Source string   `json:"sourceDatabase"`
		Target string   `json:"targetDatabase"`
		Phase  string   `json:"phase"`
		Error  string   `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		t.Fatalf("创建响应非 JSON: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(job.ID, "dbc-") || job.Status != "running" ||
		job.Source != "app" || job.Target != "app_copy" || len(job.Tables) != 1 || job.Tables[0] != "users" {
		t.Fatalf("创建响应不符: %d %+v", resp.StatusCode, job)
	}
	if len(dba.created) != 1 || dba.created[0] != "app_copy" {
		t.Fatalf("建库调用 = %v, want [app_copy]", dba.created)
	}
	deadline := time.Now().Add(5 * time.Second)
	for job.Status == "running" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/db-copies/"+job.ID, "", "")
		_ = json.NewDecoder(resp.Body).Decode(&job)
		resp.Body.Close()
	}
	if job.Status != "completed" || job.Error != "" || job.Phase != "" {
		t.Fatalf("终态不符: %+v", job)
	}
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/db-copies/"+job.ID+"/sync", csrf, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("同步入口 = %d, want 200", resp.StatusCode)
	}

	// 服务未装配 → 503(端点仍挂载,给前端明确错误码)。
	bare := httptest.NewServer(New(testWebFSAuth(), authSvc))
	t.Cleanup(bare.Close)
	bareClient := newTestClient(t)
	_ = loginWithClient(t, bareClient, bare.URL)
	wantError(doJSON(t, bareClient, http.MethodGet, bare.URL+"/api/db-copies", "", ""),
		http.StatusServiceUnavailable, "dbcopy_unavailable")
}
