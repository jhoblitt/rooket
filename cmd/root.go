package cmd

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jhoblitt/rooket/internal/engine"
	"github.com/jhoblitt/rooket/internal/run"
)

// engineFlag is the raw --engine value; containerEngine is the validated engine
// resolved once in PersistentPreRunE and read by every subcommand.
var (
	engineFlag       string
	containerEngine  engine.Engine
	timestampsFlag   bool
	colorFlag        string
	dieWithStdinFlag bool
)

var rootCmd = &cobra.Command{
	Use:   "rooket",
	Short: "Spin up a Rook development cluster using kind and a local OCI registry",
	Long: `rooket bootstraps a Kubernetes-in-Docker (kind) cluster pre-configured for
Rook development and testing. It drives podman or docker (select with --engine
or $ROOKET_ENGINE) to create:

  • A local OCI registry (first free port from 5001, persisted per cluster)
    that every cluster node is configured to pull from, so you can push
    locally-built Rook images with:
    <engine> push localhost:<registry-port>/rook/ceph:dev

  • A multi-node kind cluster whose containerd is wired to the local registry.

  • (Optional) iSCSI-backed block devices passed through into each worker node
    so Rook/Ceph can consume them as raw block OSDs.
`,
	// execute prints a failed command's error; cobra would print it as well.
	SilenceErrors: true,
	PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
		if err := beginCommand(cmd); err != nil {
			return err
		}
		run.SetTimestamps(timestampsFlag)
		useColor, err := resolveColor(colorFlag, os.Stdout)
		if err != nil {
			return err
		}
		run.SetColor(useColor)
		requested, err := engine.Parse(engineFlag)
		if err != nil {
			return err
		}
		// A deliberate selection (--engine on the CLI or $ROOKET_ENGINE) is honored
		// or fails; only the built-in default falls back between engines.
		explicit := cmd.Flags().Changed("engine") || os.Getenv(engine.EnvVar) != ""
		// Probe the requested engine: rooket needs rootful podman, so an auto-
		// selected podman that is rootless (or unusable) warns and falls back to
		// docker, while an explicit one errors. An unusable docker is a hard error.
		eng, err := engine.Resolve(requested, explicit, engine.DefaultProber, func(msg string) {
			run.Printf("warning: %s\n", msg)
		})
		if err != nil {
			return err
		}
		containerEngine = eng
		// rooket drives a single engine per invocation. Export it so every child
		// process selects the matching backend: kind via KIND_EXPERIMENTAL_PROVIDER
		// (covers `kind get/create/delete`), and rook's `make` via DOCKERCMD so the
		// image lands in the same store rooket then tags and pushes from.
		_ = os.Setenv("KIND_EXPERIMENTAL_PROVIDER", eng.String())
		_ = os.Setenv("DOCKERCMD", eng.String())
		return nil
	},
}

// Execute is the entry point called from main.
func Execute() {
	if err := execute(os.Stderr); err != nil {
		os.Exit(1)
	}
}

// execute runs the command line, printing a failure's error to stderr.
func execute(stderr io.Writer) error {
	cmd, err := rootCmd.ExecuteC()
	if err != nil {
		if dieWithStdinFlag {
			fmt.Fprint(stderr, guestFailed)
		}
		fmt.Fprintln(stderr, err)
		// rooket has no Run, so cobra pins two failures on it: a flag it could
		// not parse, already answered with the usage, and a command line that
		// names no command, which fails before any flag is parsed and would get
		// cobra's pointer to --help were rootCmd's errors not silenced.
		if cmd == rootCmd && !cmd.Flags().Parsed() {
			fmt.Fprintf(stderr, "Run '%s --help' for usage.\n", cmd.CommandPath())
		}
	}
	return err
}

// beginCommand is the first thing every PersistentPreRunE does. Cobra runs
// only the nearest one, so a hook in place of the root's must call it too, or
// the flags it honours are silently ignored under that hook's commands. For
// --die-with-stdin it starts the watch before anything is started, so that
// all of it is in rooket's process group.
func beginCommand(cmd *cobra.Command) error {
	if err := acceptCommandLine(cmd); err != nil {
		return err
	}
	if dieWithStdinFlag {
		return dieWithStdin(os.Stdin)
	}
	return nil
}

// acceptCommandLine finishes checking cmd's command line, then turns off the
// usage listing for cmd: any failure after that is the command's own, not a
// usage mistake. beginCommand calls it first, because cobra checks required
// flags and flag groups only after the PersistentPreRunE hooks.
func acceptCommandLine(cmd *cobra.Command) error {
	if err := cmd.ValidateRequiredFlags(); err != nil {
		return err
	}
	if err := cmd.ValidateFlagGroups(); err != nil {
		return err
	}
	cmd.SilenceUsage = true
	return nil
}

func init() {
	// The default honors $ROOKET_ENGINE so it can be set once; an explicit
	// --engine still overrides it.
	defaultEngine := os.Getenv(engine.EnvVar)
	if defaultEngine == "" {
		defaultEngine = engine.Default.String()
	}
	rootCmd.PersistentFlags().StringVar(&engineFlag, "engine", defaultEngine,
		"container engine to drive: podman or docker (also via $ROOKET_ENGINE)")
	rootCmd.PersistentFlags().BoolVar(&timestampsFlag, "timestamps", envTruthy("ROOKET_TIMESTAMPS"),
		"prefix rooket-emitted lines (command traces, step banners) with elapsed time (also via $ROOKET_TIMESTAMPS)")
	rootCmd.PersistentFlags().StringVar(&colorFlag, "color", "auto",
		"colorize rooket's own status output: auto (a terminal only), always, or never")
	// A host running rooket in its VM sets it and holds the input open while
	// its own command lives. kubectl and helm hand their arguments, this flag
	// included, to those tools unparsed, so it is not honoured there; the host
	// never runs either in a guest.
	rootCmd.PersistentFlags().BoolVar(&dieWithStdinFlag, "die-with-stdin", false,
		"when standard input ends, terminate rooket and everything it started")
	_ = rootCmd.PersistentFlags().MarkHidden("die-with-stdin")
}

// envTruthy reports whether an environment variable is set to anything other
// than an explicit off value: "", "0", "false", "no", or "off"
// (case-insensitive, whitespace-trimmed).
func envTruthy(name string) bool {
	switch strings.TrimSpace(strings.ToLower(os.Getenv(name))) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

// resolveColor decides whether to colorize rooket's output. "always"/"never"
// force it; "auto" colors only when stdout is a terminal and the NO_COLOR
// convention (https://no-color.org) has not opted out. NO_COLOR does not
// override an explicit "always".
func resolveColor(mode string, stdout *os.File) (bool, error) {
	switch mode {
	case "always":
		return true, nil
	case "never":
		return false, nil
	case "auto", "":
		if _, noColor := os.LookupEnv("NO_COLOR"); noColor {
			return false, nil
		}
		return isTerminal(stdout), nil
	default:
		return false, fmt.Errorf("invalid --color %q: want auto, always, or never", mode)
	}
}

// isTerminal reports whether f is a character device (a terminal), so that
// piped or redirected output — and captured test/CI output — stays unstyled.
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
