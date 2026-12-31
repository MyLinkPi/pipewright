// Package certmgmt 是「证书管理」的领域层:统一管理平台全部 TLS 证书的生命周期 ——
// acme.sh 自动签发(DNS-01)/ 手动导入,到期监控 + 平台后台调度自动续期,并同步下发到
// 服务注册网关(nginx)供其 443 server 块使用。
//
// 与既有体系的关系:
//   - 取代 internal/proxy(Caddy)内置的 ACME 签发:Caddy 反代整体下线,签发能力收拢到本包。
//   - 补齐 internal/servicereg 的证书短板:网关本身不做 ACME,基域证书改由本包签发后经
//     CertSink(servicereg.UploadCert)同步,nginx.conf 渲染与 reload 复用既有收敛管道。
//
// acme.sh 运行形态:控制机本地脚本(无容器/无镜像链/不依赖网关配置)—— fork 最小集
// go:embed 进平台二进制,首次使用时释放到本地 acme home(DB 同级 acme/)直接运行;
// 平台是唯一续期驱动(单一控制面,无 cron)。证书由平台读回、密文入库,再经 CertSink
// 下发网关(网关未配置不影响签发)。详见 acmesh.go 头注释。
//
// 设计纪律(与 proxy/servicereg 一致):
//   - acme.sh 经 os/exec 以参数数组在控制机本地调用(AC-SEC-02 不拼 shell);域名/CA/
//     密钥类型均已领域层白名单校验,DNS 凭据经进程环境变量传递 ——
//     凭据绝不进命令行/日志/回库/回 API。
//   - 证书 PEM 经 vault SealSecret 加密存 BLOB(与 servicereg 同手法),DB 为权威副本,
//     网关卷丢失也能重新下发。
//   - 签发/续期异步执行(ACME + DNS 传播耗时不可控),状态机 pending → issued|failed,
//     status_detail 永远给人话。
package certmgmt

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/target"
)

// source / validation / status 枚举(DB 存小写字串)。
const (
	// SourceACME 表示由平台集成的 acme.sh 签发(可续期)。
	SourceACME = "acme"
	// SourceManual 表示用户导入的现成证书(不可自动续期,可重新下发或上传新证书原位替换)。
	SourceManual = "manual"

	// ValidationDNS 表示 DNS-01 挑战(需绑 DNS 提供商;支持泛域名)。
	ValidationDNS = "dns"
	// ValidationManual 表示导入(无 ACME 挑战)。
	ValidationManual = "manual"

	// StatusPending 表示签发/续期/下发进行中。
	StatusPending = "pending"
	// StatusIssued 表示证书就绪(密文可用)。
	StatusIssued = "issued"
	// StatusFailed 表示最近一次签发/续期失败(status_detail 有人话原因)。
	StatusFailed = "failed"
)

// CA 枚举(创建时可选;渲染为 acme.sh --server 的完整目录 URL,常量无注入面)。
const (
	// CALetsEncrypt 是 Let's Encrypt(默认)。
	CALetsEncrypt = "letsencrypt"
	// CAZeroSSL 是 ZeroSSL。
	CAZeroSSL = "zerossl"
	// CABuyPass 是 BuyPass。
	CABuyPass = "buypass"
)

// caServerURL 把 CA 枚举映射为 ACME 目录 URL(acme.sh --server 直接吃完整 URL,最稳)。
var caServerURL = map[string]string{
	CALetsEncrypt: "https://acme-v02.api.letsencrypt.org/directory",
	CAZeroSSL:     "https://acme.zerossl.com/v2/DV90",
	CABuyPass:     "https://api.buypass.com/acme/directory",
}

// 密钥类型枚举(acme.sh --keylength 直通)。
const (
	KeyTypeEC256   = "ec-256"
	KeyTypeEC384   = "ec-384"
	KeyTypeRSA2048 = "rsa-2048"
	KeyTypeRSA3072 = "rsa-3072"
	KeyTypeRSA4096 = "rsa-4096"
)

// 领域错误(httpapi 层映射状态码;错误体绝不含敏感信息)。
var (
	// ErrNotFound 表示证书不存在。
	ErrNotFound = errors.New("certmgmt: certificate not found")
	// ErrDomainTaken 表示该主域名已有证书(primary_domain 唯一)。
	ErrDomainTaken = errors.New("certmgmt: primary domain already has a certificate")
	// ErrInvalidDomain 表示主域名格式非法(非 FQDN / 非法通配符)。
	ErrInvalidDomain = errors.New("certmgmt: invalid domain")
	// ErrNoDNSProvider 表示 ACME 签发必须绑定 DNS 提供商(仅支持 DNS-01)。
	ErrNoDNSProvider = errors.New("certmgmt: ACME 签发必须绑定 DNS 提供商(DNS-01)")
	// ErrInvalidDNSProvider 表示引用的 DNS 提供商不存在 / 类型非法 / 凭据不可用。
	ErrInvalidDNSProvider = errors.New("certmgmt: invalid dns provider reference")
	// ErrZoneUncovered 表示某域名不在所绑 DNS 提供商托管的任何根区下。
	ErrZoneUncovered = errors.New("certmgmt: domain not covered by any zone of the bound dns provider")
	// ErrInvalidCA 表示 CA 枚举非法。
	ErrInvalidCA = errors.New("certmgmt: invalid ca")
	// ErrInvalidKeyType 表示密钥类型枚举非法。
	ErrInvalidKeyType = errors.New("certmgmt: invalid key type")
	// ErrTooManyDomains 表示 SAN 数超上限。
	ErrTooManyDomains = errors.New("certmgmt: too many domains")
	// ErrInvalidCert 表示导入的 PEM 非法或证书/私钥不配对。
	ErrInvalidCert = errors.New("certmgmt: invalid certificate or key")
	// ErrNotManual 表示非导入证书(acme 签发)试图手动上传替换。
	ErrNotManual = errors.New("certmgmt: only manually imported certificates can be replaced by upload")
	// ErrNotACME 表示非 acme.sh 签发证书试图追加域名升级(导入证书请上传含所需域名的新证书)。
	ErrNotACME = errors.New("certmgmt: only acme.sh issued certificates support adding domains")
	// ErrNoNewDomains 表示追加域名列表整形后为空(全部与现有域名重复或空白)。
	ErrNoNewDomains = errors.New("certmgmt: no new domains to add")
	// ErrBusy 表示该证书已有签发/续期在进行中。
	ErrBusy = errors.New("certmgmt: operation already in progress")
	// ErrCertInUse 表示证书正被平台 HTTPS 使用(删除前须先在设置中更换或关闭)。
	ErrCertInUse = errors.New("certmgmt: certificate is in use")
	// ErrAcmeshStart 表示 acme.sh 脚本集在控制机本地的安装/依赖校验失败。
	ErrAcmeshStart = errors.New("certmgmt: 安装 acme.sh 签发引擎失败")
	// ErrIssue 表示 acme.sh 签发/续期执行失败(附 stderr 人话摘要)。
	ErrIssue = errors.New("certmgmt: acme.sh 执行失败")
	// ErrReadBack 表示签发成功但证书文件读回/校验失败。
	ErrReadBack = errors.New("certmgmt: 证书文件读取失败")
)

// maxDomains 是单张证书 SAN 上限(含主域)。
const maxDomains = 32

// maxPEMBytes 是单段 PEM 的大小上限(与 servicereg 一致)。
const maxPEMBytes = 64 * 1024

// maxProviderLen 是导入证书供应商展示名(写入 ca 列)的最大字符数,对齐 certificates.ca VARCHAR(32)。
const maxProviderLen = 32

// opTimeout 是单次签发/续期的总超时(ACME + DNS 传播等待)。
const opTimeout = 10 * time.Minute

