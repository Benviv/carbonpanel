// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/athNdev/carbon-panel/internal/auth"
	appconfig "github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/download"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// storedServerID is the server every case stores. A handler that answers
// "server not found" for it is wrong: only the read failed.
const storedServerID = "srv-read-errors"

// serverReadFixture is one store with one server, and the logger the service
// under test is built with.
type serverReadFixture struct {
	store *storage.Store
	log   *logger.Logger
}

func newServerReadFixture(t *testing.T) serverReadFixture {
	t.Helper()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.CreateServer(context.Background(), &storage.Server{
		ID: storedServerID, Name: "read-errors", NodeID: "local", DataPath: t.TempDir(),
		ModLoader: storage.ModLoaderVanilla, MCVersion: "1.21.1", Status: storage.StatusStopped,
	}))
	return serverReadFixture{store: store, log: logger.New()}
}

// failedServerReadLogs returns the lines that report a failed read.
func (f serverReadFixture) failedServerReadLogs() []string {
	var lines []string
	for _, line := range f.log.GetRecentLogs() {
		if strings.Contains(line, "Failed to get ") {
			lines = append(lines, line)
		}
	}
	return lines
}

// interruptReadsOf makes every store read of table end the way the database
// driver ends a query that its context cut short: the context is over, and the
// error is the driver's own, not the context's.
func interruptReadsOf(t *testing.T, store *storage.Store, table string, cancel context.CancelFunc) *atomic.Int32 {
	t.Helper()
	var reads atomic.Int32
	require.NoError(t, store.DB().Callback().Query().Before("gorm:query").Register("test:interrupt-read-"+table, func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			reads.Add(1)
			cancel()
			_ = tx.AddError(errors.New("interrupted (9)"))
		}
	}))
	return &reads
}

// serverReader is one place that reads the server row and answers its caller.
type serverReader struct {
	name string
	// afterOtherRead marks a handler that reads another row before the server.
	// A context that is already over is answered by that read, not this one.
	afterOtherRead bool
	// earlierReads counts reads of the server whose failure the handler
	// ignores before the read that it answers for.
	earlierReads int32
	// missing is what the handler says of a server that is not stored, where
	// that is not "server not found".
	missing string
	// build makes the service and returns the call for one server ID.
	build func(t *testing.T, f serverReadFixture) func(ctx context.Context, serverID string) error
}

// handler adapts one RPC to a serverReader call. msg builds the smallest
// request that reaches the server read.
func handler[Req, Res any](rpc func(context.Context, *connect.Request[Req]) (*connect.Response[Res], error), msg func(serverID string) *Req) func(context.Context, string) error {
	return func(ctx context.Context, serverID string) error {
		_, err := rpc(ctx, connect.NewRequest(msg(serverID)))
		return err
	}
}

func backupReaders() []serverReader {
	build := func(t *testing.T, f serverReadFixture) *BackupService {
		svc := NewBackupService(f.store, nil, nil, appconfig.S3Config{}, f.log)
		enforcer, err := rbac.NewEnforcer(f.store.DB())
		require.NoError(t, err)
		_ = enforcer.SeedDefaultPolicies(false)
		svc.SetEnforcer(enforcer)
		return svc
	}
	return []serverReader{
		{name: "BackupService.CreateBackup", build: func(t *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(build(t, f).CreateBackup, func(id string) *v1.CreateBackupRequest { return &v1.CreateBackupRequest{ServerId: id} })
		}},
		// RestoreBackup takes the server from the backup record, so each
		// server ID has a record of its own.
		{name: "BackupService.RestoreBackup", afterOtherRead: true, build: func(t *testing.T, f serverReadFixture) func(context.Context, string) error {
			for _, id := range []string{storedServerID, "absent"} {
				require.NoError(t, f.store.CreateBackupRecord(context.Background(), newBackupRecord("backup-of-"+id, id, "unused.zip")))
			}
			return handler(build(t, f).RestoreBackup, func(id string) *v1.RestoreBackupRequest { return &v1.RestoreBackupRequest{Id: "backup-of-" + id} })
		}},
	}
}

