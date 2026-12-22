import assert from 'node:assert/strict';
import { acceptDialog, dismissDialog } from './f3-dialogs.mjs';

const NS = 'default';
const NODE = 'anode-1';
const CLI = `/v1/nodes/${NODE}/cli-access`;

export async function nodeCliAccess(d) {
	const { page } = d;
	await d.goto('node', `namespace=${NS}&id=${NODE}`, 'en');
	const dict = await page.evaluate(() => Object.assign({}, window.AnotifyI18n || {}));
	const waitText = (id, text) => page.waitForFunction(([id, text]) => (document.getElementById(id)?.textContent || '').includes(text), [id, text], { timeout: 15000 });
	const waitHidden = (id, hidden) => page.waitForFunction(([id, hidden]) => {
		const el = document.getElementById(id);
		return !!el && el.hidden === hidden;
	}, [id, hidden], { timeout: 15000 });
	const putCalls = async () => (await d.calls()).filter((c) => c.method === 'PUT' && c.url === CLI);
	await page.waitForFunction(() => document.querySelector('[data-node-cli-body]')?.hidden === false, null, { timeout: 15000 });
	assert.equal(await page.locator('[data-node-cli-enabled]').isChecked(), false);
	assert.equal(await page.locator('[data-node-cli-options]').isVisible(), false);
	assert.equal(await page.locator('#node-cli-save').isDisabled(), true);
	assert.equal(await page.locator('#node-cli-rotate').isDisabled(), true);
	assert.ok((await page.locator('[data-node-cli-status]').innerText()).includes(dict['nodes.v4.cli_status_issued_no']));
	assert.equal(await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="default"]').count(), 1);
	assert.equal(await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="*"]').count(), 0);
	assert.equal(await page.locator('[data-node-cli-scope="console:read"]').count(), 1);
	assert.equal(await page.locator('[data-node-cli-scope="console:write"]').count(), 1);

	await page.locator('[data-node-cli-enabled]').check();
	await waitHidden('node-cli-options', false);
	assert.equal(await page.locator('#node-cli-ns-none').isVisible(), false, 'namespaces exist so the empty state is hidden');
	const cardText = await page.locator('#node-cli-card').innerText();
	assert.ok(cardText.includes('console:read') && cardText.includes('console:write'));
	assert.equal(/\badmin\b/i.test(cardText), false, 'CLI card must not offer admin scope');
	assert.equal(await page.locator('#node-cli-ns-empty').isVisible(), true);
	await page.locator('#node-cli-save').click();
	await waitText('node-cli-state', dict['nodes.v4.cli_err_scope_empty']);
	assert.equal((await putCalls()).length, 0, 'empty scope must not send PUT');
	await page.locator('[data-node-cli-scope="console:read"]').check();
	await page.locator('#node-cli-save').click();
	await waitText('node-cli-state', dict['nodes.v4.cli_err_namespace_empty']);
	await waitHidden('node-cli-ns-error', false);
	assert.equal(await page.locator('#node-cli-ns-error').innerText(), dict['nodes.v4.cli_err_namespace_empty']);
	assert.equal((await putCalls()).length, 0, 'empty namespace must not send PUT');

	await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="default"]').check();
	await page.waitForFunction(() => !document.getElementById('node-cli-save').disabled, null, { timeout: 15000 });
	await page.locator('#node-cli-save').click();
	await page.waitForFunction((path) => (window.__f3Calls || []).some((c) => c.method === 'PUT' && c.url === path && c.httpStatus === 200 && c.settled === true), CLI, { timeout: 20000 });
	await waitText('node-cli-state', dict['nodes.v4.cli_saved']);
	const put1 = (await putCalls()).findLast((c) => c.httpStatus === 200);
	assert.equal(put1.body.apiVersion, 'anotify/v1');
	assert.equal(put1.body.kind, 'NodeCLIAccess');
	assert.equal(put1.body.metadata.name, NODE);
	assert.ok(put1.body.metadata.resourceVersion);
	assert.deepEqual(put1.body.spec, { enabled: true, scopes: ['console:read'], namespaces: [NS] });
	assert.equal(put1.result.status.credentialIssued, true);
	assert.equal(put1.result.status.credentialVersion, 1);
	assert.ok(put1.result.status.rotatedAt);
	assert.equal(/secret|hash|token/i.test(JSON.stringify(put1.result)), false, 'enable response must not leak credential material');
	const status1 = await page.locator('[data-node-cli-status]').innerText();
	assert.ok(status1.includes(dict['nodes.v4.cli_status_issued_yes']));
	assert.ok(status1.includes('1'));
	assert.equal(await page.locator('#node-cli-save').isDisabled(), true);
	assert.equal(await page.locator('#node-cli-rotate').isDisabled(), false);
	assert.equal(/ant_sa_|credentialHash|secret/i.test(await page.locator('#node-cli-card').innerText()), false, 'card must not show plaintext or hash');
	d.check('node cli: disabled initial state, local validation, enable save shows issued status without secrets');

	await dismissDialog(page, () => page.locator('#node-cli-rotate').click());
	assert.equal((await d.calls()).some((c) => c.method === 'POST' && c.url === CLI + '/rotate'), false, 'cancel rotate must not send POST');
	const rotateDialog = await acceptDialog(page, () => page.locator('#node-cli-rotate').click());
	assert.ok(rotateDialog.includes(NODE) && rotateDialog.includes(dict['nodes.v4.cli_rotate_confirm']));
	await page.waitForFunction((path) => (window.__f3Calls || []).some((c) => c.method === 'POST' && c.url === path && c.httpStatus === 200 && c.settled === true), CLI + '/rotate', { timeout: 20000 });
	await waitText('node-cli-state', dict['nodes.v4.cli_rotate_done'].replace('{version}', '2'));
	const rotateCall = (await d.calls()).findLast((c) => c.method === 'POST' && c.url === CLI + '/rotate');
	assert.equal(rotateCall.result.status.credentialVersion, 2);
	assert.equal(/secret|hash|token/i.test(JSON.stringify(rotateCall.result)), false, 'rotate response must not leak credential material');
	assert.ok((await page.locator('[data-node-cli-status]').innerText()).includes('2'));
	d.check('node cli: rotate requires confirmation and bumps credential version');

	const current = await d.response(CLI);
	assert.equal(current.status, 200);
	const concurrent = await d.response(CLI, {
		apiVersion: 'anotify/v1',
		kind: 'NodeCLIAccess',
		metadata: { name: NODE, resourceVersion: current.body.metadata.resourceVersion },
		spec: { enabled: true, scopes: ['console:write'], namespaces: ['prod'] },
	}, 'PUT');
	assert.equal(concurrent.status, 200, JSON.stringify(concurrent.body));
	assert.equal(concurrent.body.status.credentialVersion, 2, 'enabled update must not rotate credential');
	await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="prod"]').check();
	await page.locator('#node-cli-save').click();
	await waitText('node-cli-state', dict['nodes.v4.stale']);
	await page.waitForFunction(() => document.getElementById('node-cli-state')?.dataset.reason === 'resource_version_conflict', null, { timeout: 15000 });
	assert.equal(await page.locator('[data-node-cli-enabled]').isChecked(), true);
	assert.equal(await page.locator('[data-node-cli-scope="console:read"]').isChecked(), true, '409 must keep draft scope');
	assert.equal(await page.locator('[data-node-cli-scope="console:write"]').isChecked(), false);
	assert.equal(await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="default"]').isChecked(), true, '409 must keep draft namespaces');
	assert.equal(await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="prod"]').isChecked(), true);
	await waitHidden('node-cli-current', false);
	const currentText = await page.locator('#node-cli-current').innerText();
	assert.ok(currentText.includes('console:write') && currentText.includes('prod'), currentText);
	assert.equal(await page.locator('#node-cli-reload').isVisible(), true);
	assert.equal(await page.locator('#node-cli-save').isDisabled(), false, '409 must release busy and keep retry available');
	const conflictsBefore = (await d.calls()).filter((c) => c.method === 'PUT' && c.url === CLI && c.httpStatus === 409).length;
	await page.locator('#node-cli-save').click();
	await page.waitForFunction(([path, count]) => (window.__f3Calls || []).filter((c) => c.method === 'PUT' && c.url === path && c.httpStatus === 409 && c.settled === true).length >= count, [CLI, conflictsBefore + 1], { timeout: 20000 });
	const stillConcurrent = await d.response(CLI);
	assert.deepEqual(stillConcurrent.body.spec.scopes, ['console:write'], 'saving again before reload must not overwrite the concurrent change');
	assert.deepEqual(stillConcurrent.body.spec.namespaces, ['prod']);
	assert.equal(await page.locator('[data-node-cli-enabled]').isChecked(), true, 'second 409 keeps the enabled draft');
	assert.equal(await page.locator('[data-node-cli-scope="console:read"]').isChecked(), true, 'second 409 keeps the draft scope');
	assert.equal(await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="default"]').isChecked(), true, 'second 409 keeps the draft namespaces');
	assert.equal(await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="prod"]').isChecked(), true);
	d.check('node cli: 409 keeps draft intact and shows current values with reload action');

	await page.locator('#node-cli-reload').click();
	await waitHidden('node-cli-current', true);
	assert.equal(await page.locator('[data-node-cli-scope="console:read"]').isChecked(), false);
	assert.equal(await page.locator('[data-node-cli-scope="console:write"]').isChecked(), true);
	assert.equal(await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="default"]').isChecked(), false);
	assert.equal(await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="prod"]').isChecked(), true);
	assert.equal(await page.locator('#node-cli-save').isDisabled(), true);
	await page.locator('[data-node-cli-scope="console:read"]').check();
	await page.locator('#node-cli-save').click();
	await waitText('node-cli-state', dict['nodes.v4.cli_saved']);
	const retryPut = (await putCalls()).findLast((c) => c.httpStatus === 200);
	assert.equal(retryPut.body.metadata.resourceVersion, concurrent.body.metadata.resourceVersion);
	assert.deepEqual(retryPut.body.spec.scopes.slice().sort(), ['console:read', 'console:write']);
	assert.deepEqual(retryPut.body.spec.namespaces, ['prod']);
	d.check('node cli: reload adopts current server values and retry saves with latest resourceVersion');

	await page.setViewportSize({ width: 390, height: 844 });
	await d.clean('node-cli-mobile');
	await page.setViewportSize({ width: 1440, height: 900 });

	await page.locator('[data-node-cli-enabled]').uncheck();
	await waitHidden('node-cli-options', true);
	const putsBeforeCancel = (await putCalls()).length;
	const disableDialog = await dismissDialog(page, () => page.locator('#node-cli-save').click());
	assert.ok(disableDialog.includes(dict['nodes.v4.cli_disable_title']));
	assert.equal((await putCalls()).length, putsBeforeCancel, 'cancel disable must not send PUT');
	assert.equal(await page.locator('[data-node-cli-enabled]').isChecked(), false, 'cancel disable keeps draft');
	const disableDialog2 = await acceptDialog(page, () => page.locator('#node-cli-save').click());
	assert.ok(disableDialog2.includes(dict['nodes.v4.cli_disable_confirm']));
	await waitText('node-cli-state', dict['nodes.v4.cli_saved']);
	const disabledPut = (await putCalls()).findLast((c) => c.httpStatus === 200);
	assert.equal(disabledPut.body.spec.enabled, false);
	assert.equal(await page.locator('#node-cli-rotate').isDisabled(), true);
	assert.equal(await page.locator('[data-node-cli-options]').isVisible(), false);
	const status2 = await page.locator('[data-node-cli-status]').innerText();
	assert.ok(status2.includes(dict['nodes.v4.cli_status_issued_no']));
	assert.ok(status2.includes('2'));
	const afterDisable = await d.response(CLI);
	assert.equal(afterDisable.body.spec.enabled, false);
	assert.equal(afterDisable.body.status.credentialIssued, false);
	assert.equal(afterDisable.body.status.credentialVersion, 2);
	assert.equal(/secret|hash|token/i.test(JSON.stringify(afterDisable.body)), false);
	d.check('node cli: disable confirmation revokes credential, disables rotate, and leaves version history');

	await d.goto('node', `namespace=${NS}&id=${NODE}`, 'en');
	await page.waitForFunction(() => document.querySelector('[data-node-cli-body]')?.hidden === false, null, { timeout: 15000 });
	assert.equal(await page.locator('[data-node-cli-enabled]').isChecked(), false);
	assert.ok((await page.locator('[data-node-cli-status]').innerText()).includes(dict['nodes.v4.cli_status_issued_no']));
	assert.equal(await page.locator('#node-cli-rotate').isDisabled(), true);
	d.check('node cli: persisted disabled state reloads with truthful status');

	await page.locator('[data-node-cli-enabled]').check();
	await waitHidden('node-cli-options', false);
	await page.locator('[data-node-cli-scope="console:write"]').uncheck();
	const putsBeforeReset = (await putCalls()).length;
	const resetCancel = await dismissDialog(page, () => page.locator('#node-cli-reset').click());
	assert.ok(resetCancel.includes(dict['nodes.v4.cli_reset_confirm']));
	assert.equal(await page.locator('[data-node-cli-enabled]').isChecked(), true, 'cancel reset keeps the draft');
	assert.equal(await page.locator('[data-node-cli-scope="console:write"]').isChecked(), false);
	const resetDialog = await acceptDialog(page, () => page.locator('#node-cli-reset').click());
	assert.ok(resetDialog.includes(dict['nodes.v4.cli_reset_confirm']));
	assert.equal(await page.locator('[data-node-cli-enabled]').isChecked(), false, 'reset restores the server state');
	assert.equal(await page.locator('[data-node-cli-scope="console:read"]').isChecked(), true);
	assert.equal(await page.locator('[data-node-cli-scope="console:write"]').isChecked(), true);
	assert.equal(await page.locator('[data-node-cli-namespaces] input[data-node-cli-ns="prod"]').isChecked(), true);
	assert.equal(await page.locator('#node-cli-save').isDisabled(), true);
	assert.equal((await putCalls()).length, putsBeforeReset, 'reset must not send PUT');
	d.check('node cli: reset requires confirmation and discards the draft without writing');
}
