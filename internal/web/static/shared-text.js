"use strict";

const panel = document.querySelector(".shared-text");
const content = panel.querySelector("#document");
const draft = panel.querySelector("#draft");
const input = draft || content;
const save = panel.querySelector("button");
const statusLine = panel.querySelector("output");
let version = Number(panel.dataset.version);
let pending;
let stale = false;

function updateButton() {
  save.disabled = !input.value || (!draft && input.value === input.defaultValue);
}
input.addEventListener("input", updateButton);
updateButton();

save.addEventListener("click", async () => {
  save.disabled = true;
  input.readOnly = true;
  statusLine.textContent = "…";
  try {
    const headers = { "Content-Type": "text/plain;charset=UTF-8" };
    const body = panel.dataset.eol === "crlf" ? input.value.replaceAll("\n", "\r\n") : input.value;
    if (draft) {
      // Retry a lost response with the same receipt key.
      if (pending?.body !== body) pending = { body, key: crypto.randomUUID() };
      headers["Idempotency-Key"] = pending.key;
    } else {
      headers["X-PlainMote-Version"] = String(version);
    }
    const response = await fetch(location.pathname, {
      method: draft ? "POST" : "PUT", headers, body, credentials: "omit", redirect: "error"
    });
    if (!response.ok) {
      statusLine.textContent = response.status === 409 ? panel.dataset.conflict : panel.dataset.failed;
      return;
    }
    const result = await response.json();
    if (draft) {
      stale ||= result.version !== version + 1 || result.replayed;
      if (!stale) {
        content.value += draft.value;
        content.scrollTop = content.scrollHeight;
      }
      draft.value = "";
      pending = undefined;
    } else {
      input.defaultValue = input.value;
    }
    version = result.version;
    statusLine.textContent = stale ? panel.dataset.refresh : panel.dataset.saved;
  } catch {
    statusLine.textContent = panel.dataset.failed;
  } finally {
    input.readOnly = false;
    updateButton();
  }
});
