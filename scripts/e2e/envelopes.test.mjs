import assert from "node:assert/strict";
import test from "node:test";

import * as E from "./lib/envelopes.mjs";

const { docs, problems } = E.loadSpecs();
const ops = E.enumerateOps(docs);
const opAt = (file, p, method) => ops.find((o) => o.file === file && o.path === p && o.method === method);
const STATUS_BODY = { apiVersion: "anotify/v1", kind: "Status", status: "Failure", code: 400, reason: "BadRequest", message: "x" };

test("五份 spec 都能解析，operation 数量有下限", () => {
	assert.deepEqual(problems, []);
	assert.equal(docs.size, E.SPEC_FILES.length);
	assert.ok(ops.length >= 155, `枚举到 ${ops.length} 个 operation`);
});

test("paths.<p>.$ref（components.pathItems）里的 operation 也枚举进来", () => {
	const hidden = [
		["api/agent.yaml", "get", "/v1/node/binary"],
		["api/agent.yaml", "get", "/v1/node/capabilities/{digest}"],
		["api/agent.yaml", "put", "/v1/node/tasks/{taskId}/artifacts/{sha256}"],
		["api/events.yaml", "get", "/v1/namespaces/{namespace}/events"],
		["api/ingress.yaml", "post", "/v1/namespaces/{namespace}/events"],
	];
	for (const [file, method, p] of hidden) {
		const hit = opAt(file, p, method);
		assert.ok(hit, `${file} 缺 ${method.toUpperCase()} ${p}（paths 的 $ref 没解开）`);
		assert.ok(E.schemaFor(hit.op, 401, hit.file, docs)?.schemaName, `${method.toUpperCase()} ${p} 的 401 解析不到 schema`);
	}
	assert.equal(opAt("api/agent.yaml", "/v1/node/stream", "get")?.op.responses?.["401"], undefined);
});

test("ingress 的 events 入口 401/403 是 handler 写的 Status，不是中间件 AuthError", () => {
	const ev = opAt("api/ingress.yaml", "/v1/namespaces/{namespace}/events", "post");
	assert.ok(ev, "api/ingress.yaml 缺 POST …/events（pathItem $ref 没解开）");
	assert.equal(E.schemaFor(ev.op, 401, ev.file, docs)?.schemaName, "Status");
	assert.equal(E.schemaFor(ev.op, 403, ev.file, docs)?.schemaName, "Status");
	const real = { apiVersion: "anotify/v1", kind: "Status", status: "Failure", code: 401, reason: "Unauthorized", message: "auth: 未授权" };
	assert.equal(E.envelopeFindings({ docs, op: ev.op, file: ev.file, status: 401, body: real }).ok, true);
	assert.equal(E.envelopeFindings({ docs, op: ev.op, file: ev.file, status: 401, body: { error: "auth: 未授权" } }).ok, false);
});

test("跨文件 $ref 能解析到 resource.yaml 的响应与 schema", () => {
	const me = opAt("api/auth.yaml", "/v1/auth/me", "get");
	assert.ok(me, "api/auth.yaml 缺 /v1/auth/me");
	const decl = E.schemaFor(me.op, 401, me.file, docs);
	assert.equal(decl.schemaName, "AuthError");
	assert.equal(decl.schemaFile, "api/resource.yaml");
	const events = ops.find((o) => o.file === "api/events.yaml" && E.schemaFor(o.op, 400, o.file, docs)?.schemaName === "Status");
	assert.ok(events, "api/events.yaml 里找不到声明 Status400 的 operation");
	assert.equal(E.schemaFor(events.op, 400, events.file, docs).schemaFile, "api/resource.yaml");
});

test("正文族与 spec 声明一致 → 通过", () => {
	const me = opAt("api/auth.yaml", "/v1/auth/me", "get");
	assert.deepEqual(
		E.envelopeFindings({ docs, op: me.op, file: me.file, status: 401, body: { error: "未登录" } }).ok,
		true,
	);
	const events = ops.find((o) => E.schemaFor(o.op, 400, o.file, docs)?.schemaName === "Status");
	assert.equal(E.envelopeFindings({ docs, op: events.op, file: events.file, status: 400, body: STATUS_BODY }).ok, true);
});

