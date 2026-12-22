// 403 card texts: Pubvera is free, so no refusal may mention an upgrade, a
// plan or a paid tier.
//
// Run: node tools/free_plan_text_test.js
//
// Runs the real renderAuthError from web/index.html inside a node:vm context with a
// minimal document stub.
// A function that cannot be found is a FAIL.
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");
const src = fs.readFileSync(path.join(__dirname, "..", "web", "index.html"), "utf8").replace(/\r\n/g, "\n");

let ran = 0, failed = 0;
function check(label, ok, extra) {
  ran++;
  if (!ok) failed++;
  console.log((ok ? "PASS" : "FAIL") + "  " + label + (ok || extra === undefined ? "" : "  " + JSON.stringify(extra)));
}

function extractFunction(name) {
  const start = src.indexOf("function " + name + "(");
  if (start < 0) return "";
  const open = src.indexOf("{", start);
  let depth = 0;
  for (let i = open; i < src.length; i++) {
    if (src[i] === "{") depth++;
    else if (src[i] === "}" && --depth === 0) return src.slice(start, i + 1);
  }
  return "";
}

const parts = [extractFunction("resetsAtText"), extractFunction("renderAuthError")];
parts.forEach((p, i) => check("0 function " + i + " found", p !== ""));
if (parts.some(p => !p)) process.exit(1);

// Every text goes through textContent, so the stub only records it.
function el() {
  return { children: [], textContent: "", setAttribute() {}, addEventListener() {}, appendChild(c) { this.children.push(c); } };
}
function card(status, data) {
  const results = el();
  const ctx = { window: {}, document: { createElement: el }, results };
  vm.createContext(ctx);
  vm.runInContext(parts.join("\n") + "\nthis.render = renderAuthError; this.resets = resetsAtText;", ctx);
  ctx.render({ status, data });
  const [title, body] = results.children[0].children;
  return { title: title.textContent, body: body.textContent, resets: ctx.resets };
}

const RESET = "2026-12-23T00:00:00Z";
const DAILY = "You have used today's free analyses. The limit is shared by all Pubvera apps.";
const FALLBACK = "This request is not allowed for your account.";

const cases = {
  "daily_limit": { reason: "daily_limit", resets_at: RESET, message: "x" },
  "daily_limit without a reset time": { reason: "daily_limit" },
  "app_locked": { reason: "app_locked" },
  "lifetime_exhausted": { reason: "lifetime_exhausted", resets_at: RESET },
  "empty body": {},
  "body not JSON": null,
};
for (const [name, data] of Object.entries(cases)) {
  const c = card(403, data);
  const text = c.html || c.title + " " + c.body;
  check("a " + name + ": no upgrade, plan or paid", !/upgrad|\bplans?\b|\bpaid\b/i.test(text), text);
  const daily = name.startsWith("daily_limit");
  check("b " + name + ": heading", c.title === (daily ? "Daily limit reached" : "Not available"), c.title);
  const want = !daily ? FALLBACK : DAILY + (data.resets_at ? " Your quota resets on " + c.resets(RESET) + "." : "");
  check("c " + name + ": body", c.body === want, c.body);
}
check("d the server message is shown", card(403, { reason: "other", message: "Account suspended." }).body === "Account suspended.");
check("e the 503 text names no plan", !/\bplan\b/i.test(card(503, {}).body));

console.log("\n" + (ran - failed) + "/" + ran + " passed");
process.exit(failed ? 1 : 0);
