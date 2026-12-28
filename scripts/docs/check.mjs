#!/usr/bin/env node
// Verifies Menagerie's published user documentation against the user
// documentation standard and wyrd.foo publishing contract:
//   1. Canonical specification layout (no docs/specifications/assets/, flat
//      definitions paired with immediate <slug>.yml design docs).
//   2. Generated reference freshness and exact copy parity under docs/user/reference/.
//   3. Valid downloadable examples in docs/user/examples/ against canonical schemas.
//   4. Page front matter, unique slugs, heading order.
//   5. Navigation structure (Users / Developers -> Tutorials / How-to guides /
//      Explanation / References), one home per page, no empty sections or groups.
//   6. Relative links, fragments, images, downloads, and design-doc link ban
//      (both relative escapes and full GitHub/raw URLs into docs/ outside docs/user/).
//   7. Per-listed-asset usage check: every asset in docs/user/docs.yml is linked
//      by relative path from an owning menagerie page or named by a product field,
//      and every published example, definition copy, and capture output is listed.
//
// Usage: node scripts/docs/check.mjs [--root <repo-root>]
import { execFileSync } from "node:child_process";
import { createRequire } from "node:module";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { join, posix, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import {
  DEFINITIONS,
  filesUnder,
  generateReference,
  REFERENCE_DIR,
  ROOT,
  SPECIFICATIONS_DIR,
  USER_DIR,
} from "./generate.mjs";
import { anchors, links, splitFrontMatter, withoutCode } from "./markdown.mjs";

const require = createRequire(new URL("../../web/package.json", import.meta.url));
const { parse: parseYaml } = require("yaml");
const { Ajv2020 } = require("ajv/dist/2020.js");
const addFormats = require("ajv-formats");

const PRODUCT = "menagerie";
const SECTIONS = ["Users", "Developers"];
const GROUPS = ["Tutorials", "How-to guides", "Explanation", "References"];
const FRONT_MATTER_KEYS = new Set(["title", "product", "order", "install", "relationships"]);
const RESERVED_SLUGS = new Set(["changelog", "index"]);

const DESIGN_URLS = [
  /^https?:\/\/(?:www\.)?github\.(?:com|dev)\/wyrd-company\/menagerie\/(?:blob|tree|raw|blame|edit)\/.+?\/docs\/(?!user\/)/i,
  /^https?:\/\/raw\.githubusercontent\.com\/wyrd-company\/menagerie\/.+?\/docs\/(?!user\/)/i,
];

const EXAMPLES = {
  "examples/compose.yml": { kind: "compose", format: "yaml" },
  "examples/config.yml": { kind: "schema", schema: "configuration", format: "yaml" },
  "examples/controller/compose.yml": { kind: "compose", format: "yaml" },
  "examples/controller/config.yml": { kind: "schema", schema: "configuration", format: "yaml" },
  "examples/agent/compose.yml": { kind: "compose", format: "yaml" },
  "examples/agent/config.yml": { kind: "schema", schema: "configuration", format: "yaml" },
  "examples/provisioning-declaration.json": { kind: "schema", schema: "provisioningDeclaration", format: "json" },
  "examples/start-job.json": { kind: "openapi", spec: "workspaceApi", schemaName: "JobRequest", format: "json" },
  "examples/register-backup-repository.json": {
    kind: "openapi",
    spec: "workspaceApi",
    schemaName: "BackupRepositoryRegistration",
    format: "json",
  },
  "examples/workspace-commit-request.json": {
    kind: "openapi",
    spec: "workspaceSocket",
    schemaName: "CommitRequest",
    format: "json",
  },
  "examples/api-client.mjs": { kind: "script", test: "web/test/contract/docs-examples.test.ts" },
};

function pointer(schemaId, ...parts) {
  return `${schemaId}#/${parts.map((p) => p.replaceAll("~", "~0").replaceAll("/", "~1")).join("/")}`;
}

function checkSpecifications(root, fail) {
  const specDir = join(root, SPECIFICATIONS_DIR);
  if (existsSync(join(specDir, "assets"))) {
    fail("specifications", `${SPECIFICATIONS_DIR}/assets`, "assets bucket must not exist; place flat definitions beside <slug>.yml");
  }
  const entries = readdirSync(specDir, { withFileTypes: true });
  const designSlugs = new Set();
  for (const entry of entries) {
    if (!entry.isFile()) continue;
    // Design documents are immediate <slug>.yml files with no further dot.
    const match = /^([^.]+)\.yml$/.exec(entry.name);
    if (match) designSlugs.add(match[1]);
  }
  for (const entry of entries) {
    if (!entry.isFile()) continue;
    if (/^[^.]+\.yml$/.test(entry.name)) continue;
    const slug = entry.name.split(".")[0];
    if (!designSlugs.has(slug)) {
      fail("specifications", `${SPECIFICATIONS_DIR}/${entry.name}`, `flat definition has no companion design document ${SPECIFICATIONS_DIR}/${slug}.yml`);
    }
  }
}

function checkReference(root, fail) {
  let generated;
  try {
    generated = generateReference(root);
  } catch (error) {
    fail("reference", REFERENCE_DIR, `generation failed: ${error.message}`);
    return 0;
  }
  const committed = new Set(filesUnder(join(root, REFERENCE_DIR)));
  for (const [relPath, expectedBytes] of generated) {
    const where = `${REFERENCE_DIR}/${relPath}`;
    if (!committed.has(relPath)) {
      fail("reference", where, "is missing: run `task docs:reference`");
      continue;
    }
    const actualBytes = new Uint8Array(readFileSync(join(root, REFERENCE_DIR, relPath)));
    if (Buffer.compare(Buffer.from(actualBytes), Buffer.from(expectedBytes)) !== 0) {
      fail("reference", where, "differs from canonical definition: run `task docs:reference`");
    }
  }
  for (const relPath of committed) {
    if (!generated.has(relPath)) {
      fail("reference", `${REFERENCE_DIR}/${relPath}`, "is obsolete or ungenerated: remove it or run `task docs:reference`");
    }
  }
  return generated.size;
}

function compileValidators(root) {
  const ajv = new Ajv2020({ strict: false, allErrors: true });
  addFormats(ajv);
  const configSchema = JSON.parse(readFileSync(join(root, SPECIFICATIONS_DIR, DEFINITIONS.configuration), "utf8"));
  const provSchema = JSON.parse(readFileSync(join(root, SPECIFICATIONS_DIR, DEFINITIONS.provisioningDeclaration), "utf8"));
  const workspaceApi = parseYaml(readFileSync(join(root, SPECIFICATIONS_DIR, DEFINITIONS.workspaceApi), "utf8"));
  const workspaceSocket = parseYaml(readFileSync(join(root, SPECIFICATIONS_DIR, DEFINITIONS.workspaceSocket), "utf8"));
  ajv.addSchema(configSchema, "configuration");
  ajv.addSchema(provSchema, "provisioningDeclaration");
  ajv.addSchema(workspaceApi, "workspaceApi");
  ajv.addSchema(workspaceSocket, "workspaceSocket");
  return ajv;
}

function checkExamples(root, fail) {
  let ajv;
  try {
    ajv = compileValidators(root);
  } catch (error) {
    fail("definitions", SPECIFICATIONS_DIR, `failed to compile specifications: ${error.message}`);
    return 0;
  }
  const exampleFiles = filesUnder(join(root, USER_DIR, "examples")).map((f) => `examples/${f}`);
  for (const relPath of exampleFiles) {
    const where = `${USER_DIR}/${relPath}`;
    const spec = EXAMPLES[relPath];
    if (!spec) {
      fail("examples", where, "is not declared in scripts/docs/check.mjs EXAMPLES");
      continue;
    }
    const fullPath = join(root, USER_DIR, relPath);
    if (spec.kind === "script") {
      try {
        execFileSync(process.execPath, ["--check", fullPath], { stdio: "pipe" });
      } catch (error) {
        fail("examples", where, `script syntax check failed: ${error.stderr?.toString().trim() || error.message}`);
      }
      if (!existsSync(join(root, spec.test))) {
        fail("examples", where, `references missing contract test ${spec.test}`);
      }
      continue;
    }
    const raw = readFileSync(fullPath, "utf8");
    let value;
    try {
      value = spec.format === "yaml" ? parseYaml(raw) : JSON.parse(raw);
    } catch (error) {
      fail("examples", where, `invalid ${spec.format.toUpperCase()}: ${error.message}`);
      continue;
    }
    if (spec.kind === "compose") {
      const image = value?.services?.menagerie?.image;
      if (typeof image !== "string" || !image.includes("ghcr.io/wyrd-company/menagerie:")) {
        fail("examples", where, "must define services.menagerie.image for ghcr.io/wyrd-company/menagerie");
      }
      continue;
    }
    const ref = spec.kind === "schema"
      ? spec.schema
      : pointer(spec.spec, "components", "schemas", spec.schemaName);
    const validate = ajv.getSchema(ref) ?? ajv.compile({ $ref: ref });
    if (!validate(value)) {
      const msg = (validate.errors ?? []).map((e) => `${e.instancePath || "/"} ${e.message}`).join("; ");
      fail("examples", where, `does not validate against ${ref}: ${msg}`);
    }
  }
  for (const declared of Object.keys(EXAMPLES)) {
    if (!exampleFiles.includes(declared)) {
      fail("examples", `${USER_DIR}/${declared}`, "is declared in EXAMPLES but missing");
    }
  }
  return exampleFiles.length;
}

function readDocs(root, fail) {
  const docsYmlPath = join(root, USER_DIR, "docs.yml");
  let docsFile;
  try {
    docsFile = parseYaml(readFileSync(docsYmlPath, "utf8"));
  } catch (error) {
    fail("docs.yml", `${USER_DIR}/docs.yml`, `cannot be parsed: ${error.message}`);
    return null;
  }
  const files = filesUnder(join(root, USER_DIR));
  const pages = new Map();
  for (const file of files.filter((f) => f.endsWith(".md") && f !== "CHANGELOG.md")) {
    const text = readFileSync(join(root, USER_DIR, file), "utf8");
    const { data, body, bodyLine } = splitFrontMatter(text);
    pages.set(file, {
      file,
      slug: posix.basename(file, ".md"),
      data,
      body,
      bodyLine,
      anchors: anchors(body),
    });
  }
  const assets = Array.isArray(docsFile?.assets) ? docsFile.assets : [];
  return { docsFile, pages, files, assets };
}

function checkPages(docs, fail) {
  const slugs = new Map();
  for (const page of docs.pages.values()) {
    const where = `${USER_DIR}/${page.file}`;
    if (!page.data) {
      fail("pages", where, "has no YAML front matter");
      continue;
    }
    for (const key of Object.keys(page.data)) {
      if (!FRONT_MATTER_KEYS.has(key)) fail("pages", where, `front matter has unknown key ${key}`);
    }
    if (typeof page.data.title !== "string" || !page.data.title.trim()) {
      fail("pages", where, "front matter is missing a non-empty title");
    }
    if (page.data.product !== PRODUCT) {
      fail("pages", where, `front matter product is ${JSON.stringify(page.data.product)}, expected ${PRODUCT}`);
    }
    if (RESERVED_SLUGS.has(page.slug.toLowerCase())) {
      fail("pages", where, `uses reserved slug ${page.slug}`);
    }
    if (slugs.has(page.slug)) {
      fail("pages", where, `duplicates slug ${page.slug} from ${slugs.get(page.slug)}`);
    }
    slugs.set(page.slug, where);

    let level = 1;
    const lines = withoutCode(page.body).split("\n");
    lines.forEach((line, index) => {
      const heading = /^\s{0,3}(#{1,6})\s/.exec(line);
      if (!heading) return;
      const next = heading[1].length;
      const at = `${where}:${page.bodyLine + index}`;
      if (next === 1) {
        fail("pages", at, "contains a level-1 heading; front matter title supplies the only H1");
      } else if (next > level + 1) {
        fail("pages", at, `heading skips from level ${level} to ${next}`);
      }
      level = next;
    });
  }
}

function checkNav(docs, fail) {
  const where = `${USER_DIR}/docs.yml products.${PRODUCT}.nav`;
  const nav = docs.docsFile?.products?.[PRODUCT]?.nav;
  if (!Array.isArray(nav) || nav.length === 0) {
    fail("nav", where, "is missing or empty");
    return;
  }
  const bySlug = new Map([...docs.pages.values()].map((p) => [p.slug, p]));
  const homes = new Map();
  let lastSection = -1;
  for (const section of nav) {
    const sectionIndex = SECTIONS.indexOf(section?.section);
    if (sectionIndex === -1) {
      fail("nav", where, `section ${JSON.stringify(section?.section)} is not one of ${SECTIONS.join(", ")}`);
    } else if (sectionIndex <= lastSection) {
      fail("nav", where, `section ${section.section} is out of order or repeated`);
    }
    lastSection = Math.max(lastSection, sectionIndex);
    const groups = Array.isArray(section?.groups) ? section.groups : [];
    if (groups.length === 0) {
      fail("nav", where, `section ${section?.section} has no groups`);
      continue;
    }
    let lastGroup = -1;
    for (const group of groups) {
      const groupIndex = GROUPS.indexOf(group?.group);
      const label = `${section?.section} > ${group?.group}`;
      if (groupIndex === -1) {
        fail("nav", where, `group ${label} is not one of ${GROUPS.join(", ")}`);
      } else if (groupIndex <= lastGroup) {
        fail("nav", where, `group ${label} is out of order or repeated`);
      }
      lastGroup = Math.max(lastGroup, groupIndex);
      const pages = Array.isArray(group?.pages) ? group.pages : [];
      if (pages.length === 0) {
        fail("nav", where, `group ${label} has no pages`);
        continue;
      }
      for (const slug of pages) {
        if (!bySlug.has(slug)) {
          fail("nav", where, `${label} lists ${slug}, which matches no page under ${USER_DIR}`);
        }
        homes.set(slug, [...(homes.get(slug) ?? []), label]);
      }
    }
  }
  for (const [slug, places] of homes) {
    if (places.length > 1) fail("nav", where, `${slug} appears in multiple places: ${places.join("; ")}`);
  }
  for (const page of docs.pages.values()) {
    if (!homes.has(page.slug)) fail("nav", `${USER_DIR}/${page.file}`, "is not listed in nav");
  }
}

function resolveLink(fromFile, target) {
  const cut = target.search(/[?#]/);
  const written = cut === -1 ? target : target.slice(0, cut);
  const hash = target.indexOf("#");
  const fragment = hash === -1 ? "" : target.slice(hash + 1);
  if (written === "") return { path: fromFile, fragment };
  let decoded = written;
  try {
    decoded = written.split("/").map(decodeURIComponent).join("/");
  } catch {
    // Keep original if percent decoding fails.
  }
  const normalized = posix.normalize(posix.join(posix.dirname(fromFile), decoded));
  if (normalized === ".." || normalized.startsWith("../")) {
    return { path: null, fragment };
  }
  return { path: normalized, fragment };
}

function checkLinks(docs, fail) {
  const usedAssets = new Map();
  const listed = new Set(docs.assets);
  const files = new Set(docs.files);

  for (const page of docs.pages.values()) {
    for (const link of links(page.body, page.bodyLine)) {
      const where = `${USER_DIR}/${page.file}:${link.line}`;
      const target = link.target;
      if (DESIGN_URLS.some((pattern) => pattern.test(target))) {
        fail("links", where, `links into a private design document: ${target}`);
        continue;
      }
      if (/^[a-z][a-z0-9+.-]*:/i.test(target) || target.startsWith("//")) continue;
      if (target.startsWith("/")) {
        fail("links", where, `uses a site-absolute path ${target}; use a relative file link`);
        continue;
      }
      const { path, fragment } = resolveLink(page.file, target);
      if (path === null) {
        const resolved = posix.normalize(posix.join(USER_DIR, posix.dirname(page.file), target.replace(/[?#].*$/, "")));
        const reason = resolved.startsWith("docs/")
          ? `links into a private design document: ${target}`
          : `escapes ${USER_DIR}: ${target}`;
        fail("links", where, reason);
        continue;
      }
      if (path.endsWith(".md")) {
        if (path === "CHANGELOG.md" && files.has(path)) continue;
        const targetPage = docs.pages.get(path);
        if (!targetPage) {
          fail("links", where, `target page does not exist: ${target}`);
          continue;
        }
        if (fragment && !targetPage.anchors.has(fragment)) {
          fail("links", where, `fragment #${fragment} does not match any heading in ${path}`);
        }
        continue;
      }
      if (!/\.[^/]+$/.test(path)) {
        fail("links", where, `missing file extension on relative link ${target}`);
        continue;
      }
      if (!files.has(path)) {
        fail("links", where, `${link.image ? "image" : "download"} does not exist: ${target}`);
        continue;
      }
      if (!listed.has(path)) {
        fail("links", where, `${link.image ? "image" : "download"} ${path} is not listed in docs.yml assets`);
        continue;
      }
      // Verify the exact path relative to this owning page occurs in the page link.
      const expectedRelative = posix.relative(posix.dirname(page.file), path);
      const writtenPath = target.replace(/[?#].*$/, "");
      if (writtenPath !== expectedRelative && `./${expectedRelative}` !== writtenPath) {
        fail("links", where, `link ${writtenPath} should use canonical relative path ${expectedRelative}`);
      }
      const pagesUsing = usedAssets.get(path) ?? new Set();
      pagesUsing.add(page.file);
      usedAssets.set(path, pagesUsing);
    }
  }
  return usedAssets;
}

function productFieldAssets(product) {
  const named = new Set();
  if (!product) return named;
  for (const field of ["logo", "logo-dark", "favicon", "social-image"]) {
    if (typeof product[field] === "string") named.add(product[field]);
  }
  for (const item of product.media ?? []) {
    if (typeof item?.src === "string") named.add(item.src);
  }
  return named;
}

function recordScriptOutputs(root) {
  const outputs = new Map();
  for (const script of ["docs/demo/record.sh", "docs/demo/record-hosts.sh"]) {
    const recordPath = join(root, script);
    if (!existsSync(recordPath)) continue;
    const text = readFileSync(recordPath, "utf8");
    for (const match of text.matchAll(/docs\/user\/(assets\/[A-Za-z0-9._-]+\.(?:gif|png|webp|svg))/g)) {
      outputs.set(match[1], script);
    }
    const forMatch = /for shot in ([^;]+);/.exec(text);
    if (forMatch) {
      for (const shot of forMatch[1].trim().split(/\s+/)) {
        outputs.set(`assets/${shot}.png`, script);
      }
    }
  }
  return outputs;
}

function checkAssets(root, docs, usedAssets, fail) {
  const where = `${USER_DIR}/docs.yml assets`;
  const listed = new Set();
  const named = productFieldAssets(docs.docsFile?.products?.[PRODUCT]);

  for (const asset of docs.assets) {
    if (listed.has(asset)) fail("assets", where, `lists ${asset} more than once`);
    listed.add(asset);
    if (!docs.files.includes(asset)) {
      fail("assets", where, `lists ${asset}, which does not exist under ${USER_DIR}`);
      continue;
    }
    if (asset.endsWith(".md")) {
      fail("assets", where, `lists Markdown page ${asset}; pages belong in nav`);
    }
    if (!named.has(asset) && !usedAssets.has(asset)) {
      fail(
        "assets",
        where,
        `lists ${asset}, but no ${PRODUCT} page links to its relative path and no product field names it`,
      );
    }
  }
  for (const fieldAsset of named) {
    if (!listed.has(fieldAsset)) {
      fail("assets", where, `product field names ${fieldAsset}, which is missing from assets`);
    }
  }

  const mustList = [
    ...filesUnder(join(root, USER_DIR, "examples")).map((f) => `examples/${f}`),
    ...filesUnder(join(root, REFERENCE_DIR))
      .filter((f) => !f.endsWith(".md"))
      .map((f) => `reference/${f}`),
  ];
  for (const file of mustList) {
    if (!listed.has(file)) {
      fail("assets", `${USER_DIR}/${file}`, "must be listed in docs/user/docs.yml assets to publish");
    }
  }

  const captures = recordScriptOutputs(root);
  for (const [asset, script] of captures) {
    if (!docs.files.includes(asset)) {
      fail("captures", script, `produces ${USER_DIR}/${asset}, which is missing`);
    } else if (!listed.has(asset)) {
      fail("captures", script, `produces ${asset}, which is missing from docs/user/docs.yml assets`);
    }
  }
  return captures.size;
}

export function checkDocumentation(root = ROOT) {
  const failures = [];
  const fail = (check, where, message) => failures.push({ check, where, message });
  const counts = {};

  checkSpecifications(root, fail);
  counts.reference = checkReference(root, fail);
  counts.examples = checkExamples(root, fail);
  const docs = readDocs(root, fail);
  if (docs) {
    checkPages(docs, fail);
    checkNav(docs, fail);
    const usedAssets = checkLinks(docs, fail);
    counts.captures = checkAssets(root, docs, usedAssets, fail);
    counts.pages = docs.pages.size;
    counts.assets = docs.assets.length;
  }
  return { failures, counts };
}

const isMain = process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  const rootArg = process.argv.includes("--root")
    ? resolve(process.argv[process.argv.indexOf("--root") + 1])
    : ROOT;
  const { failures, counts } = checkDocumentation(rootArg);
  for (const f of failures) {
    process.stderr.write(`docs:check: ${f.check}: ${f.where}: ${f.message}\n`);
  }
  if (failures.length > 0) {
    process.stderr.write(`docs:check: FAILED with ${failures.length} finding${failures.length === 1 ? "" : "s"}\n`);
    process.exit(1);
  }
  process.stdout.write(
    `docs:check: passed (${counts.pages} pages, ${counts.reference} generated reference files, ` +
      `${counts.examples} examples, ${counts.assets} listed assets, ${counts.captures} captures)\n`,
  );
}
