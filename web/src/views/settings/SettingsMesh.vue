<!--
  SettingsMesh.vue — 集群设置(本节点身份 / EasyTier 组网 / 授权单 / 节点注册表 / DNS 映射
  / Secure Mode 统一开关 / 临时凭据与 API 令牌)。

  对等无中心:这里配置的是**本节点**——
    · 身份:节点名(展示)与 node_id/公钥(只读;签名鉴权的锚点);
    · EasyTier:托管/外部模式、网络名 + 密钥(密文存储,回显只报已配置)、虚拟 IP、初始 peers;
    · 授权单(默认全拒绝):可见/推送/触发/转发/共享构建/**统一切换** —— 均**对哪些节点开放**;
    · 节点注册表:发现(auto)登记 + 手工补录(manual;发现兜底,可补对外访问地址);
    · DNS 映射:指定域名的 A 记录自动指向本机虚拟 IP(选已配置的 DNS 提供商;IP 变化自动跟随);
    · Secure Mode:全集群统一开关(两阶段齐切:下发→各节点确认→约定时刻同时生效);
    · 临时凭据:Secure Mode 开启后为手机等临时设备签发入网凭据(可撤销/可过期;
      secret 仅签发时显示一次)+ 供外部系统自动申请的 Bearer API 令牌。
-->
<script setup lang="ts">
import { ref, computed, watch, onMounted, onUnmounted } from "vue";
import { useI18n } from "vue-i18n";
import {
  revealMeshNetworkSecret,
  downloadMeshClientConfig,
  fetchMeshClientConfigText,
  getMeshOverview,
  triggerEasyTierDownload,
  type EasyTierBinaries,
  type MeshOverview,
  getMeshSettings,
  saveMeshSettings,
  checkWss443,
  type Wss443Probe,
  getMeshACL,
  saveMeshACL,
  listMeshPeers,
  saveMeshPeer,
  deleteMeshPeer,
  type MeshSettings,
  type MeshPeer,
  listMeshDnsRecords,
  createMeshDnsRecord,
  updateMeshDnsRecord,
  deleteMeshDnsRecord,
  syncMeshDnsRecords,
  type MeshDnsRecord,
  issueMeshCredential,
  listMeshCredentials,
  revokeMeshCredential,
  createMeshApiToken,
  listMeshApiTokens,
  revokeMeshApiToken,
  deleteMeshApiToken,
  switchMeshSecureMode,
  abortMeshSecureMode,
  getMeshSecureModeStatus,
  type MeshCredential,
  type MeshApiToken,
  type MeshSwitchStatus,
} from "../../api/mesh";
import { setAppTitleSuffix } from "../../router";
import { listDnsProviders, type DnsProvider } from "../../api/dnsProviders";
import AppButton from "../../components/ui/AppButton.vue";
import { useConfirm } from "../../composables/useConfirm";
import {
  getFirewallStatus,
  saveFirewallDraft,
  applyFirewall as applyFirewallReq,
  confirmFirewall as confirmFirewallReq,
  rollbackFirewall as rollbackFirewallReq,
  disableFirewall as disableFirewallReq,
  type FirewallStatus,
} from "../../api/firewall";

const { t } = useI18n();
const confirm = useConfirm();

type LoadState = "loading" | "ready" | "error";
const state = ref<LoadState>("loading");
const errorMsg = ref("");
// actionError 是保存/授权/补录等**动作**失败的可视横幅(与初始加载失败分开:
// 此前动作失败只写 errorMsg,而它只在加载态渲染 → 保存失败毫无提示,像存上了)。
const actionError = ref("");
const saved = ref(false);
const saving = ref(false);
let savedTimer: number | undefined;

/** markSaved 显示「已保存 ✓」并在 3s 后自动消失;同时清掉动作错误横幅。 */
function markSaved(): void {
  actionError.value = "";
  saved.value = true;
  if (savedTimer !== undefined) window.clearTimeout(savedTimer);
  savedTimer = window.setTimeout(() => {
    saved.value = false;
  }, 3000);
}

const settings = ref<MeshSettings | null>(null);
const peers = ref<MeshPeer[]>([]);

// 表单(密钥类只在新填时提交)
const form = ref({
  name: "",
  enabled: false,
  easytierMode: "managed" as "managed" | "external",
  easytierRpc: "127.0.0.1:15888",
  networkName: "",
  networkSecret: "",
  virtualIp: "",
  peers: "",
  proxyNetworks: "",
  acceptNetworks: "",
  enableExitNode: false,
  listenWss443: false,
  relayOnly: false,
});
const acl = ref({
  visibleTo: [] as string[],
  pushAllowed: [] as string[],
  triggerAllowed: [] as string[],
  forwardAllowed: [] as string[],
  buildAllowed: [] as string[],
  switchAllowed: [] as string[],
});
const manualPeer = ref({
  nodeId: "",
  name: "",
  virtualIp: "",
  apiPort: 8080,
  publicUrl: "",
});
// EasyTier 二进制状态(就位版本/自动下载进度;来自 overview)。
const binaries = ref<EasyTierBinaries | null>(null);
// 组网密钥回显:点击「显示」拉取已存明文(带审计);「生成」本地造 24 位随机强密钥。
const secretRevealed = ref(false);
// wss 443 探测结果(null = 未探测;勾选开关时自动探测,保存另有服务端守卫兜底)。
const wss443Probe = ref<Wss443Probe | null>(null);
const wss443Probing = ref(false);
// 已保存的开关值:页面加载/保存回填把表单置 true 不算「用户勾选」,不发起探测 ——
// 开关已开启时 443 正被本节点的 easytier-core 自己监听,探测必报「已被占用」,误导。
const savedListenWss443 = ref(false);
// 探测代数:快速 off→on 连续触发时,旧响应晚到不得覆盖新响应。
let wss443ProbeEpoch = 0;

/** probeWss443 拉取 443 可绑定性探测(勾选开关时即时预检)。 */
async function probeWss443(): Promise<void> {
  const epoch = ++wss443ProbeEpoch;
  wss443Probing.value = true;
  try {
    const res = await checkWss443();
    if (epoch === wss443ProbeEpoch) wss443Probe.value = res;
  } catch {
    if (epoch === wss443ProbeEpoch) wss443Probe.value = null; // 探测端点失败不阻塞表单操作,保存守卫仍会拦截
  } finally {
    if (epoch === wss443ProbeEpoch) wss443Probing.value = false;
  }
}

// 用户把开关翻到与已存值不同的 on 才探测(程序化回填不算);取消勾选清掉旧结果。
watch(
  () => form.value.listenWss443,
  (on) => {
    if (on && on !== savedListenWss443.value) void probeWss443();
    else wss443Probe.value = null;
  },
);

async function toggleSecret(): Promise<void> {
  if (!secretRevealed.value) {
    try {
      const res = await revealMeshNetworkSecret();
      if (res.secret) form.value.networkSecret = res.secret;
    } catch (err) {
      actionError.value = err instanceof Error ? err.message : String(err);
      return;
    }
  }
  secretRevealed.value = !secretRevealed.value;
}

function generateSecret(): void {
  // 24 位 base62 随机(crypto.getRandomValues);保存后到各对端「设置→集群」粘贴同一密钥。
  const alphabet =
    "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789";
  const bytes = new Uint8Array(24);
  crypto.getRandomValues(bytes);
  form.value.networkSecret = Array.from(
    bytes,
    (b) => alphabet[b % alphabet.length],
  ).join("");
  secretRevealed.value = true;
}

// copied:复制成功后按钮短暂显示「已复制」。
const copied = ref(false);
let copiedTimer: number | undefined;

/** copyText 写剪贴板;非安全上下文(http 局域网)时 navigator.clipboard 不可用,回退 execCommand。 */
async function copyText(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // 落入下方回退。
  }
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.style.position = "fixed";
  ta.style.opacity = "0";
  document.body.appendChild(ta);
  ta.select();
  let ok = false;
  try {
    ok = document.execCommand("copy");
  } catch {
    ok = false;
  }
  document.body.removeChild(ta);
  return ok;
}

/** 一键复制:输入框有内容复制输入框(所见即所复制);为空则直接取服务端已存密钥 —— 不需要先「显示」。 */
async function copySecret(): Promise<void> {
  let text = form.value.networkSecret.trim();
  if (!text) {
    try {
      const res = await revealMeshNetworkSecret();
      text = res.secret;
    } catch (err) {
      actionError.value = err instanceof Error ? err.message : String(err);
      return;
    }
  }
  if (!text) return;
  if (await copyText(text)) {
    actionError.value = "";
    copied.value = true;
    if (copiedTimer !== undefined) window.clearTimeout(copiedTimer);
    copiedTimer = window.setTimeout(() => {
      copied.value = false;
    }, 2000);
  } else {
    actionError.value = t("cluster.settings.secretCopyFailed");
  }
}

// 运行状态(设置页顶部状态条 + EasyTier 区二进制行共用):轮询 overview。
const overview = ref<MeshOverview | null>(null);
let statusTimer: number | undefined;

async function loadStatus(): Promise<void> {
  try {
    const ov = await getMeshOverview();
    overview.value = ov;
    binaries.value = ov.binaries ?? null;
  } catch {
    // 状态拉取失败不弹横幅(轮询噪音):保留上一次快照,状态条自会显示其旧值。
  }
}

/** 状态条数据(计算属性;overview 为空时各格显示 —)。 */
const stSelfIp = computed(() => overview.value?.easytier.selfIp || "—");
const stNetwork = computed(() => overview.value?.settings.networkName || "—");
const stOnline = computed(() => {
  const peers = overview.value?.peers ?? [];
  return `${peers.filter((x) => x.online).length}/${peers.length}`;
});
const stProcess = computed(() => {
  const ov = overview.value;
  if (!ov) return { text: "…", ok: false };
  if (ov.externalMode) return { text: t("cluster.et.readonly"), ok: true };
  if (ov.settings.enabled && ov.supervisor?.running)
    return { text: t("cluster.et.running"), ok: true };
  return { text: t("cluster.et.stopped"), ok: false };
});
/** 需要人看见的最近异常(EasyTier 状态错误 > 托管进程错误),空 = 无。 */
const stError = computed(() => {
  const ov = overview.value;
  if (!ov) return "";
  return ov.easytier.err || ov.supervisor?.lastErr || "";
});

