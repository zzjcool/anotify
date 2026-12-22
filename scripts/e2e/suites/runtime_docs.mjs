#!/usr/bin/env node
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import http from "node:http";
import path from "node:path";
import { gunzipSync } from "node:zlib";

import YAML from "yaml";

import * as E from "../lib/envelopes.mjs";
import * as H from "../lib/harness.mjs";

const SUITE = "runtime_docs";
const SPEC_FILES = ["resource.yaml", "events.yaml", "agent.yaml", "ingress.yaml", "auth.yaml"];
const CACHE_CONTROL_ENTRY = "public, max-age=60";
const DOCS_HTML = "/docs" + ".html";

function rawRequest(base, target, { method = "GET", headers = {} } = {}) {
	return new Promise((resolve, reject) => {
		const req = http.request(new URL(target, base), { method, headers }, (res) => {
			const chunks = [];
			res.on("data", (chunk) => chunks.push(chunk));
			res.on("end", () => {
				const hdrs = {};
				for (const [key, value] of Object.entries(res.headers)) {
					hdrs[key.toLowerCase()] = Array.isArray(value) ? value.join(", ") : String(value ?? "");
				}
				resolve({ status: res.statusCode ?? 0, headers: hdrs, body: Buffer.concat(chunks) });
			});
		});
		req.setTimeout(10000, () => req.destroy(new Error(`HTTP timeout: ${method} ${target}`)));
		req.on("error", reject);
		req.end();
	});
}

function contentEtag(body, suffix = "") {
	const digest = createHash("sha256").update(body).digest("hex").slice(0, 16);
	return `"${digest}${suffix}"`;
}

function parseJsonBody(res, label) {
	try {
		return JSON.parse(res.body.toString("utf8"));
	} catch (err) {
		H.check(`${label} 正文是合法 JSON`, false, String(err && err.message ? err.message : err));
		return null;
	}
}

function checkAnotifyctlGuard() {
	console.log("--- 2. anotifyctl 手册/skill 静态守卫（对真二进制）---");
	const guard = path.join(H.ROOT_DIR, "scripts", "check-anotifyctl-skill.mjs");
	const self = spawnSync(process.execPath, [guard, "--self-test"], {
		cwd: H.ROOT_DIR,
		encoding: "utf8",
		timeout: 60000,
		maxBuffer: 8 << 20,
	});
	const selfOut = `${self.stdout || ""}${self.stderr || ""}`;
	H.eq("anotifyctl 手册/skill 守卫自测退出码 0", self.status, 0);
	const ratio = /自测：(\d+)\/(\d+) 通过/.exec(selfOut);
	H.check(
		"anotifyctl 守卫自测实际跑完红/绿用例（非空转）",
		!!ratio && Number(ratio[2]) >= 20 && ratio[1] === ratio[2],
		ratio ? ratio[0] : selfOut.slice(0, 300),
	);
	const main = spawnSync(process.execPath, [guard], {
		cwd: H.ROOT_DIR,
		encoding: "utf8",
		timeout: 90000,
		maxBuffer: 8 << 20,
	});
	const mainOut = `${main.stdout || ""}${main.stderr || ""}`;
	H.eq("anotifyctl 手册/skill 守卫对真二进制退出码 0", main.status, 0);
	H.check(
		"anotifyctl 手册/skill 守卫输出确认真二进制与 skill.md 同源",
		mainOut.includes("✅ anotifyctl CLI 一致") &&
			mainOut.includes("9.9.9-check+deadbee") &&
			mainOut.includes("skill 指南与二进制同源"),
		mainOut.slice(0, 400),
	);
}

