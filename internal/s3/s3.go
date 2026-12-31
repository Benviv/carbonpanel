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
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	appconfig "github.com/athNdev/carbon-panel/internal/config"
)

// Uploader uploads backup archives to S3-compatible storage (MINE-138).
type Uploader struct {
	client    *s3.Client
	bucket    string
	prefix    string
	backendID string
}

// ErrUploadBeforeCommit means the transfer never invoked a call that could
// publish the object. Errors returned after either publishing call are unknown.
var ErrUploadBeforeCommit = errors.New("offsite upload stopped before object publication")

type uploadCommitTracker struct {
	*s3.Client
	attempted atomic.Bool
}

func (c *uploadCommitTracker) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.attempted.Store(true)
	return c.Client.PutObject(ctx, in, opts...)
}

func (c *uploadCommitTracker) CompleteMultipartUpload(ctx context.Context, in *s3.CompleteMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	c.attempted.Store(true)
	return c.Client.CompleteMultipartUpload(ctx, in, opts...)
}

// Enabled reports whether offsite upload is configured.
func Enabled(cfg appconfig.S3Config) bool {
	return cfg.Enabled && cfg.Bucket != ""
}

// NewUploader builds an uploader from config. Returns an error when the
// config is incomplete so callers fail fast at startup, not mid-backup.
func NewUploader(cfg appconfig.S3Config) (*Uploader, error) {
	if !Enabled(cfg) {
		return nil, fmt.Errorf("s3 backup not configured (enabled + bucket required)")
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	awsCfg := aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
	}
	endpoint := strings.TrimRight(cfg.Endpoint, "/")
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = cfg.ForcePathStyle
	})
	// Bind pending intents to the addressed backend, excluding credentials and
	// prefix. The persisted, fully qualified object key includes the latter.
	identity := sha256.Sum256([]byte(fmt.Sprintf("%t %q %q %q %t", cfg.Endpoint != "", endpoint, region, cfg.Bucket, cfg.ForcePathStyle)))
	return &Uploader{client: client, bucket: cfg.Bucket, prefix: strings.Trim(cfg.Prefix, "/"), backendID: fmt.Sprintf("s3-v1:%x", identity)}, nil
}

func (u *Uploader) BackendID() string { return u.backendID }

// Key returns the object key for a backup archive.
func (u *Uploader) Key(serverID, filename string) string {
	if u.prefix == "" {
		return path.Join(serverID, filename)
	}
	return path.Join(u.prefix, serverID, filename)
}

// Upload streams a local archive via multipart upload. Returns object key.
func (u *Uploader) Upload(ctx context.Context, serverID, localPath string) (string, error) {
	f, err := os.Open(localPath)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUploadBeforeCommit, err)
	}
	defer func() { _ = f.Close() }()
	key := u.Key(serverID, filepath.Base(localPath))
	tracked := &uploadCommitTracker{Client: u.client}
	tm := transfermanager.New(tracked)
	if _, err := tm.UploadObject(ctx, &transfermanager.UploadObjectInput{
		Bucket: &u.bucket,
		Key:    &key,
		Body:   f,
	}); err != nil {
		if !tracked.attempted.Load() {
			return "", fmt.Errorf("%w: %w", ErrUploadBeforeCommit, err)
		}
		return "", fmt.Errorf("s3 upload: %w", err)
	}
	return key, nil
}

// Download fetches an object key to a local path.
func (u *Uploader) Download(ctx context.Context, key, localPath string) error {
	if err := os.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
		return fmt.Errorf("create download dir: %w", err)
	}
	f, err := os.Create(localPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	tm := transfermanager.New(u.client)
	if _, err := tm.DownloadObject(ctx, &transfermanager.DownloadObjectInput{
		Bucket:   &u.bucket,
		Key:      &key,
		WriterAt: f,
	}); err != nil {
		_ = f.Close()
		_ = os.Remove(localPath)
		return fmt.Errorf("s3 download: %w", err)
	}
	return nil
}

// CheckObjectSize confirms that an object is accessible. Older catalog rows
// without a recorded size only require a successful metadata read.
func (u *Uploader) CheckObjectSize(ctx context.Context, key string, size int64) error {
	object, err := u.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &u.bucket, Key: &key})
	if err != nil {
		return fmt.Errorf("s3 read object metadata: %w", err)
	}
	if size > 0 && (object.ContentLength == nil || *object.ContentLength != size) {
		return fmt.Errorf("offsite backup size does not match the catalog")
	}
	return nil
}

// VerifyObject reads the exact stored bytes, without creating a local file or
// relying on metadata supplied by the uploader. The caller bounds its time.
func (u *Uploader) VerifyObject(ctx context.Context, key string, size int64, digest string) error {
	if size <= 0 || size == math.MaxInt64 || len(digest) != sha256.Size*2 {
		return fmt.Errorf("unsettled offsite backup has no valid catalog size and checksum")
	}
	object, err := u.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &u.bucket, Key: &key})
	if err != nil {
		return fmt.Errorf("s3 read unsettled object: %w", err)
	}
	defer func() { _ = object.Body.Close() }()
	if object.ContentLength != nil && *object.ContentLength != size {
		return fmt.Errorf("unsettled offsite backup size does not match the catalog")
	}
	stream := sha256.New()
	n, err := io.Copy(stream, io.LimitReader(object.Body, size+1))
	if err != nil {
		return fmt.Errorf("s3 read unsettled object bytes: %w", err)
	}
	if n != size || !strings.EqualFold(fmt.Sprintf("%x", stream.Sum(nil)), digest) {
		return fmt.Errorf("unsettled offsite backup checksum does not match the catalog")
	}
	return nil
}

// Delete removes an object key from the configured S3 bucket.
func (u *Uploader) Delete(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	if _, err := u.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: &u.bucket,
		Key:    &key,
	}); err != nil {
		return fmt.Errorf("s3 delete: %w", err)
	}
	return nil
}
