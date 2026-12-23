package cmd

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jhoblitt/rooket/internal/engine"
	"github.com/jhoblitt/rooket/internal/vm"
)

// registryServer serves h on a port of 127.0.0.1 for the rest of the test,
// and returns the port and the count of requests it has been sent.
func registryServer(t *testing.T, h http.HandlerFunc) (int, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().(*net.TCPAddr).Port, &requests
}

// baseEndpoint answers the distribution API's base endpoint as a running
// registry does, and nothing else.
func baseEndpoint(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != "/v2/" {
		w.WriteHeader(http.StatusNotFound)
	}
}

// unusedPort returns a port of 127.0.0.1 nothing listens on.
func unusedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// stubPodman makes the engine a podman, alone on PATH, that logs each call's
// arguments, one call per line, to the file it returns, then runs body.
func stubPodman(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\n%s\n", logPath, body)
	if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	keep(t, &containerEngine)
	containerEngine = engine.Podman
	return logPath
}

// A VM cluster's registry is in its VM, where no host engine sees it, so it is
// up when the cluster's own VM runs and the registry answers through the port
// the VM forwards. While the VM does not run, the port is not the cluster's,
// and nothing is sent to it.
func TestRegistryUpVM(t *testing.T) {
	tests := []struct {
		name      string
		state     vm.State
		marked    bool
		fail      string           // the hypervisor call that fails, if any
		serve     http.HandlerFunc // nil when nothing listens on the port
		want      bool
		wantAsked bool // whether the registry port is sent a request
	}{
		{name: "running, registry answers", state: vm.Running, marked: true, serve: baseEndpoint, want: true, wantAsked: true},
		{name: "running, nothing on the port", state: vm.Running, marked: true},
		{
			name: "running, registry answers unavailable", state: vm.Running, marked: true, wantAsked: true,
			serve: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) },
		},
		{name: "shut off", state: vm.ShutOff, marked: true, serve: baseEndpoint},
		{name: "absent", state: vm.Absent, serve: baseEndpoint},
		{name: "running, not rooket's", state: vm.Running, serve: baseEndpoint},
		{name: "state unreadable", state: vm.Running, marked: true, fail: "state", serve: baseEndpoint},
		{name: "running, marker unreadable", state: vm.Running, marked: true, fail: "marked", serve: baseEndpoint},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			t.Setenv("PATH", t.TempDir())
			f.setDomain("c1", tt.state, tt.marked)
			if tt.fail != "" {
				f.fail = map[string]error{tt.fail: errors.New("virsh failed")}
			}
			port, requests := unusedPort(t), &atomic.Int32{}
			if tt.serve != nil {
				port, requests = registryServer(t, tt.serve)
			}

			if got := registryUp(io.Discard, "c1", port); got != tt.want {
				t.Errorf("registryUp = %v, want %v", got, tt.want)
			}
			if asked := requests.Load() > 0; asked != tt.wantAsked {
				t.Errorf("the registry port was sent %d requests, want any: %v", requests.Load(), tt.wantAsked)
			}
		})
	}
}

// A redirect would carry the question to another port than the one the VM
// forwards, whose answer says nothing about the cluster's registry.
func TestRegistryUpVMFollowsNoRedirect(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	t.Setenv("PATH", t.TempDir())
	f.setDomain("c1", vm.Running, true)
	elsewhere, elsewhereRequests := registryServer(t, baseEndpoint)
	port, _ := registryServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, fmt.Sprintf("http://127.0.0.1:%d/v2/", elsewhere), http.StatusFound)
	})

	if registryUp(io.Discard, "c1", port) {
		t.Error("registryUp = true for a port that redirects elsewhere, want false")
	}
	if n := elsewhereRequests.Load(); n != 0 {
		t.Errorf("the redirect's target was sent %d requests, want none", n)
	}
}

// A port that accepts and never answers, as a forwarded port can while the
// guest is busy, must not hold up the caller.
func TestRegistryUpVMGivesUpOnASilentRegistry(t *testing.T) {
	f := newFakeHypervisor()
	newVMCluster(t, f, "c1")
	t.Setenv("PATH", t.TempDir())
	f.setDomain("c1", vm.Running, true)
	keep(t, &registryProbeLimit)
	registryProbeLimit = 50 * time.Millisecond
	port, _ := registryServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Answers, late, unless the asker gave up first.
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		baseEndpoint(w, r)
	})

	if registryUp(io.Discard, "c1", port) {
		t.Error("registryUp = true for a registry that answered after the limit, want false")
	}
}

