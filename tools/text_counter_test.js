// Static + behaviour checks for the live "N / 500" search-box counter.
// Reads web/index.html, or the HTML file given as the first argument (mutation run).
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");

const file = process.argv[2] || path.join(__dirname, "..", "web", "index.html");
const html = fs.readFileSync(file, "utf8").replace(/\r\n/g, "\n");
const go = fs.readFileSync(path.join(__dirname, "..", "internal", "cli", "textlimit.go"), "utf8").replace(/\r\n/g, "\n");
const serveGo = fs.readFileSync(path.join(__dirname, "..", "internal", "cli", "serve.go"), "utf8").replace(/\r\n/g, "\n");

let ran = 0, failed = 0;
function check(label, ok) {
  ran++;
  if (!ok) failed++;
  console.log((ok ? "PASS  " : "FAIL  ") + label);
}
const count = (re) => (html.match(re) || []).length;

// T1 markup
check("T1 input has maxlength=\"500\"", /<input type="text" id="device-input" maxlength="500"/.test(html));
check("T1 one counter div", count(/<div class="text-counter" id="device-counter" aria-live="polite"><\/div>/g) === 1);
check("T1 no other maxlength in the page", count(/maxlength=/g) === 1);
check("T1 counter sits inside the search panel, after the input", /id="device-input"[^]*?<div class="text-counter" id="device-counter"[^]*?<\/div>\s*<\/div>\s*<\/section>/.test(html));

// T2 CSS (theme variables, so light and dark both read well)
const css = html.slice(html.indexOf("<style"), html.indexOf("</style>")).replace(/\s+/g, " ");
check("T2 base: muted ink, own row (flex-basis 100%)", /\.text-counter\.text-counter \{[^}]*flex: 1 1 100%;[^}]*color: var\(--ink-3\)/.test(css));
check("T2 warn colour is var(--warn)", /\.text-counter\.is-warn \{ color: var\(--warn\); \}/.test(css));
check("T2 over colour is var(--crit)", /\.text-counter\.is-over \{ color: var\(--crit\); \}/.test(css));
check("T2 no inline style on the counter", !/id="device-counter"[^>]*style=/.test(html));

// T3 limits agree with the server
const goMax = /const maxTextRunes = (\d+)/.exec(go);
const jsMax = /var TEXT_MAX = (\d+), TEXT_WARN = (\d+);/.exec(html);
check("T3 Go maxTextRunes is 500", !!goMax && goMax[1] === "500");
check("T3 TEXT_MAX is 500 and TEXT_WARN is 450", !!jsMax && jsMax[1] === "500" && jsMax[2] === "450");
check("T3 JS TEXT_MAX equals Go maxTextRunes", !!jsMax && !!goMax && jsMax[1] === goMax[1]);
check("T3 Go error text says 500 like the page", /is too long \(max 500 characters\)/.test(go));

// T4 behaviour of updateTextCounter in a tiny fake DOM
const m = /var TEXT_MAX = [^]*?function updateTextCounter\(\) \{[^]*?\n  \}\n/.exec(html);
check("T4 updateTextCounter found", !!m);
if (m) {
  const cls = new Set();
  const sandbox = {
    input: { value: "" },
    deviceCounter: { textContent: "", classList: { toggle: (c, on) => (on ? cls.add(c) : cls.delete(c)) } },
  };
  vm.createContext(sandbox);
  vm.runInContext(m[0] + "\nthis.update = updateTextCounter;", sandbox);
  const probe = (v) => { sandbox.input.value = v; sandbox.update(); return sandbox.deviceCounter; };
  let c = probe("");
  check("T4 empty -> '0 / 500', muted", c.textContent === "0 / 500" && !cls.has("is-warn") && !cls.has("is-over"));
  c = probe("a".repeat(449));
  check("T4 449 -> muted", c.textContent === "449 / 500" && !cls.has("is-warn"));
  c = probe("a".repeat(450));
  check("T4 450 -> warn", c.textContent === "450 / 500" && cls.has("is-warn") && !cls.has("is-over"));
  c = probe("a".repeat(500));
  check("T4 500 -> warn, not over", cls.has("is-warn") && !cls.has("is-over"));
  c = probe("a".repeat(501));
  check("T4 501 -> over", c.textContent === "501 / 500" && cls.has("is-over"));
  c = probe("a".repeat(100));
  check("T4 back to 100 clears warn and over", !cls.has("is-warn") && !cls.has("is-over"));
  c = probe("😀".repeat(300));
  check("T4 emoji counted as characters (300, not 600)", c.textContent === "300 / 500");
}

// T5 wiring
check("T5 input listener", /input\.addEventListener\('input', updateTextCounter\);/.test(html));
check("T5 initial refresh", /input\.addEventListener\('input', updateTextCounter\);\n  updateTextCounter\(\);/.test(html));
check("T5 example chip refreshes the counter", /input\.value = btn\.getAttribute\('data-example'\) \|\| '';\s*updateTextCounter\(\);\s*doSearch\(\);/.test(html));

// T6 the middleware is actually in the handler chain
check("T6 NewServeHandler wraps the mux with withTextLimit", /return withLogging\(withRecovery\(withGzip\(withTextLimit\(mux\)\)\)\)/.test(serveGo));
check("T6 the middleware checks device, a and b", /textLimitParams = \[\]string\{"device", "a", "b"\}/.test(go));

console.log("\n" + (ran - failed) + "/" + ran + " passed");
process.exit(failed ? 1 : 0);
