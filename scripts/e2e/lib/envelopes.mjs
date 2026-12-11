import { readFileSync } from "node:fs";
import path from "node:path";

import YAML from "yaml";

import { ROOT_DIR } from "./harness.mjs";

export const SPEC_FILES = ["api/agent.yaml", "api/auth.yaml", "api/events.yaml", "api/ingress.yaml", "api/resource.yaml"];
export const METHODS = ["get", "post", "put", "patch", "delete"];

export function loadSpecs({ files = SPEC_FILES, root = ROOT_DIR } = {}) {
	const docs = new Map();
	const problems = [];
	for (const file of files) {
		try {
			docs.set(file, YAML.parse(readFileSync(path.resolve(root, file), "utf8")));
		} catch (err) {
			docs.set(file, null);
			problems.push(`${file}: ${String(err.message).split("\n")[0]}`);
		}
	}
	return { docs, problems };
}

export function pointer(node, ptr) {
	if (!ptr || ptr === "/") return node;
	let cur = node;
	for (const raw of ptr.replace(/^\//, "").split("/")) {
		const key = raw.replace(/~1/g, "/").replace(/~0/g, "~");
		if (cur == null || typeof cur !== "object") return null;
		cur = cur[key];
	}
	return cur ?? null;
}

export function resolveRef(ref, fromFile, docs) {
	if (typeof ref !== "string" || !ref.includes("#")) return null;
	const [file, ptr] = ref.split("#");
	const target = file === "" ? fromFile : path.posix.normalize(path.posix.join(path.posix.dirname(fromFile), file));
	const doc = docs.get(target);
	if (doc == null) return null;
	return { file: target, node: pointer(doc, ptr) };
}

export function derefIn(node, fromFile, docs, depth = 0) {
	let cur = node;
	let file = fromFile;
	while (cur && depth++ < 12) {
		if (cur.$ref) {
			const hit = resolveRef(cur.$ref, file, docs);
			if (!hit?.node) return null;
			cur = hit.node;
			file = hit.file;
			continue;
		}
		if (Array.isArray(cur.allOf) && cur.allOf.length === 1) {
			cur = cur.allOf[0];
			continue;
		}
		break;
	}
	return cur ? { node: cur, file } : null;
}

export function deref(node, fromFile, docs, depth = 0) {
	return derefIn(node, fromFile, docs, depth)?.node ?? null;
}

export function schemaNameOf(node) {
	return typeof node?.$ref === "string" && node.$ref.includes("/") ? node.$ref.split("/").pop() : null;
}

export function schemaFor(op, status, file, docs) {
	const response = op?.responses?.[String(status)];
	if (!response) return null;
	const name = schemaNameOf(response);
	const resolved = derefIn(response, file, docs);
	const media = (resolved?.node?.content || {})["application/json"];
	const schema = media?.schema;
	if (!schema) return null;
	const schemaName = schemaNameOf(schema) || name || `inline:${status}`;
	return { name, schemaName, schema, schemaFile: resolved.file };
}

export function enumerateOps(docs) {
	const ops = [];
	for (const [listedIn, doc] of docs) {
		for (const [p, raw] of Object.entries(doc?.paths || {})) {
			if (!raw || typeof raw !== "object") continue;
			let item = raw;
			let file = listedIn;
			if (raw.$ref) {
				const hit = resolveRef(raw.$ref, listedIn, docs);
				if (!hit?.node) continue;
				item = hit.node;
				file = hit.file;
			}
			for (const method of METHODS) {
				const op = item[method];
				if (!op || typeof op !== "object") continue;
				ops.push({ file, listedIn, path: p, method, op });
			}
		}
	}
	return ops;
}

export function requiresAuth(op) {
	const sec = op?.security;
	return Array.isArray(sec) && sec.length > 0;
}

export function bodyProblems(schema, body, file, docs, depth = 0) {
	if (depth > 12) return ["schema 解析层数超限"];
	const resolved = derefIn(schema, file, docs);
	if (!resolved) return ["声明的 schema 解析不了（$ref 断了）"];
	const node = resolved.node;
	if (Array.isArray(node.oneOf)) {
		const alts = node.oneOf.map((alt) => bodyProblems(alt, body, resolved.file, docs, depth + 1));
		if (alts.some((a) => a.length === 0)) return [];
		return [`正文不满足 oneOf 任一形状（${alts.map((a) => a[0]).join(" | ")}）`];
	}
	if (node.type === "object" || node.properties) {
		if (!body || typeof body !== "object" || Array.isArray(body)) return [`正文不是对象（${JSON.stringify(body)?.slice(0, 60)}）`];
		const problems = [];
		for (const key of node.required || []) if (!(key in body)) problems.push(`缺必填键 ${key}`);
		const props = node.properties || {};
		if (Object.keys(props).length) for (const key of Object.keys(body)) if (!(key in props)) problems.push(`多出未声明键 ${key}`);
		for (const [key, spec] of Object.entries(props)) {
			if (!(key in body) || !Array.isArray(spec?.enum)) continue;
			if (!spec.enum.includes(body[key])) problems.push(`${key}=${JSON.stringify(body[key])} 不在 enum ${JSON.stringify(spec.enum)}`);
		}
		return problems;
	}
	return [];
}

export function envelopeFindings({ docs, op, file, status, body }) {
	const decl = schemaFor(op, status, file, docs);
	if (!decl) return { ok: false, declared: false, family: null, detail: `spec 未声明 ${status}（返回了未声明的状态码）` };
	const problems = bodyProblems(decl.schema, body, decl.schemaFile, docs);
	return {
		ok: problems.length === 0,
		declared: true,
		family: decl.schemaName,
		detail: problems.length ? `${decl.schemaName}：${problems.join("；")}` : "",
	};
}

export function probePath(template, params = {}) {
	return template.replace(/\{([^}]+)\}/g, (_, name) => {
		const value = params[name] ?? `${name}-probe`;
		return encodeURIComponent(String(value));
	});
}

export function matchOp(ops, method, url) {
	const target = String(url).split("?")[0];
	for (const entry of ops) {
		if (entry.method !== method.toLowerCase()) continue;
		const parts = entry.path.split(/\{[^}]+\}/g).map((part) => part.replace(/[.*+?^${}()|[\]\\]/g, "\\$&"));
		if (new RegExp(`^${parts.join("[^/]+")}$`).test(target)) return entry;
	}
	return null;
}
