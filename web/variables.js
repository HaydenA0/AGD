"use strict";

async function request(url, options) {
  const response = await fetch(url, options);
  if (!response.ok) throw new Error((await response.text()).trim());
  return response.json();
}

// Pointers that the adapter shows as more than an address, such as strings
// and Rust references to a Vec, already have useful children.
function isPointer(v) {
  return v.evaluateName && /\*$/.test(v.type) && !/^(const )?void \*$/.test(v.type) && /^0x/.test(v.value);
}

const numberPointer = /^(const )?(unsigned |signed )?(char|short|int|long|float|double|_Bool|bool|u?int\d+_t|size_t)( long| int)* \*$/;

// Rust's references and boxes lead to one value. Its raw pointers, and the
// pointers of C, can also lead to an array.
function leadsToOne(v) {
  return Boolean(v.rustType) && !v.rustType.startsWith("*");
}

// The length of the array behind a pointer isn't known. Pointers to structs
// usually point to one.
function defaultCount(v) {
  return numberPointer.test(v.type) && !leadsToOne(v) ? 10 : 1;
}

const ownerColors = ["#4fc1ff", "#ffb454", "#7ee787", "#ff8fa3", "#c8a2ff", "#f2e36b", "#5ee0c9", "#ff9f6b", "#a5b4fc", "#e29bf0"];

