// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/storageworker"
	"github.com/athNdev/carbon-panel/pkg/download"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"github.com/athNdev/carbon-panel/pkg/upload"
	"github.com/athNdev/carbon-panel/pkg/utils"
	"github.com/google/uuid"
)

// Compile-time check that FileService implements the interface
var _ carbonpanelv1connect.FileServiceHandler = (*FileService)(nil)

// extractionOp tracks an in-progress or completed extraction.
//
// State, Error and CompletedAt are written by the background extraction
// goroutine and read concurrently by GetExtractionStatus and
// cleanupExtractions, so they are guarded by mu. FilesExtracted is atomic.
type extractionOp struct {
	mu             sync.Mutex
	State          string // "extracting", "completed", "failed"
	FilesExtracted atomic.Int32
	Error          string
	CompletedAt    time.Time
	ServerID       string
	UserID         string
}

func (o *extractionOp) fail(msg string) {
	o.mu.Lock()
	o.State = "failed"
	o.Error = msg
	o.CompletedAt = time.Now()
	o.mu.Unlock()
}

func (o *extractionOp) complete() {
	o.mu.Lock()
	o.State = "completed"
	o.CompletedAt = time.Now()
	o.mu.Unlock()
}

func (o *extractionOp) snapshot() (state, errMsg string, completedAt time.Time) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.State, o.Error, o.CompletedAt
}

// remoteDownloadOp tracks background remote archive download and extraction.
//
// Status, Error and CompletedAt are written by the background goroutine and
// read concurrently by GetRemoteArchiveProgress, so they are guarded by mu.
// The counters are atomic.
type remoteDownloadOp struct {
	TaskID          string
	BytesDownloaded atomic.Int64
	TotalBytes      atomic.Int64
	ProgressPercent atomic.Int32

	mu          sync.Mutex
	Status      string // "downloading", "verifying", "extracting", "completed", "failed"
	Error       string
	CompletedAt time.Time
}

func (o *remoteDownloadOp) setStatus(status string) {
	o.mu.Lock()
	o.Status = status
	o.mu.Unlock()
}

func (o *remoteDownloadOp) fail(msg string) {
	o.mu.Lock()
	o.Status = "failed"
	o.Error = msg
	o.mu.Unlock()
}

func (o *remoteDownloadOp) complete() {
	o.mu.Lock()
	o.ProgressPercent.Store(100)
	o.Status = "completed"
	o.CompletedAt = time.Now()
	o.mu.Unlock()
}

func (o *remoteDownloadOp) markCompletedAt() {
	o.mu.Lock()
	o.CompletedAt = time.Now()
	o.mu.Unlock()
}

func (o *remoteDownloadOp) snapshot() (status, errMsg string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.Status, o.Error
}

// FileService implements the File service
type FileService struct {
	store           *storage.Store
	storageResolver *nodestorage.Resolver
	docker          *docker.Client
	log             *logger.Logger
	uploadManager   *upload.Manager
	downloadManager *download.Manager
	extractions     sync.Map
	remoteDownloads sync.Map

	// OSS-387 controller-owned bounded stream sessions. The gateway never
	// sees a storage handle; only opaque session ids cross the RPC boundary.
	streamMu sync.Mutex
	streams  *controllerStreamState

	// reaperDone is closed when the OSS-387 stream reaper goroutine exits.
	// It lets shutdown tests observe clean termination rather than infer it.
	reaperDone chan struct{}

	// cleanupStop terminates the background cleanupExtractions ticker. It was
	// previously started in the constructor with no way to stop it, leaking one
	// goroutine (holding a timer) for every FileService ever constructed - which
	// includes every test that builds one.
	cleanupStop chan struct{}
	stopOnce    sync.Once

	// Detached operations (archive extraction, remote downloads) own their
	// lifetime: their contexts come from jobCtx, not from the HTTP request.
	jobCtx      context.Context
	jobCancel   context.CancelFunc
	jobWait     sync.WaitGroup
	jobWaitDone sync.Once

	// allowPrivateArchiveEgress is the explicit operator opt-in for remote
	// archive URLs that target RFC1918 addresses. It defaults to false so a
	// user-supplied URL cannot reach a private network without configuration.
	allowPrivateArchiveEgress bool
}

// SetStorageResolver selects the storage transport before the service starts.
func (s *FileService) SetStorageResolver(resolver *nodestorage.Resolver) {
	s.storageResolver = resolver
}

// SetAllowPrivateArchiveEgress grants the explicit archive egress exception
// from operator configuration. Loopback and link-local targets stay blocked
// by the SSRF guard regardless of this flag.
func (s *FileService) SetAllowPrivateArchiveEgress(allow bool) {
	s.allowPrivateArchiveEgress = allow
}

// archiveEgressPolicy binds the operator flag to the named node that owns the
// destination server. An empty/unknown node can never unlock private egress.
func (s *FileService) archiveEgressPolicy(nodeID string) utils.EgressPolicy {
	return utils.ArchiveEgressPolicy(s.allowPrivateArchiveEgress, nodeID)
}

// NewFileService creates a new file service
func NewFileService(store *storage.Store, docker *docker.Client, uploadManager *upload.Manager, downloadManager *download.Manager, log *logger.Logger) *FileService {
	jobCtx, jobCancel := context.WithCancel(context.Background())
	svc := &FileService{
		store:           store,
		docker:          docker,
		log:             log,
		uploadManager:   uploadManager,
		downloadManager: downloadManager,
		cleanupStop:     make(chan struct{}),
		reaperDone:      make(chan struct{}),
		jobCtx:          jobCtx,
		jobCancel:       jobCancel,
	}
	go svc.cleanupExtractions()
	// OSS-387: bounded, owned TTL reaper for controller stream sessions. It
	// exits with cleanupStop/jobCtx on Stop() and never leaks a goroutine.
	go svc.reapStreams()
	return svc
}

// beginDetached claims a slot for an operation that outlives its RPC. The
// caller must invoke the release inside the spawned goroutine (or on every
// early return before handoff).
func (s *FileService) beginDetached() (context.Context, func()) {
	s.jobWait.Add(1)
	return s.jobCtx, s.jobWait.Done
}

// Stop terminates the cleanup goroutine and cancels all detached operations
// owned by this service, then waits for their accessor cleanup. Safe to call
// more than once.
func (s *FileService) Stop() {
	s.stopOnce.Do(func() {
		close(s.cleanupStop)
		s.jobCancel()
		// OSS-387: release every controller-owned stream session's bounded
		// context and storage handle. Idempotent under the stopOnce guard.
		s.StopStreams()
	})
	s.jobWaitDone.Do(func() { s.jobWait.Wait() })
}

