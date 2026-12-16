package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Kajabi/tfc2s3/internal/store"
	"github.com/Kajabi/tfc2s3/internal/tfctest"
	"github.com/Kajabi/tfc2s3/internal/ui"
)

// script is a Prompter that answers from a list, matched by a fragment of
// the question's title, and fails the test on a question it has no answer
// for.
type script struct {
	t       *testing.T
	answers []answer
	asked   []string
}

type answer struct {
	title string
	value any
}

func (s *script) next(title string) any {
	s.t.Helper()
	s.asked = append(s.asked, title)
	for i, a := range s.answers {
		if strings.Contains(title, a.title) {
			s.answers = append(s.answers[:i], s.answers[i+1:]...)
			return a.value
		}
	}
	s.t.Fatalf("unexpected question %q", title)
	return nil
}

func (s *script) text(title string, validate func(string) error) (string, error) {
	s.t.Helper()
	v := s.next(title).(string)
	if validate != nil {
		if err := validate(v); err != nil {
			s.t.Fatalf("answer %q to %q fails validation: %v", v, title, err)
		}
	}
	return v, nil
}

func (s *script) Input(title, _, _, _ string, validate func(string) error) (string, error) {
	return s.text(title, validate)
}
func (s *script) Secret(title, _ string, validate func(string) error) (string, error) {
	return s.text(title, validate)
}
func (s *script) Select(title, _ string, options []ui.Option, _ string) (string, error) {
	s.t.Helper()
	v := s.next(title).(string)
	for _, o := range options {
		if o.Value == v {
			return v, nil
		}
	}
	s.t.Fatalf("answer %q is not an option of %q: %v", v, title, options)
	return "", nil
}
func (s *script) MultiSelect(title, _ string, _ []ui.Option) ([]string, error) {
	return s.next(title).([]string), nil
}
func (s *script) Confirm(title, _ string, _ bool) (bool, error) {
	return s.next(title).(bool), nil
}

type harness struct {
	*app
	out, errOut *bytes.Buffer
	script      *script
	home        string
}

// newHarness returns an app wired to buffers and a scripted prompter, with
// an empty home directory and no credentials in the environment.
func newHarness(t *testing.T, answers ...answer) *harness {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"TFE_TOKEN", "TF_CLI_CONFIG_FILE", "TF_CLOUD_ORGANIZATION", "TF_CLOUD_HOSTNAME", "CI"} {
		t.Setenv(k, "")
	}
	h := &harness{out: &bytes.Buffer{}, errOut: &bytes.Buffer{}, home: home}
	h.script = &script{t: t, answers: answers}
	h.app = newApp(strings.NewReader(""), h.out, h.errOut)
	h.app.prompt = h.script
	h.app.terminal = true
	h.app.whoAmI = func(context.Context, store.S3Options) (store.Identity, error) {
		t.Fatal("AWS was contacted unexpectedly")
		return store.Identity{}, nil
	}
	return h
}

func (h *harness) mustRun(t *testing.T, want int, args ...string) {
	t.Helper()
	if got := h.run(context.Background(), args); got != want {
		t.Fatalf("exit %d, want %d\nstderr:\n%s", got, want, h.errOut)
	}
	if len(h.script.answers) != 0 {
		t.Errorf("questions never asked: %+v\nasked: %q", h.script.answers, h.script.asked)
	}
}

