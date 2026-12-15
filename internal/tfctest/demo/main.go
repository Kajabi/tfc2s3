// Command demo runs a stand-in for HCP Terraform that serves a fictional
// organization, so tfc2s3 can be tried, and its documentation recorded,
// without an account or any real infrastructure.
//
//	go run ./internal/tfctest/demo
//	tfc2s3 --hostname http://127.0.0.1:8765     # token: test-token
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/Kajabi/tfc2s3/internal/tfctest"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8765", "address to listen on")
	latency := flag.Duration("latency", 400*time.Millisecond, "how long each state download takes")
	throttle := flag.Int("throttle", 0, "answer this many requests with a rate limit first")
	flag.Parse()
	srv, err := tfctest.NewDemo(*addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(1)
	}
	defer srv.Close()
	srv.SetLatency(*latency)
	srv.SetThrottle(*throttle)
	srv.SetRetryAfter(2)
	fmt.Printf("Demo Terraform Cloud is running.\n\n  tfc2s3 --hostname %s\n\nWhen asked for a token, use: %s\nCtrl-C to stop.\n", srv.URL, tfctest.Token)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	<-stop
}
