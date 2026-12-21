package vm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jhoblitt/rooket/internal/run"
)

// assets are the recipe the build runs in the guest and the files it
// installs from beside it.
//
//go:embed assets
var assets embed.FS

const (
	// guestBakeDir is where the build copies the tools and the assets in the
	// guest. The recipe installs from it under this name, and removes it.
	guestBakeDir = "/root/rooket-bake"
	// bakePrefix begins BakeCluster's names. The build's files in the cache
	// carry it after a dot, which keeps them apart from the cache's entries:
	// nothing named like a finished image is ever one in progress.
	bakePrefix = "bake-"
	// stockName is the stock image's name in the cache.
	stockName = "stock"
	// A prepared image in the cache is named
	// <preparedPrefix><stock sum>-<RecipeVersion><preparedExt>.
	preparedPrefix = "prepared-"
	preparedExt    = ".qcow2"

	bakeVCPUs     = 4
	bakeMemoryMiB = 4096
	// bakeDialLimit is how long the build waits for its guest to answer SSH.
	bakeDialLimit = 120 * time.Second
	// recipeLimit bounds the recipe, which installs packages from the
	// network.
	recipeLimit = 10 * time.Minute
	// shutdownPoll is how often the build looks for its guest to have powered
	// off.
	shutdownPoll = 500 * time.Millisecond
	// stderrKept is how much of the end of the recipe's stderr a failure
	// carries.
	stderrKept = 4 << 10
	// consoleKept is how many lines from the end of its console log a guest
	// that never answered reports.
	consoleKept = 20
)

// shutdownLimit is how long the build waits for its guest to power off before
// forcing it off. Tests shorten it.
var shutdownLimit = 60 * time.Second

// guestTools are the files in Tools' directory, all copied into the guest.
var guestTools = []string{"kind", "kubectl", "helm"}

type asset struct {
	name    string
	content []byte
}

// embeddedAssets returns the assets in name order.
func embeddedAssets() []asset {
	entries, err := assets.ReadDir("assets")
	if err != nil {
		panic(err) // compiled in, so readable
	}
	all := make([]asset, 0, len(entries))
	for _, e := range entries {
		b, err := assets.ReadFile("assets/" + e.Name())
		if err != nil {
			panic(err)
		}
		all = append(all, asset{e.Name(), b})
	}
	return all
}

