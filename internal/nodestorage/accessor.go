// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

// Package nodestorage routes server file, configuration and content I/O
// through the node that owns the server (ADR 0005). The local accessor is
// confined to the server data root. Remote nodes on shared storage are served
// through the controller's mount of that storage; other remote nodes get a
// typed refusal until a remote adapter is wired, so a controller-local path is
// never silently mistaken for a remote node's storage.
package nodestorage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/athNdev/carbon-panel/internal/storageworker"
)

// ErrUnavailable reports that the owning node's storage adapter is not
// configured. Callers must treat it as a refusal, never fall back to local
// paths for a remote node.
var ErrUnavailable = errors.New("node-aware storage is not configured for this node")

// ErrEscape reports a path that would leave the server data root.
var ErrEscape = errors.New("path escapes the data root")

// ErrSymlink reports an attempt to write through a symbolic link. Writes must
// land on real files inside the data root.
var ErrSymlink = errors.New("cannot write through symbolic link")

// Accessor performs file operations inside one server's data root on the node
// that owns the server. All paths are relative to the root; every operation is
// confined to it.
type Accessor interface {
	OpenRead(context.Context, string) (storageworker.ReadHandle, error)
	BeginWrite(context.Context, string, int64) (storageworker.AtomicWriter, error)
	Stat(rel string) (os.FileInfo, error)
	ReadFile(rel string) ([]byte, error)
	WriteFile(rel string, data []byte) error
	ReadDir(rel string) ([]os.DirEntry, error)
	MkdirAll(rel string) error
	MkdirAllMode(rel string, mode os.FileMode) error
	Remove(rel string) error
	RemoveAll(rel string) error
	Rename(oldRel, newRel string) error
	Root() string
	// Close releases the accessor's handle on the data root. Callers must
	// close accessors they open.
	Close() error
}

// local confines operations to a server data root using os.Root, so no
// relative or absolute path can escape it on any platform.
type local struct {
	root *os.Root
	dir  string
}

// NewLocal returns the accessor for a server data root on this controller.
func NewLocal(dataRoot string) (Accessor, error) {
	abs, err := filepath.Abs(dataRoot)
	if err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(filepath.Dir(abs))
	if err != nil {
		return nil, fmt.Errorf("open storage root: %w", err)
	}
	return &local{root: r, dir: filepath.Base(abs)}, nil
}

func (l *local) Root() string { return filepath.Join(l.root.Name(), l.dir) }

func (l *local) Close() error { return l.root.Close() }

// refuseSymlink preserves the file service's content-safety rule: never write
// through a symbolic link.
func (l *local) refuseSymlink(p string) error {
	if fi, err := l.root.Lstat(p); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %q", ErrSymlink, p)
	}
	return nil
}

// sub resolves a caller path under the data root and rejects anything that
// would escape it. Absolute paths are never legitimate root-relative inputs
// and are rejected outright; traversal segments are cleaned and confined.
func (l *local) sub(rel string) (string, error) {
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || filepath.VolumeName(rel) != "" {
		return "", fmt.Errorf("%w: %q", ErrEscape, rel)
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.Join(l.dir, filepath.FromSlash(rel))))
	if l.dir == "." {
		if !filepath.IsLocal(clean) {
			return "", fmt.Errorf("%w: %q", ErrEscape, rel)
		}
		return clean, nil
	}
	if clean != l.dir && (len(clean) <= len(l.dir)+1 || clean[:len(l.dir)+1] != l.dir+"/") {
		return "", fmt.Errorf("%w: %q", ErrEscape, rel)
	}
	return clean, nil
}

func (l *local) Stat(rel string) (os.FileInfo, error) {
	p, err := l.sub(rel)
	if err != nil {
		return nil, err
	}
	return l.root.Stat(p)
}