// ListFiles lists files in a directory
func (s *FileService) ListFiles(ctx context.Context, req *connect.Request[v1.ListFilesRequest]) (*connect.Response[v1.ListFilesResponse], error) {
	msg := req.Msg

	// Get server
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	// Get path parameter
	path := msg.Path
	if path == "" {
		path = "."
	}

	root, acc, err := s.openReadOnlyStorage(ctx, server)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	fullPath := filepath.Join(root, path)
	if !files.WithinReal(root, fullPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	var files []*v1.FileInfo
	if msg.Tree {
		files, err = s.listDirectoryTreeAcc(acc, path, 0, 10)
	} else {
		files, err = s.listDirectoryAcc(acc, path)
	}

	if err != nil {
		s.log.Error("Failed to list files: %v", err)
		if ctx.Err() != nil {
			return nil, storageError(ctx.Err())
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to list files"))
	}

	return connect.NewResponse(&v1.ListFilesResponse{
		Files: files,
	}), nil
}

// openMappedStorage resolves the owning node's data root and opens an accessor
// there. The controller copy of server.DataPath is not consulted. A remote
// node without reachable storage is refused before any path check. Write
// pipelines may create the server directory on shared or local storage; they
// never mkdir a transport-only node onto the controller.
func (s *FileService) openMappedStorage(ctx context.Context, server *storage.Server, write bool) (string, nodestorage.Accessor, error) {
	return s.openStorage(ctx, server, write, false)
}

// Read-only requests can end their worker with the RPC context. Mutating and
// background operations retain their existing lifetime until they have an
// independently owned cancellation and rollback policy.
func (s *FileService) openReadOnlyStorage(ctx context.Context, server *storage.Server) (string, nodestorage.Accessor, error) {
	return s.openStorage(ctx, server, false, true)
}

// resolveAccessor is the single seam that opens node-owned storage for this
// service instance. A nil receiver is valid for local/shared nodes; remote
// transport-only nodes fail closed with ErrUnavailable. No process-global
// transport exists.
func (s *FileService) resolveAccessor(ctx context.Context, info nodestorage.NodeInfo, server *storage.Server) (nodestorage.Accessor, error) {
	return s.storageResolver.ForNode(ctx, info, server.DataPath)
}

// openStorage resolves the owning node's root before any path check, so a
// controller copy of the data path cannot reject or stand in for the world.
func (s *FileService) openStorage(ctx context.Context, server *storage.Server, write, cancelWithRequest bool) (string, nodestorage.Accessor, error) {
	if write {
		if _, err := dataRootFor(ctx, s.store, server, true, s.storageResolver); err != nil {
			return "", nil, err
		}
	}
	info, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return "", nil, err
	}
	opCtx := ctx
	if !cancelWithRequest {
		// Mutating/background work outlives the request; its worker and
		// temporary files are owned by this service, not by the client.
		opCtx = s.jobCtx
		if opCtx == nil {
			opCtx = context.WithoutCancel(ctx)
		}
	}
	acc, err := s.resolveAccessor(opCtx, info, server)
	if err != nil {
		return "", nil, err
	}
	return acc.Root(), acc, nil
}

// storageError maps accessor refusals onto connect errors: a remote node
// without an adapter is unavailable, a bad path is an invalid request.
func storageError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	case nodestorage.IsUnavailable(err):
		return connect.NewError(connect.CodeUnavailable, err)
	case nodestorage.IsEscape(err):
		return connect.NewError(connect.CodeInvalidArgument, err)
	default:
		return connect.NewError(connect.CodeInternal, err)
	}
}

// GetFile gets a file's content
func (s *FileService) GetFile(ctx context.Context, req *connect.Request[v1.GetFileRequest]) (*connect.Response[v1.GetFileResponse], error) {
	msg := req.Msg

	// Get server
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	// Resolve the owning node's root before any path check, so a controller
	// copy of the data path cannot reject or stand in for the world.
	root, acc, err := s.openReadOnlyStorage(ctx, server)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()
	fullPath := filepath.Join(root, msg.Path)
	if !files.WithinReal(root, fullPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}
	info, err := acc.Stat(msg.Path)
	if err != nil {
		if ctx.Err() != nil {
			return nil, storageError(ctx.Err())
		}
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("file not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access file"))
	}

	// Don't serve directories
	if info.IsDir() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path is a directory"))
	}

	// Read file content
	if info.Size() > storageworker.SmallFileBytes {
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("file exceeds 8 MiB editor limit; download it instead"))
	}
	content, err := acc.ReadFile(msg.Path)
	if err != nil {
		if ctx.Err() != nil {
			return nil, storageError(ctx.Err())
		}
		s.log.Error("Failed to read file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to read file"))
	}

	// Detect MIME type
	mimeType := http.DetectContentType(content)

	return connect.NewResponse(&v1.GetFileResponse{
		Content:  content,
		MimeType: mimeType,
	}), nil
}

// beginDataWrite admits a direct or staged panel write to the server data path.
// While it is held a stopped archive export cannot claim consistency; when an
// export or staged publication already owns the path the write is refused
// instead of racing it.
func beginDataWrite(serverID string) (func(), error) {
	write, err := module.TryBeginServerDataWrite(serverID)
	if err == nil {
		return write.Release, nil
	}
	switch {
	case errors.Is(err, module.ErrModuleArchiveExport):
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("a server archive export is in progress; retry after it finishes"))
	case errors.Is(err, module.ErrStagedPublication):
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("a staged update is applying to this server; retry after it finishes"))
	default:
		return nil, connect.NewError(connect.CodeAborted, err)
	}
}

// beginServerDataWrite admits a direct panel write to the server data path.
// While it is held a stopped archive export cannot claim consistency; when an
// export already owns the path the write is refused instead of racing it.
func (s *FileService) beginServerDataWrite(serverID string) (func(), error) {
	return beginDataWrite(serverID)
}

// SaveUploadedFile saves a file from a completed chunked upload session
func (s *FileService) SaveUploadedFile(ctx context.Context, req *connect.Request[v1.SaveUploadedFileRequest]) (*connect.Response[v1.SaveUploadedFileResponse], error) {
	msg := req.Msg

	// Validate upload session
	if msg.UploadSessionId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("upload_session_id is required"))
	}

	// Get server
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	defer releaseWrite()

	// Get temp file path and original filename from upload manager. The
	// session owner must match the caller: a session ID is not a capability.
	ownerID := uploadOwnerID(ctx)
	tempPath, originalFilename, err := s.uploadManager.GetTempPathFor(msg.UploadSessionId, ownerID)
	if err != nil {
		if denied := ownerMismatchError(err); denied != nil {
			return nil, denied
		}
		s.log.Error("Failed to get upload session: %v", err)
		return nil, connect.NewError(connect.CodeNotFound, errors.New("upload session not found or not completed"))
	}

	// Determine target filename
	targetFilename := msg.Filename
	if targetFilename == "" {
		targetFilename = originalFilename
	}

	// Validate filename doesn't contain path separators
	if strings.Contains(targetFilename, "/") || strings.Contains(targetFilename, "\\") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("filename cannot contain path separators"))
	}

	// Get target path
	targetPath := msg.DestinationPath
	if targetPath == "" {
		targetPath = "."
	}

	root, acc, err := s.openMappedStorage(ctx, server, true)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	fullPath := filepath.Join(root, targetPath)
	if !files.WithinReal(root, fullPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	if err := acc.MkdirAll(targetPath); err != nil {
		s.log.Error("Failed to create directory: %v", err)
		return nil, storageError(err)
	}

	source, err := os.Open(tempPath)
	if err != nil {
		s.log.Error("Failed to read upload temp file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to read uploaded file"))
	}
	defer func() { _ = source.Close() }()

	destRel := filepath.Join(targetPath, targetFilename)
	if _, err := nodestorage.WriteFrom(ctx, acc, destRel, source, storageworker.MaxStreamBytes); err != nil {
		if nodestorage.IsSymlink(err) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		s.log.Error("Failed to save file: %v", err)
		return nil, storageError(err)
	}
	// Release the reader before session cleanup deletes its source on Windows.
	_ = source.Close()
	_ = os.Remove(tempPath)

	destFilePath := filepath.Join(root, destRel)
	s.adoptServerOwnership(root, destFilePath, false)

	// Cleanup the upload session
	_ = s.uploadManager.CleanupSessionFor(msg.UploadSessionId, ownerID)

	return connect.NewResponse(&v1.SaveUploadedFileResponse{
		Message: "File uploaded successfully",
		Path:    filepath.Join(targetPath, targetFilename),
	}), nil
}

// UpdateFile updates a file's content
func (s *FileService) UpdateFile(ctx context.Context, req *connect.Request[v1.UpdateFileRequest]) (*connect.Response[v1.UpdateFileResponse], error) {
	msg := req.Msg
	if int64(len(msg.Content)) > storageworker.SmallFileBytes {
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("file exceeds 8 MiB editor limit; use file upload instead"))
	}

	// Get server
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	defer releaseWrite()

	write := !msg.GetStage()
	root, acc, err := s.openMappedStorage(ctx, server, write)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	fullPath := filepath.Join(root, msg.Path)
	if !files.WithinReal(root, fullPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	if msg.GetStage() {
		if _, err := stageContentBytes(ctx, s.store, server, s.storageResolver, storage.StagedKindFile, storage.StagedActionReplace, msg.Path, msg.Path, msg.Content); err != nil {
			return nil, stageContentError(err)
		}
		return connect.NewResponse(&v1.UpdateFileResponse{
			Message: "File staged. The live file was not changed.",
			Path:    msg.Path,
			Staged:  true,
		}), nil
	}

	if err := acc.WriteFile(msg.Path, msg.Content); err != nil {
		if nodestorage.IsSymlink(err) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		s.log.Error("Failed to write file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to update file"))
	}
	// A brand-new file would otherwise land root-owned and be unwritable by
	// the game; an overwritten one keeps its owner, so this is a no-op there.
	s.adoptServerOwnership(root, fullPath, false)

	return connect.NewResponse(&v1.UpdateFileResponse{
		Message: "File updated successfully",
		Path:    msg.Path,
	}), nil
}

