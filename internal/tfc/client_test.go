package tfc

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestTokenIsSentOnlyToTrustedHosts(t *testing.T) {
	for _, tc := range []struct {
		api, download string
		want          bool
	}{
		{"app.terraform.io", "https://archivist.terraform.io/v1/object/abc", true},
		{"app.eu.terraform.io", "https://archivist.eu.terraform.io/v1/object/abc", true},
		{"app.terraform.io", "https://app.terraform.io/api/state", true},
		{"tfe.example.com", "https://tfe.example.com/_archivist/v1/object/abc", true},
		{"app.terraform.io", "https://terraform.io.evil.example/x", false},
		{"app.terraform.io", "https://evilterraform.io/x", false},
		{"app.terraform.io", "http://archivist.terraform.io/x", false},
		{"tfe.example.com", "https://other.example.com/x", false},
		{"tfe.example.com", "https://tfe.example.com:8443/x", false},
		{"tfe.example.com", "https://archivist.terraform.io/x", false},
	} {
		c, err := New(tc.api, "tok", "")
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(tc.download)
		if got := c.trusts(u); got != tc.want {
			t.Errorf("api %s, download %s: trusts = %v, want %v", tc.api, tc.download, got, tc.want)
		}
	}
}

func TestDiscoverToken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TFE_TOKEN", "")
	t.Setenv("TF_CLI_CONFIG_FILE", "")
	t.Setenv("TF_TOKEN_app_terraform_io", "")
	t.Setenv("TF_TOKEN_tfe_my__corp_example", "")

	if _, _, err := DiscoverToken("app.terraform.io"); err == nil {
		t.Fatal("expected an error with no token anywhere")
	}

	os.MkdirAll(filepath.Join(home, ".terraform.d"), 0o700)
	os.WriteFile(filepath.Join(home, ".terraform.d", "credentials.tfrc.json"),
		[]byte(`{"credentials":{"app.terraform.io":{"token":"from-file"}}}`), 0o600)
	if tok, _, err := DiscoverToken(""); err != nil || tok != "from-file" {
		t.Errorf("credentials file: %q %v", tok, err)
	}
	if _, _, err := DiscoverToken("tfe.my-corp.example"); err == nil {
		t.Errorf("a token for another host must not be reused")
	}

	t.Setenv("TF_TOKEN_tfe_my__corp_example", "from-host-env")
	if tok, src, _ := DiscoverToken("tfe.my-corp.example"); tok != "from-host-env" || src != "TF_TOKEN_tfe_my__corp_example" {
		t.Errorf("host env: %q from %s", tok, src)
	}

	t.Setenv("TFE_TOKEN", "from-tfe-token")
	if tok, _, _ := DiscoverToken("app.terraform.io"); tok != "from-tfe-token" {
		t.Errorf("TFE_TOKEN should win: %q", tok)
	}
}

func TestTokenEnv(t *testing.T) {
	t.Setenv("TFE_TOKEN", "")
	t.Setenv("TF_TOKEN_app_terraform_io", "")
	if got := TokenEnv("app.terraform.io"); got != "" {
		t.Errorf("TokenEnv with nothing set = %q", got)
	}
	t.Setenv("TF_TOKEN_app_terraform_io", "x")
	if got := TokenEnv(""); got != "TF_TOKEN_app_terraform_io" {
		t.Errorf("TokenEnv = %q, want the host variable", got)
	}
	t.Setenv("TFE_TOKEN", "y")
	if got := TokenEnv("app.terraform.io"); got != "TFE_TOKEN" {
		t.Errorf("TokenEnv = %q, want TFE_TOKEN", got)
	}
}
