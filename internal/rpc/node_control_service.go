// SPDX-License-Identifier: MPL-2.0
package rpc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/athNdev/carbon-panel/internal/config"
	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/noderuntime/enroll"
	"github.com/athNdev/carbon-panel/internal/noderuntime/native"
	"github.com/athNdev/carbon-panel/internal/rbac"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	conn "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1/carbonpanelv1connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	nodeControlMaxMessageBytes = 256 << 10
	nodeControlSessionTTL      = 30 * time.Second
	nodeControlHeartbeat       = 5 * time.Second
	managedAgentTransport      = "managed_agent"
)

// nodeControlService serves the complete 10-RPC NodeControlService exclusively
// on a dedicated direct TLS 1.3 / mTLS listener. It is never mounted on the
// main panel RPC mux (enforced by registered_services, rbac, and mcp drift tests).
type nodeControlService struct {
	*nodeEnrollmentService
	authority *enroll.EnrollmentAuthority
	store     *storage.Store
}

// NodeControlHandler builds the dedicated TLS 1.3 / mTLS HTTP handler and
// tls.Config for managed-node enrollment and runtime control RPCs.
func (s *Server) NodeControlHandler(ctx context.Context, cfg config.NodeControlConfig) (http.Handler, *tls.Config, error) {
	if s.store == nil {
		return nil, nil, errors.New("node control store unavailable")
	}
	serverCert, err := tls.LoadX509KeyPair(cfg.ServerCertFile, cfg.ServerKeyFile)
	if err != nil {
		return nil, nil, fmt.Errorf("load node control server certificate: %w", err)
	}
	caCert, caKey, caPool, err := loadNodeControlCA(cfg.ClientCAFile, cfg.ClientCAKeyFile)
	if err != nil {
		return nil, nil, err
	}
	topology := enroll.TopologyDirectTLS
	if strings.TrimSpace(cfg.Topology) == "l4_passthrough" {
		topology = enroll.TopologyL4PassThrough
	}
	authority, err := enroll.NewProductionAuthority(ctx, enroll.AuthorityConfig{
		Topology:           topology,
		SigningCertificate: caCert,
		SigningKey:         caKey,
		Store:              s.store.NodeEnrollmentStateStore(),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("initialize node enrollment authority: %w", err)
	}
	boundary := &enroll.Boundary{Authority: authority}
	tlsCfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{serverCert},
		// Enrollment bootstrap and operator calls authenticate without a client
		// certificate; runtime RPCs require a verified CA-signed node cert mapped
		// back to an active enrollment grant.
		ClientAuth: tls.VerifyClientCertIfGiven,
		ClientCAs:  caPool,
		NextProtos: []string{"h2", "http/1.1"},
	}
	return s.newNodeControlHandler(boundary, authority), tlsCfg, nil
}

func (s *Server) newNodeControlHandler(boundary *enroll.Boundary, authority *enroll.EnrollmentAuthority) http.Handler {
	service := &nodeControlService{
		nodeEnrollmentService: &nodeEnrollmentService{panel: s, boundary: boundary},
		authority:             authority,
		store:                 s.store,
	}
	_, handler := conn.NewNodeControlServiceHandler(
		service,
		connect.WithReadMaxBytes(nodeControlMaxMessageBytes),
		connect.WithSendMaxBytes(nodeControlMaxMessageBytes),
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case conn.NodeControlServiceCreateEnrollmentProcedure,
			conn.NodeControlServiceBeginEnrollmentChallengeProcedure,
			conn.NodeControlServiceClaimEnrollmentProcedure,
			conn.NodeControlServiceRevokeCredentialProcedure,
			conn.NodeControlServiceNegotiateVersionProcedure,
			conn.NodeControlServiceOpenControlSessionProcedure,
			conn.NodeControlServiceReportPreflightProcedure,
			conn.NodeControlServiceReportHealthProcedure,
			conn.NodeControlServiceAckOperationProcedure,
			conn.NodeControlServiceDispatchOperationProcedure:
		default:
			http.NotFound(w, r)
			return
		}
		if r.TLS == nil || !r.TLS.HandshakeComplete || r.TLS.Version < tls.VersionTLS13 {
			http.Error(w, "Node control requires direct TLS 1.3", http.StatusForbidden)
			return
		}
		if boundary == nil || authority == nil {
			http.Error(w, "Node control is unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		ctx := context.WithValue(r.Context(), nodeEnrollmentTLSKey{}, r.TLS)
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
}

func loadNodeControlCA(certFile, keyFile string) (*x509.Certificate, crypto.Signer, *x509.CertPool, error) {
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read node control client CA certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read node control client CA key: %w", err)
	}
	block, _ := pem.Decode(certPEM)
	if block == nil {
		return nil, nil, nil, errors.New("node control client CA certificate is not valid PEM")
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("parse node control client CA certificate: %w", err)
	}
	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, nil, nil, errors.New("node control client CA key is not valid PEM")
	}
	parsedKey, err := parsePrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("parse node control client CA key: %w", err)
	}
	signer, ok := parsedKey.(crypto.Signer)
	if !ok {
		return nil, nil, nil, errors.New("node control client CA key does not implement crypto.Signer")
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		return nil, nil, nil, errors.New("failed to append node control client CA certificate to pool")
	}
	return caCert, signer, pool, nil
}