func (l *local) ReadFile(rel string) ([]byte, error) {
	r, err := l.OpenRead(context.Background(), rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(io.LimitReader(r, storageworker.SmallFileBytes+1))
	if err == nil && int64(len(b)) > storageworker.SmallFileBytes {
		err = fmt.Errorf("storage: file exceeds small-file limit; use streaming")
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

func (l *local) WriteFile(rel string, data []byte) error {
	if int64(len(data)) > storageworker.SmallFileBytes {
		return fmt.Errorf("storage: file exceeds small-file limit; use streaming")
	}
	w, err := l.BeginWrite(context.Background(), rel, storageworker.SmallFileBytes)
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()
	if _, err = w.Write(data); err != nil {
		return err
	}
	return w.Commit()
}

func (l *local) ReadDir(rel string) ([]os.DirEntry, error) {
	p, err := l.sub(rel)
	if err != nil {
		return nil, err
	}
	// os.Root has no ReadDir; open the directory through the root and read it.
	f, err := l.root.Open(p)
	if err != nil {
		return nil, err
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	return entries, err
}

func (l *local) MkdirAll(rel string) error {
	return l.MkdirAllMode(rel, 0755)
}

func (l *local) MkdirAllMode(rel string, mode os.FileMode) error {
	if mode != 0700 && mode != 0755 {
		return fmt.Errorf("storage: unsupported directory mode %o", mode)
	}
	p, err := l.sub(rel)
	if err != nil {
		return err
	}
	if err := l.root.MkdirAll(l.dir, 0755); err != nil {
		return err
	}
	root, err := l.root.OpenRoot(l.dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if p == l.dir {
		return nil
	}
	p = strings.TrimPrefix(p, l.dir+"/")
	return root.MkdirAll(p, mode)
}

func (l *local) Remove(rel string) error {
	p, err := l.sub(rel)
	if err != nil {
		return err
	}
	return l.root.Remove(p)
}

func (l *local) RemoveAll(rel string) error {
	p, err := l.sub(rel)
	if err != nil {
		return err
	}
	return l.root.RemoveAll(p)
}

func (l *local) Rename(oldRel, newRel string) error {
	o, err := l.sub(oldRel)
	if err != nil {
		return err
	}
	n, err := l.sub(newRel)
	if err != nil {
		return err
	}
	if err := l.refuseSymlink(n); err != nil {
		return err
	}
	if err := l.root.MkdirAll(filepath.ToSlash(filepath.Dir(n)), 0o755); err != nil {
		return err
	}
	return l.root.Rename(o, n)
}

// NodeInfo is the storage-relevant view of a server's node. StorageRoot is
// the node-side root of the shared storage that holds server data directories;
// ControllerStorageRoot is where the controller mounts the same storage
// (empty when the paths are identical on both sides).
type NodeInfo struct {
	ID                    string
	Name                  string
	IsLocal               bool
	StorageRoot           string
	ControllerStorageRoot string
	// Endpoint is the Docker daemon endpoint for this node. It may contain
	// deployment credentials, so callers that persist an allocation identity
	// must sanitise it first; it is never part of a storage path.
	Endpoint string
}

// LocalNode returns the storage view of the controller's own daemon.
func LocalNode() NodeInfo {
	return NodeInfo{Name: "local", IsLocal: true}
}

// IsLegacyLocalNodeID reports whether a node ID designates the controller's
// own daemon on the legacy single-node deployment path. The aliases match the
// ones the Docker client pool accepts.
func IsLegacyLocalNodeID(nodeID string) bool {
	return nodeID == "" || nodeID == "local" || nodeID == "default"
}

// sharedStorageRoot returns the controller-side mount of a node's shared
// storage. The mount paths are identical on both sides when only the node-side
// root is configured.
func sharedStorageRoot(node NodeInfo) string {
	if node.ControllerStorageRoot != "" {
		return node.ControllerStorageRoot
	}
	return node.StorageRoot
}

// MapDataPath maps a server data root to the controller-side directory that
// holds it. Local nodes keep the path unchanged. Remote nodes on shared
// storage are mapped through the controller's mount of that storage: the
// server directory keeps its name under the controller-side root. Other
// remote nodes are refused with ErrUnavailable.
//
// A transport-only node is fail-closed: the instance-owned resolver decides
// whether a remote adapter exists. Passing no resolver (or an explicit nil)
// counts as unconfigured and is refused, so a caller cannot fall back to a
// controller-side path for storage that lives only on the node. A resolver
// with a configured transport still maps the node-side path.
func MapDataPath(node NodeInfo, dataRoot string, resolvers ...*Resolver) (string, error) {
	if node.IsLocal {
		return dataRoot, nil
	}
	if RequiresRemoteTransport(node) {
		var resolver *Resolver
		if len(resolvers) > 0 {
			resolver = resolvers[0]
		}
		if resolver == nil || resolver.transport == nil {
			return "", fmt.Errorf("%w: remote transport is not configured for node %q", ErrUnavailable, node.Name)
		}
		return nodeDataRoot(node, dataRoot), nil
	}
	dir, err := sharedDataDir(node, dataRoot)
	if err != nil {
		return "", err
	}
	root, err := openVerifiedSharedStorage(node)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	return filepath.Join(root.Name(), dir), nil
}

// relUnder returns the cleaned path of p relative to dataRoot. It reports
// false for paths outside the data root.
func relUnder(dataRoot, p string) (string, bool) {
	rel, err := filepath.Rel(dataRoot, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// MapPath maps an arbitrary path under a server data root to its
// controller-side location (see MapDataPath). Paths outside the data root and
// nodes without reachable storage are returned unchanged.
func MapPath(node NodeInfo, dataRoot, p string) string {
	if node.IsLocal {
		return p
	}
	root := sharedStorageRoot(node)
	if root == "" {
		return p
	}
	rel, ok := relUnder(dataRoot, p)
	if !ok {
		return p
	}
	return filepath.Join(root, filepath.Base(dataRoot), rel)
}

// NodePath maps an arbitrary path under a server data root to the node-side
// location that holds it: the Docker bind source for containers on that node.
// Local nodes and nodes without a declared storage root see identical paths
// on both sides, so the path is returned unchanged.
func NodePath(node NodeInfo, dataRoot, p string) string {
	if node.IsLocal || node.StorageRoot == "" {
		return p
	}
	rel, ok := relUnder(dataRoot, p)
	if !ok {
		return p
	}
	return filepath.Join(node.StorageRoot, filepath.Base(dataRoot), rel)
}

// EnsureDataRoot resolves the mapped data root like MapDataPath and creates
// the server directory under it when missing, so restore can target a fresh
// directory. For shared storage it creates the directory through the same
// open mount that passed the node identity check.
func EnsureDataRoot(node NodeInfo, dataRoot string, resolvers ...*Resolver) (string, error) {
	if !node.IsLocal && !RequiresRemoteTransport(node) {
		accessor, err := openSharedDataRoot(node, dataRoot, true)
		if err != nil {
			return "", err
		}
		defer func() { _ = accessor.Close() }()
		return accessor.Root(), nil
	}
	mapped, err := MapDataPath(node, dataRoot, resolvers...)
	if err != nil {
		return "", err
	}
	if node.IsLocal {
		if err := os.MkdirAll(mapped, 0o755); err != nil {
			return "", fmt.Errorf("create data root for node %q: %w", node.Name, err)
		}
	}
	return mapped, nil
}

// ForNode opens node-owned storage using the resolver's transport and context.
func (r *Resolver) ForNode(ctx context.Context, node NodeInfo, dataRoot string) (Accessor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if node.IsLocal {
		return NewLocal(dataRoot)
	}
	if RequiresRemoteTransport(node) {
		var t Transport
		if r != nil {
			t = r.transport
		}
		if t == nil {
			return nil, fmt.Errorf("%w: remote transport is not configured for node %q", ErrUnavailable, node.Name)
		}
		return t.Open(ctx, node, dataRoot)
	}
	accessor, err := openSharedDataRoot(node, dataRoot, true)
	if err != nil {
		return nil, err
	}
	return accessor, nil
}

// IsUnavailable reports whether err is the typed remote-node refusal.
func IsUnavailable(err error) bool {
	return errors.Is(err, ErrUnavailable)
}

// IsEscape reports whether err is a path-escape rejection.
func IsEscape(err error) bool {
	return errors.Is(err, ErrEscape)
}

// IsSymlink reports whether err is a symlink-write refusal.
func IsSymlink(err error) bool {
	return errors.Is(err, ErrSymlink)
}