async function downloadBinaries(): Promise<void> {
  try {
    await triggerEasyTierDownload();
    if (binaries.value)
      binaries.value = { ...binaries.value, downloading: true, lastErr: "" };
    // 异步下载:3s 后探一次进度,仍在下载则继续轮询。
    const poll = window.setInterval(async () => {
      await loadStatus();
      if (binaries.value && !binaries.value.downloading) {
        window.clearInterval(poll);
        await load();
      }
    }, 3000);
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  }
}

// 导出 Win11 客户端(pwclient)加入配置:首选「复制文本」弹窗(pwclient 粘贴即用),
// 弹窗内保留文件下载作为兜底。
const clientYaml = ref("");
const clientYamlOpen = ref(false);
const yamlCopied = ref(false);
let yamlCopiedTimer: number | undefined;

async function exportClientConfig(): Promise<void> {
  try {
    clientYaml.value = await fetchMeshClientConfigText();
    actionError.value = "";
    yamlCopied.value = false;
    clientYamlOpen.value = true;
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  }
}

async function copyClientYaml(): Promise<void> {
  try {
    await navigator.clipboard.writeText(clientYaml.value);
  } catch {
    // 非安全上下文(http)无 Clipboard API:textarea 全选兜底,提示手动 Ctrl+C。
    const el = document.getElementById(
      "client-yaml-text",
    ) as HTMLTextAreaElement | null;
    el?.focus();
    el?.select();
    return;
  }
  yamlCopied.value = true;
  if (yamlCopiedTimer !== undefined) window.clearTimeout(yamlCopiedTimer);
  yamlCopiedTimer = window.setTimeout(() => {
    yamlCopied.value = false;
  }, 3000);
}

