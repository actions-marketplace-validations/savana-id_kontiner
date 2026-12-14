package cluster

import (
	"strings"
	"testing"
)

func TestValidateNodeName(t *testing.T) {
	for _, ok := range []string{"w1", "worker-1", "node.lab.example", "a", strings.Repeat("a", 63)} {
		if err := ValidateNodeName(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "../x", "a/b", "..", ".a", "a.", "a..b", "-a", "a-", "W1", "a b", "a\x00",
		strings.Repeat("a", 64), strings.Repeat("a.", 127) + "a"} {
		if err := ValidateNodeName(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
