// Tests internal/server/ui/markdown.js in Node with a minimal DOM shim.
// Run by TestMarkdownRenderer: node markdown_test.js ../ui/markdown.js
const fs = require("fs");
class Node_ {
  constructor(tag) { this.tag = tag; this.children = []; this.attrs = {}; this.className = ""; }
  appendChild(c) { this.children.push(c); return c; }
  setAttribute(k, v) { this.attrs[k] = v; }
  set textContent(t) { this.children = [new Text_(t)]; }
}
class Text_ { constructor(t) { this.text = t; } }
global.document = {
  createElement: (t) => new Node_(t),
  createTextNode: (t) => new Text_(t),
  createDocumentFragment: () => new Node_("#frag"),
};
eval(fs.readFileSync(process.argv[2], "utf8") + "\nglobal.Markdown = Markdown;");

// Serialize to a compact HTML-like string for assertions (escaping text).
const esc = (s) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
function ser(n) {
  if (n instanceof Text_) return esc(n.text);
  const inner = n.children.map(ser).join("");
  if (n.tag === "#frag") return inner;
  const attrs = Object.entries(n.attrs).map(([k, v]) => ` ${k}="${v}"`).join("") + (n.className ? ` class="${n.className}"` : "");
  return n.tag === "br" || n.tag === "hr" ? `<${n.tag}>` : `<${n.tag}${attrs}>${inner}</${n.tag}>`;
}
const md = (t) => ser(Markdown.render(t));

let failures = 0;
function check(name, input, want) {
  const got = md(input);
  if (got !== want) { failures++; console.log(`FAIL ${name}\n  got:  ${got}\n  want: ${want}`); }
  else console.log(`ok   ${name}`);
}

check("heading+para", "# Title\nSome *em* and **bold** text.", "<h1>Title</h1><p>Some <em>em</em> and <strong>bold</strong> text.</p>");
check("soft breaks", "line one\nline two", "<p>line one<br>line two</p>");
check("inline code", "Run `go test ./...` now", "<p>Run <code>go test ./...</code> now</p>");
check("fenced code", "```go\nfunc main() {\n\t<x>\n}\n```", '<pre><code class="language-go">func main() {\n\t&lt;x&gt;\n}</code></pre>');
check("unordered list", "- a\n- **b**\n- c", "<ul><li>a</li><li><strong>b</strong></li><li>c</li></ul>");
check("ordered list start", "3. three\n4. four", '<ol start="3"><li>three</li><li>four</li></ol>');
check("nested list", "- a\n  - a1\n  - a2\n- b", "<ul><li><p>a</p><ul><li>a1</li><li>a2</li></ul></li><li>b</li></ul>");
check("list then para", "- a\n- b\n\nAfter.", "<ul><li>a</li><li>b</li></ul><p>After.</p>");
check("blockquote", "> quoted *x*\n> more", "<blockquote><p>quoted <em>x</em><br>more</p></blockquote>");
check("rule", "a\n\n---\n\nb", "<p>a</p><hr><p>b</p>");
check("link", "See [docs](https://example.com/a?b=1).", '<p>See <a href="https://example.com/a?b=1" target="_blank" rel="noopener noreferrer">docs</a>.</p>');
check("autolink", "Go to https://example.com/x.", '<p>Go to <a href="https://example.com/x" target="_blank" rel="noopener noreferrer">https://example.com/x</a>.</p>');
check("table", "| a | b |\n|---|--:|\n| 1 | 2 |", '<div class="table"><table><thead><tr><th>a</th><th class="align-right">b</th></tr></thead><tbody><tr><td>1</td><td class="align-right">2</td></tr></tbody></table></div>');
check("strike", "~~old~~ new", "<p><del>old</del> new</p>");
check("snake_case untouched", "use my_var_name here", "<p>use my_var_name here</p>");
check("escape", "\\*not em\\*", "<p>*not em*</p>");

// Safety
check("script stays text", "<script>alert(1)</script> **x**", "<p>&lt;script&gt;alert(1)&lt;/script&gt; <strong>x</strong></p>");
check("javascript: link rejected", "[click](javascript:alert(1))", "<p>click)</p>");
check("data: link rejected", "[x](data:text/html,hi)", "<p>x</p>");
check("image becomes link", "![logo](https://e.com/l.png)", '<p><a href="https://e.com/l.png" target="_blank" rel="noopener noreferrer">logo</a></p>');
check("unclosed fence while streaming", "```\npartial", "<pre><code>partial</code></pre>");

const detect = [
  ["plain sentence", "DONE", false],
  ["plain multi-line", "Line one\nLine two", false],
  ["bullets", "Here:\n- one\n- two", true],
  ["heading", "## Plan", true],
  ["bold", "This is **important**", true],
  ["code", "Use `make test`", true],
  ["table", "| a | b |\n|---|---|", true],
];
for (const [name, t, want] of detect) {
  const got = Markdown.looksLikeMarkdown(t);
  if (got !== want) { failures++; console.log(`FAIL detect ${name}: got ${got}`); } else console.log(`ok   detect ${name}`);
}
process.exit(failures ? 1 : 0);
