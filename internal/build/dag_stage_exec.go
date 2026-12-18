package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/huangchengsir/pipewright/internal/dag"
	"github.com/huangchengsir/pipewright/internal/dagrun"
	"github.com/huangchengsir/pipewright/internal/deploy"
	"github.com/huangchengsir/pipewright/internal/hookinvocation"
	"github.com/huangchengsir/pipewright/internal/notify"
	"github.com/huangchengsir/pipewright/internal/pipeline"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/vault"
)

// dag_stage_exec.go 是 DAG 调度器(dagrun)的**真实阶段执行器**(Epic 8 · Story 8-2)。
//
// dagrun.Runner 按阶段 DAG 编排;本文件提供「单个阶段怎么执行」的真实实现:复用 Builder 的
// 容器基建(cloner + driver.RunToolchain)在隔离容器内真实跑 script 类型 job 的命令,而非 stub。
//
// 执行模型(自包含、并行安全):每个含 script job 的阶段**独立克隆一份临时工作区**(即用即销),
// 在其中按 job 声明序逐个执行 script job 的命令(多行 → set -e 单脚本 → 容器内 sh -c)。
// 不同阶段并行执行时各持各的工作区,互不干扰;宿主零落地(RunToolchain = docker run --rm)。
//
// job.Config 取值(对齐前端节点表单的 script 类型字段):image(必填)、commands(多行,必填)、
// workDir(可选,相对工作区根)。非 script/custom 类型的 job 本期不做真实执行(build_image/
// push_image/deploy_ssh 的真实化是后续 increment),仅打一行诚实占位日志后放行——**不冒充**
// 真实构建/部署。
//
// 安全边界(复用 runScriptStep 的铁律):脚本只在隔离容器跑、绝不在宿主执行;命令注入防护
// (宿主侧 array,用户命令仅容器内 sh 解释);ctx 取消即 kill;secret 注入但出网/落库脱敏。
//
// 工作区共享(跨阶段复用同一 clone)是性能优化项,留后续;本期每阶段独立 clone 以求简单与并行安全。

// scriptJobTypes 是会触发真实容器执行的 job 类型。build_nodejs/build_java/build_golang/build_python
// 是「按语言区分」的构建模板节点(本质是带预填镜像+命令的 script;旧 build_frontend/build_backend
// 键保留兼容存量流水线);templated 是「用户自定义节点」(参数 + 命令模板),渲染 {{参数}} 后同样
// 在隔离容器跑。全部按 script 路径执行(容器跑 + 收 artifactPath 产物)。
func isScriptJob(jobType string) bool {
	t := strings.TrimSpace(jobType)
	switch t {
	case pipeline.StepTypeScript, "custom", "templated",
		"build_frontend", "build_backend", // 旧模板键(存量兼容,已从目录移除)
		"build_nodejs", "build_java", "build_golang", "build_python":
		return true
	}
	return false
}

// tplPlaceholder 匹配 {{key}} 占位(key 为标识符)。自定义节点参数渲染用。
var tplPlaceholder = regexp.MustCompile(`\{\{\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*\}\}`)

// templateContext 收集自定义节点的渲染上下文:config 里的字符串值 + 自由「参数表」(params 字段,
// 每行 `key=value` 或 `key: value`)。参数完全自由(用户随便定义键),不锁死 schema。
func templateContext(cfg map[string]any) map[string]string {
	ctx := make(map[string]string, len(cfg)+4)
	for k, v := range cfg {
		if s, ok := v.(string); ok {
			ctx[k] = s
		}
	}
	for _, line := range splitCommands(cfgString(cfg, "params")) {
		i := strings.IndexAny(line, "=:")
		if i <= 0 {
			continue
		}
		if k := strings.TrimSpace(line[:i]); k != "" {
			ctx[k] = strings.TrimSpace(line[i+1:])
		}
	}
	return ctx
}

// renderTemplate 把 {{key}} 替换为 ctx[key]。未知占位原样保留(不报错;$ENV 交给容器内 shell;
// 无 {{ 则零开销直返)。ctx 由 templateContext 收集(config 字段 + params 自由参数)。
func renderTemplate(tpl string, ctx map[string]string) string {
	if tpl == "" || !strings.Contains(tpl, "{{") {
		return tpl
	}
	return tplPlaceholder.ReplaceAllStringFunc(tpl, func(m string) string {
		key := tplPlaceholder.FindStringSubmatch(m)[1]
		if v, ok := ctx[key]; ok {
			return v
		}
		return m
	})
}

// isDeployJob 判断是否「部署」类节点(deploy_ssh 主机部署 / deploy_container 容器部署 /
// deploy_static 网关静态发布;旧 deploy_frontend 前端部署模板保留兼容存量流水线)。
// 四者共用 runDeployJob → deploy.Service。
func isDeployJob(jobType string) bool {
	t := strings.TrimSpace(jobType)
	return t == "deploy_ssh" || t == "deploy_frontend" || t == "deploy_container" || t == "deploy_static"
}

// isBuildImageJob 判断是否「构建产物(镜像/JAR/dist)」节点(画布 build_image 类型)。
func isBuildImageJob(jobType string) bool {
	return strings.TrimSpace(jobType) == "build_image"
}