func configReaders() []serverReader {
	build := func(f serverReadFixture) *ConfigService {
		return NewConfigService(f.store, &appconfig.Config{}, nil, nil, f.log)
	}
	return []serverReader{
		{name: "ConfigService.GetServerConfig", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(build(f).GetServerConfig, func(id string) *v1.GetServerConfigRequest { return &v1.GetServerConfigRequest{ServerId: id} })
		}},
		{name: "ConfigService.UpdateServerConfig", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(build(f).UpdateServerConfig, func(id string) *v1.UpdateServerConfigRequest { return &v1.UpdateServerConfigRequest{ServerId: id} })
		}},
		{name: "ConfigService.GetUpdateBatch", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(build(f).GetUpdateBatch, func(id string) *v1.GetUpdateBatchRequest { return &v1.GetUpdateBatchRequest{ServerId: id} })
		}},
		{name: "ConfigService.DiscardUpdateBatch", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(build(f).DiscardUpdateBatch, func(id string) *v1.DiscardUpdateBatchRequest { return &v1.DiscardUpdateBatchRequest{ServerId: id} })
		}},
	}
}

func datapackReaders() []serverReader {
	build := func(f serverReadFixture) *DatapackService {
		return NewDatapackService(f.store, &appconfig.Config{}, nil, f.log)
	}
	return []serverReader{
		{name: "DatapackService.InstallDatapack", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(build(f).InstallDatapack, func(id string) *v1.InstallDatapackRequest { return &v1.InstallDatapackRequest{ServerId: id} })
		}},
		{name: "DatapackService.UploadDatapack", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(build(f).UploadDatapack, func(id string) *v1.UploadDatapackRequest {
				return &v1.UploadDatapackRequest{ServerId: id, UploadSessionId: "upload"}
			})
		}},
		{name: "DatapackService.ListDatapacks", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(build(f).ListDatapacks, func(id string) *v1.ListDatapacksRequest { return &v1.ListDatapacksRequest{ServerId: id} })
		}},
		{name: "DatapackService.DeleteDatapack", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(build(f).DeleteDatapack, func(id string) *v1.DeleteDatapackRequest { return &v1.DeleteDatapackRequest{ServerId: id} })
		}},
	}
}

