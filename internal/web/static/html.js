// Private SSR responses are never retained. Block cross-origin redirects
// before a form body or fragment header can be forwarded to another site.
export async function fetchHTML(url, { fragment, batch, signal, method, body } = {}) {
  const headers = { Accept: "text/html" };
  if (fragment) headers["X-PlainMote-Fragment"] = fragment;
  if (batch) headers["X-PlainMote-Batch"] = "1";
  const response = await fetch(url, {
    mode: "same-origin", cache: "no-store", headers, signal, method, body,
  });
  // Form validation and conflict responses also contain renderable parts.
  const type = response.headers.get("Content-Type")?.split(";")[0].trim().toLowerCase();
  if (type !== "text/html" || (!response.ok && !body)) throw new Error(`HTTP ${response.status}`);
  const doc = new DOMParser().parseFromString(await response.text(), "text/html");
  return { doc, response };
}
