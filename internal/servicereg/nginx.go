package servicereg

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/target"
)

// 网关容器编排常量(与 caddy.go 同构,但资源名独立,避免与 Caddy 反代冲突)。
const (
	// nginxConfPath 是容器内托管主配置路径(挂具名卷,容器重建不丢)。
	nginxConfPath = "/etc/pipewright/nginx.conf"
	// nginxConfDir 是容器内每服务配置目录(同卷):每个 http 站点(同 FQDN 多 path 合并)
	// 一个 <fqdn>.conf,每个 tcp 服务一个 <fqdn>.tcp.conf,由主配置显式 include。
	nginxConfDir = "/etc/pipewright/conf.d"
	// nginxCertsDir 是容器内证书目录:certs/<base_domain>/{fullchain,privkey}.pem。
	nginxCertsDir = "/etc/pipewright/certs"
	// nginxStageDir 是配置下发中转目录(宿主与容器内同路径):先测后换的隔离沙箱,
	// 测试版主配置的 include 指向中转 conf.d,校验通过才替换正式配置。
	nginxStageDir = "/tmp/pipewright-nginx-stage"
	// certTmpDirTmpl 是证书在宿主上的私有临时目录模板:mktemp -d 建 0700 目录(目录名随机,
	// 防 /tmp 抢注),证书/私钥只在该目录内落盘,拷进容器后立即删除。
	certTmpDirTmpl = "/tmp/pipewright-sr-cert.XXXXXX"
	// certTmpLegacyGlob 匹配 /tmp 下的证书临时产物:旧版明文落盘、从不清理的
	// pipewright-sr-cert-<域名>-*.pem,以及异常退出残留的私有目录;每轮 apply 清理。
	certTmpLegacyGlob = "pipewright-sr-cert-*"
	// certTmpCleanupTimeout 是删除证书私有临时目录的独立预算(不随 apply 的 ctx 取消而跳过)。
	certTmpCleanupTimeout = 10 * time.Second
	// nginxImageEnv 允许经环境变量覆盖镜像(默认 nginx:stable-alpine,官方镜像自带
	// stream 动态模块 + docker 内嵌 DNS 可用)。
	nginxImageEnv = "PIPEWRIGHT_NGINX_IMAGE"
	// streamModulePath 是官方 nginx 镜像的 stream 动态模块路径(TCP 反代需要)。
	streamModulePath = "/usr/lib/nginx/modules/ngx_stream_module.so"
	// nginxBootstrapLabel/Ver 是容器自举脚本/挂载形态的版本标签:入口脚本在 docker run 时烧进
	// 容器,平台升级改了脚本或挂载不会作用于既有容器,故打版本标签,ensureNginx 见版本不符即
	// 重建容器(配置/证书在具名卷,重建不丢;重建后同轮 apply 会覆盖真实配置)。
	// v3:新增静态发布目录 bind mount(StaticRoot → /etc/pipewright/static,只读)。
	nginxBootstrapLabel = "pipewright.bootstrap"
	nginxBootstrapVer   = "3"
	// nginxStaticDir 是容器内静态托管目录(bind mount 自宿主 StaticRoot,只读):
	// static/<serviceID>/current/ 由「网关静态发布」部署落盘,nginx alias 直接托管。
	nginxStaticDir = "/etc/pipewright/static"
)

