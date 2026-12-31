package certmgmt

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/huangchengsir/pipewright/internal/storetest"
)

// ---------- 脚本构造(golden) ----------

// TestIssueRenewArgs 锁定签发/续期/移除的 acme.sh 参数构造(确定性;值均已过白名单校验)。
func TestIssueRenewArgs(t *testing.T) {
	c := &Certificate{
		PrimaryDomain: "*.efg.com",
		Domains:       []string{"*.efg.com", "efg.com"},
		CA:            CALetsEncrypt,
		KeyType:       KeyTypeEC256,
	}
	got := issueArgs(c, "dns_cf")
	want := []string{
		"--issue", "--dns", "dns_cf",
		"-d", "*.efg.com", "-d", "efg.com",
		"--keylength", "ec-256",
		"--server", caServerURL[CALetsEncrypt],
		"--force",
	}
	if !slicesEqual(got, want) {
		t.Fatalf("issue 参数不符:\n got  %v\n want %v", got, want)
	}

	// RSA 传纯数字位数:acme.sh 的 RSA 长度只认 2048/3072/4096/8192,"rsa-3072" 会被当成
	// EC 曲线名,生成密钥时报 "Error encountered for ECC key named rsa-3072"。
	for _, tc := range []struct{ keyType, bits string }{
		{KeyTypeRSA2048, "2048"}, {KeyTypeRSA3072, "3072"}, {KeyTypeRSA4096, "4096"},
	} {
		c.KeyType = tc.keyType
		got = issueArgs(c, "dns_cf")
		want = []string{
			"--issue", "--dns", "dns_cf",
			"-d", "*.efg.com", "-d", "efg.com",
			"--keylength", tc.bits,
			"--server", caServerURL[CALetsEncrypt],
			"--force",
		}
		if !slicesEqual(got, want) {
			t.Fatalf("issue(%s) 参数不符:\n got  %v\n want %v", tc.keyType, got, want)
		}
	}
	if acmeKeyLength(KeyTypeEC384) != "ec-384" {
		t.Fatalf("ec-* 应原样透传,得 %q", acmeKeyLength(KeyTypeEC384))
	}

	// 续期:EC 带 --ecc(两个产物目录并存时,不带会续到旧 RSA 那份);RSA 不带。
	gotRenew := renewArgs(&Certificate{PrimaryDomain: "a.example.com", KeyType: KeyTypeEC256})
	wantRenew := []string{"--renew", "-d", "a.example.com", "--force", "--ecc"}
	if !slicesEqual(gotRenew, wantRenew) {
		t.Fatalf("EC renew 参数不符: got %v want %v", gotRenew, wantRenew)
	}
	gotRenew = renewArgs(&Certificate{PrimaryDomain: "a.example.com", KeyType: KeyTypeRSA3072})
	wantRenew = []string{"--renew", "-d", "a.example.com", "--force"}
	if !slicesEqual(gotRenew, wantRenew) {
		t.Fatalf("RSA renew 参数不符: got %v want %v", gotRenew, wantRenew)
	}

	// 移除:同理,--ecc 只在显式要求时带。
	if got := removeArgs("a.example.com", false); !slicesEqual(got, []string{"--remove", "-d", "a.example.com"}) {
		t.Fatalf("remove 参数不符: %v", got)
	}
	if got := removeArgs("a.example.com", true); !slicesEqual(got, []string{"--remove", "-d", "a.example.com", "--ecc"}) {
		t.Fatalf("remove --ecc 参数不符: %v", got)
	}
}

// TestValidKeyType 锁定密钥类型白名单(含新增 rsa-3072/rsa-4096;非法枚举一律拒绝)。
func TestValidKeyType(t *testing.T) {
	for _, ok := range []string{KeyTypeEC256, KeyTypeEC384, KeyTypeRSA2048, KeyTypeRSA3072, KeyTypeRSA4096} {
		if !validKeyType(ok) {
			t.Fatalf("%q 应合法", ok)
		}
	}
	for _, bad := range []string{"", "rsa-512", "rsa", "ec-128", "ed25519"} {
		if validKeyType(bad) {
			t.Fatalf("%q 应非法", bad)
		}
	}
}