// Certificate 是一张证书的领域模型(冻结契约;JSON 形状在 httpapi DTO)。
type Certificate struct {
	ID            string
	PrimaryDomain string    // acme.sh 的证书主键(-d 第一域);导入证书 = 首个 SAN
	Domains       []string  // 全量 SAN(含主域,小写去重)
	Source        string    // acme | manual
	CA            string    // acme: letsencrypt | zerossl | buypass;manual: 证书供应商(叶子 Issuer,展示用)
	Validation    string    // dns | manual
	DNSProviderID string    // DNS-01 凭据来源(acme 必填)
	KeyType       string    // acme: 平台密钥类型枚举;manual: 叶子公钥算法(展示用,如 ec-256 / rsa-2048)
	AutoRenew     bool      // 平台 Sweeper 是否自动续期(仅 acme 有意义)
	Status        string    // pending | issued | failed
	StatusDetail  string    // 人话:进行中说明 / 失败原因 / 下发提示
	HasPEM        bool      // 密文对是否就绪(issued 恒 true)
	Subject       string    // 叶子 Subject 摘要
	Issuer        string    // 签发机构 CN
	NotBefore     time.Time // 叶子有效期起
	NotAfter      time.Time // 叶子有效期止(到期监控/续期窗口依据)
	LastIssuedAt  time.Time // 最近一次签发/续期成功时间
	LastAttemptAt time.Time // 最近一次尝试时间(Sweeper 失败退避依据)
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// EngineStatus 是签发引擎(控制机本地的 acme.sh 脚本集)的探测快照。
type EngineStatus struct {
	Installed bool   // acme.sh 脚本集是否已释放到本地 home
	Ready     bool   // 运行期依赖(sh + curl + openssl)是否就绪
	Version   string // acme.sh 版本串(best-effort,如 v3.1.1)
}

// CreateInput 是创建 ACME 证书的入参。
type CreateInput struct {
	PrimaryDomain string   // 主域名(FQDN 或 *.FQDN)
	Domains       []string // 附加 SAN(可含通配符;自动并入主域、去重)
	DNSProviderID string   // 必填:DNS-01 凭据来源
	CA            string   // letsencrypt(默认)| zerossl | buypass
	KeyType       string   // ec-256(默认)| ec-384 | rsa-2048 | rsa-3072 | rsa-4096
	AutoRenew     bool     // 默认开
}

// ImportInput 是手动导入证书的入参(PEM 全文;cert/key 须配对)。
type ImportInput struct {
	CertPEM string
	KeyPEM  string
}

// CredentialsResolver 抽象「按 DNS 提供商 id 取 (类型, API ID, Secret 明文) + 根区清单」
// (与既有 proxy.DNSResolver 同形;由 main.go 用 dnsprovider 适配注入,避免包环)。
// Secret 仅在生成一次性签发脚本时进程内使用,绝不日志/回库/回 API。
type CredentialsResolver interface {
	// Resolve 返回 providerType(cloudflare|dnspod|alidns)与凭据 (API ID, Secret 明文)。
	// 提供商不存在 → ok=false。
	Resolve(ctx context.Context, providerID string) (providerType, apiID, secret string, ok bool, err error)
	// ProviderType 仅返回类型(校验引用存在/合法,不取凭据)。
	ProviderType(ctx context.Context, providerID string) (providerType string, ok bool, err error)
	// ProviderZones 返回该提供商托管的全部根域(域名覆盖校验用)。
	ProviderZones(ctx context.Context, providerID string) (baseDomains []string, ok bool, err error)
}

// BaseDomain 是 CertSink 暴露的网关基域引用。
type BaseDomain struct {
	ID         string
	BaseDomain string
}

// CertSink 抽象「把证书同步进服务注册网关」的能力(由 main.go 适配 servicereg.Service 注入;
// UploadCert 内部会落库 + 全量收敛 nginx + reload)。PEM 仅进程内传递,绝不过 HTTP。
type CertSink interface {
	// ListBaseDomains 返回网关全部已注册基域(判定证书 SAN 覆盖关系)。
	ListBaseDomains(ctx context.Context) ([]BaseDomain, error)
	// UploadCert 把证书写入某基域(落库 + apply 网关)。
	UploadCert(ctx context.Context, domainID, certPEM, keyPEM string) error
	// CurrentCertPEM 返回某基域当前证书 PEM 明文(删除证书时比对归属;无证书 ok=false)。
	CurrentCertPEM(ctx context.Context, domainID string) (certPEM string, ok bool, err error)
	// ClearCert 清空某基域证书(回退 HTTP-only 并 apply)。
	ClearCert(ctx context.Context, domainID string) error
}

// SecretSealer 抽象 vault 的密封能力(与 servicereg.SecretSealer 同形)。
type SecretSealer interface {
	SealSecret(plaintext []byte) ([]byte, error)
	OpenSecret(sealed []byte) ([]byte, error)
}

// PlatformHTTPS 抽象「平台 HTTPS(宿主 nginx)的证书联动」能力(由 main.go 适配
// platformhttps.Service 注入):续期/重下发后联动重新落盘证书 + reload;删除证书前拦截占用。
type PlatformHTTPS interface {
	// UsesCert 报告平台 HTTPS 是否正在使用该证书。
	UsesCert(ctx context.Context, certID string) (bool, error)
	// RedeployCert 证书更新后联动重下发(未引用该证书时 no-op)。
	RedeployCert(ctx context.Context, certID string) error
}

// Service 定义证书管理领域对外接口(冻结契约;httpapi 消费)。
type Service interface {
	// List 返回全部证书(创建时间倒序)。
	List(ctx context.Context) ([]Certificate, error)
	// Get 读取单张证书;不存在 → ErrNotFound。
	Get(ctx context.Context, id string) (*Certificate, error)
	// Create 校验入参 → 落库(pending)→ 异步签发,立即返回。
	Create(ctx context.Context, in CreateInput) (*Certificate, error)
	// Import 校验并解析 PEM → 密文落库(issued)→ 同步网关(失败不丢证书,记入 detail)。
	Import(ctx context.Context, in ImportInput) (*Certificate, error)
	// Replace 用新 PEM 原位替换导入证书(仅 manual;证书 id 不变):校验配对 → 新密文落库
	// (域名随新证书;原主域仍被覆盖则保持不变)→ 联动下发网关/平台 HTTPS/部署目标,并清空
	// 不再覆盖且仍持旧证书的基域。非 manual → ErrNotManual;主域冲突 → ErrDomainTaken。
	Replace(ctx context.Context, id string, in ImportInput) (*Certificate, error)
	// Renew 立即续期(acme:--force 重签;keyType 非空且与现值不同 → 先切换加密算法再
	// 全新签发;manual:按密文重新下发网关,同步执行,keyType 忽略),异步执行,立即返回。
	Renew(ctx context.Context, id, keyType string) (*Certificate, error)
	// AddDomains 给既有 acme 证书追加附加域名(单域名 → 双域名升级;id 与既有引用不变):
	// 校验(格式/根区覆盖/SAN 上限/去重)→ 落库合并后的目标域名集 → 异步按新 SAN 集全新
	// 签发并原位替换。非 acme → ErrNotACME;追加列表整形后为空 → ErrNoNewDomains。
	AddDomains(ctx context.Context, id string, addDomains []string) (*Certificate, error)
	// Delete 删除证书(acme 先 acme.sh --remove 停续期;正被某基域使用(内容一致)则清空该基域)。
	Delete(ctx context.Context, id string) error
	// SetAutoRenew 开/关自动续期。
	SetAutoRenew(ctx context.Context, id string, on bool) (*Certificate, error)
	// EngineStatus 探测本地 acme.sh 引擎(脚本就位/依赖就绪/版本;纯本地探测)。
	EngineStatus(ctx context.Context) (*EngineStatus, error)
	// DeployEngine 显式安装本地签发引擎脚本集(无需先建证书)。
	DeployEngine(ctx context.Context) (*EngineStatus, error)
	// OpenCertPEM 进程内解密返回证书/私钥 PEM 明文(供平台 HTTPS 下发到宿主 nginx;
	// PEM 仅进程内传递,绝不过 HTTP)。证书不存在 → ErrNotFound;密文缺失/解密失败 → 人读错误。
	OpenCertPEM(ctx context.Context, id string) (certPEM, keyPEM string, err error)
	// SweepOnce 到期自动续期一轮(Sweeper 调度入口;返回本轮触发的续期数)。
	SweepOnce(ctx context.Context) (int, error)
	// BackfillFromServiceReg 启动期一次性迁移:先清掉历史版本误搬出的冻结副本(已被库内
	// 证书覆盖的回填行),再把库内无覆盖的存量孤儿证书从 service_reg_domains 幂等回填进
	// certificates(老数据在证书管理页可见)。返回回填条数。
	BackfillFromServiceReg(ctx context.Context) (int, error)
}

// service 是 store + target + vault (+ resolver/gateway/sink/phttps 注入) 支撑的 Service 实现。
type service struct {
	store   *Store
	tg      target.Service
	vault   SecretSealer
	dns     CredentialsResolver
	sink    CertSink
	home    string // 本地 acme home(空 → homeDir() 兜底:env / "acme")
	phttps  PlatformHTTPS
	certdep PlatformHTTPS // 证书部署目标联动器(certdeploy.Service;nil = 无部署目标能力)

	mu       sync.Mutex
	inflight map[string]struct{} // 正在签发/续期的证书 id(防重入)
}

// New 构造 Service。resolver/gateway/sink 经 setter 晚绑(main.go 装配时注入适配器,
// 避免 import 环;nil 时对应能力优雅降级:ACME 创建报错、手动导入/列表照常)。
func New(db *sql.DB, tg target.Service, vault SecretSealer) Service {
	return &service{
		store:    NewStore(db),
		tg:       tg,
		vault:    vault,
		inflight: map[string]struct{}{},
	}
}

// SetCredentialsResolver 注入 DNS 提供商凭据解析器。
func (s *service) SetCredentialsResolver(r CredentialsResolver) { s.dns = r }

// SetHomeDir 注入本地 acme home 目录(生产装配传 DB 同级 acme/;不传则按 env/默认兜底)。
func (s *service) SetHomeDir(dir string) {
	if v := strings.TrimSpace(dir); v != "" {
		s.home = v
	}
}

// SetCertSink 注入网关证书同步器。
func (s *service) SetCertSink(cs CertSink) { s.sink = cs }

// SetPlatformHTTPS 注入平台 HTTPS(宿主 nginx)联动器(nil = 联动能力降级,证书本体不受影响)。
func (s *service) SetPlatformHTTPS(p PlatformHTTPS) { s.phttps = p }

// SetCertDeploys 注入证书部署目标联动器(nil = 无部署目标能力;签发/导入/续期后联动
// 重新部署、删除证书前占用拦截,均为 best-effort,不影响证书本体)。
func (s *service) SetCertDeploys(p PlatformHTTPS) { s.certdep = p }

func (s *service) logf(format string, args ...any) {
	log.Printf(format, args...)
}

// ---------- 查询 ----------

func (s *service) List(ctx context.Context) ([]Certificate, error) { return s.store.list(ctx) }

func (s *service) Get(ctx context.Context, id string) (*Certificate, error) {
	return s.store.get(ctx, id)
}

// ---------- 创建(ACME) ----------

func (s *service) Create(ctx context.Context, in CreateInput) (*Certificate, error) {
	in = normalizeCreate(in)
	if err := s.validateCreate(ctx, in); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	c := &Certificate{
		ID:            newID(),
		PrimaryDomain: in.PrimaryDomain,
		Domains:       append([]string{in.PrimaryDomain}, in.Domains...),
		Source:        SourceACME,
		CA:            in.CA,
		Validation:    ValidationDNS,
		DNSProviderID: in.DNSProviderID,
		KeyType:       in.KeyType,
		AutoRenew:     in.AutoRenew,
		Status:        StatusPending,
		StatusDetail:  "已排队,等待签发…",
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := s.store.insert(ctx, c); err != nil {
		return nil, err
	}
	s.runAsync(c.ID, "签发中…", func(ctx context.Context) error { return s.issueCert(ctx, c.ID) })
	return s.store.get(ctx, c.ID)
}

// ---------- 导入 ----------

func (s *service) Import(ctx context.Context, in ImportInput) (*Certificate, error) {
	if s.vault == nil {
		return nil, target.ErrVaultUnconfigured
	}
	certPEM, keyPEM, meta, primary, domains, err := parseImportPEM(in)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	c := &Certificate{
		ID:            newID(),
		PrimaryDomain: primary,
		Domains:       domains,
		Source:        SourceManual,
		CA:            meta.provider,
		Validation:    ValidationManual,
		KeyType:       meta.keyType,
		Status:        StatusIssued,
		Subject:       meta.subject,
		Issuer:        meta.issuer,
		NotBefore:     meta.notBefore,
		NotAfter:      meta.notAfter,
		LastIssuedAt:  now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	sealedCert, err := s.vault.SealSecret([]byte(certPEM))
	if err != nil {
		return nil, err
	}
	sealedKey, err := s.vault.SealSecret([]byte(keyPEM))
	if err != nil {
		return nil, err
	}
	if err := s.store.insertWithPEM(ctx, c, sealedCert, sealedKey); err != nil {
		return nil, err
	}
	s.syncLinked(ctx, c.ID)
	return s.store.get(ctx, c.ID)
}

// Replace 用新 PEM 原位替换导入证书:证书 id 与既有引用(平台 HTTPS / 部署目标等)不变。
// 同步网关失败不丢证书,只记提示(与 Import 一致)。
func (s *service) Replace(ctx context.Context, id string, in ImportInput) (*Certificate, error) {
	if s.vault == nil {
		return nil, target.ErrVaultUnconfigured
	}
	c, err := s.store.get(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.Source != SourceManual {
		return nil, ErrNotManual
	}
	if s.inflightHas(id) {
		return nil, ErrBusy
	}
	certPEM, keyPEM, meta, newPrimary, domains, err := parseImportPEM(in)
	if err != nil {
		return nil, err
	}
	// 原主域仍被新证书覆盖则保持不变:续期上传时 SAN 顺序变化不让行名跳动,也不撞主域唯一索引。
	primary := newPrimary
	for _, d := range domains {
		if d == c.PrimaryDomain {
			primary = c.PrimaryDomain
			break
		}
	}
	// 旧证书明文须在覆盖密文前取出,供替换后判断「不再覆盖的基域是否仍持旧证书」。
	oldPEM := s.storedCertPEM(ctx, id)
	sealedCert, err := s.vault.SealSecret([]byte(certPEM))
	if err != nil {
		return nil, err
	}
	sealedKey, err := s.vault.SealSecret([]byte(keyPEM))
	if err != nil {
		return nil, err
	}
	next := &Certificate{
		ID:            id,
		PrimaryDomain: primary,
		Domains:       domains,
		CA:            meta.provider,
		KeyType:       meta.keyType,
		Subject:       meta.subject,
		Issuer:        meta.issuer,
		NotBefore:     meta.notBefore,
		NotAfter:      meta.notAfter,
	}
	if err := s.store.updateWithPEM(ctx, next, sealedCert, sealedKey, "证书已更新"); err != nil {
		return nil, err
	}
	s.syncLinked(ctx, id)
	s.clearDomainsHolding(ctx, oldPEM, c.Domains, domains)
	return s.store.get(ctx, id)
}

// parseImportPEM 校验导入/替换入参的 PEM 形态与证书/私钥配对,返回规整后的 PEM 全文、
// 展示元数据、主域(首个 SAN,无 SAN 的极端老证书回退 CN)与 SAN 全集(含主域,小写去重)。
func parseImportPEM(in ImportInput) (certPEM, keyPEM string, meta certMeta, primary string, domains []string, err error) {
	certPEM = strings.TrimSpace(in.CertPEM)
	keyPEM = strings.TrimSpace(in.KeyPEM)
	if certPEM == "" || keyPEM == "" || len(certPEM) > maxPEMBytes || len(keyPEM) > maxPEMBytes {
		return "", "", certMeta{}, "", nil, ErrInvalidCert
	}
	leaf := validatePEMPair(certPEM, keyPEM)
	if leaf == nil {
		return "", "", certMeta{}, "", nil, ErrInvalidCert
	}
	meta = leafMeta(leaf)
	primary = strings.TrimSpace(leaf.Subject.CommonName)
	if len(leaf.DNSNames) > 0 {
		primary = leaf.DNSNames[0]
	}
	primary = strings.ToLower(primary)
	domains = lowerUnique(append([]string{primary}, leaf.DNSNames...))
	if primary == "" || len(domains) == 0 || len(domains) > maxDomains {
		return "", "", certMeta{}, "", nil, ErrInvalidCert
	}
	return certPEM, keyPEM, meta, primary, domains, nil
}

// syncLinked 密文落库后联动下发网关 / 平台 HTTPS(含其它引用该证书的本机组件)/ 部署目标。
// 全部 best-effort:失败不回滚证书本体,只把人话提示追加到 status_detail 供 UI 展示。
func (s *service) syncLinked(ctx context.Context, id string) {
	if hint := s.syncGateway(ctx, id); hint != "" {
		_ = s.store.appendStatusDetail(ctx, id, hint)
	}
	if hint := s.syncPlatformHTTPS(ctx, id); hint != "" {
		_ = s.store.appendStatusDetail(ctx, id, hint)
	}
	if hint := s.syncCertDeploys(ctx, id); hint != "" {
		_ = s.store.appendStatusDetail(ctx, id, hint)
	}
}

// ---------- 续期 / 重新下发 ----------

// Renew 立即触发:acme 证书 → 重签(keyType 非空且与现值不同 = 切换加密算法:把目标算法
// 落库,签发协程按「库内证书算法 ≠ 目标算法」全新签发;同值 = 普通续期);manual 证书 →
// 按库内密文重新下发网关(同步执行,keyType 无算法可切,忽略)。
func (s *service) Renew(ctx context.Context, id, keyType string) (*Certificate, error) {
	c, err := s.store.get(ctx, id)
	if err != nil {
		return nil, err
	}
	keyType = strings.ToLower(strings.TrimSpace(keyType))
	if keyType != "" && !validKeyType(keyType) {
		return nil, ErrInvalidKeyType
	}
	if c.Source != SourceACME {
		if hint := s.syncGateway(ctx, id); hint != "" {
			_ = s.store.setStatusDetail(ctx, id, hint)
			return nil, fmt.Errorf("%w:%s", ErrIssue, hint)
		}
		if hint := s.syncPlatformHTTPS(ctx, id); hint != "" {
			_ = s.store.appendStatusDetail(ctx, id, hint)
			return nil, fmt.Errorf("%w:%s", ErrIssue, hint)
		}
		if hint := s.syncCertDeploys(ctx, id); hint != "" {
			_ = s.store.appendStatusDetail(ctx, id, hint)
			return nil, fmt.Errorf("%w:%s", ErrIssue, hint)
		}
		_ = s.store.setStatusDetail(ctx, id, "已重新下发网关")
		return s.store.get(ctx, id)
	}
	if c.DNSProviderID == "" || s.dns == nil {
		return nil, ErrNoDNSProvider
	}
	issue := func(ctx context.Context) error {
		return s.issueCert(ctx, id) // issue/renew 同路径;签发还是续期由库内证书算法决定
	}
	if keyType != "" && keyType != c.KeyType {
		// 切换算法:先原子占位、占位成功后才落库目标算法 —— 被拒(ErrBusy)的请求绝不
		// 留下半截改动;落库失败则释放占位,不让证书卡成「进行中」。
		if !s.inflightAdd(id) {
			return nil, ErrBusy
		}
		if err := s.store.setKeyType(ctx, id, keyType); err != nil {
			s.inflightRemove(id)
			return nil, err
		}
		s.startAsync(id, "切换算法重新申请中…", issue)
		return s.store.get(ctx, id)
	}
	// runAsync 内 inflightAdd 原子占位:占位失败 = 已有签发/续期在进行中 → ErrBusy。
	if !s.runAsync(id, "续期中…", issue) {
		return nil, ErrBusy
	}
	return s.store.get(ctx, id)
}

// ---------- 追加域名(单域名 → 双域名升级) ----------

// AddDomains 给既有 acme 证书追加附加域名(单域名 → 双域名升级):证书 id 与既有引用
// (平台 HTTPS / 部署目标 / 基域)不变,主域不动。目标域名集落库后异步签发;签发协程按
// 「库内证书 SAN ≠ 目标域名集」全新签发(续期走的 acme home 里持久化的是旧域名配置,
// 追加了域名绝不能走续期)。签发失败则现有证书继续生效,之后的续期仍按该判定重试,直到
// 成功 —— 与切换加密算法同构。
func (s *service) AddDomains(ctx context.Context, id string, addDomains []string) (*Certificate, error) {
	c, err := s.store.get(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.Source != SourceACME {
		return nil, ErrNotACME
	}
	if c.DNSProviderID == "" || s.dns == nil {
		return nil, ErrNoDNSProvider
	}
	// 整形追加域名:小写去空白去重,剔除与现有 SAN(含主域)重复项。
	existing := make(map[string]struct{}, len(c.Domains)+len(addDomains))
	for _, d := range c.Domains {
		existing[d] = struct{}{}
	}
	add := make([]string, 0, len(addDomains))
	for _, d := range addDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" {
			continue
		}
		if _, dup := existing[d]; dup {
			continue
		}
		existing[d] = struct{}{}
		add = append(add, d)
	}
	if len(add) == 0 {
		return nil, ErrNoNewDomains
	}
	if len(c.Domains)+len(add) > maxDomains {
		return nil, ErrTooManyDomains
	}
	for _, d := range add {
		if err := validateDomainName(d); err != nil {
			return nil, err
		}
	}
	// DNS-01 挑战只对新增域名查根区覆盖(既有域名签发时已通过)。
	if err := s.validateZoneCoverage(ctx, c.DNSProviderID, add); err != nil {
		return nil, err
	}
	next := append(append([]string{}, c.Domains...), add...)
	// 原子占位 → 落库目标域名集 → 异步签发(同切换算法模式:被拒的请求绝不留下半截改动,
	// 落库失败则释放占位,不让证书卡成「进行中」)。
	if !s.inflightAdd(id) {
		return nil, ErrBusy
	}
	if err := s.store.setDomains(ctx, id, next); err != nil {
		s.inflightRemove(id)
		return nil, err
	}
	s.startAsync(id, "追加域名重新申请中…", func(ctx context.Context) error {
		return s.issueCert(ctx, id)
	})
	return s.store.get(ctx, id)
}

// ---------- 删除 / 自动续期开关 ----------

func (s *service) Delete(ctx context.Context, id string) error {
	c, err := s.store.get(ctx, id)
	if err != nil {
		return err
	}
	if s.inflightHas(id) {
		return ErrBusy
	}
	// 平台 HTTPS 正在使用该证书 → 拦截删除(避免平台自身 HTTPS 访问直接中断)。
	if s.phttps != nil {
		if used, uerr := s.phttps.UsesCert(ctx, id); uerr == nil && used {
			return fmt.Errorf("%w:平台 HTTPS 正在使用该证书,请先在「设置 → HTTPS 访问」中更换或关闭", ErrCertInUse)
		}
	}
	// 存在证书部署目标(远程机器)→ 拦截删除(避免悬挂部署物)。
	if s.certdep != nil {
		if used, uerr := s.certdep.UsesCert(ctx, id); uerr == nil && used {
			return fmt.Errorf("%w:该证书已配置部署目标,请先在「证书管理 → 部署」中删除对应部署目标", ErrCertInUse)
		}
	}
	// acme 证书:best-effort 从 acme.sh 续期清单移除(不向 CA revoke,避免误删不可逆)。
	if c.Source == SourceACME && c.Status == StatusIssued {
		s.removeFromAcmesh(c)
	}
	// 正被某基域使用(基域当前证书内容 == 本证书)→ 清空该基域并回退 HTTP-only。
	s.clearOwningDomains(ctx, c)
	return s.store.delete(ctx, id)
}

func (s *service) SetAutoRenew(ctx context.Context, id string, on bool) (*Certificate, error) {
	if _, err := s.store.get(ctx, id); err != nil {
		return nil, err
	}
	if err := s.store.setAutoRenew(ctx, id, on); err != nil {
		return nil, err
	}
	return s.store.get(ctx, id)
}

// ---------- 引擎 ----------

func (s *service) EngineStatus(ctx context.Context) (*EngineStatus, error) {
	return s.inspectEngine()
}

func (s *service) DeployEngine(ctx context.Context) (*EngineStatus, error) {
	if err := s.ensureEngine(); err != nil {
		return nil, err
	}
	return s.inspectEngine()
}

// OpenCertPEM 进程内解密返回证书/私钥 PEM(平台 HTTPS 下发到宿主 nginx 用;绝不过 HTTP)。
func (s *service) OpenCertPEM(ctx context.Context, id string) (string, string, error) {
	if s.vault == nil {
		return "", "", target.ErrVaultUnconfigured
	}
	sealedCert, sealedKey, ok, err := s.store.getSealed(ctx, id)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", ErrNotFound
	}
	certPEM, err := s.vault.OpenSecret(sealedCert)
	if err != nil {
		return "", "", fmt.Errorf("%w:证书解密失败", ErrReadBack)
	}
	keyPEM, err := s.vault.OpenSecret(sealedKey)
	if err != nil {
		return "", "", fmt.Errorf("%w:私钥解密失败", ErrReadBack)
	}
	return string(certPEM), string(keyPEM), nil
}

// ---------- 异步执行骨架 ----------

// runAsync 是签发/续期的异步壳:同步占位 in-flight 锁(占位成功才异步执行),结果(人话)回写状态机。
// 返回 false = 该证书已有操作进行中(调用方据此报 ErrBusy / 跳过),不再起 goroutine。
func (s *service) runAsync(id, phase string, fn func(ctx context.Context) error) bool {
	if !s.inflightAdd(id) {
		return false
	}
	s.startAsync(id, phase, fn)
	return true
}

// startAsync 在已持有 in-flight 锁(inflightAdd 成功)的前提下启动异步协程,协程退出时
// 释放锁。供「占位与落库必须原子」的调用方(切换算法)先 inflightAdd 再自行写库后使用。
func (s *service) startAsync(id, phase string, fn func(ctx context.Context) error) {
	go func() {
		defer s.inflightRemove(id)
		_ = s.store.markAttempt(context.Background(), id, phase)
		ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
		defer cancel()
		if err := fn(ctx); err != nil {
			detail := truncate(err.Error(), 2000)
			_ = s.store.markFailed(context.Background(), id, detail)
			s.logf("[certmgmt] 证书 %s 失败:%s", id, detail)
		}
	}()
}

// issueCert 是签发/续期的主编排:凭据 → 引擎 → acme.sh → 读回入库(ingestIssued)→ 同步网关。
func (s *service) issueCert(ctx context.Context, id string) error {
	c, err := s.store.get(ctx, id)
	if err != nil {
		return err
	}
	if s.vault == nil {
		return target.ErrVaultUnconfigured
	}
	// 库内证书实况(算法 + SAN;has=false = 尚无证书):与库列目标值不一致 = 本次是切换
	// 加密算法或追加域名(升级双域名),全新签发。
	prev := s.storedFacts(ctx, id)
	pt, apiID, secret, ok, err := s.dns.Resolve(ctx, c.DNSProviderID)
	if err != nil {
		return switchFail(prev, c, err)
	}
	if !ok || secret == "" {
		return switchFail(prev, c, fmt.Errorf("%w:DNS 提供商不可用或凭据缺失", ErrInvalidDNSProvider))
	}

	// 安装/校验本地引擎(嵌入脚本缺失则释放,依赖缺失报人话错误)。
	if err := s.ensureEngine(); err != nil {
		return switchFail(prev, c, err)
	}

	// 签发/续期同路径:凭据经进程环境变量传递,绝不进命令行/日志。
	if err := s.runIssue(ctx, c, prev, dnsAPIName(pt), dnsEnvFor(pt, apiID, secret)); err != nil {
		return switchFail(prev, c, err)
	}
	return s.ingestIssued(ctx, c, prev)
}

// ingestIssued 读回本地签发产物并入库:校验配对/算法/域名集 → 密文落库(issued)→ 同步
// 网关 / 平台 HTTPS / 部署目标。prev 是本次执行前库内证书的实况(算法 + SAN;has=false =
// 此前无证书):与目标值不一致 = 本次是切换加密算法或追加域名(升级双域名)。
func (s *service) ingestIssued(ctx context.Context, c *Certificate, prev storedFacts) error {
	certPEM, keyPEM, err := s.readBackCert(c.PrimaryDomain, c.KeyType)
	if err != nil {
		return switchFail(prev, c, err)
	}
	leaf := validatePEMPair(certPEM, keyPEM)
	if leaf == nil {
		return switchFail(prev, c, fmt.Errorf("%w:acme.sh 产物校验失败(证书/私钥不配对)", ErrReadBack))
	}
	// 读回的证书必须就是目标算法:目录选错时读回的可能是另一种算法的旧证书,绝不当成
	// 新签发入库(否则 key_type 与实际证书不符,后续续期会沿错误目录续下去)。
	if got := keyTypeOfLeaf(leaf); got != c.KeyType {
		return switchFail(prev, c, fmt.Errorf("%w:acme.sh 产物算法与目标不符(目标 %s,实际 %s)",
			ErrReadBack, c.KeyType, keyTypeOrUnknown(got)))
	}
	// 读回的证书必须就是目标域名集:残留旧产物(同算法、旧 SAN)时上方算法校验拦不住,
	// 绝不当成新签发入库(否则 domains 列与实际证书不符,升级双域名会假成功)。
	if got := lowerUnique(leaf.DNSNames); !sameDomainSet(got, c.Domains) {
		return switchFail(prev, c, fmt.Errorf("%w:acme.sh 产物域名与目标不符(目标 %s)",
			ErrReadBack, strings.Join(c.Domains, ",")))
	}
	meta := leafMeta(leaf)
	sealedCert, err := s.vault.SealSecret([]byte(certPEM))
	if err != nil {
		return switchFail(prev, c, err)
	}
	sealedKey, err := s.vault.SealSecret([]byte(keyPEM))
	if err != nil {
		return switchFail(prev, c, err)
	}
	detail := "签发成功"
	added := subtractDomains(c.Domains, prev.domains)
	switch {
	case prev.keyType != "" && prev.keyType != c.KeyType:
		detail = fmt.Sprintf("已切换加密算法(%s → %s)并重新签发", prev.keyType, c.KeyType)
	case prev.has && len(added) > 0:
		detail = fmt.Sprintf("已追加域名(%s)并重新签发", strings.Join(added, "、"))
	case !c.LastIssuedAt.IsZero():
		detail = "续期成功"
	}
	if err := s.store.markIssued(ctx, c.ID, sealedCert, sealedKey, meta, detail); err != nil {
		return switchFail(prev, c, err)
	}
	// 同步网关 best-effort:失败不回滚签发结果,记入 detail 供 UI 提示。
	if hint := s.syncGateway(ctx, c.ID); hint != "" {
		_ = s.store.appendStatusDetail(ctx, c.ID, hint)
	}
	// 平台 HTTPS(宿主 nginx)联动下发,同样 best-effort。
	if hint := s.syncPlatformHTTPS(ctx, c.ID); hint != "" {
		_ = s.store.appendStatusDetail(ctx, c.ID, hint)
	}
	// 证书部署目标(远程机器)联动下发,同样 best-effort(续期后自动部署的核心路径)。
	if hint := s.syncCertDeploys(ctx, c.ID); hint != "" {
		_ = s.store.appendStatusDetail(ctx, c.ID, hint)
	}
	return nil
}

// switchFail 给「原位变更」(切换加密算法 / 追加域名升级双域名)过程中的失败包一层人话:
// 现有证书仍在生效(非变更场景原样返回)。
func switchFail(prev storedFacts, c *Certificate, err error) error {
	switch {
	case prev.keyType != "" && prev.keyType != c.KeyType:
		return fmt.Errorf("切换加密算法(%s → %s)未成功,现有证书继续生效:%w", prev.keyType, c.KeyType, err)
	case prev.has && len(subtractDomains(c.Domains, prev.domains)) > 0:
		return fmt.Errorf("追加域名未成功,现有证书继续生效:%w", err)
	}
	return err
}

// syncGateway 把证书下发给所有被覆盖的网关基域(解密 → sink.UploadCert,其内部 apply+reload)。
// 返回非空串 = 有人话提示(未下发/部分失败);空串 = 全部成功或无可同步目标。
func (s *service) syncGateway(ctx context.Context, id string) string {
	if s.vault == nil {
		return "下发提示:凭据保险库未配置,证书已入库但未下发"
	}
	c, err := s.store.get(ctx, id)
	if err != nil || !c.HasPEM {
		return ""
	}
	if s.sink == nil {
		return "下发提示:网关未接入,证书已入库但未下发"
	}
	sealedCert, sealedKey, ok, err := s.store.getSealed(ctx, id)
	if err != nil || !ok {
		return "下发提示:证书密文缺失,未下发"
	}
	certPEM, err := s.vault.OpenSecret(sealedCert)
	if err != nil {
		return "下发提示:证书解密失败,未下发"
	}
	keyPEM, err := s.vault.OpenSecret(sealedKey)
	if err != nil {
		return "下发提示:私钥解密失败,未下发"
	}
	bases, err := s.coveredBaseDomains(ctx, c.Domains)
	if err != nil || len(bases) == 0 {
		return "" // 没有被覆盖的基域:无事可做,不算失败
	}
	var failed []string
	for _, b := range bases {
		if uerr := s.sink.UploadCert(ctx, b.ID, string(certPEM), string(keyPEM)); uerr != nil {
			failed = append(failed, b.BaseDomain+"("+truncate(uerr.Error(), 120)+")")
		}
	}
	if len(failed) > 0 {
		return "下发提示:部分基域下发失败 → " + strings.Join(failed, "、")
	}
	return ""
}

// SyncAllToSink 把证书库中全部已有证书重推给网关(覆盖判定与单张同步一致:SAN 精确等于
// 基域,或其泛域名 SAN 覆盖基域)。证书推送本只发生在证书事件(签发/导入/续期/刷新)时,
// 后建的网关基域拿不到既有证书 —— 由 servicereg 新建基域后经钩子调用本方法反向拉一次,
// 免手动刷新。未覆盖任何基域的证书为 no-op;凭据保险库/网关未接入时直接返回(无可下发)。
func (s *service) SyncAllToSink(ctx context.Context) error {
	if s.vault == nil || s.sink == nil {
		return nil
	}
	certs, err := s.store.list(ctx)
	if err != nil {
		return err
	}
	var failed []string
	for i := range certs {
		if hint := s.syncGateway(ctx, certs[i].ID); hint != "" {
			failed = append(failed, hint)
		}
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, "; "))
	}
	return nil
}

