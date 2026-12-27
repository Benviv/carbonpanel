// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package files

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/mholt/archives"
)

func FindWorldDir(dataDir string) (string, error) {
	var worldDir string

	err := filepath.WalkDir(dataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// Skip problematic paths
			return nil // Continue walking
		}

		// Skip if not a directory
		if !d.IsDir() {
			return nil
		}

		folderName := d.Name()

		// Check if this directory name matches "world" (case-insensitive)
		if strings.ToLower(folderName) == "world" {
			// Validate it's actually a Minecraft world by checking for level.dat
			levelDatPath := filepath.Join(path, "level.dat")
			if _, err := os.Stat(levelDatPath); err == nil {
				worldDir = path
				// Stop walking once we find a valid world
				return fs.SkipAll
			}
		}

		return nil
	})

	if err != nil && err != fs.SkipAll {
		return "", fmt.Errorf("failed to find world dir in data %s: %w", dataDir, err)
	}

	if worldDir == "" {
		return "", fmt.Errorf("%w in %s", ErrWorldDirNotFound, dataDir)
	}

	return worldDir, nil
}

// ErrWorldDirNotFound is returned when the data directory has no Minecraft
// world (no directory named world that contains level.dat).
var ErrWorldDirNotFound = errors.New("no valid world directory found")

// WorldBytes is the metrics collector's world-directory total: the overworld
// plus sibling nether and end directories when they exist. A missing data
// directory or a first-boot tree with no world is 0, not an error. Other
// walk failures are returned so admission can fail closed.
func WorldBytes(dataDir string) (int64, error) {
	if strings.TrimSpace(dataDir) == "" {
		return 0, nil
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	if !info.IsDir() {
		return 0, fmt.Errorf("world data path %s is not a directory", dataDir)
	}
	worldPaths, err := FindWorldDirs(dataDir)
	if err != nil {
		if errors.Is(err, ErrWorldDirNotFound) {
			return 0, nil
		}
		return 0, err
	}
	var total int64
	for _, worldPath := range worldPaths {
		size, err := CalculateDirSize(worldPath)
		if err != nil {
			return 0, err
		}
		total += size
	}
	return total, nil
}

// Returns the server's world directory along with any sibling world dirs
func FindWorldDirs(dataDir string) ([]string, error) {
	worldDir, err := FindWorldDir(dataDir)
	if err != nil {
		return nil, err
	}

	dirs := []string{worldDir}
	for _, suffix := range []string{"_nether", "_the_end"} {
		dimDir := worldDir + suffix
		if info, err := os.Stat(dimDir); err == nil && info.IsDir() {
			dirs = append(dirs, dimDir)
		}
	}
	return dirs, nil
}

// calculateDirSize calculates the total size of a directory in bytes, including all nested files.
func CalculateDirSize(dirPath string) (int64, error) {
	var totalSize int64

	err := filepath.WalkDir(dirPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// Skip problematic paths
			return nil // Continue walking
		}

		// Skip if it's a directory or symbolic link
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			log.Printf("Error getting info for %s: %v", path, err)
			return nil // Continue walking
		}

		totalSize += info.Size()
		return nil
	})

	if err != nil {
		return 0, fmt.Errorf("failed to walk directory %s: %w", dirPath, err)
	}

	return totalSize, nil
}

func SanitizePathName(name string) string {
	// alphanum + _ + -
	re := regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
	safe := re.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "_")

	// Empty
	if safe == "" {
		safe = "DISCO_GENERIC"
	}
	return safe
}

// Extract archive to destPath
// DefaultMaxExtractedBytes caps the total uncompressed bytes an archive may
// expand to during extraction. A small compressed upload can otherwise expand
// to fill the disk (a decompression bomb).
const DefaultMaxExtractedBytes int64 = 20 << 30 // 20 GiB

// ExtractArchive extracts archivePath into destPath, bounded by
// DefaultMaxExtractedBytes.
func ExtractArchive(ctx context.Context, archivePath string, destPath string, counter *atomic.Int32) (int, error) {
	return ExtractArchiveLimit(ctx, archivePath, destPath, counter, DefaultMaxExtractedBytes)
}

