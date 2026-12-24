package servicereg

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/storetest"
	"github.com/huangchengsir/pipewright/internal/target"
)

// --- 渲染单测(纯函数) ----------------------------------------------------

func TestRenderNginxConfEmpty(t *testing.T) {
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, nil, nil, nil, nil, 0, nil, nil).Text()
	if strings.Contains(out, "ssl_certificate") || strings.Contains(out, "stream {") {
		t.Fatalf("空输入不应渲染证书/流块:\n%s", out)
	}
	if !strings.Contains(out, "listen 80 default_server;") {
		t.Fatalf("空配置仍应有 80 兜底 server:\n%s", out)
	}
	if !strings.Contains(out, "resolver 127.0.0.11 valid=10s") {
		t.Fatalf("应始终渲染 Docker 内嵌 DNS resolver:\n%s", out)
	}
}

func TestRenderNginxConfHTTPS(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: true}
	svc := RegisteredService{ID: "s1", Name: "abc", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080, EdgeHTTPS: true, Enabled: true}
	inst := Instance{ID: "i1", ServiceID: "s1", ServerID: "sv1", Container: "web", Port: 8080, HostPort: 20001, Attached: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, []Instance{inst}, map[string]string{"sv1": "10.0.0.5"}, 0, nil, nil).Text()

	mustContain := []string{
		"server_name abc.efg.com;",
		"listen 443 ssl;",
		"ssl_certificate /etc/pipewright/certs/efg.com/fullchain.pem;",
		"ssl_certificate_key /etc/pipewright/certs/efg.com/privkey.pem;",
		"upstream pw_abc {",
		"server 10.0.0.5:20001 max_fails=2 fail_timeout=10s;",
		"proxy_pass http://pw_abc;",
		"proxy_set_header X-Forwarded-Proto https;",
		// 80 → 443 跳转:站点文件内该 FQDN 自己的跳转 server 块。
		"server_name abc.efg.com;\n    return 301 https://$host$request_uri;",
		// WebSocket 头。
		"proxy_set_header Upgrade $http_upgrade;",
		// 上游长连接池 + 实例池非 WS 请求清空 Connection(否则 keepalive 无法复用后端连接)。
		"keepalive 32;",
		"''      \"\";",
		"proxy_set_header Connection $connection_upgrade;",
	}
	for _, want := range mustContain {
		if !strings.Contains(out, want) {
			t.Fatalf("缺片段 %q:\n%s", want, out)
		}
	}
	// 实例池服务不得走 address 的 close 变量(否则与 upstream keepalive 冲突)。
	if strings.Contains(out, "proxy_set_header Connection $connection_upgrade_addr;") {
		t.Fatalf("实例池服务不应使用 address 的 Connection 变量:\n%s", out)
	}
	if strings.Contains(out, "load_module") {
		t.Fatalf("无 tcp 服务不应加载 stream 模块:\n%s", out)
	}
}

// TestRenderNginxConfDomainMember 域名注册的服务器:upstream 成员原样写域名(控制端不代
// 解析成 IP),由网关容器 DNS 在 reload 时解析 —— 动态 IP 变化后重新 apply 即生效。
func TestRenderNginxConfDomainMember(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	svc := RegisteredService{ID: "s1", Name: "abc", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080, Enabled: true}
	insts := []Instance{
		{ID: "i1", ServiceID: "s1", ServerID: "sv1", Container: "web", Port: 8080, HostPort: 20000, Attached: true},
		{ID: "i2", ServiceID: "s1", ServerID: "sv2", Container: "web", Port: 8080, HostPort: 20000, Attached: true},
	}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, insts,
		map[string]string{"sv1": "node-a.example.com", "sv2": "192.168.68.247"}, 0, nil, nil).Text()

	if !strings.Contains(out, "server node-a.example.com:20000 max_fails=2 fail_timeout=10s;") {
		t.Fatalf("域名成员应原样渲染:\n%s", out)
	}
	if !strings.Contains(out, "server 192.168.68.247:20000 max_fails=2 fail_timeout=10s;") {
		t.Fatalf("IP 成员应原样渲染:\n%s", out)
	}
}

// TestRenderNginxConfAliases 多子域名:别名 FQDN 与主 FQDN 同一 server 块 server_name
// (443 vhost 与 80→443 跳转块均多值),文件名与 upstream 命名仍用主 FQDN/主名;
// 无证书基域同样多值;tcp 服务别名不渲染(stream 不按域名路由)。
func TestRenderNginxConfAliases(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: true}
	plain := Domain{ID: "d2", BaseDomain: "xyz.com", HasCert: false}
	svc := RegisteredService{ID: "s1", Name: "abc", Aliases: []string{"zz", "aa"}, DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080, EdgeHTTPS: true, Enabled: true}
	svc2 := RegisteredService{ID: "s2", Name: "app", DomainID: "d2", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindContainer, Upstream: "app", UpstreamPort: 8080, Enabled: true}
	tcp := RegisteredService{ID: "s3", Name: "db", Aliases: []string{"db2"}, DomainID: "d1", Protocol: ProtocolTCP,
		UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 3306, TCPListenPort: 13306, Enabled: true}
	insts := []Instance{
		{ID: "i1", ServiceID: "s1", ServerID: "sv1", Container: "web", Port: 8080, HostPort: 20001, Attached: true},
		{ID: "i2", ServiceID: "s2", ServerID: "sv1", Container: "app", Port: 8080, HostPort: 20002, Attached: true},
	}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom, plain}, []RegisteredService{svc, svc2, tcp}, insts, map[string]string{"sv1": "10.0.0.5"}, 0, nil, nil).Text()

	// server_name 多值:主 FQDN 恒首位,别名按字典序随后。
	for _, want := range []string{
		"server_name abc.efg.com aa.efg.com zz.efg.com;\n    return 301 https://$host$request_uri;",
		"server_name abc.efg.com aa.efg.com zz.efg.com;\n    ssl_certificate",
		"server_name app.xyz.com;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("缺片段 %q:\n%s", want, out)
		}
	}
	// 文件名与 upstream 命名仍用主 FQDN/主名。
	if !strings.Contains(out, "include /etc/pipewright/conf.d/abc.efg.com.conf;") {
		t.Fatalf("include 应引用主 FQDN 文件:\n%s", out)
	}
	if !strings.Contains(out, "upstream pw_abc {") || strings.Contains(out, "upstream pw_aa") {
		t.Fatalf("upstream 命名应按主名:\n%s", out)
	}
	// tcp 文件不含 server_name(别名不进 stream)。
	if strings.Contains(out, "db2.efg.com") {
		t.Fatalf("tcp 别名不应渲染:\n%s", out)
	}
}

func TestRenderNginxConfMultiInstance(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: true}
	svc := RegisteredService{ID: "s1", Name: "abc", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindContainer, Upstream: "abc-1", UpstreamPort: 8080, EdgeHTTPS: true, Enabled: true}
	// 故意乱序输入:实例按(服务器, 容器)升序渲染,detached / 地址未知 / 未发布宿主端口的
	// 容器实例不进池。
	insts := []Instance{
		{ID: "i2", ServiceID: "s1", ServerID: "sv2", Container: "abc-2", HostPort: 20002, Attached: true},
		{ID: "i1", ServiceID: "s1", ServerID: "sv1", Container: "abc-1", Port: 9090, HostPort: 20001, Attached: true},
		{ID: "i3", ServiceID: "s1", ServerID: "sv1", Container: "abc-3", Attached: false},
		{ID: "i4", ServiceID: "s1", ServerID: "sv9", Container: "abc-4", Attached: true},             // 地址未解析 → 跳过
		{ID: "i5", ServiceID: "s1", ServerID: "", Container: "abc-5", Attached: true},                // 遗留行 → 跳过
		{ID: "i6", ServiceID: "s1", ServerID: "sv2", Container: "abc-6", Port: 8080, Attached: true}, // 容器实例无宿主端口 → 跳过(死成员)
	}
	addrs := map[string]string{"sv1": "10.0.0.1", "sv2": "10.0.0.2"}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, insts, addrs, 3, nil, nil).Text()
	if !strings.Contains(out, "upstream pw_abc {") {
		t.Fatalf("应渲染 upstream 块:\n%s", out)
	}
	// abc-1(svc sv1,host 20001);abc-2(host 20002);abc-3 摘除/abc-4 无地址/abc-5 遗留/abc-6 无宿主端口不出现。
	for _, want := range []string{
		"server 10.0.0.1:20001 max_fails=2 fail_timeout=10s;",
		"server 10.0.0.2:20002 max_fails=2 fail_timeout=10s;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("实例成员不符(缺 %q):\n%s", want, out)
		}
	}
	// abc-6 的端口回落(10.0.0.2:8080 = 宿主无监听的死成员)不得渲染。
	if strings.Contains(out, "10.0.0.2:8080") {
		t.Fatalf("未发布宿主端口的容器实例不应渲染:\n%s", out)
	}
	for _, bad := range []string{"abc-3", "abc-4", "abc-5"} {
		if strings.Contains(out, bad) {
			t.Fatalf("%s 不应渲染:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "有 3 个实例因遗留数据") {
		t.Fatalf("跳过实例数应写入头注释:\n%s", out)
	}
	i1 := strings.Index(out, "server 10.0.0.1:")
	i2 := strings.Index(out, "server 10.0.0.2:")
	if i1 < 0 || i2 < 0 || i1 > i2 {
		t.Fatalf("实例应按服务器升序:\n%s", out)
	}
}

func TestRenderNginxConfAllInstancesDetached503(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	svc := RegisteredService{ID: "s1", Name: "abc", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindContainer, Upstream: "abc-1", UpstreamPort: 8080, Enabled: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, nil, nil, 0, nil, nil).Text()
	if !strings.Contains(out, "server_name abc.efg.com;") {
		t.Fatalf("server 块应保留:\n%s", out)
	}
	if !strings.Contains(out, "return 503;") {
		t.Fatalf("实例全摘除应 503 维护态:\n%s", out)
	}
	if strings.Contains(out, "upstream pw_abc") || strings.Contains(out, "proxy_pass") {
		t.Fatalf("无实例不应有 upstream/proxy_pass:\n%s", out)
	}
}

func TestRenderNginxConfAddressServiceWithInstances(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	// address 服务(非容器实例):有实例 → 走集群实例池;无实例 → 保留单上游变量动态解析。
	svc := RegisteredService{ID: "s1", Name: "abc", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 3000, Enabled: true}
	plain := RegisteredService{ID: "s2", Name: "plain", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.9", UpstreamPort: 3001, Enabled: true}
	insts := []Instance{{ID: "i1", ServiceID: "s1", ServerID: "app1", Container: "", Port: 8080, HostPort: 8080, Attached: true}}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc, plain}, insts, map[string]string{"app1": "10.0.0.7"}, 0, nil, nil).Text()
	if !strings.Contains(out, "upstream pw_abc {") || !strings.Contains(out, "server 10.0.0.7:8080 max_fails=2 fail_timeout=10s;") {
		t.Fatalf("非容器实例应进集群实例池:\n%s", out)
	}
	if !strings.Contains(out, "set $up_plain 10.0.0.9:3001;") {
		t.Fatalf("无实例的 address 服务应保留单上游动态解析:\n%s", out)
	}
	// address 单上游不复用连接 → 非 WS 用 close 变量;实例池服务用清空变量。
	if !strings.Contains(out, "proxy_set_header Connection $connection_upgrade_addr;") {
		t.Fatalf("address 单上游应用 close 变量:\n%s", out)
	}
}

// TestRenderNginxConfAddressHTTPSUpstream 显式 https:// 前缀的 address 单上游:变量只放
// host:port,proxy_pass 走 https + SNI + verify off,Host 头改写为上游主机名;裸地址上游
// 保持 http 变量反代 + Host 透传 $host。
func TestRenderNginxConfAddressHTTPSUpstream(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	https := RegisteredService{ID: "s1", Name: "pve", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "https://master.test.mylinkpi.com", UpstreamPort: 443, Enabled: true}
	plain := RegisteredService{ID: "s2", Name: "plain", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.9", UpstreamPort: 3001, Enabled: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{https, plain}, nil, nil, 0, nil, nil).Text()
	for _, want := range []string{
		"set $up_pve master.test.mylinkpi.com:443;",
		"proxy_pass https://$up_pve;",
		"proxy_ssl_server_name on;",
		"proxy_ssl_name master.test.mylinkpi.com;",
		"proxy_ssl_verify off;",
		"proxy_set_header Host master.test.mylinkpi.com;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("https 上游缺片段 %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "set $up_plain 10.0.0.9:3001;") || !strings.Contains(out, "proxy_pass http://$up_plain;") {
		t.Fatalf("裸地址上游应保持 http 变量反代:\n%s", out)
	}
	if !strings.Contains(out, "proxy_set_header Host $host;") {
		t.Fatalf("裸地址上游应透传 Host:\n%s", out)
	}
	// 注释里的目标回显保持 scheme://host:port,不能被 JoinHostPort 当成 IPv6 拼成 [https://...]。
	if !strings.Contains(out, "→ https://master.test.mylinkpi.com:443") || strings.Contains(out, "[https://") {
		t.Fatalf("上游注释应回显 https://host:port:\n%s", out)
	}
}

// TestRenderNginxConfEdgeHTTPSMixedGroup 证书域混合对外协议:80 块按站点分派(HTTPS 站点
// 301 跳转 location / HTTP 站点直连反代),不再整块 301;443 块两个站点都可达。
func TestRenderNginxConfEdgeHTTPSMixedGroup(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: true}
	force := RegisteredService{ID: "s1", Name: "app", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 3000, EdgeHTTPS: true, Enabled: true}
	direct := RegisteredService{ID: "s2", Name: "app", Path: "/api", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.9", UpstreamPort: 3001, Enabled: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{force, direct}, nil, nil, 0, nil, nil).Text()
	for _, want := range []string{
		// 80 块:/ 301 跳转;/api 直连(set + proxy_pass)。
		"location / {\n        return 301 https://$host$request_uri;\n    }",
		"location /api {",
		"set $up_app_api 10.0.0.9:3001;",
		// 443 块:两个站点均正常渲染。
		"listen 443 ssl;",
		"set $up_app 10.0.0.5:3000;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("混合组缺片段 %q:\n%s", want, out)
		}
	}
	// 整块 301(旧形态)不应出现:server_name 行后直接跟 return 301。
	if strings.Contains(out, "server_name app.efg.com;\n    return 301") {
		t.Fatalf("混合组不应整块 301:\n%s", out)
	}
	if strings.Count(out, "set $up_app_api ") != 2 {
		t.Fatalf("/api 应在 80 与 443 各渲染一次,得 %d:\n%s", strings.Count(out, "set $up_app_api "), out)
	}
}

// TestRenderNginxConfEdgeHTTPSNoCertFallback 无证书域的 edge-https 残留行(基域证书事后
// 被删):防御按 http 渲染 —— 80 直连、无 443/301,服务不丢失。
func TestRenderNginxConfEdgeHTTPSNoCertFallback(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	svc := RegisteredService{ID: "s1", Name: "abc", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 3000, EdgeHTTPS: true, Enabled: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, nil, nil, 0, nil, nil).Text()
	if strings.Contains(out, "listen 443") || strings.Contains(out, "return 301") {
		t.Fatalf("无证书域不应渲染 443/301:\n%s", out)
	}
	if !strings.Contains(out, "set $up_abc 10.0.0.5:3000;") {
		t.Fatalf("残留行应按 http 直连渲染:\n%s", out)
	}
}

// TestRenderNginxConfAddressEmptyUpstreamMaintenance 非容器「一键生成」形态:http+address
// 空上游(部署托管)+ 无实例 → 503 维护态;绝不能渲染出 "set $up_abc :8080" 的坏配置。
func TestRenderNginxConfAddressEmptyUpstreamMaintenance(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	svc := RegisteredService{ID: "s1", Name: "abc", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "", UpstreamPort: 8080, Enabled: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, nil, nil, 0, nil, nil).Text()
	if !strings.Contains(out, "return 503;") {
		t.Fatalf("空上游 address 服务应维护态:\n%s", out)
	}
	if strings.Contains(out, "set $up_abc") {
		t.Fatalf("空上游不应渲染变量反代:\n%s", out)
	}
	// 有 attached 实例后恢复正常反代(非容器实例 HostPort=0 继承 Port)。
	inst := Instance{ID: "i1", ServiceID: "s1", ServerID: "app1", Port: 8080, Attached: true}
	out = renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, []Instance{inst}, map[string]string{"app1": "10.0.0.7"}, 0, nil, nil).Text()
	if !strings.Contains(out, "server 10.0.0.7:8080 max_fails=2 fail_timeout=10s;") {
		t.Fatalf("实例上线后应进实例池:\n%s", out)
	}
}

// TestRenderNginxConfIPv6Bracketed IPv6 服务器地址 / 上游必须带方括号(裸拼冒号 nginx -t 失败,
// 会卡死整台网关的 apply)。
func TestRenderNginxConfIPv6Bracketed(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	svc := RegisteredService{ID: "s1", Name: "abc", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080, Enabled: true}
	inst := Instance{ID: "i1", ServiceID: "s1", ServerID: "sv6", Container: "web", HostPort: 20001, Attached: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, []Instance{inst}, map[string]string{"sv6": "fd00::1"}, 0, nil, nil).Text()
	if !strings.Contains(out, "server [fd00::1]:20001 max_fails=2 fail_timeout=10s;") {
		t.Fatalf("IPv6 实例成员应加方括号:\n%s", out)
	}
	// address 形态的 IPv6 上游同样加方括号。
	v6 := RegisteredService{ID: "s2", Name: "v6", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "fd00::9", UpstreamPort: 3000, Enabled: true}
	out = renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{v6}, nil, nil, 0, nil, nil).Text()
	if !strings.Contains(out, "set $up_v6 [fd00::9]:3000;") {
		t.Fatalf("IPv6 上游应加方括号:\n%s", out)
	}
}

func TestRenderNginxConfHTTPOnlyNoCert(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	svc := RegisteredService{Name: "abc", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 3000, Enabled: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, nil, nil, 0, nil, nil).Text()
	if strings.Contains(out, "listen 443") {
		t.Fatalf("无证书基域不应渲染 443:\n%s", out)
	}
	if !strings.Contains(out, "server_name abc.efg.com;") {
		t.Fatalf("应有 80 server 块:\n%s", out)
	}
	if !strings.Contains(out, "set $up_abc 10.0.0.5:3000;") {
		t.Fatalf("address 上游应直接反代:\n%s", out)
	}
	if !strings.Contains(out, "X-Forwarded-Proto http;") {
		t.Fatalf("明文 HTTP 应标记 proto http:\n%s", out)
	}
}

func TestRenderNginxConfTCP(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	svc := RegisteredService{Name: "my-db", DomainID: "d1", Protocol: ProtocolTCP,
		UpstreamKind: UpstreamKindContainer, Upstream: "mysql", UpstreamPort: 3306,
		TCPListenPort: 13306, Enabled: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, nil, nil, 0, nil, nil).Text()
	for _, want := range []string{
		"load_module /usr/lib/nginx/modules/ngx_stream_module.so;",
		"stream {",
		"listen 13306;",
		"set $up_my_db mysql:3306;",
		"proxy_pass $up_my_db;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("TCP 块缺片段 %q:\n%s", want, out)
		}
	}
}

func TestRenderNginxConfSortedDeterministic(t *testing.T) {
	dom1 := Domain{ID: "d1", BaseDomain: "aaa.com", HasCert: true}
	dom2 := Domain{ID: "d2", BaseDomain: "zzz.com", HasCert: true}
	mk := func(name, domID string) RegisteredService {
		return RegisteredService{ID: "s-" + name, Name: name, DomainID: domID, Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindContainer, Upstream: name + "c", UpstreamPort: 80, EdgeHTTPS: true, Enabled: true}
	}
	insts := []Instance{
		{ID: "i1", ServiceID: "s-alpha", ServerID: "sv1", Container: "alphac", Attached: true},
		{ID: "i2", ServiceID: "s-zeta", ServerID: "sv2", Container: "zetac", Attached: true},
	}
	addrs := map[string]string{"sv1": "10.0.0.1", "sv2": "10.0.0.2"}
	services := []RegisteredService{mk("zeta", "d2"), mk("alpha", "d1")}
	a := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom1, dom2}, services, insts, addrs, 0, nil, nil).Text()
	// 输入顺序无关:打乱后重渲染结果应逐字节一致。
	services2 := []RegisteredService{mk("alpha", "d1"), mk("zeta", "d2")}
	insts2 := []Instance{insts[1], insts[0]}
	b := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom2, dom1}, services2, insts2, addrs, 0, nil, nil).Text()
	if a != b {
		t.Fatalf("渲染应确定性(输入顺序无关):\n--- a ---\n%s\n--- b ---\n%s", a, b)
	}
	ai := strings.Index(a, "alpha.aaa.com")
	zi := strings.Index(a, "zeta.zzz.com")
	if ai < 0 || zi < 0 || ai > zi {
		t.Fatalf("应按 FQDN 升序:\n%s", a)
	}
}

