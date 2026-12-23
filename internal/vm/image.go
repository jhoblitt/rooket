package vm

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/jhoblitt/rooket/internal/lockowner"
	"github.com/jhoblitt/rooket/internal/run"
)

// Pin is one pinned download.
type Pin struct {
	URLs   []string // tried in order
	SHA256 string
}

// The downloads a VM needs, for amd64, each checksum the publisher's own. They
// are variables so that tests can serve them locally.
var (
	// StockImage is the Fedora Cloud image the prepared image is built from.
	// dl.fedoraproject.org drops a release when its support ends; the archive
	// keeps it.
	StockImage = Pin{
		URLs: []string{
			"https://dl.fedoraproject.org/pub/fedora/linux/releases/45/Cloud/x86_64/images/Fedora-Cloud-Base-Generic-45-1.4.x86_64.qcow2",
			"https://archives.fedoraproject.org/pub/archive/fedora/linux/releases/45/Cloud/x86_64/images/Fedora-Cloud-Base-Generic-45-1.4.x86_64.qcow2",
		},
		SHA256: "50bdc5e70f6a24f540932d15411c1c6ae9fcfa40fb990d876d83c5cc823b2ad0",
	}
	KindTool = Pin{
		URLs:   []string{"https://github.com/kubernetes-sigs/kind/releases/download/v0.33.0/kind-linux-amd64"},
		SHA256: "aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d",
	}
	KubectlTool = Pin{
		URLs:   []string{"https://dl.k8s.io/release/v1.35.11/bin/linux/amd64/kubectl"},
		SHA256: "eeddea383a302f9a633a292af1d886054c7cf152fb407f827f12bfe286dc46d6",
	}
	// HelmTool is a tarball, its checksum the tarball's; Tools takes helm
	// out of it.
	HelmTool = Pin{
		URLs:   []string{"https://get.helm.sh/helm-v3.20.1-linux-amd64.tar.gz"},
		SHA256: "0165ee4a2db012cc657381001e593e981f42aa5707acdd50658326790c9d0dc3",
	}
)

// helmInTarball is where HelmTool's tarball keeps the helm binary.
const helmInTarball = "linux-amd64/helm"

// cacheLockName is the file in the cache whose flock LockCache takes. Its
// leading dot, like that of every temporary file here, keeps it apart from the
// cache's entries.
const cacheLockName = ".lock"

// responseHeaderTimeout bounds how long a download waits for the server to
// answer, and bodyIdleTimeout how long it waits for each next part of the
// body. Neither limits the whole transfer, since the stock image is over
// 500 MB. Tests shorten them.
var (
	responseHeaderTimeout = time.Minute
	bodyIdleTimeout       = time.Minute
)

// errStalled is the cause of a download cancelled for want of data.
var errStalled = errors.New("stalled")

var sha256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// errChecksum marks a download that arrived whole but is not the pinned file.
var errChecksum = errors.New("checksum mismatch")

// CacheDir returns the host-wide VM image cache, creating it.
func CacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate user cache directory: %w", err)
	}
	dir := filepath.Join(base, "rooket", "vm")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create the VM image cache %s: %w", dir, err)
	}
	return dir, nil
}

