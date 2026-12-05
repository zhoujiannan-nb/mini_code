import test from "node:test";
import assert from "node:assert/strict";

import { chatPhase, activityOf, phaseHeadline, gapAfterWrite, PHASES } from "../js/lib/phase.js";
import { makeToolStep, makeThinkStep } from "../js/lib/transcript.js";

function st(extra) {
  return Object.assign({ running: false, sending: false, compacting: false, live: null, run: { steps: [] } }, extra || {});
}

test("phase: 空闲/等待/思考/生成/工具/压缩 六态互斥,优先级唯一", () => {
  assert.equal(chatPhase(st()), "idle");
  assert.equal(chatPhase(st({ running: true })), "prefill");
  assert.equal(chatPhase(st({ sending: true })), "prefill");
  assert.equal(chatPhase(st({ running: true, live: { reasoning: "想", content: "" } })), "thinking");
  assert.equal(chatPhase(st({ running: true, live: { reasoning: "想", content: "答" } })), "generating");
  assert.equal(chatPhase(st({ running: true, compacting: true })), "compact");
  assert.equal(chatPhase(st({ running: true, compacting: true, live: { content: "摘要", reasoning: "" } })), "generating");
});

test("phase: 步骤区只认在跑工具与未折叠思考,折叠思考不算活动", () => {
  const run = makeToolStep({ name: "pwsh", phase: "run" });
  const prep = makeToolStep({ name: "write", phase: "prep" });
  const done = makeToolStep({ name: "read", phase: "done", result: "x" });
  const thinkLive = makeThinkStep("想", false);
  const thinkFolded = makeThinkStep("想完", true);
  assert.equal(activityOf([run]), "tool");
  assert.equal(activityOf([prep]), "tool");
  assert.equal(activityOf([done]), "");
  assert.equal(activityOf([thinkLive]), "thinking");
  assert.equal(activityOf([thinkFolded]), "");
  assert.equal(activityOf([thinkFolded, run]), "tool");
  assert.equal(activityOf([thinkLive, run]), "tool");
  assert.equal(chatPhase(st({ running: true, run: { steps: [thinkFolded, run] } })), "tool");
  assert.equal(chatPhase(st({ running: true, run: { steps: [thinkLive] } })), "thinking");
  assert.equal(chatPhase(st({ running: true, run: { steps: [done, thinkFolded] } })), "prefill");
});

test("phase: 流式输出压过步骤区,工具在跑但正文已流出时显示生成", () => {
  const run = makeToolStep({ name: "pwsh", phase: "run" });
  assert.equal(chatPhase(st({ running: true, run: { steps: [run] }, live: { content: "答", reasoning: "" } })), "generating");
});

test("phase: 标题映射覆盖全部相位,未知相位回落正在执行", () => {
  for (const p of PHASES) assert.ok(typeof phaseHeadline(p) === "string" && phaseHeadline(p).length > 0);
  assert.equal(phaseHeadline("thinking"), "思考中");
  assert.equal(phaseHeadline("tool"), "正在执行");
  assert.equal(phaseHeadline("prefill"), "等待模型");
  assert.equal(phaseHeadline("whatever"), "正在执行");
});

test("phase: 刚写完文件后的空档不再误报 prefill,超过窗口才回落", () => {
  const now = Date.now();
  const w = (over) => makeToolStep({
    name: "write", phase: "done", result: "ok",
    t0: now - 10000 - (over || 0), durationSec: 1,
  });
  assert.equal(gapAfterWrite(st({ running: true, run: { steps: [w(0)] } }), now), true, "刚写完 10 秒内算工具空档");
  assert.equal(chatPhase(st({ running: true, run: { steps: [w(0)] } }), now), "tool");
  assert.equal(gapAfterWrite(st({ running: true, run: { steps: [w(200000)] } }), now), false, "超过 2 分钟的空档回落");
  assert.equal(chatPhase(st({ running: true, run: { steps: [w(200000)] } }), now), "prefill");

  const read = makeToolStep({ name: "read", phase: "done", result: "x", t0: now - 5000, durationSec: 1 });
  assert.equal(gapAfterWrite(st({ running: true, run: { steps: [read] } }), now), false, "read 不算写类");

  const old = makeToolStep({ name: "write", phase: "done", result: "ok", t0: 0 });
  assert.equal(gapAfterWrite(st({ running: true, run: { steps: [old] } }), now), false, "没有计时起点就不猜");

  const live = makeToolStep({ name: "write", phase: "run", t0: now - 1000 });
  assert.equal(gapAfterWrite(st({ running: true, run: { steps: [live] } }), now), false, "还在跑不算空档");

  assert.equal(gapAfterWrite(st({ running: true, live: { content: "答", reasoning: "" }, run: { steps: [w(0)] } }), now), false, "正文已在流就不算");
  assert.equal(gapAfterWrite(st({ running: false, run: { steps: [w(0)] } }), now), false, "会话没在跑不算");
});