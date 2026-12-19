// Command radar is a small CLI for the NOAA radar plugin: read the
// state, fetch it now, and serve the plugin protocol for Conduit.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/jefflaplante/radar"
	"github.com/spf13/cobra"
)

func main() {
	root := &cobra.Command{
		Use:   "radar",
		Short: "NOAA/NWS radar: the animated loop of a NEXRAD site and observations of nearby ASOS stations.",
		Long: "NOAA/NWS radar for the owner's home: the animated RIDGE loop of a NEXRAD site\n" +
			"(default KATX, Camano Island) and the latest observations of nearby ASOS\n" +
			"stations, kept in one state file that the Conduit plugin's tiles draw from.",
		SilenceUsage: true,
	}
	var dirFlag string
	root.PersistentFlags().StringVar(&dirFlag, "dir", "", "State directory (default ~/.local/share/radar, or $RADAR_DIR)")

	root.AddCommand(conduitCmd(), versionCmd(), selftestCmd(dirFlag))

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

// conduitCmd serves the plugin protocol: `radar conduit
// manifest|call <tool>|view <name>`, request JSON on stdin, one JSON
// document on stdout. This is what the gateway's config entry runs.
func conduitCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "conduit",
		Short: "Serve the Conduit plugin protocol (used by the gateway, not by hand).",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// One run is one request, so the signal only matters if the
			// gateway stops us mid-read.
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return radar.RunPlugin(ctx, args, cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
}

var _ = fmt.Sprintf

// selftestCmd runs the whole plugin in process: manifest, every tool
// and every view, asking NOAA for real. It is how an install is tried
// by hand, with no environment variables or flags.
func selftestCmd(dirFlag string) *cobra.Command {
	return &cobra.Command{
		Use:   "selftest",
		Short: "Exercise the whole plugin once: manifest, every tool, every view, real NOAA.",
		Long: "Runs everything the manifest declares — the manifest itself, each tool with\n" +
			"the CLI origin (set_station is called with the current station, so it\n" +
			"exercises the write path without moving anything) and each view drawn in\n" +
			"full. Asks NOAA for real, so a green run means this install works.\n" +
			"Exit code 0 is every check green.",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			st := radar.NewSelftest(ctx, dirFlag)
			code := st.Report(cmd.OutOrStdout())
			if code != 0 {
				os.Exit(code)
			}
			return nil
		},
	}
}

// versionCmd prints the version; the Makefile bakes a richer one.
func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprintf(cmd.OutOrStdout(), "radar %s (commit %s, built %s)\n", radar.Version, radar.Commit, radar.BuildDate)
			return nil
		},
	}
}