// What the tag of a Rust variable says, and the explanation in its tooltip.
function describeOwnership({ role, owner, strong = 0, weak = 0 }, name) {
  const count = (n, one, many) => `${n} ${n === 1 ? one : many}`;
  switch (role) {
    case "borrow": return [`& ${owner || "borrowed"}`, `${name} borrows from ${owner || "a value that agd can't find the owner of"}. It can only read.`];
    case "borrowMut": return [`&mut ${owner || "borrowed"}`, `${name} borrows from ${owner || "a value that agd can't find the owner of"}, and can change it.`];
    case "moved": return [`moved to ${owner}`, `The value of ${name} went to ${owner}. What is left here are old bytes.`];
    case "shared": case "weak":
      return ["", `${count(strong, "owner shares", "owners share")} this value${weak ? `, and ${count(weak, "Weak points", "Weaks point")} to it` : ""}. ${
        role === "weak" ? `${name} doesn't keep it alive.` : "It is freed when the last owner is gone."}`];
    default: return ["", ""];
  }
}

function requestElements(expr, count) {
  return request("/api/debug/elements", { method: "POST", body: JSON.stringify({ expr, count }) });
}

// The variables table. It stays in place between stops: show() updates the rows
// and marks what changed since the same function call was last on screen.
function createVariablesTable(panel, title) {
  const reducedMotion = matchMedia("(prefers-reduced-motion: reduce)");

  // Keys are the names from the scope down, such as "Local/a/[0]".
  const expanded = new Set(["Local"]);
  const counts = new Map(); // element counts set for pointers

  let state = null; // the stop on screen, null if there is none
  let frame = ""; // the function call on screen
  // call -> { depth, stop, values, open, before } when last on screen. before is
  // the same from an earlier stop, which the marks compare with.
  let seen = new Map();
  let marks = new Map(); // key -> { old } or { added } for this stop
  let pending = null; // the stop that show() is still loading
  const colors = new Map(); // group of an owner -> color
  // What each row's ownership was at the last stop, to animate what changed
  let shownOwners = new Map();
  let loading = 0; // increases with every load, so an outdated one is dropped

  const table = document.createElement("table");
  table.innerHTML = `<colgroup><col class="name-column"><col><col class="type-column"></colgroup>
    <thead><tr><th>Name</th><th>Value</th><th>Type</th></tr></thead><tbody></tbody>`;
  const body = table.tBodies[0];
  const elements = new Map(); // key -> tr

  function toNode(v, parent) {
    const pointer = isPointer(v);
    const isNull = /\*$/.test(v.type) && /^0x0+$/.test(v.value);
    return {
      key: `${parent.key}/${v.name}`, parent: parent.key, level: parent.level + 1,
      name: v.name, value: v.value, type: v.type, rustType: v.rustType, fullType: v.fullType, ref: v.variablesReference, expr: v.evaluateName,
      kind: pointer ? "pointer" : "variable", expandable: v.variablesReference !== 0 && !isNull,
    };
  }

  // Returns the node's rows: its own and those of everything expanded below it.
  async function load(node) {
    if (!node.expandable || !expanded.has(node.key)) return [node];
    const extra = { parent: node.key, level: node.level + 1, type: "", expandable: false };
    const rows = [node];
    try {
      let children;
      if (node.kind === "pointer") {
        const count = counts.get(node.key) ?? defaultCount(node);
        if (!leadsToOne(node)) rows.push({ ...extra, key: `${node.key}#count`, kind: "count", name: "elements", value: String(count), pointer: node.key });
        children = await requestElements(node.expr, count);
      } else {
        children = await request(`/api/debug/variables?ref=${node.ref}`);
      }
      // Rust allows several variables with the same name in one function.
      const used = new Map();
      const nodes = children.map((v) => {
        const child = toNode(v, node);
        const n = (used.get(child.key) ?? 0) + 1;
        used.set(child.key, n);
        if (n > 1) child.key += `#${n}`;
        return child;
      });
      rows.push(...(await Promise.all(nodes.map(load))).flat());
    } catch (err) {
      rows.push({ ...extra, key: `${node.key}#error`, kind: "error", name: "error", value: err.message });
    }
    return rows;
  }

  async function loadAll() {
    const id = ++loading;
    const scopes = (state.scopes ?? []).map((s) => ({
      key: s.name, parent: "", level: 0, name: s.name, value: "", type: "",
      ref: s.variablesReference, kind: "scope", expandable: true,
    }));
    const [owners, ...loaded] = await Promise.all([
      state.language === "rust" ? request("/api/debug/owners").catch(() => []) : [],
      ...scopes.map(load),
    ]);
    if (id !== loading) return null;
    const rows = loaded.flat();
    const byKey = new Map(owners.map((o) => [o.key, o]));
    for (const row of rows) {
      row.owner = byKey.get(row.key);
      // A value keeps its color when it moves to another variable.
      const color = colors.get(shownOwners.get(row.key)?.group);
      if (row.owner?.role === "moved" && color && !colors.has(row.owner.group)) colors.set(row.owner.group, color);
    }
    return rows;
  }

  function remember(rows) {
    const variables = rows.filter((r) => r.kind === "variable" || r.kind === "pointer");
    const last = seen.get(frame);
    const before = last?.stop === state.stop ? last.before : last;
    if (before) before.before = undefined; // older ones aren't needed
    seen.set(frame, {
      depth: state.depth,
      stop: state.stop,
      before,
      values: new Map(variables.map((r) => [r.key, r.value])),
      open: new Set(variables.map((r) => r.parent)),
    });
  }

  function findChanges(rows, before) {
    const changes = new Map();
    if (!before) return changes;
    for (const row of rows) {
      if (row.kind !== "variable" && row.kind !== "pointer") continue;
      const old = before.values.get(row.key);
      if (old === undefined) {
        if (before.open.has(row.parent)) changes.set(row.key, { added: true });
      } else if (old !== row.value) {
        changes.set(row.key, { old });
      }
    }
    return changes;
  }

  async function show(next) {
    state = pending = next;
    const rows = await loadAll();
    if (!rows) return;
    pending = null;
    const nextFrame = `${state.depth} ${state.function}`;
    const previousDepth = seen.get(frame)?.depth;
    const sameFrame = nextFrame === frame;
    frame = nextFrame;
    // Calls that have returned are over. A later call is not their sequel.
    const active = new Set(state.calls.map((c) => `${c.depth} ${c.function}`));
    for (const key of seen.keys()) {
      if (!active.has(key)) seen.delete(key);
    }
    remember(rows);
    marks = findChanges(rows, seen.get(frame).before);

    title.textContent = `Variables in ${state.function}`;
    if (!table.isConnected) panel.replaceChildren(table);
    if (!sameFrame) {
      body.replaceChildren();
      elements.clear();
    }
    render(rows, sameFrame);
    if (!sameFrame && previousDepth !== undefined) {
      // Entering a function slides in from the right, returning from the left.
      const from = state.depth > previousDepth ? 40 : -40;
      animate(table, [{ opacity: 0, transform: `translateX(${from}px)` }, { opacity: 1, transform: "none" }], 250);
    }
    animateOwners(rows, sameFrame);
    for (const [key, mark] of marks) {
      const color = mark.added ? "rgba(80, 200, 120, 0.35)" : "rgba(255, 190, 60, 0.35)";
      animate(elements.get(key), [{ backgroundColor: color }, { backgroundColor: "transparent" }], 1500);
    }
  }

  function colorOf(group) {
    if (!group) return "#909090";
    if (!colors.has(group)) colors.set(group, ownerColors[colors.size % ownerColors.length]);
    return colors.get(group);
  }

  // Shows what happened to the owners since the last stop: a dot goes from the
  // owner to a new borrower or a new owner, and the circles of an Rc pop up.
  function animateOwners(rows, sameFrame) {
    const before = shownOwners;
    shownOwners = new Map(rows.filter((r) => r.owner).map((r) => [r.key, r.owner]));
    if (!sameFrame) return;
    for (const { key, owner } of rows) {
      if (!owner) continue;
      const old = before.get(key);
      const row = elements.get(key);
      const tag = row.querySelector(".tag");
      if (owner.role === "shared" || owner.role === "weak") {
        const same = old?.group === owner.group;
        for (const [name, was] of [["strong", same ? old.strong ?? 0 : 0], ["weak", same ? old.weak ?? 0 : 0]]) {
          [...row.querySelectorAll(`.pip.${name}`)].slice(was).forEach((pip) =>
            animate(pip, [{ transform: "scale(0)" }, { transform: "scale(1.9)", offset: 0.6 }, { transform: "scale(1)" }], 700));
        }
        if (same && ((old.strong ?? 0) !== (owner.strong ?? 0) || (old.weak ?? 0) !== (owner.weak ?? 0))) {
          animate(tag, [{ boxShadow: `0 0 10px ${colorOf(owner.group)}` }, { boxShadow: "0 0 0 transparent" }], 1200);
        }
      } else if (owner.role !== "owner" && (old?.role !== owner.role || old.group !== owner.group)) {
        animate(tag, [{ opacity: 0, transform: "scale(0.6)" }, { opacity: 0, transform: "scale(0.6)", offset: 0.5 }, { opacity: 1, transform: "none" }], 700);
        const source = rows.find((r) => r.key !== key && r.owner?.group === owner.group && ["owner", "shared"].includes(r.owner.role));
        if (!source) continue;
        const other = elements.get(source.key);
        if (owner.role === "moved") flyDot(row, other, colorOf(owner.group));
        else flyDot(other, row, colorOf(owner.group));
      }
    }
  }

  function flyDot(from, to, color) {
    if (reducedMotion.matches) return;
    const area = panel.getBoundingClientRect();
    const place = (tr) => {
      const r = tr.cells[1].getBoundingClientRect();
      return `translate(${r.left - area.left + 4}px, ${r.top - area.top + panel.scrollTop + r.height / 2 - 5}px)`;
    };
    const dot = document.createElement("div");
    dot.className = "owner-dot";
    dot.style.color = color;
    panel.append(dot);
    dot.animate([{ transform: place(from) }, { transform: place(to), opacity: 1, offset: 0.8 }, { transform: place(to), opacity: 0 }],
      { duration: 700, easing: "ease-in-out" }).finished.finally(() => dot.remove());
  }

  // Pointing at a row lights up all that share its owner.
  function highlight(group) {
    for (const tr of elements.values()) tr.classList.toggle("related", Boolean(group) && tr.dataset.group === group);
  }
  body.onmouseover = (event) => highlight(event.target.closest("tr")?.dataset.group);
  body.onmouseleave = () => highlight("");

  // Loads the rows again after one was expanded or collapsed.
  async function reload() {
    const rows = state && await loadAll();
    if (!rows) return;
    remember(rows);
    shownOwners = new Map(rows.filter((r) => r.owner).map((r) => [r.key, r.owner]));
    render(rows, false);
  }

  // Call before resuming: a load that is still going would only get errors.
  function cancel() {
    loading++;
  }

  // Call if resuming failed.
  function resumeFailed() {
    if (pending) show(pending);
  }

  function clear() {
    loading++;
    state = pending = null;
    frame = "";
    seen = new Map();
    colors.clear();
    shownOwners = new Map();
    elements.clear();
    body.replaceChildren();
    table.remove();
    title.textContent = "Variables";
  }

  function setRunning(running) {
    panel.classList.toggle("running", running);
  }

  function animate(element, frames, duration) {
    if (!reducedMotion.matches) element.animate(frames, { duration, easing: "ease-out" });
  }

  function render(rows, fadeRemoved) {
    const keys = new Set(rows.map((r) => r.key));
    for (const [key, tr] of elements) {
      if (keys.has(key)) continue;
      elements.delete(key);
      if (fadeRemoved && !reducedMotion.matches) {
        tr.classList.add("leaving");
        setTimeout(() => tr.remove(), 400);
      } else {
        tr.remove();
      }
    }
    let position = body.firstElementChild;
    for (const row of rows) {
      let tr = elements.get(row.key);
      if (!tr) {
        tr = createRow(row);
        elements.set(row.key, tr);
      }
      updateRow(tr, row);
      while (position?.classList.contains("leaving")) position = position.nextElementSibling;
      if (tr === position) position = position.nextElementSibling;
      else body.insertBefore(tr, position);
    }
  }

  function createRow({ key, kind, level, name, pointer }) {
    const tr = document.createElement("tr");
    tr.className = kind;
    const nameCell = tr.insertCell();
    nameCell.style.paddingLeft = `${8 + level * 12}px`;
    const label = document.createElement("button");
    label.className = "name";
    label.textContent = label.title = name;
    label.onclick = () => {
      if (!expanded.delete(key)) expanded.add(key);
      reload();
    };
    nameCell.append(label);
    if (kind === "scope") {
      nameCell.colSpan = 3;
      return tr;
    }
    const valueCell = tr.insertCell();
    tr.insertCell().className = "type";
    if (kind === "count") {
      const input = document.createElement("input");
      input.type = "number";
      input.min = 1;
      input.max = 1000;
      input.title = "The debugger doesn't know the length. Elements past the end of the array are garbage.";
      input.setAttribute("aria-label", "Number of elements");
      input.onchange = () => {
        counts.set(pointer, Number(input.value));
        reload();
      };
      valueCell.append(input);
    } else {
      const value = document.createElement("div");
      value.className = "value";
      valueCell.append(value);
    }
    return tr;
  }

  function updateRow(tr, { key, kind, value, type, rustType, fullType, expandable, name, owner }) {
    const label = tr.querySelector(".name");
    label.disabled = !expandable;
    if (expandable) label.setAttribute("aria-expanded", expanded.has(key));
    else label.removeAttribute("aria-expanded");
    if (kind === "scope") return;
    if (kind === "count") {
      const input = tr.querySelector("input");
      if (input !== document.activeElement) input.value = value;
      return;
    }
    const mark = marks.get(key);
    tr.classList.toggle("changed", mark?.old !== undefined);
    tr.classList.toggle("added", mark?.added === true);
    const current = document.createElement("span");
    current.className = "current";
    current.textContent = value;
    const cell = tr.querySelector(".value");
    if (mark?.old !== undefined) {
      const old = document.createElement("span");
      old.className = "old";
      old.textContent = mark.old;
      cell.replaceChildren(old, current);
      cell.title = `${mark.old} → ${value}`;
    } else {
      cell.replaceChildren(current);
      cell.title = value;
    }
    showOwner(tr, cell, owner, name);
    const typeCell = tr.querySelector(".type");
    typeCell.textContent = rustType ?? type;
    typeCell.title = fullType ?? type;
  }

  function showOwner(tr, cell, owner, name) {
    const label = tr.querySelector(".name");
    label.title = name;
    if (!owner) {
      delete tr.dataset.role;
      delete tr.dataset.group;
      return;
    }
    tr.dataset.role = owner.role;
    tr.dataset.group = owner.group;
    tr.style.setProperty("--owner", colorOf(owner.group));
    if (owner.role === "owner") return;
    const [text, explanation] = describeOwnership(owner, name);
    const tag = document.createElement("span");
    tag.className = "tag";
    tag.title = explanation;
    label.title = `${name}: ${explanation}`;
    if (owner.role !== "shared" && owner.role !== "weak") {
      tag.textContent = text;
      cell.prepend(tag);
      return;
    }
    // The counts take the place of the adapter's "strong=2, weak=1".
    const { strong = 0, weak = 0 } = owner;
    const pips = document.createElement("span");
    pips.className = "pips";
    for (const [kind, count] of [["strong", strong], ["weak", weak]]) {
      for (let i = 0; i < Math.min(count, 6); i++) {
        const pip = document.createElement("span");
        pip.className = `pip ${kind}`;
        pips.append(pip);
      }
    }
    tag.append(pips, `${strong}${weak ? ` + ${weak} weak` : ""}`);
    tag.setAttribute("aria-label", explanation);
    cell.replaceChildren(tag);
    cell.title = "";
  }

  return { show, clear, cancel, resumeFailed, setRunning };
}
