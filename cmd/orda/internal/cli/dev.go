package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"github.com/44labshq/orda/cmd/orda/internal/generator"

	"github.com/spf13/cobra"
)

// airRelease is the Air release that orda dev's install hint names, so every
// machine that follows it gets the same one.
const airRelease = "github.com/air-verse/air@v1.68.0"

func newDevCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "dev [-- application arguments]",
		Short: "Run the app with hot reload (requires air)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := os.Stat("go.mod"); err != nil {
				return fmt.Errorf("orda dev must run from a project root containing go.mod: %w", err)
			}

			airPath, err := exec.LookPath("air")
			if err != nil {
				cmd.PrintErrln("air is not installed. Install it with:")
				cmd.PrintErrln()
				cmd.PrintErrln("  go install " + airRelease)
				cmd.PrintErrln()
				return errors.New("air not found in PATH")
			}

			if err := generator.EnsureAirConfig(cmd.OutOrStdout(), "."); err != nil {
				return err
			}

			// Air reads its own flags up to --, and passes what follows to
			// the app.
			airArgs := []string{"-c", generator.AirConfigFile}
			if len(args) > 0 {
				airArgs = append(append(airArgs, "--"), args...)
			}
			// On Ctrl-C, Air stops the app, which may take a while. orda waits
			// for that, unless a second Ctrl-C ends it.
			interrupted, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			context.AfterFunc(interrupted, stop)

			airCmd := exec.CommandContext(interrupted, airPath, airArgs...)
			// A terminal interrupts Air as well, but a process manager may
			// signal only orda. Air ignores a second interrupt.
			airCmd.Cancel = func() error {
				_ = airCmd.Process.Signal(os.Interrupt)
				return os.ErrProcessDone // Run then returns what Air exits with
			}
			airCmd.Stdin = cmd.InOrStdin()
			airCmd.Stdout = cmd.OutOrStdout()
			airCmd.Stderr = cmd.ErrOrStderr()
			if err := airCmd.Run(); err != nil {
				return fmt.Errorf("run Air: %w", err)
			}

			return nil
		},
	}
}