// ExtractLimits is the single bounded-extraction policy used by every archive
// entry point, including modpack imports. MaxBytes is the aggregate uncompressed
// budget; MaxFileBytes bounds one entry; MaxEntries bounds entry count. Zero or
// negative fields fall back to the documented defaults, so callers cannot
// accidentally disable a limit by leaving a field unset.
type ExtractLimits struct {
	MaxBytes     int64
	MaxFileBytes int64
	MaxEntries   int
}

// DefaultExtractLimits mirrors the historical generic-archive contract: 20 GiB
// aggregate, no smaller per-file cap and a generous entry ceiling.
func DefaultExtractLimits() ExtractLimits {
	return ExtractLimits{
		MaxBytes:     DefaultMaxExtractedBytes,
		MaxFileBytes: DefaultMaxExtractedBytes,
		MaxEntries:   1 << 20,
	}
}

// ExtractArchiveLimit is ExtractArchive with an explicit aggregate uncompressed
// budget. It fails rather than writing past maxBytes. Per-file and entry-count
// limits keep their defaults, so existing callers see unchanged behaviour.
func ExtractArchiveLimit(ctx context.Context, archivePath string, destPath string, counter *atomic.Int32, maxBytes int64) (int, error) {
	limits := DefaultExtractLimits()
	if maxBytes > 0 {
		limits.MaxBytes = maxBytes
		limits.MaxFileBytes = maxBytes
	}
	return ExtractArchiveWithLimits(ctx, archivePath, destPath, counter, limits)
}

// ExtractArchiveWithLimits extracts an archive with an explicit, complete limit
// set. It is the one implementation behind both generic extraction and the
// bounded modpack import path. Unsafe entries (symlink/device, traversal) and
// any budget overflow are refused with an explicit error before the offending
// entry is written.
func ExtractArchiveWithLimits(ctx context.Context, archivePath string, destPath string, counter *atomic.Int32, limits ExtractLimits) (int, error) {
	limits = normalizeExtractLimits(limits)
	archiveFile, err := os.Open(archivePath)
	if err != nil {
		return 0, fmt.Errorf("failed to open archive file: %w", err)
	}
	defer archiveFile.Close()

	// Identify archive format
	format, stream, err := archives.Identify(ctx, archivePath, archiveFile)
	if err != nil {
		return 0, fmt.Errorf("failed to identify archive format: %w", err)
	}

	// Is format extractable?
	extractor, ok := format.(archives.Extractor)
	if !ok {
		return 0, fmt.Errorf("format does not support extraction")
	}

	// Make dest
	if err := os.MkdirAll(destPath, 0755); err != nil {
		return 0, fmt.Errorf("failed to create destination directory: %w", err)
	}

	// Extract and walk while recursively extracting
	filesExtracted := 0
	var totalBytes int64
	err = extractor.Extract(ctx, stream, func(ctx context.Context, f archives.FileInfo) error {
		// Reject entries that are not regular files or directories. A symlink
		// (or device/fifo) entry would let the archive point outside the
		// destination on later reads even though we never create it as a link.
		if mode := f.Mode(); !f.IsDir() && !mode.IsRegular() {
			return fmt.Errorf("illegal archive entry type %s: %s", mode.Type(), f.NameInArchive)
		}

		// Build path
		targetPath := filepath.Join(destPath, f.NameInArchive)

		// No sneaky traversals. A symlink-evaluating containment check is
		// required: a string HasPrefix would accept a sibling directory whose
		// name merely starts with destPath (e.g. ../dest-evil), and lexical
		// checks alone would permit writing through pre-existing symlinks.
		if !WithinReal(destPath, targetPath) {
			return fmt.Errorf("illegal file path in archive: %s", f.NameInArchive)
		}

		if f.IsDir() {
			return os.MkdirAll(targetPath, 0755)
		}

		if filesExtracted >= limits.MaxEntries {
			return fmt.Errorf("archive exceeds maximum entry count of %d", limits.MaxEntries)
		}

		// Extract a single regular file entry. Kept as a separate function so
		// the output handle and the archive-reader handle are closed when this
		// entry is done — not held open until the whole extraction finishes
		// (defer in a loop body only runs at function exit).
		if err := extractArchiveEntry(destPath, f, &totalBytes, limits.MaxBytes, limits.MaxFileBytes); err != nil {
			return err
		}

		filesExtracted++
		if counter != nil {
			counter.Add(1)
		}
		return nil
	})

	if err != nil {
		return filesExtracted, fmt.Errorf("failed to extract archive: %w", err)
	}

	return filesExtracted, nil
}

