package image

import (
	"context"
	"fmt"
)

// Resolver resolves a reference (possibly a tag) to a concrete digest for a
// platform. A production resolver queries the registry; it is an interface so
// the puller is testable without a registry.
type Resolver interface {
	Resolve(ctx context.Context, ref Reference, plat Platform) (Digest, error)
}

// Fetcher downloads the image for a digest and extracts its rootfs into
// rootfsDir, handling OCI layers and whiteouts and verifying the digest and
// platform.
type Fetcher interface {
	Fetch(ctx context.Context, ref Reference, dig Digest, plat Platform, rootfsDir string) error
}

// Puller resolves and fetches images into a content-addressed cache.
type Puller struct {
	Resolver Resolver
	Fetcher  Fetcher
	Cache    Cache
}

// Ensure makes sure the image's rootfs is cached and returns its digest. It
// resolves a tag to a digest, is a no-op when the rootfs is already cached,
// and cleans up a partial directory if the fetch fails so a later attempt
// starts clean. A reference pinned by digest is fetched without resolving.
func (p Puller) Ensure(ctx context.Context, ref Reference, plat Platform) (Digest, error) {
	dig := ref.Digest
	if dig.IsZero() {
		resolved, err := p.Resolver.Resolve(ctx, ref, plat)
		if err != nil {
			return Digest{}, fmt.Errorf("resolve %s: %w", ref, err)
		}
		dig = resolved
	}

	if p.Cache.Has(dig) {
		return dig, nil
	}

	rootfs, err := p.Cache.EnsureDir(dig)
	if err != nil {
		return Digest{}, err
	}
	if err := p.Fetcher.Fetch(ctx, ref, dig, plat, rootfs); err != nil {
		_ = p.Cache.Remove(dig)
		return Digest{}, fmt.Errorf("fetch %s: %w", dig, err)
	}
	if err := p.Cache.Commit(dig); err != nil {
		_ = p.Cache.Remove(dig)
		return Digest{}, err
	}
	return dig, nil
}
