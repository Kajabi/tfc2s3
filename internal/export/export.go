// Package export copies workspace state from HCP Terraform to a store.
package export

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"

	"github.com/Kajabi/tfc2s3/internal/store"
	"github.com/Kajabi/tfc2s3/internal/tfc"
)

// DefaultKeyTemplate places each workspace's state in its own folder.
const DefaultKeyTemplate = "{{.Workspace}}/terraform.tfstate"

// Statuses a workspace can end in.
const (
	StatusExported = "exported"
	StatusNoState  = "no-state"
	StatusDryRun   = "dry-run"
	StatusFailed   = "failed"
)

// Options control an export run.
type Options struct {
	Org string
	// KeyTemplate is a Go template rendering the object key of a
	// workspace's state. See KeyData for the available fields.
	KeyTemplate string
	// History also copies every earlier state version.
	History bool
	// Lock locks each workspace before reading its state and leaves it
	// locked, so that nothing can write to it after the copy.
	Lock bool
	// DryRun reports what would be copied without downloading or writing.
	DryRun      bool
	Concurrency int
}

// KeyData is what a key template can refer to.
type KeyData struct {
	Org              string
	Workspace        string
	WorkspaceID      string
	WorkingDirectory string
	Tags             []string
}

// Result is the outcome for one workspace.
type Result struct {
	Workspace        string `json:"workspace"`
	Status           string `json:"status"`
	Location         string `json:"location,omitempty"`
	StateVersion     string `json:"state_version,omitempty"`
	Serial           int64  `json:"serial"`
	Lineage          string `json:"lineage,omitempty"`
	TerraformVersion string `json:"terraform_version,omitempty"`
	Bytes            int    `json:"bytes"`
	SHA256           string `json:"sha256,omitempty"`
	HistoryVersions  int    `json:"history_versions,omitempty"`
	Locked           bool   `json:"locked,omitempty"`
	Note             string `json:"note,omitempty"`
	Error            string `json:"error,omitempty"`
}

// Select filters workspaces by name. A workspace is kept when it matches
// any include glob (or include is empty) and no exclude glob. The result
// is sorted by name.
func Select(all []tfc.Workspace, include, exclude []string) ([]tfc.Workspace, error) {
	for _, p := range append(append([]string{}, include...), exclude...) {
		if _, err := path.Match(p, ""); err != nil {
			return nil, fmt.Errorf("bad workspace pattern %q: %w", p, err)
		}
	}
	matches := func(patterns []string, name string) bool {
		for _, p := range patterns {
			if ok, _ := path.Match(p, name); ok {
				return true
			}
		}
		return false
	}
	var out []tfc.Workspace
	for _, w := range all {
		if len(include) > 0 && !matches(include, w.Name) {
			continue
		}
		if matches(exclude, w.Name) {
			continue
		}
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Keys renders the object key of every workspace and refuses templates
// that would make two workspaces overwrite each other.
func Keys(tmpl, org string, wss []tfc.Workspace) (map[string]string, error) {
	if tmpl == "" {
		tmpl = DefaultKeyTemplate
	}
	t, err := template.New("key").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return nil, fmt.Errorf("bad key template: %w", err)
	}
	keys := make(map[string]string, len(wss))
	owner := make(map[string]string, len(wss))
	for _, w := range wss {
		var b bytes.Buffer
		err := t.Execute(&b, KeyData{
			Org:              org,
			Workspace:        w.Name,
			WorkspaceID:      w.ID,
			WorkingDirectory: strings.Trim(w.WorkingDirectory, "/"),
			Tags:             w.Tags,
		})
		if err != nil {
			return nil, fmt.Errorf("bad key template: %w", err)
		}
		key := strings.TrimLeft(strings.TrimSpace(b.String()), "/")
		if key == "" || strings.HasSuffix(key, "/") {
			return nil, fmt.Errorf("key template renders %q for workspace %s: not a usable object key", b.String(), w.Name)
		}
		if other, dup := owner[key]; dup {
			return nil, fmt.Errorf("key template renders the same key %q for workspaces %s and %s; include {{.Workspace}} in it", key, other, w.Name)
		}
		owner[key] = w.Name
		keys[w.ID] = key
	}
	return keys, nil
}

// Exporter copies state for a set of workspaces.
type Exporter struct {
	TFC   *tfc.Client
	Store store.Store
	Opts  Options
	// Started, when set, is called as work on each workspace begins.
	Started func(workspace string)
	// Progress, when set, is called as each workspace finishes.
	Progress func(Result)
}

// Run exports every workspace and returns one result per workspace, in
// the order given. A failure on one workspace does not stop the others.
func (e *Exporter) Run(ctx context.Context, wss []tfc.Workspace) ([]Result, error) {
	keys, err := Keys(e.Opts.KeyTemplate, e.Opts.Org, wss)
	if err != nil {
		return nil, err
	}
	n := e.Opts.Concurrency
	if n < 1 {
		n = 1
	}
	results := make([]Result, len(wss))
	sem := make(chan struct{}, n)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, w := range wss {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, w tfc.Workspace) {
			defer wg.Done()
			defer func() { <-sem }()
			if e.Started != nil {
				mu.Lock()
				e.Started(w.Name)
				mu.Unlock()
			}
			r := e.one(ctx, w, keys[w.ID])
			results[i] = r
			if e.Progress != nil {
				mu.Lock()
				e.Progress(r)
				mu.Unlock()
			}
		}(i, w)
	}
	wg.Wait()
	return results, nil
}