function downloadClientYaml(): void {
  const blob = new Blob([clientYaml.value], { type: "application/yaml" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = "pipewright-client.yaml";
  document.body.appendChild(a);
  a.click();
  document.body.removeChild(a);
  URL.revokeObjectURL(url);
}

async function load(): Promise<void> {
  state.value = "loading";
  try {
    const [st, aclRes, peerRes] = await Promise.all([
      getMeshSettings(),
      getMeshACL(),
      listMeshPeers(),
    ]);
    settings.value = st;
    form.value = {
      name: st.name,
      enabled: st.enabled,
      easytierMode: st.easytierMode,
      easytierRpc: st.easytierRpc || "127.0.0.1:15888",
      networkName: st.networkName,
      networkSecret: "",
      virtualIp: st.virtualIp,
      peers: st.peers.join("\n"),
      proxyNetworks: (st.proxyNetworksCustom ?? []).join("\n"),
      acceptNetworks: (st.acceptNetworksCustom ?? []).join("\n"),
      enableExitNode: st.enableExitNode ?? false,
      listenWss443: st.listenWss443 ?? false,
      relayOnly: st.relayOnly ?? false,
    };
    // 标签页后缀随集群状态同步:启用 → 节点名,停用 → 回退产品名。
    setAppTitleSuffix(st.enabled ? st.name : undefined);
    savedListenWss443.value = st.listenWss443 ?? false;
    wss443Probe.value = null;
    acl.value = {
      visibleTo: aclRes.visibleTo ?? [],
      pushAllowed: aclRes.pushAllowed ?? [],
      triggerAllowed: aclRes.triggerAllowed ?? [],
      forwardAllowed: aclRes.forwardAllowed ?? [],
      buildAllowed: aclRes.buildAllowed ?? [],
      switchAllowed: aclRes.switchAllowed ?? [],
    };
    peers.value = peerRes.items ?? [];
    state.value = "ready";
  } catch (err) {
    errorMsg.value = err instanceof Error ? err.message : String(err);
    state.value = "error";
  }
}

async function persistSettings(): Promise<void> {
  if (!settings.value) return;
  saving.value = true;
  saved.value = false;
  try {
    const body: Record<string, unknown> = {
      name: form.value.name,
      enabled: form.value.enabled,
      easytierMode: form.value.easytierMode,
      easytierRpc: form.value.easytierRpc,
      networkName: form.value.networkName,
      virtualIp: form.value.virtualIp,
      peers: form.value.peers
        .split("\n")
        .map((s) => s.trim())
        .filter(Boolean),
      proxyNetworksCustom: form.value.proxyNetworks
        .split("\n")
        .map((s) => s.trim())
        .filter(Boolean),
      acceptNetworksCustom: form.value.acceptNetworks
        .split("\n")
        .map((s) => s.trim())
        .filter(Boolean),
      enableExitNode: form.value.enableExitNode,
      listenWss443: form.value.listenWss443,
      relayOnly: form.value.relayOnly,
    };
    if (form.value.networkSecret.trim() !== "")
      body.networkSecret = form.value.networkSecret.trim();
    const st = await saveMeshSettings(body as never);
    settings.value = st;
    // 用服务端权威值回填表单(密钥只写不回显,置空):所见即已存,消除「存没存上」疑惑。
    form.value = {
      name: st.name,
      enabled: st.enabled,
      easytierMode: st.easytierMode,
      easytierRpc: st.easytierRpc || "127.0.0.1:15888",
      networkName: st.networkName,
      networkSecret: "",
      virtualIp: st.virtualIp,
      peers: st.peers.join("\n"),
      proxyNetworks: (st.proxyNetworksCustom ?? []).join("\n"),
      acceptNetworks: (st.acceptNetworksCustom ?? []).join("\n"),
      enableExitNode: st.enableExitNode ?? false,
      listenWss443: st.listenWss443 ?? false,
      relayOnly: st.relayOnly ?? false,
    };
    savedListenWss443.value = st.listenWss443 ?? false;
    wss443Probe.value = null;
    setAppTitleSuffix(st.enabled ? st.name : undefined);
    secretRevealed.value = false;
    markSaved();
    void loadStatus();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  } finally {
    saving.value = false;
  }
}

async function persistACL(): Promise<void> {
  saving.value = true;
  saved.value = false;
  try {
    await saveMeshACL(acl.value);
    markSaved();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  } finally {
    saving.value = false;
  }
}

async function addManualPeer(): Promise<void> {
  if (!manualPeer.value.nodeId.trim()) return;
  try {
    await saveMeshPeer({
      nodeId: manualPeer.value.nodeId.trim(),
      name: manualPeer.value.name.trim(),
      virtualIp: manualPeer.value.virtualIp.trim(),
      apiPort: Number(manualPeer.value.apiPort) || 8080,
      publicUrl: manualPeer.value.publicUrl.trim(),
    });
    manualPeer.value = {
      nodeId: "",
      name: "",
      virtualIp: "",
      apiPort: 8080,
      publicUrl: "",
    };
    await load();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  }
}

async function removePeer(nodeId: string): Promise<void> {
  try {
    await deleteMeshPeer(nodeId);
    // 同步从授权单里剔除,避免悬挂引用。
    acl.value.visibleTo = acl.value.visibleTo.filter((x) => x !== nodeId);
    acl.value.pushAllowed = acl.value.pushAllowed.filter((x) => x !== nodeId);
    acl.value.triggerAllowed = acl.value.triggerAllowed.filter(
      (x) => x !== nodeId,
    );
    acl.value.forwardAllowed = acl.value.forwardAllowed.filter(
      (x) => x !== nodeId,
    );
    acl.value.buildAllowed = acl.value.buildAllowed.filter((x) => x !== nodeId);
    acl.value.switchAllowed = acl.value.switchAllowed.filter((x) => x !== nodeId);
    await Promise.all([saveMeshACL(acl.value), load()]);
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  }
}

/** 授权单编辑:点击行内徽标切换某节点的授权。 */
function toggleACL(
  list:
    | "visibleTo"
    | "pushAllowed"
    | "triggerAllowed"
    | "forwardAllowed"
    | "buildAllowed"
    | "switchAllowed",
  nodeId: string,
): void {
  const cur = acl.value[list];
  const idx = cur.indexOf(nodeId);
  if (idx >= 0) cur.splice(idx, 1);
  else cur.push(nodeId);
}

const knownPeers = computed(() => peers.value);

// ── 防火墙访问限制(两步生效):apply 临时生效 → 从本机/mesh 访问后 confirm 固化 ──
const fw = ref<FirewallStatus | null>(null);
const fwPortsText = ref("");
const fwExtraText = ref("");
const fwBusy = ref(false);
const fwDraftTouched = ref(false); // 编辑中不回填草稿输入(避免轮询打断输入)

async function loadFirewall(): Promise<void> {
  try {
    fw.value = await getFirewallStatus();
    if (!fwDraftTouched.value) {
      fwPortsText.value = (fw.value.ports ?? []).join(",");
      fwExtraText.value = (fw.value.extraCidrs ?? []).join("\n");
    }
  } catch {
    // 状态拉取失败不弹横幅(轮询噪音):保留上一次快照。
  }
}

function parsePortsText(): number[] {
  return fwPortsText.value
    .split(/[,，\s]+/)
    .map((s) => s.trim())
    .filter(Boolean)
    .map(Number)
    .filter((n) => Number.isInteger(n) && n >= 1 && n <= 65535);
}

function parseCidrsText(): string[] {
  return fwExtraText.value
    .split("\n")
    .map((s) => s.trim())
    .filter(Boolean);
}

function fwRefresh(st: FirewallStatus): void {
  fw.value = st;
  fwPortsText.value = (st.ports ?? []).join(",");
  fwExtraText.value = (st.extraCidrs ?? []).join("\n");
  fwDraftTouched.value = false;
}

async function persistFirewallDraft(): Promise<void> {
  fwBusy.value = true;
  saved.value = false;
  try {
    const res = await saveFirewallDraft({
      ports: parsePortsText(),
      extraCidrs: parseCidrsText(),
    });
    fwPortsText.value = (res.ports ?? []).join(",");
    fwExtraText.value = (res.extraCidrs ?? []).join("\n");
    fwDraftTouched.value = false;
    markSaved();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  } finally {
    fwBusy.value = false;
  }
}

/** 应用 = 先保存草稿再临时写入内核规则(所见即所应用;重启/超时未确认自动回退)。 */
async function doApplyFirewall(): Promise<void> {
  const ok = await confirm.open({
    title: t("cluster.settings.fwApplyConfirmTitle"),
    body: t("cluster.settings.fwApplyConfirmBody"),
    confirmLabel: t("cluster.settings.fwApplyConfirmLabel"),
    variant: "primary",
  });
  if (!ok) return;
  fwBusy.value = true;
  saved.value = false;
  try {
    await saveFirewallDraft({
      ports: parsePortsText(),
      extraCidrs: parseCidrsText(),
    });
    fwRefresh(await applyFirewallReq());
    markSaved();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
    void loadFirewall();
  } finally {
    fwBusy.value = false;
  }
}

async function doConfirmFirewall(): Promise<void> {
  fwBusy.value = true;
  saved.value = false;
  try {
    fwRefresh(await confirmFirewallReq());
    markSaved();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
    void loadFirewall();
  } finally {
    fwBusy.value = false;
  }
}

async function doRollbackFirewall(): Promise<void> {
  fwBusy.value = true;
  try {
    fwRefresh(await rollbackFirewallReq());
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
    void loadFirewall();
  } finally {
    fwBusy.value = false;
  }
}

async function doDisableFirewall(): Promise<void> {
  const ok = await confirm.open({
    title: t("cluster.settings.fwDisableConfirmTitle"),
    body: t("cluster.settings.fwDisableConfirmBody"),
    confirmLabel: t("cluster.settings.fwDisableConfirmLabel"),
    variant: "danger",
  });
  if (!ok) return;
  fwBusy.value = true;
  try {
    fwRefresh(await disableFirewallReq());
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
    void loadFirewall();
  } finally {
    fwBusy.value = false;
  }
}

const fwRemainMin = computed(() =>
  Math.max(1, Math.ceil((fw.value?.pendingExpiresInSec ?? 0) / 60)),
);

// ── 集群 DNS 映射:指定域名 A 记录自动指向本机虚拟 IP(后台自动跟随;此处增删/启停
//    与手动「立即同步」)。提供商清单来自 DNS 提供商设置页,域名须落在其某个根区下。──
const dnsRecords = ref<MeshDnsRecord[]>([]);
const dnsProviders = ref<DnsProvider[]>([]);
const dnsForm = ref({ providerId: "", fqdn: "" });
const dnsSyncing = ref(false);
const dnsMsg = ref(""); // 同步结果摘要(动作错误走 actionError 横幅)
const dnsMsgErr = ref(false); // 摘要是失败(true → 红字)还是成功(绿字)

/** 刷新映射列表(轻量;10s 状态轮询复用,展示后台自动同步的最新 lastIp/lastError)。 */
async function refreshDnsRecords(): Promise<void> {
  try {
    dnsRecords.value = (await listMeshDnsRecords()).items ?? [];
  } catch {
    // 轮询噪音不弹横幅:保留上一次快照。
  }
}

async function loadDns(): Promise<void> {
  try {
    const [recRes, provRes] = await Promise.all([
      listMeshDnsRecords(),
      listDnsProviders(),
    ]);
    dnsRecords.value = recRes.items ?? [];
    dnsProviders.value = provRes ?? [];
    if (!dnsForm.value.providerId && dnsProviders.value.length === 1) {
      dnsForm.value.providerId = dnsProviders.value[0].id;
    }
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  }
}

/** 所选提供商(添加表单的根区提示用)。 */
const selectedDnsProvider = computed(
  () => dnsProviders.value.find((p) => p.id === dnsForm.value.providerId) ?? null,
);

async function addDnsRecord(): Promise<void> {
  const fqdn = dnsForm.value.fqdn.trim().toLowerCase();
  if (!dnsForm.value.providerId || !fqdn) return;
  try {
    await createMeshDnsRecord({ providerId: dnsForm.value.providerId, fqdn });
    dnsForm.value.fqdn = "";
    dnsMsg.value = "";
    await refreshDnsRecords();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  }
}

async function toggleDnsRecord(rec: MeshDnsRecord): Promise<void> {
  try {
    await updateMeshDnsRecord(rec.id, { enabled: !rec.enabled });
    await refreshDnsRecords();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  }
}

async function removeDnsRecord(rec: MeshDnsRecord): Promise<void> {
  const ok = await confirm.open({
    title: t("cluster.settings.dnsDeleteTitle"),
    body: t("cluster.settings.dnsDeleteBody", { fqdn: rec.fqdn }),
    confirmLabel: t("cluster.settings.dnsDeleteConfirm"),
    variant: "danger",
  });
  if (!ok) return;
  try {
    await deleteMeshDnsRecord(rec.id);
    await refreshDnsRecords();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  }
}

/** 手动「立即同步」:逐条把启用映射的 A 记录写为当前虚拟 IP,摘要展示成败。 */
async function syncDnsNow(): Promise<void> {
  dnsSyncing.value = true;
  dnsMsg.value = "";
  try {
    const out = await syncMeshDnsRecords();
    if (!out.ip) {
      dnsMsgErr.value = true;
      dnsMsg.value = t("cluster.settings.dnsWaitingIp");
    } else if (out.results.length === 0) {
      dnsMsgErr.value = true;
      dnsMsg.value = t("cluster.settings.dnsNoEnabled");
    } else {
      const ok = out.results.filter((x) => x.ok).length;
      const firstErr = out.results.find((x) => !x.ok)?.error ?? "";
      dnsMsgErr.value = ok !== out.results.length;
      dnsMsg.value =
        ok === out.results.length
          ? t("cluster.settings.dnsSyncDone", { ok, total: out.results.length })
          : t("cluster.settings.dnsSyncFailed", {
              fail: out.results.length - ok,
              total: out.results.length,
              error: firstErr,
            });
    }
    await refreshDnsRecords();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  } finally {
    dnsSyncing.value = false;
  }
}

/** 单条映射的状态徽标文本(提供商已删 > 失败 > 已停用 > 已同步 > 等待)。 */
function dnsStatusLabel(rec: MeshDnsRecord): string {
  if (rec.providerGone) return t("cluster.settings.dnsProviderGone");
  if (!rec.enabled) return t("cluster.settings.dnsDisabled");
  if (rec.lastError) return t("cluster.settings.dnsErrShort");
  if (rec.lastSyncedAt)
    return t("cluster.settings.dnsSyncedTo", { ip: rec.lastIp });
  return t("cluster.settings.dnsNeverSynced");
}

function fmtTime(s: string): string {
  return s ? new Date(s).toLocaleString() : "";
}

// ── Secure Mode 全集群统一开关 ──
// 状态只在「有进行中的指令」时随 10s 轮询刷新(每次刷新会 fan-out 查询各对端,
// 常态轮询属于对 mesh 的无谓压力);动作后总是立即刷新。
const swStatus = ref<MeshSwitchStatus | null>(null);
const swBusy = ref(false);
/** 进行中指令的剩余分钟(向下取整;负值显示 0)。 */
const swRemainMin = computed(() => {
  const eff = swStatus.value?.pending?.effectiveAt;
  if (!eff) return 0;
  return Math.max(0, Math.ceil((new Date(eff).getTime() - Date.now()) / 60_000));
});
const swHasPending = computed(
  () => !!swStatus.value?.pending && !swStatus.value.pending.appliedAt,
);
/**
 * 凭据签发入口的开关:优先取统一开关状态(动作后立即刷新、到期那拍即变 true),
 * 回退到设置快照 —— settings 只在整页加载与保存设置时刷新,单靠它会在开启后一直
 * 停留在「未开启」,凭据区永久禁用直到手动刷新页面。
 */
const secureModeOn = computed(
  () => swStatus.value?.secureMode ?? settings.value?.secureMode ?? false,
);

async function loadSwitchStatus(): Promise<void> {
  try {
    swStatus.value = await getMeshSecureModeStatus();
  } catch {
    // 拉取失败保留上次快照(轮询噪音)。
  }
}

/** 发起全集群切换:确认弹窗讲清「齐切」语义与生效时间。 */
async function doSwitchSecureMode(action: "enable" | "disable"): Promise<void> {
  const ok = await confirm.open({
    title:
      action === "enable"
        ? t("cluster.settings.swEnableTitle")
        : t("cluster.settings.swDisableTitle"),
    body: t("cluster.settings.swConfirmBody", { min: swRemainMin.value || 2 }),
    confirmLabel: t("cluster.settings.swConfirmLabel"),
    variant: action === "enable" ? "primary" : "danger",
  });
  if (!ok) return;
  swBusy.value = true;
  actionError.value = "";
  try {
    await switchMeshSecureMode({ action, effectiveInMinutes: 2 });
    await Promise.all([loadSwitchStatus(), loadStatus()]);
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  } finally {
    swBusy.value = false;
  }
}

async function doAbortSwitch(): Promise<void> {
  const changeId = swStatus.value?.pending?.changeId;
  if (!changeId) return;
  swBusy.value = true;
  try {
    await abortMeshSecureMode(changeId);
    await loadSwitchStatus();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  } finally {
    swBusy.value = false;
  }
}

// ── 临时凭据(EasyTier Secure Mode)──
// 列表刷新会 exec 一次 easytier-cli(经签发器),只挂在加载与动作后,不进轮询。
const creds = ref<MeshCredential[]>([]);
const credBusy = ref(false);
const credModalOpen = ref(false);
const credForm = ref({
  preset: "24h" as "24h" | "7d" | "30d" | "custom",
  hours: 48,
  remark: "",
});
/** 签发结果(credentialSecret 仅此一次;关闭弹窗即弃)。 */
const credResult = ref<{
  credentialId: string;
  credentialSecret: string;
  expiresAt: string;
} | null>(null);
const credSecretCopied = ref(false);
let credCopiedTimer: number | undefined;

/** 预设档位 → 秒;custom 用小时输入(1~2160 = 上限 90 天)。 */
function credTTLSeconds(): number {
  if (credForm.value.preset === "24h") return 86_400;
  if (credForm.value.preset === "7d") return 604_800;
  if (credForm.value.preset === "30d") return 2_592_000;
  return Math.min(2160, Math.max(1, Math.round(credForm.value.hours))) * 3600;
}

async function refreshCreds(): Promise<void> {
  try {
    creds.value = (await listMeshCredentials()).items ?? [];
  } catch {
    // 保留上次快照。
  }
}

async function doIssueCredential(): Promise<void> {
  credBusy.value = true;
  actionError.value = "";
  try {
    const res = await issueMeshCredential({
      ttlSeconds: credTTLSeconds(),
      remark: credForm.value.remark.trim() || undefined,
    });
    credResult.value = res;
    credSecretCopied.value = false;
    await refreshCreds();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  } finally {
    credBusy.value = false;
  }
}

async function doRevokeCredential(c: MeshCredential): Promise<void> {
  const ok = await confirm.open({
    title: t("cluster.settings.credRevokeTitle"),
    body: t("cluster.settings.credRevokeBody", { remark: c.remark || c.credentialId.slice(0, 8) }),
    confirmLabel: t("cluster.settings.credRevokeConfirm"),
    variant: "danger",
  });
  if (!ok) return;
  try {
    await revokeMeshCredential(c.credentialId);
    await refreshCreds();
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : String(err);
  }
}

async function copyCredSecret(): Promise<void> {
  if (!credResult.value) return;
  if (await copyText(credResult.value.credentialSecret)) {
    credSecretCopied.value = true;
    if (credCopiedTimer !== undefined) window.clearTimeout(credCopiedTimer);
    credCopiedTimer = window.setTimeout(() => {
      credSecretCopied.value = false;
    }, 2500);
  }
}

/** 人读 TTL(如 "24 小时" / "7 天" / "90 天")。 */
function fmtTTL(sec: number): string {
  if (sec % 86_400 === 0) {
    const d = sec / 86_400;
    return d === 1 ? t("cluster.settings.credTtlDay") : t("cluster.settings.credTtlDays", { d });
  }
  return t("cluster.settings.credTtlHours", { h: Math.round(sec / 3600) });
}

function credStatusLabel(c: MeshCredential): string {
  switch (c.status) {
    case "active":
      return t("cluster.settings.credStatusActive");
    case "revoked":
      return t("cluster.settings.credStatusRevoked");
    case "missing":
      return t("cluster.settings.credStatusMissing");
    default:
      return t("cluster.settings.credStatusExpired");
  }
}

// ── 凭据自动申请 API 令牌(外部系统 Bearer 认证)──
const apiTokens = ref<MeshApiToken[]>([]);
const tokenName = ref("");
const tokenBusy = ref(false);
/** 令牌区局部错误(创建/撤销/删除失败):顶部 actionError 横幅离本区太远,看不到。 */
const tokenError = ref("");
/** 创建结果(明文仅此一次;关闭弹窗即弃)。 */
const tokenResult = ref<{ name: string; token: string } | null>(null);
const tokenCopied = ref(false);
/** 本次结果是否已成功复制过(不随「已复制」提示 2.5s 复位;关闭守卫据此判断)。 */
const tokenCopyDone = ref(false);
let tokenCopiedTimer: number | undefined;

async function refreshTokens(): Promise<void> {
  try {
    apiTokens.value = (await listMeshApiTokens()).items ?? [];
  } catch {
    // 保留上次快照。
  }
}

async function doCreateToken(): Promise<void> {
  const name = tokenName.value.trim();
  if (!name) return;
  tokenBusy.value = true;
  tokenError.value = "";
  try {
    tokenResult.value = await createMeshApiToken(name);
    tokenCopied.value = false;
    tokenCopyDone.value = false;
    tokenName.value = "";
    await refreshTokens();
  } catch (err) {
    tokenError.value = err instanceof Error ? err.message : String(err);
  } finally {
    tokenBusy.value = false;
  }
}

async function doRevokeToken(tk: MeshApiToken): Promise<void> {
  const ok = await confirm.open({
    title: t("cluster.settings.tokenRevokeTitle"),
    body: t("cluster.settings.tokenRevokeBody", { name: tk.name }),
    confirmLabel: t("cluster.settings.tokenRevokeConfirm"),
    variant: "danger",
  });
  if (!ok) return;
  tokenError.value = "";
  try {
    await revokeMeshApiToken(tk.name);
    await refreshTokens();
  } catch (err) {
    tokenError.value = err instanceof Error ? err.message : String(err);
  }
}

/** 彻底删除已撤销令牌:释放名字(可同名重建),登记行移除;审计日志仍留痕。 */
async function doDeleteToken(tk: MeshApiToken): Promise<void> {
  const ok = await confirm.open({
    title: t("cluster.settings.tokenDeleteTitle"),
    body: t("cluster.settings.tokenDeleteBody", { name: tk.name }),
    confirmLabel: t("cluster.settings.tokenDeleteConfirm"),
    variant: "danger",
  });
  if (!ok) return;
  tokenError.value = "";
  try {
    await deleteMeshApiToken(tk.name);
    await refreshTokens();
  } catch (err) {
    tokenError.value = err instanceof Error ? err.message : String(err);
  }
}

async function copyApiToken(): Promise<void> {
  if (!tokenResult.value) return;
  if (await copyText(tokenResult.value.token)) {
    tokenCopied.value = true;
    tokenCopyDone.value = true;
    if (tokenCopiedTimer !== undefined) window.clearTimeout(tokenCopiedTimer);
    tokenCopiedTimer = window.setTimeout(() => {
      tokenCopied.value = false;
    }, 2500);
  }
}

/** 关闭一次性结果:未成功复制过先确认(明文丢弃后不可找回,只能撤销重建)。 */
async function closeTokenResult(): Promise<void> {
  if (tokenResult.value && !tokenCopyDone.value) {
    const ok = await confirm.open({
      title: t("cluster.settings.tokenCloseUnsavedTitle"),
      body: t("cluster.settings.tokenCloseUnsavedBody"),
      confirmLabel: t("cluster.settings.tokenCloseUnsavedConfirm"),
      variant: "danger",
    });
    if (!ok) return;
  }
  tokenResult.value = null;
  tokenCopied.value = false;
  if (tokenCopiedTimer !== undefined) window.clearTimeout(tokenCopiedTimer);
}

/** 聚焦即全选,方便无剪贴板权限时手动 Ctrl+C。 */
function selectTokenText(e: FocusEvent): void {
  (e.target as HTMLTextAreaElement).select();
}

onMounted(() => {
  void load();
  void loadStatus();
  void loadFirewall();
  void loadDns();
  void loadSwitchStatus();
  void refreshCreds();
  void refreshTokens();
  statusTimer = window.setInterval(() => {
    void loadStatus();
    void loadFirewall();
    void refreshDnsRecords();
    // 统一开关只在「有进行中指令」时轮询(刷新会 fan-out 查询全部对端)。
    if (swHasPending.value) void loadSwitchStatus();
  }, 10_000);
});

onUnmounted(() => {
  if (statusTimer !== undefined) window.clearInterval(statusTimer);
  if (tokenCopiedTimer !== undefined) window.clearTimeout(tokenCopiedTimer);
});
</script>

<template>
  <div class="mesh-settings">
    <p v-if="state === 'loading'">…</p>
    <p v-else-if="state === 'error'" class="err">{{ errorMsg }}</p>
    <div v-if="actionError" class="action-banner" role="alert">
      {{ t("cluster.settings.actionFailed") }}:{{ actionError }}
      <button class="link-btn" type="button" @click="actionError = ''">
        ✕
      </button>
    </div>

    <template v-if="state === 'ready' && settings">
      <!-- 运行状态条:配置完立即能看到「进程起没起、拿到虚拟 IP 没有、几个人在线」。 -->
      <section class="block">
        <div class="status-head">
          <h2>{{ t("cluster.settings.statusTitle") }}</h2>
          <router-link to="/cluster" class="link-btn"
            >{{ t("cluster.settings.viewCluster") }} →</router-link
          >
        </div>
        <div class="status-grid">
          <div class="st-item">
            <span class="et-label">{{ t("cluster.et.process") }}</span>
            <span
              class="st-value"
              :class="stProcess.ok ? 'ok-text' : 'warn-text'"
              >{{ stProcess.text }}</span
            >
          </div>
          <div class="st-item">
            <span class="et-label">{{ t("cluster.et.selfIp") }}</span>
            <span class="st-value mono">{{ stSelfIp }}</span>
          </div>
          <div class="st-item">
            <span class="et-label">{{ t("cluster.et.network") }}</span>
            <span class="st-value mono">{{ stNetwork }}</span>
          </div>
          <div class="st-item">
            <span class="et-label">{{ t("cluster.et.peers") }}</span>
            <span class="st-value">{{ stOnline }}</span>
          </div>
        </div>
        <p v-if="stError" class="et-hint warn-text">{{ stError }}</p>
        <p v-else-if="!settings.enabled" class="et-hint">
          {{ t("cluster.et.disabledHint") }}
        </p>
      </section>

      <!-- 身份与组网 -->
      <section class="block">
        <h2>{{ t("cluster.settings.identity") }}</h2>
        <div class="grid2">
          <label class="fld"
            ><span>{{ t("cluster.settings.nodeName") }}</span
            ><input v-model="form.name" class="inp" type="text"
          /></label>
          <label class="fld"
            ><span>{{ t("cluster.settings.nodeId") }}</span
            ><input
              :value="settings.nodeId"
              class="inp mono"
              type="text"
              readonly
          /></label>
        </div>
        <div class="grid2">
          <label class="fld"
            ><span>{{ t("cluster.settings.publicKey") }}</span
            ><input
              :value="settings.publicKey"
              class="inp mono"
              type="text"
              readonly
          /></label>
          <div class="fld">
            <span>{{ t("cluster.settings.enabled") }}</span>
            <label class="switch"
              ><input v-model="form.enabled" type="checkbox" />
              {{ t("cluster.settings.enabledHint") }}</label
            >
          </div>
        </div>
        <div class="row-end">
          <span v-if="saved" class="ok-text">{{
            t("cluster.settings.saved")
          }}</span>
          <AppButton :loading="saving" @click="persistSettings">{{
            t("cluster.settings.save")
          }}</AppButton>
        </div>
        <p class="hint">{{ t("cluster.settings.identitySaveHint") }}</p>
      </section>

      <section class="block">
        <h2>{{ t("cluster.settings.easytier") }}</h2>
        <div class="grid2">
          <label class="fld"
            ><span>{{ t("cluster.settings.mode") }}</span
            ><select v-model="form.easytierMode" class="inp">
              <option value="managed">
                {{ t("cluster.settings.modeManaged") }}
              </option>
              <option value="external">
                {{ t("cluster.settings.modeExternal") }}
              </option>
            </select></label
          >
          <label class="fld"
            ><span>{{ t("cluster.settings.rpc") }}</span
            ><input v-model="form.easytierRpc" class="inp mono" type="text"
          /></label>
        </div>
        <div class="grid2">
          <label class="fld"
            ><span>{{ t("cluster.settings.networkName") }}</span
            ><input
              v-model="form.networkName"
              class="inp"
              type="text"
              placeholder="pipewright-net"
          /></label>
          <div class="fld">
            <span>{{
              t("cluster.settings.networkSecret") +
              (settings.hasSecret ? " ✓" : "")
            }}</span>
            <div class="secret-row">
              <input
                v-model="form.networkSecret"
                class="inp mono"
                :type="secretRevealed ? 'text' : 'password'"
                autocomplete="new-password"
                :placeholder="
                  settings.hasSecret
                    ? t('cluster.settings.secretKept')
                    : t('cluster.settings.secretPlaceholder')
                "
              />
              <button class="mini-btn" type="button" @click="toggleSecret">
                {{
                  secretRevealed
                    ? t("cluster.settings.secretHide")
                    : t("cluster.settings.secretShow")
                }}
              </button>
              <button class="mini-btn" type="button" @click="generateSecret">
                {{ t("cluster.settings.secretGenerate") }}
              </button>
              <button class="mini-btn" type="button" @click="copySecret">
                {{
                  copied
                    ? t("cluster.settings.secretCopied")
                    : t("cluster.settings.secretCopy")
                }}
              </button>
            </div>
            <span class="hint">{{ t("cluster.settings.secretHint") }}</span>
          </div>
        </div>
        <div class="grid2">
          <label class="fld"
            ><span>{{ t("cluster.settings.virtualIp") }}</span
            ><input
              v-model="form.virtualIp"
              class="inp mono"
              type="text"
              :placeholder="t('cluster.settings.dhcp')"
          /></label>
          <label class="fld"
            ><span>{{ t("cluster.settings.peers") }}</span
            ><textarea
              v-model="form.peers"
              class="inp mono"
              rows="3"
              placeholder="tcp://1.2.3.4:11010"
            ></textarea>
          </label>
        </div>
        <label class="fld"
          ><span>{{ t("cluster.settings.proxyNetworks") }}</span
          ><textarea
            v-model="form.proxyNetworks"
            class="inp mono"
            rows="3"
            placeholder="192.168.30.0/24"
          ></textarea>
        </label>
        <label class="fld"
          ><span>{{ t("cluster.settings.acceptNetworks") }}</span
          ><textarea
            v-model="form.acceptNetworks"
            class="inp mono"
            rows="2"
            placeholder="172.20.0.0/16"
          ></textarea>
        </label>
        <label class="switch"
          ><input v-model="form.enableExitNode" type="checkbox" />
          {{ t("cluster.settings.enableExitNode") }}</label
        >
        <template v-if="form.easytierMode === 'managed'">
          <label class="switch"
            ><input v-model="form.listenWss443" type="checkbox" />
            {{ t("cluster.settings.listenWss443") }}</label
          >
          <span class="hint">{{ t("cluster.settings.listenWss443Hint") }}</span>
          <span
            v-if="form.listenWss443"
            class="bin-status"
            :class="{
              'ok-text': !wss443Probing && wss443Probe?.available,
              'warn-text': !wss443Probing && wss443Probe && !wss443Probe.available,
            }"
          >
            <template v-if="wss443Probing">{{ t("cluster.settings.wss443Checking") }}</template>
            <template v-else-if="wss443Probe?.available">{{
              t("cluster.settings.wss443CheckOk")
            }}</template>
            <template v-else-if="wss443Probe?.reason === 'in_use'">{{
              t("cluster.settings.wss443CheckBusy", {
                detail: wss443Probe.detail || t("cluster.settings.wss443CheckUnknown"),
              })
            }}</template>
            <template v-else-if="wss443Probe?.reason === 'permission'">{{
              t("cluster.settings.wss443CheckDenied")
            }}</template>
            <template v-else-if="wss443Probe">{{
              t("cluster.settings.wss443CheckError", {
                detail: wss443Probe.detail || wss443Probe.reason,
              })
            }}</template>
          </span>
        </template>
        <template v-if="form.easytierMode === 'managed'">
          <label class="switch"
            ><input v-model="form.relayOnly" type="checkbox" />
            {{ t("cluster.settings.relayOnly") }}</label
          >
          <span class="hint">{{ t("cluster.settings.relayOnlyHint") }}</span>
        </template>
        <div class="bin-row">
          <span class="bin-label">{{ t("cluster.settings.binaries") }}</span>
          <span
            class="bin-status"
            :class="{
              'ok-text': binaries?.corePath,
              'warn-text': !binaries?.corePath,
            }"
          >
            <template v-if="binaries?.downloading">{{
              t("cluster.settings.binDownloading")
            }}</template>
            <template v-else-if="binaries?.corePath">
              {{
                binaries.version
                  ? `v${binaries.version.replace(/^v/, "")} · `
                  : ""
              }}{{ t("cluster.settings.binReady") }}
            </template>
            <template v-else-if="binaries?.lastErr"
              >{{ t("cluster.settings.binFailed") }}:{{
                binaries.lastErr
              }}</template
            >
            <template v-else>{{ t("cluster.settings.binMissing") }}</template>
          </span>
          <span
            v-if="binaries?.cliPath || binaries?.corePath"
            class="bin-paths mono"
          >
            {{
              [binaries?.cliPath, binaries?.corePath]
                .filter(Boolean)
                .join(" · ")
            }}
          </span>
          <AppButton
            variant="default"
            :disabled="!!binaries?.downloading"
            @click="downloadBinaries"
          >
            {{
              binaries?.corePath
                ? t("cluster.settings.binRedownload")
                : t("cluster.settings.binDownload")
            }}
          </AppButton>
        </div>
        <div class="row-end">
          <span v-if="saved" class="ok-text">{{
            t("cluster.settings.saved")
          }}</span>
          <AppButton :loading="saving" @click="persistSettings">{{
            t("cluster.settings.save")
          }}</AppButton>
        </div>
      </section>

      <!-- 集群 DNS 映射:指定域名 A 记录自动指向本机虚拟 IP(后台自动跟随 + 手动立即同步) -->
      <section class="block">
        <h2>{{ t("cluster.settings.dnsTitle") }}</h2>
        <p class="hint">{{ t("cluster.settings.dnsDesc") }}</p>
        <p v-if="dnsProviders.length === 0" class="hint">
          {{ t("cluster.settings.dnsNoProviders") }}
          <router-link to="/settings/dns-providers">{{
            t("cluster.settings.dnsGoProviders")
          }}</router-link>
        </p>
        <template v-else>
          <table v-if="dnsRecords.length > 0" class="peer-list">
            <thead>
              <tr>
                <th>{{ t("cluster.settings.dnsFqdn") }}</th>
                <th>{{ t("cluster.settings.dnsProvider") }}</th>
                <th>{{ t("cluster.settings.dnsStatus") }}</th>
                <th>{{ t("cluster.settings.dnsLastSync") }}</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="rec in dnsRecords" :key="rec.id">
                <td class="mono">{{ rec.fqdn }}</td>
                <td>
                  <template v-if="rec.providerGone">
                    <span class="err">{{
                      t("cluster.settings.dnsProviderGone")
                    }}</span>
                  </template>
                  <template v-else>
                    {{ rec.providerName }}
                    <span class="muted">({{ rec.providerType }})</span>
                  </template>
                </td>
                <td>
                  <span
                    class="badge"
                    :class="{
                      on:
                        rec.enabled &&
                        !rec.providerGone &&
                        !rec.lastError &&
                        !!rec.lastSyncedAt,
                    }"
                    >{{ dnsStatusLabel(rec) }}</span
                  >
                  <div v-if="rec.lastError" class="err err-sm">
                    {{ rec.lastError }}
                  </div>
                </td>
                <td class="mono">{{ fmtTime(rec.lastSyncedAt) || "—" }}</td>
                <td>
                  <label class="switch"
                    ><input
                      type="checkbox"
                      :checked="rec.enabled"
                      @change="toggleDnsRecord(rec)"
                    />
                    {{ t("cluster.settings.dnsEnabled") }}</label
                  >
                  <button
                    class="link-btn"
                    type="button"
                    @click="removeDnsRecord(rec)"
                  >
                    {{ t("cluster.settings.dnsDelete") }}
                  </button>
                </td>
              </tr>
            </tbody>
          </table>
          <p v-else class="hint">{{ t("cluster.settings.dnsEmpty") }}</p>
          <div class="grid2">
            <label class="fld"
              ><span>{{ t("cluster.settings.dnsProvider") }}</span
              ><select v-model="dnsForm.providerId" class="inp">
                <option
                  v-for="p in dnsProviders"
                  :key="p.id"
                  :value="p.id"
                >
                  {{ p.name }}({{ p.type }} ·
                  {{ p.zones.map((z) => z.baseDomain).join(", ") }})
                </option>
              </select></label
            >
            <label class="fld"
              ><span>{{ t("cluster.settings.dnsFqdn") }}</span
              ><input
                v-model="dnsForm.fqdn"
                class="inp mono"
                type="text"
                placeholder="home.example.com"
                @keyup.enter="addDnsRecord"
            /></label>
          </div>
          <p v-if="selectedDnsProvider" class="hint">
            {{
              t("cluster.settings.dnsZoneHint", {
                zones: selectedDnsProvider.zones
                  .map((z) => z.baseDomain)
                  .join("、"),
              })
            }}
          </p>
          <div class="row-end">
            <span v-if="dnsMsg" :class="dnsMsgErr ? 'err' : 'ok-text'">{{
              dnsMsg
            }}</span>
            <AppButton
              v-if="dnsRecords.length > 0"
              variant="default"
              :loading="dnsSyncing"
              @click="syncDnsNow"
              >{{ t("cluster.settings.dnsSync") }}</AppButton
            >
            <AppButton
              variant="default"
              :disabled="!dnsForm.providerId || !dnsForm.fqdn.trim()"
              @click="addDnsRecord"
              >{{ t("cluster.settings.dnsAdd") }}</AppButton
            >
          </div>
        </template>
      </section>

      <!-- 防火墙访问限制(两步生效):apply 临时生效 → 从本机/mesh 访问后 confirm 固化;
           rollback/disable 是逃生通道,任何时候可用。 -->
      <section class="block">
        <h2>{{ t("cluster.settings.fwTitle") }}</h2>
        <p class="hint">{{ t("cluster.settings.fwHint") }}</p>
        <p v-if="fw && !fw.detect.supported" class="et-hint warn-text">
          {{ fw.detect.reason }}
        </p>

        <div v-if="fw" class="fw-banner" :class="`fw-${fw.phase}`">
          <template v-if="fw.phase === 'off'">
            <span>{{ t("cluster.settings.fwStatusOff") }}</span>
          </template>
          <template v-else-if="fw.phase === 'pending'">
            <span class="fw-phase-text">{{
              t("cluster.settings.fwStatusPending")
            }}</span>
            <span class="mono"
              >{{ t("cluster.settings.fwLblPorts") }}
              {{ fw.pending.ports.join(", ") }} ·
              {{ t("cluster.settings.fwLblCidrs") }}
              {{ fw.pending.cidrs.join(", ") || "—" }}</span
            >
            <span>{{
              t("cluster.settings.fwRemainHint", { min: fwRemainMin })
            }}</span>
          </template>
          <template v-else>
            <span class="fw-phase-text ok-text">{{
              t("cluster.settings.fwStatusActive")
            }}</span>
            <span class="mono"
              >{{ t("cluster.settings.fwLblPorts") }}
              {{ fw.confirmed.ports.join(", ") }} ·
              {{ t("cluster.settings.fwLblCidrs") }}
              {{ fw.confirmed.cidrs.join(", ") || "—" }}</span
            >
          </template>
          <!-- 443 等端口归集群 wss 监听时不在保护集内(端口列表仍是快照原值),显式标注。 -->
          <span v-if="fw.excludedPorts?.length" class="warn-text" role="status">{{
            t("cluster.settings.fwExcluded", { ports: fw.excludedPorts.join(", ") })
          }}</span>
          <span v-if="fw.statusDetail" class="muted">{{
            fw.statusDetail
          }}</span>
        </div>

        <div class="grid2">
          <label class="fld">
            <span>{{ t("cluster.settings.fwPorts") }}</span>
            <input
              v-model="fwPortsText"
              class="inp mono"
              type="text"
              @input="fwDraftTouched = true"
            />
          </label>
          <label class="fld">
            <span>{{ t("cluster.settings.fwExtraCidrs") }}</span>
            <textarea
              v-model="fwExtraText"
              class="inp mono"
              rows="2"
              :placeholder="t('cluster.settings.fwExtraPlaceholder')"
              @input="fwDraftTouched = true"
            ></textarea>
          </label>
        </div>
        <p class="hint">{{ t("cluster.settings.fwCidrsHint") }}</p>

        <div class="row-end fw-actions">
          <span v-if="saved" class="ok-text">{{
            t("cluster.settings.saved")
          }}</span>
          <AppButton
            variant="default"
            :loading="fwBusy"
            @click="persistFirewallDraft"
            >{{ t("cluster.settings.fwSaveDraft") }}</AppButton
          >
          <AppButton
            variant="primary"
            :disabled="!fw?.detect.supported"
            :loading="fwBusy"
            @click="doApplyFirewall"
            >{{ t("cluster.settings.fwApply") }}</AppButton
          >
          <AppButton
            v-if="fw?.phase === 'pending'"
            variant="primary"
            :disabled="!fw.confirmAllowed || fwBusy"
            @click="doConfirmFirewall"
            >{{ t("cluster.settings.fwConfirm") }}</AppButton
          >
          <AppButton
            v-if="fw?.phase === 'pending'"
            variant="default"
            :disabled="fwBusy"
            @click="doRollbackFirewall"
            >{{ t("cluster.settings.fwRollback") }}</AppButton
          >
          <AppButton
            v-if="fw?.phase !== 'off'"
            variant="danger"
            :disabled="fwBusy"
            @click="doDisableFirewall"
            >{{ t("cluster.settings.fwDisable") }}</AppButton
          >
        </div>
        <p v-if="fw?.phase === 'pending'" class="hint">
          <template v-if="fw.confirmAllowed">{{
            t("cluster.settings.fwConfirmAllowedHint", { ip: fw.sourceIp })
          }}</template>
          <template v-else>{{
            t("cluster.settings.fwConfirmBlockedHint", { ip: fw.sourceIp })
          }}</template>
        </p>
      </section>

      <!-- 集群客户端(Win11 pwclient):导出加入配置 —— 首选复制文本(pwclient 粘贴即用)。 -->
      <section class="block">
        <h2>{{ t("cluster.settings.clientTitle") }}</h2>
        <p class="hint">{{ t("cluster.settings.clientHint") }}</p>
        <div class="row-end">
          <AppButton variant="default" @click="exportClientConfig">{{
            t("cluster.settings.exportClientConfig")
          }}</AppButton>
        </div>
      </section>

      <!-- Secure Mode(全集群统一开关):两阶段齐切,不是本节点单开关。 -->
      <section class="block">
        <h2>{{ t("cluster.settings.swTitle") }}</h2>
        <p class="hint">{{ t("cluster.settings.swHint") }}</p>
        <div class="sw-state-row">
          <span
            class="badge"
            :class="{ on: swStatus?.secureMode }"
          >{{ swStatus?.secureMode ? t("cluster.settings.swOn") : t("cluster.settings.swOff") }}</span>
          <template v-if="swHasPending && swStatus?.pending">
            <span class="mono">{{ t("cluster.settings.swPendingAction", { action: swStatus.pending.action }) }}</span>
            <span>{{ t("cluster.settings.swPendingAt", { min: swRemainMin }) }}</span>
            <AppButton variant="danger" :disabled="swBusy" @click="doAbortSwitch">{{
              t("cluster.settings.swAbort")
            }}</AppButton>
          </template>
        </div>
        <table v-if="swStatus?.nodes?.length" class="peer-list">
          <thead>
            <tr>
              <th>{{ t("cluster.peers.name") }}</th>
              <th>{{ t("cluster.settings.swColOnline") }}</th>
              <th>{{ t("cluster.settings.swColSecure") }}</th>
              <th>{{ t("cluster.settings.swColState") }}</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="n in swStatus.nodes" :key="n.nodeId">
              <td>{{ (n.isSelf ? t("cluster.settings.swSelfMark") + " " : "") + (n.name || n.nodeId.slice(0, 8)) }}</td>
              <td>{{ n.online ? t("cluster.settings.swOnline") : t("cluster.settings.swOffline") }}</td>
              <td>{{ n.secureMode ? t("cluster.settings.swOn") : t("cluster.settings.swOff") }}</td>
              <td>
                <span v-if="n.applied" class="ok-text">{{ t("cluster.settings.swApplied") }}</span>
                <span v-else-if="n.acked" class="warn-text">{{ t("cluster.settings.swArmed") }}</span>
                <span v-else class="muted">{{ t("cluster.settings.swIdle") }}</span>
              </td>
            </tr>
          </tbody>
        </table>
        <!-- 无虚拟 IP 的对端无法纳入齐切(保持旧态):显式列出,避免静默混跑。 -->
        <p v-if="swStatus?.skipped?.length" class="et-hint warn-text">
          {{ t("cluster.settings.swSkippedHint", { nodes: swStatus.skipped.join(", ") }) }}
        </p>
        <div class="row-end">
          <AppButton
            v-if="!swStatus?.secureMode"
            variant="primary"
            :disabled="swBusy || swHasPending"
            @click="doSwitchSecureMode('enable')"
            >{{ t("cluster.settings.swEnableBtn") }}</AppButton
          >
          <AppButton
            v-else
            variant="danger"
            :disabled="swBusy || swHasPending"
            @click="doSwitchSecureMode('disable')"
            >{{ t("cluster.settings.swDisableBtn") }}</AppButton
          >
        </div>
      </section>

      <!-- 临时凭据(Secure Mode 开启后可用;secret 仅签发时显示一次)。 -->
      <section class="block">
        <h2>{{ t("cluster.settings.credTitle") }}</h2>
        <p class="hint">{{ t("cluster.settings.credHint") }}</p>
        <div class="row-end">
          <AppButton
            variant="primary"
            :disabled="!secureModeOn"
            @click="credModalOpen = true; credResult = null"
            >{{ t("cluster.settings.credIssueBtn") }}</AppButton
          >
        </div>
        <p v-if="!secureModeOn" class="et-hint warn-text">
          {{ t("cluster.settings.credNeedsSecure") }}
        </p>
        <table v-if="creds.length" class="peer-list">
          <thead>
            <tr>
              <th>{{ t("cluster.settings.credColRemark") }}</th>
              <th>{{ t("cluster.settings.credColCreated") }}</th>
              <th>{{ t("cluster.settings.credColExpires") }}</th>
              <th>{{ t("cluster.settings.credColStatus") }}</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="c in creds" :key="c.credentialId">
              <td>{{ c.remark || "—" }}</td>
              <td>{{ fmtTime(c.createdAt) }}</td>
              <td>{{ fmtTime(c.expiresAt) }}</td>
              <td>
                <span
                  :class="{
                    'ok-text': c.status === 'active',
                    'warn-text': c.status === 'missing',
                  }"
                  >{{ credStatusLabel(c) }}</span
                >
              </td>
              <td>
                <button
                  v-if="c.status === 'active' || c.status === 'missing'"
                  class="link-btn"
                  type="button"
                  @click="doRevokeCredential(c)"
                >
                  {{ t("cluster.settings.credRevoke") }}
                </button>
              </td>
            </tr>
          </tbody>
        </table>
        <p v-else class="muted">{{ t("cluster.settings.credEmpty") }}</p>
      </section>

      <!-- 凭据自动申请 API 令牌:外部系统 Bearer 认证用(明文仅创建时显示一次)。 -->
      <section class="block">
        <h2>{{ t("cluster.settings.tokenTitle") }}</h2>
        <p class="hint">{{ t("cluster.settings.tokenHint") }}</p>
        <div class="grid2">
          <label class="fld">
            <span>{{ t("cluster.settings.tokenName") }}</span>
            <input v-model="tokenName" class="inp" type="text" maxlength="64" />
          </label>
          <div class="fld row-end">
            <AppButton variant="default" :disabled="!tokenName.trim() || tokenBusy" @click="doCreateToken">{{
              t("cluster.settings.tokenCreate")
            }}</AppButton>
          </div>
        </div>
        <div v-if="tokenError" class="action-banner token-error" role="alert">
          {{ tokenError }}
          <button class="link-btn" type="button" @click="tokenError = ''">✕</button>
        </div>
        <table v-if="apiTokens.length" class="peer-list">
          <thead>
            <tr>
              <th>{{ t("cluster.settings.tokenName") }}</th>
              <th>{{ t("cluster.settings.tokenCreated") }}</th>
              <th>{{ t("cluster.settings.tokenLastUsed") }}</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="tk in apiTokens" :key="tk.name">
              <td class="mono">{{ tk.name }}</td>
              <td>{{ fmtTime(tk.createdAt) }}</td>
              <td>{{ tk.revokedAt ? t("cluster.settings.tokenRevoked") : fmtTime(tk.lastUsedAt) || "—" }}</td>
              <td>
                <button
                  v-if="!tk.revokedAt"
                  class="link-btn"
                  type="button"
                  @click="doRevokeToken(tk)"
                >
                  {{ t("cluster.settings.tokenRevoke") }}
                </button>
                <button
                  v-else
                  class="link-btn"
                  type="button"
                  @click="doDeleteToken(tk)"
                >
                  {{ t("cluster.settings.tokenDelete") }}
                </button>
              </td>
            </tr>
          </tbody>
        </table>
        <p v-else class="muted">{{ t("cluster.settings.tokenEmpty") }}</p>
      </section>

      <!-- 申请凭据弹窗:预设 TTL + 备注 → 签发 → 一次性结果(复制密钥)。 -->
      <div
        v-if="credModalOpen"
        class="yaml-scrim"
        @click.self="credModalOpen = false"
      >
        <div class="yaml-modal" role="dialog" aria-modal="true" :aria-label="t('cluster.settings.credTitle')">
          <div class="yaml-head">
            <div>
              <div class="yaml-title">{{ t("cluster.settings.credTitle") }}</div>
              <div class="yaml-sub">{{ t("cluster.settings.credModalHint") }}</div>
            </div>
            <button class="yaml-close" type="button" @click="credModalOpen = false">✕</button>
          </div>
          <div v-if="!credResult" class="yaml-body cred-form">
            <label class="fld">
              <span>{{ t("cluster.settings.credTtl") }}</span>
              <select v-model="credForm.preset" class="inp">
                <option value="24h">{{ t("cluster.settings.credTtl24h") }}</option>
                <option value="7d">{{ t("cluster.settings.credTtl7d") }}</option>
                <option value="30d">{{ t("cluster.settings.credTtl30d") }}</option>
                <option value="custom">{{ t("cluster.settings.credTtlCustom") }}</option>
              </select>
            </label>
            <label v-if="credForm.preset === 'custom'" class="fld">
              <span>{{ t("cluster.settings.credTtlHoursLabel") }}</span>
              <input v-model.number="credForm.hours" class="inp" type="number" min="1" max="2160" />
            </label>
            <label class="fld">
              <span>{{ t("cluster.settings.credColRemark") }}</span>
              <input v-model="credForm.remark" class="inp" type="text" maxlength="200" />
            </label>
          </div>
          <div v-else class="yaml-body cred-result">
            <p class="et-hint warn-text">{{ t("cluster.settings.credSecretOnce") }}</p>
            <label class="fld">
              <span>{{ t("cluster.settings.credSecretLabel") }}</span>
              <textarea class="yaml-text mono" readonly :value="credResult.credentialSecret" rows="3" spellcheck="false" />
            </label>
            <p class="hint">{{ t("cluster.settings.credExpiresAt", { time: fmtTime(credResult.expiresAt) }) }}</p>
          </div>
          <div class="yaml-foot">
            <template v-if="!credResult">
              <AppButton variant="primary" :loading="credBusy" @click="doIssueCredential">{{
                t("cluster.settings.credIssueConfirm")
              }}</AppButton>
            </template>
            <template v-else>
              <span v-if="credSecretCopied" class="ok-text">{{ t("cluster.settings.credCopied") }}</span>
              <AppButton variant="default" @click="credModalOpen = false">{{
                t("cluster.settings.credClose")
              }}</AppButton>
              <AppButton variant="primary" @click="copyCredSecret">{{
                t("cluster.settings.credCopySecret")
              }}</AppButton>
            </template>
          </div>
        </div>
      </div>

      <!-- API 令牌创建结果一次性展示:明文仅存在于本次响应,关闭即弃。
           有意不支持点遮罩关闭 —— 防误触丢失不可找回的明文;未复制时关闭需二次确认。 -->
      <div v-if="tokenResult" class="yaml-scrim">
        <div
          class="yaml-modal"
          role="dialog"
          aria-modal="true"
          :aria-label="t('cluster.settings.tokenResultTitle')"
        >
          <div class="yaml-head">
            <div>
              <div class="yaml-title">
                {{ t("cluster.settings.tokenResultTitle") }}
              </div>
              <div class="yaml-sub mono">{{ tokenResult.name }}</div>
            </div>
            <button
              class="yaml-close"
              type="button"
              :aria-label="t('cluster.settings.yamlClose')"
              @click="closeTokenResult"
            >
              ✕
            </button>
          </div>
          <div class="yaml-body cred-result">
            <p class="et-hint warn-text">
              {{ t("cluster.settings.tokenSecretOnce") }}
            </p>
            <label class="fld">
              <span>{{ t("cluster.settings.tokenValueLabel") }}</span>
              <textarea
                class="yaml-text mono token-text"
                readonly
                :value="tokenResult.token"
                rows="2"
                spellcheck="false"
                @focus="selectTokenText"
              />
            </label>
            <p class="hint">{{ t("cluster.settings.tokenUsageHint") }}</p>
          </div>
          <div class="yaml-foot">
            <span v-if="tokenCopied" class="ok-text">{{
              t("cluster.settings.tokenCopied")
            }}</span>
            <AppButton variant="default" @click="closeTokenResult">{{
              t("cluster.settings.tokenClose")
            }}</AppButton>
            <AppButton variant="primary" @click="copyApiToken">{{
              t("cluster.settings.tokenCopy")
            }}</AppButton>
          </div>
        </div>
      </div>

      <!-- 导出配置弹窗:只读 YAML + 复制(主路径)+ 下载文件(兜底)。 -->
      <div
        v-if="clientYamlOpen"
        class="yaml-scrim"
        @click.self="clientYamlOpen = false"
      >
        <div
          class="yaml-modal"
          role="dialog"
          aria-modal="true"
          :aria-label="t('cluster.settings.clientYamlTitle')"
        >
          <div class="yaml-head">
            <div>
              <div class="yaml-title">
                {{ t("cluster.settings.clientYamlTitle") }}
              </div>
              <div class="yaml-sub">
                {{ t("cluster.settings.clientYamlHint") }}
              </div>
            </div>
            <button
              class="yaml-close"
              type="button"
              :aria-label="t('cluster.settings.yamlClose')"
              @click="clientYamlOpen = false"
            >
              ✕
            </button>
          </div>
          <div class="yaml-body">
            <textarea
              id="client-yaml-text"
              class="yaml-text"
              readonly
              :value="clientYaml"
              rows="14"
              spellcheck="false"
            />
          </div>
          <div class="yaml-foot">
            <span v-if="yamlCopied" class="ok-text">{{
              t("cluster.settings.yamlCopied")
            }}</span>
            <AppButton variant="default" @click="downloadClientYaml">{{
              t("cluster.settings.downloadYaml")
            }}</AppButton>
            <AppButton variant="primary" @click="copyClientYaml">{{
              t("cluster.settings.copyYaml")
            }}</AppButton>
          </div>
        </div>
      </div>

      <!-- 授权单 -->
      <section class="block">
        <h2>{{ t("cluster.settings.acl") }}</h2>
        <p class="hint">{{ t("cluster.settings.aclHint") }}</p>
        <div
          v-for="row in [
            'visibleTo',
            'pushAllowed',
            'triggerAllowed',
            'forwardAllowed',
            'buildAllowed',
            'switchAllowed',
          ] as const"
          :key="row"
          class="acl-row"
        >
          <span class="acl-name">{{ t(`cluster.settings.${row}`) }}</span>
          <span class="acl-badges">
            <span v-if="knownPeers.length === 0" class="muted">{{
              t("cluster.settings.noPeers")
            }}</span>
            <button
              v-for="p in knownPeers"
              :key="p.nodeId"
              class="badge"
              :class="{ on: acl[row].includes(p.nodeId) }"
              type="button"
              @click="toggleACL(row, p.nodeId)"
            >
              {{ p.name || p.nodeId.slice(0, 8) }}
            </button>
          </span>
        </div>
        <div class="row-end">
          <span v-if="saved" class="ok-text">{{
            t("cluster.settings.saved")
          }}</span>
          <AppButton :loading="saving" @click="persistACL">{{
            t("cluster.settings.saveAcl")
          }}</AppButton>
        </div>
      </section>

      <!-- 节点注册表 -->
      <section class="block">
        <h2>{{ t("cluster.settings.peersTitle") }}</h2>
        <table class="peer-list">
          <thead>
            <tr>
              <th>{{ t("cluster.peers.name") }}</th>
              <th>{{ t("cluster.peers.virtualIp") }}</th>
              <th>{{ t("cluster.settings.publicUrl") }}</th>
              <th>src</th>
              <th></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="p in peers" :key="p.nodeId">
              <td>{{ p.name || p.nodeId.slice(0, 8) }}</td>
              <td class="mono">{{ p.virtualIp || "—" }}</td>
              <td class="mono">{{ p.publicUrl || "—" }}</td>
              <td>{{ p.source }}</td>
              <td>
                <button
                  class="link-btn"
                  type="button"
                  @click="removePeer(p.nodeId)"
                >
                  {{ t("cluster.settings.removePeer") }}
                </button>
              </td>
            </tr>
          </tbody>
        </table>
        <div class="grid5">
          <label class="fld"
            ><span>{{ t("cluster.settings.mNodeId") }}</span
            ><input v-model="manualPeer.nodeId" class="inp mono" type="text"
          /></label>
          <label class="fld"
            ><span>{{ t("cluster.settings.mName") }}</span
            ><input v-model="manualPeer.name" class="inp" type="text"
          /></label>
          <label class="fld"
            ><span>{{ t("cluster.peers.virtualIp") }}</span
            ><input v-model="manualPeer.virtualIp" class="inp mono" type="text"
          /></label>
          <label class="fld"
            ><span>{{ t("cluster.settings.mPort") }}</span
            ><input
              v-model.number="manualPeer.apiPort"
              class="inp"
              type="number"
          /></label>
          <label class="fld"
            ><span>{{ t("cluster.settings.publicUrl") }}</span
            ><input
              v-model="manualPeer.publicUrl"
              class="inp"
              type="text"
              placeholder="https://…"
          /></label>
        </div>
        <p class="hint">{{ t("cluster.settings.publicUrlHint") }}</p>
        <div class="row-end">
          <AppButton variant="default" @click="addManualPeer">{{
            t("cluster.settings.addPeer")
          }}</AppButton>
        </div>
      </section>
    </template>
  </div>
