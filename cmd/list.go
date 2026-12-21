package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/jhoblitt/rooket/internal/run"
	"github.com/jhoblitt/rooket/internal/vm"
	"github.com/spf13/cobra"
)

var listCmd = &cobra.Command{
	Use:   "list",
	Short: "List rooket clusters (live and state-only)",
	Long: `list shows every cluster rooket knows about: kind clusters live under any
installed engine, plus state directories under ~/.local/share/rooket. A row
with no state dir is a kind cluster rooket did not create (or whose state was
pruned). A row that is not live still has its state — a plain 'rooket down'
keeps the disk images and iSCSI targets so the next 'up' reuses them, so bring
it back with 'rooket up' or reclaim it with 'rooket down --delete-disks'.
'rooket prune' sweeps only the ones whose rook clone is gone. A cluster that
runs in a VM is live, shown as vm, while its VM runs. A VM rooket recorded for
a cluster that has no state dir is listed too, even once the VM is gone, as a
leftover 'rooket prune' removes.
`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		live, consulted, failed := liveClusters()
		for _, eng := range failed {
			fmt.Fprintf(os.Stderr, "warning: %s is installed but could not be queried; its clusters may be missing below\n", eng)
		}
		liveUnknown := len(consulted) == 0
		if liveUnknown {
			fmt.Fprintln(os.Stderr, "warning: no queryable container engine; live status unknown")
		}
		vms, vmErr := vmLive()
		if vmErr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not ask libvirt about rooket's VMs (%v); their live status is unknown\n", vmErr)
		}

		root, stateNames, err := stateDirNames()
		if err != nil {
			return err
		}
		hasState := map[string]bool{}
		for _, n := range stateNames {
			hasState[n] = true
		}
		for n := range live {
			if _, ok := hasState[n]; !ok {
				hasState[n] = false
			}
		}
		// An entry in the record of rooket's domains for a cluster with no
		// state dir is a leftover, listed because prune removes it. vmLive
		// leaves out both a domain that is gone, which is listed, and one that
		// is not rooket's, which is not, so those it left out are asked again.
		leftoverLive := map[string]string{}
		if vmErr == nil {
			recorded, _ := recordedDomains()
			for _, n := range recorded {
				if _, ok := hasState[n]; ok {
					continue
				}
				if state, ok := vms[n]; ok {
					leftoverLive[n] = vmLiveColumn(state, nil)
				} else if p := probeDomain(os.Stderr, n); !p.foreign() {
					leftoverLive[n] = vmLiveColumn(p.ownState(), p.err)
				} else {
					continue
				}
				hasState[n] = false
			}
		}
		if len(hasState) == 0 {
			run.Printf("no clusters\n")
			return nil
		}

		names := make([]string, 0, len(hasState))
		for n := range hasState {
			names = append(names, n)
		}
		sort.Strings(names)

		w := tabwriter.NewWriter(os.Stdout, 2, 8, 2, ' ', 0)
		fmt.Fprintln(w, "NAME\tLIVE\tREGISTRY PORT\tSTATE DIR")
		for _, n := range names {
			liveCol := "-"
			if isVM(n) {
				liveCol = vmLiveColumn(vms[n], vmErr)
			} else if col, ok := leftoverLive[n]; ok {
				liveCol = col
			} else if liveUnknown {
				liveCol = "?"
			} else if engs := live[n]; len(engs) > 0 {
				ss := make([]string, len(engs))
				for i, e := range engs {
					ss[i] = e.String()
				}
				liveCol = strings.Join(ss, ",")
			}
			portCol := "-"
			if p := readRegistryPort(n); p != 0 {
				portCol = strconv.Itoa(p)
			}
			dirCol := "-"
			if hasState[n] {
				dirCol = filepath.Join(root, n)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", n, liveCol, portCol, dirCol)
		}
		return w.Flush()
	},
}

// vmLiveColumn is list's LIVE column for a VM cluster whose domain is in
// state, given the error asking libvirt returned.
func vmLiveColumn(state vm.State, err error) string {
	switch {
	case err != nil:
		return "?"
	case state == vm.Running:
		return "vm"
	case state == vm.Paused:
		return "vm(paused)"
	}
	return "-"
}

func init() {
	rootCmd.AddCommand(listCmd)
}
