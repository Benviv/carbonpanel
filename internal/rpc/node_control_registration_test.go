// SPDX-License-Identifier: MPL-2.0

package rpc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/docker"
	"github.com/athNdev/carbon-panel/internal/noderuntime/enroll"
	"github.com/athNdev/carbon-panel/internal/rpc/services"
	"github.com/athNdev/carbon-panel/pkg/logger"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

func TestCreateEnrollmentRegistersFreshManagedNodeOnlyWithOptIn(t *testing.T) {
	ctx := t.Context()
	const id = "ab5d06a3-9109-407d-8e99-9d280d0804ab"
	const label = "Fresh managed node"
	store, _, _, client, token := setupNodeControlConcurrentFixture(t, 1)
	bundle, message, err := enroll.GenerateNodeBundle(t.TempDir(), id, label)
	if err != nil {
		t.Fatal(err)
	}
	request := connect.NewRequest(message)
	request.Header().Set("Authorization", "Bearer "+token)
	if _, err := client.CreateEnrollment(ctx, request); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("fresh node without opt-in: %v, want NotFound", err)
	}
	message.RegisterNewNode = true
	if _, err := client.CreateEnrollment(ctx, connect.NewRequest(message)); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated registration: %v, want Unauthenticated", err)
	}
	created, err := client.CreateEnrollment(ctx, request)
	if err != nil {
		t.Fatalf("authorized new-node registration: %v", err)
	}
	enrollmentID := created.Msg.GetEnrollment().GetEnrollmentId()
	pending, err := store.GetNode(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if enrollmentID == "" || pending.EnrollmentID != enrollmentID || pending.EndpointGeneration != 1 ||
		pending.Transport != storage.NodeTransportManagedAgent || pending.EnrollmentState != storage.NodeEnrollmentStatePending ||
		pending.IsLocal || pending.DaemonID != "" || pending.Name != label || pending.Host != "agent://"+id {
		t.Fatalf("registration did not retain the approved identity as a pending managed-only node: %+v", pending)
	}
	challenge, err := client.BeginEnrollmentChallenge(ctx, connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollmentID}))
	if err != nil {
		t.Fatal(err)
	}
	claim, err := bundle.BuildClaim(enrollmentID, challenge.Msg, message.GetRequiredCapabilities())
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := client.ClaimEnrollment(ctx, connect.NewRequest(claim))
	if err != nil {
		t.Fatal(err)
	}
	if claimed.Msg.GetIdentity().GetNodeId() != id || len(claimed.Msg.GetEnrolledClientCertificateDer()) == 0 {
		t.Fatal("the normal claim did not enroll the approved fresh identity")
	}
}

