"use strict";

// The "Structures and links" view: the function calls on the left, the objects
// that their pointers lead to on the right, and arrows between them.
function createGraph(panel) {
  const SVG = "http://www.w3.org/2000/svg";
  const MAX_OBJECTS = 400; // the server draws no more
  const MANY_NODES = 12; // from here on nodes are drawn small
  const WINDOW = 10; // items that a click adds to a long list or array

  const world = document.createElement("div");
  world.className = "graph-world";
  const edgeLayer = document.createElementNS(SVG, "svg");
  edgeLayer.innerHTML = `<defs>
    <marker id="arrow" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="8" markerHeight="8" orient="auto"><path d="M0 0L8 4L0 8z"/></marker>
  </defs>`;
  const stack = document.createElement("div");
  stack.className = "graph-stack";
  const heapTitle = document.createElement("div");
  heapTitle.className = "graph-heading";
  heapTitle.textContent = "Heap";
  world.append(edgeLayer, stack, heapTitle);
  const note = document.createElement("div");
  note.className = "graph-note";
  const fitButton = button("Fit", "Show the whole drawing");
  const smallButton = button("Small nodes", "Draw the nodes of lists and trees as circles with only their value");
  const tools = document.createElement("div");
  tools.className = "graph-tools";
  tools.append(smallButton, fitButton);
  const trailBar = document.createElement("div");
  trailBar.className = "graph-trail";
  const popup = document.createElement("form"); // opens at a gap
  popup.className = "graph-popup";
  popup.hidden = true;
  const card = document.createElement("div"); // a small node in full
  card.className = "graph-card";
  card.hidden = true;
  panel.append(world, note, trailBar, tools, card, popup);

  let state = null; // the stop to draw, null if there is none
  let visible = false;
  let drawn = 0; // the stop that is drawn, 0 if none
  let loading = 0; // increases with every load, so an outdated one is dropped
  const opened = new Set(); // boxes whose links the user showed
  const closed = new Set(); // and hid
  const windows = {}; // parts of long lists and arrays that the user opened
  let trail = []; // { key, label } of the objects the user started from
  let limit = 0; // objects to draw, 0 for the default
  let small = null; // whether nodes are drawn small, null until it is decided
  let wanted = null; // { sequence, index } of an item to point out
  let shownObjects = new Map(); // key -> object, as drawn
  let current = null; // { stop, values, objects, added, before } of the drawing
  const objects = new Map(); // key -> element
  // The objects that start a new row of their list: key -> { from, top }, with
  // the object before it and where the row begins.
  const wrapped = new Map();
  const edges = new Map(); // key -> path element

  let view = { x: 0, y: 0, scale: 1 };
  const READABLE = 0.7;
  let autoFit = true; // until the user moves the drawing
  let smallest = READABLE; // scale for that; the Fit button allows any
  let anchor = null; // { key, x, y }: the clicked object, to keep it in place
  let bounds = { width: 1, height: 1 };

  function button(text, title, onclick) {
    const element = document.createElement("button");
    element.type = "button";
    element.textContent = text;
    element.title = title;
    element.onclick = onclick;
    return element;
  }

  const number = (n) => n.toLocaleString("en");

  function load() {
    return request("/api/debug/graph", {
      method: "POST",
      body: JSON.stringify({ opened: [...opened], closed: [...closed], focus: trail.at(-1)?.key ?? "", windows, limit }),
    });
  }

  async function refresh() {
    const id = ++loading;
    if (!visible || !state) return;
    const stop = state.stop;
    try {
      let data = await load();
      if (id !== loading) return;
      let lost = false;
      if (trail.length && !data.focused) {
        lost = true;
        trail = [];
        data = await load();
        if (id !== loading) return;
      }
      draw(data, stop);
      if (lost) note.prepend("The object you started from is gone. ");
    } catch (err) {
      if (id === loading) note.textContent = `Could not read the program's memory: ${err.message}`;
    }
  }

  // Changes

  const cellMap = (row) => new Map(row.at.map((index, i) => [index, row.cells[i]]));

  function snapshot(data, stop) {
    const values = new Map();
    for (const box of [...data.calls.flatMap((c) => c.variables), ...data.objects]) {
      for (const row of box.rows) {
        if (!box.gap) values.set(`${box.key}|${row.path}`, row.unset ? null : row.cells ? cellMap(row) : row.text);
      }
    }
    const last = current;
    const before = last?.stop === stop ? last.before : last;
    if (before) before.before = undefined; // older ones aren't needed
    // Objects that a click reveals later, at the same stop, aren't new.
    const keys = new Set(data.objects.map((o) => o.key));
    const added = last?.stop === stop ? last.added : before ? keys.difference(before.objects) : new Set();
    return { stop, before, values, objects: keys, added };
  }

  // Returns the value at an earlier stop if it was different, or undefined.
  function oldValue(box, row) {
    const old = current.before?.values.get(`${box.key}|${row.path}`);
    if (old === undefined || old === null || row.unset) return undefined;
    if (!row.cells) return old === row.text ? undefined : old;
    return old instanceof Map && row.at.some((n, i) => old.has(n) && old.get(n) !== row.cells[i]) ? old : undefined;
  }

  // Boxes

  function span(className, text) {
    const element = document.createElement("span");
    element.className = className;
    element.textContent = text;
    return element;
  }

  function createRow(box, row, title) {
    const element = document.createElement("div");
    element.className = "graph-row";
    element.dataset.path = row.path;
    element.style.paddingLeft = `${8 + row.level * 10}px`;
    if (row.gap) {
      element.append(createGap(row.gap));
      return element;
    }
    element.append(span("name", title ?? row.name));
    const old = oldValue(box, row);
    if (row.cells) {
      const cells = span("cells", "");
      row.cells.forEach((text, i) => {
        const index = row.at[i];
        const from = i === 0 ? 0 : row.at[i - 1] + 1;
        if (index > from) cells.append(createGap({ sequence: row.sequence, from, to: index, count: row.count }));
        const cell = span("cell", text);
        cell.title = `[${index}]`;
        cell.dataset.index = index;
        if (old?.has(index) && old.get(index) !== text) {
          cell.classList.add("changed");
          cell.title += ` was ${old.get(index)}`;
        }
        cells.append(cell);
      });
      cells.dataset.sequence = row.sequence;
      element.append(cells);
    } else if (row.text) {
      const value = span("value", row.to ? "●" : row.text);
      value.title = `${row.type} ${row.text}`;
      if (old !== undefined) {
        value.classList.add("changed");
        value.title += `, was ${old}`;
        if (!row.to) element.append(span("old", old));
      }
      if (row.to) value.classList.add("pointer");
      if (row.hidden) {
        value.textContent = `● … ${behind([row])}`;
        value.title += `\nLeads to ${behind([row])} objects that aren't drawn`;
        if (box.open) {
          value.title += ". Click to start from there";
          value.dataset.start = row.start;
        }
      }
      if (row.unset) value.classList.add("unset");
      if (row.invalid) {
        value.classList.add("invalid");
        value.title += ": not valid memory";
      }
      element.append(value);
    }
    if (row.more) element.append(span("unset", `… ${row.more} more`));
    return element;
  }

  // Returns how many objects that aren't drawn the rows lead to.
  function behind(rows) {
    const count = rows.reduce((sum, row) => sum + (row.behind ?? 0), 0);
    return number(count) + (rows.some((row) => row.uncounted) ? "+" : "");
  }

  function createGap(gap) {
    const hidden = number(gap.to - gap.from) + (gap.endless ? "+" : "");
    const element = button(`⋯ ${hidden} ⋯`, `[${gap.from}] to [${gap.to - 1}] are hidden. Click to choose what to show`);
    element.className = "graph-gap";
    element.onclick = () => openPopup(element, gap);
    return element;
  }

  function addWindow(gap, from, to, index) {
    (windows[gap.sequence] ??= []).push([Math.max(gap.from, from), Math.min(gap.to, to)]);
    wanted = { sequence: gap.sequence, index };
    popup.hidden = true;
    refresh();
  }

  function openPopup(element, gap) {
    const title = document.createElement("div");
    title.textContent = `[${gap.from}] to [${gap.to - 1}] are hidden`;
    const ends = document.createElement("div");
    ends.append(
      button(`Show next ${WINDOW}`, "The ones right after the gap starts", () => addWindow(gap, gap.from, gap.from + WINDOW, gap.from)),
      button(`Show last ${WINDOW}`, "The ones right before the gap ends", () => addWindow(gap, gap.to - WINDOW, gap.to, gap.to - 1)),
    );
    const input = document.createElement("input");
    input.type = "number";
    input.required = true;
    input.min = gap.from;
    input.max = gap.to - 1;
    input.placeholder = "index";
    input.setAttribute("aria-label", "Index to go to");
    const go = button("Go", "Show this one and its neighbors");
    go.type = "submit";
    const jump = document.createElement("div");
    jump.append("Go to", input, go);
    popup.onsubmit = (event) => {
      event.preventDefault();
      const index = input.valueAsNumber;
      addWindow(gap, index - 2, index + 3, index);
    };
    popup.replaceChildren(title, ends, jump);
    if (windows[gap.sequence]) {
      popup.append(button("Show only the ends again", "", () => {
        delete windows[gap.sequence];
        popup.hidden = true;
        refresh();
      }));
    }
    putNextTo(popup, element);
    input.focus({ preventScroll: true });
  }

  // Shows element below another one, or above it if there is no room.
  function putNextTo(element, other) {
    element.hidden = false;
    const area = panel.getBoundingClientRect();
    const at = other.getBoundingClientRect();
    const below = at.bottom - area.y + 6;
    const fits = below + element.offsetHeight <= panel.clientHeight;
    const x = Math.min(at.x - area.x, panel.clientWidth - element.offsetWidth - 8);
    const y = fits ? below : at.y - area.y - element.offsetHeight - 6;
    element.style.left = `${Math.max(8, x)}px`;
    element.style.top = `${Math.max(8, y)}px`;
  }

  // Starting from an object

  function describeStart(object) {
    return object.label ? `${object.title} ${object.label}` : object.title;
  }

  function startFrom(key) {
    const object = shownObjects.get(key);
    trail.push({ key, label: object ? describeStart(object) : "…" });
    moveTo();
  }

  function moveTo() {
    limit = 0;
    autoFit = true;
    smallest = READABLE;
    drawn = 0;
    refresh();
  }

  function drawTrail(data) {
    const last = trail.at(-1);
    const start = last && shownObjects.get(last.key);
    if (start) last.label = describeStart(start); // its value may have changed
    trailBar.hidden = trail.length === 0;
    const steps = [{ label: "All variables" }, ...trail];
    trailBar.replaceChildren(...steps.flatMap((step, i) => {
      const element = button(step.label, i === 0 ? "Show everything again" : "Start from here again", () => {
        trail.length = i;
        moveTo();
      });
      element.disabled = i === steps.length - 1;
      return i === 0 ? [element] : [span("unset", "›"), element];
    }));
  }

  function describePlace({ path, line, function: name }) {
    return path ? `${path}:${line} in ${name}` : `${name} (library)`;
  }

  function describeObject(object) {
    const lines = [`${object.region === "heap" ? "On the heap" : "Not on the heap"}, at ${object.address}`];
    if (object.allocated) lines.push(`${object.bytes} bytes, allocated at ${describePlace(object.allocated)}`);
    if (object.needed) lines.push(`Too small: one ${object.title} takes ${object.needed} bytes`);
    if (object.freed) lines.push(`Freed at ${describePlace(object.freed)}`);
    return lines.join("\n");
  }

  function fillObject(element, object) {
    const isSmall = small && object.label !== null && object.label !== undefined;
    element.classList.toggle("small", isSmall);
    element.classList.toggle("start", object.key === trail.at(-1)?.key);
    if (isSmall) {
      element.dataset.key = object.key;
      element.classList.toggle("links", object.links);
      element.classList.toggle("open", object.open);
      element.classList.toggle("warning", object.needed !== undefined);
      const text = span("graph-label", object.label || object.title);
      text.classList.toggle("changed", object.rows.some((row) => !row.to && !row.hidden && oldValue(object, row) !== undefined));
      element.replaceChildren(text);
      element.removeAttribute("title"); // the card shows it
    } else {
      fillBox(element, object, object.title);
      element.title = describeObject(object);
    }
    if (object.index !== undefined) {
      element.append(span("graph-index", `[${object.index}]`));
      element.dataset.sequence = object.sequence;
      element.dataset.index = object.index;
    }
    const hidden = object.rows.filter((row) => row.hidden);
    if (hidden.length && (isSmall || object.cut)) {
      const more = object.cut
        ? button(`+${behind(hidden)}`, "There was no room for these. Click to start from here", () => {
          // Starting from the same object again wouldn't show more.
          startFrom(object.key === trail.at(-1)?.key ? hidden[0].start : object.key);
        })
        : span("", `+${behind(hidden)}`);
      more.className = "graph-more";
      element.append(more);
    }
    if (object.links && object.key !== trail.at(-1)?.key) {
      const start = button("Start here", "Draw only what this leads to", () => startFrom(object.key));
      start.className = "graph-start";
      element.append(start);
    }
  }

  function fillBox(element, box, title) {
    element.dataset.key = box.key;
    element.classList.toggle("links", box.links);
    element.classList.toggle("open", box.open);
    const rows = box.rows.map((row, i) => createRow(box, row, i === 0 ? title : undefined));
    rows[0].classList.toggle("title", title !== undefined || box.rows.length > 1);
    if (box.links) rows[0].append(span("toggle", box.open ? "▾ hide links" : "▸ show links"));
    if (box.freed) rows[0].append(span("warning", "freed"));
    else if (box.needed) rows[0].append(span("warning", `only ${box.bytes} of ${box.needed} bytes`));
    element.replaceChildren(...rows);
  }

  function drawStack(calls) {
    const heading = document.createElement("div");
    heading.className = "graph-heading";
    heading.textContent = "Stack";
    stack.replaceChildren(heading, ...calls.map((call) => {
      const frame = document.createElement("div");
      frame.className = "graph-call";
      const title = document.createElement("div");
      title.className = "graph-call-title";
      title.append(call.name, span("unset", `line ${call.line}`));
      frame.append(title, ...call.variables.map((variable) => {
        const element = document.createElement("div");
        element.className = "graph-box variable";
        fillBox(element, variable);
        return element;
      }));
      return frame;
    }));
  }

  // Layout

  // Puts every object right of the one that leads to it. Each one gets a band
  // of its own height or that of everything after it, so nothing overlaps.
  // A list with gaps continues on a new row at each gap and after it.
  function placeObjects(data, left) {
    const GAP_X = small ? 44 : 70;
    const GAP_Y = small ? 8 : 18;
    const GAP_ROWS = 32; // room for the indexes and the line to the next row
    const boxes = new Map(data.objects.map((o) => [o.key, o]));
    // A list with gaps is placed as a whole, in order, also if something leads
    // to the middle of it. So that counts as leading to its first node here.
    const sequence = (box) => box.gap?.sequence ?? box.sequence;
    const firsts = new Map();
    for (const o of data.objects) if (o.index === 0) firsts.set(o.sequence, o.key);
    const next = (box) => box.rows.filter((r) => r.to && boxes.has(r.to.box)).map((r) => {
      const to = sequence(boxes.get(r.to.box));
      return to === undefined || to === sequence(box) ? r.to.box : firsts.get(to) ?? r.to.box;
    });
    // main comes first, so that a list starts at its head and not at a node
    // that some function is working on.
    const fromStack = [...data.calls].reverse().flatMap((c) => c.variables).flatMap(next);
    const inner = new Set(data.objects.flatMap((o) => next(o).filter((key) => key !== o.key)));
    const starts = [...fromStack.filter((key) => !inner.has(key)), ...fromStack, ...boxes.keys()];

    const children = new Map();
    const roots = [];
    const heads = new Map(); // key -> the first object drawn of its list
    const rows = new Map(); // the first object of a list -> those starting its other rows
    wrapped.clear();
    for (const start of starts) {
      if (children.has(start)) continue;
      roots.push(start);
      children.set(start, []);
      const todo = [start];
      while (todo.length) {
        const key = todo.shift();
        for (const child of next(boxes.get(key))) {
          if (children.has(child)) continue;
          children.set(child, []);
          todo.push(child);
          const [a, b] = [boxes.get(key), boxes.get(child)];
          const head = heads.get(key) ?? key;
          if (sequence(a) !== undefined && sequence(a) === sequence(b)) heads.set(child, head);
          if (heads.has(child) && (a.gap || b.gap)) {
            if (!rows.has(head)) rows.set(head, []);
            rows.get(head).push(child);
            wrapped.set(child, { from: key, top: 0 });
          } else {
            children.get(key).push(child);
          }
        }
      }
    }

    const size = new Map([...objects].map(([key, e]) => [key, { width: e.offsetWidth, height: e.offsetHeight }]));
    const bands = new Map(); // heights with everything after the object
    const ownBands = new Map(); // and without the other rows of its list
    function band(key) {
      let below = -GAP_Y;
      for (const child of children.get(key)) below += band(child) + GAP_Y;
      ownBands.set(key, Math.max(size.get(key).height, below));
      const others = (rows.get(key) ?? []).reduce((sum, row) => sum + GAP_ROWS + band(row), 0);
      bands.set(key, ownBands.get(key) + others);
      return bands.get(key);
    }
    const places = new Map();
    function place(key, x, y) {
      const { width, height } = size.get(key);
      places.set(key, { x, y: y + (ownBands.get(key) - height) / 2, width, height });
      const total = children.get(key).reduce((sum, c) => sum + bands.get(c) + GAP_Y, -GAP_Y);
      let childY = y + (ownBands.get(key) - total) / 2;
      for (const child of children.get(key)) {
        place(child, x + width + GAP_X, childY);
        childY += bands.get(child) + GAP_Y;
      }
      let rowY = y + ownBands.get(key);
      for (const row of rows.get(key) ?? []) {
        rowY += GAP_ROWS;
        wrapped.get(row).top = rowY;
        place(row, x, rowY);
        rowY += bands.get(row);
      }
    }

    // Order the roots like the variables that lead to them.
    const order = new Map();
    data.calls.flatMap((c) => c.variables).forEach((v, i) => {
      for (const key of next(v)) if (!order.has(key)) order.set(key, i);
    });
    roots.sort((a, b) => (order.get(a) ?? Infinity) - (order.get(b) ?? Infinity));
    let y = 32;
    for (const root of roots) {
      band(root);
      place(root, left, y);
      y += bands.get(root) + GAP_Y * 2;
    }
    return places;
  }

  // Position of an element in the world, not counting CSS transforms.
  function offset(element) {
    let x = 0;
    let y = 0;
    for (let e = element; e && e !== world; e = e.offsetParent) {
      x += e.offsetLeft;
      y += e.offsetTop;
    }
    return { x, y };
  }

  // A line from the end of a row to the start of the next, between the two.
  function wrapAround(x1, y1, x2, y2, between) {
    const r = 6;
    const right = x1 + 12;
    const left = x2 - 20;
    return `M ${x1} ${y1} L ${right - r} ${y1} Q ${right} ${y1} ${right} ${y1 + r}`
      + ` L ${right} ${between - r} Q ${right} ${between} ${right - r} ${between}`
      + ` L ${left + r} ${between} Q ${left} ${between} ${left} ${between + r}`
      + ` L ${left} ${y2 - r} Q ${left} ${y2} ${left + r} ${y2} L ${x2} ${y2}`;
  }

  function drawEdges(data, places) {
    const variables = new Map([...stack.querySelectorAll(".graph-box")].map((e) => [e.dataset.key, e]));
    const boxes = new Map(data.objects.map((o) => [o.key, o]));
    // Arrows leave a small node at different heights, in the order of its
    // pointers, so that a left child can be told from a right one.
    function spread(key, path) {
      if (!objects.get(key)?.classList.contains("small")) return 0;
      const pointers = boxes.get(key).rows.filter((r) => r.to || r.hidden || r.text === "NULL");
      const i = pointers.findIndex((r) => r.path === path);
      return pointers.length < 2 || i < 0 ? 0 : (i / (pointers.length - 1) - 0.5) * 12;
    }
    function find(key, path) {
      const element = objects.get(key) ?? variables.get(key);
      const row = [...element.children].find((r) => r.dataset.path === path) ?? element.firstElementChild;
      const moved = places.get(key) ?? { x: 0, y: 0 };
      const box = offset(element);
      return {
        left: box.x + moved.x,
        right: box.x + moved.x + element.offsetWidth,
        y: offset(row).y + moved.y + row.offsetHeight / 2,
        onStack: !places.has(key),
      };
    }

    const freed = new Set(data.objects.filter((o) => o.freed).map((o) => o.key));
    const shown = new Set();
    for (const box of [...data.calls.flatMap((c) => c.variables), ...data.objects]) {
      for (const row of box.rows) {
        if (!row.to) continue;
        const key = `${box.key}|${row.path}`;
        shown.add(key);
        const from = find(box.key, row.path);
        from.y += spread(box.key, row.path);
        const to = find(row.to.box, row.to.path);
        const x1 = from.right;
        const x2 = to.onStack ? to.right + 3 : to.left - 2;
        // Arrows leave on the right and arrive on the left, or on the right
        // for variables, which have the objects on that side.
        const bend = Math.max(small ? 18 : 35, Math.min(140, Math.abs(x2 - x1) / 2));
        const x2Bend = to.onStack ? x2 + bend : x2 - bend;
        // An arrow to itself would be hidden behind the box, so go around it.
        const lift = box.key === row.to.box ? 60 : 0;
        const row2 = wrapped.get(row.to.box);
        const d = row2?.from === box.key ? wrapAround(x1, from.y, x2, to.y, row2.top - 10) : `M ${x1} ${from.y} C ${x1 + bend} ${from.y - lift} ${x2Bend} ${to.y - lift} ${x2} ${to.y}`;
        let path = edges.get(key);
        if (!path) {
          path = document.createElementNS(SVG, "path");
          path.setAttribute("marker-end", "url(#arrow)");
          edgeLayer.append(path);
          edges.set(key, path);
        }
        path.setAttribute("d", d);
        path.style.d = `path("${d}")`; // the attribute alone isn't animated
        path.classList.toggle("changed", oldValue(box, row) !== undefined);
        path.classList.toggle("freed", freed.has(row.to.box));
        path.dataset.from = box.key;
        path.dataset.to = row.to.box;
      }
    }
    for (const [key, path] of edges) {
      if (shown.has(key)) continue;
      path.remove();
      edges.delete(key);
    }
  }

  function draw(data, stop) {
    current = snapshot(data, stop);
    const first = drawn === 0;
    popup.hidden = card.hidden = true;
    shownObjects = new Map(data.objects.map((o) => [o.key, o]));
    // Once nodes are small they stay so: switching while stepping would confuse.
    const nodes = data.objects.filter((o) => typeof o.label === "string").length;
    if (small === null && nodes >= MANY_NODES) small = true;
    smallButton.setAttribute("aria-pressed", small === true);
    drawTrail(data);
    // Far from the variables, only those that lead to something drawn matter.
    if (data.focused) {
      for (const call of data.calls) call.variables = call.variables.filter((v) => v.rows.some((r) => r.to));
      data.calls = data.calls.filter((call) => call.variables.length);
    }
    const notes = [];
    if (data.truncated) notes.push(`Showing the nearest ${data.objects.filter((o) => !o.gap).length} objects.`);
    if (data.overflow) notes.push("The program made too many allocations to track them all.");
    if (document.getElementById("track").checked && !data.tracked) {
      notes.push("Memory isn't tracked. The program may be statically linked.");
    }
    note.textContent = notes.join(" ");
    if (data.truncated && data.objects.length < MAX_OBJECTS) {
      note.append(" ", button("Show more", "Draw more objects at once", () => {
        limit = Math.min(MAX_OBJECTS, data.objects.length * 2);
        refresh();
      }));
    }
    drawStack(data.calls);

    // What is open stays open when its links move to another variable, as they
    // do while a list is being reversed.
    for (const object of data.objects) if (object.open && !object.gap) opened.add(object.key);

    const keys = current.objects;
    for (const [key, element] of objects) {
      if (keys.has(key)) continue;
      objects.delete(key);
      element.classList.add("leaving");
      setTimeout(() => element.remove(), 300);
    }
    const added = [];
    for (const object of data.objects) {
      let element = objects.get(object.key);
      if (!element) {
        element = document.createElement("div");
        world.append(element);
        objects.set(object.key, element);
        added.push(element);
      }
      element.className = `graph-box object ${object.region}`;
      if (object.gap) {
        element.className = "graph-box object gap";
        element.dataset.key = object.key;
        element.replaceChildren(createGap(object.gap));
        continue;
      }
      element.classList.toggle("added", current.added.has(object.key));
      element.classList.toggle("freed", object.freed !== undefined);
      fillObject(element, object);
    }

    stack.hidden = data.calls.length === 0;
    const left = stack.hidden ? 0 : stack.offsetWidth + (small ? 80 : 110);
    const places = placeObjects(data, left);
    heapTitle.hidden = places.size === 0;
    heapTitle.style.left = `${left}px`;
    // New boxes appear in their place. Only the others glide to theirs.
    for (const element of added) element.style.transition = "none";
    bounds = { width: stack.offsetWidth, height: stack.offsetHeight };
    for (const [key, { x, y, width, height }] of places) {
      objects.get(key).style.transform = `translate(${x}px, ${y}px)`;
      bounds.width = Math.max(bounds.width, x + width);
      bounds.height = Math.max(bounds.height, y + height);
    }
    drawEdges(data, places);
    drawn = stop;
    if (autoFit && (first || fitScale() >= smallest)) {
      fit();
    } else if (anchor && places.has(anchor.key)) {
      const { x, y } = places.get(anchor.key);
      if (autoFit) view.scale = Math.max(view.scale, smallest);
      view.x = anchor.x - x * view.scale;
      view.y = anchor.y - y * view.scale;
      applyView();
    }
    anchor = null;
    pointOut();
    void world.offsetWidth; // applies the positions before animating again
    for (const element of added) {
      element.style.transition = "";
      if (!matchMedia("(prefers-reduced-motion: reduce)").matches) {
        element.animate([{ opacity: 0 }, { opacity: 1 }], 300);
      }
    }
  }

  // Moving around

  function applyView() {
    world.style.transform = `translate(${view.x}px, ${view.y}px) scale(${view.scale})`;
    world.style.setProperty("--unzoom", Math.max(1, 1 / view.scale)); // keeps buttons readable
    popup.hidden = card.hidden = true;
  }

  const MARGIN = 16;
  const TOP = 44; // below the buttons

  function fitScale() {
    const bottom = note.textContent ? 40 : MARGIN;
    return Math.min(1, (panel.clientWidth - MARGIN * 2) / bounds.width, (panel.clientHeight - TOP - bottom) / bounds.height);
  }

  // Shows the whole drawing, or its start if it would get too small.
  function fit() {
    view = { x: MARGIN, y: TOP, scale: Math.max(fitScale(), smallest) };
    applyView();
  }

  // Highlights the item that the user asked for, and moves to it if needed.
  function pointOut() {
    if (!wanted) return;
    const { sequence, index } = wanted;
    wanted = null;
    const row = (key, path) => [...(objects.get(key)?.children ?? [])].find((e) => e.dataset.path === path);
    const [key, path] = sequence.split("|");
    const element = world.querySelector(`.object[data-sequence="${sequence}"][data-index="${index}"]`)
      ?? world.querySelector(`[data-sequence="${sequence}"] > [data-index="${index}"]`)
      ?? row(key, `${path}/${index}`);
    if (!element) return;
    element.classList.add("wanted");
    setTimeout(() => element.classList.remove("wanted"), 2000);
    // Its box may still be gliding, so use the place where it will be.
    const box = element.closest(".object");
    const target = new DOMMatrix(box.style.transform);
    const at = offset(element);
    const tiny = view.scale < READABLE;
    if (tiny) view.scale = READABLE;
    const x = view.x + (target.e + at.x) * view.scale;
    const y = view.y + (target.f + at.y) * view.scale;
    if (tiny || x < 0 || y < 40 || x > panel.clientWidth - 60 || y > panel.clientHeight - 40) {
      autoFit = false;
      view.x += panel.clientWidth / 2 - x;
      view.y += panel.clientHeight / 2 - y;
      applyView();
    }
  }

  fitButton.onclick = () => {
    autoFit = true;
    smallest = 0.1;
    fit();
  };
  smallButton.onclick = () => {
    small = !small;
    refresh();
  };
  new ResizeObserver(() => { if (autoFit && drawn) fit(); }).observe(panel);

  panel.addEventListener("wheel", (event) => {
    if (event.target.closest(".graph-popup")) return;
    event.preventDefault();
    autoFit = false;
    const area = panel.getBoundingClientRect();
    const x = event.clientX - area.x;
    const y = event.clientY - area.y;
    const pixels = event.deltaMode === WheelEvent.DOM_DELTA_PIXEL ? event.deltaY : event.deltaY * 30;
    const scale = Math.min(2.5, Math.max(0.1, view.scale * Math.exp(-pixels / 400)));
    // Keeps what is under the pointer in place.
    view.x = x - (x - view.x) * (scale / view.scale);
    view.y = y - (y - view.y) * (scale / view.scale);
    view.scale = scale;
    applyView();
  }, { passive: false });

  let drag = null; // { x, y, view, moved } while a button is held
  panel.addEventListener("pointerdown", (event) => {
    if (event.target.closest(".graph-popup")) return;
    popup.hidden = true;
    if (event.button !== 0 || event.target.closest("button")) return;
    drag = { x: event.clientX, y: event.clientY, view: { ...view }, moved: false };
  });
  panel.addEventListener("pointermove", (event) => {
    if (!drag) {
      hover(event.target.closest(".graph-world .graph-box"));
      return;
    }
    const dx = event.clientX - drag.x;
    const dy = event.clientY - drag.y;
    if (!drag.moved && Math.hypot(dx, dy) < 4) return;
    if (!drag.moved) panel.setPointerCapture(event.pointerId);
    drag.moved = true;
    autoFit = false;
    view.x = drag.view.x + dx;
    view.y = drag.view.y + dy;
    applyView();
  });
  panel.addEventListener("pointerup", (event) => {
    const clicked = drag && !drag.moved;
    drag = null;
    const { start } = event.target.dataset;
    if (clicked && state && start) {
      startFrom(start);
      return;
    }
    const box = clicked && event.target.closest(".graph-box.links");
    if (!box || !state) return;
    const { key } = box.dataset;
    if (objects.has(key)) {
      const place = new DOMMatrix(box.style.transform);
      anchor = { key, x: view.x + place.e * view.scale, y: view.y + place.f * view.scale };
    }
    if (box.classList.contains("open")) {
      opened.delete(key);
      closed.add(key);
    } else {
      closed.delete(key);
      opened.add(key);
    }
    refresh();
  });
  panel.addEventListener("pointercancel", () => { drag = null; });
  panel.addEventListener("pointerleave", () => hover(null));

  let hovered = null;
  function hover(element) {
    if (element === hovered && !(element && card.hidden)) return;
    hovered = element;
    highlight(element?.dataset.key);
    const object = element && shownObjects.get(element.dataset.key);
    // Small nodes are shown in full, and so is what is too small to read.
    card.hidden = true;
    if (!object || object.gap || !popup.hidden) return;
    if (!element.classList.contains("small") && view.scale >= READABLE) return;
    const box = document.createElement("div");
    box.className = `graph-box ${object.region}`;
    box.classList.toggle("freed", object.freed !== undefined);
    fillBox(box, object, object.title);
    const text = span("unset", describeObject(object));
    card.replaceChildren(box, text);
    // In a corner, where it doesn't cover what the node leads to.
    card.hidden = false;
    card.classList.remove("left");
    const node = element.getBoundingClientRect();
    const area = card.getBoundingClientRect();
    card.classList.toggle("left", node.right > area.left - 20 && node.bottom > area.top - 20);
  }

  function highlight(key) {
    for (const path of edges.values()) {
      path.classList.toggle("hovered", key !== undefined && (path.dataset.from === key || path.dataset.to === key));
    }
  }

  function empty() {
    drawn = 0;
    stack.replaceChildren();
    for (const element of objects.values()) element.remove();
    objects.clear();
    for (const path of edges.values()) path.remove();
    edges.clear();
    shownObjects.clear();
    popup.hidden = card.hidden = trailBar.hidden = true;
    smallButton.setAttribute("aria-pressed", "false");
    heapTitle.hidden = true;
    note.textContent = "Run a program and stop at a breakpoint to see its structures here.";
  }
  empty();

  return {
    show(next) {
      state = next;
      refresh();
    },
    // Call before resuming: a load that is still going would only get errors.
    cancel() {
      loading++;
    },
    // Call if resuming failed.
    resumeFailed() {
      if (state && drawn !== state.stop) refresh();
    },
    clear() {
      loading++;
      state = current = null;
      opened.clear();
      closed.clear();
      for (const key of Object.keys(windows)) delete windows[key];
      trail = [];
      limit = 0;
      small = wanted = null;
      autoFit = true;
      empty();
    },
    // Draws only what this object leads to. The key is its address in hex.
    startAt(key, label) {
      trail = [{ key, label }];
      moveTo();
    },
    setVisible(value) {
      visible = value;
      if (visible && state && drawn !== state.stop) refresh();
    },
  };
}
