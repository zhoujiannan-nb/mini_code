import { api, ROUTES } from "./api.js";
import { getState, setState, toast } from "./store.js";
import { resetToNew } from "./actions.js";

const LS_SETTAB_KEY = "mc-settab";

export function restoreSettingsPage() {
  try {
    const id = localStorage.getItem(LS_SETTAB_KEY);
    if (id) setState({ settingsPage: id });
  } catch (e) {}
}

export function openSettings() {
  restoreSettingsPage();
  setState({ settingsOpen: true });
}

export function closeSettingsPanel() {
  setState({ settingsOpen: false });
}

export function setSettingsPage(id) {
  setState({ settingsPage: id });
  try { localStorage.setItem(LS_SETTAB_KEY, id); } catch (e) {}
}

export function loadConfig() {
  return api(ROUTES.config);
}

export function saveConfig(cfg) {
  return api(ROUTES.config, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(cfg),
  });
}

export function probeModel(body) {
  return api(ROUTES.llmProbe, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
}

export function fetchModels(baseUrl, apiKey) {
  return api(ROUTES.llmModels, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ base_url: baseUrl, api_key: apiKey }),
  });
}

export const PLUGIN_CATEGORIES = [
  { key: "process", icon: "⚙️", title: "程序", hint: "mini_code 启动并保活的外部进程" },
  { key: "tool", icon: "🔧", title: "工具", hint: "追加给模型的工具" },
];

export function plCatMeta(cat) {
  return PLUGIN_CATEGORIES.find((c) => c.key === cat) ||
    { key: cat || "tool", icon: "🧩", title: cat || "其他", hint: "" };
}

export function pluginState() { return getState().plugins; }
function patchPlugins(patch) {
  setState((s) => ({ ...s, plugins: { ...s.plugins, ...patch } }));
}

export async function loadPluginCentre(msg) {
  try {
    const r = await api(ROUTES.plugins);
    patchPlugins({ list: r.plugins || [], dir: r.dir || getState().plugins.dir });
    if (msg) toast(msg, "ok");
  } catch (e) {
    patchPlugins({ list: [], sel: "" });
    toast("读取插件列表失败:" + e.message, "err");
  }
}

export async function plFetchCatalog() {
  try {
    const r = await api(ROUTES.pluginCatalog);
    patchPlugins({
      repo: r.repo || getState().plugins.repo,
      catalog: r.entries || [],
      catalogMsg: (r.entries || []).length ? "" : "插件仓库里还没有可下载的插件",
    });
  } catch (e) {
    patchPlugins({ catalog: [], catalogMsg: "读取失败:" + e.message });
  }
}

export async function plToggle(id, on) {
  try {
    await api(ROUTES.pluginToggle(id), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ enabled: on }),
    });
    await loadPluginCentre(on ? "已启用" : "已停用");
  } catch (e) {
    toast("操作失败:" + e.message, "err");
    await loadPluginCentre();
  }
}

export async function plProcess(id, action) {
  patchPlugins({ busy: id });
  try {
    const r = await api(ROUTES.pluginProcess(id), {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ action }),
    });
    toast(r.message || "完成", "ok");
  } catch (e) {
    toast("操作失败:" + e.message, "err");
  } finally {
    patchPlugins({ busy: null });
    await loadPluginCentre();
  }
}

export async function plLogs(id) {
  try {
    const r = await api(ROUTES.pluginLogs(id, 80));
    setState({ pluginLogs: { id, lines: r.lines || [] } });
  } catch (e) {
    toast("读取日志失败:" + e.message, "err");
  }
}

export async function plInstall(id, kind) {
  patchPlugins({ busy: id });
  try {
    const r = await api(ROUTES.pluginInstall, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ id, kind }),
    });
    toast(r.message || "已安装", "ok");
    await loadPluginCentre();
    await plFetchCatalog();
  } catch (e) {
    toast("安装失败:" + e.message, "err");
  } finally {
    patchPlugins({ busy: null });
  }
}

export async function plUninstall(id, name) {
  if (!confirm("卸载「" + (name || id) + "」?\n\n这会删除插件目录,不可恢复。")) return;
  try {
    await api(ROUTES.plugin(id), { method: "DELETE" });
    if (getState().plugins.sel === id) patchPlugins({ sel: "" });
    await loadPluginCentre("已卸载");
  } catch (e) {
    toast("卸载失败:" + e.message, "err");
  }
}

export async function plMakePlugin(kind) {
  let prompt;
  try {
    const r = await api(ROUTES.pluginPrompt(kind));
    prompt = r.prompt || "";
  } catch (e) {
    toast("取提示词失败:" + e.message, "err");
    return;
  }
  closeSettingsPanel();
  resetToNew();
  setState({ composerSeed: { id: Date.now(), text: prompt } });
  toast("提示词已填好,按发送让 agent 开始写插件", "ok");
}

let pluginPollTimer = null;
export function plStartPoll() {
  plStopPoll();
  pluginPollTimer = setInterval(() => {
    if (!getState().settingsOpen) { plStopPoll(); return; }
    if (!getState().plugins.list.some((p) => p.process)) return;
    loadPluginCentre();
  }, 3000);
}
export function plStopPoll() {
  if (pluginPollTimer) { clearInterval(pluginPollTimer); pluginPollTimer = null; }
}