func normalizeExtractLimits(limits ExtractLimits) ExtractLimits {
	defaults := DefaultExtractLimits()
	if limits.MaxBytes <= 0 {
		limits.MaxBytes = defaults.MaxBytes
	}
	if limits.MaxFileBytes <= 0 {
		limits.MaxFileBytes = defaults.MaxFileBytes
	}
	if limits.MaxFileBytes > limits.MaxBytes {
		limits.MaxFileBytes = limits.MaxBytes
	}
	if limits.MaxEntries <= 0 {
		limits.MaxEntries = defaults.MaxEntries
	}
	return limits
}

// extractArchiveEntry extracts one regular-file entry of an archive into
// destPath. It is a separate function (rather than inline code in the
// per-entry callback) so the defers below release both handles — the output
// file and the archive reader — when this entry finishes instead of holding
// one pair of handles per entry for the whole extraction, which exhausts
// file descriptors on large or crafted archives.
func extractArchiveEntry(destPath string, f archives.FileInfo, total *int64, maxBytes, maxFileBytes int64) error {
	targetPath := filepath.Join(destPath, f.NameInArchive)
	if !WithinReal(destPath, targetPath) {
		return fmt.Errorf("illegal file path in archive: %s", f.NameInArchive)
	}

	// Make parent(s)
	parentDir := filepath.Dir(targetPath)
	if err := os.MkdirAll(parentDir, 0755); err != nil {
		return fmt.Errorf("failed to create parent directory: %w", err)
	}

	// If a symlink already exists at targetPath, remove it so we don't write through it
	if fi, err := os.Lstat(targetPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(targetPath); err != nil {
			return fmt.Errorf("failed to remove existing symlink %s: %w", targetPath, err)
		}
	}

	// Create file
	outFile, err := os.Create(targetPath)
	if err != nil {
		return fmt.Errorf("failed to create file %s: %w", targetPath, err)
	}
	defer func() { _ = outFile.Close() }()

	// Open the file from the archive
	rc, err := f.Open()
	if err != nil {
		return fmt.Errorf("failed to open file in archive: %w", err)
	}
	defer func() { _ = rc.Close() }()

	// Copy contents within the remaining aggregate budget. Reading one byte past
	// the limit lets us detect an overshoot and fail instead of writing a
	// decompression bomb to disk.
	remaining := maxBytes - *total
	if remaining <= 0 {
		// The budget is used up, so only an empty entry still fits. This read
		// refuses an entry that holds a byte, and one that cannot be read, which
		// the copy below would take for an empty one.
		var first [1]byte
		if _, rerr := io.ReadFull(rc, first[:]); rerr != io.EOF {
			return fmt.Errorf("archive exceeds maximum extracted size of %d bytes", maxBytes)
		}
	}
	// Write at most the smaller of the remaining aggregate budget and the
	// per-file budget, then peek one byte to detect an overshoot and report
	// which limit was hit. A decompression bomb can never push the on-disk
	// size past either budget.
	budget := remaining
	aggregateLimited := true
	if maxFileBytes > 0 && maxFileBytes < budget {
		budget = maxFileBytes
		aggregateLimited = false
	}
	n, err := io.Copy(outFile, io.LimitReader(rc, budget))
	if err != nil {
		return fmt.Errorf("failed to extract file %s: %w", targetPath, err)
	}
	*total += n
	if n == budget {
		var peek [1]byte
		if m, _ := io.ReadFull(rc, peek[:]); m > 0 {
			if aggregateLimited {
				return fmt.Errorf("archive exceeds maximum extracted size of %d bytes", maxBytes)
			}
			return fmt.Errorf("archive entry %s exceeds maximum file size of %d bytes", f.NameInArchive, maxFileBytes)
		}
	}

	// Set file perms
	if f.Mode() != 0 {
		if err := os.Chmod(targetPath, f.Mode()); err != nil {
			return fmt.Errorf("failed to set mode on extracted file %s: %w", targetPath, err)
		}
	}
	return nil
}

