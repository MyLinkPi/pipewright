package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/auth"
	"github.com/huangchengsir/pipewright/internal/certmgmt"
)

// fakeCertResolver 是注入 certmgmt 的假 DNS 凭据解析器(不触 vault/网络)。
type fakeCertResolver struct{}

// Resolve 故意返回 ok=false:Create 的同步校验只用 ProviderType/ProviderZones,而异步
// 签发走到 Resolve 即失败 —— 阻止测试在本地真实执行 acme.sh、触达外部 ACME CA。
func (fakeCertResolver) Resolve(context.Context, string) (string, string, string, bool, error) {
	return "cloudflare", "", "", false, nil
}
func (fakeCertResolver) ProviderType(_ context.Context, id string) (string, bool, error) {
	if id == "prov-1" {
		return "cloudflare", true, nil
	}
	return "", false, nil
}
func (fakeCertResolver) ProviderZones(_ context.Context, id string) ([]string, bool, error) {
	if id == "prov-1" {
		return []string{"example.com"}, true, nil
	}
	return nil, false, nil
}

// fakeCertSink 记录证书同步调用(不触网关);基域清单固定含 efg.com。
type fakeCertSink struct {
	uploads []string // domainID 列表
	cleared []string
}

func (f *fakeCertSink) ListBaseDomains(context.Context) ([]certmgmt.BaseDomain, error) {
	return []certmgmt.BaseDomain{{ID: "dom-1", BaseDomain: "efg.com"}}, nil
}
func (f *fakeCertSink) UploadCert(_ context.Context, domainID, _, _ string) error {
	f.uploads = append(f.uploads, domainID)
	return nil
}
func (f *fakeCertSink) CurrentCertPEM(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (f *fakeCertSink) ClearCert(_ context.Context, domainID string) error {
	f.cleared = append(f.cleared, domainID)
	return nil
}

// setupCertMgmtServer 构造挂了证书管理的测试 server(admin/testpass;fake target/vault/resolver/sink)。
// 返回 certmgmt.Service 供单测晚绑(SetHomeDir 等),以及 fake sink 供断言下发。
func setupCertMgmtServer(t *testing.T) (*httptest.Server, certmgmt.Service, *fakeCertSink) {
	t.Helper()
	st := testStoreAuth(t)
	cm := certmgmt.New(st.DB, &fakeSRTarget{}, fakeSRSealer{})
	// acme home 指到测试临时目录:任何触到引擎安装的路径都不污染 cwd/用户目录。
	if cfg, ok := cm.(interface{ SetHomeDir(string) }); ok {
		cfg.SetHomeDir(t.TempDir())
	}
	if cfg, ok := cm.(interface {
		SetCredentialsResolver(certmgmt.CredentialsResolver)
	}); ok {
		cfg.SetCredentialsResolver(fakeCertResolver{})
	}
	sink := &fakeCertSink{}
	if cfg, ok := cm.(interface{ SetCertSink(certmgmt.CertSink) }); ok {
		cfg.SetCertSink(sink)
	}
	authSvc := auth.NewService(st.DB, nil)
	if err := authSvc.Bootstrap("admin", "testpass", ""); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	srv := httptest.NewServer(New(testWebFSAuth(), authSvc, WithCertMgmt(cm)))
	t.Cleanup(srv.Close)
	return srv, cm, sink
}

// certErrCode 解码契约错误体 {"error":{"code":...}} 并返回错误码。
func certErrCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("解码错误体:%v", err)
	}
	return body.Error.Code
}