func TestRenderNginxConfDisabledSkipped(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: true}
	svc := RegisteredService{Name: "abc", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080, Enabled: false}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{svc}, nil, nil, 0, nil, nil).Text()
	if strings.Contains(out, "abc.efg.com") {
		t.Fatalf("禁用服务不应渲染:\n%s", out)
	}
}

// TestRenderNginxConfPerServiceFiles 验证「每服务一个 conf 文件 + 主配置 include」的拆分
// 形态:主配置只含全局指令与显式 include;upstream/vhost/stream server 全部落在 conf.d/
// 服务文件里。文件粒度 = http 站点(FQDN;同 FQDN 多 path 必须共用一个 server 块,故同
// 文件),tcp 服务独立 <fqdn>.tcp.conf;沙箱变体仅 include 目录不同(先测后换校验用)。
func TestRenderNginxConfPerServiceFiles(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: true}
	web := RegisteredService{ID: "s-web", Name: "app", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindStatic, EdgeHTTPS: true, Enabled: true}
	api := RegisteredService{ID: "s-api", Name: "app", Path: "/api", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindContainer, Upstream: "app-1", UpstreamPort: 8080, EdgeHTTPS: true, Enabled: true}
	db := RegisteredService{ID: "s-db", Name: "db", DomainID: "d1", Protocol: ProtocolTCP,
		UpstreamKind: UpstreamKindContainer, Upstream: "mysql", UpstreamPort: 3306, TCPListenPort: 13306, Enabled: true}
	inst := Instance{ID: "i1", ServiceID: "s-api", ServerID: "sv1", Container: "app-1", Port: 8080, HostPort: 20001, Attached: true}
	r := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{web, api, db}, []Instance{inst}, map[string]string{"sv1": "10.0.0.5"}, 0, nil, nil)

	if len(r.Files) != 2 {
		t.Fatalf("应为 2 个文件(http 站点 + tcp 服务),得 %d:%v", len(r.Files), r.Files)
	}
	if r.Files[0].Name != "app.efg.com.conf" || r.Files[1].Name != "db.efg.com.tcp.conf" {
		t.Fatalf("文件名应按 FQDN 命名并升序:%v", r.Files)
	}
	// 主配置:显式逐个 include;服务细节(upstream/vhost/监听)一律不在主配置里。
	for _, want := range []string{
		"include " + nginxConfDir + "/app.efg.com.conf;",
		"include " + nginxConfDir + "/db.efg.com.tcp.conf;",
		"load_module /usr/lib/nginx/modules/ngx_stream_module.so;",
		"stream {",
		"listen 80 default_server;",
	} {
		if !strings.Contains(r.Main, want) {
			t.Fatalf("主配置缺 %q:\n%s", want, r.Main)
		}
	}
	for _, bad := range []string{"upstream pw_", "server_name app.efg.com;", "listen 13306;", "alias /etc/pipewright/static/"} {
		if strings.Contains(r.Main, bad) {
			t.Fatalf("主配置不应含服务细节 %q:\n%s", bad, r.Main)
		}
	}
	// http 站点文件:同 FQDN 多 path(静态 / + 反代 /api)共用一个文件、一个 server 块。
	httpf := r.Files[0].Content
	for _, want := range []string{"upstream pw_app_api {", "location / {", "location /api {", "server_name app.efg.com;"} {
		if !strings.Contains(httpf, want) {
			t.Fatalf("站点文件缺 %q:\n%s", want, httpf)
		}
	}
	// tcp 服务文件:stream server 透传。
	if !strings.Contains(r.Files[1].Content, "listen 13306;") || !strings.Contains(r.Files[1].Content, "proxy_pass $up_db;") {
		t.Fatalf("tcp 文件缺监听/转发:\n%s", r.Files[1].Content)
	}
	// 沙箱变体:仅 include 目录不同,服务文件内容一致。
	test := renderNginxConf(nginxStageDir+"/conf.d", defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{web, api, db}, []Instance{inst}, map[string]string{"sv1": "10.0.0.5"}, 0, nil, nil)
	if !strings.Contains(test.Main, "include "+nginxStageDir+"/conf.d/app.efg.com.conf;") {
		t.Fatalf("沙箱主配置应指向中转 conf.d:\n%s", test.Main)
	}
	if test.Files[0].Content != r.Files[0].Content || test.Files[1].Content != r.Files[1].Content {
		t.Fatalf("沙箱变体的服务文件应与正式渲染一致")
	}
}

// TestNginxConfRefsSkipsCommentsAndCerts:引用提取须跳过 # 注释(防头部说明「由下方
// include 引用」被当成路径),且不提取 ssl_certificate / ssl_certificate_key(私钥内容
// 不该经查看配置接口下发)。
func TestNginxConfRefsSkipsCommentsAndCerts(t *testing.T) {
	main := "# 由 Pipewright 自动生成,请勿手改。由下方 include 引用;本文件全量管理。\n" +
		"worker_processes auto;\n" +
		"http {\n" +
		"    include /etc/nginx/mime.types;\n" +
		"    # include /etc/nginx/dead.conf; 已废弃的注释指令\n" +
		"    include /etc/pipewright/nginx/conf.d/a.efg.com.conf;\n" +
		"    server {\n" +
		"        ssl_certificate /etc/pipewright/certs/efg.com/fullchain.pem;\n" +
		"        ssl_certificate_key /etc/pipewright/certs/efg.com/privkey.pem;\n" +
		"    }\n" +
		"}\n"
	got := nginxConfRefs(main)
	want := []string{"/etc/nginx/mime.types", "/etc/pipewright/nginx/conf.d/a.efg.com.conf"}
	if len(got) != len(want) {
		t.Fatalf("应恰好提取 %v,得 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 个引用应 %q,得 %q", i, want[i], got[i])
		}
	}
}

// --- 网关容器自举(回归:旧版自举配置把 return 放进 http 上下文,非法,容器崩溃循环) ---

func TestNginxBootstrapMinConfValid(t *testing.T) {
	// return 只允许 server/location/if 上下文;坏形态特征是 "http { return"。
	if strings.Contains(nginxBootstrapMinConf, "http { return") {
		t.Fatalf("自举配置不得在 http 上下文直接 return:\n%s", nginxBootstrapMinConf)
	}
	if !strings.Contains(nginxBootstrapMinConf, "http { server { return 404; } }") {
		t.Fatalf("自举配置应是最小合法形态(http>server>return 404):\n%s", nginxBootstrapMinConf)
	}
	// 自举脚本须字节精确识别旧版坏配置并重写,且保持前台主进程形态。
	for _, want := range []string{
		"| cmp -s - \"$conf\"",
		"printf '" + nginxBootstrapPoisonConf + "'",
		"printf '" + nginxBootstrapMinConf + "'",
		"exec nginx -c \"$conf\" -g \"daemon off;\"",
	} {
		if !strings.Contains(nginxBootstrapScript, want) {
			t.Fatalf("自举脚本缺片段 %q:\n%s", want, nginxBootstrapScript)
		}
	}
}

// gwContainerUp 是「容器在且端口映射吻合」的 fake 探测结果,label 为自举版本标签输出。
// .Config.Image 用完整 --format 串精确匹配(inspectNginx 的 Running|Image 合并查询不命中)。
func gwContainerUp(label string) func([]string) *target.ExecResult {
	return func(cmd []string) *target.ExecResult {
		joined := strings.Join(cmd, " ")
		switch {
		case strings.Contains(joined, "PortBindings"):
			return &target.ExecResult{ExitCode: 0, Stdout: "80/tcp=|80 443/tcp=|443 "} // inspectPortMap 新格式:HostIp|HostPort(空 = 全网卡)
		case strings.Contains(joined, "Config.Labels"):
			return &target.ExecResult{ExitCode: 0, Stdout: label}
		case strings.Contains(joined, "--format {{.Config.Image}}"):
			return &target.ExecResult{ExitCode: 0, Stdout: defaultNginxImage}
		}
		return nil
	}
}

func TestEnsureNginxRecreatesOnBootstrapVerMismatch(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("srv1")}); err != nil {
			t.Fatal(err)
		}
		// 容器在、端口吻合,但自举版本标签缺失(旧版容器,入口脚本烧死为坏配置自举)→ 重建。
		ft.resultFor = gwContainerUp("")
		if err := svc.Apply(ctx); err != nil {
			t.Fatalf("apply:%v", err)
		}
		if !hasCmd(ft, "docker", "rm", "-f", "pipewright-nginx") {
			t.Fatalf("标签不符应重建容器:\n%s", joinAllCmds(ft))
		}
		hasLabeledRun := false
		for _, c := range ft.execCalls {
			if strings.HasPrefix(strings.Join(c, " "), "docker run") &&
				strings.Contains(strings.Join(c, " "), "--label "+nginxBootstrapLabel+"="+nginxBootstrapVer) {
				hasLabeledRun = true
			}
		}
		if !hasLabeledRun {
			t.Fatalf("重建容器应带自举版本标签:\n%s", joinAllCmds(ft))
		}
	})
}

func TestEnsureNginxKeepsContainerWhenPortAndLabelMatch(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("srv1")}); err != nil {
			t.Fatal(err)
		}
		ft.resultFor = gwContainerUp(nginxBootstrapVer)
		if err := svc.Apply(ctx); err != nil {
			t.Fatalf("apply:%v", err)
		}
		if hasCmd(ft, "docker", "rm", "-f") || hasCmd(ft, "docker", "run") {
			t.Fatalf("端口与自举标签均吻合不应重建:\n%s", joinAllCmds(ft))
		}
		// 不重建时配置下发链仍应完整(沙箱校验 → cp 正式路径 → reload)。
		for _, prefix := range [][]string{
			{"docker", "exec", "pipewright-nginx", "nginx", "-t", "-c", nginxStageDir + "/nginx.test.conf"},
			{"docker", "cp", nginxStageDir + "/nginx.conf", "pipewright-nginx:" + nginxConfPath},
			{"docker", "exec", "pipewright-nginx", "nginx", "-s", "reload"},
		} {
			if !hasCmd(ft, prefix...) {
				t.Fatalf("缺命令 %v:\n%s", prefix, joinAllCmds(ft))
			}
		}
	})
}

// TestEnsureNginxRecreatesOnImageDrift:端口/自举标签均吻合,但容器创建引用与期望镜像
// 不符(改了镜像设置或环境变量)→ ensureNginx 应重建容器让新镜像生效。
func TestEnsureNginxRecreatesOnImageDrift(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("srv1")}); err != nil {
			t.Fatal(err)
		}
		base := gwContainerUp(nginxBootstrapVer)
		ft.resultFor = func(cmd []string) *target.ExecResult {
			if strings.Contains(strings.Join(cmd, " "), "--format {{.Config.Image}}") {
				return &target.ExecResult{ExitCode: 0, Stdout: "nginx:1.25-alpine"} // 旧引用
			}
			return base(cmd)
		}
		if err := svc.Apply(ctx); err != nil {
			t.Fatalf("apply:%v", err)
		}
		if !hasCmd(ft, "docker", "rm", "-f", "pipewright-nginx") {
			t.Fatalf("镜像引用漂移应重建容器:\n%s", joinAllCmds(ft))
		}
		if !hasCmd(ft, "docker", "run", "-d") {
			t.Fatalf("漂移重建应重新起容器:\n%s", joinAllCmds(ft))
		}
	})
}

// gwUpgradeProbe 按主机脚本化 UpgradeGatewayImage 的探测响应:
// srv1 容器镜像 ID 旧(sha256:old1)、pull 后本地新 ID(sha256:new1)→ changed;
// srv2 两侧同 ID → 未变。srv1 的裸 inspect(rm 后/apply 时)报不存在,触发全新重建。
func gwUpgradeProbe(sid string, cmd []string) *target.ExecResult {
	joined := strings.Join(cmd, " ")
	isIDQuery := strings.Contains(joined, "{{.Image}}")                  // 容器实际镜像 ID
	isRefQuery := strings.Contains(joined, "--format {{.Config.Image}}") // 容器创建引用
	isLocalQuery := strings.Contains(joined, "{{.Id}}")                  // 本地镜像 ID
	isPlainInspect := strings.HasPrefix(joined, "docker inspect ") && !strings.Contains(joined, "{{")
	switch sid {
	case "srv1":
		switch {
		case isIDQuery:
			return &target.ExecResult{ExitCode: 0, Stdout: "sha256:old1"}
		case isRefQuery:
			return &target.ExecResult{ExitCode: 0, Stdout: defaultNginxImage}
		case isLocalQuery:
			return &target.ExecResult{ExitCode: 0, Stdout: "sha256:new1"}
		case isPlainInspect:
			return &target.ExecResult{ExitCode: 1, Stderr: "No such container"}
		}
	case "srv2":
		switch {
		case isIDQuery, isLocalQuery:
			return &target.ExecResult{ExitCode: 0, Stdout: "sha256:same2"}
		case isRefQuery:
			return &target.ExecResult{ExitCode: 0, Stdout: defaultNginxImage}
		case isPlainInspect:
			return &target.ExecResult{ExitCode: 0}
		case strings.Contains(joined, "PortBindings"):
			return &target.ExecResult{ExitCode: 0, Stdout: "80/tcp=|80 443/tcp=|443 "} // inspectPortMap 新格式:HostIp|HostPort(空 = 全网卡)
		case strings.Contains(joined, "Config.Labels"):
			return &target.ExecResult{ExitCode: 0, Stdout: nginxBootstrapVer}
		}
	}
	return nil
}

// TestUpgradeGatewayImageFlow:双网关主机,一台镜像有更新(重建)、一台已是最新(不动)。
func TestUpgradeGatewayImageFlow(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestServiceMulti(t, st.DB, "srv1", "srv2")
		ft.resultForServer = gwUpgradeProbe
		res, err := svc.UpgradeGatewayImage(context.Background())
		if err != nil {
			t.Fatalf("upgrade:%v", err)
		}
		if res.Image != defaultNginxImage || len(res.Results) != 2 {
			t.Fatalf("聚合结果不符:%+v", res)
		}
		r1, r2 := res.Results[0], res.Results[1]
		if !r1.OK || !r1.Changed {
			t.Fatalf("srv1 应升级成功且有变化:%+v", r1)
		}
		if !r2.OK || r2.Changed {
			t.Fatalf("srv2 应已是最新未动:%+v", r2)
		}
		// 两台都 pull 过;只有 srv1 被 rm + 重建。
		for _, sid := range []string{"srv1", "srv2"} {
			if !hasCmdOn(ft, sid, "docker", "pull", defaultNginxImage) {
				t.Fatalf("%s 应 pull 期望镜像:\n%s", sid, joinAllCmds(ft))
			}
		}
		if !hasCmdOn(ft, "srv1", "docker", "rm", "pipewright-nginx") {
			t.Fatalf("srv1 有变化应先 rm 旧容器:\n%s", joinAllCmds(ft))
		}
		if hasCmdOn(ft, "srv2", "docker", "rm") {
			t.Fatalf("srv2 未变不应 rm:\n%s", joinAllCmds(ft))
		}
		if !hasCmdOn(ft, "srv1", "docker", "run", "-d") {
			t.Fatalf("srv1 应重建新容器:\n%s", joinAllCmds(ft))
		}
		if hasCmdOn(ft, "srv2", "docker", "run", "-d") {
			t.Fatalf("srv2 未变不应重建:\n%s", joinAllCmds(ft))
		}
	})
}

// TestUpgradeGatewayImageNotDeployed:主机上没有网关容器 → 该台 ok:false + 人读指引,不阻断。
func TestUpgradeGatewayImageNotDeployed(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("srv1")}); err != nil {
			t.Fatal(err)
		}
		ft.resultFor = func(cmd []string) *target.ExecResult {
			if strings.Contains(strings.Join(cmd, " "), "{{.Image}}") {
				return &target.ExecResult{ExitCode: 1, Stderr: "No such container"}
			}
			return nil
		}
		res, err := svc.UpgradeGatewayImage(ctx)
		if err != nil {
			t.Fatalf("upgrade:%v", err)
		}
		if len(res.Results) != 1 || res.Results[0].OK || !strings.Contains(res.Results[0].Error, "部署网关") {
			t.Fatalf("未部署应 ok:false + 指引:%+v", res.Results)
		}
		if hasCmd(ft, "docker", "rm") || hasCmd(ft, "docker", "run") {
			t.Fatalf("未部署不应触碰容器:\n%s", joinAllCmds(ft))
		}
	})
}

// TestUpgradeGatewayImageNoGateway:未配置网关主机 → ErrNoGateway。
func TestUpgradeGatewayImageNoGateway(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		if _, err := svc.UpgradeGatewayImage(context.Background()); err != ErrNoGateway {
			t.Fatalf("应 ErrNoGateway,得 %v", err)
		}
	})
}

// --- 校验单测 --------------------------------------------------------------

func TestValidateBaseDomain(t *testing.T) {
	for _, ok := range []string{"efg.com", "a-b.co.uk", "x.io"} {
		if err := validateBaseDomain(ok); err != nil {
			t.Fatalf("%q 应合法:%v", ok, err)
		}
	}
	for _, bad := range []string{"", "*.efg.com", "efg", "-a.com", "a-.com", "e fg.com", "EFG.COM", "a_b.com"} {
		if err := validateBaseDomain(bad); err == nil {
			t.Fatalf("%q 应非法", bad)
		}
	}
}

func TestValidUpstreamHost(t *testing.T) {
	for _, ok := range []string{"host.docker.internal", "10.0.0.5", "db.internal", "example.com"} {
		if !validUpstreamHost(ok) {
			t.Fatalf("%q 应合法", ok)
		}
	}
	for _, bad := range []string{"", "a b", "10.0.0.5:80", "x;rm", "-host"} {
		if validUpstreamHost(bad) {
			t.Fatalf("%q 应非法", bad)
		}
	}
}

// TestNormalizeUpstreamAddress address 上游的可选 http(s):// 前缀:归一小写存储、仅 http
// 服务可用、host 复用 validUpstreamHost;端口/基础路径拆到独立字段(见 parseUpstreamAddress)。
func TestNormalizeUpstreamAddress(t *testing.T) {
	// 裸地址:原样通过(网关默认 http 连上游)。
	for _, ok := range []string{"host.docker.internal", "10.0.0.5", "db.internal"} {
		if v, _, _, ok2 := parseUpstreamAddress(ProtocolHTTP, ok); !ok2 || v != ok {
			t.Fatalf("%q 应原样通过,得 %q ok=%v", ok, v, ok2)
		}
	}
	// 显式 scheme(http 服务):scheme 归一小写(host 大小写不敏感,原样保留)。
	if v, _, _, ok := parseUpstreamAddress(ProtocolHTTP, "https://master.test.example.com"); !ok || v != "https://master.test.example.com" {
		t.Fatalf("https 前缀应原样存储,得 %q ok=%v", v, ok)
	}
	if v, _, _, ok := parseUpstreamAddress(ProtocolHTTP, "HTTPS://master.test.example.com"); !ok || v != "https://master.test.example.com" {
		t.Fatalf("scheme 应归一小写,得 %q ok=%v", v, ok)
	}
	if v, _, _, ok := parseUpstreamAddress(ProtocolHTTP, "HTTP://10.0.0.5"); !ok || v != "http://10.0.0.5" {
		t.Fatalf("http 前缀应归一存储,得 %q ok=%v", v, ok)
	}
	if _, _, _, ok := parseUpstreamAddress(ProtocolHTTP, "https://host.docker.internal"); !ok {
		t.Fatalf("https://host.docker.internal 应合法")
	}
	// 前缀带端口:合法,端口拆出(不再要求走独立字段)。
	if v, port, _, ok := parseUpstreamAddress(ProtocolHTTP, "https://host.example.com:8443"); !ok || v != "https://host.example.com" || port != 8443 {
		t.Fatalf("https://host.example.com:8443 应拆出端口,得 %q %d ok=%v", v, port, ok)
	}
	// 非法形态。
	for _, bad := range []string{"ftp://x", "https://", "https://a b", "https://-bad", "https://host:8443x"} {
		if _, _, _, ok := parseUpstreamAddress(ProtocolHTTP, bad); ok {
			t.Fatalf("%q 应非法", bad)
		}
	}
	// tcp 上游不接受 scheme 前缀(stream 透传无 TLS 反代语义)。
	if _, _, _, ok := parseUpstreamAddress(ProtocolTCP, "https://db.internal"); ok {
		t.Fatalf("tcp 上游不应接受 scheme 前缀")
	}
}

