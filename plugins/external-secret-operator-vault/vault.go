package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var segmentRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
var keyRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

func (c *config) validate() error {
	u, err := httpsURL(c.Address)
	if err != nil {
		return err
	}
	c.Address = "https://" + u.Host
	if !labelRE.MatchString(c.Box) || !keyRE.MatchString(c.Mount) || !keyRE.MatchString(c.Role) {
		return errors.New("invalid Box, KV mount, or cert auth role")
	}
	if len(c.Bindings) > 128 {
		return errors.New("at most 128 legacy Secret mappings")
	}
	for name, b := range c.Bindings {
		parts := strings.Split(b.Path, "/")
		if !labelRE.MatchString(name) || len(parts) < 3 || parts[0] != "kontiner" || parts[1] != c.Box || len(b.Path) > 1024 || len(b.Keys) == 0 || len(b.Keys) > 64 {
			return errors.New("invalid Secret mapping or Vault path outside target Box")
		}
		for _, part := range parts {
			if !segmentRE.MatchString(part) || part == "." || part == ".." {
				return errors.New("invalid Vault path segment")
			}
		}
		for key, field := range b.Keys {
			if !keyRE.MatchString(key) || field == "" {
				return errors.New("invalid Secret filename or Vault field")
			}
		}
	}
	return nil
}

type vault struct {
	cfg    config
	http   *http.Client
	token  string
	expiry time.Time
}

func (v *vault) read(ctx context.Context, path string) (map[string]json.RawMessage, uint64, error) {
	if v.token == "" || time.Now().After(v.expiry) {
		var login struct {
			Auth struct {
				Token string `json:"client_token"`
				Lease int64  `json:"lease_duration"`
			} `json:"auth"`
		}
		body, _ := json.Marshal(map[string]string{"name": v.cfg.Role})
		if _, err := v.request(ctx, http.MethodPost, "/v1/auth/cert/login", body, &login); err != nil {
			return nil, 0, fmt.Errorf("Vault cert login: %w", err)
		}
		if login.Auth.Token == "" || login.Auth.Lease <= 0 {
			return nil, 0, errors.New("Vault did not issue a time-limited token")
		}
		v.token = login.Auth.Token
		v.expiry = time.Now().Add(time.Duration(min(login.Auth.Lease, 3600)) * time.Second / 2)
	}
	var reply struct {
		Data struct {
			Values   map[string]json.RawMessage `json:"data"`
			Metadata struct {
				Version uint64 `json:"version"`
			} `json:"metadata"`
		} `json:"data"`
	}
	status, err := v.request(ctx, http.MethodGet, "/v1/"+v.cfg.Mount+"/data/"+path, nil, &reply)
	if err != nil {
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			v.token = ""
		}
		return nil, 0, err
	}
	if reply.Data.Metadata.Version == 0 {
		return nil, 0, errors.New("Vault response omitted the source version")
	}
	return reply.Data.Values, reply.Data.Metadata.Version, nil
}

func (v *vault) request(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, v.cfg.Address+path, bytes.NewReader(body))
	if err != nil {
		return 0, errors.New("invalid Vault request")
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	} else {
		req.Header.Set("X-Vault-Token", v.token)
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return 0, errors.New("Vault request failed or TLS verification failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("Vault returned HTTP %d", resp.StatusCode)
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return resp.StatusCode, errors.New("invalid Vault response")
	}
	return resp.StatusCode, nil
}

func validRelativePath(path string) bool {
	if len(path) > 900 {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if !segmentRE.MatchString(part) || part == "." || part == ".." {
			return false
		}
	}
	return true
}
