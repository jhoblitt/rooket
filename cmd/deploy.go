package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/jhoblitt/rooket/internal/chartcache"
	"github.com/jhoblitt/rooket/internal/clone"
	"github.com/jhoblitt/rooket/internal/profiles"
	"github.com/jhoblitt/rooket/internal/run"
	"github.com/jhoblitt/rooket/internal/values"
)

var (
	deployDir          string
	deployRegistryPort int
	deployNamespace    string
	deployImageName    string
	deployOperatorName string
	deployClusterName  string
	deployKubeContext  string
	deployName         string
	deployHelmEnv      []string
	deployWorkers      int
	deployDiskCount    int
	deployIQNDate      string
	deployWith         []string
	deployWithOnly     []string
	deployWithOnlySet  bool
	deployRookVersion  string
	deployConfigDir    string
)

var deployCmd = &cobra.Command{
	Use:   "deploy",
	Short: "Deploy the rook-ceph and rook-ceph-cluster helm charts into the kind cluster",
	Long: `deploy installs both the rook-ceph operator and the rook-ceph-cluster
helm charts from the rook source directory. The operator image tag is derived
from the current git branch of that directory — the same logic used by
'rooket build' — so the chart always references whatever was last pushed to
the local registry.

With --rook-version, deploy installs that released Rook version instead of a
rook clone: its published charts from the Rook chart repository, running the
images those charts name. The version is recorded for the cluster, so later
commands use it without repeating the flag. Outside a rook clone, name the
cluster with --name or $ROOKET_NAME.

Run the 'operator' or 'cluster' subcommand to install only one of the charts.

Example:
  rooket deploy --dir ~/github/rook                  # from a rook clone
  rooket deploy --name rgw-go --rook-version v1.20.7 # released Rook, no clone
`,
	RunE: func(cmd *cobra.Command, args []string) error {
		src, active, release, err := deploySetup(cmd)
		if err != nil {
			return err
		}
		defer release()

		if err := installRookCephOperator(src, active); err != nil {
			return err
		}
		// rook-ceph-cluster's CRs (CephCluster, pools, object store, ...) are
		// of kinds whose CRDs the operator chart installs, and helm fails a
		// release naming a kind the apiserver does not serve, so cluster waits
		// on the operator install (invariant 1). That install does not --wait,
		// so the operator need not be running yet; it reconciles the CRs
		// whenever it comes up.
		if err := installRookCephCluster(src, active); err != nil {
			return err
		}
		// Profile resources reference cluster-chart resources — e.g. a
		// CephObjectStoreUser's object store, a StorageClass's PVC binds — so
		// profiles waits on cluster (invariant 1).
		if err := installProfilesChart(src.config, active); err != nil {
			return err
		}
		switchKubectlNamespace("rook-ceph")
		return nil
	},
}

var deployOperatorCmd = &cobra.Command{
	Use:   "operator",
	Short: "Deploy the rook-ceph operator helm chart with a locally built or released image",
	Long: `deploy operator runs 'helm upgrade --install' for the rook-ceph operator chart
found in the rook source directory. The image tag is derived from the current
git branch of that directory — the same logic used by 'rooket build' — so the
chart always references whatever was last pushed to the local registry.

With --rook-version, it installs that released Rook version's published
operator chart from the Rook chart repository instead, running the image the
chart names. The version is recorded for the cluster, so later commands use
it without repeating the flag.

Example:
  rooket deploy operator --dir ~/github/rook
`,
	RunE: func(cmd *cobra.Command, args []string) error {
		src, active, release, err := deploySetupCharts(cmd, false)
		if err != nil {
			return err
		}
		defer release()

		if err := installRookCephOperator(src, active); err != nil {
			return err
		}
		switchKubectlNamespace("rook-ceph")
		return nil
	},
}