// DeleteFile deletes a file or multiple files (bulk)
func (s *FileService) DeleteFile(ctx context.Context, req *connect.Request[v1.DeleteFileRequest]) (*connect.Response[v1.DeleteFileResponse], error) {
	msg := req.Msg

	// Get server
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	// Build list of paths to delete: prefer bulk paths, fall back to single path
	paths := msg.Paths
	if len(paths) == 0 && msg.Path != "" {
		paths = []string{msg.Path}
	}
	if len(paths) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no paths specified"))
	}

	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	defer releaseWrite()

	root, acc, err := s.openMappedStorage(ctx, server, false)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()
	for _, p := range paths {
		fullPath := filepath.Join(root, p)
		if !files.WithinReal(root, fullPath) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid path: %s", p))
		}
		if filepath.Clean(fullPath) == filepath.Clean(root) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("cannot delete server root directory"))
		}
	}

	if msg.GetStage() {
		for _, p := range paths {
			if _, err := stageContentBytes(ctx, s.store, server, s.storageResolver, storage.StagedKindFile, storage.StagedActionDelete, p, p, nil); err != nil {
				return nil, stageContentError(err)
			}
		}
		return connect.NewResponse(&v1.DeleteFileResponse{}), nil
	}

	for _, p := range paths {
		info, err := acc.Stat(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue // Skip already-deleted files in bulk
			}
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to access %s", p))
		}

		if info.IsDir() {
			err = acc.RemoveAll(p)
		} else {
			err = acc.Remove(p)
		}
		if err != nil {
			s.log.Error("Failed to delete %s: %v", p, err)
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to delete %s", p))
		}
	}

	return connect.NewResponse(&v1.DeleteFileResponse{}), nil
}

// RenameFile renames a file
func (s *FileService) RenameFile(ctx context.Context, req *connect.Request[v1.RenameFileRequest]) (*connect.Response[v1.RenameFileResponse], error) {
	msg := req.Msg

	// Validate new name
	if msg.NewName == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("new name cannot be empty"))
	}

	// Ensure new name doesn't contain path separators
	if strings.Contains(msg.NewName, "/") || strings.Contains(msg.NewName, "\\") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name cannot contain path separators"))
	}

	// Get server
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	defer releaseWrite()

	root, acc, err := s.openMappedStorage(ctx, server, false)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	oldFullPath := filepath.Join(root, msg.Path)
	if !files.WithinReal(root, oldFullPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	// Build new path
	dir := filepath.Dir(msg.Path)
	newPath := filepath.Join(dir, msg.NewName)
	newFullPath := filepath.Join(root, newPath)
	if !files.WithinReal(root, newFullPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid new path"))
	}

	// Check if source exists
	if _, err := acc.Stat(msg.Path); err != nil {
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("file not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access file"))
	}

	// Check if destination already exists
	if _, err := acc.Stat(newPath); err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("a file or folder with that name already exists"))
	}

	// Rename through the node-aware accessor (confined; refuses symlink targets)
	if err := acc.Rename(msg.Path, newPath); err != nil {
		if nodestorage.IsSymlink(err) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		s.log.Error("Failed to rename file: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to rename file"))
	}

	return connect.NewResponse(&v1.RenameFileResponse{
		Message: "File renamed successfully",
		NewPath: newPath,
	}), nil
}

// adoptServerOwnership hands the given paths to the same owner as the server's
// data root, so a file the panel wrote as root stays writable by the game
// container. The panel and the game share the bind mount but not the uid, and a
// root-owned server.properties makes the game fail to start. Best-effort:
// ownership is a portability detail, never a reason to fail a successful write.
func (s *FileService) adoptServerOwnership(root, target string, recursive bool) {
	if err := files.AdoptOwnership(root, target, recursive); err != nil {
		s.log.Warn("Could not give %s to the data directory owner: %v", target, err)
	}
}

// ExtractArchive extracts an archive
func (s *FileService) ExtractArchive(ctx context.Context, req *connect.Request[v1.ExtractArchiveRequest]) (*connect.Response[v1.ExtractArchiveResponse], error) {
	msg := req.Msg

	// Get server
	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	info, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return nil, storageError(err)
	}
	if nodestorage.RequiresRemoteTransport(info) {
		return s.extractArchiveViaAccessor(ctx, server, msg)
	}

	if err := refuseLocalPathPipeline(ctx, s.store, server); err != nil {
		return nil, storageError(err)
	}

	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	writeTransferred := false
	defer func() {
		if !writeTransferred {
			releaseWrite()
		}
	}()

	root, err := dataRootFor(ctx, s.store, server, true, s.storageResolver)
	if err != nil {
		return nil, storageError(err)
	}

	// Clean and validate archive path
	fullArchivePath := filepath.Join(root, msg.Path)
	if !files.WithinReal(root, fullArchivePath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid archive path"))
	}

	// Check if archive exists
	archiveInfo, err := os.Stat(fullArchivePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("archive not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access archive"))
	}

	// Ensure it's not a directory
	if archiveInfo.IsDir() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path is a directory, not an archive"))
	}

	// Determine extraction destination (same directory as archive, folder named after archive without extension)
	archiveDir := filepath.Dir(fullArchivePath)
	archiveName := filepath.Base(msg.Path)

	// Remove extension(s) to create folder name
	folderName := strings.TrimSuffix(archiveName, filepath.Ext(archiveName))
	// Handle double extensions like .tar.gz
	if strings.HasSuffix(strings.ToLower(folderName), ".tar") {
		folderName = strings.TrimSuffix(folderName, ".tar")
	}

	destPath := filepath.Join(archiveDir, folderName)
	if !files.WithinReal(root, destPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid destination path"))
	}

	// Start async extraction. Status reads fail closed unless this caller
	// is the same user (MINE-186).
	opID := uuid.New().String()
	userID := ""
	if user := auth.GetUserFromContext(ctx); user != nil {
		userID = user.ID
	}
	op := &extractionOp{State: "extracting", ServerID: server.ID, UserID: userID}
	s.extractions.Store(opID, op)

	detachedCtx, release := s.beginDetached()
	writeTransferred = true
	go func() {
		defer release()
		defer releaseWrite()
		_, err := files.ExtractArchive(detachedCtx, fullArchivePath, destPath, &op.FilesExtracted)
		if err != nil {
			op.fail(err.Error())
			s.log.Error("Extraction %s failed: %v", opID, err)
			return
		}
		// The extracted tree must belong to whoever runs the game, otherwise
		// the container cannot rewrite server.properties or save worlds.
		s.adoptServerOwnership(root, destPath, true)
		op.complete()
		s.log.Info("Extraction %s completed: %d files", opID, op.FilesExtracted.Load())
	}()

	return connect.NewResponse(&v1.ExtractArchiveResponse{
		OperationId: opID,
	}), nil
}

// extractArchiveViaAccessor streams a zip through nodestorage.ForNode. It
// never calls dataRootFor or os.MkdirAll, so a transport-only node cannot
// grow a controller-local tree (ADR 0005).
func (s *FileService) extractArchiveViaAccessor(ctx context.Context, server *storage.Server, msg *v1.ExtractArchiveRequest) (*connect.Response[v1.ExtractArchiveResponse], error) {
	info, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return nil, storageError(err)
	}
	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	writeTransferred := false
	defer func() {
		if !writeTransferred {
			releaseWrite()
		}
	}()
	// The accessor is handed to a detached job: open it with the service-owned
	// context so a client disconnect cannot kill the worker mid-extraction.
	detachedCtx, release := s.beginDetached()
	acc, err := s.resolveAccessor(detachedCtx, info, server)
	if err != nil {
		release()
		return nil, storageError(err)
	}

	st, err := acc.Stat(msg.Path)
	if err != nil {
		_ = acc.Close()
		release()
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("archive not found"))
		}
		if nodestorage.IsEscape(err) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid archive path"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access archive"))
	}
	if st.IsDir() {
		_ = acc.Close()
		release()
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path is a directory, not an archive"))
	}

	destRel := nodestorage.DestRelFromArchive(msg.Path)
	opID := uuid.New().String()
	userID := ""
	if user := auth.GetUserFromContext(ctx); user != nil {
		userID = user.ID
	}
	op := &extractionOp{State: "extracting", ServerID: server.ID, UserID: userID}
	s.extractions.Store(opID, op)

	writeTransferred = true
	go func() {
		defer release()
		defer releaseWrite()
		defer func() { _ = acc.Close() }()
		_, err := nodestorage.ExtractZip(detachedCtx, acc, msg.Path, destRel, &op.FilesExtracted)
		if err != nil {
			op.fail(err.Error())
			s.log.Error("Extraction %s failed: %v", opID, err)
			return
		}
		op.complete()
		s.log.Info("Extraction %s completed: %d files", opID, op.FilesExtracted.Load())
	}()

	return connect.NewResponse(&v1.ExtractArchiveResponse{
		OperationId: opID,
	}), nil
}

