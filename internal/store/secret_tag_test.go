package store

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

var secretFieldSuffixes = []string{"Hash", "Secret", "Token"}

var secretFieldExempt = map[string]string{
	"EmitAuth.AttemptToken":  "下发 grant 的输入端（构造即用，空值即拒），不是对外 JSON 形状",
	"DecisionInput.Token":    "节点回报决策的输入端，构造即用",
	"NodeConfig.AppliedHash": "配置内容摘要，随 appliedHash 字段公开给节点（不是凭据材料）",
	"TaskAttempt.ConfigHash": "grant 时机器 applied 的内容摘要，随 configHash 字段公开（不是凭据材料）",
}

func sensitiveFieldName(name string) bool {
	for _, suffix := range secretFieldSuffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

func structTagJSONDash(tag *ast.BasicLit) bool {
	if tag == nil {
		return false
	}
	raw, err := strconv.Unquote(tag.Value)
	if err != nil {
		return false
	}
	value, ok := reflect.StructTag(raw).Lookup("json")
	return ok && value == "-"
}

func secretTagViolations(t *testing.T) (violations []string, seen map[string]bool) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读目录: %v", err)
	}
	fset := token.NewFileSet()
	seen = map[string]bool{}
	scanned := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", name, err)
		}
		scanned++
		ast.Inspect(f, func(n ast.Node) bool {
			decl, ok := n.(*ast.GenDecl)
			if !ok || decl.Tok != token.TYPE {
				return true
			}
			for _, spec := range decl.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || !ts.Name.IsExported() {
					continue
				}
				st, ok := ts.Type.(*ast.StructType)
				if !ok {
					continue
				}
				for _, field := range st.Fields.List {
					for _, fname := range field.Names {
						if !fname.IsExported() || !sensitiveFieldName(fname.Name) {
							continue
						}
						qual := ts.Name.Name + "." + fname.Name
						seen[qual] = true
						if structTagJSONDash(field.Tag) {
							continue
						}
						if _, ok := secretFieldExempt[qual]; ok {
							continue
						}
						violations = append(violations, qual)
					}
				}
			}
			return true
		})
	}
	if scanned < 20 {
		t.Fatalf("只扫到 %d 个源文件 —— 扫描面坏了，绿是假的", scanned)
	}
	return violations, seen
}

func TestSensitiveStructFieldsAreTaggedJSONDash(t *testing.T) {
	violations, seen := secretTagViolations(t)
	if len(violations) > 0 {
		t.Fatalf("含 Hash/Secret/Token 的导出字段必须带 json:\"-\"（否则任何新 handler 直接 marshal 就泄密）: %v", violations)
	}
	for qual, why := range secretFieldExempt {
		if !seen[qual] {
			t.Fatalf("豁免表里的 %s 已不存在或已加 tag（%s），删掉这条豁免", qual, why)
		}
		if strings.TrimSpace(why) == "" {
			t.Fatalf("豁免 %s 没写理由", qual)
		}
	}
}

func TestStoreRowsNeverMarshalCredentialMaterial(t *testing.T) {
	const keyHash = "argon2id$KEYHASH-material"
	const codeHash = "argon2id$CODEHASH-material"
	const secretHash = "argon2id$SECRETHASH-material"
	const nonceHash = "argon2id$NONCEHASH-material"
	rows := []any{
		APIKey{ID: "k1", UserID: "u1", Name: "ci", KeyHash: keyHash, Prefix: "ak_1", Scopes: []string{}, CreatedAt: 1},
		RecoveryCode{ID: "c1", UserID: "u1", CodeHash: codeHash, Prefix: "rc_1", CreatedAt: 1},
		CliAuthSession{ID: "s1", SecretHash: secretHash, KnockNonceHash: nonceHash, UserCode: "UC", Status: CliAuthPending},
	}
	for _, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatalf("marshal %T: %v", row, err)
		}
		for _, leaked := range []string{"HASH-material"} {
			if strings.Contains(string(raw), leaked) {
				t.Fatalf("%T 把哈希材料序列化出去了: %s", row, raw)
			}
		}
	}
}