// syncPlatformHTTPS 把证书联动下发给平台 HTTPS(宿主 nginx):未接入/未引用该证书时 no-op。
// 返回非空串 = 人话提示(重下发失败)。
func (s *service) syncPlatformHTTPS(ctx context.Context, id string) string {
	if s.phttps == nil {
		return ""
	}
	if err := s.phttps.RedeployCert(ctx, id); err != nil {
		return "下发提示:平台 HTTPS 证书同步失败 → " + truncate(err.Error(), 300)
	}
	return ""
}

// syncCertDeploys 把证书联动重新部署到全部部署目标(远程机器):未接入/无启用目标时
// no-op。返回非空串 = 人话提示(部分目标失败;各目标明细已落 cert_deploys.status_detail)。
func (s *service) syncCertDeploys(ctx context.Context, id string) string {
	if s.certdep == nil {
		return ""
	}
	if err := s.certdep.RedeployCert(ctx, id); err != nil {
		return "下发提示:证书部署目标同步失败 → " + truncate(err.Error(), 300)
	}
	return ""
}

// coveredBaseDomains 返回证书 SAN 覆盖的网关基域(基域 == 某 SAN,或被某通配符 SAN 覆盖;
// 一张含 *.efg.com + efg.com 的证书即覆盖基域 efg.com)。
func (s *service) coveredBaseDomains(ctx context.Context, domains []string) ([]BaseDomain, error) {
	if s.sink == nil {
		return nil, nil
	}
	bases, err := s.sink.ListBaseDomains(ctx)
	if err != nil {
		return nil, err
	}
	var out []BaseDomain
	for _, b := range bases {
		if domainCoversAny(domains, b.BaseDomain) {
			out = append(out, b)
		}
	}
	return out, nil
}