// Get progress of extraction
func (s *FileService) GetExtractionStatus(ctx context.Context, req *connect.Request[v1.GetExtractionStatusRequest]) (*connect.Response[v1.GetExtractionStatusResponse], error) {
	val, ok := s.extractions.Load(req.Msg.OperationId)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("extraction operation not found"))
	}
	op := val.(*extractionOp)
	user := auth.GetUserFromContext(ctx)
	if user == nil || op.UserID == "" || op.ServerID == "" || user.ID != op.UserID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("extraction status denied"))
	}
	state, errMsg, _ := op.snapshot()

	return connect.NewResponse(&v1.GetExtractionStatusResponse{
		State:          state,
		FilesExtracted: op.FilesExtracted.Load(),
		Error:          errMsg,
	}), nil
}

// maxRemoteDownloadBytes bounds a remote-archive download.
//
// It MUST stay in step with the chunked-upload limit (max_upload_size in
// pkg/upload); if that limit is ever exported or the two need to diverge,
// change both together. A remote archive is attacker-controllable content, so
// without a byte ceiling a hostile or misbehaving origin can fill the host
// disk. The previous bound was a 15 minute timeout, which limits time but not
// bytes, and ContentLength may be absent or simply wrong.
const maxRemoteDownloadBytes = 1024 * 1024 * 1024 // 1 GiB

// saveRemoteArchiveAtomically stages a verified download beside its destination
// and publishes it only after the entire copy succeeds. A failed copy aborts
// the staging file, so a pre-existing target is never truncated. The size cap
// is the authoritative byte count from the download stream, not a remote header.
func saveRemoteArchiveAtomically(destPath string, src io.Reader, downloaded int64) error {
	writer, err := files.NewAtomicWriter(destPath, downloaded)
	if err != nil {
		return fmt.Errorf("stage download: %w", err)
	}
	if _, err := io.Copy(writer, src); err != nil {
		_ = writer.Abort()
		return fmt.Errorf("copy download: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("publish download: %w", err)
	}
	return nil
}

func remoteArchiveFilename(rawURL string) string {
	parsedURL, err := url.Parse(rawURL)
	if err == nil {
		if name := path.Base(parsedURL.Path); name != "" && name != "." && name != ".." &&
			!strings.HasSuffix(parsedURL.Path, "/") {
			return name
		}
	}
	return "downloaded_archive.zip"
}

// DownloadRemoteArchive downloads an archive from a remote URL (GitHub releases, S3, CDN) with progress, checksum validation, and optional auto-extraction
func (s *FileService) DownloadRemoteArchive(ctx context.Context, req *connect.Request[v1.DownloadRemoteArchiveRequest]) (*connect.Response[v1.DownloadRemoteArchiveResponse], error) {
	msg := req.Msg
	if msg.ServerId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	rawURL := strings.TrimSpace(msg.Url)
	if rawURL == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("url is required"))
	}

	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	// Archive egress is its own policy: private RFC1918 targets require the
	// explicit operator opt-in. No raw URL (which may embed credentials) is
	// logged or returned to the caller.
	redactedURL := utils.RedactURL(rawURL)
	archivePolicy := s.archiveEgressPolicy(server.NodeID)
	if _, err = utils.ValidateURLForEgress(rawURL, archivePolicy); err != nil {
		s.log.Warn("archive egress policy blocked URL %s: %v", redactedURL, err)
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("archive egress policy blocked URL %s", redactedURL))
	}

	info, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return nil, storageError(err)
	}
	if nodestorage.RequiresRemoteTransport(info) {
		return s.downloadRemoteArchiveViaAccessor(ctx, server, info, msg, rawURL)
	}

	if err := refuseLocalPathPipeline(ctx, s.store, server); err != nil {
		return nil, storageError(err)
	}

	// Admission must be held before the destination tree is allocated or
	// created. It moves to the detached download worker below.
	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	writeTransferred := false
	defer func() {
		if !writeTransferred {
			releaseWrite()
		}
	}()

	root, err := dataRootFor(ctx, s.store, server, true, s.storageResolver)
	if err != nil {
		return nil, storageError(err)
	}

	// Resolve destination path inside server root
	destPath := filepath.Join(root, msg.DestinationPath)
	if !files.WithinReal(root, destPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid destination path"))
	}
	if err := os.MkdirAll(destPath, 0755); err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("failed to create destination directory: %w", err))
	}

	taskID := uuid.New().String()
	op := &remoteDownloadOp{
		TaskID: taskID,
		Status: "downloading",
	}
	s.remoteDownloads.Store(taskID, op)

	// Run download in background with an owned context: the RPC may end while
	// the archive is still streaming.
	detachedCtx, release := s.beginDetached()
	writeTransferred = true
	go func() {
		defer op.markCompletedAt()
		defer release()
		defer releaseWrite()

		client := utils.NewSafeHTTPClientForEgress(15*time.Minute, archivePolicy)
		httpReq, err := http.NewRequestWithContext(detachedCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			op.fail(fmt.Sprintf("failed to create HTTP request: %v", err))
			return
		}
		httpReq.Header.Set("User-Agent", "CarbonPanel/2.x (Archive Downloader)")

		resp, err := client.Do(httpReq)
		if err != nil {
			op.fail(fmt.Sprintf("download request failed: %v", err))
			return
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			op.fail(fmt.Sprintf("remote server returned HTTP status %d", resp.StatusCode))
			return
		}

		totalSize := resp.ContentLength
		// Reject an over-large declared length up front, without reading the
		// body at all. ContentLength is attacker-supplied, so this is only an
		// optimisation; the streaming cap below is what actually enforces the
		// bound.
		if totalSize > maxRemoteDownloadBytes {
			op.fail(fmt.Sprintf("remote archive too large: declared %d bytes exceeds limit of %d",
				totalSize, int64(maxRemoteDownloadBytes)))
			return
		}
		if totalSize > 0 {
			op.TotalBytes.Store(totalSize)
		}

		tmpFile, err := os.CreateTemp("", "remote-archive-*.tmp")
		if err != nil {
			op.fail(fmt.Sprintf("failed to create temp file: %v", err))
			return
		}
		tmpPath := tmpFile.Name()
		defer func() { _ = os.Remove(tmpPath) }()
		defer func() { _ = tmpFile.Close() }()

		hasher := sha256.New()
		writer := io.MultiWriter(tmpFile, hasher)

		buf := make([]byte, 64*1024)
		var downloaded int64
		for {
			n, rErr := resp.Body.Read(buf)
			if n > 0 {
				// Enforce the ceiling while streaming. ContentLength cannot be
				// trusted: it may be absent (chunked encoding) or simply lie.
				if downloaded+int64(n) > maxRemoteDownloadBytes {
					op.fail(fmt.Sprintf("remote archive too large: exceeded limit of %d bytes",
						int64(maxRemoteDownloadBytes)))
					return
				}
				if _, wErr := writer.Write(buf[:n]); wErr != nil {
					op.fail(fmt.Sprintf("failed writing download stream: %v", wErr))
					return
				}
				downloaded += int64(n)
				op.BytesDownloaded.Store(downloaded)
				if totalSize > 0 {
					pct := int32((float64(downloaded) / float64(totalSize)) * 100)
					if pct > 100 {
						pct = 100
					}
					op.ProgressPercent.Store(pct)
				}
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				op.fail(fmt.Sprintf("error during download stream: %v", rErr))
				return
			}
		}

		// Verify SHA256 checksum if specified
		expectedSHA := strings.TrimSpace(msg.Sha256Checksum)
		if expectedSHA != "" {
			op.setStatus("verifying")
			actualSHA := hex.EncodeToString(hasher.Sum(nil))
			if !strings.EqualFold(actualSHA, expectedSHA) {
				op.fail(fmt.Sprintf("SHA256 checksum mismatch: expected %s, got %s", expectedSHA, actualSHA))
				return
			}
		}

		// Auto-extract if requested
		if msg.AutoExtract {
			op.setStatus("extracting")
			_, err := files.ExtractArchive(detachedCtx, tmpPath, destPath, nil)
			if err != nil {
				op.fail(fmt.Sprintf("failed to extract archive: %v", err))
				return
			}
		} else {
			// Infer filename from URL
			fileName := remoteArchiveFilename(rawURL)
			targetPath := filepath.Join(destPath, fileName)
			if !files.WithinReal(root, targetPath) {
				op.fail("downloaded filename resolves outside the server data directory")
				return
			}
			if _, err := tmpFile.Seek(0, 0); err != nil {
				op.fail(fmt.Sprintf("failed to rewind downloaded archive: %v", err))
				return
			}
			if err := saveRemoteArchiveAtomically(targetPath, tmpFile, downloaded); err != nil {
				// The staged writer aborts on a failed copy, so an existing
				// target is never left truncated by a partial download.
				op.fail(fmt.Sprintf("failed to save downloaded file: %v", err))
				return
			}
		}

		op.complete()
	}()

	return connect.NewResponse(&v1.DownloadRemoteArchiveResponse{
		TaskId:  taskID,
		Message: "Remote archive download initiated",
	}), nil
}

