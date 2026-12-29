// Finder-style folder browser interactions:
// - Single-click selects an item (with Finder highlight); double-click opens
//   files and enters folders (touch devices keep single-tap open).
// - Right-click on an item opens the item menu; right-click on empty canvas
//   or clicking "+ New ▾" opens the Finder/Explorer creation menu.
// - Smooth GPU-accelerated pointer-events drag-and-drop with a crisp floating
//   drag pill, live folder/breadcrumb drop targets, and destination feedback.
// - Keyset-cursor streaming when a directory holds more than one batch.
import { fetchHTML } from "./html.js";
import { presignAndUpload, xhrSend, UPLOAD_JSON_HEADER } from "./direct-upload.js";

const menu = document.getElementById("fb-menu");
const newMenu = document.getElementById("fb-new-menu");
const directUploadInput = document.getElementById("fb-direct-upload");
const dlgNew = document.getElementById("dlg-folder-new");
const dlgRename = document.getElementById("dlg-folder-rename");
const dlgMove = document.getElementById("dlg-move");
const dlgDelete = document.getElementById("dlg-folder-delete");
const dlgResDelete = document.getElementById("dlg-resource-delete");
const dlgInfo = document.getElementById("dlg-info");
const dlgTags = document.getElementById("dlg-tags");
const dlgSheet = document.getElementById("dlg-sheet");
const sheetFrame = document.getElementById("fb-sheet-frame");
const errBanner = document.getElementById("fb-error");

const isCoarsePointer = () => window.matchMedia?.("(pointer: coarse)").matches;

let activeMenuItem = null;
let selectedEl = null;
let suppressNextClick = false;
let dragState = null;
let loadMoreObserver = null;
let batchController = null;
let navigationController = null;
let loadingMore = false;
let sheetDirty = false;
let sheetResourceId = "";
let activeTagsItem = null;
let tagsDirty = false;

function resultsRoot() {
  return document.getElementById("resource-results");
}

function currentFolder() {
  return resultsRoot()?.dataset.currentFolder || "";
}

function csrfToken() {
  return resultsRoot()?.dataset.csrf || document.querySelector('meta[name="plainmote-csrf"]')?.content || "";
}

function showError(msg) {
  if (!errBanner) return;
  errBanner.textContent = msg || "";
  errBanner.hidden = !msg;
}

function itemInfo(el) {
  if (!el) return null;
  const sealedLabel = el.querySelector("[data-sealed-name]")?.textContent?.trim();
  return {
    el,
    kind: el.dataset.itemKind,
    id: el.dataset.itemId,
    name: sealedLabel || el.dataset.itemName || "",
    parent: el.dataset.itemParent || "",
    href: el.querySelector("a")?.href || "",
    sealed: el.dataset.itemSealed === "1",
    quick: el.dataset.itemQuick === "1",
    shares: Number(el.dataset.itemShares || "0"),
  };
}

function formatShown(template, shown, total) {
  let out = String(template || "");
  out = out.replace("%d", String(shown));
  out = out.replace("%d", String(total));
  return out;
}

function updateStatusBar() {
  const stat = document.querySelector("[data-fb-stat]");
  if (!stat) return;
  const loaded = document.querySelectorAll("[data-fb-item]").length;
  const total = Number(stat.dataset.totalCount || "0");
  const base = (total > 0 && loaded < total && stat.dataset.msgShown)
    ? formatShown(stat.dataset.msgShown, loaded, total)
    : (stat.dataset.baseLabel || "");
  const selMsg = resultsRoot()?.dataset.msgSelected || "1 selected";
  stat.textContent = selectedEl ? `${base} · ${selMsg}` : base;
}

function setSelected(el) {
  if (selectedEl === el) return;
  selectedEl?.classList.remove("is-selected");
  selectedEl = el || null;
  selectedEl?.classList.add("is-selected");
  updateStatusBar();
}

function syncReturnInputs() {
  const folder = currentFolder();
  for (const input of document.querySelectorAll("[data-fb-parent-input], [data-fb-return-input]")) {
    input.value = folder;
  }
}

function openSheet(url, variant, resourceId = "") {
  if (!dlgSheet || !sheetFrame) {
    location.assign(url);
    return;
  }
  closeMenu();
  sheetDirty = false;
  sheetResourceId = resourceId || "";
  dlgSheet.classList.remove("is-editor", "is-panel", "is-wide");
  dlgSheet.classList.add(variant);
  sheetFrame.src = url;
  if (!dlgSheet.open) dlgSheet.showModal();
}

function openEditor(id) {
  openSheet(`/resources/${encodeURIComponent(id)}?modal=edit`, "is-editor", id);
}

function selectById(id) {
  if (!id) return;
  const target = document.querySelector(`[data-fb-item][data-item-id="${CSS.escape(id)}"]`);
  if (target) {
    setSelected(target);
    target.scrollIntoView({ block: "nearest" });
    return true;
  }
  return false;
}

function tryCloseSheet(afterSave = false) {
  if (!dlgSheet?.open) return;
  const hasUnsaved = sheetFrame?.contentDocument?.querySelector("[data-draft-revision], [data-unsaved].show");
  if (hasUnsaved && (afterSave || !window.confirm(dlgSheet.dataset.msgUnsaved || "Discard unsaved changes?"))) {
    return;
  }
  const shouldRefresh = sheetDirty;
  const reselectId = sheetResourceId;
  sheetDirty = false;
  sheetResourceId = "";
  dlgSheet.close();
  sheetFrame.src = "about:blank";
  if (dlgSheet.dataset.folderUrl) {
    history.replaceState(history.state, "", dlgSheet.dataset.folderUrl);
    delete dlgSheet.dataset.folderUrl;
    delete dlgSheet.dataset.openResource;
  }
  if (shouldRefresh) {
    navigateFolder(location.href, false, reselectId);
  } else if (reselectId) {
    selectById(reselectId);
  }
}

function openItem(info) {
  if (!info?.href) return;
  if (info.kind === "folder") {
    navigateFolder(info.href);
  } else {
    openEditor(info.id);
  }
}

export async function navigateFolder(href, push = true, selectId = "", onError = null) {
  const results = resultsRoot();
  if (!results) {
    location.assign(href);
    return;
  }
  navigationController?.abort();
  const request = new AbortController();
  navigationController = request;
  cancelPendingBatch();
  closeMenu();
  setSelected(null);
  results.setAttribute("aria-busy", "true");
  try {
    const { response, doc } = await fetchHTML(href, { fragment: "1", signal: request.signal });
    if (request.signal.aborted) return;
    // A redirect can remove an obsolete tag filter. Fragments don't include
    // the sidebar or the tag picker, so rebuild both at the corrected URL.
    if (response.redirected) {
      location.replace(response.url);
      return;
    }
    const nextResults = doc.getElementById("resource-results");
    const nextFilters = doc.getElementById("resource-filters");
    if (!nextResults || !nextFilters || nextResults.dataset.csrf !== results.dataset.csrf) {
      location.assign(response.url);
      return;
    }
    const scrollLeft = results.querySelector(".table-scroll")?.scrollLeft;
    results.replaceWith(nextResults);
    const table = nextResults.querySelector(".table-scroll");
    if (table && scrollLeft && results.dataset.currentFolder === nextResults.dataset.currentFolder) {
      table.scrollLeft = scrollLeft;
    }
    document.getElementById("resource-filters")?.replaceWith(nextFilters);
    const tagClear = doc.getElementById("tag-clear");
    const currentClear = document.getElementById("tag-clear");
    if (currentClear && tagClear) {
      if (tagClear.hidden && document.activeElement === currentClear) {
        document.querySelector("[data-tag-search]")?.focus({ preventScroll: true });
      }
      currentClear.hidden = tagClear.hidden;
      currentClear.setAttribute("href", tagClear.getAttribute("href"));
    }
    if (response.url !== location.href) {
      if (push) history.pushState(null, "", response.url);
      else history.replaceState(history.state, "", response.url);
    }
    document.dispatchEvent(new CustomEvent("plainmote:resource-results", { detail: doc }));
    if (selectId) selectById(selectId);
  } catch (error) {
    if (request.signal.aborted) return;
    if (onError) onError(error);
    else location.assign(href);
  } finally {
    if (navigationController === request) {
      navigationController = null;
      results.removeAttribute("aria-busy");
    }
  }
}

