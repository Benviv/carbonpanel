// SPDX-License-Identifier: MPL-2.0

package services

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"

	"github.com/athNdev/carbon-panel/internal/backupcrypt"
	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// Set CARBON_TEST_MOTO_PYTHON to a Python interpreter with moto[server]==5.1.11.
// The child owns its in-memory buckets and binds an OS-assigned loopback port.
// Closing stdin stops the server, including on assertion failure.
func newOffsiteFixture(t *testing.T) (appconfig.S3Config, *awss3.Client) {
	t.Helper()
	python := os.Getenv("CARBON_TEST_MOTO_PYTHON")
	if python == "" {
		t.Skip("set CARBON_TEST_MOTO_PYTHON to run the disposable S3 integration test")
	}
	const serve = `
import sys, threading
from moto.server import create_backend_app
from werkzeug.serving import make_server
server = make_server("127.0.0.1", 0, create_backend_app("s3"), threaded=True)
thread = threading.Thread(target=server.serve_forever, daemon=True)
thread.start()
print(server.server_port, flush=True)
try:
    sys.stdin.buffer.read()
finally:
    server.shutdown()
    thread.join()
    server.server_close()
`
	cmd := exec.Command(python, "-I", "-c", serve)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("S3 fixture exited: %v", err)
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	var port uint16
	_, err = fmt.Sscan(strings.TrimSpace(line), &port)
	require.NoError(t, err)
	require.NotZero(t, port)
	cfg := appconfig.S3Config{
		Enabled: true, Bucket: "offsite-fixture", Prefix: "nightly", Region: "us-east-1",
		Endpoint: fmt.Sprintf("http://127.0.0.1:%d", port), ForcePathStyle: true,
		AccessKey: "fixture", SecretKey: "fixture", DeleteLocalCopy: true,
	}
	// Observe the named bucket independently of the application's endpoint resolver.
	observer := awss3.NewFromConfig(aws.Config{
		Region: cfg.Region, Credentials: credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
	}, func(o *awss3.Options) {
		o.BaseEndpoint = &cfg.Endpoint
		o.UsePathStyle = true
	})
	_, err = observer.CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &cfg.Bucket})
	require.NoError(t, err)
	return cfg, observer
}

func offsiteTreeHashes(t *testing.T, dir string) map[string]string {
	t.Helper()
	hashes := make(map[string]string)
	root := os.DirFS(dir)
	err := fs.WalkDir(root, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := fs.ReadFile(root, name)
		if err != nil {
			return err
		}
		hashes[name] = fmt.Sprintf("%x", sha256.Sum256(content))
		return nil
	})
	require.NoError(t, err)
	return hashes
}