// TestRuleDomainDir:规则目录只按密钥类型映射,无存在性回退(acme.sh 显式带 --keylength 时
// 亦然)—— 同族的几种长度共用一个目录,跨族各占一个目录。
func TestRuleDomainDir(t *testing.T) {
	for _, tc := range []struct{ keyType, dir string }{
		{KeyTypeEC256, "efg.com_ecc"}, {KeyTypeEC384, "efg.com_ecc"},
		{KeyTypeRSA2048, "efg.com"}, {KeyTypeRSA3072, "efg.com"}, {KeyTypeRSA4096, "efg.com"},
	} {
		if got := ruleDomainDir("efg.com", tc.keyType); got != tc.dir {
			t.Fatalf("%s 规则目录应为 %s,得 %s", tc.keyType, tc.dir, got)
		}
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestDnsAPINameAndEnv 三家提供商 → acme.sh dnsapi 插件与凭据环境变量映射。
func TestDnsAPINameAndEnv(t *testing.T) {
	if dnsAPIName("cloudflare") != "dns_cf" || dnsAPIName("dnspod") != "dns_dp" || dnsAPIName("alidns") != "dns_ali" {
		t.Fatalf("dnsAPIName 映射错误")
	}
	if dnsAPIName("whatever") != "" {
		t.Fatalf("未知类型应返回空串")
	}
	env := dnsEnvFor("dnspod", "my-id", "my-key")
	if len(env) != 2 || env[0] != [2]string{"DP_Id", "my-id"} || env[1] != [2]string{"DP_Key", "my-key"} {
		t.Fatalf("dnspod env 映射错误: %v", env)
	}
}

// TestLocalEngineInstall 本地引擎安装幂等(释放嵌入脚本到临时 home,重复安装不报错)。
func TestLocalEngineInstall(t *testing.T) {
	svc := &service{home: t.TempDir()}
	if st, _ := svc.inspectEngine(); st.Installed {
		t.Fatalf("初始应未安装")
	}
	// 依赖可能缺失(如 Windows 无 sh)——安装报 ErrAcmeshStart 时仅校验文件已释放。
	if err := svc.ensureEngine(); err == nil {
		if st, _ := svc.inspectEngine(); !st.Installed || !st.Ready {
			t.Fatalf("安装+依赖齐备后应 Installed&&Ready: %+v", st)
		}
	} else if !errors.Is(err, ErrAcmeshStart) {
		t.Fatalf("安装失败应为 ErrAcmeshStart: %v", err)
	}
	for _, f := range acmeshFiles {
		if _, serr := os.Stat(filepath.Join(svc.home, f.dest)); serr != nil {
			t.Fatalf("脚本未释放 %s: %v", f.dest, serr)
		}
	}
	// 幂等:再次安装不报错(依赖缺失场景除外)。
	_ = svc.ensureEngine()
}

// TestLocalEngineUpgrade 锁定 fork 升级路径:已安装脚本被改写(模拟旧版本)→ 再次
// ensureEngine 按嵌入内容比对后覆盖恢复(升级 fork = 换嵌入文件重编译即生效)。
func TestLocalEngineUpgrade(t *testing.T) {
	svc := &service{home: t.TempDir()}
	_ = svc.ensureEngine() // 依赖缺失也照常释放文件
	dest := filepath.Join(svc.home, "acme.sh")
	if err := os.WriteFile(dest, []byte("#!/bin/sh\n# stale old version\n"), 0o700); err != nil {
		t.Fatalf("写入旧版本:%v", err)
	}
	_ = svc.ensureEngine()
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("回读:%v", err)
	}
	want, err := acmeshFS.ReadFile("acmesh/acme.sh")
	if err != nil {
		t.Fatalf("读嵌入文件:%v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("升级后脚本应与嵌入内容一致")
	}
}

// TestAcmeDomainDir 锁定产物目录规则(与 acme.sh _initpath 的 DOMAIN_PATH 一致):
// ec-* → <domain>_ecc;rsa-* → <domain>;规则目录缺失而另一种存在时回退(acme.sh 同款)。
func TestAcmeDomainDir(t *testing.T) {
	home := t.TempDir()
	svc := &service{home: home}
	if got := svc.acmeDomainDir("efg.com", KeyTypeEC256); got != "efg.com_ecc" {
		t.Fatalf("EC 规则目录应为 _ecc 后缀:%s", got)
	}
	if got := svc.acmeDomainDir("efg.com", KeyTypeRSA2048); got != "efg.com" {
		t.Fatalf("RSA 规则目录应无后缀:%s", got)
	}
	// 回退:RSA 证书但只剩 _ecc 目录(acme.sh「seems to already have an ECC cert」分支)。
	if err := os.MkdirAll(filepath.Join(home, "efg.com_ecc"), 0o700); err != nil {
		t.Fatalf("建目录:%v", err)
	}
	if got := svc.acmeDomainDir("efg.com", KeyTypeRSA2048); got != "efg.com_ecc" {
		t.Fatalf("仅剩 _ecc 目录时应回退:%s", got)
	}
}

// TestRunAcmeshRenewSkip 锁定退出码映射:acme.sh 以 RENEW_SKIP(2)退出 → errRenewSkip
// (不是失败);其余非零退出仍为 ErrIssue。无 sh 的环境跳过。
func TestRunAcmeshRenewSkip(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("控制机无 sh,跳过")
	}
	svc := &service{home: t.TempDir()}
	if err := os.WriteFile(svc.scriptPath(), []byte("#!/bin/sh\nexit 2\n"), 0o700); err != nil {
		t.Fatalf("写假脚本:%v", err)
	}
	if _, err := svc.runAcmesh(context.Background(), []string{"--issue"}, nil); !errors.Is(err, errRenewSkip) {
		t.Fatalf("退出码 2 应映射 errRenewSkip:%v", err)
	}
	if err := os.WriteFile(svc.scriptPath(), []byte("#!/bin/sh\necho boom >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatalf("写假脚本:%v", err)
	}
	if _, err := svc.runAcmesh(context.Background(), []string{"--issue"}, nil); !errors.Is(err, ErrIssue) {
		t.Fatalf("退出码 1 应映射 ErrIssue:%v", err)
	}
}

// TestRealAcmeshKeyLength 用内嵌的真 acme.sh 离线验证「平台枚举 → --keylength」这条边界:
// 五种密钥类型各自生成出对应算法/长度的密钥,且落在规则目录(ec → _ecc,rsa → 无后缀)。
// 纯本地(--create-domain-key 不触网);无 sh/openssl 的环境跳过。
func TestRealAcmeshKeyLength(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("控制机无 sh,跳过")
	}
	svc := &service{home: t.TempDir()}
	if err := svc.ensureEngine(); err != nil {
		t.Skipf("本机缺 acme.sh 运行依赖,跳过:%v", err)
	}
	ctx := context.Background()
	for _, keyType := range []string{KeyTypeEC256, KeyTypeEC384, KeyTypeRSA2048, KeyTypeRSA3072, KeyTypeRSA4096} {
		domain := strings.ReplaceAll(keyType, "-", "") + ".example.com"
		if _, err := svc.runAcmesh(ctx, []string{"--create-domain-key", "-d", domain, "--keylength", acmeKeyLength(keyType)}, nil); err != nil {
			t.Fatalf("%s:生成密钥失败:%v", keyType, err)
		}
		dir := ruleDomainDir(domain, keyType)
		keyPEM, err := os.ReadFile(filepath.Join(svc.home, dir, domain+".key"))
		if err != nil {
			t.Fatalf("%s:规则目录 %s 下应有密钥文件:%v", keyType, dir, err)
		}
		if got := keyTypeOfLeaf(&x509.Certificate{PublicKey: parseGeneratedKey(t, keyPEM)}); got != keyType {
			t.Fatalf("%s:生成的密钥应为该类型,得 %q", keyType, keyTypeOrUnknown(got))
		}
	}
}

// TestRealAcmeshRemoveBothDirs 用内嵌的真 acme.sh 离线验证删除证书时的清理:域名先后用过
// 两种算法 → RSA 目录与 _ecc 目录的配置都被移出续期清单(不带 --ecc 只会移到 RSA 那份)。
// 无 sh 的环境跳过。
func TestRealAcmeshRemoveBothDirs(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("控制机无 sh,跳过")
	}
	svc := &service{home: t.TempDir()}
	if err := svc.ensureEngine(); err != nil {
		t.Skipf("本机缺 acme.sh 运行依赖,跳过:%v", err)
	}
	dirs := []string{"efg.com", "efg.com_ecc"}
	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(svc.home, dir), 0o700); err != nil {
			t.Fatalf("建目录:%v", err)
		}
		if err := os.WriteFile(filepath.Join(svc.home, dir, "efg.com.conf"), []byte("Le_Domain='efg.com'\n"), 0o600); err != nil {
			t.Fatalf("写配置:%v", err)
		}
	}
	svc.removeFromAcmesh(&Certificate{PrimaryDomain: "efg.com", KeyType: KeyTypeEC256})
	for _, dir := range dirs {
		if _, err := os.Stat(filepath.Join(svc.home, dir, "efg.com.conf")); !os.IsNotExist(err) {
			t.Fatalf("%s 的配置应已移出续期清单(err=%v)", dir, err)
		}
	}
}

// parseGeneratedKey 解析 acme.sh 生成的私钥 PEM(EC PARAMETERS + SEC1 / PKCS#1 / PKCS#8 均可),
// 返回公钥。
func parseGeneratedKey(t *testing.T, keyPEM []byte) crypto.PublicKey {
	t.Helper()
	rest := keyPEM
	var block *pem.Block
	for {
		block, rest = pem.Decode(rest)
		if block == nil {
			t.Fatalf("无法解析私钥 PEM:\n%s", keyPEM)
		}
		if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
			if signer, ok := key.(crypto.Signer); ok {
				return signer.Public()
			}
		}
		if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
			return key.Public()
		}
		if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			return key.Public()
		}
	}
}

// recordAcmeshScript 是假 acme.sh:把收到的参数逐行记到 $ACME_RECORD;仅当收到 --renew 时按
// $ACME_RENEW_EXIT 退出(模拟 RENEW_SKIP),其余退出 0。
const recordAcmeshScript = "#!/bin/sh\n" +
	"printf '%s\\n' \"$@\" > \"$ACME_RECORD\"\n" +
	"[ \"$3\" = \"--renew\" ] && exit \"${ACME_RENEW_EXIT:-0}\"\n" +
	"exit 0\n"