let revision = document.querySelector("[data-dashboard-revision]")?.dataset.dashboardRevision;
let uploading = 0;
let refreshTimer;
const refreshInterval = 30000;

function canRefresh() {
  const search = document.querySelector("#resource-filters [data-auto-search]");
  const scroller = document.querySelector("[data-fb-scroll]");
  return !document.hidden && navigator.onLine !== false && !loadingMore && !dragState && !uploading &&
    !document.querySelector("dialog[open], .fb-menu:not([hidden]), .is-moving-out") &&
    !document.activeElement?.matches("input:not([type=checkbox]):not([type=radio]), textarea, select, [contenteditable]") &&
    (!search || search.value === search.defaultValue) &&
    !document.querySelector("[data-sealed-unlock] input")?.value &&
    // Don't replace an expanded list with page one while reading further down.
    !(scroller?.dataset.expanded && scroller.scrollTop > 0);
}

function scheduleRefresh(delay = refreshInterval) {
  clearTimeout(refreshTimer);
  if (document.hidden || !revision) return;
  refreshTimer = setTimeout(async () => {
    if (navigationController || !canRefresh()) {
      scheduleRefresh(5000);
      return;
    }
    await refreshCurrentFolder(true);
    scheduleRefresh();
  }, delay);
}

async function refreshCurrentFolder(automatic = false) {
  const results = resultsRoot();
  if (!results) {
    if (!automatic) location.reload();
    return;
  }
  if (!automatic) {
    showError("");
    navigationController?.abort();
    cancelPendingBatch();
    closeMenu();
    results.setAttribute("aria-busy", "true");
  }
  const request = new AbortController();
  navigationController = request;
  const timeout = automatic ? setTimeout(() => request.abort(), 15000) : null;
  try {
    const { response, doc } = await fetchHTML(location.href, {
      signal: request.signal, revision: automatic ? revision : undefined,
    });
    if (request.signal.aborted || !doc || (automatic && !canRefresh())) return;
    const nextResults = doc.getElementById("resource-results");
    const nextFilters = doc.getElementById("resource-filters");
    const nextRevision = doc.querySelector("[data-dashboard-revision]")?.dataset.dashboardRevision;
    if (!nextResults || !nextFilters || nextResults.dataset.csrf !== results.dataset.csrf ||
        Boolean(document.querySelector("[data-tag-sidebar]")) !== Boolean(doc.querySelector("[data-tag-sidebar]"))) {
      location.replace(response.url);
      return;
    }
    const prevSelectedId = selectedEl?.dataset.itemId || "";
    const prevScrollTop = results.querySelector("[data-fb-scroll]")?.scrollTop || 0;
    const prevScrollLeft = results.querySelector(".table-scroll")?.scrollLeft || 0;
    revision = nextRevision;
    const curMoveSelect = document.getElementById("fb-move-select");
    const nextMoveSelect = doc.getElementById("fb-move-select");
    if (curMoveSelect && nextMoveSelect) {
      curMoveSelect.replaceChildren(...[...nextMoveSelect.options].map((opt) => opt.cloneNode(true)));
    }
    const curSuggest = dlgTags?.querySelector("[data-tags-suggest]");
    const nextSuggest = doc.querySelector("#dlg-tags [data-tags-suggest]");
    if (curSuggest && nextSuggest) {
      curSuggest.replaceChildren(...[...nextSuggest.children].map((el) => el.cloneNode(true)));
    }
    const sameFolder = results.dataset.currentFolder === nextResults.dataset.currentFolder;
    results.replaceWith(nextResults);
    if (sameFolder) {
      const scroller = nextResults.querySelector("[data-fb-scroll]");
      if (scroller && prevScrollTop) scroller.scrollTop = prevScrollTop;
      const table = nextResults.querySelector(".table-scroll");
      if (table && prevScrollLeft) table.scrollLeft = prevScrollLeft;
    }
    document.getElementById("resource-filters")?.replaceWith(nextFilters);
    const tagClear = doc.getElementById("tag-clear");
    const currentClear = document.getElementById("tag-clear");
    if (currentClear && tagClear) {
      currentClear.hidden = tagClear.hidden;
      currentClear.setAttribute("href", tagClear.getAttribute("href"));
    }
    if (response.url !== location.href) {
      history.replaceState(history.state, "", response.url);
    }
    document.dispatchEvent(new CustomEvent("plainmote:resource-results", { detail: doc }));
    if (prevSelectedId) {
      setSelected(nextResults.querySelector(`[data-fb-item][data-item-id="${CSS.escape(prevSelectedId)}"]`));
    }
  } catch {
    if (!automatic && !request.signal.aborted) location.reload();
  } finally {
    clearTimeout(timeout);
    if (navigationController === request) {
      navigationController = null;
      results.removeAttribute("aria-busy");
    }
  }
}

function closeNewMenu() {
  if (!newMenu) return;
  newMenu.hidden = true;
  document.querySelector("[data-fb-new-trigger]")?.setAttribute("aria-expanded", "false");
}

function closeCrumbMenu() {
  for (const openCrumb of document.querySelectorAll(".fb-crumb-more[open]")) {
    openCrumb.open = false;
  }
}

function closeContextMenus() {
  closeNewMenu();
  if (!menu) return;
  menu.hidden = true;
  activeMenuItem = null;
}

function closeMenu() {
  closeCrumbMenu();
  closeContextMenus();
}

function openNewMenuAt(x, y, alignRight = false, showRefresh = false) {
  if (!newMenu) return;
  closeCrumbMenu();
  if (menu) {
    menu.hidden = true;
    activeMenuItem = null;
  }
  const refreshBtn = newMenu.querySelector('[data-fb-new="refresh"]');
  const refreshSep = newMenu.querySelector("[data-fb-refresh-sep]");
  if (refreshBtn) refreshBtn.hidden = !showRefresh;
  if (refreshSep) refreshSep.hidden = !showRefresh;

  const canFolder = resultsRoot()?.dataset.browsingFolder !== "0";
  const folderBtn = newMenu.querySelector('[data-fb-new="folder"]');
  const folderSep = newMenu.querySelector("[data-fb-new-folder-sep]");
  if (folderBtn) folderBtn.hidden = !canFolder;
  if (folderSep) folderSep.hidden = !canFolder;

  newMenu.hidden = false;
  const mw = newMenu.offsetWidth || 200;
  const mh = newMenu.offsetHeight || 280;
  const rawLeft = alignRight ? x - mw : x;
  const left = Math.max(8, Math.min(rawLeft, window.innerWidth - mw - 8));
  const top = y + mh + 8 > window.innerHeight ? Math.max(8, y - mh - 4) : Math.max(8, y);
  newMenu.style.left = `${left}px`;
  newMenu.style.top = `${top}px`;
}