func TestScheduledEncryptedOffsiteRestore(t *testing.T) {
	s3cfg, observer := newOffsiteFixture(t)
	svc, db, serverID, root := restoreFixture(t)
	ctx := restoreContext(t)
	dataDir := t.TempDir()
	const keyID = "fixture-key"
	key := strings.Repeat("ab", 32)
	cfg := &appconfig.Config{Storage: appconfig.StorageConfig{
		DataDir: dataDir, BackupDir: filepath.Join(dataDir, "backups"), S3: s3cfg,
		BackupEncryption: appconfig.BackupEncryptionConfig{KeyID: keyID, Key: key},
	}}
	svc.s3cfg = s3cfg
	svc.SetWorldDataDir(dataDir)
	sched := scheduler.NewScheduler(db, nil, nil, cfg, nil, logger.New())

	world := filepath.Join(root, "world")
	require.NoError(t, os.MkdirAll(filepath.Join(world, "region"), 0700))
	level := filepath.Join(world, "level.dat")
	region := filepath.Join(world, "region", "r.0.0.mca")
	require.NoError(t, os.WriteFile(level, []byte("fixture level at backup\n"), 0600))
	require.NoError(t, os.WriteFile(region, []byte{0, 1, 0xff, 0, 0x42}, 0600))
	source := offsiteTreeHashes(t, root)
	task := &storage.ScheduledTask{
		ID: "offsite-task", ServerID: serverID, Name: "nightly", TaskType: storage.TaskTypeBackup,
		Status: storage.TaskStatusEnabled, Schedule: storage.ScheduleTypeInterval, IntervalSecs: 3600,
	}
	require.NoError(t, db.CreateScheduledTask(ctx, task))
	run, err := sched.TriggerTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, storage.ExecutionStatusCompleted, run.Status)
	t.Logf("scheduler: %s", run.Output)
	require.Contains(t, run.Output, "offsite: S3 (")
	records, err := db.ListBackupRecords(ctx, serverID, 0)
	require.NoError(t, err)
	require.Len(t, records, 1)
	rec := records[0]
	require.True(t, rec.Encrypted)
	require.Equal(t, keyID, rec.EncryptionKeyID)
	require.Equal(t, path.Join(s3cfg.Prefix, serverID, rec.Name), rec.RemoteKey)
	require.Empty(t, rec.Path)
	archive := filepath.Join(cfg.Storage.BackupDir, filepath.Base(root), rec.Name)
	require.NoFileExists(t, archive)
	require.NoFileExists(t, archive+".sha256")

	object, err := observer.GetObject(ctx, &awss3.GetObjectInput{Bucket: &s3cfg.Bucket, Key: &rec.RemoteKey})
	require.NoError(t, err)
	stored, err := io.ReadAll(object.Body)
	closeErr := object.Body.Close()
	require.NoError(t, err)
	require.NoError(t, closeErr)
	digest := sha256.Sum256(stored)
	require.Equal(t, rec.SHA256, hex.EncodeToString(digest[:]))
	require.EqualValues(t, len(stored), rec.SizeBytes)
	sample := filepath.Join(t.TempDir(), "published")
	require.NoError(t, os.WriteFile(sample, stored, 0600))
	objectKeyID, err := backupcrypt.EncryptedKeyID(sample)
	require.NoError(t, err)
	require.Equal(t, keyID, objectKeyID)
	t.Logf("remote object: s3://%s/%s bytes=%d ciphertext_sha256=%x key_id=%s", s3cfg.Bucket, rec.RemoteKey, len(stored), digest, objectKeyID)

	require.NoError(t, os.WriteFile(level, []byte("level changed after backup\n"), 0600))
	require.NoError(t, os.Remove(region))
	require.NoError(t, os.WriteFile(filepath.Join(world, "after-backup.txt"), []byte("preserve on refusal\n"), 0600))
	live := offsiteTreeHashes(t, root)
	request := connect.NewRequest(&v1.RestoreBackupRequest{Id: rec.ID})
	refused := func(code connect.Code, message string) {
		t.Helper()
		_, err := svc.RestoreBackup(ctx, request)
		require.Error(t, err)
		require.Equal(t, code, connect.CodeOf(err))
		require.ErrorContains(t, err, message)
		require.Equal(t, live, offsiteTreeHashes(t, root))
		t.Logf("restore refused: %v; preserved hashes=%v", err, live)
	}
	refused(connect.CodeFailedPrecondition, "no encryption key")
	require.NoError(t, svc.SetBackupEncryption(keyID, strings.Repeat("cd", 32)))
	refused(connect.CodeDataLoss, "cannot decrypt backup")

	// Even the correct key must not bypass the catalog checksum.
	require.NoError(t, svc.SetBackupEncryption(keyID, key))
	replace := func(body []byte) {
		t.Helper()
		_, err := observer.PutObject(ctx, &awss3.PutObjectInput{
			Bucket: &s3cfg.Bucket, Key: &rec.RemoteKey, Body: bytes.NewReader(body),
		})
		require.NoError(t, err)
	}
	corrupt := bytes.Clone(stored)
	corrupt[len(corrupt)-1] ^= 1
	replace(corrupt)
	refused(connect.CodeDataLoss, "backup archive checksum mismatch")
	replace(stored)
	resp, err := svc.RestoreBackup(ctx, request)
	require.NoError(t, err)
	require.True(t, resp.Msg.Success)
	require.Contains(t, resp.Msg.Message, "archive's per-file sha256")
	got := offsiteTreeHashes(t, root)
	require.Equal(t, source, got)
	t.Logf("correct-key restore: %s; source and restored hashes=%v", resp.Msg.Message, got)
}
