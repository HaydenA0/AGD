"use strict";

// After a profile, this takes the place of the variables: the functions that
// did the most work themselves, and how the program got to the chosen one.
function createHotspots(jump) {
  const list = document.getElementById("hot");
  const way = document.getElementById("way");
  const wayTitle = document.getElementById("way-title");
  let chosen = null; // path and name
  let latest = 0;

  const key = (f) => `${f.path}\0${f.name}`;
  const element = (tag, className, text = "") => {
    const e = document.createElement(tag);
    e.className = className;
    e.textContent = text;
    return e;
  };

  function showWay(f) {
    wayTitle.textContent = f ? `Call path to ${f.name}` : "Call path";
    if (!f) return way.replaceChildren();
    const steps = [...f.callers.map((c) => ({ ...c, line: c.at || c.line })), { ...f, line: f.at || f.line }];
    way.replaceChildren(...steps.map((step, i) => {
      const button = element("button", i === steps.length - 1 ? "selected" : "");
      button.append(element("span", "", step.name), element("span", "place", `${step.path}:${step.line}`));
      button.title = i === steps.length - 1 ? `Go to the line in ${step.name} that took time` : `Go to where ${step.name} calls ${steps[i + 1].name}`;
      button.onclick = () => jump({ path: step.path, line: step.line });
      return button;
    }));
  }

  function choose(f) {
    chosen = f ? key(f) : null;
    for (const row of list.children) row.classList.toggle("selected", row.dataset.key === chosen);
    showWay(f);
  }

  return {
    async update() {
      const id = ++latest;
      const { functions, average } = await request("/api/hotspots").catch(() => ({ functions: [] }));
      if (id !== latest) return;
      if (!functions.length) {
        list.replaceChildren(element("p", "", "The profile has no samples in your code. If the program is short, Repeat can help."));
        choose(null);
        return;
      }
      const most = Math.max(...functions.map((f) => f.percent));
      list.replaceChildren(...functions.map((f) => {
        const row = element("button", "");
        row.dataset.key = key(f);
        row.style.setProperty("--part", `${100 * f.percent / most}%`);
        const details = [`${f.path}:${f.line}`];
        if (f.calls) details.push(many(f.calls, "call"));
        if (f.allocations) details.push(many(f.allocations.count, "alloc"));
        if (f.inside) details.push(`${Math.round(f.insidePercent)}% in ${f.inside}`);
        const head = element("span", "head");
        head.append(element("span", "name", f.name), element("span", "value", `${formatMs(f.ms, average)} (${f.percent < 1 ? "<1" : Math.round(f.percent)}%)`));
        row.append(head, element("span", "details", details.join(" · ")));
        row.title = `Time in ${f.name} itself and in the library functions it calls, without your other functions`;
        row.onclick = () => {
          choose(f);
          jump({ path: f.path, line: f.line });
        };
        return row;
      }));
      choose(functions.find((f) => key(f) === chosen) ?? functions[0]);
    },
  };
}
