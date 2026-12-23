package cache

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"text/template"

	"github.com/jhoblitt/rooket/internal/engine"
	"github.com/jhoblitt/rooket/internal/zot"
)

func TestRunArgs(t *testing.T) {
	cfg := Config{
		Network:        "kind",
		HostConfigPath: "/home/u/.config/rooket/cache-config.json",
	}
	args := runArgs(cfg)
	joined := strings.Join(args, " ")

	// The config is generated under the user's home, whose SELinux type a
	// confined container cannot read. Without a relabel option zot exits at
	// startup on any enforcing host, and every node silently falls back to
	// pulling from upstream.
	if !slices.Contains(args, cfg.HostConfigPath+":"+zot.ConfigPath+":ro,z") {
		t.Errorf("config mount must carry the SELinux relabel option:\n%s", joined)
	}
	// The blobs live in a *named* volume: an anonymous one would be discarded
	// on every recreation, which is exactly what an image or config change
	// now triggers.
	if !slices.Contains(args, VolumeName+":"+zot.StoragePath) {
		t.Errorf("cache storage must be the named volume %s:\n%s", VolumeName, joined)
	}
	if !slices.Contains(args, zot.Image) {
		t.Errorf("cache must run the shared zot pin %q:\n%s", zot.Image, joined)
	}
}

func TestGenerateConfig(t *testing.T) {
	raw, err := GenerateConfig()
	if err != nil {
		t.Fatalf("GenerateConfig: %v", err)
	}

	var cfg zot.Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("generated config is not valid JSON: %v\n%s", err, raw)
	}

	if cfg.Extensions == nil {
		t.Fatal("config carries no extensions section; nothing would be proxied")
	}
	if !cfg.Extensions.Sync.Enable {
		t.Error("sync extension must be enabled; without it nothing is proxied")
	}

	// zot resolves an upstream from the repository prefix, so each upstream's
	// content must land under a destination equal to its namespace — that is
	// the path the nodes' hosts.toml asks for. Nodes get a hosts.toml for every
	// element of Upstreams, so each needs its own entry.
	regs := cfg.Extensions.Sync.Registries
	if len(regs) != len(Upstreams) {
		t.Fatalf("want one registry entry per upstream (%d), got %d", len(Upstreams), len(regs))
	}
	byDest := make(map[string]zot.SyncRegistry, len(regs))
	for _, r := range regs {
		if len(r.URLs) == 0 || len(r.Content) == 0 {
			t.Fatalf("registry entry has no url or content: %+v", r)
		}
		if got := r.Content[0].Prefix; got != "**" {
			t.Errorf("%s prefix = %q, want ** (all repositories within the registry)", r.URLs[0], got)
		}
		if !r.OnDemand {
			t.Errorf("%s: onDemand must be set; a poll-only mirror would never populate", r.URLs[0])
		}
		if !r.TLSVerify {
			t.Errorf("%s: tlsVerify must stay on for upstream fetches", r.URLs[0])
		}
		byDest[r.Content[0].Destination] = r
	}
	for _, ns := range Upstreams {
		if _, ok := byDest["/"+ns]; !ok {
			t.Errorf("no registry entry at destination /%s; pulls through its hosts.toml would miss the cache", ns)
		}
	}

	// The registries a rook deployment pulls from. One missing is not fatal —
	// an unproxied registry pulls straight from the internet — but it silently
	// forfeits the cache for those images.
	for _, tc := range []struct{ ns, url string }{
		{"quay.io", "https://quay.io"},
		{"registry.k8s.io", "https://registry.k8s.io"},
		// docker.io is the one namespace whose registry API lives elsewhere.
		{"docker.io", "https://index.docker.io"},
	} {
		t.Run(tc.ns, func(t *testing.T) {
			r, ok := byDest["/"+tc.ns]
			if !ok {
				t.Fatalf("no registry entry at destination /%s, which rook pulls from", tc.ns)
			}
			if got := r.URLs[0]; got != tc.url {
				t.Errorf("url = %q, want %q", got, tc.url)
			}
		})
	}

	// Nodes reach the cache over the kind network at InClusterAddr, so it must
	// name the port zot listens on inside its container.
	if want := net.JoinHostPort(ContainerName, cfg.HTTP.Port); InClusterAddr() != want {
		t.Errorf("InClusterAddr = %q, want %q", InClusterAddr(), want)
	}

	// zot is OCI-native; without docker2s2 it cannot serve the Docker schema-2
	// manifests much of the ecosystem still publishes.
	if !strings.Contains(strings.Join(cfg.HTTP.Compat, ","), "docker2s2") {
		t.Errorf("http.compat must include docker2s2, got %v", cfg.HTTP.Compat)
	}
	if !cfg.Storage.GC {
		t.Error("gc must be on; the cache is shared by every cluster and grows unbounded otherwise")
	}
	if cfg.Storage.RootDirectory != zot.StoragePath {
		t.Errorf("rootDirectory = %q, want %q (the named volume mountpoint)", cfg.Storage.RootDirectory, zot.StoragePath)
	}
}