</template>

<style scoped>
.mesh-settings {
  display: flex;
  flex-direction: column;
  gap: 20px;
}
.block {
  border: 1px solid var(--color-border);
  border-radius: 10px;
  padding: 16px;
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.block h2 {
  margin: 0;
  font-size: 15px;
}
.grid2 {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 12px;
}
.grid5 {
  display: grid;
  grid-template-columns: 1.4fr 1fr 1fr 0.5fr 1.2fr;
  gap: 8px;
}
.sw-state-row {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}
.cred-form,
.cred-result {
  display: flex;
  flex-direction: column;
  gap: 12px;
}
/* 令牌明文短(48 字符),覆盖 yaml-text 的导出用大高度;长令牌允许折行。 */
.token-text {
  min-height: 0;
  resize: none;
  word-break: break-all;
}
.token-error {
  margin-top: 10px;
}
.inp {
  width: 100%;
  box-sizing: border-box;
  background: var(--color-bg-soft);
  border: 1px solid var(--color-border);
  border-radius: 6px;
  padding: 7px 10px;
  color: var(--color-text);
  font-size: 13px;
}
.mono {
  font-family: var(--font-mono, monospace);
}
.switch {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
}
.fld {
  display: flex;
  flex-direction: column;
  gap: 4px;
  font-size: 12px;
  color: var(--color-text-muted);
}
.secret-row {
  display: flex;
  gap: 6px;
  align-items: stretch;
}
.secret-row .inp {
  flex: 1;
  min-width: 0;
}
.mini-btn {
  border: 1px solid var(--color-border);
  background: var(--color-bg-soft);
  color: var(--color-text);
  border-radius: 6px;
  padding: 0 10px;
  font-size: 12px;
  cursor: pointer;
  white-space: nowrap;
}
.mini-btn:disabled {
  opacity: 0.5;
  cursor: default;
}
.status-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
}
.status-head h2 {
  margin: 0;
}
.status-grid {
  display: flex;
  flex-wrap: wrap;
  gap: 24px;
}
.st-item {
  display: flex;
  flex-direction: column;
  gap: 2px;
}
.st-value {
  font-size: 14px;
  font-weight: 600;
}
.action-banner {
  display: flex;
  align-items: center;
  gap: 8px;
  border: 1px solid var(--color-amber);
  border-radius: 8px;
  padding: 8px 12px;
  color: var(--color-amber);
  font-size: 13px;
}
.bin-row {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}
.bin-label {
  font-size: 13px;
  font-weight: 600;
}
.bin-status {
  font-size: 13px;
  flex: 1;
  min-width: 200px;
}
.bin-paths {
  width: 100%;
  font-size: 11px;
  color: var(--color-text-muted);
  word-break: break-all;
}
.hint {
  margin: 0;
  color: var(--color-text-muted);
  font-size: 12px;
}
.row-end {
  display: flex;
  justify-content: flex-end;
  align-items: center;
  gap: 12px;
}
.acl-row {
  display: flex;
  align-items: flex-start;
  gap: 12px;
}
.acl-name {
  min-width: 130px;
  font-size: 13px;
  font-weight: 600;
  padding-top: 3px;
}
.acl-badges {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}
.badge {
  border: 1px solid var(--color-border);
  background: none;
  color: var(--color-text-muted);
  border-radius: 999px;
  padding: 2px 10px;
  font-size: 12px;
  cursor: pointer;
}
.badge.on {
  border-color: var(--color-primary);
  color: var(--color-primary);
  background: var(--color-primary-soft, rgba(76, 110, 245, 0.12));
}
.peer-list {
  width: 100%;
  border-collapse: collapse;
  font-size: 13px;
}
.peer-list th {
  text-align: left;
  color: var(--color-text-muted);
  font-weight: 500;
  padding: 4px 8px;
  border-bottom: 1px solid var(--color-border);
}
.peer-list td {
  padding: 6px 8px;
  border-bottom: 1px solid var(--color-border);
}
.link-btn {
  background: none;
  border: none;
  color: var(--color-primary);
  cursor: pointer;
  font-size: 13px;
  padding: 0;
}
.ok-text {
  color: var(--color-green);
  font-size: 13px;
}
.err {
  color: var(--color-amber);
}
.err-sm {
  font-size: 12px;
  margin-top: 2px;
  word-break: break-all;
}
.muted {
  color: var(--color-text-muted);
  font-size: 12px;
}

