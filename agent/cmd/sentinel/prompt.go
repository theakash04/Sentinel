package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

var stdin = bufio.NewReader(os.Stdin)

func readLine() (string, error) {
	s, err := stdin.ReadString('\n')
	if err != nil && (s == "" || !errors.Is(err, io.EOF)) {
		return strings.TrimSpace(s), err
	}
	return strings.TrimSpace(s), nil
}

// prompt asks for a value with an optional default.
func prompt(label, def string) string {
	if def != "" {
		fmt.Printf("%s [%s]: ", label, def)
	} else {
		fmt.Printf("%s: ", label)
	}
	s, err := readLine()
	if err != nil && s == "" {
		return def
	}
	if s == "" {
		return def
	}
	return s
}

// promptRequired repeats until a non-empty value is given.
func promptRequired(label string) (string, error) {
	for i := 0; i < 5; i++ {
		fmt.Printf("%s: ", label)
		s, err := readLine()
		if s != "" {
			return s, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("%s is required", label)
}

// confirm asks a yes/no question (default yes for Y/n prompts when def=true).
func confirmDefault(q string, def bool) bool {
	hint := "[y/N]"
	if def {
		hint = "[Y/n]"
	}
	fmt.Printf("%s %s ", q, hint)
	s, err := readLine()
	if err != nil && s == "" {
		return def
	}
	switch strings.ToLower(s) {
	case "":
		return def
	case "y", "yes":
		return true
	default:
		return false
	}
}

func confirm(q string) bool { return confirmDefault(q, false) }

// readSecret reads without echo when attached to a terminal.
func readSecret(label string) (string, error) {
	fmt.Print(label)
	if term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		return strings.TrimSpace(string(b)), err
	}
	return readLine()
}

// readBlock reads lines until an empty line (or EOF) and returns them joined.
func readBlock() (string, error) {
	var lines []string
	for {
		s, err := stdin.ReadString('\n')
		t := strings.TrimRight(s, "\r\n")
		if strings.TrimSpace(t) == "" && len(lines) > 0 {
			break
		}
		if strings.TrimSpace(t) != "" {
			lines = append(lines, t)
		}
		if err != nil {
			if len(lines) == 0 {
				return "", err
			}
			break
		}
	}
	return strings.Join(lines, "\n"), nil
}

func section(title string) {
	fmt.Printf("\n── %s %s\n", title, strings.Repeat("─", max(0, 60-len(title))))
}