// NewStageExecutor 返回一个复用 Builder 容器基建的真实 dagrun.StageExecutor。
// 仅对 script/custom 类型 job 做真实容器执行;其余类型打占位日志放行。
// reportSink 可选(nil = 不持久化测试报告,但质量门禁阻断仍生效;Story 8-6 / FR-8-6)。
func NewStageExecutor(b *Builder, reportSink TestReportSink) dagrun.StageExecutor {
	return func(ctx context.Context, r *run.Run, stage pipeline.Stage, rep dagrun.StageReporter) error {
		// 执行机器可见性:本地执行器的所有 job 都发生在控制机本机。阶段开头显式打一行,
		// 与远程路径的「→ 构建机:<名字>」对齐——运行日志里每段执行都能看出调度在哪台机器。
		if len(stage.Jobs) > 0 {
			_ = rep.Log(ctx, streamStdout, "→ 执行机器:本机(控制机)")
		}
		// 流水线即代码变量(仓库 YAML 声明、「变量与缓存」填值):先做 required 拦截
		// (缺必填变量 → 本阶段诚实失败并列出变量名),再替换本阶段 ${NAME} 占位符。
		if miss := b.applyStagePacVars(ctx, r, &stage); len(miss) > 0 {
			_ = rep.Log(ctx, streamError, "流水线变量缺失:"+strings.Join(miss, ", ")+"(required: true,未在「变量与缓存」填写)")
			return ErrBuildFailed
		}
		scriptJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		buildImageJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		deployJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		healthJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		notifyJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		ossUploadJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		ecsPowerJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		pushImageJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		meshJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		pushedSourceJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		waitJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		aiTestJobs := make([]pipeline.Job, 0, len(stage.Jobs))
		for _, jb := range stage.Jobs {
			switch {
			case isScriptJob(jb.Type):
				scriptJobs = append(scriptJobs, jb)
			case isBuildImageJob(jb.Type):
				buildImageJobs = append(buildImageJobs, jb)
			case isPushImageJob(jb.Type):
				pushImageJobs = append(pushImageJobs, jb)
			case isDeployJob(jb.Type):
				deployJobs = append(deployJobs, jb)
			case strings.TrimSpace(jb.Type) == "health_check":
				healthJobs = append(healthJobs, jb)
			case strings.TrimSpace(jb.Type) == "notify":
				notifyJobs = append(notifyJobs, jb)
			case isObjectUploadJob(jb.Type):
				ossUploadJobs = append(ossUploadJobs, jb)
			case isEcsPowerJob(jb.Type):
				ecsPowerJobs = append(ecsPowerJobs, jb)
			case isAITestJob(jb.Type):
				aiTestJobs = append(aiTestJobs, jb)
			case isMeshPushJob(jb.Type) || isMeshTriggerJob(jb.Type):
				meshJobs = append(meshJobs, jb)
			case isPushedSourceJob(jb.Type):
				pushedSourceJobs = append(pushedSourceJobs, jb)
			case isWaitJob(jb.Type):
				waitJobs = append(waitJobs, jb)
			}
		}

		needsBuild := len(scriptJobs) > 0 || len(buildImageJobs) > 0
		// 没有任何可执行节点(script/build_image/deploy/health_check/notify/oss_upload/push_image/
		// mesh_push/mesh_trigger/pushed_source/wait/ecs_power/ai_test)且无 post → 诚实占位放行。
		if !needsBuild && len(deployJobs) == 0 && len(healthJobs) == 0 && len(notifyJobs) == 0 &&
			len(ossUploadJobs) == 0 && len(pushImageJobs) == 0 && len(meshJobs) == 0 &&
			len(pushedSourceJobs) == 0 && len(waitJobs) == 0 && len(ecsPowerJobs) == 0 &&
			len(aiTestJobs) == 0 && len(stage.Post) == 0 {
			for _, jb := range stage.Jobs {
				_ = rep.JobRunning(ctx, jb.ID)
				jr := rep.JobReporter(jb.ID)
				if strings.TrimSpace(jb.Type) == "git_source" {
					for _, line := range gitSourceLogLines(jb, r) {
						_ = jr.Log(ctx, streamStdout, line)
					}
				} else {
					_ = jr.Log(ctx, streamStdout, fmt.Sprintf("· %s(%s)— 真实执行未接入;本阶段放行", jb.Name, jb.Type))
				}
				_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
			}
			if len(stage.Jobs) == 0 {
				_ = rep.Log(ctx, streamStdout, fmt.Sprintf("阶段「%s」无 job", stage.Name))
			}
			return nil
		}

		sink := &reporterSink{rep: rep}
		hasPost := len(stage.Post) > 0
		// 阶段内 job 级 DAG:多 job(且都带 ID)或任一 job 声明 needs → 按 job 级 DAG 并发调度
		// (无依赖 job 并行,对齐画布「并行节点(无 needs)」语义;有 needs 的 job 等其全部上游成功后
		// 再跑;各 job 独立克隆工作区以保并发安全)。单 job 阶段沿用既有路径(零额外克隆)。
		// 要求都带 ID:DAG 需唯一节点 ID 建图(生产侧保存流水线时 job 必有 ID);无 ID(测试/异常数据)
		// 退回既有类型分组路径以防建图失败。
		// 注:无 needs 的同阶段 job 现按「并行」跑(各自独立工作区);若需「串行 + 共享 env/产物」,应给
		// 下游 job 显式声明 needs(画布「串行节点」),与 UI 的串/并语义一致。
		hasJobDAG := stageHasJobNeeds(stage.Jobs) || (len(stage.Jobs) > 1 && allJobsHaveIDs(stage.Jobs))

		// 工作区:
		//  - 非 DAG 路径:有 script/build_image **或** 有 post 步骤时克隆一份阶段工作区(沿用既有语义)。
		//  - DAG 路径:job 各自克隆独立工作区,阶段级工作区仅 post 步骤(在其中跑)才需要。
		// 纯部署/通知阶段无工作区。proj/settings 在 needsBuild||hasPost 时解析(两路径都可能用到)。
		var (
			proj      *project.Project
			settings  *pipeline.Settings
			workspace string
			commitTag = "latest"
		)
		if needsBuild || hasPost {
			p, s, perr := b.resolve(ctx, r)
			if perr != nil {
				_ = rep.Log(ctx, streamError, "无法加载项目构建配置:"+perr.Error())
				return ErrBuildFailed
			}
			proj, settings = p, s
		}

		// 推送镜像节点声明:同阶段内被 push_image 引用的 build_image 跳过「按环境 registry 自动推送」,
		// 改按该节点声明的目标推送。推送仍在 build_image 内完成(它持有本地 tag,且产物引用须在
		// EmitArtifact 前改写为远端引用,部署节点才能 pull);push_image 节点自身只校验目标并播报。
		pushPlans := b.pushPlansByBuildNode(ctx, stage.Jobs, settings, r)
		needStageWS := hasPost || (needsBuild && !hasJobDAG)
		if needStageWS {
			ws, mkErr := mkTempWorkspace()
			if mkErr != nil {
				_ = rep.Log(ctx, streamError, "创建临时工作区失败:"+mkErr.Error())
				return ErrBuildFailed
			}
			workspace = ws
			defer func() { _ = os.RemoveAll(workspace) }() // 宿主零污染

			if proj != nil && proj.SourceType == project.SourceTypePushed {
				// 「被推送源」项目:工作区物化推送修订的 file 条目(替代 git 克隆);
				// commitTag 取修订标签(build_image 等下游本地 tag 语义对齐)。
				label, merr := b.materializePushedWorkspace(ctx, r, workspace, rep)
				if merr != nil {
					return merr
				}
				commitTag = label
			} else {
				auth := b.revealGitAuth(proj.CredentialID)
				resolved, cerr := b.cloner.Clone(ctx, proj.RepoURL, auth, r.Trigger.Branch, r.Trigger.Commit, workspace)
				auth = vault.GitAuth{}
				if cerr != nil {
					if errors.Is(ctx.Err(), context.Canceled) {
						return run.ErrCanceled
					}
					_ = rep.Log(ctx, streamError, "源码克隆失败(鉴权/网络/ref 不存在或被 SSRF 拒绝)")
					return ErrBuildFailed
				}
				if resolved != nil && resolved.CommitShort != "" {
					commitTag = resolved.CommitShort
					if b.recordCommit != nil {
						b.recordCommit(ctx, r.ID, resolved.CommitShort, resolved.CommitTime, resolved.CommitMessage)
					}
				}
			}
			// 跨阶段产物传递:把上游阶段已归档的 jar/dist 真字节恢复回本阶段新工作区的原相对路径,
			// 使「构建/打包/部署」拆成独立串行阶段时,下游(如 build_image)仍能拿到上游产物。
			// best-effort(首阶段无上游产物即 no-op;失败仅记日志,不阻断)。
			b.restorePriorArtifacts(ctx, r, workspace, rep)
		}

		// 阶段主体(job 执行):捕获错误而非提前返回,以便其后无论成败都按条件跑 post 步骤。
		jobErr := func() error {
			// 旁挂服务(P1):阶段声明 services 时,起服务容器到临时网络,脚本容器加入同网按服务名互访;
			// 阶段结束(成败/取消)拆除。驱动不支持容器网络能力 → 直接失败(不在缺依赖下假跑)。
			// 两条执行路径(DAG / 类型分组)共用,故提到分支之前。
			var svcNetwork string
			if needsBuild && len(stage.Services) > 0 {
				net, ok := b.startStageServices(ctx, r, stage, rep)
				if !ok {
					return ErrBuildFailed
				}
				svcNetwork = net
				defer b.stopStageServices(context.WithoutCancel(ctx), r, stage, net, rep)
			}

			// ── 阶段内 job 级 DAG 路径:按 job 依赖并发调度,无依赖 job 并行、各自独立工作区 ──
			if hasJobDAG {
				return b.runStageJobsDAG(ctx, r, stage, rep, sink, proj, settings, svcNetwork, pushPlans, reportSink)
			}

			// ── 既有路径(零行为变化):类型分组串行,共用单一阶段工作区 ──
			if needsBuild {
				// 步骤输出→下游变量(P1):同阶段 job 间经 $PIPEWRIGHT_ENV 文件传值,carriedEnv 累积注入后续 job。
				var carriedEnv []pipeline.BuildVar
				for _, jb := range scriptJobs {
					if canceled(ctx) {
						return run.ErrCanceled
					}
					_ = rep.JobRunning(ctx, jb.ID)
					jrep := rep.JobReporter(jb.ID)
					jsink := &reporterSink{rep: jrep}
					step, verr := scriptStepFromJob(jb)
					if verr != nil {
						_ = jrep.Log(ctx, streamError, fmt.Sprintf("script job「%s」配置无效:%v", jb.Name, verr))
						_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
						return ErrBuildFailed
					}
					// 注入顺序:运行参数 → 上游 job 输出(carriedEnv)→ 流水线级变量(「变量与缓存」,
					// 含 secret,vault 即取即用)→ job 自身 env(后者覆盖同名)→ PIPEWRIGHT_ENV(系统,末位防覆盖)。
					base := append(runParamsAsEnv(r.Trigger.Params), carriedEnv...)
					if settings != nil && len(settings.Build.Vars) > 0 {
						base = append(base, settings.Build.Vars...)
					}
					step.Env = append(base, step.Env...)
					step.Env = append(step.Env, pipewrightEnvVar())
					// 旁挂服务网络:脚本容器加入,按服务名互访。
					if svcNetwork != "" {
						step.Resource.Network = svcNetwork
					}
					// 构建依赖缓存(#61):执行前恢复(暖构建)、成功后保存(best-effort,缓存问题绝不让构建失败)。
					// 任务级 timeout/retry(#63):零值时 runScriptStepWithOpts 退化为单次无超时执行(旧行为)。
					b.restoreJobCache(ctx, jrep, jb, r.Trigger.Branch, workspace)
					if err := b.runScriptStepWithOpts(ctx, jsink, 0, step, workspace); err != nil {
						_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
						return err // ErrBuildFailed / run.ErrCanceled
					}
					b.saveJobCache(ctx, jrep, jb, r.Trigger.Branch, workspace)
					// 捕获本 job 写入 $PIPEWRIGHT_ENV 的变量,供后续同阶段 job 引用。
					carriedEnv = append(carriedEnv, captureStageEnv(ctx, jrep, workspace)...)
					_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
				}

				for _, jb := range buildImageJobs {
					if canceled(ctx) {
						return run.ErrCanceled
					}
					_ = rep.JobRunning(ctx, jb.ID)
					jrep := rep.JobReporter(jb.ID)
					jsink := &reporterSink{rep: jrep}
					if err := b.runBuildImageJob(ctx, jsink, jrep, jb, stage.Name, proj, settings, workspace, commitTag, pushPlans[jb.Name]); err != nil {
						_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
						return err
					}
					_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
				}

				b.collectScriptArtifacts(ctx, scriptJobs, workspace, slugify(proj.Name), stage.Name, rep)
				if err := collectStageReport(ctx, reportSink, r, stage, localReportReader(workspace), rep); err != nil {
					return err
				}
			}

			// ── 推送镜像节点(push_image):镜像已随来源 build_image 节点按本节点声明的目标推送完成,
			// 此处校验目标可用性并播报结果(失败令阶段失败,阻断下游)──
			for _, jb := range pushImageJobs {
				if canceled(ctx) {
					return run.ErrCanceled
				}
				_ = rep.JobRunning(ctx, jb.ID)
				jrep := rep.JobReporter(jb.ID)
				if err := b.runPushImageJob(ctx, jrep, jb, r, settings); err != nil {
					_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
					return err
				}
				_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
			}

			// ── OSS 上传节点(oss_upload):把上游节点产出的产物上传到对象存储(失败令阶段失败)──
			for _, jb := range ossUploadJobs {
				if canceled(ctx) {
					return run.ErrCanceled
				}
				_ = rep.JobRunning(ctx, jb.ID)
				jrep := rep.JobReporter(jb.ID)
				if err := b.runOssUploadJob(ctx, jrep, jb, r); err != nil {
					_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
					return err
				}
				_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
			}

			// ── ECS 开关机节点(ecs_power):对所选阿里云 ECS 实例开机/关机(关机固定节省停机
			// 模式;控制机本地执行,不依赖目标机在线;失败令阶段失败)──
			for _, jb := range ecsPowerJobs {
				if canceled(ctx) {
					return run.ErrCanceled
				}
				_ = rep.JobRunning(ctx, jb.ID)
				jrep := rep.JobReporter(jb.ID)
				if err := b.runEcsPowerJob(ctx, jrep, jb, r); err != nil {
					_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
					return err
				}
				_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
			}

			// ── AI 测试节点(ai_test):控制面执行;需求源按 run revision 克隆到临时目录读取
			// (DAG/串行/远程混合三路径统一语义,不依赖各路径 workspace 生命周期)──
			for _, jb := range aiTestJobs {
				if canceled(ctx) {
					return run.ErrCanceled
				}
				_ = rep.JobRunning(ctx, jb.ID)
				jrep := rep.JobReporter(jb.ID)
				if err := b.runAITestJobWithClone(ctx, jrep, jb, r, stage, reportSink); err != nil {
					_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
					return err
				}
				_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
			}

			// ── 推送源节点(pushed_source):解析修订并把条目登记为本 run 产物(下游 deploy 沿
			// 既有 artifactJob/artifactName 绑定消费;失败令阶段失败)──
			for _, jb := range pushedSourceJobs {
				if canceled(ctx) {
					return run.ErrCanceled
				}
				_ = rep.JobRunning(ctx, jb.ID)
				jrep := rep.JobReporter(jb.ID)
				if err := b.runPushedSourceJob(ctx, jrep, jb, stage, r); err != nil {
					_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
					return err
				}
				_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
			}

			// ── 集群节点(mesh_push / mesh_trigger):经 EasyTier 与对端交互(失败令阶段失败)──
			for _, jb := range meshJobs {
				if canceled(ctx) {
					return run.ErrCanceled
				}
				_ = rep.JobRunning(ctx, jb.ID)
				jrep := rep.JobReporter(jb.ID)
				var err error
				if isMeshPushJob(jb.Type) {
					err = b.runMeshPushJob(ctx, jrep, jb, r)
				} else {
					err = b.runMeshTriggerJob(ctx, jrep, jb, r, stage)
				}
				if err != nil {
					_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
					return err
				}
				_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
			}

			// ── 部署节点(deploy_ssh / deploy_container):把本 run 已产出的产物经 SSH 部署到目标机(中途部署,不动 run 终态)──
			for _, jb := range deployJobs {
				if canceled(ctx) {
					return run.ErrCanceled
				}
				_ = rep.JobRunning(ctx, jb.ID)
				jrep := rep.JobReporter(jb.ID)
				if err := b.runDeployJob(ctx, jrep, jb, r.ID, r.Trigger.Params); err != nil {
					_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
					return err
				}
				_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
			}

			// ── 等待节点(wait):sleep 固定秒数解决部署时序(如等上游服务就绪再健康检查);
			// 手动跳过 → step 落 skipped 但放行下游(跳过非失败)──
			for _, jb := range waitJobs {
				if canceled(ctx) {
					return run.ErrCanceled
				}
				_ = rep.JobRunning(ctx, jb.ID)
				jrep := rep.JobReporter(jb.ID)
				skipped, werr := b.runWaitJob(ctx, rep, jrep, jb, r.ID, stage.Name)
				switch {
				case werr != nil:
					_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
					return werr
				case skipped:
					_ = rep.JobDone(ctx, jb.ID, run.StepSkipped)
				default:
					_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
				}
			}

			// ── 健康检查节点(health_check):对目标机做健康探测,失败令阶段失败 ──
			for _, jb := range healthJobs {
				if canceled(ctx) {
					return run.ErrCanceled
				}
				_ = rep.JobRunning(ctx, jb.ID)
				jrep := rep.JobReporter(jb.ID)
				if err := b.runHealthCheckJob(ctx, jrep, jb, r.Trigger.Params); err != nil {
					_ = rep.JobDone(ctx, jb.ID, run.StepFailed)
					return err
				}
				_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
			}

			// ── 通知节点(notify):按节点配的渠道发通知(best-effort,不因通知失败而失败本阶段)──
			for _, jb := range notifyJobs {
				if canceled(ctx) {
					return run.ErrCanceled
				}
				_ = rep.JobRunning(ctx, jb.ID)
				b.runNotifyJobForStage(ctx, rep.JobReporter(jb.ID), jb, r, stage)
				_ = rep.JobDone(ctx, jb.ID, run.StepSuccess)
			}

			return nil
		}()

		// 阶段后置步骤(P1 · 对标 Jenkins post):无论 job 成败,按 condition 在同工作区跑清理/通知/归档
		// (best-effort,post 失败只记日志、不改阶段结果)。用 WithoutCancel,使取消/失败后清理仍能跑。
		if hasPost && workspace != "" {
			b.runStagePost(context.WithoutCancel(ctx), sink, r, stage, workspace, jobErr != nil, rep, settings)
		}
		// 构建后清悬空镜像(与 legacy Builder.Run 同口径):本阶段含 build_image 时,成败/取消都尽力清
		// 一次 dangling——失败构建同样积层缓存。类型分组与 job 级 DAG 两条路径在此统一收口。
		if len(buildImageJobs) > 0 {
			pctx := context.WithoutCancel(ctx)
			b.pruneImagesBestEffort(pctx, func(stream, line string) { _ = rep.Log(pctx, stream, line) })
		}
		return jobErr
	}
}

