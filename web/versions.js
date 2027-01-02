"use strict";

// Trying versions of the selected lines, or of the whole project, to see which
// one is the fastest. The server does that in a copy of the project. Versions
// of lines are written here. Those of the project are written with the user's
// own editor: agd keeps the older ones, and the files are the newest one.
// isVisible tells whether the page is in the mode for this.
// canTry tells whether a program is chosen and nothing runs. getProgram returns
// what to run. getShare returns the part of the last profile's time in some
// lines, in percent, or null if that is unknown.
function createVersions(editor, jump, { isVisible, canTry, hasProject, showError, getProgram, getShare, modelPath }) {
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
  const keepButton = document.getElementById("keep-version");
  const compareItem = document.getElementById("menu-compare");
  const fromSelect = document.getElementById("versions-from");
  const diffSection = document.getElementById("versions-diff");
  const marks = editor.createDecorationsCollection();

  let current = null; // { path, line, texts, applied, runs, open, results, ... }, or { project, trees, shown, disk, ... }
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
    closeDiff();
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
  function wanted() {
    const { project, trees, path, line, texts, runs, open } = current;
    return project ? { project, trees: [...trees], runs, open } : { path, line, texts: [...texts], runs, open };
  }
  function save(keepalive = false) {
    clearTimeout(timer);
    if (!unsaved || !current) return saving;
    unsaved = false;
    const body = wanted();
    saving = saving.then(() => send("PUT", "/api/versions", body, keepalive)).catch((err) => { error = `Could not save the versions: ${err.message}`; show(); });
    return saving;
  }
  window.addEventListener("pagehide", () => save(true));

  // Marks the lines in the source.
  function mark() {
    const model = editor.getModel();
    if (!current?.open || !isVisible() || current.project || !model || modelPath() !== current.path) return marks.clear();
    const last = Math.min(model.getLineCount(), current.line + current.texts[current.applied].split("\n").length - 1);
    marks.set(current.line > last ? [] : [{ range: new monaco.Range(current.line, 1, last, 1), options: { isWholeLine: true, className: "versions-lines" } }]);
  }

  const timeOf = (when) => {
    const date = new Date(when), today = date.toDateString() === new Date().toDateString();
    return date.toLocaleString([], today ? { hour: "2-digit", minute: "2-digit" } : { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  };
  const nameOf = ({ kind, when, commit }) => ({
    kept: `kept ${timeOf(when)}`, before: `replaced ${timeOf(when)}`, profile: `profiled ${timeOf(when)}`,
    run: `run ${timeOf(when)}`, tried: `tried ${timeOf(when)}`, commit: `commit ${commit}`,
  })[kind];

  // The files that are not like in version 1.
  function changesOf(files, version, title) {
    const list = element("div", "card-files");
    for (const f of files) {
      const button = element("button", "", f.path);
      button.type = "button";
      button.title = "Show the changes";
      button.append(element("span", "added", ` +${f.added}`), element("span", "removed", ` −${f.removed}`));
      button.onclick = () => showDiff(version, f.path, title);
      list.append(button);
    }
    return list;
  }

  let shownTrees = "";
  function showTrees() {
    const { shown, disk, sameAs, results, trees } = current;
    const key = JSON.stringify([shown, disk, sameAs, results?.map((r) => [r.state, r.errors]), running, status]);
    if (key === shownTrees) return;
    shownTrees = key;
    const list = shown.map((t, i) => {
      const card = element("div", "card"), head = element("div", "card-head");
      const title = `Version ${i + 1} · ${t.onDisk ? "your files" : nameOf(t)}`;
      const label = element("span", "name", title);
      label.title = nameOf(t);
      head.append(label);
      if (!running && !t.onDisk && !results) head.append(useButton(i));
      if (!running && i < trees.length) {
        const remove = element("button", "remove", "✕");
        remove.type = "button";
        remove.title = `Don't compare version ${i + 1}. It stays in the list to add`;
        remove.onclick = () => {
          trees.splice(i, 1);
          error = "";
          closeDiff();
          edited(0);
          save().then(() => update());
        };
        head.append(remove);
      }
      card.append(head);
      if (i > 0) card.append(t.files.length ? changesOf(t.files, t.id, `version ${i + 1}`) : element("div", "card-note", "No changes"));
      else card.append(element("div", "card-note", "The others are compared with this one"));
      const failed = results?.[i]?.state === "failed";
      card.classList.toggle("failed", failed);
      if (failed) card.append(element("pre", "card-errors", results[i].errors));
      return card;
    });
    if (disk && sameAs < 0) {
      const card = element("div", "card disk"), head = element("div", "card-head");
      head.append(element("span", "name", results && shown.length > trees.length ? `Your files now · changed since version ${shown.length}` : `Version ${trees.length + 1} · your files now`));
      card.append(head, shown.length ? changesOf(disk.files, "", "your files") : element("div", "card-note", "As they are on the disk"));
      list.push(card);
    }
    cards.replaceChildren(...list);
  }

  // Choices for older versions, which agd has anyway.
  let shownChoices = "";
  function showChoices() {
    const { choices, shown } = current;
    const key = JSON.stringify([choices, shown.map((t) => t.kind)]);
    if (key === shownChoices || document.activeElement === fromSelect) return;
    shownChoices = key;
    fromSelect.replaceChildren(new Option("+ older version", ""));
    if (!shown.some((t) => t.kind === "commit")) fromSelect.append(new Option("The last commit", "commit"));
    for (const c of choices) {
      const name = nameOf(c);
      fromSelect.append(new Option(name[0].toUpperCase() + name.slice(1), c.id));
    }
  }
  async function add(version) {
    error = "";
    try {
      await save();
      await send("POST", "/api/versions/add", { version });
      await update();
    } catch (err) {
      error = err.message;
      if (!current?.open) showError(err.message);
      show();
    }
  }
  fromSelect.onchange = () => {
    const version = fromSelect.value;
    fromSelect.value = "";
    fromSelect.blur();
    if (version) add(version);
  };
  keepButton.onclick = () => add("kept");
  compareItem.onclick = async () => {
    document.getElementById("menu").hidePopover();
    error = "";
    try {
      await save();
      await send("POST", "/api/versions/open", {});
      await update();
    } catch (err) {
      showError(err.message);
    }
  };

  // The changes of a version take the place of the code.
  let diff = null; // { version, path, title, editor }
  async function showDiff(version, path, title) {
    try {
      const { before, after } = await request(`/api/versions/diff?version=${encodeURIComponent(version)}&path=${encodeURIComponent(path)}`);
      const box = diffSection.querySelector(".diff");
      diffSection.hidden = false;
      diff ??= { editor: monaco.editor.createDiffEditor(box, { theme: "vs-dark", readOnly: true, automaticLayout: true, minimap: { enabled: false }, scrollBeyondLastLine: false, hideUnchangedRegions: { enabled: true } }) };
      Object.assign(diff, { version, path, title });
      diffSection.querySelector(".bar span").textContent = `${path}: version 1 → ${title}`;
      const old = diff.editor.getModel();
      if (old?.original.getValue() === before && old.modified.getValue() === after && diff.shown === path) return;
      diff.shown = path;
      const language = path.endsWith(".rs") ? "rust" : path.endsWith(".toml") || path.endsWith(".lock") ? "ini" : "cpp";
      diff.editor.setModel({ original: monaco.editor.createModel(before, language), modified: monaco.editor.createModel(after, language) });
      old?.original.dispose();
      old?.modified.dispose();
    } catch (err) {
      error = err.message;
      show();
    }
  }
  function closeDiff() {
    diffSection.hidden = true;
    if (!diff) return;
    const old = diff.editor.getModel();
    diff.editor.dispose();
    old?.original.dispose();
    old?.modified.dispose();
    diff = null;
  }
  diffSection.querySelector("button").onclick = closeDiff;
  window.addEventListener("hashchange", closeDiff);
  // What was saved by another editor since. Not while programs are measured.
  setInterval(() => {
    if (!section.hidden && current.project && status === "idle" && !document.hidden) update();
  }, 1000);

  function useButton(i) {
    const button = element("button", "use", "Use this version");
    button.type = "button";
    button.disabled = status !== "idle";
    button.title = current.project ? `Puts version ${i + 1} into your files. agd keeps the code that is in them now` : `Puts version ${i + 1} into ${current.path}. agd keeps a copy of the file as it is now`;
    button.onclick = () => use(i);
    return button;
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
    // Only once they are measured, which is after the times.
    const hasMemory = results.some((r) => r.memory);
    plot.classList.toggle("memory", hasMemory);
    const heads = [["Wall time", "From start to end"], ["CPU time", "In all threads together"], ["vs version 1", "The wall time"]];
    if (hasMemory) heads.push(["Allocations", "In one run, with all that the program does to start"], ["Allocating", "The CPU time for allocating and freeing memory, without the time in the kernel"]);
    const rows = [element("span", "head", ""), axis, ...heads.map(([text, title]) => {
      const head = element("span", "head number", text);
      head.title = title;
      return head;
    }), element("span", "head", "")];
    const memoryOf = ({ memory: m }) => {
      if (!hasMemory) return [];
      if (!m) return [element("span", ""), element("span", "")];
      const count = element("span", "number", number(m.count)), spent = element("span", "number");
      count.title = `${many(m.count, "allocation")} of ${formatBytes(m.bytes)} together`;
      const ms = m.ms * 1000 < 0.1 ? "0.1 µs" : m.ms >= 1 ? time(m.ms) : formatMs(m.ms, true);
      spent.textContent = m.unknown ? "–" : m.atMost ? `<${ms.replace("<", "")}` : `${ms} · ${formatPart(m.part)}`;
      spent.title = m.unknown ? `Not known: ${m.unknown}` : m.atMost ? "Too little to tell how much" : `${formatPart(m.part)} of the CPU time`;
      return [count, spent];
    };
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
        if (current.project ? current.shown[i]?.onDisk : current.applied === i) action = element("span", "used", current.project ? "in your files" : "in your file");
        else action = useButton(i);
      }
      rows.push(name, strip, element("span", "number", medians[i] === null ? "" : time(medians[i])), element("span", "number cpu", cpu),
        element("span", "number", change === null ? "" : `${change > 0 ? "+" : change < 0 ? "−" : ""}${Math.abs(change).toFixed(1)}%`), ...memoryOf(r), action);
      if (r.note) rows.push(element("span", "note", `Version ${i + 1}: ${r.note}.`));
    });
    plot.replaceChildren(...rows);
  }

  function show(rebuild = false) {
    section.hidden = !current?.open || !isVisible();
    menuItem.hidden = !isVisible() || !current || current.open || current.project;
    compareItem.hidden = !isVisible() || !hasProject() || current?.open && current.project;
    keepButton.hidden = !canTry();
    mark();
    if (section.hidden) return closeDiff();
    place.hidden = current.project;
    if (!current.project) {
      const lines = current.texts[current.applied].split("\n").length;
      place.textContent = `${current.path}:${current.line}${lines > 1 ? `–${current.line + lines - 1}` : ""}`;
    }
    message.className = error ? "error" : current.verdict && !running ? "verdict" : "";
    message.textContent = error || (running ? [current.verdict, runningMessage].filter(Boolean).join(". ") : current.verdict) || hintText();
    if (wasProject !== current.project) { // the cards are of the other kind
      cards.replaceChildren();
      wasProject = current.project;
      shownTrees = "";
    }
    if (current.project) showTrees(), showChoices();
    else showCards(rebuild);
    showPlot();
    addButton.hidden = current.project || running || current.texts.length >= MOST;
    fromSelect.hidden = !current.project || running || current.trees.length >= MOST;
    runsInput.disabled = running;
    if (document.activeElement !== runsInput) runsInput.value = current.runs;
    tryButton.hidden = running;
    tryButton.disabled = status !== "idle" || !canTry() || current.project && current.trees.length + (current.sameAs < 0) < 2;
  }
  let wasProject;
  let runningMessage = "";

  function hintText() {
    if (current.results?.some((r) => r.state === "failed")) return "Fix the versions with errors. Nothing was run, and your files were not changed.";
    if (current.project) {
      const { trees, sameAs, results } = current;
      if (!trees.length) return "Click “Keep as version”, and then edit the files in your own editor.";
      if (sameAs >= 0) return trees.length < 2 ? "Now edit the files in your own editor and save. The changes will show up here." : `Your files are the same as version ${sameAs + 1}.`;
      return results ? "Your files have changed since. Compile and run again to compare them." : "Compile and run compares these versions. Your files stay as they are.";
    }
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
    try {
      await send("POST", "/api/versions/try", { ...wanted(), ...getProgram() });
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
      if (current.project) await update();
      else jump({ path: current.path, line: current.line });
    } catch (err) {
      error = err.message;
      show();
    }
  }

  async function update() {
    const id = ++latest;
    const next = await request("/api/versions").catch((err) => {
      if (current?.project && current.open) error = err.message, show();
      return null;
    });
    // What is being typed is newer.
    if (id !== latest || unsaved || !next) return;
    const sameTexts = current && !current.project && !next.project && next.path === current.path && next.texts.length === current.texts.length && next.texts.every((text, i) => text === current.texts[i]);
    if (!next.project && !sameTexts && document.activeElement?.closest("#versions-cards")) return;
    next.texts ??= [];
    next.trees ??= [];
    current = next;
    show(!sameTexts);
    if (diff && current.project) showDiff(diff.version, diff.path, diff.title);
  }

  return {
    update, // call when the server has other versions or results
    // Call with every state of the debugger.
    setState(next) {
      const changed = status !== next.status;
      status = next.status;
      running = status !== "idle" && next.tryingVersions === true;
      runningMessage = next.message;
      offer();
      show();
      if (changed && status === "idle" && current?.project && current.open) update();
    },
    // Call when another program or mode was chosen.
    show() {
      offer();
      show();
    },
  };
}
