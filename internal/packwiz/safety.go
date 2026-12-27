// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package packwiz

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/athNdev/carbon-panel/pkg/files"
	"github.com/athNdev/carbon-panel/pkg/utils"
)

// ErrInvalidPackPath marks a rejected pack-relative file path so callers can
// map path validation failures to HTTP 400 / Connect InvalidArgument.
var ErrInvalidPackPath = errors.New("invalid file path")

// cleanRelativePath validates and normalizes a relative path so it cannot be
// absolute, contain NUL bytes, or traverse upward via "..".
func cleanRelativePath(rel string) (string, error) {
	if rel == "" {
		return "", errors.New("path is required")
	}
	if strings.ContainsRune(rel, 0) {
		return "", errors.New("path contains NUL byte")
	}
	if filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return "", fmt.Errorf("invalid relative path: %q", rel)
	}
	normalized := strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(normalized, "/") {
		return "", fmt.Errorf("invalid relative path: %q", rel)
	}
	for _, part := range strings.Split(normalized, "/") {
		if part == ".." {
			return "", fmt.Errorf("path escapes root directory")
		}
	}
	cleaned := filepath.Clean(filepath.FromSlash(normalized))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) || filepath.IsAbs(cleaned) {
		return "", fmt.Errorf("path escapes root directory")
	}
	return cleaned, nil
}

// cleanSingleSegment validates a single filename or slug component (no path
// separators, dot segments, or NUL bytes).
func cleanSingleSegment(name, label string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("%s is required", label)
	}
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("invalid %s", label)
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("invalid %s %q", label, name)
	}
	if filepath.Base(name) != name {
		return "", fmt.Errorf("invalid %s %q", label, name)
	}
	return name, nil
}

// resolveWithinRoot joins rel under root and verifies the result stays
// strictly within root both lexically and after evaluating existing symlinks.
func resolveWithinRoot(root, rel string) (string, error) {
	cleanRel, err := cleanRelativePath(rel)
	if err != nil {
		return "", err
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	target := filepath.Join(rootAbs, cleanRel)
	checked, err := filepath.Rel(rootAbs, target)
	if err != nil {
		return "", err
	}
	if checked == "." || checked == ".." || strings.HasPrefix(checked, ".."+string(filepath.Separator)) || filepath.IsAbs(checked) {
		return "", fmt.Errorf("path escapes root directory")
	}
	if !files.WithinReal(rootAbs, target) {
		return "", fmt.Errorf("path escapes root directory")
	}
	return target, nil
}

// resolvePackDir validates id and returns the confined path to that pack's
// directory beneath m.baseDir.
func (m *Manager) resolvePackDir(id string) (string, error) {
	if err := validPackID(id); err != nil {
		return "", err
	}
	return resolveWithinRoot(m.baseDir, id)
}

// openPackRoot opens an os.Root scoped to the validated pack directory.
func (m *Manager) openPackRoot(id string) (*os.Root, string, error) {
	pDir, err := m.resolvePackDir(id)
	if err != nil {
		return nil, "", err
	}
	root, err := os.OpenRoot(pDir)
	if err != nil {
		return nil, "", err
	}
	return root, pDir, nil
}

// validateDownloadURL checks that rawURL uses http(s), carries no userinfo
// credentials, and resolves only to allowed (non-loopback, non-link-local,
// non-private) IP addresses.
func (m *Manager) validateDownloadURL(rawURL string) (*url.URL, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, errors.New("download URL is required")
	}
	parsed, err := utils.ValidateURL(rawURL, false)
	if err != nil {
		return nil, fmt.Errorf("download URL %s rejected: %w", utils.RedactURL(rawURL), err)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("download URL %s must not contain credentials", utils.RedactURL(rawURL))
	}
	return parsed, nil
}

// httpGetSafe validates rawURL (and every redirect target) against the SSRF
// guard before issuing a GET request using m.httpClient.
func (m *Manager) httpGetSafe(rawURL string) (*http.Response, error) {
	parsed, err := m.validateDownloadURL(rawURL)
	if err != nil {
		return nil, err
	}

	client := *m.httpClient
	prevCheck := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if _, err := m.validateDownloadURL(req.URL.String()); err != nil {
			return err
		}
		if prevCheck != nil {
			return prevCheck(req, via)
		}
		return nil
	}

	var scheme string
	switch parsed.Scheme {
	case "https":
		scheme = "https"
	case "http":
		scheme = "http"
	default:
		return nil, utils.ErrInvalidScheme
	}
	safeURL := &url.URL{
		Scheme:   scheme,
		Host:     parsed.Host,
		Path:     parsed.Path,
		RawPath:  parsed.RawPath,
		RawQuery: parsed.RawQuery,
	}

	req, err := http.NewRequest(http.MethodGet, safeURL.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("invalid download URL %s", utils.RedactURL(rawURL))
	}
	return client.Do(req)
}
