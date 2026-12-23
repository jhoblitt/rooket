package cmd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rooket/internal/cache"
	"github.com/jhoblitt/rooket/internal/engine"
	"github.com/jhoblitt/rooket/internal/zot"
)

func TestCacheSummaryReady(t *testing.T) {
	got := cacheSummary(true, nil)
	if !strings.Contains(got, cache.ContainerName) {
		t.Errorf("ready summary should name the container, got %q", got)
	}
	if strings.Contains(got, "UNAVAILABLE") {
		t.Errorf("ready summary must not read as a failure, got %q", got)
	}
	if strings.Contains(got, "\n") {
		t.Errorf("ready summary must stay on the banner's one line, got %q", got)
	}
}

func TestCacheSummaryUnavailable(t *testing.T) {
	cause := errors.New("Requesting bearer token: received unexpected HTTP status: 403 Forbidden")
	got := cacheSummary(false, cause)

	// The cause is the whole point: a bare "unavailable" sends the reader back
	// to scrollback they have already lost.
	for _, want := range []string{
		"UNAVAILABLE",
		cause.Error(),
		"NOT wired",
		"re-run",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("failure summary missing %q:\n%s", want, got)
		}
	}
}

// cacheHost is what a stubbed engine and HOME present to setupCache.
type cacheHost struct {
	kindNetwork bool   // the engine has a network named kind
	cacheImage  string // the image the cache container runs; "" is no cache
	onKind      bool   // the cache container is attached to the kind network
	config      []byte // the cache config on disk; nil is none
	lsFails     bool   // network ls fails
	netsFail    bool   // reading the cache container's networks fails
}

// stubCacheHost gives the test a fresh HOME holding h's cache config, makes
// podman the engine, and puts on PATH, alone, a podman that answers as h and
// keeps what is done to it: run creates the cache, attached to the network its
// --network names, rm removes it, and network connect attaches it. It returns
// the path of the log of each call's arguments, one call per line.
func stubCacheHost(t *testing.T, h cacheHost) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	if h.config != nil {
		path, err := cacheConfigPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, h.config, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	keep(t, &containerEngine)
	containerEngine = engine.Podman

	state := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(state, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if h.kindNetwork {
		write("networks", "podman\nkind\n")
	}
	if h.lsFails {
		write("ls-fails", "")
	}
	if h.netsFail {
		write("nets-fail", "")
	}
	if h.cacheImage != "" {
		write("cache", h.cacheImage+"\n")
		networks := "podman"
		if h.onKind {
			networks += " kind"
		}
		write("attached", networks+"\n")
	}
	// Only shell builtins: nothing else is on PATH.
	script := `#!/bin/sh
s=STATE
printf '%s\n' "$*" >> "$s/log"
show() { [ -f "$1" ] && while IFS= read -r l; do printf '%s\n' "$l"; done < "$1"; return 0; }
case "$1" in
ps)
	[ -s "$s/cache" ] && echo rooket-cache ;;
inspect)
	[ -s "$s/cache" ] || { echo "Error: no such object: rooket-cache" >&2; exit 125; }
	case "$3" in
	*.Config.Image*) show "$s/cache" ;;
	*.NetworkSettings.Networks*)
		[ -f "$s/nets-fail" ] && { echo "Error: template parsing failed" >&2; exit 125; }
		show "$s/attached" ;;
	esac ;;
network)
	case "$2" in
	ls)
		[ -f "$s/ls-fails" ] && { echo "Error: listing networks failed" >&2; exit 125; }
		show "$s/networks" ;;
	connect) echo "$3" >> "$s/attached" ;;
	esac ;;
run)
	: > "$s/attached"
	for a; do case "$a" in --network=*) echo "${a#--network=}" > "$s/attached" ;; esac; done
	echo IMAGE > "$s/cache" ;;
rm)
	: > "$s/cache"
	: > "$s/attached" ;;
esac
exit 0
`
	script = strings.NewReplacer("STATE", "'"+state+"'", "IMAGE", "'"+zot.Image+"'").Replace(script)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return filepath.Join(state, "log")
}

// currentCacheConfig is the cache config this rooket generates.
func currentCacheConfig(t *testing.T) []byte {
	t.Helper()
	cfg, err := cache.GenerateConfig()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// requireSetupCache runs setupCache, fails the test if it fails, and returns
// what it printed.
func requireSetupCache(t *testing.T) string {
	t.Helper()
	var out bytes.Buffer
	if err := setupCache(&out); err != nil {
		t.Fatalf("setupCache: %v\n%s", err, out.String())
	}
	return out.String()
}

// engineCalls returns the stubbed engine's calls in order.
func engineCalls(t *testing.T, logPath string) []string {
	t.Helper()
	log := strings.TrimSuffix(calls(t, logPath), "\n")
	if log == "" {
		return nil
	}
	return strings.Split(log, "\n")
}

// callStartingWith returns the first call that starts with prefix, or "".
func callStartingWith(calls []string, prefix string) string {
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			return c
		}
	}
	return ""
}

