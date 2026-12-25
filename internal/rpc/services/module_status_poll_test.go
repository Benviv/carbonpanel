// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"gorm.io/gorm"
)

// Reading a module corrects its recorded status. That must not undo what was
// saved after the row was read: a settings update, or another container.
func TestStatusPollsKeepWhatWasSavedMeanwhile(t *testing.T) {
	ctx := context.Background()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.45")
		if strings.HasSuffix(r.URL.Path, "/json") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"sidecar","State":{"Status":"running","Running":true}}`))
		}
	}))
	defer api.Close()
	cli, err := docker.NewClient(strings.Replace(api.URL, "http://", "tcp://", 1), logger.New())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()

	get := func(s *ModuleService) error {
		_, err := s.GetModule(ctx, connect.NewRequest(&v1.GetModuleRequest{Id: "map"}))
		return err
	}
	list := func(s *ModuleService) error {
		_, err := s.ListModules(ctx, connect.NewRequest(&v1.ListModulesRequest{}))
		return err
	}
	settings := map[string]any{"memory": 1234}
	replaced := map[string]any{"memory": 1234, "container_id": "newer", "status": storage.ModuleStatusStarting}
	for _, tc := range []struct {
		name      string
		container string
		recorded  storage.ModuleStatus
		poll      func(*ModuleService) error
		saved     map[string]any
		want      storage.ModuleStatus
	}{
		{"get, settings saved", "sidecar", storage.ModuleStatusStopped, get, settings, storage.ModuleStatusRunning},
		{"get, container replaced", "sidecar", storage.ModuleStatusStopped, get, replaced, storage.ModuleStatusStarting},
		{"list, settings saved", "sidecar", storage.ModuleStatusStopped, list, settings, storage.ModuleStatusRunning},
		{"list, container replaced", "sidecar", storage.ModuleStatusStopped, list, replaced, storage.ModuleStatusStarting},
		{"stalled creation, settings saved", "", storage.ModuleStatusCreating, list, settings, storage.ModuleStatusError},
		{"stalled creation, creation ended without a container", "", storage.ModuleStatusCreating, list, map[string]any{"memory": 1234, "status": storage.ModuleStatusRunning}, storage.ModuleStatusRunning},
		{"stalled creation, container saved first", "", storage.ModuleStatusCreating, list, map[string]any{"memory": 1234, "container_id": "newer"}, storage.ModuleStatusCreating},
		{"stalled creation, container created", "", storage.ModuleStatusCreating, list, replaced, storage.ModuleStatusStarting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := setupTestStore(t)
			defer func() { _ = store.Close() }()
			if err := store.CreateModule(ctx, &storage.Module{
				ID: "map", Name: "map", ServerID: "srv", TemplateID: "tpl", NodeID: "local",
				ContainerID: tc.container, Status: tc.recorded, UpdatedAt: time.Now().Add(-time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
			saved := false
			if err := store.DB().Callback().Query().After("gorm:query").Register("test:save_after_read", func(tx *gorm.DB) {
				if tx.Statement.Table == "modules" && !saved {
					saved = true
					if err := store.DB().Table("modules").Where("id = ?", "map").Updates(tc.saved).Error; err != nil {
						t.Error(err)
					}
				}
			}); err != nil {
				t.Fatal(err)
			}
			manager := module.NewManager(store, cli, nil, &config.Config{}, nil, logger.New())
			if err := tc.poll(&ModuleService{store: store, moduleManager: manager, log: logger.New()}); err != nil {
				t.Fatal(err)
			}
			row, err := store.GetModule(ctx, "map")
			if err != nil {
				t.Fatal(err)
			}
			container, _ := tc.saved["container_id"].(string)
			if container == "" {
				container = tc.container
			}
			if !saved || row.Memory != 1234 || row.ContainerID != container || row.Status != tc.want {
				t.Fatalf("module = memory %d, container %q, status %s; want 1234, %q, %s", row.Memory, row.ContainerID, row.Status, container, tc.want)
			}
		})
	}
}

// The Stop request must not answer "stopped" for a stop that Docker refused and
// whose result is unknown. Reading the module later corrects its status.
func TestStopModuleReportsAnUnconfirmedStop(t *testing.T) {
	ctx := context.Background()
	exited := false
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.45")
		if r.URL.Path == "/_ping" {
			return
		}
		if exited && strings.HasSuffix(r.URL.Path, "/json") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"sidecar","State":{"Status":"exited"}}`))
			return
		}
		http.Error(w, `{"message":"daemon is busy"}`, http.StatusInternalServerError)
	}))
	defer api.Close()
	cli, err := docker.NewClient(strings.Replace(api.URL, "http://", "tcp://", 1), logger.New())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()
	store := setupTestStore(t)
	defer func() { _ = store.Close() }()
	if err := store.CreateModule(ctx, &storage.Module{
		ID: "map", Name: "map", ServerID: "srv", TemplateID: "tpl", NodeID: "local",
		ContainerID: "sidecar", Status: storage.ModuleStatusRunning,
	}); err != nil {
		t.Fatal(err)
	}
	service := &ModuleService{store: store, log: logger.New(),
		moduleManager: module.NewManager(store, cli, nil, &config.Config{}, nil, logger.New())}

	resp, err := service.StopModule(ctx, connect.NewRequest(&v1.StopModuleRequest{Id: "map"}))
	if connect.CodeOf(err) != connect.CodeInternal || !strings.Contains(err.Error(), "daemon is busy") {
		t.Fatalf("StopModule = %v, %v; want Docker's error", resp, err)
	}
	if row, err := store.GetModule(ctx, "map"); err != nil || row.Status != storage.ModuleStatusStopping {
		t.Fatalf("module = %+v, %v; want status stopping", row, err)
	}
	exited = true
	if _, err := service.GetModule(ctx, connect.NewRequest(&v1.GetModuleRequest{Id: "map"})); err != nil {
		t.Fatal(err)
	}
	if row, err := store.GetModule(ctx, "map"); err != nil || row.Status != storage.ModuleStatusStopped {
		t.Fatalf("module = %+v, %v; want the exit recorded", row, err)
	}
}