var deployClusterCmd = &cobra.Command{
	Use:   "cluster",
	Short: "Deploy the rook-ceph-cluster helm chart",
	Long: `deploy cluster runs 'helm upgrade --install' for the rook-ceph-cluster chart
found in the rook source directory.

With --rook-version, it installs that released Rook version's published
rook-ceph-cluster chart from the Rook chart repository instead. The version is
recorded for the cluster, so later commands use it without repeating the
flag.

Example:
  rooket deploy cluster --dir ~/github/rook
`,
	RunE: func(cmd *cobra.Command, args []string) error {
		src, active, release, err := deploySetup(cmd)
		if err != nil {
			return err
		}
		defer release()

		if err := installRookCephCluster(src, active); err != nil {
			return err
		}
		// Profile resources reference cluster-chart resources — e.g. a
		// CephObjectStoreUser's object store, a StorageClass's PVC binds — so
		// profiles waits on cluster (invariant 1).
		if err := installProfilesChart(src.config, active); err != nil {
			return err
		}
		switchKubectlNamespace("rook-ceph")
		return nil
	},
}

// rookSource is where a deploy's charts, configuration, and operator image
// come from.
type rookSource struct {
	// charts holds deploy/charts/<chart>: a rook clone, or the chart cache
	// entry of a released version.
	charts string
	// config is the configuration home values and templates compose from.
	config clone.Dir
	// released is the Rook version deployed from its published charts and
	// images; empty for a clone, whose operator image rooket built.
	released string
	// cluster is the cluster a values command resolved this source for, whose
	// recorded shape the values it renders are sized to. A deploy leaves it
	// empty: it sizes to deployWorkers instead.
	cluster string
}

// deploySetup resolves everything a deploy needs: the cluster name (pointing
// $KUBECONFIG at its kubeconfig), the cluster lock, the kubectl context, the
// registry port, the active profile set, and where its Rook and configuration
// come from. It records that source for later commands when it differs from
// the cluster's record, and returns it with the resolved profiles and the
// release function for the lock it took — the caller must release it, on
// every return path, once the deploy is done with it.
//
// The lock is taken here, right after the name resolves, rather than by the
// RunE after deploySetup returns: it must already be held by the time the
// record below is written, or a second deploy of the same cluster racing this
// one could write a version this deploy never used. LockCluster's
// re-entrancy (lock.go) means 'up', which takes this same lock before it ever
// reaches deploySetup, pays nothing extra when it calls into deployCmd.RunE.
//
// The profile set is resolved here — once — rather than by each chart
// installer, so every chart in this deploy and the profiles release itself
// see the same selection even if the configuration home's config.yaml
// changes mid-deploy.
//
// deploySetup is for a deploy that installs the cluster chart; see
// deploySetupCharts for one that does not.
func deploySetup(cmd *cobra.Command) (rookSource, []profiles.Profile, func(), error) {
	return deploySetupCharts(cmd, true)
}

