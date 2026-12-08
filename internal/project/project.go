// Package project 是「被纳管代码仓库」的领域层。
//
// 一个项目按引用绑定一个仓库凭据:DB 中只存 credential_id,绝无任何明文/令牌
// (AC-SEC-01 / FR-3)。创建/测试连接时,平台用所选凭据对仓库做克隆连通校验
// (go-git ListRemote = ls-remote 语义,纯 Go,不要求宿主装 git);校验所需的
// token 经 vault.Get(credentialId) 在进程内取明文,用完即弃,绝不入库/日志/响应/错误体。
//
// 校验失败统一映射为干净的领域错误(ErrCredentialError / ErrRepoUnreachable /
// ErrVaultUnconfigured),其文本与 %w 链中绝不含明文、凭据、URL 中的密钥或内部栈。
package project

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/huangchengsir/pipewright/internal/store"
	"github.com/huangchengsir/pipewright/internal/vault"
)

// 领域错误。错误体永不含明文/凭据/master key/内部栈。
var (
	// ErrNotFound 表示项目不存在。
	ErrNotFound = errors.New("project: not found")
	// ErrEmptyName 表示项目名称为空。
	ErrEmptyName = errors.New("project: name must not be empty")
	// ErrEmptyRepoURL 表示仓库地址为空。
	ErrEmptyRepoURL = errors.New("project: repo url must not be empty")
	// ErrEmptyCredentialID 表示未选择凭据。
	ErrEmptyCredentialID = errors.New("project: credential id must not be empty")
	// ErrCredentialError 表示凭据无效/缺失/无权限(克隆鉴权失败)。
	ErrCredentialError = errors.New("project: credential error")
	// ErrInvalidCredential 表示凭据**内容**无法使用:如 ssh_key 不是可解析的
	// 私钥(粘贴不完整/带 passphrase)。与「服务端拒绝认证」(ErrCredentialError)
	// 区分:前者修粘贴内容,后者修平台上的公钥登记。
	ErrInvalidCredential = errors.New("project: credential content is not usable")
	// ErrRepoUnreachable 表示仓库地址不可达/不存在/网络错误。
	ErrRepoUnreachable = errors.New("project: repo unreachable")
	// ErrVaultUnconfigured 表示保险库未配置 master key,无法取凭据做校验。
	ErrVaultUnconfigured = errors.New("project: vault unconfigured")
	// ErrCredentialNotFound 表示引用的凭据不存在(下拉项已被删除等)。
	ErrCredentialNotFound = errors.New("project: referenced credential not found")
	// ErrProjectHasActiveRuns 表示项目有进行中的运行(queued/running),不可删除。
	ErrProjectHasActiveRuns = errors.New("project: has active runs")
	// ErrInvalidInput 表示创建 pushed 项目入参非法(来源键为空等)。
	ErrInvalidInput = errors.New("project: invalid input")
	// ErrInvalidPacFile 表示「流水线即代码」文件路径非法(绝对路径/.. 段/超长等)。
	ErrInvalidPacFile = errors.New("project: invalid pac file")
)

// 分页上限常量:防全量返回拖垮内存/响应。
const (
	// DefaultPageSize 是 List 默认每页条数。
	DefaultPageSize = 50
	// MaxPageSize 是单页硬上限(请求 pageSize 超过则收敛到此)。
	MaxPageSize = 500
)

// 源类型枚举(projects.source_type)。
const (
	// SourceTypeGit 是普通 git 仓库源(默认;既有行为)。
	SourceTypeGit = "git"
	// SourceTypePushed 是「被推送的产物/镜像」源:由对等集群节点首次推送自动创建,
	// 不走手工建库;克隆/ls-remote 校验对其跳过(无仓库)。
	SourceTypePushed = "pushed"
)

