package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWaitInflightReportsBlockedRequestIDs(t *testing.T) {
	app := &App{inflight: newInflightTracker()}
	started := make(chan struct{})
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})
	ts := httptest.NewServer(app.WrapHandler(mux))
	defer ts.Close()

	requested := make(chan struct{})
	go func() {
		defer close(requested)
		resp, err := http.Get(ts.URL + "/slow")
		if err != nil {
			return
		}
		resp.Body.Close()
	}()
	<-started

	if left := app.WaitInflight(0); len(left) != 1 || left[0] == "" {
		t.Fatalf("WaitInflight 必须报出仍在跑的请求的 request id, got %v", left)
	}
	held := app.InflightRequestIDs()
	if len(held) != 1 || held[0] == "" {
		t.Fatalf("InflightRequestIDs 必须报出仍在跑的请求, got %v", held)
	}

	done := make(chan []string, 1)
	go func() { done <- app.WaitInflight(5 * time.Second) }()
	close(release)
	select {
	case left := <-done:
		if len(left) != 0 {
			t.Fatalf("handler 返回后 WaitInflight 仍报在跑, got %v", left)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitInflight 没有在 handler 返回后放行")
	}
	<-requested
	if ids := app.InflightRequestIDs(); len(ids) != 0 {
		t.Fatalf("请求结束后不应再有在飞请求, got %v", ids)
	}
}

func TestWaitInflightEmptyAppIsNoop(t *testing.T) {
	var app *App
	if left := app.WaitInflight(time.Second); left != nil {
		t.Fatalf("nil App 应返回 nil, got %v", left)
	}
	if ids := app.InflightRequestIDs(); ids != nil {
		t.Fatalf("nil App 的 InflightRequestIDs 应为 nil, got %v", ids)
	}
}
