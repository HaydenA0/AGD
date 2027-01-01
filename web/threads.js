"use strict";

// What every thread did over time, above the source code. The chosen thread or
// core, and the chosen stretch of time, decide what the source code shows.
function createThreads(jump, { isShown, onShow, onSelect }) {
  const section = document.getElementById("threads");
  const toggle = document.getElementById("show-threads");
  const names = document.getElementById("threads-names");
  const canvas = document.getElementById("threads-canvas");
  const scroll = document.getElementById("threads-scroll");
  const busyCanvas = document.querySelector("#threads-busy canvas");
  const busyLabel = document.querySelector("#threads-busy span");
  const clear = document.getElementById("threads-clear");
  const hint = document.getElementById("threads-hint");
  const gainsLine = document.getElementById("threads-gains");
  const key = document.getElementById("threads-key");
  const tip = document.getElementById("threads-tip");
  const shareStyles = document.head.appendChild(document.createElement("style"));
  const AXIS = 18, ROW = 20, BAR = 14;
  const INK = "#cccccc", MUTED = "#9d9d9d";

  let picture = null; // from the server
  let available = false; // whether there are several threads
  let visible = false; // whether a profile is on display
  let rows = "threads"; // or cores
  let chosen = null; // index of a thread, or number of a core
  let range = null; // [from, to] in ms
  let pointer = null; // { x, row } under the mouse
  let drag = null; // { x, row } where the button went down
  let latest = 0;

  const styles = getComputedStyle(document.documentElement);
  const colors = [...Array(8).keys()].map((i) => styles.getPropertyValue(`--thread-${i}`).trim());
  const other = styles.getPropertyValue("--thread-other").trim();
  const colorOf = (slot) => colors[slot] ?? other;
  const thread = (index) => picture.threads.find((t) => t.index === index);
  const list = () => rows === "threads" ? picture.threads : picture.cores;
  const idOf = (row) => rows === "threads" ? row.index : row.core;
  const nameOf = (row) => rows === "threads" ? row.name : `core ${row.core}`;
  const bytes = (text) => Uint8Array.from(atob(text), (c) => c.charCodeAt(0));
  const seconds = (ms) => picture.ms >= 1000 ? `${(ms / 1000).toFixed(2)} s` : formatMs(ms, ms < 10);

  // Diagonal lines in a color
  const hatches = new Map();
  function hatch(context, color) {
    if (!hatches.has(color)) {
      const tile = document.createElement("canvas");
      tile.width = tile.height = 6;
      const c = tile.getContext("2d");
      c.strokeStyle = color;
      c.lineWidth = 1.5;
      c.beginPath();
      for (const x of [-6, 0, 6]) {
        c.moveTo(x, 6);
        c.lineTo(x + 6, 0);
      }
      c.stroke();
      hatches.set(color, context.createPattern(tile, "repeat"));
    }
    return hatches.get(color);
  }

  // Makes the canvas as sharp as the screen, and returns its context.
  function prepare(target, width, height) {
    const ratio = window.devicePixelRatio || 1;
    target.style.height = `${height}px`;
    target.width = Math.round(width * ratio);
    target.height = Math.round(height * ratio);
    const context = target.getContext("2d");
    context.scale(ratio, ratio);
    context.font = "11px system-ui, sans-serif";
    context.textBaseline = "middle";
    return context;
  }

  // The mean of the buckets that are behind a column of pixels
  function mean(parts, x, width) {
    const from = Math.floor(x * parts.length / width), to = Math.max(from + 1, Math.floor((x + 1) * parts.length / width));
    let sum = 0;
    for (let i = from; i < to; i++) sum += parts[i];
    return sum / (to - from) / 255;
  }

  function drawRange(context, width, height) {
    if (!range) return;
    const [from, to] = range.map((ms) => ms / picture.ms * width);
    context.fillStyle = "rgba(30, 30, 30, 0.65)";
    context.fillRect(0, 0, from, height);
    context.fillRect(to, 0, width - to, height);
    context.fillStyle = INK;
    context.fillRect(from, 0, 1, height);
    context.fillRect(to - 1, 0, 1, height);
  }

  function draw() {
    if (!picture || section.hidden || !isShown) return;
    const width = canvas.clientWidth, height = AXIS + ROW * list().length;
    if (!width) return;
    const c = prepare(canvas, width, height);
    const x = (ms) => ms / picture.ms * width;

    // Round numbers, not too close to each other
    const least = picture.ms * 70 / width;
    const size = 10 ** Math.floor(Math.log10(least));
    const step = [1, 2, 5, 10].map((n) => n * size).find((n) => n >= least);
    c.fillStyle = MUTED;
    for (let ms = 0; ms <= picture.ms; ms += step) {
      const text = step >= 1000 ? `${Math.round(ms / 1000)} s` : picture.ms >= 1000 ? `${+(ms / 1000).toFixed(3)} s` : `${+ms.toFixed(3)} ms`;
      c.fillStyle = "#333333";
      c.fillRect(Math.round(x(ms)), AXIS - 4, 1, height);
      c.fillStyle = MUTED;
      if (x(ms) + c.measureText(text).width + 4 < width) c.fillText(text, x(ms) + 3, AXIS / 2);
    }

    list().forEach((row, i) => {
      const top = AXIS + i * ROW + (ROW - BAR) / 2, id = idOf(row);
      c.globalAlpha = chosen === null || chosen === id ? 1 : 0.35;
      if (chosen === id) {
        c.fillStyle = "#37373d";
        c.fillRect(0, AXIS + i * ROW, width, ROW);
      }
      const began = row.beganMs ?? 0, ended = row.endedMs ?? picture.ms;
      const own = rows === "threads" ? colorOf(row.color) : null;
      c.fillStyle = own ?? other;
      c.globalAlpha *= 0.35;
      c.fillRect(x(began), top + BAR / 2, Math.max(1, x(ended) - x(began)), 1); // idle
      c.globalAlpha /= 0.35;
      for (let px = Math.floor(x(began)); px < Math.min(width, x(ended) + 1); px++) {
        // From the bottom up: running, and what it waited for
        const running = mean(row.runningParts, px, width) * BAR;
        if (running > 0) {
          const bucket = Math.floor(px * row.runningParts.length / width);
          c.fillStyle = own ?? colorOf(row.colors[bucket]);
          const tall = Math.max(1, running);
          c.fillRect(px, top + BAR - tall, 1, tall);
        }
        if (!own) continue;
        const locked = mean(row.lockedParts, px, width) * BAR;
        if (locked > 0.5) {
          c.fillStyle = hatch(c, own);
          c.fillRect(px, top + BAR - running - locked, 1, locked);
        }
        const ready = mean(row.readyParts, px, width) * BAR;
        if (ready > 0.5) {
          const alpha = c.globalAlpha;
          c.globalAlpha = alpha * 0.4;
          c.fillStyle = own;
          c.fillRect(px, top + BAR - running - locked - ready, 1, ready);
          c.globalAlpha = alpha;
        }
      }
      if (row.busyMs > 0) { // where it was finished
        const at = x(row.finishedMs);
        c.fillStyle = INK;
        c.fillRect(Math.min(width - 2, at), top - 2, 2, BAR + 4);
        const text = seconds(row.finishedMs);
        if (at + c.measureText(text).width + 12 < width) c.fillText(text, at + 6, top + BAR / 2);
      }
      c.globalAlpha = 1;
    });
    drawRange(c, width, height);
    if (pointer) {
      c.fillStyle = "rgba(204, 204, 204, 0.5)";
      c.fillRect(pointer.x, 0, 1, height);
    }

    const most = Math.max(1, ...picture.busy), tall = 28;
    const b = prepare(busyCanvas, width, tall);
    b.fillStyle = "#6e7681";
    const scaled = picture.busy.map((n) => 255 * n / most);
    for (let px = 0; px < width; px++) {
      const h = mean(scaled, px, width) * (tall - 4);
      b.fillRect(px, tall - h, 1, h);
    }
    drawRange(b, width, tall);
    if (pointer) {
      b.fillStyle = "rgba(204, 204, 204, 0.5)";
      b.fillRect(pointer.x, 0, 1, tall);
    }
  }

  function showNames() {
    names.replaceChildren(...list().map((row) => {
      const button = document.createElement("button");
      button.type = "button";
      button.className = idOf(row) === chosen ? "selected" : "";
      if (rows === "threads") {
        const dot = document.createElement("i");
        dot.style.background = colorOf(row.color);
        button.append(dot);
      }
      const name = document.createElement("span"), busy = document.createElement("span");
      name.className = "name";
      name.textContent = nameOf(row);
      busy.className = "busy";
      busy.textContent = row.busyMs > 0 ? seconds(row.busyMs) : "unused";
      button.append(name, busy);
      button.title = row.busyMs > 0 ? `Ran for ${seconds(row.busyMs)}${row.lockedMs ? `, waited ${seconds(row.lockedMs)} for locks` : ""}, finished at ${seconds(row.finishedMs)}` : "";
      button.setAttribute("aria-pressed", idOf(row) === chosen);
      button.onclick = () => choose(idOf(row) === chosen ? null : idOf(row), range);
      return button;
    }));
    key.hidden = rows === "threads"; // there the rows have the names
    key.replaceChildren(...picture.threads.filter((t) => t.color >= 0).flatMap((t) => {
      const dot = document.createElement("i");
      dot.style.background = colorOf(t.color);
      return [dot, t.name];
    }));
    key.title = picture.threads.filter((t) => t.color >= 0).map((t) => t.name).join(", ");
    const most = Math.max(...picture.busy);
    busyLabel.textContent = `Running at once: up to ${Math.round(most)}`;
    hint.textContent = picture.hidden ? `${many(picture.hidden, "thread")} with less work not shown` : "Click a row to see its code. Drag to choose a stretch of time.";
  }

  const REASONS = {
    "waiting for locks": "Threads waited for a lock while cores were free.",
    "only main ran": "Only the main thread ran, and the others had nothing to do yet or any more.",
    "uneven work": "Threads were finished with their work while others still ran.",
    "threads shared a core": "A thread waited for its turn on a core while another core was free.",
    "threads were idle": "Threads slept or waited for something else than a lock, such as a message or another thread.",
    "fewer threads than cores": "There were not enough threads to use all cores.",
  };

  // How much faster it could be, and what the time was lost to
  function showGains() {
    const { cores, busy, bestMs, lost } = picture.gains;
    const most = lost.length ? ` · most time lost to ${lost[0].reason}` : "";
    toggle.textContent = `${busy.toFixed(1)} of ${cores} cores busy on average · evenly split: at best ${seconds(bestMs)} instead of ${seconds(picture.ms)}${isShown ? "" : most}`;
    toggle.title = "What every thread did over time. The best case is the same work with all cores always busy: cores slow each other down when all of them are busy, and not all work can be split.";
    gainsLine.hidden = !lost.length;
    const parts = [];
    if (lost.length) {
      const label = document.createElement("span");
      label.className = "lost";
      label.textContent = "Time lost to:";
      parts.push(label);
    }
    for (const { reason, ms, fromMs, toMs } of lost) {
      const button = document.createElement("button");
      const here = range?.[0] === fromMs && range[1] === toMs;
      button.type = "button";
      button.textContent = `${reason} ${seconds(ms)}`;
      button.title = `${REASONS[reason]} Without that, the program would be up to ${seconds(ms)} faster. Click to see the code of the longest stretch of it.`;
      button.setAttribute("aria-pressed", here);
      button.onclick = async () => {
        choose(null, here ? null : [fromMs, toMs]);
        if (here) return;
        const { hottest } = await request(`/api/profile?${new URLSearchParams({ path: "", from: fromMs, to: toMs })}`).catch(() => ({}));
        if (hottest?.path && range?.[0] === fromMs) jump(hottest);
      };
      parts.push(button);
    }
    gainsLine.replaceChildren(...parts);
  }

  function describe() {
    const parts = [];
    const row = chosen === null ? null : list().find((r) => idOf(r) === chosen);
    if (row) parts.push(nameOf(row));
    if (range) parts.push(`${seconds(range[0])} to ${seconds(range[1])}`);
    return parts.join(", ");
  }

  function choose(id, newRange) {
    const same = id === chosen && String(newRange) === String(range);
    chosen = id;
    range = newRange;
    clear.hidden = chosen === null && !range;
    hint.hidden = !clear.hidden;
    clear.textContent = `Only ${describe()} ✕`;
    showNames();
    showGains();
    draw();
    if (!same) onSelect();
  }
  clear.onclick = () => choose(null, null);

  const buttons = section.querySelectorAll("[data-rows]");
  for (const button of buttons) {
    button.onclick = () => {
      rows = button.dataset.rows;
      for (const b of buttons) b.setAttribute("aria-pressed", b === button);
      section.dataset.rows = rows;
      choose(null, range);
    };
  }

  function place(event) {
    const box = canvas.getBoundingClientRect();
    const x = Math.max(0, Math.min(box.width, event.clientX - box.left));
    return { x, ms: x / box.width * picture.ms, row: list()[Math.floor((event.clientY - box.top - AXIS) / ROW)] };
  }

  function showTip(event, { ms, row }) {
    let text = seconds(ms);
    const bucket = Math.min(picture.busy.length - 1, Math.floor(ms / picture.ms * picture.busy.length));
    if (!row) {
      text += ` · ${+picture.busy[bucket].toFixed(1)} running`;
    } else if (rows === "cores") {
      const ran = row.runningParts[bucket] > 0 ? thread(row.threads[bucket])?.name ?? "another thread" : "idle";
      text += ` · ${nameOf(row)} · ${ran}`;
    } else {
      const states = [["running", row.runningParts], ["waiting for a lock", row.lockedParts], ["waiting for a core", row.readyParts]].filter(([, parts]) => parts[bucket] > 0);
      states.sort((a, b) => b[1][bucket] - a[1][bucket]);
      const state = ms < row.beganMs ? "not started yet" : ms > row.endedMs ? "ended" : states[0]?.[0] ?? "idle";
      text += ` · ${row.name} · ${state}`;
    }
    tip.textContent = text;
    tip.hidden = false;
    const box = section.getBoundingClientRect();
    tip.style.top = `${event.clientY - box.top + 16}px`;
    tip.style.left = `${Math.min(event.clientX - box.left + 12, box.width - tip.offsetWidth - 8)}px`;
  }

  async function goTo(row, ms) {
    const query = new URLSearchParams({ [rows === "threads" ? "thread" : "core"]: idOf(row), ms });
    const line = await request(`/api/threads/line?${query}`).catch(() => null); // it ran none of the user's code
    if (line) jump({ path: line.path, line: line.at });
  }

  for (const target of [canvas, busyCanvas]) {
    target.onpointerdown = (event) => {
      if (event.button !== 0) return;
      target.setPointerCapture(event.pointerId);
      drag = { ...place(event), before: range };
      if (target === busyCanvas) drag.row = undefined;
    };
    target.onpointermove = (event) => {
      const at = place(event);
      if (target === busyCanvas) at.row = undefined;
      pointer = at;
      if (drag && Math.abs(at.x - drag.x) >= 4) {
        drag.moved = true;
        range = [Math.min(drag.ms, at.ms), Math.max(drag.ms, at.ms)];
      }
      showTip(event, at);
      draw();
    };
    target.onpointerup = (event) => {
      if (!drag) return;
      const { moved, before, row, ms } = drag;
      drag = null;
      if (moved) {
        const selected = range;
        range = before;
        choose(chosen, selected);
      } else if (row) {
        choose(idOf(row), range);
        goTo(row, ms);
      }
    };
    target.onpointercancel = () => {
      if (drag?.moved) range = drag.before;
      drag = null;
      draw();
    };
    target.onpointerleave = () => {
      pointer = null;
      tip.hidden = true;
      draw();
    };
  }
  new ResizeObserver(draw).observe(scroll);

  function layout() {
    section.hidden = !(available && visible);
    section.classList.toggle("open", isShown);
    toggle.setAttribute("aria-expanded", isShown);
    if (picture) showGains();
    draw();
  }
  toggle.onclick = () => {
    isShown = !isShown;
    onShow(isShown);
    layout();
    // Without the picture nothing would say that it is only a part.
    if (chosen !== null || range) choose(null, null);
    else onSelect();
  };

  return {
    // The chosen part, for the server
    selection() {
      const query = {};
      if (chosen !== null) query[rows === "threads" ? "thread" : "core"] = chosen;
      if (range) [query.from, query.to] = range;
      return query;
    },
    setVisible(now) {
      if (now !== visible) {
        visible = now;
        layout();
      }
    },
    // After a new profile the old selection makes no sense.
    async update(isNew) {
      const id = ++latest;
      if (isNew) chosen = range = null;
      const next = await request("/api/threads").catch(() => null);
      if (id !== latest) return;
      available = next?.threads.length > 1;
      picture = available ? next : null;
      for (const t of picture?.threads ?? []) {
        t.runningParts = bytes(t.running);
        t.lockedParts = bytes(t.locked);
        t.readyParts = bytes(t.ready);
      }
      for (const core of picture?.cores ?? []) core.runningParts = bytes(core.running);
      layout();
      if (picture) choose(chosen, range);
    },
    // Colors for the source: who ran each line, and the lines of the chosen one.
    decorate(marks, all) {
      shareStyles.textContent = "";
      if (!picture || section.hidden || !isShown) return []; // nothing would explain the colors
      const result = [];
      const rules = [];
      for (const t of marks) {
        if (!t.threads?.length) continue;
        let from = 0;
        const stops = t.threads.map(({ thread: index, part }) => {
          const stop = `${colorOf(thread(index)?.color)} ${100 * from}% ${100 * (from + part)}%`;
          from += part;
          return stop;
        });
        rules.push(`.monaco-editor .share-${t.line} { background: linear-gradient(to bottom, ${stops.join(", ")}); }`);
        const who = [...t.threads].sort((a, b) => b.part - a.part).slice(0, 8);
        result.push({
          range: new monaco.Range(t.line, 1, t.line, 1),
          options: {
            linesDecorationsClassName: `share share-${t.line}`,
            linesDecorationsTooltip: who.map((s) => `${formatPart(s.part)} ${thread(s.thread)?.name ?? "other threads"}`).join("\n"),
          },
        });
      }
      shareStyles.textContent = rules.join("\n");
      if (chosen === null) return result;
      const slot = rows === "threads" ? thread(chosen)?.color ?? -1 : -1;
      for (const t of all) {
        if (!t.samples || t.function && !t.ran) continue;
        const heat = t.percent >= 50 ? 3 : t.percent >= 10 ? 2 : 1;
        result.push({ range: new monaco.Range(t.line, 1, t.line, 1), options: { isWholeLine: true, className: `thread-line heat-${heat} thread-${slot < 0 ? "other" : slot}` } });
      }
      return result;
    },
  };
}
