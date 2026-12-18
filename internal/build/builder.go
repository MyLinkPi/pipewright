package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/artifactstore"
	"github.com/huangchengsir/pipewright/internal/deploy"
	"github.com/huangchengsir/pipewright/internal/hookinvocation"
	"github.com/huangchengsir/pipewright/internal/mesh"
	"github.com/huangchengsir/pipewright/internal/notify"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/pushsource"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/vault"
	"github.com/huangchengsir/pipewright/internal/waitnode"
)

// 步骤名(Plan 顺序;固定中文以对齐既有 UI/桩风格)。
const (
	stepClone = "拉取源码"
	stepBuild = "构建"
	stepPush  = "推送镜像"
)

// 日志流取值(对齐 run 包 streamStdout/streamError/streamError;本包独立常量避免跨包耦合)。
// streamError 仅用于**框架自身判定失败**的诊断行(克隆失败/缓存保存失败/部署失败…),前端亮红;
// 子进程 stderr 一律以字面量 "stderr" 原样透传(driver/remote/脚本输出),前端降为暖橙——
// docker build 等工具把常规进度也写 stderr,不能按错误整段染红。
const (
	streamStdout = "stdout"
	streamError  = "error"
)

// localTagPrefix 是本地镜像 tag 前缀(local-tag = pipewright/<project-slug>[-<target>]:<commit7>;
// target 非空时并入镜像名 —— 同项目多个 build_image 各指不同多阶段 target 时本地 tag 互不冲突)。
const localTagPrefix = "pipewright"

// Builder 实现 run.Runner:真实隔离构建 + 镜像推送(Story 3-3/3-5)。
//
// 依赖经构造函数注入(仿 RunSecretSource):
//   - projects:取该 run 的项目(RepoURL/凭据)。
//   - settings:取该项目的构建配置(BuildConfig)+ 环境(ImageRegistry)。
//   - vault   :取仓库 token / 构建 secret / 仓库口令的明文(即取即用,绝不入库/日志)。
//   - driver  :容器 CLI 驱动(探测出的 docker/nerdctl/podman);构造时已就绪。
//   - cloner  :磁盘工作区克隆器(SSRF 收口)。
//
// 真实日志/产物/失败日志全经传入的 run.StepSink 喂出,复用既有持久化/SSE/脱敏管道(3-1 地基)。
type Builder struct {
	projects project.Service
	settings pipeline.SettingsService
	vault    vault.Vault
	driver   Driver
	cloner   repoCloner
	// artStore 是制品库(Story 8-16):非 nil 时构建后把 jar/dist 真字节归档,产物 reference 改存句柄;
	// nil 则保持旧行为(reference=文件名占位)。由 main 注入(WithArtifactStore)。
	artStore *artifactstore.Store
	// disableImageGC 关闭「构建后清悬空镜像」(Story 8-17);默认开(false)。由 main 经 env 设置。
	disableImageGC bool
	// recordCommit 在克隆解析出实际 commit 后回写到 run(触发未指定 commit 时补真实值;
	// commitAt 为该 commit 的提交时刻,零值 = 未解析出;commitMessage 为 subject 首行,
	// 空 = 未解析出)。nil 则不回写(向后兼容)。
	// 由 main 注入(WithCommitRecorder),解耦 build 对 run.Service 的直依赖。
	recordCommit func(ctx context.Context, runID, commit string, commitAt time.Time, commitMessage string)
	// deployer/notifier:dag 里 deploy_ssh / notify 节点真实化所需(main 注入 deploy.Service / notify.Service)。
	// nil → 该类节点退化为占位日志(向后兼容;非-dag Builder.Run 路径不用)。
	deployer deploy.Service
	notifier stageNotifier
	// objectUploader:dag 里 oss_upload 节点真实化所需(main 注入 objectstore.Service)。nil → 该
	// 节点退化为「未注入,跳过」日志(向后兼容;非-dag Builder.Run 路径不用)。
	objectUploader stageObjectUploader
	// ecsPower:dag 里 ecs_power(阿里云 ECS 开关机)节点真实化所需(main 注入 aliyunecs.Service)。
	// nil → 该节点退化为「未注入,跳过」日志(向后兼容)。
	ecsPower stageEcsPowerController
	// buildCache 是构建依赖缓存库(build cache · P0):非 nil 时 script 类 job 执行前后据 job.Config
	// 的 cachePaths/cacheKey 恢复/保存依赖目录(node_modules/.m2/.gradle 等),跨 run 持久化提速。
	// nil 则不缓存(向后兼容)。由 main 注入(WithBuildCache)。缓存问题绝不让构建失败(best-effort)。
	buildCache buildCacheStore
	// artifactLister 列出本 run 已产出的产物(供跨阶段产物传递:下游阶段把上游归档的 jar/dist
	// 真字节恢复到自身工作区)。nil 则不做跨阶段恢复(向后兼容)。由 main 注入 runSvc.ListArtifacts。
	artifactLister func(ctx context.Context, runID string) ([]run.Artifact, error)
	// builtinRegistry 是「内置本地 registry」解析回调(registryhub · 环境未绑定外部仓库时的
	// 推送兜底):返回内置制品 registry 地址(host:port)+ 是否可用。nil = 未装配(向后兼容,
	// 行为与旧版一致:未绑定不推送,产物只有本地 tag)。
	builtinRegistry func(ctx context.Context) (addr string, ok bool)
	// meshPeers/meshClient/meshImages 是集群节点(mesh_push/mesh_trigger)执行依赖
	// (WithMeshStage 注入):对端解析 + 出站签名客户端 + 镜像导出器。零值 → 该类节点明确失败。
	meshPeers  meshPeerLookup
	meshClient *mesh.Client
	meshImages *ImageTransfer
	// sharedGW 是集群级共享构建发起网关(0086;WithSharedBuildGateway 注入):含 peer: 选择器
	// 的构建节点经它派发到对端环境的共享机。零值 → 该类节点明确失败,不静默本地执行。
	sharedGW sharedBuildGateway
	// pushedRevs 是「被推送源」物化依赖(WithPushedSource 注入);nil → pushed_source 节点失败。
	pushedRevs pushsource.Store
	// waitCoord 是「等待」节点(wait)的手动跳过协调器(main 注入);nil → 等待节点照常等待,
	// 只是不暴露跳过能力(向后兼容,如测试装配)。
	waitCoord *waitnode.Coordinator
	// imageRotation 是产物镜像轮转依赖(磁盘治理:每项目保留最近 N 个本地 tag,见 image_rotate.go)。
	// 零值 → 不轮转(向后兼容)。由 main 注入(WithImageRotation)。
	imageRotation ImageRotationConfig
	// imageRemoveAfterPush 在推送成功后回收构建机上的本机 tag(见 removeLocalTagAfterPush)。
	// nil = 默认回收;返回 false = 设置里关闭(留副本复用构建层缓存)。main 经 WithImagePushCleanup 注入。
	imageRemoveAfterPush func(ctx context.Context) bool
	// aiTester/aiInfra/aiContainer 是「AI 测试」节点(ai_test)执行依赖(WithAITester 系注入):
	// aiTester = ai.Service(AgentTest);aiInfra = deployJob 目标机解析 + 被测机 SSH 执行
	// (targetSvc 适配);aiContainer = 浏览器桥容器 CLI(与本地 driver 同源)。零值 →
	// 对应能力诚实降级(nil → 「未注入,跳过」/deployJob 不绑定/浏览器动作集不可用)。
	aiTester    stageAITester
	aiInfra     aiTestInfra
	aiContainer aiTestContainerCLI
	aiHTTP      *http.Client
	// hookRecorder 记录阶段 post 等真实执行点;nil = 不记录,行为不变。
	hookRecorder hookinvocation.Recorder
}

