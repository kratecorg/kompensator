package reconcile

import "testing"

// TestMustRecreateAll pins down when a recreate deploy has to recreate every
// container of a project: only for drift Compose cannot see. A changed image or
// variable alone must leave the choice to Compose, so the untouched services of
// the project keep running.
func TestMustRecreateAll(t *testing.T) {
	tests := []struct {
		name               string
		force              bool
		deployedConfigHash string
		deployedMountHash  string
		mountHash          string
		want               bool
	}{
		{name: "image or variable drift without mounts", deployedConfigHash: "abc", want: false},
		{name: "image or variable drift with unchanged mounts", deployedConfigHash: "abc", deployedMountHash: "m1", mountHash: "m1", want: false},
		{name: "force", force: true, deployedConfigHash: "abc", deployedMountHash: "m1", mountHash: "m1", want: true},
		{name: "first deploy or invalidated fingerprint", deployedConfigHash: "", want: true},
		{name: "mounted file content changed", deployedConfigHash: "abc", deployedMountHash: "m1", mountHash: "m2", want: true},
		{name: "mount added", deployedConfigHash: "abc", deployedMountHash: "", mountHash: "m1", want: true},
		{name: "mount removed", deployedConfigHash: "abc", deployedMountHash: "m1", mountHash: "", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mustRecreateAll(tt.force, tt.deployedConfigHash, tt.deployedMountHash, tt.mountHash)
			if got != tt.want {
				t.Errorf("mustRecreateAll() = %v, want %v", got, tt.want)
			}
		})
	}
}
