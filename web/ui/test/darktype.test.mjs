import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

function lum(hex) {
  const n = parseInt(hex.slice(1), 16);
  const f = (v) => {
    v /= 255;
    return v <= 0.03928 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4);
  };
  return 0.2126 * f((n >> 16) & 255) + 0.7152 * f((n >> 8) & 255) + 0.0722 * f(n & 255);
}
function ratio(a, b) {
  const la = lum(a), lb = lum(b);
  return (Math.max(la, lb) + 0.05) / (Math.min(la, lb) + 0.05);
}

const css = readFileSync(new URL("../css/base.css", import.meta.url), "utf8");
const darkStart = css.indexOf('html[data-theme="dark"] {');
const dark = css.slice(darkStart, css.indexOf("\n}", darkStart));
function darkVar(name) {
  const m = dark.match(new RegExp("--" + name + ":\\s*(#[0-9a-f]{6})"));
  return m && m[1];
}

test("dark: 正文/次级/弱文本对比度全部达标(中文深色不发虚)", () => {
  const bg = darkVar("bg");
  assert.ok(bg, "深色 --bg 存在");
  for (const [name, min] of [["text", 7], ["text2", 5], ["text3", 4.5], ["title", 9]]) {
    const v = darkVar(name);
    assert.ok(v, `深色 --${name} 存在`);
    const r = ratio(v, bg);
    assert.ok(r >= min, `--${name}(${v}) 对 --bg(${bg}) 对比度 ${r.toFixed(2)} < ${min}`);
  }
});

test("dark: 字重/字距/行高/抗锯齿四件套都在", () => {
  assert.match(css, /html\[data-theme="dark"\] body \{[^}]*font-weight: 450/,
    "深色正文用 450 字重(雅黑无级变字重时落到 500,笔画更实)");
  assert.match(css, /html\[data-theme="dark"\] body \{[^}]*-webkit-font-smoothing: antialiased/,
    "深色开抗锯齿,细笔画不发毛");
  assert.match(css, /html\[data-theme="dark"\] \.m-text,[^}]*letter-spacing: \.012em/,
    "深色中文加一点字距,缓解拥挤");
  const m = dark.match(/--lh-text:\s*([\d.]+)/);
  assert.ok(m && parseFloat(m[1]) >= 1.8, "深色行高 >= 1.8");
});

test("dark: 标题不许带负字距(中文挤在一起)", () => {
  assert.match(css, /html\[data-theme="dark"\] \.md h1,[\s\S]*?letter-spacing: 0;/,
    "深色下标题/品牌字的负字距要归零");
});