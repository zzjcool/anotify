// Package timefmt 是全仓唯一的 wire 时间格式化实现（#1166）：Unix/UnixOrEmpty 解秒级事实（UTC），Time/Nano 格式化已有的 time.Time（按值原样，不隐式换时区），全仓只允许 RFC3339 与 RFC3339Nano 两种输出口径。
package timefmt

import "time"

func Unix(sec int64) string {
	return time.Unix(sec, 0).UTC().Format(time.RFC3339)
}

func UnixOrEmpty(sec int64) string {
	if sec <= 0 {
		return ""
	}
	return Unix(sec)
}

func Time(t time.Time) string {
	return t.Format(time.RFC3339)
}

func Nano(t time.Time) string {
	return t.Format(time.RFC3339Nano)
}
