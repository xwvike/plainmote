function encodingBOM(encoding) {
  return {
    "utf-8bom": [0xef, 0xbb, 0xbf],
    "utf-16le-bom": [0xff, 0xfe], "utf-16be-bom": [0xfe, 0xff],
    "utf-32le-bom": [0xff, 0xfe, 0x00, 0x00], "utf-32be-bom": [0x00, 0x00, 0xfe, 0xff],
  }[encoding] || [];
}

function decodeUTF32(bytes, bigEndian) {
  if (bytes.length % 4 !== 0) throw new TypeError("invalid UTF-32 byte length");
  const codePoints = [];
  for (let index = 0; index < bytes.length; index += 4) {
    const value = bigEndian
      ? ((bytes[index] * 0x1000000) + (bytes[index + 1] << 16) + (bytes[index + 2] << 8) + bytes[index + 3])
      : (bytes[index] + (bytes[index + 1] << 8) + (bytes[index + 2] << 16) + (bytes[index + 3] * 0x1000000));
    if (value > 0x10ffff || (value >= 0xd800 && value <= 0xdfff)) throw new TypeError("invalid UTF-32 code point");
    codePoints.push(value);
  }
  let decoded = "";
  for (let index = 0; index < codePoints.length; index += 4096) {
    decoded += String.fromCodePoint(...codePoints.slice(index, index + 4096));
  }
  return decoded;
}

export function decodeText(bytes, canonical, options) {
  const bom = encodingBOM(canonical);
  const content = bom.length > 0 && bom.every((value, index) => bytes[index] === value) ? bytes.subarray(bom.length) : bytes;
  if (canonical.startsWith("utf-32")) return decodeUTF32(content, canonical.includes("be"));
  const decoderName = {
    "utf-8bom": "utf-8",
    "utf-16le-bom": "utf-16le", "utf-16be-bom": "utf-16be",
    "mac-cyrillic": "x-mac-cyrillic", "shift-jis": "shift_jis",
  }[canonical] || canonical;
  return new TextDecoder(decoderName, options).decode(content);
}

const MD_EXTENSIONS = new Set(["md", "markdown", "mdx"]);

export function isMarkdownFile(filename, contentType) {
  const clean = String(filename || "").trim().toLowerCase();
  const dot = clean.lastIndexOf(".");
  if (dot > 0 && dot < clean.length - 1) {
    return MD_EXTENSIONS.has(clean.slice(dot + 1));
  }
  const mime = String(contentType || "").split(";", 1)[0].trim().toLowerCase();
  return mime === "text/markdown" || mime === "text/x-markdown";
}

export function sizeText(size) {
  if (size >= 1024 * 1024) return `${(size / (1024 * 1024)).toFixed(2)} MiB`;
  if (size >= 1024) return `${(size / 1024).toFixed(2)} KiB`;
  return `${size} B`;
}

// What a resource's bytes are, from its type: text goes in the editor.
export function textLike(type) {
  return /^text\//.test(type) || /(json|xml|yaml|toml|javascript|x-sh|sql|x-ndjson)/.test(type);
}