func TestValidateSettings(t *testing.T) {
	good := Settings{HTTPPort: 80, HTTPSPort: 443, Image: "nginx:stable-alpine",
		Network: "pipewright-gateway", ContainerName: "pipewright-nginx", VolumeName: "pipewright_nginx",
		StaticRoot: defaultStaticRoot}
	if err := validateSettings(good); err != nil {
		t.Fatalf("默认设置应合法:%v", err)
	}
	bads := []Settings{
		{HTTPPort: 0, HTTPSPort: 443},                           // 端口越界
		{HTTPPort: 80, HTTPSPort: 80},                           // 端口相同
		{HTTPPort: 80, HTTPSPort: 443, Image: "-x"},             // 镜像 flag 注入
		{HTTPPort: 80, HTTPSPort: 443, Network: "a b"},          // 网络名非法
		{HTTPPort: 80, HTTPSPort: 443, StaticRoot: "var/lib/x"}, // 静态根目录非绝对路径
		{HTTPPort: 80, HTTPSPort: 443, StaticRoot: "/a b/c"},    // 静态根目录非法字符
		{HTTPPort: 80, HTTPSPort: 443, StaticRoot: "/a/"},       // 静态根目录尾斜杠
	}
	for i, b := range bads {
		b.Image = orDefaultStr(b.Image, good.Image)
		b.Network = orDefaultStr(b.Network, good.Network)
		b.ContainerName = orDefaultStr(b.ContainerName, good.ContainerName)
		b.VolumeName = orDefaultStr(b.VolumeName, good.VolumeName)
		b.StaticRoot = orDefaultStr(b.StaticRoot, good.StaticRoot)
		if err := validateSettings(b); err == nil {
			t.Fatalf("第 %d 组应非法:%+v", i, b)
		}
	}
}

func orDefaultStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// --- 领域服务单测(fake target + 透传 sealer + storetest 双方言) -----------

// fakeSealer 是明文透传的假保险库(仅测流转,不测加密本身)。
type fakeSealer struct{}

func (fakeSealer) SealSecret(p []byte) ([]byte, error) { return append([]byte("sealed:"), p...), nil }
func (fakeSealer) OpenSecret(s []byte) ([]byte, error) {
	return []byte(strings.TrimPrefix(string(s), "sealed:")), nil
}

// fakeTarget 是捕获 Exec/Upload 的假 target.Service(照抄 proxy 包测试桩)。
// 记录受 mu 保护(并发 apply 测试从多个 goroutine 调用);resultFor 在锁外调用,可在里面
// 卡住模拟慢命令。并发场景读记录须经 cmdSnapshot。
type fakeTarget struct {
	mu              sync.Mutex
	execCalls       [][]string
	execServers     []string // 与 execCalls 一一对应:该次命令发往的 serverID
	uploads         []string
	uploadServers   []string // 与 uploads 一一对应:该次上传发往的 serverID
	uploadBytes     map[string]string
	resultFor       func(cmd []string) *target.ExecResult
	resultForServer func(serverID string, cmd []string) *target.ExecResult // 优先于 resultFor
}

// DockerLogin 满足 target.Service 接口(部署私有仓库登录追加);测试桩不触网,直接成功。
func (f *fakeTarget) DockerLogin(context.Context, string, string, string) error { return nil }

// Dial / DialDirect 满足 target.Service 接口(0099 SSH 隧道追加);测试桩不建连。
func (f *fakeTarget) Dial(context.Context, string) (target.SSHClient, error) {
	return nil, nil
}
func (f *fakeTarget) DialDirect(context.Context, string, int, string, string) (target.SSHClient, error) {
	return nil, nil
}

// SetPlacement / ListPools 满足 target.Service 接口(0084 服务器池追加);测试桩不落库。
func (f *fakeTarget) SetPlacement(context.Context, string, string, string) error { return nil }
func (f *fakeTarget) ListPools(context.Context) ([]*target.ServerPool, error)    { return nil, nil }
func (f *fakeTarget) Exec(_ context.Context, serverID string, cmd []string) (*target.ExecResult, error) {
	f.mu.Lock()
	f.execCalls = append(f.execCalls, cmd)
	f.execServers = append(f.execServers, serverID)
	f.mu.Unlock()
	if f.resultForServer != nil {
		if r := f.resultForServer(serverID, cmd); r != nil {
			return r, nil
		}
	}
	if f.resultFor != nil {
		if r := f.resultFor(cmd); r != nil {
			return r, nil
		}
	}
	// mktemp -d(证书私有临时目录):默认回一个格式合法的固定路径;生产侧校验格式后才使用。
	if len(cmd) == 3 && cmd[0] == "mktemp" && cmd[1] == "-d" {
		return &target.ExecResult{ExitCode: 0, Stdout: fakeCertTmpDir}, nil
	}
	return &target.ExecResult{ExitCode: 0}, nil
}

// cmdSnapshot 返回已记录命令的拷贝(持锁读取;并发断言必须经它读)。
func (f *fakeTarget) cmdSnapshot() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.execCalls...)
}

// ExecWithStdin 满足 target.Service 接口(sudo -S 追加);servicereg 不用 stdin,转发 Exec 语义。
func (f *fakeTarget) ExecWithStdin(ctx context.Context, id string, cmd []string, stdin io.Reader) (*target.ExecResult, error) {
	_, _ = io.Copy(io.Discard, stdin)
	return f.Exec(ctx, id, cmd)
}

func (f *fakeTarget) Upload(_ context.Context, serverID string, content io.Reader, remotePath string) error {
	// 先在锁外读尽内容(读可能阻塞),再持锁记账。
	b, _ := io.ReadAll(content)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploads = append(f.uploads, remotePath)
	f.uploadServers = append(f.uploadServers, serverID)
	if f.uploadBytes == nil {
		f.uploadBytes = map[string]string{}
	}
	f.uploadBytes[remotePath] = string(b)
	return nil
}

func (f *fakeTarget) Get(context.Context, string) (*target.Server, error) { return nil, nil }
func (f *fakeTarget) List(context.Context) ([]*target.Server, error)      { return nil, nil }
func (f *fakeTarget) Download(context.Context, string, string, io.Writer) (int64, error) {
	return 0, nil
}
func (f *fakeTarget) Create(context.Context, target.CreateInput) (*target.Server, error) {
	return nil, nil
}
func (f *fakeTarget) Update(context.Context, string, target.UpdateInput) (*target.Server, error) {
	return nil, nil
}
func (f *fakeTarget) Delete(context.Context, string) error                     { return nil }
func (f *fakeTarget) Test(context.Context, string) (*target.TestResult, error) { return nil, nil }
func (f *fakeTarget) ExecStream(context.Context, string, []string) (io.ReadCloser, error) {
	return nil, nil
}
func (f *fakeTarget) ExecInteractive(context.Context, string, []string) (target.Session, error) {
	return nil, nil
}

func hasCmd(f *fakeTarget, prefix ...string) bool {
	joined := strings.Join(prefix, " ")
	for _, c := range f.execCalls {
		if strings.HasPrefix(strings.Join(c, " "), joined) {
			return true
		}
	}
	return false
}

// nthCmdIndex 返回第 n 条(从 1 数)匹配前缀的命令序号(不足 n 条则 -1;顺序断言用)。
func nthCmdIndex(cmds [][]string, n int, prefix ...string) int {
	joined := strings.Join(prefix, " ")
	for i, c := range cmds {
		if strings.HasPrefix(strings.Join(c, " "), joined) {
			n--
			if n == 0 {
				return i
			}
		}
	}
	return -1
}

// countCmdExact 统计与 want 逐参数完全相等的命令条数(「恰一次」断言用)。
func countCmdExact(cmds [][]string, want ...string) int {
	joined := strings.Join(want, " ")
	n := 0
	for _, c := range cmds {
		if strings.Join(c, " ") == joined {
			n++
		}
	}
	return n
}

// joinCmds 把命令清单拼成每行一条(断言失败时展示)。
func joinCmds(cmds [][]string) string {
	var b strings.Builder
	for _, c := range cmds {
		b.WriteString(strings.Join(c, " ") + "\n")
	}
	return b.String()
}

// hasCmdOn 报告是否向指定主机发过匹配前缀的命令(多机 apply 断言用)。
func hasCmdOn(f *fakeTarget, serverID string, prefix ...string) bool {
	joined := strings.Join(prefix, " ")
	for i, c := range f.execCalls {
		if f.execServers[i] == serverID && strings.HasPrefix(strings.Join(c, " "), joined) {
			return true
		}
	}
	return false
}

// uploadToOn 报告是否向指定主机上传过某路径(多机 apply 断言用)。
func uploadToOn(f *fakeTarget, serverID, path string) bool {
	for i, u := range f.uploads {
		if u == path && f.uploadServers[i] == serverID {
			return true
		}
	}
	return false
}

// newTestServiceMulti 同 newTestService,但网关配置为多台主机。
func newTestServiceMulti(t *testing.T, db *sql.DB, serverIDs ...string) (Service, *fakeTarget) {
	t.Helper()
	svc, ft := newTestService(t, db)
	if _, err := svc.UpdateSettings(context.Background(), SettingsUpdate{ServerIDs: &serverIDs}); err != nil {
		t.Fatalf("配置多网关:%v", err)
	}
	return svc, ft
}

func newTestService(t *testing.T, db *sql.DB) (Service, *fakeTarget) {
	t.Helper()
	ft := &fakeTarget{}
	svc := New(db, ft, fakeSealer{})
	// 集群渲染测试桩:任意 serverID → 固定注册地址(apply 级测试渲染实例成员需要;
	// serverHost 是实例池实际走的路径,serverAddr 是 mesh 路径的 IP 解析)。
	svc.SetServerHostResolver(func(context.Context, string) (string, error) { return "10.9.9.9", nil })
	svc.SetServerAddrResolver(func(context.Context, string) (string, error) { return "10.9.9.9", nil })
	return svc, ft
}

func TestDomainCRUDAndServiceCreate(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()

		// 网关未配置:注册域/服务为纯配置态,不产生任何 SSH 命令。
		dom, err := svc.CreateDomain(ctx, "EFG.COM")
		if err != nil {
			t.Fatalf("注册基域:%v", err)
		}
		if dom.BaseDomain != "efg.com" {
			t.Fatalf("基域应小写归一:%q", dom.BaseDomain)
		}
		if _, err := svc.CreateDomain(ctx, "efg.com"); err != ErrDomainTaken {
			t.Fatalf("重复基域应 ErrDomainTaken,得 %v", err)
		}
		if len(ft.execCalls) != 0 {
			t.Fatalf("网关未配置时不应有编排命令:%v", ft.execCalls)
		}

		rs, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "ABC", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080,
		})
		if err != nil {
			t.Fatalf("注册服务:%v", err)
		}
		if rs.Name != "abc" {
			t.Fatalf("服务名应小写归一:%q", rs.Name)
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "abc", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindContainer, Upstream: "web2", UpstreamPort: 80,
		}); err != ErrPathTaken {
			t.Fatalf("同名同 path 服务应 ErrPathTaken,得 %v", err)
		}
		// 非法输入。
		if _, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "-bad", UpstreamPort: 80}); err != ErrInvalidServiceName {
			t.Fatalf("-bad 应 ErrInvalidServiceName,得 %v", err)
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "x", Upstream: "web", UpstreamPort: 0}); err != ErrInvalidPort {
			t.Fatalf("端口 0 应 ErrInvalidPort,得 %v", err)
		}

		list, err := svc.ListServices(ctx)
		if err != nil || len(list) != 1 || list[0].BaseDomain != "efg.com" {
			t.Fatalf("列表不符:%v %v", list, err)
		}
	})
}

func TestServiceFQDNUniqueAcrossDomains(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		d1, _ := svc.CreateDomain(ctx, "efg.com")
		d2, _ := svc.CreateDomain(ctx, "x.efg.com")
		if _, err := svc.CreateService(ctx, CreateServiceInput{DomainID: d1.ID, Name: "abc", Upstream: "web", UpstreamPort: 80}); err != nil {
			t.Fatalf("首个 abc 应成功:%v", err)
		}
		// abc.x.efg.com 与 abc.efg.com 同名不同域 → FQDN 不撞,允许。
		if _, err := svc.CreateService(ctx, CreateServiceInput{DomainID: d2.ID, Name: "abc", Upstream: "web", UpstreamPort: 80}); err != nil {
			t.Fatalf("不同基域同名服务不应冲突:%v", err)
		}
	})
}

// TestServiceAliasesValidation 别名归一化与非法输入(字符集 / 与主名相同 / 重复 / 超上限)。
func TestServiceAliasesValidation(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")

		rs, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "api", Aliases: []string{" API-V2 ", "api-old"},
			UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080,
		})
		if err != nil {
			t.Fatalf("带别名注册:%v", err)
		}
		if len(rs.Aliases) != 2 || rs.Aliases[0] != "api-v2" || rs.Aliases[1] != "api-old" {
			t.Fatalf("别名应小写归一:%v", rs.Aliases)
		}
		// 回读(store 列往返)。
		list, err := svc.ListServices(ctx)
		if err != nil || len(list) != 1 {
			t.Fatalf("列表:%v %v", list, err)
		}
		fqdns := list[0].FQDNs(list[0].BaseDomain)
		if len(fqdns) != 3 || fqdns[0] != "api.efg.com" || fqdns[1] != "api-v2.efg.com" || fqdns[2] != "api-old.efg.com" {
			t.Fatalf("FQDNs 应主名在前别名随后:%v", fqdns)
		}

		mk := func(aliases []string) CreateServiceInput {
			return CreateServiceInput{DomainID: dom.ID, Name: "svc2", Aliases: aliases,
				UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080}
		}
		if _, err := svc.CreateService(ctx, mk([]string{"Bad_Domain"})); err != ErrInvalidServiceName {
			t.Fatalf("非法字符应 ErrInvalidServiceName,得 %v", err)
		}
		if _, err := svc.CreateService(ctx, mk([]string{"svc2"})); err != ErrInvalidServiceName {
			t.Fatalf("别名与主名相同应 ErrInvalidServiceName,得 %v", err)
		}
		if _, err := svc.CreateService(ctx, mk([]string{"dup", "dup"})); err != ErrInvalidServiceName {
			t.Fatalf("别名重复应 ErrInvalidServiceName,得 %v", err)
		}
		tooMany := make([]string, 11)
		for i := range tooMany {
			tooMany[i] = fmt.Sprintf("a%d", i)
		}
		if _, err := svc.CreateService(ctx, mk(tooMany)); err != ErrInvalidServiceName {
			t.Fatalf("超过 10 个别名应 ErrInvalidServiceName,得 %v", err)
		}
		// 空串项静默丢弃(前端逗号分隔输入的尾逗号)。
		if rs2, err := svc.CreateService(ctx, mk([]string{"", "ok"})); err != nil || len(rs2.Aliases) != 1 || rs2.Aliases[0] != "ok" {
			t.Fatalf("空串别名应丢弃:%v %+v", err, rs2)
		}
	})
}

// TestServiceAliasesConflict 别名与既有域名(他服务主名 / 他服务别名 / 本主名撞他别名)互斥。
func TestServiceAliasesConflict(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "api", Aliases: []string{"api-v2"},
			UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080,
		}); err != nil {
			t.Fatalf("首个服务:%v", err)
		}
		mk := func(name string, aliases []string) CreateServiceInput {
			return CreateServiceInput{DomainID: dom.ID, Name: name, Aliases: aliases,
				UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080}
		}
		// 别名撞他服务主名(任意 path 互斥:别名代表整个 server 块)。
		if _, err := svc.CreateService(ctx, mk("shop", []string{"api"})); err != ErrFQDNTaken {
			t.Fatalf("别名撞主名应 ErrFQDNTaken,得 %v", err)
		}
		// 别名撞他服务别名。
		if _, err := svc.CreateService(ctx, mk("shop", []string{"api-v2"})); err != ErrFQDNTaken {
			t.Fatalf("别名撞别名应 ErrFQDNTaken,得 %v", err)
		}
		// 本主名撞他服务别名。
		if _, err := svc.CreateService(ctx, mk("api-v2", nil)); err != ErrFQDNTaken {
			t.Fatalf("主名撞别名应 ErrFQDNTaken,得 %v", err)
		}
		// 不相干别名放行;更新自身别名(排除 self)也放行。
		rs2, err := svc.CreateService(ctx, mk("shop", []string{"mall"}))
		if err != nil {
			t.Fatalf("不冲突别名应放行:%v", err)
		}
		newAliases := []string{"store"}
		if rs3, err := svc.UpdateService(ctx, rs2.ID, UpdateServiceInput{Aliases: &newAliases}); err != nil || len(rs3.Aliases) != 1 || rs3.Aliases[0] != "store" {
			t.Fatalf("更新别名:%v %+v", err, rs3)
		}
		// 更新时撞他服务别名仍拒绝。
		bad := []string{"api-v2"}
		if _, err := svc.UpdateService(ctx, rs2.ID, UpdateServiceInput{Aliases: &bad}); err != ErrFQDNTaken {
			t.Fatalf("更新撞别名应 ErrFQDNTaken,得 %v", err)
		}
	})
}

// TestEnsureServiceRefreshesAliases ensure 幂等键不变时别名随「一键生成」刷新(改了别名再生成须生效)。
func TestEnsureServiceRefreshesAliases(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")

		a, err := svc.EnsureService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "api", Aliases: []string{"v2"},
			UpstreamKind: UpstreamKindContainer, UpstreamPort: 8080})
		if err != nil || len(a.Aliases) != 1 || a.Aliases[0] != "v2" {
			t.Fatalf("首保带别名:%v %+v", err, a)
		}
		// 再 ensure:别名换成 v3 → 复用同一行并刷新;空列表 → 清空。
		b, err := svc.EnsureService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "api", Aliases: []string{"v3"},
			UpstreamKind: UpstreamKindContainer, UpstreamPort: 8080})
		if err != nil || b.ID != a.ID || len(b.Aliases) != 1 || b.Aliases[0] != "v3" {
			t.Fatalf("重复 ensure 应刷新别名:%v %+v", err, b)
		}
		c, err := svc.EnsureService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "api",
			UpstreamKind: UpstreamKindContainer, UpstreamPort: 8080})
		if err != nil || c.ID != a.ID || len(c.Aliases) != 0 {
			t.Fatalf("空别名 ensure 应清空:%v %+v", err, c)
		}
	})
}

func TestTCPPortConflict(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")
		mk := func(name string, port int) CreateServiceInput {
			return CreateServiceInput{DomainID: dom.ID, Name: name, Protocol: ProtocolTCP,
				Upstream: "db", UpstreamPort: 3306, TCPListenPort: port}
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "a", Protocol: ProtocolTCP, Upstream: "db", UpstreamPort: 3306, TCPListenPort: 80}); err != ErrTCPPortTaken {
			t.Fatalf("监听 80 应冲突(与 HTTP 冲突),得 %v", err)
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "b", Protocol: ProtocolTCP, Upstream: "db", UpstreamPort: 3306, TCPListenPort: 443}); err != ErrTCPPortTaken {
			t.Fatalf("监听 443 应冲突,得 %v", err)
		}
		first, err := svc.CreateService(ctx, mk("db", 13306))
		if err != nil {
			t.Fatalf("首个 TCP 服务:%v", err)
		}
		_ = first
		if _, err := svc.CreateService(ctx, mk("cache", 13306)); err != ErrTCPPortTaken {
			t.Fatalf("重复监听端口应冲突,得 %v", err)
		}
	})
}

func TestUploadCertRoundtripAndApply(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		certPEM, keyPEM := selfSignedCertPEM(t, []string{"*.efg.com"})

		// 网关未配置:证书照常落库(apply 静默跳过)。
		upd, err := svc.UploadCert(ctx, dom.ID, certPEM, keyPEM)
		if err != nil {
			t.Fatalf("上传证书:%v", err)
		}
		if !upd.HasCert || upd.CertExpiresAt.IsZero() || !strings.Contains(upd.CertSubject, "efg.com") {
			t.Fatalf("证书元数据不符:%+v", upd)
		}

		// 配置网关后再传:应触发完整编排(ensure → cert 下发 → nginx -t → cp → reload)。
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("srv1")}); err != nil {
			t.Fatal(err)
		}
		ft.execCalls = nil
		if _, err := svc.UploadCert(ctx, dom.ID, certPEM, keyPEM); err != nil {
			t.Fatalf("带网关上传证书:%v", err)
		}
		for _, prefix := range [][]string{
			{"docker", "network", "inspect"},
			{"docker", "inspect", "pipewright-nginx"},
			{"docker", "exec", "pipewright-nginx", "mkdir", "-p", "/etc/pipewright/certs/efg.com"},
			{"docker", "cp", nginxStageDir + "/nginx.conf", "pipewright-nginx:" + nginxStageDir + "/nginx.conf"},
			{"docker", "exec", "pipewright-nginx", "nginx", "-t", "-c"},
			{"docker", "cp", nginxStageDir + "/nginx.conf", "pipewright-nginx:" + nginxConfPath},
			{"docker", "exec", "pipewright-nginx", "nginx", "-s", "reload"},
		} {
			if !hasCmd(ft, prefix...) {
				t.Fatalf("缺命令 %v,实际:\n%s", prefix, joinAllCmds(ft))
			}
		}
		// 私钥只经宿主私有临时目录中转后 docker cp(不落 /tmp 顶层),目录随后删除。
		if !uploadTo(ft, fakeCertTmpDir+"/privkey.pem") {
			t.Fatalf("应下发私钥文件:%v", ft.uploads)
		}
		if !hasCmd(ft, "rm", "-rf", fakeCertTmpDir) {
			t.Fatalf("下发后应删除证书私有临时目录:\n%s", joinAllCmds(ft))
		}

		// 错配的证书/私钥 → ErrInvalidCert。
		_, otherKey := selfSignedCertPEM(t, []string{"*.other.com"})
		if _, err := svc.UploadCert(ctx, dom.ID, certPEM, otherKey); err != ErrInvalidCert {
			t.Fatalf("错配应 ErrInvalidCert,得 %v", err)
		}
	})
}

