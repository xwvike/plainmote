// Lightweight, format-aware autocompletion for PlainMote's editor.
//
// - Structured config & script formats (nginx, dockerfile, sh, sql, yaml, json,
//   toml, ini, xml) auto-suggest after 2+ characters and suppress exact matches
//   so pressing Enter at the end of a finished word never feels hijacked.
// - Prose formats (plain text, markdown, logs, diff) stay completely quiet while
//   typing, while still offering document words & markdown snippets on Ctrl+Space.
// - Document word scanning is bounded to a 128 KiB window around the cursor so
//   large files remain instant.
import { snippetCompletion } from "./vendor/codemirror.js";

const STRUCTURED_TOKENS = new Set([
  "yaml", "json", "toml", "ini", "sh", "nginx", "dockerfile", "sql", "xml",
]);

function kw(list, type = "keyword", detail = "") {
  return list.map((label) => (detail ? { label, type, detail } : { label, type }));
}

const LANGUAGE_ITEMS = {
  nginx: [
    ...kw([
      "server", "location", "listen", "server_name", "root", "index", "try_files",
      "proxy_pass", "proxy_http_version", "proxy_set_header", "proxy_buffering",
      "proxy_read_timeout", "proxy_connect_timeout", "proxy_send_timeout",
      "proxy_redirect", "upstream", "keepalive", "keepalive_timeout",
      "ssl_certificate", "ssl_certificate_key", "ssl_protocols", "ssl_ciphers",
      "ssl_prefer_server_ciphers", "add_header", "return", "rewrite",
      "client_max_body_size", "gzip", "gzip_types", "gzip_min_length", "expires",
      "error_page", "access_log", "error_log", "include", "worker_processes",
      "worker_connections", "events", "http", "map", "limit_req_zone", "limit_req",
      "resolver", "set", "if", "default_type", "sendfile", "tcp_nopush", "tcp_nodelay",
      "real_ip_header", "set_real_ip_from",
    ], "keyword", "directive"),
    snippetCompletion("server {\n  listen ${80};\n  server_name ${example.com};\n  ${}\n}", {
      label: "server block",
      type: "snippet",
      detail: "snippet",
    }),
    snippetCompletion("location ${/} {\n  proxy_pass http://${127.0.0.1:8080};\n  proxy_set_header Host $host;\n  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;\n  proxy_set_header X-Forwarded-Proto $scheme;\n}", {
      label: "location proxy",
      type: "snippet",
      detail: "snippet",
    }),
    snippetCompletion("upstream ${backend} {\n  server ${127.0.0.1:8080};\n  keepalive 32;\n}", {
      label: "upstream block",
      type: "snippet",
      detail: "snippet",
    }),
  ],

  dockerfile: [
    ...kw([
      "FROM", "ARG", "ENV", "WORKDIR", "COPY", "ADD", "RUN", "EXPOSE",
      "USER", "VOLUME", "LABEL", "HEALTHCHECK", "ENTRYPOINT", "CMD",
      "SHELL", "STOPSIGNAL", "ONBUILD",
    ], "keyword", "instruction"),
    snippetCompletion("FROM ${golang:1.25} AS ${builder}\nWORKDIR /src\n${}", {
      label: "FROM AS",
      type: "snippet",
      detail: "multi-stage",
    }),
    snippetCompletion("HEALTHCHECK --interval=${30s} --timeout=${5s} --retries=${3} CMD ${curl -fsS http://127.0.0.1:8080/healthz || exit 1}", {
      label: "HEALTHCHECK CMD",
      type: "snippet",
      detail: "snippet",
    }),
  ],

  sh: [
    ...kw([
      "if", "then", "elif", "else", "fi", "for", "while", "until", "do", "done",
      "case", "esac", "in", "function", "local", "export", "readonly", "unset",
      "return", "exit", "trap", "shift", "source", "exec", "eval", "set",
      "true", "false",
    ], "keyword"),
    ...kw([
      "echo", "printf", "read", "test", "grep", "sed", "awk", "curl", "jq",
      "find", "xargs", "chmod", "chown", "mkdir", "rm", "cp", "mv", "ln",
      "tar", "git", "docker", "systemctl", "journalctl",
    ], "function", "cmd"),
    snippetCompletion("#!/usr/bin/env bash\nset -euo pipefail\n\n${}", {
      label: "shebang bash",
      type: "snippet",
      detail: "strict mode",
    }),
    snippetCompletion("set -euo pipefail", {
      label: "set -euo pipefail",
      type: "snippet",
      detail: "strict mode",
    }),
    snippetCompletion("if [[ ${cond} ]]; then\n  ${}\nfi", {
      label: "if block",
      type: "snippet",
      detail: "snippet",
    }),
    snippetCompletion("for ${item} in ${list}; do\n  ${}\ndone", {
      label: "for loop",
      type: "snippet",
      detail: "snippet",
    }),
  ],

  sql: [
    ...kw([
      "SELECT", "DISTINCT", "FROM", "WHERE", "AND", "OR", "NOT", "IN", "EXISTS",
      "BETWEEN", "LIKE", "ILIKE", "IS NULL", "IS NOT NULL", "ORDER BY", "GROUP BY",
      "HAVING", "LIMIT", "OFFSET", "JOIN", "LEFT JOIN", "RIGHT JOIN", "INNER JOIN",
      "FULL JOIN", "CROSS JOIN", "ON", "USING", "UNION", "UNION ALL",
      "INSERT INTO", "VALUES", "UPDATE", "SET", "DELETE FROM", "RETURNING",
      "ON CONFLICT", "DO NOTHING", "DO UPDATE SET",
      "CREATE TABLE", "ALTER TABLE", "DROP TABLE", "CREATE INDEX",
      "PRIMARY KEY", "FOREIGN KEY", "REFERENCES", "NOT NULL", "UNIQUE",
      "DEFAULT", "CHECK", "CASCADE", "WITH", "RECURSIVE", "AS",
      "CASE", "WHEN", "THEN", "ELSE", "END",
      "COALESCE", "NULLIF", "COUNT", "SUM", "AVG", "MIN", "MAX",
      "BEGIN", "COMMIT", "ROLLBACK", "EXPLAIN ANALYZE",
    ], "keyword"),
  ],

  yaml: kw(["true", "false", "null"], "constant"),
  json: kw(["true", "false", "null"], "constant"),
  toml: kw(["true", "false"], "constant"),
  ini: kw(["true", "false", "yes", "no", "on", "off"], "constant"),

  markdown: [
    snippetCompletion("```${lang}\n${}\n```", {
      label: "code block",
      type: "snippet",
      detail: "markdown",
    }),
    snippetCompletion("| ${Column 1} | ${Column 2} |\n| --- | --- |\n| ${Value 1} | ${Value 2} |", {
      label: "table",
      type: "snippet",
      detail: "markdown",
    }),
    snippetCompletion("- [ ] ${task}", {
      label: "task",
      type: "snippet",
      detail: "checklist",
    }),
    snippetCompletion("[${label}](${https://})", {
      label: "link",
      type: "snippet",
      detail: "markdown",
    }),
    snippetCompletion("> [!NOTE]\n> ${}", {
      label: "note callout",
      type: "snippet",
      detail: "markdown",
    }),
  ],
};

