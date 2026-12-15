package export

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Kajabi/tfc2s3/internal/store"
	"github.com/Kajabi/tfc2s3/internal/tfc"
	"github.com/Kajabi/tfc2s3/internal/tfctest"
)

func newClient(t *testing.T, f *tfctest.Server) *tfc.Client {
	t.Helper()
	c, err := tfc.New(f.URL, tfctest.Token, "tfc2s3-test")
	if err != nil {
		t.Fatal(err)
	}
	c.Backoff = time.Millisecond
	return c
}

func byName(rs []Result) map[string]Result {
	m := map[string]Result{}
	for _, r := range rs {
		m[r.Workspace] = r
	}
	return m
}

func TestExport(t *testing.T) {
	f := tfctest.New(t)
	f.SetThrottle(2)
	c := newClient(t, f)
	ctx := context.Background()

	all, err := c.ListWorkspaces(ctx, "acme", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("listed %d workspaces across pages, want 3", len(all))
	}
	wss, _ := Select(all, nil, nil)
	if wss[0].Name != "app-dev" || wss[0].WorkingDirectory != "/aws/app" || wss[1].VCSRepo != "acme/infra" {
		t.Fatalf("workspaces decoded or sorted wrong: %+v", wss)
	}

	dir := t.TempDir()
	e := &Exporter{TFC: c, Store: store.Dir(dir), Opts: Options{Org: "acme", History: true, Concurrency: 3}}
	results, err := e.Run(ctx, wss)
	if err != nil {
		t.Fatal(err)
	}
	got := byName(results)

	if r := got["app-dev"]; r.Status != StatusExported || r.Serial != 3 || r.Lineage != "lineage-sv-dev-3" || r.HistoryVersions != 2 || len(r.SHA256) != 64 {
		t.Errorf("app-dev: %+v", r)
	}
	if r := got["app-prod"]; r.Status != StatusExported || r.Serial != 9 || r.HistoryVersions != 1 {
		t.Errorf("app-prod: %+v", r)
	}
	if r := got["empty"]; r.Status != StatusNoState {
		t.Errorf("empty: %+v", r)
	}

	for _, p := range []string{
		"app-dev/terraform.tfstate",
		"app-prod/terraform.tfstate",
		"app-dev/terraform.tfstate.history/00000003-sv-dev-3.tfstate",
		"app-dev/terraform.tfstate.history/00000002-sv-dev-2.tfstate",
	} {
		fi, err := os.Stat(filepath.Join(dir, p))
		if err != nil {
			t.Errorf("missing %s: %v", p, err)
			continue
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %v, want 0600", p, fi.Mode().Perm())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "empty")); !os.IsNotExist(err) {
		t.Errorf("a workspace without state should write nothing")
	}
	body, _ := os.ReadFile(filepath.Join(dir, "app-prod/terraform.tfstate"))
	if !strings.Contains(string(body), `"serial":9`) {
		t.Errorf("app-prod state content: %s", body)
	}
	if len(f.Locked()) != 0 {
		t.Errorf("export without --lock locked %v", f.Locked())
	}
}

func TestExportRejectsSerialMismatch(t *testing.T) {
	f := tfctest.New(t)
	f.OverrideSerial("sv-prod-9", 8)
	dir := t.TempDir()
	e := &Exporter{TFC: newClient(t, f), Store: store.Dir(dir), Opts: Options{Org: "acme"}}
	results, err := e.Run(context.Background(), []tfc.Workspace{{ID: "ws-2", Name: "app-prod"}})
	if err != nil {
		t.Fatal(err)
	}
	if r := results[0]; r.Status != StatusFailed || !strings.Contains(r.Error, "serial 8") {
		t.Errorf("want a serial mismatch failure, got %+v", r)
	}
	if _, err := os.Stat(filepath.Join(dir, "app-prod")); !os.IsNotExist(err) {
		t.Errorf("a mismatched state must not be written")
	}
}

func TestDryRunWritesAndLocksNothing(t *testing.T) {
	f := tfctest.New(t)
	dir := t.TempDir()
	e := &Exporter{TFC: newClient(t, f), Store: store.Dir(dir), Opts: Options{Org: "acme", DryRun: true, Lock: true, History: true}}
	results, _ := e.Run(context.Background(), []tfc.Workspace{{ID: "ws-1", Name: "app-dev"}})
	if r := results[0]; r.Status != StatusDryRun || r.Serial != 3 || r.Locked {
		t.Errorf("dry run: %+v", r)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("dry run wrote %d entries", len(entries))
	}
	if len(f.Locked()) != 0 {
		t.Errorf("dry run locked %v", f.Locked())
	}
}

func TestLock(t *testing.T) {
	f := tfctest.New(t)
	f.Lock("ws-2") // someone else holds it
	e := &Exporter{TFC: newClient(t, f), Store: store.Dir(t.TempDir()), Opts: Options{Org: "acme", Lock: true}}
	results, _ := e.Run(context.Background(), []tfc.Workspace{{ID: "ws-1", Name: "app-dev"}, {ID: "ws-2", Name: "app-prod"}})
	got := byName(results)
	if r := got["app-dev"]; r.Status != StatusExported || !r.Locked || r.Note != "" {
		t.Errorf("app-dev: %+v", r)
	}
	if r := got["app-prod"]; r.Status != StatusExported || !r.Locked || r.Note == "" {
		t.Errorf("app-prod should export with a note about the existing lock: %+v", r)
	}
	if !f.Locked()["ws-1"] {
		t.Errorf("ws-1 was not locked")
	}
}

func TestSelect(t *testing.T) {
	all := []tfc.Workspace{{Name: "svc-prod"}, {Name: "svc-dev"}, {Name: "iam-prod"}, {Name: "scratch"}}
	names := func(ws []tfc.Workspace) string {
		var s []string
		for _, w := range ws {
			s = append(s, w.Name)
		}
		return strings.Join(s, ",")
	}
	for _, tc := range []struct {
		include, exclude []string
		want             string
	}{
		{nil, nil, "iam-prod,scratch,svc-dev,svc-prod"},
		{[]string{"svc-*"}, nil, "svc-dev,svc-prod"},
		{[]string{"svc-*", "iam-*"}, []string{"*-dev"}, "iam-prod,svc-prod"},
		{nil, []string{"s*"}, "iam-prod"},
	} {
		got, err := Select(all, tc.include, tc.exclude)
		if err != nil {
			t.Fatal(err)
		}
		if names(got) != tc.want {
			t.Errorf("Select(%v, %v) = %s, want %s", tc.include, tc.exclude, names(got), tc.want)
		}
	}
	if _, err := Select(all, []string{"[bad"}, nil); err == nil {
		t.Errorf("a malformed glob should be an error")
	}
}

func TestKeys(t *testing.T) {
	wss := []tfc.Workspace{{ID: "ws-1", Name: "svc-dev", WorkingDirectory: "/aws/services"}, {ID: "ws-2", Name: "svc-prod", WorkingDirectory: "/aws/services"}}

	keys, err := Keys("env:/{{.Workspace}}/{{.WorkingDirectory}}/terraform.tfstate", "acme", wss)
	if err != nil {
		t.Fatal(err)
	}
	if keys["ws-1"] != "env:/svc-dev/aws/services/terraform.tfstate" {
		t.Errorf("key = %q", keys["ws-1"])
	}

	if _, err := Keys("{{.WorkingDirectory}}/terraform.tfstate", "acme", wss); err == nil || !strings.Contains(err.Error(), "same key") {
		t.Errorf("colliding keys should be refused, got %v", err)
	}
	if _, err := Keys("{{.Nope}}", "acme", wss); err == nil {
		t.Errorf("unknown field should be an error")
	}
	if _, err := Keys("{{.Workspace}}/", "acme", wss); err == nil {
		t.Errorf("a key ending in / should be refused")
	}
}

func TestRetriesAndStartsAreReported(t *testing.T) {
	f := tfctest.New(t)
	c := newClient(t, f)
	var mu sync.Mutex
	var reasons, started []string
	c.OnRetry = func(_ time.Duration, reason string) {
		mu.Lock()
		reasons = append(reasons, reason)
		mu.Unlock()
	}
	f.SetThrottle(2)
	e := &Exporter{TFC: c, Store: store.Dir(t.TempDir()), Opts: Options{Org: "acme"}}
	e.Started = func(name string) { started = append(started, name) }
	results, err := e.Run(context.Background(), []tfc.Workspace{{ID: "ws-2", Name: "app-prod"}})
	if err != nil || results[0].Status != StatusExported {
		t.Fatalf("export through a rate limit failed: %v %+v", err, results)
	}
	if len(reasons) != 2 || reasons[0] != "rate limited" {
		t.Errorf("retries reported as %q, want two of \"rate limited\"", reasons)
	}
	if len(started) != 1 || started[0] != "app-prod" {
		t.Errorf("started = %q", started)
	}
}