function openNewDoc(type) {
  closeMenu();
  const folder = currentFolder();
  const params = new URLSearchParams({ modal: "edit" });
  if (type) params.set("type", type);
  if (folder) params.set("folder", folder);
  openSheet(`/resources/new?${params.toString()}`, "is-editor");
}

function formatBytes(size) {
  if (size >= 1024 * 1024) return `${(size / (1024 * 1024)).toFixed(2)} MiB`;
  if (size >= 1024) return `${(size / 1024).toFixed(2)} KiB`;
  return `${size} B`;
}

async function uploadDirectFile(file) {
  if (!file) return;
  showError("");
  const maxBytes = Number(directUploadInput?.dataset.maxBytes || "0");
  if (maxBytes > 0 && file.size > maxBytes) {
    const tpl = document.body.dataset.msgUploadOversize || "File too large ({size} / {limit}).";
    showError(tpl.replaceAll("{size}", formatBytes(file.size)).replaceAll("{limit}", formatBytes(maxBytes)));
    return;
  }
  const stat = document.querySelector("[data-fb-stat]");
  const setProgress = (fraction) => {
    if (!stat) return;
    const pct = Math.min(99, Math.max(1, Math.round(fraction * 100)));
    const tpl = document.body.dataset.msgUploading || "Uploading %d%…";
    stat.textContent = tpl.replace("%d", String(pct));
  };
  const setSaving = () => {
    if (stat) stat.textContent = document.body.dataset.msgSaving || "Saving…";
  };

  const csrf = csrfToken();
  const folder = currentFolder();
  const formData = new FormData();
  formData.set("csrf", csrf);
  formData.set("filename", file.name);
  if (folder) formData.set("folder_id", folder);

  try {
    uploading++;
    setProgress(0.01);
    const direct = await presignAndUpload({
      purpose: "resource_create",
      blob: file,
      resourceID: "",
      csrf,
      onProgress: setProgress,
    });
    let result;
    if (direct?.uploaded) {
      setSaving();
      formData.set("upload_token", direct.token);
      formData.set("upload_filename", file.name);
      result = await xhrSend("POST", "/resources/new", formData, {
        withCredentials: true,
        headers: { Accept: "application/json", [UPLOAD_JSON_HEADER]: "1" },
      });
    } else {
      if (direct?.token) formData.set("fallback_upload_token", direct.token);
      formData.set("upload", file, file.name);
      result = await xhrSend("POST", "/resources/new", formData, {
        withCredentials: true,
        headers: { Accept: "application/json", [UPLOAD_JSON_HEADER]: "1" },
        onProgress: setProgress,
      });
    }
    const data = JSON.parse(result.responseText || "{}");
    if (!result.ok) {
      throw new Error(data.message || document.body.dataset.msgRequestFailed || "Upload failed");
    }
    const match = /^\/resources\/([0-9a-f-]{36})/i.exec(data.location || "");
    await navigateFolder(location.href, false, match ? match[1] : "");
  } catch (err) {
    updateStatusBar();
    showError(err instanceof Error && err.message ? err.message : (document.body.dataset.msgRequestFailed || "Upload failed"));
  } finally {
    uploading--;
  }
}

directUploadInput?.addEventListener("change", () => {
  const file = directUploadInput.files?.[0];
  directUploadInput.value = "";
  if (file) uploadDirectFile(file);
});

function openMenuAt(info, x, y) {
  if (!menu || !info) return;
  closeNewMenu();
  activeMenuItem = info;

  const isFolder = info.kind === "folder";
  const setHidden = (act, hide) => {
    const btn = menu.querySelector(`[data-fb-act="${act}"]`);
    if (btn) btn.hidden = hide;
  };
  setHidden("share", isFolder);
  setHidden("logs", isFolder);
  setHidden("tags", isFolder);
  setHidden("versions", isFolder || info.quick);
  setHidden("rename", !isFolder && (info.sealed || info.quick));
  setHidden("delete", false);

  menu.hidden = false;
  const mw = menu.offsetWidth || 164;
  const mh = menu.offsetHeight || 180;
  const left = Math.max(8, Math.min(x, window.innerWidth - mw - 8));
  const top = y + mh + 8 > window.innerHeight ? Math.max(8, y - mh - 4) : Math.max(8, y);
  menu.style.left = `${left}px`;
  menu.style.top = `${top}px`;
}

function openNewFolder() {
  if (!dlgNew) return;
  syncReturnInputs();
  const input = dlgNew.querySelector('input[name="name"]');
  if (input) input.value = "";
  dlgNew.showModal();
  input?.focus();
}

function openRename(item) {
  if (!dlgRename) return;
  syncReturnInputs();
  const form = dlgRename.querySelector("form");
  const isFolder = item.kind === "folder";
  form.action = isFolder ? "/resources/folders" : "/resources/rename";
  form.querySelector('input[name="folder_id"]').value = isFolder ? item.id : "";
  form.querySelector('input[name="resource_id"]').value = isFolder ? "" : item.id;
  dlgRename.querySelector("[data-rename-title]").textContent = isFolder ? dlgRename.dataset.titleFolder : dlgRename.dataset.titleFile;
  dlgRename.querySelector("[data-rename-label]").textContent = isFolder ? dlgRename.dataset.labelFolder : dlgRename.dataset.labelFile;
  const input = form.querySelector('input[name="name"], input[name="filename"]');
  if (input) {
    input.name = isFolder ? "name" : "filename";
    input.value = item.el?.dataset.infoFilename || item.name;
  }
  dlgRename.showModal();
  input?.focus();
  input?.select();
}

function openDeleteResource(item) {
  if (!dlgResDelete) return;
  syncReturnInputs();
  const form = dlgResDelete.querySelector("form");
  form.action = `/resources/${encodeURIComponent(item.id)}`;
  const warn = dlgResDelete.querySelector("[data-delete-file-warn]");
  if (warn) {
    warn.textContent = item.shares > 0 ? dlgResDelete.dataset.warnOne : dlgResDelete.dataset.warnNone;
  }
  dlgResDelete.showModal();
}

let activeTagsList = [];

function renderTagPills(tags) {
  activeTagsList = tags;
  const list = dlgTags?.querySelector("[data-tags-list]");
  const emptyEl = dlgTags?.querySelector("[data-tags-empty]");
  if (list) {
    list.replaceChildren();
    for (const tag of tags) {
      const chip = document.createElement("span");
      chip.className = "lbl";
      const text = document.createElement("span");
      text.textContent = tag;
      const remove = document.createElement("button");
      remove.type = "button";
      remove.textContent = "×";
      remove.dataset.tagRemove = tag;
      remove.setAttribute("aria-label", tag);
      chip.append(text, remove);
      list.append(chip);
    }
  }
  if (emptyEl) emptyEl.hidden = tags.length > 0;
  syncTagSuggestions();
}

