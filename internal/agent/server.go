package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	proto "github.com/tidefly-oss/tidefly-plane/internal/agent/proto"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/ca"
	"github.com/tidefly-oss/tidefly-plane/internal/platform/eventbus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	"github.com/tidefly-oss/tidefly-plane/internal/models"
)

const (
	defaultGRPCPort = ":7443"
)

// Server is the gRPC server running on the Plane.
// Workers connect to it via mTLS and establish a bidirectional stream.
type Server struct {
	proto.UnimplementedAgentServiceServer

	db        *gorm.DB
	caService *ca.Service
	bus       *eventbus.Bus
	registry  *Registry
	grpcSrv   *grpc.Server
	port      string
}

func NewServer(db *gorm.DB, caService *ca.Service, bus *eventbus.Bus, port string) *Server {
	if port == "" {
		port = defaultGRPCPort
	}
	return &Server{
		db:        db,
		caService: caService,
		bus:       bus,
		registry:  NewRegistry(),
		port:      port,
	}
}

// Start builds the mTLS gRPC server and starts listening.
// Blocks until ctx is canceled.
func (s *Server) Start(ctx context.Context) error {
	tlsCfg, err := s.buildTLSConfig()
	if err != nil {
		return fmt.Errorf("agent server: build TLS config: %w", err)
	}

	creds := credentials.NewTLS(tlsCfg)
	s.grpcSrv = grpc.NewServer(
		grpc.Creds(creds),
		grpc.KeepaliveParams(keepaliveParams()),
		grpc.KeepaliveEnforcementPolicy(keepalivePolicy()),
	)

	proto.RegisterAgentServiceServer(s.grpcSrv, s)

	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.port)
	if err != nil {
		return fmt.Errorf("agent server: listen %s: %w", s.port, err)
	}

	slog.Info("agent server: listening", "port", s.port)

	errCh := make(chan error, 1)
	go func() { errCh <- s.grpcSrv.Serve(lis) }()

	select {
	case <-ctx.Done():
		slog.Info("agent server: shutting down")
		s.grpcSrv.GracefulStop()
		return nil
	case err := <-errCh:
		return fmt.Errorf("agent server: %w", err)
	}
}

// Registry returns the worker registry (used by other manifest to send commands).
func (s *Server) Registry() *Registry {
	return s.registry
}

// ── AgentService implementation ───────────────────────────────────────────────

func (s *Server) Ping(_ context.Context, req *proto.PingRequest) (*proto.PingResponse, error) {
	var worker models.WorkerNode
	if err := s.db.Where("id = ? AND status != ?", req.WorkerId, models.WorkerStatusRevoked).
		First(&worker).Error; err != nil {
		return nil, status.Error(codes.Unauthenticated, "worker not found or revoked")
	}

	return &proto.PingResponse{
		PlaneVersion: "0.1.0",
		Timestamp:    time.Now().UnixMilli(),
	}, nil
}

func (s *Server) Connect(stream proto.AgentService_ConnectServer) error {
	workerID, err := workerIDFromContext(stream.Context())
	if err != nil {
		return status.Error(codes.Unauthenticated, "could not identify worker from certificate")
	}

	var worker models.WorkerNode
	if err := s.db.Where("id = ? AND status != ?", workerID, models.WorkerStatusRevoked).
		First(&worker).Error; err != nil {
		return status.Error(codes.Unauthenticated, "worker not found or revoked")
	}

	peerIP := ""
	if p, ok := peer.FromContext(stream.Context()); ok {
		if addr, ok := p.Addr.(*net.TCPAddr); ok {
			peerIP = addr.IP.String()
		}
	}

	conn := s.registry.Register(workerID, stream)
	defer s.registry.Unregister(workerID)

	slog.Info("agent server: worker connected", "worker_id", workerID, "ip", peerIP)

	// Publish connected event
	s.bus.Publish(eventbus.Event{
		Type:  eventbus.EventWorkerUpdated,
		Topic: eventbus.TopicWorkers,
		Payload: eventbus.WorkerUpdatedPayload{
			ID:     workerID,
			Name:   worker.Name,
			Status: string(models.WorkerStatusConnected),
		},
	})

	if err := s.handleHello(stream, &worker, peerIP); err != nil {
		return err
	}

	for {
		select {
		case <-stream.Context().Done():
			slog.Info("agent server: worker disconnected", "worker_id", workerID)
			s.markDisconnected(&worker)
			return nil
		case <-conn.done:
			return nil
		default:
			msg, err := stream.Recv()
			if err == io.EOF {
				slog.Info("agent server: worker closed stream", "worker_id", workerID)
				s.markDisconnected(&worker)
				return nil
			}
			if err != nil {
				slog.Error("agent server: recv error", "worker_id", workerID, "error", err)
				s.markDisconnected(&worker)
				return status.Error(codes.Internal, "recv error")
			}

			s.handleMessage(stream.Context(), &worker, msg, conn)
		}
	}
}

