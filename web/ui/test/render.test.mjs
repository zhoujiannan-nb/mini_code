import test, { after } from "node:test";
import assert from "node:assert/strict";

import { document, window, flush } from "./helpers/dom.mjs";
import { h, render } from "preact";
import htm from "htm";

import { App } from "../js/components/App.js";
import { summarize } from "../js/components/SummaryPanel.js";
import { setEventSourceFactory, disconnectEvents } from "../js/lib/sse.js";
import { setState, getState, initialState, dispatch } from "../js/lib/store.js";

const html = htm.bind(h);
const settle = async () => { for (let i = 0; i < 8; i++) await flush(); };

after(() => {
  for (const root of roots) { try { render(null, root); } catch (e) {} }
  roots = [];
  disconnectEvents();
  try { window.close(); } catch (e) {}
});

function jsonResponse(data, status = 200, statusText = "OK") {
  return { ok: status < 400, status, statusText, json: async () => data };
}

function makeFetch(routes) {
  const calls = [];
  const fn = async (url, opts = {}) => {
    calls.push({ url: String(url), opts });
    for (const [pattern, handler] of routes) {
      if (pattern.test(String(url))) return handler(String(url), opts);
    }
    return jsonResponse({});
  };
  fn.calls = calls;
  fn.callsTo = (needle) => calls.filter((c) => c.url.includes(needle));
  return fn;
}

class FakeEventSource {
  constructor(url) {
    this.url = url;
    this.listeners = {};
    this.closed = false;
    FakeEventSource.instances.push(this);
  }
  addEventListener(name, fn) { (this.listeners[name] = this.listeners[name] || []).push(fn); }
  close() { this.closed = true; }
  open() { if (this.onopen) this.onopen(); }
  emit(msg) { if (this.onmessage) this.onmessage({ data: JSON.stringify(msg) }); }
  ping() { for (const fn of this.listeners.ping || []) fn(); }
}
FakeEventSource.instances = [];

const WORKDIR = "D:\\work\\s1";

function sessionA(extra) {
  return Object.assign({
    session_id: "s1",
    title: "测试会话 A",
    status: "idle",
    active: false,
    children_active: false,
    mode: "full",
    model: "m1",
    work_dir: WORKDIR,
    worker_id: "w-other",
    updated_at: new Date(Date.now() - 60000).toISOString(),
    message_count: 2,
    jobs_running: 0,
    jobs_total: 0,
  }, extra || {});
}

function sessionB() {
  return sessionA({ session_id: "s2", title: "测试会话 B", updated_at: new Date().toISOString() });
}

const HISTORY = [
  { role: "user", content: "你好" },
  { role: "assistant", content: "你好,我是 Mini Code" },
];

function routesFor({ sessions, messages, events, extra } = {}) {
  const list = sessions || [sessionA(), sessionB()];
  const msgs = messages || HISTORY;
  const routes = [
    [/^\/api\/status$/, () => jsonResponse({
      web_port: 4321,
      models: [{ name: "m1", provider: "vllm", context_window: 100000 }],
      default_model: "m1",
      context_window: 100000,
    })],
    [/^\/api\/sessions\?/, () => jsonResponse(list)],
    [/^\/api\/sessions\/[^/]+\/children$/, () => jsonResponse([])],
    [/^\/api\/sessions\/[^/]+\/compact$/, () => jsonResponse({ mode: "started" }, 202, "Accepted")],
    [/^\/api\/sessions\/[^/]+\/jobs$/, () => jsonResponse({ jobs: [] })],
    [/^\/api\/sessions\/[^/]+\/jobs\/output/, () => jsonResponse({ output: "" })],
    [/^\/api\/sessions\/[^/]+\/events/, () => jsonResponse(events || { active: false, events: [] })],
    [/^\/api\/sessions\/[^/]+$/, (url) => {
      const id = url.split("/").pop();
      const s = list.find((x) => x.session_id === id) || list[0];
      return jsonResponse({
        session: s,
        messages: msgs,
        tokens: 123,
        context_window: 100000,
        last_usage: null,
      });
    }],
    [/^\/api\/workers$/, () => jsonResponse({
      workers: [{ worker_id: "w-other", name: "其他", reserved: true, work_dir: "D:\\work", sessions: list.length }],
      unassigned: 0,
      unassigned_active: 0,
    })],
    [/^\/api\/avatar$/, () => jsonResponse({ avatar: "" })],
    [/^\/api\/agent-avatar$/, () => jsonResponse({ avatar: "" })],
    [/^\/api\/approvals$/, () => jsonResponse([])],
    [/^\/api\/plugins$/, () => jsonResponse({ plugins: [], dir: "", slots: [] })],
    [/^\/api\/config$/, () => jsonResponse({ web_port: 4321, models: [], default_model: "", user_avatar: "", agent_avatar: "" })],
    [/^\/api\/fs\/open$/, () => jsonResponse({ ok: true })],
    [/^\/api\/fs\/search/, () => jsonResponse({ dirs: [] })],
    [/^\/api\/messages$/, () => jsonResponse({ task_id: "t1", session_id: "s1" }, 202, "Accepted")],
  ];
  return (extra || []).concat(routes);
}

let roots = [];
function mountApp() {
  const root = document.createElement("div");
  root.id = "app";
  document.body.appendChild(root);
  roots.push(root);
  render(h(App, {}), root);
  return root;
}

async function resetAll(options) {
  for (const root of roots) { try { render(null, root); } catch (e) {} root.remove(); }
  roots = [];
  disconnectEvents();
  FakeEventSource.instances = [];
  document.body.innerHTML = "";
  try { localStorage.clear(); } catch (e) {}
  setState(Object.assign({}, initialState, {
    rows: [], run: { steps: [] }, approvals: {}, sessions: [], workers: [],
    children: [], jobs: [], toast: null, live: null, pending: null,
    userAvatar: "", agentAvatar: "", current: null, running: false, sending: false,
  }));
  const mock = makeFetch(routesFor(options));
  globalThis.fetch = mock;
  setEventSourceFactory((url) => new FakeEventSource(url));
  return mock;
}

test("render: 会话列表、点击会话渲染消息、发送写入 DOM、流式只动最后一条", async () => {
  const fetchMock = await resetAll();
  mountApp();
  await settle();

  const items = Array.from(document.querySelectorAll("#sess-list .sess-item"));
  assert.equal(items.length, 2, "两个会话都渲染出来");
  assert.match(document.querySelector("#sess-list").textContent, /测试会话 A/);

  items[1].click();
  await settle();
  assert.equal(getState().current, "s2", "点击会话切换 current");
  assert.match(document.querySelector("#chat-title").textContent, /测试会话 B/);
  assert.ok(document.querySelectorAll("#messages .msg").length >= 2, "历史消息渲染出来了");
  assert.match(document.querySelector("#messages").textContent, /你好,我是 Mini Code/);

  const ta = document.querySelector("#input");
  ta.value = "请继续";
  ta.dispatchEvent(new window.Event("input", { bubbles: true }));
  await settle();
  document.querySelector("#btn-send").click();
  await settle();

  const posts = fetchMock.callsTo("/api/messages");
  assert.equal(posts.length, 1, "发了一次消息");
  assert.deepEqual(JSON.parse(posts[0].opts.body), { content: "请继续", session_id: "s2" });
  assert.match(document.querySelector("#messages").textContent, /请继续/);

  const firstMsg = document.querySelector("#messages .msg");
  const mdBefore = document.querySelectorAll("#messages .m-text.md").length;
  const es = FakeEventSource.instances[0];
  assert.ok(es, "App 启动时连了 SSE");
  es.emit({ kind: "content_delta", session_id: "s2", content: "流" });
  await settle();
  es.emit({ kind: "content_delta", session_id: "s2", content: "流式输出" });
  await settle();

  assert.equal(document.querySelector("#messages .msg"), firstMsg, "历史消息节点没有被重建");
  const mds = Array.from(document.querySelectorAll("#messages .m-text.md"));
  assert.equal(mds.length, mdBefore + 1, "只多出一条正在生成的消息");
  assert.match(mds[mds.length - 1].textContent, /流式输出/);
  assert.equal(document.querySelectorAll("#messages .msg.ai .live-ind").length, 1,
    "只有正在生成的那一条带 live 指示器");
});