func TestCreateEnrollmentRejectsInvalidRegistrationAndPreservesExistingNodes(t *testing.T) {
	ctx := t.Context()
	const freshID = "6036c4ab-cd0b-41fb-8647-f097865aa9cf"
	const legacyID = "cc6cad41-d7da-493e-a435-fde232b4d9eb"
	const label = "New managed node"
	store, _, _, client, token := setupNodeControlConcurrentFixture(t, 4)
	legacy := &storage.Node{
		ID: legacyID, Name: "Existing legacy", Host: "tcp://192.0.2.5:2376",
		Enabled: true, Status: storage.NodeStatusOffline, DaemonID: "existing-daemon",
	}
	if err := store.CreateNode(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	_, message, err := enroll.GenerateNodeBundle(t.TempDir(), freshID, label)
	if err != nil {
		t.Fatal(err)
	}
	message.RegisterNewNode = true
	send := func(msg *v1.CreateEnrollmentRequest) (*connect.Response[v1.CreateEnrollmentResponse], error) {
		req := connect.NewRequest(msg)
		req.Header().Set("Authorization", "Bearer "+token)
		return client.CreateEnrollment(ctx, req)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*v1.CreateEnrollmentRequest)
		code   connect.Code
	}{
		{"local alias", func(msg *v1.CreateEnrollmentRequest) { msg.NodeId = "default" }, connect.CodeInvalidArgument},
		{"malformed label", func(msg *v1.CreateEnrollmentRequest) { msg.NodeLabel = "bad\nlabel" }, connect.CodeInvalidArgument},
		{"invalid capability", func(msg *v1.CreateEnrollmentRequest) {
			msg.RequiredCapabilities = []v1.NodeCapability{v1.NodeCapability(99)}
		}, connect.CodeInvalidArgument},
		{"invalid proof", func(msg *v1.CreateEnrollmentRequest) { msg.ApprovedKeyFingerprint[0] ^= 1 }, connect.CodeInvalidArgument},
		{"legacy ID", func(msg *v1.CreateEnrollmentRequest) { msg.NodeId = legacyID }, connect.CodeAlreadyExists},
		{"existing label", func(msg *v1.CreateEnrollmentRequest) { msg.NodeLabel = "existing legacy" }, connect.CodeAlreadyExists},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rejected := proto.CloneOf(message)
			tc.mutate(rejected)
			if _, err := send(rejected); connect.CodeOf(err) != tc.code {
				t.Fatalf("refusal = %v, want %s", err, tc.code)
			}
			if _, err := store.GetNode(ctx, freshID); !errors.Is(err, storage.ErrNodeNotFound) {
				t.Fatalf("failed registration left a node: %v", err)
			}
		})
	}
	current, err := store.GetNode(ctx, legacyID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Host != legacy.Host || current.DaemonID != legacy.DaemonID ||
		current.Transport != storage.NodeTransportLegacy || current.EnrollmentID != "" {
		t.Fatalf("the existing legacy row was rebound: %+v", current)
	}
	created, err := send(message)
	if err != nil {
		t.Fatalf("retry with valid metadata and proof: %v", err)
	}
	if _, err := send(message); connect.CodeOf(err) != connect.CodeAlreadyExists {
		t.Fatalf("repeating fresh registration: %v, want AlreadyExists", err)
	}
	enrollmentID := created.Msg.GetEnrollment().GetEnrollmentId()
	node, err := store.GetNode(ctx, freshID)
	if err != nil {
		t.Fatal(err)
	}
	if node.EnrollmentID != enrollmentID {
		t.Fatal("repeating fresh registration displaced the existing enrollment")
	}
	if _, err := client.BeginEnrollmentChallenge(ctx, connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollmentID})); err != nil {
		t.Fatalf("the original pending enrollment no longer accepts a challenge: %v", err)
	}
}

func TestCreateEnrollmentConcurrentRegistrationsReserveOneLabel(t *testing.T) {
	ctx := t.Context()
	store, _, _, client, token := setupNodeControlConcurrentFixture(t, 4)
	ids := []string{"node-000102030405060708090a0b0c0d0e0f", "102132435465768798a9bacbdcedfe0f"}
	requests := make([]*connect.Request[v1.CreateEnrollmentRequest], len(ids))
	for i, id := range ids {
		_, message, err := enroll.GenerateNodeBundle(t.TempDir(), id, "Managed peers")
		if err != nil {
			t.Fatal(err)
		}
		message.RegisterNewNode = true
		requests[i] = connect.NewRequest(message)
		requests[i].Header().Set("Authorization", "Bearer "+token)
	}
	start := make(chan struct{})
	results := make(chan error, len(requests))
	for _, req := range requests {
		go func() {
			<-start
			_, err := client.CreateEnrollment(ctx, req)
			results <- err
		}()
	}
	close(start)
	var accepted, conflicts int
	for range requests {
		switch err := <-results; {
		case err == nil:
			accepted++
		case connect.CodeOf(err) == connect.CodeAlreadyExists:
			conflicts++
		default:
			t.Fatalf("concurrent registration returned %v", err)
		}
	}
	if accepted != 1 || conflicts != 1 {
		t.Fatalf("concurrent registration accepted %d with %d conflicts", accepted, conflicts)
	}
	nodes, err := store.ListNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].EnrollmentID == "" ||
		(nodes[0].ID != ids[0] && nodes[0].ID != ids[1]) {
		t.Fatalf("want just the winning pending identity, got %+v", nodes)
	}
}