// downloadRemoteArchiveViaAccessor downloads to a controller temp file then
// writes or extracts through nodestorage.ForNode. It never calls dataRootFor
// or os.MkdirAll on the server tree (ADR 0005).
func (s *FileService) downloadRemoteArchiveViaAccessor(ctx context.Context, server *storage.Server, info nodestorage.NodeInfo, msg *v1.DownloadRemoteArchiveRequest, rawURL string) (*connect.Response[v1.DownloadRemoteArchiveResponse], error) {
	// Hold the same server-data admission as the local path, before opening the
	// accessor or creating the destination directory.
	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	writeTransferred := false
	defer func() {
		if !writeTransferred {
			releaseWrite()
		}
	}()
	// The accessor is handed to a detached download job: use the service-owned
	// context so request cancellation cannot strand a half-written archive.
	detachedCtx, release := s.beginDetached()
	handedOff := false
	defer func() {
		if !handedOff {
			release()
		}
	}()
	acc, err := s.resolveAccessor(detachedCtx, info, server)
	if err != nil {
		return nil, storageError(err)
	}

	destRel := strings.TrimSpace(msg.DestinationPath)
	if destRel == "" {
		destRel = "."
	}
	destRel = filepath.ToSlash(destRel)
	if filepath.IsAbs(destRel) || strings.HasPrefix(destRel, "/") || filepath.VolumeName(filepath.FromSlash(destRel)) != "" {
		_ = acc.Close()
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid destination path"))
	}
	destRel = path.Clean(destRel)
	if destRel == ".." || strings.HasPrefix(destRel, "../") {
		_ = acc.Close()
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid destination path"))
	}
	if err := acc.MkdirAll(destRel); err != nil {
		_ = acc.Close()
		return nil, storageError(err)
	}

	taskID := uuid.New().String()
	op := &remoteDownloadOp{
		TaskID: taskID,
		Status: "downloading",
	}
	s.remoteDownloads.Store(taskID, op)

	archivePolicy := s.archiveEgressPolicy(server.NodeID)
	handedOff = true
	writeTransferred = true
	go func() {
		defer op.markCompletedAt()
		defer release()
		defer releaseWrite()
		defer func() { _ = acc.Close() }()

		client := utils.NewSafeHTTPClientForEgress(15*time.Minute, archivePolicy)
		httpReq, err := http.NewRequestWithContext(detachedCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			op.fail(fmt.Sprintf("failed to create HTTP request: %v", err))
			return
		}
		httpReq.Header.Set("User-Agent", "CarbonPanel/2.x (Archive Downloader)")

		resp, err := client.Do(httpReq)
		if err != nil {
			op.fail(fmt.Sprintf("download request failed: %v", err))
			return
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			op.fail(fmt.Sprintf("remote server returned HTTP status %d", resp.StatusCode))
			return
		}

		totalSize := resp.ContentLength
		if totalSize > maxRemoteDownloadBytes {
			op.fail(fmt.Sprintf("remote archive too large: declared %d bytes exceeds limit of %d",
				totalSize, int64(maxRemoteDownloadBytes)))
			return
		}
		if totalSize > 0 {
			op.TotalBytes.Store(totalSize)
		}

		tmpFile, err := os.CreateTemp("", "remote-archive-*.tmp")
		if err != nil {
			op.fail(fmt.Sprintf("failed to create temp file: %v", err))
			return
		}
		tmpPath := tmpFile.Name()
		defer func() { _ = os.Remove(tmpPath) }()
		defer func() { _ = tmpFile.Close() }()

		hasher := sha256.New()
		writer := io.MultiWriter(tmpFile, hasher)

		buf := make([]byte, 64*1024)
		var downloaded int64
		for {
			n, rErr := resp.Body.Read(buf)
			if n > 0 {
				if downloaded+int64(n) > maxRemoteDownloadBytes {
					op.fail(fmt.Sprintf("remote archive too large: exceeded limit of %d bytes",
						int64(maxRemoteDownloadBytes)))
					return
				}
				if _, wErr := writer.Write(buf[:n]); wErr != nil {
					op.fail(fmt.Sprintf("failed writing download stream: %v", wErr))
					return
				}
				downloaded += int64(n)
				op.BytesDownloaded.Store(downloaded)
				if totalSize > 0 {
					pct := int32((float64(downloaded) / float64(totalSize)) * 100)
					if pct > 100 {
						pct = 100
					}
					op.ProgressPercent.Store(pct)
				}
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				op.fail(fmt.Sprintf("error during download stream: %v", rErr))
				return
			}
		}

		expectedSHA := strings.TrimSpace(msg.Sha256Checksum)
		if expectedSHA != "" {
			op.setStatus("verifying")
			actualSHA := hex.EncodeToString(hasher.Sum(nil))
			if !strings.EqualFold(actualSHA, expectedSHA) {
				op.fail(fmt.Sprintf("SHA256 checksum mismatch: expected %s, got %s", expectedSHA, actualSHA))
				return
			}
		}

		if _, err := tmpFile.Seek(0, 0); err != nil {
			op.fail(fmt.Sprintf("failed to rewind downloaded archive: %v", err))
			return
		}
		if msg.AutoExtract {
			op.setStatus("extracting")
			if _, err := nodestorage.ExtractZipReader(detachedCtx, acc, tmpFile, downloaded, destRel, nil); err != nil {
				op.fail(fmt.Sprintf("failed to extract archive: %v", err))
				return
			}
		} else {
			fileName := remoteArchiveFilename(rawURL)
			targetRel := fileName
			if destRel != "." && destRel != "" {
				targetRel = path.Join(destRel, fileName)
			}
			if _, err := nodestorage.WriteFrom(context.Background(), acc, targetRel, tmpFile, maxRemoteDownloadBytes); err != nil {
				op.fail(fmt.Sprintf("failed to save file to destination: %v", err))
				return
			}
		}

		op.complete()
	}()

	return connect.NewResponse(&v1.DownloadRemoteArchiveResponse{
		TaskId:  taskID,
		Message: "Remote archive download initiated",
	}), nil
}

// GetRemoteArchiveProgress returns current status and bytes progress of a remote download
func (s *FileService) GetRemoteArchiveProgress(ctx context.Context, req *connect.Request[v1.GetRemoteArchiveProgressRequest]) (*connect.Response[v1.GetRemoteArchiveProgressResponse], error) {
	val, ok := s.remoteDownloads.Load(req.Msg.TaskId)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("remote download task not found"))
	}
	op := val.(*remoteDownloadOp)
	status, errMsg := op.snapshot()

	return connect.NewResponse(&v1.GetRemoteArchiveProgressResponse{
		TaskId:          op.TaskID,
		Status:          status,
		BytesDownloaded: op.BytesDownloaded.Load(),
		TotalBytes:      op.TotalBytes.Load(),
		ProgressPercent: op.ProgressPercent.Load(),
		Error:           errMsg,
	}), nil
}

