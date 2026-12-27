// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/packwiz"
	"github.com/athNdev/carbon-panel/internal/rpc/handlers"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

type packwizServiceFixtureTransport func(*http.Request) (*http.Response, error)

func (f packwizServiceFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// TestPackwizServiceUsesSharedOperation verifies the generated service reads
// through the same PackwizOperations the compatibility adapter uses and maps
// the stored pack (including content lists) into the generated message.
func TestPackwizServiceUsesSharedOperation(t *testing.T) {
	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	_, err := mgr.CreatePack(&packwiz.Pack{
		Name: "QA Pack", Author: "qa", MCVersion: "1.21.1", ModLoader: "fabric",
		Mods: []packwiz.ModItem{{Slug: "qa-mod", Name: "QA Mod", FileName: "qa.jar", Side: "both", Platform: "modrinth", FileSize: 10}},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewPackwizService(handlers.NewPackwizOperations(mgr))
	ctx := context.Background()

	list, err := svc.ListPacks(ctx, connect.NewRequest(&v1.ListPacksRequest{}))
	if err != nil {
		t.Fatalf("ListPacks: %v", err)
	}
	if len(list.Msg.Packs) != 1 || list.Msg.Packs[0].Name != "QA Pack" {
		t.Fatalf("unexpected list: %v", list.Msg)
	}
	packID := list.Msg.Packs[0].Id

	got, err := svc.GetPack(ctx, connect.NewRequest(&v1.GetPackRequest{PackId: packID}))
	if err != nil {
		t.Fatalf("GetPack: %v", err)
	}
	if got.Msg.Pack == nil || got.Msg.Pack.McVersion != "1.21.1" || len(got.Msg.Pack.Mods) != 1 || got.Msg.Pack.Mods[0].Slug != "qa-mod" {
		t.Fatalf("unexpected pack: %v", got.Msg.Pack)
	}

	cloned, err := svc.ClonePack(ctx, connect.NewRequest(&v1.ClonePackRequest{PackId: packID, Name: "QA Copy"}))
	if err != nil {
		t.Fatalf("ClonePack: %v", err)
	}
	if cloned.Msg.Pack == nil || cloned.Msg.Pack.Name != "QA Copy" {
		t.Fatalf("unexpected clone: %v", cloned.Msg.Pack)
	}

	if _, err := svc.RefreshPack(ctx, connect.NewRequest(&v1.RefreshPackRequest{PackId: packID})); err != nil {
		t.Fatalf("RefreshPack: %v", err)
	}
	if _, err := svc.CheckUpdates(ctx, connect.NewRequest(&v1.CheckUpdatesRequest{PackId: packID, Kind: "mod"})); err != nil {
		t.Fatalf("CheckUpdates: %v", err)
	}
	if _, err := svc.DeletePack(ctx, connect.NewRequest(&v1.DeletePackRequest{PackId: packID})); err != nil {
		t.Fatalf("DeletePack: %v", err)
	}
	if _, err := mgr.GetPack(packID); err == nil {
		t.Fatal("pack still present after generated DeletePack")
	}
}

// TestPackwizServiceModControlUsesSharedOperation exercises the generated mod
// control methods against a real pack manager. The generated service and the
// compatibility adapter hold the same PackwizOperations, so a mutation made
// through the generated contract must be visible through the shared operation.
func TestPackwizServiceModControlUsesSharedOperation(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	transport := packwizServiceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("fixture-jar-bytes")),
			Header:     make(http.Header),
		}, nil
	})
	mgr := packwiz.NewManager(t.TempDir(), logger.New(), packwiz.ManagerOptions{HTTPClient: &http.Client{Transport: transport}})
	created, err := mgr.CreatePack(&packwiz.Pack{Name: "Mod Control", MCVersion: "1.21.1", ModLoader: "fabric"})
	if err != nil {
		t.Fatal(err)
	}
	packID := created.ID
	svc := NewPackwizService(handlers.NewPackwizOperations(mgr))
	ctx := context.Background()

	added, err := svc.AddPackMod(ctx, connect.NewRequest(&v1.AddPackModRequest{
		PackId: packID,
		Mod:    &v1.PackMod{Slug: "alpha", Name: "Alpha", FileName: "alpha.jar", Side: "both", Platform: "modrinth"},
	}))
	if err != nil || !added.Msg.Success {
		t.Fatalf("AddPackMod: %v %v", added, err)
	}

	updated, err := svc.UpdatePackMod(ctx, connect.NewRequest(&v1.UpdatePackModRequest{
		PackId: packID, Slug: "alpha", Side: "server", Pinned: true,
	}))
	if err != nil || !updated.Msg.Success {
		t.Fatalf("UpdatePackMod: %v %v", updated, err)
	}

	got, err := svc.GetPack(ctx, connect.NewRequest(&v1.GetPackRequest{PackId: packID}))
	if err != nil {
		t.Fatal(err)
	}
	findMod := func(slug string) *v1.PackMod {
		for _, m := range got.Msg.Pack.Mods {
			if m.Slug == slug {
				return m
			}
		}
		return nil
	}
	if m := findMod("alpha"); m == nil || m.Side != "server" || !m.Pinned {
		t.Fatalf("generated update not visible through shared operation: %v", m)
	}

	batch, err := svc.BatchPackMods(ctx, connect.NewRequest(&v1.BatchPackModsRequest{
		PackId: packID, Action: "unpin", Slugs: []string{"alpha"},
	}))
	if err != nil || !batch.Msg.Success || batch.Msg.Count != 1 {
		t.Fatalf("BatchPackMods: %v %v", batch, err)
	}
	got, err = svc.GetPack(ctx, connect.NewRequest(&v1.GetPackRequest{PackId: packID}))
	if err != nil {
		t.Fatal(err)
	}
	if m := findMod("alpha"); m == nil || m.Pinned {
		t.Fatalf("batch unpin not visible through shared operation: %v", m)
	}

	urlMod, err := svc.AddUrlMod(ctx, connect.NewRequest(&v1.AddUrlModRequest{
		PackId: packID, Name: "Beta", FileName: "beta.jar",
		DownloadUrl: "https://127.0.0.1/beta.jar", Side: "client", Pinned: true,
	}))
	if err != nil || urlMod.Msg.Mod == nil || urlMod.Msg.Mod.Slug == "" {
		t.Fatalf("AddUrlMod: %v %v", urlMod, err)
	}

	removed, err := svc.DeletePackMod(ctx, connect.NewRequest(&v1.DeletePackModRequest{PackId: packID, Slug: "alpha"}))
	if err != nil || !removed.Msg.Success {
		t.Fatalf("DeletePackMod: %v %v", removed, err)
	}
	got, err = svc.GetPack(ctx, connect.NewRequest(&v1.GetPackRequest{PackId: packID}))
	if err != nil {
		t.Fatal(err)
	}
	if findMod("alpha") != nil {
		t.Fatal("alpha still present after generated DeletePackMod")
	}
	if findMod(urlMod.Msg.Mod.Slug) == nil {
		t.Fatal("AddUrlMod entry missing from shared operation")
	}
}

