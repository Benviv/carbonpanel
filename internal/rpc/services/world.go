// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/operation"
	"github.com/athNdev/carbon-panel/internal/worldlib"
	"github.com/athNdev/carbon-panel/internal/worldlib/providers"
	"github.com/athNdev/carbon-panel/internal/worldview"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"github.com/athNdev/carbon-panel/pkg/upload"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var _ carbonpanelv1connect.WorldServiceHandler = (*WorldService)(nil)

// WorldService is the generated-RPC surface of the World Library. Every
// procedure is fail-closed through ProcedurePermissions; this service never
// widens an authorization decision and never falls back to controller-local
// storage for a remote node.
type WorldService struct {
	store       *storage.Store
	config      *config.Config
	log         *logger.Logger
	resolver    *nodestorage.Resolver
	uploads     *upload.Manager
	libraryRoot string

	importer   *worldlib.LocalImporter
	compat     *worldlib.Engine
	binder     *worldlib.Binder
	modrinth   providers.Searcher
	curseforge providers.Searcher
}

// NewWorldService constructs the service. Dependencies that are optional in a
// given deployment are installed with the Set* methods below.
func NewWorldService(store *storage.Store, cfg *config.Config, log *logger.Logger, resolver *nodestorage.Resolver, uploads *upload.Manager, libraryRoot string) *WorldService {
	if libraryRoot == "" {
		libraryRoot = filepath.Join(os.TempDir(), "carbon-world-library")
	}
	_ = os.MkdirAll(libraryRoot, 0o755)
	s := &WorldService{
		store: store, config: cfg, log: log, resolver: resolver,
		uploads: uploads, libraryRoot: libraryRoot,
	}
	s.importer = worldlib.NewLocalImporter(store, libraryRoot)
	s.compat = worldlib.NewEngine()
	return s
}

// SetBinder installs the journalled binding owner. It is injected from the
// composition root so lifecycle and quiesce dependencies stay explicit.
func (s *WorldService) SetBinder(b *worldlib.Binder) { s.binder = b }

// SetProviders installs the API-backed artifact searchers. Nil providers are
// reported as unavailable rather than replaced with a live HTTP call.
func (s *WorldService) SetProviders(modrinth, curseforge providers.Searcher) {
	s.modrinth = modrinth
	s.curseforge = curseforge
}

// ConfigureProviders builds the documented axis (a) clients from configuration.
// CurseForge is only enabled when an operator API key exists; its key never
// leaves the API origin. Manual platforms are deliberately not constructed.
func (s *WorldService) ConfigureProviders() {
	userAgent := ""
	if s.config != nil {
		userAgent = s.config.Server.UserAgent
	}
	if modrinth, err := providers.NewModrinth(userAgent, ""); err == nil {
		s.modrinth = modrinth
	} else if s.log != nil {
		s.log.Warn("World Library Modrinth client unavailable: %v", err)
	}
	var apiKey string
	if s.store != nil {
		if settings, _, err := s.store.GetGlobalSettings(context.Background()); err == nil && settings != nil && settings.CFAPIKey != nil {
			apiKey = *settings.CFAPIKey
		}
	}
	if apiKey == "" {
		return
	}
	if curseforge, err := providers.NewCurseForge(apiKey, userAgent, ""); err == nil {
		s.curseforge = curseforge
	} else if s.log != nil {
		s.log.Warn("World Library CurseForge client unavailable: %v", err)
	}
}

// ListWorldEntries returns library identities.
func (s *WorldService) ListWorldEntries(ctx context.Context, req *connect.Request[v1.ListWorldEntriesRequest]) (*connect.Response[v1.ListWorldEntriesResponse], error) {
	msg := req.Msg
	limit := int(msg.GetLimit())
	if limit <= 0 || limit > maxListLimit {
		limit = maxListLimit
	}
	entries, err := s.store.ListWorldEntries(ctx, strings.TrimSpace(msg.GetQuery()), strings.TrimSpace(msg.GetEdition()), limit)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to list library worlds"))
	}
	out := &v1.ListWorldEntriesResponse{}
	for _, e := range entries {
		entry, err := s.entryProto(ctx, e)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to count library revisions"))
		}
		out.Entries = append(out.Entries, entry)
	}
	return connect.NewResponse(out), nil
}

// GetWorldEntry returns one library identity.
func (s *WorldService) GetWorldEntry(ctx context.Context, req *connect.Request[v1.GetWorldEntryRequest]) (*connect.Response[v1.GetWorldEntryResponse], error) {
	entry, err := s.store.GetWorldEntry(ctx, req.Msg.GetWorldEntryId())
	if err != nil {
		return nil, s.readError(err, "world entry", "world entry not found")
	}
	proto, err := s.entryProto(ctx, *entry)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to count library revisions"))
	}
	return connect.NewResponse(&v1.GetWorldEntryResponse{Entry: proto}), nil
}