// buildCacheStore 抽象「按 key 恢复/保存工作区缓存路径」的能力(便于 fake 单测注入)。
// 实现是 *buildcache.Store。Restore 返回 (命中?, err);err 仅在输入非法时非 nil(缓存未命中
// 不算错误,返回 false,nil)。Save 的 I/O 错误透出供日志,但调用方应忽略(不阻断构建)。
type buildCacheStore interface {
	Restore(ctx context.Context, key string, paths []string, workspace string) (bool, error)
	Save(ctx context.Context, key string, paths []string, workspace string) error
}

// repoCloner 抽象「把仓库在 ref 上克隆到磁盘工作区」的能力(便于 fake 单测注入,
// 避免单测真触网)。默认实现是 *Cloner(go-git PlainClone + SSRF 收口)。
type repoCloner interface {
	Clone(ctx context.Context, repoURL string, cred vault.GitAuth, branch, commit, destDir string) (*CloneResolved, error)
}

// stageNotifier 是 notify 节点真实化所需的**最小能力面**(notify.Service 原样满足):
// 解析渠道引用(Get/List)+ 按渠道投递(SendVia)。收窄接口便于单测注入 fake,而不必伪造
// 通知领域全部 CRUD。
type stageNotifier interface {
	Get(ctx context.Context, id string) (*notify.Channel, error)
	List(ctx context.Context) ([]notify.Channel, error)
	SendVia(ctx context.Context, channelID string, payload notify.Payload) error
}

// stageObjectUploader 是 oss_upload 节点真实化所需的**最小能力面**(objectstore.Service 原样满足):
// 按 providerID 解析 endpoint/bucket/AK,上传一段字节流到 objectKey。收窄接口便于单测注入 fake,
// 而不必伪造对象存储领域全部 CRUD。
type stageObjectUploader interface {
	Upload(ctx context.Context, providerID, objectKey string, body io.Reader) error
}

// BuilderOption 配置 Builder(测试注入 fake driver/cloner)。
type BuilderOption func(*Builder)

// WithHookRecorder 注入流水线 Hook 调用记录器(只观测,不影响执行)。
func WithHookRecorder(r hookinvocation.Recorder) BuilderOption {
	return func(b *Builder) { b.hookRecorder = r }
}

// WithDriver 注入 Driver(测试用 fake;生产由 NewBuilder 探测)。
func WithDriver(d Driver) BuilderOption {
	return func(b *Builder) {
		if d != nil {
			b.driver = d
		}
	}
}

// WithCloner 注入克隆器(测试用放行 file:// 的夹具 / stub cloner)。
func WithCloner(c repoCloner) BuilderOption {
	return func(b *Builder) {
		if c != nil {
			b.cloner = c
		}
	}
}

// WithArtifactStore 注入制品库(Story 8-16):构建后把 jar/dist 真字节归档,产物 reference 改存句柄。
// nil 不改(保持旧占位行为)。
func WithArtifactStore(s *artifactstore.Store) BuilderOption {
	return func(b *Builder) {
		if s != nil {
			b.artStore = s
		}
	}
}

// WithImageGC 开关「构建后清悬空镜像」(Story 8-17);默认开。传 false 关闭(如宿主另有镜像 GC 策略)。
func WithImageGC(enabled bool) BuilderOption {
	return func(b *Builder) { b.disableImageGC = !enabled }
}

