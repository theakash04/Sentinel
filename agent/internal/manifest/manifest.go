// Package manifest exposes the pinned restic/rclone versions and archive
// checksums compiled into the agent, and installs exactly those.
package manifest

import (
	_ "embed"
	"fmt"
	"runtime"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

//go:embed manifest.toml
var raw string

// Binary is one pinned engine binary.
type Binary struct {
	Version string `toml:"version"`
	URL     string `toml:"url"`
	// Arch maps our architecture name to upstream's where they differ.
	Arch   map[string]string `toml:"arch"`
	SHA256 map[string]string `toml:"sha256"`
}

// Manifest is the pinned set.
type Manifest struct {
	Restic Binary `toml:"restic"`
	Rclone Binary `toml:"rclone"`
}

// Get parses the embedded manifest.
func Get() Manifest {
	var m Manifest
	if _, err := toml.Decode(raw, &m); err != nil {
		panic("embedded manifest: " + err.Error())
	}
	return m
}

// ArchiveURL returns the download URL for arch.
func (b Binary) ArchiveURL(arch string) string {
	if a, ok := b.Arch[arch]; ok {
		arch = a
	}
	return strings.NewReplacer("{version}", b.Version, "{arch}", arch).Replace(b.URL)
}

// Arches lists the architectures both engines are pinned for.
func (m Manifest) Arches() []string {
	var out []string
	for a := range m.Restic.SHA256 {
		if _, ok := m.Rclone.SHA256[a]; ok {
			out = append(out, a)
		}
	}
	slices.Sort(out)
	return out
}

// checkArch resolves arch ("" means this machine) and rejects unpinned ones.
func (m Manifest) checkArch(arch string) (string, error) {
	if arch == "" {
		arch = runtime.GOARCH
	}
	if all := m.Arches(); !slices.Contains(all, arch) {
		return "", fmt.Errorf("no pinned restic/rclone for architecture %q (have %s)", arch, strings.Join(all, ", "))
	}
	return arch, nil
}
