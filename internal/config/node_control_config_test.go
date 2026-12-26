// SPDX-License-Identifier: MPL-2.0
package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateNodeControlConfig(t *testing.T) {
	srv := ServerConfig{Host: "0.0.0.0", Port: "8080"}
	require.NoError(t, validateNodeControlConfig(srv, NodeControlConfig{Enabled: false}))

	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte("placeholder"), 0o600))
		return p
	}
	valid := NodeControlConfig{
		Enabled:         true,
		ListenAddr:      "127.0.0.1:8443",
		ServerCertFile:  write("server.crt"),
		ServerKeyFile:   write("server.key"),
		ClientCAFile:    write("ca.crt"),
		ClientCAKeyFile: write("ca.key"),
		Topology:        "direct_tls",
	}
	require.NoError(t, validateNodeControlConfig(srv, valid))

	l4 := valid
	l4.Topology = "l4_passthrough"
	require.NoError(t, validateNodeControlConfig(srv, l4))

	missingAddr := valid
	missingAddr.ListenAddr = ""
	require.ErrorContains(t, validateNodeControlConfig(srv, missingAddr), "listen_addr")

	colliding := valid
	colliding.ListenAddr = "127.0.0.1:8080"
	require.ErrorContains(t, validateNodeControlConfig(srv, colliding), "collides")

	badTopo := valid
	badTopo.Topology = "http_proxy"
	require.ErrorContains(t, validateNodeControlConfig(srv, badTopo), "topology")

	missingKey := valid
	missingKey.ClientCAKeyFile = filepath.Join(dir, "absent.key")
	require.ErrorContains(t, validateNodeControlConfig(srv, missingKey), "client_ca_key_file")

	emptyFile := filepath.Join(dir, "empty.key")
	require.NoError(t, os.WriteFile(emptyFile, nil, 0o600))
	emptyKey := valid
	emptyKey.ServerKeyFile = emptyFile
	require.ErrorContains(t, validateNodeControlConfig(srv, emptyKey), "non-empty regular file")

	dirKey := valid
	dirKey.ServerCertFile = dir
	require.ErrorContains(t, validateNodeControlConfig(srv, dirKey), "non-empty regular file")
}