// fileReaders leaves out SaveUploadedFile, which keeps its answer: see the
// comment at its read.
func fileReaders() []serverReader {
	build := func(t *testing.T, f serverReadFixture) *FileService {
		downloads := download.NewManager(t.TempDir(), time.Minute, f.log)
		svc := NewFileService(f.store, nil, nil, downloads, f.log)
		t.Cleanup(func() {
			svc.Stop()
			downloads.Stop()
		})
		return svc
	}
	file := func(name string, call func(svc *FileService) func(context.Context, string) error) serverReader {
		return serverReader{name: "FileService." + name, build: func(t *testing.T, f serverReadFixture) func(context.Context, string) error {
			return call(build(t, f))
		}}
	}
	return []serverReader{
		file("ListFiles", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.ListFiles, func(id string) *v1.ListFilesRequest { return &v1.ListFilesRequest{ServerId: id} })
		}),
		file("GetFile", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.GetFile, func(id string) *v1.GetFileRequest { return &v1.GetFileRequest{ServerId: id, Path: "a.txt"} })
		}),
		file("UpdateFile", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.UpdateFile, func(id string) *v1.UpdateFileRequest { return &v1.UpdateFileRequest{ServerId: id, Path: "a.txt"} })
		}),
		file("DeleteFile", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.DeleteFile, func(id string) *v1.DeleteFileRequest { return &v1.DeleteFileRequest{ServerId: id, Path: "a.txt"} })
		}),
		file("RenameFile", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.RenameFile, func(id string) *v1.RenameFileRequest {
				return &v1.RenameFileRequest{ServerId: id, Path: "a.txt", NewName: "b.txt"}
			})
		}),
		file("ExtractArchive", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.ExtractArchive, func(id string) *v1.ExtractArchiveRequest { return &v1.ExtractArchiveRequest{ServerId: id} })
		}),
		file("DownloadRemoteArchive", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.DownloadRemoteArchive, func(id string) *v1.DownloadRemoteArchiveRequest {
				return &v1.DownloadRemoteArchiveRequest{ServerId: id, Url: "https://example.com/world.zip"}
			})
		}),
		file("CreateFolder", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.CreateFolder, func(id string) *v1.CreateFolderRequest { return &v1.CreateFolderRequest{ServerId: id} })
		}),
		file("MoveFile", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.MoveFile, func(id string) *v1.MoveFileRequest { return &v1.MoveFileRequest{ServerId: id} })
		}),
		file("CopyFile", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.CopyFile, func(id string) *v1.CopyFileRequest { return &v1.CopyFileRequest{ServerId: id} })
		}),
		file("CreateArchive", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.CreateArchive, func(id string) *v1.CreateArchiveRequest { return &v1.CreateArchiveRequest{ServerId: id} })
		}),
		file("DownloadArchive", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.DownloadArchive, func(id string) *v1.DownloadArchiveRequest { return &v1.DownloadArchiveRequest{ServerId: id} })
		}),
		file("ExportWorld", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.ExportWorld, func(id string) *v1.ExportWorldRequest { return &v1.ExportWorldRequest{ServerId: id} })
		}),
		file("InitFileDownload", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.InitFileDownload, func(id string) *v1.InitFileDownloadRequest { return &v1.InitFileDownloadRequest{ServerId: id} })
		}),
		file("OpenStream", func(svc *FileService) func(context.Context, string) error {
			return handler(svc.OpenStream, func(id string) *v1.OpenStreamRequest { return &v1.OpenStreamRequest{ServerId: id, Path: "a.txt"} })
		}),
	}
}

func modReaders() []serverReader {
	mod := func(name string, call func(svc *ModService) func(context.Context, string) error) serverReader {
		return serverReader{name: "ModService." + name, build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return call(NewModService(f.store, nil, nil, f.log))
		}}
	}
	return []serverReader{
		mod("ListMods", func(svc *ModService) func(context.Context, string) error {
			return handler(svc.ListMods, func(id string) *v1.ListModsRequest { return &v1.ListModsRequest{ServerId: id} })
		}),
		mod("GetMod", func(svc *ModService) func(context.Context, string) error {
			return handler(svc.GetMod, func(id string) *v1.GetModRequest { return &v1.GetModRequest{ServerId: id} })
		}),
		mod("ImportUploadedMod", func(svc *ModService) func(context.Context, string) error {
			return handler(svc.ImportUploadedMod, func(id string) *v1.ImportUploadedModRequest {
				return &v1.ImportUploadedModRequest{ServerId: id, UploadSessionId: "upload"}
			})
		}),
		// UpdateMod reads the server in two places: one for reviewed
		// selections, one for a single mod.
		mod("UpdateMod with selections", func(svc *ModService) func(context.Context, string) error {
			return handler(svc.UpdateMod, func(id string) *v1.UpdateModRequest {
				return &v1.UpdateModRequest{ServerId: id, UpdateSelections: []*v1.ModUpdateSelection{{ModId: "mod"}}}
			})
		}),
		mod("UpdateMod", func(svc *ModService) func(context.Context, string) error {
			return handler(svc.UpdateMod, func(id string) *v1.UpdateModRequest { return &v1.UpdateModRequest{ServerId: id} })
		}),
		mod("DeleteMod", func(svc *ModService) func(context.Context, string) error {
			return handler(svc.DeleteMod, func(id string) *v1.DeleteModRequest { return &v1.DeleteModRequest{ServerId: id} })
		}),
		mod("GetFabricOptimizationStack", func(svc *ModService) func(context.Context, string) error {
			return handler(svc.GetFabricOptimizationStack, func(id string) *v1.GetFabricOptimizationStackRequest {
				return &v1.GetFabricOptimizationStackRequest{ServerId: id}
			})
		}),
		mod("InstallFabricOptimizationStack", func(svc *ModService) func(context.Context, string) error {
			return handler(svc.InstallFabricOptimizationStack, func(id string) *v1.InstallFabricOptimizationStackRequest {
				return &v1.InstallFabricOptimizationStackRequest{ServerId: id}
			})
		}),
	}
}

