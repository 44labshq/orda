package orda

import (
	"log/slog"
	"os"
)

// newDefaultLogger returns the logger an App uses when Config.Logger is nil:
// JSON on stdout, at info level.
func newDefaultLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, nil))
}
