// Package tfctest is an in-process fake of the HCP Terraform API, serving
// just enough of it to exercise tfc2s3 in tests.
//
// New serves one organization, "acme", with three workspaces: app-dev
// (ws-1, three state versions of which the oldest is discarded), app-prod
// (ws-2, one state version) and empty (ws-3, no state).
//
// NewDemo serves a larger fictional organization for trying tfc2s3 by hand
// and for recording its documentation; see the demo command beside it.
package tfctest

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Workspace is one workspace the fake serves.
type Workspace struct {
	ID, Name         string
	Tags             []string
	Resources        int
	Terraform        string
	WorkingDirectory string
	VCSRepo          string
	// Serials are the serials of its state versions, newest first. Empty
	// means the workspace has no state. A negative serial is a discarded
	// version that can no longer be downloaded.
	Serials []int
}

// Token is the only API token the fake accepts.
const Token = "test-token"

// Server is a running fake.
type Server struct {
	*httptest.Server
	mu             sync.Mutex
	locked         map[string]bool
	throttle       int
	serialOverride map[string]int
	workspaces     []Workspace
	pageSize       int
	latency        time.Duration
	// retryAfter is the Retry-After of a rate-limited answer, in seconds.
	retryAfter string
}

// SetRetryAfter sets how long a rate-limited caller is told to wait.
func (f *Server) SetRetryAfter(seconds int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retryAfter = strconv.Itoa(seconds)
}

// SetLatency makes every download take at least d, as a real one would.
func (f *Server) SetLatency(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.latency = d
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
	f := newServer([]Workspace{
		{ID: "ws-2", Name: "app-prod", Tags: []string{"env:prod", "team:app"}, Resources: 7, VCSRepo: "acme/infra", Serials: []int{9}},
		{ID: "ws-1", Name: "app-dev", Tags: []string{"env:dev", "team:app"}, Resources: 5, WorkingDirectory: "/aws/app", Serials: []int{3, 2, -1}},
		{ID: "ws-3", Name: "empty"},
	}, 2) // two per page, to exercise pagination
	f.Server = httptest.NewServer(f.handler())
	t.Cleanup(f.Close)
	return f
}

// NewDemo starts a fake serving a fictional organization on addr
// ("127.0.0.1:0" for any free port). The caller closes it.
func NewDemo(addr string) (*Server, error) {
	var wss []Workspace
	add := func(name string, resources, serial int, tags ...string) {
		w := Workspace{
			ID: fmt.Sprintf("ws-demo%02d", len(wss)+1), Name: name, Tags: tags, Resources: resources,
			Terraform: "1.7.5", VCSRepo: "acme/infrastructure", WorkingDirectory: strings.SplitN(name, "-", 2)[0],
		}
		if serial > 0 {
			w.Serials = []int{serial, serial - 1, serial - 2}
		}
		wss = append(wss, w)
	}
	for _, env := range []string{"dev", "staging", "prod"} {
		add("network-"+env, 86, 41, "env:"+env, "team:platform")
		add("cluster-"+env, 214, 118, "env:"+env, "team:platform")
		add("databases-"+env, 57, 73, "env:"+env, "team:data")
		add("services-"+env, 342, 260, "env:"+env, "team:apps")
	}
	add("dns", 128, 97, "team:platform")
	add("iam", 203, 152, "team:security")
	add("sandbox", 0, 0, "env:dev")

	f := newServer(wss, 100)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	f.Server = httptest.NewUnstartedServer(f.handler())
	f.Server.Listener.Close()
	f.Server.Listener = ln
	f.Server.Start()
	return f, nil
}

func newServer(wss []Workspace, pageSize int) *Server {
	return &Server{retryAfter: "0", locked: map[string]bool{}, serialOverride: map[string]int{}, workspaces: wss, pageSize: pageSize}
}

// stateVersionID names the state version of a workspace at a serial. The
// test workspaces keep the short IDs the tests refer to.
func stateVersionID(w Workspace, serial int) string {
	if serial < 0 {
		serial = -serial
	}
	if strings.HasPrefix(w.Name, "app-") {
		return fmt.Sprintf("sv-%s-%d", strings.TrimPrefix(w.Name, "app-"), serial)
	}
	return fmt.Sprintf("sv-%s-%d", w.Name, serial)
}

