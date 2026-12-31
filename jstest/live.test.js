/* Behavioral tests for static/js/sb-live.js initTodos — the filter-fidelity sweep behind live
 * row insertion (#96): todo_created/todo_resurfaced frames insert rows OOB into #sb-todos-body
 * (stamped data-sb-live-row), and because the SSE stream is one broadcast the client drops an
 * inserted row that misses the viewer's active filter pill or arrives while a search is active,
 * and keeps the empty-state label in step with the row count.
 * Governing: SPEC-0015 REQ "Todos View And Drawer"; issue #96.
 */
"use strict";

const { test } = require("node:test");
const assert = require("node:assert/strict");
const { createDOM, loadModule, el } = require("./dom.js");

// todosPage builds the minimal Todos view: the stable panel, the filter pills (active = the
// given filter), the search input, the table body, and the empty-state label.
function todosPage(env, filter) {
  const d = env.document;
  const panel = el(d, "div", { id: "sb-todos-panel" });
  for (const key of ["all", "pending", "claimed", "done", "failed"]) {
    el(d, "a", {
      class: "sb-fpill" + (key === filter ? " sb-fpill--active" : ""),
      "data-sb-filter": key,
    }, panel);
  }
  const search = el(d, "input", { id: "sb-todos-search" }, panel);
  const body = el(d, "tbody", { id: "sb-todos-body" }, panel);
  const empty = el(d, "p", { "data-sb-todos-empty": "" }, panel);
  return { panel, search, body, empty };
}

// liveRow appends an SSE-inserted row (data-sb-live-row, as fragments/todos.html stamps it)
// whose state chip carries the given state.
function liveRow(env, body, id, state) {
  const row = el(env.document, "tr", { id: "sb-tr-" + id, "data-sb-live-row": "" }, body);
  el(env.document, "span", { "data-sb-state": state }, row);
  return row;
}

test("a live-inserted row matching the active filter stays, and the empty label hides", () => {
  const env = createDOM({});
  const page = todosPage(env, "pending");
  loadModule(env, "sb-live.js");
  liveRow(env, page.body, "td_1", "pending");
  env.flushObservers();
  assert.equal(page.body.children.length, 1, "matching row must survive the sweep");
  assert.equal(page.empty.hidden, true, "empty label hides once a row exists");
});

test("a live-inserted row missing the active filter is dropped", () => {
  const env = createDOM({});
  const page = todosPage(env, "done");
  loadModule(env, "sb-live.js");
  liveRow(env, page.body, "td_2", "pending"); // a creation is always pending — wrong lane for "done"
  env.flushObservers();
  assert.equal(page.body.children.length, 0, "non-matching row must be dropped");
  assert.equal(page.empty.hidden, false, "empty label returns with zero rows");
});

test("the all filter accepts every state", () => {
  const env = createDOM({});
  const page = todosPage(env, "all");
  loadModule(env, "sb-live.js");
  liveRow(env, page.body, "td_3", "pending");
  liveRow(env, page.body, "td_4", "claimed"); // a re-surface flavor — still welcome under all
  env.flushObservers();
  assert.equal(page.body.children.length, 2);
});

test("an active search drops a NEW live insert — the query cannot be evaluated client-side", () => {
  const env = createDOM({});
  const page = todosPage(env, "all");
  loadModule(env, "sb-live.js");
  page.search.value = "stripe";
  liveRow(env, page.body, "td_5", "pending");
  env.flushObservers();
  assert.equal(page.body.children.length, 0, "new inserts are suppressed while searching");
});

test("a live replace of a visible row survives an active search", () => {
  // todo_resurfaced rides the delete+insert idiom, but its target may be a row the viewer is
  // already watching: the searchable fields (id/source/event) don't change on a re-surface, so a
  // row that matched the query before the swap still matches after it — sweeping it makes a
  // visible row silently vanish.
  const env = createDOM({});
  const page = todosPage(env, "all");
  loadModule(env, "sb-live.js");
  page.search.value = "stripe";
  // The server-rendered row the viewer is watching (it matched the query server-side).
  const old = el(env.document, "tr", { id: "sb-tr-td_8" }, page.body);
  el(env.document, "span", { "data-sb-state": "claimed" }, old);
  env.flushObservers();
  // The resurface frame: OOB delete of the stable id, then the replacement insert.
  old.remove();
  liveRow(env, page.body, "td_8", "pending");
  env.flushObservers();
  assert.equal(page.body.children.length, 1, "a replaced visible row must survive the search sweep");
  assert.equal(page.empty.hidden, true, "empty label stays hidden — the row never left");
});

test("a live replace is still dropped when it misses the active filter", () => {
  const env = createDOM({});
  const page = todosPage(env, "failed");
  loadModule(env, "sb-live.js");
  // A failed row the viewer is watching resurfaces to pending: it no longer matches the pill.
  const old = el(env.document, "tr", { id: "sb-tr-td_9" }, page.body);
  el(env.document, "span", { "data-sb-state": "failed" }, old);
  env.flushObservers();
  old.remove();
  liveRow(env, page.body, "td_9", "pending");
  env.flushObservers();
  assert.equal(page.body.children.length, 0, "a replace that misses the filter pill is dropped");
});

test("server-rendered rows are never swept, even when stale against the filter", () => {
  const env = createDOM({});
  const page = todosPage(env, "pending");
  loadModule(env, "sb-live.js");
  // A server-rendered row (no data-sb-live-row) whose state moved on via an in-place OOB update:
  // the sweep must leave it alone — staleness against the filter is accepted by design there.
  const row = el(env.document, "tr", { id: "sb-tr-td_6" }, page.body);
  el(env.document, "span", { "data-sb-state": "claimed" }, row);
  env.flushObservers();
  assert.equal(page.body.children.length, 1, "server-rendered rows are out of scope");
});

