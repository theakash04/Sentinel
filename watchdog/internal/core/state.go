package core

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
)

// Tunables shared with the TypeScript version, in seconds unless noted.
const (
	OutageS        = 1800 // a longer gap between checks means the watchdog itself was offline
	SaveCheckS     = 600  // how often LastCheck is saved when nothing else changes
	DigestMachines = 10   // machines per digest message (Telegram allows 4096 characters)

	OutboxMaxAgeS = 24 * 3600 // an alert that old is no longer news
	OutboxMax     = 500       // messages
	ClaimS        = 60        // how long a message being sent is hidden from other instances
	ClaimMax      = 20        // messages sent in one go
	RetryMaxS     = 3600
)

// State is everything the watchdog remembers. It is one JSON document so that
// any storage with a conditional write can keep it consistent.
type State struct {
	Machines       map[string]*MachineState `json:"machines"`
	DigestLastSent int64                    `json:"digest_last_sent"`
	LastCheck      int64                    `json:"last_check,omitempty"`
	OutageNoticeAt int64                    `json:"outage_notice_at,omitempty"`
	Outbox         []Message                `json:"outbox,omitempty"`
	Seq            int64                    `json:"seq,omitempty"` // id of the newest message
}

// Message is an alert on its way to one chat.
type Message struct {
	ID       int64  `json:"id"`
	Chat     int64  `json:"chat"`
	Text     string `json:"text"`
	Silent   bool   `json:"silent,omitempty"`
	Queued   int64  `json:"queued"`
	Attempts int    `json:"attempts,omitempty"` // failed ones
	NextTry  int64  `json:"next_try"`
}

// Config is the part of the watchdog's configuration that the rules need.
type Config struct {
	Machines []MachineConfig `json:"machines"`
	Chats    []int64         `json:"chats"`
	Digest   *DigestTime     `json:"digest"` // nil = no digest
}

// DigestTime is when the weekly digest goes out.
type DigestTime struct {
	Weekday time.Weekday `json:"weekday"`
	HourUTC int          `json:"hour_utc"`
}

// LoadState decodes a saved state. If there is none (or it is unreadable) it
// returns a new one and the alert that says so. That matters on hosts whose
// disk isn't permanent: a watchdog that forgets can't notice silence.
func LoadState(data []byte, c *Config, now int64) (*State, []Alert) {
	damaged := false
	if len(data) > 0 {
		var s State
		if json.Unmarshal(data, &s) == nil {
			if s.Machines == nil {
				s.Machines = map[string]*MachineState{}
			}
			return &s, nil
		}
		damaged = true
	}
	// the digest starts with the next scheduled one
	s := &State{Machines: map[string]*MachineState{}, DigestLastSent: now}
	ids := make([]string, len(c.Machines))
	for i, m := range c.Machines {
		ids[i] = m.ID
	}
	watching := "no machines yet"
	if len(ids) > 0 {
		watching = strings.Join(ids, ", ")
	}
	why := "There was no saved state, which is normal the first time. If you see this message again, the storage isn't permanent and silent machines can go unnoticed."
	if damaged {
		why = "The saved state was damaged, so it starts over: past runs and open alerts are forgotten."
	}
	return s, []Alert{{Kind: KindStarted, Critical: damaged, Text: fmt.Sprintf("🛡 The watchdog is running. Watching: %s.\n%s", watching, why)}}
}

// Encode returns the document to save.
func (s *State) Encode() ([]byte, error) { return json.Marshal(s) }

func (s *State) machine(id string) *MachineState {
	st := s.Machines[id]
	if st == nil {
		st = &MachineState{ID: id}
		s.Machines[id] = st
	}
	return st
}

// LastTS returns the timestamp of a machine's newest heartbeat.
func (s *State) LastTS(id string) int64 {
	if st := s.Machines[id]; st != nil {
		return st.LastTS
	}
	return 0
}