// Project 是项目领域模型。绝不含凭据明文,只持 credentialId 引用。
type Project struct {
	ID            string
	Name          string
	RepoURL       string
	DefaultBranch string
	CredentialID  string
	// CredentialName 是冗余只读展示名(join credentials),便于列表展示;非持久列。
	CredentialName string
	// SourceType 是源类型:git(默认)| pushed(被推送的产物/镜像;见枚举注释)。
	SourceType string
	// OriginNodeID / OriginProjectRef 是 pushed 项目的对应键:来源集群节点 id + 来源项目 id。
	// 两者共同唯一确定一个 pushed 项目(一一对应);git 项目恒为空。
	OriginNodeID     string
	OriginProjectRef string
	// PacEnabled 是「流水线即代码」开关(GitOps · FR-8-12):开启后运行时按运行分支读仓库根
	// .pipewright.yml 驱动该 run(缺失/非法回退库内配置)。默认 false。
	PacEnabled bool
	// PacFile 是「流水线即代码」文件路径(可指定文件,不写死 .pipewright.yml):空 = 默认
	// DefaultPacFile;非空 = 运行时/预览/AI 运维从该仓库内相对路径读流水线文件
	// (如 ci/pipeline.yml)。入口经 NormalizePacFile 校验。
	PacFile string
	// PRStatusEnabled 是「PR 状态检查」开关(Story 8-9 / FR-8-9):开启后 run 终态据项目仓库识别
	// GitHub/Gitee,经项目凭据回写该 commit 的提交状态(PR 检查)。默认 false。
	PRStatusEnabled bool
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// CreateInput 是创建项目的入参。
type CreateInput struct {
	Name          string
	RepoURL       string
	CredentialID  string
	DefaultBranch string // 可空;为空时由 ls-remote 探测远端 HEAD 填充
}

// UpdateInput 是更新项目的入参;指针字段为 nil 表示不修改。
type UpdateInput struct {
	Name          *string
	DefaultBranch *string
	CredentialID  *string
	// PacEnabled 切换「流水线即代码」开关;nil 表示不修改。
	PacEnabled *bool
	// PacFile 设置「流水线即代码」文件路径(空串 = 回默认文件);nil 表示不修改。
	// 经 NormalizePacFile 校验,非法 → ErrInvalidPacFile。
	PacFile *string
	// PRStatusEnabled 切换「PR 状态检查」开关;nil 表示不修改。
	PRStatusEnabled *bool
}

// TestCloneResult 是测试连接的结果(成功时携探测到的默认分支)。
type TestCloneResult struct {
	DefaultBranch string
}

// DefaultBranchFallback 是探测不出远端 HEAD 且用户未指定时的兜底默认分支。
const DefaultBranchFallback = "master"

// DefaultPacFile 是「流水线即代码」的默认文件名(pac_file 为空时生效)。
// 运行时覆盖(pacloader)/预览(pac_preview)/AI 运维(ops_project_backend)统一经
// EffectivePacFile 取生效文件,不再各持内联常量。
const DefaultPacFile = ".pipewright.yml"

// PacFileMax 是 pac_file 的长度上限(与迁移 0105 的列宽对齐)。
const PacFileMax = 200

// NormalizePacFile 校验并规范化「流水线即代码」文件路径:必须是仓库内相对路径
// (正斜杠分隔,拒绝绝对路径/盘符/反斜杠/~ 与 .. 段、空段),长度 ≤ PacFileMax。
// 空串合法(= 回默认文件 DefaultPacFile)。非法 → ErrInvalidPacFile。
func NormalizePacFile(in string) (string, error) {
	f := strings.TrimSpace(in)
	if f == "" {
		return "", nil
	}
	if len(f) > PacFileMax {
		return "", fmt.Errorf("%w: 超长(上限 %d 字符)", ErrInvalidPacFile, PacFileMax)
	}
	if strings.HasPrefix(f, "/") || strings.HasPrefix(f, "\\") {
		return "", fmt.Errorf("%w: %q 必须是仓库内相对路径", ErrInvalidPacFile, in)
	}
	if len(f) >= 2 && f[1] == ':' && isASCIILetter(f[0]) {
		return "", fmt.Errorf("%w: %q 不能是盘符绝对路径", ErrInvalidPacFile, in)
	}
	if strings.HasPrefix(f, "~") {
		return "", fmt.Errorf("%w: %q 不能以 ~ 开头", ErrInvalidPacFile, in)
	}
	if strings.Contains(f, "\\") {
		return "", fmt.Errorf("%w: %q 请使用正斜杠 / 分隔", ErrInvalidPacFile, in)
	}
	for _, seg := range strings.Split(f, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: %q 含空段或 . / .. 段", ErrInvalidPacFile, in)
		}
	}
	return f, nil
}

