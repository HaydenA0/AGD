"use strict";

// Called by app.js once the editor exists.
function startDebugUI(editor) {
  const programInput = document.getElementById("program");
  const runButton = document.getElementById("run");
  const stopButton = document.getElementById("stop");
  const statusText = document.getElementById("status");
  const variablesPanel = document.getElementById("variables");
  const outputPanel = document.getElementById("output");

  // Breakpoints as { path: [line, ...] }. sessionStorage keeps them, and the
  // program, when the page is reloaded.
  const breakpoints = JSON.parse(sessionStorage.getItem("breakpoints") ?? "{}");
  programInput.value = sessionStorage.getItem("program") ?? "";
  let state = { status: "idle" };
  let stop = ""; // identifies the stop that is on screen

  const decorations = editor.createDecorationsCollection();

  function modelPath() {
    return editor.getModel()?.uri.path.slice(1);
  }

  function draw() {
    const path = modelPath();
    const marks = (breakpoints[path] ?? []).map((line) => ({
      range: new monaco.Range(line, 1, line, 1),
      options: { glyphMarginClassName: "breakpoint" },
    }));
    if (path && state.status === "stopped" && state.path === path) {
      marks.push({
        range: new monaco.Range(state.line, 1, state.line, 1),
        options: { isWholeLine: true, className: "stopped-line" },
      });
    }
    decorations.set(path ? marks : []);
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

  function showVariables(container, variables) {
    container.replaceChildren(...variables.map((v) => {
      if (isPointer(v)) {
        return group(v.name, v.value, v.type, (children) => showPointer(children, v));
      }
      if (v.variablesReference) return scope(v.name, v.variablesReference, v.value, v.type);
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
  async function showPointer(container, v) {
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
        }));
      } catch (err) {
        list.textContent = err.message;
      }
    };
    input.onchange = load;
    const number = /^(const )?(unsigned |signed )?(char|short|int|long|float|double|_Bool|bool|u?int\d+_t|size_t)( long| int)* \*$/;
    input.value = number.test(v.type) ? 10 : 1;
    await load();
  }

  function scope(name, ref, value, type) {
    return group(name, value, type, async (children) => {
      showVariables(children, await fetchVariables(`/api/debug/variables?ref=${ref}`));
    });
  }

  // A row that calls fill(children) the first time it is expanded.
  function group(name, value, type, fill) {
    const details = document.createElement("details");
    const children = document.createElement("div");
    details.append(row("summary", name, value, type), children);
    let loaded = false;
    details.ontoggle = async () => {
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
    statusText.textContent = statusText.title = state.message;
    if (outputPanel.textContent !== state.output) {
      outputPanel.textContent = state.output;
      outputPanel.scrollTop = outputPanel.scrollHeight;
    }

    // Output can also arrive while stopped. Only a new stop rebuilds the
    // variables, otherwise expanded ones would collapse.
    const scopes = state.scopes ?? [];
    const nextStop = state.status === "stopped" ? JSON.stringify([state.path, state.line, scopes]) : "";
    if (nextStop === stop) return;
    stop = nextStop;
    variablesPanel.replaceChildren(...scopes.map((s) => scope(s.name, s.variablesReference)));
    if (variablesPanel.firstChild) variablesPanel.firstChild.open = true;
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
  stopButton.onclick = () => fetch("/api/debug/stop", { method: "POST" });

  const events = new EventSource("/api/debug/events");
  events.onmessage = (event) => showState(JSON.parse(event.data));
  events.onerror = () => { statusText.textContent = "Lost the connection to agd"; };
}