func TestApplyNginxTestFailureKeepsConfig(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("srv1")}); err != nil {
			t.Fatal(err)
		}
		// nginx -t 校验失败 → ErrApply,且不应执行 cp 正式路径/reload。
		ft.resultFor = func(cmd []string) *target.ExecResult {
			if len(cmd) >= 4 && cmd[0] == "docker" && cmd[2] == "pipewright-nginx" && cmd[3] == "nginx" && cmd[4] == "-t" {
				return &target.ExecResult{ExitCode: 1, Stderr: "nginx: [emerg] bad directive"}
			}
			return nil
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "abc", Upstream: "web", UpstreamPort: 80}); err == nil {
			t.Fatal("apply 失败应回滚(创建报错)")
		}
		// 校验失败:不覆盖正式主配置、不清正式 conf.d、不 reload(先测后换)。
		if hasCmd(ft, "docker", "cp", nginxStageDir+"/nginx.conf", "pipewright-nginx:"+nginxConfPath) ||
			hasCmd(ft, "docker", "exec", "pipewright-nginx", "rm", "-rf", nginxConfDir) ||
			hasCmd(ft, "docker", "exec", "pipewright-nginx", "nginx", "-s", "reload") {
			t.Fatalf("校验失败不应动正式配置/热加载:\n%s", joinAllCmds(ft))
		}
		// 服务应已回滚删除。
		list, _ := svc.ListServices(ctx)
		if len(list) != 0 {
			t.Fatalf("编排失败的服务应回滚:%v", list)
		}
	})
}

// TestApplyCopiesConfDirAsWhole conf.d 的下发是整目录一次 docker cp(拷入中转 + 落正式目录),
// 命令数不随服务数增长;次序仍是「拷入中转 → nginx -t → 换正式 conf.d → reload」。
func TestApplyCopiesConfDirAsWhole(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		// 网关未配置时建服务是纯配置态(不发命令);建完再配网关,命令全出自最后这一次 Apply。
		names := []string{"a", "b", "c"}
		for _, name := range names {
			if _, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: name, Upstream: "web", UpstreamPort: 80}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("srv1")}); err != nil {
			t.Fatal(err)
		}
		ft.execCalls = nil
		if err := svc.Apply(ctx); err != nil {
			t.Fatalf("apply:%v", err)
		}
		// 宿主中转仍逐文件落盘(整目录拷贝的来源)。
		for _, name := range names {
			if !uploadTo(ft, nginxStageDir+"/conf.d/"+name+".efg.com.conf") {
				t.Fatalf("服务配置应先落到宿主中转目录:%s\n%v", name, ft.uploads)
			}
		}
		stageCp := []string{"docker", "cp", nginxStageDir + "/conf.d/.", "pipewright-nginx:" + nginxStageDir + "/conf.d"}
		liveCp := []string{"docker", "cp", nginxStageDir + "/conf.d/.", "pipewright-nginx:" + nginxConfDir}
		cmds := ft.cmdSnapshot()
		for _, want := range [][]string{stageCp, liveCp} {
			if n := countCmdExact(cmds, want...); n != 1 {
				t.Fatalf("整目录拷贝应恰执行 1 次,得 %d:%v\n%s", n, want, joinCmds(cmds))
			}
		}
		// docker cp 总数固定:两份主配置拷入中转 + conf.d 拷入中转 + conf.d 落正式 + 主配置落正式。
		total := 0
		for _, c := range cmds {
			if len(c) > 1 && c[0] == "docker" && c[1] == "cp" {
				total++
			}
		}
		if total != 5 {
			t.Fatalf("docker cp 应恰 5 次(与服务数无关),得 %d:\n%s", total, joinCmds(cmds))
		}
		// 先测后换的次序不变。
		iStage, iTest := nthCmdIndex(cmds, 1, stageCp...), nthCmdIndex(cmds, 1, "docker", "exec", "pipewright-nginx", "nginx", "-t")
		iLive, iReload := nthCmdIndex(cmds, 1, liveCp...), nthCmdIndex(cmds, 1, "docker", "exec", "pipewright-nginx", "nginx", "-s", "reload")
		if iStage < 0 || iTest < 0 || iLive < 0 || iReload < 0 || !(iStage < iTest && iTest < iLive && iLive < iReload) {
			t.Fatalf("应按「拷入中转 → nginx -t → 换正式 conf.d → reload」执行:%d %d %d %d\n%s", iStage, iTest, iLive, iReload, joinCmds(cmds))
		}
	})
}

// TestApplyWithoutServicesSkipsConfDirCopy 没有任何服务文件时不做 conf.d 的整目录拷贝
// (空目录无内容可拷);正式 conf.d 仍清空重建并 reload。
func TestApplyWithoutServicesSkipsConfDirCopy(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("srv1")}); err != nil {
			t.Fatal(err)
		}
		if err := svc.Apply(ctx); err != nil {
			t.Fatalf("apply:%v", err)
		}
		for _, c := range ft.execCalls {
			if len(c) == 4 && c[0] == "docker" && c[1] == "cp" && strings.HasPrefix(c[2], nginxStageDir+"/conf.d") {
				t.Fatalf("无服务文件不应拷 conf.d:%v\n%s", c, joinAllCmds(ft))
			}
		}
		for _, prefix := range [][]string{
			{"docker", "exec", "pipewright-nginx", "rm", "-rf", nginxConfDir},
			{"docker", "exec", "pipewright-nginx", "nginx", "-t"},
			{"docker", "exec", "pipewright-nginx", "nginx", "-s", "reload"},
		} {
			if !hasCmd(ft, prefix...) {
				t.Fatalf("缺命令 %v:\n%s", prefix, joinAllCmds(ft))
			}
		}
	})
}

// fakeCertTmpDir 是测试桩对 mktemp -d 的固定应答(格式须过生产侧校验);certTmpDirPrefix
// 是证书私有临时目录在宿主上的路径前缀(模板去掉随机段)。
const (
	fakeCertTmpDir   = "/tmp/pipewright-sr-cert.abc123"
	certTmpDirPrefix = "/tmp/pipewright-sr-cert."
)

// newCertVolumeFake 让 fake 如实模拟「网关容器卷里的证书文件」:sha256sum 按卷内现状应答
// (文件缺失 → 非零退出且不出该行),证书经 docker cp 落位时记下上传内容的哈希。返回卷映射
// (容器内路径 → sha256)与「哈希命令可用」开关。
func newCertVolumeFake(ft *fakeTarget) (vol map[string]string, hashOK *bool) {
	vol = map[string]string{}
	hashOK = new(bool)
	*hashOK = true
	base := gwContainerUp(nginxBootstrapVer)
	ft.resultFor = func(cmd []string) *target.ExecResult {
		switch {
		case len(cmd) >= 5 && cmd[0] == "docker" && cmd[1] == "exec" && cmd[3] == "sha256sum":
			if !*hashOK {
				return &target.ExecResult{ExitCode: 127, Stderr: "sha256sum: not found"}
			}
			var b strings.Builder
			exit := 0
			for _, p := range cmd[4:] {
				if h, ok := vol[p]; ok {
					b.WriteString(h + "  " + p + "\n")
				} else {
					exit = 1
				}
			}
			return &target.ExecResult{ExitCode: exit, Stdout: b.String()}
		case len(cmd) == 4 && cmd[0] == "docker" && cmd[1] == "cp" && strings.HasPrefix(cmd[2], certTmpDirPrefix):
			_, dest, _ := strings.Cut(cmd[3], ":")
			sum := sha256.Sum256([]byte(ft.uploadBytes[cmd[2]]))
			vol[dest] = hex.EncodeToString(sum[:])
			return &target.ExecResult{ExitCode: 0}
		}
		return base(cmd)
	}
	return vol, hashOK
}

func TestParseSha256Sum(t *testing.T) {
	a := strings.Repeat("0a", 32)
	b := strings.ToUpper(strings.Repeat("bc", 32))
	got := parseSha256Sum(a + "  /etc/pipewright/certs/efg.com/fullchain.pem\r\n" +
		b + "  /etc/pipewright/certs/efg.com/privkey.pem\n" +
		"\n" +
		"sha256sum: /etc/pipewright/certs/hij.com/fullchain.pem: No such file or directory\n" +
		" " + a + " */binary/mode\n" +
		"garbage\n")
	want := map[string]string{
		"/etc/pipewright/certs/efg.com/fullchain.pem": a,
		"/etc/pipewright/certs/efg.com/privkey.pem":   strings.ToLower(b),
	}
	if len(got) != len(want) {
		t.Fatalf("应只认出 %d 行,得 %d:%v", len(want), len(got), got)
	}
	for p, h := range want {
		if got[p] != h {
			t.Fatalf("%s 应为 %s,得 %q", p, h, got[p])
		}
	}
}

// TestDeployCertsSkipsUnchangedCerts 证书下发按内容哈希增量:容器内已是同一份证书的基域不再
// 下发(不落宿主临时文件、不 docker cp);有变的才下发,哈希读不出时退回全量下发。
func TestDeployCertsSkipsUnchangedCerts(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestServiceMulti(t, st.DB, "srv1")
		vol, hashOK := newCertVolumeFake(ft)
		ctx := context.Background()
		efg, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		hij, err := svc.CreateDomain(ctx, "hij.com")
		if err != nil {
			t.Fatal(err)
		}
		efgPEM, efgKey := selfSignedCertPEM(t, []string{"*.efg.com"})
		hijPEM, hijKey := selfSignedCertPEM(t, []string{"*.hij.com"})
		for _, c := range []struct{ id, certPEM, keyPEM string }{
			{efg.ID, efgPEM, efgKey}, {hij.ID, hijPEM, hijKey},
		} {
			if _, err := svc.UploadCert(ctx, c.id, c.certPEM, c.keyPEM); err != nil {
				t.Fatalf("上传证书:%v", err)
			}
		}
		// 某基域的下发命令数(mkdir + 证书/私钥两次 docker cp + chmod):未变为 0,有变为 4。
		certCmds := func(domain string) int {
			n := 0
			for _, c := range ft.execCalls {
				if len(c) >= 5 && c[0] == "docker" && c[3] == "sha256sum" {
					continue // 哈希探测不是下发。
				}
				if strings.Contains(strings.Join(c, " "), nginxCertsDir+"/"+domain) {
					n++
				}
			}
			return n
		}
		reset := func() {
			ft.execCalls = nil
			ft.uploads = nil
		}

		// 首轮下发后容器卷里已有两份证书。
		if len(vol) != 4 {
			t.Fatalf("容器卷应有 4 个证书文件,得 %d:%v", len(vol), vol)
		}

		// 证书未变:只剩一条哈希探测,不再下发。
		reset()
		if err := svc.Apply(ctx); err != nil {
			t.Fatalf("apply:%v", err)
		}
		if certCmds("efg.com") != 0 || certCmds("hij.com") != 0 {
			t.Fatalf("证书未变不应下发:\n%s", joinAllCmds(ft))
		}
		probes := 0
		for _, c := range ft.execCalls {
			if len(c) >= 5 && c[0] == "docker" && c[3] == "sha256sum" {
				probes++
				for _, p := range []string{
					nginxCertsDir + "/efg.com/fullchain.pem", nginxCertsDir + "/efg.com/privkey.pem",
					nginxCertsDir + "/hij.com/fullchain.pem", nginxCertsDir + "/hij.com/privkey.pem",
				} {
					if !slices.Contains(c, p) {
						t.Fatalf("哈希探测应覆盖 %s:%v", p, c)
					}
				}
			}
		}
		if probes != 1 {
			t.Fatalf("哈希探测应恰 1 条,得 %d:\n%s", probes, joinAllCmds(ft))
		}
		for _, u := range ft.uploads {
			if strings.HasPrefix(u, certTmpDirPrefix) {
				t.Fatalf("证书未变不应落宿主临时文件:%v", ft.uploads)
			}
		}
		if hasCmd(ft, "mktemp") {
			t.Fatalf("证书未变不应建私有临时目录:\n%s", joinAllCmds(ft))
		}
		if !hasCmd(ft, "docker", "exec", "pipewright-nginx", "nginx", "-s", "reload") {
			t.Fatalf("跳过证书后配置仍应下发并 reload:\n%s", joinAllCmds(ft))
		}

		// 续期 efg.com:只有它重新下发,hij.com 仍跳过。
		efg2PEM, efg2Key := selfSignedCertPEM(t, []string{"*.efg.com"})
		reset()
		if _, err := svc.UploadCert(ctx, efg.ID, efg2PEM, efg2Key); err != nil {
			t.Fatalf("续期证书:%v", err)
		}
		if certCmds("efg.com") != 4 || certCmds("hij.com") != 0 {
			t.Fatalf("续期应只下发 efg.com(4 条),得 efg=%d hij=%d:\n%s", certCmds("efg.com"), certCmds("hij.com"), joinAllCmds(ft))
		}

		// 哈希命令不可用(如镜像无 sha256sum)→ 退回全量下发。
		*hashOK = false
		reset()
		if err := svc.Apply(ctx); err != nil {
			t.Fatalf("apply:%v", err)
		}
		if certCmds("efg.com") != 4 || certCmds("hij.com") != 4 {
			t.Fatalf("哈希读不出应全量下发,得 efg=%d hij=%d:\n%s", certCmds("efg.com"), certCmds("hij.com"), joinAllCmds(ft))
		}
	})
}

// TestDeployCertsUsesPrivateTmpDir 有下发时,证书/私钥只上传到 mktemp -d 建的私有目录里,
// 目录在最后一次 docker cp 之后删除;下发半途失败同样删除。
func TestDeployCertsUsesPrivateTmpDir(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestServiceMulti(t, st.DB, "srv1")
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		certPEM, keyPEM := selfSignedCertPEM(t, []string{"*.efg.com"})
		if _, err := svc.UploadCert(ctx, dom.ID, certPEM, keyPEM); err != nil {
			t.Fatalf("上传证书:%v", err)
		}
		cmds := ft.cmdSnapshot()
		if n := countCmdExact(cmds, "mktemp", "-d", certTmpDirTmpl); n != 1 {
			t.Fatalf("私有临时目录应恰建 1 次,得 %d:\n%s", n, joinCmds(cmds))
		}
		for _, p := range []string{fakeCertTmpDir + "/fullchain.pem", fakeCertTmpDir + "/privkey.pem"} {
			if !uploadTo(ft, p) {
				t.Fatalf("证书应上传到私有临时目录:%v", ft.uploads)
			}
		}
		for _, u := range ft.uploads {
			if strings.HasSuffix(u, ".pem") && !strings.HasPrefix(u, fakeCertTmpDir+"/") {
				t.Fatalf("证书/私钥不得落在私有目录之外:%v", ft.uploads)
			}
		}
		iMk := nthCmdIndex(cmds, 1, "mktemp", "-d")
		iCp := nthCmdIndex(cmds, 1, "docker", "cp", fakeCertTmpDir+"/privkey.pem")
		iRm := nthCmdIndex(cmds, 1, "rm", "-rf", fakeCertTmpDir)
		if iMk < 0 || iCp < 0 || iRm < 0 || !(iMk < iCp && iCp < iRm) {
			t.Fatalf("应按「建私有目录 → docker cp 私钥 → 删私有目录」执行:%d %d %d\n%s", iMk, iCp, iRm, joinCmds(cmds))
		}
		if n := countCmdExact(cmds, "rm", "-rf", fakeCertTmpDir); n != 1 {
			t.Fatalf("私有临时目录应恰删 1 次,得 %d:\n%s", n, joinCmds(cmds))
		}

		// 下发半途失败(docker cp 私钥失败):报错,且同样删目录。
		ft.execCalls, ft.uploads = nil, nil
		ft.resultFor = func(cmd []string) *target.ExecResult {
			if len(cmd) == 4 && cmd[0] == "docker" && cmd[1] == "cp" && strings.HasSuffix(cmd[2], "/privkey.pem") {
				return &target.ExecResult{ExitCode: 1, Stderr: "docker cp: write failed"}
			}
			return nil
		}
		cert2PEM, key2PEM := selfSignedCertPEM(t, []string{"*.efg.com"})
		if _, err := svc.UploadCert(ctx, dom.ID, cert2PEM, key2PEM); !errors.Is(err, ErrApply) {
			t.Fatalf("下发失败应报 ErrApply,得 %v", err)
		}
		if !hasCmd(ft, "rm", "-rf", fakeCertTmpDir) {
			t.Fatalf("下发失败也应删除私有临时目录:\n%s", joinAllCmds(ft))
		}
	})
}

// TestDeployCertsRejectsBadTmpDir mktemp 回显不是预期的私有目录(空 / 别的路径 / 带多余字符)
// → 报错且不上传任何证书:绝不把私钥写到来历不明的路径。
func TestDeployCertsRejectsBadTmpDir(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestServiceMulti(t, st.DB, "srv1")
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		var out string
		ft.resultFor = func(cmd []string) *target.ExecResult {
			if len(cmd) == 3 && cmd[0] == "mktemp" {
				return &target.ExecResult{ExitCode: 0, Stdout: out}
			}
			return nil
		}
		certPEM, keyPEM := selfSignedCertPEM(t, []string{"*.efg.com"})
		for _, bad := range []string{
			"", "/etc\n", "/tmp/pipewright-sr-cert.abc123/../x\n", "/tmp/other.abc123\n",
			"/tmp/pipewright-sr-cert.abc123; rm -rf /\n", "/tmp/pipewright-sr-cert.a b\n",
		} {
			out = bad
			ft.execCalls, ft.uploads = nil, nil
			if _, uerr := svc.UploadCert(ctx, dom.ID, certPEM, keyPEM); !errors.Is(uerr, ErrApply) {
				t.Fatalf("mktemp 回显 %q 应拒绝(ErrApply),得 %v", bad, uerr)
			}
			for _, u := range ft.uploads {
				if strings.HasSuffix(u, ".pem") {
					t.Fatalf("mktemp 回显 %q 被拒后不得上传证书,却上传了 %s", bad, u)
				}
			}
		}
	})
}

// TestDeployCertsCleansLegacyTmpArtifacts 每轮 apply(证书未变也一样)都先清 /tmp 下的证书临时
// 产物(旧版明文文件 + 异常退出残留的私有目录),且清理先于本轮私有目录的创建。
func TestDeployCertsCleansLegacyTmpArtifacts(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestServiceMulti(t, st.DB, "srv1")
		newCertVolumeFake(ft) // 模拟容器卷:下一轮 apply 证书未变。
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		certPEM, keyPEM := selfSignedCertPEM(t, []string{"*.efg.com"})
		if _, err := svc.UploadCert(ctx, dom.ID, certPEM, keyPEM); err != nil {
			t.Fatalf("上传证书:%v", err)
		}
		legacyClean := []string{"find", "-H", "/tmp", "-maxdepth", "1", "-name", certTmpLegacyGlob, "-exec", "rm", "-rf", "{}", "+"}
		cmds := ft.cmdSnapshot()
		iClean, iMk := nthCmdIndex(cmds, 1, legacyClean...), nthCmdIndex(cmds, 1, "mktemp", "-d")
		if iClean < 0 || iMk < 0 || iClean > iMk {
			t.Fatalf("应先清理历史临时产物再建私有目录:清理 %d / mktemp %d\n%s", iClean, iMk, joinCmds(cmds))
		}
		// 证书未变的一轮:不建私有目录,但清理照做。
		ft.execCalls = nil
		if err := svc.Apply(ctx); err != nil {
			t.Fatalf("apply:%v", err)
		}
		cmds = ft.cmdSnapshot()
		if n := countCmdExact(cmds, legacyClean...); n != 1 {
			t.Fatalf("证书未变时也应清理历史临时产物 1 次,得 %d:\n%s", n, joinCmds(cmds))
		}
		if hasCmd(ft, "mktemp") {
			t.Fatalf("证书未变不应建私有临时目录:\n%s", joinCmds(cmds))
		}
	})
}

// ctxAwareTarget 包装 fakeTarget:ctx 已结束的命令不记账、直接返回 ctx.Err()(模拟 SSH 通道
// 随 ctx 关闭);用于验证「私钥临时目录的清理不随 apply 的 ctx 结束而跳过」。
type ctxAwareTarget struct{ *fakeTarget }

