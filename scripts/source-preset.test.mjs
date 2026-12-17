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
