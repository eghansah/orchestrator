package tlsutil

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// ServerTLSConfig returns a tls.Config for the gRPC server.
//
// The server presents ownCert. Client certs are requested but neither required
// nor verified at the TLS layer: a joining node presents a certificate that is
// not yet pinned, and Heartbeat must see that certificate to bind it to the
// node record. Authorization therefore happens per RPC, in the interceptors
// returned by NodeAuthInterceptor/NodeAuthStreamInterceptor, which deny every
// NodeService method except the join/heartbeat exemption unless the presented
// certificate is pinned in cluster state.
func ServerTLSConfig(ownCert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates: []tls.Certificate{ownCert},
		ClientAuth:   tls.RequestClientCert,
	}
}

// ClientTLSConfig returns a tls.Config for a gRPC client connecting to a peer.
//
// The client presents ownCert. If serverCertDER is non-nil the server's cert is
// verified against that exact DER (key pinning). If serverCertDER is nil the
// server cert is not verified — use this only for the initial TOFU join heartbeat.
func ClientTLSConfig(ownCert tls.Certificate, serverCertDER []byte) *tls.Config {
	cfg := &tls.Config{
		Certificates:       []tls.Certificate{ownCert},
		InsecureSkipVerify: true, // we do our own pinning below
	}
	if serverCertDER != nil {
		pinned := serverCertDER
		cfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("server presented no certificate")
			}
			if !bytes.Equal(rawCerts[0], pinned) {
				return errors.New("server certificate does not match pinned cert")
			}
			return nil
		}
	}
	return cfg
}

// readOnlyMethods are the ControlService calls a read-only token may make. A
// method not listed here needs the admin token, including any added later.
// GetOpenBaoStatus is left out because it returns the AppRole role_id, and
// RunNetworkTroubleshoot and RunDoctor because they make the node open
// connections, and GetWorkloadLogs because container output is whatever the application printed.
var readOnlyMethods = func() map[string]struct{} {
	m := map[string]struct{}{}
	for _, name := range []string{
		"ListWorkloads", "ListNodes", "GetClusterState", "ListIngress", "ListService",
		"ListSecrets", "ListDeletedItems", "ListConfigValues", "ListCronJobs",
		"ListCronFirings", "GetBaoSealStatus", "ListApps", "ListReleases", "GetRelease", "ListRegistries",
		"InspectWorkload", "GetMTLS",
	} {
		m["/orchestrator.ControlService/"+name] = struct{}{}
	}
	return m
}()

// authorizeControl enforces bearer-token authentication for ControlService
// methods. Non-ControlService methods are left to their own interceptors.
func authorizeControl(ctx context.Context, fullMethod, token string, readOnly []string, lookup TokenLookup) error {
	if !strings.HasPrefix(fullMethod, "/orchestrator.ControlService/") {
		return nil
	}
	if token == "" {
		return status.Error(codes.Unauthenticated, "ControlService authentication is not configured")
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "missing metadata")
	}
	vals := md.Get("authorization")
	if len(vals) == 0 {
		return status.Error(codes.Unauthenticated, "authorization token required")
	}
	provided := strings.TrimPrefix(vals[0], "Bearer ")
	if subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1 {
		return nil
	}
	for _, t := range readOnly {
		if t != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(t)) == 1 {
			if _, ok := readOnlyMethods[fullMethod]; ok {
				return nil
			}
			return status.Error(codes.PermissionDenied, "this token is read-only")
		}
	}
	if lookup != nil {
		switch lookup(provided) {
		case "admin":
			return nil
		case "readonly":
			if _, ok := readOnlyMethods[fullMethod]; ok {
				return nil
			}
			return status.Error(codes.PermissionDenied, "this token is read-only")
		}
	}
	return status.Error(codes.Unauthenticated, "invalid token")
}

// TokenLookup maps a presented bearer token to "admin" or "readonly" when it
// is a valid API token, and to "" otherwise.
type TokenLookup func(presented string) string

// ControlAuthInterceptor is a gRPC unary server interceptor that enforces bearer
// token authentication for all ControlService RPCs. NodeService RPCs are skipped
// because NodeAuthInterceptor covers them.
func ControlAuthInterceptor(token string, readOnly ...string) grpc.UnaryServerInterceptor {
	return ControlAuthInterceptorLookup(token, nil, readOnly...)
}

