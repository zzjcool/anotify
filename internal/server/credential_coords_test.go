package server

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var sensitiveQueryName = regexp.MustCompile(`(?i)(token|secret|code|passw|key|sig|nonce|ticket|assertion)`)

var retiredCredentialQueryCoords = map[string]string{
	"access_token": "曾作为 Bearer 回退（#935 退役）；坐标仍须脱敏 —— 反向代理/CDN 会原样记 URI",
}

func coordIsRawURLSelector(sel *ast.SelectorExpr) bool {
	switch sel.Sel.Name {
	case "URL", "RequestURI":
		return true
	case "Path", "RawPath", "RawQuery", "Opaque", "String", "EscapedPath":
		inner, ok := sel.X.(*ast.SelectorExpr)
		return ok && inner.Sel.Name == "URL"
	}
	return false
}

func coordMentionsRawURL(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			if name, ok := redactCallName(node); ok && strings.HasPrefix(name, "redact") {
				return false
			}
		case *ast.SelectorExpr:
			if coordIsRawURLSelector(node) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func coordIsLogCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "Debug", "DebugContext", "Info", "InfoContext", "Warn", "WarnContext", "Error", "ErrorContext", "Log", "LogAttrs", "With":
		return true
	}
	return false
}

type coordSourceFile struct {
	name string
	file *ast.File
	fset *token.FileSet
}

func coordSourceFiles(t *testing.T) []coordSourceFile {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("读目录: %v", err)
	}
	fset := token.NewFileSet()
	out := []coordSourceFile{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("解析 %s: %v", name, err)
		}
		out = append(out, coordSourceFile{name: name, file: f, fset: fset})
	}
	if len(out) < 40 {
		t.Fatalf("只扫到 %d 个源文件 —— 扫描面坏了，绿是假的", len(out))
	}
	return out
}

func TestCredentialQueryReadsAreDeclared(t *testing.T) {
	reads, problems := queryParamUsage(serverPkgDir)
	if len(problems) > 0 {
		t.Fatalf("query 参数扫描失败：%v", problems)
	}
	names := make([]string, 0, len(reads))
	for name := range reads {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) < 10 {
		t.Fatalf("只扫到 %d 个 query 参数名 —— 扫描面坏了，绿是假的", len(names))
	}
	for _, name := range names {
		if !sensitiveQueryName.MatchString(name) {
			continue
		}
		if credentialCoordOf(coordQueryParam, name) != nil {
			continue
		}
		t.Fatalf("query 参数 %q（%s）在凭据坐标表里没有登记：redactLogQuery 不会打码，反向代理日志会明文记下", name, strings.Join(reads[name], ","))
	}
	for _, coord := range credentialCoords {
		if coord.kind != coordQueryParam {
			continue
		}
		if _, ok := retiredCredentialQueryCoords[coord.name]; ok {
			continue
		}
		if len(reads[coord.name]) == 0 {
			t.Fatalf("坐标表里的 query 参数 %q 在生产代码里没有任何读者 —— 过期条目，删掉它或在 retiredCredentialQueryCoords 说明理由", coord.name)
		}
	}
	for name, why := range retiredCredentialQueryCoords {
		if credentialCoordOf(coordQueryParam, name) == nil {
			t.Fatalf("退役登记 %q 不在坐标表里（%s）", name, why)
		}
		if strings.TrimSpace(why) == "" {
			t.Fatalf("退役登记 %q 没写理由", name)
		}
	}
}

func TestLogCallsNeverTakeRawURL(t *testing.T) {
	violations := []string{}
	for _, src := range coordSourceFiles(t) {
		ast.Inspect(src.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !coordIsLogCall(call) {
				return true
			}
			for _, arg := range call.Args {
				if coordMentionsRawURL(arg) {
					violations = append(violations, src.fset.Position(arg.Pos()).String())
				}
			}
			return true
		})
	}
	if len(violations) > 0 {
		t.Fatalf("日志参数不许出现未打码的 r.URL / RequestURI（凭据在 path 或 query 里，#589/#958）: %v", violations)
	}
}

func TestCredentialCoordsRedactPathAndQuery(t *testing.T) {
	const secret = "hook-token-plain"
	cases := []struct {
		name string
		in   string
		want string
		run  func(string) string
	}{
		{"hook path", srcHookPathPrefix + secret, srcHookPathPrefix + "***", redactLogPath},
		{"sessions path", sessionsPathPrefix + secret, sessionsPathPrefix + "***", redactLogPath},
		{"bare hook prefix", srcHookPathPrefix, srcHookPathPrefix, redactLogPath},
		{"unrelated path", "/v1/namespaces/default/sources", "/v1/namespaces/default/sources", redactLogPath},
		{"empty query", "", "", redactLogQuery},
		{"pass-through", "limit=10&continue=abc", "limit=10&continue=abc", redactLogQuery},
		{"token", "token=" + secret, "token=***", redactLogQuery},
		{"code", "code=" + secret, "code=***", redactLogQuery},
		{"secret", "secret=" + secret, "secret=***", redactLogQuery},
		{"registrationToken", "registrationToken=" + secret, "registrationToken=***", redactLogQuery},
		{"access_token", "access_token=" + secret, "access_token=***", redactLogQuery},
		{"mixed", "limit=2&code=" + secret + "&secret=" + secret, "limit=2&code=***&secret=***", redactLogQuery},
		{"name only", "code", "code", redactLogQuery},
		{"encoded name", "%63ode=" + secret, "%63ode=***", redactLogQuery},
	}
	for _, c := range cases {
		if got := c.run(c.in); got != c.want {
			t.Fatalf("%s: %q → %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestAccessLogNeverLogsCredentialQueryValues(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := accessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), false)
	target := "/v1/auth/cli/login?limit=7&code=CLI-CODE&secret=CLI-SECRET&registrationToken=CLI-REG&access_token=CLI-ACCESS&token=CLI-TOKEN"
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))

	logs := buf.String()
	if !strings.Contains(logs, `limit=7`) {
		t.Fatalf("非凭据 query 参数应保留（运维要能用它定位请求），实际:\n%s", logs)
	}
	for _, leaked := range []string{"CLI-CODE", "CLI-SECRET", "CLI-REG", "CLI-ACCESS", "CLI-TOKEN"} {
		if strings.Contains(logs, leaked) {
			t.Fatalf("访问日志泄露了 query 凭据 %q:\n%s", leaked, logs)
		}
	}
	for _, masked := range []string{"code=***", "secret=***", "registrationToken=***", "access_token=***", "token=***"} {
		if !strings.Contains(logs, masked) {
			t.Fatalf("访问日志应带上打码后的 %q，实际:\n%s", masked, logs)
		}
	}
}

func TestAccessLogRedactsCredentialPathSegments(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := accessLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}), false)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, srcHookPathPrefix+"HOOK-TOKEN", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, sessionsPathPrefix+"SESSION-TOKEN", nil))

	logs := buf.String()
	for _, leaked := range []string{"HOOK-TOKEN", "SESSION-TOKEN"} {
		if strings.Contains(logs, leaked) {
			t.Fatalf("访问日志泄露了路径凭据 %q:\n%s", leaked, logs)
		}
	}
	if !strings.Contains(logs, srcHookPathPrefix+"***") {
		t.Fatalf("webhook 路径尾段应打码，实际:\n%s", logs)
	}
	if !strings.Contains(logs, sessionsPathPrefix+"***") {
		t.Fatalf("会话路径尾段应打码，实际:\n%s", logs)
	}
}