func IsTextFile(path string) bool {
	// Read first 512 bytes to detect content type
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()

	// Read up to 512 bytes
	buffer := make([]byte, 512)
	n, err := file.Read(buffer)
	if err != nil && err != io.EOF {
		return false
	}

	if n == 0 {
		// Empty files are considered text
		return true
	}

	// Check for null bytes (binary indicator)
	if bytes.Contains(buffer[:n], []byte{0}) {
		return false
	}

	// Check if it's valid UTF-8 with printable characters
	for i := range n {
		b := buffer[i]
		// Allow printable ASCII, tabs, newlines, carriage returns
		if b < 32 && b != 9 && b != 10 && b != 13 {
			return false
		}
		// Reject high control characters
		if b == 127 {
			return false
		}
	}

	return true
}

// These get zip.Store (no compression) to avoid wasting CPU.
var compressedExts = map[string]bool{
	// Archives
	".zip": true, ".gz": true, ".bz2": true, ".xz": true, ".7z": true,
	".rar": true, ".lz": true, ".zst": true, ".lz4": true, ".br": true,
	".tgz": true, ".tbz2": true, ".txz": true,
	// Images
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".avif": true,
	// Audio
	".mp3": true, ".aac": true, ".ogg": true, ".opus": true, ".flac": true, ".m4a": true,
	// Video
	".mp4": true, ".mkv": true, ".avi": true, ".webm": true, ".mov": true, ".flv": true, ".m4v": true,
	// Java / packages (already zip-based)
	".jar": true, ".war": true, ".ear": true, ".deb": true, ".rpm": true, ".whl": true,
	// Game-specific
	".mcworld": true, ".mcpack": true,
	// Documents (zip-based internally)
	".docx": true, ".xlsx": true, ".pptx": true,
}

// Get zip.Store for compressed, else zip.Deflate
func zipMethod(name string) uint16 {
	ext := strings.ToLower(filepath.Ext(name))
	if compressedExts[ext] {
		return zip.Store
	}
	return zip.Deflate
}