// TestPackDependencyRefToProtoIncludesPlatform guards the field-for-field
// parity claim for dependency-aware adds: the legacy DependencyRef carries a
// platform discriminator and a generated consumer must be able to read it.
func TestPackDependencyRefToProtoIncludesPlatform(t *testing.T) {
	got := dependencyRefToProto(packwiz.DependencyRef{
		Platform: "curseforge", ProjectID: "12345", VersionID: "v-1",
		Title: "Dependency", DependencyType: "required",
	})
	if got.Platform != "curseforge" || got.ProjectId != "12345" || got.VersionId != "v-1" ||
		got.Title != "Dependency" || got.DependencyType != "required" {
		t.Fatalf("dependency ref lost fields in generated contract: %v", got)
	}
}

// TestPackwizServiceDependencyResolutionFailureIsSoft covers the resolve branch
// the plain add test does not exercise. A provider failure is swallowed by the
// shared resolver into an empty detail report: the RPC must still succeed and
// keep the already-installed requested mod (ADR 0012 parity with the adapter).
func TestPackwizServiceDependencyResolutionFailureIsSoft(t *testing.T) {
	transport := packwizServiceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusInternalServerError,
			Body:       io.NopCloser(strings.NewReader(`{"error":"fixture provider failure"}`)),
			Header:     make(http.Header),
		}, nil
	})
	mgr := packwiz.NewManager(t.TempDir(), logger.New(), packwiz.ManagerOptions{HTTPClient: &http.Client{Transport: transport}})
	created, err := mgr.CreatePack(&packwiz.Pack{Name: "Resolve", MCVersion: "1.21.1", ModLoader: "fabric"})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewPackwizService(handlers.NewPackwizOperations(mgr))

	resp, err := svc.AddPackMod(context.Background(), connect.NewRequest(&v1.AddPackModRequest{
		PackId: created.ID, ResolveDependencies: true, Loader: "fabric", McVersion: "1.21.1",
		Mod: &v1.PackMod{Slug: "root-mod", Name: "Root", FileName: "root.jar", Platform: "modrinth", ProjectId: "root-id"},
	}))
	if err != nil {
		t.Fatalf("resolver failure must be a soft result, got RPC error: %v", err)
	}
	if !resp.Msg.Success {
		t.Fatalf("resolver failure must not fail the request: %v", resp.Msg)
	}
	if len(resp.Msg.AddedDependencies) != 0 || len(resp.Msg.Unresolved) != 0 || len(resp.Msg.Skipped) != 0 {
		t.Fatalf("provider failure should yield an empty resolver detail report: %v", resp.Msg)
	}

	got, err := svc.GetPack(context.Background(), connect.NewRequest(&v1.GetPackRequest{PackId: created.ID}))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range got.Msg.Pack.Mods {
		if m.Slug == "root-mod" {
			found = true
		}
	}
	if !found {
		t.Fatal("requested mod was rolled back after a resolver failure")
	}
}

