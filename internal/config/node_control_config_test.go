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
	proxy := ProxyConfig{BindHost: "0.0.0.0", ListenPort: 25565, ListenPorts: []int{25566}}
	disabled := NodeControlConfig{Enabled: false}
	require.NoError(t, validateNodeControlConfig(srv, proxy, &disabled))

	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte("placeholder"), 0o600))
		return p
	}
	valid := NodeControlConfig{
		Enabled:         true,
		ListenAddr:      " 127.0.0.1:8443 ",
		ServerCertFile:  " " + write("server.crt") + " ",
		ServerKeyFile:   write("server.key"),
		ClientCAFile:    write("ca.crt"),
		ClientCAKeyFile: write("ca.key"),
		Topology:        " direct_tls ",
	}
	require.NoError(t, validateNodeControlConfig(srv, proxy, &valid))
	require.Equal(t, "127.0.0.1:8443", valid.ListenAddr)
	require.Equal(t, "direct_tls", valid.Topology)
	require.Equal(t, filepath.Join(dir, "server.crt"), valid.ServerCertFile)

	l4 := valid
	l4.Topology = "l4_passthrough"
	require.NoError(t, validateNodeControlConfig(srv, proxy, &l4))

	missingAddr := valid
	missingAddr.ListenAddr = ""
	require.ErrorContains(t, validateNodeControlConfig(srv, proxy, &missingAddr), "listen_addr")

	colliding := valid
	colliding.ListenAddr = "localhost:08080"
	require.ErrorContains(t, validateNodeControlConfig(srv, proxy, &colliding), "collides")

	collidingProxy := valid
	collidingProxy.ListenAddr = "127.0.0.1:25565"
	require.ErrorContains(t, validateNodeControlConfig(srv, proxy, &collidingProxy), "proxy listen_port")

	collidingProxyList := valid
	collidingProxyList.ListenAddr = "[::]:25566"
	require.ErrorContains(t, validateNodeControlConfig(srv, proxy, &collidingProxyList), "proxy listen_ports")

	badTopo := valid
	badTopo.Topology = "http_proxy"
	require.ErrorContains(t, validateNodeControlConfig(srv, proxy, &badTopo), "topology")

	missingKey := valid
	missingKey.ClientCAKeyFile = filepath.Join(dir, "absent.key")
	require.ErrorContains(t, validateNodeControlConfig(srv, proxy, &missingKey), "client_ca_key_file")

	emptyFile := filepath.Join(dir, "empty.key")
	require.NoError(t, os.WriteFile(emptyFile, nil, 0o600))
	emptyKey := valid
	emptyKey.ServerKeyFile = emptyFile
	require.ErrorContains(t, validateNodeControlConfig(srv, proxy, &emptyKey), "non-empty regular file")

	dirKey := valid
	dirKey.ServerCertFile = dir
	require.ErrorContains(t, validateNodeControlConfig(srv, proxy, &dirKey), "non-empty regular file")
}

func TestNodeControlEnvDefaultsBinding(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte("placeholder"), 0o600))
		return p
	}
	t.Setenv("CARBONPANEL_NODE_CONTROL_ENABLED", "true")
	t.Setenv("CARBONPANEL_NODE_CONTROL_LISTEN_ADDR", "127.0.0.1:8444")
	t.Setenv("CARBONPANEL_NODE_CONTROL_SERVER_CERT_FILE", write("server.crt"))
	t.Setenv("CARBONPANEL_NODE_CONTROL_SERVER_KEY_FILE", write("server.key"))
	t.Setenv("CARBONPANEL_NODE_CONTROL_CLIENT_CA_FILE", write("ca.crt"))
	t.Setenv("CARBONPANEL_NODE_CONTROL_CLIENT_CA_KEY_FILE", write("ca.key"))
	t.Setenv("CARBONPANEL_NODE_CONTROL_TOPOLOGY", "direct_tls")

	cfg, err := Load("")
	require.NoError(t, err)
	require.True(t, cfg.NodeControl.Enabled)
	require.Equal(t, "127.0.0.1:8444", cfg.NodeControl.ListenAddr)
}
