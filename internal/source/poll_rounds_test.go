package source

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPollerRunWaitsForInFlightRounds 钉住 #948 的第二处无主 goroutine：Run 在 ctx 取消时
// 必须等满在飞的轮次再返回。轮次尾部的租约释放走 context.WithoutCancel（它本来就该在取消
// 之后仍然落库），所以 Run 一提前返回，App.WaitBackground 就放行 db.Close() —— 那笔写会
// 撞上 `database is closed`，租约留在未来 ⇒ 重启后该源在 TimeoutMs+60s 内静默停更。
//
// 观测手段：另一条连接持 SQLite 写锁（WAL 下读照常），释放写被挡住时 Run 不许返回；
// 放锁后 Run 返回且租约列已清空。
func TestPollerRunWaitsForInFlightRounds(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	arrived := make(chan struct{})
	var once sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(arrived) })
		<-release
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(func() {
		unblock()
		server.Close()
	})

	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, server.URL))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- f.runs.Run(ctx, 5*time.Millisecond) }()

	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("轮询没有打到目标 URL：Sweep 没起轮次")
	}

	hold, err := f.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("持写锁: %v", err)
	}
	t.Cleanup(func() { _ = hold.Rollback() })
	cancel()

	var blocked int64
	if err := f.db.QueryRow(`SELECT COALESCE(poll_lease_until, 0) FROM sources WHERE id = ?`,
		f.source(t).ID).Scan(&blocked); err != nil {
		t.Fatalf("读租约列: %v", err)
	}
	if blocked == 0 {
		t.Fatal("取消之后租约立刻被释放了：写锁没挡住释放，本用例没测到「等轮次」")
	}
	select {
	case err := <-runDone:
		t.Fatalf("Run 在飞轮次退完前就返回了（err=%v）：db.Close() 会与它的租约释放并发", err)
	default:
	}

	unblock()
	if err := hold.Rollback(); err != nil {
		t.Fatalf("放写锁: %v", err)
	}
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run 返回 %v，want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("轮次退完后 Run 没有返回")
	}

	var until int64
	if err := f.db.QueryRow(`SELECT COALESCE(poll_lease_until, 0) FROM sources WHERE id = ?`,
		f.source(t).ID).Scan(&until); err != nil {
		t.Fatalf("读租约列: %v", err)
	}
	if until != 0 {
		t.Fatalf("poll_lease_until = %d：Run 返回时租约还没释放（重启后该源会静默停更）", until)
	}
}

// TestPollRoundPanicIsRecovered 钉住 #948 的 panic 隔离：轮次**里面**的一次 panic 被吸收成一条
// 结构化 ERROR（带 goroutine 名与栈），进程存活；而且轮次登记、inflight 与租约还都收干净了 ——
// 少了这条 deferred Done，Run 会永久卡在 drainRounds 上，停机直接挂死；少了 release，租约留在
// 未来，重启后该源在 TimeoutMs+60s 内静默停更。
//
// panic 必须落在 r.round 内（这里是注入的 RoundTrip）而不是 defer 的参数求值处（src=nil）：
// 后者只能证明「包裹层能 recover 一次」，done/release 根本没登记（#948 review）。
func TestPollRoundPanicIsRecovered(t *testing.T) {
	var buf bytes.Buffer
	f := newFixture(t, fmt.Sprintf(pollEnvelopeCfg, "http://127.0.0.1:9/"))
	f.runs.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError}))
	f.runs.loopback = &http.Client{Transport: panickingTransport{}}
	src := f.source(t)

	lease, ok := f.runs.claim(context.Background(), src)
	if !ok {
		t.Fatal("抢 poll 租约失败：本用例需要一个真实租约来证明 panic 之后它会释放")
	}
	if err := f.runs.begin(src.ID); err != nil {
		t.Fatalf("收尾开始前 begin 应成功: %v", err)
	}
	if !f.runs.enterRound() {
		t.Fatal("收尾开始前 enterRound 应成功")
	}
	f.runs.runRound(context.Background(), src, lease)

	out := buf.String()
	if !strings.Contains(out, `event=runtime.goroutine.panic`) || !strings.Contains(out, "goroutine=poll.round") {
		t.Fatalf("轮次的 panic 没有被记成一条可指认的 ERROR：%s", out)
	}
	if !strings.Contains(out, "panic in poll round") {
		t.Fatalf("记的不是轮次里那次 panic：%s", out)
	}

	if err := f.runs.begin(src.ID); err != nil {
		t.Fatalf("panic 之后 inflight 没清：该源下一轮会被当成「已有在飞」永远 skip: %v", err)
	}
	f.runs.done(src.ID)

	var until int64
	if err := f.db.QueryRow(`SELECT COALESCE(poll_lease_until, 0) FROM sources WHERE id = ?`, src.ID).Scan(&until); err != nil {
		t.Fatalf("读租约列: %v", err)
	}
	if until != 0 {
		t.Fatalf("poll_lease_until = %d：panic 之后租约没释放（重启后该源会静默停更）", until)
	}

	drained := make(chan struct{})
	go func() {
		f.runs.drainRounds()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		t.Fatal("panic 之后轮次计数没有归零：Run 会永久卡在 drainRounds 上")
	}
	if f.runs.enterRound() {
		t.Fatal("drainRounds 之后 enterRound 仍返回 true：收尾期间还会起新轮")
	}
}

type panickingTransport struct{}

func (panickingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	panic("panic in poll round")
}
