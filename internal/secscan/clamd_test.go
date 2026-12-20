package secscan

// clamd(kind=clamav)接入面的契约测试:测试内起本地 TCP 假 clamd(应答 PING / VERSION /
// zINSTREAM),覆盖探活成功与失败、版本解析、上传扫描(安全 / 发现威胁 / ERROR / 非 clamav
// 实例)、特征库信息与手动更新(沿用 fakeRunner 记录 docker ps 与 freshclam 命令)。
// 不触真 docker / SSH。

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/target"
)

// clamdVersionReply 是假 clamd 的标准 VERSION 应答(格式对照 clamd/session.c:
// ClamAV <引擎>/<特征库版本>/<ctime 构建时间>)。
const clamdVersionReply = "ClamAV 1.4.3/27201/Mon Sep 30 09:09:24 2025"

// eicarSample 是 EICAR 测试串(特征命中判定的标准测试载荷;假 clamd 只做子串匹配)。
const eicarSample = `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*`

// fakeClamd 是本地 TCP 假 clamd:按字节流解析 PING / VERSION / zINSTREAM 三条命令。
type fakeClamd struct {
	ln net.Listener

	mu        sync.Mutex
	version   string                      // VERSION 应答行
	pingReply string                      // PING 应答(默认 PONG;可改成垃圾应答测探活失败)
	instream  func(payload []byte) string // INSTREAM 结束后的应答行(nil = stream: OK)
	payload   []byte                      // 最近一次 INSTREAM 收到的完整内容(断言转发完整性)
}

func startFakeClamd(t *testing.T, mutate func(*fakeClamd)) *fakeClamd {
	t.Helper()
	f := &fakeClamd{pingReply: "PONG", version: clamdVersionReply}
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
			go f.serve(conn)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

// addr 返回假 clamd 的接入点(登记 Instance 用)。
func (f *fakeClamd) addr() (string, int) {
	ta := f.ln.Addr().(*net.TCPAddr)
	return ta.IP.String(), ta.Port
}

func (f *fakeClamd) lastPayload() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.payload...)
}

func (f *fakeClamd) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	br := bufio.NewReader(conn)
	cmd, err := readClamdToken(br)
	if err != nil {
		return
	}
	switch cmd {
	case "PING":
		f.mu.Lock()
		reply := f.pingReply
		f.mu.Unlock()
		_, _ = io.WriteString(conn, reply+"\n")
	case "VERSION":
		f.mu.Lock()
		reply := f.version
		f.mu.Unlock()
		_, _ = io.WriteString(conn, reply+"\n")
	case "zINSTREAM":
		var payload []byte
		for {
			var lenBuf [4]byte
			if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(lenBuf[:])
			if n == 0 {
				break // 零长度分片 = 流结束
			}
			chunk := make([]byte, n)
			if _, err := io.ReadFull(br, chunk); err != nil {
				return
			}
			payload = append(payload, chunk...)
		}
		f.mu.Lock()
		f.payload = payload
		fn := f.instream
		f.mu.Unlock()
		reply := "stream: OK"
		if fn != nil {
			reply = fn(payload)
		}
		_, _ = io.WriteString(conn, reply+"\n")
	}
}

// readClamdToken 读一条命令(\n 或 \0 结尾;clamd 两种命令结尾并存)。
func readClamdToken(br *bufio.Reader) (string, error) {
	var sb strings.Builder
	for {
		b, err := br.ReadByte()
		if err != nil {
			return "", err
		}
		if b == '\n' || b == 0 {
			return sb.String(), nil
		}
		sb.WriteByte(b)
	}
}

// registerClamavAt 把一个 clamav 实例登记到给定接入点(供服务层用例复用)。
func registerClamavAt(t *testing.T, svc Service, host string, port int) *Instance {
	t.Helper()
	res, err := svc.Register(context.Background(), RegisterInput{
		Kind: KindClamav, Name: "CA", Host: host, Port: port, ServerID: "s1", StackName: "clamav",
	})
	if err != nil {
		t.Fatalf("register clamav: %v", err)
	}
	return res.Instance
}

// ---- 探活与版本 ----

func TestProbeClamd(t *testing.T) {
	f := startFakeClamd(t, nil)
	host, port := f.addr()
	res := probeClamd(context.Background(), host, port)
	if !res.OK || !strings.Contains(res.Detail, "PONG") {
		t.Fatalf("探活应成功:%+v", res)
	}

	// 应答非 PONG:端口在监听但不是 clamd → 不算成功,人话提示。
	f2 := startFakeClamd(t, func(f *fakeClamd) { f.pingReply = "HELLO" })
	h2, p2 := f2.addr()
	res = probeClamd(context.Background(), h2, p2)
	if res.OK || !strings.Contains(res.Detail, "PONG") {
		t.Fatalf("非 clamd 应探活失败:%+v", res)
	}

	// 端口不通:人话原因(连接被拒绝)。
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	res = probeClamd(context.Background(), "127.0.0.1", closedPort)
	if res.OK || !strings.Contains(res.Detail, "连接被拒绝") {
		t.Fatalf("端口不通应探活失败:%+v", res)
	}
}

