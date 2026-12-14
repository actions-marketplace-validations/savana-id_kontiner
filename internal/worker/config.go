// Package worker implements the Kontiner worker agent: host provisioning,
// data-directory layout, persistent identity, and the agent lifecycle. In
// standalone mode it runs without a master; cluster enrollment is added later.
package worker

// Config holds worker agent configuration.
type Config struct {
	// DataDir is the root of the worker's on-disk state, expected on Btrfs.
	DataDir string
	// NodeName is an optional human-friendly name for the node.
	NodeName string
	// Standalone runs the agent without a master (section 1 runtime).
	Standalone bool
	// MetricsListen is an optional private address for the Prometheus endpoint.
	MetricsListen string
	// AllowNonBtrfs lets a lab or development worker start with its data dir
	// on another filesystem: the btrfs preflight failure becomes a warning.
	// Volumes, snapshots, and moves need Btrfs and will not work.
	AllowNonBtrfs bool
}
