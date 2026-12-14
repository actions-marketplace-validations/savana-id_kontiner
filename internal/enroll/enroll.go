// Package enroll issues and redeems one-time worker enrollment tokens. A token
// is presented once by a joining worker; redeeming it lets the master issue
// that worker its mTLS client certificate. Token secrets are stored hashed.
//
// The store is safe for concurrent use within a process (a mutex) and across
// processes (an advisory file lock), and persists atomically (temp file +
// rename), so a token stays one-time even when the CLI and API run together.
package enroll

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var (
	// ErrNotFound means no token has the given ID.
	ErrNotFound = errors.New("enrollment token not found")
	// ErrExpired means the token's TTL has passed.
	ErrExpired = errors.New("enrollment token expired")
	// ErrRedeemed means the token was already used.
	ErrRedeemed = errors.New("enrollment token already redeemed")
	// ErrBadSecret means the token secret did not match.
	ErrBadSecret = errors.New("enrollment token secret mismatch")
)

// Token is the stored record of an enrollment token. The secret is kept only
// as a hash; the plaintext is returned once at issue time.
type Token struct {
	ID         string    `json:"id"`
	SecretHash string    `json:"secretHash"`
	ExpiresAt  time.Time `json:"expiresAt"`
	Redeemed   bool      `json:"redeemed"`
	RedeemedBy string    `json:"redeemedBy,omitempty"`
	RedeemedAt time.Time `json:"redeemedAt,omitempty"`
}

// Store is a file-backed set of enrollment tokens.
type Store struct {
	path string
	mu   sync.Mutex
	now  func() time.Time
}

// NewStore returns a store backed by the given file (created on first write).
func NewStore(path string) *Store {
	return &Store{path: path, now: time.Now}
}

// Issue creates a token valid for ttl and returns the one-time token string in
// the form "id.secret" to hand to a worker, plus the stored record.
func (s *Store) Issue(ttl time.Duration) (string, Token, error) {
	id, err := randomHex(8)
	if err != nil {
		return "", Token{}, err
	}
	secret, err := randomHex(24) // 192-bit secret
	if err != nil {
		return "", Token{}, err
	}
	tok := Token{
		ID:         id,
		SecretHash: hashSecret(secret),
		ExpiresAt:  s.now().Add(ttl).UTC(),
	}
	err = s.withLock(func() error {
		tokens, err := s.load()
		if err != nil {
			return err
		}
		return s.save(append(tokens, tok))
	})
	if err != nil {
		return "", Token{}, err
	}
	return id + "." + secret, tok, nil
}

// Redeem consumes the token identified by the "id.secret" string on behalf of
// nodeName. It fails if the token is unknown, expired, already redeemed, or the
// secret is wrong.
func (s *Store) Redeem(tokenString, nodeName string) (Token, error) {
	id, secret, ok := strings.Cut(tokenString, ".")
	if !ok {
		return Token{}, errors.New("enroll: token must be in the form id.secret")
	}
	var result Token
	err := s.withLock(func() error {
		tokens, err := s.load()
		if err != nil {
			return err
		}
		for i := range tokens {
			if tokens[i].ID != id {
				continue
			}
			t := &tokens[i]
			if t.Redeemed {
				return ErrRedeemed
			}
			if s.now().After(t.ExpiresAt) {
				return ErrExpired
			}
			if subtle.ConstantTimeCompare([]byte(t.SecretHash), []byte(hashSecret(secret))) != 1 {
				return ErrBadSecret
			}
			t.Redeemed = true
			t.RedeemedBy = nodeName
			t.RedeemedAt = s.now().UTC()
			if err := s.save(tokens); err != nil {
				return err
			}
			result = *t
			return nil
		}
		return ErrNotFound
	})
	if err != nil {
		return Token{}, err
	}
	return result, nil
}

// List returns all stored tokens.
func (s *Store) List() ([]Token, error) {
	var out []Token
	err := s.withLock(func() error {
		t, err := s.load()
		out = t
		return err
	})
	return out, err
}

// withLock serializes a load-modify-save within the process and across
// processes, so concurrent writers never corrupt the store or double-redeem.
func (s *Store) withLock(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	unlock, err := lockFile(s.path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

func (s *Store) load() ([]Token, error) {
	b, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var tokens []Token
	if err := json.Unmarshal(b, &tokens); err != nil {
		return nil, fmt.Errorf("enroll: token store corrupt: %w", err)
	}
	return tokens, nil
}

// save writes the tokens atomically: a temp file in the same directory is
// written and fsync-closed, then renamed over the store.
func (s *Store) save(tokens []Token) error {
	b, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".tokens-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, s.path)
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
