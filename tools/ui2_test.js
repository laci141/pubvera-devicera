// UI 2 static test: signal card layout, charts, device columns, stacked cards.
//
// Run: node tools/ui2_test.js
// Set UI2_HTML=<path> to check another copy (used for mutation runs).
//
// Reads web/index.html and asserts: the trust line lives in the Methodology
// body, evBars takes a fixed max (Severity vs Peers on 0..1), the problems
// card has no font-size scaling, fmtShort and the partial current-year bar
// exist, the trend has a "View as table" disclosure, the column picker and its
// storage key exist, the device wrap has no 70vh inner scroll, a 768px block
// labels stacked cells with attr(data-label), extra chips fold behind
// chip-extra, buildCategoryChips is byte-identical to git HEAD, and there are
// no inline handlers or style attributes.
"use strict";
const fs = require("fs");
const path = require("path");
const { execFileSync } = require("child_process");

const root = path.join(__dirname, "..");
const file = process.env.UI2_HTML || path.join(root, "web", "index.html");
const html = fs.readFileSync(file, "utf8").replace(/\r/g, "");

let failed = 0;
function check(label, ok) {
  if (!ok) failed++;
  console.log((ok ? "PASS" : "FAIL") + "  " + label);
}

// A function from "function NAME(" to the first line that is exactly "  }".
function fn(src, name) {
  const start = src.indexOf("function " + name + "(");
  if (start < 0) return "";
  const end = src.indexOf("\n  }\n", start);
  return end < 0 ? "" : src.slice(start, end + 4);
}

const styleM = html.match(/<style\b[^>]*>([\s\S]*?)<\/style>/i);
const css = styleM ? styleM[1] : "";
check("0 a <style> block exists", css !== "");

// 1 trust line: created inside the Methodology disclosure body, not at the card top.
const sig = fn(html, "signalCard");
const topPart = sig.split("disclosure('Methodology")[0];
const methPart = sig.split("disclosure('Methodology")[1] || "";
check("1 signalCard exists", sig !== "");
check("1 no trust-meta before the Methodology disclosure", !/trust-meta/.test(topPart));
check("1 trust-meta appended to the Methodology body (holder)", /trust-meta[\s\S]*?holder\.appendChild\(trust\)/.test(methPart));

// 2 evBars accepts a fixed max; Severity vs Peers uses it with 1.
const ev = fn(html, "evBars");
check("2 evBars(rows, fixedMax) uses fixedMax", /function evBars\(rows, fixedMax\)/.test(ev) && /max = fixedMax/.test(ev));
const pr = fn(html, "parseReasoning");
const peer = (pr.split("case 'PEER_SEVERITY_DELTA':")[1] || "").split("case '")[0];
check("2 PEER_SEVERITY_DELTA draws evBars(..., 1)", /return evBars\(\[[\s\S]*\], 1\);/.test(peer));
check("2 no scale-band left", !/scale-band|sb-marker|sb-lab/.test(html));

// 3 problems: no font-size scaling.
const prob = fn(html, "problemsCard");
check("3 problemsCard exists", prob !== "");
check("3 no fontSize in problemsCard", !/fontSize/.test(prob));
check("3 problems sorted by count descending", /sort\(function \(a, b\) \{ return \(b\.count/.test(prob));

// 4 trend: fmtShort, partial current year, table view, PADB 2.
check("4 function fmtShort exists", fn(html, "fmtShort") !== "");
const trend = fn(html, "trendCard");
check("4 trendCard sets class partial", /'class', 'partial'/.test(trend));
check("4 .trend-svg rect.partial styled", /\.trend-svg rect\.partial\s*\{/.test(css));
check("4 details.chart-table with \"View as table\"", /'chart-table'/.test(trend) && /View as table/.test(trend));
check("4 PADB = 2", /PADB = 2\b/.test(trend));

// 5 column picker + storage key.
check("5 col-picker present", /'col-picker'/.test(html) && /\.col-picker\b/.test(css));
check("5 devicera.cols storage key", /'devicera\.cols'/.test(html));

// 6 no 70vh inner scroll on .dev-table-wrap.
const wrapRules = (css.match(/\.dev-table-wrap\s*\{[^}]*\}/g) || []).join("\n");
check("6 .dev-table-wrap has no max-height: 70vh", !/max-height:\s*70vh/.test(wrapRules));
check("6 .dev-table-wrap has no vertical overflow", !/overflow(-y)?:\s*auto/.test(wrapRules.replace(/overflow-x:\s*auto/g, "")));

// 7 a max-width 768px block with attr(data-label).
const blocks768 = css.split("@media (max-width: 768px)").slice(1).map(function (b) { return b.split("\n  }\n")[0]; });
check("7 a 768px block uses attr(data-label)", blocks768.some(function (b) { return /content:\s*attr\(data-label\)/.test(b); }));
check("7 fillTable sets data-label", /setAttribute\('data-label'/.test(html));

// 8 chip-extra.
check("8 chip-extra class set and styled", /'chip-extra'/.test(html) && /\.chip-extra/.test(css));

// 9 buildCategoryChips identical to git HEAD.
let headHtml = "";
try {
  headHtml = execFileSync("git", ["-C", root, "show", "HEAD:web/index.html"], { encoding: "utf8", maxBuffer: 1 << 26 }).replace(/\r/g, "");
} catch (e) { /* no git: fails below */ }
const chipsNow = fn(html, "buildCategoryChips");
check("9 buildCategoryChips identical to git HEAD", chipsNow !== "" && chipsNow === fn(headHtml, "buildCategoryChips"));

// 10/11 no inline handlers, no style attributes.
const handlers = (html.match(/ on[a-z]*=/g) || []).length;
check("10 ' on[a-z]*=' count 0 (found " + handlers + ")", handlers === 0);
const styles = (html.match(/style="/g) || []).length;
check("11 style=\" count 0 (found " + styles + ")", styles === 0);

if (failed) {
  console.log(failed + " check(s) failed");
  process.exit(1);
}
console.log("all checks passed");
