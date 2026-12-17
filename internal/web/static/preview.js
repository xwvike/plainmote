// A preview lives only as long as its textarea, including after local decryption.
// The editor attaches to this same surface when the reader asks for source.
import { isMarkdownFile } from "./text.js";

const surfaces = new WeakMap();

export function openText(textarea) {
  const { filename, contentType } = textarea.dataset;
  if (!isMarkdownFile(filename, contentType)) return import("./editor.js");
  setupMarkdownPreview({ textarea, filenameInput: textarea.form?.elements.namedItem("filename"), defaultMode: "preview" });
}

export function setupMarkdownPreview({ textarea, host, view, filenameInput, defaultMode }) {
  const existing = surfaces.get(textarea);
  if (existing) {
    existing.attach(host, view);
    return existing;
  }
  const bar = textarea.closest(".panel-ed")?.querySelector("[data-md-mode]") || document.querySelector("[data-md-mode]");
  if (!bar) return { isPreview: () => false, refresh() {}, setSuppressed() {} };

  const preview = document.createElement("div");
  preview.className = "md-preview";
  preview.dataset.mdPreview = "";
  preview.hidden = true;
  (host || textarea).after(preview);
  const buttons = bar.querySelectorAll("[data-md-view]");
  const form = textarea.form;
  const upload = form?.querySelector("[data-upload]");
  const waiting = view ? null : new AbortController();
  let mode = defaultMode;
  let suppressed = false;
  let renderedDoc, renderedText;
  let loading = false;
  let locked = false;
  let revision = 0;
  if (textarea.hasAttribute("data-sealed-text")) {
    // Drop decrypted preview nodes immediately, even before the lock reload.
    document.addEventListener("plainmote:locked", () => {
      locked = true;
      waiting?.abort();
      revision++;
      renderedText = renderedDoc = undefined;
      preview.replaceChildren();
    }, { once: true });
  }

  function active() {
    return !suppressed && isMarkdownFile(filenameInput?.value ?? textarea.dataset.filename, textarea.dataset.contentType);
  }

  async function render() {
    const current = ++revision;
    const doc = view?.state.doc;
    if (doc && doc === renderedDoc) return;
    const source = doc ? doc.toString() : textarea.value;
    if (source === renderedText) {
      renderedDoc = doc;
      return;
    }
    try {
      const { renderMarkdown } = await import("./markdown.js");
      if (current !== revision || preview.hidden || !preview.isConnected) return;
      const messages = document.body.dataset;
      renderMarkdown(source, preview, {
        emptyText: messages.msgMdEmpty,
        loadImageLabel: messages.msgMdLoadImage,
        copyLabel: messages.msgCopy,
        copiedLabel: messages.msgCopied,
      });
      renderedDoc = doc;
      renderedText = source;
    } catch {
      if (current !== revision || preview.hidden) return;
      renderedDoc = renderedText = undefined;
      mode = "edit";
      refresh();
    }
  }

  async function loadEditor() {
    if (loading) return;
    loading = true;
    bar.setAttribute("aria-busy", "true");
    try {
      await import("./editor.js");
      if (locked) return;
      if (!view) throw new Error("Editor unavailable");
      if (upload?.files.length) upload.dispatchEvent(new Event("change"));
      if (mode === "edit" && !textarea.disabled) view.focus();
    } catch {
      if (locked) return;
      // Keep the original form usable if a module failed to load.
      waiting?.abort();
      bar.hidden = preview.hidden = true;
      textarea.classList.remove("cm-source");
    } finally {
      bar.removeAttribute("aria-busy");
    }
  }

  function refresh() {
    if (locked) return;
    const enabled = active();
    const show = enabled && mode === "preview";
    bar.hidden = !enabled;
    for (const button of buttons) {
      const on = enabled && button.dataset.mdView === mode;
      button.classList.toggle("on", on);
      button.setAttribute("aria-pressed", String(on));
    }
    if (!show && !view) return loadEditor();
    preview.hidden = !show;
    if (!suppressed && host) host.hidden = show;
    if (show) render();
    else if (enabled) view.requestMeasure();
  }

  const surface = {
    attach(nextHost, nextView) {
      waiting?.abort();
      host = nextHost;
      view = nextView;
      refresh();
    },
    isPreview: () => active() && mode === "preview",
    refresh,
    setSuppressed(flag) {
      suppressed = flag;
      refresh();
    },
  };
  surfaces.set(textarea, surface);
  for (const button of buttons) {
    button.addEventListener("click", () => {
      mode = button.dataset.mdView;
      refresh();
      if (mode === "edit") view?.focus();
    });
  }
  if (!view) {
    textarea.classList.add("cm-source");
    const { signal } = waiting;
    // Without the editor's formdata handler a rename would re-encode the
    // untouched textarea (including browser-normalized line endings).
    if (textarea.dataset.rawUrl) {
      form.addEventListener("formdata", (event) => {
        if (textarea.value === textarea.defaultValue) event.formData.delete(textarea.name);
      }, { signal });
    }
    let filenameAtSubmit;
    form?.addEventListener("plainmote:submitting", () => {
      filenameAtSubmit = filenameInput?.value;
    }, { signal });
    filenameInput?.addEventListener("input", () => {
      form.querySelector("[data-unsaved]")?.classList.add("show");
      form.querySelector("[data-revert]")?.classList.add("show");
    }, { signal });
    filenameInput?.addEventListener("change", refresh, { signal });
    form?.addEventListener("plainmote:submitted", ({ detail }) => {
      if (!detail.saved || filenameAtSubmit !== filenameInput?.value) return;
      form.querySelector("[data-unsaved]")?.classList.remove("show");
      form.querySelector("[data-revert]")?.classList.remove("show");
    }, { signal });
    upload?.addEventListener("change", loadEditor, { signal });
  }
  refresh();
  return surface;
}

if (globalThis.document?.querySelector?.("script[data-md-first]")) {
  for (const textarea of document.querySelectorAll("textarea[data-editor], textarea[data-preview]")) openText(textarea);
}
