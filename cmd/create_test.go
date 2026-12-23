package cmd

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jhoblitt/rooket/internal/cluster"
	"github.com/jhoblitt/rooket/internal/engine"
	"github.com/jhoblitt/rooket/internal/registry"
)

// Resume rebuilds a cluster only when the run asked for a different worker
// count than the cluster was created with — not whenever its node set looks
// wrong, which a missing container or a run racing another mid-create also
// produce, and which are reported rather than destroyed. The device check
// alone misses the request whenever the nodes coming or going hold no disks
// (--disk-count 0).
func TestWorkerCountChanged(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := writeShape("single", clusterShape{Workers: 1, DiskCount: 0, IQNDate: "2003-01"}); err != nil {
		t.Fatal(err)
	}

	if from, changed := workerCountChanged("single", 3); !changed || from != 1 {
		t.Errorf("workerCountChanged(single, 3) = (%d, %v), want (1, true)", from, changed)
	}
	if _, changed := workerCountChanged("single", 1); changed {
		t.Error("workerCountChanged(single, 1) = true for the recorded count, want false")
	}
	// A cluster from before rooket recorded shapes gives no basis to rebuild on.
	if _, changed := workerCountChanged("predates-records", 3); changed {
		t.Error("workerCountChanged with no record = true, want false")
	}
}

// createdCluster is what a stubbed cluster create did.
type createdCluster struct {
	out     string // what create printed, the kind config among it
	calls   string // each stubbed command's invocation, "<command> <args>" per line
	scripts string // every script piped into a node
	port    int    // the registry's host port
}

// createTestCluster names the cluster runCreate creates.
const createTestCluster = "create"

// runCreate creates a one-worker cluster without OSD disks, given opts,
// against stubs for every command a create reaches — kind, podman, kubectl
// and helm — and nothing else on PATH, so no real one can run. kind lists no
// cluster and podman no container, so everything is created afresh; podman is
// kindHostPodman.
func runCreate(t *testing.T, opts createOpts) createdCluster {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	// cluster.Create writes the kind config it hands kind to the temp dir.
	t.Setenv("TMPDIR", t.TempDir())
	keep(t, &containerEngine)
	containerEngine = engine.Podman

	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls.log")
	scriptDir := t.TempDir()
	stubs := map[string]string{
		"kind":    `[ "$1 $2" = "get nodes" ] && printf '%s\n' "$4-control-plane" "$4-worker"`,
		"podman":  kindHostPodman(scriptDir),
		"kubectl": ":",
		"helm":    ":",
	}
	for name, body := range stubs {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' %s \"$*\" >> %q\n%s\nexit 0\n", name, logPath, body)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	serveRegistryWhenRun(t, logPath, registry.ContainerName(createTestCluster), port)

	var out bytes.Buffer
	if err := createClusterRun(&out, createTestCluster, port, true, 1, 0, "2003-01",
		"29.0.0", cluster.DefaultPromCRDsRelease, "", cluster.IPv4, opts); err != nil {
		t.Fatalf("create: %v\n%s", err, out.String())
	}

	entries, err := os.ReadDir(scriptDir)
	if err != nil {
		t.Fatal(err)
	}
	var scripts strings.Builder
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(scriptDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		scripts.Write(b)
	}
	return createdCluster{out: out.String(), calls: calls(t, logPath), scripts: scripts.String(), port: port}
}

// kindHostPodman is the body of a podman stub for a host kind has run on: it
// has the kind network, which kind never removes, and any container it is
// asked about is attached to it. Every script piped into a node runs to its
// end and is kept in scriptDir, one file per exec, since nodes run theirs
// concurrently.
func kindHostPodman(scriptDir string) string {
	return fmt.Sprintf(`case "$1" in
exec)
	while IFS= read -r line || [ -n "$line" ]; do printf '%%s\n' "$line"; done > %q/$$
	echo ROOKET_DONE ;;
network) [ "$2" = ls ] && echo kind ;;
inspect) case "$3" in *.NetworkSettings.Networks*) echo 'kind ' ;; esac ;;
esac`, scriptDir)
}

// serveRegistryWhenRun stands in for the registry container's zot: it answers
// on port once the stubbed engine has been asked to run the registry, and not
// before, because create first requires the port to be free.
func serveRegistryWhenRun(t *testing.T, logPath, regName string, port int) {
	t.Helper()
	ctx := t.Context()
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if b, _ := os.ReadFile(logPath); engineRun(string(b), regName) != "" {
				break
			}
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			t.Errorf("serve the registry's port: %v", err)
			return
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}
		go func() { _ = srv.Serve(ln) }()
		<-ctx.Done()
		_ = srv.Close()
	})
	t.Cleanup(wg.Wait)
}

