// Markdown parsing and formatting helpers for Menagerie's documentation
// generator and validator. Uses the yaml package installed under web/.
import { createRequire } from "node:module";

const require = createRequire(new URL("../../web/package.json", import.meta.url));
const { parse: parseYaml } = require("yaml");

/** Splits YAML front matter from a Markdown document. */
export function splitFrontMatter(text) {
  const match = /^---\r?\n([\s\S]*?)\r?\n---(?:\r?\n|$)/.exec(text);
  if (!match) return { data: null, body: text, bodyLine: 1 };
  const data = parseYaml(match[1]);
  const body = text.slice(match[0].length);
  const bodyLine = match[0].split(/\r?\n/).length;
  return { data: data && typeof data === "object" ? data : null, body, bodyLine };
}

/** Replaces fenced code blocks with blank lines while preserving line count. */
function withoutFencedCode(body) {
  const lines = body.split("\n");
  const out = [];
  let fence = null;
  for (const line of lines) {
    const trimmed = line.trimStart();
    if (fence) {
      out.push("");
      if (trimmed.startsWith(fence) && trimmed.replace(new RegExp(`^${fence[0]}+`), "").trim() === "") {
        fence = null;
      }
      continue;
    }
    const open = /^(`{3,}|~{3,})/.exec(trimmed);
    if (open) {
      fence = open[1];
      out.push("");
      continue;
    }
    out.push(line);
  }
  return out.join("\n");
}

/** Replaces fenced code blocks and inline code spans with blanks while preserving line count. */
export function withoutCode(body) {
  return withoutFencedCode(body)
    .split("\n")
    .map((line) => line.replace(/(`+)([^`]|(?!(?<!`)\1(?!`))`)*?\1/g, (m) => " ".repeat(m.length)))
    .join("\n");
}

/** GitHub-style heading slug for a heading text string. */
export function slugify(text) {
  const plain = text
    .replace(/!\[([^\]]*)\]\([^)]*\)/g, "$1")
    .replace(/\[([^\]]*)\]\([^)]*\)/g, "$1")
    .replace(/`([^`]*)`/g, "$1")
    .replace(/[*_~]/g, "")
    .trim()
    .toLowerCase();
  return plain
    .replace(/[^\p{L}\p{M}\p{N}\p{Pc} -]/gu, "")
    .replace(/ /g, "-");
}

/** Returns the set of heading anchors present in a Markdown body. */
export function anchors(body) {
  const seen = new Map();
  const result = new Set();
  const cleaned = withoutFencedCode(body);
  for (const line of cleaned.split("\n")) {
    const match = /^\s{0,3}(#{1,6})\s+(.+?)\s*#*\s*$/.exec(line);
    if (!match) continue;
    const base = slugify(match[2]);
    if (!base) continue;
    const count = seen.get(base) ?? 0;
    seen.set(base, count + 1);
    result.add(count === 0 ? base : `${base}-${count}`);
  }
  return result;
}

/** Extracts inline links, images, autolinks, bare URLs, and reference link definitions outside code blocks. */
export function links(body, bodyLine = 1) {
  const found = [];
  const cleaned = withoutCode(body).split("\n");
  const inlinePattern = /(!)?\[(?:[^\]\\]|\\.)*\]\(\s*(?:<([^>\n]+)>|([^)\s]+))(?:\s+(?:"[^"]*"|'[^']*'))?\s*\)/g;
  const refPattern = /^\s{0,3}\[[^\]]+\]:\s*(?:<([^>\n]+)>|(\S+))/;
  const autolinkPattern = /<(https?:\/\/[^>\s]+)>/g;
  const bareUrlPattern = /https?:\/\/[^\s<>()]+/g;
  cleaned.forEach((line, index) => {
    const lineNo = bodyLine + index;
    const refMatch = refPattern.exec(line);
    if (refMatch) {
      found.push({ target: refMatch[1] ?? refMatch[2], image: false, line: lineNo });
      return;
    }
    const seenTargets = new Set();
    inlinePattern.lastIndex = 0;
    let match;
    let remainder = line;
    while ((match = inlinePattern.exec(line)) !== null) {
      const target = match[2] ?? match[3];
      found.push({
        target,
        image: Boolean(match[1]),
        line: lineNo,
      });
      seenTargets.add(target);
      remainder = remainder.replace(match[0], " ".repeat(match[0].length));
    }
    autolinkPattern.lastIndex = 0;
    while ((match = autolinkPattern.exec(remainder)) !== null) {
      const target = match[1];
      found.push({ target, image: false, line: lineNo });
      seenTargets.add(target);
      remainder = remainder.replace(match[0], " ".repeat(match[0].length));
    }
    bareUrlPattern.lastIndex = 0;
    while ((match = bareUrlPattern.exec(remainder)) !== null) {
      const target = match[0].replace(/[.,;:!?]+$/, "");
      if (!seenTargets.has(target)) {
        found.push({ target, image: false, line: lineNo });
      }
    }
  });
  return found;
}

export function code(value) {
  const text = String(value);
  if (!text.includes("`")) return `\`${text}\``;
  return `\`\` ${text} \`\``;
}

export function prose(value) {
  return String(value ?? "").replace(/\s+/g, " ").trim();
}

export function cell(value) {
  return prose(value)
    .replace(/(?<![`(<])(https?:\/\/[^\s,)>`]+?)(?=[.,;:]?(?:\s|$))/g, "`$1`")
    .replaceAll("|", "\\|");
}

export function table(headers, rows) {
  const head = `| ${headers.join(" | ")} |`;
  const sep = `| ${headers.map(() => "---").join(" | ")} |`;
  const body = rows.map((row) => `| ${row.join(" | ")} |`);
  return [head, sep, ...body].join("\n");
}

export function fence(language, content) {
  return [`\`\`\`${language}`, String(content).trimEnd(), "```"].join("\n");
}
