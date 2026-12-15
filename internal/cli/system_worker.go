package cli

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"runtime"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/version"
)

func runMasterJoinSystemWorker(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt master join-system-worker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	masterDir := fs.String("data-dir", "/var/lib/kontiner-master", "master data directory")
	workerDir := fs.String("worker-data-dir", "/var/lib/kontiner-system-worker", "dedicated worker data directory")
	server := fs.String("server", "https://127.0.0.1:8443", "HTTPS master URL reachable from the dedicated worker")
	cpu := fs.String("cpu", "", "allocatable CPU for the dedicated worker")
	memory := fs.String("memory", "", "allocatable memory for the dedicated worker")
	storeOpts := etcdFlags(fs)
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || !filepath.IsAbs(*masterDir) || !filepath.IsAbs(*workerDir) ||
		filepath.Clean(*masterDir) == filepath.Clean(*workerDir) || filepath.Clean(*workerDir) == "/" {
		fmt.Fprintln(stderr, "use distinct absolute master and system worker data directories")
		return 2
	}
	resources, err := allocatable(*cpu, *memory)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	opts, err := storeOpts()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	m, err := master.OpenAuthority(*masterDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	node := cluster.Node{Arch: runtime.GOARCH, Allocatable: resources, AgentVersion: version.Version}
	err = agent.JoinSystemWorker(agent.JoinOptions{DataDir: *workerDir, Server: *server, CAPEM: m.CA.CertPEM()},
		func(csr []byte) ([]byte, error) { return m.EnrollSystemWorker(opts, csr, node) })
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "%s is enrolled in %s\n", cluster.SystemWorkerName, *server)
	return 0
}
