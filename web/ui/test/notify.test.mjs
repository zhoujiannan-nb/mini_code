import test, { after } from "node:test";
import assert from "node:assert/strict";

import { window, document } from "./helpers/dom.mjs";
import { setState, initialState } from "../js/lib/store.js";
import { onEvent } from "../js/lib/sse.js";

const realFetch = globalThis.fetch;
globalThis.fetch = async () => { throw new Error("offline test"); };

after(() => {
  globalThis.fetch = realFetch;
  delete window.mcNotify;
  setState({ ...initialState });
});

function arm(sessions, current) {
  const calls = [];
  window.mcNotify = (title, body, warn) => { calls.push({ title, body, warn }); };
  setState({ ...initialState, sessions, current });
  return calls;
}

function focus(v) {
  document.hasFocus = () => v;
}

test("notify: 失焦时当前会话完成也弹", () => {
  const calls = arm([{ session_id: "s1", title: "写部署脚本" }], "s1");
  focus(false);
  onEvent({ kind: "status", status: "task_done", session_id: "s1" });
  assert.equal(calls.length, 1);
  assert.match(calls[0].title, /完成/);
  assert.equal(calls[0].body, "写部署脚本");
  assert.equal(calls[0].warn, false);
});

test("notify: 聚焦且是当前会话,不弹", () => {
  const calls = arm([{ session_id: "s1", title: "写部署脚本" }], "s1");
  focus(true);
  onEvent({ kind: "status", status: "task_done", session_id: "s1" });
  assert.equal(calls.length, 0);
});

test("notify: 聚焦但别的会话完成,照弹", () => {
  const calls = arm([
    { session_id: "s1", title: "前台" },
    { session_id: "s2", title: "后台雷达" },
  ], "s1");
  focus(true);
  onEvent({ kind: "status", status: "task_done", session_id: "s2" });
  assert.equal(calls.length, 1);
  assert.equal(calls[0].body, "后台雷达");
});

test("notify: 停止走警示气泡,列表没这个会话时用 id 兜底", () => {
  const calls = arm([], null);
  focus(true);
  onEvent({ kind: "status", status: "interrupted", session_id: "abcdef1234567890" });
  assert.equal(calls.length, 1);
  assert.match(calls[0].title, /停止/);
  assert.equal(calls[0].warn, true);
  assert.match(calls[0].body, /abcdef12/);
});

test("notify: 压缩回合结束不弹任务通知", () => {
  const calls = arm([{ session_id: "s1", title: "长会话" }], "s1");
  focus(false);
  setState({ compacting: true });
  onEvent({ kind: "status", status: "task_done", session_id: "s1" });
  assert.equal(calls.length, 0);
  assert.equal(document.querySelectorAll("#toast").length, 0);
});

test("notify: web 模式没有桥函数,静默跳过", () => {
  setState({ ...initialState, sessions: [{ session_id: "s1", title: "x" }], current: "s1" });
  delete window.mcNotify;
  focus(false);
  assert.doesNotThrow(() => onEvent({ kind: "status", status: "task_done", session_id: "s1" }));
});

test("notify: 服务端 compact 标记的完成事件不弹,失焦也不弹", () => {
  const calls = arm([{ session_id: "s1", title: "长会话" }], "s1");
  focus(false);
  onEvent({ kind: "status", status: "task_done", session_id: "s1", compact: true });
  assert.equal(calls.length, 0);
});

test("notify: 任务失败(错误后的 interrupted)也弹警示", () => {
  const calls = arm([{ session_id: "s1", title: "写部署脚本" }], "s1");
  focus(false);
  onEvent({ kind: "error", content: "boom", session_id: "s1" });
  onEvent({ kind: "status", status: "interrupted", session_id: "s1" });
  assert.equal(calls.length, 1);
  assert.match(calls[0].title, /停止/);
  assert.equal(calls[0].warn, true);
});