// TestRunIssueDecision 锁定「签发还是续期」的决策(走真实 exec 路径,假脚本记录参数):
//   - 从未签发成功 → --issue(带 --force);
//   - 库内证书算法 ≠ 目标算法(切换算法)→ --issue(纯数字位数 + --force);
//   - 库内证书 SAN ≠ 目标域名集(追加域名/升级双域名)→ --issue(全部 -d + --force);
//   - 算法一致且 SAN 集相同(顺序无关)→ --renew(EC 带 --ecc);
//   - 续期被跳过(home 无配置)→ 改 --issue 补回。
//
// 无 sh 的环境跳过。
func TestRunIssueDecision(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("控制机无 sh,跳过")
	}
	home := t.TempDir()
	record := filepath.Join(home, "argv.txt")
	svc := &service{home: home}
	if err := os.WriteFile(svc.scriptPath(), []byte(recordAcmeshScript), 0o700); err != nil {
		t.Fatalf("写假脚本:%v", err)
	}
	run := func(c *Certificate, stored storedFacts, renewExit string) []string {
		t.Helper()
		env := [][2]string{{"ACME_RECORD", record}, {"ACME_RENEW_EXIT", renewExit}}
		if err := svc.runIssue(context.Background(), c, stored, "dns_cf", env); err != nil {
			t.Fatalf("runIssue: %v", err)
		}
		raw, err := os.ReadFile(record)
		if err != nil {
			t.Fatalf("假脚本未记录参数:%v", err)
		}
		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		return lines[2:] // 头两行是 runAcmesh 固定加的 --home <home>
	}
	// fact 快捷构造「库内证书实况」。
	fact := func(keyType string, domains ...string) storedFacts {
		return storedFacts{has: true, keyType: keyType, domains: domains}
	}
	issued := &Certificate{
		PrimaryDomain: "efg.com", Domains: []string{"efg.com"}, CA: CALetsEncrypt,
		KeyType: KeyTypeRSA3072, LastIssuedAt: time.Now(),
	}
	wantIssue := []string{
		"--issue", "--dns", "dns_cf", "-d", "efg.com",
		"--keylength", "3072", "--server", caServerURL[CALetsEncrypt], "--force",
	}

	// 切换算法:库内是 EC-256,目标 RSA-3072 → 全新签发(不是 --renew)。
	if got := run(issued, fact(KeyTypeEC256, "efg.com"), "0"); !slicesEqual(got, wantIssue) {
		t.Fatalf("切换算法应全新签发: got %v", got)
	}
	// 算法一致 → 续期;RSA 不带 --ecc。
	if got := run(issued, fact(KeyTypeRSA3072, "efg.com"), "0"); !slicesEqual(got, []string{"--renew", "-d", "efg.com", "--force"}) {
		t.Fatalf("算法一致应续期: got %v", got)
	}
	// 从未签发成功 → 即便算法一致也全新签发。
	fresh := *issued
	fresh.LastIssuedAt = time.Time{}
	if got := run(&fresh, fact(KeyTypeRSA3072, "efg.com"), "0"); !slicesEqual(got, wantIssue) {
		t.Fatalf("从未签发应全新签发: got %v", got)
	}
	// EC 续期带 --ecc。
	ec := *issued
	ec.KeyType = KeyTypeEC384
	if got := run(&ec, fact(KeyTypeEC384, "efg.com"), "0"); !slicesEqual(got, []string{"--renew", "-d", "efg.com", "--force", "--ecc"}) {
		t.Fatalf("EC 续期应带 --ecc: got %v", got)
	}
	// 续期被跳过(home 无配置)→ 改全新签发补回。
	if got := run(issued, fact(KeyTypeRSA3072, "efg.com"), "2"); !slicesEqual(got, wantIssue) {
		t.Fatalf("续期被跳过应改全新签发: got %v", got)
	}
	// 追加域名(升级双域名):库内 SAN 只有主域,目标域名集含附加域名 → 全新签发
	// (续期走的是 home 里持久化的旧域名配置,必须重走签发把全部 -d 传全)。
	dual := *issued
	dual.Domains = []string{"efg.com", "www.efg.com"}
	wantDualIssue := []string{
		"--issue", "--dns", "dns_cf", "-d", "efg.com", "-d", "www.efg.com",
		"--keylength", "3072", "--server", caServerURL[CALetsEncrypt], "--force",
	}
	if got := run(&dual, fact(KeyTypeRSA3072, "efg.com"), "0"); !slicesEqual(got, wantDualIssue) {
		t.Fatalf("追加域名应全新签发: got %v", got)
	}
	// SAN 集相同(仅顺序不同)→ 仍是续期,不误判。
	if got := run(&dual, fact(KeyTypeRSA3072, "www.efg.com", "efg.com"), "0"); !slicesEqual(got, []string{"--renew", "-d", "efg.com", "--force"}) {
		t.Fatalf("SAN 集相同应续期: got %v", got)
	}
}

// genSelfSigned 用给定签名器生成一张自签名证书(SAN 固定 efg.com),返回 (certPEM, keyPEM)。
func genSelfSigned(t *testing.T, signer crypto.Signer) (string, string) {
	return genSelfSignedWithSANs(t, signer, 1, "efg.com")
}

// genSelfSignedSANs 用新的 P-256 私钥生成指定 SAN(首 SAN 为主域)/有效天数(天)的自签证书。
func genSelfSignedSANs(t *testing.T, notAfterDays int, sans ...string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return genSelfSignedWithSANs(t, key, notAfterDays, sans...)
}