// defaultJobDAGConcurrency 是「阶段内 job 级 DAG」的并发上限。阶段之间已可能并行,故 job 级再
// 限一个较小上限,避免并发容器数无界放大拉爆宿主(0 = 由 dag 调度取节点数;这里给确定上限)。
const defaultJobDAGConcurrency = 4

// stageHasJobNeeds 报告阶段内是否有任一 job 声明了 job 级依赖(needs)。
// 有 → 走 job 级 DAG 并发调度;无 → 走既有类型分组串行(向后兼容)。
func stageHasJobNeeds(jobs []pipeline.Job) bool {
	for _, jb := range jobs {
		if len(jb.Needs) > 0 {
			return true
		}
	}
	return false
}

// allJobsHaveIDs 报告阶段内每个 job 都有非空 ID。job 级 DAG 调度需唯一节点 ID 建图;生产侧保存
// 流水线时 job 必有 ID,无 ID(仅测试/异常数据)时调用方退回既有类型分组路径以防 dag 建图失败。
func allJobsHaveIDs(jobs []pipeline.Job) bool {
	for _, jb := range jobs {
		if strings.TrimSpace(jb.ID) == "" {
			return false
		}
	}
	return true
}

// runStageJobsDAG 按「阶段内 job 级 DAG」并发执行该阶段的所有 job:无依赖的 job 并行跑、有 needs
// 的 job 等其全部上游成功后再跑(复用 dag.Graph.Schedule,与阶段级调度同一内核)。每个需工作区的
// job(script/build_image)各自克隆一份独立临时工作区以保并发安全;env 沿 needs 边传递(上游 job
// 写 $PIPEWRIGHT_ENV → 下游合并注入)。任一 job 有效失败/取消 → 阶段失败。
//
// 并发安全:工作区各 job 独立(Clone 本就被阶段级并行调用,已并发安全);日志经 sink 的运行级
// mutex 串行化;jobEnvOut 用 mutex 保护;buildcache/产物按 job 隔离键写入。
func (b *Builder) runStageJobsDAG(
	ctx context.Context,
	r *run.Run,
	stage pipeline.Stage,
	rep dagrun.StageReporter,
	sink *reporterSink,
	proj *project.Project,
	settings *pipeline.Settings,
	svcNetwork string,
	pushPlans map[string]imagePushPlan,
	reportSink TestReportSink,
) error {
	nodes := make([]dag.Node, 0, len(stage.Jobs))
	jobByID := make(map[string]pipeline.Job, len(stage.Jobs))
	for _, jb := range stage.Jobs {
		nodes = append(nodes, dag.Node{ID: jb.ID, Needs: jb.Needs})
		jobByID[jb.ID] = jb
	}
	g, gerr := dag.New(nodes)
	if gerr != nil {
		// 保存期已校验过;这里再失败属防御(数据异常)。
		_ = rep.Log(ctx, streamError, "阶段内 job 依赖图非法:"+gerr.Error())
		return ErrBuildFailed
	}

	var envMu sync.Mutex
	jobEnvOut := make(map[string][]pipeline.BuildVar, len(stage.Jobs)) // jobID → 该 job 产出的 env(供下游合并)

	runJob := func(ctx context.Context, id string) error {
		if canceled(ctx) {
			return run.ErrCanceled
		}
		jb := jobByID[id]
		// 收集上游(needs)产出的 env,按 needs 声明序合并(后者覆盖同名,与既有 carriedEnv 语义一致)。
		var upstreamEnv []pipeline.BuildVar
		if len(jb.Needs) > 0 {
			envMu.Lock()
			for _, dep := range jb.Needs {
				upstreamEnv = append(upstreamEnv, jobEnvOut[dep]...)
			}
			envMu.Unlock()
		}

		// 节点级 step:本 job 独占一个 step,日志/产物经 job 级 rep/sink 归到该节点 ordinal。
		_ = rep.JobRunning(ctx, jb.ID)
		jrep := rep.JobReporter(jb.ID)
		jsink := &reporterSink{rep: jrep}

		jobErr := func() error {
			switch {
			case isScriptJob(jb.Type):
				out, err := b.runScriptJobIsolated(ctx, jsink, jrep, r, jb, stage, proj, settings, svcNetwork, upstreamEnv, reportSink)
				if err != nil {
					return err
				}
				if len(out) > 0 {
					envMu.Lock()
					jobEnvOut[id] = out
					envMu.Unlock()
				}
				return nil
			case isBuildImageJob(jb.Type):
				return b.runBuildImageJobIsolated(ctx, jsink, jrep, r, jb, stage, proj, settings, pushPlans[jb.Name])
			case isDeployJob(jb.Type):
				return b.runDeployJob(ctx, jrep, jb, r.ID, r.Trigger.Params)
			case strings.TrimSpace(jb.Type) == "health_check":
				return b.runHealthCheckJob(ctx, jrep, jb, r.Trigger.Params)
			case isPushImageJob(jb.Type):
				return b.runPushImageJob(ctx, jrep, jb, r, settings)
			case strings.TrimSpace(jb.Type) == "notify":
				b.runNotifyJobForStage(ctx, jrep, jb, r, stage)
				return nil
			case isObjectUploadJob(jb.Type):
				return b.runOssUploadJob(ctx, jrep, jb, r)
			case isEcsPowerJob(jb.Type):
				return b.runEcsPowerJob(ctx, jrep, jb, r)
			case isAITestJob(jb.Type):
				return b.runAITestJobWithClone(ctx, jrep, jb, r, stage, reportSink)
			case isPushedSourceJob(jb.Type):
				return b.runPushedSourceJob(ctx, jrep, jb, stage, r)
			case isMeshPushJob(jb.Type):
				return b.runMeshPushJob(ctx, jrep, jb, r)
			case isMeshTriggerJob(jb.Type):
				return b.runMeshTriggerJob(ctx, jrep, jb, r, stage)
			case isWaitJob(jb.Type):
				// 等待节点:被手动跳过 → 哨兵(调用方转 skipped、非失败);到时/失败原样透出。
				skipped, werr := b.runWaitJob(ctx, rep, jrep, jb, r.ID, stage.Name)
				if werr != nil {
					return werr
				}
				if skipped {
					return errWaitSkipped
				}
				return nil
			default:
				_ = jrep.Log(ctx, streamStdout, fmt.Sprintf("· %s(%s)— 真实执行未接入;本节点放行", jb.Name, jb.Type))
				return nil
			}
		}()

		status := run.StepSuccess
		if jobErr != nil {
			status = run.StepFailed
			if errors.Is(jobErr, errWaitSkipped) {
				// 等待被手动跳过:step 如实落 skipped,但不算失败——下游节点照常放行。
				status = run.StepSkipped
				jobErr = nil
			}
		}
		_ = rep.JobDone(ctx, jb.ID, status)
		return jobErr
	}

	res := g.Schedule(ctx, runJob, dag.Options{MaxConcurrency: defaultJobDAGConcurrency})

	// 因上游失败/取消而从未执行的 job:显式标 skipped(其 runJob 未被调到,JobDone 未触发),
	// 使其在运行详情里如实显示「跳过」而非被阶段失败兜底成 failed。
	for _, jb := range stage.Jobs {
		switch res[jb.ID].Status {
		case dag.StatusSkipped, dag.StatusCanceled:
			_ = rep.JobDone(ctx, jb.ID, run.StepSkipped)
		}
	}

	if canceled(ctx) {
		return run.ErrCanceled
	}
	// 汇总:任一 job 失败(取消优先识别)→ 阶段失败。skipped 仅因上游失败,已由该上游失败反映。
	for _, jb := range stage.Jobs {
		nr := res[jb.ID]
		switch nr.Status {
		case dag.StatusFailed:
			if errors.Is(nr.Err, run.ErrCanceled) {
				return run.ErrCanceled
			}
			return ErrBuildFailed
		case dag.StatusCanceled:
			return run.ErrCanceled
		}
	}
	return nil
}