// deploySetupCharts is deploySetup for a deploy that installs the cluster
// chart when clusterChart, and only the operator's otherwise. A deploy is
// refused here, before any chart is installed or the source recorded, when
// the charts it installs would give a VM cluster host networking.
func deploySetupCharts(cmd *cobra.Command, clusterChart bool) (rookSource, []profiles.Profile, func(), error) {
	if err := checkShapeFlags(cmd, 1); err != nil {
		return rookSource{}, nil, nil, err
	}
	versionSet := cmd.Flags().Changed("rook-version")
	name, err := useClusterOrDir(deployName, deployDir, versionSet)
	if err != nil {
		return rookSource{}, nil, nil, err
	}
	deployName = name

	release, err := LockCluster(name)
	if err != nil {
		return rookSource{}, nil, nil, err
	}
	ok := false
	defer func() {
		if !ok {
			release()
		}
	}()

	// A name that has no cluster must not get a state directory here, which
	// would make it a kind cluster's.
	dir, err := stateDirPath(name)
	if err != nil {
		return rookSource{}, nil, nil, err
	}
	if missing, err := isMissing(dir); err != nil {
		return rookSource{}, nil, nil, err
	} else if missing {
		removeClusterLockOnRelease(name)
		return rookSource{}, nil, nil, fmt.Errorf("there is no cluster %q (run 'rooket up')", name)
	}

	// 'rooket up' calls in with these flags unset, so they take the record its
	// create step just wrote from the same values it forwarded.
	if err := useRecordedShape(name, cmd.Flags().Changed, matchShape, &deployWorkers, &deployDiskCount, &deployIQNDate); err != nil {
		return rookSource{}, nil, nil, err
	}
	if deployKubeContext == "" {
		deployKubeContext = "kind-" + name
	}
	applyWithOnlyGuard(cmd.Flags().Changed("with-only"))
	if deployHelmEnv, err = helmEnv(name, "rooket"); err != nil {
		return rookSource{}, nil, nil, err
	}
	port, err := resolveRegistryPort(name, deployRegistryPort, cmd.Flags().Changed("registry-port"))
	if err != nil {
		return rookSource{}, nil, nil, err
	}
	deployRegistryPort = port

	rec, changed, err := resolveSource(name, deployRookVersion, versionSet,
		deployConfigDir, cmd.Flags().Changed("config-dir"))
	if err != nil {
		return rookSource{}, nil, nil, err
	}

	src := rookSource{released: rec.RookVersion}
	rookDir := deployDir
	if src.released == "" {
		if rookDir == "" {
			if rookDir, err = os.Getwd(); err != nil {
				return rookSource{}, nil, nil, fmt.Errorf("get working directory: %w", err)
			}
		}
		src.charts = rookDir
	} else {
		if rookDir == "" {
			if wd, err := os.Getwd(); err == nil {
				rookDir = findRookRoot(wd)
			}
		} else if rec.ConfigDir == "" {
			// Otherwise rookDir never reaches configHome below (rec.ConfigDir
			// wins), and refusing it would refuse a --dir a --config-dir made
			// irrelevant.
			if err := checkConfigDir(rookDir); err != nil {
				return rookSource{}, nil, nil, err
			}
		}
		if src.charts, err = releasedCharts(src.released); err != nil {
			return rookSource{}, nil, nil, err
		}
	}
	src.config = configHome(rec, rookDir)
	if err := src.config.Ensure(); err != nil {
		return rookSource{}, nil, nil, err
	}
	names, err := activeProfileNames(src.config, deployWith, deployWithOnly, deployWithOnlySet)
	if err != nil {
		return rookSource{}, nil, nil, err
	}
	active, err := loadProfiles(names)
	if err != nil {
		return rookSource{}, nil, nil, err
	}
	if isVM(name) {
		if err := vmHostNetworkRefusal(name, src, active, deployWorkers, clusterChart); err != nil {
			return rookSource{}, nil, nil, err
		}
		if err := vmNotServing(name); err != nil {
			return rookSource{}, nil, nil, err
		}
		if _, err := requireKubeconfig(name); err != nil {
			return rookSource{}, nil, nil, err
		}
	}
	// Recorded last, once the charts are in hand and the profiles load — a
	// record naming a version that was never published, or one a refused
	// deploy never used, would steer every later command — and only while
	// the lock taken above is held, so a concurrent deploy of this same
	// cluster can never overwrite it first.
	if changed {
		if err := writeSource(name, rec); err != nil {
			return rookSource{}, nil, nil, err
		}
	}

	ok = true
	return src, active, release, nil
}

// vmHostNetworkRefusal refuses host networking for cluster name, which runs,
// or is to run, in a VM, whose nodes the host reaches only through the ports
// the VM forwards. It decides on the values a deploy from src with the
// profiles active composes, every layer and profile included: the operator
// chart's enforceHostNetwork, which puts every Ceph pod on its node's network,
// and, when clusterChart, the cluster chart's network, sized to workers. The
// cluster chart's storage nodes are left out: they say nothing of the network,
// and are found only by asking the VM.
func vmHostNetworkRefusal(name string, src rookSource, active []profiles.Profile, workers int, clusterChart bool) error {
	op, err := composeChart(chartOperator, values.OperatorBase(values.OperatorInput{}), src.config, active)
	if err != nil {
		return err
	}
	host := enforcesHostNetwork(op.Merged["enforceHostNetwork"])
	if !host && clusterChart {
		shape, _ := readShape(name)
		base, err := clusterBase(src.charts, workers, shape.IPFamily.IPv6Primary(), nil)
		if err != nil {
			return err
		}
		c, err := composeChart(chartCluster, base, src.config, active)
		if err != nil {
			return err
		}
		spec, _ := c.Merged["cephClusterSpec"].(map[string]any)
		network, _ := spec["network"].(map[string]any)
		provider, _ := network["provider"].(string)
		hostNetwork, _ := network["hostNetwork"].(bool)
		host = isHostNetwork(provider, hostNetwork)
	}
	if !host {
		return nil
	}
	return fmt.Errorf("cluster %q runs in a VM, where the host cannot reach the cluster's nodes, so host networking is not supported", name)
}

