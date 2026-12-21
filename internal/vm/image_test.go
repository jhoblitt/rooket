package vm

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fileServer answers each URL path with its handler, and any other with 404,
// counting the requests for every path.
type fileServer struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func newFileServer(t *testing.T, handlers map[string]http.HandlerFunc) *fileServer {
	t.Helper()
	s := &fileServer{hits: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits[r.URL.Path]++
		s.mu.Unlock()
		h, ok := handlers[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	// Closing the connections first ends any handler still stalling on one,
	// which Close would otherwise wait for.
	t.Cleanup(func() {
		s.CloseClientConnections()
		s.Close()
	})
	return s
}

func (s *fileServer) requests(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func (s *fileServer) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.hits {
		n += c
	}
	return n
}

func serve(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.Write(body) }
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func pinOf(body []byte, urls ...string) Pin {
	return Pin{URLs: urls, SHA256: sha256Hex(body)}
}

// entryFor is where Fetch keeps the file pinned to body under name.
func entryFor(dir, name string, body []byte) string {
	return filepath.Join(dir, name+"-"+sha256Hex(body)[:12])
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func assertContent(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s holds %q, want %q", path, got, want)
	}
}

// shorten sets the limit *d to to for the rest of the test.
func shorten(t *testing.T, d *time.Duration, to time.Duration) {
	t.Helper()
	prev := *d
	*d = to
	t.Cleanup(func() { *d = prev })
}

// fetchWithin is Fetch, failing the test if it has not returned in 10 s.
func fetchWithin(t *testing.T, dir string, p Pin) (string, error) {
	t.Helper()
	type result struct {
		path string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		path, err := Fetch(io.Discard, dir, p, "kind")
		done <- result{path, err}
	}()
	select {
	case r := <-done:
		return r.path, r.err
	case <-time.After(10 * time.Second):
		t.Fatal("Fetch is still waiting on a server that has stopped sending")
		return "", nil
	}
}

// stallHalfway sends the first half of body and then nothing, keeping the
// connection open until the client lets go of it.
func stallHalfway(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Write(body[:len(body)/2])
		http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}
}

func TestCacheDirIsUnderTheUserCache(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)

	dir, err := CacheDir()
	if err != nil {
		t.Fatalf("CacheDir: %v", err)
	}
	if want := filepath.Join(cache, "rooket", "vm"); dir != want {
		t.Errorf("CacheDir = %s, want %s", dir, want)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Errorf("CacheDir did not create %s: %v", dir, err)
	}
}

func TestFetchDownloadsVerifiesAndNames(t *testing.T) {
	body := []byte("a kind binary")
	srv := newFileServer(t, map[string]http.HandlerFunc{"/kind": serve(body)})
	dir := t.TempDir()
	url := srv.URL + "/kind"
	var out bytes.Buffer

	path, err := Fetch(&out, dir, pinOf(body, url), "kind")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if want := entryFor(dir, "kind", body); path != want {
		t.Errorf("Fetch = %s, want %s", path, want)
	}
	assertContent(t, path, body)
	if lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n"); len(lines) != 1 || !strings.Contains(lines[0], url) {
		t.Errorf("Fetch wrote %q, want one line naming %s", out.String(), url)
	}
	if names := dirNames(t, dir); !slices.Equal(names, []string{filepath.Base(path)}) {
		t.Errorf("the cache holds %q, want only the download", names)
	}
}

func TestFetchReusesWithoutNetwork(t *testing.T) {
	body := []byte("a kind binary")
	srv := newFileServer(t, map[string]http.HandlerFunc{"/kind": serve(body)})
	dir := t.TempDir()
	p := pinOf(body, srv.URL+"/kind")

	first, err := Fetch(io.Discard, dir, p, "kind")
	if err != nil {
		t.Fatalf("first Fetch: %v", err)
	}
	var out bytes.Buffer
	second, err := Fetch(&out, dir, p, "kind")
	if err != nil {
		t.Fatalf("second Fetch: %v", err)
	}
	if second != first {
		t.Errorf("second Fetch = %s, want %s", second, first)
	}
	if n := srv.total(); n != 1 {
		t.Errorf("the server answered %d requests, want 1: the second Fetch must not touch the network", n)
	}
	if out.Len() != 0 {
		t.Errorf("a cache hit wrote %q, want nothing", out.String())
	}
}

