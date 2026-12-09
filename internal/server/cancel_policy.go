package server

import (
	"context"
	"time"
)

// InflightGrace 是关停时等在飞请求收尾的预算；writeGrace 不得超过它（#976）。 @count go test ./internal/server -run TestCompensationGraceFitsInflightGrace -count=1
const InflightGrace = 2 * time.Second

const writeGrace = 2 * time.Second

func compensationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), writeGrace)
}
