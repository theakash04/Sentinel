package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// DriveRemote describes a Google Drive rclone remote created with the user's
// own OAuth client (avoids rclone's shared, rate-limited client ID).
type DriveRemote struct {
	Name         string // e.g. "gdrive"
	ClientID     string
	ClientSecret string
	Token        string // JSON token from `rclone authorize "drive" ...`
	RootFolderID string // optional
	// Scope defaults to "drive.file": rclone (and therefore Sentinel) can only
	// see files it created, not the rest of the user's Drive.
	Scope string
}

// rclone runs the pinned rclone with Sentinel's config file.
func (e *Engine) rclone(ctx context.Context, args ...string) ([]byte, error) {
	full := append([]string{"--config", e.o.RcloneConfig}, args...)
	cmd := exec.CommandContext(ctx, e.o.Rclone, full...)
	cmd.Env = os.Environ()
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("rclone %s: %v: %s", args[0], err, Tail(strings.TrimSpace(stderr.String()), 800))
	}
	return out.Bytes(), nil
}

// CreateDriveRemote writes (or replaces) a drive remote in the rclone config.
func (e *Engine) CreateDriveRemote(ctx context.Context, r DriveRemote) error {
	if r.Name == "" || r.ClientID == "" || r.ClientSecret == "" || r.Token == "" {
		return errors.New("drive remote needs name, client id, client secret and token")
	}
	tok, err := ParseAuthorizeResult(r.Token)
	if err != nil {
		return err
	}
	r.Token = tok
	scope := r.Scope
	if scope == "" {
		scope = "drive.file"
	}
	if err := os.MkdirAll(dirOf(e.o.RcloneConfig), 0o700); err != nil {
		return err
	}
	args := []string{"config", "create", r.Name, "drive",
		"client_id=" + r.ClientID,
		"client_secret=" + r.ClientSecret,
		"scope=" + scope,
		"token=" + r.Token,
		"--non-interactive",
	}
	if r.RootFolderID != "" {
		args = append(args, "root_folder_id="+r.RootFolderID)
	}
	if _, err := e.rclone(ctx, args...); err != nil {
		return err
	}
	return os.Chmod(e.o.RcloneConfig, 0o600)
}

// AuthorizeArgs returns the argument rclone expects for headless setup:
// `rclone authorize "drive" "<this>"` — base64 (raw, std alphabet) JSON of
// the non-default options, matching rclone's configmap.Simple.Encode.
func AuthorizeArgs(clientID, clientSecret, scope string) string {
	if scope == "" {
		scope = "drive.file"
	}
	b, _ := json.Marshal(map[string]string{"client_id": clientID, "client_secret": clientSecret, "scope": scope})
	return base64.RawStdEncoding.EncodeToString(b)
}

// ParseAuthorizeResult accepts what `rclone authorize` printed — either a
// raw token JSON object (old format) or a base64 config blob containing a
// "token" key (new format) — and returns the token JSON.
func ParseAuthorizeResult(s string) (string, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "Paste the following into your remote machine --->")
	s = strings.TrimSuffix(s, "<---End paste")
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "{") {
		if !json.Valid([]byte(s)) {
			return "", errors.New("token is not valid JSON")
		}
		return s, nil
	}
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
			return -1
		}
		return r
	}, s)
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(compact, "="))
	if err != nil {
		return "", errors.New("could not decode the rclone authorize result — paste everything between the ---> and <--- markers")
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil || m["token"] == "" {
		return "", errors.New("rclone authorize result has no token")
	}
	return m["token"], nil
}

// RemoteReachable lists the top of a remote to confirm credentials work.
func (e *Engine) RemoteReachable(ctx context.Context, remote string) error {
	_, err := e.rclone(ctx, "lsd", remote+":", "--max-depth", "1")
	return err
}

// RemoteAbout returns `rclone about --json` for quota reporting.
func (e *Engine) RemoteAbout(ctx context.Context, remote string) (total, used int64, err error) {
	out, err := e.rclone(ctx, "about", remote+":", "--json")
	if err != nil {
		return 0, 0, err
	}
	var a struct {
		Total int64 `json:"total"`
		Used  int64 `json:"used"`
	}
	if err := json.Unmarshal(out, &a); err != nil {
		return 0, 0, err
	}
	return a.Total, a.Used, nil
}

func dirOf(p string) string {
	if i := strings.LastIndex(p, "/"); i > 0 {
		return p[:i]
	}
	return "."
}