// nginxImageRefRe 防注入:镜像引用字符集(首字符字母数字,防经 env 注入 docker flag)。
var nginxImageRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]*$`)

// nginxVersionRe 从 nginx -v 输出提取版本号(输出形如 "nginx version: nginx/1.27.4")。
var nginxVersionRe = regexp.MustCompile(`nginx/(\S+)`)

// nginxBootstrapMinConf 是最小合法自举配置(80 兜底 404):return 必须落在 server 上下文。
const nginxBootstrapMinConf = "events { worker_connections 64; }\nhttp { server { return 404; } }\n"

// nginxBootstrapPoisonConf 是旧版曾写入卷里的坏自举配置(return 不允许出现在 http 上下文,
// nginx 拒绝启动 → 容器崩溃循环),字节精确保留,仅用于自举时识别并修复存量脏卷。
const nginxBootstrapPoisonConf = "events { worker_connections 64; }\nhttp { return 404; }\n"

// nginxBootstrapScript 是容器启动命令(sh -c 的**固定常量**脚本,无任何用户输入,非注入面):
// 卷内配置缺失,或恰好是旧版坏自举配置时,重写最小合法配置;其余情况一律不动托管配置
// (宿主重启时上游容器可能晚起,nginx -t 瞬时解析失败也不能清掉真实配置);随后 exec 成
// 真正主进程 nginx(-c 指定托管配置,daemon off 前台运行;docker stop 信号直达)。
const nginxBootstrapScript = `conf=/etc/pipewright/nginx.conf; mkdir -p /etc/pipewright/certs; ` +
	`if [ ! -f "$conf" ] || printf '` + nginxBootstrapPoisonConf + `' | cmp -s - "$conf"; then ` +
	`printf '` + nginxBootstrapMinConf + `' > "$conf"; fi; ` +
	`exec nginx -c "$conf" -g "daemon off;"`

// nginxConfFile 是 conf.d/ 下的一份服务配置文件(纯文本,见 nginxConfRender)。
type nginxConfFile struct {
	Name    string // 文件名(http 站点 <fqdn>.conf / tcp 服务 <fqdn>.tcp.conf)
	Content string
}

// nginxConfRender 是一次渲染的完整产物:主配置 + 每服务(站点)配置文件。主配置只含
// 全局指令与兜底 server,经显式 include 逐个引用 Files(不用 conf.d/*.conf 通配:
// 引用文件逐个可见,配置回读与缺失校验都精确到文件)。
type nginxConfRender struct {
	Main  string          // /etc/pipewright/nginx.conf(include 指向 confDir)
	Files []nginxConfFile // conf.d/ 下全部文件,按文件名升序(确定性输出)
}

// Text 拼接主配置与全部服务文件(单测整体断言用;生产路径分别落盘)。
func (r *nginxConfRender) Text() string {
	var b strings.Builder
	b.WriteString(r.Main)
	for _, f := range r.Files {
		b.WriteString("\n# ---- " + f.Name + " ----\n")
		b.WriteString(f.Content)
	}
	return b.String()
}

// renderNginxConf 据基域(enabled 服务所属)与实例渲染网关配置(纯函数,可直接 golden 单测):
// 主配置 nginx.conf + conf.d/ 每服务一个文件。confDir 是 include 引用的目录(正式下发
// 用 /etc/pipewright/conf.d,先测后换的沙箱校验用中转目录,两者仅 include 路径不同)。
//
// 结构(确定性输出:基域/服务/FQDN/实例容器名全部升序,渲染幂等):
//
//	nginx.conf(主配置):
//	  load_module stream 模块      —— 仅当存在 tcp 服务
//	  events / http
//	    resolver 127.0.0.11 valid=10s  —— Docker 内嵌 DNS(address 上游 / TCP 透传的动态解析)
//	    include <confDir>/<fqdn>.conf  —— 每个 http 站点一个文件(显式逐个引用)
//	    80 default → 404;443 default → 444(未知 SNI 兜底,需任一证书)
//	  stream(tcp 服务存在时)
//	    include <confDir>/<fqdn>.tcp.conf —— 每个 tcp 服务一个文件
//
//	conf.d/<fqdn>.conf(http 站点文件;同 FQDN 多 path 的服务必须共用一个 server 块,
//	                     故文件粒度 = FQDN 站点,单服务单域名时即每服务一个文件):
//	  upstream pw_<name>[_<path>]   —— 有 attached 实例的服务的集群实例池,成员 = 服务器
//	    注册地址:宿主端口(IP 原样;域名原样,由容器 DNS 在 reload 时解析,reload 原子
//	    增减);max_fails/fail_timeout 被动健康兜底,keepalive 上游长连接池。forward 服务
//	    成员来自对端目录规划。
//	  80 块                          —— 证书域:全站对外 https 时整块 301 → 443(旧形态,
//	    存量证书域配置零 diff);混合对外协议时按站点分派(HTTPS 站点 301 跳转 location /
//	    HTTP 站点直连)。无证书域:仅 80 全站点直连(edge-https 残留行防御按 http)。
//	  vhost server 块               —— 证书域 443 ssl(全部站点,HTTP 站点亦可达)/ 无证书域 80;
//	    组内每服务一个 location(实例全摘除 → return 503 维护态;static → alias 静态托管)
//
//	conf.d/<fqdn>.tcp.conf(tcp 服务文件):stream server(listen 端口 → proxy_pass
//	  上游;forward 有规划走 upstream,否则变量 + resolver 动态解析)。
//
// 所有进入文本的值已在领域层严格校验过(域名/服务名/上游/端口白名单),渲染处不再二次防注入。
// 无 enabled 服务时渲染最小合法主配置(80 返回 404,无 include),保证网关容器始终可运行。
// 集群模型:upstream 成员 = 全部 attached 且地址可解析的实例 —— 各网关主机渲染**同一份**
// 配置,本机没有实例的服务同样代理远端。skipped 是被跳过的实例数(遗留行/地址解析失败),
// 写进主配置头部注释便于诊断;故障实例交给 max_fails 熔断,不阻断渲染。
//
// forward(跨环境转发):forward 服务无本地实例,upstream 成员来自 forwardPlans(对端
// 网关 IP:端口,经 mesh 服务目录解析);无规划/无可渲染成员 → 503 维护态。forwardConflicts
// 是网关 IP 冲突告警(渲染进主配置头部注释,便于运维从配置文件侧定位)。
func renderNginxConf(confDir, clientMaxBodySize string, domains []Domain, services []RegisteredService, instances []Instance, serverAddr map[string]string, skipped int, forwardPlans map[string]ForwardPlan, forwardConflicts []string) *nginxConfRender {
	// 基域索引(domain_id → Domain)。
	byID := make(map[string]Domain, len(domains))
	for _, d := range domains {
		byID[d.ID] = d
	}
	// 实例索引(service_id → 可渲染 attached 实例,按(服务器, 容器)升序保证渲染确定)。
	instByService := make(map[string][]Instance)
	declaredByService := make(map[string]int)
	for _, inst := range instances {
		declaredByService[inst.ServiceID]++
		if !inst.Attached {
			continue
		}
		if _, ok := serverAddr[inst.ServerID]; !ok {
			continue // 遗留行(server_id='')或地址解析失败:跳过渲染
		}
		if inst.Container != "" && inst.HostPort <= 0 {
			continue // 容器实例未发布宿主端口:渲染出来是死成员(宿主无监听),跳过
		}
		instByService[inst.ServiceID] = append(instByService[inst.ServiceID], inst)
	}
	for sid := range instByService {
		list := instByService[sid]
		sort.Slice(list, func(i, j int) bool {
			if list[i].ServerID != list[j].ServerID {
				return list[i].ServerID < list[j].ServerID
			}
			return list[i].Container < list[j].Container
		})
		instByService[sid] = list
	}

	// http 服务按 FQDN 分组(同域名不同 path 的服务共存,合并进同一 server 块的多 location;
	// nginx 前缀 location 最长匹配与书写顺序无关);tcp 服务按监听端口升序。
	var groups []*httpGroup
	byFqdn := make(map[string]*httpGroup)
	var tcps []RegisteredService
	for _, svc := range services {
		if !svc.Enabled {
			continue
		}
		dom, ok := byID[svc.DomainID]
		if !ok {
			continue // 孤儿服务(基域已删):跳过,不渲染
		}
		if svc.Protocol == ProtocolTCP {
			tcps = append(tcps, svc)
			continue
		}
		fqdn := svc.Name + "." + dom.BaseDomain
		g := byFqdn[fqdn]
		if g == nil {
			g = &httpGroup{fqdn: fqdn, dom: dom, certd: dom.HasCert, serverNames: []string{fqdn}}
			byFqdn[fqdn] = g
			groups = append(groups, g)
		}
		// 别名 FQDN 并入该组 server_name(域名集合按组聚合;组排序前统一去重排序保确定性)。
		for _, a := range svc.Aliases {
			g.serverNames = append(g.serverNames, a+"."+dom.BaseDomain)
		}
		g.sites = append(g.sites, httpSite{svc: svc, fqdn: fqdn, dom: dom, certd: dom.HasCert})
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].fqdn < groups[j].fqdn })
	for _, g := range groups {
		g.serverNames = dedupSortedAfter(g.serverNames[0], g.serverNames[1:])
		sort.Slice(g.sites, func(i, j int) bool { return g.sites[i].svc.Path < g.sites[j].svc.Path })
	}
	sort.Slice(tcps, func(i, j int) bool { return tcps[i].TCPListenPort < tcps[j].TCPListenPort })

	// 有可渲染成员的 http 反代服务统一走 upstream 块(容器与非容器实例一视同仁);
	// 声明了实例但无可渲染成员(全摘除/地址不可解析)→ 503 维护态;
	// 无实例声明的 address 服务 → 保留单上游变量 + resolver 动态解析(人工 address 模式);
	// static 服务 → 网关直接托管静态文件(location alias),无上游/实例语义;
	// forward 服务 → 成员来自对端目录规划(有成员走 upstream,无成员/冲突 → 503 维护态)。
	needsUpstream := func(s httpSite) bool {
		return s.svc.UpstreamKind != UpstreamKindStatic && len(instByService[s.svc.ID]) > 0
	}
	maintenance := func(s httpSite) bool {
		if s.svc.UpstreamKind == UpstreamKindStatic {
			return false
		}
		if s.svc.UpstreamKind == UpstreamKindForward {
			return true // 无规划/无可渲染成员(目录不可达/对端已删/IP 冲突)→ 维护态
		}
		// 容器服务恒为部署托管(无实例即维护态);address 服务声明了实例或上游为空
		// (部署托管待首批实例上线)时同样进入维护态;仅「无实例且配了静态上游」的
		// 人工 address 模式走变量 + resolver 动态解析。
		return !needsUpstream(s) && (s.svc.UpstreamKind == UpstreamKindContainer ||
			declaredByService[s.svc.ID] > 0 || s.svc.Upstream == "")
	}

	// 每站点渲染决策(upstream/变量名 + 维护态)按 (FQDN, path) 升序一次性分配:
	// 命名 pw_<name>[_<path>] / $up_<name>[_<path>],重名(跨基域同名服务等)追加序号去重。
	upAlloc, varAlloc := newNameAlloc(), newNameAlloc()
	renders := make(map[string]*siteRender)
	for _, g := range groups {
		for _, st := range g.sites {
			r := &siteRender{}
			if st.svc.UpstreamKind != UpstreamKindStatic {
				if st.svc.UpstreamKind == UpstreamKindForward {
					if p, ok := forwardPlans[st.svc.ID]; ok && len(p.Members) > 0 {
						r.useUpstream = true
						r.upsName = upAlloc.alloc("pw_" + nginxNameID(st.svc.Name, st.svc.Path))
						plan := p
						r.plan = &plan
					} else {
						r.maintenance = true
					}
				} else {
					r.useUpstream = needsUpstream(st)
					r.maintenance = maintenance(st)
					if r.useUpstream {
						r.upsName = upAlloc.alloc("pw_" + nginxNameID(st.svc.Name, st.svc.Path))
					} else if !r.maintenance {
						r.varName = varAlloc.alloc("up_" + nginxNameID(st.svc.Name, st.svc.Path))
					}
				}
			}
			renders[st.svc.ID] = r
		}
	}

	// ---- 每服务(站点)一个文件 ------------------------------------------------
	// http 站点文件:组内各服务的 upstream 块 + 证书域的 80→443 跳转 + vhost server 块。
	httpFiles := make([]nginxConfFile, 0, len(groups))
	for _, g := range groups {
		var b strings.Builder
		b.WriteString("# 由 Pipewright 自动生成,请勿手改。\n")
		for _, st := range g.sites {
			r := renders[st.svc.ID]
			if !r.useUpstream {
				continue
			}
			if r.plan != nil {
				// forward:成员 = 对端网关 IP:端口(mesh 服务目录; Secure 时对端为 https)。
				b.WriteString("# 服务 " + st.fqdn + st.svc.Path + " 跨环境转发 → 对端 " +
					r.plan.HostHeader + "(成员 = 对端网关主机)。\n")
				b.WriteString("upstream " + r.upsName + " {\n")
				for _, ip := range r.plan.Members {
					b.WriteString("    server " + net.JoinHostPort(ip, strconv.Itoa(r.plan.Port)) +
						" max_fails=2 fail_timeout=10s;\n")
				}
				b.WriteString("    keepalive 32;\n")
				b.WriteString("}\n\n")
				continue
			}
			b.WriteString("# 服务 " + st.fqdn + st.svc.Path + " 的集群实例池(成员 = 服务器地址:宿主端口,经 reload 原子增减)。\n")
			b.WriteString("upstream " + r.upsName + " {\n")
			for _, inst := range instByService[st.svc.ID] {
				// net.JoinHostPort:IPv6 地址自动加方括号(裸 IPv6 冒号拼接会让 nginx -t 失败)。
				b.WriteString("    server " + net.JoinHostPort(serverAddr[inst.ServerID], strconv.Itoa(inst.EffectiveHostPort(&st.svc))) +
					" max_fails=2 fail_timeout=10s;\n")
			}
			// keepalive:上游长连接池(配合 proxy_http_version 1.1 + 非 WS 请求清空 Connection)。
			b.WriteString("    keepalive 32;\n")
			b.WriteString("}\n\n")
		}
		if g.certd {
			if groupAllEdgeHTTPS(g) {
				// 全站对外 https(存量证书域回填后的常态):保持旧形态 —— 80 整块 301(配置零 diff)。
				b.WriteString("# 证书就绪:80 → 443。\n")
				b.WriteString("server {\n")
				b.WriteString("    listen 80;\n")
				b.WriteString("    server_name " + strings.Join(g.serverNames, " ") + ";\n")
				b.WriteString("    return 301 https://$host$request_uri;\n")
				b.WriteString("}\n\n")
			} else {
				// 混合对外协议:80 块按站点分派(HTTPS 站点 → 301 跳转,HTTP 站点 → 直连反代)。
				renderHTTPServer(&b, "", g, "http", renders)
			}
			// 443 块:全部站点正常渲染(HTTP 站点在证书域下同样经 https 可达,避免 404)。
			renderHTTPServer(&b, "", g, "https", renders)
		} else {
			// 无证书域:仅 80(edge-https 残留行 —— 基域证书事后被删 —— 防御按 http 渲染)。
			renderHTTPServer(&b, "", g, "http", renders)
		}
		httpFiles = append(httpFiles, nginxConfFile{Name: g.fqdn + ".conf", Content: b.String()})
	}

	// tcp 服务文件:forward 规划的 stream upstream + stream server 块(端口升序,
	// upstream 命名分配顺序随之确定)。
	tcpFiles := make([]nginxConfFile, 0, len(tcps))
	streamAlloc := newNameAlloc()
	for _, svc := range tcps {
		fqdn := svc.Name + "." + byID[svc.DomainID].BaseDomain
		var b strings.Builder
		b.WriteString("# 由 Pipewright 自动生成,请勿手改。\n")
		if svc.UpstreamKind == UpstreamKindForward {
			if p, ok := forwardPlans[svc.ID]; ok && len(p.Members) > 0 && p.Port > 0 {
				name := streamAlloc.alloc("pwf_" + nginxNameID(svc.Name, ""))
				b.WriteString("# 服务 " + svc.Name + " 跨环境转发 → 对端 TCP " + strconv.Itoa(p.Port) + "(成员 = 对端网关主机)。\n")
				b.WriteString("upstream " + name + " {\n")
				for _, ip := range p.Members {
					b.WriteString("    server " + net.JoinHostPort(ip, strconv.Itoa(p.Port)) +
						" max_fails=2 fail_timeout=10s;\n")
				}
				b.WriteString("}\n\n")
				b.WriteString("server {\n")
				b.WriteString("    listen " + strconv.Itoa(svc.TCPListenPort) + ";\n")
				b.WriteString("    proxy_pass " + name + ";\n")
				b.WriteString("}\n")
				tcpFiles = append(tcpFiles, nginxConfFile{Name: fqdn + ".tcp.conf", Content: b.String()})
				continue
			}
			// 目录不可达/对端已删/IP 冲突:stream 无 503 语义,转发到本机拒绝端口(连接拒绝即维护态)。
			b.WriteString("# 跨环境转发暂不可用(目录不可达/冲突),连接将被拒绝。\n")
			b.WriteString("server {\n")
			b.WriteString("    listen " + strconv.Itoa(svc.TCPListenPort) + ";\n")
			b.WriteString("    proxy_pass 127.0.0.1:1;\n")
			b.WriteString("}\n")
		} else {
			b.WriteString("server {\n")
			b.WriteString("    listen " + strconv.Itoa(svc.TCPListenPort) + ";\n")
			b.WriteString("    set " + nginxVarName(svc.Name) + " " + upstreamTarget(svc) + ";\n")
			b.WriteString("    proxy_pass " + nginxVarName(svc.Name) + ";\n")
			b.WriteString("}\n")
		}
		tcpFiles = append(tcpFiles, nginxConfFile{Name: fqdn + ".tcp.conf", Content: b.String()})
	}
	sort.Slice(httpFiles, func(i, j int) bool { return httpFiles[i].Name < httpFiles[j].Name })
	sort.Slice(tcpFiles, func(i, j int) bool { return tcpFiles[i].Name < tcpFiles[j].Name })
	files := append(httpFiles, tcpFiles...)

	// ---- 主配置 ---------------------------------------------------------------
	var b strings.Builder
	b.WriteString("# 由 Pipewright 自动生成,请勿手改。各注册服务(站点)的配置每服务一个文件放在 " +
		nginxConfDir + "/,由下方 include 引用;本文件与 conf.d/ 均由平台 apply 全量管理。\n")
	if skipped > 0 {
		b.WriteString("# 注意:有 " + strconv.Itoa(skipped) + " 个实例因遗留数据(待部署认领)或服务器地址解析失败未渲染。\n")
	}
	if len(forwardConflicts) > 0 {
		b.WriteString("# 注意:跨环境转发存在网关 IP 冲突(相关对端已降级为 503 维护态):" +
			strings.Join(forwardConflicts, ";") + "\n")
	}
	if len(tcps) > 0 {
		b.WriteString("load_module " + streamModulePath + ";\n")
	}
	b.WriteString("\nworker_processes auto;\nerror_log /var/log/nginx/error.log warn;\n\n")
	b.WriteString("events {\n    worker_connections 1024;\n}\n\n")
	b.WriteString("http {\n")
	b.WriteString("    include /etc/nginx/mime.types;\n")
	b.WriteString("    default_type application/octet-stream;\n")
	b.WriteString("    access_log /var/log/nginx/access.log;\n")
	b.WriteString("    sendfile on;\n")
	// client_max_body_size 全局下发(http 块):nginx 默认 1m 会让稍大的上传/请求 413;
	// 值已由领域层白名单校验(0 = 不限制,或正整数 + k/m/g),空值兜底默认。
	b.WriteString("    client_max_body_size " + normalizeClientMaxBodySize(clientMaxBodySize) + ";\n")
	// 传输超时三档随 body 上限联动(只写 http 块);location 级同名指令(如 SSE 免缓冲的
	// proxy_send_timeout 3600s)优先级更高,不会被这里的全局值覆盖。
	cbTimeout, pSendTimeout, sTimeout := bodyTransferTimeouts(clientMaxBodySize)
	b.WriteString("    client_body_timeout " + cbTimeout + ";\n")
	b.WriteString("    proxy_send_timeout " + pSendTimeout + ";\n")
	b.WriteString("    send_timeout " + sTimeout + ";\n")
	b.WriteString("    # 下游(客户端)长连接超时;上游长连接池见各 upstream 块的 keepalive 指令。\n")
	b.WriteString("    keepalive_timeout 65;\n\n")
	b.WriteString("    # Docker 内嵌 DNS:address 上游 / TCP 透传的运行期动态解析。\n")
	b.WriteString("    # (实例池成员为服务器注册地址:宿主端口 —— IP 原样;域名成员在 reload 时经此 DNS 解析。)\n")
	b.WriteString("    resolver 127.0.0.11 valid=10s ipv6=off;\n\n")
	b.WriteString("    # WebSocket 升级用($http_upgrade 非空 → Connection: upgrade)。非升级请求:\n")
	b.WriteString("    #   实例池:清空 Connection → 交给 upstream keepalive 复用后端连接;\n")
	b.WriteString("    #   address 单上游(变量反代,不复用连接):显式 close → 不留悬挂空闲连接。\n")
	b.WriteString("    map $http_upgrade $connection_upgrade {\n")
	b.WriteString("        default upgrade;\n")
	b.WriteString("        ''      \"\";\n")
	b.WriteString("    }\n")
	b.WriteString("    map $http_upgrade $connection_upgrade_addr {\n")
	b.WriteString("        default upgrade;\n")
	b.WriteString("        ''      close;\n")
	b.WriteString("    }\n\n")
	if len(httpFiles) > 0 {
		b.WriteString("    # 各注册服务的 http 站点配置(每服务/站点一个文件,文件名 = FQDN)。\n")
		for _, f := range httpFiles {
			b.WriteString("    include " + confDir + "/" + f.Name + ";\n")
		}
		b.WriteString("\n")
	}
	b.WriteString("    server {\n")
	b.WriteString("        listen 80 default_server;\n")
	b.WriteString("        server_name _;\n")
	b.WriteString("        return 404;\n")
	b.WriteString("    }\n")

	// 未知 SNI 的 443 兜底(需任一证书);无任何证书时不监听 443。
	var https []*httpGroup
	for _, g := range groups {
		if g.certd {
			https = append(https, g)
		}
	}
	if len(https) > 0 {
		certDir := nginxCertsDir + "/" + https[0].dom.BaseDomain
		b.WriteString("\n    server {\n")
		b.WriteString("        listen 443 ssl default_server;\n")
		b.WriteString("        server_name _;\n")
		b.WriteString("        ssl_certificate " + certDir + "/fullchain.pem;\n")
		b.WriteString("        ssl_certificate_key " + certDir + "/privkey.pem;\n")
		b.WriteString("        ssl_protocols TLSv1.2 TLSv1.3;\n")
		b.WriteString("        return 444;\n")
		b.WriteString("    }\n")
	}
	b.WriteString("}\n")

	if len(tcpFiles) > 0 {
		b.WriteString("\nstream {\n")
		b.WriteString("    resolver 127.0.0.11 valid=10s;\n\n")
		b.WriteString("    # 各注册服务的 tcp 透传配置(每服务一个文件)。\n")
		for _, f := range tcpFiles {
			b.WriteString("    include " + confDir + "/" + f.Name + ";\n")
		}
		b.WriteString("}\n")
	}
	return &nginxConfRender{Main: b.String(), Files: files}
}

// httpSite 是渲染期的一个 http 服务视图(附 FQDN / 所属基域 / 证书就绪位)。
type httpSite struct {
	svc   RegisteredService
	fqdn  string
	dom   Domain
	certd bool
}

// httpGroup 是同一 FQDN 下的全部 http 服务(同域名不同 path 共存,合并进同一 server 块)。
type httpGroup struct {
	fqdn  string
	dom   Domain
	certd bool
	// serverNames 是该 server 块的完整 server_name 列表:主 FQDN 恒在首位,别名 FQDN
	// 随后(升序去重;同组多服务的别名并集)。文件名与路由键仍用主 fqdn。
	serverNames []string
	sites       []httpSite // 按 path 升序(确定性;nginx 前缀 location 最长匹配与顺序无关)
}

// dedupSortedAfter 返回 [head, tail 去重升序](head 恒首位;tail 元素与 head 重复时丢弃)。
func dedupSortedAfter(head string, tail []string) []string {
	sort.Strings(tail)
	out := make([]string, 0, 1+len(tail))
	out = append(out, head)
	for i, v := range tail {
		if v == head || (i > 0 && v == tail[i-1]) {
			continue
		}
		out = append(out, v)
	}
	return out
}

// siteRender 是单站点(单 location)的渲染决策,由 renderNginxConf 按 (FQDN, path) 升序
// 预计算(含确定性分配的 upstream/变量名)。
type siteRender struct {
	useUpstream bool // 走实例池/转发 upstream 块(proxy_pass 指向集群成员或对端网关)
	maintenance bool // 声明了实例池但无可渲染成员(全摘除/不可解析)→ 503 维护态
	upsName     string
	varName     string // 不含 $ 前缀(address 单上游变量)
	// plan 非 nil = 跨环境转发:成员/端口/Host 头/SNI 来自对端目录规划。
	plan *ForwardPlan
}

// renderHTTPServer 输出一个 FQDN 的 vhost server 块(组内每个服务一个 location,path 升序),
// 写进该站点的 conf.d/<fqdn>.conf 文件(indent 传文件内顶层缩进)。proto 决定监听形态:
//   - "https":443 ssl(仅证书域调用),全部站点正常渲染(HTTP 站点在证书域下同样可达);
//   - "http":80。证书域 = 混合对外协议的分派块(EdgeHTTPS 站点渲染 301 跳转 location,
//     其余站点正常渲染);非证书域 = 全站点正常渲染(EdgeHTTPS 残留行防御按 http)。
//     证书域下「全站对外 https」不经本函数渲染 80 块(整块 301,见 renderNginxConf)。
func renderHTTPServer(b *strings.Builder, indent string, group *httpGroup, proto string, renders map[string]*siteRender) {
	if proto == "https" {
		certDir := nginxCertsDir + "/" + group.dom.BaseDomain
		b.WriteString(indent + "# " + groupTargetComment(group) + "。\n")
		b.WriteString(indent + "server {\n")
		b.WriteString(indent + "    listen 443 ssl;\n")
		b.WriteString(indent + "    server_name " + strings.Join(group.serverNames, " ") + ";\n")
		b.WriteString(indent + "    ssl_certificate " + certDir + "/fullchain.pem;\n")
		b.WriteString(indent + "    ssl_certificate_key " + certDir + "/privkey.pem;\n")
		b.WriteString(indent + "    ssl_protocols TLSv1.2 TLSv1.3;\n")
	} else {
		if group.certd {
			b.WriteString(indent + "# " + groupTargetComment(group) + "(证书域 80:HTTPS 站点 301 跳转,HTTP 站点直连)。\n")
		} else {
			b.WriteString(indent + "# " + groupTargetComment(group) + "(基域未上传证书,仅 HTTP)。\n")
		}
		b.WriteString(indent + "server {\n")
		b.WriteString(indent + "    listen 80;\n")
		b.WriteString(indent + "    server_name " + strings.Join(group.serverNames, " ") + ";\n")
	}
	for _, st := range group.sites {
		if group.certd && proto == "http" && st.svc.EdgeHTTPS {
			writeEdgeRedirectLocation(b, indent+"    ", st.svc)
			continue
		}
		if st.svc.UpstreamKind == UpstreamKindStatic {
			writeStaticLocation(b, indent+"    ", st.svc)
			continue
		}
		writeProxyLocation(b, indent+"    ", st.svc, renders[st.svc.ID], proto)
	}
	b.WriteString(indent + "}\n\n")
}

// groupAllEdgeHTTPS 报告组内全部站点均对外 HTTPS(证书域整块 301 的分派条件)。
func groupAllEdgeHTTPS(g *httpGroup) bool {
	for _, st := range g.sites {
		if !st.svc.EdgeHTTPS {
			return false
		}
	}
	return true
}

// writeEdgeRedirectLocation 输出对外 HTTPS 站点在 80 监听上的跳转 location(证书域混合
// 对外协议时;全站 https 的整块 301 不经此函数)。
func writeEdgeRedirectLocation(b *strings.Builder, indent string, svc RegisteredService) {
	b.WriteString(indent + "location " + svc.DisplayPath() + " {\n")
	b.WriteString(indent + "    return 301 https://$host$request_uri;\n")
	b.WriteString(indent + "}\n")
}

// groupTargetComment 生成 server 块头部注释:单一反代服务保持旧格式「fqdn → 上游:端口」,
// 静态托管 / 跨环境转发 / 多服务(同域名多 path)逐项列出「path → 目标」。
func groupTargetComment(group *httpGroup) string {
	targetOf := func(st httpSite) string {
		switch {
		case st.svc.UpstreamKind == UpstreamKindStatic:
			return "静态托管"
		case st.svc.UpstreamKind == UpstreamKindForward:
			return "跨环境转发 " + st.svc.PeerNodeID
		default:
			return upstreamTarget(st.svc)
		}
	}
	if len(group.sites) == 1 && group.sites[0].svc.UpstreamKind == UpstreamKindContainer {
		return group.fqdn + " → " + upstreamTarget(group.sites[0].svc)
	}
	if len(group.sites) == 1 && group.sites[0].svc.UpstreamKind == UpstreamKindAddress {
		return group.fqdn + " → " + upstreamTarget(group.sites[0].svc)
	}
	parts := make([]string, 0, len(group.sites))
	for _, st := range group.sites {
		parts = append(parts, st.svc.DisplayPath()+" → "+targetOf(st))
	}
	return group.fqdn + " → " + strings.Join(parts, " · ")
}

// writeProxyLocation 输出反代 location 块(location 路径 = 服务 path,根路径为 /):
//   - useUpstream(有集群实例成员/转发规划):proxy_pass [http|https]://pw_<name>[_<path>];
//   - maintenance(声明实例池但无成员/转发不可用):return 503 维护态;
//   - 其余(address 单上游):set 变量 + proxy_pass [http|https]://$var(resolver 运行期解析;
//     scheme 取上游地址的显式 http(s):// 前缀,缺省 http)。实例池成员恒明文 http,
//     上游 scheme 仅在单上游变量模式生效。
//
// 跨环境转发(plan 非 nil):Host 头改写为对端 FQDN(对端按 vhost 路由);对端有证书
// (Secure)时打 https + SNI(对端 80 是 301 跳转,不能走),verify off(mesh 链路自身
// WireGuard 加密 + 节点签名授权,证书校验交由对端自己的网关)。
//
// address 单上游带显式 https:// 前缀:proxy_pass https://$var + SNI(proxy_ssl_name = 上游
// 主机名)+ verify off(自签/内部 CA 可用,同转发 Secure 的取舍);Host 头改写为上游主机名
// —— 显式 scheme = 按主机名寻址的上游 vhost,等价 curl https://host 的语义;裸地址上游
// Host 恒透传 $host(现状)。
//
// StripPathPrefix(仅 path 非根时生效):实例池用 proxy_pass 尾斜杠(URI "/",nginx 以之
// 替换匹配的 location 前缀);address 变量反代的 proxy_pass 不允许 URI,改用 rewrite 剥前缀。
//
// UpstreamPath(上游基础路径,空 = 根):请求 URI 重写为 UpstreamPath + 原路径(勾选剥离前缀
// 时为 UpstreamPath + 去掉公开前缀后的路径),再走无 URI 的 proxy_pass —— 变量 proxy_pass
// 不允许带 URI,rewrite 是两条分支(实例池/单上游)唯一的统一做法。
//
// 反代头:proxy_http_version 1.1 + Upgrade $http_upgrade。Connection 分两种:
//
//	实例池/转发 → $connection_upgrade(非 WS 为空 → 不发送,使 upstream keepalive 复用连接);
//	address 单上游 → $connection_upgrade_addr(非 WS 为 close → 不复用即显式关闭)。
//
// DisableBuffering(SSE / 流式上游):proxy_buffering off 边收边发,读写超时放宽到 3600s;
// 同时向下游回写 X-Accel-Buffering: no —— 本机共存模式外层入口 Nginx(或链路上的下一级
// 反代)识别该头也会关闭自身缓冲,避免外层二次缓冲重新引入卡顿。
func writeProxyLocation(b *strings.Builder, indent string, svc RegisteredService, r *siteRender, proto string) {
	loc := svc.DisplayPath()
	// 上游显式 scheme(仅 address 单上游消费;裸地址/容器名无前缀 → scheme 空)。
	upsScheme, upsHost := splitUpstreamScheme(svc.Upstream)
	if r.maintenance && !r.useUpstream {
		// 实例全部摘除/地址不可解析/转发目录不可达:维护态,不做反代。
		b.WriteString(indent + "location " + loc + " {\n")
		b.WriteString(indent + "    return 503;\n")
		b.WriteString(indent + "}\n")
		return
	}
	strip := svc.StripPathPrefix && svc.Path != ""
	base := svc.UpstreamPath
	b.WriteString(indent + "location " + loc + " {\n")
	switch {
	case base != "":
		// 上游基础路径:公开路径 → 基础路径(+ 原路径);剥离前缀时丢掉公开路径段。
		if strip {
			b.WriteString(indent + "    rewrite ^" + escapeLocationRegex(svc.Path) + "(/.*)?$ " + base + "$1 break;\n")
		} else {
			b.WriteString(indent + "    rewrite ^(.*)$ " + base + "$1 break;\n")
		}
	case strip && !r.useUpstream:
		b.WriteString(indent + "    rewrite ^" + escapeLocationRegex(svc.Path) + "(/.*)?$ /$1 break;\n")
	}
	if r.useUpstream {
		scheme := "http"
		if r.plan != nil && r.plan.Secure {
			scheme = "https"
		}
		pass := scheme + "://" + r.upsName
		// 基础路径已由 rewrite 处理;无基础路径时沿用「尾斜杠替换前缀」的既有形态(零 diff)。
		if strip && base == "" {
			pass += "/"
		}
		b.WriteString(indent + "    proxy_pass " + pass + ";\n")
	} else {
		scheme := upsScheme
		if scheme == "" {
			scheme = "http"
		}
		b.WriteString(indent + "    set $" + r.varName + " " + net.JoinHostPort(upsHost, strconv.Itoa(svc.UpstreamPort)) + ";\n")
		b.WriteString(indent + "    proxy_pass " + scheme + "://$" + r.varName + ";\n")
		if upsScheme == "https" {
			// 显式 https 上游:握手带 SNI(按 vhost 路由的上游必需),证书校验关闭。
			b.WriteString(indent + "    proxy_ssl_server_name on;\n")
			b.WriteString(indent + "    proxy_ssl_name " + upsHost + ";\n")
			b.WriteString(indent + "    proxy_ssl_verify off;\n")
		}
	}
	b.WriteString(indent + "    proxy_http_version 1.1;\n")
	if r.plan != nil {
		// 对端按 vhost(Host 头)路由;SNI/证书名用对端 FQDN。
		b.WriteString(indent + "    proxy_set_header Host " + r.plan.HostHeader + ";\n")
		if r.plan.Secure {
			b.WriteString(indent + "    proxy_ssl_server_name on;\n")
			b.WriteString(indent + "    proxy_ssl_name " + r.plan.HostHeader + ";\n")
			b.WriteString(indent + "    proxy_ssl_verify off;\n")
		}
	} else if upsScheme != "" {
		// 显式 scheme 上游 = 按主机名寻址的上游 vhost:Host 头改写为上游主机名。
		b.WriteString(indent + "    proxy_set_header Host " + upsHost + ";\n")
	} else {
		b.WriteString(indent + "    proxy_set_header Host $host;\n")
	}
	b.WriteString(indent + "    proxy_set_header X-Real-IP $remote_addr;\n")
	b.WriteString(indent + "    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n")
	b.WriteString(indent + "    proxy_set_header X-Forwarded-Proto " + proto + ";\n")
	b.WriteString(indent + "    proxy_set_header Upgrade $http_upgrade;\n")
	// 实例池/转发:非 WS 清空 Connection(upstream keepalive 复用);address 单上游:非 WS 显式 close。
	if r.useUpstream {
		b.WriteString(indent + "    proxy_set_header Connection $connection_upgrade;\n")
	} else {
		b.WriteString(indent + "    proxy_set_header Connection $connection_upgrade_addr;\n")
	}
	if v := strings.ToLower(strings.TrimSpace(svc.ClientMaxBodySize)); v != "" {
		// 服务级最大请求体覆盖(http 块 client_max_body_size 的继承由 location 同名指令覆盖)。
		// 传输超时同步按服务级档位下发;SSE 免缓冲已有 3600s proxy_send_timeout 时不重复写。
		cbT, psT, sT := bodyTransferTimeouts(v)
		b.WriteString(indent + "    client_max_body_size " + v + ";\n")
		b.WriteString(indent + "    client_body_timeout " + cbT + ";\n")
		b.WriteString(indent + "    send_timeout " + sT + ";\n")
		if !svc.DisableBuffering {
			b.WriteString(indent + "    proxy_send_timeout " + psT + ";\n")
		}
	}
	if svc.DisableBuffering {
		b.WriteString(indent + "    proxy_buffering off;\n")
		b.WriteString(indent + "    proxy_read_timeout 3600s;\n")
		b.WriteString(indent + "    proxy_send_timeout 3600s;\n")
		b.WriteString(indent + "    proxy_hide_header X-Accel-Buffering;\n")
		b.WriteString(indent + "    add_header X-Accel-Buffering \"no\" always;\n")
	}
	b.WriteString(indent + "}\n")
}

// writeStaticLocation 输出静态托管 location:alias 指向网关容器内该服务的发布目录
// (<nginxStaticDir>/<服务ID>/current/,由「网关静态发布」部署节点落盘,current 软链
// 原子切换,nginx 按请求读盘即生效,无需 reload);try_files 兜底回退本站点 index.html
// (SPA 路由;末参是 URI,内部重定向回本 location 由 alias 命中文件)。发布目录不存在
// (尚未首发)时请求 404。
func writeStaticLocation(b *strings.Builder, indent string, svc RegisteredService) {
	loc := svc.DisplayPath()
	fallback := "/index.html"
	if loc != "/" {
		fallback = loc + "/index.html"
	}
	b.WriteString(indent + "location " + loc + " {\n")
	b.WriteString(indent + "    alias " + nginxStaticDir + "/" + svc.ID + "/current/;\n")
	b.WriteString(indent + "    index index.html;\n")
	b.WriteString(indent + "    try_files $uri " + fallback + ";\n")
	b.WriteString(indent + "}\n")
}

// escapeLocationRegex 把已白名单校验的 path 转为 rewrite 模式的字面量(仅 "." 等
// 正则元字符需转义;字符集经 servicePathRe 白名单,无注入面)。
func escapeLocationRegex(p string) string {
	var b strings.Builder
	for _, r := range p {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '/', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('\\')
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ngNameAlloc 按确定性顺序分配 nginx upstream/变量名:基础名重复时追加 _2/_3 去重
// (跨基域同名服务等场景;分配顺序由 (FQDN, path) 升序保证稳定)。
type ngNameAlloc struct {
	used map[string]int
}

func newNameAlloc() *ngNameAlloc { return &ngNameAlloc{used: make(map[string]int)} }

func (a *ngNameAlloc) alloc(base string) string {
	n := a.used[base]
	a.used[base] = n + 1
	if n == 0 {
		return base
	}
	return base + "_" + strconv.Itoa(n+1)
}

// nginxNameID 把「服务名 + 子路径」净化为 nginx upstream/变量名标识片段(保留
// [A-Za-z0-9_],其余字符映射为 _;如 web + /api → web_api,a-b + /api/v1 → a_b_api_v1)。
// path 的前导 / 由分隔符 _ 承担(不再叠加,免出双下划线);不同输入净化后可能撞名
// (如 /api/v1 与 /api_v1),由 ngNameAlloc 兜底去重。
func nginxNameID(name, path string) string {
	var b strings.Builder
	writeSanitized(&b, name)
	if path == "" {
		return b.String()
	}
	b.WriteByte('_')
	for i, r := range path {
		if i == 0 && r == '/' {
			continue // 前导 / 由上面的分隔符 _ 承担
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default: // '/' '-' '.' '~' 等 → _
			b.WriteByte('_')
		}
	}
	return b.String()
}

func writeSanitized(b *strings.Builder, s string) {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default: // '-' '/' '.' '~' 等 → _
			b.WriteByte('_')
		}
	}
}

// upstreamTarget 返回「上游:端口」渲染串(container=容器名,由 resolver 动态解析;address=HOST)。
// net.JoinHostPort:IPv6 上游地址自动加方括号;address 显式 scheme 前缀(https://host)只回显
// 在注释里,不能进 JoinHostPort(冒号会被当 IPv6 加方括号,渲染成 [https://host]:443)。
func upstreamTarget(svc RegisteredService) string {
	scheme, host := splitUpstreamScheme(svc.Upstream)
	target := net.JoinHostPort(host, strconv.Itoa(svc.UpstreamPort))
	if svc.UpstreamPath != "" {
		target += svc.UpstreamPath
	}
	if scheme != "" {
		return scheme + "://" + target
	}
	return target
}

// nginxVarName 返回该服务的 nginx 变量名($up_<name>,`-` 归一为 `_`;服务名字符集无 `_`,映射无碰撞)。
func nginxVarName(name string) string {
	return "$up_" + strings.ReplaceAll(name, "-", "_")
}

// ---------- 容器生命周期(照抄 ensureCaddy 手法) ----------

// ensureNginx 幂等地在网关主机上保证 nginx 容器就绪:建共享网络 + 起容器(若缺)。
// tcpPorts 是全部 enabled tcp 服务声明的监听端口:必须由容器对宿主发布(-p)才可达;Docker 端口
// 创建时固定,故既有容器缺端口(或 80/443 宿主端口设置变更)时,带「既有映射 ∪ 期望映射」重建。
// 另:容器自举脚本烧死在 docker run 参数里,版本标签与当前不符(旧版创建)时也重建,让新
// 自举脚本生效(配置/证书在具名卷,重建不丢;重建后 applyCaddyfile→applyNginxConf 同轮覆盖)。
// 镜像引用漂移(设置/环境变量换了镜像)同样重建:容器记录的 .Config.Image 与当前期望引用不符
// 时带新引用重建(run 内 best-effort pull 取新);同名可变 tag 的上游更新走 UpgradeGatewayImage
// (pull 后按镜像 ID 比对决定重建)。
func ensureNginx(ctx context.Context, tg target.Service, st *Settings, serverID string, tcpPorts []int, loopback bool) error {
	// 1) 共享网络(存在即跳过)。
	netInsp, err := tg.Exec(ctx, serverID, []string{"docker", "network", "inspect", st.Network})
	if err != nil {
		return err
	}
	if netInsp.ExitCode != 0 {
		res, cerr := tg.Exec(ctx, serverID, []string{"docker", "network", "create", st.Network})
		if cerr != nil {
			return cerr
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("%w:%s", ErrNginxStart, strings.TrimSpace(firstNonEmpty(res.Stderr, res.Stdout)))
		}
	}

	want := desiredPortBindings(st, serverID, tcpPorts, loopback)

	// 2) 容器存在:校验端口映射/自举版本/镜像引用是否与期望一致;任一不符 → 重建。
	insp, err := tg.Exec(ctx, serverID, []string{"docker", "inspect", st.ContainerName})
	if err != nil {
		return err
	}
	if insp.ExitCode == 0 {
		cur, perr := inspectPortMap(ctx, tg, st, serverID)
		if perr != nil {
			return perr
		}
		ver, verr := inspectBootstrapVer(ctx, tg, st, serverID)
		if verr != nil {
			return verr
		}
		img, ierr := inspectContainerImageRef(ctx, tg, st, serverID)
		if ierr != nil {
			return ierr
		}
		if portsMatch(cur, want) && ver == nginxBootstrapVer && img == nginxImageRef(st) {
			return nil
		}
		if rmRes, rmErr := tg.Exec(ctx, serverID, []string{"docker", "rm", "-f", st.ContainerName}); rmErr != nil {
			return rmErr
		} else if rmRes.ExitCode != 0 {
			return fmt.Errorf("%w:%s", ErrNginxStart, strings.TrimSpace(firstNonEmpty(rmRes.Stderr, rmRes.Stdout)))
		}
		return runNginxContainer(ctx, tg, st, serverID, mergePortMap(cur, want))
	}

	// 3) 全新部署:先探测宿主端口占用(避免与既有进程抢端口),冲突不强起。
	if busy, detail := hostPortsBusy(ctx, tg, st, serverID, want); busy {
		return fmt.Errorf("%w%s", ErrPortConflict, detail)
	}
	return runNginxContainer(ctx, tg, st, serverID, want)
}

// portBinding 是单条宿主端口发布:HostIP 空 = 全网卡(既有语义);127.0.0.1 = 回环绑定
// (本机网关共存模式专用,specs/local-node-roles.md 7.3 —— 入口 vhost 在宿主 nginx,
// 网关容器只对本机回环暴露,外网不可直达)。
type portBinding struct {
	HostIP   string
	HostPort int
}

// normalizeHostIP 归一「未指定」的两种形态(docker inspect 对 -p 80:80 返回 "",部分版本
// 返回 "0.0.0.0";两者同语义)。
func normalizeHostIP(ip string) string {
	if ip == "" || ip == "0.0.0.0" || ip == "::" {
		return ""
	}
	return ip
}

// desiredPortBindings 返回期望发布:80→HTTP、443→HTTPS + TCP 服务端口 p→p。
// 本机网关(serverID == __local__)且共存模式(loopback)时,80/443 改绑回环端口
// localHTTPPort/localHTTPSPort(校验保证与集群端口互异);TCP 服务端口恒全网卡 ——
// 入口 vhost 只接管 80/443 的域名流量,stream 端口仍需外部可达。
func desiredPortBindings(st *Settings, serverID string, tcpPorts []int, loopback bool) map[int]portBinding {
	http, https, ip := st.HTTPPort, st.HTTPSPort, ""
	if loopback && serverID == target.LocalHostID && st.LocalHTTPPort > 0 && st.LocalHTTPSPort > 0 {
		http, https, ip = st.LocalHTTPPort, st.LocalHTTPSPort, "127.0.0.1"
	}
	m := map[int]portBinding{
		80:  {HostIP: ip, HostPort: http},
		443: {HostIP: ip, HostPort: https},
	}
	for _, p := range tcpPorts {
		m[p] = portBinding{HostPort: p}
	}
	return m
}

// runNginxContainer 用给定发布映射起网关容器(array 不拼 shell)。
// --add-host host.docker.internal:host-gateway 让 address 类上游能反代到宿主机服务;
// 本机共存模式下 HostIP 非空的条目渲染为 ip:host:container(回环绑定)。
func runNginxContainer(ctx context.Context, tg target.Service, st *Settings, serverID string, ports map[int]portBinding) error {
	image := nginxImageRef(st)
	// best-effort pull(离线/已缓存场景交由 docker run 决断)。
	if _, perr := tg.Exec(ctx, serverID, []string{"docker", "pull", image}); perr != nil {
		return perr
	}
	runCmd := []string{
		"docker", "run", "-d",
		"--name", st.ContainerName,
		"--restart", "unless-stopped",
		"--network", st.Network,
		"--add-host", "host.docker.internal:host-gateway",
		"--label", nginxBootstrapLabel + "=" + nginxBootstrapVer,
	}
	// 端口按容器端口升序发布(渲染确定,便于诊断)。
	cports := make([]int, 0, len(ports))
	for cp := range ports {
		cports = append(cports, cp)
	}
	sort.Ints(cports)
	for _, cp := range cports {
		b := ports[cp]
		spec := strconv.Itoa(b.HostPort) + ":" + strconv.Itoa(cp)
		if ip := normalizeHostIP(b.HostIP); ip != "" {
			spec = ip + ":" + spec
		}
		runCmd = append(runCmd, "-p", spec)
	}
	runCmd = append(runCmd,
		"-v", st.VolumeName+":/etc/pipewright",
		// 静态托管:各网关主机 StaticRoot(同一路径约定)只读挂进容器,nginx alias 直接
		// 服务 <serviceID>/current/(发布侧软链切换,免 reload;宿主目录缺失时 Docker 自动建)。
		"-v", st.StaticRoot+":"+nginxStaticDir+":ro",
		image,
		"sh", "-c", nginxBootstrapScript,
	)
	res, err := tg.Exec(ctx, serverID, runCmd)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w:%s", ErrNginxStart, strings.TrimSpace(firstNonEmpty(res.Stderr, res.Stdout)))
	}
	return nil
}

// inspectPortMap 读网关容器已发布的「容器端口 → 宿主发布」(仅 tcp;含 HostIp —— 绑定地址
// 变化(全网卡 ↔ 回环)必须触发重建,specs/local-node-roles.md 7.1)。无容器/解析失败 → 空 map。
// HostIp 形态:docker 对 -p 80:80 返回 ""(部分版本 "0.0.0.0"),对 -p 127.0.0.1:8080:80 返回
// "127.0.0.1";IPv6 冒号会干扰按 ':' 切分,故用 '|' 分隔 ip 与 port。
func inspectPortMap(ctx context.Context, tg target.Service, st *Settings, serverID string) (map[int]portBinding, error) {
	res, err := tg.Exec(ctx, serverID, []string{
		"docker", "inspect", st.ContainerName,
		"--format", "{{range $p, $c := .HostConfig.PortBindings}}{{$p}}={{(index $c 0).HostIp}}|{{(index $c 0).HostPort}} {{end}}",
	})
	if err != nil {
		return nil, err
	}
	m := map[int]portBinding{}
	for _, tok := range strings.Fields(res.Stdout) {
		eq := strings.IndexByte(tok, '=')
		if eq <= 0 {
			continue
		}
		proto := tok[:eq] // 形如 "80/tcp"
		if !strings.HasSuffix(proto, "/tcp") {
			continue
		}
		cp, e1 := strconv.Atoi(strings.TrimSuffix(proto, "/tcp"))
		rest := tok[eq+1:]
		pipe := strings.LastIndexByte(rest, '|')
		if pipe < 0 {
			continue
		}
		hp, e2 := strconv.Atoi(rest[pipe+1:])
		if e1 == nil && e2 == nil {
			m[cp] = portBinding{HostIP: rest[:pipe], HostPort: hp}
		}
	}
	return m, nil
}

// inspectBootstrapVer 读网关容器的自举脚本版本标签(旧版创建的容器无标签 → "")。
func inspectBootstrapVer(ctx context.Context, tg target.Service, st *Settings, serverID string) (string, error) {
	res, err := tg.Exec(ctx, serverID, []string{
		"docker", "inspect", st.ContainerName,
		"--format", `{{index .Config.Labels "` + nginxBootstrapLabel + `"}}`,
	})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("%w:%s", ErrNginxStart, strings.TrimSpace(firstNonEmpty(res.Stderr, res.Stdout)))
	}
	return strings.TrimSpace(res.Stdout), nil
}

// inspectContainerImageRef 读网关容器创建时的镜像引用(.Config.Image;供镜像漂移重建判定)。
func inspectContainerImageRef(ctx context.Context, tg target.Service, st *Settings, serverID string) (string, error) {
	res, err := tg.Exec(ctx, serverID, []string{
		"docker", "inspect", st.ContainerName,
		"--format", "{{.Config.Image}}",
	})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("%w:%s", ErrNginxStart, strings.TrimSpace(firstNonEmpty(res.Stderr, res.Stdout)))
	}
	return strings.TrimSpace(res.Stdout), nil
}

// portsMatch 报告既有发布是否与期望完全一致(容器端口集合 + 各自宿主端口 + 绑定地址;
// HostIp 经 normalizeHostIP 归一 —— "" 与 "0.0.0.0" 同语义)。
func portsMatch(cur, want map[int]portBinding) bool {
	if len(cur) != len(want) {
		return false
	}
	for cp, wb := range want {
		cb, ok := cur[cp]
		if !ok {
			return false
		}
		if cb.HostPort != wb.HostPort || normalizeHostIP(cb.HostIP) != normalizeHostIP(wb.HostIP) {
			return false
		}
	}
	return true
}

// mergePortMap 期望发布优先,叠加既有发布中期望未覆盖的容器端口(保守保留用户既有发布)。
func mergePortMap(cur, want map[int]portBinding) map[int]portBinding {
	out := make(map[int]portBinding, len(cur)+len(want))
	for cp, b := range cur {
		out[cp] = b
	}
	for cp, b := range want {
		out[cp] = b
	}
	return out
}

// nginxContainerStatus 是网关容器探测结果(GatewayStatus 的容器部分)。
type nginxContainerStatus struct {
	Installed bool
	Running   bool
	Image     string
	Ports     string
	Version   string
}

// inspectNginx 经 docker inspect 探测网关容器:不存在 → Installed:false(非错误);
// 仅 target 层传输错误才返回 error。端口摘要 best-effort(失败给 "")。
func inspectNginx(ctx context.Context, tg target.Service, st *Settings, serverID string) (*nginxContainerStatus, error) {
	out := &nginxContainerStatus{}
	insp, err := tg.Exec(ctx, serverID, []string{
		"docker", "inspect", st.ContainerName,
		"--format", "{{.State.Running}}|{{.Config.Image}}",
	})
	if err != nil {
		return nil, err
	}
	if insp.ExitCode != 0 {
		return out, nil
	}
	out.Installed = true
	line := strings.TrimSpace(insp.Stdout)
	if i := strings.IndexByte(line, '|'); i >= 0 {
		out.Running = strings.EqualFold(strings.TrimSpace(line[:i]), "true")
		out.Image = strings.TrimSpace(line[i+1:])
	}
	out.Ports = inspectNginxPorts(ctx, tg, st, serverID)
	out.Version = inspectNginxVersion(ctx, tg, st, serverID)
	return out, nil
}

// inspectNginxVersion best-effort 读容器内 nginx 二进制版本(如 "1.27.4";失败给 "")。
// nginx -v 把版本打到 stderr;容器未运行/无 nginx 二进制时 exec 非零,静默降级。
func inspectNginxVersion(ctx context.Context, tg target.Service, st *Settings, serverID string) string {
	res, err := tg.Exec(ctx, serverID, []string{"docker", "exec", st.ContainerName, "nginx", "-v"})
	if err != nil || res.ExitCode != 0 {
		return ""
	}
	if m := nginxVersionRe.FindStringSubmatch(res.Stderr + res.Stdout); m != nil {
		return m[1]
	}
	return ""
}

// inspectNginxPorts best-effort 读网关容器发布端口摘要(如 "80,443,3306")。
func inspectNginxPorts(ctx context.Context, tg target.Service, st *Settings, serverID string) string {
	res, err := tg.Exec(ctx, serverID, []string{
		"docker", "inspect", st.ContainerName,
		"--format", "{{json .NetworkSettings.Ports}}",
	})
	if err != nil || res == nil || res.ExitCode != 0 {
		return ""
	}
	var ports map[string]any
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &ports); jerr != nil {
		return ""
	}
	seen := map[string]struct{}{}
	nums := make([]int, 0, len(ports))
	for k := range ports {
		p := k
		if i := strings.IndexByte(p, '/'); i >= 0 {
			p = p[:i]
		}
		n, cerr := strconv.Atoi(p)
		if cerr != nil {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		nums = append(nums, n)
	}
	if len(nums) == 0 {
		return ""
	}
	sort.Ints(nums)
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ",")
}

// NginxConfFile 是网关容器内的一份配置文件内容(主配置或其引用文件)。
type NginxConfFile struct {
	Path    string `json:"path"` // 容器内绝对路径
	Content string `json:"content"`
	Error   string `json:"error,omitempty"` // 单文件读取失败原因(best-effort,不阻断其余文件)
}

// nginxConfRefRe 从 nginx.conf 文本提取 include 引用的文件路径。含 glob 通配符的
// include(如 conf.d/*.conf)无法 cat,由调用方跳过。ssl_certificate / ssl_certificate_key
// 不提取:证书(尤其私钥)内容不该经查看配置接口下发到界面。
var nginxConfRefRe = regexp.MustCompile(`(?m)\binclude\s+([^;]+);`)

// stripNginxComments 逐行去掉 # 注释(nginx 中 # 起至行尾均为注释),防注释里的指令样
// 文本(如头部说明「由下方 include 引用」)被当成真实引用提取。
func stripNginxComments(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// nginxConfRefs 提取主配置里 include 的非通配文件路径(去注释后匹配,保持出现顺序)。
func nginxConfRefs(main string) []string {
	var refs []string
	for _, m := range nginxConfRefRe.FindAllStringSubmatch(stripNginxComments(main), -1) {
		p := strings.TrimSpace(m[1])
		if p == "" || strings.ContainsAny(p, "*?[") {
			continue
		}
		refs = append(refs, p)
	}
	return refs
}

// readNginxConfFiles 读取网关容器内实际生效的 nginx.conf 及其引用文件。主配置读取失败
// (容器未部署/配置缺失)整体报错;引用文件逐个 best-effort,单个失败只记 Error 字段。
func readNginxConfFiles(ctx context.Context, tg target.Service, st *Settings, serverID string) ([]NginxConfFile, error) {
	main, err := execCatFile(ctx, tg, st, serverID, nginxConfPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrConfRead, err)
	}
	files := []NginxConfFile{{Path: nginxConfPath, Content: main}}
	seen := map[string]struct{}{nginxConfPath: {}}
	for _, p := range nginxConfRefs(main) {
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		f := NginxConfFile{Path: p}
		if content, cerr := execCatFile(ctx, tg, st, serverID, p); cerr != nil {
			f.Error = cerr.Error()
		} else {
			f.Content = content
		}
		files = append(files, f)
	}
	return files, nil
}

// execCatFile 经 docker exec cat 读容器内单个文件。传输失败或 cat 非零(不存在/权限)都转为人读错误。
func execCatFile(ctx context.Context, tg target.Service, st *Settings, serverID, path string) (string, error) {
	res, err := tg.Exec(ctx, serverID, []string{"docker", "exec", st.ContainerName, "cat", path})
	if err != nil {
		return "", err
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(firstNonEmpty(res.Stderr, res.Stdout))
		if msg == "" {
			msg = "cat 退出码 " + strconv.Itoa(res.ExitCode)
		}
		return "", fmt.Errorf("%s", msg)
	}
	return res.Stdout, nil
}

// removeNginx 停止并删除网关容器(保留具名卷:证书/配置持久)。幂等:容器已不存在视为成功。
func removeNginx(ctx context.Context, tg target.Service, st *Settings, serverID string) error {
	if _, err := tg.Exec(ctx, serverID, []string{"docker", "stop", st.ContainerName}); err != nil {
		return err
	}
	if _, err := tg.Exec(ctx, serverID, []string{"docker", "rm", st.ContainerName}); err != nil {
		return err
	}
	return nil
}

// hostPortsBusy 探测网关主机上期望发布的宿主端口是否被占用(生效端口集:本机共存模式
// 查回环端口,其余查集群端口 —— specs/local-node-roles.md 7.3)。best-effort:探测失败不阻断。
func hostPortsBusy(ctx context.Context, tg target.Service, st *Settings, serverID string, want map[int]portBinding) (bool, string) {
	res, err := tg.Exec(ctx, serverID, []string{"ss", "-ltn"})
	if err != nil || res == nil || res.ExitCode != 0 {
		return false, ""
	}
	seen := make(map[int]bool, len(want))
	var ports []int
	for _, b := range want {
		if !seen[b.HostPort] {
			seen[b.HostPort] = true
			ports = append(ports, b.HostPort)
		}
	}
	sort.Ints(ports)
	var hit []string
	for _, p := range ports {
		if strings.Contains(res.Stdout, ":"+strconv.Itoa(p)+" ") {
			hit = append(hit, strconv.Itoa(p))
		}
	}
	if len(hit) == 0 {
		return false, ""
	}
	return true, "(" + strings.Join(hit, "、") + " 已被占用)"
}

// connectUpstream 把上游容器接入共享网络,使 nginx 能按容器名解析它(幂等容忍 already)。
func connectUpstream(ctx context.Context, tg target.Service, st *Settings, serverID, container string) error {
	res, err := tg.Exec(ctx, serverID, []string{"docker", "network", "connect", st.Network, container})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		msg := strings.ToLower(firstNonEmpty(res.Stderr, res.Stdout))
		if strings.Contains(msg, "already") {
			return nil
		}
		return fmt.Errorf("%w:%s", ErrUpstreamConnect, strings.TrimSpace(firstNonEmpty(res.Stderr, res.Stdout)))
	}
	return nil
}

// ---------- 证书下发 ----------

// sha256sumLineRe 匹配 sha256sum 文本模式的一行输出(哈希 + 两个空格 + 路径;二进制模式为
// 「哈希 + 空格 + *路径」,不认);不合的行直接忽略。
var sha256sumLineRe = regexp.MustCompile(`^([0-9a-fA-F]{64})  (\S+)$`)

// parseSha256Sum 解析 sha256sum 输出为「路径 → 哈希(小写 hex)」。容器内文件缺失时
// sha256sum 整体非零退出、仍输出其余文件的哈希,故调用方不看退出码:没读出哈希的路径
// 一律按「内容未知」处理。
func parseSha256Sum(out string) map[string]string {
	hashes := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		m := sha256sumLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m != nil {
			hashes[m[2]] = strings.ToLower(m[1])
		}
	}
	return hashes
}

// remoteCertHashes 用一条 sha256sum 读回网关容器内各证书文件的当前内容哈希(路径 → hex)。
// 镜像无 sha256sum 等命令级失败同样返回空表(退出码不判),由调用方退回全量下发;
// 仅传输失败返回错误(后续下发命令同样会失败)。
func remoteCertHashes(ctx context.Context, tg target.Service, st *Settings, serverID string, paths []string) (map[string]string, error) {
	res, err := tg.Exec(ctx, serverID, append([]string{"docker", "exec", st.ContainerName, "sha256sum"}, paths...))
	if err != nil {
		return nil, err
	}
	return parseSha256Sum(res.Stdout), nil
}

// contentSHA256 返回内容哈希的小写 hex(与容器内 sha256sum 输出同口径)。
func contentSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// certTmpDirRe 校验 mktemp -d 回显的私有临时目录:格式不符即报错,绝不把私钥写到来历不明的路径。
var certTmpDirRe = regexp.MustCompile(`^/tmp/pipewright-sr-cert\.[A-Za-z0-9]{3,32}$`)

// deployCerts 把基域证书落进网关容器卷。每轮 apply:
//
//	先清掉 /tmp 下的证书临时产物(旧版明文落盘、从不清理的 pipewright-sr-cert-<域名>-*.pem,
//	及异常退出残留的私有目录;best-effort)
//	→ 读回容器内现有文件的内容哈希(每台网关一条 sha256sum),只给**内容有变**的基域走下发
//	  (mkdir + docker cp + chmod);未变的不落宿主临时文件、不 docker cp。容器刚建、文件缺失
//	  或哈希读不出一律视为有变(全量下发)—— 比对只是省命令的捷径,不会让证书漏发
//	→ 需要下发时,证书/私钥只落在 mktemp -d 建的 0700 私有目录里,拷进容器后立即删除:
//	  宿主上不留私钥明文。
//
// 容器内私钥落 0600。解密仅在进程内进行,绝不日志/回库。
func (s *service) deployCerts(ctx context.Context, st *Settings, serverID string, domains []Domain) error {
	// 历史临时产物清理:须先于本轮私有目录的创建(清理模式同样匹配私有目录)。
	_, _ = s.tg.Exec(ctx, serverID, []string{"find", "-H", "/tmp", "-maxdepth", "1", "-name", certTmpLegacyGlob, "-exec", "rm", "-rf", "{}", "+"})

	paths := make([]string, 0, len(domains)*2)
	for _, d := range domains {
		if d.HasCert {
			paths = append(paths, nginxCertsDir+"/"+d.BaseDomain+"/fullchain.pem", nginxCertsDir+"/"+d.BaseDomain+"/privkey.pem")
		}
	}
	if len(paths) == 0 {
		return nil
	}
	remote, herr := remoteCertHashes(ctx, s.tg, st, serverID, paths)
	if herr != nil {
		return herr
	}
	// 私有临时目录到首个有变的基域才建(本轮无需下发时不建,省两条命令)。
	var tmpDir string
	// 私有目录用完即删:挂独立预算,不随 ctx 取消而跳过(半途超时也不能把私钥留在宿主)。
	// 删除失败不影响已完成的下发 —— 目录是 0700,下一轮 apply 的清理会兜底。
	defer func() {
		if tmpDir == "" {
			return
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), certTmpCleanupTimeout)
		defer cancel()
		_, _ = s.tg.Exec(cctx, serverID, []string{"rm", "-rf", tmpDir})
	}()
	for _, d := range domains {
		if !d.HasCert {
			continue
		}
		sealedCert, sealedKey, ok, err := s.store.getCertSealed(ctx, d.ID)
		if err != nil || !ok {
			continue
		}
		certPEM, uerr := s.vault.OpenSecret(sealedCert)
		if uerr != nil {
			return uerr
		}
		keyPEM, uerr := s.vault.OpenSecret(sealedKey)
		if uerr != nil {
			return uerr
		}
		dir := nginxCertsDir + "/" + d.BaseDomain
		if remote[dir+"/fullchain.pem"] == contentSHA256(certPEM) && remote[dir+"/privkey.pem"] == contentSHA256(keyPEM) {
			continue // 容器内已是同一份证书与私钥。
		}
		if tmpDir == "" {
			if tmpDir, err = s.makeCertTmpDir(ctx, serverID); err != nil {
				return err
			}
		}
		if _, err := s.tg.Exec(ctx, serverID, []string{"docker", "exec", st.ContainerName, "mkdir", "-p", dir}); err != nil {
			return err
		}
		if err := s.cpToContainer(ctx, st, serverID, certPEM, tmpDir+"/fullchain.pem", dir+"/fullchain.pem"); err != nil {
			return err
		}
		if err := s.cpToContainer(ctx, st, serverID, keyPEM, tmpDir+"/privkey.pem", dir+"/privkey.pem"); err != nil {
			return err
		}
		// 私钥收紧权限(best-effort)。
		_, _ = s.tg.Exec(ctx, serverID, []string{"docker", "exec", st.ContainerName, "chmod", "600", dir + "/privkey.pem"})
	}
	return nil
}

// makeCertTmpDir 在网关主机上建证书私有临时目录(mktemp -d:0700、目录名随机)。
func (s *service) makeCertTmpDir(ctx context.Context, serverID string) (string, error) {
	res, err := s.tg.Exec(ctx, serverID, []string{"mktemp", "-d", certTmpDirTmpl})
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(res.Stdout)
	if res.ExitCode != 0 || !certTmpDirRe.MatchString(dir) {
		return "", fmt.Errorf("%w: 创建证书私有临时目录失败:%s", ErrApply, strings.TrimSpace(firstNonEmpty(res.Stderr, res.Stdout)))
	}
	return dir, nil
}

// cpToContainer:Upload 到宿主私有临时目录内的 tmpPath → docker cp 进容器目标路径(与
// applyCaddyfile 同手法)。
func (s *service) cpToContainer(ctx context.Context, st *Settings, serverID string, content []byte, tmpPath, containerPath string) error {
	if err := s.tg.Upload(ctx, serverID, bytes.NewReader(content), tmpPath); err != nil {
		return err
	}
	res, err := s.tg.Exec(ctx, serverID, []string{"docker", "cp", tmpPath, st.ContainerName + ":" + containerPath})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w:%s", ErrApply, strings.TrimSpace(firstNonEmpty(res.Stderr, res.Stdout)))
	}
	return nil
}

// ---------- 配置下发 ----------

// applyNginxConf 把渲染产物(主配置 + conf.d/ 每服务文件)下发并热加载:
//
//	宿主与容器各建中转目录 /tmp/pipewright-nginx-stage(先测后换的沙箱)
//	→ 全部产物 Upload 到宿主中转、docker cp 进容器中转(容器看不到宿主文件系统,必须先
//	  拷入):live 正式主配置 + test 沙箱主配置两份逐个拷(test 的 include 指向中转 conf.d,
//	  使 nginx -t 校验的就是**本轮新文件**);conf.d/ 整目录一次拷完 —— 命令数不随服务数增长
//	→ docker exec nginx -t -c <中转>/nginx.test.conf(校验失败不动活配置)
//	→ 全量替换卷内 conf.d(先清后写,防已删服务残留旧文件被误加载;同样整目录一次拷入)
//	  → 主配置覆盖
//	→ docker exec nginx -s reload(master 优雅热加载)→ best-effort 清理中转。
//
// live / test 是同一输入的两次渲染,仅 include 目录不同(live 用 nginxConfDir,test 用
// 中转 conf.d);Files 内容完全一致,只需落盘一份。
func applyNginxConf(ctx context.Context, tg target.Service, st *Settings, serverID string, live, test *nginxConfRender) error {
	uploads := []struct{ path, content string }{
		{nginxStageDir + "/nginx.conf", live.Main},
		{nginxStageDir + "/nginx.test.conf", test.Main},
	}
	for _, f := range live.Files {
		uploads = append(uploads, struct{ path, content string }{nginxStageDir + "/conf.d/" + f.Name, f.Content})
	}

	// 0) 宿主中转目录重建(Upload 不建目录,须显式 mkdir)。
	if err := execOK(ctx, tg, serverID, []string{"rm", "-rf", nginxStageDir}); err != nil {
		return err
	}
	if err := execOK(ctx, tg, serverID, []string{"mkdir", "-p", nginxStageDir + "/conf.d"}); err != nil {
		return err
	}
	for _, u := range uploads {
		if err := tg.Upload(ctx, serverID, strings.NewReader(u.content), u.path); err != nil {
			return err
		}
	}

	// 1) 容器中转目录重建 + 全部产物拷入:两份主配置逐个拷,conf.d/ 整目录一次拷入
	//    (docker cp 源路径以 /. 结尾 = 只拷目录内容;无服务文件时不必拷)。
	if err := execOK(ctx, tg, serverID, []string{"docker", "exec", st.ContainerName, "rm", "-rf", nginxStageDir}); err != nil {
		return err
	}
	if err := execOK(ctx, tg, serverID, []string{"docker", "exec", st.ContainerName, "mkdir", "-p", nginxStageDir + "/conf.d"}); err != nil {
		return err
	}
	for _, name := range []string{"nginx.conf", "nginx.test.conf"} {
		if err := dockerCpOK(ctx, tg, serverID, nginxStageDir+"/"+name, st.ContainerName+":"+nginxStageDir+"/"+name); err != nil {
			return err
		}
	}
	if len(live.Files) > 0 {
		if err := dockerCpOK(ctx, tg, serverID, nginxStageDir+"/conf.d/.", st.ContainerName+":"+nginxStageDir+"/conf.d"); err != nil {
			return err
		}
	}

	// 2) 先测后换:校验沙箱副本(失败即回,活配置未动)。
	val, err := tg.Exec(ctx, serverID, []string{"docker", "exec", st.ContainerName, "nginx", "-t", "-c", nginxStageDir + "/nginx.test.conf"})
	if err != nil {
		return err
	}
	if val.ExitCode != 0 {
		return fmt.Errorf("%w: nginx -t 校验失败:%s", ErrApply, strings.TrimSpace(firstNonEmpty(val.Stderr, val.Stdout)))
	}

	// 3) 全量替换正式 conf.d(先清后建:已删服务的旧文件不再残留)→ 整目录一次落位。
	if err := execOK(ctx, tg, serverID, []string{"docker", "exec", st.ContainerName, "rm", "-rf", nginxConfDir}); err != nil {
		return err
	}
	if err := execOK(ctx, tg, serverID, []string{"docker", "exec", st.ContainerName, "mkdir", "-p", nginxConfDir}); err != nil {
		return err
	}
	if len(live.Files) > 0 {
		if err := dockerCpOK(ctx, tg, serverID, nginxStageDir+"/conf.d/.", st.ContainerName+":"+nginxConfDir); err != nil {
			return err
		}
	}
	// 4) 主配置覆盖到卷内正式路径并热加载(最后换主配置:conf.d 先行就位)。
	if err := dockerCpOK(ctx, tg, serverID, nginxStageDir+"/nginx.conf", st.ContainerName+":"+nginxConfPath); err != nil {
		return err
	}
	rl, err := tg.Exec(ctx, serverID, []string{"docker", "exec", st.ContainerName, "nginx", "-s", "reload"})
	if err != nil {
		return err
	}
	if rl.ExitCode != 0 {
		return fmt.Errorf("%w:%s", ErrApply, strings.TrimSpace(firstNonEmpty(rl.Stderr, rl.Stdout)))
	}

	// 5) best-effort 清理中转(失败不影响交付结果)。
	_, _ = tg.Exec(ctx, serverID, []string{"docker", "exec", st.ContainerName, "rm", "-rf", nginxStageDir})
	_, _ = tg.Exec(ctx, serverID, []string{"rm", "-rf", nginxStageDir})
	return nil
}

// execOK 执行远端命令,非零退出码转人话错误(ErrApply)。
func execOK(ctx context.Context, tg target.Service, serverID string, cmd []string) error {
	res, err := tg.Exec(ctx, serverID, cmd)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w:%s", ErrApply, strings.TrimSpace(firstNonEmpty(res.Stderr, res.Stdout)))
	}
	return nil
}

// dockerCpOK 把宿主文件或目录拷进容器(路径均为平台自管理常量,无用户输入)。
func dockerCpOK(ctx context.Context, tg target.Service, serverID, hostPath, containerPath string) error {
	res, err := tg.Exec(ctx, serverID, []string{"docker", "cp", hostPath, containerPath})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%w:%s", ErrApply, strings.TrimSpace(firstNonEmpty(res.Stderr, res.Stdout)))
	}
	return nil
}

// nginxImageRef 返回网关镜像:设置里的 image 优先,PIPEWRIGHT_NGINX_IMAGE 次之,默认 stable-alpine。
// 全部经字符集白名单校验(防注入 docker flag)。
func nginxImageRef(st *Settings) string {
	if st.Image != "" && nginxImageRefRe.MatchString(st.Image) {
		return st.Image
	}
	if v := strings.TrimSpace(os.Getenv(nginxImageEnv)); v != "" && nginxImageRefRe.MatchString(v) {
		return v
	}
	return defaultNginxImage
}

// firstNonEmpty 返回首个非空白字符串。
func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
