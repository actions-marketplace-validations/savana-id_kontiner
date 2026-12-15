package store

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/namespace"
	"go.etcd.io/etcd/server/v3/embed"
	"go.etcd.io/etcd/server/v3/etcdserver/api/v3client"
)

// EtcdKV is the KV on etcd. A key's revision is its etcd mod revision, so
// every compare-and-swap is one etcd transaction: writes from any number of
// callers are ordered by etcd, and a stale one fails with ErrConflict.
//
// Data keys live under a prefix (default "/kontiner/"); the control-plane
// epoch is kept beside them, at "/kontiner.meta/epoch" (outside the prefix),
// so listing the data never includes it.
type EtcdKV struct {
	client   *clientv3.Client
	kv       clientv3.KV // namespaced to the data prefix
	metaKey  string
	timeout  time.Duration
	epoch    int64
	embedded *embed.Etcd
	unlock   func()
	once     sync.Once
}

// EtcdOptions selects and configures the etcd behind an EtcdKV.
type EtcdOptions struct {
	// Endpoints of an external etcd cluster. Empty: run etcd embedded in
	// this process, with its data in Dir.
	Endpoints []string
	TLS       *tls.Config
	// Dir is the embedded etcd's data directory; Dir+".lock" keeps a
	// second process out, and Dir+".sock" (or, for a path too long for a
	// Unix socket, a private temporary one named in Dir+".endpoint") is
	// its client socket, reachable only by this user (kt master backup).
	Dir string
	// Prefix namespaces the keys (default "/kontiner/").
	Prefix string
	// Timeout bounds each call (default 10s).
	Timeout time.Duration
}

// ErrEtcdUnavailable means etcd did not start or could not be reached.
var ErrEtcdUnavailable = errors.New("store: etcd unavailable")

// metaKey is where the epoch of the store under prefix is kept: a sibling
// of the prefix, never inside it.
func metaKey(prefix string) string { return strings.TrimSuffix(prefix, "/") + ".meta/epoch" }

// OpenEtcd connects to the configured etcd, starting the embedded one if no
// endpoints are given.
func OpenEtcd(o EtcdOptions) (*EtcdKV, error) {
	if o.Prefix == "" {
		o.Prefix = "/kontiner/"
	}
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Second
	}
	e := &EtcdKV{timeout: o.Timeout, metaKey: metaKey(o.Prefix)}
	if len(o.Endpoints) == 0 {
		if o.Dir == "" {
			return nil, errors.New("store: embedded etcd needs a data directory")
		}
		unlock, err := lockFile(o.Dir + ".lock")
		if err != nil {
			return nil, err
		}
		srv, err := startEmbedded(o.Dir)
		if err != nil {
			unlock()
			return nil, err
		}
		e.embedded, e.unlock, e.client = srv, unlock, v3client.New(srv.Server)
	} else {
		c, err := clientv3.New(clientv3.Config{Endpoints: o.Endpoints, TLS: o.TLS, DialTimeout: o.Timeout})
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrEtcdUnavailable, err)
		}
		e.client = c
	}
	e.kv = namespace.NewKV(e.client.KV, o.Prefix)
	if err := e.loadEpoch(); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

// DialEmbedded connects, as a client, to the embedded etcd of a running
// process whose data directory is dir (see EtcdOptions.Dir).
func DialEmbedded(dir string, prefix string) (*EtcdKV, error) {
	raw, err := os.ReadFile(dir + ".endpoint")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEtcdUnavailable, err)
	}
	if prefix == "" {
		prefix = "/kontiner/"
	}
	c, err := clientv3.New(clientv3.Config{Endpoints: []string{string(raw)}, DialTimeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEtcdUnavailable, err)
	}
	e := &EtcdKV{client: c, kv: namespace.NewKV(c.KV, prefix), metaKey: metaKey(prefix), timeout: 10 * time.Second}
	if err := e.loadEpoch(); err != nil {
		e.Close()
		return nil, err
	}
	return e, nil
}

// LockFile takes an exclusive lock on path for this process (ErrLocked
// when another process holds it); call the returned function to release.
func LockFile(path string) (func(), error) { return lockFile(path) }

// EmbeddedRunning reports whether a process runs the embedded etcd whose
// data directory is dir.
func EmbeddedRunning(dir string) bool {
	unlock, err := lockFile(dir + ".lock")
	if err != nil {
		return errors.Is(err, ErrLocked)
	}
	unlock()
	return false
}

// lockFile takes the single-process lock (ErrLocked when held).
func lockFile(path string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return tryLock(path)
}

// maxSocketPath keeps a Unix socket path inside sun_path (108 bytes).
const maxSocketPath = 100