// A cache hit is checked against its pin, which costs a read: Fetch runs only
// when an image is to be built. One that fails, as a file cut short by a
// power loss would, is reported, naming it, and left as it is.
func TestFetchRefusesACorruptCacheEntry(t *testing.T) {
	body := []byte("a kind binary")
	srv := newFileServer(t, map[string]http.HandlerFunc{"/kind": serve(body)})
	dir := t.TempDir()
	path := entryFor(dir, "kind", body)
	short := body[:5]
	if err := os.WriteFile(path, short, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := Fetch(io.Discard, dir, pinOf(body, srv.URL+"/kind"), "kind")
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("Fetch over a corrupt cache entry = %v, want an error naming %s as corrupt", err, path)
	}
	assertContent(t, path, short)
	if n := srv.total(); n != 0 {
		t.Errorf("the server answered %d requests, want none: a corrupt entry is not replaced", n)
	}
}

func TestFetchChecksumMismatchLeavesNothing(t *testing.T) {
	want := []byte("the real kind")
	srv := newFileServer(t, map[string]http.HandlerFunc{
		"/tampered": serve([]byte("not kind")),
		"/good":     serve(want),
	})
	dir := t.TempDir()
	bad := srv.URL + "/tampered"

	_, err := Fetch(io.Discard, dir, pinOf(want, bad, srv.URL+"/good"), "kind")
	if err == nil || !strings.Contains(err.Error(), bad) {
		t.Fatalf("Fetch error = %v, want one naming %s", err, bad)
	}
	if n := srv.requests("/good"); n != 0 {
		t.Errorf("a checksum mismatch went on to the next URL (%d requests): a wrong file from the publisher is not a network problem", n)
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Errorf("the cache holds %q after a mismatch, want nothing", names)
	}
}

func TestFetchFallsBackToSecondURL(t *testing.T) {
	body := []byte("a kind binary")
	srv := newFileServer(t, map[string]http.HandlerFunc{"/kind": serve(body)})
	dir := t.TempDir()

	path, err := Fetch(io.Discard, dir, pinOf(body, srv.URL+"/gone", srv.URL+"/kind"), "kind")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	assertContent(t, path, body)
	if n := srv.requests("/gone"); n != 1 {
		t.Errorf("the first URL was asked %d times, want 1", n)
	}
}

// cutOff declares a body it never finishes sending.
func cutOff(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Length", "1000")
	w.Write([]byte("the first few bytes"))
}

func TestFetchFailedDownloadLeavesNothing(t *testing.T) {
	body := []byte("a kind binary")
	srv := newFileServer(t, map[string]http.HandlerFunc{"/cut": cutOff, "/kind": serve(body)})

	t.Run("a download cut off, then the next URL", func(t *testing.T) {
		dir := t.TempDir()
		path, err := Fetch(io.Discard, dir, pinOf(body, srv.URL+"/cut", srv.URL+"/kind"), "kind")
		if err != nil {
			t.Fatalf("Fetch: %v", err)
		}
		if names := dirNames(t, dir); !slices.Equal(names, []string{filepath.Base(path)}) {
			t.Errorf("the cache holds %q, want only the whole download", names)
		}
	})

	t.Run("every URL fails", func(t *testing.T) {
		dir := t.TempDir()
		urls := []string{srv.URL + "/cut", srv.URL + "/gone"}
		_, err := Fetch(io.Discard, dir, pinOf(body, urls...), "kind")
		if err == nil {
			t.Fatal("Fetch succeeded with no URL serving the file")
		}
		for _, u := range urls {
			if !strings.Contains(err.Error(), u) {
				t.Errorf("Fetch error %q does not name %s", err, u)
			}
		}
		if names := dirNames(t, dir); len(names) != 0 {
			t.Errorf("the cache holds %q, want nothing", names)
		}
	})
}

