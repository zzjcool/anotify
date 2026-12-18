// Anotify v4 前端 · canonical 层单测（node:test + node:vm）
//
// 为什么用 vm：`web/partials.js` 是纯静态 IIFE（没有模块系统、没有构建步骤），
// 但它导出的 helper/模型是页面唯一的 canonical 层。这里把源码真的读进来、
// stub 掉 window/document/localStorage/location/fetch，然后**真实调用**这些
// 函数 —— 断言的是一长串行为（路径怎么拼、错误怎么解析、模型长什么样），
// 不是「文件存在」「字符串出现在源码里」这种假测试。
//
// 跑法：`node --test scripts/v4-frontend.test.mjs`

import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import vm from "node:vm";
import { execFileSync } from "node:child_process";
import test from "node:test";
import assert from "node:assert/strict";
import { RULE, scanPageHtml } from "./check-raw-fetch.mjs";
import { LANGS, parseLocale } from "./check-i18n-keys.mjs";
import { bannedTermHit } from "./check-ui-copy.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function stubT(key, vars, fallback) {
	if (typeof vars === "string") {
		fallback = vars;
		vars = null;
	}
	const text = fallback !== undefined ? fallback : key;
	if (!vars || typeof vars !== "object") return text;
	return text.replace(/\{(\w+)\}/g, (m, name) => (Object.hasOwn(vars, name) ? String(vars[name]) : m));
}
const PARTIALS_SRC = readFileSync(path.join(ROOT, "web/partials.js"), "utf8");
const PALETTE_SRC = readFileSync(path.join(ROOT, "web/palette.js"), "utf8");
const YAMLDOC_SRC = readFileSync(path.join(ROOT, "web/yamldoc.js"), "utf8");
const VARS_SRC = readFileSync(path.join(ROOT, "web/vars-table.js"), "utf8");
const VARS_VIEW_SRC = readFileSync(path.join(ROOT, "web/vars-view.js"), "utf8");
const NAMESPACE_LIST_SRC = readFileSync(path.join(ROOT, "web/namespace-list.js"), "utf8");
const MOCK_SRC = readFileSync(path.join(ROOT, "web/mock.js"), "utf8");
const GRAPHS_SRC = readFileSync(path.join(ROOT, "web/graphs.js"), "utf8");
const FLOGRAPH_SRC = readFileSync(path.join(ROOT, "web/flograph.js"), "utf8");
const LOGIN_NEXT_PAGES = [
	"admin.html",
	"capabilities.html",
	"capability.html",
	"cli-auth.html",
	"docs.html",
	"events.html",
	"index.html",
	"keys.html",
	"namespace.html",
	"namespaces.html",
	"node.html",
	"nodes.html",
	"orphans.html",
	"passkey-enroll.html",
	"playbook.html",
	"playbooks.html",
	"release.html",
	"security.html",
	"source-detail.html",
	"sources.html",
	"task.html",
	"trace.html",
];

/* ------------------------------------------------------------------ *
 * 最小 DOM / 浏览器 stub（够 IIFE 加载与 helper 调用即可）
 * ------------------------------------------------------------------ */

function fakeNode(tag = "div") {
	const attrs = new Map();
	const children = [];
	const dataAttr = (key) =>
		"data-" +
		String(key).replace(/[A-Z]/g, (c) => "-" + c.toLowerCase());
	const dataset = new Proxy({}, {
		get: (_t, key) => (typeof key === "string" ? attrs.get(dataAttr(key)) : undefined),
		set: (_t, key, value) => {
			attrs.set(dataAttr(key), String(value));
			return true;
		},
		has: (_t, key) => typeof key === "string" && attrs.has(dataAttr(key)),
		deleteProperty: (_t, key) => {
			attrs.delete(dataAttr(key));
			return true;
		},
		ownKeys: () =>
			[...attrs.keys()]
				.filter((k) => k.startsWith("data-"))
				.map((k) => k.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase())),
		getOwnPropertyDescriptor: (_t, key) => {
			const value = attrs.get(dataAttr(key));
			return value === undefined
				? undefined
				: { value, enumerable: true, configurable: true, writable: true };
		},
	});
	const node = {
		nodeType: 1,
		tagName: String(tag).toUpperCase(),
		// graphs.js 的 render() 要求宿主已在文档里（否则量到 0 尺寸）；
		// stub 出来的节点一律当作"已挂载"，图库才能在单测里跑通推导+装配。
		isConnected: true,
		// 真 DOM 有，视图切换会用它（每次重渲染先清空容器）。
		// 必须**原地改** children 数组：appendChild 推的是上面闭包里的那个数组，
		// 换成 this.children = [...] 会让 appendChild 继续推旧数组（stub 特有的坑）。
		replaceChildren(...c) {
			children.length = 0;
			for (const item of c) if (item != null) children.push(item);
		},
		get className() {
			return attrs.get("class") || "";
		},
		set className(value) {
			attrs.set("class", String(value));
		},
		textContent: "",
		dataset,
		style: { setProperty() {}, removeProperty() {}, getPropertyValue: () => "" },
		classList: {
			add(...cs) {
				const set = new Set(String(node.className).split(/\s+/).filter(Boolean));
				for (const c of cs) set.add(String(c));
				node.className = [...set].join(" ");
			},
			remove(...cs) {
				const drop = new Set(cs.map(String));
				node.className = String(node.className).split(/\s+/).filter(c => c && !drop.has(c)).join(" ");
			},
			toggle(c, force) {
				const want = force === undefined ? !this.contains(c) : !!force;
				if (want) this.add(c); else this.remove(c);
				return want;
			},
			contains(c) {
				return String(node.className).split(/\s+/).includes(String(c));
			},
		},
		children,
		append(...items) {
			for (const item of items) if (item != null) children.push(item);
			return node;
		},
		appendChild(child) {
			children.push(child);
			return child;
		},
		prepend(...items) {
			children.unshift(...items);
			return node;
		},
		insertBefore(child) {
			children.unshift(child);
			return child;
		},
		removeChild(child) {
			const i = children.indexOf(child);
			if (i >= 0) children.splice(i, 1);
			return child;
		},
		remove() {},
		before() {},
		setAttribute(k, v) {
			attrs.set(k, String(v));
		},
		getAttribute(k) {
			return attrs.has(k) ? attrs.get(k) : null;
		},
		hasAttribute: (k) => attrs.has(k),
		removeAttribute(k) {
			attrs.delete(k);
		},
		addEventListener() {},
		removeEventListener() {},
		dispatchEvent: () => true,
		querySelector: () => null,
		querySelectorAll: () => [],
		contains: () => false,
		focus() {},
		blur() {},
		click() {},
		closest: () => null,
		getBoundingClientRect: () => ({
			top: 0,
			left: 0,
			right: 0,
			bottom: 0,
			width: 0,
			height: 0,
		}),
		get firstChild() {
			return children[0] || null;
		},
		get lastChild() {
			return children[children.length - 1] || null;
		},
	};
	return node;
}

function fakeDocument() {
	const doc = {
		documentElement: fakeNode("html"),
		head: fakeNode("head"),
		body: fakeNode("body"),
		cookie: "",
		createElement: (tag) => fakeNode(tag),
		createElementNS: (_ns, tag) => fakeNode(tag),
		createTextNode: (text) => ({ nodeType: 3, textContent: String(text) }),
		getElementById: () => null,
		querySelector: () => null,
		querySelectorAll: () => [],
		addEventListener() {},
		removeEventListener() {},
		dispatchEvent: () => true,
		fonts: { ready: Promise.resolve() },
	};
	doc.documentElement.lang = "zh-CN";
	return doc;
}

function jsonResponse(body, status = 200) {
	return {
		ok: status >= 200 && status < 300,
		status,
		headers: { get: () => null },
		json: async () => body,
		text: async () => JSON.stringify(body),
	};
}

/**
 * 在独立 vm context 里加载 web/partials.js，返回 window.Anotify。
 *
 * @param {object} [opts]
 * @param {(path: string, init: object) => Promise<any>} [opts.fetch]
 * @param {Record<string,string>} [opts.storage]  预置 localStorage
 * @param {string} [opts.pathname]                 location.pathname
 */
/**
 * 造一个最小浏览器沙箱（partials.js 与 mock.js 共用）。
 *
 * @param {object} [opts]
 * @param {(path: string, init: object) => Promise<any>} [opts.fetch]
 * @param {Record<string,string>} [opts.storage]  预置 localStorage
 * @param {string} [opts.pathname]                 location.pathname
 */
function makeSandbox(opts = {}) {
	const store = new Map(Object.entries(opts.storage || {}));
	const calls = [];
	const fetchImpl = opts.fetch || (async () => jsonResponse({}));
	let hrefWrites = 0;
	let hrefValue = "";
	const location = {
		pathname: opts.pathname || "/index.html",
		search: opts.search || "",
		hash: "",
		reloaded: false,
		reload() {
			location.reloaded = true;
		},
	};
	// href 的真实写入次数：并发 401 只允许跳一次，断言需要能数到赋值。
	Object.defineProperty(location, "href", {
		get: () => hrefValue,
		set(value) {
			hrefWrites += 1;
			hrefValue = String(value);
		},
		enumerable: true,
	});

	const sandbox = {
		console,
		setTimeout,
		clearTimeout,
		setInterval,
		clearInterval,
		requestAnimationFrame: (fn) => setTimeout(fn, 0),
		cancelAnimationFrame: (id) => clearTimeout(id),
		AbortController,
		fetch: (p, init) => {
			calls.push({ path: String(p), init: init || {} });
			return fetchImpl(String(p), init || {});
		},
		localStorage: {
			getItem: (k) => (store.has(k) ? store.get(k) : null),
			setItem: (k, v) => {
				store.set(k, String(v));
			},
			removeItem: (k) => {
				store.delete(k);
			},
			clear: () => store.clear(),
		},
		location,
		navigator: {
			languages: ["zh-CN"],
			language: "zh-CN",
			clipboard: { writeText: async () => {} },
		},
		matchMedia: () => ({
			matches: false,
			addEventListener() {},
			removeEventListener() {},
			addListener() {},
			removeListener() {},
		}),
		document: opts.document || fakeDocument(),
		// 页面控制器与 partials.js 都会挂 window 级监听（如 resize → reflowActionMenus）；
		// vm 里 globalThis 就是 window，但**没有** DOM 的 addEventListener —— 缺了它整页脚本第一行就抛。
		addEventListener() {},
		removeEventListener() {},
		dispatchEvent() {
			return true;
		},
		getComputedStyle: () => ({ getPropertyValue: () => "" }),
		alert() {},
		prompt: () => null,
		CustomEvent: class {
			constructor(type, init) {
				this.type = type;
				Object.assign(this, init || {});
			}
		},
		Option: class {
			constructor(text, value) {
				this.text = String(text);
				this.value = String(value);
			}
		},
	};
	if (opts.anotifyPages) sandbox.AnotifyPages = opts.anotifyPages;

	return { sandbox, store, calls, location, hrefWrites: () => hrefWrites };
}

function loadAnotify(opts = {}) {
	const base = makeSandbox(opts);
	const ctx = vm.createContext(base.sandbox);
	vm.runInContext("globalThis.window = globalThis; globalThis.self = globalThis;", ctx);
	vm.runInContext(PARTIALS_SRC, ctx, { filename: "web/partials.js" });
	vm.runInContext(YAMLDOC_SRC, ctx, { filename: "web/yamldoc.js" });
	vm.runInContext(VARS_SRC, ctx, { filename: "web/vars-table.js" });
	vm.runInContext(VARS_VIEW_SRC, ctx, { filename: "web/vars-view.js" });

	return {
		A: base.sandbox.Anotify,
		ctx,
		sandbox: base.sandbox,
		store: base.store,
		calls: base.calls,
		location: base.location,
		hrefWrites: base.hrefWrites,
	};
}

/**
 * 加载 partials.js + mock.js（同一 vm context）：mock 会替换 window.fetch，
 * 所以之后的每个请求都真的走 mock 路由。返回的 `req()` 直接给出 {status, body}。
 */
function loadMock(opts = {}) {
	const base = makeSandbox(opts);
	const ctx = vm.createContext(base.sandbox);
	vm.runInContext("globalThis.window = globalThis; globalThis.self = globalThis;", ctx);
	vm.runInContext(PARTIALS_SRC, ctx, { filename: "web/partials.js" });
	vm.runInContext(YAMLDOC_SRC, ctx, { filename: "web/yamldoc.js" });
	vm.runInContext(VARS_SRC, ctx, { filename: "web/vars-table.js" });
	vm.runInContext(VARS_VIEW_SRC, ctx, { filename: "web/vars-view.js" });
	vm.runInContext(opts.mockSrc || MOCK_SRC, ctx, { filename: "web/mock.js" });
	// 图库（可选）：sourceTopology / taskOf 是纯函数，能在没有布局的情况下断言
	if (opts.graphs) {
		// FlowGraph 的桩：只记录 spec，不做布局（布局交给 F3 的浏览器预览验）。
		// 这样 capabilityFlow / taskChain 的**装配**能在纯 node 里跑通。
		vm.runInContext(
			`window.FlowGraph = { mount: function (host, spec) {
				host._mountSpec = spec;
				return { fit: function () {}, replay: function () {}, _debug: { animated: function () { return false; } } };
			} };`,
			ctx,
		);
		vm.runInContext(GRAPHS_SRC, ctx, { filename: "web/graphs.js" });
	}
	const sandbox = base.sandbox;
	// 演练时不需要"像真的"的延迟：请求数多，120~300ms 一条会拖慢整个套件。
	sandbox.MockApi.latency(0);
	const req = async (p, init) => {
		const res = await sandbox.fetch(
			p,
			Object.assign({ credentials: "include" }, init || {}),
		);
		// 204/205 无响应体（v4 的 DELETE 一律如此）：真 fetch 上 `res.json()` 会抛
		// SyntaxError，页面 `api()` 也是先看状态码再解析 —— 这里同样按状态码短路，
		// 而不是让一次**成功**的删除变成解析失败。
		const body = res.status === 204 || res.status === 205 ? null : await res.json();
		return { status: res.status, body: plain(body) };
	};
	return {
		A: sandbox.Anotify,
		Mock: sandbox.MockApi,
		ctx,
		sandbox,
		req,
	};
}

/* ------------------------------------------------------------------ *
 * 断言小工具（vm 里造出来的对象属于另一个 realm，先 JSON 归一化再用严格比较）
 * ------------------------------------------------------------------ */

function plain(value) {
	return value === undefined ? undefined : JSON.parse(JSON.stringify(value));
}

function throwsWith(fn, props = {}) {
	let caught = null;
	try {
		fn();
	} catch (err) {
		caught = err;
	}
	assert.ok(caught, "期望抛错，但没有抛");
	for (const [k, v] of Object.entries(props)) {
		assert.deepEqual(plain(caught[k]), v, `err.${k} 不符合预期`);
	}
	return caught;
}

async function rejectsWith(promise, props = {}) {
	let caught = null;
	try {
		await promise;
	} catch (err) {
		caught = err;
	}
	assert.ok(caught, "期望 reject，但没有 reject");
	for (const [k, v] of Object.entries(props)) {
		assert.deepEqual(plain(caught[k]), v, `err.${k} 不符合预期`);
	}
	return caught;
}

function keysDeep(value, out = new Set()) {
	if (Array.isArray(value)) {
		for (const item of value) keysDeep(item, out);
	} else if (value && typeof value === "object") {
		for (const [k, v] of Object.entries(value)) {
			out.add(k);
			keysDeep(v, out);
		}
	}
	return out;
}

/* ------------------------------------------------------------------ *
 * scope / 路径
 * ------------------------------------------------------------------ */

test("scope 存 localStorage.anotify.scope 的 { namespace }，nsPath 正确编码", () => {
	const { A, store } = loadAnotify();
	assert.equal(A.SCOPE_KEY, "anotify.scope");

	A.saveScope({ namespace: "team a/x" });
	assert.equal(plain(A.readScope()).namespace, "team a/x");
	assert.equal(
		JSON.parse(store.get("anotify.scope")).namespace,
		"team a/x",
		"scope 落盘的 key 必须是 anotify.scope 且只存 namespace",
	);

	assert.equal(
		A.nsPath("capabilities"),
		"/v1/namespaces/team%20a%2Fx/capabilities",
	);
	assert.equal(
		A.nsPath("capabilities", "cap 1"),
		"/v1/namespaces/team%20a%2Fx/capabilities/cap%201",
	);
	assert.equal(
		A.nsPath("traces", "tr/1"),
		"/v1/namespaces/team%20a%2Fx/traces/tr%2F1",
	);
});

test("nsPath 没有 scope 时抛 namespace_required（不拼畸形 URL）", () => {
	const { A } = loadAnotify();
	throwsWith(() => A.nsPath("capabilities"), { reason: "namespace_required" });
});

test("clusterPath 拼 cluster-scoped 路径并编码", () => {
	const { A } = loadAnotify();
	assert.equal(A.clusterPath("nodes"), "/v1/nodes");
	assert.equal(A.clusterPath("namespaces"), "/v1/namespaces");
	assert.equal(A.clusterPath("capability-templates"), "/v1/capability-templates");
	assert.equal(A.clusterPath("nodes", "node/1"), "/v1/nodes/node%2F1");
});

test("readScope 从已有 localStorage 恢复范围", () => {
	const { A } = loadAnotify({
		storage: { "anotify.scope": JSON.stringify({ namespace: "prod" }) },
	});
	assert.equal(A.readScope().namespace, "prod");
	assert.equal(A.nsPath("tasks"), "/v1/namespaces/prod/tasks");
});

test("recovery ack 只认本机确认过的那一个用户名（#715）", () => {
	const { A, store } = loadAnotify();
	assert.equal(A.RECOVERY_ACK_KEY, "anotify.recovery-ack");
	assert.equal(A.recoveryAcked("alice"), false, "没人确认过时按未确认处理");
	assert.equal(A.ackRecoveryCodes("Alice"), true);
	assert.equal(store.get("anotify.recovery-ack"), "alice");
	assert.equal(A.recoveryAcked("alice"), true);
	assert.equal(A.recoveryAcked("ALICE"), true, "用户名大小写不敏感");
	assert.equal(A.recoveryAcked("bob"), false, "换用户不能继承别人的确认位");
	assert.equal(A.recoveryAcked(""), false);
	assert.equal(A.ackRecoveryCodes(""), false, "空用户名不落盘");
	A.forgetRecoveryAck();
	assert.equal(A.recoveryAcked("alice"), false, "重新生成一组码后旧的确认位必须失效");
});

test("recovery ack 读不到 localStorage 时按未确认处理（不抛）", () => {
	const { A, sandbox } = loadAnotify({
		storage: { "anotify.recovery-ack": "alice" },
	});
	sandbox.localStorage.getItem = () => {
		throw new Error("storage denied");
	};
	sandbox.localStorage.setItem = () => {
		throw new Error("storage denied");
	};
	assert.equal(A.recoveryAcked("alice"), false);
	assert.equal(A.ackRecoveryCodes("alice"), false);
});

test("saveScope 写入时清掉 v3 遗留的 namespaceId", () => {
	const { A, store } = loadAnotify({
		storage: {
			"anotify.scope": JSON.stringify({ namespaceId: "ns_old", namespace: "legacy" }),
		},
	});
	A.saveScope({ namespace: "prod" });
	const saved = JSON.parse(store.get("anotify.scope"));
	assert.equal(saved.namespace, "prod");
	assert.equal("namespaceId" in saved, false, "v3 的 namespaceId 不得残留在 scope 里");
});

test("v3 的 namespaceId 补参逻辑已删除：api 原样请求，不加 query", async () => {
	const { A, calls } = loadAnotify({
		fetch: async () => jsonResponse({ apiVersion: "anotify/v1", kind: "SourceList", items: [] }),
	});
	A.saveScope({ namespace: "default" });

	await A.api("/v1/sources");
	// api() 先过一次登录闸（401 提前跳登录，meGate 每页只探一次）；但它**不该**再拉 /v1/namespaces。
	assert.deepEqual(calls.map((c) => c.path), ["/v1/auth/me", "/v1/sources"], "scope 已确定时不该再拉 /v1/namespaces");
	const src = calls[calls.length - 1];
	assert.equal(src.path, "/v1/sources", "不得再自动补 namespaceId query");
	assert.equal(src.init.credentials, "include");

	assert.equal(A.withScope, undefined, "withScope 兼容层必须已删除");
	assert.equal(A.NS_PATHS, undefined, "NS_PATHS 兼容层必须已删除");
});

test("api() 的写请求默认 application/json，显式 Content-Type 不被覆盖", async () => {
	const { A, calls } = loadAnotify({
		fetch: async () => jsonResponse({ apiVersion: "anotify/v1", kind: "Source", metadata: {}, spec: {}, status: {} }),
	});
	A.saveScope({ namespace: "default" });

	await A.api("/v1/namespaces/default/sources", { method: "POST", body: JSON.stringify({ metadata: { name: "x" } }) });
	const write = calls.find((c) => c.path === "/v1/namespaces/default/sources");
	assert.equal(write.init.headers["Content-Type"], "application/json", "带 body 的写请求必须显式声明 JSON（#919 的 415 判据）");

	await A.api("/v1/namespaces/default/sources/x", {
		method: "PATCH",
		body: "{}",
		headers: { "Content-Type": "application/merge-patch+json" },
	});
	const custom = calls.find((c) => c.path === "/v1/namespaces/default/sources/x");
	assert.equal(custom.init.headers["Content-Type"], "application/merge-patch+json", "显式给的 Content-Type 不能被默认值覆盖");

	await A.api("/v1/stats");
	const read = calls.find((c) => c.path === "/v1/stats");
	assert.equal(read.init.headers?.["Content-Type"], undefined, "没有 body 的读请求不凭空加 Content-Type");
});

test("ensureScope 读 envelope items[].metadata.name，优先 default", async () => {
	const { A, store } = loadAnotify({
		fetch: async () =>
			jsonResponse({
				apiVersion: "anotify/v1",
				kind: "NamespaceList",
				metadata: {},
				items: [
					{ metadata: { name: "prod", displayName: "生产" } },
					{ metadata: { name: "default", displayName: "默认" } },
				],
			}),
	});

	await A.ensureScope();
	assert.equal(A.readScope().namespace, "default");
	assert.equal(JSON.parse(store.get("anotify.scope")).namespace, "default");
	assert.equal(A.nsPath("sources"), "/v1/namespaces/default/sources");
});

test("ensureScope 严格：v3 {namespaces:[]} / 裸数组视为失败且不缓存", async () => {
	let hits = 0;
	const { A } = loadAnotify({
		fetch: async () => {
			hits += 1;
			return jsonResponse({
				namespaces: [{ id: "ns_1", slug: "default", name: "默认" }],
			});
		},
	});

	await A.ensureScope();
	assert.equal(A.readScope().namespace, undefined, "旧形状不得写入 scope");
	await A.ensureScope();
	assert.equal(hits, 2, "失败不能缓存：下一次请求还要再试");

	const naked = loadAnotify({ fetch: async () => jsonResponse([{ id: "ns_1" }]) });
	await naked.A.ensureScope();
	assert.equal(naked.A.readScope().namespace, undefined);
});

test("ensureScope 空 items 是合法空列表（不写 scope，也不算失败）", async () => {
	const { A, calls } = loadAnotify({
		fetch: async () =>
			jsonResponse({ apiVersion: "anotify/v1", kind: "NamespaceList", metadata: {}, items: [] }),
	});
	await A.ensureScope();
	assert.equal(A.readScope().namespace, undefined);
	assert.equal(calls.length, 1);
});

/* ------------------------------------------------------------------ *
 * 页面数据入口：ready / nsApi / nsList（先引导 scope，再拼路径）
 *
 * 这三条测的就是 review 指出的组合缺陷：`api(nsPath(...))` 的**参数先求值**，
 * 空 scope 下永远走不到 api() 里的引导。所以断言分两半：请求顺序（先
 * `/v1/namespaces` 再目标端点）与失败时“只发了引导请求”。
 * ------------------------------------------------------------------ */

const NS_LIST_BODY = {
	apiVersion: "anotify/v1",
	kind: "NamespaceList",
	metadata: {},
	items: [
		{ metadata: { name: "prod", displayName: "生产" } },
		{ metadata: { name: "default", displayName: "默认" } },
	],
};

test("nsApi 空 scope：先 GET /v1/namespaces（envelope，取 default）再 GET 目标端点", async () => {
	const CAPS = {
		apiVersion: "anotify/v1",
		kind: "CapabilityList",
		metadata: {},
		items: [{ metadata: { name: "fixer" } }],
	};
	const { A, calls } = loadAnotify({
		fetch: async (p) => {
			if (p === "/v1/namespaces") return jsonResponse(NS_LIST_BODY);
			if (p === "/v1/namespaces/default/capabilities") return jsonResponse(CAPS);
			throw new Error("unexpected request: " + p);
		},
	});
	// 前置：scope 必须是空的 —— 不许先 saveScope 绕过 ensureScope
	assert.equal(A.readScope().namespace, undefined);

	const res = await A.nsApi("capabilities");

	assert.deepEqual(
		calls.map((c) => c.path),
		["/v1/namespaces", "/v1/auth/me", "/v1/namespaces/default/capabilities"],
		"必须先引导 scope，再请求 ns 路径",
	);
	assert.equal(calls[0].init.credentials, "include");
	assert.deepEqual(plain(res), plain(CAPS), "nsApi 要返回解析后的响应体");
	assert.equal(A.readScope().namespace, "default");
});

test("nsApi 引导失败：抛引导请求自己的错误（不是 namespace_required），且不对目标端点发请求", async () => {
	const { A, calls } = loadAnotify({
		fetch: async (p) => {
			assert.equal(p, "/v1/namespaces", "失败路径只允许发引导请求");
			return jsonResponse(
				{
					apiVersion: "anotify/v1",
					kind: "Status",
					status: "Failure",
					code: 500,
					reason: "internal",
					message: "boom",
				},
				500,
			);
		},
	});

	const err = await rejectsWith(A.nsApi("capabilities"), { status: 500, reason: "internal" });
	assert.equal(err.message, "boom", "#611：引导失败要把服务端的真实原因报上去");
	assert.deepEqual(calls.map((c) => c.path), ["/v1/namespaces"]);
});

test("#611 引导请求连不上：nsApi 抛网络错误本身，errorFacts 判成 offline", async () => {
	const { A, calls } = loadAnotify({
		fetch: async (p) => {
			assert.equal(p, "/v1/namespaces");
			throw new TypeError("Failed to fetch");
		},
	});

	const err = await rejectsWith(A.nsApi("capabilities"));
	assert.equal(err.message, "Failed to fetch");
	assert.equal(err.reason, undefined, "连不上不是「还没有确定命名空间」");
	assert.equal(A.errorFacts(err).kind, "offline");
	assert.deepEqual(calls.map((c) => c.path), ["/v1/namespaces"]);
});

test("nsList 空 scope：先引导 scope 再取严格列表，返回 {items,warnings}", async () => {
	const LIST = {
		apiVersion: "anotify/v1",
		kind: "SourceList",
		metadata: {},
		items: [{ metadata: { name: "hook" } }],
		warnings: [{ code: "workdir_shared_concurrency", message: "共享工作目录" }],
	};
	const { A, calls } = loadAnotify({
		fetch: async (p) => {
			if (p === "/v1/namespaces") return jsonResponse(NS_LIST_BODY);
			if (p === "/v1/namespaces/default/sources?limit=500") return jsonResponse(LIST);
			throw new Error("unexpected request: " + p);
		},
	});
	assert.equal(A.readScope().namespace, undefined);

	const out = await A.nsList("sources");
	assert.deepEqual(calls.map((c) => c.path), [
		"/v1/namespaces",
		"/v1/auth/me",
		// 显式 limit=500：#377 分页缺省 50，nsList 的调用方要的是整份列表去计数/建图。
		"/v1/namespaces/default/sources?limit=500",
	]);
	assert.equal(out.items.length, 1);
	assert.equal(out.items[0].metadata.name, "hook");
	assert.equal(out.warnings.length, 1);
	assert.equal(out.truncated, false);
	assert.equal(out.limit, 500);
});

test("nsList 到取数上限时标记 truncated：调用方不许把截断当全量", async () => {
	const items = Array.from({ length: 500 }, (_, i) => ({ metadata: { name: "s" + i } }));
	const { A } = loadAnotify({
		fetch: async (p) => {
			if (p === "/v1/namespaces") return jsonResponse(NS_LIST_BODY);
			return jsonResponse({ kind: "SourceList", metadata: {}, items });
		},
	});
	const out = await A.nsList("sources");
	assert.equal(out.items.length, 500);
	assert.equal(out.truncated, true);
});

test("truncatedCount 只在上限已到时给 +（截断的计数不能被当成全量）", () => {
	const { A } = loadAnotify();
	assert.equal(A.truncatedCount(12, 500), "12");
	assert.equal(A.truncatedCount(499, 500), "499");
	assert.equal(A.truncatedCount(500, 500), "500+");
	assert.equal(A.truncatedCount(12, 0), "12");
	assert.equal(A.truncatedCount(12), "12");
	assert.equal(A.truncatedCount(250, 500, true), "250+");
	assert.equal(A.truncatedCount(250, 500, false), "250");
	assert.equal(A.truncatedCount(250, 500, undefined), "250");
});

test("truncatedNode / paintTruncated 共用 common.truncated 文案，不截断时不留空行", () => {
	const { A, sandbox } = loadAnotify();
	sandbox.AnotifyI18n = { "common.truncated": "仅显示前 {n} 条，完整数量更大" };
	const node = A.truncatedNode(500, null, "list-truncated");
	assert.equal(node.getAttribute("class"), "field-hint");
	assert.equal(node.getAttribute("data-truncated"), "");
	assert.equal(node.id, "list-truncated");
	assert.equal(node.textContent, "仅显示前 500 条，完整数量更大");

	A.paintTruncated(node, true, 500);
	assert.equal(node.hidden, false);
	assert.equal(node.textContent, "仅显示前 500 条，完整数量更大");
	A.paintTruncated(node, false, 500);
	assert.equal(node.hidden, true);
	assert.equal(node.textContent, "");
	assert.equal(A.paintTruncated("no-such-node", true, 500), null);
});

test("auxFailNode：说清「未取到（原因）」，有重试回调才给重试按钮", () => {
	const { A, sandbox } = loadAnotify();
	sandbox.AnotifyI18n = {};
	const row = A.auxFailNode(Object.assign(new Error("boom"), { status: 500 }), () => {});
	assert.equal(row.getAttribute("class"), "field-error");
	assert.equal(row.getAttribute("data-aux-fail"), "");
	assert.match(row.children[0].textContent, /未取到（服务端出错）/);
	const retry = row.children.find((c) => c.getAttribute && c.getAttribute("data-aux-retry") === "");
	assert.ok(retry, "有重试回调时必须给一个重试按钮");
	assert.equal(retry.textContent, "重试");

	const bare = A.auxFailNode(Object.assign(new Error("boom"), { status: 500 }));
	assert.equal(bare.children.length, 1);
	assert.match(bare.children[0].textContent, /未取到（服务端出错）/);
});

test("nsList 引导失败：抛引导请求自己的错误，不请求列表端点", async () => {
	const { A, calls } = loadAnotify({
		fetch: async () => jsonResponse({ kind: "Status", reason: "internal", message: "boom" }, 500),
	});
	await rejectsWith(A.nsList("sources"), { status: 500, reason: "internal" });
	assert.deepEqual(calls.map((c) => c.path), ["/v1/namespaces"]);
});

test("ready() = ensureScope：空 scope 时拉一次命名空间列表并写入 default", async () => {
	const { A, calls } = loadAnotify({ fetch: async () => jsonResponse(NS_LIST_BODY) });
	assert.equal(A.readScope().namespace, undefined);
	const scope = await A.ready();
	assert.equal(plain(scope).namespace, "default");
	assert.deepEqual(calls.map((c) => c.path), ["/v1/auth/me", "/v1/namespaces"]);
});

/* ------------------------------------------------------------------ *
 * api()：401 / Status 错误解析
 * ------------------------------------------------------------------ */

test("api 401 保留白名单跳转（行为不变）", async () => {
	const { A, location } = loadAnotify({
		fetch: async () => jsonResponse({ message: "unauthorized" }, 401),
		pathname: "/capabilities.html",
		anotifyPages: ["capabilities.html"],
	});
	A.saveScope({ namespace: "default" });
	const err = await rejectsWith(A.api("/v1/namespaces/default/capabilities"));
	assert.equal(err.message, "HTTP 401");
	assert.equal(location.href, "login.html?next=capabilities.html");
});

test("api 401 在公开页（passkey-enroll）不跳登录：新设备是匿名的（#598⑧）", async () => {
	const { A, calls, location } = loadAnotify({
		fetch: async () => jsonResponse({ message: "unauthorized" }, 401),
		pathname: "/passkey-enroll.html",
	});
	A.saveScope({ namespace: "default" });
	const err = await rejectsWith(A.api("/v1/passkey-enroll/sessions/cas_x"));
	assert.equal(err.message, "HTTP 401");
	assert.equal(location.href, "", "公开页不应当写 location.href");
	assert.deepEqual(calls.map((c) => c.path), [
		"/v1/passkey-enroll/sessions/cas_x",
	]);
});

test("api 并发 401 只跳一次登录页（重复赋值会打断同一个导航，登录页反而可能加载不完）", async () => {
	const { A, hrefWrites, location } = loadAnotify({
		fetch: async () => jsonResponse({ message: "unauthorized" }, 401),
		pathname: "/index.html",
		anotifyPages: ["index.html"],
	});
	A.saveScope({ namespace: "default" });
	const results = await Promise.allSettled([
		A.api("/v1/auth/me"),
		A.api("/v1/namespaces"),
		A.api("/v1/stats"),
	]);
	assert.deepEqual(results.map((r) => r.status), ["rejected", "rejected", "rejected"]);
	assert.equal(hrefWrites(), 1, "三个并发 401 只允许写一次 location.href");
	assert.equal(location.href, "login.html?next=index.html");
	// 每次调用仍然如实失败（不因为“已经跳过了”就把 401 当成功）。
	for (const r of results) assert.equal(r.reason.message, "HTTP 401");
});

test("api 409 Status：解析 reason/message/details/currentResourceVersion/warnings", async () => {
	const status = {
		apiVersion: "anotify/v1",
		kind: "Status",
		status: "Failure",
		code: 409,
		reason: "resource_version_conflict",
		message: "resourceVersion 已过期",
		details: { causes: [], current: { resourceVersion: "1842" } },
		warnings: [{ code: "workdir_shared_concurrency", message: "共享工作目录" }],
	};
	const { A } = loadAnotify({ fetch: async () => jsonResponse(status, 409) });
	A.saveScope({ namespace: "default" });

	const err = await rejectsWith(
		A.api("/v1/namespaces/default/capabilities/fixer", { method: "PATCH" }),
		{
			status: 409,
			code: 409,
			reason: "resource_version_conflict",
			message: "resourceVersion 已过期",
		},
	);
	assert.equal(err.currentResourceVersion, "1842");
	assert.equal(err.details.current.resourceVersion, "1842");
	assert.equal(plain(err.warnings).length, 1);
	assert.equal(A.isConflict(err), true);
});

test("api 400 的 Status 不是冲突；非 Status 响应保留原文 detail", async () => {
	const { A } = loadAnotify({
		fetch: async () =>
			jsonResponse(
				{
					apiVersion: "anotify/v1",
					kind: "Status",
					status: "Failure",
					code: 400,
					reason: "resource_version_required",
					message: "缺少 metadata.resourceVersion",
					details: { causes: [] },
				},
				400,
			),
	});
	A.saveScope({ namespace: "default" });
	const required = await rejectsWith(A.api("/v1/namespaces/default/sources/a"), {
		status: 400,
		reason: "resource_version_required",
	});
	assert.equal(A.isConflict(required), false);
	assert.equal(required.currentResourceVersion, null);

	const plainErr = loadAnotify({
		fetch: async () => jsonResponse({ error: "gateway down" }, 502),
	});
	plainErr.A.saveScope({ namespace: "default" });
	const err = await rejectsWith(plainErr.A.api("/v1/stats"), { status: 502 });
	assert.equal(err.detail, "gateway down");
	assert.equal(err.reason, undefined, "非 Status 响应不得伪造 reason");
	assert.equal(plainErr.A.isConflict(err), false);
});

/*
 * v4 的 DELETE 一律 204（resource_source.go / resource_node.go …：
 * `w.WriteHeader(http.StatusNoContent)`）。`api()` 若无条件 `res.json()`，
 * 一次**成功**的删除会抛 SyntaxError → 页面走 catch 把错误显示出来、列表不刷新。
 * 这条钉住「成功但无响应体」的返回语义，也钉住 304/空体不被误当成 JSON。
 */
test("api 204/205 无响应体：成功删除返回 null，不把成功当解析失败", async () => {
	// 真 Response 在无体时 json() 抛 SyntaxError，这里按同样行为建模。
	const bodyless = (status) => ({
		ok: status >= 200 && status < 300,
		status,
		headers: { get: () => null },
		json: async () => {
			throw new SyntaxError("Unexpected end of JSON input");
		},
		text: async () => "",
	});
	for (const status of [204, 205]) {
		const { A, calls } = loadAnotify({ fetch: async () => bodyless(status) });
		A.saveScope({ namespace: "default" });
		assert.equal(
			await A.api(A.deletePath("/v1/namespaces/default/sources/hook", "7"), { method: "DELETE" }),
			null,
			`HTTP ${status} 的成功响应必须解析成 null`,
		);
		assert.equal(calls.filter((c) => c.path.includes("/sources/hook")).length, 1);
	}
	// 200 + 空体（网关型的成功但无内容）同样不能抛。
	const empty200 = loadAnotify({ fetch: async () => bodyless(200) });
	empty200.A.saveScope({ namespace: "default" });
	assert.equal(await empty200.A.api("/v1/namespaces/default/sources/hook", { method: "DELETE" }), null);
	// 304 不是 2xx：仍走错误分支（不能被 204 的“无体”语义顺手放过）。
	const notModified = loadAnotify({ fetch: async () => bodyless(304) });
	notModified.A.saveScope({ namespace: "default" });
	const err304 = await rejectsWith(notModified.A.api("/v1/namespaces/default/capabilities"), { status: 304 });
	assert.equal(err304.message, "HTTP 304");
});

test("api raw 模式（#938）回传 { res, status }：不消费正文，成功/失败都由页面判", async () => {
	const { A, calls } = loadAnotify({
		fetch: async () => jsonResponse({ kind: "Status", reason: "no_snapshot", message: "没有快照" }, 409),
	});
	A.saveScope({ namespace: "default" });
	const out = await A.api("/v1/namespaces/default/releases/3/yaml", { raw: true, headers: { Accept: "application/yaml" } });
	assert.equal(out.status, 409, "raw 模式不把 409 变成 reject：状态码分支归页面");
	assert.equal(out.res.status, 409);
	assert.deepEqual(plain(await out.res.json()), { kind: "Status", reason: "no_snapshot", message: "没有快照" }, "正文留给页面自己读");
	const call = calls.find((c) => c.path.includes("/yaml"));
	assert.equal(call.init.headers.Accept, "application/yaml", "调用方给的头照旧透传");
	assert.equal("raw" in call.init, false, "raw 是 A.api 的选项，不得漏进 fetch init");
});

test("#1117 api() 默认 30s 超时：挂起的请求被 AbortController 真取消，并给出可重试的超时错误", async () => {
	let seen = null;
	const run = loadAnotify({
		pathname: "/login.html",
		fetch: (path, init) => {
			seen = init;
			return new Promise((resolve, reject) => {
				const aborted = () => reject(Object.assign(new Error("The operation was aborted."), { name: "AbortError" }));
				if (init.signal.aborted) aborted();
				else init.signal.addEventListener("abort", aborted);
			});
		},
	});
	const clock = fakeClock(run);
	const pending = run.A.api("/v1/keys");
	await new Promise((resolve) => setImmediate(resolve));
	assert.deepEqual(clock.scheduled(), [30000], "默认超时必须落在建议的 15–30s 区间");
	assert.ok(seen.signal, "fetch 必须拿到 signal，否则请求只是被忽略、连接仍挂着");
	clock.next();
	await rejectsWith(pending, { status: 0, reason: "Timeout" });
	assert.equal(seen.signal.aborted, true, "超时要真的 abort，不是丢掉结果就行");
	assert.equal("timeoutMs" in seen, false, "timeoutMs 是 A.api 的选项，不得漏进 fetch init");
});

test("#1117 timeoutMs 按单次调用放宽：0 = 不限时，其它值照给", async () => {
	const run = loadAnotify({ pathname: "/login.html", fetch: () => new Promise(() => {}) });
	const clock = fakeClock(run);
	run.A.api("/v1/nodes/x", { timeoutMs: 0 }).catch(() => {});
	run.A.api("/v1/nodes/y", { timeoutMs: 5000 }).catch(() => {});
	await new Promise((resolve) => setImmediate(resolve));
	assert.deepEqual(clock.scheduled(), [5000], "0 表示这一次不限时（业务轮询自己兜底），其余值照用");
});

test("#1117 超时归到 offline 处境：文案与重试都走 errorKind，不留裸 HTTP/请求失败", async () => {
	const { A } = loadAnotify({ pathname: "/login.html" });
	const timeout = { status: 0, reason: "Timeout", message: "等待 30 秒没有响应" };
	const facts = A.errorFacts(timeout);
	assert.equal(facts.kind, "offline", "超时是「连不上服务端」的一种，不是请求失败");
	assert.equal(facts.retry, true);
	const node = A.loadErrorNode(timeout, () => {});
	const actions = b2Find(node, (n) => n && typeof n.getAttribute === "function" && n.getAttribute("data-err-action") === "retry");
	assert.equal(actions.length, 1, "超时错误必须带重试按钮，否则用户只能刷页");
});

function hangUntilAbort(init) {
	return new Promise((_resolve, reject) => {
		const onAbort = () => reject(Object.assign(new Error("The operation was aborted."), { name: "AbortError" }));
		if (!init || !init.signal) return;
		if (init.signal.aborted) onAbort();
		else init.signal.addEventListener("abort", onAbort);
	});
}

test("#1117 authed 页首屏：scope 引导挂起也到点落定，挂起的 promise 不被缓存", async () => {
	let nsCalls = 0;
	const run = loadAnotify({
		pathname: "/keys.html",
		fetch: (path, init) => {
			if (path === "/v1/namespaces") {
				nsCalls += 1;
				return hangUntilAbort(init);
			}
			return jsonResponse({ id: "usr_1" });
		},
	});
	const clock = fakeClock(run);
	const pending = run.A.api("/v1/keys");
	await new Promise((resolve) => setImmediate(resolve));
	assert.deepEqual(clock.scheduled(), [30000], "引导请求也拿到 30s 上限");
	clock.next();
	assert.deepEqual(plain(await pending), { id: "usr_1" }, "引导超时不阻塞页面：cluster 路径照常返回");
	assert.equal(nsCalls, 1);
	throwsWith(() => run.A.nsPath("capabilities"), { status: 0, reason: "Timeout" });
	const second = run.A.api("/v1/keys");
	await new Promise((resolve) => setImmediate(resolve));
	assert.equal(nsCalls, 2, "失败不缓存：下一次请求重新引导，而不是永远 pending");
	clock.next();
	await second;
});

test("#1117 authed 页会话门闩挂起：bootMe 到点自愈，请求照发且不缓存失败的 me", async () => {
	let meCalls = 0;
	const run = loadAnotify({
		pathname: "/keys.html",
		fetch: (path, init) => {
			if (path === "/v1/auth/me") {
				meCalls += 1;
				return meCalls === 1 ? hangUntilAbort(init) : jsonResponse({ id: "usr_1" });
			}
			return jsonResponse({ items: [] });
		},
	});
	run.A.saveScope({ namespace: "default" });
	const clock = fakeClock(run);
	const pending = run.A.api("/v1/keys?limit=1");
	await new Promise((resolve) => setImmediate(resolve));
	clock.next();
	assert.deepEqual(plain(await pending), { items: [] }, "门闩超时后请求照发，页面拿到数据");
	await run.A.api("/v1/keys?limit=2");
	assert.equal(meCalls, 2, "门闩失败不缓存：下一次请求重探 me");
});

test("#1117 超时覆盖正文读取：200 头到了、正文不来也不再永久 loading", async () => {
	const headersThenHang = (init) => {
		const body = () => hangUntilAbort(init);
		return { ok: true, status: 200, headers: { get: () => null }, text: body, json: body, blob: body };
	};
	const plainRun = loadAnotify({ pathname: "/login.html", fetch: (_p, init) => headersThenHang(init) });
	const clock = fakeClock(plainRun);
	const pending = plainRun.A.api("/v1/nodes/x");
	await new Promise((resolve) => setImmediate(resolve));
	assert.deepEqual(clock.scheduled(), [30000], "正文读取共享同一个定时器窗口");
	clock.next();
	await rejectsWith(pending, { status: 0, reason: "Timeout" });

	const rawRun = loadAnotify({ pathname: "/login.html", fetch: (_p, init) => headersThenHang(init) });
	const rawClock = fakeClock(rawRun);
	const rawPending = rawRun.A.api("/v1/nodes/y", { raw: true, read: (r) => r.text() });
	await new Promise((resolve) => setImmediate(resolve));
	rawClock.next();
	await rejectsWith(rawPending, { status: 0, reason: "Timeout" });
	assert.deepEqual(rawClock.scheduled(), [], "结算后定时器已清");
});

test("#1117 raw 的 read 在超时窗口内把正文交给页面：{ res, status, body }", async () => {
	const run = loadAnotify({
		pathname: "/login.html",
		fetch: async () => ({ ok: false, status: 409, headers: { get: () => null }, text: async () => '{"reason":"no_snapshot"}' }),
	});
	const out = await run.A.api("/v1/x", { raw: true, read: (r) => r.text() });
	assert.equal(out.status, 409);
	assert.equal("read" in run.calls[0].init, false, "read 是 A.api 的选项，不得漏进 fetch init");
	assert.equal(out.body, '{"reason":"no_snapshot"}', "正文随结果一起回来，页面不再自己 await 一次无上限的 res.text()");
	const err = await run.A.errorFrom(out.res, out.body);
	assert.equal(err.status, 409);
	assert.equal(err.reason, "no_snapshot", "已读完的正文仍能折成 api() 同形状错误");
});

test("#1117 timeoutMs 笔误不静默关掉上限：null/空串/负数/非数字都回到默认 30s", async () => {
	for (const bad of [null, "", -1, NaN, "5000"]) {
		const run = loadAnotify({ pathname: "/login.html", fetch: (_p, init) => hangUntilAbort(init) });
		const clock = fakeClock(run);
		run.A.api("/v1/nodes/x", { timeoutMs: bad }).catch(() => {});
		await new Promise((resolve) => setImmediate(resolve));
		assert.deepEqual(clock.scheduled(), [30000], `timeoutMs=${String(bad)} 必须回到默认超时`);
	}
});

test("#1117 不足 1 秒的超时也说「1 秒」，不说「0 秒」", async () => {
	const run = loadAnotify({ pathname: "/login.html", fetch: (_p, init) => hangUntilAbort(init) });
	const clock = fakeClock(run);
	const pending = run.A.api("/v1/nodes/x", { timeoutMs: 400 });
	await new Promise((resolve) => setImmediate(resolve));
	assert.deepEqual(clock.scheduled(), [400]);
	clock.next();
	const err = await rejectsWith(pending, { status: 0, reason: "Timeout" });
	assert.equal(err.message, "等待 1 秒没有响应");
});

test("#1117 调用方 signal 与超时接同一个 controller：外部取消不算超时", async () => {
	const run = loadAnotify({ pathname: "/login.html", fetch: (_p, init) => hangUntilAbort(init) });
	const clock = fakeClock(run);
	const ac = new AbortController();
	const pending = run.A.api("/v1/nodes/x", { signal: ac.signal });
	await new Promise((resolve) => setImmediate(resolve));
	assert.deepEqual(clock.scheduled(), [30000]);
	ac.abort();
	const err = await rejectsWith(pending);
	assert.equal(err.reason, undefined, "外部取消不是超时，不得伪装成 offline");
	assert.equal(err.name, "AbortError");
	assert.deepEqual(clock.scheduled(), [], "结算后定时器已清");
});

test("#1117 登出挂起也到点落定：超时仍把用户送回登录页", async () => {
	const run = loadAnotify({
		pathname: "/keys.html",
		fetch: (path, init) => (path === "/v1/auth/logout" ? hangUntilAbort(init) : jsonResponse({ id: "usr_1" })),
	});
	run.A.saveScope({ namespace: "default" });
	const clock = fakeClock(run);
	run.A.logout();
	await new Promise((resolve) => setImmediate(resolve));
	clock.next();
	for (let i = 0; i < 3; i += 1) await new Promise((resolve) => setImmediate(resolve));
	assert.equal(run.location.href, "login.html");
});

test("loadErrorNode 把 reason 交给 errorKind：409 in_flight_tasks 是「还有任务在跑」，不再冒充「内容已被改过」", () => {
	const { A } = loadAnotify();
	const busy = A.loadErrorNode({ status: 409, reason: "in_flight_tasks", message: "还有任务在跑，不能卸载" }, () => {});
	assert.match(errText(busy), /还有任务在跑/, "标题走 in_flight_tasks 分级");
	assert.doesNotMatch(errText(busy), /内容已被别人改过/);
	assert.ok(errText(busy).includes("还有任务在跑，不能卸载"), "服务端原文单独成叶子");
	assert.equal(
		b2Find(busy, (n) => n && typeof n.getAttribute === "function" && n.getAttribute("data-err-action") === "retry").length,
		0,
		"retry:false 的分级不给重试（重新加载永远不会成功）",
	);
	const conflict = A.loadErrorNode({ status: 409, message: "版本旧了" }, () => {});
	assert.match(errText(conflict), /内容已被别人改过/, "不带 reason 的 409 仍是原分级");
	assert.equal(
		b2Find(conflict, (n) => n && typeof n.getAttribute === "function" && n.getAttribute("data-err-action") === "retry").length,
		1,
	);
});

test("#1123 errorLine：内联状态行只给人话，reason/message/状态码不上屏；CAS 撞车用「草稿保留」那句", () => {
	const { A } = loadAnotify();
	assert.equal(
		A.errorLine({ status: 409, reason: "resource_version_conflict", message: "resource version conflict: want 7 got 3" }),
		"内容已被别处修改，草稿完整保留。请先刷新再重试，不会自动覆盖。",
		"CAS 撞车翻成「草稿还在」这句（与 node/nodes/namespace 三页共用同一键）",
	);
	const forbidden = A.errorLine({ status: 403, reason: "forbidden", message: "permission denied: policy ns-read rejected" });
	assert.match(forbidden, /你没有权限执行这个操作/, "403 说清是权限问题，并给出去找谁");
	assert.doesNotMatch(forbidden, /forbidden|permission denied|403/, "机器原文与状态码不进给用户读的那句话");
	const server = A.errorLine({ status: 500, reason: "internal", message: "pq: duplicate key value" });
	assert.match(server, /服务端出错/, "5xx 走 errorKind 的 server 分级");
	assert.doesNotMatch(server, /pq: duplicate key value|internal|500/, "库层原文只进复制详情 / data-reason");
	assert.match(A.errorLine({ status: 0, reason: "Timeout", message: "等待 30 秒没有响应" }), /连不上服务端/, "超时仍是 offline 处境");
	assert.match(A.errorLine({ status: 0, message: "Failed to fetch" }), /连不上服务端/, "传输层失败仍落 offline，用户看到的是网络处方");
	assert.match(A.errorLine(null), /请求失败/, "空错误也给一句人话，不抛错");
});

test("#1123 errorLine 对客户端自己抛的错误（没有 status 形状）直接说它的 message：前置条件没满足不是「稍后再试」", () => {
	const { A } = loadAnotify();
	const blocked = A.errorLine(new Error("源配置没读到，现在保存会覆盖已有配置，已阻止"));
	assert.equal(blocked, "源配置没读到，现在保存会覆盖已有配置，已阻止", "源编辑器闸门抛的 Sentence 原样上屏（e2e POLL-EDIT-12 靠「已阻止」定位）");
	assert.doesNotMatch(blocked, /请求失败|稍后再试/, "「前置条件没满足」不能被降级成「稍后再试」——重试永远没用");
	const yaml = A.errorLine(new Error("草稿 YAML 解析不了：第 3 行第 5 列"));
	assert.equal(yaml, "草稿 YAML 解析不了：第 3 行第 5 列", "草稿 YAML 解析失败说的是自己的输入问题");
	const ttl = A.errorLine(new Error("请输入不小于 0 的整数秒"));
	assert.equal(ttl, "请输入不小于 0 的整数秒", "后台 TTL 校验失败指出是哪个输入不对");
	assert.equal(A.errorLine("单独的字符串错误"), "单独的字符串错误", "裸字符串形态的客户端错误同样原样给");
});

test("#1123 配置页、后台页与源编辑器不再把机器原文直接上屏", () => {
	const scriptOf = (page) => {
		const html = readFileSync(path.join(ROOT, "web-src/pages/" + page), "utf8");
		return html.slice(html.indexOf('{{define "script"}}'));
	};
	for (const page of ["namespace.html", "node.html", "nodes.html", "admin.html"]) {
		const script = scriptOf(page);
		assert.doesNotMatch(script, /const errorText = /, page + " 不再留一份页内 errorText（#1123：逐字相同的直拼副本）");
		assert.doesNotMatch(script, /\+ ': ' \+ (?:\(e\.(?:reason|message)|detail)/, page + " 不得把 reason/message 拼进状态行");
	}
	assert.match(scriptOf("node.html"), /varsSetState\(reasonText\(e\), true\)/, "node.html 的 vars 保存走页内 reasonText");
	assert.match(scriptOf("node.html"), /'yaml_invalid'\) : reasonText\(e\)/, "node.html 的 YAML 保存走页内 reasonText");
	assert.match(scriptOf("node.html"), /A\.toast\(reasonText\(e\), 'error'\)/, "node.html 的 YAML 读取失败走 reasonText（不拼机器原文）");
	assert.match(
		scriptOf("node.html"),
		/replaceChildren\(make\('p', 'c2-note is-error', reasonText\(e\)\)\)/,
		"node.html 的配置摘要读取失败走 reasonText",
	);
	const ns = scriptOf("namespace.html");
	assert.match(ns, /msg\('namespace-state', t\('saved'\) \+ ' · ' \+ A\.errorLine\(refreshed\.error\), true\)/, "命名空间页刷新失败接共享 errorLine");
	assert.match(scriptOf("nodes.html"), /message\('reg-error', A\.errorLine\(e\), true\)/, "节点页登记失败接共享 errorLine");
	assert.match(scriptOf("admin.html"), /msg\('system-state', A\.errorLine\(e\), true\)/, "后台系统配置页接共享 errorLine");
	const sources = scriptOf("sources.html");
	assert.match(sources, /A\.errorLine\(err\)/, "源列表页的行内动作错误也接共享 errorLine");
	assert.doesNotMatch(sources, /\[err\.reason,err\.message\]/, "源列表页不再把 reason: message 拼进 #action-error");
	assert.match(sources, /if\(facts\.copy\)p\.title=facts\.copy/, "#action-error 的机器事实只进 title（排障出口）");
	const editor = readFileSync(path.join(ROOT, "web/source-editor.js"), "utf8");
	assert.doesNotMatch(
		editor,
		/\[err\.reason,err\.message\]/,
		"保存/试运行失败不再直拼 reason/message（读不到配置那句按 e2e POLL-EDIT-11 仍要带传输层原因，走 pollLoadFailed）",
	);
	assert.match(editor, /A\.errorLine\(err\)/, "源编辑器的错误提示走共享 errorLine");
	assert.match(editor, /if\(facts\.copy\)p\.title=facts\.copy/, "#form-result 的机器事实只进 title（排障出口，上了屏就是协议串）");
	assert.match(
		editor,
		/if\(!A\.isConflict\(err\)\)\$\("form-result"\)\.append\(el\("p","field-hint",t\("draft_preserved"\)\)\)/,
		"CAS 撞车不再叠一句同义的 draft_preserved（errorLine 已写了草稿完整保留），该 hint 只留给 resource_version_required",
	);
	assert.equal(
		(editor.match(/A\.toast\(A\.errorLine\(err\),"error"\)/g) || []).length,
		2,
		"保存失败与试运行失败两条 toast 都走 errorLine",
	);
	assert.doesNotMatch(editor, /"secretSet: "\s*\+/, "凭据是否已设只用人话（字段名 + 布尔值是调试值，不算状态行）");
	assert.match(editor, /source_detail\.secret_set_yes/, "与源详情页共用同一句 secret_set 文案");
});

test("#1123 e2e 对 CAS 上屏文本的断言与 locale 无关：人话非空且不夹协议串，机器事实只读 .source-error 的 title", () => {
	const { A, sandbox } = loadAnotify();
	const err = { status: 409, reason: "resource_version_conflict", message: "resource version conflict: want 7 got 3" };
	const facts = A.errorFacts(err);
	assert.ok(facts.copy.includes("reason: resource_version_conflict"), "机器事实必须留在复制详情里，e2e 的 title 断言才有东西可读");
	const fixture = readFileSync(path.join(ROOT, "scripts/e2e/fixtures/f3/f3-source.mjs"), "utf8");
	for (const box of ["#form-result", "#action-error"]) {
		assert.ok(
			fixture.includes(`document.querySelector('${box} .source-error')?.title || '').includes('resource_version_conflict')`),
			box + " 的 CAS 断言读 .source-error 的 title（机器事实，locale 中立）",
		);
		assert.ok(fixture.includes(`await casHuman(page, '${box}')`), box + " 的人话断言走 casHuman（读上屏文本，不写死文案）");
	}
	const helper = fixture.slice(fixture.indexOf("async function casHuman("));
	const body = helper.slice(0, helper.indexOf("\n}"));
	assert.match(body, /locator\(box \+ ' \.source-error'\)\.evaluate/, "人话取自 .source-error 自己的 textContent");
	assert.match(body, /assert\.ok\(seen\.human,/, "人话不能为空");
	assert.match(body, /doesNotMatch\(seen\.human, \/resource_version_conflict\|status:\|reason:/, "人话里夹了机器事实就红");
	for (const lang of LANGS) {
		const entries = parseLocale(readFileSync(path.join(ROOT, "web-src/locales", lang + ".yaml"), "utf8"), lang).entries;
		sandbox.AnotifyI18n = Object.fromEntries([...entries].map(([k, v]) => [k, v.value]));
		const human = A.errorLine(err);
		assert.ok(human.length > 10, lang + " 的 CAS 人话有文案");
		assert.doesNotMatch(human, /resource_version_conflict/, lang + " 的人话里没有协议串");
		assert.ok(!fixture.includes(human), lang + " 的整句人话不得写进夹具（写死一句就只在那一语言下成立）");
		const clause = human.split(/[，,;；—]/)[0].trim();
		assert.ok(clause.length > 3 && !fixture.includes(clause), lang + " 的首句片段也不得写进夹具：" + clause);
	}
	assert.doesNotMatch(
		fixture,
		/#(?:form-result|action-error)'\)\.textContent\.includes\('resource_version_conflict'\)/,
		"协议串不再出现在上屏文本的断言里",
	);
});

test("login classifyFailure 认 reason=Timeout：超时落 offline，不冒充「服务端错误（HTTP 5xx）」", () => {
	const source = readFileSync(path.join(ROOT, "web-src/pages/login.html"), "utf8");
	const start = source.indexOf("function classifyFailure(");
	const fn = source.slice(start, source.indexOf("// 后端不可用"));
	assert.ok(start > 0 && fn.includes("classifyFailure"), "从登录页真实源码里取 classifyFailure");
	const ctx = vm.createContext({});
	vm.runInContext(fn, ctx);
	const classify = (arg) => vm.runInContext(`classifyFailure(${arg})`, ctx);
	assert.equal(classify('({status:0,reason:"Timeout",message:"等待 30 秒没有响应"})'), "offline", "超时与 errorKind 的口径一致");
	assert.equal(classify("new TypeError('Failed to fetch')"), "offline");
	assert.equal(classify("({status:500,message:'boom'})"), "server");
	assert.equal(classify("({status:400,message:'用户名已存在'})"), "rejected", "4xx 仍是后端明确拒绝");
});


test("公开页（login）raw 401 不跳转、只回状态码", async () => {
	const { A, hrefWrites, location } = loadAnotify({
		fetch: async () => jsonResponse({ error: "未登录" }, 401),
		pathname: "/login.html",
	});
	const results = await Promise.all([
		A.api("/v1/auth/me", { raw: true }),
		A.api("/v1/auth/login", { raw: true, method: "POST", body: "{}" }),
	]);
	assert.deepEqual(results.map((r) => r.status), [401, 401], "公开页从 401 正文里读具体原因，不由 api 抛掉");
	assert.equal(hrefWrites(), 0, "公开页（login）不写 location.href");
	assert.equal(location.href, "");
});

test("authed 页 raw 模式不绕开会话门闩：并发 401 只跳一次登录页，且都以 HTTP 401 失败", async () => {
	const { A, hrefWrites, location } = loadAnotify({
		fetch: async () => jsonResponse({ message: "unauthorized" }, 401),
		pathname: "/keys.html",
		anotifyPages: LOGIN_NEXT_PAGES,
	});
	A.saveScope({ namespace: "default" });
	const results = await Promise.allSettled([
		A.api("/v1/keys?limit=20", { raw: true }),
		A.api("/v1/auth/me", { raw: true }),
	]);
	assert.deepEqual(results.map((r) => r.status), ["rejected", "rejected"], "会话门闩在 raw 之前，不把未登录当成功");
	for (const r of results) assert.equal(r.reason.status, 401);
	assert.equal(hrefWrites(), 1, "两个并发 raw 401 只允许写一次 location.href");
	assert.equal(location.href, "login.html?next=keys.html");
});

test("errorFrom 把 raw 的 Response 折回 api() 同形状错误（message/reason/status/requestId）", async () => {
	const { A } = loadAnotify({
		fetch: async () => ({
			ok: false,
			status: 409,
			headers: { get: (h) => (h === "X-Request-Id" ? "rid-938" : null) },
			json: async () => ({ kind: "Status", reason: "resource_version_conflict", message: "版本旧了，先重载", details: { current: { resourceVersion: "9" } } }),
		}),
	});
	A.saveScope({ namespace: "default" });
	const { res } = await A.api("/v1/namespaces/default/capabilities/a", { raw: true, method: "PUT", body: "{}" });
	const err = await A.errorFrom(res);
	assert.equal(err.message, "版本旧了，先重载");
	assert.equal(err.status, 409);
	assert.equal(err.reason, "resource_version_conflict");
	assert.equal(err.requestId, "rid-938");
	assert.equal(err.currentResourceVersion, "9");
});

test("api 错误文案（#587/#611）：Status.message 优先、扁平 error 原样、嵌套对象不印 [object Object]、非 JSON 退回 HTTP <status>", async () => {
	const cases = [
		[{ kind: "Status", status: "Failure", code: 400, reason: "bad_request", message: "当前密码不正确" }, 400, "当前密码不正确"],
		[{ message: "Status 的话", error: "扁平的话" }, 400, "Status 的话"],
		[{ error: "至少保留一种登录方式：请先设置密码，再删除最后一个 Passkey。" }, 409, "至少保留一种登录方式：请先设置密码，再删除最后一个 Passkey。"],
		[{ error: "auth: 至少保留一种登录方式：请先添加 Passkey 再移除密码" }, 409, "至少保留一种登录方式：请先添加 Passkey 再移除密码"],
		[{ kind: "Status", status: "Failure", code: 403, reason: "Forbidden", message: "auth: 这个凭据是本次登录后新设的，请退出后重新登录再试" }, 403, "这个凭据是本次登录后新设的，请退出后重新登录再试"],
		[{ error: { code: "upstream", message: "bad gateway from proxy" } }, 502, "bad gateway from proxy"],
		[{ message: "", error: "" }, 400, "HTTP 400"],
	];
	for (const [body, status, message] of cases) {
		const { A } = loadAnotify({ fetch: async () => jsonResponse(body, status) });
		A.saveScope({ namespace: "default" });
		await rejectsWith(A.api("/v1/keys"), { message, status });
	}
	const nested = loadAnotify({ fetch: async () => jsonResponse({ error: { code: "upstream" } }, 502) });
	nested.A.saveScope({ namespace: "default" });
	const odd = await rejectsWith(nested.A.api("/v1/keys"), { status: 502 });
	assert.equal(odd.message, '{"code":"upstream"}', "没有 message 的对象就截断 JSON，而不是 String(obj)");
	assert.doesNotMatch(odd.message, /\[object Object\]/);
	for (const status of [502, 500]) {
		const { A } = loadAnotify({
			fetch: async () => ({
				ok: false,
				status,
				headers: { get: () => null },
				json: async () => {
					throw new SyntaxError("Unexpected token < in JSON");
				},
			}),
		});
		A.saveScope({ namespace: "default" });
		await rejectsWith(A.api("/v1/keys"), { message: "HTTP " + status, status });
	}
	const empty = loadAnotify({ fetch: async () => jsonResponse(null, 500) });
	empty.A.saveScope({ namespace: "default" });
	await rejectsWith(empty.A.api("/v1/keys"), { message: "HTTP 500", status: 500 });
});

test("公开页（login/passkey-enroll）不做 scope 引导：api 不白打 /v1/namespaces", async () => {
	for (const pathname of ["/login.html", "/passkey-enroll.html"]) {
		const { A, calls } = loadAnotify({ pathname, fetch: async () => jsonResponse({ ok: true }) });
		assert.equal(A.readScope().namespace, undefined, "前置：scope 为空");
		await A.api("/v1/auth/login", { method: "POST", body: "{}" });
		assert.deepEqual(calls.map((c) => c.path), ["/v1/auth/login"], `${pathname} 没有会话可引导，不该多打一条 401`);
	}
});

/* ------------------------------------------------------------------ *
 * 列表严格性：itemsOf / apiList / warningsOf
 * ------------------------------------------------------------------ */

test("itemsOf 严格只认 items 数组", () => {
	const { A } = loadAnotify();
	assert.deepEqual(plain(A.itemsOf({ kind: "CapabilityList", items: [{ name: "a" }] })), [
		{ name: "a" },
	]);
	throwsWith(() => A.itemsOf([{ name: "a" }]), { reason: "malformed_list" });
	throwsWith(() => A.itemsOf({ namespaces: [] }), { reason: "malformed_list" });
	throwsWith(() => A.itemsOf({ items: {} }), { reason: "malformed_list" });
	throwsWith(() => A.itemsOf(null), { reason: "malformed_list" });
});

test("deploymentsOf 只认裸 {deployments} 投影（*List 信封是畸形，不是空列表）", () => {
	const { A } = loadAnotify();
	// 契约（resource.yaml · DeploymentList）：裸投影，没有 apiVersion/kind/items。
	assert.deepEqual(plain(A.deploymentsOf({ deployments: [{ id: "dep_a" }] })), [
		{ id: "dep_a" },
	]);
	// 空列表是 []（服务端保证不是 null）—— 合法，不是错误。
	assert.deepEqual(plain(A.deploymentsOf({ deployments: [] })), []);
	// 把 *List 信封 / 旧 v3 形状给它都是畸形：不静默当空。
	throwsWith(
		() => A.deploymentsOf({ kind: "DeploymentList", items: [{ id: "dep_a" }] }),
		{ reason: "malformed_list" },
	);
	throwsWith(() => A.deploymentsOf({ deployments: null }), { reason: "malformed_list" });
	throwsWith(() => A.deploymentsOf(null), { reason: "malformed_list" });
});

test("apiList 返回 {items,warnings}，畸形列表抛 malformed_list", async () => {
	const list = {
		apiVersion: "anotify/v1",
		kind: "SourceList",
		metadata: {},
		items: [{ metadata: { name: "hook" } }],
		warnings: [{ code: "unreachable", message: "node unreachable" }],
	};
	const okLoad = loadAnotify({ fetch: async () => jsonResponse(list) });
	okLoad.A.saveScope({ namespace: "default" });
	const out = await okLoad.A.apiList("/v1/namespaces/default/sources");
	assert.equal(plain(out.items).length, 1);
	assert.equal(plain(out.warnings)[0].code, "unreachable");

	const v3 = loadAnotify({ fetch: async () => jsonResponse({ namespaces: [] }) });
	v3.A.saveScope({ namespace: "default" });
	await rejectsWith(v3.A.apiList("/v1/namespaces/default/sources"), {
		reason: "malformed_list",
	});

	const notList = loadAnotify({
		fetch: async () =>
			jsonResponse({ apiVersion: "anotify/v1", kind: "Source", metadata: {}, spec: {} }),
	});
	notList.A.saveScope({ namespace: "default" });
	await rejectsWith(notList.A.apiList("/v1/namespaces/default/sources"), {
		reason: "malformed_list",
	});
});

test("warningsOf 缺省 []，statusOf/readyOf/conditionOf 走 status", () => {
	const { A } = loadAnotify();
	assert.deepEqual(plain(A.warningsOf({ items: [] })), []);
	assert.deepEqual(plain(A.warningsOf({ warnings: [{ code: "x" }] })), [{ code: "x" }]);

	const res = { status: { ready: true, conditions: [{ type: "Implemented", status: "True" }] } };
	assert.equal(A.statusOf(res).ready, true);
	assert.equal(A.readyOf(res), true);
	assert.equal(A.readyOf({}), false);
	assert.equal(A.conditionOf(res, "Implemented").status, "True");
	assert.equal(A.conditionOf(res, "Deployed"), null);
	assert.deepEqual(plain(A.statusOf({})), {});
});

/* ------------------------------------------------------------------ *
 * 写路径：writable / withResourceVersion / deletePath
 * ------------------------------------------------------------------ */

const CAP_RES = {
	apiVersion: "anotify/v1",
	kind: "Capability",
	metadata: {
		name: "fixer",
		namespace: "default",
		uid: "cap_1",
		version: 3,
		resourceVersion: "1841",
		creationTimestamp: "2024-01-01T00:00:00Z",
		displayName: "修 bug",
	},
	spec: { run: { entrypoint: "main.sh" }, next: ["analyze@2"] },
	status: { ready: true, conditions: [{ type: "Implemented", status: "True" }] },
};

test("writable 剥离 status；create 再剥离 uid/resourceVersion/creationTimestamp", () => {
	const { A } = loadAnotify();

	const patch = A.writable(CAP_RES);
	assert.equal(patch.status, undefined, "PATCH 不得带 status");
	assert.equal(patch.metadata.uid, "cap_1", "更新时保留 uid（服务端字段原样回去无害）");
	assert.equal(patch.metadata.resourceVersion, "1841");
	assert.equal(patch.metadata.name, "fixer");
	assert.equal(patch.metadata.namespace, "default");
	assert.equal(patch.metadata.version, 3);
	assert.equal(patch.metadata.displayName, "修 bug");
	assert.equal(patch.spec.run.entrypoint, "main.sh");

	const create = A.writable(CAP_RES, { create: true });
	assert.equal(create.status, undefined);
	assert.equal(create.metadata.uid, undefined);
	assert.equal(create.metadata.resourceVersion, undefined);
	assert.equal(create.metadata.creationTimestamp, undefined);
	assert.equal(create.metadata.name, "fixer");
	assert.equal(create.metadata.namespace, "default");
	assert.equal(create.metadata.version, 3);

	// 深拷贝：改提交体不能污染编辑中的原对象
	create.spec.run.entrypoint = "changed.sh";
	assert.equal(CAP_RES.spec.run.entrypoint, "main.sh");
});

test("withResourceVersion 注入 metadata.resourceVersion，缺失抛 resource_version_required", () => {
	const { A } = loadAnotify();
	const body = { metadata: { name: "fixer" }, spec: {} };
	const out = A.withResourceVersion(body, "1841");
	assert.equal(out.metadata.resourceVersion, "1841");
	assert.equal(out.metadata.name, "fixer");
	assert.equal(body.metadata.resourceVersion, undefined, "不得改写调用方对象");

	const noMeta = A.withResourceVersion({ spec: {} }, 7);
	assert.equal(noMeta.metadata.resourceVersion, "7");

	throwsWith(() => A.withResourceVersion(body, ""), {
		reason: "resource_version_required",
	});
	throwsWith(() => A.withResourceVersion(body, null), {
		reason: "resource_version_required",
	});
});

test("deletePath 用 ?resourceVersion= 编码，缺失 rv 抛错", () => {
	const { A } = loadAnotify();
	assert.equal(
		A.deletePath("/v1/namespaces/default/sources/hook", "1841"),
		"/v1/namespaces/default/sources/hook?resourceVersion=1841",
	);
	assert.equal(
		A.deletePath("/v1/nodes/n1", "a b/c"),
		"/v1/nodes/n1?resourceVersion=a%20b%2Fc",
	);
	assert.equal(
		A.deletePath("/v1/nodes/n1?x=1", "7"),
		"/v1/nodes/n1?x=1&resourceVersion=7",
	);
	throwsWith(() => A.deletePath("/v1/nodes/n1", ""), {
		reason: "resource_version_required",
	});
});

test("parseJSON 成功返回对象；失败给出可显示错误并保留原文", () => {
	const { A } = loadAnotify();
	assert.deepEqual(plain(A.parseJSON('{"a":1}', "spec.params")), { a: 1 });

	const err = throwsWith(() => A.parseJSON("{oops", "spec.params"), {
		reason: "invalid_json",
	});
	assert.match(err.message, /spec\.params/);
	assert.equal(err.text, "{oops", "原文必须留着（页面不清空输入框）");
});

/* ------------------------------------------------------------------ *
 * 模型：capability / source / playbook / receipt / installGroup
 * ------------------------------------------------------------------ */

const CAP_STATUS = {
	ready: true,
	version: 3,
	digest: "sha256:abc",
	conditions: [
		{ type: "Implemented", status: "True", reason: "Ready", message: "" },
		{ type: "NodesAvailable", status: "False", reason: "NoNode", message: "" },
		{ type: "DownstreamResolved", status: "True", reason: "Resolved", message: "" },
		{ type: "Deployed", status: "False", reason: "NotDeployed", message: "" },
	],
	nodes: [{ name: "node-a", state: "deployed", extra: "ignored" }],
	resolved: {
		next: [
			{
				name: "analyze",
				version: 2,
				digest: "sha256:next",
				ready: true,
				params: { required: ["repo"] },
				missing: false,
			},
			{ name: "ghost", version: 1, missing: true, reason: "NotFound" },
		],
	},
	observed: {
		taskId: "task-1",
		emits: [{ eventType: "webhook" }],
		pruned: [{ reason: "no_target" }],
		tasks: { "task-1": 2 },
	},
	installedFrom: "delivery",
};

test("model.capability 读 v4 信封：conditions/nodes/resolved.next/observed 明细", () => {
	const { A } = loadAnotify();
	const res = Object.assign({}, CAP_RES, { status: CAP_STATUS });
	const m = plain(A.model.capability(res));

	assert.equal(m.name, "fixer");
	assert.equal(m.namespace, "default");
	assert.equal(m.version, 3);
	assert.equal(m.displayName, "修 bug");
	assert.equal(m.resourceVersion, "1841");
	assert.equal(m.spec.next[0], "analyze@2");
	assert.equal(m.ready, true);
	assert.equal(m.conditions.length, 4);
	assert.equal(m.conditions[3].type, "Deployed");
	assert.deepEqual(m.nodes, [{ name: "node-a", state: "deployed" }]);
	assert.deepEqual(
		m.resolvedNext,
		[
			{
				name: "analyze",
				version: 2,
				digest: "sha256:next",
				ready: true,
				params: { required: ["repo"] },
				missing: false,
			},
			{ name: "ghost", version: 1, missing: true, reason: "NotFound" },
		],
		"resolved.next 必须保留条目明细（digest/ready/params/reason），不只三个字段",
	);
	assert.equal(m.observed.taskId, "task-1");
	assert.equal(m.observed.emits.length, 1);
	assert.equal(m.observed.pruned[0].reason, "no_target");
	assert.equal(m.observed.tasks["task-1"], 2);
	assert.equal(m.installedFrom, "delivery");

	assert.equal(A.conditionOf(res, "Deployed").status, "False");
	assert.equal(A.conditionOf(res, "Missing"), null);
});

test("model 对空对象/缺字段不抛，给 null 或 []", () => {
	const { A } = loadAnotify();
	const cap = plain(A.model.capability({}));
	assert.equal(cap.name, null);
	assert.deepEqual(cap.conditions, []);
	assert.deepEqual(cap.nodes, []);
	assert.deepEqual(cap.resolvedNext, []);
	assert.deepEqual(cap.observed, { taskId: null, emits: [], pruned: [], tasks: {} });
	assert.equal(cap.ready, false);
});

const SOURCE_RES = {
	apiVersion: "anotify/v1",
	kind: "Source",
	metadata: {
		name: "hook",
		namespace: "default",
		resourceVersion: "77",
		displayName: "Webhook 入口",
	},
	spec: {
		kind: "webhook",
		enabled: true,
		config: {
			hookUrl: "https://hub.example/v1/hooks/tok_abc",
			secretSet: true,
			// 故意塞进响应：模型必须逐字段投影，绝不整体展开 config
			token: "tok_secret_value",
			secret: "hmac_secret_value",
			payloadSchema: { type: "object", properties: { repo: { type: "string" } } },
			sample: { repo: "a/b" },
		},
		targets: [{ capability: "fixer", params: { repo: "$(payload.repo)" } }],
	},
	status: {
		hookUrl: "https://hub.example/v1/hooks/tok_abc",
		health: "ok",
		lastFiredAt: "2024-01-02T00:00:00Z",
		nextFireAt: null,
		targetsResolved: true,
		installedFrom: null,
	},
};

test("model.source 读投影：hookUrl/secretSet/payloadSchema，绝不含 token/secret", () => {
	const { A } = loadAnotify();
	const m = plain(A.model.source(SOURCE_RES));

	assert.equal(m.name, "hook");
	assert.equal(m.kind, "webhook");
	assert.equal(m.enabled, true);
	assert.equal(m.resourceVersion, "77");
	assert.equal(m.config.hookUrl, "https://hub.example/v1/hooks/tok_abc");
	assert.equal(m.config.secretSet, true);
	assert.equal(m.config.payloadSchema.properties.repo.type, "string");
	assert.deepEqual(m.config.sample, { repo: "a/b" });
	assert.equal(m.config.expr, null);
	assert.equal(m.config.tz, null);
	assert.equal(m.targets[0].params.repo, "$(payload.repo)");
	assert.equal(m.health, "ok");
	assert.equal(m.lastFiredAt, "2024-01-02T00:00:00Z");
	assert.equal(m.nextFireAt, null);
	// 契约 api-conventions §7.2：boolean，不是解析后的数组
	assert.equal(m.targetsResolved, true);
	assert.equal(typeof m.targetsResolved, "boolean");

	const keys = [...keysDeep(m)];
	assert.ok(!keys.includes("token"), "模型里不得出现 token 字段");
	assert.ok(!keys.includes("secret"), "模型里不得出现 secret 字段");
	const dumped = JSON.stringify(m);
	assert.ok(!dumped.includes("tok_secret_value"), "不得回显 token 值");
	assert.ok(!dumped.includes("hmac_secret_value"), "不得回显 secret 值");

	const empty = plain(A.model.source({}));
	assert.equal(empty.kind, null);
	assert.equal(empty.config.hookUrl, null);
	assert.deepEqual(empty.targets, []);
	assert.equal(empty.targetsResolved, false, "缺字段给 false（不是 []）");
});

const POLL_SOURCE_RES = {
	apiVersion: "anotify/v1",
	kind: "Source",
	metadata: { name: "feed", namespace: "default", resourceVersion: "9" },
	spec: {
		kind: "poll",
		enabled: true,
		config: {
			url: "https://api.example.com/feed",
			headers: { Accept: "application/json" }, // 故意塞进读响应：headers 可能夹带凭据、secretRef 只是引用，两者都不进模型
			secretRef: { name: "gh", header: "Authorization" },
			schedule: { expr: "*/5 * * * *", tz: "UTC" },
			timeoutMs: 5000,
			maxItems: 20,
			envelope: { items: ".", type: { pointer: "type" }, deliveryId: { pointer: "id" }, payload: { whole: true } },
		},
		targets: [],
	},
	status: {
		health: "ok",
		lastPollAt: "2024-05-01T00:00:00Z",
		nextFireAt: "2024-05-01T00:05:00Z",
		consecutiveFailures: 2,
		skippedOverlaps: 1,
		cursor: 'W/"abc"',
		lastError: "boom",
		targetsResolved: true,
	},
};

test("model.source 的 poll 面：url/schedule/timeoutMs/maxItems/envelope 逐个投影，headers 与 secretRef 不进来", () => {
	const { A } = loadAnotify();
	const m = plain(A.model.source(POLL_SOURCE_RES));
	assert.equal(m.kind, "poll");
	assert.equal(m.config.url, "https://api.example.com/feed");
	assert.deepEqual(m.config.schedule, { expr: "*/5 * * * *", tz: "UTC" });
	assert.equal(m.config.timeoutMs, 5000);
	assert.equal(m.config.maxItems, 20);
	assert.equal(m.config.envelope.items, ".");
	assert.equal(m.config.envelope.type.pointer, "type");
	assert.equal(m.config.envelope.deliveryId.pointer, "id");
	assert.equal(m.config.envelope.payload.whole, true);
	assert.equal(m.lastPollAt, "2024-05-01T00:00:00Z");
	assert.equal(m.nextFireAt, "2024-05-01T00:05:00Z");
	assert.equal(m.consecutiveFailures, 2);
	assert.equal(m.skippedOverlaps, 1);
	assert.equal(m.cursor, 'W/"abc"');
	assert.equal(m.lastError, "boom");
	const keys = [...keysDeep(m)];
	for (const absent of ["headers", "secretRef", "token", "secret"])
		assert.ok(!keys.includes(absent), "模型里不得出现 " + absent);

	const bare = plain(A.model.source({ spec: { kind: "poll" }, status: {} }));
	assert.equal(bare.config.url, null);
	assert.equal(bare.config.schedule, null);
	assert.equal(bare.config.timeoutMs, null);
	assert.equal(bare.config.maxItems, null);
	assert.equal(bare.config.envelope, null);
	assert.equal(bare.lastError, null);
});

test("sourceKindLabel：有词条用词条，未知 kind 回落原值，空值给 —（不出空白/undefined）", () => {
	const { A, sandbox } = loadAnotify();
	sandbox.AnotifyI18n = {
		"sources.kind.cron": "定时器",
		"sources.kind.webhook": "Webhook",
		"sources.kind.manual": "手动",
		"sources.kind.poll": "拉取",
	};
	assert.equal(A.sourceKindLabel("poll"), "拉取");
	assert.equal(A.sourceKindLabel("cron"), "定时器");
	assert.equal(A.sourceKindLabel("smtp"), "smtp", "表里没有的 kind 显示原值");
	assert.equal(A.sourceKindLabel(""), "—");
	assert.equal(A.sourceKindLabel(null), "—");
	sandbox.AnotifyI18n = {};
	assert.equal(A.sourceKindLabel("poll"), "poll", "词条缺失时回落原值，不出现 undefined");
	assert.equal(A.sourceKindLabel(undefined), "—");
});

test("#933 t(key, vars)：插值、空译文退兜底再退 key、没提供的占位符原样保留", () => {
	const { A, sandbox } = loadAnotify();
	sandbox.AnotifyI18n = {
		"keys.summary": "{total} 个 Key · {active} 启用",
		"events.v4.count": "共 {n} 条",
		"blank.value": "",
	};
	assert.equal(A.t("keys.summary", { total: 3, active: 2 }), "3 个 Key · 2 启用");
	assert.equal(A.t("events.v4.count", { n: 0 }), "共 0 条", "0 是被提供的值，不是空");
	assert.equal(A.t("blank.value", "兜底"), "兜底", "空译文退兜底");
	assert.equal(A.t("blank.value"), "blank.value", "空译文没有兜底时退 key（不退空串）");
	assert.equal(A.t("gone.key", { n: 1 }, "缺 {n}"), "缺 1", "缺 key 用兜底，并且兜底也插值");
	assert.equal(A.t("gone.key"), "gone.key", "缺 key 且无兜底 → key");
	assert.equal(A.t("keys.summary"), "{total} 个 Key · {active} 启用", "没提供变量时占位符原样保留，不吞整句");
	assert.equal(A.t("events.v4.count", "共 {n} 条"), "共 {n} 条", "第二参字符串仍按兜底处理（旧用法不变）");
	assert.equal(A.t("events.v4.count", { n: 5 }, "共 {n} 条"), "共 5 条", "对象在第二位时兜底顺延到第三参");
	assert.equal(A.interpolate(null, { n: 1 }), "");
	sandbox.AnotifyI18n = {};
	assert.equal(A.t("gone.key", { n: 1 }, "缺 {n}"), "缺 1");
});

const PLAYBOOK_RES = {
	apiVersion: "anotify/v1",
	kind: "Playbook",
	metadata: { name: "delivery", namespace: "default", version: "1.2.0", displayName: "交付" },
	spec: {
		files: { "capabilities/a.yaml": "kind: Capability", "playbook.yaml": JSON.stringify({
			metadata: { name: "delivery" }, spec: { values: { type: "object", properties: { repo: { type: "string" } } }, capabilities: ["capabilities/a.yaml"], sources: ["sources/s.yaml"] }
		}) },
	},
	status: {
		ready: false,
		total: 2,
		unapplied: [
			{
				kind: "Capability",
				ref: "fixer",
				field: "routing",
				declared: "analyze@2",
				actual: "analyze@1",
				reason: "routing_unapplied",
			},
		],
		conditions: [{ type: "Installed", status: "True" }],
		items: [
			{ kind: "Capability", name: "fixer", version: 3, state: "no_node", targets: ["repo"] },
			{ kind: "Source", name: "hook", state: "unapplied" },
		],
		sources: { total: 1, enabled: 0, blocked: 0, disabled: 0, unapplied: 1 },
		lastInstallId: "inst-1",
	},
};

test("model.playbook：valuesSchema/status.unapplied/items/sources/files", () => {
	const { A } = loadAnotify();
	const m = plain(A.model.playbook(PLAYBOOK_RES));

	assert.equal(m.slug, "delivery");
	assert.equal(m.version, "1.2.0");
	assert.equal(m.displayName, "交付");
	assert.equal(m.valuesSchema.properties.repo.type, "string");
	assert.deepEqual(m.capabilities, ["capabilities/a.yaml"]);
	assert.deepEqual(m.sources, ["sources/s.yaml"]);
	assert.equal(m.status.ready, false);
	assert.equal(m.status.total, 2, "status.total 要保留（回执 12 格的“总条数”）");
	assert.equal(m.status.unapplied[0].reason, "routing_unapplied");
	assert.equal(m.status.unapplied[0].declared, "analyze@2");
	assert.equal(m.status.items[0].state, "no_node");
	assert.equal(m.status.items[1].state, "unapplied");
	assert.equal(m.status.sources.unapplied, 1);
	/* v4 的 PlaybookStatus 没有 blocker：模型不再透传，页面也没有「优先处理」块。 */
	assert.equal("blocker" in m.status, false);
	assert.equal(m.status.lastInstallId, "inst-1");
	assert.equal(m.files["capabilities/a.yaml"], "kind: Capability");

	const noBody = plain(A.model.playbook(Object.assign({}, PLAYBOOK_RES, { spec: { ...PLAYBOOK_RES.spec, files: undefined } })));
	assert.equal("files" in noBody, false, "没带 includeBody 时不该出现 files");

	const empty = plain(A.model.playbook({}));
	assert.deepEqual(empty.status.unapplied, []);
	assert.deepEqual(empty.status.items, []);
	assert.deepEqual(empty.status.conditions, []);
	assert.equal(empty.status.ready, false);
});

const RECEIPT = {
	apiVersion: "anotify/v1",
	kind: "InstallReceipt",
	playbook: { name: "delivery", version: "1.2.0", filesDigest: "sha256:pb" },
	source: "inline",
	install: { id: "inst-1", at: "2024-01-01T00:00:00Z", dryRun: false },
	namespace: "default",
	values: { repo: "a/b" },
	valuesDigest: "sha256:1",
	created: {
		capabilities: [{ kind: "Capability", name: "fixer" }],
		sources: [],
	},
	skipped: { capabilities: [], sources: [] },
	upgraded: [{ kind: "Capability", name: "analyze", from: 1, to: 2 }],
	unapplied: [
		{
			kind: "Source",
			ref: "hook",
			field: "targets",
			declared: 1,
			actual: 0,
			reason: "targets_unapplied",
		},
	],
	external: ["https://example/x.yaml"],
	pending: [{ kind: "Capability", ref: "analyze@3" }],
	notes: [{ code: "pending_ref", ref: "analyze@3", message: "未安装" }],
	conflicts: [],
};

test("model.receipt：12 格字段齐全，created/skipped 是对象，其余数组缺省 []", () => {
	const { A } = loadAnotify();
	const m = plain(A.model.receipt(RECEIPT));

	assert.deepEqual(m.playbook, { name: "delivery", version: "1.2.0", filesDigest: "sha256:pb" });
	assert.deepEqual(plain(A.model.receipt({ ...RECEIPT, playbook: { name: "x", version: 1 } }).playbook),
		{ name: "x", version: 1, filesDigest: null }, "缺文件指纹时补 null，而不是丢键");
	assert.equal(m.source, "inline", "顶层 source（安装来源）要保留");
	assert.equal(m.namespace, "default");
	assert.equal(m.install.id, "inst-1");
	assert.equal(m.install.dryRun, false);
	assert.equal(m.valuesDigest, "sha256:1");
	// created / skipped 是**对象**（playbook.md §4.5）：arr() 强转会把它变成 []
	assert.deepEqual(m.created, {
		capabilities: [{ kind: "Capability", name: "fixer" }],
		sources: [],
	});
	assert.equal(m.created.capabilities.length, 1);
	assert.deepEqual(m.skipped, { capabilities: [], sources: [] });
	assert.equal(m.upgraded[0].to, 2);
	assert.equal(m.unapplied[0].reason, "targets_unapplied");
	assert.equal(m.unapplied[0].declared, 1);
	assert.equal(m.external.length, 1);
	assert.equal(m.pending[0].ref, "analyze@3");
	assert.equal(m.notes[0].code, "pending_ref");
	assert.deepEqual(m.conflicts, []);

	const empty = plain(A.model.receipt({}));
	assert.deepEqual(empty.created, { capabilities: [], sources: [] });
	assert.deepEqual(empty.skipped, { capabilities: [], sources: [] });
	for (const key of ["upgraded", "unapplied", "external", "pending", "notes", "conflicts"]) {
		assert.deepEqual(empty[key], [], `${key} 缺省必须是 []`);
	}
	assert.equal(empty.source, null);
	assert.deepEqual(empty.install, { id: null, at: null, dryRun: false });
});

test("model.installGroup：按 valuesDigest 折叠的 attempts/lastInstallId", () => {
	const { A } = loadAnotify();
	const m = plain(
		A.model.installGroup({
			valuesDigest: "sha256:1",
			values: { repo: "a/b" },
			firstAt: "t1",
			lastAt: "t3",
			attempts: 3,
			lastInstallId: "inst-3",
			capabilities: [{ name: "fixer" }],
			sources: [],
		}),
	);
	assert.equal(m.valuesDigest, "sha256:1");
	assert.equal(m.attempts, 3);
	assert.equal(m.lastInstallId, "inst-3");
	assert.equal(m.capabilities.length, 1);
	assert.deepEqual(m.sources, []);

	const empty = plain(A.model.installGroup({}));
	assert.equal(empty.attempts, 0);
	assert.deepEqual(empty.capabilities, []);
});

/* ------------------------------------------------------------------ *
 * 模型：task / node / edge / event / trace
 * ------------------------------------------------------------------ */

const TASK_RES = {
	apiVersion: "anotify/v1",
	kind: "Task",
	metadata: { name: "task-7", namespace: "default", creationTimestamp: "2024-01-01T00:00:00Z" },
	spec: {
		traceUID: "tr-1",
		sequence: 2,
		sourceRef: "hook",
		parentRef: "fixer@3",
		parentTaskId: "task-6",
		capability: { name: "fixer", version: 3, digest: "sha256:x" },
		params: { repo: "a/b" },
	},
	status: {
		phase: "Running",
		waitingReason: "retry_backoff",
		nextAttemptAt: "2024-01-01T00:01:00Z",
		nodeName: "node-a",
		instanceId: "i-1",
		attempt: 2,
		maxAttempts: 3,
		leaseExpiresAt: "2024-01-01T00:00:30Z",
		startedAt: "2024-01-01T00:00:00Z",
		finishedAt: null,
		configRevision: 7,
		namespaceVarsRevision: 4,
		envDiagnostics: [
			// 后端理论不返回值；万一带了，模型也必须只留名字+来源
			{ name: "GIT_TOKEN", source: "namespace", value: "ghp_secret" },
			{ name: "PATH", source: "builtin" },
		],
		result: {
			summary: "ok",
			artifacts: [{ name: "a" }],
			error: { reason: "x", message: "y" },
		},
		attempts: [
			{
				attempt: 1,
				nodeName: "node-b",
				configRevision: 6,
				phase: "Failed",
				startedAt: "t1",
				finishedAt: "t2",
				reclaimReason: "lease_expired",
			},
		],
	},
};

test("model.task：phase 小写、waitingReason/attempt/envDiagnostics 只名字+来源", () => {
	const { A } = loadAnotify();
	const m = plain(A.model.task(TASK_RES));

	assert.equal(m.name, "task-7");
	assert.equal(m.creationTimestamp, "2024-01-01T00:00:00Z", "保留 metadata.creationTimestamp");
	assert.equal(m.phase, "running", "phase 必须小写");
	assert.equal(m.waitingReason, "retry_backoff");
	assert.equal(m.nextAttemptAt, "2024-01-01T00:01:00Z");
	assert.equal(m.attempt, 2);
	assert.equal(m.maxAttempts, 3);
	assert.equal(m.nodeName, "node-a");
	assert.equal(m.parentRef, "fixer@3");
	assert.equal(m.parentTaskId, "task-6");
	assert.equal(m.traceUID, "tr-1");
	assert.equal(m.capability.digest, "sha256:x");
	assert.equal(m.configRevision, 7);
	assert.equal(m.namespaceVarsRevision, 4);
	assert.deepEqual(m.envDiagnostics, [
		{ name: "GIT_TOKEN", source: "namespace" },
		{ name: "PATH", source: "builtin" },
	]);
	assert.ok(
		!keysDeep(m.envDiagnostics).has("value"),
		"envDiagnostics 不得带值（值只在本机）",
	);
	assert.equal(JSON.stringify(m).includes("ghp_secret"), false);
	assert.equal(m.result.summary, "ok");
	assert.equal(m.result.artifacts.length, 1);
	assert.equal(m.result.error.message, "y");
	assert.equal(m.attempts[0].attempt, 1);
	assert.equal(m.attempts[0].phase, "failed");
	assert.equal(m.attempts[0].reclaimReason, "lease_expired", "attempt 的回收原因字段是 reclaimReason（api/resource.yaml）");

	const empty = plain(A.model.task({}));
	assert.equal(empty.phase, null);
	assert.equal(empty.creationTimestamp, null);
	assert.deepEqual(empty.envDiagnostics, []);
	assert.deepEqual(empty.attempts, []);
	assert.deepEqual(empty.result, { summary: null, artifacts: [], error: null });
});

const NODE_RES = {
	apiVersion: "anotify/v1",
	kind: "Node",
	metadata: { name: "node-a", resourceVersion: "12" },
	spec: {
		namespaces: ["default", "prod"],
		vars: { NODE_DEFAULT: "n" },
		limits: { total: 4, perCapability: { "*": 1 } },
		tags: ["gpu"],
	},
	status: {
		hostIP: "10.0.0.5",
		hostname: "build-1",
		os: "linux",
		arch: "amd64",
		capacity: { cpu: 8 },
		workRoot: "/var/lib/anotify",
		homeDir: "/home/u",
		machineVars: { MACHINE: "m" },
		localVars: { LOCAL: "l" },
		nodeVars: { NODE_DEFAULT: "n", MACHINE: "override" },
		configRevision: 7,
		appliedRevision: 6,
		appliedHash: "sha256:y",
		effectiveNamespaces: ["default"],
		agentVersion: "1.4.0",
		instances: [],
		lastSeenAt: "2024-01-01T00:00:00Z",
		namespaceVars: { NS_VAR: "ns" },
		// v4：effectiveVars 每项是 {value,source}（resource.yaml · NodeStatus）
		effectiveVars: { NS_VAR: { value: "ns", source: "namespace" } },
	},
	// v4：`?namespace=` 的读上下文是**信封顶层**键（Node.context），不在 status 里
	context: { namespace: "default" },
};

test("model.node：三层 vars、双 revision、pending、?namespace 上下文", () => {
	const { A } = loadAnotify();
	const m = plain(A.model.node(NODE_RES));

	assert.equal(m.name, "node-a");
	assert.deepEqual(m.spec.namespaces, ["default", "prod"]);
	assert.deepEqual(m.spec.limits, { total: 4, perCapability: { "*": 1 } });
	assert.deepEqual(m.spec.tags, ["gpu"]);
	assert.deepEqual(m.machineVars, { MACHINE: "m" });
	assert.deepEqual(m.localVars, { LOCAL: "l" });
	assert.deepEqual(m.nodeVars, { NODE_DEFAULT: "n", MACHINE: "override" });
	assert.equal(m.configRevision, 7);
	assert.equal(m.appliedRevision, 6);
	assert.equal(m.pending, true, "appliedRevision !== configRevision → ConfigPending");
	assert.deepEqual(m.effectiveNamespaces, ["default"]);
	assert.deepEqual(m.context, { namespace: "default" });
	assert.deepEqual(m.namespaceVars, { NS_VAR: "ns" });
	assert.deepEqual(m.effectiveVars, { NS_VAR: { value: "ns", source: "namespace" } });

	const synced = plain(
		A.model.node(
			Object.assign({}, NODE_RES, {
				status: Object.assign({}, NODE_RES.status, { appliedRevision: 7 }),
			}),
		),
	);
	assert.equal(synced.pending, false);

	// 没带 `?namespace=` 时（信封顶层没有 context），即使 status 里混进了
	// namespaceVars/effectiveVars，也不能当成“覆盖全部 ns”展示 —— 那正是 review
	// 指出的假覆盖。
	const noCtx = plain(
		A.model.node(
			Object.assign({}, NODE_RES, {
				context: undefined,
			}),
		),
	);
	assert.equal(noCtx.context, null);
	assert.equal(noCtx.namespaceVars, null);
	assert.equal(noCtx.effectiveVars, null);

	const empty = plain(A.model.node({}));
	assert.equal(empty.pending, false);
	assert.deepEqual(empty.machineVars, {});
	assert.deepEqual(empty.effectiveNamespaces, []);
	assert.equal(empty.context, null);
	assert.equal(empty.namespaceVars, null);
	assert.equal(empty.effectiveVars, null);
});

test("#614 model.node.connectState：五态 + 「连上过」= 有会话或节点自报的硬事实", () => {
	const { A, sandbox } = loadAnotify();
	sandbox.AnotifyI18n = {
		"res.common.never_connected": "never-connected",
		"res.common.offline_since": "offline-since {ago}",
	};
	const at = patch =>
		plain(A.model.node(Object.assign({}, NODE_RES, { status: Object.assign({}, NODE_RES.status, patch) })));

	const never = at({ configRevision: "0", appliedRevision: "0", appliedHash: "", agentVersion: "", lastSeenAt: undefined, online: false, draining: false });
	assert.equal(never.connectState, "never", "刚登记（两个 revision 都是 0）不是「已应用」");
	assert.equal(never.pending, false, "从未连接不存在「已应用 / 待应用」");
	assert.equal(A.nodeConnectLabel(never), "never-connected", "徽章必须是 never_connected，不能是 offline");
	assert.equal(A.nodeConnectTone(never), "badge-neutral");
	assert.equal(A.nodeDrainActive(never), false);

	const drainedNever = at({ appliedRevision: "0", appliedHash: "", agentVersion: "", lastSeenAt: "2024-01-02T00:00:00Z", online: false, draining: true });
	assert.equal(drainedNever.connectState, "never", "点过排空不能把从未连接说成「离线 · 最后在线 刚刚」");
	assert.equal(drainedNever.pending, false);
	assert.equal(drainedNever.draining, true);
	assert.equal(A.nodeDrainActive(drainedNever), true);

	const offline = at({ appliedRevision: "7", online: false, draining: false });
	assert.equal(offline.connectState, "offline");
	assert.equal(offline.pending, false);
	assert.match(A.nodeConnectLabel(offline), /^offline-since /);
	const offlinePending = at({ appliedRevision: "6", online: false, draining: false });
	assert.equal(offlinePending.connectState, "offline");
	assert.equal(offlinePending.pending, true, "离线 + 配置没追平是可判定的事实，不能只剩一句「离线」");
	assert.equal(A.nodeDrainActive(offlinePending), false);

	const applying = at({ appliedRevision: "6", online: true, draining: false });
	assert.equal(applying.connectState, "applying");
	assert.equal(A.nodeConnectLabel(applying), "res.common.applying_config");
	assert.equal(A.nodeConnectTone(applying), "badge-warn");
	const draining = at({ appliedRevision: "7", online: true, draining: true, drainedAt: "2026-12-03T01:32:44Z", drainedBy: "alice" });
	assert.equal(draining.connectState, "draining");
	assert.equal(draining.pending, false);
	assert.equal(draining.drainedAt, "2026-12-03T01:32:44Z");
	assert.equal(draining.drainedBy, "alice");
	assert.equal(A.nodeDrainActive(draining), false, "连接态自己已经说了排空，不再叠一个徽章");
	const staleAudit = at({ appliedRevision: "7", online: false, draining: false, drainedAt: "2026-12-03T01:32:44Z", drainedBy: "alice" });
	assert.equal(staleAudit.drainedAt, null, "契约：drainedAt 只在 draining=true 时出现");
	assert.equal(staleAudit.drainedBy, "", "契约：drainedBy 只在 draining=true 时出现");
	const online = at({ appliedRevision: "7", online: true, draining: false });
	assert.equal(online.connectState, "online");
	assert.equal(A.nodeConnectLabel(online), "res.common.online");
	assert.equal(A.nodeConnectTone(online), "badge-success");

	assert.equal(at({ appliedRevision: "", appliedHash: "sha256:x", agentVersion: "", online: false }).connectState, "offline", "appliedHash 是节点自报的硬事实");
	assert.equal(at({ appliedRevision: "0", appliedHash: "", agentVersion: "1.4.0", online: false }).connectState, "offline", "hello 报过 agentVersion");
	assert.equal(at({ appliedRevision: "3", appliedHash: "", agentVersion: "", online: false }).connectState, "offline", "回报过 applied 版本");

	const liveNoVersion = plain(A.model.node({
		apiVersion: "anotify/v1", kind: "Node",
		metadata: { name: "probe-online-never", resourceVersion: "1" },
		spec: { namespaces: ["*"] },
		status: { online: true, configRevision: "1", appliedRevision: "0", appliedHash: "", lastSeenAt: "2026-12-03T01:32:44Z" },
	}));
	assert.equal(liveNoVersion.connectState, "applying", "online + 没回报 applied（revision 1 vs 0）必须是「生效中」，不是「从未连接」");
	assert.equal(liveNoVersion.pending, true, "#374：configRevision 1 vs appliedRevision 0 的待应用信号不能丢");
	assert.equal(A.nodeConnectLabel(liveNoVersion), "res.common.applying_config");
	const liveInSync = at({ configRevision: "3", appliedRevision: "3", appliedHash: "", agentVersion: "", online: true, lastSeenAt: "2024-01-02T00:00:00Z" });
	assert.equal(liveInSync.connectState, "online", "online 本身就是「连过」的证据（不靠自报版本）");
	assert.equal(liveInSync.pending, false);
});

test("model.edge：只留 v4 的 from/to/kind，v3 的 fromIsSource/position/port 一律丢掉", () => {
	const { A } = loadAnotify();
	const m = plain(
		A.model.edge({
			from: "hook",
			to: "fixer@3",
			kind: "source",
			// v3 残留字段：模型必须丢掉（也不改名映射成 v4 字段）
			fromIsSource: true,
			fromRef: "hook",
			toRef: "fixer@3",
			position: 2,
			port: "out",
			priority: 5,
			mapping: { a: "b" },
		}),
	);
	assert.deepEqual(m, { from: "hook", to: "fixer@3", kind: "source" });
	for (const gone of ["fromIsSource", "fromRef", "toRef", "position", "port", "priority", "mapping"]) {
		assert.equal(gone in m, false, `v3 字段 ${gone} 不得出现在 edge 模型里`);
	}
	// kind 是封闭枚举：不认识的值给 null，不猜成 capability/source。
	assert.equal(plain(A.model.edge({ from: "a", to: "b", kind: "trigger" })).kind, null);

	const empty = plain(A.model.edge({}));
	assert.equal(empty.from, null);
	assert.equal(empty.to, null);
	assert.equal(empty.kind, null);
});

test("model.event：v4 信封字段 deliveryId/pruned/signature（W6 console 同信封）", () => {
	const { A } = loadAnotify();
	const envelope = plain(
		A.model.event({
			apiVersion: "anotify/v1",
			kind: "Event",
			metadata: { name: "ev-1", namespace: "default" },
			spec: {
				reason: "Ingested",
				type: "Normal",
				involvedObject: { kind: "Source", name: "hook", uid: "u1" },
				traceUID: "tr-1",
				eventType: "webhook",
				deliveryId: "d-1",
				payload: { repo: "a/b" },
			},
			status: {
				dispatched: 2,
				pruned: { reason: "param_missing", detail: "需要 file" },
				prunedCount: 1,
				deliveredAt: "2024-01-01T00:00:00Z",
			},
		}),
	);
	assert.equal(envelope.name, "ev-1");
	assert.equal(envelope.reason, "Ingested");
	/* v4 的 EventSpec 没有 severity（`spec.type`）：model 不该再把它当字段透传
	 * （透传的后果是页面渲染出空 chip，见 #407）。 */
	assert.equal("type" in envelope, false);
	assert.equal(envelope.involvedObject.kind, "Source");
	assert.equal(envelope.deliveryId, "d-1");
	assert.equal(envelope.traceUID, "tr-1");
	/* EventSpec 没有 signature：模型不得透传（否则「原始 JSON」里是假字段）。 */
	assert.equal("signature" in envelope, false);
	assert.equal(envelope.dispatched, 2);
	assert.equal(envelope.prunedCount, 1);
	// pruned 是对象（playbook/event 语义：{reason,detail}）或 null，不是计数
	assert.deepEqual(envelope.pruned, { reason: "param_missing", detail: "需要 file" });
	assert.equal(envelope.deliveredAt, "2024-01-01T00:00:00Z");

	const row = plain(
		A.model.event({
			reason: "Emitted",
			type: "Info",
			deliveryId: "d-2",
			pruned: null,
		}),
	);
	// W6 supersedes the old flat console example; explicitly reject it.
	assert.equal(row.reason, null);
	assert.equal(row.deliveryId, null);
	assert.equal(row.pruned, null);
	assert.equal(row.dispatched, 0);
	assert.equal(row.prunedCount, 0);
});

test("model.trace：{events,tasks,pruned} 缺省 []", () => {
	const { A } = loadAnotify();
	const m = plain(
		A.model.trace({
			traceUID: "tr-1",
			events: [{ name: "ev-1" }],
			tasks: [{ name: "task-1" }],
			pruned: [{ reason: "no_target" }],
		}),
	);
	assert.equal(m.traceUID, "tr-1");
	assert.equal(m.events.length, 1);
	assert.equal(m.tasks.length, 1);
	assert.equal(m.pruned[0].reason, "no_target");

	const empty = plain(A.model.trace({}));
	assert.deepEqual(empty.events, []);
	assert.deepEqual(empty.tasks, []);
	assert.deepEqual(empty.pruned, []);
});

/* ------------------------------------------------------------------ *
 * 保留导出（UI 层不能被 v4 改造误删）
 * ------------------------------------------------------------------ */

test("保留的 UI helper 仍在（el/t/toast/mountLayout/openModal/theme…）", () => {
	const { A } = loadAnotify();
	for (const name of [
		"el",
		"icon",
		"mountLayout",
		"mountPullRefresh",
		"openModal",
		"closeModal",
		"toast",
		"t",
		"loadErrorNode",
		"copyText",
		"timeAgo",
		"loadMe",
		"logout",
		"mountLangHint",
		"mountLoginLangSwitcher",
		"ready",
		"nsApi",
		"nsList",
		"listHref",
		"listState",
		"listBackHref",
		"noMatchNode",
		"emptyNode",
		"replayPages",
	]) {
		assert.equal(typeof A[name], "function", `${name} 必须仍是函数`);
	}
	assert.equal(typeof A.theme, "object");
	assert.equal(typeof A.theme.cycle, "function");
	assert.equal(typeof A.api, "function");
	assert.equal(A.t("nope.key", "fallback"), "fallback");
});

test("#585 listState：按 URL 填控件，默认值与畸形值不留在 URL", () => {
	const { A, sandbox, location } = loadAnotify({
		pathname: "/sources.html",
		search: "?namespace=default&q=nightly&pages=3&limit=999&restore=1",
	});
	sandbox.URL = URL;
	sandbox.URLSearchParams = URLSearchParams;
	const writes = [];
	sandbox.history = {
		replaceState: (_state, _title, url) => {
			writes.push(String(url));
			const next = new URL(String(url), "https://app.example");
			location.pathname = next.pathname;
			location.search = next.search;
		},
	};
	const controls = {
		q: { tagName: "INPUT", value: "" },
		limit: { tagName: "SELECT", value: "20", options: [{ value: "20" }, { value: "50" }] },
	};
	sandbox.document.getElementById = (id) => controls[id] || null;
	const state = A.listState({
		page: "sources.html",
		keys: ["q", "pages", "limit"],
		defaults: { pages: "1", limit: "20" },
		bind: { q: "q", limit: "limit" },
		drop: ["restore"],
	});
	assert.equal(state.get("q"), "nightly", "URL 里的筛选必须读出来");
	assert.equal(controls.q.value, "nightly", "控件按 URL 填好");
	assert.equal(state.get("limit"), "20", "控件表达不出来的取值回落默认");
	assert.equal(
		writes.at(-1),
		"/sources.html?namespace=default&q=nightly&pages=3",
		"畸形值与 drop 的旧参数在进页时就被清掉",
	);
	state.set("pages", "1");
	assert.equal(writes.at(-1), "/sources.html?namespace=default&q=nightly", "等于默认值的参数不写进 URL");
	assert.equal(state.activeCount(), 1, "默认值不算生效中的筛选");
	state.set("limit", "50");
	assert.equal(writes.at(-1), "/sources.html?namespace=default&q=nightly&limit=50", "选中合法值才写回");
	assert.equal(controls.limit.value, "50");
	state.set("limit", "999");
	assert.equal(writes.at(-1), "/sources.html?namespace=default&q=nightly", "越界值回落默认并退出 URL");
	state.set("q", "");
	assert.equal(writes.at(-1), "/sources.html?namespace=default");
	state.clear();
	assert.equal(state.activeCount(), 0);
	assert.equal(controls.q.value, "", "清除筛选同时清控件");
});

test("#585 listBackHref：只采纳同源 + 同名页 + 真带筛选的候选，缺的 namespace 补回来", () => {
	const { A, sandbox, location } = loadAnotify({ pathname: "/source-detail.html", search: "?name=gh" });
	sandbox.URL = URL;
	sandbox.URLSearchParams = URLSearchParams;
	const memory = {};
	sandbox.sessionStorage = {
		getItem: (k) => (k === "anotify.list.from" ? JSON.stringify(memory) : null),
		setItem() {},
		removeItem() {},
	};
	location.origin = "https://app.example";
	location.href = "https://app.example/source-detail.html?name=gh";
	const back = (fallback = "sources.html") => A.listBackHref("sources.html", { fallback, namespace: "prod" });
	assert.equal(back(), "sources.html", "没有记忆就回调用方给的干净链接（不补没来由的 namespace）");
	memory["sources.html"] = "/sources.html?q=nightly";
	assert.equal(back(), "/sources.html?q=nightly&namespace=prod", "候选缺 namespace 时补回当前范围");
	memory["sources.html"] = "https://evil.example/sources.html?q=nightly";
	assert.equal(back(), "sources.html", "跨源候选不采纳");
	memory["sources.html"] = "nodes.html?q=nightly";
	assert.equal(back(), "sources.html", "文件名不等的候选不采纳");
	memory["sources.html"] = "/sources.html?namespace=default";
	assert.equal(back(), "sources.html", "只有 namespace 没有筛选的候选不采纳");
	memory["sources.html"] = "/sources.html?q=nightly&namespace=default";
	assert.equal(back(), "/sources.html?q=nightly&namespace=default", "候选自带 namespace 就不重复追加");
	memory["sources.html"] = "http://[::1?q=nightly";
	assert.equal(back("https://app.example/sources.html"), "https://app.example/sources.html", "解析不了的候选继续用 fallback");
});

test("#585 noMatchNode：筛出 0 条说的是「没有符合筛选条件」，并给清除动作", () => {
	const { A } = loadAnotify();
	const node = A.noMatchNode(() => {});
	assert.equal(node.className, "empty");
	assert.match(b2Text(node), /没有符合筛选条件的条目/);
	const button = b2Find(node, (n) => n.tagName === "BUTTON")[0];
	assert.ok(button, "带清除动作的按钮必须渲染");
	assert.match(b2Text(button), /清除筛选/);
	assert.equal(A.noMatchNode().children.length, 1, "没有回调时不给一个点不动的按钮");
});

test("#585 replayPages：页深夹在 1..20，到底或某页失败即停", async () => {
	const { A } = loadAnotify();
	let calls = 0;
	assert.equal(await A.replayPages(undefined, async () => !!(++calls)), 1);
	assert.equal(calls, 0, "没有 pages 参数 = 只停在第 1 页");
	calls = 0;
	assert.equal(await A.replayPages("30", async () => !!(++calls)), 20, "页深上限 20（手改/陈旧链接不得变成无上限串行请求）");
	assert.equal(calls, 19);
	calls = 0;
	assert.equal(await A.replayPages(5, async () => { calls++; return false; }), 1, "下一发失败/到底就停在当前页深");
	assert.equal(calls, 1);
	calls = 0;
	assert.equal(await A.replayPages(5, async () => { calls++; if (calls > 1) throw new Error("boom"); return true; }), 2, "某页失败就停在那一页");
	assert.equal(calls, 2);
	calls = 0;
	assert.equal(await A.replayPages(5, async () => { calls++; throw new Error("boom"); }), 1, "第一发就失败 = 仍是第 1 页");
	assert.equal(calls, 1);
	assert.equal(await A.replayPages("junk", async () => { throw new Error("must not run"); }), 1, "畸形页深当第 1 页");
});

test("#931 pagedList：首屏 + loadMore 按 key 去重 + 页深写回，?pages=N 由 helper 自己重放", async () => {
	const { A, sandbox, location } = loadAnotify({ pathname: "/nodes.html", search: "?pages=2" });
	sandbox.URL = URL;
	sandbox.URLSearchParams = URLSearchParams;
	const writes = [];
	sandbox.history = {
		replaceState: (_state, _title, url) => {
			writes.push(String(url));
			const next = new URL(String(url), "https://app.example");
			location.pathname = next.pathname;
			location.search = next.search;
		},
	};
	const state = A.listState({ page: "nodes.html", keys: ["q", "pages"], defaults: { pages: "1" } });
	const pages = [
		{ items: [{ metadata: { name: "a" } }, { metadata: { name: "b" } }], cursor: "c1" },
		{ items: [{ metadata: { name: "b" } }, { metadata: { name: "c" } }], cursor: "c2" },
		{ items: [{ metadata: { name: "d" } }], cursor: "" },
	];
	const cursors = [];
	let renders = 0;
	const list = A.pagedList({
		fetch: async (cursor) => {
			cursors.push(cursor);
			return pages[cursors.length - 1];
		},
		keyOf: (row) => row.metadata.name,
		state,
		onChange: () => {
			renders++;
		},
	});
	await list.load();
	assert.deepEqual(plain(cursors), ["", "c1"], "?pages=2 的重放只有 helper 一份实现");
	assert.deepEqual(plain(list.items.map((row) => row.metadata.name)), ["a", "b", "c"], "重放第二页并按 key 去重");
	assert.equal(list.pages, 2);
	assert.equal(writes.length, 0, "URL 已经是 pages=2：重放不重复写");
	await list.loadMore();
	assert.deepEqual(plain(list.items.map((row) => row.metadata.name)), ["a", "b", "c", "d"]);
	assert.equal(list.more, false, "cursor 为空 = 没有下一页");
	assert.equal(await list.loadMore(), false, "到底后再点不发请求");
	assert.equal(cursors.length, 3);
	assert.equal(writes.at(-1), "/nodes.html?pages=3", "最后一页的页深也写回");
	assert.equal(renders, 3, "每次数据变化都通知渲染（首屏 + 重放 + 翻页）");
});

test("#931 pagedList：keep 刷新用同 key 的新数据替换旧行，且不动已翻深度", async () => {
	const { A, sandbox } = loadAnotify({ pathname: "/events.html" });
	sandbox.URLSearchParams = URLSearchParams;
	sandbox.URL = URL;
	const state = A.listState({ page: "events.html", keys: ["pages"], defaults: { pages: "1" } });
	const home = [
		{ uid: "u1", dispatched: 0 },
		{ uid: "u2", dispatched: 0 },
	];
	const cursors = [];
	const list = A.pagedList({
		fetch: async (cursor) => {
			cursors.push(cursor);
			if (!cursor) return { items: home.map((row) => ({ ...row })), cursor: "c1" };
			if (cursor === "c1") return { items: [{ uid: "u3", dispatched: 0 }], cursor: "c2" };
			return { items: [{ uid: "u4", dispatched: 0 }], cursor: "" };
		},
		keyOf: (row) => row.uid,
		state,
	});
	await list.load();
	await list.loadMore();
	assert.equal(list.pages, 2);
	home.forEach((row) => {
		row.dispatched = 1;
	});
	await list.load({ keep: true });
	assert.deepEqual(
		plain(list.items.map((row) => [row.uid, row.dispatched])),
		[["u1", 1], ["u2", 1], ["u3", 0]],
		"同 key 必须换成新对象（keep 不是「去重跳过」的刷新空操作）",
	);
	assert.equal(list.pages, 2, "keep 刷新不改已翻深度");
	assert.equal(state.get("pages"), "2", "页深仍写回同一个值");
	assert.deepEqual(plain(cursors), ["", "c1", ""], "keep 刷新只重取第 1 页");
	await list.loadMore();
	assert.deepEqual(plain(list.items.map((row) => row.uid)), ["u1", "u2", "u3", "u4"], "keep 之后仍从上次的游标继续翻");
});

test("#931 pagedList：翻页失败一律是可重试的内联错误卡（keys 页不再静默）", async () => {
	const { A, sandbox } = loadAnotify({ pathname: "/keys.html" });
	const box = sandbox.document.createElement("div");
	let fail = true;
	let calls = 0;
	const list = A.pagedList({
		fetch: async (cursor) => {
			calls++;
			if (cursor && fail) {
				const error = new Error("HTTP 500");
				error.status = 500;
				throw error;
			}
			return { items: [{ metadata: { name: "k" + calls } }], cursor: "next" };
		},
		keyOf: (row) => row.metadata.name,
		errorBox: () => box,
	});
	await list.load();
	assert.equal(box.children.length, 0, "成功时不留错误卡");
	assert.equal(await list.loadMore(), false, "失败返回 false，replayPages 的停表语义不变");
	assert.ok(box.children.length > 0, "失败必须渲染内联错误卡，不能静默");
	assert.match(b2Text(box), /载入失败/);
	assert.deepEqual(plain(list.items.map((row) => row.metadata.name)), ["k1"], "失败不改已有行");
	fail = false;
	assert.equal(await list.loadMore(), true, "重试的仍是失败的那个游标");
	assert.equal(box.children.length, 0, "成功后错误卡自己消失");
});

test("#931 pagedList：没有错误盒时退回持久错误条，而不是静默失败", async () => {
	const { A, sandbox } = loadAnotify({ pathname: "/keys.html" });
	const list = A.pagedList({
		fetch: async (cursor) => {
			if (!cursor) return { items: [{ metadata: { name: "k1" } }], cursor: "next" };
			const error = new Error("HTTP 500");
			error.status = 500;
			throw error;
		},
		keyOf: (row) => row.metadata.name,
		errorBox: () => null,
	});
	await list.load();
	assert.equal(await list.loadMore(), false);
	const bars = b2Find(sandbox.document.body, (n) => n && typeof n.getAttribute === "function" && n.getAttribute("data-error-bar") === "");
	assert.equal(bars.length, 1, "errorBox 缺失也要让失败可见（退回持久错误条）");
});

test("#931 pagedList：reset 的 generation 丢掉晚到的旧页（竞态不再是第五份实现）", async () => {
	const { A } = loadAnotify({ pathname: "/events.html" });
	let hold = null;
	let first = true;
	const list = A.pagedList({
		fetch: (cursor) => {
			if (cursor === "c1") return new Promise((resolve) => { hold = resolve; });
			const page = first
				? { items: [{ metadata: { uid: "u1" } }], cursor: "c1" }
				: { items: [{ metadata: { uid: "u2" } }], cursor: "" };
			first = false;
			return Promise.resolve(page);
		},
		keyOf: (row) => row.metadata.uid,
	});
	await list.load();
	const stale = list.loadMore();
	await list.reset();
	hold({ items: [{ metadata: { uid: "u3" } }], cursor: "" });
	assert.equal(await stale, false, "generation 变了的页不落地");
	assert.deepEqual(plain(list.items.map((row) => row.metadata.uid)), ["u2"], "旧页不得串进新列表");
});

test("#931：5 个列表页只调 A.pagedList，不再各写 loadMore / fetch*Page / replayPages", () => {
	for (const page of ["nodes", "sources", "playbooks", "keys", "events"]) {
		const src = readFileSync(path.join(ROOT, "web-src/pages/" + page + ".html"), "utf8");
		assert.match(src, /\b(?:A|Anotify)\.pagedList\(/, page + "：游标列表必须走共享 helper");
		assert.doesNotMatch(src, /function\s+(?:loadMore\w*|fetch\w*Page)\s*\(/, page + "：翻页实现不得留在页面里");
		assert.doesNotMatch(src, /(?:A|Anotify)\.replayPages\(/, page + "：?pages=N 的重放只留 pagedList 一份");
	}
});

test("#931：5 个列表页的 errorBox 都指向真实存在的盒子（缺失会静默退回 toast）", () => {
	const boxes = {
		nodes: "nodes-error",
		sources: "action-error",
		playbooks: "pb-more-error",
		keys: "keys-more-error",
		events: "ev-error",
	};
	for (const [page, id] of Object.entries(boxes)) {
		const src = readFileSync(path.join(ROOT, "web-src/pages/" + page + ".html"), "utf8");
		assert.match(src, new RegExp("errorBox:\\s*\\(\\)\\s*=>\\s*[^\\n]*[\"']" + id + "[\"']"), page + "：errorBox 必须指向本页的翻页错误盒");
		assert.match(src, new RegExp('id="' + id + '"'), page + "：" + id + " 必须在 HTML 里真实存在，否则翻页失败又变回静默/飘 toast");
	}
});

test("#1058 listState：记忆存 {url, scrollY}，restoreScroll 一次即清，离页时记下位置", async () => {
	const { A, sandbox, location } = loadAnotify({ pathname: "/events.html", search: "?source=github&pages=2" });
	sandbox.URL = URL;
	sandbox.URLSearchParams = URLSearchParams;
	sandbox.history = { replaceState: () => {} };
	const memory = { "events.html": { url: "/events.html?source=github&pages=2", scrollY: 640 } };
	let written = "";
	sandbox.sessionStorage = {
		getItem: (k) => (k === "anotify.list.from" ? JSON.stringify(memory) : null),
		setItem: (k, v) => {
			written = String(v);
		},
		removeItem() {},
	};
	const moves = [];
	sandbox.scrollTo = (x, y) => moves.push([x, y]);
	sandbox.scrollY = 0;
	const listeners = {};
	sandbox.addEventListener = (type, fn) => {
		listeners[type] = fn;
	};
	const state = A.listState({ page: "events.html", keys: ["source", "pages"], defaults: { pages: "1" } });
	assert.deepEqual(
		plain(JSON.parse(written)["events.html"]),
		{ url: "/events.html?source=github&pages=2", scrollY: 0 },
		"记忆条目是 {url, scrollY}（不再是裸 URL 字符串）",
	);
	assert.equal(state.restoreScroll(), true, "进页读到的是构造前存下的旧位置（不被构造期的写回冲掉）");
	await new Promise((r) => setTimeout(r, 10));
	assert.deepEqual(plain(moves), [[0, 640]], "渲染后按存下的位置回滚");
	assert.equal(state.restoreScroll(), false, "一次即清：第二次不回滚");
	sandbox.scrollY = 900;
	assert.equal(typeof listeners.pagehide, "function", "离页要先把当前滚动位置记下来，否则记的是进页时的 0");
	listeners.pagehide();
	assert.deepEqual(
		plain(JSON.parse(written)["events.html"]),
		{ url: "/events.html?source=github&pages=2", scrollY: 900 },
		"离页时把真实位置写回记忆",
	);
});

test("#1058 pagedList：首屏（含 ?pages=N 重放）后回滚一次，改筛选 reset 不再回滚", async () => {
	const { A, sandbox } = loadAnotify({ pathname: "/nodes.html", search: "?q=build&pages=2" });
	sandbox.URL = URL;
	sandbox.URLSearchParams = URLSearchParams;
	sandbox.history = { replaceState: () => {} };
	sandbox.sessionStorage = {
		getItem: () => JSON.stringify({ "nodes.html": { url: "/nodes.html?q=build&pages=2", scrollY: 1200 } }),
		setItem() {},
		removeItem() {},
	};
	const moves = [];
	sandbox.scrollTo = (x, y) => moves.push([x, y]);
	sandbox.scrollY = 0;
	const state = A.listState({ page: "nodes.html", keys: ["q", "pages"], defaults: { pages: "1" } });
	const cursors = [];
	const list = A.pagedList({
		fetch: async (cursor) => {
			cursors.push(cursor);
			return cursors.length === 1
				? { items: [{ metadata: { name: "a" } }], cursor: "c1" }
				: { items: [{ metadata: { name: "b" } }], cursor: "" };
		},
		keyOf: (row) => row.metadata.name,
		state,
	});
	await list.load();
	await new Promise((r) => setTimeout(r, 10));
	assert.deepEqual(plain(cursors), ["", "c1"], "?pages=2 的重放仍在首屏完成");
	assert.deepEqual(plain(moves), [[0, 1200]], "重放完成后才回滚（不是翻到一半就跳）");
	await list.reset();
	await new Promise((r) => setTimeout(r, 10));
	assert.deepEqual(plain(moves), [[0, 1200]], "改筛选是用户主动缩小范围：停在原处只会让人以为列表坏了");
});

test("#1109 capabilities 列表：首屏载入后回滚一次，?name= 置顶时让位给置顶定位", async () => {
	const boot = (search, scrollY) =>
		b2Page("capabilities", search, (run) => {
			const moves = [];
			run.moves = moves;
			const entry = { url: "/capabilities.html?namespace=default&q=fixer", scrollY };
			run.sandbox.sessionStorage = {
				getItem: (k) =>
					k === "anotify.list.from" ? JSON.stringify({ "capabilities.html": entry }) : null,
				setItem() {},
				removeItem() {},
			};
			run.sandbox.scrollTo = (x, y) => moves.push([x, y]);
			run.sandbox.scrollY = 0;
		});

	const back = await boot("?namespace=default&q=fixer", 640);
	await new Promise((r) => setTimeout(r, 10));
	assert.ok(
		b2Find(back.get("caps-list"), (n) => n.getAttribute && n.getAttribute("data-cap")).length,
		"先确认列表真的渲染了行（回滚不是在一张空页上「成功」）",
	);
	assert.deepEqual(plain(back.moves), [[0, 640]], "#1109：从详情返回后按记忆回到原浏览位置");
	await back.get("caps-refresh").fire("click");
	await back.settle();
	await new Promise((r) => setTimeout(r, 10));
	assert.deepEqual(plain(back.moves), [[0, 640]], "一次即清：手动刷新不再把用户拽回旧位置");

	const pinned = await boot("?namespace=default&name=fixer", 640);
	await new Promise((r) => setTimeout(r, 10));
	assert.equal(
		pinned.sandbox.location.href,
		"capability.html?namespace=default&name=fixer",
		"#1294：?name= 直接打开能力详情，不再停在列表置顶",
	);
	assert.deepEqual(plain(pinned.moves), [], "#1294：深链跳详情不触发列表滚动恢复");
});

test("#1058 listBackHref：记忆条目带 scrollY 也照旧取 url（hash 由调用侧拼）", () => {
	const { A, sandbox, location } = loadAnotify({ pathname: "/source-detail.html", search: "?name=gh" });
	sandbox.URL = URL;
	sandbox.URLSearchParams = URLSearchParams;
	const memory = { "sources.html": { url: "/sources.html?q=nightly", scrollY: 480 } };
	sandbox.sessionStorage = {
		getItem: (k) => (k === "anotify.list.from" ? JSON.stringify(memory) : null),
		setItem() {},
		removeItem() {},
	};
	location.origin = "https://app.example";
	location.href = "https://app.example/source-detail.html?name=gh";
	assert.equal(
		A.listBackHref("sources.html", { fallback: "sources.html", namespace: "prod" }),
		"/sources.html?q=nightly&namespace=prod",
		"对象条目里的 url 仍被采纳（构造成字符串，不能让 [object Object] 混进链接）",
	);
	memory["sources.html"] = "/sources.html?q=nightly";
	assert.equal(A.listBackHref("sources.html", "sources.html"), "/sources.html?q=nightly", "旧格式（裸 URL 字符串）仍然认");
});

test("#1058 事件行有 id 锚点、链路链接带来源，trace 返回按来源回跳", () => {
	const events = readFileSync(path.join(ROOT, "web-src/pages/events.html"), "utf8");
	assert.match(
		events,
		/el\("article", \{ class: "card ev-row", "data-uid": event\.uid, id: "ev-" \+ event\.uid \}\)/,
		"行仍是 article.card.ev-row（e2e 按 #ev-list article / .card[data-uid] 数行），只多一个 id 锚点",
	);
	assert.match(events, /&from=events&ev=/, "链路链接带来源与行锚点（trace 才知道要回哪一行）");
	assert.match(events, /scrollIntoView\(\{ block: "center" \}\)/, "命中行滚到视口中间");
	assert.match(events, /preventScroll: true/, "聚焦命中行但不再改滚动位置");
	assert.match(events, /ev-just-seen/, "临时高亮有类名落地");
	const trace = readFileSync(path.join(ROOT, "web-src/pages/trace.html"), "utf8");
	assert.match(trace, /A\.listBackHref\("source-detail\.html"/, "来源是源详情时回到源详情，不是一律回事件流");
	assert.match(trace, /back_source/, "返回按钮的文案随来源切换");
	assert.match(trace, /flograph-fullscreen-open/, "全屏时 Esc 归退全屏，返回不得抢");
	const detail = readFileSync(path.join(ROOT, "web-src/pages/source-detail.html"), "utf8");
	assert.match(detail, /from: "source"/, "源详情的「查看链路」带来源");
});

test("#1058 trace 页的返回目标按来源解析：events 带回行锚点，source 回源详情", async () => {
	const fromEvents = await b2Page('trace', '?namespace=default&traceUID=trace_mock_t1&from=events&ev=evt_9');
	assert.equal(fromEvents.get('trace-back').href, 'events.html?namespace=default#ev-evt_9', '从事件流进来就回事件流，并保留当前范围与刚看的那行 hash');
	assert.equal(fromEvents.get('trace-back').textContent, '返回事件流');
	const fromSource = await b2Page('trace', '?namespace=default&traceUID=trace_mock_t1&from=source&name=deploy-hook');
	assert.equal(
		fromSource.get('trace-back').href,
		'source-detail.html?namespace=default&name=deploy-hook',
		'从源详情进来就回源详情（不是一律回事件流）',
	);
	assert.equal(fromSource.get('trace-back').textContent, '返回源详情');
	const plain = await b2Page('trace', '?namespace=default&traceUID=trace_mock_t1');
	assert.equal(plain.get('trace-back').href, 'events.html?namespace=default', '深链（没有来源）仍回事件流并保留当前范围');
});

test("#969：页面不自带剪贴板 / toast 副本（剪贴板只有 A.copyText，提示只有 A.toast）", () => {
	const dir = path.join(ROOT, "web-src/pages");
	const pages = readdirSync(dir).filter((n) => n.endsWith(".html"));
	assert.ok(pages.length >= 20, "扫描面非空：" + pages.length);
	for (const name of pages) {
		const src = readFileSync(path.join(dir, name), "utf8");
		const shared = scanPageHtml(name, src).violations.filter(
			(v) => v.rule === RULE.PAGE_CLIPBOARD || v.rule === RULE.PAGE_LOCAL_TOAST,
		);
		assert.deepEqual(shared, [], name + "：剪贴板只能走 A.copyText（#611 的非安全上下文兜底在里面），提示只能走 A.toast（错误进常驻 errorBar，#378）");
	}
	const partials = readFileSync(path.join(ROOT, "web/partials.js"), "utf8");
	assert.match(partials, /function clipWrite\(text\) \{[\s\S]{0,200}?navigator\.clipboard/, "partials.js 是唯一的剪贴板实现");
	assert.equal((partials.match(/function toast\(/g) || []).length, 1, "共享 toast 只有一份");
	assert.doesNotMatch(readFileSync(path.join(ROOT, "web/ui.css"), "utf8"), /^\.toast\s*\{/m, "ui.css 的 .toast 段随页内副本一起下线");
	for (const page of ["keys", "docs", "login", "security"]) {
		const src = readFileSync(path.join(dir, page + ".html"), "utf8");
		assert.match(src, /\bcopyText\(|Anotify\.copyText\(/, page + "：四个复制入口都走共享实现");
	}
	const security = readFileSync(path.join(dir, "security.html"), "utf8");
	assert.match(security, /function recoveryManualCopy\(text\) \{[\s\S]{0,300}?multiline: true/, "恢复码复制失败仍回到 #598④ 的全选弹层");
	assert.equal((security.match(/copyText\([^\n]*recoveryManualCopy/g) || []).length, 2, "两处恢复码复制都把 #598④ 弹层交给共享 copyText");
	assert.doesNotMatch(security, /,\s*true\s*\)/, "提示用 kind 字符串（\"error\"），不再走布尔第二参");
	for (const page of ["keys", "login", "security"]) {
		const src = readFileSync(path.join(dir, page + ".html"), "utf8");
		assert.match(src, /clearCopyFallback\(\)/, page + "：一次性明文/授权链接的 1px 兜底节点必须随弹层关闭一起删掉");
	}
});

/* ================================================================== *
 * F1b · web/mock.js 的 v4 端点
 *
 * 这一节与上面不同：F1a 测的是纯 helper（喂样例对象），这里**真的发请求** ——
 * 在同一个 vm 里加载 partials.js + mock.js，mock 会替换 window.fetch，
 * 于是每条断言背后都是一次真实的路由匹配 + 状态派生。
 * ================================================================== */

const CAP_LIST = "/v1/namespaces/default/capabilities";
const itemByName = (items, name) =>
	items.find((x) => x.metadata && x.metadata.name === name);

const jsonInit = (method, obj) => ({
	method,
	body: obj === undefined ? undefined : JSON.stringify(obj),
});

test("mock: capability 列表是 CapabilityList 信封，status 从事实派生（四条件 + nodes/resolved/observed）", async () => {
	const { req } = loadMock();
	const { status, body } = await req(CAP_LIST);

	assert.equal(status, 200);
	assert.equal(body.apiVersion, "anotify/v1");
	assert.equal(body.kind, "CapabilityList");
	assert.ok(Array.isArray(body.items), "items 必须是数组");
	assert.ok(body.items.length >= 8);

	const fixer = itemByName(body.items, "fixer");
	assert.equal(fixer.kind, "Capability");
	assert.equal(fixer.metadata.namespace, "default");
	assert.equal(fixer.metadata.version, 1);
	assert.ok(fixer.metadata.resourceVersion, "必须带 resourceVersion（CAS 令牌）");
	assert.deepEqual(fixer.spec.next, ["analyze-pr", "lint-fix@1"]);

	// 四个 condition，type 与 reason 都落在 v4 词表里
	assert.deepEqual(
		fixer.status.conditions.map((c) => c.type),
		["Implemented", "NodesAvailable", "DownstreamResolved", "Deployed"],
	);
	const cond = (r, t) => r.status.conditions.find((c) => c.type === t);
	assert.equal(cond(fixer, "Implemented").reason, "Valid");
	assert.equal(cond(fixer, "NodesAvailable").reason, "Valid");
	assert.equal(cond(fixer, "DownstreamResolved").reason, "Valid");
	// anode-laptop 上还是旧 digest → Stale，ready 必须为 false
	assert.equal(cond(fixer, "Deployed").reason, "Stale");
	assert.equal(cond(fixer, "Deployed").status, "False");
	assert.equal(fixer.status.ready, false);
	assert.match(cond(fixer, "Deployed").message, /旧 digest/);

	// nodes[]：候选节点 × deployments 派生的 deployed/stale/missing
	const nodeState = (r, name) => r.status.nodes.find((n) => n.name === name);
	assert.equal(nodeState(fixer, "anode-1").state, "deployed");
	assert.equal(nodeState(fixer, "anode-laptop").state, "stale");
	assert.equal(nodeState(fixer, "anode-offline"), undefined, "未授权的 ns 不该出现在候选里");

	// resolved.next 是解析结果（含版本与 required），不是原始引用
	const next = fixer.status.resolved.next;
	assert.equal(next[0].name, "analyze-pr");
	assert.equal(next[0].version, 2);
	assert.equal(next[0].missing, false);
	assert.equal(next[1].name, "lint-fix");

	// observed：明细数组（不是只给计数），来自 mock 的 emissions / prunes / tasks
	assert.equal(fixer.status.observed.taskId, "tsk_mock_1");
	assert.equal(fixer.status.observed.emits.length, 2);
	assert.equal(fixer.status.observed.emits[0].to, "analyze-pr");
	assert.deepEqual(fixer.status.observed.tasks, { total: 1, failed: 0 });

	// 派生的各种 reason 都在种子里覆盖到（换页面演示时不用现造数据）
	const reasonOf = (name, type) => cond(itemByName(body.items, name), type).reason;
	assert.equal(reasonOf("lint-fix", "NodesAvailable"), "ConfigPending");
	assert.equal(reasonOf("deploy-preview", "NodesAvailable"), "ValueMissing");
	assert.equal(reasonOf("archive", "NodesAvailable"), "CommandMissing");
	assert.equal(reasonOf("sketch", "Implemented"), "Invalid");
	assert.equal(itemByName(body.items, "run-tests").status.ready, true);
	assert.equal(
		byNameOrFail(body.items, "run-tests").status.conditions.find((c) => c.type === "Deployed")
			.reason,
		"Valid",
	);

	const prod = await req("/v1/namespaces/prod/capabilities");
	assert.equal(
		itemByName(prod.body.items, "report.send").status.conditions.find(
			(c) => c.type === "DownstreamResolved",
		).reason,
		"NotFound",
	);
	assert.equal(
		itemByName(prod.body.items, "report.send").status.resolved.next[0].missing,
		true,
	);
	assert.equal(
		itemByName(prod.body.items, "prod-deploy").status.conditions.find(
			(c) => c.type === "NodesAvailable",
		).reason,
		"NodeOffline",
	);
	// observed.pruned：最近一个 task 的剪枝留痕（明细，不是计数）
	assert.equal(
		itemByName(prod.body.items, "prod-deploy").status.observed.pruned[0].reason,
		"param_missing",
	);

	const team = await req("/v1/namespaces/team-a/capabilities");
	assert.equal(
		itemByName(team.body.items, "team-task").status.conditions.find(
			(c) => c.type === "NodesAvailable",
		).reason,
		"NamespaceUnauthorized",
	);
	assert.equal(
		itemByName(team.body.items, "team-missing").status.conditions.find(
			(c) => c.type === "NodesAvailable",
		).reason,
		"NoMatchingNode",
	);

	// partials.js 的严格列表 + 模型层吃得下同一份响应
	let listed = null;
	const { req: req2, A } = loadMock();
	listed = await A.apiList(CAP_LIST);
	assert.equal(listed.items.length, body.items.length);
	assert.deepEqual(plain(listed.warnings), []);
	const model = plain(A.model.capability(listed.items.find((c) => c.metadata.name === "fixer")));
	assert.equal(model.name, "fixer");
	assert.equal(model.conditions.length, 4);
	assert.equal(model.resolvedNext[0].name, "analyze-pr");
	assert.equal(model.observed.emits.length, 2);
	void req2;
});

function byNameOrFail(items, name) {
	const hit = itemByName(items, name);
	assert.ok(hit, "种子里必须有 " + name);
	return hit;
}

test("mock: capability POST 内容寻址（同内容复用同一版本行）；PATCH 只接 displayName/next，改内容 400 immutable_field；DELETE 204", async () => {
	const { req } = loadMock();
	const list = await req(CAP_LIST);
	const fixer = byNameOrFail(list.body.items, "fixer");
	const rv = fixer.metadata.resourceVersion;
	const one = CAP_LIST + "/fixer";
	// 列表是摘要（默认剥 spec.run.files，与真后端 capabilitySpecView 一致）：
	// 要整份贴回去做内容寻址，必须自己取 `?includeBody=true` 的正文。
	const fixerFull = await req(one + "?includeBody=true");
	assert.ok(
		fixerFull.body.spec.run && Object.keys(fixerFull.body.spec.run.files || {}).length,
		"includeBody=true 必须带回 run.files 正文",
	);

	// POST 同名**不再是** 409 AlreadyExists：v4 的 POST 是内容寻址
	// （store.createCapabilityTx）——同内容复用那一行，新内容分配 max+1。
	const reuse = await req(CAP_LIST, jsonInit("POST", {
		apiVersion: "anotify/v1",
		kind: "Capability",
		metadata: { name: "fixer" },
		spec: plain(fixerFull.body.spec),
	}));
	assert.equal(reuse.status, 201);
	assert.equal(reuse.body.kind, "Capability");
	assert.equal(reuse.body.metadata.version, fixer.metadata.version, "同内容 POST 复用同一版本行");

	const noRv = await req(one, jsonInit("PATCH", {
		apiVersion: "anotify/v1",
		kind: "Capability",
		metadata: { name: "fixer" },
		spec: { next: [] },
	}));
	assert.equal(noRv.status, 400);
	assert.equal(noRv.body.reason, "resource_version_required");

	const stale = await req(one, jsonInit("PATCH", {
		apiVersion: "anotify/v1",
		kind: "Capability",
		metadata: { name: "fixer", resourceVersion: "1" },
		spec: { next: [] },
	}));
	assert.equal(stale.status, 409);
	assert.equal(stale.body.reason, "resource_version_conflict");
	assert.equal(stale.body.details.current.resourceVersion, rv, "409 必须带回当前 resourceVersion");

	// PATCH 的**合法面**只有 metadata.displayName 与 spec.next。
	const ok = await req(one, jsonInit("PATCH", {
		apiVersion: "anotify/v1",
		kind: "Capability",
		metadata: { name: "fixer", resourceVersion: rv },
		spec: { next: ["notify"] },
	}));
	assert.equal(ok.status, 200);
	assert.deepEqual(ok.body.spec.next, ["notify"]);
	assert.equal(ok.body.metadata.version, fixer.metadata.version, "next 不是内容：不换版本，也不换 digest");
	assert.equal(ok.body.status.digest, fixer.status.digest, "digest 不含 next");
	assert.notEqual(ok.body.metadata.resourceVersion, rv, "写成功必须换新的 resourceVersion");
	const rv2 = ok.body.metadata.resourceVersion;

	// 内容面不可变（resource_capability.go·immutableCapabilitySpecPatch）：
	// 写 run/params 一律 400 immutable_field —— 静默忽略会让人以为改生效了。
	const immutable = await req(one, jsonInit("PATCH", {
		apiVersion: "anotify/v1",
		kind: "Capability",
		metadata: { name: "fixer", resourceVersion: rv2 },
		spec: Object.assign({}, plain(ok.body.spec), {
			run: { entrypoint: "run.sh", files: { "run.sh": "#!/bin/sh\necho v2\n" } },
		}),
	}));
	assert.equal(immutable.status, 400);
	assert.equal(immutable.body.reason, "immutable_field");
	assert.match(immutable.body.message, /spec\.run/);
	assert.deepEqual((await req(one)).body, ok.body, "immutable_field 拒绝必须零写");

	const withStatus = await req(one, jsonInit("PATCH", {
		apiVersion: "anotify/v1",
		metadata: { name: "fixer", resourceVersion: rv2 },
		spec: {},
		status: { ready: true },
	}));
	assert.equal(withStatus.status, 400);
	assert.equal(withStatus.body.reason, "status_not_writable");

	// 跨命名空间写同一行：kind / namespace 不匹配都要明确拒绝
	const kindBad = await req(one, jsonInit("PATCH", {
		apiVersion: "anotify/v1",
		kind: "Source",
		metadata: { name: "fixer", resourceVersion: rv2 },
		spec: {},
	}));
	assert.equal(kindBad.status, 400);
	assert.equal(kindBad.body.reason, "kind_mismatch");

	const del = await req(one, { method: "DELETE" });
	assert.equal(del.status, 400);
	assert.equal(del.body.reason, "resource_version_required");

	// DELETE 成功是 204 无响应体（resource_capability.go），不是 200+Status
	const delOk = await req(one + "?resourceVersion=" + encodeURIComponent(rv2), {
		method: "DELETE",
	});
	assert.equal(delOk.status, 204);
	assert.equal(delOk.body, null, "204 不得带回响应体");
	const after = await req(CAP_LIST);
	assert.equal(itemByName(after.body.items, "fixer"), undefined, "删掉之后列表里就没有了");
});

test("mock: capability 版本列表 / 单版本 ?includeBody、人工 deploy 写 deployments 事实", async () => {
	const { req } = loadMock();
	const versions = await req(CAP_LIST + "/analyze-pr/versions");
	assert.equal(versions.status, 200);
	assert.equal(versions.body.kind, "CapabilityList", "versions 不是独立 kind：列表仍是 CapabilityList");
	assert.deepEqual(
		versions.body.items.map((v) => v.metadata.version),
		[2, 1],
		"新→旧（metadata.version）",
	);
	assert.ok(
		versions.body.items.every((v) => v.kind === "Capability"),
		"每个版本项都是同一个 Capability 信封",
	);
	assert.ok(
		versions.body.items.every((v) => !("current" in v)),
		"wire 不自造 item.current；当前 = max(metadata.version)",
	);
	assert.equal(Math.max(...versions.body.items.map((v) => v.metadata.version)), 2);

	const v1 = await req(CAP_LIST + "/analyze-pr/versions/1?includeBody=true");
	assert.equal(v1.status, 200);
	assert.equal(v1.body.kind, "Capability", "单版本也是 Capability 信封");
	assert.equal(v1.body.metadata.version, 1);
	assert.ok(v1.body.status.digest, "单版本带 status.digest");
	assert.ok(v1.body.spec.run.files["main.sh"].includes("v1"), "includeBody=true 才带脚本全文");

	const noBody = await req(CAP_LIST + "/analyze-pr/versions/1");
	assert.equal(noBody.body.kind, "Capability");
	assert.equal(noBody.body.metadata.version, 1);
	assert.equal(noBody.body.spec.run.files, undefined, "默认不带正文（run.files 省略）");

	const deployed = await req(CAP_LIST + "/analyze-pr/deploy", jsonInit("POST", { nodes: ["anode-2"] }));
	// deployCapability 的成功码是 200（不是 201），响应是 CapabilityDeployResponse：
	// `{deployed:[…], version}` —— 逐节点结论，不是 DeploymentList 信封。
	assert.equal(deployed.status, 200);
	assert.deepEqual(Object.keys(deployed.body), ["deployed", "version"]);
	assert.equal(deployed.body.version, 2);
	const hit = deployed.body.deployed.find((o) => o.node === "node_mock_anode-2");
	assert.ok(hit, "deployed[].node 是节点 id（不是名字）");
	assert.deepEqual(constKeys(hit), ["node", "requestId", "sent", "state"]);
	assert.equal(hit.state, "pending");
	assert.equal(hit.sent, false, "mock 没有 WS 会话：sent=false 与「离线收下意图」同形");

	// 部署事实写完，能力的 nodes[] 立刻跟着变（status 是读时派生的，没有副本）
	const detail = await req(CAP_LIST + "/analyze-pr");
	const anode2 = detail.body.status.nodes.find((n) => n.name === "anode-2");
	assert.equal(anode2.state, "deployed");
});

test("mock: source GET 投影只有 hookUrl/secretSet（无 token/secret），PATCH 省略 token 保留已有", async () => {
	const { req } = loadMock();
	const list = await req("/v1/namespaces/default/sources");
	assert.equal(list.body.kind, "SourceList");
	const hook = byNameOrFail(list.body.items, "deploy-hook");
	assert.equal(hook.spec.kind, "webhook");
	assert.equal(hook.spec.config.hookUrl, "/v1/hooks/src_mock_deploy_hook");
	assert.equal(hook.spec.config.secretSet, true);
	assert.equal("token" in hook.spec.config, false, "GET 不得回显 token");
	assert.equal("secret" in hook.spec.config, false, "GET 不得回显 secret");
	assert.equal(JSON.stringify(list.body).includes("hmac_mock_secret_deploy_hook"), false);
	// api-conventions §7.2：targetsResolved 是 boolean，不是解析后的数组
	assert.equal(hook.status.targetsResolved, true);
	assert.equal(typeof hook.status.targetsResolved, "boolean");
	assert.equal(hook.status.health, "ok");

	const kinds = list.body.items.map((s) => s.spec.kind);
	assert.ok(kinds.includes("cron"));
	assert.ok(kinds.includes("webhook"));
	assert.ok(kinds.includes("manual"));
	const nightly = byNameOrFail(list.body.items, "nightly");
	assert.equal(nightly.spec.config.expr, "0 3 * * *");
	assert.equal(nightly.spec.config.tz, "UTC");
	assert.ok(nightly.status.nextFireAt, "cron 才有 nextFireAt");
	assert.equal(byNameOrFail(list.body.items, "paused-hook").status.health, "disabled");

	// 没有 target 的源（prod-noop）：targetsResolved 是 false（boolean 口径）
	const prodList = await req("/v1/namespaces/prod/sources");
	assert.equal(
		byNameOrFail(prodList.body.items, "prod-noop").status.targetsResolved,
		false,
	);

	// PATCH 不写 token = 保留已有（hookUrl 不变）
	const patched = await req("/v1/namespaces/default/sources/deploy-hook", jsonInit("PATCH", {
		kind: "Source",
		metadata: { name: "deploy-hook", resourceVersion: hook.metadata.resourceVersion },
		spec: {
			kind: "webhook",
			enabled: true,
			config: { payloadSchema: { type: "object" } },
			targets: [{ capability: "fixer", params: { repo: "$(payload.repo)" } }],
		},
	}));
	assert.equal(patched.status, 200);
	assert.equal(patched.body.spec.config.hookUrl, "/v1/hooks/src_mock_deploy_hook");
	assert.equal("token" in patched.body.spec.config, false);
	const readOnlyPatch = await req("/v1/namespaces/default/sources/deploy-hook", jsonInit("PATCH", {
		kind: "Source",
		metadata: { resourceVersion: patched.body.metadata.resourceVersion },
		spec: { config: { secretSet: false } },
	}));
	assert.equal(readOnlyPatch.status, 400);
	assert.equal(readOnlyPatch.body.reason, "unknown_field");
	const readOnlyPost = await req("/v1/namespaces/default/sources", jsonInit("POST", {
		kind: "Source",
		metadata: { name: "read-only-hook" },
		spec: { kind: "webhook", config: { hookUrl: "/v1/hooks/x", secretSet: true }, targets: [] },
	}));
	assert.equal(readOnlyPost.status, 400);
	assert.equal(readOnlyPost.body.reason, "unknown_field");

	const kindChange = await req("/v1/namespaces/default/sources/deploy-hook", jsonInit("PATCH", {
		kind: "Source",
		metadata: { name: "deploy-hook", resourceVersion: patched.body.metadata.resourceVersion },
		spec: { kind: "cron", config: { expr: "0 0 * * *" }, targets: [] },
	}));
	assert.equal(kindChange.status, 400);
	assert.equal(kindChange.body.reason, "source_kind_immutable");

	// 新建 webhook 不给 token：服务端生成，响应里仍然只有 hookUrl
	const created = await req("/v1/namespaces/default/sources", jsonInit("POST", {
		kind: "Source",
		metadata: { name: "new-hook" },
		spec: { kind: "webhook", enabled: true, config: {}, targets: [] },
	}));
	assert.equal(created.status, 201);
	assert.match(created.body.spec.config.hookUrl, /^\/v1\/hooks\/src_mock_new-hook/);
	assert.equal("token" in created.body.spec.config, false);
	assert.equal(created.body.status.health, "blocked", "没有 target 的源是 blocked，不是 ok");
	assert.equal(created.body.status.targetsResolved, false, "没有 target 不算“已解析”");

	// 配置期校验：源参数里写 $(vars.…) 是错误
	const badTmpl = await req("/v1/namespaces/default/sources", jsonInit("POST", {
		kind: "Source",
		metadata: { name: "bad-tmpl" },
		spec: {
			kind: "manual",
			enabled: true,
			config: {},
			targets: [{ capability: "fixer", params: { repo: "$(vars.SOURCE_ROOT)" } }],
		},
	}));
	assert.equal(badTmpl.status, 400);
	assert.equal(badTmpl.body.reason, "invalid_source_config");
});

test("mock: 读面默认剥 run.files（?includeBody=true 才回全文）；两条 /yaml 路由回可贴回的定义", async () => {
	const { req } = loadMock();

	// ① 列表/详情默认是摘要：只剥 `run.files`，entrypoint 等其它字段仍在。
	//    这与真后端 capabilitySpecView 一致（否则「详情不懒加载正文」的 bug 在预览里看不见）。
	const list = await req(CAP_LIST);
	const listed = itemByName(list.body.items, "analyze-pr");
	assert.equal(listed.spec.run.files, undefined, "列表默认不携带脚本正文");
	assert.ok(listed.spec.run.entrypoint, "只剥 files：entrypoint 仍在摘要里");
	const summary = await req(CAP_LIST + "/analyze-pr");
	assert.equal(summary.body.spec.run.files, undefined, "单资源默认也不携带正文");

	// ② ?includeBody=true 才回全文（详情面板/编辑器走的就是这条）
	const full = await req(CAP_LIST + "/analyze-pr?includeBody=true");
	const files = full.body.spec.run.files;
	assert.ok(files && Object.keys(files).length, "includeBody=true 必须回 run.files 正文");
	const entryPath = Object.keys(files)[0];

	// ③ 能力的原始 YAML：完整定义（含 run.files 全文），且**不是**资源信封
	const capYaml = await req(CAP_LIST + "/analyze-pr/yaml");
	assert.equal(capYaml.status, 200);
	assert.deepEqual(Object.keys(capYaml.body).sort(), ["yaml"], "响应只认 {yaml}（E1 信封规则：没有 apiVersion/metadata）");
	assert.equal(typeof capYaml.body.yaml, "string");
	const doc = capYaml.body.yaml;
	assert.match(doc, /^apiVersion: anotify\/v1$/m);
	assert.match(doc, /^kind: Capability$/m);
	assert.match(doc, /^ {2}version: 2$/m, "metadata 带当前版本（最高版本）");
	assert.match(doc, /^spec:$/m);
	assert.match(doc, /^ {2}run:$/m);
	assert.ok(doc.includes(entryPath + ": |"), "run.files 的正文必须进 YAML（块标量）");
	assert.ok(doc.includes(String(files[entryPath]).split("\n")[0].trim()), "脚本正文逐字保留");
	assert.equal(doc.includes("namespace: default"), false, "metadata 不写 namespace（可整份贴回 playbook 包）");
	assert.equal((await req(CAP_LIST + "/ghost-cap/yaml")).status, 404, "不存在的能力 → 404（与 get 同语义）");

	// ④ 源的原始 YAML：读投影（只有 hookUrl/secretSet），**绝无**凭据明文
	const srcYaml = await req("/v1/namespaces/default/sources/deploy-hook/yaml");
	assert.equal(srcYaml.status, 200);
	const sdoc = srcYaml.body.yaml;
	assert.match(sdoc, /^kind: Source$/m);
	assert.match(sdoc, /^ {2}enabled: true$/m);
	assert.ok(sdoc.includes("hookUrl: "), "读投影只有 hookUrl");
	assert.match(sdoc, /^ {4}secretSet: true$/m, "secret 只报「设了没有」");
	assert.equal(sdoc.includes("hmac_mock_secret_deploy_hook"), false, "secret 明文绝不能进 YAML（红线）");
	assert.equal(sdoc.includes("secret:"), false, "连 secret 字段都不该出现");
	assert.equal((await req("/v1/namespaces/default/sources/ghost-src/yaml")).status, 404);
});

test("mock: Source W6 fire / saved+draft preview: exact receipts and zero persistence", async () => {
 const {req, Mock} = loadMock();
 const before = JSON.stringify(Mock.state);
 const path = "/v1/namespaces/default/sources/deploy-hook";
 const payload = {repo:"acme/api", environment:"staging"};
 const dry = await req(path+"/dry-run", jsonInit("POST", {payload}));
 assert.equal(dry.status,200);
 assert.deepEqual(Object.keys(dry.body).sort(),["pruned","targets"]);
 assert.equal(dry.body.targets[0].state,"ready");
 assert.equal(dry.body.targets[0].params.repo,"acme/api");
 assert.equal(dry.body.targets[0].params.environment,"staging");
 assert.equal(JSON.stringify(Mock.state), before, "preview: no source/RV/event/task/dedup write");
 const fire = await req(path+"/fire", jsonInit("POST", {payload}));
 assert.equal(fire.status,200);
 assert.deepEqual(Object.keys(fire.body).sort(),["duplicate","eventId","pruned","tasks","traceId"]);
 assert.equal(fire.body.duplicate,false);
 assert.ok(fire.body.eventId && fire.body.traceId);
 assert.equal(fire.body.tasks.length,1);
 assert.deepEqual(Object.keys(fire.body.tasks[0]).sort(),["capability","taskId","version"]);
 assert.equal(fire.body.tasks[0].capability,"fixer");
 assert.deepEqual(fire.body.pruned,[]);
 const task = await req("/v1/namespaces/default/tasks/"+fire.body.tasks[0].taskId);
 assert.equal(task.body.status.phase,"pending", "acceptance does not imply success");
 const event = (await req("/v1/namespaces/default/events")).body.items.find(e=>e.metadata.name===fire.body.eventId);
 assert.equal(event.spec.reason,"Ingested");
 assert.equal(event.spec.traceUID,fire.body.traceId);
 assert.equal(event.spec.involvedObject.name,"deploy-hook");
 assert.deepEqual(event.spec.payload,payload);
 const schema = await req(path+"/fire", jsonInit("POST",{payload:{environment:"prod"}}));
 assert.equal(schema.status,200);
 assert.equal(schema.body.tasks.length,0);
 assert.equal(schema.body.pruned[0].reason,"event_schema");
 const param = await req("/v1/namespaces/default/sources/nightly/fire",jsonInit("POST",{payload:{suite:"smoke"}}));
 assert.equal(param.body.tasks.length,0);
 assert.equal(param.body.pruned[0].reason,"param_schema");
 assert.equal(param.body.pruned[0].capability,"run-tests");
 const noop=await req("/v1/namespaces/prod/sources/prod-noop/fire",jsonInit("POST",{}));
 assert.equal(noop.status,200); assert.ok(noop.body.eventId && noop.body.traceId);
 assert.equal(noop.body.pruned[0].reason,"no_target");
 const snapshot=JSON.stringify(Mock.state);
 const draft={apiVersion:"anotify/v1",kind:"Source",metadata:{name:"draft"},spec:{kind:"webhook",enabled:true,config:{},targets:[{capability:"fixer",params:{repo:"$(payload.repo)"}},{capability:"unknown",params:{}}]}};
 const preview=await req("/v1/namespaces/default/sources/dry-run",jsonInit("POST",{source:draft,payload:{}}));
 assert.equal(preview.status,200);
 assert.deepEqual(preview.body.targets.map(t=>t.state),["pruned","missing"]);
 assert.equal(preview.body.targets[0].reason,"param_missing");
 assert.match(preview.body.targets[0].detail,/repo/);
 assert.equal(preview.body.targets[1].reason,"no_target");
 assert.equal(JSON.stringify(Mock.state),snapshot,"draft preview must make zero writes");
});


test("mock: node 列表/详情是 v4 信封；?namespace= 带 context/namespaceVars/effectiveVars", async () => {
	const { req, A } = loadMock();
	const list = await req("/v1/nodes");
	assert.equal(list.body.kind, "NodeList");
	assert.ok(list.body.items.length >= 4);
	const n1 = byNameOrFail(list.body.items, "anode-1");
	assert.equal(n1.kind, "Node");
	assert.equal(n1.metadata.namespace, undefined, "Node 是 cluster-scoped，没有 namespace");

	const st = n1.status;
	for (const key of [
		"hostIP",
		"hostname",
		"os",
		"arch",
		"capacity",
		"workRoot",
		"homeDir",
		"localVars",
		"nodeVars",
		"machineVars",
		"configRevision",
		"appliedRevision",
		"appliedHash",
		"effectiveNamespaces",
		"agentVersion",
		"instances",
		"lastSeenAt",
	]) {
		assert.ok(key in st, "Node.status 缺字段 " + key);
	}
	assert.equal(st.localVars.SOURCE_ROOT, "/srv/src");
	assert.equal(st.nodeVars.TOOLCHAIN, "/opt/go1.25");
	assert.equal(st.machineVars.SOURCE_ROOT, "/srv/src", "machineVars = node ∪ local（local 压住）");
	assert.deepEqual(st.effectiveNamespaces, ["default", "prod"]);
	assert.equal("namespaceVars" in st, false, "没有 ?namespace= 就不该有 ns 上下文");
	assert.equal("effectiveVars" in st, false, "不许给一份扁平 effectiveVars 假装覆盖全部 ns");

	// ConfigPending 的节点：appliedRevision 落后 configRevision
	const n2 = byNameOrFail(list.body.items, "anode-2");
	assert.notEqual(n2.status.appliedRevision, n2.status.configRevision);
	assert.equal(plain(A.model.node(n2)).pending, true);

	// 授权交集为空：本机申报 default，中枢授权 team-a
	const n3 = byNameOrFail(list.body.items, "anode-3");
	assert.deepEqual(n3.status.effectiveNamespaces, []);

	const detail = await req("/v1/nodes/anode-1?namespace=prod");
	assert.equal(detail.status, 200);
	// v4：读上下文在信封顶层（Node.context），有效值在 status.effectiveVars
	assert.equal(detail.body.context.namespace, "prod");
	assert.equal(detail.body.status.namespaceVars.SLACK_CHANNEL, "#prod");
	assert.equal(detail.body.status.effectiveVars.NOTIFY_URL.value, "https://hooks.example/notify/prod");
	assert.equal(detail.body.status.effectiveVars.NOTIFY_URL.source, "namespace");
	assert.equal(detail.body.status.machineVars.TOOLCHAIN, "/opt/go1.25");

	const missingNs = await req("/v1/nodes/anode-1?namespace=nope");
	assert.equal(missingNs.status, 404);
	assert.equal(missingNs.body.kind, "Status");

	const missingNode = await req("/v1/nodes/ghost");
	assert.equal(missingNode.status, 404);
});

test("mock: DELETE /v1/namespaces/{name} 默认 409 列 causes，force=true 才级联，最后一个不可删", async () => {
	const { req } = loadMock();
	const one = await req("/v1/namespaces/team-a");
	const rv = one.body.metadata.resourceVersion;
	const noToken = await req("/v1/namespaces/team-a", jsonInit("DELETE"));
	assert.equal(noToken.status, 400, "DELETE 必须带 resourceVersion（CAS 在 query）");
	const blocked = await req(`/v1/namespaces/team-a?resourceVersion=${rv}`, jsonInit("DELETE"));
	assert.equal(blocked.status, 409);
	assert.equal(blocked.body.reason, "Conflict");
	const causes = blocked.body.details.causes;
	assert.ok(causes.length >= 1, "非空命名空间必须给出阻塞清单");
	for (const cause of causes) {
		assert.equal(cause.field, "blocking");
		assert.match(cause.message, /^[a-z][a-z0-9_]*=\d+$/, "cause 形状必须与 store 的 Blocking 一致：" + cause.message);
	}
	assert.ok(causes.some((c) => c.message.startsWith("capabilities=")), "team-a 的种子能力必须在清单里");
	assert.equal((await req("/v1/namespaces/team-a")).status, 200, "被阻塞的删除是零写");
	const forced = await req(`/v1/namespaces/team-a?resourceVersion=${rv}&force=true`, jsonInit("DELETE"));
	assert.equal(forced.status, 204);
	assert.equal((await req("/v1/namespaces/team-a")).status, 404);
	const prod = await req("/v1/namespaces/prod");
	assert.equal((await req(`/v1/namespaces/prod?resourceVersion=${prod.body.metadata.resourceVersion}&force=true`, jsonInit("DELETE"))).status, 204);
	const last = await req("/v1/namespaces/default");
	const refused = await req(`/v1/namespaces/default?resourceVersion=${last.body.metadata.resourceVersion}&force=true`, jsonInit("DELETE"));
	assert.equal(refused.status, 400, "最后一个命名空间不可删");
	assert.equal((await req("/v1/namespaces/default")).status, 200);
});

test("mock: task 只读列表/详情（phase 小写、attempt、waitingReason、envDiagnostics 无值）+ cancel/abandon", async () => {
	const { req } = loadMock();
	const list = await req("/v1/namespaces/default/tasks");
	assert.equal(list.body.kind, "TaskList");
	const names = list.body.items.map((t) => t.metadata.name);
	for (const n of ["tsk_mock_1", "tsk_mock_5", "tsk_mock_6", "tsk_mock_7"]) {
		assert.ok(names.includes(n), "种子任务缺 " + n);
	}
	const phases = list.body.items.map((t) => t.status.phase);
	for (const p of ["pending", "running", "succeeded", "failed"]) {
		assert.ok(phases.includes(p), "种子任务缺 phase " + p);
	}

	const t5 = await req("/v1/namespaces/default/tasks/tsk_mock_5");
	assert.equal(t5.body.kind, "Task");
	assert.equal(t5.body.status.phase, "pending");
	assert.equal(t5.body.status.waitingReason, "retry_backoff");
	assert.ok(t5.body.status.nextAttemptAt, "waitingReason 非空时必须有 nextAttemptAt");
	assert.equal(t5.body.status.attempt, 2);
	assert.equal(t5.body.status.attempts.length, 1, "attempt>1 时要有 attempt 历史");

	const t4 = await req("/v1/namespaces/default/tasks/tsk_mock_4");
	assert.equal(t4.body.status.phase, "failed");
	assert.equal(t4.body.status.attempt, 3);
	assert.equal(t4.body.status.attempts.length, 3);
	assert.equal(t4.body.status.result.error.reason, "max_attempts_exceeded");

	// envDiagnostics：只有名字 + 来源，五类来源都在种子里
	const t1 = await req("/v1/namespaces/default/tasks/tsk_mock_1");
	const sources = t1.body.status.envDiagnostics.map((e) => e.source);
	assert.deepEqual(sources.sort(), ["builtin", "local", "namespace", "node", "passthrough"]);
	assert.equal(keysDeep(t1.body.status.envDiagnostics).has("value"), false, "不得回显任何值");

	// W6/A1: actual archive lines; unavailable node is an error, not empty success.
	const log = await req("/v1/namespaces/default/tasks/tsk_mock_2/logs");
	assert.equal(log.body.taskId, "tsk_mock_2");
	assert.equal(log.body.attempt, 1);
	assert.match(log.body.lines.map(line => line.text).join("\n"), /issues found/);
	assert.equal(log.body.truncated, true);
	const noLog = await req("/v1/namespaces/prod/tasks/tsk_mock_10/logs");
	assert.equal(noLog.status, 503);
	assert.equal(noLog.body.reason, "node_offline");

	// W6 emissions keeps the same two acceptance facts under the canonical wrapper.
	const em = await req("/v1/namespaces/default/tasks/tsk_mock_1/emissions");
	assert.equal(em.body.metadata.continue, "");
	assert.equal(em.body.items.length, 2);
	assert.equal(em.body.items[0].to, "analyze-pr");
	assert.equal(em.body.items[0].taskId, "tsk_mock_2");

	const cancelled = await req("/v1/namespaces/default/tasks/tsk_mock_7/cancel", jsonInit("POST", {}));
	assert.equal(cancelled.status, 200);
	assert.equal(cancelled.body.status.phase, "cancelled");
	assert.equal(cancelled.body.status.result.error.reason, "cancelled_by_user");
	const again = await req("/v1/namespaces/default/tasks/tsk_mock_7/cancel", jsonInit("POST", {}));
	assert.equal(again.status, 409);
	assert.equal(again.body.reason, "Conflict");

	const abandoned = await req("/v1/namespaces/default/tasks/tsk_mock_5/abandon", jsonInit("POST", {}));
	assert.equal(abandoned.body.status.phase, "abandoned");

	// Task 只读：不能 POST 创建
	const create = await req("/v1/namespaces/default/tasks", jsonInit("POST", { kind: "Task" }));
	assert.equal(create.status, 405);
	assert.equal(create.body.kind, "Status");
});

test("mock: rerun 的 params 是覆盖（浅合并原任务输入）而非 400（#861，镜像 api 的浅覆盖语义）", async () => {
	const { req } = loadMock();
	const orig = await req("/v1/namespaces/default/tasks/tsk_mock_1");
	assert.deepEqual(orig.body.spec.params, { repo: "acme/api", environment: "prod" });

	const overridden = await req(
		"/v1/namespaces/default/tasks/tsk_mock_1/rerun",
		jsonInit("POST", { params: { environment: "staging" } }),
	);
	assert.equal(overridden.status, 200);
	assert.equal(overridden.body.kind, "Task");
	assert.equal(overridden.body.spec.rerunOf, "tsk_mock_1");
	assert.deepEqual(
		overridden.body.spec.params,
		{ repo: "acme/api", environment: "staging" },
		"只改给出的键，其余沿用原任务",
	);

	for (const body of [{}, { params: null }, { params: {} }]) {
		const res = await req(
			"/v1/namespaces/default/tasks/tsk_mock_1/rerun",
			jsonInit("POST", body),
		);
		assert.equal(res.status, 200, JSON.stringify(body));
		assert.deepEqual(
			res.body.spec.params,
			{ repo: "acme/api", environment: "prod" },
			"省略 / null / {} = 不覆盖任何字段：" + JSON.stringify(body),
		);
	}

	const after = await req("/v1/namespaces/default/tasks/tsk_mock_1");
	assert.deepEqual(after.body.spec.params, { repo: "acme/api", environment: "prod" }, "原任务不被写回");

	const notObject = await req(
		"/v1/namespaces/default/tasks/tsk_mock_1/rerun",
		jsonInit("POST", { params: "environment=staging" }),
	);
	assert.equal(notObject.status, 400);
	assert.equal(notObject.body.reason, "BadRequest");
});

test("mock: edges / deployments 是只读投影（无 port/priority）；trace 是 {events,tasks,pruned}", async () => {
	const { req } = loadMock();
	const edges = await req("/v1/namespaces/default/edges");
	// 契约：`{items}` 文档，没有 apiVersion/kind（resource.yaml · EdgeList）。
	assert.deepEqual(Object.keys(edges.body), ["items"]);
	const e = edges.body.items[0];
	// v4 CapabilityEdge：wire 只有 from/to/kind（enum capability|source）。
	assert.deepEqual(constKeys(e), ["from", "kind", "to"]);
	assert.equal("port" in e, false);
	assert.equal("priority" in e, false);
	assert.ok(edges.body.items.some((x) => x.kind === "source" && x.from === "deploy-hook"));
	assert.ok(
		edges.body.items.some(
			(x) => x.kind === "capability" && x.from === "fixer" && x.to === "analyze-pr",
		),
		"能力边来自 spec.next",
	);

	const deps = await req("/v1/namespaces/default/deployments");
	// 契约（resource.yaml · DeploymentList）：裸 `{deployments}` 投影，没有 apiVersion/kind/items。
	// 这一条是 #435 的产品 bug 的直接回归断言：mock 以前发的 DeploymentList 信封，
	// 把页面对照 mock 写的 apiList 隐藏到了真实服务才爆（malformed_list）。
	assert.deepEqual(Object.keys(deps.body), ["deployments"]);
	const d = deps.body.deployments.find(
		(x) => x.capability === "fixer" && x.nodeId === "node_mock_anode-1",
	);
	assert.ok(d);
	// wire 只有 Deployment schema 的字段（v3 的 spec/node/status 一个都不能有）。
	assert.deepEqual(constKeys(d), [
		"capability",
		"capabilityId",
		"createdAt",
		"digest",
		"id",
		"namespaceId",
		"nodeId",
		"reason",
		"state",
		"updatedAt",
		"version",
	]);
	assert.equal(typeof d.createdAt, "number", "createdAt 是整数秒（schema: integer）");
	assert.equal(d.state, "applied", "state 是节点回报的状态，不是把 stale/missing 塞进来");
	assert.ok(d.digest.startsWith("sha256:"));
	// 旧 digest 的节点也只是一行 applied 事实（stale 是能力 status 的派生结论）；
	// 同一能力两行的 digest 不同，就是“持有旧 digest”的真事实。
	const stale = deps.body.deployments.find(
		(x) => x.capability === "fixer" && x.nodeId === "node_mock_anode-laptop",
	);
	assert.ok(stale);
	assert.notEqual(stale.digest, d.digest);
	// ?nodeId= 是服务端过滤（页面按 id 取自己那一行）：只回这一台。
	const only = await req("/v1/namespaces/default/deployments?nodeId=node_mock_anode-laptop");
	assert.ok(only.body.deployments.length >= 2);
	assert.deepEqual(
		only.body.deployments.map((x) => x.nodeId),
		only.body.deployments.map(() => "node_mock_anode-laptop"),
	);
	assert.ok(only.body.deployments.some((x) => x.capability === "fixer"));

	const trace = await req("/v1/namespaces/default/traces/trace_mock_t1");
	assert.equal(trace.status, 200);
	// TraceView 是读模型：api/events.yaml 明确没有 apiVersion/kind/metadata/traceUID 自述字段。
	assert.deepEqual(Object.keys(trace.body).sort(), [
		"deletedCapabilities",
		"events",
		"pruned",
		"relatedTraces",
		"tasks",
	]);
	assert.deepEqual(trace.body.relatedTraces, [], "mock 没有旧数据散开的 trace");
	assert.ok(trace.body.tasks.every((t) => t.status.attemptIndex === 1), "没有重跑链 → 第 1 轮");
	assert.ok(trace.body.tasks.length >= 5);
	assert.ok(trace.body.events.length >= 3);
	assert.equal(trace.body.pruned[0].reason, "param_schema");
	assert.ok(trace.body.tasks.every((t) => t.kind === "Task"), "trace 里的任务是资源信封");

	const absent = await req("/v1/namespaces/default/traces/nope");
	assert.equal(absent.status, 404);
});

test("mock: 重跑续在原 trace 上（attemptIndex 递增，不新开 trace）+ params 浅覆盖", async () => {
	const { req } = loadMock();
	const orig = await req("/v1/namespaces/default/tasks/tsk_mock_4");
	assert.equal(orig.body.status.phase, "failed");
	const origTrace = orig.body.spec.traceUID;
	assert.ok(origTrace);

	// 写侧与读侧必须同一套语义（旧 mock 在这里开新 trace + attemptIndex 兜底成 1）。
	const first = await req("/v1/namespaces/default/tasks/tsk_mock_4/rerun", {
		method: "POST",
		body: JSON.stringify({}),
	});
	assert.equal(first.status, 200);
	assert.equal(first.body.spec.rerunOf, "tsk_mock_4");
	assert.equal(first.body.spec.traceUID, origTrace, "重跑继承原 trace");
	assert.equal(first.body.status.attemptIndex, 2, "第一次重跑 = 链上第 2 次尝试");
	assert.deepEqual(first.body.spec.params, { suite: "unit" }, "不传 params：原样复制原任务输入");

	const second = await req(
		`/v1/namespaces/default/tasks/${first.body.metadata.name}/rerun`,
		{ method: "POST", body: JSON.stringify({ params: { round: 3 } }) },
	);
	assert.equal(second.status, 200);
	assert.equal(second.body.spec.traceUID, origTrace);
	assert.equal(second.body.status.attemptIndex, 3, "链上第 3 次尝试");
	assert.deepEqual(
		second.body.spec.params,
		{ suite: "unit", round: 3 },
		"params 是浅覆盖：原任务的 suite 留着",
	);

	const trace = await req("/v1/namespaces/default/traces/" + origTrace);
	const chain = trace.body.tasks
		.filter((t) => t.metadata.name === "tsk_mock_4" || t.spec.rerunOf)
		.map((t) => t.status.attemptIndex)
		.sort();
	assert.deepEqual(chain, [1, 2, 3], "同一条 trace 里看得到三次尝试的先后");
	assert.deepEqual(trace.body.relatedTraces, [], "新数据不散，不需要旧数据指针");

	const after = await req("/v1/namespaces/default/tasks/tsk_mock_4");
	assert.deepEqual(after.body, orig.body, "重跑不改写原任务");
});

function constKeys(obj) {
	return Object.keys(obj).sort();
}

test("mock: 已删除的 v3 端点返回 404 Status（不是 501，也不是静默成功）", async () => {
	const { req } = loadMock();
	const cases = [
		["PUT", "/v1/namespaces/default/capabilities/fixer/downstreams"],
		["POST", "/v1/edges"],
		["DELETE", "/v1/edges"],
		["POST", "/v1/namespaces/default/edges"],
		["DELETE", "/v1/namespaces/default/edges"],
		["GET", "/v1/namespaces/default/capabilities/fixer/artifact"],
		["GET", "/v1/namespaces/default/capabilities/fixer/revisions"],
		["POST", "/v1/namespaces/default/deployments"],
		["DELETE", "/v1/namespaces/default/deployments"],
		["GET", "/v1/capabilities"],
		["GET", "/v1/sources"],
		["GET", "/v1/tasks"],
		["GET", "/v1/playbooks"],
		["GET", "/v1/edges"],
		["GET", "/v1/deployments"],
		["GET", "/v1/traces/t1"],
		["POST", "/v1/events"],
		["GET", "/v1/orgs"],
	];
	for (const [method, path] of cases) {
		const res = await req(path, { method });
		assert.equal(res.status, 404, method + " " + path + " 必须 404");
		assert.equal(res.body.kind, "Status", method + " " + path + " 错误体必须是 Status");
		assert.equal(res.body.reason, "NotFound");
		assert.ok(res.body.message, "要给出可显示的人话");
	}
});

test("mock: 真正没实现的新接口仍是 501 + 既有 warn 文案（e2e 门禁文案不能改）", async () => {
	const warns = [];
	const { req, sandbox } = loadMock();
	sandbox.console = Object.assign({}, console, {
		warn: (...args) => warns.push(args.join(" ")),
	});
	// 用一个**确实没有**实现的路由：/v1/orphans 已经实现了（孤儿任务页），不能当反例。
	const res = await req("/v1/mock-unimplemented-probe?namespace=default");
	assert.equal(res.status, 501);
	assert.ok(
		warns.some((w) => w.includes("mock 未实现")),
		"warn 文案必须含 'mock 未实现'（e2e 靠这个子串判定覆盖）",
	);
});

test("mock: ?mockFail=1 强制错误态；MockApi 旋钮（state/reset/capByName/noAgentBinary/failUpgrade/latency）", async () => {
	const { req, Mock } = loadMock();
	const fail = await req("/v1/stats?namespace=default&mockFail=1");
	assert.equal(fail.status, 500);
	assert.equal(fail.body.kind, "Status");
	assert.match(fail.body.message, /mock 强制失败/);

	assert.ok(Mock.state.tasks.length > 0);
	assert.equal(Mock.capByName("fixer").name, "fixer");
	assert.equal(Mock.capByName("ghost"), null);
	assert.equal(Mock.noAgentBinary(), false);
	assert.equal(Mock.noAgentBinary(false), true);
	assert.equal(Mock.failUpgrade("bad_sha"), "bad_sha");
	assert.equal(Mock.failUpgrade(""), "");
	assert.equal(Mock.latency(0), 0);
	assert.equal(typeof Mock.reset, "function");
});

test("mock: stats / console.events 必须显式给 namespace（不再默认全 ns）", async () => {
	const { req } = loadMock();
	const noNs = await req("/v1/stats");
	assert.equal(noNs.status, 400);
	assert.equal(noNs.body.kind, "Status");

	const consoleNoNs = await req("/v1/console/events");
	assert.equal(consoleNoNs.status, 400);

	const stats = await req("/v1/stats?namespace=default");
	assert.equal(stats.status, 200);
	assert.equal(typeof stats.body.total, "number");
	assert.equal(typeof stats.body.finishedTasks, "number");
	assert.ok(Array.isArray(stats.body.daily));
	assert.equal(stats.body.daily.length, 7);
	assert.equal(stats.body.nodesTotal, 3, "default 的候选节点数（授权交集）");

	const all = await req("/v1/stats?namespace=*");
	assert.ok(all.body.total >= stats.body.total, "* = 跨 ns 汇总（显式请求才给）");

	const rows = await req("/v1/console/events?namespace=default");
	assert.equal(rows.status, 200);
	assert.equal(rows.body.kind, "EventList");
	assert.ok(Array.isArray(rows.body.items));
	assert.equal(rows.body.metadata.continue, "", "W6 metadata.continue, not a flat wrapper");
	const row = rows.body.items.find(r => r.spec.reason === "Ingested");
	assert.ok(row.spec.deliveryId, "Event spec deliveryId remains visible");
	assert.ok(row.status.dispatched >= 1, "T1 建过任务 → dispatched 是真实数字");
	assert.equal(row.status.prunedCount, 1, "T1 有 1 条纯剪枝（param_schema）");
	assert.deepEqual(row.status.pruned, {
		reason: "param_schema",
		detail: "run-tests@3 params.suite: 期望 unit|integration|e2e",
	});
	assert.equal(row.metadata.namespace, "default");
});

/* ------------------------------------------------------------------ *
 * F1b · 图投影（graphs.js / traceview.js）去 v3 模型
 * ------------------------------------------------------------------ */

test("graphs: sourceTopology 只吃 v4 字段（spec.next / spec.targets / edges），边没有 port/outputs", async () => {
	const { req, sandbox } = loadMock({ graphs: true });
	const G = sandbox.AnotifyGraphs;
	const [srcRes, capRes, edgeRes] = await Promise.all([
		req("/v1/namespaces/default/sources"),
		req("/v1/namespaces/default/capabilities"),
		req("/v1/namespaces/default/edges"),
	]);
	const topo = G.sourceTopology({
		sources: srcRes.body.items,
		source: "deploy-hook",
		capabilities: capRes.body.items,
		edges: edgeRes.body.items,
	});

	const ids = topo.nodes.map((n) => n.id).sort();
	assert.deepEqual(plain(ids), ["analyze-pr", "deploy-preview", "fixer", "lint-fix", "run-tests"]);
	// 结构身份：空 next 的能力是终点；其余是管道
	const node = (id) => topo.nodes.find((n) => n.id === id);
	assert.equal(node("fixer").kind, "pipe");
	assert.equal(node("deploy-preview").kind, "end");
	assert.equal(node("fixer").entry, true, "源直接指向的能力是入口");
	assert.equal(node("analyze-pr").entry, false);
	// v4 没有 deadport 伪节点（"声明了出口却没接下游"这个概念不存在）
	assert.ok(topo.nodes.every((n) => !("deadport" in n)));

	// 边：端口语义整体消失；`name@version` 的引用收敛到名字节点
	for (const e of topo.edges) {
		assert.deepEqual(plain(Object.keys(e).sort()), ["cycle", "from", "muted", "port", "to"]);
		assert.equal(e.port, "", "v4 没有端口：port 恒为空串");
		assert.equal("showPort" in e, false);
	}
	assert.ok(topo.edges.some((e) => e.from === "fixer" && e.to === "lint-fix"));
	assert.ok(topo.edges.some((e) => e.from === "lint-fix" && e.to === "run-tests"));

	// 未解析的引用画成 unknown（DownstreamResolved=False 在图上的样子）
	const prod = await Promise.all([
		req("/v1/namespaces/prod/capabilities"),
		req("/v1/namespaces/prod/edges"),
		req("/v1/namespaces/prod/sources"),
	]);
	const prodTopo = G.sourceTopology({
		capabilities: prod[0].body.items,
		edges: prod[1].body.items,
		sources: prod[2].body.items,
	});
	const ghost = prodTopo.nodes.find((n) => n.id === "ghost-cap");
	assert.ok(ghost, "解析不到的 next 也要出现在图上");
	assert.equal(ghost.unknown, true);
	assert.equal(ghost.kind, "unknown");

	// 空数据不抛（图库空态由页面负责）
	assert.deepEqual(plain(G.sourceTopology({}).nodes), []);
	assert.deepEqual(plain(G.sourceTopology({ capabilities: [], sources: [] }).edges), []);
});

test("graphs: taskOf 用 v4 任务字段（phase 小写、parentTaskId、ISO 时间折算秒）", async () => {
	const { req, sandbox } = loadMock({ graphs: true });
	const G = sandbox.AnotifyGraphs;
	const trace = await req("/v1/namespaces/default/traces/trace_mock_t1");

	const flat = G.taskOf(trace.body.tasks.find((t) => t.metadata.name === "tsk_mock_4"));
	assert.equal(flat.name, "tsk_mock_4");
	assert.equal(flat.phase, "failed", "phase 必须小写");
	assert.equal(flat.attempt, 3);
	assert.equal(flat.capability.name, "run-tests");
	assert.equal(flat.capability.version, 3);
	assert.equal(typeof flat.startedSec, "number", "RFC3339 → Unix 秒（瀑布图要数字）");
	assert.equal(flat.errorReason, "max_attempts_exceeded");
	assert.equal(flat.parentTaskId, "tsk_mock_2");

	const host = sandbox.document.createElement("div");
	G.taskChain(host, { tasks: trace.body.tasks, t: stubT });
	const hasEdge = (from, to) => host._graphSpec.edges.some((e) => e.from === from && e.to === to);
	assert.ok(hasEdge("tsk_mock_1", "tsk_mock_2"), "扇出的一支：父任务 → 子任务");
	assert.ok(hasEdge("tsk_mock_1", "tsk_mock_3"), "另一支兄弟");
	assert.ok(hasEdge("tsk_mock_2", "tsk_mock_4"), "子任务挂在父任务下一层");

	// 取消态的 class 名走 ui.css 现有拼写（canceled，一个 l）
	assert.equal(sandbox.AnotifyGraphs.STATUS_CLASS.cancelled, "canceled");
	assert.equal(sandbox.AnotifyGraphs.STATUS_COLOR.failed != null, true);
});

test("graphs: capabilityFlow / taskChain 装配出 v4 spec（边无端口、任务链走 parentTaskId、空 trace 不崩）", async () => {
	const { req, sandbox } = loadMock({ graphs: true });
	const G = sandbox.AnotifyGraphs;
	const [srcRes, capRes, edgeRes, trace] = await Promise.all([
		req("/v1/namespaces/default/sources"),
		req("/v1/namespaces/default/capabilities"),
		req("/v1/namespaces/default/edges"),
		req("/v1/namespaces/default/traces/trace_mock_t1"),
	]);
	const src = srcRes.body.items.find((s) => s.metadata.name === "deploy-hook");
	const topology = G.sourceTopology({
		sources: [src],
		source: src,
		capabilities: capRes.body.items,
		edges: edgeRes.body.items,
	});

	const host = sandbox.document.createElement("div");
	const flow = G.capabilityFlow(host, {
		src: { name: "deploy-hook", kind: "webhook" },
		topology: topology,
		t: stubT,
	});
	assert.ok(flow.graph, "capabilityFlow 必须返回图实例");
	const spec = host._graphSpec;
	assert.equal(spec.nodes[0].id, "__source__", "第一个节点是源（触发器）");
	assert.ok(spec.nodes.some((n) => n.id === "fixer" && n.entry === true));
	assert.ok(spec.edges.every((e) => e.port === ""), "v4 没有端口：边一律不画出口名");
	assert.ok(spec.edges.every((e) => !("showPort" in e)));
	assert.ok(spec.edges.some((e) => e.from === "__source__" && e.to === "fixer"));
	assert.ok(spec.legend.length > 0);

	const host2 = sandbox.document.createElement("div");
	const res2 = G.taskChain(host2, {
		tasks: trace.body.tasks,
		baseGraph: topology,
		sourceLabel: "deploy-hook",
		t: stubT,
	});
	assert.ok(res2.graph);
	const spec2 = host2._graphSpec;
	assert.equal(spec2.nodes[0].id, "__trigger__");
	const node = (id) => spec2.nodes.find((n) => n.id === id);
	assert.equal(node("run-tests").kind, "failed", "failed 任务染成失败色组");
	assert.equal(node("deploy-preview").kind, "running");
	// 节拍按真实开始时间：根任务（fixer）第一
	assert.equal(spec2.beats[0].cap, "fixer");
	assert.equal(spec2.beats[0].port, "");
	// 剪枝分支（配置里有、这次没走）留在图上，不是消失。
	// 用 prod 那条 trace 验：底图里有 report.send → ghost-cap（解析不到的下游），
	// 而 ghost-cap 这次当然没执行 → 必须作为 pruned 节点留在图上、副标题说明原因。
	const [pSrc, pCap, pEdge, pTrace] = await Promise.all([
		req("/v1/namespaces/prod/sources"),
		req("/v1/namespaces/prod/capabilities"),
		req("/v1/namespaces/prod/edges"),
		req("/v1/namespaces/prod/traces/trace_mock_t2"),
	]);
	const prodSrc = pSrc.body.items.find((x) => x.metadata.name === "prod-hook");
	const prodTopo = G.sourceTopology({
		sources: [prodSrc],
		source: prodSrc,
		capabilities: pCap.body.items,
		edges: pEdge.body.items,
	});
	const host5 = sandbox.document.createElement("div");
	G.taskChain(host5, { tasks: pTrace.body.tasks, baseGraph: prodTopo, sourceLabel: "prod-hook", t: stubT });
	const ghost = host5._graphSpec.nodes.find((n) => n.id === "ghost-cap");
	assert.ok(ghost, "配置里有、这次没走的分支必须留在图上");
	assert.equal(ghost.kind, "pruned");
	assert.equal(ghost.role, "unknown");
	assert.equal(ghost.dead, true);
	assert.match(ghost.sub, /不存在/, "unknown 分支要说清是引用解析不到，不是「未执行」");

	// 没有底图时退回只画执行链（节点 id = 任务名）
	const host3 = sandbox.document.createElement("div");
	G.taskChain(host3, { tasks: trace.body.tasks, t: stubT });
	assert.deepEqual(plain(host3._graphSpec.legend), [], "没有底图时没有图例可讲（scope=none）");
	assert.equal(host3._graphSpec.nodes[0].id, "tsk_mock_1");
	assert.ok(host3._graphSpec.edges.every((e) => e.port === "" && e.times > 0));

	// 空 trace / 不认识的数据形状：不画图、不抛（页面显示空态）
	const host4 = sandbox.document.createElement("div");
	const empty = G.taskChain(host4, { tasks: [], t: stubT });
	assert.equal(empty.graph, null);
	const weird = G.taskChain(sandbox.document.createElement("div"), {
		tasks: [{ capability: "fixer", status: "succeeded" }],
		t: stubT,
	});
	assert.equal(weird.graph, null, "v3 形状的任务不得把布局拖崩");
});

test("graphs: 已软删能力仍写原名 +（已删除）（#845），行被回收后退回「能力已删除」", () => {
	const { sandbox } = loadMock({ graphs: true });
	const G = sandbox.AnotifyGraphs;
	const t = stubT;
	const src = { metadata: { name: "deploy-hook" }, spec: { targets: [{ capability: "implement" }] } };
	const topo = G.sourceTopology({ source: src, sources: [src], capabilities: [] });
	const task = {
		metadata: { name: "tsk_gone" },
		spec: { capability: { name: "implement", version: 19 } },
		status: { phase: "failed", startedAt: "2026-11-01T00:00:00Z", finishedAt: "2026-11-01T00:49:25Z" },
	};
	const host = sandbox.document.createElement("div");
	G.taskChain(host, {
		tasks: [task],
		baseGraph: topo,
		sourceLabel: "deploy-hook",
		deletedCapabilities: [{ name: "implement", version: 19, displayName: "anotify 修复并提 PR" }],
		t,
	});
	const node = host._graphSpec.nodes.find((n) => n.id === "implement");
	assert.ok(node, "已软删的那一跳必须还在图上");
	assert.equal(node.role, "unknown", "能力表里没有它 → 结构身份仍是 unknown");
	assert.equal(node.label, "anotify 修复并提 PR（已删除）");
	assert.match(node.sub, /failed/, "执行状态照旧");
	assert.ok(!/不存在|已删除/.test(node.sub), "标题已经标了「已删除」，副标题不再重复一遍");

	const host2 = sandbox.document.createElement("div");
	G.taskChain(host2, { tasks: [task], baseGraph: topo, sourceLabel: "deploy-hook", t });
	const fallback = host2._graphSpec.nodes.find((n) => n.id === "implement");
	assert.equal(fallback.label, "implement");
	assert.match(fallback.sub, /不存在/);

	const host3 = sandbox.document.createElement("div");
	G.taskChain(host3, {
		tasks: [task],
		deletedCapabilities: [{ name: "implement", version: 19 }],
		t,
	});
	const bare = host3._graphSpec.nodes.find((n) => n.id === "tsk_gone");
	assert.equal(bare.label, "implement@19（已删除）");
});

test("graphs: 没有底图时重跑链也要画边和「第 N 次尝试」；有底图时入口标记留在链的第一轮（#880）", async () => {
	const { sandbox } = loadMock({ graphs: true });
	const G = sandbox.AnotifyGraphs;
	const t = stubT;
	const attemptWord = (n) => t("trace.attempt_n", "第 {n} 次尝试").replace("{n}", String(n));
	const flat = (name, extra) =>
		Object.assign(
			{
				name,
				phase: "failed",
				attempt: 1,
				capability: { name: "run-tests", version: 3 },
				rerunOf: null,
				parentTaskId: null,
			},
			extra,
			{
				startedSec: extra.at,
				finishedSec: extra.at + 10,
				createdSec: extra.at,
				sortAt: extra.at,
			},
		);
	const tasks = [
		flat("tsk_a", { attemptIndex: 1, at: 100 }),
		flat("tsk_b", { attemptIndex: 2, rerunOf: "tsk_a", at: 200 }),
		flat("tsk_c", { attemptIndex: 3, rerunOf: "tsk_b", at: 300, phase: "succeeded" }),
	];

	const host = sandbox.document.createElement("div");
	G.taskChain(host, { tasks, t });
	const spec = host._graphSpec;
	assert.deepEqual(plain(spec.nodes.map((n) => n.id)), ["run-tests"]);
	const folded = spec.nodes[0];
	assert.equal(folded.attempts, 3, "折叠节点要记下总尝试次数");
	assert.deepEqual(plain(folded.attemptRows.map((r) => r.taskId)), ["tsk_a", "tsk_b", "tsk_c"]);
	assert.deepEqual(plain(folded.attemptRows.map((r) => r.phase)), ["failed", "failed", "succeeded"]);
	assert.equal(folded.attemptRows[1].rerunOf, "tsk_a", "重跑来源要带上");
	assert.ok(folded.sub.includes("2"), "折叠节点副标题要写明重试了几次：" + folded.sub);

	const hostX = sandbox.document.createElement("div");
	G.taskChain(hostX, { tasks, t, expandedCaps: ["run-tests"] });
	const specX = hostX._graphSpec;
	assert.deepEqual(plain(specX.nodes.map((n) => n.id)), ["tsk_a", "tsk_b", "tsk_c"]);
	assert.deepEqual(
		plain(specX.edges.map((e) => e.from + ">" + e.to)).sort(),
		["tsk_a>tsk_b", "tsk_b>tsk_c"],
		"没有底图也要画重跑边",
	);
	for (const [id, n] of [
		["tsk_a", 1],
		["tsk_b", 2],
		["tsk_c", 3],
	]) {
		const node = specX.nodes.find((x) => x.id === id);
		assert.ok(node.sub.includes(attemptWord(n)), id + " 的副标题要标出第几次尝试：" + node.sub);
	}

	const base = {
		nodes: [{ id: "run-tests", kind: "end", entry: true, label: "run-tests" }],
		edges: [],
	};
	const host2 = sandbox.document.createElement("div");
	G.taskChain(host2, { tasks, baseGraph: base, t, expandedCaps: ["run-tests"] });
	const spec2 = host2._graphSpec;
	assert.deepEqual(plain(spec2.nodes.map((n) => n.id)), ["tsk_a", "tsk_b", "tsk_c"]);
	assert.equal(spec2.nodes[0].entry, true, "展开后入口标记留在链的第一轮");
	assert.equal(spec2.nodes[1].entry, false);
	assert.equal(spec2.nodes[2].entry, false);
});

/* ================================================================== *
 * F2a · capabilities 页面（v4 能力模型 + 人工部署 + 静态去旧守卫）
 * ================================================================== */

test("mock: 单建能力严格校验（entrypoint ∈ files / unknown_target / undeclared_need）", async () => {
	const { req } = loadMock();
	const post = (spec) =>
		req(CAP_LIST, jsonInit("POST", {
			apiVersion: "anotify/v1",
			kind: "Capability",
			metadata: { name: "brand-new" },
			spec,
		}));

	const noImpl = await post({});
	assert.equal(noImpl.status, 400);
	assert.equal(noImpl.body.reason, "impl_missing");

	const noEntry = await post({
		run: { entrypoint: "run.sh", files: { "other.sh": "#!/bin/sh\n" } },
	});
	assert.equal(noEntry.status, 400);
	assert.equal(noEntry.body.reason, "entrypoint_no_shebang");

	const badTarget = await post({
		next: ["ghost-cap"],
		run: { entrypoint: "run.sh", files: { "run.sh": "#!/bin/sh\necho hi\n" } },
	});
	assert.equal(badTarget.status, 400);
	assert.equal(badTarget.body.reason, "unknown_target");
	assert.match(badTarget.body.message, /ghost-cap/);

	const undeclared = await post({
		next: ["notify"],
		run: {
			entrypoint: "run.sh",
			files: { "run.sh": "#!/bin/sh\necho hi\n" },
			env: { ROOT: { valueFrom: { fieldRef: { fieldPath: "vars.SOURCE_ROOT" } } } },
		},
		requires: { values: [] },
	});
	assert.equal(undeclared.status, 400);
	assert.equal(undeclared.body.reason, "undeclared_need");

	const ok = await post({
		next: ["notify"],
		run: {
			entrypoint: "run.sh",
			files: { "run.sh": "#!/bin/sh\necho hi\n" },
			env: { ROOT: { valueFrom: { fieldRef: { fieldPath: "vars.SOURCE_ROOT" } } } },
			workDir: "$(vars.ROOT)", // 名字不是 env 键 → 页面/后端另行校验，这里只要 201
		},
		requires: { values: ["vars.SOURCE_ROOT"] },
		lifecycle: { idempotent: true, maxAttempts: 2 },
		concurrency: { maxPerNode: 1 },
	});
	assert.equal(ok.status, 201, "满足约束的单建必须成功： " + JSON.stringify(ok.body));
	assert.equal(ok.body.kind, "Capability");
	assert.equal(ok.body.spec.next[0], "notify");
	assert.equal(ok.body.status.conditions.length, 4, "status 仍是读时派生");
});

test("mock: 能力版本规则（只改 next 不换版本/digest；改 run 只能 POST 出新版本；显式同版本正文改动 400）", async () => {
	const { req } = loadMock();
	const list = await req(CAP_LIST);
	const cap = byNameOrFail(list.body.items, "analyze-pr");
	const rv = cap.metadata.resourceVersion;
	const one = CAP_LIST + "/analyze-pr";

	// ① 只改 next：版本与 digest 都不变（路由属于图，不属于内容）。
	// PATCH 的合法面只有 next：把整份 spec 塞进去会被 400 immutable_field 拒掉。
	const nextOnly = await req(one, jsonInit("PATCH", {
		apiVersion: "anotify/v1",
		kind: "Capability",
		metadata: { name: "analyze-pr", resourceVersion: rv },
		spec: { next: ["lint-fix"] },
	}));
	assert.equal(nextOnly.status, 200);
	assert.equal(nextOnly.body.metadata.version, cap.metadata.version);
	assert.equal(nextOnly.body.status.digest, cap.status.digest, "digest 不含 next");
	assert.deepEqual(nextOnly.body.spec.next, ["lint-fix"]);

	// 2 改内容：PATCH 不接（immutable_field），**POST 省略 version** = 内容寻址
	// 自动分配 max+1，旧版进历史。
	const runBody = Object.assign(plain(nextOnly.body.spec), {
		run: { entrypoint: "main.sh", files: { "main.sh": "#!/bin/sh\necho v3\n" } },
	});
	const patchedRun = await req(one, jsonInit("PATCH", {
		apiVersion: "anotify/v1",
		kind: "Capability",
		metadata: { name: "analyze-pr", resourceVersion: nextOnly.body.metadata.resourceVersion },
		spec: runBody,
	}));
	assert.equal(patchedRun.status, 400);
	assert.equal(patchedRun.body.reason, "immutable_field");
	// 读正文（spec.run.files）必须走 `?includeBody=true`：列表/详情默认是摘要，
	// 拿摘要去 POST 会被当成「同版本不同内容」（400 version_content_immutable）。
	const runChange = await req(CAP_LIST + "?includeBody=true", jsonInit("POST", {
		apiVersion: "anotify/v1",
		kind: "Capability",
		metadata: { name: "analyze-pr" },
		spec: runBody,
	}));
	assert.equal(runChange.status, 201, JSON.stringify(runChange.body));
	assert.equal(runChange.body.metadata.version, cap.metadata.version + 1, "改正文必须出新版本");
	assert.notEqual(runChange.body.status.digest, cap.status.digest);
	const versions = await req(one + "/versions");
	assert.equal(versions.body.kind, "CapabilityList", "versions 不是独立 kind：列表仍是 CapabilityList");
	assert.deepEqual(
		versions.body.items.map((v) => v.metadata.version),
		[3, 2, 1],
		"新→旧，旧版留历史（metadata.version）",
	);
	assert.ok(
		versions.body.items.every((v) => v.kind === "Capability"),
		"每个版本项都是同一个 Capability 信封",
	);
	assert.ok(
		versions.body.items.every((v) => !("current" in v)),
		"wire 不得自造 item.current；“当前版本”由 max(metadata.version) 判定",
	);
	const maxVersion = Math.max(...versions.body.items.map((v) => v.metadata.version));
	assert.equal(maxVersion, runChange.body.metadata.version, "当前版本 = max(metadata.version)");

	// 单版本 GET 也是同一个 Capability 信封；includeBody=true 带正文。
	const v2 = await req(one + "/versions/2");
	assert.equal(v2.body.kind, "Capability");
	assert.equal(v2.body.metadata.version, 2);
	assert.ok(v2.body.status.digest, "单版本必须带 status.digest");
	const v2body = await req(one + "/versions/2?includeBody=true");
	assert.ok(v2body.body.spec && v2body.body.spec.run, "includeBody=true 必须带正文（spec.run）");

	// ③ 显式写“已存在的那个版本号”+ 正文不同 → POST 400 version_content_immutable
	// （content-addressed 单建的拒绝面；PATCH 干脆不接内容，回 immutable_field）
	const otherBody = (version) => ({
		apiVersion: "anotify/v1",
		kind: "Capability",
		metadata: Object.assign({ name: "analyze-pr" }, version == null ? {} : { version }),
		spec: Object.assign({}, plain(runChange.body.spec), {
			run: { entrypoint: "main.sh", files: { "main.sh": "#!/bin/sh\necho other\n" } },
		}),
	});
	const immutable = await req(CAP_LIST, jsonInit("POST", otherBody(3)));
	assert.equal(immutable.status, 400);
	assert.equal(immutable.body.reason, "version_content_immutable");
	assert.equal(immutable.body.kind, "Status");
	// 同版本号同内容 → 内容寻址复用，不报错也不新开版本
	const sameContent = await req(CAP_LIST, jsonInit("POST", { ...otherBody(3), spec: plain(runChange.body.spec) }));
	assert.equal(sameContent.status, 201);
	assert.equal(sameContent.body.metadata.version, 3, "同版本同内容复用那一行");

	// ④ name@旧版本 仍然解析得到（钉死版本不回退成“缺失”）
	const pinned = await req(CAP_LIST);
	const fixer = byNameOrFail(pinned.body.items, "fixer");
	assert.ok(
		fixer.spec.next.indexOf("lint-fix@1") >= 0,
		"种子保持 name@version 写法，页面要展示钉死版本",
	);
});

test("mock: 人工 deploy 可指定历史版本（写该版本的 digest 事实，不自动部署）", async () => {
	const { req } = loadMock();
	const versions = await req(CAP_LIST + "/analyze-pr/versions");
	const v1 = versions.body.items.find((v) => v.metadata.version === 1);
	assert.ok(v1 && v1.status.digest, "历史版本带 status.digest");

	const deployed = await req(
		CAP_LIST + "/analyze-pr/deploy",
		jsonInit("POST", { version: 1, nodes: ["anode-1"] }),
	);
	assert.equal(deployed.status, 200);
	assert.deepEqual(Object.keys(deployed.body), ["deployed", "version"]);
	assert.equal(deployed.body.version, 1, "回执的 version 就是这次部署的版本");
	const hit = deployed.body.deployed.find((o) => o.node === "node_mock_anode-1");
	assert.ok(hit);
	// 回执是逐节点结论（CapabilityDeployOutcome），不是 Deployment 行：
	// “部署了哪个 version/digest”由后面的读模型验证，不从回执上臆测额外的行字段。
	assert.equal(hit.state, "pending");

	// 历史版本的 digest 真的落了库（读模型里那一行的 digest 就是 v1 的）
	const rows = await req("/v1/namespaces/default/deployments?nodeId=node_mock_anode-1&capabilityId=" + encodeURIComponent("cap_mock_default_analyze-pr"));
	const row = rows.body.deployments.find((d) => d.capability === "analyze-pr" && d.version === 1);
	assert.ok(row, "部署事实必须记那个版本的一行：" + JSON.stringify(rows.body.deployments));
	assert.equal(row.digest, v1.status.digest, "部署的是那个版本的 digest，不是当前版本");

	// 当前版本没变：能力详情仍然报 v2，节点上拿着旧 digest → Deployed=Stale
	const detail = await req(CAP_LIST + "/analyze-pr");
	assert.equal(detail.body.metadata.version, 2);
	const node = detail.body.status.nodes.find((n) => n.name === "anode-1");
	assert.equal(node.state, "stale");
});

test("F2a 静态守卫：能力两页（列表 + 详情）只用 v4 字段/路径，人工部署走能力子资源", () => {
	/* 能力域现在是**两页**：列表（capabilities.html：搜索/筛选/新建向导）与详情
	 * （capability.html：身份/健康/定义/脚本/YAML/版本 + 编辑/部署/删除）。同一套 v4
	 * 红线要用在两页上，所以这里两页一起读：
	 *   · 禁用字段/路径 —— **逐页**都要干净（任一张页命中就红，比原先只看一张更强）；
	 *   · canonical 层 token —— 两页合起来必须全部落地（写动作搬到详情页、nsList 之类的
	 *     列表读面留在列表页，所以 token 集合是两页的并集而不是单页全集）。 */
	const pages = {
		list: readFileSync(path.join(ROOT, "web-src/pages/capabilities.html"), "utf8"),
		detail: readFileSync(path.join(ROOT, "web-src/pages/capability.html"), "utf8"),
	};
	const pair = pages.list + "\n" + pages.detail;

	const banned = [
		{ re: /namespaceId/, why: "v4 用 scope + 显式 ns 路径，不再有 namespaceId query" },
		{ re: /spec\.outputs/, why: "spec.outputs 在 v4 已删除（能力只有一个结果）" },
		{ re: /\.outputs\b/, why: "页面不得读旧出口字段" },
		{ re: /\bpriority\b/, why: "候选排序/priority 在 v4 已删除（一个下游只有一条路）" },
		{ re: /downstreams/, why: "PUT downstreams 已删除；边是 spec.next 的投影" },
		{ re: /ifRevision/, why: "v4 用 metadata.resourceVersion 做 CAS，没有 ifRevision" },
		{ re: /resolvedEnv/, why: "v4 用 run.env/requires.values + envDiagnostics，不展示 resolvedEnv" },
		{ re: /\/v1\/capabilities(?![a-z0-9-])/, why: "扁平资源路径已删除：必须走 /v1/namespaces/{ns}/capabilities" },
		{ re: /\/deployments/, why: "Deployment 写端点已删除：人工部署只走 POST .../capabilities/{name}/deploy" },
		{ re: /\/v1\/edges/, why: "Edge 写端点已删除：边由 spec.next / targets 派生" },
		{ re: /\.artifact\b|\/artifact/, why: "v4 没有 artifact 概念：脚本全文在 versions?includeBody=true" },
	];
	for (const [name, page] of Object.entries(pages)) {
		for (const { re, why } of banned) {
			const m = page.match(re);
			assert.equal(m, null, "能力 " + name + " 页：" + why + "（命中 " + (m && m[0]) + "）");
		}
	}

	const required = [
		"nsApi",
		"nsList",
		"model.capability",
		"conditions",
		"resolved",
		"observed",
		"deploy",
		"resourceVersion",
		"withResourceVersion",
		"writable",
		"deletePath",
		"isConflict",
	];
	for (const token of required) {
		assert.ok(pair.includes(token), "能力两页必须落地 v4 canonical 层：缺 " + token);
	}

	// 编辑/创建都必须经过 writable()，提交不得把 status 带回去（两页各有一条写路径）
	assert.match(pages.list, /writable\([^)]*create/, "列表页创建必须 writable(..., {create:true})");
	assert.match(pages.detail, /writable\([^)]*create/, "详情页改内容必须 writable(..., {create:true})");
	assert.match(pages.detail, /withResourceVersion\(/, "PATCH 必须注入 resourceVersion");
	assert.match(pages.detail, /deletePath\(/, "DELETE 必须带 ?resourceVersion=");
});

/* ------------------------------------------------------------------ *
 * F2a · capabilities 页的字段覆盖 / 版本与 CAS 指引 / 四语言 key
 * ------------------------------------------------------------------ */

// 读 locale 的 caps 段并拍平成 `caps.x.y` → 值（值只用来判空）。
// 只解析 caps 这一层缩进（页面/测试不需要通用 YAML 解析器）。
function readCapsLocale(lang) {
	const src = readFileSync(path.join(ROOT, "web-src/locales", lang + ".yaml"), "utf8");
	const out = new Map();
	const stack = [];
	let inside = false;
	for (const line of src.split("\n")) {
		if (/^caps:\s*$/.test(line)) {
			inside = true;
			continue;
		}
		if (!inside) continue;
		if (/^[A-Za-z0-9_-]+:/.test(line)) break;
		const m = line.match(/^(\s*)([A-Za-z0-9_.-]+):\s*(.*)$/);
		if (!m) continue;
		const ind = m[1].length;
		while (stack.length && stack[stack.length - 1].ind >= ind) stack.pop();
		const key = "caps." + stack.map((x) => x.k).concat(m[2]).join(".");
		out.set(key, m[3].trim().replace(/^['"]|['"]$/g, ""));
		stack.push({ ind, k: m[2] });
	}
	return out;
}

test("F2a i18n：能力两页（列表 + 详情）使用的 caps.* key 在四语言都存在（含动态 cond/nodes、无空值）", () => {
	const langs = ["zh-CN", "en", "ja", "es"];
	const dict = new Map(langs.map((l) => [l, readCapsLocale(l)]));
	/* 能力域拆成两页（capabilities.html 列表 + capability.html 详情）后，caps.* 的
	 * 使用面也是两页的**并集**：只扫一页会让另一页的裸 key 漏网。两页原文拼在一起，
	 * 下面的扫描逻辑（全局 matchAll）一字不改地继续工作。 */
	const page = [
		readFileSync(path.join(ROOT, "web-src/pages/capabilities.html"), "utf8"),
		readFileSync(path.join(ROOT, "web-src/pages/capability.html"), "utf8"),
	].join("\n");

	// 页面里三种来源：JS 的 t("caps.…")、模板的 {{t "caps.…"}}、以及动态拼的
	// cond.<type> / nodes.<state>（key 的**完整集合**是冻结词表，不是字面前缀）。
	const used = new Set();
	for (const m of page.matchAll(/t\(\s*"(caps\.[A-Za-z0-9_.]+)"/g)) used.add(m[1]);
	for (const m of page.matchAll(/\{\{t\s+"(caps\.[A-Za-z0-9_.]+)"/g)) used.add(m[1]);
	for (const type of ["Implemented", "NodesAvailable", "DownstreamResolved", "Deployed"]) {
		used.add("caps.cond." + type);
	}
	for (const state of ["deployed", "stale", "missing"]) used.add("caps.nodes." + state);

	const missing = [];
	const empty = [];
	for (const key of [...used].sort()) {
		if (key.endsWith(".")) continue; // 动态前缀本身不是 key
		for (const lang of langs) {
			if (!dict.get(lang).has(key)) missing.push(key + "@" + lang);
			else if (!dict.get(lang).get(key)) empty.push(key + "@" + lang);
		}
	}
	assert.deepEqual(missing, [], "四语言缺 key（页面会显示裸 key）");
	assert.deepEqual(empty, [], "四语言存在空值 key");

	// 四语的 caps 段 key 集合必须一致：新增/删除只改一种语言会被这里拦住。
	const sets = langs.map((l) => [...dict.get(l).keys()].sort().join("\n"));
	assert.equal(new Set(sets).size, 1, "四语言 caps key 集合不一致");
});

test("F2a 静态守卫：能力两页的编辑器都覆盖 params/files/env/workDir/next/requires/lifecycle/concurrency", () => {
	/* 新建向导在列表页（capabilities.html）、编辑在详情页（capability.html），两个
	 * readForm 必须覆盖**同一套** v4 spec 段。所以两页逐页断言：只查一页会让另一页
	 * 的表单缺口漏网（这是把原来「只读列表页」扩成「两页都要」）。 */
	const pages = ["capabilities", "capability"].map((name) => ({
		name,
		text: readFileSync(path.join(ROOT, "web-src/pages", name + ".html"), "utf8"),
	}));

	// 表单控件：每个 v4 spec 段都要有可输入/可选择的落点（不能只读展示）。
	const controls = [
		"cap-name",
		"cap-display-name",
		"cap-version",
		"cap-params",
		"cap-next",
		"cap-entrypoint",
		"cap-files",
		"cap-env",
		"cap-workdir",
		"cap-requires-commands",
		"cap-requires-values",
		"cap-idempotent",
		"cap-max-attempts",
		"cap-result-ttl",
		"cap-timeout",
		"cap-concurrency",
	];
	for (const { name, text } of pages) {
		for (const id of controls) {
			assert.ok(text.includes('id="' + id + '"'), name + " 页能力编辑器缺少控件：" + id);
		}

		// 读表单必须真的组装 v4 spec（不是拼旧字段）。
		assert.match(text, /run:\s*\{\s*entrypoint:\s*entrypoint,\s*files:\s*files\s*\}/, name + " readForm 必须组装 spec.run.files/entrypoint");
		assert.match(text, /requires:\s*\{\s*commands:\s*commands,\s*values:\s*values\s*\}/, name + " readForm 必须组装 spec.requires");
		assert.match(text, /lifecycle:\s*\{[\s\S]*?idempotent:[\s\S]*?maxAttempts:[\s\S]*?resultTtlSec:[\s\S]*?timeoutSec:/, name + " readForm 必须组装 spec.lifecycle");
		if (name === "capability") {
			assert.match(text, /concurrency:\s*\{\s*\.\.\.conc,\s*maxPerNode:\s*concurrency\s*\}/, name + " readForm 必须带走被编辑版本的 concurrency 子键（locks）");
			assert.match(text, /const conc = isObj\(editedSpec\.concurrency\)/, name + " readForm 的 conc 必须来自被编辑版本");
		} else {
			assert.match(text, /concurrency:\s*\{\s*maxPerNode:\s*concurrency\s*\}/, name + " 新建向导 readForm 必须组装 spec.concurrency");
		}
		assert.match(text, /if \(workDir\) spec\.run\.workDir = workDir/, name + " readForm 必须写 spec.run.workDir（空 = 独立目录）");
		assert.match(text, /spec\.run\.env = env/, name + " readForm 必须写 spec.run.env");
	}
});

test("F2a 静态守卫：版本不可变/409 保留输入/人工部署/删除二次确认的指引都在详情页里", () => {
	/* 这三个写动作（编辑/人工部署/删除）随详情一起从列表页搬到了 capability.html：
	 * 所以这条校验读**详情页**原文（断言逐条保留，没有放宽）。列表页对应的能力业已
	 * 删掉，行内只剩一个「详情」链接 —— 那部分由上面的两页红线断言覆盖。 */
	const page = readFileSync(path.join(ROOT, "web-src/pages/capability.html"), "utf8");

	// 版本：显式版本内容不可变的用户指引 + 服务端 400 的个人化显示。
	assert.ok(page.includes("version_content_immutable"), "必须识别 400 version_content_immutable");
	assert.ok(page.includes("caps.error.immutable"), "400 必须显示不可变指引（换版本）");
	assert.ok(page.includes("caps.form.version_hint") || page.includes("caps.form.version_edit_hint"), "版本输入必须有内容寻址/不可变提示");
	assert.ok(page.includes("caps.form.current_version"), "编辑时必须显示当前版本");

	// CAS：409 横幅说明当前 rv + 「输入都还在」+ 只有显式点重新载入才丢弃。
	assert.ok(page.includes("caps.conflict.body"), "409 必须解释当前 resourceVersion 且输入保留");
	assert.ok(page.includes("caps.conflict.reload"), "409 必须提供「重新载入最新」显式动作");
	assert.match(page, /reloadAfterConflict/, "409 重载必须走独立函数（用户显式触发）");
	assert.ok(page.includes("isConflict(e)"), "必须用统一 isConflict 判 409");

	// 人工部署：部署只由 submitDeploy 的 POST 子资源发起。
	// 审计 A-5② 删掉了「部署只在这个按钮里发生」那句提示（用户原话：这是实现自述）；
	// 「不自动部署」由这里的调用点数量与 e2e 的真实操作覆盖，不再要求文案里出现某个 key。
	const deployPosts = page.match(/"\/deploy"/g) || [];
	assert.equal(deployPosts.length, 1, "页面只允许一个人工部署调用点（POST …/deploy）");

	// 删除：CAS 冲突后重新载入最新 rv，并要求二次确认（不自动重试）。
	assert.ok(page.includes("caps.delete.conflict"), "删除 409 必须提示已重载并需再次确认");
	assert.match(page, /deletePath\(/, "DELETE 必须走 deletePath（带 CAS）");

	// 版本“当前”判定：wire 是 CapabilityList.items（每项 Capability 信封），
	// 没有 item.current；页面必须自己按 max(metadata.version) 算。
	assert.ok(!/\bv\.current\b/.test(page) && !/\bitem\.current\b/.test(page), "版本“当前”禁止读自造的 item.current");
	assert.match(page, /currentVersionOf\(/, "页面必须用 currentVersionOf（max metadata.version）判定当前版本");
	assert.match(page, /versionIndexOf\(/, "版本项必须从 Capability 信封投影 version/digest/creationTimestamp");
});

/* F2b1 · Source closure only: transport, projections and side-effect boundaries. */
const SRC_LIST = "/v1/namespaces/default/sources";
const sourceDoc = (name, kind="manual", config={}, targets=[]) => ({
 apiVersion:"anotify/v1", kind:"Source", metadata:{name,namespace:"default"},
 spec:{kind,enabled:true,config,targets},
});

test("Source CAS CRUD: missing400/stale409, immutable identity, atomic target edges and namespace isolation",async()=>{
 const {req}=loadMock();
 const targets=[{capability:"notify",params:{message:"constant",extra:{ok:true}}},{capability:"fixer@1",params:{repo:"$(payload.repo)"}}];
 const created=await req(SRC_LIST,jsonInit("POST",sourceDoc("source-cas","manual",{payload:{repo:"a/b"}},targets)));
 assert.equal(created.status,201);assert.deepEqual(created.body.spec.targets,targets);
 const path=SRC_LIST+"/source-cas";const rv=created.body.metadata.resourceVersion;
 const patch=sourceDoc("source-cas","manual",{payload:{repo:"c/d"}},[{capability:"notify",params:{message:"new"}}]);
 assert.equal((await req(path,jsonInit("PATCH",patch))).body.reason,"resource_version_required");
 assert.equal((await req(path,{method:"DELETE"})).status,400);
 assert.equal((await req(path+"?resourceVersion=old",{method:"DELETE"})).status,409);
 assert.deepEqual((await req(path)).body.spec.targets,targets,"failed CAS has no writes");
 patch.metadata.resourceVersion=rv;
 const renamed=plain(patch);renamed.metadata.name="renamed";
 assert.equal((await req(path,jsonInit("PATCH",renamed))).body.reason,"name_immutable");
 const changedKind=plain(patch);changedKind.spec.kind="webhook";
 assert.equal((await req(path,jsonInit("PATCH",changedKind))).body.reason,"source_kind_immutable");
 const saved=await req(path,jsonInit("PATCH",patch));assert.equal(saved.status,200);
 assert.notEqual(saved.body.metadata.resourceVersion,rv);
 assert.deepEqual(saved.body.spec.targets,patch.spec.targets);
 const stale=await req(path,jsonInit("PATCH",patch));assert.equal(stale.status,409);
 assert.equal(stale.body.details.current.resourceVersion,saved.body.metadata.resourceVersion);
 const edges=(await req("/v1/namespaces/default/edges")).body.items.filter(e=>e.kind==="source" && e.from==="source-cas");
 assert.deepEqual(edges,[{from:"source-cas",to:"notify",kind:"source"}]);
 assert.equal((await req("/v1/namespaces/prod/sources/source-cas")).status,404);
 const prod=sourceDoc("source-cas");prod.metadata.namespace="prod";
 assert.equal((await req("/v1/namespaces/prod/sources",jsonInit("POST",prod))).status,201);
 assert.equal((await req(path+"?resourceVersion="+rv,{method:"DELETE"})).status,409);
 assert.equal((await req(path+"?resourceVersion="+saved.body.metadata.resourceVersion,{method:"DELETE"})).status,204,'v4 的 DELETE 成功是 204 无体');
 assert.equal((await req(path)).status,404);
 assert.equal((await req("/v1/namespaces/prod/sources/source-cas")).status,200);
});

test("Source diagnostics: cron range/tz, every-kind payloadSchema, template syntax/nested numeric paths and literal other roots",async()=>{
 const {req,Mock}=loadMock();
 for(const [kind,config] of [["cron",{expr:"61 * * * *"}],["cron",{expr:"0 3 * * *",tz:"Moon/Base"}],["manual",{payloadSchema:[]}],["webhook",{sample:[]}]] ){
  const result=await req(SRC_LIST,jsonInit("POST",sourceDoc("invalid-source",kind,config)));
  assert.equal(result.status,400);assert.equal(result.body.reason,"invalid_source_config");
 }
 for(const tmpl of ["$(payload.a-b)","$(payload..x)","$(payload.","$(vars.x)","$(params.x)"]){
  const result=await req(SRC_LIST,jsonInit("POST",sourceDoc("bad-template","manual",{},[{capability:"notify",params:{nested:{value:tmpl}}}])));
  assert.equal(result.status,400,tmpl);assert.equal(result.body.reason,"invalid_source_config");
 }
 const source=sourceDoc("templates","manual",{payload:{items:[{name:"one"}],flag:true}},[{capability:"notify",params:{text:"required text",message:"hello $(payload.items.0.name)",nested:{bool:"$(payload.flag)"},literal:"$(secret.x)",whole:"$(payload)"}}]);
 const before=JSON.stringify(Mock.state);
 const preview=await req(SRC_LIST+"/dry-run",jsonInit("POST",{source}));
 assert.equal(preview.status,200);
 assert.equal(preview.body.targets[0].state,"ready");
 assert.equal(preview.body.targets[0].params.message,"hello one");
 assert.equal(preview.body.targets[0].params.nested.bool,true);
 assert.equal(preview.body.targets[0].params.literal,"$(secret.x)");
 assert.deepEqual(preview.body.targets[0].params.whole,source.spec.config.payload);
 assert.equal(JSON.stringify(Mock.state),before);
 const bare=await req(SRC_LIST+"/dry-run",jsonInit("POST",{source:source.spec}));
 assert.equal(bare.status,400,"unsaved preview requires a write Source envelope");
});

test("Source hooks: HMAC raw bytes gate401, GET masks, credential rotation, enabled404, source scoped 30day dedup",async()=>{
 const {createHmac,webcrypto}=await import("node:crypto");
 const {req,Mock,sandbox}=loadMock();sandbox.crypto=webcrypto;sandbox.TextEncoder=TextEncoder;
 const secret="source-test-hidden-secret";
 const src=sourceDoc("signed-hook","webhook",{token:"signed-test-token",secret,sample:{message:"hint"},payload:{message:"ignored"}},[{capability:"notify",params:{text:"$(payload.message)",message:"$(payload.message)"}}]);
 const saved=await req(SRC_LIST,jsonInit("POST",src));assert.equal(saved.status,201);
 assert.deepEqual(Object.keys(saved.body.spec.config).sort(),["hookUrl","sample","secretSet"]);
 assert.equal(saved.body.spec.config.secretSet,true);
 assert.equal(JSON.stringify(saved.body).includes(secret),false);
 const hook="/v1/hooks/signed-test-token";const body=' {"id":"delivery-one", "payload":{"message":"real"}} ';
 const snapshot=JSON.stringify(Mock.state);
 for(const headers of [{},{"X-Anotify-Signature":"sha256="+"0".repeat(64)}])assert.equal((await req(hook,{method:"POST",body,headers})).status,401);
 assert.equal(JSON.stringify(Mock.state),snapshot,"invalid HMAC never produces event/task/dedup");
 const send=async(raw)=>req(hook,{method:"POST",body:raw,headers:{"X-Anotify-Signature":"sha256="+createHmac("sha256",secret).update(raw).digest("hex")}});
 const accepted=await send(body);assert.equal(accepted.status,200);assert.equal(accepted.body.tasks.length,1);
 const task=(await req("/v1/namespaces/default/tasks/"+accepted.body.tasks[0].taskId)).body;
 assert.equal(task.spec.params.message,"real","sample/default webhook payload never dispatched");
 const ingested=(await req("/v1/namespaces/default/events")).body.items.find(e=>e.metadata.name===accepted.body.eventId);
 assert.equal(ingested.spec.deliveryId,"delivery-one");
 assert.equal(ingested.spec.reason,"Ingested");
 const count=Mock.state.tasks.length;
 const duplicate=await send(body.replace('real','changed'));
 assert.equal(duplicate.body.duplicate,true);assert.equal(duplicate.body.eventId,accepted.body.eventId);
 assert.equal(duplicate.body.traceId,accepted.body.traceId);assert.equal(Mock.state.tasks.length,count);
 const event=Mock.state.events.find(e=>e.name===accepted.body.eventId);event.createdAt=new Date(Date.now()-31*86400000).toISOString();
 const expired=await send(body);assert.equal(expired.body.duplicate,false);assert.notEqual(expired.body.eventId,accepted.body.eventId);
 const other=await req(SRC_LIST,jsonInit("POST",sourceDoc("another-hook","webhook",{},[])));
 const otherReceipt=await req(SRC_LIST.replace('/sources','/events'),jsonInit("POST",{source:"another-hook",id:"delivery-one",payload:{}}));
 assert.equal(otherReceipt.body.duplicate,false,"same id on a different source is independent");
 const path=SRC_LIST+"/signed-hook";
 const rotated=await req(path,jsonInit("PATCH",{apiVersion:"anotify/v1",kind:"Source",metadata:{resourceVersion:saved.body.metadata.resourceVersion},spec:{config:{token:"rotated-token"}}}));
 assert.equal(rotated.status,200);assert.equal(rotated.body.spec.config.secretSet,true);
 assert.equal((await send(body)).status,404,"old URL invalid immediately");
 assert.equal((await req("/v1/hooks/rotated-token",jsonInit("POST",{}))).status,401);
 const disabled=await req(path,jsonInit("PATCH",{kind:"Source",metadata:{resourceVersion:rotated.body.metadata.resourceVersion},spec:{enabled:false}}));
 assert.equal(disabled.status,200);
 assert.equal((await req("/v1/hooks/rotated-token",jsonInit("POST",{}))).status,404);
 assert.equal((await req("/v1/hooks/not-found",jsonInit("POST",{}))).status,404);
});

test("Source pages: frozen wire/ns/CAS/credential/read projection/static classes and four-language key parity",()=>{
 const pages=["sources"].map(name=>readFileSync(path.join(ROOT,"web-src/pages/"+name+".html"),"utf8"));
 for(const page of pages){assert.match(page,/A\.nsList/);assert.match(page,/A\.nsApi|A\.nsPath/);assert.match(page,/await A\.ready/);assert.match(page,/A\.deletePath/);assert.match(page,/A\.withResourceVersion/);assert.doesNotMatch(page,/configRaw|targetCaps|resultSchema|\?id=|fallbackMock|priority|mapping:/);}
 const sets=["zh-CN","en","ja","es"].map(lang=>{const yaml=readFileSync(path.join(ROOT,"web-src/locales/"+lang+".yaml"),"utf8");const block=yaml.split('sources:\n  v4:\n')[1].split(/\n  [^ ]/)[0];return [...block.matchAll(/^    ([a-z_]+):/gm)].map(m=>m[1]).sort();});
 assert.ok(sets[0].length>60);for(const keys of sets.slice(1))assert.deepEqual(keys,sets[0]);
});

test("#1143 source editor: 事件截断/拉取失败有自己的容器，不被字段建议的 suggest() 抹掉", () => {
  const src = readFileSync(path.join(ROOT, "web/source-editor.js"), "utf8");
  assert.match(src, /<div id="events-notice" class="field-hint" hidden><\/div>/, "截断/失败要有独立容器（#caps-notice 同一形状）");
  assert.equal((src.match(/\$\("avail-src"\)\.(append|replaceChildren)/g) || []).length, 0,
    "#avail-src 被 suggest() 的 textContent 整体重写，提示写进去就是瞬时的");
  assert.match(src, /eventsNotice\.replaceChildren\([^;]*A\.truncatedNode\(LIST_LIMIT\)/,
    "截断提示要画进 events-notice");
});

/* F2b2: canonical W6 only. These behavior assertions intentionally reject
 * the obsolete console/log/emission wrappers instead of accepting both. */
test("F2b2 W6 EventList: opaque pagination bound to namespace/source/traceId, UID refresh", async () => {
  const { req } = loadMock();
  const base = '/v1/console/events?namespace=default&limit=2';
  const first = (await req(base)).body;
  assert.equal(first.kind, 'EventList');
  assert.equal(first.apiVersion, 'anotify/v1');
  assert.equal(first.items.length, 2);
  assert.ok(first.metadata.continue);
  assert.ok(first.items.every(e => e.metadata.namespace === 'default' && e.metadata.uid));
  const second = (await req(base + '&continue=' + encodeURIComponent(first.metadata.continue))).body;
  assert.ok(second.items.length);
  assert.ok(second.items.every(e => !first.items.some(f => f.metadata.uid === e.metadata.uid)));
  for (const suffix of ['namespace=prod', 'namespace=default&source=deploy-hook', 'namespace=default&traceId=trace_mock_t1']) {
    const foreign = await req('/v1/console/events?' + suffix + '&continue=' + encodeURIComponent(first.metadata.continue));
    assert.equal(foreign.status, 400);
    // 真服务（api_cas.go·decodeCursor）的 reason 是 BadRequest，message 点名 continue token：
    // cursor 绑 ns+筛选条件，“它就是不属于这次查询”。
    assert.equal(foreign.body.reason, 'BadRequest');
    assert.match(String(foreign.body.message), /continue token/);
  }
  assert.equal((await req(base + '&continue=forged')).status, 400);
  const filtered = (await req('/v1/console/events?namespace=default&source=deploy-hook&traceId=trace_mock_t1')).body;
  assert.ok(filtered.items.length);
  assert.ok(filtered.items.every(e => e.spec.involvedObject.name === 'deploy-hook' && e.spec.traceUID === 'trace_mock_t1'));
  const refresh = (await req(base)).body;
  assert.equal(new Set([...first.items, ...second.items, ...refresh.items].map(e => e.metadata.uid)).size, first.items.length + second.items.length);
  assert.equal(first.items.some(e => 'nextCursor' in e || 'createdAt' in e), false);
});

test("F2b2 Event model: envelope identity/severity/business type; never flat fallback", () => {
  const { A } = loadAnotify();
  const m = plain(A.model.event({ metadata: { uid: 'u', name: 'e', namespace: 'default', creationTimestamp: 'now' }, spec: { reason: 'Pruned', eventType: 'build.failed', deliveryId: 'business-id' }, status: { pruned: { reason: 'param_missing', detail: 'required repo' } } }));
  assert.equal(m.uid, 'u');
  assert.equal(m.creationTimestamp, 'now');
  assert.equal(m.reason, 'Pruned');
  assert.equal(m.eventType, 'build.failed');
  assert.equal(m.deliveryId, 'business-id');
  assert.equal(A.model.event({ type: 'Normal', eventType: 'flat', deliveryId: 'old' }).deliveryId, null);
});

test("F2b2 Task logs: exact lines/current/previous/tail/since/truncated and scope", async () => {
  const { req, Mock } = loadMock();
  const url = '/v1/namespaces/default/tasks/tsk_mock_5/logs';
  const current = (await req(url)).body;
  assert.deepEqual(Object.keys(current).sort(), ['attempt', 'lines', 'taskId', 'truncated']);
  assert.equal(current.taskId, 'tsk_mock_5');
  assert.equal(current.attempt, 1, 'A1: return the actual latest archive, not pending retry number');
  const previous = (await req(url + '?previous=true')).body;
  assert.equal(previous.attempt, 1);
  assert.ok(previous.lines.length);
  assert.deepEqual(Object.keys(previous.lines[0]).sort(), ['at', 'sequence', 'stream', 'text']);
  assert.equal(previous.truncated, true);
  const tail = (await req(url + '?previous=true&tailLines=1')).body;
  assert.equal(tail.lines.length, 1);
  assert.deepEqual(tail.lines[0], previous.lines.at(-1));
  Mock.state.taskLogs.find(l => l.task === 'tsk_mock_5' && l.attempt === 1).lines[0].at = '2000-01-01T00:00:00Z';
  const recent = (await req(url + '?previous=true&sinceSeconds=3600')).body;
  assert.equal(recent.lines.length, previous.lines.length - 1);
  const explicit = (await req(url + '?attempt=1')).body;
  assert.equal(explicit.attempt, 1);
  const second = (await req('/v1/namespaces/default/tasks/tsk_mock_4/logs?attempt=2')).body;
  assert.equal(second.attempt, 2);
  assert.match(second.lines[0].text, /attempt 2/);
  assert.equal((await req('/v1/namespaces/default/tasks/tsk_mock_4/logs?attempt=1')).status, 410);
  assert.equal((await req(url + '?attempt=1&previous=true')).status, 400);
  assert.deepEqual((await req('/v1/namespaces/default/tasks/tsk_mock_1/logs?previous=true')).body.lines, []);
  assert.equal((await req('/v1/namespaces/prod/tasks/tsk_mock_5/logs')).status, 404);
  assert.equal((await req('/v1/namespaces/prod/tasks/tsk_mock_10/logs')).status, 503);
});

test("F2b2 Task emissions: Event facts, cursor scope, eventId dedup, no ports/payload/env", async () => {
  const { req } = loadMock();
  const url = '/v1/namespaces/default/tasks/tsk_mock_2/emissions?limit=1';
  const first = (await req(url)).body;
  assert.deepEqual(Object.keys(first).sort(), ['items', 'metadata']);
  assert.equal(first.items.length, 1);
  assert.ok(first.metadata.continue);
  const second = (await req(url + '&continue=' + encodeURIComponent(first.metadata.continue))).body;
  assert.ok(second.items.length);
  assert.notEqual(first.items[0].eventId, second.items[0].eventId);
  const all = [...first.items, ...second.items];
  assert.ok(all.some(e => e.pruned && e.taskId === null));
  assert.ok(all.every(e => e.eventId && e.to && Number.isInteger(e.version)));
  for (const forbidden of ['seq', 'port', 'ports', 'fields', 'payload', 'env', 'ok']) assert.equal(keysDeep(all).has(forbidden), false);
  const wrong = await req('/v1/namespaces/default/tasks/tsk_mock_1/emissions?continue=' + encodeURIComponent(first.metadata.continue));
  assert.equal(wrong.status, 400);
});

test("F2b2 Task facts: waiting preserves attempt, dual revisions, masked env/attempts, exact wire, real actions", async () => {
  const { req, A } = loadMock();
  const url = '/v1/namespaces/default/tasks/tsk_mock_5';
  const task = (await req(url)).body;
  assert.equal(task.status.waitingReason, 'retry_backoff');
  assert.equal(task.status.attempt, 2);
  assert.ok(task.status.nextAttemptAt);
  assert.equal((await req(url)).body.status.attempt, 2);
  task.status.attempts[0].namespaceVarsRevision = '11';
  task.status.attempts[0].instanceId = 7;
  task.status.attempts[0].envDiagnostics = [{ name: 'TOKEN', source: 'passthrough', value: 'never-display-secret' }];
  assert.equal('installedFrom' in task.status, false, 'Task wire never defines provenance');
  const model = plain(A.model.task(task));
  assert.equal('installedFrom' in model, false, 'Do not invent Task provenance or a fallback lookup');
  // TaskAttempt（api/resource.yaml）不定义这两个字段：模型不许把它们凭空投影出去。
  assert.equal('namespaceVarsRevision' in model.attempts[0], false, 'Do not invent attempt.namespaceVarsRevision');
  assert.equal('instanceId' in model.attempts[0], false, 'Do not invent attempt.instanceId');
  assert.equal(JSON.stringify(model).includes('never-display-secret'), false);
  const cancel = await req(url + '/cancel', { method: 'POST', body: '{}' });
  assert.equal(cancel.body.status.phase, 'cancelled');
  assert.equal(cancel.body.status.waitingReason, null);
  assert.equal((await req(url + '/abandon', { method: 'POST', body: '{}' })).status, 409);
  const abandon = await req('/v1/namespaces/default/tasks/tsk_mock_6/abandon', { method: 'POST', body: '{}' });
  assert.equal(abandon.body.status.phase, 'abandoned');
  assert.ok(abandon.body.status.result.error.reason);
});

test("F2b2 stats: daily uses actual events; delivery not task terminal count; no deviceCount field", async () => {
  const { req, Mock } = loadMock();
  const stats = (await req('/v1/stats?namespace=default')).body;
  assert.equal(stats.total, Mock.state.events.filter(e => e.ns === 'default').length);
  assert.equal(stats.daily.reduce((sum, d) => sum + d.count, 0), stats.total);
  assert.equal('deviceCount' in stats, false, 'V4-D7：推送域退役后 stats 不再有 deviceCount');
  assert.equal(stats.finishedTasks, 0, '终态任务数：没有终态任务就是 0，不造样本');
  assert.equal(stats.succeededTasks, 0);
  assert.equal(stats.running, Mock.state.tasks.filter(t => t.ns === 'default' && t.phase === 'running').length);
});

test("F2b2 Trace: single namespace virtual readmodel, actual graph parentTaskId not attempt, pruned reasons", async () => {
  const { req, sandbox } = loadMock({ graphs: true });
  const doc = (await req('/v1/namespaces/default/traces/trace_mock_t1')).body;
  assert.ok(doc.events.length && doc.tasks.length && doc.pruned.length);
  assert.equal((await req('/v1/namespaces/prod/traces/trace_mock_t1')).status, 404);
  const host = fakeNode();
  sandbox.AnotifyGraphs.taskChain(host, { tasks: doc.tasks, sourceLabel: 'deploy-hook', animate: false });
  assert.ok(host._mountSpec.nodes.length >= doc.tasks.length);
  const fourth = doc.tasks.find(t => t.metadata.name === 'tsk_mock_4');
  assert.equal(fourth.status.attempts.length, 3);
  assert.equal(fourth.spec.parentTaskId, 'tsk_mock_2');
  assert.ok(doc.pruned.every(p => p.reason && p.detail));
});

test("F2b2 A1 artifacts: scoped manifest-only 64 lowerhex bytes, expired410/missing404, no node paths", async () => {
  const { req, sandbox } = loadMock();
  const task = (await req('/v1/namespaces/default/tasks/tsk_mock_2')).body;
  const artifact = task.status.result.artifacts[0];
  assert.match(artifact.sha256, /^[a-f0-9]{64}$/);
  const url = '/v1/namespaces/default/tasks/tsk_mock_2/artifacts/' + artifact.sha256;
  const response = await sandbox.fetch(url);
  assert.equal(response.status, 200);
  assert.equal(response.headers.get('Content-Type'), 'application/octet-stream');
  assert.match(await response.text(), /3 issues/);
  assert.equal((await req('/v1/namespaces/default/tasks/tsk_mock_1/artifacts/' + artifact.sha256)).status, 404);
  assert.equal((await req('/v1/namespaces/prod/tasks/tsk_mock_2/artifacts/' + artifact.sha256)).status, 404);
  const expired = (await req('/v1/namespaces/default/tasks/tsk_mock_4')).body.status.result.artifacts[0];
  const expiredResponse = await req('/v1/namespaces/default/tasks/tsk_mock_4/artifacts/' + expired.sha256);
  assert.equal(expiredResponse.status, 410);
  assert.equal(expiredResponse.body.reason, 'artifact_expired');
});

test("F2b2 A1 logs: actual latest archive and previous retained attempt; expired/offline never empty success", async () => {
  const { req } = loadMock();
  const latest = (await req('/v1/namespaces/default/tasks/tsk_mock_5/logs')).body;
  assert.equal(latest.attempt, 1, 'pending retry must not fabricate a current attempt archive');
  const previous = (await req('/v1/namespaces/default/tasks/tsk_mock_4/logs?previous=true')).body;
  assert.equal(previous.attempt, 2);
  assert.ok(previous.lines.length);
  const expired = await req('/v1/namespaces/default/tasks/tsk_mock_1/logs');
  assert.equal(expired.status, 410);
  assert.equal(expired.body.reason, 'logs_expired');
  const absent = (await req('/v1/namespaces/default/tasks/tsk_mock_1/logs?previous=true')).body;
  assert.deepEqual(absent.lines, []);
  assert.equal(absent.attempt, 0);
});

// Run actual inline page controllers with a recording DOM. The existing F1 VM
// helpers are unchanged; browser rendering/clicks are separately covered below.
async function b2Page(pageName, search, setup = () => {}, options = {}) {
  const run = loadMock({ graphs: true, ...options, search });
  const nodes = new Map();
  function element(tag) {
    const node = fakeNode(tag);
    const listeners = new Map();
    const set = node.setAttribute;
    node.setAttribute = (key, value) => {
      set(key, value);
      if (key === 'id') nodes.set(String(value), node);
      if (key === 'value') node.value = String(value);
      if (key.startsWith('data-')) node.dataset[key.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase())] = String(value);
    };
    node.querySelectorAll = selector => {
      const m = /^\[([\w-]+)\]$/.exec(String(selector));
      if (!m) return [];
      return b2Find(node, n => n !== node && n.getAttribute && n.getAttribute(m[1]) != null);
    };
    node.addEventListener = (type, callback) => {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(callback);
    };
    node.fire = async (type, event = {}) => {
      const inline = node['on' + type];
      if (typeof inline === 'function') await inline({ preventDefault() {}, ...event });
      for (const callback of listeners.get(type) || []) await callback({ preventDefault() {}, ...event });
    };
    node.value = '';
    return node;
  }
  run.sandbox.document.createElement = element;
  run.sandbox.document.createElementNS = (_, tag) => element(tag);
  run.sandbox.document.createDocumentFragment = () => element('fragment');
  run.sandbox.document.getElementById = id => {
    if (!nodes.has(id)) {
      const node = element('div');
      node.setAttribute('id', id);
      if (id === 'ev-limit') node.value = '20';
    }
    return nodes.get(id);
  };
  run.sandbox.URLSearchParams = URLSearchParams;
  run.sandbox.URL = URL;
  // 浏览器里 sitegen 注入 window.AnotifyI18n；页面直接索引它，这里给空字典让 fallback 生效。
  run.sandbox.AnotifyI18n = {};
  run.sandbox.confirm = () => true;
  /* #378：原生 confirm() 已被 Anotify.confirmDanger()（#anotify-dialog）取代。
   * 单测里不渲染真弹层（fake DOM 不派发事件，await 会卡死）：默认答「确定」，
   * 并把每次询问记下来 —— 断言点在于「页面写之前真的问过」，不是「弹层长什么样」。
   * 真点击/Esc 由 ui_shift 的 interact-dialogs 在真浏览器里钉。
   * 需要走「取消」分支的用例把 run.confirmAnswer 设成 false。 */
  run.confirmAnswer = true;
  run.confirmCalls = [];
  run.A.confirmDanger = async opts => {
    run.confirmCalls.push(opts || {});
    return run.confirmAnswer !== false;
  };
  run.sandbox.location.search = search;
  run.A.mountLayout = () => {};
  run.A.mountPullRefresh = () => {};
  const windowListeners = new Map();
  run.sandbox.addEventListener = (type, callback) => {
    if (!windowListeners.has(type)) windowListeners.set(type, []);
    windowListeners.get(type).push(callback);
  };
  run.sandbox.removeEventListener = (type, callback) => {
    const list = windowListeners.get(type) || [];
    const at = list.indexOf(callback);
    if (at >= 0) list.splice(at, 1);
  };
  // 真页面里有 DOMContentLoaded 才启动的控制器（playbook/playbooks/capabilities）：
  // fakeDocument 的 addEventListener 是 no-op，这里先收集再在脚本求值后真实触发一次。
  const domReady = [];
  const docListeners = new Map();
  run.sandbox.document.addEventListener = (type, callback) => {
    if (type === 'DOMContentLoaded') { domReady.push(callback); return; }
    if (!docListeners.has(type)) docListeners.set(type, []);
    docListeners.get(type).push(callback);
  };
  const calls = [];
  const fetches = [];
  const rawFetch = run.sandbox.fetch;
  run.sandbox.fetch = (url, opts) => {
    fetches.push({ url: String(url), opts: opts || {} });
    return rawFetch(url, opts);
  };
  const api = run.A.api;
  run.A.api = async (url, opts) => {
    calls.push({ url, opts });
    return api(url, opts);
  };
  await setup(run);
  /* capability.html 的区块重绘用 `document.querySelector('#cap-body [data-sec="run"]')`
   * 这种选择器找自己的区块（paintRun / paintVersions）—— 它是独立文档，没有列表页
   * 那层行容器。fake document 的 querySelector 原本恒为 null，这里只给详情页补最小实现：
   * 只认 `#<id> [<attr>="<value>"]` 一种形状（在 #<id> 子树里按属性找第一个后代），
   * 其它选择器仍然返回 null（不为测试扩大假 DOM 的能力）。 */
  if (pageName === 'capability') {
    run.sandbox.document.querySelector = sel => {
      const byId = /^\[id="([^"]*)"\]$/.exec(String(sel));
      if (byId) return nodes.get(byId[1]) || null;
      const m = /^#([\w-]+) \[([\w-]+)="([^"]*)"\]$/.exec(String(sel));
      if (!m) return null;
      const root = nodes.get(m[1]);
      if (!root) return null;
      return b2Find(root, n => n && typeof n.getAttribute === 'function' && n.getAttribute(m[2]) === m[3])[0] || null;
    };
  }
  const source = readFileSync(path.join(ROOT, 'web-src/pages/' + pageName + '.html'), 'utf8');
  if (source.includes('src="/namespace-list.js"')) vm.runInContext(NAMESPACE_LIST_SRC, run.ctx, { filename: 'web/namespace-list.js' });
  /* 步骤分组/步骤条是静态标记（真浏览器由 HTML 解析器建），页面脚本只对它们 toggle class：
     按源码里真实的 data-cap-step 值造同构节点挂进 #cap-modal，「非当前步带 hidden」才可断言。 */
  const stepBodies = [];
  const stepChips = [];
  const markup = source.split('<script>')[0];
  if (markup.includes('id="cap-modal"')) {
    const modal = run.sandbox.document.getElementById('cap-modal');
    for (const [attr, sink] of [['data-cap-step', stepBodies], ['data-step-chip', stepChips]]) {
      for (const m of markup.matchAll(new RegExp(attr + '="(\\d+)"', 'g'))) {
        const node = element('div');
        node.setAttribute(attr, m[1]);
        modal.append(node);
        sink.push(node);
      }
    }
  }
  for (const script of source.matchAll(/<script>([\s\S]*?)<\/script>/g)) {
    vm.runInContext(script[1], run.ctx, { filename: pageName + '.inline.js' });
  }
  const settle = async () => { for (let i = 0; i < 8; i++) await new Promise(setImmediate); };
  for (const callback of domReady) await callback();
  await settle();
  const fireDoc = async (type, event = {}) => {
    for (const callback of docListeners.get(type) || []) await callback(event);
  };
  return { ...run, nodes, calls, fetches, settle, fireDoc, windowListeners, stepBodies, stepChips, get: id => run.sandbox.document.getElementById(id) };
}
function unloadWarns(run) {
  const event = { type: 'beforeunload', preventDefault() { this.defaultPrevented = true; } };
  for (const listener of run.windowListeners.get('beforeunload') || []) listener(event);
  return event.defaultPrevented === true;
}
function b2Text(node) {
  return [node?.textContent || '', ...(node?.children || []).map(b2Text)].join(' ');
}
function b2FullText(node) {
  if (typeof node === 'string') return node;
  if (node == null) return '';
  return [node.textContent || '', ...(node.children || []).map(b2FullText)].join(' ');
}
function b2Find(node, predicate, out = []) {
  if (predicate(node)) out.push(node);
  for (const child of node?.children || []) b2Find(child, predicate, out);
  return out;
}
function assertBaseGraph(spec, label) {
  assert.ok(spec && Array.isArray(spec.nodes), label + ': graph mounted');
  const ids = spec.nodes.map(n => String(n.id));
  assert.ok(ids.includes('__trigger__'), label + ': 底图必须带触发器节点 — ' + JSON.stringify(ids));
  assert.equal(ids.some(id => id.startsWith('tsk_')), false, label + ': 底图模式节点 id 不得是任务 id — ' + JSON.stringify(ids));
  assert.ok(ids.length >= 2, label + ': 至少触发器 + 一个能力 — ' + JSON.stringify(ids));
  return ids;
}

test("F2b2 events controller: actual filter/page/refresh/scope clicks reset opaque cursor and dedup UID", async () => {
  const urls = [];
  const run = await b2Page('events', '?namespace=default', ({ sandbox }) => {
    sandbox.history = { replaceState: (_state, _title, url) => { urls.push(String(url)); } };
    sandbox.sessionStorage = { getItem: () => null, setItem() {}, removeItem() {} };
  });
  run.get('ev-limit').value = '2';
  await run.get('ev-filters').fire('submit'); await run.settle();
  assert.match(urls.at(-1), /limit=2/, '#585：每页数量写进 URL');
  assert.equal(run.get('ev-list').children.length, 2);
  await run.get('ev-more').fire('click'); await run.settle();
  assert.equal(run.get('ev-list').children.length, 4);
  assert.match(run.calls.at(-1).url, /continue=/);
  await run.get('ev-refresh').fire('click'); await run.settle();
  assert.equal(run.get('ev-list').children.length, 4);
  assert.equal(new Set(run.get('ev-list').children.map(n => n.getAttribute('data-uid'))).size, 4);
  run.get('ev-source').value = 'deploy-hook';
  run.get('ev-trace').value = 'trace_mock_t1';
  await run.get('ev-filters').fire('submit'); await run.settle();
  const filtered = run.calls.at(-1).url;
  assert.match(filtered, /source=deploy-hook/);
  assert.match(filtered, /traceId=trace_mock_t1/);
  assert.equal(filtered.includes('continue='), false);
  assert.match(urls.at(-1), /source=deploy-hook/, '#585：筛选写进 URL（不是只在闭包变量里）');
  assert.match(urls.at(-1), /traceId=trace_mock_t1/);
  assert.equal(
    /id="ev-namespace"/.test(readFileSync(path.join(ROOT, 'web-src/pages/events.html'), 'utf8')),
    false,
    '事件流页不得再有页内命名空间控件（#573）',
  );
  assert.equal(run.A.readScope().namespace, 'default');
  const prodRun = await b2Page('events', '?namespace=prod'); // 换范围 = 换文档：深链进场，第一发请求就是新 ns、不带游标
  const prodCall = prodRun.calls.filter(c => String(c.url).includes('/console/events')).at(-1);
  assert.match(prodCall.url, /namespace=prod/);
  assert.equal(prodCall.url.includes('continue='), false);
  assert.ok(prodRun.get('ev-list').children.length > 0, '深链进场后列表按新范围渲染（不是旧范围的残留）');

  run.get('ev-source').value = 'no-such-source-zz';
  run.get('ev-trace').value = '';
  await run.get('ev-filters').fire('submit'); await run.settle();
  const clear = b2Find(run.get('ev-list'), n => n.tagName === 'BUTTON' && /清除筛选|paging\.clear_filters/.test(n.textContent));
  assert.equal(clear.length, 1, '筛出 0 条必须给「清除筛选」按钮（#585）');
  await clear[0].fire('click'); await run.settle();
  assert.equal(run.calls.at(-1).url.includes('source='), false, '清除筛选后请求不再带 source');
  assert.equal(run.calls.at(-1).url.includes('traceId='), false, '清除筛选后请求不再带 traceId');
  assert.equal(urls.at(-1).includes('source='), false, '清除筛选同时退出 URL');
});

test("F2b2 events controller: 刷新用同 uid 的新事实替换已列出的行（不是只去重跳过）", async () => {
  const run = await b2Page('events', '?namespace=default');
  const rows = () => b2Find(run.get('ev-list'), n => n.tagName === 'ARTICLE' && n.getAttribute('data-uid'));
  const uidOf = row => row.getAttribute('data-uid');
  const jsonOf = row => JSON.parse(b2Text(b2Find(row, n => n.tagName === 'PRE')[0]));
  const count = rows().length;
  const target = rows()
    .map(row => ({ row, uid: uidOf(row) }))
    .find(x => {
      const evt = run.Mock.state.events.find(e => 'evt_mock_uid_' + e.name === x.uid);
      return evt && evt.traceUID;
    });
  assert.ok(target, '至少一行事件带 traceUID');
  const before = jsonOf(target.row).dispatched;
  const evt = run.Mock.state.events.find(e => 'evt_mock_uid_' + e.name === target.uid);
  run.Mock.state.tasks.push({ ns: evt.ns, name: 'tsk_mock_refresh_probe', traceUID: evt.traceUID });
  await run.get('ev-refresh').fire('click');
  await run.settle();
  const after = rows();
  assert.equal(after.length, count, '刷新不改行数（已加载的事件还在）');
  const updated = after.find(row => uidOf(row) === target.uid);
  assert.ok(updated, '刷新后同 uid 的行还在');
  assert.equal(
    jsonOf(updated).dispatched,
    before + 1,
    '刷新必须把同 uid 的行换成服务端最新事实（老实现 rows.set(uid, event)）',
  );
});

test("F2b2 events controller: 带筛选深链进场时首屏就画「N 个生效」药丸（#385）", async () => {
  const filtered = await b2Page('events', '?namespace=default&source=deploy-hook');
  const badge = filtered.get('ev-filters-active');
  assert.equal(badge.getAttribute('hidden'), null, '带筛选进场必须显示药丸（首屏不能漏 paint）');
  assert.match(b2Text(badge), /1 个生效/);
  const bare = await b2Page('events', '?namespace=default');
  assert.equal(bare.get('ev-filters-active').getAttribute('hidden'), '', '无筛选时药丸保持隐藏');
});

test("#931 keys controller: 翻页失败落在 #keys-more-error 内联卡，刷新重试后消失", async () => {
  const keysUrls = [];
  let failContinue = true;
  const run = await b2Page('keys', '', ({ sandbox, Mock }) => {
    while (Mock.state.keys.length < 21) {
      const n = Mock.state.keys.length + 1;
      Mock.state.keys.push({ ...Mock.state.keys[0], id: 'key_mock_page_' + n, name: 'key page ' + n, prefix: 'ant_page_' + n });
    }
    const inner = sandbox.fetch;
    sandbox.fetch = (url, init) => {
      const href = String(url);
      if (href.indexOf('/v1/keys?') !== 0) return inner(url, init);
      keysUrls.push(href);
      const continued = href.indexOf('continue=') > 0;
      return inner(continued && failContinue ? href + '&mockFail=1' : href, init);
    };
  });
  const body = run.get('keys-body');
  assert.equal(body.children.length, 20, '首屏只画第一页');
  assert.equal(keysUrls.length, 1);
  assert.equal(keysUrls[0].includes('continue='), false, '首屏不带游标');
  await run.get('keys-load-more').fire('click');
  await run.settle();
  assert.equal(keysUrls.length, 2, '点「加载更多」真的发了第二页请求');
  assert.match(keysUrls[1], /continue=/);
  const box = run.get('keys-more-error');
  assert.ok(box.children.length > 0, '翻页失败必须落内联卡（issue #931：原来点了什么都不发生）');
  assert.match(b2Text(box), /载入失败/);
  assert.equal(body.children.length, 20, '失败不改已有行');
  failContinue = false;
  await run.get('keys-load-more').fire('click');
  await run.settle();
  assert.equal(keysUrls.at(-1).includes('continue='), true, '重试的仍是失败的那个游标');
  assert.equal(body.children.length, 21, '重试成功后接上第二页');
  assert.equal(box.children.length, 0, '成功后错误卡自己消失');
});

test("#1272 keys controller: 退役 notify:receive 显示本地化释义与已下线状态，并保留吊销入口", async () => {
  const run = await b2Page('keys', '', ({ sandbox, Mock }) => {
    sandbox.AnotifyI18n = {
      'keys.scope.send': '上报',
      'keys.scope.receive_retired': '节点接收（已下线）',
      'keys.scope.retired_hint': '此权限已下线，Key 无法再调用；请吊销后改用含 notify:send 的新 Key。',
      'keys.status.enabled': '启用',
      'keys.status.retired': '已下线',
    };
    Mock.state.keys = [
      { id: 'k_active', name: 'active-key', scopes: ['notify:send'], prefix: 'ant_send_x', createdAt: 1, lastUsedAt: null, enabled: true },
      { id: 'k_retired', name: 'retired-key', scopes: ['notify:receive'], prefix: 'ant_recv_x', createdAt: 1, lastUsedAt: null, enabled: true },
    ];
  });
  const rows = () => b2Find(run.get('keys-body'), n => n.tagName === 'TR' && n.getAttribute && n.getAttribute('data-uid'));
  const retired = rows().find(r => r.getAttribute('data-uid') === 'k_retired');
  const active = rows().find(r => r.getAttribute('data-uid') === 'k_active');
  assert.ok(retired && active, '两条 Key 都应渲染');
  const scopeCell = retired.children.find(n => n.getAttribute && n.getAttribute('data-label') === '权限');
  const statusCell = retired.children.find(n => n.getAttribute && n.getAttribute('data-label') === '状态');
  const scopeText = b2Text(scopeCell);
  assert.match(scopeText, /节点接收（已下线）/, '退役 scope 显示中文释义');
  assert.match(scopeText, /此权限已下线/, '行内给出下线提示');
  assert.doesNotMatch(scopeText, /notify:receive/, '不再裸露原始 token');
  assert.equal(b2Text(statusCell).trim(), '已下线', '全退役 scope 的 Key 不再显示启用');
  assert.equal(retired.children.find(n => n.getAttribute && n.getAttribute('data-label') === '状态').children[0].className, 'status-badge status-warn');
  const revoke = b2Find(retired, n => n.tagName === 'BUTTON' && n.getAttribute && n.getAttribute('data-act') === 'revoke')[0];
  assert.ok(revoke && revoke.getAttribute('disabled') == null, '退役 Key 仍保留可点的吊销按钮');
  assert.match(b2Text(active), /上报/);
  assert.equal(b2Text(active.children.find(n => n.getAttribute && n.getAttribute('data-label') === '状态')).trim(), '启用');
  assert.equal(run.get('keys-summary').textContent, '2 个 Key · 1 启用', '全退役 scope 的 Key 不计入启用数');
});

test("#1272 keys controller: 混合 scope 的 Key 仍启用且提示只说明该权限已下线", async () => {
  const run = await b2Page('keys', '', ({ sandbox, Mock }) => {
    sandbox.AnotifyI18n = {
      'keys.scope.send': '上报',
      'keys.scope.receive_retired': '节点接收（已下线）',
      'keys.scope.retired_mixed_hint': '此权限已下线，Key 仍可通过其他权限调用。',
      'keys.status.enabled': '启用',
    };
    Mock.state.keys = [
      { id: 'k_mixed', name: 'mixed-key', scopes: ['notify:send', 'notify:receive'], prefix: 'ant_mix_x', createdAt: 1, lastUsedAt: null, enabled: true },
    ];
  });
  const row = b2Find(run.get('keys-body'), n => n.tagName === 'TR' && n.getAttribute && n.getAttribute('data-uid') === 'k_mixed')[0];
  assert.ok(row, '混合 scope 的 Key 应渲染');
  const scopeCell = row.children.find(n => n.getAttribute && n.getAttribute('data-label') === '权限');
  const statusCell = row.children.find(n => n.getAttribute && n.getAttribute('data-label') === '状态');
  const scopeText = b2Text(scopeCell);
  assert.match(scopeText, /上报/, '有效 scope 仍有释义');
  assert.match(scopeText, /此权限已下线，Key 仍可通过其他权限调用/, '混合 scope 只说明该权限已下线');
  assert.doesNotMatch(scopeText, /无法再调用|吊销/, '不诱导吊销仍可用的 Key');
  assert.equal(b2Text(statusCell).trim(), '启用');
  assert.equal(statusCell.children[0].className, 'status-badge status-on');
  assert.equal(run.get('keys-summary').textContent, '1 个 Key · 1 启用', '混合 scope 的 Key 仍计入启用数');
});

test("#1272 keys controller: 单合法 scope 不再复选，创建直接提交 notify:send", async () => {
  const src = readFileSync(path.join(ROOT, 'web-src/pages/keys.html'), 'utf8');
  assert.doesNotMatch(src, /name="key-scope"/, '单一合法 scope 不再渲染 checkbox');
  assert.match(src, /class="kx-scope kx-scope-readonly"/, '改为一行的只读说明');
  assert.match(src, /keys\.create\.scope_fixed/, '只读说明有文案');
  const run = await b2Page('keys', '', ({ Mock }) => {
    Mock.state.keys = [];
  });
  await run.get('btn-create').fire('click', { currentTarget: run.get('btn-create') });
  run.get('new-key-name').value = 'fixed-scope-key';
  await run.get('create-submit').fire('click');
  await run.settle();
  const post = run.calls.find(c => c.url === '/v1/keys' && c.opts && c.opts.method === 'POST');
  assert.ok(post, '没有复选框也应直接发出创建请求');
  assert.deepEqual(JSON.parse(post.opts.body).scopes, ['notify:send'], '创建请求固定携带唯一合法 scope');
  assert.equal(run.get('create-error').textContent, '');
});

test("#1272 keys controller: 搜索摘要保持已加载全量口径并注明筛选范围", async () => {
  const run = await b2Page('keys', '', ({ Mock }) => {
    Mock.state.keys = Array.from({ length: 20 }, (_, i) => ({
      id: 'key_page_' + i,
      name: 'loaded-' + String(i).padStart(2, '0'),
      scopes: ['notify:send'],
      prefix: 'ant_' + i,
      createdAt: 1,
      lastUsedAt: null,
      enabled: i !== 0,
    }));
  });
  const summary = run.get('keys-summary');
  assert.equal(summary.textContent, '20 个 Key · 19 启用');
  const search = run.get('keys-search');
  search.value = 'loaded-01';
  await search.fire('input', { target: search });
  await run.settle();
  assert.equal(b2Find(run.get('keys-body'), n => n.tagName === 'TR').length, 1, '搜索仍按当前已加载行过滤');
  assert.match(summary.textContent, /^20 个 Key · 19 启用/, '摘要总数不随过滤结果变小');
  assert.match(summary.textContent, /在已加载的 20 条中筛选，匹配 1 条/);
  search.value = 'no-such-key';
  await search.fire('input', { target: search });
  await run.settle();
  assert.match(summary.textContent, /^20 个 Key · 19 启用/, '零匹配时总数仍保持全量口径');
  assert.match(summary.textContent, /在已加载的 20 条中筛选，匹配 0 条/);
  assert.match(b2Text(run.get('keys-body')), /没有符合筛选条件的条目/);
});

test("#1272 keys controller: 上报接口跟随当前命名空间并支持复制", async () => {
  const copied = [];
  const run = await b2Page('keys', '', ({ sandbox, A }) => {
    A.saveScope({ namespace: 'prod' });
    sandbox.navigator.clipboard = { writeText: async (text) => { copied.push(text); } };
  });
  const endpoint = run.get('keys-endpoint');
  assert.equal(endpoint.textContent, 'POST /v1/namespaces/prod/events', '接口地址替换为当前命名空间');
  const btn = run.get('keys-endpoint-copy');
  await btn.fire('click', { currentTarget: btn });
  await run.settle();
  assert.deepEqual(copied, ['POST /v1/namespaces/prod/events'], '复制按钮写入当前接口地址');
  const bootstrap = await b2Page('keys', '', ({ Mock }) => {
    Mock.state.namespaces = Mock.state.namespaces.filter(n => n.name !== 'default');
  });
  assert.equal(bootstrap.get('keys-endpoint').textContent, 'POST /v1/namespaces/prod/events', '未存 scope 时按引导结果刷新为默认命名空间 prod');
});

test("#938 admin controller: 提权走危险确认，禁用/启用直接执行 + 撤销条（同一处理器四分支）", async () => {
  const toasts = [];
  const run = await b2Page('admin', '', page => {
    page.A.toast = text => toasts.push(text);
  });
  const actionButton = action => b2Find(run.get('users-tbody'), n => n.dataset && n.dataset.action === action)[0];
  const userRow = () => b2Find(run.get('users-tbody'), n => n.tagName === 'TR' && n.getAttribute('data-user-id') === 'usr_mock_b')[0];
  const listCalls = () => run.calls.filter(c => /^\/v1\/admin\/users(\?|$)/.test(c.url)).length;

  const promote = actionButton('promote');
  assert.ok(promote, 'mock 用户列表里应有非管理员的「提为管理员」按钮');
  const listCallsBefore = listCalls();
  await promote.fire('click');
  await run.settle();
  assert.equal(run.confirmCalls.length, 1, '提权会改变权限，必须先过共享危险确认（#1060：自建弹层已下线）');
  assert.match(run.confirmCalls[0].body, /Alice/, '确认正文点名被改的用户');
  const roleCall = run.calls.find(c => /^\/v1\/admin\/users\/[^/]+\/role$/.test(c.url));
  assert.ok(roleCall, '提权必须真的发出 PATCH（A 未定义时请求一条都发不出去）');
  assert.equal(roleCall.opts.method, 'PATCH');
  assert.deepEqual(JSON.parse(roleCall.opts.body), { role: 'admin' });
  assert.equal(toasts.at(-1), '操作成功', '角色动作成功后落到同一个 toast');
  assert.match(b2Text(userRow()), /管理员/, '原地改那一行：角色徽章已变（不是整表重拉）');
  assert.equal(listCalls(), listCallsBefore, '成功后不再整表重拉用户列表（#1060：只改那一行 + 静默刷 stats）');

  const disable = actionButton('disable');
  assert.ok(disable, 'mock 用户列表里应有「禁用」按钮');
  const confirmsBefore = run.confirmCalls.length;
  await disable.fire('click');
  await run.settle();
  assert.equal(run.confirmCalls.length, confirmsBefore, '禁用可逆（有撤销条），不该再弹确认');
  const disableCall = run.calls.find(c => /\/v1\/admin\/users\/[^/]+\/disable$/.test(c.url));
  assert.ok(disableCall, '禁用必须真的发出 POST');
  assert.equal(disableCall.opts.method, 'POST');
  assert.match(b2Text(userRow()), /已禁用/, '原地改那一行：状态徽章变「已禁用」');
  assert.ok(b2Find(userRow(), n => n.dataset && n.dataset.action === 'enable')[0], '同一行原地换成「启用」按钮');
  const bar = run.get('anotify-undo-host').children[0];
  assert.ok(bar && bar.getAttribute('data-undo-bar') != null, '禁用成功后给 5 秒撤销条');
  assert.match(b2Text(bar), /已禁用「Alice」/, '撤销条说清刚做了什么');
  const undo = b2Find(bar, n => n.dataset && n.dataset.undoAction !== undefined)[0];
  assert.ok(undo, '撤销条上有「撤销」按钮');
  await undo.fire('click');
  await run.settle();
  const enableCall = run.calls.find(c => /\/v1\/admin\/users\/[^/]+\/enable$/.test(c.url));
  assert.ok(enableCall, '撤销禁用 = 调 /enable（不是把禁用再发一遍）');
  assert.match(b2Text(userRow()), /正常/, '撤销后按钮态与表格行同步回「正常」');
  assert.equal(toasts.filter(t => /网络错误/.test(String(t))).length, 0, '不允许把「没发出去」显示成网络错误');
});

test('#1143 admin: 刷新失败时上一次的「仅显示前 N 条」与计数一起收掉', async () => {
  const rows = Array.from({ length: 100 }, (_, i) => ({
    id: 'evt_' + i, namespaceId: 'ns_mock', source: 'github', type: 'pr_opened',
    traceId: 'trace_admin_test', deliveryId: 'gh-' + i, createdAt: 1763467200 + i,
  }));
  const run = await b2Page('admin', '', (run) => {
    const real = run.A.api;
    let failing = false;
    run.sandbox.r1 = { failing: v => { failing = v; } };
    run.A.api = async (url, opts) => {
      if (String(url).startsWith('/v1/admin/events')) {
        if (failing) throw new Error('events down');
        return { events: rows };
      }
      return real(url, opts);
    };
    run.A.mountPullRefresh = (fn) => { run.sandbox.pull = fn; };
  });
  const hint = () => run.get('messages-truncated');
  assert.equal(hint().hidden, false, '拉满 100 条要明示「仅显示前 N 条」');
  assert.match(b2Text(hint()), /100/);
  assert.match(b2Text(run.get('messages-count')), /100\+/, '计数带 +，不把截断当全量');

  run.sandbox.r1.failing(true);
  assert.equal(typeof run.sandbox.pull, 'function', '管理台接了下拉刷新（四面板重拉）');
  await run.sandbox.pull();
  await run.settle();
  assert.equal(hint().hidden, true, '刷新失败后：错误卡旁边不能还挂着上一次的截断提示');
  assert.equal(b2Text(run.get('messages-count')), '—', '计数也不留上一份行数');
  assert.match(b2Text(run.get('messages-error')), /载入失败/, '错误本身照旧说清楚');
});

test("#1060 namespaces controller: 删除成功后只拿掉那一行，不整表回「加载中」", async () => {
  const toasts = [];
  const run = await b2Page('namespaces', '', ({ Mock, sandbox }) => {
    Mock.state.namespaces.push({ name: 'zz-gone', displayName: 'zz-gone', uid: 'ns_mock_zz', rv: '99', createdAt: new Date().toISOString() });
    const firstPaint = sandbox.document.getElementById('ns-list');
    for (let i = 0; i < 3; i++) { const row = sandbox.document.createElement('div'); row.className = 'skeleton-row'; firstPaint.append(row); }
  });
  run.A.toast = text => toasts.push(String(text));
  const list = run.get('ns-list');
  const rows = () => b2Find(list, n => n.className && String(n.className).includes('nsl-row'));
  const before = rows();
  const target = before.find(r => r.getAttribute('data-ns-name') === 'zz-gone');
  assert.ok(target, '空命名空间出现在列表里（行带 data-ns-name）');
  const del = b2Find(target, n => n.tagName === 'BUTTON' && /delete/.test(n.textContent))[0];
  assert.ok(del && typeof del.onclick === 'function', '行尾菜单里有可点的删除动作（actionMenu 用 onclick 属性派发）');
  const liveList = () => run.get('ns-list');
  const skelRows = () => b2Find(liveList(), n => /(^|\s)skeleton-row(\s|$)/.test(String(n.className || '')));
  const listLoads = [];
  const apiNow = run.A.api;
  run.A.api = async (url, opts) => {
    if (!opts && String(url) === '/v1/namespaces') listLoads.push({ busy: liveList().hasAttribute('aria-busy'), skel: skelRows().length });
    return apiNow(url, opts);
  };
  del.onclick();
  await run.settle();
  await run.settle();
  const after = rows();
  assert.equal(after.length, before.length - 1, '删除成功后那一行消失');
  assert.equal(after.some(r => r.getAttribute('data-ns-name') === 'zz-gone'), false, '被删的那一行不在列表里了');
  assert.deepEqual(
    after.map(r => r.getAttribute('data-ns-name')),
    before.map(r => r.getAttribute('data-ns-name')).filter(name => name !== 'zz-gone'),
    '其余命名空间一个不少、顺序不变（对账不会打乱列表）',
  );
  assert.equal(toasts.length, 1, '删除成功只给一条提示');
  assert.match(toasts[0], /namespaces\.v4\.deleted/, '提示说的是「已删除」');
  assert.deepEqual(listLoads, [{ busy: false, skel: 0 }], '删除后只发一次列表对账，且不是在「整表加载中」态发出的');
  assert.equal(skelRows().length, 0, '删除成功后列表没回到骨架行加载态（只拿掉那一行）');
  assert.equal(liveList().hasAttribute('aria-busy'), false, '删除不把列表标回 aria-busy');
  run.get('ns-refresh').onclick();
  assert.ok(skelRows().length > 0 && liveList().hasAttribute('aria-busy'), '同一对锚点在加载态确实会亮（上面三条不是空转）');
  await run.settle();
});

test("#1275 namespaces controller: 改名走 PATCH+CAS，成功后换新令牌可连续改，冲突保留弹层且不卡忙碌态", async () => {
  const toasts = [];
  const run = await b2Page('namespaces', '', ({ sandbox }) => {
    sandbox.AnotifyI18n = Object.assign({}, sandbox.AnotifyI18n, {
      'namespaces.v4.rename': '重命名',
      'namespaces.v4.rename_title': '重命名命名空间 {name}',
      'namespaces.v4.rename_label': '显示名',
      'namespaces.v4.rename_empty': '显示名不能为空。',
      'namespaces.v4.rename_save': '保存',
      'namespaces.v4.renamed': '已更新显示名：{name}',
      'namespaces.v4.stale': '这个命名空间刚在别处被改过，请刷新后重试。',
      'common.request_failed': '请求失败',
    });
  });
  run.A.toast = text => toasts.push(String(text));
  const list = run.get('ns-list');
  const rowOf = name => b2Find(list, n => n.dataset && n.dataset.nsName === name)[0];
  const open = name => {
    const row = rowOf(name);
    const btn = b2Find(row, n => n.tagName === 'BUTTON' && n.dataset && n.dataset.act === 'ns-rename')[0];
    assert.ok(btn && typeof btn.onclick === 'function', '行尾菜单必须有改名动作');
    btn.onclick();
  };
  const modal = run.get('ns-rename-modal');
  const input = run.get('ns-rename-input');
  const ok = run.get('ns-rename-ok');
  const err = run.get('ns-rename-error');
  const closed = () => modal.classList.contains('hidden') || modal.classList.contains('is-closing');
  const row = () => run.Mock.state.namespaces.find(n => n.name === 'default');
  const rv0 = row().rv;
  open('default');
  assert.equal(modal.classList.contains('hidden'), false, '改名动作打开弹层');
  assert.equal(input.value, '默认命名空间', '预填当前显示名');
  assert.match(run.get('ns-rename-title').textContent, /default/, '标题点名要改的命名空间');
  input.value = '   ';
  await ok.fire('click');
  assert.equal(err.hidden, false, '空白显示名就地报错');
  assert.equal(err.textContent, '显示名不能为空。');
  assert.equal(ok.disabled, false, '校验失败不锁按钮');
  assert.equal(run.calls.filter(c => c.opts && c.opts.method === 'PATCH').length, 0, '空白不发 PATCH');

  input.value = '  新名字  ';
  await ok.fire('click');
  await run.settle();
  const patches = run.calls.filter(c => c.opts && c.opts.method === 'PATCH');
  assert.equal(patches.length, 1);
  assert.equal(patches[0].url, '/v1/namespaces/default');
  const body = JSON.parse(patches[0].opts.body);
  assert.deepEqual(body.metadata, { name: 'default', resourceVersion: rv0, displayName: '新名字' });
  assert.equal(body.kind, 'Namespace');
  assert.deepEqual(body.spec, {}, 'NamespaceWrite 必填 spec');
  assert.equal(closed(), true, '成功后关闭弹层');
  assert.equal(ok.hasAttribute('aria-busy'), false, '成功后清掉忙碌态');
  assert.equal(ok.disabled, false);
  assert.equal(rowOf('default').dataset.nsName, 'default', '改名不改 slug 行键');
  assert.match(b2Text(rowOf('default')), /新名字/, '列表行显示新的 displayName');
  assert.equal(row().displayName, '新名字');
  assert.match(toasts.at(-1), /新名字/, '成功提示带新显示名');

  const rv1 = row().rv;
  assert.notEqual(rv1, rv0);
  open('default');
  assert.equal(input.value, '新名字', '再次打开预填最新显示名');
  input.value = '第二次改名';
  await ok.fire('click');
  await run.settle();
  const allPatches = run.calls.filter(c => c.opts && c.opts.method === 'PATCH');
  assert.equal(allPatches.length, 2);
  assert.equal(JSON.parse(allPatches[1].opts.body).metadata.resourceVersion, rv1, '第二次改名用第一次回执的新 CAS 令牌');
  assert.equal(row().displayName, '第二次改名');

  row().rv = 'stale-rv';
  open('default');
  input.value = '冲突改名';
  await ok.fire('click');
  await run.settle();
  assert.equal(closed(), false, '409 冲突后弹层保持打开');
  assert.equal(err.hidden, false);
  assert.equal(err.textContent, '这个命名空间刚在别处被改过，请刷新后重试。');
  assert.equal(ok.disabled, false, '失败路径也必须释放提交按钮');
  assert.equal(ok.hasAttribute('aria-busy'), false, '失败路径清掉 aria-busy');
  assert.equal(row().displayName, '第二次改名', '冲突不改服务端数据');
});

test("#1275 namespace controller: 详情页显示并改名 displayName，刷新后可用新令牌恢复，缺席时不给改名入口", async () => {
  const toasts = [];
  const run = await b2Page('namespace', '?name=default', ({ sandbox }) => {
    sandbox.AnotifyI18n = Object.assign({}, sandbox.AnotifyI18n, {
      'namespace.v4.rename': '重命名',
      'namespace.v4.rename_title': '重命名命名空间 {name}',
      'namespace.v4.rename_label': '显示名',
      'namespace.v4.rename_empty': '显示名不能为空。',
      'namespace.v4.rename_save': '保存',
      'namespace.v4.renamed': '已更新显示名：{name}',
      'namespaces.v4.stale': '这个命名空间刚在别处被改过，请刷新后重试。',
      'common.request_failed': '请求失败',
    });
  });
  run.A.toast = text => toasts.push(String(text));
  const display = () => run.get('ns-display');
  const renameBtn = () => run.get('ns-rename');
  const modal = run.get('ns-rename-modal');
  const input = run.get('ns-rename-input');
  const ok = run.get('ns-rename-ok');
  const err = run.get('ns-rename-error');
  const closed = () => modal.classList.contains('hidden') || modal.classList.contains('is-closing');
  const row = () => run.Mock.state.namespaces.find(n => n.name === 'default');
  assert.equal(renameBtn().hidden, false, '加载到命名空间后显示改名入口');
  assert.equal(display().textContent, '默认命名空间');
  assert.equal(display().hasAttribute('data-raw-content'), true, 'displayName 是用户数据，带 raw 标记');
  const rv0 = row().rv;
  await renameBtn().fire('click');
  assert.equal(modal.classList.contains('hidden'), false);
  assert.equal(input.value, '默认命名空间');
  input.value = '  详情新名  ';
  await ok.fire('click');
  await run.settle();
  await run.settle();
  const patches = run.calls.filter(c => c.opts && c.opts.method === 'PATCH');
  assert.equal(patches.length, 1);
  assert.equal(patches[0].url, '/v1/namespaces/default');
  assert.deepEqual(JSON.parse(patches[0].opts.body).metadata, { name: 'default', resourceVersion: rv0, displayName: '详情新名' });
  assert.deepEqual(JSON.parse(patches[0].opts.body).spec, {}, 'NamespaceWrite 必填 spec');
  assert.equal(closed(), true);
  assert.equal(display().textContent, '详情新名');
  assert.equal(ok.disabled, false);
  assert.equal(ok.hasAttribute('aria-busy'), false);
  assert.match(toasts.at(-1), /详情新名/);

  const rv1 = row().rv;
  row().rv = 'stale-detail';
  await renameBtn().fire('click');
  input.value = '冲突名';
  await ok.fire('click');
  await run.settle();
  assert.equal(closed(), false, '冲突时弹层保留');
  assert.equal(err.hidden, false);
  assert.equal(err.textContent, '这个命名空间刚在别处被改过，请刷新后重试。');
  assert.equal(display().textContent, '详情新名', '失败不改页面显示');
  assert.equal(ok.disabled, false, '失败后释放提交按钮');
  assert.equal(ok.hasAttribute('aria-busy'), false, '失败后清掉 aria-busy');

  await run.get('ns-rename-cancel').fire('click');
  assert.equal(closed(), true);
  row().rv = 'fresh-detail';
  row().displayName = '别处改的名字';
  await run.get('ns-refresh').fire('click');
  await run.settle();
  await run.settle();
  assert.equal(display().textContent, '别处改的名字', '刷新重新取回服务端当前显示名与令牌');
  await renameBtn().fire('click');
  assert.equal(input.value, '别处改的名字');
  input.value = '恢复后改名';
  await ok.fire('click');
  await run.settle();
  await run.settle();
  assert.equal(row().displayName, '恢复后改名');
  assert.equal(display().textContent, '恢复后改名');
  assert.equal(JSON.parse(run.calls.filter(c => c.opts && c.opts.method === 'PATCH').at(-1).opts.body).metadata.resourceVersion, 'fresh-detail');
  assert.equal(ok.disabled, false);

  const missing = await b2Page('namespace', '?name=not-there');
  assert.equal(missing.get('ns-rename').hidden, true, '不存在的命名空间不显示改名入口');
});

test("#1275 namespace detail: 改名后同步命名空间配置 CAS 令牌，继续保存 vars/表格不报 409", async () => {
  const run = await b2Page('namespace', '?name=default', ({ sandbox }) => {
    sandbox.AnotifyI18n = Object.assign({}, sandbox.AnotifyI18n, {
      'namespace.v4.rename': '重命名',
      'namespace.v4.rename_title': '重命名命名空间 {name}',
      'namespace.v4.rename_label': '显示名',
      'namespace.v4.rename_empty': '显示名不能为空。',
      'namespace.v4.rename_save': '保存',
      'namespace.v4.renamed': '已更新显示名：{name}',
      'namespaces.v4.stale': '这个命名空间刚在别处被改过，请刷新后重试。',
    });
  });
  const row = () => run.Mock.state.namespaces.find(n => n.name === 'default');
  const modal = run.get('ns-rename-modal');
  const input = run.get('ns-rename-input');
  const ok = run.get('ns-rename-ok');
  const closed = () => modal.classList.contains('hidden') || modal.classList.contains('is-closing');
  const rv0 = row().rv;
  await run.get('ns-rename').fire('click');
  input.value = '改名后保存';
  await ok.fire('click');
  await run.settle();
  await run.settle();
  assert.equal(closed(), true);
  const rv1 = row().rv;
  assert.notEqual(rv1, rv0, '改名推进命名空间 resource_version');
  assert.match(run.get('namespace-revisions').textContent, new RegExp('resourceVersion=' + rv1));
  assert.match(run.get('namespace-yaml-text').textContent, new RegExp('resourceVersion: "?' + rv1 + '"?'), 'YAML 文档令牌同步到改名后的值');
  const editor = run.get('namespace-yaml-editor');
  assert.match(editor.value, new RegExp('resourceVersion: "?' + rv1 + '"?'), 'YAML 编辑框令牌同步到改名后的值');
  const edited = run.sandbox.AnotifyYamlDoc.edit('Namespace', editor.value, { spec: { vars: { AFTER_RENAME: 'saved' } } });
  assert.equal(edited.problems.length, 0);
  editor.value = edited.text;
  await editor.fire('input');
  const save = run.get('namespace-save');
  await save.onclick();
  await run.settle();
  await run.settle();
  const puts = run.calls.filter(c => c.opts && c.opts.method === 'PUT');
  assert.equal(puts.length, 1, '改名后首次保存只发一次 PUT');
  assert.equal(puts[0].url, '/v1/namespaces/default/yaml');
  assert.match(JSON.parse(puts[0].opts.body).yaml, new RegExp('resourceVersion: "?' + rv1 + '"?'), '保存使用改名后的新 CAS 令牌');
  assert.deepEqual(plain(run.Mock.state.nsVars.default), { AFTER_RENAME: 'saved' });
  assert.match(b2Text(run.get('namespace-state')), /namespace\.v4\.saved/, '保存成功而不是 409 冲突');

  const rv2 = row().rv;
  await run.get('ns-rename').fire('click');
  input.value = '再改名';
  await ok.fire('click');
  await run.settle();
  await run.settle();
  assert.notEqual(row().rv, rv2);
  run.get('namespace-vars-add').onclick();
  const editing = b2Find(run.get('namespace-effective-vars'), n => n && n.dataset && n.dataset.editing === 'true')[0];
  assert.ok(editing, '表格新增行进入编辑态');
  b2Find(editing, n => n && n.dataset && n.dataset.field === 'name')[0].value = 'TABLE_AFTER_RENAME';
  b2Find(editing, n => n && n.dataset && n.dataset.field === 'value')[0].value = 'table-saved';
  b2Find(editing, n => n && n.dataset && n.dataset.act === 'vars-apply')[0].onclick();
  const tableSave = run.get('namespace-vars-save');
  assert.equal(tableSave.disabled, false, '表格改动后可保存');
  await tableSave.onclick();
  await run.settle();
  await run.settle();
  assert.equal(run.Mock.state.nsVars.default.AFTER_RENAME, 'saved');
  assert.equal(run.Mock.state.nsVars.default.TABLE_AFTER_RENAME, 'table-saved');
  assert.equal(run.calls.filter(c => c.opts && c.opts.method === 'PUT').length, 2, '改名后表格保存成功发出第二次 PUT');
});

test("#1275 namespace rename detach: 取消后在途响应不关闭也不污染重新打开的弹层", async () => {
  const run = await b2Page('namespace', '?name=default', ({ sandbox }) => {
    sandbox.AnotifyI18n = Object.assign({}, sandbox.AnotifyI18n, {
      'namespace.v4.rename': '重命名',
      'namespace.v4.rename_title': '重命名命名空间 {name}',
      'namespace.v4.rename_label': '显示名',
      'namespace.v4.rename_empty': '显示名不能为空。',
      'namespace.v4.rename_save': '保存',
      'namespace.v4.renamed': '已更新显示名：{name}',
      'namespaces.v4.stale': '这个命名空间刚在别处被改过，请刷新后重试。',
    });
  });
  const modal = run.get('ns-rename-modal');
  const input = run.get('ns-rename-input');
  const ok = run.get('ns-rename-ok');
  const err = run.get('ns-rename-error');
  const closed = () => modal.classList.contains('hidden') || modal.classList.contains('is-closing');
  const original = run.A.api;
  const held = [];
  run.A.api = async (url, opts) => {
    if (opts && opts.method === 'PATCH' && String(url) === '/v1/namespaces/default') {
      return new Promise(resolve => held.push(resolve));
    }
    return original(url, opts);
  };
  await run.get('ns-rename').fire('click');
  input.value = '在途名字';
  const pending1 = ok.onclick();
  await run.settle();
  assert.equal(held.length, 1, '改名请求已发出并挂起');
  await run.get('ns-rename-cancel').fire('click');
  assert.equal(closed(), true);
  await run.get('ns-rename').fire('click');
  assert.equal(closed(), false, '重新打开同一行的改名弹层');
  input.value = '新会话草稿';
  held[0]({ metadata: { name: 'default', resourceVersion: 'fresh-rv', displayName: '在途名字' } });
  await pending1;
  await run.settle();
  assert.equal(closed(), false, '旧成功响应不得关掉新弹层');
  assert.equal(err.hidden, true, '旧响应不得污染新弹层错误区');
  held.length = 0;
  const pending2 = ok.onclick();
  await run.settle();
  assert.equal(held.length, 1, '新弹层自己发出的请求独立在途');
  await run.get('ns-rename-cancel').fire('click');
  await run.get('ns-rename').fire('click');
  held[0](Promise.reject(Object.assign(new Error('conflict'), { reason: 'resource_version_conflict' })));
  await pending2;
  await run.settle();
  assert.equal(closed(), false, '旧失败响应不得关掉新弹层');
  assert.equal(err.hidden, true, '旧错误不得写进新弹层');
});

test("#1275 命名空间改名词条四语言齐全且占位符一致", () => {
  const keys = [
    'namespaces.v4.rename',
    'namespaces.v4.rename_title',
    'namespaces.v4.rename_label',
    'namespaces.v4.rename_empty',
    'namespaces.v4.rename_save',
    'namespaces.v4.renamed',
    'namespace.v4.rename',
    'namespace.v4.display_name',
    'namespace.v4.rename_title',
    'namespace.v4.rename_label',
    'namespace.v4.rename_empty',
    'namespace.v4.rename_save',
    'namespace.v4.renamed',
  ];
  for (const lang of LANGS) {
    const entries = parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'), lang).entries;
    for (const key of keys) {
      const entry = entries.get(key);
      assert.ok(entry && typeof entry.value === 'string' && entry.value.trim().length > 0, `${lang} 缺 ${key}`);
    }
    for (const key of ['namespaces.v4.rename_title', 'namespaces.v4.renamed', 'namespace.v4.rename_title', 'namespace.v4.renamed']) {
      assert.match(entries.get(key).value, /\{name\}/, `${lang} 的 ${key} 必须带 {name} 占位符`);
    }
  }
});

test("#1128 namespace controller: 加载中改了 vars 走 stale 早退，保存按钮不能永久转圈", async () => {
  const run = await b2Page('namespace', '?name=default');
  const save = () => run.get('namespace-save');
  assert.equal(save().hasAttribute('aria-busy'), false, '首屏加载完就摘掉 aria-busy');
  let release = () => {};
  const held = new Promise(resolve => { release = resolve; });
  const realApi = run.A.api;
  run.A.api = async (url, opts) => {
    if (!opts && /\/v1\/namespaces\/default\/config$/.test(String(url))) await held;
    return realApi(url, opts);
  };
  run.get('namespace-reload').onclick();
  assert.equal(save().hasAttribute('aria-busy'), true, '重新加载期间保存按钮在转圈');
  const editor = run.get('namespace-yaml-editor');
  editor.value = editor.value + '\n';
  await editor.fire('input');
  release();
  await run.settle(); await run.settle();
  assert.equal(save().hasAttribute('aria-busy'), false, 'stale 早退（用户改了编辑框）也要摘掉 aria-busy');
  assert.equal(save().disabled, false, '按钮回到可点，而不是「可点但永远在转」');
});

test("F2b2 task controller: diagnostics mask env, actual previous logs/emission paging/actions/A1 path safety", async () => {
  const waiting = await b2Page('task', '?namespace=default&id=tsk_mock_5', ({ Mock }) => {
    Mock.state.tasks.find(t => t.name === 'tsk_mock_5').envDiagnostics = [{ name: 'TOKEN', source: 'passthrough', value: 'never-print-value' }];
  });
  assert.match(b2Text(waiting.get('task-facts')), /retry_backoff/);
  assert.match(b2Text(waiting.get('task-env')), /TOKEN/);
  assert.equal(b2Text(waiting.get('msg-content')).includes('never-print-value'), false);
  waiting.get('logs-previous').value = 'true';
  await waiting.get('logs-previous').fire('change'); await waiting.settle();
  assert.match(b2Text(waiting.get('logs-output')), /infra_transient/);
  assert.match(b2Text(waiting.get('logs-status')), /task.v4.truncated/);
  await waiting.get('task-cancel').fire('click'); await waiting.settle();
  assert.equal(waiting.get('task-phase').getAttribute('data-phase'), 'cancelled');
  assert.equal(waiting.get('task-abandon').disabled, true);
  const running = await b2Page('task', '?namespace=default&id=tsk_mock_6');
  await running.get('task-abandon').fire('click'); await running.settle();
  assert.equal(running.get('task-phase').getAttribute('data-phase'), 'abandoned');
  const emitted = await b2Page('task', '?namespace=default&id=tsk_mock_2', ({ Mock }) => {
    Mock.state.tasks.find(t => t.name === 'tsk_mock_2').result.artifacts.push({ path: '../private', sha256: 'b'.repeat(64) });
  });
  const emissionRequests = emitted.calls.filter(c => /\/emissions(\?|$)/.test(String(c.url)));
  assert.match(emissionRequests.at(-1).url, /[?&]limit=20(&|$)/);
  assert.equal(emitted.get('emissions-list').children.length, 3);
  assert.equal(emitted.get('emissions-more').disabled, true);
  const links = b2Find(emitted.get('task-result'), n => n.tagName === 'A');
  assert.equal(links.length, 1, 'invalid path is display-only and cannot produce a link');
  assert.match(links[0].getAttribute('href'), /^\/v1\/namespaces\/default\/tasks\/tsk_mock_2\/artifacts\/[a-f0-9]{64}$/);
  const expired = await b2Page('task', '?namespace=default&id=tsk_mock_4');
  const expiredLink = b2Find(expired.get('task-result'), n => n.tagName === 'A')[0];
  await expiredLink.fire('click'); await expired.settle();
  assert.match(b2Text(expired.get('task-result')), /task.v4.artifact_expired/);
});

test('#1282 task/trace: protocol labels and codes render in human language with local times and pending diagnosis', async () => {
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const fieldNode = (root, name) => b2Find(root, n => n.getAttribute && n.getAttribute('data-field') === name);
  const failed = await b2Page('task', '?namespace=default&id=tsk_mock_4', ({ Mock, sandbox }) => {
    sandbox.AnotifyI18n = { ...dict };
    Mock.state.tasks.find(t => t.name === 'tsk_mock_4').attempts[0].reclaimReason = 'result';
  });
  const failedFacts = failed.get('task-facts');
  const resultReason = fieldNode(failed.get('task-result'), 'result.error.reason')[0];
  assert.ok(resultReason, 'result.error.reason must be a structured field');
  assert.ok(b2Text(resultReason).includes(dict['code.task_reason.max_attempts_exceeded']));
  assert.equal(b2Text(resultReason).includes('max_attempts_exceeded'), false);
  const unsetWaiting = fieldNode(failedFacts, 'waitingReason')[0];
  assert.ok(unsetWaiting, 'unset waitingReason keeps its field hook');
  assert.equal(b2Text(unsetWaiting), dict['task.v4.waiting_reason_label']);
  assert.equal(unsetWaiting.getAttribute('title'), 'waitingReason');
  const attempt = b2Find(failed.get('task-attempts-slot'), n => n.getAttribute && n.getAttribute('data-attempt') === '1')[0];
  assert.ok(attempt, 'attempt 1 row must exist');
  assert.ok(b2Text(attempt).includes(dict['task.v4.elapsed_ms'].replace('{ms}', '8000')));
  const reclaim = fieldNode(attempt, 'attempt.reclaimReason')[0];
  assert.ok(reclaim && b2Text(reclaim).includes(dict['code.reclaim_reason.result']));
  assert.equal(b2Text(reclaim).includes('result'), false);
  const attemptTimes = b2Find(attempt, n => n.tagName === 'TIME');
  assert.equal(attemptTimes.length, 2, 'attempt start/finish render as time elements');
  for (const node of attemptTimes) {
    assert.match(node.textContent, /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/);
    assert.match(node.getAttribute('datetime'), /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$/);
  }
  const logsForm = failed.get('logs-form');
  assert.ok(b2Text(logsForm).includes(dict['task.v4.logs_tail_label']));
  assert.ok(b2Text(logsForm).includes(dict['task.v4.logs_since_label']));
  assert.equal(b2Text(logsForm).includes('tailLines'), false);
  assert.equal(b2Text(logsForm).includes('sinceSeconds'), false);

  const pending = await b2Page('task', '?namespace=default&id=tsk_mock_5', ({ sandbox }) => {
    sandbox.AnotifyI18n = { ...dict };
  });
  const diag = pending.get('task-pending-diagnosis');
  assert.ok(diag, 'pending task with waitingReason must still show diagnosis');
  assert.ok(b2Text(diag).includes(dict['task.v4.waiting_reason.retry_backoff']));
  assert.ok(b2Text(diag).includes('retry_backoff'));
  assert.ok(b2Text(diag).includes(dict['task.v4.pending_waiting_hint']));
  const diagLink = b2Find(diag, n => n.tagName === 'A')[0];
  assert.equal(diagLink.getAttribute('href'), '#task-logs');
  assert.equal(b2Text(diagLink), dict['task.v4.pending_next_logs']);
  const diagNext = fieldNode(diag, 'nextAttemptAt')[0];
  assert.ok(diagNext && b2Find(diagNext, n => n.tagName === 'TIME').length === 1);
  const pendingFacts = pending.get('task-facts');
  const waiting = fieldNode(pendingFacts, 'waitingReason')[0];
  assert.ok(waiting && b2Text(waiting).includes(dict['task.v4.waiting_reason.retry_backoff']));
  assert.ok(b2Text(waiting).includes('retry_backoff'));
  const nextAttempt = fieldNode(pendingFacts, 'nextAttemptAt')[0];
  assert.ok(nextAttempt && b2Find(nextAttempt, n => n.tagName === 'TIME').length === 1);
  assert.equal(b2Text(nextAttempt).includes('T'), false);
  const parent = fieldNode(pendingFacts, 'parentTaskId')[0];
  assert.ok(parent && b2Text(parent).includes(dict['task.v4.parent_task_label']));
  assert.equal(b2Text(parent).includes('parentTaskId'), false);
  const parentLink = b2Find(parent, n => n.tagName === 'A')[0];
  assert.equal(parentLink.getAttribute('href'), 'task.html?namespace=default&id=tsk_mock_2');

  const slotPending = await b2Page('task', '?namespace=default&id=tsk_mock_7', ({ sandbox }) => {
    sandbox.AnotifyI18n = { ...dict };
  });
  const slotDiag = slotPending.get('task-pending-diagnosis');
  assert.ok(slotDiag && b2Text(slotDiag).includes(dict['task.v4.waiting_reason.waiting_for_slot']));
  assert.equal(b2Find(slotDiag, n => n.tagName === 'A')[0].getAttribute('href'), 'nodes.html');

  const plainPending = await b2Page('task', '?namespace=default&id=tsk_mock_7', ({ Mock, sandbox }) => {
    sandbox.AnotifyI18n = { ...dict };
    const task = Mock.state.tasks.find(t => t.name === 'tsk_mock_7');
    task.waitingReason = null;
    task.attempt = 0;
  });
  const plainDiag = plainPending.get('task-pending-diagnosis');
  assert.equal(b2Text(plainPending.get('task-pending-title')), dict['task.v4.pending_title']);
  assert.ok(b2Find(plainDiag, n => n.tagName === 'A')[0].getAttribute('href').startsWith('capability.html?namespace=default&name=notify'));

  const trace = await b2Page('trace', '?namespace=default&traceUID=trace_mock_t1', ({ sandbox }) => {
    sandbox.AnotifyI18n = { ...dict };
  });
  const row = b2Find(trace.get('trace-tasks'), n => n.getAttribute && n.getAttribute('data-task') === 'tsk_mock_5')[0];
  assert.ok(row, 'trace task row must exist');
  assert.ok(b2Text(row).includes(dict['task.v4.waiting_reason.retry_backoff']));
  assert.equal(b2Text(row).includes('retry_backoff'), false);
  assert.equal(b2Text(row).includes('parentTaskId:'), false);
  assert.equal(b2Text(row).includes('nextAttemptAt:'), false);
  const rowParent = fieldNode(row, 'parentTaskId')[0];
  assert.ok(rowParent && b2Text(rowParent).includes(dict['task.v4.parent_task_label']));
  assert.equal(b2Find(rowParent, n => n.tagName === 'A')[0].getAttribute('href'), 'task.html?namespace=default&id=tsk_mock_2');
  const rowNext = fieldNode(row, 'nextAttemptAt')[0];
  assert.ok(rowNext && b2Find(rowNext, n => n.tagName === 'TIME').length === 1);
  assert.equal(b2Text(rowNext).includes('T'), false);
});

test('#1283 task logs/emissions: human labels, distinct reload, aligned tail default, 20 per emissions page', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const run = await b2Page('task', '?namespace=default&id=tsk_mock_2', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const form = run.get('logs-form');
  const labels = b2Find(form, n => n.tagName === 'LABEL').map(n => b2Text(n));
  assert.ok(labels.some(text => text.includes('最后 N 行（0–5000）')), 'tail label must explain range: ' + labels.join(' | '));
  assert.ok(labels.some(text => text.includes('最近 N 秒（空=全部）')), 'since label must explain unit/empty: ' + labels.join(' | '));
  assert.equal(labels.some(text => /tailLines|sinceSeconds/.test(text)), false, 'labels must not expose raw query names: ' + labels.join(' | '));
  const submit = b2Find(form, n => n.tagName === 'BUTTON' && n.getAttribute('type') === 'submit')[0];
  assert.ok(submit, 'logs form still has a submit button');
  assert.equal(b2Text(submit).trim(), '重新读取日志');
  assert.notEqual(b2Text(submit).trim(), zh()['events.v4.refresh'], 'log refresh must not share the page refresh label');
  assert.equal(run.get('logs-tail').value, '200');
  assert.equal(run.get('logs-tail').getAttribute('max'), '5000');
  assert.equal(run.get('logs-since').value, '');
  const manual = run.calls.filter(c => /\/logs(\?|$)/.test(String(c.url))).at(-1);
  assert.match(manual.url, /[?&]tailLines=200(&|$)/, 'manual first read must use the aligned tail default');
  assert.equal(/tailLines=100/.test(manual.url), false);

  const live = await b2Page('task', '?namespace=default&id=tsk_mock_6', (setup) => { stubEventSource(setup); });
  assert.match(live.sources.at(-1).url, /[?&]tailLines=200(&|$)/, 'live follow first frame must use the same tail default');

  const emitted = await b2Page('task', '?namespace=default&id=tsk_mock_2', ({ Mock }) => {
    for (let i = 0; i < 19; i += 1) {
      Mock.state.emissions.push({
        ns: 'default', task: 'tsk_mock_2', eventId: 'evt_mock_page_' + i, to: 'run-tests', version: 3,
        taskId: 'tsk_mock_page_' + i, id: 'page-' + i, pruned: null, fields: ['suite'], at: '2026-11-24T22:' + String(i).padStart(2, '0') + ':00Z',
      });
    }
  });
  const firstEmissions = emitted.calls.filter(c => /\/emissions(\?|$)/.test(String(c.url))).at(-1);
  assert.match(firstEmissions.url, /[?&]limit=20(&|$)/, 'emissions first page asks for 20, not the old limit=2');
  assert.equal(emitted.get('emissions-list').children.length, 20, '22 total facts => first page shows 20');
  assert.equal(emitted.get('emissions-more').disabled, false, 'continuation enables load more');
  await emitted.get('emissions-more').fire('click'); await emitted.settle();
  assert.equal(emitted.get('emissions-list').children.length, 22, 'load more appends the next 20-size page');
  assert.match(emitted.calls.at(-1).url, /[?&]continue=/);
  assert.match(emitted.calls.at(-1).url, /[?&]limit=20(&|$)/);
  assert.equal(emitted.get('emissions-more').disabled, true, 'no continuation disables load more');

  for (const lang of LANGS) {
    const entries = parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'), lang).entries;
    for (const key of ['task.v4.logs_tail_label', 'task.v4.logs_since_label', 'task.v4.logs_reload']) {
      const entry = entries.get(key);
      assert.ok(entry && typeof entry.value === 'string' && entry.value.trim().length > 0, `${lang} 缺 ${key}`);
    }
    assert.notEqual(entries.get('task.v4.logs_reload').value, entries.get('events.v4.refresh').value, `${lang} 的日志刷新文案不得与页头刷新同名`);
  }
});

test('#862 message rerun dialog really shows the declared resume policy (no hidden class/attribute mixup)', async () => {
  const run = await b2Page('task', '?namespace=default&id=tsk_mock_5', (page) => {
    const { Mock } = page;
    const task = Mock.state.tasks.find(t => t.name === 'tsk_mock_5');
    task.phase = 'failed';
    const cap = Mock.state.capabilities.find(c => c.ns === 'default' && c.name === 'run-tests');
    cap.spec.lifecycle = Object.assign({}, cap.spec.lifecycle, {
      resume: {
        when: ['script_failed'],
        mode: 'rerun',
        maxRounds: 2,
        preCheck: [{ name: 'pr-still-open', run: 'gh pr view --json state' }],
      },
    });
    page.cap = cap;
  });
  await run.get('task-rerun').fire('click'); await run.settle();
  const box = run.get('rerun-resume');
  assert.equal(box.classList.contains('hidden'), false, '声明了 resume 时提示必须可见：hidden 属性摘掉不会解除 .hidden class 的 display:none');
  assert.match(b2Text(box), /script_failed/, '提示要写出哪些失败码会自动续');
  assert.match(b2Text(box), /2/, '提示要写出轮数');
  assert.match(b2Text(box), /pr-still-open/, '提示要写出续跑前置条件');
  await run.get('rerun-close').fire('click'); await run.settle();

  delete run.cap.spec.lifecycle.resume;
  await run.get('task-rerun').fire('click'); await run.settle();
  assert.equal(run.get('rerun-resume').classList.contains('hidden'), true, '没声明 resume 时提示必须真的藏起来');
  assert.equal(b2Text(run.get('rerun-resume')).trim(), '', '没声明 resume 时不能残留上一次的提示');
});

test('#586 task logs render real plain-text lines (stderr kept, no JSON quoting) and a never-run task asks for no logs', async () => {
  const run = await b2Page('task', '?namespace=default&id=tsk_mock_2', ({ Mock }) => {
    Mock.state.taskLogs.find(l => l.task === 'tsk_mock_2').lines = [
      { sequence: 1, stream: 'stdout', text: 'checking PR #99 of acme/api', at: '2026-11-24T22:45:58.254702693Z' },
      { sequence: 2, stream: 'stderr', text: 'lint failed: 3 errors in src/main.go', at: '2026-11-24T22:45:58.256989324Z' },
    ];
  });
  const pre = b2Find(run.get('task-logs'), n => n.tagName === 'PRE')[0];
  assert.ok(pre, 'logs render in their own <pre>');
  assert.match(String(pre.className), /(^| )log-body( |$)/, 'plain-text log body, not the JSON component');
  const rows = b2Find(pre, n => /(^| )log-line( |$)/.test(String(n.className)));
  assert.equal(rows.length, 2, 'one span per log line');
  const text = rows.map(row => b2Text(row)).join('');
  assert.equal(text.trimStart().startsWith('"'), false, 'no JSON quote wrapper: ' + text);
  assert.equal(text.includes('\\n'), false, 'newlines are real, not the literal \\n');
  assert.equal((text.match(/\n/g) || []).length, 2, 'every rendered line keeps a real newline');
  assert.ok(text.indexOf('lint failed: 3 errors in src/main.go') > text.indexOf('checking PR #99 of acme/api'), 'stderr line stays last and visible: ' + text);
  assert.equal(String(rows[0].className).includes('is-stderr'), false);
  assert.equal(String(rows[1].className).includes('is-stderr'), true, 'stderr rows are marked for the failure colour');
  assert.match(text, /22:45:58\.254/, 'timestamps shrink to HH:MM:SS.mmm');
  const seqs = b2Find(pre, n => /(^| )log-seq( |$)/.test(String(n.className))).map(node => b2Text(node).trim());
  assert.deepEqual(seqs, ['1', '2'], 'sequence numbers stay visible (the only evidence of gaps after tail/since trims)');
  const clips = [];
  run.sandbox.navigator.clipboard.writeText = async value => { clips.push(value); };
  const copy = b2Find(run.get('task-logs'), n => n.tagName === 'BUTTON' && String(n.className).includes('copy-btn'))[0];
  assert.ok(copy, 'the log block still has its copy button');
  await copy.fire('click');
  assert.equal(clips.length, 1);
  assert.equal(clips[0].includes('\\n'), false, 'copy is not an escaped JSON string: ' + clips[0]);
  assert.equal(clips[0].split('\n').length, 2, 'copy is two real lines: ' + clips[0]);
  assert.match(clips[0].split('\n')[1], /\[stderr\] lint failed: 3 errors in src\/main\.go/);
  assert.match(clips[0].split('\n')[0], /^1 2026-11-24T22:45:58\.254702693Z \[stdout\] checking PR #99 of acme\/api$/, 'copy keeps sequence + full ISO (the display may shorten, the pasted text must not): ' + clips[0]);

  const never = await b2Page('task', '?namespace=default&id=tsk_mock_5', ({ Mock }) => {
    const task = Mock.state.tasks.find(x => x.name === 'tsk_mock_5');
    task.attempt = 0; task.startedAt = null; task.phase = 'pending';
  });
  assert.equal(never.calls.filter(c => String(c.url).includes('/logs')).length, 0, 'a task that never ran must not ask for logs at all');
  const empty = b2Text(never.get('logs-output'));
  assert.match(empty, /任务还没开始执行/);
  assert.equal(/内容已过期|载入失败/.test(empty), false, 'never-ran is not "expired": ' + empty);
  assert.equal(b2Text(never.get('logs-status')).trim(), '');
});

test('#586 task logs: 410 is not always "expired" — finished says the archive is gone, running says there is none yet', async () => {
  const expired = await b2Page('task', '?namespace=default&id=tsk_mock_3');
  assert.equal(expired.calls.filter(c => String(c.url).includes('/logs')).length, 1, 'a finished task without an archive still asks once');
  const expiredText = b2Text(expired.get('logs-output'));
  assert.match(expiredText, /日志档案已不可用/);
  assert.match(expiredText, /7 天/, 'the pinned version keeps logs 604800s = 7 days: ' + expiredText);
  assert.equal(/内容已过期|载入失败/.test(expiredText), false, 'the bare 410 mapping must not win: ' + expiredText);

  const unknownTtl = await b2Page('task', '?namespace=default&id=tsk_mock_3', ({ Mock }) => {
    Mock.state.capabilities.find(c => c.name === 'lint-fix' && c.version === 1).spec.lifecycle.resultTtlSec = 3600;
  });
  const unknownText = b2Text(unknownTtl.get('logs-output'));
  assert.match(unknownText, /日志档案已不可用/);
  assert.equal(/\d+(\.\d+)? 天/.test(unknownText), false, 'no day count when the pinned version does not carry one: ' + unknownText);

  const running = await b2Page('task', '?namespace=default&id=tsk_mock_6');
  const runningText = b2Text(running.get('logs-output'));
  assert.match(runningText, /这次执行还没有日志档案/);
  assert.equal(/已过保留期|档案已不可用|内容已过期/.test(runningText), false, 'a running task has no archive yet, it is not expired: ' + runningText);
});

test('#586 task logs: an ended-but-never-run task is not "still waiting", and a day change stays visible', async () => {
  const closed = await b2Page('task', '?namespace=default&id=tsk_mock_3', ({ Mock }) => {
    const task = Mock.state.tasks.find(x => x.name === 'tsk_mock_3');
    task.attempt = 0; task.startedAt = null; task.phase = 'failed'; task.finishedAt = '2026-11-24T22:50:00Z';
  });
  assert.equal(closed.calls.filter(c => String(c.url).includes('/logs')).length, 0, 'never ran = nothing to archive, so no /logs request');
  const closedText = b2Text(closed.get('logs-output'));
  assert.match(closedText, /任务已结束，且从未执行/);
  assert.equal(/还没开始执行|正在等待/.test(closedText), false, 'an ended task is not waiting for anything: ' + closedText);

  const rollover = await b2Page('task', '?namespace=default&id=tsk_mock_2', ({ Mock }) => {
    Mock.state.taskLogs.find(l => l.task === 'tsk_mock_2').lines = [
      { sequence: 1, stream: 'stdout', text: 'before midnight', at: '2026-11-24T23:59:59.500Z' },
      { sequence: 2, stream: 'stdout', text: 'after midnight', at: '2026-11-25T00:00:01.250Z' },
    ];
  });
  const rows = b2Find(rollover.get('task-logs'), n => /(^| )log-line( |$)/.test(String(n.className)));
  assert.equal(rows.length, 2);
  assert.match(b2Text(rows[0]), /23:59:59\.500/);
  assert.equal(/11-24/.test(b2Text(rows[0])), false, 'first line: no date prefix needed');
  assert.match(b2Text(rows[1]), /11-25 00:00:01\.250/, 'day change is visible, so midnight cannot look like a reversed order');
});

test('#1257 task logs: 点「看这次日志」把状态/选择器切到该尝试，滚进视口并高亮', async () => {
  const dict = {
    'trace.attempt_n': 'Attempt {n}',
    'task.v4.complete': 'complete',
    'task.v4.truncated': 'truncated',
    'task.v4.logs_expired': 'logs expired',
    'task.v4.logs_expired_gone': 'archive gone',
    'task.v4.logs_follow_other': 'only the current attempt can be followed',
  };
  const run = await b2Page('task', '?namespace=default&id=tsk_mock_4', ({ Mock, sandbox }) => {
    sandbox.AnotifyI18n = { ...dict };
    Mock.state.taskLogs.push({ task: 'tsk_mock_4', attempt: 1, truncated: false, lines: [
      { sequence: 1, stream: 'stdout', text: 'attempt 1: first try', at: '2026-11-24T22:45:00Z' },
    ] });
  });
  assert.match(b2Text(run.get('logs-output')), /attempt 3: max_attempts_exceeded/);
  assert.match(b2Text(run.get('logs-status')), /Attempt 3/);
  const logs = run.get('task-logs');
  const scrolls = [];
  logs.scrollIntoView = opts => { scrolls.push(opts); };
  const row = b2Find(run.get('task-attempts-slot'), n => n.getAttribute && n.getAttribute('data-attempt') === '1')[0];
  assert.ok(row, 'attempt 1 row is listed');
  const button = b2Find(row, n => n.tagName === 'BUTTON')[0];
  assert.ok(button, 'attempt row has the logs button');
  const logCalls = () => run.calls.filter(c => /\/logs\?/.test(String(c.url)));
  await button.fire('click');
  await run.settle();
  assert.match(String(logCalls().at(-1).url), /[?&]attempt=1(&|$)/);
  assert.match(b2Text(run.get('logs-output')), /attempt 1: first try/);
  assert.equal(b2Text(run.get('logs-output')).includes('attempt 3: max_attempts_exceeded'), false);
  assert.match(b2Text(run.get('logs-status')), /Attempt 1/);
  assert.match(b2Text(run.get('logs-status')), /complete/);
  const select = run.get('logs-previous');
  assert.equal(select.value, 'attempt:1');
  const option = b2Find(select, n => n.tagName === 'OPTION' && n.value === 'attempt:1')[0];
  assert.ok(option, 'selector gains an explicit option for the clicked attempt');
  assert.match(b2Text(option), /Attempt 1/);
  assert.equal(scrolls.length, 1);
  assert.equal(scrolls[0].behavior, 'smooth');
  assert.equal(scrolls[0].block, 'start');
  assert.equal(logs.classList.contains('task-logs-flash'), true);

  await button.fire('click');
  await run.settle();
  assert.equal(scrolls.length, 2, 'clicking the attempt already on screen still scrolls and highlights');
  assert.equal(logs.classList.contains('task-logs-flash'), true);
  assert.match(b2Text(run.get('logs-output')), /attempt 1: first try/);

  select.value = 'attempt:2';
  await select.fire('change');
  await run.settle();
  assert.match(String(logCalls().at(-1).url), /[?&]attempt=2(&|$)/);
  assert.match(b2Text(run.get('logs-output')), /attempt 2: script_failed/);
  assert.match(b2Text(run.get('logs-status')), /Attempt 2/);
  assert.equal(select.value, 'attempt:2');

  const missing = await b2Page('task', '?namespace=default&id=tsk_mock_4', (setup) => {
    setup.sandbox.AnotifyI18n = { ...dict };
  });
  const missingLogs = missing.get('task-logs');
  const missingScrolls = [];
  missingLogs.scrollIntoView = opts => { missingScrolls.push(opts); };
  const missingRow = b2Find(missing.get('task-attempts-slot'), n => n.getAttribute && n.getAttribute('data-attempt') === '1')[0];
  await b2Find(missingRow, n => n.tagName === 'BUTTON')[0].fire('click');
  await missing.settle();
  assert.match(b2Text(missing.get('logs-output')), /logs expired/);
  assert.match(b2Text(missing.get('logs-status')), /Attempt 1/);
  assert.equal(missing.get('logs-previous').value, 'attempt:1');
  assert.equal(missingScrolls.length, 1);
  assert.equal(missingLogs.classList.contains('task-logs-flash'), true);

  const live = await b2Page('task', '?namespace=default&id=tsk_mock_5', (setup) => {
    stubEventSource(setup);
    setup.sandbox.AnotifyI18n = { ...dict };
  });
  assert.ok(live.sources.some(source => !source.closed), 'an active task auto-follows the current attempt');
  const liveRow = b2Find(live.get('task-attempts-slot'), n => n.getAttribute && n.getAttribute('data-attempt') === '1')[0];
  await b2Find(liveRow, n => n.tagName === 'BUTTON')[0].fire('click');
  await live.settle();
  const follow = live.get('logs-follow');
  assert.equal(follow.disabled, true, 'a non-current attempt cannot be followed');
  assert.match(String(follow.getAttribute('title')), /only the current attempt/);
  assert.equal(live.sources.filter(source => !source.closed).length, 0, 'the old stream is closed when inspecting another attempt');
});

test("F2b2 trace/index controllers: actual namespace Trace graph and task deep links, stats only", async () => {
  const trace = await b2Page('trace', '?namespace=default&traceUID=trace_mock_t1');
  assert.equal(trace.calls.filter(c => c.url.includes('/traces/')).length, 1);
  const traceIds = assertBaseGraph(trace.get('trace-graph')._mountSpec, 'trace');
  assert.equal(trace.get('trace-tasks').children.length, 7, 'three attempts still one logical task');
  assert.match(b2Text(trace.get('trace-pruned')), /param_schema/);
  const links = b2Find(trace.get('trace-tasks'), n => n.tagName === 'A');
  assert.ok(links.every(n => n.getAttribute('href').includes('namespace=default&id=tsk_mock_')));
  const index = await b2Page('index', '?namespace=default');
  assert.equal(index.get('kpi-total').textContent, '4');
  // V4-D7：设备 / 送达率两张 KPI 卡已删，首页不再有这两个 id。
  // get() 会按需造节点，查注册表才知道它到底在不在。
  assert.equal(index.nodes.has('kpi-devices'), false);
  assert.equal(index.nodes.has('kpi-rate'), false);
  assert.equal(index.calls.some(c => /^\/v1\/tasks/.test(c.url)), false);
  assertBaseGraph(index.get('flow-host')._mountSpec, 'index flow');
});

/* ------------------------------------------------------------------ *
 * TRACE-STARTUP：Trace 首屏依赖规则（真实现场 final-28bbef29 UI shots-trace）
 *
 * 现场：同 document 里 Trace GET 200 / 7 tasks，132.4ms 解析返回，138ms 抛
 * `TypeError: Cannot read properties of undefined (reading 'taskChain')`；
 * DOMContentLoaded 152.5ms 才到。图库是 defer（base.html graph-libs 槽位），
 * defer 脚本在解析完成后、DOMContentLoaded 之前执行；解析期的内联脚本先跑，
 * 所以「Trace 响应比 defer 图库快」时页面会去读还不存在的 window.AnotifyGraphs。
 *
 * 下面的沙箱只为这一条启动依赖规则服务（不改 b2Page）：readyState 与
 * DOMContentLoaded 的时序由测试精确控制，图库在“defer 脚本执行”那一刻才注入。
 * ------------------------------------------------------------------ */
function traceStartup(options = {}) {
  const run = loadMock({
    graphs: false,
    pathname: options.pathname || '/index.html',
    search: options.search || '?namespace=default&traceUID=trace_mock_t1',
  });
  const nodes = new Map();
  const replacements = []; // #582：vm 沙箱没有 history（真浏览器有），记下真实写入并同步 location.search —— 断言看「改写成什么」
  run.sandbox.history = {
    replaceState(_, __, url) {
      replacements.push(String(url));
      run.sandbox.location.search = new URL(String(url), 'http://localhost').search;
    },
  };
  function element(tag) {
    const node = fakeNode(tag);
    const listeners = new Map();
    const set = node.setAttribute;
    node.setAttribute = (key, value) => {
      set(key, value);
      if (key === 'id') nodes.set(String(value), node);
    };
    node.addEventListener = (type, callback) => {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(callback);
    };
    node.fire = async (type, event = {}) => {
      for (const callback of listeners.get(type) || []) await callback({ preventDefault() {}, ...event });
    };
    return node;
  }
  run.sandbox.document.createElement = element;
  run.sandbox.document.createElementNS = (_, tag) => element(tag);
  run.sandbox.document.createDocumentFragment = () => element('fragment');
  run.sandbox.document.getElementById = id => {
    if (!nodes.has(id)) {
      const node = element('div');
      node.setAttribute('id', id);
    }
    return nodes.get(id);
  };
  run.sandbox.URLSearchParams = URLSearchParams;
  run.sandbox.URL = URL;
  run.sandbox.AnotifyI18n = {};
  run.A.mountLayout = () => {};
  run.A.mountPullRefresh = () => {};
  const state = { readyState: options.readyState || 'loading' };
  Object.defineProperty(run.sandbox.document, 'readyState', { configurable: true, get: () => state.readyState });
  // 只收集 DOMContentLoaded；真实浏览器里 defer 图库恰好在它之前执行完。
  const domReady = [];
  run.sandbox.document.addEventListener = (type, callback, opts) => {
    if (type === 'DOMContentLoaded') domReady.push({ callback, once: !!(opts && opts.once) });
  };
  const calls = [];
  const api = run.A.api;
  run.A.api = async (url, apiOpts) => {
    calls.push({ url });
    return api(url, apiOpts);
  };
  const loadGraphs = () => {
    // 与 b2Page / loadMock({graphs:true}) 同一套 FlowGraph 桩：只记录装配后的 spec。
    vm.runInContext(
      `window.FlowGraph = { mount: function (host, spec) {
        host._mountSpec = spec;
        return { fit: function () {}, replay: function () {}, _debug: {
          animated: function () { return false; },
          attemptRows: function (cap) {
            const n = (spec.nodes || []).find(function (x) { return x.id === cap || x.cap === cap; });
            return n && n.attemptRows ? n.attemptRows : [];
          }
        } };
      } };`,
      run.ctx,
    );
    vm.runInContext(GRAPHS_SRC, run.ctx, { filename: 'web/graphs.js' });
  };
  if (options.graphs) loadGraphs();
  const source = readFileSync(path.join(ROOT, 'web-src/pages/trace.html'), 'utf8');
  for (const script of source.matchAll(/<script>([\s\S]*?)<\/script>/g)) {
    vm.runInContext(script[1], run.ctx, { filename: 'trace.html.inline.js' });
  }
  const settle = async () => { for (let i = 0; i < 8; i++) await new Promise(setImmediate); };
  const fireDomReady = async () => {
    state.readyState = 'interactive';
    const pending = domReady.splice(0);
    for (const { callback } of pending) await callback();
    state.readyState = 'complete';
  };
  const traceCalls = () => calls.filter(c => c.url.includes('/traces/')).length;
  return { ...run, nodes, calls, state, domReady, replacements, settle, fireDomReady, loadGraphs, traceCalls, get: id => run.sandbox.document.getElementById(id) };
}

test("TRACE-STARTUP barrier: first render waits for the deferred graph library instead of reading taskChain too early", async () => {
  const run = traceStartup({ readyState: 'loading' });
  await run.settle();
  // 解析期 Trace GET 已返回 7 tasks：真实现场的竞态窗口已建立。
  assert.equal(run.traceCalls(), 1, 'trace GET already returned while the deferred graph library is still pending');
  assert.equal(run.get('trace-tasks').children.length, 0, 'no section may be rendered before the deferred graph library ran');
  assert.equal(run.get('trace-content').getAttribute('aria-busy'), 'true', 'load stays busy while the startup barrier waits');
  assert.equal(
    b2Text(run.get('trace-error')), '',
    'no error may be shown while the deferred graph library is still pending (original code rendered too early: ' + b2Text(run.get('trace-error')) + ')',
  );
  // defer 图库执行（= 浏览器里 DOMContentLoaded 之前的时刻），随后才触发 DOMContentLoaded。
  run.loadGraphs();
  assert.equal(typeof run.sandbox.AnotifyGraphs.taskChain, 'function');
  assert.equal(run.get('trace-tasks').children.length, 0, 'injecting the library alone must not render anything');
  await run.fireDomReady();
  await run.settle();
  assert.equal(run.traceCalls(), 1, 'the barrier is not another Trace request');
  assert.equal(run.get('trace-tasks').children.length, 7, 'three attempts still one logical task');
  const spec = run.get('trace-graph')._mountSpec;
  assertBaseGraph(spec, 'the real graphs.js taskChain spec is mounted');
  assert.equal(b2Text(run.get('trace-error')), '', 'no error after the dependency arrived');
  spec.onNodeClick({ id: spec.nodes.map(n => n.id).find(id => id !== '__trigger__') });
  assert.match(String(run.sandbox.location.href), /^task\.html\?namespace=default&id=tsk_mock_\d+$/, 'canonical task node link still navigates');
});

test("TRACE-STARTUP failure: missing graph library is a visible real error with no fake rows, and the original retry recovers once the script is available", async () => {
  const run = traceStartup({ readyState: 'loading' });
  await run.settle();
  await run.fireDomReady();
  await run.settle();
  // 图库真缺失：DOMContentLoaded 之后必须明确失败，不能静默删图/假成功。
  assert.match(b2Text(run.get('trace-error')), /trace\.nolib/, 'explicit dependency error is shown');
  assert.equal(run.get('trace-content').children.length, 0, 'no fabricated sections or rows');
  assert.equal(run.traceCalls(), 1);
  const retry = b2Find(run.get('trace-error'), n => n.tagName === 'BUTTON')[0];
  assert.ok(retry, 'the original loadErrorNode retry stays available');
  // 脚本后来恢复可用：真实点击原 retry，必须重新取 API 并画出真图。
  run.loadGraphs();
  await retry.fire('click');
  await run.settle();
  assert.equal(run.traceCalls(), 2, 'retry really issues a fresh Trace GET');
  assert.equal(run.get('trace-tasks').children.length, 7);
  assertBaseGraph(run.get('trace-graph')._mountSpec, 'retry draws the real taskChain graph');
  assert.equal(b2Text(run.get('trace-error')), '', 'error clears after a successful retry');
  // interactive 不天然保证 defer 完成：既不能错过事件、也不能挂死。
  const interactive = traceStartup({ readyState: 'interactive' });
  await interactive.settle();
  assert.match(b2Text(interactive.get('trace-error')), /trace\.nolib/, 'interactive page fails explicitly instead of waiting for an already-fired event');
  assert.equal(interactive.traceCalls(), 1);
  interactive.loadGraphs();
  const interactiveRetry = b2Find(interactive.get('trace-error'), n => n.tagName === 'BUTTON')[0];
  await interactiveRetry.fire('click');
  await interactive.settle();
  assert.equal(interactive.get('trace-tasks').children.length, 7, 'interactive retry succeeds without any DOMContentLoaded');
});

test("TRACE-STARTUP loaded path: already interactive/complete documents render with the graph and never wait on an event", async () => {
  for (const readyState of ['interactive', 'complete']) {
    const run = traceStartup({ graphs: true, readyState });
    await run.settle();
    assert.equal(run.domReady.length, 0, readyState + ': the startup barrier must not register a DOMContentLoaded listener');
    assert.equal(run.get('trace-tasks').children.length, 7, readyState + ': normal loaded page renders immediately');
    assertBaseGraph(run.get('trace-graph')._mountSpec, readyState + ': real graph spec mounted');
    assert.equal(b2Text(run.get('trace-error')), '', readyState + ': no error on the normal path');
    assert.equal(run.traceCalls(), 1);
  }
});

test("TRACE missing-id (#582): the empty state names the parameter and the prefix the page actually reads", async () => {
  const run = traceStartup({ graphs: true, pathname: '/trace.html', search: '?namespace=default' });
  await run.settle();
  await run.fireDomReady();
  await run.settle();
  assert.equal(run.traceCalls(), 0, 'no id means no Trace GET');
  assert.deepEqual(run.replacements, [], 'an id-less link has nothing to normalize');
  const text = b2Text(run.get('trace-error'));
  assert.match(text, /\?traceUID=evt_…/, 'the hint names the real parameter and the real prefix: ' + text);
  assert.doesNotMatch(text, /traceId=|trace_xxx/, 'the hint must not teach a URL shape this page cannot open: ' + text);
});

test("TRACE alias (#582): ?traceId= opens the trace and the address is normalized to traceUID", async () => {
  const run = traceStartup({ // 场景：从 API 文档 / CLI 回执拿到 traceId，手动拼 ?traceId=…（页面实际只读 traceUID）
    graphs: true, pathname: '/trace.html', search: '?namespace=default&traceId=trace_mock_t1',
  });
  await run.settle();
  await run.fireDomReady();
  await run.settle();
  assert.equal(run.traceCalls(), 1, 'the alias really drives the Trace GET');
  assert.equal(run.get('trace-tasks').children.length, 7, 'an ?traceId= link renders the trace instead of the missing-id state');
  assert.equal(b2Text(run.get('trace-error')), '', 'no missing-id empty state for the alias');
  assert.deepEqual(
    run.replacements,
    ['/trace.html?namespace=default&traceUID=trace_mock_t1'],
    'the address is rewritten to the canonical traceUID and keeps the other params',
  );
  assert.equal(run.sandbox.location.search, '?namespace=default&traceUID=trace_mock_t1');
  const canonical = traceStartup({ // 规范形（traceUID）不得再改写一次 —— 否则每次刷新都会 replaceState
    graphs: true, pathname: '/trace.html', search: '?namespace=default&traceUID=trace_mock_t1',
  });
  await canonical.settle();
  await canonical.fireDomReady();
  await canonical.settle();
  assert.deepEqual(canonical.replacements, [], 'the canonical form is left alone');
  assert.equal(canonical.get('trace-tasks').children.length, 7);
});

test("TRACE copy (#582): all four locales point at ?traceUID=evt_… and never at the unroutable ?traceId=trace_xxx", async () => {
  const { LANGS, parseLocale } = await import(path.join(ROOT, 'scripts', 'check-i18n-keys.mjs'));
  for (const lang of LANGS) {
    const file = path.join(ROOT, 'web-src/locales', lang + '.yaml');
    const { entries } = parseLocale(readFileSync(file, 'utf8'), file);
    const noId = entries.get('trace.no_id');
    const title = entries.get('trace.no_id_title');
    assert.ok(noId && title, lang + ': trace.no_id / trace.no_id_title must exist');
    assert.match(noId.value, /\?traceUID=evt_…/, lang + ': the hint must name traceUID with the real evt_ prefix: ' + noId.value);
    assert.doesNotMatch(noId.value, /traceId=|trace_xxx/, lang + ': the old hint taught a URL this page cannot open: ' + noId.value);
    assert.doesNotMatch(title.value, /traceId|trace_xxx/, lang + ': the title must not name the unroutable parameter: ' + title.value);
  }
});

test("SECURITY empty-state copy (#1127): four locales state the outcome and ux22's add matcher recognises every locale", async () => {
  const { LANGS, parseLocale } = await import(path.join(ROOT, 'scripts', 'check-i18n-keys.mjs'));
  const fixture = readFileSync(path.join(ROOT, 'scripts/e2e/fixtures/f3/f3-ui-cases.mjs'), 'utf8');
  const literal = /const addText = \/(.+?)\/i;/.exec(fixture);
  assert.ok(literal, 'ux22 declares the add-control text matcher as one addText literal');
  const addText = new RegExp(literal[1], 'i');
  for (const lang of LANGS) {
    const file = path.join(ROOT, 'web-src/locales', lang + '.yaml');
    const { entries } = parseLocale(readFileSync(file, 'utf8'), file);
    const copy = entries.get('security.empty_passkeys');
    assert.ok(copy, lang + ': security.empty_passkeys must exist');
    assert.doesNotMatch(copy.value, /页头|页面顶部|右上角|page header|top of the page|ページ上部|画面上部|cabecera|parte superior/i, lang + ': the empty state states the outcome instead of pointing at the page header: ' + copy.value);
    assert.match(copy.value, /Passkey/i, lang + ': the empty state names the action it leads to: ' + copy.value);
    const label = entries.get('passkeyenroll.local_button');
    assert.ok(label, lang + ': passkeyenroll.local_button must exist');
    assert.match(label.value, addText, lang + ': ux22 must recognise this locale’s add-on-this-device label (' + label.value + ')');
  }
});

test("TRACE-STARTUP native: delayed defer graph library, missing-script retry recovery and loaded page", { timeout: 55000 }, () => {
  let rejected, output;
  try {
    output = execFileSync(process.execPath, [path.join(ROOT, 'scripts/e2e/fixtures/f3/f3-trace-startup.mjs')], {
      cwd: ROOT, timeout: 52000, encoding: 'utf8', maxBuffer: 8 * 1024 * 1024, stdio: ['ignore', 'pipe', 'pipe'],
      env: { ...process.env, E2E_MOCK_ONLY: '1', F3_RUN_ID: 'trace-startup-native-' + globalThis.crypto.randomUUID(), F3_ATTEMPT_ID: '' },
    });
  } catch (error) { rejected = error; output = error.stdout; }
  console.log('TRACE-STARTUP NATIVE COMMAND_EXIT=' + (rejected?.status ?? 0));
  console.log(output || '');
  if (rejected) console.log(rejected.stderr);
  assert.equal(rejected, undefined, 'the native startup dependency cases must pass (see stderr/output above)');
  for (const id of ['trace-startup-delayed-graphs', 'trace-startup-missing-graphs', 'trace-startup-loaded-page', 'trace-startup-traceid-alias']) {
    assert.match(output, new RegExp('TRACE-STARTUP PASS ' + id));
  }
  assert.match(output, /TRACE-STARTUP OK /, 'the helper reports its own source epoch and runId');
});

test("PAGE-GUARD: no page template reads AnotifyGraphs directly or calls graphLib without arming the gate", async () => {
  const guard = await import(path.join(ROOT, 'scripts/check-graph-access.mjs'));
  for (const page of ['trace', 'index']) {
    const html = readFileSync(path.join(ROOT, 'web-src/pages/' + page + '.html'), 'utf8');
    const violations = guard.scanTemplate(page + '.html', html);
    assert.deepEqual(violations, [], page + ' must go through Anotify.graphLib() with expectGraphics() armed');
  }
});

test("F2b2 four-page/four-language keys and forbidden old UI guard complement behavior", () => {
  function keys(lang) {
    const source = readFileSync(path.join(ROOT, 'web-src/locales/' + lang + '.yaml'), 'utf8');
    const out = new Set();
    const stack = [];
    for (const line of source.split('\n')) {
      const match = /^(\s*)([A-Za-z0-9_-]+):(?:\s+(.*))?$/.exec(line);
      if (!match) continue;
      const depth = match[1].length;
      while (stack.length && stack.at(-1).depth >= depth) stack.pop();
      const key = [...stack.map(s => s.key), match[2]].join('.');
      if (match[3]) out.add(key); else stack.push({ key: match[2], depth });
    }
    return out;
  }
  const locales = ['zh-CN', 'en', 'ja', 'es'].map(keys);
  for (const prefix of ['events.v4.', 'trace.v4.', 'task.v4.']) {
    const expected = [...locales[0]].filter(k => k.startsWith(prefix)).sort();
    assert.ok(expected.length);
    for (const actual of locales) assert.deepEqual([...actual].filter(k => k.startsWith(prefix)).sort(), expected);
  }
  for (const page of ['index', 'events', 'trace', 'task']) {
    const source = readFileSync(path.join(ROOT, 'web-src/pages/' + page + '.html'), 'utf8');
    assert.doesNotMatch(source, /nextCursor|sinceId|sourcePort|\/v1\/tasks[/?]|\/v1\/sources[/?]|\/v1\/notifications/);
    for (const match of source.matchAll(/(?:\bt\(|\{\{t\s+)"([\w.-]+)"/g)) {
      const dynamic = {
        'task.v4.phase.': ['pending', 'running', 'succeeded', 'failed', 'cancelled', 'abandoned'],
        'task.v4.confirm_': ['cancel', 'abandon'],
        'task.v4.waiting_reason.': ['waiting_for_slot', 'retry_backoff', 'waiting_for_config', 'not_deployed', 'no_eligible_node', 'waiting_for_predecessor'],
        'task.v4.': ['cancel', 'abandon'],
      };
      const requested = dynamic[match[1]]
        ? dynamic[match[1]].map(suffix => match[1] + suffix) : [match[1]];
      for (const key of requested) {
        for (const locale of locales) assert.ok(locale.has(key), page + ' missing key ' + key);
      }
    }
  }
});

test("F2b2 events status notice: a legacy ?status= is explained, never silently dropped (#601)", async () => {
  const withStatus = await b2Page('events', '?namespace=default&status=failed');
  assert.equal(withStatus.get('ev-status-notice').hidden, false, '#601：带 status 进来必须解除提示条的 hidden');
  const plain = await b2Page('events', '?namespace=default');
  assert.ok(!plain.get('ev-status-notice').hidden, '#601：没有 status 参数时不多占一行');
});

test("F2b2 controllers: offline/error/empty are distinct, never automatic mock fallback", async () => {
  const failed = await b2Page('events', '?namespace=default', run => {
    const fetch = run.sandbox.fetch;
    run.sandbox.fetch = (url, opts) => String(url).includes('/console/events')
      ? Promise.reject(new Error('Disconnected fixture')) : fetch(url, opts);
  });
  assert.ok(failed.get('ev-error').children.length);
  assert.equal(failed.get('ev-list').children.length, 0);
  assert.equal(b2Text(failed.get('ev-error')).includes('events.v4.empty'), false);
  const empty = await b2Page('events', '?namespace=default', ({ Mock }) => { Mock.state.events = []; });
  assert.match(b2Text(empty.get('ev-list')), /events.v4.empty/);
  assert.equal(empty.get('ev-error').children.length, 0);
  const traceFailure = await b2Page('trace', '?namespace=prod&traceUID=trace_mock_t1');
  assert.equal(traceFailure.get('trace-content').children.length, 0);
  assert.ok(traceFailure.get('trace-error').children.length);
  const missing = await b2Page('task', '?namespace=prod&id=tsk_mock_2');
  // #576：任务 404 走统一的「找不到」组件 —— 任务说「已过保留期被清理」（推送通知里的旧链接
  // 就是这条路径），不再是本页私有的一句「不属于此命名空间」。
  assert.match(b2Text(missing.get('msg-error')), /找不到任务/);
  assert.match(b2Text(missing.get('msg-error')), /保留期/);
});

test("F2b2 final index: event read failure is graph error, actual Source root, no invented execution trends", async () => {
  const failed = await b2Page('index', '?namespace=default', run => {
    const fetch = run.sandbox.fetch;
    run.sandbox.fetch = (url, opts) => String(url).includes('/console/events')
      ? Promise.reject(new Error('Disconnected event fixture')) : fetch(url, opts);
  });
  assert.equal(b2Text(failed.get('flow-host')).includes('index.flow.empty'), false,
    'A failed event read is not an empty trace');
  assert.ok(failed.get('flow-host').children.length);
  let sourceLabel;
  await b2Page('index', '?namespace=default', run => {
    const render = run.sandbox.AnotifyGraphs.taskChain;
    run.sandbox.AnotifyGraphs.taskChain = (host, options) => {
      sourceLabel = options.sourceLabel;
      return render(host, options);
    };
  });
  assert.equal(sourceLabel, 'deploy-hook');
  const source = readFileSync(path.join(ROOT, 'web-src/pages/index.html'), 'utf8');
  assert.equal((source.match(/data-spark-scope="events"/g) || []).length, 2);
  assert.match(source, /node.dataset.sparkScope !== "events"/);
});

test('#1115 index: #quickstart 折叠在主链卡内，深链与第 1 步链接都展开它', async () => {
  const source = readFileSync(path.join(ROOT, 'web-src/pages/index.html'), 'utf8');
  const card = /<section id="first-event"[\s\S]*?\n {4}<\/section>/.exec(source);
  assert.ok(card, '首页必须有 #first-event 主链卡');
  const more = /<details[^>]*id="quickstart"[^>]*>([\s\S]*?)<\/details>/.exec(card[0]);
  assert.ok(more, '#quickstart 必须是 #first-event 卡内的 <details>（旧深链仍落在同一锚点）');
  assert.doesNotMatch(more[0].slice(0, more[0].indexOf('>')), /\bopen\b/, '折叠默认收起：主链在卡里，细节按需展开');
  assert.match(more[1], /<summary[^>]*class="fe-more-sum"/, '摘要必须存在（点摘要即展开）');
  const steps = /<ol class="fe-steps" id="fe-steps">([\s\S]*?)<\/ol>/.exec(card[0]);
  assert.ok(steps, '步骤清单仍是 <ol id="fe-steps">');
  const stepOrder = [...steps[1].matchAll(/data-step="([\w-]+)"/g)].map((m) => m[1]);
  assert.deepEqual(stepOrder, ['capability', 'node', 'deploy', 'source'], '主链顺序 = 能力 → 节点 → 部署 → 源');
  const stepNums = [...steps[1].matchAll(/class="fe-num"[^>]*>(\d+)</g)].map((m) => m[1]);
  assert.deepEqual(stepNums, ['2', '3', '4', '5'], '步骤编号 2..5（含登录授权共 5 步）');
  assert.equal(/data-step="auth"/.test(steps[1]), false, '登录授权行不得进 #fe-steps（状态机只算能力/节点/部署/源）');
  assert.match(card[0], /<div class="fe-step" data-step="auth">/, '主链第 1 步是「接入一个 Agent」');
  assert.match(source, /#first-event\[data-complete="1"\] \.fe-step\[data-step="auth"\]/, '手机档 ≤639：五步齐了连同登录授权行一起收');

  const detailsPage = setup => b2Page('index', '?namespace=default', async run => {
    const get = run.sandbox.document.getElementById;
    run.sandbox.document.getElementById = id => {
      const node = get(id);
      if (id === 'quickstart') node.tagName = 'DETAILS';
      return node;
    };
    if (setup) await setup(run);
  });
  const deep = await detailsPage(run => { run.sandbox.location.hash = '#quickstart'; });
  assert.equal(deep.get('quickstart').open, true, '#quickstart 深链必须展开折叠（否则落在一个空盒子上）');
  const click = await detailsPage();
  assert.notEqual(click.get('quickstart').open, true, '默认收起');
  await click.get('fe-auth-link').fire('click');
  assert.equal(click.get('quickstart').open, true, '第 1 步链接自己负责展开');
  const hash = await detailsPage();
  assert.notEqual(hash.get('quickstart').open, true, '默认收起');
  hash.sandbox.location.hash = '#quickstart';
  for (const listener of hash.windowListeners.get('hashchange') || []) listener({});
  assert.equal(hash.get('quickstart').open, true, '重复点同一个 hash 不触发导航，hashchange 也得展开');
});

/* #601：失败 KPI 的入口只能用真实存在的视图：一条失败都没有时它是结论而不是链接；
   有失败时它链到事件流，页面自己会说明「不按任务状态筛选」（events 用例）。 */
test("F2b2 index failed KPI: zero is not a link, real count keeps the events entry (#601)", async () => {
  const empty = await b2Page('index', '?namespace=default', ({ Mock }) => {
    for (const task of Mock.state.tasks) if (task.ns === 'default') task.phase = 'succeeded';
  });
  const emptyCard = empty.get('kpi-failed-link');
  assert.equal(emptyCard.getAttribute('href'), null, '#601：0 条失败时卡片不得是链接');
  assert.equal(emptyCard.getAttribute('aria-disabled'), 'true', '#601：不可点要有可读的语义');
  assert.equal(b2Text(empty.get('kpi-failed-sub')).trim(), '没有失败任务', '#601：副行写结论，不是口径说明');
  const busy = await b2Page('index', '?namespace=default');
  assert.equal(busy.get('kpi-failed-link').getAttribute('href'), 'orphans.html?view=failed', '#1280：失败 KPI 落到阻塞任务页的失败任务视图');
  assert.equal(busy.get('kpi-failed-link').getAttribute('aria-disabled'), null);
  assert.notEqual(b2Text(busy.get('kpi-failed-sub')).trim(), '没有失败任务');
});

test('#1143 index 首条事件：列表取不到是「暂时取不到，无法判断」，不是「已完成」也不是空白', async () => {
  const run = await b2Page('index', '?namespace=default', (run) => {
    const real = run.A.api;
    run.A.api = async (url, opts) => {
      const u = String(url);
      if (u.startsWith('/v1/stats')) return { total: 0, today: 0, succeededTasks: 0, finishedTasks: 0, daily: [] };
      if (/\/(sources|capabilities)\?limit=(1|500)$/.test(u) || /^\/v1\/nodes\?limit=500$/.test(u)) throw new Error('offline');
      return real(url, opts);
    };
    const steps = new Map();
    run.sandbox.document.querySelector = (sel) => {
      const m = /^\.fe-step\[data-step="([\w-]+)"\]$/.exec(String(sel));
      if (!m) return null;
      if (!steps.has(m[1])) {
        const li = run.sandbox.document.createElement('li');
        li.setAttribute('data-step', m[1]);
        steps.set(m[1], li);
      }
      return steps.get(m[1]);
    };
    run.sandbox.steps = steps;
  });
  for (const step of ['capability', 'node', 'deploy', 'source']) {
    assert.equal(run.sandbox.steps.get(step).dataset.state, 'unknown', step + ' 取不到时状态是 unknown（不是 done/todo）');
    assert.equal(b2Text(run.get('fe-state-' + step)).trim(), '暂时取不到，无法判断',
      step + ' 这一步取不到时要说清「无法判断」，不能留空或写成已完成');
  }
  assert.equal(run.get('fe-done').hidden, true, '四步都没有真值时不收官');
});

test('#1293 index 首条事件：部署、节点在线与源都齐才算完成', async () => {
  const capDoc = (deployed) => [
    {
      metadata: { name: 'cap', version: 1 },
      status: { conditions: [{ type: 'Deployed', status: deployed ? 'True' : 'False' }] },
    },
  ];
  const runPage = async ({ caps, nodes, sources }, search = '?namespace=default') =>
    b2Page('index', search, (run) => {
      const real = run.A.api;
      run.A.api = async (url, opts) => {
        const u = String(url);
        if (u.startsWith('/v1/stats')) return { total: 0, today: 0, succeededTasks: 0, finishedTasks: 0, daily: [] };
        if (u.includes('/capabilities')) return { kind: 'CapabilityList', items: caps };
        if (u.startsWith('/v1/nodes')) return { kind: 'NodeList', items: nodes };
        if (u.includes('/sources')) return { kind: 'SourceList', items: sources };
        return real(url, opts);
      };
      const steps = new Map();
      run.sandbox.document.querySelector = (sel) => {
        const m = /^\.fe-step\[data-step="([\w-]+)"\]$/.exec(String(sel));
        if (!m) return null;
        if (!steps.has(m[1])) {
          const li = run.sandbox.document.createElement('li');
          li.setAttribute('data-step', m[1]);
          steps.set(m[1], li);
        }
        return steps.get(m[1]);
      };
      run.sandbox.steps = steps;
    });
  const states = (run) => Object.fromEntries(
    ['capability', 'node', 'deploy', 'source'].map((step) => [step, run.sandbox.steps.get(step).dataset.state]),
  );

  const undeployed = await runPage({ caps: capDoc(false), nodes: [{ status: { online: true } }], sources: [{ metadata: { name: 'agent' } }] });
  assert.deepEqual(states(undeployed), { capability: 'done', node: 'done', deploy: 'current', source: 'done' }, '能力未部署时部署这一步必须是当前项');
  assert.equal(undeployed.get('fe-done').hidden, true, '能力未部署不能收官');
  assert.equal(undeployed.get('first-event').dataset.complete, '0');

  const offline = await runPage({ caps: capDoc(true), nodes: [{ status: { online: false } }], sources: [{ metadata: { name: 'agent' } }] });
  assert.deepEqual(states(offline), { capability: 'done', node: 'current', deploy: 'done', source: 'done' }, '节点离线时节点这一步不能算完成');
  assert.equal(offline.get('fe-done').hidden, true, '节点离线不能收官');

  const staleLatest = await runPage({
    caps: [
      { metadata: { name: 'cap', version: 2 }, status: { conditions: [{ type: 'Deployed', status: 'False' }] } },
      { metadata: { name: 'cap', version: 1 }, status: { conditions: [{ type: 'Deployed', status: 'True' }] } },
    ],
    nodes: [{ status: { online: true } }],
    sources: [{ metadata: { name: 'agent' } }],
  });
  assert.equal(states(staleLatest).deploy, 'current', '旧版本已部署而最新版本未部署不能算完成');

  const complete = await runPage({ caps: capDoc(true), nodes: [{ status: { online: true } }], sources: [{ metadata: { name: 'agent' } }] });
  assert.deepEqual(states(complete), { capability: 'done', node: 'done', deploy: 'done', source: 'done' });
  assert.equal(complete.get('fe-done').hidden, false, '四步都齐才收官');
  assert.equal(complete.get('first-event').dataset.complete, '1');
});

test('#1293 index 全部模式：部署按有能力的命名空间聚合，节点按 online 判定', async () => {
  const run = await b2Page('index', '?namespace=*', (run) => {
    const real = run.A.api;
    run.sandbox.seenUrls = [];
    run.A.api = async (url, opts) => {
      const u = String(url);
      run.sandbox.seenUrls.push(u);
      if (u.startsWith('/v1/stats')) return { total: 0, today: 0, succeededTasks: 0, finishedTasks: 0, daily: [] };
      if (u === '/v1/namespaces') return {
        kind: 'NamespaceList',
        items: [
          { metadata: { name: 'default' }, status: { counts: { sources: 1, capabilities: 1, nodes: 1, tasks: 0 } } },
          { metadata: { name: 'prod' }, status: { counts: { sources: 0, capabilities: 1, nodes: 0, tasks: 0 } } },
          { metadata: { name: 'empty' }, status: { counts: { sources: 0, capabilities: 0, nodes: 0, tasks: 0 } } },
        ],
      };
      if (u === '/v1/nodes?limit=500') return { kind: 'NodeList', items: [{ status: { online: true } }] };
      if (u === '/v1/namespaces/default/capabilities?limit=500') return {
        kind: 'CapabilityList', items: [{ metadata: { name: 'cap', version: 1 }, status: { conditions: [{ type: 'Deployed', status: 'False' }] } }],
      };
      if (u === '/v1/namespaces/prod/capabilities?limit=500') return {
        kind: 'CapabilityList', items: [{ metadata: { name: 'cap', version: 1 }, status: { conditions: [{ type: 'Deployed', status: 'True' }] } }],
      };
      return real(url, opts);
    };
    const steps = new Map();
    run.sandbox.document.querySelector = (sel) => {
      const m = /^\.fe-step\[data-step="([\w-]+)"\]$/.exec(String(sel));
      if (!m) return null;
      if (!steps.has(m[1])) {
        const li = run.sandbox.document.createElement('li');
        li.setAttribute('data-step', m[1]);
        steps.set(m[1], li);
      }
      return steps.get(m[1]);
    };
    run.sandbox.steps = steps;
  });
  const capUrls = run.sandbox.seenUrls.filter((u) => u.includes('/capabilities?'));
  assert.deepEqual(
    [...new Set(capUrls)].sort(),
    ['/v1/namespaces/default/capabilities?limit=500', '/v1/namespaces/prod/capabilities?limit=500'],
    '只对 counts.capabilities > 0 的命名空间拉能力列表',
  );
  assert.equal(run.sandbox.steps.get('node').dataset.state, 'done', '有在线节点时节点一步完成');
  assert.equal(run.sandbox.steps.get('deploy').dataset.state, 'done', '任一命名空间有已部署能力时部署一步完成');
  assert.equal(run.get('fe-done').hidden, false, '四步都齐时收官');
});

test('#1293 首条事件：首页、接入文档与复制 prompt 统一为五步口径', () => {
  const docs = readFileSync(path.join(ROOT, 'web-src/pages/docs.html'), 'utf8');
  const agent = /<section id="agent"[\s\S]*?<\/section>/.exec(docs);
  assert.ok(agent, 'docs 页面必须有 #agent 段');
  const docNums = [...agent[0].matchAll(/<span class="doc-step-num">(\d+)<\/span>/g)].map((m) => m[1]);
  assert.deepEqual(docNums, ['1', '2', '3', '4', '5'], '接入文档必须列出五步');
  for (const lang of LANGS) {
    const entries = parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'), lang).entries;
    const allDone = entries.get('index.steps.all_done')?.value || '';
    const intro = entries.get('docs.agent.intro')?.value || '';
    const prompt = entries.get('index.quickstart.cmd_a')?.value || '';
    assert.doesNotMatch(allDone, /三步|\bthree\b|3 つ|Los tres/i, `${lang} 的 all_done 不得再写旧步数`);
    assert.match(allDone, /部署|deploy|デプロイ|despleg|desplieg/i, `${lang} 的 all_done 要说明任务等能力部署后执行`);
    assert.doesNotMatch(intro, /两步|\btwo steps\b|2 ステップ|dos pasos/i, `${lang} 的接入文档不得再写两步`);
    assert.match(intro, /五步|five steps|5 ステップ|cinco pasos/i, `${lang} 的接入文档必须写五步`);
    const promptNums = [...prompt.matchAll(/^\s*(\d+)\./gm)].map((m) => Number(m[1]));
    assert.deepEqual(promptNums, [1, 2, 3, 4, 5], `${lang} 的 prompt 必须列五步`);
    assert.match(prompt, /部署|deploy|デプロイ|despleg|desplieg/i, `${lang} 的 prompt 必须包含部署步骤`);
    assert.match(entries.get('docs.events.curl.prereq')?.value || '', /5/, `${lang} 的源前置条件应指向第 5 步`);
    for (const n of [1, 2, 3, 4, 5]) {
      assert.ok((entries.get(`docs.agent.step${n}.title`)?.value || '').trim(), `${lang} 缺 docs.agent.step${n}.title`);
      assert.ok((entries.get(`docs.agent.step${n}.desc`)?.value || '').trim(), `${lang} 缺 docs.agent.step${n}.desc`);
    }
  }
});

test('#1063 capabilities: 空态带命名空间名、?name= 直接打开能力详情', async () => {
  const caps = await b2Page('capabilities', '?namespace=default&name=fixer');
  assert.equal(caps.sandbox.location.href, 'capability.html?namespace=default&name=fixer', '?name= 必须按同一跳转契约打开能力详情');
  const scoped = await b2Page('capabilities', '?name=fixer', ({ sandbox }) => {
    sandbox.localStorage.setItem('anotify.scope', JSON.stringify({ namespace: 'default' }));
  });
  assert.equal(scoped.sandbox.location.href, 'capability.html?namespace=default&name=fixer', '缺 namespace 时带回持久化范围，深链不丢命名空间');
  const missing = await b2Page('capabilities', '?namespace=default&name=no-such-cap-zz');
  assert.equal(missing.sandbox.location.href, 'capability.html?namespace=default&name=no-such-cap-zz', '不存在的能力也走详情页的找不到态');

  const emptied = await b2Page('capabilities', '?namespace=default', ({ Mock }) => {
    Mock.state.capabilities = Mock.state.capabilities.filter(c => c.ns !== 'default');
  });
  assert.match(b2Text(emptied.get('caps-empty-text')), /default/, '空态必须写出是哪个命名空间');
  assert.equal(b2Text(emptied.get('caps-empty-text')).includes('这个命名空间'), false, '空态不得只说「这个命名空间」');
});

test('#1143 capabilities: 截断时计数带 +，即使同名多版本被归并成更少的行', async () => {
  const run = await b2Page('capabilities', '?namespace=default', (run) => {
    const real = run.A.nsList;
    run.A.nsList = async (plural) => {
      if (plural !== 'capabilities') return real(plural);
      const base = (await real('capabilities')).items[0];
      const items = [];
      for (let i = 0; i < 250; i += 1) {
        for (const version of [2, 1]) {
          items.push({ ...base, metadata: { ...base.metadata, name: 'cap_' + i, version } });
        }
      }
      return { items, warnings: [], truncated: true, limit: 500 };
    };
  });
  assert.match(b2Text(run.get('caps-summary')), /250\+/, '原始列表触顶时，归并后的行数也要带 +（不是 250）');
  assert.match(b2Text(run.get('caps-truncated')), /500/, '截断提示说的是请求上限');
  assert.equal(b2Text(run.get('caps-summary')).includes('500+'), false, '500 是版本行数，不是能力个数');
});

test('#1231 capabilities: 行内只留一个就绪状态，条件胶囊/安装来源/节点括号注释不再逐行渲染', async () => {
  const caps = await b2Page('capabilities', '?namespace=default');
  const list = caps.get('caps-list');
  const has = (node, cls) => String(node?.className || '').split(/\s+/).includes(cls);
  const rows = b2Find(list, n => n.getAttribute && n.getAttribute('data-cap'));
  assert.ok(rows.length >= 5, '默认种子必须有足够的能力行（扫描面不能为空）');
  const head = b2Find(list, n => has(n, 'cap-head'))[0];
  assert.ok(head, '四项条件的表头必须保留');
  const headCols = b2Find(head, n => has(n, 'cap-head-col'));
  assert.deepEqual(
    headCols.map(n => n.getAttribute('data-cond')),
    ['Implemented', 'NodesAvailable', 'DownstreamResolved', 'Deployed'],
    '表头四个条件只出现一次',
  );
  const listTokens = b2Text(list).split(/\s+/).filter(Boolean);
  for (const col of headCols) {
    const label = b2Text(col).trim();
    assert.ok(label, '表头条件名不能为空');
    assert.equal(listTokens.filter(tok => tok === label).length, 1, '条件名只留在表头一次: ' + label);
  }
  for (const row of rows) {
    const name = row.getAttribute('data-cap');
    assert.equal(b2Find(row, n => has(n, 'cap-cond-chip')).length, 0, '行内默认不再渲染条件胶囊: ' + name);
    const badges = b2Find(row, n => has(n, 'cap-ready'));
    assert.equal(badges.length, 1, '每行只留一个就绪状态: ' + name);
    assert.equal(b2Find(badges[0], n => has(n, 'cap-dot')).length, 1, '就绪状态带色点: ' + name);
    const text = b2Text(row);
    assert.equal(text.includes('ins_mock_7f3a'), false, '行内不渲染安装来源: ' + name);
    assert.equal(text.includes('当前'), false, '节点计数不再带括号注释: ' + name);
    assert.equal(text.includes('未部署'), false, '节点计数不再带括号注释: ' + name);
  }
  const runTests = rows.find(r => r.getAttribute('data-cap') === 'run-tests');
  assert.ok(runTests, 'run-tests 行必须存在');
  const runBadge = b2Find(runTests, n => has(n, 'cap-ready'))[0];
  assert.match(String(runBadge.className), /\bis-on\b/, '就绪行的徽章是 is-on');
  assert.equal(b2Text(runBadge).trim(), '就绪', '就绪行只显示短词');
  assert.equal(b2Find(runTests, n => has(n, 'cap-unready')).length, 0, '就绪行不显示原因');
  assert.match(b2Text(runTests), /节点 3/, '节点计数只显示总数');
  const sketch = rows.find(r => r.getAttribute('data-cap') === 'sketch');
  assert.ok(sketch, 'sketch 行必须存在');
  const sketchBadge = b2Find(sketch, n => has(n, 'cap-ready'))[0];
  assert.match(String(sketchBadge.className), /\bis-off\b/, '异常行的徽章是 is-off');
  assert.match(b2Text(sketch), /未就绪/, '异常行显示短词');
  assert.match(b2Text(sketch), /Invalid/, '异常行显示原因');
  const detail = await b2Page('capability', '?namespace=default&name=analyze-pr');
  assert.match(b2Text(detail.get('cap-body')), /ins_mock_7f3a/, '安装来源仍在能力详情出现');
});

test('#1232 node: 部署行不再逐行盖「已部署」胶囊，任务行成功态不再写「· 成功」', async () => {
  const has = (node, cls) => String(node?.className || '').split(/\s+/).includes(cls);
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const page = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const depRows = b2Find(page.get('node-deployments'), n => has(n, 'nd-dep'));
  assert.ok(depRows.length >= 4, '部署行扫描面不能为空（anode-1 有多条部署事实，实际 ' + depRows.length + '）');
  for (const row of depRows) {
    assert.equal(b2Find(row, n => has(n, 'badge')).length, 0, '部署行不再画状态胶囊: ' + b2Text(row));
    assert.equal(has(row, 'is-abnormal'), false, 'applied 行不带异常标记: ' + b2Text(row));
    assert.equal(b2Text(row).includes('已部署'), false, '正常行不重复状态文案: ' + b2Text(row));
    assert.equal(b2Find(row, n => has(n, 'nd-dep-state')).length, 0, '正常行不渲染状态词: ' + b2Text(row));
    assert.equal(row.getAttribute('data-state'), 'applied', '正常行的 data-state 是 applied');
  }
  const abnormal = await b2Page('node', '?id=anode-1&namespace=default', ({ Mock, sandbox }) => {
    sandbox.AnotifyI18n = zh();
    const hit = Mock.state.deployments.find(d => d.ns === 'default' && d.node === 'anode-1' && d.capability === 'fixer');
    assert.ok(hit, '夹具必须含 fixer@anode-1 的部署事实');
    hit.state = 'pending';
  });
  const pendingRow = b2Find(abnormal.get('node-deployments'), n => has(n, 'nd-dep') && n.getAttribute('data-state') === 'pending')[0];
  assert.ok(pendingRow, '待部署行按 data-state 暴露状态，扫描面不能为空');
  assert.equal(has(pendingRow, 'is-abnormal'), true, '未 applied 的行带异常标记（左 2px 色条）');
  assert.equal(b2Find(pendingRow, n => has(n, 'badge')).length, 0, '异常行也不画胶囊');
  assert.equal(b2Text(pendingRow).includes('已部署'), false, '异常行不盖「已部署」章: ' + b2Text(pendingRow));
  const stateWord = b2Find(pendingRow, n => has(n, 'nd-dep-state'))[0];
  assert.ok(stateWord, '异常行用状态词说明原因');
  assert.equal(b2Text(stateWord).trim(), '部署中', '状态词取 deploy_state 译文');
  const css = pageStyleCss('web-src/pages/node.html');
  assert.match(cssRuleBodies(css, '.nd-dep.is-abnormal')[0] || '', /border-left\s*:\s*2px\s+solid/, '异常行用左侧 2px 色条区分，不是胶囊');
  assert.match(cssRuleBodies(css, '.nd-dep-state')[0] || '', /var\(--pill-warn-fg\)/, '异常状态词用警示色');
  const taskRows = b2Find(page.get('node-tasks'), n => has(n, 'c2-row'));
  assert.ok(taskRows.length >= 2, '任务行扫描面不能为空');
  const succeeded = taskRows.find(r => b2Text(r).includes('tsk_mock_2'));
  assert.ok(succeeded, '成功的任务行必须存在');
  assert.equal(b2Text(succeeded).includes('成功'), false, '成功态不再重复「· 成功」: ' + b2Text(succeeded));
  const failed = taskRows.find(r => b2Text(r).includes('tsk_mock_4'));
  assert.ok(failed, '失败任务行必须存在');
  assert.match(b2Text(failed), /· 失败/, '失败态才写原因: ' + b2Text(failed));
});

test('#1276 node: YAML 草稿纳入离开守卫与刷新确认，取消保留草稿、确认后重读', async () => {
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const page = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
  let answer = false;
  const asks = [];
  page.A.confirmDanger = async opts => { asks.push(opts); return answer; };
  assert.equal(unloadWarns(page), false, '刚载入无草稿：不拦刷新');
  const input = page.get('node-yaml-input');
  const source = page.get('node-yaml-text').textContent;
  assert.ok(source.includes('apiVersion:'), 'YAML 读面必须先载入');
  const draft = source + '\n# draft\n';
  input.value = draft;
  await input.fire('input');
  assert.equal(page.get('node-yaml-state').textContent, dict['nodes.v4.yaml_dirty']);
  assert.equal(unloadWarns(page), true, '只改 YAML 草稿不碰表格，也必须拦离开');
  const before = page.calls.length;
  await page.get('node-refresh').onclick();
  assert.equal(asks.at(-1).body, dict['nodes.v4.vars_refresh_confirm'], '只改 YAML 也要先确认刷新');
  assert.equal(input.value, draft, '取消刷新保留 YAML 草稿');
  assert.equal(unloadWarns(page), true, '取消刷新后仍是草稿');
  assert.equal(page.calls.length, before, '取消刷新不发任何请求');
  answer = true;
  await page.get('node-refresh').onclick();
  await page.settle();
  assert.equal(asks.at(-1).body, dict['nodes.v4.vars_refresh_confirm']);
  assert.equal(page.get('node-yaml-input').value, page.get('node-yaml-text').textContent, '确认刷新后输入框回到服务端原文');
  assert.equal(page.get('node-yaml-state').textContent, '', '确认刷新后 YAML 状态行清空');
  assert.equal(unloadWarns(page), false, '确认刷新后 yamlDirty 清零');
});

test('#1276 node: 表格保存前确认覆盖 YAML 草稿，取消不写、确认写入并刷新', async () => {
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const page = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
  let answer = false;
  const asks = [];
  page.A.confirmDanger = async opts => { asks.push(opts); return answer; };
  const input = page.get('node-yaml-input');
  const draft = page.get('node-yaml-text').textContent + '\n# draft\n';
  input.value = draft;
  await input.fire('input');
  await page.get('node-vars-add').onclick();
  const editorInputs = b2Find(page.get('node-vars-table'), n => n.tagName === 'INPUT');
  const nameInput = editorInputs.find(n => n.dataset.field === 'name');
  const valueInput = editorInputs.find(n => n.dataset.field === 'value');
  assert.ok(nameInput && valueInput, '新增行必须给出名字与值输入框');
  nameInput.value = 'NEW_VAR';
  valueInput.value = 'v2';
  const apply = b2Find(page.get('node-vars-table'), n => n.tagName === 'BUTTON' && n.dataset.act === 'vars-apply')[0];
  assert.ok(apply, '编辑行必须给出确定按钮');
  await apply.fire('click');
  assert.equal(page.get('node-vars-save').disabled, false, '表格改动后保存按钮启用');
  const puts = () => page.calls.filter(c => c.opts && c.opts.method === 'PUT' && /\/v1\/nodes\/anode-1\/yaml$/.test(c.url));
  await page.get('node-vars-save').onclick();
  await page.settle();
  assert.equal(asks.at(-1).body, dict['nodes.v4.vars_save_yaml_confirm'], '表格保存前必须先问覆盖 YAML 草稿');
  assert.equal(puts().length, 0, '取消后不发 PUT …/yaml');
  assert.equal(input.value, draft, '取消后 YAML 草稿逐字保留');
  assert.equal(page.get('node-vars-save').disabled, false, '取消后表格保存入口仍在');
  answer = true;
  await page.get('node-vars-save').onclick();
  await page.settle();
  assert.equal(asks.at(-1).body, dict['nodes.v4.vars_save_yaml_confirm']);
  assert.equal(puts().length, 1, '确认后发一次 PUT …/yaml');
  assert.notEqual(input.value, draft, '确认后 YAML 输入改为生成的文档');
  assert.match(input.value, /NEW_VAR/);
  assert.equal(unloadWarns(page), false, '保存成功后两个草稿标记都清零');
  assert.equal(page.get('node-vars-save').disabled, true);
  const row = b2Find(page.get('node-vars-table'), n => n.tagName === 'TR' && n.dataset && n.dataset.key === 'NEW_VAR')[0];
  assert.ok(row, '保存成功后表格按服务端值重建出新行');
});

test('#1276 node: YAML 保存后变量总览自动刷新；生效 vars/limits 来源列本地化', async () => {
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const page = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
  const cellText = (hostId, key, col) => {
    const row = b2Find(page.get(hostId), n => n.tagName === 'TR' && n.dataset && n.dataset.key === key)[0];
    assert.ok(row, hostId + ' 缺少行 ' + key);
    return b2Find(row, n => n.tagName === 'TD')[col]?.textContent;
  };
  assert.equal(cellText('node-machine-vars', 'SOURCE_ROOT', 2), dict['nodes.v4.vars_source_local'], '本机来源显示译文，不是 wire 字面量 local');
  assert.equal(cellText('node-machine-vars', 'TOOLCHAIN', 2), dict['nodes.v4.vars_source_node'], '节点来源显示译文，不是 wire 字面量 node');
  assert.equal(cellText('node-machine-limits', 'total', 2), dict['nodes.v4.vars_source_node'], 'limits 来源列同样本地化');
  const tableValue = () => {
    const row = b2Find(page.get('node-vars-table'), n => n.tagName === 'TR' && n.dataset && n.dataset.key === 'TOOLCHAIN')[0];
    return row ? b2Find(row, n => n.tagName === 'TD')[1]?.textContent : null;
  };
  assert.equal(tableValue(), '/opt/go1.25', '表格初始值来自服务端');
  const input = page.get('node-yaml-input');
  const draft = input.value.replace('/opt/go1.25', '/opt/go1.26');
  assert.notEqual(draft, input.value, '夹具 YAML 必须含 TOOLCHAIN 值');
  input.value = draft;
  await input.fire('input');
  await page.get('node-yaml-save').onclick();
  await page.settle();
  assert.equal(tableValue(), '/opt/go1.26', 'YAML 保存后变量总览按服务端值刷新');
  assert.equal(unloadWarns(page), false, 'YAML 保存成功后草稿标记清零');
});

test('#1232 capability: 条件行不再同值两次——正常态只出现一次「正常」，异常态仍带不同依据', async () => {
  const has = (node, cls) => String(node?.className || '').split(/\s+/).includes(cls);
  const bodyOf = row => b2Find(row, n => has(n, 'cap-cond-body'))[0];
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const okPage = await b2Page('capability', '?namespace=default&name=run-tests', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const okConds = b2Find(okPage.get('cap-body'), n => has(n, 'cap-cond'));
  assert.equal(okConds.length, 4, '四条条件都要渲染（扫描面不能为空）');
  for (const row of okConds) {
    const body = bodyOf(row);
    assert.ok(body, '条件行必须有 cap-cond-body');
    const tokens = b2Text(body).split(/\s+/).filter(Boolean);
    assert.equal(tokens.filter(tok => tok === '正常').length, 1, '正常态只剩一个状态位: ' + b2Text(body));
    assert.equal(b2Text(body).includes('正常 正常'), false, '同一字段不得渲染两遍同值: ' + b2Text(row));
  }
  const badPage = await b2Page('capability', '?namespace=default&name=sketch', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const implemented = b2Find(badPage.get('cap-body'), n => has(n, 'cap-cond') && n.getAttribute('data-cond') === 'Implemented')[0];
  assert.ok(implemented, 'Implemented 条件行必须存在');
  const badBody = bodyOf(implemented);
  assert.match(b2Text(badBody), /不满足/, '异常态状态位照旧显示');
  assert.match(b2Text(badBody), /定义不合法/, '异常态的 reason 是另一条信息，必须保留');
  assert.equal(b2Text(badBody).includes('不满足 不满足'), false, '异常态也不得同值两次');
});

test('#1233 playbooks: 条目按能力/源分组只写一次标题，行内只留 name@rev，正常态不渲染状态词', async () => {
  const has = (node, cls) => String(node?.className || '').split(/\s+/).includes(cls);
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const normal = await b2Page('playbooks', '?namespace=default', async run => {
    await pbCreate(run.req);
    const installed = await pbAction(run.req, 'install');
    assert.equal(installed.status, 200, JSON.stringify(installed.body));
    run.sandbox.AnotifyI18n = zh();
  });
  const card = b2Find(normal.get('pb-grid'), n => has(n, 'pb-card') && n.dataset.slug === 'project-chain')[0];
  assert.ok(card, 'project-chain 卡片必须渲染');
  const box = b2Find(card, n => has(n, 'pb-items'))[0];
  assert.ok(box, '条目容器 .pb-items 必须存在');
  const groups = b2Find(box, n => has(n, 'pb-item-group'));
  assert.deepEqual(groups.map(g => g.getAttribute('data-kind')), ['capability', 'source'], '条目按能力/源分组');
  const titles = b2Find(box, n => has(n, 'pb-item-group-title'));
  assert.deepEqual(titles.map(n => b2Text(n).trim()), ['能力', '源'], '分组标题各出现一次');
  const tokens = b2Text(box).split(/\s+/).filter(Boolean);
  assert.equal(tokens.filter(tok => tok === '能力').length, 1, '「能力」只作为分组标题出现一次');
  assert.equal(tokens.filter(tok => tok === '源').length, 1, '「源」只作为分组标题出现一次');
  assert.equal(tokens.includes('正常'), false, '正常态不渲染状态词');
  const rows = b2Find(box, n => has(n, 'pb-item'));
  assert.equal(rows.length, 3, '安装后 2 个能力 + 1 个源共 3 行');
  const refs = rows.map(row => b2Text(row).trim());
  assert.deepEqual(refs, ['a-review@1', 'a-fixer@1', 'a-push'], '行内只留 name@rev');
  for (const group of groups) {
    const kind = group.getAttribute('data-kind');
    const groupRows = b2Find(group, n => has(n, 'pb-item'));
    assert.ok(groupRows.length > 0, '分组扫描面不能为空: ' + kind);
    for (const row of groupRows) {
      assert.equal(row.getAttribute('data-kind'), kind, '行与分组 kind 对齐');
      assert.equal(row.getAttribute('data-state'), 'ok', '正常态 data-state 仍暴露为 ok');
      assert.equal(has(row, 'is-abnormal'), false, '正常行不带异常标记');
      assert.equal(b2Find(row, n => has(n, 'pb-item-kind')).length, 0, '行内不再重复 kind 标签');
      assert.equal(b2Find(row, n => has(n, 'pb-item-state')).length, 0, '正常行不渲染状态词');
      assert.equal(b2Find(row, n => has(n, 'badge')).length, 0, '行内不再画状态胶囊');
    }
  }

  const abnormal = await b2Page('playbooks', '?namespace=default', async run => {
    await pbCreate(run.req);
    await pbAction(run.req, 'install');
    for (const node of run.Mock.state.nodes) node.connected = false;
    run.sandbox.AnotifyI18n = zh();
  });
  const badCard = b2Find(abnormal.get('pb-grid'), n => has(n, 'pb-card') && n.dataset.slug === 'project-chain')[0];
  const badBox = b2Find(badCard, n => has(n, 'pb-items'))[0];
  const badCapRows = b2Find(badBox, n => has(n, 'pb-item') && n.getAttribute('data-kind') === 'capability');
  assert.equal(badCapRows.length, 2, '能力行扫描面不能为空');
  for (const row of badCapRows) {
    assert.equal(has(row, 'is-abnormal'), true, '异常行带左侧 2px 色条');
    const stateWord = b2Find(row, n => has(n, 'pb-item-state'))[0];
    assert.ok(stateWord, '异常行渲染状态词');
    assert.equal(b2Text(stateWord).trim(), '无可用节点', '异常状态词取 item_state 译文');
  }
  const okSource = b2Find(badBox, n => has(n, 'pb-item') && n.getAttribute('data-kind') === 'source')[0];
  assert.ok(okSource, '源行必须存在');
  assert.equal(has(okSource, 'is-abnormal'), false, '正常源行不带异常标记');
  assert.equal(b2Find(okSource, n => has(n, 'pb-item-state')).length, 0, '正常源行不渲染状态词');
  const css = pageStyleCss('web-src/pages/playbooks.html');
  assert.match(cssRuleBodies(css, '.pb-item.is-abnormal')[0] || '', /border-left\s*:\s*2px\s+solid/, '异常行用左侧 2px 色条区分');
  assert.match(cssRuleBodies(css, '.pb-item-state')[0] || '', /var\(--pill-warn-fg\)/, '异常状态词用警示色');
});

test('#1233 task: 任务输入参数只在区块 h3 出现一次，折叠条与代码块头部不再重复', async () => {
  const has = (node, cls) => String(node?.className || '').split(/\s+/).includes(cls);
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const page = await b2Page('task', '?namespace=default&id=tsk_mock_2', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const host = page.get('task-params');
  assert.ok(host, '#task-params 区块必须存在');
  const content = page.get('msg-content');
  const hits = b2Find(content, n => String(n.textContent || '').includes('任务输入参数'));
  assert.equal(hits.length, 1, '「任务输入参数」只出现一次: ' + hits.map(n => n.tagName).join(','));
  assert.equal(hits[0].tagName, 'H3', '唯一一处是区块 h3');
  const summary = b2Find(host, n => n.tagName === 'SUMMARY')[0];
  assert.ok(summary, '参数原始 JSON 折叠条必须存在');
  assert.equal(b2Text(summary).includes('任务输入参数'), false, '折叠条右侧不再重复「任务输入参数」: ' + b2Text(summary));
  const heads = b2Find(host, n => has(n, 'code-head'));
  assert.ok(heads.length >= 1, '代码块头部扫描面不能为空');
  for (const head of heads) {
    assert.equal(b2Text(head).includes('任务输入参数'), false, '代码块头部不再重复「任务输入参数」: ' + b2Text(head));
  }
});

test('#1063 events: ?namespace=* 跨 ns 读；单 ns 行为不变', async () => {
  const all = await b2Page('events', '?namespace=*');
  const call = all.calls.filter(c => String(c.url).includes('/console/events')).at(-1);
  assert.match(call.url, /namespace=\*/, '?namespace=* 必须原样进请求（服务端支持跨 ns 汇总）');
  assert.equal(all.get('ev-error').children.length, 0, '跨 ns 汇总不得被判成畸形响应');
  const rows = b2Find(all.get('ev-list'), n => n.tagName === 'ARTICLE' && n.getAttribute('data-uid'));
  assert.ok(rows.length >= 2, '全部命名空间模式必须真的列出多个 ns 的事件');

  const single = await b2Page('events', '?namespace=default');
  const singleCall = single.calls.filter(c => String(c.url).includes('/console/events')).at(-1);
  assert.match(singleCall.url, /namespace=default/);
});

test('#1063 index: 全部命名空间模式下「全部事件 →」带 ?namespace=*，失败 KPI 落 orphans', async () => {
  const all = await b2Page('index', '?namespace=*');
  assert.equal(all.get('events-open').getAttribute('href'), 'events.html?namespace=*', '全部模式跳事件页必须带上全部范围');
  assert.equal(all.get('kpi-failed-link').getAttribute('href'), 'orphans.html?view=failed&namespace=*', '#1280：全部模式的失败 KPI 必须带上失败视图与全部范围');
  const single = await b2Page('index', '?namespace=default');
  assert.equal(single.get('events-open').getAttribute('href'), null, '单 ns 模式不改写事件页链接（沿用静态 href）');
  assert.equal(single.get('kpi-failed-link').getAttribute('href'), 'orphans.html?view=failed', '#1280：单 ns 模式的失败 KPI 落到失败任务视图（范围由 localStorage 跟随）');
  const source = readFileSync(path.join(ROOT, 'web-src/pages/index.html'), 'utf8');
  assert.match(source, /id="events-open"[^>]*href="events\.html"/, '静态链接仍指向事件页（JS 只在全部模式加范围）');
  assert.match(source, /id="kpi-failed-link"\s*\n\s*href="orphans\.html\?view=failed"/, '静态 KPI 落点也是失败任务视图');
  assert.equal(/status=failed/.test(source), false, '首页不得再留一个自称不生效的 status 深链');
});

test('#1063 capability 详情：身份块第一项是命名空间', async () => {
  const detail = await b2Page('capability', '?namespace=prod&name=report.send');
  const idBlock = b2Find(detail.get('cap-body'), n => n.tagName === 'DETAILS' && b2Text(n).includes('版本与标识'))[0];
  assert.ok(idBlock, '详情必须有「版本与标识」块');
  const kvs = b2Find(idBlock, n => String(n.className || '').split(/\s+/).includes('cap-kv'));
  assert.ok(kvs.length >= 4, '身份块至少有 命名空间/版本/指纹/版本令牌 四项');
  assert.match(b2Text(kvs[0]), /命名空间：\s*prod/, '身份块第一项必须是命名空间（值是真实 ns）');
});

async function layoutHarness(opts = {}) {
  const run = loadAnotify({ search: opts.search || '', storage: opts.storage, fetch: async url => url === '/v1/auth/me'
    ? jsonResponse({ id: 'usr_1', username: 'u', role: 'member' })
    : url === '/v1/namespaces'
      ? jsonResponse({ apiVersion: 'anotify/v1', kind: 'NamespaceList', items: [
        { metadata: { name: 'default' }, status: { stats: { tasksByPhase: { failed: 2 } } } },
        { metadata: { name: 'prod', displayName: 'Prod' }, status: { stats: { tasksByPhase: { failed: 0 } } } },
      ] })
      : jsonResponse({ apiVersion: 'anotify/v1', kind: 'List', items: [] }) });
  const doc = run.sandbox.document, ids = new Map(), timers = [], assigned = [];
  function element(tag) {
    const n = fakeNode(tag), set = n.setAttribute, listeners = [];
    n.setAttribute = (key, value) => {
      set(key, value);
      if (key === 'id') { n.id = String(value); ids.set(n.id, n); }
      if (key === 'class') n.className = String(value);
      if (key.startsWith('data-')) n.dataset[key.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase())] = String(value);
    };
    n.addEventListener = (type, callback) => { if (type === 'click') listeners.push(callback); };
    n.click = () => { for (const callback of listeners) callback({}); };
    n.append = (...children) => { for (const child of children) if (child != null) { n.children.push(child); if (typeof child === 'object') child.parentElement = n; } };
    n.appendChild = child => { n.append(child); return child; };
    return n;
  }
  doc.createElement = element; doc.createElementNS = (_, tag) => element(tag);
  doc.createDocumentFragment = () => element('fragment');
  const main = element('main'); main.setAttribute('id', 'page-main');
  doc.body.append(main);
  doc.getElementById = id => ids.get(id) || null;
  run.sandbox.AnotifyI18n = { 'scope.all_namespaces': '全部命名空间', 'scope.all_sub': '聚合全部命名空间' };
  run.sandbox.URL = URL;
  run.sandbox.location.assign = url => assigned.push(String(url));
  const listeners = new Map();
  const listenersOf = type => listeners.get(type) || [];
  run.sandbox.addEventListener = (type, fn) => {
    if (typeof fn !== 'function') return;
    listeners.set(type, listenersOf(type).concat([fn]));
  };
  run.sandbox.removeEventListener = (type, fn) => {
    listeners.set(type, listenersOf(type).filter(item => item !== fn));
  };
  const fire = (type, event) => {
    for (const fn of listenersOf(type).slice()) fn(event);
  };
  run.sandbox.IntersectionObserver = class { observe() {} disconnect() {} };
  run.sandbox.setInterval = fn => { const id = setInterval(fn, 100000); timers.push(id); return id; };
  return { run, ids, doc, assigned, timers, fire, listeners };
}

async function settleBell(harness) {
  for (let i = 0; i < 40 && (harness.ids.get('notify-bell')?.dataset?.failed == null); i++) await new Promise(setImmediate);
  const bell = harness.ids.get('notify-bell');
  assert.ok(bell, '顶栏必须有通知铃');
  return bell;
}

test('#1063 通知铃：落点是阻塞任务页，不是全量事件流', async () => {
  const h = await layoutHarness();
  try {
    h.run.A.mountLayout({ active: 'index' });
    const bell = await settleBell(h);
    assert.equal(bell.dataset.failed, '2');
    bell.click();
    assert.equal(String(h.run.sandbox.location.href), 'orphans.html?view=failed', '铃铛落点必须是失败任务视图');
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1085 通知铃 / 面包屑：全部模式的落点带 ?namespace=*，范围行写全部命名空间', async () => {
  const h = await layoutHarness({ search: '?namespace=*' });
  try {
    h.run.A.mountLayout({ active: 'orphans', scopeAll: true, scopeAllActive: true });
    const bell = await settleBell(h);
    assert.equal(bell.dataset.failed, '2', '全部模式的失败计数是各 ns 求和（`*` 口径）');
    const crumb = h.ids.get('scope-crumb');
    assert.ok(crumb, '顶栏必须有范围行 #scope-crumb');
    assert.equal(String(crumb.textContent), '全部命名空间', '全部模式的范围行必须说「全部命名空间」');
    assert.equal(crumb.dataset.ns, '*', '范围行的 data-ns 是契约锚点（D5）');
    bell.click();
    assert.equal(String(h.run.sandbox.location.href), 'orphans.html?view=failed&namespace=*', '全部模式的铃铛必须带上失败视图与全部范围');
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1085 选择器：已处于全部模式时点「全部命名空间」保持 ?namespace=*，选具体 ns 照旧导航', async () => {
  const h = await layoutHarness({ search: '?namespace=*', storage: { 'anotify.scope': JSON.stringify({ namespace: 'prod' }) } });
  try {
    h.run.sandbox.location.href = 'https://anotify.test/orphans.html?namespace=*';
    h.run.A.mountLayout({ active: 'orphans', scopeAll: true, scopeAllActive: true });
    let all = null;
    for (let i = 0; i < 40 && !all; i++) {
      await new Promise(setImmediate);
      all = b2Find(h.doc.getElementById('scope-switcher'), n => n.getAttribute && n.getAttribute('data-ns-id') === '*')[0] || null;
    }
    assert.ok(all, '全部模式的选择器必须有 [data-ns-id="*"] 这一项');
    assert.equal(all.getAttribute('aria-checked'), 'true', '全部模式下这一项必须是选中态');
    all.click();
    await new Promise(setImmediate);
    assert.deepEqual(h.assigned, [], '已经处于全部模式时点它必须幂等：不导航、不删 ?namespace=*');
    assert.equal(JSON.parse(h.run.store.get('anotify.scope')).namespace, 'prod', '全部模式一个字节都不落盘（D1）');
    const prod = b2Find(h.doc.getElementById('scope-switcher'), n => n.getAttribute && n.getAttribute('data-ns-id') === 'prod')[0];
    assert.ok(prod, '选择器必须列出具体命名空间');
    prod.click();
    assert.equal(h.assigned.length, 1, '选具体 ns 必须照旧整页导航（URL 是唯一真源）');
    assert.match(h.assigned[0], /namespace=prod/);
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1220 顶栏/页脚：副标题与“分组”两个通道都不再渲染，只留页面名与一句版权', async () => {
  const h = await layoutHarness();
  try {
    h.run.A.mountLayout({ active: 'index', title: '总览', subtitle: '事件流一览' });
    const shell = h.ids.get('app-shell');
    assert.ok(shell, '外壳已挂载');
    const cls = (n) => String(n.className || '').split(/\s+/);
    const topbar = b2Find(shell, n => cls(n).includes('app-topbar'))[0];
    assert.ok(topbar, '顶栏已挂载');
    assert.equal(b2Find(topbar, n => cls(n).includes('app-topbar-sub')).length, 0, '顶栏不再有副标题（传了 subtitle 也不渲染）');
    assert.equal(b2Find(topbar, n => cls(n).includes('app-topbar-group') || cls(n).includes('app-topbar-sep')).length, 0, '顶栏不再用一行小字重复侧栏分组');
    assert.equal(b2Find(topbar, n => String(n.tagName).toLowerCase() === 'h1').map(n => String(n.textContent)).join(), '总览', '顶栏 h1 就是页面名');
    const crumbText = String(h.ids.get('scope-crumb').textContent ?? '');
    assert.equal(crumbText.includes('·'), false, '范围锚点不再与分组名拼成「分组 · 范围」');
    const footer = b2Find(shell, n => cls(n).includes('app-footer'))[0];
    assert.ok(footer, '页脚已挂载');
    assert.equal(String(footer.textContent), 'Anotify · MIT License', '页脚只剩版权与许可，不再附标语');
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1220 通道不再长回来：页面没有 .page-sub，首页标题是常量页面名，页脚四语言一致', () => {
  const pagesDir = path.join(ROOT, 'web-src/pages');
  const offenders = [];
  for (const name of readdirSync(pagesDir).filter(f => f.endsWith('.html'))) {
    const text = readFileSync(path.join(pagesDir, name), 'utf8');
    if (/class\s*=\s*"[^"]*\bpage-sub\b/.test(text)) offenders.push(name);
    if (/\bclass\s*:\s*["'][^"']*\bpage-sub\b/.test(text)) offenders.push(name + '(el)');
  }
  assert.deepEqual(offenders, [], '21 页的 .page-sub（含运行时拼的那四处）全部删除');
  const partials = readFileSync(path.join(ROOT, 'web/partials.js'), 'utf8');
  assert.equal(/\bapp-topbar-sub\b/.test(partials), false, 'partials.js 不再生成顶栏副标题');
  assert.equal(/\bsubtitle\b/i.test(partials), false, 'mountLayout 不再有 subtitle 选项（否则删页面只会把副标题挪到顶栏）');
  const index = readFileSync(path.join(pagesDir, 'index.html'), 'utf8');
  assert.equal(/id="greeting"|summary-line/.test(index), false, '首页标题是常量页面名，不再有问候语与摘要行');
  assert.match(index, /<h2 class="page-title">\{\{t "index\.title"\}\}<\/h2>/, '首页 h2 渲染 index.title');
  const want = { 'zh-CN': 'Anotify · MIT License', en: 'Anotify · MIT License', ja: 'Anotify · MIT License', es: 'Anotify · Licencia MIT' };
  for (const [lang, text] of Object.entries(want)) {
    const yaml = readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8');
    const line = yaml.split('\n').find(l => /^\s+copyright: /.test(l));
    assert.equal(line.trim(), `copyright: ${text}`, `${lang} 页脚不能把标语再加回来`);
    const login = yaml.split('\n').find(l => /^\s+login_copyright: /.test(l));
    assert.equal(/私有化|Self-hosted|セルフホスト|datos solo|Passkey/.test(login), false, `${lang} 登录页脚同样只留版权与许可`);
  }
});

test('#1085 orphans: ?namespace=* 原样进请求，布局画成全部命名空间；单 ns / 裸 URL 行为不变', async () => {
  const layouts = [];
  const orphanPage = (search, options) => b2Page('orphans', search, run => {
    run.A.mountLayout = opts => layouts.push(opts);
    run.sandbox.document.getElementById('orp-age').value = '120';
  }, options);
  const storedProd = { storage: { 'anotify.scope': JSON.stringify({ namespace: 'prod' }) } };
  const all = await orphanPage('?namespace=*', storedProd);
  const allCall = all.calls.filter(c => String(c.url).includes('/v1/orphans')).at(-1);
  assert.match(allCall.url, /namespace=\*/, '?namespace=* 必须原样进请求（URL 胜过 localStorage 里的旧单 ns）');
  assert.equal(layouts[0].scopeAll, true, '全部模式必须让布局渲染「全部命名空间」这一项');
  assert.equal(layouts[0].scopeAllActive, true, '全部模式必须选中「全部命名空间」（面包屑/切换器同源）');
  const allRows = b2Find(all.get('orp-list'), n => String(n.className || '').includes('orp-id'));
  assert.ok(allRows.length, '全部模式必须真的列出孤儿任务');
  assert.ok(all.calls.some(c => String(c.url).endsWith('/v1/namespaces')), '全部模式必须拉 /v1/namespaces 把 namespaceId 映射成 slug');
  assert.ok(allRows.every(n => n.tagName === 'A'), '全部模式任务 ID 必须链到所属命名空间的任务详情');
  const hrefOf = n => String(n.href || n.getAttribute('href') || '');
  const allHrefs = allRows.map(hrefOf);
  assert.ok(allHrefs.includes('task.html?namespace=default&id=tsk_mock_5&from=orphans'), '默认 ns 行链到 default 的详情');
  assert.ok(allHrefs.includes('task.html?namespace=prod&id=tsk_mock_9&from=orphans'), 'prod 行链到 prod 的详情');
  const single = await orphanPage('?namespace=default', storedProd);
  const singleCall = single.calls.filter(c => String(c.url).includes('/v1/orphans')).at(-1);
  assert.match(singleCall.url, /namespace=default/);
  assert.equal(layouts[1].scopeAll, false, '单 ns 模式的选择器 DOM 与今天逐字不变');
  assert.equal(layouts[1].scopeAllActive, false);
  const singleRows = b2Find(single.get('orp-list'), n => String(n.className || '').includes('orp-id'));
  assert.ok(singleRows.length, '单 ns 模式必须照旧列出孤儿任务');
  assert.ok(singleRows.every(n => n.tagName === 'A' && /namespace=default/.test(String(n.href || n.getAttribute('href')))), '单 ns 的行必须链到本 ns 的任务详情');
  const bare = await orphanPage('', storedProd);
  const bareCall = bare.calls.filter(c => String(c.url).includes('/v1/orphans')).at(-1);
  assert.match(bareCall.url, /namespace=prod/, '裸 URL 仍按持久化范围取数（既有行为不变）');
  assert.equal(layouts[2].scopeAll, false);
});

test('#1280 orphans 失败视图：?view=failed 列真实失败任务，不再请求 /v1/orphans', async () => {
  const run = await b2Page('orphans', '?namespace=default&view=failed');
  const failedCall = run.calls.filter(c => /\/v1\/namespaces\/default\/tasks\?/.test(String(c.url))).at(-1);
  assert.ok(failedCall, '失败视图必须读取任务列表');
  assert.match(String(failedCall.url), /[?&]status=failed(&|$)/, '失败视图必须用服务端 status=failed 过滤');
  assert.match(String(failedCall.url), /[?&]limit=500(&|$)/, '失败视图应一次取足 500 条');
  assert.equal(run.calls.some(c => String(c.url).includes('/v1/orphans')), false, '失败视图不得继续请求只列 pending 的 /v1/orphans');
  const direct = await run.req('/v1/namespaces/default/tasks?status=failed&limit=500');
  assert.equal(direct.status, 200);
  assert.deepEqual(direct.body.items.map(i => i.metadata.name), ['tsk_mock_4'], 'mock 的 status 过滤必须与真实服务一致');
  assert.match(String(run.get('orp-summary').textContent), /失败任务\s*1\s*条/, '摘要必须写出失败任务条数');
  const rows = b2Find(run.get('orp-list'), n => String(n.className || '').includes('orp-id'));
  assert.equal(rows.length, 1, '只列 failed，不把同 ns 的 pending/succeeded 混进来');
  assert.equal(rows[0].textContent, 'tsk_mock_4');
  assert.equal(rows[0].tagName, 'A');
  assert.match(String(rows[0].href || rows[0].getAttribute('href')), /task\.html\?namespace=default&id=tsk_mock_4&from=orphans/);
  const listText = b2Text(run.get('orp-list'));
  assert.match(listText, /run-tests@3/);
  assert.match(listText, /max_attempts_exceeded/);
  assert.match(listText, /script_failed/);
  assert.equal(run.get('orp-tab-failed').getAttribute('aria-pressed'), 'true');
  assert.equal(run.get('orp-tab-pending').getAttribute('aria-pressed'), 'false');
  assert.equal(run.get('orp-age-wrap').hidden, true, '失败视图不显示只作用于 pending 的时间窗');
});

test('#1280 orphans 页签切换：写回 URL 并重新取对应视图，空态与错误态都收口 busy', async () => {
  const urls = [];
  const run = await b2Page('orphans', '?namespace=default', ({ sandbox }) => {
    sandbox.history = {
      replaceState: (_state, _title, url) => {
        const written = String(url);
        urls.push(written);
        const at = written.indexOf('?');
        sandbox.location.search = at >= 0 ? written.slice(at) : '';
      },
    };
  });
  assert.ok(run.calls.some(c => String(c.url).includes('/v1/orphans')), '默认仍是阻塞任务视图');
  await run.get('orp-tab-failed').fire('click');
  await run.settle();
  assert.match(urls.at(-1), /[?&]view=failed(&|$)/, '切到失败视图必须写进 URL');
  assert.ok(run.calls.some(c => /\/v1\/namespaces\/default\/tasks\?status=failed/.test(String(c.url))), '切页签后必须重新取失败任务');
  assert.equal(run.get('orp-age-wrap').hidden, true);
  assert.equal(run.get('orp-tab-failed').getAttribute('aria-pressed'), 'true');
  await run.get('orp-tab-pending').fire('click');
  await run.settle();
  assert.equal(/[?&]view=failed(&|$)/.test(urls.at(-1)), false, '回到默认视图时移除默认参数');
  assert.equal(run.get('orp-age-wrap').hidden, false);
  assert.equal(run.get('orp-tab-pending').getAttribute('aria-pressed'), 'true');
  assert.ok(run.calls.filter(c => String(c.url).includes('/v1/orphans')).length >= 2);

  const empty = await b2Page('orphans', '?namespace=prod&view=failed');
  assert.match(String(empty.get('orp-summary').textContent), /失败任务\s*0\s*条/);
  const emptyNode = b2Find(empty.get('orp-list'), n => String(n.className || '').split(/\s+/).includes('empty-title'))[0];
  assert.ok(emptyNode, '没有失败任务时必须走共享空态');
  assert.match(String(emptyNode.textContent), /没有失败任务/);

  const broken = await b2Page('orphans', '?namespace=default&view=failed', r => {
    const api = r.A.api;
    r.A.api = (url, opts) => String(url).includes('/tasks?status=failed')
      ? Promise.reject(new Error('tasks offline'))
      : api(url, opts);
  });
  assert.equal(broken.get('orp-refresh').disabled, false, '失败路径必须把刷新按钮恢复可点');
  assert.equal(broken.get('orp-list').getAttribute('aria-busy'), null, '失败路径必须摘掉 aria-busy');
  assert.ok(broken.get('orp-list').children.length, '失败路径必须渲染可重试错误节点');
  assert.match(b2Text(broken.get('orp-list')), /tasks offline/);
});

test('#1280 orphans 失败视图全部模式：逐个命名空间取 failed 并汇总，不用非法的 * 路径', async () => {
  const run = await b2Page('orphans', '?view=failed&namespace=*', ({ Mock }) => {
    Mock.state.tasks.push({
      ns: 'prod',
      name: 'tsk_mock_12',
      traceUID: 'trace_mock_t2',
      capability: 'run-tests',
      capabilityVersion: 3,
      params: {},
      phase: 'failed',
      attempt: 2,
      maxAttempts: 3,
      nodeName: 'anode-1',
      instanceId: 1,
      startedAt: new Date(Date.now() - 120000).toISOString(),
      finishedAt: new Date(Date.now() - 60000).toISOString(),
      createdAt: new Date(Date.now() - 1000).toISOString(),
      envDiagnostics: [],
      result: { summary: 'failed in prod', artifacts: [], error: { reason: 'script_failed', message: 'prod boom' } },
      attempts: [],
    });
  });
  const taskCalls = run.calls.map(c => String(c.url)).filter(u => /\/tasks(\?|$)/.test(u));
  assert.ok(taskCalls.some(u => u.includes('/v1/namespaces/default/tasks?status=failed')), '必须逐 ns 取 default 的失败任务');
  assert.ok(taskCalls.some(u => u.includes('/v1/namespaces/prod/tasks?status=failed')), '必须逐 ns 取 prod 的失败任务');
  assert.equal(taskCalls.some(u => u.includes('/v1/namespaces/*/tasks')), false, '真实任务列表接口不接受 * 路径，不得请求');
  const rows = b2Find(run.get('orp-list'), n => String(n.className || '').includes('orp-id'));
  assert.deepEqual(rows.map(n => n.textContent).sort(), ['tsk_mock_12', 'tsk_mock_4'], '必须汇总各 ns 的失败任务');
  const hrefs = rows.map(n => String(n.href || n.getAttribute('href')));
  assert.ok(hrefs.some(h => /namespace=default&id=tsk_mock_4/.test(h)));
  assert.ok(hrefs.some(h => /namespace=prod&id=tsk_mock_12/.test(h)));
  assert.match(b2Text(run.get('orp-list')), /prod boom/);
  assert.match(String(run.get('orp-summary').textContent), /失败任务\s*2\s*条/);
});

function resumeMemory(harness) {
  const mem = new Map();
  harness.run.sandbox.sessionStorage = {
    getItem: k => (mem.has(k) ? mem.get(k) : null),
    setItem: (k, v) => mem.set(k, String(v)),
    removeItem: k => mem.delete(k),
  };
  return mem;
}

function resumeSim(h, { height, viewport = 800 }) {
  const sim = { viewport, height, y: 0, calls: [] };
  h.run.sandbox.innerHeight = viewport;
  sim.grow = tall => {
    sim.height = tall;
    h.doc.documentElement.scrollHeight = tall;
    h.doc.body.scrollHeight = tall;
  };
  sim.grow(height);
  h.run.sandbox.scrollTo = (_x, y) => {
    const max = Math.max(0, sim.height - sim.viewport);
    sim.y = Math.min(Math.max(0, Number(y) || 0), max);
    h.run.sandbox.scrollY = sim.y;
    sim.calls.push(sim.y);
  };
  sim.reset = () => {
    sim.y = 0;
    sim.calls.length = 0;
    h.run.sandbox.scrollY = 0;
  };
  return sim;
}

function resumeLocation(h, pathname, search) {
  const location = h.run.sandbox.location;
  location.pathname = pathname;
  location.search = search || '';
  location.href = 'https://anotify.test' + pathname + (search || '');
  h.run.sandbox.URLSearchParams = URLSearchParams;
  h.run.sandbox.history = {
    replaceState: (_state, _title, url) => {
      const parsed = new URL(String(url), 'https://anotify.test');
      location.pathname = parsed.pathname;
      location.search = parsed.search;
      location.href = parsed.href;
    },
  };
  return location;
}

test('#1111 切范围整页重载：数据撑高文档后滚动位真的落回，焦点回到重载前那个控件', async () => {
  const h = await layoutHarness();
  try {
    const mem = resumeMemory(h);
    const location = resumeLocation(h, '/trace.html', '?namespace=default&id=tsk_1');
    const sim = resumeSim(h, { height: 800 });
    h.run.sandbox.scrollY = 640;
    const focused = [];
    const retry = h.doc.createElement('button');
    retry.setAttribute('id', 'trace-retry');
    retry.focus = () => focused.push('trace-retry');
    h.doc.body.append(retry);
    h.doc.activeElement = retry;

    h.run.A.switchScope('prod');
    assert.equal(location.reloaded, true, '切范围仍必须整页重载（URL 是唯一真源）');
    const rec = JSON.parse(mem.get('anotify.reload.resume'));
    assert.equal(rec.scrollY, 640, '重载前必须记下滚动位');
    assert.deepEqual(rec.focus, { id: 'trace-retry' }, '重载前必须记下焦点锚点');
    assert.equal(rec.url, '/trace.html?namespace=prod&id=tsk_1', '续位记录认的是重载后的 URL（换 ns 后仍能对上）');
    assert.equal(rec.nav, 'reload', 'switchScope 的落点是 reload，取消判据靠它');

    sim.reset();
    h.run.sandbox.performance = { getEntriesByType: () => [{ type: 'reload' }] };
    retry.hidden = true;
    h.doc.activeElement = h.doc.body;
    h.run.A.mountLayout({ active: 'trace' });
    await new Promise(resolve => setTimeout(resolve, 60));
    assert.ok(sim.calls.length, 'mountLayout 后必须尝试滚回原来的位置');
    assert.ok(sim.calls.every(y => y === 0), '解析期只有一屏高：scrollTo 被浏览器截断到 0，实际：' + JSON.stringify(sim.calls));
    assert.deepEqual(focused, [], '目标还在 hidden 容器里时焦点不许丢回 body');

    retry.hidden = false;
    sim.grow(4000);
    await new Promise(resolve => setTimeout(resolve, 320));
    assert.equal(sim.y, 640, '数据撑高文档后的重试必须真的滚到 640，而不是只把参数传进去');
    assert.deepEqual(focused, ['trace-retry'], '焦点回到切换前那个控件，不是回落 body');
    assert.equal(mem.has('anotify.reload.resume'), false, '续位记录是一次性的：恢复后即删');
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1111 焦点锚点第二级：没有 id 时按行键 + data-act 找回同一个控件（页面渲染完成后可显式再叫一次）', async () => {
  const h = await layoutHarness();
  try {
    const mem = resumeMemory(h);
    resumeLocation(h, '/tasks.html', '');
    h.run.sandbox.scrollY = 0;
    const row = h.doc.createElement('div');
    row.setAttribute('data-task', 'tsk_9');
    const act = h.doc.createElement('button');
    act.setAttribute('data-act', 'retry');
    act.parentElement = row;
    h.doc.body.append(row);
    h.doc.activeElement = act;

    h.run.A.switchScope('prod');
    const rec = JSON.parse(mem.get('anotify.reload.resume'));
    assert.deepEqual(rec.focus, { row: { attr: 'data-task', key: 'tsk_9' }, act: 'retry' }, '行里的控件必须记成行键 + data-act，实际：' + JSON.stringify(rec.focus));

    const focused = [];
    const other = h.doc.createElement('div');
    other.setAttribute('data-task', 'tsk_1');
    const rowAgain = h.doc.createElement('div');
    rowAgain.setAttribute('data-task', 'tsk_9');
    const actAgain = h.doc.createElement('button');
    actAgain.setAttribute('data-act', 'retry');
    actAgain.focus = () => focused.push('row-key');
    actAgain.parentElement = rowAgain;
    h.doc.activeElement = h.doc.body;
    h.run.A.mountLayout({ active: 'tasks' });
    await new Promise(resolve => setTimeout(resolve, 40));
    assert.deepEqual(focused, [], '行还没渲染出来时不能乱点焦点');

    h.doc.body.querySelectorAll = sel => (sel === '[data-task]' ? [other, rowAgain] : []);
    rowAgain.querySelectorAll = sel => (sel === '[data-act]' ? [actAgain] : []);
    assert.equal(h.run.A.restoreResumeSpot(), true, '渲染完成处可以显式再叫一次恢复');
    await new Promise(resolve => setTimeout(resolve, 20));
    assert.deepEqual(focused, ['row-key'], '行键 + data-act 必须找回同一行里的同一个动作');
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1111 焦点锚点第三级：没有 id 也没有行键时按结构路径找回', async () => {
  const h = await layoutHarness();
  try {
    const mem = resumeMemory(h);
    resumeLocation(h, '/tasks.html', '');
    h.run.sandbox.scrollY = 0;
    const filler = h.doc.createElement('div');
    const holder = h.doc.createElement('div');
    const deep = h.doc.createElement('button');
    holder.append(deep);
    holder.parentElement = h.doc.body;
    h.doc.body.append(filler, holder);
    h.doc.activeElement = deep;

    h.run.A.switchScope('prod');
    const rec = JSON.parse(mem.get('anotify.reload.resume'));
    const path = String(rec.focus.path || '');
    assert.match(path, /^div:\d+>button:0$/, '结构路径是 tag:index 链，实际：' + path);

    const focused = [];
    const main = h.doc.getElementById('page-main');
    const rebuilt = h.doc.createElement('div');
    const deepAgain = h.doc.createElement('button');
    deepAgain.focus = () => focused.push('path');
    rebuilt.append(deepAgain);
    h.doc.body.children.length = 0;
    h.doc.body.append(main, rebuilt);
    h.doc.activeElement = h.doc.body;
    h.run.A.mountLayout({ active: 'tasks' });
    await new Promise(resolve => setTimeout(resolve, 60));
    assert.deepEqual(focused, ['path'], '结构路径必须还原到同一个位置上的控件');
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1111 跨标签切范围：有未保存改动时不强制重载，保存后才跟随', async () => {
  const h = await layoutHarness({ storage: { 'anotify.scope': JSON.stringify({ namespace: 'default' }) } });
  try {
    const mem = resumeMemory(h);
    const location = resumeLocation(h, '/events.html', '?namespace=default');
    resumeSim(h, { height: 4000 });
    h.run.sandbox.scrollY = 300;
    h.run.A.mountLayout({ active: 'events' });
    let dirty = true;
    const release = h.run.A.guardUnload(() => dirty);
    assert.equal(typeof h.run.A.hasUnsavedWork, 'function', 'hasUnsavedWork 是共享 helper');
    assert.equal(h.run.A.hasUnsavedWork(), true, '有未保存改动的页面必须能被外壳查到');

    h.run.store.set('anotify.scope', JSON.stringify({ namespace: 'prod' }));
    h.fire('storage', { key: 'anotify.scope', newValue: JSON.stringify({ namespace: 'prod' }) });
    assert.equal(location.reloaded, false, '有未保存改动时不得强制重载');
    assert.equal(mem.has('anotify.reload.resume'), false, '没重载就不该留下续位记录');
    const host = h.ids.get('anotify-toast-host');
    assert.ok(host, 'defer 时必须给用户一条提示');
    assert.match(String(host.children[0].children[1].textContent), /保存或放弃/, '草稿被取消时没有可保存的东西：文案要允许放弃');
    assert.equal(host.children[0].children[0].getAttribute('style'), 'background: var(--warn)', 'defer 是 warning 级，不是成功绿点');
    assert.equal(h.run.A.scopeNamespace(), 'default', 'defer 期间外壳口径仍是旧 ns');
    assert.equal(h.run.A.readScope().namespace, 'prod', '磁盘上的 scope 已经是新 ns：这页的链接/请求必须读 scopeNamespace');

    release();
    assert.equal(h.run.A.hasUnsavedWork(), false, 'guard 释放后不再算脏');
    h.fire('storage', { key: 'anotify.scope', newValue: JSON.stringify({ namespace: 'prod' }) });
    assert.equal(location.reloaded, true, '没有未保存改动时照旧整页跟随');
    assert.equal(location.search, '?namespace=prod', '刷新前先把 ?namespace= 改成新 ns，否则 adoptUrlNamespace 会把它顶回旧值');
    const rec = JSON.parse(mem.get('anotify.reload.resume'));
    assert.equal(rec.scrollY, 300, '跟随重载同样要续位');
    assert.equal(rec.url, '/events.html?namespace=prod', '续位记录的落点就是改完的 URL');
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1111 跨标签 storage：同 ns 早退、畸形值不猜、无 sessionStorage 不炸', async () => {
  const h = await layoutHarness({ storage: { 'anotify.scope': JSON.stringify({ namespace: 'default' }) } });
  try {
    const mem = resumeMemory(h);
    const location = resumeLocation(h, '/events.html', '?namespace=default');
    h.run.sandbox.scrollY = 200;
    h.run.A.mountLayout({ active: 'events' });

    h.fire('storage', { key: 'anotify.scope', newValue: JSON.stringify({ namespace: 'default' }) });
    assert.equal(location.reloaded, false, '同 ns 的 storage 事件必须早退');
    assert.equal(mem.has('anotify.reload.resume'), false);

    h.fire('storage', { key: 'anotify.scope', newValue: '{' });
    assert.equal(location.reloaded, false, '畸形 newValue 不猜，本页保持现状');

    h.fire('storage', { key: 'anotify.other', newValue: JSON.stringify({ namespace: 'prod' }) });
    assert.equal(location.reloaded, false, '不是 scope 键的事件一律忽略');

    delete h.run.sandbox.sessionStorage;
    assert.doesNotThrow(() => h.run.A.switchScope('prod'), 'sessionStorage 不可用（隐私模式）时照样能重载');
    assert.equal(location.reloaded, true);
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1111 选择器导航（navigateKeepingQuery）也存续位，认的是导航目标 URL', async () => {
  const h = await layoutHarness({ search: '?namespace=*', storage: { 'anotify.scope': JSON.stringify({ namespace: 'default' }) } });
  try {
    const mem = resumeMemory(h);
    resumeLocation(h, '/index.html', '?namespace=*');
    h.run.sandbox.scrollY = 420;
    h.run.A.mountLayout({ active: 'index', scopeAll: true, scopeAllActive: true });
    let prod = null;
    for (let i = 0; i < 40 && !prod; i++) {
      await new Promise(setImmediate);
      prod = b2Find(h.doc.getElementById('scope-switcher'), n => n.getAttribute && n.getAttribute('data-ns-id') === 'prod')[0] || null;
    }
    assert.ok(prod, '选择器必须列出具体命名空间');
    prod.click();
    assert.equal(h.assigned.length, 1, '选具体 ns 必须整页导航');
    assert.equal(h.assigned[0], 'https://anotify.test/index.html?namespace=prod');
    const rec = JSON.parse(mem.get('anotify.reload.resume'));
    assert.equal(rec.url, '/index.html?namespace=prod', '续位记录跟着导航目标走，不是当前 location');
    assert.equal(rec.nav, 'navigate', 'location.assign 不是 reload，取消判据要能区分');
    assert.equal(rec.scrollY, 420);
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1111 被取消的重新加载留下的续位记录不劫持之后的普通导航', async () => {
  const h = await layoutHarness();
  try {
    const mem = resumeMemory(h);
    resumeLocation(h, '/trace.html', '?namespace=prod');
    const sim = resumeSim(h, { height: 4000 });
    const focused = [];
    const retry = h.doc.createElement('button');
    retry.setAttribute('id', 'trace-retry');
    retry.focus = () => focused.push('trace-retry');
    h.doc.body.append(retry);
    h.doc.activeElement = h.doc.body;
    mem.set('anotify.reload.resume', JSON.stringify({
      url: '/trace.html?namespace=prod',
      scrollY: 640,
      focus: { id: 'trace-retry' },
      nav: 'reload',
      at: Date.now(),
    }));
    h.run.sandbox.performance = { getEntriesByType: () => [{ type: 'navigate' }] };
    h.run.A.mountLayout({ active: 'trace' });
    await new Promise(resolve => setTimeout(resolve, 60));
    assert.deepEqual(sim.calls, [], '不是 reload 的导航不许跳滚');
    assert.deepEqual(focused, [], '也不许抢焦点');
    assert.equal(mem.has('anotify.reload.resume'), false, '陈旧记录当场清掉');
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1111 跨标签改了 scope 之后本页重绘：行链接仍落在这个页面数据所属的 ns', async () => {
  const caps = await b2Page('capabilities', '?namespace=prod');
  const capHref = () => b2Find(caps.get('caps-list'), n => n.getAttribute && n.getAttribute('data-act') === 'open')[0].getAttribute('href');
  assert.equal(capHref(), 'capability.html?namespace=prod&name=report.send');
  caps.sandbox.localStorage.setItem('anotify.scope', JSON.stringify({ namespace: 'staging' }));
  await caps.get('caps-search').fire('input', { target: { value: 'report' } });
  await caps.settle();
  assert.equal(capHref(), 'capability.html?namespace=prod&name=report.send', '磁盘上的 scope 被别的标签页改掉后，行链接还得跟着本页的请求口径');

  const nodes = await b2Page('nodes', '?namespace=prod');
  nodes.sandbox.localStorage.setItem('anotify.scope', JSON.stringify({ namespace: 'staging' }));
  nodes.get('nodes-search').value = 'a';
  await nodes.get('nodes-search').fire('input', { target: nodes.get('nodes-search') });
  await nodes.settle();
  const links = b2Find(nodes.get('nodes-list'), n => n.tagName === 'A' && String(n.href || '').includes('node.html?id='));
  assert.ok(links.length, '节点行必须渲染出来');
  assert.ok(links.every(n => String(n.href).endsWith('&namespace=prod')), '节点行链接同样按本页的 ns，实际：' + JSON.stringify(links.map(n => n.href)));
});

test('#1281 orphans 词表：reason 只留后端两值、等待原因词表挪到 task.v4、ConfigPending 有文案与修复入口、窗口方向纠正', () => {
  const waiting = ['waiting_for_slot', 'retry_backoff', 'waiting_for_config', 'not_deployed', 'no_eligible_node', 'waiting_for_predecessor'];
  for (const lang of LANGS) {
    const entries = parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'), lang).entries;
    for (const code of ['no_capability', 'no_online_node']) {
      assert.ok(entries.get(`orphans.reason.${code}`)?.value, `${lang} 缺 orphans.reason.${code}`);
    }
    for (const code of waiting) {
      assert.equal(entries.has(`orphans.reason.${code}`), false, `${lang} 的 orphans.reason 不应再留等待原因词 ${code}`);
      assert.ok(entries.get(`task.v4.waiting_reason.${code}`)?.value, `${lang} 缺 task.v4.waiting_reason.${code}`);
    }
    assert.ok(entries.get('orphans.node_reason.ConfigPending')?.value, `${lang} 缺 ConfigPending 文案`);
    assert.ok(entries.get('orphans.fix_config')?.value, `${lang} 缺 ConfigPending 修复文案`);
    for (const key of ['orphans.win_2m', 'orphans.win_10m', 'orphans.win_1h', 'orphans.win_24h']) {
      assert.equal(/最近|Last |Últimos|直近/.test(entries.get(key)?.value || ''), false, `${lang} 的 ${key} 不能写成「最近」`);
    }
    assert.equal(/(分钟前|小时前|ago)/.test(entries.get('orphans.idle_min').value + ' ' + entries.get('orphans.idle_hour').value), false, `${lang} 的已等待时长不带「前」`);
    const truncated = entries.get('orphans.truncated')?.value || '';
    assert.equal(/调小|lower the duration|reduce el tiempo|期間を短く/.test(truncated), false, `${lang} 的截断提示不得把时间窗方向写反`);
    assert.ok(entries.get('orphans.truncated_all')?.value, `${lang} 缺 orphans.truncated_all`);
  }
  const zh = parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries;
  for (const [key, want] of [
    ['orphans.reason.no_capability', '能力已不存在'],
    ['orphans.reason.no_online_node', '没有可用节点'],
    ['orphans.node_reason.ConfigPending', '节点配置还没应用'],
    ['orphans.fix_config', '去命名空间页应用配置'],
    ['orphans.win_2m', '已卡住超过 2 分钟'],
    ['orphans.win_10m', '已卡住超过 10 分钟'],
    ['orphans.win_1h', '已卡住超过 1 小时'],
    ['orphans.win_24h', '已卡住超过 24 小时'],
    ['orphans.idle_min', '{n} 分钟'],
    ['orphans.idle_hour', '{n} 小时'],
    ['orphans.truncated', '仅显示前 {n} 条，把时长调大可看全'],
    ['orphans.truncated_all', '部分命名空间仅显示前 {n} 条，把时长调大可看全'],
  ]) assert.equal(zh.get(key).value, want, key);
});

test('#1281 orphans 全部模式：namespaceId 映射 slug、行带 #ns 徽标、任务链接与修复链接照常给', async () => {
  const page = await b2Page('orphans', '?namespace=*');
  const hrefOf = n => String(n.href || n.getAttribute('href') || '');
  assert.ok(page.calls.some(c => String(c.url).endsWith('/v1/namespaces')), '全部模式必须把 namespaceId 映射成 slug');
  const allRows = b2Find(page.get('orp-list'), n => /(^|\s)orp-row(\s|$)/.test(String(n.className || '')) && n.dataset && n.dataset.task);
  assert.ok(allRows.length >= 3, '全部模式必须跨命名空间列出孤儿任务');
  const rowOf = id => allRows.find(r => r.dataset.task === id);
  const row5 = rowOf('tsk_mock_5');
  assert.ok(row5, 'default 的 tsk_mock_5 必须在全部模式出现');
  assert.equal(row5.dataset.ns, 'default', '行上挂解析出的命名空间 slug');
  const badge5 = b2Find(row5, n => /\bbadge\b/.test(String(n.className || '')))[0];
  assert.ok(badge5, '全部模式行内必须有命名空间徽标');
  assert.equal(b2Text(badge5).trim(), '#default');
  const link5 = b2Find(row5, n => /\borp-id\b/.test(String(n.className || '')))[0];
  assert.equal(link5.tagName, 'A', '全部模式任务 ID 必须可点');
  assert.equal(hrefOf(link5), 'task.html?namespace=default&id=tsk_mock_5&from=orphans');
  const fix5 = b2Find(row5, n => n.tagName === 'A' && /\bbtn\b/.test(String(n.className || '')))[0];
  assert.ok(fix5, '全部模式仍必须给修复链接');
  assert.equal(hrefOf(fix5), 'nodes.html');
  const row9 = rowOf('tsk_mock_9');
  assert.ok(row9, 'prod 的 tsk_mock_9 必须在全部模式出现');
  assert.equal(row9.dataset.ns, 'prod');
  assert.equal(b2Text(b2Find(row9, n => /\bbadge\b/.test(String(n.className || '')))[0]).trim(), '#prod');
  assert.equal(hrefOf(b2Find(row9, n => /\borp-id\b/.test(String(n.className || '')))[0]), 'task.html?namespace=prod&id=tsk_mock_9&from=orphans');
});

test('#1281 orphans 全部模式：真实 reason/nodeReason 显示人话，ConfigPending 链到命名空间页，未解析命名空间不伪造深链', async () => {
  const hrefOf = n => String(n.href || n.getAttribute('href') || '');
  const zh = Object.fromEntries([...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries].map(([k, v]) => [k, v.value]));
  const page = await b2Page('orphans', '?namespace=*', run => {
    run.sandbox.AnotifyI18n = zh;
    const inner = run.A.api;
    run.A.api = async (url, opts) => {
      const u = String(url);
      if (u.startsWith('/v1/orphans')) {
        return {
          orphans: [
            { id: 'tsk_cfg', namespaceId: 'ns_mock_prod', capability: 'run-tests', version: 1, idleSec: 600, reason: 'no_online_node', nodeReason: 'ConfigPending' },
            { id: 'tsk_nocap', namespaceId: 'ns_mock_default', capability: 'gone', version: 1, idleSec: 300, reason: 'no_capability' },
            { id: 'tsk_nocap_missing', namespaceId: 'ns_missing', capability: 'gone', version: 1, idleSec: 300, reason: 'no_capability' },
            { id: 'tsk_unknown', namespaceId: 'ns_missing', capability: 'run-tests', version: 1, idleSec: 7200, reason: 'no_online_node', nodeReason: 'NotDeployed' },
          ],
          count: 3,
          olderThan: 120,
          namespace: '*',
          allScopes: true,
          hint: '',
        };
      }
      if (u === '/v1/namespaces') {
        return {
          apiVersion: 'anotify/v1',
          kind: 'NamespaceList',
          metadata: {},
          items: [
            { metadata: { name: 'default', uid: 'ns_mock_default' } },
            { metadata: { name: 'prod', uid: 'ns_mock_prod' } },
          ],
        };
      }
      return inner(url, opts);
    };
  });
  const rows = b2Find(page.get('orp-list'), n => /(^|\s)orp-row(\s|$)/.test(String(n.className || '')) && n.dataset && n.dataset.task);
  const rowOf = id => rows.find(r => r.dataset.task === id);
  const cfg = rowOf('tsk_cfg');
  assert.ok(cfg, 'ConfigPending 行必须渲染');
  assert.match(b2Text(cfg), /没有可用节点/, 'no_online_node 显示人话');
  assert.equal(b2Text(cfg).includes('no_online_node'), false, 'reason 原码不得露出');
  assert.match(b2Text(cfg), /节点配置还没应用/);
  const cfgFix = b2Find(cfg, n => n.tagName === 'A' && /\bbtn\b/.test(String(n.className || '')))[0];
  assert.ok(cfgFix, 'ConfigPending 必须有修复链接');
  assert.equal(cfgFix.textContent, '去命名空间页应用配置');
  assert.equal(hrefOf(cfgFix), 'namespace.html?name=prod');
  const nocap = rowOf('tsk_nocap');
  assert.match(b2Text(nocap), /能力已不存在/);
  assert.equal(b2Text(nocap).includes('no_capability'), false);
  assert.equal(hrefOf(b2Find(nocap, n => n.tagName === 'A' && /\bbtn\b/.test(String(n.className || '')))[0]), 'capabilities.html?namespace=default');
  const nocapMissing = rowOf('tsk_nocap_missing');
  assert.equal(hrefOf(b2Find(nocapMissing, n => n.tagName === 'A' && /\bbtn\b/.test(String(n.className || '')))[0]), 'capabilities.html');
  const unknown = rowOf('tsk_unknown');
  assert.equal(b2Text(b2Find(unknown, n => /\bbadge\b/.test(String(n.className || '')))[0]).trim(), '#ns_missing', '未解析到 slug 时徽标退回原始 id');
  assert.equal(b2Find(unknown, n => /\borp-id\b/.test(String(n.className || '')))[0].tagName, 'SPAN', '未知命名空间不伪造单 ns 深链');
  assert.equal(hrefOf(b2Find(unknown, n => n.tagName === 'A' && /\bbtn\b/.test(String(n.className || '')))[0]), 'capabilities.html');
});

test('#1281 orphans 全部模式：/v1/namespaces 失败仍渲染列表（回退原始 id、不伪造深链）且刷新按钮收回 busy', async () => {
  const page = await b2Page('orphans', '?namespace=*', run => {
    const inner = run.A.api;
    run.A.api = async (url, opts) => {
      if (String(url) === '/v1/namespaces') throw new Error('namespaces down');
      return inner(url, opts);
    };
  });
  const rows = b2Find(page.get('orp-list'), n => /(^|\s)orp-row(\s|$)/.test(String(n.className || '')) && n.dataset && n.dataset.task);
  assert.ok(rows.length >= 2, '命名空间列表失败不能吞掉孤儿列表');
  const row5 = rows.find(r => r.dataset.task === 'tsk_mock_5');
  assert.ok(row5, 'default 行仍在');
  assert.equal(row5.dataset.ns, '', '映射失败时行上没有伪造的 slug');
  assert.equal(b2Text(b2Find(row5, n => /\bbadge\b/.test(String(n.className || '')))[0]).trim(), '#ns_mock_default', '徽标退回原始 namespaceId');
  assert.equal(b2Find(row5, n => /\borp-id\b/.test(String(n.className || '')))[0].tagName, 'SPAN', '映射失败不伪造任务深链');
  assert.equal(page.get('orp-refresh').disabled, false, '刷新按钮回到可点');
  assert.equal(page.get('orp-refresh').getAttribute('aria-busy'), null, '刷新按钮摘掉 aria-busy');
});

test('#1281 orphans 文案运行态：摘要说「已卡住超过该时长」、行内「已等待 N 分钟」不带「前」', async () => {
  const zh = Object.fromEntries([...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries].map(([k, v]) => [k, v.value]));
  const page = await b2Page('orphans', '?namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = zh; });
  const summary = b2Text(page.get('orp-summary'));
  assert.match(summary, /已卡住超过该时长 2 条/, '摘要必须说明是超过所选时长的任务');
  assert.equal(summary.includes('窗口内'), false);
  const listText = b2Text(page.get('orp-list'));
  assert.match(listText, /已等待\s+\d+ 分钟/, '行内拼出「已等待 N 分钟」');
  assert.equal(/(分钟前|小时前)/.test(listText), false, '行内不得再出现「分钟前/小时前」');
});

test('#1281 orphans 截断提示：按命名空间判断截断，文案指引调大时长', async () => {
  const zh = Object.fromEntries([...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries].map(([k, v]) => [k, v.value]));
  const nsDoc = {
    apiVersion: 'anotify/v1',
    kind: 'NamespaceList',
    metadata: {},
    items: [
      { metadata: { name: 'default', uid: 'ns_mock_default' } },
      { metadata: { name: 'prod', uid: 'ns_mock_prod' } },
    ],
  };
  const rowsOf = (nsId, count, prefix) => Array.from({ length: count }, (_, i) => ({
    id: `${prefix}_${i}`, namespaceId: nsId, capability: 'run-tests', version: 1, idleSec: 600, reason: 'no_online_node', nodeReason: 'NodeOffline',
  }));
  const orphanPage = async (search, orphans) => b2Page('orphans', search, run => {
    run.sandbox.AnotifyI18n = zh;
    const inner = run.A.api;
    run.A.api = async (url, opts) => {
      const u = String(url);
      if (u.startsWith('/v1/orphans')) {
        return { orphans, count: orphans.length, olderThan: 120, namespace: search.includes('*') ? '*' : 'default', allScopes: search.includes('*'), hint: '' };
      }
      if (u === '/v1/namespaces') return nsDoc;
      return inner(url, opts);
    };
  });
  const split = await orphanPage('?namespace=*', [...rowsOf('ns_mock_default', 60, 'd'), ...rowsOf('ns_mock_prod', 40, 'p')]);
  const splitSummary = b2Text(split.get('orp-summary'));
  assert.equal(splitSummary.includes('仅显示前'), false, '每个命名空间都未达上限时不得误报截断');
  assert.match(splitSummary, /已卡住超过该时长 100 条/);
  const capped = await orphanPage('?namespace=*', [...rowsOf('ns_mock_default', 100, 'd'), ...rowsOf('ns_mock_prod', 10, 'p')]);
  const cappedSummary = b2Text(capped.get('orp-summary'));
  assert.match(cappedSummary, /部分命名空间仅显示前 100 条/);
  assert.match(cappedSummary, /把时长调大可看全/);
  assert.equal(cappedSummary.includes('调小'), false);
  const single = await orphanPage('?namespace=default', rowsOf('ns_mock_default', 100, 'd'));
  const singleSummary = b2Text(single.get('orp-summary'));
  assert.match(singleSummary, /仅显示前 100 条/);
  assert.match(singleSummary, /把时长调大可看全/);
  assert.equal(singleSummary.includes('部分命名空间'), false);
});

test('#1281 task 页复用 task.v4.waiting_reason：等待原因显示人话并保留原码', async () => {
  const zh = Object.fromEntries([...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries].map(([k, v]) => [k, v.value]));
  const page = await b2Page('task', '?namespace=default&id=tsk_mock_5', ({ sandbox }) => { sandbox.AnotifyI18n = zh; });
  const facts = b2Text(page.get('task-facts'));
  assert.match(facts, /上一次失败后正在退避/, 'waitingReason 必须按 task.v4.waiting_reason 显示人话');
  assert.match(facts, /retry_backoff/, '原始等待原因码仍保留在诊断区');
});

test('#1102 orphans 时间窗进 URL 且可恢复、任务链接带 from=orphans；任务详情按 from 分发返回目标', async () => {
  const urls = [];
  const orphanPage = search => b2Page('orphans', search, ({ sandbox }) => {
    sandbox.history = { replaceState: (_state, _title, url) => { urls.push(String(url)); } };
  });
  const deep = await orphanPage('?namespace=default&age=3600');
  assert.equal(deep.get('orp-age').value, '3600', 'URL 里的时间窗必须回填到控件（刷新/后退可恢复）');
  const deepCall = deep.calls.filter(c => String(c.url).includes('/v1/orphans')).at(-1);
  assert.match(deepCall.url, /olderThan=3600/, '取数用 URL 里的窗口，不是控件写死的默认值');

  const plain = await orphanPage('?namespace=default');
  assert.equal(plain.get('orp-age').value, '120', '没带窗口时仍是默认 120 秒');
  const plainRow = b2Find(plain.get('orp-list'), n => String(n.className || '').includes('orp-id'))[0];
  assert.match(String(plainRow.href || plainRow.getAttribute('href')), /from=orphans/, '从阻塞任务页进任务必须带来源，详情页才知道回哪');
  assert.match(String(plainRow.href || plainRow.getAttribute('href')), /[?&]id=/, '任务链接仍带 id');
  plain.get('orp-age').value = '86400';
  await plain.get('orp-age').fire('change');
  await plain.settle();
  assert.match(String(urls.at(-1)), /[?&]age=86400/, '换窗口必须写进 URL（不是只在闭包里）');
  assert.match(plain.calls.filter(c => String(c.url).includes('/v1/orphans')).at(-1).url, /olderThan=86400/);

  const fromOrphans = await b2Page('task', '?namespace=prod&id=tsk_mock_2&from=orphans');
  const orphanBack = b2Find(fromOrphans.get('msg-error'), n => n.getAttribute && n.getAttribute('data-notfound-action') === 'back')[0];
  assert.ok(orphanBack, '任务 404 仍给返回入口');
  assert.equal(orphanBack.getAttribute('href'), 'orphans.html?namespace=prod', '从阻塞任务页进来就回阻塞任务页并保留当前范围，不是一律回事件流');
  assert.equal(orphanBack.textContent, '返回阻塞任务');

  const fromEvents = await b2Page('task', '?namespace=prod&id=tsk_mock_2');
  const eventsBack = b2Find(fromEvents.get('msg-error'), n => n.getAttribute && n.getAttribute('data-notfound-action') === 'back')[0];
  assert.equal(eventsBack.getAttribute('href'), 'events.html?namespace=prod', '深链（没有来源）仍回事件流并保留当前范围');
  assert.equal(eventsBack.textContent, '返回事件流');

  const remembered = await b2Page('task', '?namespace=prod&id=tsk_mock_2&from=orphans', ({ sandbox }) => {
    sandbox.location.origin = 'https://anotify.test';
    sandbox.location.href = 'https://anotify.test/task.html?namespace=prod&id=tsk_mock_2&from=orphans';
    sandbox.sessionStorage = {
      getItem: k => k === 'anotify.list.from' ? JSON.stringify({ 'orphans.html': '/orphans.html?age=600' }) : null,
      setItem() {},
      removeItem() {},
    };
  });
  const rememberedBack = b2Find(remembered.get('msg-error'), n => n.getAttribute && n.getAttribute('data-notfound-action') === 'back')[0];
  assert.equal(rememberedBack.getAttribute('href'), '/orphans.html?age=600&namespace=prod', '返回时带回阻塞任务页上一次的窗口并保留当前范围');
});

test("F2b2 final Task action409: concurrent real cancel cannot paint abandon success; refresh shows terminal", async () => {
  const run = await b2Page('task', '?namespace=default&id=tsk_mock_5');
  const cancelled = await run.req('/v1/namespaces/default/tasks/tsk_mock_5/cancel', { method: 'POST', body: '{}' });
  assert.equal(cancelled.body.status.phase, 'cancelled');
  await run.get('task-abandon').fire('click'); await run.settle();
  assert.ok(run.get('task-action-error').children.length);
  assert.equal(run.get('task-phase').getAttribute('data-phase'), 'pending', 'No optimistic abandon terminal');
  assert.equal(run.Mock.state.tasks.find(task => task.name === 'tsk_mock_5').phase, 'cancelled');
  await run.get('msg-refresh').fire('click'); await run.settle();
  assert.equal(run.get('task-phase').getAttribute('data-phase'), 'cancelled');
  assert.equal(run.get('task-abandon').disabled, true);
});

/* F2c1: self-contained packages, pure render, atomic additive install. */
function playbookFiles(options = {}) {
	const schema = { type: "object", additionalProperties: false, required: ["project"], properties: {
		project: { type: "string", pattern: "^[a-z][a-z0-9-]*$" },
		env: { type: "string", default: "prod" },
		credential: { type: "string", writeOnly: true },
	} };
	const cap = (name, next = []) => ({ metadata: { name }, spec: { next, run: {
		entrypoint: "run.sh", files: { "run.sh": "#!/bin/sh\necho '{{values.project}} {{values.env}}'\n" },
	} } });
	const documents = {
		"playbook.yaml": { apiVersion: "anotify/v1", kind: "Playbook", metadata: { name: options.slug || "project-chain", version: 1 },
			spec: { values: schema, capabilities: ["capabilities/review.yaml", "capabilities/fixer.yaml"], sources: ["sources/on-push.yaml"] } },
		"capabilities/review.yaml": cap("{{values.project}}-review", ["{{values.project}}-fixer"]),
		"capabilities/fixer.yaml": cap("{{values.project}}-fixer"),
		"sources/on-push.yaml": { metadata: { name: "{{values.project}}-push" }, spec: {
			kind: "webhook", config: {}, targets: [{ capability: "{{values.project}}-review", params: { repo: "$(payload.repo)", env: "{{values.env}}" } }],
		} },
	};
	options.edit?.(documents);
	return Object.fromEntries(Object.entries(documents).map(([p, d]) => [p, JSON.stringify(d, null, 2)]));
}
function pbWrite(files, ns = "default", rv) {
	const root = JSON.parse(files["playbook.yaml"]);
	return { apiVersion: "anotify/v1", kind: "Playbook", metadata: { name: root.metadata.name, namespace: ns,
		...(rv == null ? {} : { resourceVersion: rv }) }, spec: { files } };
}
async function pbCreate(req, files = playbookFiles(), ns = "default") {
	const result = await req(`/v1/namespaces/${ns}/playbooks`, { method: "POST", body: JSON.stringify(pbWrite(files, ns)) });
	assert.equal(result.status, 201, JSON.stringify(result.body));
	return result.body;
}
async function pbAction(req, action, values = { project: "a" }, extra = {}, slug = "project-chain", ns = "default") {
	return req(`/v1/namespaces/${ns}/playbooks/${slug}/${action}`, { method: "POST", body: JSON.stringify({ values, ...extra }) });
}
function allFacts(Mock) { return JSON.stringify(Mock.state); }
function pbRawEdit(files, edit) {
	const docs = Object.fromEntries(Object.entries(files).map(([p, s]) => [p, JSON.parse(s)]));
	edit(docs);
	return Object.fromEntries(Object.entries(docs).map(([p, d]) => [p, JSON.stringify(d, null, 2)]));
}
async function pbReplace(req, res, files) {
	return req(`/v1/namespaces/${res.metadata.namespace}/playbooks/${res.metadata.name}`, {
		method: "PUT", body: JSON.stringify(pbWrite(files, res.metadata.namespace, res.metadata.resourceVersion)),
	});
}

test("F2c1 package: W3 summary, raw spec.files roundtrip and whole-template CAS retain all facts", async () => {
	const { req, Mock, A } = loadMock();
	const files = playbookFiles(); const deployments = JSON.stringify(Mock.state.deployments); const created = await pbCreate(req, files);
	const base = "/v1/namespaces/default/playbooks/project-chain";
	assert.deepEqual((await req(base)).body.spec, {});
	const list = (await req("/v1/namespaces/default/playbooks")).body;
	assert.equal(list.kind, "PlaybookList"); assert.deepEqual(list.items[0].spec, {});
	const raw = (await req(base + "?includeBody=true")).body;
	assert.deepEqual(raw.spec.files, files); assert.deepEqual(plain(A.model.playbook(raw)).files, files);
	const before = allFacts(Mock);
	assert.equal((await req("/v1/namespaces/default/playbooks", { method: "POST", body: JSON.stringify(pbWrite(files)) })).body.reason, "slug_taken");
	assert.equal(allFacts(Mock), before);
	assert.equal((await req(base, { method: "PUT", body: JSON.stringify(pbWrite(files)) })).body.reason, "resource_version_required");
	const changed = pbRawEdit(files, d => d["capabilities/review.yaml"].spec.run.files["run.sh"] += "echo upgraded\n");
	const saved = await pbReplace(req, created, changed); assert.equal(saved.status, 200);
	assert.equal((await pbReplace(req, created, files)).status, 409);
	assert.deepEqual((await req(base + "?includeBody=true")).body.spec.files, changed);
	assert.equal(Mock.state.playbookInstalls.length, 0); assert.equal(JSON.stringify(Mock.state.deployments), deployments);
});

test("F2c1 package: files/source exclusive, namespace/path/reference rejection is atomic", async () => {
	const { req, Mock } = loadMock(); const files = playbookFiles(); const before = allFacts(Mock);
	const cases = [
		[Object.assign(pbWrite(files), { spec: { files, source: "oci://registry/pkg:1" } }), "invalid_playbook"],
		[pbWrite({ ...files, "../escape.txt": "bad" }), "file_path_invalid"],
		[pbWrite({ ...files, "orphan.yaml": "{}" }), "file_unreferenced"],
		[pbWrite(pbRawEdit(files, d => d["playbook.yaml"].spec.sources.push("missing.yaml"))), "file_missing"],
		[pbWrite(pbRawEdit(files, d => d["playbook.yaml"].spec.capabilities.push("capabilities/review.yaml"))), "file_duplicate"],
		[pbWrite(pbRawEdit(files, d => d["capabilities/review.yaml"].metadata.namespace = "prod")), "namespace_in_package"],
	];
	for (const [body, reason] of cases) {
		const result = await req("/v1/namespaces/default/playbooks", { method: "POST", body: JSON.stringify(body) });
		assert.equal(result.status, 400); assert.equal(result.body.reason, reason); assert.equal(allFacts(Mock), before);
	}
	const mismatch = await req("/v1/namespaces/prod/playbooks", { method: "POST", body: JSON.stringify(pbWrite(files)) });
	assert.equal(mismatch.body.reason, "namespace_mismatch");
	assert.equal((await req("/v1/namespaces/absent/playbooks")).status, 404);
});

test("F2c1 render: defaults, typed tree interpolation, literal roots and no conflict DB access/write", async () => {
	const { req, Mock } = loadMock();
	const files = playbookFiles({ edit: d => {
		d["playbook.yaml"].spec.values.properties.n = { type: "integer", default: 3 };
		d["capabilities/review.yaml"].spec.concurrency = { maxPerNode: "{{values.n}}" };
		d["capabilities/review.yaml"].spec.run.files["run.sh"] += "echo '{{payload.x}} $(payload.x) $NAME ${NAME}'\n";
	} });
	await pbCreate(req, files); const before = allFacts(Mock);
	const result = await pbAction(req, "render", { project: "a" }); assert.equal(result.status, 200);
	assert.equal(result.body.values.env, "prod"); assert.equal(result.body.capabilities[0].spec.concurrency.maxPerNode, 3);
	assert.match(result.body.files["capabilities/review.yaml"], /\{\{payload.x\}\}/);
	assert.match(result.body.files["sources/on-push.yaml"], /\$\(payload.repo\)/);
	// 平铺 RenderResult 的 files 只含被引用的能力/源文件：playbook.yaml 不渲染、
	// 也不出现在 render 响应里（要看原文走 GET playbook?includeBody=true）。
	assert.equal("playbook.yaml" in result.body.files, false, "playbook.yaml 不渲染，故不在 render.files 里");
	assert.ok(result.body.valuesDigest.startsWith("sha256:")); assert.equal(allFacts(Mock), before);
	const original = Mock.state.sources;
	Mock.state.sources = new Proxy([], { get() { throw new Error("render read conflict DB"); } });
	assert.equal((await pbAction(req, "render")).status, 200);
	Mock.state.sources = original;
	assert.equal((await pbAction(req, "render", {})).body.reason, "values_missing");
	assert.equal((await pbAction(req, "render", { project: "BAD" })).body.reason, "values_invalid");
});

test("F2c1 dryRun: same receipt plan but ALL state stays unchanged and no installId persists", async () => {
	const { req, Mock } = loadMock(); await pbCreate(req); const before = allFacts(Mock); const deployments = JSON.stringify(Mock.state.deployments);
	const dry = await pbAction(req, "install", { project: "a" }, { dryRun: true });
	assert.equal(dry.status, 200); assert.equal(dry.body.kind, "InstallReceipt"); assert.equal(dry.body.install.dryRun, true);
	assert.deepEqual(dry.body.created, { capabilities: ["a-review@1", "a-fixer@1"], sources: ["a-push"] });
	assert.equal(allFacts(Mock), before); assert.equal((await req("/v1/namespaces/default/playbooks/project-chain/installs")).body.total, 0);
	const installed = await pbAction(req, "install"); assert.equal(installed.status, 200);
	assert.deepEqual(installed.body.created, dry.body.created); assert.equal(installed.body.install.id, "ins_mock_1", "dry run must not consume persistent ID sequence");
	assert.equal(JSON.stringify(Mock.state.deployments), deployments); assert.equal(Mock.state.playbookInstalls.length, 1);
});

test("F2c1 installs: ordinary repeat ALWAYS new receipt, digest groups and single receipt/provenance retained", async () => {
	const { req, Mock } = loadMock(); await pbCreate(req);
	const first = (await pbAction(req, "install")).body; const second = (await pbAction(req, "install")).body;
	assert.notEqual(first.install.id, second.install.id); assert.equal(first.valuesDigest, second.valuesDigest);
	assert.deepEqual(second.created, { capabilities: [], sources: [] }); assert.deepEqual(second.skipped, first.created);
	assert.equal(Mock.capByName("a-review", "default").installedFrom, first.install.id);
	assert.equal(Mock.state.sources.find(s => s.name === "a-push").installedFrom, first.install.id);
	await pbAction(req, "install", { project: "b" });
	const groups = (await req("/v1/namespaces/default/playbooks/project-chain/installs")).body;
	assert.equal(groups.total, 2); const a = groups.installs.find(g => g.values.project === "a");
	assert.equal(a.attempts, 2); assert.equal(a.lastInstallId, second.install.id); assert.ok(a.firstAt && a.lastAt);
	assert.deepEqual(a.capabilities, first.created.capabilities); assert.deepEqual(a.sources, first.created.sources);
	Mock.state.events = []; Mock.state.tasks = [];
	assert.deepEqual((await req(`/v1/namespaces/default/playbooks/project-chain/installs/${first.install.id}`)).body, first);
});

test("F2c1 matrix: foldKey reuses ANY matching version, allocates max+1, explicit versions immutable", async () => {
	const { req, Mock } = loadMock(); const files = playbookFiles(); let pb = await pbCreate(req, files);
	const first = (await pbAction(req, "install")).body;
	const next = pbRawEdit(files, d => d["capabilities/review.yaml"].spec.run.files["run.sh"] += "echo v2\n");
	pb = (await pbReplace(req, pb, next)).body;
	const upgrade = (await pbAction(req, "install")).body;
	assert.ok(upgrade.created.capabilities.includes("a-review@2")); assert.equal(upgrade.upgraded[0].from, 1); assert.equal(upgrade.upgraded[0].to, 2);
	assert.deepEqual(Object.keys(upgrade.upgraded[0].affects).sort(), ["edges", "sources"]);
	pb = (await pbReplace(req, pb, files)).body;
	const reuse = (await pbAction(req, "install")).body; assert.ok(reuse.skipped.capabilities.includes("a-review@1"));
	assert.equal(Mock.capByName("a-review", "default").version, 2); assert.equal(Mock.capByName("a-review", "default").installedFrom, upgrade.install.id);
	const explicit = pbRawEdit(next, d => d["capabilities/review.yaml"].metadata.version = 7);
	pb = (await pbReplace(req, pb, explicit)).body;
	assert.ok((await pbAction(req, "install")).body.created.capabilities.includes("a-review@7"));
	const clash = pbRawEdit(explicit, d => d["capabilities/review.yaml"].spec.run.files["run.sh"] += "echo forbidden\n");
	pb = (await pbReplace(req, pb, clash)).body; const before = allFacts(Mock);
	const rejected = await pbAction(req, "install"); assert.equal(rejected.status, 400);
	// 纯能力冲突的**顶层** reason 是 version_content_immutable（playbook.conflictError）；
	// 只有出现源冲突才是 playbook_conflict。逐条明细在 details.conflicts[].reason。
	assert.equal(rejected.body.reason, "version_content_immutable");
	assert.equal(rejected.body.details.conflicts[0].reason, "version_conflict");
	assert.equal(rejected.body.details.conflicts[0].kind, "capability"); assert.ok(rejected.body.details.conflicts[0].declaredDigest); assert.ok(rejected.body.details.conflicts[0].actualDigest);
	assert.ok(rejected.body.details.hint); assert.equal(allFacts(Mock), before);
	assert.ok(first.install.id);
});

test("F2c1 matrix: next/targets.params never edited on reuse, unapplied declared/actual and not-ready checkup", async () => {
	const { req, Mock } = loadMock(); const files = playbookFiles(); const pb = await pbCreate(req, files); await pbAction(req, "install");
	const oldCap = JSON.stringify(Mock.capByName("a-review", "default")); const oldSource = JSON.stringify(Mock.state.sources.find(s => s.name === "a-push"));
	const edit = pbRawEdit(files, d => {
		d["capabilities/review.yaml"].spec.next = ["notify"];
		d["sources/on-push.yaml"].spec.targets[0].params.env = "different";
	});
	assert.equal((await pbReplace(req, pb, edit)).status, 200);
	const result = (await pbAction(req, "install")).body;
	assert.deepEqual(result.unapplied.map(u => u.reason), ["routing_unapplied", "targets_unapplied"]);
	assert.deepEqual(result.unapplied[0].declared, ["notify"]); assert.deepEqual(result.unapplied[0].actual, ["a-fixer"]);
	assert.equal(result.unapplied[1].actual[0].params.env, "prod");
	assert.equal(JSON.stringify(Mock.capByName("a-review", "default")), oldCap); assert.equal(JSON.stringify(Mock.state.sources.find(s => s.name === "a-push")), oldSource);
	const status = (await req("/v1/namespaces/default/playbooks/project-chain")).body.status;
	assert.equal(status.ready, false); assert.equal(status.unapplied.length, 2); assert.ok(status.items.some(i => i.kind === "source" && i.state === "unapplied"));
	assert.equal(status.lastInstallId, result.install.id); assert.equal(status.conditions.length, 4);
});

test("F2c1 matrix: normalized defaults/token omitted reuse, true config/kind conflict gives atomic ALL-state zero writes", async () => {
	const { req, Mock } = loadMock(); const files = playbookFiles(); let pb = await pbCreate(req, files); await pbAction(req, "install");
	const normalized = pbRawEdit(files, d => d["sources/on-push.yaml"].spec.enabled = true);
	pb = (await pbReplace(req, pb, normalized)).body;
	assert.equal((await pbAction(req, "install")).status, 200);
	for (const kind of [false, true]) {
		const clash = pbRawEdit(normalized, d => {
			d["capabilities/fixer.yaml"].metadata.name = "brand-new";
			if (kind) { d["sources/on-push.yaml"].spec.kind = "manual"; d["sources/on-push.yaml"].spec.config = { payload: {} }; }
			else d["sources/on-push.yaml"].spec.config.token = "explicit-different-secret-sentinel";
		});
		pb = (await pbReplace(req, pb, clash)).body; const before = allFacts(Mock);
		for (const dryRun of [false, true]) {
			const rejected = await pbAction(req, "install", { project: "a" }, { dryRun });
			assert.equal(rejected.status, 400); assert.equal(rejected.body.kind, "Status"); assert.equal(rejected.body.code, 400); assert.equal(rejected.body.reason, "playbook_conflict");
			assert.ok(rejected.body.details.valuesDigest && rejected.body.details.hint); assert.equal(rejected.body.details.conflicts[0].kind, "source");
			assert.ok(rejected.body.details.conflicts[0].fields.includes(kind ? "kind" : "config.token"));
			assert.ok(!JSON.stringify(rejected.body).includes("explicit-different-secret-sentinel")); assert.equal(allFacts(Mock), before);
		}
	}
});

test("F2c1 credentials: exact writeOnly masks in receipt/history/status; resource auth config persists normally", async () => {
	const { req, Mock } = loadMock(); const files = playbookFiles({ edit: d => {
		d["sources/on-push.yaml"].spec.config.secret = "{{values.credential}}";
		d["sources/on-push.yaml"].spec.config.token = "fixed-token-pair-sentinel";
	} }); await pbCreate(req, files);
	const values = { project: "a", credential: "hmac-pair-secret-sentinel" };
	const receipt = (await pbAction(req, "install", values)).body;
	assert.equal(receipt.values.credential, "***"); assert.equal(Mock.state.sources.find(s => s.name === "a-push").config.secret, values.credential);
	assert.equal(Mock.state.playbookInstalls[0].values.credential, "***");
	for (const suffix of ["", "/installs", "/installs/" + receipt.install.id]) {
		const publicRead = (await req("/v1/namespaces/default/playbooks/project-chain" + suffix)).body;
		assert.ok(!JSON.stringify(publicRead).includes(values.credential)); assert.ok(!JSON.stringify(publicRead).includes("fixed-token-pair-sentinel"));
	}
	const source = (await req("/v1/namespaces/default/sources/a-push")).body;
	assert.equal(source.spec.config.secretSet, true); assert.equal(source.spec.config.secret, undefined); assert.equal(source.spec.config.token, undefined);
	assert.ok(!JSON.stringify(Mock.state.playbookInstalls).includes(values.credential));
});

test("F2c1 references/notes: pending and external facts, six-code vocabulary, no deployments", async () => {
	const { req, Mock } = loadMock(); const files = playbookFiles({ edit: d => {
		d["capabilities/review.yaml"].spec.next = ["notify", "absent-cap"];
		d["sources/on-push.yaml"].spec.enabled = false;
		d["sources/on-push.yaml"].spec.targets = [{ capability: "absent-cap" }];
		d["capabilities/review.yaml"].spec.requires = { commands: ["not-installed"] };
		d["capabilities/fixer.yaml"].spec.requires = { commands: ["not-installed"] };
	} }); await pbCreate(req, files); const deployments = JSON.stringify(Mock.state.deployments);
	const result = (await pbAction(req, "install")).body;
	assert.ok(result.pending.includes("absent-cap"));
	// external 里是**包里写的那一串**（plan.go·resolveRefs 原样收集），不补 `@版本`。
	assert.ok(result.external.includes("notify"));
	assert.ok(result.notes.some(n => n.code === "pending_ref")); assert.ok(result.notes.some(n => n.code === "source_disabled"));
	assert.ok(result.notes.some(n => n.code === "unreachable")); assert.ok(result.notes.some(n => n.code === "no_node"));
	assert.ok(result.notes.every(n => ["routing_unapplied", "targets_unapplied", "unreachable", "pending_ref", "source_disabled", "no_node"].includes(n.code)));
	assert.equal(JSON.stringify(Mock.state.deployments), deployments);
});

test("F2c1 delete: W1 missing/stale CAS, only manifest deleted, kept resources/values/receipts unchanged", async () => {
	const { req, Mock } = loadMock(); const pb = await pbCreate(req); const receipt = (await pbAction(req, "install")).body;
	const base = "/v1/namespaces/default/playbooks/project-chain";
	assert.equal((await req(base, { method: "DELETE" })).body.reason, "resource_version_required");
	assert.equal((await req(base + "?resourceVersion=old", { method: "DELETE" })).status, 409);
	const resources = JSON.stringify([Mock.state.capabilities, Mock.state.sources, Mock.state.playbookInstalls]);
	const deleted = await req(base + "?resourceVersion=" + pb.metadata.resourceVersion, { method: "DELETE" });
	assert.equal(deleted.status, 200); assert.equal(deleted.body.deleted, true); assert.deepEqual(deleted.body.kept, receipt.created);
	assert.equal(deleted.body.values[0].project, "a"); assert.ok(deleted.body.note);
	assert.equal(JSON.stringify([Mock.state.capabilities, Mock.state.sources, Mock.state.playbookInstalls]), resources);
	assert.equal((await req(base)).status, 404);
	assert.deepEqual((await req(base + "/installs/" + receipt.install.id)).body, receipt, "retained receipt remains addressable");
});

test("F2c1 parser: frozen authored block/flow/quoted/literal package uses ONE shared normalization and raw bytes", async () => {
	const { req, A } = loadMock();
	const root = `apiVersion: anotify/v1\nkind: Playbook\nmetadata:\n  name: yaml-chain\n  displayName: 'A: chain'\nspec:\n  values:\n    type: object\n    required: [project]\n    additionalProperties: false\n    properties:\n      project: { type: string, pattern: '^[a-z]+$' }\n      env: { type: string, enum: [dev, prod], default: prod }\n  capabilities:\n    - capabilities/review.yaml\n  sources:\n    - sources/on-push.yaml\n`;
	const cap = `metadata:\n  name: '{{values.project}}-review'\nspec:\n  next: []\n  run:\n    entrypoint: run.sh\n    files:\n      run.sh: |\n        #!/bin/sh\n        echo "project={{values.project}} env={{values.env}}"\n`;
	const src = `metadata:\n  name: '{{values.project}}-push'\nspec:\n  kind: webhook\n  config: {}\n  targets:\n    - capability: '{{values.project}}-review'\n      params: { repo: '$(payload.repo)' }\n`;
	const files = { "playbook.yaml": root, "capabilities/review.yaml": cap, "sources/on-push.yaml": src };
	const parsed = plain(A.model.playbook.parseDocument(root));
	assert.equal(parsed.spec.values.properties.env.default, "prod");
	assert.equal(plain(A.model.playbook.parseDocument(cap)).spec.run.files["run.sh"], '#!/bin/sh\necho "project={{values.project}} env={{values.env}}"\n');
	assert.deepEqual(plain(A.model.playbook.parseDocument(src)).spec.targets[0].params, { repo: "$(payload.repo)" });
	const body = { apiVersion: "anotify/v1", kind: "Playbook", metadata: { name: "yaml-chain" }, spec: { files } };
	assert.equal((await req("/v1/namespaces/default/playbooks", { method: "POST", body: JSON.stringify(body) })).status, 201);
	const raw = (await req("/v1/namespaces/default/playbooks/yaml-chain?includeBody=true")).body;
	assert.deepEqual(raw.spec.files, files); assert.deepEqual(plain(A.model.playbook(raw)).valuesSchema, parsed.spec.values);
	const rendered = await pbAction(req, "render", { project: "a" }, {}, "yaml-chain"); assert.equal(rendered.status, 200);
	assert.equal(rendered.body.capabilities[0].metadata.name, "a-review");
	assert.equal("playbook.yaml" in rendered.body.files, false, "playbook.yaml 不渲染，故不在 render.files 里");
	assert.throws(() => A.model.playbook.parseDocument("spec: &anchor {}"), /anchors/);
	assert.throws(() => A.model.playbook.parseDocument("spec: [unterminated"), /unterminated/);
	assert.throws(() => A.model.playbook.parseDocument("metadata:\n  name: a\n  name: b"), /duplicate/);
	const legacy = plain(A.model.playbook({ spec: { values: parsed.spec.values }, files }));
	assert.equal(legacy.valuesSchema, null); assert.equal("files" in legacy, false, "no second manifest or res.files adapter");
});

test("F2c1 package render: duplicate names / invalid typed name reject atomically; next cycles render (A7)", async () => {
	for (const [edit, reason] of [
		[d => d["capabilities/fixer.yaml"].metadata.name = "{{values.project}}-review", "duplicate_capability"],
		[d => { d["playbook.yaml"].spec.values.properties.n = { type: "integer", default: 3 }; d["capabilities/fixer.yaml"].metadata.name = "{{values.n}}"; }, "render_type_mismatch"],
	]) {
		const { req, Mock } = loadMock(); await pbCreate(req, playbookFiles({ edit })); const before = allFacts(Mock);
		assert.equal((await pbAction(req, "render")).body.reason, reason);
		assert.equal((await pbAction(req, "install")).body.reason, reason); assert.equal(allFacts(Mock), before);
	}
	const { req: cycleReq } = loadMock();
	await pbCreate(cycleReq, playbookFiles({ edit: d => { d["capabilities/fixer.yaml"].spec.next = ["{{values.project}}-review"]; } }));
	const cycle = await pbAction(cycleReq, "render");
	assert.equal(cycle.status, 200, JSON.stringify(cycle.body));
	assert.deepEqual(cycle.body.capabilities.map(c => c.metadata.name).sort(), ["a-fixer", "a-review"]);
});

/* F2c2: Node/config closure. These requests exercise genuine mock mutations. */
const c2NodeBody = (name, spec = {}, rv) => ({ apiVersion: "anotify/v1", kind: "Node",
 metadata: { name, ...(rv == null ? {} : { resourceVersion: rv }) }, spec });

test("F2c2: offline Node creation precedes long-lived identity token; duplicate409/read masked/rotate/notfound", async () => {
 const { req, Mock } = loadMock();
 const create = await req("/v1/nodes", jsonInit("POST", c2NodeBody("new-node")));
 assert.equal(create.status, 201); assert.equal(create.body.kind, "Node");
 assert.deepEqual(create.body.spec, { namespaces: ["*"], vars: {}, limits: { total: 1, perCapability: {} }, tags: [] });
 assert.equal(create.body.metadata.namespace, undefined); assert.equal(create.body.status.online, false);
 assert.equal((await req("/v1/nodes", jsonInit("POST", c2NodeBody("new-node")))).status, 409);
 assert.equal((await req("/v1/nodes/ghost/tokens", jsonInit("POST", {}))).status, 404);
 const issue = () => req("/v1/nodes/new-node/tokens", jsonInit("POST", {}));
 const one = (await issue()).body, two = (await issue()).body;
 assert.deepEqual(Object.keys(one).sort(), ["apiVersion", "kind", "node", "token"]);
 assert.equal(one.kind, "NodeToken"); assert.deepEqual(one.node, { name: "new-node" }); assert.ok(one.token);
 assert.notEqual(one.token, two.token); assert.equal(Mock.state.nodes.find(n => n.name === "new-node").identityToken, two.token);
 for (const path of ["/v1/nodes", "/v1/nodes/new-node", "/v1/nodes/new-node/config"]) {
  const read = await req(path); assert.equal(read.status, 200);
  assert.ok(!JSON.stringify(read.body).includes(one.token)); assert.ok(!JSON.stringify(read.body).includes(two.token));
 }
 assert.equal((await req("/v1/nodes/new-node/tokens")).status, 501, "NodeToken has no GET route; missing-endpoint guard remains");
});

test("F2c2: namespace intersection, per-key vars context, two-layer limits, revisions and A3 presence", async () => {
 const { req, Mock, A } = loadMock(); const row = Mock.state.nodes[0];
 row.spec.namespaces = ["*"]; row.declared = ["default", "prod"];
 row.spec.vars = { SOURCE_ROOT: "/node", ONLY_NODE: "node" }; row.facts.localVars = { SOURCE_ROOT: "/local" };
 row.spec.limits = { total: 8, perCapability: { "*": 3, fixer: 2 } }; row.facts.localLimits = { total: 4, perCapability: { fixer: 1 } };
 Mock.state.nsVars.default = { SOURCE_ROOT: "/ns", ONLY_NODE: "ns-loses", ONLY_NS: "default" };
 Mock.state.nsVars.prod = { ONLY_NS: "prod" };
 // v4 NodeInstanceRef 只有 {id, task, busy}：槽位身份是 id，busy 缺失 = 未知。
 row.facts.instances = [{ id: "nins_1", task: "terminal-task", busy: true }, { id: "nins_2", task: null }, { id: "nins_3", task: null, busy: false }];
 const def = (await req("/v1/nodes/" + row.name + "?namespace=default")).body;
 assert.deepEqual(def.status.effectiveNamespaces, ["default", "prod"]);
 assert.equal(def.context.namespace, "default", "v4：读上下文在信封顶层，不在 status 里");
 // v4 的 effectiveVars 每项是 {value,source}：来源由中枢逐键解析（local > node > namespace）
 assert.deepEqual(def.status.effectiveVars, {
  SOURCE_ROOT: { value: "/local", source: "local" },
  ONLY_NODE: { value: "node", source: "node" },
  ONLY_NS: { value: "default", source: "namespace" },
 });
 assert.equal(def.status.machineVars.ONLY_NS, undefined); assert.equal((await req("/v1/nodes/" + row.name + "?namespace=prod")).body.status.effectiveVars.ONLY_NS.value, "prod");
 const model = plain(A.model.node(def));
 assert.deepEqual(model.machineLimits, { total: 4, perCapability: { "*": 3, fixer: 1 } });
 assert.equal(model.instances[0].id, "nins_1"); assert.equal(model.instances[0].task, "terminal-task"); assert.equal(model.instances[0].busy, true);
 assert.equal(model.instances[0].occupancy, "occupied");
 assert.equal(model.instances[1].occupancy, "unknown", "缺 busy 是未知，不是空闲");
 assert.equal(model.instances[2].occupancy, "idle");
 // v3 残留字段不读、不映射：旧 slot/taskId/assignmentId 只出现在响应里也不伪造槽位。
 const v3 = plain(A.model.node({ ...def, status: { ...def.status, instances: [{ slot: 0, taskId: "old", assignmentId: "res", busy: false }] } }));
 assert.equal(v3.instances.length, 1);
 assert.deepEqual(Object.keys(v3.instances[0]).sort(), ["busy", "id", "occupancy", "task"]);
 assert.equal(v3.instances[0].id, null); assert.equal(v3.instances[0].task, null); assert.equal(v3.instances[0].occupancy, "idle");
 assert.equal(plain(A.model.node({ ...def, status: { ...def.status, instances: undefined } })).instances, null);
 row.declared = ["*"]; row.spec.namespaces = ["team-a"];
 assert.deepEqual((await req("/v1/nodes/" + row.name)).body.status.effectiveNamespaces, ["team-a"]);
 row.facts.instances = [{ id: "nins_res", task: "terminal-task", busy: true }];
 assert.equal(plain(A.model.node((await req("/v1/nodes/" + row.name)).body)).instances[0].occupancy, "occupied", "terminal task/reservation is not a physical reap");
});

test("F2c2: Node config W5 read/strict PUT CAS400/409 atomic; root shares fact and revisions", async () => {
 const { req, Mock } = loadMock(); const path = "/v1/nodes/anode-1/config";
 const initial = (await req(path)).body;
 assert.deepEqual(Object.keys(initial).sort(), ["appliedHash", "appliedRevision", "configRevision", "limits", "metadata", "namespaces", "vars"]);
 const before = JSON.stringify(Mock.state.nodes[0]);
 assert.equal((await req(path, jsonInit("PUT", { vars: { URL: "draft" } }))).status, 400);
 assert.equal((await req(path, jsonInit("PUT", { metadata: { resourceVersion: "stale" }, vars: { URL: "draft" } }))).status, 409);
 assert.equal(JSON.stringify(Mock.state.nodes[0]), before);
 for (const field of ["spec", "status", "configRevision", "appliedRevision", "appliedHash", "envPassthrough"]) {
  assert.equal((await req(path, jsonInit("PUT", { metadata: initial.metadata, [field]: {} }))).status, 400);
 }
 const saved = (await req(path, jsonInit("PUT", { metadata: initial.metadata, namespaces: ["*"], vars: { URL: "saved" }, limits: { total: 3, perCapability: {} } }))).body;
 assert.notEqual(saved.metadata.resourceVersion, initial.metadata.resourceVersion); assert.notEqual(saved.configRevision, initial.configRevision);
 assert.equal(saved.appliedRevision, initial.appliedRevision);
 const root = (await req("/v1/nodes/anode-1")).body;
 assert.deepEqual(root.spec.vars, saved.vars); assert.equal(root.metadata.resourceVersion, saved.metadata.resourceVersion); assert.equal(root.status.configRevision, saved.configRevision);
 assert.equal((await req("/v1/nodes/anode-1", jsonInit("PUT", c2NodeBody("anode-1", { vars: {} }, initial.metadata.resourceVersion)))).status, 409);
 assert.equal((await req(path, jsonInit("PUT", { metadata: saved.metadata, limits: { total: 0 } }))).status, 400);
 assert.deepEqual((await req(path)).body, saved);
});

test("F2c2: namespace/system current CAS and partial per-node batch no leaks", async () => {
 const { req, Mock } = loadMock();
 for (const [path, field] of [["/v1/namespaces/default/config", "vars"], ["/v1/system/config", "retention"]]) {
  const start = await req(path); assert.equal(start.status, 200); const body = start.body;
  assert.equal((await req(path, jsonInit("PUT", { [field]: {} }))).status, 400);
  assert.equal((await req(path, jsonInit("PUT", { metadata: { resourceVersion: "stale" }, [field]: {} }))).status, 409);
  assert.deepEqual((await req(path)).body, body);
  if (field === "vars") {
   assert.equal((await req(path, jsonInit("PUT", { metadata: body.metadata, vars: {}, limits: { total: 9 } }))).status, 400);
   const save = (await req(path, jsonInit("PUT", { metadata: body.metadata, vars: { NEW: "nonsecret" } }))).body;
   assert.notEqual(save.namespaceVarsRevision, body.namespaceVarsRevision);
  } else {
   assert.deepEqual(body.retention, { resultTtlSec: 604800, eventTtlSec: 2592000, taskTtlSec: 2592000 });
   const save = (await req(path, jsonInit("PUT", { metadata: body.metadata, retention: { ...body.retention, resultTtlSec: 0 } }))).body;
   assert.equal(save.retention.resultTtlSec, 0); assert.notEqual(save.metadata.resourceVersion, body.metadata.resourceVersion);
   assert.equal((await req(path, jsonInit("PUT", { metadata: body.metadata, retention: body.retention }))).status, 409);
  }
 }
 const first = (await req("/v1/nodes/anode-1/config")).body;
 const secondBefore = JSON.stringify(Mock.state.nodes[1]);
 const mixed = await req("/v1/nodes/config/batch", jsonInit("POST", { updates: [
  { name: "anode-1", metadata: first.metadata, vars: { BATCH: "ok" } },
  { name: "anode-2", metadata: { resourceVersion: "stale" }, vars: { BATCH: "bad" } },
  { name: "anode-3", vars: { BATCH: "bad" } }, { name: "ghost", metadata: first.metadata, vars: {} }
 ] }));
 assert.equal(mixed.status, 200); assert.deepEqual(mixed.body.items.map(x => x.ok), [true, false, false, false]);
 assert.deepEqual(mixed.body.items.slice(1).map(x => x.error.code), [409, 400, 404]);
 assert.equal(JSON.stringify(Mock.state.nodes[1]), secondBefore); assert.equal((await req("/v1/nodes/anode-1/config")).body.vars.BATCH, "ok");
 assert.ok(mixed.body.items.slice(1).every(x => !JSON.stringify(x.error).includes("bad")));
});

test("F2c2: confirmed Node actions expose actual offline/unavailable/failed upgrade", async () => {
 const { req, Mock } = loadMock();
 Mock.noAgentBinary(); const unavailable = await req("/v1/nodes/anode-1/upgrade", jsonInit("POST", {}));
 assert.equal(unavailable.status, 501); assert.equal(unavailable.body.reason, "agent_binary_unavailable");
 Mock.noAgentBinary(false); Mock.failUpgrade("checksum_mismatch");
 const failed = await req("/v1/nodes/anode-1/upgrade", jsonInit("POST", {}));
 assert.equal(failed.status, 500); assert.equal(failed.body.reason, "checksum_mismatch");
 const before = JSON.stringify(Mock.state.nodes[0].facts.instances);
 assert.equal((await req("/v1/nodes/anode-1/drain", jsonInit("POST", {}))).status, 200);
 assert.equal(JSON.stringify(Mock.state.nodes[0].facts.instances), before, "drain does not falsely reap occupied slots");
});

test("F2c2: retained login AUTH1 identity.error rejection and admin delivery facts", async () => {
 const page = readFileSync(path.join(ROOT, "web-src/pages/login.html"), "utf8");
 const start = page.indexOf("async function postJSON");
 const fn = page.slice(start, page.indexOf("// 登录成功后跳回", start));
 const { ctx } = loadAnotify({ pathname: "/login.html", fetch: async () => jsonResponse({ error: "Actual retained rejection sentinel" }, 400) });
 vm.runInContext(fn, ctx);
 await rejectsWith(vm.runInContext("postJSON('/v1/auth/password/login', {})", ctx), { message: "Actual retained rejection sentinel", status: 400 });
 const { req, Mock } = loadMock();
 const stats = (await req("/v1/admin/stats")).body;
 assert.equal('deviceCount' in stats, false, 'V4-D7：admin/stats 不再有 deviceCount');
 assert.equal('enabledDevices' in stats, false);
 assert.equal(stats.finishedTasks, 0); assert.equal(stats.succeededTasks, 0);
 assert.equal((await req("/v1/auth/password")).body.hasPassword, true);
 const invalid = await req("/v1/auth/password", jsonInit("DELETE", { currentPassword: "wrong" })); assert.equal(invalid.status, 400);
 assert.ok(!JSON.stringify(invalid.body).includes("wrong"));
});

test("F2c2: real Node controllers consume apiList.items, bootstrap config, preserve CAS drafts and namespace context", async () => {
 const list = await b2Page('nodes', '?namespace=default', ({ sandbox }) => { sandbox.location.origin = 'https://controller.example'; });
 assert.equal(b2Find(list.get('nodes-list'), n => !!n?.dataset?.node).length, 5, 'actual NodeList GET must render all rows');
 // #436：配置编辑器已迁到 namespace.html。
 assert.equal(list.nodes.has('namespace-save'), false);
 assert.equal(list.calls.some(c => /\/namespaces\/[^/]+\/config$/.test(c.url)), false, '节点页不再读命名空间配置');
 list.get('reg-name').value = 'controller-new-node'; await list.get('reg-submit').onclick(); await list.settle();
 assert.ok(list.get('reg-token').textContent); assert.ok(list.get('reg-yaml').textContent.includes('wss://controller.example'));
 assert.match(list.get('reg-bootstrap').textContent, /--token-file \.\/anode\.token/);
 assert.equal(/--token(?![\w-])/.test(list.get('reg-bootstrap').textContent), false, '令牌不得作为 --token 参数出现');
 list.get('reg-close').onclick(); assert.equal(list.get('reg-token').textContent, '');
 const detail = await b2Page('node', '?id=anode-1&namespace=default', ({ Mock }) => {
  Mock.state.nodes[0].facts.instances = [{ id: 'nins_mock_1', task: 'tsk_mock_4', busy: true }, { id: 'nins_mock_2', task: null, busy: false }];
 });
 assert.equal(detail.get('head-name').textContent, 'anode-1');
 assert.ok(detail.calls.some(c => c.url === '/v1/nodes/anode-1?namespace=default'));
 assert.ok(b2Text(detail.get('node-tasks')).includes('tsk_mock_'), 'actual TaskList items must be consumed');
 // 唯一写入口 = YAML：没有表单写路径（#node-config-save 不存在），保存只发 PUT …/yaml。
 assert.equal(detail.nodes.has('node-config-save'), false, '表单写入口必须已删除');
 // 用页面加载到的原文（含 CAS 令牌）原样保存：凭空拼最小文档会被 resource_version_required 拒。
 const loaded = detail.get('node-yaml-text').textContent;
 assert.match(loaded, /resourceVersion:/, '页面必须先把带 CAS 令牌的原文交给编辑区');
 const yamlDoc = loaded + '';
 detail.get('node-yaml-input').value = yamlDoc;
 await detail.get('node-yaml-save').onclick(); await detail.settle();
 const writes = detail.calls.filter(c => c.opts && c.opts.method !== 'GET');
 const put = writes.filter(c => c.opts.method === 'PUT' && c.url === '/v1/nodes/anode-1/yaml');
 assert.ok(put.length, '保存必须 PUT 到 /yaml');
 assert.equal(JSON.parse(put.at(-1).opts.body).yaml, yamlDoc, '保存必须把整份 YAML 原样发出去');
 assert.ok(!writes.some(c => c.url === '/v1/nodes/anode-1/config'), '页面不得再写 /config');
 assert.equal(detail.Mock.state.nodes[0].facts.instances[0].busy, true, 'terminal Task does not clear occupied slot');
});

test("#607 wizard: one command per environment, live name feedback, namespaces to spec", async () => {
 const page = await b2Page('nodes', '?namespace=default', ({ sandbox }) => { sandbox.location.origin = 'https://hub.example'; });
 await page.get('node-register-btn').onclick(); await page.settle();
 page.get('reg-name').value = 'My Node'; page.get('reg-name').oninput();
 assert.equal(page.get('reg-submit').disabled, true, '非法名字不能提交');
 assert.match(b2Text(page.get('reg-name-hint')), /nodes\.v4\.wizard_name_invalid/);
 assert.equal(page.get('reg-name-ok').hidden, true);
 page.get('reg-name').value = 'build-01'; page.get('reg-name').oninput();
 assert.equal(page.get('reg-submit').disabled, false); assert.equal(page.get('reg-name-ok').hidden, false);
 await page.get('reg-env-download').onclick(); await page.settle();
 await page.get('reg-submit').onclick(); await page.settle();
 const download = page.get('reg-bootstrap').textContent;
 assert.match(download, /--prefix ~\/anode --no-systemd/, '只下载环境必须给对应命令');
 assert.match(download, /--token-file \.\/anode\.token/);
 assert.equal(/--token(?![\w-])/.test(download), false, '令牌只走 --token-file');
 assert.ok(download.startsWith("umask 077; printf '%s' '"), '令牌先落 0600 文件再传路径');
 await page.get('reg-env-root').onclick(); await page.settle();
 assert.match(page.get('reg-bootstrap').textContent, /--no-systemd/);
 assert.equal(page.get('reg-bootstrap').textContent.includes('--prefix'), false);
 await page.get('reg-env-user').onclick(); await page.settle();
 assert.equal(page.get('reg-bootstrap').textContent.includes('--no-systemd'), false);
 assert.deepEqual(JSON.parse(page.calls.find(c => c.url === '/v1/nodes' && c.opts.method === 'POST').opts.body).spec.namespaces, ['*']);
 page.get('reg-close').onclick();
 const single = await b2Page('nodes', '?namespace=default', ({ sandbox }) => { sandbox.location.origin = 'https://hub.example'; });
 await single.get('node-register-btn').onclick(); await single.settle();
 await single.get('reg-ns-default').onclick(); await single.settle();
 single.get('reg-name').value = 'build-02'; single.get('reg-name').oninput();
 await single.get('reg-submit').onclick(); await single.settle();
 assert.deepEqual(JSON.parse(single.calls.find(c => c.url === '/v1/nodes' && c.opts.method === 'POST').opts.body).spec.namespaces, ['default'], '选中的命名空间写进中枢授权');
 single.get('reg-close').onclick();
});

test("#607 node detail: offline node offers reinstall, online node does not, no placeholder command", async () => {
 const online = await b2Page('node', '?id=anode-1&namespace=default');
 assert.equal(online.get('node-reinstall-card').hidden, true, '在线节点不显示重装入口');
 assert.equal(b2Text(online.get('node-body')).includes('<your-hub>'), false, '不再给带占位符的命令');
 const offlineName = online.Mock.state.nodes
  .filter(row => !row.facts.lastSeenAt || Date.parse(row.facts.lastSeenAt) < Date.now() - 5 * 60 * 1000)
  .map(row => row.name)[0];
 assert.ok(offlineName, '夹具里要有一台离线节点');
 const offline = await b2Page('node', '?id=' + encodeURIComponent(offlineName) + '&namespace=default');
 assert.equal(offline.get('node-reinstall-card').hidden, false, '离线节点显示重装入口');
 offline.get('node-reinstall').onclick();
 assert.match(offline.sandbox.location.href, /^nodes\.html\?reinstall=/, '入口回到同一个向导（第 2 步）');
});

test("#614 从未连接 ≠ 已应用：列表/详情只报服务端事实（排空与待应用各有出口）", async () => {
	const dict = plain({
		"res.common.never_connected": "Never connected",
		"res.common.offline_since": "Offline · last seen {ago}",
		"res.common.applying_config": "Online · applying config…",
		"res.common.after_connect": "— (shown after first connect)",
		"res.common.demo_badge": "Sample",
		"res.common.pending_apply": "New config waiting for the node",
		"res.common.draining": "Draining (manual)",
		"res.common.slots_value_unknown": "{busy} busy / {idle} idle / {unknown} unknown",
		"res.node.apply_never": "This node has never connected.",
		"res.node.apply_offline_pending": "Offline, and the latest config is not applied yet.",
		"nodes.v4.drained_by": "by {actor}",
		"nodes.v4.drained_at": "drained {time}",
	});
	const list = await b2Page('nodes', '?namespace=default', async ({ req, Mock, sandbox }) => {
		sandbox.AnotifyI18n = dict;
		const created = await req('/v1/nodes', jsonInit('POST', c2NodeBody('never-connected')));
		assert.equal(created.status, 201);
		assert.equal((await req('/v1/nodes', jsonInit('POST', c2NodeBody('demo-sample', { tags: ['demo'] })))).status, 201);
		assert.equal((await req('/v1/nodes', jsonInit('POST', c2NodeBody('online-no-version')))).status, 201);
		const live = Mock.state.nodes.find(n => n.name === 'online-no-version');
		assert.equal(live.facts.agentVersion, undefined, '夹具必须是「hello 不带版本」的真实形状');
		assert.equal(live.appliedRevision, '');
		live.connected = true;
		const offline = Mock.state.nodes.find(n => n.facts && Date.parse(n.facts.lastSeenAt || '') < Date.now() - 3600 * 1000);
		assert.ok(offline, '夹具里要有一台离线节点');
		offline.configRevision = String(Number(offline.appliedRevision) + 1);
		offline.draining = true;
		Mock.state.nodes[0].facts.instances = [
			{ id: 'nins_busy', task: null, busy: true },
			{ id: 'nins_unknown', task: null },
			{ id: 'nins_idle', task: null, busy: false },
		];
	});
	const rowOf = name => b2Find(list.get('nodes-list'), n => n && n.dataset && n.dataset.node === name)[0];
	const neverRow = rowOf('never-connected');
	assert.ok(neverRow, '刚登记、从未连接的节点必须出现在列表里');
	assert.equal(b2Find(neverRow, n => n && n.dataset && n.dataset.connectState === 'never')[0]?.textContent, 'Never connected');
	assert.equal(b2Find(neverRow, n => n && n.dataset && n.dataset.connectState === 'offline').length, 0, '从未连接不能显示成「离线 · 最后在线」');
	assert.match(b2Text(neverRow), /shown after first connect/, '槽位/命名空间写「连上后显示」，不是 0 或「无」');
	assert.equal(b2Find(neverRow, n => n && n.dataset && n.dataset.drift === 'config-vs-applied').length, 0, '从未连接没有「待应用」可言');

	const offlineName = list.Mock.state.nodes.find(n => Date.parse(n.facts.lastSeenAt || '') < Date.now() - 3600 * 1000).name;
	const offlineRow = rowOf(offlineName);
	assert.match(b2Find(offlineRow, n => n && n.dataset && n.dataset.connectState === 'offline')[0]?.textContent || '', /^Offline · last seen /);
	assert.equal(b2Find(offlineRow, n => n && n.dataset && n.dataset.drift === 'config-vs-applied')[0]?.textContent, 'New config waiting for the node',
		'离线 + 配置未追平必须有「待应用」标记（#374 的信号不能只剩一句「离线」）');
	assert.equal(b2Find(offlineRow, n => n && n.dataset && n.dataset.draining === 'true')[0]?.textContent, 'Draining (manual)',
		'离线也能被置排空：排空事实必须单独可见，不能被连接态吞掉');

	assert.match(b2Text(rowOf('anode-1')), /1 busy \/ 1 idle \/ 1 unknown/,
		'缺 busy 的槽是未知：只给「1/3 忙」会被读成 2 个空闲');

	const liveRow = rowOf('online-no-version');
	assert.equal(b2Find(liveRow, n => n && n.dataset && n.dataset.connectState === 'applying')[0]?.textContent, 'Online · applying config…',
		'online + 没回报 applied 必须是「在线 · 配置生效中…」');
	assert.equal(b2Find(liveRow, n => n && n.dataset && n.dataset.connectState === 'never').length, 0, '在线不能说成「从未连接」');
	assert.equal(b2Find(liveRow, n => n && n.dataset && n.dataset.drift === 'config-vs-applied').length, 0, 'applying 徽章已表达待应用，不叠第二个');

	assert.equal(b2Find(rowOf('demo-sample'), n => n && n.dataset && n.dataset.demo === 'true')[0]?.textContent, 'Sample', 'tags 含 demo → 示例徽章');
	assert.equal(b2Find(rowOf('anode-1'), n => n && n.dataset && n.dataset.demo === 'true').length, 0, '没有 demo 标签的节点不显示示例徽章');

	const order = list.get('nodes-list').children.filter(row => row && row.dataset && row.dataset.node).map(row => row.dataset.node);
	const idx = name => order.indexOf(name);
	const onlineNames = list.Mock.state.nodes.filter(row => row.connected === true).map(row => row.name);
	assert.ok(onlineNames.length >= 2, '夹具里必须有多台在线节点');
	assert.ok(onlineNames.includes(order[0]), '第一行必须是已连上的节点（stateRank 把在线排最前），实际顺序 ' + order.join(' → '));
	for (const name of onlineNames) {
		assert.ok(idx(name) >= 0 && idx(name) < idx(offlineName), `在线节点 ${name} 必须排在离线节点 ${offlineName} 之前：` + order.join(' → '));
	}
	assert.ok(idx('never-connected') > idx(offlineName), '从未连接排在离线之后（stateRank never=2）：' + order.join(' → '));
	assert.ok(idx('demo-sample') > idx(offlineName), '示例节点没有连接事实，也排在离线之后：' + order.join(' → '));

	const detail = await b2Page('node', '?id=never-drained&namespace=default', async ({ req, Mock, sandbox }) => {
		sandbox.AnotifyI18n = dict;
		assert.equal((await req('/v1/nodes', jsonInit('POST', c2NodeBody('never-drained')))).status, 201);
		const row = Mock.state.nodes.find(n => n.name === 'never-drained');
		const rvBefore = row.rv, seenBefore = row.facts.lastSeenAt;
		assert.equal((await req('/v1/nodes/never-drained/drain', jsonInit('POST', {}))).status, 200, '排空不要求节点在线（api/resource.yaml · /nodes/{name}/drain）');
		assert.equal(row.rv, rvBefore, 'drain 不改对外 resourceVersion（真 API 的 rv 来自 node_configs，不随排空变）');
		assert.equal(row.facts.lastSeenAt, seenBefore, 'drain 只写排空三列，不刷新 lastSeenAt（真 store.SetNodeDraining）');
	});
	assert.equal(b2Find(detail.get('node-facts'), n => n && n.dataset && n.dataset.connectState === 'never')[0]?.textContent, 'Never connected',
		'排空不会伪造连接事实：从未连接的节点仍然是从未连接');
	assert.equal(b2Find(detail.get('node-facts'), n => n && n.dataset && n.dataset.draining === 'true')[0]?.textContent, 'Draining (manual)', '排空事实不能被 never 吞掉');
	const audit = b2Find(detail.get('node-facts'), n => n && n.dataset && n.dataset.drainingAudit === 'true')[0];
	assert.ok(audit, '排空中必须显示操作人/时间（#868 期望 2）');
	assert.equal(audit.dataset.drainedBy, 'demo', '操作人跟着 drain 走了服务端快照');
	assert.match(audit.textContent, /^by demo · drained /, '操作人与时间是人话，不是原始 JSON');
	const applyState = b2Find(detail.get('node-applied'), n => n && n.dataset && n.dataset.applyState)[0];
	assert.equal(applyState?.dataset.applyState, 'never');
	assert.equal(applyState?.textContent, 'This node has never connected.');
	assert.match(b2Text(detail.get('node-effective-namespaces')), /shown after first connect/, '生效命名空间在没连过时写「连上后显示」，不写「无」');
	assert.equal(detail.get('node-ns-never').hidden, false);

	const safe = await b2Page('node', '?id=never-click&namespace=default', async ({ req, sandbox }) => {
		sandbox.AnotifyI18n = dict;
		assert.equal((await req('/v1/nodes', jsonInit('POST', c2NodeBody('never-click')))).status, 201);
	});
	assert.equal(b2Find(safe.get('node-facts'), n => n && n.dataset && n.dataset.connectState === 'never').length, 1);
	await safe.get('node-drain').onclick(); await safe.settle();
	assert.ok(safe.calls.some(c => c.url === '/v1/nodes/never-click/drain' && c.opts && c.opts.method === 'POST'), '排空入口必须真的发 POST …/drain');
	assert.equal(b2Find(safe.get('node-facts'), n => n && n.dataset && n.dataset.connectState === 'never').length, 1, '点过排空之后仍然是从未连接');
	assert.equal(safe.Mock.state.nodes.find(n => n.name === 'never-click').facts.lastSeenAt, undefined,
		'UI 排空也不得伪造 lastSeenAt（真 store.SetNodeDraining 不写它）');
	assert.equal(b2Find(safe.get('node-facts'), n => n && n.dataset && n.dataset.draining === 'true').length, 1);
	assert.equal(b2Find(safe.get('node-facts'), n => n && n.dataset && n.dataset.drainingAudit === 'true').length, 1, 'UI 排空之后也要显示操作人/时间');
});

test('#626 node lifecycle: drain/resume round-trip, human action results, offline undrain, typed delete', async () => {
	const dict = plain({
		'nodes.v4.drain_done': '已排空 {name}：现在不再接新任务。',
		'nodes.v4.drain_done_busy': '已排空 {name}：手上的 {n} 个任务跑完后不再接新任务。',
		'nodes.v4.resume_done': '已恢复接单：{name} 重新开始接新任务。',
		'nodes.v4.drain_undo': '已排空「{name}」。撤销 = 立刻恢复接单。',
		'nodes.v4.upgrade': '更新节点程序',
		'nodes.v4.upgrade_available': '可更新到 v{version}',
		'nodes.v4.upgrade_title': '更新 {name} 的节点程序？',
		'nodes.v4.upgrade_confirm': '会下载中枢自带的节点程序并重启 agent。',
		'nodes.v4.upgrade_up_to_date': '节点程序已是最新版本 {version}。',
		'nodes.v4.upgrade_sent': '已通知 {name} 更新节点程序到 {version}，节点会自动重启。',
		'nodes.v4.upgrade_latest': '已是最新',
		'nodes.v4.latest_hint': '这台节点的节点程序已是最新版本 {version}。',
		'nodes.v4.upgrade_offline_hint': '{name} 离线，连上后才能更新节点程序。',
		'nodes.v4.upgrading': '正在更新节点程序…',
	});
	const stateOf = (page) => page.get('node-action-state');
	const detail = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
	const target = detail.Mock.state.nodes.find(row => row.name === 'anode-1').facts.agentVersion;
	assert.ok(target, '夹具里的在线节点必须上报 agent 版本（已是最新的判据）');
	assert.equal(detail.get('node-upgrade').textContent, '已是最新');
	assert.equal(detail.get('node-upgrade').disabled, true, '读面已证明是最新：按钮直接禁用而不是再发一次');
	assert.equal(detail.get('node-upgrade').title, '这台节点的节点程序已是最新版本 ' + target + '。');
	assert.equal(b2Find(detail.get('node-facts'), n => n && n.dataset && n.dataset.upgradeState === 'latest')[0]?.textContent, '已是最新');

	const nodeGets = () => detail.calls.filter(c => c.url === '/v1/nodes/anode-1' && (!c.opts || !c.opts.method || c.opts.method === 'GET')).length;
	const drainPosts = () => detail.calls.filter(c => c.url === '/v1/nodes/anode-1/drain' && c.opts.method === 'POST').length;
	const undrainPosts = () => detail.calls.filter(c => c.url === '/v1/nodes/anode-1/undrain' && c.opts.method === 'POST').length;
	const undoIn = host => b2Find(host, n => n.dataset && n.dataset.undoAction !== undefined)[0];
	const confirmsBeforeDrain = detail.confirmCalls.length, getsBeforeDrain = nodeGets();
	const draining = detail.get('node-drain').onclick();
	assert.equal(detail.get('node-resume').hidden, false, '点下去立刻切到「恢复接单」（乐观翻转不等回执）');
	assert.equal(detail.get('node-drain').hidden, true, '乐观翻转后排空入口收起');
	await draining; await detail.settle();
	assert.equal(detail.confirmCalls.length, confirmsBeforeDrain, '排空可逆（撤销条直调恢复），不再弹确认');
	assert.equal(drainPosts(), 1);
	assert.equal(stateOf(detail).dataset.state, 'drain_done_busy');
	assert.equal(stateOf(detail).textContent, '已排空 anode-1：手上的 1 个任务跑完后不再接新任务。', '排空结果要带上手上还有几个任务');
	assert.equal(detail.get('node-drain').hidden, true, '排空中不再给「排空」');
	assert.equal(detail.get('node-resume').hidden, false, '排空中要给「恢复接单」');
	assert.equal(nodeGets(), getsBeforeDrain, '回执就是 Node：按回执对账，不再多跑一次 GET');
	const drainBar = detail.get('anotify-undo-host').children[0];
	assert.ok(drainBar && drainBar.getAttribute('data-undo-bar') != null, '排空成功后给撤销条');
	assert.match(b2Text(drainBar), /已排空「anode-1」/, '撤销条说清刚排空了谁');
	await undoIn(drainBar).fire('click'); await detail.settle();
	assert.equal(undrainPosts(), 1, '撤销排空 = 直调 undrain（不是把 drain 再发一遍）');
	assert.equal(stateOf(detail).dataset.state, 'resume_done');
	assert.equal(detail.get('node-drain').hidden, false);
	assert.equal(detail.get('node-resume').hidden, true);

	await detail.get('node-drain').onclick(); await detail.settle();
	await detail.get('node-resume').onclick(); await detail.settle();
	assert.equal(undrainPosts(), 2, '恢复接单必须真的发 POST …/undrain');
	assert.equal(detail.confirmCalls.length, confirmsBeforeDrain, '恢复接单同样免确认（撤销条直调对侧）');
	assert.equal(stateOf(detail).dataset.state, 'resume_done');
	assert.equal(detail.get('node-drain').hidden, false);
	assert.equal(detail.get('node-resume').hidden, true);

	const sent = await b2Page('node', '?id=anode-2&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
	assert.equal(sent.get('node-upgrade').textContent, '更新节点程序');
	assert.equal(sent.get('node-upgrade').disabled, false, '可更新的在线节点必须能点');
	assert.equal(sent.get('node-upgrade').title, '可更新到 v' + target);
	assert.equal(b2Find(sent.get('node-facts'), n => n && n.dataset && n.dataset.upgradeState === 'available')[0]?.textContent, '可更新到 v' + target);
	await sent.get('node-upgrade').onclick(); await sent.settle();
	assert.equal(sent.confirmCalls[0].title, '更新 anode-2 的节点程序？');
	assert.equal(sent.confirmCalls[0].confirmLabel, '更新节点程序');
	assert.equal(sent.confirmCalls[0].danger, false, '更新节点程序不是「不可撤销」：主色按钮、不带不可撤销说明');
	assert.equal(stateOf(sent).dataset.state, 'upgrade_sent');
	assert.equal(stateOf(sent).textContent, '已通知 anode-2 更新节点程序到 ' + target + '，节点会自动重启。');
	assert.equal(b2Find(sent.get('node-facts'), n => n && n.dataset && n.dataset.upgrading === 'true')[0]?.textContent, '正在更新节点程序…',
		'更新下发后事实条上要有「正在更新节点程序…」，直到 agentVersion 变化');

	const raced = await b2Page('node', '?id=anode-2&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
	raced.Mock.state.nodes.find(row => row.name === 'anode-2').facts.agentVersion = target;
	await raced.get('node-upgrade').onclick(); await raced.settle();
	assert.equal(stateOf(raced).dataset.state, 'upgrade_up_to_date');
	assert.equal(stateOf(raced).textContent, '节点程序已是最新版本 ' + target + '。', 'up_to_date 要翻成人话，不是整段 JSON');
	assert.equal(stateOf(raced).textContent.includes('{"status"'), false, '页面上不许出现 {"status"');
	assert.equal(raced.get('node-upgrade').textContent, '已是最新');
	assert.equal(raced.get('node-upgrade').disabled, true, '重读后目标版本与自报一致，按钮保持禁用');

	const offlineName = detail.Mock.state.nodes.filter(row => row.connected !== true).map(row => row.name)[0];
	assert.ok(offlineName, '夹具里要有一台离线节点');
	const offline = await b2Page('node', '?id=' + encodeURIComponent(offlineName) + '&namespace=default', ({ Mock, sandbox }) => {
		sandbox.AnotifyI18n = dict;
		Mock.state.nodes.find(row => row.name === offlineName).draining = true;
	});
	assert.equal(offline.get('node-upgrade').disabled, true, '离线节点的升级入口必须禁用（不是点了才报英文错误）');
	assert.equal(offline.get('node-upgrade').title, offlineName + ' 离线，连上后才能更新节点程序。');
	assert.equal(offline.get('node-resume').hidden, false, '排空中的离线节点也要有「恢复接单」');
	assert.equal(offline.get('node-resume').disabled, false, '离线不挡解除排空（#868）：唯一入口不能按连接态禁用');
	assert.equal(/连上后才能恢复接单/.test(offline.get('node-resume').title || ''), false, '不再有「离线不能恢复」的提示');
	await offline.get('node-resume').onclick(); await offline.settle();
	assert.equal(stateOf(offline).dataset.state, 'resume_done', '离线节点 undrain 只清 draining，服务端回 200');
	assert.equal(offline.get('node-drain').hidden, false, '解除后回到「排空」入口');
	assert.equal(offline.get('node-resume').hidden, true);
	const del = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
	const deleteItem = b2Find(del.get('node-more-host'), n => n && n.dataset && n.dataset.act === 'delete');
	assert.equal(deleteItem.length, 1, '「⋯」菜单必须有删除入口');
	await deleteItem[0].onclick(); await del.settle();
	assert.notEqual(del.confirmCalls[0].danger, false, '删除是危险动作（红按钮 + 「不可撤销」）');
	assert.equal(del.confirmCalls[0].expect.value, 'anode-1', '删除必须原样输入节点名才能确认');
	const deletes = del.calls.filter(c => c.opts && c.opts.method === 'DELETE');
	assert.equal(deletes.length, 1);
	assert.match(deletes[0].url, /^\/v1\/nodes\/anode-1\?resourceVersion=/, 'DELETE 必须带 CAS 令牌');
	assert.equal(del.sandbox.location.href, 'nodes.html?deleted=anode-1', '删除成功后跳回列表并带上 toast');

	const list = await b2Page('nodes', '?namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
	const row = b2Find(list.get('nodes-list'), n => n && n.dataset && n.dataset.node === 'anode-1')[0];
	const rowDelete = b2Find(row, n => n && n.dataset && n.dataset.act === 'delete');
	assert.equal(rowDelete.length, 1, '列表行的「⋯」菜单也要有删除入口');
	await rowDelete[0].onclick(); await list.settle();
	assert.equal(list.confirmCalls[0].expect.value, 'anode-1');
	assert.equal(b2Find(list.get('nodes-list'), n => n && n.dataset && n.dataset.node === 'anode-1').length, 0,
		'删除成功后该行从列表消失');
	assert.equal(list.Mock.state.nodes.some(n => n.name === 'anode-1'), false, '删除真的发到了服务端');
	assert.equal(list.get('register-panel').hidden, false, '#1108：删除后直接打开登记面板（真重建路径）');
	assert.equal(list.get('reg-name').value, 'anode-1', '#1108：登记面板预填被删的节点名');
});

test('#626 r1: 失败不淡出且改人话、淡出清 data-state、undrain 只认「没在排空」、升级超时与「已是最新」出口、菜单只建一次', async () => {
	const dict = plain({
		'nodes.v4.drain_done': '已排空 {name}：现在不再接新任务。',
		'nodes.v4.drain_done_busy': '已排空 {name}：手上的 {n} 个任务跑完后不再接新任务。',
		'nodes.v4.resume_done': '已恢复接单：{name} 重新开始接新任务。',
		'nodes.v4.not_draining': '这台节点已经不在排空中了。',
		'nodes.v4.upgrade': '更新节点程序',
		'nodes.v4.upgrade_available': '可更新到 v{version}',
		'nodes.v4.upgrade_latest': '已是最新',
		'nodes.v4.latest_hint': '这台节点的节点程序已是最新版本 {version}。',
		'nodes.v4.upgrade_up_to_date': '节点程序已是最新版本 {version}。',
		'nodes.v4.upgrade_sent': '已通知 {name} 更新节点程序到 {version}，节点会自动重启。',
		'nodes.v4.upgrade_failed': '更新节点程序没有完成（{error}），节点会继续按当前版本工作。',
		'nodes.v4.upgrade_timeout': '更新节点程序没有在 2 分钟内完成：节点可能还在下载，也可能已经失败。可以重试。',
		'nodes.v4.failed_unknown': '请重试；一直失败就把详情发给管理员。',
		'nodes.v4.retry': '重试',
		'nodes.v4.rotate': '轮换身份令牌',
		'nodes.v4.rotate_confirm': '轮换 {name} 的身份令牌？',
		'nodes.v4.upgrading': '升级中…',
		'nodes.upgrade.err.bad_sha': '服务端二进制可能被改动，已拒绝',
	});
	const stateOf = (page) => page.get('node-action-state');
	const retryIn = (host) => b2Find(host, n => n.tagName === 'BUTTON' && n.textContent === '重试');
	/* 真 setTimeout 换成可推进的假时钟：3 秒淡出 / 2 分钟超时要能真跑，而不是靠等。 */
	const clockOf = (page) => {
		const pending = new Map();
		let seq = 0;
		page.sandbox.setTimeout = (fn, ms) => { seq += 1; pending.set(seq, { fn, ms }); return seq; };
		page.sandbox.clearTimeout = (id) => { pending.delete(id); };
		return {
			advance(ms) { for (const [id, timer] of [...pending]) if (timer.ms <= ms) { pending.delete(id); timer.fn(); } },
			scheduled: () => [...pending.values()].map((timer) => timer.ms),
		};
	};

	const faded = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
	const fadeClock = clockOf(faded);
	await faded.get('node-drain').onclick(); await faded.settle();
	assert.equal(stateOf(faded).dataset.state, 'drain_done_busy');
	assert.deepEqual(fadeClock.scheduled().sort((a, b) => a - b), [2600, 3100, 5000],
		'成功结果 2.6s 开始淡出、3.1s 清场；撤销条自己 5s 关窗');
	fadeClock.advance(2600);
	assert.equal(stateOf(faded).textContent.includes('已排空'), true, '2.6s 只是开始淡出，文案还在');
	fadeClock.advance(3100);
	assert.equal(stateOf(faded).textContent, '', '3.1s 后文案清掉');
	assert.equal(stateOf(faded).dataset.state, '', '淡出后 data-state 也必须清掉（否则「曾到过」会冒充「还在显示」）');
	assert.equal(stateOf(faded).dataset.reason, '');

	const failed = await b2Page('node', '?id=anode-2&namespace=default', ({ Mock, sandbox }) => {
		sandbox.AnotifyI18n = dict;
		Mock.failUpgrade('checksum_mismatch');
	});
	const failClock = clockOf(failed);
	await failed.get('node-upgrade').onclick(); await failed.settle();
	assert.equal(stateOf(failed).dataset.state, 'upgrade_failed');
	assert.equal(stateOf(failed).textContent, '更新节点程序没有完成（请重试；一直失败就把详情发给管理员。），节点会继续按当前版本工作。');
	assert.equal(/checksum_mismatch|Node upgrade failed/.test(stateOf(failed).textContent), false, '失败文案不得把协议原文塞进人话');
	assert.equal(stateOf(failed).dataset.reason, 'checksum_mismatch', '原始 reason 留在 data-reason 上供排障');
	assert.equal(retryIn(stateOf(failed)).length, 1, '失败留在原地并给「重试」');
	assert.deepEqual(failClock.scheduled(), [], '失败不排队淡出');
	failClock.advance(10000);
	assert.equal(stateOf(failed).textContent.includes('更新节点程序没有完成'), true, '推进时钟也不淡出');

	const known = await b2Page('node', '?id=anode-2&namespace=default', ({ Mock, sandbox }) => {
		sandbox.AnotifyI18n = dict;
		Mock.failUpgrade('bad_sha');
	});
	await known.get('node-upgrade').onclick(); await known.settle();
	assert.equal(stateOf(known).textContent, '更新节点程序没有完成（服务端二进制可能被改动，已拒绝），节点会继续按当前版本工作。', '已知升级码翻成四语言人话');

	const stale = await b2Page('node', '?id=anode-1&namespace=default', ({ Mock, sandbox }) => {
		sandbox.AnotifyI18n = dict;
		Mock.state.nodes.find((row) => row.name === 'anode-1').draining = true;
	});
	assert.equal(stale.get('node-resume').hidden, false, '排空中的节点给「恢复接单」');
	stale.Mock.state.nodes.find((row) => row.name === 'anode-1').draining = false;
	await stale.get('node-resume').onclick(); await stale.settle();
	assert.equal(stateOf(stale).dataset.state, 'node_not_draining', '409 node_not_draining 走专门的文案');
	assert.equal(stateOf(stale).textContent, '这台节点已经不在排空中了。');
	assert.equal(stale.get('node-resume').hidden, true, '重读节点后「恢复接单」应当消失');
	assert.equal(stale.get('node-drain').hidden, false);

	const dropped = await b2Page('node', '?id=anode-1&namespace=default', ({ Mock, sandbox }) => {
		sandbox.AnotifyI18n = dict;
		Mock.state.nodes.find((row) => row.name === 'anode-1').draining = true;
	});
	dropped.Mock.state.nodes.find((row) => row.name === 'anode-1').connected = false;
	await dropped.get('node-resume').onclick(); await dropped.settle();
	assert.equal(stateOf(dropped).dataset.state, 'resume_done', '离线不挡解除排空（#868）：undrain 只清 draining，不再回 409 node_offline');
	assert.equal(stateOf(dropped).textContent, '已恢复接单：anode-1 重新开始接新任务。');
	assert.equal(retryIn(stateOf(dropped)).length, 0, '成功路径不需要「重试」');
	assert.equal(b2Find(dropped.get('node-facts'), n => n && n.dataset && n.dataset.draining === 'true').length, 0, '解除后排空徽章消失');

	const latest = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
	assert.equal(latest.get('node-upgrade').disabled, true);
	assert.equal(latest.get('node-upgrade').textContent, '已是最新');
	await latest.get('node-refresh').onclick(); await latest.settle();
	assert.equal(latest.get('node-upgrade').textContent, '已是最新', '目标版本来自读面：刷新后仍判「已是最新」');
	assert.equal(latest.get('node-upgrade').disabled, true);

	const waiting = await b2Page('node', '?id=anode-2&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
	assert.equal(waiting.get('node-upgrade').textContent, '更新节点程序');
	assert.equal(waiting.get('node-upgrade').disabled, false);
	const waitClock = clockOf(waiting);
	await waiting.get('node-upgrade').onclick(); await waiting.settle();
	assert.equal(stateOf(waiting).dataset.state, 'upgrade_sent');
	assert.equal(b2Find(waiting.get('node-facts'), n => n && n.dataset && n.dataset.upgrading === 'true').length, 1);
	waitClock.advance(120000);
	assert.equal(b2Find(waiting.get('node-facts'), n => n && n.dataset && n.dataset.upgrading === 'true').length, 0,
		'节点 2 分钟没换版本就收掉「升级中…」');
	assert.equal(stateOf(waiting).dataset.state, 'upgrade_timeout');
	assert.equal(stateOf(waiting).textContent, '更新节点程序没有在 2 分钟内完成：节点可能还在下载，也可能已经失败。可以重试。');
	assert.equal(retryIn(stateOf(waiting)).length, 1);

	const menu = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
	const wrapBefore = menu.get('node-more-host').children[0];
	assert.ok(wrapBefore, '「⋯」菜单必须已渲染');
	await menu.get('node-refresh').onclick(); await menu.settle();
	assert.equal(menu.get('node-more-host').children[0], wrapBefore, 'loadFacts / 后台刷新不得重建菜单（否则开着的菜单与焦点一起没）');
	const rotateItem = b2Find(menu.get('node-more-host'), n => n && n.dataset && n.dataset.act === 'rotate');
	assert.equal(rotateItem.length, 1, '详情页「⋯」菜单必须有轮换令牌入口');
	await rotateItem[0].onclick(); await menu.settle();
	assert.equal(menu.confirmCalls[0].title, '轮换身份令牌');
	assert.notEqual(menu.confirmCalls[0].danger, false, '轮换会踢掉在线节点：仍是危险动作');
	assert.ok(menu.get('node-token').textContent, '轮换后要回显新令牌');
	assert.equal(menu.get('node-token-result').hidden, false);
});

test('#1141 可逆动作统一：乐观翻转 + busy 守卫 + 回执对账 + 失败回滚', async () => {
	const nodeDict = plain({
		'nodes.v4.drain_done_busy': '已排空 {name}：手上的 {n} 个任务跑完后不再接新任务。',
		'nodes.v4.drain_undo': '已排空「{name}」。撤销 = 立刻恢复接单。',
		'nodes.v4.resume_done': '已恢复接单：{name} 重新开始接新任务。',
		'nodes.v4.resume_undo': '已恢复接单「{name}」。撤销 = 重新排空。',
		'nodes.v4.drain_failed': '排空没有完成：{error}',
		'nodes.v4.failed_unknown': '请重试；一直失败就把详情发给管理员。',
		'nodes.v4.retry': '重试',
	});
	const stateOf = (page) => page.get('node-action-state');
	const drained = (page) => b2Find(page.get('node-facts'), n => n && n.dataset && n.dataset.draining === 'true').length;
	const posts = (page, verb) => page.calls.filter(c => c.url === '/v1/nodes/anode-1/' + verb && c.opts.method === 'POST').length;
	const errorBars = (page) => b2Find(page.get('anotify-toast-host'), n => n && n.getAttribute && n.getAttribute('data-error-bar') != null).length;

	const run = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = nodeDict; });
	await Promise.all([run.get('node-drain').onclick(), run.get('node-drain').onclick()]);
	await run.settle();
	assert.equal(posts(run, 'drain'), 1, '同一动作进行中不重复触发（busy 守卫）');

	let releaseDrain = null;
	const gate = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox, A }) => {
		sandbox.AnotifyI18n = nodeDict;
		const api = A.api;
		A.api = async (url, opts) => {
			if (/\/drain$/.test(String(url))) await new Promise((resolve) => { releaseDrain = resolve; });
			return api(url, opts);
		};
	});
	const inFlight = gate.get('node-drain').onclick();
	await gate.settle();
	assert.equal(gate.get('node-resume').hidden, false, '乐观翻转已把「恢复接单」摆出来');
	await gate.get('node-resume').onclick();
	assert.equal(posts(gate, 'undrain'), 0, '排空在飞时点「恢复接单」被 actionBusy 挡住（此刻 draining===true 本不挡它）');
	releaseDrain(); await inFlight; await gate.settle();
	assert.equal(posts(gate, 'drain'), 1);
	assert.equal(posts(gate, 'undrain'), 0, '飞行期的第二次点击没有变成一次真正的写');

	const racing = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox, A }) => {
		sandbox.AnotifyI18n = nodeDict;
		const api = A.api;
		A.api = async (url, opts) => {
			const out = await api(url, opts);
			if (/\/drain$/.test(String(url)) && out && out.status) out.status.draining = false;
			return out;
		};
	});
	await racing.get('node-drain').onclick(); await racing.settle();
	assert.equal(racing.get('node-resume').hidden, true, '回执说没在排空：以回执为准，不由乐观值冒充');
	assert.equal(racing.get('node-drain').hidden, false);
	assert.equal(drained(racing), 0, '排空徽章同样按回执撤销');
	assert.equal(stateOf(racing).dataset.state, 'drain_failed', '回执说没在排空：不报「已排空」');
	assert.equal(b2Find(racing.get('anotify-undo-host'), n => n && n.dataset && n.dataset.undoBar !== undefined).length, 0, '自相矛盾的回执不给一条点不动的撤销条');

	const resumeRacing = await b2Page('node', '?id=anode-1&namespace=default', ({ Mock, sandbox, A }) => {
		sandbox.AnotifyI18n = nodeDict;
		Mock.state.nodes.find((row) => row.name === 'anode-1').draining = true;
		const api = A.api;
		A.api = async (url, opts) => {
			const out = await api(url, opts);
			if (/\/undrain$/.test(String(url)) && out && out.status) out.status.draining = true;
			return out;
		};
	});
	await resumeRacing.get('node-resume').onclick(); await resumeRacing.settle();
	assert.equal(resumeRacing.get('node-resume').hidden, false, '回执说还在排空：恢复入口仍在（以回执为准）');
	assert.equal(resumeRacing.get('node-drain').hidden, true, '不冒出「排空」入口');
	assert.equal(stateOf(resumeRacing).dataset.state, 'resume_failed', '回执与乐观值相反时报失败，不报「已恢复接单」');
	assert.equal(b2Find(resumeRacing.get('anotify-undo-host'), n => n && n.dataset && n.dataset.undoBar !== undefined).length, 0, '同样不给撤销条');

	const failing = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox, A }) => {
		sandbox.AnotifyI18n = nodeDict;
		const api = A.api;
		A.api = async (url, opts) => {
			if (/\/drain$/.test(String(url))) throw Object.assign(new Error('boom'), { status: 500 });
			return api(url, opts);
		};
	});
	await failing.get('node-drain').onclick(); await failing.settle();
	assert.equal(stateOf(failing).dataset.state, 'drain_failed');
	assert.equal(failing.get('node-drain').hidden, false, '失败回滚：排空入口回来');
	assert.equal(failing.get('node-resume').hidden, true, '失败回滚：恢复入口收起');
	assert.equal(drained(failing), 0, '失败不留乐观的排空徽章');
	assert.equal(b2Find(failing.get('anotify-undo-host'), n => n && n.dataset && n.dataset.undoAction !== undefined).length, 0, '失败不给撤销条');

	const undo = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = nodeDict; });
	await undo.get('node-drain').onclick(); await undo.settle();
	const bar = undo.get('anotify-undo-host').children[0];
	assert.match(b2Text(bar), /已排空「anode-1」/);
	await b2Find(bar, n => n && n.dataset && n.dataset.undoAction !== undefined)[0].fire('click');
	await undo.settle();
	assert.equal(posts(undo, 'undrain'), 1, '撤销排空 = 直调 undrain');
	assert.equal(posts(undo, 'drain'), 1, '撤销后不再自动排空（乒乓有出口）');
	assert.equal(stateOf(undo).dataset.state, 'resume_done');

	const srcDict = plain({
		'sources.v4.disable': '停用',
		'sources.v4.enable': '启用',
		'sources.v4.enabled': '已启用',
		'sources.v4.disabled': '已停用',
	});
	const srcRow = (page) => b2Find(page.get('src-list'), n => n && n.dataset && n.dataset.name === 'deploy-hook')[0];
	const srcToggle = (page) => b2Find(srcRow(page), n => n.tagName === 'BUTTON' && (n.textContent === '停用' || n.textContent === '启用'))[0];
	const srcBadge = (page) => b2Find(srcRow(page), n => n.textContent === '已启用' || n.textContent === '已停用').map(n => n.textContent)[0];
	const list = await b2Page('sources', '?namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = srcDict; });
	assert.equal(srcBadge(list), '已启用');
	const flipping = srcToggle(list).onclick();
	assert.equal(srcBadge(list), '已停用', '点下去立刻翻转徽章（不等回执）');
	await flipping; await list.settle();
	assert.equal(srcBadge(list), '已停用');
	const patch = list.calls.filter(c => /\/sources\/deploy-hook$/.test(c.url) && c.opts.method === 'PATCH');
	assert.equal(patch.length, 1);
	assert.equal(JSON.parse(patch[0].opts.body).spec.enabled, false, '请求里写的是翻转后的目标值');
	assert.equal(srcToggle(list).textContent, '启用', '翻转后同一个菜单项变成反向动作');
	assert.equal(list.Mock.state.sources.find(s => s.name === 'deploy-hook').enabled, false, '回执与本地一致');

	const srcFailing = await b2Page('sources', '?namespace=default', ({ sandbox, A }) => {
		sandbox.AnotifyI18n = srcDict;
		const api = A.api;
		A.api = async (url, opts) => {
			if (/\/sources\/deploy-hook$/.test(String(url)) && opts && opts.method === 'PATCH') throw Object.assign(new Error('nope'), { status: 500, reason: 'internal' });
			return api(url, opts);
		};
	});
	await srcToggle(srcFailing).onclick(); await srcFailing.settle();
	assert.equal(srcBadge(srcFailing), '已启用', '失败回滚：徽章回到原值');
	assert.equal(b2Text(srcFailing.get('action-error')).trim().length > 0, true, '失败要给出原因');

	const srcRestores = [];
	const srcFocusCalls = [];
	let releasePatch = null;
	const srcBusy = await b2Page('sources', '?namespace=default', ({ sandbox, A }) => {
		sandbox.AnotifyI18n = srcDict;
		const focus = A.focusAfterRender;
		A.focusAfterRender = (...args) => {
			srcFocusCalls.push(args);
			const restore = focus(...args);
			return (...rest) => { srcRestores.push(1); return restore(...rest); };
		};
		const api = A.api;
		A.api = async (url, opts) => {
			if (/\/sources\/deploy-hook$/.test(String(url)) && opts && opts.method === 'PATCH') await new Promise((resolve) => { releasePatch = resolve; });
			return api(url, opts);
		};
	});
	const patchesOf = (page) => page.calls.filter(c => /\/sources\/deploy-hook$/.test(c.url) && c.opts && c.opts.method === 'PATCH').length;
	const firstPatch = srcToggle(srcBusy).onclick();
	assert.equal(srcBadge(srcBusy), '已停用', '乐观翻转不等回执');
	assert.equal(srcRestores.length, 1, '乐观 render 后立即回收焦点（PATCH 往返期间焦点不回 <body>）');
	assert.equal(srcFocusCalls[0][2], '.act-more', '焦点回到同一行的 ⋯ 入口（不是行内标题链接）');
	await srcToggle(srcBusy).onclick();
	assert.equal(srcBadge(srcBusy), '已停用', '飞行中再点不改乐观值');
	releasePatch(); await firstPatch; await srcBusy.settle();
	assert.equal(patchesOf(srcBusy), 1, '同一源飞行中重复点击只发一次 PATCH（TOGGLING 守卫）');
	assert.equal(srcFocusCalls.length, 1, '被 TOGGLING 挡住的第二次点击不重排焦点');
	assert.equal(srcRestores.length, 2, '回执对账后再回收一次焦点');

	let staleApi = null;
	const srcStale = await b2Page('sources', '?namespace=default', ({ sandbox, A }) => {
		sandbox.AnotifyI18n = srcDict;
		const paged = A.pagedList;
		A.pagedList = (opts) => { const built = paged(opts); staleApi = built; return built; };
		const api = A.api;
		A.api = async (url, opts) => {
			if (/\/sources\/deploy-hook$/.test(String(url)) && opts && opts.method === 'PATCH') {
				await api(url, opts);
				await staleApi.load();
				throw Object.assign(new Error('nope'), { status: 500 });
			}
			return api(url, opts);
		};
	});
	const stalePatch = srcToggle(srcStale).onclick();
	assert.equal(srcBadge(srcStale), '已停用', '乐观翻转');
	await stalePatch; await srcStale.settle();
	assert.equal(srcBadge(srcStale), '已启用', '失败回滚写到列表里当前那个对象（不是已脱离列表的旧对象）');

	const cap = await b2Page('capability', '?namespace=default&name=analyze-pr');
	const capSwitch = () => b2Find(cap.get('cap-actions'), n => n && n.dataset && (n.dataset.act === 'disable' || n.dataset.act === 'enable'))[0];
	const capBadge = () => cap.get('cap-enabled-badge').textContent;
	assert.equal(capSwitch().dataset.act, 'disable');
	await capSwitch().fire('click');
	await cap.settle();
	assert.equal(cap.confirmCalls.length, 1, '停用仍要确认（路由期闸门）');
	assert.equal(cap.confirmCalls[0].undo, true, '确认框改成「可撤销」，不再说不可撤销');
	await cap.settle();
	assert.equal(capBadge(), '已停用');
	assert.equal(capSwitch().dataset.act, 'enable');
	const capBar = cap.get('anotify-undo-host').children[0];
	assert.match(b2Text(capBar), /已停用能力 analyze-pr/);
	await b2Find(capBar, n => n && n.dataset && n.dataset.undoAction !== undefined)[0].fire('click');
	await cap.settle();
	assert.equal(cap.calls.filter(c => /\/capabilities\/analyze-pr\/enable$/.test(c.url) && c.opts.method === 'POST').length, 1, '撤销 = 直调 /enable');
	assert.equal(capBadge(), '已启用');

	const capFailing = await b2Page('capability', '?namespace=default&name=analyze-pr', ({ A }) => {
		const api = A.api;
		A.api = async (url, opts) => {
			if (/\/disable$/.test(String(url))) throw Object.assign(new Error('nope'), { status: 500 });
			return api(url, opts);
		};
	});
	await b2Find(capFailing.get('cap-actions'), n => n && n.dataset && n.dataset.act === 'disable')[0].fire('click');
	await capFailing.settle();
	assert.equal(capFailing.get('cap-enabled-badge').textContent, '已启用', '失败回滚：徽章与按钮回到启用态');
	assert.equal(b2Find(capFailing.get('cap-actions'), n => n && n.dataset && n.dataset.act === 'disable').length, 1);
	assert.equal(errorBars(capFailing) >= 1, true, '失败给持久错误条');

	let releaseCap = null;
	const capBusy = await b2Page('capability', '?namespace=default&name=analyze-pr', ({ A }) => {
		const api = A.api;
		A.api = async (url, opts) => {
			if (/\/disable$/.test(String(url))) await new Promise((resolve) => { releaseCap = resolve; });
			return api(url, opts);
		};
	});
	const capSwitchIn = (page) => b2Find(page.get('cap-actions'), n => n && n.dataset && (n.dataset.act === 'disable' || n.dataset.act === 'enable'))[0];
	const capPosts = (page, verb) => page.calls.filter(c => new RegExp('/capabilities/analyze-pr/' + verb + '$').test(c.url) && c.opts.method === 'POST').length;
	const firstSwitch = capSwitchIn(capBusy).fire('click');
	await capBusy.settle();
	await capSwitchIn(capBusy).fire('click');
	releaseCap(); await firstSwitch; await capBusy.settle();
	assert.equal(capPosts(capBusy, 'disable'), 1, 'SWITCHING：飞行中再点不重复发写请求');
	assert.equal(capPosts(capBusy, 'enable'), 0, '也不把它当成反向动作');
	assert.equal(capBusy.get('cap-enabled-badge').textContent, '已停用');

	let releaseConfirm = null;
	const capConfirms = [];
	const capConfirm = await b2Page('capability', '?namespace=default&name=analyze-pr', ({ A }) => {
		A.confirmDanger = async (opts) => { capConfirms.push(opts || {}); await new Promise((resolve) => { releaseConfirm = resolve; }); return true; };
	});
	const confirmPending = capSwitchIn(capConfirm).fire('click');
	await capConfirm.settle();
	await capSwitchIn(capConfirm).fire('click');
	assert.equal(capConfirms.length, 1, 'SWITCHING：确认框还开着时再点不弹第二个框');
	releaseConfirm(); await confirmPending; await capConfirm.settle();
	assert.equal(capPosts(capConfirm, 'disable'), 1, '确认后只发一次停用');

	const capWindow = await b2Page('capability', '?namespace=default&name=analyze-pr');
	await capSwitchIn(capWindow).fire('click'); await capWindow.settle();
	assert.equal(capWindow.get('cap-enabled-badge').textContent, '已停用');
	capWindow.Mock.state.capabilities.find(c => c.name === 'analyze-pr').enabled = true;
	await capWindow.get('cap-refresh').fire('click'); await capWindow.settle();
	assert.equal(capWindow.get('cap-enabled-badge').textContent, '已启用', '5s 窗口内刷新到 enabled=true');
	const capWindowBar = capWindow.get('anotify-undo-host').children[0];
	assert.match(b2Text(capWindowBar), /已停用能力 analyze-pr/);
	await b2Find(capWindowBar, n => n && n.dataset && n.dataset.undoAction !== undefined)[0].fire('click');
	await capWindow.settle();
	assert.equal(capWindow.confirmCalls.length, 1, '撤销方向在排撤销条时定死：不再按刷新后的 enabled 弹「停用」确认');
	assert.equal(capPosts(capWindow, 'enable'), 1, '撤销 = 直调 /enable');
	assert.equal(capPosts(capWindow, 'disable'), 1, '没把撤销当日志里的反向停用再发一次');
	assert.equal(capWindow.get('cap-enabled-badge').textContent, '已启用');

	const capMixed = await b2Page('capability', '?namespace=default&name=analyze-pr', ({ A }) => {
		const api = A.api;
		A.api = async (url, opts) => {
			const out = await api(url, opts);
			if (/\/disable$/.test(String(url)) && out && out.status) out.status.enabled = true;
			return out;
		};
	});
	await capSwitchIn(capMixed).fire('click'); await capMixed.settle();
	assert.equal(capMixed.get('cap-enabled-badge').textContent, '已启用', '回执说仍是启用：以回执为准');
	assert.equal(b2Find(capMixed.get('anotify-undo-host'), n => n && n.dataset && n.dataset.undoBar !== undefined).length, 0, '回执与乐观值相反：不给一条撤不动的「已停用」撤销条');

	let hideGet = false;
	const capLost = await b2Page('capability', '?namespace=default&name=analyze-pr', ({ sandbox }) => {
		const fetch = sandbox.fetch;
		sandbox.fetch = (url, opts) => {
			if (hideGet && /\/capabilities\/analyze-pr(\?|$)/.test(String(url)) && (!opts || !opts.method || opts.method === 'GET')) {
				return Promise.resolve({ ok: false, status: 500, headers: { get: () => null }, json: async () => ({ error: 'boom' }), text: async () => '{"error":"boom"}' });
			}
			return fetch(url, opts);
		};
	});
	await capSwitchIn(capLost).fire('click'); await capLost.settle();
	assert.equal(capPosts(capLost, 'disable'), 1);
	const capLostBar = capLost.get('anotify-undo-host').children[0];
	assert.match(b2Text(capLostBar), /已停用能力 analyze-pr/);
	hideGet = true;
	await capLost.get('cap-refresh').fire('click'); await capLost.settle();
	assert.ok(capLost.get('cap-state').children.length > 0, '5s 窗口内重读失败：页面进错误态（CAP/META 被清空）');
	assert.ok(capLost.get('anotify-undo-host').children[0], '撤销条不受重读失败影响');
	await b2Find(capLost.get('anotify-undo-host').children[0], n => n && n.dataset && n.dataset.undoAction !== undefined)[0].fire('click');
	await capLost.settle();
	assert.equal(capPosts(capLost, 'enable'), 1, '撤销不依赖 META（load 失败把它清空了）：仍直调 /enable');
	assert.equal(capLost.confirmCalls.length, 1, '撤销不再按当前 META 问一次「停用」确认');
	assert.equal(capLost.get('cap-enabled-badge').textContent, '已启用', '撤销回执重建详情页');

	const adminFailing = await b2Page('admin', '', ({ A }) => {
		const api = A.api;
		A.api = async (url, opts) => {
			if (/\/admin\/users\/[^/]+\/disable$/.test(String(url))) throw Object.assign(new Error('nope'), { status: 500 });
			return api(url, opts);
		};
	});
	const userRow = (page) => b2Find(page.get('users-tbody'), n => n.tagName === 'TR' && n.getAttribute('data-user-id') === 'usr_mock_b')[0];
	const victim = b2Find(adminFailing.get('users-tbody'), n => n && n.dataset && n.dataset.action === 'disable')[0];
	await victim.fire('click'); await adminFailing.settle();
	assert.match(b2Text(userRow(adminFailing)), /正常/, '失败回滚：状态徽章回到「正常」');
	assert.ok(b2Find(userRow(adminFailing), n => n.dataset && n.dataset.action === 'disable')[0], '失败后「禁用」入口回来');

	let releaseUser = null;
	const adminBusy = await b2Page('admin', '', ({ A }) => {
		const api = A.api;
		A.api = async (url, opts) => {
			if (/\/admin\/users\/[^/]+\/disable$/.test(String(url))) await new Promise((resolve) => { releaseUser = resolve; });
			return api(url, opts);
		};
	});
	const userPosts = (page) => page.calls.filter(c => /\/admin\/users\/[^/]+\/(enable|disable)$/.test(c.url));
	const firstUser = b2Find(userRow(adminBusy), n => n && n.dataset && n.dataset.action === 'disable')[0].fire('click');
	await adminBusy.settle();
	assert.match(b2Text(userRow(adminBusy)), /已禁用/, '点下去立刻翻转状态（不等回执）');
	await b2Find(userRow(adminBusy), n => n && n.dataset && n.dataset.action === 'enable')[0].fire('click');
	releaseUser(); await firstUser; await adminBusy.settle();
	assert.equal(userPosts(adminBusy).filter(c => /\/disable$/.test(c.url)).length, 1, 'USER_BUSY：同一用户飞行中不再发第二个开关请求');
	assert.equal(userPosts(adminBusy).filter(c => /\/enable$/.test(c.url)).length, 0, '飞行期的第二次点击没有被当成反向动作');

	let releaseRoleConfirm = null;
	const roleConfirms = [];
	const adminConfirm = await b2Page('admin', '', ({ A }) => {
		A.confirmDanger = async (opts) => { roleConfirms.push(opts || {}); await new Promise((resolve) => { releaseRoleConfirm = resolve; }); return true; };
	});
	const promoteBtn = (page) => b2Find(userRow(page), n => n && n.dataset && n.dataset.action === 'promote')[0];
	const rolePending = promoteBtn(adminConfirm).fire('click');
	await adminConfirm.settle();
	await promoteBtn(adminConfirm).fire('click');
	assert.equal(roleConfirms.length, 1, 'USER_BUSY：确认框还开着时再点不弹第二个框');
	releaseRoleConfirm(); await rolePending; await adminConfirm.settle();
	assert.equal(adminConfirm.calls.filter(c => /\/admin\/users\/[^/]+\/role$/.test(c.url)).length, 1, '确认后只发一次改角色');
	assert.match(b2Text(userRow(adminConfirm)), /管理员|admin/i, '乐观翻转：角色彽标先翻');
});


test('#1296 node read surface: 列表与详情直接显示可更新/已是最新，措辞统一为更新节点程序', async () => {
	const zh = Object.fromEntries(
		[...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
			.map(([k, v]) => [k, v.value]),
	);
	assert.equal(zh['nodes.v4.upgrade'], '更新节点程序');
	assert.match(zh['nodes.v4.upgrade_available'], /\{version\}/);
	for (const lang of LANGS) {
		const entries = parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'), lang).entries;
		assert.ok(entries.get('nodes.v4.upgrade_available')?.value.includes('{version}'), `${lang} 的 upgrade_available 需要版本占位符`);
	}
	const list = await b2Page('nodes', '?namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = zh; });
	const rowOf = name => b2Find(list.get('nodes-list'), n => n && n.dataset && n.dataset.node === name)[0];
	const target = list.Mock.state.nodes.find(row => row.name === 'anode-1').facts.agentVersion;
	const latestBadge = b2Find(rowOf('anode-1'), n => n && n.dataset && n.dataset.upgradeState === 'latest')[0];
	assert.ok(latestBadge, '最新的节点行必须有「已是最新」徽章');
	assert.equal(latestBadge.textContent, '已是最新');
	assert.equal(latestBadge.dataset.targetVersion, target);
	const availableBadge = b2Find(rowOf('anode-2'), n => n && n.dataset && n.dataset.upgradeState === 'available')[0];
	assert.ok(availableBadge, '落后的节点行必须直接显示可更新');
	assert.equal(availableBadge.textContent, '可更新到 v' + target);
	assert.equal(availableBadge.dataset.targetVersion, target);
	assert.equal(b2Text(rowOf('anode-2')).includes('更新节点程序'), false, '列表只报差值，不冒充详情动作');

	const detailLatest = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = zh; });
	assert.equal(detailLatest.get('node-upgrade').textContent, '已是最新');
	assert.equal(detailLatest.get('node-upgrade').disabled, true);
	const detailBadge = b2Find(detailLatest.get('node-facts'), n => n && n.dataset && n.dataset.upgradeState === 'latest')[0];
	assert.equal(detailBadge?.textContent, '已是最新');
	const detailAvailable = await b2Page('node', '?id=anode-2&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = zh; });
	assert.equal(detailAvailable.get('node-upgrade').textContent, '更新节点程序');
	assert.equal(detailAvailable.get('node-upgrade').disabled, false);
	assert.equal(detailAvailable.get('node-upgrade').title, '可更新到 v' + target);
	assert.equal(b2Find(detailAvailable.get('node-facts'), n => n && n.dataset && n.dataset.upgradeState === 'available')[0]?.textContent, '可更新到 v' + target);

	const noBinary = await b2Page('nodes', '?namespace=default', ({ sandbox, Mock }) => {
		sandbox.AnotifyI18n = zh;
		Mock.noAgentBinary();
	});
	assert.equal(b2Find(noBinary.get('nodes-list'), n => n && n.dataset && n.dataset.upgradeState).length, 0, '读面没有目标版本时不猜可更新/已是最新');
	const noBinaryDetail = await b2Page('node', '?id=anode-1&namespace=default', ({ sandbox, Mock }) => {
		sandbox.AnotifyI18n = zh;
		Mock.noAgentBinary();
	});
	assert.equal(noBinaryDetail.get('node-upgrade').textContent, '更新节点程序');
	assert.equal(noBinaryDetail.get('node-upgrade').disabled, false, '没有目标版本时不能冒充已是最新');
	assert.equal(b2Find(noBinaryDetail.get('node-facts'), n => n && n.dataset && n.dataset.upgradeState).length, 0);

	const { A } = loadMock();
	assert.equal(A.nodeUpgradeState({ targetVersion: 'dev', agentVersion: 'dev' }), 'available', 'dev 版本不唯一，同串不能判已是最新');
	assert.equal(A.nodeUpgradeState({ targetVersion: '1.5.0+dirty', agentVersion: '1.5.0+dirty' }), 'available', 'dirty 版本不唯一，同串不能判已是最新');
	assert.equal(A.nodeUpgradeState({ targetVersion: '1.5.0', agentVersion: '1.5.0' }), 'latest');
	assert.equal(A.nodeUpgradeState({ targetVersion: '1.5.0', agentVersion: '1.4.0' }), 'available');
	assert.equal(A.nodeUpgradeState({ agentVersion: '1.4.0' }), '');
});

test('#863 node upgrade facts: 时间线、失败原因、stuck 出口与 supervisor 都来自服务端事实', async () => {
	const dict = plain({
		'nodes.v4.upgrade_status_stuck': '需要人工重启',
		'nodes.v4.upgrade_status_failed': '升级失败',
		'nodes.v4.upgrade_phase_downloaded': '已下载',
		'nodes.v4.upgrade_phase_verified': '已校验',
		'nodes.v4.upgrade_phase_drained': '已停止接单',
		'nodes.v4.upgrade_phase_replaced': '已替换二进制',
		'nodes.v4.upgrade_phase_restarting': '正在重启',
		'nodes.v4.upgrade_phase_reconnected': '已用新版本重连',
		'nodes.v4.upgrade_failed_reason': '停在「{phase}」：{reason}',
		'nodes.v4.upgrade_failed_only_reason': '失败原因：{reason}',
		'nodes.v4.upgrade_stuck_hint': '二进制已替换，但进程没有用新版本重启。',
		'nodes.v4.upgrade_supervisor_none': '无进程管理器',
		'nodes.v4.upgrade_supervisor_none_hint': '此节点没有进程管理器。',
		'nodes.v4.upgrade_from_to': '{from} → {to}',
		'nodes.upgrade.err.bad_sha': '服务端二进制可能被改动，已拒绝',
		'nodes.upgrade.err.restarting_stuck': '二进制已替换，但进程没有以新版本重启（需要人工重启节点）',
		'nodes.v4.upgrade': '更新节点程序',
		'nodes.v4.upgrade_available': '可更新到 v{version}',
		'nodes.v4.upgrade_sent': '已通知 {name} 更新节点程序到 {version}，节点会自动重启。',
		'nodes.v4.upgrade_latest': '已是最新',
		'nodes.v4.upgrade_timeout': '更新节点程序超时。',
		'nodes.v4.retry': '重试',
	});
	const seed = async (req, Mock, name, upgrade) => {
		assert.equal((await req('/v1/nodes', jsonInit('POST', c2NodeBody(name)))).status, 201);
		const row = Mock.state.nodes.find(n => n.name === name);
		row.connected = true;
		row.supervisor = 'none';
		row.facts.agentVersion = '1.4.0';
		row.facts.lastSeenAt = new Date().toISOString();
		row.upgrade = upgrade;
		return row;
	};
	const at = n => new Date(Date.now() - n * 1000).toISOString();
	const stuck = await b2Page('node', '?id=upgrade-stuck&namespace=default', async ({ req, Mock, sandbox }) => {
		sandbox.AnotifyI18n = dict;
		await seed(req, Mock, 'upgrade-stuck', {
			status: 'stuck', phase: 'restarting',
			phases: ['downloaded', 'verified', 'drained', 'replaced', 'restarting'].map((phase, i) => ({ phase, at: at(60 - i) })),
			fromVersion: '1.4.0', toVersion: '1.5.0', error: 'restarting_stuck',
			message: '服务端原始 message（不应出现在句子里）',
			startedAt: at(90), updatedAt: at(30),
		});
	});
	const supervisor = b2Find(stuck.get('node-facts'), n => n && n.dataset && n.dataset.supervisor === 'none');
	assert.equal(supervisor.length, 1, 'supervisor=none 必须有徽章');
	assert.equal(supervisor[0].textContent, '无进程管理器');
	assert.equal(supervisor[0].title, '此节点没有进程管理器。');
	const steps = b2Find(stuck.get('node-upgrade-timeline'), n => n && n.dataset && n.dataset.phase);
	assert.deepEqual(steps.map(s => s.dataset.phase),
		['downloaded', 'verified', 'drained', 'replaced', 'restarting', 'reconnected']);
	assert.deepEqual(steps.map(s => s.dataset.reached), ['true', 'true', 'true', 'true', 'true', 'false']);
	const restarting = steps.find(s => s.dataset.phase === 'restarting');
	assert.equal(restarting.dataset.state, 'failed', '失败停住的那一步要标出来');
	assert.equal(restarting.dataset.current, 'true');
	const summary = stuck.get('node-upgrade-summary');
	assert.equal(summary.dataset.upgradeStatus, 'stuck');
	assert.equal(summary.dataset.reason, 'restarting_stuck');
	assert.equal(summary.dataset.message, '服务端原始 message（不应出现在句子里）',
		'服务端 message 原文只落 data-message，供排障');
	assert.equal(summary.textContent,
		'需要人工重启 · 1.4.0 → 1.5.0 · 停在「正在重启」：二进制已替换，但进程没有以新版本重启（需要人工重启节点）',
		'已知错误码必须走本地化句子，不能被服务端 message 顶掉');
	assert.equal(stuck.get('node-upgrade-advice').hidden, false, 'stuck 要给人话出口，不是只有一枚徽章');
	assert.equal(b2Text(stuck.get('node-upgrade-advice')).includes('二进制已替换'), true);

	const enDict = plain({
		'nodes.v4.upgrade_status_stuck': 'Needs a manual restart',
		'nodes.v4.upgrade_failed_reason': 'Stopped at {phase}: {reason}',
		'nodes.v4.upgrade_phase_restarting': 'Restarting',
		'nodes.v4.upgrade_from_to': '{from} → {to}',
		'nodes.upgrade.err.restarting_stuck': 'The binary was replaced, but the process did not restart on the new version',
	});
	const stuckEn = await b2Page('node', '?id=upgrade-stuck-en&namespace=default', async ({ req, Mock, sandbox }) => {
		sandbox.AnotifyI18n = enDict;
		await seed(req, Mock, 'upgrade-stuck-en', {
			status: 'stuck', phase: 'restarting', phases: [{ phase: 'replaced', at: at(60) }],
			fromVersion: '1.4.0', toVersion: '1.5.0', error: 'restarting_stuck',
			message: '二进制已替换，但进程未以新版本重启（需要人工重启节点）',
			startedAt: at(90), updatedAt: at(30),
		});
	});
	const enSummary = stuckEn.get('node-upgrade-summary');
	assert.equal(enSummary.textContent,
		'Needs a manual restart · 1.4.0 → 1.5.0 · Stopped at Restarting: The binary was replaced, but the process did not restart on the new version');
	assert.equal(/[\u4e00-\u9fff]/.test(enSummary.textContent), false, 'en 控制台不得出现中文句子');
	assert.equal(enSummary.dataset.message, '二进制已替换，但进程未以新版本重启（需要人工重启节点）');

	const legacy = await b2Page('node', '?id=upgrade-legacy&namespace=default', async ({ req, Mock, sandbox }) => {
		sandbox.AnotifyI18n = dict;
		await seed(req, Mock, 'upgrade-legacy', {
			status: 'failed', phase: null, phases: [],
			fromVersion: '1.4.0', toVersion: '1.5.0', error: 'bad_sha', message: '',
			startedAt: at(90), updatedAt: at(30),
		});
	});
	const legacySummary = legacy.get('node-upgrade-summary');
	assert.equal(legacySummary.dataset.upgradeStatus, 'failed');
	assert.equal(legacySummary.dataset.reason, 'bad_sha');
	assert.equal(legacySummary.textContent, '升级失败 · 1.4.0 → 1.5.0 · 失败原因：服务端二进制可能被改动，已拒绝',
		'旧节点的 ack 失败没有 phase，原因也必须显示（不是只留在 data-reason）');
	assert.equal(legacySummary.textContent.includes('bad_sha'), false);

	const auto = await b2Page('node', '?id=anode-2&namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = dict; });
	const pending = new Map();
	let seq = 0;
	auto.sandbox.setTimeout = (fn, ms) => { seq += 1; pending.set(seq, { fn, ms }); return seq; };
	auto.sandbox.clearTimeout = (id) => { pending.delete(id); };
	const tick = (ms) => { for (const [id, timer] of [...pending]) if (timer.ms <= ms) { pending.delete(id); timer.fn(); } };
	const reads = () => auto.calls.filter(c => /^\/v1\/nodes\/anode-2$/.test(c.url) && (!c.opts || !c.opts.method || c.opts.method === 'GET')).length;
	const before = reads();
	await auto.get('node-upgrade').onclick(); await auto.settle();
	const row = auto.Mock.state.nodes.find(n => n.name === 'anode-2');
	row.upgrade = {
		status: 'sent', phase: 'replaced',
		phases: [{ phase: 'downloaded', at: at(20) }, { phase: 'verified', at: at(19) }, { phase: 'drained', at: at(18) }, { phase: 'replaced', at: at(17) }],
		fromVersion: '1.4.9', toVersion: row.facts.agentVersion, startedAt: at(30), updatedAt: at(17),
	};
	tick(5000);
	await auto.settle();
	assert.ok(reads() > before, '升级等待期间必须周期性重读节点，而不是到点才发现');
	const replaced = b2Find(auto.get('node-upgrade-timeline'), n => n && n.dataset && n.dataset.phase === 'replaced');
	assert.equal(replaced.length, 1);
	assert.equal(replaced[0].dataset.reached, 'true');
});

test('#1121 node 升级时间线：共享绝对时间（本地日期 + 时区），不是裸时刻、解析不了也不留空白', async () => {
	const run = await b2Page('node', '?id=upgrade-times&namespace=default', async ({ req, Mock }) => {
		assert.equal((await req('/v1/nodes', jsonInit('POST', c2NodeBody('upgrade-times')))).status, 201);
		const row = Mock.state.nodes.find(n => n.name === 'upgrade-times');
		row.connected = true;
		row.facts.agentVersion = '1.4.0';
		row.facts.lastSeenAt = '2026-07-04T05:06:07Z';
		row.upgrade = {
			status: 'sent',
			phase: 'verified',
			phases: [
				{ phase: 'downloaded', at: '2026-07-04T05:06:07Z' },
				{ phase: 'verified', at: 'not-a-timestamp' },
			],
			fromVersion: '1.4.0',
			toVersion: '1.5.0',
			startedAt: '2026-07-04T05:00:00Z',
			updatedAt: '2026-07-04T05:06:07Z',
		};
	});
	const steps = b2Find(run.get('node-upgrade-timeline'), n => n && n.dataset && n.dataset.phase);
	const stampOf = phase => steps.find(s => s.dataset.phase === phase).children.find(c => c.className === 'nd-upg-at');
	const downloaded = stampOf('downloaded');
	assert.ok(downloaded, '到达的阶段必须显示时间，不能是空白');
	assert.equal(downloaded.tagName, 'TIME', '时间要走共享 fmt.time 的 <time> 节点（带 datetime/title）');
	assert.equal(downloaded.getAttribute('datetime'), '2026-07-04T05:06:07Z');
	assert.match(downloaded.textContent, /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/, '要给本地日期 + 时刻，只有「14:32」看不出是哪天');
	assert.doesNotMatch(downloaded.textContent, /\b(AM|PM)\b/, '格式不跟浏览器语言走');
	const title = downloaded.getAttribute('title') || '';
	assert.match(title, /UTC[+-]\d{2}:\d{2}/, '悬停要给出本地时区');
	assert.ok(title.includes('2026-07-04T05:06:07Z'), '悬停要给出 UTC 原文');
	const unparsable = stampOf('verified');
	assert.ok(unparsable, '解析不了的值也要占住这一行，不能把时间线留空');
	assert.equal(unparsable.textContent, 'not-a-timestamp');
});

test('#1121 security 新设备确认屏的来源时间走共享格式化：本地日期 + 时区，不是裸「14:32」', async () => {
	const run = await b2Page('security', '', ({ sandbox }) => { sandbox.AnotifyI18n = {}; });
	run.sandbox.renderEnrollRequester({
		requesterIp: '203.0.113.42',
		requesterUserAgent: 'anotify-cli/1.4.0',
		createdAt: 1783000000,
	});
	const host = run.get('enroll-requester');
	const stamps = b2Find(host, n => n && n.tagName === 'TIME');
	assert.equal(stamps.length, 1, '来源时刻必须由共享 fmt.time 渲染成一个 <time>');
	const node = stamps[0];
	assert.equal(node.getAttribute('datetime'), new Date(1783000000 * 1000).toISOString().replace(/\.\d{3}Z$/, 'Z'));
	assert.match(node.textContent, /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/, '要给本地日期 + 时刻');
	assert.doesNotMatch(node.textContent, /\b(AM|PM)\b/, '格式不跟浏览器语言走');
	assert.match(node.getAttribute('title') || '', /UTC[+-]\d{2}:\d{2}/, '悬停要给出本地时区');
});

test('#1121 cli-auth 审批屏的来源时间走共享格式化：本地日期 + 时区，不是裸「14:32」', async () => {
	const run = await b2Page('cli-auth', '?s=cas_mock_1', ({ sandbox }) => { sandbox.AnotifyI18n = {}; });
	await run.settle();
	const host = run.get('confirm-requester');
	const stamps = b2Find(host, n => n && n.tagName === 'TIME');
	assert.equal(stamps.length, 1, '来源时刻必须由共享 fmt.time 渲染成一个 <time>');
	const node = stamps[0];
	assert.match(node.getAttribute('datetime'), /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$/);
	assert.match(node.textContent, /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}$/, '要给本地日期 + 时刻');
	assert.doesNotMatch(node.textContent, /\b(AM|PM)\b/, '格式不跟浏览器语言走');
	assert.ok((node.getAttribute('title') || '').includes(node.getAttribute('datetime')), '悬停要给出 UTC 原文');
	assert.equal(host.children.filter(c => c === ' · ').length, 3, '标签 · IP · UA · 时刻 仍在同一行');
	assert.ok(host.children.includes('203.0.113.42') && host.children.includes('anotify-cli/1.4.0'), '来源 IP/UA 不能被时刻挤掉');
});

test('#1273 cli-auth 入口与过期/未找到终态都给出带当前 origin 的可复制登录命令', async () => {
	const source = readFileSync(path.join(ROOT, 'web-src/pages/cli-auth.html'), 'utf8');
	const sectionOf = (id) => {
		const m = new RegExp(`<section id="state-${id}"[\\s\\S]*?<\\/section>`).exec(source);
		assert.ok(m, `缺少 state-${id} 区块`);
		return m[0];
	};
	const entry = sectionOf('entry');
	assert.match(entry, /id="entry-login-cmd"/, '入口态必须显示登录命令');
	assert.match(entry, /id="entry-login-copy"/, '入口态必须提供复制按钮');
	assert.match(entry, /cliauth\.entry\.login_first/, '入口态要说明命令的用途');
	assert.match(entry, /cliauth\.entry\.already_ran/, '入口态要给「已在终端运行脚本」的层次');
	for (const id of ['expired', 'notfound']) {
		const block = sectionOf(id);
		assert.match(block, new RegExp(`id="${id}-login-cmd"`), `${id} 终态必须重述登录命令`);
		assert.match(block, new RegExp(`id="${id}-login-copy"`), `${id} 终态必须提供复制按钮`);
	}
	const cmdTemplate = parseLocale(
		readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'),
		'zh-CN',
	).entries.get('index.quickstart.cmd_install')?.value || '';
	assert.match(cmdTemplate, /\{base\}/, '登录命令模板必须带 {base}');
	for (const lang of LANGS) {
		const entries = parseLocale(
			readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'),
			lang,
		).entries;
		for (const key of ['cliauth.entry.login_first', 'cliauth.entry.already_ran']) {
			const value = entries.get(key)?.value || '';
			assert.ok(value.trim().length > 5, `${lang} 缺少 ${key} 文案`);
		}
	}
	const clips = [];
	const run = await b2Page('cli-auth', '', ({ sandbox }) => {
		sandbox.location.protocol = 'https:';
		sandbox.location.origin = 'https://hub.example';
		sandbox.setTimeout = () => 0;
		sandbox.navigator.clipboard.writeText = async (text) => { clips.push(text); };
		for (const id of ['entry-login-cmd', 'expired-login-cmd', 'notfound-login-cmd']) {
			sandbox.document.getElementById(id).textContent = cmdTemplate;
		}
		for (const id of ['entry-login-copy', 'expired-login-copy', 'notfound-login-copy']) {
			const btn = sandbox.document.getElementById(id);
			btn.dataset.copyText = cmdTemplate;
			btn.textContent = '复制';
		}
	});
	const want = cmdTemplate.split('{base}').join('https://hub.example');
	for (const id of ['entry-login-cmd', 'expired-login-cmd', 'notfound-login-cmd']) {
		assert.equal(run.get(id).textContent, want, `${id} 必须填成当前 origin 的登录命令`);
	}
	for (const id of ['entry-login-copy', 'expired-login-copy', 'notfound-login-copy']) {
		const btn = run.get(id);
		assert.equal(btn.dataset.copyText, want, `${id} 复制的必须是填好 origin 的命令`);
		await btn.fire('click');
	}
	await run.settle();
	assert.deepEqual(clips, [want, want, want], '入口、过期、未找到三处复制按钮都写入完整登录命令');
});

test('#1273 passkey-enroll 等待页倒计时改用剩余有效期文案', () => {
	const source = readFileSync(path.join(ROOT, 'web-src/pages/passkey-enroll.html'), 'utf8');
	const wait = /<section id="state-confirm-wait"[\s\S]*?<\/section>/.exec(source);
	assert.ok(wait, '缺少 state-confirm-wait 区块');
	assert.match(wait[0], /class="countdown-head"[\s\S]*?\{\{t "passkeyenroll\.panel\.expires_in"\}\}/, '等待页倒计时标签应使用「剩余有效期」');
	assert.equal(wait[0].includes('cliauth.entry.hint'), false, '等待页倒计时不得复用短码输入提示');
	const entries = parseLocale(
		readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'),
		'zh-CN',
	).entries;
	assert.ok(entries.get('passkeyenroll.panel.expires_in')?.value.trim(), 'passkeyenroll.panel.expires_in 必须在 locale 里有文案');
});

test('#1121 页面时间/日期格式只有一个实现：页面不得自己调 toLocaleTimeString / toLocaleDateString / Intl.DateTimeFormat', () => {
	const dir = path.join(ROOT, 'web-src/pages');
	const offenders = [];
	for (const file of readdirSync(dir).filter(f => f.endsWith('.html'))) {
		const src = readFileSync(path.join(dir, file), 'utf8');
		for (const m of src.matchAll(/toLocaleTimeString|toLocaleDateString|Intl\.DateTimeFormat/g))
			offenders.push(file + ': ' + m[0]);
	}
	assert.deepEqual(offenders, [], '本地化日期/时刻只许由 Anotify.fmt 提供（浏览器 locale 与页面 locale 会漂）');
});

test('#626 r1: A.actionMenu 夹进视口、补偿 transform 包含块，并由 reflowActionMenus 跟着滚动重排', () => {
	const { A, sandbox } = loadAnotify({});
	sandbox.innerWidth = 1440;
	sandbox.innerHeight = 700;
	let ran = 0;
	const wrap = A.actionMenu([{ label: '删除节点', act: 'delete', danger: true, run() { ran += 1; } }]);
	const trigger = wrap.children[0], menu = wrap.children[1];
	assert.equal(menu.className, 'menu hidden', '初始是关着的');
	assert.equal(trigger.getAttribute('aria-expanded'), 'false');
	assert.equal(wrap.children[0].getAttribute('aria-label'), '更多操作', '共享实现自带 trigger 的 aria 标签');
	let box = { top: 100, left: 1200, right: 1260, bottom: 128, width: 60, height: 28 };
	trigger.getBoundingClientRect = () => box;
	menu.offsetWidth = 160;
	menu.offsetHeight = 90;
	let skew = { left: 7, top: 5 };
	menu.getBoundingClientRect = () => ({
		left: parseFloat(menu.style.left) - skew.left,
		top: parseFloat(menu.style.top) - skew.top,
		right: 0, bottom: 0, width: 160, height: 90,
	});
	trigger.onclick();
	assert.equal(wrap.children[1].style.left, '1107px', '行尾触发器右对齐后夹在视口内，并按包含块偏移补偿');
	assert.equal(wrap.children[1].style.top, '141px');
	assert.equal(trigger.getAttribute('aria-expanded'), 'true');

	sandbox.document.querySelectorAll = () => [menu];
	menu.parentElement = wrap;
	box = { top: 20, left: 1200, right: 1260, bottom: 48, width: 60, height: 28 };
	A.reflowActionMenus();
	assert.equal(wrap.children[1].style.top, '61px', '滚动/缩放后菜单跟着触发器走（不再留在原处压住正文）');

	skew = { left: 0, top: 0 };
	box = { top: 650, left: 1200, right: 1260, bottom: 678, width: 60, height: 28 };
	A.reflowActionMenus();
	assert.equal(wrap.children[1].style.top, '552px', '下方放不下时翻到触发器上方');

	menu.children[0].onclick();
	assert.equal(ran, 1, '点条目执行动作');
	assert.equal(trigger.getAttribute('aria-expanded'), 'false', '点完关菜单');

	trigger.onclick();
	assert.equal(trigger.getAttribute('aria-expanded'), 'true', '再点一次又能打开');
	box = { top: -100, left: 1200, right: 1260, bottom: -72, width: 60, height: 28 };
	A.reflowActionMenus();
	assert.equal(trigger.getAttribute('aria-expanded'), 'false', '触发器整个滚出视口就收掉菜单，不留一条贴边压住正文的浮层');
});

function fakeTab(name) {
	const node = fakeNode("button");
	node.className = "tab";
	node.setAttribute("role", "tab");
	node.setAttribute("data-tab", name);
	node.closest = (sel) => (sel === '[role="tab"]' ? node : null);
	node.focusCount = 0;
	node.focus = () => {
		node.focusCount += 1;
	};
	return node;
}

function fakeTabList(tabs) {
	const root = fakeNode("div");
	const listeners = new Map();
	root.addEventListener = (type, callback) => {
		if (!listeners.has(type)) listeners.set(type, []);
		listeners.get(type).push(callback);
	};
	root.querySelectorAll = (sel) => (String(sel) === '[role="tab"]' ? tabs.slice() : []);
	const fire = (type, event) => {
		const ev = { preventDefault() {}, ...event };
		for (const callback of listeners.get(type) || []) callback(ev);
	};
	root.click = (target) => fire("click", { target });
	root.key = (target, key) => {
		let prevented = 0;
		fire("keydown", {
			target,
			key,
			preventDefault() {
				prevented += 1;
			},
		});
		return prevented;
	};
	return root;
}

test("#1116 A.tabs：用户动作写 #tab=、无 `=` 的锚点不抢位、按 hash 恢复、hashKey:false 不碰地址", () => {
	const { A, sandbox, location } = loadAnotify({ pathname: "/login.html" });
	sandbox.URL = URL;
	sandbox.URLSearchParams = URLSearchParams;
	const writes = [];
	sandbox.history = {
		replaceState: (_state, _title, url) => {
			writes.push(String(url));
		},
	};
	const login = fakeTab("login");
	const signup = fakeTab("signup");
	login.className = "tab active";
	const root = fakeTabList([login, signup]);
	const seen = [];
	const api = A.tabs({ root, onSelect: (name, node, opts) => seen.push([name, opts.user]) });
	assert.equal(api.current(), "login", "没有 hash 时沿用页面标好的 active");
	assert.deepEqual(plain(api.names), ["login", "signup"]);
	assert.equal(login.getAttribute("tabindex"), "0");
	assert.equal(signup.getAttribute("tabindex"), "-1", "roving tabindex：只有一个 tab 进 Tab 序");
	assert.deepEqual(seen, [["login", false]], "初始化是 programmatic select，不算用户动作");

	root.click(signup);
	assert.equal(api.current(), "signup");
	assert.equal(signup.getAttribute("aria-selected"), "true");
	assert.equal(login.getAttribute("aria-selected"), "false");
	assert.deepEqual(seen.at(-1), ["signup", true]);
	assert.deepEqual(writes, ["/login.html#tab=signup"], "用户动作把选中页签写进 #tab=");

	location.hash = "#quickstart";
	root.click(login);
	assert.equal(api.current(), "login");
	assert.deepEqual(writes, ["/login.html#tab=signup"], "页内已有 `#quickstart` 锚点（没有 =）时不抢位");
	location.hash = "";

	location.hash = "#tab=signup";
	const restored = [fakeTab("login"), fakeTab("signup")];
	restored[0].className = "tab active";
	const fromHash = A.tabs({ root: fakeTabList(restored) });
	assert.equal(fromHash.fromHash(), true, "初始化按 hash 恢复");
	assert.equal(fromHash.current(), "signup");
	assert.equal(restored[1].getAttribute("aria-selected"), "true");
	assert.equal(restored[1].getAttribute("tabindex"), "0");

	location.hash = "#tab=missing";
	const unknown = [fakeTab("login"), fakeTab("signup")];
	unknown[1].className = "tab active";
	assert.equal(A.tabs({ root: fakeTabList(unknown) }).current(), "signup", "hash 里的名字不认识就退回页面标好的 active");
	location.hash = "";

	const before = writes.length;
	const qr = fakeTab("qr");
	const url = fakeTab("url");
	qr.className = "tab active";
	const quietRoot = fakeTabList([qr, url]);
	const quiet = A.tabs({ root: quietRoot, hashKey: false });
	location.hash = "#tab=url";
	assert.equal(quiet.current(), "qr", "hashKey:false 不读 #tab=（弹层内的 tab 不参与地址）");
	quietRoot.click(url);
	assert.equal(quiet.current(), "url", "hashKey:false 照样能点着切选");
	assert.equal(writes.length, before, "hashKey:false 不写地址");
	location.hash = "";

	assert.equal(A.tabs({ root: fakeTabList([]) }), null, "没有 tab 就不给一个空壳（调用方靠它兜底）");
});

test("#1116 A.tabs：方向键/Home/End 跳过 disabled、子元素上也能认出所在 tab、焦点跟着走", () => {
	const { A, sandbox } = loadAnotify({ pathname: "/admin.html" });
	sandbox.URL = URL;
	sandbox.URLSearchParams = URLSearchParams;
	sandbox.history = { replaceState() {} };
	const users = fakeTab("users");
	const messages = fakeTab("messages");
	const sessions = fakeTab("sessions");
	users.className = "tab active";
	messages.disabled = true;
	const root = fakeTabList([users, messages, sessions]);
	const api = A.tabs({ root });

	assert.equal(root.key(users, "ArrowRight"), 1, "方向键要被吃掉（否则页面跟着滚动）");
	assert.equal(api.current(), "sessions", "被禁用的 tab 跳过");
	assert.equal(sessions.getAttribute("tabindex"), "0");
	assert.equal(users.getAttribute("tabindex"), "-1");
	assert.equal(sessions.focusCount, 1, "焦点跟着 roving tabindex 走");
	assert.equal(root.key(users, "End"), 1);
	assert.equal(api.current(), "sessions");
	assert.equal(root.key(sessions, "Home"), 1);
	assert.equal(api.current(), "users", "Home 到首个可用 tab");
	assert.equal(root.key(sessions, "ArrowRight"), 1);
	assert.equal(api.current(), "users", "末项再往右循环回首项（disabled 仍跳过）");

	const label = fakeNode("span");
	label.closest = (sel) => (sel === '[role="tab"]' ? users : null);
	assert.equal(root.key(label, "ArrowRight"), 1, "事件目标落在 tab 里的子元素上也能认出所在 tab");
	assert.equal(api.current(), "sessions");
	assert.equal(root.key(users, "x"), 0, "无关按键不拦");
});

test('#626 r1: listState/listBackHref 把 ?deleted= / ?reinstall= 当作一次性参数', () => {
	const { A, sandbox, location } = loadAnotify({ pathname: '/nodes.html', search: '?deleted=anode-9&q=build' });
	sandbox.URL = URL;
	sandbox.URLSearchParams = URLSearchParams;
	const memory = {};
	sandbox.sessionStorage = {
		getItem: (k) => (k === 'anotify.list.from' ? JSON.stringify(memory) : null),
		setItem: (k, v) => { Object.assign(memory, JSON.parse(v)); },
		removeItem() {},
	};
	sandbox.history = { replaceState() {} };
	A.listState({ page: 'nodes.html', keys: ['q'] });
	assert.deepEqual(memory['nodes.html'], { url: '/nodes.html?q=build', scrollY: 0 }, 'deleted 不能跟着真实筛选一起写进记忆（位置另存一栏）');

	location.pathname = '/node.html';
	location.search = '?id=anode-1';
	location.origin = 'https://app.example';
	location.href = 'https://app.example/node.html?id=anode-1';
	memory['nodes.html'] = '/nodes.html?deleted=anode-9';
	assert.equal(A.listBackHref('nodes.html', 'nodes.html'), 'nodes.html', '只有一次性参数的旧记忆等同于没有筛选');
	memory['nodes.html'] = '/nodes.html?q=build&deleted=anode-9';
	assert.equal(A.listBackHref('nodes.html', 'nodes.html'), '/nodes.html?q=build', '旧记忆里的 deleted 也要在读出时去掉');
});

test('#626 r1: 落地时 ?deleted= / ?reinstall= 生效一次就从地址栏捣掉（刷新不重放）', async () => {
	const replacements = [];
	const memory = {};
	const toasts = [];
	const land = () => ({ sandbox, A }) => {
		sandbox.URL = URL;
		sandbox.location.pathname = '/nodes.html';
		sandbox.sessionStorage = {
			getItem: (k) => (k === 'anotify.list.from' ? JSON.stringify(memory) : null),
			setItem: (k, v) => { Object.assign(memory, JSON.parse(v)); },
			removeItem() {},
		};
		/* 真的 replaceState 会同步改地址栏：沙箱里也跟着改，后面的记忆 URL 才是刷新后的样子。 */
		sandbox.history = {
			replaceState: (_state, _title, url) => {
				replacements.push(String(url));
				sandbox.location.search = new URL(String(url), 'http://app.example').search;
			},
		};
		sandbox.AnotifyI18n = { 'nodes.v4.deleted_toast': '已删除节点 {name}' };
		A.toast = (text) => { toasts.push(String(text)); };
	};

	const list = await b2Page('nodes', '?deleted=anode-9&q=build', land());
	await list.settle();
	assert.deepEqual(toasts, ['已删除节点 anode-9'], '落地要沉一次 toast');
	assert.equal(replacements.at(-1), '/nodes.html?q=build', 'deleted 捣掉、真实筛选（q）留下');
	assert.equal(list.sandbox.location.search, '?q=build');
	assert.equal(list.get('register-panel').hidden, false, '#1108：删除后落地直接打开登记面板（真重建路径）');
	assert.equal(list.get('reg-name').value, 'anode-9', '#1108：登记面板预填被删的节点名');
	list.get('nodes-search').value = 'builder';
	await list.get('nodes-search').fire('input', { target: list.get('nodes-search') }); await list.settle();
	assert.deepEqual(memory['nodes.html'], { url: '/nodes.html?q=builder', scrollY: 0 }, '记忆 URL 里不得再出现已处理的 deleted（滚动位置另存一栏）');

	const reinstalled = await b2Page('nodes', '?reinstall=anode-1', land());
	await reinstalled.settle();
	const tokenPosts = reinstalled.calls.filter(c => c.url === '/v1/nodes/anode-1/tokens' && c.opts.method === 'POST');
	assert.equal(tokenPosts.length, 1, 'reinstall 入口仍要换一次令牌');
	assert.equal(replacements.at(-1), '/nodes.html', 'reinstall 也要捣掉：留着它，刷新会把刚换的令牌再换一次（又把节点踢下线）');
	assert.equal(reinstalled.sandbox.location.search, '');
});

test('#1108 节点删除后的登记面板：屏幕上未用的令牌不被清掉', async () => {
	const dict = plain({ 'nodes.v4.deleted_toast': '已删除节点 {name}' });
	const page = await b2Page('nodes', '?namespace=default', ({ sandbox }) => {
		sandbox.AnotifyI18n = dict;
		sandbox.location.origin = 'http://app.example';
	});
	await page.get('node-register-btn').fire('click'); await page.settle();
	page.get('reg-name').value = 'fresh-node';
	await page.get('reg-submit').fire('click'); await page.settle();
	const token = page.get('reg-token').textContent;
	assert.ok(token.length > 0, '登记成功后屏幕上有一把还没用掉的令牌');
	const row = b2Find(page.get('nodes-list'), n => n && n.dataset && n.dataset.node === 'anode-1')[0];
	await b2Find(row, n => n && n.dataset && n.dataset.act === 'delete')[0].onclick(); await page.settle();
	assert.equal(page.get('reg-token').textContent, token, '删别的节点不得清掉屏幕上尚未使用的令牌');
	assert.equal(page.get('reg-result').hidden, false, '令牌面板仍然开着');
	assert.equal(page.Mock.state.nodes.some(n => n.name === 'anode-1'), false, '删除真的发到了服务端');
	page.get('reg-close').onclick();
});

/* ================================================================== *
 * R1: independent review repairs (DELIVERY-R1-TASK.md §1–§9)
 * 每个用例都走真实页面控制器 / 真实 mock 路由 / 真实注册的回调，
 * 失败时必须是行为性失败（不是源码字符串或“非空”占位断言）。
 * ================================================================== */

test("R1 namespace deep link: empty storage + ?namespace=prod reads/renders/installs/saves/deletes prod only", async () => {
  const page = await b2Page('playbook', '?namespace=prod&id=project-chain', async run => {
    await pbCreate(run.req, playbookFiles(), 'default');
    await pbCreate(run.req, playbookFiles(), 'prod');
    // 两个 namespace 的同名包共用同一 resourceVersion：CAS 分辨不了上下文，
    // 只有“路径与 metadata.namespace 绑对”才能保证不写错。
    for (const row of run.Mock.state.playbooks) row.rv = 'shared-rv';
  });
  const stored = () => JSON.parse(page.sandbox.localStorage.getItem('anotify.scope') || '{}');
  assert.equal(page.A.readScope().namespace, 'prod', 'the URL namespace is the effective page scope');
  assert.equal(stored().namespace, undefined, 'the deep link must not rewrite the persisted global scope');
  assert.match(page.get('pb-slug').textContent, /shared-rv/, '身份行只剩版本令牌（ns 由范围选择器、slug 由标题给出）');
  const bookCalls = () => page.calls.filter(c => c.url.includes('/playbooks'));
  assert.ok(bookCalls().length >= 2);
  assert.ok(bookCalls().every(c => c.url.startsWith('/v1/namespaces/prod/playbooks/project-chain')),
    'every read must be prod: ' + JSON.stringify(bookCalls().map(c => c.url)));
  assert.equal(bookCalls().some(c => c.url.includes('/namespaces/default/')), false, 'persisted default must never be addressed');
  assert.ok(bookCalls().some(c => /includeBody=true$/.test(c.url)));

  // render：读 prod 包的 schema 后渲染（不写事实）
  page.get('pb-values-json').value = JSON.stringify({ project: 'a' });
  await page.get('pb-use-json').fire('click');
  await page.get('btn-render').fire('click'); await page.settle();
  assert.equal(page.calls.at(-1).url, '/v1/namespaces/prod/playbooks/project-chain/render');
  assert.match(b2Text(page.get('pb-preview')), /a-review/);

  // install：真实写进 prod；default 那份同名包一条事实都不能多
  await page.get('btn-install').fire('click'); await page.settle();
  const install = page.calls.filter(c => c.url.endsWith('/install')).at(-1);
  assert.equal(install.url, '/v1/namespaces/prod/playbooks/project-chain/install');
  assert.ok(page.Mock.state.capabilities.some(c => c.ns === 'prod' && c.name === 'a-review'), 'install lands in prod');
  assert.equal(page.Mock.state.capabilities.some(c => c.ns === 'default' && c.name === 'a-review'), false, 'default must not be installed');
  assert.ok(page.Mock.state.sources.some(s => s.ns === 'prod' && s.name === 'a-push'));

  // save template：同一包的 CAS 必须用 prod 的 resourceVersion
  await page.get('pb-save-template').fire('click'); await page.settle();
  const save = page.calls.filter(c => c.opts && c.opts.method === 'PUT').at(-1);
  assert.equal(save.url, '/v1/namespaces/prod/playbooks/project-chain');
  const saveBody = JSON.parse(save.opts.body);
  assert.equal(saveBody.metadata.namespace, 'prod');
  assert.equal(saveBody.metadata.resourceVersion, 'shared-rv');
  const defaultRow = page.Mock.state.playbooks.find(p => p.ns === 'default');
  assert.equal(defaultRow.rv, 'shared-rv', 'default package resourceVersion untouched');

  // delete：仍是 prod，并用刷新后的 RV
  await page.get('pb-delete').fire('click'); await page.settle();
  const del = page.calls.filter(c => c.opts && c.opts.method === 'DELETE').at(-1);
  assert.match(del.url, /^\/v1\/namespaces\/prod\/playbooks\/project-chain\?resourceVersion=/);
  assert.equal(page.Mock.state.playbooks.some(p => p.ns === 'prod'), false);
  assert.ok(page.Mock.state.playbooks.some(p => p.ns === 'default'), 'the default package survives');
  assert.equal(stored().namespace, undefined, 'the deep link leaves the persisted global scope untouched');
});

test("#1285 playbook drawer shows render/dry results and errors inside the drawer and clears stale feedback", async () => {
  const page = await b2Page('playbook', '?namespace=default&id=project-chain', async run => {
    await pbCreate(run.req, playbookFiles(), 'default');
  });
  const source = readFileSync(path.join(ROOT, 'web-src/pages/playbook.html'), 'utf8');
  const drawerStart = source.indexOf('id="pb-install-drawer"');
  const drawerMarkup = source.slice(drawerStart, source.indexOf('{{end}}', drawerStart));
  const renderAt = drawerMarkup.indexOf('id="btn-render"');
  assert.ok(renderAt > 0, 'render button belongs to the install drawer');
  assert.ok(drawerMarkup.slice(0, renderAt).lastIndexOf('<details') < drawerMarkup.slice(0, renderAt).lastIndexOf('</details>'), 'render button is not hidden inside a collapsed details block');
  assert.equal(drawerMarkup.includes('pb.v4.advanced'), false, 'advanced fold has been removed');
  assert.ok(drawerMarkup.includes('id="pb-drawer-result"'), 'drawer owns an independent result area');
  assert.ok(drawerMarkup.includes('id="pb-drawer-action-state"'));
  assert.ok(drawerMarkup.includes('id="pb-drawer-preview"'));
  assert.ok(drawerMarkup.includes('id="pb-drawer-receipt"'));

  await page.get('btn-render').fire('click'); await page.settle();
  assert.equal(page.get('pb-drawer-result').hidden, false, 'drawer result area opens on failure');
  assert.ok(b2Find(page.get('pb-drawer-action-state'), n => n && n.getAttribute && n.getAttribute('data-raw-content') != null).length >= 1, 'drawer shows the error detail');
  assert.ok(b2Text(page.get('pb-action-state')).trim().length > 0, 'page result keeps the error');

  page.get('pb-values-json').value = JSON.stringify({ project: 'a' });
  await page.get('pb-use-json').fire('click');
  await page.get('btn-render').fire('click'); await page.settle();
  assert.match(b2Text(page.get('pb-drawer-preview')), /a-review/, 'drawer shows the render result');
  assert.match(b2Text(page.get('pb-preview')), /a-review/, 'page result keeps the render result');
  assert.equal(b2Find(page.get('pb-drawer-action-state'), n => n && n.getAttribute && n.getAttribute('data-raw-content') != null).length, 0, 'previous error cleared on success');
  assert.ok(b2Text(page.get('pb-drawer-action-state')).trim().length > 0, 'drawer shows the render hint');

  await page.get('btn-dry-run').fire('click'); await page.settle();
  assert.equal(page.get('pb-dry-summary').hidden, false, 'dry conclusion is visible');
  assert.ok(b2Text(page.get('pb-dry-summary')).trim().length > 0);
  assert.match(b2Text(page.get('pb-drawer-receipt')), /a-review/, 'drawer shows the dry receipt');
  assert.ok(b2Find(page.get('pb-drawer-receipt'), n => n && n.dataset && n.dataset.receiptAxis === 'created').length >= 1, 'drawer receipt renders axis sections');

  page.get('pb-values-json').value = '{}';
  await page.get('pb-use-json').fire('click');
  await page.get('btn-render').fire('click'); await page.settle();
  assert.equal(page.get('pb-dry-summary').hidden, true, 'stale dry conclusion is hidden after failure');
  assert.equal(page.get('pb-dry-summary').textContent, '', 'stale dry conclusion is cleared after failure');
  assert.equal(b2Text(page.get('pb-drawer-receipt')).trim(), '', 'stale drawer receipt is cleared after failure');
  assert.ok(b2Find(page.get('pb-drawer-action-state'), n => n && n.getAttribute && n.getAttribute('data-raw-content') != null).length >= 1, 'new failure lands in the drawer');
  assert.equal(page.get('btn-render').disabled, false, 'render button is re-enabled after failure');
});

test("#1294 playbook receipt/deploy-all: 回执与详情都给部署全部按钮，顺序部署逐能力反馈、失败可重试", async () => {
  const zh = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"), "zh-CN").entries]
      .map(([k, v]) => [k, v.value]),
  );
  const deployCalls = [];
  let failFixer = true;
  const page = await b2Page("playbook", "?namespace=default&id=project-chain", async run => {
    await pbCreate(run.req);
    run.sandbox.AnotifyI18n = zh;
    const inner = run.A.api;
    run.A.api = async (url, opts) => {
      const u = String(url);
      const m = /\/capabilities\/([^/]+)\/deploy$/.exec(u);
      if (m) {
        const name = decodeURIComponent(m[1]);
        deployCalls.push({ name, body: opts && opts.body ? JSON.parse(opts.body) : null });
        if (name === "a-fixer" && failFixer) {
          failFixer = false;
          throw new Error("boom-fixer");
        }
      }
      return inner(url, opts);
    };
  });
  page.get("pb-values-json").value = JSON.stringify({ project: "a" });
  await page.get("pb-use-json").fire("click");
  await page.get("btn-install").fire("click");
  await page.settle();
  assert.equal(deployCalls.length, 0, "安装不自动部署");
  const detailBtn = b2Find(page.get("pb-next"), n => n.getAttribute && n.getAttribute("data-pb-deploy-all") != null)[0];
  assert.ok(detailBtn, "详情必须提供部署全部按钮");
  assert.match(b2Text(detailBtn), /部署全部 2 个能力/);

  const receipt = page.get("pb-receipt");
  const receiptBtn = b2Find(receipt, n => n.getAttribute && n.getAttribute("data-pb-deploy-all") != null)[0];
  assert.ok(receiptBtn, "安装回执必须提供部署全部按钮");
  assert.match(b2Text(receiptBtn), /部署全部 2 个能力/);
  const hrefOf = n => String(n.href || n.getAttribute("href") || "");
  const capLinks = b2Find(receipt, n => n.tagName === "A" && /^capabilities\.html\?namespace=default&name=a-/.test(hrefOf(n)));
  assert.equal(capLinks.length, 2, "回执里的能力链接必须带 ?name= 直达能力");
  const receiptAnchors = b2Find(receipt, n => n.tagName === "A");
  assert.equal(hrefOf(receiptAnchors.at(-1)), "capabilities.html?namespace=default", "回执保留人工部署入口（e2e 契约）");

  await receiptBtn.fire("click");
  await page.settle();
  await page.settle();
  assert.deepEqual(deployCalls.map(c => c.name), ["a-review", "a-fixer"], "按顺序逐个部署能力");
  assert.ok(deployCalls.every(c => c.body && Object.keys(c.body).length === 0), "默认 latest + 全部候选：不传 version/nodes");
  let rows = b2Find(receipt, n => n.dataset && n.dataset.deployCap);
  assert.equal(rows.length, 2, "逐能力展示部署反馈");
  assert.equal(rows.find(r => r.dataset.deployCap === "a-review").dataset.deployState, "ok");
  assert.equal(rows.find(r => r.dataset.deployCap === "a-fixer").dataset.deployState, "failed");
  const retry = b2Find(receipt, n => n.getAttribute && n.getAttribute("data-pb-deploy-retry") != null)[0];
  assert.ok(retry, "失败后必须提供重试入口");
  assert.equal(receiptBtn.disabled, false, "失败路径必须收掉 busy，按钮可再点");
  assert.match(b2Text(receiptBtn), /部署全部 2 个能力/);

  await retry.fire("click");
  await page.settle();
  await page.settle();
  assert.deepEqual(deployCalls.map(c => c.name), ["a-review", "a-fixer", "a-fixer"], "重试只重跑失败的能力");
  rows = b2Find(receipt, n => n.dataset && n.dataset.deployCap);
  assert.ok(rows.every(r => r.dataset.deployState === "ok"), "重试成功后逐能力状态都收敛");
  assert.equal(b2Find(receipt, n => n.getAttribute && n.getAttribute("data-pb-deploy-retry") != null).length, 0, "全部成功后重试入口消失");
  assert.ok(page.Mock.state.deployments.some(d => d.ns === "default" && d.capability === "a-review"), "部署事实落到节点");
  assert.ok(page.Mock.state.deployments.some(d => d.ns === "default" && d.capability === "a-fixer"));
  const nextBox = b2Find(page.get("pb-next"), n => n.dataset && n.dataset.pbNext === "deployed")[0];
  assert.ok(nextBox, "部署完成后详情的下一步切到已部署动作");
  assert.equal(b2Find(page.get("pb-next"), n => n.dataset && n.dataset.pbNext === "deploy").length, 0, "部署完成后未部署分支消失");
  const actions = b2Find(nextBox, n => n.tagName === "A").map(n => b2Text(n).trim());
  assert.ok(actions.includes("试跑") && actions.includes("创建触发源") && actions.includes("查看链路"), "已部署后给试跑 / 创建触发源 / 查看链路");
});

test("#1294 playbook detail deploy-all: 详情按钮直接顺序部署全部能力并解锁下一步", async () => {
  const zh = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"), "zh-CN").entries]
      .map(([k, v]) => [k, v.value]),
  );
  const deployCalls = [];
  const page = await b2Page("playbook", "?namespace=default&id=project-chain", async run => {
    await pbCreate(run.req);
    assert.equal((await pbAction(run.req, "install")).status, 200);
    run.sandbox.AnotifyI18n = zh;
    const inner = run.A.api;
    run.A.api = async (url, opts) => {
      const m = /\/capabilities\/([^/]+)\/deploy$/.exec(String(url));
      if (m) deployCalls.push(decodeURIComponent(m[1]));
      return inner(url, opts);
    };
  });
  const btn = b2Find(page.get("pb-next"), n => n.getAttribute && n.getAttribute("data-pb-deploy-all") != null)[0];
  assert.ok(btn, "详情必须给部署全部按钮");
  await btn.fire("click");
  await page.settle();
  await page.settle();
  assert.deepEqual(deployCalls, ["a-review", "a-fixer"], "详情按钮按顺序部署全部能力");
  const currentBtn = b2Find(page.get("pb-next"), n => n.getAttribute && n.getAttribute("data-pb-deploy-all") != null)[0];
  assert.ok(currentBtn);
  assert.equal(currentBtn.disabled, false, "成功路径同样收掉 busy");
  assert.equal(b2Find(page.get("pb-next"), n => n.dataset && n.dataset.pbNext === "deployed").length, 1, "部署成功后下一步动作出现");
});

test("#1294 playbook deploy-all: 未部署下一步、0 节点失败、刷新失败与重试清错", async () => {
  const zh = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"), "zh-CN").entries]
      .map(([k, v]) => [k, v.value]),
  );
  const deployCalls = [];
  let emptyReview = true;
  let failFixer = true;
  let failRefresh = false;
  const page = await b2Page("playbook", "?namespace=default&id=project-chain", async run => {
    await pbCreate(run.req);
    assert.equal((await pbAction(run.req, "install")).status, 200);
    run.sandbox.AnotifyI18n = zh;
    const inner = run.A.api;
    run.A.api = async (url, opts) => {
      const u = String(url);
      if (failRefresh && /\/playbooks\/project-chain$/.test(u) && (!opts || !opts.method || opts.method === "GET")) {
        throw new Error("refresh-boom");
      }
      const m = /\/capabilities\/([^/]+)\/deploy$/.exec(u);
      if (m) {
        const name = decodeURIComponent(m[1]);
        deployCalls.push(name);
        if (name === "a-review" && emptyReview) {
          emptyReview = false;
          return { deployed: [], version: 1 };
        }
        if (name === "a-fixer" && failFixer) {
          failFixer = false;
          throw new Error("boom-fixer");
        }
      }
      return inner(url, opts);
    };
  });
  const deployBranch = () => b2Find(page.get("pb-next"), n => n.dataset && n.dataset.pbNext === "deploy")[0];
  assert.ok(deployBranch(), "未部署时下一步给出 deploy 分支");
  assert.match(b2Text(deployBranch()), /尚未部署/);
  assert.equal(b2Find(page.get("pb-next"), n => n.dataset && n.dataset.pbNext === "deployed").length, 0, "未部署时不得提前给已部署动作");
  failRefresh = true;
  const btn = b2Find(page.get("pb-next"), n => n.getAttribute && n.getAttribute("data-pb-deploy-all") != null)[0];
  await btn.fire("click");
  await page.settle();
  await page.settle();
  assert.deepEqual(deployCalls, ["a-review", "a-fixer"], "0 节点失败后仍继续顺序部署下一个能力");
  let rows = b2Find(page.get("pb-next"), n => n.dataset && n.dataset.deployCap);
  const reviewRow = rows.find(r => r.dataset.deployCap === "a-review");
  assert.equal(reviewRow.dataset.deployState, "failed", "空 deployed 响应判失败");
  assert.match(b2Text(reviewRow), /没有可部署的节点（0 台）/);
  assert.equal(rows.find(r => r.dataset.deployCap === "a-fixer").dataset.deployState, "failed", "部署异常判失败");
  assert.match(b2Text(page.get("pb-next")), /部署结果已返回，但刷新详情失败：refresh-boom/);
  const retry = b2Find(page.get("pb-next"), n => n.getAttribute && n.getAttribute("data-pb-deploy-retry") != null)[0];
  assert.ok(retry, "存在失败项时给重试入口");
  failRefresh = false;
  await retry.fire("click");
  await page.settle();
  await page.settle();
  assert.deepEqual(deployCalls, ["a-review", "a-fixer", "a-review", "a-fixer"], "重试重跑全部失败项");
  rows = b2Find(page.get("pb-next"), n => n.dataset && n.dataset.deployCap);
  assert.ok(rows.every(r => r.dataset.deployState === "ok"), "重试成功逐能力收敛");
  assert.equal(b2Text(page.get("pb-next")).includes("刷新详情失败"), false, "重试成功后上次刷新失败提示不得残留");
  assert.equal(b2Find(page.get("pb-next"), n => n.getAttribute && n.getAttribute("data-pb-deploy-retry") != null).length, 0);
  assert.equal(b2Find(page.get("pb-next"), n => n.dataset && n.dataset.pbNext === "deployed").length, 1, "部署成功后切到已部署下一步");
  assert.equal(deployBranch(), undefined, "部署后未部署分支消失");
});

test("#1294 playbook dry-run receipt: 只给人工部署入口，不出现部署全部按钮或文案", async () => {
  const zh = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"), "zh-CN").entries]
      .map(([k, v]) => [k, v.value]),
  );
  const page = await b2Page("playbook", "?namespace=default&id=project-chain", async run => {
    await pbCreate(run.req);
    run.sandbox.AnotifyI18n = zh;
  });
  page.get("pb-values-json").value = JSON.stringify({ project: "a" });
  await page.get("pb-use-json").fire("click");
  await page.get("btn-dry-run").fire("click");
  await page.settle();
  await page.settle();
  const receipt = page.get("pb-receipt");
  assert.equal(b2Find(receipt, n => n.getAttribute && n.getAttribute("data-pb-deploy-all") != null).length, 0, "试装回执没有部署全部按钮");
  assert.match(b2Text(receipt), /请到能力页选版本与节点，人工部署/);
  assert.equal(b2Text(receipt).includes("部署全部"), false, "试装回执的提示不得指向不存在的部署全部按钮");
  const anchors = b2Find(receipt, n => n.tagName === "A");
  const last = anchors.at(-1);
  assert.equal(String(last.href || last.getAttribute("href") || ""), "capabilities.html?namespace=default", "试装回执保留人工部署入口");
});

test("#1289 local errors use a dedicated kind with no request id, retry or admin routing", () => {
  const { A } = loadAnotify();
  for (const err of [
    new SyntaxError("Unexpected token"),
    { reason: "invalid_json", message: "不是合法 JSON：Unexpected token" },
    A.localError("values 必须是 JSON 对象。"),
  ]) {
    const facts = A.errorFacts(err);
    assert.equal(facts.kind, "local", "local error kind for " + err);
    assert.equal(facts.retry, false, "local errors are not retryable server failures");
    assert.equal(facts.requestId, "", "local errors carry no request id");
    assert.doesNotMatch(facts.title + " " + facts.hint, /管理员|\badmin\b/i);
  }
  assert.equal(A.errorFacts({}).kind, "failed", "empty statusless object keeps the generic fallback");
  assert.equal(A.errorFacts(new Error("events down")).kind, "failed", "unknown statusless errors keep the generic retryable failure");
  assert.equal(A.errorFacts({ reason: "invalid_response", message: "bad shape" }).kind, "failed", "malformed server responses stay retryable failures");
  for (const message of ["Network error", "Failed to fetch", "load failed", "network error"]) {
    const facts = A.errorFacts(A.localError(message));
    assert.equal(facts.kind, "local", "network-like local text stays local: " + message);
    assert.equal(facts.retry, false, "local text is not retryable offline failure: " + message);
  }
  const local = A.localError("坏输入");
  local.requestId = "rid-local";
  const facts = A.errorFacts(local);
  assert.equal(facts.kind, "local");
  assert.equal(facts.requestId, "");
  const node = A.loadErrorNode(local, () => {});
  const text = b2Text(node);
  assert.match(text, /坏输入/);
  assert.doesNotMatch(text, /管理员|\badmin\b|请求 ID|rid-local|重试/i);
  assert.equal(
    b2Find(node, n => n.getAttribute && (n.getAttribute("data-err-action") || n.getAttribute("data-request-id"))).length,
    0,
    "local loadErrorNode renders no retry/copy/request-id actions",
  );
  assert.equal(b2Find(A.loadErrorNode({ status: 503, message: "down" }, () => {}), n => n.getAttribute && n.getAttribute("data-err-action") === "retry").length, 1, "server failures still expose retry");
});

test("#1289 modelPlaybook keeps read-path parse failures retryable", () => {
  const { A } = loadAnotify();
  const err = throwsWith(() => A.model.playbook({ spec: { files: { "playbook.yaml": "spec: &anchor {}" } } }));
  const facts = A.errorFacts(err);
  assert.equal(facts.kind, "failed", "server-stored unsupported YAML is a load failure, not local input");
  assert.equal(facts.retry, true);
  assert.match(err.message, /anchor|alias/i);
});

test("#1289 raw_missing copy has no literal HTML tags in any locale", () => {
  for (const lang of ["zh-CN", "en", "ja", "es"]) {
    const src = readFileSync(path.join(ROOT, "web-src/locales", lang + ".yaml"), "utf8");
    const m = /^\s*raw_missing:\s*(.+)$/m.exec(src);
    assert.ok(m, "raw_missing present in " + lang);
    assert.equal(/<[^>]+>/.test(m[1]), false, "raw_missing must be plain text in " + lang + ": " + m[1]);
    assert.doesNotMatch(m[1], /spec\.files/, "raw_missing should not expose wire field names in " + lang);
  }
});

test("#1289 playbooks import local parse/validation errors are field-level with no server error card", async () => {
  const list = await b2Page("playbooks", "?namespace=default", ({ sandbox }) => {
    sandbox.AnotifyI18n = {
      "pb.v4.raw_missing": "缺少原始模板文件（需包含 playbook.yaml）；不能用摘要保存模板。",
      "pb.v4.file_map_invalid": "完整文件集必须是路径到原文的 JSON 对象。",
      "pb.v4.file_map_values": "完整文件集里的每个文件内容都必须是字符串。",
      "pb.v4.playbook_yaml_required": "文件集中缺少 playbook.yaml。",
      "pb.v4.playbook_yaml_empty": "playbook.yaml 不能为空。",
    };
  });
  const upload = list.get("pb-upload-files");
  const result = list.get("pb-import-result");
  upload.files = [{ name: "broken.json", text: async () => "{" }];
  await upload.fire("change"); await list.settle();
  let errors = b2Find(result, n => n.classList && n.classList.contains("field-error"));
  assert.equal(errors.length, 1, "invalid upload JSON renders a field error");
  assert.match(b2Text(errors[0]), /JSON/);
  assert.doesNotMatch(b2Text(result), /<code>|<\/code>|管理员|\badmin\b|请求 ID|重试/i);
  assert.equal(b2Find(result, n => n.getAttribute && (n.getAttribute("data-err-action") || n.getAttribute("data-raw-content") || n.getAttribute("data-request-id"))).length, 0, "no loadErrorNode payload for local upload errors");
  assert.equal(upload.classList.contains("is-invalid"), true);
  assert.equal(upload.getAttribute("aria-invalid"), "true");
  assert.equal(list.get("pb-input-files").classList.contains("is-invalid"), true);

  const good = { "playbook.yaml": playbookFiles()["playbook.yaml"] };
  upload.files = [{ name: "pack.json", text: async () => JSON.stringify(good) }];
  await upload.fire("change"); await list.settle();
  assert.equal(b2Find(result, n => n.classList && n.classList.contains("field-error")).length, 0, "successful upload clears the field error");
  assert.equal(upload.classList.contains("is-invalid"), false);
  assert.equal(upload.getAttribute("aria-invalid"), null);
  assert.equal(list.get("pb-input-files").classList.contains("is-invalid"), false);
  assert.equal(list.get("pb-input-name").value, "project-chain");

  list.get("pb-input-kind").value = "files";
  list.get("pb-input-files").value = "{";
  const beforePosts = list.calls.filter(c => c.opts && c.opts.method === "POST" && String(c.url).endsWith("/playbooks")).length;
  await list.get("pb-import-form").fire("submit"); await list.settle();
  errors = b2Find(result, n => n.classList && n.classList.contains("field-error"));
  assert.equal(errors.length, 1, "invalid submit JSON renders a field error");
  assert.match(b2Text(errors[0]), /JSON/);
  assert.equal(b2Find(result, n => n.getAttribute && (n.getAttribute("data-err-action") || n.getAttribute("data-raw-content") || n.getAttribute("data-request-id"))).length, 0);
  assert.equal(list.get("pb-input-files").getAttribute("aria-invalid"), "true");
  assert.equal(list.get("pb-create").disabled, false, "local validation failure re-enables the create button");
  assert.equal(list.calls.filter(c => c.opts && c.opts.method === "POST" && String(c.url).endsWith("/playbooks")).length, beforePosts, "invalid JSON never posts to the API");

  list.get("pb-input-files").value = JSON.stringify({ "README.md": "x" });
  await list.get("pb-import-form").fire("submit"); await list.settle();
  errors = b2Find(result, n => n.classList && n.classList.contains("field-error"));
  assert.equal(errors.length, 1, "missing playbook.yaml is a local field error");
  assert.match(b2Text(errors[0]), /缺少 playbook\.yaml/);
  assert.doesNotMatch(b2Text(result), /<code>|<\/code>|管理员|\badmin\b/i);
  assert.equal(list.get("pb-create").disabled, false);

  for (const [value, expected] of [
    ["[]", /JSON 对象/],
    [JSON.stringify({ "playbook.yaml": 1 }), /字符串/],
    [JSON.stringify({ "playbook.yaml": "" }), /不能为空/],
  ]) {
    list.get("pb-input-files").value = value;
    await list.get("pb-import-form").fire("submit"); await list.settle();
    errors = b2Find(result, n => n.classList && n.classList.contains("field-error"));
    assert.equal(errors.length, 1, "each validation cause renders one field error: " + value);
    assert.match(b2Text(errors[0]), expected);
    assert.equal(list.get("pb-input-files").getAttribute("aria-invalid"), "true");
  }
  list.get("pb-input-files").value = "{";
  await list.get("pb-input-files").fire("input");
  assert.equal(b2Find(result, n => n.classList && n.classList.contains("field-error")).length, 0, "editing clears the import field error");
  assert.equal(list.get("pb-input-files").classList.contains("is-invalid"), false);
  assert.equal(list.get("pb-input-files").getAttribute("aria-invalid"), null);
});

test("#1289 playbook values JSON and nested field parse failures are field-level without loadErrorNode", async () => {
  const files = playbookFiles({ edit: d => {
    d["playbook.yaml"].spec.values.properties.payload = { type: "object" };
  } });
  const page = await b2Page("playbook", "?namespace=default&id=project-chain", async ({ sandbox, req }) => {
    sandbox.AnotifyI18n = {
      "pb.v4.values_object": "安装参数必须是 JSON 对象。",
    };
    await pbCreate(req, files);
  });
  const valuesText = page.get("pb-values-json");
  const schemaState = page.get("pb-schema-state");
  valuesText.value = "{bad";
  await page.get("pb-use-json").fire("click"); await page.settle();
  let errors = b2Find(schemaState, n => n.classList && n.classList.contains("field-error"));
  assert.equal(errors.length, 1, "invalid values JSON renders a field error");
  assert.match(b2Text(errors[0]), /JSON/);
  assert.equal(valuesText.classList.contains("is-invalid"), true);
  assert.equal(valuesText.getAttribute("aria-invalid"), "true");
  assert.equal(b2Find(schemaState, n => n.getAttribute && (n.getAttribute("data-err-action") || n.getAttribute("data-raw-content") || n.getAttribute("data-request-id"))).length, 0, "values JSON local error is not loadErrorNode");
  assert.doesNotMatch(b2Text(schemaState), /管理员|\badmin\b|请求 ID|重试/i);

  valuesText.value = "[]";
  await page.get("pb-use-json").fire("click"); await page.settle();
  errors = b2Find(schemaState, n => n.classList && n.classList.contains("field-error"));
  assert.equal(errors.length, 1, "non-object values JSON is a local field error");
  assert.match(b2Text(errors[0]), /对象/);
  assert.equal(valuesText.classList.contains("is-invalid"), true);

  valuesText.value = JSON.stringify({ project: "a" });
  await page.get("pb-use-json").fire("click"); await page.settle();
  assert.equal(b2Find(schemaState, n => n.classList && n.classList.contains("field-error")).length, 0, "valid JSON clears the field error");
  assert.equal(valuesText.classList.contains("is-invalid"), false);
  assert.equal(valuesText.getAttribute("aria-invalid"), null);

  const valuesBox = page.get("pb-values");
  const payload = b2Find(valuesBox, n => n && n.id === "pb-value-payload")[0];
  assert.ok(payload, "object field control exists");
  payload.value = "{bad";
  await payload.fire("input");
  const rendersBefore = page.calls.filter(c => String(c.url).includes("/render")).length;
  await page.get("btn-render").fire("click"); await page.settle();
  errors = b2Find(valuesBox, n => n.classList && n.classList.contains("field-error"));
  assert.equal(errors.length, 1, "nested field parse error is shown on that field");
  assert.match(b2Text(errors[0]), /payload/);
  assert.equal(payload.classList.contains("is-invalid"), true);
  assert.equal(payload.getAttribute("aria-invalid"), "true");
  assert.equal(page.calls.filter(c => String(c.url).includes("/render")).length, rendersBefore, "invalid field JSON does not call render");
  assert.equal(page.get("btn-render").disabled, false, "local validation failure re-enables action buttons");
  assert.equal(b2Find(page.get("pb-action-state"), n => n.getAttribute && (n.getAttribute("data-raw-content") || n.getAttribute("data-err-action"))).length, 0);
  assert.equal(b2Find(page.get("pb-drawer-action-state"), n => n.getAttribute && (n.getAttribute("data-raw-content") || n.getAttribute("data-err-action"))).length, 0);

  payload.value = JSON.stringify({});
  await payload.fire("input");
  assert.equal(b2Find(valuesBox, n => n.classList && n.classList.contains("field-error")).length, 0, "editing the nested field clears its error");
  assert.equal(payload.classList.contains("is-invalid"), false);
  assert.equal(payload.getAttribute("aria-invalid"), null);

  payload.value = "Network error";
  await payload.fire("input");
  const rendersBeforeNetwork = page.calls.filter(c => String(c.url).includes("/render")).length;
  await page.get("btn-render").fire("click"); await page.settle();
  errors = b2Find(valuesBox, n => n.classList && n.classList.contains("field-error"));
  assert.equal(errors.length, 1, "network-like JSON parse text still renders on the nested field");
  assert.match(b2Text(errors[0]), /payload/);
  assert.equal(payload.classList.contains("is-invalid"), true);
  assert.equal(payload.getAttribute("aria-invalid"), "true");
  assert.equal(page.calls.filter(c => String(c.url).includes("/render")).length, rendersBeforeNetwork, "network-like local text does not call render");
  assert.equal(b2Find(page.get("pb-action-state"), n => n.getAttribute && (n.getAttribute("data-raw-content") || n.getAttribute("data-err-action"))).length, 0);
  assert.equal(page.get("btn-render").disabled, false);

  payload.value = "";
  await payload.fire("input");
  valuesText.value = JSON.stringify({ project: "from-json" });
  await page.get("pb-use-json").fire("click"); await page.settle();
  valuesText.value = "{bad";
  await page.get("pb-use-json").fire("click"); await page.settle();
  assert.equal(b2Find(schemaState, n => n.classList && n.classList.contains("field-error")).length, 1, "failed use-json shows its field error");
  valuesText.value = JSON.stringify({ project: "from-form" });
  await valuesText.fire("input");
  assert.equal(b2Find(schemaState, n => n.classList && n.classList.contains("field-error")).length, 0, "editing values JSON clears its error");
  assert.equal(valuesText.classList.contains("is-invalid"), false);
  assert.equal(valuesText.getAttribute("aria-invalid"), null);
  const project = b2Find(valuesBox, n => n && n.id === "pb-value-project")[0];
  assert.ok(project, "project field control exists");
  project.value = "from-form";
  await project.fire("input");
  await page.get("btn-render").fire("click"); await page.settle();
  const lastRender = page.calls.filter(c => String(c.url).includes("/render")).at(-1);
  assert.equal(JSON.parse(lastRender.opts.body).values.project, "from-form", "failed use-json clears the previously applied JSON values");
});

test("#1289 playbook load, reload and save local branches stay field-level", async () => {
  const missingId = await b2Page("playbook", "?namespace=default", ({ sandbox }) => {
    sandbox.AnotifyI18n = { "pb.v4.missing_id": "缺少预案 slug。", "common.err.title.local": "输入有误" };
  });
  await missingId.settle();
  let hints = b2Find(missingId.get("pb-load-state"), n => n.classList && n.classList.contains("field-error"));
  assert.equal(hints.length, 1, "missing id is a local field hint");
  assert.match(b2Text(hints[0]), /缺少预案 slug/);
  assert.equal(missingId.get("pb-badge").textContent, "输入有误");
  assert.equal(b2Find(missingId.get("pb-load-state"), n => n.getAttribute && n.getAttribute("data-err-action") === "retry").length, 0);

  const noRaw = await b2Page("playbook", "?namespace=default&id=project-chain", async run => {
    run.sandbox.AnotifyI18n = {
      "pb.v4.raw_missing": "缺少原始模板文件（需包含 playbook.yaml）；不能用摘要保存模板。",
      "common.err.title.local": "输入有误",
    };
    await pbCreate(run.req);
    run.Mock.state.playbooks[0].files = { "README.md": "x" };
  });
  hints = b2Find(noRaw.get("pb-load-state"), n => n.classList && n.classList.contains("field-error"));
  assert.equal(hints.length, 1, "raw_missing load is a local field hint");
  assert.match(b2Text(hints[0]), /原始模板文件/);
  assert.equal(b2Find(noRaw.get("pb-load-state"), n => n.getAttribute && n.getAttribute("data-err-action") === "retry").length, 0);
  await noRaw.get("pb-reload-template").fire("click"); await noRaw.settle();
  hints = b2Find(noRaw.get("pb-template-state"), n => n.classList && n.classList.contains("field-error"));
  assert.equal(hints.length, 1, "reload raw_missing is a local field hint");
  assert.match(b2Text(hints[0]), /原始模板文件/);
  assert.equal(b2Find(noRaw.get("pb-template-state"), n => n.getAttribute && n.getAttribute("data-err-action") === "retry").length, 0);

  const badYaml = await b2Page("playbook", "?namespace=default&id=project-chain", async run => {
    await pbCreate(run.req);
    run.Mock.state.playbooks[0].files["playbook.yaml"] = "metadata:\n  name: project-chain\nspec: &anchor {}\n";
  });
  assert.equal(b2Find(badYaml.get("pb-load-state"), n => n.getAttribute && n.getAttribute("data-err-action") === "retry").length, 1, "server-stored unsupported YAML remains a retryable load failure");
  assert.equal(b2Find(badYaml.get("pb-load-state"), n => n.classList && n.classList.contains("field-error")).length, 0);

  const saveLocal = await b2Page("playbook", "?namespace=default&id=project-chain", async run => {
    await pbCreate(run.req);
  });
  saveLocal.get("pb-file-content").value = "metadata:\n  name: a\n  name: b\nspec: {}";
  saveLocal.get("pb-file-path").value = "playbook.yaml";
  const originalFetch = saveLocal.sandbox.fetch;
  saveLocal.sandbox.fetch = async (url, opts) => {
    if (String(url).endsWith("/playbooks/project-chain") && opts && opts.method === "PUT") {
      return jsonResponse({ apiVersion: "anotify/v1", kind: "Playbook", metadata: { name: "project-chain", namespace: "default", resourceVersion: "rv-saved" }, spec: {}, status: {} });
    }
    return originalFetch(url, opts);
  };
  await saveLocal.get("pb-save-template").fire("click"); await saveLocal.settle();
  hints = b2Find(saveLocal.get("pb-template-state"), n => n.classList && n.classList.contains("field-error"));
  assert.equal(hints.length, 1, "saved draft parse failure is a local field hint");
  assert.match(b2Text(hints[0]), /YAML|duplicate/i);
  assert.equal(b2Find(saveLocal.get("pb-template-state"), n => n.getAttribute && n.getAttribute("data-err-action") === "retry").length, 0);
  assert.equal(saveLocal.get("pb-save-template").disabled, false);
});

test("#1289 playbook template local hints replace stale state and distinguish causes", async () => {
  const page = await b2Page("playbook", "?namespace=default&id=project-chain", async run => {
    run.sandbox.AnotifyI18n = {
      "pb.v4.invalid_path": "文件路径无效或已存在；请使用预案内相对路径。",
      "pb.v4.entry_required": "playbook.yaml 是唯一入口，不能移除。",
      "pb.v4.file_map_invalid": "完整文件集必须是路径到原文的 JSON 对象。",
      "pb.v4.file_map_values": "完整文件集里的每个文件内容都必须是字符串。",
      "pb.v4.playbook_yaml_required": "文件集中缺少 playbook.yaml。",
      "pb.v4.playbook_yaml_empty": "playbook.yaml 不能为空。",
      "pb.v4.import_file_missing": "请选择要导入的完整文件集 JSON 文件。",
      "pb.v4.import_file_read_failed": "读取所选文件失败，请重新选择后再试。",
    };
    await pbCreate(run.req);
  });
  const templateState = page.get("pb-template-state");
  page.get("pb-new-path").value = "../escape.yaml";
  await page.get("pb-add-file").fire("click");
  let hints = b2Find(templateState, n => n.classList && n.classList.contains("field-error"));
  assert.equal(hints.length, 1, "add invalid path renders a field hint");
  assert.match(b2Text(hints[0]), /文件路径无效/);
  assert.equal(page.get("pb-new-path").classList.contains("is-invalid"), true);
  assert.equal(page.get("pb-new-path").getAttribute("aria-invalid"), "true");
  assert.ok(page.get("pb-new-path").getAttribute("aria-describedby"), "hint is linked with aria-describedby");
  page.get("pb-new-path").value = "README.md";
  await page.get("pb-new-path").fire("input");
  assert.equal(b2Find(templateState, n => n.classList && n.classList.contains("field-error")).length, 0, "editing new path clears the hint");
  assert.equal(page.get("pb-new-path").classList.contains("is-invalid"), false);
  assert.equal(page.get("pb-new-path").getAttribute("aria-invalid"), null);
  await page.get("pb-add-file").fire("click");
  page.get("pb-file-path").value = "playbook.yaml";
  await page.get("pb-file-path").fire("change");
  await page.get("pb-remove-file").fire("click");
  hints = b2Find(templateState, n => n.classList && n.classList.contains("field-error"));
  assert.equal(hints.length, 1, "removing entry renders a field hint");
  assert.match(b2Text(hints[0]), /唯一入口/);
  assert.equal(page.get("pb-file-path").classList.contains("is-invalid"), true);

  const originalFetch = page.sandbox.fetch;
  page.sandbox.fetch = async (url, opts) => {
    if (String(url).endsWith("/playbooks/project-chain") && opts && opts.method === "PUT") {
      return jsonResponse({ kind: "Status", message: "boom", reason: "server_error" }, 500);
    }
    return originalFetch(url, opts);
  };
  await page.get("pb-save-template").fire("click"); await page.settle();
  assert.ok(b2Find(templateState, n => n.getAttribute && n.getAttribute("data-err-action")).length >= 1, "server failure still renders loadErrorNode");
  page.sandbox.fetch = originalFetch;
  page.get("pb-new-path").value = "";
  await page.get("pb-add-file").fire("click");
  assert.equal(b2Find(templateState, n => n.getAttribute && (n.getAttribute("data-err-action") || n.getAttribute("data-raw-content"))).length, 0, "local hint replaces the stale server error card");
  hints = b2Find(templateState, n => n.classList && n.classList.contains("field-error"));
  assert.equal(hints.length, 1);
  assert.match(b2Text(hints[0]), /文件路径无效/);

  const importMap = page.get("pb-import-map");
  const setImport = async file => {
    importMap.files = file == null ? [] : [file];
    await importMap.fire("change", { target: importMap });
    await page.settle();
  };
  await setImport({ text: async () => "{" });
  hints = b2Find(templateState, n => n.classList && n.classList.contains("field-error"));
  assert.equal(hints.length, 1, "import invalid JSON renders a field hint");
  assert.match(b2Text(hints[0]), /JSON/);
  assert.equal(importMap.classList.contains("is-invalid"), true);
  assert.equal(page.get("pb-new-path").classList.contains("is-invalid"), false, "only the active control is marked");
  for (const [file, expected] of [
    [{ text: async () => "[]" }, /JSON 对象/],
    [{ text: async () => JSON.stringify({ "playbook.yaml": 1 }) }, /字符串/],
    [{ text: async () => JSON.stringify({ "README.md": "x" }) }, /缺少 playbook\.yaml/],
    [{ text: async () => JSON.stringify({ "playbook.yaml": "" }) }, /不能为空/],
  ]) {
    await setImport(file);
    hints = b2Find(templateState, n => n.classList && n.classList.contains("field-error"));
    assert.equal(hints.length, 1, "single local hint for each import validation cause");
    assert.match(b2Text(hints[0]), expected);
    assert.equal(b2Find(templateState, n => n.getAttribute && (n.getAttribute("data-err-action") || n.getAttribute("data-raw-content"))).length, 0);
  }
  await setImport();
  hints = b2Find(templateState, n => n.classList && n.classList.contains("field-error"));
  assert.equal(hints.length, 1);
  assert.match(b2Text(hints[0]), /选择要导入/);
  await setImport({ text: async () => { throw new Error("io"); } });
  hints = b2Find(templateState, n => n.classList && n.classList.contains("field-error"));
  assert.equal(hints.length, 1);
  assert.match(b2Text(hints[0]), /读取所选文件失败/);
  assert.doesNotMatch(b2Text(hints[0]), /不是合法 JSON/);
  const valid = JSON.stringify({ "playbook.yaml": JSON.stringify({ metadata: { name: "project-chain" }, spec: {} }) });
  await setImport({ text: async () => valid });
  assert.equal(b2Find(templateState, n => n.classList && n.classList.contains("field-error")).length, 0, "valid import clears the field hint");
  assert.equal(importMap.classList.contains("is-invalid"), false);
  assert.equal(importMap.getAttribute("aria-invalid"), null);
});

test("R1 namespace deep link: playbooks list and capabilities actions bind the URL namespace (empty storage)", async () => {
  const list = await b2Page('playbooks', '?namespace=prod', async run => { await pbCreate(run.req, playbookFiles(), 'prod'); });
  assert.equal(list.A.readScope().namespace, 'prod');
  assert.equal(list.sandbox.localStorage.getItem('anotify.scope'), null, 'deep link leaves the persisted scope untouched');
  assert.ok(list.fetches.some(c => c.url === '/v1/namespaces/prod/playbooks'));
  assert.equal(list.fetches.some(c => c.url.includes('/namespaces/default/')), false);
  assert.equal(b2Text(list.get('pb-grid')).includes('project-chain'), true, 'prod card really rendered');
  list.get('pb-input-name').value = 'second-pack';
  list.get('pb-input-files').value = JSON.stringify(playbookFiles({ slug: 'second-pack' }));
  list.get('pb-input-kind').value = 'files';
  await list.get('pb-import-form').fire('submit'); await list.settle();
  const created = list.calls.filter(c => c.opts && c.opts.method === 'POST' && c.url.endsWith('/playbooks')).at(-1);
  assert.equal(created.url, '/v1/namespaces/prod/playbooks');
  assert.equal(JSON.parse(created.opts.body).metadata.namespace, 'prod');
  assert.ok(list.Mock.state.playbooks.some(p => p.ns === 'prod' && p.name === 'second-pack'));

  const caps = await b2Page('capabilities', '?namespace=prod');
  assert.equal(caps.A.readScope().namespace, 'prod');
  assert.equal(caps.sandbox.localStorage.getItem('anotify.scope'), null, 'deep link leaves the persisted scope untouched');
  // 断言的是「绑定的是 URL 里的 namespace」，不是「URL 没有查询串」；
  // #377 分页之后 nsList 显式带 limit=500（整份列表用于计数/建图）。
  assert.ok(caps.fetches.some(c => c.url === '/v1/namespaces/prod/capabilities?limit=500'));
  assert.equal(caps.fetches.some(c => c.url.includes('/namespaces/default/')), false, 'capabilities must not read default');
  const capRow = () => b2Find(caps.get('caps-list'), n => n.getAttribute && n.getAttribute('data-cap') === 'report.send')[0];
  assert.ok(capRow(), 'prod-only capability must be listed');
  // 行里只剩一个「详情」链接：它必须把 URL 的 namespace 带进详情页（写动作都在那边）。
  const detailHref = b2Find(capRow(), n => n.getAttribute && n.getAttribute('data-act') === 'open')[0].getAttribute('href');
  assert.equal(detailHref, 'capability.html?namespace=prod&name=report.send', 'row detail link binds the URL namespace');
  // 删除（列表页已无此动作）直接在详情页驱动同一份真实点击链
  const detail = await b2Page('capability', '?namespace=prod&name=report.send');
  assert.equal(detail.A.readScope().namespace, 'prod');
  assert.equal(detail.sandbox.localStorage.getItem('anotify.scope'), null, 'deep link leaves the persisted scope untouched');
  assert.equal(detail.calls.some(c => c.url.includes('/namespaces/default/')), false, 'capability detail must not read default');
  await b2Find(detail.get('cap-actions'), n => n.getAttribute && n.getAttribute('data-act') === 'delete')[0].fire('click'); await detail.settle();
  await detail.get('del-submit').fire('click'); await detail.settle();
  const del = detail.calls.filter(c => c.opts && c.opts.method === 'DELETE').at(-1);
  assert.match(del.url, /^\/v1\/namespaces\/prod\/capabilities\/report\.send\?resourceVersion=/);
  assert.equal(detail.Mock.state.capabilities.some(c => c.ns === 'prod' && c.name === 'report.send'), false);
  assert.ok(detail.Mock.state.capabilities.some(c => c.ns === 'default' && c.name === 'fixer'), 'default resources untouched');
});

test("R1 scope rule: URL namespace wins at entry (mount/ensureScope), in-page switch wins afterwards", () => {
  const entry = loadAnotify({ storage: {} });
  entry.sandbox.URLSearchParams = URLSearchParams;
  entry.sandbox.location.search = '?namespace=prod';
  entry.sandbox.console = { log() {}, error() {}, warn() {} };
  entry.A.mountLayout({ active: 'index' }); // fake document has no #page-main → early return, adoption already done
  assert.equal(entry.A.readScope().namespace, 'prod', 'mount must adopt the URL namespace before rendering the sidebar');
  assert.equal(entry.A.scopeNamespace(), 'prod');
  assert.equal(entry.store.has('anotify.scope'), false, 'deep link adoption must not write the persisted global scope');
  // 页内选择器改过的 scope 不能被后续请求/重复 adopt 顶回 URL 旧值
  entry.A.saveScope({ namespace: 'team-a' });
  entry.A.ensureScope();
  entry.A.adoptUrlNamespace();
  assert.equal(JSON.parse(entry.store.get('anotify.scope')).namespace, 'team-a');
  assert.equal(entry.A.readScope().namespace, 'team-a');
});

test("R1 graph clicks: baseGraph 页面的节点 id 是能力名，点击落到该能力的规范化 Task；无底图时才用任务 id", async () => {
  const trace = await b2Page('trace', '?namespace=default&traceUID=trace_mock_t1');
  const traceSpec = trace.get('trace-graph')._mountSpec;
  assert.equal(typeof traceSpec.onNodeClick, 'function');
  assertBaseGraph(traceSpec, 'trace page');
  const taskIds = b2Find(trace.get('trace-tasks'), n => n.tagName === 'A')
    .map(a => String(a.getAttribute('href')).split('id=')[1]);
  assert.ok(taskIds.length >= 7, 'trace 页仍列出全部逻辑任务');
  const capId = traceSpec.nodes.map(n => String(n.id)).find(id => id !== '__trigger__');
  traceSpec.onNodeClick({ id: capId });
  const href = String(trace.sandbox.location.href);
  assert.match(href, /^task\.html\?namespace=default&id=tsk_mock_\d+$/, '底图节点点击必须落到规范化任务：' + href);
  assert.ok(taskIds.includes(href.split('id=')[1]), '点到的任务必须真实存在于这条 trace：' + href);

  const index = await b2Page('index', '?namespace=default');
  const indexIds = assertBaseGraph(index.get('flow-host')._mountSpec, 'index flow');
  index.get('flow-host')._mountSpec.onNodeClick({ id: indexIds.find(id => id !== '__trigger__') });
  assert.match(String(index.sandbox.location.href), /^task\.html\?namespace=default&id=tsk_mock_/, '首页底图节点同样落到任务详情');

  // 有底图：节点 id 是能力名；回调必须交出规范化 Task（name），不是不存在的 id
  const { sandbox, req } = loadMock({ graphs: true });
  const G = sandbox.AnotifyGraphs;
  const [srcRes, capRes, edgeRes, traceRes] = await Promise.all([
    req('/v1/namespaces/default/sources'),
    req('/v1/namespaces/default/capabilities'),
    req('/v1/namespaces/default/edges'),
    req('/v1/namespaces/default/traces/trace_mock_t1'),
  ]);
  const src = srcRes.body.items.find(s => s.metadata.name === 'deploy-hook');
  const topology = G.sourceTopology({ sources: [src], source: src, capabilities: capRes.body.items, edges: edgeRes.body.items });
  const host = fakeNode();
  const clicks = [];
  G.taskChain(host, { tasks: traceRes.body.tasks, baseGraph: topology, sourceLabel: 'deploy-hook',
    t: stubT, onNodeClick: task => clicks.push(task) });
  assert.ok(host._mountSpec.nodes.some(n => n.id === 'analyze-pr'));
  host._mountSpec.onNodeClick({ id: 'analyze-pr' });
  assert.equal(clicks.length, 1);
  assert.ok(clicks[0].name && clicks[0].name.startsWith('tsk_mock_'), 'callback carries the canonical task name');
  assert.equal('id' in clicks[0], false, 'no invented id fallback');

  // 无底图（没有源拓扑）：节点 id 退回任务名，回调直接拿到该任务。
  const plainHost = fakeNode();
  const plainClicks = [];
  G.taskChain(plainHost, { tasks: traceRes.body.tasks, sourceLabel: 'deploy-hook',
    t: stubT, onNodeClick: task => plainClicks.push(task) });
  assert.equal(plainHost._mountSpec.nodes.map(n => n.id).includes('tsk_mock_3'), true, '无底图时节点 id 是任务名');
  plainHost._mountSpec.onNodeClick({ id: 'tsk_mock_3' });
  assert.equal(plainClicks.length, 1);
  assert.equal(plainClicks[0].name, 'tsk_mock_3', '直接点任务 id 也交出同一个任务');
  host._mountSpec.onNodeClick({ id: 'ghost-node' });
  assert.equal(clicks.length, 1, 'unknown nodes never fabricate a task');
});

test("R1 cross-page links: Playbook source links emit name; the read-only source-detail destination really requests it", async () => {
  /* source.html 已删除（v4 决策 B-4）：fire 与回执动作只剩源列表页（由 R1b sources LIST
   * 覆盖），详情页只读。这里钉的是列表/预案页 → 详情页的链接形状与目标页真的取数据。 */
  const page = await b2Page('playbook', '?namespace=default&id=project-chain', async run => {
    await pbCreate(run.req);
    await pbAction(run.req, 'install');
  });
  const sourceLinks = b2Find(page.get('pb-items'), n => n.tagName === 'A' && String(n.href).startsWith('source-detail.html?'));
  assert.ok(sourceLinks.length, 'installed source must be linked');
  const href = sourceLinks[0].href;
  assert.match(href, /[?&]name=a-push/);
  assert.equal(href.includes('&id='), false, 'Source detail reads name, not id');
  // 每个 b2Page 是新 mock：目标页的实例里也装同一份预案包，a-push 才真的存在。
  const detail = await b2Page('source-detail', '?' + href.split('?')[1], async run => {
    await pbCreate(run.req);
    await pbAction(run.req, 'install');
  });
  assert.ok(detail.fetches.some(c => c.url === '/v1/namespaces/default/sources/a-push'), 'destination really reads the source');
  assert.match(b2Text(detail.get('src-detail-name')), /a-push/);
  assert.equal(b2Text(detail.get('src-detail-state')).trim(), '', 'no empty/error state once the source really loaded');
});

test("R1 mock versions: archived content immutable (PATCH 400 immutable_field, POST 同版本 400 version_content_immutable) and latest=max", async () => {
  const { req, Mock } = loadMock();
  const base = '/v1/namespaces/default/capabilities';
  const one = base + '/r1-versioned';
  const body = (version, script) => ({ apiVersion: 'anotify/v1', kind: 'Capability',
    metadata: Object.assign({ name: 'r1-versioned' }, version == null ? {} : { version }),
    spec: { next: [], run: { entrypoint: 'run.sh', files: { 'run.sh': script } } } });
  const created = await req(base, jsonInit('POST', body(1, '#!/bin/sh\necho v1\n')));
  assert.equal(created.status, 201, JSON.stringify(created.body));
  const v1Before = plain((await req(one + '/versions/1?includeBody=true')).body);
  const patch = (spec, rv, version) => req(one, jsonInit('PATCH', Object.assign(
    { apiVersion: 'anotify/v1', kind: 'Capability', metadata: Object.assign({ name: 'r1-versioned', resourceVersion: rv }, version == null ? {} : { version }), spec },
  )));
  const row = () => Mock.state.capabilities.find(c => c.ns === 'default' && c.name === 'r1-versioned');

  // 改正文的路只有 POST（内容寻址）：PATCH 带 run 直接 400 immutable_field，
  // 且 whole-state 一个字节都不动。
  const wholeBeforePatch = allFacts(Mock);
  const rejectedPatch = await patch({ next: [], run: { entrypoint: 'run.sh', files: { 'run.sh': '#!/bin/sh\necho v2\n' } } }, created.body.metadata.resourceVersion);
  assert.equal(rejectedPatch.status, 400);
  assert.equal(rejectedPatch.body.reason, 'immutable_field');
  assert.equal(allFacts(Mock), wholeBeforePatch, 'immutable_field rejection must preserve the complete Mock.state');

  const v2 = await req(base, jsonInit('POST', body(undefined, '#!/bin/sh\necho v2\n')));
  assert.equal(v2.status, 201, JSON.stringify(v2.body));
  assert.equal(v2.body.metadata.version, 2);
  const before = JSON.stringify(row());
  const wholeBefore = allFacts(Mock);

  // 归档版本 v1：显式同版本 + 异正文 → POST 400 version_content_immutable，whole-state 不变
  const overwrite = await req(base, jsonInit('POST', body(1, '#!/bin/sh\necho overwritten\n')));
  assert.equal(overwrite.status, 400);
  assert.equal(overwrite.body.reason, 'version_content_immutable');
  assert.equal(JSON.stringify(row()), before, 'rejection must not mutate any fact');
  assert.equal(allFacts(Mock), wholeBefore, 'rejection must preserve the complete Mock.state');
  const v1After = plain((await req(one + '/versions/1?includeBody=true')).body);
  assert.deepEqual(v1After.spec, v1Before.spec, 'archived spec stays byte-identical after a rejected overwrite');
  assert.equal(v1After.status.digest, v1Before.status.digest, 'archived digest stays stable');

  // 当前版本必须仍是 max(metadata.version)，历史里没有重复版本号
  const versions = (await req(one + '/versions')).body.items;
  assert.deepEqual(versions.map(v => v.metadata.version), [2, 1]);
  assert.equal(Math.max(...versions.map(v => v.metadata.version)), (await req(one)).body.metadata.version);

  // 显式旧版本 + 同内容：内容寻址复用（不新开版本、不降当前版本）
  const noop = await req(base, jsonInit('POST', body(1, '#!/bin/sh\necho v1\n')));
  assert.equal(noop.status, 201);
  assert.equal(noop.body.metadata.version, 1, '同内容复用那一行');
  assert.equal((await req(one)).body.metadata.version, 2, '当前版本仍是 max');
  assert.deepEqual((await req(one + '/versions')).body.items.map(v => v.metadata.version), [2, 1]);

  // 显式更大的版本号：插入该版本，当前 = max
  assert.equal((await req(base, jsonInit('POST', body(5, '#!/bin/sh\necho v5\n')))).status, 201);
  assert.equal((await req(one)).body.metadata.version, 5);
  // 比历史最大值小的“空洞”显式版本也允许落库（真服务不禁止），但当前版本不会因此降低
  const holeBefore = JSON.stringify(row());
  const hole = await req(base, jsonInit('POST', body(3, '#!/bin/sh\necho v3\n')));
  assert.equal(hole.status, 201, JSON.stringify(hole.body));
  assert.equal(hole.body.metadata.version, 3);
  assert.notEqual(JSON.stringify(row()), holeBefore, '显式版本 3 真的落库');
  assert.equal((await req(one)).body.metadata.version, 5, '当前版本 = max(metadata.version)，不被空洞版本拉低');
  assert.deepEqual((await req(one + '/versions')).body.items.map(v => v.metadata.version), [5, 3, 2, 1]);
});

test("R1 writeOnly masking: integer/boolean/object/array leaves stay secret in receipt/history/Status; render+digest keep raw", async () => {
  const files = playbookFiles({ edit: d => {
    d['playbook.yaml'].spec.values = { type: 'object', additionalProperties: false, required: ['project'], properties: {
      project: { type: 'string', pattern: '^[a-z][a-z0-9-]*$' },
      env: { type: 'string', default: 'prod' },
      credential: { type: 'string', writeOnly: true },
      accessCode: { type: 'integer', writeOnly: true },
      flagOn: { type: 'boolean', writeOnly: true },
      blobData: { type: 'object', writeOnly: true },
      listData: { type: 'array', writeOnly: true },
      nested: { type: 'array', items: { type: 'object', properties: { code: { type: 'string', writeOnly: true } } } },
    } };
    d['sources/on-push.yaml'].spec.config.secret = '{{values.credential}}';
  } });
  const { req, Mock } = loadMock();
  await pbCreate(req, files);
  const values = { project: 'a', credential: 'cred-string-sentinel', accessCode: 987654321, flagOn: true,
    blobData: { inner: 'blob-secret-sentinel' }, listData: ['list-secret-sentinel'], nested: [{ code: 'nested-secret-sentinel' }] };
  const sentinels = ['cred-string-sentinel', '987654321', 'blob-secret-sentinel', 'list-secret-sentinel', 'nested-secret-sentinel'];
  const renderRes = await pbAction(req, 'render', values);
  assert.equal(renderRes.status, 200, JSON.stringify(renderRes.body));
  const render = renderRes.body;
  assert.equal(render.values.accessCode, 987654321, 'raw values only live in render');
  assert.equal(render.values.flagOn, true);

  const receiptRes = await pbAction(req, 'install', values);
  assert.equal(receiptRes.status, 200, JSON.stringify(receiptRes.body));
  const receipt = receiptRes.body;
  assert.equal(receipt.values.project, 'a');
  assert.equal(receipt.values.credential, '***');
  assert.equal(receipt.values.accessCode, '***', 'numeric writeOnly must be schema-masked');
  assert.equal(receipt.values.flagOn, '***', 'boolean writeOnly must be schema-masked');
  assert.equal(receipt.values.blobData, '***', 'object writeOnly must be masked');
  assert.equal(receipt.values.listData, '***', 'array writeOnly must be masked');
  assert.deepEqual(receipt.values.nested, [{ code: '***' }], 'nested array leaves stay masked');
  for (const secret of sentinels) assert.equal(JSON.stringify(receipt).includes(secret), false, 'receipt leaks ' + secret);
  assert.equal(receipt.valuesDigest, render.valuesDigest, 'raw values still define the digest');
  assert.equal(Mock.state.playbookInstalls[0].valuesDigest, receipt.valuesDigest);

  // 安装历史（groups / single receipt）同样脱敏；持久化的应用值仍是原文
  const groups = (await req('/v1/namespaces/default/playbooks/project-chain/installs')).body;
  for (const secret of sentinels) assert.equal(JSON.stringify(groups).includes(secret), false, 'install history leaks ' + secret);
  assert.equal(groups.installs[0].values.accessCode, '***');
  assert.equal((await req('/v1/namespaces/default/playbooks/project-chain/installs/' + receipt.install.id)).body.values.blobData, '***');
  assert.equal(Mock.state.sources.find(s => s.name === 'a-push').config.secret, 'cred-string-sentinel', 'app config keeps the real credential');
  const source = (await req('/v1/namespaces/default/sources/a-push')).body;
  assert.equal(source.spec.config.secret, undefined); assert.equal(source.spec.config.secretSet, true);

  // 冲突 Status.details 只能给摘要，不能回显 writeOnly 原文
  const other = Object.assign({}, values, { credential: 'second-cred-sentinel' });
  const err = await pbAction(req, 'install', other);
  assert.equal(err.status, 400); assert.equal(err.body.reason, 'playbook_conflict');
  assert.ok(JSON.stringify(err.body).includes('config.secret'), 'conflict still names the differing field');
  for (const secret of sentinels.concat(['second-cred-sentinel'])) {
    assert.equal(JSON.stringify(err.body).includes(secret), false, 'Status.details leaks ' + secret);
  }
});

test("R1 namespace config: 保存把 CAS 令牌绑在已加载的 RV 上、写 /yaml、不跨命名空间；刷新失败与 saved 同时可见", async () => {
  /* #436/#476：编辑器在 namespace.html(?name=)，/config 只剩 GET，写入口是 PUT …/yaml。 */
  const run = await b2Page('namespace', '?name=default', ({ sandbox, Mock }) => {
    Mock.state.namespaces.find(n => n.name === 'default').rv = 'shared-config-rv';
    Mock.state.namespaces.find(n => n.name === 'prod').rv = 'shared-config-rv';
    const original = sandbox.fetch;
    let failDefaultRead = false;
    sandbox.fetch = (url, opts = {}) => {
      const u = String(url);
      if (failDefaultRead && u === '/v1/namespaces/default/config' && !opts.method) {
        failDefaultRead = false;
        return original('/v1/namespaces/default/missing-endpoint'); // 真实 501 Status：读失败
      }
      return original(url, opts);
    };
    sandbox.r1 = { failDefaultRead: () => { failDefaultRead = true; } };
  });
  assert.equal(typeof run.get('namespace-save').onclick, 'function', 'namespace 页必须真的接上配置编辑器（防止页面再搬走时静默变绿）');
  const nsAdvanced = readFileSync(path.join(ROOT, 'web-src/pages/namespace.html'), 'utf8').match(/<details[^>]*id="ns-advanced"[^>]*>/);
  assert.ok(nsAdvanced, 'namespace 页必须有「高级」折叠块 #ns-advanced');
  assert.doesNotMatch(nsAdvanced[0], /\bopen\b/, '高级原始编辑区默认收起（#1124）');
  const vars = () => JSON.parse(run.get('namespace-vars').value);
  assert.deepEqual(vars(), plain(run.Mock.state.nsVars.default));
  assert.match(run.get('namespace-revisions').textContent, /resourceVersion=shared-config-rv/);
  const editor = run.get('namespace-yaml-editor');
  const YD = run.sandbox.AnotifyYamlDoc;
  assert.match(editor.value, /kind: Namespace/);
  const setVars = async next => {
    const edited = YD.edit('Namespace', editor.value, { spec: { vars: next } });
    assert.equal(edited.problems.length, 0);
    editor.value = edited.text;
    await editor.fire('input');
  };

  await setVars({ ONLY_DEFAULT: 'saved-in-default' });
  await run.get('namespace-save').onclick(); await run.settle();
  const put = run.calls.filter(c => c.opts && c.opts.method === 'PUT').at(-1);
  assert.ok(put, '保存必须发一次 PUT');
  assert.equal(put.url, '/v1/namespaces/default/yaml', '唯一写入口是 /yaml');
  const yaml = JSON.parse(put.opts.body).yaml;
  assert.match(yaml, /resourceVersion:\s*"?shared-config-rv"?/, 'CAS 用的是加载时拿到的 RV');
  assert.match(yaml, /ONLY_DEFAULT: saved-in-default/, '草稿写进了整份文档');
  assert.deepEqual(plain(run.Mock.state.nsVars.default), { ONLY_DEFAULT: 'saved-in-default' });
  assert.deepEqual(plain(run.Mock.state.nsVars.prod), { NOTIFY_URL: 'https://hooks.example/notify/prod', SLACK_CHANNEL: '#prod' },
    'prod config must never receive the default draft');
  assert.match(b2Text(run.get('namespace-state')), /namespace\.v4\.saved/, '保存成功要报出来');

  run.sandbox.r1.failDefaultRead();
  await setVars({ ONLY_DEFAULT: 'second-save' });
  await run.get('namespace-save').onclick(); await run.settle();
  const state = b2Text(run.get('namespace-state'));
  assert.match(state, /namespace\.v4\.saved/, 'the save itself is still reported');
  assert.match(state, /服务端出错/, '#1123：刷新失败的说明走 errorFacts 分级（不再拼机器原文）');
  assert.doesNotMatch(state, /501/, '状态码不上屏');
  assert.equal(run.calls.some(c => c.opts && c.opts.method === 'PUT' && c.url === '/v1/namespaces/prod/yaml'), false, 'no namespace write ever crosses scopes');
});

test("R1 namespace edit surface: YAML 可编辑、原始 JSON 只读、保存反馈说明生效时机", async () => {
  const html = readFileSync(path.join(ROOT, 'web-src/pages/namespace.html'), 'utf8');
  const raw = html.match(/<textarea[^>]*id="namespace-vars"[^>]*>/);
  assert.ok(raw, '保留原始 JSON 只读预览');
  assert.match(raw[0], /\breadonly\b/, '原始 JSON 不得再可编辑');
  assert.doesNotMatch(raw[0], /\bdisabled\b/, '只读预览仍可读可选中');
  const yaml = html.match(/<textarea[^>]*id="namespace-yaml-editor"[^>]*>/);
  assert.ok(yaml, '命名空间页必须有 YAML 编辑框');
  assert.doesNotMatch(yaml[0], /\breadonly\b/, 'YAML 编辑框必须可编辑');
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries].map(([k, v]) => [k, v.value]),
  );
  const run = await b2Page('namespace', '?name=default', ({ sandbox }) => {
    sandbox.AnotifyI18n = Object.assign({}, sandbox.AnotifyI18n, {
      'namespace.v4.saved': dict['namespace.v4.saved'],
      'namespace.v4.vars_saved': dict['namespace.v4.vars_saved'],
    });
  });
  const editor = run.get('namespace-yaml-editor');
  const YD = run.sandbox.AnotifyYamlDoc;
  assert.match(editor.value, /kind: Namespace/);
  assert.equal(editor.disabled, false);
  assert.deepEqual(JSON.parse(run.get('namespace-vars').value), plain(run.Mock.state.nsVars.default));
  const edited = YD.edit('Namespace', editor.value, { spec: { vars: { YAML_EDIT: 'saved-through-yaml' } } });
  assert.equal(edited.problems.length, 0);
  editor.value = edited.text;
  await editor.fire('input');
  assert.equal(run.get('namespace-save').disabled, false);
  await run.get('namespace-save').onclick();
  await run.settle();
  await run.settle();
  const put = run.calls.filter(c => c.opts?.method === 'PUT').at(-1);
  assert.equal(put.url, '/v1/namespaces/default/yaml');
  assert.equal(JSON.parse(put.opts.body).yaml, edited.text, '保存发送编辑框里的整份 YAML 原文');
  assert.deepEqual(plain(run.Mock.state.nsVars.default), { YAML_EDIT: 'saved-through-yaml' });
  assert.equal(b2Text(run.get('namespace-state')), dict['namespace.v4.saved'], '保存反馈说明新任务立即生效、已接受任务不受影响');
  assert.equal(editor.value, run.get('namespace-yaml-text').textContent, '保存后用服务端规范化文档回填编辑框与当前文档');
  assert.equal(run.get('namespace-save').hasAttribute('aria-busy'), false);

  run.get('namespace-vars-add').onclick();
  const editing = b2Find(run.get('namespace-effective-vars'), n => n && n.dataset && n.dataset.editing === 'true')[0];
  assert.ok(editing, '表格新增行进入编辑态');
  b2Find(editing, n => n && n.dataset && n.dataset.field === 'name')[0].value = 'TABLE_EDIT';
  b2Find(editing, n => n && n.dataset && n.dataset.field === 'value')[0].value = 'table-value';
  b2Find(editing, n => n && n.dataset && n.dataset.act === 'vars-apply')[0].onclick();
  await run.get('namespace-vars-save').onclick();
  await run.settle();
  await run.settle();
  assert.equal(run.Mock.state.nsVars.default.TABLE_EDIT, 'table-value');
  assert.equal(b2Text(run.get('namespace-vars-state')), dict['namespace.v4.vars_saved'], '表格保存反馈也说明生效时机');
});

test("R1 namespace YAML save: 409 保留草稿并刷新当前文档，校验失败回显字段错误且释放 busy", async () => {
  const run = await b2Page('namespace', '?name=default');
  const editor = run.get('namespace-yaml-editor');
  const staleDoc = editor.value.replace(/resourceVersion:.*/, 'resourceVersion: "stale"');
  assert.notEqual(staleDoc, editor.value);
  editor.value = staleDoc;
  await editor.fire('input');
  await run.get('namespace-save').onclick();
  await run.settle();
  await run.settle();
  assert.equal(editor.value, staleDoc, '409 不覆盖用户草稿');
  assert.notEqual(run.get('namespace-yaml-text').textContent, staleDoc, '409 后当前文档回到服务端最新原文');
  assert.match(run.get('namespace-yaml-text').textContent, /resourceVersion:/);
  assert.equal(run.get('namespace-save').hasAttribute('aria-busy'), false);
  assert.equal(run.get('namespace-save').disabled, false);
  assert.equal(b2Text(run.get('namespace-state')).includes('namespace.v4.saved'), false, '冲突不能报保存成功');

  const originalFetch = run.sandbox.fetch;
  run.sandbox.fetch = async (url, opts = {}) => String(url) === '/v1/namespaces/default/yaml' && opts.method === 'PUT'
    ? jsonResponse({ kind: 'Status', reason: 'value_invalid', details: { causes: [{ field: 'spec.vars', message: 'must be a map' }] } }, 400)
    : originalFetch(url, opts);
  const badDoc = run.get('namespace-yaml-text').textContent.replace(/spec:\n[\s\S]*$/, 'spec:\n  vars: []\n');
  editor.value = badDoc;
  await editor.fire('input');
  await run.get('namespace-save').onclick();
  await run.settle();
  const errors = b2Find(run.get('namespace-yaml-errors'), n => n && n.tagName === 'LI');
  assert.equal(errors.length, 1, '校验失败在编辑区列出字段原因');
  assert.match(b2Text(errors[0]), /spec\.vars/);
  assert.match(b2Text(run.get('namespace-state')), /nodes\.v4\.yaml_invalid/);
  assert.equal(editor.value, badDoc, '校验失败保留草稿');
  assert.equal(run.get('namespace-save').hasAttribute('aria-busy'), false, '失败路径也要摘掉 busy');
  assert.equal(run.get('namespace-save').disabled, false, '失败后允许修改再保存');
});

test("R1 namespace YAML draft: 表格保存前确认覆盖草稿，取消保留草稿不写", async () => {
  const run = await b2Page('namespace', '?name=default');
  let answer = false;
  const asks = [];
  run.A.confirmDanger = async opts => { asks.push(opts || {}); return answer; };
  const editor = run.get('namespace-yaml-editor');
  const draft = editor.value + '\n';
  editor.value = draft;
  await editor.fire('input');
  run.get('namespace-vars-add').onclick();
  const editing = b2Find(run.get('namespace-effective-vars'), n => n && n.dataset && n.dataset.editing === 'true')[0];
  assert.ok(editing, '表格新增行进入编辑态');
  b2Find(editing, n => n && n.dataset && n.dataset.field === 'name')[0].value = 'DRAFT_TABLE';
  b2Find(editing, n => n && n.dataset && n.dataset.field === 'value')[0].value = 'v';
  b2Find(editing, n => n && n.dataset && n.dataset.act === 'vars-apply')[0].onclick();
  await run.get('namespace-vars-save').onclick();
  await run.settle();
  assert.equal(asks.at(-1)?.body, 'nodes.v4.vars_save_yaml_confirm');
  assert.equal(run.calls.some(c => c.opts?.method === 'PUT'), false, '取消后不写');
  assert.equal(editor.value, draft, '取消后 YAML 草稿原样保留');
  answer = true;
  await run.get('namespace-vars-save').onclick();
  await run.settle();
  await run.settle();
  assert.equal(asks.at(-1).body, 'nodes.v4.vars_save_yaml_confirm');
  assert.equal(run.calls.filter(c => c.opts?.method === 'PUT').length, 1);
  assert.equal(run.Mock.state.nsVars.default.DRAFT_TABLE, 'v');
  assert.notEqual(editor.value, draft, '确认后编辑框改为新文档');
  assert.equal(run.get('namespace-vars-save').disabled, true);
});

test("R1 namespace YAML save: 409 刷新 config 投影与表格 CAS，保留草稿", async () => {
  const run = await b2Page('namespace', '?name=default');
  const row = run.Mock.state.namespaces.find(n => n.name === 'default');
  const editor = run.get('namespace-yaml-editor');
  const staleDoc = editor.value.replace(/resourceVersion:.*/, 'resourceVersion: "stale"');
  assert.notEqual(staleDoc, editor.value);
  row.rv = 'server-latest-rv';
  run.Mock.state.nsVars.default = { REMOTE: 'latest' };
  editor.value = staleDoc;
  await editor.fire('input');
  await run.get('namespace-save').onclick();
  await run.settle();
  await run.settle();
  assert.equal(editor.value, staleDoc, '409 保留用户草稿');
  assert.match(run.get('namespace-revisions').textContent, /resourceVersion=server-latest-rv/);
  assert.deepEqual(plain(JSON.parse(run.get('namespace-vars').value)), { REMOTE: 'latest' });
  assert.match(run.get('namespace-yaml-text').textContent, /resourceVersion: "?server-latest-rv"?/);
  assert.match(run.get('namespace-yaml-text').textContent, /REMOTE: latest/);
  assert.match(b2Text(run.get('namespace-state')), /草稿完整保留/);
  run.get('namespace-vars-add').onclick();
  const editing = b2Find(run.get('namespace-effective-vars'), n => n && n.dataset && n.dataset.editing === 'true')[0];
  assert.ok(editing, '表格新增行进入编辑态');
  b2Find(editing, n => n && n.dataset && n.dataset.field === 'name')[0].value = 'TABLE_AFTER_409';
  b2Find(editing, n => n && n.dataset && n.dataset.field === 'value')[0].value = 'ok';
  b2Find(editing, n => n && n.dataset && n.dataset.act === 'vars-apply')[0].onclick();
  await run.get('namespace-vars-save').onclick();
  await run.settle();
  await run.settle();
  const puts = run.calls.filter(c => c.opts?.method === 'PUT');
  assert.equal(puts.length, 2, '409 一次 + 表格保存一次');
  assert.match(JSON.parse(puts.at(-1).opts.body).yaml, /resourceVersion:\s*"?server-latest-rv"?/, '表格保存使用最新 RV');
  assert.equal(run.Mock.state.nsVars.default.TABLE_AFTER_409, 'ok');
  assert.equal(run.Mock.state.nsVars.default.REMOTE, 'latest');
});

test("R1 namespace table save: PUT 在途时输入的新 YAML 草稿不被回填覆盖", async () => {
  const run = await b2Page('namespace', '?name=default');
  const original = run.sandbox.fetch;
  const held = [];
  run.sandbox.fetch = async (url, opts = {}) => {
    const response = await original(url, opts);
    if (String(url) === '/v1/namespaces/default/yaml' && opts.method === 'PUT') {
      return new Promise(resolve => held.push({ response, resolve }));
    }
    return response;
  };
  const editor = run.get('namespace-yaml-editor');
  run.get('namespace-vars-add').onclick();
  const editing = b2Find(run.get('namespace-effective-vars'), n => n && n.dataset && n.dataset.editing === 'true')[0];
  assert.ok(editing, '表格新增行进入编辑态');
  b2Find(editing, n => n && n.dataset && n.dataset.field === 'name')[0].value = 'TABLE_INFLIGHT';
  b2Find(editing, n => n && n.dataset && n.dataset.field === 'value')[0].value = 'table-inflight';
  b2Find(editing, n => n && n.dataset && n.dataset.act === 'vars-apply')[0].onclick();
  const saving = run.get('namespace-vars-save').onclick();
  await run.settle();
  assert.equal(held.length, 1, '表格 PUT 已在途');
  const draft = editor.value + '\n# concurrent-yaml-draft\n';
  editor.value = draft;
  await editor.fire('input');
  held[0].resolve(held[0].response);
  await saving;
  await run.settle();
  assert.equal(editor.value, draft, '表格响应不得覆盖在途期间输入的新草稿');
  assert.match(run.get('namespace-yaml-text').textContent, /TABLE_INFLIGHT: table-inflight/);
  assert.equal(unloadWarns(run), true, '新草稿相对服务端新文档仍是脏的');
  assert.equal(run.calls.filter(c => c.opts?.method === 'PUT').length, 1, '只有表格那一次 PUT');
});

test("R1 namespace YAML refresh: GET /yaml 在途时用户输入保留草稿并更新当前文档", async () => {
  const run = await b2Page('namespace', '?name=default');
  const original = run.sandbox.fetch;
  const held = [];
  run.sandbox.fetch = async (url, opts = {}) => {
    const response = await original(url, opts);
    if (String(url) === '/v1/namespaces/default/yaml' && !opts.method) {
      return new Promise(resolve => held.push({ response, resolve }));
    }
    return response;
  };
  const row = run.Mock.state.namespaces.find(n => n.name === 'default');
  row.rv = 'fresh-rv';
  run.Mock.state.nsVars.default = { FRESH: 'server' };
  const editor = run.get('namespace-yaml-editor');
  const draft = editor.value + '\n# keep-this-draft\n';
  const refreshing = run.get('namespace-reload').onclick();
  await run.settle();
  assert.equal(held.length, 1, 'GET /yaml 在途');
  editor.value = draft;
  await editor.fire('input');
  held[0].resolve(held[0].response);
  await refreshing;
  await run.settle();
  assert.equal(editor.value, draft, 'GET /yaml 返回不得覆盖在途期间的用户草稿');
  assert.match(run.get('namespace-yaml-text').textContent, /resourceVersion: "?fresh-rv"?/);
  assert.match(run.get('namespace-yaml-text').textContent, /FRESH: server/);
  assert.equal(unloadWarns(run), true, '服务端新文档成为基准后旧草稿仍是脏的');
});

test("R1 namespace YAML reload/refresh: 校验失败后的字段错误在重载成功后清除", async () => {
  const run = await b2Page('namespace', '?name=default');
  const originalFetch = run.sandbox.fetch;
  run.sandbox.fetch = async (url, opts = {}) => String(url) === '/v1/namespaces/default/yaml' && opts.method === 'PUT'
    ? jsonResponse({ kind: 'Status', reason: 'value_invalid', details: { causes: [{ field: 'spec.vars', message: 'must be a map' }] } }, 400)
    : originalFetch(url, opts);
  const editor = run.get('namespace-yaml-editor');
  const badDoc = editor.value.replace(/spec:\n[\s\S]*$/, 'spec:\n  vars: []\n');
  editor.value = badDoc;
  await editor.fire('input');
  await run.get('namespace-save').onclick();
  await run.settle();
  assert.equal(b2Find(run.get('namespace-yaml-errors'), n => n && n.tagName === 'LI').length, 1, '校验失败列出字段错误');
  await run.get('namespace-reload').onclick();
  await run.settle();
  await run.settle();
  assert.equal(run.get('namespace-yaml-errors').hidden, true, '重载成功后清除旧字段错误');
  assert.equal(b2Find(run.get('namespace-yaml-errors'), n => n && n.tagName === 'LI').length, 0);
  editor.value = badDoc;
  await editor.fire('input');
  await run.get('namespace-save').onclick();
  await run.settle();
  assert.equal(b2Find(run.get('namespace-yaml-errors'), n => n && n.tagName === 'LI').length, 1, '再次失败重新列出错误');
  await run.get('ns-refresh').onclick();
  await run.settle();
  await run.settle();
  assert.equal(run.get('namespace-yaml-errors').hidden, true, '页头刷新成功后也清除旧字段错误');
  assert.equal(b2Find(run.get('namespace-yaml-errors'), n => n && n.tagName === 'LI').length, 0);
});

test("R1 namespace locale: 四语言 YAML 编辑标题与保存生效时机文案齐全", () => {
  for (const lang of LANGS) {
    const entries = parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'), lang).entries;
    for (const key of ['namespace.v4.yaml_title', 'namespace.v4.vars_raw_title', 'namespace.v4.saved', 'namespace.v4.vars_saved']) {
      const value = entries.get(key)?.value;
      assert.ok(typeof value === 'string' && value.trim().length > 0, `${lang} 缺 ${key}`);
    }
    const readOnly = /read-only|只读|読み取り専用|solo lectura/i;
    assert.doesNotMatch(entries.get('namespace.v4.yaml_title').value, readOnly, `${lang} YAML 标题不得再标只读`);
    assert.match(entries.get('namespace.v4.vars_raw_title').value, readOnly, `${lang} 原始 JSON 标明只读`);
    assert.match(entries.get('namespace.v4.saved').value, /new|新|nuev/i, `${lang} 保存反馈说明新任务`);
    assert.match(entries.get('namespace.v4.vars_saved').value, /new|新|nuev/i, `${lang} 表格保存反馈说明新任务`);
  }
});

test("R1 sources template copy: copyText(button, () => expr) 写进剪贴板的是表达式本身，不是 null", async () => {
  /* 编辑器抽成外部 source-editor.js（b2Page 只跑内联脚本）：这里钉共用的 A.copyText 契约。 */
  const { A, sandbox } = loadMock();
  const clips = [];
  sandbox.navigator.clipboard.writeText = async text => { clips.push(text); };
  const btn = fakeNode('button');
  btn.textContent = '$(payload.repo)';
  let calls = 0;
  A.copyText(btn, () => { calls++; return '$(payload.repo)'; });
  await new Promise(setImmediate);
  assert.equal(calls, 1, 'getText 回调必须被调用一次');
  assert.deepEqual(clips, ['$(payload.repo)'], '剪贴板收到的是表达式本身');
  assert.notEqual(btn.textContent, '$(payload.repo)', '按钮显示复制成功（文案随 i18n，只钉「换掉了」）');
  assert.equal(typeof A.copyText(fakeNode('button'), () => undefined), 'undefined');
  await new Promise(setImmediate);
  assert.equal(clips.at(-1), undefined, '回调返回 undefined 也照实写入，不静默改成字符串 null');
});

test("#584 copyText(button, '文本') 只认文本本身，不再把文本当 CSS 选择器", async () => {
  const { A, sandbox } = loadMock();
  const clips = [];
  sandbox.navigator.clipboard.writeText = async text => { clips.push(text); };
  A.copyText(fakeNode('button'), 'pi install npm:pi-anotify');
  await new Promise(setImmediate);
  assert.deepEqual(clips, ['pi install npm:pi-anotify'], '字符串参数就是剪贴板内容（#584 之前走 querySelector 抛 SyntaxError，一个字节都没写）');
});

test("#611 copyText 剪贴板不可用：报失败文案并选中文本，不抛未捕获错误", async () => {
  const { A, sandbox } = loadMock();
  sandbox.navigator.clipboard = undefined;
  let picked = null;
  let added = 0;
  sandbox.document.createRange = () => ({ selectNodeContents: node => { picked = node; } });
  sandbox.getSelection = () => ({
    removeAllRanges() {},
    addRange() { added += 1; },
  });
  const btn = fakeNode('button');
  btn.textContent = '复制';
  A.copyText(btn, 'reg token');
  await new Promise(setImmediate);
  assert.equal(btn.textContent, '复制失败，请手动选择复制');
  assert.equal(added, 1, '失败时要把文本选中（Ctrl+C 能救回来）');
  assert.equal(picked && picked.textContent, 'reg token');
});

test("R1 A1 artifacts: valid logical path + malformed hash stays display-only (no link, no artifact request)", async () => {
  const bad = ['A'.repeat(64), 'a'.repeat(63), 'a'.repeat(65), 'a'.repeat(62) + '/x', 'g'.repeat(64), '../../etc/passwd'];
  for (const hash of bad) {
    const run = await b2Page('task', '?namespace=default&id=tsk_mock_2', ({ Mock }) => {
      Mock.state.tasks.find(t => t.name === 'tsk_mock_2').result.artifacts = [{ path: 'reports/ok.txt', sha256: hash }];
    });
    assert.equal(b2Find(run.get('task-result'), n => n.tagName === 'A').length, 0, 'malformed hash must not produce a link: ' + hash);
    assert.match(b2Text(run.get('task-result')), /task\.v4\.artifact_invalid/);
    assert.equal(run.calls.some(c => c.url.includes('/artifacts/')), false, 'malformed hash must not issue a request: ' + hash);
    assert.equal(run.fetches.some(c => c.url.includes('/artifacts/')), false, 'direct fetch must also reject malformed hash: ' + hash);
  }
  const ok = await b2Page('task', '?namespace=default&id=tsk_mock_2', ({ Mock }) => {
    Mock.state.tasks.find(t => t.name === 'tsk_mock_2').result.artifacts = [{ path: 'reports/ok.txt', sha256: 'b'.repeat(64) }];
  });
  const link = b2Find(ok.get('task-result'), n => n.tagName === 'A')[0];
  assert.ok(link, 'a valid logical path + lowercase 64-hex hash still yields a link');
  assert.equal(link.getAttribute('href'), '/v1/namespaces/default/tasks/tsk_mock_2/artifacts/' + 'b'.repeat(64));
});

test("R1 A2 capability versions: selected version issues its own includeBody request and renders that exact script", async () => {
  // 详情是独立页（capability.html?namespace=&name=）：版本历史就在这个页面上，
  // 不再有「先展开列表行」这一步。
  const run = await b2Page('capability', '?namespace=default&name=analyze-pr', ({ Mock }) => {
    const cap = Mock.state.capabilities.find(c => c.ns === 'default' && c.name === 'analyze-pr' && c.version === 2);
    const historical = plain(cap.spec);
    historical.run.files['main.sh'] = '#!/bin/sh\necho r1-selected-v2-sentinel\n';
    cap.versions.unshift({ version: 2, spec: historical, digest: cap.digest, at: cap.versionAt });
    cap.version = 3;
    cap.spec.run.files['main.sh'] = '#!/bin/sh\necho r1-current-v3-only\n';
  });
  const root = () => run.get('cap-body');
  await b2Find(root(), n => n.getAttribute && n.getAttribute('data-act') === 'versions')[0].fire('click'); await run.settle();
  const v2 = b2Find(root(), n => String(n.className).includes('cap-ver-row') && String(b2Text(n)).trim().startsWith('v2'))[0];
  assert.ok(v2, 'historical version v2 row must be rendered');
  await b2Find(v2, n => n.tagName === 'BUTTON')[0].fire('click'); await run.settle();
  const requested = run.calls.filter(c => c.url.includes('/versions/')).at(-1);
  assert.equal(requested.url, '/v1/namespaces/default/capabilities/analyze-pr/versions/2?includeBody=true');
  const body = b2Find(root(), n => String(n.className).split(' ').includes('cap-ver-body'))[0];
  assert.ok(body, 'selected historical body has its own container');
  const script = b2Find(body, n => String(n.className).split(' ').includes('cap-script-pre'))[0];
  assert.equal(b2Text(script).trim(), '#!/bin/sh\necho r1-selected-v2-sentinel', 'isolated historical script equals the full requested body');
  const shown = b2Text(body);
  assert.equal(shown.includes('r1-current-v3-only'), false);
  assert.equal(shown.includes('echo v1'), false, 'v1 body must not be displayed for a v2 request');
  assert.equal(shown.includes('caps.versions.body_empty'), false, 'no empty-body placeholder');
});

// 回归：读面按契约剥掉 spec.run.files（真后端 capabilitySpecView），详情页必须
// **自己**懒加载 `?includeBody=true`，否则真实权威下「这个能力没有脚本文件」永远在骗人。
test('R1 A2b capability detail: run.files 按 name@version 懒加载（只取一次）；原始 YAML 默认收起、展开才取', async () => {
  // 正文/原始 YAML 这些「详情区块」现在住在独立页（capability.html）上：直接打开
  // 详情深链，而不是先展开列表行（那个交互已不存在）。
  const run = await b2Page('capability', '?namespace=default&name=analyze-pr');
  const root = () => run.get('cap-body');
  const bodyRequests = () => run.calls.filter(c => /\/capabilities\/analyze-pr\?includeBody=true$/.test(c.url));

  assert.equal(bodyRequests().length, 1, '详情载入时必须自己取一次正文（读面默认剥掉 run.files）');
  const script = b2Find(root(), n => String(n.className).split(' ').includes('cap-script-pre'))[0];
  assert.ok(script, '正文区块必须渲染出 cap-script-pre');
  assert.ok(b2Text(script).includes('ANOTIFY_PARAM_REPO'), '渲染的必须是 includeBody 回来的脚本正文');
  assert.equal(b2Text(root()).includes('这个能力没有脚本文件'), false, '不能停在「没有脚本文件」空态');
  assert.equal(b2Text(root()).includes('脚本正文加载中'), false, '加载完不该还停在加载中文案');

  /* 只取一次（按 name@version 记忆）：页面上其它交互（这里的版本历史开关、
     下面的原始 YAML 展开）不得把正文重新请求一遍。列表页的内联展开/收起已随
     改造退役，所以这条从「开合一次」改成「页面自己的其它交互不重取」。 */
  await b2Find(root(), n => n.getAttribute && n.getAttribute('data-act') === 'versions')[0].fire('click'); await run.settle();
  assert.equal(bodyRequests().length, 1, '同一 name@version 只取一次正文');

  // 原始 YAML：默认收起、收起时不请求；展开才取，内容含 apiVersion 与 run.files
  const raw = b2Find(root(), n => n.tagName === 'DETAILS' && String(n.className || '').includes('cap-raw'))[0];
  assert.ok(raw, '详情必须有「原始 YAML」折叠块（details.cap-raw）');
  assert.notEqual(raw.open, true, '默认收起');
  assert.equal(run.calls.some(c => /\/capabilities\/analyze-pr\/yaml$/.test(c.url)), false, '收起时不得请求 /yaml');
  raw.open = true; await raw.fire('toggle'); await run.settle(); await run.settle();
  assert.ok(run.calls.some(c => /\/capabilities\/analyze-pr\/yaml$/.test(c.url)), '展开才请求 /yaml');
  assert.equal(bodyRequests().length, 1, '展开原始 YAML 不得把正文重取一遍');
  const yamlText = b2Text(raw);
  assert.match(yamlText, /apiVersion: anotify\/v1/, 'YAML 块必须展示 apiVersion');
  assert.match(yamlText, /files:/, 'YAML 块必须含 run.files');
  assert.match(yamlText, /main\.sh: \|/, 'run.files 的脚本正文必须真的在块里');
  const copy = b2Find(raw, n => n.tagName === 'BUTTON' && String(n.className || '').includes('copy-btn'))[0];
  assert.ok(copy, 'YAML 块必须有复制按钮（.copy-btn）');
});

/* observed 的**数据态**只有 mock 权威能稳定造全：真实权威的 e2e 里 fixer 有真任务（taskId +
 * 24h 计数），但 emits/pruned 需要一条真实的 grant→emit→剪枝链（要在线节点 + 部署 digest），
 * 52s 的用例窗口不适合现造。mock 的 observed 与真后端同一份形状、同一套 ok 判定
 * （web/mock.js·capabilityStatus 镜像 store.observedEmitOK），所以四种说法都在这里钉死：
 *   ① 有最近任务 → taskId + 近 24h 计数（且标明是 24h 窗口，不把窗口数字当全部历史）；
 *   ② emits 每条 → to + fields + ok 标记；✗ 必须由回执（剪枝）算出来，不是写死 true；
 *   ③ pruned 每条 → to/reason/detail，detail 走 span[data-raw-content]（服务端原文豁免）；
 *   ④ 到服务端上限 50 → 显示 caps.observed.truncated（列表被截断 ≠ 只有这些）；
 *   ⑤ 服务端 {} → 空态文案，且不渲染 0 计数（不把「没数据」编成事实）。 */
test('R1 A2d capability detail observed: taskId/24h 计数/emits(ok)/pruned/50 条上限/{} 空态', async () => {
  const flat = (node) => b2Text(node).replace(/\s+/g, '');
  const observedSection = (run) =>
    b2Find(run.get('cap-body'), (n) => n.getAttribute && n.getAttribute('data-sec') === 'observed')[0];
  const emitRows = (sec) => b2Find(sec, (n) => String(n.className || '').split(' ').includes('cap-line'));

  // ① + ②：fixer 的最近任务 tsk_mock_1 本来有两条 emit（都建出了任务 ⇒ ✓）；再塞一条
  // 带剪枝回执的 emit（taskId=null + pruned）—— 它必须显示 ✗，而不是被画成成功。
  const okRun = await b2Page('capability', '?namespace=default&name=fixer', ({ Mock }) => {
    Mock.state.emissions.push({
      ns: 'default', task: 'tsk_mock_1', eventId: 'evt_pruned_emit', to: 'run-tests', version: 3,
      taskId: null, pruned: { reason: 'param_missing', detail: '需要 suite' }, fields: ['suite'], at: new Date().toISOString(),
    });
  });
  const okSec = observedSection(okRun);
  assert.ok(okSec, 'observed 区块必须渲染（`[data-sec="observed"]`）');
  const okText = flat(okSec);
  assert.match(okText, /最近任务：tsk_mock_1/, '有最近任务时必须给出 taskId');
  assert.match(okText, /任务总数：1/, '必须显示读模型的 24h 任务总数');
  assert.match(okText, /失败：0/, '必须显示读模型的失败数（0 也要显示，不是省略）');
  assert.match(okText, /计数是近24小时的窗口/, '计数必须标明是近 24h 窗口（否则 24h 数字被当成全部历史）');
  assert.match(okText, /analyze-pr/, 'emit 必须列出下游名');
  assert.match(okText, /字段：repo/, 'emit 必须列出这次带的字段（caps.observed.fields 模板）');
  assert.match(okText, /字段：scope/);
  const prunedEmitRow = emitRows(okSec).find((n) => b2Text(n).includes('run-tests'));
  assert.ok(prunedEmitRow, '被剪枝的那条 emit 仍然是事实，必须列出来');
  assert.ok(b2Text(prunedEmitRow).includes('✗'), '剪枝回执（没建出任务）必须标 ✗：' + b2Text(prunedEmitRow));
  assert.equal(b2Text(prunedEmitRow).includes('✓'), false, '同一条 emit 不能既是 ✓ 又是 ✗');
  assert.equal(
    emitRows(okSec).filter((n) => b2Text(n).includes('✓')).length,
    2,
    '真的建出任务的两条 emit 必须是 ✓（不靠写死 ok:true，而是回执里点名了 taskId）',
  );
  // mock 的 read model 本身也必须是同一套判定（页面渲染错了会被这里先拦住）
  const okApi = await okRun.req('/v1/namespaces/default/capabilities/fixer');
  const okOb = okApi.body.status.observed;
  assert.equal(okOb.taskId, 'tsk_mock_1');
  assert.deepEqual(plain(okOb.tasks), { total: 1, failed: 0 });
  assert.equal(okOb.emits.find((e) => e.to === 'run-tests').ok, false, '剪枝回执 ⇒ ok=false');
  assert.ok(okOb.emits.filter((e) => e.to !== 'run-tests').every((e) => e.ok === true));

  // ③ pruned 明细：to/reason/detail 都要有，detail 是服务端原文（含中文）→ span[data-raw-content]
  const prodRun = await b2Page('capability', '?namespace=prod&name=prod-deploy');
  const prodSec = observedSection(prodRun);
  const prodText = flat(prodSec);
  assert.match(prodText, /param_missing/, 'pruned 必须显示 reason 码');
  assert.equal(prodText.includes('这次运行没有剪枝'), false, 'pruned 非空时不得还显示“没有剪枝”空态句');
  const rawLeaves = b2Find(prodSec, (n) => n.getAttribute && n.getAttribute('data-raw-content') === '');
  assert.ok(
    rawLeaves.some((n) => b2Text(n).includes('需要 tag')),
    'pruned.detail 是服务端原文（可能含中文）：必须落在 span[data-raw-content]，否则 en/es 页面会被判成未翻译文案',
  );

  // ④ 上限 50：服务端各截断到 50，页面到上限必须说“还有更多没显示”
  const cappedRun = await b2Page('capability', '?namespace=default&name=fixer', ({ Mock }) => {
    Mock.state.emissions = Mock.state.emissions.filter((e) => e.task !== 'tsk_mock_1');
    for (let i = 0; i < 50; i += 1) {
      Mock.state.emissions.push({
        ns: 'default', task: 'tsk_mock_1', eventId: 'evt_many_' + i, to: 'down-' + i, version: 1,
        taskId: 'tsk_down_' + i, pruned: null, fields: ['f' + i], at: new Date().toISOString(),
      });
    }
  });
  const cappedSec = observedSection(cappedRun);
  assert.equal(emitRows(cappedSec).length, 50, '服务端上限内的 50 条都要列出来');
  assert.match(
    flat(cappedSec),
    /只显示最近50条，更早的没有列出/,
    '到服务端 50 条上限必须给出截断提示（新增词条 caps.observed.truncated）',
  );

  const emptyRun = await b2Page('capability', '?namespace=default&name=sketch');
  const emptySec = observedSection(emptyRun);
  const emptyText = flat(emptySec);
  assert.match(emptyText, /这个能力还没有运行记录/, '服务端 {} 时必须给空态文案');
  assert.equal(emptyText.includes('任务总数'), false, '{} 时不得渲染 0 计数（那是把“没数据”编成事实）');
  assert.equal(emptyText.includes('最近任务'), false, '{} 时不得渲染最近任务行');
  const emptyApi = await emptyRun.req('/v1/namespaces/default/capabilities/sketch');
  assert.deepEqual(
    plain(emptyApi.body.status.observed),
    {},
    'mock 与真后端同形：没有最近任务就是 {}（不是 {tasks:{total:0}}，也不是 null）',
  );
});

test('#1294 capability detail: 在线节点更新汇总、逐节点状态与按 nodes 的更新落后节点动作', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const run = await b2Page('capability', '?namespace=default&name=analyze-pr', ({ sandbox }) => {
    sandbox.AnotifyI18n = zh();
  });
  const nodesSec = () => b2Find(run.get('cap-body'), (n) => n.getAttribute && n.getAttribute('data-sec') === 'nodes')[0];
  const summary = () => b2Find(nodesSec(), (n) => n.getAttribute && n.getAttribute('data-rollout') === 'summary')[0];
  assert.ok(nodesSec(), '节点区块必须渲染');
  assert.ok(summary(), '节点区块必须给出在线节点更新汇总');
  assert.match(b2Text(summary()), /1\/3 台在线节点已部署当前版本 v2/, '按在线候选节点计算已部署当前版本的数量');
  assert.match(b2Text(summary()), /2 台未部署当前版本/, '未部署与运行较早版本的在线节点都算未部署当前版本');
  const nodesText = b2Text(nodesSec());
  for (const name of ['anode-1', 'anode-2', 'anode-laptop']) {
    assert.ok(nodesText.includes(name), '逐节点状态必须列出在线节点 ' + name);
  }
  assert.ok(nodesText.includes('当前版本未部署'), '从未部署的在线候选节点显示当前版本未部署');
  assert.ok(nodesText.includes('运行较早版本'), '运行较早版本的节点显示运行较早版本');
  const banner = run.get('cap-deploy-banner');
  assert.equal(banner.classList.contains('hidden'), false, '有落后节点时顶部横幅必须可见');
  assert.match(b2Text(run.get('cap-deploy-banner-title')), /1\/3 台在线节点已部署当前版本 v2/);
  const btn = b2Find(run.get('cap-deploy-banner-actions'), (n) => n && n.dataset && n.dataset.act === 'update-stale')[0];
  assert.ok(btn, '横幅必须提供更新落后节点动作');
  assert.equal(b2Text(btn).trim(), '部署新版本到落后节点');
  await btn.fire('click');
  await run.settle();
  const deployCall = run.calls.filter((c) => c.opts && c.opts.method === 'POST' && /\/capabilities\/analyze-pr\/deploy$/.test(c.url)).at(-1);
  assert.ok(deployCall, '点击更新落后节点必须 POST /deploy');
  assert.deepEqual(JSON.parse(deployCall.opts.body), { version: 2, nodes: ['anode-2', 'anode-laptop'] }, '只更新未更新/落后的在线节点');
  assert.match(b2Text(summary()), /3\/3 台在线节点已部署当前版本 v2/, '部署成功后汇总刷新为全部在线节点已部署当前版本');
  assert.equal(b2Find(summary(), (n) => n && n.dataset && n.dataset.act === 'update-stale').length, 0, '全部更新后不再显示落后动作');
  assert.equal(banner.classList.contains('hidden'), true, '全部更新后顶部横幅隐藏');
});

test('#1294 capability detail: Deployed 为真仍显示 N/M 在线节点与落后节点更新动作（聚合口径一致）', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const run = await b2Page('capability', '?namespace=default&name=fixer', ({ sandbox }) => {
    sandbox.AnotifyI18n = zh();
    const raw = sandbox.fetch;
    sandbox.fetch = async (p, init) => {
      const res = await raw(p, init);
      if (String(p) === '/v1/namespaces/default/capabilities/fixer' && (!init || !init.method || init.method === 'GET')) {
        const body = await res.json();
        const dep = body.status.conditions.find((c) => c && c.type === 'Deployed');
        if (dep) {
          dep.status = 'True';
          dep.reason = 'Valid';
          dep.message = '';
        }
        body.status.ready = true;
        return jsonResponse(body, res.status);
      }
      return res;
    };
  });
  const banner = run.get('cap-deploy-banner');
  assert.equal(banner.classList.contains('hidden'), false, 'Deployed 为真但仍有落后节点时横幅不能消失');
  const bannerText = b2Text(run.get('cap-deploy-banner-title')) + ' ' + b2Text(run.get('cap-deploy-banner-text'));
  assert.match(bannerText, /2\/3 台在线节点已部署当前版本 v1/);
  assert.match(bannerText, /1 台未部署当前版本/);
  const body = run.get('cap-body');
  assert.match(b2Text(body), /可以跑：2\/3 台在线节点已部署当前版本 v1，1 台未部署当前版本/, '就绪结论也说明并非全部在线节点已部署当前版本');
  const btn = b2Find(run.get('cap-deploy-banner-actions'), (n) => n && n.dataset && n.dataset.act === 'update-stale')[0];
  assert.ok(btn, 'Deployed 为真时仍必须能更新落后节点');
  await btn.fire('click');
  await run.settle();
  const deployCall = run.calls.filter((c) => c.opts && c.opts.method === 'POST' && /\/capabilities\/fixer\/deploy$/.test(c.url)).at(-1);
  assert.ok(deployCall, '更新落后节点必须 POST /deploy');
  assert.deepEqual(JSON.parse(deployCall.opts.body), { version: 1, nodes: ['anode-laptop'] }, '只把落后节点传给 deploy.nodes');
});

test('#1294 capability detail: 状态里缺失的在线候选节点补显为未部署并纳入更新目标', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const run = await b2Page('capability', '?namespace=default&name=analyze-pr', ({ sandbox }) => {
    sandbox.AnotifyI18n = zh();
    const raw = sandbox.fetch;
    sandbox.fetch = async (p, init) => {
      const res = await raw(p, init);
      if (String(p) === '/v1/namespaces/default/capabilities/analyze-pr' && (!init || !init.method || init.method === 'GET')) {
        const body = await res.json();
        body.status.nodes = body.status.nodes.filter((n) => n.name !== 'anode-2');
        const dep = body.status.conditions.find((c) => c && c.type === 'Deployed');
        if (dep) {
          dep.status = 'True';
          dep.reason = 'Valid';
          dep.message = '';
        }
        return jsonResponse(body, res.status);
      }
      return res;
    };
  });
  const nodesSec = b2Find(run.get('cap-body'), (n) => n.getAttribute && n.getAttribute('data-sec') === 'nodes')[0];
  const summary = b2Find(nodesSec, (n) => n.getAttribute && n.getAttribute('data-rollout') === 'summary')[0];
  assert.match(b2Text(summary), /1\/3 台在线节点已部署当前版本 v2/);
  assert.match(b2Text(summary), /2 台未部署当前版本/);
  const missingRow = b2Find(nodesSec, (n) => String(n.className || '').split(/\s+/).includes('cap-line') && b2Text(n).includes('anode-2'))[0];
  assert.ok(missingRow, 'status.nodes 没列出的在线候选也必须逐节点显示');
  assert.match(b2Text(missingRow), /当前版本未部署/);
  const btn = b2Find(summary, (n) => n && n.dataset && n.dataset.act === 'update-stale')[0];
  assert.ok(btn, '节点区块汇总必须提供更新落后节点动作');
  await btn.fire('click');
  await run.settle();
  const deployCall = run.calls.filter((c) => c.opts && c.opts.method === 'POST' && /\/capabilities\/analyze-pr\/deploy$/.test(c.url)).at(-1);
  assert.ok(deployCall, '更新落后节点必须 POST /deploy');
  assert.deepEqual(JSON.parse(deployCall.opts.body), { version: 2, nodes: ['anode-2', 'anode-laptop'] });
});

test('#1294 capability detail: 更新落后节点失败后横幅可重试且不会卡在提交中', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  let failures = 1;
  const run = await b2Page('capability', '?namespace=default&name=fixer', ({ sandbox }) => {
    sandbox.AnotifyI18n = zh();
    const raw = sandbox.fetch;
    sandbox.fetch = async (p, init) => {
      if (String(p) === '/v1/namespaces/default/capabilities/fixer/deploy' && init && init.method === 'POST' && failures > 0) {
        failures -= 1;
        return jsonResponse({ reason: 'internal', message: 'boom' }, 500);
      }
      const res = await raw(p, init);
      if (String(p) === '/v1/namespaces/default/capabilities/fixer' && (!init || !init.method || init.method === 'GET')) {
        const body = await res.json();
        const dep = body.status.conditions.find((c) => c && c.type === 'Deployed');
        if (dep) {
          dep.status = 'True';
          dep.reason = 'Valid';
          dep.message = '';
        }
        return jsonResponse(body, res.status);
      }
      return res;
    };
  });
  const banner = run.get('cap-deploy-banner');
  const actions = run.get('cap-deploy-banner-actions');
  const first = b2Find(actions, (n) => n && n.dataset && n.dataset.act === 'update-stale')[0];
  assert.ok(first, '初始横幅必须有更新落后节点按钮');
  await first.fire('click');
  await run.settle();
  assert.match(b2Text(run.get('cap-deploy-banner-title')), /部署没有成功/);
  const retry = b2Find(actions, (n) => n && n.dataset && n.dataset.act === 'update-stale')[0];
  assert.ok(retry, '失败后横幅仍提供重试按钮');
  assert.notEqual(retry.disabled, true, '失败后按钮必须恢复可点');
  assert.equal(retry.getAttribute('aria-busy'), null, '失败后按钮不得残留 aria-busy');
  await retry.fire('click');
  await run.settle();
  const deployCalls = run.calls.filter((c) => c.opts && c.opts.method === 'POST' && /\/capabilities\/fixer\/deploy$/.test(c.url));
  assert.equal(deployCalls.length, 2, '失败后 BUSY 必须清零，重点可重试成功');
  assert.deepEqual(JSON.parse(deployCalls[1].opts.body), { version: 1, nodes: ['anode-laptop'] });
  const nodesSec = b2Find(run.get('cap-body'), (n) => n.getAttribute && n.getAttribute('data-sec') === 'nodes')[0];
  assert.match(b2Text(nodesSec), /3\/3 台在线节点已部署当前版本 v1/, '重试成功后汇总更新为全部在线节点已部署当前版本');
  assert.equal(banner.classList.contains('hidden'), true, '重试成功后横幅隐藏');
});

test("#1296 capability: 部署措辞统一为部署新版本且四语言一致", async () => {
  const read = (lang) => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales", lang + ".yaml"), "utf8"), lang).entries]
      .map(([k, v]) => [k, v.value]),
  );
  const zh = read("zh-CN");
  for (const key of ["caps.detail.deploy", "caps.deploy.submit", "caps.deploy.title", "caps.deploy.banner_deploy", "caps.save.and_deploy"]) {
    assert.match(zh[key], /部署新版本/, "zh " + key + " 统一说部署新版本");
  }
  assert.equal(zh["caps.detail.deploy"], "部署新版本");
  assert.equal(zh["caps.deploy.submit"], "部署新版本");
  assert.match(zh["caps.deploy.title"], /\{name\}/);
  assert.match(zh["caps.next.deploy"], /部署新版本/);
  assert.match(zh["caps.nodes.update_stale"], /部署新版本/);
  assert.match(zh["caps.nodes.rollout"], /\{v\}/);
  const expected = {
    en: { deploy: /deploy (the )?new version/i, rollback: /roll back|rollback/i },
    ja: { deploy: /新バージョン.*デプロイ/, rollback: /ロールバック/ },
    es: { deploy: /desplegar (la )?nueva versión/i, rollback: /revert|reversi/i },
  };
  for (const [lang, rule] of Object.entries(expected)) {
    const dict = read(lang);
    for (const key of ["caps.detail.deploy", "caps.deploy.submit", "caps.deploy.banner_deploy"]) {
      assert.match(dict[key], rule.deploy, lang + " " + key + " 说部署新版本");
    }
    assert.match(dict["caps.deploy.submit_rollback"], rule.rollback, lang + " 回滚动作");
    assert.match(dict["caps.deploy.rollback_option"], rule.rollback, lang + " 回滚选项");
    assert.equal(/manual deploy|人工部署|手動デプロイ|despliegue manual/i.test(dict["caps.deploy.title"]), false, lang + " 不再叫人工部署");
  }
  const run = await b2Page("capability", "?namespace=default&name=analyze-pr", ({ sandbox }) => {
    sandbox.AnotifyI18n = zh;
  });
  const btn = b2Find(run.get("cap-actions"), (n) => n.dataset && n.dataset.act === "deploy")[0];
  assert.ok(btn, "动作条有部署入口");
  assert.equal(b2Text(btn).trim(), "部署新版本");
  await btn.fire("click");
  await run.settle();
  await run.settle();
  assert.equal(b2Text(run.get("deploy-title")).trim(), "为 analyze-pr 部署新版本");
  assert.equal(b2Text(run.get("deploy-submit")).trim(), "部署新版本");
});

test("#1296 capability deploy modal: 旧版本标回滚、提交与提示随选择切换并按节点实际状态显示", async () => {
  const zh = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"), "zh-CN").entries]
      .map(([k, v]) => [k, v.value]),
  );
  const toasts = [];
  const run = await b2Page("capability", "?namespace=default&name=analyze-pr", ({ sandbox, A }) => {
    sandbox.AnotifyI18n = zh;
    A.toast = (text) => toasts.push(String(text));
  });
  const openDeploy = () => b2Find(run.get("cap-actions"), (n) => n.dataset && n.dataset.act === "deploy")[0];
  await openDeploy().fire("click");
  await run.settle();
  await run.settle();
  const sel = run.get("deploy-version");
  const opts = b2Find(sel, (n) => n.tagName === "OPTION");
  const byValue = Object.fromEntries(opts.map((o) => [o.getAttribute("value") || o.value, b2Text(o).trim()]));
  assert.ok(byValue["2"] && byValue["1"], "版本历史里的当前版和旧版都可选");
  assert.match(byValue["2"], /当前/, "当前版本有当前标记");
  assert.equal(byValue["1"], "v1 · 回滚", "旧版本选项精确文案为 v1 · 回滚");
  assert.equal(byValue["1"].includes("v1 · v1"), false, "旧版本选项不重复版本前缀");
  assert.equal(byValue["1"].includes("当前"), false, "旧版本不标当前");
  const submit = () => b2Text(run.get("deploy-submit")).trim();
  const hint = () => b2Text(run.get("deploy-version-hint")).trim();
  assert.equal(submit(), "部署新版本");
  assert.match(hint(), /部署新版本 v2/);
  assert.equal(hint().includes("回滚"), false);
  const nodeBox = run.get("deploy-nodes");
  const nodeText = b2Text(nodeBox);
  assert.match(nodeText, /anode-1 · 在线 · 已部署当前版本/);
  assert.match(nodeText, /anode-laptop · 在线 · 运行较早版本/);
  assert.match(nodeText, /anode-2 · 在线 · 当前版本未部署/);
  sel.value = "1";
  await sel.fire("change", { target: sel });
  assert.equal(submit(), "回滚到 v1");
  assert.match(hint(), /回滚到 v1/);
  assert.match(hint(), /最新版本 v2/);
  assert.match(hint(), /运行较早版本/);
  sel.value = "2";
  await sel.fire("change", { target: sel });
  assert.equal(submit(), "部署新版本");
  assert.match(hint(), /部署新版本 v2/);
  assert.equal(hint().includes("回滚"), false);
  sel.value = "1";
  await sel.fire("change", { target: sel });
  const cb = b2Find(nodeBox, (n) => n.tagName === "INPUT" && n.getAttribute("value") === "anode-2")[0];
  assert.ok(cb, "可勾选未部署节点");
  cb.checked = true;
  await cb.fire("change");
  await run.get("deploy-submit").fire("click");
  await run.settle();
  await run.settle();
  const deployCall = run.calls.filter((c) => c.opts && c.opts.method === "POST" && /\/capabilities\/analyze-pr\/deploy$/.test(c.url)).at(-1);
  assert.ok(deployCall, "回滚提交必须 POST /deploy");
  assert.deepEqual(JSON.parse(deployCall.opts.body), { version: 1, nodes: ["anode-2"] }, "回滚提交所选旧版本与节点");
  assert.match(toasts.at(-1), /已回滚到 v1（1 台）/, "回滚成功提示明确回滚版本");
  const deployModal = run.get("deploy-modal");
  assert.ok(deployModal.classList.contains("hidden") || deployModal.classList.contains("is-closing"), "成功后关闭弹层");
  const nodesSec = b2Find(run.get("cap-body"), (n) => n.getAttribute && n.getAttribute("data-sec") === "nodes")[0];
  const row = b2Find(nodesSec, (n) => String(n.className || "").split(/\s+/).includes("cap-line") && b2Text(n).includes("anode-2"))[0];
  assert.ok(row, "回滚后节点行仍在");
  assert.match(b2Text(row), /运行较早版本/, "回滚后按节点实际部署状态显示运行较早版本");
  await openDeploy().fire("click");
  await run.settle();
  await run.settle();
  assert.equal(run.get("deploy-version").value, "2", "重新打开默认回到当前版本");
  assert.equal(submit(), "部署新版本", "重新打开提交按钮回到部署新版本");
});

test("#1296 capability deploy modal: /versions 懒加载失败仍可部署当前版本并同步默认提示", async () => {
  const zh = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"), "zh-CN").entries]
      .map(([k, v]) => [k, v.value]),
  );
  const run = await b2Page("capability", "?namespace=default&name=analyze-pr", ({ sandbox }) => {
    sandbox.AnotifyI18n = zh;
    const raw = sandbox.fetch;
    sandbox.fetch = async (p, init) => {
      if (/\/capabilities\/analyze-pr\/versions$/.test(String(p))) {
        return jsonResponse({ reason: "internal", message: "boom" }, 500);
      }
      return raw(p, init);
    };
  });
  const openBtn = b2Find(run.get("cap-actions"), (n) => n.dataset && n.dataset.act === "deploy")[0];
  await openBtn.fire("click");
  await run.settle();
  await run.settle();
  const sel = run.get("deploy-version");
  const opts = b2Find(sel, (n) => n.tagName === "OPTION");
  assert.equal(opts.length, 1, "版本历史读不到时仍只有当前版本可选");
  assert.equal(opts[0].getAttribute("value") || opts[0].value, "2");
  assert.equal(b2Text(opts[0]).trim(), "v2");
  assert.equal(sel.value, "2");
  assert.equal(b2Text(run.get("deploy-version-hint")).trim(), "部署新版本 v2：所选节点之后的新任务会使用 v2；已有任务不受影响。");
  assert.equal(b2Text(run.get("deploy-submit")).trim(), "部署新版本");
  assert.equal(run.get("deploy-modal").classList.contains("hidden"), false, "版本列表失败不影响部署弹层打开");
});

test("#1296 capability deploy modal: 提交中禁用版本选择且保留部署中文案", async () => {
  const zh = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"), "zh-CN").entries]
      .map(([k, v]) => [k, v.value]),
  );
  const toasts = [];
  let release;
  const gate = new Promise((resolve) => { release = resolve; });
  const run = await b2Page("capability", "?namespace=default&name=analyze-pr", ({ sandbox, A }) => {
    sandbox.AnotifyI18n = zh;
    A.toast = (text) => toasts.push(String(text));
    const raw = sandbox.fetch;
    sandbox.fetch = async (p, init) => {
      if (String(p) === "/v1/namespaces/default/capabilities/analyze-pr/deploy" && init && init.method === "POST") await gate;
      return raw(p, init);
    };
  });
  const openBtn = b2Find(run.get("cap-actions"), (n) => n.dataset && n.dataset.act === "deploy")[0];
  await openBtn.fire("click");
  await run.settle();
  await run.settle();
  const sel = run.get("deploy-version");
  const btn = run.get("deploy-submit");
  sel.value = "1";
  await sel.fire("change", { target: sel });
  const cb = b2Find(run.get("deploy-nodes"), (n) => n.tagName === "INPUT" && n.getAttribute("value") === "anode-2")[0];
  cb.checked = true;
  await cb.fire("change");
  const pending = btn.fire("click");
  await run.settle();
  assert.equal(sel.disabled, true, "提交中禁用版本选择");
  assert.equal(btn.disabled, true, "提交中禁用提交按钮");
  assert.equal(b2Text(btn).trim(), "部署中…");
  sel.value = "2";
  await sel.fire("change", { target: sel });
  assert.equal(b2Text(btn).trim(), "部署中…", "提交中改选不能把按钮覆盖回提交标签");
  release();
  await pending;
  await run.settle();
  await run.settle();
  const deployCalls = run.calls.filter((c) => c.opts && c.opts.method === "POST" && /\/capabilities\/analyze-pr\/deploy$/.test(c.url));
  assert.equal(deployCalls.length, 1);
  assert.deepEqual(JSON.parse(deployCalls[0].opts.body), { version: 1, nodes: ["anode-2"] }, "提交版本与提交时选择一致");
  assert.match(toasts.at(-1), /已回滚到 v1（1 台）/);
  assert.equal(sel.disabled, false, "提交结束后恢复版本选择可用");
});

test("#1296 capability deploy modal: 回滚失败保留选择并恢复可重试，成功后关闭并清理 busy", async () => {
  const zh = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"), "zh-CN").entries]
      .map(([k, v]) => [k, v.value]),
  );
  let failures = 1;
  const run = await b2Page("capability", "?namespace=default&name=analyze-pr", ({ sandbox }) => {
    sandbox.AnotifyI18n = zh;
    const raw = sandbox.fetch;
    sandbox.fetch = async (p, init) => {
      if (String(p) === "/v1/namespaces/default/capabilities/analyze-pr/deploy" && init && init.method === "POST" && failures > 0) {
        failures -= 1;
        return jsonResponse({ reason: "internal", message: "boom" }, 500);
      }
      return raw(p, init);
    };
  });
  const openBtn = b2Find(run.get("cap-actions"), (n) => n.dataset && n.dataset.act === "deploy")[0];
  await openBtn.fire("click");
  await run.settle();
  await run.settle();
  const sel = run.get("deploy-version");
  sel.value = "1";
  await sel.fire("change", { target: sel });
  const cb = b2Find(run.get("deploy-nodes"), (n) => n.tagName === "INPUT" && n.getAttribute("value") === "anode-2")[0];
  cb.checked = true;
  await cb.fire("change");
  await run.get("deploy-submit").fire("click");
  await run.settle();
  assert.equal(run.get("deploy-modal").classList.contains("hidden"), false, "失败不关闭弹层");
  assert.equal(run.get("deploy-msg").classList.contains("hidden"), false, "失败信息留在弹层");
  assert.ok(b2Text(run.get("deploy-msg")).trim().length > 0, "失败信息非空");
  const btn = run.get("deploy-submit");
  assert.equal(btn.disabled, false, "失败后按钮可重试");
  assert.equal(b2Text(btn).trim(), "回滚到 v1", "失败后提交文案保持所选回滚版本");
  assert.equal(sel.value, "1", "失败后版本选择保留");
  await btn.fire("click");
  await run.settle();
  await run.settle();
  const deployCalls = run.calls.filter((c) => c.opts && c.opts.method === "POST" && /\/capabilities\/analyze-pr\/deploy$/.test(c.url));
  assert.equal(deployCalls.length, 2, "失败后 BUSY 清零，重试成功");
  assert.deepEqual(JSON.parse(deployCalls[1].opts.body), { version: 1, nodes: ["anode-2"] }, "重试仍提交原版本与节点");
  const retryModal = run.get("deploy-modal");
  assert.ok(retryModal.classList.contains("hidden") || retryModal.classList.contains("is-closing"), "重试成功后关闭弹层");
  assert.equal(btn.disabled, false, "成功后按钮不残留 disabled");
});

test('R1 A2c source detail: 原始 YAML 折叠块默认收起、展开才取，且不含 secret 明文', async () => {
  const run = await b2Page('source-detail', '?namespace=default&name=deploy-hook');
  const box = run.get('src-detail-yaml');
  assert.ok(box, '源详情必须有「原始 YAML」折叠块（#src-detail-yaml）');
  assert.notEqual(box.open, true, '默认收起');
  assert.equal(run.calls.some(c => /\/sources\/deploy-hook\/yaml$/.test(c.url)), false, '收起时不得请求 /yaml');
  box.open = true; await box.fire('toggle'); await run.settle(); await run.settle();
  assert.ok(run.calls.some(c => /\/sources\/deploy-hook\/yaml$/.test(c.url)), '展开才请求 /yaml');
  const text = b2Text(box);
  assert.match(text, /kind: Source/);
  assert.match(text, /hookUrl: /, '读投影只有 hookUrl');
  assert.equal(text.includes('hmac_mock_secret_deploy_hook'), false, 'YAML 里绝不能出现 secret 明文');
  // 既有区块不受影响：config 区块只说「HMAC 签名已设置（只写不读）」——
  // 审计收尾时删掉了「脱敏后的 config JSON」折叠块（它是原始 YAML 的严格子集），
  // 所以这里断言人话文案与「不含 secret 明文」，不再断言被删的 JSON 视图。
  const bodyText = b2Text(run.get('src-detail-body'));
  assert.ok(bodyText.includes('HMAC 签名已设置'), 'config 区块必须报告 HMAC 已设置（不读明文）');
  assert.equal(bodyText.includes('hmac_mock_secret_deploy_hook'), false);
});

test('R1 A2d source detail: 读路径 warnings 有则可见、无则零占位，且回显值仍是库里的原值', async () => {
  const warnsOf = node => b2Find(node, n => n.getAttribute && n.getAttribute('data-sec') === 'warnings');
  const clean = await b2Page('source-detail', '?namespace=default&name=deploy-hook');
  assert.equal(warnsOf(clean.get('src-detail-body')).length, 0, '没有 warnings 时整块不渲染（零占位）');
  assert.equal(b2Text(clean.get('src-detail-body')).includes('读路径告警'), false);
  assert.equal(b2Text(clean.get('src-detail-yaml')).includes('读路径告警'), false);

  const dirty = await b2Page('source-detail', '?namespace=default&name=deploy-hook', run => {
    run.Mock.state.sources.find(s => s.ns === 'default' && s.name === 'deploy-hook').config.maxBodyBytes = 8388608;
  });
  const secs = warnsOf(dirty.get('src-detail-body'));
  assert.equal(secs.length, 1, '有 warnings 时渲染一个「读路径告警」区块');
  const secText = b2Text(secs[0]);
  assert.match(secText, /读路径告警/);
  assert.match(secText, /config\.maxBodyBytes 必须在 1024\.\.4194304 之间/, '服务端的写侧理由原文要显示');
  assert.match(secText, /maxBodyBytes 生效 4194304/, '回落后实际生效的值要显示');
  const rawLeaves = b2Find(secs[0], n => n.getAttribute && n.getAttribute('data-raw-content') === '');
  assert.ok(
    rawLeaves.some(n => b2Text(n).includes('maxBodyBytes 生效 4194304')),
    '告警是服务端原文：必须落在 span[data-raw-content]，不得混作界面文案',
  );
  assert.match(b2Text(dirty.get('src-detail-body')), /8388608 B/, '回显值仍是库里的原值，不随回落后生效值改写');

  const box = dirty.get('src-detail-yaml');
  box.open = true; await box.fire('toggle'); await dirty.settle(); await dirty.settle();
  assert.match(b2Text(box), /maxBodyBytes 生效 4194304/, '原始 YAML 视图同样看得到告警');
});

test('#1277 source pages: kind-scoped config, localized health badges, version token label, no dead provenance row', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const en = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/en.yaml'), 'utf8'), 'en').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const secOf = (page, id, sec) => b2Find(page.get(id), n => n.getAttribute && n.getAttribute('data-sec') === sec)[0];
  const badgesOf = root => b2Find(root, n => /\bbadge\b/.test(String(n.className || ''))).map(n => b2Text(n).trim());

  const hookDetail = await b2Page('source-detail', '?namespace=default&name=deploy-hook', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const hookBasic = secOf(hookDetail, 'src-detail-body', 'basic');
  const hookBasicText = b2Text(hookBasic);
  assert.match(hookBasicText, /版本令牌/, '资源版本号以版本令牌出现');
  const rvPair = b2Find(hookBasic, n => /\bsd-pair\b/.test(String(n.className || '')) && b2Text(n).includes('版本令牌'))[0];
  assert.ok(rvPair, '版本令牌行必须存在');
  assert.match(b2Text(rvPair), /31/, '版本令牌值仍可见');
  assert.equal(hookBasicText.includes('更新时间'), false, '不得再把 resourceVersion 标成更新时间');
  assert.ok(badgesOf(hookBasic).includes('正常'), '详情健康徽章显示本地化正常');
  assert.equal(badgesOf(hookBasic).includes('ok'), false, '详情健康徽章不再漏出协议值');
  const hookConfigText = b2Text(secOf(hookDetail, 'src-detail-body', 'config'));
  assert.equal(hookConfigText.includes('Cron 表达式'), false, 'webhook 不显示 cron 行');
  assert.equal(hookConfigText.includes('IANA 时区'), false, 'webhook 不显示时区行');
  assert.equal(hookConfigText.includes('静态载荷'), false, 'webhook 不显示静态载荷行');
  assert.match(hookConfigText, /提示样例/);

  const hookPayloadDetail = await b2Page('source-detail', '?namespace=default&name=deploy-hook', ({ sandbox, Mock }) => {
    sandbox.AnotifyI18n = zh();
    Mock.state.sources.find(s => s.ns === 'default' && s.name === 'deploy-hook').config.payload = { repo: 'acme/api', release: 'r42' };
  });
  const hookPayloadConfigText = b2Text(secOf(hookPayloadDetail, 'src-detail-body', 'config'));
  assert.match(hookPayloadConfigText, /静态载荷/, '配置了 payload 的 webhook 必须显示静态载荷行');
  assert.match(hookPayloadConfigText, /r42/, 'webhook 已配置的 payload 值必须可见');

  const cronDetail = await b2Page('source-detail', '?namespace=default&name=nightly', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const cronConfigText = b2Text(secOf(cronDetail, 'src-detail-body', 'config'));
  assert.match(cronConfigText, /Cron 表达式/);
  assert.match(cronConfigText, /IANA 时区/);
  assert.match(cronConfigText, /静态载荷/);
  assert.match(cronConfigText, /0 3 \* \* \*/);
  assert.match(cronConfigText, /UTC/);
  assert.match(cronConfigText, /e2e/);

  const manualDetail = await b2Page('source-detail', '?namespace=default&name=manual-smoke', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const manualConfigText = b2Text(secOf(manualDetail, 'src-detail-body', 'config'));
  assert.equal(manualConfigText.includes('Cron 表达式'), false);
  assert.equal(manualConfigText.includes('IANA 时区'), false);
  assert.match(manualConfigText, /静态载荷/);

  const list = await b2Page('sources', '?namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const rowOf = (page, name) => b2Find(page.get('src-list'), n => n && n.dataset && n.dataset.name === name)[0];
  const hookRow = rowOf(list, 'deploy-hook');
  assert.ok(hookRow, 'deploy-hook 行存在');
  assert.ok(badgesOf(hookRow).includes('正常'), '列表健康徽章显示正常');
  assert.equal(badgesOf(hookRow).includes('ok'), false, '列表健康徽章不再漏出协议值');
  assert.equal(b2Text(hookRow).includes('安装来源'), false, '列表不再渲染永远为 — 的安装来源');
  assert.equal(b2Text(hookRow).includes('sources.v4.installed'), false, '安装来源词条已删除');
  const pausedRow = rowOf(list, 'paused-hook');
  assert.ok(pausedRow, 'paused-hook 行存在');
  assert.ok(badgesOf(pausedRow).includes('已停用'), 'disabled 健康值显示已停用');
  assert.equal(badgesOf(pausedRow).includes('disabled'), false, 'disabled 不以协议值显示');
  assert.equal(badgesOf(pausedRow).filter(b => b === '已停用').length, 1, 'disabled 源列表只显示一枚已停用徽章');

  const pausedDetail = await b2Page('source-detail', '?namespace=default&name=paused-hook', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const pausedDetailBadges = badgesOf(secOf(pausedDetail, 'src-detail-body', 'basic'));
  assert.equal(pausedDetailBadges.filter(b => b === '已停用').length, 1, 'disabled 源详情只显示一枚已停用徽章');
  assert.equal(pausedDetailBadges.includes('disabled'), false, '详情 disabled 不以协议值显示');

  const listEn = await b2Page('sources', '?namespace=default', ({ sandbox }) => { sandbox.AnotifyI18n = en(); });
  assert.equal(badgesOf(rowOf(listEn, 'paused-hook')).filter(b => b === 'Disabled').length, 1, 'en disabled 源只渲染一枚 Disabled 徽章');

  const prodList = await b2Page('sources', '?namespace=prod', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const blockedRow = rowOf(prodList, 'prod-noop');
  assert.ok(blockedRow, 'prod-noop 行存在');
  assert.ok(badgesOf(blockedRow).includes('受阻'), 'blocked 健康值显示受阻');
  assert.equal(badgesOf(blockedRow).includes('blocked'), false, 'blocked 不以协议值显示');

  const blockedDetail = await b2Page('source-detail', '?namespace=prod&name=prod-noop', ({ sandbox }) => { sandbox.AnotifyI18n = zh(); });
  const blockedDetailBadges = badgesOf(secOf(blockedDetail, 'src-detail-body', 'basic'));
  assert.ok(blockedDetailBadges.includes('受阻'), '详情 blocked 健康值显示受阻');
  assert.equal(blockedDetailBadges.includes('blocked'), false, '详情 blocked 不以协议值显示');
});


// R1b: deferred-write regressions（#436/#476：编辑器在 namespace.html，写入口 PUT …/yaml，「ABA」用 reload）。
const NS_PAGE = ['namespace', '?name=default'];
const nsReload = async run => { await run.get('namespace-reload').onclick(); await run.settle(); };

for (const [journey, outcome] of [['ABA', 'success'], ['ABA', '409'], ['ABA', 'error'], ['sameNS', 'success'], ['sameNS', '409']]) {
  test(`R1b namespace deferred actual PUT: ${journey} ${outcome} preserves newer draft/CAS/state/finally`, async () => {
    const run = await b2Page(...NS_PAGE, ({ sandbox, Mock }) => {
      const original = sandbox.fetch;
      const held = [];
      sandbox.fetch = async (url, opts = {}) => {
        if (String(url) === '/v1/namespaces/default/yaml' && opts.method === 'PUT') {
          if (outcome === '409') Mock.state.namespaces.find(n => n.name === 'default').rv = 'concurrent-rv';
          const response = await original(url, opts); // execute the real PUT before deferring its response
          return new Promise(resolve => held.push({ resolve, response }));
        }
        return original(url, opts);
      };
      sandbox.r1bHeld = held;
    });
    assert.equal(typeof run.get('namespace-save').onclick, 'function', 'namespace 页必须真的接上配置编辑器');
    const editor = run.get('namespace-yaml-editor');
    const YD = run.sandbox.AnotifyYamlDoc;
    const docWith = vars => {
      const res = YD.edit('Namespace', editor.value, { spec: { vars } });
      assert.equal(res.problems.length, 0);
      return res.text;
    };
    const edit = async text => { editor.value = text; await editor.fire('input'); };
    const loadedRV = /resourceVersion=([^ ]+)/.exec(run.get('namespace-revisions').textContent)[1];
    await edit(docWith({ OLD_SAVE: 'old-submission' }));
    const saving = run.get('namespace-save').onclick(); await run.settle();
    assert.equal(run.sandbox.r1bHeld.length, 1, 'actual PUT is now held');
    if (journey === 'ABA') await nsReload(run); // 新一代加载：旧提交不得触达新编辑器
    await edit(docWith({ NEW_DRAFT: 'must-survive-old-response' }));
    const before = { draft: editor.value, revisions: run.get('namespace-revisions').textContent,
      state: b2Text(run.get('namespace-state')), disabled: run.get('namespace-save').disabled, calls: run.calls.length };
    const held = run.sandbox.r1bHeld.shift();
    held.resolve(outcome === 'error' ? jsonResponse({ kind: 'Status', reason: 'DeferredFailure', message: 'old-response-error' }, 501) : held.response);
    await saving; await run.settle();
    assert.equal(editor.value, before.draft);
    assert.equal(run.get('namespace-revisions').textContent, before.revisions, 'new editor CAS must not be replaced');
    assert.equal(b2Text(run.get('namespace-state')), before.state, 'old completion must not claim the new draft saved/error');
    assert.equal(run.get('namespace-save').disabled, before.disabled, 'stale finally must not change the new editor button');
    assert.equal(run.calls.length, before.calls, 'stale completion cannot refresh or auto-save');
    const puts = run.calls.filter(c => c.opts?.method === 'PUT');
    assert.equal(puts.length, 1);
    assert.equal(puts[0].url, '/v1/namespaces/default/yaml');
    const yaml = JSON.parse(puts[0].opts.body).yaml;
    assert.match(yaml, new RegExp('resourceVersion:\\s*"?' + loadedRV + '"?'), 'save CASes the loaded namespace RV');
    assert.match(yaml, /OLD_SAVE: old-submission/);
    if (outcome !== '409') assert.deepEqual(plain(run.Mock.state.nsVars.default), { OLD_SAVE: 'old-submission' });
    assert.equal('NEW_DRAFT' in run.Mock.state.nsVars.default, false);
  });
}
for (const outcome of ['success', 'error']) {
  test(`R1b namespace duplicate sameNS GET reverse ${outcome} detects load generation`, async () => {
    const run = await b2Page(...NS_PAGE);
    const original = run.sandbox.fetch;
    const held = [];
    run.sandbox.fetch = (url, opts = {}) => String(url) === '/v1/namespaces/default/config' && !opts.method
      ? new Promise(resolve => held.push(resolve)) : original(url, opts);
    run.get('namespace-reload').onclick(); run.get('namespace-reload').onclick(); await run.settle();
    assert.equal(held.length, 2);
    held[1](jsonResponse({ metadata: { resourceVersion: 'new-rv' }, vars: { GENERATION: 'new' }, namespaceVarsRevision: 20 }));
    await run.settle();
    const before = [run.get('namespace-vars').value, run.get('namespace-revisions').textContent, b2Text(run.get('namespace-state'))];
    held[0](outcome === 'error' ? jsonResponse({ kind: 'Status', reason: 'OldFailure', message: 'old-get-error' }, 409)
      : jsonResponse({ metadata: { resourceVersion: 'old-rv' }, vars: { GENERATION: 'old' }, namespaceVarsRevision: 10 }));
    await run.settle();
    assert.deepEqual([run.get('namespace-vars').value, run.get('namespace-revisions').textContent, b2Text(run.get('namespace-state'))], before);
  });
}
function r1bSecretFiles() {
  return playbookFiles({ edit: d => {
    Object.assign(d['playbook.yaml'].spec.values.properties, {
      pin: { type: 'integer', writeOnly: true }, flag: { type: 'boolean', writeOnly: true },
      blob: { type: 'object', writeOnly: true }, list: { type: 'array', writeOnly: true },
      route: { type: 'string', writeOnly: true },
      nested: { type: 'object', properties: { visible: { type: 'integer' }, hidden: { type: 'integer', writeOnly: true } } },
    });
    const spec = d['sources/on-push.yaml'].spec;
    spec.targets[0].params = { pin: '{{values.pin}}', flag: '{{values.flag}}', blob: '{{values.blob}}', list: '{{values.list}}',
      mixed: 'pin={{values.pin}};flag={{values.flag}};blob={{values.blob}}', nested: '{{values.nested}}',
      descendant: '{{values.blob.inner}}', fixedNumber: 123456789, fixedBoolean: true, fixedText: 'same-scalar-facts' };
    d['capabilities/review.yaml'].spec.next = ['{{values.route}}'];
  } });
}
test('R1b writeOnly provenance: two installs mask declared/actual/mixed/notes/history/Status and keep unrelated scalar/render/digest/actions', async () => {
  const { req, Mock } = loadMock();
  const files = r1bSecretFiles(); await pbCreate(req, files);
  const old = { project: 'a', pin: 123456789, flag: true, blob: { inner: 'old-object-secret' }, list: ['old-array-secret'],
    route: 'old-secret-route', nested: { visible: 123456789, hidden: 135791357 } };
  const fresh = { ...old, pin: 987654321, flag: false, blob: { inner: 'new-object-secret' }, list: ['new-array-secret'],
    route: 'new-secret-route', nested: { visible: 123456789, hidden: 975319753 } };
  const renderOld = await pbAction(req, 'render', old);
  assert.equal(renderOld.status, 200, JSON.stringify(renderOld.body));
  const first = await pbAction(req, 'install', old); assert.equal(first.status, 200, JSON.stringify(first.body));
  const appBefore = JSON.stringify(Mock.state.sources.find(s => s.name === 'a-push'));
  const renderFresh = await pbAction(req, 'render', fresh);
  const second = await pbAction(req, 'install', fresh); assert.equal(second.status, 200, JSON.stringify(second.body));
  const u = second.body.unapplied.find(u => u.field === 'targets'); assert.ok(u, 'unapplied facts are retained');
  for (const branch of ['declared', 'actual']) {
    const p = u[branch][0].params;
    for (const key of ['pin', 'flag', 'blob', 'list', 'mixed', 'descendant']) assert.equal(p[key], '***', `${branch}.${key}`);
    assert.deepEqual(p.nested, { visible: 123456789, hidden: '***' });
    assert.equal(p.fixedNumber, 123456789, 'nonsecret equal numeric scalar stays intact');
    assert.equal(p.fixedBoolean, true, 'nonsecret equal boolean scalar stays intact');
    assert.equal(p.fixedText, 'same-scalar-facts');
    assert.equal(u[branch][0].capability, 'a-review', 'nonsecret navigation/action identity remains');
  }
  assert.equal(JSON.stringify(Mock.state.sources.find(s => s.name === 'a-push')), appBefore, 'unapplied did not overwrite actual resources');
  assert.equal(renderOld.body.sources[0].spec.targets[0].params.pin, old.pin);
  assert.equal(renderFresh.body.sources[0].spec.targets[0].params.pin, fresh.pin);
  assert.equal(first.body.valuesDigest, renderOld.body.valuesDigest);
  assert.equal(second.body.valuesDigest, renderFresh.body.valuesDigest);
  const base = '/v1/namespaces/default/playbooks/project-chain';
  const copies = [first.body, second.body, (await req(base + '/installs/' + second.body.install.id)).body,
    (await req(base + '/installs')).body, (await req(base)).body.status, ...Mock.state.playbookInstalls];
  for (const copy of copies) for (const secret of ['old-object-secret', 'new-object-secret', 'old-array-secret', 'new-array-secret', 'old-secret-route', 'new-secret-route', '987654321', '135791357', '975319753']) {
    assert.equal(JSON.stringify(copy).includes(secret), false, 'display/persisted copy leaks ' + secret);
  }
  assert.ok(second.body.notes.some(n => n.code === 'targets_unapplied'));
  const beforeConflict = allFacts(Mock);
  const conflictFiles = pbRawEdit(files, d => { d['sources/on-push.yaml'].spec.config.secret = '{{values.credential}}'; });
  const current = (await req(base)).body;
  assert.equal((await pbReplace(req, current, conflictFiles)).status, 200);
  const facts = allFacts(Mock);
  const conflict = await pbAction(req, 'install', { ...fresh, credential: 'conflict-string-secret' });
  assert.equal(conflict.status, 400); assert.equal(conflict.body.reason, 'playbook_conflict');
  assert.equal(allFacts(Mock), facts);
  assert.equal(JSON.stringify(conflict.body).includes('conflict-string-secret'), false);
  assert.ok(conflict.body.details.conflicts[0].fields.includes('config.secret'));
  assert.notEqual(facts, beforeConflict, 'only the explicit template edit changed state');
});
test('R1b graph capability-ID collision selects only the appropriate exact Task index', async () => {
  const run = loadMock({ graphs: true });
  const seed = (await run.req('/v1/namespaces/default/tasks/tsk_mock_2')).body;
  const task = (name, cap) => { const r = plain(seed); r.metadata.name = name; r.spec.capability.name = cap; return r; };
  const tasks = [task('tsk_collision', 'other'), task('tsk_target', 'tsk_collision')];
  const host = fakeNode(); const clicked = [];
  const options = { tasks, onNodeClick: t => clicked.push(t.name), animate: false };
  run.sandbox.AnotifyGraphs.taskChain(host, { ...options, baseGraph: { nodes: [{ id: 'tsk_collision', label: 'tsk_collision' }], edges: [] } });
  assert.ok(host._mountSpec.nodes.some(n => n.id === 'tsk_collision'));
  host._mountSpec.onNodeClick({ id: 'tsk_collision' });
  assert.deepEqual(clicked, ['tsk_target']);
  run.sandbox.AnotifyGraphs.taskChain(host, options);
  host._mountSpec.onNodeClick({ id: 'tsk_collision' });
  assert.deepEqual(clicked, ['tsk_target', 'tsk_collision']);
});
test('R1b persisted default before partials: URLprod read/render/install/save/delete preserves complete default scope; real switch updates URL/reloads', async () => {
  let defaultBefore, setupFetches;
  const defaultFacts = Mock => JSON.stringify(Object.fromEntries(Object.entries(Mock.state).map(([k, v]) => [k,
    Array.isArray(v) ? v.filter(x => x.ns === 'default') : v && typeof v === 'object' && 'default' in v ? v.default : v])));
  const page = await b2Page('playbook', '?namespace=prod&id=project-chain', async run => {
    assert.equal(run.A.readScope().namespace, 'default', 'persisted scope was read by partials before page init');
    await pbCreate(run.req, playbookFiles(), 'default'); await pbCreate(run.req, playbookFiles(), 'prod');
    for (const row of run.Mock.state.playbooks) row.rv = 'same-rv';
    defaultBefore = defaultFacts(run.Mock);
    setupFetches = 2;
  }, { storage: { 'anotify.scope': JSON.stringify({ namespace: 'default' }) } });
  assert.equal(page.A.readScope().namespace, 'prod');
  page.get('pb-values-json').value = '{"project":"a"}'; await page.get('pb-use-json').fire('click');
  await page.get('btn-render').fire('click'); await page.settle();
  await page.get('btn-install').fire('click'); await page.settle();
  await page.get('pb-save-template').fire('click'); await page.settle();
  await page.get('pb-delete').fire('click'); await page.settle();
  assert.equal(defaultFacts(page.Mock), defaultBefore);
  const requests = page.fetches.slice(setupFetches).filter(c => c.url.includes('/playbooks'));
  assert.ok(requests.some(c => c.opts.method === 'PUT' && JSON.parse(c.opts.body).metadata.resourceVersion === 'same-rv'));
  assert.ok(requests.some(c => c.opts.method === 'DELETE'));
  assert.ok(requests.every(c => c.url.startsWith('/v1/namespaces/prod/')));
  page.sandbox.location.href = 'http://localhost/playbook.html?namespace=prod&id=project-chain#history';
  const replacements = [];
  page.sandbox.history = { replaceState: (_, __, url) => { replacements.push(url); page.sandbox.location.search = new URL(url, 'http://localhost').search; } };
  page.A.switchScope('default');
  assert.deepEqual(replacements, ['/playbook.html?namespace=default&id=project-chain#history']);
  assert.equal(page.sandbox.location.reloaded, true);
  assert.equal(page.A.readScope().namespace, 'default');
});
test("#1107 命名空间页 ?node=：深链节点优先于首台，失效的 node 从地址栏摘掉、加载失败的节点不写", async () => {
	const rowOf = (run, name) => b2Find(run.get('namespace-nodes'), n => n && n.dataset && n.dataset.node === name)[0];
	const writes = [];
	const run = await b2Page('namespace', '?name=default&node=anode-2', ({ sandbox }) => {
		sandbox.URL = URL;
		sandbox.URLSearchParams = URLSearchParams;
		sandbox.location.href = 'https://app.example/namespace.html?name=default&node=anode-2';
		sandbox.history = { replaceState: (_state, _title, url) => { writes.push(String(url)); } };
	});
	assert.equal(run.get('namespace-node').value, 'anode-2', '深链指定的节点优先于第一台节点');
	assert.equal(rowOf(run, 'anode-2').getAttribute('aria-selected'), 'true');
	assert.equal(rowOf(run, 'anode-2').tabIndex, 0, 'roving tabindex 跟着选中节点');
	assert.equal(rowOf(run, 'anode-1').getAttribute('aria-selected'), 'false');
	assert.equal(rowOf(run, 'anode-1').tabIndex, -1);
	assert.deepEqual(writes, [], '深链已经等于页面状态：不重写地址栏');

	const stale = [];
	const gone = await b2Page('namespace', '?name=default&node=gone-9', ({ sandbox }) => {
		sandbox.URL = URL;
		sandbox.URLSearchParams = URLSearchParams;
		sandbox.location.href = 'https://app.example/namespace.html?name=default&node=gone-9';
		sandbox.history = { replaceState: (_state, _title, url) => { stale.push(String(url)); } };
	});
	assert.equal(gone.get('namespace-node').value, 'anode-1', '失效的 node 退回第一台节点');
	assert.deepEqual(stale, ['/namespace.html?name=default'], '失效的 ?node= 从地址栏摘掉');

	const failed = [];
	const flaky = await b2Page('namespace', '?name=default&node=anode-2', ({ sandbox }) => {
		sandbox.URL = URL;
		sandbox.URLSearchParams = URLSearchParams;
		sandbox.location.href = 'https://app.example/namespace.html?name=default&node=anode-2';
		sandbox.history = { replaceState: (_state, _title, url) => { failed.push(String(url)); } };
		const original = sandbox.fetch;
		sandbox.fetch = (url, opts = {}) => original(String(url).includes('/v1/nodes/anode-1?') ? '/v1/nodes/gone-9' : url, opts);
	});
	await rowOf(flaky, 'anode-1').onclick();
	await flaky.settle();
	assert.equal(flaky.get('namespace-node').value, 'anode-1');
	assert.deepEqual(failed, [], '节点详情没加载成功就不把 ?node= 写成它');
});

test('#932 命名空间页切节点：表格草稿先确认，取消后草稿与选中节点都留在原处', async () => {
  const run = await b2Page('namespace', '?name=default');
  const table = () => run.get('namespace-effective-vars');
  const rows = () => b2Find(table(), n => n && n.dataset && n.dataset.key);
  const rowOf = key => rows().find(n => n.dataset.key === key);
  const ready = async key => {
    for (let i = 0; i < 200 && !rowOf(key); i++) await new Promise(setImmediate);
    const row = rowOf(key);
    assert.ok(row, 'vars 表格必须有 ' + key + ' 行，实际：' + rows().map(n => n.dataset.key).join(','));
    return row;
  };
  const nodeRow = name => b2Find(run.get('namespace-nodes'), n => n && n.dataset && n.dataset.node === name)[0];
  assert.equal(run.get('namespace-node').value, 'anode-1', '首轮加载选中第一台节点');
  const row = await ready('TOOLCHAIN');
  b2Find(row, n => n && n.dataset && n.dataset.act === 'vars-edit')[0].onclick();
  const editor = rows().find(n => n.dataset.editing === 'true');
  assert.ok(editor, '点编辑要出现编辑行');
  b2Find(editor, n => n && n.dataset && n.dataset.field === 'value')[0].value = 'draft-932';
  b2Find(editor, n => n && n.dataset && n.dataset.act === 'vars-apply')[0].onclick();
  assert.match(b2Text(rowOf('TOOLCHAIN')), /draft-932/, '未保存的编辑落在行里');

  let answer = false;
  const asked = [];
  run.A.confirmDanger = async opts => { asked.push(opts || {}); return answer; };
  await nodeRow('anode-2').onclick();
  await run.settle();
  assert.equal(asked.length, 1, '点另一台节点必须先确认（#932：以前直接重画、静默吃掉草稿）');
  assert.match(asked[0].body, /reload_confirm/, '确认文案与页头刷新同一套');
  assert.equal(run.get('namespace-node').value, 'anode-1', '取消后选中节点退回原处');
  assert.match(b2Text(rowOf('TOOLCHAIN')), /draft-932/, '取消后草稿原样保留');
  assert.equal(run.calls.some(c => c.opts && c.opts.method && c.opts.method !== 'GET'), false, '整个过程没有发出写请求');

  answer = true;
  await nodeRow('anode-2').onclick();
  await run.settle();
  assert.equal(run.get('namespace-node').value, 'anode-2', '确认后真的切到那台节点');
  assert.match(b2Text(run.get('namespace-node-status')), /node_online/, '节点状态跟着所选节点重画');
  assert.equal(b2Text(rowOf('TOOLCHAIN')).includes('draft-932'), false, '确认后按服务器当前值重建');
  assert.equal(run.get('namespace-vars-save').disabled, true, '重建后脏标记收掉');
});
test('#1143 namespace: 节点选择器的截断提示按 /v1/nodes 自己的上限判，重载失败即收掉', async () => {
  const run = await b2Page('namespace', '?name=default', (run) => {
    const real = run.A.api;
    const bulk = Array.from({ length: 500 }, (_, i) => ({
      metadata: { name: i === 0 ? 'anode-1' : 'nod_bulk_' + i }, spec: {}, status: { online: false },
    }));
    let failing = false;
    run.sandbox.r1 = { failing: v => { failing = v; } };
    run.A.api = async (url, opts) => {
      const u = String(url);
      if (u === '/v1/nodes?limit=500') {
        if (failing) throw new Error('nodes down');
        return { items: bulk };
      }
      if (failing && /^\/v1\/nodes\/[^/?]+\?namespace=/.test(u)) throw new Error('node detail down');
      return real(url, opts);
    };
  });
  const hint = () => run.get('namespace-node-truncated');
  assert.equal(hint().hidden, false, '拉满 500 台节点要明示截断');
  assert.match(b2Text(hint()), /500/);

  run.sandbox.r1.failing(true);
  assert.equal(typeof run.get('ns-refresh').onclick, 'function', '页头刷新要重跑 loadAll → loadNodes');
  await run.get('ns-refresh').onclick();
  await run.settle();
  assert.equal(hint().hidden, true, '重载失败后不能还挂着上一次的「仅显示前 N 条」');
  assert.match(b2Text(run.get('namespace-effective-vars')), /载入失败/, '失败本身照旧说清楚');
});
test('#1274 namespace: 节点表与下拉只列服务本命名空间的节点；过滤后为空给空态且不解析有效变量', async () => {
  const prod = await b2Page('namespace', '?name=prod');
  assert.deepEqual(prod.get('namespace-node').children.map(o => o.value), ['anode-1', 'anode-offline'], '只列授权∩申报覆盖 prod 的节点');
  assert.deepEqual(b2Find(prod.get('namespace-nodes'), n => n && n.dataset && n.dataset.node).map(n => n.dataset.node), ['anode-1', 'anode-offline']);
  assert.equal(prod.get('namespace-node').value, 'anode-1', '默认选中第一台服务本命名空间的节点');
  assert.ok(prod.fetches.some(c => c.url === '/v1/nodes/anode-1?namespace=prod'));
  assert.equal(prod.fetches.some(c => /^\/v1\/nodes\/(anode-2|anode-3|anode-laptop)\?namespace=prod$/.test(c.url)), false, '不服务 prod 的节点不参与有效变量解析');

  const writes = [];
  const team = await b2Page('namespace', '?name=team-a&node=anode-3', ({ sandbox }) => {
    sandbox.URL = URL;
    sandbox.URLSearchParams = URLSearchParams;
    sandbox.location.href = 'https://app.example/namespace.html?name=team-a&node=anode-3';
    sandbox.history = { replaceState: (_s, _t, url) => { writes.push(String(url)); sandbox.location.search = new URL(url, 'https://app.example').search; } };
  });
  const teamNodes = team.get('namespace-nodes');
  assert.equal(b2Find(teamNodes, n => n && n.dataset && n.dataset.node).length, 0, '没有节点服务该命名空间时逐节点表为空');
  assert.match(b2Text(teamNodes), /namespace\.v4\.no_serving_nodes/, '空态说明没有节点服务本命名空间');
  const link = b2Find(teamNodes, n => n && n.tagName === 'A')[0];
  assert.ok(link, '空态提供去节点页配置授权的入口');
  assert.equal(link.href, 'nodes.html');
  assert.equal(team.get('namespace-node').disabled, true, '无服务节点时选择器禁用');
  assert.equal(team.get('namespace-node').children.length, 0);
  assert.equal(team.get('namespace-node').value, '', '选择器值清空，不留旧节点');
  assert.deepEqual(writes, ['/namespace.html?name=team-a'], '不服务本命名空间的 ?node= 从地址栏摘掉');
  assert.equal(team.fetches.some(c => /^\/v1\/nodes\/[^/?]+\?namespace=team-a$/.test(c.url)), false, '不服务 team-a 的节点不参与有效变量解析');

  const wild = await b2Page('namespace', '?name=default', (run) => {
    const real = run.A.api;
    run.A.api = async (url, opts) => {
      const u = String(url);
      if (u === '/v1/nodes?limit=500') return { items: [{ metadata: { name: 'wild-node' }, spec: { namespaces: ['*'] }, status: { effectiveNamespaces: ['*'], online: true } }] };
      if (u === '/v1/nodes/wild-node?namespace=default') return { apiVersion: 'anotify/v1', kind: 'Node', metadata: { name: 'wild-node' }, spec: {}, context: { namespace: 'default' }, status: { online: true, configRevision: '1', appliedRevision: '1', effectiveNamespaces: ['*'], effectiveVars: {}, machineVars: {}, localVars: {}, nodeVars: {}, namespaceVars: {} } };
      return real(url, opts);
    };
  });
  assert.deepEqual(wild.get('namespace-node').children.map(o => o.value), ['wild-node'], '生效列表含通配符 * 时覆盖所有命名空间');

  const sw = await b2Page('namespace', '?name=default', ({ sandbox }) => {
    sandbox.URL = URL;
    sandbox.URLSearchParams = URLSearchParams;
    sandbox.location.href = 'https://app.example/namespace.html?name=default';
    sandbox.history = { replaceState: (_s, _t, url) => { sandbox.location.href = 'https://app.example' + url; } };
  });
  assert.equal(sw.get('namespace-node').value, 'anode-1');
  sw.get('config-namespace').value = 'team-a';
  await sw.get('config-namespace').onchange();
  await sw.settle();
  assert.equal(sw.get('namespace-node').value, '', '切换命名空间后旧节点选中态清零');
  assert.equal(sw.get('namespace-node').disabled, true);
  await sw.get('namespace-vars-reset').onclick();
  await sw.settle();
  assert.equal(sw.fetches.some(c => /^\/v1\/nodes\/anode-1\?namespace=team-a$/.test(c.url)), false, '重置变量不会拿旧选中节点去解析');

  const none = await b2Page('namespace', '?name=default', (run) => {
    const real = run.A.api;
    run.A.api = async (url, opts) => String(url) === '/v1/nodes?limit=500' ? { items: [] } : real(url, opts);
  });
  assert.match(b2Text(none.get('namespace-nodes')), /namespace\.v4\.no_nodes/, '集群里一台节点也没有时保留原有空态');
  assert.doesNotMatch(b2Text(none.get('namespace-nodes')), /no_serving_nodes/);
});
test('R1b prod graph click opens task controller with exact Task GET and displayed identity; baseGraph exact mapping', async () => {
  const run = await b2Page('trace', '?namespace=prod&traceUID=trace_mock_t1', ({ Mock }) => {
    const ts = Mock.state.tasks.filter(t => t.traceUID === 'trace_mock_t1'); for (const t of ts) t.ns = 'prod';
    for (const e of Mock.state.events.filter(e => e.traceUID === 'trace_mock_t1')) e.ns = 'prod';
  });
  const spec = run.get('trace-graph')._mountSpec; assert.ok(spec?.nodes.length);
  const chosen = spec.nodes.find(n => n.id.startsWith('tsk_mock_'));
  assert.ok(chosen); spec.onNodeClick(chosen);
  const href = run.sandbox.location.href;
  const target = await b2Page('task', '?' + href.split('?')[1], ({ Mock }) => {
    const row = Mock.state.tasks.find(t => t.name === chosen.id); row.ns = 'prod';
  });
  assert.ok(target.fetches.some(c => c.url === '/v1/namespaces/prod/tasks/' + chosen.id));
  assert.equal(b2Text(target.get('msg-sub')).trim(), 'prod · ' + chosen.id);
  const seed = (await target.req('/v1/namespaces/prod/tasks/' + chosen.id)).body;
  const host = fakeNode(); let task;
  target.sandbox.AnotifyGraphs.taskChain(host, { tasks: [seed], baseGraph: { nodes: [{ id: seed.spec.capability.name, label: 'exact capability' }], edges: [] }, onNodeClick: t => { task = t; } });
  host._mountSpec.onNodeClick({ id: seed.spec.capability.name });
  assert.equal(task.name, seed.metadata.name); assert.equal(task.capability.name, seed.spec.capability.name);
});
test('R1b sources LIST real fire receipt opens Trace exact returned ID in same namespace', async () => {
  const list = await b2Page('sources', '?namespace=prod');
  const fire = b2Find(list.get('src-list'), n => n.tagName === 'BUTTON' && n.textContent === 'sources.v4.fire')[0];
  assert.ok(fire); await fire.onclick(); await list.settle();
  await list.get('fire-submit').onclick(); await list.settle();
  const request = list.calls.findLast(c => c.url.endsWith('/fire')); assert.ok(request);
  const traceID = b2Find(list.get('fire-result'), n => n.tagName === 'A')[0].textContent;
  const emitted = list.Mock.state.events.findLast(e => e.traceUID === traceID && e.ns === 'prod');
  assert.ok(emitted, 'receipt links the exact Trace emitted by the actual fire request');
  const link = b2Find(list.get('fire-result'), n => n.tagName === 'A')[0]; assert.ok(link);
  const query = new URL(link.href, 'http://localhost').searchParams;
  assert.equal(query.get('namespace'), 'prod'); assert.equal(query.get('traceUID'), traceID);
  const target = await b2Page('trace', '?' + link.href.split('?')[1], ({ Mock }) => {
    Mock.state.events.push(...plain(list.Mock.state.events.filter(e => e.traceUID === traceID)));
    Mock.state.tasks.push(...plain(list.Mock.state.tasks.filter(t => t.traceUID === traceID)));
  });
  assert.ok(target.fetches.some(c => c.url === '/v1/namespaces/prod/traces/' + traceID));
});

for (const stage of ['sameNS edit ABA', 'refresh GET']) {
  test(`R1b namespace edit epoch during ${stage} isolates old submission even with equal draft text`, async () => {
    const run = await b2Page(...NS_PAGE);
    const original = run.sandbox.fetch;
    const held = [];
    let wrote = false;
    run.sandbox.fetch = async (url, opts = {}) => {
      const response = await original(url, opts);
      const u = String(url);
      if (u === '/v1/namespaces/default/yaml' && opts.method === 'PUT') {
        wrote = true;
        if (stage === 'sameNS edit ABA') return new Promise(resolve => held.push({ response, resolve }));
      } else if (u === '/v1/namespaces/default/config' && wrote && !opts.method) {
        return new Promise(resolve => held.push({ response, resolve }));
      }
      return response;
    };
    const editor = run.get('namespace-yaml-editor');
    const YD = run.sandbox.AnotifyYamlDoc;
    const docWith = vars => {
      const res = YD.edit('Namespace', editor.value, { spec: { vars } });
      assert.equal(res.problems.length, 0);
      return res.text;
    };
    const edit = async text => { editor.value = text; await editor.fire('input'); };
    const text = docWith({ SAVED: 'old-submission' }); await edit(text);
    const saving = run.get('namespace-save').onclick(); await run.settle();
    assert.equal(held.length, 1);
    await edit(docWith({ TEMP: 'intermediate edit' })); await edit(text);
    const before = [editor.value, run.get('namespace-revisions').textContent, b2Text(run.get('namespace-state')), run.get('namespace-save').disabled, run.calls.length];
    held[0].resolve(held[0].response); await saving; await run.settle();
    assert.deepEqual([editor.value, run.get('namespace-revisions').textContent, b2Text(run.get('namespace-state')), run.get('namespace-save').disabled, run.calls.length], before);
    assert.equal(b2Text(run.get('namespace-state')).includes('namespace.v4.saved'), false, 'equal bytes do not make a newer edit the old submission');
    assert.equal(run.calls.filter(c => c.opts?.method === 'PUT').length, 1);
  });
}
test('R1b writeOnly original applied path survives template relocation; validation errors and historical resource refs remain masked', async () => {
  const { req, Mock } = loadMock(); const files = r1bSecretFiles();
  const created = await pbCreate(req, files);
  const old = { project: 'a', pin: 123456789, flag: true, blob: { inner: 'old-relocated-secret' }, list: ['old-relocated-array'], route: 'old-relocated-route', nested: { visible: 123456789, hidden: 333555777 } };
  const first = await pbAction(req, 'install', old); assert.equal(first.status, 200);
  const shifted = pbRawEdit(files, d => {
    d['sources/on-push.yaml'].spec.targets[0].params.pin = 123456789;
    d['sources/on-push.yaml'].spec.targets[0].params.newPin = '{{values.pin}}';
  });
  assert.equal((await pbReplace(req, created, shifted)).status, 200);
  const second = await pbAction(req, 'install', { ...old, pin: 987654321 }); assert.equal(second.status, 200);
  const targets = second.body.unapplied.find(u => u.field === 'targets');
  assert.equal(targets.actual[0].params.pin, '***', 'old applied template owns the old actual path');
  assert.equal(targets.declared[0].params.pin, 123456789, 'new literal is unrelated, even when equal to old secret');
  assert.equal(targets.declared[0].params.newPin, '***');
  const current = (await req('/v1/namespaces/default/playbooks/project-chain')).body;
  const invalidNames = pbRawEdit(shifted, d => { d['capabilities/review.yaml'].metadata.name = 'cap-{{values.pin}}-{{values.route}}'; });
  assert.equal((await pbReplace(req, current, invalidNames)).status, 200);
  const before = allFacts(Mock);
  const failure = await pbAction(req, 'install', { ...old, pin: 987654321, route: 'UPPER-invalid-secret' });
  assert.equal(failure.status, 400); assert.equal(failure.body.reason, 'render_name_invalid');
  assert.equal(allFacts(Mock), before);
  assert.equal(JSON.stringify(failure.body).includes('987654321'), false);
  assert.equal(JSON.stringify(failure.body).includes('UPPER-invalid-secret'), false);

  const other = loadMock();
  const names = playbookFiles({ edit: d => {
    Object.assign(d['playbook.yaml'].spec.values.properties, { identity: { type: 'string', writeOnly: true }, version: { type: 'integer', writeOnly: true } });
    d['capabilities/review.yaml'].metadata.name = '{{values.identity}}';
    d['capabilities/review.yaml'].metadata.version = '{{values.version}}';
  } });
  await pbCreate(other.req, names);
  const result = await pbAction(other.req, 'install', { project: 'a', identity: 'secret-resource-identity', version: 123456789 });
  assert.equal(result.status, 200, JSON.stringify(result.body));
  const base = '/v1/namespaces/default/playbooks/project-chain';
  for (const copy of [result.body, ...other.Mock.state.playbookInstalls, (await other.req(base + '/installs')).body, (await other.req(base)).body.status]) {
    assert.equal(JSON.stringify(copy).includes('secret-resource-identity'), false);
    assert.equal(JSON.stringify(copy).includes('123456789'), false);
  }
  assert.ok(other.Mock.state.capabilities.some(c => c.name === 'secret-resource-identity' && c.version === 123456789), 'actual canonical execution identity is unchanged');
});

// F3 parent opaque-CAS decision: tokens are strings, bound to object identity.
// Genuine public mock/API create/delete/recreate; no private counter/tombstone manipulation.
test('F3 opaque resourceVersion survives helper storage and DELETE URL encoding without numeric interpretation', () => {
  const { A } = loadMock();
  const token = 'rv1:uid/new+object:9007199254740993123 ?&#%';
  const body = A.withResourceVersion({ kind: 'Capability', metadata: { name: 'opaque' }, spec: {} }, token);
  assert.equal(body.metadata.resourceVersion, token);
  const url = A.deletePath('/v1/namespaces/prod/capabilities/opaque', token);
  assert.equal(new URL(url, 'http://fixture').searchParams.get('resourceVersion'), token);
  assert.equal(url, '/v1/namespaces/prod/capabilities/opaque?resourceVersion=' + encodeURIComponent(token));
});

test('F3 public API ABA: same-name Capability recreation has new UID and rejects former DELETE resourceVersion', async () => {
  const { req, Mock } = loadMock();
  const url = '/v1/namespaces/default/capabilities';
  const body = { apiVersion: 'anotify/v1', kind: 'Capability', metadata: { name: 'f3-public-aba' }, spec: { next: [], run: { entrypoint: 'run.sh', files: { 'run.sh': 'echo same' } } } };
  const first = await req(url, jsonInit('POST', body));
  assert.equal(first.status, 201);
  const old = first.body.metadata;
  assert.equal(typeof old.resourceVersion, 'string');
  assert.equal((await req(url + '/f3-public-aba?resourceVersion=' + encodeURIComponent(old.resourceVersion), { method: 'DELETE' })).status, 204, 'v4 的 DELETE 成功是 204 无体');
  const recreated = await req(url, jsonInit('POST', body));
  assert.equal(recreated.status, 201);
  assert.notEqual(recreated.body.metadata.uid, old.uid, 'new object must have a different UID after same-name recreation');
  assert.notEqual(recreated.body.metadata.resourceVersion, old.resourceVersion);
  const before = allFacts(Mock);
  const stale = await req(url + '/f3-public-aba?resourceVersion=' + encodeURIComponent(old.resourceVersion), { method: 'DELETE' });
  assert.equal(stale.status, 409, 'former identity token must never delete recreated object');
  assert.equal(stale.body.kind, 'Status');
  assert.equal(allFacts(Mock), before, 'stale DELETE preserves the whole mock state');
  const patch = await req(url + '/f3-public-aba', jsonInit('PATCH', { ...body, metadata: { ...body.metadata, resourceVersion: old.resourceVersion, displayName: 'stale write' } }));
  assert.equal(patch.status, 409);
  assert.equal(allFacts(Mock), before, 'stale PATCH preserves the whole mock state');
  const kept = await req(url + '/f3-public-aba');
  assert.equal(kept.status, 200);
  assert.deepEqual(kept.body, recreated.body);
});

test('F3 public API Node root/config share one opaque resourceVersion token', async () => {
  const { req } = loadMock();
  const node = await req('/v1/nodes/anode-1');
  const config = await req('/v1/nodes/anode-1/config');
  assert.equal(node.status, 200); assert.equal(config.status, 200);
  assert.equal(typeof node.body.metadata.resourceVersion, 'string');
  assert.equal(config.body.metadata.resourceVersion, node.body.metadata.resourceVersion);
  assert.deepEqual(Object.keys(config.body.metadata), ['resourceVersion'], 'config must not gain a public uid field');
  const created = await req('/v1/nodes', jsonInit('POST', { apiVersion: 'anotify/v1', kind: 'Node', metadata: { name: 'm0-created-node' }, spec: { vars: { VALUE: 'before' } } }));
  assert.equal(created.status, 201);
  const base = '/v1/nodes/m0-created-node';
  const initial = await req(base + '/config');
  assert.equal(initial.body.metadata.resourceVersion, created.body.metadata.resourceVersion);
  const saved = await req(base + '/config', jsonInit('PUT', { metadata: initial.body.metadata, vars: { VALUE: 'after' } }));
  assert.equal(saved.status, 200);
  const root = await req(base);
  assert.equal(root.body.metadata.uid, created.body.metadata.uid);
  assert.equal(root.body.metadata.resourceVersion, saved.body.metadata.resourceVersion);
  assert.notEqual(root.body.metadata.resourceVersion, initial.body.metadata.resourceVersion);
  assert.deepEqual(Object.keys(saved.body.metadata), ['resourceVersion']);
});

test('F3 public API Namespace root/config/rename share one opaque resourceVersion token', async () => {
  const { req } = loadMock();
  const root = await req('/v1/namespaces/default');
  const config = await req('/v1/namespaces/default/config');
  assert.equal(root.status, 200); assert.equal(config.status, 200);
  assert.equal(config.body.metadata.resourceVersion, root.body.metadata.resourceVersion, 'config 与命名空间根资源同源令牌');
  assert.deepEqual(Object.keys(config.body.metadata), ['resourceVersion'], 'config 不带额外 metadata 字段');
  const renamed = await req('/v1/namespaces/default', jsonInit('PATCH', {
    apiVersion: 'anotify/v1', kind: 'Namespace',
    metadata: { name: 'default', resourceVersion: root.body.metadata.resourceVersion, displayName: '改名后' },
    spec: {},
  }));
  assert.equal(renamed.status, 200);
  const afterRename = await req('/v1/namespaces/default/config');
  assert.equal(afterRename.body.metadata.resourceVersion, renamed.body.metadata.resourceVersion, '改名推进配置 CAS 令牌');
  assert.notEqual(afterRename.body.metadata.resourceVersion, root.body.metadata.resourceVersion);
  const saved = await req('/v1/namespaces/default/yaml', jsonInit('PUT', {
    yaml: 'apiVersion: anotify/v1\nkind: Namespace\nmetadata:\n  name: default\n  resourceVersion: "' + afterRename.body.metadata.resourceVersion + '"\nspec:\n  vars:\n    F3_VAR: saved\n',
  }));
  assert.equal(saved.status, 200, JSON.stringify(saved.body));
  const afterSave = await req('/v1/namespaces/default/config');
  assert.notEqual(afterSave.body.metadata.resourceVersion, afterRename.body.metadata.resourceVersion, '配置写入推进命名空间令牌');
  assert.equal((await req('/v1/namespaces/default')).body.metadata.resourceVersion, afterSave.body.metadata.resourceVersion, '根资源回读与新令牌一致');
});

for (const kind of ['Source', 'Playbook']) {
  test(`M0 public API ${kind} recreation rejects former DELETE and update tokens without changing whole state`, async () => {
    const { req, Mock } = loadMock();
    const name = 'm0-recreated-' + kind.toLowerCase();
    const base = '/v1/namespaces/default/' + kind.toLowerCase() + 's';
    const body = kind === 'Source'
      ? { apiVersion: 'anotify/v1', kind, metadata: { name }, spec: { kind: 'manual', config: {}, targets: [] } }
      : pbWrite(playbookFiles({ slug: name }));
    const first = await req(base, jsonInit('POST', body)); assert.equal(first.status, 201);
    const old = first.body.metadata;
    // Source 删除 = 204 无体；Playbook 删除 = 200 + kept 回执（v4 只有清单删除有回执）。
    const removed = await req(base + '/' + name + '?resourceVersion=' + encodeURIComponent(old.resourceVersion), { method: 'DELETE' });
    assert.equal(removed.status, kind === 'Source' ? 204 : 200);
    if (kind === 'Source') assert.equal(removed.body, null, '204 不得带回响应体');
    const rebuilt = await req(base, jsonInit('POST', body)); assert.equal(rebuilt.status, 201);
    assert.notEqual(rebuilt.body.metadata.uid, old.uid);
    assert.equal(typeof rebuilt.body.metadata.resourceVersion, 'string');
    assert.notEqual(rebuilt.body.metadata.resourceVersion, old.resourceVersion);
    const before = allFacts(Mock);
    for (const operation of ['DELETE', kind === 'Source' ? 'PATCH' : 'PUT']) {
      const response = operation === 'DELETE'
        ? await req(base + '/' + name + '?resourceVersion=' + encodeURIComponent(old.resourceVersion), { method: operation })
        : await req(base + '/' + name, jsonInit(operation, { ...body, metadata: { ...body.metadata, resourceVersion: old.resourceVersion } }));
      assert.equal(response.status, 409); assert.equal(response.body.reason, 'resource_version_conflict');
      assert.equal(response.body.details.current.resourceVersion, rebuilt.body.metadata.resourceVersion);
      assert.equal(allFacts(Mock), before);
    }
    assert.deepEqual((await req(base + '/' + name)).body, rebuilt.body);
    const updated = await req(base + '/' + name, jsonInit(kind === 'Source' ? 'PATCH' : 'PUT', { ...body, metadata: { ...body.metadata, resourceVersion: rebuilt.body.metadata.resourceVersion } }));
    assert.equal(updated.status, 200); assert.equal(updated.body.metadata.uid, rebuilt.body.metadata.uid);
    assert.notEqual(updated.body.metadata.resourceVersion, rebuilt.body.metadata.resourceVersion);
    const afterUpdate = allFacts(Mock);
    assert.equal((await req(base + '/' + name + '?resourceVersion=' + encodeURIComponent(old.resourceVersion), { method: 'DELETE' })).status, 409);
    assert.equal(allFacts(Mock), afterUpdate);
  });
}

test('M0 Playbook commit recreates Capability/Source identities but retains live Capability UID on upgrade', async () => {
  const { req, Mock } = loadMock(); const files = playbookFiles();
  const manifest = await pbCreate(req, files);
  assert.equal((await pbAction(req, 'install', { project: 'm0' })).status, 200);
  const paths = ['/v1/namespaces/default/capabilities/m0-review', '/v1/namespaces/default/sources/m0-push'];
  const old = [];
  for (const path of paths) {
    const res = await req(path); old.push(res.body);
    assert.equal((await req(path + '?resourceVersion=' + encodeURIComponent(res.body.metadata.resourceVersion), { method: 'DELETE' })).status, 204, 'v4 的 DELETE 成功是 204 无体');
  }
  assert.equal((await pbAction(req, 'install', { project: 'm0' })).status, 200);
  const fresh = [];
  for (const [i, path] of paths.entries()) {
    const res = await req(path); assert.equal(res.status, 200); fresh.push(res.body);
    assert.notEqual(res.body.metadata.uid, old[i].metadata.uid);
    assert.notEqual(res.body.metadata.resourceVersion, old[i].metadata.resourceVersion);
    const before = allFacts(Mock);
    assert.equal((await req(path + '?resourceVersion=' + encodeURIComponent(old[i].metadata.resourceVersion), { method: 'DELETE' })).status, 409);
    assert.equal(allFacts(Mock), before);
  }
  assert.deepEqual(fresh[0].spec, old[0].spec, 'identical execution content does not reuse deleted identity');
  assert.equal(fresh[0].metadata.version, old[0].metadata.version);
  const upgradedFiles = pbRawEdit(files, d => { d['capabilities/review.yaml'].spec.run.files['run.sh'] += 'echo upgraded\n'; });
  const updated = await pbReplace(req, manifest, upgradedFiles); assert.equal(updated.status, 200);
  assert.equal(updated.body.metadata.uid, manifest.metadata.uid);
  assert.equal((await pbAction(req, 'install', { project: 'm0' })).status, 200);
  const upgraded = (await req(paths[0])).body;
  assert.equal(upgraded.metadata.uid, fresh[0].metadata.uid, 'a live resource version upgrade is not a new named object');
  assert.notEqual(upgraded.metadata.resourceVersion, fresh[0].metadata.resourceVersion);
});

test('M0 UID/revision allocation occurs only on successful creation/commit, never GET/render/dryRun/conflict', async () => {
  const control = loadMock(), exercised = loadMock();
  const files = playbookFiles({ edit: d => { d['capabilities/review.yaml'].metadata.version = 1; } });
  for (const run of [control, exercised]) await pbCreate(run.req, files);
  const before = allFacts(exercised.Mock);
  for (const path of ['/v1/nodes/anode-1', '/v1/nodes/anode-1/config', '/v1/namespaces/default/capabilities/fixer', '/v1/namespaces/default/sources']) assert.equal((await exercised.req(path)).status, 200);
  assert.equal((await pbAction(exercised.req, 'render')).status, 200);
  assert.equal((await pbAction(exercised.req, 'install', { project: 'a' }, { dryRun: true })).status, 200);
  assert.equal((await exercised.req('/v1/namespaces/default/playbooks', jsonInit('POST', pbWrite(files)))).status, 409);
  assert.equal((await exercised.req('/v1/nodes', jsonInit('POST', { apiVersion: 'anotify/v1', kind: 'Node', metadata: { name: 'invalid-node' }, spec: { namespaces: [] } }))).status, 400);
  assert.equal(allFacts(exercised.Mock), before);
  for (const run of [control, exercised]) assert.equal((await pbAction(run.req, 'install')).status, 200);
  const committed = allFacts(exercised.Mock);
  const conflict = await pbAction(exercised.req, 'install', { project: 'a', env: 'other' });
  assert.equal(conflict.status, 400, 'explicit same-version different content rejects the entire plan');
  // 只有能力冲突（源 config 没变、targets 差异走 unapplied）→ version_content_immutable。
  assert.equal(conflict.body.reason, 'version_content_immutable');
  assert.equal(conflict.body.details.conflicts[0].kind, 'capability');
  assert.equal(allFacts(exercised.Mock), committed);
  for (const path of ['/v1/namespaces/default/capabilities/a-review', '/v1/namespaces/default/capabilities/a-fixer', '/v1/namespaces/default/sources/a-push']) {
    const a = (await control.req(path)).body.metadata, b = (await exercised.req(path)).body.metadata;
    assert.equal(b.uid, a.uid); assert.equal(b.resourceVersion, a.resourceVersion);
  }
  const body = { apiVersion: 'anotify/v1', kind: 'Node', metadata: { name: 'm0-counter-probe' }, spec: {} };
  const a = await control.req('/v1/nodes', jsonInit('POST', body)), b = await exercised.req('/v1/nodes', jsonInit('POST', body));
  assert.equal(a.status, 201); assert.equal(b.status, 201);
  assert.equal(b.body.metadata.uid, a.body.metadata.uid); assert.equal(b.body.metadata.resourceVersion, a.body.metadata.resourceVersion);
});

test('M0 restored mock snapshot retains identity/revision allocation across same-name recreation', async () => {
  const initial = loadMock(); const base = '/v1/namespaces/default/capabilities';
  const body = { apiVersion: 'anotify/v1', kind: 'Capability', metadata: { name: 'm0-snapshot-aba' }, spec: { next: [], run: { entrypoint: 'run.sh', files: { 'run.sh': 'echo snapshot' } } } };
  const first = await initial.req(base, jsonInit('POST', body)); assert.equal(first.status, 201);
  const restored = loadMock();
  Object.assign(restored.Mock.state, JSON.parse(allFacts(initial.Mock)), { latencyMs: 0 });
  const old = first.body.metadata; const path = base + '/m0-snapshot-aba';
  assert.equal((await restored.req(path + '?resourceVersion=' + encodeURIComponent(old.resourceVersion), { method: 'DELETE' })).status, 204, 'v4 的 DELETE 成功是 204 无体');
  const fresh = await restored.req(base, jsonInit('POST', body)); assert.equal(fresh.status, 201);
  assert.notEqual(fresh.body.metadata.uid, old.uid);
  assert.notEqual(fresh.body.metadata.resourceVersion, old.resourceVersion);
  // PATCH 只改 metadata.displayName（内容面不可变：写 spec 会被 400 immutable_field 拒掉）
  const updated = await restored.req(path, jsonInit('PATCH', { apiVersion: 'anotify/v1', kind: 'Capability', metadata: { name: 'm0-snapshot-aba', resourceVersion: fresh.body.metadata.resourceVersion, displayName: 'updated new object' } }));
  assert.equal(updated.status, 200); assert.equal(updated.body.metadata.uid, fresh.body.metadata.uid);
  assert.notEqual(updated.body.metadata.resourceVersion, fresh.body.metadata.resourceVersion);
  assert.notEqual(updated.body.metadata.resourceVersion, old.resourceVersion);
  const before = allFacts(restored.Mock);
  assert.equal((await restored.req(path + '?resourceVersion=' + encodeURIComponent(old.resourceVersion), { method: 'DELETE' })).status, 409);
  assert.equal((await restored.req(path, jsonInit('PATCH', { apiVersion: 'anotify/v1', kind: 'Capability', metadata: { name: 'm0-snapshot-aba', resourceVersion: old.resourceVersion, displayName: 'stale' } }))).status, 409);
  assert.equal(allFacts(restored.Mock), before);
  assert.deepEqual((await restored.req(path)).body, updated.body);
});

test('F3 report persistence retains real failure across explicit-mock and same-mode later attempts', async () => {
  const { persistReport } = await import('./e2e/fixtures/f3/f3-driver.mjs');
  const H = await import('./e2e/lib/harness.mjs');
  const { readFile } = await import('node:fs/promises');
  const directory = H.mkdtempTmp('anotify-f3-evidence-');
  try {
    const first = { id: 'evidence-probe', runId: 'unit', mode: 'real', attemptId: 'first', cwd: ROOT, sourceHash: 'fixture-source', checks: [], errors: ['ANOTIFY_BIN missing'] };
    const second = { ...first, mode: 'explicit-mock', attemptId: 'second', checks: ['fixture assertion'], errors: [] };
    const third = { ...second, attemptId: 'third', checks: [], errors: ['later mock failure'] };
    const firstPath = await persistReport(first, directory);
    const secondPath = await persistReport(second, directory);
    const thirdPath = await persistReport(third, directory);
    assert.deepEqual(JSON.parse(await readFile(firstPath, 'utf8')), first, 'original real missing-binary failure must not be overwritten');
    assert.deepEqual(JSON.parse(await readFile(secondPath, 'utf8')), second, 'same-mode next attempt must not overwrite earlier evidence');
    assert.deepEqual(JSON.parse(await readFile(thirdPath, 'utf8')), third);
    assert.equal(new Set([firstPath, secondPath, thirdPath]).size, 3);
  } finally { H.removeTmpDir(directory); }
});

// G1 red mode substitutes ONLY the four frozen mock seams from immutable fec025f
// in memory. Current UID/allocation code and the worktree are never reverted.
function g1Function(source, name) {
  const start = source.indexOf('\n\tfunction ' + name + '(');
  assert.ok(start >= 0, name + ' exists');
  const end = source.indexOf('\n\tfunction ', start + 1);
  assert.ok(end > start, name + ' has a bounded next function');
  return source.slice(start, end);
}
function g1Mock() {
  if (process.env.G1_BASELINE !== 'fec025f') return loadMock();
  const snapshot = execFileSync('git', ['show', 'fec025f:web/mock.js'], { cwd: ROOT, encoding: 'utf8', timeout: 10000 });
  let mockSrc = MOCK_SRC;
  for (const name of ['pbVersions', 'pbStatus', 'pbPlan', 'pbCommit']) mockSrc = mockSrc.replace(g1Function(mockSrc, name), g1Function(snapshot, name));
  return loadMock({ mockSrc });
}
function g1VersionFiles() {
  return playbookFiles({ edit: d => {
    d['playbook.yaml'].spec.values.properties.version = { type: 'integer', writeOnly: true };
    d['capabilities/review.yaml'].metadata.version = '{{values.version}}';
    d['capabilities/review.yaml'].spec.run.files['fixed.txt'] = '17';
  } });
}
const G1_PB = '/v1/namespaces/default/playbooks/project-chain';
test('G1 M1 sensitive version upgrade/from/to and implicit reuse refs stay masked without altering raw version/digest/actions', async () => {
  const { req, Mock } = g1Mock(); const files = g1VersionFiles(); await pbCreate(req, files);
  const first = await pbAction(req, 'install', { project: 'a', version: 17 }); assert.equal(first.status, 200);
  const raw = await pbAction(req, 'render', { project: 'a', version: 23 });
  const second = await pbAction(req, 'install', { project: 'a', version: 23 }); assert.equal(second.status, 200);
  const upgraded = second.body.upgraded.find(u => u.capability === 'a-review'); assert.ok(upgraded);
  assert.equal(upgraded.from, '***', 'old writeOnly version is masked in derived from');
  assert.equal(upgraded.to, '***', 'new writeOnly version is masked in derived to');
  assert.equal(upgraded.affects.sources, 1, 'unrelated integer fact is intact');
  assert.equal(second.body.valuesDigest, raw.body.valuesDigest);
  assert.equal(raw.body.capabilities[0].metadata.version, 23);
  const applied = Mock.state.capabilities.find(c => c.name === 'a-review');
  assert.equal(applied.version, 23); assert.equal(applied.spec.run.files['fixed.txt'], '17');
  const digest = applied.digest;
  const current = (await req(G1_PB)).body;
  const reusedFiles = pbRawEdit(files, d => { delete d['capabilities/review.yaml'].metadata.version; });
  assert.equal((await pbReplace(req, current, reusedFiles)).status, 200);
  const reuse = await pbAction(req, 'install', { project: 'a', version: 23 }); assert.equal(reuse.status, 200);
  assert.ok(reuse.body.skipped.capabilities.includes('***'), 'implicit reuse retains original sensitive identity');
  assert.ok(reuse.body.notes.every(n => n.code !== '***'), 'fixed note codes remain');
  assert.equal(Mock.state.capabilities.find(c => c.name === 'a-review').digest, digest);
  const copies = [second.body, reuse.body, (await req(G1_PB + '/installs/' + second.body.install.id)).body,
    (await req(G1_PB + '/installs/' + reuse.body.install.id)).body, ...Mock.state.playbookInstalls.map(i => i.receipt)];
  for (const copy of copies) { assert.equal(JSON.stringify(copy).includes('a-review@23'), false); assert.equal(JSON.stringify(copy).includes('a-review@17'), false); }
  // Identical non-secret integers MUST NOT be globally masked.
  const plainRun = loadMock(); const plainFiles = pbRawEdit(files, d => { delete d['playbook.yaml'].spec.values.properties.version.writeOnly; });
  await pbCreate(plainRun.req, plainFiles);
  await pbAction(plainRun.req, 'install', { project: 'a', version: 17 });
  const publicUpgrade = await pbAction(plainRun.req, 'install', { project: 'a', version: 23 });
  const publicRow = publicUpgrade.body.upgraded.find(u => u.capability === 'a-review');
  assert.equal(publicRow.from, 17); assert.equal(publicRow.to, 23);
});
test('G1 M2 each archived capability retains its own deep-copied policy/ref across schema/value change, old reuse/status/history', async () => {
  const { req, Mock } = g1Mock();
  const files = pbRawEdit(g1VersionFiles(), d => {
    d['playbook.yaml'].spec.values.properties.route = { type: 'string', writeOnly: true };
    d['capabilities/review.yaml'].spec.next = ['{{values.route}}'];
  });
  await pbCreate(req, files);
  const first = await pbAction(req, 'install', { project: 'a', version: 11, route: 'old-secret-route' }); assert.equal(first.status, 200);
  const oldRaw = plain(Mock.state.capabilities.find(c => c.name === 'a-review'));
  const secondFiles = pbRawEdit(files, d => {
    d['capabilities/review.yaml'].metadata.version = 12;
    d['capabilities/review.yaml'].spec.next = ['new-public-route'];
    delete d['playbook.yaml'].spec.values.properties.version.writeOnly;
    delete d['playbook.yaml'].spec.values.properties.route.writeOnly;
  });
  assert.equal((await pbReplace(req, (await req(G1_PB)).body, secondFiles)).status, 200);
  const second = await pbAction(req, 'install', { project: 'a', version: 12, route: 'public-value', env: 'stage' }); assert.equal(second.status, 200);
  const live = Mock.state.capabilities.find(c => c.name === 'a-review'), archive = live.versions.find(v => v.version === 11);
  assert.deepEqual(plain(archive.receiptPolicy), oldRaw.receiptPolicy, 'archive has ORIGINAL schema/template provenance');
  assert.equal(archive.receiptRef, oldRaw.receiptRef, 'archive has ORIGINAL display identity');
  assert.notStrictEqual(archive.receiptPolicy, live.receiptPolicy);
  assert.equal(archive.digest, oldRaw.digest); assert.deepEqual(plain(archive.spec), oldRaw.spec);
  const history = (await req(G1_PB + '/installs')).body;
  assert.ok(history.installs.find(g => g.valuesDigest === first.body.valuesDigest).capabilities.includes('***'));
  assert.ok(history.installs.find(g => g.valuesDigest === second.body.valuesDigest).capabilities.includes('a-review@12'));
  assert.equal(JSON.stringify((await req(G1_PB)).body.status).includes('old-secret-route'), false);
  const reuseFiles = pbRawEdit(secondFiles, d => { d['capabilities/review.yaml'].metadata.version = 11; });
  assert.equal((await pbReplace(req, (await req(G1_PB)).body, reuseFiles)).status, 200);
  const reuse = await pbAction(req, 'install', { project: 'a', version: 11, route: 'public-value', env: 'prod' }); assert.equal(reuse.status, 200);
  const u = reuse.body.unapplied.find(u => u.kind === 'capability'); assert.ok(u);
  assert.deepEqual(u.actual, ['***']); assert.deepEqual(u.declared, ['new-public-route']); assert.equal(u.ref, '***');
  assert.equal(JSON.stringify((await req(G1_PB + '/installs/' + reuse.body.install.id)).body).includes('old-secret-route'), false);
  assert.equal(Mock.state.capabilities.find(c => c.name === 'a-review').version, 12, 'reuse does not change pinned actual');
});
test('G1 M3 status masks sensitive-derived messages but preserves edit_capability/control and unrelated same-value identity', async () => {
  const { req } = g1Mock();
  const files = playbookFiles({ edit: d => {
    d['playbook.yaml'].spec.values.properties.route = { type: 'string', writeOnly: true };
    d['capabilities/review.yaml'].spec.next = ['{{values.route}}'];
    d['capabilities/fixer.yaml'].metadata.name = 'edit';
  } });
  await pbCreate(req, files);
  assert.equal((await pbAction(req, 'install', { project: 'a', route: 'edit' })).status, 200);
  const second = await pbAction(req, 'install', { project: 'a', route: 'missing-next' }); assert.equal(second.status, 200);
  const status = (await req(G1_PB)).body.status;
  assert.ok(status.items.some(i => i.name === 'edit'), 'unrelated literal resource name equal to secret stays navigable');
  assert.ok(status.conditions.every(c => ['Implemented', 'NodesAvailable', 'DownstreamResolved', 'Deployed'].includes(c.type)));
  assert.deepEqual(status.unapplied[0].actual, ['***']); assert.deepEqual(status.unapplied[0].declared, ['***']);
  assert.equal(status.unapplied[0].field, 'next'); assert.equal(status.ready, false);
  assert.equal(second.body.notes.find(n => n.code === 'routing_unapplied').code, 'routing_unapplied');
  // A missing sensitive next appears only inside a mixed condition message, not control metadata.
  const missing = loadMock(); await pbCreate(missing.req, files);
  await pbAction(missing.req, 'install', { project: 'a', route: 'edit-private-missing' });
  const mixed = (await missing.req(G1_PB)).body.status;
  assert.equal(mixed.conditions.find(c => c.type === 'DownstreamResolved').message, '***');
  assert.equal(mixed.conditions.find(c => c.type === 'DownstreamResolved').reason, 'NotFound');
});
test('G1 masked resource identifier is not an actual URL while valid identity and masked-version links stay valid', () => {
  const source = readFileSync(path.join(ROOT, 'web-src/pages/playbook.html'), 'utf8');
  /* manualAction 已随 status.blocker 下线，切片终点换成下一个顶层函数 */
  const start = source.indexOf('    function resourceLink('), end = source.indexOf('    function showUnapplied(', start);
  const ctx = vm.createContext({ el: (tag, cls, text) => ({ tag, cls, text }), scoped: (page, key, value) => `${page}.html?namespace=prod&${key}=${encodeURIComponent(value)}` });
  vm.runInContext(source.slice(start, end) + '\n globalThis.link = resourceLink;', ctx);
  for (const kind of ['capability', 'source']) assert.equal(ctx.link(kind, '***').href, undefined, 'masked identity must not become resource URL');
  assert.equal(ctx.link('capability', 'real-cap@***').href, 'capabilities.html?namespace=prod&name=real-cap');
  assert.equal(ctx.link('capability', 'real-cap@17').href, 'capabilities.html?namespace=prod&name=real-cap');
  assert.equal(ctx.link('source', 'real-source').href, 'source-detail.html?namespace=prod&name=real-source');
});

function loadFlowGraph() {
	const base = makeSandbox({});
	const ctx = vm.createContext(base.sandbox);
	vm.runInContext("globalThis.window = globalThis; globalThis.self = globalThis;", ctx);
	vm.runInContext(PARTIALS_SRC, ctx, { filename: "web/partials.js" });
	vm.runInContext(FLOGRAPH_SRC, ctx, { filename: "web/flograph.js" });
	return base.sandbox;
}

function loadFlowGraphAnimated() {
	const base = makeSandbox({});
	const ctx = vm.createContext(base.sandbox);
	vm.runInContext("globalThis.window = globalThis; globalThis.self = globalThis;", ctx);
	vm.runInContext(PARTIALS_SRC, ctx, { filename: "web/partials.js" });
	const timers = new Map();
	const animations = [];
	let seq = 0;
	base.sandbox.setTimeout = (fn, ms) => {
		seq += 1;
		timers.set(seq, { fn, ms });
		return seq;
	};
	base.sandbox.clearTimeout = (id) => timers.delete(id);
	base.sandbox.setInterval = () => {
		seq += 1;
		return seq;
	};
	base.sandbox.clearInterval = () => {};
	base.sandbox.document.createElementNS = (_ns, tag) => {
		const n = fakeNode(tag);
		if (tag === "path") {
			n.getTotalLength = () => 100;
			n.animate = () => {
				const anim = { onfinish: null, cancel() {} };
				animations.push(anim);
				return anim;
			};
		}
		return n;
	};
	vm.runInContext(FLOGRAPH_SRC, ctx, { filename: "web/flograph.js" });
	return {
		sandbox: base.sandbox,
		animations,
		advance(ms) {
			for (const [id, timer] of [...timers]) {
				if (timer.ms > ms) continue;
				timers.delete(id);
				timer.fn();
			}
		},
	};
}

function silkWalk(root, out = []) {
	for (const child of (root && root.children) || []) {
		out.push(child);
		silkWalk(child, out);
	}
	return out;
}

function silkEdge(host, from, to) {
	for (const g of silkWalk(host)) {
		if (!String(g.className).split(" ").includes("sl-edge")) continue;
		const core = g.children.find((c) => String(c.className).split(" ").includes("sl-core"));
		if (core && core.dataset.from === from && core.dataset.to === to) return { g, core };
	}
	return null;
}

function silkCard(host, id) {
	return silkWalk(host).find((n) => n.dataset && n.dataset.nodeId === id) || null;
}

function mountAnimatedChain(flow, beats) {
	const host = flow.sandbox.document.createElement("div");
	const api = flow.sandbox.FlowGraph.mount(host, {
		nodes: [
			{ id: "__trigger__", label: "deploy-hook", kind: "trigger", root: true },
			{ id: "a", label: "analyze", sub: "succeeded", kind: "succeeded" },
			{ id: "b", label: "test", sub: "succeeded", kind: "succeeded" },
		],
		edges: [
			{ from: "__trigger__", to: "a", port: "", times: 1, muted: false },
			{ from: "a", to: "b", port: "", times: 1, muted: false },
		],
		root: "__trigger__",
		beats,
		animate: true,
		t: stubT,
	});
	return { host, api, src: silkEdge(host, "__trigger__", "a") };
}

test('#1161 回放中源→首个能力边按调度描出：根拍 from:"" 归一到触发器，首节点等边画完才亮', () => {
	const flow = loadFlowGraphAnimated();
	const { host, api, src } = mountAnimatedChain(flow, [
		{ cap: "a", from: "", port: "", kind: "pipe" },
		{ cap: "b", from: "a", port: "", kind: "pipe" },
	]);
	assert.ok(src, '源边必须有 DOM（from __trigger__ → a）');
	const cardA = silkCard(host, "a");
	assert.equal(cardA.classList.contains("is-pre"), true, '回放起手：首个能力节点还没亮');
	assert.equal(src.core.dataset.animated, undefined, '回放起手：源边还没开始描');

	flow.advance(540);
	assert.equal(host.classList.contains("is-playing"), true, '第一拍出边时才刚到 0.6 拍');
	assert.equal(src.core.dataset.animated, "1", '源边被调度去描出（dashoffset 动画在跑）');
	assert.equal(src.g.classList.contains("is-on"), true, '边组先 is-on');
	assert.equal(src.core.hasAttribute("marker-end"), false, '箭头等线画完才出现');
	assert.equal(cardA.classList.contains("is-pre"), true, '线还没画完，首个能力节点不许点亮');
	assert.deepEqual(plain(api._debug.unmatchedFires()), [], '调度层没有「匹配不到边」的兜底点亮');

	flow.animations.at(-1).onfinish();
	assert.equal(src.core.hasAttribute("marker-end"), true, '画完才挂箭头');
	assert.equal(cardA.classList.contains("is-pre"), false, '边画完 → 首个能力节点点亮');
	assert.equal(cardA.classList.contains("is-in"), true);
	assert.equal(silkCard(host, "b").classList.contains("is-pre"), true, '下游仍在线后等着');

	flow.advance(540);
	const ab = silkEdge(host, "a", "b");
	assert.equal(ab.core.dataset.animated, "1", '能力→能力边照旧描出');
	assert.equal(silkCard(host, "b").classList.contains("is-pre"), true, '下游节点等它自己的边');
	flow.animations.at(-1).onfinish();
	assert.equal(silkCard(host, "b").classList.contains("is-pre"), false);
	assert.equal(host.classList.contains("is-playing"), false, '最后一拍画完才 settle');
	assert.equal(src.g.classList.contains("is-on"), true, 'settle 后源边仍在，无需刷新/重挂载');
	assert.equal(src.core.dataset.animated, "1");
	api.destroy();
});

test('#1161 根任务带 rerunOf / 单任务 trace 同样先画源边，重跑拍不抢源边', () => {
	const rerun = loadFlowGraphAnimated();
	const rerunChain = mountAnimatedChain(rerun, [
		{ cap: "a", from: "", port: "", kind: "failed" },
		{ cap: "a", from: "a", port: "", kind: "succeeded" },
		{ cap: "b", from: "a", port: "", kind: "pipe" },
	]);
	rerun.advance(540);
	assert.equal(rerunChain.src.core.dataset.animated, "1", '重跑形状的根拍同样描出源边');
	assert.equal(silkCard(rerunChain.host, "a").classList.contains("is-pre"), true, '线未画完不点首节点');
	assert.deepEqual(plain(rerunChain.api._debug.unmatchedFires()), [], '第一拍命中源边，兜底未被使用');
	rerun.animations.at(-1).onfinish();
	rerun.advance(540);
	assert.equal(silkEdge(rerunChain.host, "a", "b").core.dataset.animated, "1", '重跑拍之后的能力边照常描出');
	assert.deepEqual(plain(rerunChain.api._debug.unmatchedFires()), ["a->a"], '折叠视图下同一能力的重跑没有边可画 —— 兜底要点亮节点并留下可观测记录');
	rerunChain.api.replay();
	assert.deepEqual(plain(rerunChain.api._debug.unmatchedFires()), [], '重播从零开始，不背上一轮的兜底记录');
	rerunChain.api.destroy();

	const single = loadFlowGraphAnimated();
	const singleChain = mountAnimatedChain(single, [{ cap: "a", from: "", port: "", kind: "succeeded" }]);
	single.advance(540);
	assert.equal(singleChain.src.core.dataset.animated, "1", '单任务 trace 重播也要有源边动画');
	assert.equal(silkCard(singleChain.host, "a").classList.contains("is-pre"), true);
	single.animations.at(-1).onfinish();
	assert.equal(silkCard(singleChain.host, "a").classList.contains("is-pre"), false, '单拍：边画完才点亮唯一的能力节点');
	assert.equal(singleChain.host.classList.contains("is-playing"), false, '单拍也要能 settle，不会永久转圈');
	assert.equal(singleChain.src.g.classList.contains("is-on"), true);
	singleChain.api.destroy();
});

test('#934 纵向 silk 舞台能真的挂载并路由回边（EDGE_GAP 回归）', () => {
	const sandbox = loadFlowGraph();
	const host = sandbox.document.createElement("div");
	const nodes = [
		{ id: "__trigger__", label: "deploy-hook", kind: "trigger", root: true },
		{ id: "a", label: "analyze", sub: "succeeded", kind: "succeeded" },
		{ id: "b", label: "test", sub: "succeeded", kind: "succeeded" },
		{ id: "c", label: "report", sub: "failed", kind: "failed" },
	];
	const edges = [
		{ from: "__trigger__", to: "a" },
		{ from: "a", to: "b" },
		{ from: "b", to: "c" },
		{ from: "c", to: "a" },
	];
	const api = sandbox.FlowGraph.mount(host, {
		nodes,
		edges,
		root: "__trigger__",
		vertical: true,
		t: stubT,
	});
	const size = api._debug.contentSize();
	assert.ok(size.w > 0 && size.h > 0, `纵向舞台必须有几何：${JSON.stringify(size)}`);
	assert.equal(host.classList.contains("is-vertical"), true);
	assert.equal(api._debug.edges().length, edges.length);
	api.destroy();
});

test('#1104 carryZoom 把缩放与平移一起带回重建后的图，carryZoomState 给出可回传的视图状态', async () => {
	const sandbox = loadFlowGraph();
	const host = sandbox.document.createElement('div');
	const view = { userZoom: true, zoom: 1.6, left: 140, top: 24 };
	const api = sandbox.FlowGraph.mount(host, {
		nodes: [
			{ id: 'a', label: 'analyze', kind: 'succeeded' },
			{ id: 'b', label: 'test', kind: 'succeeded' },
		],
		edges: [{ from: 'a', to: 'b' }],
		t: stubT,
		carryZoom: view,
	});
	await new Promise(resolve => setTimeout(resolve, 5));
	assert.equal(api._debug.scale(), 1.6, '缩放按 carryZoom 恢复，不再被 fit 重置');
	assert.deepEqual(plain(api.carryZoomState()), view, '缩放与平移一起保住（重建前取的就是这份）');
	const snap = api.snapshotPositions();
	assert.equal(typeof snap.get, 'function', '快照能从实例上取到，页面不必自己摸 DOM');
	assert.equal(snap.size, 0, '空容器没有节点可描（fake DOM 里量不到 .wf-node）');
	const rect = { left: 10, top: 20, width: 238, height: 78 };
	const card = (dataset, expanded) => ({
		dataset,
		classList: { contains: c => expanded && c === 'is-expanded' },
		getBoundingClientRect: () => rect,
	});
	host.querySelectorAll = sel => (sel === '.wf-node' ? [card({ nodeId: 'node-a' }, false), card({ nodeId: 'node-b', cap: 'cap-b' }, true)] : []);
	host.querySelector = sel => (sel === '.flograph-sizer' ? { getBoundingClientRect: () => ({ width: 640 }) } : null);
	const keyed = api.snapshotPositions();
	assert.deepEqual([...keyed.keys()], ['node-a', 'cap-b'], '节点没有 data-cap 时用 data-node-id 当键，否则快照永远是空的');
	assert.equal(keyed.get('cap-b').expanded, true, '展开状态进快照（重建时才能恢复）');
	assert.equal(keyed.canvasW, 640);
	api.destroy();
});

test('#1104 主题重绘（_graphRebuild）把旧图的缩放/平移/展开状态并回重建参数', () => {
	const { sandbox } = loadMock({ graphs: true });
	const specs = [];
	sandbox.FlowGraph.mount = (host, spec) => {
		specs.push(spec);
		return {
			fit() {},
			replay() {},
			_debug: { animated: () => false },
			snapshotPositions: () => {
				const snap = new Map([['cap-a', { rects: [], expanded: true }]]);
				snap.canvasW = 900;
				return snap;
			},
			carryZoomState: () => ({ userZoom: true, zoom: 1.4, left: 120, top: 8 }),
		};
	};
	const task = name => ({
		metadata: { name },
		spec: { traceUID: 'trace_carry', parentTaskId: null, capability: { name: 'cap-a', version: 1 }, params: {} },
		status: { phase: 'succeeded', attempt: 1, maxAttempts: 1 },
	});
	const host = sandbox.document.createElement('div');
	sandbox.AnotifyGraphs.taskChain(host, { tasks: [task('tsk_carry_1')], t: stubT, animate: false });
	assert.equal(specs.length, 1);
	assert.equal(specs[0].flipFrom, undefined, '首挂载没有旧图可保位');
	host._graphRebuild();
	assert.equal(specs.length, 2, '主题重绘重挂一次');
	assert.equal(specs[1].flipFrom.size, 1, '重建带上了旧图快照');
	assert.deepEqual(plain(specs[1].carryZoom), { userZoom: true, zoom: 1.4, left: 120, top: 8 });
	assert.deepEqual([...specs[1].expandedCaps], ['cap-a'], '展开状态从旧图快照派生回来');
	host._graphRebuild();
	assert.deepEqual([...specs[2].expandedCaps], ['cap-a'], '再次重绘不重复累积 expandedCaps');
	assert.equal(specs[2].flipFrom.size, 1);
	const cap = sandbox.document.createElement('div');
	sandbox.AnotifyGraphs.capabilityFlow(cap, {
		src: { name: 'deploy-hook', kind: 'webhook' },
		topology: { nodes: [{ id: 'cap-a', label: 'cap-a', kind: 'pipe', entry: true }], edges: [] },
		t: stubT,
	});
	cap._graphRebuild();
	assert.deepEqual(plain(specs.at(-1).carryZoom), { userZoom: true, zoom: 1.4, left: 120, top: 8 }, '预览页（capabilityFlow）的重建也不掉状态');
	assert.equal(specs.at(-1).flipFrom.size, 1, '预览页重建同样带上快照');
});

test('#1104 trace 页刷新前从旧图取快照：重建走 flipFrom/carryZoom 而不是从零挂载', async () => {
	const run = await b2Page('trace', '?namespace=default&traceUID=trace_mock_t1');
	const mounted = run.get('trace-graph');
	assert.ok(mounted && mounted._graphSpec, '首屏已挂图');
	const snap = new Map([['analyze', { rects: [], expanded: false }]]);
	snap.canvasW = 820;
	const view = { userZoom: true, zoom: 1.5, left: 96, top: 12 };
	mounted._graph = { snapshotPositions: () => snap, carryZoomState: () => view };
	await run.get('trace-refresh').fire('click');
	await run.settle();
	const spec = run.get('trace-graph')._graphSpec;
	assert.equal(spec.flipFrom, snap, '重建参数带上了刷新前的节点位置/展开快照');
	assert.deepEqual(plain(spec.carryZoom), view, '缩放与平移跟着进新图');
});

test('G1 Silk pan defers capture for native clicks and retains horizontal/vertical drag suppression and cleanup', () => {
  const source = readFileSync(path.join(ROOT, 'web/flograph.js'), 'utf8');
  const start = source.indexOf('\t\tfunction onPointerDown(ev) {'), end = source.indexOf('\t\tconst onStopFollow', start);
  const listeners = new Map(), captured = [], released = [], classes = new Set();
  const target = { scrollLeft: 100, classList: { add: x => classes.add(x), remove: x => classes.delete(x) },
    setPointerCapture: id => captured.push(id), hasPointerCapture: id => captured.includes(id) && !released.includes(id), releasePointerCapture: id => released.push(id),
    addEventListener: (t, fn) => listeners.set(t, fn), removeEventListener: t => listeners.delete(t) };
  const ctx = vm.createContext({ scroll: target, window: target, followOff: false, dragMoved: false });
  vm.runInContext(source.slice(start, end) + '\n globalThis.down = onPointerDown;', ctx);
  const event = (x, y = 20) => ({ pointerType: 'mouse', button: 0, pointerId: 1, clientX: x, clientY: y, preventDefault() {} });
  ctx.down(event(50)); assert.equal(captured.length, 0, 'no capture before actual movement');
  listeners.get('pointermove')(event(52)); assert.equal(ctx.dragMoved, false); assert.equal(target.scrollLeft, 100);
  listeners.get('pointerup')(event(52)); assert.equal(listeners.size, 0);
  ctx.down(event(50)); listeners.get('pointermove')(event(30)); assert.equal(ctx.dragMoved, true);
  assert.equal(target.scrollLeft, 120); assert.equal(captured.length, 1);
  listeners.get('pointerup')(event(30)); assert.equal(released.length, 1); assert.equal(classes.size, 0); assert.equal(listeners.size, 0);
  ctx.down(event(50)); listeners.get('pointermove')(event(50, 50)); assert.equal(ctx.dragMoved, true, 'vertical node drag also suppresses navigation');
  listeners.get('pointercancel')(event(50, 50)); assert.equal(listeners.size, 0);
  const before = captured.length; ctx.down({ ...event(50), pointerType: 'touch' }); assert.equal(captured.length, before, 'native touch scrolling remains uncaptured');
});

function silkTextLayer() {
  const source = readFileSync(path.join(ROOT, 'web/flograph.js'), 'utf8');
  const start = source.indexOf('\tfunction silkFmtClock('), end = source.indexOf('\tfunction silkDurOf(', start);
  assert.ok(start > 0 && end > start, 'slice silkFmtClock → silkDurOf exists');
  const dict = {};
  for (const line of readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8').split('\n')) {
    const m = /^  (silk_meta_(?:run|ok|failed|pending|done_none|done)|silk_preview_done): '?([^']*)'?$/.exec(line);
    if (m) dict['graph.' + m[1]] = m[2];
  }
  const tt = (k, vars, d) => stubT(k, vars, dict[k] ?? d);
  const ctx = vm.createContext({});
  vm.runInContext(
    source.slice(start, end) +
      '\n globalThis.silkTally = silkTally; globalThis.silkRunMeta = silkRunMeta; globalThis.silkOutcome = silkOutcome;',
    ctx,
  );
  const text = (beats, totalSec) => {
    const tally = ctx.silkTally(beats);
    const meta = ctx.silkRunMeta(tally, tt, totalSec);
    const out = ctx.silkOutcome(false, tally, tt, meta);
    return { tally, meta: out.meta, done: out.done, cls: out.cls, reset: [...out.reset] };
  };
  return { source, ctx, tt, text };
}

const TERMINAL_PHASES = ['succeeded', 'failed', 'cancelled', 'abandoned'];
function cardPhases(sandbox, tasks) {
  return tasks.map((tk) => sandbox.Anotify.model.task(tk).phase);
}

test('#579 HUD 完成比与条前缀都按任务卡数、与回放拍同源（trace_mock_t1 = 4/7）', async () => {
  const { req, sandbox } = loadMock({ graphs: true });
  const G = sandbox.AnotifyGraphs;
  const [srcRes, capRes, edgeRes, trace] = await Promise.all([
    req('/v1/namespaces/default/sources'),
    req('/v1/namespaces/default/capabilities'),
    req('/v1/namespaces/default/edges'),
    req('/v1/namespaces/default/traces/trace_mock_t1'),
  ]);
  const src = srcRes.body.items.find((s) => s.metadata.name === 'deploy-hook');
  const topology = G.sourceTopology({ sources: [src], source: src, capabilities: capRes.body.items, edges: edgeRes.body.items });
  const host = sandbox.document.createElement('div');
  G.taskChain(host, { tasks: trace.body.tasks, baseGraph: topology, sourceLabel: 'deploy-hook', t: stubT, animate: false });
  const spec = host._mountSpec;
  assert.equal(spec.nodes.filter((n) => n.kind !== 'trigger' && n.kind !== 'pruned').length, 5,
    '有底图时节点按能力折叠（run-tests 两张卡 → 一个节点）—— 这正是按节点数会少算的现场');
  const cards = cardPhases(sandbox, trace.body.tasks);
  const open = cards.filter((p) => !TERMINAL_PHASES.includes(p)).length;
  assert.equal(cards.length, 7, 'fixture：7 张任务卡');
  assert.equal(open, 3, 'fixture：tsk_mock_5/6/7 还没结束');
  assert.equal(spec.beats.length, cards.length, '一拍一张卡');
  assert.deepEqual(spec.beats.map((b) => b.kind).sort(), ['end', 'end', 'end', 'failed', 'pipe', 'pipe', 'running'],
    '拍的 kind 走 kindForStatus，不是节点的 worst()');
  const { tally, meta, done } = silkTextLayer().text(spec.beats, spec.beats.length * 0.5);
  assert.deepEqual([tally.tasks, tally.closed, tally.failed, tally.pending], [7, 4, 1, 3]);
  assert.equal(meta, cards.length + ' 个任务 · 回放 3.5s · 1 个失败', '条前缀的任务数与「回放 3.5s」同源（7 拍 × 0.5s）');
  assert.equal(done, '回放结束 · ' + (cards.length - open) + '/' + cards.length + ' 个任务已结束 · 1 个失败',
    'HUD 完成比 = 页面上真实未结束的卡数（4/7），不是图节点数（4/5）');
});

test('#579 同一能力两拍（一失败一未完成）不折叠：条与 HUD 都按 2 张卡说话', () => {
  const { sandbox } = loadMock({ graphs: true });
  const task = (name, phase) => ({
    metadata: { name },
    spec: { traceUID: 'trace_dup_cap', parentTaskId: null, capability: { name: 'r', version: 1 }, params: {} },
    status: { phase, attempt: 1, maxAttempts: 1 },
  });
  const host = sandbox.document.createElement('div');
  sandbox.AnotifyGraphs.taskChain(host, {
    tasks: [task('tsk_dup_1', 'failed'), task('tsk_dup_2', 'pending')],
    baseGraph: { nodes: [{ id: 'r', label: 'r', kind: 'pipe' }], edges: [] },
    sourceLabel: 'hook',
    t: stubT,
    animate: false,
  });
  const spec = host._mountSpec;
  assert.equal(spec.nodes.filter((n) => n.id === 'r').length, 1, '染色仍按节点：一个能力一个点');
  assert.equal(spec.nodes.find((n) => n.id === 'r').kind, 'failed', '节点状态仍取 worst()');
  const { tally, meta, done } = silkTextLayer().text(spec.beats, spec.beats.length * 0.5);
  assert.deepEqual([tally.tasks, tally.closed, tally.pending], [2, 1, 1]);
  assert.equal(meta, '2 个任务 · 回放 1.0s · 1 个失败');
  assert.equal(done, '回放结束 · 1/2 个任务已结束 · 1 个失败', '分母 2、分子 1 —— 还有一张卡在 pending');
});

test('#579 六态分档走 kindForStatus：waiting_* 算未完成，取消/放弃算失败', () => {
  const { sandbox } = loadMock({ graphs: true });
  const phases = ['succeeded', 'failed', 'cancelled', 'abandoned', 'running', 'waiting_for_slot'];
  const tasks = phases.map((phase, i) => ({
    metadata: { name: 'tsk_phase_' + i },
    spec: { traceUID: 'trace_phases', parentTaskId: null, capability: { name: 'cap' + i, version: 1 }, params: {} },
    status: { phase, attempt: 1, maxAttempts: 1 },
  }));
  const host = sandbox.document.createElement('div');
  sandbox.AnotifyGraphs.taskChain(host, { tasks, t: stubT, animate: false });
  const spec = host._mountSpec;
  assert.deepEqual(spec.beats.map((b) => b.kind), ['end', 'failed', 'failed', 'failed', 'running', 'pipe'],
    '六态 → 三档视觉分组（succeeded=end；failed/cancelled/abandoned=failed；其余未结束）');
  const { tally, meta, done } = silkTextLayer().text(spec.beats, spec.beats.length * 0.5);
  assert.deepEqual([tally.tasks, tally.closed, tally.failed, tally.pending, tally.state], [6, 4, 3, 2, 'failed']);
  assert.equal(meta, '6 个任务 · 回放 3.0s · 3 个失败');
  assert.equal(done, '回放结束 · 4/6 个任务已结束 · 3 个失败');
});

test('#579 silk outcome keeps pending/running out of "all succeeded" and wires texts/lamps/done/replay', () => {
  const { source, ctx, tt, text } = silkTextLayer();
  const beats = (...kinds) => kinds.map((kind, i) => ({ cap: 'b' + i, from: '', port: '', kind }));
  const outcomeOf = (preview, prefix, ...kinds) => {
    const o = ctx.silkOutcome(preview, ctx.silkTally(beats(...kinds)), tt, prefix);
    return { ...o, reset: [...o.reset] };
  };
  assert.deepEqual(outcomeOf(false, '回放 0.5s', 'trigger', 'pipe'), {
    meta: '回放 0.5s · 1 个未完成', cls: 'is-warn', done: '回放结束 · 0/1 个任务已结束', reset: ['is-fail', 'is-warn'],
  });
  assert.deepEqual(outcomeOf(false, '回放 0.5s', 'end', 'running'), {
    meta: '回放 0.5s · 1 个未完成', cls: 'is-warn', done: '回放结束 · 1/2 个任务已结束', reset: ['is-fail', 'is-warn'],
  });
  assert.deepEqual(outcomeOf(false, '回放 0.5s', 'trigger', 'end', 'end'), {
    meta: '回放 0.5s · 全部成功', cls: '', done: '回放结束 · 2/2 个任务已结束', reset: ['is-fail', 'is-warn'],
  });
  assert.deepEqual(outcomeOf(false, '回放 0.5s', 'end', 'failed'), {
    meta: '回放 0.5s · 1 个失败', cls: 'is-fail', done: '回放结束 · 2/2 个任务已结束 · 1 个失败', reset: ['is-fail', 'is-warn'],
  });
  assert.deepEqual(outcomeOf(false, '回放 0.5s', 'trigger', 'end', 'pruned', 'pruned'), {
    meta: '回放 0.5s · 全部成功', cls: '', done: '回放结束 · 1/1 个任务已结束', reset: ['is-fail', 'is-warn'],
  });
  assert.deepEqual(outcomeOf(true, '预览', 'pipe', 'end'), {
    meta: '预览 · 预览完成', cls: '', done: '预览完成', reset: ['is-fail', 'is-warn'],
  });
  const none = text([], 0.5);
  assert.deepEqual([none.meta, none.done, none.cls, none.reset], ['0 个任务 · 回放 0.5s', '回放结束', '', ['is-fail', 'is-warn']]);
  assert.deepEqual([none.tally.tasks, none.tally.state], [0, 'ok']);
  const t = ctx.silkTally(beats('trigger', 'end', 'pipe', 'failed', 'pruned'));
  assert.deepEqual([t.closed, t.tasks, t.pending, t.state], [2, 3, 1, 'failed']);
  assert.deepEqual(Object.keys({ ...t }).sort(), ['closed', 'ended', 'failed', 'pending', 'state', 'tasks']);
  const withPrefix = (...kinds) => {
    const tally = ctx.silkTally(beats(...kinds));
    const meta = ctx.silkRunMeta(tally, tt, 2);
    const o = ctx.silkOutcome(false, tally, tt, meta);
    return { meta: o.meta, done: o.done, cls: o.cls, reset: [...o.reset] };
  };
  assert.deepEqual(withPrefix('trigger', 'end', 'end', 'end'), {
    meta: '3 个任务 · 回放 2.0s · 全部成功', cls: '', done: '回放结束 · 3/3 个任务已结束', reset: ['is-fail', 'is-warn'],
  });
  assert.deepEqual(withPrefix('trigger', 'end', 'pipe', 'pruned'), {
    meta: '2 个任务 · 回放 2.0s · 1 个未完成', cls: 'is-warn', done: '回放结束 · 1/2 个任务已结束', reset: ['is-fail', 'is-warn'],
  });
  assert.deepEqual(withPrefix('trigger', 'pruned'), {
    meta: '0 个任务 · 回放 2.0s', cls: '', done: '回放结束', reset: ['is-fail', 'is-warn'],
  });

  const settleStart = source.indexOf('\t\tconst barMetaFinal = outcome.meta;');
  const settleEnd = source.indexOf('\t\tconst barSpacer =', settleStart);
  assert.ok(settleStart > 0 && settleEnd > settleStart, 'settleBar slice exists');
  const settleCase = (...kinds) => {
    const added = [];
    const meta = { textContent: 'prefix' };
    const c = vm.createContext({
      outcome: ctx.silkOutcome(false, ctx.silkTally(beats(...kinds)), tt, 'prefix'),
      barMeta: meta,
      barDot: { classList: { add: (cls) => added.push(cls) } },
      barMetaPrefix: 'prefix',
    });
    vm.runInContext(source.slice(settleStart, settleEnd) + '\n globalThis.settleBar = settleBar;', c);
    c.settleBar(); c.settleBar();
    return { text: meta.textContent, added };
  };
  assert.deepEqual(settleCase('trigger', 'pipe'), { text: 'prefix · 1 个未完成', added: ['is-warn'] });
  assert.deepEqual(settleCase('trigger', 'end'), { text: 'prefix · 全部成功', added: [] });
  assert.deepEqual(settleCase('end', 'failed'), { text: 'prefix · 1 个失败', added: ['is-fail'] });

  const doneStart = source.indexOf('\t\tconst doneLabel = () =>');
  const doneEnd = source.indexOf('\n\t\tsetProgress(0);', doneStart);
  assert.ok(doneStart > 0 && doneEnd > doneStart, 'doneLabel slice exists');
  const doneLabelOf = (preview, ...kinds) => {
    const c = vm.createContext({ outcome: ctx.silkOutcome(preview, ctx.silkTally(beats(...kinds)), tt, 'prefix') });
    vm.runInContext(source.slice(doneStart, doneEnd).trimEnd() + '\n globalThis.doneLabel = doneLabel;', c);
    return c.doneLabel();
  };
  assert.equal(doneLabelOf(false, 'trigger', 'pipe'), '回放结束 · 0/1 个任务已结束');
  assert.equal(doneLabelOf(false, 'trigger', 'pruned'), '回放结束');
  assert.equal(doneLabelOf(true, 'pipe'), '预览完成');

  const replayStart = source.indexOf('\t\t\tif (barSettled) {');
  const replayClose = source.indexOf('\n\t\t\t}', replayStart);
  const replayEnd = replayClose + '\n\t\t\t}'.length;
  assert.ok(replayStart > 0 && replayClose > replayStart, 'replay branch slice exists');
  const replaySlice = source.slice(replayStart, replayEnd);
  const replayCase = (settled) => {
    const classes = new Set(['is-fail', 'is-warn']);
    const meta = { textContent: 'old conclusion' };
    const c = vm.createContext({
      barSettled: settled,
      barMeta: meta,
      barDot: { classList: { remove: (...cs) => cs.forEach((cls) => classes.delete(cls)) } },
      barMetaPrefix: 'running',
      outcome: ctx.silkOutcome(false, ctx.silkTally(beats('trigger', 'pipe')), tt, 'running'),
    });
    vm.runInContext(replaySlice, c);
    return { text: meta.textContent, classes: [...classes] };
  };
  assert.deepEqual(replayCase(false), { text: 'old conclusion', classes: ['is-fail', 'is-warn'] });
  assert.deepEqual(replayCase(true), { text: 'running', classes: [] });
});

test('G1 M3 condition provenance masks a private versioned-next derived name without masking equal public next or unrelated conditions', async () => {
  const { req } = g1Mock();
  const files = playbookFiles({ edit: d => {
    d['playbook.yaml'].spec.values.properties.route = { type: 'string', writeOnly: true };
    d['capabilities/review.yaml'].spec.next = ['{{values.route}}'];
    d['capabilities/fixer.yaml'].spec.next = ['masked-destination'];
  } });
  await pbCreate(req, files);
  const install = await pbAction(req, 'install', { project: 'a', route: 'masked-destination@17' }); assert.equal(install.status, 200);
  const status = (await req(G1_PB)).body.status;
  const downstream = status.conditions.find(c => c.type === 'DownstreamResolved');
  assert.equal(downstream.message, '***; 下游解析不到：masked-destination', 'only the private next-derived message is masked, not equal public identity');
  assert.equal(downstream.reason, 'NotFound'); assert.deepEqual(downstream.members, ['a-review', 'a-fixer']);
  assert.equal(status.conditions.find(c => c.type === 'Deployed').message.includes('***'), false, 'deployment facts do not derive from next');
});

// F3b2a locale registrations and aggregate anti-degeneration (original 141 retained).
test('F3b2a both locale suites register all twenty-four pages in each of four languages and retained interactions', async () => {
  const { casesFor, pageBatches } = await import('./e2e/fixtures/f3/f3-i18n-cases.mjs');
  const { PAGES, LANGS } = await import('./e2e/fixtures/f3/f3-driver.mjs');
  // 页面集新增 orphans（孤儿任务）与 release（安装详情）：快照跟着 PAGES 走，删页即红。
  assert.equal(pageBatches.flat().length, 24);
  for (const suite of ['i18n', 'i18n_coverage']) {
    const cases = casesFor(suite); assert.equal(new Set(cases.map(x => x.id)).size, cases.length);
    for (const lang of LANGS) {
      assert.deepEqual(cases.filter(x => x.lang === lang && x.pages).flatMap(x => x.pages), PAGES);
      assert.ok(cases.some(x => x.id === 'authenticated-login-' + lang));
      if (suite === 'i18n_coverage') for (const id of ['retained', 'resource-states', 'task-states', 'conflict-draft']) assert.ok(cases.some(x => x.id === id + '-' + lang));
    }
  }
});
test('F3b2a locale residue gate rejects nonempty Chinese leaks and Chinese-only Japanese wording', async () => {
  const { residue } = await import('./e2e/fixtures/f3/f3-i18n-cases.mjs');
  assert.deepEqual(residue('Overview\n已停用', 'en'), ['已停用']);
  assert.deepEqual(residue('Resumen\n通知接收', 'es'), ['通知接收']);
  assert.deepEqual(residue('概要 セキュリティ 已停用', 'ja'), ['已停用']);
  assert.deepEqual(residue('概要 セキュリティ', 'ja'), []);
});
test('F3b2a locale aggregate rejects missing pages, no-op checks, wrong mode/source/attempt/cwd and actual nonzero exits', async () => {
  const { validateLocaleEvidence: validate } = await import('./e2e/fixtures/f3/f3-i18n-runner.mjs');
  const expected = { suite:'i18n', id:'pages-en-1', runId:'test', attemptId:'a', cwd:process.cwd(), sourceHash:'hash', mode:'explicit-mock', authority:'explicit-mock', pages:['admin','keys'], lang:'en' };
  const meta = Object.fromEntries(Object.entries(expected).filter(([k]) => !['pages','lang'].includes(k)));
  const result = {...meta, ok:true, checks:2, report:{errors:[], pages:expected.pages.map(page => ({page,lang:'en',attempted:true,ok:true}))}};
  const exit = {...meta,exitCode:0,signal:null,timedOut:false};
  validate(meta,result,exit,expected);
  for(const key of ['cwd','sourceHash','mode','attemptId'])assert.throws(()=>validate({...meta,[key]:'wrong'},result,exit,expected));
  assert.throws(()=>validate(meta,{...result,checks:0},exit,expected));
  assert.throws(()=>validate(meta,{...result,report:{errors:[],pages:result.report.pages.slice(0,1)}},exit,expected));
  assert.throws(()=>validate(meta,result,{...exit,exitCode:1},expected));
  assert.throws(()=>validate(meta,{...result,report:{...result.report,errors:['mock 未实现 501']}},exit,expected));
});

// G2/L1: four finite regressions; the original 144 callbacks are unchanged.
test('G2 external archived private-version provenance masks separate consumer receipt/history but preserves pinned execution and public control', async () => {
  for (const privateVersion of [true, false]) {
    const { req, Mock } = loadMock();
    const files = pbRawEdit(g1VersionFiles(), d => {
      if (!privateVersion) delete d['playbook.yaml'].spec.values.properties.version.writeOnly;
    });
    await pbCreate(req, files);
    assert.equal((await pbAction(req, 'install', { project: 'a', version: 17 })).status, 200);
    assert.equal((await pbAction(req, 'install', { project: 'a', version: 23 })).status, 200);
    const cap = Mock.state.capabilities.find(c => c.name === 'a-review');
    const archive = cap.versions.find(v => v.version === 17);
    assert.equal(archive.receiptRef, privateVersion ? '***' : 'a-review@17');
    const execution = plain({ version: cap.version, digest: archive.digest, spec: archive.spec });
    const consumer = playbookFiles({ slug: 'archive-consumer', edit: d => {
      d['capabilities/review.yaml'].spec.next = ['a-review@17'];
    } });
    await pbCreate(req, consumer);
    const raw = await pbAction(req, 'render', { project: 'b' }, {}, 'archive-consumer');
    const install = await pbAction(req, 'install', { project: 'b' }, {}, 'archive-consumer');
    assert.equal(install.status, 200);
    const base = '/v1/namespaces/default/playbooks/archive-consumer';
    const expected = [privateVersion ? '***' : 'a-review@17'];
    assert.deepEqual(install.body.external, expected);
    const stored = Mock.state.playbookInstalls.find(i => i.id === install.body.install.id).receipt;
    const detail = (await req(base + '/installs/' + install.body.install.id)).body;
    const history = (await req(base + '/installs')).body;
    for (const receipt of [stored, detail]) assert.deepEqual(plain(receipt.external), expected);
    if (privateVersion) assert.equal(JSON.stringify([install.body, stored, detail, history]).includes('a-review@17'), false);
    assert.equal(raw.body.capabilities[0].spec.next[0], 'a-review@17');
    assert.equal(Mock.state.capabilities.find(c => c.name === 'b-review').spec.next[0], 'a-review@17');
    assert.deepEqual(plain({ version: cap.version, digest: archive.digest, spec: archive.spec }), execution);
  }
});

test('G2 Source whole-array/object and mixed target ancestor policies mask only derived status targets, keep raw params/public identity and unapplied control', async () => {
  const targetSchema = { type: 'object', properties: { capability: { type: 'string' }, params: { type: 'object', properties: { fixed: { type: 'integer' } } } } };
  for (const shape of ['array', 'object', 'mixed']) {
    const { req, Mock } = loadMock();
    const targets = [{ capability: 'a-review', params: { fixed: 17 } }];
    const files = playbookFiles({ edit: d => {
      if (shape === 'mixed') {
        d['playbook.yaml'].spec.values.properties.target = { ...targetSchema, writeOnly: true };
        d['sources/on-push.yaml'].spec.targets = ['{{values.target}}', { capability: 'a-review', params: { fixed: 17 } }];
      } else {
        d['playbook.yaml'].spec.values.properties.targets = { type: 'array', ...(shape === 'array' ? { writeOnly: true } : {}), items: { ...targetSchema, ...(shape === 'object' ? { writeOnly: true } : {}) } };
        d['sources/on-push.yaml'].spec.targets = '{{values.targets}}';
      }
    } });
    const values = { project: 'a', ...(shape === 'mixed' ? { target: targets[0] } : { targets }) };
    await pbCreate(req, files);
    const raw = await pbAction(req, 'render', values);
    const install = await pbAction(req, 'install', values); assert.equal(install.status, 200);
    const applied = plain(Mock.state.sources.find(s => s.name === 'a-push').targets);
    assert.deepEqual(applied, raw.body.sources[0].spec.targets);
    const status = (await req(G1_PB)).body.status;
    assert.deepEqual(status.items.find(i => i.kind === 'source').targets, shape === 'mixed' ? ['***', 'a-review'] : ['***']);
    assert.ok(status.items.some(i => i.kind === 'capability' && i.name === 'a-review'));
    const changed = { project: 'a', ...(shape === 'mixed' ? { target: { capability: 'a-fixer', params: { fixed: 23 } } } : { targets: [{ capability: 'a-fixer', params: { fixed: 23 } }] }) };
    const reused = await pbAction(req, 'install', changed); assert.equal(reused.status, 200);
    const next = (await req(G1_PB)).body.status;
    assert.deepEqual(next.items.find(i => i.kind === 'source').targets, shape === 'mixed' ? ['***', 'a-review'] : ['***']);
    assert.equal(next.unapplied[0].field, 'targets'); assert.equal(next.unapplied[0].reason, 'targets_unapplied');
    assert.deepEqual(plain(Mock.state.sources.find(s => s.name === 'a-push').targets), applied);
    const detail = (await req(G1_PB + '/installs/' + reused.body.install.id)).body;
    assert.deepEqual(detail.unapplied, reused.body.unapplied);
    // Receipt-wide equal-value masking is pre-existing; this card freezes that engine.
    // The new contract is private receipt provenance plus public STATUS/raw facts above.
    if (shape === 'mixed') assert.equal(reused.body.unapplied[0].actual[0], '***');
    else assert.deepEqual(reused.body.unapplied[0].actual, shape === 'array' ? '***' : ['***']);
  }
});

test('L1 retained exact password login validates known user/hash, preserves raw whitespace and AUTH1 identity/session/logout shape', async () => {
  const { req, Mock } = loadMock();
  const route = '/v1/auth/password/login';
  assert.deepEqual((await req('/v1/auth/logout', jsonInit('POST', {}))).body, { ok: true });
  for (const body of [{ username: 'nonexistent', password: 'mock-only-password' }, { username: 'demo', password: 'wrong' }, { username: 'demo', password: ' mock-only-password ' }, { username: 'demo', password: 42 }, {}]) {
    const r = await req(route, jsonInit('POST', body));
    assert.equal(r.status, typeof body.password === 'string' ? 401 : 400); assert.deepEqual(Object.keys(r.body), ['error']); assert.ok(r.body.error);
    assert.equal((await req('/v1/auth/me')).status, 401, 'wrong credentials never establish a session');
  }
  const login = await req(route, jsonInit('POST', { username: 'demo', password: 'mock-only-password' }));
  assert.equal(login.status, 200); assert.deepEqual(login.body, { ok: true });
  const me = (await req('/v1/auth/me')).body;
  assert.equal(me.username, 'demo'); assert.equal(me.displayName, 'demo'); assert.equal(me.role, 'admin');
  assert.equal(me.user, undefined); assert.equal(me.authenticated, undefined); assert.equal(me.kind, undefined);
  const updated = await req('/v1/auth/password', jsonInit('POST', { currentPassword: 'mock-only-password', newPassword: ' trailing-space ' })); assert.equal(updated.status, 200);
  await req('/v1/auth/logout', jsonInit('POST', {}));
  assert.equal((await req(route, jsonInit('POST', { username: 'demo', password: 'trailing-space' }))).status, 401);
  assert.equal((await req(route, jsonInit('POST', { username: 'demo', password: ' trailing-space ' }))).status, 200);
  assert.ok(Mock.state.auth.passwordHash);
});

async function l1Boot(response, search = '', pages = LOGIN_NEXT_PAGES) {
  const base = makeSandbox({ pathname: '/login.html', search, anotifyPages: pages, fetch: async () => {
    if (response instanceof Error) throw response;
    if (response === 'bad-json') return { status: 200, text: async () => 'not json', json: async () => { throw new SyntaxError('bad JSON'); } };
    return jsonResponse(response.body, response.status);
  } });
  const nodes = new Map();
  base.sandbox.document.getElementById = id => {
    if (!nodes.has(id)) nodes.set(id, Object.assign(fakeNode(), { value: '' }));
    return nodes.get(id);
  };
  base.sandbox.URLSearchParams = URLSearchParams;
  base.sandbox.performance = { now: () => 0 };
  base.sandbox.addEventListener = () => {};
  const source = readFileSync(path.join(ROOT, 'web-src/pages/login.html'), 'utf8');
  const script = source.slice(source.indexOf('{{define "script"}}')).match(/<script>([\s\S]*?)<\/script>/)[1];
  const ctx = vm.createContext(base.sandbox);
  vm.runInContext('globalThis.window = globalThis; globalThis.self = globalThis;', ctx);
  vm.runInContext(PARTIALS_SRC, ctx, { filename: 'web/partials.js' });
  vm.runInContext(script, ctx, { filename: 'web-src/pages/login.html' });
  await new Promise(resolve => setTimeout(resolve, 0));
  return base;
}
test('L1 actual login controller boots only valid canonical200 sessions through safeNEXT; 401/wrappers/invalid/network/JSON stay form', async () => {
  const user = { id: 'usr_mock_demo', username: 'demo', displayName: 'demo', role: 'admin', disabled: false, createdAt: 123 };
  const valid = await l1Boot({ status: 200, body: user }, '?next=nodes.html%3Fnamespace%3Dprod');
  assert.equal(valid.location.href, 'nodes.html?namespace=prod');
  assert.equal(valid.calls.length, 1, 'credentialed me probe needs no namespace bridge');
  assert.equal(valid.calls[0].path, '/v1/auth/me'); assert.equal(valid.calls[0].init.credentials, 'include');
  for (const next of ['https://evil.invalid', '//evil.invalid', 'unknown']) {
    assert.equal((await l1Boot({ status: 200, body: user }, '?next=' + encodeURIComponent(next))).location.href, 'index.html');
  }
  assert.equal((await l1Boot({ status: 200, body: user }, '?next=' + encodeURIComponent('nodes.html?bad=\\evil'))).location.href, 'nodes.html', 'existing safeNEXT drops only the unsafe query');
  for (const response of [{ status: 401, body: user }, { status: 201, body: user }, { status: 200, body: null }, { status: 200, body: { user } }, { status: 200, body: { authenticated: true } }, { status: 200, body: { username: 'demo' } }, { status: 200, body: { ...user, role: '' } }, 'bad-json', new TypeError('offline')]) {
    const anonymous = await l1Boot(response, '?authenticated=1&username=demo');
    assert.equal(anonymous.location.href, '', 'anonymous/failed probe must not claim login');
  }
});

test('#1267 登录回跳白名单只来自 window.AnotifyPages：partials 与登录页共用同一份表并保留查询串', async () => {
  const user = { id: 'usr_mock_demo', username: 'demo', displayName: 'demo', role: 'admin', disabled: false, createdAt: 123 };
  const deepLinks = [
    ['admin.html', '?section=users'],
    ['trace.html', '?traceUID=evt_probe&from=events'],
    ['sources.html', '?namespace=default&q=probe'],
    ['source-detail.html', '?namespace=default&name=src_probe'],
    ['capability.html', '?namespace=default&name=cap_probe'],
    ['release.html', '?namespace=default&id=pb_probe&release=rel_probe'],
    ['namespaces.html', '?from=issue-1267'],
    ['namespace.html', '?name=default&namespace=default'],
    ['node.html', '?namespace=default&id=node_probe'],
    ['orphans.html', '?namespace=default&age=600'],
    ['playbook.html', '?id=issue-fix'],
    ['playbooks.html', '?q=probe'],
  ];
  for (const [page, search] of deepLinks) {
    const { A, location } = loadAnotify({
      fetch: async () => jsonResponse({ message: 'unauthorized' }, 401),
      pathname: '/' + page,
      search,
      anotifyPages: LOGIN_NEXT_PAGES,
    });
    A.saveScope({ namespace: 'default' });
    await rejectsWith(A.api('/v1/namespaces/default/playbooks'));
    assert.equal(location.href, 'login.html?next=' + encodeURIComponent(page + search), 'loginHref ' + page);
    const run = await l1Boot({ status: 200, body: user }, '?next=' + encodeURIComponent(page + search));
    assert.equal(run.location.href, page + search, 'nextTarget ' + page);
  }
  const removed = await l1Boot({ status: 200, body: user }, '?next=' + encodeURIComponent('message.html?id=tsk_1'));
  assert.equal(removed.location.href, 'index.html?id=tsk_1');
  const noList = loadAnotify({
    fetch: async () => jsonResponse({ message: 'unauthorized' }, 401),
    pathname: '/playbook.html',
    search: '?id=issue-fix',
  });
  noList.A.saveScope({ namespace: 'default' });
  await rejectsWith(noList.A.api('/v1/namespaces/default/playbooks'));
  assert.equal(noList.location.href, 'login.html?next=' + encodeURIComponent('index.html?id=issue-fix'));
  const noLoginList = await l1Boot({ status: 200, body: user }, '?next=' + encodeURIComponent('playbook.html?id=issue-fix'), null);
  assert.equal(noLoginList.location.href, 'index.html?id=issue-fix');
});

test('#1267 partials 与登录页不再各自硬编码页面白名单', () => {
  assert.equal(/const PAGES = \[/.test(PARTIALS_SRC), false);
  const loginSrc = readFileSync(path.join(ROOT, 'web-src/pages/login.html'), 'utf8');
  assert.equal(loginSrc.includes('NEXT_MAP'), false);
  assert.match(PARTIALS_SRC, /window\.AnotifyPages/);
  assert.match(loginSrc, /window\.AnotifyPages/);
});

function loginControllerNode(id) {
	const node = fakeNode();
	node.id = id;
	node.value = "";
	const listeners = new Map();
	node.addEventListener = (type, fn) => {
		if (!listeners.has(type)) listeners.set(type, []);
		listeners.get(type).push(fn);
	};
	node.emit = (type, event = {}) => {
		for (const fn of listeners.get(type) || []) fn(event);
	};
	return node;
}

async function loginControllerBoot({ routes, storage = {}, locale, pk }) {
	const nodes = new Map();
	const preset = {
		"login-panel": "auth-panel",
		"signup-panel": "auth-panel hidden",
		"status-box": "auth-status hidden",
		"tab-login": "tab tab-btn active",
		"tab-signup": "tab tab-btn",
		"login-btn": "btn btn-primary auth-submit",
		"password-login-toggle": "btn btn-quiet auth-submit",
		"password-signup-panel": "hidden",
		"codes-modal": "hidden",
		"recovery-panel": "hidden",
	};
	for (const [id, cls] of Object.entries(preset)) {
		const node = loginControllerNode(id);
		node.className = cls;
		nodes.set(id, node);
	}
	const ensure = (id) => {
		if (!nodes.has(id)) nodes.set(id, loginControllerNode(id));
		return nodes.get(id);
	};
	const doc = fakeDocument();
	doc.getElementById = ensure;
	doc.querySelector = () => null;
	doc.querySelectorAll = () => [];
	const calls = [];
	const base = makeSandbox({
		pathname: "/login.html",
		storage,
		document: doc,
		anotifyPages: LOGIN_NEXT_PAGES,
		fetch: async (p, init) => {
			const key = String(p);
			calls.push(key);
			const handler = routes[key];
			if (typeof handler === "function") return await handler(p, init);
			if (handler instanceof Error) throw handler;
			if (!handler) return jsonResponse({ error: "not found" }, 404);
			return jsonResponse(handler.body, handler.status);
		},
	});
	base.sandbox.URLSearchParams = URLSearchParams;
	base.sandbox.performance = { now: () => 0 };
	base.sandbox.addEventListener = () => {};
	base.sandbox.atob = globalThis.atob;
	base.sandbox.btoa = globalThis.btoa;
	let PKC = function () {};
	if (pk === "platform") {
		PKC = Object.assign(function () {}, {
			getClientCapabilities: async () => ({ userVerifyingPlatformAuthenticator: true }),
		});
	} else if (pk === "no-platform") {
		PKC = Object.assign(function () {}, {
			getClientCapabilities: async () => ({ userVerifyingPlatformAuthenticator: false }),
		});
	} else if (pk === "legacy-platform") {
		PKC = Object.assign(function () {}, {
			isUserVerifyingPlatformAuthenticatorAvailable: async () => true,
		});
	} else if (pk === "legacy-no-platform") {
		PKC = Object.assign(function () {}, {
			isUserVerifyingPlatformAuthenticatorAvailable: async () => false,
		});
	}
	base.sandbox.PublicKeyCredential = PKC;
	base.sandbox.navigator.credentials = {
		create: async () => {
			throw new Error("unexpected webauthn create");
		},
		get: async () => {
			throw Object.assign(new Error("no prompt"), { name: "NotAllowedError" });
		},
	};
	if (locale) {
		const parsed = parseLocale(
			readFileSync(path.join(ROOT, "web-src/locales", locale + ".yaml"), "utf8"),
			locale,
		).entries;
		base.sandbox.AnotifyI18n = Object.fromEntries(
			[...parsed].map(([k, v]) => [k, v.value]),
		);
	}
	const source = readFileSync(path.join(ROOT, "web-src/pages/login.html"), "utf8");
	const script = source
		.slice(source.indexOf('{{define "script"}}'))
		.match(/<script>([\s\S]*?)<\/script>/)[1];
	const ctx = vm.createContext(base.sandbox);
	vm.runInContext("globalThis.window = globalThis; globalThis.self = globalThis;", ctx);
	vm.runInContext(PARTIALS_SRC, ctx, { filename: "web/partials.js" });
	vm.runInContext(script, ctx, { filename: "web-src/pages/login.html" });
	const flush = async (n = 6) => {
		for (let i = 0; i < n; i++) await new Promise((resolve) => setTimeout(resolve, 0));
	};
	await flush();
	return { nodes: ensure, calls, flush };
}

test("#1268 注册关闭的首访登录页不落注册 tab：隐藏注册入口并给出人话提示", async () => {
	const closedText = parseLocale(
		readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"),
		"zh-CN",
	).entries.get("login.status.registration_closed").value;
	const run = await loginControllerBoot({
		routes: {
			"/v1/auth/me": { status: 401, body: { error: "未登录" } },
			"/v1/auth/registration": { status: 200, body: { registration: "closed" } },
		},
		locale: "zh-CN",
	});
	assert.deepEqual(run.calls, ["/v1/auth/me", "/v1/auth/registration"]);
	assert.equal(run.nodes("login-panel").classList.contains("hidden"), false);
	assert.equal(run.nodes("signup-panel").classList.contains("hidden"), true);
	assert.equal(run.nodes("tab-signup").classList.contains("hidden"), true);
	assert.equal(run.nodes("tab-signup").disabled, true);
	assert.equal(run.nodes("signup-btn").disabled, true);
	assert.equal(run.nodes("password-signup-toggle").disabled, true);
	assert.equal(run.nodes("password-signup-btn").disabled, true);
	assert.equal(run.nodes("password-signup-panel").classList.contains("hidden"), true);
	assert.equal(run.nodes("status-box").classList.contains("hidden"), false);
	assert.equal(run.nodes("status-box").textContent, closedText);
	assert.equal(run.nodes("status-box").textContent.includes("registration_closed"), false);
	run.nodes("signup-btn").emit("click");
	run.nodes("password-signup-panel").emit("submit", { preventDefault() {} });
	await run.flush();
	assert.deepEqual(run.calls, ["/v1/auth/me", "/v1/auth/registration"]);
	assert.equal(run.nodes("status-box").textContent, closedText);
});

test("#1268 注册开放的首访仍默认落注册 tab，回访保持登录 tab", async () => {
	const routes = {
		"/v1/auth/me": { status: 401, body: { error: "未登录" } },
		"/v1/auth/registration": { status: 200, body: { registration: "open" } },
	};
	const fresh = await loginControllerBoot({ routes });
	assert.deepEqual(fresh.calls, ["/v1/auth/me", "/v1/auth/registration"]);
	assert.equal(fresh.nodes("signup-panel").classList.contains("hidden"), false);
	assert.equal(fresh.nodes("login-panel").classList.contains("hidden"), true);
	assert.equal(fresh.nodes("tab-signup").classList.contains("hidden"), false);
	assert.equal(fresh.nodes("tab-signup").disabled, undefined);
	const seen = await loginControllerBoot({
		routes,
		storage: { "anotify.login.seen": "1" },
	});
	assert.equal(seen.nodes("login-panel").classList.contains("hidden"), false);
	assert.equal(seen.nodes("signup-panel").classList.contains("hidden"), true);
});

test("#1268 注册状态探测失败时保持登录 tab，不隐藏注册入口也不猜", async () => {
	for (const registration of [
		new TypeError("offline"),
		{ status: 500, body: { error: "boom" } },
		{ status: 200, body: { registration: "weird" } },
	]) {
		const run = await loginControllerBoot({
			routes: {
				"/v1/auth/me": { status: 401, body: { error: "未登录" } },
				"/v1/auth/registration": registration,
			},
		});
		assert.deepEqual(run.calls, ["/v1/auth/me", "/v1/auth/registration"]);
		assert.equal(run.nodes("login-panel").classList.contains("hidden"), false);
		assert.equal(run.nodes("signup-panel").classList.contains("hidden"), true);
		assert.equal(run.nodes("tab-signup").classList.contains("hidden"), false);
		assert.equal(run.nodes("status-box").classList.contains("hidden"), true);
	}
});

test("#1268 迟到的 registration_closed 映射为人话并收掉注册入口", async () => {
	const closedText = parseLocale(
		readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"),
		"zh-CN",
	).entries.get("login.status.registration_closed").value;
	const run = await loginControllerBoot({
		locale: "zh-CN",
		routes: {
			"/v1/auth/me": { status: 401, body: { error: "未登录" } },
			"/v1/auth/registration": { status: 200, body: { registration: "open" } },
			"/v1/auth/register/options": { status: 403, body: { error: "registration_closed" } },
		},
	});
	run.nodes("new-username").value = "alice";
	run.nodes("signup-btn").emit("click");
	await run.flush();
	assert.ok(run.calls.includes("/v1/auth/register/options"));
	assert.equal(run.nodes("status-box").textContent, closedText);
	assert.equal(run.nodes("status-box").textContent.includes("registration_closed"), false);
	assert.equal(run.nodes("tab-signup").classList.contains("hidden"), true);
	assert.equal(run.nodes("signup-panel").classList.contains("hidden"), true);
	assert.equal(run.nodes("login-panel").classList.contains("hidden"), false);
	assert.equal(run.nodes("signup-btn").disabled, true);
});

test("#1268 密码注册遇到 registration_closed 同样映射人话并禁用入口", async () => {
	const closedText = parseLocale(
		readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"),
		"zh-CN",
	).entries.get("login.status.registration_closed").value;
	const run = await loginControllerBoot({
		locale: "zh-CN",
		routes: {
			"/v1/auth/me": { status: 401, body: { error: "未登录" } },
			"/v1/auth/registration": { status: 200, body: { registration: "open" } },
			"/v1/auth/password/register": { status: 403, body: { error: "registration_closed" } },
		},
	});
	run.nodes("new-username").value = "bob";
	run.nodes("signup-password").value = "Passw0rd!123";
	run.nodes("signup-password-confirm").value = "Passw0rd!123";
	run.nodes("password-signup-panel").emit("submit", { preventDefault() {} });
	await run.flush();
	assert.ok(run.calls.includes("/v1/auth/password/register"));
	assert.equal(run.nodes("status-box").textContent, closedText);
	assert.equal(run.nodes("status-box").textContent.includes("registration_closed"), false);
	assert.equal(run.nodes("tab-signup").classList.contains("hidden"), true);
	assert.equal(run.nodes("password-signup-btn").disabled, true);
	assert.equal(run.nodes("password-signup-panel").classList.contains("hidden"), true);
});

test("#1268 registration_closed 四语言都有非机器码文案", () => {
	for (const lang of LANGS) {
		const value = parseLocale(
			readFileSync(path.join(ROOT, "web-src/locales", lang + ".yaml"), "utf8"),
			lang,
		).entries.get("login.status.registration_closed")?.value;
		assert.ok(value && value.trim().length > 10, lang + " 缺少 registration_closed 人话文案");
		assert.equal(value.includes("registration_closed"), false, lang + " 文案不得是机器码");
	}
});

test("#1268 mock 提供注册状态端点供登录页探测", async () => {
	const { req } = loadMock();
	const r = await req("/v1/auth/registration");
	assert.equal(r.status, 200);
	assert.deepEqual(r.body, { registration: "open" });
});

test("#1269 没有平台认证器时「用密码登录」升为主按钮，有认证器或探测失败保持次要", async () => {
	const routes = {
		"/v1/auth/me": { status: 401, body: { error: "未登录" } },
		"/v1/auth/registration": { status: 200, body: { registration: "open" } },
	};
	for (const pk of ["no-platform", "legacy-no-platform"]) {
		const run = await loginControllerBoot({ routes, pk });
		const toggle = run.nodes("password-login-toggle");
		assert.equal(toggle.classList.contains("btn-primary"), true, pk + " 无平台认证器应升为主按钮");
		assert.equal(toggle.classList.contains("btn-quiet"), false, pk + " 主按钮不再挂次要样式");
	}
	for (const pk of ["platform", "legacy-platform", undefined]) {
		const run = await loginControllerBoot({ routes, pk });
		const toggle = run.nodes("password-login-toggle");
		assert.equal(toggle.classList.contains("btn-quiet"), true, String(pk) + " 保持次要入口");
		assert.equal(toggle.classList.contains("btn-primary"), false, String(pk) + " 不抢主按钮");
	}
});

test("#1269 Passkey 登录失败文案同时指出「用密码登录」与恢复码", async () => {
	const routes = {
		"/v1/auth/me": { status: 401, body: { error: "未登录" } },
		"/v1/auth/registration": { status: 200, body: { registration: "open" } },
		"/v1/auth/login/options": {
			status: 200,
			body: { publicKey: { challenge: "AAAA", timeout: 60000 } },
		},
	};
	const fallback = await loginControllerBoot({ routes, pk: "no-platform" });
	fallback.nodes("login-btn").emit("click");
	await fallback.flush(20);
	const fallbackText = fallback.nodes("status-box").textContent;
	assert.ok(fallbackText.includes("用密码登录"), fallbackText);
	assert.ok(fallbackText.includes("恢复码"), fallbackText);
	assert.equal(fallback.nodes("password-login-toggle").classList.contains("btn-primary"), true);
	for (const lang of LANGS) {
		const entries = parseLocale(
			readFileSync(path.join(ROOT, "web-src/locales", lang + ".yaml"), "utf8"),
			lang,
		).entries;
		const label = entries.get("login.password.toggle").value;
		for (const key of ["cancelled_login", "timeout_login", "no_authenticator_login", "uncertain_login"]) {
			const value = entries.get("login.status." + key)?.value;
			assert.ok(value && value.includes(label), `${lang} ${key} 应点名「${label}」`);
		}
		for (const key of ["no_authenticator_login", "uncertain_login"]) {
			const value = entries.get("login.status." + key).value;
			assert.match(value, /恢复码|recovery code|リカバリーコード|código de recuperación/, `${lang} ${key} 保留恢复码出路`);
		}
	}
	const localized = await loginControllerBoot({ routes, pk: "no-platform", locale: "zh-CN" });
	localized.nodes("login-btn").emit("click");
	await localized.flush(20);
	const expected = parseLocale(
		readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"),
		"zh-CN",
	).entries.get("login.status.no_authenticator_login").value;
	assert.equal(localized.nodes("status-box").textContent, expected);
	localized.nodes("password-login-toggle").emit("click");
	assert.equal(localized.nodes("password-login-toggle").classList.contains("btn-primary"), true);
});

// F3b2b: last two suites — truthful 384-view registry, retained UX19–23 and
// aggregate rules that cannot be satisfied by a partial or retried run.
test('F3b2b ui_shift registers every one of the 384 page views exactly once with an anonymous login view', async () => {
  const { casesFor, registeredViews } = await import('./e2e/fixtures/f3/f3-ui-cases.mjs');
  const { PAGES, LANGS, THEMES, VIEWPORTS, KEY_PAGES, MATRIX_VIEWS } = await import('./e2e/fixtures/f3/f3-ui-helper.mjs');
  assert.deepEqual(PAGES.map(x => x), ['404','admin','capabilities','capability','cli-auth','docs','events','index','keys','login','task','namespace','namespaces','node','nodes','orphans','passkey-enroll','playbook','playbooks','release','security','source-detail','sources','trace']);
  assert.deepEqual(LANGS.map(x => x), ['zh-CN','en','ja','es']);
  assert.deepEqual(THEMES.map(x => x), ['light','dark']);
  assert.deepEqual(Object.keys(VIEWPORTS), ['desktop','mobile']);
  assert.equal(VIEWPORTS.desktop.width, 1440); assert.equal(VIEWPORTS.mobile.width, 390);
  const cases = casesFor('ui_shift');
  assert.equal(new Set(cases.map(x => x.id)).size, cases.length, 'unique registered ids');
  const grid = cases.filter(x => x.kind === 'grid');
  const cells = grid.flatMap(c => c.pages.map(page => [page, c.lang, c.theme, c.viewport].join('|')));
  assert.equal(cells.length, MATRIX_VIEWS, '384 registered matrix views');
  assert.equal(new Set(cells).size, 384, 'no duplicated page/lang/theme/viewport cell');
  for (const lang of LANGS) for (const theme of THEMES) for (const viewport of Object.keys(VIEWPORTS)) {
    const slice = grid.filter(c => c.lang === lang && c.theme === theme && c.viewport === viewport);
    assert.deepEqual(slice.flatMap(c => c.pages).sort(), PAGES.slice().sort(), `complete page coverage for ${lang}/${theme}/${viewport}`);
  }
  assert.equal(registeredViews('ui_shift').matrix, 384);
  // login is a genuine guest form view in the matrix (no session), and never a duplicate of index.
  const loginViews = grid.filter(c => c.pages.includes('login')).length;
  assert.equal(loginViews, 16, 'login is registered in all sixteen lang/theme/viewport combinations');
  const shotsIds = cases.filter(c => c.kind === 'shots').map(c => c.id);
  assert.equal(new Set(shotsIds).size, shotsIds.length, 'one shot case per key page, no duplicate/index stand-in');
  assert.ok(!shotsIds.some(id => grid.some(c => c.id === id)), 'shot cases never reuse matrix ids');
  assert.deepEqual(cases.filter(c => c.kind === 'shots').map(c => c.page), KEY_PAGES.map(x => x));
  for (const c of cases.filter(c => c.kind === 'shots')) assert.equal(c.views, 4, 'each key page shot case covers 4 views');
  assert.ok(cases.some(c => c.id === 'shift-lang-hint') && cases.some(c => c.id === 'shift-scope-slot') && cases.some(c => c.id === 'shift-collapsed'));
  assert.ok(cases.some(c => c.id === 'interact-namespace-switch') && cases.some(c => c.id === 'interact-dialogs') && cases.some(c => c.id === 'guards-guest'));
});
test('F3b2b ux_regression_19_23 retains the UX19–23 behaviours minus the retired push ones, guards and the exact password form', async () => {
  const { casesFor, registeredViews } = await import('./e2e/fixtures/f3/f3-ui-cases.mjs');
  const cases = casesFor('ux_regression_19_23');
  const ids = cases.map(c => c.id);
  assert.equal(new Set(ids).size, ids.length);
  for (const id of ['ux19-member-admin','ux21-authme-identity','ux22-passkey-empty-enrollment','ux23-no-push-surface','retained-guards','retained-login-form'])
    assert.ok(ids.includes(id), 'registered retained case ' + id);
  assert.ok(cases.filter(c => c.id.startsWith('ux19') || c.id.startsWith('ux2')).every(c => c.views === 1));
  assert.ok(registeredViews('ux_regression_19_23').views >= 10);
  const source = readFileSync(path.join(ROOT, 'scripts/e2e/fixtures/f3/f3-ui-cases.mjs'), 'utf8')
    + readFileSync(path.join(ROOT, 'scripts/e2e/fixtures/f3/f3-ui-helper.mjs'), 'utf8');
  // Genuine wire/DOM facts, not "element exists" theatre.
  for (const needle of ['role, "member"', 'f3-guest', 'login-panel', 'auth/me'])
    assert.ok(source.includes(needle), 'case body keeps genuine fact: ' + needle);
  assert.equal(/"skip"|skipped:|test\.skip/.test(source), false, 'no skip path in the retained UX cases');
});
test('F3b2b aggregate rejects wrong authority/epoch/cwd/attempt, duplicate cells, missing views, deadlines and no-op greens', async () => {
  const { validateUiEvidence: validate } = await import('./e2e/fixtures/f3/f3-ui-runner.mjs');
  const expected = { suite:'ui_shift', id:'grid-en-dark-mobile-1', runId:'test', attemptId:'a', cwd:process.cwd(), sourceHash:'hash', mode:'explicit-mock', authority:'explicit-mock', views:2, pages:['admin','capabilities'], lang:'en', theme:'dark', viewport:'mobile' };
  const meta = Object.fromEntries(Object.entries(expected).filter(([k]) => !['views','pages','lang','theme','viewport'].includes(k)));
  const pages = expected.pages.map(page => ({ page, lang:'en', theme:'dark', viewport:'mobile', attempted:true, ok:true }));
  const result = { ...meta, ok:true, checks:2, report:{ errors:[], pages } };
  const exit = { ...meta, exitCode:0, signal:null, timedOut:false };
  validate(meta, result, exit, expected);
  for (const key of ['cwd','sourceHash','mode','attemptId','runId','authority']) assert.throws(() => validate({ ...meta, [key]: 'wrong' }, result, exit, expected), undefined, 'wrong ' + key + ' must fail');
  assert.throws(() => validate(meta, { ...result, checks:0 }, exit, expected), undefined, 'no-op green rejected');
  assert.throws(() => validate(meta, { ...result, report:{ errors:[], pages: pages.slice(0,1) } }, exit, expected), undefined, 'missing view rejected');
  assert.throws(() => validate(meta, { ...result, report:{ errors:[], pages:[...pages, pages[0]] } }, exit, expected), undefined, 'duplicate matrix cell rejected');
  assert.throws(() => validate(meta, { ...result, report:{ errors:['mock 未实现 501'], pages } }, exit, expected), undefined, 'unknown501/console error rejected');
  assert.throws(() => validate(meta, { ...result, ok:false, error:'boom' }, exit, expected), undefined, 'failed case rejected');
  assert.throws(() => validate(meta, result, { ...exit, exitCode:1 }, expected), undefined, 'nonzero child exit rejected');
  assert.throws(() => validate(meta, result, { ...exit, timedOut:true }, expected), undefined, 'deadline-truncated case rejected');
  assert.throws(() => validate(meta, result, { ...exit, signal:'SIGTERM' }, expected), undefined, 'signal-terminated case rejected');
  assert.throws(() => validate({ ...meta, cwd: '/tmp' }, result, exit, expected), undefined, 'wrong cwd cannot pass');
});

const L1D_USER = { id: 'usr_mock_demo', username: 'demo', displayName: 'demo', role: 'admin', disabled: false, createdAt: 123 };
test('L1D AUTH1 cookie-only exact canonical six-field me and anonymous JSON error', async () => {
  const { sandbox, req } = loadMock();
  const me = await req('/v1/auth/me');
  assert.equal(me.status, 200);
  assert.deepEqual(Object.keys(me.body).sort(), Object.keys(L1D_USER).sort());
  assert.equal(me.body.disabled, false); assert.equal(typeof me.body.createdAt, 'number');
  sandbox.document.cookie = 'session=alias; other=ignored';
  const anon = await sandbox.fetch('/v1/auth/me', { headers: { Authorization: 'Bearer mock-key' }, credentials: 'include' });
  assert.equal(anon.status, 401); assert.equal(anon.headers.get('Content-Type'), 'application/json; charset=utf-8');
  assert.equal(await anon.text(), '{"error":"未登录"}');
});
test('L1D AUTH1 password exact 400 401 429 error and RAW success cookie without aliases', async () => {
  const { sandbox, req } = loadMock(); const route='/v1/auth/password/login';
  await req('/v1/auth/logout', jsonInit('POST', {}));
  for (const body of [{}, { username:'demo', passwordAlias:'mock-only-password' }, { username:'demo', password:42 }]) {
    const r=await req(route,jsonInit('POST',body)); assert.equal(r.status,400); assert.deepEqual(Object.keys(r.body),['error']);
  }
  const bad=await req(route,jsonInit('POST',{username:'demo',password:' mock-only-password '}));
  assert.equal(bad.status,401); assert.deepEqual(Object.keys(bad.body),['error']);
  const good=await sandbox.fetch(route,jsonInit('POST',{username:' demo ',password:'mock-only-password'}));
  assert.equal(good.status,200); assert.deepEqual(plain(await good.json()),{ok:true});
  assert.match(good.headers.get('Set-Cookie'), /^anotify_session=[^;]+; Path=\/; HttpOnly; SameSite=Lax;/);
  assert.equal((await req('/v1/auth/me')).status,200);
  let limited;
  for(let n=0;n<10;n++) limited=await sandbox.fetch(route,jsonInit('POST',{username:'DEMO',password:'wrong'}));
  assert.equal(limited.status,429); assert.ok(Number(limited.headers.get('Retry-After'))>0);
  assert.deepEqual(plain(await limited.json()),{error:'请求过于频繁，请稍后再试'});
});
test('L1D AUTH1 startup only enabled canonical six fields and visible honest unhealthy error', async () => {
  const valid=await l1Boot({status:200,body:L1D_USER}); assert.equal(valid.location.href,'index.html');
  for(const body of [{...L1D_USER,disabled:true},{...L1D_USER,id:undefined},{...L1D_USER,createdAt:'123'},{...L1D_USER,authenticated:true}]) {
    const b=await l1Boot({status:200,body}); assert.equal(b.location.href,''); assert.ok(b.sandbox.document.getElementById('status-box').textContent.trim());
  }
  for(const response of [{status:503,body:{error:'unhealthy'}},'bad-json',new TypeError('Failed to fetch')]) {
    const b=await l1Boot(response); assert.equal(b.location.href,''); assert.ok(b.sandbox.document.getElementById('status-box').textContent.trim());
  }
  const anon=await l1Boot({status:401,body:{error:'未登录'}}); assert.equal(anon.location.href,''); assert.equal(anon.sandbox.document.getElementById('status-box').textContent,'');
});
test('L1D AUTH1 postJSON keeps exact identity error and status without resource message fallback', async () => {
  const source=readFileSync(path.join(ROOT,'web-src/pages/login.html'),'utf8');
  const start=source.indexOf('async function postJSON(');
  const fn=source.slice(start,source.indexOf('// 登录成功后跳回'));
  for(const [status,body,message] of [[401,{error:'raw identity error'},'raw identity error'],[429,{error:'retry identity'},'retry identity'],[400,{kind:'Status',message:'wrong-domain'},'HTTP 400'],[400,{error:'auth: 内部前缀错误'},'内部前缀错误']]) {
    const {ctx}=loadAnotify({pathname:'/login.html',fetch:async()=>jsonResponse(body,status)});
    vm.runInContext(fn,ctx);
    await assert.rejects(vm.runInContext("postJSON('/v1/auth/password/login',{})",ctx),e=>e.message===message&&e.status===status);
  }
});


// E1a: only loadErrorNode's decoded message leaf is raw; UI chrome stays translated.
// #378：错误分级后的 DOM = [标题, 下一步提示, (raw span), (requestId), 动作区]。
// 断言全部改成找属性锚点（data-err-action / data-raw-content），不再数下标 ——
// 数下标正是旧断言跟着文案漂的原因。
const errActions = (box) => box.children[box.children.length - 1];
const errAction = (box, name) => {
  const host = errActions(box);
  return host.children.find((n) => n.getAttribute('data-err-action') === name) || null;
};
const errText = (node) => node.children.reduce((acc, n) => acc + ' ' + errText(n), node.textContent || '').replace(/\s+/g, ' ').trim();

test('E1a loadErrorNode retains the actual rejected Status.message in one independent raw span', async () => {
  const message = 'E1a unique Status sentinel: targets must be an array';
  const { A } = loadAnotify({ fetch: async () => jsonResponse({ kind: 'Status', message, reason: 'invalid_values' }, 400) });
  let error;
  try { await A.api('/v1/namespaces/prod/playbooks/e1a/render', jsonInit('POST', {})); } catch (e) { error = e; }
  assert.equal(error.status, 400); assert.equal(error.message, message);
  const box = A.loadErrorNode(error, () => {});
  const raw = box.children.filter(n => n.hasAttribute('data-raw-content'));
  assert.equal(raw.length, 1, 'decoded Status.message must not disappear behind a generic HTTP heading');
  assert.equal(raw[0].tagName, 'SPAN'); assert.equal(raw[0].textContent, message);
  assert.equal(box.hasAttribute('data-raw-content'), false);
  assert.equal(box.children[0].hasAttribute('data-raw-content'), false);
  // #378：400 是「请求没被接受」，不是「服务端错误」；页面上不出现裸 HTTP 码。
  assert.equal(box.children[0].textContent, '载入失败：请求没有被接受');
  assert.doesNotMatch(errText(box), /HTTP|\b4\d\d\b|\b5\d\d\b/, 'no bare HTTP status in the visible copy: ' + errText(box));
  // 机器事实进「复制详情」，不进标题。
  assert.ok(errAction(box, 'copy'), 'rejected error keeps a copy-details action');
  assert.ok(errAction(box, 'retry'), 'rejected error keeps the retry affordance when the caller passes one');
});

test('E1a loadErrorNode HTML-like/special-character message is text only, never whole error reflection', () => {
  const { A } = loadAnotify();
  const message = '原文 <img src=x onerror="window.e1aInjected=1"> & < > " \' E1a';
  const error = { status: 400, message, url: 'private-url', stack: 'private-stack', params: 'private-params',
    get headers() { throw new Error('headers must not be inspected'); },
    toString() { throw new Error('whole error must not be serialized'); } };
  const box = A.loadErrorNode(error);
  const raw = box.children.find(n => n.hasAttribute('data-raw-content'));
  assert.ok(raw); assert.equal(raw.tagName, 'SPAN'); assert.equal(raw.textContent, message);
  assert.equal(raw.children.length, 0); assert.equal(raw.innerHTML, undefined);
  assert.equal(box.children[0].textContent.includes(message), false);
  assert.equal(box.children.map(n => n.textContent).join(' ').includes('private-'), false);
});

for (const lang of ['zh-CN', 'en', 'ja', 'es']) {
  test('E1a loadErrorNode four-language translated heading/retry retains raw sentinel: ' + lang, () => {
    const { A, ctx, sandbox } = loadAnotify();
    vm.runInContext(readFileSync(path.join(ROOT, 'web/i18n.' + lang + '.js'), 'utf8'), ctx);
    const dict = sandbox.AnotifyI18n;
    const message = 'E1a 中文 raw sentinel <b>原样</b> & "';
    const box = A.loadErrorNode({ status: 400, message }, () => {});
    assert.equal(box.children[0].textContent, dict['common.load_failed_prefix'] + dict['common.err.title.rejected']);
    assert.equal(box.children[1].textContent, dict['common.err.hint.rejected']);
    const raw = box.children.filter(n => n.hasAttribute('data-raw-content'));
    assert.equal(raw.length, 1);
    assert.equal(raw[0].tagName, 'SPAN');
    assert.equal(raw[0].textContent, message);
    const retry = errAction(box, 'retry');
    assert.ok(retry, 'retry action exists');
    assert.equal(retry.textContent, dict['common.retry']);
    assert.ok(errAction(box, 'copy'), 'copy-details action exists');
    for (const n of [box, box.children[0], box.children[1], retry]) assert.equal(n.hasAttribute('data-raw-content'), false);
    if (lang === 'en' || lang === 'es') assert.doesNotMatch(box.children[0].textContent + box.children[1].textContent + retry.textContent, /[\u3400-\u9fff]/);
  });
}

test('E1a loadErrorNode 404 routes to the shared not-found component (#576)', () => {
  const { A } = loadAnotify();

  // ① 不传 kind/name（面板内调用）：仍然是「找不到」，不是「载入失败」，服务端原文不上屏。
  const bare = A.loadErrorNode({ status: 404, message: 'source not found' }, () => {});
  assert.equal(bare.getAttribute('data-not-found'), 'missing');
  assert.doesNotMatch(textOf(bare), /载入失败|source not found/, 'no load-failed wording, no raw server text: ' + textOf(bare));
  const bareBack = attrNode(bare, 'data-notfound-action', 'back');
  assert.ok(bareBack, '404 always offers a way back to the list');
  assert.equal(attrNode(bare, 'data-err-action', 'copy'), null, '404 has no machine facts worth copying');
  assert.equal(attrNode(bare, 'data-err-action', 'retry'), null, '404 has nothing to retry');

  // ② 带 kind/name：标题是「找不到X「名字」」，名字是用户数据（<code> + data-raw-content）。
  const box = A.loadErrorNode(
    { status: 404, message: 'capability not found', requestId: 'rid-404' },
    () => {},
    { kind: '能力', name: 'nope-cap', namespace: 'prod', back: 'capabilities.html?namespace=prod', backLabel: '返回能力列表' },
  );
  assert.equal(box.getAttribute('data-not-found'), 'missing');
  const title = findNode(box, n => n.className === 'empty-title');
  assert.ok(title, '标题是 .empty-title（统一组件，不是分级错误的 <p>）');
  const titleParts = (title.children || []).map(n => n.textContent || '');
  assert.equal(titleParts[0], '找不到能力「');
  assert.equal(titleParts[titleParts.length - 1], '」');
  const name = (title.children || []).find(n => n.tagName === 'CODE');
  assert.ok(name, '名字用 <code> 单独成节点（可省略、是用户数据）');
  assert.equal(name.textContent, 'nope-cap');
  assert.ok(name.hasAttribute('data-raw-content'));
  assert.equal(textOf(box).includes('capability not found'), false, '服务端英文原文不进页面');
  assert.equal(textOf(box).includes('rid-404'), false, '404 不印 requestId（它不是故障）');
  const back = attrNode(box, 'data-notfound-action', 'back');
  assert.equal(back.getAttribute('href'), 'capabilities.html?namespace=prod');
  assert.equal(back.textContent, '返回能力列表');
  // 命名空间摆在正文里（跨 ns 打错 ns 是 404 最常见的原因）。
  assert.match(textOf(box), /命名空间 #prod/);

  // ③ 保留期语义（任务 / 事件 / 链路）：说「已过保留期被清理」，不是「系统故障」。
  const retained = A.loadErrorNode({ status: 404 }, () => {}, { kind: '任务', name: 'tsk_x', retention: true });
  assert.match(textOf(retained), /保留期/);

  // ④ 缺参数与 404 是同一个组件、不同状态：标题说「链接不完整」，仍然给返回列表。
  const incomplete = A.loadErrorNode({ status: 404 }, () => {}, { incomplete: true, kind: '预案' });
  assert.equal(incomplete.getAttribute('data-not-found'), 'incomplete');
  assert.match(textOf(incomplete), /链接不完整：缺少预案名/);

  // ⑤ 面板内子资源要 opt-in 退回分级错误（{inline:true}）：大号空态塞进小卡片只会撑坏那一块。
  const inline = A.loadErrorNode({ status: 404, message: 'version body' }, () => {}, { inline: true });
  assert.equal(inline.getAttribute('data-not-found'), null);
  assert.equal(inline.children[0].textContent, '载入失败：找不到这个内容');
});

test('E1a loadErrorNode classifies 401/403/404/409/410/5xx/offline and accepts only message strings', () => {
  const { A } = loadAnotify();
  const cases = [
    // [error, 标题, 下一步提示包含, 必须有, 必须没有]
    [{ status: 401, message: 'identity error' }, '登录已过期', null, 'login', 'retry'],
    [{ status: 403, message: 'forbidden: namespace mismatch' }, '你没有权限执行这个操作', '命名空间所有者', 'copy', 'retry'],
    // 404 不再走分级错误：它在下面那条 #576 用例里（notFoundState）。
    [{ status: 409, message: 'conflict' }, '内容已被别人改过', null, 'retry', null],
    [{ status: 410, message: 'task log archive is unavailable or expired' }, '内容已过期', null, 'back', 'retry'],
    [{ status: 503, message: 'upstream unavailable' }, '服务端出错', null, 'retry', null],
    [new TypeError('Failed to fetch'), '连不上服务端', null, 'retry', null],
  ];
  for (const [error, title, hintContains, mustHave, mustNot] of cases) {
    const box = A.loadErrorNode(error, () => {});
    assert.equal(box.children[0].textContent, '载入失败：' + title, 'heading for ' + JSON.stringify(error.status || error.message));
    if (hintContains) assert.ok(box.children[1].textContent.includes(hintContains), 'hint names who to ask: ' + box.children[1].textContent);
    assert.ok(errAction(box, mustHave), 'missing action ' + mustHave + ' for ' + title);
    if (mustNot) assert.equal(errAction(box, mustNot), null, mustNot + ' must not exist for ' + title);
    // 4xx 不再被说成「服务端」；任何处境都不显示裸 HTTP 码。
    if ((error.status || 0) >= 400 && (error.status || 0) < 500) assert.doesNotMatch(errText(box), /服务端出错/, '4xx never claims a server error');
    assert.doesNotMatch(errText(box), /HTTP ?\d{3}|\b[45]\d\d\b/, 'no bare HTTP code: ' + errText(box));
  }
  // 409 的「重新加载」是重试按钮的文案，不是另一个 HTTP 词。
  assert.equal(errAction(A.loadErrorNode({ status: 409 }, () => {}), 'retry').textContent, '重新加载');
  /* 403 不是死路：说清"找谁"之外还要给一条能走的路（返回列表）+ 机器事实（复制详情），
     但没有无意义的重试（重试一次还是没权限）。 */
  const forbidden = A.loadErrorNode({ status: 403 }, () => {});
  assert.ok(errAction(forbidden, 'copy') && errAction(forbidden, 'back'), '403 offers copy + a way out');
  assert.equal(errAction(forbidden, 'retry'), null, '403 must not offer a pointless retry');
  // 401 的「去登录」带 next，登录后回得来。
  const login = errAction(A.loadErrorNode({ status: 401 }, () => {}), 'login');
  assert.match(login.getAttribute('href'), /^login\.html\?next=/);
  // 只有字符串 message 才是数据：对象/数字不进 raw 叶子。
  for (const error of [{ status: 400 }, { status: 400, message: { raw: 'must not stringify' } }, { status: 400, message: 42 }]) {
    const box = A.loadErrorNode(error);
    assert.equal(box.children.filter(n => n.hasAttribute('data-raw-content')).length, 0);
  }
  // requestId 若有就上屏（服务端/网关给的），没有就不占位。
  const withRid = A.loadErrorNode({ status: 500, message: 'boom', requestId: 'rid-abc123' }, () => {});
  const ridNode = withRid.children.find(n => n.hasAttribute('data-request-id'));
  assert.ok(ridNode, 'requestId is rendered when present');
  assert.equal(ridNode.getAttribute('data-request-id'), 'rid-abc123');
  assert.match(ridNode.textContent, /rid-abc123/);
  assert.equal(A.loadErrorNode({ status: 500, message: 'boom' }, () => {}).children.some(n => n.hasAttribute('data-request-id')), false);
});

/* #378：错误分级的共享出口（trace/message 的错误态自己排版，但分级只能有一处）、
 * 统一危险弹层、持久错误条、撤销条。
 * 交互（点击/ Esc）在 fake DOM 里跑不了（stub 不派发事件），由 ui_shift 的
 * interact-dialogs / interact-error-403 在真浏览器里钉；这里钉结构与接线。 */
const findNode = (root, pred) => {
  if (!root || !root.children) return null;
  for (const child of root.children) {
    if (pred(child)) return child;
    const hit = findNode(child, pred);
    if (hit) return hit;
  }
  return null;
};
const attrNode = (root, name, value = '') => findNode(root, n => n.getAttribute && n.getAttribute(name) === value);
const textOf = node => (node.children || []).reduce((acc, n) => acc + ' ' + textOf(n), node.textContent || '').replace(/\s+/g, ' ').trim();

test('E4a errorFacts is the single classification used by page-owned error states', () => {
  const { A } = loadAnotify();
  const cases = [
    [{ status: 401 }, 'unauthorized', '登录已过期', false],
    [{ status: 403, message: '需要管理员权限' }, 'forbidden', '你没有权限执行这个操作', false],
    [{ status: 404 }, 'not_found', '找不到这个内容', true],
    [{ status: 409 }, 'conflict', '内容已被别人改过', true],
    [{ status: 410 }, 'gone', '内容已过期', false],
    [{ status: 429 }, 'throttled', '操作太频繁', true],
    [{ status: 422 }, 'rejected', '请求没有被接受', true],
    [{ status: 503 }, 'server', '服务端出错', true],
    [new TypeError('Failed to fetch'), 'offline', '连不上服务端', true],
    [{}, 'failed', '请求失败', true],
  ];
  for (const [err, kind, title, retry] of cases) {
    const facts = A.errorFacts(err);
    assert.equal(facts.kind, kind, 'kind for ' + JSON.stringify(err));
    assert.equal(facts.title, title);
    assert.equal(facts.retry, retry, 'retry affordance for ' + kind);
    assert.ok(facts.hint.length > 0, 'every kind explains what to do next: ' + kind);
    assert.doesNotMatch(facts.title + ' ' + facts.hint, /HTTP ?\d{3}|\b[45]\d\d\b/, 'no bare HTTP code in ' + kind);
  }
  assert.equal(A.errorFacts({ status: 404 }).retryLabel, '重新加载');
  assert.equal(A.errorFacts({ status: 403 }).login, false);
  assert.equal(A.errorFacts({ status: 401 }).login, true);
  assert.equal(A.errorFacts({ status: 410 }).back, true);
  // 复制详情带机器事实（报障要的就是这几行），不 stringify 整个错误。
  const facts = A.errorFacts({ status: 403, reason: 'Forbidden', message: '需要管理员权限', requestId: 'rid-x' });
  assert.match(facts.copy, /需要管理员权限/);
  assert.match(facts.copy, /status: 403/);
  assert.match(facts.copy, /reason: Forbidden/);
  assert.match(facts.copy, /requestId: rid-x/);
});

test('E4a confirmDanger mounts one real dialog (not a native confirm) and defaults to danger + undo note', () => {
  const { A, sandbox } = loadAnotify();
  const mounted = () => sandbox.document.body.children.find(n => n.getAttribute && n.getAttribute('id') === 'anotify-dialog') || null;
  assert.equal(mounted(), null, 'the dialog is created lazily, not on load');
  const pending = A.confirmDanger({ body: '删除源「a」？', undo: true });
  assert.equal(typeof pending.then, 'function', 'confirmDanger returns a promise');
  /* 这条是 e2e 前就能抓住的真 bug：openModal 只切 hidden/flex，不负责挂载；
     忘了 document.body.append(backdrop) 的弹层永远不可见、e2e 只能等到超时。 */
  const dlg = mounted();
  assert.ok(dlg, 'the dialog is really mounted in document.body');
  assert.equal(dlg.getAttribute('role'), 'dialog');
  assert.equal(dlg.getAttribute('aria-modal'), 'true');
  assert.equal(dlg.getAttribute('aria-labelledby'), 'anotify-dialog-title');
  const title = sandbox.document.createElement('x');
  const bodyText = attrNode(dlg, 'id', 'anotify-dialog-body');
  assert.ok(bodyText, 'body is addressable for exact-locale assertions');
  assert.equal(bodyText.textContent, '删除源「a」？');
  const ok = attrNode(dlg, 'data-dialog-ok');
  const cancel = attrNode(dlg, 'data-dialog-cancel');
  const headClose = attrNode(dlg, 'data-dialog-close');
  assert.ok(ok && cancel && headClose, 'ok / cancel / head-close are separate real controls');
  assert.equal(ok.tagName, 'BUTTON');
  assert.equal(ok.className, 'btn btn-danger', 'destructive dialogs use the danger button');
  assert.equal(cancel.tagName, 'BUTTON');
  assert.equal(cancel.className, 'btn btn-ghost', 'cancel is never the danger-styled one');
  assert.match(textOf(dlg), /5 秒撤销/, 'undoable actions say so: ' + textOf(dlg));
  /* hidden 是布尔属性：写 setAttribute("hidden","") 会把说明**藏起来**（就是这里踩过的坑）。 */
  assert.equal(attrNode(dlg, 'id', 'anotify-dialog-note')?.hasAttribute?.('hidden') ?? false, false, 'the undo note is visible, not hidden');
  // 第二次调用复用同一个弹层（不堆 DOM）。
  A.confirmDanger({ body: 'x' });
  assert.equal(sandbox.document.body.children.filter(n => n.getAttribute && n.getAttribute('id') === 'anotify-dialog').length, 1, 'one singleton dialog');
  assert.ok(title);
});

test('E4a confirmDanger non-danger flavour uses the primary button and no irreversible note', () => {
  const { A, sandbox } = loadAnotify();
  A.confirmDanger({ body: '重载会替换当前草稿', danger: false, confirmLabel: '重载' });
  const dlg = sandbox.document.body.children.find(n => n.getAttribute && n.getAttribute('id') === 'anotify-dialog');
  const ok = attrNode(dlg, 'data-dialog-ok');
  assert.equal(ok.className, 'btn btn-primary');
  assert.equal(ok.textContent, '重载');
  assert.doesNotMatch(textOf(dlg), /不可撤销/);
});

/* #626：删除这类不可恢复的动作用「原样输入对象名」当第二道确认；弹层是单例，每次调用都要重置门槛。 */
test('E4a confirmDanger expect: 必须原样输入才能确认，弹层复用时不残留上一次的门槛', () => {
  const { A, sandbox } = loadAnotify();
  const dialog = () => sandbox.document.body.children.find(n => n.getAttribute && n.getAttribute('id') === 'anotify-dialog');
  A.confirmDanger({ body: '删除节点 audit-node？', expect: { value: 'audit-node', label: '输入节点名 audit-node 确认' } });
  const ok = attrNode(dialog(), 'data-dialog-ok');
  const input = attrNode(dialog(), 'id', 'anotify-dialog-expect');
  assert.ok(input, 'expect 必须渲染出真实输入框');
  assert.equal(ok.disabled, true, '没输入前不能确认');
  input.value = 'audit';
  input.oninput();
  assert.equal(ok.disabled, true, '输错不能确认');
  input.value = 'audit-node';
  input.oninput();
  assert.equal(ok.disabled, false, '原样输入后才放行');
  assert.match(textOf(dialog()), /输入节点名 audit-node 确认/);
  A.confirmDanger({ body: '排空 audit-node？', danger: false });
  assert.equal(attrNode(dialog(), 'data-dialog-ok').disabled, false, '不需要输入的确认框不能被上一次的 expect 卡死');
  assert.equal(attrNode(dialog(), 'id', 'anotify-dialog-expect-field').hasAttribute('hidden'), true, '没有 expect 时输入框隐藏');
});

const failInFlight = () => Object.assign(new Error('review@1（2 个在途任务）'), { status: 409, reason: 'in_flight_tasks' });
const tick = async () => { for (let i = 0; i < 8; i += 1) await Promise.resolve(); };
const dialogOf = sandbox =>
  (sandbox.document.body.children || []).find(n => n.getAttribute && n.getAttribute('id') === 'anotify-dialog') || null;
const recordingDocument = sandbox => {
  const make = tag => {
    const node = fakeNode(tag);
    const listeners = new Map();
    node.addEventListener = (type, callback) => {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(callback);
    };
    node.fire = async (type, event = {}) => {
      for (const callback of listeners.get(type) || []) await callback({ preventDefault() {}, ...event });
    };
    return node;
  };
  sandbox.document.createElement = make;
  sandbox.document.createElementNS = (_ns, tag) => make(tag);
};

test('#803 in_flight_tasks gets its own error surface, not the generic 409 conflict', () => {
  const { A } = loadAnotify();
  const facts = A.errorFacts({ status: 409, reason: 'in_flight_tasks' });
  assert.equal(facts.kind, 'in_flight_tasks');
  assert.equal(facts.retry, false, '重新加载永远不会成功，不能给 retry');
  assert.match(facts.hint, /强制卸载/, 'hint 要给出真正的出路');
  assert.equal(A.errorFacts({ status: 409 }).kind, 'conflict');
  assert.equal(A.errorFacts({ status: 409, reason: 'resource_version_conflict' }).kind, 'conflict');
});

test('#803 requestUninstall only sends force after the operator confirms', async () => {
  const { A, sandbox } = loadAnotify();
  recordingDocument(sandbox);
  const sends = [];
  const pending = A.requestUninstall(async force => {
    sends.push(force);
    if (!force) throw failInFlight();
  });
  await tick();
  assert.deepEqual(sends, [false], '普通卸载先发一次，不带 force');
  const dlg = dialogOf(sandbox);
  assert.ok(dlg, '409 in_flight_tasks 要问一次，而不是把用户丢回列表');
  assert.equal(attrNode(dlg, 'id', 'anotify-dialog-title').textContent, '还有任务在跑');
  assert.match(textOf(dlg), /强制卸载/, '确认按钮/说明要写清 force 的语义');
  await attrNode(dlg, 'data-dialog-ok').fire('click');
  assert.equal(await pending, true);
  assert.deepEqual(sends, [false, true], '只有确认之后才带 force 重发');
});

test('#803 requestUninstall: cancel writes nothing, and non-409 errors never become that dialog', async () => {
  const { A, sandbox } = loadAnotify();
  recordingDocument(sandbox);
  const sends = [];
  const pending = A.requestUninstall(async force => {
    sends.push(force);
    if (!force) throw failInFlight();
  });
  await tick();
  await attrNode(dialogOf(sandbox), 'data-dialog-cancel').fire('click');
  assert.equal(await pending, false, '取消 = 没卸载');
  assert.deepEqual(sends, [false], '取消后不得带 force 重发');
  assert.equal(await A.requestUninstall(async () => {}), true, '没被挡时一次就成');

  const { A: A2, sandbox: sandbox2 } = loadAnotify();
  recordingDocument(sandbox2);
  await assert.rejects(
    A2.requestUninstall(async () => { throw Object.assign(new Error('服务端挂了'), { status: 500 }); }),
    /服务端挂了/,
  );
  assert.equal(dialogOf(sandbox2), null, '不是 in_flight_tasks 的错误原样抛给页面，不弹强制卸载');
});

test('E4a errorBar is persistent/copyable/closable while success toasts still auto-expire', () => {
  const { A, sandbox } = loadAnotify();
  const bar = A.errorBar({ status: 403, message: '需要管理员权限', requestId: 'rid-9' });
  assert.equal(bar.getAttribute('data-error-bar'), '', 'errors get the persistent bar');
  assert.equal(bar.getAttribute('role'), 'alert');
  assert.match(textOf(bar), /需要管理员权限/);
  assert.match(textOf(bar), /requestId: rid-9/, 'the copy source carries the machine facts');
  /* 持久错误条在顶部居中：整条可点会把头栏永久挡住，所以只有动作区收回点击。 */
  const noticeCss = readFileSync(path.join(ROOT, 'web/ui.css'), 'utf8');
  assert.match(String(bar.className), /notice-bar/, 'the bar itself never eats page clicks');
  assert.match(noticeCss, /\.notice-bar \{[^}]*pointer-events: none/, 'ui.css declares it: the bar itself never eats page clicks');
  assert.ok(findNode(bar, n => /\bnotice-bar-actions\b/.test(String(n.className))), 'only the action island takes clicks');
  assert.match(noticeCss, /\.notice-bar-actions \{[^}]*pointer-events: auto/, 'ui.css declares it: only the action island takes clicks');
  assert.ok(findNode(bar, n => n.getAttribute && n.getAttribute('data-copy-details') === ''), 'copy-details button');
  assert.ok(findNode(bar, n => n.tagName === 'BUTTON' && n.getAttribute('aria-label') === '关闭'), 'close button');
  // A.toast(msg,'error') 也必须落到持久条（页面 42 处调用点不改）。
  const viaToast = A.toast('保存失败', 'error');
  assert.equal(viaToast.getAttribute('data-error-bar'), '', 'error toasts are persistent bars');
  // 成功仍然是那条 3.6s 自动退场的 toast。
  const okToast = A.toast('已保存');
  assert.ok(okToast && String(okToast.className).includes('anotify-toast'), 'success keeps the transient toast');
  assert.equal(okToast.getAttribute('data-error-bar'), null);
  const host = sandbox.document.body.children.find(n => n.getAttribute && n.getAttribute('id') === 'anotify-toast-host');
  /* 容器没有 width + left:50% ⇒ 可用宽度只剩半屏，长错误文案会被压成一列一个字。 */
  assert.match(host.getAttribute('style') || '', /width: calc\(100vw - 32px\)/, 'the toast host declares a real width');
});

test('E4a undoBar renders the delete + undo affordance and expires without touching the page', () => {
  const { A, sandbox } = loadAnotify();
  let undone = 0;
  const handle = A.undoBar({ message: '已删除「a」', onUndo: () => { undone += 1; } });
  assert.equal(typeof handle.undo, 'function');
  assert.equal(typeof handle.close, 'function');
  const host = sandbox.document.body.children.find(n => n.getAttribute && n.getAttribute('id') === 'anotify-undo-host');
  assert.ok(host, 'undo host mounted once');
  const bar = attrNode(host, 'data-undo-bar');
  assert.ok(bar, 'undo bar rendered');
  assert.match(textOf(bar), /已删除「a」/);
  assert.match(textOf(bar), /5 秒内可撤销/, 'the window is stated in the bar itself');
  assert.equal(attrNode(bar, 'data-undo-action').textContent, '撤销');
  assert.equal(undone, 0, 'nothing is undone until the user clicks');
  // 过期的撤销条只是自己消失，不会触发 onUndo（撤销是用户动作，不是超时副作用）。
  handle.close();
  assert.equal(undone, 0);
});

test("#1278 删除源：凭据源不承诺撤销，普通源撤销用可写快照，失败明说无法恢复", async () => {
  const srcDict = plain({
    "sources.v4.delete": "删除源",
    "sources.v4.delete_confirm": "删除源「{name}」？已有事件与任务保留。",
    "sources.v4.delete_confirm_credentials": "删除源「{name}」？已有事件与任务保留。凭据不可恢复，删除后需重建源。",
    "sources.v4.undo_failed_recreate": "源「{name}」已删除，无法自动恢复；凭据不可恢复，请重新创建。",
    "sources.v4.enabled": "已启用",
    "sources.v4.disabled": "已停用",
    "sources.v4.enable": "启用",
    "sources.v4.disable": "停用",
    "sources.v4.rv": "版本令牌",
    "common.undo.deleted": "已删除「{name}」",
    "common.action.close": "关闭",
    "common.request_failed": "请求失败",
  });
  const rowOf = (page, name) => b2Find(page.get("src-list"), n => n && n.dataset && n.dataset.name === name);
  const deleteBtn = (page, name) => b2Find(rowOf(page, name)[0], n => n && n.tagName === "BUTTON" && String(n.className || "").includes("act-danger"))[0];
  const clickDelete = async (page, name) => { deleteBtn(page, name).onclick(); for (let i = 0; i < 4; i++) await page.settle(); };
  const undoBars = page => b2Find(page.get("anotify-undo-host"), n => n && n.dataset && n.dataset.undoBar !== undefined);
  const sourcePosts = page => page.calls.filter(c => c.url === "/v1/namespaces/default/sources" && c.opts && c.opts.method === "POST");

  const hook = await b2Page("sources", "?namespace=default", ({ sandbox }) => { sandbox.AnotifyI18n = srcDict; });
  assert.equal(rowOf(hook, "deploy-hook").length, 1);
  await clickDelete(hook, "deploy-hook");
  assert.equal(hook.confirmCalls.length, 1);
  assert.equal(hook.confirmCalls[0].undo, undefined, "webhook 凭据不可恢复：确认框不能承诺撤销");
  assert.match(hook.confirmCalls[0].body, /凭据不可恢复/);
  assert.equal(hook.calls.filter(c => c.url.includes("/sources/deploy-hook") && c.opts && c.opts.method === "DELETE").length, 1);
  assert.equal(rowOf(hook, "deploy-hook").length, 0);
  assert.equal(undoBars(hook).length, 0, "webhook 删除后不得弹出必然失败的撤销条");
  assert.equal(sourcePosts(hook).length, 0);

  const poll = await b2Page("sources", "?namespace=default", ({ Mock, sandbox }) => {
    sandbox.AnotifyI18n = srcDict;
    Mock.state.sources.push({
      ns: "default", name: "poll-secret", kind: "poll", enabled: true, rv: "51", createdAt: new Date().toISOString(),
      config: { url: "https://example.com/secret", schedule: { expr: "*/5 * * * *", tz: "UTC" }, secretRef: { name: "tok", header: "Authorization" } },
      targets: [],
    });
    Mock.state.sources.push({
      ns: "default", name: "poll-open", kind: "poll", enabled: true, rv: "52", createdAt: new Date().toISOString(),
      config: { url: "https://example.com/open", schedule: { expr: "*/5 * * * *", tz: "UTC" } },
      targets: [],
    });
  });
  assert.equal(rowOf(poll, "poll-secret").length, 1);
  await clickDelete(poll, "poll-secret");
  assert.equal(poll.confirmCalls[0].undo, undefined, "带凭据引用的 poll 源：确认框不能承诺撤销");
  assert.match(poll.confirmCalls[0].body, /凭据不可恢复/);
  assert.equal(rowOf(poll, "poll-secret").length, 0);
  assert.equal(undoBars(poll).length, 0);

  await clickDelete(poll, "poll-open");
  assert.equal(poll.confirmCalls[1].undo, true, "无凭据源保留撤销");
  assert.equal(undoBars(poll).length, 1);
  await b2Find(undoBars(poll)[0], n => n && n.dataset && n.dataset.undoAction !== undefined)[0].fire("click");
  for (let i = 0; i < 4; i++) await poll.settle();
  const rebuilt = sourcePosts(poll);
  assert.equal(rebuilt.length, 1);
  const body = JSON.parse(rebuilt[0].opts.body);
  assert.deepEqual(Object.keys(body).sort(), ["apiVersion", "kind", "metadata", "spec"]);
  assert.equal(body.status, undefined);
  assert.equal(body.spec.kind, "poll");
  assert.equal(body.spec.config.url, "https://example.com/open");
  assert.equal("hookUrl" in body.spec.config, false);
  assert.equal("secretSet" in body.spec.config, false);
  assert.equal(rowOf(poll, "poll-open").length, 1, "撤销重建后行回到列表");

  const broken = await b2Page("sources", "?namespace=default", ({ sandbox, A }) => {
    sandbox.AnotifyI18n = srcDict;
    const api = A.api;
    A.api = async (url, opts) => {
      if (url === "/v1/namespaces/default/sources" && opts && opts.method === "POST") throw Object.assign(new Error("boom"), { status: 500 });
      return api(url, opts);
    };
  });
  await clickDelete(broken, "nightly");
  assert.equal(broken.confirmCalls[0].undo, true);
  await b2Find(undoBars(broken)[0], n => n && n.dataset && n.dataset.undoAction !== undefined)[0].fire("click");
  for (let i = 0; i < 4; i++) await broken.settle();
  const errors = b2Find(broken.get("anotify-toast-host"), n => n && n.getAttribute && n.getAttribute("data-error-bar") !== null);
  assert.ok(errors.length >= 1, "撤销失败要给持久错误条");
  assert.match(b2Text(errors[errors.length - 1]), /源「nightly」已删除，无法自动恢复；凭据不可恢复，请重新创建。/);
});

test('#1061 emptyNode is the single empty-state shape: icon + title + desc + actions', () => {
  const { A } = loadAnotify();
  const button = { nodeType: 1, tagName: 'BUTTON', textContent: '新建源' };
  const box = A.emptyNode({
    icon: '<svg viewBox="0 0 24 24"></svg>',
    title: '还没有源',
    desc: '新建一个源，把外部世界的变化接进来。',
    actions: [button, null],
  });
  assert.equal(box.className, 'empty');
  assert.equal(box.getAttribute('data-empty-node'), '', '统一组件带机器可判的标记');
  assert.equal(box.children.length, 4, '图标 / 标题 / 说明 / 动作各一块，无效动作不占位');
  const mark = box.children[0];
  assert.equal(mark.className, 'empty-icon');
  assert.equal(mark.getAttribute('aria-hidden'), 'true');
  assert.equal(mark.innerHTML, '<svg viewBox="0 0 24 24"></svg>', '图标字符串落进 .empty-icon，尺寸由 ui.css 管');
  assert.equal(box.children[1].className, 'empty-title');
  assert.equal(box.children[1].textContent, '还没有源');
  assert.equal(box.children[2].className, 'empty-desc');
  const actions = box.children[3];
  assert.equal(actions.className, 'empty-actions');
  assert.deepEqual(actions.children.map(n => n.tagName), ['BUTTON']);

  const bare = A.emptyNode({ title: '还没有事件' });
  assert.equal(bare.className, 'empty', '只有标题的裸文本空态也能用同一构造');
  assert.equal(bare.children.length, 1, '没有图标/说明/动作就不渲染空壳');
  assert.equal(A.emptyNode({ title: '空' , compact: true }).className, 'empty is-compact');
  const nodeIcon = { nodeType: 1, tagName: 'svg' };
  assert.equal(A.emptyNode({ icon: nodeIcon }).children[0].children[0], nodeIcon, '直接给 DOM 节点就不走 innerHTML');
});

test('#1061 every list page builds its empty state through the shared component', () => {
  const pages = ['index', 'events', 'nodes', 'namespaces', 'orphans', 'sources'];
  for (const page of pages) {
    const src = readFileSync(path.join(ROOT, 'web-src/pages/' + page + '.html'), 'utf8');
    assert.match(src, /emptyNode\(/, page + '：空态必须走 A.emptyNode');
    assert.doesNotMatch(src, /class: "empty", text:/, page + '：不再有裸文本空态');
  }
  for (const page of ['keys', 'capabilities']) {
    const src = readFileSync(path.join(ROOT, 'web-src/pages/' + page + '.html'), 'utf8');
    assert.match(src, /class="empty-title"/, page + '：静态首屏用共享 .empty-title');
    assert.match(src, /class="empty-desc"/, page + '：静态首屏用共享 .empty-desc');
    assert.doesNotMatch(src, /kx-empty-title|kx-empty-desc|kx-empty-icon/, page + '：页内自建的空态类已下线');
  }
});

test('#1061 toast is a live region and notice bars use component classes instead of inline style', () => {
  const { A, sandbox } = loadAnotify();
  const ok = A.toast('已保存');
  assert.equal(ok.getAttribute('role'), 'status', '成功 toast 是 role=status（读屏会念出来）');
  const err = A.toast('保存失败', 'error');
  assert.equal(err.getAttribute('role'), 'alert', '错误条仍然是 alert');
  assert.match(String(err.className), /notice-bar/, '错误条的断字/描边/padding 都在 ui.css 的 .notice-bar');
  assert.equal(err.getAttribute('style'), null, '错误条不再自带内联 style');
  const actions = findNode(err, n => /\bnotice-bar-actions\b/.test(String(n.className)));
  assert.ok(actions, '动作区是 .notice-bar-actions（整条不接收点击，只有按钮可点）');
  assert.match(String(actions.className), /\bflex\b/, '动作区保留既有 flex 工具类（定位钩子不能只剩新类）');
  const errText = findNode(err, n => /\bnotice-bar-text\b/.test(String(n.className)));
  assert.match(String(errText.className), /\bflex-1\b/, '错误条正文仍带 flex-1 min-w-0（vars_ui 按 span.flex-1 定位）');
  assert.match(String(errText.className), /\bmin-w-0\b/);
  const handle = A.undoBar({ message: '已删除「a」' });
  const host = sandbox.document.body.children.find(n => n.getAttribute && n.getAttribute('id') === 'anotify-undo-host');
  assert.equal(host.className, 'undo-host', '撤销条的容器定位也收进 ui.css');
  const bar = attrNode(host, 'data-undo-bar');
  assert.match(String(bar.className), /notice-bar/);
  assert.equal(bar.getAttribute('style'), null, '撤销条不再自带内联 style');
  assert.match(textOf(bar), /5 秒内可撤销/);
  handle.close();
});

// E1b regression: execute the real page controllers; no source-string PASS.
for (const page of ['task', 'trace']) test('E1b raw leaf controller preserves service sentinel safely: ' + page, async () => {
  const sentinel = 'E1b 中文 service <img src=x onerror="bad()"> & "原文"';
  const run = await b2Page(page, page === 'task' ? '?namespace=default&id=tsk_mock_2' : '?namespace=default&traceUID=trace_mock_t1', ({ Mock }) => {
    Mock.state.tasks.find(t => t.name === 'tsk_mock_2').result.summary = sentinel;
    Mock.state.tasks.find(t => t.name === 'tsk_mock_2').envDiagnostics = [{name:'TOKEN', source:'passthrough', value:'E1b-secret-never-visible'}];
  });
  const host = run.get(page === 'task' ? 'task-result' : 'trace-tasks');
  const leaves = b2Find(host, n => n.hasAttribute?.('data-raw-content'));
  assert.ok(leaves.some(n => n.textContent === sentinel), 'actual raw sentinel must have its own marked leaf');
  for (const n of leaves) { assert.equal(n.tagName, 'SPAN'); assert.equal(n.children.length, 0); }
  assert.equal(b2Find(host, n => n.tagName === 'IMG').length, 0, 'HTML-like raw string never parses');
  const masked = run.get(page === 'task' ? 'msg-content' : 'trace-content');
  assert.ok(b2Text(masked).trim().length > 0, 'the container that must stay masked has to render content, or the assertion below is vacuous');
  assert.equal(b2Text(masked).includes('E1b-secret-never-visible'), false);
  if (page === 'task') {
    const pre = b2Find(run.get('task-params'), n => n.tagName === 'PRE')[0];
    assert.equal(pre.hasAttribute('data-raw-content'), false, 'never mark whole PRE');
    assert.equal(pre.children[0]?.tagName, 'SPAN');
    assert.equal(pre.children[0]?.hasAttribute('data-raw-content'), true);
    assert.equal(run.get('task-cancel').hasAttribute('data-raw-content'), false, 'controls not raw');
  }
});

const e1bEpoch = await import('./e2e/fixtures/f3/f3-epoch.mjs');
const e1bRaw = await import('./e2e/fixtures/f3/f3-raw-content.mjs');
test('E1b finite raw checker retains exact leaf and rejects adjacent Chinese chrome/nested widgets', () => {
  const root=fakeNode('div'), raw=fakeNode('span');raw.setAttribute('data-raw-content','');
  raw.textContent='E1b 中文 <img> & 原文';root.append(raw);
  const before=e1bRaw.scanRawChrome(root);
  assert.equal(before.raw[0].text,raw.textContent);assert.deepEqual(e1bRaw.chromeResidue(before,'en'),[]);
  const heading=fakeNode('h3');heading.textContent='故意中文 UI';root.append(heading);
  assert.equal(e1bRaw.chromeResidue(e1bRaw.scanRawChrome(root),'en').length,1,'Adjacent chrome cannot be hidden by raw sentinel');
  const button=fakeNode('button');button.textContent='嵌套按钮';raw.append(button);
  const nested=e1bRaw.scanRawChrome(root);assert.equal(nested.invalid.length,1);
  assert.ok(e1bRaw.chromeResidue(nested,'en').some(x=>x.text==='嵌套按钮'));
  const pre=fakeNode('pre');pre.setAttribute('data-raw-content','');pre.textContent='中文';
  assert.equal(e1bRaw.scanRawChrome(pre).invalid.length,1,'Whole pre markers rejected');
});
test('E1b full closure hashes actual HTML CSS locale generated/dist mutations, excludes logs/results (UNIT ONLY)', async () => {
  const fs=await import('node:fs/promises');const {randomUUID}=await import('node:crypto');
  const base=await e1bEpoch.captureEpoch(ROOT);
  const temp=path.join(ROOT,'scripts/e2e/fixtures/f3/E1B-logs/unit-'+randomUUID());
  await fs.mkdir(temp,{recursive:true});
  try {
    for(const file of base.files) {const dst=path.join(temp,file.path);await fs.mkdir(path.dirname(dst),{recursive:true});await fs.copyFile(path.join(ROOT,file.path),dst);}
    const initial=await e1bEpoch.captureEpoch(temp);assert.equal(initial.fullSourceArtifactSHA,base.fullSourceArtifactSHA);
    for(const file of ['web-src/pages/task.html','web/ui.css','web-src/locales/en.yaml','web/en/task.html','internal/server/dist/en/task.html']) {
      assert.ok(base.files.some(x=>x.path===file),'Actual artifact fixture must exist: '+file);
      const original=await fs.readFile(path.join(temp,file));await fs.appendFile(path.join(temp,file),'\nE1b UNIT byte mutation');
      const mutated=await e1bEpoch.captureEpoch(temp);assert.notEqual(mutated.fullSourceArtifactSHA,initial.fullSourceArtifactSHA,file);
      assert.throws(()=>e1bEpoch.assertFrozen(initial,mutated));await fs.writeFile(path.join(temp,file),original);
    }
    for(const file of ['web/results/unit.json','web/unit.log','scripts/e2e/fixtures/f3/E1B-logs/unit.log']) {const dst=path.join(temp,file);await fs.mkdir(path.dirname(dst),{recursive:true});await fs.writeFile(dst,'UNIT record, not browser PASS');}
    assert.equal((await e1bEpoch.captureEpoch(temp)).fullSourceArtifactSHA,initial.fullSourceArtifactSHA);
    assert.equal(base.files.filter(x=>/^scripts\/e2e\/suites\/(frontend|i18n|i18n_coverage|ui_shift|ux_regression_19_23)\.mjs$/.test(x.path)).length,5);
    assert.deepEqual(base.presentSpecs.concat(base.missingSpecs).sort(),['agent','auth','events','ingress','resource'].map(x=>'api/'+x+'.yaml').sort());
  } finally {await fs.rm(temp,{recursive:true,force:true});}
});
// UNIT ONLY: mutate copied runtime helpers, never live source or run receipts.
for (const helper of ['parent-geometry-probe.mjs', 'parent-repair-evidence.mjs']) {
  test('PARENT-EPOCH UNIT: runtime helper changes both hashes: ' + helper, async () => {
    const fs = await import('node:fs/promises');
    const base = await e1bEpoch.captureEpoch(ROOT);
    const temp = path.join(ROOT, 'scripts/e2e/fixtures/f3/PARENT-EPOCH-logs/unit-' + globalThis.crypto.randomUUID());
    const relative = 'scripts/e2e/fixtures/f3/' + helper;
    await fs.mkdir(temp, { recursive: true });
    try {
      // Include both real helpers even on the old collector, to expose omissions.
      for (const file of new Set([...base.files.map(x => x.path), ...['parent-geometry-probe.mjs', 'parent-repair-evidence.mjs'].map(x => 'scripts/e2e/fixtures/f3/' + x)])) {
        const dst = path.join(temp, file);
        await fs.mkdir(path.dirname(dst), { recursive: true });
        await fs.copyFile(path.join(ROOT, file), dst);
      }
      const before = await e1bEpoch.captureEpoch(temp);
      assert.equal(before.sourceCodeSHA, base.sourceCodeSHA);
      assert.equal(before.fullSourceArtifactSHA, base.fullSourceArtifactSHA);
      await fs.appendFile(path.join(temp, relative), '\n// UNIT ONLY runtime helper byte mutation\n');
      const after = await e1bEpoch.captureEpoch(temp);
      assert.notEqual(after.sourceCodeSHA, before.sourceCodeSHA, relative + ' changes sourceCodeSHA');
      assert.notEqual(after.fullSourceArtifactSHA, before.fullSourceArtifactSHA, relative + ' changes FULL SHA');
      assert.throws(() => e1bEpoch.assertFrozen(before, after), /Source code changed within run/);
      for (const collection of ['sourceFiles', 'files']) {
        assert.deepEqual(after[collection].map(x => x.path), before[collection].map(x => x.path));
        assert.deepEqual(after[collection].filter(x => x.path !== relative), before[collection].filter(x => x.path !== relative), 'Every other real input remains covered and unchanged');
        assert.notDeepEqual(after[collection].find(x => x.path === relative), before[collection].find(x => x.path === relative));
      }
      const report = path.join(temp, 'scripts/e2e/fixtures/f3/PARENT-EPOCH-CLOSURE.md');
      await fs.writeFile(report, 'UNIT ONLY Markdown evidence is not source');
      const withReport = await e1bEpoch.captureEpoch(temp);
      assert.equal(withReport.sourceCodeSHA, after.sourceCodeSHA);
      assert.equal(withReport.fullSourceArtifactSHA, after.fullSourceArtifactSHA);
    } finally { await fs.rm(temp, { recursive: true, force: true }); }
  });
}

test('E1b immutable exactly-once attempt validator: UNIT fake records never browser PASS', () => {
  const id={suite:'frontend',id:'one',runId:'UNIT-only',attemptId:'a',cwd:ROOT,mode:'explicit-mock',authority:'explicit-mock',sourceHash:'sha',sourceCodeSHA:'code',fullSourceArtifactSHA:'sha',artifactEpoch:'sha'};
  const result={...id,ok:true,checks:1,report:{errors:[]}}, exit={...id,exitCode:0,signal:null,timedOut:false};
  const manifest={registered:['one'],attempts:[id]};
  e1bEpoch.validateAttempt(id,result,exit,id);e1bEpoch.validateManifest(manifest,['one'],[id],[exit]);
  assert.throws(()=>e1bEpoch.validateManifest(manifest,['one'],[id,{...id,attemptId:'failed-before-green'}],[exit]),/Missing\/extra/);
  assert.throws(()=>e1bEpoch.validateManifest(manifest,['one'],[],[exit]));
  assert.throws(()=>e1bEpoch.validateManifest(manifest,['one'],[id],[exit,exit]));
  for(const key of ['suite','id','runId','attemptId','cwd','mode','authority','sourceHash','sourceCodeSHA','fullSourceArtifactSHA','artifactEpoch']) {
    assert.throws(()=>e1bEpoch.validateAttempt({...id,[key]:'WRONG'},result,exit,id),key);
    const missing={...exit};delete missing[key];assert.throws(()=>e1bEpoch.validateAttempt(id,result,missing,id),key+' missing');
  }
  for(const change of [{exitCode:1},{signal:'SIGTERM'},{timedOut:true},{exitCode:null}])assert.throws(()=>e1bEpoch.validateAttempt(id,result,{...exit,...change},id));
  for(const change of [{ok:false},{checks:0},{report:{errors:['501 network failure']}}])assert.throws(()=>e1bEpoch.validateAttempt(id,{...result,...change},exit,id));
  assert.throws(()=>e1bEpoch.validateAttempt(id,result,null,id));
});
test('E1b all 53 ACTUAL frontend registered IDs exactly once: UNIT records, not browser PASS', async () => {
  const {CASES}=await import('./e2e/fixtures/f3/f3-cases.mjs');
  // 条数 = f3-cases 的直呼项 + 四组循环展开；顺带钉「没有重复注册」（这个数漂过）。#584 加 index-quickstart-copy 后 52→53。
  assert.equal(CASES.length,53);
  assert.equal(new Set(CASES.map(x=>x.id)).size,53,'注册 ID 不得重复');
  const attempts=CASES.map(({id},i)=>({suite:'frontend',id,runId:'UNIT-all38',attemptId:'a'+i,cwd:ROOT,mode:'explicit-mock',authority:'explicit-mock',sourceHash:'unitSHA',sourceCodeSHA:'unitCode',fullSourceArtifactSHA:'unitSHA',artifactEpoch:'unitSHA'}));
  const exits=attempts.map(x=>({...x,exitCode:0,signal:null,timedOut:false}));
  const registered=CASES.map(x=>x.id),manifest={registered,attempts};
  e1bEpoch.validateManifest(manifest,registered,attempts,exits);
  for(let i=0;i<attempts.length;i++)e1bEpoch.validateAttempt(attempts[i],{...attempts[i],ok:true,checks:1,report:{errors:[]}},exits[i],attempts[i]);
  assert.throws(()=>e1bEpoch.validateManifest(manifest,registered,[...attempts,{...attempts[0],attemptId:'OLD-FAILED-ATTEMPT'}],exits));
  assert.throws(()=>e1bEpoch.validateManifest(manifest,registered,attempts,exits.slice(1)));
});

// S1: execute the actual mount, including delayed auth/me, not a source-order regex.
test('S1 sidebar DOM mount keeps primary nav before the same role-gated admin section in one scroll container', async () => {
  for (const role of ['admin', 'member', 'guest']) {
    let resolveMe;
    const me = new Promise(resolve => { resolveMe = resolve; });
    const run = loadAnotify({ fetch: async url => url === '/v1/auth/me'
      ? me : jsonResponse({ apiVersion: 'anotify/v1', kind: 'NamespaceList', items: [] }) });
    const doc = run.sandbox.document, ids = new Map(), timers = [];
    function element(tag) {
      const n = fakeNode(tag), set = n.setAttribute;
      n.setAttribute = (key, value) => {
        set(key, value);
        if (key === 'id') { n.id = String(value); ids.set(n.id, n); }
        if (key === 'class') n.className = String(value);
      };
      const classes = () => new Set(n.className.split(/\s+/).filter(Boolean));
      n.classList = {
        contains: c => classes().has(c),
        add(...cs) { n.className = [...new Set([...classes(), ...cs])].join(' '); },
        remove(...cs) { n.className = [...classes()].filter(c => !cs.includes(c)).join(' '); },
        toggle(c, force) { const on = force ?? !classes().has(c); this[on ? 'add' : 'remove'](c); return on; },
      };
      n.append = (...children) => { for (const child of children) if (child != null) { n.children.push(child); if (typeof child === 'object') child.parentElement = n; } };
      n.appendChild = child => { n.append(child); return child; };
      return n;
    }
    doc.createElement = element; doc.createElementNS = (_, tag) => element(tag);
    doc.createDocumentFragment = () => element('fragment');
    const main = element('main'); main.setAttribute('id', 'page-main');
    doc.body.appendChild(main);
    doc.getElementById = id => ids.get(id) || null;
    run.sandbox.addEventListener = () => {};
    run.sandbox.removeEventListener = () => {};
    run.sandbox.URLSearchParams = URLSearchParams;
    run.sandbox.IntersectionObserver = class { observe() {} disconnect() {} };
    run.sandbox.setInterval = fn => { const id = setInterval(fn, 100000); timers.push(id); return id; };
    try {
      run.A.mountLayout({ active: 'admin' });
      const section = ids.get('admin-nav-section'), sidebar = ids.get('sidebar');
      assert.ok(sidebar && section, 'actual mount must create both nodes');
      const column = sidebar.children[0];
      const scroll = column.children[2];
      assert.ok(scroll && String(scroll.className).includes('app-nav-scroll'), 'existing sidebar has one nav scroll container');
      const nav = scroll.children.find(n => n.tagName === 'NAV');
      assert.ok(nav, 'actual primary nav exists');
      assert.equal(column.children[1], ids.get('scope-slot'));
      assert.equal(scroll.children[0], nav, 'primary nav precedes late privileged section');
      assert.equal(scroll.children[1], section, 'existing admin section stays in the same scroll container');
      assert.ok(column.children[3].className.includes('app-sidebar-foot'), 'footer stays outside the scroll container');
      assert.equal(column.children.length, 4, 'brand + scope + scroll container + footer, nothing else');
      assert.equal(section.classList.contains('hidden'), true, 'no privileged entry before identity');
      resolveMe(role === 'guest' ? jsonResponse({ error: 'unauthorized' }, 401)
        : jsonResponse({ id: role, username: role, role }));
      for (let i = 0; i < 8; i++) await new Promise(setImmediate);
      assert.equal(ids.get('admin-nav-section'), section, 'auth retains the same section');
      assert.equal(scroll.children[0], nav, 'auth retains the same primary nav');
      assert.equal(scroll.children[1], section, 'auth keeps the admin section in that same scroll container');
      const links = section.children.filter(n => n.tagName === 'A');
      assert.equal(section.classList.contains('hidden'), role !== 'admin');
      assert.equal(links.length, role === 'admin' ? 1 : 0);
      if (role === 'admin') {
        assert.equal(links[0].getAttribute('href'), 'admin.html');
        assert.equal(links[0].getAttribute('aria-current'), 'page');
        assert.ok(links[0].className.includes('active'));
      }
    } finally { for (const id of timers) clearInterval(id); }
  }
});

test('S1 nav IA: observe/resources/credentials headers are disclosure buttons and only remembered inactive groups start folded', async () => {
  for (const remembered of ['', 'observe', 'observe,credentials', 'resources,credentials']) {
    const run = loadAnotify({ storage: remembered ? { 'anotify-nav-groups': remembered } : {} });
    const doc = run.sandbox.document, ids = new Map(), timers = [];
    doc.createElement = tag => {
      const n = fakeNode(tag), set = n.setAttribute;
      n.setAttribute = (k, v) => { set(k, v); if (k === 'id') ids.set(String(v), n); if (k === 'class') n.className = String(v); };
      return n;
    };
    doc.createElementNS = (_, tag) => doc.createElement(tag);
    const main = doc.createElement('main'); main.setAttribute('id', 'page-main'); doc.body.append(main);
    doc.getElementById = id => ids.get(id) || null;
    run.sandbox.addEventListener = () => {}; run.sandbox.removeEventListener = () => {};
    run.sandbox.IntersectionObserver = class { observe() {} disconnect() {} };
    run.sandbox.setInterval = fn => { const id = setInterval(fn, 100000); timers.push(id); return id; };
    try {
      run.A.mountLayout({ active: 'namespaces' });
      const nav = b2Find(ids.get('sidebar'), n => n.tagName === 'NAV')[0];
      assert.ok(nav, 'primary nav mounted');
      const foldedSet = new Set(remembered.split(',').filter(Boolean));
      const activeGroup = 'resources';
      const expectedFolded = new Set([...foldedSet].filter(key => key !== activeGroup));
      const groups = nav.children;
      const buttons = groups.map(g => g.children[0]);
      assert.deepEqual(buttons.map(b => b.getAttribute('data-nav-group')), ['observe', 'resources', 'credentials'], 'groups follow the IA order');
      assert.ok(buttons.every(b => b.tagName === 'BUTTON' && b.className.split(/\s+/).includes('side-label')), 'every group header is a button wearing .side-label');
      assert.deepEqual(buttons.map(b => b.getAttribute('aria-expanded')), ['observe', 'resources', 'credentials'].map(k => expectedFolded.has(k) ? 'false' : 'true'), 'aria-expanded replays remembered state except the active group');
      const groupLinks = groups.map(g => g.children.filter(n => n.tagName === 'A'));
      const links = b2Find(nav, n => n.tagName === 'A' && n.className.split(/\s+/).includes('side-link'));
      assert.equal(links.length, 11, 'all eleven pages keep a sidebar link');
      const hidden = links.filter(a => a.className.split(/\s+/).includes('hidden'));
      const rememberedHidden = buttons.reduce((sum, b, i) => sum + (expectedFolded.has(b.getAttribute('data-nav-group')) ? groupLinks[i].length : 0), 0);
      assert.equal(hidden.length, rememberedHidden, 'only remembered folded inactive groups hide their links');
      assert.deepEqual(groupLinks.map(l => l.length), [3, 5, 3], 'observe 3 / execution resources 5 / credentials and account 3');
      assert.equal(groupLinks[1].slice(-1)[0].getAttribute('href'), 'namespaces.html', 'namespace management stays in the execution resources group');
      assert.ok(links.every(a => a.children.length === 2), 'every link stays icon then label, no second line of gloss');
      assert.ok(links.every(a => !String(a.children[1].className || '').split(/\s+/).includes('side-link-hint')), 'the removed gloss channel does not survive on the label node');
      assert.ok(links.every(a => String(a.getAttribute('data-tip')) === String(a.children[1])), 'collapsed title is the page name itself, not a gloss');
      assert.ok(links.every(a => (a.getAttribute('data-label') || '').length > 0), 'collapsed-tip fallback carries a label for every link');
    } finally { for (const id of timers) clearInterval(id); }
  }
});

test('S1 namespace switcher marks only DTO text leaves, not loading or empty UI, in four languages', async () => {
  for (const lang of ['zh-CN', 'en', 'ja', 'es']) for (const populated of [true, false]) {
    let resolveNamespaces;
    const pending = new Promise(resolve => { resolveNamespaces = resolve; });
    // 切换器先过登录闸（401 就不渲染，见 mountNamespaceSwitcher 的 giveUp），
    // 所以这个存根必须让 /v1/auth/me 成功。
    const run = loadAnotify({ fetch: async url => url === '/v1/namespaces' ? pending
      : url === '/v1/auth/me' ? jsonResponse({ id: 'usr_1', username: 'u', role: 'member' })
        : jsonResponse({ error: 'unauthorized' }, 401) });
    const doc = run.sandbox.document, ids = new Map(), timers = [];
    doc.documentElement.lang = lang;
    doc.createElement = tag => {
      const n = fakeNode(tag), set = n.setAttribute;
      n.setAttribute = (k, v) => { set(k, v); if (k === 'id') ids.set(String(v), n); if (k === 'class') n.className = String(v); };
      return n;
    };
    doc.createElementNS = (_, tag) => doc.createElement(tag);
    const main = doc.createElement('main'); main.setAttribute('id', 'page-main'); doc.body.append(main);
    doc.getElementById = id => ids.get(id) || null;
    run.sandbox.addEventListener = () => {}; run.sandbox.removeEventListener = () => {};
    run.sandbox.IntersectionObserver = class { observe() {} disconnect() {} };
    run.sandbox.setInterval = fn => { const id = setInterval(fn, 100000); timers.push(id); return id; };
    try {
      run.A.mountLayout({ active: 'index' });
      const slot = ids.get('scope-slot');
      assert.equal(b2Find(slot, n => n.hasAttribute?.('data-raw-content')).length, 0, 'loading has no stale raw marker');
      const displayName = '实际命名空间 <img src=x onerror="bad()"> & 原值';
      resolveNamespaces(jsonResponse({ apiVersion: 'anotify/v1', kind: 'NamespaceList', items: populated
        ? [{ metadata: { name: 'default', displayName } }] : [] }));
      for (let i = 0; i < 8; i++) await new Promise(setImmediate);
      const raw = b2Find(slot, n => n.hasAttribute?.('data-raw-content'));
      if (!populated) { assert.equal(raw.length, 0, 'empty fallback is UI, never DTO raw'); continue; }
      assert.equal(raw.length, 3, 'only trigger data plus menu displayName/name leaves');
      assert.ok(raw.every(n => n.tagName === 'SPAN' && n.children.length === 0));
      assert.deepEqual(raw.map(n => n.textContent), [`${displayName} · default`, displayName, 'default']);
      const controls = b2Find(slot, n => n.tagName === 'BUTTON' || n.getAttribute?.('role') === 'menu');
      assert.ok(controls.every(n => !n.hasAttribute('data-raw-content')), 'controls never blanket-exempt chrome');
    } finally { for (const id of timers) clearInterval(id); }
  }
});


// FINAL-R1: execute the actual API and registered case bodies, not source needles.
test('FINALR1 P1 ordinary PATCH archives original per-version privacy and immutable execution facts', async () => {
  const { req, Mock } = loadMock(); await pbCreate(req, g1VersionFiles());
  const installed = await pbAction(req, 'install', { project: 'a', version: 17 }); assert.equal(installed.status, 200);
  const old = plain(Mock.state.capabilities.find(c => c.name === 'a-review'));
  // 详情默认是摘要（spec.run.files 剥离）：改内容的人必须自己取 ?includeBody=true。
  const current = (await req('/v1/namespaces/default/capabilities/a-review?includeBody=true')).body;
  // 内容变更的合法路径是 POST 新版本（省略 metadata.version = 内容寻址）；
  // PATCH 带 spec 会被 400 immutable_field 拒掉，永远不会换版本。
  const patched = await req('/v1/namespaces/default/capabilities/a-review', { method: 'PATCH', body: JSON.stringify({
    metadata: { resourceVersion: current.metadata.resourceVersion }, spec: { run: { ...current.spec.run, files: { ...current.spec.run.files, 'run.sh': '#!/bin/sh\necho upgraded\n' } } }
  }) }); assert.equal(patched.status, 400); assert.equal(patched.body.reason, 'immutable_field');
  const upgraded = await req('/v1/namespaces/default/capabilities', { method: 'POST', body: JSON.stringify({
    apiVersion: 'anotify/v1', kind: 'Capability', metadata: { name: 'a-review' },
    spec: { ...current.spec, run: { ...current.spec.run, files: { ...current.spec.run.files, 'run.sh': '#!/bin/sh\necho upgraded\n' } } }
  }) }); assert.equal(upgraded.status, 201);
  const live = Mock.state.capabilities.find(c => c.name === 'a-review'), archived = live.versions.find(v => v.version === 17);
  assert.equal(live.uid, old.uid); assert.equal(live.version, 18); assert.notEqual(live.digest, old.digest);
  assert.deepEqual(plain(archived.spec), old.spec); assert.equal(archived.digest, old.digest);
  assert.deepEqual(plain(archived.receiptPolicy), old.receiptPolicy, 'ordinary PATCH must preserve original archived privacy');
  assert.equal(archived.receiptRef, old.receiptRef); assert.equal(archived.installedFrom, old.installedFrom);
  assert.notStrictEqual(archived.receiptPolicy, live.receiptPolicy, 'per-version policy is deep-copied');
  const history = (await req(G1_PB + '/installs')).body;
  assert.ok(history.installs.find(i => i.valuesDigest === installed.body.valuesDigest).capabilities.includes('***'));
  assert.equal(JSON.stringify(history).includes('a-review@17'), false);
  assert.equal(JSON.stringify((await req(G1_PB)).body.status).includes('a-review@17'), false);
  live.receiptPolicy.properties.metadata.properties.version.writeOnly = false;
  assert.equal(archived.receiptPolicy.properties.metadata.properties.version.writeOnly, true);
});
test('FINALR1 P2 reused Source keeps original private identity despite new literal template and public schema', async () => {
  const { req, Mock } = loadMock(); const actualName = 'original-private-source';
  const files = playbookFiles({ edit: d => {
    d['playbook.yaml'].spec.values.properties.sourceName = { type: 'string', writeOnly: true };
    d['sources/on-push.yaml'].metadata.name = '{{values.sourceName}}';
    d['sources/on-push.yaml'].spec.enabled = false;
  } }); await pbCreate(req, files);
  const first = await pbAction(req, 'install', { project: 'a', sourceName: actualName }); assert.equal(first.status, 200);
  const original = plain(Mock.state.sources.find(s => s.name === actualName));
  const literal = pbRawEdit(files, d => {
    delete d['playbook.yaml'].spec.values.properties.sourceName;
    d['sources/on-push.yaml'].metadata.name = actualName;
    d['sources/on-push.yaml'].spec.targets[0].params.env = 'stage';
  }); assert.equal((await pbReplace(req, (await req(G1_PB)).body, literal)).status, 200);
  const reused = await pbAction(req, 'install', { project: 'a' }); assert.equal(reused.status, 200);
  assert.deepEqual(reused.body.skipped.sources, ['***'], 'reuse must consult the EXISTING Source privacy');
  const u = reused.body.unapplied.find(u => u.kind === 'source'); assert.ok(u);
  assert.equal(u.ref, '***'); assert.equal(u.field, 'targets'); assert.equal(u.reason, 'targets_unapplied');
  assert.equal(u.declared[0].params.env, 'stage'); assert.equal(u.actual[0].params.env, 'prod');
  assert.equal(reused.body.notes.find(n => n.code === 'source_disabled').ref, '***');
  assert.equal(reused.body.notes.find(n => n.code === 'targets_unapplied').ref, '***');
  assert.deepEqual(plain(Mock.state.sources.find(s => s.name === actualName)), original, 'no autoapply/config/targets/UID mutation');
  for (const route of [G1_PB + '/installs', G1_PB + '/installs/' + reused.body.install.id])
    assert.equal(JSON.stringify((await req(route)).body).includes(actualName), false, 'history/detail retain original identity privacy');
});
function finalR1CaseBody(name, next, sandbox) {
  const src = process.env.FINALR1_CASE_BASELINE === '9022863'
    ? execFileSync('git', ['show','9022863:.pi-orchestrator/v4/teams/frontend/f3-ui-cases.mjs'], { cwd:ROOT, encoding:'utf8', timeout:5000 })
    : readFileSync(path.join(ROOT, 'scripts/e2e/fixtures/f3/f3-ui-cases.mjs'), 'utf8');
  const body = src.slice(src.indexOf('async function ' + name + '('), src.indexOf('async function ' + next + '('));
  const ctx = vm.createContext({ assert: { ...assert, deepEqual: (a, b, message) => assert.deepEqual(plain(a), plain(b), message) }, ...sandbox });
  return vm.runInContext(body + '\n' + name, ctx);
}
test('FINALR1 U7 registered UX19 rejects unexpected admin GET even after archive clears the live calls', async () => {
  // Explicit mutation provider: the extra privileged GET answers 200, so
  // absence of writes / backend errors cannot accidentally prove its absence.
  const run = loadMock({ mockSrc: MOCK_SRC + `
const finalR1Fetch = window.fetch; window.fetch = (p,o) => p === '/v1/admin/finalr1-extra-get' ? Promise.resolve(new Response(JSON.stringify({ extraGet:true }), {status:200,headers:{'Content-Type':'application/json'}})) : finalR1Fetch(p,o);` });
  run.sandbox.Response = Response;
  let calls = [], member = false;
  const main = { innerText: 'Forbidden not an admin', querySelector: () => ({}) };
  const doc = { getElementById: id => id === 'page-main' ? main : null };
  const d = { mock: true, base: 'http://fixture', report: { requests: [] },
    goto: async () => {}, req: async p => member ? { role: 'member' } : (await run.req(p)).body,
    calls: async () => calls, archive: async () => { d.report.requests.push(...calls); calls = []; }, finish: async () => {},
    page: { goto: async () => { const r = await run.req('/v1/admin/finalr1-extra-get'); assert.equal(r.status,200,'mutation provider is an actual 200 extra GET'); calls.push({ url: '/v1/admin/finalr1-extra-get', method: 'GET', httpStatus: r.status }); },
      waitForFunction: async () => {}, evaluate: async fn => vm.runInNewContext('(' + fn + ')()', { document: doc, window: { Anotify: { me: { role: 'member' } } } }) } };
  const body = finalR1CaseBody('ux19', 'ux21', { withDriver: async (id, opt, fn) => fn(d, { n: 0, inc() {} }),
    greetMember: async () => { member = true; }, writeWrites: async () => calls.filter(c => c.method !== 'GET'), ok: () => ({ ok: true }) });
  await assert.rejects(body({ id: 'mutation-admin-get' }), /no privileged admin API/);
});
test('FINALR1 m1 registered UX22 rejects a no-op button despite the preexisting positive empty-list copy', async () => {
  const list = { innerText: 'Add on this device', textContent: 'Add on this device' };
  const document = { getElementById: id => id === 'passkey-list' ? list : null, querySelector: () => null, querySelectorAll: sel => sel === 'button' ? [list] : [] };
  const control = { filter() { return this; }, first() { return this; }, count: async () => 1, click: async () => {} };
  const d = { base: 'http://fixture', calls: async () => [], finish: async () => {}, page: {
    goto: async () => {}, waitForFunction: async () => {}, waitForTimeout: async () => {}, url: () => 'http://fixture/security.html', locator: () => control, on() {}, off() {},
    evaluate: async fn => vm.runInNewContext('(' + fn + ')()', { document }) } };
  const body = finalR1CaseBody('ux22', 'ux23', { withDriver: async (id, opt, fn) => fn(d, { n: 0, inc() {} }), ok: () => ({ ok: true }) });
  await assert.rejects(body({ id: 'mutation-noop' }), /answered, never silent/);
});

test('FINALR1 m2 actual frontend aggregate retains completed nonzero red without calling collection a pass', async () => {
  const epoch = await import('./e2e/fixtures/f3/f3-epoch.mjs');
  const source = readFileSync(path.join(ROOT, 'scripts/e2e/suites/frontend.mjs'), 'utf8');
  const meta = { suite: 'frontend', id: 'unit-completed-red', cwd: ROOT, runId: 'unit-finalr1-red', mode: 'explicit-mock', authority: 'explicit-mock', attemptId: 'actual-red-attempt', sourceHash: 'unit-hash', sourceCodeSHA: 'unit-code', fullSourceArtifactSHA: 'unit-hash', artifactEpoch: 'unit-artifact' };
  const evidence = { ...meta, ok: false, checks: 0, error: 'real child behavior failure', report: { errors: ['mock 未实现'] }, reportPath: '/UNIT/report.json' };
  const exit = { ...meta, exitCode: 1, signal: null, timedOut: false };
  const frozen = { sourceCodeSHA: meta.sourceCodeSHA, fullSourceArtifactSHA: meta.fullSourceArtifactSHA, artifactEpoch: meta.artifactEpoch };
  let aggregate; const failures = [];
  const ctx = vm.createContext({ assert, frozen, ROOT, cwd: ROOT, mode: meta.mode, runId: meta.runId, runDir: '/UNIT', plan: { registered: [meta.id], attempts: [meta] }, CASES: [{ id: meta.id }],
    identity: () => meta, captureEpoch: async () => frozen, assertFrozen: epoch.assertFrozen, epochFields: epoch.epochFields, validateManifest: epoch.validateManifest, validateAttempt: epoch.validateAttempt,
    evidenceDirectory: () => '/UNIT', readEnrollments: async () => [meta],
    readFile: async file => JSON.stringify(file.endsWith('case.json') ? evidence : exit),
    writeFile: async (file, text) => { aggregate = JSON.parse(text); }, path,
    // 切片外的 import 与 stepJudgement 在这里补齐，否则 ReferenceError 会顶替真正的断言。
    INCOMPLETE: 'incomplete', TIMEOUT: 'timeout', readRetryRecord: async () => null, stepJudgement: () => '',
    H: { bad: (id, message) => failures.push({ id, message }), ok: () => assert.fail('red cannot pass') } });
  const start = source.includes('function validateCompletion(') ? source.indexOf('function validateCompletion(') : source.indexOf('async function aggregate(');
  const fn = vm.runInContext(source.slice(start, source.indexOf('\nH.startTimer();', start)) + '\naggregate', ctx);
  await fn(meta.sourceHash, [exit]);
  assert.equal(aggregate.complete, true, 'all valid completed records collected even when child failed');
  assert.equal(aggregate.ok, false); assert.equal(aggregate.failed, 1); assert.equal(aggregate.passed, 0);
  assert.equal(aggregate.collected.length, 1); assert.equal(aggregate.collected[0].exitCode, 1);
  assert.equal(aggregate.collected[0].attemptId, meta.attemptId); assert.equal(failures.length, 1);
});

test('FINALR1 U1 actual auth provider returns guest401 then restores original authenticated identity without resource reset', async () => {
  const run = loadMock(); const original = (await run.req('/v1/auth/me')).body;
  run.sandbox.assert = assert;
  const storage = new Map(); run.sandbox.sessionStorage = { getItem: k => storage.get(k) ?? null, setItem: (k,v) => storage.set(k,String(v)), removeItem: k => storage.delete(k) };
  const source = readFileSync(path.join(ROOT, 'scripts/e2e/fixtures/f3/f3-ui-helper.mjs'), 'utf8');
  vm.runInContext(source.slice(source.indexOf('const requireOrigin'), source.indexOf('// One real navigation')).replaceAll('export ', '') + '\nglobalThis.authFlagUnderTest = authFlag;', run.ctx);
  const d = { mock: true, page: { url: () => 'http://fixture/index.html', evaluate: async (fn,arg) => vm.runInContext('(' + fn + ')(' + JSON.stringify(arg) + ')', run.ctx) } };
  await run.sandbox.greetGuest(d);
  run.Mock.state.auth.loggedOut = true; run.sandbox.sessionStorage.setItem('anotify.mock.loggedOut', '1'); run.sandbox.document.cookie = '';
  assert.equal((await run.req('/v1/auth/me')).status, 401);
  const nodeUid = (await run.req('/v1/nodes')).body.items[0].metadata.uid;
  await run.sandbox.authFlagUnderTest(d, false, false);
  const restored = await run.req('/v1/auth/me'); assert.equal(restored.status, 200); assert.deepEqual(restored.body, original);
  assert.equal((await run.req('/v1/nodes')).body.items[0].metadata.uid, nodeUid, 'identity restore must not reset protected resource facts');
});
test('FINALR1 U2 actual helper fixture creates canonical Playbook and GET content for all sixteen URLs', async () => {
  const run = loadMock(); const source = readFileSync(path.join(ROOT, 'scripts/e2e/fixtures/f3/f3-ui-helper.mjs'), 'utf8');
  const ctx = vm.createContext({ assert, URLSearchParams });
  const code = source.slice(source.indexOf('export async function fixtures'), source.indexOf('export function viewUrl')).replaceAll('export ', '');
  vm.runInContext(code + '\nglobalThis.fixtureUnderTest = fixtures; globalThis.queryUnderTest = query;', ctx);
  const d = { goto: async () => {}, req: async p => (await run.req(p)).body, response: async (p,b,m) => run.req(p, { method:m, body:JSON.stringify(b) }) };
  const fixture = await ctx.fixtureUnderTest(d); assert.ok(fixture.playbook);
  const detail = await run.req('/v1/namespaces/default/playbooks/' + fixture.playbook + '?includeBody=true');
  assert.equal(detail.status, 200); assert.equal(detail.body.metadata.name, fixture.playbook); assert.ok(detail.body.spec.files['playbook.yaml']);
  for (const lang of ['zh-CN','en','ja','es']) for (const theme of ['light','dark']) for (const viewport of ['desktop','mobile'])
    assert.equal(new URLSearchParams(ctx.queryUnderTest('playbook', fixture, false)).get('id'), detail.body.metadata.name, lang+theme+viewport);
  assert.equal((await ctx.fixtureUnderTest(d)).playbook, fixture.playbook, 'existing canonical package is reused');
  assert.equal((await run.req('/v1/namespaces/default/playbooks')).body.items.length, 1);
  assert.equal(new URLSearchParams(ctx.queryUnderTest('playbook', {}, false)).has('id'), false, 'missing-id negative remains distinct');
});
// A finite native delete case with one exact response-boundary mutation.
for (const mutation of [false, true]) {
  test('PARENT-EPOCH native: deleted installs group ' + (mutation ? 'rejects exact GET 200 mutant' : '404 keeps exact receipt 200'), { timeout: 55000 }, () => {
    const code = `
      import assert from 'node:assert/strict';
      import { openDriver, withPreviewResources } from './scripts/e2e/fixtures/f3/f3-driver.mjs';
      import { playbook } from './scripts/e2e/fixtures/f3/f3-playbook.mjs';
      const controller = new AbortController();
      const deadline = setTimeout(() => controller.abort(), 50000);
      try {
        await withPreviewResources(async () => {
          const d = await openDriver('epoch-delete');
          try {
            const response = d.response;
            d.response = async (url, body, method = 'GET') => {
              const result = await response(url, body, method);
              if (url === '/v1/namespaces/default/playbooks/project-chain/installs' && method === 'GET') {
                assert.equal(result.status, 404, 'Narrow mutation starts from an actual deleted-parent 404');
                console.log('EPOCH EXACT GET ' + url + ' nativeStatus=' + result.status);
                if (process.env.PARENT_EPOCH_GROUP_MUTANT === '1') return { ...result, status: 200 };
              }
              return result;
            };
            await playbook(d, 'delete');
            await d.finish();
            console.log('EPOCH DELETE PASS');
          } finally { await d.stop(); }
        }, controller.signal);
        assert.equal(controller.signal.aborted, false, 'Finite deadline cannot become success');
      } catch (error) { console.error(error.stack || error); process.exitCode = 1; }
      finally { clearTimeout(deadline); }
    `;
    let output, rejected;
    try {
      output = execFileSync(process.execPath, ['--input-type=module', '-e', code], {
        cwd: ROOT, timeout: 52000, encoding: 'utf8', maxBuffer: 4 * 1024 * 1024, stdio: ['ignore', 'pipe', 'pipe'],
        env: { ...process.env, E2E_MOCK_ONLY: '1', PARENT_EPOCH_GROUP_MUTANT: mutation ? '1' : '0', F3_RUN_ID: 'parent-epoch-delete-' + globalThis.crypto.randomUUID() },
      });
    } catch (error) { rejected = error; }
    console.log(output || rejected?.stdout || '');
    if (rejected) console.log(rejected.stderr);
    if (mutation) {
      assert.equal(rejected?.status, 1, 'Exact group-200 mutant must fail the actual case');
      assert.equal(rejected.signal, null, 'No timeout/signal substitutes for the exact 404 assertion');
      assert.match(rejected.stderr, /Deleted parent group GET \/v1\/namespaces\/default\/playbooks\/project-chain\/installs must return 404/);
      assert.match(rejected.stderr, /200 !== 404/);
      assert.match(rejected.stdout, /EPOCH EXACT GET .*\/installs nativeStatus=404/);
      console.log('EPOCH DELETE MUTANT COMMAND_EXIT=1');
    } else {
      assert.equal(rejected, undefined, 'Native positive must complete without product/driver failure');
      assert.match(output, /EPOCH EXACT GET .*\/installs nativeStatus=404/);
      assert.match(output, /EPOCH DELETE PASS/);
      console.log('EPOCH DELETE POSITIVE COMMAND_EXIT=0');
    }
  });
}

// Parent full-gate regressions execute native controllers and the unchanged
// text-node chrome scanner, not source needles or invented response adapters.
for (const [mode, claim] of [
  ["observe", "fault survives same-case navigation and native retry recovers"],
  ["playbook", "manifest deletion keeps exact receipt/resources/execution references"],
  ["data", "five raw-data leaves stay safe in four locales without exempting chrome"],
]) {
  test("PARENT-GATE: " + claim, { timeout: 55000 }, () => {
    const output = execFileSync(process.execPath, [
      path.join(ROOT, "scripts/e2e/fixtures/f3/parent-repair-evidence.mjs"), mode,
    ], {
      cwd: ROOT, timeout: 52000, encoding: "utf8", maxBuffer: 4 * 1024 * 1024,
      env: { ...process.env, E2E_MOCK_ONLY: "1", PARENT_REPAIR_LANG: "", F3_RUN_ID: "parent-node-" + mode + "-" + globalThis.crypto.randomUUID() },
    });
    assert.match(output, new RegExp("PARENT REPAIR PASS " + mode));
  });
}

for (const id of ["shift-prelayout-expanded", "shift-prelayout-collapsed", "interact-namespace-switch"]) {
  test("PARENT-GEOMETRY: native " + id, { timeout: 55000 }, () => {
    const output = execFileSync(process.execPath, [
      path.join(ROOT, "scripts/e2e/fixtures/f3/parent-repair-evidence.mjs"), "geometry",
    ], {
      cwd: ROOT, timeout: 52000, encoding: "utf8", maxBuffer: 4 * 1024 * 1024,
      env: { ...process.env, E2E_MOCK_ONLY: "1", PARENT_GEOMETRY_CASE: id, PARENT_GEOMETRY_MUTATION: "", F3_RUN_ID: "parent-geometry-node-" + id + "-" + globalThis.crypto.randomUUID() },
    });
    assert.match(output, /PARENT REPAIR PASS geometry/);
  });
}

for (const [mutation, id, rejection] of [
  ["pre-offset", "shift-prelayout-expanded", /parent geometry: premount sidebar reservation/],
  ["outer-left", "shift-prelayout-expanded", /parent geometry: mounted outer boundary/],
  ["page-x", "shift-prelayout-expanded", /parent geometry: same-document visual page x/],
  ["slot-zero-recovered", "interact-namespace-switch", /parent geometry: first-mounted slot reservation >=40/],
  ["slot-missing-recovered", "interact-namespace-switch", /parent geometry: first-mounted slot reservation >=40/],
]) {
  test("PARENT-GEOMETRY-MUTANT: native rejects " + mutation, { timeout: 55000 }, () => {
    let rejected;
    try {
      execFileSync(process.execPath, [
        path.join(ROOT, "scripts/e2e/fixtures/f3/parent-repair-evidence.mjs"), "geometry",
      ], {
        cwd: ROOT, timeout: 52000, encoding: "utf8", maxBuffer: 4 * 1024 * 1024, stdio: ["ignore", "pipe", "pipe"],
        env: { ...process.env, E2E_MOCK_ONLY: "1", PARENT_GEOMETRY_CASE: id, PARENT_GEOMETRY_MUTATION: mutation, F3_RUN_ID: "parent-geometry-mutant-" + mutation + "-" + globalThis.crypto.randomUUID() },
      });
    } catch (error) { rejected = error; }
    assert.equal(rejected?.status, 1, "The actual native mutant must fail, not hang or pass");
    assert.equal(rejected.signal, null, "No timeout/signal may stand in for the intended geometry failure");
    assert.match(rejected.stderr, rejection, "Only the exact observed boundary/first-mounted failure is accepted");
    console.log("PARENT GEOMETRY MUTANT " + mutation + " COMMAND_EXIT=" + rejected.status);
    console.log(rejected.stdout);
    console.log(rejected.stderr);
  });
}

// A native controller failure, not a fake JSON record. Fault injection is owned
// only by the new diagnostic context; original UI assertions/budgets stay intact.
for (const synthetic of [true, false]) {
  test('TRACE-ARCHIVE: native ' + (synthetic ? 'caught render failure' : 'seven-task contrast'), { timeout: 55000 }, () => {
    const code = `
      import assert from 'node:assert/strict';
      import { openDriver } from './scripts/e2e/fixtures/f3/f3-driver.mjs';
      import { fixtures, gotoPage, auditPage, ANCHORS } from './scripts/e2e/fixtures/f3/f3-ui-helper.mjs';
      const d = await openDriver('trace-archive-${synthetic ? 'synthetic' : 'contrast'}', { lang: 'es', theme: 'light' });
      try {
        ${synthetic ? `await d.context.route(/\\/graphs(?:\\.[^/]+)?\\.js(?:\\?.*)?$/, async route => {
          const response = await route.fetch();
          await route.fulfill({ response, body: (await response.text()) + '\\nwindow.AnotifyGraphs = {...window.AnotifyGraphs, taskChain() { throw new TypeError("safeSyntheticRenderError"); }};' });
        });` : ''}
        async function nativeTraceCase() {
          const f = await fixtures(d);
          for (const page of ['security', 'sources', 'trace']) {
            const from = d.report.errors.length;
            await gotoPage(d, page, f, 'es');
            await auditPage(d, { page, lang: 'es', theme: 'light', viewport: 'desktop', anchor: ANCHORS[page] }, from);
          }
          assert.equal(await d.page.locator('#trace-tasks [data-task]').count(), 7);
          // Archive the Trace document before another document clears its calls.
          await d.goto('index');
          await d.finish();
        }
        await nativeTraceCase();
      } finally {
        await d.stop();
        console.log('TRACE EVIDENCE ' + JSON.stringify({ pageErrors: d.report.errors, reportPath: d.report.reportPath }));
      }
    `;
    let rejected, output;
    try { output = execFileSync(process.execPath, ['--input-type=module', '-e', code], {
      cwd: ROOT, timeout: 52000, encoding: 'utf8', maxBuffer: 4 * 1024 * 1024,
      stdio: ['ignore', 'pipe', 'pipe'],
      env: { ...process.env, E2E_MOCK_ONLY: '1', F3_RUN_ID: 'trace-archive-' + globalThis.crypto.randomUUID(), F3_ATTEMPT_ID: '' },
    }); } catch (error) { rejected = error; output = error.stdout; }
    console.log('TRACE ARCHIVE NATIVE ' + (synthetic ? 'SYNTHETIC' : 'CONTRAST') + ' COMMAND_EXIT=' + (rejected?.status ?? 0));
    console.log(output);
    if (rejected) console.log(rejected.stderr);
    if (synthetic) {
      assert.equal(rejected?.status, 1, 'Native anchor assertion must really fail');
      assert.equal(rejected.signal, null, 'A timeout cannot substitute for a render failure');
      assert.match(rejected.stderr, /structural anchor #trace-tasks present/);
    } else assert.equal(rejected, undefined, 'Normal same-case contrast must pass');
    const saved = JSON.parse(output.split('\n').find(s => s.startsWith('TRACE EVIDENCE ')).slice(15));
    const persisted = JSON.parse(readFileSync(saved.reportPath, 'utf8'));
    assert.ok(Array.isArray(persisted.traceDocuments), 'Evidence must reach the real driver report before close');
    const traceDocs = persisted.traceDocuments.filter(d => /\/trace\.html(?:\?|$)/.test(d.snapshot.actualDocumentURL));
    assert.equal(traceDocs.length, 1, 'One archived native Trace document');
    const doc = traceDocs[0];
    for (const d of persisted.traceDocuments) {
      assert.equal(d.documentId, d.snapshot.documentId);
      assert.ok(d.responses.every(r => r.documentId === d.documentId), 'Do not bind another document response');
    }
    assert.match(doc.snapshot.actualDocumentURL, /\/es\/trace\.html\?namespace=default&traceUID=trace_mock_t1$/);
    assert.equal(doc.documentId, doc.snapshot.documentId);
    assert.equal(doc.snapshot.currentNamespace, 'default');
    assert.equal(doc.snapshot.documentLang, 'es');
    assert.equal(doc.snapshot.readyState, 'complete');
    assert.equal(doc.snapshot.busy, false);
    assert.equal(doc.snapshot.anchorCount, synthetic ? 0 : 1);
    assert.equal(doc.snapshot.taskRows, synthetic ? 0 : 7);
    assert.deepEqual(saved.pageErrors, [], 'Caught render error is not a global pageerror');
    const response = doc.responses.at(-1);
    assert.equal(response.documentId, doc.documentId);
    assert.equal(response.httpStatus, 200);
    // TraceView 是读模型：契约上没有 kind（api/events.yaml · TraceView）。
    assert.equal(response.response.kind == null, true, 'TraceView is an assembly, not a resource');
    assert.equal(response.response.tasks.count, 7);
    assert.equal(response.response.tasks.items[0].metadata.name, 'tsk_mock_1');
    assert.ok(response.parsedAtMs <= response.returnAtMs);
    assert.ok(response.returnAtMs <= doc.snapshot.atMs);
    if (synthetic) {
      const caught = doc.events.find(e => e.event === 'errorFacts:input');
      assert.equal(caught.error.name, 'TypeError');
      assert.equal(caught.error.message, 'safeSyntheticRenderError');
      assert.ok(caught.error.stack.some(s => s.includes('taskChain')));
      assert.ok(caught.state.busy, 'Observe catch before finally removes busy');
      assert.equal(caught.state.anchorCount, 0, 'Catch has cleared content');
      assert.match(doc.snapshot.errorText, /safeSyntheticRenderError/);
      assert.ok(doc.events.some(e => e.event === 'taskChain:throw-before-cleanup' && e.state.anchorCount === 1));
      assert.ok(doc.events.some(e => e.event === 'mutation-delivery' && e.state.busy === false));
    } else {
      assert.equal(doc.snapshot.errorText, '');
      assert.equal(doc.events.some(e => e.error), false);
      const next = persisted.traceDocuments.at(-1);
      assert.notEqual(next.documentId, doc.documentId, 'Subsequent index has its own Trace GET, never the old document');
      assert.match(next.snapshot.actualDocumentURL, /\/index\.html\?namespace=default$/);
      assert.equal(next.snapshot.taskRows, 0, 'Do not copy the old Trace body into index evidence');
    }
    console.log('TRACE ARCHIVE SAVED ' + JSON.stringify({ reportPath: saved.reportPath, documentId: doc.documentId, snapshot: doc.snapshot, response: { actualURL: response.actualURL, namespace: response.namespace, uid: response.uid, httpStatus: response.httpStatus, kind: response.response.kind, taskIDs: response.response.tasks.items.map(t => t.metadata.name), parseStartedAtMs: response.parseStartedAtMs, parsedAtMs: response.parsedAtMs, returnAtMs: response.returnAtMs }, caught: doc.events.filter(e => e.event === 'errorFacts:input') }));
  });
}

test('TRACE-ARCHIVE: selected response structure excludes all private payloads', async () => {
  const { traceEvidenceTools } = await import('./e2e/fixtures/f3/f3-trace-evidence.mjs');
  const T = traceEvidenceTools(), sentinel = 'TRACE_PRIVATE_SENTINEL_728f';
  const task = { kind: 'Task', metadata: { uid: 'public-uid', name: 'public-task', namespace: 'default', resourceVersion: 1 }, spec: { traceUID: 'public-trace', parentTaskId: 'parent-task', capability: { name: sentinel, version: 2 }, env: { X: sentinel }, vars: { X: sentinel }, params: { X: sentinel }, payload: sentinel, token: sentinel }, status: { phase: 'failed', result: { summary: sentinel, error: { code: sentinel, message: sentinel } } } };
  const selected = T.shape({ kind: 'Trace', traceUID: 'public-trace', tasks: [task], events: [], edges: [], pruned: [{ detail: sentinel }], env: sentinel, vars: sentinel, token: sentinel, password: sentinel, hmac: sentinel, payload: sentinel });
  assert.equal(JSON.stringify(selected).includes(sentinel), false);
  assert.equal(selected.tasks.items[0].metadata.uid, 'public-uid');
  assert.equal(selected.tasks.items[0].spec.capability.version, 2);
  assert.equal(selected.tasks.items[0].status.errorTypes.message, 'string');
  assert.deepEqual(T.apiPath('/v1/namespaces/team%20a/traces/tr%2F1?token=' + sentinel, 'http://fixture/es/trace.html'), { actualURL: 'http://fixture/v1/namespaces/team%20a/traces/tr%2F1', namespace: 'team a', uid: 'tr/1' });
  for (const p of ['/v1/traces/id', '/v1/namespaces/default/traces', '/v1/namespaces/default/traces/id/extra', '/v1/namespaces/default/tasks/id', 'http://external/v1/namespaces/default/traces/id']) assert.equal(T.apiPath(p, 'http://fixture/'), null);
  const safe = T.error(new TypeError('token="' + sentinel + '" password=' + sentinel + ' hmac=' + sentinel + ' Bearer ' + sentinel));
  assert.equal(JSON.stringify(safe).includes(sentinel), false);
  assert.equal(safe.name, 'TypeError');
});

test('TRACE-ARCHIVE: observer preserves original return Promise, this, arguments and thrown error', async () => {
  const { traceEvidenceTools, installTraceEvidence } = await import('./e2e/fixtures/f3/f3-trace-evidence.mjs');
  const promise = Promise.resolve('native-return'), originalError = new TypeError('safeSyntheticRenderError');
  const args = [{ kind: 'Task' }, { tasks: [] }];
  let receiver, received;
  const graphs = { taskChain(...values) { receiver = this; received = values; return promise; } };
  // trace 页的错误分级入口是 A.errorFacts（#378），loadErrorNode 早已不再被它调用。
  const A = { model: { task() { throw originalError; } }, errorFacts() { return promise; }, readScope() { return { namespace: 'default' }; } };
  const doc = { readyState: 'complete', documentElement: { lang: 'es' }, querySelector: () => null, querySelectorAll: () => [], getElementById: () => null, addEventListener() {} };
  const win = { Anotify: A, AnotifyGraphs: graphs, addEventListener() {} };
  const context = vm.createContext({ window: win, document: doc, navigator: { language: 'es' }, location: new URL('http://fixture/es/trace.html?namespace=default'), URL, URLSearchParams, performance: { timeOrigin: 123, now: () => 7 }, MutationObserver: class { observe() {} } });
  vm.runInContext('(' + installTraceEvidence.toString() + ')(' + traceEvidenceTools.toString() + ');', context);
  assert.equal(graphs.taskChain(...args), promise);
  assert.equal(receiver, graphs);
  assert.deepEqual(received, args);
  assert.throws(() => A.model.task(args[0]), e => e === originalError);
  assert.equal(A.errorFacts(originalError), promise);
  const scene = win.__f3TraceSnapshot();
  assert.ok(scene.events.some(e => e.event === 'task:throw-before-cleanup'));
  assert.ok(scene.events.some(e => e.event === 'errorFacts:input'));
});

/* ------------------------------------------------------------------ *
 * #454 · 节点 YAML 编辑面：`tags` 的现值来自权威读面，不是 /config
 *
 * 缺陷（P1 数据丢失）：`GET /v1/nodes/{name}/config` 是 W5 wrapper —— 只有
 * namespaces / vars / limits 三个可写键 + 只读 revision 三兄弟，**没有 tags**。
 * 页面把 `config.tags || []` 当成草稿现值，于是「这个读面没告诉我」被写成
 * 「用户把标签清空了」：任何一次表单改动都会让 `syncYAMLFromForm()` 把
 * `tags: []` 塞进 YAML 文本，保存即静默清空（YAML 与 PATCH 两条写入口都把
 * 显式空数组当清空）。tags 的现值只出现在 `GET /v1/nodes/{name}.spec.tags`。
 *
 * 这里启动**真实**页面控制器（web-src/pages/node.html 的 inline script）+
 * 真实 `Anotify.model.node`，只把「传输」和「布局」换成桩（不是本用例的被测
 * 对象），喂真实形状的两个读面，然后走用户路径：改表单 → 草稿重新序列化 →
 * 保存。把 `|| []` 写回去，这三条断言必红。
 * ------------------------------------------------------------------ */

test('R2 A1 capability editor: 只改 displayName 不走新版本、也不丢 concurrency.locks', async () => {
	const locks = [{ name: 'repo:$(vars.REPO_DIR)', mode: 'exclusive' }];
	const seed = ({ Mock }) => {
		const cap = Mock.state.capabilities.find((c) => c.ns === 'default' && c.name === 'fixer');
		cap.spec.concurrency = { maxPerNode: 2, locks: plain(locks) };
	};
	const openEditorOf = async (run) => {
		const edit = b2Find(run.get('cap-actions'), (n) => n.getAttribute && n.getAttribute('data-act') === 'edit')[0];
		assert.ok(edit, '详情页必须有编辑按钮');
		await edit.fire('click');
		await run.settle();
	};

	const run = await b2Page('capability', '?namespace=default&name=fixer', seed);
	await openEditorOf(run);
	run.get('cap-display-name').value = '修复入口（改名）';
	const form = plain(vm.runInContext('readForm()', run.ctx));
	assert.deepEqual(form.spec.concurrency, { maxPerNode: 2, locks }, 'readForm 必须原样带走 locks');

	await run.get('cap-submit').fire('click');
	await run.settle();
	const writes = run.calls.filter((c) => c.opts && c.opts.method && c.opts.method !== 'GET');
	assert.equal(writes.length, 1, '一次保存只发一个写请求');
	assert.equal(writes[0].opts.method, 'PATCH', '只改 displayName 是 PATCH（内容没变），不是 POST 新版本');

	const again = await b2Page('capability', '?namespace=default&name=fixer', seed);
	await openEditorOf(again);
	again.get('cap-concurrency').value = '3';
	await again.get('cap-submit').fire('click');
	await again.settle();
	const created = again.calls.filter((c) => c.opts && c.opts.method === 'POST').at(-1);
	assert.ok(created, '改 maxPerNode = 改内容，必须 POST 新版本');
	assert.deepEqual(plain(JSON.parse(created.opts.body).spec.concurrency), { maxPerNode: 3, locks },
		'新版本必须带着 locks（否则保存一次就撤销了互斥）');
});

test('R2 A1b capability editor: 三步步进与总可保存并存（非当前步隐藏、末步收掉下一步）', async () => {
	const run = await b2Page('capability', '?namespace=default&name=fixer');
	const edit = b2Find(run.get('cap-actions'), (n) => n.getAttribute && n.getAttribute('data-act') === 'edit')[0];
	assert.ok(edit, '详情页必须有编辑按钮');
	await edit.fire('click');
	await run.settle();
	const step = () => plain(vm.runInContext('STEPS.step', run.ctx));
	const body = (n) => run.stepBodies.find((b) => b.getAttribute('data-cap-step') === String(n));
	const chip = (n) => run.stepChips.find((c) => c.getAttribute('data-step-chip') === String(n));
	const shown = () => [1, 2, 3].map((n) => !body(n).classList.contains('hidden'));
	const current = () => [1, 2, 3].filter((n) => chip(n).classList.contains('cap-step-current'));
	assert.equal(step(), 1, '打开编辑器落在第 1 步（与新建向导一致）');
	assert.deepEqual(shown(), [true, false, false], '#1122 的原始缺陷：三步同时展开，非当前步必须隐藏');
	assert.deepEqual(current(), [1], '步骤条当前步只有第 1 枚');
	assert.equal(chip(1).getAttribute('aria-current'), 'step', '当前步对读屏可见');
	assert.equal(run.get('cap-step-back').classList.contains('hidden'), true, '第 1 步不显示「上一步」');
	assert.equal(run.get('cap-submit').className, 'btn btn-ghost', '非末步的「保存」是次要按钮');
	await run.get('cap-step-next').fire('click');
	await run.settle();
	assert.equal(step(), 2, '点「下一步」进第 2 步');
	assert.deepEqual(shown(), [false, true, false], '换步后只有第 2 步的分组可见');
	assert.deepEqual(current(), [2]);
	assert.equal(chip(1).classList.contains('cap-step-done'), true, '走过的步标成 done');
	assert.equal(run.get('cap-step-back').classList.contains('hidden'), false, '第 2 步显示「上一步」');
	run.get('cap-params').value = '{';
	await run.get('cap-step-next').fire('click');
	await run.settle();
	assert.equal(step(), 2, '本步的字段错误拦住前进（params 不是合法 JSON）');
	assert.ok(run.get('cap-form-msg').textContent, '拦住时底栏必须说明原因');
	run.get('cap-params').value = '{"type":"object","properties":{"probe":{"type":"string"}}}';
	vm.runInContext('refreshSaveAffordance()', run.ctx);
	assert.equal(
		run.get('cap-version-warn').classList.contains('hidden'),
		false,
		'内容变了就必须在第 2 步看到「保存会生成新版本」，换步不许把它藏掉',
	);
	assert.equal(run.get('cap-save-deploy').classList.contains('hidden'), true, '「保存并部署」仍只在末步出现');
	await run.get('cap-step-next').fire('click');
	await run.settle();
	assert.equal(step(), 3, '修好后进第 3 步');
	assert.deepEqual(shown(), [false, false, true]);
	assert.equal(run.get('cap-step-next').classList.contains('hidden'), true, '末步收掉「下一步」');
	await run.get('cap-step-back').fire('click');
	await run.settle();
	assert.equal(step(), 2, '「上一步」回到第 2 步');
	assert.deepEqual(shown(), [false, true, false]);
});

test('R2 A1c capability editor: 服务端 causes 落在别的步 → 先跳到那一步再聚焦', async () => {
	const run = await b2Page('capability', '?namespace=default&name=fixer');
	const edit = b2Find(run.get('cap-actions'), (n) => n.getAttribute && n.getAttribute('data-act') === 'edit')[0];
	await edit.fire('click');
	await run.settle();
	const step = () => plain(vm.runInContext('STEPS.step', run.ctx));
	await run.get('cap-step-next').fire('click');
	await run.get('cap-step-next').fire('click');
	await run.settle();
	assert.equal(step(), 3, '先站在第 3 步');
	const raw = run.sandbox.fetch;
	run.sandbox.fetch = (url, opts) => {
		if (opts && opts.method && opts.method !== 'GET') {
			return Promise.resolve(
				jsonResponse(
					{
						reason: 'BadRequest',
						message: 'spec.params.probe: unknown key',
						details: { causes: [{ field: 'spec.params.probe', message: 'unknown key' }] },
					},
					400,
				),
			);
		}
		return raw(url, opts);
	};
	await run.get('cap-submit').fire('click');
	await run.settle();
	assert.equal(step(), 2, '服务端点名 params（第 2 步）→ 从第 3 步跳回去，而不是让人对着看不见的错误');
	assert.equal(run.get('cap-params').getAttribute('aria-invalid'), 'true', '命中的控件必须被标出来');
	assert.match(b2Text(run.get('cap-banner-text')), /unknown key/, '底栏说明只留服务端结论，不吞掉');
});

// fake EventSource：followSupported 在页面求值期算出，必须在 inline script 之前装（#810 review）。
function stubEventSource(run) {
	const sources = [];
	run.sandbox.EventSource = class {
		constructor(url) {
			this.url = String(url);
			this.listeners = new Map();
			this.closed = false;
			sources.push(this);
		}
		readyState = 0; // CONNECTING：规范会在这种状态下自己重连
		addEventListener(type, fn) {
			if (!this.listeners.has(type)) this.listeners.set(type, []);
			this.listeners.get(type).push(fn);
		}
		emit(type, payload) {
			for (const fn of this.listeners.get(type) || []) fn({ type, data: JSON.stringify(payload) });
		}
		close() {
			this.closed = true;
		}
	};
	run.sources = sources;
	return run;
}

test('#810 review: one-shot logs spell out the snapshot source and time (not "complete" as if live)', async () => {
	const run = await b2Page('task', '?namespace=default&id=tsk_mock_4', (run) => {
		run.sandbox.AnotifyI18n = {
			'task.v4.logs_snapshot_at': 'snapshot written {at}',
			'task.v4.attempt': 'attempt',
			'task.v4.complete': 'complete',
		};
		const real = run.A.api;
		run.A.api = async (url, opts) => {
			if (/\/logs(\?|$)/.test(String(url))) {
				return {
					taskId: 'tsk_mock_4', attempt: 2, truncated: false,
					lines: [{ sequence: 1, stream: 'stdout', text: 'last words', at: '2026-11-30T09:00:00Z' }],
					snapshot: true, snapshotAt: '2026-11-30T09:05:00Z',
				};
			}
			return real(url, opts);
		};
	});
	const status = b2Text(run.get('logs-status'));
	assert.match(status, /snapshot written/, 'snapshot source must be in the status line, got: ' + status);
	assert.match(status, /2026/, 'the snapshot timestamp must be rendered, got: ' + status);
	assert.match(b2Text(run.get('logs-output')), /last words/);
});

test('#810 review: the snapshot note survives the end frame, and a mid-stream failure keeps the lines', async () => {
	const run = await b2Page('task', '?namespace=default&id=tsk_mock_6', (run) => {
		stubEventSource(run);
		run.sandbox.AnotifyI18n = {
			'task.v4.logs_snapshot_at': 'snapshot written {at}',
			'task.v4.logs_stream_done': 'stream done',
			'task.v4.logs_offline': 'node is offline',
			'task.v4.attempt': 'attempt',
			'task.v4.complete': 'complete',
			'task.v4.truncated': 'truncated',
			'task.v4.logs_empty': 'no output',
			'task.v4.logs': 'logs',
			'task.v4.logs_live': 'following',
		};
	});
	assert.ok(run.sources.length >= 1, 'an active task must auto-follow (a real EventSource was opened)');
	const source = run.sources.at(-1);
	source.emit('snapshot', {
		taskId: 'tsk_mock_6', attempt: 2, snapshot: true, truncated: false,
		snapshotAt: '2026-11-30T09:05:00Z', reason: 'node_offline',
		lines: [{ sequence: 4, stream: 'stdout', text: 'survives', at: '2026-11-30T09:00:00Z' }],
	});
	let status = b2Text(run.get('logs-status'));
	assert.match(status, /snapshot written/, 'snapshot source must be shown: ' + status);
	source.emit('end', { taskId: 'tsk_mock_6', attempt: 2, phase: 'failed' });
	status = b2Text(run.get('logs-status'));
	assert.match(status, /snapshot written/, 'end must not overwrite the snapshot source: ' + status);
	assert.match(status, /stream done/, 'end still says the stream finished: ' + status);
	assert.match(b2Text(run.get('logs-output')), /survives/, 'snapshot lines stay on screen');

	// 中途失败：状态行给原因，已到达的行不能被清掉（issue 要留的就是这几行）。
	const failing = await b2Page('task', '?namespace=default&id=tsk_mock_6', (run) => {
		stubEventSource(run);
		run.sandbox.AnotifyI18n = {
			'task.v4.logs_offline': 'node is offline',
			'task.v4.attempt': 'attempt',
			'task.v4.complete': 'complete',
			'task.v4.logs_live': 'following',
			'task.v4.logs': 'logs',
			'task.v4.logs_empty': 'no output',
		};
	});
	const live = failing.sources.at(-1);
	live.emit('logs', {
		taskId: 'tsk_mock_6', attempt: 2, truncated: false,
		lines: [{ sequence: 1, stream: 'stdout', text: 'kept line', at: '2026-11-30T09:00:00Z' }],
	});
	live.emit('error', { taskId: 'tsk_mock_6', attempt: 2, reason: 'node_offline', message: 'node went away' });
	const out = b2Text(failing.get('logs-output'));
	assert.match(out, /kept line/, 'a failed follow must keep the lines already received, got: ' + out);
	assert.match(b2Text(failing.get('logs-status')), /node is offline/, 'the closed reason code must be shown as human text');
	assert.doesNotMatch(b2Text(failing.get('logs-status')), /node_offline/, 'the raw machine code is not the user-facing text');
});

function fakeClock(run) {
	const pending = new Map();
	let seq = 0;
	run.sandbox.setTimeout = (fn, ms) => {
		seq += 1;
		pending.set(seq, { fn, ms });
		return seq;
	};
	run.sandbox.clearTimeout = (id) => {
		pending.delete(id);
	};
	return {
		scheduled: () => [...pending.values()].map((timer) => timer.ms),
		next() {
			const entry = [...pending.entries()][0];
			if (!entry) return false;
			pending.delete(entry[0]);
			entry[1].fn();
			return true;
		},
	};
}

test('#810 review: "previous attempt" disables live follow instead of following the current attempt', async () => {
	// 活跃任务（tsk_mock_6）：默认真开一条流，切换后它必须被关掉。用终态任务时该断言恒真。
	const run = await b2Page('task', '?namespace=default&id=tsk_mock_6', (run) => {
		stubEventSource(run);
	});
	const follow = run.get('logs-follow');
	assert.ok(follow, 'the follow button exists when EventSource is available');
	assert.equal(follow.disabled, false, 'current attempt can be followed');
	assert.ok(run.sources.filter(s => !s.closed).length >= 1, 'an active task auto-follows before the switch');
	run.get('logs-previous').value = 'true';
	await run.get('logs-previous').fire('change');
	await run.settle();
	assert.equal(follow.disabled, true, 'previous attempt cannot be followed (its attempt key lives on the node side)');
	assert.match(String(follow.getAttribute('title')), /task\.v4\.logs_follow_previous|上一次/, 'the button explains why');
	assert.equal(run.sources.filter(s => !s.closed).length, 0, 'no stream stays open while "previous" is selected');
});

test('#810 review: task facts auto-refresh while visible and never rebuild the log panel', async () => {
	const run = await b2Page('task', '?namespace=default&id=tsk_mock_6', (run) => {
		stubEventSource(run);
	});
	const clock = fakeClock(run);
	run.sandbox.document.visibilityState = 'visible';
	await run.fireDoc('visibilitychange');
	assert.deepEqual(clock.scheduled(), [5000], 'visible + running → exactly one refresh timer');

	run.sources.at(-1).emit('logs', {
		taskId: 'tsk_mock_6', attempt: 1, truncated: false,
		lines: [{ sequence: 1, stream: 'stdout', text: 'kept line', at: '2026-11-30T09:00:00Z' }],
	});
	run.Mock.state.tasks.find((task) => task.name === 'tsk_mock_6').phase = 'succeeded';
	clock.next();
	await run.settle();

	assert.equal(run.get('task-phase').getAttribute('data-phase'), 'succeeded', '相位徽章必须自己走到终态');
	assert.match(b2Text(run.get('logs-output')), /kept line/, '重画任务事实不许清掉日志面板');
	assert.deepEqual(clock.scheduled(), [], '终态之后不再排定时器');

	run.Mock.state.tasks.find((task) => task.name === 'tsk_mock_6').phase = 'running';
	run.sandbox.document.visibilityState = 'hidden';
	await run.fireDoc('visibilitychange');
	assert.deepEqual(clock.scheduled(), [], '不可见时不排定时器');
});

test('#1143 message: 连接中断只在连续轮询失败时明示，取数成功（刷新/动作回写）后立刻收掉', async () => {
  const run = await b2Page('task', '?namespace=default&id=tsk_mock_6', (run) => {
    stubEventSource(run);
    run.sandbox.AnotifyI18n = { 'task.v4.facts_stale': '连接中断，显示的是上一次取到的状态' };
    const real = run.A.api;
    let failing = false;
    run.sandbox.r1 = { failing: v => { failing = v; } };
    run.A.api = async (url, opts) => {
      if (failing && /\/tasks\/tsk_mock_6$/.test(String(url))) throw new Error('offline');
      return real(url, opts);
    };
  });
  const clock = fakeClock(run);
  run.sandbox.document.visibilityState = 'visible';
  await run.fireDoc('visibilitychange');
  const banner = () => run.get('task-facts-stale');
  assert.equal(banner().getAttribute('role'), 'status', '状态变化要能被读屏播报');
  assert.equal(banner().hidden, true, '首屏取数成功时不许先挂一条「中断」');

  run.sandbox.r1.failing(true);
  clock.next();
  await run.settle();
  assert.equal(banner().hidden, true, '一次失败还不足以断定连接中断');
  clock.next();
  await run.settle();
  assert.equal(banner().hidden, false, '连续两次失败要明示「显示的是上一次取到的状态」');
  assert.match(b2Text(banner()), /连接中断/);

  run.sandbox.r1.failing(false);
  await run.get('msg-refresh').fire('click');
  await run.settle();
  assert.equal(banner().hidden, true, '刷新拿到新数据（= 连接已恢复）后，旧计数不能把新数据说成旧的');
  assert.equal(banner().textContent, '', '告警收掉时不留残文');
  assert.equal(run.get('task-phase').getAttribute('data-phase'), 'running', '刷新真的取到了当前状态');
});

test('#810 review: a hidden tab pauses the log stream and resumes it from the last sequence', async () => {
	const run = await b2Page('task', '?namespace=default&id=tsk_mock_6', (run) => {
		stubEventSource(run);
	});
	fakeClock(run);
	const first = run.sources.at(-1);
	assert.ok(first && !first.closed, 'active task auto-follows');
	first.emit('logs', {
		taskId: 'tsk_mock_6', attempt: 1, truncated: false,
		lines: [{ sequence: 7, stream: 'stdout', text: 'before hide', at: '2026-11-30T09:00:00Z' }],
	});

	run.sandbox.document.visibilityState = 'hidden';
	await run.fireDoc('visibilitychange');
	assert.equal(first.closed, true, '切后台必须掐掉流（否则还在每秒向节点要一次日志）');

	run.sandbox.document.visibilityState = 'visible';
	await run.fireDoc('visibilitychange');
	assert.equal(run.sources.length, 2, '切回可见要续上跟随');
	assert.match(run.sources[1].url, /afterSequence=7/, '续传点：重连不重放已到的行');
	assert.match(b2Text(run.get('logs-output')), /before hide/, '已到达的行留在页面上');
});

test('#810 review: end with reason=attempt_replaced says a newer attempt took over', async () => {
	const run = await b2Page('task', '?namespace=default&id=tsk_mock_6', (run) => {
		stubEventSource(run);
		run.sandbox.AnotifyI18n = { 'task.v4.logs_stream_replaced': 'replaced by a newer attempt' };
	});
	run.sources.at(-1).emit('end', { taskId: 'tsk_mock_6', attempt: 1, phase: 'running', reason: 'attempt_replaced' });
	assert.match(b2Text(run.get('logs-status')), /replaced by a newer attempt/,
		'被新执行取代必须说清是「取代」，不是「已结束」');
});

test('#810 review: an HTTP refusal (EventSource CLOSED) stops following instead of waiting forever', async () => {
	// HTTP 非 200 是 fail-the-connection（不重连）：页面必须在 CLOSED 的 error 上收尾（#810 review 4）。
	const run = await b2Page('task', '?namespace=default&id=tsk_mock_6', (run) => {
		stubEventSource(run);
		run.sandbox.AnotifyI18n = {
			'task.v4.logs_stream_refused': 'server refused the stream',
			'task.v4.logs_live': 'following',
			'task.v4.logs_follow': 'follow live',
			'task.v4.logs_follow_stop': 'stop following',
			'task.v4.attempt': 'attempt',
			'task.v4.complete': 'complete',
			'task.v4.logs_empty': 'no output',
			'task.v4.logs': 'logs',
		};
	});
	const source = run.sources.at(-1);
	assert.ok(source && !source.closed, 'an active task auto-follows first');
	source.emit('logs', {
		taskId: 'tsk_mock_6', attempt: 1, truncated: false,
		lines: [{ sequence: 1, stream: 'stdout', text: 'kept before refusal', at: '2026-11-30T09:00:00Z' }],
	});
	source.readyState = 2; // CLOSED：非 200 时浏览器就是这样给的
	source.emit('error');
	const status = b2Text(run.get('logs-status'));
	assert.match(status, /server refused the stream/, 'the refusal reason must be shown, got: ' + status);
	assert.doesNotMatch(status, /following/, 'a refused stream must not claim to be following, got: ' + status);
	assert.equal(source.closed, true, 'a CLOSED stream must be torn down');
	assert.match(b2Text(run.get('logs-output')), /kept before refusal/, 'lines already received stay on screen');

	// CONNECTING 是规范要求自动重连的抖动：这时不能收尾（否则一次网络抖动就杀了跟随）。
	const flaky = await b2Page('task', '?namespace=default&id=tsk_mock_6', (run) => {
		stubEventSource(run);
		run.sandbox.AnotifyI18n = {
			'task.v4.logs_live': 'following',
			'task.v4.attempt': 'attempt',
			'task.v4.complete': 'complete',
			'task.v4.logs_empty': 'no output',
			'task.v4.logs': 'logs',
		};
	});
	const retrying = flaky.sources.at(-1);
	retrying.readyState = 0;
	retrying.emit('error');
	assert.equal(retrying.closed, false, 'CONNECTING must keep the EventSource open (the browser reconnects)');
	retrying.emit('logs', {
		taskId: 'tsk_mock_6', attempt: 1, truncated: false,
		lines: [{ sequence: 2, stream: 'stdout', text: 'still following', at: '2026-11-30T09:00:01Z' }],
	});
	assert.match(b2Text(flaky.get('logs-output')), /still following/, 'the follow keeps receiving lines');
	assert.match(b2Text(flaky.get('logs-status')), /following/, 'a reconnecting transport is still a live follow');
});

test('#810 review: trace auto-refresh label disappears once every task is terminal', async () => {
	const run = traceStartup();
	run.sandbox.document.visibilityState = 'visible';
	run.loadGraphs();
	await run.fireDomReady();
	await run.settle();
	const label = run.get('trace-auto');
	assert.equal(label.hidden, false, 'an active task keeps the label visible');
	for (const task of run.Mock.state.tasks) task.phase = 'succeeded';
	await run.get('trace-refresh').fire('click');
	await run.settle();
	assert.equal(label.hidden, true, 'all-terminal: the timer AND the label must stop (no stale "auto-refreshing")');
});

function paletteSelectorParts(selector) {
	const parts = [];
	for (const raw of String(selector).split(",")) {
		const text = raw.trim();
		if (!text) continue;
		const tag = text.match(/^([a-z][a-z0-9]*)/i);
		const rest = tag ? text.slice(tag[0].length) : text;
		const attrs = [...rest.matchAll(/\[([a-zA-Z0-9_:@.-]+)(?:="([^"]*)")?\]/g)];
		const consumed = (tag ? tag[0] : "") + attrs.map((m) => m[0]).join("");
		parts.push({ tag: tag ? tag[0].toLowerCase() : "", attrs, exact: consumed === text });
	}
	return parts;
}

function paletteSelectorMatches(selector, probe) {
	const parts = paletteSelectorParts(selector);
	return parts.some((part) => {
		if (!part.exact) return false;
		if (part.tag && String(probe.tag || "").toLowerCase() !== part.tag) return false;
		return part.attrs.every((a) => {
			const got = probe.attr(a[1]);
			return a[2] === undefined ? got !== null : got === a[2];
		});
	});
}

function paletteSelectorSupported(selector) {
	return paletteSelectorParts(selector).every((part) => part.exact);
}

function paletteDom() {
	const links = [];
	const handlers = new Map();
	const byId = new Map();
	const registry = [];
	const probeOf = (node) => ({ tag: node.tagName, attr: (name) => node.getAttribute(name) });
	const findAll = (sel) => registry.filter((node) => paletteSelectorMatches(sel, probeOf(node)));
	const doc = {
		documentElement: fakeNode("html"),
		head: fakeNode("head"),
		body: fakeNode("body"),
		activeElement: null,
		cookie: "",
		fonts: { ready: Promise.resolve() },
		createElement(tag) {
			const node = fakeNode(tag);
			node.offsetWidth = 10;
			node.offsetHeight = 10;
			node.focus = () => {
				doc.activeElement = node;
			};
			node.blur = () => {
				if (doc.activeElement === node) doc.activeElement = doc.body;
			};
			return node;
		},
		createElementNS: (_ns, tag) => fakeNode(tag),
		createTextNode: (text) => ({ nodeType: 3, textContent: String(text) }),
		getElementById: (id) => byId.get(id) || null,
		querySelector(sel) {
			const first = findAll(sel)[0];
			return first || null;
		},
		querySelectorAll(sel) {
			if (sel === "#app-shell a.side-link") return links;
			if (sel === ".modal-backdrop") {
				return doc.body.children.filter(
					(n) => n && n.nodeType === 1 && String(n.className).split(/\s+/).includes("modal-backdrop"),
				);
			}
			return findAll(sel);
		},
		addEventListener(type, fn) {
			if (!handlers.has(type)) handlers.set(type, []);
			handlers.get(type).push(fn);
		},
		removeEventListener() {},
		dispatchEvent: () => true,
	};
	const el = (tag, id) => {
		const node = doc.createElement(tag);
		node.matches = (sel) => paletteSelectorMatches(sel, probeOf(node));
		if (id) {
			node.setAttribute("id", id);
			node.id = id;
			byId.set(id, node);
		}
		registry.push(node);
		return node;
	};
	return { doc, el, links, byId, handlers, registry };
}

function loadPalette(opts = {}) {
	const dom = paletteDom();
	const base = makeSandbox({ ...opts, document: dom.doc });
	const ctx = vm.createContext(base.sandbox);
	vm.runInContext("globalThis.window = globalThis; globalThis.self = globalThis;", ctx);
	vm.runInContext(PARTIALS_SRC, ctx, { filename: "web/partials.js" });
	vm.runInContext(PALETTE_SRC, ctx, { filename: "web/palette.js" });
	const fire = (type, event) => {
		let prevented = false;
		const payload = Object.assign(
			{
				defaultPrevented: false,
				preventDefault() {
					prevented = true;
				},
			},
			event,
		);
		for (const fn of dom.handlers.get(type) || []) fn(payload);
		return prevented;
	};
	return { ...base, dom, fire, A: base.sandbox.Anotify, P: base.sandbox.AnotifyPalette };
}

test("#1057 palette: ⌘K 打开面板、Esc/关闭归还焦点，输入框内单键不触发页面动作", () => {
	const run = loadPalette({ pathname: "/events.html", search: "?namespace=prod" });
	const { doc } = run.dom;
	const backdrop = () => doc.body.children.find((n) => n && n.getAttribute("id") === "anotify-palette");
	const trigger = run.dom.el("button", "ev-refresh");
	trigger.setAttribute("data-palette-refresh", "");
	let clicks = 0;
	trigger.click = () => {
		clicks += 1;
	};
	doc.activeElement = trigger;
	assert.equal(backdrop(), undefined, "面板是懒建的：未按键前不进 DOM");

	assert.equal(run.fire("keydown", { key: "k", metaKey: true, target: doc.body }), true, "⌘K 必须吃掉默认动作");
	const panel = backdrop();
	assert.ok(panel, "⌘K 之后面板真的挂进文档");
	assert.equal(panel.classList.contains("hidden"), false, "打开后不再是 hidden");

	run.P.close();
	assert.ok(panel.classList.contains("is-closing"), "关闭走 openModal 的退场态");
	assert.equal(doc.activeElement, trigger, "关闭后焦点回到打开它的元素（modal 焦点体系）");

	run.fire("keydown", { key: "r", target: doc.body });
	assert.equal(clicks, 1, "页面内 r 刷新走当前页的刷新按钮");
	run.fire("keydown", { key: "r", target: { tagName: "INPUT", id: "some-field" } });
	assert.equal(clicks, 1, "输入框聚焦时 r 不吞按键，也不触发刷新");
	run.fire("keydown", { key: "n", target: { tagName: "DIV", isContentEditable: true } });
	assert.equal(clicks, 1, "contenteditable 同样短路");

	const help = () => doc.body.children.find((n) => n && n.getAttribute("id") === "anotify-shortcuts");
	run.fire("keydown", { key: "?", target: doc.body });
	assert.ok(help(), "? 唤出快捷键帮助（复用同一个 modal 体系）");
	assert.equal(help().classList.contains("hidden"), false);
	run.P.closeHelp();
});

test("#1287 palette: release 页复制当前标识取安装 release，不再取预案 id", () => {
	const run = loadPalette({ pathname: "/release.html", search: "?namespace=default&id=pb_probe&release=rel_probe" });
	const copy = run.P.commands().find((cmd) => cmd.id === "page:copy");
	assert.ok(copy, "release 页应出现复制当前标识命令");
	assert.equal(copy.value, "rel_probe", "复制的值必须是当前安装而不是预案名");
	assert.equal(copy.hint, "rel_probe", "命令提示里展示的也必须是当前安装");
});

test("#1287 顶栏命令面板入口：移动端保留，点击打开命令面板，提示快捷键", async () => {
	const h = await layoutHarness();
	try {
		h.run.A.mountLayout({ active: "index", title: "总览" });
		const btn = h.ids.get("palette-open");
		assert.ok(btn, "顶栏必须有命令面板入口按钮");
		assert.equal(btn.tagName, "BUTTON", "入口必须是真的按钮");
		const cls = String(btn.className || "").split(/\s+/);
		assert.ok(cls.includes("app-icon-btn"), "入口复用顶栏图标按钮样式");
		assert.equal(cls.includes("hidden") || cls.includes("lg:hidden"), false, "移动端也必须保留入口");
		assert.equal(btn.style.display, undefined, "入口不能被内联 display:none 藏掉");
		const label = String(btn.getAttribute("aria-label") || "").trim();
		assert.ok(label, "入口必须有 aria-label");
		assert.match(String(btn.getAttribute("title") || ""), /⌘K \/ Ctrl K/, "标题提示快捷键");
		assert.equal(btn.getAttribute("aria-keyshortcuts"), "Meta+K Control+K");
		vm.runInContext(PALETTE_SRC, h.run.ctx, { filename: "web/palette.js" });
		const backdrop = () => h.doc.body.children.find((n) => n && n.getAttribute && n.getAttribute("id") === "anotify-palette");
		assert.equal(backdrop(), undefined, "点击前面板是懒建的");
		btn.click();
		const panel = backdrop();
		assert.ok(panel, "点击入口后命令面板挂进 DOM");
		assert.equal(panel.classList.contains("hidden"), false, "点击入口后面板打开");
	} finally {
		for (const id of h.timers) clearInterval(id);
	}
});

test("#1057 palette: / 聚焦当前页搜索，Esc 先清空再把焦点还回去", () => {
	const run = loadPalette({ pathname: "/sources.html" });
	const { doc } = run.dom;
	const field = run.dom.el("input", "src-search");
	field.setAttribute("type", "search");
	field.value = "";
	const origin = run.dom.el("button", "btn-new");
	doc.activeElement = origin;

	run.fire("keydown", { key: "/", target: doc.body });
	assert.equal(doc.activeElement, field, "/ 把焦点搬进当前页搜索框");

	field.value = "src";
	run.fire("keydown", { key: "Escape", target: field });
	assert.equal(field.value, "", "Esc 第一次清空搜索");
	assert.equal(doc.activeElement, field, "清空后仍留在搜索框里");

	run.fire("keydown", { key: "Escape", target: field });
	assert.equal(doc.activeElement, origin, "搜索已空时 Esc 把焦点还给原来的位置");
});

test("#1057 palette: 命令集来自侧栏 NAV + 本页动作，过滤与标识提取是纯函数", () => {
	const run = loadPalette({ pathname: "/node.html", search: "?id=node-a" });
	const { doc, links } = run.dom;
	const navLink = (href, label) => {
		const link = doc.createElement("a");
		link.setAttribute("href", href);
		link.dataset.label = label;
		return link;
	};
	links.push(navLink("events.html", "事件流"), navLink("nodes.html", "节点"));
	const field = run.dom.el("input", "ev-source");
	field.setAttribute("data-palette-search", "");
	const refresh = run.dom.el("button", "ev-refresh");
	refresh.setAttribute("data-palette-refresh", "");
	const created = run.dom.el("button", "btn-new");
	created.setAttribute("data-palette-create", "");
	created.textContent = "新建源";
	let createdClicks = 0;
	created.click = () => {
		createdClicks += 1;
	};

	const all = run.P.commands();
	const nav = Array.from(all.filter((cmd) => cmd.group === "nav"), (cmd) => cmd.label);
	assert.deepEqual(nav, ["事件流", "节点"], "跳页命令 = 侧栏真实链接的文案与 href（高亮与 URL 同源）");
	const labels = Array.from(all.filter((cmd) => cmd.group === "page"), (cmd) => cmd.label);
	assert.ok(labels.some((x) => "新建源" === x), "当前页有 #btn-new 时出现「新建源」");
	const copy = all.find((cmd) => cmd.value);
	assert.equal(copy.value, "node-a", "复制当前标识取 URL 上的标识（id 优先）");
	assert.equal(run.P.identityOf("?namespace=prod&name=src-a"), "src-a", "name 先于 namespace");
	assert.equal(run.P.identityOf("?namespace=default&id=pb_probe&release=rel_probe"), "rel_probe", "release 页的当前标识是安装，不是预案名");
	assert.equal(run.P.identityOf("?namespace=default&id=pb_probe&release="), "pb_probe", "release 为空时回落到预案 id");
	assert.equal(run.P.identityOf(""), "", "没有参数就没有可复制的标识");
	assert.deepEqual({ ...run.P.paramsOf("?a=1&b=x%20y&a=9") }, { a: "1", b: "x y" }, "参数解析不进原型、首个值生效");

	const filtered = run.P.filterCommands(all, "节");
	assert.deepEqual(Array.from(filtered, (cmd) => cmd.label), ["节点"], "过滤按标签做子串匹配");
	assert.equal(run.P.filterCommands(all, "   ").length, all.length, "空白查询等于不过滤");
	assert.equal(run.P.isEditableTarget({ tagName: "textarea" }), true);
	assert.equal(run.P.isEditableTarget({ tagName: "div" }), false);
	assert.ok(field && refresh, "页面控件都在文档里");

	all.find((cmd) => cmd.group === "nav" && cmd.label === "节点").run();
	assert.equal(run.location.href, "nodes.html", "执行跳页 = 侧栏链接的 href（URL 与高亮一致）");
	all.find((cmd) => cmd.id === "page:create").run();
	assert.equal(createdClicks, 1, "执行「新建源」点的是页面自己的新建按钮");
});

const PALETTE_EXEMPT_PAGES = new Map([
	["admin.html", "页头只有角色徽章；system-reload 只重载系统配置面板，不当整页刷新"],
	["docs.html", "参考文档页，无搜索/刷新/新建动作"],
	["release.html", "卸载/恢复是破坏性操作，只留显式点击，不给单键快捷键"],
]);

function palettePageLayout(src) {
	const hint = String(src).slice(0, 200).match(/<!--\s*layout:\s*([a-z0-9_-]+)\s*-->/);
	return hint ? hint[1] : "base";
}

function paletteScanTags(html) {
	const out = [];
	for (const m of String(html).matchAll(/<(button|a|input|textarea)\b([^>]*)>/gi)) {
		const attrs = {};
		for (const a of m[2].matchAll(/([a-zA-Z0-9_:@.-]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'))?/g)) {
			attrs[a[1].toLowerCase()] = a[2] ?? a[3] ?? "";
		}
		const tag = m[1].toLowerCase();
		out.push({ tag, attrs, probe: { tag, attr: (name) => (Object.hasOwn(attrs, name) ? attrs[name] : null) } });
	}
	return out;
}

function palettePageActions(html) {
	const blocks = [];
	for (const m of String(html).matchAll(/<div\b[^>]*class="[^"]*page-actions[^"]*"[^>]*>/gi)) {
		const start = m.index + m[0].length;
		const end = html.indexOf("</div>", start);
		blocks.push(html.slice(start, end < 0 ? html.length : end));
	}
	return blocks;
}

function palettePageControls(html) {
	const tags = paletteScanTags(html);
	const search = tags.filter((t) => paletteSelectorMatches("input[type=search], [data-palette-search]", t.probe));
	const refresh = tags.filter((t) => paletteSelectorMatches("[data-palette-refresh]", t.probe));
	const create = tags.filter((t) => paletteSelectorMatches("[data-palette-create]", t.probe));
	return { tags, search, refresh, create };
}

test("#1103 palette: 发现规则只看 DOM 特征，守卫能独立复算每个选择器", () => {
	const run = loadPalette({ pathname: "/docs.html" });
	const selectors = run.P.selectors;
	assert.deepEqual(Object.keys(selectors).sort(), ["create", "refresh", "search"]);
	for (const [name, selector] of Object.entries(selectors)) {
		assert.ok(paletteSelectorSupported(selector), `守卫读不懂 ${name} 的选择器：${selector}`);
	}
	assert.equal(paletteSelectorMatches(selectors.search, { tag: "input", attr: (n) => (n === "type" ? "search" : null) }), true);
	assert.equal(paletteSelectorMatches(selectors.search, { tag: "input", attr: () => null }), false, "普通输入框不是本页搜索");
	assert.equal(paletteSelectorMatches(selectors.refresh, { tag: "button", attr: () => null }), false, "没有标注就不算刷新目标");
});

test("#1103 palette: 能力页的 / r n 打到 DOM 标注的控件，命令标签取自按钮文案", () => {
	const run = loadPalette({ pathname: "/capabilities.html" });
	const { doc } = run.dom;
	const field = run.dom.el("input", "caps-search");
	field.setAttribute("type", "search");
	const refresh = run.dom.el("button", "caps-refresh");
	refresh.setAttribute("data-palette-refresh", "");
	const create = run.dom.el("button", "caps-new");
	create.setAttribute("data-palette-create", "");
	create.textContent = "+ 新建能力";
	let refreshed = 0;
	let created = 0;
	refresh.click = () => {
		refreshed += 1;
	};
	create.click = () => {
		created += 1;
	};

	assert.equal(run.fire("keydown", { key: "/", target: doc.body }), true, "/ 必须吃掉默认动作并聚焦本页搜索");
	assert.equal(doc.activeElement, field, "type=search 的输入框就是本页搜索目标");
	run.fire("keydown", { key: "r", target: doc.body });
	assert.equal(refreshed, 1, "r 点的是标注了 data-palette-refresh 的按钮");
	run.fire("keydown", { key: "n", target: doc.body });
	assert.equal(created, 1, "n 点的是标注了 data-palette-create 的按钮");

	const page = Array.from(run.P.commands().filter((cmd) => cmd.group === "page"));
	const refreshCmd = page.find((cmd) => cmd.id === "page:refresh");
	assert.equal(refreshCmd.key, "r", "命令面板里的刷新与 r 是同一个目标");
	const createCmd = page.find((cmd) => cmd.id === "page:create");
	assert.equal(createCmd.label, "新建能力", "命令标签来自页面按钮文案（去掉前导 +）");
	assert.equal(createCmd.key, "n");
	createCmd.run();
	assert.equal(created, 2, "执行命令面板里的新建与 n 同一条路径");
});

test("#1103 palette: 无目标的页面上 / r n 给出提示，不再静默无反应", () => {
	const run = loadPalette({ pathname: "/docs.html" });
	const { doc } = run.dom;
	const hints = [];
	run.A.toast = (message) => hints.push(String(message));

	run.fire("keydown", { key: "r", target: doc.body });
	run.fire("keydown", { key: "n", target: doc.body });
	run.fire("keydown", { key: "/", target: doc.body });

	assert.equal(hints.length, 3, "三个快捷键各自都给一次反馈");
	for (const hint of hints) assert.ok(hint && !hint.startsWith("palette."), `提示必须是真文案：${hint}`);
	assert.equal(
		run.P.commands().some((cmd) => cmd.group === "page"),
		false,
		"没有目标就不该凭空造出本页动作",
	);
});

test("#1103 palette: 枚举全部页面，每页的搜索/刷新/新建控件都必须被 DOM 标注覆盖", () => {
	const selectors = loadPalette({ pathname: "/docs.html" }).P.selectors;
	const pagesDir = path.join(ROOT, "web-src/pages");
	const pages = readdirSync(pagesDir).filter((name) => name.endsWith(".html")).sort();
	assert.ok(pages.length >= 20, `只扫到 ${pages.length} 个页面，枚举本身坏了`);

	const covered = [];
	for (const name of pages) {
		const src = readFileSync(path.join(pagesDir, name), "utf8");
		const controls = palettePageControls(src);
		for (const tag of controls.search) {
			assert.ok(
				paletteSelectorMatches(selectors.search, tag.probe),
				`${name}: 搜索框 ${tag.attrs.id || "(no-id)"} 不在 palette 的发现规则内`,
			);
		}
		for (const tag of controls.tags) {
			const id = String(tag.attrs.id || "");
			if (!/(^|-)(refresh|reload|rescan)$/i.test(id)) continue;
			assert.ok(
				Object.hasOwn(tag.attrs, "data-palette-refresh") || String(tag.attrs["data-palette-skip"] || "").trim(),
				`${name}: 刷新样按钮 #${id} 既没有 data-palette-refresh 也没有带理由的 data-palette-skip`,
			);
		}
		for (const block of palettePageActions(src)) {
			for (const tag of paletteScanTags(block)) {
				if (!String(tag.attrs.class || "").split(/\s+/).includes("btn-primary")) continue;
				assert.ok(
					Object.hasOwn(tag.attrs, "data-palette-create") || String(tag.attrs["data-palette-skip"] || "").trim(),
					`${name}: 页头主操作 #${tag.attrs.id || "(no-id)"} 既没有 data-palette-create 也没有带理由的 data-palette-skip`,
				);
			}
		}
		for (const tag of controls.tags) {
			const marks = ["data-palette-search", "data-palette-refresh", "data-palette-create"].filter((k) =>
				Object.hasOwn(tag.attrs, k),
			);
			if (!marks.length) continue;
			assert.ok(tag.attrs.id, `${name}: ${marks.join("/")} 必须挂在带 id 的元素上，否则快捷键目标无法定位`);
			const allowed = marks.includes("data-palette-search") ? ["input"] : ["button", "a"];
			assert.ok(allowed.includes(tag.tag), `${name}: ${marks.join("/")} 挂在 <${tag.tag}> 上，语义不对`);
		}

		if (palettePageLayout(src) === "base") {
			const any = controls.search.length + controls.refresh.length + controls.create.length;
			if (!any) {
				assert.ok(
					PALETTE_EXEMPT_PAGES.has(name),
					`${name}: 加载了命令面板却没有任何可发现的搜索/刷新/新建目标（新页面忘了标注？）`,
				);
			} else {
				covered.push(name);
			}
		}
	}

	for (const name of PALETTE_EXEMPT_PAGES.keys()) {
		assert.ok(pages.includes(name), `豁免清单里的 ${name} 已不存在，删掉这条`);
		assert.ok(!covered.includes(name), `${name} 已经有目标了，删掉豁免`);
	}
	assert.ok(covered.length >= 15, `只有 ${covered.length} 个页面有目标，覆盖面不对`);
});

function focusRowsDom() {
	const doc = {
		documentElement: fakeNode("html"),
		body: fakeNode("body"),
		activeElement: null,
		createElement: (tag) => hook(fakeNode(tag)),
		createElementNS: (_ns, tag) => hook(fakeNode(tag)),
		createTextNode: (text) => ({ nodeType: 3, textContent: String(text) }),
		getElementById: () => null,
		querySelector: () => null,
		querySelectorAll: () => [],
		addEventListener() {},
		removeEventListener() {},
		dispatchEvent: () => true,
	};
	const hook = (node) => {
		node.focus = () => {
			doc.activeElement = node;
		};
		return node;
	};
	const matches = (node, selector) => {
		const one = (raw) => {
			const sel = String(raw).trim();
			if (!sel) return false;
			const attr = /^\[([\w-]+)(?:="([^"]*)")?\]$/.exec(sel);
			if (attr) {
				const value = node.getAttribute(attr[1]);
				if (value == null) return false;
				return attr[2] === undefined || value === attr[2];
			}
			const cls = /^\.([\w-]+)$/.exec(sel);
			if (cls) return String(node.getAttribute("class") || "").split(/\s+/).includes(cls[1]);
			const typed = /^([a-z0-9]+)(.*)$/.exec(sel);
			if (!typed) return false;
			if (String(node.tagName).toLowerCase() !== typed[1]) return false;
			const rest = typed[2];
			if (!rest) return true;
			if (rest === ":not([disabled])") return !node.disabled;
			if (rest === "[href]") return node.getAttribute("href") != null;
			if (rest === ':not([contenteditable="false"])') return true;
			if (rest === ':not([tabindex="-1"])') return node.getAttribute("tabindex") !== "-1";
			return false;
		};
		return String(selector).split(",").some(one);
	};
	const descendants = (root) => {
		const out = [];
		const walk = (node) => {
			for (const child of node.children) {
				out.push(child);
				walk(child);
			}
		};
		walk(root);
		return out;
	};
	const wire = (node) => {
		node.parentElement = node.parentElement || null;
		node.querySelectorAll = (sel) => descendants(node).filter((child) => matches(child, sel));
		node.querySelector = (sel) => descendants(node).find((child) => matches(child, sel)) || null;
		node.contains = (other) => {
			let cur = other;
			while (cur) {
				if (cur === node) return true;
				cur = cur.parentElement || null;
			}
			return false;
		};
		return node;
	};
	const make = (tag, attrs = {}) => {
		const node = doc.createElement(tag);
		for (const [key, value] of Object.entries(attrs)) node.setAttribute(key, value);
		return wire(node);
	};
	const adopt = (parent) => {
		for (const child of parent.children) child.parentElement = parent;
	};
	const list = make("div", { id: "list" });
	const rows = [];
	const addRow = (name, opts = {}) => {
		const row = make("div", { "data-name": name });
		const title = make("a", { href: "#row-" + name });
		const edit = make("button", { "data-act": "edit" });
		const del = make("button", { "data-act": "delete" });
		row.append(title, edit, del);
		const more = opts.more ? make("button", { class: "btn act-more" }) : null;
		if (more) row.append(more);
		adopt(row);
		list.append(row);
		adopt(list);
		rows.push(row);
		return { row, title, edit, del, more };
	};
	const clear = () => {
		list.replaceChildren();
		rows.length = 0;
	};
	return { doc, list, rows, addRow, clear };
}

test("#1059 ⋯ 菜单：键盘打开聚焦首项、方向键/Home/End 循环、Esc 回到触发器，只读项不进环", () => {
	const dom = focusRowsDom();
	const { A } = loadAnotify({ document: dom.doc });
	let ran = 0;
	const wrap = A.actionMenu([
		{ label: "版本", value: "rv-7", info: true },
		{ label: "试运行", act: "dry", run() {} },
		{ label: "删除", act: "delete", danger: true, run() { ran += 1; } },
	]);
	const trigger = wrap.children[0];
	const menu = wrap.children[1];
	const info = menu.children[0];
	const dry = menu.children[1];
	const del = menu.children[2];
	const key = (target, k) => {
		let prevented = false;
		let stopped = false;
		menu.onkeydown({
			key: k,
			target,
			preventDefault() { prevented = true; },
			stopPropagation() { stopped = true; },
		});
		return { prevented, stopped };
	};

	assert.equal(info.getAttribute("role"), "menuitem", "只读信息项仍是菜单项");
	assert.equal(info.getAttribute("aria-disabled"), "true", "只读信息项标成 disabled");
	assert.equal(info.disabled, true, "只读信息项不可聚焦、不可点");
	assert.equal(info.children[1].getAttribute("class"), "act-item-hint mono", "版本令牌用 mono 提示样式，与 sources 的本地副本同形");

	dom.doc.activeElement = trigger;
	trigger.onclick({ detail: 0 });
	assert.equal(trigger.getAttribute("aria-expanded"), "true");
	assert.equal(dom.doc.activeElement, dry, "键盘打开（detail 0）焦点落在第一个可执行项，跳过只读项");

	assert.deepEqual(key(dry, "ArrowDown"), { prevented: true, stopped: true }, "ArrowDown 被菜单吃掉，不冒泡到页面");
	assert.equal(dom.doc.activeElement, del, "ArrowDown 走到下一项");
	assert.equal(key(del, "ArrowDown").prevented, true);
	assert.equal(dom.doc.activeElement, dry, "末项再按 ArrowDown 回到首项（循环）");
	assert.equal(key(dry, "ArrowUp").prevented, true);
	assert.equal(dom.doc.activeElement, del, "首项 ArrowUp 循环到末项");
	assert.equal(key(del, "Home").prevented, true);
	assert.equal(dom.doc.activeElement, dry, "Home 回到首项");
	assert.equal(key(dry, "End").prevented, true);
	assert.equal(dom.doc.activeElement, del, "End 到末项");
	assert.equal(key(del, "a").prevented, false, "无关按键不拦");
	assert.equal(dom.doc.activeElement, del);

	assert.equal(key(del, "Escape").prevented, true);
	assert.equal(menu.classList.contains("hidden"), true, "Esc 收起菜单");
	assert.equal(trigger.getAttribute("aria-expanded"), "false");
	assert.equal(dom.doc.activeElement, trigger, "Esc 把焦点还给触发器");

	const other = dom.addRow("src-x");
	dom.doc.activeElement = other.edit;
	trigger.onclick({ detail: 1 });
	assert.equal(dom.doc.activeElement, other.edit, "鼠标打开（detail 1）不抢焦点（点了就点，别把人拽走）");
	del.onclick();
	assert.equal(ran, 1, "点条目执行动作");
	assert.equal(menu.classList.contains("hidden"), true, "点完收菜单");
});

test("#1059 A.focusAfterRender：重渲染后按 行键 + 动作名 找回焦点，删行给下一行，空列表给容器", () => {
	const dom = focusRowsDom();
	const { A } = loadAnotify({ document: dom.doc });
	assert.equal(typeof A.focusAfterRender, "function", "focusAfterRender 是共享 helper（页面不再各写一份）");

	const a = dom.addRow("src-a");
	const b = dom.addRow("src-b");
	dom.doc.activeElement = b.edit;
	const restore = A.focusAfterRender(dom.list);

	dom.clear();
	const a2 = dom.addRow("src-a");
	const b2 = dom.addRow("src-b");
	assert.equal(restore(), true, "同一行还在：真的回收了焦点");
	assert.equal(dom.doc.activeElement, b2.edit, "回到同一行的同一个动作（data-name + data-act）");

	dom.doc.activeElement = b2.edit;
	const drop = A.focusAfterRender(dom.list);
	dom.clear();
	const only = dom.addRow("src-a");
	assert.equal(drop(), true);
	assert.equal(dom.doc.activeElement, only.edit, "同一行消失：焦点给相邻行的同一个动作（data-act 对齐）");
	assert.equal(only.title.getAttribute("data-act"), null);

	dom.doc.activeElement = only.edit;
	const empty = A.focusAfterRender(dom.list);
	dom.clear();
	assert.equal(empty(), true);
	assert.equal(dom.list.getAttribute("tabindex"), "-1", "没有行了：列表容器自己接住焦点");
	assert.equal(dom.doc.activeElement, dom.list);

	const again = dom.addRow("src-a");
	dom.doc.activeElement = dom.doc.body;
	assert.equal(A.focusAfterRender(dom.list)(), false, "焦点本来就不在列表里：不插手");
	const menuItem = dom.addRow("src-a").del;
	dom.doc.activeElement = dom.doc.body;
	const fromOrigin = A.focusAfterRender(dom.list, menuItem);
	dom.clear();
	const rebuilt = dom.addRow("src-a");
	assert.equal(fromOrigin(), true, "显式给 origin（菜单项在收起后已经失焦）也能找回它所在的行");
	assert.equal(dom.doc.activeElement, rebuilt.del, "按 origin 的 data-act 落回同一行的同一动作");
	assert.ok(again);
});

test("#1141 A.focusAfterRender：菜单项没有 data-act 时，prefer 指定的 ⋯ 入口优先于行首链接", () => {
	const dom = focusRowsDom();
	const { A } = loadAnotify({ document: dom.doc });
	const row = dom.addRow("src-a", { more: true });
	const menuItem = row.title;
	const restore = A.focusAfterRender(dom.list, menuItem, ".act-more");
	const plain = A.focusAfterRender(dom.list, menuItem);
	dom.clear();
	const rebuilt = dom.addRow("src-a", { more: true });
	assert.equal(restore(), true);
	assert.equal(dom.doc.activeElement, rebuilt.more, "焦点回到同一行的 ⋯ 入口，而不是行内标题链接");
	assert.equal(plain(), true);
	assert.equal(dom.doc.activeElement, rebuilt.title, "不给 prefer 时仍按旧规则退回行内首个可聚焦元素");
});

test("#1106 A.focusAfterRender：同一行的动作按钮被停用后，由行自己接住焦点", () => {
	const dom = focusRowsDom();
	const { A } = loadAnotify({ document: dom.doc });
	dom.addRow("src-a");
	const b = dom.addRow("src-b");
	dom.doc.activeElement = b.del;
	const restore = A.focusAfterRender(dom.list);

	dom.clear();
	dom.addRow("src-a");
	const b2 = dom.addRow("src-b");
	b2.del.setAttribute("disabled", "");
	b2.row.removeChild(b2.edit);
	b2.row.removeChild(b2.title);
	assert.equal(restore(), true);
	assert.equal(dom.doc.activeElement, b2.row, "停用后按钮不再可聚焦：焦点落在同一行，不回 <body>");
	assert.equal(b2.row.getAttribute("tabindex"), "-1", "行自己补上可编程聚焦的 tabindex");
});

test("#1106 A.focusAfterRender：行没了优先给相邻行的同一个动作，而不只是首个可聚焦元素", () => {
	const dom = focusRowsDom();
	const { A } = loadAnotify({ document: dom.doc });
	const a = dom.addRow("src-a");
	dom.addRow("src-b");
	dom.doc.activeElement = a.del;
	const restore = A.focusAfterRender(dom.list);

	dom.clear();
	const next = dom.addRow("src-b");
	dom.addRow("src-c");
	assert.equal(restore(), true);
	assert.equal(dom.doc.activeElement, next.del, "相邻行的同一动作（data-act=delete）优先于行首链接");

	dom.doc.activeElement = next.del;
	const noSame = A.focusAfterRender(dom.list);
	dom.clear();
	const bare = dom.addRow("src-b");
	bare.row.removeChild(bare.del);
	bare.row.removeChild(bare.edit);
	assert.equal(noSame(), true);
	assert.equal(dom.doc.activeElement, bare.title, "相邻行没有同名动作：退回该行首个可聚焦元素");
});

test("#1106 security / keys 的有行操作列表都接上了行键与焦点回收", () => {
	const pages = {
		security: readFileSync(path.join(ROOT, "web-src/pages/security.html"), "utf8"),
		keys: readFileSync(path.join(ROOT, "web-src/pages/keys.html"), "utf8"),
	};
	for (const pattern of [
		/"data-uid": p\.id/,
		/"data-uid": s\.id/,
		/"data-act": "rename"/,
		/"data-act": "delete"/,
		/"data-act": "revoke"/,
	])
		assert.match(pages.security, pattern, "security 的行与动作按钮必须带行键 / data-act");
	for (const pattern of [/"data-uid": k\.id/, /"data-act": "revoke"/])
		assert.match(pages.keys, pattern, "keys 的行与停用按钮必须带行键 / data-act");
	assert.match(pages.security, /focusAfterRender\("#passkey-list", trigger\)/, "Passkey 列表删完要回收焦点：host 必须是能解析的选择器");
	assert.match(pages.security, /focusAfterRender\("#session-list", trigger\)/, "会话列表吊销后要回收焦点：host 必须是能解析的选择器");
	assert.doesNotMatch(pages.security, /focusAfterRender\("(?:passkey|session)-list"/, "裸 id 会被当成标签选择器，解析不到 #passkey-list / #session-list");
	assert.match(pages.keys, /focusAfterRender\(\$\("keys-body"\)/, "keys 列表停用后要回收焦点");
	for (const [name, src] of Object.entries(pages))
		assert.doesNotMatch(src, /onclick: \(\) => (deletePasskey|revokeSession|revokeKey)\(/, name + "：行操作必须带上触发按钮做焦点快照");
});

function securityPageDom() {
	const byId = new Map();
	const descendants = (root) => {
		const out = [];
		const walk = (node) => {
			for (const child of node.children || []) {
				if (child.nodeType !== 1) continue;
				out.push(child);
				walk(child);
			}
		};
		walk(root);
		return out;
	};
	const matches = (node, selector) => {
		const one = (raw) => {
			const sel = String(raw).trim();
			if (!sel) return false;
			const id = /^#([\w-]+)$/.exec(sel);
			if (id) return node.getAttribute("id") === id[1];
			const attr = /^\[([\w-]+)(?:="([^"]*)")?\]$/.exec(sel);
			if (attr) {
				const value = node.getAttribute(attr[1]);
				if (value == null) return false;
				return attr[2] === undefined || value === attr[2];
			}
			const typed = /^([a-z0-9]+)(.*)$/.exec(sel);
			if (!typed) return false;
			if (String(node.tagName).toLowerCase() !== typed[1]) return false;
			const rest = typed[2];
			if (!rest) return true;
			if (rest === ":not([disabled])") return !node.disabled && !node.hasAttribute("disabled");
			if (rest === "[href]") return node.getAttribute("href") != null;
			if (rest === ':not([contenteditable="false"])') return true;
			if (rest === ':not([tabindex="-1"])') return node.getAttribute("tabindex") !== "-1";
			return false;
		};
		return String(selector).split(",").some(one);
	};
	const node = (tag) => {
		const attrs = new Map();
		const children = [];
		const handlers = new Map();
		const nd = {
			nodeType: 1,
			tagName: String(tag).toUpperCase(),
			isConnected: true,
			parentElement: null,
			parentNode: null,
			children,
			textContent: "",
			innerHTML: "",
			hidden: false,
			value: "",
			disabled: false,
			dataset: {},
			style: { setProperty() {}, removeProperty() {}, getPropertyValue: () => "" },
			classList: {
				add(...cs) {
					const set = new Set(String(nd.className).split(/\s+/).filter(Boolean));
					for (const c of cs) set.add(String(c));
					nd.className = [...set].join(" ");
				},
				remove(...cs) {
					const drop = new Set(cs.map(String));
					nd.className = String(nd.className).split(/\s+/).filter((c) => c && !drop.has(c)).join(" ");
				},
				toggle(c, force) {
					const want = force === undefined ? !this.contains(c) : !!force;
					if (want) this.add(c);
					else this.remove(c);
					return want;
				},
				contains(c) {
					return String(nd.className).split(/\s+/).includes(String(c));
				},
			},
			setAttribute(k, v) {
				attrs.set(k, String(v));
			},
			getAttribute(k) {
				return attrs.has(k) ? attrs.get(k) : null;
			},
			hasAttribute(k) {
				return attrs.has(k);
			},
			removeAttribute(k) {
				attrs.delete(k);
			},
			append(...items) {
				for (const item of items) if (item != null) children.push(adopt(item));
				return nd;
			},
			appendChild(child) {
				children.push(adopt(child));
				return child;
			},
			prepend(...items) {
				children.unshift(...items.map(adopt));
				return nd;
			},
			insertBefore(child) {
				children.unshift(adopt(child));
				return child;
			},
			removeChild(child) {
				const i = children.indexOf(child);
				if (i >= 0) children.splice(i, 1);
				return child;
			},
			remove() {},
			replaceChildren(...items) {
				children.length = 0;
				for (const item of items) if (item != null) children.push(adopt(item));
			},
			addEventListener(type, callback) {
				if (!handlers.has(type)) handlers.set(type, []);
				handlers.get(type).push(callback);
			},
			removeEventListener() {},
			dispatchEvent: () => true,
			async fire(type, event = {}) {
				for (const callback of handlers.get(type) || [])
					await callback({
						target: nd,
						currentTarget: nd,
						preventDefault() {},
						stopPropagation() {},
						...event,
					});
			},
			focus() {
				doc.activeElement = nd;
			},
			blur() {},
			click() {},
			scrollIntoView() {},
			closest: (selector) => {
				let cur = nd;
				while (cur) {
					if (matches(cur, selector)) return cur;
					cur = cur.parentElement || null;
				}
				return null;
			},
			contains: (other) => {
				let cur = other;
				while (cur) {
					if (cur === nd) return true;
					cur = cur.parentElement || null;
				}
				return false;
			},
			querySelectorAll: (selector) => descendants(nd).filter((child) => matches(child, selector)),
			querySelector: (selector) => descendants(nd).find((child) => matches(child, selector)) || null,
			getBoundingClientRect: () => ({ top: 0, left: 0, right: 0, bottom: 0, width: 0, height: 0 }),
			get firstChild() {
				return children[0] || null;
			},
		};
		function adopt(child) {
			if (child && child.nodeType === 1) {
				child.parentElement = nd;
				child.parentNode = nd;
			}
			return child;
		}
		Object.defineProperty(nd, "className", {
			get: () => attrs.get("class") || "",
			set: (value) => attrs.set("class", String(value)),
		});
		return nd;
	};
	const make = (tag, attrs = {}) => {
		const nd = node(tag);
		for (const [key, value] of Object.entries(attrs)) nd.setAttribute(key, value);
		return nd;
	};
	const doc = {
		documentElement: make("html"),
		body: make("body"),
		head: make("head"),
		activeElement: null,
		cookie: "",
		visibilityState: "visible",
		fonts: { ready: Promise.resolve() },
		createElement: (tag) => node(tag),
		createElementNS: (_ns, tag) => node(tag),
		createTextNode: (text) => ({ nodeType: 3, textContent: String(text) }),
		getElementById: (id) => {
			if (!byId.has(id)) byId.set(id, make("div", { id }));
			return byId.get(id);
		},
		querySelector: (selector) => {
			const id = /^#([\w-]+)$/.exec(String(selector));
			return id ? byId.get(id[1]) || null : null;
		},
		querySelectorAll: () => [],
		addEventListener() {},
		removeEventListener() {},
		dispatchEvent: () => true,
	};
	return { doc, byId };
}

test("#1106 security 页：删除 Passkey / 吊销会话后焦点落在相邻行的同一个动作按钮上", async () => {
	const dom = securityPageDom();
	const { A, ctx, sandbox } = loadAnotify({ document: dom.doc });
	sandbox.URLSearchParams = URLSearchParams;
	sandbox.URL = URL;
	A.mountLayout = () => {};
	A.mountPullRefresh = () => {};
	A.confirmDanger = async () => true;
	A.promptInput = async () => null;
	const writes = [];
	const passkeys = [
		{ id: "pk-a", name: "key A" },
		{ id: "pk-b", name: "key B" },
		{ id: "pk-c", name: "key C" },
	];
	const sessions = [
		{ id: "ss-a", deviceName: "dev A" },
		{ id: "ss-b", deviceName: "dev B" },
		{ id: "ss-c", deviceName: "dev C" },
	];
	A.api = async (path, opts = {}) => {
		if (path === "/v1/auth/passkeys?limit=500") return { passkeys };
		if (path === "/v1/auth/sessions?limit=500") return { sessions };
		if (opts.method) writes.push(opts.method + " " + path);
		return {};
	};
	const source = readFileSync(path.join(ROOT, "web-src/pages/security.html"), "utf8");
	vm.runInContext(source.match(/<script>([\s\S]*?)<\/script>/)[1], ctx, {
		filename: "web-src/pages/security.html",
	});
	for (let i = 0; i < 8; i++) await new Promise(setImmediate);

	const rows = (id) => dom.byId.get(id).children;
	const actOf = (row, act) =>
		b2Find(row, (n) => n.getAttribute && n.getAttribute("data-act") === act)[0];
	assert.equal(rows("passkey-list").length, 3, "三条 Passkey 真的渲染成了行");
	assert.equal(rows("session-list").length, 3, "三条会话真的渲染成了行");

	const del = actOf(rows("passkey-list")[1], "delete");
	assert.ok(del, "第二行带删除动作");
	dom.doc.activeElement = del;
	await del.fire("click");
	assert.deepEqual(writes, ["DELETE /v1/auth/passkeys/pk-b"], "点了删除就走服务端");
	assert.equal(rows("passkey-list").length, 2, "行真的被删掉了");
	assert.equal(
		dom.doc.activeElement,
		actOf(rows("passkey-list")[1], "delete"),
		"删掉中间一行：焦点落在相邻（后一行）的同一个「删除」上，不回 <body>",
	);

	const revoke = actOf(rows("session-list")[0], "revoke");
	assert.ok(revoke, "第一行会话带吊销动作");
	dom.doc.activeElement = revoke;
	await revoke.fire("click");
	assert.deepEqual(writes.at(-1), "DELETE /v1/auth/sessions/ss-a", "点了吊销就走服务端");
	assert.equal(rows("session-list").length, 2, "被吊销的会话行没了");
	assert.equal(
		dom.doc.activeElement,
		actOf(rows("session-list")[0], "revoke"),
		"吊销首行：焦点落在相邻（后一行）的同一个「吊销」上，不回 <body>",
	);
});

test("#1271 security 页：当前会话置顶并本地化未知系统，来源与原设备可分辨", async () => {
	const dom = securityPageDom();
	const { A, ctx, sandbox } = loadAnotify({ document: dom.doc });
	sandbox.URLSearchParams = URLSearchParams;
	sandbox.URL = URL;
	A.mountLayout = () => {};
	A.mountPullRefresh = () => {};
	const confirms = [];
	const toasts = [];
	const writes = [];
	A.confirmDanger = async (opts) => {
		confirms.push(opts);
		return true;
	};
	A.toast = (...args) => toasts.push(args);
	const sessions = [
		{ id: "ss-old", deviceName: "Browser · Unknown OS", userAgent: "", ip: "", createdAt: 200, lastSeen: 200, current: false },
		{
			id: "ss-mac",
			deviceName: "Browser · Unknown OS",
			userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36",
			ip: "198.51.100.8",
			createdAt: 300,
			lastSeen: 300,
			current: false,
		},
		{ id: "ss-cur", deviceName: "Browser · Unknown OS", userAgent: "", ip: "203.0.113.9", createdAt: 100, lastSeen: 100, current: true },
	];
	A.api = async (path, opts = {}) => {
		if (path === "/v1/auth/passkeys?limit=500") return { passkeys: [] };
		if (path === "/v1/auth/sessions?limit=500") return { sessions };
		if (path === "/v1/auth/password") return { hasPassword: false, updatedAt: 0 };
		if (path === "/v1/auth/recovery/status") return { unusedCount: 0, hasCodes: false };
		if (opts.method) {
			writes.push(opts.method + " " + path);
			return { ok: true };
		}
		return {};
	};
	const source = readFileSync(path.join(ROOT, "web-src/pages/security.html"), "utf8");
	vm.runInContext(source.match(/<script>([\s\S]*?)<\/script>/)[1], ctx, {
		filename: "web-src/pages/security.html",
	});
	for (let i = 0; i < 8; i++) await new Promise(setImmediate);

	const rows = () => dom.byId.get("session-list").children;
	assert.deepEqual(
		rows().map((r) => r.getAttribute("data-uid")),
		["ss-cur", "ss-mac", "ss-old"],
		"当前会话必须置顶，其余保持 createdAt 倒序",
	);
	assert.match(rows()[0].getAttribute("class"), /is-current/);
	assert.equal(rows()[0].getAttribute("aria-current"), "true");
	assert.match(b2Text(rows()[0]), /当前会话/);
	assert.match(b2Text(rows()[0]), /浏览器 · 未知系统/);
	assert.match(b2Text(rows()[0]), /IP 203\.0\.113\.9/);
	assert.match(b2Text(rows()[1]), /Chrome · macOS/);
	assert.match(b2Text(rows()[1]), /IP 198\.51\.100\.8/);
	assert.match(b2Text(rows()[2]), /浏览器 · 未知系统/);
	assert.doesNotMatch(b2Text(rows()[2]), /Unknown OS/);

	const btn = dom.byId.get("session-revoke-others");
	assert.equal(btn.disabled, false, "有其他会话时批量退出按钮可用");
	await btn.fire("click");
	for (let i = 0; i < 8; i++) await new Promise(setImmediate);
	assert.equal(confirms.length, 1, "批量退出必须先二次确认");
	assert.match(confirms[0].body, /2/);
	assert.deepEqual(writes, ["DELETE /v1/auth/sessions"]);
	assert.deepEqual(rows().map((r) => r.getAttribute("data-uid")), ["ss-cur"]);
	assert.equal(dom.byId.get("session-revoke-others").disabled, true);
	assert.match(String(toasts.at(-1)[0]), /已退出其他 2 台设备/);
});

test("#1271 security 页：批量退出失败保留列表、恢复按钮与文案，不卡在退出中", async () => {
	const dom = securityPageDom();
	const { A, ctx, sandbox } = loadAnotify({ document: dom.doc });
	sandbox.URLSearchParams = URLSearchParams;
	sandbox.URL = URL;
	A.mountLayout = () => {};
	A.mountPullRefresh = () => {};
	const toasts = [];
	const writes = [];
	let allow = false;
	A.confirmDanger = async () => allow;
	A.toast = (...args) => toasts.push(args);
	const sessions = [
		{ id: "ss-a", deviceName: "Browser · Unknown OS", current: true },
		{ id: "ss-b", deviceName: "Chrome · Linux", current: false },
	];
	A.api = async (path, opts = {}) => {
		if (path === "/v1/auth/passkeys?limit=500") return { passkeys: [] };
		if (path === "/v1/auth/sessions?limit=500") return { sessions };
		if (path === "/v1/auth/password") return { hasPassword: false, updatedAt: 0 };
		if (path === "/v1/auth/recovery/status") return { unusedCount: 0, hasCodes: false };
		if (path === "/v1/auth/sessions" && opts.method === "DELETE") {
			writes.push("DELETE " + path);
			throw Object.assign(new Error("boom"), { status: 500, message: "boom" });
		}
		return {};
	};
	const source = readFileSync(path.join(ROOT, "web-src/pages/security.html"), "utf8");
	vm.runInContext(source.match(/<script>([\s\S]*?)<\/script>/)[1], ctx, {
		filename: "web-src/pages/security.html",
	});
	for (let i = 0; i < 8; i++) await new Promise(setImmediate);
	const rows = () => dom.byId.get("session-list").children;
	const btn = dom.byId.get("session-revoke-others");
	assert.equal(btn.disabled, false);

	await btn.fire("click");
	for (let i = 0; i < 4; i++) await new Promise(setImmediate);
	assert.deepEqual(writes, [], "取消二次确认不得发请求");
	assert.equal(rows().length, 2);

	allow = true;
	await btn.fire("click");
	for (let i = 0; i < 8; i++) await new Promise(setImmediate);
	assert.deepEqual(writes, ["DELETE /v1/auth/sessions"]);
	assert.equal(rows().length, 2, "失败不得删掉本地列表");
	assert.equal(btn.disabled, false, "失败后按钮必须恢复可用");
	assert.match(b2Text(btn), /退出其他全部设备/);
	assert.doesNotMatch(b2Text(btn), /退出中/);
	assert.match(String(toasts.at(-1)[0]), /操作失败/);
});

test("security 深链：异步列表落地后重新对齐 #recovery-regen-btn，不是解析期只滚一次", async () => {
	const dom = securityPageDom();
	const btn = dom.doc.getElementById("recovery-regen-btn");
	const scrolled = [];
	btn.scrollIntoView = (opts) => scrolled.push(opts && opts.block);
	const { A, ctx, sandbox, location } = loadAnotify({ document: dom.doc });
	sandbox.URLSearchParams = URLSearchParams;
	sandbox.URL = URL;
	A.mountLayout = () => {};
	A.mountPullRefresh = () => {};
	A.api = async (path) => {
		if (path === "/v1/auth/passkeys?limit=500") return { passkeys: [{ id: "pk-a", name: "key A" }] };
		if (path === "/v1/auth/sessions?limit=500") return { sessions: [{ id: "ss-a", deviceName: "dev A" }] };
		if (path === "/v1/auth/password") return { hasPassword: true, updatedAt: 0 };
		if (path === "/v1/auth/recovery/status") return { unusedCount: 3, hasCodes: true };
		return {};
	};
	location.hash = "#recovery-regen-btn";
	const source = readFileSync(path.join(ROOT, "web-src/pages/security.html"), "utf8");
	vm.runInContext(source.match(/<script>([\s\S]*?)<\/script>/)[1], ctx, {
		filename: "web-src/pages/security.html",
	});
	assert.deepEqual(scrolled, ["center"], "解析期先对齐一次");
	assert.equal(dom.doc.activeElement, btn, "深链按钮拿到焦点");
	for (let i = 0; i < 8; i++) await new Promise(setImmediate);
	assert.equal(dom.byId.get("passkey-list").children.length, 1, "Passkey 列表的数据真的落地了");
	assert.equal(dom.byId.get("session-list").children.length, 1, "会话列表的数据真的落地了");
	assert.deepEqual(
		scrolled,
		["center", "center"],
		"异步列表落地后必须重新对齐一次：上方内容变高会把按钮推出视口",
	);
	assert.equal(dom.doc.activeElement, btn, "重新对齐后焦点仍在按钮上");
});

async function bootSecurityPage1270(opts = {}) {
	const state = {
		passkeys: opts.passkeys || [],
		pwd: opts.pwd || { hasPassword: true, updatedAt: 1700000000, bootstrapOnly: false },
		recovery: opts.recovery || { unusedCount: 4, hasCodes: true },
		failPwd: !!opts.failPwd,
		failPasskeys: !!opts.failPasskeys,
	};
	const dom = securityPageDom();
	const { A, ctx, sandbox } = loadAnotify({ document: dom.doc });
	sandbox.URLSearchParams = URLSearchParams;
	sandbox.URL = URL;
	let refresh = null;
	let releaseGate = null;
	const gate = opts.deferPasskeys ? new Promise((resolve) => { releaseGate = resolve; }) : null;
	A.mountLayout = () => {};
	A.mountPullRefresh = (fn) => { refresh = fn; };
	A.toast = () => {};
	A.confirmDanger = async () => true;
	A.promptInput = async () => null;
	A.api = async (path, init = {}) => {
		const p = String(path);
		if (init.method === "DELETE" && p.includes("/auth/passkeys/")) {
			const id = decodeURIComponent(p.slice(p.lastIndexOf("/") + 1));
			state.passkeys = state.passkeys.filter((x) => x.id !== id);
			return {};
		}
		if (p.includes("/auth/passkeys/register/options")) {
			return { publicKey: { challenge: "AQID", user: { id: "AQID" } } };
		}
		if (p.includes("/auth/passkeys/register")) {
			const raw = p.split("name=")[1] || "";
			const name = decodeURIComponent(raw);
			state.passkeys = [...state.passkeys, { id: "pk-" + (state.passkeys.length + 1), name, type: "passkey" }];
			return {};
		}
		if (p.includes("/auth/passkeys")) {
			if (gate) await gate;
			if (state.failPasskeys) throw Object.assign(new Error("boom"), { status: 500 });
			return { passkeys: state.passkeys };
		}
		if (p.includes("/auth/sessions")) return { sessions: [] };
		if (p.includes("/auth/recovery/status")) return state.recovery;
		if (p.includes("/auth/")) {
			if (state.failPwd) throw Object.assign(new Error("boom"), { status: 500 });
			return state.pwd;
		}
		return {};
	};
	const source = readFileSync(path.join(ROOT, "web-src/pages/security.html"), "utf8");
	vm.runInContext(source.match(/<script>([\s\S]*?)<\/script>/)[1], ctx, {
		filename: "web-src/pages/security.html",
	});
	const settle = async () => { for (let i = 0; i < 8; i++) await new Promise(setImmediate); };
	await settle();
	return {
		dom, A, ctx, sandbox, state, settle, source,
		refresh: async () => { await refresh(); await settle(); },
		releasePasskeys: async () => { if (releaseGate) releaseGate(); await settle(); },
		removeBtn: () => dom.byId.get("password-remove-btn"),
		removeHint: () => dom.byId.get("password-remove-hint"),
	};
}

test("#1270 security 页：恢复码规则默认不展示，Passkey 行不再挂恒为 passkey 的徽章", async () => {
	const page = await bootSecurityPage1270({
		passkeys: [{ id: "pk-a", name: "Key A", type: "passkey", devices: "Chrome · Linux" }],
	});
	const hint = page.dom.byId.get("recovery-stepup-hint");
	assert.equal(hint.classList.contains("hidden"), true, "正常账号的恢复码区块不常驻规则说明");
	assert.equal((hint.textContent || "").trim(), "");
	assert.match(page.source.split("<script>")[0], /id="recovery-stepup-hint" class="field-hint hidden"><\/p>/, "静态标记默认隐藏且不带规则文案");
	const rows = page.dom.byId.get("passkey-list").children;
	assert.equal(rows.length, 1);
	const badges = b2Find(rows[0], (n) => /(?:^|\s)badge(?:\s|$)/.test(String(n.getAttribute?.("class") || n.className || "")));
	assert.deepEqual(badges, [], "每行不再渲染服务端恒为 passkey 的英文徽章");
	assert.doesNotMatch(b2Text(rows[0]), /passkey/i, "type:passkey 不得再漏到行文本");
	assert.equal(page.removeBtn().disabled, false, "账号有 Passkey 时移除密码可用");
	assert.equal(page.removeHint().classList.contains("hidden"), true);
});

test("#1270 security 页：锁定态只用平实文案，状态读取失败保持锁定禁用与说明", async () => {
	const page = await bootSecurityPage1270({
		passkeys: [],
		pwd: { hasPassword: true, updatedAt: 1700000000, bootstrapOnly: true },
	});
	const hint = page.dom.byId.get("recovery-stepup-hint");
	assert.equal(hint.classList.contains("hidden"), false);
	assert.match(hint.textContent, /不能重新生成恢复码/);
	assert.doesNotMatch(hint.textContent, /重签|自举|运维|bootstrap_only/);
	for (const id of ["passkey-add-btn", "enroll-entry-btn", "recovery-regen-btn"]) {
		assert.equal(page.dom.byId.get(id).disabled, true, id + " 在锁定态被禁用");
	}
	const emptyAdd = () => b2Find(page.dom.byId.get("passkey-list"), (n) => n.getAttribute && n.getAttribute("id") === "passkey-add-empty")[0];
	await page.refresh();
	assert.ok(emptyAdd(), "空态添加按钮已渲染");
	assert.equal(emptyAdd().hasAttribute("disabled"), true, "passkey-add-empty 在锁定态被禁用");
	page.state.failPwd = true;
	await page.refresh();
	assert.equal(hint.classList.contains("hidden"), false, "状态读取失败后保留上一轮锁定说明");
	assert.match(hint.textContent, /不能重新生成恢复码/);
	for (const id of ["passkey-add-btn", "enroll-entry-btn", "recovery-regen-btn"]) {
		assert.equal(page.dom.byId.get(id).disabled, true, id + " 在状态读取失败后保持禁用");
	}
	assert.equal(emptyAdd().hasAttribute("disabled"), true, "状态读取失败后 passkey-add-empty 保持禁用");
	page.state.failPwd = false;
	await page.refresh();
	assert.equal(hint.classList.contains("hidden"), false, "恢复成功后重新显示锁定提示");
	assert.equal(page.dom.byId.get("recovery-regen-btn").disabled, true);
});

test("#1270 security 页：bootstrapOnly 纯密码账号不显示矛盾的「先添加 Passkey」移除指引", async () => {
	const page = await bootSecurityPage1270({
		passkeys: [],
		pwd: { hasPassword: true, updatedAt: 1700000000, bootstrapOnly: true },
	});
	const hint = page.dom.byId.get("recovery-stepup-hint");
	assert.match(hint.textContent, /不能重新生成恢复码/);
	assert.equal(page.dom.byId.get("passkey-add-btn").disabled, true);
	assert.equal(page.removeBtn().classList.contains("hidden"), true, "bootstrapOnly 无 Passkey 时隐藏移除密码入口");
	assert.equal(page.removeBtn().disabled, true);
	assert.equal(page.removeHint().classList.contains("hidden"), true);
	assert.doesNotMatch(page.removeHint().textContent || "", /先添加 Passkey/);
});

test("#1270 security 页：Passkey 首轮结果落地前不显示「先添加 Passkey」判定", async () => {
	const page = await bootSecurityPage1270({ passkeys: [], deferPasskeys: true });
	assert.equal(page.removeBtn().classList.contains("hidden"), true, "Passkey 尚未返回时不展示移除入口");
	assert.equal(page.removeHint().classList.contains("hidden"), true);
	assert.doesNotMatch(page.removeHint().textContent || "", /先添加 Passkey/);
	await page.releasePasskeys();
	assert.equal(page.removeBtn().classList.contains("hidden"), false);
	assert.equal(page.removeBtn().disabled, true);
	assert.match(page.removeHint().textContent, /先添加 Passkey 才能移除密码/);
});

test("#1270 security 页：Passkey 加载失败禁用移除密码并提示离线，恢复后重算", async () => {
	const page = await bootSecurityPage1270({
		passkeys: [{ id: "pk-a", name: "Key A", type: "passkey" }],
		failPasskeys: true,
	});
	assert.equal(page.removeBtn().classList.contains("hidden"), false);
	assert.equal(page.removeBtn().disabled, true, "Passkey 加载失败时禁用移除密码");
	assert.equal(page.removeHint().classList.contains("hidden"), false);
	assert.match(page.removeHint().textContent, /连不上服务端/);
	assert.equal(page.removeBtn().title, page.removeHint().textContent);
	page.state.failPasskeys = false;
	await page.refresh();
	assert.equal(page.removeBtn().disabled, false, "Passkey 恢复后重新计算为可移除");
	assert.equal(page.removeHint().classList.contains("hidden"), true);
});

test("#1270 security 页：新增 Passkey 后移除密码从禁用恢复可用", async () => {
	const page = await bootSecurityPage1270({ passkeys: [] });
	assert.equal(page.removeBtn().disabled, true);
	assert.match(page.removeHint().textContent, /先添加 Passkey 才能移除密码/);
	page.sandbox.atob = (s) => Buffer.from(s, "base64").toString("binary");
	page.sandbox.btoa = (s) => Buffer.from(s, "binary").toString("base64");
	page.sandbox.PublicKeyCredential = function () {};
	page.sandbox.navigator.credentials = {
		create: async () => ({
			id: "cred-new",
			rawId: new Uint8Array([1, 2, 3]).buffer,
			type: "public-key",
			response: {
				clientDataJSON: new Uint8Array([1, 2, 3]).buffer,
				attestationObject: new Uint8Array([1, 2, 3]).buffer,
			},
		}),
	};
	const answers = ["New Key", "Password123"];
	page.A.promptInput = async () => answers.shift();
	await vm.runInContext("addPasskey()", page.ctx);
	await page.settle();
	assert.equal(page.state.passkeys.length, 1, "注册请求把新 Passkey 写入服务端状态");
	assert.equal(page.removeBtn().disabled, false, "新增 Passkey 后移除密码恢复可用");
	assert.equal(page.removeHint().classList.contains("hidden"), true);
});

test("#1270 security 页：无 Passkey 时移除密码从入口就禁用并给行内说明，删光 Passkey 后同步", async () => {
	const empty = await bootSecurityPage1270({ passkeys: [] });
	assert.equal(empty.removeBtn().classList.contains("hidden"), false, "有密码时展示移除密码入口");
	assert.equal(empty.removeBtn().disabled, true, "0 Passkey 时移除密码从入口即禁用");
	assert.equal(empty.removeHint().classList.contains("hidden"), false);
	assert.match(empty.removeHint().textContent, /先添加 Passkey 才能移除密码/);
	assert.equal(empty.removeBtn().title, empty.removeHint().textContent);
	let opened = 0;
	empty.A.openModal = () => { opened += 1; };
	await empty.removeBtn().fire("click");
	assert.equal(opened, 0, "被禁用的移除密码按钮点不开弹层");

	const one = await bootSecurityPage1270({
		passkeys: [{ id: "pk-only", name: "Only", type: "passkey" }],
	});
	assert.equal(one.removeBtn().disabled, false, "有 Passkey 时可移除密码");
	const del = b2Find(one.dom.byId.get("passkey-list").children[0], (n) => n.getAttribute && n.getAttribute("data-act") === "delete")[0];
	assert.ok(del, "行内有删除按钮");
	await del.fire("click");
	await one.settle();
	assert.equal(b2Find(one.dom.byId.get("passkey-list"), (n) => n.getAttribute && n.getAttribute("data-uid")).length, 0);
	assert.equal(one.removeBtn().disabled, true, "删掉最后一个 Passkey 后移除密码同步禁用");
	assert.equal(one.removeHint().classList.contains("hidden"), false);
	assert.match(one.removeHint().textContent, /先添加 Passkey 才能移除密码/);
});

test("#1270 四语言安全页文案去掉内部术语，恢复码规则文案已删除", () => {
	const banned = /重签|自举|运维|users\.bootstrap_only|bootstrap flag|autoarranque|自己ブートストラップ|運用担当|operator/i;
	for (const lang of LANGS) {
		const file = path.join(ROOT, "web-src/locales", lang + ".yaml");
		const { entries } = parseLocale(readFileSync(file, "utf8"), file);
		assert.equal(entries.has("security.recovery.stepup_requirement"), false, lang + ": 常驻规则文案已删除");
		assert.equal(entries.has("security.recovery.stepup_requirement_have"), false, lang + ": 常驻规则文案已删除");
		assert.equal(entries.has("security.credential"), false, lang + ": 恒为 passkey 徽章的文案已删除");
		const need = entries.get("security.password.remove_needs_passkey");
		assert.ok(need && need.value.trim(), lang + ": 移除密码需要 Passkey 的行内说明必须存在");
		const confirm = entries.get("security.password.confirm.remove");
		assert.ok(confirm && !/恢复码|recovery code|リカバリーコード|código de recuperación/i.test(confirm.value), lang + ": 移除密码确认不再承诺恢复码可用");
		for (const [key, entry] of entries) {
			if (!key.startsWith("security.recovery.") && !key.startsWith("security.password.")) continue;
			assert.doesNotMatch(entry.value, banned, lang + " " + key + ": " + entry.value);
		}
	}
});

test("#1059 trace 的「N 次尝试」弹层走共享 modal：打开暂停自动刷新、关闭恢复、刷新不留旧数据", async () => {
	const run = traceStartup({ graphs: true, readyState: "loading" });
	await run.settle();
	run.sandbox.document.visibilityState = "visible";
	await run.fireDomReady();
	await run.settle();
	assert.equal(run.get("trace-auto").hidden, false, "有活跃任务时自动刷新是开着的");

	const host = run.get("trace-graph");
	host._graph._debug.attemptRows = () => [
		{ index: 1, taskId: "tsk_mock_1", phase: "failed", node: "anode-1", dur: "1.2s" },
		{ index: 2, taskId: "tsk_mock_2", phase: "succeeded", node: "anode-1", dur: "0.8s" },
	];
	host._mountSpec.onToggleAttempts("deploy@1");

	const backdrop = run.sandbox.document.body.children.find((n) => n && n.getAttribute("id") === "trace-attempts");
	assert.ok(backdrop, "弹层真的挂进 body（不在 #page-main 里，避免 .reveal 的 transform 造包含块）");
	assert.equal(backdrop.classList.contains("modal-backdrop"), true, "用的是共享 .modal-backdrop，不是自建壳");
	assert.equal(backdrop.classList.contains("hidden"), false, "打开后不再是 hidden");
	assert.equal(run.A.topOpenModal(), backdrop, "共享弹层栈认得它（Esc / Tab 环 / inert 都生效）");
	assert.equal(backdrop.getAttribute("aria-modal"), "true");
	assert.equal(run.nodes.get("trace-attempts-title").textContent, "deploy@1", "标题是能力名");
	assert.equal(run.nodes.get("trace-attempts-sub").textContent, "2 次尝试");
	assert.equal(run.nodes.get("trace-attempts-list").children.length, 2, "两次尝试各一行");
	assert.equal(run.get("trace-auto").hidden, true, "弹层打开时自动刷新停下（不会把旧数据重新画一遍）");

	const close = b2Find(backdrop, (n) => n.className === "modal-close")[0];
	assert.ok(close, "弹层有关闭按钮");
	await close.fire("click");
	assert.equal(backdrop.classList.contains("is-closing"), true, "关闭走 openModal 的退场态");
	assert.equal(run.A.topOpenModal(), null, "关掉后共享弹层栈里不再留着它（自动刷新不会被一条已关的弹层挡住）");
	assert.equal(run.get("trace-auto").hidden, false, "关掉后自动刷新恢复");
	host._mountSpec.onToggleAttempts("deploy@2");
	assert.notEqual(
		run.nodes.get("trace-attempts"),
		backdrop,
		"关闭时清掉单例引用：下次打开重新懒建（body 上不留隐藏残骸）",
	);
	assert.equal(run.nodes.get("trace-attempts-sub").textContent, "2 次尝试", "新弹层用的是新一次的数据");

	for (const task of run.Mock.state.tasks) task.phase = "succeeded";
	await run.get("trace-refresh").fire("click");
	await run.settle();

	const trace = readFileSync(path.join(ROOT, "web-src/pages/trace.html"), "utf8");
	assert.match(trace, /A\.openModal\(modal\.backdrop\)/, "打开走 A.openModal");
	assert.match(trace, /backdrop\.remove\(\)/, "关闭后真的从 DOM 摘掉（e2e 等 .modal-panel detached，不能只加 .hidden）");
	assert.match(trace, /attemptsModal = null/, "摘掉后清掉单例引用，下次重新懒建");
	assert.match(trace, /A\.closeModal\(backdrop\)/, "关闭走 A.closeModal");
	assert.match(trace, /if \(attemptsModal\) return attemptsModal/, "弹层只建一次（懒建单例：body 上不会堆一排隐藏弹层）");
	assert.doesNotMatch(trace, /removeEventListener\("keydown", onKey\)/, "不再自挂 document keydown（Esc 归共享弹层栈）");
	assert.match(trace, /A\.topOpenModal\(\)/, "自动刷新前先问共享弹层栈");
	assert.match(
		trace,
		/document\.querySelector\("\.modal-backdrop:not\(\.hidden\)"\)/,
		"#1058 的 Esc 返回只在真打开弹层时让路（隐藏的弹层不算）",
	);
});

test("#1284 trace 自动刷新保留已展开的原始 JSON，收起/展开状态跟随后续渲染", async () => {
	const run = traceStartup({ graphs: true, readyState: "loading" });
	run.loadGraphs();
	await run.fireDomReady();
	await run.settle();
	const clock = fakeClock(run);
	run.sandbox.document.visibilityState = "visible";
	const details = () => b2Find(run.get("trace-events"), (n) => n.tagName === "DETAILS");
	const initial = details();
	assert.ok(initial.length >= 2, "事件流有多个可展开的原始 JSON 块");
	const firstKey = initial[0].getAttribute("data-details-key");
	const secondKey = initial[1].getAttribute("data-details-key");
	assert.ok(firstKey && secondKey && firstKey !== secondKey, "每个原始 JSON 块按事件 uid 标识");
	initial[0].setAttribute("open", "");
	initial[0].open = true;
	initial[1].setAttribute("open", "");
	await initial[1].fire("toggle");
	initial[1].removeAttribute("open");
	initial[1].open = false;
	await initial[1].fire("toggle");
	await run.get("trace-refresh").fire("click");
	await run.settle();
	const byKey = (root) => (key) => b2Find(root, (n) => n.tagName === "DETAILS" && n.getAttribute("data-details-key") === key)[0];
	const manual = byKey(run.get("trace-events"));
	assert.equal(manual(firstKey)?.getAttribute("open"), "", "手动刷新重建后，原来展开的原始 JSON 仍然展开");
	assert.equal(manual(firstKey)?.open, true, "展开态同步到 details.open");
	assert.equal(manual(secondKey)?.hasAttribute("open"), false, "刷新前已收起的原始 JSON 不重新展开");
	assert.deepEqual(clock.scheduled().slice(-1), [5000], "活跃链路按 5 秒排下一次自动刷新");
	const opened = manual(firstKey);
	opened.removeAttribute("open");
	opened.open = false;
	await opened.fire("toggle");
	const closed = manual(secondKey);
	closed.setAttribute("open", "");
	closed.open = true;
	await closed.fire("toggle");
	clock.next();
	await run.settle();
	const auto = byKey(run.get("trace-events"));
	assert.equal(auto(firstKey)?.hasAttribute("open"), false, "自动刷新后，用户收起的原始 JSON 保持收起");
	assert.equal(auto(secondKey)?.getAttribute("open"), "", "自动刷新后，用户展开的原始 JSON 保持展开");
});

test("#1284 trace 刷新不关闭已打开的尝试弹层，且弹层数据跟着新结果更新", async () => {
	const run = traceStartup({ graphs: true, readyState: "loading" });
	const tasks = run.Mock.state.tasks;
	const second = tasks.find((t) => t.name === "tsk_mock_5");
	second.rerunOf = "tsk_mock_4";
	second.attemptIndex = 2;
	await run.fireDomReady();
	await run.settle();
	fakeClock(run);
	run.sandbox.document.visibilityState = "visible";
	const host = run.get("trace-graph");
	host._mountSpec.onToggleAttempts("run-tests");
	const backdrop = run.sandbox.document.body.children.find((n) => n && n.getAttribute("id") === "trace-attempts");
	const list = () => run.nodes.get("trace-attempts-list");
	const attemptIds = () => list().children.map((row) => row.getAttribute("data-attempt"));
	assert.ok(backdrop && run.A.topOpenModal() === backdrop, "尝试弹层已经打开");
	assert.equal(run.nodes.get("trace-attempts-title").textContent, "run-tests", "弹层标题是能力名");
	assert.equal(run.nodes.get("trace-attempts-sub").textContent, "2 次尝试", "刷新前是两次尝试");
	assert.deepEqual(attemptIds(), ["tsk_mock_4", "tsk_mock_5"], "刷新前按尝试顺序列出两次尝试");
	assert.equal(list().children[0].children[2].textContent, "failed", "刷新前第 1 行相位是 failed");
	assert.equal(run.get("trace-auto").hidden, true, "弹层打开时自动刷新暂停");
	tasks.find((t) => t.name === "tsk_mock_4").phase = "succeeded";
	tasks.push({
		...tasks.find((t) => t.name === "tsk_mock_5"),
		name: "tsk_mock_run3",
		attempt: 3,
		attemptIndex: 3,
		rerunOf: "tsk_mock_4",
		phase: "cancelled",
	});
	await run.get("trace-refresh").fire("click");
	await run.settle();
	assert.equal(run.A.topOpenModal(), backdrop, "刷新不关闭已打开的尝试弹层");
	assert.equal(backdrop.classList.contains("hidden"), false, "弹层仍在屏幕上");
	assert.equal(run.nodes.get("trace-attempts-title").textContent, "run-tests", "弹层标题保留");
	assert.equal(run.nodes.get("trace-attempts-sub").textContent, "3 次尝试", "弹层次数跟着新结果更新");
	assert.deepEqual(attemptIds(), ["tsk_mock_4", "tsk_mock_5", "tsk_mock_run3"], "弹层行用刷新后的尝试列表重画");
	assert.equal(list().children[0].children[2].textContent, "succeeded", "刷新后第 1 行相位更新");
	assert.equal(list().children[2].children[2].textContent, "cancelled", "刷新后追加的一行相位正确");
	assert.equal(run.get("trace-auto").hidden, true, "弹层仍开着时刷新后不重新排自动刷新");
	run.Mock.state.tasks = tasks.filter((t) => t.capability !== "run-tests");
	await run.get("trace-refresh").fire("click");
	await run.settle();
	assert.equal(run.A.topOpenModal(), null, "新图里该能力已不存在时关闭尝试弹层");
	assert.equal(backdrop.classList.contains("is-closing"), true, "旧弹层被关闭，不保留旧尝试行");
	assert.equal(run.get("trace-auto").hidden, false, "弹层关闭后自动刷新恢复");
	run.Mock.state.tasks = tasks;
	await run.get("trace-refresh").fire("click");
	await run.settle();
	run.get("trace-graph")._mountSpec.onToggleAttempts("run-tests");
	const reopened = run.get("trace-attempts");
	assert.ok(reopened && run.A.topOpenModal() === reopened, "恢复任务后可以再次打开尝试弹层");
	assert.notEqual(reopened, backdrop, "重新打开时新建弹层，旧尝试行不会残留");
	run.Mock.state.tasks = [];
	await run.get("trace-refresh").fire("click");
	await run.settle();
	assert.equal(run.A.topOpenModal(), null, "新结果里没有任务（result=null）时关闭尝试弹层");
	assert.equal(reopened.classList.contains("is-closing"), true, "任务清空后旧弹层关闭");
});

test("#1101 playbook detail: the template draft blocks reload exactly while it differs from the server baseline", async () => {
  const page = await b2Page('playbook', '?namespace=default&id=project-chain', async run => {
    await pbCreate(run.req);
  });
  const content = page.get('pb-file-content');
  const picker = page.get('pb-file-path');
  const original = content.value;
  assert.ok(original.length > 0, '模板原文必须真的读进来了');
  assert.equal(unloadWarns(page), false, '刚读回的模板与基线一致：刷新不拦');

  content.value = original + '\n';
  assert.equal(unloadWarns(page), true, '逐字编辑必须算脏');

  content.value = original;
  assert.equal(unloadWarns(page), false, '改回原值就算干净（不是“碰过就脏”）');

  picker.value = 'capabilities/review.yaml';
  await picker.fire('change');
  assert.notEqual(content.value, original, '换文件必须换成那份文件的内容');
  picker.value = 'playbook.yaml';
  await picker.fire('change');
  assert.equal(content.value, original);
  assert.equal(unloadWarns(page), false, '换到别的文件再换回来：不拦');

  picker.value = 'capabilities/review.yaml';
  await picker.fire('change');
  content.value += '\n';
  assert.equal(unloadWarns(page), true, '改一个被引用的文件也算脏');
  await page.get('pb-save-template').fire('click');
  await page.settle();
  assert.equal(page.calls.filter(c => c.opts && c.opts.method === 'PUT').length, 1, '必须真的发一次模板 PUT');
  assert.equal(unloadWarns(page), false, '保存成功（200）后基线重设：刷新不拦');

  page.get('pb-new-path').value = 'capabilities/extra.yaml';
  await page.get('pb-add-file').fire('click');
  assert.equal(content.value, '', '新增空文件后 textarea 是空的');
  assert.equal(unloadWarns(page), true, '新增一个空文件也算脏（草稿里多了一份文件）');

  await page.get('pb-save-template').fire('click');
  await page.settle();
  assert.equal(unloadWarns(page), true, '保存被拒（未被引用的文件）时必须保留草稿并继续拦');

  await page.get('pb-reload-template').fire('click');
  await page.settle();
  assert.equal(content.value, original, '重新载入后 textarea 回到服务端的原文');
  assert.equal(unloadWarns(page), false, '重新载入模板后基线重设：刷新不拦');
});

test("#1101 capabilities / sources YAML create: the draft kept after the modal closes still blocks reload", async () => {
  const capDoc = JSON.stringify({ apiVersion: 'anotify/v1', kind: 'Capability', metadata: { name: 'dirty-guard-cap' },
    spec: { run: { entrypoint: 'run.sh', files: { 'run.sh': '#!/bin/sh\necho hi\n' } } } }, null, 2);
  const srcDoc = JSON.stringify({ apiVersion: 'anotify/v1', kind: 'Source', metadata: { name: 'dirty-guard-src' },
    spec: { kind: 'manual', config: {}, targets: [] } }, null, 2);

  const caps = await b2Page('capabilities', '?namespace=default');
  const capInput = caps.get('cap-yaml-input');
  assert.equal(unloadWarns(caps), false, 'YAML textarea 空着：刷新不拦');
  capInput.value = '  \n\t\n';
  assert.equal(unloadWarns(caps), false, '只有空白：刷新不拦');
  await caps.get('caps-yaml').fire('click');
  capInput.value = capDoc;
  await caps.get('cap-yaml-cancel').fire('click');
  assert.equal(capInput.value, capDoc, '取消关闭不清空草稿（重开继续编辑）');
  assert.equal(unloadWarns(caps), true, '弹层已关、草稿还在 textarea：刷新必须问');
  await caps.get('caps-yaml').fire('click');
  await caps.get('cap-yaml-submit').fire('click');
  await caps.settle();
  assert.ok(caps.calls.some(c => String(c.url).endsWith('/capabilities/yaml') && c.opts.method === 'POST'), '创建必须真的发一次 YAML POST');
  assert.equal(capInput.value, '', '创建成功后清空草稿');
  assert.equal(unloadWarns(caps), false, '创建成功后刷新不拦');

  const sources = await b2Page('sources', '?namespace=default');
  const srcInput = sources.get('src-yaml-input');
  assert.equal(unloadWarns(sources), false, 'YAML textarea 空着：刷新不拦');
  srcInput.value = '  \n\t\n';
  assert.equal(unloadWarns(sources), false, '只有空白：刷新不拦');
  await sources.get('btn-new-yaml').fire('click');
  srcInput.value = srcDoc;
  await sources.get('src-yaml-cancel').fire('click');
  assert.equal(srcInput.value, srcDoc, '取消关闭不清空草稿（重开继续编辑）');
  assert.equal(unloadWarns(sources), true, '弹层已关、草稿还在 textarea：刷新必须问');
  await sources.get('btn-new-yaml').fire('click');
  await sources.get('src-yaml-submit').fire('click');
  await sources.settle();
  assert.ok(sources.calls.some(c => String(c.url).endsWith('/sources/yaml') && c.opts.method === 'POST'), '创建必须真的发一次 YAML POST');
  assert.equal(srcInput.value, '', '创建成功后清空草稿');
  assert.equal(unloadWarns(sources), false, '创建成功后刷新不拦');
});

test("#1279 capability YAML modal ships an insertable minimal example and a hint naming the required run fields", async () => {
  const html = readFileSync(path.join(ROOT, "web-src/pages/capabilities.html"), "utf8");
  assert.match(html, /id="cap-yaml-sample"/, "弹层必须带可展开示例块");
  assert.match(html, /id="cap-yaml-sample-fill"/, "示例块必须带填入按钮");
  assert.match(html, /\{\{t "caps\.yaml\.example"\}\}/);
  assert.match(html, /\{\{t "caps\.yaml\.example_fill"\}\}/);
  assert.match(html, /\{\{tHTML "caps\.yaml\.hint"\}\}/, "hint 带 <code> 内联标记，必须走 {{tHTML}} 渲染");
  assert.doesNotMatch(html, /\{\{t "caps\.yaml\.hint"\}\}/, "hint 不能走会转义标记的 {{t}}");
  const sampleMatch = /<pre id="cap-yaml-sample-body"[^>]*>([\s\S]*?)<\/pre>/.exec(html);
  assert.ok(sampleMatch, "示例正文必须真的在页面里");
  const sample = sampleMatch[1].trim();
  assert.match(sample, /^apiVersion: anotify\/v1$/m);
  assert.match(sample, /^kind: Capability$/m);
  assert.match(sample, /^metadata:\n  name: \S+/m);
  assert.match(sample, /^  run:\n    entrypoint: \S+\n    files:\n      \S+: \|\n        #!\/bin\/sh$/m);

  for (const lang of LANGS) {
    const entries = parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), "utf8"), lang).entries;
    const hint = entries.get("caps.yaml.hint");
    assert.ok(hint && hint.value.includes("<code>spec.run.entrypoint</code>") && hint.value.includes("<code>spec.run.files</code>"), `${lang} 的 hint 必须用 <code> 点名两个必填字段`);
    for (const key of ["caps.yaml.example", "caps.yaml.example_fill"]) {
      const entry = entries.get(key);
      assert.ok(entry && entry.value.trim().length > 0, `${lang} 缺 ${key}`);
    }
    const pagePath = lang === "zh-CN" ? "web/capabilities.html" : `web/${lang}/capabilities.html`;
    const rendered = readFileSync(path.join(ROOT, pagePath), "utf8");
    assert.ok(rendered.includes("<p class=\"field-hint\">") && rendered.includes("<code>spec.run.entrypoint</code>") && rendered.includes("<code>spec.run.files</code>"), `${lang} 生成页必须把 hint 的 <code> 渲染成标记`);
    assert.ok(!rendered.includes("&lt;code&gt;spec.run."), `${lang} 生成页不得把 hint 的 <code> 转义成裸标签`);
  }

  const run = await b2Page("capabilities", "?namespace=default");
  await run.get("caps-yaml").fire("click");
  await run.get("cap-yaml-submit").fire("click");
  assert.equal(run.get("cap-yaml-msg").children.length, 1, "空文档提交先留下错误提示");
  run.get("cap-yaml-sample-body").textContent = sample;
  await run.get("cap-yaml-sample-fill").fire("click");
  const input = run.get("cap-yaml-input");
  assert.equal(input.value, sample + "\n", "填入示例把折叠块正文原样抄进 textarea");
  assert.equal(run.get("cap-yaml-msg").children.length, 0, "填入示例清掉上一条错误提示");
  await run.get("cap-yaml-submit").fire("click");
  await run.settle();
  const post = run.calls.find((c) => String(c.url).endsWith("/capabilities/yaml") && c.opts && c.opts.method === "POST");
  assert.ok(post, "填入的示例必须能提交到 YAML 创建端点");
  assert.equal(JSON.parse(post.opts.body).yaml, sample + "\n", "提交的正是示例原文");
  assert.equal(input.value, "", "创建成功后清空草稿");
  assert.equal(unloadWarns(run), false, "创建成功后刷新不拦");
});

test("#1289 docs and playbook import UX ship a minimal playbook.yaml guide, real labels, slug hints and an insertable starter", async () => {
  const docs = readFileSync(path.join(ROOT, "web-src/pages/docs.html"), "utf8");
  assert.match(docs, /<section id="playbooks" class="doc-anchor doc-sec reveal visible">/);
  assert.equal((docs.match(/href="#playbooks"/g) || []).length, 2, "桌面与窄屏目录都要有编写预案入口");
  assert.match(docs, /\{\{tHTML "docs\.playbooks\.fields\.name"\}\}/, "字段说明带内联标记，必须走 tHTML");
  const docsSampleMatch = /<pre class="code-body">([\s\S]*?)<\/pre>/.exec(docs.slice(docs.indexOf('id="playbooks"'), docs.indexOf('id="design-notes"')));
  assert.ok(docsSampleMatch, "文档必须包含 playbook.yaml 最小示例");
  const docsSample = docsSampleMatch[1];
  assert.match(docsSample, /^apiVersion: anotify\/v1$/m);
  assert.match(docsSample, /^kind: Playbook$/m);
  assert.match(docsSample, /^metadata:\n  name: hello-playbook$/m);
  assert.match(docsSample, /^spec:\n  values:/m);
  assert.match(docsSample, /^  capabilities: \[\]$/m);
  assert.match(docsSample, /^  sources: \[\]$/m);

  const listHtml = readFileSync(path.join(ROOT, "web-src/pages/playbooks.html"), "utf8");
  assert.match(listHtml, /<label id="pb-upload-files-label" for="pb-upload-files" class="field-label">/);
  assert.match(listHtml, /<label id="pb-upload-directory-label" for="pb-upload-directory" class="field-label">/);
  assert.doesNotMatch(listHtml, /<span id="pb-upload-(?:files|directory)-label"/);
  assert.match(listHtml, /id="pb-input-name"[^>]*placeholder="my-playbook"/);
  assert.match(listHtml, /<p id="pb-input-name-hint" class="field-hint">\{\{t "pb\.v4\.slug_hint"\}\}<\/p>/);
  assert.match(listHtml, /id="pb-import-sample"[\s\S]*?id="pb-import-sample-body"[\s\S]*?id="pb-import-sample-fill"/);
  assert.match(listHtml, /id="pb-import-docs" href="docs\.html#playbooks"/);
  const listSampleMatch = /<pre id="pb-import-sample-body"[^>]*>([\s\S]*?)<\/pre>/.exec(listHtml);
  assert.ok(listSampleMatch, "导入弹层必须带 starter 示例正文");
  const listSample = listSampleMatch[1].trim();
  assert.match(listSample, /^apiVersion: anotify\/v1$/m);
  assert.match(listSample, /^kind: Playbook$/m);
  assert.match(listSample, /^  capabilities: \[\]$/m);
  assert.match(listSample, /^  sources: \[\]$/m);
  assert.equal(docsSample.trim(), listSample, "docs.html 与 playbooks.html 的最小示例必须逐字一致");
  assert.match(listHtml, /<details class="pb-sample" id="pb-import-advanced">/);
  assert.match(listHtml, /id="pb-input-files"[^>]*placeholder="\{\}"/);
  assert.doesNotMatch(listHtml, /<textarea id="pb-input-files"[^>]*>\{\}<\/textarea>/, "文件集 JSON 不默认预填 {}");

  const releaseHtml = readFileSync(path.join(ROOT, "web-src/pages/release.html"), "utf8");
  assert.match(releaseHtml, /id="rd-docs" href="docs\.html#playbooks"/);

  const detailHtml = readFileSync(path.join(ROOT, "web-src/pages/playbook.html"), "utf8");
  assert.match(detailHtml, /id="pb-docs-link" href="docs\.html#playbooks"/);
  assert.match(detailHtml, /id="pb-template-docs" href="docs\.html#playbooks"/);
  assert.match(detailHtml, /<label id="pb-import-map-label" for="pb-import-map" class="field-label">/);
  assert.doesNotMatch(detailHtml, /<span id="pb-import-map-label"/);

  for (const lang of LANGS) {
    const entries = parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), "utf8"), lang).entries;
    for (const key of [
      "docs.toc.playbooks", "docs.playbooks.title", "docs.playbooks.intro",
      "docs.playbooks.minimal.title", "docs.playbooks.fields.title",
      "docs.playbooks.fields.name", "docs.playbooks.fields.values",
      "docs.playbooks.fields.capabilities", "docs.playbooks.fields.sources",
      "docs.playbooks.fields.requires", "docs.playbooks.fields.files",
      "docs.playbooks.open", "pb.v4.slug_hint", "pb.v4.docs_link",
      "pb.v4.sample_title", "pb.v4.sample_fill", "pb.v4.file_map",
      "pb.v4.file_map_summary", "pb.v4.invalid_json",
    ]) {
      const entry = entries.get(key);
      assert.ok(entry && entry.value.trim().length > 0, `${lang} 缺 ${key}`);
    }
    assert.match(entries.get("pb.empty").value, /playbook|プレイブック|预案/i);
    assert.doesNotMatch(entries.get("pb.v4.raw_missing").value, /<code|<\/code>/, `${lang} 的 raw_missing 不得带 HTML 标签`);
    assert.doesNotMatch(entries.get("pb.v4.file_map").value, /未渲染|unrendered|sin renderizar|未展開/i, `${lang} 的 file_map 术语不得偏开发向`);
    assert.match(entries.get("docs.playbooks.fields.capabilities").value, /\.yml/, `${lang} 的能力引用规则要包含 .yml`);
    assert.match(entries.get("docs.playbooks.fields.capabilities").value, /playbook\.yaml/, `${lang} 的能力引用规则要点名豁免 playbook.yaml`);
    assert.match(entries.get("docs.playbooks.fields.files").value, /\.yml/, `${lang} 的文件引用规则要包含 .yml`);
    const docsPath = lang === "zh-CN" ? "web/docs.html" : `web/${lang}/docs.html`;
    const rendered = readFileSync(path.join(ROOT, docsPath), "utf8");
    assert.ok(rendered.includes('id="playbooks"'), `${lang} 生成页缺少编写预案章节`);
    assert.ok(rendered.includes('<code class="doc-code">metadata.name</code>'), `${lang} 生成页必须把字段说明渲染成标记`);
    assert.ok(!rendered.includes("&lt;code"), `${lang} 生成页不得把字段说明的 code 转义成裸标签`);
    const listPath = lang === "zh-CN" ? "web/playbooks.html" : `web/${lang}/playbooks.html`;
    const listRendered = readFileSync(path.join(ROOT, listPath), "utf8");
    assert.ok(listRendered.includes('id="pb-import-sample"') && listRendered.includes('placeholder="my-playbook"'), `${lang} 生成页缺少导入示例或 slug 占位`);
    assert.ok(listRendered.includes('id="pb-import-advanced"'), `${lang} 生成页缺少进阶文件集 JSON 折叠区`);
  }

  const zhDict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"), "zh-CN").entries].map(([k, v]) => [k, v.value]),
  );
  const list = await b2Page("playbooks", "?namespace=default", ({ sandbox }) => { sandbox.AnotifyI18n = zhDict; });
  assert.equal(list.get("pb-empty").classList.contains("hidden"), false, "空库必须渲染空态");
  const emptyText = b2Text(list.get("pb-empty"));
  assert.ok(emptyText.includes(zhDict["pb.subtitle"]), "空态要解释预案是什么");
  assert.ok(emptyText.includes(zhDict["pb.empty"]) && emptyText.includes("最小示例"), "空态要给出下一步");
  const emptyCta = b2Find(list.get("pb-empty"), n => n.id === "pb-empty-cta")[0];
  const emptyDocs = b2Find(list.get("pb-empty"), n => n.id === "pb-empty-docs")[0];
  assert.ok(emptyCta, "空态保留导入入口");
  assert.ok(emptyDocs, "空态要有编写文档链接");
  assert.equal(emptyDocs.href, "docs.html#playbooks");
  await emptyCta.fire("click");
  assert.equal(list.get("pb-import-modal").classList.contains("hidden"), false, "空态主按钮打开导入弹层");

  list.get("pb-import-sample-body").textContent = listSample;
  await list.get("pb-import-sample-fill").fire("click");
  const filled = JSON.parse(list.get("pb-input-files").value);
  assert.deepEqual(Object.keys(filled), ["playbook.yaml"], "填入示例只写根清单");
  assert.equal(filled["playbook.yaml"], listSample + "\n", "填入示例逐字使用 starter 正文");
  assert.equal(list.get("pb-input-name").value, "hello-playbook", "填入示例同步预案名");
  list.get("pb-input-kind").value = "files";
  await list.get("pb-import-form").fire("submit");
  await list.settle();
  const created = list.calls.filter(c => c.opts && c.opts.method === "POST" && c.url.endsWith("/playbooks")).at(-1);
  assert.ok(created, "填入的 starter 必须能提交保存");
  assert.equal(created.url, "/v1/namespaces/default/playbooks");
  assert.ok(list.Mock.state.playbooks.some(p => p.ns === "default" && p.name === "hello-playbook"), "starter 示例要真的创建预案");
});

test("#1289 local playbook parse and validation errors render field hints instead of server failure UI", async () => {
  const zh = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, "web-src/locales/zh-CN.yaml"), "utf8"), "zh-CN").entries].map(([k, v]) => [k, v.value]),
  );
  const assertHint = (host, pattern, label) => {
    assert.equal(host.children.length, 1, `${label} 只留一条提示`);
    assert.equal(host.children[0].className, "field-error", `${label} 走字段级 field-error`);
    assert.equal(host.children[0].getAttribute("role"), "alert", `${label} 提示带 role=alert`);
    const text = b2Text(host.children[0]);
    assert.match(text, pattern, label);
    assert.doesNotMatch(text, /载入失败|请求失败|请求 ID|管理员|<code>/, `${label} 不得复用服务端故障 UI 或显示 HTML 标签`);
    assert.equal(
      b2Find(host, n => n && n.getAttribute && (n.getAttribute("data-err-action") || n.getAttribute("data-request-id"))).length,
      0,
      `${label} 不带重试或请求 ID`,
    );
  };

  const list = await b2Page("playbooks", "?namespace=default", ({ sandbox }) => { sandbox.AnotifyI18n = zh; });
  list.get("pb-upload-files").files = [{ name: "broken.json", text: async () => "{" }];
  await list.get("pb-upload-files").fire("change");
  await list.settle();
  assertHint(list.get("pb-import-result"), /不是合法.*JSON/, "读取损坏 JSON 文件");
  list.get("pb-input-kind").value = "files";
  list.get("pb-input-files").value = "{";
  await list.get("pb-import-form").fire("submit");
  await list.settle();
  assertHint(list.get("pb-import-result"), /不是合法.*JSON/, "提交时解析文件集 JSON");
  assert.equal(list.get("pb-create").disabled, false, "本地解析失败后保存按钮恢复可用");

  const detail = await b2Page("playbook", "?namespace=default&id=project-chain", async run => {
    run.sandbox.AnotifyI18n = zh;
    await pbCreate(run.req, playbookFiles());
  });
  const importMap = detail.get("pb-import-map");
  importMap.files = [{ text: async () => "{" }];
  await importMap.fire("change", { target: importMap });
  await detail.settle();
  assertHint(detail.get("pb-template-state"), /不是合法.*JSON/, "导入损坏的模板 JSON");
  importMap.files = [{ text: async () => JSON.stringify({ "other.yaml": "x" }) }];
  await importMap.fire("change", { target: importMap });
  await detail.settle();
  assertHint(detail.get("pb-template-state"), /缺少 playbook\.yaml/, "导入 map 缺少 playbook.yaml");
  detail.get("pb-values-json").value = "{";
  await detail.get("pb-use-json").fire("click");
  assertHint(detail.get("pb-schema-state"), /不是合法.*JSON/, "采用损坏的 values JSON");
  detail.get("pb-values-json").value = "[]";
  await detail.get("pb-use-json").fire("click");
  assertHint(detail.get("pb-schema-state"), /安装参数必须是 JSON 对象/, "采用非对象 values JSON");
});

const SUBTITLE_ALLOW = {
  "caps.form.files_hint": "校验规则：入口文件首行必须是 shebang",
  "caps.form.env_hint": "校验规则：vars.* 必须同时写进 requires.values",
  "nodes.v4.ns_hint": "空态：这台节点从未申报过命名空间",
  "nodes.v4.wizard_reinstall_hint": "后果：换新令牌会让旧令牌与旧会话立刻失效",
  "pb.v4.delete_hint": "后果：删除不是卸载，能力/源/回执都保留，且要版本令牌",
  "pb.v4.package_hint": "校验规则：引用到的文件必须都在预案包里",
  "security.recovery.desc_prefix": "后果：丢失全部设备时的唯一后路（恢复码的用途）",
  "index.heatmap.unit": "单位/量纲：条/天",
  "nodes.v4.wizard_name_hint": "校验规则：节点名的字符集与长度",
  "nodes.v4.wizard_ns_hint": "后果/口径：选择全部或部分命名空间决定派发范围",
  "admin.forbidden.body": "错误态：403 说明与申请权限的路径",
  "pb.v4.unapplied_hint": "后果/操作：复用不改参数，需比较后人工编辑",
  "pb.v4.release_conflict_owner": "错误详情：占用方 release 与安装记录 id",
  "pb.v4.manual_deploy_hint": "后果：安装不部署，需到能力页人工部署",
  "pb.v4.delete_stale": "错误态：409 后提示需重新确认删除",
  "source_detail.schema_none": "空态：载荷契约没有声明字段",
  "source_detail.warnings_hint": "告警后果：回显库内原值、运行期宽松解释",
  "source_detail.poll_env_hint": "规则：四个指针缺省按下方的默认值",
  "source_detail.secret_set_yes": "状态：HMAC 签名已设置（只写不读）",
  "sources.v4.no_target": "空态：无目标合法，事件与 trace 保留",
  "no_target": "空态：源没有目标",
  "dedup": "规则/口径：投递 ID 30 天去重",
  "task.v4.env_hint": "口径/后果：只展示名字与来源，不读取本机值",
  "scope.new_ns_name_hint": "校验规则：命名空间名的字符集、开头与长度",
  "scope.new_ns_display_hint": "规则：显示名留空时与名字相同",
};

const SUBTITLE_CLASSES = new Set(["card-sub", "field-hint", "c2-note", "stat-foot", "sec-sec-sub", "doc-kv-hint"]);
const TITLE_CLASS = "card-title";

function scanHtmlSubtitlePairs(file, src) {
  let masked = src.replace(/<!--[\s\S]*?-->/g, (m) => m.replace(/[^\n]/g, " "));
  masked = masked.replace(/\{\{\/\*[\s\S]*?\*\/\}\}/g, (m) => m.replace(/[^\n]/g, " "));
  const tags = [];
  let i = 0;
  while ((i = masked.indexOf("<", i)) >= 0) {
    if (masked.startsWith("{{", i)) { i += 2; continue; }
    let j = i + 1;
    let q = null;
    for (; j < masked.length; j += 1) {
      const c = masked[j];
      if (q) { if (c === q) q = null; }
      else if (c === '"' || c === "'") q = c;
      else if (c === ">") break;
    }
    if (j >= masked.length) break;
    const raw = masked.slice(i + 1, j);
    const m = /^(\/?)\s*([a-zA-Z][\w-]*)/.exec(raw);
    if (!m) { i = j + 1; continue; }
    const closing = !!m[1];
    const tag = m[2].toLowerCase();
    const cls = /class\s*=\s*("([^"]*)"|'([^']*)')/i.exec(raw);
    const classes = cls ? (cls[2] ?? cls[3] ?? "").trim().split(/\s+/).filter(Boolean) : [];
    tags.push({ start: i, end: j + 1, closing, tag, classes, raw });
    i = j + 1;
    if ((tag === "script" || tag === "style") && !closing) {
      const close = new RegExp("</" + tag + "\\s*>", "i").exec(masked.slice(i));
      if (close) i += close.index;
    }
  }
  const voidTags = new Set(["area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param", "source", "track", "wbr"]);
  const root = { tag: "#root", children: [], parent: null, start: 0, end: src.length, classes: [], isRoot: true };
  const stack = [root];
  for (const t of tags) {
    if (t.closing) {
      for (let k = stack.length - 1; k > 0; k -= 1) {
        if (stack[k].tag === t.tag) { stack[k].end = t.end; stack.splice(k); break; }
      }
      continue;
    }
    const node = { tag: t.tag, classes: t.classes, start: t.start, end: Math.min(t.end, src.length), parent: stack[stack.length - 1], children: [] };
    node.parent.children.push(node);
    if (!/\/\s*$/.test(t.raw) && !voidTags.has(t.tag)) stack.push(node);
  }
  const ownText = (n) => {
    if (n.isRoot) return "";
    const openEnd = src.indexOf(">", n.start) + 1;
    let out = "";
    let pos = openEnd;
    for (const c of n.children) {
      if (c.start >= pos) out += src.slice(pos, c.start);
      out += ownText(c);
      pos = Math.max(pos, c.end);
    }
    if (n.end > openEnd) out += src.slice(pos, n.end);
    return out;
  };
  const elems = [];
  const walk = (n) => { if (!n.isRoot) { n.own = ownText(n); elems.push(n); } n.children.forEach(walk); };
  walk(root);
  const keyOf = (s) => { const m = /\{\{\s*t\s+"([^"]+)"/.exec(s); return m ? m[1] : null; };
  const rawText = (s) => s.replace(/\{\{[\s\S]*?\}\}/g, " ").replace(/<[^>]*>/g, " ").replace(/\s+/g, " ").trim();
  const lineOf = (pos) => src.slice(0, pos).split("\n").length;
  const hasSub = (root, after) => elems.some((n) => n !== root && n.start >= after && n.start < root.end && n.classes.some((c) => SUBTITLE_CLASSES.has(c)));
  const containerOf = (el) => {
    const parent = el.parent;
    if (hasSub(parent, el.end)) return parent;
    for (let c = parent.parent; c && !c.isRoot; c = c.parent) {
      if (["section", "details", "dialog"].includes(c.tag) || c.classes.some((x) => x === "card" || x === "card-pad" || x === "modal-panel")) return c;
    }
    return parent;
  };
  const depthIn = (n, box) => {
    let d = 0;
    for (let c = n.parent; c && c !== box; c = c.parent) d += 1;
    return d;
  };
  const found = [];
  for (const el of elems) {
    if (!el.classes.includes(TITLE_CLASS)) continue;
    const box = containerOf(el);
    const desc = elems.filter((n) => n !== box && n.start >= el.end && n.start < box.end).sort((a, b) => a.start - b.start);
    for (const d of desc) {
      if (d.classes.includes(TITLE_CLASS)) break;
      if (depthIn(d, box) > 2) continue;
      if (d.classes.some((c) => SUBTITLE_CLASSES.has(c))) {
        const key = keyOf(d.own);
        const raw = rawText(d.own);
        if (!key && (!/[㐀-鿿A-Za-z]{2}/.test(raw))) continue;
        found.push({ file, line: lineOf(d.start), titleKey: keyOf(src.slice(el.start, el.end)), subKey: key || "LITERAL:" + raw.slice(0, 40), how: "static" });
      }
    }
  }
  return found;
}

function tokenizeJs(src) {
  const toks = [];
  let i = 0;
  while (i < src.length) {
    const c = src[i];
    if (/\s/.test(c)) { i += 1; continue; }
    if (c === "/" && src[i + 1] === "/") { const nl = src.indexOf("\n", i); i = nl < 0 ? src.length : nl; continue; }
    if (c === "/" && src[i + 1] === "*") { const e = src.indexOf("*/", i + 2); i = e < 0 ? src.length : e + 2; continue; }
    if (c === '"' || c === "'" || c === "`") {
      const start = i;
      const q = c;
      i += 1;
      let val = "";
      while (i < src.length) {
        const d = src[i];
        if (d === "\\") { val += src[i + 1] ?? ""; i += 2; continue; }
        if (d === q) { i += 1; break; }
        if (q === "`" && d === "$" && src[i + 1] === "{") {
          let depth = 1;
          i += 2;
          val += "${";
          while (i < src.length && depth > 0) {
            const e = src[i];
            if (e === "{") depth += 1;
            else if (e === "}") depth -= 1;
            val += e;
            i += 1;
          }
          continue;
        }
        val += d;
        i += 1;
      }
      toks.push({ type: "str", value: val, start, end: i });
      continue;
    }
    if (/[A-Za-z_$]/.test(c)) {
      const start = i;
      i += 1;
      while (i < src.length && /[A-Za-z0-9_$]/.test(src[i])) i += 1;
      toks.push({ type: "ident", value: src.slice(start, i), start, end: i });
      continue;
    }
    if (/[0-9]/.test(c)) {
      const start = i;
      i += 1;
      while (i < src.length && /[0-9.]/.test(src[i])) i += 1;
      toks.push({ type: "num", value: src.slice(start, i), start, end: i });
      continue;
    }
    toks.push({ type: "punct", value: c, start: i, end: i + 1 });
    i += 1;
  }
  return toks;
}

function scanJsSubtitlePairs(file, src, lineOffset = 0, allSubtitles = false) {
  const toks = tokenizeJs(src);
  const pair = new Map();
  const stack = [];
  const opens = new Set(["(", "[", "{"]);
  const closes = { ")": "(", "]": "[", "}": "{" };
  for (let i = 0; i < toks.length; i += 1) {
    const t = toks[i];
    if (t.type !== "punct") continue;
    if (opens.has(t.value)) stack.push(i);
    else if (closes[t.value]) {
      for (let k = stack.length - 1; k >= 0; k -= 1) {
        if (toks[stack[k]].value === closes[t.value]) { pair.set(stack[k], i); pair.set(i, stack[k]); stack.splice(k); break; }
      }
    }
  }
  const splitArgs = (openIdx) => {
    const closeIdx = pair.get(openIdx);
    if (closeIdx == null) return [];
    const args = [];
    let start = openIdx + 1;
    let depth = 0;
    for (let i = openIdx + 1; i < closeIdx; i += 1) {
      const t = toks[i];
      if (t.type === "punct" && (t.value === "(" || t.value === "[" || t.value === "{")) depth += 1;
      else if (t.type === "punct" && (t.value === ")" || t.value === "]" || t.value === "}")) depth -= 1;
      else if (t.type === "punct" && t.value === "," && depth === 0) {
        args.push({ from: start, to: i, text: src.slice(toks[start]?.start ?? 0, toks[i - 1]?.end ?? 0) });
        start = i + 1;
      }
    }
    if (start < closeIdx) args.push({ from: start, to: closeIdx, text: src.slice(toks[start]?.start ?? 0, toks[closeIdx - 1]?.end ?? 0) });
    return args;
  };
  const calls = [];
  for (let i = 0; i < toks.length - 1; i += 1) {
    const t = toks[i];
    if (t.type !== "ident") continue;
    const n = toks[i + 1];
    if (!(n.type === "punct" && n.value === "(")) continue;
    const closeIdx = pair.get(i + 1);
    if (closeIdx == null) continue;
    const prev = toks[i - 1];
    const isMethod = !!(prev && prev.type === "punct" && prev.value === ".");
    calls.push({ name: t.value, tok: i, openIdx: i + 1, closeIdx, start: t.start, end: toks[closeIdx].end, isMethod, args: splitArgs(i + 1), parent: null });
  }
  const byOpen = [...calls].sort((a, b) => a.openIdx - b.openIdx);
  const active = [];
  for (const c of byOpen) {
    while (active.length && active[active.length - 1].closeIdx < c.openIdx) active.pop();
    c.parent = active[active.length - 1] ?? null;
    active.push(c);
  }
  const lineOf = (pos) => src.slice(0, pos).split("\n").length + lineOffset;
  const elemNames = new Set(["el", "dom", "txt", "make"]);
  const appendMethods = new Set(["append", "replaceChildren", "appendChild", "prepend"]);
  const elems = [];
  for (const c of calls) {
    if (!elemNames.has(c.name) || c.isMethod) continue;
    const callText = src.slice(c.start, c.end);
    const classArg = c.args[1]?.text ?? "";
    let classes = [];
    const strArg = /^\s*(["'`])([^"'`]*)\1\s*$/.exec(classArg);
    if (strArg) classes = strArg[2].trim().split(/\s+/);
    else {
      const prop = /\bclass\s*:\s*["'`]([^"'`]*)["'`]/.exec(classArg);
      if (prop) classes = prop[1].trim().split(/\s+/);
    }
    classes = classes.filter(Boolean);
    if (!classes.some((x) => x === TITLE_CLASS || SUBTITLE_CLASSES.has(x))) continue;
    const kind = classes.includes(TITLE_CLASS) ? "title" : "sub";
    const tm = /\bt\(\s*["']([^"']+)["']/.exec(callText);
    const key = tm ? tm[1] : null;
    let receiver = null;
    if (c.parent && c.parent.isMethod && appendMethods.has(c.parent.name)) {
      const dot = c.parent.tok - 1;
      let j = dot - 1;
      let startTok = dot;
      while (j >= 0) {
        const tk = toks[j];
        if (tk.type === "ident") {
          startTok = j;
          j -= 1;
          if (toks[j]?.value === ".") { j -= 1; continue; }
          break;
        }
        if (tk.type === "punct" && tk.value === ")") {
          const o = pair.get(j);
          if (o == null) break;
          startTok = o;
          j = o - 1;
          if (toks[j]?.type === "ident") {
            startTok = j;
            j -= 1;
            if (toks[j]?.value === ".") { j -= 1; continue; }
          }
          break;
        }
        break;
      }
      receiver = src.slice(toks[startTok].start, toks[dot - 1].end).trim();
    }
    let parentKey = null;
    if (c.parent) {
      if (elemNames.has(c.parent.name) && !c.parent.isMethod) parentKey = "el:" + c.parent.tok;
      else if (c.parent.isMethod && appendMethods.has(c.parent.name)) parentKey = "m:" + c.parent.tok;
    }
    let argIndex = -1;
    if (c.parent) {
      const pa = c.parent.args;
      for (let ai = 0; ai < pa.length; ai += 1) {
        if (c.tok >= pa[ai].from && c.closeIdx < pa[ai].to) { argIndex = ai; break; }
      }
    }
    elems.push({ ...c, classes, key, kind, parentKey, receiver, argIndex });
  }
  const funcs = [];
  for (let i = 0; i < toks.length; i += 1) {
    if (toks[i].type !== "ident" || toks[i].value !== "function") continue;
    let j = i + 1;
    if (toks[j]?.type === "ident") j += 1;
    if (toks[j]?.value !== "(") continue;
    const closeP = pair.get(j);
    if (closeP == null) continue;
    let k = closeP + 1;
    if (toks[k]?.value !== "{") continue;
    const closeB = pair.get(k);
    if (closeB == null) continue;
    funcs.push({ tokStart: i, tokEnd: closeB });
  }
  funcs.push({ tokStart: 0, tokEnd: toks.length - 1 });
  const scopeOf = (tok) => {
    let best = null;
    for (const f of funcs) {
      if (f.tokStart <= tok && tok <= f.tokEnd) {
        if (!best || f.tokEnd - f.tokStart < best.tokEnd - best.tokStart) best = f;
      }
    }
    return best;
  };
  const found = [];
  const byParent = new Map();
  for (const e of elems) {
    if (e.parentKey && e.argIndex >= 0) {
      if (!byParent.has(e.parentKey)) byParent.set(e.parentKey, []);
      byParent.get(e.parentKey).push(e);
    }
  }
  for (const arr of byParent.values()) {
    arr.sort((a, b) => a.argIndex - b.argIndex);
    let lastTitle = null;
    for (const e of arr) {
      if (e.kind === "title") lastTitle = e;
      else if (e.kind === "sub" && lastTitle) found.push({ file, line: lineOf(e.start), titleKey: lastTitle.key, subKey: e.key, how: "sibling" });
    }
  }
  const seq = new Map();
  const addSeq = (scope, recv, e) => {
    const k = (scope ? scope.tokStart : 0) + "|" + recv;
    if (!seq.has(k)) seq.set(k, []);
    seq.get(k).push(e);
  };
  for (const e of elems) {
    if (e.receiver) addSeq(scopeOf(e.tok), e.receiver.replace(/\.body$/, ""), e);
  }
  for (const c of calls) {
    if (c.name !== "section" || c.isMethod) continue;
    const callText = src.slice(c.start, c.end);
    const tm = /\bt\(\s*["']([^"']+)["']/.exec(callText);
    if (!tm) continue;
    const assign = toks[c.tok - 1];
    const nameTok = toks[c.tok - 2];
    if (!(assign && assign.value === "=" && nameTok && nameTok.type === "ident")) continue;
    addSeq(scopeOf(c.tok), nameTok.value, { kind: "title", key: tm[1], start: c.start, tok: c.tok, closeIdx: c.closeIdx });
  }
  for (const arr of seq.values()) {
    arr.sort((a, b) => a.start - b.start);
    let lastTitle = null;
    for (const e of arr) {
      if (e.kind === "title") lastTitle = e;
      else if (e.kind === "sub" && lastTitle) found.push({ file, line: lineOf(e.start), titleKey: lastTitle.key, subKey: e.key, how: "seq" });
    }
  }
  if (allSubtitles) {
    for (const e of elems) {
      if (e.kind === "sub" && e.key) found.push({ file, line: lineOf(e.start), titleKey: null, subKey: e.key, how: "partial" });
    }
  }
  const seen = new Set();
  return found.filter((p) => {
    if (!p.subKey) return false;
    const k = p.line + ":" + p.subKey + ":" + p.how;
    if (seen.has(k)) return false;
    seen.add(k);
    return true;
  });
}

function scanAllSubtitlePairs() {
  const pagesDir = path.join(ROOT, "web-src/pages");
  const found = [];
  for (const name of readdirSync(pagesDir).filter((f) => f.endsWith(".html"))) {
    const file = "web-src/pages/" + name;
    const text = readFileSync(path.join(ROOT, file), "utf8");
    found.push(...scanHtmlSubtitlePairs(file, text));
    const re = /<script(?:\s[^>]*)?>([\s\S]*?)<\/script>/gi;
    let m;
    while ((m = re.exec(text))) {
      const openTag = m[0].slice(0, m[0].indexOf(">") + 1);
      if (/\bsrc=/.test(openTag)) continue;
      const offset = text.slice(0, m.index).split("\n").length - 1;
      found.push(...scanJsSubtitlePairs(file, m[1], offset));
    }
  }
  found.push(...scanJsSubtitlePairs("web/partials.js", readFileSync(path.join(ROOT, "web/partials.js"), "utf8"), 0, true));
  const seen = new Set();
  return found.filter((p) => {
    const k = p.file + ":" + p.line + ":" + p.subKey + ":" + p.how;
    if (seen.has(k)) return false;
    seen.add(k);
    return true;
  });
}

test('#1221 卡片标题下的第二行只放量纲/规则/后果/空态，解释性副标题不得再长回来', () => {
  assert.deepEqual(
    scanJsSubtitlePairs("<memory>", 'box.append(el("h4", "card-title", t("a.t"))); box.append(el("p", "field-hint", t("a.h")));').map((p) => p.subKey),
    ["a.h"],
  );
  assert.deepEqual(
    scanHtmlSubtitlePairs("<memory>", '<section class="card"><div class="card-title">{{t "a.t"}}</div>' + " ".repeat(400) + '<p class="field-hint">{{t "a.h"}}</p></section>').map((p) => p.subKey),
    ["a.h"],
  );
  assert.deepEqual(
    scanHtmlSubtitlePairs("<memory>", '<section class="card"><div class="card-title">{{t "a.t"}}</div></section><section class="card"><div class="card-title">{{t "b.t"}}</div><p class="field-hint">{{t "b.h"}}</p></section>').map((p) => p.subKey),
    ["b.h"],
  );
  const found = scanAllSubtitlePairs();
  assert.ok(found.length >= 20, "扫描面不能是空集（文件或解析器坏掉就等于没检查）");
  const offenders = found.filter((f) => !Object.hasOwn(SUBTITLE_ALLOW, f.subKey));
  assert.deepEqual(offenders, [], "标题下的第二行必须是白名单里登记的判据，新加一句解释就是新增条目 → 红");
  for (const key of Object.keys(SUBTITLE_ALLOW)) {
    assert.ok(found.some((f) => f.subKey === key), `白名单里的 ${key} 已不在任何页面上：删条目，不要让白名单腐烂`);
    assert.ok(SUBTITLE_ALLOW[key].length >= 6, `${key} 的保留理由太短，等于没写`);
  }
});

test('#1221 死类不再定义：pb-desc / pb-meta / chk-sub / card-foot / file-drop-hint / wf-name', () => {
  const css = readFileSync(path.join(ROOT, "web/ui.css"), "utf8");
  const dead = ["pb-desc", "pb-meta", "chk-sub", "card-foot", "file-drop-hint", "wf-name"];
  const defined = dead.filter((cls) => new RegExp(`^\\s*\\.${cls}(?![\\w-])`, "m").test(css));
  assert.deepEqual(defined, [], "只在 ui.css 里活着、源码零使用的类会被下一次改动当成组件用，必须删定义");
  const pagesDir = path.join(ROOT, "web-src/pages");
  const used = [];
  for (const name of readdirSync(pagesDir).filter((f) => f.endsWith(".html"))) {
    const text = readFileSync(path.join(pagesDir, name), "utf8");
    for (const cls of dead) if (new RegExp(`\\b${cls}\\b`).test(text)) used.push(`${name}:${cls}`);
  }
  assert.deepEqual(used, [], "死类只能删，不能重新用起来");
});

test('#1221 删掉的解释性文案不会悄悄回到四份 locale', () => {
  const gone = [
    "index.kpi.all_time", "index.kpi.today_sub", "index.heatmap.subtitle", "index.steps.subtitle",
    "index.quickstart.steps_short", "index.flow.subtitle", "index.events.subtitle", "scope.range_line",
    "task.v4.attempts_hint", "keys.security", "keys.security.title",
    "keys.security.point1_prefix", "keys.security.point1_highlight", "keys.security.point1_suffix",
    "keys.security.point2_prefix", "keys.security.point2_highlight", "keys.security.point2_suffix",
    "keys.security.point3_prefix", "keys.security.point3_highlight", "keys.security.point3_suffix",
    "keys.security.point4", "security.passkey.subtitle", "security.password.subtitle",
    "security.session.subtitle", "docs.api.base_url_desc", "docs.api.version_desc",
    "cliauth.trust.local", "cliauth.trust.revoke", "passkeyenroll.trust.approve_only",
    "passkeyenroll.overview.desc", "admin.system.group_yaml_note", "events.v4.scope_line",
    "caps.detail.yaml_hint", "nodes.v4.authorized_note", "nodes.v4.vars_table_hint",
    "nodes.v4.retention_hint", "nodes.v4.effective_hint", "sources.v4.graph_hint",
    "pb.v4.namespace", "ui.index.quickstart_hint", "dev.hint", "source_detail.recent_hint",
    "namespace.v4.effective_source_hint", "namespace.v4.vars_table_hint", "namespace.v4.vars_raw_hint",
    "namespace.v4.yaml_hint", "release.objects_hint", "release.receipt_hint", "orphans.footnote",
  ];
  for (const lang of LANGS) {
    const flat = new Set(parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), "utf8"), lang).entries.keys());
    const back = gone.filter((key) => flat.has(key));
    assert.deepEqual(back, [], `${lang} 里这些词条已随文案删除，键集合四语言保持一致`);
  }
});

function pageStyleCss(file) {
  const html = readFileSync(path.join(ROOT, file), "utf8");
  return [...html.matchAll(/<style>([\s\S]*?)<\/style>/g)].map((m) => m[1]).join("\n").replace(/\/\*[\s\S]*?\*\//g, "");
}

function cssRuleBodies(css, selector) {
  const esc = selector.replace(/[.*+?^${}()|[\]\\]/g, "\\$&").replace(/\s+/g, "\\s+");
  const re = new RegExp(`(?:^|[}\\s;])${esc}\\s*\\{([^{}]*)\\}`, "g");
  const bodies = [];
  let m;
  while ((m = re.exec(css))) bodies.push(m[1]);
  return bodies;
}

function nestedCardHits(html) {
  const stripped = html
    .replace(/<!--[\s\S]*?-->/g, "")
    .replace(/<(script|style)\b[\s\S]*?<\/\1>/gi, "");
  const voidTags = new Set([
    "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param",
    "source", "track", "wbr", "path", "circle", "rect", "line", "polyline", "polygon", "stop",
  ]);
  const stack = [];
  const hits = [];
  const re = /<\/?([a-zA-Z][\w-]*)((?:\s+[^<>]*)?)\/?>/g;
  let m;
  while ((m = re.exec(stripped))) {
    const closing = m[0][1] === "/";
    const tag = m[1].toLowerCase();
    const selfClosing = /\/>$/.test(m[0]) || voidTags.has(tag);
    if (closing) {
      for (let i = stack.length - 1; i >= 0; i--) {
        if (stack[i].tag === tag) {
          stack.length = i;
          break;
        }
      }
      continue;
    }
    const classMatch = /\bclass\s*=\s*["']([^"']*)["']/.exec(m[2] || "");
    const classes = classMatch ? classMatch[1].split(/\s+/) : [];
    if (classes.includes("card") && stack.some((entry) => entry.card)) {
      hits.push({ tag, cls: classMatch[1] });
    }
    if (!selfClosing) stack.push({ tag, card: classes.includes("card") });
  }
  return hits;
}

test("#1222 .devf 只在 ui.css 定义一处，且是无框无底色的折叠行", () => {
  const pages = readdirSync(path.join(ROOT, "web-src/pages")).filter((f) => f.endsWith(".html"));
  assert.ok(pages.length >= 24, "页面扫描面不能为空");
  const pageDefs = [];
  let devfUsers = 0;
  for (const name of pages) {
    const css = pageStyleCss("web-src/pages/" + name);
    if (/\.devf\b/.test(css)) pageDefs.push(name);
    if (/\bdevf\b/.test(readFileSync(path.join(ROOT, "web-src/pages", name), "utf8"))) devfUsers++;
  }
  assert.deepEqual(pageDefs, [], "页面内联 <style> 不得再定义 .devf（统一由 web/ui.css 提供）");
  assert.ok(devfUsers >= 5, "仍应有多个页面使用 .devf，扫描面不能是空集");
  const ui = readFileSync(path.join(ROOT, "web/ui.css"), "utf8").replace(/\/\*[\s\S]*?\*\//g, "");
  const defs = cssRuleBodies(ui, ".devf");
  assert.equal(defs.length, 1, "ui.css 里 .devf 基础规则只能有一处");
  const body = defs[0];
  assert.doesNotMatch(body, /\bborder(?:-radius)?\s*:/, ".devf 不得再画边框/圆角");
  assert.doesNotMatch(body, /\bbackground\s*:/, ".devf 不得再铺底色");
  const bodyRule = cssRuleBodies(ui, ".devf-body");
  assert.equal(bodyRule.length, 1, "ui.css 必须提供 .devf-body");
  assert.match(bodyRule[0], /padding\s*:\s*0\s+0\s+0\s+1[0-9]px/, ".devf-body 靠缩进分层，不再靠框");
  const login = readFileSync(path.join(ROOT, "web-src/pages/login.html"), "utf8");
  assert.doesNotMatch(login, /\bauth-props\b/, "login 的三条卖点小框已随品牌面板删除（#1220），不得长回来");
  assert.doesNotMatch(login, /\bauth-brand\b/, "login 的品牌外框不得长回来");
});

test("#1222 卡片内不套第二层框：静态无 .card 套 .card，页面私有框类无边框无底色", () => {
  assert.deepEqual(nestedCardHits('<div class="card"><div class="card">x</div></div>').length, 1, "嵌套卡必须被扫描器抓到");
  assert.deepEqual(nestedCardHits('<div class="card"><p>a</p></div><section class="card"><p>b</p></section>').length, 0, "并列卡片不是嵌套");
  assert.deepEqual(nestedCardHits('<div class="card"><script>const x = \'<div class="card">\';</script></div>').length, 0, "脚本里的字符串不算静态 DOM");
  const pages = readdirSync(path.join(ROOT, "web-src/pages")).filter((f) => f.endsWith(".html"));
  const nested = [];
  for (const name of pages) {
    const html = readFileSync(path.join(ROOT, "web-src/pages", name), "utf8");
    for (const hit of nestedCardHits(html)) nested.push(name + ":" + hit.cls);
  }
  assert.deepEqual(nested, [], "静态页面模板里不得有 .card 套 .card");
  const taskHtml = readFileSync(path.join(ROOT, "web-src/pages/task.html"), "utf8");
  const start = taskHtml.indexOf("function paintAttempts()");
  const end = taskHtml.indexOf("function renderLogsControls()", start);
  assert.ok(start >= 0 && end > start, "task.html 的 paintAttempts 必须仍在扫描面里");
  const attemptsFn = taskHtml.slice(start, end);
  const attemptCards = [...attemptsFn.matchAll(/class:\s*"([^"]*)"/g)]
    .map((m) => m[1])
    .filter((cls) => cls.split(/\s+/).includes("card"));
  assert.deepEqual(attemptCards, [], "执行尝试的内层块不得再用 .card（卡片已经在外面）");
  assert.match(attemptsFn, /data-attempt/, "尝试块仍保留 data-attempt 钩子");
  const frameless = {
    "web-src/pages/trace.html": [".tr-task", ".tr-prune"],
    "web-src/pages/source-detail.html": [".sd-target", ".sd-warn", ".src-raw", ".sd-audit"],
    "web-src/pages/capability.html": [".cap-cond", ".cap-raw", ".cap-banner.is-ok"],
    "web-src/pages/admin.html": [".sys-danger"],
    "web-src/pages/node.html": [".nd-drift", ".yd-error"],
    "web-src/pages/cli-auth.html": [".device-row", ".identity"],
    "web-src/pages/docs.html": [".doc-card-head"],
    "web-src/pages/namespace.html": [".ns-adv"],
  };
  let checked = 0;
  for (const [file, selectors] of Object.entries(frameless)) {
    const css = pageStyleCss(file);
    for (const selector of selectors) {
      const bodies = cssRuleBodies(css, selector);
      assert.ok(bodies.length >= 1, `${file} 缺少 ${selector} 的规则：判据不能扫空气`);
      for (const body of bodies) {
        for (const decl of body.matchAll(/(?:^|;)\s*(border|border-radius|background)\s*:\s*([^;]+)/g)) {
          const prop = decl[1], value = decl[2].trim();
          if (prop === "border") assert.match(value, /^(?:0|none|0px)$/, `${file} ${selector} 不得再画整圈边框`);
          else assert.match(value, /^(?:0|none|transparent)$/, `${file} ${selector} 的 ${prop} 必须归零`);
        }
        checked++;
      }
    }
  }
  assert.ok(checked >= 16, "去框判据至少覆盖全部 16 条规则");
  for (const [file, selector] of [
    ["web-src/pages/trace.html", ".tr-prune"],
    ["web-src/pages/source-detail.html", ".sd-warn"],
    ["web-src/pages/admin.html", ".sys-danger"],
    ["web-src/pages/node.html", ".nd-drift"],
    ["web-src/pages/node.html", ".yd-error"],
  ]) {
    const body = cssRuleBodies(pageStyleCss(file), selector)[0];
    assert.match(body, /border-left\s*:\s*2px\s+solid/, `${file} ${selector} 的语义警示改为左侧 2px 色条`);
  }
  const ui = readFileSync(path.join(ROOT, "web/ui.css"), "utf8").replace(/\/\*[\s\S]*?\*\//g, "");
  const cardFlow = cssRuleBodies(ui, ".card .flograph--silk:not(.is-fullscreen)");
  assert.equal(cardFlow.length, 1, "卡片内的画布必须去掉自己的外框（.card .flograph--silk 覆盖规则）");
  assert.match(cardFlow[0], /border\s*:\s*0/);
  assert.match(cardFlow[0], /border-radius\s*:\s*0/);
  assert.match(cardFlow[0], /background\s*:\s*transparent/);
  assert.match(cardFlow[0], /box-shadow\s*:\s*none/);
  const barFlow = cssRuleBodies(ui, ".card .flograph--silk:not(.is-fullscreen) .flograph-bar");
  assert.equal(barFlow.length, 1, "卡片内画布的工具条靠间距分隔，不再自带底线与底色");
  assert.match(barFlow[0], /border-bottom\s*:\s*0/);
  assert.match(barFlow[0], /background\s*:\s*transparent/);
});

function cssRuleOf(file, selector) {
  const raw = readFileSync(path.join(ROOT, file), "utf8");
  const css = file.endsWith(".html")
    ? [...raw.matchAll(/<style[^>]*>([\s\S]*?)<\/style>/gi)].map((m) => m[1]).join("\n")
    : raw;
  const clean = css.replace(/\/\*[\s\S]*?\*\//g, "");
  const rules = /([^{}]+)\{([^{}]*)\}/g;
  for (let m = rules.exec(clean); m; m = rules.exec(clean)) {
    if (m[1].split(",").some((s) => s.trim() === selector)) return m[2];
  }
  return null;
}

function cssPropOf(body, prop) {
  if (body == null) return null;
  const m = new RegExp(`(?:^|;)\\s*${prop}\\s*:\\s*([^;]+)`, "m").exec(body);
  return m ? m[1].trim() : null;
}

test("#1223 行线不再当分组手段：列表行与卡片内 hairline 删除，层级交给间距与标题", () => {
  const noLine = (file, selector) => {
    const body = cssRuleOf(file, selector);
    assert.ok(body != null, `${file} 缺少 ${selector} 规则：选择器改名会让判据空转`);
    assert.equal(cssPropOf(body, "border-top"), null, `${file} ${selector} 不得用 border-top 当分割线`);
    assert.equal(cssPropOf(body, "border-bottom"), null, `${file} ${selector} 不得用 border-bottom 当分割线`);
    return body;
  };
  const padTop = (body) => {
    const raw = cssPropOf(body, "padding");
    assert.ok(raw, "规则必须有 padding");
    return Number(/(\d+(?:\.\d+)?)px/.exec(raw)[1]);
  };
  assert.ok(padTop(noLine("web/ui.css", ".list-row")) >= 16, "list-row 由 16px+ 上下内距分组");
  assert.equal(cssRuleOf("web/ui.css", ".list-row:last-child"), null, "没有 border-bottom 后 last-child 清零规则一并删除");
  assert.ok(padTop(noLine("web-src/pages/events.html", ".ev-row")) >= 16, "ev-row 由 16px+ 上下内距分组");
  assert.equal(cssRuleOf("web-src/pages/events.html", ".ev-row + .ev-row"), null, "ev-row + .ev-row 的行线规则必须为 0");
  assert.ok(padTop(noLine("web-src/pages/source-detail.html", ".sd-line")) >= 8);
  assert.equal(cssRuleOf("web-src/pages/source-detail.html", ".sd-line:last-child"), null);
  assert.equal(cssRuleOf("web-src/pages/source-detail.html", ".sd-sec:not(:first-child)"), null, "源详情小节之间不再画横线");
  assert.equal(cssPropOf(cssRuleOf("web-src/pages/source-detail.html", ".sd-body"), "gap"), "32px", "小节由 32px 间距分隔");
  const sdTitle = cssRuleOf("web-src/pages/source-detail.html", ".sd-sec-title");
  assert.ok(Number(/^(\d+(?:\.\d+)?)px/.exec(cssPropOf(sdTitle, "font-size"))[1]) >= 13.5, "小节标题用字号承担层级");
  const sdHtml = readFileSync(path.join(ROOT, "web-src/pages/source-detail.html"), "utf8");
  assert.match(sdHtml, /txt\("h3", "sd-sec-title"/, "小节标题用 h3");
  assert.match(sdHtml, /id="src-detail-body" class="sd-body hidden"/, "去外框：整块不再套 .card");
  noLine("web-src/pages/index.html", ".hm-foot");
  noLine("web-src/pages/index.html", ".fe-more > .qs-strip");
  noLine("web-src/pages/login.html", ".auth-recovery");
  noLine("web-src/pages/sources.html", ".src-more");
  noLine("web-src/pages/docs.html", ".doc-card-head");
  noLine("web-src/pages/nodes.html", ".c2-row");
  noLine("web-src/pages/namespaces.html", ".nsl-row");
  assert.equal(cssRuleOf("web-src/pages/namespaces.html", ".nsl-row:first-child"), null);
  assert.ok(padTop(noLine("web-src/pages/namespaces.html", ".nsl-main")) >= 16);
  assert.ok(padTop(noLine("web-src/pages/sources.html", "#src-list .src-row")) >= 16);
  assert.equal(cssPropOf(cssRuleOf("web-src/pages/404.html", ".nf-entries"), "border-top"), "1px solid var(--line)", "404 两组不同动作之间的线是真实分组，保留");
  assert.match(cssPropOf(cssRuleOf("web-src/pages/docs.html", ".param-table th"), "border-bottom"), /^1px solid/);
  assert.match(cssPropOf(cssRuleOf("web-src/pages/sources.html", ".src-yaml-sample .code-body"), "border-top"), /^1px solid/);
});

function docsCodeBlockSlices(src) {
  const starts = [...src.matchAll(/<div class="code-block(?:\s[^"]*)?">/g)].map((m) => m.index);
  return starts.map((start, i) => src.slice(start, i + 1 < starts.length ? starts[i + 1] : src.length));
}

function docsCodeBodyText(block) {
  const m = /<(?:pre|div) class="code-body(?:\s[^"]*)?"[^>]*>([\s\S]*?)<\/(?:pre|div)>/.exec(block);
  assert.ok(m, "代码块必须包含 .code-body 正文");
  return m[1]
    .replace(/<span[^>]*data-docs-(?:origin|namespace)[^>]*>([\s\S]*?)<\/span>/g, "$1")
    .replace(/<[^>]+>/g, "")
    .replace(/\{\{t "docs\.your_domain"\}\}/g, "hub.example.com")
    .replace(/\{namespace\}/g, "default")
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&amp;/g, "&");
}

test("#1288 接入文档两条 curl 示例复制出来可直接执行", () => {
  const src = readFileSync(path.join(ROOT, "web-src/pages/docs.html"), "utf8");
  const blocks = docsCodeBlockSlices(src);
  const curlBlocks = blocks.filter((block) => /curl -X POST/.test(docsCodeBodyText(block)));
  assert.equal(curlBlocks.length, 2, "docs 页必须保留两条 curl 示例");
  for (const block of curlBlocks) {
    const copied = docsCodeBodyText(block);
    assert.doesNotMatch(copied, /\\[ \t]/, "续行反斜杠后不得跟空格（\\ -H / \\ -d）");
    const out = execFileSync("sh", ["-c", 'curl() { printf "%s\\n" "$@"; }\n' + copied], {
      encoding: "utf8",
      timeout: 5000,
    });
    const args = out.trimEnd().split("\n");
    assert.deepEqual(args.slice(0, 4), ["-X", "POST", "https://hub.example.com/v1/namespaces/default/events", "-H"]);
    assert.ok(args.includes("Authorization: Bearer ant_send_9f3a2c8e…"));
    assert.ok(args.includes("Content-Type: application/json"));
    assert.equal(args[args.length - 2], "-d");
    const payload = JSON.parse(args[args.length - 1]);
    assert.ok(["agent_done", "pull_request.opened"].includes(payload.type), "payload 必须仍是合法 JSON");
  }
});

test("#1288 接入文档每个代码块都带可用的复制按钮", () => {
  const src = readFileSync(path.join(ROOT, "web-src/pages/docs.html"), "utf8");
  const blocks = docsCodeBlockSlices(src);
  assert.ok(blocks.length >= 7, `docs 页代码块扫描面过小：${blocks.length}`);
  for (const block of blocks) {
    assert.match(block, /<button class="copy-btn" onclick="copyBlock\(this\)">/, "每个代码块都必须有复制按钮");
    assert.match(block, /<(?:pre|div) class="code-body(?:\s[^"]*)?"/, "复制按钮必须对应一个 .code-body");
  }
  const anode = blocks.find((block) => /<(?:pre|div) class="code-body(?:\s[^"]*)?"[^>]*>name: node-a/.test(block));
  const bootstrap = blocks.find((block) => /<(?:pre|div) class="code-body(?:\s[^"]*)?"[^>]*>curl -fsSL https:\/\/&lt;your-hub&gt;\/install-anode\.sh/.test(block));
  assert.ok(anode, "必须找到 anode.yaml 代码块");
  assert.ok(bootstrap, "必须找到 install-anode.sh 代码块");
  assert.match(anode, /copy-btn/);
  assert.match(bootstrap, /copy-btn/);
});

test("#1288 docs 域名占位四语言统一为 ASCII 示例域名并保留替换说明", () => {
  for (const lang of LANGS) {
    const entries = parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), "utf8"), lang).entries;
    const domain = entries.get("docs.your_domain")?.value;
    assert.equal(domain, "hub.example.com", `${lang} 的域名占位必须是 ASCII 示例域名`);
    assert.match(domain, /^[a-z0-9.-]+$/i);
    assert.match(entries.get("docs.agent.login.note")?.value || "", /ANOTIFY_BASE_URL/, `${lang} 必须保留域名替换说明`);
  }
});

test("ADMIN empty-state copy (#1291): users and sessions state verifiable facts, not nonexistent invite or device-connection mechanisms", () => {
  const expected = {
    "zh-CN": { users: "还没有用户注册", sessions: "没有活跃的登录会话" },
    en: { users: "No users have signed up yet", sessions: "No active login sessions" },
    ja: { users: "まだユーザーは登録されていません", sessions: "アクティブなログインセッションはありません" },
    es: { users: "Aún no hay usuarios registrados", sessions: "No hay sesiones de acceso activas" },
  };
  const forbidden = /邀请|invit|long-lived|live device|device connections?|长连接|保持长连接|常時接続|conexiones activas de dispositivos/i;
  for (const lang of LANGS) {
    const file = path.join(ROOT, `web-src/locales/${lang}.yaml`);
    const { entries } = parseLocale(readFileSync(file, "utf8"), lang);
    const users = entries.get("admin.usersEmptySub");
    const sessions = entries.get("admin.sessionsEmptySub");
    assert.ok(users && sessions, `${lang}: admin.usersEmptySub / admin.sessionsEmptySub must exist`);
    assert.equal(users.value, expected[lang].users, `${lang}: 用户空态必须说明还没有用户注册`);
    assert.equal(sessions.value, expected[lang].sessions, `${lang}: 会话空态必须说明没有活跃的登录会话`);
    assert.doesNotMatch(users.value, forbidden, `${lang}: 用户空态不得描述邀请机制`);
    assert.doesNotMatch(sessions.value, forbidden, `${lang}: 会话空态不得描述设备长连接机制`);
  }
  const page = readFileSync(path.join(ROOT, "web-src/pages/admin.html"), "utf8");
  for (const [id, key] of [["users-empty", "admin.usersEmptySub"], ["sessions-empty", "admin.sessionsEmptySub"]]) {
    const start = page.indexOf(`id="${id}"`);
    assert.notEqual(start, -1, `admin.html 缺少 #${id}`);
    const end = page.indexOf("</section>", start);
    assert.notEqual(end, -1, `admin.html 的 #${id} 缺少结束锚点`);
    const block = page.slice(start, end);
    assert.ok(block.includes(`{{t "${key}"}}`), `#${id} 必须渲染 ${key}`);
    assert.doesNotMatch(block, forbidden, `#${id} 不得硬编码不存在的机制描述`);
  }
});

test('#1286 playbook: 实例行显示安装时版本，已卸载同名 release 走重新安装，升级只看生效中', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const files = playbookFiles();
  const page = await b2Page('playbook', '?namespace=default&id=project-chain', async run => {
    run.sandbox.AnotifyI18n = zh();
    const created = await pbCreate(run.req, files);
    assert.equal((await pbAction(run.req, 'install', { project: 'blue' }, { release: 'blue' })).status, 200);
    assert.equal((await pbAction(run.req, 'install', { project: 'old' }, { release: 'old' })).status, 200);
    const nextFiles = pbRawEdit(files, docs => { docs['playbook.yaml'].metadata.version = 2; });
    assert.equal((await pbReplace(run.req, created, nextFiles)).status, 200);
    const original = run.A.api;
    run.A.api = async (url, opts) => {
      const result = await original(url, opts);
      if (String(url).includes('/installs?include=uninstalled')) {
        result.installs = result.installs.map(group => group.release === 'old'
          ? Object.assign({}, group, { uninstalledAt: '2026-01-02T00:00:00Z' })
          : group);
      }
      return result;
    };
  });
  const rowOf = release => b2Find(page.get('pb-installs'), node =>
    node && node.getAttribute && node.getAttribute('data-release') === release)[0];
  const versionOf = row => b2Find(row, node =>
    node && node.getAttribute && node.getAttribute('data-release-version') !== null)[0];
  const blueRow = rowOf('blue');
  const oldRow = rowOf('old');
  assert.ok(blueRow, '生效中行必须渲染');
  assert.ok(oldRow, '已卸载行必须渲染');
  assert.equal(versionOf(blueRow).hidden, false, '实例行显示安装时版本');
  assert.match(b2Text(versionOf(blueRow)), /安装时版本 v1/, '安装时版本取自回执（v1），不是当前版本 v2');
  assert.match(b2Text(versionOf(oldRow)), /安装时版本 v1/);

  await page.get('pb-install-open').fire('click');
  const releaseInput = page.get('pb-release');
  const button = page.get('btn-install');
  releaseInput.value = 'blue';
  await releaseInput.fire('input');
  assert.equal(button.textContent, '升级安装到 v2', '生效中同名 release 判升级安装');
  assert.equal(button.title, zh()['pb.v4.install_upgrade_hint'], '升级安装提示说明不是回滚');
  releaseInput.value = 'old';
  await releaseInput.fire('input');
  assert.equal(button.textContent, '重新安装', '已卸载同名 release 不再判「升级到 vN」');
  assert.equal(button.title, zh()['pb.v4.install_reinstall_hint'], '已卸载同名 release 的提示换成重新安装');
  releaseInput.value = 'fresh';
  await releaseInput.fire('input');
  assert.equal(button.textContent, '安装（只新增）', '全新 release 仍是普通安装');
  assert.equal(button.title, zh()['pb.v4.install'], '全新 release 沿用安装提示');
});

test('#1296 playbook: 安装入口统一「安装 / 升级安装」且版本说明写明较早版本安装不是回滚', () => {
  const expected = {
    'zh-CN': {
      open_install: '安装 / 升级安装',
      install_upgrade: '升级安装到 v{n}',
      upgrade: '升级安装',
      notRollback: /不是回滚/,
      reuse: /复用现有版本/,
      mint: /新长出版本号/,
    },
    en: {
      open_install: 'Install / upgrade installation',
      install_upgrade: 'Upgrade installation to v{n}',
      upgrade: 'Upgrade installation',
      notRollback: /not a rollback/i,
      reuse: /reuse the existing version/i,
      mint: /new version number/i,
    },
    ja: {
      open_install: 'インストール / アップグレードインストール',
      install_upgrade: 'v{n} にアップグレードインストール',
      upgrade: 'アップグレードインストール',
      notRollback: /ロールバックではありません/,
      reuse: /既存の版を再利用/,
      mint: /新しい版番号/,
    },
    es: {
      open_install: 'Instalar / actualizar instalación',
      install_upgrade: 'Actualizar instalación a v{n}',
      upgrade: 'Actualizar instalación',
      notRollback: /no (?:es )?una reversión/i,
      reuse: /reutilizan la versión existente/i,
      mint: /número de versión nuevo/i,
    },
  };
  for (const lang of LANGS) {
    const entries = parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'), lang).entries;
    const val = key => entries.get(key)?.value ?? '';
    const want = expected[lang];
    assert.equal(val('pb.v4.open_install'), want.open_install, lang + ': 预案安装入口统一叫「安装 / 升级安装」');
    assert.equal(val('pb.v4.install_upgrade'), want.install_upgrade, lang + ': 已有安装名再装叫「升级安装到 vN」');
    assert.equal(val('release.upgrade'), want.upgrade, lang + ': 安装详情页的升级入口同样叫「升级安装」');
    assert.match(val('pb.v4.install_upgrade_hint'), want.notRollback, lang + ': 升级安装提示写明不是回滚');
    assert.match(val('pb.v4.versions_hint'), want.notRollback, lang + ': 版本历史说明写明较早版本安装不是回滚');
    assert.match(val('pb.v4.versions_hint'), want.reuse, lang + ': 版本历史说明写清内容相同会复用现有版本');
    assert.match(val('pb.v4.versions_hint'), want.mint, lang + ': 版本历史说明写清内容不同会新长出版本号');
    assert.match(val('pb.v4.version_pick_hint'), want.notRollback, lang + ': 安装抽屉版本选择说明写明不是回滚');
    assert.match(val('pb.v4.version_pick_hint'), want.mint, lang + ': 安装抽屉版本选择说明写清新长出版本号');
    for (const key of ['pb.v4.open_install', 'pb.v4.install_upgrade', 'pb.v4.versions_hint', 'pb.v4.version_pick_hint', 'release.upgrade']) {
      assert.equal(bannedTermHit(lang, key, val(key)), null, lang + ' ' + key + ': 不得回退到旧措辞');
    }
  }
  const page = readFileSync(path.join(ROOT, 'web-src/pages/playbook.html'), 'utf8');
  assert.ok(page.includes('<p class="field-hint">{{t "pb.v4.versions_hint"}}</p>'), '版本历史里可见的较早版本安装说明');
  assert.ok(page.includes('<p class="field-hint">{{t "pb.v4.version_pick_hint"}}</p>'), '安装抽屉版本选择下可见的较早版本安装说明');
  assert.equal(bannedTermHit('zh-CN', 'pb.v4.open_install', '安装 / 升级')?.hit, '安装 / 升级', '守卫捕获旧的安装入口措辞');
  assert.equal(bannedTermHit('zh-CN', 'pb.v4.install_upgrade', '升级到 v{n}')?.hit, '升级到 v{n}', '守卫捕获旧的升级措辞');
  assert.equal(bannedTermHit('en', 'pb.v4.open_install', 'Install / upgrade')?.hit, 'Install / upgrade', '守卫捕获旧的英文安装入口措辞');
  assert.equal(bannedTermHit('ja', 'pb.v4.open_install', 'インストール / アップグレード')?.hit, 'インストール / アップグレード', '守卫捕获旧的日文安装入口措辞');
  assert.equal(bannedTermHit('es', 'pb.v4.open_install', 'Instalar / actualizar')?.hit, 'Instalar / actualizar', '守卫捕获旧的西文安装入口措辞');
});

test('#1286 playbook: 升级深链预填 release 并只开一次安装抽屉', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const writes = [];
  const page = await b2Page('playbook', '?namespace=default&id=project-chain&release=old&install=1', async run => {
    run.sandbox.AnotifyI18n = zh();
    run.sandbox.history = { replaceState: (_state, _title, url) => { writes.push(String(url)); } };
    await pbCreate(run.req, playbookFiles());
    assert.equal((await pbAction(run.req, 'install', { project: 'old' }, { release: 'old' })).status, 200);
    const original = run.A.api;
    run.A.api = async (url, opts) => {
      const result = await original(url, opts);
      if (String(url).includes('/installs?include=uninstalled')) {
        result.installs = result.installs.map(group => Object.assign({}, group, { uninstalledAt: '2026-01-02T00:00:00Z' }));
      }
      return result;
    };
  }, { pathname: '/playbook.html' });
  assert.equal(page.get('pb-release').value, 'old', '深链把 release 预填进安装抽屉');
  assert.equal(page.get('pb-install-drawer').classList.contains('hidden'), false, '深链打开安装抽屉');
  assert.equal(page.get('btn-install').textContent, '重新安装', '预填的已卸载 release 显示重新安装');
  assert.equal(writes.length, 1, '一次性 install 参数消费后改写地址');
  assert.match(writes[0], /^\/playbook\.html\?/);
  assert.match(writes[0], /release=old/);
  assert.equal(/[?&]install=1/.test(writes[0]), false, '刷新不再重放安装抽屉');
});

test('#1286 release: 当前版本标当前、安装时版本来自回执、升级入口预填 release 且已卸载不出现', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const detail = (uninstalled) => ({
    playbook: { name: 'project-chain', version: 2 },
    release: 'blue',
    valuesDigest: 'sha256:abc',
    installedAt: '2026-01-01T00:00:00Z',
    lastInstallId: 'ins_blue',
    params: { digest: 'sha256:abc', groups: 1 },
    objects: uninstalled ? { capabilities: [], sources: [] } : { capabilities: [{ name: 'blue-review', version: 1, digest: 'sha256:def' }], sources: [] },
    dependencies: [],
    groups: [{
      valuesDigest: 'sha256:abc',
      values: {},
      attempts: 1,
      installedAt: '2026-01-01T00:00:00Z',
      lastInstallId: 'ins_blue',
      objects: uninstalled ? { capabilities: [], sources: [] } : { capabilities: [{ name: 'blue-review', version: 1, digest: 'sha256:def' }], sources: [] },
      dependencies: [],
    }],
    ...(uninstalled ? { objectsGone: true, uninstalledAt: '2026-01-03T00:00:00Z', pinned: [] } : {}),
  });
  const receipt = {
    apiVersion: 'anotify/v1',
    kind: 'InstallReceipt',
    playbook: { name: 'project-chain', version: 1, filesDigest: 'sha256:pb1' },
    install: { id: 'ins_blue', at: '2026-01-01T00:00:00Z', dryRun: false, release: 'blue' },
    namespace: 'default',
    values: {},
    valuesDigest: 'sha256:abc',
    created: { capabilities: ['blue-review@1'], sources: [] },
    skipped: { capabilities: [], sources: [] },
    upgraded: [],
    unapplied: [],
    external: [],
    pending: [],
    notes: [],
    dependencies: [],
  };
  const make = async (uninstalled, failReceipt = false) => {
    const page = await b2Page('release', '?namespace=default&id=project-chain&release=blue', ({ A, sandbox }) => {
      sandbox.AnotifyI18n = zh();
      const original = A.api;
      A.api = async (url, opts) => {
        const target = String(url);
        if (target.includes('/releases/blue?include=uninstalled')) return JSON.parse(JSON.stringify(detail(uninstalled)));
        if (target.includes('/installs/ins_blue')) {
          if (failReceipt) throw Object.assign(new Error('receipt unavailable'), { status: 500 });
          return JSON.parse(JSON.stringify(receipt));
        }
        return original(url, opts);
      };
    });
    return page;
  };
  const page = await make(false);
  const factOf = (run, key) => b2Find(run.get('rd-summary'), node =>
    node && node.dataset && node.dataset.fact === key)[0];
  const installedText = run => factOf(run, 'installed-version').children[0].textContent;
  assert.match(b2Text(factOf(page, 'playbook')), /project-chain@v2/, '当前版本仍是 name@vN');
  assert.match(b2Text(factOf(page, 'playbook')), /当前/, '当前版本单独标「当前」');
  assert.match(installedText(page), /安装时版本 v1/, '安装时版本取自回执 playbook.version');
  assert.match(page.get('rd-identity').textContent, /当前/, '身份行标出当前版本');
  assert.match(page.get('rd-identity').textContent, /project-chain@v2/);
  const receiptVersion = b2Find(page.get('rd-receipt'), node =>
    node && node.dataset && node.dataset.receiptAxis === 'playbook')[0];
  assert.ok(receiptVersion, '回执视图渲染回执版本');
  assert.match(b2Text(receiptVersion), /project-chain@v1/, '回执版本显示 receipt.playbook.version');
  const upgrade = page.get('rd-upgrade');
  assert.equal(upgrade.hidden, false, '生效中实例显示升级入口');
  assert.equal(upgrade.href, 'playbook.html?namespace=default&id=project-chain&release=blue&install=1', '升级入口预填 release 并打开安装抽屉');

  const uninstalled = await make(true);
  assert.equal(uninstalled.get('rd-upgrade').hidden, true, '已卸载实例不显示升级入口');
  assert.match(installedText(uninstalled), /安装时版本 v1/, '已卸载详情仍显示安装时版本');

  const failed = await make(false, true);
  assert.equal(installedText(failed), '—', '回执读取失败时版本落回占位，不卡在加载态');
  assert.match(b2Text(failed.get('rd-receipt-state')), /receipt unavailable/, '回执读取失败显示错误与重试入口');
});

test('#1290 术语与导航一致性：orphans 四语言同名、docs 目录对齐章节、zh 无 wire 原词、ja 回执/体检/未适用统一', () => {
  const read = (lang) => parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'), lang).entries;
  const val = (entries, key) => entries.get(key)?.value ?? '';
  const orphans = {
    'zh-CN': { label: '阻塞任务', count: '通知：{n} 条新阻塞任务', quiet: '通知：没有新的阻塞任务', back: '返回阻塞任务' },
    en: { label: 'Blocked tasks', count: 'Notifications: {n} new blocked tasks', quiet: 'Notifications: no new blocked tasks', back: 'Back to blocked tasks' },
    es: { label: 'Tareas bloqueadas', count: 'Notificaciones: {n} tareas bloqueadas nuevas', quiet: 'Notificaciones: sin tareas bloqueadas nuevas', back: 'Volver a tareas bloqueadas' },
    ja: { label: '滞留タスク', count: '通知：新規の滞留タスク {n} 件', quiet: '通知：新しい滞留タスクはありません', back: '滞留タスクに戻る' },
  };
  const docsNode = {
    'zh-CN': 'anode：本机执行与配置',
    en: 'anode: local execution & configuration',
    es: 'anode: ejecución y configuración local',
    ja: 'anode: 本機実行と設定',
  };
  for (const lang of LANGS) {
    const entries = read(lang);
    assert.equal(val(entries, 'common.nav.orphans'), orphans[lang].label, lang + ': sidebar orphans label');
    assert.equal(val(entries, 'orphans.title'), orphans[lang].label, lang + ': orphans page title');
    assert.equal(val(entries, 'index.kpi.failed'), orphans[lang].label, lang + ': home failed KPI label');
    assert.equal(val(entries, 'common.nav.notification_count'), orphans[lang].count, lang + ': bell fresh label');
    assert.equal(val(entries, 'common.nav.notification_quiet'), orphans[lang].quiet, lang + ': bell quiet label');
    assert.equal(val(entries, 'task.back_orphans'), orphans[lang].back, lang + ': task back-to-orphans label');
    assert.equal(val(entries, 'docs.toc.node'), docsNode[lang], lang + ': docs TOC node entry');
    assert.equal(val(entries, 'docs.v4.node'), docsNode[lang], lang + ': docs node section title matches TOC');
  }
  const zh = read('zh-CN');
  const wireFree = [];
  for (const [key, entry] of zh) {
    const stripped = entry.value.replace(/\{[^}]*\}/g, '');
    if (/\b(?:pending|emit|capability_disabled|release)\b/i.test(stripped)) wireFree.push(key);
  }
  assert.deepEqual(wireFree, [], 'zh 界面文案不再混入协议原词 pending / emit / capability_disabled / release');
  assert.match(val(zh, 'caps.act.disable_body'), /目标能力已停用/);
  assert.match(val(zh, 'caps.delete.locked'), /安装/);
  assert.match(val(zh, 'pb.v4.installed_hint'), /未解析的引用/);

  const ja = read('ja');
  assert.match(val(ja, 'docs.design.playbooks'), /プレイブックページ/);
  assert.doesNotMatch(val(ja, 'docs.design.playbooks'), /プリセット（Playbook）/);
  const receiptKeys = [
    'pb.v4.last_install', 'pb.v4.last_install_open', 'pb.v4.actions_hint', 'pb.v4.instances_hint',
    'pb.v4.dry_receipt', 'pb.v4.receipt', 'pb.v4.rendered_hint', 'pb.v4.dry_hint', 'pb.v4.installed_hint',
    'pb.v4.atomic_conflict', 'pb.v4.release_conflict_owner', 'pb.v4.single_receipt', 'pb.v4.delete_confirm',
    'pb.v4.uninstall_confirm', 'pb.v4.version_installed', 'work.code_receipt', 'release.receipt', 'release.no_receipt',
  ];
  for (const key of receiptKeys) {
    const text = val(ja, key);
    assert.ok(text.includes('受領書'), 'ja ' + key + ' 回执统一用受領書: ' + text);
    assert.doesNotMatch(text, /記録|結果/, 'ja ' + key + ' 不再用記録/結果指代回执: ' + text);
  }
  for (const key of ['pb.v4.checkup', 'pb.v4.checkup_ok', 'pb.subtitle', 'pb.detail_subtitle', 'pb.rescanned', 'work.checkup_title', 'pb.v4.not_ready']) {
    assert.match(val(ja, key), /点検/, 'ja ' + key + ' 体检统一用点検');
  }
  assert.equal(val(ja, 'work.checkup_title'), '点検');
  assert.equal(val(ja, 'pb.v4.checkup_ok'), '点検合格');
  for (const key of ['pb.v4.unapplied_count', 'pb.v4.checkup_attention', 'pb.v4.unapplied', 'pb.v4.installed_hint']) {
    assert.match(val(ja, key), /未適用/, 'ja ' + key + ' 未生效统一用未適用');
    assert.doesNotMatch(val(ja, key), /未反映/, 'ja ' + key + ' 不再用未反映');
  }
  for (const [key, entry] of ja) {
    assert.doesNotMatch(entry.value, /プリセット（Playbook）|チェック合格|未反映/, 'ja ' + key + ' 残留旧译');
  }
});

test('#1290 active nav group auto-expands while remembered folds persist and toggles still write', async () => {
  for (const [active, expanded] of [['events', 'observe'], ['sources', 'resources'], ['keys', 'credentials']]) {
    const stored = 'observe,resources,credentials';
    const run = loadAnotify({ storage: { 'anotify-nav-groups': stored } });
    const doc = run.sandbox.document, ids = new Map(), timers = [];
    doc.createElement = tag => {
      const n = fakeNode(tag), set = n.setAttribute, listeners = new Map();
      n.setAttribute = (key, value) => {
        set(key, value);
        if (key === 'id') { n.id = String(value); ids.set(n.id, n); }
        if (key === 'class') n.className = String(value);
      };
      n.addEventListener = (type, fn) => listeners.set(type, fn);
      n.fire = (type, event) => listeners.get(type)?.call(n, event || { preventDefault() {}, stopPropagation() {} });
      n.replaceWith = () => {};
      const classes = () => new Set(n.className.split(/\s+/).filter(Boolean));
      n.classList = {
        contains: c => classes().has(c),
        add(...cs) { n.className = [...new Set([...classes(), ...cs])].join(' '); },
        remove(...cs) { n.className = [...classes()].filter(c => !cs.includes(c)).join(' '); },
        toggle(c, force) { const on = force ?? !classes().has(c); this[on ? 'add' : 'remove'](c); return on; },
      };
      n.append = (...children) => { for (const child of children) if (child != null) { n.children.push(child); if (typeof child === 'object') child.parentElement = n; } };
      n.appendChild = child => { n.append(child); return child; };
      return n;
    };
    doc.createElementNS = (_, tag) => doc.createElement(tag);
    doc.createDocumentFragment = () => doc.createElement('fragment');
    const main = doc.createElement('main'); main.setAttribute('id', 'page-main'); doc.body.append(main);
    doc.getElementById = id => ids.get(id) || null;
    run.sandbox.addEventListener = () => {};
    run.sandbox.removeEventListener = () => {};
    run.sandbox.IntersectionObserver = class { observe() {} disconnect() {} };
    run.sandbox.setInterval = fn => { const id = setInterval(fn, 100000); timers.push(id); return id; };
    try {
      run.A.mountLayout({ active });
      const nav = b2Find(ids.get('sidebar'), n => n.tagName === 'NAV')[0];
      assert.ok(nav, active + ': nav mounted');
      const groups = nav.children;
      const buttons = groups.map(g => g.children[0]);
      const expandedMap = Object.fromEntries(buttons.map(b => [b.getAttribute('data-nav-group'), b.getAttribute('aria-expanded')]));
      for (const key of ['observe', 'resources', 'credentials']) {
        assert.equal(expandedMap[key], key === expanded ? 'true' : 'false', active + ': group ' + key + ' expanded state');
      }
      const links = buttons.map((b, i) => groups[i].children.filter(n => n.tagName === 'A'));
      const activeLink = links.flat().find(a => a.classList.contains('active'));
      assert.ok(activeLink, active + ': active link exists');
      assert.equal(activeLink.classList.contains('hidden'), false, active + ': active link visible');
      assert.equal(activeLink.getAttribute('aria-current'), 'page');
      for (let i = 0; i < groups.length; i++) {
        const key = buttons[i].getAttribute('data-nav-group');
        for (const a of links[i]) assert.equal(a.classList.contains('hidden'), key !== expanded, active + ': link visibility in ' + key);
      }
      assert.equal(run.store.get('anotify-nav-groups'), stored, 'mount auto-expands active group without discarding remembered folds');
      const otherKey = ['observe', 'resources', 'credentials'].find(key => key !== expanded);
      const otherIndex = buttons.findIndex(b => b.getAttribute('data-nav-group') === otherKey);
      buttons[otherIndex].fire('click');
      assert.equal(buttons[otherIndex].getAttribute('aria-expanded'), 'true', 'click expands a folded group');
      for (const a of links[otherIndex]) assert.equal(a.classList.contains('hidden'), false);
      assert.equal(run.store.get('anotify-nav-groups'), ['observe', 'resources', 'credentials'].filter(k => k !== otherKey).join(','), 'toggle persists removing folded key');
      const expandedIndex = buttons.findIndex(b => b.getAttribute('data-nav-group') === expanded);
      buttons[expandedIndex].fire('click');
      assert.equal(buttons[expandedIndex].getAttribute('aria-expanded'), 'false', 'click collapses active group');
      for (const a of links[expandedIndex]) assert.equal(a.classList.contains('hidden'), true);
      assert.match(run.store.get('anotify-nav-groups'), new RegExp('(?:^|,)' + expanded + '(?:,|$)'), 'collapse persists folded key');
    } finally { for (const id of timers) clearInterval(id); }
  }
});

test('#1291 release: 多参数组按钮显示可读名并用 aria-pressed 标出选中态', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const group = (digest, attempts, installedAt, name) => ({
    valuesDigest: digest,
    values: {},
    attempts,
    installedAt,
    lastInstallId: 'ins_' + name,
    objects: { capabilities: [{ name: name + '-cap', version: 1, digest: 'sha256:' + name }], sources: [] },
    dependencies: [],
  });
  const detail = {
    playbook: { name: 'project-chain', version: 2 },
    release: 'multi',
    valuesDigest: 'sha256:1111111111111111',
    installedAt: '2026-01-02T00:00:00Z',
    lastInstallId: 'ins_second',
    params: { digest: 'sha256:1111111111111111', groups: 2 },
    objects: { capabilities: [], sources: [] },
    dependencies: [],
    groups: [
      group('sha256:1111111111111111', 2, '2026-01-01T00:00:00Z', 'first'),
      group('sha256:2222222222222222', 1, '2026-01-02T00:00:00Z', 'second'),
    ],
  };
  const receipt = {
    playbook: { name: 'project-chain', version: 2 },
    created: { capabilities: [], sources: [] },
    skipped: { capabilities: [], sources: [] },
    upgraded: [],
    dependencies: [],
  };
  const page = await b2Page('release', '?namespace=default&id=project-chain&release=multi', ({ A, sandbox }) => {
    sandbox.AnotifyI18n = zh();
    const original = A.api;
    A.api = async (url, opts) => {
      const target = String(url);
      if (target.includes('/releases/multi?include=uninstalled')) return JSON.parse(JSON.stringify(detail));
      if (target.includes('/installs/')) return JSON.parse(JSON.stringify(receipt));
      return original(url, opts);
    };
  });
  const host = page.get('rd-groups');
  assert.equal(host.hidden, false, '多参数组选择器必须显示');
  const buttons = b2Find(host, n => n.tagName === 'BUTTON');
  assert.equal(buttons.length, 2, '两组参数各一个按钮');
  assert.match(b2Text(buttons[0]), /第 1 套参数/, '组按钮可见文字给可读组名，不再只有摘要');
  assert.match(b2Text(buttons[0]), /安装 2 次/, '组按钮可见文字包含安装次数');
  assert.match(b2Text(buttons[1]), /第 2 套参数/);
  assert.match(b2Text(buttons[1]), /安装 1 次/);
  assert.match(b2Text(buttons[0]), /\d{4}-\d{2}-\d{2}/, '组按钮可见文字包含安装时间');
  for (const button of buttons) {
    assert.doesNotMatch(b2Text(button), /组|111111111111|222222222222/, '组按钮可见文字不露禁用词与裸摘要: ' + b2Text(button));
    assert.match(button.title, /1111111111111111|2222222222222222/, '完整摘要收在按钮提示里');
  }
  assert.equal(buttons[0].getAttribute('aria-pressed'), 'true', '当前组 aria-pressed=true');
  assert.equal(buttons[1].getAttribute('aria-pressed'), 'false', '非当前组 aria-pressed=false');
  assert.equal(b2Text(page.get('rd-summary')).includes('111111111111'), false, '摘要短号不直接露出');
  const copyBtn = root => b2Find(root, n => n.id === 'rd-copy-digest')[0];
  assert.equal(copyBtn(page.get('rd-summary')).title, 'sha256:1111111111111111', '初始完整摘要收在复制按钮提示里');
  await buttons[1].fire('click');
  await page.settle();
  const after = b2Find(page.get('rd-groups'), n => n.tagName === 'BUTTON');
  assert.equal(after[0].getAttribute('aria-pressed'), 'false', '切换后旧组 aria-pressed=false');
  assert.equal(after[1].getAttribute('aria-pressed'), 'true', '切换后新组 aria-pressed=true');
  assert.equal(b2Text(page.get('rd-summary')).includes('222222222222'), false, '切换后仍不露裸摘要');
  assert.equal(copyBtn(page.get('rd-summary')).title, 'sha256:2222222222222222', '切换后复制按钮跟随所选组的完整摘要');
});

test('#1295 release: 安装详情隐藏裸摘要与内部安装 ID，参数组/回执先给人话，恢复术语统一为安装记录', async () => {
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const group = (digest, attempts, installedAt, name) => ({
    valuesDigest: digest,
    values: {},
    attempts,
    installedAt,
    lastInstallId: 'ins_' + name + '_0123456789',
    objects: { capabilities: [{ name: name + '-cap', version: 1, digest: 'sha256:' + name + 'digest0123456789' }], sources: [] },
    dependencies: [],
  });
  const detail = {
    playbook: { name: 'project-chain', version: 2 },
    release: 'multi',
    valuesDigest: 'sha256:1111111111111111',
    installedAt: '2026-01-02T00:00:00Z',
    lastInstallId: 'ins_first_0123456789',
    params: { digest: 'sha256:1111111111111111', groups: 2 },
    objects: { capabilities: [], sources: [] },
    dependencies: [],
    groups: [
      group('sha256:1111111111111111', 2, '2026-01-01T00:00:00Z', 'first'),
      group('sha256:2222222222222222', 1, '2026-01-02T00:00:00Z', 'second'),
    ],
  };
  const receipt = {
    playbook: { name: 'project-chain', version: 1, filesDigest: 'sha256:feedface0123456789' },
    created: { capabilities: ['demo-review@2'], sources: [] },
    skipped: { capabilities: [], sources: ['demo-src'] },
    upgraded: [{ capability: 'demo-review', from: 1, to: 2, affects: { edges: 3, sources: 1 } }],
    dependencies: [],
  };
  const page = await b2Page('release', '?namespace=default&id=project-chain&release=multi', ({ A, sandbox }) => {
    sandbox.AnotifyI18n = dict;
    const original = A.api;
    A.api = async (url, opts) => {
      const target = String(url);
      if (target.includes('/releases/multi?include=uninstalled')) return JSON.parse(JSON.stringify(detail));
      if (target.includes('/installs/ins_first_0123456789')) return JSON.parse(JSON.stringify(receipt));
      return original(url, opts);
    };
  });
  const summaryText = b2Text(page.get('rd-summary'));
  assert.equal(/sha256:|111111111111|ins_/.test(summaryText), false, '摘要不露裸摘要或内部安装 ID: ' + summaryText);
  assert.match(summaryText, /内容指纹/);
  assert.equal(summaryText.includes('参数摘要'), false, '安装详情不再使用参数摘要: ' + summaryText);
  assert.equal(b2Find(page.get('rd-summary'), n => n.id === 'rd-copy-digest')[0].title, 'sha256:1111111111111111', '完整摘要收进复制按钮提示');
  assert.equal(b2Find(page.get('rd-summary'), n => n.id === 'rd-copy-install')[0].title, 'ins_first_0123456789', '内部安装 ID 收进复制按钮提示');
  assert.equal(b2Text(page.get('rd-objects')).includes('sha256:'), false, '对象行不露裸摘要');
  const versionBadge = b2Find(page.get('rd-objects'), n => n.title === 'sha256:firstdigest0123456789')[0];
  assert.ok(versionBadge, '能力摘要收进版本标记的提示');
  const receiptText = b2Text(page.get('rd-receipt'));
  assert.match(receiptText, /本次安装：新建 1 个对象 · 复用 1 个 · 升级 1 个/, '回执首屏先给人话结论');
  const upgradedBox = b2Find(page.get('rd-receipt'), n => n.dataset && n.dataset.receiptAxis === 'upgraded')[0];
  const directLines = (upgradedBox.children || []).filter(n => n.tagName === 'P').map(b2Text).join(' ');
  assert.match(directLines, /demo-review · v1 → v2/, '升级条目给人话升级路径');
  assert.doesNotMatch(directLines, /"capability"|"from"/, '升级细节不把原始 JSON 常驻卡片');
  const details = b2Find(upgradedBox, n => n.tagName === 'DETAILS')[0];
  assert.ok(details, '原始数据收进折叠区');
  assert.equal(b2Text(b2Find(details, n => n.tagName === 'SUMMARY')[0]).trim(), dict['release.receipt_details']);
  const pre = b2Find(details, n => n.tagName === 'PRE')[0];
  assert.ok(pre && b2Text(pre).includes('"capability": "demo-review"'), '折叠区保留原始 JSON');
  const versionBox = b2Find(page.get('rd-receipt'), n => n.dataset && n.dataset.receiptAxis === 'playbook')[0];
  assert.equal(b2Text(versionBox).includes('sha256:'), false, '回执版本行不露裸摘要');
  assert.equal(b2Find(versionBox, n => n.tagName === 'P')[0].title, 'sha256:feedface0123456789');
});

test('#1295 release 术语：四语言恢复文案统一为安装记录，中文不残留禁用词组', () => {
  const read = lang => parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'), lang).entries;
  const releaseValues = lang => [...read(lang)].filter(([key]) => key.startsWith('release.'));
  const zh = Object.fromEntries([...read('zh-CN')].map(([k, v]) => [k, v.value]));
  for (const key of ['restore', 'restore_confirm_title', 'restore_confirm_body', 'restore_confirm_note', 'restore_confirm_ok', 'undo_restored', 'restore_no_snapshot', 'restore_pinned_gone', 'restore_pin_missing_source', 'restore_conflict', 'as_no_snapshot', 'uninstalled_notice', 'objects_gone']) {
    assert.match(zh['release.' + key], /安装记录/, 'zh 恢复/快照文案统一为安装记录: ' + key);
  }
  assert.ok(zh['release.uninstalled_no_record'].includes('没有可恢复的安装记录'), 'zh 无记录卸载明说没有可恢复的安装记录');
  assert.ok(zh['release.restore'].startsWith('从安装记录恢复'), 'zh 恢复动作统一为从安装记录恢复');
  assert.equal(zh['release.receipt_summary'].includes('{created}') && zh['release.receipt_summary'].includes('{reused}') && zh['release.receipt_summary'].includes('{upgraded}'), true);
  for (const [key, entry] of releaseValues('zh-CN')) {
    assert.doesNotMatch(entry.value, /快照|组/, 'zh release 词条不残留快照/组: ' + key + ' = ' + entry.value);
  }
  const expected = {
    en: { snapshot: /snapshot/i, record: /installation record/i, restore: /^Restore from installation record/ },
    ja: { snapshot: /スナップショット/, record: /インストール記録/, restore: /^インストール記録から復元/ },
    es: { snapshot: /instantánea/i, record: /registro de instalación/i, restore: /^Restaurar desde el registro de instalación/ },
  };
  for (const [lang, rule] of Object.entries(expected)) {
    const values = Object.fromEntries([...read(lang)].map(([k, v]) => [k, v.value]));
    for (const key of ['restore', 'restore_confirm_title', 'restore_confirm_body', 'restore_confirm_note', 'restore_confirm_ok', 'undo_restored', 'restore_no_snapshot', 'restore_pinned_gone', 'restore_pin_missing_source', 'restore_conflict', 'as_no_snapshot', 'uninstalled_notice', 'objects_gone']) {
      assert.match(values['release.' + key], rule.record, lang + ' ' + key + ' 统一到安装记录');
    }
    assert.match(values['release.restore'], rule.restore, lang + ' 恢复动作统一从安装记录恢复');
    for (const [key, entry] of releaseValues(lang)) {
      assert.doesNotMatch(entry.value, rule.snapshot, lang + ' release 词条不残留快照词: ' + key + ' = ' + entry.value);
    }
    assert.ok(values['release.receipt_details'].length > 0 && values['release.uninstalled_no_record'].length > 0);
  }
});

test('#1295 release: 有安装记录时卸载给撤销条，没有记录时先确认并明说无法恢复', async () => {
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const makePage = async pinned => {
    let uninstalled = false;
    const apiCalls = [];
    const receipt = { playbook: { name: 'project-chain', version: 1 }, created: { capabilities: [], sources: [] }, skipped: { capabilities: [], sources: [] }, upgraded: [], dependencies: [] };
    const detailFor = () => {
      const objects = uninstalled ? { capabilities: [], sources: [] } : { capabilities: [{ name: 'rel-cap', version: 1, digest: 'sha256:cap' }], sources: [] };
      return {
        playbook: { name: 'project-chain', version: 1 },
        release: 'rel',
        valuesDigest: 'sha256:aaaaaaaaaaaaaaaa',
        installedAt: '2026-01-01T00:00:00Z',
        lastInstallId: 'ins_rel_1',
        params: { digest: 'sha256:aaaaaaaaaaaaaaaa', groups: 1 },
        objects,
        dependencies: [],
        groups: [{ valuesDigest: 'sha256:aaaaaaaaaaaaaaaa', values: {}, attempts: 1, installedAt: '2026-01-01T00:00:00Z', lastInstallId: 'ins_rel_1', objects, dependencies: [] }],
        ...(uninstalled ? { objectsGone: true, uninstalledAt: '2026-01-02T00:00:00Z' } : {}),
        pinned,
      };
    };
    const page = await b2Page('release', '?namespace=default&id=project-chain&release=rel', ({ A, sandbox }) => {
      sandbox.AnotifyI18n = dict;
      const original = A.api;
      A.api = async (url, opts = {}) => {
        const target = String(url);
        const method = (opts && opts.method) || 'GET';
        apiCalls.push({ url: target, method, body: opts && opts.body });
        if (target.includes('/releases/rel?include=uninstalled')) return JSON.parse(JSON.stringify(detailFor()));
        if (target.includes('/installs/ins_rel_1')) return JSON.parse(JSON.stringify(receipt));
        if (target.endsWith('/releases/rel') && method === 'DELETE') { uninstalled = true; return {}; }
        if (target.endsWith('/releases/rel/restore') && method === 'POST') { uninstalled = false; return {}; }
        return original(url, opts);
      };
    });
    return { page, apiCalls };
  };
  const restorable = await makePage([{ kind: 'capability', name: 'rel-cap', version: 1, digest: 'sha256:cap' }]);
  await restorable.page.get('rd-uninstall').fire('click');
  await restorable.page.settle();
  assert.equal(restorable.page.confirmCalls.length, 0, '有安装记录时卸载不先弹确认');
  assert.equal(restorable.page.get('rd-uninstall').hidden, true, '卸载后隐藏卸载按钮');
  const bar = b2Find(restorable.page.get('anotify-undo-host'), n => n && n.dataset && n.dataset.undoBar !== undefined)[0];
  assert.ok(bar, '有安装记录时卸载成功后给撤销条');
  assert.match(b2Text(bar), /已卸载「rel」/);
  const undo = b2Find(bar, n => n.dataset && n.dataset.undoAction !== undefined)[0];
  assert.ok(undo, '撤销条有撤销按钮');
  await undo.fire('click');
  await restorable.page.settle();
  const restoreCall = restorable.apiCalls.find(c => c.method === 'POST' && c.url.endsWith('/releases/rel/restore'));
  assert.ok(restoreCall, '点撤销调用恢复');
  assert.equal(JSON.parse(restoreCall.body).valuesDigest, 'sha256:aaaaaaaaaaaaaaaa', '撤销按原参数组恢复');
  assert.match(b2Text(restorable.page.get('anotify-toast-host')), /已从安装记录恢复「rel」/, '撤销成功提示统一为从安装记录恢复');
  assert.equal(restorable.page.get('rd-uninstall').hidden, false, '撤销后回到生效中，卸载按钮恢复可见');

  const plain = await makePage([]);
  await plain.page.get('rd-uninstall').fire('click');
  await plain.page.settle();
  assert.equal(plain.page.confirmCalls.length, 1, '没有安装记录时卸载前先确认');
  assert.match(plain.page.confirmCalls[0].body, /卸载安装「rel」/);
  assert.equal(plain.page.nodes.has('anotify-undo-host'), false, '不可恢复时不给空撤销条');
  assert.match(b2Text(plain.page.get('anotify-toast-host')), /没有可恢复的安装记录/, '不可恢复时卸载完成提示明说没有可恢复的安装记录');
  assert.match(plain.page.get('rd-identity').textContent, /已卸载/, '已卸载身份行标已卸载');
  assert.doesNotMatch(plain.page.get('rd-identity').textContent, /当前/, '已卸载身份行不再误标当前');
});

test('#1291 playbooks: 条件 chip 的可见文字写出状态，不只靠颜色和圆点', async () => {
  const zh = () => Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const dict = zh();
  const row = {
    apiVersion: 'anotify/v1',
    kind: 'Playbook',
    metadata: { name: 'ui-chip-probe', namespace: 'default', resourceVersion: '1', creationTimestamp: '2026-01-01T00:00:00Z' },
    spec: {},
    status: {
      ready: false,
      unapplied: [],
      total: 0,
      conditions: [
        { type: 'Implemented', status: 'True', reason: 'Valid', members: [] },
        { type: 'Deployed', status: 'False', reason: 'NotDeployed', members: [] },
      ],
      items: [],
      sources: {},
      lastInstallId: null,
    },
  };
  const page = await b2Page('playbooks', '?namespace=default', ({ A, sandbox }) => {
    sandbox.AnotifyI18n = dict;
    A.api = async () => ({ apiVersion: 'anotify/v1', kind: 'PlaybookList', items: [row] });
  });
  const card = b2Find(page.get('pb-grid'), n => n.tagName === 'ARTICLE')[0];
  assert.ok(card, '预案卡片必须渲染');
  const chips = b2Find(card, n => n && n.dataset && n.dataset.cond);
  assert.equal(chips.length, 2, '两条条件各一个 chip');
  const byCond = Object.fromEntries(chips.map(chip => [chip.dataset.cond, chip]));
  const okText = b2Text(byCond.Implemented);
  assert.ok(okText.includes(dict['caps.cond.Implemented']), 'chip 保留条件名: ' + okText);
  assert.ok(okText.includes(dict['code.cond_status.True']), 'True 状态有可见文字: ' + okText);
  const badText = b2Text(byCond.Deployed);
  assert.ok(badText.includes(dict['caps.cond.Deployed']), 'chip 保留条件名: ' + badText);
  assert.ok(badText.includes(dict['code.cond_status.False']), 'False 状态有可见文字: ' + badText);
  assert.notEqual(dict['code.cond_status.True'], dict['code.cond_status.False']);
  assert.ok(byCond.Deployed.getAttribute('title').includes(dict['code.cond_reason.NotDeployed']), '原因仍保留在 title');
  assert.ok(byCond.Deployed.getAttribute('aria-label').includes(dict['code.cond_reason.NotDeployed']), '原因仍保留在 aria-label');
});

test('#1291 抽屉面板保留顶部/底部安全区，窄屏模态遮罩也保留顶部安全区', () => {
  const playbookCss = pageStyleCss('web-src/pages/playbook.html');
  const pbPanel = cssRuleBodies(playbookCss, '.pb-drawer-panel')[0] || '';
  assert.match(pbPanel, /padding-top\s*:\s*env\(safe-area-inset-top\)/, '安装抽屉面板顶部让位状态栏');
  assert.match(pbPanel, /padding-bottom\s*:\s*env\(safe-area-inset-bottom\)/, '安装抽屉面板底部让位手势区');
  assert.match(pbPanel, /box-sizing\s*:\s*border-box/, '面板高度含安全区内距，不溢出视口');
  const releaseCss = pageStyleCss('web-src/pages/release.html');
  const rdPanel = cssRuleBodies(releaseCss, '.rd-drawer-panel')[0] || '';
  assert.match(rdPanel, /padding-top\s*:\s*env\(safe-area-inset-top\)/, 'YAML 抽屉面板顶部让位状态栏');
  assert.match(rdPanel, /padding-bottom\s*:\s*env\(safe-area-inset-bottom\)/, 'YAML 抽屉面板底部让位手势区');
  const uiCss = readFileSync(path.join(ROOT, 'web/ui.css'), 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
  const mobileBackdrop = cssRuleBodies(uiCss, '.modal-backdrop')
    .some(body => /padding-top\s*:\s*max\(8px,\s*env\(safe-area-inset-top\)\)/.test(body));
  assert.equal(mobileBackdrop, true, '窄屏 .modal-backdrop 顶部安全区不被 8px 覆盖');
});

test('#1292 deep link scope: task/trace/capability/source-detail/sources use the URL namespace without rewriting persisted scope', async () => {
  const persisted = JSON.stringify({ namespace: 'default' });
  const cases = [
    ['task', '?namespace=prod&id=tsk_mock_8', '/v1/namespaces/prod/tasks/tsk_mock_8'],
    ['trace', '?namespace=prod&traceUID=trace_mock_t2', '/v1/namespaces/prod/traces/trace_mock_t2'],
    ['capability', '?namespace=prod&name=report.send', '/v1/namespaces/prod/capabilities/report.send'],
    ['source-detail', '?namespace=prod&name=prod-hook', '/v1/namespaces/prod/sources/prod-hook'],
    ['sources', '?namespace=prod', '/v1/namespaces/prod/sources'],
  ];
  for (const [pageName, search, expected] of cases) {
    const page = await b2Page(pageName, search, () => {}, { storage: { 'anotify.scope': persisted } });
    assert.equal(page.A.scopeNamespace(), 'prod', pageName + ': effective page scope comes from the URL');
    assert.equal(page.A.readScope().namespace, 'prod', pageName + ': readScope reports the effective page scope');
    assert.equal(page.sandbox.localStorage.getItem('anotify.scope'), persisted, pageName + ': deep link leaves persisted global scope untouched');
    const urls = page.fetches.map(c => String(c.url));
    assert.ok(urls.some(u => u.startsWith(expected)), pageName + ': request binds the URL namespace: ' + JSON.stringify(urls));
    assert.equal(urls.some(u => u.includes('/namespaces/default/')), false, pageName + ': must not read persisted default');
  }
  const fresh = await b2Page('task', '?namespace=prod&id=tsk_mock_8');
  assert.equal(fresh.sandbox.localStorage.getItem('anotify.scope'), null, 'fresh session deep link also leaves global scope empty');
  assert.equal(fresh.A.scopeNamespace(), 'prod');
  fresh.A.saveScope({ namespace: 'default' });
  assert.equal(fresh.A.scopeNamespace(), 'default', 'an explicit scope write clears the page-local override');
  assert.equal(JSON.parse(fresh.sandbox.localStorage.getItem('anotify.scope')).namespace, 'default');
});

test('#1292 deep link scope: a page viewing another namespace shows a notice with a back-to-all entry', async () => {
  const persisted = JSON.stringify({ namespace: 'default' });
  const h = await layoutHarness({ search: '?namespace=prod', storage: { 'anotify.scope': persisted } });
  try {
    h.run.sandbox.URLSearchParams = URLSearchParams;
    h.run.sandbox.URL = URL;
    h.run.sandbox.location.href = 'https://anotify.test/capability.html?namespace=prod&name=report.send';
    h.run.A.mountLayout({ active: 'capabilities', title: '能力详情' });
    const notice = h.ids.get('scope-deep-link-notice');
    assert.ok(notice, 'deep link to another namespace renders a notice');
    const noticeText = b2Text(notice);
    assert.ok(noticeText.includes('prod'), 'notice names the page namespace: ' + noticeText);
    assert.ok(noticeText.includes('全站默认范围未改变'), 'notice says the global scope is unchanged: ' + noticeText);
    const all = h.ids.get('scope-deep-link-all');
    assert.ok(all, 'notice offers a back-to-all entry');
    assert.equal(all.getAttribute('href'), 'index.html?namespace=*');
    assert.equal(b2Text(all), '回到全部');
    assert.equal(h.ids.get('scope-crumb').textContent, '#prod');
    assert.equal(h.run.store.get('anotify.scope'), persisted, 'mounting the deep link must not rewrite stored scope');
    h.run.A.saveScope({ namespace: 'default' });
    assert.equal(h.run.A.scopeNamespace(), 'default');
  } finally { for (const id of h.timers) clearInterval(id); }
  const same = await layoutHarness({ search: '?namespace=default', storage: { 'anotify.scope': persisted } });
  try {
    same.run.sandbox.URLSearchParams = URLSearchParams;
    same.run.sandbox.URL = URL;
    same.run.A.mountLayout({ active: 'capabilities', title: '能力详情' });
    assert.equal(same.ids.get('scope-deep-link-notice'), undefined, 'matching namespace shows no deep-link notice');
  } finally { for (const id of same.timers) clearInterval(id); }
});

test('#1292 deep link scope: another tab switching the global scope does not rewrite a URL-pinned page', async () => {
  const h = await layoutHarness({ search: '?namespace=prod', storage: { 'anotify.scope': JSON.stringify({ namespace: 'default' }) } });
  try {
    const location = resumeLocation(h, '/task.html', '?namespace=prod&id=tsk_mock_8');
    h.run.A.mountLayout({ active: 'events' });
    h.run.store.set('anotify.scope', JSON.stringify({ namespace: 'staging' }));
    h.fire('storage', { key: 'anotify.scope', newValue: JSON.stringify({ namespace: 'staging' }) });
    assert.equal(location.reloaded, false, 'deep-link page keeps its URL scope');
    assert.equal(location.search, '?namespace=prod&id=tsk_mock_8');
    assert.equal(h.run.A.scopeNamespace(), 'prod');
  } finally { for (const id of h.timers) clearInterval(id); }
});

test('#1292 deep link scope: index ?namespace=prod keeps the stored global scope untouched', async () => {
  const persisted = JSON.stringify({ namespace: 'default' });
  const page = await b2Page('index', '?namespace=prod', () => {}, { storage: { 'anotify.scope': persisted } });
  for (let i = 0; i < 40; i++) await new Promise(setImmediate);
  assert.equal(page.A.scopeNamespace(), 'prod');
  assert.equal(page.A.readScope().namespace, 'prod');
  assert.equal(page.sandbox.localStorage.getItem('anotify.scope'), persisted, 'index deep link must not persist prod');
  const fresh = await b2Page('index', '?namespace=prod');
  for (let i = 0; i < 40; i++) await new Promise(setImmediate);
  assert.equal(fresh.A.scopeNamespace(), 'prod');
  assert.equal(fresh.sandbox.localStorage.getItem('anotify.scope'), null, 'fresh-session index deep link leaves storage empty');
});

test('#1292 deep link scope: sidebar load keeps page-local scope, unknown URL namespace does not fake-check a namespace, deployment pages hide the notice', async () => {
  const persisted = JSON.stringify({ namespace: 'default' });
  const index = await layoutHarness({ search: '?namespace=prod', storage: { 'anotify.scope': persisted } });
  try {
    index.run.sandbox.URL = URL;
    index.run.sandbox.URLSearchParams = URLSearchParams;
    index.run.sandbox.location.href = 'https://anotify.test/index.html?namespace=prod';
    index.run.A.mountLayout({ active: 'overview', title: '总览', scopeAll: true, scopeAllActive: false });
    const notice = index.ids.get('scope-deep-link-notice');
    assert.ok(notice, 'index deep link renders the page-local notice');
    assert.match(b2Text(notice), /prod/);
    assert.match(b2Text(notice), /全站默认范围未改变/);
    let prod = null;
    for (let i = 0; i < 80 && !prod; i++) {
      await new Promise(setImmediate);
      prod = b2Find(index.doc.getElementById('scope-switcher'), n => n.getAttribute && n.getAttribute('data-ns-id') === 'prod')[0] || null;
    }
    assert.ok(prod, 'sidebar namespace list loaded');
    assert.equal(prod.getAttribute('aria-checked'), 'true');
    assert.equal(index.run.store.get('anotify.scope'), persisted, 'sidebar list load must not write the URL scope');
  } finally { for (const id of index.timers) clearInterval(id); }

  const ghost = await layoutHarness({ search: '?namespace=ghost', storage: { 'anotify.scope': persisted } });
  try {
    ghost.run.sandbox.URL = URL;
    ghost.run.sandbox.URLSearchParams = URLSearchParams;
    ghost.run.sandbox.location.href = 'https://anotify.test/capabilities.html?namespace=ghost';
    ghost.run.A.mountLayout({ active: 'capabilities', title: '能力' });
    let known = null;
    for (let i = 0; i < 80 && !known; i++) {
      await new Promise(setImmediate);
      known = b2Find(ghost.doc.getElementById('scope-switcher'), n => n.getAttribute && n.getAttribute('data-ns-id') === 'default')[0] || null;
    }
    assert.ok(known, 'sidebar namespace list loaded');
    const switcher = ghost.doc.getElementById('scope-switcher');
    const checked = b2Find(switcher, n => n.getAttribute && n.getAttribute('role') === 'menuitemradio' && n.getAttribute('aria-checked') === 'true');
    assert.equal(checked.length, 0, 'unknown URL namespace does not fake-check an existing namespace');
    const trigger = b2Find(switcher, n => String(n.className || '').split(/\s+/).includes('scope-ns'))[0];
    assert.ok(trigger, 'switcher trigger rendered');
    assert.equal(b2Text(trigger), 'ghost', 'switcher trigger shows the URL namespace');
    assert.equal(ghost.ids.get('scope-crumb').textContent, '#ghost');
    assert.equal(ghost.run.store.get('anotify.scope'), persisted, 'unknown URL namespace is not written back or healed');
    assert.equal(ghost.run.location.reloaded, false, 'unknown URL namespace does not trigger a reload heal');
  } finally { for (const id of ghost.timers) clearInterval(id); }

  const deploy = await layoutHarness({ search: '?namespace=prod', storage: { 'anotify.scope': persisted } });
  try {
    deploy.run.sandbox.URL = URL;
    deploy.run.sandbox.URLSearchParams = URLSearchParams;
    deploy.run.sandbox.location.href = 'https://anotify.test/nodes.html?namespace=prod';
    deploy.run.A.mountLayout({ active: 'nodes', title: '节点', scopeLevel: 'deployment' });
    assert.equal(deploy.ids.get('scope-deep-link-notice'), undefined, 'deployment-wide page does not claim a page namespace switch');
    assert.equal(deploy.run.store.get('anotify.scope'), persisted);
  } finally { for (const id of deploy.timers) clearInterval(id); }
});

test('#1295 四语言预案页文案：去掉 release/values/组安装参数/快照，修正升级与次数文案', () => {
  const read = lang => parseLocale(readFileSync(path.join(ROOT, `web-src/locales/${lang}.yaml`), 'utf8'), lang).entries;
  const val = (entries, key) => entries.get(key)?.value ?? '';
  const keys = [
    'pb.v4.release', 'pb.v4.instances', 'pb.v4.release_hint', 'pb.v4.instances_hint', 'pb.v4.status_instances',
    'pb.v4.values', 'pb.v4.values_json', 'pb.v4.values_json_hint', 'pb.v4.values_object', 'pb.v4.json_selected',
    'pb.v4.install_upgrade_hint', 'pb.v4.install_reinstall_hint', 'pb.v4.group_count', 'pb.v4.release_group',
    'pb.v4.declared', 'pb.v4.actual', 'pb.v4.created', 'pb.v4.skipped', 'pb.v4.notes', 'pb.v4.restore_highlight',
    'pb.v4.unapplied_hint', 'pb.v4.restore_no_snapshot',
  ];
  const oldWords = /（release）|\(release\)|（values）|（declared）|（actual）|（created）|（skipped）|\(skipped\)|组安装参数|参数摘要|快照/;
  for (const lang of LANGS) {
    const entries = read(lang);
    for (const key of keys) {
      const text = val(entries, key);
      assert.ok(text, lang + ': ' + key + ' 必须有译文');
      assert.doesNotMatch(text, oldWords, lang + ' ' + key + ' 残留旧术语: ' + text);
      assert.doesNotMatch(text.replace(/\{[^}]*\}/g, ''), /\b(?:release|values)\b/i, lang + ' ' + key + ' 不该残留 wire 词: ' + text);
    }
  }
  const zh = read('zh-CN'), en = read('en'), ja = read('ja'), es = read('es');
  assert.equal(val(zh, 'pb.v4.instances'), '安装');
  assert.equal(val(zh, 'pb.v4.status_instances'), '{n} 份生效安装');
  assert.equal(val(zh, 'pb.v4.values'), '安装参数');
  assert.equal(val(zh, 'pb.v4.group_count'), '{n} 组参数');
  assert.equal(val(zh, 'pb.v4.declared'), '预案中声明');
  assert.equal(val(zh, 'pb.v4.actual'), '库中实际值');
  assert.match(val(zh, 'pb.v4.install_upgrade_hint'), /保留/);
  assert.doesNotMatch(val(zh, 'pb.v4.install_upgrade_hint'), /换成这一版/);
  assert.match(val(en, 'pb.v4.install_upgrade_hint'), /stay active|remain|kept/i);
  assert.doesNotMatch(val(en, 'pb.v4.install_upgrade_hint'), /replaces its values/i);
  assert.equal(val(ja, 'pb.v4.version_digest'), '内容フィンガープリント');
  assert.match(val(ja, 'pb.v4.install_upgrade_hint'), /残ります/);
  assert.match(val(es, 'pb.v4.install_upgrade_hint'), /se conservan/);
  assert.doesNotMatch(val(es, 'pb.v4.install_upgrade_hint'), /se reemplaza/);
});

test('#1295 playbook: 状态行显示最近安装时间不发内部 ID，实例行不裸露 hex 且次数文案准确', async () => {
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const page = await b2Page('playbook', '?namespace=default&id=project-chain', async run => {
    run.sandbox.AnotifyI18n = dict;
    await pbCreate(run.req);
    assert.equal((await pbAction(run.req, 'install', { project: 'a' })).status, 200);
    assert.equal((await pbAction(run.req, 'install', { project: 'b' })).status, 200);
  });
  const summary = page.get('pb-summary');
  const instancesFact = b2Find(summary, n => n && n.dataset && n.dataset.status === 'instances')[0];
  assert.ok(instancesFact, '状态行应有生效安装计数');
  assert.equal(b2Text(instancesFact).trim(), '1 份生效安装', '同一安装装两次只算一份生效安装');
  const last = b2Find(summary, n => n && n.id === 'pb-last-install')[0];
  assert.ok(last, '状态行应有最近安装入口');
  assert.doesNotMatch(b2FullText(last), /ins_/, '按钮文字不再显示内部安装 ID');
  assert.match(b2FullText(last), /最近安装/, '按钮文字给出最近安装时间');
  assert.equal(last.title, dict['pb.v4.last_install_open']);
  const list = page.get('pb-installs');
  const row = b2Find(list, n => n && n.getAttribute && n.getAttribute('data-release') === 'project-chain')[0];
  assert.ok(row, '生效安装行必须渲染');
  assert.doesNotMatch(b2Text(list), /ins_mock|sha256:[0-9a-f]{8,}|\b[0-9a-f]{12}\b/, '实例列表不显示内部 ID、完整或截短哈希');
  assert.match(b2Text(row), /2 组参数/, '同一安装多套参数合并一行并显示参数组数');
  const dig = b2Find(row, n => n && n.dataset && n.dataset.digest)[0];
  assert.ok(dig, '保留 data-digest 钩子');
  assert.match(dig.title, /^sha256:[0-9a-f]{64}$/, '完整摘要放在 hover title');
  assert.match(b2Text(dig), /组参数/, '可见文字是可读组数，不是摘要短号');
  page.get('pb-receipt').scrollIntoView = () => {};
  await last.fire('click'); await page.settle();
  assert.ok(page.calls.some(c => /\/installs\/ins_mock_\d+$/.test(String(c.url))), '点击最近安装入口仍读取对应回执');
  const receipt = page.get('pb-receipt');
  assert.equal(b2Find(receipt, n => n && n.dataset && n.dataset.receiptSummary !== undefined).length, 1, '回执首屏有一句结论');
  const versions = page.get('pb-versions');
  assert.doesNotMatch(b2Text(versions), /\b[0-9a-f]{12}\b/, '版本历史也不裸露短 hex');
  const digestLine = b2Find(versions, n => n && n.title && /^sha256:/.test(n.title))[0];
  assert.ok(digestLine, '版本历史把完整指纹放在 hover title');
  assert.equal(b2Text(digestLine).trim(), dict['pb.v4.version_digest'], '版本历史可见文字只留内容指纹标签');
});

test('#1295 playbook: 最近安装时间只取生效安装，已卸载历史更晚也不顶替状态行', async () => {
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const activeAt = '2026-01-01T00:00:00Z';
  const goneAt = '2026-02-01T00:00:00Z';
  let activeId = '';
  const page = await b2Page('playbook', '?namespace=default&id=project-chain', async run => {
    run.sandbox.AnotifyI18n = dict;
    await pbCreate(run.req);
    const installed = await pbAction(run.req, 'install', { project: 'a' });
    assert.equal(installed.status, 200);
    activeId = installed.body.install.id;
    const original = run.A.api;
    run.A.api = async (url, opts) => {
      const result = await original(url, opts);
      if (String(url).includes('/installs?include=uninstalled')) {
        result.total = 2;
        result.installs = [
          { release: 'project-chain', valuesDigest: 'sha256:active', firstAt: activeAt, lastAt: activeAt, attempts: 1, lastInstallId: activeId, capabilities: [], sources: [] },
          { release: 'project-chain-gone', valuesDigest: 'sha256:gone', firstAt: goneAt, lastAt: goneAt, attempts: 1, lastInstallId: 'ins_mock_gone', capabilities: [], sources: [], uninstalledAt: goneAt },
        ];
      }
      return result;
    };
  });
  const activeRow = b2Find(page.get('pb-installs'), n => n && n.getAttribute && n.getAttribute('data-release') === 'project-chain')[0];
  assert.ok(activeRow, '生效安装行必须渲染');
  const last = b2Find(page.get('pb-summary'), n => n && n.id === 'pb-last-install')[0];
  assert.ok(last, '状态行最近安装入口存在');
  const lastTime = b2Find(last, n => n && n.tagName === 'TIME')[0];
  const rowTime = b2Find(activeRow, n => n && n.tagName === 'TIME')[0];
  assert.ok(lastTime && rowTime, '状态行与生效行都渲染时间');
  assert.equal(lastTime.getAttribute('datetime'), activeAt, '状态行取生效安装的最近安装时间');
  assert.equal(rowTime.getAttribute('datetime'), activeAt, '生效行显示同一个时间');
  assert.notEqual(lastTime.getAttribute('datetime'), goneAt, '已卸载历史的时间不顶替状态行');
  page.get('pb-receipt').scrollIntoView = () => {};
  await last.fire('click'); await page.settle();
  assert.ok(page.calls.some(c => String(c.url).endsWith('/installs/' + activeId)), '点击状态行仍打开生效安装的回执');
});

test('#1295 playbook: 回执与未生效差异首屏给人话结论，原始 JSON 默认折叠', async () => {
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const page = await b2Page('playbook', '?namespace=default&id=project-chain', async run => {
    run.sandbox.AnotifyI18n = dict;
    const pb = await pbCreate(run.req);
    assert.equal((await pbAction(run.req, 'install', { project: 'a' })).status, 200);
    const edit = pbRawEdit(playbookFiles(), d => {
      d['capabilities/review.yaml'].spec.next = ['notify'];
      d['sources/on-push.yaml'].spec.targets[0].params.env = 'different';
    });
    assert.equal((await pbReplace(run.req, pb, edit)).status, 200);
    const second = await pbAction(run.req, 'install', { project: 'a' });
    assert.deepEqual(second.body.unapplied.map(u => u.reason), ['routing_unapplied', 'targets_unapplied']);
    const original = run.A.api;
    run.A.api = async (url, opts) => {
      const result = await original(url, opts);
      if (/\/installs\/ins_mock_\d+$/.test(String(url))) {
        result.upgraded = [{ capability: 'a-review', from: 1, to: 2, affects: { edges: 1, sources: 1 } }];
        result.external = [{ kind: 'capability', name: 'outside' }];
        result.pending = [{ kind: 'source', ref: 'next-source' }];
        result.notes = result.notes.concat([{ code: 'demo_note', message: 'note' }]);
      }
      return result;
    };
  });
  const unapplied = page.get('pb-unapplied');
  const items = b2Find(unapplied, n => n && n.dataset && n.dataset.unapplied);
  assert.equal(items.length, 2, '两条未生效差异各渲染一行');
  const details = b2Find(unapplied, n => n && n.tagName === 'DETAILS');
  assert.equal(details.length, 2, '每条差异的声明/实际 JSON 各有一个折叠详情');
  assert.ok(details.every(d => !d.open), '未生效差异的原始 JSON 默认折叠');
  for (const d of details) {
    const sum = b2Find(d, n => n && n.tagName === 'SUMMARY')[0];
    assert.ok(sum, '折叠块有摘要行');
    assert.match(b2Text(sum), /预案中声明 \/ 库中实际值/, '折叠标题显示声明/实际两个标签');
    assert.equal(b2Find(d, n => n && n.tagName === 'PRE').length, 2, '展开后有声明与实际两块 JSON');
  }
  const unappliedText = b2FullText(unapplied);
  assert.match(unappliedText, /未生效的差异 — 未就绪/, '首屏仍有未就绪结论');
  assert.match(unappliedText, /声明的新下游未生效/, '路由差异给人话说明');
  assert.match(unappliedText, /声明的目标与参数未生效/, '目标差异给人话说明');
  assert.equal(unappliedText.includes('routing_unapplied'), false, '首屏不露出 wire 原因码');
  assert.equal(b2Find(unapplied, n => n && n.tagName === 'A' && /source-detail\.html/.test(String(n.href || ''))).length, 1, '源链接仍可见');
  const pbItems = page.get('pb-items');
  const itemDetails = b2Find(pbItems, n => n && n.tagName === 'DETAILS');
  assert.ok(itemDetails.length >= 2, 'items targets 与整体 sources 都收进折叠详情');
  assert.ok(itemDetails.every(d => !d.open), 'items targets 与 sources 默认折叠');
  assert.ok(itemDetails.every(d => {
    const summary = b2Find(d, n => n && n.tagName === 'SUMMARY')[0];
    return summary && b2Text(summary).trim() === dict['pb.v4.developer_details'];
  }), '折叠标题统一是详情（原始数据）');
  const sourceItem = b2Find(pbItems, n => n && n.dataset && n.dataset.kind === 'source')[0];
  const targetsDetail = b2Find(sourceItem, n => n && n.tagName === 'DETAILS')[0];
  assert.ok(targetsDetail && !targetsDetail.open, '源项 targets 默认折叠');
  assert.match(b2FullText(targetsDetail), /"a-review"/, '源项折叠里保留 targets');
  assert.ok(itemDetails.some(d => /"total"/.test(b2FullText(d))), '整体 sources 摘要保留在折叠里');

  const last = b2Find(page.get('pb-summary'), n => n && n.id === 'pb-last-install')[0];
  page.get('pb-receipt').scrollIntoView = () => {};
  await last.fire('click'); await page.settle();
  const receipt = page.get('pb-receipt');
  const summaryLine = b2Find(receipt, n => n && n.dataset && n.dataset.receiptSummary !== undefined)[0];
  assert.ok(summaryLine, '回执首屏有结论行');
  assert.equal(b2Text(summaryLine).trim(), '新增 0 · 复用 3 · 升级 1', '结论行给出新增/复用/升级计数');
  const dev = b2Find(receipt, n => n && n.dataset && n.dataset.receiptDeveloper !== undefined)[0];
  assert.ok(dev && dev.tagName === 'DETAILS' && !dev.open, '身份与 values 原始回执收进默认折叠的详情');
  assert.ok(b2Find(dev, n => n && n.tagName === 'PRE').some(pre => b2FullText(pre).includes('sha256:')), '折叠里仍保留完整原始回执');
  for (const axis of ['upgraded', 'external', 'pending', 'notes']) {
    const sec = b2Find(receipt, n => n && n.dataset && n.dataset.receiptAxis === axis)[0];
    assert.ok(sec && sec.tagName === 'DETAILS' && !sec.open, axis + ' 原始 JSON 默认折叠');
    const sum = b2Find(sec, n => n && n.tagName === 'SUMMARY')[0];
    assert.match(b2Text(sum), /· \d+/, axis + ' 折叠标题标出条数');
  }
  for (const axis of ['created', 'skipped']) {
    const sec = b2Find(receipt, n => n && n.dataset && n.dataset.receiptAxis === axis)[0];
    assert.equal(sec.tagName, 'DIV', axis + ' 对象清单仍直接可见');
  }
  const links = b2Find(receipt, n => n && n.tagName === 'A' && n.href);
  assert.match(String(links.at(-1).href), /capabilities\.html/, '人工部署入口仍是回执里最后一个链接');
});

test('#1295 playbook: 整行卸载与详情页一致，有安装记录给撤销条、没有就明说', async () => {
  const dict = Object.fromEntries(
    [...parseLocale(readFileSync(path.join(ROOT, 'web-src/locales/zh-CN.yaml'), 'utf8'), 'zh-CN').entries]
      .map(([k, v]) => [k, v.value]),
  );
  const make = async (detail, restoreFailure, options = {}) => {
    const log = { undo: [], toast: [], restores: [], deletes: 0, errorBars: [] };
    const page = await b2Page('playbook', '?namespace=default&id=project-chain', async run => {
      run.sandbox.AnotifyI18n = dict;
      await pbCreate(run.req);
      assert.equal((await pbAction(run.req, 'install', { project: 'a' })).status, 200);
      const original = run.A.api;
      let deleted = false;
      run.A.api = async (url, opts) => {
        const target = String(url);
        if (target.includes('/releases/project-chain?include=uninstalled')) {
          if (options.detailFailure) throw Object.assign(new Error('release detail unavailable'), { status: 503, reason: 'unavailable' });
          return JSON.parse(JSON.stringify(detail));
        }
        if (target.includes('/releases/project-chain/restore')) {
          log.restores.push(JSON.parse(opts.body));
          if (restoreFailure) throw Object.assign(new Error('no snapshot'), { status: 409, reason: restoreFailure });
          return { kind: 'InstallReceipt' };
        }
        if (target.includes('/releases/project-chain') && opts && opts.method === 'DELETE') {
          log.deletes += 1;
          if (options.deleteGate) await options.deleteGate;
          deleted = true;
          return { release: 'project-chain', removed: { capabilities: [], sources: [] }, kept: [] };
        }
        const result = await original(url, opts);
        if (deleted && target.includes('/installs?include=uninstalled')) {
          result.installs = result.installs.map(group => Object.assign({}, group, { uninstalledAt: '2026-01-02T00:00:00Z' }));
        }
        return result;
      };
      run.A.toast = (msg, kind) => log.toast.push({ msg, kind: kind || 'ok' });
      run.A.undoBar = opts => { log.undo.push(opts); return { close() {}, undo() {} }; };
      run.A.errorBar = value => { log.errorBars.push(value); };
    });
    return { page, log };
  };
  const rowButton = page => {
    const row = b2Find(page.get('pb-installs'), n => n && n.getAttribute && n.getAttribute('data-release') === 'project-chain')[0];
    return b2Find(row, n => n && n.getAttribute && n.getAttribute('data-release-uninstall') === 'project-chain')[0];
  };

  const withPins = await make({ valuesDigest: 'sha256:abc', pinned: [{ kind: 'capability', name: 'a-review', version: 1 }] });
  const button = rowButton(withPins.page);
  assert.ok(button, '生效安装行有卸载按钮');
  await button.fire('click'); await withPins.page.settle();
  assert.equal(withPins.page.confirmCalls.length, 0, '有安装记录时点卸载直接进入撤销条');
  assert.equal(withPins.log.deletes, 1, '发出卸载请求');
  assert.equal(withPins.log.undo.length, 1, '有安装记录时出现撤销条');
  assert.equal(withPins.log.undo[0].message, '已卸载「project-chain」');
  await withPins.log.undo[0].onUndo(); await withPins.page.settle();
  assert.deepEqual(withPins.log.restores, [{ valuesDigest: 'sha256:abc' }], '撤销按主参数组恢复安装');
  assert.ok(withPins.log.toast.some(t => t.msg === '已从安装记录恢复「project-chain」'), '恢复成功给出提示');

  const noPins = await make({ valuesDigest: 'sha256:abc', pinned: [] });
  const nb = rowButton(noPins.page);
  await nb.fire('click'); await noPins.page.settle();
  assert.equal(noPins.page.confirmCalls.length, 1, '没有安装记录时仍先确认');
  assert.equal(noPins.log.undo.length, 0, '没有安装记录不出撤销条');
  assert.ok(noPins.log.toast.some(t => t.msg.includes('没有留下可恢复的安装记录')), '没有安装记录时明说无记录');
  assert.equal(nb.disabled, false, '卸载后的按钮状态恢复');

  const failed = await make({ valuesDigest: 'sha256:abc', pinned: [{ kind: 'capability', name: 'a-review', version: 1 }] }, 'no_snapshot');
  const fb = rowButton(failed.page);
  await fb.fire('click'); await failed.page.settle();
  await failed.log.undo[0].onUndo(); await failed.page.settle();
  assert.ok(failed.log.toast.some(t => t.kind === 'error' && t.msg.includes('这次安装没有留下可恢复的安装记录')), '恢复失败的稳定原因翻成可读文案');

  const detailDown = await make(null, null, { detailFailure: true });
  const db = rowButton(detailDown.page);
  await db.fire('click'); await detailDown.page.settle();
  assert.equal(detailDown.page.confirmCalls.length, 0, '详情读取失败不假装无记录进入确认');
  assert.equal(detailDown.log.deletes, 0, '详情读取失败不发卸载请求');
  assert.equal(detailDown.log.undo.length, 0, '详情读取失败不出撤销条');
  assert.equal(detailDown.log.toast.some(t => t.msg.includes('没有留下可恢复的安装记录')), false, '详情读取失败不能误报没有安装记录');
  assert.equal(detailDown.log.errorBars.length, 1, '详情读取失败给出错误条');
  assert.equal(db.disabled, false, '详情读取失败后按钮状态恢复');

  let releaseDelete;
  const deleteGate = new Promise(resolve => { releaseDelete = resolve; });
  const rapid = await make({ valuesDigest: 'sha256:abc', pinned: [{ kind: 'capability', name: 'a-review', version: 1 }] }, null, { deleteGate });
  const rapidButton = rowButton(rapid.page);
  const firstClick = rapidButton.fire('click');
  const secondClick = rapidButton.fire('click');
  assert.equal(rapidButton.disabled, true, '进入卸载即禁用按钮');
  await rapid.page.settle();
  assert.equal(rapid.log.deletes, 1, '快速双击只发一次卸载请求');
  releaseDelete();
  await Promise.all([firstClick, secondClick]);
  await rapid.page.settle();
  assert.equal(rapid.log.deletes, 1, '快速双击不重复 DELETE');
  assert.equal(rapid.log.undo.length, 1, '快速双击只叠一条撤销条');
  assert.equal(rapidButton.disabled, false, '卸载完成后按钮状态恢复');
});