func saveToken(t *testing.T, home, host string) {
	t.Helper()
	dir := filepath.Join(home, ".terraform.d")
	os.MkdirAll(dir, 0o700)
	body, _ := json.Marshal(map[string]any{"credentials": map[string]any{host: map[string]string{"token": tfctest.Token}}})
	if err := os.WriteFile(filepath.Join(dir, "credentials.tfrc.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWizardAsksForEverythingMissing(t *testing.T) {
	f := tfctest.New(t)
	dest := filepath.Join(t.TempDir(), "out")
	h := newHarness(t,
		answer{"API token", "a-mistyped-token"},
		answer{"API token", tfctest.Token},
		answer{"Save this token", true},
		answer{"Which workspaces", "pick"},
		answer{"Pick workspaces", []string{"app-prod", "app-dev"}},
		answer{"Where should the state go", dest},
		answer{"How should the files be named", "default"},
		answer{"earlier state version", false},
		answer{"rehearsal or the real cutover", "rehearsal"},
		answer{"Ready?", "dry"},
		answer{"for real now", true},
	)
	h.mustRun(t, 0, "wizard", "--hostname", f.URL)

	stderr := h.errOut.String()
	for _, want := range []string{
		"No Terraform Cloud token found",
		"rejected that token",
		"Signed in to",
		"ada",
		"Organization", // the only organization is chosen without asking
		"would be copied",
		"2 workspaces: 2 copied",
		"rehearsal",
		"tfc2s3 export --org acme --hostname " + f.URL + " --workspace app-prod,app-dev --to " + dest,
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("output is missing %q\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, tfctest.Token) || strings.Contains(stderr, "a-mistyped-token") {
		t.Errorf("a token was printed:\n%s", stderr)
	}
	if h.out.Len() != 0 {
		t.Errorf("the walk-through wrote to stdout: %s", h.out)
	}

	for _, p := range []string{"app-dev/terraform.tfstate", "app-prod/terraform.tfstate"} {
		if _, err := os.Stat(filepath.Join(dest, p)); err != nil {
			t.Errorf("missing %s: %v", p, err)
		}
	}
	if len(f.Locked()) != 0 {
		t.Errorf("a rehearsal locked workspaces: %v", f.Locked())
	}

	// The token was saved where `terraform login` keeps it, owner-only.
	creds := filepath.Join(h.home, ".terraform.d", "credentials.tfrc.json")
	fi, err := os.Stat(creds)
	if err != nil {
		t.Fatalf("token not saved: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("credentials file mode %v, want 0600", fi.Mode().Perm())
	}
	if body, _ := os.ReadFile(creds); !strings.Contains(string(body), tfctest.Token) {
		t.Errorf("credentials file does not hold the token: %s", body)
	}
}

func TestWizardSignsInToAWSAndWarnsAboutVersioning(t *testing.T) {
	f := tfctest.New(t)
	local := t.TempDir()
	h := newHarness(t,
		answer{"Which workspaces", "tag"},
		answer{"Which tag", "env:prod"},
		answer{"Where should the state go", "s3://first-bucket/tfc"},
		answer{"How should tfc2s3 sign in to AWS", "profile"},
		answer{"Which profile", "prod-admin"},
		answer{"Use this bucket anyway", false}, // versioning is off: go back
		answer{"Where should the state go", "s3://good-bucket"},
		answer{"How should the files be named", "custom"},
		answer{"Key template", "env:/{{.Workspace}}/app/terraform.tfstate"},
		answer{"earlier state version", true},
		answer{"rehearsal or the real cutover", "cutover"},
		answer{"Ready?", "copy"},
	)
	saveToken(t, h.home, f.URL)
	h.profiles = func() []string { return []string{"dev-admin", "prod-admin"} }
	h.whoAmI = func(_ context.Context, o store.S3Options) (store.Identity, error) {
		if o.Profile != "prod-admin" {
			return store.Identity{}, fmt.Errorf("%w: failed to refresh cached SSO token", store.ErrNoCredentials)
		}
		return store.Identity{Account: "123456789012", ARN: "arn:aws:sts::123456789012:assumed-role/Admin/ada"}, nil
	}
	h.checkBucket = func(_ context.Context, dest string, _ store.S3Options) (store.BucketInfo, error) {
		if strings.Contains(dest, "first-bucket") {
			return store.BucketInfo{Region: "us-east-1", Versioning: ""}, nil
		}
		return store.BucketInfo{Region: "us-west-2", Versioning: "Enabled"}, nil
	}
	h.openStore = func(_ context.Context, dest string, o store.S3Options) (store.Store, error) {
		if dest != "s3://good-bucket" || o.Profile != "prod-admin" {
			t.Errorf("store opened with %q and profile %q", dest, o.Profile)
		}
		return store.Dir(local), nil
	}
	h.mustRun(t, 0, "wizard", "--hostname", f.URL, "--org", "acme")

	stderr := h.errOut.String()
	for _, want := range []string{
		"SSO session has expired",
		"AWS account 123456789012",
		"Versioning is off",
		"versioning is on",
		"1 workspace: 1 copied",
		"locked",
		"--tag env:prod --to s3://good-bucket --key 'env:/{{.Workspace}}/app/terraform.tfstate' --profile prod-admin --history --lock",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("output is missing %q\n%s", want, stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(local, "env:", "app-prod", "app", "terraform.tfstate")); err != nil {
		t.Errorf("state not written at the custom key: %v", err)
	}
	if !f.Locked()["ws-2"] || f.Locked()["ws-1"] {
		t.Errorf("cutover should lock only the selected workspace, locked: %v", f.Locked())
	}
}

func TestExportNeverAsksWithoutATerminal(t *testing.T) {
	f := tfctest.New(t)
	for _, tc := range []struct {
		name     string
		terminal bool
		args     []string
	}{
		{"piped", false, nil},
		{"--no-input", true, []string{"--no-input"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t) // no answers: any question fails the test
			h.terminal = tc.terminal
			args := append([]string{"export", "--hostname", f.URL, "--org", "acme", "--to", t.TempDir()}, tc.args...)
			h.mustRun(t, 1, args...)
			if !strings.Contains(h.errOut.String(), "terraform login") {
				t.Errorf("error should say how to sign in:\n%s", h.errOut)
			}

			saveToken(t, h.home, f.URL)
			h.errOut.Reset()
			h.mustRun(t, 2, "export", "--hostname", f.URL, "--org", "acme", "--no-input")
			if !strings.Contains(h.errOut.String(), "--to is required") {
				t.Errorf("missing --to should be a usage error:\n%s", h.errOut)
			}
		})
	}
}

func TestExportJSONKeepsStdoutClean(t *testing.T) {
	f := tfctest.New(t)
	h := newHarness(t)
	saveToken(t, h.home, f.URL)
	h.mustRun(t, 0, "export", "--hostname", f.URL, "--org", "acme", "--to", t.TempDir(), "--json")
	var results []map[string]any
	if err := json.Unmarshal(h.out.Bytes(), &results); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, h.out)
	}
	if len(results) != 3 {
		t.Errorf("got %d results, want 3", len(results))
	}
}

func TestExportReportsAWSProblemWithoutATerminal(t *testing.T) {
	f := tfctest.New(t)
	h := newHarness(t)
	h.terminal = false
	saveToken(t, h.home, f.URL)
	h.whoAmI = func(context.Context, store.S3Options) (store.Identity, error) {
		return store.Identity{}, fmt.Errorf("%w: nothing found", store.ErrNoCredentials)
	}
	h.mustRun(t, 1, "export", "--hostname", f.URL, "--org", "acme", "--to", "s3://bucket")
	if !strings.Contains(h.errOut.String(), "No usable AWS credentials") {
		t.Errorf("expected an AWS credentials error:\n%s", h.errOut)
	}
}

func TestCancelExitsQuietly(t *testing.T) {
	f := tfctest.New(t)
	h := newHarness(t)
	h.prompt = cancelling{}
	if got := h.run(context.Background(), []string{"wizard", "--hostname", f.URL}); got != 130 {
		t.Fatalf("exit %d, want 130\n%s", got, h.errOut)
	}
	if !strings.Contains(h.errOut.String(), "Cancelled") {
		t.Errorf("expected a cancellation notice:\n%s", h.errOut)
	}
}

type cancelling struct{}

func (cancelling) Input(string, string, string, string, func(string) error) (string, error) {
	return "", ui.ErrAborted
}
func (cancelling) Secret(string, string, func(string) error) (string, error) {
	return "", ui.ErrAborted
}
func (cancelling) Select(string, string, []ui.Option, string) (string, error) {
	return "", ui.ErrAborted
}
func (cancelling) MultiSelect(string, string, []ui.Option) ([]string, error) {
	return nil, ui.ErrAborted
}
func (cancelling) Confirm(string, string, bool) (bool, error) { return false, ui.ErrAborted }

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"s3://bucket/prefix":    "s3://bucket/prefix",
		"{{.Workspace}}/x":      "'{{.Workspace}}/x'",
		"it's":                  `'it'\''s'`,
		"":                      "''",
		"app-prod,app-dev":      "app-prod,app-dev",
		"name with spaces":      "'name with spaces'",
		"$(rm -rf /)":           "'$(rm -rf /)'",
		"env:/a/b":              "env:/a/b",
		"arn:aws:kms:us:1:k/id": "arn:aws:kms:us:1:k/id",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

// Credentials that S3 accepts but STS will not identify must not stop a
// scripted export: the upload itself is the real test.
func TestExportContinuesWhenIdentityIsUnconfirmed(t *testing.T) {
	f := tfctest.New(t)
	h := newHarness(t)
	h.terminal = false
	saveToken(t, h.home, f.URL)
	local := t.TempDir()
	h.whoAmI = func(context.Context, store.S3Options) (store.Identity, error) {
		return store.Identity{}, fmt.Errorf("%w: dial tcp: i/o timeout", store.ErrIdentity)
	}
	h.openStore = func(context.Context, string, store.S3Options) (store.Store, error) {
		return store.Dir(local), nil
	}
	h.mustRun(t, 0, "export", "--hostname", f.URL, "--org", "acme", "--to", "s3://bucket")
	stderr := h.errOut.String()
	if !strings.Contains(stderr, "Could not confirm") || !strings.Contains(stderr, "i/o timeout") {
		t.Errorf("expected a warning that names the cause:\n%s", stderr)
	}
	if _, err := os.Stat(filepath.Join(local, "app-prod", "terraform.tfstate")); err != nil {
		t.Errorf("export should have gone ahead: %v", err)
	}
}

func TestMissingAWSCredentialsErrorKeepsTheCause(t *testing.T) {
	f := tfctest.New(t)
	h := newHarness(t)
	h.terminal = false
	saveToken(t, h.home, f.URL)
	h.whoAmI = func(context.Context, store.S3Options) (store.Identity, error) {
		return store.Identity{}, fmt.Errorf("%w: invalid configuration file ~/.aws/config line 3", store.ErrNoCredentials)
	}
	h.mustRun(t, 1, "export", "--hostname", f.URL, "--org", "acme", "--to", "s3://bucket")
	if !strings.Contains(h.errOut.String(), "invalid configuration file") {
		t.Errorf("the underlying cause was dropped:\n%s", h.errOut)
	}
}

func TestMistypedCommandAndFlagGetASuggestionNotAHelpDump(t *testing.T) {
	h := newHarness(t)
	h.mustRun(t, 2, "exprot")
	if got := h.errOut.String(); !strings.Contains(got, "Did you mean export?") || strings.Contains(got, "Credentials") {
		t.Errorf("want a suggestion and no help page:\n%s", got)
	}

	h.errOut.Reset()
	h.mustRun(t, 2, "export", "--tagg", "x")
	got := h.errOut.String()
	if !strings.Contains(got, "unknown flag --tagg. Did you mean --tag?") || !strings.Contains(got, "tfc2s3 export -h") {
		t.Errorf("want a flag suggestion and a pointer to help:\n%s", got)
	}
	if strings.Contains(got, "--concurrency") {
		t.Errorf("a mistyped flag must not print every flag:\n%s", got)
	}

	h.errOut.Reset()
	h.mustRun(t, 2, "export", "--to")
	if got := h.errOut.String(); !strings.Contains(got, "--to needs a value") {
		t.Errorf("got:\n%s", got)
	}
}

func TestHelpIsGroupedWithExamples(t *testing.T) {
	h := newHarness(t)
	h.mustRun(t, 0, "export", "-h")
	got := h.out.String()
	for _, want := range []string{"Examples", "Which workspaces", "Where it goes", "How it runs", "--dry-run", "--concurrency n", "(default 4)", "--no-color"} {
		if !strings.Contains(got, want) {
			t.Errorf("help is missing %q\n%s", want, got)
		}
	}
	if strings.Contains(got, "\n  -dry-run") {
		t.Errorf("flags should be shown with two dashes:\n%s", got)
	}
	if h.errOut.Len() != 0 {
		t.Errorf("help wrote to stderr: %s", h.errOut)
	}
}

func TestFailuresAreRecappedWithARetryCommand(t *testing.T) {
	f := tfctest.New(t)
	f.OverrideSerial("sv-prod-9", 8)
	h := newHarness(t)
	saveToken(t, h.home, f.URL)
	dest := t.TempDir()
	h.mustRun(t, 1, "export", "--hostname", f.URL, "--org", "acme", "--to", dest, "--concurrency", "2", "--no-input", "--no-color=true")
	got := h.errOut.String()
	for _, want := range []string{
		"3 workspaces: 1 copied",
		"1 without state, 1 failed",
		"To retry only that one:",
		"--workspace app-prod --to " + dest + " --concurrency 2 --no-input --no-color",
		"1 copied (96 B)", // the failed workspace downloaded its state, but that is not copied
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output is missing %q\n%s", want, got)
		}
	}
}

// bucket is a store that looks like S3 to the code under test.
type bucket struct{ store.Dir }

func (b bucket) Location(key string) string { return "s3://acme-state/tfc/" + key }

func TestBackendBlockKeepsOddCharactersInKeys(t *testing.T) {
	f := tfctest.New(t)
	h := newHarness(t)
	saveToken(t, h.home, f.URL)
	h.whoAmI = func(context.Context, store.S3Options) (store.Identity, error) { return store.Identity{}, nil }
	h.openStore = func(context.Context, string, store.S3Options) (store.Store, error) {
		return bucket{store.Dir(t.TempDir())}, nil
	}
	h.mustRun(t, 0, "export", "--hostname", f.URL, "--org", "acme", "--workspace", "app-prod",
		"--to", "s3://acme-state/tfc", "--key", "{{.Workspace}}/a?b#c%20d.tfstate")
	if want := `key    = "tfc/app-prod/a?b#c%20d.tfstate"`; !strings.Contains(h.errOut.String(), want) {
		t.Errorf("output is missing %s\n%s", want, h.errOut)
	}
}
func (bucket) Region() string { return "eu-west-1" }

func TestCopyToS3EndsWithTheBackendBlock(t *testing.T) {
	f := tfctest.New(t)
	h := newHarness(t)
	saveToken(t, h.home, f.URL)
	h.whoAmI = func(context.Context, store.S3Options) (store.Identity, error) { return store.Identity{}, nil }
	h.openStore = func(context.Context, string, store.S3Options) (store.Store, error) {
		return bucket{store.Dir(t.TempDir())}, nil
	}
	h.mustRun(t, 0, "export", "--hostname", f.URL, "--org", "acme", "--to", "s3://acme-state/tfc")
	got := h.errOut.String()
	for _, want := range []string{
		`backend "s3" {`,
		`bucket = "acme-state"`,
		`key    = "tfc/app-dev/terraform.tfstate"`,
		`region = "eu-west-1"`,
		"dynamodb_table", // the fake's state is from Terraform 1.7
		"terraform init -reconfigure",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output is missing %q\n%s", want, got)
		}
	}

	h.errOut.Reset()
	h.mustRun(t, 0, "export", "--hostname", f.URL, "--org", "acme", "--to", "s3://acme-state/tfc", "--dry-run")
	if strings.Contains(h.errOut.String(), "backend") {
		t.Errorf("a dry run wrote nothing, so there is no backend to point at:\n%s", h.errOut)
	}
}