// ListRevisions returns immutable revisions of an entry.
func (s *WorldService) ListRevisions(ctx context.Context, req *connect.Request[v1.ListRevisionsRequest]) (*connect.Response[v1.ListRevisionsResponse], error) {
	revisions, err := s.store.ListWorldRevisions(ctx, req.Msg.GetWorldEntryId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to list revisions"))
	}
	out := &v1.ListRevisionsResponse{}
	for _, r := range revisions {
		out.Revisions = append(out.Revisions, s.revisionProto(ctx, r))
	}
	return connect.NewResponse(out), nil
}

// GetRevision returns one immutable revision with its provenance.
func (s *WorldService) GetRevision(ctx context.Context, req *connect.Request[v1.GetRevisionRequest]) (*connect.Response[v1.GetRevisionResponse], error) {
	revision, err := s.store.GetWorldRevision(ctx, req.Msg.GetRevisionId())
	if err != nil {
		return nil, s.readError(err, "revision", "revision not found")
	}
	return connect.NewResponse(&v1.GetRevisionResponse{Revision: s.revisionProto(ctx, *revision)}), nil
}

// ListBindings returns active bindings, optionally scoped by server or revision.
func (s *WorldService) ListBindings(ctx context.Context, req *connect.Request[v1.ListBindingsRequest]) (*connect.Response[v1.ListBindingsResponse], error) {
	bindings, err := s.store.ListWorldBindings(ctx, req.Msg.GetServerId(), req.Msg.GetRevisionId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to list bindings"))
	}
	out := &v1.ListBindingsResponse{}
	if id := req.Msg.GetServerId(); id != "" {
		// Level identity is supplemental. Older callers still receive their
		// bindings if this separate configuration observation is unavailable.
		if cfg, err := s.store.GetServerConfig(ctx, id); err == nil {
			out.ConfiguredLevelName = worldview.ActualLevelName(cfg)
		}
	}
	for _, b := range bindings {
		out.Bindings = append(out.Bindings, bindingProto(b))
	}
	return connect.NewResponse(out), nil
}

// GetBinding returns the active binding for one server level.
func (s *WorldService) GetBinding(ctx context.Context, req *connect.Request[v1.GetBindingRequest]) (*connect.Response[v1.GetBindingResponse], error) {
	binding, err := s.store.GetWorldBinding(ctx, req.Msg.GetServerId(), req.Msg.GetLevelName())
	if err != nil {
		return nil, s.readError(err, "world binding", "no active world binding")
	}
	return connect.NewResponse(&v1.GetBindingResponse{Binding: bindingProto(*binding)}), nil
}

// ListImportJobs returns durable import attempts.
func (s *WorldService) ListImportJobs(ctx context.Context, req *connect.Request[v1.ListImportJobsRequest]) (*connect.Response[v1.ListImportJobsResponse], error) {
	jobs, err := s.store.ListWorldImportJobs(ctx, req.Msg.GetWorldEntryId(), int(req.Msg.GetLimit()))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to list import jobs"))
	}
	out := &v1.ListImportJobsResponse{}
	for _, j := range jobs {
		out.Jobs = append(out.Jobs, importJobProto(j))
	}
	return connect.NewResponse(out), nil
}

// GetImportJob returns one import job.
func (s *WorldService) GetImportJob(ctx context.Context, req *connect.Request[v1.GetImportJobRequest]) (*connect.Response[v1.GetImportJobResponse], error) {
	job, err := s.store.GetWorldImportJob(ctx, req.Msg.GetJobId())
	if err != nil {
		return nil, s.readError(err, "import job", "import job not found")
	}
	return connect.NewResponse(&v1.GetImportJobResponse{Job: importJobProto(*job)}), nil
}

// ImportWorld imports an operator-supplied URL or an already completed upload.
func (s *WorldService) ImportWorld(ctx context.Context, req *connect.Request[v1.ImportWorldRequest]) (*connect.Response[v1.ImportWorldResponse], error) {
	msg := req.Msg
	if strings.TrimSpace(msg.GetLicenseAttestation()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("license attestation is required for imported worlds"))
	}
	importReq := worldlib.ImportRequest{
		URL: msg.GetUrl(), UploadID: msg.GetUploadId(), DisplayName: msg.GetDisplayName(),
		SourcePlatform: msg.GetSourcePlatform(), LicenseAttestation: msg.GetLicenseAttestation(),
		SHA256Checksum: msg.GetSha256Checksum(), RequestID: msg.GetRequestId(), Operator: operatorName(ctx),
	}
	var result *worldlib.ImportResult
	var err error
	switch strings.ToLower(strings.TrimSpace(msg.GetSource())) {
	case "upload":
		if msg.GetUploadId() == "" || s.uploads == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("upload session is unavailable"))
		}
		tempPath, _, pathErr := s.uploads.GetTempPathFor(msg.GetUploadId(), uploadOwnerID(ctx))
		if pathErr != nil {
			if denied := ownerMismatchError(pathErr); denied != nil {
				return nil, denied
			}
			return nil, connect.NewError(connect.CodeNotFound, errors.New("upload session not found"))
		}
		result, err = s.importer.ImportLocal(ctx, importReq, tempPath)
	case "url":
		result, err = s.importer.Import(ctx, importReq)
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("source must be url or upload"))
	}
	if err != nil {
		return nil, worldError(err)
	}
	out := &v1.ImportWorldResponse{Job: importJobProto(*result.Job)}
	if result.Revision != nil {
		out.Revision = s.revisionProto(ctx, *result.Revision)
	}
	return connect.NewResponse(out), nil
}

