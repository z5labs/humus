// Copyright (c) 2026 Z5Labs and Contributors
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

package grpcserver

import (
	"context"
	"errors"
	"fmt"
	"net"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/z5labs/humus"
	"github.com/z5labs/humus/grpc/internal/server"
)

// scope is the instrumentation scope of the logger the Service logs a
// recovered panic through: this package's import path.
const scope = "github.com/z5labs/humus/grpc/grpcserver"

// Service is a humus.Service that serves gRPC over TLS. It is a
// grpc.ServiceRegistrar, so generated code registers services on it:
//
//	cartpb.RegisterCartServiceServer(svc, carts)
type Service struct {
	srv *server.Server
}

// The Service is a grpc.ServiceRegistrar, and a humus.Service.
var (
	_ grpc.ServiceRegistrar = (*Service)(nil)
	_ humus.Service         = (*Service)(nil)
)

// Network is what a Service needs of a host: a way to listen. humus.Host
// implements it, and so does any network of the end user's with this
// method.
type Network interface {
	// ListenTCP announces on the local network address, for "tcp", "tcp4"
	// or "tcp6", like net.ListenConfig.Listen.
	ListenTCP(ctx context.Context, network, address string) (net.Listener, error)
}

// NewService runs CheckAddr and CheckTLS on settings, reporting every bad
// field in one error that names each one, listens on settings.Addr through
// n, with ctx, which bounds the lookup of the address's host, and builds the
// server. A failure to listen, such as EADDRINUSE, is its error, so it fails
// the end user's Init.
//
// humus's options add a stats handler, otelgrpc's, that traces and measures
// every RPC with s.Telemetry's TracerProvider, MeterProvider and Propagator.
// Another one, before it, tells Shutdown which RPCs are running. A
// grpc.StatsHandler in opts is added after both.
//
// humus's options also add a unary and a stream interceptor, the
// outermost ones, that recover a panic of an RPC and fail only that RPC,
// with codes.Internal, as the package doc describes under Panics. Inside
// them, a second stream interceptor gives each stream's handler a context
// that Shutdown cancels, as the package doc describes under Streams at
// shutdown. Inside those, a unary and a stream interceptor strip the
// failure scenario an RPC carries, with s.Faults, unless
// settings.TrustScenario trusts the caller, as the package doc describes
// under Failure injection.
//
// opts come after humus's own options, and humus's transport credentials
// come after opts. An option that grpc-go keeps one value of, such as
// grpc.MaxRecvMsgSize, replaces humus's. An option that chains, such as
// grpc.ChainUnaryInterceptor, is added inside humus's. grpc.Creds in opts
// has no effect, so every connection is served with settings.TLS.
//
// The listener is closed by Shutdown, or by an OnStop function NewService
// registers with s, if the App never serves.
func NewService(ctx context.Context, s *humus.Setup, n Network, settings Settings, opts ...grpc.ServerOption) (*Service, error) {
	if err := checkSettings(settings); err != nil {
		return nil, fmt.Errorf("grpcserver: NewService: %w", err)
	}

	// The stats handler comes before opts, so grpc-go calls it before any
	// stats handler in opts. Every provider and the propagator are passed,
	// so otelgrpc never falls back to OpenTelemetry's globals.
	//
	// server.New adds the credentials after opts, so grpc-go keeps them
	// over any grpc.Creds in opts. credentials.NewTLS clones the config,
	// so the end user's is never changed.
	//
	// The strip interceptors come before opts, so they are chained after
	// server.New's recovery and streams interceptors, and before every
	// interceptor of the end user's.
	all := make([]grpc.ServerOption, 0, 3+len(opts))
	all = append(all,
		grpc.StatsHandler(otelgrpc.NewServerHandler(
			otelgrpc.WithTracerProvider(s.Telemetry.TracerProvider),
			otelgrpc.WithMeterProvider(s.Telemetry.MeterProvider),
			otelgrpc.WithPropagators(s.Telemetry.Propagator),
		)),
		grpc.ChainUnaryInterceptor(server.StripUnary(s.Faults, settings.TrustScenario)),
		grpc.ChainStreamInterceptor(server.StripStream(s.Faults, settings.TrustScenario)),
	)
	all = append(all, opts...)

	srv, err := server.New(ctx, s, n, scope, settings.Addr, credentials.NewTLS(settings.TLS), all...)
	if err != nil {
		return nil, fmt.Errorf("grpcserver: NewService: %w", err)
	}
	return &Service{srv: srv}, nil
}

// checkSettings runs every check on settings, and reports every failure in
// one error, each naming its field.
func checkSettings(settings Settings) error {
	var errs []error
	check := func(field string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %w", field, err))
		}
	}
	check("Settings.Addr", CheckAddr(settings.Addr))
	check("Settings.TLS", CheckTLS(settings.TLS))
	return errors.Join(errs...)
}

// Addr returns the address the Service listens on, with the port the
// Network picked when settings.Addr has port 0.
func (svc *Service) Addr() net.Addr {
	return svc.srv.Addr()
}

// RegisterService implements grpc.ServiceRegistrar. It panics, instead of
// exiting the process as grpc-go does, if it is called after Serve, if
// desc's service is already registered, or if impl doesn't implement
// desc.HandlerType.
func (svc *Service) RegisterService(desc *grpc.ServiceDesc, impl any) {
	if err := svc.srv.RegisterService(desc, impl); err != nil {
		panic(fmt.Errorf("grpcserver: RegisterService: %w", err))
	}
}

// GetServiceInfo returns the registered services, like
// (*grpc.Server).GetServiceInfo, so a Service can be given to
// reflection.Register.
func (svc *Service) GetServiceInfo() map[string]grpc.ServiceInfo {
	return svc.srv.GetServiceInfo()
}

// Serve serves gRPC until Shutdown. It keeps serving after ctx is done,
// through the App's drain delay.
func (svc *Service) Serve(ctx context.Context) error {
	if err := svc.srv.Serve(ctx); err != nil {
		return fmt.Errorf("grpcserver: %w", err)
	}
	return nil
}

// Shutdown stops the server gracefully: it closes every connection still
// in its TLS handshake, stops accepting connections, sends every client a
// GOAWAY, and waits for the RPCs in flight. Once a connection has sent its
// GOAWAY, it ends every streaming RPC on it: it cancels each stream
// handler's context, and a stream whose handler then returns nil or a
// context error ends with codes.Unavailable.
//
// It gives a client that has stopped receiving half of the time left until
// ctx's deadline, and then closes its connection, which is no error. The
// package doc describes both under Streams at shutdown. If ctx has no
// deadline, it waits for such a client until ctx is done.
//
// If ctx is done first, it closes every connection, cancels every RPC,
// waits for every handler to return, and returns an error that wraps ctx's
// error.
func (svc *Service) Shutdown(ctx context.Context) error {
	if err := svc.srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("grpcserver: %w", err)
	}
	return nil
}
