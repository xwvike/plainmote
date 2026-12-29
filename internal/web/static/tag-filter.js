import { navigateFolder } from "./file-browser.js";

const sidebar = document.querySelector("[data-tag-sidebar]");
const search = sidebar.querySelector("[data-tag-search]");
const empty = sidebar.querySelector("[data-tag-empty]");
const error = document.querySelector("#tag-filter-error");
function tagOption(row) {
  const input = row.querySelector("input");
  return { row, input, name: input.value.toLowerCase() };
}
let options = [...sidebar.querySelectorAll("[data-tag-option]")].map(tagOption);

function filterTags() {
  const query = search.value.trim().toLowerCase();
  let matches = 0;
  for (const { row, name } of options) {
    row.hidden = !name.includes(query);
    if (!row.hidden) matches++;
  }
  empty.hidden = matches > 0;
}

function selectedTags(root) {
  return new Set([...root.querySelectorAll('input[name="tag"]:checked')].map((input) => input.value.toLowerCase()));
}

function showSelection(tags) {
  for (const { input, name } of options) input.checked = tags.has(name);
}

let applied = selectedTags(sidebar);
function refreshResults(url) {
  error.hidden = true;
  navigateFolder(url, true, "", (failure) => {
    showSelection(applied);
    error.hidden = false;
    console.error("Could not update resource filters", failure);
  });
}

document.addEventListener("plainmote:resource-results", (event) => {
  const tags = event.detail?.getElementById("resource-selected-tags")?.content;
  const fresh = event.detail?.querySelector("[data-tag-sidebar]");
  if (fresh) {
    // Full refreshes include live counts and newly created or removed tags.
    // Keep the search field and container so their text and scroll survive.
    const rows = [...fresh.querySelectorAll("[data-tag-option]")];
    empty.parentElement.replaceChildren(...rows, empty);
    options = rows.map(tagOption);
    filterTags();
  }
  if (!tags && !fresh) return;
  applied = selectedTags(tags || sidebar);
  showSelection(applied);
  error.hidden = true;
});

search.hidden = false;
search.addEventListener("input", filterTags);
window.addEventListener("pageshow", filterTags);

sidebar.addEventListener("change", (event) => {
  if (!event.target.matches('input[name="tag"]')) return;
  const form = event.target.form;
  const url = new URL(form.action);
  url.search = new URLSearchParams(new FormData(form));
  refreshResults(url);
});

sidebar.addEventListener("click", (event) => {
  const link = event.target.closest("#tag-clear");
  if (!link || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
  event.preventDefault();
  const url = new URL(link.href);
  showSelection(new Set());
  refreshResults(url);
});