// CheckCompatibility produces a read-only detect/infer/unknown report.
func (s *WorldService) CheckCompatibility(ctx context.Context, req *connect.Request[v1.CheckCompatibilityRequest]) (*connect.Response[v1.CheckCompatibilityResponse], error) {
	msg := req.Msg
	revision, err := s.store.GetWorldRevision(ctx, msg.GetRevisionId())
	if err != nil {
		return nil, s.readError(err, "revision", "revision not found")
	}
	// Keep the caller's explicit target separate from the fallbacks below:
	// a version-only preview must name its target, and the revision's own
	// version must not silently satisfy that requirement.
	requestedMC := strings.TrimSpace(msg.GetTargetMcVersion())
	targetMC := requestedMC
	edition := "java"
	loader := ""
	onlineMode := true
	if msg.GetServerId() != "" {
		server, err := s.store.GetServer(ctx, msg.GetServerId())
		if err != nil {
			return nil, s.readError(err, "server", "server not found")
		}
		if targetMC == "" {
			targetMC = server.MCVersion
		}
		loader = string(server.ModLoader)
	}
	if targetMC == "" {
		targetMC = revision.MCVersion
	}
	archivePath, err := worldlib.ResolveRevisionArchive(s.libraryRoot, revision.StoragePath)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	// Preview must refuse the same layouts and target mismatch bind refuses,
	// including revisions stored before this gate existed. A version-only
	// request has no server scope, so it applies the archive layout policy but
	// does not require a configured level (proto allows either target form).
	var levelName string
	if msg.GetServerId() != "" {
		cfg, cfgErr := s.authoritativeWorldConfig(ctx, msg.GetServerId())
		if cfgErr != nil {
			return nil, cfgErr
		}
		levelName = worldview.ActualLevelName(cfg)
		if cfg.OnlineMode != nil {
			onlineMode = *cfg.OnlineMode
		}
	} else if requestedMC == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			errors.New("target_mc_version is required when server_id is omitted"))
	}
	layout, err := worldlib.ValidateRevisionArchive(ctx, archivePath)
	if err != nil {
		return nil, worldError(err)
	}
	if levelName != "" {
		if _, err := layout.SelectFamilies(levelName); err != nil {
			return nil, worldError(err)
		}
	}
	report, err := s.compat.Check(ctx, archivePath, worldlib.Target{
		ServerID: msg.GetServerId(), MCVersion: targetMC, Edition: edition,
		ModLoader: loader, OnlineMode: onlineMode, LevelName: levelName,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	out := &v1.CompatibilityReport{
		RevisionId: revision.ID, ServerId: msg.GetServerId(), TargetMcVersion: targetMC,
		Overall: report.Overall, Unsupported: report.Unsupported,
	}
	for _, f := range report.Findings {
		out.Findings = append(out.Findings, &v1.CompatibilityFinding{
			Subject: f.Subject, Confidence: f.Confidence, Value: f.Value, Reason: f.Reason,
			Observation: observationProto(f.Observation),
		})
	}
	transforms, err := s.compat.DryRun(ctx, report)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("dry run failed"))
	}
	for _, t := range transforms {
		out.Transforms = append(out.Transforms, &v1.TransformPlan{
			Name: t.Name, Status: t.Status, Reversibility: t.Reversibility, Downtime: t.Downtime, Reason: t.Reason,
		})
	}
	return connect.NewResponse(&v1.CheckCompatibilityResponse{Report: out}), nil
}

