package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Secrets holds per-account credentials that are deliberately kept out of
// config.yaml. It is written to secrets.yaml next to the config file with
// 0600 permissions.
type Secrets struct {
	Accounts map[string]AccountSecret `yaml:"accounts"`
	// WebToken is the pre-shared startup token for the web tier login
	// (POST /api/login). Empty means the server generates a random
	// token per startup and prints it to stderr; nothing is written
	// back to this file by the web tier.
	WebToken string `yaml:"web_token,omitempty"`
}

type AccountSecret struct {
	Password   string `yaml:"password,omitempty"`
	Passphrase string `yaml:"passphrase,omitempty"`
	// BecomePassword is the password su asks for when a run step becomes
	// another user. It is deliberately separate from Password: an
	// account that uses SSH password auth and also su's to another user
	// needs two different secrets, and a silent fallback would send the
	// SSH password to su and fail with a confusing auth error.
	BecomePassword string `yaml:"become_password,omitempty"`
}

// Secret label markers. Resolvers match these words in a prompt label to
// pick which stored secret answers it. They live here so the six places
// that resolve secrets (TUI, web, app service) agree on the vocabulary and
// a become prompt can never be answered with the SSH password.
const (
	SecretLabelBecome     = "become"
	SecretLabelPassphrase = "passphrase"
)

// BecomePromptLabel is the label passed to a SecretPrompt when a become
// (su) password is needed. It carries SecretLabelBecome so resolvers route
// it to BecomePassword rather than Password.
func BecomePromptLabel(user string) string {
	if user == "" {
		return SecretLabelBecome + " password"
	}
	return fmt.Sprintf("%s password for %s", SecretLabelBecome, user)
}

// Lookup resolves a prompt label to the stored secret it names. ok is
// false when nothing is stored for that label. Order matters: the become
// label is checked first so an account with both secrets set can never
// answer a su prompt with the SSH password.
func (s AccountSecret) Lookup(label string) (string, bool) {
	normalized := strings.ToLower(label)
	switch {
	case strings.Contains(normalized, SecretLabelBecome):
		if s.BecomePassword != "" {
			return s.BecomePassword, true
		}
		return "", false
	case strings.Contains(normalized, SecretLabelPassphrase):
		if s.Passphrase != "" {
			return s.Passphrase, true
		}
		return "", false
	default:
		if s.Password != "" {
			return s.Password, true
		}
		return "", false
	}
}

// Set stores value in the field the label names, mirroring Lookup. Keeping
// both in one place is what stops a typed su password from being saved over
// the SSH password by the web tier.
func (s AccountSecret) Set(label, value string) AccountSecret {
	normalized := strings.ToLower(label)
	switch {
	case strings.Contains(normalized, SecretLabelBecome):
		s.BecomePassword = value
	case strings.Contains(normalized, SecretLabelPassphrase):
		s.Passphrase = value
	default:
		s.Password = value
	}
	return s
}

// SecretsPath returns the secrets file path for a given config path.
func SecretsPath(configPath string) string {
	return filepath.Join(filepath.Dir(ExpandPath(configPath)), "secrets.yaml")
}

// LoadSecrets reads the secrets file, returning an empty set when the file
// does not exist yet.
func LoadSecrets(path string) (*Secrets, error) {
	data, err := os.ReadFile(ExpandPath(path))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Secrets{Accounts: map[string]AccountSecret{}}, nil
		}
		return nil, err
	}
	var s Secrets
	if err := yaml.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	if s.Accounts == nil {
		s.Accounts = map[string]AccountSecret{}
	}
	return &s, nil
}

// Save writes the secrets file with 0600 permissions, creating parent
// directories as needed. It holds the advisory config lock while writing,
// sharing the same lockfile as Config.Save.
func (s *Secrets) Save(path string) error {
	lock, err := Lock(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	path = ExpandPath(path)
	if s.Accounts == nil {
		s.Accounts = map[string]AccountSecret{}
	}
	data, err := yaml.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}