// Rm finished extraction ops after 1 hour.
func (s *FileService) cleanupExtractions() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-s.cleanupStop:
			return
		case <-ticker.C:
			cutoff := time.Now().Add(-1 * time.Hour)
			s.extractions.Range(func(key, value any) bool {
				op := value.(*extractionOp)
				_, _, completedAt := op.snapshot()
				if !completedAt.IsZero() && completedAt.Before(cutoff) {
					s.extractions.Delete(key)
				}
				return true
			})
		}
	}
}

// CreateFolder creates a new directory
func (s *FileService) CreateFolder(ctx context.Context, req *connect.Request[v1.CreateFolderRequest]) (*connect.Response[v1.CreateFolderResponse], error) {
	msg := req.Msg

	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	defer releaseWrite()

	root, acc, err := s.openMappedStorage(ctx, server, true)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	fullPath := filepath.Join(root, msg.Path)
	if !files.WithinReal(root, fullPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	if err := acc.MkdirAll(msg.Path); err != nil {
		s.log.Error("Failed to create folder: %v", err)
		return nil, storageError(err)
	}

	return connect.NewResponse(&v1.CreateFolderResponse{
		Message: "Folder created successfully",
	}), nil
}

// MoveFile moves a file or directory to a new location
func (s *FileService) MoveFile(ctx context.Context, req *connect.Request[v1.MoveFileRequest]) (*connect.Response[v1.MoveFileResponse], error) {
	msg := req.Msg

	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	defer releaseWrite()

	root, acc, err := s.openMappedStorage(ctx, server, true)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	srcFull := filepath.Join(root, msg.SourcePath)
	dstFull := filepath.Join(root, msg.DestinationPath)

	if !files.WithinReal(root, srcFull) || !files.WithinReal(root, dstFull) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	srcInfo, err := acc.Stat(msg.SourcePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("source not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access source"))
	}

	if parent := filepath.Dir(msg.DestinationPath); parent != "" && parent != "." {
		if err := acc.MkdirAll(parent); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to create destination directory"))
		}
	}

	if err := acc.Rename(msg.SourcePath, msg.DestinationPath); err != nil {
		if copyErr := copyViaAccessor(acc, msg.SourcePath, msg.DestinationPath, srcInfo.IsDir()); copyErr != nil {
			s.log.Error("Failed to copy for move: %v", copyErr)
			if srcInfo.IsDir() {
				return nil, connect.NewError(connect.CodeInternal, errors.New("failed to move directory"))
			}
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to move file"))
		}
		if srcInfo.IsDir() {
			_ = acc.RemoveAll(msg.SourcePath)
		} else {
			_ = acc.Remove(msg.SourcePath)
		}
	}

	return connect.NewResponse(&v1.MoveFileResponse{
		Message: "File moved successfully",
	}), nil
}

// CopyFile copies a file or directory
func (s *FileService) CopyFile(ctx context.Context, req *connect.Request[v1.CopyFileRequest]) (*connect.Response[v1.CopyFileResponse], error) {
	msg := req.Msg

	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	defer releaseWrite()

	root, acc, err := s.openMappedStorage(ctx, server, true)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	srcRel := msg.SourcePath
	dstRel := msg.DestinationPath
	srcFull := filepath.Join(root, srcRel)
	dstFull := filepath.Join(root, dstRel)

	if !files.WithinReal(root, srcFull) || !files.WithinReal(root, dstFull) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	srcInfo, err := acc.Stat(srcRel)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("source not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access source"))
	}

	if srcRel == dstRel {
		dstRel = uniqueCopyRel(acc, dstRel, srcInfo.IsDir())
		dstFull = filepath.Join(root, dstRel)
		if !files.WithinReal(root, dstFull) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
		}
	}

	if parent := filepath.Dir(dstRel); parent != "" && parent != "." {
		if err := acc.MkdirAll(parent); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to create destination directory"))
		}
	}

	if err := copyViaAccessor(acc, srcRel, dstRel, srcInfo.IsDir()); err != nil {
		s.log.Error("Failed to copy: %v", err)
		if srcInfo.IsDir() {
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to copy directory"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to copy file"))
	}

	return connect.NewResponse(&v1.CopyFileResponse{
		Message: "File copied successfully",
	}), nil
}

// CreateArchive creates a zip archive from selected paths
func (s *FileService) CreateArchive(ctx context.Context, req *connect.Request[v1.CreateArchiveRequest]) (*connect.Response[v1.CreateArchiveResponse], error) {
	msg := req.Msg

	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	if len(msg.Paths) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no paths specified"))
	}

	releaseWrite, err := s.beginServerDataWrite(server.ID)
	if err != nil {
		return nil, err
	}
	defer releaseWrite()

	info, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return nil, storageError(err)
	}
	if nodestorage.RequiresRemoteTransport(info) {
		return s.createArchiveViaAccessor(ctx, server, info, msg)
	}

	if err := refuseLocalPathPipeline(ctx, s.store, server); err != nil {
		return nil, storageError(err)
	}

	root, err := dataRootFor(ctx, s.store, server, true, s.storageResolver)
	if err != nil {
		return nil, storageError(err)
	}

	// Validate all paths
	for _, p := range msg.Paths {
		fullPath := filepath.Join(root, p)
		if !files.WithinReal(root, fullPath) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid path: %s", p))
		}
	}

	// Determine archive name and destination
	archiveName := msg.ArchiveName
	if archiveName == "" {
		archiveName = fmt.Sprintf("archive_%s.zip", time.Now().Format("20060102_150405"))
	}
	if !strings.HasSuffix(archiveName, ".zip") {
		archiveName += ".zip"
	}

	destDir := msg.DestinationPath
	if destDir == "" {
		destDir = "."
	}
	destFull := filepath.Join(root, destDir, archiveName)
	if !files.WithinReal(root, destFull) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid destination path"))
	}

	count, err := files.CreateZipArchive(msg.Paths, root, destFull, true)
	if err != nil {
		s.log.Error("Failed to create archive: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to create archive"))
	}

	archivePath, _ := filepath.Rel(root, destFull)
	return connect.NewResponse(&v1.CreateArchiveResponse{
		Message:       "Archive created successfully",
		ArchivePath:   archivePath,
		FilesArchived: int32(count),
	}), nil
}

// createArchiveViaAccessor writes a zip through nodestorage.ForNode. It never
// calls dataRootFor or os.MkdirAll, so a transport-only node cannot grow a
// controller-local tree (ADR 0005).
func (s *FileService) createArchiveViaAccessor(ctx context.Context, server *storage.Server, info nodestorage.NodeInfo, msg *v1.CreateArchiveRequest) (*connect.Response[v1.CreateArchiveResponse], error) {
	acc, err := s.resolveAccessor(ctx, info, server)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	archiveName := msg.ArchiveName
	if archiveName == "" {
		archiveName = fmt.Sprintf("archive_%s.zip", time.Now().Format("20060102_150405"))
	}
	if !strings.HasSuffix(archiveName, ".zip") {
		archiveName += ".zip"
	}
	destRel := archiveName
	if destDir := strings.TrimSpace(msg.DestinationPath); destDir != "" && destDir != "." {
		destRel = path.Join(filepath.ToSlash(destDir), archiveName)
	}

	count, err := nodestorage.CreateZip(ctx, acc, msg.Paths, destRel, true)
	if err != nil {
		s.log.Error("Failed to create archive: %v", err)
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("path not found"))
		}
		return nil, storageError(err)
	}
	return connect.NewResponse(&v1.CreateArchiveResponse{
		Message:       "Archive created successfully",
		ArchivePath:   destRel,
		FilesArchived: int32(count),
	}), nil
}

