"use strict";

// Ctrl+click on a name goes to its definition, and the Back button returns.
// Files outside of the folder, such as the standard library, have another
// scheme, because they are only there to read.
// beforeOpen is called before the editor shows another place.
function setUpDefinitions(editor, showMessage, beforeOpen) {
  const back = document.getElementById("back");
  const marks = editor.createDecorationsCollection();
  const visited = []; // positions to go back to
  let target = null; // the position to show when its file is open
  let preview = null; // a model that Monaco needs to underline the name
  let fading;

  const uriOf = ({ path, outside }) => monaco.Uri.from(outside ? { scheme: "agd-outside", path } : { scheme: "agd", path: `/${path}` });
  const pathOf = (uri) => uri.scheme === "agd-outside" ? uri.path : uri.path.slice(1);

  function here() {
    const model = editor.getModel();
    const position = editor.getPosition();
    return model && { path: pathOf(model.uri), line: position.lineNumber, column: position.column, top: editor.getScrollTop() };
  }

  function show() {
    if (!target || !editor.getModel() || pathOf(editor.getModel().uri) !== target.path) return;
    const { line, column = 1, top } = target;
    target = null;
    editor.setPosition({ lineNumber: line, column });
    if (top === undefined) editor.revealLineInCenter(line);
    else editor.setScrollTop(top);
    editor.focus();
    marks.set([{ range: new monaco.Range(line, 1, line, 1), options: { isWholeLine: true, className: "found-line" } }]);
    clearTimeout(fading);
    fading = setTimeout(() => marks.clear(), 1500);
  }

  function open(position) {
    beforeOpen();
    target = position;
    if (currentPath() === position.path && editor.getModel()) show();
    else location.hash = encodeURIComponent(position.path);
  }

  function jump(position) {
    const from = here();
    if (from) visited.push(from);
    back.hidden = !visited.length;
    open(position);
  }
  back.onclick = () => {
    const position = visited.pop();
    back.hidden = !visited.length;
    if (position) open(position);
  };
  editor.onDidChangeModel(show);

  monaco.languages.registerDefinitionProvider(["rust", "c", "cpp"], {
    async provideDefinition(model, position, token) {
      const stop = new AbortController();
      token.onCancellationRequested(() => stop.abort());
      const slow = setTimeout(() => showMessage("Looking for the definition. The first time takes a few seconds, for reading the project"), 700);
      try {
        const response = await fetch("/api/definition", {
          method: "POST",
          signal: stop.signal,
          body: JSON.stringify({ path: pathOf(model.uri), outside: model.uri.scheme === "agd-outside", line: position.lineNumber, column: position.column }),
        });
        if (response.status === 404) return null;
        if (!response.ok) throw new Error(await response.text());
        const found = await response.json();
        const uri = uriOf(found);
        if (!monaco.editor.getModel(uri)) {
          const text = await (await api(found.outside ? "outside" : "file", found.path)).text();
          if (token.isCancellationRequested || model.isDisposed()) return null;
          if (preview !== editor.getModel()) preview?.dispose();
          preview = monaco.editor.getModel(uri) ?? monaco.editor.createModel(text, undefined, uri);
        }
        return { uri, range: new monaco.Range(found.line, found.column, found.line, found.column) };
      } catch (err) {
        if (!stop.signal.aborted) showMessage(err.message);
        return null;
      } finally {
        clearTimeout(slow);
        if (!stop.signal.aborted) showMessage(null);
      }
    },
  });
  monaco.editor.registerEditorOpener({
    openCodeEditor(source, uri, at) {
      if (!["agd", "agd-outside"].includes(uri.scheme)) return false;
      jump({ path: pathOf(uri), line: at?.startLineNumber ?? at?.lineNumber ?? 1, column: at?.startColumn ?? at?.column ?? 1 });
      return true;
    },
  });
  return jump;
}
