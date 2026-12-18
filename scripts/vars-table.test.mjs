#!/usr/bin/env node
/* Anotify · vars 表格纯逻辑单测（#476）
 *
 * 拦的事故类型：表格的「缺但被要求」判据写宽松（把「本层没有」当成「缺」）→ 用户被
 * 教去改一个改不动的东西；或者行聚合漏掉某一层（namespace / local）→ 页面显示的值与
 * `status.effectiveVars` 对不上。这两种静态检查（check-classes / check-i18n-keys）都
 * 看不见，只有把真实形状的数据喂进渲染逻辑才会失败。
 *
 * 判据（三层，缺一层就等于没查）：
 *   ① 行为：在 vm 里真实执行 web/vars-table.js，喂 `GET /v1/nodes/{name}?namespace=`
 *      的真实形状（effectiveVars {value,source} + machineVars/localVars/namespaceVars）
 *      与能力读面（spec.requires.values），断言行的 name/value/source/missing/usedBy。
 *   ② 变异自证：把 `missing` 判据改成恒 false 重新加载，① 的「缺但被要求」断言必须变红
 *      —— 否则绿可能只是断言写松了。
 *
 * 跑法：`node --test scripts/vars-table.test.mjs`（接线：`make test-frontend`）
 */
import { readFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';
import test from 'node:test';
import assert from 'node:assert/strict';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const MODULE_PATH = 'web/vars-table.js';
const MODULE_SRC = readFileSync(path.join(ROOT, MODULE_PATH), 'utf8');
const VIEW_MODULE_PATH = 'web/vars-view.js';
const VIEW_SRC = readFileSync(path.join(ROOT, VIEW_MODULE_PATH), 'utf8');

/** 把 vm 里造出来的对象/数组折回本 realm（跨 realm 的 deepStrictEqual 会因原型不同报错）。 */
const plain = (value) => JSON.parse(JSON.stringify(value));

/** 在独立 vm context 里执行模块源码，返回 window.AnotifyVars。 */
function load(src = MODULE_SRC) {
	const ctx = vm.createContext({ console, JSON, Object, Array, String, Number, RegExp });
	vm.runInContext("globalThis.window = globalThis;", ctx);
	vm.runInContext(src, ctx, { filename: MODULE_PATH });
	const api = ctx.window && ctx.window.AnotifyVars;
	assert.ok(api, 'vars-table.js 必须挂载 window.AnotifyVars');
	return api;
}

/* ------------------------------------------------------------------ *
 * 真实形状：GET /v1/nodes/anode-1?namespace=default 的 status 段
 * （internal/server/resource_node.go · nodeStatus + store.EffectiveVar）
 * 与 GET /v1/namespaces/default/capabilities 的 items[]。
 * ------------------------------------------------------------------ */
const NODE_STATUS = {
	// local > node > namespace：服务端逐键解析后的真相
	effectiveVars: {
		SOURCE_ROOT: { value: '/local-src', source: 'local' },
		NODE_ONLY: { value: 'node-default', source: 'node' },
		NS_ONLY: { value: 'namespace-default', source: 'namespace' },
	},
	localVars: { SOURCE_ROOT: '/local-src' },
	nodeVars: { NODE_ONLY: 'node-default' },
	machineVars: { SOURCE_ROOT: '/local-src', NODE_ONLY: 'node-default' },
	namespaceVars: { NS_ONLY: 'namespace-default' },
};

const CAPABILITIES = [
	{
		metadata: { name: 'build', version: 3 },
		spec: { requires: { values: ['vars.SOURCE_ROOT', 'vars.JAVA_HOME'] } },
	},
	{
		metadata: { name: 'test', version: 1 },
		spec: { requires: { values: ['vars.JAVA_HOME', 'vars.SOURCE_ROOT'] } },
	},
	// 没有 requires 的能力：不产生任何行
	{ metadata: { name: 'notify', version: 2 }, spec: { run: { entrypoint: 'run.sh' } } },
];

test('checkVarName：引用形状 + 服务端权威形状两层拦截', () => {
	const V = load();
	assert.equal(V.checkVarName('SOURCE_ROOT'), null);
	assert.equal(V.checkVarName('_PRIVATE'), 'server', '引用形状允许下划线开头，但服务端要求 A-Z 开头');
	assert.equal(V.checkVarName('A'), null);
	assert.equal(V.checkVarName('1FOO'), 'shape', '数字开头 → 引用形状就不符');
	assert.equal(V.checkVarName('FOO-BAR'), 'shape', '连字符不是名字字符');
	assert.equal(V.checkVarName('FOO.BAR'), 'shape');
	assert.equal(V.checkVarName(''), 'empty');
	assert.equal(V.checkVarName(null), 'empty');
	assert.equal(V.checkVarName('lower_case'), 'server', '引用得到，但服务端只收大写');
	assert.equal(V.checkVarName('A'.repeat(65)), 'server', '超 64 字符服务端会 400');
});

test('requiredNames：聚合成「名字 → 引用它的能力（name@version）」', () => {
	const V = load();
	const required = V.requiredNames(CAPABILITIES);
	assert.deepEqual(plain(Object.keys(required).sort()), ['JAVA_HOME', 'SOURCE_ROOT']);
	assert.deepEqual(plain(required.JAVA_HOME), ['build@3', 'test@1']);
	assert.deepEqual(plain(required.SOURCE_ROOT), ['build@3', 'test@1']);
	assert.equal(V.requiredNames(null) && Object.keys(V.requiredNames(null)).length, 0);
	// 非 vars. 前缀的元素不是变量需求（契约只认 vars.<NAME>），不聚合。
	assert.deepEqual(plain(V.requiredNames([{ metadata: { name: 'x', version: 1 }, spec: { requires: { values: ['params.x', 'vars.OK'] } } }])), { OK: ['x@1'] });
});

test('buildRows：五列数据（名字/值/来源/被谁要/缺）与 effectiveVars 一致', () => {
	const V = load();
	const required = V.requiredNames(CAPABILITIES);
	const rows = V.buildRows({ ...NODE_STATUS, required, layer: 'node' });
	const byName = Object.fromEntries(rows.map((r) => [r.name, r]));
	assert.deepEqual(plain(Object.keys(byName)), ['JAVA_HOME', 'NODE_ONLY', 'NS_ONLY', 'SOURCE_ROOT']);

	assert.deepEqual(plain(byName.SOURCE_ROOT), {
		name: 'SOURCE_ROOT', value: '/local-src', source: 'local',
		usedBy: ['build@3', 'test@1'], missing: false, locked: true, shadowed: false,
		overridden: [], owned: false,
	});
	assert.equal(byName.NODE_ONLY.value, 'node-default');
	assert.equal(byName.NODE_ONLY.source, 'node');
	assert.equal(byName.NS_ONLY.source, 'namespace');
	assert.equal(byName.NS_ONLY.value, 'namespace-default');
	assert.equal(byName.SOURCE_ROOT.locked, true, '节点页改不了本机快照（anode.yaml 不在中枢）');
	assert.equal(byName.NODE_ONLY.locked, false);
	assert.equal(byName.NODE_ONLY.owned, true, '节点默认层：node 来源的行属于这份 Node 文档');
	assert.equal(byName.NS_ONLY.owned, false, '命名空间默认值的行不属于 Node 文档（不能抄成 node 默认）');

	// 被要求但**没有任何层**提供值 → 红标；被要求且有值（哪怕来自 namespace 层）不算缺。
	assert.equal(byName.JAVA_HOME.missing, true);
	assert.equal(byName.JAVA_HOME.value, null);
	assert.equal(byName.JAVA_HOME.source, '');
	assert.deepEqual(plain(byName.JAVA_HOME.usedBy), ['build@3', 'test@1']);
	assert.equal(byName.NODE_ONLY.missing, false);
	assert.equal(byName.NS_ONLY.missing, false);
});

test('buildRows：命名空间层把 local/node 行标成 shadowed（可写但压不住上层）', () => {
	const V = load();
	const rows = V.buildRows({ ...NODE_STATUS, required: V.requiredNames(CAPABILITIES), layer: 'namespace' });
	const byName = Object.fromEntries(rows.map((r) => [r.name, r]));
	assert.equal(byName.SOURCE_ROOT.shadowed, true);
	assert.equal(byName.NODE_ONLY.shadowed, true);
	assert.equal(byName.NS_ONLY.shadowed, false);
	assert.equal(byName.JAVA_HOME.shadowed, false);
	assert.equal(byName.NS_ONLY.owned, true, '命名空间层：namespace 来源的行属于这份 Namespace 文档');
	assert.equal(byName.NODE_ONLY.owned, false, '别的层提供的值不抄进命名空间默认值');
});

test('buildRows：没有 ns 上下文时退回机器级两层，需求列为空（不编造红标）', () => {
	const V = load();
	const rows = V.buildRows({
		machine: { SOURCE_ROOT: '/local-src', NODE_ONLY: 'node-default' },
		local: { SOURCE_ROOT: '/local-src' },
		layer: 'node',
	});
	assert.deepEqual(plain(rows.map((r) => [r.name, r.value, r.source, r.missing, r.owned])), [
		['NODE_ONLY', 'node-default', 'node', false, true],
		['SOURCE_ROOT', '/local-src', 'local', false, false],
	]);
});

test('rowsToVars：只收有值的行；missing 与 deleted 都不写', () => {
	const V = load();
	const required = V.requiredNames(CAPABILITIES);
	const rows = V.buildRows({ ...NODE_STATUS, required, layer: 'node' });
	const vars = V.rowsToVars(rows);
	// 只写本层（Node.spec.vars）：namespace / local 的值不抄进来。
	assert.deepEqual(plain(vars), { NODE_ONLY: 'node-default' });
	// 删除一个已存在的键 → 只少那一个键。
	assert.deepEqual(plain(V.rowsToVars(rows.map((r) => (r.name === 'NODE_ONLY' ? { ...r, deleted: true } : r)))), {});
	// 填入一个缺失键（页面把该行标成 owned）→ 只多那一个键。
	const filled = V.rowsToVars(rows.map((r) => (r.name === 'JAVA_HOME' ? { ...r, value: '/usr/lib/jvm', owned: true } : r)));
	assert.equal(filled.JAVA_HOME, '/usr/lib/jvm');
	assert.deepEqual(plain(Object.keys(filled).sort()), ['JAVA_HOME', 'NODE_ONLY']);
	// 别的层的行即使有值也不会被写进本层默认值（行编辑后才会置 owned）。
	assert.deepEqual(plain(V.rowsToVars(rows.map((r) => ({ ...r, owned: false })))), {});
});

test('buildRows：被上层压住的低层值逐条列出（同值不列）', () => {
	const V = load();
	const rows = V.buildRows({
		effective: {
			REGION: { value: 'local-machine', source: 'local' },
			TEAM: { value: 'infra', source: 'node' },
			SAME: { value: 'x', source: 'local' },
		},
		local: { REGION: 'local-machine', SAME: 'x' },
		nodeVars: { REGION: 'node-region', TEAM: 'infra', SAME: 'x' },
		namespaceVars: { REGION: 'ns-default', TEAM: 'ns-team', SAME: 'x' },
		required: {},
		layer: 'namespace',
	});
	const byName = Object.fromEntries(rows.map((r) => [r.name, r]));
	assert.deepEqual(plain(byName.REGION.overridden), [
		{ source: 'namespace', value: 'ns-default' },
		{ source: 'node', value: 'node-region' },
	], '本机值与两份低层值不同 → 两份都要看得见（命名空间页要回答「改了为什么没生效」）');
	assert.deepEqual(plain(byName.TEAM.overridden), [{ source: 'namespace', value: 'ns-team' }]);
	assert.deepEqual(plain(byName.SAME.overridden), [], '同值不算被覆盖（列出来只会让人以为改了不生效）');
});

test('rowsToVars：文档里已有、但被上层压住的键不会被表格保存顺手删掉', () => {
	const V = load();
	const rows = V.buildRows({
		effective: { A: { value: 'localA', source: 'local' }, B: { value: 'nodeB', source: 'node' } },
		machine: { A: 'nodeA', B: 'nodeB' },
		namespaceVars: {},
		required: {},
		layer: 'node',
	});
	const a = rows.find((r) => r.name === 'A'), b = rows.find((r) => r.name === 'B');
	assert.equal(a.owned, false, '被 local 压住 → 不属于本层文档（表格里锁定）');
	assert.equal(a.locked, true);
	assert.equal(b.owned, true, '本层的行才是可写的那一份');

	const kept = plain(V.rowsToVars(rows, { A: 'nodeA', B: 'old' }));
	assert.equal(kept.A, 'nodeA', '保留下来的必须是**文档里**的值，不是表格显示的生效值 localA');
	assert.equal(kept.B, 'nodeB', 'owned 行用行里的值覆盖');

	const deleted = plain(V.rowsToVars(rows.map((r) => (r.name === 'A' ? { ...r, deleted: true } : r)), { A: 'nodeA', B: 'old' }));
	assert.deepEqual(deleted, { B: 'nodeB' }, '用户显式删掉一个被压住的键 → 才从文档里去掉');

	const other = V.buildRows({
		effective: { N: { value: 'nsv', source: 'namespace' } },
		machine: {},
		namespaceVars: { N: 'nsv' },
		required: {},
		layer: 'node',
	});
	assert.deepEqual(plain(V.rowsToVars(other, {})), {}, '别的层才有、文档里没有的名字不许抄进来');
	assert.deepEqual(plain(V.rowsToVars(rows, { Z: 'stale' })), { Z: 'stale', B: 'nodeB' },
		'文档里有、表格里根本没有对应行的键也不许丢（表格不是文档的全集）');
});

test('suggestNames：现有名字 ∪ 能力要求但缺失的名字；删除的行不算', () => {
	const V = load();
	const required = V.requiredNames(CAPABILITIES);
	const rows = V.buildRows({ ...NODE_STATUS, required, layer: 'node' });
	const suggestions = V.suggestNames(rows, required);
	assert.ok(suggestions.includes('JAVA_HOME'), '缺失但被要求 → 必须出现在下拉建议里');
	for (const name of ['SOURCE_ROOT', 'NODE_ONLY', 'NS_ONLY']) assert.ok(suggestions.includes(name));
	const dropped = V.suggestNames(rows.map((r) => (r.name === 'NS_ONLY' ? { ...r, deleted: true } : r)), required);
	assert.ok(!dropped.includes('NS_ONLY'));
});

test('renameImpact：改名提示引用它的能力数', () => {
	const V = load();
	const rows = V.buildRows({ ...NODE_STATUS, required: V.requiredNames(CAPABILITIES), layer: 'node' });
	assert.equal(V.renameImpact(rows, 'SOURCE_ROOT'), 2);
	assert.equal(V.renameImpact(rows, 'NS_ONLY'), 0);
	assert.equal(V.renameImpact(rows, 'NOPE'), 0);
});

test('diffVars：改一个键 / 删一个键的差集口径', () => {
	const V = load();
	assert.deepEqual(plain(V.diffVars({ A: '1', B: '2' }, { A: '1', B: '3' })), {
		added: [], removed: [], changed: ['B'],
	});
	assert.deepEqual(plain(V.diffVars({ A: '1', B: '2' }, { A: '1' })), {
		added: [], removed: ['B'], changed: [],
	});
});

test('layerCounts：按三层来源统计，删除与无来源的行不计', () => {
	const V = load();
	assert.deepEqual(plain(V.layerCounts(null)), { local: 0, node: 0, namespace: 0 });
	assert.deepEqual(plain(V.layerCounts([])), { local: 0, node: 0, namespace: 0 });
	const rows = [
		{ name: 'A', source: 'local' },
		{ name: 'B', source: 'local' },
		{ name: 'C', source: 'node' },
		{ name: 'D', source: 'namespace' },
		{ name: 'E', source: 'namespace' },
		{ name: 'F', source: '' },
		{ name: 'G', source: 'namespace', deleted: true },
		{ name: 'H' },
	];
	assert.deepEqual(plain(V.layerCounts(rows)), { local: 2, node: 1, namespace: 2 });
	const built = V.buildRows({ ...NODE_STATUS, required: V.requiredNames(CAPABILITIES), layer: 'node' });
	assert.deepEqual(plain(V.layerCounts(built)), { local: 1, node: 1, namespace: 1 });
});

/* ------------------------------------------------------------------ *
 * ② 变异自证：把「缺但被要求」的判据改坏，上面的断言必须变红。
 * 不这样做的话，`missing: false` 恒成立也会绿 —— 那正是要拦的假绿。
 * ------------------------------------------------------------------ */
test('变异自证：missing 判据改成恒 false → 「缺但被要求」断言变红', () => {
	const mutant = MODULE_SRC.replace(
		'var missing = usedBy.length > 0 && value === null;',
		'var missing = false;',
	);
	assert.notEqual(mutant, MODULE_SRC, '变异必须真的改到源码（原文变了才说明锚点还在）');
	const V = load(mutant);
	const rows = V.buildRows({ ...NODE_STATUS, required: V.requiredNames(CAPABILITIES), layer: 'node' });
	const java = rows.find((r) => r.name === 'JAVA_HOME');
	assert.equal(java.missing, false, '变异后红标消失');
	assert.throws(() => assert.equal(java.missing, true), /Expected values to be strictly equal/);
});

function element(tag) {
	const node = {
		tagName: String(tag).toUpperCase(),
		children: [],
		className: '',
		textContent: '',
		dataset: {},
		attrs: {},
		hidden: false,
		disabled: false,
		colSpan: 0,
		classList: { toggle() {}, add() {}, remove() {} },
		appendChild(child) {
			node.children.push(child);
			return child;
		},
		append(...items) {
			for (const item of items) if (item != null) node.children.push(item);
		},
		replaceChildren(...items) {
			node.children.length = 0;
			for (const item of items) if (item != null) node.children.push(item);
		},
		setAttribute(key, value) {
			node.attrs[key] = String(value);
		},
		getAttribute(key) {
			return Object.prototype.hasOwnProperty.call(node.attrs, key) ? node.attrs[key] : null;
		},
	};
	return node;
}

function loadView() {
	const ctx = vm.createContext({ console, JSON, Object, Array, String, Number, RegExp, document: { createElement: element } });
	vm.runInContext('globalThis.window = globalThis;', ctx);
	vm.runInContext(MODULE_SRC, ctx, { filename: MODULE_PATH });
	vm.runInContext(VIEW_SRC, ctx, { filename: VIEW_MODULE_PATH });
	assert.ok(ctx.window.AnotifyVarsView && typeof ctx.window.AnotifyVarsView.render === 'function', 'vars-view.js 必须挂载 window.AnotifyVarsView.render');
	return { V: ctx.window.AnotifyVars, View: ctx.window.AnotifyVarsView };
}

function viewOf(V, rows, opts = {}) {
	const state = { rows, editing: opts.editing || null, dirty: !!opts.dirty, states: [] };
	const t = (key) => key;
	return {
		host: element('div'),
		suggest: element('datalist'),
		suggestId: opts.suggestId,
		missingHost: element('p'),
		save: element('button'),
		t,
		VT: V,
		required: () => opts.required || {},
		get rows() { return state.rows; },
		set rows(list) { state.rows = list; },
		get editing() { return state.editing; },
		set editing(row) { state.editing = row; },
		isDirty: () => state.dirty,
		markDirty: () => { state.dirty = true; },
		setState: (text, error) => { state.states.push([text, !!error]); },
	};
}

function outline(node, normalize = (v) => v) {
	const attrs = Object.keys(node.attrs).sort().map((k) => ` ${k}="${normalize(node.attrs[k])}"`).join('');
	const data = Object.keys(node.dataset).sort().map((k) => ` data-${k}="${node.dataset[k]}"`).join('');
	const kids = node.children.map((child) => outline(child, normalize)).join('');
	return `<${node.tagName} class="${node.className}"${data}${attrs}>${node.textContent}${kids}</>`;
}

function renderedRows(fixture) {
	const { V, View } = loadView();
	const rows = V.buildRows({ ...NODE_STATUS, required: V.requiredNames(CAPABILITIES), layer: 'namespace' });
	rows.push({ name: 'PENDING_932', value: 'draft', source: '', usedBy: [], missing: false, locked: false, shadowed: false, owned: true, isNew: true });
	rows.find((row) => row.name === 'NS_ONLY').deleted = true;
	const view = viewOf(V, rows, { ...fixture, required: V.requiredNames(CAPABILITIES) });
	View.render(view);
	return { V, View, rows, view };
}

test('表格渲染：两页给同一份 rows 得到同一份 DOM（差异只有 datalist id 前缀）', () => {
	const nodeSide = renderedRows({ suggestId: 'node-vars-suggest' });
	const namespaceSide = renderedRows({ suggestId: 'namespace-vars-suggest' });
	const prefix = (value) => String(value).replace(/^(node|namespace)-vars-suggest$/, 'vars-suggest');
	assert.equal(outline(nodeSide.view.host, prefix), outline(namespaceSide.view.host, prefix));
	assert.equal(
		nodeSide.view.host.children[0].children.length,
		namespaceSide.view.host.children[0].children.length,
	);
	assert.match(outline(nodeSide.view.host), /class="vars-table"/);
	assert.match(outline(nodeSide.view.host), /data-key="JAVA_HOME"/);
	assert.match(outline(nodeSide.view.host), /data-deleted="true"/);
	assert.match(outline(nodeSide.view.host), /vars-col-ops/);
});

test('表格渲染：锁定 / 非本层 / 缺但被要求 三个分支两页共用一份实现', () => {
	const { V, View } = loadView();
	const required = V.requiredNames(CAPABILITIES);
	const rowsOf = (layer) => V.buildRows({ ...NODE_STATUS, required, layer });
	const tableOf = (view) => view.host.children[0].children[2].children;
	const trOf = (view, key) => outline(tableOf(view).find((tr) => tr.dataset.key === key));
	const opsOf = (view, key) => trOf(view, key).split('<TD class="vars-ops"')[1];

	const nsView = viewOf(V, rowsOf('namespace'), { suggestId: 'namespace-vars-suggest', required });
	View.render(nsView);
	assert.match(opsOf(nsView, 'NODE_ONLY'), /vars_shadowed/, '被上层压住的行说清「写它不会生效」');
	assert.match(opsOf(nsView, 'JAVA_HOME'), /data-act="vars-fill"/, '缺但被要求 → 填值入口');
	assert.match(trOf(nsView, 'JAVA_HOME'), /vars_required_badge/);
	assert.match(outline(nsView.missingHost), /vars_missing_summary/);
	assert.equal(nsView.save.disabled, true, '无脏标记时保存按钮 disabled');

	const nodeRows = rowsOf('node');
	nodeRows.find((row) => row.name === 'SOURCE_ROOT').locked = true;
	const nodeView = viewOf(V, nodeRows, { suggestId: 'node-vars-suggest', required });
	View.render(nodeView);
	assert.match(opsOf(nodeView, 'SOURCE_ROOT'), /vars_locked_local/);
	assert.equal(opsOf(nodeView, 'SOURCE_ROOT').includes('data-act="vars-edit"'), false, '锁定行不给编辑入口');
	assert.match(opsOf(nodeView, 'NS_ONLY'), /vars_other_layer/, '未被压住的外层行说明编辑会新增本层默认值');
	assert.match(opsOf(nodeView, 'NODE_ONLY'), /data-act="vars-delete"/, '本层拥有的行可以删');
});

test('静态守卫：两页只调用共享渲染，行构建器不许长回页面里', () => {
	for (const file of ['web-src/pages/node.html', 'web-src/pages/namespace.html']) {
		const page = readFileSync(path.join(ROOT, file), 'utf8');
		assert.match(page, /AnotifyVarsView\.render\(varsView\)/, file + ' 必须调用共享渲染');
		assert.match(page, /<script src="\/vars-view\.js"><\/script>/, file + ' 必须加载 vars-view.js');
		for (const fn of ['varsCell', 'varsButton', 'varsValueCell', 'varsPlainRow', 'varsEditorRow', 'varsApplyEdit']) {
			assert.equal(new RegExp('function\\s+' + fn + '\\b').test(page), false, file + ' 不许再定义 ' + fn);
		}
	}
});

test('静态守卫：命名空间页高级编辑区以可编辑 YAML 为主、原始 JSON 只读', () => {
  const page = readFileSync(path.join(ROOT, 'web-src/pages/namespace.html'), 'utf8');
  const raw = page.match(/<textarea[^>]*id="namespace-vars"[^>]*>/);
  assert.ok(raw, '命名空间页保留原始 JSON 预览');
  assert.match(raw[0], /\breadonly\b/, '原始 JSON 不得再可编辑');
  const yaml = page.match(/<textarea[^>]*id="namespace-yaml-editor"[^>]*>/);
  assert.ok(yaml, '命名空间页必须提供可编辑 YAML');
  assert.doesNotMatch(yaml[0], /\breadonly\b/, 'YAML 编辑框不能只读');
  assert.doesNotMatch(page, /JSON\.parse\(saveDraft\)/, '保存不再解析原始 JSON 草稿');
});

test('truncatedBasis：能力列表到取数上限时判真，别处一律不谎报不全', () => {
	const VT = load();
	const caps = (n) => Array.from({ length: n }, (_, i) => ({ metadata: { name: 'cap-' + i }, spec: { requires: { values: ['vars.N'] } } }));
	assert.equal(VT.CAPABILITY_LIST_LIMIT, 500);
	assert.equal(VT.truncatedBasis([]), false);
	assert.equal(VT.truncatedBasis(null), false);
	assert.equal(VT.truncatedBasis(caps(499)), false);
	assert.equal(VT.truncatedBasis(caps(500)), true);
	assert.equal(VT.truncatedBasis(caps(10), 10), true);
	assert.equal(VT.truncatedBasis(caps(10), 11), false);
	assert.equal(VT.truncatedBasis(caps(10), 0), false);
});