test("render: 聊天里的文件路径可点,点击 POST /api/fs/open(带 base)", async () => {
  const fetchMock = await resetAll({
    messages: [
      { role: "user", content: "看看这两个文件" },
      { role: "assistant", content: "改好了:D:\\proj\\src\\a.go 和 src/foo.go:12 都处理了" },
    ],
  });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  const links = Array.from(document.querySelectorAll("#messages .md-file"));
  assert.ok(links.length >= 2, "绝对路径与相对路径都渲染成可点链接, got " + links.length);
  const files = links.map((a) => a.dataset.file);
  assert.ok(files.includes("D:\\proj\\src\\a.go"), "绝对路径的 data-file 保留完整路径");
  assert.ok(files.includes("src/foo.go"), "带行号的路径:data-file 去掉 :12");
  assert.ok(links.some((a) => /foo\.go:12/.test(a.textContent)), "显示文字保留行号");

  const abs = links.find((a) => a.dataset.file === "D:\\proj\\src\\a.go");
  abs.click();
  await settle();
  const opens = fetchMock.callsTo("/api/fs/open");
  assert.equal(opens.length, 1, "点击发了一次打开请求");
  assert.deepEqual(JSON.parse(opens[0].opts.body), { path: "D:\\proj\\src\\a.go", base: WORKDIR });
});

test("render: 六类运行时注入的 user 轮渲染成 notice,不冒充用户", async () => {
  await resetAll({
    messages: [
      { role: "user", content: "真正的人类发言" },
      { role: "user", content: "<agent id=\"a1\" state=\"completed\">子代理完成</agent>" },
      { role: "user", content: "<job id=\"j1\" state=\"completed\">后台命令完成</job>" },
      { role: "user", content: "__MC_PERSIST_FAILED__ 会话落盘失败" },
      { role: "user", content: "旧工作区提示内容\n\n__MC_WORKER_NOTE__w-other:3" },
      { role: "user", content: "压缩指令 __CTX_COMPACT_REQUEST__" },
      { role: "user", content: "<previous-summary>旧摘要</previous-summary>" },
    ],
  });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  const notices = Array.from(document.querySelectorAll("#messages .msg.notice"));
  assert.equal(notices.length, 6, "六类 marker 各一条 notice");
  assert.equal(document.querySelectorAll("#messages .msg.user").length, 1, "只有真正的人类发言算用户消息");

  const text = notices.map((n) => n.textContent).join("\n");
  for (const label of ["子代理回执", "后台命令回执", "持久化告警", "历史工作区提示", "压缩指令", "压缩摘要"]) {
    assert.ok(text.includes(label), "notice 分类标签缺失: " + label);
  }
  assert.equal(notices[0].querySelectorAll("details").length, 1);
  assert.ok(notices[0].querySelector("pre.notice-full").textContent.includes("子代理完成"));
  for (const n of notices) {
    assert.equal(n.querySelector("[data-uav]"), null, "notice 不能带用户头像");
    assert.equal(n.textContent.includes("你"), false, "notice 不能冒充用户");
  }
});

test("render: 后端已标 notice 的轮优先级高于 marker 探测", async () => {
  await resetAll({
    messages: [{ role: "user", content: "任意文本", notice: "job" }],
  });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();
  const n = document.querySelector("#messages .msg.notice");
  assert.ok(n, "带 notice 字段的轮画成 notice");
  assert.match(n.textContent, /后台命令回执/);
  assert.equal(document.querySelectorAll("#messages .msg.user").length, 0);
});

test("render: resync 回填 + 重放 tool_end,步骤只出现一次", async () => {
  const events = {
    active: true,
    events: [
      { type: "tool/call", created_at: "2026-11-13T10:00:00.123456789Z", payload: { name: "exec", args: '{"command":"sleep 5"}' } },
      { type: "tool/result", call_id: "c1", created_at: "2026-11-13T10:00:05Z", payload: { name: "exec", result: "done" } },
    ],
  };
  await resetAll({
    messages: [
      { role: "user", content: "跑一下" },
      { role: "assistant", content: "", tool_calls: [{ function: { name: "exec", arguments: '{"command":"sleep 5"}' } }] },
    ],
    events,
    sessions: [sessionA({ active: true })],
  });
  mountApp();
  await settle();

  document.querySelector("#sess-list .sess-item").click();
  await settle();

  const steps = () => document.querySelectorAll("#messages .ms-step");
  assert.equal(steps().length, 1, "整个过程只有一步");
  assert.match(document.querySelector("#messages .m-steps summary").textContent, /1 步/);
  assert.match(document.querySelector("#messages .ms-step").textContent, /done/);

  const es = FakeEventSource.instances[0];
  es.emit({ kind: "tool_end", session_id: "s1", tool_name: "exec", tool_result: "重复" });
  await settle();
  es.emit({ kind: "tool_end", session_id: "s1", tool_name: "exec", tool_result: "又重复" });
  await settle();

  assert.equal(steps().length, 1, "重放之后步骤数仍然是 1");
  assert.match(document.querySelector("#messages .m-steps summary").textContent, /1 步/);
});

test("render: background sub-agent shows stop but does not lock the composer", async () => {
  await resetAll({
    sessions: [sessionA({ active: false, children_active: true })],
    extra: [[/^\/api\/sessions\/[^/]+\/children$/, () => jsonResponse([
      { session_id: "c1", name: "agent-1", role: "work", status: "running", active: true },
    ])]],
  });
  mountApp();
  await settle();

  document.querySelector("#sess-list .sess-item").click();
  await settle();

  assert.equal(getState().running, false, "the session's own task is not running");
  assert.equal(getState().childrenActive, true, "the sub-agent flag reached the store");

  const send = document.querySelector("#btn-send");
  const stop = document.querySelector("#btn-stop");
  assert.ok(send, "send button missing");
  assert.notEqual(send.style.display, "none", "background sub-agents must not hide the send button");
  assert.equal(stop.style.display, "inline-block", "the stop button must show while a sub-agent runs");

  const ta = document.querySelector("#input");
  ta.value = "still works";
  ta.dispatchEvent(new window.Event("input", { bubbles: true }));
  await settle();
  const fetchMock = globalThis.fetch;
  document.querySelector("#btn-send").click();
  await settle();
  assert.equal(fetchMock.callsTo("/api/messages").length, 1, "send must work while only a sub-agent runs");
});

test("render: reasoning 历史与 live 都折叠,流式文本在折叠栏里流动", async () => {
  await resetAll({
    messages: [
      { role: "user", content: "为什么" },
      { role: "assistant", content: "因为如此", reasoning_content: "先想想背景\n\n再给结论" },
    ],
  });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  const boxes = Array.from(document.querySelectorAll("#messages .think-box"));
  assert.equal(boxes.length, 1, "带 reasoning_content 的历史消息要画出思考框");
  const box = boxes[0];
  assert.equal(box.tagName, "DIV", "思考框是普通盒子,不是 details");
  assert.equal(box.querySelectorAll("details").length, 0, "不能再套一层折叠(折叠 = 没展示)");
  assert.equal(box.querySelector("summary"), null);
  assert.ok(box.classList.contains("collapsed"), "历史思考框默认折叠");
  assert.match(box.textContent, /思考过程/);
  assert.match(box.textContent, /先想想背景/, "折叠只藏框体,正文仍在 DOM");
  assert.ok(box.querySelector(".think-box-body"), "正文装在可滚动的框体里");
  assert.match(document.querySelector("#messages .msg.ai .m-text.md").textContent, /因为如此/);

  const es = FakeEventSource.instances[0];
  es.emit({ kind: "reasoning_delta", session_id: "s1", reasoning: "让我先" });
  await settle();
  const liveSel = "#messages .msg.ai .think-box.live .think-box-body";
  const liveBox = document.querySelector("#messages .msg.ai .think-box.live");
  assert.ok(document.querySelector(liveSel), "流式思考正文仍在 DOM 里");
  assert.equal(liveBox.classList.contains("collapsed"), true, "live 思考框也默认折叠");
  const flow = liveBox.querySelector(".tb-flow");
  assert.ok(flow, "折叠栏里有流动文本");
  assert.equal(flow.querySelectorAll(".flow-seg").length, 2, "双段文本用于循环滚动");
  assert.match(flow.textContent, /让我先/);
  assert.match(document.querySelector(liveSel).textContent, /让我先/);
  es.emit({ kind: "reasoning_delta", session_id: "s1", reasoning: "让我先算一下" });
  await settle();
  assert.equal(document.querySelectorAll("#messages .think-box.live").length, 1, "只有一条在想的框");
  assert.match(document.querySelector(liveSel).textContent, /让我先算一下/);
  assert.match(liveBox.querySelector(".tb-flow").textContent, /让我先算一下/);

  es.emit({ kind: "content_delta", session_id: "s1", content: "结论是" });
  await settle();
  assert.match(document.querySelector(liveSel).textContent, /让我先算一下/);
  const liveCard = document.querySelector("#messages .think-box.live").closest(".m-card");
  assert.match(liveCard.querySelector(".m-text.md").textContent, /结论是/);
});

