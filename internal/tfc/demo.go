//go:build demo

package tfc

import (
	"net/http"
	"os"
)

// The demo build exists only to record docs/demo.gif. With
// TFC2S3_DEMO_SERVER set to the address of the demo server
// (internal/tfctest/demo), requests are delivered there instead of to the
// host in their URL, so the recording shows the same host names and links a
// real user sees while nothing leaves the machine. Normal builds do not
// contain this file.
func init() {
	if addr := os.Getenv("TFC2S3_DEMO_SERVER"); addr != "" {
		transport = demoTransport{addr}
	}
}

type demoTransport struct{ addr string }

func (t demoTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	to := r.Clone(r.Context())
	to.Host = r.URL.Host
	to.Header.Set("X-Forwarded-Proto", r.URL.Scheme)
	to.URL.Scheme, to.URL.Host = "http", t.addr
	return http.DefaultTransport.RoundTrip(to)
}