// BindWorld journals a stop-based bind or swap.
func (s *WorldService) BindWorld(ctx context.Context, req *connect.Request[v1.BindWorldRequest]) (*connect.Response[v1.BindWorldResponse], error) {
	if s.binder == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("world binding is not configured"))
	}
	msg := req.Msg
	server, err := s.store.GetServer(ctx, msg.GetServerId())
	if err != nil {
		return nil, s.readError(err, "server", "server not found")
	}
	generation, err := s.nodeGenerationForServer(ctx, server)
	if err != nil {
		return nil, worldError(err)
	}
	result, err := s.binder.Bind(ctx, worldlib.BindRequest{
		ServerID: msg.GetServerId(), LevelName: msg.GetLevelName(), RevisionID: msg.GetRevisionId(),
		Window: msg.GetWindow(), RequestID: msg.GetRequestId(), NodeID: server.NodeID,
		Generation: generation, Operator: operatorName(ctx),
	})
	if err != nil {
		if errors.Is(err, worldlib.ErrUncertainOutcome) && result != nil {
			// Report the unknown outcome instead of a retryable error. The
			// journal keeps the server lock and carries the resolution note;
			// the UI shows its recovery panel rather than a blind retry.
			out := &v1.BindWorldResponse{
				OperationId: result.OperationID, Outcome: result.Outcome,
				Consistency: result.Consistency,
			}
			if result.Binding != nil {
				out.Binding = bindingProto(*result.Binding)
			}
			return connect.NewResponse(out), nil
		}
		if isRecordNotFound(err) {
			return nil, connect.NewError(connect.CodeNotFound, err)
		}
		return nil, worldError(err)
	}
	if result.Outcome == "success" && result.Binding != nil && result.OperationID != "" && result.RequestID != "" {
		binding := result.Binding
		s.auditWorldOperation(ctx, req, activity.EventWorldBind, binding.ServerID, result.RequestID, binding.LevelName, binding.RevisionID, result.OperationID)
	}
	out := &v1.BindWorldResponse{
		OperationId: result.OperationID, Outcome: result.Outcome,
		Consistency: result.Consistency,
	}
	if result.Binding != nil {
		out.Binding = bindingProto(*result.Binding)
	}
	return connect.NewResponse(out), nil
}

// UnbindWorld removes a binding row; it never deletes world bytes.
func (s *WorldService) UnbindWorld(ctx context.Context, req *connect.Request[v1.UnbindWorldRequest]) (*connect.Response[v1.UnbindWorldResponse], error) {
	if s.binder == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("world binding is not configured"))
	}
	removed, err := s.binder.Unbind(ctx, req.Msg.GetServerId(), req.Msg.GetLevelName(), req.Msg.GetRequestId())
	if err != nil {
		if errors.Is(err, storage.ErrServerNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("server not found"))
		}
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("no active world binding"))
		}
		return nil, worldError(err)
	}
	requestID := strings.TrimSpace(req.Msg.GetRequestId())
	if requestID != "" {
		s.auditWorldOperation(ctx, req, activity.EventWorldUnbind, req.Msg.GetServerId(), requestID, req.Msg.GetLevelName(), "", "")
	}
	return connect.NewResponse(&v1.UnbindWorldResponse{Removed: removed}), nil
}

// ResolveWorldOperation records an operator decision; it never auto-retries.
func (s *WorldService) ResolveWorldOperation(ctx context.Context, req *connect.Request[v1.ResolveWorldOperationRequest]) (*connect.Response[v1.ResolveWorldOperationResponse], error) {
	if s.binder == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("world binding is not configured"))
	}
	serverID := strings.TrimSpace(req.Msg.GetServerId())
	operationID := strings.TrimSpace(req.Msg.GetOperationId())
	// Refuse an active staged discard before the binder releases its lock.
	// This surface has no force switch: restart for startup reconciliation, or
	// use the CLI override after checking the batch by hand. A missing or
	// foreign operation falls through so the binder keeps its existing
	// not-found and ownership behavior.
	if op, err := s.store.GetServerOperation(ctx, operationID); err == nil && op.ServerID == serverID {
		if refuseErr := operation.CheckResolvable(*op, false); refuseErr != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, refuseErr)
		}
	}
	if err := s.binder.ResolveOperation(ctx, serverID, operationID, req.Msg.GetNote()); err != nil {
		return nil, worldError(err)
	}
	return connect.NewResponse(&v1.ResolveWorldOperationResponse{Outcome: "resolved"}), nil
}

// GetWorldConfigSchema returns the version-driven grouped wizard schema.
func (s *WorldService) GetWorldConfigSchema(ctx context.Context, req *connect.Request[v1.GetWorldConfigSchemaRequest]) (*connect.Response[v1.GetWorldConfigSchemaResponse], error) {
	msg := req.Msg
	schema := worldlib.BuildSchema(msg.GetEdition(), msg.GetMcVersion(), msg.GetModLoader().String(), msg.GetDataVersion())
	return connect.NewResponse(&v1.GetWorldConfigSchemaResponse{Schema: schemaProto(schema)}), nil
}