func (f *Server) handler() http.Handler {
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
				w.Header().Set("Retry-After", f.retryAfter)
				http.Error(w, "slow down", http.StatusTooManyRequests)
				return
			}
			h(w, r)
		}
	}
	write := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/vnd.api+json")
		json.NewEncoder(w).Encode(v)
	}
	type obj = map[string]any
	// scheme is the one the caller used, which a forwarder in front of the
	// fake (the demo build's transport) reports in a header.
	scheme := func(r *http.Request) string {
		if p := r.Header.Get("X-Forwarded-Proto"); p == "http" || p == "https" {
			return p
		}
		return "http"
	}
	// Download links point at the host the caller used, as they do on
	// Terraform Enterprise, so the caller's token is accepted there.
	stateVersion := func(r *http.Request, ws Workspace, serial int) obj {
		id := stateVersionID(ws, serial)
		attrs := obj{"serial": serial, "terraform-version": "1.7.5", "created-at": "2026-01-02T03:04:05.000Z",
			"hosted-state-download-url": scheme(r) + "://" + r.Host + "/download/" + id}
		if serial < 0 {
			attrs["serial"], attrs["hosted-state-download-url"] = -serial, ""
		}
		return obj{"id": id, "attributes": attrs}
	}
	find := func(match func(Workspace) bool) (Workspace, bool) {
		for _, ws := range f.workspaces {
			if match(ws) {
				return ws, true
			}
		}
		return Workspace{}, false
	}

	mux.HandleFunc("GET /api/v2/account/details", authed(func(w http.ResponseWriter, r *http.Request) {
		write(w, obj{"data": obj{"id": "user-1", "attributes": obj{"username": "ada", "email": "ada@example.com"}}})
	}))
	mux.HandleFunc("GET /api/v2/organizations", authed(func(w http.ResponseWriter, r *http.Request) {
		write(w, obj{"data": []obj{{"id": "acme", "attributes": obj{"name": "acme"}}}, "meta": obj{"pagination": obj{"next-page": nil}}})
	}))
	mux.HandleFunc("GET /api/v2/organizations/acme/workspaces", authed(func(w http.ResponseWriter, r *http.Request) {
		var want []string
		if t := r.URL.Query().Get("search[tags]"); t != "" {
			want = strings.Split(t, ",")
		}
		var matched []Workspace
		for _, ws := range f.workspaces {
			has := 0
			for _, t := range want {
				for _, have := range ws.Tags {
					if have == t {
						has++
						break
					}
				}
			}
			if has == len(want) {
				matched = append(matched, ws)
			}
		}
		page := 1
		fmt.Sscanf(r.URL.Query().Get("page[number]"), "%d", &page)
		start, end := (page-1)*f.pageSize, page*f.pageSize
		var next any
		if end < len(matched) {
			next = page + 1
		} else {
			end = len(matched)
		}
		data := []obj{}
		for _, ws := range matched[min(start, len(matched)):end] {
			attrs := obj{"name": ws.Name, "tag-names": append([]string{}, ws.Tags...), "resource-count": ws.Resources,
				"terraform-version": ws.Terraform, "execution-mode": "remote", "locked": f.Locked()[ws.ID],
				"working-directory": nil, "vcs-repo": nil}
			if ws.WorkingDirectory != "" {
				attrs["working-directory"] = ws.WorkingDirectory
			}
			if ws.VCSRepo != "" {
				attrs["vcs-repo"] = obj{"identifier": ws.VCSRepo}
			}
			data = append(data, obj{"id": ws.ID, "attributes": attrs})
		}
		write(w, obj{"data": data, "meta": obj{"pagination": obj{"next-page": next}}})
	}))
	mux.HandleFunc("GET /api/v2/workspaces/{id}/current-state-version", authed(func(w http.ResponseWriter, r *http.Request) {
		ws, ok := find(func(ws Workspace) bool { return ws.ID == r.PathValue("id") })
		if !ok || len(ws.Serials) == 0 {
			http.NotFound(w, r)
			return
		}
		write(w, obj{"data": stateVersion(r, ws, ws.Serials[0])})
	}))
	mux.HandleFunc("GET /api/v2/state-versions", authed(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("filter[organization][name]") != "acme" {
			http.Error(w, "unexpected organization filter", http.StatusBadRequest)
			return
		}
		ws, ok := find(func(ws Workspace) bool { return ws.Name == r.URL.Query().Get("filter[workspace][name]") })
		if !ok {
			http.Error(w, "unexpected workspace filter", http.StatusBadRequest)
			return
		}
		data := []obj{}
		for _, serial := range ws.Serials {
			data = append(data, stateVersion(r, ws, serial))
		}
		write(w, obj{"data": data, "meta": obj{"pagination": obj{"next-page": nil}}})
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
		for _, ws := range f.workspaces {
			for _, serial := range ws.Serials {
				if serial < 0 || stateVersionID(ws, serial) != id {
					continue
				}
				f.mu.Lock()
				if o, ok := f.serialOverride[id]; ok {
					serial = o
				}
				latency := f.latency
				f.mu.Unlock()
				time.Sleep(latency)
				fmt.Fprintf(w, `{"version":4,"terraform_version":"1.7.5","serial":%d,"lineage":"lineage-%s","resources":[]}`, serial, id)
				return
			}
		}
		http.NotFound(w, r)
	}))
	return mux
}
