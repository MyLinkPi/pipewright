package secscan

// ClamAV(clamd)的接入面:kind=clamav 的 scanner 实例 = clamd 扫描服务(host:port,
// TCP 明文,内网姿态同 trivy/safeline 探活;协议无鉴权,仅应用市场部署可信内网场景)。
// 本文件提供:
//   - clamd 协议客户端:PING 探活 / VERSION 版本应答 / zINSTREAM 上传扫描;
//   - Service.ScanUpload:安全中心「上传文件扫描」的服务层(单文件,流式转发不落盘)。
//
// 协议事实(以 clamd/session.c 为准):
//   - PING\n → PONG\n(无参探活);
//   - VERSION\n → ClamAV <引擎版本>/<特征库版本>/<特征库构建时间 ctime 格式>\n;
//   - zINSTREAM\0 → [4 字节大端长度 + 数据] 分片…,零长度分片结束;应答单行:
//     stream: OK / stream: <特征名> FOUND / stream: <错误> ERROR。
//     分片大小对齐 clamav 官方客户端(64KiB);文件大小上限由 HTTP 层对齐 clamd 默认
//     StreamMaxLength(100MB)约束。

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// clamd 协议参数:连接/应答预算与 INSTREAM 分片大小。
const (
	clamdDialTimeout    = 5 * time.Second // 连接预算(探活/版本/扫描共用)
	clamdIOTimeout      = 5 * time.Minute // 单次扫描的读写预算(100MB + 大文件特征匹配可达分钟级)
	clamdInstreamChunk  = 64 << 10        // 64KiB 分片(对齐 clamav 官方 clamdscan 客户端)
	clamdVersionTimeout = 6 * time.Second // VERSION 应答预算(与探活同量级)
)

// dialClamd 建立到 clamd 的 TCP 连接(明文;写超时经 SetDeadline 统一约束)。
func dialClamd(ctx context.Context, host string, port int) (net.Conn, error) {
	d := net.Dialer{Timeout: clamdDialTimeout}
	return d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}

// clamdExchange 发一条 \n 或 \0 结尾的简单命令并读单行应答(探活/版本用)。
func clamdExchange(ctx context.Context, host string, port int, deadline time.Duration, cmd string) (string, error) {
	conn, err := dialClamd(ctx, host, port)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(deadline)); err != nil {
		return "", err
	}
	if _, err := io.WriteString(conn, cmd); err != nil {
		return "", fmt.Errorf("发送指令失败:%v", err)
	}
	line, err := clamdReadLine(conn)
	if err != nil {
		return "", fmt.Errorf("读取应答失败:%v", err)
	}
	return line, nil
}

// clamdReadLine 读一行(\n 结尾)应答;容忍服务端缺结尾换行(EOF 收尾按行返回)。
func clamdReadLine(r io.Reader) (string, error) {
	var buf [1]byte
	var sb strings.Builder
	for {
		n, err := r.Read(buf[:])
		if n > 0 {
			if buf[0] == '\n' {
				return sb.String(), nil
			}
			sb.WriteByte(buf[0])
			if sb.Len() > 4096 { // 应答异常超长按截断处理,防恶意/异常服务端撑爆内存
				return sb.String(), nil
			}
		}
		if err != nil {
			if sb.Len() > 0 {
				return sb.String(), nil
			}
			return "", err
		}
	}
}

// probeClamd 对 clamd 做 PING 探活:期望 PONG。失败走人话原因(同探活文案纪律)。
func probeClamd(ctx context.Context, host string, port int) *TestResult {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, clamdVersionTimeout)
	defer cancel()
	line, err := clamdExchange(ctx, host, port, clamdVersionTimeout, "PING\n")
	if err != nil {
		return &TestResult{Err: err, Detail: "无法连接:" + humanProbeError(err)}
	}
	if !strings.HasPrefix(line, "PONG") {
		return &TestResult{Detail: "端口有服务在监听但不响应 clamd 协议(应答 PING 得到非 PONG),请确认接入的是 clamd 扫描服务"}
	}
	return &TestResult{OK: true, LatencyMs: time.Since(start).Milliseconds(), Detail: "clamd 扫描服务探活通过(PONG)"}
}

// clamdVersion 查询版本应答原文(形如 ClamAV 1.4.3/27201/Mon Sep 30 09:09:24 2025)。
func clamdVersion(ctx context.Context, host string, port int) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, clamdVersionTimeout)
	defer cancel()
	line, err := clamdExchange(ctx, host, port, clamdVersionTimeout, "VERSION\n")
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(line, "ClamAV") {
		return "", fmt.Errorf("应答非 clamd 版本格式:%s", truncateRunes(line, 80))
	}
	return line, nil
}

