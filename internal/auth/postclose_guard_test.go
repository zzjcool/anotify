package auth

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
		"关库必须等会话/节流用例的请求 goroutine 全部返回再走 postCloseGuard.CloseForTempDir"+
			"（internal/auth/session_cache_test.go 的 newSessionTestDB）"))
}
