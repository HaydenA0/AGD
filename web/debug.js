"use strict";

// Called by app.js once the editor exists.
function startDebugUI(editor) {
  const programInput = document.getElementById("program");
  const runButton = document.getElementById("run");
  const nextButton = document.getElementById("next");
  const stepInButton = document.getElementById("step-in");
  const continueButton = document.getElementById("continue");
  const stopButton = document.getElementById("stop");
  const statusText = document.getElementById("status");
  const variablesPanel = document.getElementById("variables");
  const outputPanel = document.getElementById("output");

  // Breakpoints as { path: [line, ...] }. sessionStorage keeps them, and the
  // program, when the page is reloaded.
  const breakpoints = JSON.parse(sessionStorage.getItem("breakpoints") ?? "{}");
  programInput.value = sessionStorage.getItem("program") ?? "";
  let state = { status: "idle" };
  let stop = 0; // the stop whose variables are on screen, 0 if none
  let skipTarget = null; // { path, line }, the yellow mark

  // Which variables are expanded, and the element counts that were set, so
  // that they survive a step. Keys are the names from the scope down.
  const expanded = new Set(["Local"]);
  const counts = new Map();

  const decorations = editor.createDecorationsCollection();

  function modelPath() {
    return editor.getModel()?.uri.path.slice(1);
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
    if (path && state.status === "stopped" && state.path === path) {
      marks.push({
        range: new monaco.Range(state.line, 1, state.line, 1),
        options: { isWholeLine: true, className: "stopped-line" },
      });
    }
    decorations.set(path ? marks : []);
    continueButton.textContent = skipTarget ? `Skip to line ${skipTarget.line}` : "Continue";
  }

  function revealStop() {
    if (state.status === "stopped" && state.path === modelPath()) {
      editor.revealLineInCenterIfOutsideViewport(state.line);
    }
  }

  editor.onMouseDown((event) => {
    const { GUTTER_GLYPH_MARGIN, GUTTER_LINE_NUMBERS } = monaco.editor.MouseTargetType;
    const path = modelPath();
    if (!path || ![GUTTER_GLYPH_MARGIN, GUTTER_LINE_NUMBERS].includes(event.target.type)) return;
    const line = event.target.position.lineNumber;
    if (state.status === "stopped") {
      const same = skipTarget?.path === path && skipTarget.line === line;
      skipTarget = same ? null : { path, line };
      draw();
      return;
    }
    const lines = breakpoints[path] ?? [];
    breakpoints[path] = lines.includes(line) ? lines.filter((l) => l !== line) : [...lines, line];
    sessionStorage.setItem("breakpoints", JSON.stringify(breakpoints));
    draw();
  });
  editor.onDidChangeModel(() => {
    draw();
    revealStop();
  });

  function row(tag, name, value, type) {
    const element = document.createElement(tag);
    const label = document.createElement("span");
    label.className = "name";
    label.textContent = name;
    element.append(label);
    if (value !== undefined) element.append(` = ${value}`);
    if (type) element.title = type;
    return element;
  }

  async function fetchVariables(url, options) {
    const response = await fetch(url, options);
    if (!response.ok) throw new Error(await response.text());
    return response.json();
  }

  function showVariables(container, variables, parentKey) {
    container.replaceChildren(...variables.map((v) => {
      const key = `${parentKey}/${v.name}`;
      if (isPointer(v)) {
        return group(key, v.name, v.value, v.type, (children) => showPointer(children, v, key));
      }
      if (v.variablesReference) return parent(key, v.name, v.variablesReference, v.value, v.type);
      const leaf = row("div", v.name, v.value, v.type);
      leaf.className = "leaf";
      return leaf;
    }));
  }

  // Pointers that the adapter shows as more than an address, such as strings
  // and Rust references to a Vec, already have useful children.
  function isPointer(v) {
    return v.evaluateName && /\*$/.test(v.type) && !/^(const )?void \*$/.test(v.type)
      && /^0x/.test(v.value) && !/^0x0+$/.test(v.value);
  }

  // The length of the array behind a pointer isn't known, so the user sets how
  // many elements to read. Pointers to structs usually point to just one.
  async function showPointer(container, v, key) {
    const label = document.createElement("label");
    label.className = "count";
    label.title = "The debugger doesn't know the length. Elements past the end of the array are garbage.";
    const input = document.createElement("input");
    input.type = "number";
    input.min = 1;
    input.max = 1000;
    label.append("elements: ", input);
    const list = document.createElement("div");
    container.replaceChildren(label, list);

    const load = async () => {
      try {
        showVariables(list, await fetchVariables("/api/debug/elements", {
          method: "POST",
          body: JSON.stringify({ expr: v.evaluateName, count: Number(input.value) }),
        }), key);
      } catch (err) {
        list.textContent = err.message;
      }
    };
    input.onchange = () => {
      counts.set(key, input.value);
      return load();
    };
    const number = /^(const )?(unsigned |signed )?(char|short|int|long|float|double|_Bool|bool|u?int\d+_t|size_t)( long| int)* \*$/;
    input.value = counts.get(key) ?? (number.test(v.type) ? 10 : 1);
    await load();
  }

  // A scope, struct, array, etc.
  function parent(key, name, ref, value, type) {
    return group(key, name, value, type, async (children) => {
      showVariables(children, await fetchVariables(`/api/debug/variables?ref=${ref}`), key);
    });
  }

  // A row that calls fill(children) the first time it is expanded.
  function group(key, name, value, type, fill) {
    const details = document.createElement("details");
    const children = document.createElement("div");
    details.append(row("summary", name, value, type), children);
    let loaded = false;
    details.open = expanded.has(key); // fires ontoggle
    details.ontoggle = async () => {
      if (details.open) expanded.add(key);
      else expanded.delete(key);
      if (!details.open || loaded) return;
      loaded = true;
      try {
        await fill(children);
      } catch (err) {
        loaded = false;
        children.textContent = err.message;
      }
    };
    return details;
  }

  function showState(next) {
    state = next;
    runButton.disabled = state.status !== "idle";
    stopButton.disabled = state.status === "idle";
    for (const button of [nextButton, stepInButton, continueButton]) {
      button.disabled = state.status !== "stopped";
    }
    variablesPanel.classList.toggle("stale", state.status === "running");
    statusText.textContent = statusText.title = state.message;
    if (outputPanel.textContent !== state.output) {
      outputPanel.textContent = state.output;
      outputPanel.scrollTop = outputPanel.scrollHeight;
    }

    if (state.status === "running") { // keep the old variables until the next stop
      draw();
      return;
    }
    // Output can also arrive while stopped, without a new stop.
    const nextStop = state.status === "stopped" ? state.stop : 0;
    if (nextStop === stop) {
      draw();
      return;
    }
    stop = nextStop;
    skipTarget = null;
    const scopes = state.scopes ?? [];
    variablesPanel.replaceChildren(...scopes.map((s) => parent(s.name, s.name, s.variablesReference)));
    draw();
    if (state.path && state.path !== modelPath()) {
      location.hash = encodeURIComponent(state.path);
    } else {
      revealStop();
    }
  }

  // Dragging the divider resizes the right panel.
  const divider = document.getElementById("divider");
  divider.onpointerdown = (event) => {
    event.preventDefault();
    divider.setPointerCapture(event.pointerId);
  };
  divider.onpointermove = (event) => {
    if (!divider.hasPointerCapture(event.pointerId)) return;
    const width = Math.min(Math.max(window.innerWidth - event.clientX, 150), window.innerWidth * 0.7);
    document.querySelector("aside").style.width = `${width}px`;
  };

  document.getElementById("toolbar").onsubmit = async (event) => {
    event.preventDefault();
    const program = programInput.value.trim();
    sessionStorage.setItem("program", program);
    runButton.disabled = true;
    try {
      const response = await fetch("/api/debug/start", {
        method: "POST",
        body: JSON.stringify({ program, breakpoints }),
      });
      if (!response.ok) throw new Error(await response.text());
    } catch (err) {
      statusText.textContent = statusText.title = err.message;
      runButton.disabled = state.status !== "idle";
    }
  };

  async function resume(action, target) {
    try {
      const response = await fetch("/api/debug/resume", {
        method: "POST",
        body: JSON.stringify({ action, ...target }),
      });
      if (!response.ok) throw new Error(await response.text());
    } catch (err) {
      statusText.textContent = statusText.title = err.message;
    }
  }
  nextButton.onclick = () => resume("next");
  stepInButton.onclick = () => resume("stepIn");
  continueButton.onclick = () => resume("continue", skipTarget);
  stopButton.onclick = () => fetch("/api/debug/stop", { method: "POST" });

  const events = new EventSource("/api/debug/events");
  events.onmessage = (event) => showState(JSON.parse(event.data));
  events.onerror = () => { statusText.textContent = "Lost the connection to agd"; };
}