function syncTagSuggestions() {
  const wrap = dlgTags?.querySelector("[data-tags-suggest]");
  if (!wrap) return;
  const active = new Set(activeTagsList);
  const query = (dlgTags.querySelector('input[name="add"]')?.value || "").trim().toLowerCase();
  // Ensure any newly created tag also appears in the quick-pick pool.
  for (const tag of activeTagsList) {
    if (!wrap.querySelector(`[data-tag-pick="${CSS.escape(tag)}"]`)) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "fb-tag-pick";
      btn.dataset.tagPick = tag;
      btn.textContent = tag;
      wrap.append(btn);
    }
  }
  let visibleCount = 0;
  for (const btn of wrap.querySelectorAll("[data-tag-pick]")) {
    const name = btn.dataset.tagPick || "";
    const isOn = active.has(name);
    btn.classList.toggle("on", isOn);
    btn.setAttribute("aria-pressed", isOn ? "true" : "false");
    const match = !query || name.toLowerCase().includes(query);
    btn.hidden = !match;
    if (match) visibleCount += 1;
  }
  wrap.hidden = visibleCount === 0;
}

function openTags(item) {
  if (!dlgTags || !item) return;
  activeTagsItem = item;
  tagsDirty = false;
  const el = item.el || document.querySelector(`[data-fb-item][data-item-id="${CSS.escape(item.id)}"]`);
  const fileEl = dlgTags.querySelector("[data-tags-file]");
  if (fileEl) fileEl.textContent = item.name ? `· ${item.name}` : "";
  const input = dlgTags.querySelector('input[name="add"]');
  if (input) input.value = "";
  const tags = (el?.dataset.infoTags || "").split("\n").map((t) => t.trim()).filter(Boolean);
  renderTagPills(tags);
  const errEl = dlgTags.querySelector("[data-tags-error]");
  if (errEl) { errEl.textContent = ""; errEl.hidden = true; }
  dlgTags.showModal();
  input?.focus();
}

async function mutateTag(params) {
  if (!activeTagsItem || !dlgTags) return;
  const errEl = dlgTags.querySelector("[data-tags-error]");
  if (errEl) { errEl.textContent = ""; errEl.hidden = true; }
  const body = new URLSearchParams(params);
  body.set("csrf", csrfToken());
  try {
    const response = await fetch(`/resources/${encodeURIComponent(activeTagsItem.id)}/tags`, {
      method: "POST",
      credentials: "same-origin",
      headers: { Accept: "application/json", "Content-Type": "application/x-www-form-urlencoded" },
      body,
    });
    const data = await response.json().catch(() => ({}));
    if (!response.ok) {
      if (errEl) { errEl.textContent = data.message || "Error"; errEl.hidden = false; }
      return;
    }
    const tags = Array.isArray(data.tags) ? data.tags : [];
    renderTagPills(tags);
    const el = document.querySelector(`[data-fb-item][data-item-id="${CSS.escape(activeTagsItem.id)}"]`);
    if (el) el.dataset.infoTags = tags.join("\n");
    tagsDirty = true;
    const input = dlgTags.querySelector('input[name="add"]');
    if (input && params.add) { input.value = ""; input.focus(); }
  } catch {
    if (errEl) { errEl.textContent = "Network error"; errEl.hidden = false; }
  }
}

function openMove(item) {
  if (!dlgMove) return;
  syncReturnInputs();
  const form = dlgMove.querySelector("form");
  const select = dlgMove.querySelector("#fb-move-select");
  if (!form || !select) return;

  const isFolder = item.kind === "folder";
  form.action = isFolder ? "/resources/folders" : "/resources/move";
  form.querySelector('input[name="folder_id"]').value = isFolder ? item.id : "";
  form.querySelector('input[name="resource_id"]').value = isFolder ? "" : item.id;

  const forbidden = new Set();
  if (isFolder) {
    forbidden.add(item.id);
    const parentById = new Map();
    for (const opt of select.options) {
      if (opt.value) parentById.set(opt.value, opt.dataset.parent || "");
    }
    let changed = true;
    while (changed) {
      changed = false;
      for (const [id, parent] of parentById) {
        if (!forbidden.has(id) && forbidden.has(parent)) {
          forbidden.add(id);
          changed = true;
        }
      }
    }
  }
  for (const opt of select.options) {
    opt.disabled = forbidden.has(opt.value);
  }
  select.value = forbidden.has(item.parent) ? "" : item.parent;
  dlgMove.showModal();
  select.focus();
}

function openDeleteFolder(item) {
  if (!dlgDelete) return;
  syncReturnInputs();
  dlgDelete.querySelector('input[name="folder_id"]').value = item.id;
  dlgDelete.showModal();
}