func TestOlder(t *testing.T) {
	for v, want := range map[string]bool{"1.7.5": true, "1.9.8": true, "1.10.0": false, "1.14.2": false, "2.0.0": false, "0.12.31": true, "": false, "latest": false} {
		if got := older(v, 1, 10); got != want {
			t.Errorf("older(%q, 1, 10) = %v, want %v", v, got, want)
		}
	}
}

func TestListFooterAndEmptyResult(t *testing.T) {
	f := tfctest.New(t)
	h := newHarness(t)
	saveToken(t, h.home, f.URL)
	h.mustRun(t, 0, "list", "--hostname", f.URL, "--org", "acme")
	if got := h.errOut.String(); !strings.Contains(got, "3 workspaces") {
		t.Errorf("footer is missing the totals:\n%s", got)
	}
	h.errOut.Reset()
	h.out.Reset()
	h.mustRun(t, 0, "list", "--hostname", f.URL, "--org", "acme", "--workspace", "nothing-*")
	if got := h.errOut.String(); !strings.Contains(got, "No workspaces in acme match") || h.out.Len() != 0 {
		t.Errorf("an empty list should say so and print no table:\n%s%s", h.out, got)
	}
}

func TestComplete(t *testing.T) {
	f := tfctest.New(t)
	complete := func(t *testing.T, words ...string) []string {
		t.Helper()
		h := newHarness(t)
		t.Setenv("XDG_CACHE_HOME", t.TempDir())
		saveToken(t, h.home, f.URL)
		h.profiles = func() []string { return []string{"dev-admin", "prod-admin"} }
		h.mustRun(t, 0, append([]string{"__complete"}, words...)...)
		if h.errOut.Len() != 0 {
			t.Errorf("completion wrote to stderr: %s", h.errOut)
		}
		var values []string
		for _, line := range strings.Split(strings.TrimSpace(h.out.String()), "\n") {
			if v, _, _ := strings.Cut(line, "\t"); v != "" {
				values = append(values, v)
			}
		}
		return values
	}
	for _, tc := range []struct {
		name  string
		words []string
		want  string
	}{
		{"commands", []string{"ex"}, "export"},
		{"shells", []string{"completion", ""}, "bash zsh fish"},
		{"flags", []string{"export", "--dr"}, "--dry-run"},
		{"flags of list exclude export's", []string{"list", "--t"}, "--tag"},
		{"fixed values", []string{"export", "--sse", ""}, "AES256 aws:kms"},
		{"profiles", []string{"export", "--profile", "pr"}, "prod-admin"},
		{"workspaces", []string{"export", "--hostname", f.URL, "--org", "acme", "--workspace", "app-"}, "app-dev app-prod"},
		{"tags", []string{"list", "--hostname", f.URL, "--org", "acme", "--tag", ""}, "env:dev env:prod team:app"},
		{"organizations", []string{"list", "--hostname", f.URL, "--org", ""}, "acme"},
		{"no organization known", []string{"list", "--hostname", f.URL, "--workspace", ""}, ""},
		{"a destination is left to the shell", []string{"export", "--to", ""}, ""},
		{"values in the equals form", []string{"export", "--sse=aws"}, "--sse=aws:kms"},
		{"tags in the equals form", []string{"list", "--hostname", f.URL, "--org=acme", "--tag=env:p"}, "--tag=env:prod"},
		{"a tag typed up to its colon", []string{"list", "--hostname", f.URL, "--org", "acme", "--tag", "env:"}, "env:dev env:prod"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(complete(t, tc.words...), " "); got != tc.want {
				t.Errorf("complete %q = %q, want %q", tc.words, got, tc.want)
			}
		})
	}
}