// PreviewWorldConfig returns a read-only classified diff.
func (s *WorldService) PreviewWorldConfig(ctx context.Context, req *connect.Request[v1.PreviewWorldConfigRequest]) (*connect.Response[v1.PreviewWorldConfigResponse], error) {
	msg := req.Msg
	schema := worldlib.BuildSchema(msg.GetEdition(), msg.GetMcVersion(), msg.GetModLoader().String(), msg.GetDataVersion())
	preview, err := worldlib.Preview(schema, msg.GetValues(), msg.GetPreset())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	out := &v1.ConfigDraftPreview{Summary: preview.Summary}
	for _, c := range preview.Changes {
		out.Changes = append(out.Changes, &v1.ConfigChange{
			Key: c.Key, Classification: c.Classification, Before: c.Before, After: c.After,
			AppliesWhen: c.AppliesWhen, Reason: c.Reason,
		})
	}
	out.ValidationErrors = preview.ValidationErrors
	out.Conflicts = preview.Conflicts
	out.RestartRequired = preview.RestartRequired
	return connect.NewResponse(&v1.PreviewWorldConfigResponse{Preview: out}), nil
}

// CreateWorldFromConfig creates a fresh immutable revision from a draft. It
// stores only generated metadata and empty folders; the server creates chunks
// on first start, and an unknown data version is never guessed.
func (s *WorldService) CreateWorldFromConfig(ctx context.Context, req *connect.Request[v1.CreateWorldFromConfigRequest]) (*connect.Response[v1.CreateWorldFromConfigResponse], error) {
	msg := req.Msg
	if strings.TrimSpace(msg.GetName()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("world name is required"))
	}
	edition := strings.ToLower(strings.TrimSpace(msg.GetEdition()))
	if edition == "" {
		edition = "java"
	}
	// The generator writes Java level.dat NBT and Java level folders. Refuse a
	// non-Java draft explicitly instead of storing a Java archive under a
	// Bedrock (or unknown) edition label that preview and bind would contradict.
	if edition != "java" {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("edition %q is not supported for world creation; only Java worlds can be generated from a configuration draft", msg.GetEdition()))
	}
	schema := worldlib.BuildSchema(edition, msg.GetMcVersion(), msg.GetModLoader().String(), msg.GetDataVersion())
	preview, err := worldlib.Preview(schema, msg.GetValues(), msg.GetPreset())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if len(preview.ValidationErrors) > 0 || len(preview.Conflicts) > 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("draft is not valid: %s", strings.Join(append(preview.ValidationErrors, preview.Conflicts...), "; ")))
	}
	values := map[string]string{"level-name": "world"}
	for _, c := range preview.Changes {
		values[c.Key] = c.After
	}
	archive, err := worldlib.WriteFreshWorldArchive(values, msg.GetDataVersion())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	now := time.Now().UTC()
	sha := sha256Hex(archive)
	revisionID := worldlib.RevisionID(sha)
	entryID := worldlib.NewEntryID(uuid.NewString())
	requestID := msg.GetRequestId()
	if requestID == "" {
		requestID = "world-create-" + entryID
	}
	provenance, err := storage.EncodeWorldProvenance(storage.WorldProvenance{
		Platform: "panel", Operator: operatorName(ctx), FileID: requestID,
		License: msg.GetLicenseAttestation(), SHA256: sha,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("provenance could not be encoded"))
	}
	if existing, err := s.store.GetWorldRevision(ctx, revisionID); err == nil {
		// The same generated bytes already have an immutable revision. Return
		// its entry too so a retry navigates to the existing library identity
		// instead of reporting a successful create with no entry.
		return s.deduplicatedCreateResponse(ctx, existing)
	} else if !isRecordNotFound(err) {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to check revision"))
	}
	archivePath := filepath.Join(s.libraryRoot, revisionID+".zip")
	if err := os.WriteFile(archivePath, archive, 0o644); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to store revision"))
	}
	entry := &storage.WorldEntry{
		ID: entryID, Name: msg.GetName(), Edition: edition, Family: "overworld",
		CurrentRevisionID: revisionID, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.store.CreateWorldEntry(ctx, entry); err != nil {
		_ = os.Remove(archivePath)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to create library entry"))
	}
	revision := &storage.WorldRevision{
		ID: revisionID, WorldEntryID: entryID, SHA256: sha, SizeBytes: int64(len(archive)),
		EntryCount: 3, MCVersion: msg.GetMcVersion(), DataVersion: msg.GetDataVersion(),
		ModLoader: msg.GetModLoader().String(), Provenance: provenance,
		LicenseAttestation: msg.GetLicenseAttestation(), CreatedBy: operatorName(ctx),
		NodeID: "", StoragePath: archivePath, CreatedAt: now,
	}
	if err := s.store.PutWorldRevision(ctx, revision); err != nil {
		// A concurrent identical create may have inserted these same bytes
		// after the pre-check. The archive path is content-addressed and shared,
		// so re-query by hash before cleaning up: if a revision now exists,
		// returning it keeps the loser from deleting content the winner's
		// immutable revision still references.
		existing, lookupErr := s.store.GetWorldRevisionBySHA256(ctx, sha)
		if lookupErr == nil {
			if existing.WorldEntryID != entry.ID {
				// Only the entry this call created is unreferenced; the archive
				// belongs to the winning revision.
				s.deleteWorldEntry(entry.ID)
			}
			return s.deduplicatedCreateResponse(ctx, existing)
		}
		if !isRecordNotFound(lookupErr) {
			// The lookup failed, so this call cannot prove the content is
			// unreferenced. Leave the content-addressed file in place rather
			// than risk deleting bytes a valid revision may own.
			s.deleteWorldEntry(entry.ID)
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to store revision"))
		}
		// No revision references these bytes, so clean up our own entry and
		// the archive as before.
		s.deleteWorldEntry(entry.ID)
		_ = os.Remove(archivePath)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to store revision"))
	}
	proto, err := s.entryProto(ctx, *entry)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to count library revisions"))
	}
	return connect.NewResponse(&v1.CreateWorldFromConfigResponse{Revision: s.revisionProto(ctx, *revision), Entry: proto}), nil
}