function formatLocalTimestamp(iso) {
  if (!iso) return "—";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  const pad = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function currentBreadcrumbText() {
  const parts = [...document.querySelectorAll(".fb-crumb .fb-crumb-item")]
    .map((el) => el.textContent.trim())
    .filter(Boolean);
  return parts.join(" / ") || "/";
}

function openInfo(item) {
  if (!dlgInfo || !item) return;
  const el = item.el || document.querySelector(`[data-fb-item][data-item-id="${CSS.escape(item.id)}"]`);
  if (!el) return;

  const isFolder = item.kind === "folder";
  const ds = el.dataset;
  const kindText = el.querySelector("[data-sealed-kind]")?.textContent?.trim() || ds.infoKind || "";
  const iconSlot = dlgInfo.querySelector("[data-info-icon]");
  iconSlot.replaceChildren();
  const tileIcon = el.querySelector(".fb-ico");
  if (tileIcon) {
    iconSlot.append(tileIcon.cloneNode(true));
  } else {
    // List view row: synthesize the full Finder icon so Get Info always looks rich.
    const wrap = document.createElement("span");
    if (isFolder) {
      wrap.className = "fb-ico fb-ico-folder";
      wrap.innerHTML = `<svg viewBox="0 0 64 52" fill="none"><path class="fld-back" d="M4 11a5 5 0 0 1 5-5h14.2a5 5 0 0 1 3.7 1.6l2.4 2.7a3 3 0 0 0 2.2 1H55a5 5 0 0 1 5 5v26a5 5 0 0 1-5 5H9a5 5 0 0 1-5-5V11Z"/><path class="fld-front" d="M4 18.5a4.5 4.5 0 0 1 4.5-4.5h47a4.5 4.5 0 0 1 4.5 4.5V42a5 5 0 0 1-5 5H9a5 5 0 0 1-5-5V18.5Z"/></svg>`;
    } else {
      wrap.className = `fb-ico fb-ico-file cat-${ds.infoCat || "file"}`;
      wrap.innerHTML = `<svg viewBox="0 0 48 56" fill="none"><path class="doc-sheet" d="M9 3.5h20.5L41.5 15.5V49a3.5 3.5 0 0 1-3.5 3.5H9A3.5 3.5 0 0 1 5.5 49V7A3.5 3.5 0 0 1 9 3.5Z"/><path class="doc-fold" d="M29.5 3.5V12a3.5 3.5 0 0 0 3.5 3.5h8.5L29.5 3.5Z"/><line class="doc-line" x1="12" y1="22" x2="29" y2="22"/><line class="doc-line" x1="12" y1="27.5" x2="34" y2="27.5"/><line class="doc-line" x1="12" y1="33" x2="24" y2="33"/></svg>`;
      if (ds.infoBadge) {
        const badge = document.createElement("span");
        badge.className = "fb-ext";
        badge.textContent = ds.infoBadge;
        wrap.append(badge);
      }
    }
    iconSlot.append(wrap);
  }

  dlgInfo.querySelector("[data-info-title]").textContent = item.name;
  dlgInfo.querySelector("[data-info-sub]").textContent = isFolder
    ? `${kindText} · ${ds.infoContains || ""}`.replace(/ · $/, "")
    : `${kindText} · ${ds.infoSize || ""}`.replace(/ · $/, "");

  const setRow = (key, value) => {
    const row = dlgInfo.querySelector(`[data-info-row="${key}"]`);
    const val = dlgInfo.querySelector(`[data-info-val="${key}"]`);
    if (!row || !val) return;
    if (!value) {
      row.hidden = true;
      val.textContent = "";
    } else {
      row.hidden = false;
      val.textContent = value;
    }
  };

  setRow("kind", kindText);
  setRow("filename", !isFolder && ds.infoFilename && ds.infoFilename !== item.name ? ds.infoFilename : "");
  const bytesNum = Number(ds.infoBytes);
  const sizeDetail = !isFolder && ds.infoSize
    ? (Number.isFinite(bytesNum) && bytesNum >= 1024 ? `${ds.infoSize} (${bytesNum.toLocaleString()} B)` : ds.infoSize)
    : "";
  setRow("size", sizeDetail);
  setRow("contains", isFolder ? ds.infoContains : "");
  setRow("where", currentBreadcrumbText());
  setRow("status", !isFolder ? ds.infoStatus : "");
  setRow("encryption", !isFolder ? ds.infoEnc : "");
  setRow("version", !isFolder ? ds.infoVersion : "");
  setRow("created", formatLocalTimestamp(ds.infoCreated));
  setRow("updated", formatLocalTimestamp(ds.infoUpdated));

  const tagsRow = dlgInfo.querySelector('[data-info-row="tags"]');
  const tagsVal = dlgInfo.querySelector('[data-info-val="tags"]');
  const tags = (ds.infoTags || "").split("\n").map((t) => t.trim()).filter(Boolean);
  if (tagsRow && tagsVal) {
    tagsVal.replaceChildren();
    if (tags.length > 0) {
      for (const tag of tags) {
        const a = document.createElement("a");
        a.className = "lbl sm";
        a.href = `/resources/?tag=${encodeURIComponent(tag)}`;
        a.textContent = tag;
        tagsVal.append(a);
      }
      tagsRow.hidden = false;
    } else {
      tagsRow.hidden = true;
    }
  }

  const openLink = dlgInfo.querySelector("[data-info-open]");
  if (openLink) {
    openLink.href = item.href || "#";
    openLink.dataset.infoKind = item.kind;
  }
  dlgInfo.showModal();
}

// --- Smooth Pointer-Events Drag-and-Drop ------------------------------------

function buildDragGhost(sourceEl, info, startX, startY) {
  const ghost = document.createElement("div");
  const isTile = sourceEl.classList.contains("fb-tile");
  ghost.className = isTile ? "fb-drag-ghost is-tile" : "fb-drag-ghost is-row";

  let offsetX = 16;
  let offsetY = 16;

  if (isTile) {
    // Lift the exact full-size Finder icon (with extension badge & lock) + name,
    // anchored at the exact pointer grab point so the icon feels physically lifted.
    const link = sourceEl.querySelector(".fb-tile-link");
    const ico = sourceEl.querySelector(".fb-ico");
    const name = sourceEl.querySelector(".fb-name");
    if (link) {
      const rect = link.getBoundingClientRect();
      ghost.style.width = `${rect.width}px`;
      offsetX = startX - rect.left;
      offsetY = startY - rect.top;
    }
    if (ico) ghost.append(ico.cloneNode(true));
    if (name) {
      const nameClone = name.cloneNode(true);
      ghost.append(nameClone);
    }
  } else {
    const rowName = sourceEl.querySelector(".fb-row-name");
    if (rowName) {
      const rect = rowName.getBoundingClientRect();
      offsetX = Math.max(12, Math.min(startX - rect.left, 160));
      offsetY = Math.max(8, Math.min(startY - rect.top, 24));
      ghost.append(rowName.cloneNode(true));
    }
  }

  const dest = document.createElement("span");
  dest.className = "fb-drag-dest";
  dest.hidden = true;
  ghost.append(dest);

  document.body.append(ghost);
  return { ghost, dest, offsetX, offsetY };
}

function findDropTarget(x, y, info) {
  const elements = document.elementsFromPoint(x, y);
  const cur = currentFolder();
  for (const el of elements) {
    const target = el.closest?.("[data-drop-folder]");
    if (!target) continue;
    const targetId = target.dataset.dropFolder;
    if (info.kind === "folder" && info.id === targetId) continue;
    // Dropping onto the active current-folder breadcrumb is a no-op.
    if (target.classList.contains("fb-crumb-item") && targetId === cur) continue;
    return target;
  }
  return null;
}

function clearDropTarget() {
  if (dragState?.target) {
    dragState.target.classList.remove("is-drop-target");
    dragState.target = null;
  }
}

async function commitMove(info, targetFolderID, sourceEl) {
  showError("");
  sourceEl?.classList.add("is-moving-out");
  const body = new URLSearchParams();
  body.set("csrf", csrfToken());
  body.set("target_folder_id", targetFolderID);
  body.set("return_folder", currentFolder());
  let endpoint;
  if (info.kind === "folder") {
    endpoint = "/resources/folders";
    body.set("action", "move");
    body.set("folder_id", info.id);
  } else {
    endpoint = "/resources/move";
    body.set("resource_id", info.id);
  }
  try {
    const response = await fetch(endpoint, {
      method: "POST",
      credentials: "same-origin",
      headers: {
        Accept: "application/json",
        "Content-Type": "application/x-www-form-urlencoded",
      },
      body,
    });
    const data = await response.json().catch(() => ({}));
    if (!response.ok) {
      sourceEl?.classList.remove("is-moving-out");
      showError(data.message || "Move failed");
      return;
    }
    await navigateFolder(location.href, false);
  } catch {
    sourceEl?.classList.remove("is-moving-out");
    showError("Network error");
  }
}

document.addEventListener("pointerdown", (event) => {
  if (event.button !== 0 || event.pointerType === "touch") return;
  if (event.target.closest("[data-item-menu], button")) return;
  const itemEl = event.target.closest("[data-fb-item]");
  if (!itemEl) return;
  const info = itemInfo(itemEl);
  if (!info) return;
  dragState = {
    pointerId: event.pointerId,
    startX: event.clientX,
    startY: event.clientY,
    active: false,
    sourceEl: itemEl,
    info,
    ghost: null,
    dest: null,
    target: null,
  };
});

document.addEventListener("pointermove", (event) => {
  if (!dragState || event.pointerId !== dragState.pointerId) return;
  const dx = event.clientX - dragState.startX;
  const dy = event.clientY - dragState.startY;
  if (!dragState.active) {
    if (Math.hypot(dx, dy) < 6) return;
    dragState.active = true;
    closeContextMenus();
    setSelected(dragState.sourceEl);
    document.body.classList.add("fb-dragging");
    dragState.sourceEl.classList.add("is-dragging");
    const built = buildDragGhost(dragState.sourceEl, dragState.info, dragState.startX, dragState.startY);
    dragState.ghost = built.ghost;
    dragState.dest = built.dest;
    dragState.offsetX = built.offsetX;
    dragState.offsetY = built.offsetY;
  }

  dragState.ghost.style.transform = `translate3d(${event.clientX - dragState.offsetX}px, ${event.clientY - dragState.offsetY}px, 0)`;

  const hoveredMore = document.elementsFromPoint(event.clientX, event.clientY)
    .map((el) => el.closest?.(".fb-crumb-more"))
    .find(Boolean);
  if (hoveredMore && !hoveredMore.open) {
    if (!dragState.springTimer) {
      dragState.springTimer = setTimeout(() => {
        hoveredMore.open = true;
        if (dragState) dragState.springTimer = null;
      }, 280);
    }
  } else if (dragState.springTimer) {
    clearTimeout(dragState.springTimer);
    dragState.springTimer = null;
  }

  const nextTarget = findDropTarget(event.clientX, event.clientY, dragState.info);
  if (nextTarget !== dragState.target) {
    clearDropTarget();
    dragState.target = nextTarget;
    if (nextTarget) {
      nextTarget.classList.add("is-drop-target");
      const label = nextTarget.dataset.dropLabel || "";
      const tpl = resultsRoot()?.dataset.msgDropInto || 'Move to "%s"';
      dragState.dest.textContent = tpl.replace("%s", label);
      dragState.dest.hidden = !label;
      dragState.ghost.classList.add("has-target");
    } else {
      dragState.dest.hidden = true;
      dragState.ghost.classList.remove("has-target");
    }
  }
});

function finishDrag(cancelled) {
  if (!dragState) return;
  const state = dragState;
  dragState = null;
  if (state.springTimer) clearTimeout(state.springTimer);
  if (!state.active) return;

  suppressNextClick = true;
  setTimeout(() => { suppressNextClick = false; }, 60);

  document.body.classList.remove("fb-dragging");
  state.sourceEl.classList.remove("is-dragging");
  const target = !cancelled ? state.target : null;
  const targetRect = target?.getBoundingClientRect() || null;
  clearDropTarget();
  closeCrumbMenu();

  if (target && targetRect && state.ghost) {
    const gw = state.ghost.offsetWidth || 80;
    const gh = state.ghost.offsetHeight || 80;
    state.ghost.classList.add("is-dropping");
    state.ghost.style.transform = `translate3d(${targetRect.left + (targetRect.width - gw) / 2}px, ${targetRect.top + (targetRect.height - gh) / 2}px, 0) scale(0.45)`;
    state.ghost.style.opacity = "0";
    setTimeout(() => state.ghost?.remove(), 170);
    commitMove(state.info, target.dataset.dropFolder, state.sourceEl);
  } else if (state.ghost) {
    state.ghost.classList.add("is-dropping");
    state.ghost.style.opacity = "0";
    setTimeout(() => state.ghost?.remove(), 120);
  }
}

document.addEventListener("pointerup", (event) => {
  if (dragState && event.pointerId === dragState.pointerId) finishDrag(false);
});
document.addEventListener("pointercancel", (event) => {
  if (dragState && event.pointerId === dragState.pointerId) finishDrag(true);
});

// --- Keyset Cursor Streaming (lightweight batch append inside .fb-scroll) ---

function cancelPendingBatch() {
  batchController?.abort();
  batchController = null;
  loadingMore = false;
}

function renderBatchLoading(wrap) {
  const indicator = document.createElement("span");
  indicator.className = "fb-more-loading";
  const spin = document.createElement("span");
  spin.className = "fb-spin";
  spin.setAttribute("aria-hidden", "true");
  const text = document.createElement("span");
  text.textContent = wrap.dataset.msgLoading || "Loading…";
  indicator.append(spin, text);
  wrap.replaceChildren(indicator);
}

function renderBatchError(wrap, nextURL) {
  const msg = document.createElement("span");
  msg.className = "fb-more-err";
  msg.textContent = wrap.dataset.msgFailed || "Could not load more items.";
  const retry = document.createElement("a");
  retry.className = "btn sm fb-more-btn";
  retry.href = nextURL;
  retry.dataset.loadMoreBtn = "";
  retry.textContent = wrap.dataset.msgRetry || "Retry";
  wrap.replaceChildren(msg, retry);
}

async function loadNextBatch(wrap) {
  if (loadingMore || !wrap || !wrap.isConnected) return;
  const nextURL = wrap.dataset.loadMore;
  if (!nextURL) return;
  loadingMore = true;
  batchController = new AbortController();
  const { signal } = batchController;
  wrap.setAttribute("aria-busy", "true");
  renderBatchLoading(wrap);
  try {
    const { doc } = await fetchHTML(nextURL, { batch: true, signal });
    if (signal.aborted || !wrap.isConnected) return;

    const meta = doc.querySelector("[data-batch-meta]");
    if (meta && meta.dataset.csrf !== resultsRoot()?.dataset.csrf) {
      location.reload();
      return;
    }
    const tpl = meta?.querySelector("template[data-batch-items]");
    const container = document.querySelector("[data-fb-items]");
    if (!meta || !tpl || !container) throw new Error("malformed batch response");

    const seen = new Set(
      [...container.querySelectorAll('[data-fb-item][data-item-kind="resource"]')]
        .map((el) => el.dataset.itemId),
    );
    const fragment = document.createDocumentFragment();
    let appended = 0;
    for (const el of tpl.content.querySelectorAll('[data-fb-item][data-item-kind="resource"]')) {
      const id = el.dataset.itemId;
      if (id && seen.has(id)) continue;
      if (id) seen.add(id);
      fragment.append(document.importNode(el, true));
      appended++;
    }
    const sealed = Boolean(fragment.querySelector("[data-sealed-name]"));
    if (appended > 0) {
      container.append(fragment);
      wrap.closest("[data-fb-scroll]").dataset.expanded = "1";
    }

    const stat = document.querySelector("[data-fb-stat]");
    if (stat && meta.dataset.total !== undefined) {
      const folders = Number(stat.dataset.folderCount || "0");
      const serverTotal = Number(meta.dataset.total || "0");
      if (!Number.isNaN(serverTotal)) {
        const prevTotal = Number(stat.dataset.totalCount || "0");
        const nextTotal = folders + serverTotal;
        if (nextTotal !== prevTotal) {
          stat.dataset.totalCount = String(nextTotal);
          if (stat.dataset.baseLabel) {
            stat.dataset.baseLabel = stat.dataset.baseLabel.replace(/\d+/, String(nextTotal));
          }
        }
      }
    }
    updateStatusBar();

    const hasMore = meta.dataset.hasMore === "1" && Boolean(meta.dataset.nextUrl);
    if (hasMore && appended > 0) {
      wrap.dataset.loadMore = meta.dataset.nextUrl;
      wrap.removeAttribute("aria-busy");
      const btn = document.createElement("a");
      btn.className = "btn sm fb-more-btn";
      btn.href = meta.dataset.nextUrl;
      btn.dataset.loadMoreBtn = "";
      btn.textContent = wrap.getAttribute("data-label-more") || wrap.dataset.msgRetry || "…";
      wrap.replaceChildren(btn);
      observeLoadMore();
    } else {
      loadMoreObserver?.disconnect();
      wrap.remove();
    }
    if (appended > 0) {
      document.dispatchEvent(new CustomEvent("plainmote:batch-appended", { detail: { sealed } }));
      return true;
    }
  } catch (err) {
    if (signal.aborted || !wrap.isConnected) return;
    loadMoreObserver?.disconnect();
    wrap.removeAttribute("aria-busy");
    renderBatchError(wrap, nextURL);
    console.error("Could not load next batch", err);
  } finally {
    if (batchController?.signal === signal) {
      batchController = null;
      loadingMore = false;
    }
  }
}

function observeLoadMore() {
  loadMoreObserver?.disconnect();
  const wrap = document.querySelector("[data-load-more]");
  if (!wrap || !("IntersectionObserver" in window)) return;
  const initialBtn = wrap.querySelector("[data-load-more-btn]");
  if (initialBtn && !wrap.getAttribute("data-label-more")) {
    wrap.setAttribute("data-label-more", initialBtn.textContent.trim());
  }
  const scrollRoot = document.querySelector("[data-fb-scroll]") || null;
  loadMoreObserver = new IntersectionObserver((entries) => {
    if (entries.some((e) => e.isIntersecting)) loadNextBatch(wrap);
  }, { root: scrollRoot, rootMargin: "320px 0px" });
  loadMoreObserver.observe(wrap);
}

// --- Click, Double-Click, Context Menu & Keyboard Navigation ----------------

document.addEventListener("click", (event) => {
  if (suppressNextClick) {
    event.preventDefault();
    event.stopPropagation();
    return;
  }

  const openCrumbMore = document.querySelector(".fb-crumb-more[open]");
  if (openCrumbMore && !openCrumbMore.contains(event.target)) {
    openCrumbMore.open = false;
  }

  const closeBtn = event.target.closest("[data-dlg-close]");
  if (closeBtn) {
    closeBtn.closest("dialog")?.close();
    return;
  }

  const newBtn = event.target.closest("[data-folder-new-open]");
  if (newBtn) {
    closeMenu();
    openNewFolder();
    return;
  }

  const loadMoreBtn = event.target.closest("[data-load-more-btn]");
  if (loadMoreBtn && event.button === 0 && !event.metaKey && !event.ctrlKey) {
    event.preventDefault();
    loadNextBatch(loadMoreBtn.closest("[data-load-more]"));
    return;
  }

  const viewLink = event.target.closest("[data-view-link]");
  if (viewLink && event.button === 0 && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) {
    event.preventDefault();
    navigateFolder(viewLink.href, false);
    return;
  }

  const crumbLink = event.target.closest("a.fb-crumb-item, a.fb-crumb-menu-item");
  if (crumbLink && event.button === 0 && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) {
    event.preventDefault();
    if (openCrumbMore) openCrumbMore.open = false;
    navigateFolder(crumbLink.href, true);
    return;
  }

  const moreBtn = event.target.closest("[data-item-menu]");
  if (moreBtn) {
    event.preventDefault();
    event.stopPropagation();
    const itemEl = moreBtn.closest("[data-fb-item]");
    const info = itemInfo(itemEl);
    if (!info) return;
    setSelected(itemEl);
    if (!menu.hidden && activeMenuItem?.id === info.id) {
      closeMenu();
    } else {
      const rect = moreBtn.getBoundingClientRect();
      openMenuAt(info, rect.right - 136, rect.bottom + 4);
    }
    return;
  }

  const newTrigger = event.target.closest("[data-fb-new-trigger]");
  if (newTrigger && event.button === 0 && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) {
    event.preventDefault();
    event.stopPropagation();
    if (newMenu && !newMenu.hidden) {
      closeNewMenu();
    } else {
      const rect = newTrigger.getBoundingClientRect();
      openNewMenuAt(rect.right, rect.bottom + 6, true);
      newTrigger.setAttribute("aria-expanded", "true");
    }
    return;
  }

  const newAct = event.target.closest("[data-fb-new]");
  if (newAct) {
    event.preventDefault();
    event.stopPropagation();
    const kind = newAct.dataset.fbNew;
    if (kind === "refresh") {
      closeMenu();
      refreshCurrentFolder();
    } else if (kind === "upload") {
      closeMenu();
      directUploadInput?.click();
    } else if (kind === "folder") {
      closeMenu();
      openNewFolder();
    } else if (kind) {
      openNewDoc(kind);
    }
    return;
  }

  const tagRemoveBtn = event.target.closest("[data-tag-remove]");
  if (tagRemoveBtn && dlgTags?.open) {
    event.preventDefault();
    mutateTag({ remove: tagRemoveBtn.dataset.tagRemove });
    return;
  }

  const tagPickBtn = event.target.closest("[data-tag-pick]");
  if (tagPickBtn && dlgTags?.open) {
    event.preventDefault();
    const name = tagPickBtn.dataset.tagPick;
    if (name) {
      if (activeTagsList.includes(name)) mutateTag({ remove: name });
      else mutateTag({ add: name });
    }
    return;
  }

  const actBtn = event.target.closest("[data-fb-act]");
  if (actBtn && activeMenuItem) {
    const item = activeMenuItem;
    closeMenu();
    const act = actBtn.dataset.fbAct;
    if (act === "open") openItem(item);
    else if (act === "share") openSheet(`/resources/${encodeURIComponent(item.id)}?modal=share`, "is-panel", item.id);
    else if (act === "logs") openSheet(`/resources/${encodeURIComponent(item.id)}/logs?modal=share`, "is-panel", item.id);
    else if (act === "tags") openTags(item);
    else if (act === "versions") openSheet(`/resources/${encodeURIComponent(item.id)}/versions?modal=versions`, "is-wide", item.id);
    else if (act === "info") openInfo(item);
    else if (act === "rename") openRename(item);
    else if (act === "move") openMove(item);
    else if (act === "delete") {
      if (item.kind === "folder") openDeleteFolder(item);
      else openDeleteResource(item);
    }
    return;
  }

  const infoOpen = event.target.closest("[data-info-open]");
  if (infoOpen && event.button === 0 && !event.metaKey && !event.ctrlKey) {
    event.preventDefault();
    const kind = infoOpen.dataset.infoKind;
    const href = infoOpen.href;
    dlgInfo?.close();
    if (kind === "folder") {
      navigateFolder(href, true);
    } else {
      const u = new URL(href, location.href);
      u.searchParams.set("modal", "edit");
      const idMatch = /^\/resources\/([0-9a-f-]{36})$/i.exec(u.pathname);
      openSheet(u.pathname + u.search, "is-editor", idMatch ? idMatch[1] : "");
    }
    return;
  }

  if (((menu && !menu.hidden) || (newMenu && !newMenu.hidden)) && !event.target.closest("#fb-menu, #fb-new-menu")) {
    closeMenu();
  }

  // Finder single-click selection on desktop; single-tap open on touch devices.
  const itemEl = event.target.closest("[data-fb-item]");
  if (itemEl) {
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey || event.button !== 0) {
      return;
    }
    if (isCoarsePointer()) {
      const info = itemInfo(itemEl);
      if (info) {
        event.preventDefault();
        openItem(info);
      }
      return;
    }
    event.preventDefault();
    setSelected(itemEl);
    return;
  }

  if (event.target.closest(".fb-panel")) {
    setSelected(null);
  }
});