// EffectivePacFile 返回项目实际生效的「流水线即代码」文件路径(空配置回默认)。
func EffectivePacFile(pacFile string) string {
	if f := strings.TrimSpace(pacFile); f != "" {
		return f
	}
	return DefaultPacFile
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// ListResult 是分页列表结果(契约可携带分页元信息;DTO 兼容)。
type ListResult struct {
	Items    []Project
	Page     int
	PageSize int
	Total    int
}

// RemoteProber 抽象「用凭据明文对仓库做 ls-remote 校验」的能力。
// 注入便于测试(可用 stub 替换真实网络探测)。返回干净领域错误。
type RemoteProber interface {
	// Probe 用凭据对 repoURL 做 ListRemote(认证经 gitauth 按协议装配:https token 或
	// ssh 私钥/密码),成功返回远端默认分支(可能为空字符串);失败返回
	// ErrCredentialError / ErrRepoUnreachable(绝不含明文/凭据)。
	Probe(ctx context.Context, repoURL string, cred vault.GitAuth) (defaultBranch string, err error)
}

// Service 定义项目领域对外接口。
type Service interface {
	// Create 先用引用凭据做 ls-remote 校验,成功才入库;返回项目视图(无明文)。
	Create(ctx context.Context, in CreateInput) (*Project, error)
	// List 返回第 1 页项目(硬上限 MaxPageSize;join credentials 取展示名;无明文)。
	// 保留此签名以兼容既有调用;需要分页/总数时用 ListPaged。
	List(ctx context.Context) ([]Project, error)
	// ListPaged 按页返回项目(page 从 1 起;pageSize<=0 用默认;超过 MaxPageSize 收敛),
	// 并返回总数供前端分页。
	ListPaged(ctx context.Context, page, pageSize int) (*ListResult, error)
	// ListPagedByIDs 按页返回 id 集合内的项目(普通用户按成员项目过滤);
	// 空 ids → 空结果(不生成非法 IN ())。分页/总数按过滤后计。
	ListPagedByIDs(ctx context.Context, ids []string, page, pageSize int) (*ListResult, error)
	// Get 返回单个项目(无明文)。
	Get(ctx context.Context, id string) (*Project, error)
	// Update 改名/改默认分支/改绑凭据;改绑凭据时重做 ls-remote 校验。
	Update(ctx context.Context, id string, in UpdateInput) (*Project, error)
	// Delete 删除项目及其引用关系。
	Delete(ctx context.Context, id string) error
	// TestClone 用所选凭据对仓库做 ls-remote 校验(不落库)。
	TestClone(ctx context.Context, repoURL, credentialID string) (*TestCloneResult, error)
	// CreatePushed 创建「被推送的产物/镜像」源项目(集群对端首次推送时;不做克隆校验,
	// 凭据/仓库字段恒空)。名称冲突自动加后缀;同 (originNodeID, originProjectRef)
	// 已存在时幂等返回既有项目。
	CreatePushed(ctx context.Context, in PushedCreateInput) (*Project, error)
	// GetByOrigin 按对应键取 pushed 项目;无 → ErrNotFound。
	GetByOrigin(ctx context.Context, originNodeID, originProjectRef string) (*Project, error)
}

// PushedCreateInput 是创建 pushed 源项目的入参(来自集群推送接收侧)。
type PushedCreateInput struct {
	OriginNodeID     string
	OriginProjectRef string
	Name             string // 来源项目名(冲突自动加 -pushed-N 后缀)
}

// service 是 store + vault 支撑的 Service 实现。
type service struct {
	db     *sql.DB
	vault  vault.Vault
	prober RemoteProber
}

// New 构造 Service。
//   - db:仅供本包通过参数化 SQL 触库(不与 store 内部状态耦合)。
//   - v:凭据保险库;v 为 nil 或未配置 master key 时,克隆校验返回 ErrVaultUnconfigured。
//   - prober:远端探测器;为 nil 时使用默认 go-git ListRemote 实现。
//
// 不在此做任何重活(无 init() 副作用,避免抬高空载内存)。
func New(db *sql.DB, v vault.Vault, prober RemoteProber) Service {
	if prober == nil {
		prober = goGitProber{}
	}
	return &service{db: db, vault: v, prober: prober}
}

// validateCreate 校验创建入参的必填项。
func validateCreate(in CreateInput) error {
	if in.Name == "" {
		return ErrEmptyName
	}
	if in.RepoURL == "" {
		return ErrEmptyRepoURL
	}
	if in.CredentialID == "" {
		return ErrEmptyCredentialID
	}
	return nil
}

// probe 取凭据明文并对仓库做 ls-remote 校验;明文仅进程内存在,用完即弃。
// 凭据不存在 → ErrCredentialNotFound;保险库未配置 → ErrVaultUnconfigured。
func (s *service) probe(ctx context.Context, repoURL, credentialID string) (string, error) {
	if s.vault == nil {
		return "", ErrVaultUnconfigured
	}
	auth, err := s.vault.GetGitAuth(credentialID)
	if err != nil {
		switch {
		case errors.Is(err, vault.ErrVaultUnconfigured):
			return "", ErrVaultUnconfigured
		case errors.Is(err, vault.ErrNotFound):
			return "", ErrCredentialNotFound
		default:
			// 解密等内部错误:不泄漏细节,统一按凭据错误对待。
			return "", ErrCredentialError
		}
	}
	branch, perr := s.prober.Probe(ctx, repoURL, auth)
	auth = vault.GitAuth{} // 显式清引用,尽早不可达(明文不留)
	return branch, perr
}

func (s *service) Create(ctx context.Context, in CreateInput) (*Project, error) {
	if err := validateCreate(in); err != nil {
		return nil, err
	}

	branch, err := s.probe(ctx, in.RepoURL, in.CredentialID)
	if err != nil {
		return nil, err
	}
	defaultBranch := in.DefaultBranch
	if defaultBranch == "" {
		defaultBranch = branch // ls-remote 探测到的远端 HEAD(可能为空)
	}
	if defaultBranch == "" {
		defaultBranch = DefaultBranchFallback
	}

	id := uuid.NewString()
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO projects (id, name, repo_url, default_branch, credential_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, in.Name, in.RepoURL, defaultBranch, in.CredentialID, nowStr, nowStr,
	)
	if err != nil {
		// 外键失败(凭据在校验后被删等竞态)归为凭据不存在;其余为内部错误。
		if isForeignKeyErr(err) {
			return nil, ErrCredentialNotFound
		}
		return nil, fmt.Errorf("project: insert: %w", err)
	}

	return s.Get(ctx, id)
}

func (s *service) List(ctx context.Context) ([]Project, error) {
	res, err := s.ListPaged(ctx, 1, MaxPageSize)
	if err != nil {
		return nil, err
	}
	return res.Items, nil
}

// normalizePage 归一分页参数:page<1→1;pageSize<=0→默认;pageSize>上限→上限。
func normalizePage(page, pageSize int) (int, int) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = DefaultPageSize
	}
	if pageSize > MaxPageSize {
		pageSize = MaxPageSize
	}
	return page, pageSize
}