func TestFetchNeverOverwrites(t *testing.T) {
	body := []byte("a kind binary")
	dir := t.TempDir()
	path := entryFor(dir, "kind", body)
	byHand := []byte("made by hand")
	// The file appears at the entry's name while the download is in flight,
	// as it would from a rooket that did not take the cache lock.
	srv := newFileServer(t, map[string]http.HandlerFunc{"/kind": func(w http.ResponseWriter, r *http.Request) {
		if err := os.WriteFile(path, byHand, 0o644); err != nil {
			t.Error(err)
		}
		w.Write(body)
	}})

	got, err := Fetch(io.Discard, dir, pinOf(body, srv.URL+"/kind"), "kind")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if got != path {
		t.Errorf("Fetch = %s, want %s", got, path)
	}
	assertContent(t, path, byHand)
	if names := dirNames(t, dir); !slices.Equal(names, []string{filepath.Base(path)}) {
		t.Errorf("the cache holds %q, want only the file that was there first", names)
	}
}

func TestFetchGivesUpOnASilentServer(t *testing.T) {
	shorten(t, &responseHeaderTimeout, 100*time.Millisecond)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		var held []net.Conn
		defer func() {
			for _, c := range held {
				c.Close()
			}
		}()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held = append(held, c)
		}
	}()
	body := []byte("a kind binary")
	srv := newFileServer(t, map[string]http.HandlerFunc{"/kind": serve(body)})
	p := pinOf(body, "http://"+ln.Addr().String()+"/kind", srv.URL+"/kind")

	if _, err := fetchWithin(t, t.TempDir(), p); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
}

func TestFetchGivesUpOnAStalledBody(t *testing.T) {
	shorten(t, &bodyIdleTimeout, 100*time.Millisecond)
	body := []byte("a kind binary, sent in two halves")
	srv := newFileServer(t, map[string]http.HandlerFunc{"/stalls": stallHalfway(body), "/kind": serve(body)})
	dir := t.TempDir()

	path, err := fetchWithin(t, dir, pinOf(body, srv.URL+"/stalls", srv.URL+"/kind"))
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if n := srv.requests("/stalls"); n != 1 {
		t.Fatalf("the stalling URL was asked %d times, want 1", n)
	}
	assertContent(t, path, body)
	if names := dirNames(t, dir); !slices.Equal(names, []string{filepath.Base(path)}) {
		t.Errorf("the cache holds %q, want only the whole download", names)
	}
}

func TestFetchAllowsASlowBodyThatKeepsComing(t *testing.T) {
	shorten(t, &bodyIdleTimeout, 200*time.Millisecond)
	body := bytes.Repeat([]byte("k"), 20)
	// Twice the idle limit in all, but never more than a tenth of it between
	// bytes.
	srv := newFileServer(t, map[string]http.HandlerFunc{"/kind": func(w http.ResponseWriter, _ *http.Request) {
		for i := range body {
			w.Write(body[i : i+1])
			http.NewResponseController(w).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}})

	path, err := fetchWithin(t, t.TempDir(), pinOf(body, srv.URL+"/kind"))
	if err != nil {
		t.Fatalf("Fetch gave up on a download that was still arriving: %v", err)
	}
	assertContent(t, path, body)
}

// fetchHelperEnv makes a re-exec of this test binary act as a rooket killed
// mid-download: it fetches interruptedBody from fetchHelperURLEnv into the
// cache dir the variable names.
const (
	fetchHelperEnv    = "ROOKET_TEST_FETCH_HELPER"
	fetchHelperURLEnv = "ROOKET_TEST_FETCH_URL"
)

var interruptedBody = bytes.Repeat([]byte("stock image "), 1000)

func TestFetchRemovesAnInterruptedDownload(t *testing.T) {
	if dir := os.Getenv(fetchHelperEnv); dir != "" {
		_, err := Fetch(io.Discard, dir, pinOf(interruptedBody, os.Getenv(fetchHelperURLEnv)), "stock")
		fmt.Printf("Fetch returned: %v\n", err)
		os.Exit(1)
	}

	srv := newFileServer(t, map[string]http.HandlerFunc{
		"/stalls": stallHalfway(interruptedBody),
		"/whole":  serve(interruptedBody),
	})
	dir := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestFetchRemovesAnInterruptedDownload$")
	child.Env = append(os.Environ(), fetchHelperEnv+"="+dir, fetchHelperURLEnv+"="+srv.URL+"/stalls")
	var childOut bytes.Buffer
	child.Stdout = &childOut
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	// The download is under way once something in the cache has bytes in it.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if hasBytes(t, dir) {
			break
		}
		if time.Now().After(deadline) {
			child.Process.Kill()
			child.Wait()
			t.Fatalf("the helper's download never wrote anything to the cache: %s", childOut.String())
		}
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	child.Wait()
	if len(dirNames(t, dir)) == 0 {
		t.Fatal("the killed download left nothing behind, so this test proves nothing")
	}

	path, err := Fetch(io.Discard, dir, pinOf(interruptedBody, srv.URL+"/whole"), "stock")
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if names := dirNames(t, dir); !slices.Equal(names, []string{filepath.Base(path)}) {
		t.Errorf("the cache holds %q, want only the whole download", names)
	}
}

