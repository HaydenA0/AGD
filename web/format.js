"use strict";

// How numbers look, in all parts of the page.
const number = (n) => n.toLocaleString("en-US");
const many = (n, word) => `${number(n)} ${word}${n === 1 ? "" : "s"}`;
const formatBytes = (n) => n < 1000 ? many(n, "byte") : n < 1e6 ? `${(n / 1e3).toPrecision(3)} KB` : n < 1e9 ? `${(n / 1e6).toPrecision(3)} MB` : `${number(Math.round(n / 1e8) / 10)} GB`;

// 1,234,567 as 1.2 million, for what is only estimated.
const formatCount = (n) => n >= 1e9 ? `${(n / 1e9).toPrecision(2)} billion` : n >= 1e6 ? `${n >= 1e8 ? Math.round(n / 1e6) : (n / 1e6).toPrecision(2)} million` : n >= 1e4 ? `${number(Math.round(n / 1000))} thousand` : number(Math.round(n));
// Small parts must not become 0%, nor almost all of them 100%.
const formatPart = (part) => part > 0 && part < 0.01 ? "<1%" : part < 1 && part > 0.99 ? ">99%" : `${Math.round(100 * part)}%`;
const formatReturned = (r) => r.certain ? `returned ${r.value} ${formatPart(r.count / r.of)}` : `returned ${r.value} early ${formatPart(r.count / r.of)}`;

// What threads waited for, as the server names it.
const waitingFor = (waits) => waits.for === "a pause" ? "sleeping" : `waiting for ${waits.for}`;
// A function and a line in it. A thread can begin with a closure, without a name.
const placeOf = ({ path, name, at }) => name ? `${name}() at ${path}:${at}` : `${path}:${at}`;

// Only the average of many runs is exact enough for microseconds.
function formatMs(ms, average) {
  const us = ms * 1000;
  return ms >= 10000 ? `${(ms / 1000).toFixed(1)} s` : ms >= 1000 ? `${(ms / 1000).toFixed(2)} s`
    : ms >= 10 || !average ? `${Math.round(ms)} ms` : us >= 10 ? `${Math.round(us)} µs` : us >= 0.1 ? `${us.toFixed(1)} µs` : "<0.1 µs";
}

function formatEach(ms) {
  const ns = ms * 1e6;
  return ns >= 1e9 ? `${(ns / 1e9).toPrecision(3)} s` : ns >= 1e6 ? `${(ns / 1e6).toPrecision(3)} ms` : ns >= 1000 ? `${(ns / 1000).toPrecision(3)} µs` : `${ns >= 10 ? Math.round(ns) : ns.toFixed(1)} ns`;
}
