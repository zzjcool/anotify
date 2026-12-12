// devseed 是开发/测试辅助工具：直接操作 store 播种用户 + API Key + 测试会话。
// 仅用于本地开发与集成测试，不随生产二进制分发（或保留但文档标注仅限自托管管理员）。
//
// 用法：
//
//	go run ./cmd/devseed -db ./anotify.db -username demo
//
// 输出：SEND_KEY / SESSION（可直接作为 Cookie 注入做 E2E）
//
// 加 -demo 时额外播种一份 v4 示例数据（见 demo.go）：
//
//	go run ./cmd/devseed -db ./anotify.db -username demo -demo -demo-url http://localhost:8080
//
// 它建的是**真实**资源：能力（`params` + `next` + `run` 脚本）、源（webhook / cron /
// manual，targets 是入口边的唯一事实）、一个节点（真 WS hello 上线），然后通过真实
// HTTP `/v1/namespaces/{ns}/events`（Bearer API Key）投递事件，让中枢自己长出
// 事件 / 任务 / 剪枝留痕。
//
// 它**不**造假：不插 Task 行、不写 result、不写 deployments、不代替节点接单回报。
// 所以 `-demo` 需要一台在跑的服务器（`./cmd/server`），且任务要真被跑完还得有一台
// 装了 `anode` 的节点把能力部署上去——devseed 不替它做这件事。
//
// 加 -autologin-file 时额外写一个自动登录页（见 scripts/dev.sh）：
//
//	go run ./cmd/devseed -db ./anotify.db -username demo \
//	  -autologin-file ./web/__dev_login.html
//
// 页面作用是「把 session 变成 cookie 并跳首页」——WebAuthn 的 RP_ID 必须
// 与域名严格一致，换域名（trycloudflare 随机域名等）就注册不了 passkey，
// 有个免 passkey 的入口能省掉一堆手工操作。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/zzjcool/anotify/internal/auth"
	"github.com/zzjcool/anotify/internal/store"
)

func main() {
	dbPath := flag.String("db", "./anotify.db", "SQLite 路径")
	username := flag.String("username", "demo", "用户名")
	admin := flag.Bool("admin", false, "设为超管角色")
	autoLoginFile := flag.String("autologin-file", "", "写一个自动登录页到指定路径（开发用；空=不写）")
	// #598⑤：重签要先验身；E2E 走不了 WebAuthn，所以播种一个密码当「当前密码」（由 harness 取）。
	password := flag.String("password", "", "同时设置密码登录的口令（空=不设密码）")
	demo := flag.Bool("demo", false, "播种 v4 示例资源并用真实 HTTP 投递事件（需要 -demo-url 的服务器在跑；幂等）")
	demoURL := flag.String("demo-url", "http://localhost:8080", "-demo 要连的服务器地址（事件走 HTTP、节点走 WS，都靠它）")
	demoFollow := flag.Int("demo-follow-sec", 25, "-demo 有候选节点时等任务进终态的上限秒数")
	flag.Parse()

	db, err := store.Open(*dbPath)
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()

	var uid string
	if u, err := db.GetUserByUsername(*username); err == nil && u != nil {
		uid = u.ID
		log.Printf("用户 %s 已存在: %s", *username, uid)
		if *admin && u.Role != store.RoleAdmin {
			if _, err := db.UpdateUserRole(ctx, uid, store.RoleAdmin); err != nil {
				log.Fatal(err)
			}
			log.Printf("用户 %s 已提权为 admin", *username)
		}
	} else {
		role := store.RoleMember
		if *admin {
			role = store.RoleAdmin
		}
		u := &store.User{ID: store.NewUserID(), Username: *username, DisplayName: *username, Role: role, CreatedAt: store.Now()}
		// 注册即得 default 命名空间（契约 A1，同事务）—— seed 工具也走同一条规则，别绕开。
		// 组织层已在迁移 14 删除（#204），命名空间是唯一隔离边界。
		if _, err := db.RegisterUser(ctx, u); err != nil {
			log.Fatal(err)
		}
		uid = u.ID
	}
	// 示例数据落在本部署最早的命名空间上（DefaultNamespaceID 是迁移/后台任务的入口，
	// 不是 HTTP 路径：HTTP 缺 namespaceId 一律 400，绝不回退）。
	nsID, err := db.DefaultNamespaceID(ctx)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("命名空间就绪: %s", nsID)

	km := auth.NewKeyManager(db)
	sendPlain, _, err := km.CreateKey(uid, "dev-send", []string{"notify:send"})
	if err != nil {
		log.Fatal(err)
	}

	var seededSession string
	if *password != "" {
		if verr := auth.ValidatePassword(*password); verr != nil {
			log.Fatal(verr)
		}
		svc, err := auth.NewService(db, auth.Config{
			RPDisplayName: "Anotify DevSeed",
			RPID:          "localhost",
			RPOrigins:     []string{"http://localhost"},
		})
		if err != nil {
			log.Fatal(err)
		}
		status, err := svc.PasswordStatus(uid)
		if err != nil {
			log.Fatal(err)
		}
		matched := false
		if status.HasPassword {
			// #598：devseed 要对同一个库可重跑——先证明参数就是既有口令，不一致才重设。
			if tok, err := svc.LoginWithPassword(*username, *password, "devseed · CLI"); err == nil {
				matched = true
				seededSession = tok
			} else if !errors.Is(err, auth.ErrInvalidCredentials) {
				log.Fatal(err)
			} else if err := db.SetUserPassword(uid, "", store.Now()); err != nil {
				log.Fatal(err)
			}
		}
		if !matched {
			st, err := svc.SetPassword(uid, "", *password)
			if err != nil {
				log.Fatal(err)
			}
			// 两列都是秒精度，判据是 >=：等过这一秒再建会话，否则种子库会被判成「本会话内刚设」。
			for time.Now().Unix() <= st.UpdatedAt {
				time.Sleep(20 * time.Millisecond) // backoff-exempt: 种子工具的节流，不可取消也无害
			}
		}
		fmt.Printf("PASSWORD=%s\n", *password)
	}

	if seededSession == "" {
		sm := auth.NewSessionManager(db, 0, false)
		sess, err := sm.Create(uid, "devseed · CLI")
		if err != nil {
			log.Fatal(err)
		}
		seededSession = sess.Token
	}

	fmt.Printf("UID=%s\n", uid)
	fmt.Printf("SEND_KEY=%s\n", sendPlain)
	fmt.Printf("SESSION=%s\n", seededSession) // 令牌原文只在这里交给开发工具；库里只存哈希
	if u, err := db.GetUserByID(uid); err == nil {
		fmt.Printf("ROLE=%s\n", u.Role)
	}

	if *demo {
		// 注意：必须在 sendPlain 生成之后——事件通过 HTTP + API Key 投递
		if err := runDemo(ctx, db, nsID, *demoURL, sendPlain, *demoFollow); err != nil {
			log.Fatalf("-demo 失败: %v", err)
		}
	}

	if *autoLoginFile != "" {
		if err := writeAutoLoginPage(*autoLoginFile, seededSession, *username); err != nil {
			log.Fatalf("写自动登录页失败: %v", err)
		}
		log.Printf("自动登录页已写入: %s", *autoLoginFile)
	}
}

