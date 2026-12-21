//go:build linux

package secrets

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Linux stores Voxt API keys in the desktop Secret Service (GNOME Keyring on
// Ubuntu LTS) through secret-tool when a D-Bus session and secret-tool are
// present. Headless environments without a keyring return ErrNoKeychain so
// callers and tests degrade cleanly.
func platformSecurity(stdin string, args ...string) ([]byte, error) {
	if !keyringAvailable() {
		return nil, ErrNoKeychain
	}
	if len(args) == 1 && args[0] == "-i" {
		return runInteractive(stdin)
	}
	if len(args) == 0 {
		return nil, errors.New("secrets: empty command")
	}
	service, account := flagValue(args, "-s"), flagValue(args, "-a")
	switch args[0] {
	case "find-generic-password":
		return secretLookup(service, account)
	case "delete-generic-password":
		return nil, secretClear(service, account)
	default:
		return nil, fmt.Errorf("secrets: unsupported command %q", args[0])
	}
}

func platformVacant(k Item) bool {
	if !keyringAvailable() {
		return false
	}
	_, err := secretLookup(k.Service, k.Account)
	return err != nil && strings.Contains(err.Error(), "could not be found")
}

func keyringAvailable() bool {
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		return false
	}
	_, err := exec.LookPath("secret-tool")
	return err == nil
}

func secretLookup(service, account string) ([]byte, error) {
	cmd := exec.Command("secret-tool", "lookup", "service", service, "account", account)
	out, err := cmd.Output()
	if err != nil {
		if isExit(err, 1) {
			return nil, errors.New("could not be found")
		}
		return nil, err
	}
	return out, nil
}

func secretClear(service, account string) error {
	cmd := exec.Command("secret-tool", "clear", "service", service, "account", account)
	if out, err := cmd.CombinedOutput(); err != nil {
		if isExit(err, 1) {
			return errors.New("could not be found")
		}
		return fmt.Errorf("secret-tool clear: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runInteractive(stdin string) ([]byte, error) {
	line := strings.TrimSpace(stdin)
	if !strings.HasPrefix(line, "add-generic-password ") {
		return nil, errors.New("secrets: unsupported interactive command")
	}
	tokens := splitQuoted(line)
	service := flagValue(tokens, "-s")
	account := flagValue(tokens, "-a")
	label := flagValue(tokens, "-l")
	value := flagValue(tokens, "-w")
	if label == "" {
		label = "Voxt " + account
	}
	cmd := exec.Command("secret-tool", "store", "--label="+label, "service", service, "account", account)
	cmd.Stdin = strings.NewReader(value)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("secret-tool store: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil, nil
}

func flagValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func splitQuoted(s string) []string {
	var out []string
	var cur strings.Builder
	inQuote := false
	escaped := false
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
		case r == '\\' && inQuote:
			escaped = true
		case r == '"':
			inQuote = !inQuote
		case (r == ' ' || r == '\t') && !inQuote:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}