// startEmbedded runs a single-member etcd with its data in dir. It has no
// peer listener (a single member talks to no one) and serves clients only
// on a Unix socket in a private directory.
func startEmbedded(dir string) (*embed.Etcd, error) {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return nil, err
	}
	sock := dir + ".sock"
	if len(sock) > maxSocketPath {
		tmp, err := os.MkdirTemp("", "kt-etcd-") // 0700
		if err != nil {
			return nil, err
		}
		sock = filepath.Join(tmp, "s")
	}
	cfg := embed.NewConfig()
	cfg.Name = "kontiner"
	cfg.Dir = dir
	cfg.LogLevel = "warn"
	cfg.LogOutputs = []string{dir + ".log"}
	// One member: nothing to elect against, so short ticks only make
	// start-up fast (it campaigns after one election timeout).
	cfg.TickMs, cfg.ElectionMs = 10, 100
	// Keep 10 minutes of history; older revisions are compacted.
	cfg.AutoCompactionMode, cfg.AutoCompactionRetention = "periodic", "10m"
	cfg.MaxRequestBytes = 8 << 20              // a Box revision holds its whole manifest
	peer, _ := url.Parse("http://127.0.0.1:1") // advertised for membership, never listened on
	client := url.URL{Scheme: "unix", Host: sock}
	cfg.ListenPeerUrls, cfg.AdvertisePeerUrls = nil, []url.URL{*peer}
	cfg.ListenClientUrls, cfg.AdvertiseClientUrls = []url.URL{client}, []url.URL{client}
	cfg.InitialCluster = cfg.InitialClusterFromName(cfg.Name)
	srv, err := embed.StartEtcd(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: start embedded etcd in %s: %v (see %s.log)", ErrEtcdUnavailable, dir, err, dir)
	}
	select {
	case <-srv.Server.ReadyNotify():
	case err := <-srv.Err():
		srv.Close()
		return nil, fmt.Errorf("%w: embedded etcd in %s: %v (see %s.log)", ErrEtcdUnavailable, dir, err, dir)
	case <-time.After(2 * time.Minute):
		srv.Close()
		return nil, fmt.Errorf("%w: embedded etcd in %s did not become ready (see %s.log)", ErrEtcdUnavailable, dir, dir)
	}
	_ = os.Chmod(sock, 0o600)
	if err := os.WriteFile(dir+".endpoint", []byte("unix://"+sock), 0o600); err != nil {
		srv.Close()
		return nil, err
	}
	return srv, nil
}

// Close disconnects, and stops the embedded etcd.
func (e *EtcdKV) Close() error {
	e.once.Do(func() {
		_ = e.client.Close()
		if e.embedded != nil {
			e.embedded.Close()
		}
		if e.unlock != nil {
			e.unlock()
		}
	})
	return nil
}

func (e *EtcdKV) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), e.timeout)
}

func wrap(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %v", ErrEtcdUnavailable, err)
}

func (e *EtcdKV) loadEpoch() error {
	ctx, cancel := e.ctx()
	defer cancel()
	r, err := e.client.Get(ctx, e.metaKey)
	if err != nil {
		return wrap(err)
	}
	if len(r.Kvs) > 0 {
		n, err := strconv.ParseInt(string(r.Kvs[0].Value), 10, 64)
		if err != nil {
			return fmt.Errorf("store: bad epoch %q in etcd", r.Kvs[0].Value)
		}
		e.epoch = n
	}
	return nil
}

// Epoch returns the control-plane epoch (see MemKV.Epoch).
func (e *EtcdKV) Epoch() int64 { return e.epoch }

// Get implements KV.
func (e *EtcdKV) Get(key string) (Item, error) {
	ctx, cancel := e.ctx()
	defer cancel()
	r, err := e.kv.Get(ctx, key)
	if err != nil {
		return Item{}, wrap(err)
	}
	if len(r.Kvs) == 0 {
		return Item{}, ErrNotFound
	}
	return Item{Value: r.Kvs[0].Value, Revision: r.Kvs[0].ModRevision}, nil
}

// Put implements KV: expectedRev 0 creates only, > 0 must match the key's
// revision, < 0 writes unconditionally.
func (e *EtcdKV) Put(key string, value []byte, expectedRev int64) (int64, error) {
	ctx, cancel := e.ctx()
	defer cancel()
	if expectedRev < 0 {
		r, err := e.kv.Put(ctx, key, string(value))
		if err != nil {
			return 0, wrap(err)
		}
		return r.Header.Revision, nil
	}
	cmp := clientv3.Compare(clientv3.ModRevision(key), "=", expectedRev)
	if expectedRev == 0 {
		cmp = clientv3.Compare(clientv3.CreateRevision(key), "=", 0)
	}
	r, err := e.kv.Txn(ctx).If(cmp).Then(clientv3.OpPut(key, string(value))).Commit()
	if err != nil {
		return 0, wrap(err)
	}
	if !r.Succeeded {
		return 0, ErrConflict
	}
	return r.Header.Revision, nil
}

