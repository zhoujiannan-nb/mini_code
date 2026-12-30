import test, { after } from "node:test";
import assert from "node:assert/strict";

import { document, window, flush } from "./helpers/dom.mjs";
import { h, render } from "preact";

import { ChatHead } from "../js/components/Topbar.js";
import { Composer } from "../js/components/Composer.js";
import { selectSession, loadTeam, setTeamEnabled, send, adoptNewSession } from "../js/lib/actions.js";
import { getState, setState, initialState, dispatch } from "../js/lib/store.js";
import { onEvent } from "../js/lib/sse.js";

const settle = async () => { for (let i = 0; i < 8; i++) await flush(); };

let roots = [];
after(() => {
  for (const root of roots) { try { render(null, root); } catch (e) {} }
  roots = [];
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

function baseState(patch) {
  return Object.assign({}, initialState, {
    rows: [], run: { steps: [] }, approvals: {}, sessions: [], workers: [],
    children: [], jobs: [], toast: null, live: null, pending: null,
    userAvatar: "", agentAvatar: "", current: null, running: false, sending: false,
    parentId: "", team: { enabled: false, tasks: [] }, envOpen: false, envSection: "",
  }, patch || {});
}

function mount(Component, props) {
  const root = document.createElement("div");
  document.body.appendChild(root);
  roots.push(root);
  render(h(Component, props || {}), root);
  return root;
}

const ROOT_SESSION = {
  session_id: "s1", title: "团队根会话", status: "idle", active: false,
  agent_role: "build", mode: "full", model: "m1", work_dir: "D:\\work\\s1",
  parent_id: "", worker_id: "w-other",
};

const CHILD_SESSION = Object.assign({}, ROOT_SESSION, {
  session_id: "s2", title: "子代理", agent_role: "work", parent_id: "s1",
});

const TEAM_VIEW = {
  enabled: true,
  tasks: [
    {
      id: "task-1", revision: 2, subject: "实现任务板", description: "把共享任务板做出来",
      status: "in_progress", ownerId: "s2", ownerName: "builder",
      blockedBy: [], writeScopes: ["internal/team"], ready: false,
      writeScopeWarnings: ["write scopes overlap with task-2"],
    },
    {
      id: "task-2", revision: 1, subject: "写测试", description: "覆盖整条链路",
      status: "pending", blockedBy: ["task-1"], writeScopes: [],
      ready: false, writeScopeWarnings: [],
    },
    {
      id: "task-3", revision: 1, subject: "收尾", description: "",
      status: "pending", blockedBy: [], writeScopes: [], ready: true, writeScopeWarnings: [],
    },
  ],
};

test("team: reset 清空环境面板与父子会话状态", () => {
  setState(baseState({
    current: "s1", parentId: "p1", envOpen: true, envSection: "team",
    team: { enabled: true, tasks: [{ id: "task-1" }] },
  }));
  dispatch({ type: "reset" });
  const st = getState();
  assert.equal(st.current, null);
  assert.equal(st.parentId, "");
  assert.equal(st.envOpen, false);
  assert.equal(st.envSection, "");
  assert.deepEqual(st.team, { enabled: false, tasks: [] });
});

test("team: selectSession 拉取团队投影并保存 parentId", async () => {
  const fetchMock = makeFetch([
    [/^\/api\/sessions\/s1\/children$/, () => jsonResponse([])],
    [/^\/api\/sessions\/s1\/team$/, () => jsonResponse(TEAM_VIEW)],
    [/^\/api\/sessions\/s1$/, () => jsonResponse({
      session: ROOT_SESSION, messages: [], tokens: 0, context_window: 1000, last_usage: null,
    })],
  ]);
  globalThis.fetch = fetchMock;
  setState(baseState({ sessions: [ROOT_SESSION], current: "old", envOpen: true, envSection: "team", team: { enabled: false, tasks: [] } }));
  await selectSession("s1");
  await settle();
  const st = getState();
  assert.equal(st.current, "s1");
  assert.equal(st.parentId, "");
  assert.equal(st.envOpen, false);
  assert.equal(st.envSection, "");
  assert.equal(st.team.enabled, true);
  assert.equal(st.team.tasks.length, 3);
  assert.equal(fetchMock.callsTo("/team").length, 1, "选中会话后读取一次团队投影");

  // 子会话记录 parentId，供顶栏隐藏团队入口与返回父会话。
  globalThis.fetch = makeFetch([
    [/^\/api\/sessions\/s2\/children$/, () => jsonResponse([])],
    [/^\/api\/sessions\/s2\/team$/, () => jsonResponse(TEAM_VIEW)],
    [/^\/api\/sessions\/s2$/, () => jsonResponse({
      session: CHILD_SESSION, messages: [], tokens: 0, context_window: 1000, last_usage: null,
    })],
  ]);
  await selectSession("s2");
  await settle();
  assert.equal(getState().parentId, "s1");
});

test("team: 环境入口里的共享任务行打开任务板并展示任务状态", async () => {
  const fetchMock = makeFetch([
    [/^\/api\/sessions\/s1\/team$/, () => jsonResponse(TEAM_VIEW)],
  ]);
  globalThis.fetch = fetchMock;
  document.body.innerHTML = "";
  setState(baseState({
    sessions: [ROOT_SESSION], current: "s1", currentRole: "build",
    parentId: "", envOpen: false, envSection: "", team: { enabled: false, tasks: [] },
  }));
  mount(ChatHead);
  await settle();

  const btn = document.querySelector("#btn-env");
  assert.ok(btn, "根会话显示环境合并入口");
  assert.equal(document.querySelector("#env-panel.open"), null, "默认收起");
  assert.equal(document.querySelector("#env-sec-team"), null, "未展开时不渲染分区");
  btn.click();
  await settle();
  await settle();

  assert.equal(getState().envOpen, true);
  const env = document.querySelector("#env-panel.open");
  assert.ok(env, "点击后环境面板展开");
  const sec = document.querySelector("#env-sec-team");
  assert.ok(sec, "根会话有「共享任务」行");
  assert.equal(document.querySelector("#team-panel.open"), null, "共享任务分区默认未展开");
  assert.equal(getState().team.enabled, true, "打开环境时已拉取团队投影");
  assert.equal(document.querySelector("#team-count").textContent, "3");

  sec.click();
  await settle();
  await settle();
  assert.equal(getState().envSection, "team");
  const panel = document.querySelector("#team-panel.open");
  assert.ok(panel, "点共享任务行后任务板展开");
  assert.ok(document.querySelector("#team-toggle").classList.contains("on"));
  assert.equal(document.querySelector("#team-toggle").textContent, "已开启");
  assert.match(document.querySelector("#team-stat").textContent, /3 项 · 进行中 1 · 可认领 1 · 完成 0/);

  const tasks = document.querySelectorAll("#team-panel .team-task");
  assert.equal(tasks.length, 3);
  const first = tasks[0];
  assert.match(first.textContent, /task-1 · r2/);
  assert.match(first.textContent, /实现任务板/);
  assert.match(first.textContent, /进行中/);
  assert.match(first.textContent, /builder/);
  assert.match(first.textContent, /写入域 internal\/team/);
  assert.match(first.textContent, /write scopes overlap with task-2/);
  assert.match(first.textContent, /把共享任务板做出来/);
  assert.match(tasks[1].textContent, /待处理/);
  assert.match(tasks[1].textContent, /未认领/);
  assert.match(tasks[1].textContent, /依赖 task-1/);
  assert.match(tasks[2].textContent, /可认领/);
});

test("team: 切换开关调用 POST 并更新面板", async () => {
  const offView = { enabled: false, tasks: TEAM_VIEW.tasks };
  const fetchMock = makeFetch([
    [/^\/api\/sessions\/s1\/team$/, (url, opts) => {
      if (opts && opts.method === "POST") return jsonResponse(offView);
      return jsonResponse(TEAM_VIEW);
    }],
  ]);
  globalThis.fetch = fetchMock;
  document.body.innerHTML = "";
  setState(baseState({
    sessions: [ROOT_SESSION], current: "s1", currentRole: "build",
    parentId: "", envOpen: true, envSection: "team", team: TEAM_VIEW,
  }));
  mount(ChatHead);
  await settle();

  const toggle = document.querySelector("#team-toggle");
  assert.ok(toggle);
  toggle.click();
  await settle();
  await settle();

  const posts = fetchMock.calls.filter((c) => c.opts && c.opts.method === "POST" && c.url.includes("/team"));
  assert.equal(posts.length, 1, "开关发送一次 POST");
  assert.equal(JSON.parse(posts[0].opts.body).enabled, false);
  assert.equal(getState().team.enabled, false);
  assert.equal(document.querySelector("#team-toggle").textContent, "已关闭");
  assert.ok(document.querySelector("#team-disabled-hint"), "关闭后显示提示");
  assert.equal(document.querySelectorAll("#team-panel .team-task").length, 3, "关闭后仍展示任务");
});

test("team: 切换失败时保留状态并弹出错误提示", async () => {
  const fetchMock = makeFetch([
    [/^\/api\/sessions\/s1\/team$/, (url, opts) => {
      if (opts && opts.method === "POST") return jsonResponse({ error: "change Team mode from the root Session" }, 400, "Bad Request");
      return jsonResponse(TEAM_VIEW);
    }],
  ]);
  globalThis.fetch = fetchMock;
  setState(baseState({ current: "s1", team: TEAM_VIEW }));
  const got = await setTeamEnabled(false);
  assert.equal(got, null);
  assert.equal(getState().team.enabled, true, "失败时保持原状态");
  assert.ok(getState().toast);
  assert.match(getState().toast.msg, /切换团队模式失败/);
  assert.match(getState().toast.msg, /change Team mode from the root Session/);
});

test("team: 子会话与 super 会话的环境面板里不显示共享任务行", async () => {
  document.body.innerHTML = "";
  setState(baseState({
    sessions: [ROOT_SESSION, CHILD_SESSION], current: "s2", currentRole: "work",
    parentId: "s1", envOpen: true, envSection: "children", team: TEAM_VIEW,
  }));
  mount(ChatHead);
  await settle();
  assert.ok(document.querySelector("#env-sec-children"), "子会话仍有子智能体/后台任务");
  assert.ok(document.querySelector("#env-sec-jobs"), "子会话仍有后台任务");
  assert.equal(document.querySelector("#env-sec-team"), null, "子会话隐藏共享任务行");
  assert.equal(document.querySelector("#team-panel"), null, "子会话不渲染团队面板");
  assert.ok(document.querySelector("#btn-back-parent.show"), "子会话显示返回父会话");

  document.body.innerHTML = "";
  setState(baseState({
    sessions: [ROOT_SESSION], current: "s1", currentRole: "super",
    parentId: "", envOpen: true, envSection: "children", team: TEAM_VIEW,
  }));
  mount(ChatHead);
  await settle();
  assert.equal(document.querySelector("#env-sec-team"), null, "super 会话隐藏共享任务行");
  assert.equal(document.querySelector("#team-panel"), null, "super 会话不渲染团队面板");
});

test("team: team_task_* 工具结束后刷新任务板，其它工具不刷新", async () => {
  const fetchMock = makeFetch([
    [/^\/api\/sessions\/s1\/team$/, () => jsonResponse(TEAM_VIEW)],
  ]);
  globalThis.fetch = fetchMock;
  setState(baseState({
    current: "s1", team: { enabled: false, tasks: [] },
  }));

  onEvent({ kind: "tool_end", session_id: "s1", tool_name: "read", tool_result: "ok" });
  await settle();
  assert.equal(fetchMock.callsTo("/team").length, 0, "普通工具结束不刷新");

  onEvent({ kind: "tool_end", session_id: "s1", tool_name: "team_task_update", tool_result: "{}" });
  await settle();
  assert.equal(fetchMock.callsTo("/team").length, 1, "team 工具结束刷新一次");
  assert.equal(getState().team.enabled, true);
  assert.equal(getState().team.tasks.length, 3);

  // 子代理(非当前会话)修改任务板同样刷新根面板。
  onEvent({ kind: "tool_end", session_id: "s2", tool_name: "team_task_create", tool_result: "{}" });
  await settle();
  assert.equal(fetchMock.callsTo("/team").length, 2);
});

test("team: 新会话也能在环境面板开启团队模式，并在首条消息携带 team 标记", async () => {
  document.body.innerHTML = "";
  const fetchMock = makeFetch([
    [/^\/api\/messages$/, () => jsonResponse({ task_id: "t1" }, 202, "Accepted")],
  ]);
  globalThis.fetch = fetchMock;
  setState(baseState({
    sessions: [], current: null, currentRole: "", parentId: "",
    envOpen: false, envSection: "", team: { enabled: false, tasks: [] },
    mode: "full", model: "m1",
  }));
  mount(ChatHead);
  await settle();

  document.querySelector("#btn-env").click();
  await settle();
  const sec = document.querySelector("#env-sec-team");
  assert.ok(sec, "新会话也有「共享任务」行");
  sec.click();
  await settle();
  const toggle = document.querySelector("#team-toggle");
  assert.ok(toggle, "新会话显示团队模式开关");
  assert.equal(toggle.textContent, "已关闭");
  assert.equal(fetchMock.callsTo("/api/sessions/").length, 0, "新会话不会请求团队 API");

  toggle.click();
  await settle();
  assert.equal(getState().team.enabled, true, "新会话本地草稿切换为开启");
  assert.equal(document.querySelector("#team-toggle").textContent, "已开启");
  assert.equal(fetchMock.callsTo("/team").length, 0, "没有会话时不调用团队 API");
  assert.ok(document.querySelector("#team-empty"), "提示发送第一条消息后生效");

  const ok = await send("你好");
  assert.equal(ok, true);
  const posts = fetchMock.callsTo("/api/messages");
  assert.equal(posts.length, 1);
  const body = JSON.parse(posts[0].opts.body);
  assert.equal(body.team, true, "新会话首条消息携带 team 标记");
  assert.equal(body.session_id, undefined);

  // 关闭草稿后首条消息不再带 team 标记。
  setState(baseState({
    sessions: [], current: null, currentRole: "", parentId: "",
    envOpen: false, envSection: "", team: { enabled: true, tasks: [] },
    mode: "full", model: "m1", sending: false, running: false, pending: null,
  }));
  const off = await setTeamEnabled(false);
  assert.equal(off.enabled, false);
  await send("普通会话");
  const posts2 = fetchMock.callsTo("/api/messages");
  assert.equal(posts2.length, 2);
  assert.equal(JSON.parse(posts2[1].opts.body).team, undefined, "关闭草稿后不带 team 标记");
});

test("team: 新会话团队草稿在会话创建后落到服务端投影", async () => {
  const fetchMock = makeFetch([
    [/^\/api\/sessions\/s9\/children$/, () => jsonResponse([])],
    [/^\/api\/sessions\/s9\/team$/, () => jsonResponse({ enabled: true, tasks: [] })],
  ]);
  globalThis.fetch = fetchMock;
  setState(baseState({
    current: null, team: { enabled: true, tasks: [] }, parentId: "old-parent", currentRole: "work",
  }));
  adoptNewSession("s9");
  await settle();
  await settle();
  const st = getState();
  assert.equal(st.current, "s9");
  assert.equal(st.parentId, "", "新会话是根会话，不带上一会话的父级");
  assert.equal(st.currentRole, "", "新会话不是 super/子代理角色");
  assert.equal(st.team.enabled, true, "adoptNewSession 读取服务端团队投影");
  assert.equal(st.team.tasks.length, 0);
  assert.equal(fetchMock.callsTo("/api/sessions/s9/team").length, 1);
});

test("team: loadTeam 容忍空响应与失败响应", async () => {
  globalThis.fetch = async () => jsonResponse({});
  setState(baseState({ current: "s1", team: { enabled: true, tasks: [{ id: "task-1" }] } }));
  const team = await loadTeam();
  assert.deepEqual(team, { enabled: false, tasks: [], failure: "" });
  assert.deepEqual(getState().team, { enabled: false, tasks: [], failure: "" });

  globalThis.fetch = async () => jsonResponse({ error: "boom" }, 500, "Internal Server Error");
  const failed = await loadTeam();
  assert.equal(failed, null);
  assert.equal(getState().team.enabled, false);
  assert.deepEqual(getState().team.tasks, []);
  assert.match(getState().team.failure, /任务板加载失败/);

  setState(baseState({ current: null }));
  assert.equal(await loadTeam(), null);
  assert.equal(getState().team.enabled, false);
});

test("team: 输入区合并的模式与团队菜单（新会话草稿切换 / 子会话与 super 隐藏团队项）", async () => {
  const fetchMock = makeFetch([]);
  globalThis.fetch = fetchMock;
  document.body.innerHTML = "";
  setState(baseState({
    current: null, parentId: "", currentRole: "build", mode: "full",
    team: { enabled: false, tasks: [] },
  }));
  const root = mount(Composer);
  await settle();
  const trigger = root.querySelector("#btn-mode");
  assert.ok(trigger, "输入区保留合并后的模式入口");
  assert.equal(root.querySelector("#mode-label").textContent, "完整模式");
  assert.equal(root.querySelector("#team-label").textContent, "团队关");
  assert.equal(root.querySelector("#btn-team-mode"), null, "未打开菜单时不渲染团队开关");

  trigger.click();
  await settle();
  const menu = root.querySelector("#mode-menu");
  assert.ok(menu, "点击合并入口打开菜单");
  assert.equal(menu.querySelectorAll(".mdm-item").length, 2, "菜单仍含完整/谨慎两个模式选项");
  const teamSwitch = menu.querySelector("#btn-team-mode");
  assert.ok(teamSwitch, "根会话菜单内有团队协作开关");
  assert.equal(teamSwitch.getAttribute("role"), "switch");
  assert.equal(teamSwitch.getAttribute("aria-checked"), "false");
  teamSwitch.click();
  await settle();
  assert.equal(getState().team.enabled, true, "点击后新会话草稿开启团队协作");
  assert.equal(root.querySelector("#team-label").textContent, "团队开");
  assert.ok(trigger.classList.contains("team-on"));
  assert.ok(menu.querySelector("#btn-team-mode").classList.contains("on"));
  assert.equal(menu.querySelector("#btn-team-mode").getAttribute("aria-checked"), "true");
  assert.equal(menu.querySelector("#team-menu-state").textContent, "已开启");
  assert.equal(fetchMock.callsTo("/team").length, 0, "新会话没有 session_id 时不请求团队 API");
  menu.querySelector("#btn-team-mode").click();
  await settle();
  assert.equal(getState().team.enabled, false, "再次点击关闭草稿");
  assert.equal(root.querySelector("#team-label").textContent, "团队关");
  assert.equal(menu.querySelector("#btn-team-mode").getAttribute("aria-checked"), "false");

  render(null, root);
  setState(baseState({
    current: "s2", parentId: "s1", currentRole: "work", mode: "full",
    team: { enabled: true, tasks: [] },
  }));
  const childRoot = mount(Composer);
  await settle();
  assert.equal(childRoot.querySelector("#team-label"), null, "子会话入口不显示团队状态");
  childRoot.querySelector("#btn-mode").click();
  await settle();
  assert.ok(childRoot.querySelector("#mode-menu"), "子会话仍可切换执行模式");
  assert.equal(childRoot.querySelector("#btn-team-mode"), null, "子会话菜单隐藏团队开关");

  render(null, childRoot);
  setState(baseState({
    current: "s3", parentId: "", currentRole: "super", mode: "full",
    team: { enabled: false, tasks: [] },
  }));
  const superRoot = mount(Composer);
  await settle();
  assert.equal(superRoot.querySelector("#team-label"), null, "super 会话入口不显示团队状态");
  superRoot.querySelector("#btn-mode").click();
  await settle();
  assert.equal(superRoot.querySelector("#btn-team-mode"), null, "super 会话菜单隐藏团队开关");
});