// parseClamdVersion 解析 VERSION 应答:返回引擎版本、特征库版本与构建时间原文(ctime 格式)。
// 字段不足按空串兜底(展示层对空值有「未知」兜底)。
func parseClamdVersion(raw string) (engine, db, builtAt string) {
	raw = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "ClamAV"))
	parts := strings.SplitN(raw, "/", 3)
	if len(parts) > 0 {
		engine = strings.TrimSpace(parts[0])
	}
	if len(parts) > 1 {
		db = strings.TrimSpace(parts[1])
	}
	if len(parts) > 2 {
		builtAt = strings.TrimSpace(parts[2])
	}
	return engine, db, builtAt
}

// ScanUpload 把上传的文件流经 INSTREAM 转发给 clamd 扫描(浏览器手动上传单文件;
// 流式分片转发,面板不落盘)。实例不是 clamav → ErrInvalidInput;连接/协议错误返回
// 人话 error(HTTP 层映射 502)。耗时计入结果供前端展示。
func (s *service) ScanUpload(ctx context.Context, instanceID string, r io.Reader) (*UploadScanResult, error) {
	inst, err := s.GetScanner(ctx, instanceID)
	if err != nil {
		return nil, err
	}
	if inst.Kind != KindClamav {
		return nil, fmt.Errorf("%w:仅 clamav 实例支持上传文件扫描", ErrInvalidInput)
	}
	start := time.Now()
	clean, sigs, err := clamdInstream(ctx, inst.Host, inst.Port, r)
	res := &UploadScanResult{Clean: clean, Signatures: sigs, DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		// 扫描未完成(连接/协议错误)直接返回:HTTP 层映射 502 且不展示版本字段,
		// 不再额外花最多一个 VERSION 应答预算去补版本。
		return res, err
	}
	// 版本信息尽力而为补齐(展示用;查询失败不影响扫描主结果)。
	if raw, verr := clamdVersion(ctx, inst.Host, inst.Port); verr == nil {
		res.EngineVersion, res.DBVersion, _ = parseClamdVersion(raw)
	}
	return res, nil
}

// clamdInstream 发 zINSTREAM 流式扫描:64KiB 分片(4 字节大端长度 + 数据),零长度分片
// 结束;解析单行应答(OK / <特征名> FOUND / ERROR)。连接/协议错误返回人话 error;
// 发现威胁不算错误(clean=false + 特征名列表)。
func clamdInstream(ctx context.Context, host string, port int, r io.Reader) (bool, []string, error) {
	conn, err := dialClamd(ctx, host, port)
	if err != nil {
		return false, nil, fmt.Errorf("无法连接 clamd:%s", humanProbeError(err))
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(clamdIOTimeout)); err != nil {
		return false, nil, fmt.Errorf("设置扫描超时失败:%v", err)
	}
	if _, err := io.WriteString(conn, "zINSTREAM\x00"); err != nil {
		return false, nil, fmt.Errorf("发送扫描指令失败:%v", err)
	}
	buf := make([]byte, clamdInstreamChunk)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			var lenPrefix [4]byte
			binary.BigEndian.PutUint32(lenPrefix[:], uint32(n))
			if _, werr := conn.Write(lenPrefix[:]); werr != nil {
				return false, nil, fmt.Errorf("转发文件失败:%v", werr)
			}
			if _, werr := conn.Write(buf[:n]); werr != nil {
				return false, nil, fmt.Errorf("转发文件失败:%v", werr)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return false, nil, fmt.Errorf("读取上传内容失败:%v", rerr)
		}
	}
	// 零长度分片 = 流结束。
	if _, err := conn.Write([]byte{0, 0, 0, 0}); err != nil {
		return false, nil, fmt.Errorf("结束扫描流失败:%v", err)
	}
	line, err := clamdReadLine(conn)
	if err != nil {
		return false, nil, fmt.Errorf("读取扫描结果失败:%s", humanProbeError(err))
	}
	line = strings.TrimSpace(line)
	switch {
	case line == "stream: OK":
		return true, nil, nil
	case strings.HasSuffix(line, " FOUND"):
		sig := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "stream:"), " FOUND"))
		return false, []string{sig}, nil
	case strings.HasSuffix(line, " ERROR"):
		reason := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "stream:"), " ERROR"))
		return false, nil, fmt.Errorf("clamd 扫描出错:%s", reason)
	default:
		return false, nil, fmt.Errorf("应答非 clamd 扫描结果格式:%s", truncateRunes(line, 120))
	}
}
