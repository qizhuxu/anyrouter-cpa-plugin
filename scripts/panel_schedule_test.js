#!/usr/bin/env node
/**
 * Behavioural test for the panel's action handlers.
 *
 * The panel is one self-contained script, so its code is exercised here in Node
 * with a small DOM/fetch stub. The regression it locks down: a rejected request
 * whose reason was undefined used to throw inside the error handler, which left
 * the save button disabled forever and hid the failure from the operator.
 *
 * Usage:
 *   node scripts/panel_schedule_test.js                     # source in this repo
 *   node scripts/panel_schedule_test.js --from-html page.html
 *   node scripts/panel_schedule_test.js --from-url http://127.0.0.1:8319/v0/resource/plugins/anyrouter/panel
 */
"use strict";

const fs = require("fs");
const path = require("path");
const vm = require("vm");

function fail(message) {
  console.error("panel action test FAILED: " + message);
  process.exit(1);
}

function parseArgs(argv) {
  const args = { fromFile: path.join(__dirname, "..", "panel_script.go"), fromHtml: "", fromUrl: "" };
  for (let index = 0; index < argv.length; index += 1) {
    const flag = argv[index];
    if (flag === "--from-html") { args.fromHtml = argv[++index] || ""; }
    else if (flag === "--from-url") { args.fromUrl = argv[++index] || ""; }
    else if (flag === "--from-file") { args.fromFile = argv[++index] || ""; }
    else { fail("unknown argument " + flag); }
  }
  return args;
}

// extractScript returns the panel script: the Go string literal, or the last
// <script> block of a served panel page.
async function extractScript(args) {
  if (args.fromUrl) {
    const response = await fetch(args.fromUrl);
    if (!response.ok) { fail("fetch panel: HTTP " + response.status); }
    return lastScriptBlock(await response.text());
  }
  if (args.fromHtml) {
    return lastScriptBlock(fs.readFileSync(args.fromHtml, "utf8"));
  }
  const source = fs.readFileSync(args.fromFile, "utf8");
  const start = source.indexOf("const panelJS = `");
  if (start < 0) { fail("panelJS literal not found in " + args.fromFile); }
  const bodyStart = start + "const panelJS = `".length;
  const end = source.indexOf("`", bodyStart);
  if (end < 0) { fail("unterminated panelJS literal"); }
  return source.slice(bodyStart, end);
}

function lastScriptBlock(html) {
  const blocks = [...html.matchAll(/<script[^>]*>([\s\S]*?)<\/script>/gi)].map((match) => match[1]);
  if (blocks.length === 0) { fail("no <script> block in the panel page"); }
  return blocks[blocks.length - 1];
}

// instrument exposes the IIFE's internals by injecting one line before it ends.
function instrument(script) {
  const marker = "})();";
  const index = script.lastIndexOf(marker);
  if (index < 0) { fail("panel script does not end with the expected IIFE close"); }
  const exports = 'globalThis.__panel = { saveSchedule: saveSchedule, errorText: errorText, noteResult: noteResult, releaseButtons: releaseButtons, state: state };';
  return script.slice(0, index) + exports + "\n" + script.slice(index);
}

function makeElement(id) {
  const element = {
    id,
    value: "",
    checked: false,
    disabled: false,
    className: "",
    style: {},
    dataset: {},
    textContent: "",
    children: [],
    attributes: {},
    appendChild(child) { this.children.push(child); return child; },
    removeChild() {},
    replaceChildren() { this.children = []; },
    setAttribute(name, value) { this.attributes[name] = String(value); },
    removeAttribute(name) { delete this.attributes[name]; },
    getAttribute(name) { return this.attributes[name] === undefined ? null : this.attributes[name]; },
    addEventListener() {},
    removeEventListener() {},
    focus() { this.focused = true; },
    blur() {},
    click() {},
    contains() { return false; },
    querySelector() { return makeElement(id + ">child"); },
    querySelectorAll() { return []; },
    classList: { add() {}, remove() {}, toggle() {}, contains() { return false; } },
  };
  return element;
}

function installDom() {
  const elements = new Map();
  const document = {
    readyState: "loading", // keeps boot() from running: the IIFE only defines functions
    addEventListener() {},
    removeEventListener() {},
    getElementById(id) {
      if (!elements.has(id)) { elements.set(id, makeElement(id)); }
      return elements.get(id);
    },
    createElement(tag) { return makeElement(tag); },
    createTextNode(text) { return { textContent: text }; },
    body: makeElement("body"),
    documentElement: makeElement("html"),
  };
  const sandbox = {
    document,
    window: { addEventListener() {}, location: { href: "http://127.0.0.1/", hash: "" }, localStorage: null },
    navigator: { userAgent: "node" },
    location: document.location,
    localStorage: { getItem() { return null; }, setItem() {}, removeItem() {} },
    console,
    setTimeout,
    clearTimeout,
    AbortController,
    Promise,
    fetch: null,
  };
  sandbox.globalThis = sandbox;
  sandbox.window.document = document;
  return { sandbox, document };
}

