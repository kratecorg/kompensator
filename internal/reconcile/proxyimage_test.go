package reconcile

import (
	"testing"

	"github.com/kratecorg/kompensator/internal/runtime"
)

// TestExpandProxyImage covers the managed proxy image override: literal values,
// per-environment pinning through a variable, the fallback to the kind's
// default when the expansion is empty, and the error for a half-resolved ref.
func TestExpandProxyImage(t *testing.T) {
	names := runtime.Names{Repo: "deploy", Node: "node1"}
	vars := map[string]string{"TRAEFIK_IMAGE": "traefik:v3.6", "TRAEFIK_TAG": "v3.7.19", "ENV_NAME": "shadowed"}

	for _, tc := range []struct {
		name, image, want string
		wantErr           bool
	}{
		{name: "unset", image: "", want: ""},
		{name: "literal", image: "traefik:v3.7", want: "traefik:v3.7"},
		{name: "whole var", image: "${TRAEFIK_IMAGE}", want: "traefik:v3.6"},
		{name: "tag var", image: "traefik:${TRAEFIK_TAG}", want: "traefik:v3.7.19"},
		{name: "identity wins", image: "reg/${ENV_NAME}/traefik:v3", want: "reg/preprod/traefik:v3"},
		{name: "unset whole var falls back", image: "${NOT_SET}", want: ""},
		{name: "unset partial var errors", image: "traefik:${NOT_SET}", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := expandProxyImage(tc.image, names, "preprod", "carimco", vars)
			if (err != nil) != tc.wantErr {
				t.Fatalf("expandProxyImage(%q) error = %v, wantErr %v", tc.image, err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("expandProxyImage(%q) = %q, want %q", tc.image, got, tc.want)
			}
		})
	}
}
