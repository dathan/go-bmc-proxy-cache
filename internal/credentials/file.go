package credentials

import (
	"fmt"
	"os"
	"path"
	"strings"
	"sync/atomic"

	"gopkg.in/yaml.v3"
)

// fileEntry is one entry in credentials.yaml.
type fileEntry struct {
	Host     string `yaml:"host"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type credentialsFile struct {
	Credentials []fileEntry `yaml:"credentials"`
}

// FileProvider loads credentials from a YAML file and matches hosts by glob pattern.
type FileProvider struct {
	entries atomic.Pointer[[]fileEntry]
}

// NewFileProvider loads the credentials file. If the file does not exist, the
// provider returns no matches (not an error — Vault or headers may cover it).
func NewFileProvider(filePath string) (*FileProvider, error) {
	fp := &FileProvider{}
	if err := fp.load(filePath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("loading credentials file %s: %w", filePath, err)
	}
	return fp, nil
}

func (fp *FileProvider) load(filePath string) error {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return err
	}
	var cf credentialsFile
	if err := yaml.Unmarshal(data, &cf); err != nil {
		return fmt.Errorf("parsing credentials file: %w", err)
	}
	entries := cf.Credentials
	fp.entries.Store(&entries)
	return nil
}

// Lookup returns the first matching entry for bmcHost, using glob pattern matching.
func (fp *FileProvider) Lookup(bmcHost string) *Credentials {
	ptr := fp.entries.Load()
	if ptr == nil {
		return nil
	}
	host := strings.ToLower(bmcHost)
	for _, e := range *ptr {
		matched, err := path.Match(strings.ToLower(e.Host), host)
		if err == nil && matched {
			return &Credentials{Username: e.Username, Password: e.Password}
		}
	}
	return nil
}
