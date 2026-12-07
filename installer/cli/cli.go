package cli

import (
	"context"
	"errors"
	"log/slog"

	charmlog "charm.land/log/v2"
	"github.com/oakestra/oakestra/installer/cluster"
	"github.com/oakestra/oakestra/installer/internal/elevate"
	"github.com/oakestra/oakestra/installer/internal/prompt"
	"github.com/oakestra/oakestra/installer/root"
	"github.com/oakestra/oakestra/installer/worker"
	"github.com/spf13/cobra"
)

// Execute runs the installer command line.
func Execute(ctx context.Context) error {
	command := &cobra.Command{
		Use:   "installer",
		Short: "Install Oakestra components on this machine",
	}

	var autoConfirm bool
	command.PersistentFlags().BoolVarP(&autoConfirm, "yes", "y", false, "Skip confirmation prompts")

	logger := slog.New(charmlog.New(command.OutOrStdout()))

	runInstall := func(install func(context.Context, string) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true

			if !autoConfirm && !prompt.PromptAvailable() {
				err := errors.New("installation needs a terminal for confirmations. Pass --yes to install non-interactively")
				logger.Error(err.Error())
				return err
			}

			var version string
			if len(args) == 1 {
				version = args[0]
			}

			ctx := cmd.Context()
			err := elevate.RequireRoot(ctx, logger, autoConfirm)
			if err == nil {
				err = install(ctx, version)
			}
			if err != nil {
				logger.Error(err.Error())
			}
			return err
		}
	}

	var rootOptions root.Options
	rootCommand := &cobra.Command{
		Use:   "root [version]",
		Short: "Install the Oakestra root orchestrator",
		Args:  cobra.MaximumNArgs(1),
		RunE: runInstall(func(ctx context.Context, version string) error {
			rootOptions.Version = version
			return root.Install(ctx, logger, rootOptions, autoConfirm)
		}),
	}
	rootCommand.Flags().StringVar(&rootOptions.RootAddr, "root-addr", "", "Advertised Root Orchestrator IPv4 address or hostname (required with --yes)")
	rootCommand.Flags().StringArrayVar(&rootOptions.Overrides, "override", nil, "Compose override filename from the selected release (repeatable)")

	var clusterOptions cluster.Options
	clusterCommand := &cobra.Command{
		Use:   "cluster [version]",
		Short: "Install an Oakestra cluster orchestrator",
		Args:  cobra.MaximumNArgs(1),
		RunE: runInstall(func(ctx context.Context, version string) error {
			clusterOptions.Version = version
			return cluster.Install(ctx, logger, clusterOptions, autoConfirm)
		}),
	}
	clusterCommand.Flags().StringVar(&clusterOptions.RootAddr, "root-addr", "", "Root Orchestrator IPv4 address or hostname (required with --yes)")
	clusterCommand.Flags().StringVar(&clusterOptions.ClusterAddr, "cluster-addr", "", "Advertised Cluster Orchestrator IPv4 address or hostname (required with --yes)")
	clusterCommand.Flags().StringVar(&clusterOptions.Name, "name", "", "Cluster name (required with --yes)")
	clusterCommand.Flags().StringVar(&clusterOptions.Location, "location", "", "Cluster location name or latitude,longitude,radius (required with --yes)")
	clusterCommand.Flags().StringArrayVar(&clusterOptions.Overrides, "override", nil, "Compose override filename from the selected release (repeatable)")

	var workerOptions worker.Options
	workerCommand := &cobra.Command{
		Use:   "worker [version]",
		Short: "Install an Oakestra worker node",
		Args:  cobra.MaximumNArgs(1),
		RunE: runInstall(func(ctx context.Context, version string) error {
			workerOptions.Version = version
			return worker.Install(ctx, logger, workerOptions, autoConfirm)
		}),
	}
	workerCommand.Flags().StringVar(&workerOptions.ClusterAddr, "cluster-addr", "", "Cluster Orchestrator host or HTTP(S) URL (required with --yes)")

	var rootDevOverrides, clusterDevOverrides []string
	devCommand := &cobra.Command{
		Use:   "dev [version]",
		Short: "Install a development setup of Oakestra on a single node: root orchestrator, cluster orchestrator, and worker",
		Args:  cobra.MaximumNArgs(1),
		RunE: runInstall(func(ctx context.Context, version string) error {
			rootDevOptions := root.Options{
				Version:   version,
				RootAddr:  "127.0.0.1",
				Overrides: rootDevOverrides,
			}
			clusterDevOptions := cluster.Options{
				Version:     version,
				RootAddr:    "127.0.0.1",
				ClusterAddr: "127.0.0.1",
				Name:        "development",
				Location:    "48.1489,11.5681,1000",
				Overrides:   clusterDevOverrides,
			}
			workerDevOptions := worker.Options{
				Version:     version,
				ClusterAddr: "127.0.0.1",
			}

			if err := root.Install(ctx, logger, rootDevOptions, autoConfirm); err != nil {
				return err
			}
			if err := cluster.Install(ctx, logger, clusterDevOptions, autoConfirm); err != nil {
				return err
			}
			return worker.Install(ctx, logger, workerDevOptions, autoConfirm)
		}),
	}
	devCommand.Flags().StringArrayVar(&rootDevOverrides, "root-override", nil, "Root Compose override filename from the selected release (repeatable)")
	devCommand.Flags().StringArrayVar(&clusterDevOverrides, "cluster-override", nil, "Cluster Compose override filename from the selected release (repeatable)")

	command.AddCommand(rootCommand, clusterCommand, workerCommand, devCommand)
	return command.ExecuteContext(ctx)
}
