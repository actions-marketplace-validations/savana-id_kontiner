// Package image models OCI image references and a content-addressed local
// cache of image rootfs keyed by digest. Workers resolve tags to digests at
// apply time and keep one cached rootfs per digest.
package image

import (
	"fmt"
	"regexp"
	"strings"
)

// Digest is a content digest such as sha256:<hex>.
type Digest struct {
	Algorithm string
	Hex       string
}

var hexRE = regexp.MustCompile(`^[a-f0-9]+$`)

// ParseDigest parses and validates a digest of the form algorithm:hex.
func ParseDigest(s string) (Digest, error) {
	algo, hex, ok := strings.Cut(s, ":")
	if !ok {
		return Digest{}, fmt.Errorf("invalid digest %q: missing algorithm separator", s)
	}
	var want int
	switch algo {
	case "sha256":
		want = 64
	case "sha512":
		want = 128
	default:
		return Digest{}, fmt.Errorf("invalid digest %q: unsupported algorithm %q", s, algo)
	}
	if len(hex) != want {
		return Digest{}, fmt.Errorf("invalid digest %q: %s hex must be %d chars, got %d", s, algo, want, len(hex))
	}
	if !hexRE.MatchString(hex) {
		return Digest{}, fmt.Errorf("invalid digest %q: hex must be lowercase [a-f0-9]", s)
	}
	return Digest{Algorithm: algo, Hex: hex}, nil
}

// String renders the digest as algorithm:hex.
func (d Digest) String() string {
	if d.IsZero() {
		return ""
	}
	return d.Algorithm + ":" + d.Hex
}

// IsZero reports whether the digest is unset.
func (d Digest) IsZero() bool { return d.Algorithm == "" }
