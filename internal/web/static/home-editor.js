// Defers loading the full CodeMirror bundle (~763 KB) on the home page until
// the visitor interacts with the paste box or the browser is idle, keeping
// initial paint and navigation to other pages instant.
const textarea = document.querySelector("textarea[data-editor]");
if (textarea) {
  const form = textarea.form;
  const upload = form?.querySelector("input[data-upload]") || null;
  const uploadPick = form?.querySelector(".paste-pick") || null;
  const filename = form?.querySelector('input[name="filename"]') || null;
  let loaded = false;

  const boot = (replayUpload = false) => {
    if (loaded) return;
    loaded = true;
    cleanup();
    import("./editor.js")
      .then(() => {
        if (replayUpload && upload && upload.files.length > 0) {
          upload.dispatchEvent(new Event("change"));
        }
      })
      .catch((error) => {
        console.error("home-editor: failed to load editor.js", error);
      });
  };

  const onInteract = () => boot(false);
  const onUploadChange = () => boot(true);
  const onKeyDown = (event) => {
    if (event.key === "Tab" || event.key === "Escape") return;
    boot(false);
  };

  const cleanup = () => {
    textarea.removeEventListener("input", onInteract);
    textarea.removeEventListener("paste", onInteract);
    textarea.removeEventListener("keydown", onKeyDown);
    filename?.removeEventListener("input", onInteract);
    uploadPick?.removeEventListener("pointerdown", onInteract);
    upload?.removeEventListener("focus", onInteract);
    upload?.removeEventListener("change", onUploadChange);
    form?.removeEventListener("dragenter", onInteract);
    form?.removeEventListener("drop", onInteract);
  };

  if (textarea.value.length > 0 || (upload && upload.files.length > 0)) {
    boot(Boolean(upload && upload.files.length > 0));
  } else {
    textarea.addEventListener("input", onInteract, { once: true });
    textarea.addEventListener("paste", onInteract, { once: true });
    textarea.addEventListener("keydown", onKeyDown);
    filename?.addEventListener("input", onInteract, { once: true });
    uploadPick?.addEventListener("pointerdown", onInteract, { once: true, passive: true });
    upload?.addEventListener("focus", onInteract, { once: true });
    upload?.addEventListener("change", onUploadChange, { once: true });
    form?.addEventListener("dragenter", onInteract, { once: true });
    form?.addEventListener("drop", onInteract, { once: true });

    const warmUp = () => {
      if (loaded) return;
      if (typeof window.requestIdleCallback === "function") {
        window.requestIdleCallback(() => boot(false), { timeout: 1800 });
      } else {
        window.setTimeout(() => boot(false), 900);
      }
    };
    if (document.readyState === "complete") warmUp();
    else window.addEventListener("load", warmUp, { once: true });
  }
}
