import test from "node:test";
import assert from "node:assert/strict";

import { document, flush } from "./helpers/dom.mjs";
import { h, render } from "preact";
import htm from "htm";

import { setState, getState, initialState } from "../js/lib/store.js";
import { Sidebar } from "../js/components/Sidebar.js";
import { workerBuckets, WK_ARCHIVED, WK_OTHER, enterSelMode, exitSelMode, toggleSel, selAllVisible } from "../js/lib/actions.js";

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
