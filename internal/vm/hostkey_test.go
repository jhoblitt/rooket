package vm

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// Whoever holds the forwarded port must not be taken for the guest, nor be
// recorded as it.
func TestDialRefusesAnotherHostKeyThanTheConsoles(t *testing.T) {
	keyPath, authKey := newLoginKey(t)
	known := filepath.Join(t.TempDir(), "known_host")
	impostor := startFakeSSHD(t, "127.0.0.1:0", authKey, nil)
	console := consoleOf(t, &fakeSSHD{hostKey: newHostKey(t).PublicKey()})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	c, err := Dial(ctx, impostor.addr, keyPath, known, console)
	if err == nil {
		c.Close()
		t.Fatal("Dial logged in to a guest whose host key is not the one on the console")
	}
	if errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), console) {
		t.Errorf("Dial error = %v, want an immediate one naming %s", err, console)
	}
	if _, err := os.Stat(known); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the impostor's host key was recorded: %v", err)
	}
}

func TestDialConnectsToNothingBeforeTheConsoleHasAKey(t *testing.T) {
	keyPath, authKey := newLoginKey(t)
	known := filepath.Join(t.TempDir(), "known_host")
	guest := startFakeSSHD(t, "127.0.0.1:0", authKey, nil)
	console := filepath.Join(t.TempDir(), "console.log")
	if err := os.WriteFile(console, []byte("Fedora Linux 45\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	c, err := Dial(ctx, guest.addr, keyPath, known, console)
	if err == nil {
		c.Close()
		t.Fatal("Dial trusted a host key the guest never printed")
	}
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "has not printed its host key") {
		t.Errorf("Dial error = %v, want its context's end and the missing key", err)
	}
}

func TestConsoleHostKey(t *testing.T) {
	old, now := newHostKey(t).PublicKey(), newHostKey(t).PublicKey()
	line := func(k ssh.PublicKey) string { return hostKeyMark + authorizedLine(k) }
	whole := line(now)
	cut := whole[:60] + "[  OK  ] Reached target network.target" + whole[60:]
	for _, tc := range []struct {
		name, console string
		want          ssh.PublicKey
	}{
		{"none printed", "Booting\r\nlogin: ", nil},
		{"among other output", "Booting\r\n\r\n" + whole + " root@localhost\r\nlogin: ", now},
		{"after other output on its line", "[  OK  ] " + whole + "\r\n", now},
		{"one copy cut into", cut + "\r\n" + whole + "\r\n" + cut + "\r\n", now},
		{"every copy cut into", cut + "\r\n", nil},
		{"still being written", whole, nil},
		{"the last of two", line(old) + "\r\n" + whole + "\r\n", now},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "console.log")
			if err := os.WriteFile(path, []byte(tc.console), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := consoleHostKey(path)
			if tc.want == nil {
				if err == nil {
					t.Fatalf("consoleHostKey = %s, want an error", authorizedLine(got))
				}
				return
			}
			if err != nil || !bytes.Equal(got.Marshal(), tc.want.Marshal()) {
				t.Errorf("consoleHostKey = (%v, %v), want %s", got, err, authorizedLine(tc.want))
			}
		})
	}
}

// Runs the drop-in's command as the guest does, with the key and the console
// moved into a temporary directory, and reads its output as the host does.
func TestHostKeyDropInPrintsTheKey(t *testing.T) {
	_, encoded, _ := strings.Cut(hostKeyCredential(), "=")
	unit, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	_, script, ok := strings.Cut(string(unit), "[Service]\nExecStartPre=-/bin/sh -c '")
	script, ok2 := strings.CutSuffix(script, "'\n")
	if !ok || !ok2 {
		t.Fatalf("the drop-in does not have the one command expected:\n%s", unit)
	}
	dir := t.TempDir()
	key := newHostKey(t).PublicKey()
	pub, console := filepath.Join(dir, "key.pub"), filepath.Join(dir, "console.log")
	if err := os.WriteFile(pub, []byte(authorizedLine(key)+" root@localhost\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script = strings.NewReplacer("$$", "$", "/etc/ssh/ssh_host_ed25519_key.pub", pub, "/dev/ttyS0", console).Replace(script)
	if out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got, err := consoleHostKey(console)
	if err != nil || !bytes.Equal(got.Marshal(), key.Marshal()) {
		t.Errorf("read back (%v, %v), want the key the guest holds", got, err)
	}
}
