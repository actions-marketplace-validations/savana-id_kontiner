package cluster

import (
	"fmt"
	"regexp"
)

// nodeNameRE is an RFC 1123 subdomain in lowercase: labels of letters,
// digits and dashes joined by dots. It never contains a path separator or
// "..", so a node name is safe inside file names such as pending-<node>.key.
var nodeNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// ValidateNodeName reports whether name is a legal node name.
func ValidateNodeName(name string) error {
	if len(name) > 253 || !nodeNameRE.MatchString(name) {
		return fmt.Errorf("invalid node name %q: use lowercase letters, digits, dashes and dots (RFC 1123, at most 253 chars)", name)
	}
	return nil
}
