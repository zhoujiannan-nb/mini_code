import test from "node:test";
import assert from "node:assert/strict";

import { chatPhase, activityOf, phaseHeadline, PHASES } from "../js/lib/phase.js";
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