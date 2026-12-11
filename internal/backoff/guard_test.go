package backoff

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/zzjcool/anotify/internal/guardtest"
)

var (
	curveMultiply = regexp.MustCompile(`\*=`)
	funcHeader    = regexp.MustCompile(`^func\s`)
	timerWait     = regexp.MustCompile(`time\.NewTimer\(`)
	afterWait     = regexp.MustCompile(`time\.After\(`)
	timerReuse    = regexp.MustCompile(`\.Reset\(`)
	selectCase    = regexp.MustCompile(`^\s*case\s`)
	loopHeader    = regexp.MustCompile(`\bfor\b`)
	sleepFloor    = regexp.MustCompile(`\bd <= 0\b`)
	sleepSelect   = regexp.MustCompile(`<-ctx\.Done\(\)`)
	timerReceive  = regexp.MustCompile(`<-\s*[A-Za-z_]\w*\.C\b`)
	blockingSleep = regexp.MustCompile(`\btime\.Sleep\(`)
	exemptTag     = "backoff-exempt"
)

func scanCurves(files []guardtest.Source) []string {
	var bad []string
	for _, f := range files {
		lines := strings.Split(f.Body, "\n")
		for i, line := range lines {
			if curveMultiply.MatchString(guardtest.StripComment(line)) && !guardtest.ExemptNear(lines, i, exemptTag) {
				bad = append(bad, fmt.Sprintf("%s:%d %s", f.Path, i+1, strings.TrimSpace(line)))
			}
		}
	}
	return bad
}

func funcChunks(lines []string) [][2]int {
	var chunks [][2]int
	for i := 0; i < len(lines); i++ {
		if !funcHeader.MatchString(lines[i]) {
			continue
		}
		depth, opened, end := 0, false, len(lines)
		for j := i; j < len(lines); j++ {
			code := guardtest.StripComment(lines[j])
			depth += strings.Count(code, "{") - strings.Count(code, "}")
			opened = opened || strings.Contains(code, "{")
			if opened && depth <= 0 {
				end = j + 1
				break
			}
		}
		chunks = append(chunks, [2]int{i, end})
		i = end - 1
	}
	return chunks
}

func scanSleeps(files []guardtest.Source) []string {
	var bad []string
	for _, f := range files {
		lines := strings.Split(f.Body, "\n")
		for i, line := range lines {
			if blockingSleep.MatchString(guardtest.StripComment(line)) && !guardtest.ExemptNear(lines, i, exemptTag) {
				bad = append(bad, fmt.Sprintf("%s:%d %s", f.Path, i+1, strings.TrimSpace(guardtest.StripComment(line))))
			}
		}
		for _, chunk := range funcChunks(lines) {
			start, end := chunk[0], chunk[1]
			timer, after, floor, cancelled, reused, looping, received, cases := false, false, false, false, false, false, false, 0
			for j := start; j < end; j++ {
				code := guardtest.StripComment(lines[j])
				timer = timer || timerWait.MatchString(code)
				after = after || afterWait.MatchString(code)
				floor = floor || sleepFloor.MatchString(code)
				cancelled = cancelled || sleepSelect.MatchString(code)
				reused = reused || timerReuse.MatchString(code)
				looping = looping || loopHeader.MatchString(code)
				received = received || timerReceive.MatchString(code)
				if selectCase.MatchString(code) {
					cases++
				}
			}
			oneShot := !reused
			handRolled := oneShot &&
				(timer && (cancelled && cases == 2 || floor && cases <= 2 || cases <= 1 && received) ||
					after && cancelled && cases == 2 && !looping)
			if !handRolled {
				continue
			}
			exempt := false
			for j := start; j < end; j++ {
				exempt = exempt || guardtest.ExemptNear(lines, j, exemptTag)
			}
			if !exempt {
				bad = append(bad, fmt.Sprintf("%s:%d %s", f.Path, start+1, strings.TrimSpace(lines[start])))
			}
		}
	}
	return bad
}

func TestNoHandRolledBackoff(t *testing.T) {
	if bad := scanCurves(guardtest.Scan(t, "internal/backoff")); len(bad) > 0 {
		t.Fatalf(`手写退避曲线（#1166）：同一概念只能有 internal/backoff.Options/Seconds 一份实现：
  %s
确属非退避的累乘用 `+"`// "+exemptTag+": <理由>`"+` 显式豁免。`, strings.Join(bad, "\n  "))
	}
}