func TestClamdVersionAndParse(t *testing.T) {
	f := startFakeClamd(t, nil)
	host, port := f.addr()
	raw, err := clamdVersion(context.Background(), host, port)
	if err != nil || raw != clamdVersionReply {
		t.Fatalf("version:%v %q", err, raw)
	}
	engine, db, builtAt := parseClamdVersion(raw)
	if engine != "1.4.3" || db != "27201" || builtAt != "Mon Sep 30 09:09:24 2025" {
		t.Fatalf("parse: engine=%q db=%q builtAt=%q", engine, db, builtAt)
	}
	// 字段缺失按空串兜底(展示层对空值有「未知」兜底)。
	if e, d, b := parseClamdVersion("ClamAV 1.4.3"); e != "1.4.3" || d != "" || b != "" {
		t.Fatalf("parse 短应答:e=%q d=%q b=%q", e, d, b)
	}
}

// ---- 登记校验与探活分流 ----

func TestClamavRegisterAndTestScanner(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st, &fakeRunner{})
		ctx := context.Background()

		// clamav 是 host:port 服务形态:端口缺失拒绝(校验扩展覆盖 clamav)。
		if _, err := svc.Register(ctx, RegisterInput{Kind: KindClamav, Name: "CA", Host: "127.0.0.1", Port: 0}); err == nil {
			t.Fatal("clamav 端口缺失应拒绝")
		}
		// kind 枚举受支持。
		if _, err := svc.Register(ctx, RegisterInput{Kind: "bogus", Name: "X", Host: "h", Port: 1}); !errors.Is(err, ErrInvalidKind) {
			t.Fatalf("非法 kind 应 ErrInvalidKind,得 %v", err)
		}

		// 探活分流:clamav 实例走 PING/PONG(不会被当 HTTP 服务探活)。
		f := startFakeClamd(t, nil)
		host, port := f.addr()
		inst := registerClamavAt(t, svc, host, port)
		res, err := svc.TestScanner(ctx, inst.ID)
		if err != nil || !res.OK || !strings.Contains(res.Detail, "PONG") {
			t.Fatalf("TestScanner:%v %+v", err, res)
		}

		// 规则库信息:VERSION 应答的 ctime 解析为 RFC3339(UTC);note 带引擎/特征库版本。
		info, err := svc.ScannerLibInfo(ctx, inst.ID)
		if err != nil {
			t.Fatalf("ScannerLibInfo: %v", err)
		}
		if info.UpdatedAt != "2025-09-30T09:09:24Z" {
			t.Fatalf("特征库时间应按 ctime 解析:%+v", info)
		}
		if !strings.Contains(info.Note, "27201") || !strings.Contains(info.Note, "1.4.3") {
			t.Fatalf("note 应带引擎/特征库版本:%+v", info)
		}

		// ctime 解析不了:UpdatedAt 留空、原文放 note(不假装已知)。
		f2 := startFakeClamd(t, func(f *fakeClamd) { f.version = "ClamAV 1.4.3/27201/not-a-time" })
		h2, p2 := f2.addr()
		inst2 := registerClamavAt(t, svc, h2, p2)
		info2, err := svc.ScannerLibInfo(ctx, inst2.ID)
		if err != nil {
			t.Fatalf("ScannerLibInfo: %v", err)
		}
		if info2.UpdatedAt != "" || info2.Note != "ClamAV 1.4.3/27201/not-a-time" {
			t.Fatalf("解析失败应原文放 note:%+v", info2)
		}
	})
}

// ---- 上传文件扫描 ----

func TestClamavScanUpload(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st, &fakeRunner{})
		ctx := context.Background()

		// 安全文件:转发完整性(INSTREAM 分片重组后逐字节一致)+ stream: OK。
		f := startFakeClamd(t, nil)
		host, port := f.addr()
		inst := registerClamavAt(t, svc, host, port)
		content := strings.Repeat("pipewright-upload-scan-", 4096) // >64KiB,至少两个分片
		res, err := svc.ScanUpload(ctx, inst.ID, strings.NewReader(content))
		if err != nil || !res.Clean || len(res.Signatures) != 0 {
			t.Fatalf("安全文件:%v %+v", err, res)
		}
		if got := f.lastPayload(); string(got) != content {
			t.Fatalf("clamd 收到的内容与上传不一致:收 %d 字节,发 %d 字节", len(got), len(content))
		}
		if res.EngineVersion != "1.4.3" || res.DBVersion != "27201" {
			t.Fatalf("版本信息应尽力补齐:%+v", res)
		}

		// 发现威胁:EICAR → 特征名列表(clean=false 不算错误)。
		f2 := startFakeClamd(t, func(f *fakeClamd) {
			f.instream = func(payload []byte) string {
				if strings.Contains(string(payload), "EICAR") {
					return "stream: Win.Test.EICAR_HDB-1 FOUND"
				}
				return "stream: OK"
			}
		})
		h2, p2 := f2.addr()
		inst2 := registerClamavAt(t, svc, h2, p2)
		res, err = svc.ScanUpload(ctx, inst2.ID, strings.NewReader(eicarSample))
		if err != nil || res.Clean || len(res.Signatures) != 1 || res.Signatures[0] != "Win.Test.EICAR_HDB-1" {
			t.Fatalf("EICAR 应命中特征:%v %+v", err, res)
		}
		if res.DurationMs < 0 {
			t.Fatalf("耗时字段:%+v", res)
		}

		// clamd ERROR:人话错误(不算扫描完成)。
		f3 := startFakeClamd(t, func(f *fakeClamd) { f.instream = func([]byte) string { return "stream: lstat() failed: ERROR" } })
		h3, p3 := f3.addr()
		inst3 := registerClamavAt(t, svc, h3, p3)
		if _, err := svc.ScanUpload(ctx, inst3.ID, strings.NewReader("x")); err == nil || !strings.Contains(err.Error(), "扫描出错") {
			t.Fatalf("ERROR 应人话报错,得 %v", err)
		}

		// 非 clamav 实例 → ErrInvalidInput;不存在的实例 → ErrNotFound。
		ext, _ := svc.CreateScanner(ctx, CreateInput{Name: "外部", Host: "10.0.0.9", Port: 4954, Token: "x"})
		if _, err := svc.ScanUpload(ctx, ext.ID, strings.NewReader("x")); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("非 clamav 实例应 ErrInvalidInput,得 %v", err)
		}
		if _, err := svc.ScanUpload(ctx, "no-such-id", strings.NewReader("x")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("不存在实例应 ErrNotFound,得 %v", err)
		}
	})
}

