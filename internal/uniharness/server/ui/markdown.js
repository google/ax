"use strict";

// A small, safe Markdown renderer for agent messages. It builds DOM nodes
// directly: text is only ever inserted with createTextNode/textContent and
// link targets are restricted to http(s) and mailto, so agent output can't
// inject markup or scripts.
//
// Supported: headings, paragraphs, line breaks, bold, italic,
// strikethrough, inline code, fenced code blocks, links, autolinks,
// ordered/unordered (nested) lists, blockquotes, tables and rules.
const Markdown = (() => {
  const SAFE_URL = /^(https?:\/\/|mailto:)/i;
  const LIST_ITEM = /^(\s*)([-*+]|\d{1,9}[.)])\s+(.*)$/;
  const FENCE = /^\s{0,3}(```+|~~~+)\s*([\w+#.-]*)\s*$/;
  const HEADING = /^\s{0,3}(#{1,6})\s+(.*?)\s*#*\s*$/;
  const RULE = /^\s{0,3}([-*_])(\s*\1){2,}\s*$/;
  const QUOTE = /^\s{0,3}>\s?(.*)$/;
  const TABLE_SEP = /^\s*\|?\s*:?-{2,}:?\s*(\|\s*:?-{2,}:?\s*)+\|?\s*$/;

  // looksLikeMarkdown reports whether text uses Markdown syntax worth
  // rendering; plain replies keep their exact formatting.
  function looksLikeMarkdown(text) {
    return /(^|\n)\s{0,3}(#{1,6}\s|[-*+]\s+\S|\d{1,9}[.)]\s+\S|>\s|```|~~~)/.test(text) ||
      /\*\*\S[\s\S]*?\*\*|__\S[\s\S]*?__|`[^`\n]+`|\[[^\]\n]+\]\([^)\s]+\)|~~\S[\s\S]*?~~/.test(text) ||
      /(^|\n)\s*\|.*\|\s*\n\s*\|?\s*:?-{2,}/.test(text);
  }

  function render(text) {
    const frag = document.createDocumentFragment();
    blocks(text.replace(/\r\n?/g, "\n").split("\n"), frag);
    return frag;
  }

  function node(tag, parent, text) {
    const e = document.createElement(tag);
    if (text !== undefined) e.textContent = text;
    if (parent) parent.appendChild(e);
    return e;
  }

  function indentOf(line) {
    return line.match(/^\s*/)[0].replace(/\t/g, "    ").length;
  }

  function isBlockStart(line, next) {
    return FENCE.test(line) || HEADING.test(line) || RULE.test(line) || QUOTE.test(line) ||
      LIST_ITEM.test(line) || (line.includes("|") && next !== undefined && TABLE_SEP.test(next));
  }

  // ---- blocks ---------------------------------------------------------------

  function blocks(lines, parent) {
    let i = 0;
    while (i < lines.length) {
      const line = lines[i];
      let m;

      if (!line.trim()) { i++; continue; }

      if ((m = line.match(FENCE))) {
        const fence = m[1];
        const body = [];
        i++;
        while (i < lines.length && !lines[i].trim().startsWith(fence)) body.push(lines[i++]);
        i++; // closing fence (or end of text while streaming)
        const pre = node("pre", parent);
        const code = node("code", pre, body.join("\n"));
        if (m[2]) code.className = `language-${m[2]}`;
        continue;
      }

      if ((m = line.match(HEADING))) {
        inline(m[2], node(`h${m[1].length}`, parent));
        i++;
        continue;
      }

      if (RULE.test(line) && !LIST_ITEM.test(line)) {
        node("hr", parent);
        i++;
        continue;
      }

      if (QUOTE.test(line)) {
        const body = [];
        while (i < lines.length && (m = lines[i].match(QUOTE))) { body.push(m[1]); i++; }
        blocks(body, node("blockquote", parent));
        continue;
      }

      if (line.includes("|") && i + 1 < lines.length && TABLE_SEP.test(lines[i + 1])) {
        i = table(lines, i, parent);
        continue;
      }

      if (LIST_ITEM.test(line)) {
        i = list(lines, i, parent);
        continue;
      }

      // Paragraph: consecutive lines until a blank line or another block.
      const body = [line];
      i++;
      while (i < lines.length && lines[i].trim() && !isBlockStart(lines[i], lines[i + 1])) body.push(lines[i++]);
      inline(body.map((l) => l.trim()).join("\n"), node("p", parent));
    }
  }

  function list(lines, i, parent) {
    const first = lines[i].match(LIST_ITEM);
    const indent = indentOf(first[1]);
    const ordered = /\d/.test(first[2]);
    const listEl = node(ordered ? "ol" : "ul", parent);
    if (ordered && parseInt(first[2], 10) !== 1) listEl.setAttribute("start", String(parseInt(first[2], 10)));

    while (i < lines.length) {
      const m = lines[i].match(LIST_ITEM);
      if (!m || indentOf(m[1]) !== indent || /\d/.test(m[2]) !== ordered) break;
      const content = [m[3]];
      const childIndent = indent + m[2].length + 1;
      i++;
      // Continuation lines are indented past the marker; blank lines are
      // kept when the item continues after them.
      while (i < lines.length) {
        const l = lines[i];
        if (!l.trim()) {
          let j = i + 1;
          while (j < lines.length && !lines[j].trim()) j++;
          if (j < lines.length && indentOf(lines[j]) >= childIndent) {
            for (; i < j; i++) content.push("");
            continue;
          }
          break;
        }
        if (indentOf(l) <= indent) break;
        content.push(l.replace(/^\s+/, (s) => " ".repeat(Math.max(0, s.replace(/\t/g, "    ").length - childIndent))));
        i++;
      }
      const li = node("li", listEl);
      if (content.length === 1) inline(content[0], li);
      else if (content.every((c) => c.trim()) && !content.slice(1).some((c, k) => isBlockStart(c, content[k + 2]))) {
        inline(content.map((c) => c.trim()).join("\n"), li);
      } else blocks(content, li);
    }
    // Skip blank lines between this list and what follows.
    return i;
  }

  function table(lines, i, parent) {
    const cells = (line) => line.trim().replace(/^\|/, "").replace(/\|$/, "").split(/(?<!\\)\|/).map((c) => c.trim().replace(/\\\|/g, "|"));
    const aligns = cells(lines[i + 1]).map((c) => (c.startsWith(":") && c.endsWith(":") ? "center" : c.endsWith(":") ? "right" : ""));
    const wrap = node("div", parent);
    wrap.className = "table";
    const tableEl = node("table", wrap);
    const headRow = node("tr", node("thead", tableEl));
    cells(lines[i]).forEach((c, k) => {
      const th = node("th", headRow);
      if (aligns[k]) th.className = `align-${aligns[k]}`;
      inline(c, th);
    });
    const tbody = node("tbody", tableEl);
    i += 2;
    while (i < lines.length && lines[i].includes("|") && lines[i].trim()) {
      const row = node("tr", tbody);
      cells(lines[i]).forEach((c, k) => {
        const td = node("td", row);
        if (aligns[k]) td.className = `align-${aligns[k]}`;
        inline(c, td);
      });
      i++;
    }
    return i;
  }

  // ---- inline ---------------------------------------------------------------

  function link(parent, label, url) {
    if (!SAFE_URL.test(url)) {
      parent.appendChild(document.createTextNode(label));
      return;
    }
    const a = node("a", parent);
    a.setAttribute("href", url);
    a.setAttribute("target", "_blank");
    a.setAttribute("rel", "noopener noreferrer");
    inline(label, a, true);
  }

  // inline renders inline Markdown into parent. inLink is set inside a link
  // label, where links must not nest (an autolink's label is itself a URL).
  function inline(text, parent, inLink) {
    let buf = "";
    let i = 0;
    const flush = () => {
      if (buf) parent.appendChild(document.createTextNode(buf));
      buf = "";
    };
    const wordBefore = () => i > 0 && /\w/.test(text[i - 1]);

    while (i < text.length) {
      const c = text[i];
      const rest = text.slice(i);
      let m;

      if (c === "\\" && /[\\`*_{}[\]()#+\-.!~|>]/.test(text[i + 1] || "")) {
        buf += text[i + 1];
        i += 2;
        continue;
      }
      if (c === "\n") {
        flush();
        node("br", parent);
        i++;
        continue;
      }
      if (c === "`" && (m = rest.match(/^(`+)([\s\S]*?[^`])\1(?!`)/))) {
        flush();
        node("code", parent, m[2].replace(/^ (.*) $/, "$1"));
        i += m[0].length;
        continue;
      }
      if ((c === "*" || c === "_") && (m = rest.match(c === "*" ? /^\*\*(?=\S)([\s\S]*?\S)\*\*/ : /^__(?=\S)([\s\S]*?\S)__(?!\w)/)) && (c === "*" || !wordBefore())) {
        flush();
        inline(m[1], node("strong", parent), inLink);
        i += m[0].length;
        continue;
      }
      if (c === "~" && (m = rest.match(/^~~(?=\S)([\s\S]*?\S)~~/))) {
        flush();
        inline(m[1], node("del", parent), inLink);
        i += m[0].length;
        continue;
      }
      if ((c === "*" || c === "_") && (m = rest.match(c === "*" ? /^\*(?=[^\s*])([\s\S]*?[^\s*])\*(?!\*)/ : /^_(?=[^\s_])([\s\S]*?[^\s_])_(?!\w)/)) && (c === "*" || !wordBefore())) {
        flush();
        inline(m[1], node("em", parent), inLink);
        i += m[0].length;
        continue;
      }
      if (!inLink && (c === "[" || (c === "!" && text[i + 1] === "[")) && (m = rest.match(/^!?\[([^\]]*)\]\(\s*<?([^\s)>]+)>?(?:\s+"[^"]*")?\s*\)/))) {
        flush();
        // Images are shown as links: the page only loads its own resources.
        link(parent, m[1] || m[2], m[2]);
        i += m[0].length;
        continue;
      }
      if (!inLink && c === "h" && !wordBefore() && (m = rest.match(/^https?:\/\/[^\s<>]*[^\s<>.,;:!?'")\]]/))) {
        flush();
        link(parent, m[0], m[0]);
        i += m[0].length;
        continue;
      }
      buf += c;
      i++;
    }
    flush();
  }

  return { looksLikeMarkdown, render };
})();