// genSelfSignedWithSANs 用给定签名器生成指定 SAN(首 SAN 为主域)/有效天数(天)的自签证书。
func genSelfSignedWithSANs(t *testing.T, signer crypto.Signer, notAfterDays int, sans ...string) (string, string) {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: sans[0]},
		DNSNames:     sans,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Duration(notAfterDays) * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, signer.Public(), signer)
	if err != nil {
		t.Fatalf("生成自签名证书:%v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(signer)
	if err != nil {
		t.Fatalf("序列化私钥:%v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

// genCertWithIssuer 用 CA(Subject Organization/CN 指定)签发带 SAN 的叶子证书,返回 (certPEM, keyPEM)。
func genCertWithIssuer(t *testing.T, signer crypto.Signer, issuerOrg, issuerCN string, sans ...string) (string, string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(now.UnixNano()),
		Subject:               pkix.Name{Organization: []string{issuerOrg}, CommonName: issuerCN},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("生成 CA:%v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("解析 CA:%v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano() + 1),
		Subject:      pkix.Name{CommonName: sans[0]},
		DNSNames:     sans,
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(30 * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, signer.Public(), caKey)
	if err != nil {
		t.Fatalf("签发叶子证书:%v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(signer)
	if err != nil {
		t.Fatalf("序列化私钥:%v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

// TestReplaceManual:导入证书上传新证书原位替换 —— id/引用不变、密文与元数据更新、联动下发;
// 主域护栏与不再覆盖基域清理;非 manual / 不配对 / 主域冲突 / 不存在 的拒绝路径。
func TestReplaceManual(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, passSealer{}).(*service)
	sink := &fakeSink{
		bases: []BaseDomain{
			{ID: "dom-1", BaseDomain: "efg.com"},
			{ID: "dom-2", BaseDomain: "zhejianglab.com"},
		},
		current: map[string]string{},
	}
	svc.SetCertSink(sink)

	// 导入 *.efg.com + efg.com(覆盖基域 efg.com,主域 *.efg.com)。
	cert1, key1 := genSelfSignedSANs(t, 30, "*.efg.com", "efg.com")
	c1, err := svc.Import(ctx, ImportInput{CertPEM: cert1, KeyPEM: key1})
	if err != nil {
		t.Fatalf("导入:%v", err)
	}
	if c1.PrimaryDomain != "*.efg.com" || len(sink.uploaded) != 1 {
		t.Fatalf("导入初始不符:%+v uploads=%v", c1, sink.uploaded)
	}
	sink.current["dom-1"] = strings.TrimSpace(cert1) // 网关当前持该证书(与下发时一致,去首尾空白)

	// 同域新证书(SAN 顺序颠倒、有效期 90 天)→ 原位替换,主域保持 *.efg.com 不跳动。
	cert2, key2 := genSelfSignedSANs(t, 90, "efg.com", "*.efg.com")
	c2, err := svc.Replace(ctx, c1.ID, ImportInput{CertPEM: cert2, KeyPEM: key2})
	if err != nil {
		t.Fatalf("同域替换:%v", err)
	}
	if c2.ID != c1.ID || c2.Status != StatusIssued || c2.PrimaryDomain != "*.efg.com" {
		t.Fatalf("替换后 id/状态/主域不符:%+v", c2)
	}
	if !c2.NotAfter.After(c1.NotAfter.Add(40 * 24 * time.Hour)) {
		t.Fatalf("有效期应随新证书更新:%v -> %v", c1.NotAfter, c2.NotAfter)
	}
	gotCert, gotKey, err := svc.OpenCertPEM(ctx, c1.ID)
	if err != nil || strings.TrimSpace(gotCert) != strings.TrimSpace(cert2) || strings.TrimSpace(gotKey) != strings.TrimSpace(key2) {
		t.Fatalf("替换后密文应为新证书:err=%v certMatch=%v keyMatch=%v", err, gotCert == cert2, gotKey == key2)
	}
	if len(sink.uploaded) != 2 || sink.uploaded[1] != "dom-1" {
		t.Fatalf("替换后应联动下发 dom-1:%v", sink.uploaded)
	}
	if len(sink.cleared) != 0 {
		t.Fatalf("仍覆盖的基域不应被清空:%v", sink.cleared)
	}
	if !strings.Contains(c2.StatusDetail, "证书已更新") {
		t.Fatalf("status_detail 应含更新提示:%q", c2.StatusDetail)
	}

	// 换成不含原域名的证书 → 主域变为新首 SAN;不再覆盖且仍持旧证书的基域被清空。
	cert3, key3 := genSelfSignedSANs(t, 120, "zhejianglab.com")
	sink.current["dom-1"] = strings.TrimSpace(cert2) // dom-1 上仍是替换后的证书
	c3, err := svc.Replace(ctx, c1.ID, ImportInput{CertPEM: cert3, KeyPEM: key3})
	if err != nil {
		t.Fatalf("换域替换:%v", err)
	}
	if c3.PrimaryDomain != "zhejianglab.com" || len(c3.Domains) != 1 {
		t.Fatalf("换域后域名不符:%+v", c3)
	}
	if len(sink.cleared) != 1 || sink.cleared[0] != "dom-1" {
		t.Fatalf("不再覆盖的 dom-1 应被清空:%v", sink.cleared)
	}

	// 不再覆盖、但基域已被另行替换(内容 ≠ 旧证书)→ 不动。
	sink.bases = append(sink.bases, BaseDomain{ID: "dom-3", BaseDomain: "other.org"})
	cert4, key4 := genSelfSignedSANs(t, 60, "other.org")
	c4, err := svc.Import(ctx, ImportInput{CertPEM: cert4, KeyPEM: key4})
	if err != nil {
		t.Fatalf("导入 other.org:%v", err)
	}
	sink.current["dom-3"] = "PEM-PLACED-BY-USER" // 网关上已不是本证书
	certUnrel, keyUnrel := genSelfSignedSANs(t, 60, "unrelated.org")
	if _, err := svc.Replace(ctx, c4.ID, ImportInput{CertPEM: certUnrel, KeyPEM: keyUnrel}); err != nil {
		t.Fatalf("替换掉 other.org:%v", err)
	}
	if len(sink.cleared) != 1 {
		t.Fatalf("基域已另行替换证书时不应再清空:%v", sink.cleared)
	}

	// acme 来源拒绝。
	acmeRow := &Certificate{
		ID: "c-acme", PrimaryDomain: "acme.example.com", Domains: []string{"acme.example.com"},
		Source: SourceACME, Validation: ValidationDNS, Status: StatusIssued,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := svc.store.insert(ctx, acmeRow); err != nil {
		t.Fatalf("插入 acme 行:%v", err)
	}
	if _, err := svc.Replace(ctx, acmeRow.ID, ImportInput{CertPEM: cert3, KeyPEM: key3}); !errors.Is(err, ErrNotManual) {
		t.Fatalf("acme 行应 ErrNotManual,得 %v", err)
	}

	// 证书/私钥不配对 → ErrInvalidCert,且原密文不被破坏。
	_, otherKey := genSelfSignedSANs(t, 60, "other.example.org")
	if _, err := svc.Replace(ctx, c3.ID, ImportInput{CertPEM: cert3, KeyPEM: otherKey}); !errors.Is(err, ErrInvalidCert) {
		t.Fatalf("不配对应 ErrInvalidCert,得 %v", err)
	}
	if got, _, _ := svc.OpenCertPEM(ctx, c3.ID); strings.TrimSpace(got) != strings.TrimSpace(cert3) {
		t.Fatalf("校验失败不应改动库内证书")
	}

	// 新主域与其它证书行(c3 现为 zhejianglab.com)冲突 → ErrDomainTaken。
	certDup, keyDup := genSelfSignedSANs(t, 60, "zhejianglab.com")
	if _, err := svc.Replace(ctx, c4.ID, ImportInput{CertPEM: certDup, KeyPEM: keyDup}); !errors.Is(err, ErrDomainTaken) {
		t.Fatalf("主域冲突应 ErrDomainTaken,得 %v", err)
	}

	// 不存在的证书 → ErrNotFound。
	if _, err := svc.Replace(ctx, "cert-missing", ImportInput{CertPEM: cert3, KeyPEM: key3}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在应 ErrNotFound,得 %v", err)
	}
}

// TestKeyTypeOfLeaf 由证书公钥推导平台密钥类型(RSA 3072/4096 由 TestRealAcmeshKeyLength
// 用 openssl 生成的密钥覆盖)。
func TestKeyTypeOfLeaf(t *testing.T) {
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsa2048, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		pub  crypto.PublicKey
		want string
	}{
		{"P-256", p256.Public(), KeyTypeEC256},
		{"P-384", p384.Public(), KeyTypeEC384},
		{"RSA-2048", rsa2048.Public(), KeyTypeRSA2048},
		{"Ed25519", edPub, ""},
	} {
		if got := keyTypeOfLeaf(&x509.Certificate{PublicKey: tc.pub}); got != tc.want {
			t.Fatalf("%s 应判为 %q,得 %q", tc.name, tc.want, got)
		}
	}
	if got := keyAlgoOfLeaf(&x509.Certificate{PublicKey: edPub}); got != "ed25519" {
		t.Fatalf("Ed25519 展示算法应为 ed25519,得 %q", got)
	}
}

// TestProviderFromIssuer 证书供应商归属:Organization 优先并归一常见品牌,缺省回退 CN。
func TestProviderFromIssuer(t *testing.T) {
	for _, tc := range []struct {
		name string
		org  []string
		cn   string
		want string
	}{
		{"Let's Encrypt R11", []string{"Let's Encrypt"}, "R11", "Let's Encrypt"},
		{"DigiCert Inc", []string{"DigiCert Inc"}, "DigiCert TLS RSA SHA256 2020 CA1", "DigiCert"},
		{"ZeroSSL", []string{"ZeroSSL"}, "ZeroSSL RSA Domain Secure Site CA", "ZeroSSL"},
		{"fallback CN", nil, "Some CA", "Some CA"},
		{"超长组织名按 32 字符截断", []string{strings.Repeat("A", 40)}, "", strings.Repeat("A", 32)},
	} {
		if got := providerFromIssuer(pkix.Name{Organization: tc.org, CommonName: tc.cn}); got != tc.want {
			t.Fatalf("%s:供应商应为 %q,得 %q", tc.name, tc.want, got)
		}
	}
	// 多字节字符按 rune 截断:不能切坏 UTF-8,也不能超过 ca 列宽(MySQL VARCHAR(32))。
	longZh := "示例证书颁发机构组织名称用于验证超长截断与多字节字符安全性以及数据库列宽"
	if got := providerFromIssuer(pkix.Name{Organization: []string{longZh}}); got != string([]rune(longZh)[:maxProviderLen]) {
		t.Fatalf("超长中文组织名应截断为前 %d 个字符,得 %q", maxProviderLen, got)
	}
}

// TestImportDerivesProviderAndAlgorithm 导入/替换证书时从叶子解析供应商与算法并落库展示。
func TestImportDerivesProviderAndAlgorithm(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, passSealer{}).(*service)

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM := genCertWithIssuer(t, rsaKey, "Let's Encrypt", "R11", "a.example.com")
	c, err := svc.Import(ctx, ImportInput{CertPEM: certPEM, KeyPEM: keyPEM})
	if err != nil {
		t.Fatalf("导入:%v", err)
	}
	if c.CA != "Let's Encrypt" || c.KeyType != KeyTypeRSA2048 {
		t.Fatalf("导入证书应展示供应商/算法 Let's Encrypt / rsa-2048,得 %q / %q", c.CA, c.KeyType)
	}

	// 原位替换为新供应商/新算法 → 展示元数据随新证书更新。
	ecKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert2, key2 := genCertWithIssuer(t, ecKey, "DigiCert Inc", "DigiCert TLS RSA SHA256 2020 CA1", "a.example.com")
	c2, err := svc.Replace(ctx, c.ID, ImportInput{CertPEM: cert2, KeyPEM: key2})
	if err != nil {
		t.Fatalf("替换:%v", err)
	}
	if c2.CA != "DigiCert" || c2.KeyType != KeyTypeEC384 {
		t.Fatalf("替换后应更新为 DigiCert / ec-384,得 %q / %q", c2.CA, c2.KeyType)
	}
}

// TestRefreshManualMetaBackfillsLegacyRows 启动回填为存量导入证书补齐缺失的供应商/算法。
func TestRefreshManualMetaBackfillsLegacyRows(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, passSealer{}).(*service)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM := genCertWithIssuer(t, key, "ZeroSSL", "ZeroSSL ECC Domain Secure Site CA", "legacy.example.com")
	sealedCert, _ := svc.vault.SealSecret([]byte(certPEM))
	sealedKey, _ := svc.vault.SealSecret([]byte(keyPEM))
	legacy := &Certificate{
		ID: "c-legacy", PrimaryDomain: "legacy.example.com", Domains: []string{"legacy.example.com"},
		Source: SourceManual, Validation: ValidationManual, Status: StatusIssued,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := svc.store.insertWithPEM(ctx, legacy, sealedCert, sealedKey); err != nil {
		t.Fatalf("seed legacy: %v", err)
	}
	if _, err := svc.BackfillFromServiceReg(ctx); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	got, err := svc.store.get(ctx, "c-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if got.CA != "ZeroSSL" || got.KeyType != KeyTypeEC256 {
		t.Fatalf("存量导入证书应补齐供应商/算法 ZeroSSL / ec-256,得 %q / %q", got.CA, got.KeyType)
	}
}

// TestIngestIssuedVerifiesKeyType 读回入库这一步的算法闸门与切换语义:
//   - 产物就是目标算法 → 入库为 issued,库内证书被替换,detail 写明切换;
//   - 产物是另一种算法(目录选错 / acme.sh 跳过后读回旧证书)→ 报 ErrReadBack 且不算
//     切换成功,库内旧证书原样保留。
func TestIngestIssuedVerifiesKeyType(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, passSealer{}).(*service)
	svc.SetHomeDir(t.TempDir())

	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	oldCert, oldKey := genSelfSigned(t, p256Key) // 库内现用:P-256(SAN efg.com)

	// seed 落一张「库内是 P-256、目标算法为 target」的证书行(即切换算法刚落库后的状态)。
	seed := func(id, domain, target string) *Certificate {
		t.Helper()
		c := &Certificate{
			ID: id, PrimaryDomain: domain, Domains: []string{domain},
			Source: SourceACME, CA: CALetsEncrypt, Validation: ValidationDNS, DNSProviderID: "p",
			KeyType: target, AutoRenew: true, Status: StatusFailed,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		sealedCert, _ := svc.vault.SealSecret([]byte(oldCert))
		sealedKey, _ := svc.vault.SealSecret([]byte(oldKey))
		if err := svc.store.insertWithPEM(ctx, c, sealedCert, sealedKey); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		return c
	}
	writeArtifacts := func(dir, certPEM, keyPEM, domain string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("建产物目录:%v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "fullchain.cer"), []byte(certPEM), 0o600); err != nil {
			t.Fatalf("写 fullchain.cer:%v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, domain+".key"), []byte(keyPEM), 0o600); err != nil {
			t.Fatalf("写私钥:%v", err)
		}
	}

	// 切换成功:库内 P-256,目标 ec-384,_ecc 目录里是新签的 P-384(SAN 与目标域名集一致)。
	seed("c-ok", "ok.efg.com", KeyTypeEC384)
	if got := svc.storedFacts(ctx, "c-ok"); !got.has || got.keyType != KeyTypeEC256 {
		t.Fatalf("库内证书现用算法应为 ec-256,得 %+v", got)
	}
	newOKCert, newOKKey := genSelfSignedWithSANs(t, p384Key, 1, "ok.efg.com")
	writeArtifacts(filepath.Join(svc.homeDir(), "ok.efg.com_ecc"), newOKCert, newOKKey, "ok.efg.com")
	c, err := svc.store.get(ctx, "c-ok")
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ingestIssued(ctx, c, storedFacts{has: true, keyType: KeyTypeEC256, domains: []string{"efg.com"}}); err != nil {
		t.Fatalf("ingestIssued(切换成功): %v", err)
	}
	got, _ := svc.store.get(ctx, "c-ok")
	if got.Status != StatusIssued || !strings.HasPrefix(got.StatusDetail, "已切换加密算法(ec-256 → ec-384)并重新签发") {
		t.Fatalf("切换成功应 issued 且 detail 写明切换:%s / %q", got.Status, got.StatusDetail)
	}
	if certPEM, _, _ := svc.OpenCertPEM(ctx, "c-ok"); certPEM != strings.TrimSpace(newOKCert) {
		t.Fatalf("库内证书应已被新签的 P-384 证书替换")
	}

	// 算法不符:目标 rsa-3072,但 RSA 目录里躺着的是旧的 P-256 证书(模拟读错目录)。
	seed("c-bad", "bad.efg.com", KeyTypeRSA3072)
	writeArtifacts(filepath.Join(svc.homeDir(), "bad.efg.com"), oldCert, oldKey, "bad.efg.com")
	c, err = svc.store.get(ctx, "c-bad")
	if err != nil {
		t.Fatal(err)
	}
	err = svc.ingestIssued(ctx, c, storedFacts{has: true, keyType: KeyTypeEC256, domains: []string{"efg.com"}})
	if !errors.Is(err, ErrReadBack) || !strings.Contains(err.Error(), "算法与目标不符") || !strings.Contains(err.Error(), "现有证书继续生效") {
		t.Fatalf("算法不符应报 ErrReadBack 并写明旧证书仍在生效,得 %v", err)
	}
	if got, _ = svc.store.get(ctx, "c-bad"); got.Status != StatusFailed {
		t.Fatalf("算法不符不应被标记为成功:%s", got.Status)
	}
	// 与封存时的原文逐字节相同(含结尾换行),证明库内旧证书一个字节都没被动过。
	if certPEM, _, _ := svc.OpenCertPEM(ctx, "c-bad"); certPEM != oldCert {
		t.Fatalf("算法不符时库内旧证书应原样保留")
	}

	// 域名不符:升级双域名后目标域名集是 [san.efg.com, www.san.efg.com],但产物目录里躺着
	// 同算法(P-256)、旧 SAN 的残留证书 —— 算法校验拦不住,必须被域名集校验拒绝,否则
	// domains 列与实际证书不符,升级会假成功。
	seedDual := func(id, domain string) *Certificate {
		t.Helper()
		c := &Certificate{
			ID: id, PrimaryDomain: domain, Domains: []string{domain, "www." + domain},
			Source: SourceACME, CA: CALetsEncrypt, Validation: ValidationDNS, DNSProviderID: "p",
			KeyType: KeyTypeEC256, AutoRenew: true, Status: StatusFailed,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		sealedCert, _ := svc.vault.SealSecret([]byte(oldCert))
		sealedKey, _ := svc.vault.SealSecret([]byte(oldKey))
		if err := svc.store.insertWithPEM(ctx, c, sealedCert, sealedKey); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		return c
	}
	seedDual("c-san", "san.efg.com")
	writeArtifacts(filepath.Join(svc.homeDir(), "san.efg.com_ecc"), oldCert, oldKey, "san.efg.com")
	c, err = svc.store.get(ctx, "c-san")
	if err != nil {
		t.Fatal(err)
	}
	err = svc.ingestIssued(ctx, c, storedFacts{has: true, keyType: KeyTypeEC256, domains: []string{"efg.com"}})
	if !errors.Is(err, ErrReadBack) || !strings.Contains(err.Error(), "域名与目标不符") || !strings.Contains(err.Error(), "追加域名未成功,现有证书继续生效") {
		t.Fatalf("域名不符应报 ErrReadBack 并写明升级未成功,得 %v", err)
	}
	if got, _ = svc.store.get(ctx, "c-san"); got.Status != StatusFailed {
		t.Fatalf("域名不符不应被标记为成功:%s", got.Status)
	}
}

func TestValidateDomainName(t *testing.T) {
	for _, ok := range []string{"efg.com", "a.efg.com", "*.efg.com", "a-b.example.co"} {
		if err := validateDomainName(ok); err != nil {
			t.Fatalf("%q 应合法: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "*efg.com", "a.*.com", "efg", "e f.com", "efg.com:80", strings.Repeat("x", 300)} {
		if err := validateDomainName(bad); err == nil {
			t.Fatalf("%q 应非法", bad)
		}
	}
}

func TestDomainCoversAny(t *testing.T) {
	sans := []string{"*.efg.com", "efg.com", "other.io"}
	for _, covered := range []string{"efg.com"} {
		if !domainCoversAny(sans, covered) {
			t.Fatalf("基域 %s 应被覆盖", covered)
		}
	}
	// 部分覆盖(SAN 是子域而非基域/通配符)不认:宁缺毋滥。
	if domainCoversAny([]string{"app.efg.com"}, "efg.com") {
		t.Fatalf("子域 SAN 不应覆盖基域")
	}
	if domainCoversAny(sans, "another.com") {
		t.Fatalf("无关基域不应被覆盖")
	}
}

// ---------- normalizeCreate ----------

func TestNormalizeCreate(t *testing.T) {
	in := normalizeCreate(CreateInput{
		PrimaryDomain: "  EFG.COM ",
		Domains:       []string{"efg.com", " *.EFG.com ", "", "www.efg.com", "www.efg.com"},
	})
	if in.PrimaryDomain != "efg.com" {
		t.Fatalf("主域归一错误: %q", in.PrimaryDomain)
	}
	if len(in.Domains) != 2 || in.Domains[0] != "*.efg.com" || in.Domains[1] != "www.efg.com" {
		t.Fatalf("附加域应去重去主域去空: %v", in.Domains)
	}
	if in.CA != CALetsEncrypt || in.KeyType != KeyTypeEC256 {
		t.Fatalf("CA/密钥类型默认值错误: %q %q", in.CA, in.KeyType)
	}
}

// ---------- fake 依赖 ----------

// fakeResolver 是 CredentialsResolver 的测试替身(单提供商 cloudflare,托管 efg.com 根区)。
type fakeResolver struct {
	zones    []string
	secret   string
	provider string // ProviderType 返回值
}

func (f *fakeResolver) Resolve(_ context.Context, _ string) (string, string, string, bool, error) {
	return f.provider, "", f.secret, true, nil
}
func (f *fakeResolver) ProviderType(_ context.Context, _ string) (string, bool, error) {
	return f.provider, true, nil
}
func (f *fakeResolver) ProviderZones(_ context.Context, _ string) ([]string, bool, error) {
	return f.zones, true, nil
}

// fakeSink 是 CertSink 的测试替身。
type fakeSink struct {
	bases    []BaseDomain
	uploaded []string
	cleared  []string
	current  map[string]string
}

func (f *fakeSink) ListBaseDomains(_ context.Context) ([]BaseDomain, error) { return f.bases, nil }
func (f *fakeSink) UploadCert(_ context.Context, domainID, _, _ string) error {
	f.uploaded = append(f.uploaded, domainID)
	return nil
}
func (f *fakeSink) CurrentCertPEM(_ context.Context, domainID string) (string, bool, error) {
	v, ok := f.current[domainID]
	return v, ok, nil
}
func (f *fakeSink) ClearCert(_ context.Context, domainID string) error {
	f.cleared = append(f.cleared, domainID)
	return nil
}

// ---------- validateCreate / 覆盖校验 ----------

func TestValidateCreateZoneCoverage(t *testing.T) {
	s := &service{dns: &fakeResolver{zones: []string{"efg.com"}, provider: "cloudflare"}}
	ctx := context.Background()

	ok := CreateInput{PrimaryDomain: "*.efg.com", Domains: []string{"efg.com"}, DNSProviderID: "p1"}
	if err := s.validateCreate(ctx, ok); err != nil {
		t.Fatalf("通配符+裸域应通过: %v", err)
	}

	// 域名不在根区下 → ErrZoneUncovered。
	bad := CreateInput{PrimaryDomain: "other.io", DNSProviderID: "p1"}
	if err := s.validateCreate(ctx, bad); err == nil {
		t.Fatalf("未覆盖域应被拒")
	}

	// 无提供商 → ErrNoDNSProvider;未知类型 → ErrInvalidDNSProvider。
	if err := s.validateCreate(ctx, CreateInput{PrimaryDomain: "efg.com"}); err != ErrNoDNSProvider {
		t.Fatalf("无提供商应 ErrNoDNSProvider, got %v", err)
	}
	s2 := &service{dns: &fakeResolver{zones: []string{"efg.com"}, provider: "hetzner"}}
	if err := s2.validateCreate(ctx, CreateInput{PrimaryDomain: "efg.com", DNSProviderID: "p1"}); err != ErrInvalidDNSProvider {
		t.Fatalf("未知提供商类型应 ErrInvalidDNSProvider, got %v", err)
	}

	// 枚举校验。
	s3 := &service{dns: &fakeResolver{zones: []string{"efg.com"}, provider: "cloudflare"}}
	if err := s3.validateCreate(ctx, CreateInput{PrimaryDomain: "efg.com", DNSProviderID: "p", CA: "bogus"}); err != ErrInvalidCA {
		t.Fatalf("非法 CA 应被拒, got %v", err)
	}
	if err := s3.validateCreate(ctx, CreateInput{PrimaryDomain: "efg.com", DNSProviderID: "p", KeyType: "rsa-512"}); err != ErrInvalidKeyType {
		t.Fatalf("非法密钥类型应被拒, got %v", err)
	}
}

// ---------- coveredBaseDomains(经 fakeSink) ----------

func TestCoveredBaseDomains(t *testing.T) {
	s := &service{sink: &fakeSink{bases: []BaseDomain{
		{ID: "d1", BaseDomain: "efg.com"},
		{ID: "d2", BaseDomain: "other.io"},
	}}}
	got, err := s.coveredBaseDomains(context.Background(), []string{"*.efg.com", "efg.com"})
	if err != nil {
		t.Fatalf("coveredBaseDomains: %v", err)
	}
	if len(got) != 1 || got[0].ID != "d1" {
		t.Fatalf("应只覆盖 efg.com: %+v", got)
	}
}

// ---------- sameDomainSet(签发/续期判据) ----------

func TestSameDomainSet(t *testing.T) {
	if !sameDomainSet(nil, nil) || !sameDomainSet(nil, []string{}) {
		t.Fatalf("双方空集应视为相同")
	}
	if !sameDomainSet([]string{"a.com", "b.com"}, []string{"b.com", "a.com"}) {
		t.Fatalf("顺序不同应视为相同")
	}
	if sameDomainSet([]string{"a.com"}, []string{"a.com", "b.com"}) {
		t.Fatalf("子集不应视为相同")
	}
	if sameDomainSet([]string{"a.com", "a.com"}, []string{"a.com", "b.com"}) {
		t.Fatalf("重复元素拼出等长的不同集不应视为相同")
	}
}

// ---------- 追加域名(升级双域名) ----------

// TestAddDomains 锁定 AddDomains 的校验与原子落库:非 acme 拒绝、整形去重、域名格式、
// 根区覆盖、SAN 上限;成功路径目标域名集已合并入库并异步签发(vault 未配置 → 确定性
// 失败收尾,顺带证明 in-flight 锁随协程退出释放)。
func TestAddDomains(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, nil).(*service)
	svc.SetCredentialsResolver(&fakeResolver{zones: []string{"efg.com"}, provider: "cloudflare"})

	mk := func(id, primary string, mutate func(*Certificate)) {
		t.Helper()
		c := &Certificate{
			ID: id, PrimaryDomain: primary, Domains: []string{primary},
			Source: SourceACME, CA: CALetsEncrypt, Validation: ValidationDNS,
			DNSProviderID: "p", KeyType: KeyTypeEC256, AutoRenew: true, Status: StatusIssued,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if mutate != nil {
			mutate(c)
		}
		if err := svc.store.insert(ctx, c); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	mk("c-1", "efg.com", nil)
	mk("c-manual", "manual.com", func(c *Certificate) { c.Source = SourceManual })

	// 非 acme → ErrNotACME。
	if _, err := svc.AddDomains(ctx, "c-manual", []string{"www.efg.com"}); !errors.Is(err, ErrNotACME) {
		t.Fatalf("manual 证书应 ErrNotACME, got %v", err)
	}
	// 整形后为空(全重复/空白)→ ErrNoNewDomains。
	if _, err := svc.AddDomains(ctx, "c-1", []string{"efg.com", " EFG.COM ", " "}); !errors.Is(err, ErrNoNewDomains) {
		t.Fatalf("全重复应 ErrNoNewDomains, got %v", err)
	}
	// 域名格式非法。
	if _, err := svc.AddDomains(ctx, "c-1", []string{"bad domain"}); !errors.Is(err, ErrInvalidDomain) {
		t.Fatalf("非法域名应 ErrInvalidDomain, got %v", err)
	}
	// 根区不覆盖。
	if _, err := svc.AddDomains(ctx, "c-1", []string{"other.io"}); !errors.Is(err, ErrZoneUncovered) {
		t.Fatalf("根区外域名应 ErrZoneUncovered, got %v", err)
	}
	// SAN 上限:已满 32 个,再追加 → ErrTooManyDomains。
	full := make([]string, 0, maxDomains)
	full = append(full, "full.com")
	for i := 0; i < maxDomains-1; i++ {
		full = append(full, fmt.Sprintf("d%02d.full.com", i))
	}
	mk("c-full", "full.com", func(c *Certificate) { c.Domains = full })
	if _, err := svc.AddDomains(ctx, "c-full", []string{"www.full.com"}); !errors.Is(err, ErrTooManyDomains) {
		t.Fatalf("超 SAN 上限应 ErrTooManyDomains, got %v", err)
	}

	// 成功:小写去重、按「主域在前 + 追加序」合并,立即返回合并后的目标域名集。
	c, err := svc.AddDomains(ctx, "c-1", []string{" www.EFG.com ", "api.efg.com", "api.efg.com"})
	if err != nil {
		t.Fatalf("AddDomains: %v", err)
	}
	if len(c.Domains) != 3 || c.Domains[0] != "efg.com" || c.Domains[1] != "www.efg.com" || c.Domains[2] != "api.efg.com" {
		t.Fatalf("目标域名集应按序合并: %v", c.Domains)
	}
	// 异步签发协程以 vault 未配置确定性失败收尾;等 in-flight 锁释放(markFailed 先于
	// 释放执行)后再追加一个域名,不应再报 ErrBusy。
	deadline := time.Now().Add(5 * time.Second)
	for svc.inflightHas("c-1") {
		if time.Now().After(deadline) {
			t.Fatalf("in-flight 锁未在期限内释放")
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := svc.Get(ctx, "c-1")
	if got.Status != StatusFailed || len(got.Domains) != 3 {
		t.Fatalf("收尾后应 failed 且落库域名集保持合并结果: %s %v", got.Status, got.Domains)
	}
	if _, err := svc.AddDomains(ctx, "c-1", []string{"m.efg.com"}); err != nil {
		t.Fatalf("协程退出后 in-flight 应已释放,再追加不应报错: %v", err)
	}
	// 收尾:等第二次追加的协程落定,不让它写到测试清理后已关闭的库。
	deadline = time.Now().Add(5 * time.Second)
	for svc.inflightHas("c-1") {
		if time.Now().After(deadline) {
			t.Fatalf("in-flight 锁未在期限内释放")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// 行不存在 → ErrNotFound。
	if _, err := svc.AddDomains(ctx, "cert-nope", []string{"www.efg.com"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("行不存在应 ErrNotFound, got %v", err)
	}
}

// ---------- SweepOnce 窗口判定 ----------

func TestSweepOnceWindowDB(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, nil).(*service)
	st := svc.store

	mk := func(id, primary string, mutate func(*Certificate)) {
		c := &Certificate{
			ID: id, PrimaryDomain: primary, Domains: []string{primary},
			Source: SourceACME, CA: CALetsEncrypt, Validation: ValidationDNS,
			DNSProviderID: "p", KeyType: KeyTypeEC256, AutoRenew: true,
			Status: StatusIssued, NotAfter: time.Now().Add(20 * 24 * time.Hour),
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if mutate != nil {
			mutate(c)
		}
		if err := st.insert(ctx, c); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	mk("c-due", "due.com", nil)                   // 应触发
	mk("c-far", "far.com", func(c *Certificate) { // 窗口外:不触发
		c.NotAfter = time.Now().Add(40 * 24 * time.Hour)
	})
	mk("c-manual", "manual.com", func(c *Certificate) { // manual:不触发
		c.Source = SourceManual
	})
	mk("c-off", "off.com", func(c *Certificate) { c.AutoRenew = false }) // 关自动续期:不触发
	mk("c-pending", "pending.com", func(c *Certificate) { c.Status = StatusPending })
	mk("c-backoff", "backoff.com", func(c *Certificate) { // 失败退避 24h 内:不触发
		c.Status = StatusFailed
		c.LastAttemptAt = time.Now().Add(-2 * time.Hour)
	})
	mk("c-retry", "retry.com", func(c *Certificate) { // 失败但距上次尝试 >24h:触发
		c.Status = StatusFailed
		c.LastAttemptAt = time.Now().Add(-25 * time.Hour)
	})

	// gw 未注入:触发的续期 goroutine 会立即失败并回写(vault/gateway 缺失)。
	n, err := svc.SweepOnce(ctx)
	if err != nil {
		t.Fatalf("SweepOnce: %v", err)
	}
	if n != 2 {
		t.Fatalf("应触发 2 张(due + retry), got %d", n)
	}
	// 等异步 goroutine 落定(markFailed 回写),避免测试结束后写已关闭的库。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		due, e1 := st.get(ctx, "c-due")
		retry, e2 := st.get(ctx, "c-retry")
		if e1 == nil && e2 == nil && due.Status == StatusFailed && retry.Status == StatusFailed {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ---------- 平台 HTTPS 联动 ----------

// passSealer 是明文透传的假保险库(仅测流转)。
type passSealer struct{}

func (passSealer) SealSecret(p []byte) ([]byte, error) { return append([]byte("sealed:"), p...), nil }
func (passSealer) OpenSecret(s []byte) ([]byte, error) {
	return []byte(strings.TrimPrefix(string(s), "sealed:")), nil
}

// fakePlatformHTTPS 记录平台 HTTPS 联动调用(占用/重下发)。
type fakePlatformHTTPS struct {
	used      map[string]bool
	redeploys []string
}

func (f *fakePlatformHTTPS) UsesCert(_ context.Context, id string) (bool, error) {
	return f.used[id], nil
}
func (f *fakePlatformHTTPS) RedeployCert(_ context.Context, id string) error {
	f.redeploys = append(f.redeploys, id)
	return nil
}

// TestDeleteBlockedByPlatformHTTPS:被平台 HTTPS 占用的证书删除被拦截(ErrCertInUse);
// 未占用照常删除。phttps 未注入(nil)时不拦截。
func TestDeleteBlockedByPlatformHTTPS(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, passSealer{}).(*service)
	mk := func(id, primary string) {
		c := &Certificate{
			ID: id, PrimaryDomain: primary, Domains: []string{primary},
			Source: SourceACME, CA: CALetsEncrypt, Validation: ValidationDNS,
			DNSProviderID: "p", KeyType: KeyTypeEC256, AutoRenew: true,
			Status: StatusIssued, NotAfter: time.Now().Add(20 * 24 * time.Hour),
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := svc.store.insert(ctx, c); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	mk("c-used", "used.com")
	mk("c-free", "free.com")

	ph := &fakePlatformHTTPS{used: map[string]bool{"c-used": true}}
	svc.SetPlatformHTTPS(ph)

	if err := svc.Delete(ctx, "c-used"); err == nil || !strings.Contains(err.Error(), "平台 HTTPS") {
		t.Fatalf("占用证书删除应被拦截,得 %v", err)
	}
	if err := svc.Delete(ctx, "c-free"); err != nil {
		t.Fatalf("未占用证书应可删除:%v", err)
	}

	// 未注入联动器 → 不拦截。
	svc2 := New(db, nil, passSealer{}).(*service)
	mk("c-2", "second.com")
	if err := svc2.Delete(ctx, "c-2"); err != nil {
		t.Fatalf("未注入联动器时不应拦截:%v", err)
	}
}

// TestOpenCertPEM:进程内解密返回证书/私钥明文;缺失 PEM / 不存在 → 报错。
func TestOpenCertPEM(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, passSealer{}).(*service)

	c := &Certificate{
		ID: "c-pem", PrimaryDomain: "pem.com", Domains: []string{"pem.com"},
		Source: SourceManual, Validation: ValidationManual, Status: StatusIssued,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	sealedCert, _ := svc.vault.SealSecret([]byte("CERT-PEM"))
	sealedKey, _ := svc.vault.SealSecret([]byte("KEY-PEM"))
	if err := svc.store.insertWithPEM(ctx, c, sealedCert, sealedKey); err != nil {
		t.Fatalf("insertWithPEM: %v", err)
	}
	gotCert, gotKey, err := svc.OpenCertPEM(ctx, "c-pem")
	if err != nil || gotCert != "CERT-PEM" || gotKey != "KEY-PEM" {
		t.Fatalf("OpenCertPEM 应返回明文对,得 %q/%q/%v", gotCert, gotKey, err)
	}
	if _, _, err := svc.OpenCertPEM(ctx, "nope"); err == nil || err != ErrNotFound {
		t.Fatalf("不存在证书应 ErrNotFound,得 %v", err)
	}
}

// TestSyncAllToSink:后建基域的证书补拉 —— 已有 PEM 且覆盖基域的证书全部推给 sink,
// 未覆盖/无 PEM 的跳过;vault 未注入时 no-op。
func TestSyncAllToSink(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, passSealer{}).(*service)
	mk := func(id, primary string, withPEM bool) {
		c := &Certificate{
			ID: id, PrimaryDomain: primary, Domains: []string{primary},
			Source: SourceManual, Validation: ValidationManual, Status: StatusIssued,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		var err error
		if withPEM {
			sealedCert, _ := svc.vault.SealSecret([]byte("CERT-" + id))
			sealedKey, _ := svc.vault.SealSecret([]byte("KEY-" + id))
			err = svc.store.insertWithPEM(ctx, c, sealedCert, sealedKey)
		} else {
			err = svc.store.insert(ctx, c)
		}
		if err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	mk("c-wild", "*.efg.com", true)     // 泛域名覆盖 efg.com → 应下发
	mk("c-none", "none.io", true)       // 不覆盖任何基域 → 跳过
	mk("c-nopem", "pending.com", false) // 无 PEM → 跳过

	sink := &fakeSink{bases: []BaseDomain{
		{ID: "d1", BaseDomain: "efg.com"},
		{ID: "d2", BaseDomain: "zzz.com"},
	}}
	svc.SetCertSink(sink)
	if err := svc.SyncAllToSink(ctx); err != nil {
		t.Fatalf("SyncAllToSink: %v", err)
	}
	if len(sink.uploaded) != 1 || sink.uploaded[0] != "d1" {
		t.Fatalf("应只把覆盖基域的证书推给 d1:%v", sink.uploaded)
	}

	// vault 未注入 → no-op(证书功能不可用,无可下发)。
	svcNoVault := New(db, nil, nil).(*service)
	svcNoVault.SetCertSink(sink)
	if err := svcNoVault.SyncAllToSink(ctx); err != nil {
		t.Fatalf("vault 未注入应 no-op:%v", err)
	}
}

// TestBackfillCleansCoveredCopies:启动迁移清理历史版本回填出的冻结副本 —— 带回填标记且
// 已被库内证书覆盖的行删除;未被覆盖的孤儿副本保留;平台 HTTPS 占用中的副本跳过;
// 清理后 service_reg 侧的副本基域不会再被搬回(回填覆盖跳过)。
func TestBackfillCleansCoveredCopies(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, passSealer{}).(*service)
	svc.SetPlatformHTTPS(&fakePlatformHTTPS{used: map[string]bool{"cert-copy-protected": true}})

	mk := func(id, primary string, sans []string, detail string) {
		c := &Certificate{
			ID: id, PrimaryDomain: primary, Domains: sans,
			Source: SourceManual, Validation: ValidationManual, Status: StatusIssued,
			StatusDetail: detail, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := svc.store.insert(ctx, c); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	mk("cert-wild", "*.mylinkpi.cn", []string{"*.mylinkpi.cn", "mylinkpi.cn"}, "")       // 真身
	mk("cert-wild2", "*.zz-copy.cn", []string{"*.zz-copy.cn"}, "")                       // 真身
	mk("cert-copy-protected", "mylinkpi.cn", []string{"mylinkpi.cn"}, backfillDetailOld) // 被覆盖+平台 HTTPS 占用 → 保留
	mk("cert-copy-stale", "zz-copy.cn", []string{"zz-copy.cn"}, backfillDetailOld)       // 被覆盖+旧标记 → 清理
	mk("cert-orphan", "orphan.io", []string{"orphan.io"}, backfillDetail)                // 未覆盖 → 保留

	// service_reg 侧:mylinkpi.cn 基域行是真身的同步副本(历史回填副本的数据源)。
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := db.ExecContext(ctx,
		`INSERT INTO service_reg_domains (id, base_domain, cert_pem_sealed, key_pem_sealed,
		 cert_subject, cert_expires_at, created_at, updated_at) VALUES ('sr-apex', 'mylinkpi.cn', ?, ?, 'CN=*.mylinkpi.cn', ?, ?, ?)`,
		[]byte("sealed-copy"), []byte("sealed-copy-key"),
		time.Now().Add(30*24*time.Hour).UTC().Format(time.RFC3339), now, now); err != nil {
		t.Fatalf("seed service_reg: %v", err)
	}

	if _, err := svc.BackfillFromServiceReg(ctx); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	list, err := svc.store.list(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := map[string]bool{}
	for _, c := range list {
		got[c.ID] = true
	}
	for _, id := range []string{"cert-wild", "cert-wild2", "cert-orphan", "cert-copy-protected"} {
		if !got[id] {
			t.Fatalf("证书 %s 应保留", id)
		}
	}
	if got["cert-copy-stale"] {
		t.Fatal("被覆盖的历史回填副本应被清理")
	}
	for _, c := range list {
		if c.PrimaryDomain == "mylinkpi.cn" && c.ID != "cert-copy-protected" {
			t.Fatalf("副本基域不应被回填搬回: %+v", c)
		}
	}
}

// slowResolver 在 Resolve 上拖 300ms(切换算法测试用:给 busy 检查留出确定性窗口);
// secret 为空,签发协程最终以「凭据缺失」失败回写,不触 acme.sh。
type slowResolver struct{ fakeResolver }

func (slowResolver) Resolve(_ context.Context, _ string) (string, string, string, bool, error) {
	time.Sleep(300 * time.Millisecond)
	return "cloudflare", "", "", true, nil
}

// TestRenewSwitchKeyType:切换加密算法重新申请 —— keyType 非法 → ErrInvalidKeyType(不动
// 库);与现值不同 → 先落库新算法再异步重新申请(pending);进行中一律 ErrBusy(含再次
// 切换);同值 = 普通续期;manual 证书无算法可切,keyType 被忽略。
func TestRenewSwitchKeyType(t *testing.T) {
	db := storetest.OpenDB(t)
	ctx := context.Background()
	svc := New(db, nil, passSealer{}).(*service)
	svc.SetCredentialsResolver(&slowResolver{fakeResolver{zones: []string{"efg.com"}, provider: "cloudflare"}})
	st := svc.store

	mk := func(id, primary string, source string) {
		c := &Certificate{
			ID: id, PrimaryDomain: primary, Domains: []string{primary},
			Source: source, CA: CALetsEncrypt, Validation: ValidationDNS,
			DNSProviderID: "p", KeyType: KeyTypeEC256, AutoRenew: true,
			Status: StatusIssued, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := st.insert(ctx, c); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	mk("c-acme", "switch.efg.com", SourceACME)
	mk("c-manual", "manual.efg.com", SourceManual)

	// 非法枚举 → ErrInvalidKeyType,key_type 不动。
	if _, err := svc.Renew(ctx, "c-acme", "rsa-512"); err != ErrInvalidKeyType {
		t.Fatalf("非法密钥类型应 ErrInvalidKeyType, got %v", err)
	}
	got, _ := st.get(ctx, "c-acme")
	if got.KeyType != KeyTypeEC256 {
		t.Fatalf("非法入参不应改 key_type: %q", got.KeyType)
	}

	// 切换算法 → 先落库 rsa-3072,再异步重新申请(Renew 返回占位协程启动前的快照,
	// 状态等 markAttempt 落库后再断言;协程稍后失败回写)。
	updated, err := svc.Renew(ctx, "c-acme", KeyTypeRSA3072)
	if err != nil {
		t.Fatalf("Renew(切换算法): %v", err)
	}
	if updated.KeyType != KeyTypeRSA3072 {
		t.Fatalf("切换后 key_type 应为 rsa-3072: %q", updated.KeyType)
	}
	waitCertStatus(t, st, ctx, "c-acme", StatusPending)
	// 进行中:普通续期与再次切换都 → ErrBusy。
	if _, err := svc.Renew(ctx, "c-acme", ""); err != ErrBusy {
		t.Fatalf("进行中续期应 ErrBusy, got %v", err)
	}
	if _, err := svc.Renew(ctx, "c-acme", KeyTypeRSA4096); err != ErrBusy {
		t.Fatalf("进行中切换应 ErrBusy, got %v", err)
	}
	// 被拒的切换不留半截改动:key_type 仍是上一步落库的 rsa-3072。
	if got, _ := st.get(ctx, "c-acme"); got.KeyType != KeyTypeRSA3072 {
		t.Fatalf("被拒的切换不应改 key_type: %q", got.KeyType)
	}
	waitCertStatus(t, st, ctx, "c-acme", StatusFailed)

	// 同算法值 = 普通续期(再次异步执行;先等上一步的 in-flight 锁释放 —— markFailed
	// 落库与 inflightRemove 之间有窗口,立即可能让 Renew 误吃 ErrBusy)。
	waitInflightReleased(t, svc, "c-acme")
	if _, err := svc.Renew(ctx, "c-acme", KeyTypeRSA3072); err != nil {
		t.Fatalf("Renew(同算法续期): %v", err)
	}
	waitCertStatus(t, st, ctx, "c-acme", StatusFailed)

	// manual:keyType 被忽略(无算法可切),同步重新下发不报错。
	if _, err := svc.Renew(ctx, "c-manual", KeyTypeRSA4096); err != nil {
		t.Fatalf("manual 忽略 keyType 应不报错: %v", err)
	}
}

// waitCertStatus 等异步签发/续期协程把状态推进到期望值,避免测试结束后写已关闭的库。
func waitCertStatus(t *testing.T, st *Store, ctx context.Context, id, status string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := st.get(ctx, id)
		if err == nil && c.Status == status {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("证书 %s 未在期限内落定为 %s", id, status)
}

// waitInflightReleased 等证书的 in-flight 锁释放:runAsync 协程里 markFailed 落库在
// inflightRemove(defer)之前,轮询到终态后锁可能仍未释放,下一步 Renew 会误吃 ErrBusy。
func waitInflightReleased(t *testing.T, svc *service, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !svc.inflightHas(id) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("证书 %s 的 in-flight 锁未在期限内释放", id)
}
