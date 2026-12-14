package repo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeStackFile(t *testing.T, content string) string {
	t.Helper()
	root := t.TempDir()
	path := StackFile(root, "edge")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestLoadStackParsesProjectReload(t *testing.T) {
	root := writeStackFile(t, `name: edge
projects:
  - name: haproxy
    compose: compose/haproxy.yml
    strategy: recreate
    reload:
      signal: SIGUSR2
      service: haproxy
`)
	stack, err := LoadStack(root, "edge")
	if err != nil {
		t.Fatal(err)
	}
	reload := stack.Projects[0].Reload
	if reload == nil || reload.Signal != "SIGUSR2" || reload.Service != "haproxy" {
		t.Fatalf("unexpected reload: %+v", reload)
	}
}

func TestLoadStackRejectsReloadWithoutSignal(t *testing.T) {
	root := writeStackFile(t, `name: edge
projects:
  - name: haproxy
    compose: compose/haproxy.yml
    reload:
      service: haproxy
`)
	_, err := LoadStack(root, "edge")
	if err == nil || !strings.Contains(err.Error(), "reload needs a signal") {
		t.Fatalf("want missing-signal error, got %v", err)
	}
}

func TestStopDelayDuration(t *testing.T) {
	routed := []ProxyBinding{{Service: "backend", Port: 8080}}
	tests := []struct {
		name    string
		project Project
		want    string
		wantErr bool
	}{
		{name: "default with a proxy binding", project: Project{Proxy: routed}, want: "5s"},
		{name: "no wait without a proxy binding", project: Project{}, want: "0s"},
		{name: "set", project: Project{Proxy: routed, StopDelay: "12s"}, want: "12s"},
		{name: "switched off", project: Project{Proxy: routed, StopDelay: "0s"}, want: "0s"},
		{name: "not a duration", project: Project{StopDelay: "5"}, wantErr: true},
		{name: "negative", project: Project{StopDelay: "-1s"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.project.StopDelayDuration()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("StopDelayDuration() = %s, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.String() != tt.want {
				t.Errorf("StopDelayDuration() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestLoadStackRejectsStopDelayOnRecreate(t *testing.T) {
	root := writeStackFile(t, `name: edge
projects:
  - name: haproxy
    compose: compose/haproxy.yml
    strategy: recreate
    stopDelay: 5s
`)
	if _, err := LoadStack(root, "edge"); err == nil || !strings.Contains(err.Error(), "stopDelay") {
		t.Fatalf("LoadStack() error = %v, want one about stopDelay", err)
	}
}
