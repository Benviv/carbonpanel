// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package worldview

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	"github.com/athNdev/carbon-panel/internal/nodestorage"
	"github.com/athNdev/carbon-panel/internal/storageworker"
	"github.com/athNdev/carbon-panel/internal/worldterrain"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

type recordingAccessor struct {
	nodestorage.Accessor
	opened []string
}

func (a *recordingAccessor) OpenRead(ctx context.Context, rel string) (storageworker.ReadHandle, error) {
	a.opened = append(a.opened, rel)
	return a.Accessor.OpenRead(ctx, rel)
}

// bedrockLevelData builds a minimal Bedrock level.dat: the eight-byte
// little-endian header followed by an empty little-endian NBT compound.
func bedrockLevelData() []byte {
	nbt := []byte{0x0a, 0, 0, 0}
	data := make([]byte, 8, 8+len(nbt))
	binary.LittleEndian.PutUint32(data[:4], 8)
	binary.LittleEndian.PutUint32(data[4:8], uint32(len(nbt)))
	return append(data, nbt...)
}

func writeBedrockWorld(t *testing.T, root, level string) {
	t.Helper()
	dir := filepath.Join(root, level)
	if err := os.MkdirAll(filepath.Join(dir, "db"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "level.dat"), bedrockLevelData(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "region"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A Java-looking region file must stay unread after the Bedrock refusal.
	if err := os.WriteFile(filepath.Join(dir, "region", "r.0.0.mca"), []byte("not a Java region"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestBedrockLevelRefusedWithoutJavaRegionReadFixture proves a Bedrock/leveldb
// save is classified as unsupported from its level.dat and that no Java region
// file is opened, so Bedrock chunks are never parsed as Java Anvil data.
func TestBedrockLevelRefusedWithoutJavaRegionReadFixture(t *testing.T) {
	const level = "bedrock-world"
	root := t.TempDir()
	writeBedrockWorld(t, root, level)

	acc, err := nodestorage.NewLocal(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = acc.Close() }()
	rec := &recordingAccessor{Accessor: acc}
	if _, err := readNativeLevel(context.Background(), rec, level); !errors.Is(err, worldterrain.ErrTerrainUnsupported) {
		t.Fatalf("Bedrock level = %v, want ErrTerrainUnsupported", err)
	}
	want := path.Join(level, "level.dat")
	if len(rec.opened) != 1 || rec.opened[0] != want {
		t.Fatalf("opened %v, want only %q", rec.opened, want)
	}
}

// TestDecodeNativeLevelRefusalsFixture covers truncated and oversized
// level.dat inputs. Every malformed shape gets a defined error instead of a
// panic or an unbounded read.
func TestDecodeNativeLevelRefusalsFixture(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"empty", nil, worldterrain.ErrTerrainUnsupported},
		{"gzip-header-only", []byte{0x1f, 0x8b, 0x08}, worldterrain.ErrTerrainUnsupported},
		{"truncated-nbt", []byte{0x0a, 0}, worldterrain.ErrTerrainUnsupported},
		{"garbage", []byte("not NBT or gzip"), worldterrain.ErrTerrainUnsupported},
		{"oversized", make([]byte, nativeLevelLimit+1), errNativeSourceAbsent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const level = "fixture-world"
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, level), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, level, "level.dat"), tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			acc, err := nodestorage.NewLocal(root)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = acc.Close() }()
			if _, err := readNativeLevel(context.Background(), acc, level); !errors.Is(err, tc.want) {
				t.Fatalf("level.dat refusal = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestBedrockWorldSessionRefusedFixture proves the RPC surface refuses a
// Bedrock world with the explicit unsupported-format reason and issues no map
// session key.
func TestBedrockWorldSessionRefusedFixture(t *testing.T) {
	const serverID, level = "bedrock-server", "bedrock-world"
	f := &nativeScopeFixture{fakeStore: newFakeStore()}
	root := t.TempDir()
	writeBedrockWorld(t, root, level)
	f.addServer(serverID, "default")
	f.servers[serverID].DataPath = root
	f.setLevelName(serverID, level)
	service := NewService(ServiceDeps{
		Store:      f,
		Authorizer: &fakeEnforcer{allow: func([]string, string, string, string) (bool, error) { return true, nil }},
		Native:     NewNativeMap(f, nodestorage.NewResolver(nil)),
	})

	resp, err := service.GetWorldViewSession(svcCtx("bedrock-viewer", "user"), connect.NewRequest(&v1.GetWorldViewSessionRequest{
		ServerId: serverID,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.GetState() != v1.RendererState_RENDERER_STATE_UNSUPPORTED {
		t.Fatalf("state = %v, want unsupported", resp.Msg.GetState())
	}
	if resp.Msg.GetReason() != nativeFormatUnsupported {
		t.Fatalf("reason = %q, want %q", resp.Msg.GetReason(), nativeFormatUnsupported)
	}
	if resp.Msg.GetProxyPath() != "" {
		t.Fatalf("Bedrock world received a map proxy path: %q", resp.Msg.GetProxyPath())
	}
	if service.SessionRegistry().Len() != 0 {
		t.Fatalf("Bedrock world issued %d map session(s)", service.SessionRegistry().Len())
	}
}
