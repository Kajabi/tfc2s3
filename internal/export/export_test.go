package export

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Kajabi/tfc2s3/internal/store"
	"github.com/Kajabi/tfc2s3/internal/tfc"
)

// fakeTFC serves just enough of the API for an export.
type fakeTFC struct {
	*httptest.Server
	mu       sync.Mutex
	locked   map[string]bool
	throttle int // 429 responses still to send
	// serialOverride changes the serial inside a downloaded state file.
	serialOverride map[string]int
}

func newFakeTFC(t *testing.T) *fakeTFC {
	t.Helper()
	f := &fakeTFC{locked: map[string]bool{}, serialOverride: map[string]int{}}
	mux := http.NewServeMux()

	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer test-token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			f.mu.Lock()
			throttled := f.throttle > 0
			if throttled {
				f.throttle--
			}
			f.mu.Unlock()
			if throttled {
				w.Header().Set("Retry-After", "0")
				http.Error(w, "slow down", http.StatusTooManyRequests)
				return
			}
			h(w, r)
		}
	}

	mux.HandleFunc("GET /api/v2/organizations/acme/workspaces", authed(func(w http.ResponseWriter, r *http.Request) {
		// Two pages, to exercise pagination.
		if r.URL.Query().Get("page[number]") == "2" {
			fmt.Fprint(w, `{"data":[
				{"id":"ws-3","attributes":{"name":"empty","tag-names":[],"working-directory":null,"vcs-repo":null}}
			],"meta":{"pagination":{"next-page":null}}}`)
			return
		}
		fmt.Fprint(w, `{"data":[
			{"id":"ws-2","attributes":{"name":"app-prod","tag-names":["env:prod"],"resource-count":7,"vcs-repo":{"identifier":"acme/infra"}}},
			{"id":"ws-1","attributes":{"name":"app-dev","tag-names":["env:dev"],"resource-count":5,"working-directory":"/aws/app"}}
		],"meta":{"pagination":{"next-page":2}}}`)
	}))

	sv := func(id string, serial int) string {
		return fmt.Sprintf(`{"id":%q,"attributes":{"serial":%d,"terraform-version":"1.7.5","created-at":"2026-01-02T03:04:05.000Z","hosted-state-download-url":"%s/download/%s"}}`,
			id, serial, f.URL, id)
	}
	mux.HandleFunc("GET /api/v2/workspaces/{id}/current-state-version", authed(func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("id") {
		case "ws-1":
			fmt.Fprintf(w, `{"data":%s}`, sv("sv-dev-3", 3))
		case "ws-2":
			fmt.Fprintf(w, `{"data":%s}`, sv("sv-prod-9", 9))
		default:
			http.NotFound(w, r)
		}
	}))
	mux.HandleFunc("GET /api/v2/state-versions", authed(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("filter[organization][name]") != "acme" {
			http.Error(w, "unexpected organization filter", http.StatusBadRequest)
			return
		}
		switch r.URL.Query().Get("filter[workspace][name]") {
		case "app-dev":
			// The oldest version has been discarded and cannot be downloaded.
			fmt.Fprintf(w, `{"data":[%s,%s,{"id":"sv-dev-1","attributes":{"serial":1,"hosted-state-download-url":""}}],"meta":{"pagination":{"next-page":null}}}`,
				sv("sv-dev-3", 3), sv("sv-dev-2", 2))
		case "app-prod":
			fmt.Fprintf(w, `{"data":[%s],"meta":{"pagination":{"next-page":null}}}`, sv("sv-prod-9", 9))
		default:
			http.Error(w, "unexpected workspace filter", http.StatusBadRequest)
		}
	}))
	mux.HandleFunc("POST /api/v2/workspaces/{id}/actions/lock", authed(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.locked[r.PathValue("id")] {
			http.Error(w, "already locked", http.StatusConflict)
			return
		}
		f.locked[r.PathValue("id")] = true
		fmt.Fprint(w, `{"data":{}}`)
	}))
	mux.HandleFunc("GET /download/{id}", authed(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		serial := map[string]int{"sv-dev-3": 3, "sv-dev-2": 2, "sv-prod-9": 9}[id]
		f.mu.Lock()
		if o, ok := f.serialOverride[id]; ok {
			serial = o
		}
		f.mu.Unlock()
		fmt.Fprintf(w, `{"version":4,"terraform_version":"1.7.5","serial":%d,"lineage":"lineage-%s","resources":[]}`, serial, id)
	}))

	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

func (f *fakeTFC) client(t *testing.T) *tfc.Client {
	t.Helper()
	c, err := tfc.New(f.URL, "test-token", "tfc2s3-test")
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
	f := newFakeTFC(t)
	f.throttle = 2
	c := f.client(t)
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
	if len(f.locked) != 0 {
		t.Errorf("export without --lock locked %v", f.locked)
	}
}

func TestExportRejectsSerialMismatch(t *testing.T) {
	f := newFakeTFC(t)
	f.serialOverride["sv-prod-9"] = 8
	dir := t.TempDir()
	e := &Exporter{TFC: f.client(t), Store: store.Dir(dir), Opts: Options{Org: "acme"}}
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
	f := newFakeTFC(t)
	dir := t.TempDir()
	e := &Exporter{TFC: f.client(t), Store: store.Dir(dir), Opts: Options{Org: "acme", DryRun: true, Lock: true, History: true}}
	results, _ := e.Run(context.Background(), []tfc.Workspace{{ID: "ws-1", Name: "app-dev"}})
	if r := results[0]; r.Status != StatusDryRun || r.Serial != 3 || r.Locked {
		t.Errorf("dry run: %+v", r)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("dry run wrote %d entries", len(entries))
	}
	if len(f.locked) != 0 {
		t.Errorf("dry run locked %v", f.locked)
	}
}

func TestLock(t *testing.T) {
	f := newFakeTFC(t)
	f.locked["ws-2"] = true // someone else holds it
	e := &Exporter{TFC: f.client(t), Store: store.Dir(t.TempDir()), Opts: Options{Org: "acme", Lock: true}}
	results, _ := e.Run(context.Background(), []tfc.Workspace{{ID: "ws-1", Name: "app-dev"}, {ID: "ws-2", Name: "app-prod"}})
	got := byName(results)
	if r := got["app-dev"]; r.Status != StatusExported || !r.Locked || r.Note != "" {
		t.Errorf("app-dev: %+v", r)
	}
	if r := got["app-prod"]; r.Status != StatusExported || !r.Locked || r.Note == "" {
		t.Errorf("app-prod should export with a note about the existing lock: %+v", r)
	}
	if !f.locked["ws-1"] {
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
