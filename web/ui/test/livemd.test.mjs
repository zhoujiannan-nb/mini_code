import test from "node:test";
import assert from "node:assert/strict";

import { document, flush } from "./helpers/dom.mjs";
import { h, render } from "preact";
import htm from "htm";

import { LiveMdBody } from "../js/components/LiveMd.js";

const html = htm.bind(h);

test("livemd: settled DOM stays untouched while the tail grows", async () => {
  const root = document.createElement("div");
  document.body.appendChild(root);
  render(html`<${LiveMdBody} text="para one\n\ntail A" cls="m-text" />`, root);
  await flush();
  const box = root.firstChild;
  assert.equal(box.classList.contains("md-live"), true);
  const parts = box.querySelectorAll(":scope > div");
  assert.equal(parts.length, 2);
  assert.match(parts[0].innerHTML, /para one/);
  assert.match(parts[1].innerHTML, /tail A/);
  const settledHtml = parts[0].innerHTML;

  render(html`<${LiveMdBody} text="para one\n\nlonger tail B" cls="m-text" />`, root);
  await flush();
  const parts2 = box.querySelectorAll(":scope > div");
  assert.match(parts2[1].innerHTML, /longer tail B/);
  assert.equal(parts2[0].innerHTML, settledHtml);

  render(html`<${LiveMdBody} text="para one\n\npara two done\n\ntail C" cls="m-text" />`, root);
  await flush();
  const parts3 = box.querySelectorAll(":scope > div");
  assert.match(parts3[0].innerHTML, /para two done/);
  assert.match(parts3[1].innerHTML, /tail C/);
  render(null, root);
  root.remove();
});

test("livemd: an unclosed fence keeps the whole block in the tail", async () => {
  const root = document.createElement("div");
  document.body.appendChild(root);
  render(html`<${LiveMdBody} text="intro para\n\n\`\`\`js\ncode with\n\nblank line" cls="m-text" />`, root);
  await flush();
  const box = root.firstChild;
  const parts = box.querySelectorAll(":scope > div");
  assert.equal(parts.length, 2);
  assert.match(parts[0].innerHTML, /intro para/);
  assert.doesNotMatch(parts[0].innerHTML, /codeblock/);
  assert.match(parts[1].innerHTML, /codeblock/);
  assert.match(parts[1].innerHTML, /blank line/);
  render(null, root);
  root.remove();
});