// lifecycleReaders are the handlers of server.go and server_archive.go that
// read the server before they act on it.
func lifecycleReaders() []serverReader {
	server := func(name string, call func(svc *ServerService) func(context.Context, string) error) serverReader {
		return serverReader{name: "ServerService." + name, build: func(t *testing.T, f serverReadFixture) func(context.Context, string) error {
			svc := NewServerService(f.store, nil, nil, &appconfig.Config{}, nil, nil, nil, nil, nil, f.log, nil, nil, nil)
			downloads := download.NewManager(t.TempDir(), time.Minute, f.log)
			t.Cleanup(downloads.Stop)
			svc.SetServerArchiveDownloads(downloads)
			return call(svc)
		}}
	}
	// StartServer looks at the server once before it claims the transition, to
	// wait for a stop that is under way, and ignores a failure of that look.
	start := server("StartServer", func(svc *ServerService) func(context.Context, string) error {
		return handler(svc.StartServer, func(id string) *v1.StartServerRequest { return &v1.StartServerRequest{Id: id} })
	})
	start.earlierReads = 1
	// MigrateServer names the server in its answer for a missing one.
	migrate := server("MigrateServer", func(svc *ServerService) func(context.Context, string) error {
		return handler(svc.MigrateServer, func(id string) *v1.MigrateServerRequest {
			return &v1.MigrateServerRequest{Id: id, TargetNodeId: "other-node"}
		})
	})
	migrate.missing = "server absent not found"
	return []serverReader{
		server("GetServer", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.GetServer, func(id string) *v1.GetServerRequest { return &v1.GetServerRequest{Id: id} })
		}),
		server("UpdateServer", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.UpdateServer, func(id string) *v1.UpdateServerRequest { return &v1.UpdateServerRequest{Id: id} })
		}),
		server("StageServerRuntimeUpdate", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.StageServerRuntimeUpdate, func(id string) *v1.StageServerRuntimeUpdateRequest {
				return &v1.StageServerRuntimeUpdateRequest{ServerId: id}
			})
		}),
		// With no record of a finished deletion, DeleteServer answers as the
		// others do. TestDeleteServerSettlesOnlyForAMissingServer has the rest.
		server("DeleteServer", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.DeleteServer, func(id string) *v1.DeleteServerRequest { return &v1.DeleteServerRequest{Id: id} })
		}),
		start,
		server("StopServer", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.StopServer, func(id string) *v1.StopServerRequest { return &v1.StopServerRequest{Id: id} })
		}),
		server("PauseServer", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.PauseServer, func(id string) *v1.PauseServerRequest { return &v1.PauseServerRequest{Id: id} })
		}),
		server("DeepSleepServer", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.DeepSleepServer, func(id string) *v1.DeepSleepServerRequest { return &v1.DeepSleepServerRequest{Id: id} })
		}),
		server("RestartServer", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.RestartServer, func(id string) *v1.RestartServerRequest { return &v1.RestartServerRequest{Id: id} })
		}),
		server("RecreateServer", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.RecreateServer, func(id string) *v1.RecreateServerRequest { return &v1.RecreateServerRequest{Id: id} })
		}),
		server("SendCommand", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.SendCommand, func(id string) *v1.SendCommandRequest { return &v1.SendCommandRequest{Id: id, Command: "list"} })
		}),
		server("ListServerPlayers", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.ListServerPlayers, func(id string) *v1.ListServerPlayersRequest { return &v1.ListServerPlayersRequest{ServerId: id} })
		}),
		server("UploadToMCLogs", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.UploadToMCLogs, func(id string) *v1.UploadToMCLogsRequest { return &v1.UploadToMCLogsRequest{Id: id} })
		}),
		server("GetServerLogs", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.GetServerLogs, func(id string) *v1.GetServerLogsRequest { return &v1.GetServerLogsRequest{Id: id} })
		}),
		server("ClearServerLogs", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.ClearServerLogs, func(id string) *v1.ClearServerLogsRequest { return &v1.ClearServerLogsRequest{Id: id} })
		}),
		migrate,
		server("ExportServerArchive", func(svc *ServerService) func(context.Context, string) error {
			return handler(svc.ExportServerArchive, func(id string) *v1.ExportServerArchiveRequest {
				return &v1.ExportServerArchiveRequest{
					ServerId:    id,
					Format:      v1.ServerArchiveFormat_SERVER_ARCHIVE_FORMAT_ZIP,
					Consistency: v1.ServerArchiveConsistency_SERVER_ARCHIVE_CONSISTENCY_STOPPED,
				}
			})
		}),
	}
}

