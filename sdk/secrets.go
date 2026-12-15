package sdk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

// SecretMetadata describes a Secret without returning its values.
type SecretMetadata struct {
	Name          string    `json:"name"`
	Keys          []string  `json:"keys"`
	Source        string    `json:"source,omitempty"`
	SourceVersion uint64    `json:"sourceVersion,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// SecretUpdate replaces the keys of one Secret. Source and SourceVersion
// identify an external version and let the API reject an out-of-order update.
type SecretUpdate struct {
	Values        map[string][]byte `json:"values"`
	Source        string            `json:"source,omitempty"`
	SourceVersion uint64            `json:"sourceVersion,omitempty"`
}

// SecretBinding is a declaration in the target Box, not a secret value.
type SecretBinding struct {
	Name      string          `json:"name"`
	VaultPath *string         `json:"vaultPath,omitempty"`
	Current   *SecretMetadata `json:"current,omitempty"`
}

func (c *Client) SecretBindings(ctx context.Context, box string) ([]SecretBinding, error) {
	var reply struct {
		Items []SecretBinding `json:"items"`
	}
	err := c.do(ctx, http.MethodGet, "/api/v1/boxes/"+url.PathEscape(box)+"/secret-bindings", nil, nil, &reply)
	return reply.Items, err
}

func (c *Client) PutSecret(ctx context.Context, box, name string, update SecretUpdate) (SecretMetadata, error) {
	var reply SecretMetadata
	body, err := json.Marshal(update)
	if err != nil {
		return reply, err
	}
	h := http.Header{"Content-Type": {"application/json"}}
	err = c.do(ctx, http.MethodPut, secretURL(box, name), h, body, &reply)
	return reply, err
}

func (c *Client) DeleteSecret(ctx context.Context, box, name string) error {
	return c.do(ctx, http.MethodDelete, secretURL(box, name), nil, nil, nil)
}

func (c *Client) ListSecrets(ctx context.Context, box string) ([]SecretMetadata, error) {
	var reply struct {
		Items []SecretMetadata `json:"items"`
	}
	err := c.do(ctx, http.MethodGet, "/api/v1/boxes/"+url.PathEscape(box)+"/secrets", nil, nil, &reply)
	return reply.Items, err
}

func secretURL(box, name string) string {
	return "/api/v1/boxes/" + url.PathEscape(box) + "/secrets/" + url.PathEscape(name)
}
