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

func secretTagViolations(t *testing.T) (violations []string, untagged map[string]bool) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读目录: %v", err)
	}
	fset := token.NewFileSet()
	untagged = map[string]bool{}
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
						if structTagJSONDash(field.Tag) {
							continue
						}
						untagged[qual] = true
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
	return violations, untagged
}

func TestSensitiveStructFieldsAreTaggedJSONDash(t *testing.T) {
	violations, untagged := secretTagViolations(t)
	if len(violations) > 0 {
		t.Fatalf("含 Hash/Secret/Token 的导出字段必须带 json:\"-\"（否则任何新 handler 直接 marshal 就泄密）: %v", violations)
	}
	for qual, why := range secretFieldExempt {
		if !untagged[qual] {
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
	const nodeTokenHash = "argon2id$NODETOKENHASH-material"
	cases := []struct {
		table string
		row   any
		keeps []string
	}{
		{
			"APIKey",
			APIKey{ID: "k1", UserID: "u1", Name: "ci", KeyHash: keyHash, Prefix: "ak_1", Scopes: []string{}, CreatedAt: 1},
			[]string{`"ID":"k1"`, `"Prefix":"ak_1"`},
		},
		{
			"RecoveryCode",
			RecoveryCode{ID: "c1", UserID: "u1", CodeHash: codeHash, Prefix: "rc_1", CreatedAt: 1},
			[]string{`"ID":"c1"`, `"Prefix":"rc_1"`},
		},
		{
			"CliAuthSession",
			CliAuthSession{ID: "s1", SecretHash: secretHash, KnockNonceHash: nonceHash, UserCode: "UC1", Status: CliAuthPending},
			[]string{`"ID":"s1"`, `"UserCode":"UC1"`},
		},
		{
			"UserPassword",
			UserPassword{Hash: keyHash, UpdatedAt: 1},
			[]string{`"UpdatedAt":1`},
		},
		{
			"EmitAuth",
			EmitAuth{TaskID: "t1", NodeID: "n1", NodeTokenHash: nodeTokenHash, Attempt: 1, LeaseID: "l1"},
			[]string{`"TaskID":"t1"`, `"NodeID":"n1"`},
		},
		{
			"NodeAuthorization",
			NodeAuthorization{NodeID: "n1", NodeTokenHash: nodeTokenHash},
			[]string{`"NodeID":"n1"`},
		},
		{
			"ReapedInputs",
			ReapedInputs{TaskID: "t1", Attempt: 1, NodeID: "n1", NodeTokenHash: nodeTokenHash, LeaseID: "l1", Slot: 0},
			[]string{`"TaskID":"t1"`, `"NodeID":"n1"`},
		},
		{
			"NodeCLIServiceAccount",
			NodeCLIServiceAccount{ID: "nsa_1", NodeID: "n1", Name: "default", CredentialHash: nodeTokenHash, PreviousCredentialHash: nodeTokenHash, CredentialIssued: true},
			[]string{`"id":"nsa_1"`, `"name":"default"`, `"credentialIssued":true`},
		},
	}
	if len(cases) != 8 {
		t.Fatalf("只覆盖了 %d 个结构体 —— 加了 json:\"-\" 的 8 个都要有 marshal 断言", len(cases))
	}
	for _, c := range cases {
		raw, err := json.Marshal(c.row)
		if err != nil {
			t.Fatalf("marshal %s: %v", c.table, err)
		}
		for _, leaked := range []string{"HASH-material", "NODETOKENHASH-material", keyHash, codeHash, secretHash, nonceHash, nodeTokenHash} {
			if strings.Contains(string(raw), leaked) {
				t.Fatalf("%s 把哈希材料序列化出去了: %s", c.table, raw)
			}
		}
		if strings.Contains(string(raw), "Hash") {
			t.Fatalf("%s 的 JSON 里不该出现任何 Hash 字段: %s", c.table, raw)
		}
		for _, keep := range c.keeps {
			if !strings.Contains(string(raw), keep) {
				t.Fatalf("%s 的非敏感字段 %s 也不见了 —— 这不是「打码」而是全字段被吞: %s", c.table, keep, raw)
			}
		}
	}
}
