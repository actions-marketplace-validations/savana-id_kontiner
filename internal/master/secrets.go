package master

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

var secretKeyRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

type storedSecret struct {
	sdk.SecretMetadata
	Writer     string `json:"writer,omitempty"`
	Ciphertext []byte `json:"ciphertext"`
}

const secretsPrefix = "secrets/"

func secretPrefix(box string) string { return secretsPrefix + box + "/" }

// ValidateSecret avoids unsafe filenames and keeps the whole encrypted record
// below both the API and store size limits.
func ValidateSecret(update sdk.SecretUpdate) error {
	if (len(update.Values) == 0 && update.Source == "") || len(update.Values) > 64 || len(update.Source) > 128 ||
		(update.Source == "") != (update.SourceVersion == 0) {
		return errors.New("invalid Secret keys or source version")
	}
	total := 0
	for k, v := range update.Values {
		if !secretKeyRE.MatchString(k) {
			return errors.New("invalid Secret key")
		}
		total += len(v)
	}
	if total > 128<<10 {
		return errors.New("Secret exceeds 128 KiB")
	}
	return nil
}

func (m *Master) secretCipher(create bool) (cipher.AEAD, error) {
	p := filepath.Join(filepath.Dir(pkiDir(m.DataDir)), "secrets.key")
	key, err := os.ReadFile(p)
	if create && errors.Is(err, os.ErrNotExist) {
		if err = m.createSecretKey(p); err != nil {
			return nil, err
		}
		key, err = os.ReadFile(p)
	}
	if err != nil {
		return nil, err
	}
	st, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 || len(key) != 32 {
		return nil, errors.New("invalid master Secret encryption key")
	}
	if err := m.checkSecretKey(key, create); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (m *Master) checkSecretKey(key []byte, create bool) error {
	const keyID = "secrets-key-fingerprint"
	sum := sha256.Sum256(key)
	it, err := m.KV.Get(keyID)
	if create && errors.Is(err, store.ErrNotFound) {
		if _, err = m.KV.Put(keyID, sum[:], 0); err == nil {
			return nil
		}
		if errors.Is(err, store.ErrConflict) {
			it, err = m.KV.Get(keyID)
		}
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(it.Value, sum[:]) {
		return errors.New("master Secret encryption key does not match the store")
	}
	return nil
}

func (m *Master) createSecretKey(path string) error {
	items, err := m.KV.List(secretsPrefix)
	if err != nil {
		return err
	}
	if len(items) > 0 {
		// A concurrent writer might already have created and used the key.
		if _, err = os.Stat(path); err != nil {
			return errors.New("restore the master Secret encryption key before writing Secrets")
		}
		return nil
	}
	var key [32]byte
	if _, err = rand.Read(key[:]); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".secrets-key-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(key[:])
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (m *Master) ListSecrets(box string) ([]sdk.SecretMetadata, error) {
	items, err := m.listSecretSummaries(secretPrefix(box))
	if err != nil {
		return nil, err
	}
	out := make([]sdk.SecretMetadata, 0, len(items))
	for _, item := range items {
		out = append(out, item.SecretMetadata)
	}
	return out, nil
}

type SecretSummary struct {
	Box string `json:"box"`
	sdk.SecretMetadata
}

func (m *Master) ListAllSecrets() ([]SecretSummary, error) {
	return m.listSecretSummaries(secretsPrefix)
}

func (m *Master) listSecretSummaries(prefix string) ([]SecretSummary, error) {
	items, err := m.KV.List(prefix)
	if err != nil {
		return nil, err
	}
	out := make([]SecretSummary, 0, len(items))
	for key, item := range items {
		box, _, ok := strings.Cut(strings.TrimPrefix(key, secretsPrefix), "/")
		if !ok || !manifest.ValidName(box) {
			return nil, errors.New("invalid stored Secret Box")
		}
		var meta sdk.SecretMetadata
		if err = json.Unmarshal(item.Value, &meta); err != nil {
			return nil, err
		}
		out = append(out, SecretSummary{Box: box, SecretMetadata: meta})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Box != out[j].Box {
			return out[i].Box < out[j].Box
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// PutSecret uses compare-and-swap so concurrent reconcilers cannot overwrite
// newer source versions or take over a manually managed Secret.
func (m *Master) PutSecret(box, name, writer string, update sdk.SecretUpdate) (sdk.SecretMetadata, error) {
	if !manifest.ValidName(box) || !manifest.ValidName(name) {
		return sdk.SecretMetadata{}, errors.New("invalid Secret name")
	}
	if err := ValidateSecret(update); err != nil {
		return sdk.SecretMetadata{}, err
	}
	key := secretPrefix(box) + name
	enc, err := m.secretCipher(true)
	if err != nil {
		return sdk.SecretMetadata{}, err
	}
	data, err := json.Marshal(update.Values)
	if err != nil {
		return sdk.SecretMetadata{}, err
	}
	for range 8 {
		var rev int64
		it, getErr := m.KV.Get(key)
		switch {
		case getErr == nil:
			rev = it.Revision
			var cur storedSecret
			if err = json.Unmarshal(it.Value, &cur); err != nil {
				return sdk.SecretMetadata{}, err
			}
			if writer != "" && cur.Writer != writer && cur.Writer != SelfSignedWriter {
				return sdk.SecretMetadata{}, fmt.Errorf("Secret is managed by another writer: %w", store.ErrConflict)
			}
			if writer != "" && cur.Source == update.Source && cur.SourceVersion >= update.SourceVersion {
				return cur.SecretMetadata, nil
			}
			if writer == "" && cur.Writer == "" {
				var values map[string][]byte
				plain, err := enc.Open(nil, nil, cur.Ciphertext, []byte(key))
				if err != nil {
					return sdk.SecretMetadata{}, errors.New("Secret decryption failed")
				}
				if err = json.Unmarshal(plain, &values); err != nil {
					return sdk.SecretMetadata{}, err
				}
				if reflect.DeepEqual(values, update.Values) {
					return cur.SecretMetadata, nil
				}
			}
		case !errors.Is(getErr, store.ErrNotFound):
			return sdk.SecretMetadata{}, getErr
		}
		meta, err := m.writeSecret(enc, key, name, writer, update, data, rev)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		return meta, err
	}
	return sdk.SecretMetadata{}, store.ErrConflict
}

// writeSecret stores one encrypted Secret record at store revision rev (0:
// create only).
func (m *Master) writeSecret(enc cipher.AEAD, key, name, writer string, update sdk.SecretUpdate, data []byte, rev int64) (sdk.SecretMetadata, error) {
	keys := make([]string, 0, len(update.Values))
	for k := range update.Values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rec := storedSecret{SecretMetadata: sdk.SecretMetadata{Name: name, Keys: keys, Source: update.Source, SourceVersion: update.SourceVersion, UpdatedAt: time.Now().UTC()},
		Writer: writer, Ciphertext: enc.Seal(nil, nil, data, []byte(key))}
	body, err := json.Marshal(rec)
	if err != nil {
		return sdk.SecretMetadata{}, err
	}
	if _, err = m.KV.Put(key, body, rev); err != nil {
		return sdk.SecretMetadata{}, err
	}
	return rec.SecretMetadata, nil
}

func (m *Master) DeleteSecret(box, name string) error {
	return m.KV.Delete(secretPrefix(box)+name, 0)
}

func (m *Master) SecretValues(box, name string) (map[string][]byte, error) {
	key := secretPrefix(box) + name
	item, err := m.KV.Get(key)
	if err != nil {
		return nil, err
	}
	var rec storedSecret
	if err = json.Unmarshal(item.Value, &rec); err != nil {
		return nil, err
	}
	enc, err := m.secretCipher(false)
	if err != nil {
		return nil, err
	}
	plain, err := enc.Open(nil, nil, rec.Ciphertext, []byte(key))
	if err != nil {
		return nil, errors.New("Secret decryption failed")
	}
	var values map[string][]byte
	err = json.Unmarshal(plain, &values)
	return values, err
}

func (m *Master) InstanceAssignment(id string) (Assignment, error) {
	it, err := m.KV.Get(assignKey(id))
	if err != nil {
		return Assignment{}, err
	}
	var a Assignment
	err = json.Unmarshal(it.Value, &a)
	return a, err
}
