package server

// #600：每条 {namespace} 路径的「命名空间不存在」响应码必须在 spec 的 responses 里声明。

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

func TestOpenAPIParityNamespaceNotFound(t *testing.T) {
	docs, problems := loadSpecDocs()
	fatalIfProblems(t, "载入五份 spec", problems)
	ops, specProblems := collectSpecOps(docs)
	fatalIfProblems(t, "解析 operation", specProblems)
	details, detailProblems := collectSpecDetails(docs)
	fatalIfProblems(t, "解析参数/响应码", detailProblems)

	app := newProductionAppForTest(t)
	user := &store.User{
		ID: store.NewUserID(), Username: "nns-parity", DisplayName: "nns parity",
		Role: store.RoleAdmin, CreatedAt: store.Now(),
	}
	if _, err := app.DB.RegisterUser(context.Background(), user); err != nil {
		t.Fatalf("register user: %v", err)
	}
	sess, err := app.AuthSvc.Sessions().Create(user.ID, "issue-600 ns-not-found parity")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	cookie := &http.Cookie{Name: auth.SessionCookieName, Value: sess.Token}

	const missingNS = "ns-missing-600"

	checked := 0
	for _, op := range ops {
		if !strings.Contains(op.Path, "{namespace}") {
			continue
		}
		checked++
		path := strings.ReplaceAll(op.Path, "{namespace}", missingNS)
		for _, seg := range strings.Split(path, "/") {
			if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
				path = strings.ReplaceAll(path, seg, "x")
			}
		}
		rr := appDo(t, app, op.Method, path, cookie)
		declared := details[op.Key()].Responses
		if !containsString(declared, strconv.Itoa(rr.Code)) {
			t.Fatalf("%s（%s）对不存在的命名空间实测 %d，但 spec 只声明了 %v —— %s\n"+
				"按 spec 生成的客户端会把这个响应当成「未声明」",
				op.Key(), op.File, rr.Code, declared, strings.TrimSpace(rr.Body.String()))
		}
		if rr.Code >= 400 {
			if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("%s（%s）的 %d 响应 Content-Type=%q want application/json（Status 信封）",
					op.Key(), op.File, rr.Code, ct)
			}
		}
	}
	if checked == 0 {
		t.Fatal("一条 {namespace} 路径都没检查到 —— 解析器坏了（不许 0 项检查也绿）")
	}
	t.Logf("命名空间不存在：%d 条 {namespace} 路径的状态码全部在 spec 声明集合内", checked)
}
