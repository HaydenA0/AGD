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

async function openCurrent(editor) {
  const path = currentPath();
  markSelected();
  if (!path) return;
  let text;
  let error;
  try {
    text = await (await api("file", path)).text();
  } catch (err) {
    error = err;
  }
  if (path !== currentPath()) return; // another file was clicked meanwhile

  const old = editor.getModel();
  // Monaco picks the language from the file name in the URI.
  const uri = monaco.Uri.from({ scheme: "agd", path: `/${path}` });
  editor.setModel(null);
  old?.dispose();
  if (error) {
    showPath(`${path}: ${error.message}`, true);
    return;
  }
  editor.setModel(monaco.editor.createModel(text, undefined, uri));
  showPath(path);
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
  startDebugUI(editor);
}, (err) => showPath(`Could not load Monaco: ${err.message ?? err}`, true));
