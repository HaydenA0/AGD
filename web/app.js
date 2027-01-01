"use strict";

const tree = document.getElementById("tree");
const pathBar = document.getElementById("path");

async function api(name, path) {
  const response = await fetch(`/api/${name}?path=${encodeURIComponent(path)}`);
  if (!response.ok) throw new Error((await response.text()).trim());
  return response;
}

function showPath(text, isError = false) {
  pathBar.textContent = text;
  pathBar.classList.toggle("error", isError);
}

// Folders are loaded the first time they are expanded.
async function fillFolder(container, path, depth) {
  const { folder, entries } = await (await api("dir", path)).json();
  for (const { name, dir } of entries) {
    const childPath = path ? `${path}/${name}` : name;
    const row = document.createElement("button");
    row.textContent = name;
    row.style.paddingLeft = `${8 + depth * 12}px`;
    row.dataset.path = childPath;
    container.append(row);
    if (!dir) {
      row.onclick = () => { location.hash = encodeURIComponent(childPath); };
      continue;
    }
    row.className = "dir";
    const children = document.createElement("div");
    children.hidden = true;
    container.append(children);
    let loaded = false;
    row.onclick = async () => {
      children.hidden = !children.hidden;
      row.classList.toggle("open", !children.hidden);
      if (loaded) return;
      loaded = true;
      try {
        await fillFolder(children, childPath, depth + 1);
        markSelected();
      } catch (err) {
        loaded = false;
        showPath(`${childPath}: ${err.message}`, true);
      }
    };
  }
  return folder;
}

// The open file is kept in the URL hash, so reloading the page keeps it open.
function currentPath() {
  return decodeURIComponent(location.hash.slice(1));
}

function markSelected() {
  for (const row of tree.querySelectorAll("button")) {
    row.classList.toggle("selected", row.dataset.path === currentPath());
  }
}

// The version of the file in the editor, to ask if there is a newer one.
let openVersion = null;

async function openCurrent(editor) {
  const path = currentPath();
  markSelected();
  if (!path) return;
  let text, version;
  let error;
  try {
    // Absolute paths are from definitions outside of the folder.
    const response = await api(path.startsWith("/") ? "outside" : "file", path);
    version = response.headers.get("ETag");
    text = await response.text();
  } catch (err) {
    error = err;
  }
  if (path !== currentPath()) return; // another file was clicked meanwhile

  const old = editor.getModel();
  // Monaco picks the language from the file name in the URI.
  const uri = monaco.Uri.from(path.startsWith("/") ? { scheme: "agd-outside", path } : { scheme: "agd", path: `/${path}` });
  openVersion = null;
  editor.setModel(null);
  old?.dispose();
  monaco.editor.getModel(uri)?.dispose(); // from looking up a definition
  if (error) {
    showPath(`${path}: ${error.message}`, true);
    return;
  }
  openVersion = version;
  editor.setModel(monaco.editor.createModel(text, undefined, uri));
  showPath(path);
}

// Replaces only the part of the text that is different, so that the rest keeps
// its place on the screen. Returns the new lines as [first, last].
function updateText(editor, text) {
  const model = editor.getModel();
  const old = model.getLinesContent(), now = text.split(/\r\n|\r|\n/);
  let first = 0, oldEnd = old.length, end = now.length;
  while (first < oldEnd && first < end && old[first] === now[first]) first++;
  while (oldEnd > first && end > first && old[oldEnd - 1] === now[end - 1]) oldEnd--, end--;
  if (first === oldEnd && first === end) return null;

  // What is at the top of the window stays there.
  const top = editor.getVisibleRanges()[0]?.startLineNumber ?? 1;
  const offset = editor.getScrollTop() - editor.getTopForLineNumber(top);
  const lines = now.slice(first, end);
  let range, insert;
  if (first > 0) { // from the end of the line before
    range = new monaco.Range(first, model.getLineMaxColumn(first), oldEnd, model.getLineMaxColumn(oldEnd));
    insert = lines.map((line) => `\n${line}`).join("");
  } else if (oldEnd < old.length) {
    range = new monaco.Range(1, 1, oldEnd + 1, 1);
    insert = lines.map((line) => `${line}\n`).join("");
  } else {
    range = model.getFullModelRange();
    insert = lines.join("\n");
  }
  model.applyEdits([{ range, text: insert }]);
  const newTop = top > oldEnd ? top + end - oldEnd : Math.min(top, model.getLineCount());
  editor.setScrollTop(editor.getTopForLineNumber(newTop) + offset);
  return end > first ? [first + 1, end] : null;
}

// Keeps the open file up to date when another program changes it. ui is from
// startDebugUI.
async function watchFile(editor, ui) {
  const changes = editor.createDecorationsCollection();
  let fading;
  const look = async () => {
    const path = currentPath(), version = openVersion;
    if (!path || !version || document.hidden) return;
    const response = await fetchVersion(path, version);
    if (!response) return;
    if (ui.isBusy()) {
      // The lines must fit to the program that runs.
      if (path === currentPath()) showPath(`${path} (changed, updates when the program ends)`);
      return;
    }
    // Some editors empty a file before they write it. So wait until it rests.
    await new Promise((resolve) => setTimeout(resolve, 100));
    if (await fetchVersion(path, response.version)) return;
    if (ui.isBusy() || path !== currentPath() || version !== openVersion) return;
    const breakpoints = await ui.movedBreakpoints();
    if (ui.isBusy() || path !== currentPath() || version !== openVersion) return;
    openVersion = response.version;
    const lines = updateText(editor, response.text);
    showPath(path);
    ui.fileUpdated(breakpoints);
    if (!lines) return;
    changes.set([{ range: new monaco.Range(lines[0], 1, lines[1], 1), options: { isWholeLine: true, className: "changed-lines" } }]);
    clearTimeout(fading);
    fading = setTimeout(() => changes.clear(), 1500);
  };
  // Returns null if there is no other version.
  const fetchVersion = async (path, version) => {
    const response = await fetch(`/api/file?path=${encodeURIComponent(path)}`, { headers: { "If-None-Match": version }, cache: "no-store" });
    if (response.ok) return { version: response.headers.get("ETag"), text: await response.text() };
    if (response.status === 304 && path === currentPath() && pathBar.textContent !== path) showPath(path); // it is back
    if (response.status === 404 && path === currentPath()) showPath(`${path} (deleted)`, true);
    return null;
  };
  for (;;) {
    // Errors mean that agd is gone, which the status line says.
    await look().catch(() => {});
    await new Promise((resolve) => setTimeout(resolve, 500));
  }
}

fillFolder(tree, "", 0).then(
  (folder) => {
    document.getElementById("folder").textContent = folder;
    document.title = `${folder} - agd`;
    markSelected();
  },
  (err) => showPath(err.message, true),
);

require.config({ paths: { vs: "monaco" } });
require(["vs/editor/editor.main"], () => {
  const editor = monaco.editor.create(document.getElementById("editor"), {
    model: null,
    theme: "vs-dark",
    readOnly: true,
    automaticLayout: true,
    glyphMargin: true,
    renderValidationDecorations: "off",
  });
  window.addEventListener("hashchange", () => openCurrent(editor));
  openCurrent(editor);
  startDebugUI(editor).then((ui) => watchFile(editor, ui));
}, (err) => showPath(`Could not load Monaco: ${err.message ?? err}`, true));
