// SPDX-License-Identifier: MPL-2.0
package rpc

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/auth"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/noderuntime/enroll"
	"github.com/athNdev/carbon-panel/internal/noderuntime/native"
	"github.com/athNdev/carbon-panel/internal/rbac"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	conn "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/gorm"
)

func writeNodeControlTestPKI(t *testing.T) config.NodeControlConfig {
	t.Helper()
	dir := t.TempDir()
	now := time.Now().Truncate(time.Second)

	// Signing CA for managed-node client certificates.
	caPub, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-node-ca"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caKeyDER, err := x509.MarshalPKCS8PrivateKey(caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCertFile := filepath.Join(dir, "ca.crt")
	caKeyFile := filepath.Join(dir, "ca.key")
	if err := os.WriteFile(caCertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caKeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: caKeyDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	// TLS 1.3 serving certificate for loopback listener.
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:    []string{"localhost"},
		NotBefore:   now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, srvTmpl, &srvKey.PublicKey, srvKey)
	if err != nil {
		t.Fatal(err)
	}
	srvKeyDER, err := x509.MarshalPKCS8PrivateKey(srvKey)
	if err != nil {
		t.Fatal(err)
	}
	srvCertFile := filepath.Join(dir, "server.crt")
	srvKeyFile := filepath.Join(dir, "server.key")
	if err := os.WriteFile(srvCertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srvKeyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: srvKeyDER}), 0o600); err != nil {
		t.Fatal(err)
	}

	return config.NodeControlConfig{
		Enabled:         true,
		ListenAddr:      "127.0.0.1:0",
		ServerCertFile:  srvCertFile,
		ServerKeyFile:   srvKeyFile,
		ClientCAFile:    caCertFile,
		ClientCAKeyFile: caKeyFile,
		Topology:        "direct_tls",
	}
}

