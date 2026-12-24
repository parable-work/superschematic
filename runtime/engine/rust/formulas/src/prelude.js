// Run once in a new engine, before any source. It takes away what would
// let a source build code from text or read anything but its inputs, and
// freezes every object reachable from the global object, so a source can
// keep nothing between calls. It gives back the one function the host
// calls, whose answer is a letter and a text: "v" and a value's JSON, "r"
// and why a value is none a field holds, "c" and why a source is no
// formula, "t" and what was thrown, or "m" when the heap ran out.
(() => {
  "use strict";
  const said = (thrown) => {
    let text;
    try {
      if ((typeof thrown !== "object" && typeof thrown !== "function") || thrown === null) text = String(thrown);
      else if (thrown instanceof InternalError && thrown.message === "out of memory") return "m";
      else text = String(thrown.name) + ": " + String(thrown.message);
    } catch {
      text = "what it threw gives no text";
    }
    if (text.length > 2000) text = text.slice(0, 1999) + "\u2026";
    return "t" + text.toWellFormed().replaceAll("\0", "\ufffd");
  };
  const run = (fn, json) => {
    const value = fn(JSON.parse(json));
    if (value === undefined || value === null) return "vnull";
    const kind = typeof value;
    if (kind === "number" && !Number.isFinite(value)) return "rthe function gave " + String(value) + ", which is no number a field holds";
    if (kind === "function" || kind === "symbol" || kind === "bigint") return "rthe function gave a " + kind + ", which no field holds";
    if (kind === "object" && typeof value.then === "function") return "rthe function gave a promise: a formula gives its value at once";
    const text = JSON.stringify(value);
    if (text === undefined) return "rthe function gave a value JSON does not write";
    // JSON.stringify writes a surrogate as an escape only when it stands
    // alone. No database's text holds one, nor U+0000.
    if (text.includes("\\u") && /(?:^|[^\\])(?:\\\\)*\\u(?:0000|d[89a-f])/.test(text)) return "rthe function gave a text with a character no field holds (U+0000, or half of a surrogate pair)";
    return "v" + text;
  };
  const call = (what, given, json) => {
    try {
      if (what === "thrown") return said(given);
      if (typeof given !== "function") {
        const kind = given === null ? "null" : typeof given;
        return "cthe source is " + (kind === "undefined" || kind === "null" ? kind : (kind === "object" ? "an " : "a ") + kind) + ", and a formula's source is one function of its inputs";
      }
      return what === "check" ? "v" : run(given, json);
    } catch (thrown) {
      return said(thrown);
    }
  };
  const none = function () { throw new TypeError("a formula builds no code from text"); };
  for (const fn of [function () {}, async function () {}, function* () {}, async function* () {}]) {
    Object.defineProperty(Object.getPrototypeOf(fn), "constructor", { value: none });
  }
  globalThis.Function = none;
  delete globalThis.eval;
  delete globalThis.queueMicrotask;
  delete Math.random;
  const seen = new Set();
  const harden = (value) => {
    if ((typeof value !== "object" && typeof value !== "function") || value === null || seen.has(value)) return;
    seen.add(value);
    Object.freeze(value);
    harden(Object.getPrototypeOf(value));
    for (const key of Reflect.ownKeys(value)) {
      const property = Object.getOwnPropertyDescriptor(value, key);
      if ("value" in property) harden(property.value);
      else { harden(property.get); harden(property.set); }
    }
  };
  harden(globalThis);
  harden(call);
  return call;
})()
