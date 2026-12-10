// Copyright (c) 2026 Z5Labs and Contributors
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

// Package server serves a *grpc.Server as a humus.Service.
//
// It is the code every gRPC server of the grpc module is served with: it
// listens through the Network it is given, builds the *grpc.Server, serves it
// through the drain, and shuts it down with GracefulStop, then Stop once
// the grace period runs out. It knows nothing of TLS or of
// grpcserver.Settings: the transport credentials, if any, are the ones New
// is given. grpcserver.NewService builds on it with TLS required, and
// grpchealth.NewService builds its plaintext health server on it.
//
// Its outermost interceptors recover a panic of an RPC's handler, or of an
// interceptor inside them, and fail only that RPC, with codes.Internal and
// the message "internal error". The panic is recorded as an exception
// event on the RPC's span and as one ERROR record, in the RPC's context,
// through s.Telemetry's logger whose scope is the one New is given: the
// import path of the package building the server, so each package's panics
// are logged as its own.
//
// Inside the recovering stream interceptor, a second one gives every
// streaming RPC's handler a context of its own, derived from the RPC's,
// which Shutdown cancels once the RPC's connection has written its client a
// GOAWAY. A stream whose handler then returns nil or a context error ends
// with codes.Unavailable and the message "server is shutting down", in
// trailers that follow the GOAWAY, so a client that opens the stream again
// opens it on a new connection. Unary RPCs are not cancelled.
//
// A client that has stopped receiving never gets those trailers, and may
// hold a handler in Send. Shutdown gives it half of what is left of the
// grace period, and then closes its connection. A stats handler, the
// server's first, tells Shutdown which RPCs are running on each connection,
// so it closes none that has a handler doing anything but Send.
//
// StripUnary and StripStream are the interceptors that strip the failure
// scenario an RPC carries from a caller the end user doesn't trust. New
// doesn't add them: a server that strips passes them in its options, so
// they run inside the recovery and the streams interceptor, and outside
// every interceptor of the end user's. grpcserver.NewService does;
// grpchealth's own server, which serves only health checks, doesn't.
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"sync"
	"sync/atomic"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/z5labs/humus"
)

// Server is a *grpc.Server, its listener, and the state that makes it a
// humus.Service. It is safe for concurrent use.
type Server struct {
	ln    net.Listener
	srv   *grpc.Server
	conns *conns

	// mu orders RegisterService against Serve, so a registration either
	// happens before Serve or is refused: grpc-go exits the process on one
	// that comes after. serving is set by the first Serve.
	mu      sync.Mutex
	serving bool

	// shutdown is set by the first Shutdown, and stopped is closed when it
	// returns.
	shutdown atomic.Bool
	stopped  chan struct{}
}

// Network is what a Server needs of a host: a way to listen.
type Network interface {
	// ListenTCP announces on the local network address, for "tcp", "tcp4"
	// or "tcp6", like net.ListenConfig.Listen.
	ListenTCP(ctx context.Context, network, address string) (net.Listener, error)
}

// New listens on addr with n.ListenTCP over "tcp", with ctx, which bounds
// the lookup of addr's host, and builds the server with
// grpc.WaitForHandlers(true), a stats handler that records which RPCs are
// running on each connection, a unary and a stream interceptor that recover
// a panic, a stream interceptor inside it that gives each stream's handler a
// context Shutdown cancels, then opts, and then
// grpc.Creds with tc, or with insecure credentials, for plain text, if tc
// is nil. A grpc.Creds in opts has no effect. A failure to listen, such as
// EADDRINUSE, is its error. It registers a function with s.OnStop that
// closes the listener, so a listener whose Server never serves, because
// Init failed after New, is still closed.
//
// scope is the instrumentation scope of the logger a recovered panic is
// logged through, s.Telemetry.LoggerProvider.Logger(scope): the import path
// of the package building the server, such as
// "github.com/z5labs/humus/grpc/grpcserver".
func New(ctx context.Context, s *humus.Setup, n Network, scope, addr string, tc credentials.TransportCredentials, opts ...grpc.ServerOption) (*Server, error) {
	ln, err := n.ListenTCP(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	s.OnStop(func(context.Context) error {
		// Serve and Shutdown close the listener, so it is usually closed
		// already.
		return closeListener(ln)
	})

	// WaitForHandlers comes first, so Stop waits for every handler to
	// return and no handler outlives Shutdown. An option in opts may
	// still replace it.
	//
	// rpcStats comes before any stats handler in opts, so each of them sees
	// the AuthInfo of tc, without the conn that creds adds to it.
	//
	// The recovering interceptors come before opts, so they are the
	// outermost interceptors, and a panic of an interceptor in opts is
	// recovered too. A stats handler is not an interceptor, and stays
	// outside them, so the RPC's span records the Internal code.
	//
	// The interceptor that ends streams at Shutdown is inside the
	// recovery, so a panic of a handler it ran is still recovered, and
	// outside opts, so every interceptor of the end user's sees the
	// context Shutdown cancels.
	//
	// The credentials come last, so grpc-go keeps them over any
	// grpc.Creds in opts, and every connection is one the listener's
	// conns track.
	if tc == nil {
		tc = insecure.NewCredentials()
	}
	logger := s.Telemetry.LoggerProvider.Logger(scope)
	cs := newConns()
	all := make([]grpc.ServerOption, 0, 4+len(opts)+1)
	all = append(all,
		grpc.WaitForHandlers(true),
		grpc.StatsHandler(rpcStats{}),
		grpc.ChainUnaryInterceptor(recoverUnary(logger)),
		grpc.ChainStreamInterceptor(recoverStream(logger), endStreams),
	)
	all = append(all, opts...)
	all = append(all, grpc.Creds(creds{TransportCredentials: tc}))
	return &Server{
		ln:      &listener{Listener: ln, conns: cs},
		srv:     grpc.NewServer(all...),
		conns:   cs,
		stopped: make(chan struct{}),
	}, nil
}

// closeListener closes ln. A listener that is already closed is not an
// error.
func closeListener(ln net.Listener) error {
	if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("closing the listener: %w", err)
	}
	return nil
}

