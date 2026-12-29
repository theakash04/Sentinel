package verify

import (
	"fmt"
	"testing"

	"github.com/sentinel-backup/sentinel/agent/internal/engine"
)

func TestSampler(t *testing.T) {
	s := NewSampler(5, 100, "/etc/sentinel/config.toml")
	for i := 0; i < 1000; i++ {
		s.Add(engine.Node{Type: "file", Path: fmt.Sprintf("/f%d", i), Size: 10})
	}
	s.Add(engine.Node{Type: "dir", Path: "/d"})
	s.Add(engine.Node{Type: "file", Path: "/big", Size: 1000})
	s.Add(engine.Node{Type: "file", Path: "/empty", Size: 0})
	s.Add(engine.Node{Type: "file", Path: "/etc/sentinel/config.toml", Size: 50})
	got := s.Sample()
	if len(got) != 5 {
		t.Fatalf("sample size %d", len(got))
	}
	hasCfg := false
	for _, n := range got {
		if n.Path == "/big" || n.Path == "/empty" || n.Type != "file" {
			t.Fatalf("ineligible node sampled: %+v", n)
		}
		if n.Path == "/etc/sentinel/config.toml" {
			hasCfg = true
		}
	}
	if !hasCfg {
		t.Fatal("pinned config not included")
	}

	small := NewSampler(5, 100, "")
	small.Add(engine.Node{Type: "file", Path: "/a", Size: 1})
	if len(small.Sample()) != 1 {
		t.Fatal("small sample")
	}
}