// deduplicatedCreateResponse returns the existing immutable revision and its
// library entry for a create whose bytes are already stored.
func (s *WorldService) deduplicatedCreateResponse(ctx context.Context, revision *storage.WorldRevision) (*connect.Response[v1.CreateWorldFromConfigResponse], error) {
	entry, err := s.store.GetWorldEntry(ctx, revision.WorldEntryID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to load the existing library entry"))
	}
	proto, err := s.entryProto(ctx, *entry)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to count library revisions"))
	}
	return connect.NewResponse(&v1.CreateWorldFromConfigResponse{
		Revision: s.revisionProto(ctx, *revision), Entry: proto,
	}), nil
}

// deleteWorldEntry removes an entry this create just made and never attached a
// revision to. Its own context keeps cleanup alive after the request ends.
func (s *WorldService) deleteWorldEntry(entryID string) {
	detached, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.store.DB().WithContext(detached).Where("id = ?", entryID).Delete(&storage.WorldEntry{}).Error
}

// SearchWorldArtifacts searches axis (a) content artifacts only. A modpack or
// datapack is NOT a prebuilt world, and manual platforms are never queried.
func (s *WorldService) SearchWorldArtifacts(ctx context.Context, req *connect.Request[v1.SearchWorldArtifactsRequest]) (*connect.Response[v1.SearchWorldArtifactsResponse], error) {
	msg := req.Msg
	limit := int(msg.GetLimit())
	if limit <= 0 || limit > 20 {
		limit = 20
	}
	searchReq := providers.SearchRequest{
		Query: msg.GetQuery(), MCVersion: msg.GetMcVersion(), Loader: msg.GetModLoader().String(),
		ProjectType: msg.GetProjectType(), Cursor: msg.GetCursor(), Limit: limit,
	}
	var searcher providers.Searcher
	switch strings.ToLower(strings.TrimSpace(msg.GetProvider())) {
	case "modrinth":
		searcher = s.modrinth
	case "curseforge":
		searcher = s.curseforge
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("provider must be modrinth or curseforge; manual platforms use URL/file import"))
	}
	if searcher == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("provider is not configured"))
	}
	artifacts, cursor, rateLimited, err := searcher.Search(ctx, searchReq)
	if err != nil {
		return nil, worldError(err)
	}
	out := &v1.SearchWorldArtifactsResponse{NextCursor: cursor, RateLimited: rateLimited}
	for _, a := range artifacts {
		out.Artifacts = append(out.Artifacts, &v1.WorldArtifact{
			Provider: a.Provider, ProjectId: a.ProjectID, FileId: a.FileID, Name: a.Name,
			ProjectType: a.ProjectType, McVersion: a.MCVersion, DownloadUrl: a.DownloadURL,
			Sha256: a.SHA256, License: a.License, SourceUrl: a.SourceURL,
		})
	}
	return connect.NewResponse(out), nil
}

// GetProviderCapabilities reports the two support axes honestly.
func (s *WorldService) GetProviderCapabilities(ctx context.Context, req *connect.Request[v1.GetProviderCapabilitiesRequest]) (*connect.Response[v1.GetProviderCapabilitiesResponse], error) {
	out := &v1.GetProviderCapabilitiesResponse{}
	for _, c := range providers.Capabilities() {
		out.Providers = append(out.Providers, &v1.ProviderCapability{
			Provider: c.Provider, ApiBackedArtifacts: c.APIBackedArtifacts,
			PrebuiltWorldCatalog: c.PrebuiltWorldCatalog, DiscoveryGate: c.DiscoveryGate, Note: c.Note,
		})
	}
	return connect.NewResponse(out), nil
}