// The engine calls setupCache makes, as the stubbed engine logs them.
const (
	psCache       = "ps -a --filter name=^rooket-cache$ --format {{.Names}}"
	inspectImage  = "inspect -f {{.Config.Image}} rooket-cache"
	startCache    = "start rooket-cache"
	lookForKind   = "network ls --filter name=^kind$ --format {{.Name}}"
	readCacheNets = "inspect -f {{range $name, $net := .NetworkSettings.Networks}}{{$name}} {{end}} rooket-cache"
	connectCache  = "network connect kind rooket-cache"
)

// runCache is the call that creates the cache, attached to the kind network
// or to none.
func runCache(t *testing.T, onKind bool) string {
	t.Helper()
	path, err := cacheConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	network := ""
	if onKind {
		network = " --network=kind"
	}
	return "run -d --restart=always -p 127.0.0.1:5000:5000 -v rooket-cache-data:/var/lib/zot -v " + path +
		":/etc/zot/config.json:ro,z --name rooket-cache" + network + " " + zot.Image + " serve /etc/zot/config.json"
}

// On a host that runs kind clusters, setupCache makes the calls it made before
// it knew of hosts without the kind network, plus a look at the cache's
// networks, and, only when it creates the cache, a look for the network that
// decides whether to attach it. The cache every cluster on the host may be
// pulling through is touched no more than it was, and setupCache prints what
// it printed then, byte for byte: the two looks are quiet.
func TestSetupCacheKindUnchanged(t *testing.T) {
	t.Run("no cache", func(t *testing.T) {
		logPath := stubCacheHost(t, cacheHost{kindNetwork: true})
		out := requireSetupCache(t)

		// Recorded from fe3752a's setupCache on this stubbed host.
		printed := "+ podman " + psCache + "\n+ podman " + psCache + "\n+ podman " + runCache(t, true) + "\n"
		if out != printed {
			t.Errorf("setupCache printed\n%s\nwant what it printed before the network was looked at\n%s", out, printed)
		}

		// Recorded from setupCache before this host's network was looked at.
		today := []string{psCache, psCache, runCache(t, true)}
		want := []string{psCache, psCache, lookForKind, runCache(t, true), readCacheNets}
		if got := engineCalls(t, logPath); !slices.Equal(got, want) {
			t.Errorf("engine calls =\n%s\nwant today's\n%s\nwith the look for the network before run and at the cache's networks after:\n%s",
				strings.Join(got, "\n"), strings.Join(today, "\n"), strings.Join(want, "\n"))
		}
	})
	t.Run("cache running", func(t *testing.T) {
		logPath := stubCacheHost(t, cacheHost{
			kindNetwork: true, cacheImage: zot.Image, onKind: true, config: currentCacheConfig(t),
		})
		out := requireSetupCache(t)

		// Recorded from fe3752a's setupCache on this stubbed host.
		printed := "+ podman " + psCache + "\n+ podman " + inspectImage + "\n" +
			`cache container "rooket-cache" already exists; ensuring it is running` + "\n+ podman " + startCache + "\n"
		if out != printed {
			t.Errorf("setupCache printed\n%s\nwant what it printed before the network was looked at\n%s", out, printed)
		}

		// Recorded from setupCache before this host's network was looked at.
		today := []string{psCache, inspectImage, startCache}
		want := []string{psCache, inspectImage, startCache, readCacheNets}
		if got := engineCalls(t, logPath); !slices.Equal(got, want) {
			t.Errorf("engine calls =\n%s\nwant today's\n%s\nwith only the look at the cache's networks after:\n%s",
				strings.Join(got, "\n"), strings.Join(today, "\n"), strings.Join(want, "\n"))
		}
	})
}

