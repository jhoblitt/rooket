package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/jhoblitt/rooket/internal/chartcache"
	"github.com/jhoblitt/rooket/internal/clone"
	"github.com/jhoblitt/rooket/internal/cluster"
	"github.com/jhoblitt/rooket/internal/run"
)

var (
	upName            string
	upWorkers         int
	upDiskCount       int
	upDiskSizeGB      int
	upRegistryPort    int
	upIQNDate         string
	upRookDir         string
	upPromVersion     string
	upPromRelease     string
	upOperatorRelease string
	upClusterRelease  string
	upSkipBlock       bool
	upSkipBuild       bool
	upSkipDeploy      bool
	upForceBuild      bool
	upNodeImage       string
	upIPFamily        string
	upWith            []string
	upWithOnly        []string
	upRookVersion     string
	upConfigDir       string
	upWait            bool
	upWaitTimeout     time.Duration
)

var upCmd = &cobra.Command{
	Use:   "up",
	Short: "Bring up a complete rook-on-kind environment in one step",
	Long: `up runs the full bring-up sequence:

  1. rooket block setup    — create disk images and iSCSI targets
  2. rooket cluster create — start the kind cluster with the local registry
  3. rooket build          — build rook and push to the local registry
  4. rooket deploy         — install the rook-ceph and rook-ceph-cluster charts

Use --skip-block, --skip-build, or --skip-deploy to omit individual steps.
Setting --disk-count 0 also skips the block-setup step automatically.

With --wait, up then waits until the cluster is ready for clients, as
'rooket wait' does, and fails if it is not within --wait-timeout. With
--skip-deploy there is nothing newly deployed, and the wait is skipped too.

With --rook-version, up deploys that released Rook version instead of a rook
clone: its published charts from the Rook chart repository, running the
images those charts name, so no clone is needed and the build step is
skipped. The version is recorded for the cluster, so later commands use it
without repeating the flag. Outside a rook clone, name the cluster with
--name or $ROOKET_NAME.

With --ip-family dual, the cluster's nodes, pods, and Services get an IPv4 and
an IPv6 address, IPv4 the primary one; dual-ipv6 makes IPv6 primary. Ceph binds
the primary family alone, and deploy tells Rook when that is IPv6. Having Ceph
bind both is the CephCluster's network.dualStack, which the dual-stack profile
sets.

Re-running up against an existing cluster resumes it, starting its nodes again
if a reboot stopped them. It keeps the worker count, disks per worker, IQN
date, and IP family the cluster was created with, including across a plain
'rooket down', unless --workers, --disk-count, --iqn-date, or --ip-family says
otherwise. A stopped cluster asked for a different --workers or --ip-family, or
whose OSD device paths were renumbered since it was created, cannot be resumed
and is deleted and rebuilt, which wipes its OSD disks (see 'rooket cluster
create --help'); a running one is refused rather than rebuilt. Any other state
it cannot resume — missing nodes, an unreachable apiserver, nodes that never
come back — is reported for you to decide on.

With --vm, or $ROOKET_VM=1 for a cluster that does not exist yet, the cluster
runs inside a VM of its own in the user's libvirt session: block setup and
cluster creation run in the VM, so up needs no root and gives the host no
iSCSI targets or block devices, while build, deploy and wait run on the host
as above. The cluster is recorded as a VM cluster, and later commands follow
the record without --vm. --vm-memory, --vm-cpus and --vm-disk size a VM when
it is created.

Example:
  rooket up --dir ~/github/rook                  # from a rook clone
  rooket up --name rgw-go --rook-version v1.20.7 # released Rook, no clone
  rooket up --ip-family dual-ipv6                # dual stack, IPv6 primary
`,
	RunE: func(cmd *cobra.Command, args []string) error {
		upStart := time.Now()
		if err := checkUpWaitFlags(upWait, cmd.Flags().Changed("wait-timeout"), upWaitTimeout); err != nil {
			return err
		}
		if err := checkShapeFlags(cmd, 1); err != nil {
			return err
		}
		if err := checkVMSizeFlags(cmd); err != nil {
			return err
		}
		name, err := useClusterOrRookDir(upName, upRookDir, cmd.Flags().Changed("rook-version"))
		if err != nil {
			return err
		}
		release, err := LockCluster(name)
		if err != nil {
			return err
		}
		defer release()

		mode, err := decideMode(cmd, name, refuseUpVMFlags)
		if err != nil {
			return err
		}

		upName = name
		// A cluster brought back up keeps the shape it was created with unless
		// a flag asks for another.
		if err := useRecordedShape(name, cmd.Flags().Changed, reshape, &upWorkers, &upDiskCount, &upIQNDate); err != nil {
			return err
		}
		ipFamily, err := useRecordedIPFamily(name, upIPFamily, cmd.Flags().Changed("ip-family"))
		if err != nil {
			return err
		}
		// Resolve the port for fail-fast flag-conflict checking; the create step
		// re-resolves, repairs a stale recording, and persists the final choice.
		port, err := resolveRegistryPort(upName, upRegistryPort, cmd.Flags().Changed("registry-port"))
		if err != nil {
			return err
		}
		upRegistryPort = port

		if err := validateIQNDate(upIQNDate); err != nil {
			return err
		}

		src, rookDir, err := upSource(cmd, name, mode)
		if err != nil {
			return err
		}
		released := src.RookVersion != ""

		// The infra that cluster create depends on — block setup (the iSCSI OSD
		// devices create bind-mounts into the nodes) and the kind node-image
		// pre-pull — is built here as one concurrent unit that runs ahead of
		// create. Both are independent of the make portion of build, so when
		// make runs and block setup needs no terminal prompt this whole unit
		// overlaps make rather than sitting in front of it; see
		// docs/design/concurrency.md.
		blockSkipped := upSkipBlock || upDiskCount == 0
		var runBlock func(io.Writer) error
		blockPromptFree := true
		// A VM cluster's disks are its VM's: nothing here may look at the
		// host's iSCSI state or its ways to root.
		if !blockSkipped && mode != modeVM {
			dataDir, err := blockDataDir(upName, "")
			if err != nil {
				return err
			}
			disks := iscsiDiskList(upName, dataDir, upIQNDate, upWorkers, upDiskCount)
			blockPromptFree = blockSetupPromptFree(disks)
			runBlock = func(w io.Writer) error {
				if err := blockSetupRunTo(w, upName, dataDir, upIQNDate, upWorkers, upDiskCount, upDiskSizeGB); err != nil {
					return fmt.Errorf("block setup: %w", err)
				}
				return nil
			}
		}
		infra := func(w io.Writer) error {
			return runConcurrent(w,
				func(bw io.Writer) error {
					if runBlock != nil {
						return runBlock(bw)
					}
					return nil
				},
				func(pw io.Writer) error { prePullNodeImage(pw, upNodeImage); return nil },
			)
		}
		// Only block setup can prompt (via pkexec); the pre-pull never does. When
		// it would prompt, the unit must own the terminal and so cannot overlap a
		// streaming make.
		infraOverlapSafe := blockSkipped || blockPromptFree

		portExplicit := cmd.Flags().Changed("registry-port")
		createRun := func(w io.Writer) error {
			if err := createClusterRun(w, upName, upRegistryPort, portExplicit,
				upWorkers, upDiskCount, upIQNDate, upPromVersion, upPromRelease, upNodeImage, ipFamily,
				createOpts{}); err != nil {
				return fmt.Errorf("cluster create: %w", err)
			}
			return nil
		}
		steps := kindUpSteps
		if mode == modeVM {
			units := newUpVM(cmd, upName, ipFamily, portExplicit)
			defer units.close()
			infra, createRun, infraOverlapSafe, steps = units.start, units.create, true, vmUpSteps
		}

		if upSkipBuild || released {
			if err := upStep("[1/4] "+steps.infra, false, func() error {
				return infra(os.Stdout)
			}); err != nil {
				return err
			}
			if err := upStep("[2/4] "+steps.create, false, func() error {
				return createRun(os.Stdout)
			}); err != nil {
				return err
			}
			// create may have repaired a stale recorded port; pick up its choice.
			if p := readRegistryPort(upName); p != 0 {
				upRegistryPort = p
			}
			if released {
				run.Printf("==> [3/4] build (skipped: deploying released Rook %s)\n", src.RookVersion)
			} else {
				run.Printf("==> [3/4] build (skipped)\n")
			}
		} else if err := upCreateAndBuild(createRun, infra, infraOverlapSafe, rookDir, steps); err != nil {
			return err
		}

		if err := upStep("[4/4] deploy", upSkipDeploy, func() error {
			deployDir = rookDir
			deployRegistryPort = upRegistryPort
			deployKubeContext = "kind-" + upName
			deployOperatorName = upOperatorRelease
			deployClusterName = upClusterRelease
			deployName = upName
			deployWorkers = upWorkers
			deployDiskCount = upDiskCount
			deployIQNDate = upIQNDate
			applyUpValueFlags(cmd.Flags().Changed("with-only"))
			if err := deployCmd.RunE(deployCmd, nil); err != nil {
				return fmt.Errorf("deploy: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
		if upWait {
			if err := upWaitStep(upName, upSkipDeploy, upWaitTimeout, cmd.ErrOrStderr()); err != nil {
				return err
			}
		}

		run.Printf(`
rooket up complete in %s. cluster %q is ready.

  kubectl:     rooket k <args>
  kubeconfig:  export KUBECONFIG="$(rooket kubeconfig --path)"
`, fmtDur(time.Since(upStart)), upName)
		return nil
	},
}

func applyUpValueFlags(withOnlySet bool) {
	deployWith = upWith
	deployWithOnly = upWithOnly
	deployWithOnlySet = withOnlySet
}

// checkProfileSelection resolves and loads the profiles 'up' would deploy
// from the configuration home config, and discards them; deploy resolves them
// again for real. It lets a bad selection fail before block setup, cluster
// create, and build rather than at deploy.
func checkProfileSelection(config clone.Dir, withOnlySet bool) error {
	names, err := activeProfileNames(config, upWith, upWithOnly, withOnlySet)
	if err != nil {
		return err
	}
	_, err = loadProfiles(names)
	return err
}

// releasedBuildConflict refuses --force-build for a cluster deployed from a
// released Rook, whose images are published rather than built.
func releasedBuildConflict(released, forceBuild bool) error {
	if released && forceBuild {
		return fmt.Errorf("--force-build has nothing to build: a released Rook is deployed from its published images")
	}
	return nil
}

// upSource settles where the cluster's Rook comes from before anything is
// stood up, so a missing clone, an unreachable chart repository, a bad
// profile selection, or host networking asked of a cluster that is to run in a
// VM fails fast. The rook directory it returns is the clone to
// build and deploy; for a released Rook it only locates the configuration
// home, as deploy's --dir does. The source is recorded here because deploy,
// which up runs with none of its own flags set, takes it from the record, and
// last, so an up refused here leaves the record as it was. So is a clone that
// --dir or $ROOK_DIR names, which prune judges the cluster by (see
// clonePathFile). A cluster of mode VM has its mode recorded ahead of every
// record but the clone's.
func upSource(cmd *cobra.Command, name string, mode clusterMode) (clusterSource, string, error) {
	src, changed, err := resolveSource(name, upRookVersion, cmd.Flags().Changed("rook-version"),
		upConfigDir, cmd.Flags().Changed("config-dir"))
	if err != nil {
		return clusterSource{}, "", err
	}
	released := src.RookVersion != ""
	if err := releasedBuildConflict(released, upForceBuild); err != nil {
		return clusterSource{}, "", err
	}
	var rookDir string
	switch {
	case released:
		rookDir = upRookDir
		if rookDir == "" {
			if wd, err := os.Getwd(); err == nil {
				rookDir = findRookRoot(wd)
			}
		} else if src.ConfigDir == "" {
			// Otherwise rookDir never reaches configHome below (src.ConfigDir
			// wins), and refusing it would refuse a --dir a --config-dir made
			// irrelevant.
			if err := checkConfigDir(rookDir); err != nil {
				return clusterSource{}, "", err
			}
		}
	case !upSkipBuild || !upSkipDeploy:
		if rookDir, err = resolveRookDir(upRookDir); err != nil {
			return clusterSource{}, "", err
		}
	}
	// Pulled even when deploy is skipped: the record is written below, and one
	// naming a version that was never published would steer every later
	// command to it.
	charts := rookDir
	if released {
		if charts, err = releasedCharts(src.RookVersion); err != nil {
			return clusterSource{}, "", err
		}
	}
	if !upSkipDeploy {
		config := configHome(src, rookDir)
		if err := checkProfileSelection(config, cmd.Flags().Changed("with-only")); err != nil {
			return clusterSource{}, "", err
		}
		if mode == modeVM {
			deployed := rookSource{charts: charts, config: config, released: src.RookVersion}
			if err := refuseUpVMHostNetwork(name, deployed, cmd.Flags().Changed("with-only")); err != nil {
				return clusterSource{}, "", err
			}
		}
	}
	// A clone named by --dir or $ROOK_DIR is the one this cluster is built
	// from, but every other write to the state dir, writeSource's included,
	// would record the working directory's clone instead, and the first
	// record stands.
	var clone string
	if !released {
		clone = enclosingClone(namedRookDir(upRookDir))
	}
	// Ahead of every other record, so that no run can leave a VM cluster's
	// state directory reading as a kind cluster's.
	if mode == modeVM {
		if err := writeModeFrom(name, modeVM, cmp.Or(clone, enclosingClone("."))); err != nil {
			return clusterSource{}, "", err
		}
	} else if clone != "" {
		if _, err := ensureStateDirFrom(name, clone); err != nil {
			return clusterSource{}, "", err
		}
	}
	if changed {
		if err := writeSource(name, src); err != nil {
			return clusterSource{}, "", err
		}
	}
	return src, rookDir, nil
}

// upCreateAndBuild runs the infra-plus-create side concurrently with the make
// portion of build. make owns the terminal (it is the long pole a user
// watches); the other side writes into a switchWriter whose backlog flushes —
// then streams live — the moment the build side stops streaming. The
// pre-create skip probe is only a scheduling hint: the authoritative gate runs
// after the join, against the registry and port that create may have just
// repaired, so a wrong hint degrades to sequential speed, never to a wrong
// image. When the hint says make is needed it starts immediately; a built
// result goes straight to the push phase with no gate re-run (a re-run would
// see the still-unstamped mismatch and build a second time).
//
// infra (block setup + node-image pre-pull) is the work create depends on. It
// joins the concurrent region — overlapping make — only when make actually runs
// and infraOverlapSafe says block setup will not prompt on the terminal;
// otherwise it runs serially in front, where it can own the terminal and there
// is no make to overlap anyway. For a VM cluster, infra makes the VM run and
// create is the guest's half; steps names them in the banners.
//
// Neither side is cancelled on the other's failure: killing make would
// orphan the container build it spawned, and its warm caches help the retry.
// The failing side prints an immediate one-line notice; both errors surface
// after the join.
func upCreateAndBuild(createRun, infra func(io.Writer) error, infraOverlapSafe bool, rookDir string, steps upSteps) error {
	buildForce = upForceBuild
	gitRef, gitErr := gitHeadRef(rookDir)
	if gitErr != nil {
		gitRef = "latest"
	}
	fp, fpErr := treeFingerprint(rookDir)

	startMake := upForceBuild
	makeReason := "forced by --force-build"
	if !startMake {
		stamp := readBuildStamp(upName)
		// The hint probe is silent (io.Discard): when it misses, the
		// authoritative post-join gate repeats and traces the same probes.
		reason, repush := buildSkipCheck(io.Discard, fp, fpErr, stamp, rookDir, upName,
			upRegistryPort, buildNamespace, "", gitRef)
		// Only a compile-side miss starts make early; publish-side gaps wait
		// for the post-join gate (the registry may not even exist yet).
		startMake = reason != "" && repush == nil
		makeReason = reason
	}
	// An early make holds the clone's build-cache lock through its push, as
	// buildRun does. A cached build of this tree is served by the post-join
	// gate instead, which takes the lock itself, so it is released here.
	var cache *buildCache
	if startMake {
		c, release, err := lockBuildCache(os.Stdout, rookDir)
		if err != nil {
			return err
		}
		idOf := func(ref string) string { return localImageID(io.Discard, ref) }
		if !upForceBuild && fpErr == nil && c.lookup(fp, idOf) != nil {
			release()
			startMake = false
		} else {
			defer release()
			cache = c
		}
	}
	if gitErr != nil && startMake {
		run.Printf("warning: could not determine git branch (%v); using \"latest\"\n", gitErr)
	}

	// Overlap infra with make only when make runs AND block setup needs no
	// terminal prompt; otherwise run it serially in front.
	overlap := startMake && infraOverlapSafe
	if !overlap {
		if err := upStep("[1/4] "+steps.infra, false, func() error { return infra(os.Stdout) }); err != nil {
			return err
		}
		infra = nil
	}

	sw := newSwitchWriter("=== cluster create output (ran concurrently with build) ===\n")
	createBanner := "[2/4] " + steps.create
	if infra != nil {
		createBanner = "[1-2/4] " + steps.infra + " + " + steps.create
	}
	run.Printf("==> %s (concurrent with [3/4] build)\n", createBanner)
	run.Printf("==> [3/4] build\n")

	var (
		wg                 sync.WaitGroup
		createErr, makeErr error
		images             []string
		createDur, makeDur time.Duration
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		started := time.Now()
		// In the overlap case infra runs here, ahead of create and concurrent
		// with make; a failed infra skips create and surfaces after the join.
		if infra != nil {
			if createErr = infra(sw); createErr != nil {
				createDur = time.Since(started)
				run.Printf("setup failed (%v)\n", createErr)
				return
			}
		}
		createErr = createRun(sw)
		createDur = time.Since(started)
		if createErr != nil {
			run.Printf("cluster create failed (%v)\n", createErr)
		}
	}()
	go func() {
		defer wg.Done()
		started := time.Now()
		if startMake {
			run.Printf("==> building: %s\n", makeReason)
			images, makeErr = buildMakePhase(os.Stdout, rookDir, upName)
			if makeErr != nil {
				makeErr = fmt.Errorf("build: %w", makeErr)
				run.Printf("build failed (%v)\n", makeErr)
			}
		}
		makeDur = time.Since(started)
		sw.Promote(os.Stdout)
	}()
	wg.Wait()
	sw.Promote(os.Stdout)
	if createErr != nil {
		run.Printf("==> %s failed after %s\n", createBanner, fmtDur(createDur))
	} else {
		run.Printf("==> %s done in %s\n", createBanner, fmtDur(createDur))
	}
	if makeErr != nil {
		run.Printf("==> [3/4] build failed after %s\n", fmtDur(makeDur))
	}
	if createErr != nil || makeErr != nil {
		return errors.Join(createErr, makeErr)
	}

	// create may have repaired a stale recorded port; pick up its choice
	// before the authoritative publish-side work.
	if p := readRegistryPort(upName); p != 0 {
		upRegistryPort = p
	}

	buildStarted := time.Now()
	buildErr := func() error {
		if startMake {
			imgs, stampable := pinBuild(os.Stdout, cache, rookDir, fp, fpErr, images)
			return buildPushPhase(os.Stdout, imgs, stampable, upRegistryPort, buildNamespace, "",
				gitRef, upName, rookDir, fp, fpErr)
		}
		// The full gate, against the final port and live registry.
		return buildRun(os.Stdout, rookDir, upName, upRegistryPort)
	}()
	if buildErr != nil {
		run.Printf("==> [3/4] build failed after %s\n", fmtDur(makeDur+time.Since(buildStarted)))
		return fmt.Errorf("build: %w", buildErr)
	}
	run.Printf("==> [3/4] build done in %s\n", fmtDur(makeDur+time.Since(buildStarted)))
	return nil
}

// checkUpWaitFlags refuses a --wait-timeout up cannot use: one given without
// --wait, which would be ignored, or one that is not positive.
func checkUpWaitFlags(wait, timeoutSet bool, timeout time.Duration) error {
	if timeoutSet && !wait {
		return errors.New("--wait-timeout needs --wait")
	}
	if timeout <= 0 {
		return fmt.Errorf("--wait-timeout must be more than 0, not %s", timeout)
	}
	return nil
}

// upWaitStep runs up --wait's wait on the cluster up just brought up.
func upWaitStep(name string, skipDeploy bool, timeout time.Duration, diag io.Writer) error {
	if skipDeploy {
		run.Printf("==> wait (skipped: --skip-deploy deployed nothing to wait for)\n")
		return nil
	}
	return upStep("wait", false, func() error { return waitForCluster(name, timeout, diag) })
}

// upSteps names up's first two steps, which are different work for a VM
// cluster than for a kind cluster.
type upSteps struct{ infra, create string }

var (
	kindUpSteps = upSteps{infra: "block setup + node image", create: "cluster create"}
	vmUpSteps   = upSteps{infra: "VM start", create: "cluster create in the VM"}
)

// upStep runs one numbered up step, printing its banner and, when it ran, its
// duration on completion.
func upStep(banner string, skipped bool, fn func() error) error {
	if skipped {
		run.Printf("==> %s (skipped)\n", banner)
		return nil
	}
	run.Printf("==> %s\n", banner)
	started := time.Now()
	if err := fn(); err != nil {
		run.Printf("==> %s failed after %s\n", banner, fmtDur(time.Since(started)))
		return err
	}
	run.Printf("==> %s done in %s\n", banner, fmtDur(time.Since(started)))
	return nil
}

func fmtDur(d time.Duration) string {
	return d.Round(100 * time.Millisecond).String()
}

func init() {
	rootCmd.AddCommand(upCmd)

	upCmd.Flags().StringVar(&upName, "name", "", "kind cluster name")
	upCmd.Flags().IntVar(&upWorkers, "workers", 3, "number of worker nodes; unset, an existing cluster's recorded value")
	upCmd.Flags().IntVar(&upDiskCount, "disk-count", 1, "iSCSI disks per worker, 0 skips block setup; unset, an existing cluster's recorded value")
	upCmd.Flags().IntVar(&upDiskSizeGB, "disk-size", 10, "disk size in GiB")
	upCmd.Flags().IntVar(&upRegistryPort, "registry-port", 5001, "host port for the local OCI registry")
	upCmd.Flags().StringVar(&upIQNDate, "iqn-date", "2003-01", "IQN date component (YYYY-MM); unset, an existing cluster's recorded value")
	upCmd.Flags().StringVar(&upRookDir, "dir", "", "path to the rook source directory (default: $ROOK_DIR, else the rook clone found by walking up from the current directory); for a released Rook version it only locates the configuration home, its .rooket (default: the rook clone enclosing the current directory, if any)")
	upCmd.Flags().StringVar(&upRookVersion, "rook-version", "", "deploy this released Rook version from "+chartcache.Repo+", skipping the build (default: the cluster's recorded version, else a rook clone)")
	upCmd.Flags().StringVar(&upConfigDir, "config-dir", "", "configuration directory laid out like .rooket/ (default: $ROOKET_CONFIG_DIR, else the cluster's recorded one, else the rook clone's .rooket)")
	upCmd.Flags().StringVar(&upPromVersion, "prometheus-operator-crds-version", "29.0.0", "version of the prometheus-operator-crds helm chart (exact versions enable the reinstall skip)")
	upCmd.Flags().StringVar(&upPromRelease, "prometheus-operator-crds-release", cluster.DefaultPromCRDsRelease, "helm release name for prometheus-operator-crds")
	upCmd.Flags().StringVar(&upOperatorRelease, "operator-release", "rook-ceph", "rook-ceph operator helm release name")
	upCmd.Flags().StringVar(&upClusterRelease, "cluster-release", "rook-ceph-cluster", "rook-ceph-cluster helm release name")
	upCmd.Flags().BoolVar(&upSkipBlock, "skip-block", false, "skip 'block setup'")
	upCmd.Flags().BoolVar(&upSkipBuild, "skip-build", false, "skip 'build'")
	upCmd.Flags().BoolVar(&upSkipDeploy, "skip-deploy", false, "skip 'deploy'")
	upCmd.Flags().BoolVar(&upForceBuild, "force-build", false, "run make even when the rook tree is unchanged since the last push")
	upCmd.Flags().StringVar(&upNodeImage, "node-image", defaultNodeImage, "kindest/node image for the cluster, pre-pulled before create (pin tag@digest for a reproducible Kubernetes version)")
	upCmd.Flags().StringVar(&upIPFamily, "ip-family", string(cluster.IPv4), ipFamilyRecordedUsage)
	upCmd.Flags().StringArrayVar(&upWith, "with", nil, "profile to enable, by name or by directory path (./dir), in addition to the configuration home's sticky list (repeatable)")
	upCmd.Flags().StringArrayVar(&upWithOnly, "with-only", nil, "profile to enable, by name or by directory path (./dir), replacing the configuration home's sticky list (repeatable)")
	upCmd.Flags().BoolVar(&upWait, "wait", false, "after deploying, wait until the cluster is ready for clients (see 'rooket wait --help')")
	upCmd.Flags().DurationVar(&upWaitTimeout, "wait-timeout", defaultWaitTimeout, "how long --wait waits before failing")
	upCmd.MarkFlagsMutuallyExclusive("skip-build", "force-build")
	addVMFlags(upCmd)
}