// Double-click opens files and enters folders.
document.addEventListener("dblclick", (event) => {
  if (event.target.closest("[data-item-menu], button")) return;
  const itemEl = event.target.closest("[data-fb-item]");
  if (!itemEl) return;
  event.preventDefault();
  setSelected(itemEl);
  openItem(itemInfo(itemEl));
});

// Right-click on an item opens item menu; right-click on empty Finder canvas
// opens the creation menu (just like Windows Explorer / macOS Finder).
document.addEventListener("contextmenu", (event) => {
  const itemEl = event.target.closest("[data-fb-item]");
  if (itemEl) {
    event.preventDefault();
    setSelected(itemEl);
    openMenuAt(itemInfo(itemEl), event.clientX, event.clientY);
    return;
  }
  if (event.target.closest("[data-fb-scroll]") && !event.target.closest("a, button, input")) {
    event.preventDefault();
    setSelected(null);
    openNewMenuAt(event.clientX, event.clientY, false, true);
  }
});

// Close dialogs when clicking their backdrop.
for (const dlg of [dlgNew, dlgRename, dlgMove, dlgDelete, dlgResDelete, dlgInfo, dlgTags]) {
  dlg?.addEventListener("click", (event) => {
    if (event.target === dlg) dlg.close();
  });
}