// enforcesHostNetwork reports whether the operator chart's enforceHostNetwork
// value v puts every Ceph pod on its node's network. The chart hands a value
// it takes for true to the operator as ROOK_ENFORCE_HOST_NETWORK, which Rook
// reads with strconv.ParseBool.
func enforcesHostNetwork(v any) bool {
	if v == nil {
		return false
	}
	on, err := strconv.ParseBool(fmt.Sprint(v))
	return err == nil && on
}

// applyWithOnlyGuard sets deployWithOnlySet when deployCmd's own --with-only
// flag was changed. When it was not changed, an already-true deployWithOnlySet
// is left alone: 'rooket up' sets it directly before calling deployCmd.RunE,
// and deployCmd's own flag is unset on that path, so an unconditional
// assignment here would erase what 'up' forwarded and silently deploy the
// wrong profiles.
func applyWithOnlyGuard(changed bool) {
	if changed {
		deployWithOnlySet = true
	}
}

func installRookCephOperator(src rookSource, active []profiles.Profile) error {
	chartPath := filepath.Join(src.charts, "deploy", "charts", chartOperator)
	var in values.OperatorInput
	image := "the chart's own (released " + src.released + ")"
	if src.released == "" {
		gitRef, err := gitHeadRef(src.charts)
		if err != nil {
			return fmt.Errorf("determine git ref in %s: %w", src.charts, err)
		}
		registry := fmt.Sprintf("localhost:%d", deployRegistryPort)
		in = values.OperatorInput{
			ImageRepo: fmt.Sprintf("%s/%s/%s", registry, deployNamespace, deployImageName),
			ImageTag:  gitRef, // already sanitized by gitHeadRef
		}
		in.Digest = digestOrEmpty(deployRegistryPort, deployNamespace+"/"+deployImageName, in.ImageTag)
		image = in.ImageRepo + ":" + in.ImageTag
	}
	// Shares the "make" purpose helm home (see helmEnv) with
	// installRookCephCluster's restoreChartDeps call — the two must never run
	// concurrently (invariant 2). They already can't: this whole operator
	// install (including ceph-csi-drivers) completes before cluster starts.
	if err := restoreChartDeps(src, chartOperator); err != nil {
		return err
	}

	run.Printf("==> deploying rook-ceph operator\n")
	run.Printf("    chart:      %s\n", chartPath)
	run.Printf("    image:      %s\n", image)
	run.Printf("    release:    %s\n", deployOperatorName)
	run.Printf("    namespace:  rook-ceph\n")

	valuesPath, err := writeComposed(chartOperator, values.OperatorBase(in), src.config, active)
	if err != nil {
		return err
	}

	args := []string{
		"--kube-context", deployKubeContext,
		"-n", "rook-ceph",
		"upgrade", "--install", "--create-namespace",
		deployOperatorName, chartPath,
		"-f", valuesPath,
	}
	if err := run.CmdWithEnv(deployHelmEnv, "helm", args...); err != nil {
		return err
	}

	// ceph-csi-drivers needs the csi.ceph.io CRDs the operator chart's
	// ceph-csi-operator subchart installs, so it waits on the operator
	// (invariant 1); see the retry loop in installCephCsiDrivers.
	return installCephCsiDrivers(src, active)
}

// restoreChartDeps restores the dependency archives of a clone's chart before
// it is installed; see ensureChartDeps. A released chart needs none: it ships
// its dependencies unpacked under charts/, where the restore would find no
// archives and run helm inside the chart cache entry every cluster deploying
// that version shares, only to fail on the file://../library dependency a
// pulled chart has no sibling for.
func restoreChartDeps(src rookSource, chart string) error {
	if src.released != "" {
		return nil
	}
	return ensureChartDeps(src.charts, chart)
}

