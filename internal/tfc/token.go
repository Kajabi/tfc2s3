package tfc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DiscoverToken finds an API token for hostname the same way the
// Terraform CLI does: the TF_TOKEN_<hostname> environment variable, then
// the credentials file written by `terraform login`. TFE_TOKEN is checked
// first for compatibility with the tfe provider. It returns the token and
// a short description of where it came from.
func DiscoverToken(hostname string) (token, source string, err error) {
	if hostname == "" {
		hostname = DefaultHostname
	}
	if t := os.Getenv("TFE_TOKEN"); t != "" {
		return t, "TFE_TOKEN", nil
	}
	envName := "TF_TOKEN_" + strings.NewReplacer(".", "_", "-", "__").Replace(hostname)
	if t := os.Getenv(envName); t != "" {
		return t, envName, nil
	}

	path := os.Getenv("TF_CLI_CONFIG_FILE")
	if path == "" || !strings.HasSuffix(path, ".json") {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", "", fmt.Errorf("no token in TFE_TOKEN or %s, and no home directory: %w", envName, herr)
		}
		path = filepath.Join(home, ".terraform.d", "credentials.tfrc.json")
	}
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		return "", "", fmt.Errorf("no token in TFE_TOKEN or %s, and %s is unreadable (run `terraform login`)", envName, path)
	}
	var creds struct {
		Credentials map[string]struct {
			Token string `json:"token"`
		} `json:"credentials"`
	}
	if jerr := json.Unmarshal(data, &creds); jerr != nil {
		return "", "", fmt.Errorf("parsing %s: %w", path, jerr)
	}
	if c, ok := creds.Credentials[hostname]; ok && c.Token != "" {
		return c.Token, path, nil
	}
	return "", "", fmt.Errorf("no token for %s in TFE_TOKEN, %s or %s (run `terraform login %s`)", hostname, envName, path, hostname)
}
