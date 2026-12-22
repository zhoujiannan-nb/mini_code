import test from "node:test";
import assert from "node:assert/strict";

import { window, flush } from "./helpers/dom.mjs";
import { setState, getState, initialState } from "../js/lib/store.js";
import { openSessionFromNotify, markUIBooted } from "../js/lib/actions.js";

function mockFetch(sessionWorker, workers) {
  const calls = [];
  globalThis.fetch = async (path) => {
    calls.push(String(path));
    let body = {};
    if (/\/api\/sessions\/[^/]+$/.test(String(path))) {
      body = {
        session: { session_id: "s-notify", worker_id: sessionWorker || "w-other", active: false, status: "completed", mode: "full", model: "", work_dir: "" },
        messages: [],
        context_window: 0,
        tokens: 0,
      };
    } else if (String(path).startsWith("/api/workers")) {
      body = { workers: workers || [{ worker_id: "w-other", name: "其他", builtin: false, reserved: true }] };
    } else if (String(path).startsWith("/api/sessions?")) {
      body = { sessions: [] };
    } else if (String(path).includes("/children")) {
      body = { children: [] };
    }
    return { ok: true, status: 200, statusText: "OK", json: async () => body };
  };
  return calls;
}

test("通知跳转钩子已挂到 window", () => {
  assert.equal(typeof window.__mcOpenSession, "function");
});

test("启动前的通知跳转先挂起,markUIBooted 后落地", async () => {
  setState(Object.assign({}, initialState));
  const calls = mockFetch();
  openSessionFromNotify("s-early");
  await flush();
  assert.equal(getState().current, null, "boot 前不抢跑");
  markUIBooted();
  await flush();
  assert.equal(getState().current, "s-early", "boot 完成后跳到通知会话");
  assert.ok(calls.some((p) => p.includes("/api/sessions/s-early")));
});

test("通知跳转到其他工作区会话时展开目标分组", async () => {
  const workers = [
    { worker_id: "w-other", name: "其他", builtin: false, reserved: true },
    { worker_id: "w-x", name: "项目线", builtin: false, reserved: false },
  ];
  setState(Object.assign({}, initialState, {
    workers,
    worker: "w-other",
    expandedWorkers: {},
  }));
  markUIBooted();
  mockFetch("w-x", workers);
  window.__mcOpenSession("s-notify");
  await flush();
  assert.equal(getState().current, "s-notify");
  assert.equal(getState().worker, "w-x");
  assert.equal(getState().expandedWorkers["w-x"], true);
});

test("boot 后通知直达会话,空 id 忽略", async () => {
  setState(Object.assign({}, initialState));
  markUIBooted();
  const calls = mockFetch();
  window.__mcOpenSession("s-notify");
  await flush();
  assert.equal(getState().current, "s-notify");
  assert.ok(calls.some((p) => p.includes("/api/sessions/s-notify")));

  const before = getState().current;
  openSessionFromNotify("");
  await flush();
  assert.equal(getState().current, before, "空 id 不改变当前会话");
});