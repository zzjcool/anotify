#!/usr/bin/env node
import { readFileSync, writeFileSync, existsSync, readdirSync, unlinkSync } from "node:fs";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const root = join(dirname(fileURLToPath(import.meta.url)), "..");
const playbookDir = join(root, "examples/playbooks/issue-fix");
const capsDir = join(playbookDir, "capabilities");
const tmplPath = join(playbookDir, "templates/implement.yaml.tmpl");

const check = process.argv.includes("--check");
const cfg = JSON.parse(readFileSync(join(root, ".anotify/modules.json"), "utf8"));
const tmpl = readFileSync(tmplPath, "utf8");

const blockBetween = (text, startKey, endKey, lines) => {
  const i = text.indexOf(startKey);
  const j = endKey === null ? -1 : text.indexOf(endKey, i + startKey.length);
  if (i < 0) throw new Error(`找不到锚点键：${startKey}`);
  const head = text.slice(0, i + startKey.length);
  const tail = endKey === null ? "" : text.slice(j);
  return head + "\n" + lines.join("\n") + "\n" + tail;
};

const render = (m) => {
  const cross = m.area === "cross";
  const agents = cross ? "''" : `'${m.agents}'`;
  return tmpl
    .replaceAll("__AREA__", m.area)
    .replaceAll("@@AGENTS@@", agents);
};

const nameOf = (m) => `implement-${m.area}.yaml`;

const desired = new Map(cfg.modules.map((m) => [join(capsDir, nameOf(m)), render(m)]));

const problems = [];
const writes = [];

for (const [path, body] of desired) {
  const cur = existsSync(path) ? readFileSync(path, "utf8") : null;
  if (cur !== body) {
    if (check) problems.push(`与模板/清单不一致：${path.slice(root.length + 1)}`);
    else writes.push([path, body]);
  }
}

for (const f of existsSync(capsDir) ? readdirSync(capsDir) : []) {
  if (!/^implement-.*\.yaml$/.test(f)) continue;
  const path = join(capsDir, f);
  if (!desired.has(path)) {
    if (check) problems.push(`模块已不在清单里，生成物残留：capabilities/${f}`);
    else writes.push([path, null]);
  }
}

const handwritten = [
	"triage",
	"review",
	"fix",
	"record",
	"merge",
	"nightly-check",
	"nightly-fix",
	"nightly-review",
	"nightly-record",
	"release-prepare",
	"release-fix",
	"release-review",
	"release-record",
].map((n) => `capabilities/${n}.yaml`);
const names = [...handwritten, ...cfg.modules.map((m) => `capabilities/${nameOf(m)}`).sort()];
const targets = [
  "    - '{{values.project}}-record'",
  "    - '{{values.project}}-fix'",
  ...cfg.modules.map((m) => `    - '{{values.project}}-implement-${m.area}'`).sort(),
];

const pbPath = join(playbookDir, "playbook.yaml");
const pb = readFileSync(pbPath, "utf8");
const pbNext = blockBetween(pb, "  capabilities:", "  sources:", names.map((n) => `    - ${n}`));
if (pbNext !== pb) {
  if (check) problems.push("playbook.yaml 的 capabilities 列表与清单不一致");
  else writes.push([pbPath, pbNext]);
}

const triagePath = join(capsDir, "triage.yaml");
const triage = readFileSync(triagePath, "utf8");
const triageNext = blockBetween(triage, "  next:", "  requires:", targets);
if (triageNext !== triage) {
  if (check) problems.push("triage.yaml 的 next 列表与清单不一致");
  else writes.push([triagePath, triageNext]);
}

if (check) {
  if (problems.length) {
    console.error(`❌ 模块能力与 .anotify/modules.json 漂移（${problems.length} 处）：`);
    for (const p of problems) console.error(`   · ${p}`);
    console.error("   修法：node scripts/gen-module-capabilities.mjs");
    process.exit(1);
  }
  console.log(`✅ 模块能力与 .anotify/modules.json 一致（${cfg.modules.length} 个模块）`);
  process.exit(0);
}

for (const [path, body] of writes) {
  if (body === null) {
    unlinkSync(path);
    console.log(`删 ${path.slice(root.length + 1)}`);
  } else {
    writeFileSync(path, body);
    console.log(`写 ${path.slice(root.length + 1)}`);
  }
}
if (!writes.length) console.log("已是最新，无需改动");