// ── message handling ──────────────────────────────────────────────────────────

func (s *Server) handleHello(stream proto.AgentService_ConnectServer, worker *models.WorkerNode, ip string) error {
	msg, err := stream.Recv()
	if err != nil {
		return status.Error(codes.Internal, "failed to receive hello")
	}

	hello, ok := msg.Payload.(*proto.AgentMessage_Hello)
	if !ok {
		return status.Error(codes.InvalidArgument, "expected AgentHello as first message")
	}

	worker.MarkConnected(ip, hello.Hello.AgentVersion)
	worker.OS = hello.Hello.Os
	worker.Arch = hello.Hello.Arch
	worker.RuntimeType = hello.Hello.RuntimeType
	if hello.Hello.CpuCores > 0 {
		worker.CPUCores = hello.Hello.CpuCores
	}
	if hello.Hello.MemTotalMb > 0 {
		worker.MemTotalMB = hello.Hello.MemTotalMb
	}
	s.db.Save(worker)

	return stream.Send(
		&proto.PlaneMessage{
			CommandId: "hello-ack",
			WorkerId:  worker.ID,
			Payload: &proto.PlaneMessage_Ack{
				Ack: &proto.PlaneAck{Accepted: true},
			},
		},
	)
}

func (s *Server) handleMessage(
	_ context.Context,
	worker *models.WorkerNode,
	msg *proto.AgentMessage,
	conn *WorkerConn,
) {
	switch p := msg.Payload.(type) {
	case *proto.AgentMessage_Heartbeat:
		hb := p.Heartbeat
		worker.UpdateHeartbeat(hb.CpuPercent, hb.MemPercent, hb.ContainerCount)
		if err := s.db.Model(worker).Updates(
			map[string]any{
				"last_seen_at":    worker.LastSeenAt,
				"cpu_percent":     worker.CPUPercent,
				"mem_percent":     worker.MemPercent,
				"container_count": worker.ContainerCount,
			},
		).Error; err != nil {
			slog.Warn("agent server: heartbeat update failed", "worker_id", worker.ID, "error", err)
		}
		slog.Debug(
			"agent server: heartbeat",
			"worker_id", worker.ID,
			"containers", hb.ContainerCount,
			"cpu", hb.CpuPercent,
			"mem", hb.MemPercent,
		)
		// Publish heartbeat over WS so frontend updates reactively
		s.bus.Publish(eventbus.Event{
			Type:  eventbus.EventWorkerUpdated,
			Topic: eventbus.TopicWorkers,
			Payload: eventbus.WorkerUpdatedPayload{
				ID:             worker.ID,
				Name:           worker.Name,
				Status:         string(models.WorkerStatusConnected),
				CPUPercent:     hb.CpuPercent,
				MemPercent:     hb.MemPercent,
				ContainerCount: hb.ContainerCount,
			},
		})

	case *proto.AgentMessage_CommandAck:
		conn.resolveAck(p.CommandAck.CommandId, p.CommandAck.Accepted, p.CommandAck.Reason)

	case *proto.AgentMessage_ContainerList:
		conn.resolveResult(p.ContainerList.CommandId, p.ContainerList)

	case *proto.AgentMessage_ContainerLogs:
		conn.pushLog(p.ContainerLogs)

	case *proto.AgentMessage_Metrics:
		conn.resolveResult(p.Metrics.CommandId, p.Metrics)

	case *proto.AgentMessage_DeployResult:
		conn.resolveResult(p.DeployResult.CommandId, p.DeployResult)

	case *proto.AgentMessage_HealResult:
		conn.resolveResult(p.HealResult.CommandId, p.HealResult)

	case *proto.AgentMessage_ScaleResult:
		conn.resolveResult(p.ScaleResult.CommandId, p.ScaleResult)

	case *proto.AgentMessage_Error:
		slog.Error(
			"agent server: worker error",
			"worker_id", worker.ID,
			"code", p.Error.Code,
			"message", p.Error.Message,
		)
		conn.resolveAck(p.Error.CommandId, false, p.Error.Message)
	}
}

