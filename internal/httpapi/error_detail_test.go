package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/huangchengsir/pipewright/internal/dnsprovider"
	"github.com/huangchengsir/pipewright/internal/i18n"
)

func TestErrDetailTail(t *testing.T) {
	// 剥掉哨兵前缀,保留人话尾巴。
	err := fmt.Errorf("%w:DNSPod 凭据无效或无权限", dnsprovider.ErrVerifyFailed)
	if got := errDetailTail(err, dnsprovider.ErrVerifyFailed); got != "DNSPod 凭据无效或无权限" {
		t.Fatalf("errDetailTail = %q", got)
	}
	// 裸哨兵 → 空(无具体原因)。
	if got := errDetailTail(dnsprovider.ErrVerifyFailed, dnsprovider.ErrVerifyFailed); got != "" {
		t.Fatalf("bare sentinel tail = %q, want empty", got)
	}
	// URL userinfo 脱敏。
	raw := errors.New("clone https://user:secret@git.example.com/a/b.git failed")
	if got := errDetailTail(raw); strings.Contains(got, "secret") || !strings.Contains(got, "***@") {
		t.Fatalf("URL userinfo not redacted: %q", got)
	}
	// 超长截断。
	long := errors.New(strings.Repeat("长", maxErrDetailRunes+10))
	if got := errDetailTail(long); !strings.HasSuffix(got, "…") {
		t.Fatalf("long detail not truncated: %q", got)
	}
}

func TestWithErrDetail(t *testing.T) {
	err := fmt.Errorf("%w:Cloudflare API 拒绝(HTTP 401):Invalid API Token", dnsprovider.ErrVerifyFailed)
	got := withErrDetail("DNS 校验失败", err, dnsprovider.ErrVerifyFailed)
	if !strings.Contains(got, "具体原因:Cloudflare API 拒绝(HTTP 401)") {
		t.Fatalf("withErrDetail = %q", got)
	}
	if plain := withErrDetail("DNS 校验失败", dnsprovider.ErrVerifyFailed, dnsprovider.ErrVerifyFailed); plain != "DNS 校验失败" {
		t.Fatalf("no-detail message = %q", plain)
	}
}

func TestWriteDNSProviderErrorIncludesDetail(t *testing.T) {
	rec := httptest.NewRecorder()
	err := fmt.Errorf("%w:Cloudflare API 拒绝(HTTP 401):Invalid API Token", dnsprovider.ErrVerifyFailed)
	writeDNSProviderError(rec, err)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	var body errBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Error.Code != "dns_verify_failed" {
		t.Fatalf("code = %q", body.Error.Code)
	}
	if !strings.Contains(body.Error.Message, "Cloudflare API 拒绝(HTTP 401)") {
		t.Fatalf("message 未包含具体原因: %q", body.Error.Message)
	}
}

func TestErrDetailTailEdgeCases(t *testing.T) {
	// 空哨兵与 nil 哨兵须跳过,不能死循环或清空正常文本。
	if got := errDetailTail(errors.New("具体原因"), nil, errors.New("")); got != "具体原因" {
		t.Fatalf("empty sentinel tail = %q", got)
	}
	// 连续多层哨兵前缀均剥离。
	err := fmt.Errorf("%w: %w", dnsprovider.ErrVerifyFailed, dnsprovider.ErrInvalidCredential)
	if got := errDetailTail(err, dnsprovider.ErrVerifyFailed, dnsprovider.ErrInvalidCredential); got != "" {
		t.Fatalf("stacked sentinels tail = %q, want empty", got)
	}
}

func TestWithErrDetailBasesTranslatable(t *testing.T) {
	// 保证 base 在 i18n catalog 中:追加「。具体原因:」后英文 locale 仍能翻译固定文案部分。
	bases := []string{
		"阶段名不能为空且 kind 必须为 source/build/deploy/notify/custom 之一",
		"任务名与类型不能为空",
		"构建模型必须为 dockerfile/toolchain,产物类型必须为 image/jar/dist",
		"变量键不能为空且同作用域内不可重复,secret 项须指定保险库凭据",
		"脚本步骤名不能为空,type 须为 script,且必须指定 image 与至少一条命令",
		"模板阶段非法(阶段名空 / kind 非枚举 / 须恰一个源阶段)",
		"模板任务名与类型不能为空",
		"无法读取仓库分支(仓库不可达或凭据无效)",
		"无法读取仓库提交(仓库不可达或凭据无效)",
	}
	err := errors.New("detail")
	for _, base := range bases {
		msg := withErrDetail(base, err)
		got := i18n.T("en", msg)
		if got == msg || strings.Contains(got, base) {
			t.Fatalf("base %q 未在英文 locale 下翻译: %q", base, got)
		}
	}
}