func (s *service) ListPaged(ctx context.Context, page, pageSize int) (*ListResult, error) {
	page, pageSize = normalizePage(page, pageSize)

	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM projects`).Scan(&total); err != nil {
		return nil, fmt.Errorf("project: count: %w", err)
	}

	offset := (page - 1) * pageSize
	rows, err := s.db.QueryContext(ctx,
		`SELECT p.id, p.name, p.repo_url, p.default_branch, p.credential_id,
		        COALESCE(c.name, ''), p.pac_enabled, p.pr_status_enabled, p.pac_file, p.created_at, p.updated_at,
		        p.source_type, p.origin_node_id, p.origin_project_ref
		 FROM projects p
		 LEFT JOIN credentials c ON c.id = p.credential_id
		 ORDER BY p.created_at DESC, p.id
		 LIMIT ? OFFSET ?`,
		pageSize, offset,
	)
	if err != nil {
		return nil, fmt.Errorf("project: list: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]Project, 0)
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("project: iterate: %w", err)
	}
	return &ListResult{Items: out, Page: page, PageSize: pageSize, Total: total}, nil
}

// ListPagedByIDs 仅返回 id 集合内的项目(普通用户成员过滤)。
func (s *service) ListPagedByIDs(ctx context.Context, ids []string, page, pageSize int) (*ListResult, error) {
	page, pageSize = normalizePage(page, pageSize)
	if len(ids) == 0 {
		return &ListResult{Items: []Project{}, Page: page, PageSize: pageSize, Total: 0}, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	inClause := "p.id IN (" + strings.Join(placeholders, ", ") + ")"

	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM projects p WHERE `+inClause, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("project: count by ids: %w", err)
	}

	offset := (page - 1) * pageSize
	listArgs := append(append([]any{}, args...), pageSize, offset)
	rows, err := s.db.QueryContext(ctx,
		`SELECT p.id, p.name, p.repo_url, p.default_branch, p.credential_id,
		        COALESCE(c.name, ''), p.pac_enabled, p.pr_status_enabled, p.pac_file, p.created_at, p.updated_at,
		        p.source_type, p.origin_node_id, p.origin_project_ref
		 FROM projects p
		 LEFT JOIN credentials c ON c.id = p.credential_id
		 WHERE `+inClause+`
		 ORDER BY p.created_at DESC, p.id
		 LIMIT ? OFFSET ?`,
		listArgs...,
	)
	if err != nil {
		return nil, fmt.Errorf("project: list by ids: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]Project, 0)
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("project: iterate by ids: %w", err)
	}
	return &ListResult{Items: out, Page: page, PageSize: pageSize, Total: total}, nil
}

