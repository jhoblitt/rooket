package cmd

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/jhoblitt/rooket/internal/cluster"
)

var (
	configName         string
	configWorkers      int
	configRegistryPort int
	configDiskCount    int
	configIPFamily     string
)

var configCmd = &cobra.Command{
	Use:   "config",
	Short: "Print the kind cluster configuration that would be used by 'create'",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkShapeFlags(cmd, 1); err != nil {
			return err
		}
		name, err := clusterName(configName)
		if err != nil {
			return err
		}
		configName = name
		// Build a representative disk map for display purposes.
		// Actual HostPaths are /dev/sdX assigned by block setup; shown here as placeholders.
		workerDisks := make(map[int][]cluster.Disk)
		if configDiskCount > 0 {
			for i := 0; i < configWorkers; i++ {
				for d := 0; d < configDiskCount; d++ {
					placeholder := fmt.Sprintf("/dev/sd<worker%d-disk%d>", i, d)
					workerDisks[i] = append(workerDisks[i], cluster.Disk{
						HostPath:      placeholder,
						ContainerPath: placeholder,
					})
				}
			}
		}

		cfg := cluster.Config{
			Name:        configName,
			Workers:     configWorkers,
			IPFamily:    cluster.IPFamily(configIPFamily),
			WorkerDisks: workerDisks,
		}

		b, err := cluster.GenerateConfig(cfg)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(b)
		return err
	},
}

func init() {
	rootCmd.AddCommand(configCmd)

	configCmd.Flags().StringVar(&configName, "name", "", "kind cluster name")
	configCmd.Flags().IntVar(&configWorkers, "workers", 3, "number of worker nodes")
	configCmd.Flags().IntVar(&configRegistryPort, "registry-port", 5001, "host port for the local OCI registry")
	configCmd.Flags().IntVar(&configDiskCount, "disk-count", 1, "disks per worker (for illustration)")
	configCmd.Flags().StringVar(&configIPFamily, "ip-family", string(cluster.IPv4), ipFamilyUsage)
}