// engineRun returns the engine call that ran container name, or "".
func engineRun(calls, name string) string {
	for line := range strings.SplitSeq(calls, "\n") {
		if strings.HasPrefix(line, "podman run ") && strings.Contains(line, " --name "+name+" ") {
			return line
		}
	}
	return ""
}

// bannerCacheLine returns the value of the ready banner's image-cache line.
func bannerCacheLine(out string) string {
	for line := range strings.SplitSeq(out, "\n") {
		if v, ok := strings.CutPrefix(line, "  image cache:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// A guest's cluster uses the cache it is given: it starts none of its own,
// wires every node's upstream mirrors to that address, and says so.
func TestCreateWithCacheAddrStartsNoCache(t *testing.T) {
	r := runCreate(t, createOpts{CacheAddr: "10.0.0.1:5000"})

	for line := range strings.SplitSeq(r.calls, "\n") {
		if strings.HasPrefix(line, "podman ") && strings.Contains(line, "rooket-cache") {
			t.Errorf("create given a cache address ran %q", line)
		}
	}
	if !strings.Contains(r.scripts, "http://10.0.0.1:5000/v2/quay.io") {
		t.Errorf("node scripts do not mirror quay.io to the given cache:\n%s", r.scripts)
	}
	if got := bannerCacheLine(r.out); !strings.Contains(got, "10.0.0.1:5000") {
		t.Errorf("banner's image cache line = %q, want it to name 10.0.0.1:5000", got)
	}
}

func TestCreateWithAPIPort(t *testing.T) {
	r := runCreate(t, createOpts{APIServerPort: 6443})

	if !strings.Contains(r.out, "apiServerPort: 6443") {
		t.Errorf("kind config does not set apiServerPort: 6443:\n%s", r.out)
	}
}

func TestCreateWithRegistryListen(t *testing.T) {
	r := runCreate(t, createOpts{RegistryListen: "0.0.0.0"})

	regRun := engineRun(r.calls, registry.ContainerName(createTestCluster))
	if want := fmt.Sprintf(" 0.0.0.0:%d:5000 ", r.port); !strings.Contains(regRun, want) {
		t.Errorf("registry run = %q, want it published on%s", regRun, want)
	}
}

// A VM can be cut off right after a push, and a registry in one flushes it.
func TestCreateFlushesPushesOnlyInAVM(t *testing.T) {
	for _, listen := range []string{"", "0.0.0.0"} {
		runCreate(t, createOpts{RegistryListen: listen})
		path, err := registryConfigPath(createTestCluster)
		if err != nil {
			t.Fatal(err)
		}
		config, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if commits := strings.Contains(string(config), `"commit": true`); commits != (listen != "") {
			t.Errorf("listening on %q, the registry's config flushes pushes = %v:\n%s", listen, commits, config)
		}
	}
}

// The host moves a cluster's registry to another port when its own is taken
// while the VM is off. The guest's create follows it, where a create that is
// not in a guest keeps to the port it recorded.
func TestCreateFollowsTheHostsRegistryPort(t *testing.T) {
	const name = "c1"
	reg := registry.ContainerName(name)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hostPort := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name     string
		opts     createOpts
		wantPort int
		wantErr  string
	}{
		{"in a guest", createOpts{RegistryListen: "0.0.0.0"}, hostPort, "check cluster existence"},
		{"on a host", createOpts{}, 5007, "already uses registry port 5007"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			allPortsBindable(t)
			if err := writeRegistryPort(name, 5007); err != nil {
				t.Fatal(err)
			}
			// Without kind on PATH, create ends once it has settled the port.
			log := stubPodman(t, fmt.Sprintf("case \"$1\" in\nps) echo %s ;;\nesac", reg))

			err := createClusterRun(io.Discard, name, hostPort, true, 1, 0, "2003-01", "29.0.0", "prom-crds",
				defaultNodeImage, cluster.IPv4, tt.opts)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("create = %v, want %q", err, tt.wantErr)
			}
			if got := readRegistryPort(name); got != tt.wantPort {
				t.Errorf("recorded port = %d, want %d", got, tt.wantPort)
			}
			removed := strings.Contains(calls(t, log), "rm -f -v "+reg)
			if want := tt.wantPort == hostPort; removed != want {
				t.Errorf("removed the registry on the old port = %v, want %v:\n%s", removed, want, calls(t, log))
			}
		})
	}
}

