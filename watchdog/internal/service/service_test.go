package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sentinel-backup/sentinel/internal/hb"
	"github.com/sentinel-backup/sentinel/internal/telegram"
	"github.com/sentinel-backup/sentinel/internal/telegram/telegramtest"
	"github.com/sentinel-backup/sentinel/watchdog/internal/config"
	"github.com/sentinel-backup/sentinel/watchdog/internal/core"
	"github.com/sentinel-backup/sentinel/watchdog/internal/store"
)

const secret = "service-test-secret-123"

var ctx = context.Background()

// memory is a store shared by several instances.
type memory struct {
	mu        sync.Mutex
	data      []byte
	version   int
	loads     int
	failSaves int           // the next n saves fail without saving
	delay     time.Duration // between a load and the answer, to provoke conflicts
}

func (m *memory) String() string { return "memory" }

func (m *memory) Load(context.Context) ([]byte, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loads++
	defer time.Sleep(m.delay)
	if m.version == 0 {
		return nil, "", nil
	}
	return m.data, fmt.Sprint(m.version), nil
}

func (m *memory) Save(_ context.Context, data []byte, version string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failSaves > 0 {
		m.failSaves--
		return errors.New("storage is down")
	}
	if cur := fmt.Sprint(m.version); m.version == 0 && version != "" || m.version > 0 && version != cur {
		return store.ErrConflict
	}
	m.data, m.version = data, m.version+1
	return nil
}

type world struct {
	tg    *telegramtest.Server
	store *memory
	cfg   *config.Config
	mu    sync.Mutex
	now   time.Time
}

func newWorld(t *testing.T, machines ...string) *world {
	t.Helper()
	w := &world{tg: telegramtest.New(t), store: &memory{}, cfg: config.New(), now: time.Unix(1_800_000_000, 0)}
	telegram.API = w.tg.URL
	w.cfg.Telegram.Token, w.cfg.Telegram.ChatIDs = "T", []int64{42}
	w.cfg.CheckEveryS, w.cfg.Digest.Enabled = 60, false
	for _, id := range machines {
		w.cfg.Machines = append(w.cfg.Machines, core.MachineConfig{ID: id, Secret: secret, IntervalS: 900, GraceS: 600})
	}
	return w
}

// instance is a new process on the same storage.
func (w *world) instance() *Service {
	s := New(config.Static(w.cfg), w.store, slog.New(slog.DiscardHandler))
	s.SetClock(func() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.now })
	return s
}

func (w *world) sleep(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.now = w.now.Add(d)
}

func (w *world) beat(s *Service, id, status string) error {
	w.mu.Lock()
	p := hb.Payload{TS: w.now.Unix(), Status: status, IntervalS: 900, SnapshotCount: 1}
	w.mu.Unlock()
	body, sig, _ := hb.Encode(&p, secret)
	return s.Heartbeat(ctx, id, body, sig)
}

// got returns the messages since the last call, shortened to what they are about.
func (w *world) got(t *testing.T) string {
	t.Helper()
	var out []string
	for _, m := range w.tg.Take() {
		if m.Mode != "" {
			t.Errorf("the watchdog sends plain text, not %s", m.Mode)
		}
		kind := "?" + m.Text
		for part, k := range map[string]string{"is running": "started", "DEAD-MAN": "overdue", "Reminder": "reminder", "is back": "recovered", "itself was offline": "outage"} {
			if strings.Contains(m.Text, part) {
				kind = k
			}
		}
		out = append(out, kind)
	}
	return strings.Join(out, " ")
}