func (s *service) Get(ctx context.Context, id string) (*Project, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT p.id, p.name, p.repo_url, p.default_branch, p.credential_id,
		        COALESCE(c.name, ''), p.pac_enabled, p.pr_status_enabled, p.pac_file, p.created_at, p.updated_at,
		        p.source_type, p.origin_node_id, p.origin_project_ref
		 FROM projects p
		 LEFT JOIN credentials c ON c.id = p.credential_id
		 WHERE p.id = ?`, id,
	)
	p, err := scanProject(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return p, nil
}

func (s *service) Update(ctx context.Context, id string, in UpdateInput) (*Project, error) {
	// 先取当前行(需 repo_url + credential_id 以便在改绑凭据时重做校验)。
	var name, repoURL, defaultBranch, credentialID, pacFile string
	var pacInt, prStatusInt int
	err := s.db.QueryRowContext(ctx,
		`SELECT name, repo_url, default_branch, credential_id, pac_enabled, pr_status_enabled, pac_file FROM projects WHERE id = ?`, id,
	).Scan(&name, &repoURL, &defaultBranch, &credentialID, &pacInt, &prStatusInt, &pacFile)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("project: load: %w", err)
	}
	pacEnabled := pacInt != 0
	prStatusEnabled := prStatusInt != 0

	if in.Name != nil {
		if *in.Name == "" {
			return nil, ErrEmptyName
		}
		name = *in.Name
	}
	if in.DefaultBranch != nil {
		defaultBranch = *in.DefaultBranch
	}
	if in.CredentialID != nil {
		if *in.CredentialID == "" {
			return nil, ErrEmptyCredentialID
		}
		// 改绑凭据:用新凭据对(可能也已更新的)仓库做 ls-remote 校验。
		if _, err := s.probe(ctx, repoURL, *in.CredentialID); err != nil {
			return nil, err
		}
		credentialID = *in.CredentialID
	}
	if in.PacEnabled != nil {
		pacEnabled = *in.PacEnabled
	}
	if in.PRStatusEnabled != nil {
		prStatusEnabled = *in.PRStatusEnabled
	}
	if in.PacFile != nil {
		f, nerr := NormalizePacFile(*in.PacFile)
		if nerr != nil {
			return nil, nerr
		}
		pacFile = f
	}

	pacInt = 0
	if pacEnabled {
		pacInt = 1
	}
	prStatusInt = 0
	if prStatusEnabled {
		prStatusInt = 1
	}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	_, err = s.db.ExecContext(ctx,
		`UPDATE projects SET name = ?, default_branch = ?, credential_id = ?, pac_enabled = ?, pr_status_enabled = ?, pac_file = ?, updated_at = ? WHERE id = ?`,
		name, defaultBranch, credentialID, pacInt, prStatusInt, pacFile, nowStr, id,
	)
	if err != nil {
		if isForeignKeyErr(err) {
			return nil, ErrCredentialNotFound
		}
		return nil, fmt.Errorf("project: update: %w", err)
	}
	return s.Get(ctx, id)
}

func (s *service) Delete(ctx context.Context, id string) error {
	// 拒绝删除有进行中运行(queued/running)的项目。自包含在本包查 pipeline_runs(不改 run 包)。
	var active int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM pipeline_runs WHERE project_id = ? AND status IN ('queued','running')`,
		id,
	).Scan(&active); err != nil {
		return fmt.Errorf("project: check active runs: %w", err)
	}
	if active > 0 {
		return ErrProjectHasActiveRuns
	}

	// 单事务删除:先清**未配 ON DELETE CASCADE** 的运行子表,再删项目行(其余子表由外键 CASCADE)。
	//   - run_logs       : 无外键,不显式删会留孤儿行(最大增长源)。
	//   - deploy_targets : 对 pipeline_runs 的外键是 RESTRICT(0017 未配 CASCADE),不先删会让
	//                      「级联删 run」直接失败(FOREIGN KEY constraint failed),项目根本删不掉。
	// 手法与 internal/retention 的 deleteChunk 一致;子查询目标表与被删表不同,两方言均可用。
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("project: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, stmt := range []string{
		`DELETE FROM run_logs WHERE run_id IN (SELECT id FROM pipeline_runs WHERE project_id = ?)`,
		`DELETE FROM deploy_targets WHERE run_id IN (SELECT id FROM pipeline_runs WHERE project_id = ?)`,
	} {
		if _, derr := tx.ExecContext(ctx, stmt, id); derr != nil {
			return fmt.Errorf("project: delete run children: %w", derr)
		}
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("project: delete: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("project: commit: %w", cerr)
	}
	return nil
}