// TestCacheIsNotClusterScoped locks in the property that makes the cache
// shared: rooket's teardown paths delete "<cluster>-registry" by exact name, so
// a cache name that ever embedded a cluster name would be swept away with it.
func TestCacheIsNotClusterScoped(t *testing.T) {
	if strings.Contains(ContainerName, "registry") {
		t.Errorf("ContainerName %q must not collide with the per-cluster registry naming", ContainerName)
	}
}

// networkHost is what a stubbed engine reports about its networks and the
// cache container.
type networkHost struct {
	networks    string // what network ls lists, one network per line
	attached    string // the networks inspect says the cache is on
	noCache     bool   // there is no cache container
	unreachable bool   // every call fails, as when the engine cannot be reached
	lsFails     bool   // network ls fails
	// connect is how network connect answers: "" attaches the cache, "raced"
	// fails because another run attached it first, and "refused" fails.
	connect string
}

// stubNetworkHost puts on PATH, alone, a podman that answers as h and logs
// each call's arguments. It returns the engine and the log's path.
func stubNetworkHost(t *testing.T, h networkHost) (engine.Engine, string) {
	t.Helper()
	state := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(state, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("networks", h.networks)
	write("attached", h.attached)
	if h.noCache {
		write("no-cache", "")
	}
	if h.unreachable {
		write("unreachable", "")
	}
	if h.lsFails {
		write("ls-fails", "")
	}
	if h.connect != "" {
		write("connect-"+h.connect, "")
	}
	// Only shell builtins: nothing else is on PATH.
	script := strings.ReplaceAll(`#!/bin/sh
s=STATE
printf '%s\n' "$*" >> "$s/log"
show() { while IFS= read -r l; do printf '%s\n' "$l"; done < "$1"; }
[ -f "$s/unreachable" ] && { echo "Error: unable to connect to Podman socket" >&2; exit 125; }
case "$1" in
ps)
	[ -f "$s/no-cache" ] || echo rooket-cache ;;
inspect)
	[ -f "$s/no-cache" ] && { echo "Error: no such object: rooket-cache" >&2; exit 125; }
	show "$s/attached" ;;
network)
	case "$2" in
	ls)
		[ -f "$s/ls-fails" ] && { echo "Error: listing networks failed" >&2; exit 125; }
		show "$s/networks" ;;
	connect)
		[ -f "$s/connect-refused" ] && { echo "Error: network connect refused" >&2; exit 125; }
		echo "$3" >> "$s/attached"
		[ -f "$s/connect-raced" ] && { echo "Error: network is already connected" >&2; exit 125; } ;;
	esac ;;
esac
exit 0
`, "STATE", "'"+state+"'")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "podman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return engine.Podman, filepath.Join(state, "log")
}

// stubCalls returns the stubbed engine's calls in order.
func stubCalls(t *testing.T, logPath string) []string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.FieldsFunc(string(b), func(r rune) bool { return r == '\n' })
}

const connectKind = "network connect kind " + ContainerName

func TestEnsureOnNetworkConnectsWhenMissing(t *testing.T) {
	eng, logPath := stubNetworkHost(t, networkHost{networks: "podman\nkind\n", attached: "podman \n"})

	var out bytes.Buffer
	if err := EnsureOnNetwork(&out, eng, "kind"); err != nil {
		t.Fatalf("EnsureOnNetwork: %v\n%s", err, out.String())
	}
	if got := stubCalls(t, logPath); !slices.Contains(got, connectKind) {
		t.Errorf("engine calls = %q, want %q", got, connectKind)
	}
}

