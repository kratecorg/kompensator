package admin

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kratecorg/kompensator/internal/config"
	"github.com/kratecorg/kompensator/internal/secrets"
)

// rekeyFixture is a deployment repo with two nodes and two environments, each
// pinned to one of the nodes:
//
//	one: stack app + file secret cert on node a, both readable by the controller
//	two: stack app + file secret cert on node b; the file secret was encrypted
//	     by somebody else, so the controller cannot decrypt it
type rekeyFixture struct {
	home, dest         string
	recipientA         string
	recipientB         string
	identityA          string // path to node a's private key
	controllerIdentity string
}

func newRekeyFixture(t *testing.T) rekeyFixture {
	t.Helper()
	f := rekeyFixture{home: t.TempDir(), dest: t.TempDir()}

	controller, _, err := secrets.LoadOrCreateIdentity(f.home)
	if err != nil {
		t.Fatal(err)
	}
	f.controllerIdentity = secrets.KeyPath(f.home)
	privA, recA, err := secrets.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	_, recB, err := secrets.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	_, stranger, err := secrets.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	f.recipientA, f.recipientB = recA, recB
	f.identityA = filepath.Join(t.TempDir(), "a.key")
	if err := secrets.WriteIdentity(f.identityA, privA); err != nil {
		t.Fatal(err)
	}

	f.write(t, "inventory/nodes.yml", []byte("nodes:\n"+
		"  - name: a\n    location: /a\n    ageRecipient: "+recA+"\n"+
		"  - name: b\n    location: /b\n    ageRecipient: "+recB+"\n"))
	for env, node := range map[string]string{"one": "a", "two": "b"} {
		f.write(t, "environments/"+env+"/env.yml", []byte("name: "+env+"\n"+
			"stacks:\n  - name: app\n    nodes: ["+node+"]\n"+
			"secrets:\n  - name: cert\n    nodes: ["+node+"]\n"+
			"    file:\n      path: /tmp/cert.pem\n      mode: \"0600\"\n"))
	}

	stackOne, err := secrets.EncryptMap([]string{controller}, map[string]string{"KEY": "one"})
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "environments/one/secrets/app.yml.age", stackOne)
	certOne, err := secrets.Encrypt([]string{controller}, []byte("cert one"))
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "environments/one/secrets/files/cert.age", certOne)

	stackTwo, err := secrets.EncryptMap([]string{controller, recB}, map[string]string{"KEY": "two"})
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "environments/two/secrets/app.yml.age", stackTwo)
	certTwo, err := secrets.Encrypt([]string{stranger, recB}, []byte("cert two"))
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "environments/two/secrets/files/cert.age", certTwo)
	return f
}

func (f rekeyFixture) write(t *testing.T, rel string, data []byte) {
	t.Helper()
	full := filepath.Join(f.dest, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f rekeyFixture) read(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.dest, rel))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// A rekey narrowed to a new node covers exactly the secrets that node is a
// recipient of, and the node can then decrypt them.
func TestPlanRekeyOnlyForRecipient(t *testing.T) {
	f := newRekeyFixture(t)

	planned, err := planRekey(quietLog(), f.dest, f.home, "one", f.recipientA)
	if err != nil {
		t.Fatal(err)
	}
	if len(planned) != 2 {
		t.Fatalf("planned %d files, want the stack map and the file secret", len(planned))
	}
	for _, p := range planned {
		if strings.HasSuffix(p.path, ".yml.age") {
			values, err := secrets.DecryptMap(f.identityA, p.cipher)
			if err != nil || values["KEY"] != "one" {
				t.Errorf("node a cannot read %s: %v %v", p.path, values, err)
			}
			continue
		}
		plain, err := secrets.Decrypt(f.identityA, p.cipher)
		if err != nil || string(plain) != "cert one" {
			t.Errorf("node a cannot read %s: %q %v", p.path, plain, err)
		}
	}

	planned, err = planRekey(quietLog(), f.dest, f.home, "one", f.recipientB)
	if err != nil {
		t.Fatal(err)
	}
	if len(planned) != 0 {
		t.Errorf("planned %d files for a node the environment is not pinned to", len(planned))
	}
}

// Adding node a must not fail on environment two: its file secret cannot be
// decrypted by the controller, but node a is no recipient of it.
func TestPlanRekeySkipsForeignSecretOfOtherNodes(t *testing.T) {
	f := newRekeyFixture(t)

	planned, err := planRekey(quietLog(), f.dest, f.home, "two", f.recipientA)
	if err != nil {
		t.Fatalf("rekey for node a touched a secret pinned to node b: %v", err)
	}
	if len(planned) != 0 {
		t.Errorf("planned %d files, want none", len(planned))
	}
}

// A full rekey that hits an undecryptable blob fails as a whole and leaves the
// checkout untouched, including the stack map it could have rekeyed.
func TestRekeyEnvWritesNothingOnDecryptFailure(t *testing.T) {
	f := newRekeyFixture(t)
	const stack = "environments/two/secrets/app.yml.age"
	before := f.read(t, stack)

	err := rekeyEnv(t.Context(), quietLog(), config.Repo{Name: "cd", Branch: "main"}, f.dest, f.home, "two", "")
	if err == nil || !strings.Contains(err.Error(), "cert.age") {
		t.Fatalf("err = %v, want the decrypt failure of cert.age", err)
	}
	if !bytes.Equal(before, f.read(t, stack)) {
		t.Error("stack map was rewritten although the rekey failed")
	}
}