// Outside a guest, create is what it was before it could be given any of
// these: kind picks the API server's port, the registry is published on
// loopback, and the shared cache is started on the kind network and wired by
// its container name.
func TestCreateDefaultsUnchanged(t *testing.T) {
	r := runCreate(t, createOpts{})

	if strings.Contains(r.out, "apiServerPort") {
		t.Errorf("kind config sets apiServerPort:\n%s", r.out)
	}
	regRun := engineRun(r.calls, registry.ContainerName(createTestCluster))
	if want := fmt.Sprintf(" 127.0.0.1:%d:5000 ", r.port); !strings.Contains(regRun, want) {
		t.Errorf("registry run = %q, want it published on%s", regRun, want)
	}
	if cacheRun := engineRun(r.calls, "rooket-cache"); !strings.Contains(cacheRun, " --network=kind ") {
		t.Errorf("cache run = %q, want the shared cache started on the kind network:\n%s", cacheRun, r.calls)
	}
	if !strings.Contains(r.scripts, "http://rooket-cache:5000/v2/quay.io") {
		t.Errorf("node scripts do not mirror quay.io to the shared cache:\n%s", r.scripts)
	}
	if got := bannerCacheLine(r.out); !strings.HasPrefix(got, "rooket-cache ") {
		t.Errorf("banner's image cache line = %q, want it to name rooket-cache", got)
	}
}

// A resume that failed or was cut short leaves nodes that run, and so look
// like those of a whole cluster. The next run resumes again instead of taking
// them for one; a cluster that is running otherwise is left alone.
func TestResumeCutShortIsResumedAgain(t *testing.T) {
	const name = "c1"
	t.Setenv("HOME", t.TempDir())
	fail := filepath.Join(t.TempDir(), "fail")
	log := stubPodman(t, fmt.Sprintf(`case "$1 $2 $3" in
"inspect --format {{.State.Status}}"*) [ -e %[1]q.stopped ] && echo exited || echo running ;;
"inspect "*) echo 10.89.0.2 ;;
"start "*) [ ! -e %[1]q ] ;;
esac`, fail))
	bin := os.Getenv("PATH")
	for stub, body := range map[string]string{
		"kind":    "echo c1-control-plane",
		"kubectl": `case "$*" in *"get nodes"*) echo c1-control-plane 10.89.0.2 ;; esac`,
	} {
		if err := os.WriteFile(filepath.Join(bin, stub), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	starts := func() int { return strings.Count(calls(t, log), "start "+name) }
	resume := func() error {
		_, err := resumeCluster(io.Discard, name, 0, cluster.IPv4, nil)
		return err
	}

	if err := resume(); err != nil || starts() != 0 {
		t.Fatalf("a running cluster: %v, started %d times, want 0", err, starts())
	}
	marker, err := resumeMarker(name)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, fail, "")
	writeFile(t, fail+".stopped", "")
	if err := resume(); err == nil || starts() != 1 {
		t.Fatalf("a resume that fails = %v, started %d times, want an error and 1", err, starts())
	}
	requireFileKept(t, marker)
	for _, f := range []string{fail, fail + ".stopped"} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := resume(); err != nil || starts() != 2 {
		t.Fatalf("the next resume = %v, started %d times, want 2", err, starts())
	}
	requireFileGone(t, marker)
	if err := resume(); err != nil || starts() != 2 {
		t.Fatalf("the run after it = %v, started %d times, want still 2", err, starts())
	}

	// A cluster deleted before it was resumed takes the record with it.
	writeFile(t, marker, "")
	if err := deleteClusterAndZap(io.Discard, name, false); err != nil {
		t.Fatal(err)
	}
	requireFileGone(t, marker)
}
