import assert from 'node:assert/strict';
import { bringUpFixtureNode } from './f3-node.mjs';

const NS = 'default';
const CAP = 'f3-place-ui';
const CAP_PATH = `/v1/namespaces/${NS}/capabilities/${CAP}`;
const SYNC_PATH = `${CAP_PATH}/placement/sync`;

async function patchNode(d, name, spec) {
	const current = await d.response(`/v1/nodes/${name}`);
	assert.equal(current.status, 200, `node ${name} read failed: ${current.status}`);
	const patched = await d.response(`/v1/nodes/${name}`, {
		apiVersion: 'anotify/v1',
		kind: 'Node',
		metadata: { resourceVersion: current.body.metadata.resourceVersion },
		spec,
	}, 'PATCH');
	assert.equal(patched.status, 200, `node ${name} patch failed: ${patched.status} ${JSON.stringify(patched.body)}`);
	return patched.body;
}

export async function placementCard(d) {
	const { page } = d;
	const held = [];
	try {
		await d.goto('capabilities', `namespace=${NS}`, 'en');
		if (!d.mock) {
			const base = d.base;
			const session = d.fixtures.adminSession;
			for (const name of ['anode-1', 'anode-2', 'anode-3', 'anode-laptop']) {
				held.push(await bringUpFixtureNode({ base, session, name, namespaces: [NS], slots: 2 }));
			}
			await patchNode(d, 'anode-1', { tags: ['build', 'prod'] });
			await patchNode(d, 'anode-2', { tags: ['build'] });
			await patchNode(d, 'anode-3', { namespaces: ['team-a'], tags: ['team-a'] });
			await patchNode(d, 'anode-laptop', { tags: ['dev'] });
			const offline = await d.response('/v1/nodes', {
				apiVersion: 'anotify/v1',
				kind: 'Node',
				metadata: { name: 'anode-offline' },
				spec: { namespaces: [NS], tags: ['prod'] },
			}, 'POST');
			assert.equal(offline.status, 201, `offline node create failed: ${offline.status} ${JSON.stringify(offline.body)}`);
		} else {
			const offline = await d.response('/v1/nodes/anode-offline');
			assert.equal(offline.status, 200);
			const updated = await d.response('/v1/nodes/anode-offline', {
				apiVersion: 'anotify/v1',
				kind: 'Node',
				metadata: { name: 'anode-offline', resourceVersion: offline.body.metadata.resourceVersion },
				spec: { namespaces: [NS], tags: ['prod'] },
			}, 'PUT');
			assert.equal(updated.status, 200, `offline node update failed: ${updated.status} ${JSON.stringify(updated.body)}`);
		}
		const drainCreate = await d.response('/v1/nodes', {
			apiVersion: 'anotify/v1',
			kind: 'Node',
			metadata: { name: 'anode-drain' },
			spec: { namespaces: [NS], tags: ['build'] },
		}, 'POST');
		assert.equal(drainCreate.status, 201, `drain node create failed: ${drainCreate.status}`);
		const drained = await d.response('/v1/nodes/anode-drain/drain', {}, 'POST');
		assert.equal(drained.status, 200, `drain failed: ${drained.status} ${JSON.stringify(drained.body)}`);

		const nodeList = await d.response('/v1/nodes');
		assert.equal(nodeList.status, 200);
		const nodeRow = (name) => nodeList.body.items.find((n) => n.metadata.name === name);
		for (const [name, tags] of [
			['anode-1', ['build', 'prod']],
			['anode-2', ['build']],
			['anode-3', ['team-a']],
			['anode-drain', ['build']],
			['anode-laptop', ['dev']],
			['anode-offline', ['prod']],
		]) {
			assert.ok(nodeRow(name), `node fixture missing: ${name}`);
			assert.deepEqual(nodeRow(name).spec.tags, tags, `node ${name} tags drifted`);
		}

		const caps = await d.response(`/v1/namespaces/${NS}/capabilities`);
		assert.equal(caps.status, 200);
		if (!caps.body.items.some((c) => c.metadata.name === CAP)) {
			const created = await d.response(`/v1/namespaces/${NS}/capabilities`, {
				apiVersion: 'anotify/v1',
				kind: 'Capability',
				metadata: { name: CAP },
				spec: { next: [], run: { entrypoint: 'run.sh', files: { 'run.sh': '#!/bin/sh\necho placement e2e\n' } } },
			}, 'POST');
			assert.equal(created.status, 201, `capability create failed: ${created.status} ${JSON.stringify(created.body)}`);
		}

		await d.goto('capability', `namespace=${NS}&name=${CAP}`, 'en');
		await page.waitForFunction(() => {
			const sec = document.querySelector('#cap-body [data-sec="placement"]');
			return !!sec && sec.getAttribute('data-placement-status') === 'ready';
		}, null, { timeout: 20000 });
		const dict = await page.evaluate(() => Object.assign({}, window.AnotifyI18n || {}));
		const placement = page.locator('#cap-body [data-sec="placement"]');
		const openEditor = async () => {
			await placement.locator('[data-placement-act="edit"]').click();
			await page.locator('#placement-modal:not(.hidden)').waitFor({ state: 'visible', timeout: 15000 });
			await page.waitForFunction(() => {
				const form = document.getElementById('placement-form-fields');
				return !!form && !form.classList.contains('hidden');
			}, null, { timeout: 15000 });
		};
		const editorTags = () => page.locator('#placement-tags').innerText();
		const previewLists = () => page.locator('[data-placement-preview-section]').evaluateAll((els) => Object.fromEntries(els.map((el) => [el.getAttribute('data-placement-preview-section'), (el.textContent || '').trim()])));
		const previewExcluded = () => page.locator('[data-placement-preview-row="excluded"]').evaluateAll((els) => els.map((el) => ({ name: el.getAttribute('data-node'), reason: el.getAttribute('data-reason'), text: (el.textContent || '').trim() })));
		const previewSummary = () => page.locator('[data-placement-preview-summary]').evaluateAll((els) => els.map((el) => el.getAttribute('data-placement-preview-summary')));
		const matched = () => placement.locator('[data-placement-row="matched"]').evaluateAll((els) => els.map((el) => el.getAttribute('data-node')));
		const excluded = () => placement.locator('[data-placement-row="excluded"]').evaluateAll((els) => els.map((el) => ({ name: el.getAttribute('data-node'), reason: el.getAttribute('data-reason'), text: (el.textContent || '').trim() })));
		const placementPuts = async () => (await d.calls()).filter((c) => c.method === 'PUT' && c.url === `${CAP_PATH}/placement`);
		const responseOf = (call) => call.response || call.result;

		assert.equal(await placement.getAttribute('data-placement-mode'), 'manual');
		assert.ok((await placement.locator('.cap-place-head .badge').innerText()).includes(dict['caps.placement.mode_manual']));
		assert.ok((await placement.innerText()).includes(dict['caps.placement.manual_desc']));
		assert.equal(await placement.locator('[data-placement-act="edit"]').count(), 1);
		assert.equal(await placement.locator('[data-placement-act="sync"]').count(), 0);
		assert.equal(await page.locator('#cap-actions [data-act="deploy"]').count(), 1);
		const initialGets = (await d.calls()).filter((c) => c.method === 'GET' && c.url === `${CAP_PATH}/placement`).length;
		assert.ok(initialGets >= 1, 'capability detail must read placement');
		d.check('placement card: manual default keeps existing deploy entry and shows edit only');

		await openEditor();
		assert.equal(await page.locator('#placement-mode-manual').isChecked(), true);
		assert.equal(await page.locator('#placement-tags-field').evaluate((el) => el.classList.contains('hidden')), true);
		assert.equal(await page.locator('#placement-preview').getAttribute('data-placement-preview'), 'manual');
		let lists = await previewLists();
		assert.ok(lists.remove.includes(dict['caps.placement.preview_none']));
		assert.deepEqual(await previewSummary(), []);

		await page.locator('#placement-mode-auto').check();
		await page.waitForFunction(() => document.getElementById('placement-preview')?.getAttribute('data-placement-preview') === 'auto', null, { timeout: 15000 });
		assert.equal(await page.locator('#placement-tags-field').evaluate((el) => el.classList.contains('hidden')), false);
		assert.ok((await editorTags()).includes(dict['caps.placement.all_authorized']));
		assert.deepEqual(await previewSummary(), ['all']);
		assert.ok((await page.locator('[data-placement-preview-summary]').innerText()).includes(dict['caps.placement.preview_all_authorized'].replace('{n}', '3')));
		lists = await previewLists();
		assert.ok(lists.keep.includes(dict['caps.placement.preview_none']));
		assert.ok(lists.add.includes('anode-1, anode-2, anode-laptop'));
		assert.ok(lists.remove.includes(dict['caps.placement.preview_none']));
		let prevEx = await previewExcluded();
		assert.deepEqual(prevEx.map((x) => [x.name, x.reason]), [
			['anode-3', 'namespace_unauthorized'],
			['anode-drain', 'draining'],
			['anode-offline', 'namespace_not_declared'],
		]);

		await page.locator('#placement-tag-input').fill('Bad Tag');
		await page.locator('#placement-tag-add').click();
		await page.waitForFunction(() => !document.getElementById('placement-tags-error').classList.contains('hidden'), null, { timeout: 15000 });
		assert.equal((await page.locator('#placement-tags-error').innerText()).trim(), dict['caps.placement.err_tag_invalid'].replace('{tag}', 'Bad Tag'));
		await page.locator('#placement-tag-input').fill('build');
		await page.locator('#placement-tag-add').click();
		await page.waitForFunction(() => (document.getElementById('placement-tags')?.textContent || '').includes('build'), null, { timeout: 15000 });
		assert.equal(await page.locator('#placement-tags-error').evaluate((el) => el.classList.contains('hidden')), true);
		const suggestionValues = await page.locator('#placement-tag-suggestions option').evaluateAll((els) => els.map((el) => el.getAttribute('value')));
		assert.deepEqual(suggestionValues, ['dev', 'prod', 'team-a']);
		await page.locator('#placement-tag-input').fill('build');
		await page.locator('#placement-tag-input').press('Enter');
		await page.waitForFunction(() => !document.getElementById('placement-tags-error').classList.contains('hidden'), null, { timeout: 15000 });
		assert.equal((await page.locator('#placement-tags-error').innerText()).trim(), dict['caps.placement.err_tag_duplicate'].replace('{tag}', 'build'));
		await page.locator('#placement-tags .cap-place-tag-x').click();
		assert.ok((await editorTags()).includes(dict['caps.placement.all_authorized']));
		await page.locator('#placement-tag-input').fill('build');
		await page.locator('#placement-tag-input').press('Enter');
		await page.waitForFunction(() => {
			const sum = document.querySelector('[data-placement-preview-summary]');
			return !!sum && sum.getAttribute('data-placement-preview-summary') === 'tags' && (sum.textContent || '').includes('2');
		}, null, { timeout: 15000 });
		lists = await previewLists();
		assert.ok(lists.keep.includes(dict['caps.placement.preview_none']));
		assert.ok(lists.add.includes('anode-1, anode-2'));
		assert.ok(lists.remove.includes(dict['caps.placement.preview_none']));
		prevEx = await previewExcluded();
		assert.deepEqual(prevEx.map((x) => [x.name, x.reason]), [
			['anode-3', 'namespace_unauthorized'],
			['anode-drain', 'draining'],
			['anode-laptop', 'tag_mismatch'],
			['anode-offline', 'namespace_not_declared'],
		]);
		assert.ok(prevEx.find((x) => x.name === 'anode-laptop').text.includes(dict['caps.placement.missing_tags'].replace('{tags}', 'build')));
		d.check('placement editor: auto mode validates tags, suggests node tags, and previews live diff and exclusions');

		await page.locator('#placement-submit').click();
		await page.locator('#placement-modal').waitFor({ state: 'hidden', timeout: 15000 });
		await page.waitForFunction(() => {
			const sec = document.querySelector('#cap-body [data-sec="placement"]');
			return !!sec && sec.getAttribute('data-placement-status') === 'ready' && sec.getAttribute('data-placement-mode') === 'auto';
		}, null, { timeout: 15000 });
		let puts = await placementPuts();
		assert.equal(puts.length, 1);
		assert.equal('resourceVersion' in (puts[0].body.metadata || {}), false);
		assert.deepEqual(puts[0].body.spec, { mode: 'auto', matchTags: ['build'] });
		assert.ok((await placement.innerText()).includes(dict['caps.placement.auto_hint']));
		assert.ok((await placement.locator('[data-placement-tags="auto"]').innerText()).includes('build'));
		assert.equal(await page.locator('#cap-actions [data-act="deploy"]').count(), 0);
		assert.equal(await placement.locator('[data-placement-act="sync"]').count(), 1);
		assert.deepEqual(await matched(), ['anode-1', 'anode-2']);
		const matchedRows = await placement.locator('[data-placement-row="matched"]').evaluateAll((els) => els.map((el) => ({ name: el.getAttribute('data-node'), text: (el.textContent || '').trim() })));
		const stateKeys = { deployed: 'caps.placement.state.deployed', pending: 'caps.placement.state.pending', failed: 'caps.placement.state.failed', stale: 'caps.placement.state.stale', missing: 'caps.placement.state.missing' };
		const liveStatus = await d.response(`${CAP_PATH}/placement`);
		assert.equal(liveStatus.status, 200);
		assert.deepEqual(liveStatus.body.status.matchedNodes.map((n) => n.name), ['anode-1', 'anode-2']);
		for (const node of liveStatus.body.status.matchedNodes) {
			const row = matchedRows.find((r) => r.name === node.name);
			assert.ok(row, `matched row missing for ${node.name}`);
			assert.ok(row.text.includes(node.online ? dict['caps.placement.online'] : dict['caps.placement.offline']));
			assert.ok(row.text.includes(dict[stateKeys[node.state]]), `matched state label mismatch for ${node.name}: ${node.state}`);
		}
		let cardEx = await excluded();
		assert.deepEqual(cardEx.map((x) => [x.name, x.reason]), [
			['anode-3', 'namespace_unauthorized'],
			['anode-drain', 'draining'],
			['anode-laptop', 'tag_mismatch'],
			['anode-offline', 'namespace_not_declared'],
		]);
		const laptopEx = cardEx.find((x) => x.name === 'anode-laptop');
		assert.ok(laptopEx.text.includes(dict['caps.placement.reason.tag_mismatch']));
		assert.ok(laptopEx.text.includes(dict['caps.placement.missing_tags'].replace('{tags}', 'build')));
		d.check('placement card: auto mode saves first rule, refreshes with matched/excluded nodes and hides deploy entry');

		await openEditor();
		assert.equal(await page.locator('#placement-mode-auto').isChecked(), true);
		assert.ok((await editorTags()).includes('build'));
		await page.locator('#placement-tags .cap-place-tag-x').click();
		await page.locator('#placement-tag-input').fill('dev');
		await page.locator('#placement-tag-input').press('Enter');
		await page.waitForFunction(() => {
			const sum = document.querySelector('[data-placement-preview-summary]');
			if (!sum || sum.getAttribute('data-placement-preview-summary') !== 'tags') return false;
			return [...document.querySelectorAll('[data-placement-preview-section]')].some((el) => el.getAttribute('data-placement-preview-section') === 'remove' && (el.textContent || '').includes('anode-1, anode-2'));
		}, null, { timeout: 15000 });
		lists = await previewLists();
		assert.ok(lists.keep.includes(dict['caps.placement.preview_none']));
		assert.ok(lists.add.includes('anode-laptop'));
		assert.ok(lists.remove.includes('anode-1, anode-2'));
		prevEx = await previewExcluded();
		assert.equal(prevEx.find((x) => x.name === 'anode-1').reason, 'tag_mismatch');
		assert.ok(prevEx.find((x) => x.name === 'anode-1').text.includes(dict['caps.placement.missing_tags'].replace('{tags}', 'dev')));
		await page.locator('#placement-submit').click();
		await page.locator('#placement-modal').waitFor({ state: 'hidden', timeout: 15000 });
		await page.waitForFunction(() => {
			const sec = document.querySelector('#cap-body [data-sec="placement"]');
			const tags = sec && sec.querySelector('[data-placement-tags="auto"]');
			const rows = sec ? sec.querySelectorAll('[data-placement-row="matched"]') : [];
			return !!sec && sec.getAttribute('data-placement-mode') === 'auto' && !!tags && (tags.textContent || '').includes('dev') && rows.length === 1 && rows[0].getAttribute('data-node') === 'anode-laptop';
		}, null, { timeout: 15000 });
		puts = await placementPuts();
		assert.equal(puts.length, 2);
		assert.equal(puts[1].body.metadata.resourceVersion, responseOf(puts[0]).metadata.resourceVersion);
		assert.deepEqual(puts[1].body.spec, { mode: 'auto', matchTags: ['dev'] });
		assert.deepEqual(await matched(), ['anode-laptop']);
		d.check('placement editor diff: replacing build with dev previews add/remove and saves with current rv');

		await openEditor();
		assert.ok((await editorTags()).includes('dev'));
		await page.locator('#placement-tags .cap-place-tag-x').click();
		await page.waitForFunction(() => {
			const sum = document.querySelector('[data-placement-preview-summary]');
			if (!sum || sum.getAttribute('data-placement-preview-summary') !== 'all') return false;
			return [...document.querySelectorAll('[data-placement-preview-section]')].some((el) => el.getAttribute('data-placement-preview-section') === 'add' && (el.textContent || '').includes('anode-1, anode-2'));
		}, null, { timeout: 15000 });
		assert.ok((await editorTags()).includes(dict['caps.placement.all_authorized']));
		lists = await previewLists();
		assert.ok(lists.keep.includes('anode-laptop'));
		assert.ok(lists.add.includes('anode-1, anode-2'));
		assert.ok(lists.remove.includes(dict['caps.placement.preview_none']));
		prevEx = await previewExcluded();
		assert.deepEqual(prevEx.map((x) => [x.name, x.reason]), [
			['anode-3', 'namespace_unauthorized'],
			['anode-drain', 'draining'],
			['anode-offline', 'namespace_not_declared'],
		]);
		await page.locator('#placement-submit').click();
		await page.locator('#placement-modal').waitFor({ state: 'hidden', timeout: 15000 });
		await page.waitForFunction((allText) => {
			const sec = document.querySelector('#cap-body [data-sec="placement"]');
			const tags = sec && sec.querySelector('[data-placement-tags="auto"]');
			const rows = sec ? sec.querySelectorAll('[data-placement-row="matched"]') : [];
			return !!sec && sec.getAttribute('data-placement-mode') === 'auto' && !!tags && (tags.textContent || '').includes(allText) && rows.length === 3;
		}, dict['caps.placement.all_authorized'], { timeout: 15000 });
		puts = await placementPuts();
		assert.equal(puts.length, 3);
		assert.deepEqual(puts[2].body.spec, { mode: 'auto', matchTags: [] });
		assert.deepEqual(await matched(), ['anode-1', 'anode-2', 'anode-laptop']);
		assert.ok((await placement.locator('[data-placement-tags="auto"]').innerText()).includes(dict['caps.placement.all_authorized']));
		cardEx = await excluded();
		assert.deepEqual(cardEx.map((x) => [x.name, x.reason]), [
			['anode-3', 'namespace_unauthorized'],
			['anode-drain', 'draining'],
			['anode-offline', 'namespace_not_declared'],
		]);
		d.check('placement empty tags: previews all authorized nodes and saves an all-authorized auto rule');

		await page.setViewportSize({ width: 390, height: 844 });
		await d.clean('placement-mobile-auto');
		await openEditor();
		await page.waitForFunction(() => document.getElementById('placement-preview')?.getAttribute('data-placement-preview') === 'auto', null, { timeout: 15000 });
		const modalFit = await page.evaluate(() => {
			const panel = document.querySelector('#placement-modal .modal-panel');
			const rect = panel.getBoundingClientRect();
			return { left: rect.left, right: rect.right, vw: innerWidth, scroll: panel.scrollWidth, client: panel.clientWidth };
		});
		assert.ok(modalFit.left >= -1 && modalFit.right <= modalFit.vw + 2, `placement modal overflows 390px: ${JSON.stringify(modalFit)}`);
		assert.ok(modalFit.scroll <= modalFit.client + 2, `placement modal content overflows horizontally: ${JSON.stringify(modalFit)}`);
		await page.locator('#placement-cancel').click();
		await page.locator('#placement-modal').waitFor({ state: 'hidden', timeout: 15000 });
		await page.setViewportSize({ width: 1440, height: 900 });
		d.check('placement mobile: auto card and editor fit 390px with no horizontal overflow');

		await page.evaluate((syncPath) => {
			const original = window.fetch;
			window.__f3PlacementFetch = original;
			window.__f3SyncHeld = false;
			window.__f3ReleaseSync = null;
			window.fetch = async (url, opts = {}) => {
				const target = typeof url === 'string' ? url : String(url.url || url);
				const method = String(opts.method || 'GET').toUpperCase();
				if (method === 'POST' && target === syncPath) {
					const response = await original(url, opts);
					window.__f3SyncHeld = true;
					await new Promise((resolve) => { window.__f3ReleaseSync = resolve; });
					return response;
				}
				return original(url, opts);
			};
		}, SYNC_PATH);
		const getsBeforeSync = (await d.calls()).filter((c) => c.method === 'GET' && c.url === `${CAP_PATH}/placement`).length;
		await placement.locator('[data-placement-act="sync"]').click();
		await page.waitForFunction(() => window.__f3SyncHeld === true, null, { timeout: 15000 });
		const busy = await page.locator('[data-placement-act="sync"]').evaluate((el) => ({ disabled: el.disabled, busy: el.getAttribute('aria-busy'), text: (el.textContent || '').trim() }));
		assert.equal(busy.disabled, true);
		assert.equal(busy.busy, 'true');
		assert.equal(busy.text, dict['caps.placement.syncing']);
		await page.evaluate(() => { window.__f3ReleaseSync(); });
		await page.waitForFunction((text) => {
			const sec = document.querySelector('#cap-body [data-sec="placement"]');
			const fb = sec && sec.querySelector('.cap-place-feedback.is-ok');
			const btn = sec && sec.querySelector('[data-placement-act="sync"]');
			return !!fb && (fb.textContent || '').includes(text) && !!btn && !btn.disabled && !btn.hasAttribute('aria-busy');
		}, dict['caps.placement.sync_ok'], { timeout: 15000 });
		await page.evaluate(() => {
			window.fetch = window.__f3PlacementFetch;
			delete window.__f3PlacementFetch;
			delete window.__f3SyncHeld;
			delete window.__f3ReleaseSync;
		});
		const syncCall = (await d.calls()).findLast((c) => c.method === 'POST' && c.url === SYNC_PATH);
		assert.ok(syncCall, 'sync button must POST placement/sync');
		assert.equal(syncCall.httpStatus, 200);
		const getsAfterSync = (await d.calls()).filter((c) => c.method === 'GET' && c.url === `${CAP_PATH}/placement`).length;
		assert.ok(getsAfterSync > getsBeforeSync, 'sync success must reload placement');
		d.check('placement sync: busy state clears and success feedback refreshes the card');

		await page.evaluate(() => { window.__f3Fault = '/placement/sync'; });
		await placement.locator('[data-placement-act="sync"]').click();
		await page.waitForFunction((prefix) => {
			const sec = document.querySelector('#cap-body [data-sec="placement"]');
			const fb = sec && sec.querySelector('.cap-place-feedback.is-error');
			const btn = sec && sec.querySelector('[data-placement-act="sync"]');
			return !!fb && (fb.textContent || '').startsWith(prefix) && !!btn && !btn.disabled && !btn.hasAttribute('aria-busy');
		}, dict['caps.placement.sync_failed'].split('{')[0], { timeout: 15000 });
		await page.evaluate(() => { window.__f3Fault = ''; });
		d.check('placement sync failure: error feedback shown and sync button returns to idle');

		await openEditor();
		assert.equal(await page.locator('#placement-mode-auto').isChecked(), true);
		await page.locator('#placement-tag-input').fill('conflict-tag');
		await page.locator('#placement-tag-add').click();
		assert.ok((await editorTags()).includes('conflict-tag'));
		const currentPlacement = await d.response(`${CAP_PATH}/placement`);
		assert.equal(currentPlacement.status, 200);
		const external = await d.response(`${CAP_PATH}/placement`, {
			apiVersion: 'anotify/v1',
			kind: 'CapabilityPlacement',
			metadata: { name: CAP, namespace: NS, resourceVersion: currentPlacement.body.metadata.resourceVersion },
			spec: { mode: 'auto', matchTags: ['prod'] },
		}, 'PUT');
		assert.equal(external.status, 200, `external placement update failed: ${external.status} ${JSON.stringify(external.body)}`);
		assert.deepEqual(external.body.spec.matchTags, ['prod']);
		await page.locator('#placement-submit').click();
		await page.waitForFunction(() => {
			const banner = document.getElementById('placement-banner');
			return !!banner && !banner.classList.contains('hidden');
		}, null, { timeout: 15000 });
		assert.ok((await page.locator('#placement-banner-title').innerText()).includes(dict['caps.placement.conflict_title']));
		assert.ok((await page.locator('#placement-banner-text').innerText()).includes(dict['caps.placement.conflict_desc']));
		const submitState = await page.locator('#placement-submit').evaluate((el) => ({ disabled: el.disabled, busy: el.getAttribute('aria-busy') }));
		assert.equal(submitState.disabled, false);
		assert.equal(submitState.busy, null);
		assert.equal(await page.locator('#placement-mode-auto').isChecked(), true);
		assert.ok((await editorTags()).includes('conflict-tag'));
		assert.equal(await page.locator('#placement-banner-actions [data-placement-act="reload"]').count(), 1);
		puts = await placementPuts();
		assert.equal(puts.length, 5);
		assert.equal(puts[4].httpStatus, 409);
		await page.locator('#placement-banner-actions [data-placement-act="reload"]').click();
		await page.waitForFunction(() => {
			const banner = document.getElementById('placement-banner');
			const tags = document.getElementById('placement-tags');
			const form = document.getElementById('placement-form-fields');
			const text = tags ? tags.textContent || '' : '';
			return !!banner && banner.classList.contains('hidden') && text.includes('prod') && !text.includes('conflict-tag') && !!form && !form.classList.contains('hidden');
		}, null, { timeout: 15000 });
		await page.locator('#placement-submit').click();
		await page.locator('#placement-modal').waitFor({ state: 'hidden', timeout: 15000 });
		await page.waitForFunction(() => {
			const sec = document.querySelector('#cap-body [data-sec="placement"]');
			const tags = sec && sec.querySelector('[data-placement-tags="auto"]');
			const rows = sec ? sec.querySelectorAll('[data-placement-row="matched"]') : [];
			return !!sec && sec.getAttribute('data-placement-mode') === 'auto' && !!tags && (tags.textContent || '').includes('prod') && rows.length === 1 && rows[0].getAttribute('data-node') === 'anode-1';
		}, null, { timeout: 15000 });
		puts = await placementPuts();
		assert.equal(puts.length, 6);
		assert.equal(puts[5].body.metadata.resourceVersion, external.body.metadata.resourceVersion);
		assert.deepEqual(puts[5].body.spec, { mode: 'auto', matchTags: ['prod'] });
		assert.deepEqual(await matched(), ['anode-1']);
		d.check('placement conflict: 409 preserves draft and clears busy, reload loads latest, save uses fresh rv');

		await openEditor();
		assert.equal(await page.locator('#placement-mode-auto').isChecked(), true);
		await page.locator('#placement-mode-manual').check();
		await page.waitForFunction(() => document.getElementById('placement-preview')?.getAttribute('data-placement-preview') === 'manual', null, { timeout: 15000 });
		lists = await previewLists();
		assert.ok(lists.remove.includes('anode-1'));
		assert.ok(lists.keep.includes(dict['caps.placement.preview_none']));
		assert.ok(lists.add.includes(dict['caps.placement.preview_none']));
		assert.equal(await page.locator('#placement-tags-field').evaluate((el) => el.classList.contains('hidden')), true);
		await page.locator('#placement-submit').click();
		await page.locator('#placement-modal').waitFor({ state: 'hidden', timeout: 15000 });
		await page.waitForFunction(() => {
			const sec = document.querySelector('#cap-body [data-sec="placement"]');
			return !!sec && sec.getAttribute('data-placement-status') === 'ready' && sec.getAttribute('data-placement-mode') === 'manual';
		}, null, { timeout: 15000 });
		puts = await placementPuts();
		assert.equal(puts.length, 7);
		assert.equal(puts[6].body.metadata.resourceVersion, responseOf(puts[5]).metadata.resourceVersion);
		assert.deepEqual(puts[6].body.spec, { mode: 'manual', matchTags: [] });
		assert.equal(await placement.locator('[data-placement-act="sync"]').count(), 0);
		assert.equal(await placement.locator('[data-placement-tags="auto"]').count(), 0);
		assert.equal(await page.locator('#cap-actions [data-act="deploy"]').count(), 1);
		assert.ok((await placement.innerText()).includes(dict['caps.placement.manual_desc']));
		const finalPlacement = await d.response(`${CAP_PATH}/placement`);
		assert.equal(finalPlacement.status, 200);
		assert.equal(finalPlacement.body.spec.mode, 'manual');
		assert.deepEqual(finalPlacement.body.spec.matchTags, []);
		d.check('placement manual switch: preview removes matched nodes and save restores manual card with deploy entry');
	} finally {
		for (const node of held) node.close();
	}
}
