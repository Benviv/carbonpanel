// SPDX-License-Identifier: MPL-2.0
package rpc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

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
	nodeControlMaxMessageBytes        = 256 << 10
	nodeControlSessionTTL             = 30 * time.Second
	nodeControlHeartbeat              = 5 * time.Second
	managedAgentTransport             = "managed_agent"
	nodeControlChallengeWindow        = time.Minute
	nodeControlChallengePerIPLimit    = 10
	nodeControlChallengeGlobalLimit   = 60
	nodeControlClaimPerIPLimit        = 20
	nodeControlClaimGlobalLimit       = 120
	nodeControlChallengeTrackedIPsMax = 4096
)

type challengeRateLimiter struct {
	mu          sync.Mutex
	perIPLimit  int
	globalLimit int
	window      time.Time
	global      int
	perHost     map[string]int
}

func newChallengeRateLimiter(perIPLimit, globalLimit int) *challengeRateLimiter {
	return &challengeRateLimiter{
		perIPLimit:  perIPLimit,
		globalLimit: globalLimit,
	}
}

func (l *challengeRateLimiter) allow(remoteAddr string, now time.Time) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.window.IsZero() || now.Sub(l.window) >= nodeControlChallengeWindow {
		l.window = now
		l.global = 0
		l.perHost = make(map[string]int)
	}
	if l.global >= l.globalLimit {
		return false
	}
	if l.perHost[host] >= l.perIPLimit {
		return false
	}
	if _, ok := l.perHost[host]; !ok && len(l.perHost) >= nodeControlChallengeTrackedIPsMax {
		return false
	}
	l.global++
	l.perHost[host]++
	return true
}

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
	if err := validateNodeControlServerCert(serverCert, caCert, caKey); err != nil {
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
	// Separate buckets prevent unauthenticated BeginEnrollmentChallenge floods
	// from starving in-flight ClaimEnrollment calls. RemoteAddr is used directly
	// without trusting forwarded headers; under l4_passthrough, clients behind
	// a single L4 proxy share that proxy's RemoteAddr until PROXY protocol v2
	// is wired (ADR 0019).
	beginRateLimiter := newChallengeRateLimiter(nodeControlChallengePerIPLimit, nodeControlChallengeGlobalLimit)
	claimRateLimiter := newChallengeRateLimiter(nodeControlClaimPerIPLimit, nodeControlClaimGlobalLimit)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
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
		switch r.URL.Path {
		case conn.NodeControlServiceBeginEnrollmentChallengeProcedure:
			if !beginRateLimiter.allow(r.RemoteAddr, time.Now()) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "enrollment challenge rate limit exceeded", http.StatusTooManyRequests)
				return
			}
		case conn.NodeControlServiceClaimEnrollmentProcedure:
			if !claimRateLimiter.allow(r.RemoteAddr, time.Now()) {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "enrollment claim rate limit exceeded", http.StatusTooManyRequests)
				return
			}
		}
		ctx := context.WithValue(r.Context(), nodeEnrollmentTLSKey{}, r.TLS)
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
}

func loadNodeControlCA(certFile, keyFile string) (*x509.Certificate, crypto.Signer, *x509.CertPool, error) {
	for _, f := range []struct {
		name string
		path string
	}{
		{"node control client CA certificate", certFile},
		{"node control client CA key", keyFile},
	} {
		info, err := os.Stat(f.path)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("stat %s: %w", f.name, err)
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return nil, nil, nil, fmt.Errorf("%s must be a non-empty regular file", f.name)
		}
	}
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read node control client CA certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("read node control client CA key: %w", err)
	}
	block, rest := pem.Decode(certPEM)
	if block == nil {
		return nil, nil, nil, errors.New("node control client CA certificate is not valid PEM")
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, nil, nil, errors.New("node control client CA certificate file must contain exactly one PEM block")
	}
	caCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("parse node control client CA certificate: %w", err)
	}
	if !caCert.BasicConstraintsValid || !caCert.IsCA || caCert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, nil, nil, errors.New("node control client CA certificate must be a CA certificate with cert-sign usage")
	}
	keyBlock, keyRest := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, nil, nil, errors.New("node control client CA key is not valid PEM")
	}
	if len(bytes.TrimSpace(keyRest)) != 0 {
		return nil, nil, nil, errors.New("node control client CA key file must contain exactly one PEM block")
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
	pool.AddCert(caCert)
	return caCert, signer, pool, nil
}

