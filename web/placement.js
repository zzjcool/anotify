(function (root) {
	"use strict";

	var TAG_RE = /^[a-z0-9][a-z0-9._-]{0,31}$/;
	var MAX_TAGS = 16;

	function isObj(value) {
		return !!value && typeof value === "object" && !Array.isArray(value);
	}

	function byName(a, b) {
		var an = a && a.name != null ? String(a.name) : "";
		var bn = b && b.name != null ? String(b.name) : "";
		return an < bn ? -1 : an > bn ? 1 : 0;
	}

	function normalizeTag(raw) {
		return raw == null ? "" : String(raw).trim();
	}

	function validateTag(raw, existing) {
		var tag = normalizeTag(raw);
		if (!tag) return { ok: false, reason: "empty", tag: tag };
		if (tag.length > 32) return { ok: false, reason: "too_long", tag: tag };
		if (!TAG_RE.test(tag)) return { ok: false, reason: "invalid", tag: tag };
		var list = Array.isArray(existing) ? existing : [];
		if (list.indexOf(tag) >= 0) return { ok: false, reason: "duplicate", tag: tag };
		if (list.length >= MAX_TAGS) return { ok: false, reason: "too_many", tag: tag };
		return { ok: true, tag: tag };
	}

	function validateTags(list) {
		if (!Array.isArray(list)) return { ok: false, reason: "invalid", index: 0, tag: "" };
		var out = [];
		var seen = {};
		for (var i = 0; i < list.length; i++) {
			var one = validateTag(list[i], []);
			if (!one.ok) return { ok: false, reason: one.reason, index: i, tag: one.tag };
			if (seen[one.tag]) return { ok: false, reason: "duplicate", index: i, tag: one.tag };
			seen[one.tag] = true;
			out.push(one.tag);
			if (out.length > MAX_TAGS) return { ok: false, reason: "too_many", index: i, tag: one.tag };
		}
		return { ok: true, tags: out };
	}

	function modelNode(raw) {
		var meta = isObj(raw && raw.metadata) ? raw.metadata : {};
		var spec = isObj(raw && raw.spec) ? raw.spec : {};
		var st = isObj(raw && raw.status) ? raw.status : {};
		return {
			name: meta.name == null ? "" : String(meta.name),
			tags: Array.isArray(spec.tags) ? spec.tags.map(String) : [],
			authorizedNamespaces: Array.isArray(spec.namespaces) ? spec.namespaces.map(String) : [],
			effectiveNamespaces: Array.isArray(st.effectiveNamespaces) ? st.effectiveNamespaces.map(String) : null,
			draining: st.draining === true,
			online: st.online === true,
		};
	}

	function modelPlacement(raw) {
		var meta = isObj(raw && raw.metadata) ? raw.metadata : {};
		var spec = isObj(raw && raw.spec) ? raw.spec : {};
		var st = isObj(raw && raw.status) ? raw.status : {};
		var matched = Array.isArray(st.matchedNodes) ? st.matchedNodes : [];
		var excluded = Array.isArray(st.excludedNodes) ? st.excludedNodes : [];
		return {
			apiVersion: raw && raw.apiVersion != null ? String(raw.apiVersion) : null,
			kind: raw && raw.kind != null ? String(raw.kind) : null,
			name: meta.name == null ? null : String(meta.name),
			namespace: meta.namespace == null ? null : String(meta.namespace),
			resourceVersion: meta.resourceVersion == null || meta.resourceVersion === "" ? null : String(meta.resourceVersion),
			mode: spec.mode === "auto" ? "auto" : "manual",
			matchTags: Array.isArray(spec.matchTags) ? spec.matchTags.map(String) : [],
			matchedNodes: matched
				.filter(isObj)
				.map(function (n) {
					return {
						name: n.name == null ? "" : String(n.name),
						online: n.online === true,
						tags: Array.isArray(n.tags) ? n.tags.map(String) : [],
						state: n.state == null ? "missing" : String(n.state),
					};
				})
				.sort(byName),
			excludedNodes: excluded
				.filter(isObj)
				.map(function (n) {
					return {
						name: n.name == null ? "" : String(n.name),
						reason: n.reason == null ? "" : String(n.reason),
						missingTags: Array.isArray(n.missingTags) ? n.missingTags.map(String) : [],
					};
				})
				.sort(byName),
		};
	}

	function tagSuggestions(nodes) {
		var seen = {};
		var out = [];
		var list = Array.isArray(nodes) ? nodes : [];
		for (var i = 0; i < list.length; i++) {
			var node = modelNode(list[i]);
			if (!node.name) continue;
			for (var j = 0; j < node.tags.length; j++) {
				var tag = normalizeTag(node.tags[j]);
				if (!tag || seen[tag]) continue;
				seen[tag] = true;
				out.push(tag);
			}
		}
		return out.sort();
	}

	function listAllows(list, ns) {
		if (!Array.isArray(list)) return false;
		return list.indexOf("*") >= 0 || list.indexOf(ns) >= 0;
	}

	function exclusionFor(node, ns, matchTags) {
		if (node.draining) return { reason: "draining", missingTags: [] };
		if (!listAllows(node.authorizedNamespaces, ns)) return { reason: "namespace_unauthorized", missingTags: [] };
		if (node.effectiveNamespaces == null || !listAllows(node.effectiveNamespaces, ns)) {
			return { reason: "namespace_not_declared", missingTags: [] };
		}
		var missing = [];
		for (var i = 0; i < matchTags.length; i++) {
			if (node.tags.indexOf(matchTags[i]) < 0) missing.push(matchTags[i]);
		}
		missing.sort();
		if (missing.length) return { reason: "tag_mismatch", missingTags: missing };
		return null;
	}

	function preview(opts) {
		var o = isObj(opts) ? opts : {};
		var current = isObj(o.current) ? o.current : {};
		var draft = isObj(o.draft) ? o.draft : {};
		var ns = o.namespace == null ? "" : String(o.namespace);
		var mode = draft.mode === "auto" ? "auto" : "manual";
		var tags = mode === "auto" && Array.isArray(draft.matchTags) ? draft.matchTags.map(normalizeTag).filter(Boolean) : [];
		var currentNames = [];
		var currentSeen = {};
		var cur = Array.isArray(current.matchedNodes) ? current.matchedNodes : [];
		for (var i = 0; i < cur.length; i++) {
			var name = cur[i] && cur[i].name != null ? String(cur[i].name) : "";
			if (!name || currentSeen[name]) continue;
			currentSeen[name] = true;
			currentNames.push(name);
		}
		currentNames.sort();
		var available = Array.isArray(o.nodes);
		if (!available) {
			return {
				available: false,
				mode: mode,
				matchTags: tags,
				allAuthorized: mode === "auto" && tags.length === 0,
				matchedCount: mode === "auto" ? currentNames.length : 0,
				keep: mode === "auto" ? currentNames.slice() : [],
				add: [],
				remove: mode === "auto" ? [] : currentNames.slice(),
				excluded: [],
				matched: mode === "auto" ? currentNames.slice() : [],
			};
		}
		var nodes = o.nodes.map(modelNode).filter(function (n) { return !!n.name; }).sort(byName);
		var matched = [];
		var excluded = [];
		if (mode === "auto") {
			for (var j = 0; j < nodes.length; j++) {
				var ex = exclusionFor(nodes[j], ns, tags);
				if (ex) {
					excluded.push({
						name: nodes[j].name,
						reason: ex.reason,
						missingTags: ex.missingTags,
						tags: nodes[j].tags.slice(),
						online: nodes[j].online,
					});
				} else {
					matched.push(nodes[j]);
				}
			}
		}
		var matchedNames = matched.map(function (n) { return n.name; });
		var matchedSet = {};
		for (var k = 0; k < matchedNames.length; k++) matchedSet[matchedNames[k]] = true;
		var keep = [];
		var add = [];
		var remove = [];
		if (mode === "auto") {
			for (var m = 0; m < matchedNames.length; m++) {
				if (currentSeen[matchedNames[m]]) keep.push(matchedNames[m]);
				else add.push(matchedNames[m]);
			}
			for (var r = 0; r < currentNames.length; r++) {
				if (!matchedSet[currentNames[r]]) remove.push(currentNames[r]);
			}
		} else {
			remove = currentNames.slice();
		}
		return {
			available: true,
			mode: mode,
			matchTags: tags,
			allAuthorized: mode === "auto" && tags.length === 0,
			matchedCount: matchedNames.length,
			keep: keep,
			add: add,
			remove: remove,
			excluded: excluded,
			matched: matchedNames,
		};
	}

	function buildWrite(opts) {
		var o = isObj(opts) ? opts : {};
		var meta = {
			name: o.name == null ? "" : String(o.name),
			namespace: o.namespace == null ? "" : String(o.namespace),
		};
		if (o.resourceVersion != null && String(o.resourceVersion) !== "") {
			meta.resourceVersion = String(o.resourceVersion);
		}
		var mode = o.mode === "auto" ? "auto" : "manual";
		var tags = mode === "auto" && Array.isArray(o.matchTags) ? o.matchTags.map(normalizeTag).filter(Boolean) : [];
		return {
			apiVersion: "anotify/v1",
			kind: "CapabilityPlacement",
			metadata: meta,
			spec: { mode: mode, matchTags: tags },
		};
	}

	var api = {
		TAG_RE: TAG_RE,
		MAX_TAGS: MAX_TAGS,
		normalizeTag: normalizeTag,
		validateTag: validateTag,
		validateTags: validateTags,
		modelNode: modelNode,
		modelPlacement: modelPlacement,
		tagSuggestions: tagSuggestions,
		preview: preview,
		buildWrite: buildWrite,
	};
	root.AnotifyPlacement = api;
	if (typeof module !== "undefined" && module.exports) module.exports = api;
})(typeof window !== "undefined" ? window : globalThis);