// TestBatchPackModsReportsPerEntryFailures pins the truthful batch contract:
// count is the number of successful entries and every requested slug has a
// result, including the ones that failed. The legacy adapter discarded those
// failures and reported the requested count, which prevented any wrapper from
// describing what actually happened (OSS-372 / OSS-374).
func TestBatchPackModsReportsPerEntryFailures(t *testing.T) {
	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	created, err := mgr.CreatePack(&packwiz.Pack{
		Name: "Batch Pack", Author: "qa", MCVersion: "1.21.1", ModLoader: "fabric",
		Mods: []packwiz.ModItem{{Slug: "present", Name: "Present", FileName: "present.jar", Side: "both", Platform: "modrinth", FileSize: 10}},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewPackwizService(handlers.NewPackwizOperations(mgr))
	ctx := context.Background()

	resp, err := svc.BatchPackMods(ctx, connect.NewRequest(&v1.BatchPackModsRequest{
		PackId: created.ID, Action: "pin", Slugs: []string{"present", "absent"},
	}))
	if err != nil {
		t.Fatalf("BatchPackMods must stay a soft result: %v", err)
	}
	if resp.Msg.Count != 1 {
		t.Fatalf("count = %d, want 1 successful entry", resp.Msg.Count)
	}
	if len(resp.Msg.Results) != 2 {
		t.Fatalf("got %d results, want one per requested slug", len(resp.Msg.Results))
	}
	first, second := resp.Msg.Results[0], resp.Msg.Results[1]
	if first.Slug != "present" || !first.Success || first.ErrorCode != "" {
		t.Fatalf("successful entry: %+v", first)
	}
	if second.Slug != "absent" || second.Success || second.ErrorCode != "not_found" {
		t.Fatalf("failed entry: %+v", second)
	}
	if second.Message == "" {
		t.Fatal("failed entry must carry a human-readable message")
	}

	invalid, err := svc.BatchPackMods(ctx, connect.NewRequest(&v1.BatchPackModsRequest{
		PackId: created.ID, Action: "unknown", Slugs: []string{"present"},
	}))
	if err != nil || invalid.Msg.Count != 0 {
		t.Fatalf("unknown action must report zero successes: %v %+v", err, invalid.Msg)
	}
	if len(invalid.Msg.Results) != 1 || invalid.Msg.Results[0].Success ||
		invalid.Msg.Results[0].ErrorCode != "invalid_action" {
		t.Fatalf("unknown action result: %+v", invalid.Msg.Results)
	}
}

// TestPackwizServiceFormatsUpdatedAtAsRFC3339Nano guards parity with the REST
// adapter's encoding/json formatting of time.Time. Go's Time.String() emits
// zone abbreviations and monotonic suffixes that JS Date cannot parse.
func TestPackwizServiceFormatsUpdatedAtAsRFC3339Nano(t *testing.T) {
	assertMatchesJSON := func(label, got string, ts time.Time) {
		t.Helper()
		raw, err := json.Marshal(ts)
		if err != nil {
			t.Fatalf("%s: json.Marshal: %v", label, err)
		}
		var want string
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatalf("%s: json.Unmarshal: %v", label, err)
		}
		if got != want {
			t.Fatalf("%s UpdatedAt = %q, want %q (json.Marshal parity)", label, got, want)
		}
		if strings.Contains(got, "AEDT") || strings.Contains(got, " m=") {
			t.Fatalf("%s UpdatedAt leaked Go debug format: %q", label, got)
		}
		parsed, err := time.Parse(time.RFC3339Nano, got)
		if err != nil || !parsed.Equal(ts) {
			t.Fatalf("%s UpdatedAt did not round-trip as RFC3339Nano: %q (%v)", label, got, err)
		}
	}

	aedt := time.FixedZone("AEDT", 11*3600)
	nonUTC := time.Date(2026, time.December, 1, 20, 0, 0, 123456700, aedt)
	withMono := time.Now()
	if !strings.Contains(withMono.String(), " m=") {
		t.Fatalf("expected time.Now() to carry a monotonic clock reading, got %q", withMono.String())
	}
	utc := time.Date(2026, time.December, 1, 9, 0, 0, 0, time.UTC)
	zero := time.Time{}

	for _, tc := range []struct {
		name string
		ts   time.Time
	}{
		{"non-UTC", nonUTC},
		{"monotonic", withMono},
		{"UTC", utc},
		{"zero", zero},
	} {
		assertMatchesJSON("packToProto "+tc.name, packToProto(&packwiz.Pack{ID: "p1", UpdatedAt: tc.ts}).UpdatedAt, tc.ts)
		assertMatchesJSON("packSummaryToProto "+tc.name, packSummaryToProto(packwiz.PackSummary{ID: "p1", UpdatedAt: tc.ts}).UpdatedAt, tc.ts)
	}
}

// TestPackwizServiceLifecycleAndOptionsParity covers CreatePack, UpdatePack
// (including JSON options validation), SetDatapackFolder, SetMcVersion
// (dry-run, apply, and soft migration_error), and MigratePack (dry-run,
// apply, and required target_mc).
func TestPackwizServiceLifecycleAndOptionsParity(t *testing.T) {
	transport := packwizServiceFixtureTransport(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/version") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body: io.NopCloser(strings.NewReader(`[
					{"id":"v-new","files":[{"filename":"mod-new.jar","url":"https://cdn.example/mod-new.jar"}]}
				]`)),
				Header: make(http.Header),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Body:       io.NopCloser(strings.NewReader(`{}`)),
			Header:     make(http.Header),
		}, nil
	})
	mgr := packwiz.NewManager(t.TempDir(), logger.New(), packwiz.ManagerOptions{HTTPClient: &http.Client{Transport: transport}})
	ops := handlers.NewPackwizOperations(mgr)
	svc := NewPackwizService(ops)
	ctx := context.Background()

	created, err := svc.CreatePack(ctx, connect.NewRequest(&v1.CreatePackRequest{
		Pack: &v1.Pack{
			Name: "Lifecycle Pack", Author: "qa", Version: "1.0.0",
			McVersion: "1.20.1", ModLoader: "fabric", LoaderVersion: "0.16.0",
			Options: `{"acceptable-game-versions":["1.20.1"]}`,
			Mods: []*v1.PackMod{{
				Slug: "tracked", Name: "Tracked", FileName: "tracked.jar", Side: "both",
				Platform: "modrinth", ProjectId: "proj-1", VersionId: "v-old",
			}},
		},
	}))
	if err != nil || created.Msg.Pack == nil || created.Msg.Pack.Id == "" {
		t.Fatalf("CreatePack: %v %v", created, err)
	}
	packID := created.Msg.Pack.Id

	// Malformed or non-object options JSON must fail InvalidArgument.
	for _, badOptions := range []string{"{bad", "[]", `"str"`, "null", "42"} {
		_, err = svc.CreatePack(ctx, connect.NewRequest(&v1.CreatePackRequest{
			Pack: &v1.Pack{Name: "Bad", Options: badOptions},
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("CreatePack options=%q code=%v, want InvalidArgument", badOptions, connect.CodeOf(err))
		}
		_, err = svc.UpdatePack(ctx, connect.NewRequest(&v1.UpdatePackRequest{
			PackId: packID,
			Pack:   &v1.Pack{Name: "Bad", Options: badOptions},
		}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("UpdatePack options=%q code=%v, want InvalidArgument", badOptions, connect.CodeOf(err))
		}
	}

	// Missing pack on UpdatePack must fail InvalidArgument rather than wiping the pack.
	if _, err := svc.UpdatePack(ctx, connect.NewRequest(&v1.UpdatePackRequest{PackId: packID})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("UpdatePack nil pack code=%v, want InvalidArgument", connect.CodeOf(err))
	}

	// UpdatePack replaces metadata/options while keeping pack_id from the request field.
	// Include a datapack so packwiz.writePackFiles persists [options] datapack-folder.
	updatedPack := created.Msg.Pack
	updatedPack.Id = "ignored-id"
	updatedPack.Author = "updated-qa"
	updatedPack.Options = `{"acceptable-game-versions":["1.20.1","1.20.4"]}`
	updatedPack.Datapacks = []*v1.PackMod{{
		Slug: "terralith", Name: "Terralith", FileName: "terralith.zip",
		Side: "server", Platform: "modrinth", ProjectId: "dp-1", VersionId: "v-dp",
		Kind: packwiz.ContentKindDatapack,
	}}
	if _, err := svc.UpdatePack(ctx, connect.NewRequest(&v1.UpdatePackRequest{PackId: packID, Pack: updatedPack})); err != nil {
		t.Fatalf("UpdatePack: %v", err)
	}
	loaded, err := mgr.GetPack(packID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Author != "updated-qa" || loaded.Options["acceptable-game-versions"] == nil {
		t.Fatalf("UpdatePack did not persist expected metadata/options: %+v", loaded)
	}

	// SetDatapackFolder moves datapack configuration through the shared op.
	folderResp, err := svc.SetDatapackFolder(ctx, connect.NewRequest(&v1.SetDatapackFolderRequest{
		PackId: packID, Folder: "config/openloader/data",
	}))
	if err != nil || !folderResp.Msg.Success || folderResp.Msg.Folder != "config/openloader/data" {
		t.Fatalf("SetDatapackFolder: %v %v", folderResp, err)
	}
	if loaded, err = mgr.GetPack(packID); err != nil || loaded.DatapackFolder != "config/openloader/data" {
		t.Fatalf("SetDatapackFolder did not persist: %+v %v", loaded, err)
	}
	if _, err := svc.SetDatapackFolder(ctx, connect.NewRequest(&v1.SetDatapackFolderRequest{PackId: packID, Folder: "../escape"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SetDatapackFolder traversal code=%v, want InvalidArgument", connect.CodeOf(err))
	}

	// SetMcVersion requires target_mc.
	if _, err := svc.SetMcVersion(ctx, connect.NewRequest(&v1.SetMcVersionRequest{PackId: packID})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SetMcVersion empty target_mc code=%v, want InvalidArgument", connect.CodeOf(err))
	}

	// Dry-run SetMcVersion reports stale mods without mutating the pack.
	dryMC, err := svc.SetMcVersion(ctx, connect.NewRequest(&v1.SetMcVersionRequest{
		PackId: packID, TargetMc: "1.21.1", Apply: false,
	}))
	if err != nil || dryMC.Msg.Stale == nil || dryMC.Msg.Stale.StaleCount != 1 || dryMC.Msg.Migration != nil {
		t.Fatalf("SetMcVersion dry-run: %+v %v", dryMC, err)
	}
	if loaded, err = mgr.GetPack(packID); err != nil || loaded.MCVersion != "1.20.1" {
		t.Fatalf("SetMcVersion dry-run mutated pack: %+v %v", loaded, err)
	}

	// Apply SetMcVersion writes the new version and attaches migration simulation.
	applyMC, err := svc.SetMcVersion(ctx, connect.NewRequest(&v1.SetMcVersionRequest{
		PackId: packID, TargetMc: "1.21.1", Apply: true,
	}))
	if err != nil || applyMC.Msg.Stale == nil || applyMC.Msg.Stale.NewMc != "1.21.1" || applyMC.Msg.Migration == nil || applyMC.Msg.Migration.CompatibleCount != 1 {
		t.Fatalf("SetMcVersion apply: %+v %v", applyMC, err)
	}

	// Cancelled context after stale marking returns migration_error as a soft result.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	softMC, err := svc.SetMcVersion(cancelCtx, connect.NewRequest(&v1.SetMcVersionRequest{
		PackId: packID, TargetMc: "1.21.4", Apply: true,
	}))
	if err != nil || softMC.Msg.Stale == nil || softMC.Msg.Stale.NewMc != "1.21.4" || softMC.Msg.MigrationError == "" || softMC.Msg.Migration != nil {
		t.Fatalf("SetMcVersion cancelled migration should be soft error: %+v %v", softMC, err)
	}

	// MigratePack requires target_mc.
	if _, err := svc.MigratePack(ctx, connect.NewRequest(&v1.MigratePackRequest{PackId: packID})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("MigratePack empty target_mc code=%v, want InvalidArgument", connect.CodeOf(err))
	}

	// Empty target_loader defaults to "fabric".
	defaultLoaderSim, err := svc.MigratePack(ctx, connect.NewRequest(&v1.MigratePackRequest{
		PackId: packID, TargetMc: "1.21.5", Apply: false,
	}))
	if err != nil || defaultLoaderSim.Msg.Report == nil || defaultLoaderSim.Msg.Report.TargetLoader != "fabric" {
		t.Fatalf("MigratePack empty target_loader: %+v %v", defaultLoaderSim, err)
	}

	// Dry-run MigratePack leaves pack unchanged.
	sim, err := svc.MigratePack(ctx, connect.NewRequest(&v1.MigratePackRequest{
		PackId: packID, TargetMc: "1.21.5", TargetLoader: "neoforge", Apply: false,
	}))
	if err != nil || sim.Msg.Report == nil || sim.Msg.Report.TargetMc != "1.21.5" || sim.Msg.Report.TargetLoader != "neoforge" || sim.Msg.Report.CompatibleCount != 1 {
		t.Fatalf("MigratePack dry-run: %+v %v", sim, err)
	}
	if loaded, err = mgr.GetPack(packID); err != nil || loaded.MCVersion != "1.21.4" || loaded.ModLoader != "fabric" {
		t.Fatalf("MigratePack dry-run mutated pack: %+v %v", loaded, err)
	}

	// Apply MigratePack persists new target MC/loader and compatible mod version.
	applied, err := svc.MigratePack(ctx, connect.NewRequest(&v1.MigratePackRequest{
		PackId: packID, TargetMc: "1.21.5", TargetLoader: "neoforge", Apply: true,
	}))
	if err != nil || applied.Msg.Report == nil || applied.Msg.Report.CompatibleCount != 1 {
		t.Fatalf("MigratePack apply: %+v %v", applied, err)
	}
	if loaded, err = mgr.GetPack(packID); err != nil || loaded.MCVersion != "1.21.5" || loaded.ModLoader != "neoforge" || loaded.Mods[0].VersionID != "v-new" {
		t.Fatalf("MigratePack apply did not persist: %+v %v", loaded, err)
	}
}

// TestPackwizServiceFilesAndContentControl covers the 10 Slice C2a RPCs over
// the shared PackwizOperations instance: ApplyUpdates, ListPackFiles,
// SavePackFile, DeletePackFile, SearchContent, ListContentVersions, AddContent,
// AddContentUrl, UpdateContent, and DeleteContent.
func TestPackwizServiceFilesAndContentControl(t *testing.T) {
	t.Setenv("DISCO_ALLOW_LOOPBACK_TEST", "1")
	mgr := packwiz.NewManager(t.TempDir(), logger.New())
	created, err := mgr.CreatePack(&packwiz.Pack{
		Name: "Content Pack", Author: "qa", MCVersion: "1.21.1", ModLoader: "fabric",
		Mods: []packwiz.ModItem{{
			Slug: "tracked", Name: "Tracked", FileName: "tracked.jar", Side: "both",
			Platform: "modrinth", ProjectID: "proj-1", VersionID: "v-1", Kind: packwiz.ContentKindMod,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	packID := created.ID
	ops := handlers.NewPackwizOperations(mgr)
	svc := NewPackwizService(ops)
	ctx := context.Background()

	// Pack text files CRUD.
	saved, err := svc.SavePackFile(ctx, connect.NewRequest(&v1.SavePackFileRequest{
		PackId: packID, Path: "config/hello.toml", Content: "enabled = true\n",
	}))
	if err != nil || !saved.Msg.Success || saved.Msg.Path != "config/hello.toml" {
		t.Fatalf("SavePackFile: %v %v", saved, err)
	}
	if _, err := svc.SavePackFile(ctx, connect.NewRequest(&v1.SavePackFileRequest{PackId: packID, Path: ""})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SavePackFile empty path code=%v, want InvalidArgument", connect.CodeOf(err))
	}
	listed, err := svc.ListPackFiles(ctx, connect.NewRequest(&v1.ListPackFilesRequest{PackId: packID}))
	if err != nil || len(listed.Msg.Files) == 0 {
		t.Fatalf("ListPackFiles: %v %v", listed, err)
	}
	foundFile := false
	for _, f := range listed.Msg.Files {
		if f.Path == "config/hello.toml" {
			foundFile = true
			if _, parseErr := time.Parse(time.RFC3339Nano, f.ModTime); parseErr != nil {
				t.Fatalf("ListPackFiles ModTime not RFC3339Nano: %q (%v)", f.ModTime, parseErr)
			}
		}
	}
	if !foundFile {
		t.Fatalf("ListPackFiles missing config/hello.toml: %+v", listed.Msg.Files)
	}
	if _, err := svc.DeletePackFile(ctx, connect.NewRequest(&v1.DeletePackFileRequest{PackId: packID, Path: ""})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("DeletePackFile empty path code=%v, want InvalidArgument", connect.CodeOf(err))
	}
	if _, err := svc.DeletePackFile(ctx, connect.NewRequest(&v1.DeletePackFileRequest{PackId: packID, Path: "config/hello.toml"})); err != nil {
		t.Fatalf("DeletePackFile: %v", err)
	}

	// Input validation for SearchContent and ListContentVersions.
	if _, err := svc.SearchContent(ctx, connect.NewRequest(&v1.SearchContentRequest{PackId: packID, Kind: "bogus"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SearchContent invalid kind code=%v, want InvalidArgument", connect.CodeOf(err))
	}
	if _, err := svc.ListContentVersions(ctx, connect.NewRequest(&v1.ListContentVersionsRequest{PackId: packID})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("ListContentVersions empty project_id code=%v, want InvalidArgument", connect.CodeOf(err))
	}

	// ApplyUpdates requires slug and target_version_id when apply_all is false.
	if _, err := svc.ApplyUpdates(ctx, connect.NewRequest(&v1.ApplyUpdatesRequest{PackId: packID})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("ApplyUpdates missing slug/version code=%v, want InvalidArgument", connect.CodeOf(err))
	}
	appliedUpdate, err := svc.ApplyUpdates(ctx, connect.NewRequest(&v1.ApplyUpdatesRequest{
		PackId: packID, Kind: packwiz.ContentKindMod, Slug: "tracked",
		TargetVersionId: "v-2", TargetFileName: "tracked-2.jar",
		TargetUrl: "https://cdn.example/tracked-2.jar", HashFormat: "sha512", Hash: "abc",
	}))
	if err != nil || !appliedUpdate.Msg.Success {
		t.Fatalf("ApplyUpdates single: %v %v", appliedUpdate, err)
	}

	// Content CRUD (AddContent with explicit file metadata, UpdateContent patch, DeleteContent).
	added, err := svc.AddContent(ctx, connect.NewRequest(&v1.AddContentRequest{
		PackId: packID,
		Item: &v1.PackMod{
			Slug: "terralith", Kind: packwiz.ContentKindDatapack, Name: "Terralith", FileName: "terralith.zip",
			Side: "server", Platform: "modrinth", ProjectId: "dp-proj", VersionId: "dp-v1",
			DownloadUrl: "https://cdn.example/terralith.zip", FileSize: 1024,
			HashFormat: "sha512", Hash: "def",
		},
	}))
	if err != nil || !added.Msg.Success || added.Msg.Slug == "" {
		t.Fatalf("AddContent: %v %v", added, err)
	}
	dpSlug := added.Msg.Slug
	if _, err := svc.AddContent(ctx, connect.NewRequest(&v1.AddContentRequest{
		PackId: packID, Item: &v1.PackMod{Kind: "bogus", Name: "Bad"},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("AddContent invalid kind code=%v, want InvalidArgument", connect.CodeOf(err))
	}

	newName := "Terralith Updated"
	pinned := true
	if _, err := svc.UpdateContent(ctx, connect.NewRequest(&v1.UpdateContentRequest{
		PackId: packID, Kind: packwiz.ContentKindDatapack, Slug: dpSlug,
		Patch: &v1.ContentPatch{Name: &newName, Pinned: &pinned},
	})); err != nil {
		t.Fatalf("UpdateContent: %v", err)
	}
	got, err := mgr.GetPack(packID)
	if err != nil || len(got.Datapacks) != 1 || got.Datapacks[0].Name != "Terralith Updated" || !got.Datapacks[0].Pinned {
		t.Fatalf("UpdateContent did not persist: %+v %v", got, err)
	}

	if _, err := svc.DeleteContent(ctx, connect.NewRequest(&v1.DeleteContentRequest{
		PackId: packID, Kind: packwiz.ContentKindDatapack, Slug: dpSlug,
	})); err != nil {
		t.Fatalf("DeleteContent: %v", err)
	}
	if got, err = mgr.GetPack(packID); err != nil || len(got.Datapacks) != 0 {
		t.Fatalf("DeleteContent did not remove datapack: %+v %v", got, err)
	}

	// AddContentUrl rejects empty URL cleanly as InvalidArgument.
	if _, err := svc.AddContentUrl(ctx, connect.NewRequest(&v1.AddContentUrlRequest{
		PackId: packID, Kind: packwiz.ContentKindDatapack, Name: "Manual DP",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("AddContentUrl missing URL code=%v, want InvalidArgument", connect.CodeOf(err))
	}

	// CodeRabbit regression checks:
	// 1. AddContent with empty Slug returns the normalized stored slug.
	emptySlugResp, err := svc.AddContent(ctx, connect.NewRequest(&v1.AddContentRequest{
		PackId: packID,
		Item: &v1.PackMod{
			Kind: packwiz.ContentKindDatapack, Name: "My Cool Pack!", FileName: "my-cool-pack.zip",
			Side: "server", Platform: "modrinth", ProjectId: "dp-proj-2", VersionId: "dp-v2",
			DownloadUrl: "https://cdn.example/my-cool-pack.zip", FileSize: 512,
			HashFormat: "sha512", Hash: "1234",
		},
	}))
	if err != nil || !emptySlugResp.Msg.Success || emptySlugResp.Msg.Slug == "" {
		t.Fatalf("AddContent empty slug: %+v %v", emptySlugResp, err)
	}
	if got, err = mgr.GetPack(packID); err != nil || len(got.Datapacks) != 1 || got.Datapacks[0].Slug != emptySlugResp.Msg.Slug {
		t.Fatalf("AddContent returned slug %q does not match stored %+v (%v)", emptySlugResp.Msg.Slug, got, err)
	}

	// 2. SavePackFile/DeletePackFile preserve custom Options and datapack-folder.
	if err := mgr.SetDatapackFolder(packID, "config/openloader/data"); err != nil {
		t.Fatalf("SetDatapackFolder: %v", err)
	}
	if _, err := svc.SavePackFile(ctx, connect.NewRequest(&v1.SavePackFileRequest{
		PackId: packID, Path: "config/keep.toml", Content: "keep = true\n",
	})); err != nil {
		t.Fatalf("SavePackFile with options: %v", err)
	}
	if got, err = mgr.GetPack(packID); err != nil || got.DatapackFolder != "config/openloader/data" || got.Options["datapack-folder"] != "config/openloader/data" {
		t.Fatalf("SavePackFile wiped datapack-folder/Options: %+v %v", got, err)
	}

	// 3. DeletePackFile on a non-empty directory must fail instead of returning success.
	if _, err := svc.DeletePackFile(ctx, connect.NewRequest(&v1.DeletePackFileRequest{
		PackId: packID, Path: "config",
	})); err == nil {
		t.Fatal("DeletePackFile on non-empty directory unexpectedly succeeded")
	}

	if _, err := svc.DeletePackFile(ctx, connect.NewRequest(&v1.DeletePackFileRequest{
		PackId: packID, Path: "config/keep.toml",
	})); err != nil {
		t.Fatalf("DeletePackFile with options: %v", err)
	}
	if got, err = mgr.GetPack(packID); err != nil || got.DatapackFolder != "config/openloader/data" || got.Options["datapack-folder"] != "config/openloader/data" {
		t.Fatalf("DeletePackFile wiped datapack-folder/Options: %+v %v", got, err)
	}

	// 4. Path traversal errors map to InvalidArgument (HTTP 400), not Internal (500).
	if _, err := svc.SavePackFile(ctx, connect.NewRequest(&v1.SavePackFileRequest{
		PackId: packID, Path: "../escape.txt", Content: "nope",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SavePackFile traversal code=%v, want InvalidArgument", connect.CodeOf(err))
	}
	if _, err := svc.DeletePackFile(ctx, connect.NewRequest(&v1.DeletePackFileRequest{
		PackId: packID, Path: "../escape.txt",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("DeletePackFile traversal code=%v, want InvalidArgument", connect.CodeOf(err))
	}
}
