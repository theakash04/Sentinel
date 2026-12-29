package engine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTuningFor(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name string
		mem  int64
		want Tuning
	}{
		{"unknown", 0, Tuning{PackSizeMiB: 128}},
		{"Pi Zero", 427 * mib, Tuning{PackSizeMiB: 16, Connections: 2, GOGC: 20}},
		{"1 GB Pi", 906 * mib, Tuning{PackSizeMiB: 16, Connections: 2, GOGC: 20}},
		{"2 GB Pi", 1850 * mib, Tuning{PackSizeMiB: 32, Connections: 3}},
		{"4 GB Pi", 3790 * mib, Tuning{PackSizeMiB: 32, Connections: 3}},
		{"server", 16000 * mib, Tuning{PackSizeMiB: 128}},
	} {
		if got := TuningFor(tc.mem); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestMemoryReaders(t *testing.T) {
	file := func(content string) string {
		p := filepath.Join(t.TempDir(), "f")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if got := memTotal(file("MemTotal:         437108 kB\nMemFree:           61544 kB\n")); got != 437108*1024 {
		t.Errorf("MemTotal = %d", got)
	}
	for content, want := range map[string]int64{"268435456\n": 256 << 20, "max\n": 0, "": 0} {
		if got := cgroupLimit(file(content)); got != want {
			t.Errorf("cgroup limit %q = %d, want %d", content, got, want)
		}
	}
	// cgroup v1 writes "no limit" as a huge number, which is above any real MemTotal
	if got := cgroupLimit(file("9223372036854771712\n")); got < 1<<60 {
		t.Errorf("cgroup v1 without a limit = %d", got)
	}
	if memTotal("/nonexistent") != 0 || cgroupLimit("/nonexistent") != 0 {
		t.Error("a missing file means unknown")
	}
	if AvailableMemory() <= 0 {
		t.Error("this machine's memory should be known")
	}
}