// DownloadArchive creates a zip on disk and returns a download session.
// The actual bytes are served via GET /api/v1/download/{session_id}.
func (s *FileService) DownloadArchive(ctx context.Context, req *connect.Request[v1.DownloadArchiveRequest]) (*connect.Response[v1.DownloadArchiveResponse], error) {
	msg := req.Msg

	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	if len(msg.Paths) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no paths specified"))
	}

	info, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return nil, storageError(err)
	}
	if nodestorage.RequiresRemoteTransport(info) {
		return s.downloadArchiveViaAccessor(ctx, server, info, msg)
	}

	if err := refuseLocalPathPipeline(ctx, s.store, server); err != nil {
		return nil, storageError(err)
	}

	root, err := dataRootFor(ctx, s.store, server, false, s.storageResolver)
	if err != nil {
		return nil, storageError(err)
	}

	for _, p := range msg.Paths {
		fullPath := filepath.Join(root, p)
		if !files.WithinReal(root, fullPath) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid path: %s", p))
		}
	}

	filename := "download.zip"
	if len(msg.Paths) == 1 {
		base := filepath.Base(msg.Paths[0])
		filename = strings.TrimSuffix(base, filepath.Ext(base)) + ".zip"
	}

	// Create zip on disk in temp directory
	tempPath := filepath.Join(s.downloadManager.TempDir(), fmt.Sprintf("download-%s.zip", time.Now().Format("20060102-150405.000")))
	_, err = files.CreateZipArchive(msg.Paths, root, tempPath, true)
	if err != nil {
		s.log.Error("Failed to create download archive: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to create archive"))
	}

	// Stat to get final size
	zipInfo, err := os.Stat(tempPath)
	if err != nil {
		_ = os.Remove(tempPath)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to stat archive"))
	}

	// Register download session (temp zip â€” delete after expiry). Bound to
	// the owning server and creating user so the stream handler can authorize
	// per-server rather than globally.
	user := auth.GetUserFromContext(ctx)
	creatorID := ""
	if user != nil {
		creatorID = user.ID
	}
	session := s.downloadManager.InitSessionFor(tempPath, filename, zipInfo.Size(), true, msg.ServerId, creatorID)

	return connect.NewResponse(&v1.DownloadArchiveResponse{
		SessionId: session.ID,
		Filename:  filename,
		TotalSize: zipInfo.Size(),
	}), nil
}

// downloadArchiveViaAccessor zips through nodestorage.ForNode into the
// controller download temp directory. The node world is never mirrored onto
// a controller-local data tree (ADR 0005).
func (s *FileService) downloadArchiveViaAccessor(ctx context.Context, server *storage.Server, info nodestorage.NodeInfo, msg *v1.DownloadArchiveRequest) (*connect.Response[v1.DownloadArchiveResponse], error) {
	if s.downloadManager == nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("download manager is not configured"))
	}
	acc, err := s.resolveAccessor(ctx, info, server)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	filename := "download.zip"
	if len(msg.Paths) == 1 {
		base := filepath.Base(msg.Paths[0])
		filename = strings.TrimSuffix(base, filepath.Ext(base)) + ".zip"
	}
	tempPath := filepath.Join(s.downloadManager.TempDir(), fmt.Sprintf("download-%s.zip", time.Now().Format("20060102-150405.000")))
	f, err := os.Create(tempPath)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to create archive"))
	}
	_, err = nodestorage.WriteZip(ctx, acc, msg.Paths, f, true)
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(tempPath)
		s.log.Error("Failed to create download archive: %v", err)
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("path not found"))
		}
		return nil, storageError(err)
	}
	if closeErr != nil {
		_ = os.Remove(tempPath)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to create archive"))
	}
	zipInfo, err := os.Stat(tempPath)
	if err != nil {
		_ = os.Remove(tempPath)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to stat archive"))
	}
	user := auth.GetUserFromContext(ctx)
	creatorID := ""
	if user != nil {
		creatorID = user.ID
	}
	session := s.downloadManager.InitSessionFor(tempPath, filename, zipInfo.Size(), true, msg.ServerId, creatorID)
	return connect.NewResponse(&v1.DownloadArchiveResponse{
		SessionId: session.ID,
		Filename:  filename,
		TotalSize: zipInfo.Size(),
	}), nil
}

// ExportWorld zips the server's data directory into a download session.
// The container, the world directory, and the panel row stay in place.
func (s *FileService) ExportWorld(ctx context.Context, req *connect.Request[v1.ExportWorldRequest]) (*connect.Response[v1.ExportWorldResponse], error) {
	if s.downloadManager == nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("download manager is not configured"))
	}
	server, err := s.store.GetServer(ctx, req.Msg.GetServerId())
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}
	if strings.TrimSpace(server.DataPath) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server data path is empty"))
	}
	info, err := storageNodeInfo(ctx, s.store, server.NodeID)
	if err != nil {
		return nil, storageError(err)
	}
	if nodestorage.RequiresRemoteTransport(info) {
		return s.exportWorldViaAccessor(ctx, req, server, info)
	}
	root, err := nodestorage.MapDataPath(info, server.DataPath)
	if err != nil {
		return nil, storageError(err)
	}
	if unsafeWorldExport(root) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("refusing to export unsafe server data path %q", root))
	}
	if !info.IsLocal {
		shared := info.ControllerStorageRoot
		if shared == "" {
			shared = info.StorageRoot
		}
		if shared != "" && filepath.Clean(root) == filepath.Clean(shared) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("refusing to export storage root %q", root))
		}
	}
	if _, err := os.Stat(root); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("world directory is not available: %w", err))
	}

	filename := worldExportFilename(server)
	tempPath := filepath.Join(s.downloadManager.TempDir(), fmt.Sprintf("world-%s.zip", time.Now().Format("20060102-150405.000")))
	if files.WithinReal(root, tempPath) {
		return nil, connect.NewError(connect.CodeInternal, errors.New("refusing to write the world export inside the world directory"))
	}
	if _, err := files.CreateZipArchive([]string{"."}, root, tempPath, true); err != nil {
		s.log.Error("Failed to export world: %v", err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to export world"))
	}
	zipInfo, err := os.Stat(tempPath)
	if err != nil {
		_ = os.Remove(tempPath)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to stat world export"))
	}
	user := auth.GetUserFromContext(ctx)
	creatorID := ""
	if user != nil {
		creatorID = user.ID
	}
	session := s.downloadManager.InitSessionFor(tempPath, filename, zipInfo.Size(), true, server.ID, creatorID)
	s.auditWorldExport(ctx, req.Peer().Addr, server, filename)

	return connect.NewResponse(&v1.ExportWorldResponse{
		SessionId: session.ID,
		Filename:  filename,
		TotalSize: zipInfo.Size(),
		DataPath:  server.DataPath,
	}), nil
}

// exportWorldViaAccessor zips the remote server tree through ForNode into a
// download temp file. It never Stats or MkdirAll a controller-local world
// path for a transport-only node (ADR 0005).
func (s *FileService) exportWorldViaAccessor(ctx context.Context, req *connect.Request[v1.ExportWorldRequest], server *storage.Server, info nodestorage.NodeInfo) (*connect.Response[v1.ExportWorldResponse], error) {
	if unsafeWorldExport(server.DataPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("refusing to export unsafe server data path %q", server.DataPath))
	}
	acc, err := s.resolveAccessor(ctx, info, server)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	filename := worldExportFilename(server)
	tempPath := filepath.Join(s.downloadManager.TempDir(), fmt.Sprintf("world-%s.zip", time.Now().Format("20060102-150405.000")))
	f, err := os.Create(tempPath)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to export world"))
	}
	_, err = nodestorage.WriteZip(ctx, acc, []string{"."}, f, true)
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(tempPath)
		s.log.Error("Failed to export world: %v", err)
		return nil, storageError(err)
	}
	if closeErr != nil {
		_ = os.Remove(tempPath)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to export world"))
	}
	zipInfo, err := os.Stat(tempPath)
	if err != nil {
		_ = os.Remove(tempPath)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to stat world export"))
	}
	user := auth.GetUserFromContext(ctx)
	creatorID := ""
	if user != nil {
		creatorID = user.ID
	}
	session := s.downloadManager.InitSessionFor(tempPath, filename, zipInfo.Size(), true, server.ID, creatorID)
	s.auditWorldExport(ctx, req.Peer().Addr, server, filename)
	return connect.NewResponse(&v1.ExportWorldResponse{
		SessionId: session.ID,
		Filename:  filename,
		TotalSize: zipInfo.Size(),
		DataPath:  server.DataPath,
	}), nil
}

