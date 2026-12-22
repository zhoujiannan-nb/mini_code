import { h } from "preact";
import htm from "htm";

import { useStore, setState } from "../../lib/store.js";

const html = htm.bind(h);

export function PluginLogsModal() {
  const logs = useStore((s) => s.pluginLogs);
  if (!logs) return null;
  return html`<div class="modal-mask open" id="pl-log-mask"
    onClick=${(e) => { if (e.target.id === "pl-log-mask") setState({ pluginLogs: null }); }}>
    <div class="modal modal-620">
      <div class="set-head">
        <h2 id="pl-log-title">日志</h2>
        <button class="set-close" id="pl-log-close" aria-label="关闭"
          onClick=${() => setState({ pluginLogs: null })}>✕</button>
      </div>
      <pre class="pl-log" id="pl-log-body">${(logs.lines || []).length
        ? logs.lines.join("\n")
        : "(还没有输出)"}</pre>
    </div>
  </div>`;
}
