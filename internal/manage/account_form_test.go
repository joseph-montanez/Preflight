package manage

import (
	"path/filepath"
	"strings"
	"testing"

	"preflight/internal/config"
)

func TestParseKeepAliveField(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		want    *int
		wantErr string
	}{
		{"empty means default", "", nil, ""},
		{"blank means default", "   ", nil, ""},
		{"zero disables", "0", config.KeepAliveIntervalPtr(0), ""},
		{"custom value", "30", config.KeepAliveIntervalPtr(30), ""},
		{"whitespace tolerated", "  60 ", config.KeepAliveIntervalPtr(60), ""},
		{"minimum bound", "10", config.KeepAliveIntervalPtr(10), ""},
		{"maximum bound", "3600", config.KeepAliveIntervalPtr(3600), ""},
		{"too small", "5", nil, "keep-alive must be 0 (off)"},
		{"negative", "-1", nil, "keep-alive must be 0 (off)"},
		{"too large", "3601", nil, "keep-alive must be 0 (off)"},
		{"not a number", "abc", nil, "keep-alive must be 0 (off)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseKeepAliveField(tc.input)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseKeepAliveField(%q) = %v, %v; want error containing %q", tc.input, got, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseKeepAliveField(%q): %v", tc.input, err)
			}
			if (got == nil) != (tc.want == nil) {
				t.Fatalf("parseKeepAliveField(%q) = %v, want %v", tc.input, got, tc.want)
			}
			if got != nil && *got != *tc.want {
				t.Fatalf("parseKeepAliveField(%q) = %d, want %d", tc.input, *got, *tc.want)
			}
		})
	}
}

// TestKeepAliveSurvivesUnrelatedEdit proves the Manage round-trip keeps
// the setting: opening the form must show the stored value, saving
// without touching it must preserve it, and an invalid value must be
// rejected without clobbering the account.
func TestKeepAliveSurvivesUnrelatedEdit(t *testing.T) {
	cfg := &config.Config{Accounts: []config.Account{{
		ID: "a1", Protocol: "sftp", Host: "h", Port: 22,
		Auth:              config.Auth{Type: "key", Username: "u", KeyPath: "~/.ssh/id_ed25519"},
		KeepAliveInterval: config.KeepAliveIntervalPtr(45),
	}}}
	mm := New(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	mm.openAccountForm(0)
	if mm.form == nil {
		t.Fatal("expected account form to open")
	}
	if got := mm.form.byTag(tagKeepalive).Value; got != "45" {
		t.Fatalf("keep-alive field = %q, want 45", got)
	}
	// Save untouched: the custom value must survive.
	if err := mm.form.onSave(mm.form); err != nil {
		t.Fatalf("save: %v", err)
	}
	if got := cfg.Accounts[0].KeepAliveInterval; got == nil || *got != 45 {
		t.Fatalf("keep-alive after save = %v, want 45", got)
	}
	// Explicit 0 disables.
	mm.form.setValue(mm.form.byTagIdx(tagKeepalive), "0")
	if err := mm.form.onSave(mm.form); err != nil {
		t.Fatalf("save with 0: %v", err)
	}
	if got := cfg.Accounts[0].KeepAliveInterval; got == nil || *got != 0 {
		t.Fatalf("keep-alive after disabling = %v, want 0", got)
	}
	// Invalid values are rejected and leave the account alone.
	mm.form.setValue(mm.form.byTagIdx(tagKeepalive), "5")
	if err := mm.form.onSave(mm.form); err == nil || !strings.Contains(err.Error(), "keep-alive") {
		t.Fatalf("invalid keep-alive should fail validation, got %v", err)
	}
	if got := cfg.Accounts[0].KeepAliveInterval; got == nil || *got != 0 {
		t.Fatalf("failed save must not clobber keep-alive, got %v", got)
	}
}

func TestKeepAliveFieldDefaultsEmpty(t *testing.T) {
	cfg := &config.Config{}
	mm := New(cfg, filepath.Join(t.TempDir(), "config.yaml"))
	mm.openAccountForm(-1)
	if mm.form == nil {
		t.Fatal("expected new-account form to open")
	}
	// Unset shows empty with the default as placeholder; saving keeps nil.
	fld := mm.form.byTag(tagKeepalive)
	if fld == nil {
		t.Fatal("new-account form has no keep-alive field")
	}
	if fld.Value != "" {
		t.Fatalf("unset keep-alive should render empty, got %q", fld.Value)
	}
	if fld.Placeholder != "60" {
		t.Fatalf("keep-alive placeholder = %q, want the 60s default", fld.Placeholder)
	}
	a := accountFromForm(mm.form)
	if a.KeepAliveInterval != nil {
		t.Fatalf("empty keep-alive field should map to nil, got %v", a.KeepAliveInterval)
	}
}