// A kind cluster's registry is asked of this run's engine exactly as before VM
// mode: no hypervisor, and nothing sent to the registry's port. $ROOKET_VM
// only chooses the mode of a cluster that has none yet, so it changes nothing
// here.
func TestRegistryUpKindUnchanged(t *testing.T) {
	tests := []struct {
		name      string
		running   string // what 'inspect' prints for the registry container
		want      bool
		wantCalls []string
	}{
		{
			name: "running on the port", running: "true", want: true,
			wantCalls: []string{"inspect -f {{.State.Running}} c1-registry", "port c1-registry 5000/tcp"},
		},
		{
			name: "stopped", running: "false",
			wantCalls: []string{"inspect -f {{.State.Running}} c1-registry"},
		},
	}
	for _, tt := range tests {
		for _, rooketVM := range []string{"", "1"} {
			t.Run(fmt.Sprintf("%s, ROOKET_VM=%s", tt.name, rooketVM), func(t *testing.T) {
				t.Setenv("HOME", t.TempDir())
				t.Setenv("ROOKET_VM", rooketVM)
				f := newFakeHypervisor()
				useFakeHypervisor(t, f)
				port, requests := registryServer(t, baseEndpoint)
				logPath := stubPodman(t, fmt.Sprintf(`case "$1" in
inspect) echo %s ;;
port) echo 127.0.0.1:%d ;;
esac`, tt.running, port))

				if got := registryUp(io.Discard, "c1", port); got != tt.want {
					t.Errorf("registryUp = %v, want %v", got, tt.want)
				}
				if got := logLines(calls(t, logPath)); !slices.Equal(got, tt.wantCalls) {
					t.Errorf("podman ran %q, want %q", got, tt.wantCalls)
				}
				requireCalls(t, f)
				if n := requests.Load(); n != 0 {
					t.Errorf("the registry port was sent %d requests, want none", n)
				}
			})
		}
	}
}

// logLines splits a stub's log into its calls.
func logLines(log string) []string {
	if log = strings.TrimSpace(log); log == "" {
		return nil
	}
	return strings.Split(log, "\n")
}

// With the tree unchanged and every stamped image in the VM's registry, there
// is nothing to build or push; asking a host engine would find no registry
// and push again. A registry that answers but has lost a stamped image, as a
// recreated one has, is pushed to again.
func TestBuildSkipCheckVM(t *testing.T) {
	tests := []struct {
		name         string
		hasManifest  bool
		wantSkip     bool
		wantRepushed bool
	}{
		{name: "image in the registry", hasManifest: true, wantSkip: true},
		{name: "image gone from the registry", wantRepushed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, "c1")
			f.setDomain("c1", vm.Running, true)
			logPath := stubPodman(t, "")
			port, _ := registryServer(t, func(w http.ResponseWriter, r *http.Request) {
				if tt.hasManifest && r.Method == http.MethodHead && r.URL.Path == "/v2/rook/ceph/manifests/master" {
					w.Header().Set("Docker-Content-Digest", "sha256:abc")
					return
				}
				baseEndpoint(w, r)
			})
			fp := treeFP{Head: "abc", Describe: "v1-1-gabc", DiffSum: "d", StatusSum: "s", UntrackedSum: "u", BuildEnv: "e"}
			stamp := &buildStamp{
				Version: buildStampVersion, Dir: "/src/rook", Fingerprint: fp, GitRef: "master",
				Images: []stampImage{{
					Source: "build-x/ceph-amd64", Ref: fmt.Sprintf("localhost:%d/rook/ceph:master", port),
					Repo: "rook/ceph", Tag: "master", Digest: "sha256:abc",
				}},
			}

			reason, repush := buildSkipCheck(io.Discard, fp, nil, stamp, "/src/rook", "c1", port, "rook", "", "master")
			if skip := reason == ""; skip != tt.wantSkip {
				t.Errorf("buildSkipCheck reason = %q; want a skip: %v", reason, tt.wantSkip)
			}
			if repushed := repush != nil; repushed != tt.wantRepushed {
				t.Errorf("buildSkipCheck repush = %+v; want a repush: %v", repush, tt.wantRepushed)
			}
			if log := calls(t, logPath); log != "" {
				t.Errorf("buildSkipCheck asked the host's engine:\n%s", log)
			}
		})
	}
}

// load pushes to a VM cluster's registry from the host, through the port the
// VM forwards, once the registry answers there; it does not look for the
// registry among the host engines' containers, where it never is. A
// hypervisor that cannot say whether the VM runs is named as the reason,
// rather than taken for a registry that is down.
func TestLoadVM(t *testing.T) {
	const name, image = "c1", "rook/ceph:dev"
	tests := []struct {
		name    string
		answers bool
		fail    string // the hypervisor call that fails, if any
		wantErr string
	}{
		{name: "registry answers", answers: true},
		{name: "registry does not answer", wantErr: `no registry answers for cluster "c1" on port`},
		{
			name: "VM state unreadable", answers: true, fail: "state",
			wantErr: `could not ask libvirt (virsh failed) whether the VM of cluster "c1" is running`,
		},
		{
			name: "VM marker unreadable", answers: true, fail: "marked",
			wantErr: `could not ask libvirt (virsh failed) whether the VM of cluster "c1" is running`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeHypervisor()
			newVMCluster(t, f, name)
			f.setDomain(name, vm.Running, true)
			if tt.fail != "" {
				f.fail = map[string]error{tt.fail: errors.New("virsh failed")}
			}
			port := unusedPort(t)
			if tt.answers {
				port, _ = registryServer(t, baseEndpoint)
			}
			if err := writeRegistryPort(name, port); err != nil {
				t.Fatal(err)
			}

			log, err := runLoad(t, loadHost{docker: true}, image, "--name", name)
			var want []string
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("load = %v, want success", err)
				}
				dest := fmt.Sprintf("localhost:%d/rook/ceph:dev", port)
				want = []string{"tag " + image + " " + dest, "push --tls-verify=false " + dest}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("load = %v, want %q", err, tt.wantErr)
			}
			if got := logLines(log); !slices.Equal(got, want) {
				t.Errorf("the host's engines ran %q, want %q", got, want)
			}
		})
	}
}
