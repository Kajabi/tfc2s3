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
	envName := tokenEnvName(hostname)
	if t := os.Getenv(envName); t != "" {
		return t, envName, nil
	}

	path, herr := CredentialsFile()
	if herr != nil {
		return "", "", fmt.Errorf("no token in TFE_TOKEN or %s, and no home directory: %w", envName, herr)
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

// TokenEnv returns the name of the environment variable that supplies the
// token for hostname, or "" when none is set. Such a variable takes
// precedence over the credentials file.
func TokenEnv(hostname string) string {
	if hostname == "" {
		hostname = DefaultHostname
	}
	if os.Getenv("TFE_TOKEN") != "" {
		return "TFE_TOKEN"
	}
	if name := tokenEnvName(hostname); os.Getenv(name) != "" {
		return name
	}
	return ""
}

func tokenEnvName(hostname string) string {
	return "TF_TOKEN_" + strings.NewReplacer(".", "_", "-", "__").Replace(hostname)
}

// TokenSettingsURL is the page where a user creates an API token.
func TokenSettingsURL(hostname string) string {
	if hostname == "" {
		hostname = DefaultHostname
	}
	if !strings.Contains(hostname, "://") {
		hostname = "https://" + hostname
	}
	return strings.TrimRight(hostname, "/") + "/app/settings/tokens"
}

// CredentialsFile returns the path of the file `terraform login` writes.
func CredentialsFile() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".terraform.d", "credentials.tfrc.json"), nil
}

// SaveToken stores token for hostname in the Terraform CLI credentials
// file, exactly as `terraform login` would, keeping every other entry and
// field already in the file.
func SaveToken(hostname, token string) (string, error) {
	if hostname == "" {
		hostname = DefaultHostname
	}
	path, err := CredentialsFile()
	if err != nil {
		return "", err
	}
	doc := map[string]json.RawMessage{}
	if data, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &doc); err != nil {
			return "", fmt.Errorf("%s is not valid JSON; not overwriting it: %w", path, err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	creds := map[string]json.RawMessage{}
	if raw, ok := doc["credentials"]; ok {
		if err := json.Unmarshal(raw, &creds); err != nil {
			return "", fmt.Errorf("%s has an unexpected shape; not overwriting it: %w", path, err)
		}
	}
	entry, _ := json.Marshal(map[string]string{"token": token})
	creds[hostname] = entry
	doc["credentials"], _ = json.Marshal(creds)
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".credentials-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(append(out, '\n')); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}