func digestOrEmpty(port int, repo, tag string) string {
	digest, ok := manifestDigest(port, repo, tag)
	if !ok {
		return ""
	}
	return digest
}

// writeComposed stacks every layer for chart and writes the result into the
// cluster's state dir, where it survives a failed deploy for inspection.
// active is the deploy's profile set, resolved once by deploySetup.
func writeComposed(chart string, base map[string]any, config clone.Dir, active []profiles.Profile) (string, error) {
	if err := config.Ensure(); err != nil {
		return "", err
	}
	c, err := composeChart(chart, base, config, active)
	if err != nil {
		return "", err
	}
	dir, err := deployValuesDir(deployName)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, chart+".yaml")
	return path, c.write(path)
}

func deployValuesDir(cluster string) (string, error) {
	state, err := stateDirPath(cluster)
	if err != nil {
		return "", err
	}
	return filepath.Join(state, "values"), nil
}

// installCephCsiDrivers installs the ceph-csi-drivers helm chart for rook
// refs that need it. Since v1.20, rook's helm chart installs the
// ceph-csi-operator but rook no longer creates the csi.ceph.io Driver CRs —
// they and the driver pods' ServiceAccounts and RBAC moved to the separate
// ceph-csi-drivers chart, a documented new v1.20 requirement for helm
// installs; without it no CSI driver pods run and every PVC pends. Earlier
// refs must NOT get the chart: v1.18/v1.19 deploy a csi-operator too, but
// their rook still creates the Driver CRs itself and would fight the chart
// over them. The flow is read from the rook-ceph chart's ceph-csi-operator
// dependency: v1.20 renamed its gating condition to csi.installCsiOperator
// in the same move that took Driver creation out of rook, so the condition
// name identifies the flow, and the dependency's version pin — released in
// lockstep with the drivers chart — supplies the matching chart version.
func installCephCsiDrivers(src rookSource, active []profiles.Profile) error {
	chartYAML := filepath.Join(src.charts, "deploy", "charts", chartOperator, "Chart.yaml")
	version, condition, err := cephCsiOperatorDep(chartYAML)
	if err != nil {
		return err
	}
	if condition != "csi.installCsiOperator" {
		run.Printf("==> rook ref predates the ceph-csi-drivers chart (rook < 1.20); its operator manages CSI itself\n")
		return nil
	}
	if version == "" {
		return fmt.Errorf("ceph-csi-operator dependency in %s has no version, so the matching ceph-csi-drivers chart version is unknown", chartYAML)
	}

	run.Printf("==> deploying ceph-csi-drivers %s (Driver CRs and driver RBAC the rook-ceph chart does not ship)\n", version)
	valuesPath, err := writeComposed(chartCSI, values.CSIBase(), src.config, active)
	if err != nil {
		return err
	}

	csiArgs := []string{
		"--kube-context", deployKubeContext,
		"-n", "rook-ceph",
		"upgrade", "--install",
		"ceph-csi-drivers", "ceph-csi-drivers",
		"--repo", "https://ceph.github.io/ceph-csi-operator",
		"--version", version,
		"-f", valuesPath,
	}

	var installErr error
	for attempt := 1; attempt <= 5; attempt++ {
		if installErr = run.CmdWithEnv(deployHelmEnv, "helm", csiArgs...); installErr == nil {
			return nil
		}
		// The csi.ceph.io CRDs arrive with the rook-ceph chart applied moments
		// earlier and may not be established yet.
		time.Sleep(5 * time.Second)
	}
	return fmt.Errorf("install ceph-csi-drivers chart: %w", installErr)
}

// cephCsiOperatorDep returns the version and gating condition of the
// rook-ceph chart's ceph-csi-operator dependency, or empty strings when the
// chart has no such dependency.
func cephCsiOperatorDep(chartYAML string) (version, condition string, err error) {
	deps, err := chartDeps(chartYAML)
	if err != nil {
		return "", "", err
	}
	for _, d := range deps {
		if d.name == "ceph-csi-operator" {
			return d.version, d.condition, nil
		}
	}
	return "", "", nil
}