dlgSheet?.addEventListener("click", (event) => {
  if (event.target === dlgSheet) tryCloseSheet(false);
});
dlgSheet?.addEventListener("cancel", (event) => {
  event.preventDefault();
  tryCloseSheet(false);
});

dlgTags?.querySelector("[data-tags-add-form]")?.addEventListener("submit", (event) => {
  event.preventDefault();
  const input = event.currentTarget.querySelector('input[name="add"]');
  const tag = input?.value.trim();
  if (tag) mutateTag({ add: tag });
});
dlgTags?.querySelector('input[name="add"]')?.addEventListener("input", syncTagSuggestions);
dlgTags?.addEventListener("close", () => {
  if (tagsDirty) {
    tagsDirty = false;
    location.reload();
  }
});

window.addEventListener("message", (event) => {
  if (event.source !== sheetFrame?.contentWindow || event.origin !== location.origin || !event.data || typeof event.data !== "object") return;
  if (event.data.type === "plainmote:modal-saved") {
    sheetDirty = true;
    if (event.data.resourceId) sheetResourceId = event.data.resourceId;
    tryCloseSheet(true);
  } else if (event.data.type === "plainmote:modal-dirty") {
    sheetDirty = true;
    if (event.data.resourceId) sheetResourceId = event.data.resourceId;
  } else if (event.data.type === "plainmote:modal-close") {
    tryCloseSheet(false);
  }
});

