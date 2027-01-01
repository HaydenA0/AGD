"use strict";

// The "Memory Map" view: the stack and globals on the left, the heap on the
// right. Memory is drawn in rows, like text, with addresses increasing to the
// right and down. Zooming in goes from blocks to fields to bytes.
function createMemoryMap(panel, openInGraph) {
  const FREED = 1, NEW = 2, CHANGED = 4, MALLOC_OWN = 8; // like in map.py
  const PAGE = 4096;

  // Sizes in the drawing, where a byte is 1 wide.
  const CELL = 2.4; // height of a row
  const PITCH = 2.9; // from one row to the next
  const HEADER = 2; // above the first section
  const SPACE = 1.2; // and below
  const STACK_ROW = 16; // bytes

  // Pixels per byte from which on there is room for more.
  const SHOW_FIELDS = 5;
  const SHOW_BYTES = 15;
  const LARGEST = 48;
  const FOLD = [8, 3]; // rows drawn of the start and end of a large block
  const GUTTER = 46; // pixels for the addresses on the left

  const COLORS = {
    background: "#1a1a1c", gap: "#232327", padding: "#2b2b30", text: "#e4e4e4", dim: "#9a9a9a",
    variable: "#2b4d6e", global: "#5e4f2a", used: "#2c6045", unknown: "#40524a", own: "#37373e",
    return: "#54437a", freed: "#5a2c2c", new: "#6fd08c", changed: "#ffc34d", freedText: "#f48771",
  };

  let state = null; // the stop to draw, null if there is none
  let visible = false;
  let drawn = 0; // the stop that is drawn, 0 if none
  let loading = 0; // increases with every load, so an outdated one is dropped
  let data = null;
  let rowBytes = 0; // of the heap. It rarely changes, so that blocks stay in place
  const unfolded = new Set(); // starts of the large blocks that are drawn completely
  let selected = null; // address of the clicked item
  let pages = new Map(); // page number -> Uint8Array, or null while unknown
  let changed = new Map(); // address -> byte at the previous stop

  function element(tag, className, text) {
    const e = document.createElement(tag);
    e.className = className;
    if (text !== undefined) e.textContent = text;
    return e;
  }

  function button(text, title, onclick) {
    const e = element("button", "", text);
    e.type = "button";
    e.title = title;
    e.onclick = onclick;
    return e;
  }

  const number = (n) => n.toLocaleString("en");
  const hex = (n) => `0x${n.toString(16)}`;
  const count = (n, word) => `${number(n)} ${word}${n === 1 ? "" : "s"}`;

  function size(bytes) {
    if (bytes < 10000) return count(bytes, "byte");
    return bytes < 1e6 ? `${(bytes / 1024).toFixed(1)} KB` : `${(bytes / 1048576).toFixed(1)} MB`;
  }

  const panes = element("div", "map-panes");
  const stackPane = createPane("Stack and globals");
  const heapPane = createPane("Heap");
  const bar = element("div", "map-bar");
  const tip = element("div", "map-tip");
  tip.hidden = true;
  const details = element("div", "map-details");
  details.hidden = true;
  const empty = element("div", "map-empty", "Run a program and stop at a breakpoint to see its memory here.");
  panes.append(stackPane.element, heapPane.element);
  panel.append(panes, bar, tip, details, empty);

  // Memory

  function firstAfter(items, address) {
    let low = 0, high = items.length;
    while (low < high) {
      const middle = (low + high) >> 1;
      if (items[middle].address <= address) low = middle + 1;
      else high = middle;
    }
    return low;
  }

  function findItem(items, address) {
    const item = items[firstAfter(items, address) - 1];
    return item && address < item.address + Math.max(item.size, 1) ? item : null;
  }

  // Returns { pane, section, item } for an address, or null.
  function locate(address) {
    for (const pane of [stackPane, heapPane]) {
      for (const section of pane.sections) {
        // A folded block can lack the address, but it is there.
        const from = section.folded ? section.items[0].address : section.start;
        if (address < from || address >= section.end) continue;
        const item = findItem(section.items, address);
        if (item) return { pane, section, item };
      }
    }
    return null;
  }

  function byteAt(address) {
    return pages.get(Math.floor(address / PAGE))?.[address % PAGE];
  }

  // Returns the bytes as a DataView, or null if they aren't loaded yet.
  function view(address, length, old = false) {
    const bytes = new Uint8Array(length);
    for (let i = 0; i < length; i++) {
      const byte = (old ? changed.get(address + i) : undefined) ?? byteAt(address + i);
      if (byte === undefined) return null;
      bytes[i] = byte;
    }
    return new DataView(bytes.buffer);
  }

  // Loads the pages from one address to another that aren't there yet.
  async function loadBytes(from, to) {
    const missing = [];
    for (let page = Math.floor(from / PAGE); page * PAGE < to && missing.length < 512; page++) {
      if (!pages.has(page)) missing.push(page);
    }
    if (!missing.length || !state || drawn !== state.stop) return;
    const first = missing[0];
    const length = missing.at(-1) - first + 1;
    const target = pages; // replaced at the next stop
    for (const page of missing) target.set(page, null);
    try {
      const response = await fetch(`/api/debug/memory?address=${first * PAGE}&count=${length * PAGE}`);
      if (!response.ok) return;
      const bytes = new Uint8Array(await response.arrayBuffer());
      for (let i = 0; i * PAGE < bytes.length; i++) target.set(first + i, bytes.subarray(i * PAGE, (i + 1) * PAGE));
      if (target === pages) redraw();
    } catch {
      // The program runs again, so these bytes are outdated anyway.
    }
  }

  // Fields

  const typeOf = (item) => (item.type >= 0 ? data.types[item.type] : null);

  function elementCount(item) {
    const type = typeOf(item);
    return type ? Math.max(1, Math.floor(item.size / type.size)) : 0;
  }

  function itemName(item) {
    if (item.name) return item.name;
    if (item.flags & MALLOC_OWN) return "malloc's own";
    const type = typeOf(item);
    if (!type) return "unknown type";
    const n = elementCount(item);
    return n > 1 ? `${type.name}[${n}]` : type.name;
  }

  // Calls draw(address, size, name, kind, type name) for the fields of the item
  // that are at least partly between two addresses.
  function eachField(item, from, to, draw) {
    const type = typeOf(item);
    if (!type) {
      if (item.text) draw(item.address, item.size, item.name, "pointer", "");
      return;
    }
    const n = elementCount(item);
    const first = Math.max(0, Math.floor((from - item.address) / type.size));
    for (let i = first; i < n; i++) {
      const start = item.address + i * type.size;
      if (start >= to) return;
      const prefix = (item.name ?? "") + (n > 1 ? `[${i}]` : "");
      for (const [offset, length, name, kind, typeName] of type.fields) {
        if (start + offset + length <= from || start + offset >= to || offset + length > item.size) continue;
        const dot = prefix && name && !name.startsWith("[") ? "." : "";
        draw(start + offset, length, prefix + dot + name, kind, typeName);
      }
    }
  }

  // Calls draw(address, size) for the unused bytes between fields.
  function eachPadding(item, from, to, draw) {
    const type = typeOf(item);
    if (!type.padding) {
      type.padding = [];
      let end = 0;
      for (const [offset, length] of type.fields) {
        if (offset > end) type.padding.push([end, offset - end]);
        end = Math.max(end, offset + length);
      }
      if (end < type.size && type.fields.length < 300) type.padding.push([end, type.size - end]);
    }
    if (!type.padding.length) return;
    for (let i = Math.max(0, Math.floor((from - item.address) / type.size)); i < elementCount(item); i++) {
      const start = item.address + i * type.size;
      if (start >= to) return;
      for (const [offset, length] of type.padding) draw(start + offset, length);
    }
  }

  function character(code) {
    return code >= 32 && code < 127 ? String.fromCharCode(code) : null;
  }

  // Returns the value as text, or "" if it isn't loaded or has no simple one.
  function valueOf(address, length, kind, typeName, old = false) {
    if (kind === "raw" || (kind === "text" && length > 4096)) return "";
    const bytes = view(address, length, old);
    if (!bytes) return "";
    if (kind === "text") {
      let text = "";
      for (let i = 0; i < length; i++) {
        const code = bytes.getUint8(i);
        if (code === 0) return `"${text}"`;
        text += character(code) ?? "·";
      }
      return `"${text}" without an end`;
    }
    if (kind === "float") {
      return length === 4 ? String(Number(bytes.getFloat32(0, true).toPrecision(7))) : String(bytes.getFloat64(0, true));
    }
    let value = 0n;
    for (let i = length - 1; i >= 0; i--) value = value << 8n | BigInt(bytes.getUint8(i));
    if (kind === "pointer") {
      if (value === 0n) return "NULL";
      const target = locate(Number(value));
      return target ? `→ ${itemName(target.item)}` : hex(value);
    }
    if (/^(_Bool|bool)$/.test(typeName)) return value ? "true" : "false";
    if (kind === "char") {
      const shown = value === 0n ? "\\0" : character(Number(value));
      return shown ? `'${shown}'` : String(BigInt.asIntN(8, value));
    }
    return String(kind === "signed" ? BigInt.asIntN(length * 8, value) : value);
  }

  function hasChanged(address, length) {
    if (!changed.size) return false;
    for (let i = 0; i < length; i++) if (changed.has(address + i)) return true;
    return false;
  }

  // Panes

  function createPane(title) {
    const root = element("div", "map-pane");
    const canvas = document.createElement("canvas");
    canvas.setAttribute("aria-label", title);
    const heading = element("div", "map-title");
    const fitButton = button("Fit", "Show all of it");
    fitButton.className = "map-fit";
    root.append(canvas, heading, fitButton);
    const context = canvas.getContext("2d");
    const pane = {
      element: root, canvas, heading, title, sections: [], width: 1, height: 1,
      x: GUTTER, y: 0, scale: 1, auto: true, // until the user moves it
    };
    let hatch = null;
    let frame = 0;
    let animation = 0;

    pane.redraw = () => {
      if (!frame) frame = requestAnimationFrame(() => { frame = 0; draw(); });
    };

    pane.fit = (whole) => {
      const width = canvas.clientWidth - GUTTER - 10;
      const height = canvas.clientHeight - 44;
      const byWidth = width / pane.width;
      // The stack is narrow, so its width decides and the rest is below.
      let scale = Math.min(byWidth, height / pane.height);
      // If using the whole width makes it readable, the rest can be below.
      if (!whole && (pane === stackPane || byWidth >= SHOW_FIELDS)) scale = pane === stackPane ? byWidth : Math.min(byWidth, Math.max(scale, 8));
      pane.scale = Math.min(Math.max(scale, 0.01), pane === stackPane ? 24 : 20);
      pane.x = GUTTER;
      pane.y = 34;
      pane.redraw();
    };

    // Moves to an address, near enough to see bytes.
    pane.zoomTo = (section, address) => {
      address = Math.max(address, section.start);
      const scale = Math.max(pane.scale, 22);
      const offset = address - section.start;
      const column = offset % section.row;
      const y = section.y + section.header + Math.floor(offset / section.row) * PITCH;
      const target = {
        scale,
        x: Math.min(GUTTER, canvas.clientWidth * 0.25 - column * scale),
        y: canvas.clientHeight * 0.35 - y * scale,
      };
      pane.auto = false;
      const from = { scale: pane.scale, x: pane.x, y: pane.y };
      const still = matchMedia("(prefers-reduced-motion: reduce)").matches;
      const start = performance.now();
      const id = ++animation;
      // The point under the target moves in a straight line while zooming.
      const point = { x: column + 1, y: y + 1 };
      const screen = (v) => ({ x: point.x * v.scale + v.x, y: point.y * v.scale + v.y });
      const a = screen(from), b = screen(target);
      function step(now) {
        if (id !== animation) return;
        const t = still ? 1 : Math.min(1, Math.max(0, (now - start) / 350));
        const ease = 1 - (1 - t) ** 3;
        pane.scale = from.scale * (target.scale / from.scale) ** ease;
        pane.x = a.x + (b.x - a.x) * ease - point.x * pane.scale;
        pane.y = a.y + (b.y - a.y) * ease - point.y * pane.scale;
        pane.redraw();
        if (t < 1) requestAnimationFrame(step);
      }
      requestAnimationFrame(step);
    };

    // Returns { section, item, address } at a point of the canvas, or null.
    pane.at = (px, py) => {
      const x = Math.floor((px - pane.x) / pane.scale);
      const y = (py - pane.y) / pane.scale;
      for (const section of pane.sections) {
        const inner = y - section.y - section.header;
        if (inner < 0 || inner >= section.rows * PITCH || x < 0 || x >= section.row) continue;
        const address = section.start + Math.floor(inner / PITCH) * section.row + x;
        return { section, address, item: findItem(section.items, address) };
      }
      return null;
    };

    function text(value, x, y, width, color, bold) {
      if (!value || width < 8) return;
      const font = `${bold ? "600 " : ""}11px monospace`;
      if (context.font !== font) context.font = font;
      const room = Math.floor(width / 6.7);
      if (value.length > room) {
        if (room < 3) return;
        value = `${value.slice(0, room - 1)}…`;
      }
      context.fillStyle = color;
      context.fillText(value, x, y);
    }

    function draw() {
      const ratio = devicePixelRatio || 1;
      const width = canvas.clientWidth, height = canvas.clientHeight;
      if (!width || !height) return;
      if (canvas.width !== Math.round(width * ratio) || canvas.height !== Math.round(height * ratio)) {
        canvas.width = Math.round(width * ratio);
        canvas.height = Math.round(height * ratio);
      }
      context.setTransform(ratio, 0, 0, ratio, 0, 0);
      context.fillStyle = COLORS.background;
      context.fillRect(0, 0, width, height);
      context.textBaseline = "middle";
      if (!hatch) {
        const tile = new OffscreenCanvas(6, 6);
        const pen = tile.getContext("2d");
        pen.strokeStyle = "#ffffff1c";
        pen.beginPath();
        for (const d of [-6, 0, 6]) { pen.moveTo(d, 6); pen.lineTo(d + 6, 0); }
        pen.stroke();
        hatch = context.createPattern(tile, "repeat");
      }
      for (const section of pane.sections) drawSection(section, width, height);
    }

    function drawSection(section, width, height) {
      const { scale } = pane;
      const top = pane.y + section.y * scale;
      const rowsTop = top + section.header * scale;
      const bottom = rowsTop + section.rows * PITCH * scale;
      if (bottom < 0 || top > height) return;
      const first = Math.max(0, Math.floor(-rowsTop / (PITCH * scale)));
      const last = Math.min(section.rows - 1, Math.floor((height - rowsTop) / (PITCH * scale)));
      const cell = Math.max(CELL * scale, 1);
      const from = section.start + first * section.row;
      const to = Math.min(section.end, section.start + (last + 1) * section.row);
      const clipLeft = Math.max(0, Math.floor(-pane.x / scale));
      const clipRight = Math.min(section.row, Math.ceil((width - pane.x) / scale));

      // Calls paint(x, y, width, address, bytes) for each row of a range.
      function pieces(address, length, paint) {
        let at = Math.max(address, from);
        const end = Math.min(address + length, to);
        while (at < end) {
          const offset = at - section.start;
          const column = offset % section.row;
          const n = Math.min(section.row - column, end - at);
          if (column < clipRight && column + n > clipLeft) {
            paint(pane.x + column * scale, rowsTop + Math.floor(offset / section.row) * PITCH * scale, n * scale, at, n);
          }
          at += n;
        }
      }

      if (scale >= 1) {
        pieces(section.start, section.end - section.start, (x, y, w) => {
          context.fillStyle = COLORS.gap;
          context.fillRect(x, y, w, cell);
        });
      }
      if (last >= first && scale >= SHOW_FIELDS) loadBytes(from, to);

      const { items } = section;
      let i = Math.max(0, firstAfter(items, from) - 1);
      for (; i < items.length && items[i].address < to; i++) drawItem(section, items[i], pieces, cell);

      // What changed is drawn last and never too small to see.
      i = Math.max(0, firstAfter(items, from) - 1);
      for (; i < items.length && items[i].address < to; i++) {
        const item = items[i];
        const color = item.address === selected ? "#ffffff" : item.flags & NEW ? COLORS.new : item.flags & CHANGED ? COLORS.changed : null;
        if (!color) continue;
        const large = item.size * scale > 400;
        pieces(item.address, item.size, (x, y, w) => {
          if (large && cell < 6) {
            context.fillStyle = `${color}50`;
            context.fillRect(x, y, w, PITCH * scale);
          } else if (w < 6 || cell < 6) {
            context.fillStyle = color;
            context.fillRect(x - 1, y - 1, Math.max(w, 1) + 2, cell + 2);
          } else {
            context.strokeStyle = color;
            context.lineWidth = 2;
            context.strokeRect(x + 1, y + 1, w - 2, cell - 2);
          }
        });
      }

      if (scale < SHOW_FIELDS) {
        // In a large block, it is only these bytes.
        context.fillStyle = COLORS.changed;
        for (const [address, old] of data.changes) {
          pieces(address, old.length / 2, (x, y, w) => context.fillRect(x - 1, y - 1, Math.max(w, 2) + 2, cell + 2));
        }
      }

      if (PITCH * scale >= 14) {
        if (pane.x < GUTTER) {
          context.fillStyle = COLORS.background;
          context.fillRect(0, Math.max(rowsTop, 0), GUTTER, bottom - Math.max(rowsTop, 0));
        }
        for (let row = first; row <= last; row++) {
          const label = `…${(section.start + row * section.row).toString(16).slice(-4)}`;
          text(label, Math.max(pane.x - GUTTER + 6, 4), rowsTop + row * PITCH * scale + cell / 2, GUTTER, "#77777c");
        }
      }
      if (section.header * scale >= 12) {
        // It stays in sight while its rows are.
        const y = Math.min(Math.max(top + section.header * scale - 9, 40), bottom - 8);
        const x = Math.max(pane.x, 6);
        context.font = "600 12px monospace";
        const length = context.measureText(section.title).width;
        context.fillStyle = `${COLORS.background}d0`;
        context.fillRect(x - 3, y - 9, length + 10 + section.note.length * 6.7, 18);
        context.fillStyle = section.isNew ? COLORS.new : COLORS.text;
        context.fillText(section.title, x, y);
        text(section.note, x + length + 8, y, width, COLORS.dim);
      }
    }

    function colorOf(item) {
      if (item.flags & FREED) return COLORS.freed;
      if (item.flags & MALLOC_OWN) return COLORS.own;
      if (item.text) return COLORS.return;
      if (item.unset) return COLORS.padding;
      if (item.area === "stack") return COLORS.variable;
      if (item.area === "globals") return COLORS.global;
      return item.type >= 0 ? COLORS.used : COLORS.unknown;
    }

    function drawItem(section, item, pieces, cell) {
      const { scale } = pane;
      const color = colorOf(item);
      const detailed = scale >= SHOW_FIELDS;
      const inset = scale * 8 >= 4 ? 1 : 0; // separates neighbors
      const typed = item.type >= 0 || item.text;
      pieces(item.address, item.size, (x, y, w) => {
        context.fillStyle = detailed && typed ? COLORS.padding : color;
        context.fillRect(x, y, Math.max(w - inset, 0.5), cell);
        if ((detailed && typed) || (item.flags & FREED && cell > 4)) {
          context.fillStyle = hatch;
          context.fillRect(x, y, w - inset, cell);
        }
      });
      if (!detailed) {
        if (cell >= 13) {
          // On the widest of its rows
          let best = null;
          pieces(item.address, item.size, (x, y, w) => { if (!best || w > best.w) best = { x, y, w }; });
          if (best && best.w > 24) text(itemName(item), Math.max(best.x + 4, 4), best.y + cell / 2, best.w - 8, COLORS.text);
        }
        return;
      }
      const textColor = item.flags & FREED ? COLORS.freedText : item.unset ? COLORS.dim : COLORS.text;
      const showBytes = scale >= SHOW_BYTES;
      if (showBytes) drawBytes(item.address, item.size, pieces, cell, COLORS.dim, !typed);
      const from = section.start + Math.max(0, Math.floor((-pane.y / scale - section.y - section.header) / PITCH)) * section.row;
      const to = from + (Math.ceil(canvas.clientHeight / (PITCH * scale)) + 1) * section.row;
      if (showBytes && item.type >= 0) {
        eachPadding(item, from, to, (address, length) => {
          pieces(address, length, (x, y, w) => text("padding", x + 4, y + cell * 0.18, w >= 54 ? w : 0, COLORS.dim));
        });
      }
      eachField(item, from, to, (address, length, name, kind, typeName) => {
        const isChanged = hasChanged(address, length);
        const value = item.unset ? "not set yet" : item.text && item.name === "return address" ? `→ ${item.text}` : valueOf(address, length, kind, typeName);
        let firstPiece = true;
        pieces(address, length, (x, y, w, at, n) => {
          context.fillStyle = color;
          context.fillRect(x, y, w - 1, cell);
          if (item.flags & FREED) {
            context.fillStyle = hatch;
            context.fillRect(x, y, w - 1, cell);
          }
          const left = Math.max(x + 4, 4);
          const room = x + w - left - 4;
          const valueColor = isChanged ? COLORS.changed : textColor;
          if (showBytes) {
            if (at === address) label(name, left, y + cell * 0.18, room);
            drawBytes(at, n, pieces, cell, textColor, false);
            if (firstPiece) text(value, left, y + cell * 0.82, room, valueColor, true);
          } else if (firstPiece) {
            // The value matters more if there isn't room for both.
            const both = cell >= 26;
            if (both) label(name, left, y + cell * 0.28, room);
            if (value.length * 6.7 <= room || both || !name) text(value, left, y + cell * (both ? 0.72 : 0.5), room, valueColor, true);
            else label(name, left, y + cell * 0.5, room);
          }
          firstPiece = false;
        });
      });
    }

    // Draws the name of a field, without what it belongs to if that doesn't fit.
    function label(name, x, y, room) {
      text(name.length * 6.7 > room ? name.slice(name.lastIndexOf(".") + 1) : name, x, y, room, "#9cdcfe");
    }

    function drawBytes(address, length, pieces, cell, color, letters) {
      pieces(address, length, (x, y, w, at, n) => {
        const firstByte = Math.max(0, Math.floor(-x / pane.scale));
        for (let i = firstByte; i < n; i++) {
          const left = x + i * pane.scale;
          if (left > canvas.clientWidth) break;
          const byte = byteAt(at + i);
          if (changed.has(at + i)) {
            context.fillStyle = "#ffc34d50";
            context.fillRect(left, y + cell * 0.34, pane.scale - 1, cell * 0.32);
          }
          const middle = left + (pane.scale - 13.2) / 2;
          text(byte === undefined ? "··" : byte.toString(16).padStart(2, "0"), middle, y + cell * 0.5, 14, changed.has(at + i) ? COLORS.changed : color);
          const letter = letters && byte !== undefined && character(byte);
          if (letter) text(letter, middle + 3, y + cell * 0.82, 10, COLORS.text);
        }
      });
    }

    // Moving around

    fitButton.onclick = () => {
      animation++;
      pane.auto = true;
      pane.fit(true);
    };
    new ResizeObserver(() => {
      if (pane.auto && drawn) pane.fit();
      else pane.redraw();
    }).observe(root);

    canvas.addEventListener("wheel", (event) => {
      event.preventDefault();
      if (!drawn) return;
      animation++;
      pane.auto = false;
      const pixels = event.deltaMode === WheelEvent.DOM_DELTA_PIXEL ? event.deltaY : event.deltaY * 30;
      const scale = Math.min(LARGEST, Math.max(0.01, pane.scale * Math.exp(-pixels / 300)));
      // Keeps what is under the pointer in place.
      pane.x = event.offsetX - (event.offsetX - pane.x) * (scale / pane.scale);
      pane.y = event.offsetY - (event.offsetY - pane.y) * (scale / pane.scale);
      pane.scale = scale;
      tip.hidden = true;
      pane.redraw();
    }, { passive: false });

    let drag = null; // { x, y, left, top, moved } while a button is held
    canvas.addEventListener("pointerdown", (event) => {
      if (event.button !== 0) return;
      animation++;
      drag = { x: event.clientX, y: event.clientY, left: pane.x, top: pane.y, moved: false };
    });
    canvas.addEventListener("pointermove", (event) => {
      if (!drag) {
        showTip(pane, event);
        return;
      }
      const dx = event.clientX - drag.x, dy = event.clientY - drag.y;
      if (!drag.moved && Math.hypot(dx, dy) < 4) return;
      if (!drag.moved) canvas.setPointerCapture(event.pointerId);
      drag.moved = true;
      pane.auto = false;
      tip.hidden = true;
      pane.x = drag.left + dx;
      pane.y = drag.top + dy;
      pane.redraw();
    });
    canvas.addEventListener("pointerup", (event) => {
      const clicked = drag && !drag.moved;
      drag = null;
      if (!clicked || !drawn) return;
      const y = (event.offsetY - pane.y) / pane.scale;
      const header = pane.sections.find((s) => s.fold && y >= s.y - SPACE && y < s.y + s.header);
      if (header) toggleFold(header);
      else select(pane.at(event.offsetX, event.offsetY));
    });
    canvas.addEventListener("pointercancel", () => { drag = null; });
    canvas.addEventListener("pointerleave", () => { tip.hidden = true; });
    canvas.addEventListener("dblclick", (event) => {
      const hit = pane.at(event.offsetX, event.offsetY);
      if (hit?.item) pane.zoomTo(hit.section, hit.address);
    });
    return pane;
  }

  function redraw() {
    stackPane.redraw();
    heapPane.redraw();
  }

  // Explaining

  function describePlace(index) {
    const { path, line, function: name } = data.places[index];
    return path ? `${path}:${line} in ${name}` : `${name} (library)`;
  }

  // Returns lines about an item, or about the memory between items.
  function describe({ section, item, address }) {
    if (!item) {
      if (section.area === "heap") return ["Between blocks", "malloc keeps the size of the next block here, or this is free"];
      return [`Part of ${section.title}`, "No variable is here: space for alignment or for the compiler's own use"];
    }
    const lines = [itemName(item)];
    if (item.text) lines.push(item.name === "return address" ? `Goes back to ${item.text}` : `Tells ${item.text}`);
    const type = typeOf(item);
    lines.push(`${type && item.name ? `${type.name}, ` : ""}${size(item.size)} at ${hex(item.address)}`);
    if (item.unset) lines.push("Not set yet: these bytes are left over");
    if (item.flags & NEW) lines.push("New since the previous stop");
    if (item.flags & CHANGED) lines.push("Changed since the previous stop");
    if (item.allocated >= 0) lines.push(`Allocated at ${describePlace(item.allocated)}`);
    if (item.freed >= 0) lines.push(`Freed at ${describePlace(item.freed)}`);
    else if (item.flags & FREED) lines.push("Freed");
    if (section.area === "heap" && !type && !(item.flags & MALLOC_OWN)) lines.push("No variable leads here with a type");
    if (type && item.size < type.size) lines.push(`Too small: one ${type.name} takes ${type.size} bytes`);
    return lines;
  }

  // Returns the field at the address as { name, value, kind, pointer }, or null.
  function fieldAt(item, address) {
    let found = null;
    eachField(item, address, address + 1, (start, length, name, kind, typeName) => {
      const value = valueOf(start, length, kind, typeName);
      const old = hasChanged(start, length) ? valueOf(start, length, kind, typeName, true) : "";
      const word = kind === "pointer" ? view(start, 8) : null;
      found = { name, value, old, typeName, length, target: word ? Number(word.getBigUint64(0, true)) : 0 };
    });
    return found;
  }

  function showTip(pane, event) {
    const hit = drawn ? pane.at(event.offsetX, event.offsetY) : null;
    tip.hidden = !hit;
    pane.canvas.style.cursor = hit?.item ? "pointer" : "";
    if (!hit) return;
    const lines = describe(hit);
    const rows = [element("strong", "", lines[0]), ...lines.slice(1).map((l) => element("div", "", l))];
    if (hit.item && pane.scale >= SHOW_FIELDS && !hit.item.text) {
      const field = fieldAt(hit.item, hit.address);
      if (field?.name) {
        rows.push(element("div", "field", `${field.name}${field.value ? ` = ${field.value}` : ""}`));
        if (field.old) rows.push(element("div", "changed", `was ${field.old}`));
      } else if (!field && hit.item.type >= 0) {
        rows.push(element("div", "field", "Padding: the next field needs an aligned address, or the block has bytes left"));
      }
    }
    tip.replaceChildren(...rows);
    const area = panel.getBoundingClientRect();
    const x = event.clientX - area.x + 14;
    const y = event.clientY - area.y + 14;
    tip.style.left = `${Math.max(4, Math.min(x, panel.clientWidth - tip.offsetWidth - 6))}px`;
    tip.style.top = `${y + tip.offsetHeight > panel.clientHeight - 4 ? Math.max(4, y - tip.offsetHeight - 24) : y}px`;
  }

  // Shows what was clicked in the corner, with what can be done with it.
  function select(hit) {
    selected = hit?.item ? hit.item.address : null;
    tip.hidden = true;
    redraw();
    if (!hit?.item) {
      details.hidden = true;
      return;
    }
    const { item, section } = hit;
    const pane = section.area === "heap" ? heapPane : stackPane;
    const lines = describe(hit);
    const close = button("×", "Close", () => select(null));
    close.className = "map-close";
    const actions = element("div", "map-actions");
    actions.append(button("Bytes", "Zoom in until the bytes are readable", () => pane.zoomTo(section, item.address)));
    const field = pane.scale >= SHOW_FIELDS ? fieldAt(item, hit.address) : null;
    const target = field?.target ? locate(field.target) : null;
    if (target) {
      actions.append(button(`Go to ${itemName(target.item)}`, `Where ${field.name} points to, ${hex(field.target)}`, () => {
        select({ ...target, address: field.target });
        target.pane.zoomTo(target.section, field.target);
      }));
    }
    if (section.area === "heap" && item.type >= 0) {
      actions.append(button("Show its links", "Open it in Structures and links", () => {
        openInGraph(item.address.toString(16), itemName(item));
      }));
    }
    const title = element("strong", "", lines[0]);
    details.replaceChildren(close, title, ...lines.slice(1).map((l) => element("div", "", l)));
    if (field?.name && field.name !== item.name) {
      details.append(element("div", "field", `${field.name}${field.value ? ` = ${field.value}` : ""}`));
    }
    details.append(actions);
    details.hidden = false;
  }

  // Drawing a stop

  function buildSections() {
    const aligned = (address, row) => Math.floor(address / row) * row;
    const sections = data.calls.map((call) => ({
      area: "stack", key: `${call.name} ${call.end}`, title: call.name, isNew: call.new === true,
      note: [call.line ? `line ${call.line}` : "library", size(call.end - call.start)].join(", "),
      start: aligned(call.start, STACK_ROW), end: call.end, row: STACK_ROW,
      items: call.variables.map((v) => ({ flags: 0, allocated: -1, freed: -1, area: "stack", ...v })),
    }));
    if (data.moreCalls && sections.length) sections.at(-1).note += ", more calls follow";
    // Globals that are far apart get sections of their own.
    let globals = null;
    for (const v of data.globals) {
      if (!globals || v.address - globals.end > 64) {
        globals = {
          area: "globals", key: `globals ${v.address}`, title: "Globals", note: "", isNew: false,
          start: aligned(v.address, STACK_ROW), end: 0, row: STACK_ROW, items: [],
        };
        sections.push(globals);
      }
      globals.items.push({ flags: 0, allocated: -1, freed: -1, area: "globals", ...v });
      globals.end = v.address + v.size;
    }

    const { address, size: sizes, flags, type, allocated, freed } = data.blocks;
    const blocks = address.map((a, i) => ({
      address: a, size: sizes[i], flags: flags[i], type: type[i], allocated: allocated[i], freed: freed[i], area: "heap",
    }));
    // Single large blocks have memory of their own. They would make everything
    // else tiny, so only their ends are drawn at first.
    const isLarge = ([start, end]) => end - start > 65536 && firstAfter(blocks, end - 1) - firstAfter(blocks, start) === 1;
    const total = data.segments.reduce((sum, s) => sum + (isLarge(s) ? 2048 : s[1] - s[0]), 0);
    // So many bytes in a row that the heap has the shape of its pane. As a
    // power of two, addresses line up in columns.
    const shape = heapPane.canvas.clientWidth / Math.max(heapPane.canvas.clientHeight, 1) || 1;
    const ideal = total < 4096 ? 32 : Math.max(64, 2 ** Math.round(Math.log2(Math.sqrt(Math.max(total, 1) * PITCH * shape))));
    if (!rowBytes || ideal >= rowBytes * 4 || ideal * 4 <= rowBytes) rowBytes = ideal;
    let i = 0;
    const heap = data.segments.flatMap(([start, end], n) => {
      const items = [];
      while (i < blocks.length && blocks[i].address < end) items.push(blocks[i++]);
      const section = {
        area: "heap", key: `heap ${start}`, title: "Heap", isNew: false,
        note: n === 0 && data.rest ? `then ${size(data.rest)} never used` : "",
        start, end, row: rowBytes, items,
      };
      if (!isLarge([start, end])) return [section];
      section.title = "Large block";
      section.fold = start;
      section.note = `${itemName(items[0])}, ${size(items[0].size)}`;
      const [top, bottom] = FOLD.map((rows) => rows * rowBytes);
      if (unfolded.has(start) || end - start <= (top + bottom) * 2) return [section];
      const last = start + Math.floor((end - start - bottom) / rowBytes) * rowBytes;
      return [
        { ...section, end: start + top },
        { ...section, key: `end ${start}`, title: `⋯ ${size(last - start - top)} hidden ⋯`, note: "click to show", start: last, folded: true },
      ];
    });
    return [sections, heap];
  }

  function toggleFold(section) {
    if (!unfolded.delete(section.fold)) unfolded.add(section.fold);
    const keep = heapPane.auto;
    heapPane.auto = false; // stay where the user clicked
    place(heapPane, buildSections()[1]);
    heapPane.auto = keep;
  }

  function place(pane, sections) {
    // Keeps what the user looks at in place when there are new calls above it.
    const middle = (pane.canvas.clientHeight / 2 - pane.y) / pane.scale;
    const anchor = pane.sections.findLast((s) => s.y <= middle) ?? pane.sections[0];
    let y = 0;
    for (const section of sections) {
      section.y = y;
      // In the heap, tall enough to read when all of it is shown.
      section.header = section.area !== "heap" || y === 0 ? HEADER : Math.max(3.6, section.row * 0.055);
      section.rows = Math.max(1, Math.ceil((section.end - section.start) / section.row));
      y += section.header + section.rows * PITCH + SPACE;
    }
    pane.sections = sections;
    pane.width = Math.max(1, ...sections.map((s) => s.row));
    pane.height = Math.max(1, y);
    const same = anchor && sections.find((s) => s.key === anchor.key);
    if (pane.auto) pane.fit();
    else if (same) pane.y -= (same.y - anchor.y) * pane.scale;
    pane.redraw();
  }

  function drawBar() {
    const used = { blocks: 0, bytes: 0 }, freed = { blocks: 0, bytes: 0 };
    const { size: sizes, flags } = data.blocks;
    for (let i = 0; i < sizes.length; i++) {
      if (flags[i] & MALLOC_OWN) continue;
      const sum = flags[i] & FREED ? freed : used;
      sum.blocks++;
      sum.bytes += sizes[i];
    }
    const key = (color, text) => {
      const e = element("span", "map-key", text);
      e.style.setProperty("--color", color);
      return e;
    };
    heapPane.heading.textContent = `Heap: ${count(used.blocks, "block")}, ${size(used.bytes)}`;
    stackPane.heading.textContent = "Stack and globals";
    bar.replaceChildren(
      key(COLORS.used, "used"), key(COLORS.freed, `freed${freed.blocks ? ` (${number(freed.blocks)})` : ""}`),
      key(COLORS.unknown, "unknown type"), key(COLORS.new, "new"), key(COLORS.changed, "changed"), key(COLORS.return, "return address"));
    const notes = [];
    if (!data.tracked) notes.push("Some freed blocks can look used. Track memory shows all of them.");
    if (data.overflow) notes.push("Too many allocations to track them all.");
    if (data.moreChanges) notes.push("Too much memory to mark everything that changed.");
    bar.append(element("span", "map-note", notes.join(" ")));
    bar.lastChild.title = notes.join(" ");
  }

  async function refresh() {
    const id = ++loading;
    if (!visible || !state) return;
    const { stop } = state;
    try {
      const next = await request("/api/debug/map");
      if (id !== loading) return;
      data = next;
      drawn = stop;
      pages = new Map();
      changed = new Map();
      for (const [address, old] of data.changes) {
        for (let i = 0; i * 2 < old.length; i++) changed.set(address + i, parseInt(old.slice(i * 2, i * 2 + 2), 16));
      }
      for (const call of data.calls) {
        for (const v of call.variables) if (hasChanged(v.address, v.size)) v.flags = CHANGED;
      }
      for (const v of data.globals) if (hasChanged(v.address, v.size)) v.flags = CHANGED;
      empty.hidden = true;
      panes.hidden = bar.hidden = tip.hidden = false;
      tip.hidden = true;
      const [stack, heap] = buildSections();
      place(stackPane, stack);
      place(heapPane, heap);
      drawBar();
      // What the details say may be outdated.
      select(selected === null ? null : locate(selected) && { ...locate(selected), address: selected });
    } catch (err) {
      if (id !== loading) return;
      empty.hidden = false;
      empty.textContent = `Could not read the program's memory: ${err.message}`;
    }
  }

  function clear() {
    drawn = 0;
    data = selected = null;
    rowBytes = 0;
    unfolded.clear();
    pages = new Map();
    changed = new Map();
    for (const pane of [stackPane, heapPane]) {
      pane.sections = [];
      pane.auto = true;
    }
    panes.hidden = bar.hidden = tip.hidden = details.hidden = true;
    empty.hidden = false;
    empty.textContent = "Run a program and stop at a breakpoint to see its memory here.";
  }
  clear();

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
      state = null;
      clear();
    },
    setVisible(value) {
      visible = value;
      if (visible && state && drawn !== state.stop) refresh();
    },
  };
}