test("Status 正文出现在声明 AuthError 的状态码上 → 红", () => {
	const me = opAt("api/auth.yaml", "/v1/auth/me", "get");
	const res = E.envelopeFindings({ docs, op: me.op, file: me.file, status: 401, body: { ...STATUS_BODY, code: 401 } });
	assert.equal(res.ok, false);
	assert.match(res.detail, /缺必填键 error/);
});

test("{error} 正文出现在声明 Status 的状态码上 → 红", () => {
	const events = ops.find((o) => E.schemaFor(o.op, 400, o.file, docs)?.schemaName === "Status");
	const res = E.envelopeFindings({ docs, op: events.op, file: events.file, status: 400, body: { error: "boom" } });
	assert.equal(res.ok, false);
	assert.match(res.detail, /缺必填键 apiVersion/);
});

test("多出未声明键也判红（两套信封不许叠加）", () => {
	const me = opAt("api/auth.yaml", "/v1/auth/me", "get");
	const res = E.envelopeFindings({ docs, op: me.op, file: me.file, status: 401, body: { error: "x", code: 401 } });
	assert.equal(res.ok, false);
	assert.match(res.detail, /多出未声明键 code/);
});

test("spec 未声明的状态码 → 红（不是静默跳过）", () => {
	const me = opAt("api/auth.yaml", "/v1/auth/me", "get");
	const res = E.envelopeFindings({ docs, op: me.op, file: me.file, status: 418, body: { error: "x" } });
	assert.equal(res.declared, false);
	assert.equal(res.ok, false);
});

test("oneOf 族（AuthFlow409）两种形状都接受、第三种拒绝", () => {
	const flow = ops.find((o) => E.schemaFor(o.op, 409, o.file, docs)?.schemaName === "AuthFlow");
	assert.ok(flow, "没有声明 AuthFlow409 的 operation");
	const base = { docs, op: flow.op, file: flow.file, status: 409 };
	assert.equal(E.envelopeFindings({ ...base, body: { status: "consumed" } }).ok, true);
	assert.equal(E.envelopeFindings({ ...base, body: { error: "已消费" } }).ok, true);
	assert.equal(E.envelopeFindings({ ...base, body: { detail: "x" } }).ok, false);
});

test("把某个资源端点的 400 改声明成 AuthError400 → Status 正文当场红（判据来自 spec，不是硬编码）", () => {
	const target = ops.find((o) => o.file === "api/resource.yaml" && o.method === "post" && E.schemaFor(o.op, 400, o.file, docs)?.schemaName === "Status");
	assert.ok(target, "api/resource.yaml 里没有声明 Status400 的 POST");
	const mutated = structuredClone(docs);
	const mutatedOp = mutated.get("api/resource.yaml").paths[target.path].post;
	mutatedOp.responses["400"] = { $ref: "./resource.yaml#/components/responses/AuthError400" };
	assert.equal(E.envelopeFindings({ docs, op: target.op, file: target.file, status: 400, body: STATUS_BODY }).ok, true);
	assert.equal(E.envelopeFindings({ docs: mutated, op: mutatedOp, file: target.file, status: 400, body: STATUS_BODY }).ok, false);
});

test("probePath 把 {param} 换成编码后的值", () => {
	assert.equal(E.probePath("/v1/{namespace}/capabilities/{name}", { namespace: "default" }), "/v1/default/capabilities/name-probe");
	assert.equal(E.probePath("/v1/nodes/{name}"), "/v1/nodes/name-probe");
	assert.equal(E.probePath("/v1/{namespace}/a", { namespace: "a b" }), "/v1/a%20b/a");
});

test("匿名探针面覆盖：声明 401 且要求鉴权的 operation 有下限", () => {
	const probes = ops.filter((o) => E.requiresAuth(o.op) && o.op.responses?.["401"]);
	assert.ok(probes.length >= 134, `只有 ${probes.length} 个 operation 会被匿名探针扫到`);
	assert.equal(probes.every((o) => E.schemaFor(o.op, 401, o.file, docs)?.schemaName), true);
});

test("matchOp 把 spec 模板还原成具体 URL，认不出就返回 null", () => {
	const cap = E.matchOp(ops, "post", "/v1/namespaces/default/capabilities");
	assert.ok(cap, "POST …/capabilities 匹配不到 spec");
	assert.equal(E.matchOp(ops, "get", "/v1/nope/x"), null);
	assert.equal(E.matchOp(ops, "post", "/v1/namespaces/default/capabilities")?.op, cap.op);
});
