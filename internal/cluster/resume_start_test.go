package cluster

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jhoblitt/rooket/internal/engine"
)

// A resumed node can have another address than the cluster knows it by. Once
// the API server answers, the control plane's kubelet is repaired, kindnet is
// restarted only when every node is registered under its new address, and only
// then is Ready waited for.
func TestStartRepairsAfterAddressChange(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	for name, body := range map[string]string{
		"podman": `case "$1" in
exec) echo repaired ;;
inspect) printf '10.89.0.3 fc00::3 \n10.89.0.2 fc00::2 \n' ;;
esac`,
		// The worker's kubelet registers its new address by the third time
		// the nodes are asked for.
		"kubectl": `case "$*" in
*"get nodes"*)
	echo >> asked
	n=0; while read -r _; do n=$((n+1)); done < asked
	[ $n -lt 3 ] && worker=10.89.0.4 || worker=10.89.0.2
	printf 'c1-control-plane 10.89.0.3\nc1-worker %s\n' $worker ;;
esac`,
	} {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' %s \"$*\" >> %q\ncd %q\n%s\n", name, log, dir, body)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	prev := nodeAddrPoll
	nodeAddrPoll = time.Millisecond
	t.Cleanup(func() { nodeAddrPoll = prev })

	var out bytes.Buffer
	if err := Start(&out, engine.Podman, "c1", []string{"c1-control-plane", "c1-worker"}); err != nil {
		t.Fatalf("Start: %v\n%s", err, out.String())
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	at := 0
	for _, want := range []string{
		"podman start c1-control-plane c1-worker\n",
		"podman exec c1-control-plane sh -c i=0", "\nflush /etc/kubernetes\n",
		"podman exec c1-worker sh -c i=0", "\nflush /etc/kubernetes\n",
		"get --raw /readyz\n",
		"podman exec c1-control-plane sh -c flush()", "\ncd /etc/kubernetes",
		"podman inspect ",
		"get nodes ", "get nodes ", "get nodes ",
		"-n kube-system delete pods -l app=kindnet --timeout=2m0s\n",
		"-n kube-system rollout status daemonset/kindnet ",
		"wait --for=condition=Ready nodes --all ",
	} {
		i := strings.Index(got[at:], want)
		if i < 0 {
			t.Fatalf("no %q after the calls before it, in\n%s", want, got)
		}
		at += i + len(want)
	}
	if !strings.Contains(out.String(), "pointed the kubelet of node c1-control-plane at the apiserver by name") {
		t.Errorf("Start printed\n%s\nwant it to say it repaired the kubelet", out.String())
	}
}

func TestWaitForNodeAddressesGivesUp(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"podman":  "echo '10.89.0.3 '",
		"kubectl": "echo 'c1-control-plane 10.89.0.5'",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	err := waitForNodeAddresses(engine.Podman, "c1", []string{"c1-control-plane"}, 0)
	for _, want := range []string{"c1-control-plane", "10.89.0.5", "10.89.0.3"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("waitForNodeAddresses = %v, want it to name %s", err, want)
		}
	}
}

func TestStaleNode(t *testing.T) {
	now := map[string][]string{"a": {"10.89.0.3", "fc00::3"}, "b": {"10.89.0.2", "fc00::2"}}
	for _, tt := range []struct {
		name, registered, stale string
	}{
		{"IPv4", "a 10.89.0.3\nb 10.89.0.2\n", ""},
		{"dual stack", "a 10.89.0.3 fc00::3\nb fc00::2 10.89.0.2\n", ""},
		{"an old address", "a 10.89.0.3\nb 10.89.0.4\n", "node b"},
		{"one address of two is old", "a 10.89.0.3 fc00::9\nb 10.89.0.2 fc00::2\n", "node a"},
		{"no address", "a\nb 10.89.0.2\n", "node a"},
		{"not registered", "a 10.89.0.3\n", "node b"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := staleNode(tt.registered, now)
			if tt.stale == "" && err != nil {
				t.Errorf("staleNode = %v, want nil", err)
			}
			if tt.stale != "" && (err == nil || !strings.Contains(err.Error(), tt.stale)) {
				t.Errorf("staleNode = %v, want it to name %s", err, tt.stale)
			}
		})
	}
}

func TestRepairKubeletScript(t *testing.T) {
	const byName = "    server: https://c1-control-plane:6443\n"
	conf := func(server string) string {
		return "clusters:\n- cluster:\n    certificate-authority-data: AAAA\n" + server + "  name: c1\n"
	}
	for _, tt := range []struct {
		name, kubelet string
		restarted     bool
	}{
		{"an address", "    server: https://10.89.0.5:6443\n", true},
		{"the name already", byName, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range map[string]string{"admin.conf": conf(byName), "kubelet.conf": conf(tt.kubelet)} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\necho \"$*\" >> calls\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			script := strings.Replace(repairKubeletScript, "/etc/kubernetes", dir, 1)
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("the script: %v\n%s", err, out)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "kubelet.conf")); err != nil || string(got) != conf(byName) {
				t.Errorf("kubelet.conf =\n%s(%v)\nwant\n%s", got, err, conf(byName))
			}
			restarts, _ := os.ReadFile(filepath.Join(dir, "calls"))
			if want := map[bool]string{true: "restart kubelet\n"}[tt.restarted]; string(restarts) != want {
				t.Errorf("systemctl ran with %q, want %q", restarts, want)
			}
			if got := strings.TrimSpace(string(out)) == "repaired"; got != tt.restarted {
				t.Errorf("the script printed %q, want repaired = %v", out, tt.restarted)
			}
		})
	}
}

// A disk that never finishes a sync, someone else's among them, must not hang
// a resume; and a sync that ends is noticed at once, whatever the shell.
func TestBoundedSync(t *testing.T) {
	for _, shell := range []string{"sh", "dash", "bash"} {
		if _, err := exec.LookPath(shell); err != nil {
			continue
		}
		for _, tt := range []struct {
			name, sync string
			ok         bool
		}{
			{"ends", "exit 0", true},
			{"fails", "exit 1", false},
			{"never ends", "exec sleep 20", false},
		} {
			t.Run(shell+" "+tt.name, func(t *testing.T) {
				bin := t.TempDir()
				if err := os.WriteFile(filepath.Join(bin, "sync"), []byte("#!/bin/sh\n"+tt.sync+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				// Two polls of the thirty seconds' three hundred.
				cmd := exec.Command(shell, "-c", strings.Replace(boundedSync, "-lt 300", "-lt 2", 1)+"\nflush /")
				if tt.name == "ends" {
					cmd = exec.Command(shell, "-c", boundedSync+"\nflush /")
				}
				cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
				start := time.Now()
				out, err := cmd.CombinedOutput()
				if (err == nil) != tt.ok {
					t.Errorf("flush = %v, want ok = %v\n%s", err, tt.ok, out)
				}
				if gaveUp := strings.Contains(string(out), "not on disk"); gaveUp != (tt.name == "never ends") {
					t.Errorf("flush printed %q", out)
				}
				if took := time.Since(start); took > 10*time.Second {
					t.Errorf("flush took %s", took)
				}
			})
		}
	}
}
