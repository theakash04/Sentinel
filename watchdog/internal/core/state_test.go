package core

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/sentinel-backup/sentinel/internal/hb"
)

// The TypeScript version runs the same scenarios (watchdog/worker/test/state.test.ts).
func TestStateVectors(t *testing.T) {
	b, err := os.ReadFile("../../testdata/state-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Scenarios []struct {
			Name   string          `json:"name"`
			Config Config          `json:"config"`
			State  json.RawMessage `json:"state"`
			Steps  []struct {
				Now      int64       `json:"now"`
				Check    bool        `json:"check"`
				Machine  string      `json:"machine"`
				HB       *hb.Payload `json:"hb"`
				Expect   []string    `json:"expect"`
				Send     *bool       `json:"send"`
				Messages *int        `json:"messages"`
			} `json:"steps"`
			States map[string]string `json:"states"`
			Outbox int               `json:"outbox"`
		} `json:"scenarios"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Scenarios) == 0 {
		t.Fatal("no scenarios")
	}
	for _, sc := range v.Scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			saved := []byte(sc.State)
			var text string
			if string(saved) == "null" {
				saved = nil
			} else if json.Unmarshal(saved, &text) == nil {
				saved = []byte(text) // a damaged file
			}
			var last int64
			for i, step := range sc.Steps {
				st, alerts := LoadState(saved, &sc.Config, step.Now)
				last = step.Now
				if step.Messages != nil {
					due, _ := st.Claim(step.Now)
					if len(due) != *step.Messages {
						t.Fatalf("step %d: %d messages due, want %d", i, len(due), *step.Messages)
					}
					for _, m := range due {
						if step.Send != nil {
							st.Settle(m.ID, *step.Send, step.Now)
						}
					}
				} else {
					if step.HB != nil {
						for _, mc := range sc.Config.Machines {
							if mc.ID == step.Machine {
								alerts = append(alerts, st.Heartbeat(mc, step.HB, step.Now)...)
							}
						}
					}
					alerts = append(alerts, st.Check(&sc.Config, step.Now)...) // every heartbeat also checks
					kinds := []string{}
					for _, a := range alerts {
						kinds = append(kinds, a.Kind)
					}
					if !reflect.DeepEqual(kinds, step.Expect) {
						t.Fatalf("step %d (now=%d): alerts %v, want %v", i, step.Now, kinds, step.Expect)
					}
					st.Queue(&sc.Config, alerts, step.Now)
				}
				if saved, err = st.Encode(); err != nil {
					t.Fatal(err)
				}
			}
			st, _ := LoadState(saved, &sc.Config, last)
			if len(st.Outbox) != sc.Outbox {
				t.Errorf("%d messages left in the outbox, want %d", len(st.Outbox), sc.Outbox)
			}
			for _, mc := range sc.Config.Machines {
				if want, ok := sc.States[mc.ID]; ok {
					if got := Status(mc, st.Machines[mc.ID], last).State; got != want {
						t.Errorf("%s is %s, want %s", mc.ID, got, want)
					}
				}
			}
		})
	}
}

func TestOutboxLimits(t *testing.T) {
	c := &Config{Chats: []int64{1}}
	s, _ := LoadState(nil, c, 1000)
	for i := range OutboxMax + 5 {
		s.Queue(c, []Alert{{Kind: KindFailures, Text: fmt.Sprint(i)}}, 1000)
	}
	if len(s.Outbox) != OutboxMax || !strings.HasSuffix(s.Outbox[0].Text, " 5") {
		t.Fatalf("%d messages, the oldest is %q", len(s.Outbox), s.Outbox[0].Text)
	}
	if due, _ := s.Claim(1000); len(due) != ClaimMax {
		t.Fatalf("claimed %d", len(due))
	}
	if due, _ := s.Claim(1000); len(due) != ClaimMax || due[0].ID == s.Outbox[0].ID {
		t.Fatal("claimed the same messages twice")
	}
	if due, expired := s.Claim(1000 + OutboxMaxAgeS + 1); len(due) != 0 || expired != OutboxMax {
		t.Fatalf("%d due, %d expired", len(due), expired)
	}
}

// A digest for many machines must fit Telegram's 4096-character limit.
func TestDigestFitsTelegram(t *testing.T) {
	c := &Config{Chats: []int64{1}, Digest: &DigestTime{Weekday: 1, HourUTC: 8}}
	const monday8 = 1794816000
	s, _ := LoadState(nil, c, monday8-3600)
	yes := true
	for i := range DigestMachines {
		mc := MachineConfig{ID: fmt.Sprintf("%s-%02d", strings.Repeat("x", 60), i)} // 63 characters: the longest id
		c.Machines = append(c.Machines, mc)
		s.Heartbeat(mc, &hb.Payload{TS: 1, Status: hb.StatusOK, BytesAdded: 999 << 40, SnapshotCount: 99999, RepoSize: 999 << 40, DrillOK: &yes, CheckOK: &yes}, monday8-60)
	}
	alerts := s.Check(c, monday8)
	if len(alerts) != 1 || len(alerts[0].Text) > 4000 {
		t.Fatalf("%d messages, first %d bytes", len(alerts), len(alerts[0].Text))
	}
}