/* ─── 防火墙限制(两步生效) ─────────── */
.fw-banner {
  border: 1px solid var(--color-border);
  border-radius: 8px;
  padding: 10px 12px;
  font-size: 13px;
  display: flex;
  flex-direction: column;
  gap: 4px;
}
.fw-banner.fw-pending {
  border-color: var(--color-amber);
}
.fw-banner.fw-active {
  border-color: var(--color-green);
}
.fw-phase-text {
  font-weight: 600;
}
.fw-banner.fw-pending .fw-phase-text {
  color: var(--color-amber);
}
.fw-actions {
  flex-wrap: wrap;
}

/* ─── 导出配置弹窗(复制文本为主路径) ─────────── */
.yaml-scrim {
  position: fixed;
  inset: 0;
  background: oklch(0% 0 0 / 0.62);
  display: grid;
  place-items: center;
  z-index: 100;
  padding: 24px;
}
.yaml-modal {
  width: 100%;
  max-width: 640px;
  max-height: min(90vh, calc(100dvh - 48px));
  display: flex;
  flex-direction: column;
  background: var(--color-card);
  border: 1px solid var(--color-border-strong);
  border-radius: var(--rounded-xl);
  box-shadow: var(--shadow-modal);
  overflow: hidden;
}
.yaml-head {
  display: flex;
  align-items: flex-start;
  gap: 12px;
  padding: 18px 20px 14px;
  border-bottom: 1px solid var(--color-border);
}
.yaml-title {
  font-size: 1rem;
  font-weight: 600;
  color: var(--color-text);
  letter-spacing: -0.01em;
}
.yaml-sub {
  font-size: 0.78rem;
  color: var(--color-faint);
  margin-top: 3px;
  line-height: 1.5;
}
.yaml-close {
  margin-left: auto;
  flex-shrink: 0;
  width: 30px;
  height: 30px;
  border-radius: var(--rounded-md);
  border: none;
  background: transparent;
  color: var(--color-faint);
  cursor: pointer;
  display: grid;
  place-items: center;
}
.yaml-close:hover {
  color: var(--color-text);
  background: var(--color-inset);
}
.yaml-body {
  padding: 16px 20px;
  min-height: 0;
  overflow-y: auto;
}
.yaml-text {
  width: 100%;
  min-height: 240px;
  resize: vertical;
  font-family: var(--font-mono, monospace);
  font-size: 0.8rem;
  line-height: 1.5;
  padding: 10px 12px;
  border-radius: var(--rounded-md);
  border: 1px solid var(--color-border);
  background: var(--color-inset);
  color: var(--color-text);
}
.yaml-foot {
  display: flex;
  justify-content: flex-end;
  align-items: center;
  gap: 8px;
  padding: 0 20px 18px;
}
</style>
