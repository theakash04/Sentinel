package hb

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"
)

type vectors struct {
	Signatures []struct {
		Secret, Body, Sig string
	} `json:"signatures"`
	Verify []struct {
		Name, Secret, Body, Sig, Expect string
		Now                             int64 `json:"now"`
		LastTS                          int64 `json:"last_ts"`
	} `json:"verify"`
	Tokens []struct {
		Token, URL, ID, Secret string
		IntervalS              int64 `json:"interval_s"`
	} `json:"tokens"`
}

func load(t *testing.T) vectors {
	t.Helper()
	b, err := os.ReadFile("../../watchdog/testdata/hb-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSignVectors(t *testing.T) {
	for _, c := range load(t).Signatures {
		if got := Sign([]byte(c.Body), c.Secret); got != c.Sig {
			t.Errorf("Sign(%q) = %s, want %s", c.Body[:30], got, c.Sig)
		}
		if !VerifySig([]byte(c.Body), c.Secret, c.Sig) {
			t.Errorf("VerifySig failed for %q", c.Body[:30])
		}
	}
}

func TestVerifyVectors(t *testing.T) {
	for _, c := range load(t).Verify {
		t.Run(c.Name, func(t *testing.T) {
			_, err := Verify([]byte(c.Body), c.Secret, c.Sig, time.Unix(c.Now, 0), c.LastTS)
			got := "ok"
			switch {
			case err == nil:
			case errors.Is(err, ErrBadSignature):
				got = "bad_signature"
			case errors.Is(err, ErrSkew):
				got = "skew"
			case errors.Is(err, ErrReplay):
				got = "replay"
			case errors.Is(err, ErrBadPayload):
				got = "bad_payload"
			default:
				got = err.Error()
			}
			if got != c.Expect {
				t.Fatalf("got %s, want %s", got, c.Expect)
			}
		})
	}
}

func TestEncodeRoundTrip(t *testing.T) {
	ok := true
	p := &Payload{TS: time.Now().Unix(), Status: StatusOK, BytesAdded: 5, SnapshotCount: 2, DrillOK: &ok}
	body, sig, err := Encode(p, "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	got, err := Verify(body, "0123456789abcdef", sig, time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if got.BytesAdded != 5 || got.DrillOK == nil || !*got.DrillOK {
		t.Fatalf("round trip mismatch: %+v", got)
	}
}

func TestMachineID(t *testing.T) {
	for id, want := range map[string]bool{"hetzner-01": true, "a": true, "web.example_1": true, "": false, "-x": false, "a/b": false, "has space": false} {
		if ValidMachineID(id) != want {
			t.Errorf("ValidMachineID(%q) != %v", id, want)
		}
	}
}
