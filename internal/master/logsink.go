package master

import (
	"slices"
	"strings"

	"github.com/savana-id/kontiner/internal/cluster"
)

// MonitoringBox is the Box kt setup monitoring installs. When it has a
// NodePort Service named LokiService, every worker ships its instances'
// logs to Loki through that port on its own address.
const (
	MonitoringBox = "monitoring"
	LokiService   = "loki"
)

// IngressBox is the Box kt setup traefik installs: the cluster's one
// ingress controller. Its workload IngressWorkload serves every Ingress;
// only it may have Services of type HostPort, and its instances may reach
// the Ingress backends of every Box.
const (
	IngressBox      = "traefik"
	IngressWorkload = "traefik"
)

// SystemBox reports whether a Box belongs to the cluster itself (the
// monitoring stack, the ingress controller, the portal): only operators may read,
// apply, roll back, or delete it, and no deployer identity can be scoped
// to it. System Boxes run on the master's own worker when it has one.
func SystemBox(name string) bool {
	return name == MonitoringBox || name == IngressBox || name == PortalBox || PluginBox(name)
}

// PluginBox identifies the reserved namespace used by declarative installers.
func PluginBox(name string) bool { return strings.HasPrefix(name, "plugin-") }

// Clusters without a dedicated worker keep their existing Box placement.
// Once it is enrolled, an offline dedicated worker never triggers fallback.
func systemPlacement(box string, nodes []cluster.Node) bool {
	return SystemBox(box) && slices.ContainsFunc(nodes, func(n cluster.Node) bool { return n.SystemWorker })
}

// LokiNodePort returns the NodePort of the monitoring Box's Loki Service,
// or 0 when there is none.
func (m *Master) LokiNodePort() (int, error) {
	ports, err := m.nodePorts()
	if err != nil {
		return 0, err
	}
	return ports[MonitoringBox+"/"+LokiService], nil
}