// TestCertMgmtAuthAndCSRF:证书管理端点一律要认证;写方法还要 CSRF。
func TestCertMgmtAuthAndCSRF(t *testing.T) {
	srv, _, _ := setupCertMgmtServer(t)
	client, _ := loginSR(t, srv.URL)

	// 匿名 GET → 401。
	anon := &http.Client{}
	resp, err := anon.Get(srv.URL + "/api/certmgmt/certs")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("匿名列表应 401:%d", resp.StatusCode)
	}

	// 会话但缺 CSRF 的写 → 403。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs", "",
		`{"primaryDomain":"a.example.com","dnsProviderId":"prov-1"}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("缺 CSRF 应 403:%d", resp.StatusCode)
	}
	resp.Body.Close()

	// 认证 + CSRF 的合法读 → 200。
	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/certmgmt/certs", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("列表应 200:%d", resp.StatusCode)
	}
	resp.Body.Close()
}

// TestCertMgmtCreateValidation:创建入参校验与错误码映射(域名/CA/提供商/根区覆盖)。
func TestCertMgmtCreateValidation(t *testing.T) {
	srv, _, _ := setupCertMgmtServer(t)
	client, csrf := loginSR(t, srv.URL)

	cases := []struct {
		name     string
		body     string
		wantCode string
	}{
		{"非法主域", `{"primaryDomain":"not a domain","dnsProviderId":"prov-1"}`, "invalid_cert_domain"},
		{"缺 DNS 提供商", `{"primaryDomain":"a.example.com"}`, "dns_provider_required"},
		{"提供商不存在", `{"primaryDomain":"a.example.com","dnsProviderId":"no-such"}`, "invalid_dns_provider"},
		{"CA 非法", `{"primaryDomain":"a.example.com","dnsProviderId":"prov-1","ca":"bogus"}`, "invalid_cert_input"},
		{"域名不在根区下", `{"primaryDomain":"a.other.com","dnsProviderId":"prov-1"}`, "zone_uncovered"},
	}
	for _, tc := range cases {
		resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs", csrf, tc.body)
		code := certErrCode(t, resp)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || code != tc.wantCode {
			t.Fatalf("%s:应 400/%s, got %d/%s", tc.name, tc.wantCode, resp.StatusCode, code)
		}
	}

	// 合法创建 → 201 + pending(异步签发;fake target 不具备真实 acme.sh,后台失败不影响本断言)。
	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs", csrf,
		`{"primaryDomain":"a.example.com","dnsProviderId":"prov-1"}`)
	var created struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || created.Status != "pending" || created.ID == "" {
		t.Fatalf("创建应 201/pending:%d %+v", resp.StatusCode, created)
	}

	// 同主域重复创建 → 409 cert_domain_taken。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs", csrf,
		`{"primaryDomain":"a.example.com","dnsProviderId":"prov-1"}`)
	dupCode := certErrCode(t, resp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || dupCode != "cert_domain_taken" {
		t.Fatalf("重复主域应 409/cert_domain_taken:%d/%s", resp.StatusCode, dupCode)
	}
}

// TestCertMgmtImportFlow:导入自签证书 → 列表可见 → 重新下发 → 删除;全程响应不含 PEM。
func TestCertMgmtImportFlow(t *testing.T) {
	srv, _, sink := setupCertMgmtServer(t)
	client, csrf := loginSR(t, srv.URL)

	certPEM, keyPEM := srSelfSignedCert(t, "*.efg.com")
	payload, _ := json.Marshal(map[string]string{"certPem": certPEM, "keyPem": keyPEM})

	// 导入 → 201 issued,主域 = 首个 SAN。
	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs/import", csrf, string(payload))
	var imported struct {
		ID            string `json:"id"`
		PrimaryDomain string `json:"primaryDomain"`
		Status        string `json:"status"`
		Source        string `json:"source"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&imported)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || imported.Status != "issued" || imported.Source != "manual" {
		t.Fatalf("导入应 201/issued/manual:%d %+v", resp.StatusCode, imported)
	}
	if imported.PrimaryDomain != "*.efg.com" {
		t.Fatalf("主域应取自 SAN:%q", imported.PrimaryDomain)
	}

	// 列表/详情绝不含 PEM 内容。
	for _, url := range []string{"/api/certmgmt/certs", "/api/certmgmt/certs/" + imported.ID} {
		resp = doJSON(t, client, http.MethodGet, srv.URL+url, "", "")
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s:%d", url, resp.StatusCode)
		}
		if strings.Contains(buf.String(), "BEGIN") {
			t.Fatalf("响应泄漏 PEM:%s", buf.String())
		}
	}

	// 重复导入同一主域 → 409。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs/import", csrf, string(payload))
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("重复导入应 409:%d", resp.StatusCode)
	}

	// 导入即同步一次网关(*.efg.com 覆盖基域 efg.com → dom-1)。
	if len(sink.uploads) != 1 || sink.uploads[0] != "dom-1" {
		t.Fatalf("导入后应已下发 dom-1 一次:%v", sink.uploads)
	}

	// manual 证书续期 = 重新下发(同步)→ 200,且再下发一次。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs/"+imported.ID+"/renew", csrf, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manual 重新下发应 200:%d", resp.StatusCode)
	}
	if len(sink.uploads) != 2 {
		t.Fatalf("重新下发后应共下发两次:%v", sink.uploads)
	}

	// 自动续期开关 → 200。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs/"+imported.ID+"/auto-renew", csrf, `{"enabled":true}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("自动续期开关应 200:%d", resp.StatusCode)
	}

	// 删除 → 200;再查 → 404 cert_not_found。
	resp = doJSON(t, client, http.MethodDelete, srv.URL+"/api/certmgmt/certs/"+imported.ID, csrf, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("删除应 200:%d", resp.StatusCode)
	}
	resp = doJSON(t, client, http.MethodGet, srv.URL+"/api/certmgmt/certs/"+imported.ID, "", "")
	goneCode := certErrCode(t, resp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || goneCode != "cert_not_found" {
		t.Fatalf("删除后应 404/cert_not_found:%d/%s", resp.StatusCode, goneCode)
	}

	// 非法 PEM → 400 invalid_cert。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs/import", csrf,
		`{"certPem":"junk","keyPem":"junk"}`)
	badCode := certErrCode(t, resp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || badCode != "invalid_cert" {
		t.Fatalf("非法 PEM 应 400/invalid_cert:%d/%s", resp.StatusCode, badCode)
	}
}

