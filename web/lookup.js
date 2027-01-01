"use strict";

// Shows the value of the variable that is selected in the editor.
function createLookup(editor) {
  const box = document.createElement("div");
  box.className = "lookup";
  let position = null;
  let active = false; // whether the program is stopped
  let latest = 0; // increases with every update, so an outdated one is dropped
  let timer;

  const widget = {
    getId: () => "agd.lookup",
    getDomNode: () => box,
    getPosition: () => position && {
      position,
      preference: [
        monaco.editor.ContentWidgetPositionPreference.BELOW,
        monaco.editor.ContentWidgetPositionPreference.ABOVE,
      ],
    },
  };
  editor.addContentWidget(widget);

  function place(at) {
    position = at;
    editor.layoutContentWidget(widget);
  }

  // Returns the selected variable, or "" if the selection isn't one.
  function selectedPath() {
    const model = editor.getModel();
    const selection = editor.getSelection();
    if (!model || !selection || selection.isEmpty() || selection.startLineNumber !== selection.endLineNumber) return "";
    const line = model.getLineContent(selection.startLineNumber);
    const text = model.getValueInRange(selection).trim();
    const before = line.slice(0, selection.startColumn - 1);
    const after = line.slice(selection.endColumn - 1);
    if (!/^[*&]*[A-Za-z_]\w*(\.\w+|->\w+|\[[\w\s.+*-]+\])*$/.test(text)) return "";
    if (/^\s*!?\(/.test(after)) return ""; // a function or a Rust macro
    // Double-clicking a field selects only its name, so add what it belongs to.
    if (/(\.|->)$/.test(before)) {
      const owner = before.match(/[A-Za-z_]\w*(\[[\w\s.+*-]+\])*((\.|->)\w+(\[[\w\s.+*-]+\])*)*(\.|->)$/);
      return owner && !/[).]$/.test(before.slice(0, owner.index)) ? owner[0] + text : "";
    }
    return text;
  }

  function span(className, text) {
    const element = document.createElement("span");
    element.className = className;
    element.textContent = text;
    return element;
  }

  async function update() {
    const id = ++latest;
    const path = active ? selectedPath() : "";
    if (!path) {
      place(null);
      return;
    }
    const at = editor.getSelection().getStartPosition();
    const parts = [];
    try {
      const v = await request(`/api/debug/lookup?path=${encodeURIComponent(path)}`);
      parts.push(span("name", path), ` = ${v.value}`);
      if (isPointer(v) && !/^0x0+$/.test(v.value)) {
        const count = defaultCount(v);
        const values = (await requestElements(path, count).catch(() => [])).map((e) => e.value);
        if (values.length) parts.push(` → ${values.join(", ")}${count > 1 ? ", …" : ""}`);
      }
      parts.push(span("type", v.rustType ?? v.type));
    } catch (err) {
      parts.push(span("type", err.message));
    }
    if (id !== latest) return;
    box.replaceChildren(...parts);
    place(at);
  }

  // Selecting with the mouse fires many events, so wait for a short pause.
  function schedule() {
    clearTimeout(timer);
    timer = setTimeout(update, 120);
  }
  editor.onDidChangeCursorSelection(schedule);
  editor.onDidChangeModel(schedule);

  return {
    // Call when the program stops, with true, and when it ends, with false.
    setActive(value) {
      active = value;
      schedule();
    },
    // Call before resuming: a lookup that is still going would only fail.
    cancel() {
      latest++;
      clearTimeout(timer);
    },
  };
}