func TestNoLocalSleep(t *testing.T) {
	if bad := scanSleeps(guardtest.Scan(t, "internal/backoff")); len(bad) > 0 {
		t.Fatalf(`手写可取消等待（#1166）：一律走 backoff.SleepCtx（d <= 0 返回 ctx.Err()），不可取消的阻塞等待不写：
  %s
确有正当理由的位置用 `+"`// "+exemptTag+": <理由>`"+` 显式豁免。`, strings.Join(bad, "\n  "))
	}
}

func TestHandRolledBackoffGuardCriteria(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "duration 累乘曲线",
			body: "package x\n\nfunc grow(attempt int) time.Duration {\n\tout := time.Second\n\tfor i := 0; i < attempt; i++ {\n\t\tout *= time.Duration(2)\n\t}\n\treturn out\n}\n",
			want: 1,
		},
		{
			name: "秒级累乘曲线",
			body: "package x\n\nfunc secs(n int) float64 {\n\tsec := 5.0\n\tfor i := 1; i < n; i++ {\n\t\tsec *= float64(2)\n\t}\n\treturn sec\n}\n",
			want: 1,
		},
		{
			name: "无括号的整数累乘",
			body: "package x\n\nfunc grow(attempt int, delay time.Duration) time.Duration {\n\tfor i := 1; i < attempt && delay < 30*time.Minute; i++ {\n\t\tdelay *= 2\n\t}\n\treturn delay\n}\n",
			want: 1,
		},
		{
			name: "与时间无关的累乘（已知误报面，用豁免标记放行）",
			body: "package x\n\nfunc widen(n int) int {\n\tn *= 2\n\treturn n\n}\n",
			want: 1,
		},
		{
			name: "显式豁免标记",
			body: "package x\n\nfunc grow(n int) float64 {\n\tsize := 1 << n // " + exemptTag + ": 位宽不是时间\n\tsize *= float64(2)\n\treturn size\n}\n",
			want: 0,
		},
		{
			name: "共享实现自身",
			body: "package x\n\nfunc delay(o Options) time.Duration { return o.Delay(3).Wait(2) }\n",
			want: 0,
		},
	}
	for _, tc := range cases {
		if got := scanCurves([]guardtest.Source{{Path: tc.name + ".go", Body: tc.body}}); len(got) != tc.want {
			t.Fatalf("%s：命中 %d 条（want %d）：%v", tc.name, len(got), tc.want, got)
		}
	}
}

