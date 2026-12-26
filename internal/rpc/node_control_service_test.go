// SPDX-License-Identifier: MPL-2.0
package rpc

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

	// Bootstrap RPCs must refuse Authorization and Cookie headers.
	for _, hdr := range []struct {
		name, value string
	}{
		{"Authorization", "Bearer " + token},
		{"Cookie", "carbonpanel_session=synthetic"},
	} {
		beginHdrReq := connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollID})
		beginHdrReq.Header().Set(hdr.name, hdr.value)
		if _, err := bootstrap.BeginEnrollmentChallenge(ctx, beginHdrReq); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("BeginEnrollmentChallenge with %s returned %v, want PermissionDenied", hdr.name, err)
		}
		claimHdrReq := connect.NewRequest(&v1.ClaimEnrollmentRequest{EnrollmentId: enrollID})
		claimHdrReq.Header().Set(hdr.name, hdr.value)
		if _, err := bootstrap.ClaimEnrollment(ctx, claimHdrReq); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("ClaimEnrollment with %s returned %v, want PermissionDenied", hdr.name, err)
		}
	}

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
	if _, err := nodeClient.CreateEnrollment(ctx, createNodeCertReq); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("node-cert CreateEnrollment returned %v, want PermissionDenied", err)
	}
	revokeNodeCertReq := connect.NewRequest(&v1.RevokeCredentialRequest{
		NodeId: nodeID, ConfirmationPhrase: "REVOKE " + nodeID,
	})
	revokeNodeCertReq.Header().Set("Authorization", "Bearer "+token)
	if _, err := nodeClient.RevokeCredential(ctx, revokeNodeCertReq); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("node-cert RevokeCredential returned %v, want PermissionDenied", err)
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
	handler, _, err := panel.NodeControlHandler(t.Context(), ncCfg)
	if err != nil {
		t.Fatal(err)
	}
	notFoundRec := httptest.NewRecorder()
	notFoundReq := httptest.NewRequest(http.MethodPost, "/unknown.Service/Call", nil)
	handler.ServeHTTP(notFoundRec, notFoundReq)
	if notFoundRec.Code != http.StatusNotFound {
		t.Fatalf("unknown path returned %d, want 404", notFoundRec.Code)
	}
	tls12Rec := httptest.NewRecorder()
	tls12Req := httptest.NewRequest(http.MethodPost, conn.NodeControlServiceNegotiateVersionProcedure, nil)
	tls12Req.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS12}
	handler.ServeHTTP(tls12Rec, tls12Req)
	if tls12Rec.Code != http.StatusForbidden {
		t.Fatalf("TLS 1.2 returned %d, want 403", tls12Rec.Code)
	}

	// Challenge rate limiter enforces per-IP limit before hitting SQLite.
	limiter := &challengeRateLimiter{}
	now := time.Now()
	for i := range nodeControlChallengePerIPLimit {
		if !limiter.allow("192.0.2.10:12345", now) {
			t.Fatalf("request %d unexpectedly rate limited", i)
		}
	}
	if limiter.allow("192.0.2.10:12346", now) {
		t.Fatal("expected per-IP challenge rate limit to trigger")
	}

	// Non-CA client certificate and CA without KeyUsageCertSign must be rejected.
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
	if _, _, _, err := loadNodeControlCA(nonCACertFile, nonCAKeyFile); err == nil {
		t.Fatal("expected non-CA certificate (IsCA=false) to be rejected by loadNodeControlCA")
	}
	nonCACfg := ncCfg
	nonCACfg.ClientCAFile = nonCACertFile
	nonCACfg.ClientCAKeyFile = nonCAKeyFile
	if _, _, err := panel.NodeControlHandler(t.Context(), nonCACfg); err == nil {
		t.Fatal("expected non-CA certificate (IsCA=false) to be rejected by NodeControlHandler")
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
	if _, _, _, err := loadNodeControlCA(noCertSignFile, noCertSignKeyFile); err == nil {
		t.Fatal("expected CA certificate without KeyUsageCertSign to be rejected")
	}

	// Reusing the client CA cert/key directly as the TLS server cert/key must be rejected.
	reuseDirectCfg := ncCfg
	reuseDirectCfg.ServerCertFile = ncCfg.ClientCAFile
	reuseDirectCfg.ServerKeyFile = ncCfg.ClientCAKeyFile
	if _, _, err := panel.NodeControlHandler(t.Context(), reuseDirectCfg); err == nil {
		t.Fatal("expected direct client CA cert/key reuse as server cert/key to be rejected")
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
	if _, _, err := panel.NodeControlHandler(t.Context(), reuseKeyCfg); err == nil {
		t.Fatal("expected server cert reusing client CA key to be rejected")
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
	if _, _, err := panel.NodeControlHandler(t.Context(), chainReuseCfg); err == nil {
		t.Fatal("expected server cert chain containing client CA cert to be rejected")
	}

	// ClaimEnrollment shares the bootstrap rate limiter with BeginEnrollmentChallenge
	// and preserves Cache-Control: no-store on valid and 429 responses.
	for i := range nodeControlChallengePerIPLimit {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, conn.NodeControlServiceBeginEnrollmentChallengeProcedure, nil)
		req.RemoteAddr = "198.51.100.7:40000"
		req.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS13}
		handler.ServeHTTP(rec, req)
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("valid path request %d missing Cache-Control: no-store, got %q", i, rec.Header().Get("Cache-Control"))
		}
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d unexpectedly hit 429", i)
		}
	}
	claimLimitedRec := httptest.NewRecorder()
	claimLimitedReq := httptest.NewRequest(http.MethodPost, conn.NodeControlServiceClaimEnrollmentProcedure, nil)
	claimLimitedReq.RemoteAddr = "198.51.100.7:40001"
	claimLimitedReq.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS13}
	handler.ServeHTTP(claimLimitedRec, claimLimitedReq)
	if claimLimitedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited ClaimEnrollment returned %d, want 429", claimLimitedRec.Code)
	}
	if claimLimitedRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("rate-limited ClaimEnrollment Cache-Control = %q, want no-store", claimLimitedRec.Header().Get("Cache-Control"))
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
}
