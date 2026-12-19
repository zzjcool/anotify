/* #627：发送方预设写的就是 GitHub 接通的全部凭据（config.envelope / config.signature /
 * targets[].match.types）—— 写错名字投递仍 200，只是事件类型恒等于源名或签名头永远对不上。 */
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import vm from "node:vm";
import test from "node:test";
import assert from "node:assert/strict";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function loadEditor() {
	const src = readFileSync(path.join(ROOT, "web/source-editor.js"), "utf8");
	const sandbox = {
		window: {},
		document: {
			body: { append() {} },
			getElementById: () => null,
			querySelectorAll: () => [],
			createElement: () => ({ append() {}, setAttribute() {} }),
		},
		location: { origin: "https://hub.example.com" },
		console,
	};
	sandbox.window.Anotify = {
		t: (key) => key,
		readScope: () => ({ namespace: "" }),
	};
	vm.createContext(sandbox);
	vm.runInContext(src, sandbox);
	return sandbox.window.Anotify.sourceEditor.preset;
}

const preset = loadEditor();
const SOURCE_EDITOR_SRC = readFileSync(path.join(ROOT, "web/source-editor.js"), "utf8");
const PARTIALS_SRC = readFileSync(path.join(ROOT, "web/partials.js"), "utf8");
const plain = (value) => JSON.parse(JSON.stringify(value));

