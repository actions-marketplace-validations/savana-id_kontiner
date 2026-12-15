package main

import (
	"fmt"
	"os"

	"github.com/savana-id/kontiner/internal/cli"
	"github.com/savana-id/kontiner/internal/secretenv"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == secretenv.Command {
		if err := secretenv.Run(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
