// The orda command creates orda projects and generates code in them.
//
// Install it with:
//
//	go install github.com/44labshq/orda/cmd/orda@latest
//
// Its commands are:
//
//	orda new <project>            create a project
//	orda gen module <name>        add a module
//	orda gen service <name>       add an application service
//	orda gen transport <module>   add HTTP or gRPC to a module
//	orda gen proto [module]       add a proto file, or regenerate Go code
//	orda dev                      run the app, and restart it on changes
//	orda dec <module>             copy a module into a project of its own
//	orda version                  print the CLI's version
//
// -n, -g and -d are short for new, gen and dec, as in orda -g module user.
// Run a command with --help to see its flags.
package main

import (
	"os"

	"github.com/44labshq/orda/cmd/orda/internal/cli"
)

func main() {
	if err := cli.Execute(); err != nil {
		os.Exit(1)
	}
}