// moduleReaders are the handlers of ModuleService that answer for a read of
// the server. Those that take the server from a module have modules of their
// own for each server ID.
func moduleReaders() []serverReader {
	module := func(name string, call func(svc *ModuleService) func(context.Context, string) error) serverReader {
		return serverReader{name: "ModuleService." + name, afterOtherRead: true, build: func(t *testing.T, f serverReadFixture) func(context.Context, string) error {
			for _, template := range []string{"tpl", blueMapTemplateID} {
				require.NoError(t, f.store.CreateModuleTemplate(context.Background(), &storage.ModuleTemplate{ID: template, Name: template, DockerImage: "alpine:latest"}))
			}
			for _, id := range []string{storedServerID, "absent"} {
				require.NoError(t, f.store.DB().Create(&storage.Module{
					ID: "renderer-of-" + id, Name: "renderer", ServerID: id, TemplateID: blueMapTemplateID, Status: "stopped",
					Metadata: map[string]string{blueMapManagedSignalKey: "true"},
				}).Error)
				require.NoError(t, f.store.DB().Create(&storage.Module{ID: "plain-of-" + id, Name: "plain", ServerID: id, TemplateID: "tpl", Status: "stopped"}).Error)
			}
			return call(NewModuleService(f.store, nil, nil, nil, nil, nil, nil, f.log))
		}}
	}
	create := module("CreateModule", func(svc *ModuleService) func(context.Context, string) error {
		return handler(svc.CreateModule, func(id string) *v1.CreateModuleRequest {
			return &v1.CreateModuleRequest{Name: "new", ServerId: id, TemplateId: "tpl"}
		})
	})
	create.afterOtherRead = false
	// A managed renderer is updated, started, restarted and recreated behind
	// one guard, which reads the renderer's server.
	guarded := func(name string, call func(svc *ModuleService) func(context.Context, string) error) serverReader {
		r := module(name+" of a managed renderer", call)
		r.missing = "renderer server not found"
		return r
	}
	memory := int32(2048)
	return []serverReader{
		create,
		guarded("UpdateModule", func(svc *ModuleService) func(context.Context, string) error {
			return handler(svc.UpdateModule, func(id string) *v1.UpdateModuleRequest { return &v1.UpdateModuleRequest{Id: "renderer-of-" + id} })
		}),
		guarded("StartModule", func(svc *ModuleService) func(context.Context, string) error {
			return handler(svc.StartModule, func(id string) *v1.StartModuleRequest { return &v1.StartModuleRequest{Id: "renderer-of-" + id} })
		}),
		guarded("RestartModule", func(svc *ModuleService) func(context.Context, string) error {
			return handler(svc.RestartModule, func(id string) *v1.RestartModuleRequest { return &v1.RestartModuleRequest{Id: "renderer-of-" + id} })
		}),
		guarded("RecreateModule", func(svc *ModuleService) func(context.Context, string) error {
			return handler(svc.RecreateModule, func(id string) *v1.RecreateModuleRequest { return &v1.RecreateModuleRequest{Id: "renderer-of-" + id} })
		}),
		module("UpdateModule with ports", func(svc *ModuleService) func(context.Context, string) error {
			return handler(svc.UpdateModule, func(id string) *v1.UpdateModuleRequest {
				return &v1.UpdateModuleRequest{Id: "plain-of-" + id, Ports: []*v1.ModulePort{{Name: "web", ContainerPort: 8100, HostPort: 18100}}}
			})
		}),
		module("UpdateModule staged", func(svc *ModuleService) func(context.Context, string) error {
			return handler(svc.UpdateModule, func(id string) *v1.UpdateModuleRequest {
				return &v1.UpdateModuleRequest{Id: "plain-of-" + id, Memory: &memory, Stage: true}
			})
		}),
	}
}

