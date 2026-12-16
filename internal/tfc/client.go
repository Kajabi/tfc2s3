// Package tfc is a small read-mostly client for the HCP Terraform
// (Terraform Cloud) and Terraform Enterprise API. It covers only what is
// needed to inventory workspaces and download their state.
package tfc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultHostname is the hostname of HCP Terraform.
const DefaultHostname = "app.terraform.io"

const maxAttempts = 6

// ErrNotFound is returned when the API answers 404. For a workspace's
// current state version that means the workspace has no state yet.
var ErrNotFound = errors.New("not found")

// ErrConflict is returned when the API answers 409, for example when
// locking a workspace that is already locked.
var ErrConflict = errors.New("conflict")

// APIError is any other non-success response.
type APIError struct {
	Method string
	URL    string
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.URL, e.Status, e.Body)
}

// Client talks to one HCP Terraform or Terraform Enterprise host.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
	ua    string

	// Backoff is the base delay between retries. Tests shorten it.
	Backoff time.Duration

	// OnRetry, when set, is called before each wait for a retry with how
	// long the wait is and why, in words fit for a status line. It can be
	// called from several goroutines at once.
	OnRetry func(wait time.Duration, reason string)
}

// transport carries every request. It is nil, meaning Go's default, in
// every normal build; only the demo build (see demo.go) sets it.
var transport http.RoundTripper

// New returns a client for hostname. A bare hostname is reached over
// HTTPS; a full URL (scheme included) is used as given.
func New(hostname, token, userAgent string) (*Client, error) {
	if hostname == "" {
		hostname = DefaultHostname
	}
	raw := hostname
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid hostname %q", hostname)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return &Client{
		base:    u,
		token:   token,
		http:    &http.Client{Timeout: 10 * time.Minute, Transport: transport},
		ua:      userAgent,
		Backoff: time.Second,
	}, nil
}

// Workspace is the subset of workspace attributes this tool uses.
type Workspace struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Tags             []string `json:"tags"`
	ExecutionMode    string   `json:"execution_mode"`
	TerraformVersion string   `json:"terraform_version"`
	WorkingDirectory string   `json:"working_directory"`
	VCSRepo          string   `json:"vcs_repo"`
	ResourceCount    int      `json:"resource_count"`
	Locked           bool     `json:"locked"`
}

// StateVersion is one stored version of a workspace's state.
type StateVersion struct {
	ID               string
	Serial           int64
	CreatedAt        time.Time
	DownloadURL      string
	TerraformVersion string
}

type page struct {
	Data json.RawMessage `json:"data"`
	Meta struct {
		Pagination struct {
			NextPage *int `json:"next-page"`
		} `json:"pagination"`
	} `json:"meta"`
}

type workspaceResource struct {
	ID         string `json:"id"`
	Attributes struct {
		Name             string   `json:"name"`
		TagNames         []string `json:"tag-names"`
		ExecutionMode    string   `json:"execution-mode"`
		TerraformVersion string   `json:"terraform-version"`
		WorkingDirectory string   `json:"working-directory"`
		ResourceCount    int      `json:"resource-count"`
		Locked           bool     `json:"locked"`
		VCSRepo          *struct {
			Identifier string `json:"identifier"`
		} `json:"vcs-repo"`
	} `json:"attributes"`
}

func (r workspaceResource) workspace() Workspace {
	w := Workspace{
		ID:               r.ID,
		Name:             r.Attributes.Name,
		Tags:             r.Attributes.TagNames,
		ExecutionMode:    r.Attributes.ExecutionMode,
		TerraformVersion: r.Attributes.TerraformVersion,
		WorkingDirectory: r.Attributes.WorkingDirectory,
		ResourceCount:    r.Attributes.ResourceCount,
		Locked:           r.Attributes.Locked,
	}
	if r.Attributes.VCSRepo != nil {
		w.VCSRepo = r.Attributes.VCSRepo.Identifier
	}
	if w.Tags == nil {
		w.Tags = []string{}
	}
	return w
}