// WithCommitRecorder 注入「回写实际检出 commit + 提交时刻 + subject 首行到 run」的回调
// (由 main 接 run.Service.SetCommit;commitAt 零值 = 未解析出提交时间)。
// 克隆解析出 commit 后调用,补全运行详情里的 COMMIT 字段与 commit message(触发未指定
// commit 时尤其有用),提交时刻供 DORA「变更前置时长」取真实口径。
func WithCommitRecorder(fn func(ctx context.Context, runID, commit string, commitAt time.Time, commitMessage string)) BuilderOption {
	return func(b *Builder) { b.recordCommit = fn }
}

// WithArtifactLister 注入「列出 run 产物」回调(跨阶段产物传递用):下游阶段据此把上游已归档的
// jar/dist 真字节恢复到自身工作区。nil 不注入(无跨阶段恢复,向后兼容)。main 传 runSvc.ListArtifacts。
func WithArtifactLister(fn func(ctx context.Context, runID string) ([]run.Artifact, error)) BuilderOption {
	return func(b *Builder) {
		if fn != nil {
			b.artifactLister = fn
		}
	}
}

// WithStageDeployer 注入部署服务,使 dag 里的 deploy_ssh 节点真实部署(中途部署,不动 run 终态)。
func WithStageDeployer(d deploy.Service) BuilderOption {
	return func(b *Builder) { b.deployer = d }
}

// WithStageNotifier 注入通知服务,使 dag 里的 notify 节点真实发通知。
func WithStageNotifier(n notify.Service) BuilderOption {
	return func(b *Builder) { b.notifier = n }
}

// WithWaitCoordinator 注入「等待」节点(wait)的手动跳过协调器:等待中的节点可经 HTTP 端点
// 被手动跳过。nil 不改(等待照常,只是不可跳过;向后兼容)。
func WithWaitCoordinator(c *waitnode.Coordinator) BuilderOption {
	return func(b *Builder) {
		if c != nil {
			b.waitCoord = c
		}
	}
}

// WithStageObjectUploader 注入对象存储服务,使 dag 里的 oss_upload 节点真实上传产物到对象存储。
func WithStageObjectUploader(u stageObjectUploader) BuilderOption {
	return func(b *Builder) { b.objectUploader = u }
}

// WithEcsPowerController 注入阿里云 ECS 服务,使 dag 里的 ecs_power 节点真实执行开关机
// (关机固定节省停机模式)。nil 不改(节点退化为「未注入,跳过」日志,向后兼容)。
func WithEcsPowerController(c stageEcsPowerController) BuilderOption {
	return func(b *Builder) {
		if c != nil {
			b.ecsPower = c
		}
	}
}

// WithAITester 注入 AI 服务,使 dag 里的 ai_test 节点真实执行 AI 测试(agent 会话 +
// 结构化裁决)。nil 不改(节点退化为「未注入,跳过」日志,向后兼容)。
func WithAITester(c stageAITester) BuilderOption {
	return func(b *Builder) {
		if c != nil {
			b.aiTester = c
		}
	}
}

// WithAITestInfra 注入部署目标解析 + 被测机 SSH 执行能力(targetSvc 适配),支撑 ai_test
// 的 deployJob 绑定(DEPLOY_HOST 注入 + 内网抓取经被测机)。nil 不改(该绑定降级为日志)。
func WithAITestInfra(inf aiTestInfra) BuilderOption {
	return func(b *Builder) {
		if inf != nil {
			b.aiInfra = inf
		}
	}
}

// WithAITestContainer 注入容器 CLI 流式执行(浏览器桥编排;与本地 driver 同源 commander)。
// nil 不改(浏览器动作集不可用,ai_test 退化为纯 HTTP 验收并日志说明)。
func WithAITestContainer(cli aiTestContainerCLI) BuilderOption {
	return func(b *Builder) {
		if cli != nil {
			b.aiContainer = cli
		}
	}
}

// WithAITestHTTPClient 覆盖 ai_test 的 HTTP 动作集客户端(缺省 30s 超时;测试注入用)。
func WithAITestHTTPClient(c *http.Client) BuilderOption {
	return func(b *Builder) {
		if c != nil {
			b.aiHTTP = c
		}
	}
}

// WithBuildCache 注入构建依赖缓存库(build cache · P0):script 类 job 配了 cachePaths 时,
// 执行前恢复、执行后保存依赖目录到缓存库(跨 run 持久化提速)。nil 不改(不缓存,向后兼容)。
func WithBuildCache(c buildCacheStore) BuilderOption {
	return func(b *Builder) {
		if c != nil {
			b.buildCache = c
		}
	}
}

// WithBuiltinRegistry 注入「内置本地 registry」解析回调(registryhub):环境未绑定外部镜像
// 仓库时,镜像产物兜底推送到内置制品 registry,产物引用变为可跨机 pull 的远端 tag。
// fn 返回 ok=false(未启用/读取失败)时保持旧行为(本地 tag、不推送)。
func WithBuiltinRegistry(fn func(ctx context.Context) (addr string, ok bool)) BuilderOption {
	return func(b *Builder) {
		if fn != nil {
			b.builtinRegistry = fn
		}
	}
}

// WithImageRotation 注入产物镜像轮转依赖(磁盘治理,见 image_rotate.go):每项目保留最近 N 个
// 本地 tag,推送完成后轮转删除更旧的。零值/未注入 = 不轮转(向后兼容)。
func WithImageRotation(c ImageRotationConfig) BuilderOption {
	return func(b *Builder) {
		if c.KeepN != nil && c.RecentCommits != nil {
			b.imageRotation = c
		}
	}
}