const DOC_SCAN_WINDOW = 64 * 1024;
const DOC_WORD_LIMIT = 350;
const DOC_WORD_RE = /[A-Za-z_][A-Za-z0-9_.-]{2,48}/g;
const LINE_COMMENT_RE = /^\s*(?:#|\/\/|--|;)/;

function isInLineComment(context, token) {
  if (token === "json" || token === "xml" || token === "markdown") return false;
  const line = context.state.doc.lineAt(context.pos);
  const before = line.text.slice(0, context.pos - line.from);
  if (LINE_COMMENT_RE.test(before)) return true;
  // Inline `#` comments in yaml/toml/sh/nginx/dockerfile/ini.
  if (token !== "sql" && /\s#/.test(before)) return true;
  if (token === "sql" && /\s--/.test(before)) return true;
  return false;
}

function collectDocumentWords(doc, from, to) {
  const start = Math.max(0, from - DOC_SCAN_WINDOW);
  const end = Math.min(doc.length, to + DOC_SCAN_WINDOW);
  const text = doc.sliceString(start, end);
  const activeStart = from - start;
  const activeEnd = to - start;
  const seen = new Set();
  const options = [];
  DOC_WORD_RE.lastIndex = 0;
  let match;
  while ((match = DOC_WORD_RE.exec(text)) !== null) {
    const wordStart = match.index;
    const wordEnd = wordStart + match[0].length;
    if (wordStart <= activeEnd && wordEnd >= activeStart) continue;
    const word = match[0];
    if (seen.has(word)) continue;
    seen.add(word);
    options.push({ label: word, type: "text", boost: -2 });
    if (options.length >= DOC_WORD_LIMIT) break;
  }
  return options;
}

export function isStructuredToken(token) {
  return STRUCTURED_TOKENS.has(token);
}

// Builds a single CodeMirror CompletionSource bound to a getter that returns
// the editor's active format token (e.g. "nginx", "yaml", "markdown", "").
export function createCompletionSource(getToken) {
  return (context) => {
    const token = getToken() || "";
    const structured = isStructuredToken(token);

    // Stay out of the way when typing prose, logs, diffs, or markdown unless
    // the user explicitly presses Ctrl+Space.
    if (!context.explicit) {
      if (!structured) return null;
      if (isInLineComment(context, token)) return null;
    }

    const word = context.matchBefore(/[A-Za-z_][A-Za-z0-9_.-]*/);
    if (!word) {
      if (!context.explicit) return null;
    } else if (!context.explicit && word.to - word.from < 2) {
      return null;
    }

    const from = word ? word.from : context.pos;
    const to = word ? word.to : context.pos;
    const prefix = word ? word.text : "";
    const lowerPrefix = prefix.toLowerCase();

    const langItems = LANGUAGE_ITEMS[token] || [];
    const docItems = collectDocumentWords(context.state.doc, from, to);

    // Deduplicate case-sensitively while letting language items take priority.
    const seen = new Set();
    const options = [];
    for (const item of langItems) {
      if (seen.has(item.label)) continue;
      seen.add(item.label);
      options.push(item);
    }
    for (const item of docItems) {
      if (seen.has(item.label)) continue;
      seen.add(item.label);
      options.push(item);
    }

    if (options.length === 0) return null;

    // When auto-triggered while typing, avoid showing a popup whose only match
    // is the exact word already typed (prevents hijacking Enter at end of word).
    if (!context.explicit && lowerPrefix) {
      let hasUseful = false;
      for (const item of options) {
        const lower = item.label.toLowerCase();
        if (lower.startsWith(lowerPrefix) && lower !== lowerPrefix) {
          hasUseful = true;
          break;
        }
      }
      if (!hasUseful) return null;
    }

    return {
      from,
      options,
      validFor: /^[A-Za-z_][A-Za-z0-9_.-]*$/,
    };
  };
}
