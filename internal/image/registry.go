package image

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/klauspost/compress/zstd"
)

// Registry resolves and fetches images from an OCI registry (CNCF
// Distribution) over HTTPS. It satisfies Resolver and Fetcher.
type Registry struct {
	// Keychain supplies pull credentials; nil pulls anonymously.
	Keychain authn.Keychain
	// Transport is the base HTTP transport (nil = http.DefaultTransport).
	// Every request through it is forced to HTTPS.
	Transport http.RoundTripper
	// MaxBytes caps an image's unpacked regular files (0 = default).
	MaxBytes int64
	// Shift owns unpacked files by the worker's user namespace range. A
	// cache must hold rootfs unpacked with one shift only.
	Shift *IDShift
}

// httpsOnly upgrades every request to HTTPS. For registries on private,
// loopback, and .local addresses go-containerregistry tries HTTPS and plain
// HTTP and keeps whichever answers, so anything answering HTTP there (a
// misconfigured server, or an attacker blocking 443) would receive pull
// credentials and serve image bytes in clear text. Kontiner's registry is
// always HTTPS.
type httpsOnly struct{ base http.RoundTripper }

func (t httpsOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" {
		if req.URL.Scheme != "http" {
			return nil, fmt.Errorf("registry: refusing %s URL", req.URL.Scheme)
		}
		req = req.Clone(req.Context())
		req.URL.Scheme = "https"
	}
	return t.base.RoundTrip(req)
}

func (r Registry) options(ctx context.Context) []remote.Option {
	base := r.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	kc := r.Keychain
	if kc == nil {
		kc = authn.NewMultiKeychain() // anonymous
	}
	return []remote.Option{remote.WithContext(ctx), remote.WithTransport(httpsOnly{base}), remote.WithAuthFromKeychain(kc)}
}

// nameRef turns a Kontiner reference into a registry reference, pinned to
// dig when given. A reference must name its registry host: there is no
// implicit public default.
func nameRef(ref Reference, dig Digest) (name.Reference, error) {
	if ref.Domain == "" {
		return nil, fmt.Errorf("image %s names no registry host (use host/repository)", ref)
	}
	if !dig.IsZero() {
		return name.NewDigest(ref.Name()+"@"+dig.String(), name.StrictValidation)
	}
	return name.NewTag(ref.Name()+":"+ref.Tag, name.StrictValidation)
}

// image fetches the manifest for nref and, for an index, the image for plat.
// The image's config must declare plat.
func (r Registry) image(ctx context.Context, nref name.Reference, plat Platform) (v1.Image, error) {
	desc, err := remote.Get(nref, r.options(ctx)...)
	if err != nil {
		return nil, err
	}
	if d, ok := nref.(name.Digest); ok && desc.Digest.String() != d.DigestStr() {
		return nil, fmt.Errorf("registry returned manifest %s for %s", desc.Digest, d.DigestStr())
	}
	var img v1.Image
	switch {
	case desc.MediaType.IsIndex():
		idx, err := desc.ImageIndex()
		if err != nil {
			return nil, err
		}
		im, err := idx.IndexManifest()
		if err != nil {
			return nil, err
		}
		var pick *v1.Descriptor
		for i, m := range im.Manifests {
			if m.Platform != nil && matches(plat, m.Platform.OS, m.Platform.Architecture, m.Platform.Variant) && m.MediaType.IsImage() {
				pick = &im.Manifests[i]
				break
			}
		}
		if pick == nil {
			return nil, fmt.Errorf("image index has no manifest for %s", plat)
		}
		if img, err = idx.Image(pick.Digest); err != nil {
			return nil, err
		}
	case desc.MediaType.IsImage():
		if img, err = desc.Image(); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported manifest media type %s", desc.MediaType)
	}
	if err := checkPlatform(img, plat); err != nil {
		return nil, err
	}
	return img, nil
}

// checkPlatform checks the image config's platform. An index entry already
// matched the variant; a config that leaves it out does not contradict it.
func checkPlatform(img v1.Image, plat Platform) error {
	cf, err := img.ConfigFile()
	if err != nil {
		return fmt.Errorf("image config: %w", err)
	}
	if cf.OS != plat.OS || cf.Architecture != plat.Arch || (plat.Variant != "" && cf.Variant != "" && cf.Variant != plat.Variant) {
		return fmt.Errorf("image is for %s/%s, this worker is %s", cf.OS, cf.Architecture, plat)
	}
	return nil
}

// matches compares a platform; a worker without a variant accepts any.
func matches(want Platform, os, arch, variant string) bool {
	return os == want.OS && arch == want.Arch && (want.Variant == "" || variant == want.Variant)
}