func (s *service) TestClone(ctx context.Context, repoURL, credentialID string) (*TestCloneResult, error) {
	if repoURL == "" {
		return nil, ErrEmptyRepoURL
	}
	if credentialID == "" {
		return nil, ErrEmptyCredentialID
	}
	branch, err := s.probe(ctx, repoURL, credentialID)
	if err != nil {
		return nil, err
	}
	if branch == "" {
		branch = DefaultBranchFallback
	}
	return &TestCloneResult{DefaultBranch: branch}, nil
}

// scanner 抽象 *sql.Row 与 *sql.Rows 的 Scan。
type scanner interface {
	Scan(dest ...any) error
}

// scanProject 把一行扫描为 Project(永不读任何密文/明文列)。
func scanProject(sc scanner) (*Project, error) {
	var p Project
	var createdStr, updatedStr string
	var pacInt, prStatusInt int
	if err := sc.Scan(
		&p.ID, &p.Name, &p.RepoURL, &p.DefaultBranch, &p.CredentialID,
		&p.CredentialName, &pacInt, &prStatusInt, &p.PacFile, &createdStr, &updatedStr,
		&p.SourceType, &p.OriginNodeID, &p.OriginProjectRef,
	); err != nil {
		return nil, err
	}
	if p.SourceType == "" {
		p.SourceType = SourceTypeGit
	}
	p.PacEnabled = pacInt != 0
	p.PRStatusEnabled = prStatusInt != 0
	created, err := time.Parse(time.RFC3339, createdStr)
	if err != nil {
		return nil, fmt.Errorf("project: parse created_at: %w", err)
	}
	updated, err := time.Parse(time.RFC3339, updatedStr)
	if err != nil {
		return nil, fmt.Errorf("project: parse updated_at: %w", err)
	}
	p.CreatedAt = created
	p.UpdatedAt = updated
	return &p, nil
}