func TestPendingManagedRegistrationNeverDialsLegacyDocker(t *testing.T) {
	ctx := t.Context()
	const id = "5216bbd8-4802-45cd-9ef0-2e9b4044b877"
	store, _, _, client, token := setupNodeControlConcurrentFixture(t, 4)
	_, message, err := enroll.GenerateNodeBundle(t.TempDir(), id, "Pending managed node")
	if err != nil {
		t.Fatal(err)
	}
	message.RegisterNewNode = true
	req := connect.NewRequest(message)
	req.Header().Set("Authorization", "Bearer "+token)
	if _, err := client.CreateEnrollment(ctx, req); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected legacy Docker request", http.StatusServiceUnavailable)
	}))
	defer legacy.Close()
	node, err := store.GetNode(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// Model a stored pending record with stale legacy endpoint metadata.
	node.Host = "tcp://" + strings.TrimPrefix(legacy.URL, "http://")
	if err := store.DB().Model(&storage.Node{}).Where("id = ?", id).Update("host", node.Host).Error; err != nil {
		t.Fatal(err)
	}
	pool := docker.NewClientPool(store, nil, nil)
	t.Cleanup(func() { _ = pool.Close() })
	if cli, err := pool.GetClientStrictContext(ctx, id); err == nil || cli != nil {
		t.Fatalf("pending node unexpectedly resolved via legacy Docker: %v %v", cli, err)
	}
	if reachable, err := pool.PingNode(ctx, id); err == nil || reachable {
		t.Fatalf("pending legacy probe = (%v, %v), want refusal", reachable, err)
	}
	if cli, err := docker.NewClientForNodeContext(ctx, node, nil, docker.ClientConfig{}); err == nil || cli != nil {
		t.Fatalf("direct legacy client unexpectedly resolved: %v %v", cli, err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("legacy Docker received %d requests for a pending managed node", n)
	}
}

func TestNewManagedNodeKeepsItsEndpointThroughClaimAndRevocation(t *testing.T) {
	ctx := t.Context()
	const id = "b06bfeba-d77f-479b-92df-0036d1de79d0"
	store, _, _, client, token := setupNodeControlConcurrentFixture(t, 4)
	bundle, message, err := enroll.GenerateNodeBundle(t.TempDir(), id, "Agent-owned endpoint")
	if err != nil {
		t.Fatal(err)
	}
	message.RegisterNewNode = true
	request := connect.NewRequest(message)
	request.Header().Set("Authorization", "Bearer "+token)
	created, err := client.CreateEnrollment(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	nodeService := services.NewNodeService(store, nil, logger.New())
	legacyHost := "tcp://192.0.2.5:2376"
	assertReadOnly := func(state string) {
		t.Helper()
		edit := connect.NewRequest(&v1.UpdateNodeRequest{Id: id, Host: &legacyHost})
		if _, err := nodeService.UpdateNode(ctx, edit); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("%s endpoint edit returned %v, want FailedPrecondition", state, err)
		}
		stored, err := store.GetNode(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if stored.EnrollmentState != state || stored.Host != storage.NodeAgentEndpointPrefix+id ||
			stored.EndpointGeneration != 1 {
			t.Fatalf("rejected endpoint edit changed the %s node: %+v", state, stored)
		}
	}
	assertReadOnly(storage.NodeEnrollmentStatePending)
	enrollmentID := created.Msg.GetEnrollment().GetEnrollmentId()
	challenge, err := client.BeginEnrollmentChallenge(ctx, connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollmentID}))
	if err != nil {
		t.Fatal(err)
	}
	claim, err := bundle.BuildClaim(enrollmentID, challenge.Msg, message.GetRequiredCapabilities())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ClaimEnrollment(ctx, connect.NewRequest(claim)); err != nil {
		t.Fatal(err)
	}
	assertReadOnly(storage.NodeEnrollmentStateActive)
	revoke := connect.NewRequest(&v1.RevokeCredentialRequest{NodeId: id, ConfirmationPhrase: "REVOKE " + id})
	revoke.Header().Set("Authorization", "Bearer "+token)
	if _, err := client.RevokeCredential(ctx, revoke); err != nil {
		t.Fatal(err)
	}
	assertReadOnly(storage.NodeEnrollmentStateRevoked)
}

