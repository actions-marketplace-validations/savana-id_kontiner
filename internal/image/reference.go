package image

import (
	"errors"
	"fmt"
	"strings"
)

// Reference is a parsed image reference: an optional registry domain, a
// repository path, and a tag and/or digest.
type Reference struct {
	Domain     string // e.g. registry.lab.example; empty if not specified
	Repository string // path after the domain, e.g. team/notes
	Tag        string // e.g. 1.0; empty when only a digest is given
	Digest     Digest // set when the reference is pinned by digest
}

// ParseReference parses references of the form:
//
//	[domain[:port]/]repository[:tag][@algorithm:hex]
//
// A leading component is treated as a domain only when it contains a '.' or
// ':' or equals "localhost"; otherwise it is part of the repository path. When
// neither tag nor digest is given, the tag defaults to "latest".
func ParseReference(s string) (Reference, error) {
	if s == "" {
		return Reference{}, errors.New("empty reference")
	}

	remainder := s
	var dig Digest
	if i := strings.Index(remainder, "@"); i >= 0 {
		d, err := ParseDigest(remainder[i+1:])
		if err != nil {
			return Reference{}, err
		}
		dig = d
		remainder = remainder[:i]
	}

	var tag string
	if i := strings.LastIndex(remainder, ":"); i >= 0 && !strings.Contains(remainder[i+1:], "/") {
		tag = remainder[i+1:]
		remainder = remainder[:i]
	}

	domain, repo := "", remainder
	if i := strings.Index(remainder, "/"); i >= 0 {
		if head := remainder[:i]; strings.ContainsAny(head, ".:") || head == "localhost" {
			domain, repo = head, remainder[i+1:]
		}
	}
	if repo == "" {
		return Reference{}, fmt.Errorf("invalid reference %q: empty repository", s)
	}
	if tag == "" && dig.IsZero() {
		tag = "latest"
	}

	return Reference{Domain: domain, Repository: repo, Tag: tag, Digest: dig}, nil
}

// Name is the domain-qualified repository, or just the repository when no
// domain was given.
func (r Reference) Name() string {
	if r.Domain == "" {
		return r.Repository
	}
	return r.Domain + "/" + r.Repository
}

// String reconstructs the reference.
func (r Reference) String() string {
	out := r.Name()
	if r.Tag != "" {
		out += ":" + r.Tag
	}
	if !r.Digest.IsZero() {
		out += "@" + r.Digest.String()
	}
	return out
}
