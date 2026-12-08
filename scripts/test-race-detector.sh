#!/bin/sh
set -eu

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

cd "$tmp"
printf 'module raceprobe\n\ngo 1.21\n' > go.mod
cat > race_test.go <<'GO'
package raceprobe

import (
	"sync"
	"testing"
)

func TestPlantedRace(t *testing.T) {
	var wg sync.WaitGroup
	n := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n++
		}()
	}
	wg.Wait()
	_ = n
}
GO

if GOFLAGS= go test -race ./... > out.log 2>&1; then
	echo "❌ 植入的数据竞争没有被抓到：-race 失效，test-race 的绿就是假绿"
	exit 1
fi
if ! grep -q 'DATA RACE' out.log; then
	echo "❌ -race 失败了，但不是数据竞争（先把检测器修好）："
	cat out.log
	exit 1
fi
echo "✅ -race 抓到植入的数据竞争（检测器是活的）"