// cloneJobWorkspace 为单个 job 克隆一份独立的临时工作区(并发安全),并恢复本 run 已归档的上游产物。
// 返回 (workspace, commitTag, cleanup, err);调用方务必在用完后调用 cleanup()。失败时已自行清理。
func (b *Builder) cloneJobWorkspace(ctx context.Context, r *run.Run, proj *project.Project, rep dagrun.StageReporter) (string, string, func(), error) {
	ws, mkErr := mkTempWorkspace()
	if mkErr != nil {
		_ = rep.Log(ctx, streamError, "创建临时工作区失败:"+mkErr.Error())
		return "", "", func() {}, ErrBuildFailed
	}
	cleanup := func() { _ = os.RemoveAll(ws) }

	if proj != nil && proj.SourceType == project.SourceTypePushed {
		// 「被推送源」项目:物化推送修订 file 条目(替代 git 克隆),commitTag 取修订标签。
		label, merr := b.materializePushedWorkspace(ctx, r, ws, rep)
		if merr != nil {
			cleanup()
			return "", "", func() {}, merr
		}
		b.restorePriorArtifacts(ctx, r, ws, rep)
		return ws, label, cleanup, nil
	}

	auth := b.revealGitAuth(proj.CredentialID)
	resolved, cerr := b.cloner.Clone(ctx, proj.RepoURL, auth, r.Trigger.Branch, r.Trigger.Commit, ws)
	auth = vault.GitAuth{}
	if cerr != nil {
		cleanup()
		if errors.Is(ctx.Err(), context.Canceled) {
			return "", "", func() {}, run.ErrCanceled
		}
		_ = rep.Log(ctx, streamError, "源码克隆失败(鉴权/网络/ref 不存在或被 SSRF 拒绝)")
		return "", "", func() {}, ErrBuildFailed
	}
	commitTag := "latest"
	if resolved != nil && resolved.CommitShort != "" {
		commitTag = resolved.CommitShort
		if b.recordCommit != nil {
			b.recordCommit(ctx, r.ID, resolved.CommitShort, resolved.CommitTime, resolved.CommitMessage) // 同一 commit;并发重复记录幂等无害
		}
	}
	// 跨阶段 + 阶段内上游 job 产物:把本 run 已归档的 jar/dist 真字节恢复进本 job 工作区原相对路径。
	b.restorePriorArtifacts(ctx, r, ws, rep)
	return ws, commitTag, cleanup, nil
}

// runScriptJobIsolated 在独立工作区内执行单个 script 类 job(DAG 路径用)。返回该 job 写入
// $PIPEWRIGHT_ENV 的变量(供下游 needs 合并)。env 注入序见统一口径(builder.go buildArgs 注释):
// 运行参数 → 上游 job 输出 → 流水线级构建变量 → job 自身 env → PIPEWRIGHT_ENV。
// 产物 + 测试报告逐 job 收集/门禁。
func (b *Builder) runScriptJobIsolated(
	ctx context.Context,
	sink *reporterSink,
	rep dagrun.StageReporter,
	r *run.Run,
	jb pipeline.Job,
	stage pipeline.Stage,
	proj *project.Project,
	settings *pipeline.Settings,
	svcNetwork string,
	upstreamEnv []pipeline.BuildVar,
	reportSink TestReportSink,
) ([]pipeline.BuildVar, error) {
	ws, _, cleanup, err := b.cloneJobWorkspace(ctx, r, proj, rep)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	step, verr := scriptStepFromJob(jb)
	if verr != nil {
		_ = rep.Log(ctx, streamError, fmt.Sprintf("script job「%s」配置无效:%v", jb.Name, verr))
		return nil, ErrBuildFailed
	}
	// 注入顺序:运行参数 → 上游 job 输出 → 流水线级变量(「变量与缓存」,含 secret,vault 即取即用)
	// → job 自身 env(后者覆盖同名)。此前流水线级变量只注入镜像构建路径、不到 script 步骤(漏),
	// 导致脚本节点拿不到「变量与缓存」里配的 secret(如发版的 GITHUB_TOKEN)。本修复补齐。
	base := append(runParamsAsEnv(r.Trigger.Params), upstreamEnv...)
	if settings != nil && len(settings.Build.Vars) > 0 {
		base = append(base, settings.Build.Vars...)
	}
	step.Env = append(base, step.Env...)
	step.Env = append(step.Env, pipewrightEnvVar())
	if svcNetwork != "" {
		step.Resource.Network = svcNetwork
	}
	b.restoreJobCache(ctx, rep, jb, r.Trigger.Branch, ws)
	if err := b.runScriptStepWithOpts(ctx, sink, 0, step, ws); err != nil {
		return nil, err // ErrBuildFailed / run.ErrCanceled
	}
	b.saveJobCache(ctx, rep, jb, r.Trigger.Branch, ws)
	out := captureStageEnv(ctx, rep, ws)
	b.collectScriptArtifacts(ctx, []pipeline.Job{jb}, ws, slugify(proj.Name), stage.Name, rep)
	if rerr := collectStageReport(ctx, reportSink, r, stage, localReportReader(ws), rep); rerr != nil {
		return out, rerr // 质量门禁阻断
	}
	return out, nil
}

// runBuildImageJobIsolated 在独立工作区内执行单个 build_image job(DAG 路径用):先克隆 + 恢复上游
// 产物(jar/dist),再复用既有 runBuildImageJob 真实构建/推送。
func (b *Builder) runBuildImageJobIsolated(
	ctx context.Context,
	sink *reporterSink,
	rep dagrun.StageReporter,
	r *run.Run,
	jb pipeline.Job,
	stage pipeline.Stage,
	proj *project.Project,
	settings *pipeline.Settings,
	plan imagePushPlan,
) error {
	ws, commitTag, cleanup, err := b.cloneJobWorkspace(ctx, r, proj, rep)
	if err != nil {
		return err
	}
	defer cleanup()
	return b.runBuildImageJob(ctx, sink, rep, jb, stage.Name, proj, settings, ws, commitTag, plan)
}

