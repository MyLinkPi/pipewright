package project

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"

	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/huangchengsir/pipewright/internal/gitauth"
	"github.com/huangchengsir/pipewright/internal/vault"

	gogit "github.com/go-git/go-git/v5"
	gogitconfig "github.com/go-git/go-git/v5/config"
)

// probeTimeout 是单次 ls-remote 探测的硬超时(防黑洞 IP/慢 DNS 把请求 goroutine 挂到 OS TCP 超时)。
const probeTimeout = 15 * time.Second

// goGitProber 用 go-git 的 ListRemote(= git ls-remote 语义)做仓库连通校验。
// 纯 Go,不要求宿主装 git;认证经 gitauth.TransportAuth 按协议装配(https token 或
// ssh 私钥/密码,参数化 API,绝不拼命令字符串)。全程在内存进行(memory.NewStorage),
// 不落任何工作区/对象到磁盘。
//
// SSRF 收口:生产路径允许 http/https/ssh scheme(含 git@host:path);拒云元数据/链路
// 本地/回环地址;私网 IP(自托管内网 Git)放行。allowInsecureSchemes 仅供测试注入
// (放行 file:// 等本地夹具),生产构造(project.New 默认)永远为 false。
type goGitProber struct {
	// allowInsecureSchemes 仅供测试:为 true 时跳过 scheme/host SSRF 校验(放行 file:// 夹具)。
	// 生产路径绝不设置此字段。
	allowInsecureSchemes bool
}

// Probe 用凭据对 repoURL 做 ListRemote,成功返回远端默认分支(由 HEAD 符号引用解析)。
//
// 安全:凭据明文仅进参数化 API,绝不进 URL/日志/错误。
// 失败统一映射为干净领域错误:鉴权类(含凭据类型与协议错配、私钥不可解析)→
// ErrCredentialError;其余(DNS/连接/不存在)→ ErrRepoUnreachable。返回的错误
// 不 %w 原始错误,避免把含敏感细节的底层错误外泄。
func (p goGitProber) Probe(ctx context.Context, repoURL string, cred vault.GitAuth) (string, error) {
	if strings.TrimSpace(repoURL) == "" {
		return "", ErrRepoUnreachable
	}

	if !p.allowInsecureSchemes {
		if err := validateRepoURL(repoURL); err != nil {
			return "", err
		}
	}

	rem := gogit.NewRemote(memory.NewStorage(), &gogitconfig.RemoteConfig{
		Name: "origin",
		URLs: []string{repoURL},
	})

	// 认证按协议装配:https token/密码 → BasicAuth(Gitee 须真实账号名);ssh → 私钥/密码。
	// 见 gitauth 包。
	auth, aerr := gitauth.TransportAuth(repoURL, cred)
	if aerr != nil {
		return "", classifyAuthErr(aerr)
	}

	// 硬超时:防黑洞 IP/慢 DNS 把请求 goroutine 挂死。
	cctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	refs, err := rem.ListContext(cctx, &gogit.ListOptions{Auth: auth})
	if err != nil {
		return "", classifyProbeErr(err)
	}

	return defaultBranchFromRefs(refs), nil
}

// validateRepoURL 对仓库地址做 SSRF 收口(生产路径),委托全平台共享的
// gitauth.ValidateRepoURL:允许 http/https/ssh(含 git@host:path);拒云元数据/
// 链路本地/回环;私网放行。返回 ErrRepoUnreachable(不泄漏内部细节)。
func validateRepoURL(repoURL string) error {
	if gitauth.ValidateRepoURL(repoURL) != nil {
		return ErrRepoUnreachable
	}
	return nil
}

// classifyAuthErr 把认证装配错误映射为干净领域错误:私钥不可解析 →
// ErrInvalidCredential(修粘贴内容);类型与协议错配 → ErrCredentialError(换凭据)。
func classifyAuthErr(err error) error {
	switch {
	case errors.Is(err, gitauth.ErrInvalidSSHKey):
		return fmt.Errorf("%w:SSH 私钥内容无法解析(请确认私钥完整且未设置 passphrase)", ErrInvalidCredential)
	case errors.Is(err, gitauth.ErrSchemeMismatch):
		return fmt.Errorf("%w:凭据类型与仓库地址协议不匹配(如 SSH 密钥搭配了 http 地址)", ErrCredentialError)
	default:
		return ErrRepoUnreachable
	}
}

// classifyProbeErr 把 go-git/transport 错误映射为干净领域错误(不携带底层文本)。
//
// HTTP 鉴权失败落在 go-git/transport 哨兵错误上,直接 errors.Is 判定;绝不做
// "401"/"403" 数字子串嗅探(会把 "403ms"、含数字的主机名等误判为鉴权失败)。
// SSH 鉴权失败**不走哨兵错误**,而是 x/crypto/ssh 的错误文本(实测:
// "ssh: handshake failed: ssh: unable to authenticate, ..."),故只对这条
// x/crypto 特有且无歧义的特征串做文本匹配 → ErrCredentialError;其余握手/
// 网络失败仍归不可达。
func classifyProbeErr(err error) error {
	switch {
	case errors.Is(err, transport.ErrAuthenticationRequired),
		errors.Is(err, transport.ErrAuthorizationFailed),
		errors.Is(err, transport.ErrInvalidAuthMethod):
		return fmt.Errorf("%w:远端拒绝认证(凭据无效或无该仓库权限)", ErrCredentialError)
	}
	if strings.Contains(err.Error(), "unable to authenticate") {
		// x/crypto/ssh 认证被拒(公钥未在平台登记 / 密钥不匹配 / 用户名错误)。
		return fmt.Errorf("%w:SSH 认证被远端拒绝(公钥未登记、密钥不匹配或用户名错误)", ErrCredentialError)
	}
	return ErrRepoUnreachable
}

// defaultBranchFromRefs 从 ls-remote 引用列表解析远端默认分支(HEAD 指向的分支短名)。
// 解析不出时返回空字符串(调用方按缺省处理,不视为错误)。
func defaultBranchFromRefs(refs []*plumbing.Reference) string {
	// HEAD 通常是指向 refs/heads/<branch> 的符号引用。
	for _, r := range refs {
		if r.Name() == plumbing.HEAD && r.Type() == plumbing.SymbolicReference {
			return r.Target().Short()
		}
	}
	// 退化:若 HEAD 是 hash 引用,匹配同 hash 的某个分支。
	var headHash plumbing.Hash
	for _, r := range refs {
		if r.Name() == plumbing.HEAD {
			headHash = r.Hash()
			break
		}
	}
	if !headHash.IsZero() {
		for _, r := range refs {
			if r.Name().IsBranch() && r.Hash() == headHash {
				return r.Name().Short()
			}
		}
	}
	return ""
}