func (c *ctxAwareTarget) Exec(ctx context.Context, serverID string, cmd []string) (*target.ExecResult, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return c.fakeTarget.Exec(ctx, serverID, cmd)
}

// TestDeployCertsCleansTmpDirAfterContextCancel apply 的 ctx 在私有目录建好后结束(部署超时/
// 取消):apply 报错,但清理必须用独立的有效 ctx 执行,不能把私钥留在宿主上。
func TestDeployCertsCleansTmpDirAfterContextCancel(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ft := &fakeTarget{}
		svc := New(st.DB, &ctxAwareTarget{ft}, fakeSealer{})
		svc.SetServerHostResolver(func(context.Context, string) (string, error) { return "10.9.9.9", nil })
		svc.SetServerAddrResolver(func(context.Context, string) (string, error) { return "10.9.9.9", nil })
		serverIDs := []string{"srv1"}
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerIDs: &serverIDs}); err != nil {
			t.Fatal(err)
		}
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		ft.resultFor = func(cmd []string) *target.ExecResult {
			if len(cmd) == 3 && cmd[0] == "mktemp" {
				cancel() // 私有目录刚建好,apply 的 ctx 就结束了。
			}
			return nil
		}
		certPEM, keyPEM := selfSignedCertPEM(t, []string{"*.efg.com"})
		if _, err := svc.UploadCert(ctx, dom.ID, certPEM, keyPEM); err == nil {
			t.Fatal("ctx 结束后 apply 应报错")
		}
		if !hasCmd(ft, "rm", "-rf", fakeCertTmpDir) {
			t.Fatalf("apply 的 ctx 已结束也应删除证书私有临时目录:\n%s", joinAllCmds(ft))
		}
	})
}

// waitErr 等后台操作结束并断言成功(带超时:锁不释放时给出明确失败而不是挂死整套测试)。
func waitErr(t *testing.T, done chan error, who string) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s:%v", who, err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("%s 未结束(apply 锁没有释放?)", who)
	}
}

// TestApplySerializesConcurrentApplies 两个 apply 并发时整段串行:先到的卡在 nginx -t 期间,
// 后到的不得动网关(否则会清掉前者中转目录里的文件、把半成品当校验结果)。
func TestApplySerializesConcurrentApplies(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestServiceMulti(t, st.DB, "srv1")
		base := gwContainerUp(nginxBootstrapVer)
		entered, release := make(chan struct{}), make(chan struct{})
		var probes int32
		ft.resultFor = func(cmd []string) *target.ExecResult {
			// 只卡住第一次 nginx -t(先到的 apply);后到的 apply 不卡。
			if len(cmd) >= 5 && cmd[3] == "nginx" && cmd[4] == "-t" && atomic.AddInt32(&probes, 1) == 1 {
				close(entered)
				<-release
			}
			return base(cmd)
		}
		ctx := context.Background()
		doneA := make(chan error, 1)
		go func() { doneA <- svc.Apply(ctx) }()
		select {
		case <-entered:
		case <-time.After(15 * time.Second):
			t.Fatal("先到的 apply 未到达 nginx -t")
		}
		blocked := len(ft.cmdSnapshot())
		doneB := make(chan error, 1)
		go func() { doneB <- svc.Apply(ctx) }()
		// 给后到的 apply 机会:没被锁挡住的话它会立刻开始发命令。
		deadline := time.Now().Add(300 * time.Millisecond)
		for len(ft.cmdSnapshot()) == blocked && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		interleaved := len(ft.cmdSnapshot()) > blocked
		close(release)
		waitErr(t, doneA, "先到的 apply")
		waitErr(t, doneB, "后到的 apply")
		if interleaved {
			t.Fatalf("后到的 apply 在先到的仍持锁时动了网关:\n%s", joinAllCmds(ft))
		}
		// 两个 apply 各走完整一轮:每轮开头重建宿主中转目录、结尾清理,共 4 次。
		if n := countCmdExact(ft.cmdSnapshot(), "rm", "-rf", nginxStageDir); n != 4 {
			t.Fatalf("两个 apply 的宿主中转目录重建/清理应共 4 次,得 %d:\n%s", n, joinAllCmds(ft))
		}
	})
}

// TestApplyLockWaitRespectsContextCancel 四个持锁入口(显式 apply / 证书下发即 applyBestEffort /
// 移除网关 / 镜像升级)持锁期间,另一个下发(走 applyBestEffort —— 部署切流量、证书下发、
// 服务增删改的日常入口)必须在锁上等待:不发任何命令;等锁期间 ctx 结束 → 及时返回 ctx 错误。
func TestApplyLockWaitRespectsContextCancel(t *testing.T) {
	cases := []struct {
		name  string
		block string // 持锁方卡住的命令前缀
		hold  func(svc Service, domID, certPEM, keyPEM string) error
	}{
		{"显式 apply", "docker exec pipewright-nginx nginx -t", func(svc Service, _, _, _ string) error {
			return svc.Apply(context.Background())
		}},
		{"证书下发", "docker exec pipewright-nginx nginx -t", func(svc Service, domID, certPEM, keyPEM string) error {
			_, err := svc.UploadCert(context.Background(), domID, certPEM, keyPEM)
			return err
		}},
		{"移除网关", "docker stop pipewright-nginx", func(svc Service, _, _, _ string) error {
			return svc.RemoveGateway(context.Background())
		}},
		{"镜像升级", "docker pull", func(svc Service, _, _, _ string) error {
			_, err := svc.UpgradeGatewayImage(context.Background())
			return err
		}},
	}
	for _, tc := range cases {
		tc := tc
		storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
			svc, ft := newTestServiceMulti(t, st.DB, "srv1")
			// 基域与证书先备好(建域会触发一次 apply;卡点须在其之后才装)。
			dom, err := svc.CreateDomain(context.Background(), "efg.com")
			if err != nil {
				t.Fatal(err)
			}
			certPEM, keyPEM := selfSignedCertPEM(t, []string{"*.efg.com"})
			base := gwContainerUp(nginxBootstrapVer)
			entered, release := make(chan struct{}), make(chan struct{})
			var hits int32
			ft.resultFor = func(cmd []string) *target.ExecResult {
				joined := strings.Join(cmd, " ")
				if strings.HasPrefix(joined, tc.block) && atomic.AddInt32(&hits, 1) == 1 {
					close(entered)
					<-release
				}
				if strings.HasPrefix(joined, "docker inspect -f {{.Image}}") {
					return &target.ExecResult{ExitCode: 0, Stdout: "sha256:old1"}
				}
				return base(cmd)
			}
			done := make(chan error, 1)
			go func() { done <- tc.hold(svc, dom.ID, certPEM, keyPEM) }()
			select {
			case <-entered:
			case <-time.After(15 * time.Second):
				t.Fatalf("%s:持锁方未到达卡点 %q", tc.name, tc.block)
			}
			held := len(ft.cmdSnapshot())
			// 等待方用**有效**的 ctx 发起:锁若没被持锁方占住,它会立刻开始发命令。(不能拿已取消
			// 的 ctx 试:那样即使取到了锁,第一步读库也会因 ctx 结束返回同样的错误,分不清。)
			waitCtx, cancelWait := context.WithCancel(context.Background())
			defer cancelWait()
			waiter := make(chan error, 1)
			go func() {
				_, werr := svc.UploadCert(waitCtx, dom.ID, certPEM, keyPEM)
				waiter <- werr
			}()
			deadline := time.Now().Add(150 * time.Millisecond)
			for len(ft.cmdSnapshot()) == held && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			grew := len(ft.cmdSnapshot()) > held
			// 等锁期间 ctx 结束 → 等待方应及时返回 ctx 错误。
			cancelWait()
			var werr error
			waiterReturned := false
			select {
			case werr = <-waiter:
				waiterReturned = true
			case <-time.After(15 * time.Second):
			}
			n := len(ft.cmdSnapshot())
			close(release)
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Fatalf("%s:持锁方未结束", tc.name)
			}
			// 断言放在放行持锁方之后:任何失败路径都不留卡死的 goroutine。
			switch {
			case !waiterReturned:
				t.Fatalf("%s:等待方在 ctx 结束后没有返回(不是在等锁?)", tc.name)
			case grew:
				t.Fatalf("%s:等待方没取到锁却动了网关:\n%s", tc.name, joinAllCmds(ft))
			case !errors.Is(werr, context.Canceled):
				t.Fatalf("%s:等锁期间 ctx 结束应返回 context.Canceled,得 %v", tc.name, werr)
			case n != held:
				t.Fatalf("%s:没取到锁却发了命令(%d → %d):\n%s", tc.name, held, n, joinAllCmds(ft))
			}
		})
	}
}

// TestApplyLockReleasedOnFailure 持锁的 apply 失败后锁必须释放:紧接着的 apply 能立即执行。
func TestApplyLockReleasedOnFailure(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestServiceMulti(t, st.DB, "srv1")
		ctx := context.Background()
		base := gwContainerUp(nginxBootstrapVer)
		fail := true
		ft.resultFor = func(cmd []string) *target.ExecResult {
			if fail && len(cmd) >= 5 && cmd[4] == "-t" {
				return &target.ExecResult{ExitCode: 1, Stderr: "nginx: [emerg] bad directive"}
			}
			return base(cmd)
		}
		if err := svc.Apply(ctx); !errors.Is(err, ErrApply) {
			t.Fatalf("校验失败应报 ErrApply,得 %v", err)
		}
		fail = false
		done := make(chan error, 1)
		go func() { done <- svc.Apply(ctx) }()
		waitErr(t, done, "失败后的 apply")
	})
}

func TestSettingsDefaultsAndUpdate(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		cfg, err := svc.GetSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Image != defaultNginxImage || cfg.HTTPPort != 80 || cfg.HTTPSPort != 443 {
			t.Fatalf("默认设置不符:%+v", cfg)
		}
		port := 8080
		cfg, err = svc.UpdateSettings(ctx, SettingsUpdate{HTTPPort: &port})
		if err != nil || cfg.HTTPPort != 8080 {
			t.Fatalf("更新端口:%v %+v", err, cfg)
		}
		bad := "nginx;rm -rf /"
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{Image: &bad}); err != ErrInvalidSetting {
			t.Fatalf("注入镜像应拒绝,得 %v", err)
		}
	})
}

// --- 多机网关(设置兼容 / 逐台收敛 / 部署联动) --------------------------------

// TestSettingsServerIDsCompat 验证多机设置的读写与存量单机数据兼容:
// 旧行(server_ids 空)读出回退到 server_id 单值;写侧 server_id 恒同步第一台(降级安全)。
func TestSettingsServerIDsCompat(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()

		// 默认:未配置(空列表)。
		cfg, err := svc.GetSettings(ctx)
		if err != nil || len(cfg.ServerIDs) != 0 {
			t.Fatalf("默认应未配置:%v %v", cfg, err)
		}

		// 存量兼容:模拟旧版行(server_ids 空,server_id 有值)→ 读出回退单元素。
		if _, err := st.DB.Exec(`UPDATE service_reg_settings SET server_ids = '', server_id = 'legacy-srv'`); err != nil {
			t.Fatal(err)
		}
		cfg, err = svc.GetSettings(ctx)
		if err != nil || len(cfg.ServerIDs) != 1 || cfg.ServerIDs[0] != "legacy-srv" {
			t.Fatalf("旧行应回退 server_id:%+v %v", cfg, err)
		}

		// 新入口:多台 + 归一化(去空白/去重)。
		ids := []string{" srv1 ", "srv2", "srv1", ""}
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerIDs: &ids}); err != nil {
			t.Fatalf("多机设置:%v", err)
		}
		cfg, _ = svc.GetSettings(ctx)
		if len(cfg.ServerIDs) != 2 || cfg.ServerIDs[0] != "srv1" || cfg.ServerIDs[1] != "srv2" {
			t.Fatalf("应归一化为 [srv1 srv2]:%+v", cfg.ServerIDs)
		}

		// 写侧同步:server_id 恒为第一台,server_ids 为规范 JSON(旧二进制可降级读)。
		var legacyID, idsJSON string
		if err := st.DB.QueryRow(`SELECT server_id, server_ids FROM service_reg_settings WHERE id = 'default'`).Scan(&legacyID, &idsJSON); err != nil {
			t.Fatal(err)
		}
		if legacyID != "srv1" || idsJSON != `["srv1","srv2"]` {
			t.Fatalf("server_id 应同步第一台:%q %q", legacyID, idsJSON)
		}

		// 空列表 = 清空(转配置态);重复旧入口设置单台等价单元素列表。
		empty := []string{}
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerIDs: &empty}); err != nil {
			t.Fatalf("清空:%v", err)
		}
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("only")}); err != nil {
			t.Fatalf("旧入口单机:%v", err)
		}
		if cfg, _ = svc.GetSettings(ctx); len(cfg.ServerIDs) != 1 || cfg.ServerIDs[0] != "only" {
			t.Fatalf("旧入口应等价单元素列表:%+v", cfg.ServerIDs)
		}
	})
}

// TestApplyMultiServerContinueOnError 双机 apply:srv2 起容器失败时 srv1 仍完整收敛,
// 且逐台错误记入 settings(单台失败不阻断其余台)。
func TestApplyMultiServerContinueOnError(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestServiceMulti(t, st.DB, "srv1", "srv2")
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "abc", Upstream: "web", UpstreamPort: 80}); err != nil {
			t.Fatal(err)
		}

		// 清掉创建时首轮成功 apply 的记录,只断言注入故障后这一轮。
		ft.execCalls, ft.execServers = nil, nil
		ft.uploads, ft.uploadServers = nil, nil

		// srv2 的 docker 网络检查/创建失败(容器起不来);srv1 一切正常。
		ft.resultForServer = func(serverID string, cmd []string) *target.ExecResult {
			if serverID == "srv2" && len(cmd) >= 2 && cmd[0] == "docker" && cmd[1] == "network" {
				return &target.ExecResult{ExitCode: 1, Stderr: "cannot connect to docker"}
			}
			return nil
		}
		err = svc.Apply(ctx)
		if err == nil || !strings.Contains(err.Error(), "srv2") {
			t.Fatalf("apply 应聚合并报出 srv2 失败:%v", err)
		}

		// srv1 不受影响:完整走完配置下发链并 reload。
		for _, prefix := range [][]string{
			{"docker", "run", "-d"},
			{"docker", "exec", "pipewright-nginx", "nginx", "-t", "-c"},
			{"docker", "exec", "pipewright-nginx", "nginx", "-s", "reload"},
		} {
			if !hasCmdOn(ft, "srv1", prefix...) {
				t.Fatalf("srv1 应完成收敛,缺 %v:\n%s", prefix, joinAllCmds(ft))
			}
		}
		if !uploadToOn(ft, "srv1", nginxStageDir+"/nginx.conf") || !uploadToOn(ft, "srv1", nginxStageDir+"/conf.d/abc.efg.com.conf") {
			t.Fatalf("srv1 应下发主配置与服务文件:%v", ft.uploads)
		}
		// srv2 卡在 ensure:不应起容器/下发配置。
		if hasCmdOn(ft, "srv2", "docker", "run") || uploadToOn(ft, "srv2", nginxStageDir+"/nginx.conf") {
			t.Fatalf("srv2 失败后不应继续编排:\n%s", joinAllCmds(ft))
		}

		// 逐台错误落库:仅 srv2;聚合文案含 srv2。
		cfg, gerr := svc.GetSettings(ctx)
		if gerr != nil {
			t.Fatal(gerr)
		}
		if cfg.LastApplyErrors["srv2"] == "" {
			t.Fatalf("应记录 srv2 逐台错误:%+v", cfg.LastApplyErrors)
		}
		if _, hit := cfg.LastApplyErrors["srv1"]; hit {
			t.Fatalf("srv1 成功不应有错误记录:%+v", cfg.LastApplyErrors)
		}
		if !strings.Contains(cfg.LastApplyError, "srv2") {
			t.Fatalf("聚合文案应含 srv2:%q", cfg.LastApplyError)
		}

		// 恢复后重新收敛:错误应清空。
		ft.resultForServer = nil
		ft.execCalls, ft.execServers = nil, nil
		if err := svc.Apply(ctx); err != nil {
			t.Fatalf("恢复后 apply:%v", err)
		}
		if cfg, _ = svc.GetSettings(ctx); len(cfg.LastApplyErrors) != 0 || cfg.LastApplyError != "" {
			t.Fatalf("成功后应清错:%+v %q", cfg.LastApplyErrors, cfg.LastApplyError)
		}
	})
}

// TestResolveDeployInstancesServerScoped 集群模型:反查按实例归属服务器过滤 —— 滚动升级
// 只动本机,绝不返回其它机器的实例;serviceRef(服务 ID)精确绑定优先于容器名反查。
func TestResolveDeployInstancesServerScoped(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestServiceMulti(t, st.DB, "gw1", "gw2")
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")
		created, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "abc", Upstream: "abc-1", UpstreamPort: 8080})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.AddInstance(ctx, created.ID, "app1", "abc-1", 0, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.AddInstance(ctx, created.ID, "app2", "abc-2", 9090, 20002); err != nil {
			t.Fatal(err)
		}

		// 容器名反查:定位服务后只返回**该服务器**上的 attached 实例。
		refs, err := svc.ResolveDeployInstances(ctx, "app1", "", "abc-1")
		if err != nil || len(refs) != 1 || refs[0].Container != "abc-1" {
			t.Fatalf("app1 应只返回本机实例 abc-1:%v %v", refs, err)
		}
		// 其它机器反查同名容器:定位到同一服务后返回**该机器**的实例(滚动只动本机)。
		refs, _ = svc.ResolveDeployInstances(ctx, "app2", "", "abc-1")
		if len(refs) != 1 || refs[0].Container != "abc-2" {
			t.Fatalf("app2 应返回本机实例 abc-2:%v", refs)
		}
		// 没有任何实例的机器 → 空。
		if refs, _ := svc.ResolveDeployInstances(ctx, "app9", "", "abc-1"); len(refs) != 0 {
			t.Fatalf("无实例机器应空:%v", refs)
		}
		// serviceRef(服务 ID)精确绑定 + server 过滤。
		refs, err = svc.ResolveDeployInstances(ctx, "app2", created.ID, "")
		if err != nil || len(refs) != 1 || refs[0].Container != "abc-2" || refs[0].HostPort != 20002 {
			t.Fatalf("serviceRef 绑定应返回 app2 实例(含宿主端口):%v %v", refs, err)
		}
		if refs[0].ServiceName != "abc.efg.com" {
			t.Fatalf("ServiceName 应为 FQDN:%q", refs[0].ServiceName)
		}
		// 非容器实例(container='')同样按服务 ID 反查。
		if _, err := svc.AddInstance(ctx, created.ID, "app3", "", 8080, 8080); err != nil {
			t.Fatal(err)
		}
		refs, _ = svc.ResolveDeployInstances(ctx, "app3", created.ID, "")
		if len(refs) != 1 || refs[0].Container != "" || refs[0].HostPort != 8080 {
			t.Fatalf("非容器实例应可反查(摘挂升级):%v", refs)
		}
		// 无匹配 → 空。
		if refs, _ := svc.ResolveDeployInstances(ctx, "app1", "", "nope"); len(refs) != 0 {
			t.Fatalf("无匹配应空:%v", refs)
		}
	})
}

// TestGatewayStatusMultiServer 状态快照逐台探测。
func TestGatewayStatusMultiServer(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestServiceMulti(t, st.DB, "gw1", "gw2")
		ctx := context.Background()
		g, err := svc.GatewayStatus(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !g.Configured || len(g.Servers) != 2 {
			t.Fatalf("应逐台探测:%+v", g)
		}
		if g.Servers[0].ServerID != "gw1" || g.Servers[1].ServerID != "gw2" {
			t.Fatalf("逐台顺序应与配置一致:%+v", g.Servers)
		}
		// 旧平铺字段填第一台(兼容)。
		if g.ServerID != "gw1" {
			t.Fatalf("旧字段应填第一台:%+v", g)
		}
		for _, gw := range []string{"gw1", "gw2"} {
			if !hasCmdOn(ft, gw, "docker", "inspect", "pipewright-nginx", "--format") {
				t.Fatalf("%s 应被探测:%s", gw, joinAllCmds(ft))
			}
		}
	})
}

// TestCreateDomainCertSyncHook:新建基域后 best-effort 拉取既有覆盖证书(免手动刷新);
// 钩子失败不影响建域结果。未注入钩子时建域照常。
func TestCreateDomainCertSyncHook(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		setHook := func(h func(context.Context) error) {
			svc.(interface {
				SetCertSyncHook(func(context.Context) error)
			}).SetCertSyncHook(h)
		}

		// 未注入钩子:建域照常。
		if _, err := svc.CreateDomain(ctx, "efg.com"); err != nil {
			t.Fatalf("未注入钩子建域:%v", err)
		}

		calls := 0
		setHook(func(context.Context) error { calls++; return nil })
		if _, err := svc.CreateDomain(ctx, "other.com"); err != nil {
			t.Fatalf("创建基域:%v", err)
		}
		if calls != 1 {
			t.Fatalf("建域应触发一次证书拉取,得 %d", calls)
		}

		// 钩子失败:best-effort,不回滚不报错。
		setHook(func(context.Context) error { return errors.New("vault unavailable") })
		dom, err := svc.CreateDomain(ctx, "third.com")
		if err != nil || dom.BaseDomain != "third.com" {
			t.Fatalf("钩子失败不应影响建域:%v %+v", err, dom)
		}
	})
}

