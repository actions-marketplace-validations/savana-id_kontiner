package image

import (
	"errors"
	"fmt"
	"os"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// Importer adds an image to the cache from a local file, without a
// registry: how a worker gets the images it needs before any registry runs
// (the registry's own image). Layers are verified like a pull.
type Importer struct {
	Cache    Cache
	MaxBytes int64
	Shift    *IDShift
}

// Import reads an OCI image layout directory (`skopeo copy docker://… oci:DIR`)
// or a `docker save` archive, picks the image for plat, and caches it. It
// returns the image's manifest digest: pin workloads to image@<digest> so
// they start from the cache without contacting a registry. For an OCI layout
// that digest is the one the registry serves; a `docker save` archive has no
// registry manifest, so its digest is computed locally.
func (im Importer) Import(path string, plat Platform) (Digest, error) {
	img, err := openLocal(path, plat)
	if err != nil {
		return Digest{}, err
	}
	if err := checkPlatform(img, plat); err != nil {
		return Digest{}, err
	}
	h, err := img.Digest()
	if err != nil {
		return Digest{}, err
	}
	dig, err := ParseDigest(h.String())
	if err != nil {
		return Digest{}, err
	}
	if im.Cache.Has(dig) {
		return dig, nil
	}
	st, err := im.Cache.Stage()
	if err != nil {
		return Digest{}, err
	}
	cfg, err := unpackImage(img, st.RootfsDir(), im.MaxBytes, im.Shift)
	if err == nil {
		err = st.SaveConfig(cfg)
	}
	if err != nil {
		st.Discard()
		return Digest{}, fmt.Errorf("import %s: %w", path, err)
	}
	if err := st.Commit(dig); err != nil {
		return Digest{}, fmt.Errorf("import %s: %w", path, err)
	}
	return dig, nil
}

func openLocal(path string, plat Platform) (v1.Image, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		img, err := tarball.ImageFromPath(path, nil)
		if err != nil {
			return nil, fmt.Errorf("%s: not a docker save archive with one image (for an OCI layout, pass its directory): %w", path, err)
		}
		return img, nil
	}
	idx, err := layout.ImageIndexFromPath(path)
	if err != nil {
		return nil, fmt.Errorf("%s: not an OCI image layout: %w", path, err)
	}
	return pickImage(idx, plat, 0)
}

// pickImage finds the image for plat in an index, following nested indexes
// (an OCI layout's index.json usually points at the image's own index). An
// entry without a platform is accepted when its config matches.
func pickImage(idx v1.ImageIndex, plat Platform, depth int) (v1.Image, error) {
	if depth > 2 {
		return nil, errors.New("image indexes nested too deep")
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	var found []v1.Image
	for _, m := range im.Manifests {
		if m.Platform != nil && !matches(plat, m.Platform.OS, m.Platform.Architecture, m.Platform.Variant) {
			continue
		}
		switch {
		case m.MediaType.IsIndex():
			child, err := idx.ImageIndex(m.Digest)
			if err != nil {
				return nil, err
			}
			if img, err := pickImage(child, plat, depth+1); err == nil {
				found = append(found, img)
			}
		case m.MediaType.IsImage():
			img, err := idx.Image(m.Digest)
			if err != nil {
				return nil, err
			}
			if checkPlatform(img, plat) == nil {
				found = append(found, img)
			}
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("no image for %s", plat)
	case 1:
		return found[0], nil
	}
	// Several entries (several tags of one image) are fine when they are the
	// same image.
	first, _ := found[0].Digest()
	for _, img := range found[1:] {
		if d, _ := img.Digest(); d != first {
			return nil, fmt.Errorf("the layout holds %d different images for %s; import a layout with one", len(found), plat)
		}
	}
	return found[0], nil
}