// LockCache takes the host-wide exclusive lock on the cache in dir, waiting
// for as long as another rooket holds it, and returns the function that
// releases it. Fetch, Tools, and CreateOverlay on a backing file in the cache
// expect their caller to hold it.
//
// The holder may be minutes into downloading the stock image, and a run that
// goes quiet that long reads as hung, so when the first try finds the lock
// held LockCache says once, on w, that it is waiting and for whom.
//
// A flock belongs to the open file, so a process that calls LockCache again
// while it holds the lock waits on itself forever. Nothing deletes the lock
// file, so every locker locks the same inode. The kernel drops the lock when
// its holder exits, however it exits.
func LockCache(w io.Writer, dir string) (func(), error) {
	path := filepath.Join(dir, cacheLockName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open the VM image cache lock: %w", err)
	}
	for waiting := false; ; waiting = true {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			lockowner.Write(f)
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("lock the VM image cache %s: %w", path, err)
		}
		if !waiting {
			run.Fprintf(w, "==> waiting for another rooket%s to finish with the VM image cache (lock %s)\n", lockowner.At(path), path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Fetch returns the file p pins, as <dir>/<name>-<first 12 of its checksum>,
// downloading it first when the cache lacks it. A download streams into a
// temporary file, verified as it goes, and takes its name only once whole,
// correct and on disk; one that fails leaves nothing. The URLs are tried in
// order, a failed request moving on to the next, but a checksum mismatch ends
// the fetch at once: a wrong file from the publisher is not a network problem.
// A file the cache has is checked against p too, and one that fails is
// reported as corrupt. Nothing in dir is ever replaced.
func Fetch(w io.Writer, dir string, p Pin, name string) (string, error) {
	if len(p.URLs) == 0 || !sha256RE.MatchString(p.SHA256) {
		return "", fmt.Errorf("the pin for %s needs a URL and a lowercase hex SHA-256, and has %q and %q", name, p.URLs, p.SHA256)
	}
	entry := cacheEntry(name, p.SHA256[:12])
	path := filepath.Join(dir, entry)
	if ok, err := exists(path); err != nil {
		return "", err
	} else if ok {
		if err := verify(path, p.SHA256); err != nil {
			return "", err
		}
		return path, nil
	}
	removeLeftovers(dir, entry)
	var errs []error
	for _, url := range p.URLs {
		err := download(w, url, p.SHA256, path)
		if err == nil {
			return path, nil
		}
		if errors.Is(err, errChecksum) {
			return "", err
		}
		errs = append(errs, err)
	}
	return "", fmt.Errorf("fetching %s: %w", name, errors.Join(errs...))
}

// verify checks that the file at path, in the cache, has the SHA-256 want.
func verify(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s is a corrupt cache entry: its SHA-256 is %s, not the pinned %s; remove it, and it is downloaded again", path, got, want)
	}
	return nil
}

// cacheEntry is Fetch's name for the file named name whose SHA-256 begins
// with sum, the first 12 hex digits of it.
func cacheEntry(name, sum string) string { return name + "-" + sum }

// download fetches url to path, keeping it only if its SHA-256 is want.
func download(w io.Writer, url, want, path string) error {
	run.Fprintf(w, "==> downloading %s\n", url)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = responseHeaderTimeout
	defer transport.CloseIdleConnections()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading %s: %s", url, resp.Status)
	}
	idle := time.AfterFunc(bodyIdleTimeout, func() { cancel(errStalled) })
	defer idle.Stop()
	if err := save(&idleReader{resp.Body, idle}, want, path); err != nil {
		if errors.Is(context.Cause(ctx), errStalled) {
			err = fmt.Errorf("nothing arrived for %s", bodyIdleTimeout)
		}
		return fmt.Errorf("downloading %s: %w", url, err)
	}
	return nil
}

// idleReader restarts idle, which ends the download, each time data arrives.
type idleReader struct {
	r    io.Reader
	idle *time.Timer
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.idle.Reset(bodyIdleTimeout)
	}
	return n, err
}