// WithImagePushCleanup 注入「推送成功后是否回收构建机本机镜像」判定(每轮推送现读设置,
// 免重启)。未注入 = 默认回收;fn 返回 false = 关闭(留副本复用构建层缓存)。
func WithImagePushCleanup(fn func(ctx context.Context) bool) BuilderOption {
	return func(b *Builder) {
		if fn != nil {
			b.imageRemoveAfterPush = fn
		}
	}
}

// NewBuilder 构造真实 Builder。driver 经 DetectDriver 探测(全无容器 CLI → ErrNoContainerCLI,
// 由 main 据此降级回 StubRunner)。cmdr 为 nil 用默认 execCommander(生产);测试经 Option 覆盖。
func NewBuilder(projects project.Service, settings pipeline.SettingsService, v vault.Vault, opts ...BuilderOption) (*Builder, error) {
	b := &Builder{
		projects: projects,
		settings: settings,
		vault:    v,
		cloner:   NewCloner(),
	}
	for _, opt := range opts {
		opt(b)
	}
	if b.driver == nil {
		drv, err := DetectDriver(nil)
		if err != nil {
			return nil, err
		}
		b.driver = drv
	}
	return b, nil
}

// DriverBinary 返回选中的容器 CLI 名(docker/nerdctl/podman),供 main 启动日志展示。
func (b *Builder) DriverBinary() string {
	if b.driver == nil {
		return ""
	}
	return b.driver.Binary()
}

// Run 实现 run.Runner:拉取源码 → 构建 →(image 且配仓库时)推送。
// 任一步骤命令非零退出 → 该步 failed + SetFailureLog + 返回 ErrBuildFailed;ctx 取消 → run.ErrCanceled。
func (b *Builder) Run(ctx context.Context, r *run.Run, sink run.StepSink) error {
	// 解析项目 + 构建配置(经注入服务;缺失即诚实失败,不假装)。
	proj, settings, perr := b.resolve(ctx, r)
	if perr != nil {
		return b.failPlan(ctx, sink, stepClone, "无法加载项目构建配置:"+perr.Error())
	}

	// 是否需要推送:产物为 image 且解析出镜像仓库(未配仓库时回退内置 registry)。
	registry := b.resolveRegistry(ctx)
	artifactType := settings.Build.ArtifactType
	willPush := artifactType == pipeline.ArtifactImage && registry != nil

	// 自定义脚本步骤(Epic 8 · Story 8-2):配置里的有序 script 步骤,接在构建/推送之后。
	customSteps := scriptSteps(settings)

	// 步骤计划:拉取源码 → 构建 →(可选)推送镜像 → 自定义脚本步骤(按声明顺序)。
	steps := []string{stepClone, stepBuild}
	if willPush {
		steps = append(steps, stepPush)
	}
	scriptStepBase := len(steps) // 第一个脚本步骤在计划里的序号
	for _, cs := range customSteps {
		steps = append(steps, cs.Name)
	}
	decls := make([]run.StepDecl, len(steps))
	for i, n := range steps {
		decls[i] = run.StepDecl{Name: n} // 非 DAG 单镜像构建路径:无阶段分组(前端单级回退)
	}
	if err := sink.Plan(ctx, decls); err != nil {
		return err
	}

	// ---- 步骤 0:拉取源码到临时工作区(即用即销,FR-5)----
	if canceled(ctx) {
		return b.cancelAt(ctx, sink, 0)
	}
	if err := sink.StepRunning(ctx, 0); err != nil {
		return err
	}
	workspace, mkErr := mkTempWorkspace()
	if mkErr != nil {
		return b.failStep(ctx, sink, 0, "创建临时工作区失败:"+mkErr.Error())
	}
	defer func() { _ = os.RemoveAll(workspace) }() // 宿主零污染

	auth := b.revealGitAuth(proj.CredentialID)
	resolved, cerr := b.cloner.Clone(ctx, proj.RepoURL, auth, r.Trigger.Branch, r.Trigger.Commit, workspace)
	auth = vault.GitAuth{}
	if cerr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return b.cancelAt(ctx, sink, 0)
		}
		_ = sink.Log(ctx, streamError, 0, "源码克隆失败(鉴权/网络/ref 不存在或被 SSRF 拒绝)")
		return b.failStep(ctx, sink, 0, "源码克隆失败:"+cerr.Error())
	}
	if resolved != nil && resolved.CommitShort != "" && b.recordCommit != nil {
		b.recordCommit(ctx, r.ID, resolved.CommitShort, resolved.CommitTime, resolved.CommitMessage)
	}
	commitTag := resolved.CommitShort
	if commitTag == "" {
		commitTag = "latest"
	}
	_ = sink.Log(ctx, streamStdout, 0, "已克隆 "+proj.RepoURL+" @ "+commitTag)
	if err := sink.StepDone(ctx, 0, run.StepSuccess); err != nil {
		return err
	}

	// ---- 步骤 1:构建(image/jar/dist)----
	if canceled(ctx) {
		return b.cancelAt(ctx, sink, 1)
	}
	if err := sink.StepRunning(ctx, 1); err != nil {
		return err
	}
	localTag, artifact, berr := b.build(ctx, sink, 1, proj, settings.Build, workspace, commitTag)
	if berr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return b.cancelAt(ctx, sink, 1)
		}
		return b.failStep(ctx, sink, 1, "构建失败:"+berr.Error())
	}
	if err := sink.StepDone(ctx, 1, run.StepSuccess); err != nil {
		return err
	}

	// ---- 步骤 2(可选):推送镜像 ----
	if willPush {
		if canceled(ctx) {
			return b.cancelAt(ctx, sink, 2)
		}
		if err := sink.StepRunning(ctx, 2); err != nil {
			return err
		}
		remoteTag, pdigest, perr := b.push(ctx, sink, 2, localTag, registry, proj, commitTag)
		if perr != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return b.cancelAt(ctx, sink, 2)
			}
			return b.failStep(ctx, sink, 2, "镜像推送失败:"+perr.Error())
		}
		// 推送后产物引用改为远端 tag,digest 用推送后(repoDigest)的。
		artifact.Reference = remoteTag
		if pdigest != "" {
			if artifact.Metadata == nil {
				artifact.Metadata = map[string]any{}
			}
			artifact.Metadata["digest"] = pdigest
		}
		if err := sink.StepDone(ctx, 2, run.StepSuccess); err != nil {
			return err
		}
	}

	// ---- 自定义脚本步骤(Story 8-2):按声明顺序在隔离容器内逐个执行 ----
	for i, cs := range customSteps {
		ordinal := scriptStepBase + i
		if canceled(ctx) {
			return b.cancelAt(ctx, sink, ordinal)
		}
		if err := sink.StepRunning(ctx, ordinal); err != nil {
			return err
		}
		// env 注入对齐统一口径(见 buildArgs 注释):运行参数 → 流水线级构建变量 → 步骤自身 env
		// (同名覆盖),与 DAG script 节点同序。本路径不引入 $PIPEWRIGHT_ENV 传值(阶段级特性)。
		base := append(runParamsAsEnv(r.Trigger.Params), settings.Build.Vars...)
		cs.Env = append(base, cs.Env...)
		serr := b.runScriptStep(ctx, sink, ordinal, cs, workspace)
		if serr != nil {
			if errors.Is(serr, run.ErrCanceled) || errors.Is(ctx.Err(), context.Canceled) {
				return b.cancelAt(ctx, sink, ordinal)
			}
			return b.failStep(ctx, sink, ordinal, "自定义步骤「"+cs.Name+"」失败")
		}
		if err := sink.StepDone(ctx, ordinal, run.StepSuccess); err != nil {
			return err
		}
	}

	// 成功路径:emit 真实产物(去掉 stub 标记)。best-effort:落库失败仅忽略。
	if artifact != nil {
		_ = sink.EmitArtifact(ctx, *artifact)
	}

	// 构建后清悬空镜像(Story 8-17):防中控机镜像缓存随重复构建无限增长。
	// best-effort、只清 dangling、绝不影响构建结果(已 success);经构建步骤序号喂日志。
	b.pruneImagesBestEffort(ctx, b.lineSink(sink, len(steps)-1))
	// 产物镜像轮转(磁盘治理:每项目保留最近 N 个本地 tag;与 DAG 路径同口径):best-effort。
	b.rotateBuildImages(context.WithoutCancel(ctx), proj, settings.Build.Target, commitTag, b.lineSink(sink, len(steps)-1))
	return nil
}