// domainCoversAny 报告证书 SAN 集是否覆盖 base:某 SAN 精确等于 base,或某通配符 SAN 的
// 基域等于 base(nginx 按基域共用一张证书,SAN a.efg.com 这种部分覆盖不认,宁缺毋滥)。
func domainCoversAny(sans []string, base string) bool {
	for _, san := range sans {
		if san == base {
			return true
		}
		if strings.HasPrefix(san, "*.") && strings.TrimPrefix(san, "*.") == base {
			return true
		}
	}
	return false
}

// sameDomainSet 报告两个域名集是否为同一集合(顺序无关;双方均为空集视为相同)。
func sameDomainSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]struct{}, len(a))
	for _, d := range a {
		seen[d] = struct{}{}
	}
	for _, d := range b {
		if _, ok := seen[d]; !ok {
			return false
		}
	}
	return true
}

// subtractDomains 返回 a 中不在 b 里的域名(保序;追加域名场景求「本次新增的域名」)。
func subtractDomains(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	seen := make(map[string]struct{}, len(b))
	for _, d := range b {
		seen[d] = struct{}{}
	}
	out := make([]string, 0, len(a))
	for _, d := range a {
		if _, ok := seen[d]; !ok {
			out = append(out, d)
		}
	}
	return out
}

// clearOwningDomains 删除证书时,清空所有「当前证书内容 == 本证书」的基域(best-effort)。
func (s *service) clearOwningDomains(ctx context.Context, c *Certificate) {
	if !c.HasPEM {
		return
	}
	s.clearDomainsHolding(ctx, s.storedCertPEM(ctx, c.ID), c.Domains, nil)
}

