package httpapi

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/huangchengsir/pipewright/internal/backup"
	"github.com/huangchengsir/pipewright/internal/objectstore"
	"github.com/huangchengsir/pipewright/internal/storetest"
)

// stubObjectStore 嵌入接口即可满足 objectstore.Service;本组用例只走到参数校验,
// 不会真正调用其方法(误调用会 nil panic,正好暴露测试假设被打破)。
type stubObjectStore struct{ objectstore.Service }

// newBackupRestoreTestHandler 构造只依赖数据目录的恢复 handler(重启守卫/审计不参与
// 本组用例:上传路径在归档校验失败时即返回)。
func newBackupRestoreTestHandler(t *testing.T) (http.HandlerFunc, string) {
	t.Helper()
	dataDir := t.TempDir()
	svc := backup.New(storetest.Open(t).DB, backup.Options{DataDir: dataDir})
	return makeBackupRestoreHandler(svc, stubObjectStore{}, nil, nil), dataDir
}

func decodeErrCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是错误信封: %v (body=%s)", err, rec.Body.String())
	}
	return body.Error.Code
}

// multipart 上传必须走上传分支:不允许再落进 JSON 分支报 providerId 必填,
// 而是落到归档校验(假文件 → backup_restore_invalid)。
func TestBackupRestoreMultipartUploadReachesArchiveValidation(t *testing.T) {
	h, dataDir := newBackupRestoreTestHandler(t)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "pw-backup-test.pwb")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := fw.Write([]byte("not a real archive")); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := mw.WriteField("passphrase", "pw"); err != nil {
		t.Fatalf("write passphrase: %v", err)
	}
	if err := mw.WriteField("adminPasswordPolicy", "keep"); err != nil {
		t.Fatalf("write admin policy: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/backup/restore", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := decodeErrCode(t, rec); got != "backup_restore_invalid" {
		t.Fatalf("error code = %q, want backup_restore_invalid(说明命中了上传分支)", got)
	}
	staged := backup.StagingDir(dataDir)
	if entries, rerr := os.ReadDir(staged); rerr != nil {
		t.Fatalf("读取暂存目录: %v", rerr)
	} else if len(entries) != 0 {
		t.Fatalf("校验失败的暂存文件应被清理,残留 %v", entries)
	}
}

func TestBackupRestoreMultipartMissingFile(t *testing.T) {
	h, _ := newBackupRestoreTestHandler(t)

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("passphrase", "pw"); err != nil {
		t.Fatalf("write passphrase: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/backup/restore", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := decodeErrCode(t, rec); got != "backup_restore_upload" {
		t.Fatalf("error code = %q, want backup_restore_upload", got)
	}
}

// JSON 分支缺少 providerId/objectKey 时的报错保持不变(前端对象存储恢复走这一支)。
func TestBackupRestoreJSONRequiresSource(t *testing.T) {
	h, _ := newBackupRestoreTestHandler(t)

	req := httptest.NewRequest(http.MethodPost, "/api/backup/restore", bytes.NewBufferString(`{}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := decodeErrCode(t, rec); got != "backup_restore_source" {
		t.Fatalf("error code = %q, want backup_restore_source", got)
	}
}

// 恢复必须显式二选一:带来源但缺管理员密码策略 → 400,且不进入下载/暂存。
func TestBackupRestoreRequiresAdminPasswordPolicy(t *testing.T) {
	h, dataDir := newBackupRestoreTestHandler(t)

	body := `{"providerId":"prov-1","objectKey":"platform-backups/a.pwb"}`
	req := httptest.NewRequest(http.MethodPost, "/api/backup/restore", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := decodeErrCode(t, rec); got != "backup_restore_admin_policy" {
		t.Fatalf("error code = %q, want backup_restore_admin_policy", got)
	}
	staged := backup.StagingDir(dataDir)
	if entries, rerr := os.ReadDir(staged); rerr == nil && len(entries) != 0 {
		t.Fatalf("缺少策略时不应落暂存文件,残留 %v", entries)
	}
}