// runDeployJob 执行一个部署类节点:把本 run 已产出的产物经 SSH 部署到节点圈选的目标机
// (复用 deploy.Service.DeployForStage 中途部署,不动 run 终态)。任一目标失败 → 阶段失败、阻断下游。
// 目标说明:节点 `selector` 键(标签选择器,`server:<id>` 可钉单机)优先;旧 `serverId` 键映射为
// `server:<id>` 兼容既有流水线。两者皆空 / 零命中 → 跳过即成功(不阻断下游)。
// deploy_static(网关静态发布)例外:不选机器 —— 目标 = 全部网关主机(注册绑定解析),
// 以 cfg["staticGateway"]="1" 路由到 deploy 层静态专用路径。
func (b *Builder) runDeployJob(ctx context.Context, rep dagrun.StageReporter, jb pipeline.Job, runID string, params map[string]string) error {
	if b.deployer == nil {
		_ = rep.Log(ctx, streamStdout, "· 部署节点:部署服务未注入,跳过")
		return nil
	}
	staticNode := strings.TrimSpace(jb.Type) == "deploy_static"
	selector := strings.TrimSpace(cfgString(jb.Config, "selector"))
	if selector == "" {
		// 旧 serverId 写法 → 钉单机的规范形式(与构建机选择器同一语法)。
		if sid := strings.TrimSpace(cfgString(jb.Config, "serverId")); sid != "" {
			selector = "server:" + sid
		}
	}
	if selector == "" && !staticNode {
		_ = rep.Log(ctx, streamStdout, fmt.Sprintf("· 部署节点「%s」未配置目标选择器,跳过部署", jb.Name))
		return nil
	}
	cfg := map[string]string{}
	// deployPath / restartCommand 支持 {{param}} 占位:用本次运行参数渲染(命令型部署据此让
	// 「本地端口 / 穿透端口」等随运行参数变化;非配置类部署不写占位 → renderTemplate 零开销直返)。
	if dp := renderTemplate(cfgString(jb.Config, "deployPath"), params); dp != "" {
		cfg["releaseBase"] = dp
	}
	if rc := renderTemplate(cfgString(jb.Config, "restartCommand"), params); rc != "" {
		cfg["restartCommand"] = rc
	}
	// 部署语义键透传(deploy 层消费):产物精确绑定(deployMode/artifactJob/artifactName)、
	// 镜像容器参数(artifactType/containerName/ports/runArgs/autoPortRange + 结构化常用项
	// cpuLimit/memoryLimit/restartPolicy/envVars/volumes)、私有仓库登录(registryUrl/registryCredentialId)、
	// 滚动批次(firstBatchSize/batchSize)、目标匹配方式(selectorMode)、目标数量上限 maxTargets
	// (仅 deploy_container 透传)、服务注册绑定
	// (regServiceId 一键生成 / gatewayService 兼容 / regPort / drainSeconds)、健康门控
	// (healthExec/healthPort/healthPath/healthUrl/healthCommand/…)。
	// 各值原样搬运(deploy 层 array 化、绝不拼 shell,守 AC-SEC-02);空值不入 cfg 保持默认。
	for _, k := range []string{
		"deployMode", "artifactJob", "artifactName", "artifactType", "containerName", "ports", "runArgs",
		"cpuLimit", "memoryLimit", "restartPolicy", "envVars", "volumes",
		"registryUrl", "registryCredentialId", "autoPortRange",
		"firstBatchSize", "batchSize", "selectorMode", "gatewayService",
		"regServiceId", "regPort", "drainSeconds",
		"healthUrl", "healthPort", "healthPath", "healthExec", "healthCommand", "healthRetries", "healthIntervalSeconds", "healthTimeoutSeconds",
	} {
		if v := cfgString(jb.Config, k); v != "" {
			cfg[k] = v
		}
	}
	// 目标数量上限**仅容器部署节点**透传:选择器命中数超过上限时,部署层按主机负载(CPU/内存)
	// 只圈最空的 N 台(见 internal/deploy/host_load.go)。deploy_ssh / deploy_frontend 即使配了
	// 该键也不透传——文件部署的多机语义是「全部命中目标都推」,不做负载裁切。
	if strings.TrimSpace(jb.Type) == "deploy_container" {
		if v := cfgString(jb.Config, "maxTargets"); v != "" {
			cfg["maxTargets"] = v
		}
	}
	// 产物来源/artifactName/健康探测配置支持 {{param}} 渲染(与 deployPath 同语义)。
	if v, ok := cfg["artifactName"]; ok {
		cfg["artifactName"] = renderTemplate(v, params)
	}
	for _, k := range []string{"healthUrl", "healthPort", "healthPath", "healthExec", "healthCommand"} {
		if v, ok := cfg[k]; ok {
			cfg[k] = renderTemplate(v, params)
		}
	}
	// 网关静态发布:路由标记(deploy 层据此时静态分流;目标/目录由注册绑定解析)。
	if staticNode {
		cfg["staticGateway"] = "1"
	}
	strategy := cfgString(jb.Config, "strategy")
	stratLabel := strategy
	if stratLabel == "" {
		stratLabel = "rolling(默认)"
	}
	if staticNode {
		_ = rep.Log(ctx, streamStdout, "→ 网关静态发布:把 dist 产物发布到全部网关主机(由服务注册绑定决定)…")
	} else {
		_ = rep.Log(ctx, streamStdout, fmt.Sprintf("→ 部署本次产物到目标机(选择器 %s,滚动策略 %s)…", selector, stratLabel))
	}
	// 把目标机真实执行的命令 + stdout/stderr 实时回流到本部署步骤日志(脱敏由 sink Masker 兜底)。
	// machine = 该行来源目标机(空 = 运行级/控制机):经 ctx 通道落 run_logs.machine,前端按机器分组。
	dctx := deploy.WithCmdLog(ctx, func(stream, machine, text string) {
		_ = rep.Log(run.WithLogMachine(ctx, machine), stream, text)
	})
	results, err := b.deployer.DeployForStage(dctx, runID, selector, cfg, strategy)
	if err != nil {
		_ = rep.Log(ctx, streamError, "部署失败:"+err.Error())
		return ErrBuildFailed
	}
	if len(results) == 0 {
		_ = rep.Log(ctx, streamStdout, "· 选择器未命中任何目标服务器,跳过部署")
		return nil
	}
	failed := false
	for _, dr := range results {
		line := fmt.Sprintf("· %s:%s — %s", dr.ServerName, dr.Status, dr.Message)
		if dr.Status == "success" {
			_ = rep.Log(ctx, streamStdout, line)
		} else {
			_ = rep.Log(ctx, streamError, line)
			failed = true
		}
	}
	if failed {
		return ErrBuildFailed
	}
	return nil
}

// runHealthCheckJob 执行一个 health_check 节点:经 selector/serverId 圈选目标机,用部署层同一套
// 健康探测(http=curl / command=自定义命令,带重试)逐台探测;任一未通过 → 节点失败(阶段失败)。
// 无目标机且 probeMode=http → 从平台本机探测兜底。此前该节点是「真实执行未接入;放行」的空转占位。
func (b *Builder) runHealthCheckJob(ctx context.Context, rep dagrun.StageReporter, jb pipeline.Job, params map[string]string) error {
	if b.deployer == nil {
		_ = rep.Log(ctx, streamStdout, "· 健康检查节点:部署服务未注入,跳过")
		return nil
	}
	selector := strings.TrimSpace(cfgString(jb.Config, "selector"))
	if selector == "" {
		if sid := strings.TrimSpace(cfgString(jb.Config, "serverId")); sid != "" {
			selector = "server:" + sid
		}
	}
	hc := &deploy.HealthCheck{Retries: cfgNonNegInt(jb.Config, "retries"), IntervalSeconds: cfgNonNegInt(jb.Config, "intervalSeconds")}
	if strings.TrimSpace(cfgString(jb.Config, "probeMode")) == "command" {
		cmd := renderTemplate(cfgString(jb.Config, "command"), params)
		if cmd == "" {
			_ = rep.Log(ctx, streamError, "健康检查节点:probeMode=command 但未配置命令")
			return ErrBuildFailed
		}
		hc.Type = deploy.HealthCheckCommand
		hc.Command = []string{"sh", "-c", cmd}
	} else {
		u := renderTemplate(cfgString(jb.Config, "url"), params)
		if u == "" {
			_ = rep.Log(ctx, streamError, "健康检查节点:未配置探测 URL")
			return ErrBuildFailed
		}
		hc.Type = deploy.HealthCheckHTTP
		hc.URL = u
	}
	_ = rep.Log(ctx, streamStdout, fmt.Sprintf("→ 健康检查(目标 %s,模式 %s)…", selectorOrLabel(selector), hc.Type))
	// machine = 该行来源目标机(空 = 运行级/控制机):经 ctx 通道落 run_logs.machine,前端按机器分组。
	dctx := deploy.WithCmdLog(ctx, func(stream, machine, text string) {
		_ = rep.Log(run.WithLogMachine(ctx, machine), stream, text)
	})
	results, err := b.deployer.CheckHealth(dctx, selector, cfgString(jb.Config, "selectorMode"), hc)
	if err != nil {
		for _, r := range results {
			_ = rep.Log(ctx, streamError, fmt.Sprintf("· %s:%s — %s", r.ServerName, probeStatus(r.OK), r.Message))
		}
		_ = rep.Log(ctx, streamError, "健康检查失败:"+err.Error())
		return ErrBuildFailed
	}
	for _, r := range results {
		_ = rep.Log(ctx, streamStdout, fmt.Sprintf("· %s:%s — %s", r.ServerName, probeStatus(r.OK), r.Message))
	}
	return nil
}

// selectorOrLabel 把空选择器渲染为「平台本机」人读标签(日志用)。
func selectorOrLabel(selector string) string {
	if strings.TrimSpace(selector) == "" {
		return "平台本机(http 兜底)"
	}
	return selector
}

// probeStatus 把布尔通过态渲染为人读状态。
func probeStatus(ok bool) string {
	if ok {
		return "通过"
	}
	return "未通过"
}

