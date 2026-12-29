package engine

import (
	"bufio"
	"bytes"
	"os"
	"strconv"
	"strings"
)

// Tuning is how much memory and scratch space restic may use on this machine.
// restic buffers up to Connections+1 packs of PackSizeMiB in the temp directory.
type Tuning struct {
	PackSizeMiB int
	Connections int // 0 = restic's default (5)
	GOGC        int // garbage collector target; 0 = restic's default
}

// restic's accepted --pack-size range, in MiB.
const (
	MinPackSizeMiB = 4
	MaxPackSizeMiB = 128
)

// TuningFor picks settings for a machine with mem bytes of memory (0 =
// unknown). Large packs keep the number of Drive API calls low, which is what
// limits a server; a small board runs out of memory long before that matters.
func TuningFor(mem int64) Tuning {
	switch {
	case mem > 0 && mem < 1<<30: // Pi Zero, Pi 1 to 3, 1 GB Pi 4: ~48 MiB of scratch
		return Tuning{PackSizeMiB: 16, Connections: 2, GOGC: 20}
	case mem > 0 && mem < 4<<30: // 2 and 4 GB boards, small VPSes: ~128 MiB
		return Tuning{PackSizeMiB: 32, Connections: 3}
	default: // ~768 MiB
		return Tuning{PackSizeMiB: 128}
	}
}

// AvailableMemory returns the memory this process may use in bytes: the
// machine's, or the container's limit if that is lower. 0 means unknown.
func AvailableMemory() int64 {
	mem := memTotal("/proc/meminfo")
	for _, p := range []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"} {
		if l := cgroupLimit(p); l > 0 && (mem == 0 || l < mem) {
			mem = l
		}
	}
	return mem
}

func memTotal(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text()) // "MemTotal:  926996 kB"
		if len(f) >= 2 && f[0] == "MemTotal:" {
			kb, _ := strconv.ParseInt(f[1], 10, 64)
			return kb * 1024
		}
	}
	return 0
}

// cgroupLimit reads a cgroup memory limit; "max" (v2) and a missing file mean
// there is none.
func cgroupLimit(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}
