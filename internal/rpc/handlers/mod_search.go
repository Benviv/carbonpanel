// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/indexers"
	"github.com/athNdev/carbon-panel/internal/indexers/fuego"
	"github.com/athNdev/carbon-panel/internal/indexers/hangar"
	"github.com/athNdev/carbon-panel/internal/indexers/modrinth"
	"github.com/athNdev/carbon-panel/internal/minecraft"
	"github.com/athNdev/carbon-panel/internal/module"
	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/internal/storageworker"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/athNdev/carbon-panel/pkg/utils"
)

type SearchModResult struct {
	ID          string   `json:"id"`
	Slug        string   `json:"slug"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	IconURL     string   `json:"icon_url"`
	Author      string   `json:"author"`
	Downloads   int64    `json:"downloads"`
	Categories  []string `json:"categories"`
	Platform    string   `json:"platform"`
	ClientSide  string   `json:"client_side,omitempty"`
	ServerSide  string   `json:"server_side,omitempty"`
	Installed   bool     `json:"installed"`
}

type ModDependencyItem struct {
	ProjectID      string `json:"project_id"`
	VersionID      string `json:"version_id,omitempty"`
	DependencyType string `json:"dependency_type"` // "required", "optional", "incompatible"
	Title          string `json:"title,omitempty"`
}

type ModVersionItem struct {
	ID            string              `json:"id"`
	VersionNumber string              `json:"version_number"`
	Name          string              `json:"name"`
	VersionType   string              `json:"version_type"`
	FileName      string              `json:"file_name"`
	DownloadURL   string              `json:"download_url"`
	FileSize      int64               `json:"file_size"`
	Dependencies  []ModDependencyItem `json:"dependencies"`
}

type InstallModItem struct {
	Name        string `json:"name"`
	FileName    string `json:"file_name"`
	DownloadURL string `json:"download_url"`
}

// UnmarshalJSON accepts the canonical snake_case keys as well as the
// camelCase / no-underscore aliases older console builds sent. The console
// once posted `filename` instead of `file_name`, which decoded to an empty
// FileName and made every install fail with "missing url or filename".
func (i *InstallModItem) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var s string
	if v, ok := raw["name"]; ok {
		if err := json.Unmarshal(v, &s); err == nil {
			i.Name = s
		}
	}
	for _, k := range []string{"file_name", "filename", "fileName"} {
		if v, ok := raw[k]; ok {
			var f string
			if err := json.Unmarshal(v, &f); err == nil && strings.TrimSpace(f) != "" {
				i.FileName = strings.TrimSpace(f)
				break
			}
		}
	}
	for _, k := range []string{"download_url", "downloadUrl", "url"} {
		if v, ok := raw[k]; ok {
			var u string
			if err := json.Unmarshal(v, &u); err == nil && strings.TrimSpace(u) != "" {
				i.DownloadURL = strings.TrimSpace(u)
				break
			}
		}
	}
	return nil
}

type InstallModsRequest struct {
	Items []InstallModItem `json:"items"`
}

type InstallModsResponse struct {
	Success   bool     `json:"success"`
	Installed []string `json:"installed"`
	Errors    []string `json:"errors,omitempty"`
	Message   string   `json:"message"`
}

// ModBrowseError carries the HTTP status and message a provider-backed browse
// operation wants to report. It is the shared failure contract between the
// legacy JSON adapter and the generated ModBrowseService: both reproduce the
// same status (or Connect code) and message instead of inventing policy twice.
type ModBrowseError struct {
	Status  int
	Message string
}

func (e *ModBrowseError) Error() string { return e.Message }

// ModSearchParams are the raw browse filters; empty loader/mc_version/side are
// resolved against the target server by search so both transports share the
// same defaulting policy.
type ModSearchParams struct {
	Query, Platform, Loader, MCVersion, Side string
}

// ModSearchOutcome is a browse page plus any provider failures that made it
// partial. An empty Warnings slice is the normal result: every provider that
// was asked answered. A non-empty slice means the page is incomplete coverage
// and must not be presented as "no matching mods".
type ModSearchOutcome struct {
	Results  []SearchModResult
	Warnings []string
}

// ModVersionParams are the raw version-lookup filters.
type ModVersionParams struct {
	Platform, Loader, MCVersion string
}

// ModInstallActor is the audit identity for an install. Both transports fill
// the same fields so activity entries are identical.
type ModInstallActor struct {
	ID, Name, IP string
}

// ModOnlineManager handles searching, fetching versions and 1-click installing mods
type ModOnlineManager struct {
	store             *storage.Store
	log               *logger.Logger
	authManager       *auth.Manager
	enforcer          *rbac.Enforcer
	storageResolver   *nodestorage.Resolver
	httpClient        *http.Client
	modrinthBaseURL   string
	curseForgeBaseURL string
	hangarBaseURL     string
}

type ModOnlineOptions struct {
	HTTPClient                                        *http.Client
	ModrinthBaseURL, CurseForgeBaseURL, HangarBaseURL string
	StorageResolver                                   *nodestorage.Resolver
	// ProviderEgressProxyURL is the explicit operator opt-in for routing this
	// manager's provider traffic (Modrinth, Hangar, CurseForge browse and
	// plugin/mod downloads) through an HTTP(S) proxy. Empty preserves the
	// historical provider client exactly, including its HTTP_PROXY and
	// HTTPS_PROXY environment behaviour. An injected HTTPClient always wins
	// over both the default and the proxy.
	ProviderEgressProxyURL string
}

// providerHTTPTimeout is the browse and install timeout the manager has always
// used for provider requests.
const providerHTTPTimeout = 20 * time.Second

// providerBaseClient is the direct provider client used when no proxy opt-in
// is configured. It keeps the historical request timeout and the
// HTTP_PROXY/HTTPS_PROXY environment behaviour, but it resolves provider hosts
// itself and tries every address (IPv4 first) so a resolved but unreachable
// IPv6 address cannot prevent a working IPv4 connection. The explicit opt-in
// below remains the only path that routes provider traffic through the
// destination-validating proxy client.
func providerBaseClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: utils.NewFamilyFallbackTransport()}
}

// providerEgressPolicyFor builds the fixed provider allowlist used by the
// opt-in proxy client. Known public provider API/download hosts cover the
// defaults, and every configured provider origin is appended so an alternate or
// self-hosted endpoint keeps working. Private dials are permitted only when a
// configured origin is itself private, mirroring minecraft.DownloadAllowsPrivate.
func providerEgressPolicyFor(origins ...string) utils.EgressPolicy {
	hosts := minecraft.ProviderDownloadHosts("")
	seen := make(map[string]struct{}, len(hosts))
	for _, host := range hosts {
		seen[host] = struct{}{}
	}
	allowPrivate := false
	for _, origin := range origins {
		origin = strings.TrimSpace(origin)
		if origin == "" {
			continue
		}
		if minecraft.DownloadAllowsPrivate(origin) {
			allowPrivate = true
		}
		for _, host := range minecraft.ProviderDownloadHosts(origin) {
			if _, ok := seen[host]; ok {
				continue
			}
			seen[host] = struct{}{}
			hosts = append(hosts, host)
		}
	}
	return utils.ProviderEgressPolicy(allowPrivate, hosts...)
}

// newProviderEgressClient builds the explicit-proxy variant of the provider
// client. Every destination still passes the provider EgressPolicy before the
// proxy endpoint is returned to the transport.
func newProviderEgressClient(timeout time.Duration, proxyURL string, origins ...string) (*http.Client, error) {
	return utils.NewSafeHTTPClientForEgressViaProxy(timeout, providerEgressPolicyFor(origins...), proxyURL)
}

// providerEgressErrorTransport fails every request with the construction error.
// When an operator opted into a proxy that cannot be built, provider traffic
// fails closed instead of silently reverting to direct egress.
type providerEgressErrorTransport struct{ err error }

func (t providerEgressErrorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, t.err
}

func NewModOnlineManager(store *storage.Store, log *logger.Logger, authManager *auth.Manager, enforcer *rbac.Enforcer, options ...ModOnlineOptions) *ModOnlineManager {
	var option ModOnlineOptions
	if len(options) > 0 {
		option = options[0]
	}
	client := option.HTTPClient
	if client == nil {
		client = providerBaseClient(providerHTTPTimeout)
		if proxyURL := strings.TrimSpace(option.ProviderEgressProxyURL); proxyURL != "" {
			proxyClient, err := newProviderEgressClient(providerHTTPTimeout, proxyURL,
				option.ModrinthBaseURL, option.CurseForgeBaseURL, option.HangarBaseURL)
			if err != nil {
				// The error never contains the raw proxy URL, which may carry
				// credentials. Refuse provider requests rather than bypass the
				// operator's explicit proxy with direct egress.
				if log != nil {
					log.Error("provider egress proxy is unusable; provider requests fail closed: %v", err)
				}
				client = &http.Client{Timeout: providerHTTPTimeout, Transport: providerEgressErrorTransport{err: err}}
			} else {
				client = proxyClient
			}
		}
	}
	return &ModOnlineManager{
		store:             store,
		log:               log,
		authManager:       authManager,
		enforcer:          enforcer,
		storageResolver:   option.StorageResolver,
		httpClient:        indexers.ProtectCredentialsOnRedirect(client),
		modrinthBaseURL:   option.ModrinthBaseURL,
		curseForgeBaseURL: option.CurseForgeBaseURL,
		hangarBaseURL:     option.HangarBaseURL,
	}
}

func (m *ModOnlineManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Path parsing: /api/v1/servers/{id}/mods/...
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/servers/")
	parts := strings.Split(path, "/")
	if len(parts) < 3 || parts[1] != "mods" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	serverID := parts[0]
	action := parts[2]

	// Authorize on the server in the path. The global catalog uses the
	// sentinel "none" and is checked against the global object. A missing
	// enforcer or auth manager now denies instead of defaulting to allow.
	objectID := serverID
	if serverID == "none" || serverID == "" {
		objectID = "*"
	}
	rbacAction := rbac.ActionRead
	if r.Method == http.MethodPost {
		rbacAction = rbac.ActionCreate
	}
	if err := requireRequestObject(r, m.authManager, m.enforcer, rbac.ResourceMods, rbacAction, objectID); err != nil {
		writePolicyError(w, err)
		return
	}

	if m.store == nil {
		http.Error(w, "store not initialized", http.StatusInternalServerError)
		return
	}

	var server *storage.Server
	if serverID != "none" && serverID != "" {
		s, err := m.store.GetServer(r.Context(), serverID)
		if err != nil {
			http.Error(w, "server not found", http.StatusNotFound)
			return
		}
		server = s
	}

	switch {
	case action == "search" && r.Method == http.MethodGet:
		m.handleSearch(w, r, server)
	case action == "install" && r.Method == http.MethodPost:
		if server == nil {
			http.Error(w, "cannot install mods without a target server", http.StatusBadRequest)
			return
		}
		m.handleInstall(w, r, server)
	case len(parts) >= 4 && parts[3] == "versions" && r.Method == http.MethodGet:
		slug := parts[2]
		m.handleVersions(w, r, server, slug)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func normalizeLoaderName(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimPrefix(s, "mod_loader_")
	s = strings.ReplaceAll(s, "_", "-")
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.Trim(s, "-")
	switch {
	case strings.Contains(s, "neoforge"):
		return "neoforge"
	case strings.Contains(s, "forge") || strings.Contains(s, "curseforge"):
		return "forge"
	case s == "fabric-quilt" || s == "quilt-fabric":
		return "fabric"
	case strings.Contains(s, "quilt"):
		return "quilt"
	case strings.Contains(s, "fabric"):
		return "fabric"
	case strings.Contains(s, "papermc"):
		return "paper"
	default:
		return s
	}
}

// pluginLoader reports whether a normalized loader name belongs to the
// Bukkit/Paper plugin family. It reuses the loader table in
// minecraft.GetModLoaderInfo (a loader is plugin-capable exactly when its
// content directory is "plugins") so classification cannot drift from the
// install path's directory resolution or the proto supports_plugins flag.
func pluginLoader(loader string) bool {
	return minecraft.GetModLoaderInfo(storage.ModLoader(loader)).ModsDirectory == "plugins"
}

// modrinthPluginLoader maps a normalized plugin-loader name to the Modrinth
// loader facet used for plugin search. Modrinth lists plugin projects under
// their Bukkit/Paper loader, so Paper-API-compatible server software such as
// Pufferfish, Glowstone, Purpur, Spigot and Bukkit must ask for the same
// "paper" facet as Paper; a server-software-specific facet (for example
// "pufferfish") matches no projects and would hide plugins the hardcoded-paper
// baseline returned. Folia is a first-class Modrinth loader, so it keeps its
// own facet.
func modrinthPluginLoader(loader string) string {
	if strings.EqualFold(strings.TrimSpace(loader), "folia") {
		return "folia"
	}
	return "paper"
}

func (m *ModOnlineManager) handleSearch(w http.ResponseWriter, r *http.Request, server *storage.Server) {
	outcome, err := m.Search(r.Context(), server, ModSearchParams{
		Query:     r.URL.Query().Get("query"),
		Platform:  r.URL.Query().Get("platform"),
		Loader:    r.URL.Query().Get("loader"),
		MCVersion: r.URL.Query().Get("mc_version"),
		Side:      r.URL.Query().Get("side"),
	})
	if err != nil {
		writeModBrowseError(w, err)
		return
	}
	warnings := outcome.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results":  outcome.Results,
		"count":    len(outcome.Results),
		"warnings": warnings,
	})
}

// Search is the shared mod browse operation. Both the legacy JSON adapter and
// the generated ModBrowseService call it; provider selection, credential
// resolution and side filtering live here so the two transports cannot drift.
// A provider outage is never collapsed into an empty successful page: partial
// coverage returns results plus warnings, and a total outage returns a
// redacted unavailable error.
func (m *ModOnlineManager) Search(ctx context.Context, server *storage.Server, p ModSearchParams) (ModSearchOutcome, error) {
	platform := strings.ToLower(p.Platform)
	if platform == "" {
		platform = "modrinth"
	}

	loader := normalizeLoaderName(p.Loader)
	if loader == "" && server != nil {
		loader = normalizeLoaderName(string(server.ModLoader))
	}
	mcVersion := strings.TrimSpace(p.MCVersion)
	if mcVersion == "" && server != nil {
		mcVersion = strings.TrimSpace(server.MCVersion)
	}
	side := strings.ToLower(strings.TrimSpace(p.Side))
	if side == "" && server != nil && server.ID != "" && server.ID != "none" {
		side = "server"
	}

	installedMods := installedModJars(ctx, m.store, server, m.storageResolver)

	globalSettings, _, _ := m.store.GetGlobalSettings(ctx)

	var outcome ModSearchOutcome

	if platform == "curseforge" {
		apiKey := ""
		if server != nil && server.ID != "" && server.ID != "none" {
			if sCfg, err := m.store.GetServerConfig(ctx, server.ID); err == nil && sCfg != nil && sCfg.CFAPIKey != nil && *sCfg.CFAPIKey != "" {
				apiKey = *sCfg.CFAPIKey
			}
		}
		if apiKey == "" && globalSettings != nil && globalSettings.CFAPIKey != nil {
			apiKey = *globalSettings.CFAPIKey
		}
		results, err := m.searchCurseForge(ctx, apiKey, p.Query, loader, mcVersion, installedMods)
		if err != nil {
			return ModSearchOutcome{}, modProviderUnavailable([]string{
				indexers.ProviderFailureSummary("curseforge", err),
			})
		}
		outcome.Results = results
	} else if pluginLoader(loader) {
		// Plugin-capable loaders browse plugin sources: Hangar (the native
		// Bukkit/Paper index) merged with Modrinth's plugin catalog. Both
		// result sets keep their own platform label so versions and installs
		// route back to the source they came from.
		token := ""
		ua := "CarbonPanel/1.0 (CarbonPanel-admin)"
		if globalSettings != nil {
			if globalSettings.ModrinthToken != nil && *globalSettings.ModrinthToken != "" {
				token = *globalSettings.ModrinthToken
			}
			if globalSettings.ModrinthUserAgent != nil && *globalSettings.ModrinthUserAgent != "" {
				ua = *globalSettings.ModrinthUserAgent
			}
		}
		var pages [][]SearchModResult
		if results, err := m.searchHangar(ctx, ua, p.Query, loader, mcVersion, installedMods); err != nil {
			outcome.Warnings = append(outcome.Warnings, indexers.ProviderFailureSummary("hangar", err))
		} else {
			pages = append(pages, results)
		}
		if results, err := m.searchModrinthType(ctx, token, ua, "plugin", p.Query, modrinthPluginLoader(loader), mcVersion, installedMods); err != nil {
			outcome.Warnings = append(outcome.Warnings, indexers.ProviderFailureSummary("modrinth", err))
		} else {
			pages = append(pages, results)
		}
		if len(pages) == 0 {
			return ModSearchOutcome{}, modProviderUnavailable(outcome.Warnings)
		}
		outcome.Results = indexers.MergeLabeledResults(func(r SearchModResult) string {
			if r.Title != "" {
				return r.Title
			}
			return r.Slug
		}, pages...)
	} else {
		// Modrinth
		token := ""
		ua := "CarbonPanel/1.0 (CarbonPanel-admin)"
		if globalSettings != nil {
			if globalSettings.ModrinthToken != nil && *globalSettings.ModrinthToken != "" {
				token = *globalSettings.ModrinthToken
			}
			if globalSettings.ModrinthUserAgent != nil && *globalSettings.ModrinthUserAgent != "" {
				ua = *globalSettings.ModrinthUserAgent
			}
		}
		results, err := m.searchModrinth(ctx, token, ua, p.Query, loader, mcVersion, installedMods)
		if err != nil {
			return ModSearchOutcome{}, modProviderUnavailable([]string{
				indexers.ProviderFailureSummary("modrinth", err),
			})
		}
		outcome.Results = results
	}

	// Apply side filter if requested (e.g. side=server)
	if side == "server" {
		var serverResults []SearchModResult
		for _, res := range outcome.Results {
			if res.ServerSide == "unsupported" {
				continue
			}
			serverResults = append(serverResults, res)
		}
		outcome.Results = serverResults
	}

	return outcome, nil
}

// modProviderUnavailable builds the redacted total-outage error. Provider
// summaries contain only names, classified kinds and HTTP statuses; no search
// term, URL, credential or response body reaches the response.
func modProviderUnavailable(warnings []string) *ModBrowseError {
	return &ModBrowseError{
		Status:  http.StatusBadGateway,
		Message: fmt.Sprintf("%s no mod provider responded (%s)", indexers.ProviderSearchUnavailablePrefix, strings.Join(warnings, "; ")),
	}
}

func (m *ModOnlineManager) searchModrinth(ctx context.Context, token, ua, query, loader, mcVersion string, installed map[string]bool) ([]SearchModResult, error) {
	return m.searchModrinthType(ctx, token, ua, "mod", query, loader, mcVersion, installed)
}

// searchModrinthType narrows Modrinth to a project type. The plugin path passes
// project type "plugin" with a Paper-family loader facet normalized by
// modrinthPluginLoader, so Paper-family servers do not wade through
// fabric/forge mods; the default mod path passes the mod loader unchanged.
func (m *ModOnlineManager) searchModrinthType(ctx context.Context, token, ua, projectType, query, loader, mcVersion string, installed map[string]bool) ([]SearchModResult, error) {
	if loader == "vanilla" {
		loader = ""
	}
	provider := m.modrinthClient(token, ua)
	mrResp, err := provider.Search(ctx, modrinth.SearchOptions{ProjectType: projectType, Query: query, Loader: loader, GameVersion: mcVersion, Limit: 25})
	if err != nil {
		return nil, err
	}
	var results []SearchModResult
	for _, hit := range mrResp.Hits {
		results = append(results, SearchModResult{
			ID:          hit.ProjectID,
			Slug:        hit.Slug,
			Title:       hit.Title,
			Description: hit.Description,
			IconURL:     hit.IconURL,
			Author:      hit.Author,
			Downloads:   hit.Downloads,
			Categories:  hit.Categories,
			Platform:    "modrinth",
			ClientSide:  hit.ClientSide,
			ServerSide:  hit.ServerSide,
			Installed:   jarNameMatchesSlug(installed, hit.Slug),
		})
	}

	return results, nil
}

// searchHangar queries the Hangar plugin indexer for the requested plugin
// platform. It returns the provider error instead of an empty page so callers
// can distinguish "no plugins matched" from "Hangar is down".
func (m *ModOnlineManager) searchHangar(ctx context.Context, ua, query, platform, mcVersion string, installed map[string]bool) ([]SearchModResult, error) {
	pluginResults, err := m.hangarIndexer(ua).SearchPlugins(ctx, query, mcVersion, platform, 25)
	if err != nil {
		if m.log != nil {
			m.log.Warn("%s", indexers.ProviderFailureSummary("hangar", err))
		}
		return nil, err
	}
	results := make([]SearchModResult, 0, len(pluginResults))
	for _, p := range pluginResults {
		results = append(results, SearchModResult{
			ID:          p.ID,
			Slug:        p.Slug,
			Title:       p.Name,
			Description: p.Summary,
			IconURL:     p.IconURL,
			Author:      p.Author,
			Downloads:   p.DownloadCount,
			Categories:  p.Platforms,
			Platform:    p.Indexer,
			Installed:   jarNameMatchesSlug(installed, p.Slug),
		})
	}
	return results, nil
}

// hangarIndexer builds the Hangar plugin indexer on the manager's provider
// client so the opt-in egress proxy, redirect policy, configured User-Agent
// and transport cover both the default and custom-base Hangar paths. An
// explicit base URL (self-hosted proxies, tests) still wins.
func (m *ModOnlineManager) hangarIndexer(ua string) indexers.PluginIndexer {
	return hangar.NewClientWithOptions(nil, hangar.Options{BaseURL: m.hangarBaseURL, UserAgent: ua, HTTPClient: m.httpClient})
}

// jarNameMatchesSlug reports whether any installed jar name contains the
// project slug — the loose installed-state heuristic the browse UI has always
// used (a slug rarely appears inside an unrelated jar name).
func jarNameMatchesSlug(installed map[string]bool, slug string) bool {
	lowerSlug := strings.ToLower(slug)
	for k := range installed {
		if strings.Contains(k, lowerSlug) {
			return true
		}
	}
	return false
}

func (m *ModOnlineManager) searchCurseForge(ctx context.Context, apiKey, query, loader, mcVersion string, installed map[string]bool) ([]SearchModResult, error) {
	provider := m.curseForgeClient(apiKey)
	options := fuego.SearchOptions{ClassID: 6, Query: query, GameVersion: mcVersion, ModLoader: curseForgeLoader(loader), PageSize: 25}
	response, err := provider.Search(ctx, options)
	if err != nil {
		if mcVersion == "" || ctx.Err() != nil {
			return nil, err
		}
		// The required version-filtered request failed. The unfiltered retry
		// is a fallback for that failure, so it must also fail before the
		// browse reports a provider outage.
		options.GameVersion = ""
		response, err = provider.Search(ctx, options)
		if err != nil {
			return nil, err
		}
	} else if len(response.Data) == 0 && mcVersion != "" && ctx.Err() == nil {
		// The filtered request succeeded with no matches. The unfiltered
		// retry only widens the page; if it fails, keep the valid empty
		// success instead of turning the optional retry into an outage.
		options.GameVersion = ""
		retryResponse, retryErr := provider.Search(ctx, options)
		if retryErr == nil {
			response = retryResponse
		}
	}

	var results []SearchModResult
	for _, mod := range response.Data {
		author := ""
		if len(mod.Authors) > 0 {
			author = mod.Authors[0].Name
		}
		var cats []string
		for _, c := range mod.Categories {
			cats = append(cats, c.Name)
		}

		results = append(results, SearchModResult{
			ID:          fmt.Sprintf("%d", mod.ID),
			Slug:        mod.Slug,
			Title:       mod.Name,
			Description: mod.Summary,
			IconURL:     mod.Logo.ThumbnailURL,
			Author:      author,
			Downloads:   int64(mod.DownloadCount),
			Categories:  cats,
			Platform:    "curseforge",
			Installed:   jarNameMatchesSlug(installed, mod.Slug),
		})
	}

	return results, nil
}

func (m *ModOnlineManager) handleVersions(w http.ResponseWriter, r *http.Request, server *storage.Server, slug string) {
	versions, browseErr := m.Versions(r.Context(), server, slug, ModVersionParams{
		Platform:  r.URL.Query().Get("platform"),
		Loader:    r.URL.Query().Get("loader"),
		MCVersion: r.URL.Query().Get("mc_version"),
	})
	if browseErr != nil {
		writeModBrowseError(w, browseErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"versions": versions,
		"count":    len(versions),
	})
}

// Versions is the shared version-lookup operation. Provider selection, default
// resolution, file/dependency mapping and provider error mapping are identical
// for the legacy JSON adapter and the generated ModBrowseService.
func (m *ModOnlineManager) Versions(ctx context.Context, server *storage.Server, slug string, p ModVersionParams) ([]ModVersionItem, *ModBrowseError) {
	platform := strings.ToLower(strings.TrimSpace(p.Platform))
	explicitProvider := platform == "hangar" || platform == "modrinth" || platform == "curseforge"
	if platform == "" {
		platform = "modrinth"
	}

	loader := normalizeLoaderName(p.Loader)
	if loader == "" && server != nil {
		loader = normalizeLoaderName(string(server.ModLoader))
	}
	mcVersion := strings.TrimSpace(p.MCVersion)
	if mcVersion == "" && server != nil {
		mcVersion = strings.TrimSpace(server.MCVersion)
	}

	globalSettings, _, _ := m.store.GetGlobalSettings(ctx)

	if platform == "curseforge" {
		apiKey := ""
		if server != nil && server.ID != "" && server.ID != "none" {
			if sCfg, err := m.store.GetServerConfig(ctx, server.ID); err == nil && sCfg != nil && sCfg.CFAPIKey != nil && *sCfg.CFAPIKey != "" {
				apiKey = *sCfg.CFAPIKey
			}
		}
		if apiKey == "" && globalSettings != nil && globalSettings.CFAPIKey != nil {
			apiKey = *globalSettings.CFAPIKey
		}
		return m.curseForgeVersions(ctx, apiKey, slug, loader, mcVersion)
	}

	token := ""
	ua := "CarbonPanel/1.0 (CarbonPanel-admin)"
	if globalSettings != nil {
		if globalSettings.ModrinthToken != nil && *globalSettings.ModrinthToken != "" {
			token = *globalSettings.ModrinthToken
		}
		if globalSettings.ModrinthUserAgent != nil && *globalSettings.ModrinthUserAgent != "" {
			ua = *globalSettings.ModrinthUserAgent
		}
	}

	// Plugin searches merge Hangar and Modrinth, so a slug may belong to
	// either index. The plugin-native index is tried first only when the
	// caller did not select a provider. An explicit provider pins the lookup
	// and reports its own misses instead of falling back to the other index.
	if explicitProvider {
		switch platform {
		case "hangar":
			return m.hangarVersions(ctx, ua, slug, loader, mcVersion)
		case "modrinth":
			return m.modrinthVersions(ctx, token, ua, slug, loader, mcVersion)
		}
	}
	if pluginLoader(loader) {
		versions, browseErr := m.hangarVersions(ctx, ua, slug, loader, mcVersion)
		if browseErr == nil && len(versions) > 0 {
			return versions, nil
		}
	}
	return m.modrinthVersions(ctx, token, ua, slug, loader, mcVersion)
}

// handleModrinthVersions is the legacy JSON adapter kept for callers that use
// the HTTP form directly; the policy lives in modrinthVersions.
func (m *ModOnlineManager) handleModrinthVersions(w http.ResponseWriter, r *http.Request, token, ua, slug, loader, mcVersion string) {
	versions, browseErr := m.modrinthVersions(r.Context(), token, ua, slug, loader, mcVersion)
	if browseErr != nil {
		writeModBrowseError(w, browseErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"versions": versions,
		"count":    len(versions),
	})
}

func (m *ModOnlineManager) modrinthVersions(ctx context.Context, token, ua, slug, loader, mcVersion string) ([]ModVersionItem, *ModBrowseError) {
	provider := m.modrinthClient(token, ua)
	rawVersions, err := provider.GetVersions(ctx, slug, loader, mcVersion)
	if err != nil {
		var providerErr *indexers.IndexerError
		if errors.As(err, &providerErr) && providerErr.StatusCode != 0 {
			return nil, &ModBrowseError{Status: providerErr.StatusCode, Message: fmt.Sprintf("modrinth returned %d", providerErr.StatusCode)}
		} else if errors.As(err, &providerErr) && providerErr.Kind == indexers.ErrDecode {
			return nil, &ModBrowseError{Status: http.StatusInternalServerError, Message: "failed to parse versions"}
		}
		return nil, &ModBrowseError{Status: http.StatusBadGateway, Message: fmt.Sprintf("failed to fetch versions: %v", err)}
	}
	var versions []ModVersionItem
	for _, v := range rawVersions {
		if len(v.Files) == 0 {
			continue
		}

		selectedFile := v.Files[0]
		for _, f := range v.Files {
			if f.Primary {
				selectedFile = f
				break
			}
		}

		var deps []ModDependencyItem
		for _, d := range v.Dependencies {
			pID := ""
			if d.ProjectID != nil {
				pID = *d.ProjectID
			}
			vID := ""
			if d.VersionID != nil {
				vID = *d.VersionID
			}
			deps = append(deps, ModDependencyItem{
				ProjectID:      pID,
				VersionID:      vID,
				DependencyType: d.DependencyType,
			})
		}

		versions = append(versions, ModVersionItem{
			ID:            v.ID,
			VersionNumber: v.VersionNumber,
			Name:          v.Name,
			VersionType:   v.VersionType,
			FileName:      selectedFile.Filename,
			DownloadURL:   selectedFile.URL,
			FileSize:      selectedFile.Size,
			Dependencies:  deps,
		})
	}

	m.enrichModrinthDependencyTitles(ctx, token, ua, versions)

	return versions, nil
}

// hangarVersions resolves a plugin's versions through the Hangar plugin index
// and maps them onto the browse version items. An empty author is fine: the
// client resolves the project namespace from the slug.
func (m *ModOnlineManager) hangarVersions(ctx context.Context, ua, slug, platform, mcVersion string) ([]ModVersionItem, *ModBrowseError) {
	pluginVersions, err := m.hangarIndexer(ua).PluginVersions(ctx, "", slug, mcVersion, platform)
	if err != nil {
		var providerErr *indexers.IndexerError
		if errors.As(err, &providerErr) && providerErr.StatusCode != 0 {
			return nil, &ModBrowseError{Status: providerErr.StatusCode, Message: fmt.Sprintf("hangar returned %d", providerErr.StatusCode)}
		} else if errors.As(err, &providerErr) && providerErr.Kind == indexers.ErrDecode {
			return nil, &ModBrowseError{Status: http.StatusInternalServerError, Message: "failed to parse versions"}
		}
		return nil, &ModBrowseError{Status: http.StatusBadGateway, Message: fmt.Sprintf("failed to fetch versions: %v", err)}
	}
	versions := make([]ModVersionItem, 0, len(pluginVersions))
	for _, v := range pluginVersions {
		deps := make([]ModDependencyItem, 0, len(v.Dependencies))
		for _, d := range v.Dependencies {
			deps = append(deps, ModDependencyItem{
				ProjectID:      d.ProjectID,
				DependencyType: d.DependencyType,
				Title:          d.Name,
			})
		}
		versions = append(versions, ModVersionItem{
			ID:            v.ID,
			VersionNumber: v.VersionNumber,
			Name:          v.VersionNumber,
			VersionType:   v.VersionType,
			FileName:      v.FileName,
			DownloadURL:   v.DownloadURL,
			FileSize:      v.Size,
			Dependencies:  deps,
		})
	}
	return versions, nil
}

func (m *ModOnlineManager) resolveCurseForgeSlug(ctx context.Context, apiKey, slug string) string {
	if strings.TrimSpace(slug) == "" {
		return ""
	}
	id, err := m.curseForgeClient(apiKey).ResolveSlug(ctx, slug)
	if err != nil || id == 0 {
		return ""
	}
	return strconv.Itoa(id)
}

func (m *ModOnlineManager) curseForgeClient(apiKey string) *fuego.Client {
	options := []fuego.Option{fuego.WithHTTPClient(m.httpClient), fuego.WithUserAgent("CarbonPanel/1.0 (CarbonPanel-admin)")}
	if m.curseForgeBaseURL != "" {
		options = append(options, fuego.WithBaseURL(m.curseForgeBaseURL))
	}
	return fuego.NewClient(apiKey, nil, options...)
}

func curseForgeLoader(loader string) fuego.ModLoaderType {
	switch loader {
	case "forge":
		return fuego.ModLoaderForge
	case "fabric":
		return fuego.ModLoaderFabric
	case "quilt":
		return fuego.ModLoaderQuilt
	case "neoforge":
		return fuego.ModLoaderNeoForge
	}
	return fuego.ModLoaderAny
}

// handleCurseForgeVersions is the legacy JSON adapter kept for callers that use
// the HTTP form directly; the policy lives in curseForgeVersions.
func (m *ModOnlineManager) handleCurseForgeVersions(w http.ResponseWriter, r *http.Request, apiKey, modID, loader, mcVersion string) {
	versions, browseErr := m.curseForgeVersions(r.Context(), apiKey, modID, loader, mcVersion)
	if browseErr != nil {
		writeModBrowseError(w, browseErr)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"versions": versions,
		"count":    len(versions),
	})
}

func (m *ModOnlineManager) curseForgeVersions(ctx context.Context, apiKey, modID, loader, mcVersion string) ([]ModVersionItem, *ModBrowseError) {
	// If modID is a slug (contains non-digits), resolve to numeric ID
	if _, err := strconv.Atoi(modID); err != nil {
		if resolved := m.resolveCurseForgeSlug(ctx, apiKey, modID); resolved != "" {
			modID = resolved
		}
	}

	id, err := strconv.Atoi(modID)
	if err != nil {
		return nil, &ModBrowseError{Status: http.StatusNotFound, Message: "CurseForge project not found"}
	}
	provider := m.curseForgeClient(apiKey)
	files, err := provider.GetFiles(ctx, id, fuego.FilesOptions{PageSize: 50, GameVersion: mcVersion, ModLoader: curseForgeLoader(loader)})
	var providerErr *indexers.IndexerError
	if err != nil && ctx.Err() == nil && (!errors.As(err, &providerErr) || providerErr.Kind != indexers.ErrDecode) {
		files, err = provider.GetFiles(ctx, id, fuego.FilesOptions{PageSize: 50})
	}
	if err != nil {
		status := http.StatusBadGateway
		if errors.As(err, &providerErr) {
			if providerErr.StatusCode > 0 {
				status = providerErr.StatusCode
			}
			if providerErr.Kind == indexers.ErrDecode {
				status = http.StatusInternalServerError
			}
		}
		return nil, &ModBrowseError{Status: status, Message: fmt.Sprintf("failed to fetch curseforge files: %v", err)}
	}

	var versions []ModVersionItem
	for _, f := range files {
		// Filter by mcVersion / loader if gameVersions present
		if len(f.GameVersions) > 0 {
			if mcVersion != "" {
				mcMatch := false
				for _, gv := range f.GameVersions {
					if gv == mcVersion || strings.HasPrefix(gv, mcVersion) {
						mcMatch = true
						break
					}
				}
				if !mcMatch {
					continue
				}
			}
			if loader != "" && loader != "vanilla" {
				loaderMatch := false
				for _, gv := range f.GameVersions {
					if strings.EqualFold(gv, loader) {
						loaderMatch = true
						break
					}
				}
				if !loaderMatch {
					continue
				}
			}
		}

		vType := "release"
		switch f.ReleaseType {
		case 2:
			vType = "beta"
		case 3:
			vType = "alpha"
		}

		downloadURL := f.DownloadURL

		versions = append(versions, ModVersionItem{
			ID:            fmt.Sprintf("%d", f.ID),
			VersionNumber: f.DisplayName,
			Name:          f.DisplayName,
			VersionType:   vType,
			FileName:      f.FileName,
			DownloadURL:   downloadURL,
			FileSize:      f.FileLength,
			Dependencies:  curseForgeModDependencies(f.Dependencies),
		})
	}

	// If strict gameVersion filtering was too restrictive, fallback to returning all files
	if len(versions) == 0 && len(files) > 0 {
		for _, f := range files {
			vType := "release"
			switch f.ReleaseType {
			case 2:
				vType = "beta"
			case 3:
				vType = "alpha"
			}
			downloadURL := f.DownloadURL
			versions = append(versions, ModVersionItem{
				ID:            fmt.Sprintf("%d", f.ID),
				VersionNumber: f.DisplayName,
				Name:          f.DisplayName,
				VersionType:   vType,
				FileName:      f.FileName,
				DownloadURL:   downloadURL,
				FileSize:      f.FileLength,
				Dependencies:  curseForgeModDependencies(f.Dependencies),
			})
		}
	}

	m.enrichCurseForgeDependencyTitles(ctx, apiKey, versions)

	return versions, nil
}

func curseForgeModDependencies(dependencies []fuego.Dependency) []ModDependencyItem {
	var items []ModDependencyItem
	for _, dependency := range dependencies {
		kind := "optional"
		switch dependency.RelationType {
		case 3: // RequiredDependency
			kind = "required"
		case 5: // Incompatible
			kind = "incompatible"
		}
		items = append(items, ModDependencyItem{
			ProjectID:      strconv.Itoa(dependency.ModID),
			DependencyType: kind,
		})
	}
	return items
}

// auditModInstall records an online mod install in the Activity tab, failures
// included. A failed install used to surface only as a toast, leaving no
// trace of what was tried and why it failed.
func (m *ModOnlineManager) auditModInstall(server *storage.Server, success bool, installed, errs []string, actor ModInstallActor) {
	if m.store == nil || server == nil {
		return
	}
	actorID, actorName := actor.ID, actor.Name
	props, _ := json.Marshal(map[string]any{
		"success":   success,
		"installed": installed,
		"errors":    errs,
	})
	if err := activity.Log(m.store.DB(), activity.Entry{
		ActorID:    actorID,
		ActorName:  actorName,
		IP:         actor.IP,
		Event:      activity.EventModInstall,
		SubjectTyp: "server",
		SubjectID:  server.ID,
		Properties: string(props),
	}); err != nil {
		m.log.Error("Audit log failed for %s: %v", activity.EventModInstall, err)
	}
}

func (m *ModOnlineManager) handleInstall(w http.ResponseWriter, r *http.Request, server *storage.Server) {
	var req InstallModsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	actor := ModInstallActor{IP: r.RemoteAddr}
	if m.authManager != nil {
		if user, err := m.authManager.AuthenticateFromHeader(r.Context(), r.Header.Get("Authorization")); err == nil && user != nil {
			actor.ID, actor.Name = user.ID, user.Username
		}
	}

	resp, browseErr := m.Install(r.Context(), server, req.Items, actor)
	if browseErr != nil {
		writeModBrowseError(w, browseErr)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// Install is the shared one-click install operation. Filename confinement,
// per-item error aggregation, audit logging and message formatting are shared
// by the legacy JSON adapter and the generated ModBrowseService.
func (m *ModOnlineManager) Install(ctx context.Context, server *storage.Server, items []InstallModItem, actor ModInstallActor) (InstallModsResponse, *ModBrowseError) {
	if server == nil {
		return InstallModsResponse{}, &ModBrowseError{Status: http.StatusBadRequest, Message: "cannot install mods without a target server"}
	}
	dataWrite, err := module.TryBeginServerDataWrite(server.ID)
	if err != nil {
		return InstallModsResponse{}, &ModBrowseError{Status: http.StatusConflict, Message: err.Error()}
	}
	defer dataWrite.Release()

	info, transport, err := serverStorageNode(ctx, m.store, server)
	if err != nil {
		m.log.Error("mod install storage: %v", err)
		return InstallModsResponse{}, &ModBrowseError{Status: http.StatusInternalServerError, Message: "failed to resolve mods directory"}
	}

	// A transport-only node's data root exists only on the node. Open it
	// through the resolver and address the mods directory relative to that
	// root; never create or open a controller-side copy of the node path.
	var modsStore nodestorage.Accessor
	var modsPrefix string
	if transport {
		modsPrefix = minecraft.GetModsPath("", server.ModLoader)
		if modsPrefix == "" {
			return InstallModsResponse{}, &ModBrowseError{Status: http.StatusBadRequest, Message: "server does not support mods"}
		}
		modsStore, err = m.storageResolver.ForNode(ctx, info, server.DataPath)
		if err != nil {
			if nodestorage.IsUnavailable(err) {
				m.log.Error("mod install refused: %v", err)
				return InstallModsResponse{}, &ModBrowseError{Status: http.StatusServiceUnavailable, Message: "node storage is not available"}
			}
			m.log.Error("mod install storage: %v", err)
			return InstallModsResponse{}, &ModBrowseError{Status: http.StatusInternalServerError, Message: fmt.Sprintf("failed to open mods directory: %v", err)}
		}
	} else {
		modsDir, err := modsDirectory(ctx, m.store, server, true, m.storageResolver)
		if err != nil {
			if nodestorage.IsUnavailable(err) {
				m.log.Error("mod install refused: %v", err)
				return InstallModsResponse{}, &ModBrowseError{Status: http.StatusServiceUnavailable, Message: "node storage is not available"}
			}
			m.log.Error("mod install storage: %v", err)
			return InstallModsResponse{}, &ModBrowseError{Status: http.StatusInternalServerError, Message: "failed to resolve mods directory"}
		}
		if modsDir == "" {
			return InstallModsResponse{}, &ModBrowseError{Status: http.StatusBadRequest, Message: "server does not support mods"}
		}
		// modsDirectory resolves through minecraft.GetModsPath, so Paper-family
		// loaders already land on <dataRoot>/plugins: the same handler serves
		// mods and plugins by loader, and the filename/size checks below apply
		// unchanged to plugin jars.

		if err := os.MkdirAll(modsDir, 0755); err != nil {
			return InstallModsResponse{}, &ModBrowseError{Status: http.StatusInternalServerError, Message: fmt.Sprintf("failed to create mods directory: %v", err)}
		}
		modsStore, err = nodestorage.NewLocal(modsDir)
		if err != nil {
			return InstallModsResponse{}, &ModBrowseError{Status: http.StatusInternalServerError, Message: fmt.Sprintf("failed to open mods directory: %v", err)}
		}
	}

	if len(items) == 0 {
		_ = modsStore.Close()
		return InstallModsResponse{}, &ModBrowseError{Status: http.StatusBadRequest, Message: "no mods specified to install"}
	}
	defer func() {
		if closeErr := modsStore.Close(); closeErr != nil {
			m.log.Warn("closing mod install directory: %v", closeErr)
		}
	}()

	resp := InstallModsResponse{
		Success:   true,
		Installed: make([]string, 0),
		Errors:    make([]string, 0),
	}

	policy := providerEgressPolicyFor(m.modrinthBaseURL, m.curseForgeBaseURL, m.hangarBaseURL)
	defaultHosts := make(map[string]string)
	for _, h := range minecraft.ProviderDownloadHosts("") {
		norm := strings.ToLower(strings.Trim(h, "."))
		defaultHosts[norm] = norm
	}
	type allowedOrigin struct {
		scheme        string
		hostname      string
		effectivePort string
		hostHeader    string
	}
	customOrigins := make([]allowedOrigin, 0, 3)
	for _, raw := range []string{m.modrinthBaseURL, m.curseForgeBaseURL, m.hangarBaseURL} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		parsedOrigin, parseErr := url.Parse(raw)
		if parseErr != nil || parsedOrigin.Hostname() == "" {
			continue
		}
		s := strings.ToLower(parsedOrigin.Scheme)
		if s != "http" && s != "https" {
			continue
		}
		hn := strings.ToLower(strings.Trim(parsedOrigin.Hostname(), "."))
		port := parsedOrigin.Port()
		eff := port
		hostHeader := hn
		if strings.Contains(hn, ":") {
			hostHeader = "[" + hn + "]"
		}
		if eff == "" {
			if s == "https" {
				eff = "443"
			} else {
				eff = "80"
			}
		} else if (s == "https" && eff != "443") || (s == "http" && eff != "80") {
			hostHeader = net.JoinHostPort(hn, eff)
		}
		customOrigins = append(customOrigins, allowedOrigin{
			scheme:        s,
			hostname:      hn,
			effectivePort: eff,
			hostHeader:    hostHeader,
		})
	}
	matchAllowedOrigin := func(u *url.URL) (string, string, bool) {
		var scheme string
		switch strings.ToLower(u.Scheme) {
		case "https":
			scheme = "https"
		case "http":
			scheme = "http"
		default:
			return "", "", false
		}
		hn := strings.ToLower(strings.Trim(u.Hostname(), "."))
		port := u.Port()
		eff := port
		defaultPort := "80"
		if scheme == "https" {
			defaultPort = "443"
		}
		if eff == "" {
			eff = defaultPort
		}
		for _, co := range customOrigins {
			if scheme == co.scheme && hn == co.hostname && eff == co.effectivePort {
				return scheme, co.hostHeader, true
			}
		}
		if eff == defaultPort {
			if canonical, ok := defaultHosts[hn]; ok {
				return scheme, canonical, true
			}
		}
		return "", "", false
	}
	downloadClient := *m.httpClient
	prevCheckRedirect := m.httpClient.CheckRedirect
	downloadClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if _, err := utils.ValidateURLForEgress(req.URL.String(), policy); err != nil {
			return err
		}
		if _, _, ok := matchAllowedOrigin(req.URL); !ok {
			return errors.New("redirect target rejected by provider egress policy: scheme, host, or port is not in the fixed allowlist")
		}
		if prevCheckRedirect != nil {
			return prevCheckRedirect(req, via)
		}
		return nil
	}

	for _, item := range items {
		if item.DownloadURL == "" || strings.TrimSpace(item.FileName) == "" {
			resp.Errors = append(resp.Errors, fmt.Sprintf("skipped %s: missing url or filename", item.Name))
			continue
		}

		// Confine the write to the mods directory even if a caller sends a
		// path with separators or traversal segments.
		fileName := filepath.Base(strings.TrimSpace(item.FileName))
		if fileName == "" || fileName == "." || fileName == string(filepath.Separator) {
			resp.Errors = append(resp.Errors, fmt.Sprintf("skipped %s: invalid filename", item.Name))
			continue
		}

		safeURL, err := utils.ValidateURLForEgress(item.DownloadURL, policy)
		if err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("skipped %s: %v", item.Name, err))
			continue
		}

		// Explicit inline scheme, host, and port allowlist barrier so both
		// runtime policy and static taint analysis confirm the target origin
		// is an allowlisted value before creating the request.
		var reqScheme string
		switch strings.ToLower(safeURL.Scheme) {
		case "https":
			reqScheme = "https"
		case "http":
			reqScheme = "http"
		default:
			resp.Errors = append(resp.Errors, fmt.Sprintf("skipped %s: unsupported url scheme", item.Name))
			continue
		}

		matchedScheme, reqHost, ok := matchAllowedOrigin(safeURL)
		if !ok || matchedScheme != reqScheme {
			resp.Errors = append(resp.Errors, fmt.Sprintf("skipped %s: host or port is not in the fixed allowlist", item.Name))
			continue
		}

		reqURL := &url.URL{
			Scheme:     reqScheme,
			Host:       reqHost,
			Path:       safeURL.Path,
			RawPath:    safeURL.RawPath,
			ForceQuery: safeURL.ForceQuery,
			RawQuery:   safeURL.RawQuery,
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL.String(), nil)
		if err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("invalid download for %s: %v", item.Name, err))
			continue
		}
		res, err := downloadClient.Do(req)
		if err != nil {
			resp.Errors = append(resp.Errors, fmt.Sprintf("failed to download %s: %v", item.Name, err))
			continue
		}

		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			resp.Errors = append(resp.Errors, fmt.Sprintf("download %s failed with HTTP %d", item.Name, res.StatusCode))
			continue
		}

		limit := res.ContentLength
		if limit <= 0 || limit > storageworker.MaxStreamBytes {
			limit = storageworker.MaxStreamBytes
		}
		target := fileName
		if modsPrefix != "" {
			target = filepath.Join(modsPrefix, fileName)
		}
		out, err := modsStore.BeginWrite(ctx, target, limit)
		if err != nil {
			res.Body.Close()
			resp.Errors = append(resp.Errors, fmt.Sprintf("failed to save %s: %v", item.Name, err))
			continue
		}

		_, copyErr := io.Copy(out, res.Body)
		res.Body.Close()
		if copyErr != nil {
			_ = out.Close()
			resp.Errors = append(resp.Errors, fmt.Sprintf("incomplete download for %s: %v", item.Name, copyErr))
			continue
		}
		if err := out.Commit(); err != nil {
			_ = out.Close()
			resp.Errors = append(resp.Errors, fmt.Sprintf("failed to publish %s: %v", item.Name, err))
			continue
		}

		resp.Installed = append(resp.Installed, fileName)
	}

	m.auditModInstall(server, resp.Success, resp.Installed, resp.Errors, actor)

	if len(resp.Installed) == 0 && len(resp.Errors) > 0 {
		resp.Success = false
		resp.Message = "Failed to install selected mods: " + strings.Join(resp.Errors, "; ")
	} else if len(resp.Errors) > 0 {
		resp.Message = fmt.Sprintf("Successfully installed %d mod(s) with %d error(s): %s.", len(resp.Installed), len(resp.Errors), strings.Join(resp.Errors, "; "))
	} else {
		resp.Message = fmt.Sprintf("Successfully installed %d mod(s).", len(resp.Installed))
	}

	return resp, nil
}

// writeModBrowseError reproduces the legacy HTTP status and message for a
// shared browse failure. The generated service maps the same type to a Connect
// code without changing the operation's policy.
func writeModBrowseError(w http.ResponseWriter, err error) {
	var browseErr *ModBrowseError
	if errors.As(err, &browseErr) {
		http.Error(w, browseErr.Message, browseErr.Status)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}
