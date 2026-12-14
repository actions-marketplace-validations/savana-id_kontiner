// Command registryapp is a minimal OCI registry for the registry smoke test
// (TestRegistrySmoke): go-containerregistry's registry on :5000 with blobs
// stored under /var/lib/registry. It stands in for the Distribution image,
// which the test cannot download.
package main

import (
	"log"
	"net/http"
	"os"

	"github.com/google/go-containerregistry/pkg/registry"
)

func main() {
	dir := "/var/lib/registry/blobs"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Fatal(err)
	}
	h := registry.New(registry.WithBlobHandler(registry.NewDiskBlobHandler(dir)))
	log.Fatal(http.ListenAndServe(":5000", h))
}