// --- 实例域 ------------------------------------------------------------------

// TestCreateServiceNoAutoInstance 集群模型:创建服务不再自动建实例 #1 —— 实例 =
// (服务器, 宿主端口) 由部署自动注册或人工添加(首个实例就位前渲染 503 维护态)。
func TestCreateServiceNoAutoInstance(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		created, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "abc", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindContainer, Upstream: "web", UpstreamPort: 8080,
		})
		if err != nil {
			t.Fatal(err)
		}
		insts, err := svc.ListInstances(ctx, created.ID)
		if err != nil || len(insts) != 0 {
			t.Fatalf("集群模型创建服务不应自动建实例:%v %v", insts, err)
		}
		// 部署托管的 http+container 服务 Upstream 可空(实例行携带容器名)。
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "auto", UpstreamPort: 8080,
		}); err != nil {
			t.Fatalf("http+container 空 Upstream 应合法(部署托管):%v", err)
		}
		// tcp / address 服务仍要求显式上游。
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "db", Protocol: ProtocolTCP,
			UpstreamKind: UpstreamKindContainer, Upstream: "mysql", UpstreamPort: 3306, TCPListenPort: 13306,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "badtcp", Protocol: ProtocolTCP, UpstreamPort: 3306, TCPListenPort: 13307,
		}); err != ErrInvalidUpstream {
			t.Fatalf("tcp 无上游应 ErrInvalidUpstream,得 %v", err)
		}
		_ = ft
	})
}

// TestEnsureService 幂等注册(部署节点「一键生成」):不存在 → 创建;存在 → 刷新上游默认;
// 同名不同协议 → 拒绝(人工决断)。
func TestEnsureService(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")

		a, err := svc.EnsureService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "ABC", UpstreamKind: UpstreamKindContainer, UpstreamPort: 8080})
		if err != nil || a.Name != "abc" {
			t.Fatalf("首保创建:%v %+v", err, a)
		}
		// 再次 ensure(端口变化)→ 复用同一服务行并刷新端口。
		b, err := svc.EnsureService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "abc", UpstreamKind: UpstreamKindContainer, UpstreamPort: 9090})
		if err != nil || b.ID != a.ID || b.UpstreamPort != 9090 {
			t.Fatalf("重复 ensure 应复用并刷新:%v %+v", err, b)
		}
		list, _ := svc.ListServices(ctx)
		if len(list) != 1 {
			t.Fatalf("应只有 1 个服务:%v", list)
		}
		// 同名不同协议 → 拒绝。
		if _, err := svc.EnsureService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "abc", Protocol: ProtocolTCP, Upstream: "x", UpstreamPort: 80, TCPListenPort: 13306}); err != ErrServiceTaken {
			t.Fatalf("协议冲突应拒绝,得 %v", err)
		}
	})
}

// TestEnsureServiceAddressKind 非容器「一键生成」形态:http+address 的 Upstream 可空
// (部署托管,空时渲染维护态);非空须为合法主机地址。tcp 仍强制显式上游。
func TestEnsureServiceAddressKind(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")

		a, err := svc.EnsureService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "app", UpstreamKind: UpstreamKindAddress, UpstreamPort: 8080})
		if err != nil {
			t.Fatalf("address+空上游应放行(部署托管):%v", err)
		}
		if b, err := svc.EnsureService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "app", UpstreamKind: UpstreamKindAddress, UpstreamPort: 9090}); err != nil || b.ID != a.ID || b.UpstreamPort != 9090 {
			t.Fatalf("重复 ensure 应复用并刷新:%v %+v", err, b)
		}
		// 非空上游须过主机地址校验。
		if _, err := svc.EnsureService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "bad", UpstreamKind: UpstreamKindAddress, Upstream: "bad host!", UpstreamPort: 80}); err != ErrInvalidUpstream {
			t.Fatalf("非法上游应 ErrInvalidUpstream,得 %v", err)
		}
		// tcp 仍强制显式上游。
		if _, err := svc.EnsureService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "db", Protocol: ProtocolTCP, UpstreamKind: UpstreamKindAddress, UpstreamPort: 3306, TCPListenPort: 13306}); err != ErrInvalidUpstream {
			t.Fatalf("tcp 空上游应 ErrInvalidUpstream,得 %v", err)
		}
	})
}

// TestEnsureServiceHTTPSUpstream address 上游显式 https:// 前缀:幂等注册接受并归一存储;
// 容器形态不接受 scheme(容器名字符集)。
func TestEnsureServiceHTTPSUpstream(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")

		a, err := svc.EnsureService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "pve",
			UpstreamKind: UpstreamKindAddress, Upstream: "https://master.test.mylinkpi.com", UpstreamPort: 443})
		if err != nil || a.Upstream != "https://master.test.mylinkpi.com" {
			t.Fatalf("https 上游应注册:%v %+v", err, a)
		}
		// 容器形态的 scheme 前缀不是合法容器名。
		if _, err := svc.EnsureService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "bad",
			UpstreamKind: UpstreamKindContainer, Upstream: "https://web", UpstreamPort: 8080}); err != ErrInvalidUpstream {
			t.Fatalf("容器上游带 scheme 应拒绝,得 %v", err)
		}
	})
}

// TestEdgeHTTPSValidation 服务级对外协议:缺省 = 基域证书状态(存量行为零变化);显式
// HTTPS 需证书(ErrEdgeHTTPSNoCert);tcp 显式 true 归 false;更新可翻转、nil 保持。
func TestEdgeHTTPSValidation(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}

		// 无证书域:缺省 false;显式 HTTPS 拒绝。
		a, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "a", Upstream: "web", UpstreamPort: 8080})
		if err != nil || a.EdgeHTTPS {
			t.Fatalf("无证书域缺省应 HTTP:%v %+v", err, a)
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "b", Upstream: "web", UpstreamPort: 8080, EdgeHTTPS: boolPtr(true)}); err != ErrEdgeHTTPSNoCert {
			t.Fatalf("无证书域显式 HTTPS 应拒绝,得 %v", err)
		}

		// 上传证书后:缺省 true(与旧版证书域强制 https 一致);显式 false 保持。
		certPEM, keyPEM := selfSignedCertPEM(t, []string{"*.efg.com"})
		if _, err := svc.UploadCert(ctx, dom.ID, certPEM, keyPEM); err != nil {
			t.Fatal(err)
		}
		// 证书域:缺省 true(与旧版证书域强制 https 一致);显式 false 保持。
		b1, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "c", Upstream: "web", UpstreamPort: 8080})
		if err != nil || !b1.EdgeHTTPS {
			t.Fatalf("证书域缺省应 HTTPS:%v %+v", err, b1)
		}
		b2, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "d", Upstream: "web", UpstreamPort: 8080, EdgeHTTPS: boolPtr(false)})
		if err != nil || b2.EdgeHTTPS {
			t.Fatalf("证书域显式 HTTP 应保持:%v %+v", err, b2)
		}
		// tcp 显式 true 归 false(无对外 https 语义,存库形态唯一)。
		b3, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "db", Protocol: ProtocolTCP, Upstream: "db", UpstreamPort: 3306, TCPListenPort: 13306, EdgeHTTPS: boolPtr(true)})
		if err != nil || b3.EdgeHTTPS {
			t.Fatalf("tcp 显式 HTTPS 应归 false:%v %+v", err, b3)
		}
		// 更新:翻转生效;nil 保持原值。
		upd, err := svc.UpdateService(ctx, b2.ID, UpdateServiceInput{EdgeHTTPS: boolPtr(true)})
		if err != nil || !upd.EdgeHTTPS {
			t.Fatalf("更新应翻转 HTTPS:%v %+v", err, upd)
		}
		upd2, err := svc.UpdateService(ctx, b2.ID, UpdateServiceInput{UpstreamPort: intPtr(9090)})
		if err != nil || !upd2.EdgeHTTPS {
			t.Fatalf("nil 应保持原值:%v %+v", err, upd2)
		}

		// 基域证书事后被删(存量行 edge_https 残留 1):其它字段编辑不应被 ErrEdgeHTTPSNoCert
		// 阻断,存量值原样保留(渲染层按 HTTP 兜底,见 nginx.go 无证书域分支)。
		if err := svc.ClearCert(ctx, dom.ID); err != nil {
			t.Fatal(err)
		}
		kept, err := svc.UpdateService(ctx, b1.ID, UpdateServiceInput{UpstreamPort: intPtr(9091)})
		if err != nil || !kept.EdgeHTTPS {
			t.Fatalf("证书被删后其它字段编辑应成功且保留存量 HTTPS:%v %+v", err, kept)
		}
		// 显式开启(存量 false → true)仍要求证书;显式关闭不需要。
		e1, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "e", Upstream: "web", UpstreamPort: 8080})
		if err != nil || e1.EdgeHTTPS {
			t.Fatalf("证书删除后新建应缺省 HTTP:%v %+v", err, e1)
		}
		if _, err := svc.UpdateService(ctx, e1.ID, UpdateServiceInput{EdgeHTTPS: boolPtr(true)}); err != ErrEdgeHTTPSNoCert {
			t.Fatalf("无证书域显式开启 HTTPS 应拒绝,得 %v", err)
		}
	})
}

// TestEnsureInstanceDetached 部署期预注册:新行 detached(不进 upstream,不触发 apply);
// 存量行只更新端口/归属,attached 原状保持。
func TestEnsureInstanceDetached(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")
		created, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "abc", UpstreamPort: 8080})
		if err != nil {
			t.Fatal(err)
		}
		execBefore := len(ft.execCalls)

		// 新行:detached 落库,不触发 apply(无编排命令)。
		i1, err := svc.EnsureInstanceDetached(ctx, created.ID, "app1", "", 8080, 8080)
		if err != nil || i1.Attached {
			t.Fatalf("预注册新行应 detached:%v %+v", err, i1)
		}
		if len(ft.execCalls) != execBefore {
			t.Fatalf("预注册不应触发 apply:%v", ft.execCalls[execBefore:])
		}
		// 挂回后再预注册:attached 原状保持(摘挂流程负责摘),端口更新。
		if err := svc.SetInstanceAttached(ctx, i1.ID, true); err != nil {
			t.Fatal(err)
		}
		i1b, err := svc.EnsureInstanceDetached(ctx, created.ID, "app1", "", 9090, 9090)
		if err != nil || !i1b.Attached || i1b.ID != i1.ID || i1b.Port != 9090 {
			t.Fatalf("存量 attached 行应保持 attached 并刷新端口:%v %+v", err, i1b)
		}
	})
}

// TestResolveInstanceAddrsSkippedCountsAttachedOnly skipped 只统计 attached 实例:
// detached 本就不参与渲染;attached 但遗留行/地址解析失败/容器实例未发布宿主端口才计入。
func TestResolveInstanceAddrsSkippedCountsAttachedOnly(t *testing.T) {
	s := &service{serverAddr: func(_ context.Context, id string) (string, error) {
		if id == "bad" {
			return "", errors.New("unreachable")
		}
		return "10.0.0.1", nil
	}}
	instances := []Instance{
		{ID: "i1", ServerID: "ok", Attached: false},                                     // detached:不计
		{ID: "i2", ServerID: "", Attached: false},                                       // detached 遗留:不计
		{ID: "i3", ServerID: "", Attached: true},                                        // 遗留行:计
		{ID: "i4", ServerID: "bad", Attached: true},                                     // 地址解析失败:计
		{ID: "i5", ServerID: "ok", Container: "app-1", Attached: true},                  // 容器无宿主端口:计
		{ID: "i6", ServerID: "ok", Container: "app-2", HostPort: 20001, Attached: true}, // 正常容器实例:不计
		{ID: "i7", ServerID: "ok", Attached: true},                                      // 非容器实例(HostPort=0=继承 Port):不计
	}
	addrs, skipped := s.resolveInstanceAddrs(context.Background(), instances)
	if skipped != 3 {
		t.Fatalf("skipped 应 3(i3/i4/i5),得 %d", skipped)
	}
	if addrs["ok"] != "10.0.0.1" {
		t.Fatalf("ok 应解析:%v", addrs)
	}
}

// TestResolveInstanceAddrsPrefersRawHost 实例池地址用注册原始地址:域名原样返回(serverHost
// 优先),不由控制端代解析成 IP —— 动态 IP 机器的 upstream 成员写域名,由网关容器 DNS 在
// reload 时解析。仅注入 serverAddr(旧装配)时回落 IP 解析。
func TestResolveInstanceAddrsPrefersRawHost(t *testing.T) {
	s := &service{
		serverHost: func(_ context.Context, id string) (string, error) {
			if id == "bad" {
				return "", errors.New("unreachable")
			}
			return "machine1.example.com", nil // 注册原始地址(域名)
		},
		serverAddr: func(_ context.Context, _ string) (string, error) { return "10.0.0.1", nil },
	}
	instances := []Instance{
		{ID: "i1", ServerID: "ok", Container: "web", HostPort: 20001, Attached: true},
		{ID: "i2", ServerID: "bad", Container: "web", HostPort: 20001, Attached: true},
	}
	addrs, skipped := s.resolveInstanceAddrs(context.Background(), instances)
	if skipped != 1 {
		t.Fatalf("skipped 应 1(i2),得 %d", skipped)
	}
	if addrs["ok"] != "machine1.example.com" {
		t.Fatalf("实例池应写注册域名而非代解析 IP:%v", addrs)
	}
}

// TestEnsureInstanceAndPrune 部署期 upsert + 认领遗留行 + 同步清理。
func TestEnsureInstanceAndPrune(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")
		created, err := svc.CreateService(ctx, CreateServiceInput{DomainID: dom.ID, Name: "abc", UpstreamPort: 8080})
		if err != nil {
			t.Fatal(err)
		}

		// 首保插入(attached,host_port 待轮转 Swap 补)。
		i1, err := svc.EnsureInstance(ctx, created.ID, "app1", "abc-c", 8080, 0)
		if err != nil || !i1.Attached {
			t.Fatalf("ensure 插入:%v %+v", err, i1)
		}
		// 重复 ensure:行复用,hostPort<=0 时不覆盖既有 host_port(轮转 Swap 负责更新)。
		i1b, err := svc.EnsureInstance(ctx, created.ID, "app1", "abc-c", 8080, 0)
		if err != nil || i1b.ID != i1.ID {
			t.Fatalf("重复 ensure 应复用行:%v %+v", err, i1b)
		}
		// hostPort>0 时更新(硬切回退路径落实际端口)。
		if _, err := svc.EnsureInstance(ctx, created.ID, "app1", "abc-c", 8080, 20005); err != nil {
			t.Fatalf("ensure 更新端口:%v", err)
		}
		all, _ := svc.ListInstances(ctx, created.ID)
		if len(all) != 1 || all[0].HostPort != 20005 {
			t.Fatalf("应仍 1 行且端口已更新:%+v", all)
		}

		// 认领遗留行(server_id='' 的 0068 前数据):按(服务, 容器名)命中并补齐归属。
		if _, err := st.DB.ExecContext(ctx,
			`INSERT INTO service_reg_instances (id, service_id, server_id, container, port, host_port, attached, created_at, updated_at)
			 VALUES ('legacy-1', ?, '', 'abc-old', 8080, 0, 1, ?, ?)`,
			created.ID, time.Now().UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		claimed, err := svc.EnsureInstance(ctx, created.ID, "app2", "abc-old", 8080, 0)
		if err != nil || claimed.ID != "legacy-1" || claimed.ServerID != "app2" {
			t.Fatalf("应认领遗留行:%v %+v", err, claimed)
		}

		// 同步清理:保留 app1,清掉 app2 的实例(含遗留认领行)。
		n, err := svc.PruneInstancesNotIn(ctx, created.ID, []string{"app1"})
		if err != nil || n != 1 {
			t.Fatalf("清理数应 1:%d %v", n, err)
		}
		all, _ = svc.ListInstances(ctx, created.ID)
		if len(all) != 1 || all[0].ServerID != "app1" {
			t.Fatalf("清理后应只剩 app1:%+v", all)
		}
		// 清空(服务器全部移出)→ 全删。
		if n, err := svc.PruneInstancesNotIn(ctx, created.ID, nil); err != nil || n != 1 {
			t.Fatalf("清空应删 1:%d %v", n, err)
		}
	})
}

func TestInstanceLifecycleAndSwap(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("srv1")}); err != nil {
			t.Fatal(err)
		}
		created, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "abc", Upstream: "abc-1", UpstreamPort: 8080,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.AddInstance(ctx, created.ID, "srv1", "abc-1", 0, 0); err != nil {
			t.Fatal(err)
		}

		// 加第二个实例(另一台机器;同容器名不同服务器不冲突)。
		inst2, err := svc.AddInstance(ctx, created.ID, "srv2", "abc-2", 0, 0)
		if err != nil || !inst2.Attached {
			t.Fatalf("加实例:%v %+v", err, inst2)
		}
		if _, err := svc.AddInstance(ctx, created.ID, "srv2", "abc-2", 0, 0); err != ErrInstanceTaken {
			t.Fatalf("同服务器重名实例应 ErrInstanceTaken,得 %v", err)
		}
		if _, err := svc.AddInstance(ctx, created.ID, "", "abc-3", 0, 0); err != ErrInvalidInstance {
			t.Fatalf("缺服务器应 ErrInvalidInstance,得 %v", err)
		}
		if _, err := svc.AddInstance(ctx, created.ID, "srv1", "-bad", 0, 0); err != ErrInvalidInstance {
			t.Fatalf("非法容器名应 ErrInvalidInstance,得 %v", err)
		}
		all, _ := svc.ListInstances(ctx, created.ID)
		if len(all) != 2 {
			t.Fatalf("应 2 实例:%v", all)
		}

		// Swap:一次 reload 完成成员替换 + host_port 同步(数 reload 次数)。
		ft.execCalls = nil
		if err := svc.SwapInstance(ctx, created.ID, "srv1", "abc-1", "abc-1-r1a2b3", 20001); err != nil {
			t.Fatalf("swap:%v", err)
		}
		reloadCount := 0
		for _, c := range ft.execCalls {
			if strings.Join(c, " ") == "docker exec pipewright-nginx nginx -s reload" {
				reloadCount++
			}
		}
		if reloadCount != 1 {
			t.Fatalf("Swap 应恰好一次 reload,得 %d:\n%s", reloadCount, joinAllCmds(ft))
		}
		after, _ := svc.ListInstances(ctx, created.ID)
		found := false
		for _, i := range after {
			if i.Container == "abc-1-r1a2b3" {
				found = true
				if i.HostPort != 20001 || i.ServerID != "srv1" {
					t.Fatalf("swap 后应同步宿主端口与归属:%+v", i)
				}
			}
		}
		if !found {
			t.Fatalf("swap 后实例行应指向新容器:%v", after)
		}

		// 摘挂:摘除后实例仍在配置,attached=false。
		if err := svc.SetInstanceAttached(ctx, inst2.ID, false); err != nil {
			t.Fatal(err)
		}
		after, _ = svc.ListInstances(ctx, created.ID)
		for _, i := range after {
			if i.ID == inst2.ID && i.Attached {
				t.Fatalf("实例应已摘除:%+v", i)
			}
		}
		// 删除实例。
		if err := svc.RemoveInstance(ctx, inst2.ID); err != nil {
			t.Fatal(err)
		}
		after, _ = svc.ListInstances(ctx, created.ID)
		if len(after) != 1 {
			t.Fatalf("删后应剩 1 实例:%v", after)
		}
		// 删服务级联清实例。
		if err := svc.DeleteService(ctx, created.ID); err != nil {
			t.Fatal(err)
		}
		if after, _ = svc.ListInstances(ctx, created.ID); len(after) != 0 {
			t.Fatalf("删服务应级联清实例:%v", after)
		}
	})
}