type stateVersionResource struct {
	ID         string `json:"id"`
	Attributes struct {
		Serial           int64     `json:"serial"`
		CreatedAt        time.Time `json:"created-at"`
		DownloadURL      string    `json:"hosted-state-download-url"`
		TerraformVersion string    `json:"terraform-version"`
	} `json:"attributes"`
}

func (r stateVersionResource) stateVersion() StateVersion {
	return StateVersion{
		ID:               r.ID,
		Serial:           r.Attributes.Serial,
		CreatedAt:        r.Attributes.CreatedAt,
		DownloadURL:      r.Attributes.DownloadURL,
		TerraformVersion: r.Attributes.TerraformVersion,
	}
}

// ListWorkspaces returns every workspace in org. When tags is non-empty,
// only workspaces carrying all of those tags are returned.
func (c *Client) ListWorkspaces(ctx context.Context, org string, tags []string) ([]Workspace, error) {
	q := url.Values{}
	if len(tags) > 0 {
		q.Set("search[tags]", strings.Join(tags, ","))
	}
	var out []Workspace
	err := c.paginate(ctx, "/organizations/"+url.PathEscape(org)+"/workspaces", q, func(data json.RawMessage) error {
		var items []workspaceResource
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		for _, it := range items {
			out = append(out, it.workspace())
		}
		return nil
	})
	return out, err
}