// storedCertPEM 进程内解密返回库内证书明文(只解证书,不碰私钥);无密文/解密失败返回空串。
// 删除与替换都要拿「旧证书内容」与网关当前证书比对,故共用此读取。
func (s *service) storedCertPEM(ctx context.Context, id string) string {
	if s.vault == nil {
		return ""
	}
	sealedCert, _, ok, err := s.store.getSealed(ctx, id)
	if err != nil || !ok {
		return ""
	}
	plain, uerr := s.vault.OpenSecret(sealedCert)
	if uerr != nil {
		return ""
	}
	return string(plain)
}

// clearDomainsHolding 清空「被 candidates 覆盖、不被 keep 覆盖,且网关当前证书内容 == ownPEM」
// 的基域(best-effort)。删除证书时 keep 传 nil;替换证书时传新 SAN,避免清掉新证书仍覆盖的基域。
func (s *service) clearDomainsHolding(ctx context.Context, ownPEM string, candidates, keep []string) {
	if s.vault == nil || s.sink == nil || ownPEM == "" {
		return
	}
	bases, err := s.coveredBaseDomains(ctx, candidates)
	if err != nil {
		return
	}
	for _, b := range bases {
		if domainCoversAny(keep, b.BaseDomain) {
			continue // 新证书仍覆盖该基域:同步环节已推新证书,不清
		}
		cur, has, err := s.sink.CurrentCertPEM(ctx, b.ID)
		if err != nil || !has || cur != ownPEM {
			continue // 基域证书已被用户另行替换:不动
		}
		if cerr := s.sink.ClearCert(ctx, b.ID); cerr != nil {
			s.logf("[certmgmt] 清空基域 %s 证书失败:%v", b.BaseDomain, cerr)
		}
	}
}

