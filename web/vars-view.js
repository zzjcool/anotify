(function (root) {
	'use strict';

	var COLS = [
		{ cls: 'vars-col-name', key: 'vars_col_name' },
		{ cls: 'vars-col-value', key: 'vars_col_value' },
		{ cls: 'vars-col-source', key: 'vars_col_source' },
		{ cls: 'vars-col-used', key: 'vars_col_used' },
		{ cls: 'vars-col-ops', key: 'vars_col_ops' },
	];

	function el(tag, cls, text) {
		var node = root.document.createElement(tag);
		if (cls) node.className = cls;
		if (text != null) node.textContent = text;
		return node;
	}

	function logic(view) {
		return view.VT || root.AnotifyVars;
	}

	function errText(reason) {
		return root.Anotify.t('nodes.v4.vars_err_' + reason);
	}

	function sourceLabel(t, src) {
		if (src === 'local') return t('vars_source_local');
		if (src === 'node') return t('vars_source_node');
		if (src === 'namespace') return t('vars_source_namespace');
		return '—';
	}

	function action(t, key, act, onclick) {
		var button = el('button', 'btn btn-ghost btn-sm', t(key));
		button.type = 'button';
		button.dataset.act = act;
		button.onclick = onclick;
		return button;
	}

	function markDirty(view) {
		view.markDirty();
	}

	function valueCell(view, row) {
		var t = view.t;
		var cell = el('td', 'vars-value');
		cell.dataset.label = t('vars_col_value');
		cell.dataset.value = row.value == null ? '' : row.value;
		cell.textContent = row.value == null ? t('vars_missing_value') : row.value;
		var overridden = row.overridden || [];
		for (var i = 0; i < overridden.length; i++) {
			var over = overridden[i];
			var box = el('div', 'vars-overridden');
			box.appendChild(el('s', null, over.value));
			var key = over.source === 'namespace' ? 'vars_overridden_namespace' : 'vars_overridden_node';
			box.appendChild(el('span', 'vars-hint is-warn', t(key).replace('{source}', sourceLabel(t, row.source))));
			cell.appendChild(box);
		}
		return cell;
	}

	function plainRow(view, row) {
		var t = view.t;
		var tr = el('tr');
		tr.dataset.key = row.name;
		tr.dataset.source = row.source || '';
		tr.dataset.missing = String(!!row.missing);
		if (row.deleted) tr.dataset.deleted = 'true';
		var name = el('td', 'vars-name', row.name);
		name.dataset.label = t('vars_col_name');
		tr.appendChild(name);
		tr.appendChild(valueCell(view, row));
		var source = el('td', 'vars-source');
		source.dataset.label = t('vars_col_source');
		source.appendChild(el('span', 'badge ' + (row.source ? 'badge-neutral' : 'badge-error'), row.source ? sourceLabel(t, row.source) : '—'));
		tr.appendChild(source);
		var used = el('td', 'vars-used');
		used.dataset.label = t('vars_col_used');
		if (row.missing) used.appendChild(el('span', 'badge badge-error', '⚠ ' + t('vars_required_badge')));
		var usedBy = row.usedBy || [];
		if (usedBy.length) {
			used.appendChild(el('span', null, t('vars_used_by_n').replace('{n}', String(usedBy.length))));
			used.appendChild(el('span', 'vars-hint', usedBy.join(' · ')));
		} else if (!row.missing) used.appendChild(el('span', 'vars-hint', '—'));
		tr.appendChild(used);
		var ops = el('td', 'vars-ops');
		ops.dataset.label = t('vars_col_ops');
		if (row.deleted) {
			ops.appendChild(action(t, 'vars_undo', 'vars-undo', function () {
				row.deleted = false;
				markDirty(view);
				render(view);
			}));
		} else if (row.locked) {
			ops.appendChild(el('span', 'vars-hint', t('vars_locked_local')));
		} else {
			ops.appendChild(action(t, row.missing ? 'vars_fill' : 'vars_edit', row.missing ? 'vars-fill' : 'vars-edit', function () {
				view.editing = row;
				render(view);
			}));
			if (row.owned) {
				ops.appendChild(action(t, 'vars_delete', 'vars-delete', function () {
					if (row.isNew) view.rows = view.rows.filter(function (item) { return item !== row; });
					else row.deleted = true;
					markDirty(view);
					render(view);
				}));
			} else if (!row.missing) {
				var hintKey = row.shadowed ? 'vars_shadowed' : 'vars_other_layer';
				ops.appendChild(el('span', 'vars-hint', t(hintKey).replace('{source}', sourceLabel(t, row.source))));
			}
		}
		tr.appendChild(ops);
		return tr;
	}

	function editorRow(view, row) {
		var t = view.t;
		var VT = logic(view);
		var tr = el('tr');
		tr.dataset.editing = 'true';
		tr.dataset.key = row.name || '';
		var nameCell = el('td', 'vars-name');
		nameCell.dataset.label = t('vars_col_name');
		var nameInput = el('input', 'input');
		nameInput.value = row.name || '';
		nameInput.dataset.field = 'name';
		nameInput.setAttribute('list', view.suggestId);
		nameInput.setAttribute('aria-label', t('vars_col_name'));
		nameCell.appendChild(nameInput);
		var valueCellHost = el('td', 'vars-value');
		valueCellHost.dataset.label = t('vars_col_value');
		var valueInput = el('input', 'input');
		valueInput.value = row.value == null ? '' : row.value;
		valueInput.dataset.field = 'value';
		valueInput.setAttribute('aria-label', t('vars_col_value'));
		valueCellHost.appendChild(valueInput);
		var hint = el('span', 'vars-hint');
		var hintCell = el('td', 'vars-used');
		hintCell.colSpan = 2;
		hintCell.appendChild(hint);
		var apply = action(t, 'vars_apply', 'vars-apply', function () {
			applyEdit(view, row, nameInput.value.trim(), valueInput.value);
		});
		var cancel = action(t, 'vars_cancel', 'vars-cancel', function () {
			view.editing = null;
			render(view);
		});
		var acts = el('div', 'vars-editor-acts');
		acts.append(apply, cancel);
		var ops = el('td', 'vars-ops');
		ops.appendChild(acts);
		var update = function () {
			var name = nameInput.value.trim();
			var reason = VT.checkVarName(name);
			var impact = name !== row.name ? VT.renameImpact(view.rows, row.name) : 0;
			var text = '';
			var warn = false;
			if (reason) {
				text = errText(reason);
				warn = true;
			} else if (impact) {
				text = t('vars_rename_impact').replace('{n}', String(impact)).replace('{name}', row.name);
				warn = true;
			} else if (row.shadowed) {
				text = t('vars_shadowed').replace('{source}', sourceLabel(t, row.source));
				warn = true;
			}
			hint.textContent = text;
			hint.classList.toggle('is-warn', warn);
			apply.disabled = !!reason || valueInput.value === '' || (!!name && name !== row.name && view.rows.some(function (item) {
				return item !== row && !item.deleted && item.name === name;
			}));
		};
		nameInput.oninput = update;
		valueInput.oninput = update;
		update();
		tr.append(nameCell, valueCellHost, hintCell, ops);
		return tr;
	}

	function applyEdit(view, row, name, value) {
		var t = view.t;
		var VT = logic(view);
		var reason = VT.checkVarName(name);
		if (reason) return view.setState(errText(reason), true);
		if (value === '') return view.setState(errText('value'), true);
		if (name !== row.name && view.rows.some(function (item) { return item !== row && !item.deleted && item.name === name; })) {
			return view.setState(errText('dup'), true);
		}
		var from = row.name;
		var renamed = name !== row.name;
		row.name = name;
		row.value = value;
		row.missing = false;
		row.locked = false;
		row.owned = true;
		row.usedBy = (view.required() || {})[name] || (renamed ? [] : row.usedBy);
		view.editing = null;
		markDirty(view);
		render(view);
		view.setState(renamed
			? t('vars_renamed').replace('{from}', from || '—').replace('{to}', name)
			: t('vars_updated').replace('{name}', name));
	}

	function render(view) {
		var t = view.t;
		var VT = logic(view);
		if (view.suggest) {
			var names = VT.suggestNames(view.rows, view.required() || {});
			view.suggest.replaceChildren.apply(view.suggest, names.map(function (name) {
				var option = el('option');
				option.value = name;
				return option;
			}));
		}
		view.host.replaceChildren();
		if (!view.rows.length) {
			view.host.appendChild(el('div', 'c2-note', t('none')));
		} else {
			var table = el('table', 'vars-table');
			var cols = el('colgroup');
			for (var c = 0; c < COLS.length; c++) cols.appendChild(el('col', COLS[c].cls));
			table.appendChild(cols);
			var thead = el('thead');
			var head = el('tr');
			for (var h = 0; h < COLS.length; h++) head.appendChild(el('th', null, t(COLS[h].key)));
			thead.appendChild(head);
			table.appendChild(thead);
			var body = el('tbody');
			for (var i = 0; i < view.rows.length; i++) {
				var row = view.rows[i];
				body.appendChild(row === view.editing ? editorRow(view, row) : plainRow(view, row));
			}
			table.appendChild(body);
			view.host.appendChild(table);
		}
		if (view.missingHost) {
			var missing = view.rows.filter(function (row) { return row.missing; }).length;
			view.missingHost.hidden = missing === 0;
			view.missingHost.textContent = missing ? t('vars_missing_summary').replace('{n}', String(missing)) : '';
		}
		if (view.save) view.save.disabled = !view.isDirty();
	}

	root.AnotifyVarsView = { render: render };
	if (typeof module !== 'undefined' && module.exports) module.exports = root.AnotifyVarsView;
})(typeof window !== 'undefined' ? window : globalThis);