// RecipeVersion identifies the embedded recipe and guard; it changes when any
// of them does. It also changes with the pins of the tools the image holds.
func RecipeVersion() string {
	h := sha256.New()
	for _, a := range embeddedAssets() {
		// The length keeps each file's bytes its own: no move of bytes from
		// one file to the next gives the same hash.
		fmt.Fprintf(h, "%s\x00%d\x00", a.name, len(a.content))
		h.Write(a.content)
	}
	for _, p := range []Pin{KindTool, KubectlTool, HelmTool} {
		fmt.Fprintf(h, "%s\x00", p.SHA256)
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// BakeCluster is the cluster name of the throwaway domain this process builds
// the prepared image in, for a caller to record before Prepared defines it.
func BakeCluster() string { return bakePrefix + strconv.Itoa(os.Getpid()) }

// IsBakeCluster reports whether name is of the form BakeCluster gives a
// build's throwaway domain, whichever process's.
func IsBakeCluster(name string) bool {
	pid, ok := strings.CutPrefix(name, bakePrefix)
	if !ok || pid == "" {
		return false
	}
	for _, c := range pid {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Prepared returns the prepared image for this host, building it if absent.
// sshPort is a free loopback port the build may use. The caller holds LockCache.
//
// The image is <cacheDir>/prepared-<first 12 of the stock image's
// SHA-256>-<RecipeVersion>.qcow2. A build boots a VM, named for BakeCluster,
// from an overlay on the stock image, runs the recipe in it over SSH, and
// shuts it down; the overlay becomes the image. A build that fails, including
// by ctx ending, leaves no domain and nothing in the cache beyond what Fetch
// and Tools keep, and one that was killed leaves files the next build removes
// first. Nothing has the image's name until the recipe has finished.
func Prepared(ctx context.Context, w io.Writer, cacheDir string, sshPort int) (path string, err error) {
	if path, err = PreparedPath(cacheDir); err != nil {
		return "", err
	}
	if sshPort < 1 || sshPort > 65535 {
		return "", fmt.Errorf("building the prepared image needs a port for SSH, and was given %d", sshPort)
	}
	cacheDir = filepath.Dir(path)
	if ok, err := exists(path); err != nil {
		return "", err
	} else if ok {
		return path, nil
	}

	if err := removeBuildFiles(cacheDir); err != nil {
		return "", err
	}
	run.Fprintf(w, "==> building the prepared guest image %s: about half a minute, or several minutes when the stock image must be downloaded first\n", filepath.Base(path))
	stock, err := Fetch(w, cacheDir, StockImage, stockName)
	if err != nil {
		return "", fmt.Errorf("building the prepared guest image: %w", err)
	}
	tools, err := Tools(w, cacheDir)
	if err != nil {
		return "", fmt.Errorf("building the prepared guest image: %w", err)
	}
	if err := bake(ctx, w, stock, tools, path, sshPort); err != nil {
		return "", fmt.Errorf("building the prepared guest image: %w", err)
	}
	return path, nil
}

// PreparedPath returns the absolute path of the prepared image Prepared
// returns for cacheDir, whether or not it has been built.
func PreparedPath(cacheDir string) (string, error) {
	if err := checkStockPin(); err != nil {
		return "", err
	}
	dir, err := filepath.Abs(cacheDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, preparedPrefix+StockImage.SHA256[:12]+"-"+RecipeVersion()+preparedExt), nil
}

// StockImageName returns the name in the image cache of the stock image
// StockImage pins, which Prepared fetches, whether or not it has been.
func StockImageName() (string, error) {
	if err := checkStockPin(); err != nil {
		return "", err
	}
	return cacheEntry(stockName, StockImage.SHA256[:12]), nil
}

func checkStockPin() error {
	if !sha256RE.MatchString(StockImage.SHA256) {
		return fmt.Errorf("the stock image's pin needs a lowercase hex SHA-256, and has %q", StockImage.SHA256)
	}
	return nil
}

// CachedImage is an image in the image cache, as its name describes it.
type CachedImage struct {
	// Prepared says it is a prepared image; otherwise it is a stock image.
	Prepared bool
	// Stock names the stock image: this one, or the one a prepared image
	// overlays. It is empty for a prepared image whose name does not say.
	Stock string
}

// sum12RE matches the 12 hex digits of a checksum that name the cache's
// entries.
var sum12RE = regexp.MustCompile(`^[0-9a-f]{12}$`)

// ParseImage reads the name of an entry in the image cache as a prepared
// image, with the stock image it overlays, or as a stock image. ok is false
// for every other entry: the cache's lock, a build's temporary files, the
// tools and their downloads.
func ParseImage(name string) (img CachedImage, ok bool) {
	if rest, ok := strings.CutPrefix(name, preparedPrefix); ok {
		img := CachedImage{Prepared: true}
		if rest, ok := strings.CutSuffix(rest, preparedExt); ok {
			if sum, recipe, ok := strings.Cut(rest, "-"); ok && sum12RE.MatchString(sum) && sum12RE.MatchString(recipe) {
				img.Stock = cacheEntry(stockName, sum)
			}
		}
		return img, true
	}
	if sum, ok := strings.CutPrefix(name, cacheEntry(stockName, "")); ok && sum12RE.MatchString(sum) {
		return CachedImage{Stock: name}, true
	}
	return CachedImage{}, false
}

// removeBuildFiles deletes what killed builds left in the cache in dir. Under
// the cache lock no build is in progress.
func removeBuildFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "."+bakePrefix) {
			if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// bake builds the image at path, in the cache beside stock, in a VM booted
// from an overlay on stock.
func bake(ctx context.Context, w io.Writer, stock, tools, path string, sshPort int) (err error) {
	cluster := BakeCluster()
	files := filepath.Join(filepath.Dir(path), "."+cluster)
	overlay, keyPath, knownHost, console := files+".qcow2", files+".key", files+".known_host", files+".console.log"
	// An interrupt ends the build rather than the process, which would leave
	// the VM running under a name no cluster has. A second one ends the process.
	ends := []os.Signal{os.Interrupt, syscall.SIGTERM}
	// A closed terminal ends the build too, but not one run under nohup.
	if !signal.Ignored(syscall.SIGHUP) {
		ends = append(ends, syscall.SIGHUP)
	}
	ctx, stop := signal.NotifyContext(ctx, ends...)
	defer stop()
	context.AfterFunc(ctx, stop)
	defined := false
	defer func() {
		// Destroy and Undefine take no context, so they run whether or not
		// ctx has ended.
		if err != nil && defined {
			err = errors.Join(err, Destroy(w, cluster), Undefine(w, cluster))
		}
		for _, f := range []string{overlay, keyPath, knownHost, console} {
			os.Remove(f)
		}
	}()

	// Fetching takes no context and may have taken minutes.
	if err := ctx.Err(); err != nil {
		return err
	}
	run.Fprintf(w, "==> booting %s from the stock image to build it in\n", DomainName(cluster))
	if err := CreateOverlay(w, stock, overlay); err != nil {
		return err
	}
	authorizedKey, err := NewKey(keyPath)
	if err != nil {
		return err
	}
	xml, err := DomainXML(Domain{
		Cluster:       cluster,
		MemoryMiB:     bakeMemoryMiB,
		VCPUs:         bakeVCPUs,
		RootDisk:      overlay,
		ConsoleLog:    console,
		AuthorizedKey: authorizedKey,
		Ports:         Ports{SSH: sshPort},
	})
	if err != nil {
		return err
	}
	if err := Define(w, xml); err != nil {
		return err
	}
	defined = true
	if err := Start(w, cluster); err != nil {
		return err
	}

	dialCtx, cancel := context.WithTimeout(ctx, bakeDialLimit)
	c, err := Dial(dialCtx, net.JoinHostPort("127.0.0.1", strconv.Itoa(sshPort)), keyPath, knownHost, console)
	cancel()
	if err != nil {
		return withConsole(err, console)
	}
	err = provision(ctx, w, c, tools)
	// Closed by the host before the guest's power-off can cut it.
	c.Close()
	if err != nil {
		return err
	}

	run.Fprintf(w, "==> shutting down the guest\n")
	if err := Shutdown(w, cluster); err != nil {
		return err
	}
	if err := awaitShutOff(ctx, w, cluster); err != nil {
		return err
	}
	if err := Undefine(w, cluster); err != nil {
		return err
	}
	defined = false
	// A link, where a rename would replace an image already at path, which
	// clusters' disks may be overlays on. One found there is used.
	if err := os.Link(overlay, path); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// provision copies the tools in tools and the assets into the guest and runs
// the recipe there.
func provision(ctx context.Context, w io.Writer, c *Client, tools string) error {
	if _, err := c.Output(ctx, "mkdir -p -m 0700 "+guestBakeDir); err != nil {
		return fmt.Errorf("making %s in the guest: %w", guestBakeDir, err)
	}
	for _, name := range guestTools {
		if err := putFile(ctx, c, filepath.Join(tools, name), guestBakeDir+"/"+name); err != nil {
			return err
		}
	}
	for _, a := range embeddedAssets() {
		if err := c.Put(ctx, bytes.NewReader(a.content), guestBakeDir+"/"+a.name, 0o644); err != nil {
			return err
		}
	}

	run.Fprintf(w, "==> running the recipe in the guest\n")
	recipeCtx, cancel := context.WithTimeout(ctx, recipeLimit)
	defer cancel()
	out := &syncWriter{w: w}
	stderr := &tail{max: stderrKept}
	err := c.Run(recipeCtx, "bash "+guestBakeDir+"/recipe.sh", out, io.MultiWriter(out, stderr))
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		err = fmt.Errorf("it did not finish within %v: %w", recipeLimit, err)
	}
	if msg := strings.TrimSpace(string(stderr.b)); msg != "" {
		return fmt.Errorf("the recipe failed: %w: %s", err, msg)
	}
	return fmt.Errorf("the recipe failed: %w", err)
}

func putFile(ctx context.Context, c *Client, src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return c.Put(ctx, f, dst, 0o755)
}

// awaitShutOff waits for the cluster's guest to power off, and forces it off
// once shutdownLimit has passed.
func awaitShutOff(ctx context.Context, w io.Writer, cluster string) error {
	limit := time.NewTimer(shutdownLimit)
	defer limit.Stop()
	for {
		// Not traced: a line per poll would bury the build's output.
		state, err := DomState(io.Discard, cluster)
		if err != nil {
			return err
		}
		if state == ShutOff {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for %s to power off: %w", DomainName(cluster), ctx.Err())
		case <-limit.C:
			run.Fprintf(w, "==> the guest did not power off within %v; forcing it off\n", shutdownLimit)
			return Destroy(w, cluster)
		case <-time.After(shutdownPoll):
		}
	}
}

// withConsole adds the end of the guest's console log to err, which is all
// that says why a guest never answered.
func withConsole(err error, console string) error {
	b, rerr := os.ReadFile(console)
	text := strings.TrimSpace(strings.ReplaceAll(string(b), "\r", ""))
	if rerr != nil || text == "" {
		return err
	}
	lines := strings.Split(text, "\n")
	lines = lines[max(0, len(lines)-consoleKept):]
	return fmt.Errorf("%w; the end of the guest's console log:\n%s", err, strings.Join(lines, "\n"))
}

// syncWriter serialises writes to w: the ssh package copies a command's stdout
// and stderr in goroutines of their own.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// tail keeps the last max bytes written to it.
type tail struct {
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.b = t.b[over:]
	}
	return len(p), nil
}
