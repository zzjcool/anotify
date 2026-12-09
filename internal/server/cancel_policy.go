package server

import (
	"context"
	"time"
)

const writeGrace = 2 * time.Second

func compensationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), writeGrace)
}
