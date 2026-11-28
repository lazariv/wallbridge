package eebus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/enbility/ship-go/cert"

	"github.com/lazariv/wallbridge/internal/box"
	"github.com/lazariv/wallbridge/internal/eventlog"
)

// An identity taken over from evcc must keep its SKI, the one registered with the grid operator.
// Runs only when pointed at a real identity:
//
//	WALLBRIDGE_EEBUS_DIR=/path/with/eebus-{cert,key}.pem WALLBRIDGE_EEBUS_SKI=<40 hex digits> go test ./internal/eebus
func TestKeepsIdentity(t *testing.T) {
	dir, want := os.Getenv("WALLBRIDGE_EEBUS_DIR"), os.Getenv("WALLBRIDGE_EEBUS_SKI")
	if dir == "" || want == "" {
		t.Skip("WALLBRIDGE_EEBUS_DIR / WALLBRIDGE_EEBUS_SKI not set")
	}
	log, _ := eventlog.New("")
	e, err := New(Config{Port: 47120, CertFile: filepath.Join(dir, "eebus-cert.pem"),
		KeyFile: filepath.Join(dir, "eebus-key.pem")}, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.SKI(); got != strings.ToLower(want) {
		t.Fatalf("SKI %s, registered %s", got, want)
	}
}

// A new identity loads, gives the SKI it reported, and is never overwritten.
func TestCreateIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "id")
	ski, err := CreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ski) != 40 {
		t.Fatalf("SKI %q", ski)
	}
	if fi, err := os.Stat(filepath.Join(dir, "eebus-key.pem")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", fi, err)
	}
	log, _ := eventlog.New("")
	e, err := New(Config{Port: 47122, CertFile: filepath.Join(dir, "eebus-cert.pem"),
		KeyFile: filepath.Join(dir, "eebus-key.pem")}, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	if e.SKI() != ski {
		t.Fatalf("loaded SKI %s, created %s", e.SKI(), ski)
	}
	if _, err := CreateIdentity(dir); err == nil {
		t.Fatal("an existing identity was overwritten")
	}
}

// Without a Steuerbox SKI there is no §14a obligation: no failsafe, no limit.
func TestNotCommissionedNoLimit(t *testing.T) {
	c, err := cert.CreateCertificate("Test", "Test", "DE", "Bridge-Test")
	if err != nil {
		t.Fatal(err)
	}
	log, _ := eventlog.New("")
	var got []box.GridLimit
	e, err := New(Config{Port: 47121, Certificate: &c}, log, func(g box.GridLimit) { got = append(got, g) })
	if err != nil {
		t.Fatal(err)
	}
	e.step()
	e.step()
	if len(got) != 1 || got[0].Active {
		t.Fatalf("limits applied: %+v", got)
	}
	if st := e.Status(); st.State != StateNotCommissioned {
		t.Fatalf("state %s", st.State)
	}
}