// ControlAuthInterceptorLookup is ControlAuthInterceptor that also accepts the
// API tokens lookup recognises.
func ControlAuthInterceptorLookup(token string, lookup TokenLookup, readOnly ...string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := authorizeControl(ctx, info.FullMethod, token, readOnly, lookup); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// ControlAuthStreamInterceptor is the streaming counterpart of
// ControlAuthInterceptor, so a streaming ControlService method cannot bypass
// the bearer token.
func ControlAuthStreamInterceptor(token string, readOnly ...string) grpc.StreamServerInterceptor {
	return ControlAuthStreamInterceptorLookup(token, nil, readOnly...)
}

// ControlAuthStreamInterceptorLookup is the streaming counterpart of
// ControlAuthInterceptorLookup.
func ControlAuthStreamInterceptorLookup(token string, lookup TokenLookup, readOnly ...string) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := authorizeControl(ss.Context(), info.FullMethod, token, readOnly, lookup); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

const nodeServicePrefix = "/orchestrator.NodeService/"

// NodeServiceUnauthenticated lists the NodeService methods reachable without a
// pinned client certificate. Heartbeat is the join path: it authenticates
// callers itself with the join token and by binding the certificate presented
// on the connection (see PeerCertDER). Every other NodeService method, including
// ones added later, requires a pinned certificate.
var NodeServiceUnauthenticated = map[string]struct{}{
	nodeServicePrefix + "Heartbeat": {},
}

// PeerCertDER returns the leaf certificate the client presented on the TLS
// connection carrying ctx, or nil when none was presented.
func PeerCertDER(ctx context.Context) []byte {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(tlsInfo.State.PeerCertificates) == 0 {
		return nil
	}
	return tlsInfo.State.PeerCertificates[0].Raw
}

// authorizeNode enforces pinned-certificate identity for NodeService methods.
// Non-NodeService methods are left to their own interceptors.
func authorizeNode(ctx context.Context, fullMethod string, isPinned func(certDER []byte) bool) error {
	if !strings.HasPrefix(fullMethod, nodeServicePrefix) {
		return nil
	}
	if _, ok := NodeServiceUnauthenticated[fullMethod]; ok {
		return nil
	}
	der := PeerCertDER(ctx)
	if der == nil {
		return status.Error(codes.Unauthenticated, "mTLS client certificate required")
	}
	if !isPinned(der) {
		return status.Error(codes.Unauthenticated, "client certificate not registered in cluster")
	}
	return nil
}

// NodeAuthInterceptor is a gRPC unary server interceptor that requires a pinned
// client certificate for every NodeService method except those listed in
// NodeServiceUnauthenticated.
func NodeAuthInterceptor(isPinned func(certDER []byte) bool) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := authorizeNode(ctx, info.FullMethod, isPinned); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}

// NodeAuthStreamInterceptor is the streaming counterpart of NodeAuthInterceptor
// (ForwardTCP and any future streaming NodeService method).
func NodeAuthStreamInterceptor(isPinned func(certDER []byte) bool) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := authorizeNode(ss.Context(), info.FullMethod, isPinned); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

// CertPin returns the pin of a DER certificate: "sha256:" followed by the
// lowercase hex SHA-256 of the DER bytes. Pins identify self-signed node
// certificates, which carry no hostname to verify.
func CertPin(der []byte) string {
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ValidPin reports whether pin has the CertPin format.
func ValidPin(pin string) bool {
	h, ok := strings.CutPrefix(pin, "sha256:")
	if !ok || len(h) != 2*sha256.Size {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}

// ClientTLSConfigPin is ClientTLSConfig for a server known only by its pin
// (see CertPin), such as the seed in a join string or a ctl server pin.
func ClientTLSConfigPin(ownCert *tls.Certificate, pin string) *tls.Config {
	cfg := &tls.Config{
		InsecureSkipVerify: true, // verified by pin below
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("server presented no certificate")
			}
			if got := CertPin(rawCerts[0]); !strings.EqualFold(got, pin) {
				return fmt.Errorf("server certificate %s does not match pin %s", got, pin)
			}
			return nil
		},
	}
	if ownCert != nil {
		cfg.Certificates = []tls.Certificate{*ownCert}
	}
	return cfg
}