func worldExportFilename(server *storage.Server) string {
	name := strings.TrimSpace(server.Name)
	if name == "" {
		name = server.ID
	}
	name = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return '-'
		default:
			return r
		}
	}, name)
	name = strings.Trim(name, ". ")
	if name == "" {
		name = "server"
	}
	return name + "-world.zip"
}

func unsafeWorldExport(path string) bool {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" || cleaned == "." || cleaned == string(filepath.Separator) {
		return true
	}
	rest := strings.TrimPrefix(cleaned, filepath.VolumeName(cleaned))
	rest = strings.Trim(rest, string(filepath.Separator))
	return rest == ""
}

func (s *FileService) auditWorldExport(ctx context.Context, ip string, server *storage.Server, filename string) {
	if server == nil {
		return
	}
	actorID, actorName := "", ""
	if u := auth.GetUserFromContext(ctx); u != nil {
		actorID, actorName = u.ID, u.Username
	}
	props, err := json.Marshal(map[string]any{
		"data_path": server.DataPath,
		"filename":  filename,
	})
	if err != nil {
		s.log.Error("Audit log failed for %s: %v", activity.EventServerExport, err)
		return
	}
	if err := activity.Log(s.store.DB(), activity.Entry{
		ActorID:    actorID,
		ActorName:  actorName,
		IP:         ip,
		Event:      activity.EventServerExport,
		SubjectTyp: "server",
		SubjectID:  server.ID,
		Properties: string(props),
	}); err != nil {
		s.log.Error("Audit log failed for %s: %v", activity.EventServerExport, err)
	}
}

// Creates a download session for file
// Bytes are served via GET /api/v1/download/{session_id}.
func (s *FileService) InitFileDownload(ctx context.Context, req *connect.Request[v1.InitFileDownloadRequest]) (*connect.Response[v1.InitFileDownloadResponse], error) {
	msg := req.Msg

	server, err := s.store.GetServer(ctx, msg.ServerId)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
	}

	if s.downloadManager == nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("download manager is not configured"))
	}

	root, acc, err := s.openMappedStorage(ctx, server, false)
	if err != nil {
		return nil, storageError(err)
	}
	defer func() { _ = acc.Close() }()

	fullPath := filepath.Join(root, msg.Path)
	if !files.WithinReal(root, fullPath) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid path"))
	}

	info, err := acc.Stat(msg.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("file not found"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to access file"))
	}

	if info.IsDir() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("path is a directory, use DownloadArchive instead"))
	}

	source, err := acc.OpenRead(ctx, msg.Path)
	if err != nil {
		s.log.Error("Failed to read file for download: %v", err)
		return nil, storageError(err)
	}

	defer func() { _ = source.Close() }()
	filename := filepath.Base(msg.Path)
	temp, err := os.CreateTemp(s.downloadManager.TempDir(), "file-*")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to stage download"))
	}
	tempPath := temp.Name()
	n, copyErr := io.CopyBuffer(temp, source, make([]byte, storageworker.ChunkBytes))
	copyErr = errors.Join(copyErr, temp.Close())
	if copyErr != nil {
		_ = os.Remove(tempPath)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to stage download"))
	}

	user := auth.GetUserFromContext(ctx)
	creatorID := ""
	if user != nil {
		creatorID = user.ID
	}
	session := s.downloadManager.InitSessionFor(tempPath, filename, n, true, msg.ServerId, creatorID)

	return connect.NewResponse(&v1.InitFileDownloadResponse{
		SessionId: session.ID,
		Filename:  filename,
		TotalSize: n,
	}), nil
}

// uniqueCopyRel generates a non-colliding "name (copy).ext" path relative to
// the accessor root.
func uniqueCopyRel(acc nodestorage.Accessor, rel string, isDir bool) string {
	dir := filepath.Dir(rel)
	base := filepath.Base(rel)

	var stem, ext string
	if isDir {
		stem = base
	} else {
		ext = filepath.Ext(base)
		stem = strings.TrimSuffix(base, ext)
	}

	candidate := joinRelDir(dir, stem+" (copy)"+ext)
	for i := 2; ; i++ {
		if _, err := acc.Stat(candidate); err != nil {
			return candidate
		}
		candidate = joinRelDir(dir, fmt.Sprintf("%s (copy %d)%s", stem, i, ext))
	}
}

func copyViaAccessor(acc nodestorage.Accessor, src, dst string, isDir bool) error {
	if isDir {
		if err := acc.MkdirAll(dst); err != nil {
			return err
		}
		entries, err := acc.ReadDir(src)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			childSrc := joinRelDir(src, entry.Name())
			childDst := joinRelDir(dst, entry.Name())
			info, err := acc.Stat(childSrc)
			if err != nil {
				return err
			}
			if err := copyViaAccessor(acc, childSrc, childDst, info.IsDir()); err != nil {
				return err
			}
		}
		return nil
	}
	source, err := acc.OpenRead(context.Background(), src)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	_, err = nodestorage.WriteFrom(context.Background(), acc, dst, source, storageworker.MaxStreamBytes)
	return err
}

func joinRelDir(rel, name string) string {
	if rel == "" || rel == "." {
		return name
	}
	return filepath.Join(rel, name)
}

func (s *FileService) fileInfoFromAccessor(acc nodestorage.Accessor, rel string, info os.FileInfo) *v1.FileInfo {
	root := acc.Root()
	fullPath := filepath.Join(root, rel)
	if !files.WithinReal(root, fullPath) {
		return nil
	}
	isSymlink := info.Mode()&os.ModeSymlink != 0
	isDir := info.IsDir() && !isSymlink
	return &v1.FileInfo{
		Name:       info.Name(),
		Path:       filepath.ToSlash(rel),
		IsDir:      isDir,
		Size:       info.Size(),
		Modified:   info.ModTime().Unix(),
		IsEditable: !isDir && !isSymlink && info.Size() <= storageworker.SmallFileBytes && isEditableFilename(rel),
	}
}

func isEditableFilename(rel string) bool {
	// Listing must remain metadata-only. This is an editor affordance based on
	// the filename; GetFile detects the actual response MIME type when opened.
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".txt", ".log", ".properties", ".json", ".json5", ".yaml", ".yml", ".toml", ".conf", ".cfg", ".ini", ".md", ".csv", ".xml", ".sh", ".bat", ".ps1", ".mcmeta", ".snbt", ".js", ".ts", ".css", ".html", ".lua", ".sk", ".skript", ".rules", ".hocon", ".jvmargs":
		return true
	}
	switch strings.ToLower(filepath.Base(rel)) {
	case "dockerfile", "license", ".gitignore", ".env":
		return true
	}
	return false
}

func (s *FileService) listDirectoryAcc(acc nodestorage.Accessor, rel string) ([]*v1.FileInfo, error) {
	if rel == "" {
		rel = "."
	}
	entries, err := acc.ReadDir(rel)
	if err != nil {
		return nil, err
	}

	lsFiles := make([]*v1.FileInfo, 0, len(entries))
	for _, entry := range entries {
		childRel := joinRelDir(rel, entry.Name())
		info, err := acc.Stat(childRel)
		if err != nil {
			continue
		}
		if fi := s.fileInfoFromAccessor(acc, childRel, info); fi != nil {
			lsFiles = append(lsFiles, fi)
		}
	}
	return lsFiles, nil
}

func (s *FileService) listDirectoryTreeAcc(acc nodestorage.Accessor, rel string, depth, maxDepth int) ([]*v1.FileInfo, error) {
	if depth > maxDepth {
		return nil, nil
	}
	if rel == "" {
		rel = "."
	}
	entries, err := acc.ReadDir(rel)
	if err != nil {
		return nil, err
	}

	lsFiles := make([]*v1.FileInfo, 0, len(entries))
	for _, entry := range entries {
		childRel := joinRelDir(rel, entry.Name())
		info, err := acc.Stat(childRel)
		if err != nil {
			continue
		}
		fi := s.fileInfoFromAccessor(acc, childRel, info)
		if fi == nil {
			continue
		}
		isDir := fi.IsDir
		if isDir && depth < maxDepth {
			children, err := s.listDirectoryTreeAcc(acc, childRel, depth+1, maxDepth)
			if err == nil {
				fi.Children = children
			}
		}
		lsFiles = append(lsFiles, fi)
	}
	return lsFiles, nil
}