// runNotifyJob 执行一个 notify 节点:按节点配的渠道(id 或名称)发一条通知。
//
// config:channel(渠道 id/名)、titleTemplate/bodyTemplate(可选 {{占位}} 模板)、
// statusFrom(可选,状态来源节点名;{{status}} 渲染该节点本次运行的当前状态,保存期已校验
// 为上游节点;未配则沿用运行状态——内联节点执行时恒 running)。
// best-effort:通知失败只记日志、不令阶段失败(与终态通知钩子一致)。
func (b *Builder) runNotifyJob(ctx context.Context, rep dagrun.StageReporter, jb pipeline.Job, r *run.Run) {
	b.runNotifyJobForStage(ctx, rep, jb, r, pipeline.Stage{})
}

func (b *Builder) runNotifyJobForStage(ctx context.Context, rep dagrun.StageReporter, jb pipeline.Job, r *run.Run, stage pipeline.Stage) {
	input := hookinvocation.Input{
		Type: hookinvocation.TypeStageNotify, ProjectID: r.ProjectID, RunID: r.ID,
		StageID: stage.ID, StageName: stage.Name, JobID: jb.ID,
		Context: map[string]any{"jobName": jb.Name},
	}
	if b.notifier == nil {
		_ = rep.Log(ctx, streamStdout, "· 通知节点:通知服务未注入,跳过")
		hookinvocation.Skip(ctx, b.hookRecorder, input, "notifier_unavailable")
		return
	}
	chRef := cfgString(jb.Config, "channel")
	if chRef == "" {
		_ = rep.Log(ctx, streamStdout, "· 通知节点:未配渠道,跳过")
		hookinvocation.Skip(ctx, b.hookRecorder, input, "channel_missing")
		return
	}
	chID, chName := b.resolveChannel(ctx, chRef)
	if chID == "" {
		_ = rep.Log(ctx, streamError, "通知节点:找不到渠道「"+chRef+"」,跳过")
		input.Request = map[string]any{"channelRef": chRef}
		hookinvocation.Skip(ctx, b.hookRecorder, input, "channel_not_found")
		return
	}
	commit := strings.TrimSpace(r.Trigger.Commit)
	if len(commit) > 7 {
		commit = commit[:7]
	}
	// 状态取值({{status}} 占位与默认文案同源):
	//   - 未配 statusFrom → 运行状态。内联 notify 节点执行时运行尚未结束,恒为 running ——
	//     这是既有语义(向后兼容);要报具体节点的成败,配 statusFrom。
	//   - 配了 statusFrom(节点名,保存期已校验为上游节点)→ 该节点**当前状态**(终态或进行中;
	//     未开始/找不到 → pending,如实反映进度),从运行内节点状态注册表读取(见 dagrun 包)。
	statusFrom := strings.TrimSpace(cfgString(jb.Config, "statusFrom"))
	status := strings.TrimSpace(r.Status)
	if statusFrom != "" {
		status = run.StepPending
		if reg := dagrun.NodeStatusFrom(ctx); reg != nil {
			if st, ok := reg.StatusByName(statusFrom); ok {
				status = st
			}
		}
	}
	fields := map[string]string{"branch": r.Trigger.Branch, "commit": commit, "runId": r.ID, "stage": "notify"}
	body := fmt.Sprintf("流水线执行到通知节点:分支 %s,commit %s。", r.Trigger.Branch, commit)
	if statusFrom != "" {
		// 默认文案也把所选节点状态说清楚(否则配了 statusFrom 却看不到它,等于白配)。
		body += fmt.Sprintf("节点「%s」状态:%s。", statusFrom, status)
		fields["status"] = status
		fields["statusNode"] = statusFrom
	}
	payload := notify.Payload{Title: "流水线通知", Body: body, Fields: fields}
	// 节点级内联模板(可选):配了标题/正文模板就按 {{占位}} 渲染覆盖默认文案,
	// 占位语义与「通知」设置里的模板一致(project/branch/commit/status/runId 等;
	// 配了 statusFrom 时 {{status}} = 所选节点的当前状态)。
	titleTpl := strings.TrimSpace(cfgString(jb.Config, "titleTemplate"))
	bodyTpl := strings.TrimSpace(cfgString(jb.Config, "bodyTemplate"))
	if titleTpl != "" || bodyTpl != "" {
		vars := notify.TemplateVars{
			Project: r.ProjectName,
			Branch:  r.Trigger.Branch,
			Commit:  commit,
			Status:  status,
			Event:   "notify",
			RunID:   r.ID,
		}
		if titleTpl != "" {
			payload.Title = notify.RenderText(titleTpl, vars)
		}
		if bodyTpl != "" {
			payload.Body = notify.RenderText(bodyTpl, vars)
		}
	}
	input.Request = map[string]any{
		"channelId": chID, "channelName": chName, "channelRef": chRef,
		"statusFrom": statusFrom, "status": status,
		"customTemplate": titleTpl != "" || bodyTpl != "",
	}
	inv := hookinvocation.Begin(ctx, b.hookRecorder, input)
	if detailed, ok := b.notifier.(interface {
		SendViaDetailed(context.Context, string, notify.Payload) (string, error)
	}); ok {
		status, serr := detailed.SendViaDetailed(ctx, chID, payload)
		if serr != nil {
			_ = rep.Log(ctx, streamError, "通知发送失败(best-effort):"+serr.Error())
			inv.Fail(ctx, serr, map[string]any{"channelId": chID})
			return
		}
		if status == "skipped" {
			inv.Finish(ctx, hookinvocation.StatusSkipped, map[string]any{"channelId": chID, "reason": "channel_disabled"}, "")
		} else {
			inv.Succeed(ctx, map[string]any{"channelId": chID})
		}
	} else if err := b.notifier.SendVia(ctx, chID, payload); err != nil {
		_ = rep.Log(ctx, streamError, "通知发送失败(best-effort):"+err.Error())
		inv.Fail(ctx, err, map[string]any{"channelId": chID, "deliveryResultAvailable": false})
		return
	} else {
		inv.Succeed(ctx, map[string]any{"channelId": chID, "deliveryResultAvailable": false})
	}
	_ = rep.Log(ctx, streamStdout, "· 已发通知 → 渠道「"+chName+"」")
}

// resolveChannel 把节点配的「渠道 id 或名称」解析为 (id, name);找不到返回空。
func (b *Builder) resolveChannel(ctx context.Context, ref string) (id, name string) {
	if ch, err := b.notifier.Get(ctx, ref); err == nil && ch != nil {
		return ch.ID, ch.Name
	}
	chs, err := b.notifier.List(ctx)
	if err != nil {
		return "", ""
	}
	for _, ch := range chs {
		if ch.Name == ref || ch.ID == ref {
			return ch.ID, ch.Name
		}
	}
	return "", ""
}

// runBuildImageJob 真实执行一个 build_image 节点:据节点 config 构造 BuildConfig,复用 Builder.build
// (模型 A=docker build / 模型 B=工具链构建)在宿主驱动上真实构建,产出镜像/jar/dist 产物。
// 镜像产物的推送目标由 plan 决定:被同阶段 push_image 节点引用 → 按该(些)节点声明的目标推送
// (见 push_image.go);未被引用 → 回退既有「环境绑定 registry / 内置 registry」自动推送。
// 推送成功后产物引用改写为远端引用 + digest;无仓库 → 镜像留本地,emit 本地 tag。
// 其它产物(jar/dist)直接 emit。失败映射 ErrBuildFailed / 取消。
// 边界:docker build 上下文沿用工作区根(子目录上下文 = 后续);buildCommand 覆盖工具链默认命令 = 后续。
func (b *Builder) runBuildImageJob(ctx context.Context, sink run.StepSink, rep dagrun.StageReporter, jb pipeline.Job, stageName string, proj *project.Project, settings *pipeline.Settings, workspace, commitTag string, plan imagePushPlan) error {
	cfg := pipeline.BuildConfig{
		Model:          cfgString(jb.Config, "buildModel"),
		DockerfilePath: cfgString(jb.Config, "dockerfilePath"),
		Context:        cfgString(jb.Config, "context"),
		Target:         cfgString(jb.Config, "buildTarget"),
		Toolchain:      pipeline.Toolchain{Language: cfgString(jb.Config, "toolchainLanguage"), Version: cfgString(jb.Config, "toolchainVersion")},
		ArtifactType:   cfgString(jb.Config, "artifactType"),
	}
	if cfg.ArtifactType == "" {
		cfg.ArtifactType = pipeline.ArtifactImage
	}
	if cfg.Model == "" {
		cfg.Model = pipeline.BuildModelDockerfile
	}
	// 构建变量注入(统一口径见 builder.go buildArgs 注释):流水级「变量与缓存」在前、节点级
	// env(config.envVars / YAML script.env)在后,同名键节点级覆盖流水级;docker build 经
	// --build-arg、工具链构建经 -e。先拷贝再追加,避免 aliasing 改写 settings 底层数组。
	nodeVars := nodeEnvVars(jb.Config)
	if settings != nil {
		cfg.Vars = append(append([]pipeline.BuildVar{}, settings.Build.Vars...), nodeVars...)
	} else {
		cfg.Vars = nodeVars
	}

	localTag, art, berr := b.build(ctx, sink, 0, proj, cfg, workspace, commitTag)
	if berr != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return run.ErrCanceled
		}
		_ = rep.Log(ctx, streamError, fmt.Sprintf("构建节点「%s」失败:%v", jb.Name, berr))
		return ErrBuildFailed
	}
	if art == nil {
		return nil
	}
	perr := b.pushImageArtifact(ctx, sink, rep, jb, stageName, proj, plan, art, localTag, commitTag)
	// 产物镜像轮转(每项目保留最近 N 个本地 tag;本地/远程驱动经 b.driver 各自落到对应机器,
	// 共享机路径不在此列——接收方无发起方 DB,见 image_rotate.go):best-effort,绝不影响构建结果。
	b.rotateBuildImages(context.WithoutCancel(ctx), proj, cfg.Target, commitTag, func(stream, line string) { _ = rep.Log(ctx, stream, line) })
	return perr
}

