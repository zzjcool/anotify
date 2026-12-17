(() => {
	const A = window.Anotify;
	if (!A || typeof A.openModal !== "function" || window.AnotifyPalette) return;
	const t = (key, vars, fallback) => A.t(key, vars, fallback);

	const SEARCH_SELECTOR = 'input[type="search"], [data-palette-search]';
	const REFRESH_SELECTOR = "[data-palette-refresh]";
	const CREATE_SELECTOR = "[data-palette-create]";
	const IDENTITY_KEYS = ["release", "id", "traceUID", "name", "namespace"];
	const HELP_ROWS = [
		{ keys: "⌘K / Ctrl K", text: t("palette.shortcut.palette", "打开命令面板") },
		{ keys: "/", text: t("palette.shortcut.search", "聚焦本页搜索") },
		{ keys: "r", text: t("palette.shortcut.refresh", "刷新本页") },
		{ keys: "n", text: t("palette.shortcut.new", "新建（有这个动作的页面）") },
		{ keys: "?", text: t("palette.shortcut.help", "键盘快捷键") },
		{ keys: "Esc", text: t("palette.shortcut.esc", "关闭弹层 · 清空搜索") },
	];

	let palette = null;
	let helpModal = null;
	let input = null;
	let list = null;
	let empty = null;
	let visibleCommands = [];
	let activeIndex = 0;
	let searchReturn = null;

	function queryAll(selector) {
		let nodes = null;
		try {
			nodes = document.querySelectorAll(selector);
		} catch (error) {
			return [];
		}
		if (!nodes) return [];
		return Array.prototype.slice.call(nodes);
	}

	function matchesSelector(node, selector) {
		if (!node || typeof node.matches !== "function") return false;
		try {
			return node.matches(selector);
		} catch (error) {
			return false;
		}
	}

	function isVisible(node) {
		if (!node) return false;
		if (node.hidden === true) return false;
		if (node.offsetWidth > 0 || node.offsetHeight > 0) return true;
		if (typeof node.getClientRects === "function") {
			try {
				return node.getClientRects().length > 0;
			} catch (error) {
				return true;
			}
		}
		return true;
	}

	function firstVisible(nodes) {
		for (let i = 0; i < nodes.length; i++) {
			if (isVisible(nodes[i])) return nodes[i];
		}
		return null;
	}

	function searchField() {
		const nodes = queryAll(SEARCH_SELECTOR);
		return firstVisible(nodes) || nodes[0] || null;
	}

	function actionLabel(node) {
		const raw = String((node && node.textContent) || "").replace(/\s+/g, " ").trim();
		return raw.replace(/^[+＋]\s*/, "");
	}

	function createAction() {
		const node = firstVisible(queryAll(CREATE_SELECTOR));
		if (!node) return null;
		return { node, label: actionLabel(node) || t("palette.create", "新建") };
	}

	function refreshAction() {
		return firstVisible(queryAll(REFRESH_SELECTOR));
	}

	function hint(message) {
		if (typeof A.toast !== "function") return;
		try {
			A.toast(message);
		} catch (error) {}
	}

	function isEditable(node) {
		if (!node) return false;
		const tag = String(node.tagName || "").toLowerCase();
		if (tag === "input" || tag === "textarea" || tag === "select") return true;
		return node.isContentEditable === true;
	}

	function isSearchField(node) {
		return matchesSelector(node, SEARCH_SELECTOR);
	}

	function paramsOf(search) {
		const out = {};
		const raw = String(search || "").replace(/^\?/, "");
		if (!raw) return out;
		const parts = raw.split("&");
		for (let i = 0; i < parts.length; i++) {
			const part = parts[i];
			if (!part) continue;
			const at = part.indexOf("=");
			const rawKey = at < 0 ? part : part.slice(0, at);
			const rawValue = at < 0 ? "" : part.slice(at + 1);
			let key = rawKey;
			let value = rawValue;
			try {
				key = decodeURIComponent(rawKey);
				value = decodeURIComponent(rawValue.replace(/\+/g, " "));
			} catch (error) {
				key = rawKey;
				value = rawValue;
			}
			if (!Object.hasOwn(out, key)) out[key] = value;
		}
		return out;
	}

	function identityOf(search) {
		const params = paramsOf(search);
		for (let i = 0; i < IDENTITY_KEYS.length; i++) {
			const value = String(params[IDENTITY_KEYS[i]] || "").trim();
			if (value) return value;
		}
		return "";
	}

	function modalOpen() {
		let nodes = [];
		try {
			nodes = document.querySelectorAll(".modal-backdrop");
		} catch (error) {
			nodes = [];
		}
		for (let i = 0; i < nodes.length; i++) {
			const node = nodes[i];
			if (!node || !node.classList) continue;
			if (node.classList.contains("hidden")) continue;
			if (node.classList.contains("is-closing")) continue;
			return true;
		}
		return false;
	}

	function navLabel(link) {
		const data = link.dataset || {};
		const labeled = data.label || data.tip;
		if (labeled) return String(labeled).trim();
		return String(link.textContent || "").trim();
	}

	function navCommands() {
		const out = [];
		let links = [];
		try {
			links = document.querySelectorAll("#app-shell a.side-link");
		} catch (error) {
			links = [];
		}
		for (let i = 0; i < links.length; i++) {
			const link = links[i];
			if (!link) continue;
			const href = typeof link.getAttribute === "function" ? link.getAttribute("href") : "";
			if (!href) continue;
			const label = navLabel(link);
			if (!label) continue;
			out.push({
				id: "nav:" + href,
				group: "nav",
				label,
				hint: "",
				run: () => {
					window.location.href = href;
				},
			});
		}
		return out;
	}

	function commands() {
		const out = navCommands();
		const refresh = refreshAction();
		if (refresh) {
			out.push({
				id: "page:refresh",
				group: "page",
				label: t("palette.refresh", "刷新本页"),
				key: "r",
				run: () => refresh.click(),
			});
		}
		const create = createAction();
		if (create) {
			out.push({
				id: "page:create",
				group: "page",
				label: create.label,
				key: "n",
				run: () => create.node.click(),
			});
		}
		const identity = identityOf(window.location.search);
		if (identity) {
			out.push({
				id: "page:copy",
				group: "page",
				label: t("palette.copy_id", "复制当前标识"),
				hint: identity,
				value: identity,
			});
		}
		out.push({
			id: "help:shortcuts",
			group: "help",
			label: t("palette.shortcuts", "键盘快捷键"),
			key: "?",
			run: openHelp,
		});
		return out;
	}

	function filterCommands(all, query) {
		const q = String(query || "").trim().toLowerCase();
		if (!q) return all.slice();
		const out = [];
		for (let i = 0; i < all.length; i++) {
			const cmd = all[i];
			const hay = (cmd.label + " " + (cmd.hint || "")).toLowerCase();
			if (hay.indexOf(q) >= 0) out.push(cmd);
		}
		return out;
	}

	function groupLabel(group) {
		if (group === "nav") return t("palette.group_nav", "跳转");
		if (group === "page") return t("palette.group_page", "本页动作");
		return t("palette.group_help", "帮助");
	}

	function rowNode(cmd, index) {
		const label = A.el("span", { class: "palette-item-label", text: cmd.label });
		const tail = A.el("span", {
			class: cmd.key ? "kbd" : "palette-item-hint",
			text: cmd.key || cmd.hint || "",
		});
		const row = A.el(
			"button",
			{
				type: "button",
				class: "palette-item",
				id: "anotify-palette-item-" + index,
				role: "option",
				"aria-selected": "false",
				tabindex: "-1",
				"data-index": String(index),
			},
			label,
			tail,
		);
		row.addEventListener("click", () => execute(cmd, row));
		row.addEventListener("mousemove", () => setActive(index));
		return row;
	}

	function rowOf(index) {
		if (!list || typeof list.querySelector !== "function") return null;
		try {
			return list.querySelector("#anotify-palette-item-" + index);
		} catch (error) {
			return null;
		}
	}

	function paintActive() {
		if (!list) return;
		const nodes = list.querySelectorAll(".palette-item[data-index]");
		for (let i = 0; i < nodes.length; i++) {
			const node = nodes[i];
			const index = Number(node.getAttribute("data-index"));
			const on = index === activeIndex;
			node.classList.toggle("is-active", on);
			node.setAttribute("aria-selected", on ? "true" : "false");
		}
		if (input && visibleCommands[activeIndex]) {
			input.setAttribute("aria-activedescendant", "anotify-palette-item-" + activeIndex);
		}
	}

	function setActive(index) {
		if (!visibleCommands.length) {
			activeIndex = 0;
			return;
		}
		const count = visibleCommands.length;
		activeIndex = ((index % count) + count) % count;
		paintActive();
		const row = rowOf(activeIndex);
		if (row && typeof row.scrollIntoView === "function") {
			try {
				row.scrollIntoView({ block: "nearest" });
			} catch (error) {}
		}
	}

	function render() {
		if (!list) return;
		visibleCommands = filterCommands(commands(), input ? input.value : "");
		activeIndex = 0;
		list.replaceChildren();
		let group = "";
		for (let i = 0; i < visibleCommands.length; i++) {
			const cmd = visibleCommands[i];
			if (cmd.group !== group) {
				group = cmd.group;
				list.append(A.el("div", { class: "palette-group", text: groupLabel(group) }));
			}
			list.append(rowNode(cmd, i));
		}
		if (empty) empty.hidden = visibleCommands.length > 0;
		if (input) input.removeAttribute("aria-activedescendant");
		setActive(0);
	}

	function execute(cmd, row) {
		if (!cmd) return;
		if (cmd.value) {
			const target = row || rowOf(activeIndex) || document.createElement("button");
			let label = null;
			try {
				label = typeof target.querySelector === "function" ? target.querySelector(".palette-item-label") : null;
			} catch (error) {
				label = null;
			}
			A.copyText(label || target, () => cmd.value);
			return;
		}
		closePalette();
		if (typeof cmd.run === "function") cmd.run();
	}

	function panelShell(id, titleId, titleText) {
		const backdrop = A.el("div", {
			id,
			class: "modal-backdrop hidden",
			role: "dialog",
			"aria-modal": "true",
			"aria-labelledby": titleId,
		});
		const title = A.el("h2", { id: titleId, class: "modal-title", text: titleText });
		const close = A.el("button", {
			type: "button",
			class: "modal-close",
			"aria-label": t("common.close", "关闭"),
			text: "×",
		});
		const head = A.el(
			"div",
			{ class: "modal-head" },
			A.el("div", { class: "modal-head-main" }, title),
			close,
		);
		return { backdrop, head, close };
	}

	function buildPalette() {
		if (palette) return;
		const shell = panelShell("anotify-palette", "anotify-palette-title", t("palette.title", "命令面板"));
		input = A.el("input", {
			id: "anotify-palette-input",
			class: "input",
			type: "text",
			autocomplete: "off",
			spellcheck: "false",
			placeholder: t("palette.search_ph", "搜索命令…"),
			"aria-label": t("palette.search_ph", "搜索命令…"),
			role: "combobox",
			"aria-expanded": "true",
			"aria-controls": "anotify-palette-list",
			"data-autofocus": "",
		});
		list = A.el("div", {
			id: "anotify-palette-list",
			class: "palette-list",
			role: "listbox",
			"aria-label": t("palette.title", "命令面板"),
		});
		empty = A.el("p", {
			class: "card-sub palette-empty",
			text: t("palette.empty", "没有匹配的命令"),
			hidden: "",
		});
		const body = A.el("div", { class: "modal-body" }, input, list, empty);
		const hint = A.el("span", {
			class: "palette-foot-hint",
			text: t("palette.footer", "↑↓ 选择 · Enter 执行 · Esc 关闭"),
		});
		const foot = A.el("div", { class: "modal-foot" }, A.el("div", { class: "modal-foot-start" }, hint));
		shell.backdrop.append(A.el("div", { class: "modal-panel" }, shell.head, body, foot));
		document.body.append(shell.backdrop);
		shell.close.addEventListener("click", () => closePalette());
		shell.backdrop.addEventListener("click", (event) => {
			if (event.target === shell.backdrop) closePalette();
		});
		shell.backdrop.addEventListener("modal:dismiss", (event) => {
			event.preventDefault();
			closePalette();
		});
		input.addEventListener("input", () => render());
		input.addEventListener("keydown", onInputKey);
		palette = shell.backdrop;
	}

	function onInputKey(event) {
		if (event.key === "ArrowDown") {
			event.preventDefault();
			setActive(activeIndex + 1);
			return;
		}
		if (event.key === "ArrowUp") {
			event.preventDefault();
			setActive(activeIndex - 1);
			return;
		}
		if (event.key === "Enter") {
			event.preventDefault();
			execute(visibleCommands[activeIndex], rowOf(activeIndex));
			return;
		}
		if (event.key === "Home") {
			event.preventDefault();
			setActive(0);
			return;
		}
		if (event.key === "End") {
			event.preventDefault();
			setActive(visibleCommands.length - 1);
		}
	}

	function openPalette() {
		buildPalette();
		input.value = "";
		render();
		A.openModal(palette);
		try {
			input.focus({ preventScroll: true });
		} catch (error) {}
	}

	function paletteOpen() {
		if (!palette) return false;
		if (palette.classList.contains("hidden")) return false;
		return !palette.classList.contains("is-closing");
	}

	function closePalette() {
		if (!palette) return;
		A.closeModal(palette);
	}

	function togglePalette() {
		if (paletteOpen()) closePalette();
		else openPalette();
	}

	function buildHelp() {
		if (helpModal) return;
		const shell = panelShell("anotify-shortcuts", "anotify-shortcuts-title", t("palette.help.title", "键盘快捷键"));
		const list_ = A.el("div", { class: "palette-list" });
		for (let i = 0; i < HELP_ROWS.length; i++) {
			list_.append(
				A.el(
					"div",
					{ class: "palette-item" },
					A.el("span", { class: "palette-item-label", text: HELP_ROWS[i].text }),
					A.el("span", { class: "kbd", text: HELP_ROWS[i].keys }),
				),
			);
		}
		const body = A.el("div", { class: "modal-body" }, list_);
		const done = A.el("button", {
			type: "button",
			class: "btn btn-ghost",
			text: t("common.close", "关闭"),
		});
		const foot = A.el("div", { class: "modal-foot" }, done);
		shell.backdrop.append(A.el("div", { class: "modal-panel" }, shell.head, body, foot));
		document.body.append(shell.backdrop);
		shell.close.addEventListener("click", () => closeHelp());
		done.addEventListener("click", () => closeHelp());
		shell.backdrop.addEventListener("click", (event) => {
			if (event.target === shell.backdrop) closeHelp();
		});
		shell.backdrop.addEventListener("modal:dismiss", (event) => {
			event.preventDefault();
			closeHelp();
		});
		helpModal = shell.backdrop;
	}

	function openHelp() {
		buildHelp();
		A.openModal(helpModal);
	}

	function closeHelp() {
		if (!helpModal) return;
		A.closeModal(helpModal);
	}

	function revealSearch(field) {
		if (isVisible(field)) return;
		let box = null;
		try {
			box = typeof field.closest === "function" ? field.closest('[data-collapsed="1"]') : null;
		} catch (error) {
			box = null;
		}
		if (!box || typeof box.querySelector !== "function") return;
		const toggle = box.querySelector('button[aria-expanded="false"]');
		if (toggle && typeof toggle.click === "function") toggle.click();
	}

	function focusSearch() {
		const field = searchField();
		if (!field) return false;
		const active = document.activeElement;
		searchReturn = active && active !== document.body ? active : null;
		revealSearch(field);
		try {
			field.focus({ preventScroll: true });
			if (typeof field.select === "function") field.select();
		} catch (error) {}
		return true;
	}

	function fireFieldEvents(field) {
		const types = ["input", "change"];
		for (let i = 0; i < types.length; i++) {
			try {
				field.dispatchEvent(new CustomEvent(types[i], { bubbles: true }));
			} catch (error) {}
		}
	}

	function clearSearch(field) {
		if (String(field.value || "") !== "") {
			field.value = "";
			fireFieldEvents(field);
			return;
		}
		try {
			field.blur();
		} catch (error) {}
		const back = searchReturn;
		searchReturn = null;
		if (back && typeof back.focus === "function") {
			try {
				back.focus({ preventScroll: true });
			} catch (error) {}
		}
	}

	function onKeyDown(event) {
		if (!event || event.defaultPrevented) return;
		const key = String(event.key || "");
		if (!key) return;
		const mod = event.metaKey || event.ctrlKey;
		if (mod && !event.altKey && !event.shiftKey && key.toLowerCase() === "k") {
			event.preventDefault();
			togglePalette();
			return;
		}
		if (mod || event.altKey) return;
		if (key === "Escape" && isSearchField(event.target)) {
			event.preventDefault();
			clearSearch(event.target);
			return;
		}
		if (isEditable(event.target)) return;
		if (modalOpen()) return;
		if (key === "/") {
			if (focusSearch()) event.preventDefault();
			else hint(t("palette.no_search", "本页没有可搜索的内容"));
			return;
		}
		if (key === "?") {
			event.preventDefault();
			openHelp();
			return;
		}
		const lower = key.toLowerCase();
		if (lower === "r") {
			const refresh = refreshAction();
			if (!refresh) {
				hint(t("palette.no_refresh", "本页没有可刷新的内容"));
				return;
			}
			event.preventDefault();
			refresh.click();
			return;
		}
		if (lower === "n") {
			const create = createAction();
			if (!create) {
				hint(t("palette.no_create", "本页没有新建动作"));
				return;
			}
			event.preventDefault();
			create.node.click();
		}
	}

	document.addEventListener("keydown", onKeyDown, true);

	window.AnotifyPalette = {
		open: openPalette,
		close: closePalette,
		toggle: togglePalette,
		openHelp,
		closeHelp,
		commands,
		filterCommands,
		paramsOf,
		identityOf,
		isEditableTarget: isEditable,
		selectors: { search: SEARCH_SELECTOR, refresh: REFRESH_SELECTOR, create: CREATE_SELECTOR },
	};
})();
