//go:build e2e

// Package e2e contains rooket's end-to-end integration tests: they drive the
// real `rooket` binary to bring a Rook/Ceph cluster up on kind and tear it down,
// asserting the cluster provisions correctly and settles.
//
// Prerequisites (the suite Skips if neither ROOK_DIR nor ROOKET_ROOK_VERSION
// is set):
//   - ROOK_DIR points at a Rook source tree (its charts are deployed), or
//     ROOKET_ROOK_VERSION names a released Rook to deploy instead; specs that
//     build or edit a checkout skip themselves in that mode.
//   - The iSCSI OSD block devices already exist ('rooket block setup', which
//     needs root); the suite runs up/down with --skip-block by default.
//   - ROOKET_IP_FAMILY, when set, is the --ip-family the cluster is created
//     with, and so the families its nodes, pods, and Services are checked for.
//   - The container engine (podman by default, or docker via $ROOKET_ENGINE),
//     kind, kubectl, helm and a Go toolchain are on PATH.
//   - ROOKET_VM, truthy as rooket reads it, brings the suite's cluster up in a
//     VM: every 'rooket up' the suite runs passes --vm, none passes
//     --skip-block, which rooket refuses for a VM cluster, and the VM specs
//     run, given a released Rook. The up/down specs run against the VM
//     cluster; what they check of the host for a kind cluster they check of
//     the guest and the VM instead. rooket is built statically, as the same
//     binary runs in the VM, and ssh and virsh must be on PATH.
//   - ROOKET_E2E_DISPOSABLE_HOST, truthy, says the host may lose what is
//     not the suite's. Under ROOKET_VM the up/down spec that runs 'rooket
//     prune --force' skips without it: prune acts on the whole host, removing
//     every orphaned cluster, kind and VM alike, with its disks, every VM
//     rooket made for a cluster with no state directory, and every VM guest
//     image no cluster uses.
//
// Under ROOKET_VM, only the "rooket VM mode" container has ever been run, on a
// workstation, with one worker and a cluster name of its own, since AfterSuite
// takes down the cluster ROOKET_NAME names ("rook" when it is unset):
//
//	ROOKET_VM=1 ROOKET_ROOK_VERSION=v1.20.7 ROOKET_NAME=vm-e2e ROOKET_WORKERS=1 go test -tags e2e ./test/e2e/ -timeout 60m -ginkgo.focus 'rooket VM mode'
//
// The up/down, krbd and profiles containers have not been run under
// ROOKET_VM=1 anywhere, nor with ROOKET_VM=1 and only ROOK_DIR set, where the
// VM specs skip and those containers run against a VM cluster.
//
// Run with:  go test -tags e2e ./test/e2e/ -timeout 60m
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var (
	rookDir     = os.Getenv("ROOK_DIR")
	rookVersion = os.Getenv("ROOKET_ROOK_VERSION")
	clusterName = envOr("ROOKET_NAME", "rook")
	workers     = envOr("ROOKET_WORKERS", "3")
	ipFamily    = os.Getenv("ROOKET_IP_FAMILY") // the cluster's --ip-family; unset, rooket's default
	vmMode      = truthy(os.Getenv("ROOKET_VM"))
	skipBlock   = envOr("ROOKET_SKIP_BLOCK", "true") == "true" && !vmMode
	eng         = envOr("ROOKET_ENGINE", "podman") // engine for the suite's own container/kind calls

	rooketBin   string   // built in BeforeSuite
	kubeCtx     string   // kind-<name>
	stateDir    string   // ~/.local/share/rooket/<name>
	loopsBefore []string // the host's loop devices before any spec ran
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// truthy reads an environment value as rooket reads $ROOKET_VM.
func truthy(v string) bool {
	switch strings.TrimSpace(strings.ToLower(v)) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

func numWorkers() int { n, _ := strconv.Atoi(workers); return n }

// sourceArgs selects what a spec deploys: the rook checkout at ROOK_DIR, or,
// with ROOKET_ROOK_VERSION set, that released version and no checkout at all.
func sourceArgs() []string {
	if rookVersion != "" {
		return []string{"--rook-version", rookVersion}
	}
	return []string{"--dir", rookDir}
}

// ipFamilyArgs asks up for the suite's IP family. Top-level containers run in
// random order and any of them may be the one whose up creates the cluster, so
// each container's first up carries it. The later runs of up inside a
// container pass none, and have to find the cluster's recorded one.
func ipFamilyArgs() []string {
	if ipFamily == "" {
		return nil
	}
	return []string{"--ip-family", ipFamily}
}

// withVM adds --vm to an up when the suite's cluster runs in a VM, so that up
// refuses a kind cluster of the suite's name rather than have the specs run
// against it.
func withVM(args []string) []string {
	if !vmMode || len(args) == 0 || args[0] != "up" {
		return args
	}
	return append([]string{"up", "--vm"}, args[1:]...)
}

// needsClone skips a spec that builds rook or edits its clone, which a run
// against a released version has neither of.
func needsClone() {
	if rookVersion != "" {
		Skip("needs a rook checkout; this run deploys released Rook " + rookVersion)
	}
}

func TestE2E(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "rooket e2e: up/down")
}

var _ = BeforeSuite(func() {
	if rookDir == "" && rookVersion == "" {
		Skip("neither ROOK_DIR nor ROOKET_ROOK_VERSION set; skipping rooket e2e (needs a Rook source tree or version, and iSCSI block devices)")
	}
	kubeCtx = "kind-" + clusterName
	// 'rooket k', 'helm', and 'values' take no --name, and rooket refuses to
	// guess a cluster, so they find the suite's through the environment.
	Expect(os.Setenv("ROOKET_NAME", clusterName)).To(Succeed())

	// A host can hold loop devices of its own, as a GitHub runner does for its
	// snaps. The ones here before any up are not the bring-up's to answer for.
	loops, lerr := attachedLoops(sysBlock)
	Expect(lerr).NotTo(HaveOccurred(), "list the host's loop devices")
	loopsBefore = loops

	// rooket writes each cluster's kubeconfig under its own state dir, not
	// ~/.kube/config; point the suite's kubectl/helm calls at it.
	home, herr := os.UserHomeDir()
	Expect(herr).NotTo(HaveOccurred())
	stateDir = filepath.Join(home, ".local", "share", "rooket", clusterName)
	Expect(os.Setenv("KUBECONFIG", filepath.Join(stateDir, "kubeconfig"))).To(Succeed())

	// Use a prebuilt binary if given (CI builds rooket up front and passes
	// ROOKET_BIN); otherwise build it from the repo.
	if b := os.Getenv("ROOKET_BIN"); b != "" {
		abs, err := filepath.Abs(b)
		Expect(err).NotTo(HaveOccurred())
		rooketBin = abs
	} else {
		repoRoot, err := filepath.Abs("../..")
		Expect(err).NotTo(HaveOccurred())
		bin := filepath.Join(GinkgoT().TempDir(), "rooket")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Dir = repoRoot
		if vmMode {
			// rooket refuses to run a binary in a VM that needs the host's
			// libraries.
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		}
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "build rooket:\n%s", out)
		rooketBin = bin
	}
	GinkgoWriter.Printf("rooket: %s (cluster=%s workers=%s ipFamily=%s skipBlock=%v vm=%v rook=%s version=%s)\n",
		rooketBin, clusterName, workers, ipFamily, skipBlock, vmMode, rookDir, rookVersion)
})