function makeEditorDom() {
	const VOID_TAGS = new Set(["input", "br", "hr", "img", "meta", "link", "area", "base", "col", "embed", "param", "source", "track", "wbr"]);
	let doc = null;
	const textNode = (text) => ({ nodeType: 3, textContent: text == null ? "" : String(text), parentElement: null });
	function parseCompound(part) {
		const compound = { tag: "", id: "", classes: [], attrs: [] };
		let i = 0;
		const tag = /^[a-zA-Z*][a-zA-Z0-9-]*/.exec(part);
		if (tag) {
			compound.tag = tag[0].toUpperCase();
			i = tag[0].length;
		}
		while (i < part.length) {
			const ch = part[i];
			if (ch === "#") {
				const m = /^#[A-Za-z0-9_-]+/.exec(part.slice(i));
				if (!m) {
					i += 1;
					continue;
				}
				compound.id = m[0].slice(1);
				i += m[0].length;
			} else if (ch === ".") {
				const m = /^\.[A-Za-z0-9_-]+/.exec(part.slice(i));
				if (!m) {
					i += 1;
					continue;
				}
				compound.classes.push(m[0].slice(1));
				i += m[0].length;
			} else if (ch === "[") {
				let j = i + 1;
				let quote = null;
				for (; j < part.length; j += 1) {
					const c = part[j];
					if (quote) {
						if (c === quote) quote = null;
					} else if (c === '"' || c === "'") quote = c;
					else if (c === "]") break;
				}
				const m = /^([A-Za-z_:][-A-Za-z0-9_:.]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\]]*)))?$/.exec(part.slice(i + 1, j));
				if (m) {
					const value = m[2] !== undefined ? m[2] : m[3] !== undefined ? m[3] : m[4];
					compound.attrs.push([m[1], value === undefined ? undefined : value]);
				}
				i = j + 1;
			} else i += 1;
		}
		return compound;
	}
	function matchesCompound(node, compound) {
		if (!node || node.nodeType !== 1) return false;
		if (compound.tag && compound.tag !== "*" && node.tagName !== compound.tag) return false;
		if (compound.id && node.id !== compound.id) return false;
		const classes = new Set(node.className.split(/\s+/).filter(Boolean));
		for (const name of compound.classes) if (!classes.has(name)) return false;
		for (const [name, value] of compound.attrs) {
			if (!node.hasAttribute(name)) return false;
			if (value !== undefined && node.getAttribute(name) !== value) return false;
		}
		return true;
	}
	function matchesChain(node, chain) {
		if (!matchesCompound(node, chain[chain.length - 1])) return false;
		let at = node.parentElement;
		for (let i = chain.length - 2; i >= 0; i -= 1) {
			while (at && (at.nodeType !== 1 || !matchesCompound(at, chain[i]))) at = at.parentElement;
			if (!at) return false;
			at = at.parentElement;
		}
		return true;
	}
	function descendants(root, out = []) {
		for (const child of root.children) {
			if (child.nodeType !== 1) continue;
			out.push(child);
			descendants(child, out);
		}
		return out;
	}
	function queryAll(root, selector) {
		const chains = String(selector).split(",").map((part) => part.trim().split(/\s+/).filter(Boolean).map(parseCompound)).filter((chain) => chain.length);
		return descendants(root).filter((node) => chains.some((chain) => matchesChain(node, chain)));
	}
	function parseInto(root, html) {
		const stack = [root];
		let i = 0;
		while (i < html.length) {
			const lt = html.indexOf("<", i);
			if (lt < 0) {
				stack[stack.length - 1].append(html.slice(i));
				break;
			}
			if (lt > i) stack[stack.length - 1].append(html.slice(i, lt));
			if (html.startsWith("<!--", lt)) {
				const end = html.indexOf("-->", lt + 4);
				i = end < 0 ? html.length : end + 3;
				continue;
			}
			let j = lt + 1;
			let quote = null;
			for (; j < html.length; j += 1) {
				const ch = html[j];
				if (quote) {
					if (ch === quote) quote = null;
				} else if (ch === '"' || ch === "'") quote = ch;
				else if (ch === ">") break;
			}
			const raw = html.slice(lt + 1, j);
			i = j + 1;
			if (raw.startsWith("/")) {
				const tag = raw.slice(1).trim().toLowerCase();
				for (let k = stack.length - 1; k > 0; k -= 1) {
					if (stack[k].tagName.toLowerCase() === tag) {
						stack.length = k;
						break;
					}
				}
				continue;
			}
			const selfClose = /\/\s*$/.test(raw);
			const body = selfClose ? raw.replace(/\/\s*$/, "") : raw;
			const m = /^\s*([a-zA-Z][a-zA-Z0-9-]*)/.exec(body);
			if (!m) continue;
			const tag = m[1].toLowerCase();
			const el = createNode(tag);
			const attrText = body.slice(m[0].length);
			const re = /([a-zA-Z_:][-a-zA-Z0-9_:.]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?/g;
			let am;
			while ((am = re.exec(attrText))) {
				const value = am[2] !== undefined ? am[2] : am[3] !== undefined ? am[3] : am[4] !== undefined ? am[4] : "";
				el.setAttribute(am[1], value);
			}
			stack[stack.length - 1].append(el);
			if (!selfClose && !VOID_TAGS.has(tag)) stack.push(el);
		}
	}
	function createNode(tag) {
		const attrs = new Map();
		const children = [];
		const listeners = new Map();
		let value = null;
		let checked = false;
		let disabled = false;
		let open = false;
		const node = {
			nodeType: 1,
			tagName: String(tag).toUpperCase(),
			parentElement: null,
			children,
			style: { setProperty() {}, removeProperty() {}, getPropertyValue: () => "" },
			dataset: {},
			isConnected: true,
			get id() {
				return attrs.get("id") || "";
			},
			set id(v) {
				attrs.set("id", String(v));
			},
			get className() {
				return attrs.get("class") || "";
			},
			set className(v) {
				attrs.set("class", String(v));
			},
			get classList() {
				const names = () => node.className.split(/\s+/).filter(Boolean);
				return {
					add: (...items) => {
						const set = new Set(names());
						for (const item of items) set.add(String(item));
						node.className = [...set].join(" ");
					},
					remove: (...items) => {
						const drop = new Set(items.map(String));
						node.className = names().filter((item) => !drop.has(item)).join(" ");
					},
					contains: (item) => names().includes(String(item)),
					toggle: (item, force) => {
						const want = force === undefined ? !names().includes(String(item)) : !!force;
						if (want) node.classList.add(item);
						else node.classList.remove(item);
						return want;
					},
				};
			},
			get value() {
				return value !== null ? value : attrs.get("value") || "";
			},
			set value(v) {
				value = v == null ? "" : String(v);
			},
			get checked() {
				return checked;
			},
			set checked(v) {
				checked = !!v;
			},
			get disabled() {
				return disabled;
			},
			set disabled(v) {
				disabled = !!v;
			},
			get open() {
				return open;
			},
			set open(v) {
				open = !!v;
			},
			get hidden() {
				return attrs.has("hidden");
			},
			set hidden(v) {
				if (v) attrs.set("hidden", "");
				else attrs.delete("hidden");
			},
			get type() {
				return attrs.get("type") || "";
			},
			set type(v) {
				attrs.set("type", String(v));
			},
			get textContent() {
				return children.map((child) => child.textContent || "").join("");
			},
			set textContent(v) {
				children.length = 0;
				if (v != null && String(v) !== "") children.push(textNode(v));
			},
			set innerHTML(html) {
				children.length = 0;
				parseInto(node, String(html));
			},
			get firstElementChild() {
				return children.find((child) => child.nodeType === 1) || null;
			},
			append(...items) {
				for (const item of items) {
					if (item == null) continue;
					const child = typeof item === "string" ? textNode(item) : item;
					child.parentElement = node;
					children.push(child);
				}
				return node;
			},
			appendChild(item) {
				node.append(item);
				return item;
			},
			prepend(...items) {
				for (const item of items.reverse()) {
					if (item == null) continue;
					const child = typeof item === "string" ? textNode(item) : item;
					child.parentElement = node;
					children.unshift(child);
				}
				return node;
			},
			replaceChildren(...items) {
				children.length = 0;
				node.append(...items);
			},
			remove() {
				const parent = node.parentElement;
				if (!parent) return;
				const at = parent.children.indexOf(node);
				if (at >= 0) parent.children.splice(at, 1);
				node.parentElement = null;
			},
			after(sibling) {
				const parent = node.parentElement;
				if (!parent || !sibling) return;
				const at = parent.children.indexOf(node);
				if (at < 0) return;
				if (sibling.nodeType === 1) sibling.parentElement = parent;
				parent.children.splice(at + 1, 0, sibling);
			},
			setAttribute(name, v) {
				attrs.set(String(name), String(v));
			},
			getAttribute(name) {
				return attrs.has(String(name)) ? attrs.get(String(name)) : null;
			},
			hasAttribute(name) {
				return attrs.has(String(name));
			},
			removeAttribute(name) {
				attrs.delete(String(name));
			},
			addEventListener(type, fn) {
				if (!listeners.has(type)) listeners.set(type, []);
				listeners.get(type).push(fn);
			},
			removeEventListener(type, fn) {
				const list = listeners.get(type) || [];
				const at = list.indexOf(fn);
				if (at >= 0) list.splice(at, 1);
			},
			dispatchEvent(event) {
				const type = event && event.type;
				if (type && typeof node["on" + type] === "function") node["on" + type](event);
				for (const fn of listeners.get(type) || []) fn(event);
				return true;
			},
			contains(other) {
				for (let at = other; at; at = at.parentElement) if (at === node) return true;
				return false;
			},
			closest(selector) {
				const chains = String(selector).split(",").map((part) => part.trim().split(/\s+/).filter(Boolean).map(parseCompound));
				for (let at = node; at; at = at.parentElement) {
					if (at.nodeType === 1 && chains.some((chain) => matchesChain(at, chain))) return at;
				}
				return null;
			},
			querySelector(selector) {
				return queryAll(node, selector)[0] || null;
			},
			querySelectorAll(selector) {
				return queryAll(node, selector);
			},
			focus() {
				if (doc) doc.activeElement = node;
			},
			blur() {},
			scrollIntoView() {},
			click() {
				if (typeof node.onclick === "function") node.onclick();
			},
			getBoundingClientRect: () => ({ top: 0, left: 0, right: 0, bottom: 0, width: 0, height: 0 }),
		};
		return node;
	}
	doc = {
		documentElement: createNode("html"),
		head: createNode("head"),
		body: createNode("body"),
		activeElement: null,
		createElement: (tag) => createNode(tag),
		createElementNS: (_ns, tag) => createNode(tag),
		createTextNode: (text) => textNode(text),
		getElementById: (id) => queryAll(doc.body, "#" + String(id))[0] || null,
		querySelector: (selector) => queryAll(doc.body, selector)[0] || null,
		querySelectorAll: (selector) => queryAll(doc.body, selector),
		addEventListener() {},
		removeEventListener() {},
		dispatchEvent() {
			return true;
		},
		fonts: { ready: Promise.resolve() },
	};
	doc.documentElement.append(doc.head, doc.body);
	return doc;
}

