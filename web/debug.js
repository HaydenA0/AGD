"use strict";

// Called by app.js once the editor exists.
async function startDebugUI(editor) {
  // What agd remembers about the folder, also when it is started again
  const remembered = await request("/api/project").catch((err) => ({ breakpoints: {}, error: err.message }));
  const choices = { arguments: {}, ...remembered.choices };
  const programInput = document.getElementById("program");
  const runButton = document.getElementById("run");
  const nextButton = document.getElementById("next");
  const stepInButton = document.getElementById("step-in");
  const stepOutButton = document.getElementById("step-out");
  const continueButton = document.getElementById("continue");
  const stopButton = document.getElementById("stop");
  const resumeButtons = [nextButton, stepInButton, stepOutButton, continueButton];
  const callsPanel = document.getElementById("calls");
  const inputForm = document.getElementById("input-form");
  const input = document.getElementById("input");
  const statusText = document.getElementById("status");
  const variables = createVariablesTable(
    document.getElementById("variables"), document.getElementById("variables-title"));
  const outputPanel = document.getElementById("output");

  let breakpoints = remembered.breakpoints; // { path: [line, ...] }
  programInput.value = choices.program ?? "";
  let saving = Promise.resolve();
  function save() {
    // The text of the lines, to find them again after the file was edited
    const path = modelPath(), model = editor.getModel();
    const shown = {};
    if (path) {
      shown[path] = Object.fromEntries((breakpoints[path] ?? []).filter((line) => line <= model.getLineCount())
        .map((line) => [line, model.getLineContent(line)]));
    }
    const body = JSON.stringify({ breakpoints, shown, choices });
    // One after the other, so that the last one wins.
    saving = saving.then(async () => {
      const response = await fetch("/api/project", { method: "PUT", body, keepalive: true });
      if (!response.ok) throw new Error(await response.text());
    }).catch((err) => { statusText.textContent = statusText.title = `Could not save the breakpoints: ${err.message}`; });
  }
  // Asks where the breakpoints are now, after files may have been edited.
  async function movedBreakpoints() {
    await saving;
    const moved = await request("/api/project").catch(() => null);
    return moved?.breakpoints ?? breakpoints;
  }
  programInput.onchange = () => {
    choices.program = programInput.value.trim();
    save();
  };
  const lookup = createLookup(editor);
  const graph = createGraph(document.getElementById("graph-view"));
  const memory = createMemoryMap(document.getElementById("memory-view"), (key, label) => {
    graph.startAt(key, label);
    showView("graph-view");
  });
  const trackBox = document.getElementById("track");
  trackBox.checked = choices.trackMemory === true;
  trackBox.onchange = () => {
    choices.trackMemory = trackBox.checked;
    save();
  };
  // "auto", or what the user chose instead of the detected language
  const languageSelect = document.getElementById("language");
  languageSelect.value = choices.language ?? "auto";
  let state = { status: "idle" };
  // The mode: "debug", "profile" or "tcp". Each has its own buttons and panels. Both
  // keep what they have to show.
  let mode = choices.mode ?? "debug";
  choices.modes ??= {}; // by program
  choices.tcp ??= {}; // by program, whether to show that mode if agd is wrong about it
  choices.tcpSeen ??= {}; // by program, whether the user has looked at it
  let stop = 0; // the stop whose variables are on screen, 0 if none
  let depth = 0; // the call whose variables are on screen
  let skipTarget = null; // { path, line }, the yellow mark

  const decorations = editor.createDecorationsCollection();
  const times = editor.createDecorationsCollection(); // of the profile
  const profileButton = document.getElementById("profile");
  const serveButton = document.getElementById("serve");
  const repeatButton = document.getElementById("repeat");
  const jump = setUpDefinitions(editor, (text) => { statusText.textContent = statusText.title = text ?? message(); }, () => history.close());
  const hotspots = createHotspots(jump, () => threads.selection());
  const history = createHistory(jump);
  const threads = createThreads(jump, {
    isShown: choices.showThreads === true,
    onShow: (shown) => { choices.showThreads = shown; save(); },
    onSelect: () => { showTimes(); hotspots.update(); },
  });
  let shownProfile = null; // the times in the open file: { path, details, changed }
  const versions = createVersions(editor, jump, {
    isVisible: () => mode === "profile",
    modelPath,
    canTry: () => mode === "profile" && state.status === "idle" && Boolean(selectedTarget()),
    hasProject: () => Boolean(selectedTarget()),
    showError: (text) => { statusText.textContent = statusText.title = text; },
    getProgram: () => ({ target: selectedTarget(), arguments: argumentsInput.value }),
    getShare(path, first, last) {
      if (!profiles || shownProfile?.path !== path || shownProfile.changed) return null;
      const inside = shownProfile.details.filter((t) => t.line >= first && t.line <= last);
      const lines = inside.filter((t) => !t.function || t.ran).reduce((sum, t) => sum + t.percent, 0);
      return Math.min(100, Math.max(lines, ...inside.map((t) => t.percent)));
    },
  });
  choices.commands ??= {}; // that were run as clients, by program
  const requests = createRequests(jump, {
    isVisible: () => mode === "tcp",
    // Clients for the server at address.
    suggestions: (address) => {
      const isWeb = network?.places.some((p) => p.listens && /axum|HttpServer|warp|rocket|tiny_http|hyper/.test(p.text));
      const colon = address.lastIndexOf(":");
      return [isWeb ? `curl -i ${address}/` : `echo hello | nc ${address.slice(0, colon)} ${address.slice(colon + 1)}`,
        ...targets.filter((t) => t.kind === "bin" && targets.indexOf(t) !== targets.indexOf(selectedTarget())).map((t) => `cargo run --bin ${t.name}`)];
    },
    load: () => choices.commands[modeKey] ?? [],
    save: (commands) => { choices.commands[modeKey] = commands; save(); },
  });
  let tried = -1; // state.tried of what is on screen
  let profiles = null; // state.profiles of the one on screen
  let counted = 0;

  // What the server says about the last run, if that was in this mode.
  const isOwn = () => !state.mode || state.mode === mode;
  const failedBar = document.getElementById("failed");
  const showsFailed = () => Boolean(state.failed) && mode === "tcp" && isOwn();
  let failedKey = "";

  // Shows the error that ended the program, and the way it took to main.
  function showFailed() {
    failedBar.hidden = !showsFailed();
    const key = JSON.stringify(state.failed ?? null);
    if (key === failedKey) return;
    failedKey = key;
    if (!state.failed) return;
    const { text, places } = state.failed;
    const title = document.createElement("strong");
    title.textContent = text;
    failedBar.replaceChildren(title, ...places.flatMap((at, i) => {
      const button = document.createElement("button");
      button.type = "button";
      button.textContent = `${at.path}:${at.line}`;
      button.title = i ? "From here the error was passed on" : "The error began here";
      button.onclick = () => jump(at);
      return i ? ["→", button] : [button];
    }));
    if (state.status === "idle" && showsFailed()) jump(places[0]);
  }

  const describeListening = ({ address, beside }) => !beside ? address : beside === address ? `${address}, but agd can't see the requests` : `${beside}. Connect to ${address} instead to see the requests here`;
  const message = () => !isOwn() ? "" : state.message === "Running" && state.listening?.length ? `Listening on ${state.listening.map(describeListening).join(", ")}` : state.message ?? "";

  function modelPath() {
    const uri = editor.getModel()?.uri;
    return uri?.scheme === "agd" ? uri.path.slice(1) : undefined; // others are only for reading
  }

  function draw() {
    const path = modelPath();
    const dot = (line, className) => ({
      range: new monaco.Range(line, 1, line, 1),
      options: { glyphMarginClassName: className },
    });
    const skipLine = skipTarget && skipTarget.path === path ? skipTarget.line : 0;
    const marks = (breakpoints[path] ?? []).filter((line) => line !== skipLine)
      .map((line) => dot(line, "breakpoint"));
    if (skipLine) marks.push(dot(skipLine, "breakpoint skip-target"));
    if (mode === "profile") marks.length = 0;
    if (path && state.status === "stopped" && state.path === path) {
      marks.push({
        range: new monaco.Range(state.line, 1, state.line, 1),
        options: { isWholeLine: true, className: "stopped-line" },
      });
    }
    // The program has ended, or the user looks at another part of the error's way.
    for (const at of showsFailed() ? state.failed.places : []) {
      if (at.path !== path || state.status === "stopped" && state.path === path && state.line === at.line) continue;
      marks.push({
        range: new monaco.Range(at.line, 1, at.line, 1),
        options: { isWholeLine: true, className: "failed-line" },
      });
    }
    decorations.set(path ? marks : []);
    continueButton.textContent = skipTarget ? `Skip to line ${skipTarget.line}` : "Continue";
  }

  // The text behind a line. Functions also have the calls and allocations.
  function formatTiming({ ms, percent, samples, calls, allocations, allocatingMs = 0, returned }, isFunction, average) {
    const parts = [];
    if (samples) parts.push(`${formatMs(ms, average)} (${percent < 1 ? "<1" : Math.round(percent)}%)`);
    if (isFunction && calls) parts.push(many(calls, "call"));
    if (isFunction && returned) parts.push(formatReturned(returned));
    if (isFunction && allocations) {
      const time = allocatingMs >= (average ? 0.00005 : 0.5) ? ` (${formatMs(allocatingMs, average)})` : "";
      parts.push(many(allocations.count, "alloc") + time);
    }
    return parts.join(" · ");
  }

  // How often the processor guessed wrong on a line: for each time that the line
  // ran, if that is known.
  function mispredictedPart({ misses, runs }) {
    const part = runs?.most ? misses.mispredicted / runs.most : 2;
    return part <= 1 ? part : null; // it can have several branches
  }

  // Why the processor was slow here. The counts are estimates.
  function formatMisses(t, isFunction) {
    const { misses } = t;
    const parts = [];
    if (misses?.branchesMatter) {
      const part = isFunction ? misses.mispredicted / misses.branches : mispredictedPart(t);
      parts.push(isFunction ? `${formatPart(Math.min(1, part))} of branches mispredicted`
        : part === null ? `${formatCount(misses.mispredicted)} mispredicted branches` : `mispredicted ${formatPart(part)} of the time`);
    }
    if (misses?.memoryMatters) parts.push(`${formatCount(misses.memory)} loads from RAM`);
    return parts.join(" · ");
  }

  function describeMisses(t, isFunction) {
    const { misses } = t;
    const text = [];
    // For a function also if they don't matter, because that is an answer too.
    const much = 1e6;
    if (misses.branchesMatter || isFunction && misses.branches >= much) {
      const part = isFunction ? null : mispredictedPart(t);
      const rate = isFunction ? `, ${formatPart(Math.min(1, misses.mispredicted / misses.branches))} of ${formatCount(misses.branches)} branches` : part === null ? "" : `, ${formatPart(part)} of the times that the line ran`;
      text.push(`The processor guessed about **${formatCount(misses.mispredicted)}** times wrong which way the code goes${rate}. ${misses.branchesMatter ? `That cost very roughly ${formatMs(misses.lostMs)}` : "That hardly costs time here"}`);
    }
    if (misses.memoryMatters || isFunction && misses.loads >= much) {
      const parts = isFunction && misses.loads ? `. Of ${formatCount(misses.loads)} loads, ${formatPart(Math.min(1, misses.l1 / misses.loads))} missed the L1 cache and ${formatPart(Math.min(1, misses.memory / misses.loads))} came from RAM` : "";
      text.push(`About **${formatCount(misses.memory)}** loads had to wait for RAM, because the data was in no cache${parts}${misses.memoryMatters ? "" : ". That hardly costs time here"}`);
    }
    return text;
  }

  // How long threads waited, and for a function also how long others did for a
  // lock that it had.
  function formatWaits({ waits }, isFunction) {
    if (!waits?.shown) return "";
    const parts = [];
    if (waits.count) {
      parts.push(`${formatMs(waits.ms)} ${isFunction ? "waiting" : waitingFor(waits)}`);
      if (!isFunction) parts.push(many(waits.count, "wait"));
      if (waits.threads > 1) parts.push(many(waits.threads, "thread"));
    }
    if (isFunction && waits.blockedMs >= 1) parts.push(`made others wait ${formatMs(waits.blockedMs)}`);
    return parts.join(" · ");
  }

  function describeWaits({ count, ms, threads, holders = [], wakers = [], blockedMs = 0, ...waits }) {
    const text = [];
    const code = (s) => `\`${s}\``; // names can contain characters of Markdown
    const who = (list) => list.filter((h) => h.percent >= 1).map((h) => `${Math.round(h.percent)}% ${code(placeOf(h))}`).join(", ");
    if (count) {
      const each = count > 1 ? `, ${many(count, "time")}, about ${formatEach(ms / count)} each` : "";
      text.push(`Threads spent **${formatMs(ms)}** ${waitingFor(waits)}${each}${threads > 1 ? `. That is the sum of ${threads} threads` : ""}`);
    }
    if (holders.length) text.push(`The lock was held by: ${who(holders)}. The line is where it was released`);
    if (wakers.length) text.push(`Went on because of: ${who(wakers)}`);
    if (blockedMs >= 1) text.push(`Other threads waited **${formatMs(blockedMs)}** for a lock while this function had it`);
    return text;
  }

  // How a function was in the run that it is compared with, as far as it differs.
  function formatBefore({ ms, calls = 0, allocations, before }, average) {
    if (!before) return null;
    const parts = [];
    // Programs with threads don't count exactly the same every time.
    const differs = (a, b) => Math.abs(a - b) > 0.01 * Math.max(a, b);
    const newCount = allocations?.count ?? 0, oldCount = before.allocations?.count ?? 0;
    if (before.change) parts.push(formatMs(before.ms, average));
    if (before.callsKnown && differs(calls, before.calls)) parts.push(many(before.calls, "call"));
    if (before.allocationsKnown && differs(newCount, oldCount)) parts.push(many(oldCount, "alloc"));
    if (!parts.length) return null;
    const each = before.change && calls && before.calls && Math.max(calls / before.calls, before.calls / calls) >= 2
      ? ` (${formatEach(before.ms / before.calls)} per call, now ${formatEach(ms / calls)})` : "";
    const change = before.change || (before.allocationsKnown && differs(newCount, oldCount) ? Math.sign(newCount - oldCount) : 0);
    return { text: `was ${parts.join(", ")}${each}`, heat: change < 0 ? " better" : change > 0 ? " worse" : "" };
  }

  // Everything about a line, for when the mouse is over it.
  function describeLine(t, average) {
    const { ms, samples, calls, runs, allocations, allocatingMs = 0, before, earlier, waits, misses, returned, conditions = [] } = t;
    const text = [];
    if (calls) {
      text.push(`Called **${number(calls)}** ${calls === 1 ? "time" : "times"}${samples && calls > 1 ? `, about ${formatEach(ms / calls)} each` : ""}`);
    } else if (runs) {
      text.push(runs.count ? `Ran **${number(runs.count)}** ${runs.count === 1 ? "time" : "times"}` : "Never ran");
      if (runs.most > runs.count) text.push(`A part of this line ran **${number(runs.most)}** ${runs.most === 1 ? "time" : "times"}`);
    }
    if (samples) text.push(`Took ${formatMs(ms, average)}`);
    if (returned) {
      const rest = returned.certain ? "" : ". The other calls returned the result of an expression, which can be the same";
      text.push(`Returned ${returned.value} **${number(returned.count)}** times, ${formatPart(returned.count / returned.of)} of the calls${rest}`);
    }
    for (const c of conditions) text.push(`The if was true **${formatPart(c.true / c.of)}** of the time, ${number(c.true)} of ${number(c.of)}`);
    if (misses) text.push(...describeMisses(t, t.function));
    if (waits) text.push(...describeWaits(waits));
    if (allocations) {
      const grown = allocations.grown ? `, ${number(allocations.grown)} of them to resize existing memory` : "";
      text.push(`**${number(allocations.count)}** ${allocations.count === 1 ? "allocation" : "allocations"}, ${formatBytes(allocations.bytes)} in total${grown}`);
    }
    if (allocatingMs > 0) text.push(`${formatMs(allocatingMs, average)} (${Math.round(100 * allocatingMs / ms)}% of its time) went into allocating and freeing memory`);
    if (before) {
      const old = [];
      if (before.timeKnown && before.samples) old.push(formatMs(before.ms, average) + (before.change ? "" : " (no clear change)"));
      if (before.calls) old.push(many(before.calls, "call"));
      else if (before.runs) old.push(`ran ${many(before.runs.count, "time")}`);
      if (before.allocationsKnown && (allocations || before.allocations)) old.push(before.allocations ? `${many(before.allocations.count, "allocation")}, ${formatBytes(before.allocations.bytes)}` : "no allocations");
      if (old.length) text.push(`Before: ${old.join(" · ")}${before.edited ? ". The function was edited since" : ""}`);
    }
    if (earlier?.length > 1) text.push(`Runs before this one, latest first: ${earlier.map((ms) => formatMs(ms, average)).join(", ")}`);
    return text.join("\n\n");
  }

  // Shows the times behind the functions and the hot lines of the open file.
  // After a new profile it goes to the hottest line if this file has no times.
  async function showTimes(isNew = false) {
    if (mode !== "profile") {
      times.clear();
      editor.updateOptions({ wordWrap: "off" });
      return;
    }
    const path = modelPath();
    const model = editor.getModel();
    let profile;
    try {
      profile = await request(`/api/profile?${new URLSearchParams({ path: path ?? "", ...threads.selection() })}`);
    } catch {
      return; // the connection's own message says what is wrong
    }
    if (editor.getModel() !== model || mode !== "profile") return; // changed meanwhile
    const { functions, lines, details, hottest, changed, average } = profile;
    shownProfile = { path, details, changed };
    const inFile = (t) => t.line <= model.getLineCount();
    const hovers = model ? details.filter(inFile).map((t) => ({
      range: new monaco.Range(t.line, 1, t.line, model.getLineMaxColumn(t.line)),
      options: { hoverMessage: { value: describeLine(t, average) } },
    })).filter((h) => h.options.hoverMessage.value) : [];
    const marks = [...functions, ...lines];
    const tints = model ? threads.decorate(marks.filter(inFile), details.filter(inFile)) : [];
    const cursor = editor.getPosition();
    const wasVisible = cursor && editor.getVisibleRanges().some((range) => range.startLineNumber <= cursor.lineNumber && cursor.lineNumber <= range.endLineNumber);
    times.set(model ? marks.filter(inFile).flatMap((t) => {
      const isFunction = functions.includes(t);
      const old = isFunction ? formatBefore(t, average) : null;
      const ghost = (text, heat) => ({ content: `    ${text}`.replaceAll(" ", "\u00a0"), inlineClassName: `time${heat}`, cursorStops: monaco.editor.InjectedTextCursorStops.None });
      const column = model.getLineMaxColumn(t.line);
      const heat = t.percent >= 50 ? " hot" : t.percent >= 10 ? " warm" : "";
      // Lines don't break at the spaces inside.
      const timing = formatTiming(t, isFunction, average), waited = formatWaits(t, isFunction), missed = formatMisses(t, isFunction);
      const texts = [timing && ghost(timing, heat), old && ghost(old.text, old.heat), missed && ghost(missed, " missed"), waited && ghost(waited, " waiting")].filter(Boolean);
      const range = new monaco.Range(t.line, column, t.line, column);
      return texts.map((text) => ({ range, options: { showIfCollapsed: true, before: text } }));
    }).concat(hovers, tints) : []);
    // A time behind a long line must not end up outside of the window.
    editor.updateOptions({ wordWrap: functions.length + lines.length ? "on" : "off" });
    // The new texts can push the line where the user is out of the window.
    if (wasVisible) editor.revealLineInCenterIfOutsideViewport(cursor.lineNumber);
    if (changed) statusText.textContent = statusText.title = `${path} was changed after it was profiled. Profile again to see its times.`;
    if (!isNew || !hottest.path || functions.length || lines.length) return;
    revealLine = hottest;
    location.hash = encodeURIComponent(hottest.path);
  }
  const benchmarkLabel = document.getElementById("benchmark");
  const historyButton = document.getElementById("show-history");
  const steps = document.getElementById("steps");
  const views = document.getElementById("views");
  const aside = document.querySelector("aside");
  const divider = document.getElementById("divider");
  const outputTitle = document.getElementById("output-title");
  const showBenchmarkButton = document.getElementById("show-benchmark");
  const benchmarkName = document.getElementById("benchmark-name");
  const baselineSelect = document.getElementById("baseline");
  choices.benchmarks ??= {};
  let hasRuns = false; // to compare the profile with
  const benchmarkKey = () => argumentsKey() || programInput.value.trim();

  async function showBenchmark() {
    const { runs, baseline, base } = await request("/api/benchmark").catch(() => ({ runs: [] }));
    hasRuns = runs.length > 1 || Boolean(baseline);
    showPanels();
    baselineSelect.replaceChildren(new Option(base && !baseline ? `the run before (${base})` : "the run before", ""),
      ...runs.map((run) => new Option(run.current ? `this run (${run.label})` : run.label, run.id)));
    baselineSelect.value = baseline ?? "";
    baselineSelect.disabled = !runs.length;
  }

  async function changeBenchmark(change) {
    try {
      const response = await fetch("/api/benchmark", { method: "PUT", body: JSON.stringify(change) });
      if (!response.ok) throw new Error(await response.text());
    } catch (err) {
      statusText.textContent = statusText.title = err.message;
      showBenchmark();
    }
  }
  baselineSelect.onchange = () => changeBenchmark({ baseline: baselineSelect.value });
  benchmarkName.onchange = () => {
    choices.benchmarks[benchmarkKey()] = benchmarkName.value.trim();
    save();
    changeBenchmark({ name: benchmarkName.value.trim() });
    showTargets();
  };
  // What is not needed all the time
  const menu = document.getElementById("menu");
  const moreButton = document.getElementById("more");
  menu.onbeforetoggle = (event) => {
    if (event.newState !== "open") return;
    const box = moreButton.getBoundingClientRect();
    menu.style.top = `${box.bottom + 4}px`;
    menu.style.right = `${document.documentElement.clientWidth - box.right}px`;
  };
  showBenchmarkButton.onclick = () => {
    menu.showPopover();
    benchmarkName.select();
  };
  document.getElementById("menu-history").onclick = () => {
    menu.hidePopover();
    history.open();
  };

  let revealLine = null; // { path, line } to show once that file is open

  function revealStop() {
    if (state.status === "stopped" && state.path === modelPath()) {
      editor.revealLineInCenterIfOutsideViewport(state.line);
    }
  }

  editor.onMouseDown((event) => {
    const { GUTTER_GLYPH_MARGIN, GUTTER_LINE_NUMBERS } = monaco.editor.MouseTargetType;
    const path = modelPath();
    if (!path || mode === "profile" || ![GUTTER_GLYPH_MARGIN, GUTTER_LINE_NUMBERS].includes(event.target.type)) return;
    const line = event.target.position.lineNumber;
    if (state.status === "stopped") {
      const same = skipTarget?.path === path && skipTarget.line === line;
      skipTarget = same ? null : { path, line };
      draw();
      return;
    }
    const lines = breakpoints[path] ?? [];
    breakpoints[path] = lines.includes(line) ? lines.filter((l) => l !== line) : [...lines, line];
    save();
    draw();
  });
  editor.onDidChangeModel(async () => {
    draw();
    revealStop();
    times.clear();
    if (!editor.getModel()) return;
    if (profiles) showTimes();
    if (revealLine && revealLine.path === modelPath()) {
      editor.revealLineInCenter(revealLine.line);
      revealLine = null;
    }
    if (state.status !== "idle") return;
    // The file may have been edited while another one was open.
    breakpoints = await movedBreakpoints();
    draw();
  });

  async function post(name, body) {
    try {
      const response = await fetch(`/api/debug/${name}`, { method: "POST", body: JSON.stringify(body) });
      if (!response.ok) throw new Error(await response.text());
      return true;
    } catch (err) {
      statusText.textContent = statusText.title = err.message;
      return false;
    }
  }

  function showCalls() {
    const calls = stop ? state.calls : [];
    // The calls around the folder's outermost one only start the program.
    const last = calls.findLastIndex((c) => c.path);
    // A panic goes through many library functions. Only the one that was called
    // from the folder's code says something.
    const first = calls[0]?.function.includes("rust_panic") ? Math.max(0, calls.findIndex((c) => c.path) - 1) : 0;
    callsPanel.replaceChildren(...calls.slice(first, last + 1 || calls.length).map((c) => {
      const button = document.createElement("button");
      const place = document.createElement("span");
      place.className = "place";
      place.textContent = c.path ? `${c.path}:${c.line}` : "library";
      button.append(c.function, place);
      button.title = c.function;
      button.disabled = !c.path;
      button.classList.toggle("selected", c.depth === state.depth);
      button.onclick = () => post("call", { depth: c.depth });
      return button;
    }));
  }

  // The input line appears when the program first reads stdin. It then stays
  // until the program ends, so that it doesn't vanish while typing.
  function showInput() {
    const waiting = state.waitingInput === true;
    const started = waiting && !inputForm.classList.contains("waiting");
    inputForm.classList.toggle("waiting", waiting);
    input.placeholder = waiting ? "The program is waiting for input" : "Input for the program";
    if (state.status === "idle") {
      inputForm.hidden = true;
      input.value = "";
    } else if (waiting) {
      inputForm.hidden = false;
    }
    if (started) {
      input.focus();
      outputPanel.scrollTop = outputPanel.scrollHeight;
    }
  }
  inputForm.onsubmit = async (event) => {
    event.preventDefault();
    const line = input.value;
    input.value = "";
    if (!await post("input", { line }) && !input.value) input.value = line;
  };
  document.getElementById("input-end").onclick = () => post("input", { end: true });

  // The programs of the cargo project, if there is one. Run builds the selected
  // one. Without them, the path of a program has to be typed in.
  const targetSelect = document.getElementById("target");
  let targets = [];
  let targetsAsked = false;
  const targetKey = (t) => `${t.package} ${t.kind} ${t.name} ${t.test}`;
  // Each program has its own arguments.
  const argumentsInput = document.getElementById("arguments");
  const argumentsKey = () => {
    const target = selectedTarget();
    return target ? targetKey(target) : "";
  };
  const addArguments = document.getElementById("add-arguments");
  addArguments.onclick = () => {
    argumentsInput.hidden = false;
    addArguments.hidden = true;
    argumentsInput.focus();
  };
  argumentsInput.addEventListener("blur", () => showTargets());
  argumentsInput.onchange = () => {
    choices.arguments[argumentsKey()] = argumentsInput.value;
    save();
  };

  function selectedTarget() {
    return language() === "rust" ? targets[targetSelect.selectedIndex] : undefined;
  }

  async function loadTargets() {
    targetsAsked = true;
    try {
      targets = await request("/api/targets");
    } catch (err) {
      targets = [];
      if (state.status === "idle" && !state.message) statusText.textContent = statusText.title = `No cargo project: ${err.message}`;
    }
    const chosen = choices.target;
    const groups = new Map();
    for (const t of targets) {
      if (!groups.has(t.group)) {
        groups.set(t.group, document.createElement("optgroup"));
        groups.get(t.group).label = t.group;
      }
      groups.get(t.group).append(new Option(t.label, targetKey(t)));
    }
    targetSelect.replaceChildren(...groups.values());
    targetSelect.selectedIndex = Math.max(0, targets.findIndex((t) => targetKey(t) === chosen));
    showTargets();
    detectTcp();
  }
  targetSelect.onchange = () => {
    choices.target = targetSelect.value;
    save();
    showTargets();
  };

  function showTargets() {
    const use = language() === "rust" && targets.length > 0;
    if (benchmarkKey() !== modeKey && state.status === "idle") {
      modeKey = benchmarkKey();
      setMode(choices.modes[modeKey] ?? (mode === "tcp" ? "debug" : mode));
      detectTcp();
    }
    targetSelect.hidden = !use;
    programInput.hidden = use;
    targetSelect.disabled = state.status !== "idle";
    argumentsInput.disabled = state.status !== "idle";
    benchmarkName.disabled = state.status !== "idle";
    if (benchmarkName.dataset.key !== benchmarkKey()) {
      benchmarkName.dataset.key = benchmarkKey();
      benchmarkName.value = choices.benchmarks[benchmarkKey()] ?? "";
    }
    showBenchmarkButton.textContent = `Benchmark: ${benchmarkName.value.trim()}`;
    showBenchmarkButton.hidden = mode !== "profile" || !benchmarkName.value.trim() || state.status !== "idle";
    if (argumentsInput.dataset.key !== argumentsKey()) {
      argumentsInput.dataset.key = argumentsKey();
      argumentsInput.value = choices.arguments[argumentsKey()] ?? "";
    }
    const noArguments = Boolean(selectedTarget()?.test); // tests don't get any
    argumentsInput.hidden = noArguments || !argumentsInput.value && document.activeElement !== argumentsInput;
    addArguments.hidden = noArguments || !argumentsInput.hidden || state.status !== "idle";
    versions.show();
  }
  // The project can have changed while another window was in use.
  window.addEventListener("focus", () => {
    if (language() === "rust" && state.status === "idle") loadTargets();
  });

  function language() {
    return languageSelect.value === "auto" ? state.language : languageSelect.value;
  }

  // Shows only the parts of the page that are made for the language.
  function showLanguage() {
    const name = { c: "C", rust: "Rust" }[state.language];
    languageSelect.options[0].textContent = name ? `Auto: ${name}` : "Auto";
    document.body.dataset.language = language() ?? "";
    if (language() === "rust") showView(null);
    if (language() === "rust" && !targetsAsked) loadTargets();
    showTargets();
  }
  languageSelect.onchange = () => {
    choices.language = languageSelect.value;
    save();
    showLanguage();
  };

  const modeButtons = [...document.querySelectorAll("#mode button")];
  let modeKey = null; // the program that the mode is for
  function setMode(next) {
    if (next === mode) return;
    mode = next;
    history.close();
    showPanels();
    threads.setVisible(showsProfile());
    versions.show();
    statusText.textContent = statusText.title = message();
    showTcp();
    draw();
    if (profiles) showTimes();
  }
  for (const button of modeButtons) {
    button.onclick = () => {
      setMode(button.dataset.mode);
      choices.mode = choices.modes[modeKey ?? benchmarkKey()] = mode;
      if (mode === "tcp") choices.tcpSeen[modeKey] = true;
      save();
      showTargets();
    };
  }
  // What agd found out about the TCP connections of the chosen program
  let network = null; // { listens, connects, sure, places }, or null if unknown
  let networkKey = null; // the program that it is for
  let detecting = 0;
  const tcpBox = document.getElementById("tcp-shown");
  const usesTcp = () => Boolean(network && (network.listens || network.connects));
  const showsTcp = () => Boolean(selectedTarget()) && (choices.tcp[modeKey] ?? usesTcp());
  async function detectTcp() {
    const target = selectedTarget(), key = benchmarkKey(), id = ++detecting;
    if (networkKey !== key) network = null;
    const found = target ? await request(`/api/network?target=${encodeURIComponent(JSON.stringify(target))}`).catch(() => null) : null;
    if (id !== detecting) return;
    network = found;
    networkKey = key;
    showTcp();
    showPanels();
    // The mode was for another program, or the code has changed.
    if (mode === "tcp" && !showsTcp() && targetsAsked && state.status === "idle") setMode("debug");
  }
  tcpBox.onchange = () => {
    if (tcpBox.checked === usesTcp()) delete choices.tcp[modeKey];
    else choices.tcp[modeKey] = tcpBox.checked;
    save();
    if (mode === "tcp" && !showsTcp()) setMode("debug");
    showTcp();
    showPanels();
  };
  const describeTcp = () => !usesTcp() ? "agd found no use of TCP in this program."
    : network.listens ? `A server: it ${network.sure ? "listens" : "seems to listen"} for TCP connections${network.connects ? ", and also connects to others" : ""}.`
      : `A client: it ${network.sure ? "connects" : "seems to connect"} to others with TCP.`;
  function showTcp() {
    const button = modeButtons.find((b) => b.dataset.mode === "tcp");
    const isSuggested = mode !== "tcp" && usesTcp() && !choices.tcpSeen[modeKey];
    button.title = describeTcp();
    button.classList.toggle("suggested", isSuggested);
    tcpBox.checked = showsTcp();
    serveButton.textContent = !network || network.listens ? "Start server" : "Run";
    if (network) requests.show(modeKey);
    document.getElementById("tcp-label").hidden = !selectedTarget();
    if (mode !== "tcp") return;
    const line = (tag, className, text) => {
      const e = document.createElement(tag);
      e.className = className;
      e.textContent = text;
      return e;
    };
    const places = (network?.places ?? []).map((p) => {
      const button = line("button", "", "");
      button.type = "button";
      button.disabled = p.path.startsWith("../");
      button.title = p.text;
      button.append(line("code", "", p.text), line("span", "", `${p.path}:${p.line} · ${p.listens ? "listens" : "connects"}`));
      button.onclick = () => jump({ path: p.path, line: p.line });
      return button;
    });
    const note = network?.sure ? usesTcp() || !places.length ? "" : "These lines are in the source, but the compiler left them out, as nothing uses them."
      : !usesTcp() ? "" : "This is a guess from the source code. agd knows for sure after the program was built.";
    document.getElementById("tcp").replaceChildren(line("p", "", describeTcp()), ...places, ...note ? [line("p", "note", note)] : []);
  }

  const showsProfile = () => state.profiles > 0 && mode === "profile";

  // Shows only what can be used now.
  let shownView = null; // the id of the open view
  let debugging = false; // stopped, or on the way to the next stop
  function showPanels() {
    failedBar.hidden = !showsFailed();
    const idle = state.status === "idle", profiled = showsProfile();
    document.body.dataset.mode = mode;
    for (const button of modeButtons) {
      button.setAttribute("aria-pressed", button.dataset.mode === mode);
      button.disabled = !idle;
      button.hidden = !idle && button.dataset.mode !== mode || button.dataset.mode === "tcp" && !showsTcp() && mode !== "tcp";
    }
    repeatButton.hidden = !state.canRepeat || mode !== "profile";
    document.body.dataset.status = state.status;
    runButton.hidden = !idle || mode !== "debug";
    profileButton.hidden = !idle || mode !== "profile";
    serveButton.hidden = !idle || mode !== "tcp";
    stopButton.hidden = idle;
    steps.hidden = !debugging;
    benchmarkLabel.hidden = !profiled || !idle || !hasRuns;
    historyButton.hidden = !profiled;
    views.hidden = mode !== "debug" || !debugging && shownView === null;
    const hasOutput = isOwn() && Boolean(state.output) || !inputForm.hidden;
    aside.classList.toggle("profiled", profiled);
    aside.classList.toggle("debugging", debugging);
    outputTitle.hidden = outputPanel.hidden = !hasOutput;
    aside.hidden = divider.hidden = !debugging && !profiled && !hasOutput && !(mode === "tcp" && idle);
  }

  function showState(next) {
    const ended = state.status !== "idle" && next.status === "idle";
    state = next;
    if (ended) detectTcp(); // there is a newer build
    if (state.status !== "idle" && state.mode) setMode(state.mode); // as another tab can have started it
    showLanguage();
    runButton.disabled = serveButton.disabled = profileButton.disabled = state.status !== "idle";
    repeatButton.disabled = false;
    trackBox.disabled = state.status !== "idle";
    for (const button of resumeButtons) button.disabled = state.status !== "stopped";
    showInput();
    variables.setRunning(state.status === "running");
    statusText.textContent = statusText.title = message();
    if (outputPanel.textContent !== state.output) {
      outputPanel.textContent = state.output;
      outputPanel.scrollTop = outputPanel.scrollHeight;
    }

    // While a program steps it is running for a moment, and nothing should flicker.
    debugging = state.status === "stopped" || state.status === "running" && stop !== 0;
    showPanels();
    threads.setVisible(showsProfile());
    versions.setState(state);
    requests.setState(state);
    showFailed();
    if (tried !== state.tried) {
      tried = state.tried;
      versions.update();
    }
    if (profiles !== state.profiles) {
      const isNew = profiles !== null;
      profiles = state.profiles;
      counted = state.counted;
      if (profiles) {
        threads.update(true).then(() => showTimes(isNew)); // the lines have the colors of the threads
        showBenchmark();
        hotspots.update();
        history.reload();
      }
    } else if (state.counted !== counted) { // the same profile, now with the calls
      counted = state.counted;
      threads.update(false).then(() => showTimes());
      showBenchmark();
      hotspots.update();
      history.reload();
    }

    if (state.status === "running") { // keep the old variables until the next stop
      draw();
      return;
    }
    // Output can also arrive while stopped, without a new stop.
    const nextStop = state.status === "stopped" ? state.stop : 0;
    if (nextStop === stop && (!stop || state.depth === depth)) {
      draw();
      return;
    }
    if (nextStop !== stop) skipTarget = null;
    if (nextStop && nextStop !== stop) history.close(); // to show the line
    stop = nextStop;
    depth = state.depth;
    showCalls();
    if (stop) {
      variables.show(state);
      graph.show(state);
      memory.show(state);
    } else {
      variables.clear();
      graph.clear();
      memory.clear();
    }
    lookup.setActive(stop !== 0);
    draw();
    if (state.path && state.path !== modelPath()) {
      location.hash = encodeURIComponent(state.path);
    } else {
      revealStop();
    }
  }

  function onDrag(divider, move) {
    divider.onpointerdown = (event) => {
      event.preventDefault();
      divider.setPointerCapture(event.pointerId);
    };
    divider.onpointermove = (event) => {
      if (divider.hasPointerCapture(event.pointerId)) move(event);
    };
  }
  onDrag(divider, (event) => {
    const width = Math.min(Math.max(window.innerWidth - event.clientX, 150), window.innerWidth * 0.7);
    aside.style.width = `${width}px`;
  });

  // The views open below the code, one at a time.
  const viewDivider = document.getElementById("view-divider");
  onDrag(viewDivider, (event) => {
    const height = Math.min(Math.max(window.innerHeight - event.clientY, 100), window.innerHeight - 180);
    document.querySelector("main").style.setProperty("--view-height", `${height}px`);
  });
  const viewButtons = [...document.querySelectorAll("#views button")];
  function showView(id) {
    if (id === shownView) return;
    shownView = id;
    for (const button of viewButtons) {
      const pressed = button.dataset.view === id;
      button.setAttribute("aria-pressed", pressed);
      document.getElementById(button.dataset.view).hidden = !pressed;
    }
    viewDivider.hidden = id === null;
    graph.setVisible(id === "graph-view");
    memory.setVisible(id === "memory-view");
    showPanels();
  }
  for (const button of viewButtons) {
    button.onclick = () => showView(button.dataset.view === shownView ? null : button.dataset.view);
  }

  // In the TCP mode too
  serveButton.onclick = (event) => document.getElementById("toolbar").onsubmit(event);
  document.getElementById("toolbar").onsubmit = async (event) => {
    event.preventDefault();
    if (mode === "profile") return;
    const program = programInput.value.trim();
    runButton.disabled = serveButton.disabled = profileButton.disabled = true;
    try {
      breakpoints = await movedBreakpoints();
      draw();
      const response = await fetch("/api/debug/start", {
        method: "POST",
        body: JSON.stringify({ mode, target: selectedTarget(), program, arguments: argumentsInput.value, breakpoints, trackMemory: trackBox.checked && language() !== "rust" }),
      });
      if (!response.ok) throw new Error(await response.text());
    } catch (err) {
      statusText.textContent = statusText.title = err.message;
      runButton.disabled = serveButton.disabled = profileButton.disabled = state.status !== "idle";
    }
  };

  repeatButton.onclick = async () => {
    repeatButton.disabled = true;
    try {
      const response = await fetch("/api/profile/repeat", { method: "POST" });
      if (!response.ok) throw new Error(await response.text());
    } catch (err) {
      statusText.textContent = statusText.title = err.message;
      repeatButton.disabled = false;
    }
  };

  profileButton.onclick = async () => {
    runButton.disabled = profileButton.disabled = true;
    const program = programInput.value.trim();
    try {
      const response = await fetch("/api/profile", {
        method: "POST",
        body: JSON.stringify({ target: selectedTarget(), program, arguments: argumentsInput.value, benchmark: benchmarkName.value }),
      });
      if (!response.ok) throw new Error(await response.text());
    } catch (err) {
      statusText.textContent = statusText.title = err.message;
      runButton.disabled = serveButton.disabled = profileButton.disabled = state.status !== "idle";
    }
  };

  async function resume(action, target) {
    for (const button of resumeButtons) button.disabled = true;
    variables.cancel();
    graph.cancel();
    memory.cancel();
    lookup.cancel();
    try {
      const response = await fetch("/api/debug/resume", {
        method: "POST",
        body: JSON.stringify({ action, ...target }),
      });
      if (!response.ok) throw new Error(await response.text());
    } catch (err) {
      variables.resumeFailed();
      graph.resumeFailed();
      memory.resumeFailed();
      lookup.setActive(true);
      for (const button of resumeButtons) button.disabled = state.status !== "stopped";
      statusText.textContent = statusText.title = err.message;
    }
  }
  stepOutButton.onclick = () => resume("stepOut");
  nextButton.onclick = () => resume("next");
  stepInButton.onclick = () => resume("stepIn");
  continueButton.onclick = () => resume("continue", skipTarget);
  stopButton.onclick = () => fetch("/api/debug/stop", { method: "POST" });

  draw();
  if (remembered.error) statusText.textContent = statusText.title = `Could not load the breakpoints: ${remembered.error}`;
  const events = new EventSource("/api/debug/events");
  events.onmessage = (event) => showState(JSON.parse(event.data));
  events.onerror = () => { statusText.textContent = "Lost the connection to agd"; };
  return {
    isBusy: () => state.status !== "idle",
    movedBreakpoints,
    // For when the text in the editor was replaced by a newer one.
    fileUpdated(moved) {
      breakpoints = moved;
      draw();
      detectTcp();
      if (!profiles) return;
      showTimes();
      hotspots.update(); // the functions may have moved
    },
  };
}
