const escapeRe = (s) => String(s).replace(/[.*+?^${}()|[\]\\]/g, "\\$&");

export function declaresSymbol(text, name) {
	const n = escapeRe(name);
	const re = new RegExp(
		`(?:^|\\n)[ \\t]*(?:func[ \\t]+(?:\\([^)]*\\)[ \\t]*)?${n}[ \\t]*\\(|(?:type|var|const)[ \\t]+${n}\\b)`,
	);
	return re.test(String(text ?? ""));
}

export function missingRuleTargets(rules, files) {
	const out = [];
	const seen = new Set();
	for (const rule of rules) {
		if (!rule || !rule.id || seen.has(rule.target)) continue;
		if (!rule.target) {
			out.push({ rule: rule.id, target: "", code: "RULE_TARGET_UNDECLARED" });
			continue;
		}
		seen.add(rule.target);
		if (!files.some((f) => declaresSymbol(f.text, rule.target)))
			out.push({ rule: rule.id, target: rule.target, code: "RULE_TARGET_MISSING" });
	}
	return out;
}
