/* 命名空间列表页的纯逻辑（#631）；判据由 scripts/namespace-list.test.mjs 直接跑源码钉住。 */
(function (root) {
	'use strict';

	var BLOCKER_RE = /^([a-z][a-z0-9_]*)=(\d+)$/;
	var UNREAPED_RE = /^unreaped executions=(\d+), busy\/unknown namespace ledger=(\d+);/;
	var RETAINED_RE = /^retained references owned by another namespace/;

	function guardText(text, t) {
		var unreaped = UNREAPED_RE.exec(text);
		if (unreaped) {
			return t('namespaces.v4.delete_blocked_unreaped', { n: unreaped[1], m: unreaped[2] });
		}
		if (RETAINED_RE.test(text)) return t('namespaces.v4.delete_blocked_retained');
		return '';
	}

	function blockersOf(causes, t) {
		var out = [];
		var list = Array.isArray(causes) ? causes : [];
		for (var i = 0; i < list.length; i++) {
			var text = String((list[i] && list[i].message) || '');
			var matched = BLOCKER_RE.exec(text);
			if (matched) {
				var key = 'col_' + matched[1], label = t('namespaces.v4.' + key);
				out.push({
					label: matched[1],
					text: (label === 'namespaces.v4.' + key ? matched[1] : label) + ' ' + matched[2],
				});
				continue;
			}
			var guard = guardText(text, t);
			if (guard) out.push({ label: '', text: guard });
			else if (text) out.push({ label: '', text: t('namespaces.v4.delete_blocked_unknown'), raw: text });
		}
		return out;
	}

	/* tasks/deployments 的列表在 node.html，但那边必须先有 ?id=：从列表页过不去就不给按钮
	   （弹层里说明走级联删除）。认不出的 label 同样不给目标 —— 不拿 sources.html 兜底猜。 */
	var CLEANUP_PAGE = {
		capabilities: 'capabilities.html',
		sources: 'sources.html',
		playbooks: 'playbooks.html',
		events: 'events.html',
	};

	function cleanupTarget(blockers) {
		var list = Array.isArray(blockers) ? blockers : [];
		for (var i = 0; i < list.length; i++) {
			var page = CLEANUP_PAGE[list[i] && list[i].label];
			if (page) return page;
		}
		return '';
	}

	function nextScope(names, deleted) {
		var rest = (Array.isArray(names) ? names : []).filter(function (name) {
			return name !== deleted;
		});
		if (rest.indexOf('default') >= 0) return 'default';
		return rest.length ? String(rest[0]) : '';
	}

	function renameBody(resource, displayName) {
		var meta = (resource && resource.metadata) || {};
		return {
			apiVersion: 'anotify/v1',
			kind: 'Namespace',
			metadata: {
				name: meta.name || '',
				resourceVersion: meta.resourceVersion || '',
				displayName: String(displayName == null ? '' : displayName).trim(),
			},
			spec: {},
		};
	}

	function errorText(err, t) {
		var reason = String((err && err.reason) || '');
		if (reason === 'resource_version_conflict') return t('namespaces.v4.stale');
		if (reason === 'Conflict') return t('namespaces.v4.delete_blocked_generic');
		return t('common.request_failed');
	}

	root.AnotifyNamespaceList = {
		blockersOf: blockersOf,
		cleanupTarget: cleanupTarget,
		nextScope: nextScope,
		renameBody: renameBody,
		errorText: errorText,
		CLEANUP_PAGE: CLEANUP_PAGE,
	};
	if (typeof module !== 'undefined' && module.exports) module.exports = root.AnotifyNamespaceList;
})(typeof window !== 'undefined' ? window : globalThis);
