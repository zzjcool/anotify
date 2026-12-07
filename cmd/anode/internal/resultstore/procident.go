package resultstore

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

// BootID 返回本次开机的随机标识（/proc/sys/kernel/random/boot_id）。
//
// 空串 = 读不到（非 Linux / 受限环境）：调用方只能退回「按 pgid 存活」判断。
// 它用来分辨「pgid 是宿主机重启后回绕复用的」——那种情况下组里跑的是别人的
// 进程，历史记录绝不能对它 kill(-pgid)（#797）。
func BootID() string {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// StatSample 是一次 /proc/<pid>/stat 采样。
type StatSample struct {
	PGRP      int
	StartTime int64
	CPUTicks  int64
}

// ProcStat 是 /proc/<pid>/stat 的唯一解析器。ok=false = 进程不存在或不可读。
//
// 此前 runner 与 resultstore 各有一份（字段偏移写死在两处）：任何一份被调都会让同一个组
// 在「能不能 kill」和「有没有进展」两边算出不同身份（#927）。
func ProcStat(pid int) (StatSample, bool) {
	if pid <= 0 {
		return StatSample{}, false
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return StatSample{}, false
	}
	// 按最后一个 ')' 切：comm 里可能有空格和括号；切完 fields[0] 是 state，故 pgrp=[2]、starttime=[19]、utime/stime=[11]/[12]。
	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return StatSample{}, false
	}
	fields := strings.Fields(string(raw[i+1:]))
	if len(fields) < 20 {
		return StatSample{}, false
	}
	pgrp, err := strconv.Atoi(fields[2])
	if err != nil {
		return StatSample{}, false
	}
	start, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return StatSample{}, false
	}
	utime, err := strconv.ParseInt(fields[11], 10, 64)
	if err != nil {
		return StatSample{}, false
	}
	stime, err := strconv.ParseInt(fields[12], 10, 64)
	if err != nil {
		return StatSample{}, false
	}
	return StatSample{PGRP: pgrp, StartTime: start, CPUTicks: utime + stime}, true
}

// ProcStartTime 返回 pid 在本次开机内的启动时刻（jiffies 计数），是进程身份的唯一事实源。
// ok=false = 进程不存在或 /proc 不可读。
//
// 它和 pid 一起构成进程身份：同一次开机内 pid 被复用，starttime 必然不同，所以
// 「pgid 存活」不再等于「还是我启动的那个进程组」（#797）。
func ProcStartTime(pid int) (int64, bool) {
	sample, ok := ProcStat(pid)
	if !ok {
		return 0, false
	}
	return sample.StartTime, true
}