document.addEventListener("keydown", (event) => {
  if (event.key === "Escape") {
    closeMenu();
    setSelected(null);
    return;
  }
  const tag = document.activeElement?.tagName;
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || document.querySelector("dialog[open]")) return;

  if ((event.key === "i" || event.key === "I") && selectedEl && !event.altKey) {
    event.preventDefault();
    openInfo(itemInfo(selectedEl));
    return;
  }

  if (event.key === "Enter" && selectedEl) {
    event.preventDefault();
    openItem(itemInfo(selectedEl));
    return;
  }
  if (event.key === "Backspace" && currentFolder()) {
    const crumbs = [...document.querySelectorAll("a.fb-crumb-item")];
    if (crumbs.length >= 2) {
      event.preventDefault();
      navigateFolder(crumbs[crumbs.length - 2].href, true);
    }
    return;
  }
  if (event.key === "ArrowRight" || event.key === "ArrowDown" || event.key === "ArrowLeft" || event.key === "ArrowUp") {
    const items = [...document.querySelectorAll("[data-fb-item]")];
    if (items.length === 0) return;
    event.preventDefault();
    const idx = selectedEl ? items.indexOf(selectedEl) : -1;
    const step = (event.key === "ArrowRight" || event.key === "ArrowDown") ? 1 : -1;
    const next = idx < 0 ? 0 : Math.max(0, Math.min(items.length - 1, idx + step));
    setSelected(items[next]);
    items[next].scrollIntoView({ block: "nearest" });
  }
});

// Debounce the overlapping events generated when switching back to this tab.
document.addEventListener("visibilitychange", () => scheduleRefresh(350));
window.addEventListener("focus", () => scheduleRefresh(350));
window.addEventListener("online", () => scheduleRefresh(350));
window.addEventListener("pageshow", (event) => {
  if (event.persisted) scheduleRefresh(350);
});
scheduleRefresh();

window.addEventListener("popstate", () => {
  if (location.pathname === "/resources/" || location.pathname === "/resources") {
    navigateFolder(location.href, false);
  }
});

document.addEventListener("scroll", (event) => {
  if (event.target instanceof Element && event.target.closest(".fb-crumb-more")) {
    closeContextMenus();
    return;
  }
  closeMenu();
}, { capture: true, passive: true });
window.addEventListener("resize", closeMenu, { passive: true });

let crumbObserver = null;
let lastCrumbWidth = -1;

// Collapse only the oldest middle path segments that do not fit in the
// available breadcrumb width, keeping root and as many trailing segments
// visible as space allows.
function fitBreadcrumbs(force = false) {
  const crumb = document.querySelector("[data-fb-crumb]");
  if (!crumb) return;
  const width = Math.round(crumb.clientWidth);
  if (!force && width === lastCrumbWidth) return;
  lastCrumbWidth = width;

  const more = crumb.querySelector(".fb-crumb-more");
  const moreSep = crumb.querySelector(".fb-crumb-more-sep");
  const menu = more?.querySelector(".fb-crumb-menu");
  const seps = [...crumb.querySelectorAll("[data-crumb-sep]")];
  const links = [...crumb.querySelectorAll("[data-crumb-link]")];
  if (!more || !moreSep || !menu || links.length < 2) return;

  for (const el of seps) el.hidden = false;
  for (const el of links) el.hidden = false;
  more.hidden = true;
  more.open = false;
  moreSep.hidden = true;
  menu.replaceChildren();

  crumb.classList.add("is-measuring");
  try {
    if (crumb.scrollWidth <= crumb.clientWidth + 1) return;

    const rootIcon = crumb.querySelector(".fb-crumb-root svg");
    moreSep.hidden = false;
    more.hidden = false;

    for (let i = 0; i < links.length - 1; i++) {
      seps[i].hidden = true;
      links[i].hidden = true;

      const item = document.createElement("a");
      item.className = "fb-crumb-menu-item";
      item.href = links[i].getAttribute("href") || "";
      const label = links[i].textContent.trim();
      item.title = label;
      item.setAttribute("role", "menuitem");
      if (links[i].hasAttribute("data-drop-folder")) {
        item.dataset.dropFolder = links[i].dataset.dropFolder || "";
        item.dataset.dropLabel = links[i].dataset.dropLabel || label;
      }
      if (rootIcon) item.append(rootIcon.cloneNode(true));
      const text = document.createElement("span");
      text.textContent = label;
      item.append(text);
      menu.append(item);

      if (crumb.scrollWidth <= crumb.clientWidth + 1) break;
    }
  } finally {
    crumb.classList.remove("is-measuring");
  }
}

function observeBreadcrumbs() {
  crumbObserver?.disconnect();
  lastCrumbWidth = -1;
  const crumb = document.querySelector("[data-fb-crumb]");
  if (!crumb) return;
  fitBreadcrumbs(true);
  if ("ResizeObserver" in window) {
    crumbObserver = new ResizeObserver(() => fitBreadcrumbs(false));
    crumbObserver.observe(crumb);
  }
}

document.addEventListener("plainmote:resource-results", () => {
  cancelPendingBatch();
  closeMenu();
  setSelected(null);
  syncReturnInputs();
  observeLoadMore();
  observeBreadcrumbs();
});

async function openLinkedResource(id) {
  openEditor(id);
  // The editor can load immediately, even when the file is in a later batch.
  while (dlgSheet.open && dlgSheet.dataset.openResource === id && !selectById(id)) {
    if (!await loadNextBatch(resultsRoot()?.querySelector("[data-load-more]"))) break;
  }
}

observeLoadMore();
observeBreadcrumbs();
if (dlgSheet?.dataset.openResource) openLinkedResource(dlgSheet.dataset.openResource);
