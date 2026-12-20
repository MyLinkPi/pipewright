package httpapi

// 上传文件扫描端点(POST /api/security/scanners/{id}/scan-file)的契约测试:
// 真 secscan.Service(sqlite)+ 本地 TCP 假 clamd + fake 审计,直打端点 —— 不触真 SSH/docker。
// 覆盖:200 安全(不落审计)/ 发现威胁(写一条 security.filescan 审计)/ 非 clamav 实例 400 /
// 缺文件字段 400 / 超限 413(上限包级变量调小)/ clamd 不可达 502。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/audit"
	"github.com/huangchengsir/pipewright/internal/secscan"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/storetest"
)

// scanAuditFake 记录审计条目供断言(其余方法零成本嵌入接口)。
type scanAuditFake struct {
	audit.Recorder
	mu      sync.Mutex
	entries []audit.Entry
}

func (f *scanAuditFake) Record(_ context.Context, e audit.Entry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.entries = append(f.entries, e)
	return nil
}

func (f *scanAuditFake) all() []audit.Entry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]audit.Entry(nil), f.entries...)
}

// scanFileFakeClamd 是本地 TCP 假 clamd(仅应答 zINSTREAM / VERSION,够端点用例)。
type scanFileFakeClamd struct {
	ln net.Listener

	mu       sync.Mutex
	instream func(payload []byte) string
	payload  []byte
}

func startScanFileFakeClamd(t *testing.T, mutate func(*scanFileFakeClamd)) *scanFileFakeClamd {
	t.Helper()
	f := &scanFileFakeClamd{}
	if mutate != nil {
		mutate(f)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f.ln = ln
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				br := bufio.NewReader(c)
				// 命令以 \n 或 \0 结尾(zINSTREAM\0)。
				var cmd []byte
				for {
					b, err := br.ReadByte()
					if err != nil {
						return
					}
					if b == '\n' || b == 0 {
						break
					}
					cmd = append(cmd, b)
				}
				if string(cmd) != "zINSTREAM" {
					return
				}
				var payload []byte
				for {
					var lenBuf [4]byte
					if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
						return
					}
					if n := binary.BigEndian.Uint32(lenBuf[:]); n == 0 {
						break
					} else {
						chunk := make([]byte, n)
						if _, err := io.ReadFull(br, chunk); err != nil {
							return
						}
						payload = append(payload, chunk...)
					}
				}
				f.mu.Lock()
				f.payload = payload
				fn := f.instream
				f.mu.Unlock()
				reply := "stream: OK"
				if fn != nil {
					reply = fn(payload)
				}
				_, _ = io.WriteString(c, reply+"\n")
			}(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *scanFileFakeClamd) endpoint() (string, int) {
	ta := f.ln.Addr().(*net.TCPAddr)
	return ta.IP.String(), ta.Port
}