func parsePrivateKey(der []byte) (any, error) {
	if key, err := x509.ParsePKCS8PrivateKey(der); err == nil {
		return key, nil
	}
	if key, err := x509.ParseECPrivateKey(der); err == nil {
		return key, nil
	}
	return x509.ParsePKCS1PrivateKey(der)
}

func (s *nodeControlService) CreateEnrollment(ctx context.Context, req *connect.Request[v1.CreateEnrollmentRequest]) (*connect.Response[v1.CreateEnrollmentResponse], error) {
	if err := s.authorizeOperator(ctx, req.Header(), rbac.ActionCreate, req.Msg.GetNodeId()); err != nil {
		return nil, err
	}
	node, err := s.store.GetNode(ctx, req.Msg.GetNodeId())
	if err != nil || node == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("target node not found"))
	}
	if node.EndpointGeneration <= 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("node has invalid endpoint generation"))
	}
	reply, err := s.boundary.CreateEnrollment(ctx, enroll.Credential{Kind: enroll.CredentialOperator}, req.Msg)
	if err != nil {
		return nodeEnrollmentResponse(reply, err)
	}
	if enrollment := reply.GetEnrollment(); enrollment != nil {
		node.EnrollmentState = "pending"
		node.EnrollmentID = enrollment.GetEnrollmentId()
		if exp := enrollment.GetExpiresAt(); exp != nil && exp.IsValid() {
			t := exp.AsTime()
			node.EnrollmentExpiresAt = &t
		}
		if err := s.store.UpdateNode(ctx, node); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to persist enrollment metadata"))
		}
	}
	return connect.NewResponse(reply), nil
}

func (s *nodeControlService) ClaimEnrollment(ctx context.Context, req *connect.Request[v1.ClaimEnrollmentRequest]) (*connect.Response[v1.ClaimEnrollmentResponse], error) {
	state, err := bootstrapTLSState(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	reply, err := s.boundary.ClaimTLSEnrollment(ctx, enroll.Credential{Kind: enroll.CredentialBootstrap}, req.Msg, state)
	if err != nil {
		return nodeEnrollmentResponse(reply, err)
	}
	if reply == nil || reply.Identity == nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("enrollment returned no node identity"))
	}
	node, err := s.store.GetNode(ctx, reply.Identity.GetNodeId())
	if err != nil || node == nil || node.EndpointGeneration <= 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("enrolled node record missing or invalid"))
	}
	reply.Identity.EndpointGeneration = node.EndpointGeneration
	node.Transport = managedAgentTransport
	node.EnrollmentState = "active"
	node.CredentialGeneration = reply.GetCredentialGeneration()
	node.KeyFingerprint = reply.Identity.GetKeyFingerprint()
	if err := s.store.UpdateNode(ctx, node); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to persist active node identity"))
	}
	return connect.NewResponse(reply), nil
}

func (s *nodeControlService) RevokeCredential(ctx context.Context, req *connect.Request[v1.RevokeCredentialRequest]) (*connect.Response[v1.RevokeCredentialResponse], error) {
	if err := s.authorizeOperator(ctx, req.Header(), rbac.ActionUpdate, req.Msg.GetNodeId()); err != nil {
		return nil, err
	}
	reply, err := s.boundary.RevokeCredential(ctx, enroll.Credential{Kind: enroll.CredentialOperator}, req.Msg)
	if err != nil {
		return nodeEnrollmentResponse(reply, err)
	}
	if node, getErr := s.store.GetNode(ctx, req.Msg.GetNodeId()); getErr == nil && node != nil {
		node.EnrollmentState = "revoked"
		node.Status = storage.NodeStatusOffline
		_ = s.store.UpdateNode(ctx, node)
	}
	return connect.NewResponse(reply), nil
}