// resolve 取该 run 的项目 + 构建配置(经注入服务)。任一依赖缺失即返回错误(诚实失败)。
func (b *Builder) resolve(ctx context.Context, r *run.Run) (*project.Project, *pipeline.Settings, error) {
	if b.projects == nil || b.settings == nil {
		return nil, nil, errors.New("builder 依赖未装配")
	}
	if r == nil || strings.TrimSpace(r.ProjectID) == "" {
		return nil, nil, errors.New("运行缺少项目引用")
	}
	proj, err := b.projects.Get(ctx, r.ProjectID)
	if err != nil {
		return nil, nil, fmt.Errorf("项目不存在或不可读")
	}
	settings, err := b.settings.Get(ctx, r.ProjectID)
	if err != nil {
		return nil, nil, fmt.Errorf("构建配置不可读")
	}
	return proj, settings, nil
}

// resolveRegistry 取镜像产物应推送的仓库:回退内置本地 registry(装配且启用时),
// 让产物引用成为任意目标机可 pull 的远端 tag(补齐「本地 tag 只在构建机有效」的缺口)。
// 未装配/未启用 → nil(不推送;push_image 节点仍可用节点级 registryUrl 显式指定仓库)。
func (b *Builder) resolveRegistry(ctx context.Context) *pipeline.ImageRegistry {
	if b.builtinRegistry != nil {
		if addr, ok := b.builtinRegistry(ctx); ok && addr != "" {
			// Type=builtin 仅供展示/追溯;推送链路只用 URL(无凭据 → 跳过 login,匿名推内网 HTTP registry)。
			return &pipeline.ImageRegistry{Type: "builtin", URL: addr}
		}
	}
	return nil
}

