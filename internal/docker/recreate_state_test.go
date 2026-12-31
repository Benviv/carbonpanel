// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	models "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/moby/moby/client"
)

const (
	stateUp         = `{"Status":"running","Running":true}`
	stateStarting   = `{"Status":"running","Running":true,"Health":{"Status":"starting"}}`
	stateRestarting = `{"Status":"restarting","Running":true,"Restarting":true}`
	stateUnhealthy  = `{"Status":"running","Running":true,"Health":{"Status":"unhealthy"}}`
	statePaused     = `{"Status":"paused","Running":true,"Paused":true}`
	stateDown       = `{"Status":"exited"}`
	stateCreated    = `{"Status":"created"}`
)

// TestRecreateContainerGoesByTheContainersState replaces a container in each
// state that Docker reports, and ends the replacement of one that is still
// starting in different ways.
func TestRecreateContainerGoesByTheContainersState(t *testing.T) {
	for _, tc := range []struct {
		name     string
		before   string
		failed   bool   // the panel has marked the server as failed
		leaveAt  string // the Docker call during which the caller leaves
		exits    bool   // the server exits before Docker is asked to kill it
		failAt   string // the Docker call that fails
		wantErr  bool
		running  string // the container that is up afterwards
		wantStop bool   // the old container was asked to stop
	}{
		{name: "running", before: stateUp, wantStop: true, running: "replacement"},
		{name: "unhealthy", before: stateUnhealthy, wantStop: true, running: "replacement"},
		{name: "still starting", before: stateStarting, wantStop: true, running: "replacement"},
		{name: "between two attempts to start", before: stateRestarting, wantStop: true, running: "replacement"},
		{name: "between two attempts to start, marked as failed", before: stateRestarting, failed: true, wantStop: true, running: "replacement"},
		{name: "paused", before: statePaused, wantStop: true},
		{name: "stopped", before: stateDown},
		{name: "unknown", before: `{"Status":"unheard-of"}`, wantErr: true},

		{name: "still starting, stop fails", before: stateStarting, failAt: "stop", wantErr: true, wantStop: true, running: "original"},
		{name: "still starting, retention fails", before: stateStarting, failAt: "rename", wantErr: true, wantStop: true, running: "original"},
		{name: "still starting, create fails", before: stateStarting, failAt: "create", wantErr: true, wantStop: true, running: "original"},
		{name: "still starting, caller leaves during the stop", before: stateStarting, leaveAt: "stop", wantErr: true, wantStop: true, running: "original"},
		{name: "still starting, caller leaves as the server exits", before: stateStarting, leaveAt: "stop", exits: true, wantErr: true, wantStop: true, running: "original"},
		{name: "still starting, caller leaves during the create", before: stateStarting, leaveAt: "create", wantErr: true, wantStop: true, running: "original"},
		{name: "still starting, replacement does not start", before: stateStarting, failAt: "start", wantErr: true, wantStop: true, running: "original"},
		{name: "still starting, caller leaves during the start", before: stateStarting, leaveAt: "start", wantErr: true, wantStop: true, running: "original"},
		{name: "still starting, caller leaves during the removal", before: stateStarting, leaveAt: "remove", wantStop: true, running: "replacement"},
		{name: "paused, retention fails", before: statePaused, failAt: "rename", wantErr: true, wantStop: true},
		{name: "stopped, create fails", before: stateDown, failAt: "create", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, leave := context.WithCancel(context.Background())
			defer leave()

			var mu sync.Mutex
			states := map[string]string{"original": tc.before}
			stopped := false
			name := "original" // of the old container
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call, id := path.Base(r.URL.Path), path.Base(path.Dir(r.URL.Path))
				if r.Method == http.MethodDelete {
					call, id = "remove", call
				}
				if strings.Contains(r.URL.Path, "/images/") {
					call = "image"
				}
				if call == tc.leaveAt && ctx.Err() == nil {
					_, _ = io.Copy(io.Discard, r.Body) // The end of the request is noticed after its body.
					leave()
					select {
					case <-r.Context().Done():
						if call == "start" || call == "remove" {
							return // Docker never got to it.
						}
					case <-time.After(5 * time.Second): // The call goes on without the caller.
					}
				}
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if call == tc.failAt && !(call == "start" && id == "original") {
					stopped = stopped || call == "stop"
					http.Error(w, `{"message":"refused"}`, http.StatusInternalServerError)
					return
				}
				switch call {
				case "_ping":
					w.Header().Set("Api-Version", "1.45")
				case "image":
					_, _ = w.Write([]byte(`{"Id":"sha256:fixture"}`))
				case "json":
					_, _ = w.Write([]byte(`{"Id":"` + id + `","Name":"/` + id + `","State":` + states[id] + `}`))
				case "stop":
					stopped = true
					switch {
					case states[id] == statePaused:
						http.Error(w, `{"message":"container is paused"}`, http.StatusInternalServerError)
						return
					case tc.leaveAt == "stop" && !tc.exits:
						return // Docker gives up waiting; the server is still up.
					}
					states[id] = stateDown
					w.WriteHeader(http.StatusNoContent)
				case "kill":
					if tc.failAt == "stop" || states[id] == stateDown {
						http.Error(w, `{"message":"container is not running"}`, http.StatusConflict)
						return
					}
					states[id] = stateDown
					w.WriteHeader(http.StatusNoContent)
				case "unpause":
					states[id] = stateUp
					w.WriteHeader(http.StatusNoContent)
				case "rename":
					name = r.URL.Query().Get("name")
					w.WriteHeader(http.StatusNoContent)
				case "create":
					states["replacement"] = stateCreated
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"Id":"replacement"}`))
				case "start":
					for other, state := range states {
						if other != id && state != stateDown && state != stateCreated {
							t.Errorf("%s was started while %s was up", id, other)
						}
					}
					states[id] = stateUp
					w.WriteHeader(http.StatusNoContent)
				case "remove":
					if states[id] != stateDown && states[id] != stateCreated {
						t.Errorf("%s was removed while it was %s", id, states[id])
					}
					delete(states, id)
					w.WriteHeader(http.StatusNoContent)
				default:
					http.NotFound(w, r)
				}
			}))
			defer daemon.Close()
			sdk, err := NewAPIClient(client.WithHost(fakeDockerHost(t, daemon)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sdk.Close() }()

			server := testRecreateServer(t)
			if tc.failed {
				server.Status = models.StatusError
			}
			c := &Client{docker: sdk, log: logger.New(), gameStop: func(context.Context, string) error { return nil }}
			result, err := c.RecreateContainer(ctx, "original", server, &models.ServerConfig{})
			if (err != nil) != tc.wantErr {
				t.Fatalf("RecreateContainer() error = %v, want an error %v", err, tc.wantErr)
			}

			mu.Lock()
			defer mu.Unlock()
			wantID := "replacement"
			if tc.wantErr {
				wantID = "original"
			}
			if result == nil || result.NewContainerID != wantID {
				t.Errorf("result = %+v, want %s tracked", result, wantID)
			}
			if stopped != tc.wantStop {
				t.Errorf("the old container was asked to stop = %v, want %v", stopped, tc.wantStop)
			}
			if tc.wantErr && name != "original" {
				t.Errorf("the old container is called %s afterwards, want its own name back", name)
			}
			if _, kept := states["original"]; kept != tc.wantErr {
				t.Errorf("the old container was kept = %v, want %v", kept, tc.wantErr)
			}
			for _, id := range []string{"original", "replacement"} {
				state := states[id]
				up := strings.Contains(state, `"Running":true`)
				if up != (id == tc.running) {
					t.Errorf("%s is %q afterwards, want up = %v", id, state, id == tc.running)
				}
			}
			if result != nil && result.WasRunning != (tc.running != "") {
				t.Errorf("WasRunning = %v, want %v", result.WasRunning, tc.running != "")
			}
		})
	}
}