// isForeignKeyErr 判断错误是否为外键约束失败(modernc sqlite 文本含 FOREIGN KEY)。
func isForeignKeyErr(err error) bool { return store.IsForeignKeyErr(err) }

// PushedSentinelCredentialID 是 pushed 项目满足 projects.credential_id
// NOT NULL + FK(credentials) 约束的系统占位凭据 id(迁移 0078 建行;领域层自愈补插)。
const PushedSentinelCredentialID = "__pushed__"

// CreatePushed 实现 Service.CreatePushed:集群对端首次推送时自动建 pushed 源项目。
// 幂等:同 (originNodeID, originProjectRef) 已存在 → 直接返回既有项目(不重名加后缀);
// 名称冲突(其他来源/普通项目占名)→ 追加 -pushed-N 后缀。不做克隆/凭据校验。
func (s *service) CreatePushed(ctx context.Context, in PushedCreateInput) (*Project, error) {
	in.OriginNodeID = strings.TrimSpace(in.OriginNodeID)
	in.OriginProjectRef = strings.TrimSpace(in.OriginProjectRef)
	if in.OriginNodeID == "" || in.OriginProjectRef == "" {
		return nil, fmt.Errorf("%w: pushed origin must not be empty", ErrInvalidInput)
	}
	if existing, err := s.GetByOrigin(ctx, in.OriginNodeID, in.OriginProjectRef); err == nil {
		return existing, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = "pushed-" + in.OriginProjectRef
	}
	name = s.uniqueName(ctx, name)

	// 占位凭据自愈补插(运维误删后推送不因此失败;幂等)。
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO credentials (id, name, type, scope, username, ciphertext, masked_value, last_used_at, created_at, updated_at)
		 VALUES (?, ?, 'internal', '', '', x'', '', NULL, ?, ?)
		 `+store.DoNothingSuffix(store.DialectOf(s.db), []string{"id"}),
		PushedSentinelCredentialID, "被推送源(系统占位,勿删)", nowRFC3339(), nowRFC3339(),
	)

	id := uuid.NewString()
	nowStr := nowRFC3339()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO projects (id, name, repo_url, default_branch, credential_id,
		 source_type, origin_node_id, origin_project_ref, created_at, updated_at)
		 VALUES (?, ?, '', '', ?, 'pushed', ?, ?, ?, ?)`,
		id, name, PushedSentinelCredentialID, in.OriginNodeID, in.OriginProjectRef, nowStr, nowStr,
	)
	if err != nil {
		return nil, fmt.Errorf("project: insert pushed: %w", err)
	}
	return s.Get(ctx, id)
}

// nowRFC3339 返回当前 UTC 时刻的 RFC3339 串。
func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }

// GetByOrigin 实现 Service.GetByOrigin:按 (origin_node_id, origin_project_ref) 取 pushed 项目。
func (s *service) GetByOrigin(ctx context.Context, originNodeID, originProjectRef string) (*Project, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT p.id FROM projects p WHERE p.source_type = 'pushed'
		 AND p.origin_node_id = ? AND p.origin_project_ref = ?`,
		strings.TrimSpace(originNodeID), strings.TrimSpace(originProjectRef),
	)
	var id string
	if err := row.Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("project: get by origin: %w", err)
	}
	return s.Get(ctx, id)
}

// uniqueName 为 pushed 项目生成不冲突的名称:原名 → 原名-pushd2 → 原名-pushd3…
// (保持简短;上限 20 次防御异常数据)。
func (s *service) uniqueName(ctx context.Context, base string) string {
	name := base
	for i := 2; i < 22; i++ {
		var n int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(1) FROM projects WHERE name = ?`, name).Scan(&n); err != nil || n == 0 {
			return name
		}
		name = fmt.Sprintf("%s-pushd%d", base, i)
	}
	return name + "-" + uuid.NewString()[:8]
}