// ---------- SweepOnce(到期自动续期) ----------

// sweepRenewWindow 是自动续期窗口(到期前 N 天);sweepRetryAfter 是失败退避(距上次尝试)。
const (
	sweepRenewWindow = 30 * 24 * time.Hour
	sweepRetryAfter  = 24 * time.Hour
)

// SweepOnce 扫描全部证书,对「acme + 自动续期 + 进入 30 天窗口 + 非进行中 + 距上次尝试 >24h」
// 的证书触发异步续期。返回触发的数量。
func (s *service) SweepOnce(ctx context.Context) (int, error) {
	certs, err := s.store.list(ctx)
	if err != nil {
		return 0, err
	}
	now := time.Now()
	n := 0
	for _, c := range certs {
		if c.Source != SourceACME || !c.AutoRenew || c.Status == StatusPending {
			continue
		}
		if c.NotAfter.IsZero() || now.Add(sweepRenewWindow).Before(c.NotAfter) {
			continue // 未进续期窗口
		}
		if !c.LastAttemptAt.IsZero() && now.Sub(c.LastAttemptAt) < sweepRetryAfter {
			continue // 失败退避:24h 内不重试(LE 有速率限制)
		}
		// runAsync 同步占位 in-flight 锁:占位失败 = 进行中,跳过本轮。
		if !s.runAsync(c.ID, "到期自动续期中…", func(ctx context.Context) error {
			return s.issueCert(ctx, c.ID)
		}) {
			continue
		}
		n++
		s.logf("[certmgmt] 证书 %s(%s)距到期不足 %.0f 天,自动续期", c.ID, c.PrimaryDomain, sweepRenewWindow.Hours()/24)
	}
	return n, nil
}