// The cache's networks are read after it was created or found running, a
// step the base did not have. A failure there only warns: the cluster is
// wired to a cache that runs, as it always was, rather than left unwired.
func TestSetupCacheWarnsWhenItCannotReadTheCachesNetworks(t *testing.T) {
	for _, tc := range []struct {
		name string
		host cacheHost
	}{
		{name: "the cache created", host: cacheHost{kindNetwork: true, netsFail: true}},
		{name: "the cache found running", host: cacheHost{
			kindNetwork: true, cacheImage: zot.Image, onKind: true, config: currentCacheConfig(t), netsFail: true,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubCacheHost(t, tc.host)
			out := requireSetupCache(t)
			if !strings.Contains(out, "warning: read the networks of cache container rooket-cache") {
				t.Errorf("setupCache printed\n%s\nwant a warning saying what failed", out)
			}
		})
	}
}

// A host that has only run VM clusters has no kind network; the cache is
// created on none rather than not at all.
func TestSetupCacheWithoutKindNetwork(t *testing.T) {
	logPath := stubCacheHost(t, cacheHost{})
	requireSetupCache(t)

	got := engineCalls(t, logPath)
	run := callStartingWith(got, "run ")
	if run == "" {
		t.Fatalf("engine calls = %q, want the cache created", got)
	}
	if strings.Contains(run, "--network") {
		t.Errorf("the cache was created with %q, want no network on a host without kind's", run)
	}
	if c := callStartingWith(got, "network connect"); c != "" {
		t.Errorf("the engine was asked to %q on a host without the kind network", c)
	}
}

// An engine that cannot list its networks still gets the cache created as it
// always was, on the kind network: by then an outdated cache may already have
// been removed, and failing would leave the host with none.
func TestSetupCacheNetworkLookupFails(t *testing.T) {
	logPath := stubCacheHost(t, cacheHost{
		kindNetwork: true, lsFails: true, cacheImage: zot.Image, onKind: true, config: []byte("{}"),
	})
	requireSetupCache(t)

	got := engineCalls(t, logPath)
	if !slices.Contains(got, "rm -f rooket-cache") {
		t.Fatalf("engine calls = %q, want the outdated cache removed", got)
	}
	if run := callStartingWith(got, "run "); run != runCache(t, true) {
		t.Errorf("the cache was created with\n%s\nwant\n%s", run, runCache(t, true))
	}
}

// A cache a VM cluster created before the host had a kind network is off that
// network, where a kind cluster's nodes cannot reach it. It joins the network
// where it runs: it is shared, and another cluster may be pulling through it.
func TestSetupCacheAttachesExistingCache(t *testing.T) {
	logPath := stubCacheHost(t, cacheHost{kindNetwork: true, cacheImage: zot.Image, config: currentCacheConfig(t)})
	requireSetupCache(t)

	got := engineCalls(t, logPath)
	if !slices.Contains(got, connectCache) {
		t.Errorf("engine calls = %q, want %q", got, connectCache)
	}
	for _, c := range got {
		verb, _, _ := strings.Cut(c, " ")
		if slices.Contains([]string{"rm", "run", "stop", "restart", "kill"}, verb) {
			t.Errorf("the engine was asked to %q, want the running cache left running", c)
		}
	}
}

// Re-creating the cache for a changed config or zot image keeps it on the kind
// network.
func TestSetupCacheRecreateKeepsKindNetwork(t *testing.T) {
	tests := []struct {
		name string
		host cacheHost
	}{
		{
			name: "config changed",
			host: cacheHost{kindNetwork: true, cacheImage: zot.Image, onKind: true, config: []byte("{}")},
		},
		{
			name: "image changed",
			host: cacheHost{kindNetwork: true, cacheImage: "ghcr.io/project-zot/zot:v2.0.0", onKind: true, config: currentCacheConfig(t)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logPath := stubCacheHost(t, tt.host)
			requireSetupCache(t)

			got := engineCalls(t, logPath)
			if !slices.Contains(got, "rm -f rooket-cache") {
				t.Fatalf("engine calls = %q, want the cache re-created", got)
			}
			if run := callStartingWith(got, "run "); run != runCache(t, true) {
				t.Errorf("the cache was re-created with\n%s\nwant\n%s", run, runCache(t, true))
			}
		})
	}
}
