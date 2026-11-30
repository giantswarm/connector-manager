// Package cmd holds the connector-manager CLI.
package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/giantswarm/mcp-toolkit/telemetry/logging"
	"github.com/spf13/cobra"

	"github.com/giantswarm/connector-manager/internal/buildinfo"
)

// build is the running binary's identity: the release version, the commit
// and the build time, resolved by main from the ldflags values and the Go
// build info.
var build = buildinfo.Info{Version: buildinfo.DevVersion, Commit: buildinfo.UnknownCommit, Date: buildinfo.UnknownDate}

// SetBuild records the build identity the commands report.
func SetBuild(b buildinfo.Info) { build = b }

func newRootCmd() (*cobra.Command, func()) {
	var verbose bool
	var shutdown logging.Shutdown
	var budget *shutdownBudget
	root := &cobra.Command{
		Use:   "connector-manager",
		Short: "Connector management service for the Agent Platform",
		Long: `connector-manager is the author of the connectors muster serves (muster
MCPServers): it creates, changes, suspends, restarts and deletes them as the
person who calls it, live (mode apply) or through a pull request in the
repository Flux applies them from (mode commit). It serves REST/JSON for the
portal and MCP tools for muster.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(command *cobra.Command, _ []string) error {
			timeout := defaultShutdownTimeout
			if command.Flags().Lookup("shutdown-timeout") != nil {
				var err error
				timeout, err = command.Flags().GetDuration("shutdown-timeout")
				if err != nil {
					return err
				}
			}
			var err error
			budget, err = newShutdownBudget(command.Context(), timeout)
			if err != nil {
				return err
			}
			command.SetContext(context.WithValue(command.Context(), shutdownBudgetKey{}, budget))
			level := slog.LevelInfo
			if verbose {
				level = slog.LevelDebug
			}
			options := []logging.Option{
				logging.WithFormat(logging.FormatText), logging.WithLevel(level),
				logging.WithServiceName("connector-manager"), logging.WithServiceVersion(build.Version),
			}
			if os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_LOGS_EXPORTER") != "" {
				options = append(options, logging.WithStderrMirror())
			}
			logger, flush, err := logging.Init(command.Context(), options...)
			if err != nil {
				return fmt.Errorf("logging: %w", err)
			}
			shutdown = flush
			slog.SetDefault(logger)
			return nil
		},
	}
	root.PersistentFlags().BoolVarP(&verbose, "verbose", "v", false, "Enable debug logging")
	root.Version = build.Version
	root.SetVersionTemplate("connector-manager version {{.Version}}\n")
	root.AddCommand(newServeCmd(), newVersionCmd())
	return root, func() {
		if budget != nil {
			defer budget.Close()
		}
		if shutdown != nil {
			flushContext, cancel := context.WithTimeout(budget.Context(), 5*time.Second)
			defer cancel()
			if err := shutdown(flushContext); err != nil {
				slog.Warn("flushing logs", "error", err)
			}
		}
	}
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Run: func(cmd *cobra.Command, _ []string) {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "connector-manager version %s\n  commit: %s\n  built:  %s\n", build.Version, build.Commit, build.Date)
		},
	}
}

// Execute runs the CLI.
func Execute() {
	root, shutdown := newRootCmd()
	err := root.Execute()
	shutdown()
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}