func TestNodeControlHandlerEndToEndAndFailClosed(t *testing.T) {
	ctx := t.Context()
	const nodeID = "managed-node-1"
	const password = "NodeControlPass123!"
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateNode(ctx, &storage.Node{
		ID: nodeID, Name: "Managed Node 1", Host: "agent://managed-node-1",
		EndpointGeneration: 2, Enabled: true, Status: storage.NodeStatusOffline,
	}); err != nil {
		t.Fatal(err)
	}
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SetPermissionsForRole("user", []rbac.Permission{
		{Resource: rbac.ResourceNodes, Action: rbac.ActionCreate, ObjectID: nodeID},
		{Resource: rbac.ResourceNodes, Action: rbac.ActionUpdate, ObjectID: nodeID},
	}); err != nil {
		t.Fatal(err)
	}
	manager, err := auth.NewManager(store, enforcer, &config.AuthConfig{
		Local: config.LocalConfig{Enabled: true}, AnonymousAccess: true, SessionTimeout: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	operator, err := manager.CreateLocalUser(ctx, "nc-operator", "", password)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AssignRole(ctx, operator.ID, "user", "local"); err != nil {
		t.Fatal(err)
	}
	_, _, token, _, err := manager.Login(ctx, operator.Username, password)
	if err != nil {
		t.Fatal(err)
	}

	ncCfg := writeNodeControlTestPKI(t)
	panel := &Server{store: store, authManager: manager, enforcer: enforcer}
	handler, tlsCfg, err := panel.NodeControlHandler(ctx, ncCfg)
	if err != nil {
		t.Fatal(err)
	}

	// Plain HTTP must be refused with 403.
	plainRec := httptest.NewRecorder()
	plainReq := httptest.NewRequest(http.MethodPost, conn.NodeControlServiceNegotiateVersionProcedure, nil)
	handler.ServeHTTP(plainRec, plainReq)
	if plainRec.Code != http.StatusForbidden {
		t.Fatalf("plain HTTP returned %d, want 403", plainRec.Code)
	}

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = tlsCfg
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	srvPEM, err := os.ReadFile(ncCfg.ServerCertFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(srvPEM) {
		t.Fatal("failed to trust test serving certificate")
	}
	makeClient := func(cert *tls.Certificate) conn.NodeControlServiceClient {
		tc := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
		if cert != nil {
			tc.Certificates = []tls.Certificate{*cert}
		}
		return conn.NewNodeControlServiceClient(&http.Client{
			Transport: &http.Transport{TLSClientConfig: tc, ForceAttemptHTTP2: true},
		}, srv.URL)
	}

	bootstrap := makeClient(nil)

	// Runtime RPCs must refuse calls without a client certificate.
	if _, err := bootstrap.NegotiateVersion(ctx, connect.NewRequest(&v1.NegotiateVersionRequest{NodeId: nodeID})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("unauthenticated NegotiateVersion returned %v", err)
	}

	// Enrollment lifecycle: Create -> BeginChallenge -> Claim.
	runtimeDir := t.TempDir()
	bundle, createMsg, err := enroll.GenerateNodeBundle(runtimeDir, nodeID, "Managed Node 1")
	if err != nil {
		t.Fatal(err)
	}
	createReq := connect.NewRequest(createMsg)
	createReq.Header().Set("Authorization", "Bearer "+token)
	created, err := bootstrap.CreateEnrollment(ctx, createReq)
	if err != nil {
		t.Fatal(err)
	}
	enrollID := created.Msg.GetEnrollment().GetEnrollmentId()
	challenge, err := bootstrap.BeginEnrollmentChallenge(ctx, connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollID}))
	if err != nil {
		t.Fatal(err)
	}
	if got := challenge.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("BeginEnrollmentChallenge Cache-Control = %q, want no-store", got)
	}
	claimMsg, err := bundle.BuildClaim(enrollID, challenge.Msg, createMsg.GetRequiredCapabilities())
	if err != nil {
		t.Fatal(err)
	}

	// Bootstrap RPCs must refuse Authorization and Cookie headers even on valid payloads.
	for _, hdr := range []struct {
		name, value string
	}{
		{"Authorization", "Bearer " + token},
		{"Cookie", "carbonpanel_session=synthetic"},
	} {
		beginHdrReq := connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollID})
		beginHdrReq.Header().Set(hdr.name, hdr.value)
		if _, err := bootstrap.BeginEnrollmentChallenge(ctx, beginHdrReq); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "bootstrap domain required") {
			t.Fatalf("BeginEnrollmentChallenge with %s returned %v, want PermissionDenied/bootstrap domain required", hdr.name, err)
		}
		claimHdrReq := connect.NewRequest(proto.CloneOf(claimMsg))
		claimHdrReq.Header().Set(hdr.name, hdr.value)
		if _, err := bootstrap.ClaimEnrollment(ctx, claimHdrReq); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "bootstrap domain required") {
			t.Fatalf("ClaimEnrollment with %s returned %v, want PermissionDenied/bootstrap domain required", hdr.name, err)
		}
	}

	// Clean claim succeeds afterwards, proving the refused calls did not consume the challenge.
	claimed, err := bootstrap.ClaimEnrollment(ctx, connect.NewRequest(claimMsg))
	if err != nil {
		t.Fatal(err)
	}
	if got := claimed.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("ClaimEnrollment Cache-Control = %q, want no-store", got)
	}
	if claimed.Msg.GetIdentity().GetEndpointGeneration() != 2 {
		t.Fatalf("EndpointGeneration = %d, want 2", claimed.Msg.GetIdentity().GetEndpointGeneration())
	}

	// Build mTLS client using enrolled cert and node private key persisted in runtimeDir.
	privRaw, err := os.ReadFile(filepath.Join(runtimeDir, "enrollment.private"))
	if err != nil {
		t.Fatal(err)
	}
	if len(privRaw) < ed25519.PrivateKeySize {
		t.Fatalf("enrollment.private too short: %d bytes", len(privRaw))
	}
	nodeKey := ed25519.PrivateKey(privRaw[len(privRaw)-ed25519.PrivateKeySize:])
	nodeCert := tls.Certificate{
		Certificate: [][]byte{claimed.Msg.GetEnrolledClientCertificateDer()},
		PrivateKey:  nodeKey,
	}
	nodeClient := makeClient(&nodeCert)

	// NegotiateVersion (cross-node denied, own node allowed).
	if _, err := nodeClient.NegotiateVersion(ctx, connect.NewRequest(&v1.NegotiateVersionRequest{NodeId: "other-node"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-node NegotiateVersion returned %v", err)
	}
	neg, err := nodeClient.NegotiateVersion(ctx, connect.NewRequest(&v1.NegotiateVersionRequest{
		NodeId: nodeID,
		Endpoint: &v1.VersionNegotiation{
			ProtocolVersion:     native.ProtocolVersion,
			MinSupportedVersion: native.MinSupportedVersion,
			MaxSupportedVersion: native.MaxSupportedVersion,
		},
	}))
	if err != nil || !neg.Msg.GetSupported() {
		t.Fatalf("NegotiateVersion failed: resp=%v err=%v", neg, err)
	}

	// OpenControlSession pins daemon ID and refuses silent rebind.
	if _, err := nodeClient.OpenControlSession(ctx, connect.NewRequest(&v1.OpenControlSessionRequest{
		Identity: &v1.NodeIdentity{NodeId: nodeID, DaemonId: "daemon-A"},
	})); err != nil {
		t.Fatalf("OpenControlSession failed: %v", err)
	}
	if _, err := nodeClient.OpenControlSession(ctx, connect.NewRequest(&v1.OpenControlSessionRequest{
		Identity: &v1.NodeIdentity{NodeId: nodeID, DaemonId: "daemon-B"},
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("daemon rebind returned %v, want PermissionDenied", err)
	}

	// ReportPreflight + ReportHealth validate envelope & hash and persist metadata.
	makeEnvelope := func(opID string, report proto.Message, caps *v1.NodeCapabilities) *v1.OperationEnvelope {
		hash, hErr := enroll.ReportHash(report)
		if hErr != nil {
			t.Fatal(hErr)
		}
		return &v1.OperationEnvelope{
			OperationId:          opID,
			NodeId:               nodeID,
			EndpointGeneration:   2,
			CredentialGeneration: claimed.Msg.GetCredentialGeneration(),
			RequestHash:          hash,
			Deadline:             timestamppb.New(time.Now().Add(time.Minute)),
			CapabilitySnapshot:   caps,
		}
	}
	caps := &v1.NodeCapabilities{ProtocolVersion: native.ProtocolVersion, AgentVersion: "test"}
	preflight := &v1.NodePreflightReport{NodeId: nodeID, Status: v1.NodePreflightStatus_NODE_PREFLIGHT_STATUS_PASSED}
	if _, err := nodeClient.ReportPreflight(ctx, connect.NewRequest(&v1.ReportPreflightRequest{
		Report: preflight, Envelope: makeEnvelope("op-pre-1", preflight, caps),
	})); err != nil {
		t.Fatalf("ReportPreflight failed: %v", err)
	}
	health := &v1.NodeHealthReport{NodeId: nodeID, Reachable: true, DaemonId: "daemon-A", Capabilities: caps}
	if _, err := nodeClient.ReportHealth(ctx, connect.NewRequest(&v1.ReportHealthRequest{
		Report: health, Envelope: makeEnvelope("op-hlth-1", health, caps),
	})); err != nil {
		t.Fatalf("ReportHealth failed: %v", err)
	}
	badHealth := &v1.NodeHealthReport{NodeId: nodeID, Reachable: true, DaemonId: "daemon-B"}
	if _, err := nodeClient.ReportHealth(ctx, connect.NewRequest(&v1.ReportHealthRequest{
		Report: badHealth, Envelope: makeEnvelope("op-hlth-bad", badHealth, caps),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("mismatched daemon health returned %v", err)
	}
	emptyDaemonHealth := &v1.NodeHealthReport{NodeId: nodeID, Reachable: true, DaemonId: ""}
	if _, err := nodeClient.ReportHealth(ctx, connect.NewRequest(&v1.ReportHealthRequest{
		Report: emptyDaemonHealth, Envelope: makeEnvelope("op-hlth-empty", emptyDaemonHealth, caps),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("empty daemon health returned %v, want InvalidArgument", err)
	}
	expiredEnv := makeEnvelope("op-hlth-exp", health, caps)
	expiredEnv.Deadline = timestamppb.New(time.Now().Add(-time.Second))
	if _, err := nodeClient.ReportHealth(ctx, connect.NewRequest(&v1.ReportHealthRequest{
		Report: health, Envelope: expiredEnv,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expired envelope health returned %v, want PermissionDenied", err)
	}

	// AckOperation fails closed until a queue is mounted; DispatchOperation is operator-only and routed=false.
	if _, err := nodeClient.AckOperation(ctx, connect.NewRequest(&v1.AckOperationRequest{
		Envelope: &v1.OperationEnvelope{
			OperationId: "op-1", NodeId: nodeID, EndpointGeneration: 2,
			CredentialGeneration: claimed.Msg.GetCredentialGeneration(),
		},
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("AckOperation returned %v, want FailedPrecondition", err)
	}
	dispatchNodeReq := connect.NewRequest(&v1.DispatchOperationRequest{Target: &v1.NodeIdentity{NodeId: nodeID}})
	dispatchNodeReq.Header().Set("Authorization", "Bearer "+token)
	if _, err := nodeClient.DispatchOperation(ctx, dispatchNodeReq); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("node-cert DispatchOperation returned %v, want PermissionDenied", err)
	}
	createNodeCertReq := connect.NewRequest(createMsg)
	createNodeCertReq.Header().Set("Authorization", "Bearer "+token)
	if _, err := nodeClient.CreateEnrollment(ctx, createNodeCertReq); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "operator domain required") {
		t.Fatalf("node-cert CreateEnrollment returned %v, want PermissionDenied/operator domain required", err)
	}
	revokeNodeCertReq := connect.NewRequest(&v1.RevokeCredentialRequest{
		NodeId: nodeID, ConfirmationPhrase: "REVOKE " + nodeID,
	})
	revokeNodeCertReq.Header().Set("Authorization", "Bearer "+token)
	if _, err := nodeClient.RevokeCredential(ctx, revokeNodeCertReq); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "operator domain required") {
		t.Fatalf("node-cert RevokeCredential returned %v, want PermissionDenied/operator domain required", err)
	}
	dispatchOpReq := connect.NewRequest(&v1.DispatchOperationRequest{Target: &v1.NodeIdentity{NodeId: nodeID}})
	dispatchOpReq.Header().Set("Authorization", "Bearer "+token)
	disp, err := bootstrap.DispatchOperation(ctx, dispatchOpReq)
	if err != nil || disp.Msg.GetRouted() {
		t.Fatalf("operator DispatchOperation got resp=%v err=%v", disp, err)
	}

	// RevokeCredential persists revocation across a rebuilt handler/authority.
	revokeReq := connect.NewRequest(&v1.RevokeCredentialRequest{
		NodeId: nodeID, ConfirmationPhrase: "REVOKE " + nodeID,
	})
	revokeReq.Header().Set("Authorization", "Bearer "+token)
	if _, err := bootstrap.RevokeCredential(ctx, revokeReq); err != nil {
		t.Fatalf("RevokeCredential failed: %v", err)
	}
	rebuiltHandler, rebuiltTLS, err := panel.NodeControlHandler(ctx, ncCfg)
	if err != nil {
		t.Fatal(err)
	}
	rebuiltSrv := httptest.NewUnstartedServer(rebuiltHandler)
	rebuiltSrv.TLS = rebuiltTLS
	rebuiltSrv.EnableHTTP2 = true
	rebuiltSrv.StartTLS()
	t.Cleanup(rebuiltSrv.Close)
	rebuiltNodeClient := conn.NewNodeControlServiceClient(&http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{nodeCert}},
			ForceAttemptHTTP2: true,
		},
	}, rebuiltSrv.URL)
	if _, err := rebuiltNodeClient.NegotiateVersion(ctx, connect.NewRequest(&v1.NegotiateVersionRequest{NodeId: nodeID})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("revoked cert after authority rebuild returned %v, want PermissionDenied", err)
	}
}

func TestNodeControlSecurityHardening(t *testing.T) {
	ncCfg := writeNodeControlTestPKI(t)
	// Multi-cert CA bundle must be rejected so tls.ClientCAs never trusts extra certs.
	caPEM, err := os.ReadFile(ncCfg.ClientCAFile)
	if err != nil {
		t.Fatal(err)
	}
	multiCAPath := filepath.Join(t.TempDir(), "multi-ca.crt")
	if err := os.WriteFile(multiCAPath, append(append([]byte{}, caPEM...), caPEM...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := loadNodeControlCA(multiCAPath, ncCfg.ClientCAKeyFile); err == nil {
		t.Fatal("expected multi-PEM client CA file to be rejected")
	}

	// Unknown paths return 404, TLS 1.2 is refused with 403, and valid paths set Cache-Control: no-store.
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	panel := &Server{store: store}
	handler, tlsCfg, err := panel.NodeControlHandler(t.Context(), ncCfg)
	if err != nil {
		t.Fatal(err)
	}
	notFoundRec := httptest.NewRecorder()
	notFoundReq := httptest.NewRequest(http.MethodPost, "/unknown.Service/Call", nil)
	handler.ServeHTTP(notFoundRec, notFoundReq)
	if notFoundRec.Code != http.StatusNotFound {
		t.Fatalf("unknown path returned %d, want 404", notFoundRec.Code)
	}
	if notFoundRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("404 Cache-Control = %q, want no-store", notFoundRec.Header().Get("Cache-Control"))
	}
	tls12Rec := httptest.NewRecorder()
	tls12Req := httptest.NewRequest(http.MethodPost, conn.NodeControlServiceNegotiateVersionProcedure, nil)
	tls12Req.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS12}
	handler.ServeHTTP(tls12Rec, tls12Req)
	if tls12Rec.Code != http.StatusForbidden {
		t.Fatalf("TLS 1.2 returned %d, want 403", tls12Rec.Code)
	}
	if tls12Rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("403 Cache-Control = %q, want no-store", tls12Rec.Header().Get("Cache-Control"))
	}
	unavailHandler := panel.newNodeControlHandler(nil, nil)
	unavailRec := httptest.NewRecorder()
	unavailReq := httptest.NewRequest(http.MethodPost, conn.NodeControlServiceNegotiateVersionProcedure, nil)
	unavailReq.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS13}
	unavailHandler.ServeHTTP(unavailRec, unavailReq)
	if unavailRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil-authority handler returned %d, want 503", unavailRec.Code)
	}
	if unavailRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("503 Cache-Control = %q, want no-store", unavailRec.Header().Get("Cache-Control"))
	}

	// Challenge rate limiter enforces per-IP limit before hitting SQLite.
	limiter := newChallengeRateLimiter(nodeControlChallengePerIPLimit, nodeControlChallengeGlobalLimit)
	now := time.Now()
	for i := range nodeControlChallengePerIPLimit {
		if !limiter.allow("192.0.2.10:12345", now) {
			t.Fatalf("request %d unexpectedly rate limited", i)
		}
	}
	if limiter.allow("192.0.2.10:12346", now) {
		t.Fatal("expected per-IP challenge rate limit to trigger")
	}

	// Non-CA client certificate, BasicConstraintsValid=false, and CA without KeyUsageCertSign must be rejected.
	writeTestCertKey := func(dir, prefix string, tmpl *x509.Certificate, parent *x509.Certificate, signer any, pub any) (string, string) {
		t.Helper()
		if parent == nil {
			parent = tmpl
		}
		der, cErr := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
		if cErr != nil {
			t.Fatal(cErr)
		}
		keyDER, kErr := x509.MarshalPKCS8PrivateKey(signer)
		if kErr != nil {
			t.Fatal(kErr)
		}
		certPath := filepath.Join(dir, prefix+".crt")
		keyPath := filepath.Join(dir, prefix+".key")
		if wErr := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		if wErr := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		return certPath, keyPath
	}

	tmp := t.TempDir()
	nonCAPub, nonCAKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nonCATmpl := &x509.Certificate{
		SerialNumber: big.NewInt(10), Subject: pkix.Name{CommonName: "not-a-ca"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		IsCA: false, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature,
	}
	nonCACertFile, nonCAKeyFile := writeTestCertKey(tmp, "non-ca", nonCATmpl, nil, nonCAKey, nonCAPub)
	if _, _, _, err := loadNodeControlCA(nonCACertFile, nonCAKeyFile); err == nil || !strings.Contains(err.Error(), "CA certificate") {
		t.Fatalf("non-CA loadNodeControlCA error = %v, want CA certificate error", err)
	}
	nonCACfg := ncCfg
	nonCACfg.ClientCAFile = nonCACertFile
	nonCACfg.ClientCAKeyFile = nonCAKeyFile
	if _, _, err := panel.NodeControlHandler(t.Context(), nonCACfg); err == nil || !strings.Contains(err.Error(), "CA certificate") {
		t.Fatalf("non-CA NodeControlHandler error = %v, want CA certificate error", err)
	}

	noBasicPub, noBasicKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	noBasicTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(13), Subject: pkix.Name{CommonName: "ca-no-basic-constraints"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: false,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	noBasicFile, noBasicKeyFile := writeTestCertKey(tmp, "no-basic", noBasicTmpl, nil, noBasicKey, noBasicPub)
	if _, _, _, err := loadNodeControlCA(noBasicFile, noBasicKeyFile); err == nil || !strings.Contains(err.Error(), "CA certificate") {
		t.Fatalf("BasicConstraintsValid=false loadNodeControlCA error = %v, want CA certificate error", err)
	}

	noCertSignPub, noCertSignKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	noCertSignTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(11), Subject: pkix.Name{CommonName: "ca-no-cert-sign"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature,
	}
	noCertSignFile, noCertSignKeyFile := writeTestCertKey(tmp, "no-cert-sign", noCertSignTmpl, nil, noCertSignKey, noCertSignPub)
	if _, _, _, err := loadNodeControlCA(noCertSignFile, noCertSignKeyFile); err == nil || !strings.Contains(err.Error(), "CA certificate") {
		t.Fatalf("no KeyUsageCertSign loadNodeControlCA error = %v, want CA certificate error", err)
	}

	// Reusing the client CA cert/key directly as the TLS server cert/key must be rejected.
	reuseDirectCfg := ncCfg
	reuseDirectCfg.ServerCertFile = ncCfg.ClientCAFile
	reuseDirectCfg.ServerKeyFile = ncCfg.ClientCAKeyFile
	if _, _, err := panel.NodeControlHandler(t.Context(), reuseDirectCfg); err == nil || !strings.Contains(err.Error(), "must not reuse the client CA") {
		t.Fatalf("direct CA reuse error = %v, want must not reuse the client CA", err)
	}

	// Reusing the client CA private/public key in a separately issued server cert must be rejected.
	caKeyPEM, err := os.ReadFile(ncCfg.ClientCAKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	caKeyBlock, _ := pem.Decode(caKeyPEM)
	if caKeyBlock == nil {
		t.Fatal("failed to decode test CA key PEM")
	}
	parsedCAKey, err := x509.ParsePKCS8PrivateKey(caKeyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	caEdKey, ok := parsedCAKey.(ed25519.PrivateKey)
	if !ok {
		t.Fatalf("unexpected CA key type %T", parsedCAKey)
	}
	reusedKeySrvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(12), Subject: pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:   now.Add(-time.Hour), NotAfter: now.Add(48 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	reusedKeySrvFile, reusedKeySrvKeyFile := writeTestCertKey(tmp, "reused-key-srv", reusedKeySrvTmpl, nil, caEdKey, caEdKey.Public())
	reuseKeyCfg := ncCfg
	reuseKeyCfg.ServerCertFile = reusedKeySrvFile
	reuseKeyCfg.ServerKeyFile = reusedKeySrvKeyFile
	if _, _, err := panel.NodeControlHandler(t.Context(), reuseKeyCfg); err == nil || !strings.Contains(err.Error(), "must not reuse the client CA") {
		t.Fatalf("reused CA key error = %v, want must not reuse the client CA", err)
	}

	// Valid server leaf with client CA appended in the chain must also be rejected.
	srvPEM, err := os.ReadFile(ncCfg.ServerCertFile)
	if err != nil {
		t.Fatal(err)
	}
	chainWithCAFile := filepath.Join(tmp, "server-chain-with-ca.crt")
	if err := os.WriteFile(chainWithCAFile, append(append([]byte{}, srvPEM...), caPEM...), 0o600); err != nil {
		t.Fatal(err)
	}
	chainReuseCfg := ncCfg
	chainReuseCfg.ServerCertFile = chainWithCAFile
	if _, _, err := panel.NodeControlHandler(t.Context(), chainReuseCfg); err == nil || !strings.Contains(err.Error(), "must not reuse the client CA") {
		t.Fatalf("chain CA reuse error = %v, want must not reuse the client CA", err)
	}

	// Missing server private key must fail closed.
	caCertLoaded, caKeyLoaded, _, err := loadNodeControlCA(ncCfg.ClientCAFile, ncCfg.ClientCAKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	srvBlock, _ := pem.Decode(srvPEM)
	if srvBlock == nil {
		t.Fatal("failed to decode server cert PEM")
	}
	if err := validateNodeControlServerCert(tls.Certificate{Certificate: [][]byte{srvBlock.Bytes}, PrivateKey: nil}, caCertLoaded, caKeyLoaded); err == nil || !strings.Contains(err.Error(), "required") {
		t.Fatalf("nil PrivateKey error = %v, want required error", err)
	}

	// BeginEnrollmentChallenge and ClaimEnrollment use separate rate-limit buckets,
	// ignore forwarded headers, and set Cache-Control: no-store and Retry-After: 60 on 429.
	// Use a real TLS 1.3 server so tls.ConnectionState.ExportKeyingMaterial is populated.
	rlSrv := httptest.NewUnstartedServer(handler)
	rlSrv.TLS = tlsCfg
	rlSrv.EnableHTTP2 = true
	rlSrv.StartTLS()
	t.Cleanup(rlSrv.Close)
	rlRoots := x509.NewCertPool()
	if !rlRoots.AppendCertsFromPEM(srvPEM) {
		t.Fatal("failed to trust test serving certificate")
	}
	rlClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: rlRoots, MinVersion: tls.VersionTLS13},
			ForceAttemptHTTP2: true,
		},
	}
	doJSONReq := func(procedure string, spoofForwarded bool) *http.Response {
		t.Helper()
		req, rErr := http.NewRequest(http.MethodPost, rlSrv.URL+procedure, strings.NewReader(`{"enrollmentId":"unknown-enrollment"}`))
		if rErr != nil {
			t.Fatal(rErr)
		}
		req.Header.Set("Content-Type", "application/json")
		if spoofForwarded {
			req.Header.Set("X-Forwarded-For", "203.0.113.1")
			req.Header.Set("X-Real-IP", "203.0.113.2")
			req.Header.Set("Forwarded", "for=203.0.113.3")
		}
		resp, dErr := rlClient.Do(req)
		if dErr != nil {
			t.Fatal(dErr)
		}
		_ = resp.Body.Close()
		return resp
	}

	for i := range nodeControlChallengePerIPLimit {
		resp := doJSONReq(conn.NodeControlServiceBeginEnrollmentChallengeProcedure, false)
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("begin request %d missing Cache-Control: no-store, got %q", i, resp.Header.Get("Cache-Control"))
		}
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("begin request %d returned status %d, want 403", i, resp.StatusCode)
		}
	}
	beginLimitedResp := doJSONReq(conn.NodeControlServiceBeginEnrollmentChallengeProcedure, true)
	if beginLimitedResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate-limited BeginEnrollmentChallenge returned %d, want 429 (forwarded headers must be ignored)", beginLimitedResp.StatusCode)
	}
	if beginLimitedResp.Header.Get("Cache-Control") != "no-store" || beginLimitedResp.Header.Get("Retry-After") != "60" {
		t.Fatalf("begin 429 headers = Cache-Control:%q Retry-After:%q, want no-store / 60", beginLimitedResp.Header.Get("Cache-Control"), beginLimitedResp.Header.Get("Retry-After"))
	}

	// Exhausting BeginEnrollmentChallenge must NOT block ClaimEnrollment.
	for i := range nodeControlClaimPerIPLimit {
		resp := doJSONReq(conn.NodeControlServiceClaimEnrollmentProcedure, false)
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("claim request %d missing Cache-Control: no-store, got %q", i, resp.Header.Get("Cache-Control"))
		}
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("claim request %d returned status %d, want 403 (begin exhaustion must not starve claim)", i, resp.StatusCode)
		}
	}
	claimLimitedResp := doJSONReq(conn.NodeControlServiceClaimEnrollmentProcedure, true)
	if claimLimitedResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate-limited ClaimEnrollment returned %d, want 429 (forwarded headers must be ignored)", claimLimitedResp.StatusCode)
	}
	if claimLimitedResp.Header.Get("Cache-Control") != "no-store" || claimLimitedResp.Header.Get("Retry-After") != "60" {
		t.Fatalf("claim 429 headers = Cache-Control:%q Retry-After:%q, want no-store / 60", claimLimitedResp.Header.Get("Cache-Control"), claimLimitedResp.Header.Get("Retry-After"))
	}
}