// BackfillFromServiceReg 幂等回填 servicereg 存量孤儿证书(source=manual;失败仅记日志不阻断
// 启动)。先清理历史版本回填出的冻结副本,再回填 —— 顺序保证清掉的副本不会被再次搬回来。
// 回填后顺手为存量导入证书补齐供应商/算法元数据(老版本导入时未解析)。
func (s *service) BackfillFromServiceReg(ctx context.Context) (int, error) {
	s.cleanupBackfillCopies(ctx)
	n, err := s.store.BackfillFromServiceReg(ctx)
	if err != nil {
		return n, err
	}
	if m := s.refreshManualMeta(ctx); m > 0 {
		s.logf("[certmgmt] 已为 %d 张导入证书补齐供应商/算法信息", m)
	}
	return n, nil
}

// refreshManualMeta 为存量导入证书补齐缺失的供应商(ca)与算法(key_type):解密库内证书,
// 从叶子 Issuer/公钥重新解析落库。幂等;单行失败跳过不阻断启动。
func (s *service) refreshManualMeta(ctx context.Context) int {
	if s.vault == nil {
		return 0
	}
	certs, err := s.store.list(ctx)
	if err != nil {
		s.logf("[certmgmt] 导入证书元数据补齐跳过(列证书失败):%v", err)
		return 0
	}
	n := 0
	for i := range certs {
		c := certs[i]
		if c.Source != SourceManual || (c.CA != "" && c.KeyType != "") {
			continue
		}
		sealed, _, ok, err := s.store.getSealed(ctx, c.ID)
		if err != nil || !ok {
			continue
		}
		certPEM, err := s.vault.OpenSecret(sealed)
		if err != nil {
			continue
		}
		leaf := leafFromPEM(string(certPEM))
		if leaf == nil {
			continue
		}
		meta := leafMeta(leaf)
		ca, keyType := meta.provider, meta.keyType
		if ca == "" {
			ca = c.CA
		}
		if keyType == "" {
			keyType = c.KeyType
		}
		if ca == c.CA && keyType == c.KeyType {
			continue
		}
		if err := s.store.setManualMeta(ctx, c.ID, ca, keyType); err != nil {
			continue
		}
		n++
	}
	return n
}

// cleanupBackfillCopies 删除历史版本回填产生的冻结副本行(status_detail 带回填标记,且
// primary_domain 已被证书库其它证书覆盖 —— 真身是库内可续期证书,副本只会在列表里误导并过期)。
// 刻意走 store 级删除而非 service.Delete:副本 SAN 与基域精确相等,Delete 的 clearOwningDomains
// 会按「内容相同 + SAN 覆盖」误判基域由副本持有,把网关仍在用的同步证书清回 HTTP-only。
// 平台 HTTPS 正在引用的行跳过,留给用户先在设置里解绑。
func (s *service) cleanupBackfillCopies(ctx context.Context) {
	certs, err := s.store.list(ctx)
	if err != nil {
		s.logf("[certmgmt] 回填副本清理跳过(列证书失败):%v", err)
		return
	}
	for i := range certs {
		cp := &certs[i]
		if cp.StatusDetail != backfillDetail && cp.StatusDetail != backfillDetailOld {
			continue
		}
		covered := false
		for j := range certs {
			if certs[j].ID == cp.ID {
				continue
			}
			if domainCoversAny(append(certs[j].Domains, certs[j].PrimaryDomain), cp.PrimaryDomain) {
				covered = true
				break
			}
		}
		if !covered {
			continue
		}
		if s.phttps != nil {
			if used, uerr := s.phttps.UsesCert(ctx, cp.ID); uerr == nil && used {
				continue
			}
		}
		if s.certdep != nil {
			if used, uerr := s.certdep.UsesCert(ctx, cp.ID); uerr == nil && used {
				continue
			}
		}
		if err := s.store.delete(ctx, cp.ID); err != nil {
			continue
		}
		s.logf("[certmgmt] 已清理历史回填副本 %s(库内已有覆盖证书)", cp.PrimaryDomain)
	}
}

// ---------- in-flight 锁 ----------

func (s *service) inflightAdd(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.inflight[id]; busy {
		return false
	}
	s.inflight[id] = struct{}{}
	return true
}

func (s *service) inflightRemove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inflight, id)
}

func (s *service) inflightHas(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, busy := s.inflight[id]
	return busy
}

// ---------- 校验 ----------