func installRookCephCluster(src rookSource, active []profiles.Profile) error {
	chartPath := filepath.Join(src.charts, "deploy", "charts", chartCluster)
	// Shares the "make" purpose helm home with installRookCephOperator's
	// restoreChartDeps call — must stay sequential with it, never concurrent
	// (invariant 2).
	if err := restoreChartDeps(src, chartCluster); err != nil {
		return err
	}

	run.Printf("==> deploying rook-ceph-cluster\n")
	run.Printf("    chart:      %s\n", chartPath)
	run.Printf("    release:    %s\n", deployClusterName)
	run.Printf("    namespace:  rook-ceph\n")

	var nodes []values.StorageNode
	if deployWorkers > 0 && deployDiskCount > 0 {
		run.Printf("    storage:    %d node-device OSD(s) (one per worker)\n", deployWorkers*deployDiskCount)
		resolve, done, err := clusterDeviceResolver(context.Background(), deployName)
		if err != nil {
			return err
		}
		nodes, err = clusterStorageNodes(deployName, deployWorkers, deployDiskCount, resolve)
		done()
		if err != nil {
			return err
		}
	}
	shape, _ := readShape(deployName)
	base, err := clusterBase(src.charts, deployWorkers, shape.IPFamily.IPv6Primary(), nodes)
	if err != nil {
		return err
	}
	valuesPath, err := writeComposed(chartCluster, base, src.config, active)
	if err != nil {
		return err
	}

	clusterArgs := []string{
		"--kube-context", deployKubeContext,
		"-n", "rook-ceph",
		"upgrade", "--install", "--create-namespace",
		deployClusterName, chartPath,
		"-f", valuesPath,
	}
	return run.CmdWithEnv(deployHelmEnv, "helm", clusterArgs...)
}

// clusterBase builds the rook-ceph-cluster chart's generated layer for a
// cluster of hosts workers, whose pods are IPv6 first when ipv6Primary. The
// chart's own defaults are read from dir, a rook clone or a chart cache entry,
// because a cluster of few hosts gets the chart's pool lists rewritten, whole,
// to fit.
func clusterBase(dir string, hosts int, ipv6Primary bool, nodes []values.StorageNode) (map[string]any, error) {
	defaults, err := values.LoadFile(filepath.Join(dir, "deploy", "charts", chartCluster, "values.yaml"))
	if err != nil {
		return nil, err
	}
	return values.ClusterBase(values.ClusterInput{
		OperatorNamespace: "rook-ceph",
		Nodes:             nodes,
		Hosts:             hosts,
		ChartDefaults:     defaults,
		IPv6Primary:       ipv6Primary,
	}), nil
}

// clusterStorageNodes resolves each worker's iSCSI disks to the device paths
// rook should claim. resolve is injectable so the mapping can be tested without
// an iSCSI session. An unresolved device aborts the deploy: rooket exists to
// give each worker a real OSD on its own disk, and silently deploying with
// fewer OSDs than requested would hide exactly the failure an operator needs
// to see immediately.
func clusterStorageNodes(cluster string, workers, disks int,
	resolve func(iqn string) (string, error)) ([]values.StorageNode, error) {

	out := make([]values.StorageNode, 0, workers)
	for i := 0; i < workers; i++ {
		node := values.StorageNode{Name: workerNodeName(cluster, i)}
		for d := 0; d < disks; d++ {
			iqn := fmt.Sprintf("iqn.%s.local.rooket:%s-worker%d-disk%d", deployIQNDate, cluster, i, d)
			dev, err := resolve(iqn)
			if err != nil {
				return nil, fmt.Errorf("resolve iSCSI device for worker %d disk %d: %w", i, d, err)
			}
			node.Devices = append(node.Devices, dev)
		}
		out = append(out, node)
	}
	return out, nil
}