func TestNodeControlL4PassThroughAndClaimFailClosed(t *testing.T) {
	ctx := t.Context()
	const nodeID = "managed-node-l4"
	const password = "NodeControlPass123!"
	store := newTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	if err := store.CreateNode(ctx, &storage.Node{
		ID: nodeID, Name: "Managed Node L4", Host: "agent://managed-node-l4",
		EndpointGeneration: 1, Enabled: true, Status: storage.NodeStatusOffline,
	}); err != nil {
		t.Fatal(err)
	}
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SetPermissionsForRole("user", []rbac.Permission{
		{Resource: rbac.ResourceNodes, Action: rbac.ActionCreate, ObjectID: nodeID},
		{Resource: rbac.ResourceNodes, Action: rbac.ActionUpdate, ObjectID: nodeID},
	}); err != nil {
		t.Fatal(err)
	}
	manager, err := auth.NewManager(store, enforcer, &config.AuthConfig{
		Local: config.LocalConfig{Enabled: true}, AnonymousAccess: true, SessionTimeout: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	operator, err := manager.CreateLocalUser(ctx, "nc-l4-operator", "", password)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AssignRole(ctx, operator.ID, "user", "local"); err != nil {
		t.Fatal(err)
	}
	_, _, token, _, err := manager.Login(ctx, operator.Username, password)
	if err != nil {
		t.Fatal(err)
	}

	ncCfg := writeNodeControlTestPKI(t)
	ncCfg.Topology = "l4_passthrough"
	panel := &Server{store: store, authManager: manager, enforcer: enforcer}
	handler, tlsCfg, err := panel.NodeControlHandler(ctx, ncCfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = tlsCfg
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	srvPEM, err := os.ReadFile(ncCfg.ServerCertFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(srvPEM) {
		t.Fatal("failed to trust test serving certificate")
	}
	makeClient := func(cert *tls.Certificate) conn.NodeControlServiceClient {
		tc := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
		if cert != nil {
			tc.Certificates = []tls.Certificate{*cert}
		}
		return conn.NewNodeControlServiceClient(&http.Client{
			Transport: &http.Transport{TLSClientConfig: tc, ForceAttemptHTTP2: true},
		}, srv.URL)
	}
	bootstrap := makeClient(nil)

	runtimeDir := t.TempDir()
	bundle, createMsg, err := enroll.GenerateNodeBundle(runtimeDir, nodeID, "Managed Node L4")
	if err != nil {
		t.Fatal(err)
	}
	createReq := connect.NewRequest(createMsg)
	createReq.Header().Set("Authorization", "Bearer "+token)
	created, err := bootstrap.CreateEnrollment(ctx, createReq)
	if err != nil {
		t.Fatalf("l4_passthrough CreateEnrollment failed: %v", err)
	}
	enrollID := created.Msg.GetEnrollment().GetEnrollmentId()
	challenge, err := bootstrap.BeginEnrollmentChallenge(ctx, connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollID}))
	if err != nil {
		t.Fatalf("l4_passthrough BeginEnrollmentChallenge failed: %v", err)
	}
	claimMsg, err := bundle.BuildClaim(enrollID, challenge.Msg, createMsg.GetRequiredCapabilities())
	if err != nil {
		t.Fatal(err)
	}

	// Superseded/unknown enrollment_id must fail closed with PermissionDenied without consuming the grant.
	if err := store.DB().Model(&storage.Node{}).Where("id = ?", nodeID).Update("enrollment_id", "superseded-enrollment").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrap.ClaimEnrollment(ctx, connect.NewRequest(proto.CloneOf(claimMsg))); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "enrollment refused") {
		t.Fatalf("superseded ClaimEnrollment returned %v, want PermissionDenied/enrollment refused", err)
	}
	if err := store.DB().Model(&storage.Node{}).Where("id = ?", nodeID).Update("enrollment_id", enrollID).Error; err != nil {
		t.Fatal(err)
	}

	// Disabled node and endpoint_generation <= 0 must return FailedPrecondition without consuming the grant.
	if err := store.DB().Model(&storage.Node{}).Where("id = ?", nodeID).Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrap.ClaimEnrollment(ctx, connect.NewRequest(proto.CloneOf(claimMsg))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("disabled-node ClaimEnrollment returned %v, want FailedPrecondition", err)
	}
	if err := store.DB().Model(&storage.Node{}).Where("id = ?", nodeID).Updates(map[string]any{"enabled": true, "endpoint_generation": 0}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrap.ClaimEnrollment(ctx, connect.NewRequest(proto.CloneOf(claimMsg))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("endpoint_generation=0 ClaimEnrollment returned %v, want FailedPrecondition", err)
	}
	if err := store.DB().Model(&storage.Node{}).Where("id = ?", nodeID).Update("endpoint_generation", 1).Error; err != nil {
		t.Fatal(err)
	}

	// Restoring node eligibility lets the untouched authority grant succeed.
	claimed, err := bootstrap.ClaimEnrollment(ctx, connect.NewRequest(claimMsg))
	if err != nil {
		t.Fatalf("l4_passthrough ClaimEnrollment failed: %v", err)
	}

	privRaw, err := os.ReadFile(filepath.Join(runtimeDir, "enrollment.private"))
	if err != nil {
		t.Fatal(err)
	}
	nodeKey := ed25519.PrivateKey(privRaw[len(privRaw)-ed25519.PrivateKeySize:])
	nodeCert := tls.Certificate{
		Certificate: [][]byte{claimed.Msg.GetEnrolledClientCertificateDer()},
		PrivateKey:  nodeKey,
	}
	neg, err := makeClient(&nodeCert).NegotiateVersion(ctx, connect.NewRequest(&v1.NegotiateVersionRequest{
		NodeId: nodeID,
		Endpoint: &v1.VersionNegotiation{
			ProtocolVersion:     native.ProtocolVersion,
			MinSupportedVersion: native.MinSupportedVersion,
			MaxSupportedVersion: native.MaxSupportedVersion,
		},
	}))
	if err != nil || !neg.Msg.GetSupported() {
		t.Fatalf("l4_passthrough NegotiateVersion failed: resp=%v err=%v", neg, err)
	}

	// ClaimEnrollment must fail closed when GetNodeByEnrollmentID returns an unexpected DB error.
	dbErrStore := newTestStore(t)
	dbErrPanel := &Server{store: dbErrStore}
	dbErrHandler, dbErrTLS, err := dbErrPanel.NodeControlHandler(ctx, ncCfg)
	if err != nil {
		_ = dbErrStore.Close()
		t.Fatal(err)
	}
	dbErrSrv := httptest.NewUnstartedServer(dbErrHandler)
	dbErrSrv.TLS = dbErrTLS
	dbErrSrv.EnableHTTP2 = true
	dbErrSrv.StartTLS()
	t.Cleanup(dbErrSrv.Close)
	if err := dbErrStore.Close(); err != nil {
		t.Fatal(err)
	}
	dbErrClient := conn.NewNodeControlServiceClient(&http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13},
			ForceAttemptHTTP2: true,
		},
	}, dbErrSrv.URL)
	_, err = dbErrClient.ClaimEnrollment(ctx, connect.NewRequest(&v1.ClaimEnrollmentRequest{EnrollmentId: "enr-db-failure"}))
	if connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("ClaimEnrollment with DB failure returned code %v (%v), want Internal", connect.CodeOf(err), err)
	}
	if !strings.Contains(err.Error(), "failed to verify target node eligibility") {
		t.Fatalf("ClaimEnrollment with DB failure returned %q, want eligibility verification error", err.Error())
	}
	if strings.Contains(strings.ToLower(err.Error()), "closed") {
		t.Fatalf("ClaimEnrollment with DB failure leaked raw DB error: %q", err.Error())
	}
}