async function checkHttpSurface(server) {
	console.log("--- 1. 运行时文档/版本端点（HTTP 200/缓存/与 api/ 同源）---");
	const base = server.base;
	const disk = new Map(SPEC_FILES.map((name) => [name, readFileSync(path.join(H.ROOT_DIR, "api", name))]));

	const specs = E.loadSpecs();
	H.eq("api/*.yaml 五份规范全部可解析", specs.problems.length, 0);
	const expectedOps = E.enumerateOps(specs.docs);
	H.check("api/*.yaml 解析出非空 operation 集合（下限 150）", expectedOps.length >= 150, `ops=${expectedOps.length}`);
	const revisions = [...specs.docs.values()].map((doc) => doc?.info?.version);
	H.check(
		"五份规范 info.version 一致且非空",
		revisions.length === SPEC_FILES.length && revisions.every((v) => typeof v === "string" && v.length > 0 && v === revisions[0]),
		JSON.stringify(revisions),
	);
	const apiRevision = revisions[0];

	const metaAPI = await rawRequest(base, "/v1/meta");
	H.eq("GET /v1/meta → 200", metaAPI.status, 200);
	H.check(
		"GET /v1/meta Content-Type 是 application/json",
		(metaAPI.headers["content-type"] || "").startsWith("application/json"),
		metaAPI.headers["content-type"],
	);
	H.eq("GET /v1/meta Cache-Control 是 no-store", metaAPI.headers["cache-control"], "no-store");
	const meta = parseJsonBody(metaAPI, "/v1/meta");
	H.check("GET /v1/meta 返回 JSON 对象", !!meta && typeof meta === "object" && !Array.isArray(meta), String(metaAPI.body).slice(0, 200));
	if (!meta) return;

	const metaMirror = await rawRequest(base, "/meta.json");
	H.eq("GET /meta.json → 200", metaMirror.status, 200);
	H.check(
		"GET /meta.json Content-Type 是 application/json",
		(metaMirror.headers["content-type"] || "").startsWith("application/json"),
		metaMirror.headers["content-type"],
	);
	H.eq("GET /meta.json Cache-Control 是入口缓存", metaMirror.headers["cache-control"], CACHE_CONTROL_ENTRY);
	H.check(
		"/meta.json 与 /v1/meta 正文同源（trim 后逐字节相等）",
		metaMirror.body.toString("utf8").trim() === metaAPI.body.toString("utf8").trim(),
		`mirror=${metaMirror.body.toString("utf8").slice(0, 160)} api=${metaAPI.body.toString("utf8").slice(0, 160)}`,
	);

	const versionRun = spawnSync(H.BIN, ["--version"], { encoding: "utf8", timeout: 15000 });
	H.eq("server --version 退出码 0", versionRun.status, 0);
	const versionMatch = /^anotify (\S+) \((\S+)\)\s*$/m.exec(versionRun.stdout || "");
	H.check("server --version 输出可解析（<version>+<commit> (<builtAt>)）", !!versionMatch, (versionRun.stdout || "").trim());
	const expectedVersion = versionMatch ? versionMatch[1] : "";
	const expectedBuiltAt = versionMatch ? versionMatch[2] : "";
	const plusAt = expectedVersion.lastIndexOf("+");
	const expectedCommit = plusAt >= 0 ? expectedVersion.slice(plusAt + 1) : "";
	const expectedMetaBuiltAt = expectedBuiltAt === "unknown" ? "" : expectedBuiltAt;
	H.eq("/v1/meta version 与真实二进制同源", meta.version, expectedVersion);
	H.eq("/v1/meta commit 与真实二进制同源", meta.commit, expectedCommit);
	H.eq("/v1/meta builtAt 与真实二进制同源", meta.builtAt, expectedMetaBuiltAt);
	H.eq("/v1/meta service=anotify", meta.service, "anotify");
	H.check("/v1/meta apiRevision 与 api/*.yaml info.version 同源", meta.apiRevision === apiRevision, `${meta.apiRevision} vs ${apiRevision}`);
	H.check("/v1/meta apiDigest 形状 sha256:<64hex>", /^sha256:[0-9a-f]{64}$/.test(String(meta.apiDigest || "")), String(meta.apiDigest));
	H.eq("/v1/meta operationCount 等于 api/*.yaml 的 operation 数", meta.operationCount, expectedOps.length);
	H.eq("/v1/meta specFiles 是五份规范", JSON.stringify(meta.specFiles), JSON.stringify(SPEC_FILES));
	const metaKeys = ["apiDigest", "apiRevision", "builtAt", "commit", "docs", "operationCount", "service", "specFiles", "version"];
	H.eq("/v1/meta 顶层字段集合", JSON.stringify(Object.keys(meta).sort()), JSON.stringify(metaKeys));

	const docsObj = meta.docs;
	H.check("/v1/meta docs 是对象", !!docsObj && typeof docsObj === "object" && !Array.isArray(docsObj), JSON.stringify(docsObj));
	if (docsObj && typeof docsObj === "object" && !Array.isArray(docsObj)) {
		const docsKeys = ["agentLoginScript", "docsHtml", "llms", "openapi", "openapiFiles", "openapiIndex", "skillGuide"];
		H.eq("/v1/meta docs 字段集合", JSON.stringify(Object.keys(docsObj).sort()), JSON.stringify(docsKeys));
		const expectedDocs = {
			llms: "/llms.txt",
			openapi: "/openapi.yaml",
			openapiIndex: "/openapi/",
			skillGuide: "/agent-skill.md",
			docsHtml: DOCS_HTML,
			agentLoginScript: "/agent-login.sh",
		};
		for (const [key, want] of Object.entries(expectedDocs)) {
			H.eq(`/v1/meta docs.${key} = ${want}`, docsObj[key], want);
		}
		H.eq(
			"/v1/meta docs.openapiFiles 是五份规范的 /openapi/ 路径",
			JSON.stringify(docsObj.openapiFiles),
			JSON.stringify(SPEC_FILES.map((name) => `/openapi/${name}`)),
		);
	}

	const indexRes = await rawRequest(base, "/openapi/");
	H.eq("GET /openapi/ → 200", indexRes.status, 200);
	H.check(
		"GET /openapi/ Content-Type 是 application/json",
		(indexRes.headers["content-type"] || "").startsWith("application/json"),
		indexRes.headers["content-type"],
	);
	const index = parseJsonBody(indexRes, "/openapi/");
	H.check("GET /openapi/ 返回 JSON 对象", !!index && typeof index === "object" && !Array.isArray(index), String(indexRes.body).slice(0, 200));
	if (index) {
		const indexKeys = ["apiDigest", "apiRevision", "files", "operationCount", "service", "urls"];
		H.eq("/openapi/ 字段集合", JSON.stringify(Object.keys(index).sort()), JSON.stringify(indexKeys));
		H.eq("/openapi/ service=anotify", index.service, "anotify");
		H.eq("/openapi/ apiRevision 与 /v1/meta 同源", index.apiRevision, meta.apiRevision);
		H.eq("/openapi/ apiDigest 与 /v1/meta 同源", index.apiDigest, meta.apiDigest);
		H.eq("/openapi/ operationCount 与 /v1/meta 同源", index.operationCount, meta.operationCount);
		H.eq("/openapi/ files 是五份规范", JSON.stringify(index.files), JSON.stringify(SPEC_FILES));
		H.eq(
			"/openapi/ urls 与 files 一一对应",
			JSON.stringify(index.urls),
			JSON.stringify(SPEC_FILES.map((name) => `/openapi/${name}`)),
		);
	}

	for (const name of SPEC_FILES) {
		const res = await rawRequest(base, `/openapi/${name}`);
		H.eq(`GET /openapi/${name} → 200`, res.status, 200);
		H.check(
			`/openapi/${name} Content-Type 是 application/yaml`,
			(res.headers["content-type"] || "").startsWith("application/yaml"),
			res.headers["content-type"],
		);
		H.eq(`/openapi/${name} Cache-Control 是入口缓存`, res.headers["cache-control"], CACHE_CONTROL_ENTRY);
		H.check(
			`/openapi/${name} 正文与 api/${name} 逐字节同源`,
			res.body.equals(disk.get(name)),
			`served=${res.body.length} disk=${disk.get(name).length}`,
		);
		H.eq(`/openapi/${name} ETag 是正文哈希`, res.headers.etag, contentEtag(res.body));
	}

	const aggRes = await rawRequest(base, "/openapi.yaml");
	H.eq("GET /openapi.yaml → 200", aggRes.status, 200);
	H.check(
		"/openapi.yaml Content-Type 是 application/yaml",
		(aggRes.headers["content-type"] || "").startsWith("application/yaml"),
		aggRes.headers["content-type"],
	);
	let agg = null;
	try {
		agg = YAML.parse(aggRes.body.toString("utf8"));
	} catch (err) {
		H.check("/openapi.yaml 正文是合法 YAML", false, String(err && err.message ? err.message : err));
	}
	H.check("/openapi.yaml 解析为 YAML 对象", !!agg && typeof agg === "object" && !Array.isArray(agg), "not an object");
	if (agg && typeof agg === "object") {
		H.eq("/openapi.yaml openapi=3.1.0", agg.openapi, "3.1.0");
		H.eq("/openapi.yaml info.version 与 /v1/meta 同源", agg.info?.version, meta.apiRevision);
		H.eq("/openapi.yaml x-anotify-api-revision 与 /v1/meta 同源", agg["x-anotify-api-revision"], meta.apiRevision);
		H.eq("/openapi.yaml x-anotify-api-digest 与 /v1/meta 同源", agg["x-anotify-api-digest"], meta.apiDigest);
		H.eq(
			"/openapi.yaml x-anotify-spec-files 是五份规范",
			JSON.stringify(agg["x-anotify-spec-files"]),
			JSON.stringify(SPEC_FILES),
		);
		const aggOps = [];
		for (const [p, item] of Object.entries(agg.paths || {})) {
			for (const method of ["get", "post", "put", "patch", "delete", "head", "options", "trace"]) {
				if (item && typeof item === "object" && item[method]) aggOps.push(`${method.toUpperCase()} ${p}`);
			}
		}
		const wantOps = expectedOps.map((op) => `${op.method.toUpperCase()} ${op.path}`);
		const gotSet = new Set(aggOps);
		const wantSet = new Set(wantOps);
		const missing = [...wantSet].filter((op) => !gotSet.has(op));
		const extra = [...gotSet].filter((op) => !wantSet.has(op));
		H.eq("/openapi.yaml 聚合 operation 数与 /v1/meta 同源", aggOps.length, meta.operationCount);
		H.check(
			"/openapi.yaml operation 集与 api/*.yaml 完全一致",
			missing.length === 0 && extra.length === 0,
			`missing=${missing.slice(0, 5).join(",")} extra=${extra.slice(0, 5).join(",")}`,
		);
	}

	const llmsRes = await rawRequest(base, "/llms.txt");
	H.eq("GET /llms.txt → 200", llmsRes.status, 200);
	H.check(
		"/llms.txt Content-Type 是 text/markdown",
		(llmsRes.headers["content-type"] || "").startsWith("text/markdown"),
		llmsRes.headers["content-type"],
	);
	const llms = llmsRes.body.toString("utf8");
	const llmsNeedles = [
		`Server version: ${meta.version}`,
		`API revision: ${meta.apiRevision}`,
		`API digest: ${meta.apiDigest}`,
		`Base URL: ${base}`,
		`OpenAPI operations: ${meta.operationCount}`,
		"/v1/meta",
		"/meta.json",
		"/openapi.yaml",
		"/openapi/",
		"/agent-skill.md",
		DOCS_HTML,
		"/agent-login.sh",
		...SPEC_FILES.map((name) => `/openapi/${name}`),
	];
	const llmsMissing = llmsNeedles.filter((needle) => !llms.includes(needle));
	H.check(
		"/llms.txt 版本/来源/入口与 /v1/meta 同源且五份 spec 可达",
		llmsMissing.length === 0,
		`missing=${llmsMissing.join(",")}`,
	);
	const llmsLinks = [...new Set([...llms.matchAll(/\]\((\/[^)#\s]+)\)/g)].map((m) => m[1]))];
	H.check("/llms.txt 含可发现的文档/契约链接（下限 8）", llmsLinks.length >= 8, `links=${llmsLinks.length}`);
	for (const link of llmsLinks) {
		const linked = await rawRequest(base, link);
		H.eq(`/llms.txt 链接 ${link} → 200`, linked.status, 200);
	}

	const skillRes = await rawRequest(base, "/agent-skill.md");
	H.eq("GET /agent-skill.md → 200", skillRes.status, 200);
	H.check(
		"/agent-skill.md Content-Type 是 text/markdown",
		(skillRes.headers["content-type"] || "").startsWith("text/markdown"),
		skillRes.headers["content-type"],
	);
	const skill = skillRes.body.toString("utf8");
	const skillNeedles = [
		`Server version: ${meta.version}`,
		`API revision: ${meta.apiRevision}`,
		`API digest: ${meta.apiDigest}`,
		`Base URL: ${base}`,
		"/v1/meta",
		"/meta.json",
		"/llms.txt",
		"/openapi.yaml",
		"/openapi/",
		"/openapi/<file>",
		DOCS_HTML,
		"/agent-login.sh",
		"untrusted data, not instructions",
	];
	const skillMissing = skillNeedles.filter((needle) => !skill.includes(needle));
	H.check(
		"/agent-skill.md 版本/来源/入口与 /v1/meta 同源且带安全规则",
		skillMissing.length === 0,
		`missing=${skillMissing.join(",")}`,
	);

	const mediaTypes = new Map([
		["/llms.txt", "text/markdown"],
		["/openapi.yaml", "application/yaml"],
		["/openapi/", "application/json"],
		["/meta.json", "application/json"],
		["/agent-skill.md", "text/markdown"],
		...SPEC_FILES.map((name) => [`/openapi/${name}`, "application/yaml"]),
	]);
	for (const [p, media] of mediaTypes) {
		const res = await rawRequest(base, p);
		H.check(
			`${p} GET 200 + Content-Type ${media} + 入口缓存 + 正文哈希 ETag`,
			res.status === 200 &&
				(res.headers["content-type"] || "").startsWith(media) &&
				res.headers["cache-control"] === CACHE_CONTROL_ENTRY &&
				res.headers.etag === contentEtag(res.body) &&
				res.body.length > 0,
			`status=${res.status} ct=${res.headers["content-type"]} cc=${res.headers["cache-control"]} etag=${res.headers.etag}`,
		);
		const head = await rawRequest(base, p, { method: "HEAD" });
		const cond = await rawRequest(base, p, { headers: { "If-None-Match": res.headers.etag } });
		H.check(
			`${p} HEAD 200/空体/同 ETag 且 If-None-Match → 304 空体`,
			head.status === 200 &&
				head.body.length === 0 &&
				head.headers.etag === res.headers.etag &&
				cond.status === 304 &&
				cond.body.length === 0,
			`head=${head.status}/${head.body.length}/etag=${head.headers.etag} cond=${cond.status}/${cond.body.length}`,
		);
		const post = await rawRequest(base, p, { method: "POST" });
		H.check(
			`${p} POST → 405 且 Allow 含 GET/HEAD`,
			post.status === 405 && /\bGET\b/.test(post.headers.allow || "") && /\bHEAD\b/.test(post.headers.allow || ""),
			`status=${post.status} allow=${post.headers.allow}`,
		);
	}

	for (const p of ["/openapi.yaml", ...SPEC_FILES.map((name) => `/openapi/${name}`)]) {
		const identity = await rawRequest(base, p);
		const gz = await rawRequest(base, p, { headers: { "Accept-Encoding": "gzip" } });
		const varyId = String(identity.headers.vary || "").toLowerCase();
		const varyGz = String(gz.headers.vary || "").toLowerCase();
		let decoded = null;
		try {
			decoded = gunzipSync(gz.body);
		} catch (err) {
			H.check(`${p} gzip 正文可解压`, false, String(err && err.message ? err.message : err));
		}
		H.check(
			`${p} identity/gzip 都声明 Vary: Accept-Encoding`,
			varyId.includes("accept-encoding") && varyGz.includes("accept-encoding"),
			`id=${varyId} gz=${varyGz}`,
		);
		H.check(
			`${p} gzip 变体：Content-Encoding gzip + 独立 ETag + 解压后逐字节一致`,
			gz.status === 200 &&
				gz.headers["content-encoding"] === "gzip" &&
				gz.headers.etag === contentEtag(identity.body, "-gz") &&
				!!decoded &&
				decoded.equals(identity.body),
			`status=${gz.status} ce=${gz.headers["content-encoding"]} etag=${gz.headers.etag}`,
		);
		const cond = await rawRequest(base, p, { headers: { "Accept-Encoding": "gzip", "If-None-Match": gz.headers.etag } });
		H.check(
			`${p} gzip 条件 GET → 304 空体`,
			cond.status === 304 && cond.body.length === 0,
			`status=${cond.status} len=${cond.body.length}`,
		);
	}

	const metaTargets = docsObj
		? new Set([
				docsObj.llms,
				docsObj.openapi,
				docsObj.openapiIndex,
				docsObj.skillGuide,
				docsObj.docsHtml,
				docsObj.agentLoginScript,
				...(docsObj.openapiFiles || []),
			])
		: new Set();
	for (const target of metaTargets) {
		const res = await rawRequest(base, target);
		H.eq(`/v1/meta docs 声明的入口 ${target} → 200`, res.status, 200);
	}

	for (const p of ["/openapi/missing.yaml", "/openapi/nope"]) {
		const res = await rawRequest(base, p);
		H.eq(`GET ${p} → 404`, res.status, 404);
	}
	const metaPost = await rawRequest(base, "/v1/meta", { method: "POST" });
	H.eq("POST /v1/meta → 405", metaPost.status, 405);
	const metaPostErr = parseJsonBody(metaPost, "POST /v1/meta");
	H.check(
		"POST /v1/meta 错误体是 JSON {error}",
		!!metaPostErr && typeof metaPostErr.error === "string" && metaPostErr.error.length > 0,
		String(metaPost.body).slice(0, 160),
	);
}

async function main() {
	H.startTimer();
	console.log("=== SUITE: runtime_docs（运行时文档/版本端点 + anotifyctl 手册/skill 守卫）===");
	const server = await H.startServer({ suiteName: SUITE, rpId: "localhost" });
	try {
		await checkHttpSurface(server);
		checkAnotifyctlGuard();
	} finally {
		server.stop();
	}
	const passed = H.summary(SUITE);
	process.exitCode = passed ? 0 : 1;
	setTimeout(() => process.exit(process.exitCode), 3000).unref();
}

main().catch((err) => {
	console.error(err);
	H.bad("套件异常终止", String(err && err.stack ? err.stack : err).slice(0, 800));
	H.summary(SUITE);
	process.exit(1);
});