// AfterSuite tears the cluster down best-effort, so a failed spec doesn't leave
// a cluster behind to block the next run.
var _ = AfterSuite(func() {
	if rooketBin == "" {
		return
	}
	args := []string{"down", "--workers", workers, "--name", clusterName}
	if skipBlock {
		args = append(args, "--skip-block")
	}
	_, _ = rooketRun(10*time.Minute, args...)
})

// AfterEach dumps cluster diagnostics to the Ginkgo log when a spec fails, so CI
// (where AfterSuite then tears the cluster down) still captures the cause.
var _ = AfterEach(func() {
	if !CurrentSpecReport().Failed() {
		return
	}
	GinkgoWriter.Println("\n=================== FAILURE DIAGNOSTICS ===================")
	dumps := []struct {
		label string
		args  []string
	}{
		{"pods -o wide", []string{"get", "pods", "-o", "wide"}},
		{"cephcluster status", []string{"get", "cephcluster", "-o", "jsonpath={.items[0].status.phase} {.items[0].status.message}"}},
		{"profile resources (object store, filesystem, nfs, bucket claim)",
			[]string{"get", "cephobjectstores,cephfilesystems,cephnfses,objectbucketclaims"}},
		{"pvc + storageclasses", []string{"get", "pvc,sc"}},
		{"csi driver CRs", []string{"get", "drivers.csi.ceph.io"}},
		{"events (recent)", []string{"get", "events", "--sort-by=.lastTimestamp"}},
		{"ceph -s", []string{"exec", "deploy/rook-ceph-tools", "--", "ceph", "-s"}},
		{"osd-prepare logs", []string{"logs", "--prefix", "-l", "app=rook-ceph-osd-prepare", "--tail=120"}},
		{"osd-prepare describe", []string{"describe", "pods", "-l", "app=rook-ceph-osd-prepare"}},
		{"operator log tail", []string{"logs", "-l", "app=rook-ceph-operator", "--tail=120"}},
	}
	for _, d := range dumps {
		out, _ := kubectlNS(d.args...)
		GinkgoWriter.Printf("----- %s -----\n%s\n", d.label, tail(out, 60))
	}
	GinkgoWriter.Printf("----- node block devices + loops -----\n%s\n", nodeDevDump())
})