// ---- 特征库手动更新(docker exec freshclam;命令形状回归) ----

func TestClamavLibUpdate(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		var freshclamCmd []string
		runner := &fakeRunner{
			servers: []ServerInfo{{ID: "s1", Name: "机A", Host: "127.0.0.1"}},
			fn: func(cmd []string) (*target.ExecResult, error) {
				joined := strings.Join(cmd, " ")
				switch {
				case strings.HasPrefix(joined, "docker ps --filter name=clamav-clamav"):
					return &target.ExecResult{ExitCode: 0, Stdout: "clamav-clamav-1"}, nil
				case strings.HasPrefix(joined, "docker exec clamav-clamav-1 freshclam --stdout"):
					freshclamCmd = append([]string{}, cmd...)
					return &target.ExecResult{ExitCode: 0, Stdout: "daily.cld database is up-to-date (version 27201)"}, nil
				default:
					return &target.ExecResult{ExitCode: 1, Stderr: "unexpected"}, nil
				}
			},
		}
		svc, _ := newTestService(t, st, runner)
		ctx := context.Background()

		f := startFakeClamd(t, nil)
		host, port := f.addr()
		inst := registerClamavAt(t, svc, host, port)
		info, err := svc.ScannerLibUpdate(ctx, inst.ID)
		if err != nil {
			t.Fatalf("ScannerLibUpdate: %v", err)
		}
		// 命令形状:argv 化 docker exec <容器> freshclam --stdout(AC-SEC-02)。
		want := []string{"docker", "exec", "clamav-clamav-1", "freshclam", "--stdout"}
		if len(freshclamCmd) != len(want) {
			t.Fatalf("freshclam 命令形状不符:%v", freshclamCmd)
		}
		for i, w := range want {
			if freshclamCmd[i] != w {
				t.Fatalf("freshclam 命令形状不符:%v", freshclamCmd)
			}
		}
		// note 带输出尾部;版本查询照 nuclei 更新后复查。
		if !strings.Contains(info.Note, "已更新") || !strings.Contains(info.Note, "27201") {
			t.Fatalf("note 应带更新输出:%+v", info)
		}

		// 无宿主信息的外部 clamav(手动登记):更新拒绝并提示自维护(查询不受限,走 TCP)。
		ext, _ := svc.CreateScanner(ctx, CreateInput{Name: "外部", Host: "127.0.0.1", Port: port})
		if _, err := svc.ScannerLibUpdate(ctx, ext.ID); err == nil || !strings.Contains(err.Error(), "自维护") {
			t.Fatalf("外部 clamav 更新应拒绝:%v", err)
		}

		// freshclam 非零退出:人话错误带 stderr 尾部。
		down := &fakeRunner{
			servers: []ServerInfo{{ID: "s1", Name: "机A", Host: "127.0.0.1"}},
			fn: func(cmd []string) (*target.ExecResult, error) {
				joined := strings.Join(cmd, " ")
				switch {
				case strings.HasPrefix(joined, "docker ps --filter name=clamav-clamav"):
					return &target.ExecResult{ExitCode: 0, Stdout: "clamav-clamav-1"}, nil
				default:
					return &target.ExecResult{ExitCode: 1, Stderr: "Can't create temporary file"}, nil
				}
			},
		}
		svc2, _ := newTestService(t, st, down)
		inst2 := registerClamavAt(t, svc2, host, port)
		if _, err := svc2.ScannerLibUpdate(ctx, inst2.ID); err == nil || !strings.Contains(err.Error(), "temporary file") {
			t.Fatalf("freshclam 失败应带原因,得 %v", err)
		}
	})
}