func TestNodeControlEnrollmentTOCTOUAndRollback(t *testing.T) {
	ctx := t.Context()
	const password = "NodeControlTOCTOU123!"
	dbPath := filepath.Join(t.TempDir(), "node-control-toctou.db")
	store, err := storage.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{Path: dbPath, AutoMigrate: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	racerStore, err := storage.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{Path: dbPath, AutoMigrate: false, MaxConnections: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = racerStore.Close() })

	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SetPermissionsForRole("user", []rbac.Permission{
		{Resource: rbac.ResourceNodes, Action: rbac.ActionCreate, ObjectID: "*"},
		{Resource: rbac.ResourceNodes, Action: rbac.ActionUpdate, ObjectID: "*"},
	}); err != nil {
		t.Fatal(err)
	}
	manager, err := auth.NewManager(store, enforcer, &config.AuthConfig{
		Local: config.LocalConfig{Enabled: true}, AnonymousAccess: true, SessionTimeout: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	operator, err := manager.CreateLocalUser(ctx, "nc-toctou-op", "", password)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AssignRole(ctx, operator.ID, "user", "local"); err != nil {
		t.Fatal(err)
	}
	_, _, token, _, err := manager.Login(ctx, operator.Username, password)
	if err != nil {
		t.Fatal(err)
	}

	ncCfg := writeNodeControlTestPKI(t)
	caCert, caKey, caPool, err := loadNodeControlCA(ncCfg.ClientCAFile, ncCfg.ClientCAKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	serverCert, err := tls.LoadX509KeyPair(ncCfg.ServerCertFile, ncCfg.ServerKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := enroll.NewProductionAuthority(ctx, enroll.AuthorityConfig{
		Topology:           enroll.TopologyDirectTLS,
		SigningCertificate: caCert,
		SigningKey:         caKey,
		Store:              store.NodeEnrollmentStateStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	boundary := &enroll.Boundary{Authority: authority}
	panel := &Server{store: store, authManager: manager, enforcer: enforcer}
	handler := panel.newNodeControlHandler(boundary, authority)
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    caPool,
		NextProtos:   []string{"h2", "http/1.1"},
	}
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	srvPEM, err := os.ReadFile(ncCfg.ServerCertFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(srvPEM) {
		t.Fatal("failed to trust test serving certificate")
	}
	bootstrap := conn.NewNodeControlServiceClient(&http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13},
			ForceAttemptHTTP2: true,
		},
	}, srv.URL)

	var hookMu sync.Mutex
	var queryHook func(sql string)
	const cbName = "test:node_control_toctou_hook"
	if err := store.DB().Callback().Query().After("gorm:query").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "nodes" {
			return
		}
		sqlText := tx.Statement.SQL.String()
		hookMu.Lock()
		fn := queryHook
		hookMu.Unlock()
		if fn != nil {
			fn(sqlText)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = store.DB().Callback().Query().Remove(cbName)
	})
	setHook := func(fn func(sql string)) {
		hookMu.Lock()
		queryHook = fn
		hookMu.Unlock()
	}

	provisionPending := func(t *testing.T, nodeID string) (*enroll.NodeBundle, *v1.CreateEnrollmentRequest, string, *v1.ClaimEnrollmentRequest) {
		t.Helper()
		if err := store.CreateNode(ctx, &storage.Node{
			ID: nodeID, Name: nodeID, Host: "agent://" + nodeID,
			EndpointGeneration: 1, Enabled: true, Status: storage.NodeStatusOffline,
		}); err != nil {
			t.Fatal(err)
		}
		bundle, createMsg, err := enroll.GenerateNodeBundle(t.TempDir(), nodeID, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		createReq := connect.NewRequest(createMsg)
		createReq.Header().Set("Authorization", "Bearer "+token)
		created, err := bootstrap.CreateEnrollment(ctx, createReq)
		if err != nil {
			t.Fatalf("CreateEnrollment(%s) failed: %v", nodeID, err)
		}
		enrollID := created.Msg.GetEnrollment().GetEnrollmentId()
		challenge, err := bootstrap.BeginEnrollmentChallenge(ctx, connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollID}))
		if err != nil {
			t.Fatalf("BeginEnrollmentChallenge(%s) failed: %v", nodeID, err)
		}
		claimMsg, err := bundle.BuildClaim(enrollID, challenge.Msg, createMsg.GetRequiredCapabilities())
		if err != nil {
			t.Fatal(err)
		}
		return bundle, createMsg, enrollID, claimMsg
	}

	// Non-pending enrollment_state must be rejected with FailedPrecondition before consuming the grant.
	t.Run("non-pending state rejected", func(t *testing.T) {
		const nodeID = "toctou-non-pending"
		_, _, enrollID, claimMsg := provisionPending(t, nodeID)
		revBefore, snapBefore, err := store.NodeEnrollmentStateStore().Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, badState := range []string{"legacy", "revoked", "active"} {
			if err := store.DB().Model(&storage.Node{}).Where("id = ?", nodeID).Update("enrollment_state", badState).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := bootstrap.ClaimEnrollment(ctx, connect.NewRequest(proto.CloneOf(claimMsg))); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("state=%q returned %v, want FailedPrecondition", badState, err)
			}
			revAfter, snapAfter, err := store.NodeEnrollmentStateStore().Load(ctx)
			if err != nil || revAfter != revBefore || !bytes.Equal(snapAfter, snapBefore) {
				t.Fatalf("state=%q mutated authority state: rev %d->%d err=%v", badState, revBefore, revAfter, err)
			}
		}
		if view, err := authority.EnrollmentView(enrollID); err != nil || view.GetState() != v1.NodeEnrollmentState_NODE_ENROLLMENT_STATE_PENDING {
			t.Fatalf("grant was consumed: view=%v err=%v", view, err)
		}
	})

	// Interleaved cross-connection changes between GetNodeByEnrollmentID and ActivateNodeEnrollment
	// must fail closed AND roll back node_enrollment_authority_state.
	for _, tc := range []struct {
		name    string
		nodeID  string
		updates map[string]any
	}{
		{"endpoint generation bump", "toctou-gen", map[string]any{"endpoint_generation": 2}},
		{"node disabled", "toctou-disable", map[string]any{"enabled": false}},
		{"enrollment superseded", "toctou-supersede", map[string]any{"enrollment_id": "superseded-enrollment"}},
		{"enrollment revoked", "toctou-revoke", map[string]any{"enrollment_state": "revoked"}},
	} {
		t.Run("claim race/"+tc.name, func(t *testing.T) {
			_, _, enrollID, claimMsg := provisionPending(t, tc.nodeID)
			revBefore, snapBefore, err := store.NodeEnrollmentStateStore().Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			fired := false
			setHook(func(sqlText string) {
				if !strings.Contains(sqlText, "enrollment_id") || fired {
					return
				}
				fired = true
				if uErr := racerStore.DB().Model(&storage.Node{}).Where("id = ?", tc.nodeID).Updates(tc.updates).Error; uErr != nil {
					t.Errorf("concurrent update failed: %v", uErr)
				}
			})
			defer setHook(nil)

			_, claimErr := bootstrap.ClaimEnrollment(ctx, connect.NewRequest(claimMsg))
			if !fired {
				t.Fatal("query hook did not fire")
			}
			if connect.CodeOf(claimErr) != connect.CodeFailedPrecondition {
				t.Fatalf("ClaimEnrollment returned %v, want FailedPrecondition", claimErr)
			}
			revAfter, snapAfter, err := store.NodeEnrollmentStateStore().Load(ctx)
			if err != nil || revAfter != revBefore || !bytes.Equal(snapAfter, snapBefore) {
				t.Fatalf("authority state not rolled back: rev %d->%d err=%v", revBefore, revAfter, err)
			}
			if view, err := authority.EnrollmentView(enrollID); err != nil || view.GetState() != v1.NodeEnrollmentState_NODE_ENROLLMENT_STATE_PENDING {
				t.Fatalf("grant not pending after rollback: view=%v err=%v", view, err)
			}
			node, err := store.GetNode(ctx, tc.nodeID)
			if err != nil {
				t.Fatal(err)
			}
			if node.EnrollmentState == "active" || node.CredentialGeneration != 0 {
				t.Fatalf("node was erroneously activated: %+v", node)
			}
		})
	}

	// CreateEnrollment rolls back authority state if endpoint_generation bumps before RecordNodeEnrollmentPending.
	t.Run("create race rolls back authority state", func(t *testing.T) {
		const nodeID = "toctou-create-race"
		if err := store.CreateNode(ctx, &storage.Node{
			ID: nodeID, Name: nodeID, Host: "agent://" + nodeID,
			EndpointGeneration: 1, Enabled: true, Status: storage.NodeStatusOffline,
		}); err != nil {
			t.Fatal(err)
		}
		_, createMsg, err := enroll.GenerateNodeBundle(t.TempDir(), nodeID, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		revBefore, snapBefore, err := store.NodeEnrollmentStateStore().Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		fired := false
		setHook(func(sqlText string) {
			if strings.Contains(sqlText, "enrollment_id") || fired {
				return
			}
			fired = true
			if uErr := racerStore.DB().Model(&storage.Node{}).Where("id = ?", nodeID).Update("endpoint_generation", 2).Error; uErr != nil {
				t.Errorf("concurrent create race update failed: %v", uErr)
			}
		})
		defer setHook(nil)

		createReq := connect.NewRequest(createMsg)
		createReq.Header().Set("Authorization", "Bearer "+token)
		_, createErr := bootstrap.CreateEnrollment(ctx, createReq)
		if !fired {
			t.Fatal("create query hook did not fire")
		}
		if connect.CodeOf(createErr) != connect.CodeFailedPrecondition {
			t.Fatalf("CreateEnrollment returned %v, want FailedPrecondition", createErr)
		}
		revAfter, snapAfter, err := store.NodeEnrollmentStateStore().Load(ctx)
		if err != nil || revAfter != revBefore || !bytes.Equal(snapAfter, snapBefore) {
			t.Fatalf("CreateEnrollment did not roll back authority state: rev %d->%d err=%v", revBefore, revAfter, err)
		}
		node, err := store.GetNode(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		if node.EnrollmentState == "pending" || node.EnrollmentID != "" || node.EndpointGeneration != 2 {
			t.Fatalf("CreateEnrollment race mutated node row unexpectedly: %+v", node)
		}
	})

	// RevokeCredential rolls back authority revocation when the node row is missing.
	t.Run("revoke missing node rolls back authority revocation", func(t *testing.T) {
		const nodeID = "toctou-revoke-rollback"
		_, _, _, claimMsg := provisionPending(t, nodeID)
		claimed, err := bootstrap.ClaimEnrollment(ctx, connect.NewRequest(claimMsg))
		if err != nil {
			t.Fatalf("ClaimEnrollment failed: %v", err)
		}
		cert, err := x509.ParseCertificate(claimed.Msg.GetEnrolledClientCertificateDer())
		if err != nil {
			t.Fatal(err)
		}
		if err := store.DB().Delete(&storage.Node{}, "id = ?", nodeID).Error; err != nil {
			t.Fatal(err)
		}
		revBefore, snapBefore, err := store.NodeEnrollmentStateStore().Load(ctx)
		if err != nil {
			t.Fatal(err)
		}
		revokeReq := connect.NewRequest(&v1.RevokeCredentialRequest{
			NodeId: nodeID, ConfirmationPhrase: "REVOKE " + nodeID,
		})
		revokeReq.Header().Set("Authorization", "Bearer "+token)
		if _, err := bootstrap.RevokeCredential(ctx, revokeReq); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("RevokeCredential returned %v, want NotFound", err)
		}
		revAfter, snapAfter, err := store.NodeEnrollmentStateStore().Load(ctx)
		if err != nil || revAfter != revBefore || !bytes.Equal(snapAfter, snapBefore) {
			t.Fatalf("RevokeCredential did not roll back authority state: rev %d->%d err=%v", revBefore, revAfter, err)
		}
		if _, err := authority.NodeCredentialForCertificateContext(ctx, cert); err != nil {
			t.Fatalf("rolled-back revocation deactivated cert: %v", err)
		}
	})
}

// nodeControlConcurrentLimit ends a test whose calls deadlock. It starts after
// the fixture is ready and leaves room for the race detector on a busy runner.
const nodeControlConcurrentLimit = 60 * time.Second

func setupNodeControlConcurrentFixture(t *testing.T, maxConnections int) (*storage.Store, *enroll.Boundary, *enroll.EnrollmentAuthority, conn.NodeControlServiceClient, string) {
	t.Helper()
	ctx := t.Context()
	const password = "NodeControlConc123!"
	dbPath := filepath.Join(t.TempDir(), "node-control-conc.db")
	store, err := storage.NewSQLiteStore(&config.Config{
		Database: config.DatabaseConfig{Path: dbPath, AutoMigrate: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	enforcer, err := rbac.NewEnforcer(store.DB())
	if err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SeedDefaultPolicies(false); err != nil {
		t.Fatal(err)
	}
	if err := enforcer.SetPermissionsForRole("user", []rbac.Permission{
		{Resource: rbac.ResourceNodes, Action: rbac.ActionCreate, ObjectID: "*"},
		{Resource: rbac.ResourceNodes, Action: rbac.ActionUpdate, ObjectID: "*"},
	}); err != nil {
		t.Fatal(err)
	}
	manager, err := auth.NewManager(store, enforcer, &config.AuthConfig{
		Local: config.LocalConfig{Enabled: true}, AnonymousAccess: true, SessionTimeout: 300,
	})
	if err != nil {
		t.Fatal(err)
	}
	operator, err := manager.CreateLocalUser(ctx, "nc-conc-op", "", password)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.AssignRole(ctx, operator.ID, "user", "local"); err != nil {
		t.Fatal(err)
	}
	_, _, token, _, err := manager.Login(ctx, operator.Username, password)
	if err != nil {
		t.Fatal(err)
	}
	// Apply MaxOpenConns after Casbin seeding because gorm-adapter SavePolicy
	// runs truncateTable outside its own transaction and deadlocks at 1 conn.
	if maxConnections > 0 {
		sqlDB, dbErr := store.DB().DB()
		if dbErr != nil {
			t.Fatal(dbErr)
		}
		sqlDB.SetMaxOpenConns(maxConnections)
	}
	ncCfg := writeNodeControlTestPKI(t)
	caCert, caKey, caPool, err := loadNodeControlCA(ncCfg.ClientCAFile, ncCfg.ClientCAKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	serverCert, err := tls.LoadX509KeyPair(ncCfg.ServerCertFile, ncCfg.ServerKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := enroll.NewProductionAuthority(ctx, enroll.AuthorityConfig{
		Topology:           enroll.TopologyDirectTLS,
		SigningCertificate: caCert,
		SigningKey:         caKey,
		Store:              store.NodeEnrollmentStateStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	boundary := &enroll.Boundary{Authority: authority}
	panel := &Server{store: store, authManager: manager, enforcer: enforcer}
	handler := panel.newNodeControlHandler(boundary, authority)
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.VerifyClientCertIfGiven,
		ClientCAs:    caPool,
		NextProtos:   []string{"h2", "http/1.1"},
	}
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	srvPEM, err := os.ReadFile(ncCfg.ServerCertFile)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(srvPEM) {
		t.Fatal("failed to trust test serving certificate")
	}
	client := conn.NewNodeControlServiceClient(&http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13},
			ForceAttemptHTTP2: true,
		},
	}, srv.URL)
	return store, boundary, authority, client, token
}

func TestNodeControlNoDeadlockMaxConnectionsOne(t *testing.T) {
	store, boundary, authority, client, token := setupNodeControlConcurrentFixture(t, 1)
	ctx, cancel := context.WithTimeout(t.Context(), nodeControlConcurrentLimit)
	defer cancel()

	seedNode := "pool1-seed"
	if err := store.CreateNode(ctx, &storage.Node{
		ID: seedNode, Name: seedNode, Host: "agent://" + seedNode,
		EndpointGeneration: 1, Enabled: true, Status: storage.NodeStatusOffline,
	}); err != nil {
		t.Fatal(err)
	}
	_, seedCreateMsg, err := enroll.GenerateNodeBundle(t.TempDir(), seedNode, seedNode)
	if err != nil {
		t.Fatal(err)
	}
	seedCreateReq := connect.NewRequest(seedCreateMsg)
	seedCreateReq.Header().Set("Authorization", "Bearer "+token)
	seedCreated, err := client.CreateEnrollment(ctx, seedCreateReq)
	if err != nil {
		t.Fatalf("seed CreateEnrollment failed: %v", err)
	}
	seedEnrollID := seedCreated.Msg.GetEnrollment().GetEnrollmentId()

	// Build a real TLS 1.3 ConnectionState for concurrent BeginTLSEnrollment calls.
	tlsStateCh := make(chan tls.ConnectionState, 1)
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tlsStateCh <- *r.TLS
		w.WriteHeader(http.StatusNoContent)
	}))
	tlsSrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)
	resp, err := tlsSrv.Client().Get(tlsSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	tlsState := <-tlsStateCh

	stop := make(chan struct{})
	errCh := make(chan error, 4)
	var wg sync.WaitGroup

	// Reader goroutine: acquires a.mu -> DB pool conn continuously.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			default:
				if _, err := authority.EnrollmentView(seedEnrollID); err != nil {
					errCh <- err
					return
				}
			}
		}
	}()

	// Challenge goroutine: acquires a.mu -> DB pool conn continuously.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			default:
				_, err := boundary.BeginTLSEnrollment(ctx, enroll.Credential{Kind: enroll.CredentialBootstrap}, seedEnrollID, &tlsState)
				if err != nil && !errors.Is(err, enroll.ErrRateLimited) && !errors.Is(err, enroll.ErrRefused) &&
					!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
					errCh <- err
					return
				}
			}
		}
	}()

	// Mutator goroutine: runs Create -> Begin -> Claim -> Revoke under MaxConnections: 1.
	const cycles = 4
	done := make(chan error, 1)
	go func() {
		for i := range cycles {
			nodeID := "pool1-node-" + string(rune('a'+i))
			if err := store.CreateNode(ctx, &storage.Node{
				ID: nodeID, Name: nodeID, Host: "agent://" + nodeID,
				EndpointGeneration: 1, Enabled: true, Status: storage.NodeStatusOffline,
			}); err != nil {
				done <- err
				return
			}
			bundle, createMsg, err := enroll.GenerateNodeBundle(t.TempDir(), nodeID, nodeID)
			if err != nil {
				done <- err
				return
			}
			createReq := connect.NewRequest(createMsg)
			createReq.Header().Set("Authorization", "Bearer "+token)
			created, err := client.CreateEnrollment(ctx, createReq)
			if err != nil {
				done <- err
				return
			}
			enrollID := created.Msg.GetEnrollment().GetEnrollmentId()
			challenge, err := client.BeginEnrollmentChallenge(ctx, connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollID}))
			if err != nil {
				done <- err
				return
			}
			claimMsg, err := bundle.BuildClaim(enrollID, challenge.Msg, createMsg.GetRequiredCapabilities())
			if err != nil {
				done <- err
				return
			}
			if _, err := client.ClaimEnrollment(ctx, connect.NewRequest(claimMsg)); err != nil {
				done <- err
				return
			}
			revokeReq := connect.NewRequest(&v1.RevokeCredentialRequest{
				NodeId: nodeID, ConfirmationPhrase: "REVOKE " + nodeID,
			})
			revokeReq.Header().Set("Authorization", "Bearer "+token)
			if _, err := client.RevokeCredential(ctx, revokeReq); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	select {
	case err := <-done:
		close(stop)
		wg.Wait()
		if err != nil {
			t.Fatalf("enrollment cycle under MaxConnections=1 failed: %v", err)
		}
	case <-ctx.Done():
		close(stop)
		t.Fatal("timed out under MaxConnections=1 (possible AB-BA deadlock)")
	}
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent authority operation failed: %v", err)
	}
}

