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
const plain = (value) => JSON.parse(JSON.stringify(value));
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
