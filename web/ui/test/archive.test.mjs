import test from "node:test";
import assert from "node:assert/strict";

import { document, flush } from "./helpers/dom.mjs";
import { h, render } from "preact";
import htm from "htm";

import { setState, getState, initialState } from "../js/lib/store.js";
import { Sidebar } from "../js/components/Sidebar.js";
import { workerBuckets, WK_ARCHIVED, WK_OTHER, enterSelMode, exitSelMode, toggleSel, selAllVisible, deleteWorker, followSessionWorker } from "../js/lib/actions.js";

const html = htm.bind(h);

function seed(overrides) {
  setState(Object.assign({}, initialState, {
    workers: [
      { worker_id: WK_OTHER, name: "其他", builtin: false, reserved: true, sessions: 2 },
      { worker_id: WK_ARCHIVED, name: "已归档", builtin: true, sessions: 1 },
      { worker_id: "w-x", name: "项目线", builtin: false, sessions: 0 },
    ],
    worker: WK_OTHER,
    sessions: [
      { session_id: "s1", title: "会话一", worker_id: WK_OTHER, status: "completed", message_count: 3, updated_at: "2026-12-03T09:00:00Z" },
      { session_id: "s2", title: "会话二", worker_id: WK_OTHER, status: "completed", message_count: 5, updated_at: "2026-12-03T09:10:00Z" },
    ],
    sessionsLoading: false,
    sessionsError: "",
  }, overrides || {}));
}

function mount() {
  const root = document.createElement("div");
  document.body.appendChild(root);
  render(html`<${Sidebar} />`, root);
  return root;
}

test("归档分桶出现在工作区菜单数据里", () => {
  seed();
  const ids = workerBuckets().map((w) => w.worker_id);
  assert.ok(ids.includes(WK_ARCHIVED), "已归档分桶必须可选");
  assert.ok(ids.includes(WK_OTHER));
});

test("工作区分组显示顺序:普通工作区在前,其他在已归档上方", async () => {
  // 后端按 updated_at DESC 返回,这里模拟「已归档」排在「其他」前面的真实情况
  seed({
    workers: [
      { worker_id: "w-x", name: "项目线", builtin: false, sessions: 0 },
      { worker_id: WK_ARCHIVED, name: "已归档", builtin: true, sessions: 1 },
      { worker_id: WK_OTHER, name: "其他", builtin: false, reserved: true, sessions: 2 },
    ],
  });
  assert.deepEqual(workerBuckets().map((w) => w.worker_id), ["w-x", WK_OTHER, WK_ARCHIVED]);
  const root = mount();
  await flush();
  const names = Array.from(root.querySelectorAll(".wk-group-hd .wk-group-name")).map((el) => el.textContent);
  assert.deepEqual(names, ["项目线", "其他", "已归档"], "侧边栏里「其他」排在「已归档」上面");
  render(null, root);
});

test("会话行有归档按钮;普通桶里删除按钮提示先归档", async () => {
  seed();
  const root = mount();
  await flush();
  const items = root.querySelectorAll(".sess-item");
  assert.equal(items.length, 2);
  assert.ok(items[0].querySelector(".arch-btn"), "每行都要有归档按钮");
  const del = items[0].querySelector(".del-btn");
  assert.ok(del.title.includes("已归档"), "普通桶的删除按钮要说明只有归档会话可删");
  render(null, root);
});

test("已归档桶里:归档按钮变恢复,删除按钮直接可删", async () => {
  seed({
    worker: WK_ARCHIVED,
    sessions: [
      { session_id: "s9", title: "归档的", worker_id: WK_ARCHIVED, status: "completed", message_count: 1, updated_at: "2026-12-03T09:00:00Z" },
    ],
  });
  const root = mount();
  await flush();
  const item = root.querySelector(".sess-item");
  assert.ok(item.querySelector(".arch-btn").title.includes("恢复"));
  assert.equal(item.querySelector(".del-btn").title, "删除会话");
  render(null, root);
});

