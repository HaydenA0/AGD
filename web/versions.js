"use strict";

// Trying versions of the selected lines, to see which one is the fastest. The
// server does that in a copy of the project.
// canTry tells whether a program is chosen and nothing runs. getProgram returns
// what to run. getShare returns the part of the last profile's time in some
// lines, in percent, or null if that is unknown.
function createVersions(editor, jump, { canTry, getProgram, getShare, modelPath }) {
  const MOST = 8;
  const section = document.getElementById("versions");
  const place = document.getElementById("versions-place");
  const message = document.getElementById("versions-message");
  const plot = document.getElementById("versions-plot");
  const cards = document.getElementById("versions-cards");
  const addButton = document.getElementById("versions-add");
  const runsInput = document.getElementById("versions-runs");
  const tryButton = document.getElementById("versions-try");
  const menuItem = document.getElementById("menu-versions");
  const marks = editor.createDecorationsCollection();

  let current = null; // { path, line, texts, applied, runs, open, results, ... }
  let status = "idle"; // of the server
  let running = false; // whether what runs are the versions
  let error = "";
  let unsaved = false;
  let timer;
  let saving = Promise.resolve();
  let latest = 0;

  const element = (tag, className, text = "") => {
    const e = document.createElement(tag);
    e.className = className;
    e.textContent = text;
    return e;
  };
  async function send(method, path, body, keepalive = false) {
    const response = await fetch(path, { method, body: JSON.stringify(body), keepalive });
    if (!response.ok) throw new Error((await response.text()).trim());
  }

  // The button next to selected code
  const button = element("button", "try-versions", "Try versions");
  button.type = "button";
  button.title = "Compare the speed of these lines with other versions of them";
  button.onmousedown = (event) => event.preventDefault(); // keep the selection
  let position = null;
  const widget = {
    getId: () => "agd.versions",
    getDomNode: () => button,
    getPosition: () => position && {
      position,
      preference: [monaco.editor.ContentWidgetPositionPreference.ABOVE, monaco.editor.ContentWidgetPositionPreference.BELOW],
    },
  };
  editor.addContentWidget(widget);

  function selectedLines() {
    const selection = editor.getSelection(), model = editor.getModel();
    if (!model || !selection || selection.isEmpty() || !modelPath()?.endsWith(".rs") || !canTry()) return null;
    // A double click on a name is for looking at it. A number can be tried.
    const text = model.getValueInRange(selection).trim();
    if (!text || /^[A-Za-z_]\w*$/.test(text)) return null;
    // Selecting whole lines ends at the beginning of the next one.
    const last = selection.endColumn === 1 && selection.endLineNumber > selection.startLineNumber ? selection.endLineNumber - 1 : selection.endLineNumber;
    if (current?.open && current.path === modelPath() && current.line === selection.startLineNumber) return null; // they are open already
    return { first: selection.startLineNumber, last };
  }
  let waiting;
  function offer() {
    clearTimeout(waiting);
    waiting = setTimeout(() => {
      const lines = selectedLines();
      position = lines && { lineNumber: lines.first, column: editor.getSelection().startColumn };
      editor.layoutContentWidget(widget);
    }, 150);
  }
  editor.onDidChangeCursorSelection(offer);
  editor.onDidChangeModel(() => { offer(); mark(); });
  button.onclick = () => {
    const lines = selectedLines();
    if (!lines) return;
    const text = editor.getModel().getLinesContent().slice(lines.first - 1, lines.last).join("\n");
    current = { path: modelPath(), line: lines.first, texts: [text, text], applied: 0, runs: current?.runs || 20, open: true, results: null, fastest: null, verdict: "" };
    error = "";
    edited(0);
    position = null;
    editor.layoutContentWidget(widget);
    show(true);
    cards.querySelectorAll("textarea")[1].focus();
    editor.revealLineInCenterIfOutsideViewport(lines.first);
  };

  // Saves soon, so that a crash can't take away much of what was typed.
  function edited(delay = 300) {
    unsaved = true;
    clearTimeout(timer);
    timer = setTimeout(save, delay);
  }
  function save(keepalive = false) {
    clearTimeout(timer);
    if (!unsaved || !current) return saving;
    unsaved = false;
    const { path, line, texts, runs, open } = current;
    const body = { path, line, texts: [...texts], runs, open };
    saving = saving.then(() => send("PUT", "/api/versions", body, keepalive)).catch((err) => { error = `Could not save the versions: ${err.message}`; show(); });
    return saving;
  }
  window.addEventListener("pagehide", () => save(true));

  // Marks the lines in the source.
  function mark() {
    const model = editor.getModel();
    if (!current?.open || !model || modelPath() !== current.path) return marks.clear();
    const last = Math.min(model.getLineCount(), current.line + current.texts[current.applied].split("\n").length - 1);
    marks.set(current.line > last ? [] : [{ range: new monaco.Range(current.line, 1, last, 1), options: { isWholeLine: true, className: "versions-lines" } }]);
  }

  function showCards(rebuild) {
    const { texts, results } = current;
    if (rebuild || cards.children.length !== texts.length) {
      cards.replaceChildren(...texts.map((text, i) => {
        const card = element("div", "card"), head = element("div", "card-head"), code = element("textarea", "");
        code.spellcheck = false;
        code.wrap = "off";
        code.setAttribute("aria-label", `Code of version ${i + 1}`);
        code.value = text;
        code.oninput = () => {
          current.texts[i] = code.value;
          // The old results are not about this text.
          current.results = current.fastest = null;
          current.verdict = error = "";
          edited();
          show();
        };
        head.append(element("span", "", i === 0 ? "Version 1 · your code" : `Version ${i + 1}`));
        if (i > 0) {
          const remove = element("button", "remove", "✕");
          remove.type = "button";
          remove.title = `Remove version ${i + 1}`;
          remove.onclick = () => {
            current.texts.splice(i, 1);
            if (current.applied === i) current.applied = 0;
            else if (current.applied > i) current.applied--;
            current.results = current.fastest = null;
            current.verdict = error = "";
            edited();
            show(true);
          };
          head.append(remove);
        }
        card.append(head, code, element("pre", "card-errors"));
        return card;
      }));
    }
    [...cards.children].forEach((card, i) => {
      const code = card.querySelector("textarea"), errors = card.querySelector(".card-errors"), remove = card.querySelector(".remove");
      const result = results?.[i];
      code.readOnly = i === 0 || running;
      code.rows = Math.min(14, Math.max(2, texts[i].split("\n").length));
      errors.textContent = result?.state === "failed" ? result.errors : "";
      errors.hidden = !errors.textContent;
      card.classList.toggle("failed", result?.state === "failed");
      if (remove) remove.hidden = running || texts.length <= 2 || current.applied === i;
    });
  }

  const median = (values) => {
    const v = [...values].sort((a, b) => a - b), n = v.length;
    return n % 2 ? v[(n - 1) / 2] : (v[n / 2 - 1] + v[n / 2]) / 2;
  };
  const svg = (tag, attributes, title = "") => {
    const e = document.createElementNS("http://www.w3.org/2000/svg", tag);
    for (const [name, value] of Object.entries(attributes)) e.setAttribute(name, value);
    if (title) e.append(svg("title", {})), e.firstChild.textContent = title;
    return e;
  };

  // One row for each version, with a dot for each run.
  function showPlot() {
    const results = current.results ?? [];
    const measured = results.map((r) => (r.runs ?? []).map((run) => run.wallMs));
    plot.hidden = !measured.some((m) => m.length);
    if (plot.hidden) return plot.replaceChildren();
    const medians = measured.map((m) => m.length ? median(m) : null);
    const known = medians.filter((m) => m !== null);
    // A run that was held up by something else must not squeeze the others.
    const limit = 2 * Math.max(...known);
    const shown = measured.flat().filter((ms) => ms <= limit);
    let low = Math.min(...shown), high = Math.max(...shown);
    const margin = Math.max((high - low) * 0.06, high * 0.005);
    low = Math.max(0, low - margin);
    high += margin;
    const x = (ms) => `${100 * (ms - low) / (high - low)}%`;
    const exact = high < 100;
    const time = (ms) => high >= 1000 ? `${(ms / 1000).toFixed(3)} s` : ms >= 100 ? `${ms.toFixed(1)} ms` : ms >= 1 ? `${ms.toFixed(2)} ms` : formatMs(ms, exact);

    const least = (high - low) / 5, size = 10 ** Math.floor(Math.log10(least));
    const step = [1, 2, 5, 10].map((n) => n * size).find((n) => n >= least);
    const ticks = [];
    for (let ms = Math.ceil(low / step) * step; ms < high; ms += step) ticks.push(ms);

    const axis = svg("svg", { class: "axis" });
    for (const ms of ticks) {
      const part = (ms - low) / (high - low);
      if (part > 0.94) continue;
      const text = svg("text", { x: x(ms), y: 12, dx: 3 });
      text.textContent = high >= 1000 ? `${+(ms / 1000).toFixed(4)} s` : `${+ms.toFixed(4)} ms`;
      axis.append(text);
    }
    const rows = [element("span", "head", ""), axis, element("span", "head number", "Wall time"), element("span", "head number", "CPU time"), element("span", "head number", "vs version 1"), element("span", "head", "")];
    results.forEach((r, i) => {
      const isBest = current.fastest?.includes(i) && current.fastest.length < results.length;
      const name = element("span", `name${isBest ? " best" : ""}`, `Version ${i + 1}`);
      if (isBest) name.append(element("span", "tag", current.fastest.length > 1 ? "tied fastest" : "fastest"));
      const strip = svg("svg", { class: `strip${isBest ? " best" : ""}`, role: "img", "aria-label": `${measured[i].length} runs of version ${i + 1}${medians[i] === null ? "" : `, median ${time(medians[i])}`}` });
      for (const ms of ticks) strip.append(svg("line", { class: "tick", x1: x(ms), x2: x(ms), y1: 0, y2: "100%" }));
      (r.runs ?? []).forEach((run, n) => {
        // Up and down, so that equal times don't hide each other.
        const y = 14 + [0, -5, 5, -2.5, 2.5][n % 5], title = `Run ${n + 1}: ${time(run.wallMs)} wall time, ${time(run.cpuMs)} CPU time`;
        strip.append(run.wallMs <= limit ? svg("circle", { cx: x(run.wallMs), cy: y, r: 3.5 }, title) : svg("text", { class: "far", x: "100%", y: y + 4, "text-anchor": "end" }, `${title}. That is outside of the picture`));
        if (run.wallMs > limit) strip.lastChild.append("›");
      });
      if (medians[i] !== null) strip.append(svg("line", { class: "median", x1: x(medians[i]), x2: x(medians[i]), y1: 2, y2: 26 }, `Median: ${time(medians[i])}`));
      const change = i > 0 && medians[i] !== null && medians[0] ? 100 * (medians[i] / medians[0] - 1) : null;
      const cpu = measured[i].length ? time(median(r.runs.map((run) => run.cpuMs))) : "";
      let action = element("span", "");
      if (!running && r.state === "ready") {
        if (current.applied === i) {
          action = element("span", "used", "in your file");
        } else {
          action = element("button", "use", "Use this version");
          action.type = "button";
          action.disabled = status !== "idle";
          action.title = `Puts version ${i + 1} into ${current.path}. agd keeps a copy of the file as it is now`;
          action.onclick = () => use(i);
        }
      }
      rows.push(name, strip, element("span", "number", medians[i] === null ? "" : time(medians[i])), element("span", "number cpu", cpu),
        element("span", "number", change === null ? "" : `${change > 0 ? "+" : change < 0 ? "−" : ""}${Math.abs(change).toFixed(1)}%`), action);
      if (r.note) rows.push(element("span", "note", `Version ${i + 1}: ${r.note}.`));
    });
    plot.replaceChildren(...rows);
  }

  function show(rebuild = false) {
    section.hidden = !current?.open;
    menuItem.hidden = !current || current.open;
    mark();
    if (!current?.open) return;
    const lines = current.texts[current.applied].split("\n").length;
    place.textContent = `${current.path}:${current.line}${lines > 1 ? `–${current.line + lines - 1}` : ""}`;
    message.className = error ? "error" : current.verdict && !running ? "verdict" : "";
    message.textContent = error || (running ? runningMessage : current.verdict) || hintText();
    showCards(rebuild);
    showPlot();
    addButton.hidden = running || current.texts.length >= MOST;
    runsInput.disabled = running;
    if (document.activeElement !== runsInput) runsInput.value = current.runs;
    tryButton.hidden = running;
    tryButton.disabled = status !== "idle" || !canTry();
  }
  let runningMessage = "";

  function hintText() {
    if (current.results?.some((r) => r.state === "failed")) return "Fix the versions with errors. Nothing was run, and your files were not changed.";
    const lines = current.texts[0].split("\n").length;
    const share = getShare(current.path, current.line, current.line + lines - 1);
    if (share !== null && share < 5) return `These lines took ${share < 1 ? "less than 1" : `about ${Math.round(share)}`}% of the time in the last profile. Other versions only help if they change how the rest runs.`;
    return "Change the other versions. All of them are compiled before one runs.";
  }

  addButton.onclick = () => {
    current.texts.push(current.texts.at(-1));
    current.results = current.fastest = null;
    current.verdict = error = "";
    edited();
    show(true);
    const added = cards.lastChild.querySelector("textarea");
    added.focus();
    added.scrollIntoView({ block: "nearest" });
  };
  runsInput.onchange = () => {
    current.runs = Math.round(Number(runsInput.value)) || 20;
    edited(0);
  };
  document.getElementById("versions-close").onclick = () => {
    current.open = false;
    edited(0);
    show();
  };
  menuItem.onclick = () => {
    document.getElementById("menu").hidePopover();
    current.open = true;
    edited(0);
    show(true);
    place.onclick();
  };
  place.onclick = () => jump({ path: current.path, line: current.line });

  tryButton.onclick = async () => {
    tryButton.disabled = true;
    error = "";
    await save();
    const { path, line, texts, runs, open } = current;
    try {
      await send("POST", "/api/versions/try", { path, line, texts, runs, open, ...getProgram() });
    } catch (err) {
      error = err.message;
      show();
    }
  };
  async function use(version) {
    error = "";
    await save();
    try {
      await send("POST", "/api/versions/use", { version });
      jump({ path: current.path, line: current.line });
    } catch (err) {
      error = err.message;
      show();
    }
  }

  return {
    // Call when the server has other versions or results.
    async update() {
      const id = ++latest;
      const next = await request("/api/versions").catch(() => null);
      // What is being typed is newer.
      if (id !== latest || unsaved || !next) return;
      const sameTexts = current && next.path === current.path && next.texts.length === current.texts.length && next.texts.every((text, i) => text === current.texts[i]);
      if (!sameTexts && document.activeElement?.closest("#versions-cards")) return;
      current = next;
      show(!sameTexts);
    },
    // Call with every state of the debugger.
    setState(next) {
      status = next.status;
      running = status !== "idle" && next.tryingVersions === true;
      runningMessage = next.message;
      offer();
      show();
    },
  };
}
