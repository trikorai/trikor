// Package cli defines trikor's cobra commands. It holds no business logic.
package cli

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/trikorai/trikor/internal/collector/kube"
	"github.com/trikorai/trikor/internal/config"
)

// BuildInfo is injected at build time via -ldflags (see Makefile).
type BuildInfo struct {
	Version string
	Commit  string
	Date    string
}

// Deps are the concrete implementations injected by main.go.
type Deps struct {
	NewInventory InventoryFactory
	NewMetrics   MetricsFactory
	Rates        RatesFunc
	// PricingSource describes where Rates gets prices, for the assumptions in outputs and PRs.
	PricingSource string
	// PricingRegions says which region's prices Rates used for nodes (nil = nothing to say).
	PricingRegions func(nodes []kube.Node) []string
	// TableRegion names the price table an instance type comes from, e.g. "AWS us-east-1".
	TableRegion func(instanceType string) string
	PR          PRDeps
	// For `trikor check` (no cluster): embedded prices per instance type, and read-only git.
	InstanceRates InstanceRatesFunc
	GitChanges    GitChangesFunc
}

// NewRootCommand builds the command tree. out receives all normal output.
func NewRootCommand(info BuildInfo, deps Deps, out io.Writer) *cobra.Command {
	root := &cobra.Command{
		Use:           "trikor",
		Short:         "GitOps-native Kubernetes rightsizing",
		Long:          "trikor finds over-provisioned workloads and opens PRs against the Git file that owns them.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(out)
	root.SetErr(out)
	root.PersistentFlags().String("config", config.DefaultFile, "path to config file")
	addTimeout(root)

	root.AddCommand(newVersionCommand(info), newConfigCommand(), newScanCommand(deps), newRecommendCommand(deps), newPRCommand(deps), newReportCommand(deps), newMCPCommand(info, deps), newCheckCommand(deps), newVerifyCommand(deps), newServeCommand(info, deps))
	return root
}

func newVersionCommand(info BuildInfo) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "trikor %s (commit %s, built %s)\n", info.Version, info.Commit, info.Date)
			return err
		},
	}
}

func newConfigCommand() *cobra.Command {
	cfgCmd := &cobra.Command{Use: "config", Short: "Inspect configuration"}
	cfgCmd.AddCommand(&cobra.Command{
		Use:   "validate",
		Short: "Load and validate the config file (defaults apply if it is absent)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := cmd.Flags().GetString("config")
			if err != nil {
				return fmt.Errorf("read --config flag: %w", err)
			}
			// An explicitly passed --config must exist; the default file is optional.
			mustExist := cmd.Flags().Changed("config")
			cfg, err := config.LoadFile(path, mustExist)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "config OK (window %s, cpuHeadroom %.2f, memHeadroom %.2f, maxReductionPerPR %.2f)\n",
				cfg.Window, cfg.Policy.CPUHeadroom, cfg.Policy.MemHeadroom, cfg.Policy.MaxReductionPerPR)
			return err
		},
	})
	return cfgCmd
}