// scanFileRequest 构造 multipart 上传请求(字段 file;content nil = 不带文件字段)。
func scanFileRequest(t *testing.T, path, filename string, content []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if content != nil {
		fw, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// uploadScanDTO 是扫描响应的测试解码结构。
type uploadScanDTO struct {
	Clean         bool     `json:"clean"`
	Signatures    []string `json:"signatures"`
	EngineVersion string   `json:"engineVersion"`
	DBVersion     string   `json:"dbVersion"`
	DurationMs    int64    `json:"durationMs"`
}

func TestSecScanFileEndpoint(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		runner := &secRunnerFake{}
		svc := secscan.New(st.DB,
			secscan.WithVault(secVaultFake{}),
			secscan.WithRunner(runner),
			secscan.WithArtifacts(&secArtFake{m: map[string][]byte{}}),
		)
		aud := &scanAuditFake{}
		r := chi.NewRouter()
		mountSecurity(r, svc, aud, nil)
		ctx := context.Background()

		// 安全文件:200 clean=true;安全不落审计(仅发现威胁才记)。
		f := startScanFileFakeClamd(t, nil)
		host, port := f.endpoint()
		reg, err := svc.Register(ctx, secscan.RegisterInput{Kind: secscan.KindClamav, Name: "CA", Host: host, Port: port, ServerID: "s1", StackName: "clamav"})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, scanFileRequest(t, "/security/scanners/"+reg.Instance.ID+"/scan-file", "report.txt", []byte("nothing suspicious")))
		if rec.Code != http.StatusOK {
			t.Fatalf("安全文件应 200:%d %s", rec.Code, rec.Body.String())
		}
		var out uploadScanDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || !out.Clean {
			t.Fatalf("响应应 clean:true:%v %s", err, rec.Body.String())
		}
		if len(aud.all()) != 0 {
			t.Fatalf("安全文件不应写审计:%+v", aud.all())
		}

		// 发现威胁:200 clean=false + 特征名;写一条 security.filescan 审计(detail 含
		// 实例 ID / 文件名 / 大小 / 特征名)。
		f2 := startScanFileFakeClamd(t, func(f *scanFileFakeClamd) {
			f.instream = func(payload []byte) string {
				if strings.Contains(string(payload), "EICAR") {
					return "stream: Win.Test.EICAR_HDB-1 FOUND"
				}
				return "stream: OK"
			}
		})
		h2, p2 := f2.endpoint()
		reg2, err := svc.Register(ctx, secscan.RegisterInput{Kind: secscan.KindClamav, Name: "CA2", Host: h2, Port: p2, ServerID: "s1", StackName: "clamav"})
		if err != nil {
			t.Fatal(err)
		}
		eicar := `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*`
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, scanFileRequest(t, "/security/scanners/"+reg2.Instance.ID+"/scan-file", "eicar.com", []byte(eicar)))
		if rec.Code != http.StatusOK {
			t.Fatalf("威胁文件应 200:%d %s", rec.Code, rec.Body.String())
		}
		out = uploadScanDTO{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Clean || len(out.Signatures) != 1 ||
			out.Signatures[0] != "Win.Test.EICAR_HDB-1" {
			t.Fatalf("响应应命中特征:%v %s", err, rec.Body.String())
		}
		entries := aud.all()
		if len(entries) != 1 || entries[0].Action != "security.filescan" || entries[0].TargetID != reg2.Instance.ID {
			t.Fatalf("发现威胁应写一条审计:%+v", entries)
		}
		detail := entries[0].Detail
		if detail["file"] != "eicar.com" || detail["instance"] != reg2.Instance.ID || detail["size"] != int64(len(eicar)) {
			t.Fatalf("审计 detail 应含文件名/实例/大小:%+v", detail)
		}
		if sigs, ok := detail["signatures"].([]string); !ok || len(sigs) != 1 || sigs[0] != "Win.Test.EICAR_HDB-1" {
			t.Fatalf("审计 detail 应含特征名:%+v", detail)
		}

		// 非 clamav 实例 → 400 invalid_security_input。
		ext, _ := svc.CreateScanner(ctx, secscan.CreateInput{Name: "外部", Host: "10.0.0.9", Port: 4954, Token: "x"})
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, scanFileRequest(t, "/security/scanners/"+ext.ID+"/scan-file", "a.txt", []byte("x")))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_security_input") {
			t.Fatalf("非 clamav 实例应 400:%d %s", rec.Code, rec.Body.String())
		}

		// 缺文件字段 → 400。
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, scanFileRequest(t, "/security/scanners/"+reg.Instance.ID+"/scan-file", "", nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("缺文件字段应 400:%d %s", rec.Code, rec.Body.String())
		}

		// clamd 不可达 → 502 security_scan_failed(人话原因)。
		free, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closedPort := free.Addr().(*net.TCPAddr).Port
		_ = free.Close()
		reg3, err := svc.Register(ctx, secscan.RegisterInput{Kind: secscan.KindClamav, Name: "CA3", Host: "127.0.0.1", Port: closedPort, ServerID: "s1", StackName: "clamav"})
		if err != nil {
			t.Fatal(err)
		}
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, scanFileRequest(t, "/security/scanners/"+reg3.Instance.ID+"/scan-file", "a.txt", []byte("x")))
		if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "security_scan_failed") {
			t.Fatalf("clamd 不可达应 502:%d %s", rec.Code, rec.Body.String())
		}
	})
}

// TestSecScanFileTooLarge:超限 → 413 security_file_too_large(上限包级变量,测试调小;
// 恢复函数保证不影响其他用例)。
func TestSecScanFileTooLarge(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc := secscan.New(st.DB,
			secscan.WithVault(secVaultFake{}),
			secscan.WithRunner(&secRunnerFake{}),
			secscan.WithArtifacts(&secArtFake{m: map[string][]byte{}}),
		)
		r := chi.NewRouter()
		mountSecurity(r, svc, nil, nil)
		ctx := context.Background()

		f := startScanFileFakeClamd(t, nil)
		host, port := f.endpoint()
		reg, err := svc.Register(ctx, secscan.RegisterInput{Kind: secscan.KindClamav, Name: "CA", Host: host, Port: port, ServerID: "s1", StackName: "clamav"})
		if err != nil {
			t.Fatal(err)
		}

		orig := secFileScanMaxBytes
		secFileScanMaxBytes = 1024
		defer func() { secFileScanMaxBytes = orig }()

		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, scanFileRequest(t, "/security/scanners/"+reg.Instance.ID+"/scan-file", "big.bin", bytes.Repeat([]byte("a"), 2048)))
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "security_file_too_large") {
			t.Fatalf("超限应 413:%d %s", rec.Code, rec.Body.String())
		}
	})
}