test("批量模式:勾选、全选、工具条按钮随桶切换", async () => {
  seed();
  const root = mount();
  await flush();
  assert.equal(root.querySelector(".sess-bulkbar"), null, "默认不显示批量条");

  enterSelMode();
  await flush();
  assert.ok(root.querySelector(".sess-bulkbar"), "进入批量模式后出现工具条");
  assert.equal(root.querySelectorAll(".sess-check").length, 2, "每行出现复选框");
  const archiveBtn = Array.from(root.querySelectorAll(".bb-btn")).find((b) => b.textContent === "归档");
  assert.ok(archiveBtn, "普通桶显示批量归档");
  assert.ok(archiveBtn.disabled, "未勾选时归档禁用");
  assert.equal(Array.from(root.querySelectorAll(".bb-btn")).some((b) => b.textContent === "删除"), false, "普通桶不显示批量删除");

  toggleSel("s1");
  await flush();
  assert.equal(getState().selIds.length, 1);
  assert.ok(root.querySelector(".sess-item.sel"), "勾选行有高亮");
  assert.ok(!archiveBtn.disabled, "勾选后归档可用");

  selAllVisible(["s1", "s2"]);
  await flush();
  assert.equal(getState().selIds.length, 2, "全选勾上两个");
  selAllVisible(["s1", "s2"]);
  await flush();
  assert.equal(getState().selIds.length, 0, "再点全不选");

  exitSelMode();
  await flush();
  assert.equal(root.querySelector(".sess-bulkbar"), null);
  render(null, root);
});

test("已归档桶的批量条:恢复+删除,没有归档", async () => {
  seed({
    worker: WK_ARCHIVED,
    sessions: [
      { session_id: "s9", title: "归档的", worker_id: WK_ARCHIVED, status: "completed", message_count: 1, updated_at: "2026-12-03T09:00:00Z" },
    ],
  });
  const root = mount();
  enterSelMode();
  toggleSel("s9");
  await flush();
  const labels = Array.from(root.querySelectorAll(".bb-btn")).map((b) => b.textContent);
  assert.ok(labels.includes("恢复"));
  assert.ok(labels.includes("删除"));
  assert.ok(!labels.includes("归档"));
  const delBtn = Array.from(root.querySelectorAll(".bb-btn")).find((b) => b.textContent === "删除");
  assert.ok(!delBtn.disabled, "勾选后删除可用");
  exitSelMode();
  render(null, root);
});

test("批量模式下点击行是勾选而不是打开会话", async () => {
  seed();
  const root = mount();
  enterSelMode();
  await flush();
  const before = getState().current;
  root.querySelector(".sess-item").click();
  await flush();
  assert.deepEqual(getState().selIds, ["s1"]);
  assert.equal(getState().current, before, "批量模式点击不切换当前会话");
  exitSelMode();
  render(null, root);
});

test("侧栏默认展示多个工作区且全部折叠,点工作区展开并切为当前", async () => {
  seed();
  const root = mount();
  await flush();
  const groups = Array.from(root.querySelectorAll(".wk-group"));
  assert.equal(groups.length, 3, "多个工作区都列出来");
  assert.ok(groups.every((g) => !g.open), "默认全部折叠");
  assert.equal(root.querySelectorAll(".sess-item").length, 2, "折叠时会话节点仍在 DOM 里");
  groups.find((g) => g.querySelector(".wk-group-hd").title === "其他").querySelector(".wk-group-hd").click();
  await flush();
  assert.equal(getState().expandedWorkers[WK_OTHER], true, "点组头展开");
  assert.equal(getState().worker, WK_OTHER, "展开的同时切为当前工作区");
  assert.equal(root.querySelectorAll(".wk-group")[1].open, true);
  render(null, root);
});

