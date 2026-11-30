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

// ProcStartTime 返回 pid 在本次开机内的启动时刻（/proc/<pid>/stat 第 22 字段，
// jiffies 计数）。ok=false = 进程不存在或 /proc 不可读。
//
// 它和 pid 一起构成进程身份：同一次开机内 pid 被复用，starttime 必然不同，所以
// 「pgid 存活」不再等于「还是我启动的那个进程组」（#797）。
func ProcStartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return 0, false
	}
	fields := strings.Fields(string(raw[i+1:]))
	const startField = 19
	if len(fields) <= startField {
		return 0, false
	}
	start, err := strconv.ParseInt(fields[startField], 10, 64)
	if err != nil {
		return 0, false
	}
	return start, true
}