// CreateZipToWriter writes a zip archive of the given paths to the writer.
// basePath is the root directory used to calculate relative paths in the archive.
// When compress is false all entries are stored uncompressed.
// Returns the number of files archived.
func CreateZipToWriter(paths []string, basePath string, w io.Writer, compress bool, skip ...func(string) bool) (count int, err error) {
	zw := zip.NewWriter(w)
	defer func() {
		if closeErr := zw.Close(); closeErr != nil {
			if err == nil {
				err = fmt.Errorf("failed to finalize zip archive: %w", closeErr)
			} else {
				err = fmt.Errorf("%w (archive close: %v)", err, closeErr)
			}
		}
	}()

	method := func(name string) uint16 {
		if !compress {
			return zip.Store
		}
		return zipMethod(name)
	}

	var skipRel func(string) bool
	if len(skip) > 0 {
		skipRel = skip[0]
	}

	for _, p := range paths {
		fullPath := filepath.Join(basePath, p)
		info, err := os.Stat(fullPath)
		if err != nil {
			return count, fmt.Errorf("failed to stat %s: %w", p, err)
		}

		if info.IsDir() {
			err = filepath.WalkDir(fullPath, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !WithinReal(basePath, path) {
					// Skip symlinks or entries that escape basePath
					return nil
				}
				rel, _ := filepath.Rel(basePath, path)
				if skipRel != nil && skipRel(rel) {
					if d.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
				if d.IsDir() {
					// Add directory entry with trailing slash
					_, err := zw.Create(rel + "/")
					return err
				}
				fi, err := d.Info()
				if err != nil {
					return err
				}
				if fi.Mode()&fs.ModeSymlink != 0 {
					// The open below follows the link, so what is written is
					// what its target holds. The entry is described from the
					// target too, like a link listed by its own path. Marked as
					// a link it would carry a file's bytes where a link keeps
					// its destination, and extraction refuses a link. The link
					// stayed inside basePath when that was checked above.
					if target, serr := os.Stat(path); serr == nil {
						fi = target
					}
				}
				header, err := zip.FileInfoHeader(fi)
				if err != nil {
					return err
				}
				header.Name = rel
				header.Method = method(rel)
				writer, err := zw.CreateHeader(header)
				if err != nil {
					return err
				}
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				// Explicit close (no defer): this callback runs once per file
				// and a defer would pile up one open handle per entry.
				_, err = io.Copy(writer, f)
				closeErr := f.Close()
				if err != nil {
					return err
				}
				if closeErr != nil {
					return closeErr
				}
				count++
				return nil
			})
			if err != nil {
				return count, fmt.Errorf("failed to add directory %s to zip: %w", p, err)
			}
		} else {
			if !WithinReal(basePath, fullPath) {
				return count, fmt.Errorf("invalid path: %s", p)
			}
			if skipRel != nil && skipRel(p) {
				continue
			}
			header, err := zip.FileInfoHeader(info)
			if err != nil {
				return count, fmt.Errorf("failed to create header for %s: %w", p, err)
			}
			header.Name = p
			header.Method = method(p)
			writer, err := zw.CreateHeader(header)
			if err != nil {
				return count, fmt.Errorf("failed to create zip entry for %s: %w", p, err)
			}
			f, err := os.Open(fullPath)
			if err != nil {
				return count, fmt.Errorf("failed to open %s: %w", p, err)
			}
			_, err = io.Copy(writer, f)
			f.Close()
			if err != nil {
				return count, fmt.Errorf("failed to write %s to zip: %w", p, err)
			}
			count++
		}
	}
	return count, nil
}

// CreateZipArchive creates a zip archive file on disk from the given paths.
func CreateZipArchive(paths []string, basePath string, destPath string, compress bool, skip ...func(string) bool) (count int, err error) {
	f, err := os.Create(destPath)
	if err != nil {
		return 0, fmt.Errorf("failed to create archive file: %w", err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			if err == nil {
				err = fmt.Errorf("failed to close archive file: %w", closeErr)
			}
		}
		if err != nil {
			_ = os.Remove(destPath)
		}
	}()

	count, err = CreateZipToWriter(paths, basePath, f, compress, skip...)
	if err != nil {
		return 0, err
	}
	return count, nil
}

// CopyDir recursively copies a directory tree from src to dst.
func CopyDir(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("failed to stat source: %w", err)
	}
	if err := os.MkdirAll(dst, srcInfo.Mode()); err != nil {
		return fmt.Errorf("failed to create destination: %w", err)
	}

	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !WithinReal(src, path) {
			return nil
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if !WithinReal(dst, target) {
			return fmt.Errorf("destination target escapes destination root: %s", target)
		}

		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		return CopyFile(path, target)
	})
}

func CopyFile(src, dst string) error {
	// Prevent copying a file onto itself — os.Create truncates before io.Copy reads.
	if filepath.Clean(src) == filepath.Clean(dst) {
		return fmt.Errorf("source and destination are the same file: %s", src)
	}

	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	dstFile, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer dstFile.Close()

	_, err = io.Copy(dstFile, srcFile)
	if err != nil {
		return err
	}

	return dstFile.Sync()
}