test("render: todo_write 画成三态清单卡,带完成数统计,历史与实时都生效", async () => {
  const todos = [
    { content: "读 dsh_tools.json", status: "completed" },
    { content: "改 lib/tools.js 的参数表", status: "completed" },
    { content: "给 todo_write 补渲染测试", status: "completed" },
    { content: "跑 npm test 到全绿", status: "in_progress" },
    { content: "整理改动清单", status: "pending" },
  ];
  const args = JSON.stringify({ todos });
  await resetAll({
    messages: [
      { role: "user", content: "按计划改" },
      { role: "assistant", content: "", tool_calls: [{ function: { name: "todo_write", arguments: args } }] },
      { role: "tool", name: "todo_write", content: "已记录 5 项" },
      { role: "assistant", content: "计划已记录" },
    ],
  });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  const card = document.querySelector("#messages .todo-card");
  assert.ok(card, "todo_write 那一步要画成清单卡(不是 ms-args 里的 JSON)");
  assert.match(card.querySelector(".td-n").textContent, /3\/5/, "完成数统计");
  const items = Array.from(card.querySelectorAll(".todo-item"));
  assert.equal(items.length, 5, "五条待办");
  assert.deepEqual(items.map((li) => li.className.replace("todo-item ", "")),
    ["completed", "completed", "completed", "in_progress", "pending"]);
  assert.equal(items[0].querySelector(".td-ico").textContent, "✓", "完成打勾");
  assert.equal(items[3].querySelector(".td-ico").textContent, "●", "进行实心");
  assert.equal(items[4].querySelector(".td-ico").textContent, "○", "待办空心");
  assert.match(items[3].querySelector(".td-text").textContent, /跑 npm test 到全绿/);
  assert.match(card.textContent, /待办清单/);

  const step = card.closest("details.ms-step");
  assert.ok(step, "清单长在待办那一步的展开区里");
  assert.equal(step.open, true, "清单卡默认展开(它是这一步在说什么,不是参数细节)");
  assert.match(step.querySelector("summary .ms-todo").textContent, /3\/5/, "标题行也报进度");
  assert.equal(step.querySelector(".ms-args"), null, "清单卡顶掉了原始 JSON 参数");

  const es = FakeEventSource.instances[0];
  es.emit({
    kind: "tool_start", session_id: "s1", tool_name: "todo_write",
    tool_args: JSON.stringify({ todos: [{ content: "读 dsh_tools.json", status: "completed" }, { content: "改 Steps.js", status: "in_progress" }] }),
  });
  await settle();
  const live = document.querySelector("#messages .ms-live .todo-card");
  assert.ok(live, "正在执行的那一步也画成清单");
  assert.match(live.querySelector(".td-n").textContent, /1\/2/);
  assert.match(live.querySelector(".td-now").textContent, /进行中 1/);
});

test("render: pwsh 步骤显示 description,计时上限按 timeoutMs 毫秒读(缺省 120s、封顶 600s)", async () => {
  await resetAll();
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();
  const es = FakeEventSource.instances[0];

  es.emit({
    kind: "tool_start", session_id: "s1", tool_name: "pwsh",
    tool_args: '{"description":"跑前端测试","command":"npm test","timeoutMs":300000}',
  });
  await settle();
  const step = () => Array.from(document.querySelectorAll("#messages .ms-live .ms-step"));
  assert.equal(step().length, 1);
  assert.match(step()[0].querySelector(".t-name").textContent, /pwsh/);
  assert.equal(step()[0].querySelector(".ms-arg1").textContent, "跑前端测试",
    "标题行是 description,不是整段命令行");
  assert.match(step()[0].querySelector(".ms-run").textContent, /执行 \d+s \/ 最长 5m/, "300000ms = 300s");
  assert.match(step()[0].querySelector(".ms-out").textContent, /command: npm test/, "命令全文在展开区");

  es.emit({
    kind: "tool_start", session_id: "s1", tool_name: "pwsh",
    tool_args: '{"description":"列出目录","command":"dir /b"}',
  });
  es.emit({
    kind: "tool_start", session_id: "s1", tool_name: "pwsh",
    tool_args: '{"description":"跑一次完整构建","command":"npm run build","timeoutMs":900000}',
  });
  await settle();
  const runs = step().map((s) => s.querySelector(".ms-run").textContent);
  assert.equal(runs.length, 3);
  assert.match(runs[1], /最长 2m/, "默认 120000ms");
  assert.match(runs[2], /最长 10m/, "封顶 600000ms");
});

test("render: create_goal / update_goal 步骤各给一行状态文案", async () => {
  await resetAll({
    messages: [
      { role: "user", content: "长期目标" },
      { role: "assistant", content: "", tool_calls: [
        { function: { name: "create_goal", arguments: '{"objective":"把前端适配到 dsh 工具面"}' } },
        { function: { name: "update_goal", arguments: '{"goal_id":"g1","revision":2,"action":"complete"}' } },
      ] },
      { role: "tool", name: "create_goal", content: "goal g1 已创建" },
      { role: "tool", name: "update_goal", content: "goal g1 已完成" },
      { role: "assistant", content: "收工" },
    ],
  });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  const lines = Array.from(document.querySelectorAll("#messages .goal-line"));
  assert.equal(lines.length, 2, "两个 goal 步骤各一行");
  assert.match(lines[0].textContent, /新建目标[：:]\s*把前端适配到 dsh 工具面/);
  assert.match(lines[1].textContent, /标记完成/);
  assert.equal(document.querySelectorAll("#messages .goal-panel").length, 0, "就一行字,别做面板");
});

const CTX_SNAPSHOT = {
  window: 100000, tokens: 12345, pct: 12,
  sections: [
    { key: "system", label: "系统提示词", tokens: 5000 },
    { key: "tools", label: "工具定义", tokens: 3000 },
    { key: "user", label: "用户消息", tokens: 1000 },
    { key: "assistant", label: "助手回复", tokens: 2000 },
    { key: "tool", label: "工具结果", tokens: 1345 },
  ],
  totals: { requests: 6, input: 1500, output: 70, cached: 800, uncached: 700, reported: true },
  stats: { model_ms: 3262000, tool_ms: 4132000, ttft_avg_ms: 1800 },
  steps: 6,
  rounds: [
    { round: 1, steps: 3, first_turn: 1, last_turn: 1, peak_tokens: 8000, reclaimed: 1200, compacted: true, at: "2026-01-01T10:00:00Z" },
    { round: 2, steps: 2, first_turn: 2, last_turn: 2, peak_tokens: 9000, reclaimed: 0, compacted: true, at: "2026-01-01T10:30:00Z" },
    { round: 3, steps: 1, first_turn: 3, last_turn: 3, peak_tokens: 11000, reclaimed: 0, compacted: false, at: "" },
  ],
  events: [{ kind: "compact", round: 1, turn: 1, tokens: 1200, detail: "auto压缩:2.0K → 0.8K tokens", at: "2026-01-01T10:00:00Z" }],
};
const CTX_DETAIL = {
  system: {
    part: "system", text: "你是编程智能体 SYSTEM 全文", note: "",
    parts: [
      { label: "人设", injected: false, tokens: 2000, text: "你是编程智能体 SYSTEM 全文" },
      { label: "插件记忆", injected: true, tokens: 300, text: "记忆内容 INJECTED" },
    ],
  },
  tools: { part: "tools", tools: [{ name: "pwsh", description: "执行命令", tokens: 900 }], total: 900 },
  message: { part: "message", index: 15, role: "user", tokens: 100, text: "完整的用户消息全文" },
};
function detailPage(role, before) {
  const all = [];
  for (let i = 0; i < 16; i++) {
    all.push({ index: i, role: ["user", "assistant", "tool"][i % 3], tokens: 100 + i,
      chars: 200, preview: "消息 " + i, est: i >= 14 });
  }
  const end = before == null ? 16 : before;
  const start = Math.max(0, end - 4);
  const page = all.slice(start, end);
  const msgs = role ? page.filter((m) => m.role === role) : page;
  return { part: "messages", total: 16, returned: page.length, has_more: start > 0, role: role || "", messages: msgs };
}

async function mountWithCtx(extraCtx) {
  const ctxRoute = [/\/context$/, () => jsonResponse(extraCtx || CTX_SNAPSHOT)];
  const detailRoute = [/\/context\/detail/, (url) => {
    const u = new URL(String(url), "http://test");
    const part = u.searchParams.get("part");
    if (part === "messages") {
      if (u.searchParams.has("i")) return jsonResponse(CTX_DETAIL.message);
      const before = u.searchParams.get("before");
      return jsonResponse(detailPage(u.searchParams.get("role"), before == null ? null : Number(before)));
    }
    return jsonResponse(CTX_DETAIL[part] || { part: "?" });
  }];
  const fetchMock = await resetAll({ extra: [ctxRoute, detailRoute] });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();
  return fetchMock;
}

