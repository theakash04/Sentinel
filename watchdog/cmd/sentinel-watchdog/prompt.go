package main

import (
	"bufio"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/sentinel-backup/sentinel/watchdog/internal/config"
)

var stdin = bufio.NewReader(os.Stdin)

func readLine() (string, error) {
	s, err := stdin.ReadString('\n')
	if err != nil && (s == "" || !errors.Is(err, io.EOF)) {
		return strings.TrimSpace(s), err
	}
	return strings.TrimSpace(s), nil
}

func prompt(label, def string) string {
	if def != "" {
		fmt.Printf("%s [%s]: ", label, def)
	} else {
		fmt.Printf("%s: ", label)
	}
	s, _ := readLine()
	if s == "" {
		return def
	}
	return s
}

func confirm(q string, def bool) bool {
	hint := "[y/N]"
	if def {
		hint = "[Y/n]"
	}
	fmt.Printf("%s %s ", q, hint)
	s, _ := readLine()
	switch strings.ToLower(s) {
	case "":
		return def
	case "y", "yes":
		return true
	}
	return false
}

func readSecret(label string) string {
	fmt.Print(label)
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, _ := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		return strings.TrimSpace(string(b))
	}
	s, _ := readLine()
	return s
}

func section(title string) {
	fmt.Printf("\n── %s %s\n", title, strings.Repeat("─", max(0, 60-len(title))))
}

const alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// randomString returns n characters from an unambiguous alphabet (~5.8 bits each).
func randomString(n int) string {
	b := make([]byte, n)
	for i := range b {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			panic(err)
		}
		b[i] = alphabet[k.Int64()]
	}
	return string(b)
}

func requireRoot() error {
	if os.Geteuid() == 0 || configPath != config.DefaultPath {
		return nil
	}
	return errors.New("this command must run as root (sudo sentinel-watchdog ...)")
}
