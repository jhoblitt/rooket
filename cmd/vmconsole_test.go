package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/jhoblitt/rooket/internal/vm"
)

// A VM that does not answer in time is explained by what libvirt makes of it
// and by the end of its console, where a boot that failed says why.
func TestDialTimeoutReportsConsole(t *testing.T) {
	var thirty, long strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&thirty, "boot line %02d\n", i)
	}
	for i := range 100000 {
		fmt.Fprintf(&long, "kernel line %06d\n", i)
	}
	timedOut := fmt.Errorf("connecting to the guest at 127.0.0.1:2205: %w; the last attempt failed: connection refused", context.DeadlineExceeded)
	tests := []struct {
		name      string
		console   string
		noConsole bool
		dialErr   error
		want      []string
		notWant   []string
	}{
		{
			name: "a console of thirty lines", console: thirty.String(), dialErr: timedOut,
			want:    []string{"boot line 11", "boot line 30", "connection refused"},
			notWant: []string{"boot line 10"},
		},
		{
			name: "a console of a hundred thousand lines", console: long.String(), dialErr: timedOut,
			want:    []string{"kernel line 099980", "kernel line 099999"},
			notWant: []string{"kernel line 099979"},
		},
		{
			name: "a console with terminal controls", dialErr: timedOut,
			console: "\x1b[0;32m  OK  \x1b[0m] Started sshd.\r\n\x1b[2J\x1b[H\x1b]8003;start=1f;user=root\x1b\\login:\x1b]0;title\x07\r\n",
			want:    []string{"  OK  ] Started sshd.\n", "login:"},
			notWant: []string{"\x1b", "\r", "user=root", "title"},
		},
		{name: "an empty console", dialErr: timedOut, want: []string{"is empty"}},
		{name: "no console", noConsole: true, dialErr: timedOut, want: []string{"does not exist"}},
		{
			name:    "refused for another reason",
			dialErr: errors.New("connecting to the guest at 127.0.0.1:2205: its host key is not the one recorded"),
			console: thirty.String(), want: []string{"its host key is not the one recorded"},
			notWant: []string{"boot line", "console"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			files := existingVM(t, "c1", recordedVM)
			f.setDomain("c1", vm.ShutOff, true)
			f.fail = map[string]error{"dial": tt.dialErr}
			if !tt.noConsole {
				if err := os.WriteFile(files.console, []byte(tt.console), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			_, err := vmEnsureRunning(t.Context(), io.Discard, "c1", vmSize{}, 5007)
			if err == nil {
				t.Fatal("vmEnsureRunning with the dial failing = nil, want an error")
			}
			if !errors.Is(err, tt.dialErr) {
				t.Errorf("error %q does not wrap the dial's %q", err, tt.dialErr)
			}
			want := append([]string{`"c1"`, "127.0.0.1:2205"}, tt.want...)
			if errors.Is(tt.dialErr, context.DeadlineExceeded) {
				want = append(want, "libvirt reports it as running", files.console)
			}
			for _, w := range want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error does not say %q:\n%s", w, err)
				}
			}
			for _, w := range tt.notWant {
				if strings.Contains(err.Error(), w) {
					t.Errorf("error says %q:\n%s", w, err)
				}
			}
		})
	}
}