// CurrentStateVersion returns the state version Terraform would use for
// the next run. It returns ErrNotFound for a workspace with no state.
func (c *Client) CurrentStateVersion(ctx context.Context, workspaceID string) (StateVersion, error) {
	body, err := c.do(ctx, http.MethodGet, c.api("/workspaces/"+url.PathEscape(workspaceID)+"/current-state-version", nil), nil, true)
	if err != nil {
		return StateVersion{}, err
	}
	var doc struct {
		Data stateVersionResource `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return StateVersion{}, fmt.Errorf("decoding state version: %w", err)
	}
	return doc.Data.stateVersion(), nil
}

// ListStateVersions returns every stored state version of a workspace,
// newest first.
func (c *Client) ListStateVersions(ctx context.Context, org, workspaceName string) ([]StateVersion, error) {
	q := url.Values{}
	q.Set("filter[organization][name]", org)
	q.Set("filter[workspace][name]", workspaceName)
	var out []StateVersion
	err := c.paginate(ctx, "/state-versions", q, func(data json.RawMessage) error {
		var items []stateVersionResource
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		for _, it := range items {
			out = append(out, it.stateVersion())
		}
		return nil
	})
	return out, err
}

// Download fetches the raw state file of a state version.
func (c *Client) Download(ctx context.Context, sv StateVersion) ([]byte, error) {
	if sv.DownloadURL == "" {
		return nil, fmt.Errorf("state version %s has no download URL (it may have been discarded)", sv.ID)
	}
	u, err := url.Parse(sv.DownloadURL)
	if err != nil {
		return nil, fmt.Errorf("state version %s: bad download URL: %w", sv.ID, err)
	}
	return c.do(ctx, http.MethodGet, u.String(), nil, c.trusts(u))
}

// Lock locks a workspace so that no run can change its state. Locking a
// workspace that is already locked returns ErrConflict.
func (c *Client) Lock(ctx context.Context, workspaceID, reason string) error {
	body, _ := json.Marshal(map[string]string{"reason": reason})
	_, err := c.do(ctx, http.MethodPost, c.api("/workspaces/"+url.PathEscape(workspaceID)+"/actions/lock", nil), body, true)
	return err
}

// trusts reports whether the API token may be sent to u. State download
// URLs point at the API host itself (Terraform Enterprise) or at a sibling
// host of HCP Terraform (archivist.terraform.io); the token goes nowhere
// else.
func (c *Client) trusts(u *url.URL) bool {
	if u.Scheme != c.base.Scheme {
		return false
	}
	api, dl := strings.ToLower(c.base.Hostname()), strings.ToLower(u.Hostname())
	if api == dl {
		return u.Port() == c.base.Port()
	}
	const hcp = ".terraform.io"
	return u.Scheme == "https" && strings.HasSuffix(api, hcp) && strings.HasSuffix(dl, hcp)
}

func (c *Client) api(path string, q url.Values) string {
	u := *c.base
	u.Path = c.base.Path + "/api/v2" + path
	u.RawPath = ""
	if len(q) > 0 {
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func (c *Client) paginate(ctx context.Context, path string, q url.Values, each func(json.RawMessage) error) error {
	if q == nil {
		q = url.Values{}
	}
	q.Set("page[size]", "100")
	for n := 1; ; {
		q.Set("page[number]", strconv.Itoa(n))
		body, err := c.do(ctx, http.MethodGet, c.api(path, q), nil, true)
		if err != nil {
			return err
		}
		var p page
		if err := json.Unmarshal(body, &p); err != nil {
			return fmt.Errorf("decoding %s: %w", path, err)
		}
		if err := each(p.Data); err != nil {
			return fmt.Errorf("decoding %s: %w", path, err)
		}
		if p.Meta.Pagination.NextPage == nil || *p.Meta.Pagination.NextPage <= n {
			return nil
		}
		n = *p.Meta.Pagination.NextPage
	}
}

// do sends one request, retrying rate limits (429), server errors and
// transport failures with backoff.
func (c *Client) do(ctx context.Context, method, rawURL string, body []byte, auth bool) ([]byte, error) {
	var lastErr error
	var delay time.Duration
	var reason string
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			if c.OnRetry != nil {
				c.OnRetry(delay, reason)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}
		delay = c.Backoff << attempt

		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
		if err != nil {
			return nil, err
		}
		if auth {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/vnd.api+json")
		}
		if c.ua != "" {
			req.Header.Set("User-Agent", c.ua)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr, reason = err, "connection problem"
			continue
		}
		data, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()

		apiErr := &APIError{Method: method, URL: redact(rawURL), Status: resp.StatusCode, Body: snippet(data)}
		switch {
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			lastErr, reason = apiErr, fmt.Sprintf("server error (HTTP %d)", resp.StatusCode)
			if resp.StatusCode == http.StatusTooManyRequests {
				reason = "rate limited"
			}
			if s, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil && s >= 0 {
				delay = time.Duration(s * float64(time.Second))
			}
			continue
		case resp.StatusCode == http.StatusNotFound:
			return nil, fmt.Errorf("%w: %s %s", ErrNotFound, method, redact(rawURL))
		case resp.StatusCode == http.StatusConflict:
			return nil, fmt.Errorf("%w: %s", ErrConflict, apiErr)
		case resp.StatusCode >= 400:
			return nil, apiErr
		}
		if readErr != nil {
			lastErr, reason = readErr, "connection problem"
			continue
		}
		return data, nil
	}
	return nil, fmt.Errorf("giving up after %d attempts: %w", maxAttempts, lastErr)
}

// redact drops the query string, which on download URLs can carry a
// signature.
func redact(rawURL string) string {
	if i := strings.IndexByte(rawURL, '?'); i >= 0 {
		return rawURL[:i]
	}
	return rawURL
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// Account identifies the user or team a token belongs to.
type Account struct {
	Username string
	Email    string
}

// Account returns who the client's token belongs to. It is the cheapest
// call that proves a token works.
func (c *Client) Account(ctx context.Context) (Account, error) {
	body, err := c.do(ctx, http.MethodGet, c.api("/account/details", nil), nil, true)
	if err != nil {
		return Account{}, err
	}
	var doc struct {
		Data struct {
			Attributes struct {
				Username string `json:"username"`
				Email    string `json:"email"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return Account{}, fmt.Errorf("decoding account: %w", err)
	}
	return Account{Username: doc.Data.Attributes.Username, Email: doc.Data.Attributes.Email}, nil
}

// ListOrganizations returns the names of the organizations the token can
// see, sorted.
func (c *Client) ListOrganizations(ctx context.Context) ([]string, error) {
	var out []string
	err := c.paginate(ctx, "/organizations", nil, func(data json.RawMessage) error {
		var items []struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(data, &items); err != nil {
			return err
		}
		for _, it := range items {
			out = append(out, it.ID)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// Hostname returns the host the client talks to.
func (c *Client) Hostname() string { return c.base.Host }

// IsUnauthorized reports whether err is the API rejecting the token.
func IsUnauthorized(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && (apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden)
}