// pushImageArtifact 对已构建出的产物执行镜像推送并登记(本地/远程/集群共享三条构建路径共用):
// 镜像产物推送,三态:
//  1. 被同阶段 push_image 节点引用且目标可解析(plan.Specs 非空)→ 只按这些节点声明的目标推送;
//  2. 被引用但目标全不可解析 → 不推送(push_image 节点运行期明确报错,不静默成功);
//  3. 未被引用 → 回退既有「环境绑定 registry / 内置 registry」自动推送(向后兼容)。
//
// 推送成功后把产物引用改写为远端 tag + digest(部署节点据此 pull);记来源节点(阶段 + job 名,
// 供运行详情标注「哪个节点产的」)并 EmitArtifact。非镜像产物(理论不达:build_image 仅产
// image)直接登记。
func (b *Builder) pushImageArtifact(ctx context.Context, sink run.StepSink, rep dagrun.StageReporter, jb pipeline.Job, stageName string, proj *project.Project, plan imagePushPlan, art *run.Artifact, localTag, commitTag string) error {
	if art.Type == run.ArtifactImage && localTag != "" {
		pushed := false
		pushedTags := []string{} // 推送在本机 daemon 打出的远端引用(docker tag 副本),回收时一并删
		switch {
		case len(plan.Specs) > 0:
			for _, spec := range plan.Specs {
				name := spec.ImageName
				if name == "" {
					name = defaultImageName(*art)
				}
				tag := spec.Tag
				if tag == "" {
					tag = defaultImageTag(localTag)
				}
				remoteTag, digest, perr := b.pushImageTo(ctx, sink, 0, localTag, spec.RegistryURL, spec.CredentialID, name, tag)
				if perr != nil {
					if errors.Is(ctx.Err(), context.Canceled) {
						return run.ErrCanceled
					}
					_ = rep.Log(ctx, streamError, fmt.Sprintf("镜像推送失败(推送镜像节点声明的目标 %s):%v", stripScheme(spec.RegistryURL), perr))
					return ErrBuildFailed
				}
				// 多目标时以最后一个成功的作为产物引用(部署节点只消费一个引用)。
				art.Reference = remoteTag
				if digest != "" {
					if art.Metadata == nil {
						art.Metadata = map[string]any{}
					}
					art.Metadata["digest"] = digest
				}
				_ = rep.Log(ctx, streamStdout, "→ 已推送 "+remoteTag)
				pushedTags = append(pushedTags, remoteTag)
			}
			pushed = true
		case plan.Referenced:
			_ = rep.Log(ctx, streamStdout, "本节点镜像由「推送镜像」节点声明推送,但其目标仓库不可解析(节点 registry 为空且内置 registry 未启用);镜像留本地")
		default:
			registry := b.resolveRegistry(ctx)
			if registry != nil {
				remoteTag, digest, perr := b.push(ctx, sink, 0, localTag, registry, proj, commitTag)
				if perr != nil {
					if errors.Is(ctx.Err(), context.Canceled) {
						return run.ErrCanceled
					}
					_ = rep.Log(ctx, streamError, fmt.Sprintf("镜像推送失败:%v", perr))
					return ErrBuildFailed
				}
				art.Reference = remoteTag
				if digest != "" {
					if art.Metadata == nil {
						art.Metadata = map[string]any{}
					}
					art.Metadata["digest"] = digest
				}
				pushed = true
				pushedTags = append(pushedTags, remoteTag)
			}
		}
		// 推送成功即回收构建机上的本机镜像引用(磁盘治理):镜像已在 registry,构建机无需留存。
		// 本机 tag 与各推送目标的远端引用(docker tag 也落在本机 daemon)一并回收;未推送
		//(无 registry/目标不可解析)的本地镜像交给构建后轮转。
		if pushed {
			b.removeLocalTagAfterPush(ctx, rep, append([]string{localTag}, pushedTags...)...)
		}
	}

	// 记来源节点(阶段 + job 名),供运行详情标注「哪个节点产的」。
	if art.Metadata == nil {
		art.Metadata = map[string]any{}
	}
	art.Metadata["sourceStage"] = stageName
	art.Metadata["sourceJob"] = jb.Name

	if err := rep.EmitArtifact(ctx, *art); err != nil {
		_ = rep.Log(ctx, streamError, "登记产物失败:"+err.Error())
	}
	return nil
}

// collectScriptArtifacts 收集 script job 声明的文件产物(job.Config["artifactPath"],**多行、每行一条**):
// 逐条定位工作区内路径 → 按类型(目录=dist、*.jar=jar、其它文件=archive)归档进制品库真字节 →
// EmitArtifact 登记。一个 job 可声明多条(既出 jar 又出 dist 等);未声明则跳过。
// 镜像类产物不走这里(走 build_image 节点);文件类才在此收集。
func (b *Builder) collectScriptArtifacts(ctx context.Context, jobs []pipeline.Job, workspace, slug, stageName string, rep dagrun.StageReporter) {
	onLine := func(stream, line string) { _ = rep.Log(ctx, stream, line) }
	for _, jb := range jobs {
		// 打包选项显式化(此前硬编码「目录一律 tar.gz + 固定去顶层目录 + 文件名不可改」):
		// artifactPackMode(tar|none)、tarLayout(contents|top)、artifactRename(单文件落盘名)。
		packMode := strings.TrimSpace(cfgString(jb.Config, "artifactPackMode"))
		layout := strings.TrimSpace(cfgString(jb.Config, "tarLayout"))
		rename := ""
		if raw := cfgString(jb.Config, "artifactPath"); !strings.ContainsAny(raw, "*?[") && len(splitCommands(raw)) == 1 {
			// 防误用:rename 仅在产物路径为单条、无通配时生效(glob 展开多件时同名会互相覆盖)。
			rename = strings.TrimSpace(cfgString(jb.Config, "artifactRename"))
		} else if strings.TrimSpace(cfgString(jb.Config, "artifactRename")) != "" {
			onLine(streamError, "artifactRename 在多产物/通配路径下不生效,已忽略:"+cfgString(jb.Config, "artifactRename"))
		}
		for _, rel := range splitCommands(renderTemplate(cfgString(jb.Config, "artifactPath"), templateContext(jb.Config))) { // 渲染 {{参数}} + 按行拆分
			// 通配(如 backend/target/*.jar)→ 展开为实际文件逐个收集;否则按原路径收集。
			if strings.ContainsAny(rel, "*?[") {
				clean := filepath.Clean(rel)
				if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
					onLine(streamError, "产物路径越界,已拒绝:"+rel)
					continue
				}
				matches, _ := filepath.Glob(filepath.Join(workspace, clean))
				if len(matches) == 0 {
					onLine(streamError, "产物通配未匹配,跳过:"+rel)
					continue
				}
				for _, m := range matches {
					if relMatch, rerr := filepath.Rel(workspace, m); rerr == nil {
						b.collectOneFileArtifact(ctx, workspace, relMatch, slug, jb.Name, stageName, packMode, layout, rename, rep, onLine)
					}
				}
				continue
			}
			b.collectOneFileArtifact(ctx, workspace, rel, slug, jb.Name, stageName, packMode, layout, rename, rep, onLine)
		}
	}
}

// collectOneFileArtifact 收集单条文件产物路径:越界(.. / 绝对)拒绝;定位不到打日志跳过(不致命);
// 类型按路径自动判(目录=dist、*.jar=jar、其它文件=archive)。产物 metadata 记来源节点(阶段 + job 名),
// 供运行详情标注「哪个节点产的」与部署节点产物精确绑定(sourceJob)。制品库未注入时 emit 占位引用。
// 打包行为显式可配:packMode(tar|none,目录产物)、layout(contents|top,包内是否带顶层目录)、
// rename(单文件落盘名);空值 = 旧行为(tar + contents + 原文件名),存量流水线部署结果不变。
func (b *Builder) collectOneFileArtifact(ctx context.Context, workspace, rel, slug, jobName, stageName, packMode, layout, rename string, rep dagrun.StageReporter, onLine func(stream, line string)) {
	clean := filepath.Clean(rel)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		onLine(streamError, "产物路径越界,已拒绝:"+rel)
		return
	}
	full := filepath.Join(workspace, clean)
	fi, err := os.Stat(full)
	if err != nil {
		onLine(streamError, "产物路径未找到,跳过:"+rel)
		return
	}
	// 产物名带上路径基名,避免一个 job 多产物同名(如多个 dist 目录)难以区分。
	base := filepath.Base(full)
	// metadata 记来源节点:sourceStage/sourceJob 供 UI 标注「哪个节点产的」(storeXxx 只补 stored/format,不清这些)。
	// workspacePath 记原始工作区相对路径,供跨阶段产物传递:下游阶段据此把本产物真字节恢复回原位
	// (如 backend/target/x.jar),使被拆到下游阶段的 build_image「COPY target/x.jar」仍能命中。
	art := &run.Artifact{Name: slug + "-" + base, Reference: base, Metadata: map[string]any{"sourceStage": stageName, "sourceJob": jobName, "workspacePath": clean}}
	switch {
	case fi.IsDir():
		art.Type = run.ArtifactDist
		art.SizeBytes = dirSize(full)
		b.storeDistDir(art, full, packMode, layout, onLine)
	case strings.HasSuffix(strings.ToLower(full), ".jar"):
		art.Type = run.ArtifactJar
		art.SizeBytes = fileSize(full)
		b.storeJarBytes(art, full, rename, onLine)
	default:
		art.Type = run.ArtifactArchive
		art.SizeBytes = fileSize(full)
		b.storeJarBytes(art, full, rename, onLine) // 单文件原样字节归档(format=file)
	}
	if err := rep.EmitArtifact(ctx, *art); err != nil {
		onLine(streamError, "登记产物失败:"+err.Error())
		return
	}
	onLine(streamStdout, "已产出产物:"+art.Name+"("+art.Type+","+rel+")")
}