// save streams body into a temporary file beside path and, if its SHA-256 is
// want, links it in at path.
func save(body io.Reader, want, path string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.part")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), body)
	// Synced so that a power loss cannot leave a file cut short under the
	// name the cache trusts.
	if err == nil {
		err = tmp.Sync()
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%w: got SHA-256 %s, want %s", errChecksum, got, want)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	// A link, where a rename would replace a file already at path, which may
	// be the backing file of a cluster's disk. One found there is used.
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// removeLeftovers deletes what earlier attempts at entry left behind. A rooket
// killed mid-download leaves its temporary file, and the stock image's is
// hundreds of MB. Under the cache lock no other attempt is in progress.
func removeLeftovers(dir, entry string) {
	all, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range all {
		if strings.HasPrefix(e.Name(), "."+entry+".") {
			os.RemoveAll(filepath.Join(dir, e.Name()))
		}
	}
}

func exists(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Tools returns a directory in dir holding kind, kubectl and helm, each
// executable, fetching what the cache lacks. The directory is named for the
// three pins, so changing any of them makes a new one beside the old, and one
// that exists is returned without touching the network. It is built under a
// temporary name and renamed into place whole.
func Tools(w io.Writer, dir string) (string, error) {
	sum := sha256.Sum256([]byte(KindTool.SHA256 + " " + KubectlTool.SHA256 + " " + HelmTool.SHA256))
	entry := "tools-" + hex.EncodeToString(sum[:])[:12]
	path := filepath.Join(dir, entry)
	if ok, err := exists(path); err != nil {
		return "", err
	} else if ok {
		return path, nil
	}
	kind, err := Fetch(w, dir, KindTool, "kind")
	if err != nil {
		return "", err
	}
	kubectl, err := Fetch(w, dir, KubectlTool, "kubectl")
	if err != nil {
		return "", err
	}
	helm, err := Fetch(w, dir, HelmTool, "helm.tar.gz")
	if err != nil {
		return "", err
	}

	removeLeftovers(dir, entry)
	tmp, err := os.MkdirTemp(dir, "."+entry+".*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if err := copyExecutable(filepath.Join(tmp, "kind"), kind); err != nil {
		return "", err
	}
	if err := copyExecutable(filepath.Join(tmp, "kubectl"), kubectl); err != nil {
		return "", err
	}
	if err := extractHelm(filepath.Join(tmp, "helm"), helm); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", fmt.Errorf("installing %s: %w", path, err)
	}
	return path, nil
}

func copyExecutable(dst, src string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeExecutable(dst, f)
}

// extractHelm writes the helm binary in the tarball at tarball to dst.
func extractHelm(dst, tarball string) error {
	f, err := os.Open(tarball)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("reading %s: %w", tarball, err)
	}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%s has no %s", tarball, helmInTarball)
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", tarball, err)
		}
		if hdr.Name == helmInTarball && hdr.Typeflag == tar.TypeReg {
			return writeExecutable(dst, tr)
		}
	}
}

// writeExecutable creates dst, mode 0755 whatever the umask, from r.
func writeExecutable(dst string, r io.Reader) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Chmod(0o755), f.Close())
}

// CreateOverlay creates a qcow2 disk at path whose unwritten blocks read from
// backing, a qcow2 image that must outlive it. backing must be absolute:
// qemu-img records it as given, and a relative one would be resolved against
// path's directory, not the cache. It refuses to replace a file at path.
func CreateOverlay(w io.Writer, backing, path string) error {
	if !filepath.IsAbs(backing) {
		return fmt.Errorf("creating %s: its backing file %q is not an absolute path", path, backing)
	}
	return createImage(w, path, "-b", backing, "-F", "qcow2", path)
}

// CreateDisk creates an empty qcow2 disk of sizeGB GiB at path. It refuses to
// replace a file at path.
func CreateDisk(w io.Writer, path string, sizeGB int) error {
	return createImage(w, path, path, fmt.Sprintf("%dG", sizeGB))
}

// DiskSize is the size in bytes a guest sees of the qcow2 disk at path, which
// its header holds.
func DiskSize(path string) (uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var header struct {
		Magic, Version    uint32
		BackingFileOffset uint64
		BackingFileSize   uint32
		ClusterBits       uint32
		Size              uint64
	}
	if err := binary.Read(f, binary.BigEndian, &header); err != nil {
		return 0, fmt.Errorf("read the size of disk %s: %w", path, err)
	}
	if header.Magic != 0x514649fb {
		return 0, fmt.Errorf("read the size of disk %s: it is not a qcow2 image", path)
	}
	return header.Size, nil
}

// createImage runs qemu-img create -f qcow2 with args, making the image at
// path. qemu-img replaces a file at path without a word, so path is claimed
// first with an exclusive create, which refuses one that is there; qemu-img
// then writes over the empty file it finds, keeping its mode. A failure
// removes it, so that a retry is not refused.
//
// The mode is owner-only because a disk holds the guest's root filesystem,
// with the cluster's credentials, or its Ceph data. QEMU runs as the user
// under qemu:///session, so it needs nothing wider.
func createImage(w io.Writer, path string, args ...string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("creating %s: %w", path, err)
	}
	err = f.Close()
	if err == nil {
		err = run.CmdTo(w, "qemu-img", append([]string{"create", "-f", "qcow2"}, args...)...)
	}
	if err != nil {
		os.Remove(path)
		return fmt.Errorf("creating %s: %w", path, err)
	}
	return nil
}
