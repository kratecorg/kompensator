package reconcile

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/kratecorg/kompensator/internal/repo"
	"github.com/kratecorg/kompensator/internal/runtime"
)

// scopedFileEnv declares three managed files with the three scopes a narrowing
// has to tell apart: one for the named stack, one for a sibling stack, and one
// belonging to the environment itself.
func scopedFileEnv(dir string) repo.Environment {
	return repo.Environment{
		Name:      "preprod",
		Variables: map[string]string{"LOG_LEVEL": "info"},
		Stacks: []repo.StackPlacement{
			{Name: "carimco", Variables: map[string]string{"PG_PRIMARY_NODE": "customer05"}},
			{Name: "edge", Variables: map[string]string{"EDGE_MODE": "active"}},
		},
		Files: []repo.ManagedFile{
			{Name: "pg-primary", Variable: "PG_PRIMARY_NODE", Stack: "carimco", Path: filepath.Join(dir, "pg-primary")},
			{Name: "edge-mode", Variable: "EDGE_MODE", Stack: "edge", Path: filepath.Join(dir, "edge-mode")},
			{Name: "log-level", Variable: "LOG_LEVEL", Path: filepath.Join(dir, "log-level")},
		},
	}
}

// A run narrowed to one stack must not deliver another stack's file: the reload
// hook attached to it would act on containers the run promised to leave alone.
func TestNarrowingToAStackSkipsAnotherStacksManagedFile(t *testing.T) {
	dir := t.TempDir()
	env := scopedFileEnv(dir)
	opts := Options{Home: t.TempDir(), Env: "preprod", Stack: "carimco"}

	names := runtime.Names{Node: "customer05", Repo: "cd"}
	if err := materializeManagedFiles(context.Background(), discardLogger(), names, opts, env); err != nil {
		t.Fatalf("materialize: %v", err)
	}

	assertFileContent(t, filepath.Join(dir, "pg-primary"), "customer05\n")
	assertFileContent(t, filepath.Join(dir, "log-level"), "info\n")
	if _, err := os.Stat(filepath.Join(dir, "edge-mode")); !os.IsNotExist(err) {
		t.Fatalf("the edge stack's file was delivered by a run narrowed to carimco (stat err: %v)", err)
	}
}

func TestAnUnnarrowedRunDeliversEveryManagedFile(t *testing.T) {
	dir := t.TempDir()
	env := scopedFileEnv(dir)
	opts := Options{Home: t.TempDir(), Env: "preprod"}

	names := runtime.Names{Node: "customer05", Repo: "cd"}
	if err := materializeManagedFiles(context.Background(), discardLogger(), names, opts, env); err != nil {
		t.Fatalf("materialize: %v", err)
	}

	assertFileContent(t, filepath.Join(dir, "pg-primary"), "customer05\n")
	assertFileContent(t, filepath.Join(dir, "edge-mode"), "active\n")
	assertFileContent(t, filepath.Join(dir, "log-level"), "info\n")
}

// A mistyped project name must fail the run: reporting success would tell an
// operator their surgical step ran when nothing happened.
func TestRequireProjectRejectsAnUndeclaredName(t *testing.T) {
	stack := repo.Stack{Projects: []repo.Project{{Name: "infra"}, {Name: "dbproxy"}}}

	if err := requireProject(stack, "dbproxy"); err != nil {
		t.Fatalf("declared project rejected: %v", err)
	}
	if err := requireProject(stack, ""); err != nil {
		t.Fatalf("empty name must select the whole stack: %v", err)
	}
	if err := requireProject(stack, "dbproxyy"); err == nil {
		t.Fatal("an undeclared project name was accepted")
	}
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if string(got) != want {
		t.Fatalf("%s: got %q, want %q", path, got, want)
	}
}

// writeStack puts a minimal stack.yml declaring the given projects in a repo.
func writeStack(t *testing.T, repoRoot, stack string, projects ...string) {
	t.Helper()
	body := "name: " + stack + "\nprojects:\n"
	for _, p := range projects {
		body += "  - name: " + p + "\n"
	}
	path := repo.StackFile(repoRoot, stack)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The scope check runs before any file is written or reload hook fired, so it
// must tell a mistyped project (error) apart from a stack this repo simply does
// not declare (not found, no error).
func TestCheckScope(t *testing.T) {
	repoRoot := t.TempDir()
	writeStack(t, repoRoot, "carimco", "infra", "dbproxy")
	env := scopedFileEnv(t.TempDir())

	found, err := checkScope(repoRoot, env, Options{Stack: "carimco", Project: "dbproxy"})
	if !found || err != nil {
		t.Fatalf("declared project: found=%v err=%v", found, err)
	}
	found, err = checkScope(repoRoot, env, Options{Stack: "carimco"})
	if !found || err != nil {
		t.Fatalf("whole stack: found=%v err=%v", found, err)
	}
	found, err = checkScope(repoRoot, env, Options{Stack: "carimco", Project: "backend"})
	if !found || err == nil {
		t.Fatalf("undeclared project must be an error: found=%v err=%v", found, err)
	}
	found, err = checkScope(repoRoot, env, Options{Stack: "nosuch"})
	if found || err != nil {
		t.Fatalf("undeclared stack: found=%v err=%v", found, err)
	}
}

// --force on a narrowed run redeploys what was named; it must not rewrite
// files and bounce their consumers. Proven like the unchanged-value test: a
// file corrupted behind kompensator's back stays corrupted.
func TestForceOnANarrowedRunDoesNotRewriteAnUnchangedManagedFile(t *testing.T) {
	dir := t.TempDir()
	env := scopedFileEnv(dir)
	home := t.TempDir()
	names := runtime.Names{Node: "customer05", Repo: "cd"}
	path := filepath.Join(dir, "pg-primary")

	run := func(opts Options) {
		t.Helper()
		if err := materializeManagedFiles(context.Background(), discardLogger(), names, opts, env); err != nil {
			t.Fatalf("materialize: %v", err)
		}
	}
	run(Options{Home: home, Env: "preprod"})
	if err := os.WriteFile(path, []byte("tampered\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	run(Options{Home: home, Env: "preprod", Stack: "carimco", Force: true})
	assertFileContent(t, path, "tampered\n")

	// A full forced run still restores it.
	run(Options{Home: home, Env: "preprod", Force: true})
	assertFileContent(t, path, "customer05\n")
}

func TestReloadOutsideScope(t *testing.T) {
	haproxy := &repo.SecretReload{Command: []string{"docker", "kill", "-s", "HUP", "{{container:edge/haproxy}}"}}
	recreate := &repo.SecretReload{Recreate: "edge/haproxy"}
	host := &repo.SecretReload{Command: []string{"systemctl", "reload", "nginx"}}

	cases := []struct {
		name   string
		stack  string
		reload *repo.SecretReload
		want   bool
	}{
		{"unnarrowed run", "", haproxy, false},
		{"command into the named stack", "edge", haproxy, false},
		{"command into another stack", "carimco", haproxy, true},
		{"recreate in another stack", "carimco", recreate, true},
		{"host command names no stack", "carimco", host, false},
		{"no reload", "carimco", nil, false},
	}
	for _, tc := range cases {
		if got := reloadOutsideScope(Options{Stack: tc.stack}, tc.reload); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
