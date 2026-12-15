package store

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestS3Put(t *testing.T) {
	type put struct {
		path, body string
		header     http.Header
	}
	var got []put
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, "unexpected "+r.Method, http.StatusMethodNotAllowed)
			return
		}
		b, _ := io.ReadAll(r.Body)
		got = append(got, put{r.URL.Path, string(b), r.Header.Clone()})
		w.Header().Set("ETag", `"abc"`)
	}))
	defer srv.Close()

	client := s3.New(s3.Options{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
	})
	st := NewS3(client, "states", "/tfc/", S3Options{SSE: "aws:kms", KMSKeyID: "alias/tfstate"})

	err := st.Put(context.Background(), "app-prod/terraform.tfstate", []byte(`{"serial":9}`), map[string]string{"tfstate-serial": "9"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d requests, want 1", len(got))
	}
	p := got[0]
	if p.path != "/states/tfc/app-prod/terraform.tfstate" {
		t.Errorf("path = %s", p.path)
	}
	if p.body != `{"serial":9}` {
		t.Errorf("body = %s", p.body)
	}
	for h, want := range map[string]string{
		"X-Amz-Server-Side-Encryption":                "aws:kms",
		"X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id": "alias/tfstate",
		"X-Amz-Meta-Tfstate-Serial":                   "9",
		"Content-Type":                                "application/json",
	} {
		if p.header.Get(h) != want {
			t.Errorf("%s = %q, want %q", h, p.header.Get(h), want)
		}
	}
	if loc := st.Location("a/b"); loc != "s3://states/tfc/a/b" {
		t.Errorf("Location = %s", loc)
	}
}

func TestOpen(t *testing.T) {
	ctx := context.Background()
	if st, err := Open(ctx, "./out", S3Options{}); err != nil || st != Dir("./out") {
		t.Errorf("a plain path should open a directory store: %v %v", st, err)
	}
	for _, bad := range []string{"gs://bucket", "s3://"} {
		if _, err := Open(ctx, bad, S3Options{}); err == nil {
			t.Errorf("Open(%q) should fail", bad)
		}
	}
	if _, err := Open(ctx, "s3://b", S3Options{SSE: "bogus"}); err == nil {
		t.Errorf("a bad --sse should fail")
	}
}

func TestDirKeepsKeysInside(t *testing.T) {
	root := t.TempDir()
	d := Dir(filepath.Join(root, "out"))
	if err := d.Put(context.Background(), "../../escape/terraform.tfstate", []byte("{}"), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "out", "escape", "terraform.tfstate")); err != nil {
		t.Errorf("a key with .. should stay inside the directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "escape")); !os.IsNotExist(err) {
		t.Errorf("key escaped the destination directory")
	}
}
