// Instant in-place navigation across the settings and developer sidebar pages.
// Keeps the topbar, live dunes canvas, keylock state, and sidebar mounted while
// swapping only .settings-body, with hover/pointerdown prefetch for zero-beat
// transitions. Falls back cleanly to standard navigation on any error.

const CACHE_TTL_MS = 15000;
const MAX_CACHE = 12;
const ACCOUNT_PATHS = new Set([
  "/account",
  "/account/sign-in",
  "/account/security",
  "/account/devices",
  "/account/data",
  "/account/trash",
]);
const DEV_PATH_RE = /^(?:\/(?:zh-CN|zh-TW|ja|fr|de|en))?\/developers\/(?:mcp|api|curl)$/;
const ACTION_PARAMS = ["delete", "revoke", "revoke_app", "new_token", "purge", "empty"];

function isSettingsURL(url) {
  if (url.origin !== window.location.origin) return false;
  if (!ACCOUNT_PATHS.has(url.pathname) && !DEV_PATH_RE.test(url.pathname)) return false;
  for (const key of ACTION_PARAMS) {
    if (url.searchParams.has(key)) return false;
  }
  return true;
}

function linkTarget(node) {
  const link = node instanceof Element ? node.closest("a[href]") : null;
  if (!link) return null;
  if (!link.closest("nav.side, .drawer-body, .settings-body")) return null;
  if (link.hasAttribute("data-dialog") || link.hasAttribute("download") || link.target) return null;
  let url;
  try {
    url = new URL(link.href, window.location.href);
  } catch {
    return null;
  }
  if (!isSettingsURL(url)) return null;
  return { link, url };
}

const cache = new Map();
function clearCache() {
  cache.clear();
}

function pruneCache() {
  const now = Date.now();
  for (const [k, entry] of cache) {
    if (now - entry.at > CACHE_TTL_MS) cache.delete(k);
  }
  while (cache.size > MAX_CACHE) {
    const oldest = cache.keys().next().value;
    cache.delete(oldest);
  }
}

function fetchPage(href) {
  const now = Date.now();
  const hit = cache.get(href);
  if (hit && now - hit.at <= CACHE_TTL_MS) return hit.promise;

  pruneCache();
  const promise = fetch(href, {
    method: "GET",
    credentials: "same-origin",
    headers: { Accept: "text/html" },
  })
    .then(async (response) => {
      if (!response.ok) throw new Error(`status ${response.status}`);
      const type = response.headers.get("Content-Type") || "";
      if (!type.startsWith("text/html")) throw new Error(`unexpected type ${type}`);
      const finalURL = new URL(response.url, window.location.href);
      const html = await response.text();
      return { html, finalURL };
    })
    .catch((err) => {
      if (cache.get(href)?.promise === promise) cache.delete(href);
      throw err;
    });

  cache.set(href, { promise, at: now });
  return promise;
}

function setActiveLinks(pathname) {
  const norm = pathname.replace(/\/+$/, "") || "/";
  for (const link of document.querySelectorAll("nav.side a[href], .drawer-body a[href]")) {
    let lp;
    try {
      lp = new URL(link.href, window.location.href).pathname.replace(/\/+$/, "") || "/";
    } catch {
      continue;
    }
    const on = lp === norm;
    link.classList.toggle("on", on);
    if (on) link.setAttribute("aria-current", "page");
    else link.removeAttribute("aria-current");
  }
  const who = document.querySelector(".top .who");
  if (who) {
    if (ACCOUNT_PATHS.has(norm)) who.setAttribute("aria-current", "page");
    else who.removeAttribute("aria-current");
  }
}

function syncChrome(parsed) {
  // Keep theme/language switch links pointing back to the active section.
  const syncPair = (selector) => {
    const cur = document.querySelectorAll(selector);
    const next = parsed.querySelectorAll(selector);
    if (cur.length === next.length) {
      for (let i = 0; i < cur.length; i++) {
        cur[i].replaceWith(document.adoptNode(next[i]));
      }
    }
  };
  syncPair(".theme-switch");
  syncPair(".lang-switch");

  // Copy localized message data attributes (e.g. data-msg-keyring-*) onto body.
  for (const attr of parsed.body.attributes) {
    if (attr.name.startsWith("data-msg-")) {
      document.body.setAttribute(attr.name, attr.value);
    }
  }
}