// Heartbeat applies an authenticated heartbeat.
func (s *State) Heartbeat(mc MachineConfig, p *hb.Payload, now int64) []Alert {
	return Ingest(mc, s.machine(mc.ID), p, now)
}

// Check runs every dead-man timer and the weekly digest. It only reports what is
// new, so it can be called at any time and as often as you like.
func (s *State) Check(c *Config, now int64) []Alert {
	var alerts []Alert
	if gap := now - s.LastCheck; s.LastCheck > 0 && gap > OutageS {
		// Heartbeats sent meanwhile are lost, so silence proves nothing. Give
		// every machine the time for its next backup.
		for _, mc := range c.Machines {
			if st := s.machine(mc.ID); !st.Overdue {
				st.NotBefore = now + Interval(mc, st) + grace(mc)
			}
		}
		if now-s.OutageNoticeAt >= 24*3600 {
			s.OutageNoticeAt = now
			alerts = append(alerts, Alert{Kind: KindOutage, Critical: true, Text: fmt.Sprintf(
				"🟠 The watchdog itself was offline for %s, so it may have missed heartbeats. Every machine gets a fresh deadline.\nIf this keeps happening, its host puts it to sleep: let a scheduler or uptime monitor open /tick every few minutes.",
				human(gap))})
		}
	}
	for _, mc := range c.Machines {
		alerts = append(alerts, Tick(mc, s.machine(mc.ID), now)...)
	}
	if c.Digest != nil && len(c.Machines) > 0 && DigestDue(now, s.DigestLastSent, c.Digest.Weekday, c.Digest.HourUTC) {
		s.DigestLastSent = now
		for group := range slices.Chunk(c.Machines, DigestMachines) {
			parts := make([]string, len(group))
			for i, mc := range group {
				parts[i] = Digest(mc, s.machine(mc.ID), now)
			}
			alerts = append(alerts, Alert{Kind: KindDigest, Text: strings.Join(parts, "\n\n")})
		}
	}
	if len(alerts) > 0 || now-s.LastCheck >= SaveCheckS {
		s.LastCheck = now
	}
	return alerts
}

// Queue puts alerts into the outbox, one message per chat.
func (s *State) Queue(c *Config, alerts []Alert, now int64) {
	for _, a := range alerts {
		text := a.Text
		if a.Kind != KindDigest {
			text = "[watchdog] " + text
		}
		for _, chat := range c.Chats {
			s.Seq++
			s.Outbox = append(s.Outbox, Message{ID: s.Seq, Chat: chat, Text: text, Silent: !a.Critical, Queued: now, NextTry: now})
		}
	}
	if over := len(s.Outbox) - OutboxMax; over > 0 {
		s.Outbox = s.Outbox[over:]
	}
}

// Claim returns the messages to send now and hides them for ClaimS, so that no
// other instance sends them too. If this one dies before Settle, they come
// back: a crash can repeat an alert, but not lose it.
func (s *State) Claim(now int64) (due []Message, expired int) {
	var kept []Message
	for _, m := range s.Outbox {
		if now-m.Queued > OutboxMaxAgeS {
			expired++
			continue
		}
		if m.NextTry <= now && len(due) < ClaimMax {
			m.NextTry = now + ClaimS
			due = append(due, m)
		}
		kept = append(kept, m)
	}
	s.Outbox = kept
	return due, expired
}

// Settle records whether a claimed message was delivered. A failed one is tried
// again after 1, 2, 4 … 60 minutes.
func (s *State) Settle(id int64, delivered bool, now int64) {
	i := slices.IndexFunc(s.Outbox, func(m Message) bool { return m.ID == id })
	if i < 0 {
		return
	}
	if delivered {
		s.Outbox = slices.Delete(s.Outbox, i, i+1)
		return
	}
	m := &s.Outbox[i]
	m.NextTry = now + min(int64(60)<<min(m.Attempts, 6), RetryMaxS)
	m.Attempts++
}