// TestListServicesInstanceCount 列表接口带回实例总数(前端「N 实例」徽标直显,
// 免逐服务加载实例;detached 实例也计入,与 ListInstances 口径一致)。
func TestListServicesInstanceCount(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerID: strPtr("srv1")}); err != nil {
			t.Fatal(err)
		}
		created, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "abc", Upstream: "abc-1", UpstreamPort: 8080,
		})
		if err != nil {
			t.Fatal(err)
		}
		countOf := func() int {
			list, err := svc.ListServices(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range list {
				if s.ID == created.ID {
					return s.InstanceCount
				}
			}
			t.Fatalf("服务应仍在列表:%v", list)
			return -1
		}
		if c := countOf(); c != 0 {
			t.Fatalf("无实例应计 0,得 %d", c)
		}
		inst1, err := svc.AddInstance(ctx, created.ID, "srv1", "abc-1", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		inst2, err := svc.AddInstance(ctx, created.ID, "srv2", "abc-2", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if c := countOf(); c != 2 {
			t.Fatalf("2 实例应计 2,得 %d", c)
		}
		// detached 实例仍在配置中(仅不进 upstream),计数不变。
		if err := svc.SetInstanceAttached(ctx, inst2.ID, false); err != nil {
			t.Fatal(err)
		}
		if c := countOf(); c != 2 {
			t.Fatalf("摘除后仍应计 2(含 detached),得 %d", c)
		}
		if err := svc.RemoveInstance(ctx, inst1.ID); err != nil {
			t.Fatal(err)
		}
		if c := countOf(); c != 1 {
			t.Fatalf("删 1 实例后应计 1,得 %d", c)
		}
	})
}

func TestResolveDeployInstances(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")
		created, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "abc", Upstream: "abc-1", UpstreamPort: 8080,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.AddInstance(ctx, created.ID, "gw", "abc-1", 0, 0); err != nil {
			t.Fatal(err)
		}
		inst2, _ := svc.AddInstance(ctx, created.ID, "gw", "abc-2", 9090, 0)

		// 实例容器名精确匹配:返回该服务器上全部 attached 实例(生效端口)。
		refs, err := svc.ResolveDeployInstances(ctx, "gw", "", "abc-1")
		if err != nil || len(refs) != 2 {
			t.Fatalf("应返回 gw 上 2 实例:%v %v", refs, err)
		}
		port2 := 0
		for _, r := range refs {
			if r.Container == "abc-2" {
				port2 = r.Port
			}
		}
		if port2 != 9090 {
			t.Fatalf("实例覆盖端口未生效:%d", port2)
		}
		if refs[0].ServiceName != "abc.efg.com" {
			t.Fatalf("ServiceName 应为 FQDN:%q", refs[0].ServiceName)
		}
		// 其它服务器 → 空(绝不返回别机实例)。
		if refs, _ := svc.ResolveDeployInstances(ctx, "other", "", "abc-1"); len(refs) != 0 {
			t.Fatalf("其它服务器应空:%v", refs)
		}

		// 服务名匹配(惯例 abc → abc-1/abc-2)。
		refs, _ = svc.ResolveDeployInstances(ctx, "gw", "", "abc")
		if len(refs) != 2 {
			t.Fatalf("服务名匹配应返回全部实例:%v", refs)
		}

		// 摘除的实例不参与轮转。
		if err := svc.SetInstanceAttached(ctx, inst2.ID, false); err != nil {
			t.Fatal(err)
		}
		refs, _ = svc.ResolveDeployInstances(ctx, "gw", "", "abc")
		if len(refs) != 1 || refs[0].Container != "abc-1" {
			t.Fatalf("摘除实例不应参与轮转:%v", refs)
		}

		// 无匹配 → 空。
		refs, _ = svc.ResolveDeployInstances(ctx, "gw", "", "nope")
		if len(refs) != 0 {
			t.Fatalf("无匹配应空:%v", refs)
		}
	})
}

// TestApplyClusterRender 集群渲染:apply 不再探活/剔除本机容器,各网关推同一份全量配置,
// upstream 成员 = 服务器地址:宿主端口;遗留行(server_id=”)跳过并写入提示注释。
func TestApplyClusterRender(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, ft := newTestServiceMulti(t, st.DB, "gw1", "gw2")
		ctx := context.Background()
		dom, _ := svc.CreateDomain(ctx, "efg.com")
		created, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "abc", Upstream: "abc-1", UpstreamPort: 8080,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.AddInstance(ctx, created.ID, "app1", "abc-1", 0, 20001); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.AddInstance(ctx, created.ID, "app2", "abc-2", 0, 20002); err != nil {
			t.Fatal(err)
		}
		// 遗留行(server_id=''):渲染跳过。
		if _, err := st.DB.ExecContext(ctx,
			`INSERT INTO service_reg_instances (id, service_id, server_id, container, port, host_port, attached, created_at, updated_at)
			 VALUES ('legacy', ?, '', 'abc-old', 8080, 0, 1, ?, ?)`,
			created.ID, time.Now().UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		// 重置计数后单看本轮 apply(此前每次变更都已 best-effort 收敛过)。
		ft.execCalls, ft.uploads, ft.uploadServers, ft.uploadBytes = nil, nil, nil, nil
		if err := svc.Apply(ctx); err != nil {
			t.Fatalf("apply:%v", err)
		}
		main, svcConf := ft.uploadBytes[nginxStageDir+"/nginx.conf"], ft.uploadBytes[nginxStageDir+"/conf.d/abc.efg.com.conf"]
		if main == "" || svcConf == "" {
			t.Fatalf("应下发主配置与每服务文件:\n%v", ft.uploadBytes)
		}
		// 主配置显式 include 服务文件;跳过实例计数在主配置头注释。
		if !strings.Contains(main, "include "+nginxConfDir+"/abc.efg.com.conf;") {
			t.Fatalf("主配置应 include 每服务文件:\n%s", main)
		}
		if !strings.Contains(main, "有 1 个实例因遗留数据") {
			t.Fatalf("遗留行应计数提示:\n%s", main)
		}
		// 集群成员:两台网关收到同一份配置,远端实例同样渲染(成员在服务文件里)。
		for _, want := range []string{
			"server 10.9.9.9:20001 max_fails=2 fail_timeout=10s;",
			"server 10.9.9.9:20002 max_fails=2 fail_timeout=10s;",
		} {
			if !strings.Contains(svcConf, want) {
				t.Fatalf("集群成员缺失(%q):\n%s", want, svcConf)
			}
		}
		if strings.Contains(svcConf, "abc-old") {
			t.Fatalf("遗留行不应渲染:\n%s", svcConf)
		}
		// 不再对实例容器做本机探活/接网(docker inspect <实例容器> / network connect 均不应出现)。
		for _, c := range ft.execCalls {
			joined := strings.Join(c, " ")
			if strings.Contains(joined, "docker network connect") {
				t.Fatalf("http 实例不再接共享网络:\n%s", joinAllCmds(ft))
			}
			if strings.HasPrefix(joined, "docker inspect") && strings.Contains(joined, "abc-") {
				t.Fatalf("不再逐实例探活:\n%s", joinAllCmds(ft))
			}
		}
		// 先测后换:沙箱主配置 nginx.test.conf 先经 nginx -t 校验,再替换正式 conf.d。
		if !hasCmd(ft, "docker exec pipewright-nginx nginx -t -c "+nginxStageDir+"/nginx.test.conf") {
			t.Fatalf("应先在沙箱校验配置:\n%s", joinAllCmds(ft))
		}
		if !hasCmd(ft, "docker exec pipewright-nginx rm -rf "+nginxConfDir) {
			t.Fatalf("正式 conf.d 应全量替换(先清后写):\n%s", joinAllCmds(ft))
		}
		// 两台网关各收到一次主配置 + 服务文件下发。
		pushes := 0
		for i, u := range ft.uploads {
			if strings.HasPrefix(u, nginxStageDir+"/") && ft.uploadServers[i] != "" {
				pushes++
			}
		}
		if pushes != 2*(2+1) { // 每台:live 主配置 + test 主配置 + 1 个服务文件
			t.Fatalf("两台网关应各推全套配置,得 %d:\n%s", pushes, joinAllCmds(ft))
		}
	})
}

// --- path / 静态托管(0081) ------------------------------------------------

// TestRenderNginxConfPathMergeAndStatic 验证前后端分离场景的渲染:同一 FQDN 下
// 静态根路径 + 反代 /api(剥离前缀)合并进同一个 server 块,upstream 名带 path 段。
func TestRenderNginxConfPathMergeAndStatic(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	web := RegisteredService{ID: "s-web", Name: "app", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindStatic, Enabled: true}
	api := RegisteredService{ID: "s-api", Name: "app", Path: "/api", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindContainer, Upstream: "app-1", UpstreamPort: 8080,
		StripPathPrefix: true, Enabled: true}
	inst := Instance{ID: "i1", ServiceID: "s-api", ServerID: "sv1", Container: "app-1", Port: 8080, HostPort: 20001, Attached: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{web, api}, []Instance{inst}, map[string]string{"sv1": "10.0.0.5"}, 0, nil, nil).Text()

	for _, want := range []string{
		// 同 FQDN 合并:server_name 只出现一次;两个 location 共存。
		"server_name app.efg.com;",
		// 静态托管:alias 指向服务 ID 发布目录,SPA 回退根 index.html。
		"location / {",
		"alias /etc/pipewright/static/s-web/current/;",
		"try_files $uri /index.html;",
		// 反代 /api:upstream 名带 path 段;剥离前缀 = proxy_pass 尾斜杠。
		"location /api {",
		"upstream pw_app_api {",
		"proxy_pass http://pw_app_api/;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("缺片段 %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "server_name app.efg.com;"); n != 1 {
		t.Fatalf("同 FQDN 应合并为单个 server 块,得 %d 处:\n%s", n, out)
	}
	// 静态服务不应产生 upstream / 实例语义。
	if strings.Contains(out, "pw_app {") {
		t.Fatalf("静态服务不应有根名 upstream:\n%s", out)
	}
}

// TestRenderNginxConfPathKeepPrefix 验证默认保留前缀:proxy_pass 无尾斜杠,完整路径透传;
// 静态子路径站点的 alias 与回退带子路径。
func TestRenderNginxConfPathKeepPrefix(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com", HasCert: false}
	admin := RegisteredService{ID: "s-adm", Name: "app", Path: "/admin", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindStatic, Enabled: true}
	api := RegisteredService{ID: "s-api", Name: "app", Path: "/api", DomainID: "d1", Protocol: ProtocolHTTP,
		UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.9", UpstreamPort: 9000, Enabled: true}
	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{admin, api}, nil, nil, 0, nil, nil).Text()

	for _, want := range []string{
		"location /admin {",
		"alias /etc/pipewright/static/s-adm/current/;",
		"try_files $uri /admin/index.html;",
		// address 单上游变量名带 path 段;保留前缀 = 无尾斜杠、无 rewrite。
		"set $up_app_api 10.0.0.9:9000;",
		"proxy_pass http://$up_app_api;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("缺片段 %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "rewrite ^") {
		t.Fatalf("默认保留前缀不应输出 rewrite:\n%s", out)
	}
}

// TestServicePathConflictAndCoexist 验证同 FQDN 多 path 共存与相同 path 冲突(ErrPathTaken)。
func TestServicePathConflictAndCoexist(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		// 前端:静态根路径;后端:反代 /api(剥离前缀)—— 共存合法。
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "app", UpstreamKind: UpstreamKindStatic,
		}); err != nil {
			t.Fatalf("静态根路径服务:%v", err)
		}
		api, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "app", Path: "/api", UpstreamKind: UpstreamKindAddress,
			Upstream: "10.0.0.9", UpstreamPort: 9000, StripPathPrefix: true,
		})
		if err != nil {
			t.Fatalf("同 FQDN /api 服务应共存:%v", err)
		}
		if api.Path != "/api" || !api.StripPathPrefix {
			t.Fatalf("path/strip 应原样落库:%+v", api)
		}
		// 相同 path(含同为根路径)→ ErrPathTaken;前缀嵌套(/ 与 /api)合法。
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "app", UpstreamKind: UpstreamKindStatic,
		}); err != ErrPathTaken {
			t.Fatalf("根路径重复应 ErrPathTaken,得 %v", err)
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "app", Path: "api", UpstreamKind: UpstreamKindAddress,
			Upstream: "10.0.0.9", UpstreamPort: 9000,
		}); err != ErrPathTaken {
			t.Fatalf("同 path(自动归一 /api)应 ErrPathTaken,得 %v", err)
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "app", Path: "/api/v2", UpstreamKind: UpstreamKindAddress,
			Upstream: "10.0.0.9", UpstreamPort: 9001,
		}); err != nil {
			t.Fatalf("前缀嵌套(/api 与 /api/v2)应合法:%v", err)
		}
	})
}

// TestServicePathAndStaticValidation 验证 path/静态形态的入参校验与归一。
func TestServicePathAndStaticValidation(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"/a b", "/a//b", "/../x", "/.", strings.Repeat("/a", 100)} {
			if _, err := svc.CreateService(ctx, CreateServiceInput{
				DomainID: dom.ID, Name: "x", Path: bad, UpstreamKind: UpstreamKindAddress,
				Upstream: "10.0.0.9", UpstreamPort: 9000,
			}); err != ErrInvalidPath {
				t.Fatalf("path %q 应 ErrInvalidPath,得 %v", bad, err)
			}
		}
		// tcp 服务不允许 path。
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "db", Path: "/x", Protocol: ProtocolTCP,
			Upstream: "10.0.0.9", UpstreamPort: 3306, TCPListenPort: 13306,
		}); err != ErrInvalidPath {
			t.Fatalf("tcp + path 应 ErrInvalidPath,得 %v", err)
		}
		// 静态形态:上游/端口/前缀统一归零;协议仅 http。
		got, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "app", Path: "/docs", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindStatic, Upstream: "should-drop", UpstreamPort: 8080,
			TCPListenPort: 13306, StripPathPrefix: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got.Upstream != "" || got.UpstreamPort != 0 || got.TCPListenPort != 0 || got.StripPathPrefix {
			t.Fatalf("静态形态应归零上游/端口/前缀:%+v", got)
		}
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "bad", Protocol: ProtocolTCP, UpstreamKind: UpstreamKindStatic,
			Upstream: "10.0.0.9", UpstreamPort: 3306, TCPListenPort: 13307,
		}); err != ErrInvalidProtocol {
			t.Fatalf("tcp + static 应 ErrInvalidProtocol,得 %v", err)
		}
		// 静态服务禁止实例。
		if _, err := svc.AddInstance(ctx, got.ID, "sv1", "", 80, 80); err != ErrStaticService {
			t.Fatalf("静态服务加实例应 ErrStaticService,得 %v", err)
		}
	})
}

// TestEnsureServicePathKey 验证 ensure 幂等键 = (基域, 服务名, path):不同 path 建独立服务,
// 同键刷新而非新建。
func TestEnsureServicePathKey(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		a, err := svc.EnsureService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "app", UpstreamKind: UpstreamKindStatic,
		})
		if err != nil {
			t.Fatal(err)
		}
		b, err := svc.EnsureService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "app", Path: "/api", UpstreamKind: UpstreamKindAddress,
			Upstream: "10.0.0.9", UpstreamPort: 9000,
		})
		if err != nil {
			t.Fatal(err)
		}
		if a.ID == b.ID {
			t.Fatalf("不同 path 应是两个服务:%s", a.ID)
		}
		// 同键再 ensure:刷新(同 ID),且静态形态刷新后仍归零端口。
		c, err := svc.EnsureService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "app", UpstreamKind: UpstreamKindStatic, UpstreamPort: 9999,
		})
		if err != nil {
			t.Fatal(err)
		}
		if c.ID != a.ID {
			t.Fatalf("同键 ensure 应复用服务:%s ≠ %s", c.ID, a.ID)
		}
		if c.UpstreamPort != 0 {
			t.Fatalf("静态服务刷新后端口应归零:%d", c.UpstreamPort)
		}
		list, err := svc.ListServices(ctx)
		if err != nil || len(list) != 2 {
			t.Fatalf("应恰有 2 个服务:%v %v", list, err)
		}
	})
}

// TestResolveStaticDeploy 验证静态发布目标解析:网关主机列表 + 发布目录;非静态服务拒绝。
func TestResolveStaticDeploy(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "efg.com")
		if err != nil {
			t.Fatal(err)
		}
		web, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "app", UpstreamKind: UpstreamKindStatic,
		})
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "api", UpstreamKind: UpstreamKindAddress,
			Upstream: "10.0.0.9", UpstreamPort: 9000,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ResolveStaticDeploy(ctx, proxy.ID); err != ErrStaticService {
			t.Fatalf("非静态服务应 ErrStaticService,得 %v", err)
		}
		if _, err := svc.ResolveStaticDeploy(ctx, web.ID); err != ErrNoGateway {
			t.Fatalf("未配网关应 ErrNoGateway,得 %v", err)
		}
		if _, err := svc.UpdateSettings(ctx, SettingsUpdate{ServerIDs: &[]string{"srv1", "srv2"}}); err != nil {
			t.Fatal(err)
		}
		spec, err := svc.ResolveStaticDeploy(ctx, web.ID)
		if err != nil {
			t.Fatal(err)
		}
		if spec.FQDN != "app.efg.com" || spec.ServiceID != web.ID {
			t.Fatalf("解析不符:%+v", spec)
		}
		if len(spec.ServerIDs) != 2 || spec.ServerIDs[0] != "srv1" {
			t.Fatalf("网关主机不符:%v", spec.ServerIDs)
		}
		if want := defaultStaticRoot + "/" + web.ID; spec.BaseDir != want {
			t.Fatalf("发布目录应 %s,得 %s", want, spec.BaseDir)
		}
	})
}

// --- 测试工具 --------------------------------------------------------------

func strPtr(s string) *string { return &s }

func boolPtr(b bool) *bool { return &b }

func intPtr(i int) *int { return &i }

func uploadTo(ft *fakeTarget, path string) bool {
	for _, u := range ft.uploads {
		if u == path {
			return true
		}
	}
	return false
}

func joinAllCmds(ft *fakeTarget) string {
	return joinCmds(ft.cmdSnapshot())
}

// --- 上游完整 URL(端口/基础路径内联) ----------------------------------------

func TestParseUpstreamAddress(t *testing.T) {
	cases := []struct {
		name     string
		protocol string
		in       string
		wantNorm string
		wantPort int
		wantPath string
		wantOK   bool
	}{
		{"完整 URL", ProtocolHTTP, "http://10.101.16.33:3100/test/", "http://10.101.16.33", 3100, "/test", true},
		{"https 前缀+路径", ProtocolHTTP, "https://api.example.com/v1", "https://api.example.com", 0, "/v1", true},
		{"裸主机+端口", ProtocolHTTP, "10.0.0.5:8080", "10.0.0.5", 8080, "", true},
		{"host.docker.internal", ProtocolHTTP, "host.docker.internal:3100/test", "host.docker.internal", 3100, "/test", true},
		{"裸 IP", ProtocolHTTP, "10.0.0.5", "10.0.0.5", 0, "", true},
		{"根路径归空", ProtocolHTTP, "http://10.0.0.5/", "http://10.0.0.5", 0, "", true},
		{"裸 IPv6", ProtocolHTTP, "::1", "::1", 0, "", true},
		{"方括号 IPv6+端口", ProtocolHTTP, "[::1]:3100", "::1", 3100, "", true},
		{"端口 0", ProtocolHTTP, "http://10.0.0.5:0", "", 0, "", false},
		{"端口越界", ProtocolHTTP, "http://10.0.0.5:70000", "", 0, "", false},
		{"端口非数字", ProtocolHTTP, "10.0.0.5:abc", "", 0, "", false},
		{"非 http(s) scheme", ProtocolHTTP, "ftp://10.0.0.5", "", 0, "", false},
		{"tcp 不接受 scheme", ProtocolTCP, "http://10.0.0.5", "", 0, "", false},
		{"查询串非法", ProtocolHTTP, "10.0.0.5/test?x=1", "", 0, "", false},
		{"双斜杠路径", ProtocolHTTP, "http://10.0.0.5//test", "", 0, "", false},
		{"缺主机", ProtocolHTTP, "http://", "", 0, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			norm, port, path, ok := parseUpstreamAddress(c.protocol, c.in)
			if ok != c.wantOK || norm != c.wantNorm || port != c.wantPort || path != c.wantPath {
				t.Fatalf("parse(%q) = (%q, %d, %q, %v), want (%q, %d, %q, %v)",
					c.in, norm, port, path, ok, c.wantNorm, c.wantPort, c.wantPath, c.wantOK)
			}
		})
	}
}