// loadPanel evaluates the instrumented script in a fresh context.
function loadPanel(script) {
  const { sandbox, document } = installDom();
  const context = vm.createContext(sandbox);
  vm.runInContext(instrument(script), context, { filename: "panel.js" });
  const panel = sandbox.__panel;
  if (!panel || typeof panel.saveSchedule !== "function") {
    fail("panel internals were not exposed (instrumentation marker changed?)");
  }
  // The panel refuses API calls without a key; the banner also stays quiet until
  // the first successful load, so both are primed here.
  panel.state.key = "test-management-key";
  panel.state.loaded = true;
  return { panel, sandbox, document };
}

// stubFetch answers the panel's API calls. The handler receives the request path.
let REQUESTS = [];
function stubFetch(sandbox, handler) {
  REQUESTS = [];
  sandbox.fetch = function (url, options) {
    const request = { url: String(url), options: options || {} };
    REQUESTS.push(request.url);
    return new Promise((resolve, reject) => {
      let result;
      try {
        result = handler(request);
      } catch (error) {
        reject(error);
        return;
      }
      if (result && typeof result.then === "function") { result.then(resolve, reject); return; }
      if (result && result.reject) { reject(result.value); return; }
      resolve({
        ok: result.status >= 200 && result.status < 300,
        status: result.status,
        text: () => Promise.resolve(result.body === undefined ? "" : JSON.stringify(result.body)),
      });
    });
  };
}

function schedulePayload() {
  return {
    ok: true,
    schedule: {
      auto_checkin: true,
      checkin_time: "09:45",
      auto_refresh_balance: true,
      balance_refresh_minutes: 45,
      timezone: "Asia/Shanghai",
      next_checkin_at: "2026-10-26T09:45:00+08:00",
      source: "panel",
      state_file: "/tmp/state.json",
      state_file_error: "",
    },
  };
}

const cases = [];
function test(name, run) { cases.push({ name, run }); }

test("保存成功后按钮恢复可用，并在卡片内给出结果", async () => {
  const { panel, sandbox, document } = loadPanel(SCRIPT);
  stubFetch(sandbox, (request) => {
    if (request.url.indexOf("/schedule") >= 0) { return { status: 200, body: schedulePayload() }; }
    return { status: 200, body: { accounts: [], events: [], config: {}, count: 0 } };
  });
  document.getElementById("schedTime").value = "09:45";
  document.getElementById("schedMinutes").value = "45";
  document.getElementById("schedCheckin").checked = true;
  await panel.saveSchedule(false);
  const save = document.getElementById("schedSave");
  const reset = document.getElementById("schedReset");
  const result = document.getElementById("schedResult");
  if (save.disabled) {
    fail("save button stayed disabled after a successful save | inline=" + JSON.stringify(result.textContent)
      + " banner=" + JSON.stringify(document.getElementById("banner").children.length)
      + " requests=" + JSON.stringify(REQUESTS));
  }
  if (reset.disabled) { fail("reset button stayed disabled after a successful save"); }
  if (!/已保存/.test(result.textContent)) { fail("inline result did not report success: " + result.textContent); }
  if (result.className.indexOf("is-ok") < 0) { fail("inline result lacks the ok class: " + result.className); }
});

test("服务端拒绝时显示原因，按钮恢复可用", async () => {
  const { panel, sandbox, document } = loadPanel(SCRIPT);
  stubFetch(sandbox, (request) => {
    if (request.url.indexOf("/schedule") >= 0) {
      return { status: 400, body: { error: "invalid_request", message: "创建状态目录失败: mkdir /CLIProxyAPI: permission denied" } };
    }
    return { status: 200, body: {} };
  });
  document.getElementById("schedTime").value = "09:45";
  await panel.saveSchedule(false);
  const result = document.getElementById("schedResult");
  if (document.getElementById("schedSave").disabled) { fail("save button stayed disabled after a rejection"); }
  if (result.textContent.indexOf("permission denied") < 0) {
    fail("inline result did not carry the server reason: " + result.textContent);
  }
  if (result.className.indexOf("is-err") < 0) { fail("inline result lacks the error class: " + result.className); }
});

test("请求以 undefined 失败时按钮仍然恢复（此前的卡死场景）", async () => {
  const { panel, sandbox, document } = loadPanel(SCRIPT);
  stubFetch(sandbox, (request) => {
    if (request.url.indexOf("/schedule") >= 0) { return { reject: true, value: undefined }; }
    return { status: 200, body: {} };
  });
  document.getElementById("schedTime").value = "10:00";
  await panel.saveSchedule(false);
  const result = document.getElementById("schedResult");
  if (document.getElementById("schedSave").disabled) {
    fail("save button stayed disabled when the rejection carried no error object");
  }
  if (!result.textContent || result.className.indexOf("is-err") < 0) {
    fail("inline result did not report the failure: " + result.textContent);
  }
});

