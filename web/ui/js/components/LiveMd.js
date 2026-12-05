import { h } from "preact";
import { useRef } from "preact/hooks";
import htm from "htm";

import { mdToHtml, mdLiveSplit } from "../lib/markdown.js";

const html = htm.bind(h);

export function LiveMdBody({ text, cls, boxRef, onWheel }) {
  const cache = useRef({ src: null, html: "" });
  const s = String(text || "");
  const { settled, tail } = mdLiveSplit(s);
  if (cache.current.src !== settled) {
    cache.current = { src: settled, html: settled ? mdToHtml(settled) : "" };
  }
  return html`<div class=${cls + " md md-live"} ref=${boxRef} onWheel=${onWheel}>
    <div dangerouslySetInnerHTML=${{ __html: cache.current.html }}></div>
    ${tail ? html`<div dangerouslySetInnerHTML=${{ __html: mdToHtml(tail) }}></div>` : null}
  </div>`;
}