// scriptStepFromJob 从画布 job.Config 构造一条 script 步骤(image + 多行 commands + 可选 workDir)。
// image 缺失或 commands 全空 → 错误(诚实失败,不静默跳过)。
func scriptStepFromJob(jb pipeline.Job) (pipeline.PipelineStep, error) {
	ctx := templateContext(jb.Config)
	image := renderTemplate(cfgString(jb.Config, "image"), ctx)
	if image == "" {
		return pipeline.PipelineStep{}, errors.New("缺少运行镜像(image)")
	}
	// 自定义节点(templated):有 commandTemplate 则渲染 {{参数}} 作命令;否则用原始 commands。
	rawCmds := cfgString(jb.Config, "commands")
	if tpl := cfgString(jb.Config, "commandTemplate"); tpl != "" {
		rawCmds = renderTemplate(tpl, ctx)
	}
	cmds := splitCommands(rawCmds)
	if len(cmds) == 0 {
		return pipeline.PipelineStep{}, errors.New("缺少执行命令(commands / commandTemplate)")
	}
	return pipeline.PipelineStep{
		ID:       jb.ID,
		Name:     jb.Name,
		Type:     pipeline.StepTypeScript,
		Image:    image,
		Commands: cmds,
		Env:      append(matrixEnvVars(jb.Config), nodeEnvVars(jb.Config)...), // 矩阵 axis 变量 + 节点级 env(config.envVars / YAML script.env),空时 nil
		WorkDir:  renderTemplate(cfgString(jb.Config, "workDir"), ctx),
		// 任务级 timeout/retry/资源规格(P0 引擎能力):从 job.Config 自由 KV 读取(非负;非法/缺失→零值=旧行为)。
		TimeoutSeconds: cfgNonNegInt(jb.Config, "timeoutSeconds"),
		Retries:        cfgNonNegInt(jb.Config, "retries"),
		Resource: pipeline.Resource{
			CPU:     cfgString(jb.Config, "cpu"),
			Memory:  cfgString(jb.Config, "memory"),
			Init:    strings.TrimSpace(cfgString(jb.Config, "init")) == "true",
			ShmSize: cfgString(jb.Config, "shmSize"),
		},
	}, nil
}

// cfgNonNegInt 从自由 KV config 取非负整数(支持 JSON number 与字符串两种存法;
// 缺失/非法/负数 → 0,即「不限/不重试」的旧行为,向后兼容)。
func cfgNonNegInt(cfg map[string]any, key string) int {
	if cfg == nil {
		return 0
	}
	switch v := cfg[key].(type) {
	case float64: // encoding/json 把数字反序列化为 float64
		if v > 0 {
			return int(v)
		}
	case int:
		if v > 0 {
			return v
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// matrixEnvVars 读取矩阵展开(dagrun.ExpandMatrix)注入 job.Config 的 cell 环境变量,转为非 secret
// BuildVar(`MATRIX_<AXIS>=<值>`,容器内命令可 `$MATRIX_GO` 引用)。键 "__matrixEnv" 由调度层合成、
// 非用户配置;值通常是 map[string]string(内存构造),JSON 回环时为 map[string]any,两者皆容错。
// 普通(非矩阵)job 无此键 → 返回 nil(零行为变化)。
func matrixEnvVars(cfg map[string]any) []pipeline.BuildVar {
	if cfg == nil {
		return nil
	}
	raw, ok := cfg["__matrixEnv"]
	if !ok {
		return nil
	}
	collect := func(k, v string) pipeline.BuildVar {
		return pipeline.BuildVar{Key: k, Value: v, Secret: false}
	}
	switch m := raw.(type) {
	case map[string]string:
		out := make([]pipeline.BuildVar, 0, len(m))
		for k, v := range m {
			out = append(out, collect(k, v))
		}
		return out
	case map[string]any:
		out := make([]pipeline.BuildVar, 0, len(m))
		for k, v := range m {
			if s, ok := v.(string); ok {
				out = append(out, collect(k, s))
			}
		}
		return out
	default:
		return nil
	}
}

// nodeEnvVars 解析节点级环境变量(构建/脚本类 job 共用的「环境变量」配置,两个入口一个消费点):
//   - config["envVars"]:多行 KEY=value 文本(画布表单口径,与 deploy_container 的 envVars 同键名
//     同格式;空行与 # 开头注释行跳过,无 = 的行跳过,不在构建期打断);
//   - config["env"]:YAML `script.env` 经 pipelineyaml.jobConfig 摊平成的 JSON 对象串;解码失败时
//     容错按多行 KEY=value 文本解析。
//
// 两来源都存在时合并,envVars 排在 env 之后(同名键后者胜,注入序见 builder.go 统一口径)。
// 全部为非 secret 明文 BuildVar——敏感值走流水线级「变量与缓存」(保险库)或 PAC ${NAME} secret
// 变量,不落在节点配置;${NAME} 占位符由 applyPacVarsToConfig 在执行瞬间对 config 整串替换,
// 本函数无需感知。普通(未配置的)job → nil(零行为变化)。
func nodeEnvVars(cfg map[string]any) []pipeline.BuildVar {
	if cfg == nil {
		return nil
	}
	var out []pipeline.BuildVar
	appendLine := func(line string) {
		kv := strings.TrimSpace(line)
		if kv == "" || strings.HasPrefix(kv, "#") {
			return
		}
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return
		}
		out = append(out, pipeline.BuildVar{Key: strings.TrimSpace(k), Value: v, Secret: false})
	}
	if s := cfgString(cfg, "env"); s != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(s), &m); err == nil {
			for k, v := range m {
				out = append(out, pipeline.BuildVar{Key: k, Value: v, Secret: false})
			}
		} else {
			for _, line := range strings.Split(s, "\n") {
				appendLine(line)
			}
		}
	}
	for _, line := range strings.Split(cfgString(cfg, "envVars"), "\n") {
		appendLine(line)
	}
	return out
}

// runParamsAsEnv 把运行参数(明文 K=V)转为非 secret BuildVar(注入容器环境)。键序确定性不保证(map),
// 但同名键不会重复(map 天然去重)。
func runParamsAsEnv(params map[string]string) []pipeline.BuildVar {
	if len(params) == 0 {
		return nil
	}
	out := make([]pipeline.BuildVar, 0, len(params))
	for k, v := range params {
		out = append(out, pipeline.BuildVar{Key: k, Value: v, Secret: false})
	}
	return out
}

// cfgString 从自由 KV config 取字符串值(非字符串/缺失 → "")。
func cfgString(cfg map[string]any, key string) string {
	if cfg == nil {
		return ""
	}
	if v, ok := cfg[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// gitSourceLogLines 为 git_source 节点拼出可读的源码信息(仓库 / 分支 / 提交 / 凭据)。
// 注:git_source 是 go-git 库克隆(非 shell 命令),真实检出发生在构建阶段各 job 工作区,
// 此处展示「本阶段引用的源」让步骤日志不再是空占位。绝不回显凭据值,只标注是否已绑定。
func gitSourceLogLines(jb pipeline.Job, r *run.Run) []string {
	repo := cfgString(jb.Config, "repoUrl")
	branch := cfgString(jb.Config, "branch")
	if branch == "" {
		branch = strings.TrimSpace(r.Trigger.Branch)
	}
	if branch == "" {
		branch = "(默认分支)"
	}
	commit := strings.TrimSpace(r.Trigger.Commit)
	lines := []string{}
	if repo != "" {
		lines = append(lines, "· 源码仓库:"+repo)
	}
	branchLine := "· 分支:" + branch
	if commit != "" {
		if len(commit) > 12 {
			commit = commit[:12]
		}
		branchLine += "   · 提交:" + commit
	} else {
		branchLine += "   · 提交:构建阶段克隆时解析 HEAD"
	}
	lines = append(lines, branchLine)
	if cfgString(jb.Config, "credentialId") != "" {
		lines = append(lines, "· 凭据:已绑定(经保险库,绝不回显)")
	}
	lines = append(lines, "· 实际克隆在构建阶段各 job 工作区执行(go-git 浅克隆)")
	if len(lines) == 0 {
		lines = append(lines, fmt.Sprintf("· %s(git_source)", jb.Name))
	}
	return lines
}

// splitCommands 把多行命令字符串拆成逐行命令(trim 尾随 CR、剔空行)。
func splitCommands(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	out := make([]string, 0, 4)
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

// reporterSink 把 runScriptStep 期望的 run.StepSink 适配到 dagrun.StageReporter:
// Log/EmitArtifact 转发到已绑定本阶段序号的 reporter,其余步骤生命周期方法为 no-op
// (阶段的 StepRunning/StepDone 由 dagrun.Runner 负责)。
type reporterSink struct {
	rep dagrun.StageReporter
}

func (s *reporterSink) Plan(context.Context, []run.StepDecl) error          { return nil }
func (s *reporterSink) StepRunning(context.Context, int) error              { return nil }
func (s *reporterSink) StepDone(context.Context, int, string) error         { return nil }
func (s *reporterSink) SetFailureLog(context.Context, string) error         { return nil }
func (s *reporterSink) SetSpecSource(context.Context, run.SpecSource) error { return nil }
func (s *reporterSink) Log(ctx context.Context, stream string, _ int, line string) error {
	return s.rep.Log(ctx, stream, line)
}
func (s *reporterSink) EmitArtifact(ctx context.Context, a run.Artifact) error {
	return s.rep.EmitArtifact(ctx, a)
}