test("render: 输入区 v3.4 = 占用行居中:胶囊+ ⓘ 会话统计浮层都在输入卡下方", async () => {
  await mountWithCtx();
  const meter = document.querySelector("#token-usage");
  assert.ok(meter, "占用仪表还在(id 不变)");
  assert.match(meter.textContent, /\d+%/, "占用百分比仍在");
  assert.ok(!/预估约/.test(meter.textContent), "v3.4:「预估约」字样已删");
  assert.ok(meter.querySelector("#ctx-total"), "v3.4:会话统计胶囊挪到输入卡下方一行");
  assert.ok(meter.querySelector("#btn-compact"), "手动压缩按钮常驻占用行");
  assert.equal(document.querySelector("#foot-hint"), null, "tips 行已移除");
  assert.equal(document.querySelector(".meter-pop, .meter-chip"), null, "v2 弹层/芯片整体退役");

  const pill = document.querySelector("#ctx-total");
  assert.match(pill.textContent, /tok/, "token 胶囊只剩体量 N tok");
  assert.ok(!/\//.test(pill.textContent), "v3.9:胶囊不挂「/ 窗口上限」,只报本会话消耗的上下文总量");
  assert.ok(!/预估约/.test(pill.textContent), "占用% 不挤在胶囊里,归同行左邻");

  const stats = document.querySelector("#sess-stats");
  stats.click();
  await settle();
  const pop = document.querySelector("#sess-pop");
  assert.ok(pop, "点 ⓘ 弹会话统计");
  assert.match(pop.textContent, /执行轮数\s*3/);
  assert.match(pop.textContent, /执行步数\s*6/);
  assert.match(pop.textContent, /模型用时\s*54分22秒/);
  assert.match(pop.textContent, /工具调用用时\s*68分52秒/);
  assert.match(pop.textContent, /首 token 平均\(TTFT\)\s*1\.8秒/);
  stats.click();
  await settle();
  assert.equal(document.querySelector("#sess-pop"), null, "再点收起");
});

test("render: token 胶囊直接打开管理抽屉;摘要入口在抽屉头,与上下文互斥", async () => {
  const fetchMock = await mountWithCtx();
  document.querySelector("#btn-rail").click();
  await settle();
  assert.ok(document.querySelector("#ctx-panel.open"), "上下文先开着");
  document.querySelector("#rail-sum").click();
  await settle();
  assert.ok(document.querySelector("#summary-panel.open"), "摘要从抽屉头打开");
  assert.ok(!document.querySelector("#ctx-panel.open"), "开摘要必关上下文");

  document.querySelector("#ctx-total").click();
  await settle();
  assert.ok(document.querySelector("#ctx-panel.open"), "token 胶囊一点就开上下文抽屉");
  assert.ok(!document.querySelector("#summary-panel.open"), "开上下文必关摘要");
  assert.ok(fetchMock.callsTo("/context").length >= 1, "拉了快照");
});

test("render: 「上下文」抽屉含组成/累计/轮次审计/事件,轮次可过滤事件", async () => {
  const fetchMock = await mountWithCtx();
  const panel = document.querySelector("#ctx-panel");
  assert.ok(panel, "抽屉常驻 DOM(滑动开合)");
  assert.ok(!panel.classList.contains("open"), "默认收起");

  document.querySelector("#btn-rail").click();
  await settle();
  assert.ok(document.querySelector("#ctx-panel.open"), "点击滑入");
  const body = document.querySelector("#ctx-panel .ctx-body").textContent;
  assert.match(body, /系统提示词/);
  assert.match(body, /工具定义/);
  assert.match(body, /总上下文/, "累计小节");
  assert.match(body, /命中率/);
  assert.match(body, /3 轮 · 6 步/, "轮次审计汇总");
  assert.match(body, /第3轮[\s\S]*进行中/, "未压缩的轮标进行中");
  assert.match(body, /第2轮[\s\S]*已压缩(?! −)/, "回收为 0 的压缩轮写「已压缩」不写 −0K");
  assert.match(body, /第1轮[\s\S]*压缩 −1\.2K/, "轮里能看回收量");
  assert.ok(document.querySelectorAll("#ctx-panel .ctx-stack .cs-seg").length >= 5, "五段堆叠条");

  document.querySelector("#ctx-panel .ctx-rounds li.cr-row").click();
  await settle();
  assert.match(document.querySelector("#ctx-panel .ctx-body").textContent, /这一轮没有/, "过滤生效");
  document.querySelector("#ctx-panel .rs-filter").click();
  await settle();
  assert.match(document.querySelector("#ctx-panel .ctx-body").textContent, /auto压缩/, "过滤可清除");

  document.querySelector("#ctx-close").click();
  await settle();
  assert.ok(!document.querySelector("#ctx-panel.open"), "再点收起");
});

test("render: 组成段详情 —— 系统提示词分段(基础/注入) / 工具定义 / 消息分页与全文", async () => {
  const fetchMock = await mountWithCtx();
  document.querySelector("#btn-rail").click();
  await settle();

  const rows = document.querySelectorAll("#ctx-panel .ctx-legend li.cl-row");
  assert.equal(rows.length, 5, "五段图例都可点");

  rows[0].click(); 
  await settle();
  let det = document.querySelector("#ctx-detail").textContent;
  assert.match(det, /人设/, "基础段");
  assert.match(det, /插件记忆/, "注入段");
  assert.match(det, /系统/, "「系统」标");
  assert.match(det, /注入/, "「注入」标");
  assert.ok(fetchMock.callsTo("/context/detail").length >= 1);
  const part = document.querySelector("#ctx-detail .cd-part summary");
  part.click(); 
  await settle();
  assert.match(document.querySelector("#ctx-detail").textContent, /SYSTEM 全文/);

  rows[1].click(); 
  await settle();
  assert.match(document.querySelector("#ctx-detail").textContent, /pwsh/);
  assert.match(document.querySelector("#ctx-detail").textContent, /执行命令/);
  assert.doesNotMatch(document.querySelector("#ctx-detail").textContent, /插件记忆/, "同一时间只展开一段");

  rows[2].click();
  await settle();
  let msgs = document.querySelectorAll("#ctx-detail .cd-msg");
  assert.equal(msgs.length, 2, "首屏一页(user 角色过滤后 2 条)");
  assert.match(document.querySelector("#ctx-detail").textContent, /消息 15/);
  assert.match(document.querySelector("#ctx-detail .cm-n").textContent, /≈/, "估算条带 ≈");
  const more = document.querySelector("#cd-more");
  assert.ok(more, "还有更早的分页入口");
  more.click();
  await settle();
  msgs = document.querySelectorAll("#ctx-detail .cd-msg");
  assert.equal(msgs.length, 3, "加载更早后 3 条");
  assert.match(document.querySelector("#ctx-detail").textContent, /消息 9/);

  document.querySelector("#ctx-detail .cd-msg").click();
  await settle();
  assert.match(document.querySelector("#ctx-detail").textContent, /完整的用户消息全文/, "点预览出全文");

  rows[2].click(); 
  await settle();
  assert.equal(document.querySelector("#ctx-detail"), null, "详情可收起");
});

test("render: totals 为 null 时抽屉显示空态而不是 0", async () => {
  await mountWithCtx(Object.assign({}, CTX_SNAPSHOT, { totals: null, events: [], rounds: [], steps: 0 }));
  document.querySelector("#btn-rail").click();
  await settle();
  const body = document.querySelector("#ctx-panel .ctx-body").textContent;
  assert.match(body, /还没有/, "无用量数据走空态文案");
  assert.doesNotMatch(body, /命中率/);
  assert.match(body, /仍在第 1 轮/, "没有轮次就说还在第 1 轮");
});

test("render: 「摘要」抽屉(入口=上下文抽屉头)= 执行结果/相关文件/性能指标", async () => {
  await mountWithCtx();
  document.querySelector("#btn-rail").click();
  await settle();
  assert.ok(document.querySelector("#rail-sum"), "抽屉头有摘要入口(v3)");
  document.querySelector("#rail-sum").click();
  await settle();
  const panel = document.querySelector("#summary-panel");
  assert.ok(panel && panel.classList.contains("open"), "摘要抽屉滑入");
  const body = panel.textContent;
  assert.match(body, /执行结果/, "待办清单小节(agent 的目标在这)");
  assert.match(body, /性能指标/);
  assert.match(body, /缓存命中/);
  document.querySelector("#sum-close").click();
  await settle();
  assert.ok(!document.querySelector("#summary-panel.open"), "× 收起摘要");
});

test("render: 聊天头右上角恰好三颗按钮(环境/摘要/上下文),子代理+后台+团队已合并", async () => {
  await mountWithCtx();
  const ids = ["btn-env", "btn-summary", "btn-rail"];
  for (const id of ids) {
    const b = document.querySelector("#" + id);
    assert.ok(b, id + " 常驻可点");
    assert.ok(b.classList.contains("show"), id + " 默认可见");
  }
  for (const old of ["btn-tasks", "btn-jobs", "btn-team", "btn-sort"]) {
    assert.equal(document.querySelector("#" + old), null, old + " 已合并/移除");
  }
  const headText = document.querySelector(".chat-head").textContent;
  assert.doesNotMatch(headText, /个子智能体|个后台任务/, "长文案已精简");
});

test("render: 「环境」入口展开后是 子智能体/共享任务/后台任务 三行,点行折叠展开", async () => {
  await mountWithCtx();
  assert.equal(document.querySelector("#env-panel.open"), null, "默认收起");
  document.querySelector("#btn-env").click();
  await settle();
  const panel = document.querySelector("#env-panel.open");
  assert.ok(panel, "点环境展开合并面板");
  const heads = Array.from(panel.querySelectorAll(".env-sec-head")).map((el) => el.textContent);
  assert.equal(heads.length, 3, "三行:子智能体/共享任务/后台任务");
  assert.match(heads[0], /子智能体/);
  assert.match(heads[1], /共享任务/);
  assert.match(heads[2], /后台任务/);
  assert.ok(document.querySelector("#env-sec-children"), "子智能体行");
  assert.ok(document.querySelector("#env-sec-team"), "共享任务行");
  assert.ok(document.querySelector("#env-sec-jobs"), "后台任务行");

  document.querySelector("#env-sec-team").click();
  await settle();
  assert.ok(document.querySelector("#team-panel.open"), "点共享任务行展开任务板");
  assert.ok(document.querySelector("#env-panel.open"), "整个环境面板仍开着");

  document.querySelector("#env-sec-jobs").click();
  await settle();
  assert.ok(document.querySelector("#jobs-panel.open"), "点后台任务行展开后台命令");
  assert.equal(document.querySelector("#team-panel.open"), null, "同一时间只展开一个分区");
});

test("render: 聊天头「摘要」按钮开摘要抽屉,与上下文互斥", async () => {
  await mountWithCtx();
  document.querySelector("#btn-rail").click(); 
  await settle();
  assert.ok(document.querySelector("#ctx-panel.open"), "上下文先开着");
  document.querySelector("#btn-summary").click();
  await settle();
  assert.ok(document.querySelector("#summary-panel.open"), "点摘要开摘要抽屉");
  assert.ok(!document.querySelector("#ctx-panel.open"), "开摘要必关上下文");
  assert.ok(document.querySelector("#btn-summary").classList.contains("on"), "摘要按钮亮着");
  document.querySelector("#btn-summary").click();
  await settle();
  assert.ok(!document.querySelector("#summary-panel.open"), "再点收起摘要");
});

test("render: 聊天区用户头像回来了,点头像开「用户头像」弹窗", async () => {
  await mountWithCtx();
  const userMsg = document.querySelector(".msg.user");
  assert.ok(userMsg, "有用户消息");
  const ava = userMsg.querySelector("[data-uav]");
  assert.ok(ava, "用户消息右侧带头像(未设置时是「你」字回退)");
  assert.equal(userMsg.firstElementChild, ava, "头像是行首元素(row-reverse 下贴右)");
  ava.click();
  await settle();
  assert.ok(document.querySelector("#user-avatar-mask.open"), "点击开头像弹窗");
});

const TRAJ_PAGE = {
  steps: 6, rounds: 2, has_more: true,
  rows: [
    { seq: 11, kind: "task", turn: 1, round: 1, title: "任务: 跑一下测试", sub: "", tokens: 0, dur_ms: 0, at: "2026-01-01T10:00:00Z" },
    { seq: 12, kind: "assistant", turn: 1, round: 1, title: "好的,先看 package", sub: "先确认脚本", tokens: 210, dur_ms: 1800, at: "2026-01-01T10:00:05Z" },
    { seq: 13, kind: "tool", turn: 1, round: 1, title: 'pwsh {"command":"npm test"}', sub: "输出: OK 59 tests", tokens: 900, dur_ms: 4132000, at: "2026-01-01T10:01:05Z" },
    { seq: 14, kind: "compact", turn: 1, round: 1, title: "auto压缩 205.2K → 13.4K tokens", sub: "", tokens: 191800, dur_ms: 0, at: "2026-01-01T10:02:00Z" },
    { seq: 15, kind: "assistant", turn: 2, round: 2, title: "测试全绿", sub: "npm test 通过", tokens: 150, dur_ms: 2400, at: "2026-01-01T10:03:00Z" },
    { seq: 16, kind: "tool", turn: 2, round: 2, title: 'read {"file_path":"x.log"}', sub: "log 内容摘要", tokens: 80, dur_ms: 300, at: "2026-01-01T10:03:10Z" },
  ],
};
const TRAJ_OLD = {
  steps: 2, rounds: 1, has_more: false,
  rows: [{ seq: 5, kind: "task", turn: 1, round: 1, title: "更早的任务", sub: "", tokens: 0, dur_ms: 0, at: "2026-01-01T09:00:00Z" }],
};

test("render: 抽屉头「轨迹」打开轨迹抽屉:时间线+事件流+互斥", async () => {
  const trajRoute = [/\/trajectory/, (url) => {
    const u = new URL(String(url), "http://test");
    return jsonResponse(u.searchParams.has("before") ? TRAJ_OLD : TRAJ_PAGE);
  }];
  await resetAll({ extra: [[/\/context$/, () => jsonResponse(CTX_SNAPSHOT)], trajRoute] });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  assert.ok(document.querySelector("header #btn-traj"), "v3.1:轨迹按钮回归顶栏");
  document.querySelector("#btn-rail").click(); 
  await settle();
  const btn = document.querySelector("#rail-traj");
  assert.ok(btn, "上下文抽屉头也保留轨迹入口");

  btn.click();
  await settle();
  const panel = document.querySelector("#traj-panel");
  assert.ok(panel && panel.classList.contains("open"), "点抽屉头按钮滑出轨迹抽屉");
  assert.match(panel.textContent, /6 步 · 2 轮/, "头部汇总");
  const blks = panel.querySelectorAll(".tr-tl .tr-blk");
  assert.ok(blks.length >= 5, "时间线小块");
  const rowEls = panel.querySelectorAll(".tr-rows .tr-row");
  assert.equal(rowEls.length, 6, "六行轨迹");
  assert.match(rowEls[0].textContent, /工具/, "最新在前(read)");
  assert.match(panel.textContent, /auto压缩 205\.2K → 13\.4K/, "压缩行原文");

  const toolRow = [...rowEls].find((r) => r.className.includes("k-tool"));
  toolRow.querySelector(".tr-main").click();
  await settle();
  assert.match(toolRow.textContent, /log 内容摘要/, "点行展开 sub 详情");

  const chips = panel.querySelectorAll(".tr-chip");
  chips[3].click(); 
  await settle();
  assert.equal(panel.querySelectorAll(".tr-rows .tr-row").length, 2, "只看工具两行");
  chips[0].click(); 
  await settle();
  const search = panel.querySelector(".tr-search");
  search.value = "pwsh";
  search.dispatchEvent(new window.Event("input", { bubbles: true }));
  await settle();
  assert.equal(panel.querySelectorAll(".tr-rows .tr-row").length, 1, "搜索 pwsh 只剩一行");

  document.querySelector("#btn-rail").click();
  await settle();
  assert.ok(!document.querySelector("#traj-panel.open"), "开上下文必关轨迹");

  search.value = "";
  search.dispatchEvent(new window.Event("input", { bubbles: true }));
  await settle();
  document.querySelector("#rail-traj").click();
  await settle();
  const more = document.querySelector("#traj-more");
  assert.ok(more, "has_more → 加载更早入口");
  more.click();
  await settle();
  assert.equal(document.querySelectorAll("#traj-panel .tr-rows .tr-row").length, 7, "并入更早一行");
  assert.equal(document.querySelector("#traj-more"), null, "更早到底后入口消失");
});

test("render: 上滑后点会话(含重点击当前会话)跳回最新内容", async () => {
  await resetAll();
  mountApp();
  await settle();

  const box = document.querySelector("#messages");
  Object.defineProperty(box, "scrollHeight", { value: 5000, configurable: true });
  Object.defineProperty(box, "clientHeight", { value: 600, configurable: true });

  document.querySelectorAll("#sess-list .sess-item")[0].click();
  await settle();
  assert.equal(box.scrollTop, 5000, "刚打开会话就在最新一条");

  box.scrollTop = 500;
  box.dispatchEvent(new window.Event("scroll"));
  await settle();
  assert.equal(box.scrollTop, 500, "上滑后没有被迫跳走");

  document.querySelectorAll("#sess-list .sess-item")[1].click();
  await settle();
  assert.equal(box.scrollTop, 5000, "切换会话后跳到最新");

  box.scrollTop = 500;
  box.dispatchEvent(new window.Event("scroll"));
  await settle();
  document.querySelectorAll("#sess-list .sess-item")[1].click();
  await settle();
  assert.equal(box.scrollTop, 5000, "重点击当前会话同样跳到最新");
});

test("render: 运行中打字把停止换成插话,点击注入运行中的任务", async () => {
  const fetchMock = await resetAll({
    extra: [[/^\/api\/messages$/, () => jsonResponse({ mode: "steer", session_id: "s1" }, 202, "Accepted")]],
  });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  setState({ running: true });
  await settle();
  assert.match(document.querySelector("#btn-send").style.display, /none/, "运行中空输入没有发送键");
  assert.equal(document.querySelector("#btn-stop").style.display, "inline-block", "运行中显示停止");

  const ta = document.querySelector("#input");
  ta.value = "等等,先别删那个文件";
  ta.dispatchEvent(new window.Event("input", { bubbles: true }));
  await settle();
  assert.doesNotMatch(document.querySelector("#btn-send").style.display, /none/, "打字后发送键出现");
  assert.match(document.querySelector("#btn-send").textContent, /插话/, "运行中标签是插话");
  assert.match(document.querySelector("#btn-stop").style.display, /none/, "有草稿时停止让位");

  document.querySelector("#btn-send").click();
  await settle();
  const posts = fetchMock.callsTo("/api/messages");
  assert.equal(posts.length, 1, "发了一次插话");
  assert.deepEqual(JSON.parse(posts[0].opts.body), { content: "等等,先别删那个文件", session_id: "s1" });
  assert.match(document.querySelector("#messages").textContent, /等等,先别删那个文件/, "立刻回显在聊天流");
  assert.match(JSON.stringify(getState().toast), /插话/, "toast 说明注入成功");

  await settle();
  assert.match(document.querySelector("#btn-send").style.display, /none/, "清空后发送键收起");
  assert.equal(document.querySelector("#btn-stop").style.display, "inline-block", "清空后恢复停止");
});

test("render: 新会话欢迎页 = Hero + 示例卡,点示例塞进输入框", async () => {
  await resetAll();
  mountApp();
  await settle();
  const hero = document.querySelector(".placeholder.hero");
  assert.ok(hero, "新会话画欢迎页 Hero");
  assert.match(hero.textContent, /你好，我是 Mini Code/);
  assert.match(hero.textContent, /写一段代码/);
  assert.ok(document.querySelector("#btn-more-ex"), "第四颗是「更多示例」");
  const card = hero.querySelectorAll(".ex-card")[1];
  card.click();
  await settle();
  assert.match(document.querySelector("#input").value, /通读这个项目/, "点示例卡填入提示词");
});

test("render: 顶栏 = 模型芯片(点+名+窗口) / 轨迹开关;无模式、无改进、无思考芯片", async () => {
  await resetAll();
  mountApp();
  await settle();
  const chip = document.querySelector("#status-pill");
  assert.ok(chip.classList.contains("model-chip"), "模型芯片样式");
  assert.match(chip.textContent, /m1/);
  assert.match(chip.textContent, /100K/, "上下文窗口徽标");
  assert.equal(document.querySelector("header #btn-mode"), null, "权限模式按钮已不在顶栏");
  assert.equal(document.querySelector("#btn-improve"), null, "「改进」已按需求下线");
  assert.equal(document.querySelector("#btn-think-chip"), null, "深度思考不再有顶栏入口");

  const traj = document.querySelector("header #btn-traj");
  assert.ok(traj, "轨迹按钮回到顶栏");
  traj.click();
  await settle();
  assert.equal(getState().trajOpen, true, "点顶栏轨迹开抽屉");
  document.querySelector("header #btn-traj").click();
  await settle();
  assert.equal(getState().trajOpen, false, "再点收起");
});

test("render: 深度思考入口 = 输入区思考胶囊(点开强度浮层)", async () => {
  await resetAll();
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();
  await new Promise((r) => setTimeout(r, 30)); 
  const pill = document.querySelector("#think-pill");
  assert.ok(pill, "思考胶囊在输入区");
  pill.click();
  await settle();
  const pop = document.querySelector("#think-pop");
  assert.ok(pop && pop.classList.contains("open"), "点开强度滑条浮层");
  assert.ok(document.querySelector("#tp-effort"), "浮层里有强度滑条");
});

test("render: 输入区「选择模式」下拉切换完整/谨慎,走 POST /mode", async () => {
  await resetAll({ extra: [[/\/mode$/, (u, o) => jsonResponse({ mode: JSON.parse(o.body).mode, auto_compressed: false, summary: null })]] });
  const fetchMock = globalThis.fetch;
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();
  document.querySelector("#btn-mode").click();
  await settle();
  assert.ok(document.querySelector("#mode-menu"), "模式下拉弹出");
  document.querySelectorAll("#mode-menu .mdm-item")[1].click(); 
  await settle();
  const post = fetchMock.calls.find((c) => /\/mode$/.test(c[0] || c.url));
  assert.ok(post, "POST /mode");
  assert.equal(JSON.parse(post.opts.body).mode, "cautious");
  assert.equal(getState().mode, "cautious");
});

test("render: 新会话发第一条消息接管后,store 的字段一个都不许丢", async () => {
  const slowMessages = [[/^\/api\/messages$/, async () => {
    await new Promise((r) => setTimeout(r, 400));
    return jsonResponse({ task_id: "t1", session_id: "s-new" }, 202, "Accepted");
  }]];
  const fetchMock = await resetAll({ sessions: [], extra: slowMessages });
  mountApp();
  await settle();
  assert.equal(getState().current, null, "起始是新会话草稿");

  const ta = document.querySelector("#input");
  ta.value = "新会话的第一句话";
  ta.dispatchEvent(new window.Event("input", { bubbles: true }));
  await settle();
  document.querySelector("#btn-send").click();
  await new Promise((r) => setTimeout(r, 20)); 

  const es = FakeEventSource.instances[0];
  assert.ok(es, "App 启动时连了 SSE");
  es.emit({ kind: "status", status: "session_created", session_id: "s-new", task_id: "t1" });
  await settle();
  await new Promise((r) => setTimeout(r, 500)); 
  await settle();

  const st = getState();
  assert.equal(st.current, "s-new", "迟到的响应按 task_id 接管了新会话");
  for (const k of Object.keys(initialState)) {
    assert.ok(k in st && st[k] !== undefined, "接管后字段还在: " + k);
  }
  assert.ok(Array.isArray(st.sessions), "sessions 还是数组");
  assert.ok(document.querySelector("#model-name"), "输入区还画得出来");
  assert.ok(st.models.length >= 1, "模型列表还在");
  assert.ok(document.querySelector("#think-pill"), "思考胶囊还在");
  assert.ok(fetchMock.callsTo("/api/messages").length >= 1, "发了一次消息");
});

test("render: 输出速度显示在输入卡下方一行(有速度才出现,没有就不占位)", async () => {
  await resetAll();
  mountApp();
  await settle();
  setState({ speed: 42.34, speedAccurate: true });
  await settle();
  assert.match(document.querySelector("#token-usage").textContent, /42\.3 tok\/s/, "速度落在占用一行");
  assert.ok(!/tok\/s/.test(document.querySelector("#token-pill-text").textContent), "胶囊里不再混速度");
  setState({ speed: 0 });
  await settle();
  assert.ok(!/tok\/s/.test(document.querySelector("#token-usage").textContent), "速度归零后撤掉");
});

test("render: 别的会话在流式输出,不许把它的 tok/s 记到当前会话头上", async () => {
  await resetAll();
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click(); 
  await settle();
  setState({ running: true });
  const es = FakeEventSource.instances[0];

  es.emit({ kind: "content_delta", session_id: "s2", content: "x".repeat(90) });
  await new Promise((r) => setTimeout(r, 700));
  es.emit({ kind: "content_delta", session_id: "s2", content: "x".repeat(900) });
  await settle();
  assert.equal(getState().speed, 0, "s2 在生成,s1 的速度一个字都不该动");

  es.emit({ kind: "content_delta", session_id: "s1", content: "y".repeat(60) });
  await new Promise((r) => setTimeout(r, 700));
  es.emit({ kind: "content_delta", session_id: "s1", content: "y".repeat(600) });
  await settle();
  assert.ok(getState().speed > 0, "当前会话自己的增量照常估算");

  const before = getState().speed;
  setState({ speed: 33.3, speedAccurate: true });
  es.emit({ kind: "assistant", session_id: "s2", content: "B 说完了" });
  es.emit({ kind: "usage", session_id: "s2", prompt_tokens: 10, cached_tokens: 5, cache_reported: true, speed: 99 });
  await settle();
  assert.equal(getState().speed, 33.3, "s2 的 usage/收尾不许改 s1 的展示值");
  assert.ok(before > 0);
});

test("render: 并行执行时「正在执行」卡默认收起,collapsed 与 .ms-live 同元素", async () => {
  await resetAll();
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();
  const es = FakeEventSource.instances[0];

  es.emit({ kind: "reasoning_delta", session_id: "s1", reasoning: "先分别看看这两个文件" });
  es.emit({ kind: "tool_start", session_id: "s1", tool_name: "read", tool_args: '{"file_path":"a.go"}' });
  es.emit({ kind: "tool_end", session_id: "s1", tool_name: "read", tool_result: "ok" });
  es.emit({ kind: "tool_start", session_id: "s1", tool_name: "pwsh", tool_args: '{"description":"跑测试","command":"npm test"}' });
  await settle();

  const card = document.querySelector("#messages .m-card.ms-live");
  assert.ok(card, "画出了「正在执行」卡");
  assert.match(card.className, /collapsed/, "默认收起:collapsed 要和 .ms-live 在同一个元素上");
  assert.ok(document.querySelector("#messages .ms-live-hd"), "头部一行还在(正在执行 · N 步 · 最近 xx)");
  assert.ok(card.querySelector(".ms-live-body .ms-step"), "清单仍在 DOM 里,点开就看得见");
  assert.ok(card.querySelector(".ms-flow .flow-seg"), "折叠栏里有调用流式文本");
});

function todoStep(todos) {
  return { key: "k" + Math.random(), kind: "tool", name: "todo_write", phase: "done", args: JSON.stringify({ todos }) };
}

test("render: 执行摘要的待办跟着最新一份改写走,不是刚列出来的那一份", async () => {
  await resetAll();
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  const v1 = [{ content: "改 base.css", status: "pending" }, { content: "跑测试", status: "pending" }];
  const v2 = [{ content: "改 base.css", status: "completed" }, { content: "跑测试", status: "in_progress" }];
  const v3 = [{ content: "改 base.css", status: "completed" }, { content: "跑测试", status: "completed" }];
  const rows = [{
    key: "r1", kind: "assistant", text: "", reasoning: "",
    steps: [
      todoStep(v1), todoStep(v2),
      { key: "k-read", kind: "tool", name: "read", phase: "done", args: JSON.stringify({ file_path: "D:\\work\\s1\\base.css" }) },
    ],
  }];
  const live = [todoStep(v3)];

  const sum = summarize(rows, live);
  assert.equal(sum.todos.label, "2/2", "取的是当前轮最新那份(liveSteps 最后写)");
  assert.equal(sum.todos.items[1].status, "completed", "同一轮里第二次改写也要认");
  assert.equal(sum.todos.items[0].text, "改 base.css");

  setState({ rows, run: { steps: live }, summaryOpen: true });
  await settle();
  const panel = document.querySelector("#summary-panel");
  assert.ok(panel, "摘要抽屉画出来了");
  assert.match(panel.querySelector(".todo-card .td-n").textContent, /2\/2/, "抽屉里的进度跟着最新清单走");
  assert.match(panel.querySelector(".sum-files").textContent, /base\.css/, "相关文件那节不受影响");
});

test("render: @compact 高亮 + 命令提示,回车走手动压缩接口", async () => {
  const fetchMock = await resetAll();
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  const ta = document.querySelector("#input");
  ta.value = "@comp";
  ta.selectionStart = ta.value.length;
  ta.dispatchEvent(new window.Event("input", { bubbles: true }));
  await settle();
  assert.ok(document.querySelector("#cmd-picker"), "@comp 弹出命令提示");
  assert.equal(document.querySelector("#fs-picker"), null, "命令提示优先于文件夹选择器");

  ta.value = "@compact 保留测试结论";
  ta.selectionStart = ta.value.length;
  ta.dispatchEvent(new window.Event("input", { bubbles: true }));
  await settle();
  assert.ok(document.querySelector("#input").classList.contains("cmd-draft"), "@compact 草稿高亮");

  document.querySelector("#btn-send").click();
  await settle();

  const posts = fetchMock.callsTo("/api/messages");
  assert.equal(posts.length, 0, "@compact 不进普通消息通道");
  const compacts = fetchMock.calls.filter((c) => /\/compact$/.test(c.url));
  assert.equal(compacts.length, 1, "调了一次手动压缩接口");
  assert.deepEqual(JSON.parse(compacts[0].opts.body), { instruction: "保留测试结论" });
  assert.equal(document.querySelector("#input").value, "", "输入框已清空");
});

test("render: 输入框下方常驻「压缩」按钮,点击走手动压缩并禁用输入", async () => {
  const fetchMock = await resetAll();
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  const btn = document.querySelector("#btn-compact");
  assert.ok(btn, "压缩按钮常驻在统计行");
  assert.match(btn.textContent, /压缩/);
  btn.click();
  await settle();

  const compacts = fetchMock.calls.filter((c) => /\/compact$/.test(c.url));
  assert.equal(compacts.length, 1, "按钮调了手动压缩接口");
  assert.equal(fetchMock.callsTo("/api/messages").length, 0, "不走普通消息通道");
  assert.ok(document.querySelector("#input").disabled, "压缩中输入框禁用");
  assert.match(document.querySelector("#btn-compact").textContent, /压缩中/, "按钮进入忙碌态");
  assert.equal(document.querySelector("#btn-send").style.display, "none", "发送键收起");
});

test("render: 手动压缩全过程可见 — 指令行/摘要流/占用回落,完成前不误报成功", async () => {
  let tokenNow = 90000;
  const fetchMock = await resetAll({
    extra: [[/^\/api\/sessions\/[^/]+$/, (url) => {
      const id = url.split("/").pop();
      return jsonResponse({
        session: sessionA({ session_id: id }),
        messages: HISTORY.concat([
          { role: "user", content: "压缩指令 __CTX_COMPACT_REQUEST__" },
          { role: "user", content: "<previous-summary>\n旧摘要\n</previous-summary>" },
        ]),
        tokens: tokenNow,
        context_window: 100000,
        last_usage: null,
      });
    }]],
  });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  document.querySelector("#btn-compact").click();
  await settle();
  assert.ok(getState().compacting, "压缩期间保持锁定");
  assert.match(document.querySelector("#messages").textContent, /@compact/, "聊天里出现压缩指令行");
  assert.match(document.querySelector("#messages").textContent, /正在压缩上下文/, "等待摘要的转圈卡可见");
  assert.ok(document.querySelector("#input").disabled, "压缩期间输入禁用");

  const es = FakeEventSource.instances[FakeEventSource.instances.length - 1];
  es.emit({ kind: "status", session_id: "s1", status: "task_started" });
  es.emit({ kind: "content_delta", session_id: "s1", content: "## Goal\n压缩摘要正在生成" });
  await settle();
  assert.match(document.querySelector("#messages").textContent, /生成压缩摘要中/, "摘要以流式过程展示");
  assert.match(document.querySelector("#messages").textContent, /压缩摘要正在生成/, "摘要内容实时可见");
  assert.ok(getState().compacting, "历史里已有旧摘要也不能提前判完成");

  tokenNow = 12000;
  es.emit({ kind: "context_usage", session_id: "s1", tokens: 12000 });
  es.emit({ kind: "status", session_id: "s1", status: "task_done" });
  await settle();
  assert.equal(getState().compacting, false, "task_done 才解锁");
  assert.equal(getState().tokens, 12000, "占用表即时回落到压缩后");
  assert.ok(!document.querySelector("#input").disabled, "完成后输入恢复");
  assert.match(document.querySelector("#messages").textContent, /压缩完成/, "聊天里留下完成标记");
  const gauge = document.querySelector(".ctx-gauge b");
  assert.match(gauge.textContent, /12%/, "占用小环同步刷新");
});

test("render: 刷新进入运行中会话,无流式输出时等待卡可见(prefill 提示)", async () => {
  await resetAll({
    sessions: [sessionA({ active: true, status: "running" })],
    events: { active: true, events: [
      { seq: 1, type: "turn/start", turn: 1, payload: {}, created_at: new Date(Date.now() - 12000).toISOString() },
    ] },
  });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();

  const card = document.querySelector(".msg.pending");
  assert.ok(card, "运行中且无流式输出时等待卡必须可见");
  assert.match(card.textContent, /服务端解析上下文中/, "长等待给出 prefill 提示");
  const sec = parseInt(card.querySelector(".pending-sec").textContent, 10);
  assert.ok(sec >= 10, "秒数从最后活动事件恢复,不是从 0 开始");

  const es = FakeEventSource.instances[FakeEventSource.instances.length - 1];
  es.emit({ kind: "content_delta", session_id: "s1", content: "开始输出" });
  await settle();
  assert.equal(document.querySelector(".msg.pending"), null, "首 token 到达后等待卡撤掉");
});

test("render: 只有思考在流式时,只画思考框,不画「正在执行」和 prefill 等待卡", async () => {
  await resetAll();
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();
  const es = FakeEventSource.instances[FakeEventSource.instances.length - 1];

  es.emit({ kind: "status", session_id: "s1", status: "task_started" });
  es.emit({ kind: "reasoning_delta", session_id: "s1", reasoning: "先想清楚再动手" });
  await settle();
  assert.ok(document.querySelector("#messages .think-box.live"), "流式思考有折叠小框");
  assert.equal(document.querySelector("#messages .think-box.live").classList.contains("collapsed"), true, "流式思考也折叠");
  assert.match(document.querySelector("#messages .think-box.live").textContent, /思考中/);
  assert.match(document.querySelector("#messages .think-box.live .tb-flow").textContent, /先想清楚再动手/);
  assert.equal(document.querySelector("#messages .msg.pending"), null, "思考中不许再报 prefill 等待");
  assert.equal(document.querySelector("#messages .ms-live"), null, "没有工具在跑就不画「正在执行」卡");

  es.emit({ kind: "tool_start", session_id: "s1", tool_name: "pwsh", tool_args: '{"command":"go test ./..."}' });
  await settle();
  const hd = document.querySelector("#messages .ms-live-hd");
  assert.ok(hd, "工具开跑后实时卡出现");
  assert.match(hd.textContent, /正在执行/, "标题如实说正在执行");
  assert.match(hd.textContent, /pwsh/, "最近一步是工具名,不是思考中");
  assert.ok(document.querySelector("#messages .ms-live.collapsed"), "调用卡也默认折叠");
  assert.match(hd.querySelector(".ms-flow").textContent, /go test/);
  assert.equal(document.querySelector("#messages .msg.pending"), null, "工具在跑时不报 prefill");
  assert.equal(document.querySelectorAll("#messages .ms-live-body .think-box").length, 0, "已完成的思考折叠进历史,不占实时区");
  assert.equal(document.querySelectorAll("#messages .think-box.live").length, 0, "同一时刻只有一个状态在直播");
});

test("render: 任务收尾后服务端列表说空闲,等待卡必须撤掉,不许残留转圈", async () => {
  await resetAll({ sessions: [sessionA({ active: false, status: "completed" })] });
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();
  assert.equal(getState().running, false, "打开一个已完成的会话不该转");

  setState({ running: true, sending: true, pending: { startedAt: Date.now() }, live: null });
  await settle();
  assert.ok(document.querySelector(".msg.pending"), "人为造出残留转圈");
  const es = FakeEventSource.instances[FakeEventSource.instances.length - 1];
  es.emit({ kind: "status", session_id: "s1", status: "task_done" });
  await new Promise((r) => setTimeout(r, 120));
  await settle();
  assert.equal(getState().running, false, "task_done 收尾即停");
  assert.equal(getState().sending, false, "收尾清掉 sending,不许被列表刷新复活");
  assert.equal(document.querySelector(".msg.pending"), null, "会话已完成就不许再转");

  globalThis.fetch = makeFetch(routesFor({ sessions: [sessionA({ active: true, status: "running" })] }));
  const { loadSessions } = await import("../js/lib/actions.js");
  await loadSessions();
  await new Promise((r) => setTimeout(r, 120));
  await settle();
  assert.ok(getState().running, "列表说在跑时 running 跟上");
  assert.ok(document.querySelector(".msg.pending"), "在跑且无流式输出时等待卡可见");

  globalThis.fetch = makeFetch(routesFor({ sessions: [sessionA({ active: false, status: "completed" })] }));
  await loadSessions();
  await new Promise((r) => setTimeout(r, 120));
  await settle();
  assert.equal(getState().running, false, "列表刷新对账后 running 归零");
  assert.equal(getState().pending, null, "残留的等待起点被清掉");
  assert.equal(document.querySelector(".msg.pending"), null, "对账后等待卡撤掉");
});

test("render: 思考/执行实时卡盖住上面折叠的执行过程条,完毕自动叠回去重新展示", async () => {
  await resetAll();
  mountApp();
  await settle();
  document.querySelector("#sess-list .sess-item").click();
  await settle();
  const es = FakeEventSource.instances[0];
  const stripCard = () => document.querySelector("#messages .msg.steps:not(.ms-live-wrap)");
  const foldNow = async () => {
    dispatch({ type: "foldHeld", now: Date.now() + 5000 });
    await settle();
  };

  es.emit({ kind: "status", session_id: "s1", status: "task_started" });
  es.emit({ kind: "reasoning_delta", session_id: "s1", reasoning: "先读文件" });
  es.emit({ kind: "tool_start", session_id: "s1", tool_name: "read", tool_args: '{"file_path":"a.go"}' });
  await settle();
  assert.ok(document.querySelector("#messages .ms-live"), "在跑的执行卡可见");
  assert.equal(stripCard(), null, "执行卡出现时,上面那条折叠的执行过程条被它盖住");

  es.emit({ kind: "tool_end", session_id: "s1", tool_name: "read", tool_result: "ok" });
  await foldNow();
  assert.equal(document.querySelector("#messages .ms-live"), null, "执行完毕实时卡撤掉");
  assert.ok(stripCard(), "执行完毕自动叠进折叠条并重新展示");
  assert.match(stripCard().querySelector("summary").textContent, /2 步/);
  assert.match(stripCard().querySelector("summary").textContent, /1 次思考/);

  es.emit({ kind: "reasoning_delta", session_id: "s1", reasoning: "再想想第二步" });
  await settle();
  assert.ok(document.querySelector("#messages .msg.ai .think-box.live"), "思考卡可见");
  assert.equal(stripCard(), null, "思考卡出现时折叠条也被它盖住");

  es.emit({ kind: "tool_start", session_id: "s1", tool_name: "pwsh", tool_args: '{"command":"go test ./..."}' });
  await settle();
  assert.ok(document.querySelector("#messages .ms-live"), "思考完接执行,执行卡接手");
  assert.equal(stripCard(), null, "执行卡继续盖着折叠条");
  assert.equal(document.querySelectorAll("#messages .think-box.live").length, 0, "思考已叠进折叠条,不再直播");

  es.emit({ kind: "tool_end", session_id: "s1", tool_name: "pwsh", tool_result: "ok" });
  await foldNow();
  assert.ok(stripCard(), "执行完毕折叠条重新展示");
  assert.match(stripCard().querySelector("summary").textContent, /4 步/);
  assert.match(stripCard().querySelector("summary").textContent, /2 次思考/);

  es.emit({ kind: "reasoning_delta", session_id: "s1", reasoning: "写结论" });
  es.emit({ kind: "content_delta", session_id: "s1", content: "结论如下" });
  await settle();
  assert.equal(stripCard(), null, "思考/正文流式时实时卡仍盖着折叠条");

  es.emit({ kind: "assistant", session_id: "s1", content: "结论如下", reasoning: "写结论" });
  await settle();
  assert.equal(stripCard(), null, "收尾后独立的折叠条/实时卡都不再单列");
  const last = Array.from(document.querySelectorAll("#messages .msg.ai")).pop();
  const inline = last.querySelector(".m-steps.ms-inline");
  assert.ok(inline, "步骤与思考叠进最终消息卡(内嵌折叠条)");
  assert.match(inline.querySelector("summary").textContent, /4 步/);
  assert.match(inline.querySelector("summary").textContent, /2 次思考/);
  assert.ok(last.querySelector(".think-box"), "最终思考框仍在消息卡里");
  assert.match(last.querySelector(".m-text.md").textContent, /结论如下/);
});