func (s *WorldService) entryProto(ctx context.Context, e storage.WorldEntry) (*v1.WorldEntry, error) {
	count, err := s.store.CountWorldRevisions(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	return &v1.WorldEntry{
		Id: e.ID, Name: e.Name, Edition: e.Edition, Family: e.Family,
		CurrentRevisionId: e.CurrentRevisionID, RevisionCount: count,
		CreatedAt: timestamppb.New(e.CreatedAt), UpdatedAt: timestamppb.New(e.UpdatedAt),
	}, nil
}

func (s *WorldService) revisionProto(ctx context.Context, r storage.WorldRevision) *v1.WorldRevision {
	loader := v1.ModLoader(v1.ModLoader_value[r.ModLoader])
	out := &v1.WorldRevision{
		Id: r.ID, WorldEntryId: r.WorldEntryID, Sha256: r.SHA256, SizeBytes: r.SizeBytes,
		EntryCount: r.EntryCount, McVersion: r.MCVersion, DataVersion: r.DataVersion,
		ModLoader: loader, Provenance: r.Provenance, LicenseAttestation: r.LicenseAttestation,
		CreatedBy: r.CreatedBy, CreatedAt: timestamppb.New(r.CreatedAt),
	}
	bindings, err := s.store.ListWorldBindings(ctx, "", r.ID)
	if err == nil {
		out.Bound = len(bindings) > 0
	}
	return out
}

func bindingProto(b storage.WorldBinding) *v1.WorldBinding {
	return &v1.WorldBinding{
		Id: b.ID, ServerId: b.ServerID, LevelName: b.LevelName, RevisionId: b.RevisionID,
		NodeId: b.NodeID, Generation: b.Generation, Consistency: b.Consistency,
		BoundAt: timestamppb.New(b.BoundAt),
	}
}

func importJobProto(j storage.WorldImportJob) *v1.WorldImportJob {
	return &v1.WorldImportJob{
		Id: j.ID, WorldEntryId: j.WorldEntryID, SourcePlatform: j.SourcePlatform,
		SourceUrl: j.SourceURL, Operator: j.Operator, LicenseAttestation: j.LicenseAttestation,
		Phase: j.Phase, ResultRevisionId: j.ResultRevisionID, Error: j.Error,
		CreatedAt: timestamppb.New(j.CreatedAt), UpdatedAt: timestamppb.New(j.UpdatedAt),
	}
}

func observationProto(o worldlib.Observation) *v1.Observation {
	out := &v1.Observation{Source: o.Source, Applicability: o.Applicability, Confidence: o.Confidence, Note: o.Note}
	if !o.ObservedAt.IsZero() {
		out.ObservedAt = timestamppb.New(o.ObservedAt)
	}
	return out
}

func schemaProto(s *worldlib.ConfigSchema) *v1.WorldConfigSchema {
	out := &v1.WorldConfigSchema{
		Edition: s.Edition, McVersion: s.MCVersion, DataVersion: s.DataVersion,
		Partial: s.Partial, ConflictRules: s.ConflictRules,
	}
	out.ModLoader = v1.ModLoader(v1.ModLoader_value[s.ModLoader])
	for _, c := range s.Controls {
		out.Controls = append(out.Controls, &v1.ConfigControl{
			Key: c.Key, Label: c.Label, Group: c.Group, Description: c.Description,
			Classification: c.Classification, ValueType: c.ValueType, Options: c.Options,
			DefaultValue: c.DefaultValue, Advanced: c.Advanced, Expert: c.Expert, AppliesWhen: c.AppliesWhen,
		})
	}
	for _, p := range s.Presets {
		out.Presets = append(out.Presets, &v1.ConfigPreset{Id: p.ID, Label: p.Label, Description: p.Description, Values: p.Values})
	}
	for _, o := range s.Observations {
		out.Observations = append(out.Observations, observationProto(o))
	}
	return out
}

func operatorName(ctx context.Context) string {
	if user := auth.GetUserFromContext(ctx); user != nil {
		return user.Username
	}
	return ""
}

func (s *WorldService) auditWorldOperation(ctx context.Context, req connect.AnyRequest, event, serverID, requestID, levelName, revisionID, operationID string) {
	actorID, actorName := "", ""
	if user := auth.GetUserFromContext(ctx); user != nil {
		actorID, actorName = user.ID, user.Username
	}
	ip := ""
	if req != nil {
		ip = clientIP(req.Peer().Addr)
	}
	props := map[string]any{}
	if levelName != "" {
		props["level_name"] = levelName
	}
	if revisionID != "" {
		props["revision_id"] = revisionID
	}
	if operationID != "" {
		props["operation_id"] = operationID
	}
	encoded := ""
	if len(props) > 0 {
		if b, err := json.Marshal(props); err == nil {
			encoded = string(b)
		}
	}
	if err := activity.LogOnce(s.store.DB(), activity.Entry{
		ActorID:    actorID,
		ActorName:  actorName,
		IP:         ip,
		Event:      event,
		SubjectTyp: "server",
		SubjectID:  serverID,
		Properties: encoded,
		RequestID:  requestID,
	}); err != nil && s.log != nil {
		s.log.Warn("failed to record world activity %s for %s: %v", event, serverID, err)
	}
}

func notFoundOrInternal(err error, message string) error {
	if isRecordNotFound(err) {
		return connect.NewError(connect.CodeNotFound, errors.New(message))
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return worldError(err)
	}
	return connect.NewError(connect.CodeInternal, errors.New(message))
}

// readError maps a failed read of one row, as ProxyService.readError does. A
// missing row is NotFound and a finished context keeps its own code. Any other
// failure is logged here and reported as a failed read without its cause.
func (s *WorldService) readError(err error, what, notFound string) error {
	if isRecordNotFound(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return notFoundOrInternal(err, notFound)
	}
	if s.log != nil {
		s.log.Error("Failed to get %s: %v", what, err)
	}
	return connect.NewError(connect.CodeInternal, fmt.Errorf("failed to get %s", what))
}

// authoritativeWorldConfig is the single target-configuration policy for
// preview and bind. A missing config or unknown level fails closed instead of
// silently disabling target-family or identity checks.
func (s *WorldService) authoritativeWorldConfig(ctx context.Context, serverID string) (*storage.ServerConfig, error) {
	if strings.TrimSpace(serverID) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("server_id is required"))
	}
	cfg, err := s.store.GetServerConfig(ctx, serverID)
	if errors.Is(err, storage.ErrServerConfigNotFound) || (err == nil && cfg == nil) {
		return nil, worldError(storage.ErrServerConfigNotFound)
	}
	if err != nil {
		return nil, s.readError(err, "server world configuration", "server world configuration not found")
	}
	if worldview.ActualLevelName(cfg) == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("server actual level name is unknown"))
	}
	return cfg, nil
}