// modBrowseReaders are the three handlers of ModBrowseService. Each resolves
// the server before it asks the manager for anything, so none is given one.
func modBrowseReaders() []serverReader {
	browse := func(name string, call func(svc *ModBrowseService) func(context.Context, string) error) serverReader {
		return serverReader{name: "ModBrowseService." + name, build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return call(NewModBrowseService(f.store, nil, f.log))
		}}
	}
	return []serverReader{
		browse("SearchMods", func(svc *ModBrowseService) func(context.Context, string) error {
			return handler(svc.SearchMods, func(id string) *v1.SearchModsRequest { return &v1.SearchModsRequest{ServerId: id} })
		}),
		browse("GetModVersions", func(svc *ModBrowseService) func(context.Context, string) error {
			return handler(svc.GetModVersions, func(id string) *v1.GetModVersionsRequest { return &v1.GetModVersionsRequest{ServerId: id} })
		}),
		browse("InstallMods", func(svc *ModBrowseService) func(context.Context, string) error {
			return handler(svc.InstallMods, func(id string) *v1.InstallModsRequest { return &v1.InstallModsRequest{ServerId: id} })
		}),
	}
}

func taskAndPlayerReaders() []serverReader {
	return []serverReader{
		{name: "TaskService.CreateTask", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(NewTaskService(f.store, nil, f.log).CreateTask, func(id string) *v1.CreateTaskRequest { return &v1.CreateTaskRequest{ServerId: id} })
		}},
		// The handlers of PlayerService that answer for a server read it
		// through one method. Eight places call it; ListPlayers is one that
		// returns its answer to the caller.
		{name: "PlayerService.server", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			svc := NewPlayerService(f.store, f.log, nil)
			return func(ctx context.Context, serverID string) error {
				_, err := svc.server(ctx, serverID)
				return err
			}
		}},
		{name: "PlayerService.ListPlayers", build: func(_ *testing.T, f serverReadFixture) func(context.Context, string) error {
			return handler(NewPlayerService(f.store, f.log, nil).ListPlayers, func(id string) *v1.ListPlayersRequest { return &v1.ListPlayersRequest{ServerId: id} })
		}},
	}
}