// Delete implements KV: expectedRev > 0 must match (an absent key is a
// conflict); otherwise it deletes unconditionally, ErrNotFound if absent.
func (e *EtcdKV) Delete(key string, expectedRev int64) error {
	ctx, cancel := e.ctx()
	defer cancel()
	if expectedRev <= 0 {
		r, err := e.kv.Delete(ctx, key)
		if err != nil {
			return wrap(err)
		}
		if r.Deleted == 0 {
			return ErrNotFound
		}
		return nil
	}
	r, err := e.kv.Txn(ctx).If(clientv3.Compare(clientv3.ModRevision(key), "=", expectedRev)).
		Then(clientv3.OpDelete(key)).Commit()
	if err != nil {
		return wrap(err)
	}
	if !r.Succeeded {
		return ErrConflict
	}
	return nil
}

// List implements KV. It reads at one revision, so the result is
// consistent.
func (e *EtcdKV) List(prefix string) (map[string]Item, error) {
	_, items, err := e.list(prefix)
	return items, err
}

func (e *EtcdKV) list(prefix string) (int64, map[string]Item, error) {
	ctx, cancel := e.ctx()
	defer cancel()
	opts := []clientv3.OpOption{clientv3.WithPrefix()}
	if prefix == "" {
		opts = []clientv3.OpOption{clientv3.WithFromKey()}
	}
	r, err := e.kv.Get(ctx, prefix, opts...)
	if err != nil {
		return 0, nil, wrap(err)
	}
	out := make(map[string]Item, len(r.Kvs))
	for _, kv := range r.Kvs {
		out[string(kv.Key)] = Item{Value: kv.Value, Revision: kv.ModRevision}
	}
	return r.Header.Revision, out, nil
}

// Empty reports whether the store holds no data and no epoch: a store
// that was never written.
func (e *EtcdKV) Empty() (bool, error) {
	ctx, cancel := e.ctx()
	defer cancel()
	r, err := e.kv.Get(ctx, "", clientv3.WithFromKey(), clientv3.WithCountOnly())
	if err != nil {
		return false, wrap(err)
	}
	m, err := e.client.Get(ctx, e.metaKey, clientv3.WithCountOnly())
	if err != nil {
		return false, wrap(err)
	}
	return r.Count == 0 && m.Count == 0, nil
}

// Backup writes a checksummed snapshot of the store (the same format as
// MemKV.Snapshot and the file store), read at one revision. It works while
// the store is in use.
func (e *EtcdKV) Backup(w io.Writer) error {
	rev, items, err := e.list("")
	if err != nil {
		return err
	}
	if err := e.loadEpoch(); err != nil {
		return err
	}
	m := NewMemKV()
	m.items, m.rev, m.epoch = items, rev, e.epoch
	return m.Snapshot(w)
}

// Import replaces the store's contents with the snapshot in r and sets the
// epoch: kept as the snapshot's when keepEpoch (moving a store, such as
// the file state into etcd), else advanced past both the snapshot's and the
// current one (a disaster-recovery restore). Revisions are new etcd
// revisions; callers gate on the epoch. It returns the epoch.
func (e *EtcdKV) Import(r io.Reader, keepEpoch bool) (int64, error) {
	snap := NewMemKV()
	bump := int64(1)
	if keepEpoch {
		bump = 0
	}
	if err := snap.load(r, bump); err != nil {
		return 0, err
	}
	epoch := snap.Epoch()
	if !keepEpoch && epoch <= e.epoch {
		epoch = e.epoch + 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := e.kv.Delete(ctx, "", clientv3.WithFromKey()); err != nil {
		return 0, wrap(err)
	}
	// etcd bounds operations per transaction (128 by default).
	var ops []clientv3.Op
	flush := func() error {
		if len(ops) == 0 {
			return nil
		}
		_, err := e.kv.Txn(ctx).Then(ops...).Commit()
		ops = ops[:0]
		return wrap(err)
	}
	for k, it := range snap.items {
		ops = append(ops, clientv3.OpPut(k, string(it.Value)))
		if len(ops) == 100 {
			if err := flush(); err != nil {
				return 0, err
			}
		}
	}
	if err := flush(); err != nil {
		return 0, err
	}
	if _, err := e.client.Put(ctx, e.metaKey, strconv.FormatInt(epoch, 10)); err != nil {
		return 0, wrap(err)
	}
	e.epoch = epoch
	return epoch, nil
}