// validateNodeControlServerCert enforces separation between the client-auth
// signing CA and the TLS serving certificate/key across the entire presented
// server chain (e.g. fullchain.pem). A server leaf with its own distinct
// keypair signed by the same CA is still permitted; deployments requiring
// separate root CAs must provision a separate server CA.
func validateNodeControlServerCert(serverCert tls.Certificate, caCert *x509.Certificate, caKey crypto.Signer) error {
	if len(serverCert.Certificate) == 0 || serverCert.PrivateKey == nil {
		return errors.New("node control server TLS certificate and key are required")
	}
	if caCert == nil || caKey == nil {
		return errors.New("node control client CA certificate and key are required")
	}
	caSPKI, err := x509.MarshalPKIXPublicKey(caKey.Public())
	if err != nil {
		return fmt.Errorf("marshal node control client CA public key: %w", err)
	}
	srvSigner, ok := serverCert.PrivateKey.(crypto.Signer)
	if !ok {
		return errors.New("node control server TLS key does not implement crypto.Signer")
	}
	srvKeySPKI, err := x509.MarshalPKIXPublicKey(srvSigner.Public())
	if err != nil {
		return fmt.Errorf("marshal node control server public key: %w", err)
	}
	if bytes.Equal(srvKeySPKI, caSPKI) || bytes.Equal(srvKeySPKI, caCert.RawSubjectPublicKeyInfo) {
		return errors.New("node control server TLS key must not reuse the client CA key")
	}
	for i, der := range serverCert.Certificate {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("parse node control server certificate[%d]: %w", i, err)
		}
		if bytes.Equal(cert.Raw, caCert.Raw) {
			return errors.New("node control server TLS certificate must not reuse the client CA certificate")
		}
		if bytes.Equal(cert.RawSubjectPublicKeyInfo, caCert.RawSubjectPublicKeyInfo) || bytes.Equal(cert.RawSubjectPublicKeyInfo, caSPKI) {
			return errors.New("node control server TLS certificate must not reuse the client CA public key")
		}
	}
	return nil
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

var errEmptyEnrollmentIdentity = errors.New("enrollment returned no node identity")

func refreshLockedAuthority(ctx context.Context, locked *enroll.LockedBoundary) {
	// Reload committed storage while a.mu is still held and after the outer
	// transaction has rolled back and released its DB connection, so no caller
	// can observe uncommitted in-memory state and cancellation cannot skip it.
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := locked.Refresh(refreshCtx); err != nil {
		log.Printf("[node-control] failed to refresh enrollment authority after rollback: %v", err)
	}
}

func validateNewManagedRegistration(msg *v1.CreateEnrollmentRequest) error {
	id := msg.GetNodeId()
	hexID := strings.TrimPrefix(id, "node-")
	if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id || parsed.Version() != 4 || parsed.Variant() != uuid.RFC4122 {
		if _, err := hex.DecodeString(hexID); err != nil || len(hexID) != 32 || hexID != strings.ToLower(hexID) {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("a supported first-boot node ID is required"))
		}
	}
	label := msg.GetNodeLabel()
	if len(label) == 0 || len(label) > 128 || strings.TrimSpace(label) != label || strings.ContainsFunc(label, unicode.IsControl) {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("a node label of 1 to 128 bytes without edge whitespace or control characters is required"))
	}
	if !msg.GetTtl().IsValid() || msg.GetProtocolVersion() <= 0 || len(msg.GetRequiredCapabilities()) == 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("an enrollment TTL, protocol version, and required capabilities are required"))
	}
	for _, capability := range msg.GetRequiredCapabilities() {
		if capability == v1.NodeCapability_NODE_CAPABILITY_UNSPECIFIED || v1.NodeCapability_name[int32(capability)] == "" {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("an enrollment capability is unknown"))
		}
	}
	return nil
}

