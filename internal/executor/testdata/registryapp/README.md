# registryapp

A minimal OCI registry (go-containerregistry on `:5000`, blobs in `/var/lib/registry`). `TestRegistrySmoke` builds it statically into an image to stand in for the Distribution registry image, which the test cannot download. Not part of any shipped binary.
