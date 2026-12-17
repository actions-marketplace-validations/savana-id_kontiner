package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/sdk"
)

type binding struct {
	Path string            `json:"path"`
	Keys map[string]string `json:"keys"` // Secret filename -> Vault field
}

type config struct {
	Box      string             `json:"box"`
	Address  string             `json:"address"`
	Mount    string             `json:"mount"`
	Role     string             `json:"role"`
	Bindings map[string]binding `json:"bindings"`
}

func main() {
	configPath := flag.String("config", "/etc/kontiner-secret-operator/config.json", "plugin configuration")
	vaultCA := flag.String("vault-ca", "", "CA bundle for Vault HTTPS")
	once := flag.Bool("once", false, "reconcile once")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, *configPath, *vaultCA, *once); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func run(ctx context.Context, path, caPath string, once bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var cfg config
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields()
	if err = d.Decode(&cfg); err != nil {
		return errors.New("invalid operator configuration")
	}
	if err = cfg.validate(); err != nil {
		return err
	}
	c, err := sdk.InCluster()
	if err != nil {
		return err
	}
	tc, err := sdk.InClusterTLS("/run/kontiner")
	if err != nil {
		return err
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		roots = x509.NewCertPool()
	}
	if caPath != "" {
		pem, err := os.ReadFile(caPath)
		if err != nil {
			return err
		}
		if !roots.AppendCertsFromPEM(pem) {
			return errors.New("invalid Vault CA bundle")
		}
	}
	tc.RootCAs = roots
	v := newVault(cfg, tc)
	if once {
		return reconcile(ctx, cfg, c, v)
	}
	delay := 20 * time.Second
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			err := reconcile(ctx, cfg, c, v)
			if err == nil {
				delay = 20 * time.Second
			} else {
				log.Printf("secret sync delayed: target_box=%s %v", cfg.Box, err)
				delay = min(2*delay, time.Minute)
			}
			timer.Reset(delay)
		}
	}
}

type secretAPI interface {
	SecretBindings(context.Context, string) ([]sdk.SecretBinding, error)
	PutSecret(context.Context, string, string, sdk.SecretUpdate) (sdk.SecretMetadata, error)
}

func reconcile(ctx context.Context, cfg config, c secretAPI, v *vault) error {
	refs, err := c.SecretBindings(ctx, cfg.Box)
	if err != nil {
		return errors.New("cannot read declared Secret bindings from Kontiner")
	}
	var errs []error
	for _, ref := range refs {
		b, ok := cfg.Bindings[ref.Name]
		if ref.VaultPath != nil {
			rel := *ref.VaultPath
			if rel == "" {
				rel = ref.Name
			}
			if !labelRE.MatchString(ref.Name) || !validRelativePath(rel) {
				errs = append(errs, fmt.Errorf("%s: invalid Vault reference", ref.Name))
				continue
			}
			b = binding{Path: "kontiner/" + cfg.Box + "/" + rel}
		} else if !ok {
			continue
		}
		data, version, err := v.read(ctx, b.Path)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ref.Name, err))
			continue
		}
		spec, _ := json.Marshal(b)
		sum := sha256.Sum256(append([]byte(cfg.Address+"/"+cfg.Mount+"/"), spec...))
		source := hex.EncodeToString(sum[:])
		if ref.Current != nil && ref.Current.Source == source && ref.Current.SourceVersion >= version {
			continue
		}
		values := map[string][]byte{}
		fields := b.Keys
		if ref.VaultPath != nil {
			fields = map[string]string{}
			for k := range data {
				fields[k] = k
			}
		}
		for key, field := range fields {
			var value string
			raw, found := data[field]
			if !keyRE.MatchString(key) || !found || len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &value) != nil {
				errs = append(errs, fmt.Errorf("%s: a mapped Vault field is missing or is not a string", ref.Name))
				break
			}
			values[key] = []byte(value)
		}
		if len(values) != len(fields) {
			continue
		}
		if _, err := c.PutSecret(ctx, cfg.Box, ref.Name, sdk.SecretUpdate{Values: values, Source: source, SourceVersion: version}); err != nil {
			errs = append(errs, fmt.Errorf("%s: Kontiner rejected the Secret update", ref.Name))
			continue
		}
		log.Printf("secret sync applied: target_box=%s version=%d", cfg.Box, version)
	}
	if ca, ok := c.(configAPI); ok {
		errs = append(errs, reconcileConfigs(ctx, cfg, ca, v))
	}
	return errors.Join(errs...)
}

// configAPI syncs ExternalConfigs: plain-text Box Configs kept in Vault.
type configAPI interface {
	ConfigBindings(context.Context, string) ([]sdk.ConfigBinding, error)
	PutConfig(context.Context, string, string, sdk.BoxConfigUpdate) (sdk.BoxConfigMetadata, error)
}

// reconcileConfigs copies each ExternalConfig of the Box from
// kontiner/BOX/VAULTPATH: every string field becomes a key. Kontiner rolls
// out the workloads using a Config when its contents change.
func reconcileConfigs(ctx context.Context, cfg config, c configAPI, v *vault) error {
	refs, err := c.ConfigBindings(ctx, cfg.Box)
	var ae *sdk.APIError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return nil // a master without Configs, or the Box is gone
	}
	if err != nil {
		return errors.New("cannot read declared Config bindings from Kontiner")
	}
	var errs []error
	for _, ref := range refs {
		if !labelRE.MatchString(ref.Name) || !validRelativePath(ref.VaultPath) {
			errs = append(errs, fmt.Errorf("config %s: invalid Vault reference", ref.Name))
			continue
		}
		path := "kontiner/" + cfg.Box + "/" + ref.VaultPath
		data, version, err := v.read(ctx, path)
		if err != nil {
			errs = append(errs, fmt.Errorf("config %s: %w", ref.Name, err))
			continue
		}
		sum := sha256.Sum256([]byte("config:" + cfg.Address + "/" + cfg.Mount + "/" + path))
		source := hex.EncodeToString(sum[:])
		if ref.Current != nil && ref.Current.Source == source && ref.Current.SourceVersion >= version {
			continue
		}
		values := map[string]string{}
		for key, raw := range data {
			var value string
			if !keyRE.MatchString(key) || len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &value) != nil {
				errs = append(errs, fmt.Errorf("config %s: Vault field %q is not a string or not a valid key", ref.Name, key))
				values = nil
				break
			}
			values[key] = value
		}
		if values == nil {
			continue
		}
		if _, err := c.PutConfig(ctx, cfg.Box, ref.Name, sdk.BoxConfigUpdate{Data: values, Source: source, SourceVersion: version}); err != nil {
			errs = append(errs, fmt.Errorf("config %s: Kontiner rejected the Config update: %v", ref.Name, err))
			continue
		}
		log.Printf("config sync applied: target_box=%s config=%s version=%d", cfg.Box, ref.Name, version)
	}
	return errors.Join(errs...)
}

func newVault(cfg config, tc *tls.Config) *vault {
	return &vault{cfg: cfg, http: &http.Client{Transport: &http.Transport{TLSClientConfig: tc, TLSHandshakeTimeout: 10 * time.Second}, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func httpsURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("Vault address must be https://host[:port]")
	}
	return u, nil
}
