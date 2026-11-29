package playbook

import (
	"strings"

	"github.com/zzjcool/anotify/internal/artifact"
)

// CheckPublishConcurrencyIsolation 是 #737 的发布期判据（并发 >1 + 共享执行根）。
// 判在发布期而不是安装期：包版本不可变，安装期重判会让升级前的包装不上也复原不了。
// 模板值（maxPerNode / workDir 含 {{…}}）发布期判不了，跳过。
func CheckPublishConcurrencyIsolation(pkg *Package) error {
	if pkg == nil {
		return nil
	}
	for _, p := range pkg.CapabilityPaths {
		body, ok := pkg.Files[p]
		if !ok {
			continue // Parse 已经判过引用完整性，这里不重复造错
		}
		tree, err := decodeDoc(body, p)
		if err != nil {
			return nil // 形状问题归 Parse / Render，发布期只加这一条判据
		}
		spec, _ := tree["spec"].(map[string]any)
		if spec == nil {
			continue
		}
		if err := checkCapabilityConcurrency(spec, p); err != nil {
			return err
		}
	}
	return nil
}

// checkCapabilityConcurrency 把未渲染的 spec 树投影成判据的入参。
func checkCapabilityConcurrency(spec map[string]any, where string) error {
	limit := artifact.DefaultMaxPerNode
	if conc, ok := spec["concurrency"].(map[string]any); ok {
		if raw, ok := conc["maxPerNode"]; ok {
			n, ok := toInt(raw)
			if !ok {
				return nil // 模板值：装包时才知道，发布期判不了
			}
			limit = n
		}
	}
	if limit <= 1 {
		return nil
	}
	run, _ := spec["run"].(map[string]any)
	workDir, _ := run["workDir"].(string)
	if strings.Contains(workDir, "{{") {
		workDir = "" // 未渲染的目录：留空既不触发判据也不假装它是每任务目录
	}
	var dirEnv []string
	if env, ok := run["env"].(map[string]any); ok {
		for name, raw := range env {
			if fp := rawEnvFieldPath(raw); fp != "" && artifact.IsDirClassFieldPath(fp) {
				dirEnv = append(dirEnv, name)
			}
		}
	}
	script := ""
	if entrypoint, ok := run["entrypoint"].(string); ok {
		if files, ok := run["files"].(map[string]any); ok {
			script, _ = files[entrypoint].(string)
		}
	}
	if evidence := artifact.ConcurrencyIsolation(limit, workDir, dirEnv, script); evidence != "" {
		return errf(CodeInvalidPlaybook, "%s 的能力：concurrency.maxPerNode = %d，但 %s（见 #737：并发只限流、不提供隔离）",
			where, limit, evidence)
	}
	return nil
}

func rawEnvFieldPath(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	from, _ := m["valueFrom"].(map[string]any)
	ref, _ := from["fieldRef"].(map[string]any)
	fp, _ := ref["fieldPath"].(string)
	return fp
}