// domainRe 校验 FQDN(与 proxy/servicereg 同规则:每段字母数字/连字符,顶级域 ≥2 字母)。
var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// wildcardDomainRe 校验通配符域名 `*.<FQDN>`(仅最左一级通配)。
var wildcardDomainRe = regexp.MustCompile(`^\*\.([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

func newID() string { return "cert-" + uuid.NewString() }

// validKeyType 报告密钥类型枚举是否合法(创建与切换算法重新申请共用)。
func validKeyType(keyType string) bool {
	switch keyType {
	case KeyTypeEC256, KeyTypeEC384, KeyTypeRSA2048, KeyTypeRSA3072, KeyTypeRSA4096:
		return true
	}
	return false
}

// normalizeCreate 整形创建入参:小写去空白、附加域名去重(剔除主域)、CA/密钥类型补默认。
func normalizeCreate(in CreateInput) CreateInput {
	in.PrimaryDomain = strings.ToLower(strings.TrimSpace(in.PrimaryDomain))
	in.DNSProviderID = strings.TrimSpace(in.DNSProviderID)
	in.CA = strings.ToLower(strings.TrimSpace(in.CA))
	in.KeyType = strings.ToLower(strings.TrimSpace(in.KeyType))
	if in.CA == "" {
		in.CA = CALetsEncrypt
	}
	if in.KeyType == "" {
		in.KeyType = KeyTypeEC256
	}
	doms := make([]string, 0, len(in.Domains))
	for _, d := range in.Domains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == "" || d == in.PrimaryDomain {
			continue
		}
		dup := false
		for _, x := range doms {
			if x == d {
				dup = true
				break
			}
		}
		if !dup {
			doms = append(doms, d)
		}
	}
	in.Domains = doms
	return in
}

func (s *service) validateCreate(ctx context.Context, in CreateInput) error {
	in = normalizeCreate(in) // 容忍调用方未归一化(测试/内部复用),Create 路径双归一幂等
	if err := validateDomainName(in.PrimaryDomain); err != nil {
		return err
	}
	if len(in.Domains) > maxDomains-1 {
		return ErrTooManyDomains
	}
	for _, d := range in.Domains {
		if err := validateDomainName(d); err != nil {
			return err
		}
	}
	if _, ok := caServerURL[in.CA]; !ok {
		return ErrInvalidCA
	}
	if !validKeyType(in.KeyType) {
		return ErrInvalidKeyType
	}
	// DNS-01 必备:提供商存在 + 类型合法 + 每个域名都落在其托管的根区下
	// (TXT 记录要建在权威区里,通配符/普通域一视同仁)。
	if in.DNSProviderID == "" {
		return ErrNoDNSProvider
	}
	if s.dns == nil {
		return ErrInvalidDNSProvider
	}
	pt, ok, err := s.dns.ProviderType(ctx, in.DNSProviderID)
	if err != nil {
		return err
	}
	if !ok || dnsAPIName(pt) == "" {
		return ErrInvalidDNSProvider
	}
	return s.validateZoneCoverage(ctx, in.DNSProviderID, append([]string{in.PrimaryDomain}, in.Domains...))
}

// validateZoneCoverage 校验每个域名都落在提供商托管的某根区下(域 == 根区 或 以 .根区 结尾;
// 通配符剥掉 "*." 后同规则)。
func (s *service) validateZoneCoverage(ctx context.Context, providerID string, domains []string) error {
	zones, ok, err := s.dns.ProviderZones(ctx, providerID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrInvalidDNSProvider
	}
	for _, d := range domains {
		base := strings.TrimPrefix(d, "*.")
		covered := false
		for _, z := range zones {
			if base == z || strings.HasSuffix(base, "."+z) {
				covered = true
				break
			}
		}
		if !covered {
			return fmt.Errorf("%w:%s", ErrZoneUncovered, d)
		}
	}
	return nil
}

// validateDomainName 校验普通 FQDN 或 `*.FQDN`。
func validateDomainName(d string) error {
	if d == "" || len(d) > 253 {
		return ErrInvalidDomain
	}
	if strings.HasPrefix(d, "*.") {
		if !wildcardDomainRe.MatchString(d) {
			return ErrInvalidDomain
		}
		return nil
	}
	if !domainRe.MatchString(d) {
		return ErrInvalidDomain
	}
	return nil
}

// dnsAPIName 把平台 DNS 提供商类型映射到 acme.sh 的 dnsapi 插件名;未知类型返回 ""。
func dnsAPIName(providerType string) string {
	switch providerType {
	case "cloudflare":
		return "dns_cf"
	case "dnspod":
		return "dns_dp"
	case "alidns":
		return "dns_ali"
	default:
		return ""
	}
}

// dnsEnvFor 按提供商类型把 (API ID, Secret) 映射为 acme.sh dnsapi 的环境变量(有序,供脚本渲染)。
func dnsEnvFor(providerType, apiID, secret string) [][2]string {
	switch providerType {
	case "cloudflare":
		return [][2]string{{"CF_Token", secret}}
	case "dnspod":
		return [][2]string{{"DP_Id", apiID}, {"DP_Key", secret}}
	case "alidns":
		return [][2]string{{"Ali_Key", apiID}, {"Ali_Secret", secret}}
	default:
		return nil
	}
}

// ---------- PEM 解析 ----------

// certMeta 是从叶子证书提取的展示/生命周期元数据。
type certMeta struct {
	subject   string
	issuer    string
	provider  string // 证书供应商(展示用,来自 Issuer Organization/CN)
	keyType   string // 公钥算法(展示用;平台白名单外的算法返回原始描述)
	notBefore time.Time
	notAfter  time.Time
}

// validatePEMPair 校验 PEM 形态与证书/私钥配对;返回叶子证书,非法返回 nil。
func validatePEMPair(certPEM, keyPEM string) *x509.Certificate {
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil || len(pair.Certificate) == 0 {
		return nil
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil
	}
	return leaf
}

// leafFromPEM 解析 PEM 证书链里的首个证书(叶子);非法返回 nil。
func leafFromPEM(certPEM string) *x509.Certificate {
	rest := []byte(certPEM)
	var block *pem.Block
	for {
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil
		}
		if block.Type == "CERTIFICATE" {
			break
		}
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return leaf
}

// keyTypeOfLeaf 由叶子证书公钥推导平台密钥类型枚举;无法归类返回空串。
func keyTypeOfLeaf(leaf *x509.Certificate) string {
	switch pub := leaf.PublicKey.(type) {
	case *ecdsa.PublicKey:
		if pub.Curve == nil {
			return ""
		}
		switch pub.Curve.Params().Name {
		case "P-256":
			return KeyTypeEC256
		case "P-384":
			return KeyTypeEC384
		}
	case *rsa.PublicKey:
		switch pub.N.BitLen() {
		case 2048:
			return KeyTypeRSA2048
		case 3072:
			return KeyTypeRSA3072
		case 4096:
			return KeyTypeRSA4096
		}
	}
	return ""
}

// keyTypeOrUnknown 是 keyTypeOfLeaf 结果的展示用兜底(空串 = 未知算法)。
func keyTypeOrUnknown(keyType string) string {
	if keyType == "" {
		return "未知"
	}
	return keyType
}

// keyAlgoOfLeaf 推导叶子证书公钥算法的展示名:平台密钥类型枚举优先,白名单外
// (Ed25519 / 非标准 RSA 位数等)返回可读描述而非空串。
func keyAlgoOfLeaf(leaf *x509.Certificate) string {
	if kt := keyTypeOfLeaf(leaf); kt != "" {
		return kt
	}
	switch pub := leaf.PublicKey.(type) {
	case ed25519.PublicKey:
		return "ed25519"
	case *rsa.PublicKey:
		if pub.N != nil {
			return fmt.Sprintf("rsa-%d", pub.N.BitLen())
		}
	case *ecdsa.PublicKey:
		if pub.Curve != nil {
			name := strings.ToLower(pub.Curve.Params().Name)
			if strings.HasPrefix(name, "p-") {
				name = "ec-" + strings.TrimPrefix(name, "p-")
			}
			return name
		}
	}
	return ""
}

// providerFromIssuer 从叶子 Issuer 推导证书供应商(展示用):Organization 优先
// (Let's Encrypt / DigiCert Inc / ZeroSSL...),缺省回退 CommonName;常见品牌归一为短名。
func providerFromIssuer(issuer pkix.Name) string {
	raw := ""
	for _, o := range issuer.Organization {
		if s := strings.TrimSpace(o); s != "" {
			raw = s
			break
		}
	}
	if raw == "" {
		raw = strings.TrimSpace(issuer.CommonName)
	}
	if raw == "" {
		return ""
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(lower, "let's encrypt") || strings.Contains(lower, "letsencrypt"):
		return "Let's Encrypt"
	case strings.Contains(lower, "zerossl"):
		return "ZeroSSL"
	case strings.Contains(lower, "buypass"):
		return "BuyPass"
	case strings.Contains(lower, "digicert"):
		return "DigiCert"
	case strings.Contains(lower, "google trust services"):
		return "Google Trust Services"
	case strings.Contains(lower, "globalsign"):
		return "GlobalSign"
	case strings.Contains(lower, "sectigo") || strings.Contains(lower, "comodo"):
		return "Sectigo"
	case strings.Contains(lower, "ssl.com"):
		return "SSL.com"
	case strings.Contains(lower, "entrust"):
		return "Entrust"
	case strings.Contains(lower, "amazon"):
		return "Amazon Trust Services"
	}
	// ca 列在 MySQL 为 VARCHAR(32)(按字符计数):按 rune 截断,避免超长或切坏多字节字符。
	if rs := []rune(raw); len(rs) > maxProviderLen {
		return string(rs[:maxProviderLen])
	}
	return raw
}

// storedFacts 是库内密文证书的实况快照:签发/续期判据是「库列(key_type/domains)为目标
// 值,密文证书为实况」,两者不一致(切换加密算法、追加域名)即全新签发。
type storedFacts struct {
	has     bool     // 库内是否已有密文证书
	keyType string   // 实际密钥类型(无法归类 = 空串)
	domains []string // 实际 SAN 集(小写去重)
}

// storedFacts 读取库内密文证书的实况(无密文 / 解密失败 / 解析失败时 has=false)。
func (s *service) storedFacts(ctx context.Context, id string) storedFacts {
	if s.vault == nil {
		return storedFacts{}
	}
	sealed, _, ok, err := s.store.getSealed(ctx, id)
	if err != nil || !ok {
		return storedFacts{}
	}
	certPEM, err := s.vault.OpenSecret(sealed)
	if err != nil {
		return storedFacts{}
	}
	leaf := leafFromPEM(string(certPEM))
	if leaf == nil {
		return storedFacts{}
	}
	return storedFacts{has: true, keyType: keyTypeOfLeaf(leaf), domains: lowerUnique(leaf.DNSNames)}
}

// leafMeta 提取叶子证书元数据(subject/issuer CN 优先,有效期 UTC)。
func leafMeta(leaf *x509.Certificate) certMeta {
	m := certMeta{
		subject:   strings.TrimSpace(leaf.Subject.String()),
		issuer:    strings.TrimSpace(leaf.Issuer.CommonName),
		provider:  providerFromIssuer(leaf.Issuer),
		keyType:   keyAlgoOfLeaf(leaf),
		notBefore: leaf.NotBefore.UTC(),
		notAfter:  leaf.NotAfter.UTC(),
	}
	if m.issuer == "" && len(leaf.Issuer.Organization) > 0 {
		m.issuer = leaf.Issuer.Organization[0]
	}
	if m.subject == "" && len(leaf.Subject.Organization) > 0 {
		m.subject = leaf.Subject.Organization[0]
	}
	return m
}

// lowerUnique 小写去重保序;空项丢弃。
func lowerUnique(in []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// truncate 截断长文本(入库/回显限制)。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
