package client

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// DefaultURL is used when no URL is configured: a local `burrow up local` or `burrow serve`.
const DefaultURL = "http://127.0.0.1:8090"

// ConfigDir is where the CLI keeps its state (~/.burrow, or BURROW_HOME).
func ConfigDir() string {
	if d := os.Getenv("BURROW_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".burrow")
}

func credsPath() string { return filepath.Join(ConfigDir(), "credentials.json") }

type credsFile struct {
	Current string            `json:"current"`
	Tokens  map[string]string `json:"tokens"`
}

func loadCreds() credsFile {
	var c credsFile
	if raw, err := os.ReadFile(credsPath()); err == nil {
		_ = json.Unmarshal(raw, &c)
	}
	if c.Tokens == nil {
		c.Tokens = map[string]string{}
	}
	return c
}

// SaveToken stores a token for url (file mode 0600) and makes url the current server.
func SaveToken(url, token string) error {
	c := loadCreds()
	url = strings.TrimRight(url, "/")
	c.Current = url
	if token == "" {
		delete(c.Tokens, url)
	} else {
		c.Tokens[url] = token
	}
	if err := os.MkdirAll(ConfigDir(), 0o700); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(c, "", "  ")
	return writePrivate(credsPath(), raw)
}

// writePrivate writes data to path with mode 0600 through a temporary file and a rename, so a
// crash never leaves a half-written file and an existing file with a wider mode ends up 0600.
func writePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".credentials-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Resolve picks the server URL and token: flags, then BURROW_URL / BURROW_TOKEN, then the stored login.
func Resolve(flagURL, flagToken string) (string, string) {
	c := loadCreds()
	url := firstNonEmpty(flagURL, os.Getenv("BURROW_URL"), c.Current, DefaultURL)
	url = strings.TrimRight(url, "/")
	token := firstNonEmpty(flagToken, os.Getenv("BURROW_TOKEN"), c.Tokens[url])
	return url, token
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
