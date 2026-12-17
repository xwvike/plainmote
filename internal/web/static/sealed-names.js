// Encrypted resources by name, once unlocked: in the resource list and the
// access history, and in searches - the service cannot match what it cannot
// read, so the list's own search leaves them out and they are matched here,
// in the browser, and shown in a block of their own.
import { openContentKey, decryptMeta } from "./seal.js";
import { fromBase64URL } from "./e2ee.js";
import { accountKey, unlock, WrongPassword, NoStorage } from "./unlock.js";

let namesVisible = false;

function showSealedNames(signal) {
  const search = document.querySelector("[data-sealed-search]");
  const query = (search?.dataset.query || "").trim().toLowerCase();
  const msg = (name) => search?.dataset[name] || "";

  const trashMode = document.querySelector("[data-sealed-trash]") !== null;

  async function readIndex() {
    const endpoint = trashMode ? "/resources/sealed?trash=1" : (search?.dataset.sealedIndex || "/resources/sealed");
    const response = await fetch(endpoint, { headers: { Accept: "application/json" }, credentials: "same-origin", signal });
    if (!response.ok) return [];
    return (await response.json()).resources || [];
  }

  async function openNames(key, entries) {
    const names = new Map();
    await Promise.all(entries.map(async (entry) => {
      try {
        const contentKey = await openContentKey(fromBase64URL(entry.sealed_key), key, entry.id);
        names.set(entry.id, await decryptMeta(contentKey, entry.id, fromBase64URL(entry.sealed_meta)));
      } catch {
        // One that will not open stays as it was shown.
      }
    }));
    return names;
  }

  function extBadge(filename, type) {
    const clean = String(filename || "").trim();
    const dot = clean.lastIndexOf(".");
    if (dot > 0 && dot < clean.length - 1) {
      const ext = clean.slice(dot + 1).toLowerCase();
      if (/^[a-z0-9]{1,4}$/.test(ext)) return ext.toUpperCase();
    }
    const mime = String(type || "").toLowerCase().split(";")[0].trim();
    if (mime.startsWith("image/")) return "IMG";
    if (mime.startsWith("video/")) return "VID";
    if (mime.startsWith("audio/")) return "AUD";
    if (mime === "application/pdf") return "PDF";
    if (mime.startsWith("text/")) return "TXT";
    return "";
  }

  function fill(names) {
    for (const element of document.querySelectorAll("[data-sealed-name]")) {
      const meta = names.get(element.dataset.sealedName);
      if (meta && (meta.filename || meta.name)) {
        element.textContent = meta.filename || meta.name;
        element.title = element.textContent;
        element.closest("[title]")?.setAttribute("title", element.textContent);
        const item = element.closest("[data-fb-item]");
        if (item && meta.filename) item.dataset.infoFilename = meta.filename;
      }
    }
    for (const element of document.querySelectorAll("[data-sealed-file]")) {
      const meta = names.get(element.dataset.sealedFile);
      if (meta?.filename) {
        element.textContent = meta.filename;
        element.title = meta.filename;
      }
    }
    for (const element of document.querySelectorAll("[data-sealed-badge]")) {
      const meta = names.get(element.dataset.sealedBadge);
      if (!meta) continue;
      const badge = extBadge(meta.filename, meta.type);
      if (badge) {
        element.textContent = badge;
        element.hidden = false;
      }
    }
    for (const element of document.querySelectorAll("[data-sealed-kind]")) {
      const meta = names.get(element.dataset.sealedKind);
      if (!meta) continue;
      const badge = extBadge(meta.filename, meta.type);
      if (badge && !element.dataset.kindFilled) {
        element.textContent = `${element.textContent} · ${badge}`;
        element.dataset.kindFilled = "1";
      }
    }
  }

  function showMatches(names) {
    const matches = [...names.entries()].filter(([, meta]) =>
      meta.name.toLowerCase().includes(query) || meta.filename.toLowerCase().includes(query));
    if (matches.length === 0) return;
    const body = search.querySelector("[data-sealed-matches-body]");
    body.replaceChildren();
    for (const [id, meta] of matches) {
      const row = document.createElement("tr");
      const nameCell = document.createElement("td");
      nameCell.className = "trunc";
      const link = document.createElement("a");
      link.href = `/resources/${id}`;
      link.textContent = meta.name || meta.filename || id;
      nameCell.append(link);
      const fileCell = document.createElement("td");
      const line = document.createElement("span");
      line.className = "fl";
      const file = document.createElement("span");
      file.className = "mono trunc";
      file.textContent = meta.filename || "—";
      const tag = document.createElement("span");
      tag.className = "tag enc";
      tag.textContent = msg("msgTag");
      line.append(file, tag);
      fileCell.append(line);
      row.append(nameCell, fileCell);
      body.append(row);
    }
    search.querySelector("[data-sealed-matches-count]").textContent = msg("msgMatches").replace("%d", matches.length);
    search.querySelector("[data-sealed-matches]").hidden = false;
    search.hidden = false;
  }

  let shown = false;

  async function show(key, entries) {
    shown = true;
    namesVisible = true;
    const names = await openNames(key, entries);
    if (signal.aborted) return;
    fill(names);
    if (search && query) showMatches(names);
  }

  async function start() {
    if (!document.querySelector("[data-sealed-name], [data-sealed-file]") && !query) return;
    const entries = await readIndex();
    if (signal.aborted || entries.length === 0) return;
    const key = await accountKey();
    if (signal.aborted) return;
    if (key) return show(key, entries);
    const form = search?.querySelector("[data-sealed-unlock]");
    document.addEventListener("plainmote:unlocked", (event) => {
      if (form) form.hidden = true;
      if (!shown) show(event.detail.key, entries);
    }, { signal });
    // Locked while searching: say what was left out, and offer to unlock.
    if (!search || !query) return;
    search.querySelector("[data-sealed-search-note]").textContent = msg("msgLocked").replace("%d", entries.length);
    form.hidden = false;
    search.hidden = false;
    form.addEventListener("submit", async (event) => {
      event.preventDefault();
      const problem = form.querySelector("[data-sealed-error]");
      problem.textContent = "";
      try {
        // What fills the names is the listener above, as from the top bar.
        await unlock(form.elements.password.value);
      } catch (error) {
        problem.textContent = error instanceof WrongPassword ? msg("msgWrong") : error instanceof NoStorage ? msg("msgNoStorage") : msg("msgFailed");
      }
    }, { signal });
  }

  start().catch((error) => {
    if (!signal.aborted) console.error("Could not load encrypted names", error);
  });
}

if (globalThis.crypto?.subtle) {
  let view;
  function refresh() {
    view?.abort();
    view = new AbortController();
    showSealedNames(view.signal);
  }
  document.addEventListener("plainmote:locked", () => {
    if (namesVisible) {
      view.abort();
      location.reload();
    }
  });
  document.addEventListener("plainmote:resource-results", () => {
    namesVisible = false;
    refresh();
  });
  document.addEventListener("plainmote:batch-appended", (event) => {
    if (event.detail?.sealed) refresh();
  });
  refresh();
}
