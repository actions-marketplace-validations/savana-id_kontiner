package sdk_test

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/savana-id/kontiner/sdk"
)

// Apply a Box manifest and wait for its rollout, as a deploy tool would.
// The credentials are a deployer identity from `kt master user create
// ci --role deployer`.
func Example_applyAndWait() {
	cfg, err := sdk.ConfigFromFiles("https://203.0.113.10:6443",
		"/etc/kontiner/ci/ca.crt", "/etc/kontiner/ci/client.crt", "/etc/kontiner/ci/client.key")
	if err != nil {
		log.Fatal(err)
	}
	c, err := sdk.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	manifest, err := os.ReadFile("shop.yaml")
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// A key derived from the commit makes a re-run of the same deploy
	// return the same operation instead of applying again.
	res, err := c.Apply(ctx, manifest, sdk.ApplyOptions{IdempotencyKey: "shop-" + os.Getenv("GITHUB_SHA")})
	var ae *sdk.APIError
	switch {
	case errors.Is(err, sdk.ErrInvalid) && errors.As(err, &ae):
		for _, p := range ae.Problems {
			fmt.Println("manifest:", p)
		}
		os.Exit(1)
	case errors.Is(err, sdk.ErrConflict):
		log.Fatal("another operation runs on this Box: ", err)
	case err != nil:
		log.Fatal(err)
	}
	res, err = c.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{
		OnChange: func(r *sdk.Result) { fmt.Println("operation", r.OperationID, r.Phase) },
	})
	if errors.Is(err, context.DeadlineExceeded) {
		log.Fatalf("still %s after 10m; it keeps running on the master", res.Phase)
	}
	if err != nil {
		log.Fatal(err)
	}
	if res.Phase != sdk.PhaseSucceeded {
		log.Fatalf("rollout %s: %s", res.Phase, res.Reason)
	}
}

// The main loop of a plugin that owns a kind (here Backup): it runs in its
// plugin Box with apiAccess scope objects, and sdk.InCluster uses the
// identity the worker mounts. Watch hands it the full list of Backup
// objects in every Box at the start, after each change, and at least every
// 25 seconds, so it only has to make the world match the list.
func Example_watchPluginKind() {
	c, err := sdk.InCluster()
	if err != nil {
		log.Fatal(err)
	}
	type backupSpec struct {
		Volume string `json:"volume"`
		Keep   int    `json:"keep"`
	}
	err = c.Watch(context.Background(), "Backup", func(list *sdk.ObjectList) error {
		for _, o := range list.Items {
			var spec backupSpec
			if err := o.DecodeSpec(&spec); err != nil {
				continue // the master validated it against the kind's schema
			}
			// ... schedule or update the backup of o.Box's spec.Volume ...
			status := map[string]any{"phase": "Scheduled", "volume": spec.Volume}
			if err := c.SetObjectStatus(context.Background(), "Backup", o.Box, o.Name, status, o.Revision); err != nil {
				log.Printf("status of %s/%s: %v", o.Box, o.Name, err)
			}
		}
		// ... and stop the backups whose objects are no longer listed.
		return nil
	})
	log.Fatal(err)
}