func (s *nodeControlService) CreateEnrollment(ctx context.Context, req *connect.Request[v1.CreateEnrollmentRequest]) (*connect.Response[v1.CreateEnrollmentResponse], error) {
	nodeID := req.Msg.GetNodeId()
	if err := s.authorizeOperator(ctx, req.Header(), rbac.ActionCreate, nodeID); err != nil {
		return nil, err
	}
	registerNew := req.Msg.GetRegisterNewNode()
	expectedEndpointGen := int64(1)
	if registerNew {
		if err := validateNewManagedRegistration(req.Msg); err != nil {
			return nil, err
		}
	} else {
		node, err := s.store.GetNode(ctx, nodeID)
		if err != nil {
			if errors.Is(err, storage.ErrNodeNotFound) {
				return nil, connect.NewError(connect.CodeNotFound, errors.New("target node not found"))
			}
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to load target node"))
		}
		if !node.Enabled {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("target node is disabled"))
		}
		if node.EndpointGeneration <= 0 {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("node has invalid endpoint generation"))
		}
		if node.EnrollmentState == storage.NodeEnrollmentStateActive {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("node already has an active enrollment; revoke it first"))
		}
		expectedEndpointGen = node.EndpointGeneration
	}
	var reply *v1.CreateEnrollmentResponse
	authorityMutated := false
	// Hold a.mu outside InNodeControlTx so every path acquires locks in the
	// uniform order: a.mu -> DB connection -> SQLite write lock.
	txErr := s.boundary.WithMutationLock(func(locked *enroll.LockedBoundary) error {
		err := s.store.InNodeControlTx(ctx, func(txCtx context.Context) error {
			if registerNew {
				if err := s.store.ReserveManagedEnrollmentNode(txCtx, nodeID, req.Msg.GetNodeLabel()); err != nil {
					return err
				}
			}
			var createErr error
			reply, createErr = locked.CreateEnrollment(txCtx, enroll.Credential{Kind: enroll.CredentialOperator}, req.Msg)
			if createErr != nil {
				return createErr
			}
			authorityMutated = true
			if enrollment := reply.GetEnrollment(); enrollment != nil {
				var expiresAt *time.Time
				if exp := enrollment.GetExpiresAt(); exp != nil && exp.IsValid() {
					t := exp.AsTime()
					expiresAt = &t
				}
				if err := s.store.RecordNodeEnrollmentPending(txCtx, nodeID, enrollment.GetEnrollmentId(), expectedEndpointGen, expiresAt); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil && authorityMutated {
			refreshLockedAuthority(ctx, locked)
		}
		return err
	})
	if txErr != nil {
		if errors.Is(txErr, storage.ErrManagedNodeRegistrationConflict) {
			return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("the node ID or label is already registered"))
		}
		if authorityMutated {
			switch {
			case errors.Is(txErr, storage.ErrNodeEnrollmentConflict):
				return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("node enrollment state changed concurrently"))
			case errors.Is(txErr, context.Canceled):
				return nil, connect.NewError(connect.CodeCanceled, context.Canceled)
			case errors.Is(txErr, context.DeadlineExceeded):
				return nil, connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
			default:
				return nil, connect.NewError(connect.CodeInternal, errors.New("failed to persist enrollment metadata"))
			}
		}
		return nodeEnrollmentResponse(reply, txErr)
	}
	return connect.NewResponse(reply), nil
}

