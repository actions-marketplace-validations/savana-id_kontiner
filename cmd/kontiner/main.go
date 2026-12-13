package main

import (
	"fmt"
	"os"
)

const usage = `Kontiner manages Linux container workloads.

Usage:
  kontiner help    Show this help
`

func main() {
	switch {
	case len(os.Args) == 1:
		fmt.Print(usage)
	case len(os.Args) == 2 && (os.Args[1] == "help" || os.Args[1] == "--help" || os.Args[1] == "-h"):
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "Unknown arguments: %q\nRun kontiner help for usage.\n", os.Args[1:])
		os.Exit(2)
	}
}