func (s *nodeControlService) requireEnrolledNode(ctx context.Context, objectID, scope string) (enroll.Credential, *storage.Node, error) {
	state, _ := ctx.Value(nodeEnrollmentTLSKey{}).(*tls.ConnectionState)
	if state == nil || len(state.PeerCertificates) == 0 || len(state.VerifiedChains) == 0 {
		return enroll.Credential{}, nil, connect.NewError(connect.CodePermissionDenied, errors.New("a verified node client certificate is required"))
	}
	cred, err := s.authority.NodeCredentialForCertificateContext(ctx, state.PeerCertificates[0])
	if err != nil {
		return enroll.Credential{}, nil, connect.NewError(connect.CodePermissionDenied, errors.New("certificate has no active enrollment grant"))
	}
	if objectID == "" || objectID != cred.NodeID {
		return enroll.Credential{}, nil, connect.NewError(connect.CodePermissionDenied, errors.New("cross-node object refused"))
	}
	if err := s.boundary.AuthorizeNodeOperation(cred, objectID, scope); err != nil {
		return enroll.Credential{}, nil, connect.NewError(connect.CodePermissionDenied, errors.New("node scope refused"))
	}
	node, err := s.store.GetNode(ctx, cred.NodeID)
	if err != nil || node == nil {
		return enroll.Credential{}, nil, connect.NewError(connect.CodePermissionDenied, errors.New("enrolled node record not found"))
	}
	return cred, node, nil
}

func validateNodeEnvelope(cred enroll.Credential, node *storage.Node, envelope *v1.OperationEnvelope, report proto.Message) (*v1.OperationResult, error) {
	if envelope == nil || envelope.GetOperationId() == "" ||
		envelope.GetNodeId() != cred.NodeID ||
		envelope.GetEndpointGeneration() != node.EndpointGeneration ||
		envelope.GetCredentialGeneration() != cred.CredentialGeneration ||
		envelope.GetDeadline() == nil || envelope.GetDeadline().CheckValid() != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("report envelope does not match the enrolled node"))
	}
	hash, err := enroll.ReportHash(report)
	if err != nil || !bytes.Equal(hash, envelope.GetRequestHash()) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("report hash mismatch"))
	}
	return &v1.OperationResult{
		OperationId: envelope.GetOperationId(),
		Phase:       v1.NodeOperationPhase_NODE_OPERATION_PHASE_SUCCEEDED,
		CompletedAt: timestamppb.Now(),
	}, nil
}

func (s *nodeControlService) NegotiateVersion(ctx context.Context, req *connect.Request[v1.NegotiateVersionRequest]) (*connect.Response[v1.NegotiateVersionResponse], error) {
	if _, _, err := s.requireEnrolledNode(ctx, req.Msg.GetNodeId(), "node:report"); err != nil {
		return nil, err
	}
	return connect.NewResponse(native.NegotiateVersion(req.Msg.GetEndpoint())), nil
}

func (s *nodeControlService) OpenControlSession(ctx context.Context, req *connect.Request[v1.OpenControlSessionRequest]) (*connect.Response[v1.OpenControlSessionResponse], error) {
	cred, node, err := s.requireEnrolledNode(ctx, req.Msg.GetIdentity().GetNodeId(), "node:report")
	if err != nil {
		return nil, err
	}
	if node.Transport != managedAgentTransport || node.EnrollmentState != "active" {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("node is not an active managed agent"))
	}
	daemonID := strings.TrimSpace(req.Msg.GetIdentity().GetDaemonId())
	if daemonID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("daemon_id is required"))
	}
	if node.DaemonID != "" && node.DaemonID != daemonID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("session requests a different daemon"))
	}
	if node.DaemonID == "" {
		node.DaemonID = daemonID
		if err := s.store.UpdateNode(ctx, node); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to pin node daemon identity"))
		}
	}
	return connect.NewResponse(&v1.OpenControlSessionResponse{
		Session: &v1.ControlSession{
			SessionId:         uuid.NewString(),
			NodeId:            cred.NodeID,
			Deadline:          timestamppb.New(time.Now().Add(nodeControlSessionTTL)),
			MaxInFlight:       1,
			MaxMessageBytes:   128 << 10,
			HeartbeatInterval: durationpb.New(nodeControlHeartbeat),
		},
	}), nil
}

