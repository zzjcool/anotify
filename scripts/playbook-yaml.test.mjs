#!/usr/bin/env node
/* Anotify · playbook 页的包文档解析器单测（#906）
 *
 * 拦的事故类型：`web/partials.js` 里的 `parsePlaybookDocument` 是 playbook.html 的地基，
 * 却没有任何测试覆盖。2026-11-26 起它把合法的 YAML 折行标量判成
 * 「unexpected indentation at line 27」，整个 playbook 页打不开 —— 服务端 install 一直 200，
 * 静态检查（check-classes / check-i18n-keys）与 e2e（只看端点 200）都看不见，
 * 只有真的把文档喂进解析器才会失败。
 *
 * 判据（三层，缺一层等于没查）：
 *   ① 行为：折行标量 / 中间空行 / 缩进回退 / 块标量 / JSON 直通都按 YAML 语义解出来。
 *   ② 反例：嵌套映射、序列续行、坏引号续行**必须仍然报错** —— 解析器放宽不能变成「什么都吃」。
 *   ③ 真实面：`examples/playbooks/**` 下每个 YAML 文件都必须能解析（扫整个目录而不是钉死清单：
 *      装了别的 playbook 就换一批文件）。
 *
 * 跑法：`node --test scripts/playbook-yaml.test.mjs`（接线：`make test-frontend`）
 */
import { readFileSync, readdirSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import vm from 'node:vm';
import test from 'node:test';
import assert from 'node:assert/strict';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const PARTIALS = path.join(ROOT, 'web/partials.js');

/** 在 vm 里执行 partials.js 源码，返回 parsePlaybookDocument（不启动整个浏览器沙箱：解析器是纯函数）。 */
function loadParser(src = readFileSync(PARTIALS, 'utf8')) {
	const start = src.indexOf('function parsePlaybookDocument(source) {');
	assert.ok(start > 0, 'partials.js 里必须有 parsePlaybookDocument');
	const end = src.indexOf('\n\tfunction createdBucket', start);
	assert.ok(end > start, 'parsePlaybookDocument 的结束位置找不到（函数被改名或挪动？）');
	const ctx = vm.createContext({ JSON, Object, Array, String, Number, RegExp, Error });
	vm.runInContext(src.slice(start, end) + '\nthis.__parse = parsePlaybookDocument;', ctx);
	return ctx.__parse;
}

const plain = (v) => JSON.parse(JSON.stringify(v));
const parse = loadParser();

test('折行标量：续行拼空格', () => {
	assert.deepEqual(plain(parse('a: 一二\n  三四\nb: 1\n')), { a: '一二 三四', b: 1 });
});

test('折行标量：中间空行不终止', () => {
	assert.deepEqual(plain(parse('a: 一\n\n  二\n')), { a: '一 二' });
});

test('缩进回退到父级就结束折行', () => {
	assert.deepEqual(plain(parse('a: 一\nb: 二\n')), { a: '一', b: '二' });
});

test('块标量不受折行逻辑影响', () => {
	assert.deepEqual(plain(parse('a: |\n  一\n  二\nb: 3\n')), { a: '一\n二\n', b: 3 });
});

test('JSON 直通（JSON 是 YAML 子集）', () => {
	assert.deepEqual(plain(parse('{"a":1}')), { a: 1 });
});

test('playbook.yaml 真实第 26–27 行（#906 的现场）', () => {
	const out = plain(parse(
		'd: 仓库（owner/name），装包时填一次；检出目录不在 values 里——\n' +
		'  走节点变量 spec.vars.REPO_DIR\n',
	));
	assert.deepEqual(out, { d: '仓库（owner/name），装包时填一次；检出目录不在 values 里—— 走节点变量 spec.vars.REPO_DIR' });
});

test('反例：续行是「键:」→ 仍报 unexpected indentation', () => {
	assert.throws(() => parse('a: 一\n  b: 2\n'), /unexpected indentation at line 2/);
});

test('反例：续行是序列项 → 仍报 unexpected indentation', () => {
	assert.throws(() => parse('a: 一\n  - 2\n'), /unexpected indentation at line 2/);
});

test('反例：引号只开不合的续行不拼接（拼出来是坏串）', () => {
	assert.throws(() => parse('a: "x: y"\n  续\n'), /YAML: (unexpected indentation|invalid double-quoted scalar)/);
});

test('反例：重复键仍被拒', () => {
	assert.throws(() => parse('a: 1\na: 2\n'), /YAML:/);
});

test('变异自证：去掉折行续读 → 第 1 条用例必须红', () => {
	const broken = readFileSync(PARTIALS, 'utf8').replace(
		'const parts = [text];',
		'const parts = [text]; return inline(parts.join(" "));',
	);
	assert.notEqual(broken, readFileSync(PARTIALS, 'utf8'), '变异没打上：解析器里的续读入口改名了');
	const brokenParse = loadParser(broken);
	assert.throws(() => brokenParse('a: 一二\n  三四\nb: 1\n'), /unexpected indentation/);
});

test('真实面：examples/playbooks 下每个 YAML 文件都能解析', () => {
	const base = path.join(ROOT, 'examples/playbooks');
	const files = [];
	const walk = (dir) => {
		for (const name of readdirSync(dir, { withFileTypes: true })) {
			const full = path.join(dir, name.name);
			if (name.isDirectory()) walk(full);
			else if (/\.(ya?ml|tmpl)$/.test(name.name)) files.push(full);
		}
	};
	walk(base);
	assert.ok(files.length > 0, 'examples/playbooks 下没有 YAML 文件：扫描面坏了');
	const failures = [];
	for (const file of files) {
		try { parse(readFileSync(file, 'utf8')); }
		catch (err) { failures.push(`${path.relative(ROOT, file)} → ${err.message}`); }
	}
	assert.deepEqual(failures, [], '这些文件解析失败：\n' + failures.join('\n'));
});