const HARNESS_I18N = {
	"common.invalid_json": "不是合法 JSON：{msg}",
	"common.save_failed_fields": "保存失败：{n} 处需要修改",
	"common.preview_failed_fields": "试运行失败：{n} 处需要修改",
	"sources.v4.preview_failed_fields": "计划预览失败：{n} 处需要修改",
	"sources.v4.blank_credentials": "blank_credentials",
	"sources.v4.new_credentials_github": "new_credentials_github",
	"sources.v4.new_credentials_custom": "new_credentials_custom",
	"sources.v4.token_new_hint": "token_new_hint",
	"sources.v4.gh_secret_hint": "gh_secret_hint",
	"sources.v4.gh_secret_keep": "gh_secret_keep",
	"sources.v4.gh_secret_required": "gh_secret_required",
	"sources.v4.hmac": "hmac",
	"sources.v4.kept_config": "kept_config:{keys}",
	"sources.v4.kept_target": "kept_target:{keys}",
	"sources.v4.object_required": "object_required",
	"sources.v4.advanced_envelope": "advanced_envelope",
	"sources.v4.advanced_signature": "advanced_signature",
};
const GITHUB_SOURCE_ENVELOPE = {
	type: { header: "x-github-event", joinFrom: "$.action" },
	deliveryId: { header: "x-github-delivery" },
	payload: { whole: true },
};
const GITHUB_SOURCE_SIGNATURE = { scheme: "github-sha256" };