func TestNodeControlConcurrentMaxConnectionsNoBusySnapshot(t *testing.T) {
	store, _, _, client, token := setupNodeControlConcurrentFixture(t, 4)
	ctx, cancel := context.WithTimeout(t.Context(), nodeControlConcurrentLimit)
	defer cancel()

	const workers = 6
	nodeIDs := make([]string, workers)
	createMsgs := make([]*v1.CreateEnrollmentRequest, workers)
	bundles := make([]*enroll.NodeBundle, workers)
	for i := range workers {
		nodeID := "conc-node-" + string(rune('a'+i))
		nodeIDs[i] = nodeID
		if err := store.CreateNode(ctx, &storage.Node{
			ID: nodeID, Name: nodeID, Host: "agent://" + nodeID,
			EndpointGeneration: 1, Enabled: true, Status: storage.NodeStatusOffline,
		}); err != nil {
			t.Fatal(err)
		}
		bundle, createMsg, err := enroll.GenerateNodeBundle(t.TempDir(), nodeID, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		bundles[i] = bundle
		createMsgs[i] = createMsg
	}

	// Concurrent CreateEnrollment RPCs must serialize cleanly without SQLITE_BUSY_SNAPSHOT.
	start := make(chan struct{})
	enrollIDs := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			req := connect.NewRequest(createMsgs[idx])
			req.Header().Set("Authorization", "Bearer "+token)
			resp, err := client.CreateEnrollment(ctx, req)
			if err != nil {
				errs[idx] = err
				return
			}
			enrollIDs[idx] = resp.Msg.GetEnrollment().GetEnrollmentId()
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent CreateEnrollment[%d] failed: %v", i, err)
		}
	}

	// Prepare claims sequentially, then fire concurrent ClaimEnrollment RPCs.
	claimMsgs := make([]*v1.ClaimEnrollmentRequest, workers)
	for i := range workers {
		challenge, err := client.BeginEnrollmentChallenge(ctx, connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollIDs[i]}))
		if err != nil {
			t.Fatalf("BeginEnrollmentChallenge[%d] failed: %v", i, err)
		}
		claimMsg, err := bundles[i].BuildClaim(enrollIDs[i], challenge.Msg, createMsgs[i].GetRequiredCapabilities())
		if err != nil {
			t.Fatal(err)
		}
		claimMsgs[i] = claimMsg
	}

	startClaim := make(chan struct{})
	for i := range workers {
		errs[i] = nil
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startClaim
			_, err := client.ClaimEnrollment(ctx, connect.NewRequest(claimMsgs[idx]))
			errs[idx] = err
		}(i)
	}
	close(startClaim)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent ClaimEnrollment[%d] failed: %v", i, err)
		}
	}
}
