package cli

import (
	"fmt"
	"path"

	"github.com/44labshq/orda/cmd/orda/internal/generator"

	"github.com/spf13/cobra"
)

func newDecoupleCommand() *cobra.Command {
	var cfg generator.DecoupleConfig
	cmd := &cobra.Command{
		Use:     "dec <module>",
		Aliases: []string{"decouple", "d"},
		Short:   "Scaffold a standalone service project from a module",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			moduleName := args[0]
			modPath, err := projectModulePath()
			if err != nil {
				return err
			}
			generator.WarnAboutOtherRelease(cmd.ErrOrStderr(), ".")

			if cfg.ModulePath == "" {
				if err := cfg.Check(moduleName); err != nil {
					return err
				}
				prompt := fmt.Sprintf("Go module path for the %s service (e.g. %s): ", moduleName, exampleServicePath(modPath, moduleName))
				if cfg.ModulePath, err = promptModulePath(cmd, prompt); err != nil {
					return err
				}
			}
			finishOnInterrupt()
			return generator.DecoupleModule(cmd.OutOrStdout(), moduleName, modPath, cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.ModulePath, "module", "", "Go module path of the new service (e.g. github.com/you/order-service)")
	cmd.Flags().StringVar(&cfg.Output, "output", "", "Output path for the new service (default: ./microservices/<module>)")
	cmd.Flags().StringVar(&cfg.Port, "port", ":8081", "Listen address for the standalone service")
	cmd.Flags().StringVar(&cfg.Transport, "transport", "http", "Transport of the new service: http or grpc")
	cmd.Flags().StringVar(&cfg.Router, "router", "", "HTTP router: chi or gin (defaults to .orda.json; must match the source module)")
	cmd.Flags().StringVar(&cfg.LocalOrda, "local", "", "Path to local orda framework (adds replace directives in go.mod)")
	return cmd
}

// exampleServicePath suggests a module path for a service decoupled from the
// project at modPath: a sibling of the project, such as
// github.com/acme/order-service for the order module of github.com/acme/shop.
func exampleServicePath(modPath, module string) string {
	parent := path.Dir(modPath)
	if parent == "." {
		parent = "github.com/you"
	}
	return parent + "/" + module + "-service"
}
