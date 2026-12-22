import { h } from "preact";
import htm from "htm";

const html = htm.bind(h);

const FLOW_MAX = 180;

export function flowText(value) {
  const text = String(value == null ? "" : value).replace(/\s+/g, " ").trim();
  if (!text) return "";
  return text.length > FLOW_MAX ? "…" + text.slice(-FLOW_MAX) : text;
}

export function FlowLine({ text, cls }) {
  const shown = flowText(text);
  if (!shown) return null;
  return html`<span class=${"flow-line " + (cls || "")} aria-hidden="true">
    <span class="flow-track">
      <span class="flow-seg">${shown}</span>
      <span class="flow-seg">${shown}</span>
    </span>
  </span>`;
}