// Resolve returns the digest of the platform image a tag points to.
func (r Registry) Resolve(ctx context.Context, ref Reference, plat Platform) (Digest, error) {
	nref, err := nameRef(ref, Digest{})
	if err != nil {
		return Digest{}, err
	}
	img, err := r.image(ctx, nref, plat)
	if err != nil {
		return Digest{}, err
	}
	h, err := img.Digest()
	if err != nil {
		return Digest{}, err
	}
	return ParseDigest(h.String())
}

// Fetch unpacks the image pinned by dig into rootfsDir. Each layer's
// compressed bytes are checked against its digest and its uncompressed bytes
// against the config's diff ID before Fetch succeeds; the caller discards
// rootfsDir on error.
func (r Registry) Fetch(ctx context.Context, ref Reference, dig Digest, plat Platform, rootfsDir string) (Config, error) {
	nref, err := nameRef(ref, dig)
	if err != nil {
		return Config{}, err
	}
	img, err := r.image(ctx, nref, plat)
	if err != nil {
		return Config{}, err
	}
	return unpackImage(img, rootfsDir, r.MaxBytes, r.Shift)
}

// unpackImage extracts every layer of img into rootfsDir, verifying each
// layer's digest and diff ID, and returns the run config.
func unpackImage(img v1.Image, rootfsDir string, maxBytes int64, shift *IDShift) (Config, error) {
	cf, err := img.ConfigFile()
	if err != nil {
		return Config{}, err
	}
	layers, err := img.Layers()
	if err != nil {
		return Config{}, err
	}
	if len(layers) != len(cf.RootFS.DiffIDs) {
		return Config{}, fmt.Errorf("image has %d layers but %d diff IDs", len(layers), len(cf.RootFS.DiffIDs))
	}
	u, err := NewUnpacker(rootfsDir)
	if err != nil {
		return Config{}, err
	}
	defer u.Close()
	u.MaxBytes, u.Shift = maxBytes, shift
	if err := u.InitRoot(); err != nil {
		return Config{}, err
	}
	for i, l := range layers {
		ld, err := l.Digest()
		if err != nil {
			return Config{}, err
		}
		if err := applyLayer(u, l, ld, cf.RootFS.DiffIDs[i]); err != nil {
			return Config{}, fmt.Errorf("layer %s: %w", ld, err)
		}
	}
	c := cf.Config
	return Config{Entrypoint: c.Entrypoint, Cmd: c.Cmd, Env: c.Env, WorkingDir: c.WorkingDir, User: c.User}, nil
}

func applyLayer(u *Unpacker, l v1.Layer, digest, diffID v1.Hash) error {
	if digest.Algorithm != "sha256" || diffID.Algorithm != "sha256" {
		return fmt.Errorf("unsupported digest algorithm %s/%s", digest.Algorithm, diffID.Algorithm)
	}
	rc, err := l.Compressed()
	if err != nil {
		return err
	}
	defer rc.Close()
	ch := sha256.New()
	compressed := io.TeeReader(rc, ch)
	plain, closeFn, err := decompress(compressed)
	if err != nil {
		return err
	}
	defer closeFn()
	uh := sha256.New()
	tee := io.TeeReader(plain, uh)
	if err := u.Apply(tee); err != nil {
		return err
	}
	// Hash everything, including tar padding and trailing bytes, before
	// comparing digests.
	if _, err := io.Copy(io.Discard, tee); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, compressed); err != nil {
		return err
	}
	if err := check("diff ID", uh, diffID); err != nil {
		return err
	}
	return check("digest", ch, digest)
}

func check(what string, h hash.Hash, want v1.Hash) error {
	if got := hex.EncodeToString(h.Sum(nil)); got != want.Hex {
		return fmt.Errorf("%s mismatch: got sha256:%s, want %s", what, got, want)
	}
	return nil
}

// decompress detects gzip, zstd, or an uncompressed tar by magic bytes.
func decompress(r io.Reader) (io.Reader, func(), error) {
	br := bufio.NewReader(r)
	magic, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, nil, err
	}
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		zr, err := gzip.NewReader(br)
		if err != nil {
			return nil, nil, err
		}
		return zr, func() { zr.Close() }, nil
	case len(magic) == 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		zr, err := zstd.NewReader(br)
		if err != nil {
			return nil, nil, err
		}
		return zr, zr.Close, nil
	default:
		return br, func() {}, nil
	}
}

// StaticKeychain holds pull credentials per registry host (host[:port]).
type StaticKeychain map[string]authn.AuthConfig

// Resolve returns the credentials for res, or anonymous access.
func (k StaticKeychain) Resolve(res authn.Resource) (authn.Authenticator, error) {
	if c, ok := k[res.RegistryStr()]; ok {
		return authn.FromConfig(c), nil
	}
	return authn.Anonymous, nil
}
