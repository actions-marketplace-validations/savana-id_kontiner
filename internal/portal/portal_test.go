package portal

import (
	"bytes"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
)

func TestManifest(t *testing.T) {
	o := Options{Host: "Portal.lab.example", AllowFrom: []string{"10.0.0.0/8", "2001:db8::/32"}, MasterURL: "https://10.0.0.5:9443"}
	raw, err := Manifest(o)
	if err != nil {
		t.Fatal(err)
	}
	b, err := manifest.Parse(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if b.Box != Box || !master.SystemBox(b.Box) || len(b.Volumes) != 1 || len(b.Workloads) != 1 || b.Workloads[0].Spec.Replicas != 1 || b.APIAccess != nil {
		t.Errorf("bundle: %+v", b)
	}
	for _, s := range b.Services {
		if s.Spec.Type == "NodePort" || len(s.Spec.ShareWith) > 0 {
			t.Errorf("Service open past the Ingress: %+v", s)
		}
	}
	got, err := Installed(*b)
	if err != nil || got.Image != Image+":"+Version || got.Host != "portal.lab.example" || strings.Join(got.AllowFrom, ",") != "10.0.0.0/8,2001:db8::/32" || got.TLSRef != DefaultTLSRef || got.MasterURL != o.MasterURL {
		t.Errorf("read back: %+v %v", got, err)
	}
	if again, err := Manifest(got); err != nil || !bytes.Equal(again, raw) {
		t.Errorf("not the same again: %v", err)
	}
	b.Volumes = append(b.Volumes, "notes")
	if _, err := Installed(*b); err == nil {
		t.Error("another Volume would be removed")
	}
}

func TestNewerThanThis(t *testing.T) {
	for image, want := range map[string]bool{
		"": false, Image: false, Image + ":" + Version: false, Image + ":0.0.9": false, Image + ":99.0.0": true,
		Image + ":99.0.0@sha256:" + strings.Repeat("a", 64): true, Image + ":dev": false, "registry.example/portal:99.0.0": false,
	} {
		if NewerThanThis(image) != want {
			t.Errorf("%q: %v", image, !want)
		}
	}
}
