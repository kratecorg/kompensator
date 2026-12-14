package reconcile

import "testing"

// TestPlanBlueGreen pins down which color a Blue/Green reconcile keeps or
// deploys to, in particular after a run that broke off around the proxy switch.
func TestPlanBlueGreen(t *testing.T) {
	oldRefs := map[string]string{"backend": "app:1"}
	newRefs := map[string]string{"backend": "app:2"}
	both := func(blue, green map[string]string) map[string]map[string]string {
		out := map[string]map[string]string{}
		if blue != nil {
			out["blue"] = blue
		}
		if green != nil {
			out["green"] = green
		}
		return out
	}

	tests := []struct {
		name         string
		running      map[string]map[string]string
		desired      map[string]string
		recorded     string
		deployedHash string
		configHash   string
		force        bool
		wantInSync   bool
		wantActive   string
		wantTarget   string
		wantUnfinish bool
	}{
		{
			name:    "first deploy lands in blue",
			running: both(nil, nil), desired: newRefs, configHash: "h1",
			wantTarget: "blue",
		},
		{
			name:    "in sync",
			running: both(newRefs, nil), desired: newRefs, recorded: "blue", deployedHash: "h1", configHash: "h1",
			wantInSync: true, wantActive: "blue", wantTarget: "green",
		},
		{
			name:    "new image deploys to the idle color",
			running: both(nil, oldRefs), desired: newRefs, recorded: "green", deployedHash: "h1", configHash: "h1",
			wantTarget: "blue",
		},
		{
			name:    "config change deploys to the idle color",
			running: both(newRefs, nil), desired: newRefs, recorded: "blue", deployedHash: "h1", configHash: "h2",
			wantActive: "blue", wantTarget: "green",
		},
		{
			name:    "force deploys to the idle color",
			running: both(newRefs, nil), desired: newRefs, recorded: "blue", deployedHash: "h1", configHash: "h1", force: true,
			wantActive: "blue", wantTarget: "green",
		},
		{
			// The case of the status record: both colors serve the desired images,
			// the proxy points at green. Without the record blue would be taken as
			// active and green, which serves the traffic, stopped.
			name:    "config change broke off after the switch: the routed color stays",
			running: both(newRefs, newRefs), desired: newRefs, recorded: "green", deployedHash: "h2", configHash: "h2",
			wantInSync: true, wantActive: "green", wantTarget: "blue",
		},
		{
			name:    "image change broke off after the switch: the routed color stays",
			running: both(oldRefs, newRefs), desired: newRefs, recorded: "green", deployedHash: "h1", configHash: "h1",
			wantInSync: true, wantActive: "green", wantTarget: "blue",
		},
		{
			name:    "image change broke off before the switch: the idle color is deployed again",
			running: both(oldRefs, newRefs), desired: newRefs, recorded: "blue", deployedHash: "h1", configHash: "h1",
			wantActive: "green", wantTarget: "green", wantUnfinish: true,
		},
		{
			name:    "a newer image after a broken off switch replaces the idle color, not the routed one",
			running: both(oldRefs, newRefs), desired: map[string]string{"backend": "app:3"}, recorded: "green", deployedHash: "h1", configHash: "h1",
			wantTarget: "blue",
		},
		{
			name:    "record of a color that no longer runs is ignored",
			running: both(newRefs, nil), desired: newRefs, recorded: "green", deployedHash: "h1", configHash: "h1",
			wantInSync: true, wantActive: "blue", wantTarget: "green",
		},
		{
			name:    "no record yet behaves as before",
			running: both(newRefs, nil), desired: newRefs, deployedHash: "h1", configHash: "h1",
			wantInSync: true, wantActive: "blue", wantTarget: "green",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := planBlueGreen(tt.running, tt.desired, tt.recorded, tt.deployedHash, tt.configHash, tt.force)
			if got.inSync != tt.wantInSync || got.active != tt.wantActive || got.unfinished != tt.wantUnfinish {
				t.Errorf("planBlueGreen() = %+v, want inSync=%v active=%q unfinished=%v", got, tt.wantInSync, tt.wantActive, tt.wantUnfinish)
			}
			if !got.inSync && got.target != tt.wantTarget {
				t.Errorf("target = %q, want %q", got.target, tt.wantTarget)
			}
		})
	}
}

func TestHasOtherColor(t *testing.T) {
	running := map[string]map[string]string{"blue": {"backend": "app:1"}}
	if hasOtherColor(running, "blue") {
		t.Error("only the kept color runs, want false")
	}
	if !hasOtherColor(running, "green") {
		t.Error("blue runs next to the kept green, want true")
	}
}

// TestRecordSwitch checks that color and fingerprint are recorded together and
// that the other fields of the project survive.
func TestRecordSwitch(t *testing.T) {
	home := t.TempDir()
	if err := writeDeployHash(home, "dev", "carimco", "app", "h1"); err != nil {
		t.Fatal(err)
	}
	if got := readActiveColor(home, "dev", "carimco", "app"); got != "" {
		t.Fatalf("active color before any switch = %q, want none", got)
	}
	if err := recordSwitch(home, "dev", "carimco", "app", "green", "h2"); err != nil {
		t.Fatal(err)
	}
	if got := readActiveColor(home, "dev", "carimco", "app"); got != "green" {
		t.Errorf("active color = %q, want green", got)
	}
	if got := readDeployHash(home, "dev", "carimco", "app"); got != "h2" {
		t.Errorf("config hash = %q, want h2", got)
	}
	if got := readActiveColor(home, "dev", "carimco", "other"); got != "" {
		t.Errorf("active color of another project = %q, want none", got)
	}
}