// Addr returns the address the Server listens on, with the port the
// Network picked when addr has port 0.
func (s *Server) Addr() net.Addr {
	return s.ln.Addr()
}

// RegisterService registers impl as desc's service. It returns an error,
// and registers nothing, for each of the three misuses that make
// (*grpc.Server).RegisterService exit the process: a call after Serve, a
// service that is already registered, and an impl that doesn't implement
// desc.HandlerType. Each error names the service.
func (s *Server) RegisterService(desc *grpc.ServiceDesc, impl any) error {
	if impl != nil && desc.HandlerType != nil {
		ht := reflect.TypeOf(desc.HandlerType).Elem()
		if it := reflect.TypeOf(impl); !it.Implements(ht) {
			return fmt.Errorf("service %q: the implementation, of type %v, does not implement %v", desc.ServiceName, it, ht)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.serving {
		return fmt.Errorf("service %q: registered after Serve", desc.ServiceName)
	}
	if _, ok := s.srv.GetServiceInfo()[desc.ServiceName]; ok {
		return fmt.Errorf("service %q: already registered", desc.ServiceName)
	}
	s.srv.RegisterService(desc, impl)
	return nil
}

// GetServiceInfo returns the registered services, as
// (*grpc.Server).GetServiceInfo does.
func (s *Server) GetServiceInfo() map[string]grpc.ServiceInfo {
	return s.srv.GetServiceInfo()
}

// Serve serves the listener until Shutdown. It keeps serving after ctx is
// done, so the Server answers RPCs through the App's drain. It returns nil
// once Shutdown has stopped the server, including a Shutdown called before
// Serve.
func (s *Server) Serve(context.Context) error {
	s.mu.Lock()
	s.serving = true
	s.mu.Unlock()

	err := s.srv.Serve(s.ln)
	if err == nil || errors.Is(err, grpc.ErrServerStopped) {
		// Serve returns ErrServerStopped when Shutdown came first, and nil
		// when Shutdown stopped it.
		return nil
	}
	return fmt.Errorf("serving: %w", err)
}

// Shutdown stops the server gracefully, with GracefulStop, and ends every
// streaming RPC. Unary RPCs are not cancelled.
//
// First it closes every connection still in its handshake, and every one
// accepted after, since grpc-go sends no GOAWAY until every handshake has
// ended. Then GracefulStop stops accepting connections, sends every client
// a GOAWAY, and waits for the RPCs in flight. Once a connection has written
// its GOAWAY, whatever state the others are in, Shutdown cancels the
// context of the handler of every stream on it, and of every stream that
// starts after, and a stream whose handler then returns nil or a context
// error ends with codes.Unavailable. Its trailers follow the GOAWAY on its
// connection, so a client has read the GOAWAY when the stream ends, and a
// stream it opens again goes on a new connection.
//
// A client that has stopped receiving holds its connection open: its
// streams' trailers wait behind the responses it hasn't received, and a
// handler in Send waits for it too. Once no handler is running on a
// connection, but for those in Send, Shutdown gives its client half of the
// time left until ctx's deadline, and starts again each time it writes part
// of a response to it. Then it closes the connection, which ends its
// streams, and the client gets codes.Unavailable. A connection that can't
// write its GOAWAY for as long has its streams cancelled without it.
// Neither is an error. If ctx has no deadline, Shutdown waits for such a
// client until ctx is done.
//
// If ctx is done first, or is done already, it cancels the streams, and
// calls Stop, which closes every connection and cancels every RPC, waits
// for every handler to return, and returns an error that wraps ctx's
// error.
//
// A call after the first one has returned returns nil. A call made while
// the first is still running waits for it, and, if its own ctx is done
// first, calls Stop and returns an error that wraps ctx's error, as the
// first does.
func (s *Server) Shutdown(ctx context.Context) error {
	if !s.shutdown.CompareAndSwap(false, true) {
		return s.awaitShutdown(ctx)
	}
	defer close(s.stopped)
	// Before Serve, the *grpc.Server doesn't know the listener, so neither
	// GracefulStop nor Stop closes it.
	defer func() { _ = closeListener(s.ln) }()

	deadline, _ := ctx.Deadline()
	s.conns.shutdown(deadline)
	if ctx.Err() == nil {
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			s.srv.GracefulStop()
		}()
		select {
		case <-stopped:
			return nil
		case <-ctx.Done():
		}
		// Stop ends the GracefulStop still running, and waits for every
		// handler, so stopped is closed soon after.
		s.stop()
		<-stopped
	} else {
		s.stop()
	}
	return fmt.Errorf("shutting down: %w", ctx.Err())
}

// stop cancels every stream, then calls Stop.
func (s *Server) stop() {
	s.conns.stopStreams()
	s.srv.Stop()
}

// awaitShutdown waits for the first Shutdown to return. If ctx is done
// first, it calls Stop, which ends the graceful stop the first Shutdown is
// waiting on, and returns an error that wraps ctx's error once the first
// Shutdown has returned.
func (s *Server) awaitShutdown(ctx context.Context) error {
	select {
	case <-s.stopped:
		return nil
	default:
	}
	select {
	case <-s.stopped:
		return nil
	case <-ctx.Done():
	}
	s.stop()
	<-s.stopped
	return fmt.Errorf("shutting down: %w", ctx.Err())
}