func TestExistingNodeSettingsPreserveConcurrentEnrollmentClaim(t *testing.T) {
	type settingsEditKey struct{}
	const nodeID = "existing-node"
	const host = "tcp://192.0.2.5:2376"
	cases := []struct {
		name           string
		edit           func(context.Context, *services.NodeService) error
		wantQuota      int
		wantGen        int64
		wantTLSCleared bool
	}{
		{
			name: "quota update",
			edit: func(ctx context.Context, svc *services.NodeService) error {
				quota := int32(7)
				_, err := svc.UpdateNode(ctx, connect.NewRequest(&v1.UpdateNodeRequest{Id: nodeID, MaxServers: &quota}))
				return err
			},
			wantQuota: 7,
			wantGen:   1,
		},
		{
			name: "TLS clear",
			edit: func(ctx context.Context, svc *services.NodeService) error {
				return svc.ClearNodeTLSCredentials(ctx, nodeID, services.NodeTLSClearAction{
					OperatorID: "operator", OperatorCanUpdateNode: true,
					TargetNodeName: "Existing node", ConfirmationPhrase: services.NodeTLSClearConfirmationPhrase,
				})
			},
			wantQuota: 2, wantGen: 2, wantTLSCleared: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, _, _, client, token := setupNodeControlConcurrentFixture(t, 4)
			node := &storage.Node{
				ID: nodeID, Name: "Existing node", Host: host, Enabled: true, MaxServers: 2,
				TLSCACert: "fixture-ca", TLSCert: "fixture-cert", TLSKey: "fixture-key",
			}
			if err := store.CreateNode(ctx, node); err != nil {
				t.Fatal(err)
			}
			bundle, message, err := enroll.GenerateNodeBundle(t.TempDir(), nodeID, node.Name)
			if err != nil {
				t.Fatal(err)
			}
			request := connect.NewRequest(message)
			request.Header().Set("Authorization", "Bearer "+token)
			created, err := client.CreateEnrollment(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			enrollmentID := created.Msg.GetEnrollment().GetEnrollmentId()
			challenge, err := client.BeginEnrollmentChallenge(ctx, connect.NewRequest(&v1.BeginEnrollmentChallengeRequest{EnrollmentId: enrollmentID}))
			if err != nil {
				t.Fatal(err)
			}
			claim, err := bundle.BuildClaim(enrollmentID, challenge.Msg, message.GetRequiredCapabilities())
			if err != nil {
				t.Fatal(err)
			}

			// Commit the claim after the initial settings read, before the edit's
			// first UPDATE takes the writer lock and reads the current row.
			var active *v1.ClaimEnrollmentResponse
			err = store.DB().Callback().Update().Before("gorm:begin_transaction").Register("test:claim-before-settings-write", func(tx *gorm.DB) {
				if tx.Statement.Context.Value(settingsEditKey{}) == nil || active != nil {
					return
				}
				resp, claimErr := client.ClaimEnrollment(ctx, connect.NewRequest(claim))
				if claimErr != nil {
					_ = tx.AddError(claimErr)
					return
				}
				active = resp.Msg
			})
			if err != nil {
				t.Fatal(err)
			}
			service := services.NewNodeService(store, nil, logger.New())
			if err := tc.edit(context.WithValue(ctx, settingsEditKey{}, true), service); err != nil {
				t.Fatal(err)
			}
			if active == nil || active.GetCredentialGeneration() == 0 {
				t.Fatal("claim did not commit before settings write")
			}
			saved, err := store.GetNode(ctx, nodeID)
			if err != nil {
				t.Fatal(err)
			}
			if saved.EnrollmentState != storage.NodeEnrollmentStateActive ||
				saved.Transport != storage.NodeTransportManagedAgent ||
				saved.EnrollmentID != enrollmentID || saved.EnrollmentExpiresAt != nil ||
				saved.CredentialGeneration != active.GetCredentialGeneration() ||
				saved.KeyFingerprint != active.GetIdentity().GetKeyFingerprint() {
				t.Fatalf("settings overwrote the committed claim: state=%s transport=%s generation=%d",
					saved.EnrollmentState, saved.Transport, saved.CredentialGeneration)
			}
			if saved.Host != host || saved.MaxServers != tc.wantQuota || saved.EndpointGeneration != tc.wantGen {
				t.Fatalf("settings were not applied: quota=%d endpoint generation=%d", saved.MaxServers, saved.EndpointGeneration)
			}
			tlsCleared := saved.TLSCACert == "" && saved.TLSCert == "" && saved.TLSKey == ""
			if tlsCleared != tc.wantTLSCleared {
				t.Fatal("unexpected TLS credential state after settings edit")
			}
		})
	}
}
