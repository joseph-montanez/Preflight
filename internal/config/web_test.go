package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestWebDefaults(t *testing.T) {
	got := WebConfig{}.WithDefaults()
	if got.Addr != DefaultWebAddr {
		t.Fatalf("Addr = %q, want %q", got.Addr, DefaultWebAddr)
	}
	if got.BrowseTimeoutSecs != DefaultWebBrowseTimeoutSecs {
		t.Fatalf("BrowseTimeoutSecs = %d, want %d", got.BrowseTimeoutSecs, DefaultWebBrowseTimeoutSecs)
	}
	if got.Workers != DefaultWebWorkers || got.Compare != DefaultWebCompare {
		t.Fatalf("Workers/Compare = %d/%d, want %d/%d", got.Workers, got.Compare, DefaultWebWorkers, DefaultWebCompare)
	}
	if err := (WebConfig{}).Validate(); err != nil {
		t.Fatalf("zero WebConfig should validate via defaults: %v", err)
	}
}

func TestWebValidateRejectsBadValues(t *testing.T) {
	tests := []struct {
		name string
		mut  func(*WebConfig)
		want string
	}{
		{name: "bad addr", mut: func(w *WebConfig) { w.Addr = "not-an-addr" }, want: "web.addr"},
		{name: "half TLS cert", mut: func(w *WebConfig) { w.TLSCertFile = "c.pem" }, want: "tls_cert_file"},
		{name: "half TLS key", mut: func(w *WebConfig) { w.TLSKeyFile = "k.pem" }, want: "tls_cert_file"},
		{name: "timeout zero", mut: func(w *WebConfig) { w.BrowseTimeoutSecs = -1 }, want: "browse_timeout_secs"},
		{name: "workers zero", mut: func(w *WebConfig) { w.Workers = 99 }, want: "web.workers"},
		{name: "compare out of range", mut: func(w *WebConfig) { w.Compare = 100 }, want: "web.compare"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := WebConfig{}.WithDefaults()
			tt.mut(&w)
			err := w.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestWebRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := &Config{
		Editor: "hx",
		Web: WebConfig{
			Addr: "127.0.0.1:8443", TLSCertFile: "c.pem", TLSKeyFile: "k.pem",
			BrowseTimeoutSecs: 10, Workers: 2, Compare: 2,
		},
	}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Web.Addr != "127.0.0.1:8443" || got.Web.TLSCertFile != "c.pem" || got.Web.BrowseTimeoutSecs != 10 {
		t.Fatalf("web round-trip mismatch: %+v", got.Web)
	}
}

func TestExampleConfigParses(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Skipf("example config not found: %v", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Web.Validate(); err != nil {
		t.Fatalf("example web section invalid: %v", err)
	}
}

func TestLockAndUnlock(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	first, err := Lock(cfgPath)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}
	if _, err := os.Stat(LockPath(cfgPath)); err != nil {
		t.Fatalf("lockfile missing: %v", err)
	}
	// Reentrant: nested lock for the same path succeeds without blocking.
	second, err := Lock(cfgPath)
	if err != nil {
		t.Fatalf("nested Lock: %v", err)
	}
	if err := second.Unlock(); err != nil {
		t.Fatalf("nested Unlock: %v", err)
	}
	// The outer hold still stands: Save (which locks internally) works.
	cfg := &Config{Editor: "hx"}
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("Save under held lock: %v", err)
	}
	if err := first.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	// Double unlock is a no-op.
	if err := first.Unlock(); err != nil {
		t.Fatalf("second Unlock: %v", err)
	}
}
