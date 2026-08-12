package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestManagerRoundTrip(t *testing.T) {
	m, err := Open(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := m.Get()
	cfg.ImageDeliveryMode = "local_url"
	if err = m.Save(cfg); err != nil {
		t.Fatal(err)
	}
	m2, err := Open(m.Path())
	if err != nil {
		t.Fatal(err)
	}
	if m2.Get().ImageDeliveryMode != "local_url" {
		t.Fatal("config did not persist")
	}
}

func TestProxyEnvironmentOverride(t *testing.T) {
	t.Setenv("ADOBE2API_PROXY", "http://host.docker.internal:7890")
	m, err := Open(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Get(); !got.UseProxy || got.ProxyURL != os.Getenv("ADOBE2API_PROXY") {
		t.Fatalf("config=%+v", got)
	}
}
func TestRejectsInvalidDelivery(t *testing.T) {
	cfg := Default()
	cfg.ImageDeliveryMode = "bad"
	if cfg.Validate() == nil {
		t.Fatal("expected error")
	}
}
