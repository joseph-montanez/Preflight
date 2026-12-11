package main

import (
	"testing"
)

func TestValidateScope(t *testing.T) {
	valid := []string{"src", "src/main.go", "a/b/c.txt", "file.php"}
	for _, s := range valid {
		if err := validateScope(s); err != nil {
			t.Errorf("validateScope(%q) unexpectedly failed: %v", s, err)
		}
	}

	invalid := []string{"/root", "../parent", "a/../b", ".."}
	for _, s := range invalid {
		if err := validateScope(s); err == nil {
			t.Errorf("validateScope(%q) should have failed", s)
		}
	}
}
