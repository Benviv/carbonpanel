// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package packwiz

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/athNdev/carbon-panel/internal/indexers/fuego"
	"github.com/athNdev/carbon-panel/internal/indexers/modrinth"
	"github.com/athNdev/carbon-panel/internal/minecraft"
	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/logger"
	"github.com/athNdev/carbon-panel/pkg/utils"
	"github.com/google/uuid"
	toml "github.com/pelletier/go-toml/v2"
)

type PackSummary struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Author        string    `json:"author"`
	Version       string    `json:"version"`
	MCVersion     string    `json:"mc_version"`
	ModLoader     string    `json:"mod_loader"`
	LoaderVersion string    `json:"loader_version"`
	ModCount      int       `json:"mod_count"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type ModItem struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	FileName    string `json:"file_name"`
	Side        string `json:"side"` // "both", "client", "server"
	Platform    string `json:"platform"`
	ProjectID   string `json:"project_id"`
	VersionID   string `json:"version_id"`
	DownloadURL string `json:"download_url"`
	FileSize    int64  `json:"file_size"`
	Pinned      bool   `json:"pinned"`
	// Kind is one of mod, datapack, resourcepack or shaderpack. Older clients
	// can ignore it; GetPack always sets it so the Studio can render one list.
	Kind string `json:"kind,omitempty"`
	// Optional files are installed only when the user selects them. Default
	// controls whether an optional file starts enabled. OptionDescription is
	// shown next to that choice.
	Optional          bool   `json:"optional"`
	Default           bool   `json:"default"`
	OptionDescription string `json:"option_description,omitempty"`
	// Hash/HashFormat persist the mod file checksum (sha256/sha512/sha1)
	// captured at import or AddModFromURL time. Exporters reuse these
	// instead of emitting placeholder hashes.
	Hash       string `json:"hash,omitempty"`
	HashFormat string `json:"hash_format,omitempty"`
	// SHA512 is kept separately because Modrinth supplies it and mrpack
	// exports require it.
	SHA512 string `json:"sha512,omitempty"`
}

// Content kinds match both the packwiz category folders and the Modrinth
// project types. The Studio exposes one manager per kind.
const (
	ContentKindMod          = "mod"
	ContentKindDatapack     = "datapack"
	ContentKindResourcePack = "resourcepack"
	ContentKindShaderPack   = "shaderpack"
)

func ValidContentKind(kind string) bool {
	switch kind {
	case ContentKindMod, ContentKindDatapack, ContentKindResourcePack, ContentKindShaderPack:
		return true
	}
	return false
}

// ExportOptions controls per-launcher export behaviour. All fields are
// optional; DefaultExportOptions fills the launcher-safe defaults.
type ExportOptions struct {
	// IncludeClient excludes client-only mods when false (server pack).
	IncludeClient bool `json:"include_client"`
	// OptionalMode is "keep" (default), "required" (force required) or
	// "optional" (mark files optional). It drives mrpack env flags and
	// CurseForge required booleans.
	OptionalMode string `json:"optional_mode"`
	// Overrides is "all" (default), "none" or "configs-only"
	// (only config/ paths are bundled).
	Overrides string `json:"overrides"`
	// Summary overrides the generated mrpack summary / instance notes.
	Summary string `json:"summary"`
}

// DefaultExportOptions returns launcher-safe export defaults.
func DefaultExportOptions() ExportOptions {
	return ExportOptions{IncludeClient: true, OptionalMode: "keep", Overrides: "all"}
}

func (o ExportOptions) normalized() ExportOptions {
	out := o
	if out.OptionalMode == "" {
		out.OptionalMode = "keep"
	} else {
		out.OptionalMode = strings.ToLower(strings.TrimSpace(out.OptionalMode))
		if out.OptionalMode != "keep" && out.OptionalMode != "required" && out.OptionalMode != "optional" {
			out.OptionalMode = "keep"
		}
	}
	if out.Overrides == "" {
		out.Overrides = "all"
	} else {
		out.Overrides = strings.ToLower(strings.TrimSpace(out.Overrides))
		if out.Overrides != "all" && out.Overrides != "none" && out.Overrides != "configs-only" {
			out.Overrides = "all"
		}
	}
	return out
}

func resolveExportOptions(opts []ExportOptions) ExportOptions {
	if len(opts) == 0 {
		return DefaultExportOptions()
	}
	return opts[0].normalized()
}

// DroppedModsError is returned by CurseForge export when non-CurseForge
// mods would be silently dropped. Callers must surface Dropped to the user
// instead of shipping a partial pack.
type DroppedModsError struct {
	Dropped []string
}

func (e *DroppedModsError) Error() string {
	if e == nil || len(e.Dropped) == 0 {
		return "curseforge export would drop items"
	}
	return fmt.Sprintf("curseforge export would drop %d item(s) with no CurseForge project/file ID: %s", len(e.Dropped), strings.Join(e.Dropped, ", "))
}

type Pack struct {
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	Author         string    `json:"author"`
	Version        string    `json:"version"`
	MCVersion      string    `json:"mc_version"`
	ModLoader      string    `json:"mod_loader"`
	LoaderVersion  string    `json:"loader_version"`
	UpdatedAt      time.Time `json:"updated_at"`
	Mods           []ModItem `json:"mods"`
	Datapacks      []ModItem `json:"datapacks"`
	ResourcePacks  []ModItem `json:"resourcepacks"`
	ShaderPacks    []ModItem `json:"shaderpacks"`
	DatapackFolder string    `json:"datapack_folder,omitempty"`
	// Options preserves the pack.toml [options] table (acceptable versions,
	// meta-folder, datapack-folder, ...) so editing a pack never drops it.
	Options map[string]any `json:"options,omitempty"`
}

// PackTOML format
type tomlPack struct {
	Name       string            `toml:"name"`
	Author     string            `toml:"author"`
	Version    string            `toml:"version"`
	PackFormat string            `toml:"pack-format"`
	Index      tomlPackIndex     `toml:"index"`
	Versions   map[string]string `toml:"versions"`
	Options    map[string]any    `toml:"options,omitempty"`
}

type tomlPackIndex struct {
	File       string `toml:"file"`
	HashFormat string `toml:"hash-format"`
	Hash       string `toml:"hash"`
}

type tomlIndexFile struct {
	File     string `toml:"file"`
	Hash     string `toml:"hash"`
	Metafile bool   `toml:"metafile"`
}

type tomlIndex struct {
	HashFormat string          `toml:"hash-format"`
	Files      []tomlIndexFile `toml:"files"`
}

type tomlModDownload struct {
	URL        string `toml:"url"`
	HashFormat string `toml:"hash-format"`
	Hash       string `toml:"hash"`
	// Mode is "url" (default) or "metadata:curseforge" for CurseForge files.
	Mode string `toml:"mode,omitempty"`
}

type tomlModUpdateModrinth struct {
	ModID   string `toml:"mod-id,omitempty"`
	Version string `toml:"version,omitempty"`
}

type tomlModUpdateCurseforge struct {
	FileID    int `toml:"file-id,omitempty"`
	ProjectID int `toml:"project-id,omitempty"`
}

type tomlModUpdate struct {
	Modrinth   *tomlModUpdateModrinth   `toml:"modrinth,omitempty"`
	Curseforge *tomlModUpdateCurseforge `toml:"curseforge,omitempty"`
}

type tomlModOption struct {
	Optional    bool   `toml:"optional"`
	Default     bool   `toml:"default,omitempty"`
	Description string `toml:"description,omitempty"`
	// Pinned is the legacy Carbon field. packwiz stores pinning at the top
	// level, so it is only read for backwards compatibility and never written.
	Pinned bool `toml:"pinned,omitempty"`
}

type tomlMod struct {
	Name     string          `toml:"name"`
	FileName string          `toml:"filename"`
	Side     string          `toml:"side,omitempty"`
	Pin      bool            `toml:"pin,omitempty"`
	Download tomlModDownload `toml:"download"`
	Update   tomlModUpdate   `toml:"update"`
	Option   *tomlModOption  `toml:"option,omitempty"`
}

type Manager struct {
	baseDir           string
	log               *logger.Logger
	mu                sync.RWMutex
	httpClient        *http.Client
	modrinthBaseURL   string
	curseForgeBaseURL string
	importLimits      files.ExtractLimits
}

type ManagerOptions struct {
	HTTPClient        *http.Client
	ModrinthBaseURL   string
	CurseForgeBaseURL string
	// ImportLimits bounds every archive import. The zero value uses the
	// documented generic-archive defaults (see files.DefaultExtractLimits).
	ImportLimits files.ExtractLimits
}

func NewManager(baseDir string, log *logger.Logger, options ...ManagerOptions) *Manager {
	_ = os.MkdirAll(baseDir, 0755)
	var option ManagerOptions
	if len(options) > 0 {
		option = options[0]
	}
	client := option.HTTPClient
	if client == nil {
		client = utils.NewSafeHTTPClient(30*time.Second, false)
	}
	return &Manager{
		baseDir:           baseDir,
		log:               log,
		httpClient:        client,
		modrinthBaseURL:   option.ModrinthBaseURL,
		curseForgeBaseURL: option.CurseForgeBaseURL,
		importLimits:      option.ImportLimits,
	}
}

// validPackID rejects ids that are not a single safe path element. A pack id is
// a directory name under the packwiz base dir, so a separator or a "." / ".."
// segment would let a caller escape it (e.g. the pack id arrives from a request
// body in POST /api/v1/packwiz/packs).
func validPackID(id string) error {
	if id == "" {
		return errors.New("pack id is required")
	}
	if id == "." || id == ".." {
		return fmt.Errorf("invalid pack id %q", id)
	}
	if strings.ContainsAny(id, `/\\`) {
		return fmt.Errorf("invalid pack id %q", id)
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return fmt.Errorf("invalid pack id %q", id)
		}
	}
	return nil
}

func (m *Manager) packDir(id string) string {
	// Defence in depth: even if a caller forgets to validate, the id must never
	// contribute a separator or a dot segment.
	if validPackID(id) != nil {
		id = "invalid-pack-id"
	}
	return filepath.Join(m.baseDir, id)
}

func (m *Manager) ListPacks() ([]PackSummary, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	entries, err := os.ReadDir(m.baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []PackSummary{}, nil
		}
		return nil, err
	}

	list := []PackSummary{}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pack, err := m.readPack(entry.Name())
		if err != nil {
			continue
		}
		list = append(list, PackSummary{
			ID:            pack.ID,
			Name:          pack.Name,
			Author:        pack.Author,
			Version:       pack.Version,
			MCVersion:     pack.MCVersion,
			ModLoader:     pack.ModLoader,
			LoaderVersion: pack.LoaderVersion,
			ModCount:      len(pack.Mods),
			UpdatedAt:     pack.UpdatedAt,
		})
	}

	return list, nil
}

func (m *Manager) GetPack(id string) (*Pack, error) {
	if err := validPackID(id); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.readPack(id)
}

func (m *Manager) CreatePack(p *Pack) (*Pack, error) {
	if p.ID != "" {
		if err := validPackID(p.ID); err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if p.ID == "" {
		p.ID = uuid.New().String()
	}
	if p.Name == "" {
		p.Name = "New Modpack"
	}
	if p.Version == "" {
		p.Version = "1.0.0"
	}
	if p.MCVersion == "" {
		p.MCVersion = "1.20.1"
	}
	if p.ModLoader == "" {
		p.ModLoader = "fabric"
	}
	if p.Mods == nil {
		p.Mods = []ModItem{}
	}
	p.UpdatedAt = time.Now()

	baseRoot, err := os.OpenRoot(m.baseDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open pack base directory: %w", err)
	}
	defer func() { _ = baseRoot.Close() }()
	if err := validPackID(p.ID); err != nil {
		return nil, err
	}
	if err := baseRoot.MkdirAll(filepath.Join(p.ID, "mods"), 0755); err != nil {
		return nil, fmt.Errorf("failed to create pack directory: %w", err)
	}

	if err := m.writePackFiles(p); err != nil {
		return nil, err
	}

	return p, nil
}

func (m *Manager) UpdatePack(p *Pack) error {
	if err := validPackID(p.ID); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	root, _, err := m.openPackRoot(p.ID)
	if err != nil {
		return fmt.Errorf("pack not found: %w", err)
	}
	_ = root.Close()

	p.UpdatedAt = time.Now()
	return m.writePackFiles(p)
}

func (m *Manager) DeletePack(id string) error {
	if err := validPackID(id); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	baseRoot, err := os.OpenRoot(m.baseDir)
	if err != nil {
		return err
	}
	defer func() { _ = baseRoot.Close() }()
	return baseRoot.RemoveAll(id)
}

func (m *Manager) AddMod(packID string, mod ModItem) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	pack, err := m.readPack(packID)
	if err != nil {
		return err
	}

	if mod.Side == "" {
		mod.Side = "both"
	}
	if mod.Slug == "" {
		mod.Slug = sanitizeSlug(mod.Name)
	}

	// Check if already exists; if so, replace
	found := false
	for i, item := range pack.Mods {
		if item.Slug == mod.Slug {
			pack.Mods[i] = mod
			found = true
			break
		}
	}
	if !found {
		pack.Mods = append(pack.Mods, mod)
	}

	pack.UpdatedAt = time.Now()
	return m.writePackFiles(pack)
}

func (m *Manager) UpdateMod(packID, slug, side string, pinned bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	pack, err := m.readPack(packID)
	if err != nil {
		return err
	}

	found := false
	for i, item := range pack.Mods {
		if item.Slug == slug {
			if side != "" {
				pack.Mods[i].Side = side
			}
			pack.Mods[i].Pinned = pinned
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("mod not found in pack")
	}

	pack.UpdatedAt = time.Now()
	return m.writePackFiles(pack)
}

func (m *Manager) DeleteMod(packID, slug string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	pack, err := m.readPack(packID)
	if err != nil {
		return err
	}

	var newMods []ModItem
	for _, item := range pack.Mods {
		if item.Slug != slug {
			newMods = append(newMods, item)
		}
	}
	pack.Mods = newMods
	pack.UpdatedAt = time.Now()

	// Remove mod toml file
	if safeSlug, err := cleanSingleSegment(slug, "slug"); err == nil {
		if root, _, err := m.openPackRoot(packID); err == nil {
			_ = root.Remove(filepath.Join("mods", safeSlug+".pw.toml"))
			_ = root.Close()
		}
	}

	return m.writePackFiles(pack)
}

func (m *Manager) readPack(id string) (*Pack, error) {
	if err := validPackID(id); err != nil {
		return nil, err
	}
	root, _, err := m.openPackRoot(id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile("pack.toml")
	if err != nil {
		return nil, err
	}

	var tp tomlPack
	if err := toml.Unmarshal(data, &tp); err != nil {
		return nil, err
	}

	info, _ := root.Stat("pack.toml")
	updatedAt := time.Now()
	if info != nil {
		updatedAt = info.ModTime()
	}

	mcVer := tp.Versions["minecraft"]
	loader := "fabric"
	loaderVer := ""
	for k, v := range tp.Versions {
		if k != "minecraft" {
			loader = k
			loaderVer = v
			break
		}
	}

	// Read content from the packwiz category folders. A metadata file can live
	// in any folder, but these are the canonical locations the Studio manages.
	datapackFolder := "datapacks"
	if raw, ok := tp.Options["datapack-folder"].(string); ok && strings.TrimSpace(raw) != "" {
		datapackFolder = strings.TrimSpace(raw)
	}
	options := tp.Options
	if options == nil {
		options = map[string]any{}
	}

	mods := readContentDir(root, "mods", ContentKindMod)
	datapacks := readContentDir(root, datapackFolder, ContentKindDatapack)
	resourcePacks := readContentDir(root, "resourcepacks", ContentKindResourcePack)
	shaderPacks := readContentDir(root, "shaderpacks", ContentKindShaderPack)

	return &Pack{
		ID:             id,
		Name:           tp.Name,
		Author:         tp.Author,
		Version:        tp.Version,
		MCVersion:      mcVer,
		ModLoader:      loader,
		LoaderVersion:  loaderVer,
		UpdatedAt:      updatedAt,
		Mods:           mods,
		Datapacks:      datapacks,
		ResourcePacks:  resourcePacks,
		ShaderPacks:    shaderPacks,
		DatapackFolder: datapackFolder,
		Options:        options,
	}, nil
}

// readContentDir reads every packwiz metafile in one category folder.
func readContentDir(root *os.Root, folder, kind string) []ModItem {
	items := []ModItem{}
	safeFolder, err := cleanContentFolder(folder)
	if err != nil {
		return items
	}
	folderRel := filepath.FromSlash(safeFolder)
	dir, err := root.Open(folderRel)
	if err != nil {
		return items
	}
	files, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return items
	}
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".pw.toml") {
			continue
		}
		name, err := cleanSingleSegment(f.Name(), "metafile name")
		if err != nil {
			continue
		}
		raw, err := root.ReadFile(filepath.Join(folderRel, name))
		if err != nil {
			continue
		}
		var tm tomlMod
		if err := toml.Unmarshal(raw, &tm); err != nil {
			continue
		}

		slug := strings.TrimSuffix(f.Name(), ".pw.toml")
		platform := "modrinth"
		projID := ""
		verID := ""
		if tm.Update.Curseforge != nil && tm.Update.Curseforge.ProjectID > 0 {
			platform = "curseforge"
			projID = strconv.Itoa(tm.Update.Curseforge.ProjectID)
			verID = strconv.Itoa(tm.Update.Curseforge.FileID)
		} else if tm.Update.Modrinth != nil {
			projID = tm.Update.Modrinth.ModID
			verID = tm.Update.Modrinth.Version
		} else {
			platform = "url"
			projID = tm.Download.URL
		}

		pinned := tm.Pin
		optional := false
		optionDefault := false
		optionDescription := ""
		if tm.Option != nil {
			// Older Carbon builds wrote pinning under [option]; accept it on
			// read so existing packs keep their pinned state.
			pinned = pinned || tm.Option.Pinned
			optional = tm.Option.Optional
			optionDefault = tm.Option.Default
			optionDescription = tm.Option.Description
		}

		side := tm.Side
		if side == "" {
			side = "both"
		}
		items = append(items, ModItem{
			Slug:              slug,
			Name:              tm.Name,
			FileName:          tm.FileName,
			Side:              side,
			Platform:          platform,
			ProjectID:         projID,
			VersionID:         verID,
			DownloadURL:       tm.Download.URL,
			Pinned:            pinned,
			Kind:              kind,
			Optional:          optional,
			Default:           optionDefault,
			OptionDescription: optionDescription,
			HashFormat:        tm.Download.HashFormat,
			Hash:              tm.Download.Hash,
		})
	}
	return items
}

// cleanContentFolder validates a pack-relative category folder. Packwiz stores
// folders with forward slashes; reject absolute paths, traversal and the pack's
// own metadata files.
func cleanContentFolder(folder string) (string, error) {
	folder = strings.TrimSpace(filepath.ToSlash(folder))
	folder = strings.Trim(folder, "/")
	if folder == "" {
		return "", fmt.Errorf("content folder is required")
	}
	if folder == "." || folder == ".." || strings.Contains(folder, "..") {
		return "", fmt.Errorf("invalid content folder %q", folder)
	}
	for _, part := range strings.Split(folder, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid content folder %q", folder)
		}
	}
	if folder == "pack.toml" || folder == "index.toml" {
		return "", fmt.Errorf("invalid content folder %q", folder)
	}
	return folder, nil
}

func cleanContentFileName(name string) (string, error) {
	name = strings.TrimSpace(filepath.ToSlash(name))
	if name == "" {
		return "", fmt.Errorf("file name is required")
	}
	if strings.Contains(name, "/") || name == "." || name == ".." || strings.Contains(name, "..") {
		return "", fmt.Errorf("file name must not contain a path")
	}
	return name, nil
}

func contentFolderFor(p *Pack, kind string) string {
	switch kind {
	case ContentKindDatapack:
		if folder, err := cleanContentFolder(p.DatapackFolder); err == nil {
			return folder
		}
		return "datapacks"
	case ContentKindResourcePack:
		return "resourcepacks"
	case ContentKindShaderPack:
		return "shaderpacks"
	default:
		return "mods"
	}
}

func contentList(p *Pack, kind string) []ModItem {
	switch kind {
	case ContentKindDatapack:
		return p.Datapacks
	case ContentKindResourcePack:
		return p.ResourcePacks
	case ContentKindShaderPack:
		return p.ShaderPacks
	default:
		return p.Mods
	}
}

func setContentList(p *Pack, kind string, items []ModItem) {
	switch kind {
	case ContentKindDatapack:
		p.Datapacks = items
	case ContentKindResourcePack:
		p.ResourcePacks = items
	case ContentKindShaderPack:
		p.ShaderPacks = items
	default:
		p.Mods = items
	}
}

// ContentFolder returns the pack-relative folder a kind installs into.
func (m *Manager) ContentFolder(packID, kind string) (string, error) {
	if !ValidContentKind(kind) {
		return "", fmt.Errorf("invalid content kind %q", kind)
	}
	pack, err := m.GetPack(packID)
	if err != nil {
		return "", err
	}
	return contentFolderFor(pack, kind), nil
}

// managedContentTargets returns the install paths represented by metafiles so
// override bundlers never include the same file twice.
func managedContentTargets(pack *Pack) map[string]bool {
	targets := map[string]bool{}
	groups := []struct {
		kind  string
		items []ModItem
	}{
		{ContentKindMod, pack.Mods},
		{ContentKindDatapack, pack.Datapacks},
		{ContentKindResourcePack, pack.ResourcePacks},
		{ContentKindShaderPack, pack.ShaderPacks},
	}
	for _, group := range groups {
		folder := contentFolderFor(pack, group.kind)
		for _, item := range group.items {
			if fileName, err := cleanContentFileName(item.FileName); err == nil {
				targets[folder+"/"+fileName] = true
			}
		}
	}
	return targets
}

func (m *Manager) writePackFiles(p *Pack) error {
	root, _, err := m.openPackRoot(p.ID)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()

	if strings.TrimSpace(p.DatapackFolder) == "" {
		p.DatapackFolder = "datapacks"
	}

	groups := []struct {
		kind  string
		items []ModItem
	}{
		{ContentKindMod, p.Mods},
		{ContentKindDatapack, p.Datapacks},
		{ContentKindResourcePack, p.ResourcePacks},
		{ContentKindShaderPack, p.ShaderPacks},
	}

	// 1. Write individual metafiles and collect for index
	var indexFiles []tomlIndexFile
	for _, group := range groups {
		folder := contentFolderFor(p, group.kind)
		if _, err := cleanContentFolder(folder); err != nil {
			return err
		}
		dirRel := filepath.FromSlash(folder)
		if err := root.MkdirAll(dirRel, 0755); err != nil {
			return err
		}

		for _, item := range group.items {
			slug := item.Slug
			if slug == "" {
				slug = sanitizeSlug(item.Name)
			}
			safeSlug, err := cleanSingleSegment(slug, "slug")
			if err != nil {
				return err
			}
			fileName, err := cleanContentFileName(item.FileName)
			if err != nil {
				// Legacy rows without a filename remain writable: derive one from
				// the slug so the pack stays valid instead of failing to save.
				fileName = slug + contentExtension(group.kind)
			}
			side := item.Side
			if side == "" {
				side = "both"
			}

			hashFormat := item.HashFormat
			if hashFormat == "" {
				// Preserve the historical packwiz default so download-only
				// entries without a known checksum still carry a hash-format.
				hashFormat = "sha256"
			}
			tm := tomlMod{
				Name:     item.Name,
				FileName: fileName,
				Side:     side,
				Pin:      item.Pinned,
				Download: tomlModDownload{
					URL:        item.DownloadURL,
					HashFormat: hashFormat,
					Hash:       item.Hash,
				},
			}

			switch item.Platform {
			case "curseforge":
				pID, _ := strconv.Atoi(item.ProjectID)
				fID, _ := strconv.Atoi(item.VersionID)
				tm.Download.Mode = "metadata:curseforge"
				tm.Update.Curseforge = &tomlModUpdateCurseforge{
					ProjectID: pID,
					FileID:    fID,
				}
			case "modrinth":
				// Only true Modrinth items carry update metadata. Direct-URL
				// ("url") entries are download-only: emitting a fabricated
				// modrinth block would make them round-trip as tracked items.
				tm.Update.Modrinth = &tomlModUpdateModrinth{
					ModID:   item.ProjectID,
					Version: item.VersionID,
				}
			}

			if item.Optional || item.Default || item.OptionDescription != "" {
				tm.Option = &tomlModOption{
					Optional:    item.Optional,
					Default:     item.Default,
					Description: item.OptionDescription,
				}
			}

			metaBytes, err := toml.Marshal(tm)
			if err != nil {
				return err
			}
			if err := root.WriteFile(filepath.Join(dirRel, safeSlug+".pw.toml"), metaBytes, 0644); err != nil {
				return err
			}

			h := sha256.Sum256(metaBytes)
			indexFiles = append(indexFiles, tomlIndexFile{
				File:     folder + "/" + safeSlug + ".pw.toml",
				Hash:     hex.EncodeToString(h[:]),
				Metafile: true,
			})
		}
	}

	// 2. Write index.toml
	idx := tomlIndex{
		HashFormat: "sha256",
		Files:      indexFiles,
	}
	idxBytes, err := toml.Marshal(idx)
	if err != nil {
		return err
	}
	if err := root.WriteFile("index.toml", idxBytes, 0644); err != nil {
		return err
	}

	idxHash := sha256.Sum256(idxBytes)

	// 3. Write pack.toml
	versions := map[string]string{
		"minecraft": p.MCVersion,
	}
	if p.ModLoader != "" {
		loaderVer := p.LoaderVersion
		if loaderVer == "" {
			loaderVer = "latest"
		}
		versions[strings.ToLower(p.ModLoader)] = loaderVer
	}

	options := p.Options
	if options == nil {
		options = map[string]any{}
	}
	// packwiz only treats a folder as the datapack destination when this
	// option is present. Write it whenever the pack owns datapacks so a
	// generated pack works with the real packwiz installer.
	if len(p.Datapacks) > 0 {
		options["datapack-folder"] = p.DatapackFolder
	}

	tp := tomlPack{
		Name:       p.Name,
		Author:     p.Author,
		Version:    p.Version,
		PackFormat: "packwiz:1.1.0",
		Index: tomlPackIndex{
			File:       "index.toml",
			HashFormat: "sha256",
			Hash:       hex.EncodeToString(idxHash[:]),
		},
		Versions: versions,
		Options:  options,
	}

	packBytes, err := toml.Marshal(tp)
	if err != nil {
		return err
	}

	return root.WriteFile("pack.toml", packBytes, 0644)
}

func (m *Manager) ServePackFile(packID, relativePath string) ([]byte, string, error) {
	if err := validPackID(packID); err != nil {
		return nil, "", err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	cleanRel, err := cleanRelativePath(relativePath)
	if err != nil {
		return nil, "", err
	}

	root, _, err := m.openPackRoot(packID)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile(cleanRel)
	if err != nil {
		return nil, "", err
	}

	contentType := "text/plain; charset=utf-8"
	if strings.HasSuffix(cleanRel, ".toml") {
		contentType = "application/toml; charset=utf-8"
	}
	return data, contentType, nil
}

// shouldBundleOverride reports whether a pack-relative override path is
// included under the given Overrides policy.
func shouldBundleOverride(rel, policy string) bool {
	switch policy {
	case "none":
		return false
	case "configs-only":
		// Bundle server/client configuration surface only; datapacks,
		// scripts and resource packs stay behind.
		lower := strings.ToLower(rel)
		return strings.HasPrefix(lower, "config/") ||
			lower == "options.txt" ||
			lower == "servers.dat" ||
			strings.HasPrefix(lower, "config/")
	default: // "all"
		return true
	}
}

func mrpackHashes(item ModItem) map[string]string {
	out := map[string]string{}
	if item.SHA512 != "" {
		out["sha512"] = item.SHA512
		return out
	}
	if item.Hash == "" {
		return out
	}
	format := strings.ToLower(strings.TrimSpace(item.HashFormat))
	if format == "" {
		format = "sha256"
	}
	switch format {
	case "sha512":
		out["sha512"] = item.Hash
	case "sha1":
		out["sha1"] = item.Hash
	default:
		// Preserve the existing export contract for stores that only kept a
		// SHA-256 checksum. Modrinth installers use sha512 when present.
		out["sha256"] = item.Hash
	}
	return out
}

func mrpackEnv(side, optionalMode string) (client, server string) {
	client, server = "required", "required"
	switch side {
	case "client":
		server = "unsupported"
	case "server":
		client = "unsupported"
	}
	if optionalMode == "optional" {
		if client == "required" {
			client = "optional"
		}
		if server == "required" {
			server = "optional"
		}
	}
	return client, server
}

// bundleOverrides copies pack override files into zw under prefix,
// honouring the Overrides policy. pack.toml, index.toml and mods/ are
// never treated as overrides.
func (m *Manager) bundleOverrides(zw *zip.Writer, packID, prefix, policy string) error {
	if policy == "none" {
		return nil
	}
	pack, _ := m.GetPack(packID)
	managed := map[string]bool{}
	if pack != nil {
		managed = managedContentTargets(pack)
	}
	pDir := filepath.Clean(m.packDir(packID))
	return filepath.Walk(pDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(pDir, path)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == "pack.toml" || rel == "index.toml" || strings.HasPrefix(rel, "mods/") {
			return nil
		}
		// Metafiles are represented as download entries; their referenced
		// archives are represented there too, so bundling either as an
		// override would install the same file twice.
		if strings.HasSuffix(rel, ".pw.toml") || managed[rel] {
			return nil
		}
		if !shouldBundleOverride(rel, policy) {
			return nil
		}
		src, openErr := os.Open(path)
		if openErr != nil {
			return nil
		}
		dst, createErr := zw.Create(prefix + rel)
		if createErr != nil {
			_ = src.Close()
			return createErr
		}
		_, copyErr := io.Copy(dst, io.LimitReader(src, 500*1024*1024))
		_ = src.Close()
		return copyErr
	})
}

// ExportMrpack generates a Modrinth .mrpack archive. Stored per-mod
// checksums are reused; mods without a known hash ship with an empty
// hashes map instead of a placeholder.
func (m *Manager) ExportMrpack(packID string, w io.Writer, opts ...ExportOptions) error {
	o := resolveExportOptions(opts)
	pack, err := m.GetPack(packID)
	if err != nil {
		return err
	}

	zw := zip.NewWriter(w)
	defer func() { _ = zw.Close() }()

	type mrpackFile struct {
		Path      string            `json:"path"`
		Hashes    map[string]string `json:"hashes"`
		Env       map[string]string `json:"env"`
		Downloads []string          `json:"downloads"`
		FileSize  int64             `json:"fileSize,omitempty"`
	}

	files := []mrpackFile{}
	groups := []struct {
		kind  string
		items []ModItem
	}{
		{ContentKindMod, pack.Mods},
		{ContentKindDatapack, pack.Datapacks},
		{ContentKindResourcePack, pack.ResourcePacks},
		{ContentKindShaderPack, pack.ShaderPacks},
	}
	for _, group := range groups {
		folder := contentFolderFor(pack, group.kind)
		for _, item := range group.items {
			if !o.IncludeClient && item.Side == "client" {
				continue
			}
			if strings.TrimSpace(item.DownloadURL) == "" {
				continue
			}
			fileName, err := cleanContentFileName(item.FileName)
			if err != nil {
				continue
			}
			clientEnv, serverEnv := mrpackEnv(item.Side, o.OptionalMode)
			files = append(files, mrpackFile{
				Path:      folder + "/" + fileName,
				Hashes:    mrpackHashes(item),
				Env:       map[string]string{"client": clientEnv, "server": serverEnv},
				Downloads: []string{item.DownloadURL},
				FileSize:  item.FileSize,
			})
		}
	}

	deps := map[string]string{
		"minecraft": pack.MCVersion,
	}
	loaderKey := strings.ToLower(pack.ModLoader)
	switch loaderKey {
	case "fabric":
		deps["fabric-loader"] = pack.LoaderVersion
	case "forge":
		deps["forge"] = pack.LoaderVersion
	case "neoforge":
		deps["neoforge"] = pack.LoaderVersion
	case "quilt":
		deps["quilt-loader"] = pack.LoaderVersion
	}

	summary := o.Summary
	if summary == "" {
		summary = fmt.Sprintf("%s modpack created in Carbon Panel Studio", pack.Name)
	}
	mrIndex := map[string]any{
		"formatVersion": 1,
		"game":          "minecraft",
		"versionId":     pack.Version,
		"name":          pack.Name,
		"summary":       summary,
		"files":         files,
		"dependencies":  deps,
	}

	idxBytes, err := json.MarshalIndent(mrIndex, "", "  ")
	if err != nil {
		return err
	}

	f, err := zw.Create("modrinth.index.json")
	if err != nil {
		return err
	}
	if _, err := f.Write(idxBytes); err != nil {
		return err
	}

	// Bundle override files (configs, datapacks, options, ...) under overrides/,
	// mirroring the packwiz layout Modrinth-compatible installers extract.
	if _, err := zw.Create("overrides/"); err != nil {
		return err
	}
	if err := m.bundleOverrides(zw, packID, "overrides/", o.Overrides); err != nil {
		return err
	}
	return zw.Close()
}

// ExportCurseForge generates a CurseForge .zip modpack. Unlike the legacy
// behaviour it never silently drops mods: any non-CurseForge entry (Modrinth,
// direct URL, or missing numeric IDs) aborts the export with a
// *DroppedModsError listing every dropped mod so the UI can warn/block.
func (m *Manager) ExportCurseForge(packID string, w io.Writer, opts ...ExportOptions) error {
	o := resolveExportOptions(opts)
	pack, err := m.GetPack(packID)
	if err != nil {
		return err
	}

	zw := zip.NewWriter(w)
	defer func() { _ = zw.Close() }()

	type cfFile struct {
		ProjectID int  `json:"projectID"`
		FileID    int  `json:"fileID"`
		Required  bool `json:"required"`
	}

	cfFiles := []cfFile{}
	var modlistItems []string
	var dropped []string

	for _, mod := range pack.Mods {
		if !o.IncludeClient && mod.Side == "client" {
			continue
		}
		pID, _ := strconv.Atoi(mod.ProjectID)
		fID, _ := strconv.Atoi(mod.VersionID)
		if mod.Platform != "curseforge" || pID <= 0 || fID <= 0 {
			dropped = append(dropped, fmt.Sprintf("%s (%s)", mod.Name, mod.Slug))
			continue
		}
		required := mod.Side != "client"
		switch o.OptionalMode {
		case "required":
			required = true
		case "optional":
			required = false
		}
		cfFiles = append(cfFiles, cfFile{ProjectID: pID, FileID: fID, Required: required})
		modlistItems = append(modlistItems, fmt.Sprintf("<li><a href=\"%s\">%s</a> (%s)</li>", mod.DownloadURL, mod.Name, mod.Side))
	}

	// A CurseForge manifest can only install CurseForge project files. Refuse
	// to silently omit datapacks, resource packs or shader packs added from
	// other sources; the caller shows the list and offers another format.
	for _, group := range []struct {
		kind  string
		items []ModItem
	}{
		{ContentKindDatapack, pack.Datapacks},
		{ContentKindResourcePack, pack.ResourcePacks},
		{ContentKindShaderPack, pack.ShaderPacks},
	} {
		for _, item := range group.items {
			if !o.IncludeClient && item.Side == "client" {
				continue
			}
			dropped = append(dropped, fmt.Sprintf("%s (%s)", item.Name, item.Slug))
		}
	}
	if len(dropped) > 0 {
		_ = zw.Close()
		return &DroppedModsError{Dropped: dropped}
	}

	loaderID := fmt.Sprintf("%s-%s", strings.ToLower(pack.ModLoader), pack.LoaderVersion)
	manifest := map[string]any{
		"minecraft": map[string]any{
			"version": pack.MCVersion,
			"modLoaders": []map[string]any{
				{"id": loaderID, "primary": true},
			},
		},
		"manifestType":    "minecraftModpack",
		"manifestVersion": 1,
		"name":            pack.Name,
		"version":         pack.Version,
		"author":          pack.Author,
		"files":           cfFiles,
		"overrides":       "overrides",
	}

	mBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}

	f, err := zw.Create("manifest.json")
	if err != nil {
		return err
	}
	if _, err := f.Write(mBytes); err != nil {
		return err
	}

	modlistHTML := fmt.Sprintf("<ul>\n%s\n</ul>", strings.Join(modlistItems, "\n"))
	ml, err := zw.Create("modlist.html")
	if err == nil {
		if _, err := ml.Write([]byte(modlistHTML)); err != nil {
			return err
		}
	}

	if _, err := zw.Create("overrides/"); err != nil {
		return err
	}
	if err := m.bundleOverrides(zw, packID, "overrides/", o.Overrides); err != nil {
		return err
	}
	return zw.Close()
}

// mmcLoaderUID maps a packwiz loader name to the MultiMC/Prism component UID.
func mmcLoaderUID(loader string) string {
	switch strings.ToLower(loader) {
	case "fabric":
		return "net.fabricmc.fabric-loader"
	case "forge":
		return "net.minecraftforge"
	case "neoforge":
		return "net.neoforged"
	case "quilt":
		return "org.quiltmc.quilt-loader"
	default:
		return ""
	}
}

// ExportMMC generates a Prism/MultiMC instance.zip (mmc-pack.json +
// instance.cfg) reusing the resolved packwiz mod list. Mod jars themselves
// are not bundled (Studio stores URLs, not binaries); a modlist.txt with
// download URLs plus the .minecraft/ overrides ship instead so launchers
// import a ready-to-complete instance.
func (m *Manager) ExportMMC(packID string, w io.Writer, opts ...ExportOptions) error {
	o := resolveExportOptions(opts)
	pack, err := m.GetPack(packID)
	if err != nil {
		return err
	}

	zw := zip.NewWriter(w)
	defer func() { _ = zw.Close() }()

	components := []map[string]string{
		{"uid": "net.minecraft", "version": pack.MCVersion},
	}
	if uid := mmcLoaderUID(pack.ModLoader); uid != "" {
		ver := pack.LoaderVersion
		if ver == "" || ver == "latest" {
			ver = "latest"
		}
		components = append(components, map[string]string{"uid": uid, "version": ver})
	}
	mmcPack := map[string]any{"components": components, "formatVersion": 1}
	mmcBytes, err := json.MarshalIndent(mmcPack, "", "  ")
	if err != nil {
		return err
	}
	if f, err := zw.Create("mmc-pack.json"); err != nil {
		return err
	} else if _, err := f.Write(mmcBytes); err != nil {
		return err
	}

	notes := o.Summary
	if notes == "" {
		notes = fmt.Sprintf("%s modpack exported from Carbon Panel Studio", pack.Name)
	}
	instanceCfg := fmt.Sprintf("InstanceType=OneSix\niconKey=default\nname=%s\nnotes=%s\n", pack.Name, notes)
	if f, err := zw.Create("instance.cfg"); err != nil {
		return err
	} else if _, err := f.Write([]byte(instanceCfg)); err != nil {
		return err
	}

	var modLines []string
	for _, mod := range pack.Mods {
		if !o.IncludeClient && mod.Side == "client" {
			continue
		}
		modLines = append(modLines, fmt.Sprintf("%s | %s | %s | %s", mod.Name, mod.FileName, mod.Side, mod.DownloadURL))
	}
	if f, err := zw.Create("modlist.txt"); err != nil {
		return err
	} else if _, err := f.Write([]byte(strings.Join(modLines, "\n"))); err != nil {
		return err
	}

	if _, err := zw.Create(".minecraft/"); err != nil {
		return err
	}
	if err := m.bundleOverrides(zw, packID, ".minecraft/", o.Overrides); err != nil {
		return err
	}
	return zw.Close()
}

// BakeResult summarises what a bake wrote into a server's data directory.
// ClientOnly counts entries that a dedicated server cannot consume: client-side
// mods, plus every resource and shader pack. Those reach players through
// packwiz sync or a pack export rather than the server.
type BakeResult struct {
	Mods       int `json:"mods"`
	Datapacks  int `json:"datapacks"`
	ClientOnly int `json:"client_only"`
}

// ValidateServerBake checks whether the server bake can use the pack's CurseForge entries.
func (p *Pack) ValidateServerBake() error {
	for _, mod := range p.Mods {
		if mod.Side != "client" && mod.Platform == "curseforge" && strings.TrimSpace(mod.DownloadURL) == "" {
			return fmt.Errorf("no direct download URL is available for CurseForge project %s, file %s. Deploy the original pack through the CurseForge modpack library, or replace this entry with a direct URL you are authorized to use", mod.ProjectID, mod.VersionID)
		}
	}
	return nil
}

// BakeToServer extracts server-side mods directly into /data/mods.
func (m *Manager) BakeToServer(packID, modsDir string) (int, error) {
	res, err := m.BakeToServerContent(packID, modsDir, "")
	return res.Mods, err
}

// BakeToServerContent installs the server-side parts of a pack: mods into
// modsDir and datapacks into datapacksDir (usually world/datapacks). An empty
// datapacksDir skips datapacks. Resource packs and shader packs are client-only
// content and are never written to a server.
func (m *Manager) BakeToServerContent(packID, modsDir, datapacksDir string) (BakeResult, error) {
	var res BakeResult
	pack, err := m.GetPack(packID)
	if err != nil {
		return res, err
	}

	if modsDir != "" {
		if err := pack.ValidateServerBake(); err != nil {
			return res, err
		}
	}

	mods, clientMods, err := m.installArchives(pack.Mods, modsDir)
	if err != nil {
		return res, err
	}
	res.Mods = mods
	res.ClientOnly = clientMods

	datapacks, clientDatapacks, err := m.installArchives(pack.Datapacks, datapacksDir)
	if err != nil {
		return res, err
	}
	res.Datapacks = datapacks
	res.ClientOnly += clientDatapacks

	// A dedicated server never loads resource or shader packs.
	res.ClientOnly += len(pack.ResourcePacks) + len(pack.ShaderPacks)
	return res, nil
}

// ArchiveSink publishes one baked server archive. Implementations must not
// report success until the whole archive is stored.
type ArchiveSink interface {
	WriteArchive(ctx context.Context, name string, body io.Reader, limit int64) error
}

// bakeArchiveLimit caps one baked archive. It matches the legacy directory
// bake path.
const bakeArchiveLimit int64 = 500 * 1024 * 1024

// BakeToServerContentThrough installs the server-side parts of a pack through
// node-owned sinks, addressed relative to the server data root. A nil sink
// skips that content kind but still counts client-only entries, matching an
// empty directory in BakeToServerContent.
func (m *Manager) BakeToServerContentThrough(ctx context.Context, packID string, mods, datapacks ArchiveSink) (BakeResult, error) {
	var res BakeResult
	pack, err := m.GetPack(packID)
	if err != nil {
		return res, err
	}

	if mods != nil {
		if err := pack.ValidateServerBake(); err != nil {
			return res, err
		}
	}

	installedMods, clientMods, err := m.installArchivesThrough(ctx, pack.Mods, mods)
	if err != nil {
		return res, err
	}
	res.Mods = installedMods
	res.ClientOnly = clientMods

	installedDatapacks, clientDatapacks, err := m.installArchivesThrough(ctx, pack.Datapacks, datapacks)
	if err != nil {
		return res, err
	}
	res.Datapacks = installedDatapacks
	res.ClientOnly += clientDatapacks

	// A dedicated server never loads resource or shader packs.
	res.ClientOnly += len(pack.ResourcePacks) + len(pack.ShaderPacks)
	return res, nil
}

// installArchivesThrough downloads each item into sink, skipping client-side
// entries, and reports how many archives were written and how many were
// skipped as client-only. A nil sink installs nothing.
func (m *Manager) installArchivesThrough(ctx context.Context, items []ModItem, sink ArchiveSink) (installed, clientOnly int, err error) {
	if sink == nil {
		for _, item := range items {
			if item.Side == "client" {
				clientOnly++
			}
		}
		return 0, clientOnly, nil
	}

	for _, item := range items {
		if item.Side == "client" {
			clientOnly++
			continue
		}
		if item.DownloadURL == "" || item.FileName == "" {
			continue
		}

		cleanFileName := filepath.Base(filepath.Clean(item.FileName))
		if cleanFileName == "." || cleanFileName == "/" || strings.Contains(cleanFileName, "..") {
			continue
		}

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, item.DownloadURL, nil)
		if reqErr != nil {
			continue
		}
		resp, reqErr := m.httpClient.Do(req)
		if reqErr != nil || resp.StatusCode != http.StatusOK {
			if resp != nil {
				_ = resp.Body.Close()
			}
			continue
		}

		writeErr := sink.WriteArchive(ctx, cleanFileName, io.LimitReader(resp.Body, bakeArchiveLimit), bakeArchiveLimit)
		_ = resp.Body.Close()
		if writeErr == nil {
			installed++
		}
	}

	return installed, clientOnly, nil
}

// installArchives downloads each item into dir, skipping client-side entries,
// and reports how many archives were written and how many were skipped as
// client-only. An empty dir installs nothing.
func (m *Manager) installArchives(items []ModItem, dir string) (installed, clientOnly int, err error) {
	if dir == "" {
		for _, item := range items {
			if item.Side == "client" {
				clientOnly++
			}
		}
		return 0, clientOnly, nil
	}

	cleanDir := filepath.Clean(dir)
	if err := os.MkdirAll(cleanDir, 0755); err != nil {
		return 0, 0, fmt.Errorf("failed to create content directory: %w", err)
	}

	for _, item := range items {
		if item.Side == "client" {
			clientOnly++
			continue
		}
		if item.DownloadURL == "" || item.FileName == "" {
			continue
		}

		cleanFileName := filepath.Base(filepath.Clean(item.FileName))
		if cleanFileName == "." || cleanFileName == "/" || strings.Contains(cleanFileName, "..") {
			continue
		}
		targetFile := filepath.Join(cleanDir, cleanFileName)
		if !strings.HasPrefix(filepath.Clean(targetFile), cleanDir+string(filepath.Separator)) {
			continue
		}

		// Download directly
		resp, err := m.httpClient.Get(item.DownloadURL)
		if err != nil || resp.StatusCode != http.StatusOK {
			if resp != nil {
				_ = resp.Body.Close()
			}
			continue
		}

		out, err := os.Create(targetFile)
		if err != nil {
			_ = resp.Body.Close()
			continue
		}

		_, copyErr := io.Copy(out, io.LimitReader(resp.Body, 500*1024*1024))
		_ = resp.Body.Close()
		_ = out.Close()

		if copyErr == nil {
			installed++
		} else {
			_ = os.Remove(targetFile)
		}
	}

	return installed, clientOnly, nil
}

// SanitizeSlug converts a display name into a Packwiz-safe slug.
func SanitizeSlug(name string) string {
	return sanitizeSlug(name)
}

func sanitizeSlug(name string) string {
	lower := strings.ToLower(name)
	var sb strings.Builder
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else if r == ' ' {
			sb.WriteRune('-')
		}
	}
	res := sb.String()
	if res == "" {
		res = "mod-" + uuid.New().String()[:8]
	}
	return res
}

// DirectURLModRequest defines parameters for adding a mod from external URL
type DirectURLModRequest struct {
	Name        string `json:"name"`
	FileName    string `json:"file_name"`
	DownloadURL string `json:"download_url"`
	Side        string `json:"side"` // "both", "client", "server"
	Pinned      bool   `json:"pinned"`
}

// ModUpdateInfo represents available updates for a mod
type ModUpdateInfo struct {
	Slug              string `json:"slug"`
	Name              string `json:"name"`
	Kind              string `json:"kind,omitempty"`
	Platform          string `json:"platform"`
	CurrentVersionID  string `json:"current_version_id"`
	LatestVersionID   string `json:"latest_version_id"`
	LatestFileName    string `json:"latest_file_name"`
	LatestDownloadURL string `json:"latest_download_url"`
	LatestHashFormat  string `json:"latest_hash_format,omitempty"`
	LatestHash        string `json:"latest_hash,omitempty"`
	LatestSHA512      string `json:"latest_sha512,omitempty"`
	Changelog         string `json:"changelog,omitempty"`
	UpdateAvailable   bool   `json:"update_available"`
	Pinned            bool   `json:"pinned"`
}

// PackFileInfo represents extra non-mod override files in packwiz
type PackFileInfo struct {
	Path     string    `json:"path"`
	Size     int64     `json:"size"`
	ModTime  time.Time `json:"mod_time"`
	Category string    `json:"category"`
}

// MigrationModItem represents compatibility of an individual mod during migration
type MigrationModItem struct {
	Slug              string `json:"slug"`
	Name              string `json:"name"`
	Platform          string `json:"platform"`
	CurrentVersionID  string `json:"current_version_id"`
	TargetVersionID   string `json:"target_version_id,omitempty"`
	TargetFileName    string `json:"target_file_name,omitempty"`
	TargetDownloadURL string `json:"target_download_url,omitempty"`
	Compatible        bool   `json:"compatible"`
}

// MigrationReport holds the outcome of a version migration check/apply
type MigrationReport struct {
	PackID            string             `json:"pack_id"`
	CurrentMC         string             `json:"current_mc"`
	CurrentLoader     string             `json:"current_loader"`
	TargetMC          string             `json:"target_mc"`
	TargetLoader      string             `json:"target_loader"`
	TotalMods         int                `json:"total_mods"`
	CompatibleCount   int                `json:"compatible_count"`
	IncompatibleCount int                `json:"incompatible_count"`
	Mods              []MigrationModItem `json:"mods"`
}

// ExportPackwizZip exports the full native Packwiz archive (.zip with pack.toml, index.toml, mods/, and overrides).
// The native format always preserves side metadata, so IncludeClient /
// OptionalMode / Summary are ignored; only the Overrides policy filters
// which non-mod files are bundled.
func (m *Manager) ExportPackwizZip(packID string, w io.Writer, opts ...ExportOptions) error {
	o := resolveExportOptions(opts)
	m.mu.RLock()
	defer m.mu.RUnlock()

	root, pDir, err := m.openPackRoot(packID)
	if err != nil {
		return fmt.Errorf("pack not found: %w", err)
	}
	defer func() { _ = root.Close() }()

	zw := zip.NewWriter(w)
	defer func() { _ = zw.Close() }()

	err = filepath.Walk(pDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}

		rel, err := filepath.Rel(pDir, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)

		// Core packwiz files and mods/ always ship; only overrides are filtered.
		isCore := relSlash == "pack.toml" || relSlash == "index.toml" || strings.HasPrefix(relSlash, "mods/")
		if !isCore && !shouldBundleOverride(relSlash, o.Overrides) {
			return nil
		}

		zf, err := zw.Create(relSlash)
		if err != nil {
			return err
		}

		f, err := root.Open(rel)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()

		_, err = io.Copy(zf, f)
		return err
	})
	if err != nil {
		return err
	}
	return zw.Close()
}

// RefreshPack re-indexes all mod and override files, recomputing hashes according to packwiz refresh
func (m *Manager) RefreshPack(packID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	root, pDir, err := m.openPackRoot(packID)
	if err != nil {
		return fmt.Errorf("pack not found: %w", err)
	}
	defer func() { _ = root.Close() }()

	pack, err := m.readPack(packID)
	if err != nil {
		return err
	}

	var indexFiles []tomlIndexFile
	err = filepath.Walk(pDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(pDir, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)

		if rel == "pack.toml" || rel == "index.toml" {
			return nil
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		h := sha256.Sum256(data)
		isMeta := strings.HasPrefix(rel, "mods/") && strings.HasSuffix(rel, ".pw.toml")

		indexFiles = append(indexFiles, tomlIndexFile{
			File:     rel,
			Hash:     hex.EncodeToString(h[:]),
			Metafile: isMeta,
		})
		return nil
	})
	if err != nil {
		return err
	}

	idx := tomlIndex{
		HashFormat: "sha256",
		Files:      indexFiles,
	}
	idxBytes, err := toml.Marshal(idx)
	if err != nil {
		return err
	}
	if err := root.WriteFile("index.toml", idxBytes, 0644); err != nil {
		return err
	}

	idxHash := sha256.Sum256(idxBytes)
	versions := map[string]string{
		"minecraft": pack.MCVersion,
	}
	if pack.ModLoader != "" {
		loaderVer := pack.LoaderVersion
		if loaderVer == "" {
			loaderVer = "latest"
		}
		versions[strings.ToLower(pack.ModLoader)] = loaderVer
	}

	options := pack.Options
	if options == nil {
		options = map[string]any{}
	}
	if len(pack.Datapacks) > 0 && pack.DatapackFolder != "" {
		if _, has := options["datapack-folder"]; !has {
			options["datapack-folder"] = pack.DatapackFolder
		}
	}

	tp := tomlPack{
		Name:       pack.Name,
		Author:     pack.Author,
		Version:    pack.Version,
		PackFormat: "packwiz:1.1.0",
		Index: tomlPackIndex{
			File:       "index.toml",
			HashFormat: "sha256",
			Hash:       hex.EncodeToString(idxHash[:]),
		},
		Versions: versions,
		Options:  options,
	}

	packBytes, err := toml.Marshal(tp)
	if err != nil {
		return err
	}

	return root.WriteFile("pack.toml", packBytes, 0644)
}

// AddModFromURL downloads/inspects a direct URL mod and generates a valid .pw.toml
func (m *Manager) AddModFromURL(packID string, req DirectURLModRequest) (*ModItem, error) {
	if req.DownloadURL == "" {
		return nil, fmt.Errorf("download URL is required")
	}

	fileName := req.FileName
	if fileName == "" {
		parts := strings.Split(req.DownloadURL, "/")
		if len(parts) > 0 {
			fileName = strings.Split(parts[len(parts)-1], "?")[0]
		}
		if fileName == "" || !strings.HasSuffix(fileName, ".jar") {
			fileName = "custom-mod.jar"
		}
	}

	name := req.Name
	if name == "" {
		name = strings.TrimSuffix(fileName, ".jar")
	}

	slug := sanitizeSlug(name)
	side := req.Side
	if side == "" {
		side = "both"
	}

	resp, err := m.httpGetSafe(req.DownloadURL)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch download URL: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d when fetching mod URL", resp.StatusCode)
	}

	hasher := sha256.New()
	written, err := io.Copy(hasher, io.LimitReader(resp.Body, 500*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("failed reading mod stream: %w", err)
	}
	hashStr := hex.EncodeToString(hasher.Sum(nil))

	modItem := ModItem{
		Slug:        slug,
		Name:        name,
		FileName:    fileName,
		Side:        side,
		Platform:    "url",
		ProjectID:   slug,
		VersionID:   hashStr[:12],
		DownloadURL: req.DownloadURL,
		FileSize:    written,
		Pinned:      req.Pinned,
		Hash:        hashStr,
		HashFormat:  "sha256",
	}

	if err := m.AddMod(packID, modItem); err != nil {
		return nil, err
	}

	return &modItem, nil
}

func (m *Manager) modrinthClient() *modrinth.Client {
	return modrinth.NewClientWithOptions(nil, modrinth.Options{BaseURL: m.modrinthBaseURL, HTTPClient: m.httpClient})
}
func (m *Manager) curseForgeClient() *fuego.Client {
	options := []fuego.Option{fuego.WithHTTPClient(m.httpClient)}
	if m.curseForgeBaseURL != "" {
		options = append(options, fuego.WithBaseURL(m.curseForgeBaseURL))
	}
	return fuego.NewClient("", nil, options...)
}

// CheckModUpdates queries platform APIs for updates to mods in the pack
func (m *Manager) CheckModUpdates(packID string) ([]ModUpdateInfo, error) {
	return m.CheckModUpdatesContext(context.Background(), packID)
}

func (m *Manager) CheckModUpdatesContext(ctx context.Context, packID string) ([]ModUpdateInfo, error) {
	pack, err := m.GetPack(packID)
	if err != nil {
		return nil, err
	}

	var updates []ModUpdateInfo
	for _, mod := range pack.Mods {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info := ModUpdateInfo{
			Slug:             mod.Slug,
			Name:             mod.Name,
			Platform:         mod.Platform,
			CurrentVersionID: mod.VersionID,
			Pinned:           mod.Pinned,
		}

		if mod.Pinned {
			info.UpdateAvailable = false
			updates = append(updates, info)
			continue
		}

		if mod.Platform == "modrinth" && mod.ProjectID != "" {
			versions, err := m.modrinthClient().GetVersionsWithFilters(ctx, mod.ProjectID, []string{strings.ToLower(pack.ModLoader)}, []string{pack.MCVersion})
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil && len(versions) > 0 {
				latest := versions[0]
				info.LatestVersionID = latest.ID
				if len(latest.Files) > 0 {
					info.LatestFileName = latest.Files[0].Filename
					info.LatestDownloadURL = latest.Files[0].URL
				}
				info.UpdateAvailable = latest.ID != mod.VersionID
			}
		}

		updates = append(updates, info)
	}

	return updates, nil
}

// ApplyModUpdate updates an individual mod with new version details
func (m *Manager) ApplyModUpdate(packID, slug, targetVersionID, targetFileName, targetURL string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	pack, err := m.readPack(packID)
	if err != nil {
		return err
	}

	found := false
	for i, mod := range pack.Mods {
		if mod.Slug == slug {
			pack.Mods[i].VersionID = targetVersionID
			if targetFileName != "" {
				pack.Mods[i].FileName = targetFileName
			}
			if targetURL != "" {
				pack.Mods[i].DownloadURL = targetURL
			}
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("mod not found: %s", slug)
	}

	pack.UpdatedAt = time.Now()
	return m.writePackFiles(pack)
}

// ClonePack creates an independent duplicate of an existing pack
func (m *Manager) ClonePack(packID, newName string) (*Pack, error) {
	pack, err := m.GetPack(packID)
	if err != nil {
		return nil, err
	}

	newID := uuid.New().String()
	name := newName
	if name == "" {
		name = fmt.Sprintf("Copy of %s", pack.Name)
	}

	clonedPack := &Pack{
		ID:            newID,
		Name:          name,
		Author:        pack.Author,
		Version:       pack.Version,
		MCVersion:     pack.MCVersion,
		ModLoader:     pack.ModLoader,
		LoaderVersion: pack.LoaderVersion,
		UpdatedAt:     time.Now(),
		Mods:          make([]ModItem, len(pack.Mods)),
	}
	copy(clonedPack.Mods, pack.Mods)

	srcRoot, srcDir, err := m.openPackRoot(packID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = srcRoot.Close() }()

	baseRoot, err := os.OpenRoot(m.baseDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = baseRoot.Close() }()
	if err := validPackID(newID); err != nil {
		return nil, err
	}
	if err := baseRoot.MkdirAll(newID, 0755); err != nil {
		return nil, err
	}
	destRoot, err := baseRoot.OpenRoot(newID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = destRoot.Close() }()

	// Copy overrides strictly through os.Root, skipping symlinks.
	if err := filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "pack.toml" || rel == "index.toml" || strings.HasPrefix(filepath.ToSlash(rel), "mods/") {
			return nil
		}
		if dir := filepath.Dir(rel); dir != "." {
			if err := destRoot.MkdirAll(dir, 0755); err != nil {
				return err
			}
		}
		data, err := srcRoot.ReadFile(rel)
		if err != nil {
			return err
		}
		if err := destRoot.WriteFile(rel, data, 0644); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.writePackFiles(clonedPack); err != nil {
		return nil, err
	}

	return clonedPack, nil
}

// ListPackFiles lists non-mod override files in the modpack
func (m *Manager) ListPackFiles(packID string) ([]PackFileInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	root, pDir, err := m.openPackRoot(packID)
	if err != nil {
		return nil, fmt.Errorf("pack not found: %w", err)
	}
	defer func() { _ = root.Close() }()

	var files []PackFileInfo
	err = filepath.Walk(pDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(pDir, path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)

		if rel == "pack.toml" || rel == "index.toml" || strings.HasPrefix(rel, "mods/") {
			return nil
		}

		cat := "other"
		if strings.HasPrefix(rel, "config/") {
			cat = "config"
		} else if strings.HasPrefix(rel, "resourcepacks/") {
			cat = "resourcepack"
		} else if strings.HasPrefix(rel, "shaderpacks/") {
			cat = "shaderpack"
		} else if strings.HasPrefix(rel, "datapacks/") {
			cat = "datapack"
		}

		files = append(files, PackFileInfo{
			Path:     rel,
			Size:     info.Size(),
			ModTime:  info.ModTime(),
			Category: cat,
		})
		return nil
	})

	return files, err
}

// SavePackFile writes an override file and updates the pack index
func (m *Manager) SavePackFile(packID, relPath string, r io.Reader) error {
	cleanRel, err := cleanRelativePath(relPath)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPackPath, err)
	}

	root, _, err := m.openPackRoot(packID)
	if err != nil {
		return err
	}
	if dir := filepath.Dir(cleanRel); dir != "." {
		if err := root.MkdirAll(dir, 0755); err != nil {
			_ = root.Close()
			return err
		}
	}

	f, err := root.Create(cleanRel)
	if err != nil {
		_ = root.Close()
		return err
	}

	_, copyErr := io.Copy(f, io.LimitReader(r, 500*1024*1024))
	_ = f.Close()
	if copyErr != nil {
		_ = root.Remove(cleanRel)
		_ = root.Close()
		return copyErr
	}
	_ = root.Close()

	return m.RefreshPack(packID)
}

// DeletePackFile removes an override file and updates the pack index
func (m *Manager) DeletePackFile(packID, relPath string) error {
	cleanRel, err := cleanRelativePath(relPath)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPackPath, err)
	}

	root, _, err := m.openPackRoot(packID)
	if err != nil {
		return err
	}
	removeErr := root.Remove(cleanRel)
	_ = root.Close()
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return removeErr
	}

	return m.RefreshPack(packID)
}

// AddDatapackFile installs a datapack archive into the pack's datapacks override
// directory. The archive is validated as a real Minecraft datapack before it
// lands, repairing the common wrapper-folder packaging mistake when needed.
func (m *Manager) AddDatapackFile(packID, fileName string, r io.Reader) error {
	if err := minecraft.ValidateDatapackFilename(fileName); err != nil {
		return err
	}

	pDir := filepath.Clean(m.packDir(packID))
	target := filepath.Clean(filepath.Join(pDir, "datapacks", fileName))
	if !strings.HasPrefix(target, pDir+string(filepath.Separator)) {
		return fmt.Errorf("path escapes pack directory")
	}
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(target), ".datapack-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op once renamed into place

	written, err := io.Copy(tmp, io.LimitReader(r, minecraft.MaxDatapackBytes+1))
	_ = tmp.Close()
	if err != nil {
		return err
	}
	if written > minecraft.MaxDatapackBytes {
		return fmt.Errorf("datapack exceeds %d bytes", minecraft.MaxDatapackBytes)
	}

	// Reject anything that is not a real datapack before it reaches the pack.
	if err := minecraft.ValidateDatapackArchive(tmpPath); err != nil {
		normalized, nerr := minecraft.NormalizeDatapackArchive(tmpPath)
		if nerr != nil || !normalized {
			return fmt.Errorf("not a valid datapack archive: %w", err)
		}
	}

	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	return m.RefreshPack(packID)
}

// SimulateMigration tests if mods in a pack support a new target Minecraft & loader version
func (m *Manager) SimulateMigration(packID, targetMC, targetLoader string) (*MigrationReport, error) {
	return m.SimulateMigrationContext(context.Background(), packID, targetMC, targetLoader)
}

func (m *Manager) SimulateMigrationContext(ctx context.Context, packID, targetMC, targetLoader string) (*MigrationReport, error) {
	pack, err := m.GetPack(packID)
	if err != nil {
		return nil, err
	}

	report := &MigrationReport{
		PackID:        packID,
		CurrentMC:     pack.MCVersion,
		CurrentLoader: pack.ModLoader,
		TargetMC:      targetMC,
		TargetLoader:  targetLoader,
		TotalMods:     len(pack.Mods),
		Mods:          []MigrationModItem{},
	}

	for _, mod := range pack.Mods {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		item := MigrationModItem{
			Slug:             mod.Slug,
			Name:             mod.Name,
			Platform:         mod.Platform,
			CurrentVersionID: mod.VersionID,
			Compatible:       false,
		}

		if mod.Platform == "modrinth" && mod.ProjectID != "" {
			versions, err := m.modrinthClient().GetVersionsWithFilters(ctx, mod.ProjectID, []string{strings.ToLower(targetLoader)}, []string{targetMC})
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil && len(versions) > 0 {
				item.Compatible = true
				item.TargetVersionID = versions[0].ID
				if len(versions[0].Files) > 0 {
					item.TargetFileName = versions[0].Files[0].Filename
					item.TargetDownloadURL = versions[0].Files[0].URL
				}
				report.CompatibleCount++
			} else {
				report.IncompatibleCount++
			}
		} else {
			// For offline, direct URL, or unqueryable mods, assume compatible if pinned or flag as incompatible
			item.Compatible = true
			report.CompatibleCount++
		}

		report.Mods = append(report.Mods, item)
	}

	return report, nil
}

// ApplyMigration applies target MC and loader version to the pack and upgrades compatible mods
func (m *Manager) ApplyMigration(packID, targetMC, targetLoader string) (*MigrationReport, error) {
	report, err := m.SimulateMigration(packID, targetMC, targetLoader)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	pack, err := m.readPack(packID)
	if err != nil {
		return nil, err
	}

	pack.MCVersion = targetMC
	pack.ModLoader = targetLoader
	pack.UpdatedAt = time.Now()

	// Update compatible mods
	for _, modReport := range report.Mods {
		if modReport.Compatible && modReport.TargetVersionID != "" {
			for i, mod := range pack.Mods {
				if mod.Slug == modReport.Slug {
					pack.Mods[i].VersionID = modReport.TargetVersionID
					if modReport.TargetFileName != "" {
						pack.Mods[i].FileName = modReport.TargetFileName
					}
					if modReport.TargetDownloadURL != "" {
						pack.Mods[i].DownloadURL = modReport.TargetDownloadURL
					}
				}
			}
		}
	}

	if err := m.writePackFiles(pack); err != nil {
		return nil, err
	}

	return report, nil
}