// clusterDeviceResolver returns how deploy finds the device of one of the
// cluster's iSCSI targets, and what to call once it has found them all. A kind
// cluster's devices are the host's; a VM cluster's are its guest's, asked of
// its VM, which must be running, and is watched until done (see watchVM). A
// guest's answer is never kept: its iSCSI sessions log in again every time
// the VM starts, and can be numbered differently each time.
func clusterDeviceResolver(ctx context.Context, name string) (resolve func(iqn string) (string, error), done func(), err error) {
	if !isVM(name) {
		return waitForISCSIDevice, func() {}, nil
	}
	g, err := dialRunningVM(ctx, os.Stdout, name)
	if err != nil {
		return nil, nil, err
	}
	w := watchVM(ctx, name)
	resolve = func(iqn string) (string, error) {
		dev, err := guestDevice(w.ctx, g, iqn)
		return dev, w.named(err)
	}
	return resolve, func() { _ = w.stop(nil); g.Close() }, nil
}

// workerNodeName returns the kind/k8s node name for worker index i. kind names
// the first worker "<cluster>-worker" and the rest "<cluster>-worker2",
// "<cluster>-worker3", ...
func workerNodeName(cluster string, i int) string {
	if i == 0 {
		return cluster + "-worker"
	}
	return fmt.Sprintf("%s-worker%d", cluster, i+1)
}

// switchKubectlNamespace sets the default kubectl namespace if the krew ns
// plugin is available; failures are non-fatal.
func switchKubectlNamespace(ns string) {
	if out, err := run.Output("kubectl", "ns", ns); err == nil {
		fmt.Println(out)
	}
}

func init() {
	rootCmd.AddCommand(deployCmd)
	deployCmd.AddCommand(deployOperatorCmd)
	deployCmd.AddCommand(deployClusterCmd)

	pf := deployCmd.PersistentFlags()
	pf.StringVar(&deployDir, "dir", "", "path to the rook source directory (default: current directory); for a released Rook version it only locates the configuration home, its .rooket (default: the rook clone enclosing the current directory, if any)")
	pf.StringVar(&deployRookVersion, "rook-version", "", "deploy this released Rook version from "+chartcache.Repo+" instead of a rook clone (default: the cluster's recorded version)")
	pf.StringVar(&deployConfigDir, "config-dir", "", "configuration directory laid out like .rooket/ (default: $ROOKET_CONFIG_DIR, else the cluster's recorded one, else the rook clone's .rooket)")
	pf.StringVar(&deployKubeContext, "context", "", "kubectl context to use (default: kind-<cluster-name>)")
	pf.IntVar(&deployRegistryPort, "registry-port", 5001, "host port for the local OCI registry")
	pf.StringVar(&deployNamespace, "namespace", "rook", "image namespace in the registry")
	pf.StringVar(&deployImageName, "image-name", "ceph", "image name without architecture suffix")
	pf.StringVar(&deployOperatorName, "operator-release", "rook-ceph", "rook-ceph operator helm release name")
	pf.StringVar(&deployClusterName, "cluster-release", "rook-ceph-cluster", "rook-ceph-cluster helm release name")
	pf.StringVar(&deployName, "name", "", "kind cluster name (for node-name and iSCSI by-path derivation)")
	pf.IntVar(&deployWorkers, "workers", 3, "worker node count for per-node OSD device pinning; unset, the cluster's recorded value, which a set flag must match")
	pf.IntVar(&deployDiskCount, "disk-count", 1, "iSCSI disks per worker, 0 disables OSD device pinning; unset, the cluster's recorded value, which a set flag must match")
	// Kept so a script passing it still runs. deploy never read it: 'rooket
	// block setup' is what sizes the disks.
	pf.Int("disk-size", 10, "disk size in GiB; no effect")
	_ = pf.MarkDeprecated("disk-size", "it has no effect on deploy")
	pf.StringVar(&deployIQNDate, "iqn-date", "2003-01", "IQN date component (YYYY-MM); unset, the cluster's recorded value, which a set flag must match")
	pf.StringArrayVar(&deployWith, "with", nil, "profile to enable, by name or by directory path (./dir), in addition to the configuration home's sticky list (repeatable)")
	pf.StringArrayVar(&deployWithOnly, "with-only", nil, "profile to enable, by name or by directory path (./dir), replacing the configuration home's sticky list (repeatable)")
}
