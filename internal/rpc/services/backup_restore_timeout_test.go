// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/auth"
	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/scheduler"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"github.com/stretchr/testify/require"
)

// deadlineWriter remembers the write deadline that was set last.
type deadlineWriter struct {
	http.ResponseWriter
	last *atomic.Pointer[time.Time]
}

func (w deadlineWriter) SetWriteDeadline(deadline time.Time) error {
	w.last.Store(&deadline)
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(deadline)
}

// TestBackupAndRestoreOutlastTheWriteTimeout backs up and restores a server that
// takes longer to stop than the HTTP server allows for a response. Each must
// finish, start the server again, and tell its caller.
func TestBackupAndRestoreOutlastTheWriteTimeout(t *testing.T) {
	const writeTimeout = 2 * time.Second
	oldTimeout := restorePlayabilityTimeout
	restorePlayabilityTimeout = 50 * time.Millisecond
	t.Cleanup(func() { restorePlayabilityTimeout = oldTimeout })
	for _, tc := range []struct {
		operation string
		version   int
	}{{"backup", 1}, {"backup", 2}, {"restore", 1}, {"restore", 2}} {
		version := tc.version
		t.Run(fmt.Sprintf("%s over HTTP/%d", tc.operation, version), func(t *testing.T) {
			svc, store, serverID, dataDir := restoreFixture(t)
			ctx := restoreContext(t)
			status := storage.StatusRunning
			if tc.operation == "backup" {
				status = storage.StatusUnhealthy // It is stopped, but gets no commands first.
			}
			require.NoError(t, store.UpdateServerFields(ctx, serverID, map[string]any{"container_id": "original", "status": status}))

			var called, deadline atomic.Pointer[time.Time]
			var unlimited atomic.Bool
			var running atomic.Bool
			running.Store(true)
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/_ping":
					w.Header().Set("Api-Version", "1.45")
					w.Header().Set("Ostype", "linux")
				case strings.HasSuffix(r.URL.Path, "/info"):
					_, _ = w.Write([]byte(`{"MemTotal":17179869184}`))
				case strings.HasSuffix(r.URL.Path, "/exec"):
					http.Error(w, `{"message":"no console"}`, http.StatusInternalServerError)
				case strings.HasSuffix(r.URL.Path, "/stop"):
					// The write timeout of the call has passed when the server stops.
					time.Sleep(time.Until(called.Load().Add(writeTimeout + 200*time.Millisecond)))
					last := deadline.Load()
					unlimited.Store(last != nil && last.IsZero())
					running.Store(false)
					w.WriteHeader(http.StatusNoContent)
				case strings.HasSuffix(r.URL.Path, "/start"):
					running.Store(true)
					w.WriteHeader(http.StatusNoContent)
				case strings.HasSuffix(r.URL.Path, "/json"):
					state := `{"Status":"exited","Running":false}`
					if running.Load() {
						state = `{"Status":"running","Running":true}`
					}
					_, _ = w.Write([]byte(`{"Id":"original","Name":"/original","State":` + state + `}`))
				default:
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			t.Cleanup(daemon.Close)
			client, err := docker.NewClient("tcp://"+strings.TrimPrefix(daemon.URL, "http://"), logger.New())
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			svc.docker = client
			dir := t.TempDir()
			svc.SetScheduler(scheduler.NewScheduler(store, client, nil, &appconfig.Config{Storage: appconfig.StorageConfig{
				DataDir: dir, BackupDir: filepath.Join(dir, "backups"),
			}}, nil, logger.New()))

			_, handler := NewBackupHandler(svc)
			var served atomic.Int32
			panel := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				now := time.Now()
				called.Store(&now)
				served.Store(int32(r.ProtoMajor))
				handler.ServeHTTP(deadlineWriter{w, &deadline}, r.WithContext(auth.WithUser(r.Context(), auth.GetUserFromContext(ctx))))
			}))
			protocols := new(http.Protocols)
			protocols.SetHTTP1(version == 1)
			protocols.SetUnencryptedHTTP2(version == 2)
			panel.Config.Protocols = protocols
			panel.Config.ReadTimeout = writeTimeout
			panel.Config.WriteTimeout = writeTimeout
			panel.Start()
			t.Cleanup(panel.Close)
			transport := &http.Transport{Protocols: protocols}
			t.Cleanup(transport.CloseIdleConnections)
			caller := carbonpanelv1connect.NewBackupServiceClient(&http.Client{Transport: transport}, panel.URL)

			id := "b-slow-stop"
			if tc.operation == "backup" {
				require.NoError(t, os.WriteFile(filepath.Join(dataDir, "server.properties"), []byte("motd=Live\n"), 0o600))
				resp, err := caller.CreateBackup(context.Background(), connect.NewRequest(&v1.CreateBackupRequest{ServerId: serverID, StopForBackup: true}))
				require.NoError(t, err)
				require.True(t, resp.Msg.Success)
				id = resp.Msg.Backup.Id
			} else {
				restoreBackupRecord(t, store, ctx, id, serverID, "motd=Restored\n")
				resp, err := caller.RestoreBackup(context.Background(), connect.NewRequest(&v1.RestoreBackupRequest{Id: id}))
				require.NoError(t, err)
				require.True(t, resp.Msg.Success)
				restored, err := os.ReadFile(filepath.Join(dataDir, "server.properties"))
				require.NoError(t, err)
				require.Equal(t, "motd=Restored\n", string(restored))
			}
			require.EqualValues(t, version, served.Load())
			require.True(t, unlimited.Load(), "the "+tc.operation+" had a write deadline while the server stopped, or did not stop it")
			require.True(t, running.Load(), "the server was left stopped")
			require.NoError(t, store.AssertNoServerOperation(ctx, serverID))
			rec, err := store.GetBackupRecord(ctx, id)
			require.NoError(t, err)
			require.Equal(t, "complete", rec.Status)
		})
	}
}

// TestArchiveRequestSetsItsDeadline: a server archive operation has one hour, for
// its work and for its response.
func TestArchiveRequestSetsItsDeadline(t *testing.T) {
	var set []time.Time
	ctx := WithArchiveResponseDeadline(context.Background(), func(deadline time.Time) error {
		set = append(set, deadline)
		return nil
	})
	ctx, cancel := (&ServerService{log: logger.New()}).beginArchiveRequest(ctx)
	defer cancel()
	work, limited := ctx.Deadline()
	require.True(t, limited)
	require.Equal(t, []time.Time{work}, set)
	require.WithinDuration(t, time.Now().Add(time.Hour), work, time.Minute)
}