// A cache already on the network is the state of every host that runs kind
// clusters, and the check that finds it so is the only call made.
func TestEnsureOnNetworkNoopWhenAttached(t *testing.T) {
	eng, logPath := stubNetworkHost(t, networkHost{networks: "podman\nkind\n", attached: "kind podman \n"})

	var out bytes.Buffer
	if err := EnsureOnNetwork(&out, eng, "kind"); err != nil {
		t.Fatalf("EnsureOnNetwork: %v\n%s", err, out.String())
	}
	if got := stubCalls(t, logPath); len(got) != 1 || !strings.HasPrefix(got[0], "inspect ") {
		t.Errorf("engine calls = %q, want only the look at the cache's networks", got)
	}
}

// A host that has only run VM clusters has no kind network, which is not an
// error. A network whose name merely starts with "kind" is not it.
func TestEnsureOnNetworkNoopWithoutNetwork(t *testing.T) {
	eng, logPath := stubNetworkHost(t, networkHost{networks: "podman\nkindred\n", attached: "podman \n"})

	var out bytes.Buffer
	if err := EnsureOnNetwork(&out, eng, "kind"); err != nil {
		t.Fatalf("EnsureOnNetwork: %v\n%s", err, out.String())
	}
	for _, c := range stubCalls(t, logPath) {
		if strings.HasPrefix(c, "network connect") {
			t.Errorf("the engine was asked to %q on a host without the network", c)
		}
	}
}

// Two runs can both find the cache off the network and both attach it; the
// engine refuses the second, and the cache is where it should be.
func TestEnsureOnNetworkAlreadyConnected(t *testing.T) {
	eng, _ := stubNetworkHost(t, networkHost{networks: "kind\n", attached: "podman \n", connect: "raced"})

	var out bytes.Buffer
	if err := EnsureOnNetwork(&out, eng, "kind"); err != nil {
		t.Errorf("EnsureOnNetwork when another run attached the cache = %v, want nil\n%s", err, out.String())
	}
}

// A concurrent run re-creating the cache removes it for a moment, and creates
// it on the network itself; finding no cache to attach is not a failure.
func TestEnsureOnNetworkNoopWithoutCache(t *testing.T) {
	eng, logPath := stubNetworkHost(t, networkHost{networks: "kind\n", noCache: true})

	var out bytes.Buffer
	if err := EnsureOnNetwork(&out, eng, "kind"); err != nil {
		t.Errorf("EnsureOnNetwork with no cache container = %v, want nil\n%s", err, out.String())
	}
	if slices.Contains(stubCalls(t, logPath), connectKind) {
		t.Error("asked the engine to attach a cache container that is not there")
	}
}

// An engine that cannot say where the cache is, or that will not attach it,
// is an error, not a cache taken to be fine.
func TestEnsureOnNetworkFails(t *testing.T) {
	tests := []struct {
		name        string
		host        networkHost
		wantConnect bool
	}{
		{name: "engine unreachable", host: networkHost{networks: "kind\n", unreachable: true}},
		{name: "networks unlisted", host: networkHost{attached: "podman \n", lsFails: true}},
		{name: "connect refused", host: networkHost{networks: "kind\n", attached: "podman \n", connect: "refused"}, wantConnect: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eng, logPath := stubNetworkHost(t, tt.host)

			if err := EnsureOnNetwork(io.Discard, eng, "kind"); err == nil {
				t.Error("EnsureOnNetwork = nil, want an error")
			}
			if connected := slices.Contains(stubCalls(t, logPath), connectKind); connected != tt.wantConnect {
				t.Errorf("asked the engine to attach the cache = %v, want %v", connected, tt.wantConnect)
			}
		})
	}
}

// Both engines render inspect's format against their own description of the
// container, in which NetworkSettings.Networks maps each attached network's
// name to its settings. No stub executes the format, so a mistake in it would
// read as a cache on no network, on every host.
func TestNetworksFormat(t *testing.T) {
	tmpl, err := template.New("").Parse(networksFormat)
	if err != nil {
		t.Fatalf("parse %q: %v", networksFormat, err)
	}
	container := map[string]any{"NetworkSettings": map[string]any{"Networks": map[string]any{
		"podman": map[string]any{"IPAddress": "10.88.0.2"},
		"kind":   map[string]any{"IPAddress": "10.89.0.7"},
	}}}
	var b strings.Builder
	if err := tmpl.Execute(&b, container); err != nil {
		t.Fatalf("execute %q: %v", networksFormat, err)
	}
	if got := strings.Fields(b.String()); !slices.Equal(got, []string{"kind", "podman"}) {
		t.Errorf("format rendered %q, want the networks kind and podman", b.String())
	}
}