test("非法时间在本地拦下，不发请求也不禁用按钮", async () => {
  const { panel, sandbox, document } = loadPanel(SCRIPT);
  let calls = 0;
  stubFetch(sandbox, () => { calls += 1; return { status: 200, body: {} }; });
  document.getElementById("schedTime").value = "25:99";
  await panel.saveSchedule(false);
  if (calls !== 0) { fail("invalid time still hit the API"); }
  if (document.getElementById("schedSave").disabled) { fail("save button was disabled for an invalid value"); }
  if (!/HH:MM/.test(document.getElementById("status").textContent)) {
    // setStatus writes into the banner element; accept either banner or card text
    if (!/HH:MM/.test(document.getElementById("schedResult").textContent)) {
      fail("validation message was not shown");
    }
  }
});

test("脚本中调用的函数都有定义（setStatus 这类未定义引用会直接卡死按钮）", async () => {
  // Comments and string literals mention words like "roll (" or "B ("; strip them
  // so only real code is audited.
  const code = SCRIPT
    .replace(/\/\*[\s\S]*?\*\//g, " ")
    .replace(/(^|[^:\\])\/\/[^\n]*/g, "$1 ")
    .replace(/'(?:\\.|[^'\\])*'/g, "''")
    .replace(/"(?:\\.|[^"\\])*"/g, '""')
    // Regex literals in expression position, e.g. /\B(?=(\d{3})+(?!\d))/ in money().
    .replace(/(^|[=(,:[]\s*)\/(?:\\.|\[(?:\\.|[^\]\\])*\]|[^/\\\n])+\/[gimsuy]*/g, "$1 ");
  const defined = new Set();
  for (const match of code.matchAll(/function\s+([A-Za-z_$][\w$]*)/g)) { defined.add(match[1]); }
  for (const match of code.matchAll(/\b(?:var|let|const)\s+([^;\n]+)/g)) {
    for (const part of match[1].split(",")) {
      const name = part.trim().split(/[=\s;[\]}]/)[0];
      if (/^[A-Za-z_$][\w$]*$/.test(name)) { defined.add(name); }
    }
  }
  for (const match of code.matchAll(/function\s*[A-Za-z_$\w]*\s*\(([^)]*)\)/g)) {
    for (const part of match[1].split(",")) {
      const name = part.trim().split(/[=\s]/)[0];
      if (/^[A-Za-z_$][\w$]*$/.test(name)) { defined.add(name); }
    }
  }
  const globals = new Set([
    "document", "window", "globalThis", "console", "navigator", "location", "localStorage",
    "setTimeout", "clearTimeout", "setInterval", "clearInterval", "fetch", "Promise", "AbortController",
    "Error", "TypeError", "JSON", "Math", "Date", "Object", "Array", "String", "Number", "Boolean",
    "parseInt", "parseFloat", "isNaN", "isFinite", "encodeURIComponent", "decodeURIComponent", "RegExp", "Map", "Set", "URLSearchParams", "Intl", "PromiseRejectionEvent",
    "if", "for", "while", "switch", "catch", "function", "return", "typeof", "new", "delete", "void",
    "in", "of", "do", "else", "try", "finally", "throw", "case", "instanceof", "yield", "await", "async",
    "class", "super", "this", "null", "true", "false", "undefined", "NaN", "Infinity", "get", "set",
  ]);
  const called = new Set();
  for (const match of code.matchAll(/(?:^|[^.\w$])([A-Za-z_$][\w$]*)\s*\(/g)) { called.add(match[1]); }
  const missing = [...called].filter((name) => !defined.has(name) && !globals.has(name));
  if (missing.length) { fail("undefined function references: " + missing.join(", ")); }
});
test("errorText 对任何输入都给出可读文本", async () => {
  const { panel } = loadPanel(SCRIPT);
  const samples = [undefined, null, "", "boom", new Error("x"), 0, { message: "" }];
  for (const sample of samples) {
    const text = panel.errorText(sample, "兜底");
    if (typeof text !== "string" || text.length === 0) {
      fail("errorText returned nothing for " + String(sample));
    }
  }
});

let SCRIPT = "";

(async () => {
  const args = parseArgs(process.argv.slice(2));
  SCRIPT = await extractScript(args);
  let failures = 0;
  for (const item of cases) {
    try {
      await Promise.race([
        item.run(),
        new Promise((_, reject) => setTimeout(() => reject(new Error("case timed out (a promise never settled)")), 5000)),
      ]);
      console.log("  PASS " + item.name);
    } catch (error) {
      failures += 1;
      console.error("  FAIL " + item.name + " -> " + (error && error.message ? error.message : error));
    }
  }
  if (failures > 0) { fail(failures + " case(s) failed"); }
  console.log("panel action test passed (" + cases.length + " cases)");
})().catch((error) => fail(error && error.stack ? error.stack : String(error)));