// TestHandlersReportAFailedServerReadByItsCause runs the readers of the groups
// below. Each answers a read of the server row through serverReadError, or
// through rowReadError with a text of its own for a missing server. A read
// that fails says nothing about whether the server exists: only a missing row
// is NotFound, a finished context keeps its own code, and an error of the
// store is logged and reported as a failed read without its cause.
func TestHandlersReportAFailedServerReadByItsCause(t *testing.T) {
	var readers []serverReader
	for _, group := range [][]serverReader{
		backupReaders(), configReaders(), datapackReaders(), fileReaders(), modReaders(), taskAndPlayerReaders(),
		lifecycleReaders(), moduleReaders(), modBrowseReaders(),
	} {
		readers = append(readers, group...)
	}
	// Every case is called by an administrator: some handlers refuse a caller
	// they cannot name before they read anything.
	admin := func(ctx context.Context) context.Context {
		return auth.WithUser(ctx, &auth.AuthenticatedUser{ID: "u-admin", Username: "admin", Roles: []string{"admin"}})
	}
	finished := []struct {
		name string
		err  error
		want connect.Code
	}{
		{name: "cancelled", err: context.Canceled, want: connect.CodeCanceled},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: connect.CodeDeadlineExceeded},
	}
	// over uses no hook. The store refuses a context that is already over, so
	// the handler sees the store's own error for it.
	over := []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
		want connect.Code
	}{
		{name: "context already cancelled", want: connect.CodeCanceled, ctx: func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}},
		{name: "deadline already passed", want: connect.CodeDeadlineExceeded, ctx: func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Minute))
		}},
	}

	for _, r := range readers {
		wantReads := r.earlierReads + 1
		missing := r.missing
		if missing == "" {
			missing = "server not found"
		}
		t.Run(r.name+"/missing row", func(t *testing.T) {
			f := newServerReadFixture(t)
			call := r.build(t, f)

			err := call(admin(context.Background()), "absent")
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, connect.CodeNotFound, rpcErr.Code(), "error: %v", err)
			assert.Equal(t, missing, rpcErr.Message())
			assert.Empty(t, f.failedServerReadLogs(), "a missing row is not a failed read")
		})
		for _, c := range finished {
			t.Run(r.name+"/"+c.name, func(t *testing.T) {
				f := newServerReadFixture(t)
				call := r.build(t, f)
				reads := failReadsOf(t, f.store, "servers", c.err)

				err := call(admin(context.Background()), storedServerID)
				var rpcErr *connect.Error
				require.ErrorAs(t, err, &rpcErr)
				assert.Equal(t, c.want, rpcErr.Code(), "error: %v", err)
				assert.Equal(t, c.err.Error(), rpcErr.Message())
				assert.Equal(t, wantReads, reads.Load(), "the handler stops at the read that failed")
				assert.Empty(t, f.failedServerReadLogs(), "a finished context is the caller's, not a fault to log")
			})
		}
		t.Run(r.name+"/cancelled while the read runs", func(t *testing.T) {
			f := newServerReadFixture(t)
			call := r.build(t, f)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			reads := interruptReadsOf(t, f.store, "servers", cancel)

			err := call(admin(ctx), storedServerID)
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, connect.CodeCanceled, rpcErr.Code(), "error: %v", err)
			assert.Equal(t, context.Canceled.Error(), rpcErr.Message())
			assert.Equal(t, wantReads, reads.Load(), "the handler stops at the read that failed")
			assert.Empty(t, f.failedServerReadLogs(), "a finished context is the caller's, not a fault to log")
		})
		for _, c := range over {
			if r.afterOtherRead {
				continue
			}
			t.Run(r.name+"/"+c.name, func(t *testing.T) {
				f := newServerReadFixture(t)
				call := r.build(t, f)
				ctx, cancel := c.ctx()
				defer cancel()

				err := call(admin(ctx), storedServerID)
				require.Error(t, err)
				assert.Equal(t, c.want, connect.CodeOf(err), "error: %v", err)
				assert.Empty(t, f.failedServerReadLogs(), "a finished context is the caller's, not a fault to log")
			})
		}
		t.Run(r.name+"/database error", func(t *testing.T) {
			f := newServerReadFixture(t)
			call := r.build(t, f)
			cause := errors.New("database is locked")
			reads := failReadsOf(t, f.store, "servers", cause)

			err := call(admin(context.Background()), storedServerID)
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, connect.CodeInternal, rpcErr.Code(), "error: %v", err)
			// The caller is told that the read failed, not that the server
			// is missing, and does not see the store's own error.
			assert.Equal(t, "failed to get server", rpcErr.Message())
			assert.NotContains(t, err.Error(), cause.Error())
			assert.Equal(t, wantReads, reads.Load(), "the handler stops at the read that failed")
			// The cause goes to the log, once.
			logged := f.failedServerReadLogs()
			require.Len(t, logged, 1, "log: %v", f.log.GetRecentLogs())
			assert.True(t, strings.HasSuffix(logged[0], "ERROR: Failed to get server: "+cause.Error()), "log: %s", logged[0])
		})
	}
}