func TestCompletionScriptsParse(t *testing.T) {
	for shell, check := range map[string][]string{"bash": {"bash", "-n"}, "zsh": {"zsh", "-n"}, "fish": {"fish", "--no-execute"}} {
		t.Run(shell, func(t *testing.T) {
			h := newHarness(t)
			h.mustRun(t, 0, "completion", shell)
			bin, err := exec.LookPath(check[0])
			if err != nil {
				t.Skipf("%s is not installed", shell)
			}
			file := filepath.Join(t.TempDir(), "completion")
			if err := os.WriteFile(file, h.out.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command(bin, check[1], file).CombinedOutput(); err != nil {
				t.Errorf("%s rejects its completion script: %v\n%s", shell, err, out)
			}
		})
	}
	h := newHarness(t)
	h.mustRun(t, 2, "completion", "powershell")
}

func TestNoColorFlagIsAcceptedAnywhere(t *testing.T) {
	f := tfctest.New(t)
	h := newHarness(t)
	saveToken(t, h.home, f.URL)
	h.mustRun(t, 0, "--no-color", "list", "--hostname", f.URL, "--org", "acme")
	h.mustRun(t, 0, "list", "--hostname", f.URL, "--org", "acme", "--no-color")
}

func TestDistance(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{{"export", "export", 0}, {"exprot", "export", 1}, {"lst", "list", 1}, {"tagg", "tag", 1}, {"abc", "xyz", 3}} {
		if got := distance(tc.a, tc.b); got != tc.want {
			t.Errorf("distance(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
	if got := closest("frobnicate", []string{"list", "export"}); got != "" {
		t.Errorf("nothing is close to frobnicate, got %q", got)
	}
}

func TestFlagsWithoutACommandStartTheGuidedFlow(t *testing.T) {
	f := tfctest.New(t)
	h := newHarness(t,
		answer{"Which workspaces", "all"},
		answer{"Where should the state go", t.TempDir()},
		answer{"How should the files be named", "default"},
		answer{"earlier state version", false},
		answer{"rehearsal or the real cutover", "rehearsal"},
		answer{"Ready?", "cancel"},
	)
	saveToken(t, h.home, f.URL)
	h.mustRun(t, 130, "--hostname", f.URL, "--org", "acme")
	if strings.Contains(h.errOut.String(), "unknown command") {
		t.Errorf("flags alone should not be read as a command:\n%s", h.errOut)
	}
}

func TestModuleVersion(t *testing.T) {
	for v, want := range map[string]string{
		"":                                     "dev",
		"(devel)":                              "dev",
		"v0.3.1":                               "v0.3.1",
		"v1.0.0-rc.1":                          "v1.0.0-rc.1",
		"v0.3.1+dirty":                         "dev",
		"v0.0.0-20261215210544-bf3d3dba9c6c":   "dev",
		"v0.3.2-0.20261215210544-bf3d3dba9c6c": "dev",
		"v0.3.2-0.20261215210544-bf3d3dba9c6c+dirty": "dev",
		"v1.0.0-rc.1.0.20261215210544-bf3d3dba9c6c":  "dev",
	} {
		if got := moduleVersion(v); got != want {
			t.Errorf("moduleVersion(%q) = %q, want %q", v, got, want)
		}
	}
}

func TestLoginCommand(t *testing.T) {
	for host, want := range map[string]string{
		"":                     "terraform login",
		"app.terraform.io":     "terraform login",
		"tfe.example.com":      "terraform login tfe.example.com",
		"tfe.example.com:8443": "terraform login tfe.example.com:8443",
	} {
		if got := loginCommand(host); got != want {
			t.Errorf("loginCommand(%q) = %q, want %q", host, got, want)
		}
	}
}
