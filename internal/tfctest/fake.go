// Package tfctest is an in-process fake of the HCP Terraform API, serving
// just enough of it to exercise tfc2s3 in tests.
//
// It serves one organization, "acme", with three workspaces: app-dev
// (ws-1, three state versions of which the oldest is discarded), app-prod
// (ws-2, one state version) and empty (ws-3, no state).
package tfctest

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Token is the only API token the fake accepts.
const Token = "test-token"

// Server is a running fake.
type Server struct {
	*httptest.Server
	mu             sync.Mutex
	locked         map[string]bool
	throttle       int
	serialOverride map[string]int
}

// SetThrottle makes the next n authenticated requests fail with 429.
func (f *Server) SetThrottle(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.throttle = n
}

// OverrideSerial changes the serial inside a downloaded state file, so
// that it disagrees with what the API reports.
func (f *Server) OverrideSerial(stateVersion string, serial int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.serialOverride[stateVersion] = serial
}

// Lock marks a workspace as already locked.
func (f *Server) Lock(workspaceID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.locked[workspaceID] = true
}

// Locked returns the IDs of the locked workspaces.
func (f *Server) Locked() map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for k, v := range f.locked {
		out[k] = v
	}
	return out
}

// New starts a fake that is shut down when the test ends.
func New(t testing.TB) *Server {
	t.Helper()
	f := &Server{locked: map[string]bool{}, serialOverride: map[string]int{}}
	mux := http.NewServeMux()

	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+Token {
				http.Error(w, `{"errors":[{"status":"401","title":"unauthorized"}]}`, http.StatusUnauthorized)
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

	mux.HandleFunc("GET /api/v2/account/details", authed(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"user-1","attributes":{"username":"ada","email":"ada@example.com"}}}`)
	}))
	mux.HandleFunc("GET /api/v2/organizations", authed(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"acme","attributes":{"name":"acme"}}],"meta":{"pagination":{"next-page":null}}}`)
	}))
	mux.HandleFunc("GET /api/v2/organizations/acme/workspaces", authed(func(w http.ResponseWriter, r *http.Request) {
		// Two pages, to exercise pagination.
		if r.URL.Query().Get("page[number]") == "2" {
			fmt.Fprint(w, `{"data":[
				{"id":"ws-3","attributes":{"name":"empty","tag-names":[],"working-directory":null,"vcs-repo":null}}
			],"meta":{"pagination":{"next-page":null}}}`)
			return
		}
		fmt.Fprint(w, `{"data":[
			{"id":"ws-2","attributes":{"name":"app-prod","tag-names":["env:prod","team:app"],"resource-count":7,"vcs-repo":{"identifier":"acme/infra"}}},
			{"id":"ws-1","attributes":{"name":"app-dev","tag-names":["env:dev","team:app"],"resource-count":5,"working-directory":"/aws/app"}}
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
