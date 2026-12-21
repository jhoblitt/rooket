package vm

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
)

// hostKeyMark begins each line on a guest's console that holds its SSH host
// key.
const hostKeyMark = "rooket-host-key: "

// hostKeyDropIn has the guest's sshd print its public host key to the serial
// console before it listens. The console is a file only the VM's owner can
// write, so the key read there is the guest's, where one offered on the
// forwarded port might be anybody's. The key is printed three times, each on
// a line of its own, because the kernel and systemd write to the same console
// and can cut into a line. A failure does not keep sshd from starting; the
// host then finds no key and does not connect.
//
// systemd unescapes $$ to $.
const hostKeyDropIn = `[Service]
ExecStartPre=-/bin/sh -c 'for i in 1 2 3; do echo; echo ` + hostKeyMark + `$$(cat /etc/ssh/ssh_host_ed25519_key.pub); done >/dev/ttyS0'
`

// hostKeyCredential is the SMBIOS string that gives a guest hostKeyDropIn, as
// a systemd credential: it reaches the stock image as well as a prepared one.
// systemd-debug-generator(8) describes it; it takes systemd 256.
func hostKeyCredential() string {
	return "io.systemd.credential.binary:systemd.unit-dropin.sshd.service~rooket=" +
		base64.StdEncoding.EncodeToString([]byte(hostKeyDropIn))
}

// consoleHostKey returns the host key the guest last printed whole on its
// console, logged at path. A line that something cut into does not parse as a
// key and is passed over.
func consoleHostKey(path string) (ssh.PublicKey, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("looking for the guest's host key on its console: %w", err)
	}
	defer f.Close()
	var found ssh.PublicKey
	for r := bufio.NewReader(f); ; {
		line, err := r.ReadString('\n')
		if errors.Is(err, io.EOF) {
			break // a line without its newline may still be being written
		}
		if err != nil {
			return nil, fmt.Errorf("looking for the guest's host key on its console: %w", err)
		}
		_, text, ok := strings.Cut(line, hostKeyMark)
		if !ok {
			continue
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(text)))
		if err == nil && key.Type() == ssh.KeyAlgoED25519 {
			found = key
		}
	}
	if found == nil {
		return nil, fmt.Errorf("the guest has not printed its host key on its console, logged at %s", path)
	}
	return found, nil
}
