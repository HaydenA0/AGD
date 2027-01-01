"use strict";

// The "Structures and links" view: the function calls on the left, the objects
// that their pointers lead to on the right, and arrows between them.
function createGraph(panel) {
  const SVG = "http://www.w3.org/2000/svg";
  const GAP_X = 70;
  const GAP_Y = 18;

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
  const fitButton = document.createElement("button");
  fitButton.className = "graph-fit";
  fitButton.textContent = "Fit";
  fitButton.title = "Show the whole drawing";
  panel.append(world, note, fitButton);

  let state = null; // the stop to draw, null if there is none
  let visible = false;
  let drawn = 0; // the stop that is drawn, 0 if none
  let loading = 0; // increases with every load, so an outdated one is dropped
  const opened = new Set(); // boxes whose links the user showed
  const closed = new Set(); // and hid
  let current = null; // { stop, values, objects, added, before } of the drawing
  const objects = new Map(); // key -> element
  const edges = new Map(); // key -> path element

  let view = { x: 0, y: 0, scale: 1 };
  let autoFit = true; // until the user moves the drawing
  let bounds = { width: 1, height: 1 };

  function load() {
    return request("/api/debug/graph", {
      method: "POST",
      body: JSON.stringify({ opened: [...opened], closed: [...closed] }),
    });
  }

  async function refresh() {
    const id = ++loading;
    if (!visible || !state) return;
    const stop = state.stop;
    try {
      const data = await load();
      if (id === loading) draw(data, stop);
    } catch (err) {
      if (id === loading) note.textContent = `Could not read the program's memory: ${err.message}`;
    }
  }

  // Changes

  function snapshot(data, stop) {
    const values = new Map();
    for (const box of [...data.calls.flatMap((c) => c.variables), ...data.objects]) {
      for (const row of box.rows) {
        values.set(`${box.key}|${row.path}`, row.unset ? null : row.cells ?? row.text);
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
    return String(old) === String(row.cells ?? row.text) ? undefined : old;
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
    element.append(span("name", title ?? row.name));
    const old = oldValue(box, row);
    if (row.cells) {
      const cells = span("cells", "");
      row.cells.forEach((text, i) => {
        const cell = span("cell", text);
        cell.title = `[${i}]`;
        if (old && old[i] !== text) {
          cell.classList.add("changed");
          cell.title += ` was ${old[i]}`;
        }
        cells.append(cell);
      });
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
        value.textContent = "● …";
        value.title += " (click to show)";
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
  function placeObjects(data, left) {
    const boxes = new Map(data.objects.map((o) => [o.key, o]));
    const next = (box) => box.rows.filter((r) => r.to && boxes.has(r.to.box)).map((r) => r.to.box);
    // main comes first, so that a list starts at its head and not at a node
    // that some function is working on.
    const fromStack = [...data.calls].reverse().flatMap((c) => c.variables).flatMap(next);
    const inner = new Set(data.objects.flatMap((o) => next(o).filter((key) => key !== o.key)));
    const starts = [...fromStack.filter((key) => !inner.has(key)), ...fromStack, ...boxes.keys()];

    const children = new Map();
    const roots = [];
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
          children.get(key).push(child);
          todo.push(child);
        }
      }
    }

    const size = new Map([...objects].map(([key, e]) => [key, { width: e.offsetWidth, height: e.offsetHeight }]));
    const bands = new Map();
    function band(key) {
      let below = -GAP_Y;
      for (const child of children.get(key)) below += band(child) + GAP_Y;
      bands.set(key, Math.max(size.get(key).height, below));
      return bands.get(key);
    }
    const places = new Map();
    function place(key, x, y) {
      const { width, height } = size.get(key);
      places.set(key, { x, y: y + (bands.get(key) - height) / 2, width, height });
      const total = children.get(key).reduce((sum, c) => sum + bands.get(c) + GAP_Y, -GAP_Y);
      let childY = y + (bands.get(key) - total) / 2;
      for (const child of children.get(key)) {
        place(child, x + width + GAP_X, childY);
        childY += bands.get(child) + GAP_Y;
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

  function drawEdges(data, places) {
    const variables = new Map([...stack.querySelectorAll(".graph-box")].map((e) => [e.dataset.key, e]));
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
        const to = find(row.to.box, row.to.path);
        const x1 = from.right;
        const x2 = to.onStack ? to.right + 3 : to.left - 2;
        // Arrows leave on the right and arrive on the left, or on the right
        // for variables, which have the objects on that side.
        const bend = Math.max(35, Math.min(140, Math.abs(x2 - x1) / 2));
        const x2Bend = to.onStack ? x2 + bend : x2 - bend;
        // An arrow to itself would be hidden behind the box, so go around it.
        const lift = box.key === row.to.box ? 60 : 0;
        const d = `M ${x1} ${from.y} C ${x1 + bend} ${from.y - lift} ${x2Bend} ${to.y - lift} ${x2} ${to.y}`;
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
    drawn = stop;
    const notes = [];
    if (data.truncated) notes.push("Only the first 150 objects are drawn.");
    if (data.overflow) notes.push("The program made too many allocations to track them all.");
    if (document.getElementById("track").checked && !data.tracked) {
      notes.push("Memory isn't tracked. The program may be statically linked.");
    }
    note.textContent = notes.join(" ");
    drawStack(data.calls);

    // What is open stays open when its links move to another variable, as they
    // do while a list is being reversed.
    for (const object of data.objects) if (object.open) opened.add(object.key);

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
      element.classList.toggle("added", current.added.has(object.key));
      element.classList.toggle("freed", object.freed !== undefined);
      element.title = describeObject(object);
      fillBox(element, object, object.title);
    }

    const left = stack.offsetWidth + 110;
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
    if (autoFit) fit();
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
  }

  function fit() {
    const margin = 16;
    const scale = Math.min(1, (panel.clientWidth - margin * 2) / bounds.width, (panel.clientHeight - margin * 2) / bounds.height);
    view = { x: margin, y: margin, scale: Math.max(scale, 0.15) };
    applyView();
  }

  fitButton.onclick = () => {
    autoFit = true;
    fit();
  };
  new ResizeObserver(() => { if (autoFit && drawn) fit(); }).observe(panel);

  panel.addEventListener("wheel", (event) => {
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
    if (event.button !== 0 || event.target === fitButton) return;
    drag = { x: event.clientX, y: event.clientY, view: { ...view }, moved: false };
  });
  panel.addEventListener("pointermove", (event) => {
    if (!drag) {
      highlight(event.target.closest(".graph-box")?.dataset.key);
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
    const box = clicked && event.target.closest(".graph-box.links");
    if (!box || !state) return;
    const { key } = box.dataset;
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
  panel.addEventListener("pointerleave", () => highlight(undefined));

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
      autoFit = true;
      empty();
    },
    setVisible(value) {
      visible = value;
      if (visible && state && drawn !== state.stop) refresh();
    },
  };
}
