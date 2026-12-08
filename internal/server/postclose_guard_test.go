package server

import (
	"log/slog"
	"os"
	"testing"

	"github.com/zzjcool/anotify/internal/store/storetest"
)

var postCloseGuard = storetest.NewGuard()

func TestMain(m *testing.M) {
	prev := slog.Default()
	slog.SetDefault(slog.New(postCloseGuard.Wrap(
		slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))))

	code := m.Run()

	slog.SetDefault(prev)

	os.Exit(postCloseGuard.Report(code,
		"① 真 hub 会话用 newHubServer 建（internal/server/hub_fixture_test.go，seal 后等所有 hub.ServeHTTP 返回）；"+
			"② 生产装配夹具按 cancel → app.WaitBackground() → 关库（internal/server/production_mux_test.go；背压采样是后台写者）"))
}
