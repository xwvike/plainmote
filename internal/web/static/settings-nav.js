import { fetchHTML } from "./html.js";

// Keep the shared layout mounted. Fetch fresh HTML only on navigation.
const ACCOUNT_PATHS = new Set([
  "/account",
  "/account/sign-in",
  "/account/security",
  "/account/devices",
  "/account/data",
  "/account/trash",
]);
const DEV_PATH_RE = /^(?:\/(?:zh-cn|zh-tw|ja|fr|de|en))?\/developers\/(?:mcp|api|curl)$/i;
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
  // Let the browser scroll to documentation anchors, including across tabs.
  if (url.hash || !isSettingsURL(url)) return null;
  return url;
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
  for (const selector of [".theme-switch", ".lang-switch"]) {
    const next = parsed.querySelector(selector);
    if (next) {
      for (const current of document.querySelectorAll(selector)) current.replaceWith(next.cloneNode(true));
    }
  }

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

  await Promise.all(tasks);
}

const settingsMain = document.querySelector("main.page.settings");
if (settingsMain) {
  let pending;
  let currentPathname = window.location.pathname;
  let currentSearch = window.location.search;

  async function navigate(url, pushHistory) {
    pending?.abort();
    pending = new AbortController();
    const { signal } = pending;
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
      const { doc: parsed, response } = await fetchHTML(href, { signal, fragment: "settings" });
      if (signal.aborted) return;
      const finalURL = new URL(response.url);
      const sameSession = ["plainmote-user", "plainmote-csrf"].every((name) => {
        const selector = `meta[name="${name}"]`;
        return parsed.querySelector(selector)?.content === document.querySelector(selector)?.content;
      });
      if (!isSettingsURL(finalURL) || !sameSession || parsed.documentElement.lang !== document.documentElement.lang) {
        window.location.assign(finalURL.href);
        return;
      }
      const nextBody = parsed.querySelector(".settings-body");
      if (!nextBody) {
        window.location.assign(finalURL.href);
        return;
      }

      // Close any open modal dialogs from the previous tab cleanly.
      for (const dlg of document.querySelectorAll("dialog[open]")) dlg.close();

      const adopted = document.adoptNode(nextBody);
      currentBody.replaceWith(adopted);
      currentPathname = finalURL.pathname;
      currentSearch = finalURL.search;

      if (parsed.title) document.title = parsed.title;
      syncChrome(parsed);
      setActiveLinks(finalURL.pathname);

      if (pushHistory && finalURL.href !== window.location.href) {
        history.pushState({ settingsNav: true }, "", finalURL.href);
      }
      const anchor = url.hash && document.getElementById(url.hash.slice(1));
      if (anchor) {
        anchor.scrollIntoView();
      } else if (window.scrollY > 80) {
        window.scrollTo({ top: 0, behavior: "instant" });
      }

      await activateSection(adopted, parsed, finalURL.pathname);
    } catch (error) {
      if (signal.aborted) return;
      console.error("settings-nav: falling back to full navigation", error);
      window.location.assign(href);
    }
  }

  document.addEventListener("click", (event) => {
    if (event.defaultPrevented || event.button !== 0) return;
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    const url = linkTarget(event.target);
    if (!url) return;
    event.preventDefault();
    if (url.href === window.location.href) {
      pending?.abort();
      setActiveLinks(url.pathname);
      document.documentElement.classList.remove("drawer-open");
      return;
    }
    navigate(url, true);
  });

  window.addEventListener("popstate", () => {
    const url = new URL(window.location.href);
    if (url.pathname === currentPathname && url.search === currentSearch) return;
    if (isSettingsURL(url)) navigate(url, false);
    else window.location.reload();
  });
}