func (s *Server) markDisconnected(worker *models.WorkerNode) {
	worker.MarkDisconnected()
	s.db.Model(worker).Update("status", models.WorkerStatusDisconnected)
	s.bus.Publish(eventbus.Event{
		Type:  eventbus.EventWorkerUpdated,
		Topic: eventbus.TopicWorkers,
		Payload: eventbus.WorkerUpdatedPayload{
			ID:     worker.ID,
			Name:   worker.Name,
			Status: string(models.WorkerStatusDisconnected),
		},
	})
}

// ── TLS ───────────────────────────────────────────────────────────────────────

func (s *Server) buildTLSConfig() (*tls.Config, error) {
	caCertPEM, err := s.caService.GetCACertPEM()
	if err != nil {
		return nil, fmt.Errorf("get CA cert: %w", err)
	}

	dnsNames := s.planeCertSANs()

	_, planeCertPEM, planeKeyPEM, err := s.caService.IssuePlaneCert(dnsNames)
	if err != nil {
		return nil, fmt.Errorf("issue plane cert: %w", err)
	}

	cert, err := tls.X509KeyPair([]byte(planeCertPEM), []byte(planeKeyPEM))
	if err != nil {
		return nil, fmt.Errorf("load plane cert: %w", err)
	}

	certPool := x509.NewCertPool()
	if !certPool.AppendCertsFromPEM([]byte(caCertPEM)) {
		return nil, fmt.Errorf("parse CA cert")
	}

	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientCAs:    certPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS13,
	}, nil
}

// planeCertSANs collects the DNS names that go into the Plane certificate.
func (s *Server) planeCertSANs() []string {
	var dnsNames []string

	if instanceURL := os.Getenv("INSTANCE_URL"); instanceURL != "" {
		host := strings.TrimPrefix(instanceURL, "https://")
		host = strings.TrimPrefix(host, "http://")
		host = strings.TrimSuffix(host, "/")
		if host != "" {
			dnsNames = appendUnique(dnsNames, host)
		}
	}

	// Base domain — prefer TRAEFIK_BASE_DOMAIN, fall back to legacy CADDY_BASE_DOMAIN.
	baseDomain := os.Getenv("TRAEFIK_BASE_DOMAIN")
	if baseDomain == "" {
		baseDomain = os.Getenv("CADDY_BASE_DOMAIN")
	}
	if baseDomain != "" {
		dnsNames = appendUnique(dnsNames, "dashboard."+baseDomain)
	}

	return dnsNames
}

func appendUnique(list []string, v string) []string {
	for _, existing := range list {
		if existing == v {
			return list
		}
	}
	return append(list, v)
}

// ── helpers ───────────────────────────────────────────────────────────────────

func workerIDFromContext(ctx context.Context) (string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", fmt.Errorf("no peer info")
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return "", fmt.Errorf("no TLS info")
	}
	if len(tlsInfo.State.PeerCertificates) == 0 {
		return "", fmt.Errorf("no client certificate")
	}
	cn := tlsInfo.State.PeerCertificates[0].Subject.CommonName
	const prefix = "tidefly-plane-worker-"
	if len(cn) <= len(prefix) {
		return "", fmt.Errorf("invalid cert CN: %s", cn)
	}
	return cn[len(prefix):], nil
}
