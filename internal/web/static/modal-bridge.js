// Runs inside same-origin Finder modal sheets (?modal=edit|share|versions).
// Bridges close buttons, Escape key, and save/mutation signals back to the
// parent dashboard without coupling either side's internals.

function notifyParent(type, detail = {}) {
  if (window.parent && window.parent !== window) {
    window.parent.postMessage({ type, ...detail }, location.origin);
  }
}

document.addEventListener("click", (event) => {
  const closeBtn = event.target.closest("[data-modal-close]");
  if (!closeBtn) return;
  event.preventDefault();
  notifyParent("plainmote:modal-close");
});

document.addEventListener("keydown", (event) => {
  if (event.key !== "Escape") return;
  // Exit inline title editing before closing the whole modal.
  if (document.activeElement instanceof HTMLInputElement && document.activeElement.hasAttribute("data-modal-filename")) {
    event.preventDefault();
    document.activeElement.blur();
    return;
  }
  // Let nested dialogs (e.g. share terms or seal confirm) handle Escape first.
  if (document.querySelector("dialog[open]")) return;
  event.preventDefault();
  notifyParent("plainmote:modal-close");
});

function currentResourceID() {
  const match = /^\/resources\/([0-9a-f-]{36})(?:\/|$)/i.exec(location.pathname);
  return match ? match[1] : "";
}

function hasPageError() {
  for (const el of document.querySelectorAll('[data-part="notices"] .err, [data-part="notices"] .warnbox')) {
    if (!el.hidden && el.textContent.trim() !== "") return true;
  }
  return false;
}

// Signal parent when a create, save, seal/unseal, keep, or restore just landed.
const params = new URLSearchParams(location.search);
const isEditModal = document.body.dataset.modalMode === "edit";
if (isEditModal && (params.has("created") || params.has("saved")) && !hasPageError()) {
  notifyParent("plainmote:modal-saved", { resourceId: currentResourceID() });
} else if (params.has("created") || params.has("saved") || params.has("sealed") ||
    params.has("unsealed") || params.has("kept") || params.has("restored")) {
  notifyParent("plainmote:modal-dirty", { resourceId: currentResourceID() });
}

// In-place parts.js save inside the edit modal auto-closes on success (keeping
// the modal open if a conflict or error prevented the save).
const editForm = isEditModal ? document.getElementById("modal-rform") : null;
if (editForm) {
  let revision = 0;
  const markDirty = () => { editForm.dataset.draftRevision = String(++revision); };
  const trackControl = (event) => {
    if (event.target.form === editForm) markDirty();
  };
  document.addEventListener("input", trackControl);
  document.addEventListener("change", trackControl);
  editForm.addEventListener("plainmote:draft-change", markDirty);
  if (hasPageError()) markDirty();
  editForm.addEventListener("plainmote:submitted", (event) => {
    if (!event.detail?.saved || editForm.dataset.draftRevision !== event.detail.draftRevision) return;
    delete editForm.dataset.draftRevision;
    notifyParent("plainmote:modal-saved", { resourceId: currentResourceID() });
  });
}

// In-place parts.js updates (saving text, creating/revoking shares) also mark
// the parent folder view dirty so icons & share dots refresh on close.
document.addEventListener("plainmote:parts", (event) => {
  const part = event.detail?.root?.dataset?.part;
  if (part === "shares" || part === "base" || part === "notices") {
    notifyParent("plainmote:modal-dirty", { resourceId: currentResourceID() });
  }
});

// Merged modal title input: double-click selects the entire filename (including
// extension); when pre-filled from "+ New" (e.g. "未命名.md"), select only the
// stem before the extension just like Finder / Windows Explorer so typing
// renames it immediately while preserving the suffix, and Enter jumps straight
// into the editor body.
const modalFilename = document.querySelector("[data-modal-filename]");
if (modalFilename instanceof HTMLInputElement) {
  if (modalFilename.dataset.selectStem === "1" && modalFilename.value) {
    const dot = modalFilename.value.lastIndexOf(".");
    const end = dot > 0 ? dot : modalFilename.value.length;
    requestAnimationFrame(() => {
      modalFilename.focus();
      modalFilename.setSelectionRange(0, end);
    });
  }
  modalFilename.addEventListener("dblclick", () => {
    modalFilename.select();
  });
  modalFilename.addEventListener("keydown", (event) => {
    if (event.key === "Enter") {
      event.preventDefault();
      if (modalFilename.dataset.selectStem === "1") {
        const cm = document.querySelector(".cm-content");
        if (cm instanceof HTMLElement) {
          cm.focus();
          return;
        }
      }
      modalFilename.blur();
    }
  });
}