// build 执行构建步骤,逐行喂日志。返回 local-tag(image 产物)+ 待 emit 的产物。
//
//   - 模型 A(dockerfile)或产物=image:docker build -f <DockerfilePath> [--target <t>] -t <local-tag> .
//   - 模型 B(toolchain)产 jar/dist:docker run --rm -v ws:/src -w /src <toolchain:ver> <build-cmd>;
//     对 image 产物退化为要求 Dockerfile(走模型 A 路径)。
func (b *Builder) build(ctx context.Context, sink run.StepSink, ordinal int, proj *project.Project, cfg pipeline.BuildConfig, workspace, commitTag string) (string, *run.Artifact, error) {
	onLine := b.lineSink(sink, ordinal)

	// 构建变量:非 secret → 明文 K=V;secret → vault.Reveal 明文 K=V(注入子进程,绝不回显值)。
	buildArgs, secretArgs := b.buildArgs(cfg.Vars)

	slug := slugify(proj.Name)

	switch cfg.ArtifactType {
	case pipeline.ArtifactImage:
		// image 产物:无论 model A/B 都要求 Dockerfile(模型 B 对 image 退化为 Dockerfile)。
		dockerfile := strings.TrimSpace(cfg.DockerfilePath)
		if dockerfile == "" {
			dockerfile = "Dockerfile"
		}
		// 构建上下文:默认仓库根(workspace);配了 Context(monorepo 子目录)则用该子目录。
		// dockerfilePath 与 context 都相对仓库根:故 context 非空时把 dockerfile 解析为相对
		// workspace 的绝对路径,避免 driver 把它再 join 到子目录 contextDir 下(致路径翻倍)。
		contextDir := workspace
		if c := strings.TrimSpace(cfg.Context); c != "" && c != "." {
			contextDir = filepath.Join(workspace, c)
			if !filepath.IsAbs(dockerfile) {
				dockerfile = filepath.Join(workspace, dockerfile)
			}
		}
		// 镜像逻辑名:项目 slug;多阶段 target 非空时并入(-<target> 后缀)。这让同项目多个
		// build_image 各指不同 target 时:本地 tag 互不冲突(可并行构建)、产物名即 push_image
		// 的远端默认镜像名也互不冲突(无需逐节点手配 imageName)。
		artName := imageArtName(slug, cfg.Target)
		localTag := localTagPrefix + "/" + artName + ":" + commitTag
		code, err := b.driver.Build(ctx, contextDir, dockerfile, strings.TrimSpace(cfg.Target), localTag, buildArgs, secretArgs, onLine)
		if err != nil && code < 0 {
			return "", nil, fmt.Errorf("构建器无法启动")
		}
		if code != 0 {
			return "", nil, ErrBuildFailed
		}
		// 元数据采集也回显执行的命令(「所有执行的命令可见」口径;接口无 onLine,故在调用点输出)。
		onLine(streamStdout, "$ "+b.driver.Binary()+" inspect --format {{json .}} "+localTag)
		digest, size, _ := b.driver.InspectImage(ctx, localTag)
		art := &run.Artifact{
			Type:      run.ArtifactImage,
			Name:      artName,
			Reference: localTag,
			SizeBytes: size,
			Metadata: map[string]any{
				"builder": b.driver.Binary(),
			},
		}
		if digest != "" {
			art.Metadata["digest"] = digest
		}
		return localTag, art, nil

	case pipeline.ArtifactJAR, pipeline.ArtifactDist:
		// 模型 B:工具链镜像挂载工作区跑构建命令。
		image := toolchainImage(cfg.Toolchain)
		if image == "" {
			return "", nil, fmt.Errorf("未指定工具链镜像(toolchain.language/version)")
		}
		env := append(buildArgs, secretArgs...) // 工具链构建经 -e 注入(secret 回显只列 key)
		buildCmd := toolchainBuildCmd(cfg.ArtifactType)
		code, err := b.driver.RunToolchain(ctx, image, workspace, "/src", env, buildCmd, pipeline.Resource{}, onLine)
		if err != nil && code < 0 {
			return "", nil, fmt.Errorf("构建器无法启动")
		}
		if code != 0 {
			return "", nil, ErrBuildFailed
		}
		art := b.locateFileArtifact(cfg.ArtifactType, slug, workspace, onLine)
		return "", art, nil

	default:
		return "", nil, fmt.Errorf("不支持的产物类型 %q", cfg.ArtifactType)
	}
}

// push 执行镜像推送(3-5):login(口令经 stdin)→ tag → push → inspect 取推送后 digest。
// 远端 tag 约定 <registry-url>/<project-slug>:<commit7>(URL 去协议/尾斜杠)。
func (b *Builder) push(ctx context.Context, sink run.StepSink, ordinal int, localTag string, registry *pipeline.ImageRegistry, proj *project.Project, commitTag string) (string, string, error) {
	return b.pushImageTo(ctx, sink, ordinal, localTag, registry.URL, registry.CredentialID, slugify(proj.Name), commitTag)
}

// pushImageTo 是镜像推送的通用实现:把本地镜像 localTag 推送到 registryURL,远端引用为
// <registryURL 去协议/尾斜杠>/<imageName>:<tag>。可显式指定目标仓库凭据(credentialID;空 =
// 匿名/已登录)与远端镜像名/tag —— push_image 节点据此覆盖默认(registry + 项目 slug + commit 短 SHA)。
// login(口令经 stdin,绝不进 argv/日志)→ tag → push → inspect(取推送后 digest)。
func (b *Builder) pushImageTo(ctx context.Context, sink run.StepSink, ordinal int, localTag, registryURL, credentialID, imageName, tag string) (string, string, error) {
	onLine := b.lineSink(sink, ordinal)

	registryURL = strings.TrimSpace(registryURL)
	imageName = strings.Trim(strings.TrimSpace(imageName), "/")
	tag = strings.TrimSpace(tag)
	remoteTag := strings.TrimRight(stripScheme(registryURL), "/") + "/" + imageName + ":" + tag

	user, pass := b.revealRegistryCred(credentialID)
	// 登录(口令经 stdin,绝不进 argv/日志)。凭据缺失(user 空)时跳过登录,直接 tag/push
	// (匿名/已登录场景);仓库要求鉴权则 push 自身会失败并落失败日志。
	if user != "" {
		code, err := b.driver.Login(ctx, registryURL, user, pass, onLine)
		pass = "" // 口令用完即弃
		_ = pass
		if err != nil && code < 0 {
			return "", "", fmt.Errorf("构建器无法启动")
		}
		if code != 0 {
			return "", "", fmt.Errorf("仓库登录失败")
		}
	}

	if code, err := b.driver.Tag(ctx, localTag, remoteTag, onLine); err != nil && code < 0 {
		return "", "", fmt.Errorf("构建器无法启动")
	} else if code != 0 {
		return "", "", ErrBuildFailed
	}
	if code, err := b.driver.Push(ctx, remoteTag, onLine); err != nil && code < 0 {
		return "", "", fmt.Errorf("构建器无法启动")
	} else if code != 0 {
		return "", "", ErrBuildFailed
	}
	// 推送后 digest 采集同样回显命令(与 build 路径同口径)。
	onLine(streamStdout, "$ "+b.driver.Binary()+" inspect --format {{json .}} "+remoteTag)
	digest, _, _ := b.driver.InspectImage(ctx, remoteTag)
	return remoteTag, digest, nil
}