// TestCreateServiceAcceptsFullUpstreamURL 完整上游 URL 粘贴即用:地址内联端口/路径拆到独立
// 字段(地址端口优先),落库往返一致;tcp 服务不接受基础路径。
func TestCreateServiceAcceptsFullUpstreamURL(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "zj.xufan.site")
		if err != nil {
			t.Fatalf("注册基域:%v", err)
		}
		rs, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "di-pro", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindAddress, Upstream: "http://10.101.16.33:3100/test/",
			UpstreamPort: 8080, // 地址内显式端口应优先
		})
		if err != nil {
			t.Fatalf("完整上游 URL 应被接受:%v", err)
		}
		if rs.Upstream != "http://10.101.16.33" || rs.UpstreamPort != 3100 || rs.UpstreamPath != "/test" {
			t.Fatalf("归一化不符:%q %d %q", rs.Upstream, rs.UpstreamPort, rs.UpstreamPath)
		}
		list, err := svc.ListServices(ctx)
		if err != nil || len(list) != 1 {
			t.Fatalf("列表:%v %v", list, err)
		}
		if got := list[0]; got.Upstream != "http://10.101.16.33" || got.UpstreamPort != 3100 || got.UpstreamPath != "/test" {
			t.Fatalf("落库往返不符:%q %d %q", got.Upstream, got.UpstreamPort, got.UpstreamPath)
		}
		// 仅改基础路径字段:上游/端口保持不变。
		p := "/v2"
		upd, err := svc.UpdateService(ctx, rs.ID, UpdateServiceInput{UpstreamPath: &p})
		if err != nil {
			t.Fatalf("更新基础路径:%v", err)
		}
		if upd.UpstreamPath != "/v2" || upd.Upstream != "http://10.101.16.33" || upd.UpstreamPort != 3100 {
			t.Fatalf("更新后不符:%q %q %d", upd.UpstreamPath, upd.Upstream, upd.UpstreamPort)
		}
		// tcp 无路径语义:显式基础路径 → ErrInvalidUpstream。
		if _, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "db", Protocol: ProtocolTCP, UpstreamKind: UpstreamKindAddress,
			Upstream: "10.0.0.5", UpstreamPort: 3306, TCPListenPort: 13306, UpstreamPath: "/x",
		}); err != ErrInvalidUpstream {
			t.Fatalf("tcp+基础路径应 ErrInvalidUpstream,得 %v", err)
		}
	})
}

// TestEnsureServiceKeepsUpstreamPath 回归:上游基础路径不参与 ensure 的「刷新上游默认」——
// 两个 ensure 调用方(流水线服务绑定 / 应用商店一键注册)都不管理该字段,入参为空时必须保留
// 人工在服务注册页配置的路径;显式传入才覆盖。
func TestEnsureServiceKeepsUpstreamPath(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "zj.xufan.site")
		if err != nil {
			t.Fatalf("注册基域:%v", err)
		}
		rs, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "web", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 8080,
			UpstreamPath: "/test",
		})
		if err != nil {
			t.Fatalf("建服务:%v", err)
		}
		// ensure(部署「一键生成」:不带基础路径)→ 现值保留。
		ensured, err := svc.EnsureService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "web", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindAddress, Upstream: "", UpstreamPort: 8080,
		})
		if err != nil {
			t.Fatalf("ensure:%v", err)
		}
		if ensured.ID != rs.ID || ensured.UpstreamPath != "/test" {
			t.Fatalf("ensure 不应改写基础路径,得 id=%q path=%q", ensured.ID, ensured.UpstreamPath)
		}
		// ensure 显式带路径 → 覆盖。
		ensured, err = svc.EnsureService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "web", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindAddress, Upstream: "", UpstreamPort: 8080,
			UpstreamPath: "/v2",
		})
		if err != nil {
			t.Fatalf("ensure 带路径:%v", err)
		}
		if ensured.UpstreamPath != "/v2" {
			t.Fatalf("显式路径应覆盖,得 %q", ensured.UpstreamPath)
		}
	})
}

// TestRenderNginxConfUpstreamBasePath 上游基础路径:公开路径 → 基础路径(+ 原路径);
// 剥离前缀时丢掉公开路径段;实例池同样走 rewrite 且 proxy_pass 不带尾斜杠。
func TestRenderNginxConfUpstreamBasePath(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com"}
	addr := RegisteredService{ID: "s1", Name: "di-pro", DomainID: "d1", Path: "/api",
		Protocol: ProtocolHTTP, UpstreamKind: UpstreamKindAddress,
		Upstream: "http://10.101.16.33", UpstreamPort: 3100, UpstreamPath: "/test", Enabled: true}

	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{addr}, nil, nil, 0, nil, nil).Text()
	for _, want := range []string{
		"location /api {",
		"rewrite ^(.*)$ /test$1 break;",
		"set $up_di_pro_api 10.101.16.33:3100;",
		"proxy_pass http://$up_di_pro_api;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("缺片段 %q:\n%s", want, out)
		}
	}

	strip := addr
	strip.StripPathPrefix = true
	out = renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{strip}, nil, nil, 0, nil, nil).Text()
	if !strings.Contains(out, "rewrite ^/api(/.*)?$ /test$1 break;") {
		t.Fatalf("剥离前缀应重写为 基础路径+去前缀路径:\n%s", out)
	}
	if strings.Contains(out, "rewrite ^/api(/.*)?$ /$1 break;") {
		t.Fatalf("有基础路径时不应再剥到根:\n%s", out)
	}

	inst := Instance{ID: "i1", ServiceID: "s1", ServerID: "sv1", Container: "web", Port: 8080, HostPort: 20001, Attached: true}
	out = renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{addr}, []Instance{inst},
		map[string]string{"sv1": "10.0.0.5"}, 0, nil, nil).Text()
	if !strings.Contains(out, "rewrite ^(.*)$ /test$1 break;") {
		t.Fatalf("实例池也应重写基础路径:\n%s", out)
	}
	if !strings.Contains(out, "proxy_pass http://pw_di_pro_api;") {
		t.Fatalf("基础路径由 rewrite 承担,proxy_pass 不应带 URI:\n%s", out)
	}
	if strings.Contains(out, "proxy_pass http://pw_di_pro_api/;") {
		t.Fatalf("实例池 proxy_pass 不应带尾斜杠(会把基础路径冲掉):\n%s", out)
	}
}

// selfSignedCertPEM 生成一张自签名证书(含 SAN)与私钥的 PEM(测试专用)。
func selfSignedCertPEM(t *testing.T, dnsNames []string) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsNames[0]},
		DNSNames:     dnsNames,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	return certPEM, keyPEM
}

// TestRenderNginxConfDisableBuffering 忽略缓冲开关只作用于目标 location,默认不渲染缓冲覆盖指令。
func TestRenderNginxConfDisableBuffering(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com"}
	sse := RegisteredService{ID: "s1", Name: "app", DomainID: "d1", Path: "/events",
		Protocol: ProtocolHTTP, UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 8080,
		DisableBuffering: true, Enabled: true}
	plain := RegisteredService{ID: "s2", Name: "app", DomainID: "d1", Path: "/api",
		Protocol: ProtocolHTTP, UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 8080,
		Enabled: true}

	out := renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{sse, plain}, nil, nil, 0, nil, nil).Text()
	if strings.Count(out, "proxy_buffering off;") != 1 {
		t.Fatalf("只有开启免缓冲的 location 应渲染 proxy_buffering off:\n%s", out)
	}
	for _, want := range []string{
		"location /events {\n",
		"proxy_read_timeout 3600s;",
		"proxy_send_timeout 3600s;",
		"proxy_hide_header X-Accel-Buffering;",
		`add_header X-Accel-Buffering "no" always;`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("免缓冲 location 缺片段 %q:\n%s", want, out)
		}
	}

	out = renderNginxConf(nginxConfDir, defaultClientMaxBodySize, []Domain{dom}, []RegisteredService{plain}, nil, nil, 0, nil, nil).Text()
	if strings.Contains(out, "proxy_buffering") || strings.Contains(out, "X-Accel-Buffering") {
		t.Fatalf("默认服务不应改变代理缓冲行为:\n%s", out)
	}
}

// TestServiceDisableBuffering 持久化/更新/形态归一化,以及 EnsureService 不冲掉人工开关。
func TestServiceDisableBuffering(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "sse.example.com")
		if err != nil {
			t.Fatalf("注册基域:%v", err)
		}
		rs, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "events", Path: "/sse", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 8080,
			DisableBuffering: true,
		})
		if err != nil {
			t.Fatalf("建服务:%v", err)
		}
		got, err := NewStore(st.DB).getService(ctx, rs.ID)
		if err != nil || !got.DisableBuffering {
			t.Fatalf("落库读取 DisableBuffering 应为 true,got=%+v err=%v", got, err)
		}
		list, err := svc.ListServices(ctx)
		if err != nil || len(list) != 1 || !list[0].DisableBuffering {
			t.Fatalf("列表应带出 DisableBuffering:true,list=%+v err=%v", list, err)
		}
		swd, err := NewStore(st.DB).listServicesWithDomain(ctx)
		if err != nil || len(swd) != 1 || !swd[0].DisableBuffering {
			t.Fatalf("WithDomain 列表应带出 DisableBuffering:true,swd=%+v err=%v", swd, err)
		}

		// ensure 不带开关 → 保留人工设置。
		ensured, err := svc.EnsureService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "events", Path: "/sse", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 8080,
		})
		if err != nil || !ensured.DisableBuffering {
			t.Fatalf("ensure 不应冲掉 DisableBuffering,ensured=%+v err=%v", ensured, err)
		}

		off := false
		got, err = svc.UpdateService(ctx, rs.ID, UpdateServiceInput{DisableBuffering: &off})
		if err != nil || got.DisableBuffering {
			t.Fatalf("更新关闭 DisableBuffering 失败,got=%+v err=%v", got, err)
		}
		on := true
		tcpOn, err := svc.UpdateService(ctx, rs.ID, UpdateServiceInput{Protocol: strPtr(ProtocolTCP), Path: strPtr(""), TCPListenPort: intPtr(18081), DisableBuffering: &on})
		if err != nil {
			t.Fatalf("切 TCP:%v", err)
		}
		if tcpOn.DisableBuffering {
			t.Fatalf("TCP 服务 DisableBuffering 应恒为 false:%+v", tcpOn)
		}
		stStatic, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "files", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindStatic, DisableBuffering: true,
		})
		if err != nil {
			t.Fatalf("建静态服务:%v", err)
		}
		if stStatic.DisableBuffering {
			t.Fatalf("静态服务 DisableBuffering 应恒为 false:%+v", stStatic)
		}
	})
}

// TestClientMaxBodySizeSettingsAndRender 验证默认 512m、落库归一化、非法值拒绝与 nginx 主配置渲染。
func TestClientMaxBodySizeSettingsAndRender(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		cur, err := svc.GetSettings(ctx)
		if err != nil || cur.ClientMaxBodySize != "512m" {
			t.Fatalf("默认请求体上限应为 512m,got=%+v err=%v", cur, err)
		}
		defConf := renderNginxConf(nginxConfDir, "", nil, nil, nil, nil, 0, nil, nil).Main
		if !strings.Contains(defConf, "client_max_body_size 512m;") {
			t.Fatalf("空值应兜底渲染 512m:\n%s", defConf)
		}

		for _, tc := range []struct{ in, want string }{
			{"2G", "2g"},
			{"0", "0"},
			{"1024m", "1024m"},
			{"", "512m"},
		} {
			got, uerr := svc.UpdateSettings(ctx, SettingsUpdate{ClientMaxBodySize: &tc.in})
			if uerr != nil {
				t.Fatalf("UpdateSettings(%q) 失败:%v", tc.in, uerr)
			}
			if got.ClientMaxBodySize != tc.want {
				t.Fatalf("UpdateSettings(%q) 归一化应为 %q,得 %q", tc.in, tc.want, got.ClientMaxBodySize)
			}
			reload, _ := svc.GetSettings(ctx)
			if reload.ClientMaxBodySize != tc.want {
				t.Fatalf("落库重读应为 %q,得 %q", tc.want, reload.ClientMaxBodySize)
			}
			conf := renderNginxConf(nginxConfDir, got.ClientMaxBodySize, nil, nil, nil, nil, 0, nil, nil).Main
			if !strings.Contains(conf, "client_max_body_size "+tc.want+";") {
				t.Fatalf("渲染应包含 %s 指令:\n%s", tc.want, conf)
			}
		}

		for _, bad := range []string{"1m; return 200;", "-1", "0m", "10t", "1 m", "1gb"} {
			if _, berr := svc.UpdateSettings(ctx, SettingsUpdate{ClientMaxBodySize: &bad}); !errors.Is(berr, ErrInvalidSetting) {
				t.Fatalf("非法值 %q 应返回 ErrInvalidSetting,得 %v", bad, berr)
			}
		}
		after, _ := svc.GetSettings(ctx)
		if after.ClientMaxBodySize != "512m" {
			t.Fatalf("非法更新不应落库,当前 %q", after.ClientMaxBodySize)
		}

		// 已配置网关主机:改 body 上限应顺带触发一次 apply 收敛,无需再手动点同步。
		sids := []string{"srv1"}
		auto, aerr := svc.UpdateSettings(ctx, SettingsUpdate{ServerIDs: &sids, ClientMaxBodySize: strPtr("3g")})
		if aerr != nil {
			t.Fatalf("配置网关后修改 body 上限自动 apply 失败:%v", aerr)
		}
		if auto.LastApplyAt.IsZero() || auto.ClientMaxBodySize != "3g" {
			t.Fatalf("自动 apply 后应记录同步时间且值为 3g:%+v", auto)
		}
	})
}

// TestBodyTransferTimeouts 验证三档边界值,以及 http 块联动不覆盖 SSE location 的 3600s。
func TestBodyTransferTimeouts(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "300s"}, // 空值回落默认 512m
		{"1m", "60s"},
		{"64m", "60s"},
		{"65536k", "60s"},
		{"65537k", "300s"},
		{"65m", "300s"},
		{"512m", "300s"},
		{"1g", "300s"},
		{"1024m", "300s"},
		{"1025m", "600s"},
		{"2g", "600s"},
		{"0", "600s"},
		{"999999g", "600s"}, // 溢出保护 → 最大档
	}
	for _, tc := range cases {
		cb, ps, st := bodyTransferTimeouts(tc.in)
		if cb != tc.want || ps != tc.want || st != tc.want {
			t.Fatalf("bodyTransferTimeouts(%q) = (%s,%s,%s), want 全 %s", tc.in, cb, ps, st, tc.want)
		}
	}

	dom := Domain{ID: "d1", BaseDomain: "efg.com"}
	sse := RegisteredService{ID: "s1", Name: "events", DomainID: "d1",
		Protocol: ProtocolHTTP, UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 8080,
		DisableBuffering: true, Enabled: true}
	r := renderNginxConf(nginxConfDir, "2g", []Domain{dom}, []RegisteredService{sse}, nil, nil, 0, nil, nil)
	// http 块全局只出现一次 600s 的 proxy_send_timeout。
	if strings.Count(r.Main, " client_body_timeout 600s;") != 1 ||
		strings.Count(r.Main, " send_timeout 600s;") != 1 ||
		strings.Count(r.Main, " proxy_send_timeout 600s;") != 1 {
		t.Fatalf("2g 应在 http 块下发 600s 三档超时:\n%s", r.Main)
	}
	var locConf string
	for _, f := range r.Files {
		if strings.Contains(f.Content, "location / {") {
			locConf = f.Content
		}
	}
	if locConf == "" {
		t.Fatalf("缺 SSE 服务 location 文件:%+v", r.Files)
	}
	// 抽出 location / { ... } 段断言内部仍是 SSE 3600s,未被 600s 覆盖。
	start := strings.Index(locConf, "location / {")
	seg := locConf[start:]
	if end := strings.Index(seg, "\n    }\n"); end >= 0 {
		seg = seg[:end]
	}
	if !strings.Contains(seg, "proxy_send_timeout 3600s;") || !strings.Contains(seg, "proxy_read_timeout 3600s;") {
		t.Fatalf("SSE location 应保持 3600s 超时:\n%s", seg)
	}
	if strings.Contains(seg, "proxy_send_timeout 600s;") || strings.Contains(seg, "proxy_read_timeout 600s;") {
		t.Fatalf("SSE location 不应被 body 档位超时覆盖:\n%s", seg)
	}
}

// TestRenderNginxConfServiceClientMaxBodySize 服务级 location 覆盖全局 client_max_body_size;
// 与 SSE 免缓冲同时开启时不重复写 proxy_send_timeout。
func TestRenderNginxConfServiceClientMaxBodySize(t *testing.T) {
	dom := Domain{ID: "d1", BaseDomain: "efg.com"}
	sseBig := RegisteredService{ID: "s1", Name: "events", DomainID: "d1", Path: "/events",
		Protocol: ProtocolHTTP, UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 8080,
		DisableBuffering: true, ClientMaxBodySize: "2g", Enabled: true}
	inherit := RegisteredService{ID: "s2", Name: "api", DomainID: "d1", Path: "/api",
		Protocol: ProtocolHTTP, UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 8080,
		ClientMaxBodySize: "1g", Enabled: true}
	r := renderNginxConf(nginxConfDir, "512m", []Domain{dom}, []RegisteredService{sseBig, inherit}, nil, nil, 0, nil, nil)

	// http 块仍是网关默认 512m。
	if !strings.Contains(r.Main, " client_max_body_size 512m;") {
		t.Fatalf("http 块应保留网关默认 512m:\n%s", r.Main)
	}
	var eventsConf, apiConf string
	for _, f := range r.Files {
		if strings.Contains(f.Content, "location /events {") {
			eventsConf = f.Content
		}
		if strings.Contains(f.Content, "location /api {") {
			apiConf = f.Content
		}
	}
	for name, conf := range map[string]string{"events": eventsConf, "api": apiConf} {
		if conf == "" {
			t.Fatalf("缺 %s location 配置", name)
		}
	}
	// events location:2g + 600s client_body_timeout,同时 proxy_send_timeout 只有一条 3600s(无重复指令)。
	for _, want := range []string{"client_max_body_size 2g;", "client_body_timeout 600s;", "send_timeout 600s;", "proxy_send_timeout 3600s;"} {
		if !strings.Contains(eventsConf, want) {
			t.Fatalf("events location 缺 %q:\n%s", want, eventsConf)
		}
	}
	if strings.Count(eventsConf, "proxy_send_timeout ") != 1 {
		t.Fatalf("非证书域只有 1 个 location,proxy_send_timeout 应恰好 1 条(3600s),不能重复:\n%s", eventsConf)
	}
	if !strings.Contains(apiConf, "client_max_body_size 1g;") || strings.Contains(apiConf, "client_max_body_size 512m;") {
		t.Fatalf("/api 应被服务级 1g 覆盖而不是 512m:\n%s", apiConf)
	}
}

// TestServiceClientMaxBodySize 服务级覆盖的落库/继承语义/非法拒绝与形态归一化。
func TestServiceClientMaxBodySize(t *testing.T) {
	storetest.ForEachDialect(t, func(t *testing.T, st *store.Store) {
		svc, _ := newTestService(t, st.DB)
		ctx := context.Background()
		dom, err := svc.CreateDomain(ctx, "up.example.com")
		if err != nil {
			t.Fatalf("注册基域:%v", err)
		}
		rs, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "upload", Path: "/up", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 8080,
			ClientMaxBodySize: " 2G ",
		})
		if err != nil || rs.ClientMaxBodySize != "2g" {
			t.Fatalf("创建应归一化为 2g,got=%q err=%v", rs.ClientMaxBodySize, err)
		}
		got, err := NewStore(st.DB).getService(ctx, rs.ID)
		if err != nil || got.ClientMaxBodySize != "2g" {
			t.Fatalf("落库读取应为 2g,got=%q err=%v", got.ClientMaxBodySize, err)
		}
		swd, err := NewStore(st.DB).listServicesWithDomain(ctx)
		if err != nil || len(swd) != 1 || swd[0].ClientMaxBodySize != "2g" {
			t.Fatalf("WithDomain 列表应带出 2g,swd=%+v err=%v", swd, err)
		}

		// ensure 不带该字段 → 保留人工服务级覆盖。
		ens, err := svc.EnsureService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "upload", Path: "/up", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindAddress, Upstream: "10.0.0.5", UpstreamPort: 8080,
		})
		if err != nil || ens.ClientMaxBodySize != "2g" {
			t.Fatalf("ensure 不应冲掉服务级 ClientMaxBodySize,ens=%+v err=%v", ens, err)
		}

		// 非法值拒绝;空串恢复跟随网关('')。
		bad := "1m; break"
		if _, uerr := svc.UpdateService(ctx, rs.ID, UpdateServiceInput{ClientMaxBodySize: &bad}); !errors.Is(uerr, ErrInvalidBodySize) {
			t.Fatalf("非法值应报 ErrInvalidBodySize,得 %v", uerr)
		}
		empty := ""
		cleared, uerr := svc.UpdateService(ctx, rs.ID, UpdateServiceInput{ClientMaxBodySize: &empty})
		if uerr != nil || cleared.ClientMaxBodySize != "" {
			t.Fatalf("置空应回到跟随网关,got=%q err=%v", cleared.ClientMaxBodySize, uerr)
		}

		// 静态服务恒空。
		stSvc, err := svc.CreateService(ctx, CreateServiceInput{
			DomainID: dom.ID, Name: "static1", Protocol: ProtocolHTTP,
			UpstreamKind: UpstreamKindStatic, ClientMaxBodySize: "3g",
		})
		if err != nil || stSvc.ClientMaxBodySize != "" {
			t.Fatalf("静态服务 ClientMaxBodySize 应恒空,got=%q err=%v", stSvc.ClientMaxBodySize, err)
		}
	})
}