// TestManagedBlueMapInstallReportsAFailedServerRead covers the read that a
// managed install makes after CreateModule's own, once it holds the server's
// transition. Only a row that is gone means the server no longer exists. A
// request that fails at this read holds nothing afterwards, so the same
// request sent again installs the renderer. Each case has a server of its
// own, and waits for the worker that the install leaves holding the
// transition.
func TestManagedBlueMapInstallReportsAFailedServerRead(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		over bool // the request ends while the read runs
		code connect.Code
		text string
		logs int
	}{
		{name: "database error", err: errors.New("database is locked"), code: connect.CodeInternal, text: "failed to get server", logs: 1},
		{name: "cancelled while the read runs", err: errors.New("interrupted (9)"), over: true, code: connect.CodeCanceled, text: "context canceled"},
		{name: "row gone", err: gorm.ErrRecordNotFound, code: connect.CodeNotFound, text: "the server no longer exists"},
	} {
		t.Run(c.name, func(t *testing.T) {
			admin := auth.WithUser(context.Background(), &auth.AuthenticatedUser{ID: "admin-1", Roles: []string{"admin"}})
			serverID := "srv-install-" + c.code.String()
			store, _ := blueMapFixtureStore(t, admin, serverID, "default", "actual_world")
			t.Cleanup(func() { _ = store.Close() })
			t.Cleanup(func() {
				waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				assert.NoError(t, docker.WaitForServerTransition(waitCtx, serverID))
			})
			log := logger.New()
			svc := &ModuleService{
				store: store, enforcer: fakeModuleAuthorizer{allowCreate: true, allowStart: true},
				storageResolver: nodestorage.NewResolver(nil),
				moduleManager:   module.NewManager(store, nil, nil, &appconfig.Config{}, nil, log), log: log,
			}
			install := func(ctx context.Context) (*connect.Response[v1.CreateModuleResponse], error) {
				return svc.CreateModule(ctx, connect.NewRequest(&v1.CreateModuleRequest{
					Name: "BlueMap", ServerId: serverID, TemplateId: blueMapTemplateID,
					Metadata: map[string]string{blueMapManagedSignalKey: "true", blueMapConsentSignalKey: "true"},
				}))
			}
			ctx, cancel := context.WithCancel(admin)
			defer cancel()
			reads := atServerRead(t, store, 2, func(tx *gorm.DB) {
				if c.over {
					cancel()
				}
				_ = tx.AddError(c.err)
			})

			_, err := install(ctx)
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, c.code, rpcErr.Code(), "error: %v", err)
			assert.Equal(t, c.text, rpcErr.Message())
			assert.Equal(t, int32(2), reads.Load(), "the install stops at the read that failed")
			assert.Len(t, failedReadLogLines(log), c.logs, "log: %v", log.GetRecentLogs())

			resp, err := install(admin)
			require.NoError(t, err, "the failed request holds nothing")
			require.NotNil(t, resp.Msg.Module)
		})
	}
}

// TestSaveUploadedFileKeepsItsAnswerForAFailedServerRead holds the one read of
// this kind in file.go that is not answered through serverReadError. The MCP
// upload commit keeps its staged bytes for another try only when this call
// fails with a code that cannot mean "the save may have been written", and
// NotFound is the one it gets today. Change the answer and the gateway together.
func TestSaveUploadedFileKeepsItsAnswerForAFailedServerRead(t *testing.T) {
	for _, cause := range []error{errors.New("database is locked"), context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			f := newServerReadFixture(t)
			svc := NewFileService(f.store, nil, nil, nil, f.log)
			t.Cleanup(svc.Stop)
			reads := failReadsOf(t, f.store, "servers", cause)

			_, err := svc.SaveUploadedFile(context.Background(), connect.NewRequest(&v1.SaveUploadedFileRequest{
				ServerId: storedServerID, UploadSessionId: "upload",
			}))
			var rpcErr *connect.Error
			require.ErrorAs(t, err, &rpcErr)
			assert.Equal(t, connect.CodeNotFound, rpcErr.Code(), "error: %v", err)
			assert.Equal(t, "server not found", rpcErr.Message())
			assert.Equal(t, int32(1), reads.Load(), "the handler stops at the read that failed")
		})
	}
}