// Within reports whether target resolves to root itself or a path inside root.
//
// It is a boundary check, not a string prefix check: a sibling directory whose
// name merely shares root's prefix (root=/data/srv, target=/data/srv-evil/x) is
// NOT within root. Absolute targets outside root and targets that escape via
// ".." are rejected.
func Within(root, target string) bool {
	if root == "" || target == "" {
		return false
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." {
		return false
	}
	return !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// WithinReal reports whether target (when existing, or its closest existing ancestor
// if target does not yet exist) resolves strictly to root itself or within root
// after evaluating all symbolic links.
//
// It first performs a lexical boundary check via Within. Then it canonicalizes
// root and target (or target's closest existing parent) via filepath.EvalSymlinks
// to ensure no symlink points outside root.
func WithinReal(root, target string) bool {
	if !Within(root, target) {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot, err = filepath.Abs(root)
		if err != nil {
			return false
		}
	}

	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	targetAbs, err := filepath.Abs(target)
	if err != nil {
		return false
	}

	rel, err := filepath.Rel(rootAbs, targetAbs)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}

	cleanRealRoot := filepath.Clean(realRoot)
	rootPrefix := strings.TrimSuffix(cleanRealRoot, string(os.PathSeparator)) + string(os.PathSeparator)
	components := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	current := cleanRealRoot

	for _, comp := range components {
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			return false
		}

		next := filepath.Join(current, comp)
		if !strings.HasPrefix(next, rootPrefix) {
			return false
		}
		fi, err := os.Lstat(next)
		if os.IsNotExist(err) {
			// Once a path component does not exist, any subsequent components
			// are non-existent children within current. Since current is already
			// verified to be within realRoot, the non-existent leaf cannot escape.
			return true
		}
		if err != nil {
			return false
		}

		if fi.Mode()&os.ModeSymlink != 0 {
			linkDest, err := os.Readlink(next)
			if err != nil {
				return false
			}
			var resolvedDest string
			if filepath.IsAbs(linkDest) {
				resolvedDest = filepath.Clean(linkDest)
			} else {
				resolvedDest = filepath.Clean(filepath.Join(current, linkDest))
			}

			evalDest, err := filepath.EvalSymlinks(resolvedDest)
			if err == nil {
				if !Within(realRoot, evalDest) {
					return false
				}
				current = evalDest
			} else if os.IsNotExist(err) {
				// Broken symlink. Ensure its target destination is within realRoot.
				if !Within(realRoot, resolvedDest) {
					return false
				}
				current = resolvedDest
			} else {
				return false
			}
		} else {
			current = next
			if !Within(realRoot, current) {
				return false
			}
		}
	}

	return Within(realRoot, current)
}

// ErrEmptyRoot, ErrAbsolutePath, and ErrPathEscapes are returned by ResolveInRoot.
var (
	ErrEmptyRoot    = errors.New("files: empty root")
	ErrAbsolutePath = errors.New("files: absolute path")
	ErrPathEscapes  = errors.New("files: path escapes root")
)

// ResolveInRoot cleans rel against root and returns the absolute path.
// Callers use this instead of a string prefix. An empty rel names the root.
// An absolute rel is rejected. The path is returned only when WithinReal
// accepts it, so a symlink that leaves root is an error.
func ResolveInRoot(root, rel string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", ErrEmptyRoot
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if rel == "" || rel == "." {
		if !WithinReal(rootAbs, rootAbs) {
			return "", ErrPathEscapes
		}
		return rootAbs, nil
	}
	if filepath.IsAbs(rel) {
		return "", ErrAbsolutePath
	}
	cleaned := filepath.Clean(rel)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", ErrPathEscapes
	}
	target := filepath.Join(rootAbs, cleaned)
	if !WithinReal(rootAbs, target) {
		return "", ErrPathEscapes
	}
	return target, nil
}

// SHA256File calculates and returns the hex-encoded SHA256 hash of a file on disk.
func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyZipArchive opens the zip archive and reads every entry so that stored
// file CRCs are verified.
func VerifyZipArchive(path string) error {
	r, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	for _, f := range r.File {
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("entry %s: %w", f.Name, err)
		}
		_, copyErr := io.Copy(io.Discard, rc)
		closeErr := rc.Close()
		if copyErr != nil {
			return fmt.Errorf("entry %s: %w", f.Name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("entry %s: %w", f.Name, closeErr)
		}
	}
	return nil
}
