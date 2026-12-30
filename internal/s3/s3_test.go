// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package s3

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	appconfig "github.com/athNdev/carbon-panel/internal/config"
)

func TestEnabled(t *testing.T) {
	if Enabled(appconfig.S3Config{}) {
		t.Fatalf("empty config must be disabled")
	}
	if Enabled(appconfig.S3Config{Enabled: true}) {
		t.Fatalf("missing bucket must be disabled")
	}
	if !Enabled(appconfig.S3Config{Enabled: true, Bucket: "b"}) {
		t.Fatalf("complete config must be enabled")
	}
}

func TestVerifyObjectStopsReadingWhenBudgetExpires(t *testing.T) {
	started := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "6")
		_, _ = w.Write([]byte("ver"))
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
			return
		}
		started <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	uploader, err := NewUploader(appconfig.S3Config{
		Enabled: true, Bucket: "fixture", Endpoint: server.URL, ForcePathStyle: true,
		AccessKey: "fixture", SecretKey: "fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	verify, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("verify")))
	if err := uploader.VerifyObject(verify, "pending", 6, digest); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the verification budget to stop the partial read, got %v", err)
	}
	select {
	case <-started:
	default:
		t.Fatal("the request did not reach the partial-response fixture")
	}
}

func TestUploadDistinguishesPreCommitRejectionFromAnUnknownPut(t *testing.T) {
	requests := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- r.Method + " " + r.URL.Path:
		default:
			t.Error("too many requests reached the phase fixture")
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<Error><Code>AccessDenied</Code></Error>"))
	}))
	t.Cleanup(server.Close)
	uploader, err := NewUploader(appconfig.S3Config{
		Enabled: true, Bucket: "fixture", Endpoint: server.URL, ForcePathStyle: true,
		AccessKey: "fixture", SecretKey: "fixture",
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	small := filepath.Join(dir, "small.zip")
	if err := os.WriteFile(small, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large.zip")
	f, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	truncateErr := f.Truncate(32 << 20)
	closeErr := f.Close()
	if truncateErr != nil || closeErr != nil {
		t.Fatal(errors.Join(truncateErr, closeErr))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err = uploader.Upload(ctx, "node", small); err == nil || errors.Is(err, ErrUploadBeforeCommit) {
		t.Fatalf("a refused PutObject still has an unknown outcome, got %v", err)
	}
	if _, err = uploader.Upload(ctx, "node", large); !errors.Is(err, ErrUploadBeforeCommit) {
		t.Fatalf("rejected multipart initiation should establish no publication, got %v", err)
	}
	for _, want := range []string{"PUT /fixture/node/small.zip", "POST /fixture/node/large.zip"} {
		select {
		case got := <-requests:
			if got != want {
				t.Fatalf("received %s, want %s", got, want)
			}
		default:
			t.Fatalf("did not receive expected request %s", want)
		}
	}
}

func TestNewUploaderValidation(t *testing.T) {
	if _, err := NewUploader(appconfig.S3Config{}); err == nil {
		t.Fatalf("expected error for empty config")
	}
	up, err := NewUploader(appconfig.S3Config{Enabled: true, Bucket: "b", Region: "eu-west-1", Prefix: "/backups/"})
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if got := up.Key("srv1", "a.zip"); got != "backups/srv1/a.zip" {
		t.Fatalf("unexpected key: %s", got)
	}
	up2, err := NewUploader(appconfig.S3Config{Enabled: true, Bucket: "b", Endpoint: "http://minio:9000", ForcePathStyle: true})
	if err != nil {
		t.Fatalf("endpoint config rejected: %v", err)
	}
	if got := up2.Key("srv1", "a.zip"); got != "srv1/a.zip" {
		t.Fatalf("unexpected key without prefix: %s", got)
	}
}