// ── env / build-arg 注入统一口径(各执行路径以本注释为准;调整语义先改这里,再同步各路径)──
//
//   - 规则一(脚本容器):凡执行用户脚本的隔离容器(DAG script 节点、旧路径自定义脚本步骤、阶段
//     post 步骤),env 注入序 = 运行参数 → 上游 job 输出(仅 DAG 同阶段有来源)→ 流水线级构建变量
//     (settings.Build.Vars,secret 在注入时经 vault.Reveal)→ 步骤自身 env → PIPEWRIGHT_ENV(系统,末位)。
//   - 规则二(构建):凡 docker build / 工具链构建(旧路径构建步骤、DAG build_image 节点,本地或
//     远程),构建变量一律作为 --build-arg / 工具链 -e 注入(消费方都是 b.build 的 cfg.Vars)。
//   - 规则三(非脚本节点):deploy_ssh / push_image / oss_upload / notify 消费节点配置,不注入 env。
//
// 节点级 env(nodeEnvVars:config.envVars 多行 KEY=value / YAML script.env 摊平串,一律非 secret;
// 敏感值走流水级变量或 PAC ${NAME})拼装点:脚本类 = scriptStepFromJob 的 step.Env(规则一末段)、
// build_image = runBuildImageJob 与 mesh 共享机分支的 cfg.Vars(规则二,排在流水级之后)。
//
// 优先级(docker run 中后出现的 -e 胜出):步骤自身 env > 构建变量 > 上游 job 输出 > 运行参数。
// secret 脱敏:登记在 httpapi registerProjectSecrets(per-run Masker),命令回显只列 key(maskKV)。

// buildArgs 把构建变量拆成非 secret(明文 K=V)与 secret(vault.Reveal 明文 K=V)。
// secret 明文即取即用,登记进 Masker 的脱敏由 sink 侧兜底;本包仅注入子进程不回显值。
func (b *Builder) buildArgs(vars []pipeline.BuildVar) (plain []string, secret []string) {
	for _, v := range vars {
		if v.Secret {
			if v.CredentialID == "" || b.vault == nil {
				continue
			}
			pt, err := b.vault.Reveal(v.CredentialID)
			if err != nil || pt == "" {
				continue
			}
			secret = append(secret, v.Key+"="+pt)
		} else {
			plain = append(plain, v.Key+"="+v.Value)
		}
	}
	return plain, secret
}

// revealToken 取项目主凭据(git token)明文(即取即用;失败返回空 → 匿名克隆,公开仓库友好)。
func (b *Builder) revealToken(credID string) string {
	if credID == "" || b.vault == nil {
		return ""
	}
	pt, err := b.vault.Reveal(credID)
	if err != nil {
		return ""
	}
	return pt
}

func (b *Builder) revealGitAuth(credID string) vault.GitAuth {
	if credID == "" || b.vault == nil {
		return vault.GitAuth{}
	}
	auth, err := b.vault.GetGitAuth(credID)
	if err != nil {
		return vault.GitAuth{}
	}
	return auth
}

// revealRegistryCred 取仓库凭据明文并解析为 user/password。凭据约定以 "user:password" 存储;
// 无冒号时整串作为口令、user 空(匿名/token 场景由调用方处理)。失败返回空。
func (b *Builder) revealRegistryCred(credID string) (string, string) {
	if credID == "" || b.vault == nil {
		return "", ""
	}
	pt, err := b.vault.Reveal(credID)
	if err != nil || pt == "" {
		return "", ""
	}
	if i := strings.Index(pt, ":"); i >= 0 {
		return pt[:i], pt[i+1:]
	}
	return "", pt
}

// locateFileArtifact 在工作区定位 jar/dist 产物文件/目录,算 size,构造产物。定位不到时
// 退化为工作区根引用、size=0(产物仍 emit,不致命)。
func (b *Builder) locateFileArtifact(artifactType, slug, workspace string, onLine func(stream, line string)) *run.Artifact {
	switch artifactType {
	case pipeline.ArtifactJAR:
		if p := findFirst(workspace, ".jar"); p != "" {
			size := fileSize(p)
			onLine(streamStdout, "产物:"+filepath.Base(p)+"("+itoa(size)+" bytes)")
			art := &run.Artifact{
				Type: run.ArtifactJar, Name: slug, Reference: filepath.Base(p), SizeBytes: size,
				Metadata: map[string]any{"builder": b.driver.Binary(), "path": filepath.Base(p)},
			}
			// 制品库:把 jar 真字节归档,reference 改存句柄(供部署取真字节);未配则保持占位。
			b.storeJarBytes(art, p, "", onLine)
			return art
		}
	case pipeline.ArtifactDist:
		// 常见 dist 输出目录:dist / build / out。
		for _, d := range []string{"dist", "build", "out"} {
			full := filepath.Join(workspace, d)
			if isDir(full) {
				size := dirSize(full)
				onLine(streamStdout, "产物目录:"+d+"/("+itoa(size)+" bytes)")
				art := &run.Artifact{
					Type: run.ArtifactDist, Name: slug + "-dist", Reference: d + "/", SizeBytes: size,
					Metadata: map[string]any{"builder": b.driver.Binary(), "path": d + "/"},
				}
				// 制品库:把 dist 目录归档(旧路径无显式配置 → 默认 tar + 去顶层,行为不变)。
				b.storeDistDir(art, full, "", "", onLine)
				return art
			}
		}
	}
	// 退化:未定位到产物(仍 emit 一条记录,metadata 标注 located=false 便于诊断)。
	t := run.ArtifactJar
	if artifactType == pipeline.ArtifactDist {
		t = run.ArtifactDist
	}
	return &run.Artifact{
		Type: t, Name: slug, Reference: slug, SizeBytes: 0,
		Metadata: map[string]any{"builder": b.driver.Binary(), "located": false},
	}
}