// TestCertMgmtReplaceFlow:导入证书上传新证书原位替换(PUT /certs/{id})—— 200 且密文换新、
// 响应无 PEM、联动重下发;acme 行 409 cert_not_manual;404 / 400 / CSRF 校验。
func TestCertMgmtReplaceFlow(t *testing.T) {
	srv, cm, sink := setupCertMgmtServer(t)
	client, csrf := loginSR(t, srv.URL)

	cert1, key1 := srSelfSignedCert(t, "*.efg.com")
	importPayload, _ := json.Marshal(map[string]string{"certPem": cert1, "keyPem": key1})
	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs/import", csrf, string(importPayload))
	var imported struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&imported)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || imported.ID == "" {
		t.Fatalf("导入失败:%d", resp.StatusCode)
	}
	if len(sink.uploads) != 1 {
		t.Fatalf("导入应下发一次:%v", sink.uploads)
	}

	// 新证书替换(证书+密钥全新生成)。
	cert2, key2 := srSelfSignedCert(t, "*.efg.com")
	replacePayload, _ := json.Marshal(map[string]string{"certPem": cert2, "keyPem": key2})

	// 缺 CSRF → 403。
	resp = doJSON(t, client, http.MethodPut, srv.URL+"/api/certmgmt/certs/"+imported.ID, "", string(replacePayload))
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("缺 CSRF 应 403,得 %d", resp.StatusCode)
	}

	// 合法替换 → 200;id/source 不变;库内密文换成新的;再下发一次;响应不泄漏 PEM。
	resp = doJSON(t, client, http.MethodPut, srv.URL+"/api/certmgmt/certs/"+imported.ID, csrf, string(replacePayload))
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("替换应 200,得 %d:%s", resp.StatusCode, buf.String())
	}
	if strings.Contains(buf.String(), "BEGIN") {
		t.Fatalf("替换响应泄漏 PEM:%s", buf.String())
	}
	var replaced struct {
		ID            string `json:"id"`
		PrimaryDomain string `json:"primaryDomain"`
		Source        string `json:"source"`
		Status        string `json:"status"`
	}
	if err := json.Unmarshal(buf.Bytes(), &replaced); err != nil {
		t.Fatalf("解析响应:%v", err)
	}
	if replaced.ID != imported.ID || replaced.Source != "manual" || replaced.Status != "issued" || replaced.PrimaryDomain != "*.efg.com" {
		t.Fatalf("替换后契约不符:%+v", replaced)
	}
	gotCert, gotKey, err := cm.OpenCertPEM(context.Background(), imported.ID)
	if err != nil || strings.TrimSpace(gotCert) != strings.TrimSpace(cert2) || strings.TrimSpace(gotKey) != strings.TrimSpace(key2) {
		t.Fatalf("库内应存新证书:err=%v", err)
	}
	if len(sink.uploads) != 2 || sink.uploads[1] != "dom-1" {
		t.Fatalf("替换后应再下发 dom-1:%v", sink.uploads)
	}

	// acme 来源 → 409 cert_not_manual。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs", csrf,
		`{"primaryDomain":"a.example.com","dnsProviderId":"prov-1"}`)
	var acmeRow struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&acmeRow)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || acmeRow.ID == "" {
		t.Fatalf("创建 acme 行失败:%d", resp.StatusCode)
	}
	resp = doJSON(t, client, http.MethodPut, srv.URL+"/api/certmgmt/certs/"+acmeRow.ID, csrf, string(replacePayload))
	notManualCode := certErrCode(t, resp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || notManualCode != "cert_not_manual" {
		t.Fatalf("acme 行替换应 409/cert_not_manual,得 %d/%s", resp.StatusCode, notManualCode)
	}

	// 不存在的 id → 404 cert_not_found。
	resp = doJSON(t, client, http.MethodPut, srv.URL+"/api/certmgmt/certs/nope", csrf, string(replacePayload))
	nfCode := certErrCode(t, resp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || nfCode != "cert_not_found" {
		t.Fatalf("不存在应 404/cert_not_found,得 %d/%s", resp.StatusCode, nfCode)
	}

	// 垃圾 PEM / 证书密钥不配对 → 400 invalid_cert。
	for _, body := range []string{
		`{"certPem":"junk","keyPem":"junk"}`,
		mustJSON(t, map[string]string{"certPem": cert2, "keyPem": key1}),
	} {
		resp = doJSON(t, client, http.MethodPut, srv.URL+"/api/certmgmt/certs/"+imported.ID, csrf, body)
		badCode := certErrCode(t, resp)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || badCode != "invalid_cert" {
			t.Fatalf("非法 PEM 应 400/invalid_cert,得 %d/%s", resp.StatusCode, badCode)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestCertMgmtRenewKeyType:renew 请求体可选 {"keyType"} —— 非法枚举 → 400 invalid_cert_input;
// 合法切换 → 200 且返回行带新算法(切换后异步重新申请);空请求体 = 普通续期 → 200。
func TestCertMgmtRenewKeyType(t *testing.T) {
	srv, _, _ := setupCertMgmtServer(t)
	client, csrf := loginSR(t, srv.URL)

	// 建 ACME 证书(fake resolver 不真签发,pending 行足够断言)。
	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs", csrf,
		`{"primaryDomain":"a.example.com","dnsProviderId":"prov-1"}`)
	var created struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || created.ID == "" {
		t.Fatalf("创建应 201:%d %+v", resp.StatusCode, created)
	}
	certURL := srv.URL + "/api/certmgmt/certs/" + created.ID
	renewURL := certURL + "/renew"

	// 非法 keyType → 400 invalid_cert_input(纯入参校验,不看 in-flight 锁)。
	resp = doJSON(t, client, http.MethodPost, renewURL, csrf, `{"keyType":"rsa-512"}`)
	code := certErrCode(t, resp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || code != "invalid_cert_input" {
		t.Fatalf("非法 keyType 应 400/invalid_cert_input:%d/%s", resp.StatusCode, code)
	}

	// create 的异步签发协程持有 in-flight 锁:不等它落定就切换算法会 409 cert_busy。
	waitCertSettled(t, client, certURL)

	// 合法切换 → 200,返回行 keyType 已切换。
	resp = postRenewUntilIdle(t, client, csrf, renewURL, `{"keyType":"rsa-3072"}`)
	var renewed struct {
		KeyType string `json:"keyType"`
		Status  string `json:"status"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&renewed)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || renewed.KeyType != "rsa-3072" {
		t.Fatalf("切换算法应 200/keyType=rsa-3072:%d %+v", resp.StatusCode, renewed)
	}

	// 等切换的异步协程落定;空请求体 = 普通续期 → 200。
	waitCertSettled(t, client, certURL)
	resp = postRenewUntilIdle(t, client, csrf, renewURL, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("空请求体续期应 200:%d", resp.StatusCode)
	}
	// 收尾:等这次续期的协程落定,不让它写到测试清理后已关闭的库。
	waitCertSettled(t, client, certURL)
}

// TestCertMgmtAddDomains:POST /certs/{id}/domains 追加域名(单域名 → 双域名升级)——
// manual 行 409 cert_not_acme;入参校验(非法域名/根区外/全重复/行不存在);acme 行
// 成功 → 200 且目标域名集合并(小写去重、主域在前)。
func TestCertMgmtAddDomains(t *testing.T) {
	srv, _, _ := setupCertMgmtServer(t)
	client, csrf := loginSR(t, srv.URL)

	// 导入一张 manual 证书(升级只对 acme 行开放)。
	certPEM, keyPEM := srSelfSignedCert(t, "*.efg.com")
	resp := doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs/import", csrf,
		mustJSON(t, map[string]string{"certPem": certPEM, "keyPem": keyPEM}))
	var imported struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&imported)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || imported.ID == "" {
		t.Fatalf("导入应 201:%d %+v", resp.StatusCode, imported)
	}
	// manual 行 → 409 cert_not_acme。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs/"+imported.ID+"/domains", csrf,
		`{"domains":["efg.com"]}`)
	code := certErrCode(t, resp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || code != "cert_not_acme" {
		t.Fatalf("manual 行应 409/cert_not_acme:%d/%s", resp.StatusCode, code)
	}

	// 建 ACME 证书(fake resolver 不真签发;zones = example.com)。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs", csrf,
		`{"primaryDomain":"a.example.com","dnsProviderId":"prov-1"}`)
	var created struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || created.ID == "" {
		t.Fatalf("创建应 201:%d %+v", resp.StatusCode, created)
	}
	certURL := srv.URL + "/api/certmgmt/certs/" + created.ID
	domainsURL := certURL + "/domains"

	// 入参校验:非法域名 / 根区外 / 全重复 → 400(各错误码)。
	for _, tc := range []struct{ name, body, want string }{
		{"非法域名", `{"domains":["not a domain"]}`, "invalid_cert_domain"},
		{"根区外", `{"domains":["b.other.com"]}`, "zone_uncovered"},
		{"全重复", `{"domains":["a.example.com","A.EXAMPLE.COM"]}`, "cert_no_new_domains"},
	} {
		resp = doJSON(t, client, http.MethodPost, domainsURL, csrf, tc.body)
		code = certErrCode(t, resp)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || code != tc.want {
			t.Fatalf("%s:应 400/%s,得 %d/%s", tc.name, tc.want, resp.StatusCode, code)
		}
	}
	// 行不存在 → 404 cert_not_found。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/certs/cert-nope/domains", csrf,
		`{"domains":["b.example.com"]}`)
	goneCode := certErrCode(t, resp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound || goneCode != "cert_not_found" {
		t.Fatalf("不存在证书应 404/cert_not_found:%d/%s", resp.StatusCode, goneCode)
	}

	// create 的异步签发协程持有 in-flight 锁:不等它落定就追加域名会 409 cert_busy。
	waitCertSettled(t, client, certURL)

	// 成功追加 → 200,返回行目标域名集已合并(小写去重、主域在前、追加保序)。
	resp = postDomainsUntilIdle(t, client, csrf, domainsURL, `{"domains":[" WWW.EXAMPLE.COM ","api.example.com"]}`)
	var upgraded struct {
		Domains []string `json:"domains"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&upgraded)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(upgraded.Domains) != 3 ||
		upgraded.Domains[0] != "a.example.com" || upgraded.Domains[1] != "www.example.com" ||
		upgraded.Domains[2] != "api.example.com" {
		t.Fatalf("追加域名应 200 且域名集合并:%d %+v", resp.StatusCode, upgraded)
	}
	// 收尾:等升级的异步协程落定,不让它写到测试清理后已关闭的库。
	waitCertSettled(t, client, certURL)
}

// postDomainsUntilIdle 发追加域名请求并返回 200 的响应(响应体留给调用方);409 cert_busy
// 则重试(理由同 postRenewUntilIdle:失败协程的 markFailed 落库在 in-flight 锁释放之前)。
func postDomainsUntilIdle(t *testing.T, client *http.Client, csrf, domainsURL, body string) *http.Response {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp := doJSON(t, client, http.MethodPost, domainsURL, csrf, body)
		if resp.StatusCode == http.StatusOK {
			return resp
		}
		status := resp.StatusCode
		resp.Body.Close()
		if status != http.StatusConflict || time.Now().After(deadline) {
			t.Fatalf("追加域名应 200,得 %d", status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitCertSettled 轮询 GET 直到证书稳定在终态(fake resolver 下签发协程必以 failed 落定):
// 连续 3 次读到非 pending 才算数 —— renew 刚返回时读到的可能是上一轮留下的 failed,新协程
// 还没把它改回 pending。异步签发/续期协程持有 in-flight 锁,未落定时发 renew 会 409 cert_busy。
func waitCertSettled(t *testing.T, client *http.Client, certURL string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	stable := 0
	for time.Now().Before(deadline) {
		resp := doJSON(t, client, http.MethodGet, certURL, "", "")
		var cur struct {
			Status string `json:"status"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&cur)
		resp.Body.Close()
		if cur.Status == "pending" || cur.Status == "" {
			stable = 0
		} else if stable++; stable >= 3 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("证书 %s 的异步协程未在期限内落定", certURL)
}

// postRenewUntilIdle 发 renew 并返回 200 的响应(响应体留给调用方);409 cert_busy 则重试。
// 即便已轮询到终态仍可能吃 409:失败协程的 markFailed 落库在 in-flight 锁释放(defer)
// 之前。被 409 拒绝的请求不留任何改动(切换算法先占位后落库),重试是安全的。
func postRenewUntilIdle(t *testing.T, client *http.Client, csrf, renewURL, body string) *http.Response {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp := doJSON(t, client, http.MethodPost, renewURL, csrf, body)
		if resp.StatusCode == http.StatusOK {
			return resp
		}
		status := resp.StatusCode
		resp.Body.Close()
		if status != http.StatusConflict || time.Now().After(deadline) {
			t.Fatalf("renew 应 200,得 %d", status)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestCertMgmtEngine:本地引擎探测/显式安装(脚本释放到临时 home;Windows 缺 sh → 502)。
func TestCertMgmtEngine(t *testing.T) {
	srv, cm, _ := setupCertMgmtServer(t)
	// 引擎安装目录指到测试临时目录,不污染工作目录。
	cm.(interface{ SetHomeDir(string) }).SetHomeDir(t.TempDir())
	client, csrf := loginSR(t, srv.URL)

	// 探测 → 200,三态字段可解码(初始未安装)。
	resp := doJSON(t, client, http.MethodGet, srv.URL+"/api/certmgmt/engine", "", "")
	var eng struct {
		Installed bool   `json:"installed"`
		Ready     bool   `json:"ready"`
		Version   string `json:"version"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&eng)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || eng.Installed {
		t.Fatalf("引擎探测应 200/installed=false:%d %+v", resp.StatusCode, eng)
	}

	// 显式安装:依赖齐备(本机有 sh/curl/openssl,如 Git Bash)→ 200;缺依赖 → 502。
	// 不绑定 OS:开发机 PATH 里常有 Git Bash 的 POSIX 工具,二者都是合法结果。
	resp = doJSON(t, client, http.MethodPost, srv.URL+"/api/certmgmt/engine/deploy", csrf, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("本地安装应 200(依赖齐)或 502(缺依赖):%d", resp.StatusCode)
	}
}

// TestCertMgmtNilService:未注入证书管理服务 → 端点 503。
func TestCertMgmtNilService(t *testing.T) {
	st := testStoreAuth(t)
	authSvc := auth.NewService(st.DB, nil)
	if err := authSvc.Bootstrap("admin", "testpass", ""); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	srv := httptest.NewServer(New(testWebFSAuth(), authSvc))
	t.Cleanup(srv.Close)
	client, _ := loginSR(t, srv.URL)

	resp := doJSON(t, client, http.MethodGet, srv.URL+"/api/certmgmt/certs", "", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("未初始化应 503:%d", resp.StatusCode)
	}
}
