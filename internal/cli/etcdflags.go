package cli

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/savana-id/kontiner/internal/master"
)

// etcdFlags adds the flags that point a master at an external etcd cluster
// (default: the etcd embedded in the master) and returns their reader.
func etcdFlags(fs *flag.FlagSet) func() (master.StoreOptions, error) {
	endpoints := fs.String("etcd-endpoints", "", "comma-separated URLs of an external etcd cluster (default: etcd embedded in the master, data in <data-dir>/master/etcd)")
	caFile := fs.String("etcd-ca-file", "", "external etcd: CA certificate of its servers")
	certFile := fs.String("etcd-cert-file", "", "external etcd: client certificate")
	keyFile := fs.String("etcd-key-file", "", "external etcd: client key")
	return func() (master.StoreOptions, error) {
		var o master.StoreOptions
		for _, e := range strings.Split(*endpoints, ",") {
			if e = strings.TrimSpace(e); e != "" {
				o.EtcdEndpoints = append(o.EtcdEndpoints, e)
			}
		}
		if len(o.EtcdEndpoints) == 0 {
			if *caFile != "" || *certFile != "" || *keyFile != "" {
				return o, errors.New("--etcd-ca-file, --etcd-cert-file, and --etcd-key-file need --etcd-endpoints")
			}
			return o, nil
		}
		if *caFile == "" && *certFile == "" && *keyFile == "" {
			return o, nil // plain http endpoints
		}
		if (*certFile == "") != (*keyFile == "") {
			return o, errors.New("--etcd-cert-file and --etcd-key-file go together")
		}
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if *caFile != "" {
			pem, err := os.ReadFile(*caFile)
			if err != nil {
				return o, err
			}
			cfg.RootCAs = x509.NewCertPool()
			if !cfg.RootCAs.AppendCertsFromPEM(pem) {
				return o, fmt.Errorf("%s holds no PEM certificate", *caFile)
			}
		}
		if *certFile != "" {
			pair, err := tls.LoadX509KeyPair(*certFile, *keyFile)
			if err != nil {
				return o, err
			}
			cfg.Certificates = []tls.Certificate{pair}
		}
		o.EtcdTLS = cfg
		return o, nil
	}
}
