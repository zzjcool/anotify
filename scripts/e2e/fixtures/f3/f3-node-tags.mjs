import assert from 'node:assert/strict';

const NS = 'default';
const NODE = 'anode-1';
const NEW_NODE = 'f3-tagged-node';

export async function nodeTags(d) {
	const { page } = d;
	await d.goto('nodes', `namespace=${NS}`, 'en');
	const dict = await page.evaluate(() => Object.assign({}, window.AnotifyI18n || {}));
	const initialTags = ['build', 'prod'];
	const before = await d.response(`/v1/nodes/${NODE}`);
	assert.equal(before.status, 200, `node fixture read failed: ${before.status}`);
	if (!d.mock) {
		const patched = await d.response(`/v1/nodes/${NODE}`, {
			apiVersion: 'anotify/v1',
			kind: 'Node',
			metadata: { resourceVersion: before.body.metadata.resourceVersion },
			spec: { tags: initialTags },
		}, 'PATCH');
		assert.equal(patched.status, 200, `node tags fixture patch failed: ${patched.status} ${JSON.stringify(patched.body)}`);
	}
	const seeded = await d.response(`/v1/nodes/${NODE}`);
	assert.deepEqual(seeded.body.spec.tags, initialTags);

	await page.locator('#node-register-btn').click();
	await page.locator('#reg-name').waitFor({ state: 'visible', timeout: 15000 });
	await page.locator('#reg-name').fill(NEW_NODE);
	await page.locator('#reg-tags-input').fill('Bad Tag');
	await page.locator('#reg-tags-input').press('Enter');
	await page.waitForFunction(() => !document.getElementById('reg-tags-error').hidden, null, { timeout: 15000 });
	assert.equal((await page.locator('#reg-tags-error').innerText()).trim(), dict['nodes.v4.wizard_tags_invalid']);
	assert.equal(await page.locator('#reg-tags-list .wg-tag').count(), 0);
	await page.locator('#reg-tags-input').fill('');
	await page.waitForFunction(() => document.getElementById('reg-tags-error').hidden, null, { timeout: 15000 });

	await page.locator('#reg-tags-input').fill('e2e-gpu');
	await page.locator('#reg-tags-input').press('Enter');
	await page.locator('#reg-tags-list .wg-tag[data-tag="e2e-gpu"]').waitFor({ state: 'visible', timeout: 15000 });
	assert.equal(await page.locator('#reg-tags-input').inputValue(), '');
	await page.locator('#reg-tags-input').fill('zone-7');
	await page.locator('#reg-tags-add').click();
	await page.locator('#reg-tags-list .wg-tag[data-tag="zone-7"]').waitFor({ state: 'visible', timeout: 15000 });

	await page.locator('#reg-tags-input').fill('e2e-gpu');
	await page.locator('#reg-tags-add').click();
	await page.waitForFunction(() => !document.getElementById('reg-tags-error').hidden, null, { timeout: 15000 });
	assert.equal((await page.locator('#reg-tags-error').innerText()).trim(), dict['nodes.v4.tags_duplicate'].replace('{tag}', 'e2e-gpu'));
	await page.locator('#reg-tags-input').fill('');
	await page.locator('#reg-tags-list .wg-tag[data-tag="zone-7"]').click();
	assert.equal(await page.locator('#reg-tags-list .wg-tag[data-tag="zone-7"]').count(), 0);
	await page.locator('#reg-tags-input').fill('zone-7');
	await page.locator('#reg-tags-input').press('Enter');
	await page.locator('#reg-tags-list .wg-tag[data-tag="zone-7"]').waitFor({ state: 'visible', timeout: 15000 });

	await page.locator('#reg-submit').click();
	await page.waitForFunction(() => (window.__f3Calls || []).some((c) => c.method === 'POST' && c.url === '/v1/nodes' && c.httpStatus === 201 && c.settled === true), null, { timeout: 20000 });
	await page.waitForFunction(() => (document.getElementById('reg-token')?.textContent || '').length > 0, null, { timeout: 15000 });
	const nodePost = (await d.calls()).findLast((c) => c.method === 'POST' && c.url === '/v1/nodes');
	assert.deepEqual(nodePost.body.spec.tags, ['e2e-gpu', 'zone-7']);
	const created = await d.response(`/v1/nodes/${NEW_NODE}`);
	assert.equal(created.status, 200);
	assert.deepEqual(created.body.spec.tags, ['e2e-gpu', 'zone-7']);
	await page.locator('#reg-close').click();
	await page.waitForFunction(() => (document.getElementById('reg-token')?.textContent || '') === '', null, { timeout: 15000 });

	const newRow = page.locator(`[data-node="${NEW_NODE}"]`);
	await newRow.waitFor({ state: 'visible', timeout: 15000 });
	assert.equal(await newRow.locator('.nd-tag[data-tag="e2e-gpu"]').count(), 1);
	assert.equal(await newRow.locator('.nd-tag[data-tag="zone-7"]').count(), 1);
	await newRow.locator('.nd-tag[data-tag="e2e-gpu"]').click();
	assert.equal(await page.locator('#nodes-search').inputValue(), 'e2e-gpu');
	await page.waitForFunction(() => {
		const rows = document.querySelectorAll('#nodes-list [data-node]');
		return rows.length === 1 && rows[0].getAttribute('data-node') === 'f3-tagged-node';
	}, null, { timeout: 15000 });
	await page.locator('#nodes-search').fill('');
	await page.waitForFunction(() => document.querySelectorAll('#nodes-list [data-node]').length > 1, null, { timeout: 15000 });
	d.check('node tags: wizard validates and logs tags, creates tagged node, list shows/filters tags');

	await d.goto('node', `namespace=${NS}&id=${NODE}`, 'en');
	await page.waitForFunction(() => {
		const body = document.getElementById('node-body');
		return !!body && !body.hidden && document.querySelectorAll('#node-tags-chips .nd-tag').length > 0;
	}, null, { timeout: 15000 });
	const chipTags = () => page.locator('#node-tags-chips .nd-tag').evaluateAll((els) => els.map((el) => el.getAttribute('data-tag')));
	assert.deepEqual(await chipTags(), initialTags);
	assert.equal(await page.locator('#node-tags-save').isDisabled(), true);

	await page.locator('#node-tags-input').fill('Bad Tag');
	await page.locator('#node-tags-input').press('Enter');
	await page.waitForFunction(() => !document.getElementById('node-tags-error').hidden, null, { timeout: 15000 });
	assert.equal((await page.locator('#node-tags-error').innerText()).trim(), dict['nodes.v4.tags_err_shape']);
	assert.equal(await page.locator('#node-tags-input').getAttribute('aria-invalid'), 'true');
	assert.deepEqual(await chipTags(), initialTags);
	await page.locator('#node-tags-input').press('Escape');
	await page.waitForFunction(() => document.getElementById('node-tags-error').hidden, null, { timeout: 15000 });
	assert.equal(await page.locator('#node-tags-input').getAttribute('aria-invalid'), null);

	await page.locator('#node-tags-input').fill('build');
	await page.locator('#node-tags-input').press('Enter');
	await page.waitForFunction(() => !document.getElementById('node-tags-error').hidden, null, { timeout: 15000 });
	assert.equal((await page.locator('#node-tags-error').innerText()).trim(), dict['nodes.v4.tags_err_dup']);
	assert.deepEqual(await chipTags(), initialTags);

	await page.locator('#node-tags-input').fill('gpu');
	await page.locator('#node-tags-input').press('Enter');
	await page.locator('#node-tags-chips .nd-tag[data-tag="gpu"]').waitFor({ state: 'visible', timeout: 15000 });
	assert.equal(await page.locator('#node-tags-save').isDisabled(), false);
	assert.equal((await page.locator('#node-tags-state').innerText()).trim(), dict['nodes.v4.tags_dirty']);
	await page.locator('#node-tags-input').fill('team-a,team-b');
	await page.locator('#node-tags-chips .nd-tag[data-tag="team-a"]').waitFor({ state: 'visible', timeout: 15000 });
	assert.equal(await page.locator('#node-tags-input').inputValue(), 'team-b');
	await page.locator('#node-tags-input').press('Enter');
	await page.locator('#node-tags-chips .nd-tag[data-tag="team-b"]').waitFor({ state: 'visible', timeout: 15000 });
	assert.equal(await page.locator('#node-tags-input').inputValue(), '');
	await page.locator('#node-tags-chips .nd-tag[data-tag="build"]').click();
	const expectedTags = ['prod', 'gpu', 'team-a', 'team-b'];
	assert.deepEqual(await chipTags(), expectedTags);

	await page.locator('#node-tags-save').click();
	await page.waitForFunction((path) => (window.__f3Calls || []).some((c) => c.method === 'PUT' && c.url === path && c.httpStatus === 200 && c.settled === true), `/v1/nodes/${NODE}/yaml`, { timeout: 20000 });
	await page.waitForFunction((text) => (document.getElementById('node-tags-state')?.textContent || '').includes(text), dict['nodes.v4.tags_saved'], { timeout: 15000 });
	assert.equal(await page.locator('#node-tags-save').isDisabled(), true);
	assert.equal((await page.locator('#node-tags-error').innerText()).trim(), '');
	const yamlPut = (await d.calls()).findLast((c) => c.method === 'PUT' && c.url === `/v1/nodes/${NODE}/yaml`);
	assert.ok(String(yamlPut.body.yaml).includes('tags:'));
	const saved = await d.response(`/v1/nodes/${NODE}`);
	assert.deepEqual(saved.body.spec.tags, expectedTags);
	d.check('node tags: detail validates input, edits chips, saves through YAML only, and clears dirty state');

	await d.goto('node', `namespace=${NS}&id=${NODE}`, 'en');
	await page.waitForFunction(() => {
		const body = document.getElementById('node-body');
		return !!body && !body.hidden && document.querySelectorAll('#node-tags-chips .nd-tag').length > 0;
	}, null, { timeout: 15000 });
	assert.deepEqual(await chipTags(), expectedTags);
	const yamlText = await page.locator('#node-yaml-text').innerText();
	for (const tag of expectedTags) assert.ok(yamlText.includes(tag), `saved YAML missing tag ${tag}`);
	await page.setViewportSize({ width: 390, height: 844 });
	await d.clean('node-tags-mobile');
	d.check('node tags: saved tags persist across reload, survive in YAML, and fit 390px without overflow');
}