// A host that starts a new process for every request, like the serverless ones.
func TestSleepingHost(t *testing.T) {
	w := newWorld(t, "a")
	tick := func() {
		t.Helper()
		if err := w.instance().Check(ctx); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(want string) {
		t.Helper()
		if got := w.got(t); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	tick()
	expect("started")
	if err := w.beat(w.instance(), "a", hb.StatusOK); err != nil {
		t.Fatal(err)
	}
	for range 8 { // 40 minutes: exactly 2 x interval + grace
		w.sleep(5 * time.Minute)
		tick()
	}
	expect("")

	w.tg.SetDown(true) // Telegram is down when the alert is due
	w.sleep(5 * time.Minute)
	tick()
	w.sleep(5 * time.Minute)
	tick()
	expect("")
	w.tg.SetDown(false)
	w.sleep(5 * time.Minute)
	tick()
	expect("overdue") // late, but not lost
	w.sleep(5 * time.Minute)
	tick()
	expect("") // and not repeated

	if err := w.beat(w.instance(), "a", hb.StatusOK); err != nil {
		t.Fatal(err)
	}
	expect("recovered")
}

// A crash after sending but before recording it may repeat an alert.
func TestCrashAfterSending(t *testing.T) {
	w := newWorld(t)
	if err := w.instance().Check(ctx); err != nil {
		t.Fatal(err)
	}
	if got := w.got(t); got != "started" {
		t.Fatal(got)
	}
	st, _ := core.LoadState(w.store.data, w.cfg.Rules(), w.now.Unix())
	if len(st.Outbox) != 0 {
		t.Fatalf("delivered message still queued: %+v", st.Outbox)
	}

	w = newWorld(t)
	s := w.instance()
	s.store = &diesAfterFirstSave{memory: w.store}
	if err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	w.sleep(30 * time.Second)
	_ = w.instance().Check(ctx)
	if got := w.got(t); got != "started" {
		t.Fatalf("within the claim nobody else may send it: %q", got)
	}
	w.sleep(31 * time.Second)
	_ = w.instance().Check(ctx)
	if got := w.got(t); got != "started" {
		t.Fatalf("after the claim it is sent again: %q", got)
	}
}

type diesAfterFirstSave struct {
	*memory
	saves int
}

func (d *diesAfterFirstSave) Save(ctx context.Context, data []byte, version string) error {
	if d.saves++; d.saves > 1 {
		return errors.New("process was killed")
	}
	return d.memory.Save(ctx, data, version)
}

func TestDigestOnce(t *testing.T) {
	w := newWorld(t, "a")
	w.cfg.Digest.Enabled, w.cfg.Digest.Weekday = true, "Monday"
	eight := 8
	w.cfg.Digest.HourUTC = &eight
	w.now = time.Date(2026, 11, 16, 7, 50, 0, 0, time.UTC) // a Monday
	w.cfg.Machines[0].GraceS = 86400
	s := w.instance()
	_ = w.beat(s, "a", hb.StatusOK)
	w.tg.Take()
	for range 12 {
		w.sleep(5 * time.Minute)
		_ = s.Check(ctx)
	}
	if sent := w.tg.Take(); len(sent) != 1 || !strings.HasPrefix(sent[0].Text, "📊 a") || !sent[0].Silent {
		t.Fatalf("want exactly one digest, got %+v", sent)
	}
}

// Several instances on one storage: nothing is lost, nothing is sent twice.
func TestInstancesShareState(t *testing.T) {
	var ids []string
	for i := range 6 {
		ids = append(ids, fmt.Sprintf("m%d", i))
	}
	w := newWorld(t, ids...)
	w.store.delay = time.Millisecond
	instances := []*Service{w.instance(), w.instance(), w.instance()}
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			if err := w.beat(instances[i%len(instances)], id, hb.StatusOK); err != nil {
				t.Errorf("%s: %v", id, err)
			}
		})
	}
	wg.Wait()
	st, _ := core.LoadState(w.store.data, w.cfg.Rules(), w.now.Unix())
	for _, id := range ids {
		if m := st.Machines[id]; m == nil || m.LastSeen == 0 {
			t.Errorf("heartbeat of %s was lost", id)
		}
	}
	if got := w.got(t); got != "started" {
		t.Fatalf("got %q", got)
	}

	for range 9 {
		w.sleep(5 * time.Minute)
		for _, s := range instances {
			wg.Go(func() {
				if err := s.Check(ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	if got := w.got(t); strings.Count(got, "overdue") != len(ids) || len(strings.Fields(got)) != len(ids) {
		t.Fatalf("every machine must be reported exactly once: %q", got)
	}
}

func TestStrangersNeverReachTheStorage(t *testing.T) {
	w := newWorld(t, "a")
	s := w.instance()
	p := hb.Payload{TS: w.now.Unix(), Status: hb.StatusOK}
	body, sig, _ := hb.Encode(&p, "someone-elses-secret")
	if err := s.Heartbeat(ctx, "a", body, sig); !errors.Is(err, hb.ErrBadSignature) {
		t.Fatal(err)
	}
	if err := s.Heartbeat(ctx, "nobody", body, sig); !errors.Is(err, hb.ErrBadSignature) {
		t.Fatal(err)
	}
	if w.store.loads != 0 {
		t.Fatalf("%d loads", w.store.loads)
	}
	for range 100 { // anyone may open /tick
		if err := s.CheckIfDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if w.store.loads > 2 { // check, and recording the first message
		t.Fatalf("%d loads for 100 ticks", w.store.loads)
	}
	w.sleep(time.Minute)
	before := w.store.loads
	_ = s.CheckIfDue(ctx)
	if w.store.loads == before {
		t.Fatal("no check after a minute")
	}
}

func TestReplayAndStorageErrors(t *testing.T) {
	w := newWorld(t, "a")
	s := w.instance()
	w.store.failSaves = 1
	if err := w.beat(s, "a", hb.StatusOK); err == nil || errors.Is(err, hb.ErrReplay) {
		t.Fatalf("a heartbeat that wasn't saved must fail, so that the agent repeats it: %v", err)
	}
	if err := w.beat(s, "a", hb.StatusOK); err != nil {
		t.Fatalf("repeating it must work: %v", err)
	}
	if err := w.beat(w.instance(), "a", hb.StatusOK); !errors.Is(err, hb.ErrReplay) {
		t.Fatalf("replay on another instance: %v", err)
	}
}

// Idle checks must not write on every tick (SD cards, request prices).
func TestIdleChecksRarelyWrite(t *testing.T) {
	w := newWorld(t, "a")
	s := w.instance()
	_ = w.beat(s, "a", hb.StatusOK)
	before := w.store.version
	for range 30 {
		w.sleep(time.Minute)
		_ = s.Check(ctx)
	}
	if n := w.store.version - before; n != 3 {
		t.Fatalf("%d writes in 30 idle minutes, want one every 10 minutes", n)
	}
}