func worldError(err error) error {
	var rpcErr *connect.Error
	if errors.As(err, &rpcErr) {
		return rpcErr
	}
	switch {
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	case errors.Is(err, storage.ErrServerConfigNotFound):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("server world configuration is missing"))
	case errors.Is(err, worldlib.ErrRemoteUnavailable), errors.Is(err, nodestorage.ErrUnavailable):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, worldlib.ErrTwoWriters), errors.Is(err, worldlib.ErrStaleGeneration),
		errors.Is(err, worldlib.ErrBindRequestConflict), errors.Is(err, worldlib.ErrBindLevelUnknown),
		errors.Is(err, operation.ErrAlreadyFailed), errors.Is(err, operation.ErrActiveDiscardResolve),
		errors.Is(err, storage.ErrRestoreNotInterrupted),
		errors.Is(err, worldlib.ErrUncertainOutcome), errors.Is(err, worldlib.ErrDiskBudget),
		errors.Is(err, storage.ErrWorldRevisionBound), errors.Is(err, storage.ErrWorldBindingStale),
		errors.Is(err, storage.ErrWorldRevisionImmutable):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, worldlib.ErrUnknownVersion), errors.Is(err, worldlib.ErrUnsupported):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, providers.ErrRateLimit):
		return connect.NewError(connect.CodeResourceExhausted, err)
	case errors.Is(err, providers.ErrCategoryUnavailable):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, worldlib.ErrInvalidImportRequest),
		errors.Is(err, worldlib.ErrArchiveRejected), errors.Is(err, worldlib.ErrChecksumMismatch),
		errors.Is(err, worldlib.ErrCredentialBoundary), errors.Is(err, providers.ErrCredentialBoundary):
		return connect.NewError(connect.CodeInvalidArgument, err)
	default:
		return connect.NewError(connect.CodeInternal, err)
	}
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func isRecordNotFound(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, storage.ErrServerNotFound)
}

// nodeGenerationForServer reads the real endpoint generation from the owning
// node row. Legacy single-node deployments without a Node row use generation 1,
// matching the implicit Node.EndpointGeneration default. Unknown generations
// fail closed instead of silently binding against a stale daemon endpoint.
func (s *WorldService) nodeGenerationForServer(ctx context.Context, server *storage.Server) (int64, error) {
	if server == nil {
		return 0, fmt.Errorf("world binding: server is missing")
	}
	node, err := s.store.GetNode(ctx, server.NodeID)
	if err == nil && node.EndpointGeneration > 0 {
		return node.EndpointGeneration, nil
	}
	if nodestorage.IsLegacyLocalNodeID(server.NodeID) {
		return 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("%w: node %q: %v", worldlib.ErrStaleGeneration, server.NodeID, err)
	}
	return 0, fmt.Errorf("%w: node %q has no endpoint generation", worldlib.ErrStaleGeneration, server.NodeID)
}