test("工作区右键菜单支持改名编辑摘要删除和新建", async () => {
  seed();
  const root = mount();
  await flush();
  assert.equal(root.querySelector("#btn-wk-filter"), null, "旧筛选/管理按钮已移除");
  const addBtn = root.querySelector("#btn-new-worker");
  assert.ok(addBtn, "标题栏有新建工作区按钮");
  assert.equal(addBtn.title, "新建工作区");
  const heads = Array.from(root.querySelectorAll(".wk-group-hd"));
  const target = heads.find((el) => el.title === "项目线");
  assert.ok(target);
  target.dispatchEvent(new MouseEvent("contextmenu", { bubbles: true, cancelable: true, clientX: 50, clientY: 60 }));
  await flush();
  const menu = root.querySelector("#worker-ctx-menu");
  assert.ok(menu, "右键工作区弹出菜单");
  assert.ok(menu.querySelector('[data-act="rename"]'), "有改名");
  assert.ok(menu.querySelector('[data-act="summary"]'), "有编辑摘要");
  assert.ok(menu.querySelector('[data-act="delete"]'), "有删除工作区");
  assert.ok(menu.querySelector('[data-act="new"]'), "有新建工作区");
  assert.equal(getState().workerCtxMenu.workerId, "w-x");
  render(null, root);
});

test("固定和内置工作区的右键菜单不提供改名和删除", async () => {
  seed();
  const root = mount();
  await flush();
  const heads = Array.from(root.querySelectorAll(".wk-group-hd"));
  const reserved = heads.find((el) => el.title === "其他");
  assert.ok(reserved);
  reserved.dispatchEvent(new MouseEvent("contextmenu", { bubbles: true, cancelable: true, clientX: 50, clientY: 60 }));
  await flush();
  let menu = root.querySelector("#worker-ctx-menu");
  assert.ok(menu);
  assert.equal(menu.querySelector('[data-act="rename"]'), null, "固定工作区不能改名");
  assert.equal(menu.querySelector('[data-act="summary"]'), null, "固定工作区不能编辑摘要");
  assert.equal(menu.querySelector('[data-act="delete"]'), null, "固定工作区不能删除");
  assert.ok(menu.querySelector('[data-act="new"]'), "仍可新建工作区");
  assert.ok(menu.querySelector(".wk-ctx-tip"), "给出不可操作提示");

  const builtin = heads.find((el) => el.title === "已归档");
  assert.ok(builtin);
  builtin.dispatchEvent(new MouseEvent("contextmenu", { bubbles: true, cancelable: true, clientX: 50, clientY: 60 }));
  await flush();
  menu = root.querySelector("#worker-ctx-menu");
  assert.equal(menu.querySelector('[data-act="rename"]'), null);
  assert.equal(menu.querySelector('[data-act="summary"]'), null);
  assert.equal(menu.querySelector('[data-act="delete"]'), null);
  render(null, root);
});

test("跳转到其他工作区会话时自动展开该工作区分组", async () => {
  seed({ worker: WK_OTHER, expandedWorkers: {} });
  const changed = await followSessionWorker("w-x");
  assert.equal(changed, true);
  assert.equal(getState().worker, "w-x");
  assert.equal(getState().expandedWorkers["w-x"], true);
  const root = mount();
  await flush();
  const group = Array.from(root.querySelectorAll(".wk-group")).find((el) => el.querySelector(".wk-group-hd").title === "项目线");
  assert.ok(group);
  assert.equal(group.open, true, "目标工作区分组已展开");
  render(null, root);
});

test("跳到当前工作区的折叠会话时也会展开分组", async () => {
  seed({ worker: WK_OTHER, expandedWorkers: {} });
  const changed = await followSessionWorker(WK_OTHER);
  assert.equal(changed, false);
  assert.equal(getState().expandedWorkers[WK_OTHER], true);
});

test("删除工作区用二次确认,不再要求手打确认语", async () => {
  seed();
  const oldConfirm = globalThis.confirm;
  const oldPrompt = globalThis.prompt;
  let confirmed = 0;
  let prompted = 0;
  globalThis.confirm = () => { confirmed++; return false; };
  globalThis.prompt = () => { prompted++; return ""; };
  try {
    await deleteWorker("w-x");
  } finally {
    globalThis.confirm = oldConfirm;
    globalThis.prompt = oldPrompt;
  }
  assert.equal(confirmed, 1, "弹一次确认框");
  assert.equal(prompted, 0, "不再弹出输入确认语");
});