func nodeDevDump() string {
	if vmMode {
		return "(not read: the nodes are in the VM)\n"
	}
	nodes, err := kindNodeNames()
	if err != nil {
		return err.Error()
	}
	var b strings.Builder
	for _, node := range nodes {
		o, _ := runOut(30*time.Second, eng, "exec", node, "sh", "-c",
			"echo sd: $(ls -d /dev/sd* 2>/dev/null); echo loops: $(losetup -a 2>/dev/null | wc -l)")
		b.WriteString(node + ": " + strings.TrimSpace(o) + "\n")
	}
	return b.String()
}

// --- command helpers ---

// rooketRun runs the rooket binary, streaming output to the Ginkgo log while
// capturing it; returns the captured output and the exit error.
func rooketRun(timeout time.Duration, args ...string) (string, error) {
	return rooketRunEnv(timeout, nil, args...)
}

// rooketRunEnv is rooketRun with extra environment variables appended — used
// for commands like 'rooket kubectl' that resolve the cluster name from
// $ROOKET_NAME rather than a --name flag.
func rooketRunEnv(timeout time.Duration, extraEnv []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var buf bytes.Buffer
	cmd := exec.CommandContext(ctx, rooketBin, withVM(args)...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	mw := io.MultiWriter(GinkgoWriter, &buf)
	cmd.Stdout, cmd.Stderr = mw, mw
	err := cmd.Run()
	return buf.String(), err
}

// kubectlApply pipes a manifest into kubectl apply in the rook-ceph namespace.
func kubectlApply(manifest string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl",
		"--context", kubeCtx, "-n", "rook-ceph", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// kindRun runs kind with the suite's engine provider and an explicit
// kubeconfig, so foreign-cluster fixtures never touch the rooket cluster's
// kubeconfig in $KUBECONFIG.
func kindRun(timeout time.Duration, kubeconfig string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kind", args...)
	cmd.Env = append(os.Environ(),
		"KIND_EXPERIMENTAL_PROVIDER="+eng, "KUBECONFIG="+kubeconfig)
	cmd.Stdout, cmd.Stderr = GinkgoWriter, GinkgoWriter
	return cmd.Run()
}

func runOut(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return string(out), err
}

// runStdout runs a command with extra environment variables and returns only
// its stdout, so a notice the tool writes to stderr cannot corrupt output the
// caller parses; stderr goes into the error instead.
func runStdout(timeout time.Duration, extraEnv []string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), extraEnv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, stderr.String())
	}
	return string(out), nil
}

func kubectlNS(args ...string) (string, error) {
	return runOut(2*time.Minute, "kubectl", append([]string{"--context", kubeCtx, "-n", "rook-ceph"}, args...)...)
}

func cephTool(g Gomega, args ...string) string {
	out, err := kubectlNS(append([]string{"exec", "deploy/rook-ceph-tools", "--", "ceph"}, args...)...)
	g.Expect(err).NotTo(HaveOccurred(), "ceph %s:\n%s", strings.Join(args, " "), out)
	return out
}

// kindNodeImageID returns a locally-present kindest/node image ID for the
// throwaway privileged container used to inspect host /dev.
func kindNodeImageID() (string, error) {
	out, err := runStdout(30*time.Second, nil, eng, "images", "--format", "{{.ID}} {{.Repository}}")
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(out) {
		if strings.Contains(line, "kindest/node") {
			if f := strings.Fields(line); len(f) > 0 {
				return f[0], nil
			}
		}
	}
	return "", fmt.Errorf("no kindest/node image under %s to inspect the host's /dev with", eng)
}

// enginePrivileged runs script in a throwaway privileged container (with the
// configured engine) that shares the host /dev, used to inspect disk state,
// and returns the script's stdout.
func enginePrivileged(script string) (string, error) {
	img, err := kindNodeImageID()
	if err != nil {
		return "", err
	}
	return runStdout(2*time.Minute, nil, eng, "run", "--rm", "--privileged",
		"-v", "/dev:/dev", "--entrypoint", "sh", img, "-c", script)
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