func TestLocalSleepGuardCriteria(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "标准 sleep 形状",
			body: "package x\n\nfunc pause(ctx context.Context, d time.Duration) error {\n\tif d <= 0 {\n\t\treturn ctx.Err()\n\t}\n\ttimer := time.NewTimer(d)\n\tdefer timer.Stop()\n\tselect {\n\tcase <-timer.C:\n\t\treturn nil\n\tcase <-ctx.Done():\n\t\treturn ctx.Err()\n\t}\n}\n",
			want: 1,
		},
		{
			name: "无 d<=0 兜底的 sleep 形状",
			body: "package x\n\nfunc pause(ctx context.Context, d time.Duration) error {\n\ttimer := time.NewTimer(d)\n\tdefer timer.Stop()\n\tselect {\n\tcase <-ctx.Done():\n\t\treturn ctx.Err()\n\tcase <-timer.C:\n\t\treturn nil\n\t}\n}\n",
			want: 1,
		},
		{
			name: "改名后的同一份等待",
			body: "package x\n\nfunc pause(ctx context.Context, timeout time.Duration) error {\n\ttimer := time.NewTimer(timeout)\n\tdefer timer.Stop()\n\tselect {\n\tcase <-timer.C:\n\t\treturn nil\n\tcase <-ctx.Done():\n\t\treturn ctx.Err()\n\t}\n}\n",
			want: 1,
		},
		{
			name: "time.After 的一次性等待",
			body: "package x\n\nfunc pause(ctx context.Context, d time.Duration) error {\n\tselect {\n\tcase <-time.After(d):\n\t\treturn nil\n\tcase <-ctx.Done():\n\t\treturn ctx.Err()\n\t}\n}\n",
			want: 1,
		},
		{
			name: "只有 d<=0 兜底的 timer 等待",
			body: "package x\n\nfunc pause(d time.Duration) {\n\tif d <= 0 {\n\t\treturn\n\t}\n\ttimer := time.NewTimer(d)\n\tdefer timer.Stop()\n\t<-timer.C\n}\n",
			want: 1,
		},
		{
			name: "不可取消的阻塞等待",
			body: "package x\n\nfunc retry() { time.Sleep(10 * time.Millisecond) }\n",
			want: 1,
		},
		{
			name: "只等 timer 通道的阻塞等待",
			body: "package x\n\nfunc pause(d time.Duration) {\n\ttimer := time.NewTimer(d)\n\tdefer timer.Stop()\n\t<-timer.C\n}\n",
			want: 1,
		},
		{
			name: "select 里只有一个 timer case",
			body: "package x\n\nfunc pause(d time.Duration) {\n\ttimer := time.NewTimer(d)\n\tdefer timer.Stop()\n\tselect {\n\tcase <-timer.C:\n\t}\n}\n",
			want: 1,
		},
		{
			name: "ctx 非阻塞检查 + 裸 <-timer.C 的等待",
			body: "package x\n\nfunc pause(ctx context.Context, d time.Duration) error {\n\ttimer := time.NewTimer(d)\n\tdefer timer.Stop()\n\tselect {\n\tcase <-ctx.Done():\n\t\treturn ctx.Err()\n\tdefault:\n\t}\n\t<-timer.C\n\treturn nil\n}\n",
			want: 1,
		},
		{
			name: "周期循环里复用的 timer",
			body: "package x\n\nfunc (s *Sweeper) Run(ctx context.Context, interval time.Duration) error {\n\ttimer := time.NewTimer(interval)\n\tdefer timer.Stop()\n\tfor {\n\t\tselect {\n\t\tcase <-ctx.Done():\n\t\t\treturn ctx.Err()\n\t\tcase <-timer.C:\n\t\t}\n\t\ttimer.Reset(interval)\n\t}\n}\n",
			want: 0,
		},
		{
			name: "带第三个结果通道的请求超时",
			body: "package x\n\nfunc (h *Hub) request(ctx context.Context, timeout time.Duration, reply <-chan res) (res, error) {\n\ttimer := time.NewTimer(timeout)\n\tdefer timer.Stop()\n\tselect {\n\tcase <-ctx.Done():\n\t\treturn res{}, ctx.Err()\n\tcase <-timer.C:\n\t\treturn res{}, ErrTimeout\n\tcase out := <-reply:\n\t\treturn out, nil\n\t}\n}\n",
			want: 0,
		},
		{
			name: "循环里重新 After 的节奏",
			body: "package x\n\nfunc (a *api) stream(ctx context.Context) {\n\tfor {\n\t\tselect {\n\t\tcase <-ctx.Done():\n\t\t\treturn\n\t\tcase <-time.After(pollInterval):\n\t\t}\n\t}\n}\n",
			want: 0,
		},
		{
			name: "没有 ctx 的两 case 请求超时",
			body: "package x\n\nfunc (t *tracker) wait(d time.Duration) {\n\ttimer := time.NewTimer(d)\n\tdefer timer.Stop()\n\tfor {\n\t\tselect {\n\t\tcase <-t.changed:\n\t\tcase <-timer.C:\n\t\t\treturn\n\t\t}\n\t}\n}\n",
			want: 0,
		},
		{
			name: "时钟包装把 timer 交出去",
			body: "package x\n\nfunc (Real) NewTimer(d time.Duration) Timer { return &realTimer{t: time.NewTimer(d)} }\n",
			want: 0,
		},
		{
			name: "注入缝上的薄委托不是第二份实现",
			body: "package x\n\nfunc (c *Client) sleep(ctx context.Context, d time.Duration) error {\n\tif c.Sleep != nil {\n\t\treturn c.Sleep(ctx, d)\n\t}\n\treturn SleepCtx(ctx, d)\n}\n",
			want: 0,
		},
		{
			name: "共享实现自身",
			body: "package x\n\nfunc pause(ctx context.Context, d time.Duration) error { return SleepCtx(ctx, d) }\n",
			want: 0,
		},
		{
			name: "豁免标记",
			body: "package x\n\nfunc demo() { time.Sleep(20 * time.Millisecond) } // " + exemptTag + ": 演示节奏\n",
			want: 0,
		},
	}
	for _, tc := range cases {
		if got := scanSleeps([]guardtest.Source{{Path: tc.name + ".go", Body: tc.body}}); len(got) != tc.want {
			t.Fatalf("%s：命中 %d 条（want %d）：%v", tc.name, len(got), tc.want, got)
		}
	}
}
