"use strict";

// Requests to the server that runs in the TCP mode, and its answers.
// isListening tells whether the chosen program is a server. load and save keep
// the text for each program.
function createRequests(jump, { isVisible, isServer, load, save }) {
  const section = document.getElementById("requests");
  const text = document.getElementById("request");
  const format = document.getElementById("request-format");
  const size = document.getElementById("request-size");
  const address = document.getElementById("request-address");
  const sendButton = document.getElementById("send");
  const title = document.getElementById("answer-title");
  const stateText = document.getElementById("answer-state");
  const broke = document.getElementById("answer-broke");
  const answer = document.getElementById("answer");
  const endButton = document.getElementById("end-request");
  const closeButton = document.getElementById("close-request");
  const list = document.getElementById("sent-requests");

  let state = { status: "idle", listening: null };
  let requests = []; // the latest first
  let chosen = null; // the id of the one on screen, or null for the latest
  let error = "";
  let latest = 0;
  let program = null; // that the text is for

  // The bytes to send, or an error.
  function bytesOf(value, kind) {
    if (kind === "hex") {
      const digits = value.replace(/\s|0x|,/gi, "");
      if (/[^0-9a-f]/i.test(digits)) throw new Error("Only 0–9 and a–f are allowed in hex");
      if (digits.length % 2) throw new Error("A byte needs two hex digits");
      return Uint8Array.from(digits.match(/../g) ?? [], (pair) => parseInt(pair, 16));
    }
    if (kind === "http") {
      const [head, ...body] = value.replaceAll("\r\n", "\n").split("\n\n");
      value = `${head.trimEnd().replaceAll("\n", "\r\n")}\r\n\r\n${body.join("\n\n")}`;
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

  function showSize() {
    try {
      const bytes = bytesOf(text.value, format.value);
      const noNewline = format.value === "text" && bytes.length && bytes.at(-1) !== 10;
      size.textContent = `${many(bytes.length, "byte")}${noNewline ? ", no newline at the end" : ""}`;
      size.title = noNewline ? "A server that reads lines waits until one ends. Press Enter at the end to add a newline." : "";
      return bytes;
    } catch (err) {
      size.textContent = size.title = err.message;
      return null;
    }
  }

  const describe = (r) => {
    const answered = r.bytes.length ? `${many(r.bytes.length, "byte")}${r.cutOff ? " and more" : ""} after ${formatMs(r.answerMs, true)}` : "";
    switch (r.state) {
      case "open": return answered ? `${answered}, still open` : state.status === "stopped" ? "No answer yet, as the program is stopped" : "No answer yet";
      case "closed": return answered || "The server closed the connection without an answer";
      case "reset": return `${answered ? `${answered}, then the` : "The"} server broke off the connection`;
      case "left": return `${answered || "No answer"}, closed by agd`;
      case "ended": return `${answered || "No answer"}, the program ended`;
      default: return r.error;
    }
  };

  function show() {
    section.hidden = !isVisible() || !isServer() && !requests.length && !state.listening?.length;
    if (section.hidden) return;
    const open = state.listening ?? [];
    const bytes = showSize();
    sendButton.disabled = !open.length || !bytes?.length;
    sendButton.title = open.length ? `Sends this to ${open[0]}. The connection of the last request is closed first.` : "Start the server first";
    if (address.dataset.key !== open.join()) {
      address.dataset.key = open.join();
      address.replaceChildren(...open.map((a) => new Option(a)));
    }
    address.hidden = open.length < 2;

    const r = requests.find((r) => r.id === chosen) ?? requests[0];
    title.textContent = r && requests.length > 1 ? `Answer to #${r.id}` : "Answer";
    stateText.textContent = stateText.title = error || (r ? describe(r) : open.length ? "Send a request to see what comes back" : "Start the server, then send it a request");
    const isOpen = r?.state === "open";
    endButton.hidden = !isOpen || r.ended;
    closeButton.hidden = !isOpen;
    broke.hidden = !r?.broke;
    if (r?.broke) {
      const { message, path, line, sure } = r.broke;
      broke.textContent = broke.title = `${message}${path ? ` · ${path}:${line}` : ""}${sure ? "" : " · maybe because of another request that was open"}`;
      broke.disabled = !path;
      broke.onclick = () => jump({ path, line });
    }
    const shown = r ? readable(r.bytes) : "";
    if (answer.textContent !== shown) answer.textContent = shown;
    list.hidden = requests.length < 2;
    list.replaceChildren(...requests.map((one) => {
      const button = document.createElement("button");
      button.type = "button";
      const first = readable(one.sentBytes).split("\n")[0].trim();
      button.textContent = `#${one.id} ${first}`;
      button.title = `${describe(one)}. Click to see the answer, and to have the request back`;
      button.classList.toggle("broke", Boolean(one.broke) || one.state === "reset");
      button.setAttribute("aria-pressed", one === r);
      button.onclick = () => {
        chosen = one.id;
        useAgain(one);
        show();
      };
      return button;
    }));
  }

  // Puts the bytes of an older request back into the text box.
  function useAgain({ sentBytes }) {
    let value = null;
    try {
      value = new TextDecoder("utf-8", { fatal: true }).decode(sentBytes);
      if (/[\x00-\x08\x0b\x0c\x0e-\x1f]/.test(value)) value = null;
    } catch { /* not text */ }
    // A text box has only \n.
    const same = (kind) => {
      const bytes = bytesOf(value.replaceAll("\r\n", "\n"), kind);
      return bytes.length === sentBytes.length && bytes.every((b, i) => b === sentBytes[i]);
    };
    const kind = value === null ? "hex" : same("text") ? "text" : same("http") ? "http" : "hex";
    format.value = kind;
    text.value = kind === "hex" ? [...sentBytes].map((b) => b.toString(16).padStart(2, "0")).join(" ") : value.replaceAll("\r\n", "\n");
    save({ text: text.value, format: format.value });
  }

  async function post(path, body) {
    error = "";
    try {
      const response = await fetch(path, { method: "POST", body: JSON.stringify(body) });
      if (!response.ok) throw new Error((await response.text()).trim());
    } catch (err) {
      error = err.message;
    }
    show();
  }
  sendButton.onclick = () => {
    const bytes = showSize();
    if (!bytes) return;
    chosen = null;
    post("/api/requests", { address: address.value, data: toBase64(bytes) });
  };
  endButton.onclick = () => post("/api/requests/end", {});
  closeButton.onclick = () => post("/api/requests/close", {});
  text.oninput = show;
  text.onchange = () => save({ text: text.value, format: format.value });
  format.onchange = () => {
    save({ text: text.value, format: format.value });
    show();
  };

  return {
    // Call with every state of the debugger.
    async setState(next) {
      const isNew = state.requested !== next.requested;
      state = next;
      show();
      if (!isNew) return;
      const id = ++latest;
      const now = await request("/api/requests").catch(() => null);
      if (id !== latest || !now) return;
      requests = now.map((r) => ({ ...r, bytes: fromBase64(r.answer), sentBytes: fromBase64(r.sent) }));
      show();
    },
    // Call when another program or mode was chosen.
    show(key, isHttp) {
      if (program !== key) {
        program = key;
        const old = load();
        text.value = old?.text ?? (isHttp ? "GET / HTTP/1.1\nHost: localhost\n" : "hello\n");
        format.value = old?.format ?? (isHttp ? "http" : "text");
      }
      show();
    },
  };
}
