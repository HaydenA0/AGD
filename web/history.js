"use strict";

// The History view: all saved profiles of a benchmark, and two of them compared.
function createHistory(jump) {
  const view = document.getElementById("history");
  const button = document.getElementById("show-history");
  const select = document.getElementById("history-benchmark");
  const runsTable = document.getElementById("history-runs");
  const result = document.getElementById("history-result");
  const editorBox = document.getElementById("editor");
  let benchmarks = [];
  let before = null, after = null; // ids of runs
  let latest = 0;
  let diff = null; // the editor with the source of a function

  const cell = (content, className = "") => {
    const td = document.createElement("td");
    td.className = className;
    td.append(content);
    return td;
  };
  const row = (...cells) => {
    const tr = document.createElement("tr");
    tr.append(...cells);
    return tr;
  };
  const head = (...names) => {
    const thead = document.createElement("thead");
    thead.append(row(...names.map((name) => {
      const th = document.createElement("th");
      th.append(name);
      return th;
    })));
    return thead;
  };
  const heat = (change) => change < 0 ? "better" : change > 0 ? "worse" : "";
  const time = (run) => run.samples ? formatMs(run.ms, run.repeated) : "too short";
  const wallTime = (run) => run.wallMs ? formatMs(run.wallMs, run.repeated) : "–";
  const CPU_TITLE = "Time on the CPU, of all threads added up. An average counts only your code.";
  const WALL_TITLE = "Time from the start to the end of the program, with all waiting. An average also has the time for starting it.";
  const titled = (text, title) => {
    const span = document.createElement("span");
    span.textContent = text;
    span.title = title;
    return span;
  };
  const when = (run) => new Date(run.when).toLocaleString([], { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", second: "2-digit" });

  function closeDiff() {
    if (!diff) return;
    const models = diff.editor.getModel();
    diff.editor.dispose();
    models.original.dispose();
    models.modified.dispose();
    diff.box.remove();
    diff = null;
  }

  function showDiff(f) {
    const same = diff?.f === f;
    closeDiff();
    if (same) return;
    const box = document.createElement("div");
    box.className = "history-diff";
    result.append(box);
    const language = f.path.endsWith(".rs") ? "rust" : "cpp";
    const editor = monaco.editor.createDiffEditor(box, { theme: "vs-dark", readOnly: true, automaticLayout: true, minimap: { enabled: false }, scrollBeyondLastLine: false, lineNumbers: "off" });
    editor.setModel({ original: monaco.editor.createModel(f.before.text, language), modified: monaco.editor.createModel(f.after.text, language) });
    diff = { f, box, editor };
    box.scrollIntoView({ block: "nearest" });
  }

  // "a → b", or only one of them if both are the same.
  const fromTo = (a, b) => a === b ? a : `${a} → ${b}`;

  function showComparison(c) {
    closeDiff();
    const average = c.before.repeated;
    const summary = document.createElement("p");
    const total = document.createElement("strong");
    total.textContent = fromTo(time(c.before), time(c.after));
    total.className = heat(c.change);
    const counts = c.before.allocations && c.after.allocations ? ` · ${fromTo(number(c.before.allocations.count), number(c.after.allocations.count))} allocations` : "";
    const percent = c.change && c.before.ms ? c.after.ms >= 2 * c.before.ms ? ` (${number(Math.round(10 * c.after.ms / c.before.ms) / 10)}× as long)`
      : ` (${Math.abs(Math.round(100 * (c.after.ms / c.before.ms - 1)))}% ${c.change < 0 ? "less" : "more"})`
      : c.before.repeated !== c.after.repeated ? "" : c.before.samples && c.after.samples ? " (no clear change)" : "";
    const wall = [];
    if (c.before.wallMs || c.after.wallMs) {
      const times = document.createElement("strong");
      times.textContent = fromTo(wallTime(c.before), wallTime(c.after));
      times.className = heat(c.wallChange);
      wall.push(" · ", titled("wall time", WALL_TITLE), " ", times);
    }
    summary.append("Whole program: ", titled("CPU time", CPU_TITLE), " ", total, percent, ...wall, counts);
    const parts = [summary];
    if (c.different.length) {
      const warning = document.createElement("p");
      warning.className = "warning";
      warning.textContent = `Careful, the runs had a different ${c.different.join(", ")}.`;
      parts.push(warning);
    }
    const table = document.createElement("table");
    const body = document.createElement("tbody");
    const count = (get) => (f) => {
      const a = f.before && get(f.before), b = f.after && get(f.after);
      return [a, b].every((n) => n === null || n === undefined) ? "" : fromTo(a == null ? "–" : number(a), b == null ? "–" : number(b));
    };
    const calls = count((t) => t.callsKnown ? t.calls : null);
    const allocations = count((t) => t.allocations?.count);
    const ms = (t, run) => !t ? "–" : t.samples ? formatMs(t.ms, run.repeated) : "0";
    for (const f of c.functions) {
      const name = document.createElement("button");
      name.textContent = f.name;
      name.title = `${f.path}: go to the function`;
      name.onclick = () => jump({ path: f.path, line: (f.after ?? f.before).line });
      let state = f.before && f.after ? "" : f.after ? "new, or not seen before" : "gone, or not seen any more";
      if (f.edited) {
        state = document.createElement("button");
        state.textContent = "Show edit";
        state.onclick = () => showDiff(f);
      }
      const allocationChange = f.before?.allocations && f.after?.allocations ? Math.sign(f.after.allocations.count - f.before.allocations.count) : 0;
      body.append(row(cell(name), cell(fromTo(ms(f.before, c.before), ms(f.after, c.after)), heat(f.change)), cell(calls(f)), cell(allocations(f), heat(allocationChange)), cell(state)));
    }
    table.append(head("Function", average ? "CPU time per run" : "CPU time", "Calls", "Allocations", ""), body);
    parts.push(table);
    result.replaceChildren(...parts);
  }

  async function compare() {
    const id = ++latest;
    closeDiff();
    if (!before || !after || before === after) {
      result.replaceChildren(before || after ? "Choose two different runs to compare them." : "");
      return;
    }
    const query = new URLSearchParams({ benchmark: select.value, before, after });
    try {
      const comparison = await request(`/api/history/compare?${query}`);
      if (id === latest) showComparison(comparison);
    } catch (err) {
      if (id === latest) result.replaceChildren(err.message);
    }
  }

  function showRuns() {
    const runs = benchmarks.find((b) => b.key === select.value)?.runs ?? [];
    // By default the last run with the one before, or with the baseline.
    after = runs[0]?.id ?? null;
    const others = runs.slice(1).filter((run) => run.repeated === runs[0].repeated);
    before = (others.find((run) => run.baseline) ?? others[0] ?? runs[1])?.id ?? null;
    const most = (repeated) => Math.max(...runs.filter((run) => run.repeated === repeated).map((run) => run.ms));
    const choice = (run, name, chosen, set) => {
      const input = document.createElement("input");
      input.type = "radio";
      input.name = `history-${name}`;
      input.checked = run.id === chosen;
      input.setAttribute("aria-label", `${name}: ${when(run)}`);
      input.onchange = () => {
        set(run.id);
        compare();
      };
      return cell(input);
    };
    const body = document.createElement("tbody");
    body.append(...runs.map((run) => {
      const bar = cell(time(run), `bar ${heat(run.change)}`);
      bar.style.setProperty("--part", `${run.ms ? 100 * run.ms / most(run.repeated) : 0}%`);
      bar.title = run.change ? `Clearly ${run.change < 0 ? "less" : "more"} CPU time than the run before it` : "";
      const wall = cell(wallTime(run), heat(run.wallChange));
      wall.title = run.wallChange ? `Clearly ${run.wallChange < 0 ? "faster" : "slower"} than the run before it` : "";
      return row(
        choice(run, "before", before, (id) => { before = id; }), choice(run, "after", after, (id) => { after = id; }),
        cell(when(run)), cell(run.version + (run.baseline ? " (baseline)" : "")), cell(run.repeated ? "average" : "single run"), bar, wall,
        cell(run.allocations ? number(run.allocations.count) : ""), cell(run.allocations ? formatBytes(run.allocations.bytes) : ""));
    }));
    runsTable.replaceChildren(head("Before", "After", "When", "Commit", "Measured", titled("CPU time", CPU_TITLE), titled("Wall time", WALL_TITLE), "Allocations", "Memory"), body);
    compare();
  }
  select.onchange = showRuns;

  async function load() {
    const chosen = select.value;
    try {
      benchmarks = await request("/api/history");
    } catch (err) {
      benchmarks = [];
      result.replaceChildren(err.message);
      return;
    }
    select.replaceChildren(...benchmarks.map((b) => new Option(`${b.label} · ${many(b.runs.length, "run")}`, b.key)));
    if (benchmarks.some((b) => b.key === chosen)) select.value = chosen;
    select.disabled = !benchmarks.length;
    runsTable.hidden = !benchmarks.length;
    if (benchmarks.length) showRuns();
    else result.replaceChildren("There are no saved profiles yet. Profile the program first.");
  }

  function setOpen(open) {
    view.hidden = !open;
    editorBox.hidden = open;
    button.setAttribute("aria-pressed", open);
    if (!open) closeDiff();
  }
  const close = () => setOpen(false);
  button.onclick = () => {
    setOpen(view.hidden);
    if (!view.hidden) {
      select.value = ""; // begin with the benchmark that ran last
      load();
    }
  };
  document.getElementById("close-history").onclick = close;
  window.addEventListener("hashchange", close);
  // The file that is open already doesn't change the hash.
  document.getElementById("tree").addEventListener("click", (event) => {
    if (event.target.closest("button:not(.dir)")) close();
  });
  const open = () => { if (view.hidden) button.onclick(); };
  return { open, close, reload: () => { if (!view.hidden) load(); } };
}
