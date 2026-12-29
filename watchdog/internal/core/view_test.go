package core

import (
	"encoding/json"
	"flag"
	"os"
	"testing"

	"github.com/sentinel-backup/sentinel/internal/hb"
)

var update = flag.Bool("update", false, "rewrite testdata/view-vector.json")

// viewVector is shared with the Worker tests: the same heartbeats must give
// byte-identical dashboard views in Go and TypeScript.
type viewVector struct {
	Machine    MachineConfig `json:"machine"`
	Heartbeats []struct {
		Now int64      `json:"now"`
		HB  hb.Payload `json:"hb"`
	} `json:"heartbeats"`
	Now    int64         `json:"now"`
	Expect []MachineView `json:"expect"` // [never seen, after heartbeats]
}

func TestViewVector(t *testing.T) {
	const path = "../../testdata/view-vector.json"
	t1 := true
	f := false
	v := viewVector{Machine: MachineConfig{ID: "v1", Secret: "view-vector-secret-xyz", IntervalS: 3600, GraceS: 600}, Now: 1_800_010_000}
	add := func(now int64, p hb.Payload) {
		v.Heartbeats = append(v.Heartbeats, struct {
			Now int64      `json:"now"`
			HB  hb.Payload `json:"hb"`
		}{now, p})
	}
	add(1_800_000_000, hb.Payload{TS: 1_800_000_000, Status: "ok", BytesAdded: 5000, SnapshotID: "aaaa1111", SnapshotCount: 4, RepoSize: 900000, DurationS: 12, IntervalS: 3600, CheckOK: &t1, Version: "v0.1.0"})
	add(1_800_003_600, hb.Payload{TS: 1_800_003_600, Status: "nochange", SnapshotCount: 4, RepoSize: 900000, IntervalS: 3600, DrillOK: &f})
	add(1_800_007_200, hb.Payload{TS: 1_800_007_200, Status: "failed", IntervalS: 3600, Error: "rclone: couldn't connect"})

	st := &MachineState{ID: "v1"}
	for _, h := range v.Heartbeats {
		p := h.HB
		Ingest(v.Machine, st, &p, h.Now)
	}
	got := []MachineView{View(v.Machine, nil, v.Now), View(v.Machine, st, v.Now)}

	if *update {
		v.Expect = got
		b, _ := json.MarshalIndent(v, "", "  ")
		if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var want viewVector
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	gj, _ := json.Marshal(got)
	wj, _ := json.Marshal(want.Expect)
	if string(gj) != string(wj) {
		t.Fatalf("view mismatch\n got %s\nwant %s", gj, wj)
	}
}