func (e *Exporter) one(ctx context.Context, w tfc.Workspace, key string) (r Result) {
	r = Result{Workspace: w.Name, Location: e.Store.Location(key)}
	fail := func(err error) Result {
		r.Status = StatusFailed
		r.Error = err.Error()
		return r
	}

	// Lock before reading, so that the version read is the last one.
	if e.Opts.Lock && !e.Opts.DryRun {
		err := e.TFC.Lock(ctx, w.ID, "tfc2s3: state exported for migration")
		switch {
		case errors.Is(err, tfc.ErrConflict):
			// Held by a user, or by a run that may still write state.
			r.Note = "was already locked: check that no run is in progress"
		case err != nil:
			return fail(fmt.Errorf("locking workspace: %w", err))
		}
		r.Locked = true
	}

	sv, err := e.TFC.CurrentStateVersion(ctx, w.ID)
	if errors.Is(err, tfc.ErrNotFound) {
		r.Status = StatusNoState
		r.Location = ""
		return r
	}
	if err != nil {
		return fail(err)
	}
	r.StateVersion, r.Serial, r.TerraformVersion = sv.ID, sv.Serial, sv.TerraformVersion

	if e.Opts.DryRun {
		r.Status = StatusDryRun
		return r
	}

	body, hdr, err := e.fetch(ctx, sv)
	if err != nil {
		return fail(err)
	}
	sum := sha256.Sum256(body)
	r.Bytes, r.Lineage, r.SHA256 = len(body), hdr.Lineage, hex.EncodeToString(sum[:])
	if hdr.TerraformVersion != "" {
		r.TerraformVersion = hdr.TerraformVersion
	}
	if err := e.Store.Put(ctx, key, body, metadata(e.Opts.Org, w, sv, hdr)); err != nil {
		return fail(err)
	}

	if e.Opts.History {
		versions, err := e.TFC.ListStateVersions(ctx, e.Opts.Org, w.Name)
		if err != nil {
			return fail(fmt.Errorf("listing state versions: %w", err))
		}
		for _, old := range versions {
			if old.DownloadURL == "" {
				continue // discarded or not yet finalized
			}
			b, h, err := e.fetch(ctx, old)
			if err != nil {
				return fail(fmt.Errorf("history: %w", err))
			}
			hkey := fmt.Sprintf("%s.history/%08d-%s.tfstate", key, old.Serial, old.ID)
			if err := e.Store.Put(ctx, hkey, b, metadata(e.Opts.Org, w, old, h)); err != nil {
				return fail(fmt.Errorf("history: %w", err))
			}
			r.HistoryVersions++
		}
	}

	r.Status = StatusExported
	return r
}

type stateHeader struct {
	Version          int    `json:"version"`
	Serial           *int64 `json:"serial"`
	Lineage          string `json:"lineage"`
	TerraformVersion string `json:"terraform_version"`
}

// fetch downloads a state version and checks that it is the state file
// the API said it would be.
func (e *Exporter) fetch(ctx context.Context, sv tfc.StateVersion) ([]byte, stateHeader, error) {
	var hdr stateHeader
	body, err := e.TFC.Download(ctx, sv)
	if err != nil {
		return nil, hdr, fmt.Errorf("downloading %s: %w", sv.ID, err)
	}
	if err := json.Unmarshal(body, &hdr); err != nil {
		return nil, hdr, fmt.Errorf("%s is not a valid state file: %w", sv.ID, err)
	}
	if hdr.Serial == nil {
		return nil, hdr, fmt.Errorf("%s is not a state file: no serial", sv.ID)
	}
	if *hdr.Serial != sv.Serial {
		return nil, hdr, fmt.Errorf("%s: downloaded state has serial %d, API reports %d", sv.ID, *hdr.Serial, sv.Serial)
	}
	return body, hdr, nil
}

func metadata(org string, w tfc.Workspace, sv tfc.StateVersion, hdr stateHeader) map[string]string {
	m := map[string]string{
		"tfc-organization":  org,
		"tfc-workspace":     w.Name,
		"tfc-workspace-id":  w.ID,
		"tfc-state-version": sv.ID,
		"tfstate-serial":    strconv.FormatInt(sv.Serial, 10),
	}
	if hdr.Lineage != "" {
		m["tfstate-lineage"] = hdr.Lineage
	}
	if hdr.TerraformVersion != "" {
		m["terraform-version"] = hdr.TerraformVersion
	}
	return m
}