// autoLoginPage 是自动登录页的模板。
//
// 设计要点：
//   - session **内嵌在页面里**，不经过 URL/日志/Referer——它是个长期凭据，
//     放到 query 上会漏进 access log 和 Referer 头。
//   - 用 location.replace 而不是 href：不在浏览器历史里留一条能回退的登录页。
//   - 页面只在开发模式存在（dev.sh 生成、.gitignore 忽略、退出时删除）。
const autoLoginPage = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>开发登录 · Anotify</title>
<style>
  :root { color-scheme: dark; }
  body { margin:0; min-height:100vh; display:grid; place-items:center;
         background:#0a0a0b; color:#e4e4e7;
         font:14px/1.6 ui-sans-serif,system-ui,-apple-system,"Segoe UI",sans-serif; }
  .card { max-width:26rem; padding:2rem; border-radius:1rem;
          background:#131316; box-shadow:0 0 0 1px rgba(255,255,255,.06); }
  h1 { margin:0 0 .5rem; font-size:1.05rem; font-weight:600; color:#fafafa; }
  p { margin:.5rem 0; color:#a1a1aa; }
  code { color:#a5b4fc; font-family:ui-monospace,SFMono-Regular,Menlo,monospace; }
  .ok { color:#4ade80; }
  .err { color:#f87171; }
  .bar { height:3px; border-radius:2px; background:#27272a; overflow:hidden; margin-top:1rem; }
  .bar > i { display:block; height:100%; width:0; background:#6366f1; transition:width .3s; }
</style>
</head>
<body>
<div class="card">
  <h1>开发模式自动登录</h1>
  <p>用户 <code>__USERNAME__</code> · 即将跳转工作台…</p>
  <p id="status">正在写入会话…</p>
  <div class="bar"><i id="bar"></i></div>
  <noscript><p class="err">需要启用 JavaScript。</p></noscript>
</div>
<script>
(function () {
  "use strict";
  var SESSION = "__SESSION__";
  var bar = document.getElementById("bar");
  var status = document.getElementById("status");

  // 跟 dev.sh 保持同一个跳转目标（默认总览）
  var next = new URLSearchParams(location.search).get("next") || "/index.html";

  try {
    // httpOnly 拿不到，但这里只是开发页；Secure 由 https 决定，
    // http://localhost 下写 Secure cookie 浏览器会静默丢弃，所以按协议判断。
    var attrs = "; path=/; samesite=lax";
    if (location.protocol === "https:") attrs += "; secure";
    document.cookie = "anotify_session=" + encodeURIComponent(SESSION) + attrs;
    bar.style.width = "100%";
    status.textContent = "会话已写入，跳转中…";
    status.className = "ok";
    setTimeout(function () { location.replace(next); }, 250);
  } catch (e) {
    status.textContent = "写入失败：" + e.message;
    status.className = "err";
  }
})();
</script>
</body>
</html>
`

// writeAutoLoginPage 把自动登录页写到指定路径（开发辅助）。
func writeAutoLoginPage(path, session, username string) error {
	html := strings.NewReplacer(
		"__SESSION__", session,
		"__USERNAME__", username,
	).Replace(autoLoginPage)
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	// 0600：里面含会话凭据，别让同机其他用户读到
	return os.WriteFile(path, []byte(html), 0o600)
}