func hasBytes(t *testing.T, dir string) bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Size() > 0 {
			return true
		}
	}
	return false
}

// lockCacheHelperEnv makes a re-exec of this test binary act as a second
// rooket taking the lock on the cache dir the variable names.
const lockCacheHelperEnv = "ROOKET_TEST_LOCK_CACHE_HELPER"

func TestLockCacheSerialises(t *testing.T) {
	if dir := os.Getenv(lockCacheHelperEnv); dir != "" {
		release, err := LockCache(os.Stdout, dir)
		if err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}
		fmt.Println("locked")
		release()
		return
	}

	dir := t.TempDir()
	var out bytes.Buffer
	held, err := LockCache(&out, dir)
	if err != nil {
		t.Fatalf("LockCache: %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("LockCache wrote %q with nobody else holding the lock, want nothing", out.String())
	}
	release := sync.OnceFunc(held)
	child := exec.Command(os.Args[0], "-test.run=^TestLockCacheSerialises$")
	child.Env = append(os.Environ(), lockCacheHelperEnv+"="+dir)
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	// Buffered so the reader can finish after the test stops listening.
	lines := make(chan string, 8)
	go func() {
		s := bufio.NewScanner(stdout)
		for s.Scan() {
			lines <- s.Text()
		}
		close(lines)
	}()
	// The child waits for the lock for ever, so it is let go before the test
	// waits for the child.
	defer child.Wait()
	defer release()

	holder := fmt.Sprintf("(pid %d: ", os.Getpid())
	select {
	case l := <-lines:
		if !strings.Contains(l, "waiting for another rooket") || !strings.Contains(l, holder) {
			t.Fatalf("the second locker said %q, want that it is waiting for %s...)", l, holder)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the second locker said nothing while the first held the lock")
	}
	select {
	case l := <-lines:
		t.Fatalf("the second locker also said %q while the first still held the lock, want one line only", l)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	select {
	case l := <-lines:
		if l != "locked" {
			t.Fatalf("the second locker said %q, want locked", l)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the second locker did not get the lock after the first released it")
	}
}

type tarFile struct {
	name string
	body []byte
}

func tarball(t *testing.T, files ...tarFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// pinTools points the tool pins at the given ones for the rest of the test.
func pinTools(t *testing.T, kind, kubectl, helm Pin) {
	t.Helper()
	prevKind, prevKubectl, prevHelm := KindTool, KubectlTool, HelmTool
	KindTool, KubectlTool, HelmTool = kind, kubectl, helm
	t.Cleanup(func() { KindTool, KubectlTool, HelmTool = prevKind, prevKubectl, prevHelm })
}

// toolBodies is what each tool's download holds, helm's being the binary
// inside the tarball.
var toolBodies = map[string][]byte{
	"kind":    []byte("a kind binary"),
	"kubectl": []byte("a kubectl binary"),
	"helm":    []byte("a helm binary"),
}

// serveTools serves the three tools, helm in a tarball laid out as helm's
// releases are, and pins them to the server.
func serveTools(t *testing.T) *fileServer {
	t.Helper()
	tgz := tarball(t,
		tarFile{"linux-amd64/LICENSE", []byte("a license")},
		tarFile{"linux-amd64/helm", toolBodies["helm"]},
		tarFile{"linux-amd64/README.md", []byte("a readme")},
	)
	srv := newFileServer(t, map[string]http.HandlerFunc{
		"/kind":        serve(toolBodies["kind"]),
		"/kubectl":     serve(toolBodies["kubectl"]),
		"/helm.tar.gz": serve(tgz),
	})
	pinTools(t,
		pinOf(toolBodies["kind"], srv.URL+"/kind"),
		pinOf(toolBodies["kubectl"], srv.URL+"/kubectl"),
		pinOf(tgz, srv.URL+"/helm.tar.gz"))
	return srv
}

func TestToolsExtractsHelmFromTarball(t *testing.T) {
	serveTools(t)
	dir := t.TempDir()
	// The modes must not depend on the umask Tools runs under.
	umask := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(umask) })

	tools, err := Tools(io.Discard, dir)
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	info, err := os.Stat(tools)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(tools) != dir || info.Mode() != fs.ModeDir|0o755 {
		t.Errorf("Tools = %s with mode %v, want a directory in %s with mode drwxr-xr-x", tools, info.Mode(), dir)
	}
	if names := dirNames(t, tools); !slices.Equal(names, []string{"helm", "kind", "kubectl"}) {
		t.Errorf("Tools gave %q, want helm, kind and kubectl", names)
	}
	for name, want := range toolBodies {
		path := filepath.Join(tools, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != 0o755 {
			t.Errorf("%s has mode %v, want -rwxr-xr-x", path, info.Mode())
		}
		assertContent(t, path, want)
	}
}

func TestToolsReusesUntilAPinChanges(t *testing.T) {
	srv := serveTools(t)
	dir := t.TempDir()
	first, err := Tools(io.Discard, dir)
	if err != nil {
		t.Fatalf("first Tools: %v", err)
	}

	before := srv.total()
	again, err := Tools(io.Discard, dir)
	if err != nil {
		t.Fatalf("second Tools: %v", err)
	}
	if again != first {
		t.Errorf("second Tools = %s, want %s", again, first)
	}
	if n := srv.total() - before; n != 0 {
		t.Errorf("the second Tools made %d requests, want none", n)
	}

	newer := []byte("a newer kubectl binary")
	other := newFileServer(t, map[string]http.HandlerFunc{"/kubectl": serve(newer)})
	KubectlTool = pinOf(newer, other.URL+"/kubectl")
	moved, err := Tools(io.Discard, dir)
	if err != nil {
		t.Fatalf("Tools after a new kubectl pin: %v", err)
	}
	if moved == first {
		t.Fatalf("a new kubectl pin reused %s", first)
	}
	assertContent(t, filepath.Join(moved, "kubectl"), newer)
	assertContent(t, filepath.Join(first, "kubectl"), toolBodies["kubectl"])
}

func TestToolsRefusesATarballWithoutHelm(t *testing.T) {
	serveTools(t)
	tgz := tarball(t, tarFile{"linux-amd64/README.md", []byte("a readme")})
	srv := newFileServer(t, map[string]http.HandlerFunc{"/helm.tar.gz": serve(tgz)})
	HelmTool = pinOf(tgz, srv.URL+"/helm.tar.gz")
	dir := t.TempDir()

	if _, err := Tools(io.Discard, dir); err == nil {
		t.Fatal("Tools succeeded with no helm in the tarball")
	}
	for _, n := range dirNames(t, dir) {
		if strings.Contains(n, "tools") {
			t.Errorf("the cache holds %s after a failed Tools, want no tools directory", n)
		}
	}
}

// Read from a disk qemu-img made, where there is one, to hold the header's
// layout to the real thing.
func TestDiskSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "d.qcow2")
	if err := os.WriteFile(path, make([]byte, 64), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DiskSize(path); err == nil || !strings.Contains(err.Error(), "not a qcow2 image") {
		t.Errorf("DiskSize of another file = %v", err)
	}
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("no qemu-img")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := CreateDisk(io.Discard, path, 40); err != nil {
		t.Fatal(err)
	}
	if size, err := DiskSize(path); err != nil || size != 40<<30 {
		t.Errorf("DiskSize = %d, %v; want 40 GiB", size, err)
	}
}

// stubQemuImg makes the only thing on PATH a qemu-img that appends its
// arguments to the returned log, one call per line, and then runs body.
func stubQemuImg(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "calls")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\n%s\n", logPath, body)
	if err := os.WriteFile(filepath.Join(dir, "qemu-img"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return logPath
}

// qemuImgCalls is the stub's call log, nil when it never ran.
func qemuImgCalls(t *testing.T, logPath string) []string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestCreateOverlayAndDiskArguments(t *testing.T) {
	logPath := stubQemuImg(t, "")
	dir := t.TempDir()
	overlay, disk := filepath.Join(dir, "root.qcow2"), filepath.Join(dir, "data.qcow2")

	if err := CreateOverlay(io.Discard, "/cache/prepared.qcow2", overlay); err != nil {
		t.Fatalf("CreateOverlay: %v", err)
	}
	if err := CreateDisk(io.Discard, disk, 40); err != nil {
		t.Fatalf("CreateDisk: %v", err)
	}
	want := []string{
		"create -f qcow2 -b /cache/prepared.qcow2 -F qcow2 " + overlay,
		"create -f qcow2 " + disk + " 40G",
	}
	if calls := qemuImgCalls(t, logPath); !slices.Equal(calls, want) {
		t.Errorf("qemu-img calls = %q, want %q", calls, want)
	}
}

func TestCreateKeepsDisksPrivate(t *testing.T) {
	stubQemuImg(t, "")
	umask := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(umask) })
	dir := t.TempDir()
	overlay, disk := filepath.Join(dir, "root.qcow2"), filepath.Join(dir, "data.qcow2")

	if err := CreateOverlay(io.Discard, "/cache/prepared.qcow2", overlay); err != nil {
		t.Fatalf("CreateOverlay: %v", err)
	}
	if err := CreateDisk(io.Discard, disk, 40); err != nil {
		t.Fatalf("CreateDisk: %v", err)
	}
	for _, path := range []string{overlay, disk} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != 0o600 {
			t.Errorf("%s has mode %v, want -rw-------", path, info.Mode())
		}
	}
}

