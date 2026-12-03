/* #627：新建源弹层的「发送方」预设是纯函数，这里钉住它写出的键形状与反推口径。
 *
 * 为什么值得单独一份：GitHub 能不能接通只取决于这几个键（config.envelope /
 * config.signature / targets[].match.types），写错名字在 UI 上没有任何反馈 ——
 * 投递会是 200 但事件类型恒等于源名、或者签名头永远对不上（401 不留事件）。
 */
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

test("#627 写回 match 时只覆盖 types，其它条件与无事件两种边界都保留原意", () => {
	const targets = [
		{ capability: "a", match: { types: ["old.type"], cel: "payload.repo == 'x'" }, outcomes: { ok: "done" } },
		{ capability: "b" },
	];
	preset.withMatchTypes(targets, ["pull_request.opened"]);
	assert.deepEqual(plain(targets[0].match), { types: ["pull_request.opened"], cel: "payload.repo == 'x'" });
	assert.deepEqual(plain(targets[0].outcomes), { ok: "done" });
	assert.deepEqual(plain(targets[1].match), { types: ["pull_request.opened"] }, "每个 target 都拿到同一份事件清单");

	const cleared = [{ capability: "c", match: { types: ["pull_request.opened"] } }];
	preset.withMatchTypes(cleared, []);
	assert.equal(cleared[0].match, undefined, "取消全部事件 = 不按类型过滤，而不是留一个空 match");
});
