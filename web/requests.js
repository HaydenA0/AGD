"use strict";

// What the clients of a server send in the TCP mode, and its answers. Below
// that is a command line to run a client.
function createRequests(jump, { isVisible, suggestions, load, save }) {
  const $ = (id) => document.getElementById(id);
  const section = $("requests");
  const hold = $("hold");
  const list = $("request-list");
  const nothing = $("no-requests");
  const sides = $("request-sides");
  const text = $("request");
  const format = $("request-format");
  const size = $("request-size");
  const sendButton = $("send");
  const dropButton = $("drop");
  const stateText = $("answer-state");
  const broke = $("answer-broke");
  const answer = $("answer");
  const endButton = $("end-request");
  const closeButton = $("close-request");
  const commandInput = $("command");
  const commandRun = $("command-run");
  const commandStop = $("command-stop");
  const commandEnd = $("command-end");
  const commandOutput = $("command-output");

  let state = { status: "idle", listening: null };
  let requests = []; // the latest first, without their bytes
  let chosen = null; // the id of the one on screen, or null for the latest
  let shown = null; // that one, with its bytes
  let original = null; // the text in the box before the user changed it
  let command = null; // the last one
  let error = "";
  let program = null; // that the command is for

  // The bytes to send, or an error.
  function bytesOf(value, kind) {
    if (kind === "hex") {
      const digits = value.replace(/\s|0x|,/gi, "");
      if (/[^0-9a-f]/i.test(digits)) throw new Error("Only 0–9 and a–f are allowed in hex");
      if (digits.length % 2) throw new Error("A byte needs two hex digits");
      return Uint8Array.from(digits.match(/../g) ?? [], (pair) => parseInt(pair, 16));
    }
    if (kind === "http") {
      // The body stays as it is, and has its length in the headers.
      const end = value.indexOf("\n\n");
      const head = end < 0 ? value.trimEnd() : value.slice(0, end);
      const body = new TextEncoder().encode(end < 0 ? "" : value.slice(end + 2));
      const lines = head.replace(/^(content-length:\s*)\d+/im, `$1${body.length}`).replaceAll("\n", "\r\n");
      return new Uint8Array([...new TextEncoder().encode(`${lines}\r\n\r\n`), ...body]);
    }
    return new TextEncoder().encode(value);
  }
  const fromBase64 = (data) => Uint8Array.from(atob(data ?? ""), (c) => c.charCodeAt(0));
  function toBase64(bytes) {
    let binary = "";
    for (let i = 0; i < bytes.length; i += 0x8000) binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
    return btoa(binary);
  }

  // Text if the bytes are that, or else like hexdump.
  function readable(bytes) {
    try {
      const value = new TextDecoder("utf-8", { fatal: true }).decode(bytes);
      if (!/[\x00-\x08\x0b\x0c\x0e-\x1f]/.test(value)) return value;
    } catch { /* not text */ }
    const lines = [];
    for (let i = 0; i < Math.min(bytes.length, 16384); i += 16) {
      const part = [...bytes.subarray(i, i + 16)];
      lines.push(`${i.toString(16).padStart(6, "0")}  ${part.map((b) => b.toString(16).padStart(2, "0")).join(" ").padEnd(47)}  ${part.map((b) => b >= 32 && b < 127 ? String.fromCharCode(b) : ".").join("")}`);
    }
    return lines.join("\n") + (bytes.length > 16384 ? "\n…" : "");
  }


  // Only one request for each path at a time, and the latest state at the end.
  function loader(load) {
    let busy = false;
    let again = false;
    return async () => {
      again = true;
      if (busy) return;
      busy = true;
      while (again) {
        again = false;
        await load().catch(() => {});
      }
      busy = false;
      show();
    };
  }
  const loadRequests = loader(async () => {
    requests = await request("/api/requests");
    const id = (requests.find((r) => r.id === chosen) ?? requests[0])?.id;
    const next = id === undefined ? null : await request(`/api/requests/${id}`);
    if (next) next.bytes = new Uint8Array([...fromBase64(next.sent), ...fromBase64(next.held)]);
    // What the user has changed stays, while the rest of the same one arrives.
    const isSame = next && next.id === shown?.id;
    if (!isSame || !isChanged() && String(next.bytes) !== String(shown.bytes)) fill(next);
    else next.seen = shown.seen;
    shown = next;
  });
  const loadCommand = loader(async () => { command = await request("/api/command"); });

  const isChanged = () => original !== null && text.value !== original;

  // Shows the bytes of a request in the format that can express them.
  function fill(r) {
    original = null;
    if (!r) return;
    r.seen = fromBase64(r.held).length;
    let value = null;
    try {
      value = new TextDecoder("utf-8", { fatal: true }).decode(r.bytes);
      if (/[\x00-\x08\x0b\x0c\x0e-\x1f]/.test(value)) value = null;
    } catch { /* not text */ }
    const isSame = (shownText, kind) => String(bytesOf(shownText, kind)) === String(r.bytes);
    const end = value?.indexOf("\r\n\r\n") ?? -1;
    const http = end < 0 ? null : `${value.slice(0, end).replaceAll("\r\n", "\n")}\n\n${value.slice(end + 4)}`;
    if (value !== null && !value.includes("\r")) [format.value, text.value] = ["text", value];
    else if (http !== null && !http.includes("\r") && isSame(http, "http")) [format.value, text.value] = ["http", http];
    else [format.value, text.value] = ["hex", asHex(r.bytes)];
    original = text.value;
  }
  const asHex = (bytes) => [...bytes].map((b) => b.toString(16).padStart(2, "0")).join(" ");

  // The first line, with a dot for each byte that is not text.
  const preview = (bytes) => new TextDecoder("latin1").decode(bytes).split(/\r?\n/)[0].replace(/[^\x20-\x7e]/g, "·").trim() || (bytes.length ? many(bytes.length, "byte") : "");

  function edited() {
    try {
      return bytesOf(text.value, format.value);
    } catch (err) {
      size.textContent = size.title = err.message;
      return null;
    }
  }

  const isHeld = (r) => r.state === "open" && fromBase64(r.held).length > 0;
  function describe(r) {
    const length = fromBase64(r.answer).length;
    const answered = length ? `${many(length, "byte")}${r.cutOff ? " and more" : ""} after ${formatMs(r.answerMs, true)}` : "";
    if (isHeld(r)) return "Held, not sent to the server yet";
    switch (r.state) {
      case "open": return answered ? `${answered}, still open` : state.status === "stopped" ? "No answer yet, as the program is stopped" : "No answer yet";
      case "answered": return answered;
      case "closed": return answered || "The server closed the connection without an answer";
      case "reset": return `${answered ? `${answered}, then the` : "The"} server broke off the connection`;
      case "gone": return `${answered ? `${answered}, then the` : "The"} client broke off the connection`;
      case "left": return `${answered || "No answer"}, closed by you`;
      case "dropped": return "Dropped. The server didn't get it";
      case "ended": return `${answered || "No answer"}, the program ended`;
      default: return r.error;
    }
  }

  function show() {
    const open = state.listening ?? [];
    section.hidden = !isVisible() || !open.length && !requests.length;
    if (section.hidden) return;
    hold.checked = Boolean(state.hold);
    nothing.hidden = requests.length > 0;
    list.hidden = !nothing.hidden;
    nothing.textContent = nothing.title = `No request yet. Run a client below, or let any program connect to ${open.map((at) => at.address).join(" or ")}`;
    list.replaceChildren(...requests.map((one) => {
      const button = document.createElement("button");
      button.type = "button";
      const from = document.createElement("span");
      from.className = "from";
      from.textContent = `${one.from || "#" + one.id} `;
      button.append(from, preview(fromBase64(one.sent)) || "(nothing sent)");
      button.title = `#${one.id}${one.from ? ` from ${one.from}` : ""}, ${new Date(one.began).toLocaleTimeString()}${one.held ? ", held" : ""}${one.broke ? `\n${one.broke.message}` : ""}`;
      button.classList.toggle("held", one.held && one.state === "open");
      button.classList.toggle("broke", Boolean(one.broke) || one.state === "reset");
      button.setAttribute("aria-pressed", one.id === shown?.id);
      button.onclick = () => {
        chosen = one.id === requests[0].id ? null : one.id;
        loadRequests();
      };
      return button;
    }));

    sides.hidden = !shown;
    if (shown) showRequest(shown, open);

    const runs = command?.running ?? false;
    commandRun.textContent = runs ? "Enter" : "Run";
    commandRun.title = runs ? "Gives this line to the command" : "Runs this in the project's folder";
    commandInput.placeholder = runs ? "Type a line for the command" : "A client, such as curl or nc";
    commandStop.hidden = commandEnd.hidden = !runs;
    // Without the codes for colors and the cursor.
    const output = (command?.output ?? "").replace(/\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07]*\x07|.)/g, "").replace(/\r+\n/g, "\n").replace(/^.*\r(?!$)/gm, "");
    const note = error || (command && !runs && command.code ? `${command.text}: ${command.code < 0 ? "stopped" : `ended with code ${command.code}`}` : "");
    const all = output + (note && output && !output.endsWith("\n") ? "\n" : "") + note;
    commandOutput.hidden = !all;
    if (commandOutput.textContent !== all) {
      commandOutput.textContent = all;
      commandOutput.scrollTop = commandOutput.scrollHeight;
    }
  }

  function showRequest(r, open) {
    const held = isHeld(r);
    const bytes = edited();
    if (bytes) {
      size.textContent = `${many(bytes.length, "byte")}${held && r.partial ? ", more is coming" : ""}`;
      size.title = r.unsent ? "The server didn't get all of this" : "";
    }
    sendButton.textContent = isChanged() ? "Send edited" : held ? "Let it go" : "Send again";
    sendButton.title = held ? "The server gets the request now" : open.length ? "Sends this from agd, without the client" : "Start the server first";
    // Of a request that went partly, only the rest can be changed.
    sendButton.disabled = !bytes || !held && !open.length;
    text.readOnly = held && fromBase64(r.sent).length > 0;
    dropButton.hidden = !held;
    stateText.textContent = stateText.title = describe(r);
    const isOpen = r.state === "open" && !held;
    endButton.hidden = !isOpen || r.from !== "agd" || r.ended;
    closeButton.hidden = !isOpen;
    broke.hidden = !r.broke;
    if (r.broke) {
      const { message, path, line, sure } = r.broke;
      broke.textContent = broke.title = `${message}${path ? ` · ${path}:${line}` : ""}${sure ? "" : " · maybe because of another request that was open"}`;
      broke.disabled = !path;
      broke.onclick = () => jump({ path, line });
    }
    const value = readable(fromBase64(r.answer));
    if (answer.textContent !== value) answer.textContent = value;
  }

  async function post(path, body) {
    error = "";
    try {
      const response = await fetch(path, { method: "POST", body: JSON.stringify(body) });
      if (!response.ok) throw new Error((await response.text()).trim());
      return true;
    } catch (err) {
      error = err.message;
      return false;
    } finally {
      show();
    }
  }
  hold.onchange = () => post("/api/requests/hold", { on: hold.checked });
  sendButton.onclick = async () => {
    const bytes = edited();
    if (!bytes || !shown) return;
    const r = shown;
    if (isHeld(r)) {
      // The answer of this one is what matters next, also if others wait.
      if (r.id !== requests[0].id) chosen = r.id;
      const body = { id: r.id };
      if (isChanged()) Object.assign(body, { data: toBase64(bytes), had: r.seen });
      original = text.value;
      await post("/api/requests/release", body);
      return;
    }
    chosen = null;
    const address = (state.listening.find((at) => at.address === r.address) ?? state.listening[0]).address;
    original = text.value;
    post("/api/requests/send", { address, data: toBase64(bytes), on: r.ended });
  };
  dropButton.onclick = closeButton.onclick = () => post("/api/requests/close", { id: shown.id });
  endButton.onclick = () => post("/api/requests/end", { id: shown.id });
  text.oninput = () => {
    chosen = shown?.id ?? null; // a new request must not replace it
    show();
  };
  format.onchange = () => {
    // The same bytes in the other format.
    let bytes = null;
    const before = shown && !isChanged() ? shown.bytes : null;
    try { bytes = before ?? bytesOf(text.value, text.dataset.format ?? format.value); } catch { /* keeps the text */ }
    if (bytes) {
      if (format.value === "hex") text.value = asHex(bytes);
      else text.value = new TextDecoder().decode(bytes).replaceAll("\r\n", "\n");
      if (before) original = text.value;
    }
    text.dataset.format = format.value;
    show();
  };
  format.onfocus = () => { text.dataset.format = format.value; };

  $("command-form").onsubmit = async (event) => {
    event.preventDefault();
    const line = commandInput.value;
    if (command?.running) {
      if (await post("/api/command/type", { text: line })) commandInput.value = "";
      return;
    }
    if (!line.trim()) return;
    chosen = null;
    save([line, ...load().filter((old) => old !== line)].slice(0, 20));
    fillCommands();
    commandInput.value = ""; // now it is for what the command reads
    if (!await post("/api/command/run", { text: line })) commandInput.value = line;
  };
  commandStop.onclick = () => post("/api/command/stop", {});
  commandEnd.onclick = () => post("/api/command/type", { end: true });

  function fillCommands() {
    const address = state.listening?.[0]?.address.replace("0.0.0.0", "127.0.0.1").replace("[::]", "localhost");
    if (!address) return;
    const own = load();
    const all = [...new Set([...own, ...suggestions(address)])];
    $("commands").replaceChildren(...all.map((value) => new Option(value, value)));
    if (!commandInput.value && !command?.running) commandInput.value = all[0] ?? "";
  }

  return {
    // Call with every state of the debugger.
    setState(next) {
      const before = state;
      state = next;
      show();
      if (before.requested !== next.requested) loadRequests();
      if (before.commanded !== next.commanded) {
        loadCommand().then(() => {
          // The command waits in the input again after it has ended.
          if (command && !command.running && !commandInput.value) fillCommands();
        });
      }
      if (String(before.listening?.map((at) => at.address)) !== String(next.listening?.map((at) => at.address))) fillCommands();
    },
    // Call when another program or mode was chosen.
    show(key) {
      if (program !== key) {
        program = key;
        commandInput.value = "";
        fillCommands();
      }
      show();
    },
  };
}