func (s *nodeControlService) ReportPreflight(ctx context.Context, req *connect.Request[v1.ReportPreflightRequest]) (*connect.Response[v1.ReportPreflightResponse], error) {
	cred, node, err := s.requireEnrolledNode(ctx, req.Msg.GetReport().GetNodeId(), "node:report")
	if err != nil {
		return nil, err
	}
	result, err := validateNodeEnvelope(cred, node, req.Msg.GetEnvelope(), req.Msg.GetReport())
	if err != nil {
		return nil, err
	}
	if caps := req.Msg.GetEnvelope().GetCapabilitySnapshot(); caps != nil {
		node.ProtocolVersion = caps.GetProtocolVersion()
		if raw, mErr := protojson.Marshal(caps); mErr == nil {
			node.CapabilitiesJSON = string(raw)
			node.CapabilityOwner = managedAgentTransport
		}
		if err := s.store.UpdateNode(ctx, node); err != nil {
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to persist node preflight metadata"))
		}
	}
	return connect.NewResponse(&v1.ReportPreflightResponse{Result: result}), nil
}

func (s *nodeControlService) ReportHealth(ctx context.Context, req *connect.Request[v1.ReportHealthRequest]) (*connect.Response[v1.ReportHealthResponse], error) {
	cred, node, err := s.requireEnrolledNode(ctx, req.Msg.GetReport().GetNodeId(), "node:heartbeat")
	if err != nil {
		return nil, err
	}
	result, err := validateNodeEnvelope(cred, node, req.Msg.GetEnvelope(), req.Msg.GetReport())
	if err != nil {
		return nil, err
	}
	report := req.Msg.GetReport()
	if node.DaemonID != "" && report.GetDaemonId() != "" && node.DaemonID != report.GetDaemonId() {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("health report daemon mismatch"))
	}
	if node.DaemonID == "" && strings.TrimSpace(report.GetDaemonId()) != "" {
		node.DaemonID = strings.TrimSpace(report.GetDaemonId())
	}
	now := time.Now().UTC()
	node.LastHeartbeat = &now
	if report.GetReachable() {
		node.Status = storage.NodeStatusOnline
	} else {
		node.Status = storage.NodeStatusOffline
	}
	if caps := report.GetCapabilities(); caps != nil {
		node.ProtocolVersion = caps.GetProtocolVersion()
		if raw, mErr := protojson.Marshal(caps); mErr == nil && json.Valid(raw) {
			node.CapabilitiesJSON = string(raw)
			node.CapabilityOwner = managedAgentTransport
		}
	}
	if err := s.store.UpdateNode(ctx, node); err != nil {
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to persist node health"))
	}
	return connect.NewResponse(&v1.ReportHealthResponse{Result: result}), nil
}

func (s *nodeControlService) AckOperation(ctx context.Context, req *connect.Request[v1.AckOperationRequest]) (*connect.Response[v1.AckOperationResponse], error) {
	cred, node, err := s.requireEnrolledNode(ctx, req.Msg.GetEnvelope().GetNodeId(), "node:ack")
	if err != nil {
		return nil, err
	}
	env := req.Msg.GetEnvelope()
	if env == nil || env.GetOperationId() == "" ||
		env.GetEndpointGeneration() != node.EndpointGeneration ||
		env.GetCredentialGeneration() != cred.CredentialGeneration {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("operation ack does not match enrolled node"))
	}
	return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("no managed operation dispatch queue is mounted"))
}

func (s *nodeControlService) DispatchOperation(ctx context.Context, req *connect.Request[v1.DispatchOperationRequest]) (*connect.Response[v1.DispatchOperationResponse], error) {
	nodeID := req.Msg.GetTarget().GetNodeId()
	if err := s.authorizeOperator(ctx, req.Header(), rbac.ActionUpdate, nodeID); err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.DispatchOperationResponse{
		Routed:            false,
		UnavailableReason: "no active managed dispatch transport",
	}), nil
}