// lanesPage builds the three-lane patch-panel DOM: each lane box with its header count (received
// DOM-derived via data-sb-lane-count; verified/patched via #sb-lane-count-<key>), the truncation
// marker ([data-sb-lane-more]), the capped card list, and the empty-state label.
function lanesPage(env, opts) {
  const d = env.document;
  const section = el(d, "section", { class: "sb-lanes" });
  const lanes = {};
  for (const key of ["received", "verified", "patched"]) {
    const o = (opts && opts[key]) || {};
    const box = el(d, "div", { class: "sb-lane", "data-sb-lane": key }, section);
    const head = el(d, "div", { class: "sb-lane__head" }, box);
    let count;
    if (key === "received") {
      count = el(d, "span", { "data-sb-lane-count": "received" }, head);
      count.textContent = "0";
    } else {
      count = el(d, "span", { id: "sb-lane-count-" + key, class: "sb-lane__n" }, head);
      count.textContent = String(o.total || 0);
    }
    const more = el(d, "p", { class: "sb-lane__more", "data-sb-lane-more": key }, box);
    more.hidden = true;
    const attrs = {
      id: "sb-lane-" + key + "-cards",
      class: "sb-lane__cards",
      "data-sb-lane-cards": key,
      "data-sb-lane-cap": String(o.cap || 8),
      "aria-live": "polite",
    };
    if (o.failed) attrs["data-sb-lane-failed"] = "true";
    const list = el(d, "ul", attrs, box);
    for (let i = 0; i < (o.cards || 0); i++) {
      el(d, "li", { id: "sb-card-" + key + "-" + i }, list);
    }
    const empty = el(d, "p", { "data-sb-lane-empty": key }, box);
    empty.hidden = (o.cards || 0) > 0;
    lanes[key] = { box, head, count, more, list, empty };
  }
  return lanes;
}

test("a truncated lane shows 'showing N of M'; complete and empty lanes hide it", () => {
  const env = createDOM({});
  const lanes = lanesPage(env, {
    verified: { cards: 3, total: 108 },
    patched: { cards: 2, total: 2 },
  });
  loadModule(env, "sb-live.js");
  assert.equal(lanes.verified.more.hidden, false);
  assert.equal(lanes.verified.more.textContent, "showing 3 of 108");
  assert.equal(lanes.patched.more.hidden, true);
  assert.equal(lanes.patched.more.textContent, "");
  assert.equal(lanes.received.more.hidden, true);
});

test("a counts frame raising the header total reveals the marker, and lowering it hides it", () => {
  const env = createDOM({});
  const lanes = lanesPage(env, { verified: { cards: 2, total: 2 } });
  loadModule(env, "sb-live.js");
  assert.equal(lanes.verified.more.hidden, true);

  // The OOB lane_counts frame replaces #sb-lane-count-verified with a new span.
  lanes.verified.count.remove();
  let next = el(env.document, "span", { id: "sb-lane-count-verified", class: "sb-lane__n" }, lanes.verified.head);
  next.textContent = "9";
  env.flushObservers();
  assert.equal(lanes.verified.more.hidden, false);
  assert.equal(lanes.verified.more.textContent, "showing 2 of 9");

  next.remove();
  next = el(env.document, "span", { id: "sb-lane-count-verified", class: "sb-lane__n" }, lanes.verified.head);
  next.textContent = "1";
  env.flushObservers();
  assert.equal(lanes.verified.more.hidden, true);
  assert.equal(lanes.verified.more.textContent, "");
});

test("a live card insert updates the shown count and the cap trim keeps it at N", () => {
  const env = createDOM({});
  const lanes = lanesPage(env, {
    verified: { cards: 3, total: 108 },
    patched: { cards: 3, total: 50, cap: 3 },
  });
  loadModule(env, "sb-live.js");
  assert.equal(lanes.verified.more.textContent, "showing 3 of 108");
  assert.equal(lanes.patched.more.textContent, "showing 3 of 50");

  // Card movement inserts a new <li> into the lane list (afterbegin in the browser).
  el(env.document, "li", { id: "sb-td-new-v" }, lanes.verified.list);
  env.flushObservers();
  assert.equal(lanes.verified.more.textContent, "showing 4 of 108");

  el(env.document, "li", { id: "sb-td-new-p" }, lanes.patched.list);
  env.flushObservers();
  assert.equal(lanes.patched.list.children.length, 3, "lane list stays at its cap");
  assert.equal(lanes.patched.more.textContent, "showing 3 of 50");
});

test("the received lane count stays DOM-derived, so its marker stays hidden", () => {
  const env = createDOM({});
  const lanes = lanesPage(env, { received: { cards: 0 } });
  loadModule(env, "sb-live.js");
  el(env.document, "li", { id: "sb-rx-abc" }, lanes.received.list);
  env.flushObservers();
  assert.equal(lanes.received.count.textContent, "1");
  assert.equal(lanes.received.more.hidden, true);
  assert.equal(lanes.received.more.textContent, "");
});

test("a failed-to-load lane hides its marker even with a non-zero header count", () => {
  const env = createDOM({});
  const lanes = lanesPage(env, { verified: { cards: 0, total: 363, failed: true } });
  loadModule(env, "sb-live.js");
  assert.equal(lanes.verified.more.hidden, true);
  assert.equal(lanes.verified.more.textContent, "");
});
