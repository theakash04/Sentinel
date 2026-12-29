package bot

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

// PIN hashes use argon2id: "argon2id$t=3,m=65536,p=2$<salt>$<hash>".
const (
	pinTime    = 3
	pinMemory  = 64 * 1024
	pinThreads = 2
	pinKeyLen  = 32
)

// HashPIN derives a storable hash for pin.
func HashPIN(pin string) (string, error) {
	if len(pin) < 4 {
		return "", errors.New("PIN must be at least 4 characters")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	h := argon2.IDKey([]byte(pin), salt, pinTime, pinMemory, pinThreads, pinKeyLen)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("argon2id$t=%d,m=%d,p=%d$%s$%s", pinTime, pinMemory, pinThreads, enc.EncodeToString(salt), enc.EncodeToString(h)), nil
}

// CheckPIN verifies pin against a hash produced by HashPIN.
func CheckPIN(hash, pin string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 || parts[0] != "argon2id" {
		return false
	}
	var t, m uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[1], "t=%d,m=%d,p=%d", &t, &m, &p); err != nil || t == 0 || m == 0 || p == 0 || m > 1<<20 {
		return false
	}
	enc := base64.RawStdEncoding
	salt, err1 := enc.DecodeString(parts[2])
	want, err2 := enc.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(pin), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}