// lineSink 返回一个把 (stream, line) 转喂 sink.Log 的回调(绑定步骤 ordinal)。best-effort。
func (b *Builder) lineSink(sink run.StepSink, ordinal int) func(stream, line string) {
	return func(stream, line string) {
		_ = sink.Log(context.Background(), stream, ordinal, line)
	}
}

// ---- 失败/取消归一辅助 ----

// failPlan 在尚未 Plan 时的早失败:声明单步、置 failed、写失败日志、返回错误。
func (b *Builder) failPlan(ctx context.Context, sink run.StepSink, stepName, msg string) error {
	if err := sink.Plan(ctx, []run.StepDecl{{Name: stepName}}); err == nil {
		_ = sink.StepRunning(ctx, 0)
		_ = sink.Log(ctx, streamError, 0, msg)
		_ = sink.StepDone(ctx, 0, run.StepFailed)
	}
	_ = sink.SetFailureLog(ctx, msg)
	return ErrBuildFailed
}

// failStep 置某步 failed + 写真实尾部失败日志(供 AI 诊断;脱敏由消费侧)+ 返回错误。
func (b *Builder) failStep(ctx context.Context, sink run.StepSink, ordinal int, msg string) error {
	_ = sink.StepDone(ctx, ordinal, run.StepFailed)
	_ = sink.SetFailureLog(ctx, msg)
	return ErrBuildFailed
}

// cancelAt 在 ctx 取消时置某步 failed 并返回 run.ErrCanceled(worker 归一为 failed 终态)。
func (b *Builder) cancelAt(ctx context.Context, sink run.StepSink, ordinal int) error {
	_ = sink.StepDone(context.Background(), ordinal, run.StepFailed)
	return run.ErrCanceled
}

// canceled 报告 ctx 是否已取消。
func canceled(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}

// ---- 纯函数辅助 ----

// toolchainImage 据工具链(language/version)推容器镜像名(language:version);language 空 → ""。
func toolchainImage(tc pipeline.Toolchain) string {
	lang := strings.TrimSpace(tc.Language)
	if lang == "" {
		return ""
	}
	ver := strings.TrimSpace(tc.Version)
	if ver == "" {
		ver = "latest"
	}
	return lang + ":" + ver
}

// toolchainBuildCmd 据产物类型给一个保守的默认构建命令(模型 B)。真实构建命令未来可由配置驱动;
// 本期按产物类型给业界最常见命令(jar=mvn package;dist=npm run build),容器内执行。
func toolchainBuildCmd(artifactType string) []string {
	switch artifactType {
	case pipeline.ArtifactJAR:
		return []string{"mvn", "-B", "-DskipTests", "package"}
	case pipeline.ArtifactDist:
		return []string{"sh", "-c", "npm install && npm run build"}
	default:
		return []string{"true"}
	}
}

// stripScheme 去掉 URL 的 http(s):// 前缀(镜像 tag 不含协议)。
func stripScheme(u string) string {
	u = strings.TrimSpace(u)
	u = strings.TrimPrefix(u, "https://")
	u = strings.TrimPrefix(u, "http://")
	return u
}

// imageArtName 是镜像产物的逻辑名:项目 slug + 多阶段 target 后缀(本地/共享机/回收侧同构,
// 见 build() artName 注释)。target 空时即裸 slug(历史行为)。
func imageArtName(slug, target string) string {
	if t := strings.TrimSpace(target); t != "" {
		return slug + "-" + slugify(t)
	}
	return slug
}

// Slugify 是 slugify 的导出版(维护手动清理按项目名重构镜像保留集时用)。
func Slugify(s string) string { return slugify(s) }

// slugify 把项目名归一为引用安全的小写 slug(非字母数字折成 '-';空 → "app")。
func slugify(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "app"
	}
	return out
}

// findFirst 递归查工作区下首个以 suffix 结尾的文件,返回绝对路径(未找到 → "")。
func findFirst(root, suffix string) string {
	var found string
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || found != "" || info == nil {
			return nil
		}
		if !info.IsDir() && strings.HasSuffix(info.Name(), suffix) {
			found = p
			return filepath.SkipDir
		}
		return nil
	})
	return found
}

// fileSize 取文件字节大小(失败 → 0)。
func fileSize(p string) int64 {
	if fi, err := os.Stat(p); err == nil {
		return fi.Size()
	}
	return 0
}

// isDir 报告路径是否为目录。
func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// dirSize 递归累加目录下所有文件字节大小(失败的项跳过)。
func dirSize(root string) int64 {
	var total int64
	_ = filepath.Walk(root, func(_ string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total
}