func TestCreateRefusesExistingFile(t *testing.T) {
	logPath := stubQemuImg(t, "")
	path := filepath.Join(t.TempDir(), "disk.qcow2")
	existing := []byte("a cluster's disk")
	if err := os.WriteFile(path, existing, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := CreateOverlay(io.Discard, "/cache/prepared.qcow2", path); err == nil {
		t.Error("CreateOverlay replaced an existing file")
	}
	if err := CreateDisk(io.Discard, path, 40); err == nil {
		t.Error("CreateDisk replaced an existing file")
	}
	assertContent(t, path, existing)
	if calls := qemuImgCalls(t, logPath); calls != nil {
		t.Errorf("qemu-img ran: %q", calls)
	}
}

func TestCreateOverlayRefusesRelativeBacking(t *testing.T) {
	logPath := stubQemuImg(t, "")
	path := filepath.Join(t.TempDir(), "root.qcow2")

	if err := CreateOverlay(io.Discard, "prepared.qcow2", path); err == nil {
		t.Fatal("CreateOverlay accepted a relative backing path")
	}
	if calls := qemuImgCalls(t, logPath); calls != nil {
		t.Errorf("qemu-img ran: %q", calls)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("a refused overlay left %s behind: %v", path, err)
	}
}

func TestCreateFailureLeavesNothing(t *testing.T) {
	stubQemuImg(t, "exit 1")
	path := filepath.Join(t.TempDir(), "data.qcow2")

	if err := CreateDisk(io.Discard, path, 40); err == nil {
		t.Fatal("CreateDisk succeeded with qemu-img failing")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("a failed CreateDisk left %s behind, which the next attempt would refuse: %v", path, err)
	}
}