function loadEditorHarness() {
	const document = makeEditorDom();
	const store = new Map();
	const calls = [];
	const toasts = [];
	let apiHandler = null;
	const sandbox = {
		console,
		setTimeout,
		clearTimeout,
		setInterval,
		clearInterval,
		requestAnimationFrame: (fn) => setTimeout(fn, 0),
		cancelAnimationFrame: (id) => clearTimeout(id),
		AbortController,
		fetch: async () => {
			throw new Error("unit test does not hit real fetch");
		},
		localStorage: {
			getItem: (key) => (store.has(key) ? store.get(key) : null),
			setItem: (key, value) => store.set(key, String(value)),
			removeItem: (key) => store.delete(key),
			clear: () => store.clear(),
		},
		location: { origin: "https://hub.example.com", pathname: "/sources.html", search: "", hash: "" },
		navigator: { languages: ["zh-CN"], language: "zh-CN", clipboard: { writeText: async () => {} } },
		matchMedia: () => ({ matches: false, addEventListener() {}, removeEventListener() {} }),
		document,
		addEventListener() {},
		removeEventListener() {},
		dispatchEvent() {
			return true;
		},
		getComputedStyle: () => ({ getPropertyValue: () => "" }),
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
	const ctx = vm.createContext(sandbox);
	vm.runInContext("globalThis.window = globalThis; globalThis.self = globalThis;", ctx);
	sandbox.AnotifyI18n = HARNESS_I18N;
	vm.runInContext(PARTIALS_SRC, ctx, { filename: "web/partials.js" });
	const A = sandbox.Anotify;
	A.api = async (url, opts = {}) => {
		calls.push({ url: String(url), method: opts.method || "GET", body: opts.body });
		return apiHandler ? apiHandler(String(url), opts) : { items: [] };
	};
	A.openModal = (node) => {
		if (node && node.classList) node.classList.remove("hidden");
	};
	A.closeModal = (node) => {
		if (node && node.classList) node.classList.add("hidden");
	};
	A.guardDirty = () => ({ markClean() {}, requestClose() {}, isDirty: () => false, release() {} });
	A.toast = (message, level) => toasts.push({ message, level });
	A.copyText = () => {};
	A.auxFailNode = (err) => {
		const p = document.createElement("p");
		p.textContent = String(err && err.message ? err.message : err);
		return p;
	};
	A.truncatedNode = () => document.createElement("p");
	vm.runInContext(SOURCE_EDITOR_SRC, ctx, { filename: "web/source-editor.js" });
	return { A, document, sandbox, calls, toasts, setApi(fn) { apiHandler = fn; } };
}

function sourceResource(config, kind = "webhook") {
	return {
		apiVersion: "anotify/v1",
		kind: "Source",
		metadata: { name: "src-demo", namespace: "default", resourceVersion: "3", displayName: "Demo" },
		spec: { kind, enabled: true, config: JSON.parse(JSON.stringify(config)), targets: [] },
	};
}

async function openEditor(harness, resource) {
	await harness.A.sourceEditor.open({ resource, namespace: "default", caps: [] });
}

async function clickSave(harness) {
	await harness.document.getElementById("modal-save").onclick();
}
const KEPT_ENVELOPE = {
	type: { header: "x-github-event", joinFrom: "action" },
	deliveryId: { header: "x-github-delivery" },
	payload: { whole: true },
};
const write = (opts) =>
	preset.applyGithubPreset(JSON.parse(JSON.stringify(opts.config)), opts.targets || [], {
		rewrite: opts.rewrite,
		secretSet: opts.secretSet,
		types: opts.types || [],
		typesDirty: opts.typesDirty,
	});

test("#627 GitHub 预设写的就是 #513 契约里的三个键", () => {
	assert.deepEqual(plain(preset.envelope), {
		type: { header: "x-github-event", joinFrom: "$.action" },
		deliveryId: { header: "x-github-delivery" },
		payload: { whole: true },
	});
	assert.deepEqual(plain(preset.signature), { scheme: "github-sha256" });
	assert.deepEqual(plain(preset.defaultTypes), [
		"pull_request.opened",
		"pull_request.synchronize",
		"pull_request.reopened",
	]);
});

test("#627 编辑旧源时按已有 envelope/signature 反推发送方，推断不出按「其它」保留", () => {
	assert.equal(preset.senderOf({ signature: { scheme: "github-sha256" } }, true), "github");
	assert.equal(preset.senderOf({ envelope: { type: { header: "X-GitHub-Event" } } }, true), "github");
	assert.equal(
		preset.senderOf({ envelope: { type: { header: "x-custom-event" }, payload: { whole: true } } }, true),
		"custom",
		"认不出的信封必须落到「其它」，不能被当成 GitHub 覆盖掉",
	);
	assert.equal(preset.senderOf({}, true), "custom", "编辑老源时默认不得改写它的信封");
	assert.equal(preset.senderOf({}, false), "github", "新建源的主场景是 GitHub");
	assert.equal(preset.senderOf(null, false), "github");
});

test("#627 事件清单取所有 target 的 match.types 并集（去重、忽略不合法形状）", () => {
	const targets = [
		{ capability: "a", match: { types: ["pull_request.opened", "pull_request.closed"] } },
		{ capability: "b", match: { types: ["pull_request.closed"] } },
		{ capability: "c" },
		{ capability: "d", match: { types: "pull_request.opened" } },
	];
	assert.deepEqual(plain(preset.eventTypes(targets)), ["pull_request.opened", "pull_request.closed"]);
	assert.deepEqual(plain(preset.eventTypes(null)), []);
});

test("#627 rename-only 保存：envelope / signature / 每 target 的 match 都以存储为准，secret 省略即保留", () => {
	const config = {
		payload: { env: "prod" },
		envelope: KEPT_ENVELOPE,
		signature: { scheme: "github-sha256" },
	};
	const targets = [
		{ capability: "a", match: { types: ["pull_request.opened"] } },
		{ capability: "b", match: { types: ["pull_request.closed"] } },
	];
	const out = write({ config, targets, rewrite: false, secretSet: true, types: ["pull_request.opened"] });
	assert.deepEqual(plain(out.envelope), KEPT_ENVELOPE, "存储的 joinFrom 是 action：改写成 $.action 就与存储不逐字相等");
	assert.deepEqual(plain(out.signature), { scheme: "github-sha256" });
	assert.equal("secret" in out, false, "编辑时留空 = 省略该键，服务端 MergeConfig 保留已有 secret");
	assert.deepEqual(plain(targets), [
		{ capability: "a", match: { types: ["pull_request.opened"] } },
		{ capability: "b", match: { types: ["pull_request.closed"] } },
	], "勾选没动就不许把并集摊平到每个 target（静默扩大派发）");
});

test("#627 改勾选才重写事件清单，envelope / signature 仍不动", () => {
	const targets = [{ capability: "a", match: { types: ["pull_request.opened"] } }, { capability: "b" }];
	const out = write({
		config: { envelope: KEPT_ENVELOPE, signature: { scheme: "github-sha256" } },
		targets,
		rewrite: false,
		secretSet: true,
		types: ["pull_request.opened", "pull_request.closed"],
		typesDirty: true,
	});
	assert.deepEqual(plain(out.envelope), KEPT_ENVELOPE);
	assert.deepEqual(plain(targets[0].match), { types: ["pull_request.opened", "pull_request.closed"] });
	assert.deepEqual(plain(targets[1].match), { types: ["pull_request.opened", "pull_request.closed"] }, "显式改过勾选 = 用户要求统一");
});

test("#627 编辑 header-only 的旧源不补 signature：补上就把 X-Anotify-Signature 换成 X-Hub-Signature-256（全 401）", () => {
	const headerOnly = { type: { header: "x-github-event" } };
	const out = write({
		config: { envelope: headerOnly },
		rewrite: false,
		secretSet: true,
		types: ["pull_request"],
	});
	assert.deepEqual(plain(out.envelope), headerOnly, "不覆盖已有值，也不补 joinFrom（事件类型会从 pull_request 变成 pull_request.opened）");
	assert.equal("signature" in out, false);
});

test("#627 新建源写预设三元组；显式切到 GitHub 也按预设重写", () => {
	const created = write({ config: { secret: "s3cret" }, rewrite: true, secretSet: false, types: ["pull_request.opened"] });
	assert.deepEqual(plain(created.envelope), plain(preset.envelope));
	assert.deepEqual(plain(created.signature), { scheme: "github-sha256" });

	const switched = write({
		config: { envelope: { type: { header: "x-custom-event" } }, signature: { scheme: "hmac-sha256" } },
		targets: [{ capability: "a" }],
		rewrite: true,
		secretSet: true,
		types: ["pull_request.closed"],
	});
	assert.deepEqual(plain(switched.envelope), plain(preset.envelope), "用户显式选 GitHub = 要预设值");
	assert.deepEqual(plain(switched.signature), { scheme: "github-sha256" });
});

test("#627 没有 secret 又没有存过 secret 才报必填（新建 / 老源都能改）", () => {
	const require = { rewrite: true, secretSet: false, types: [] };
	assert.throws(() => write({ config: {}, ...require }), (err) => err.field === "f-secret" && /gh_secret_required$/.test(err.message));
	assert.doesNotThrow(() => write({ config: { secret: "s3cret" }, ...require }));
	assert.doesNotThrow(() => write({ config: {}, rewrite: false, secretSet: true, types: [] }), "存过 secret 的老源留空必须能保存");
	assert.throws(
		() => write({ config: {}, rewrite: false, secretSet: false, types: [] }),
		"输入框为空且没存过 secret：前端拦下比服务端 401 更早",
	);
});

test("#627 各 target 事件过滤是否一致由 typesDiffer 判定（UI 据此告警）", () => {
	assert.equal(preset.typesDiffer([{ match: { types: ["a"] } }, { match: { types: ["b"] } }]), true);
	assert.equal(preset.typesDiffer([{ match: { types: ["a"] } }, { match: { types: ["a"] } }]), false);
	assert.equal(preset.typesDiffer([{ capability: "x" }]), false);
	assert.equal(preset.typesDiffer([]), false);
	assert.equal(preset.typesDiffer(null), false);
});

test("#627 写回 match 时只覆盖 types，其它条件与无事件两种边界都保留原意", () => {
	const targets = [
		{ capability: "a", match: { types: ["old.type"], cel: "payload.repo == 'x'" }, outcomes: { ok: "done" } },
		{ capability: "b" },
	];
	preset.withMatchTypes(targets, ["pull_request.opened"]);
	assert.deepEqual(plain(targets[0].match), { types: ["pull_request.opened"], cel: "payload.repo == 'x'" });
	assert.deepEqual(plain(targets[0].outcomes), { ok: "done" });
	assert.deepEqual(plain(targets[1].match), { types: ["pull_request.opened"] });

	const cleared = [{ capability: "c", match: { types: ["pull_request.opened"] } }];
	preset.withMatchTypes(cleared, []);
	assert.equal(cleared[0].match, undefined, "取消全部事件 = 不按类型过滤，而不是留一个空 match");
});

test("#1297 发送方只暴露 GitHub / 自定义 HTTP 请求两种，原始 envelope/signature JSON 进高级区且按需显示", () => {
	const group = SOURCE_EDITOR_SRC.match(/<div id="f-sender"[\s\S]*?<\/div>/)[0];
	const radios = [...group.matchAll(/<input[^>]*type="radio"[^>]*>/g)].map((m) => m[0]);
	assert.equal(radios.length, 2, "普通 webhook 只暴露两种发送方");
	assert.match(radios[0], /id="f-sender-github"[^>]*value="github"/);
	assert.match(radios[1], /id="f-sender-envelope"[^>]*value="custom"/, "Anotify 包装体并入自定义 HTTP 请求，id 保持 e2e 契约");
	assert.doesNotMatch(group, /f-sender-custom|value="envelope"/, "第三选项（高级保留现有信封）必须删掉");
	assert.equal(preset.advancedVisible("custom", "custom", true), true, "已有自定义信封时显示可编辑高级区");
	assert.equal(preset.advancedVisible("custom", "custom", false), false, "没有自定义信封的源不渲染高级区那两行");
	assert.equal(preset.advancedVisible("github", "custom", true), false, "GitHub 发送方不显示信封/签名高级区");
	assert.equal(preset.advancedVisible("custom", "github", true), false, "从 GitHub 切到自定义时按默认信封重写，不显示旧值");
	assert.equal(preset.advancedVisible("custom", "github", false), false);
	assert.match(SOURCE_EDITOR_SRC, /classList\.toggle\("hidden",!advancedVisible\(sender,SENDER_AT_OPEN,ENVELOPE_AT_OPEN\)\)/, "高级区显隐必须走这个判据");
	assert.match(SOURCE_EDITOR_SRC, /ENVELOPE_AT_OPEN=!!\(m\?\.kind==="webhook"&&\(rawCfg\.envelope\|\|rawCfg\.signature\)\)/, "打开时从存储的原始 config 读回信封/签名");
	assert.doesNotMatch(SOURCE_EDITOR_SRC, /f-custom-raw/, "不再把 envelope/signature 原始 JSON 常驻摊在表单里");
	assert.match(SOURCE_EDITOR_SRC, /id="f-envelope-json"/);
	assert.match(SOURCE_EDITOR_SRC, /id="f-signature-json"/);
});

test("#1297 自定义 HTTP 请求的信封/签名真实写入：留空回落默认，编辑已有自定义值原样往返", () => {
	const withGithub = { payload: { a: 1 }, envelope: plain(preset.envelope), signature: plain(preset.signature) };
	const switched = preset.applyCustomEnvelope(withGithub, { keepStored: false });
	assert.equal("envelope" in switched, false, "切到自定义 HTTP 请求 = 回到 Anotify 默认信封");
	assert.equal("signature" in switched, false, "签名头也回默认");
	assert.deepEqual(plain(switched.payload), { a: 1 }, "其它配置不动");

	const stored = { type: { header: "x-custom-event" }, payload: { whole: true } };
	const storedSig = { scheme: "anotify-sha256" };
	const kept = preset.applyCustomEnvelope(
		{ envelope: plain(stored), signature: plain(storedSig) },
		{ keepStored: true, envelope: plain(stored), signature: plain(storedSig) },
	);
	assert.deepEqual(plain(kept.envelope), stored, "高级区没改就原样保存");
	assert.deepEqual(plain(kept.signature), storedSig);

	const edited = preset.applyCustomEnvelope(
		{ envelope: plain(stored), signature: plain(storedSig) },
		{ keepStored: true, envelope: { type: { pointer: "$.event" } }, signature: undefined },
	);
	assert.deepEqual(plain(edited.envelope), { type: { pointer: "$.event" } }, "高级区里的编辑必须真的写进去");
	assert.equal("signature" in edited, false, "清空 signature 就是省略该键");

	const cleared = preset.applyCustomEnvelope(
		{ envelope: plain(stored), signature: plain(storedSig) },
		{ keepStored: true, envelope: undefined, signature: undefined },
	);
	assert.equal("envelope" in cleared, false, "两个框都清空保存就回到默认信封");
	assert.equal("signature" in cleared, false);

	assert.match(SOURCE_EDITOR_SRC, /applyCustomEnvelope\(config,\{/, "写入路径必须调用这份判据");
	assert.match(SOURCE_EDITOR_SRC, /advancedJson\("f-envelope-json","advanced_envelope"\)/);
	assert.match(SOURCE_EDITOR_SRC, /advancedJson\("f-signature-json","advanced_signature"\)/);
});

test("#1297 新建按发送方说明凭据真实行为：token 留空自动生成、GitHub secret 必填、自定义可选", () => {
	const editingGithub = preset.credentialsHintKeys(true, "github", true);
	assert.equal(editingGithub.credentials, "blank_credentials");
	assert.deepEqual(plain(editingGithub.secret), ["gh_secret_hint", "gh_secret_keep"]);
	assert.equal(editingGithub.token, null);

	const editingGithubNoSecret = preset.credentialsHintKeys(true, "github", false);
	assert.deepEqual(plain(editingGithubNoSecret.secret), ["gh_secret_hint", "gh_secret_required"], "编辑没存过 secret 的 GitHub 源仍要说明必填");

	const newGithub = preset.credentialsHintKeys(false, "github", false);
	assert.equal(newGithub.credentials, "new_credentials_github");
	assert.ok(newGithub.secret.includes("gh_secret_required"), "新建 GitHub 源前置说明 secret 必填");
	assert.equal(newGithub.token, "token_new_hint");

	const newCustom = preset.credentialsHintKeys(false, "custom", false);
	assert.equal(newCustom.credentials, "new_credentials_custom");
	assert.deepEqual(plain(newCustom.secret), ["hmac"]);
	assert.equal(newCustom.token, "token_new_hint");

	const editingCustom = preset.credentialsHintKeys(true, "custom", true);
	assert.equal(editingCustom.credentials, "blank_credentials");
	assert.equal(editingCustom.token, null);

	assert.match(SOURCE_EDITOR_SRC, /id="f-cred-hint"/);
	assert.match(SOURCE_EDITOR_SRC, /id="f-token-hint"/);
	assert.match(SOURCE_EDITOR_SRC, /syncCredentialsHint\(sender\)/);
});

test("#1297 四语言补齐新文案并删掉「要改请用原始 YAML」的误导句", () => {
	for (const lang of ["zh-CN", "en", "ja", "es"]) {
		const yaml = readFileSync(path.join(ROOT, "web-src/locales", lang + ".yaml"), "utf8");
		const block = yaml.split("sources:\n  v4:\n")[1].split(/\n  [^ ]/)[0];
		for (const key of [
			"new_credentials_github",
			"new_credentials_custom",
			"token_new_hint",
			"advanced_title",
			"advanced_hint",
			"advanced_envelope",
			"advanced_signature",
		]) {
			assert.match(block, new RegExp("^    " + key + ":", "m"), lang + " 缺键 " + key);
		}
		assert.doesNotMatch(block, /^    sender_custom:/m, lang + " 不应保留第三个发送方选项键");
		const customHint = block.match(/^    sender_custom_hint:.*$/m);
		assert.ok(customHint, lang + " 要有自定义 HTTP 请求的说明");
		assert.doesNotMatch(customHint[0], /YAML|原始|生の|要改请用/i, lang + " 误导文案必须删掉");
	}
});

test("#1297 打开已有自定义信封源：发送方与高级区按 src.spec.config 回填，编辑与留空保存都真实写回", async () => {
	const stored = {
		envelope: { type: { header: "x-custom-event" }, payload: { whole: true } },
		signature: { scheme: "anotify-sha256" },
		payload: { a: 1 },
		secretSet: true,
		hookUrl: "/v1/hooks/t",
	};
	const h = loadEditorHarness();
	await openEditor(h, sourceResource(stored));
	const radios = h.document.getElementById("f-sender").querySelectorAll("input");
	assert.equal(radios.length, 2, "普通 webhook 只暴露两种发送方");
	assert.deepEqual(radios.map((input) => input.value), ["github", "custom"]);
	assert.equal(h.document.getElementById("f-sender-envelope").checked, true, "已有自定义信封回填为自定义 HTTP 请求");
	assert.equal(h.document.getElementById("f-envelope-advanced").classList.contains("hidden"), false);
	assert.equal(h.document.getElementById("f-envelope-details").open, false, "高级区默认收起");
	assert.equal(h.document.getElementById("f-envelope-json").value, JSON.stringify(stored.envelope, null, 2));
	assert.equal(h.document.getElementById("f-signature-json").value, JSON.stringify(stored.signature, null, 2));
	const keptBox = h.document.getElementById("f-kept");
	assert.equal(keptBox.classList.contains("hidden"), false, "表单不 own 的 payload 仍要被点名");
	assert.match(keptBox.textContent, /payload/);
	assert.doesNotMatch(keptBox.textContent, /envelope|signature/, "高级区已接管的 envelope/signature 不再列为另存");

	h.document.getElementById("f-envelope-json").value = JSON.stringify({ type: { pointer: "$.event" } }, null, 2);
	h.document.getElementById("f-signature-json").value = "";
	await clickSave(h);
	const editedPatches = h.calls.filter((call) => call.method === "PATCH");
	assert.equal(editedPatches.length, 1);
	const edited = JSON.parse(editedPatches[0].body);
	assert.deepEqual(plain(edited.spec.config.envelope), { type: { pointer: "$.event" } }, "高级区里的编辑必须写进 PATCH");
	assert.equal("signature" in edited.spec.config, false, "清空 signature 即省略该键");
	assert.deepEqual(plain(edited.spec.config.payload), { a: 1 }, "其它配置原样带走");

	const h2 = loadEditorHarness();
	await openEditor(h2, sourceResource(stored));
	h2.document.getElementById("f-envelope-json").value = "";
	h2.document.getElementById("f-signature-json").value = "";
	await clickSave(h2);
	const cleared = JSON.parse(h2.calls.filter((call) => call.method === "PATCH")[0].body);
	assert.equal("envelope" in cleared.spec.config, false, "两个框都留空保存回落默认信封");
	assert.equal("signature" in cleared.spec.config, false);

	const h3 = loadEditorHarness();
	await openEditor(h3, sourceResource(stored));
	await clickSave(h3);
	const kept = JSON.parse(h3.calls.filter((call) => call.method === "PATCH")[0].body);
	assert.deepEqual(plain(kept.spec.config.envelope), stored.envelope, "没动高级区原样往返");
	assert.deepEqual(plain(kept.spec.config.signature), stored.signature);
});

test("#1297 高级区 JSON 校验：非法 JSON / 非对象标红对应 textarea 并展开高级区，不发送保存请求", async () => {
	const stored = {
		envelope: { type: { header: "x-custom-event" } },
		signature: { scheme: "anotify-sha256" },
		secretSet: true,
		hookUrl: "/v1/hooks/t",
	};
	for (const [text, expected] of [
		["{oops", /不是合法 JSON/],
		["[1,2]", /object_required/],
	]) {
		const h = loadEditorHarness();
		await openEditor(h, sourceResource(stored));
		const env = h.document.getElementById("f-envelope-json");
		env.value = text;
		await clickSave(h);
		assert.equal(h.calls.filter((call) => call.method === "PATCH").length, 0, "本地校验失败不得发保存请求");
		assert.equal(h.document.getElementById("f-envelope-details").open, true, "出错字段在高级区里时必须自动展开");
		assert.equal(env.classList.contains("is-invalid"), true, "对应 textarea 必须标红");
		assert.equal(env.getAttribute("aria-invalid"), "true");
		const hint = h.document.getElementById("f-envelope-json-error");
		assert.equal(hint.classList.contains("hidden"), false);
		assert.match(hint.textContent, expected);
	}
});

test("#1297 编辑 GitHub 源在弹层内切到自定义 HTTP 请求：#f-kept 立刻改口，保存真的删除 envelope/signature", async () => {
	const stored = {
		envelope: GITHUB_SOURCE_ENVELOPE,
		signature: GITHUB_SOURCE_SIGNATURE,
		payload: { a: 1 },
		sample: { action: "opened" },
		secretSet: true,
		hookUrl: "/v1/hooks/t",
	};
	const h = loadEditorHarness();
	await openEditor(h, sourceResource(stored));
	const kept = h.document.getElementById("f-kept");
	assert.equal(kept.classList.contains("hidden"), false);
	assert.match(kept.textContent, /envelope/);
	assert.match(kept.textContent, /signature/);
	assert.match(kept.textContent, /payload/);
	assert.equal(h.document.getElementById("f-envelope-advanced").classList.contains("hidden"), true);

	h.document.getElementById("f-sender-github").checked = false;
	h.document.getElementById("f-sender-envelope").checked = true;
	h.document.getElementById("f-sender").dispatchEvent({ type: "change" });
	assert.doesNotMatch(kept.textContent, /envelope|signature/, "切到自定义会重写默认信封，不能再声称这两个键原样保留");
	assert.match(kept.textContent, /payload/);

	await clickSave(h);
	const patches = h.calls.filter((call) => call.method === "PATCH");
	assert.equal(patches.length, 1);
	const body = JSON.parse(patches[0].body);
	assert.equal("envelope" in body.spec.config, false);
	assert.equal("signature" in body.spec.config, false);
	assert.deepEqual(plain(body.spec.config.payload), { a: 1 });
});

test("#1297 服务端 envelope/signature 普通校验错误展开高级区并标红对应 textarea；带 spec. 前缀的 causes 同样命中", async () => {
	const stored = {
		envelope: { type: { header: "x-custom-event" } },
		signature: { scheme: "anotify-sha256" },
		secretSet: true,
		hookUrl: "/v1/hooks/t",
	};
	for (const [message, id, trigger] of [
		['config.envelope 不认字段 "items"（允许：deliveryId / payload / type）', "f-envelope-json", "dry"],
		['config.signature.scheme "weird" 不合法（可选：anotify-sha256 / github-sha256）', "f-signature-json", "save"],
	]) {
		const h = loadEditorHarness();
		h.setApi((url, opts) => {
			const method = opts.method || "GET";
			if ((trigger === "save" && method === "PATCH") || (trigger === "dry" && method === "POST" && url.endsWith("/sources/dry-run"))) {
				const err = new Error(message);
				err.status = 400;
				err.reason = "invalid_source_config";
				throw err;
			}
			return { items: [] };
		});
		await openEditor(h, sourceResource(stored));
		if (trigger === "dry") await h.document.getElementById("btn-dry").onclick();
		else await clickSave(h);
		assert.equal(h.document.getElementById("f-envelope-details").open, true, "服务端字段校验错误必须展开高级区");
		const input = h.document.getElementById(id);
		assert.equal(input.classList.contains("is-invalid"), true);
		assert.equal(input.getAttribute("aria-invalid"), "true");
		const hint = h.document.getElementById(id + "-error");
		assert.equal(hint.classList.contains("hidden"), false);
		assert.ok(hint.textContent.includes(message), "字段错误提示必须带服务端原文");
		assert.ok(h.document.getElementById("form-result").textContent.includes(message));
		assert.equal(h.toasts.length, 0, "字段级错误不叠加通用 toast");
	}
	const h = loadEditorHarness();
	h.setApi((url, opts) => {
		if ((opts.method || "GET") === "PATCH") {
			const err = new Error("invalid source config");
			err.status = 400;
			err.reason = "invalid_source_config";
			err.details = { causes: [{ field: "spec.config.envelope.type.header", reason: "value_invalid", message: "头部名不合法" }] };
			throw err;
		}
		return { items: [] };
	});
	await openEditor(h, sourceResource(stored));
	await clickSave(h);
	assert.equal(h.document.getElementById("f-envelope-details").open, true, "spec. 前缀的 cause 字段归一后必须命中控件并展开高级区");
	assert.equal(h.document.getElementById("f-envelope-json").classList.contains("is-invalid"), true);
	assert.equal(h.document.getElementById("f-envelope-json-error").textContent, "头部名不合法");
	assert.match(h.document.getElementById("form-result").textContent, /头部名不合法|保存失败/);
	assert.equal(h.toasts.length, 1);
	assert.equal(h.toasts[0].level, "error");
});

test("#1297 凭据提示按新建/编辑与发送方真实渲染", async () => {
	const fresh = loadEditorHarness();
	await openEditor(fresh, null);
	fresh.document.getElementById("f-kind").value = "webhook";
	fresh.document.getElementById("f-kind").dispatchEvent({ type: "change" });
	assert.equal(fresh.document.getElementById("f-cred-hint").textContent, "new_credentials_github");
	assert.equal(fresh.document.getElementById("f-secret-hint").textContent, "gh_secret_hint gh_secret_required");
	assert.equal(fresh.document.getElementById("f-token-hint").classList.contains("hidden"), false);
	assert.equal(fresh.document.getElementById("f-token-hint").textContent, "token_new_hint");
	fresh.document.getElementById("f-sender-github").checked = false;
	fresh.document.getElementById("f-sender-envelope").checked = true;
	fresh.document.getElementById("f-sender").dispatchEvent({ type: "change" });
	assert.equal(fresh.document.getElementById("f-cred-hint").textContent, "new_credentials_custom");
	assert.equal(fresh.document.getElementById("f-secret-hint").textContent, "hmac");
	assert.equal(fresh.document.getElementById("f-token-hint").classList.contains("hidden"), false);

	const withSecret = loadEditorHarness();
	await openEditor(withSecret, sourceResource({ envelope: GITHUB_SOURCE_ENVELOPE, signature: GITHUB_SOURCE_SIGNATURE, secretSet: true, hookUrl: "/v1/hooks/t" }));
	assert.equal(withSecret.document.getElementById("f-cred-hint").textContent, "blank_credentials");
	assert.equal(withSecret.document.getElementById("f-secret-hint").textContent, "gh_secret_hint gh_secret_keep");
	assert.equal(withSecret.document.getElementById("f-token-hint").classList.contains("hidden"), true);

	const noSecret = loadEditorHarness();
	await openEditor(noSecret, sourceResource({ envelope: GITHUB_SOURCE_ENVELOPE, signature: GITHUB_SOURCE_SIGNATURE, secretSet: false, hookUrl: "/v1/hooks/t" }));
	assert.equal(noSecret.document.getElementById("f-secret-hint").textContent, "gh_secret_hint gh_secret_required");
});

test("#1297 kept_config / kept_target 不再把只读 YAML 说成编辑出口", () => {
	for (const lang of ["zh-CN", "en", "ja", "es"]) {
		const yaml = readFileSync(path.join(ROOT, "web-src/locales", lang + ".yaml"), "utf8");
		const block = yaml.split("sources:\n  v4:\n")[1].split(/\n  [^ ]/)[0];
		for (const key of ["kept_config", "kept_target"]) {
			const line = block.match(new RegExp("^    " + key + ":.*$", "m"));
			assert.ok(line, lang + " 缺 " + key);
			assert.doesNotMatch(line[0], /YAML|原始|生の|要改请用/i, lang + " 的 " + key + " 不得把只读 YAML 当编辑出口");
		}
	}
});

test("#1387 新建非 GitHub 源保存后回调宿主 created 并关闭弹层", async () => {
	const h = loadEditorHarness();
	const saved = {
		apiVersion: "anotify/v1",
		kind: "Source",
		metadata: { name: "manual-new", namespace: "default", resourceVersion: "1" },
		spec: { kind: "manual", enabled: true, config: {}, targets: [] },
	};
	const seen = [];
	h.setApi((url, opts = {}) => {
		if ((opts.method || "GET") === "POST" && /\/sources$/.test(url)) return saved;
		return { items: [] };
	});
	await h.A.sourceEditor.open({
		resource: null,
		namespace: "default",
		caps: [],
		onSaved: (resource, meta) => seen.push({ resource, meta }),
	});
	h.document.getElementById("f-name").value = "manual-new";
	await clickSave(h);
	assert.equal(seen.length, 1);
	assert.equal(seen[0].resource, saved);
	assert.equal(seen[0].meta.created, true);
	assert.equal(seen[0].meta.done, false);
	assert.equal(h.document.getElementById("src-modal").classList.contains("hidden"), true);
	assert.equal(h.document.getElementById("src-done").classList.contains("hidden"), true);
});

test("#1387 新建 GitHub webhook 完成页保留步骤并接入立即运行与查看源", async () => {
	const h = loadEditorHarness();
	const saved = {
		apiVersion: "anotify/v1",
		kind: "Source",
		metadata: { name: "gh-new", namespace: "default", resourceVersion: "1" },
		spec: {
			kind: "webhook",
			enabled: true,
			config: { hookUrl: "/v1/hooks/tok", secretSet: true },
			targets: [],
		},
	};
	const seen = [];
	const runs = [];
	h.setApi((url, opts = {}) => {
		if ((opts.method || "GET") === "POST" && /\/sources$/.test(url)) return saved;
		return { items: [] };
	});
	await h.A.sourceEditor.open({
		resource: null,
		namespace: "default",
		caps: [],
		onSaved: (resource, meta) => seen.push({ resource, meta }),
		onRun: (resource) => runs.push(resource),
	});
	h.document.getElementById("f-kind").value = "webhook";
	h.document.getElementById("f-kind").dispatchEvent({ type: "change" });
	h.document.getElementById("f-name").value = "gh-new";
	h.document.getElementById("f-secret").value = "s3cret";
	await clickSave(h);
	assert.equal(seen.length, 1);
	assert.equal(seen[0].meta.created, true);
	assert.equal(seen[0].meta.done, true);
	assert.equal(h.document.getElementById("src-modal").classList.contains("hidden"), false);
	assert.equal(h.document.getElementById("src-done").classList.contains("hidden"), false);
	const steps = h.document.getElementById("src-done-steps").textContent;
	assert.match(steps, /\/v1\/hooks\/tok/);
	const view = h.document.getElementById("src-done-view");
	assert.equal(view.classList.contains("hidden"), false);
	assert.equal(view.getAttribute("href"), "source-detail.html?namespace=default&name=gh-new");
	const run = h.document.getElementById("src-done-run");
	assert.equal(run.classList.contains("hidden"), false);
	await run.onclick();
	assert.equal(h.document.getElementById("src-modal").classList.contains("hidden"), true);
	assert.equal(runs.length, 1);
	assert.equal(runs[0], saved);
});

test("#1387 没有运行回调时完成页隐藏立即运行，查看源仍可用", async () => {
	const h = loadEditorHarness();
	const saved = {
		apiVersion: "anotify/v1",
		kind: "Source",
		metadata: { name: "gh-norun", namespace: "default" },
		spec: { kind: "webhook", enabled: true, config: { hookUrl: "/v1/hooks/x", secretSet: true }, targets: [] },
	};
	h.setApi((url, opts = {}) => {
		if ((opts.method || "GET") === "POST" && /\/sources$/.test(url)) return saved;
		return { items: [] };
	});
	await h.A.sourceEditor.open({ resource: null, namespace: "default", caps: [] });
	h.document.getElementById("f-kind").value = "webhook";
	h.document.getElementById("f-kind").dispatchEvent({ type: "change" });
	h.document.getElementById("f-name").value = "gh-norun";
	h.document.getElementById("f-secret").value = "s3cret";
	await clickSave(h);
	assert.equal(h.document.getElementById("src-done").classList.contains("hidden"), false);
	assert.equal(h.document.getElementById("src-done-run").classList.contains("hidden"), true);
	assert.equal(h.document.getElementById("src-done-view").classList.contains("hidden"), false);
	assert.equal(
		h.document.getElementById("src-done-view").getAttribute("href"),
		"source-detail.html?namespace=default&name=gh-norun",
	);
	h.A.sourceEditor.close();
});

test("#1387 新建停用 GitHub webhook 源完成页隐藏立即运行，查看源仍可用", async () => {
	const h = loadEditorHarness();
	const saved = {
		apiVersion: "anotify/v1",
		kind: "Source",
		metadata: { name: "gh-disabled", namespace: "default" },
		spec: { kind: "webhook", enabled: false, config: { hookUrl: "/v1/hooks/x", secretSet: true }, targets: [] },
	};
	h.setApi((url, opts = {}) => {
		if ((opts.method || "GET") === "POST" && /\/sources$/.test(url)) return saved;
		return { items: [] };
	});
	await h.A.sourceEditor.open({ resource: null, namespace: "default", caps: [], onRun: () => { throw new Error("停用源不应可运行"); } });
	h.document.getElementById("f-kind").value = "webhook";
	h.document.getElementById("f-kind").dispatchEvent({ type: "change" });
	h.document.getElementById("f-name").value = "gh-disabled";
	h.document.getElementById("f-secret").value = "s3cret";
	await clickSave(h);
	assert.equal(h.document.getElementById("src-done").classList.contains("hidden"), false);
	assert.equal(h.document.getElementById("src-done-run").classList.contains("hidden"), true);
	assert.equal(h.document.getElementById("src-done-view").classList.contains("hidden"), false);
	assert.equal(
		h.document.getElementById("src-done-view").getAttribute("href"),
		"source-detail.html?namespace=default&name=gh-disabled",
	);
	h.A.sourceEditor.close();
});

test("#1387 编辑保存不带新建完成态，四语言补齐完成态文案", async () => {
	const h = loadEditorHarness();
	const seen = [];
	const stored = sourceResource({ payload: {}, secretSet: true, hookUrl: "/v1/hooks/t" }, "manual");
	const saved = JSON.parse(JSON.stringify(stored));
	delete saved.metadata.displayName;
	h.setApi((url, opts = {}) => {
		if ((opts.method || "GET") === "PATCH") return saved;
		return { items: [] };
	});
	await h.A.sourceEditor.open({
		resource: stored,
		namespace: "default",
		caps: [],
		onSaved: (resource, meta) => seen.push({ resource, meta }),
	});
	await clickSave(h);
	assert.equal(seen.length, 1);
	assert.equal(seen[0].meta.created, false);
	assert.equal(seen[0].meta.done, false);
	assert.equal(h.document.getElementById("src-modal").classList.contains("hidden"), true);
	for (const lang of ["zh-CN", "en", "ja", "es"]) {
		const yaml = readFileSync(path.join(ROOT, "web-src/locales", lang + ".yaml"), "utf8");
		const block = yaml.split("sources:\n  v4:\n")[1].split(/\n  [^ ]/)[0];
		for (const key of ["view", "saved_next_title"]) {
			const line = block.match(new RegExp("^    " + key + ":.*$", "m"));
			assert.ok(line, lang + " 缺键 " + key);
			assert.match(line[0], /[^\s:']/, lang + " 的 " + key + " 不能为空");
		}
		assert.match(block.match(/^    saved_next_title:.*$/m)[0], /\{name\}/, lang + " 的 saved_next_title 必须带 {name}");
	}
});
