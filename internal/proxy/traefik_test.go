package proxy

import (
	"strings"
	"testing"
)

func TestTraefikComposeTrustsPrivateProxyNetworks(t *testing.T) {
	compose, err := (traefik{}).Compose(ManagedSpec{
		Name:       "internal",
		Env:        "preprod",
		Stack:      "carimco",
		DynamicDir: "/tmp/dynamic",
		Networks:   []ManagedNetwork{{Name: "external"}},
	})
	if err != nil {
		t.Fatalf("Compose() error = %v", err)
	}

	config := string(compose)
	for _, option := range []string{
		"--entryPoints.web.address=:80",
		"--entryPoints.web.forwardedHeaders.trustedIPs=172.16.0.0/12,fd00::/8",
	} {
		if !strings.Contains(config, option) {
			t.Errorf("Compose() does not contain %q:\n%s", option, config)
		}
	}
}

func TestTraefikComposeImage(t *testing.T) {
	spec := ManagedSpec{
		Name:       "internal",
		Env:        "preprod",
		Stack:      "carimco",
		DynamicDir: "/tmp/dynamic",
		Networks:   []ManagedNetwork{{Name: "external"}},
	}
	for _, tc := range []struct{ image, want string }{
		{"", "image: " + DefaultTraefikImage},
		{"traefik:v3.1.7", "image: traefik:v3.1.7"},
	} {
		spec.Image = tc.image
		compose, err := (traefik{}).Compose(spec)
		if err != nil {
			t.Fatalf("Compose(image=%q) error = %v", tc.image, err)
		}
		if !strings.Contains(string(compose), tc.want) {
			t.Errorf("Compose(image=%q) does not contain %q:\n%s", tc.image, tc.want, compose)
		}
	}
}
