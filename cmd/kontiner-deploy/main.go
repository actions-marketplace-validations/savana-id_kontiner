// Command kontiner-deploy is the entry point of the kontiner-deploy GitHub
// Action. See internal/ghaction.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/savana-id/kontiner/internal/ghaction"
)

func main() {
	env := ghaction.Env{
		OutputFile:  os.Getenv("GITHUB_OUTPUT"),
		SummaryFile: os.Getenv("GITHUB_STEP_SUMMARY"),
		TempDir:     os.Getenv("RUNNER_TEMP"),
		Log:         os.Stdout,
	}
	in, err := ghaction.ReadInputs(os.Getenv)
	if err != nil {
		os.Exit(ghaction.Fail(env, err.Error()).ExitCode)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(ghaction.Run(ctx, in, env, ghaction.ExecRunner).ExitCode)
}
