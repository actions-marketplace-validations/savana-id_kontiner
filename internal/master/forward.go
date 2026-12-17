package master

import (
	"fmt"
	"sort"
)

type ForwardTargets struct {
	Box  string   `json:"box"`
	Port int      `json:"port"`
	IDs  []string `json:"ids"`
}

// ForwardTargets resolves one snapshot, using the same readiness and rollout
// checks as Service routing. Explicit instance IDs also allow debugging before readiness.
func (m *Master) ForwardTargets(kind, name, box string, port int) (ForwardTargets, error) {
	var result ForwardTargets
	if port < 1 || port > 65535 || name == "" {
		return result, fmt.Errorf("invalid target or port")
	}
	s, err := m.snapshot()
	if err != nil {
		return result, err
	}
	if kind == "instance" {
		if a, ok := s.all[name]; ok && (box == "" || box == a.Box) && !a.Stop {
			return ForwardTargets{a.Box, port, []string{name}}, nil
		}
		return result, fmt.Errorf("instance %s not found or stopping", name)
	}
	for _, rec := range s.boxes {
		if box != "" && rec.Name != box {
			continue
		}
		workload := ""
		target := port
		switch kind {
		case "service":
			for _, sv := range rec.Bundle.Services {
				if sv.Name == name {
					workload = sv.Spec.Workload
					target = sv.Spec.TargetPort
					if sv.Spec.Port != port {
						target = 0
					}
				}
			}
		case "workload":
			for _, w := range rec.Bundle.Workloads {
				if w.Name == name {
					workload = name
				}
			}
		default:
			return result, fmt.Errorf("unknown target kind %q", kind)
		}
		if workload == "" {
			continue
		}
		if result.Box != "" {
			return result, fmt.Errorf("multiple Boxes contain %s/%s; specify --box", kind, name)
		}
		result.Box, result.Port = rec.Name, target
		for _, a := range s.all {
			if a.Box == rec.Name && a.Workload == workload && !a.Stop && rec.current(a) && ready(a, s.nodes) {
				result.IDs = append(result.IDs, a.InstanceID)
			}
		}
	}
	if result.Box == "" {
		return result, fmt.Errorf("%s/%s not found", kind, name)
	}
	if result.Port == 0 {
		return result, fmt.Errorf("service %s does not expose port %d", name, port)
	}
	if len(result.IDs) == 0 {
		return result, fmt.Errorf("no ready instances for %s/%s", kind, name)
	}
	sort.Strings(result.IDs)
	return result, nil
}