func (s *nodeControlService) ClaimEnrollment(ctx context.Context, req *connect.Request[v1.ClaimEnrollmentRequest]) (*connect.Response[v1.ClaimEnrollmentResponse], error) {
	state, err := bootstrapTLSState(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	// Pre-check that the node record matching the requested enrollment exists
	// and is eligible before acquiring a.mu or opening the enrollment transaction.
	rawEnrollID := req.Msg.GetEnrollmentId()
	if rawEnrollID == "" || strings.TrimSpace(rawEnrollID) != rawEnrollID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("enrollment refused"))
	}
	candidate, getErr := s.store.GetNodeByEnrollmentID(ctx, rawEnrollID)
	if getErr != nil {
		switch {
		case errors.Is(getErr, storage.ErrNodeNotFound):
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("enrollment refused"))
		case errors.Is(getErr, context.Canceled):
			return nil, connect.NewError(connect.CodeCanceled, context.Canceled)
		case errors.Is(getErr, context.DeadlineExceeded):
			return nil, connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
		default:
			return nil, connect.NewError(connect.CodeInternal, errors.New("failed to verify target node eligibility"))
		}
	}
	if !candidate.Enabled || candidate.EndpointGeneration <= 0 || candidate.EnrollmentState != "pending" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("target node is not eligible for enrollment"))
	}
	expectedEndpointGen := candidate.EndpointGeneration
	var reply *v1.ClaimEnrollmentResponse
	authorityMutated := false
	// Hold a.mu outside InNodeControlTx so every path acquires locks in the
	// uniform order: a.mu -> DB connection -> SQLite write lock.
	txErr := s.boundary.WithMutationLock(func(locked *enroll.LockedBoundary) error {
		err := s.store.InNodeControlTx(ctx, func(txCtx context.Context) error {
			var claimErr error
			reply, claimErr = locked.ClaimTLSEnrollment(txCtx, enroll.Credential{Kind: enroll.CredentialBootstrap}, req.Msg, state)
			if claimErr != nil {
				return claimErr
			}
			authorityMutated = true
			if reply == nil || reply.Identity == nil {
				return errEmptyEnrollmentIdentity
			}
			endpointGen, err := s.store.ActivateNodeEnrollment(
				txCtx,
				reply.Identity.GetNodeId(),
				rawEnrollID,
				expectedEndpointGen,
				reply.GetCredentialGeneration(),
				reply.Identity.GetKeyFingerprint(),
			)
			if err != nil {
				return err
			}
			reply.Identity.EndpointGeneration = endpointGen
			return nil
		})
		if err != nil && authorityMutated {
			refreshLockedAuthority(ctx, locked)
		}
		return err
	})
	if txErr != nil {
		if authorityMutated {
			switch {
			case errors.Is(txErr, errEmptyEnrollmentIdentity):
				return nil, connect.NewError(connect.CodeInternal, errEmptyEnrollmentIdentity)
			case errors.Is(txErr, storage.ErrNodeEnrollmentConflict):
				return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("enrolled node record missing or ineligible"))
			case errors.Is(txErr, context.Canceled):
				return nil, connect.NewError(connect.CodeCanceled, context.Canceled)
			case errors.Is(txErr, context.DeadlineExceeded):
				return nil, connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
			default:
				return nil, connect.NewError(connect.CodeInternal, errors.New("failed to persist active node identity"))
			}
		}
		return nodeEnrollmentResponse(reply, txErr)
	}
	return connect.NewResponse(reply), nil
}

