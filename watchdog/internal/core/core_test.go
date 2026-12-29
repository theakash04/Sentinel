package core

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
)

type scenario struct {
	Name    string        `json:"name"`
	Machine MachineConfig `json:"machine"`
	Steps   []struct {
		Now    int64       `json:"now"`
		HB     *hb.Payload `json:"hb"`
		Tick   bool        `json:"tick"`
		Expect []string    `json:"expect"`
	} `json:"steps"`
	FinalState string `json:"final_state"`
}

func TestScenarios(t *testing.T) {
	b, err := os.ReadFile("../../testdata/hb-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Scenarios []scenario `json:"scenarios"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Scenarios) == 0 {
		t.Fatal("no scenarios")
	}
	for _, sc := range v.Scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			st := &MachineState{ID: sc.Machine.ID}
			var last int64
			for i, step := range sc.Steps {
				var alerts []Alert
				if step.Tick {
					alerts = Tick(sc.Machine, st, step.Now)
				} else {
					alerts = Ingest(sc.Machine, st, step.HB, step.Now)
				}
				kinds := []string{}
				for _, a := range alerts {
					kinds = append(kinds, a.Kind)
					if a.Text == "" || a.Machine != sc.Machine.ID {
						t.Errorf("step %d: malformed alert %+v", i, a)
					}
				}
				if !reflect.DeepEqual(kinds, step.Expect) {
					t.Fatalf("step %d (now=%d): alerts %v, want %v", i, step.Now, kinds, step.Expect)
				}
				last = step.Now
			}
			if got := Status(sc.Machine, st, last).State; got != sc.FinalState {
				t.Fatalf("final state %s, want %s", got, sc.FinalState)
			}
		})
	}
}

func TestDigest(t *testing.T) {
	cfg := MachineConfig{ID: "m", IntervalS: 3600}
	st := &MachineState{}
	now := int64(2_000_000)
	ok := true
	Ingest(cfg, st, &hb.Payload{TS: now - 7200, Status: hb.StatusOK, BytesAdded: 2 << 20, SnapshotCount: 4, RepoSize: 3 << 30, IntervalS: 3600}, now-7200)
	Ingest(cfg, st, &hb.Payload{TS: now - 3600, Status: hb.StatusNoChange, SnapshotCount: 4, RepoSize: 3 << 30, IntervalS: 3600, DrillOK: &ok}, now-3600)
	d := Digest(cfg, st, now)
	for _, want := range []string{"2 runs, 1 with changes, 0 failed", "2.0 MiB uploaded", "repo 3.0 GiB", "Restore drill: passed"} {
		if !strings.Contains(d, want) {
			t.Errorf("digest missing %q:\n%s", want, d)
		}
	}
}

func TestDigestDue(t *testing.T) {
	mon8 := time.Date(2026, 11, 16, 8, 5, 0, 0, time.UTC).Unix() // a Monday
	if !DigestDue(mon8, 0, time.Monday, 8) {
		t.Fatal("expected due")
	}
	if DigestDue(mon8, mon8-60, time.Monday, 8) {
		t.Fatal("already sent this hour")
	}
	if DigestDue(mon8-3600, 0, time.Monday, 8) {
		t.Fatal("too early")
	}
	if !DigestDue(mon8+20*3600, 0, time.Monday, 8) {
		t.Fatal("the host slept through 08:00: send it late")
	}
	if DigestDue(mon8+20*3600, mon8, time.Monday, 8) {
		t.Fatal("already sent this week")
	}
	if DigestDue(mon8+24*3600, 0, time.Monday, 8) {
		t.Fatal("more than a day late")
	}
	if midnight := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC).Unix(); !DigestDue(midnight, 0, time.Sunday, 0) || DigestDue(midnight-1, 0, time.Sunday, 0) {
		t.Fatal("midnight must work")
	}
}

func TestBytesH(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1 << 30: "1.0 GiB", 41000000000: "38.2 GiB"} {
		if got := bytesH(n); got != want {
			t.Errorf("bytesH(%d) = %s, want %s", n, got, want)
		}
	}
}