async function activateSection(nextBody, parsed, pathname) {
  const tasks = [];

  if (ACCOUNT_PATHS.has(pathname)) {
    tasks.push(import("./parts.js"));
  }
  if (nextBody.querySelector("[data-keyring]")) {
    tasks.push(import("./keyring.js").then((m) => m.initKeyring?.()));
  }
  if (nextBody.querySelector('form[action="/account/export"][data-sealed]')) {
    tasks.push(import("./export.js").then((m) => m.initExport?.()));
  }
  if (nextBody.querySelector("[data-sealed-trash], [data-sealed-name]")) {
    tasks.push(
      import("./sealed-names.js").then(() => {
        document.dispatchEvent(new CustomEvent("plainmote:resource-results"));
      }),
    );
  }
  if (nextBody.querySelector("[data-copy]")) {
    if (!document.querySelector("[data-copy-status]")) {
      const status = parsed.querySelector("[data-copy-status]");
      if (status) document.body.append(document.adoptNode(status));
    }
    if (!window.__plainmoteCopyWired) {
      tasks.push(import("./copy.js"));
    }
  }

  await Promise.allSettled(tasks);
}

const settingsMain = document.querySelector("main.page.settings");
if (settingsMain) {
  let navSeq = 0;

  async function navigate(url, pushHistory) {
    const seq = ++navSeq;
    const href = url.href;

    // Immediate tactile feedback on the clicked sidebar tab.
    setActiveLinks(url.pathname);
    document.documentElement.classList.remove("drawer-open");

    const currentBody = settingsMain.querySelector(".settings-body");
    if (!currentBody) {
      window.location.assign(href);
      return;
    }

    try {
      const { html, finalURL } = await fetchPage(href);
      if (seq !== navSeq) return;
      if (!isSettingsURL(finalURL)) {
        window.location.assign(finalURL.href);
        return;
      }

      const parsed = new DOMParser().parseFromString(html, "text/html");
      const nextBody = parsed.querySelector("main.page.settings .settings-body");
      if (!nextBody) {
        window.location.assign(finalURL.href);
        return;
      }

      // Close any open modal dialogs from the previous tab cleanly.
      for (const dlg of document.querySelectorAll("dialog[open]")) dlg.close();

      const adopted = document.adoptNode(nextBody);
      currentBody.replaceWith(adopted);

      if (parsed.title) document.title = parsed.title;
      syncChrome(parsed);
      setActiveLinks(finalURL.pathname);

      if (pushHistory && finalURL.href !== window.location.href) {
        history.pushState({ settingsNav: true }, "", finalURL.href);
      }
      if (window.scrollY > 80) {
        window.scrollTo({ top: 0, behavior: "instant" });
      }

      await activateSection(adopted, parsed, finalURL.pathname);
    } catch (error) {
      if (seq !== navSeq) return;
      console.error("settings-nav: falling back to full navigation", error);
      window.location.assign(href);
    }
  }

  // Warm the cache on hover or pointerdown so clicks land on ready HTML.
  document.addEventListener("pointerover", (event) => {
    if (event.pointerType !== "mouse") return;
    const hit = linkTarget(event.target);
    if (!hit || hit.url.href === window.location.href) return;
    if (event.relatedTarget instanceof Node && hit.link.contains(event.relatedTarget)) return;
    fetchPage(hit.url.href).catch(() => {});
  });

  document.addEventListener("pointerdown", (event) => {
    if (event.button !== 0) return;
    const hit = linkTarget(event.target);
    if (!hit || hit.url.href === window.location.href) return;
    fetchPage(hit.url.href).catch(() => {});
  }, { passive: true });

  document.addEventListener("click", (event) => {
    if (event.defaultPrevented || event.button !== 0) return;
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    const hit = linkTarget(event.target);
    if (!hit) return;
    event.preventDefault();
    if (hit.url.href === window.location.href) {
      document.documentElement.classList.remove("drawer-open");
      return;
    }
    navigate(hit.url, true);
  });

  window.addEventListener("popstate", () => {
    const url = new URL(window.location.href);
    if (isSettingsURL(url)) navigate(url, false);
    else window.location.reload();
  });

  // Never serve stale cached tabs after any mutation or lock state change.
  document.addEventListener("submit", clearCache, true);
  document.addEventListener("plainmote:submitted", clearCache);
  document.addEventListener("plainmote:parts", clearCache);
  document.addEventListener("plainmote:unlocked", clearCache);
  document.addEventListener("plainmote:locked", clearCache);
}