func (s *nodeControlService) RevokeCredential(ctx context.Context, req *connect.Request[v1.RevokeCredentialRequest]) (*connect.Response[v1.RevokeCredentialResponse], error) {
	if err := s.authorizeOperator(ctx, req.Header(), rbac.ActionUpdate, req.Msg.GetNodeId()); err != nil {
		return nil, err
	}
	var reply *v1.RevokeCredentialResponse
	authorityMutated := false
	// Hold a.mu outside InNodeControlTx so every path acquires locks in the
	// uniform order: a.mu -> DB connection -> SQLite write lock.
	txErr := s.boundary.WithMutationLock(func(locked *enroll.LockedBoundary) error {
		err := s.store.InNodeControlTx(ctx, func(txCtx context.Context) error {
			var revokeErr error
			reply, revokeErr = locked.RevokeCredential(txCtx, enroll.Credential{Kind: enroll.CredentialOperator}, req.Msg)
			if revokeErr != nil {
				return revokeErr
			}
			authorityMutated = true
			return s.store.RevokeNodeEnrollment(txCtx, req.Msg.GetNodeId())
		})
		if err != nil && authorityMutated {
			refreshLockedAuthority(ctx, locked)
		}
		return err
	})
	if txErr != nil {
		if authorityMutated {
			switch {
			case errors.Is(txErr, storage.ErrNodeNotFound):
				return nil, connect.NewError(connect.CodeNotFound, errors.New("target node not found"))
			case errors.Is(txErr, context.Canceled):
				return nil, connect.NewError(connect.CodeCanceled, context.Canceled)
			case errors.Is(txErr, context.DeadlineExceeded):
				return nil, connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)
			default:
				return nil, connect.NewError(connect.CodeInternal, errors.New("failed to persist node revocation state"))
			}
		}
		return nodeEnrollmentResponse(reply, txErr)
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
	if err != nil {
		if errors.Is(err, storage.ErrNodeNotFound) {
			return enroll.Credential{}, nil, connect.NewError(connect.CodePermissionDenied, errors.New("enrolled node record not found"))
		}
		return enroll.Credential{}, nil, connect.NewError(connect.CodeInternal, errors.New("failed to load enrolled node record"))
	}
	if !node.Enabled || node.Transport != managedAgentTransport || node.EnrollmentState != "active" {
		return enroll.Credential{}, nil, connect.NewError(connect.CodePermissionDenied, errors.New("node is not an active enabled managed agent"))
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
	if !envelope.GetDeadline().AsTime().After(time.Now()) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("report envelope deadline expired"))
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
	daemonID := strings.TrimSpace(req.Msg.GetIdentity().GetDaemonId())
	if daemonID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("daemon_id is required"))
	}
	if node.DaemonID != "" && node.DaemonID != daemonID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("session requests a different daemon"))
	}
	if err := s.store.PinNodeDaemon(ctx, node.ID, daemonID); err != nil {
		if errors.Is(err, storage.ErrNodeDaemonMismatch) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("session requests a different daemon"))
		}
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to pin node daemon identity"))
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
		raw, mErr := protojson.Marshal(caps)
		if mErr != nil || !json.Valid(raw) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid preflight capability snapshot"))
		}
		if err := s.store.RecordNodePreflight(ctx, node.ID, caps.GetProtocolVersion(), string(raw), managedAgentTransport); err != nil {
			if errors.Is(err, storage.ErrNodeEnrollmentConflict) {
				return nil, connect.NewError(connect.CodePermissionDenied, errors.New("node is no longer an active enabled managed agent"))
			}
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
	daemonID := strings.TrimSpace(report.GetDaemonId())
	if daemonID == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("daemon_id is required"))
	}
	if node.DaemonID == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("control session must pin daemon_id before health reporting"))
	}
	if node.DaemonID != daemonID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("health report daemon mismatch"))
	}
	var protoVersion int32
	var capsJSON, capOwner string
	if caps := report.GetCapabilities(); caps != nil {
		raw, mErr := protojson.Marshal(caps)
		if mErr != nil || !json.Valid(raw) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid health capability snapshot"))
		}
		protoVersion = caps.GetProtocolVersion()
		capsJSON = string(raw)
		capOwner = managedAgentTransport
	}
	if err := s.store.RecordNodeHealth(ctx, cred.NodeID, cred.EnrollmentID, daemonID, cred.CredentialGeneration, report.GetReachable(), time.Now().UTC(), protoVersion, capsJSON, capOwner); err != nil {
		if errors.Is(err, storage.ErrNodeDaemonMismatch) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("health report no longer matches the active node"))
		}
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
