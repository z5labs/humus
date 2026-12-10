// Copyright (c) 2026 Z5Labs and Contributors
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

package grpcserver_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/z5labs/bedrock"
	"github.com/z5labs/bedrock/bedrocktest"
	otelcodes "go.opentelemetry.io/otel/codes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	testpb "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/grpc/status"

	"github.com/z5labs/humus"
	"github.com/z5labs/humus/grpc/grpcserver"
	"github.com/z5labs/humus/grpc/grpcserver/grpcservertest"
	"github.com/z5labs/humus/humustest"
	"github.com/z5labs/humus/telemetry"
)

// subscriber's StreamingOutputCall sends one response, then waits for its
// context, as a subscription does.
type subscriber struct {
	testpb.UnimplementedTestServiceServer
}

func (subscriber) StreamingOutputCall(_ *testpb.StreamingOutputCallRequest, stream grpc.ServerStreamingServer[testpb.StreamingOutputCallResponse]) error {
	if err := stream.Send(&testpb.StreamingOutputCallResponse{}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

func TestMain_shutdown_ends_a_stream_with_Unavailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := humustest.NewCA(t)
		h := humustest.NewHost(t)
		p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), subscriber{}))
		<-h.Listening("carts:9090")

		client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
		stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.NoError(t, err)

		<-p.Notified(syscall.SIGTERM)
		begin := time.Now()
		p.Signal(syscall.SIGTERM)
		_, err = stream.Recv()
		require.Equal(t, codes.Unavailable, status.Code(err), err)
		require.Equal(t, "server is shutting down", status.Convert(err).Message())
		require.Equal(t, 5*time.Second, time.Since(begin)) // the drain, then Shutdown ends the stream

		st := <-exit
		require.Zero(t, st.Code(), "cause: %v", st.Cause())
	})
}

// receive is the end user's client of a subscription: it receives from
// stream until the stream ends, and reports whether the client should
// subscribe again.
func receive(stream grpc.ServerStreamingClient[testpb.StreamingOutputCallResponse]) (bool, error) {
	for {
		_, err := stream.Recv()
		if status.Code(err) == codes.Unavailable {
			// The server is going away. Reconnect: the new stream lands on another pod.
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			return false, nil // the server ended the stream with OK
		}
		if err != nil {
			return false, err
		}
	}
}

// finite's StreamingOutputCall sends one response and returns nil, so its
// stream ends with OK before any shutdown.
type finite struct {
	testpb.UnimplementedTestServiceServer
}

func (finite) StreamingOutputCall(_ *testpb.StreamingOutputCallRequest, stream grpc.ServerStreamingServer[testpb.StreamingOutputCallResponse]) error {
	return stream.Send(&testpb.StreamingOutputCallResponse{})
}

func TestMain_a_client_reconnects_when_shutdown_ends_its_stream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := humustest.NewCA(t)
		h := humustest.NewHost(t)
		p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), subscriber{}))
		<-h.Listening("carts:9090")

		client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
		stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
		require.NoError(t, err)
		type result struct {
			reconnect bool
			err       error
		}
		got := make(chan result, 1)
		go func() {
			reconnect, err := receive(stream)
			got <- result{reconnect, err}
		}()

		<-p.Notified(syscall.SIGTERM)
		p.Signal(syscall.SIGTERM)
		r := <-got
		require.NoError(t, r.err)
		require.True(t, r.reconnect, "a stream ended by Shutdown tells the client to reconnect")

		st := <-exit
		require.Zero(t, st.Code(), "cause: %v", st.Cause())
	})

	t.Run("and does not reconnect when the stream ends with OK", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ca := humustest.NewCA(t)
			h := humustest.NewHost(t)
			p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), finite{}))
			<-h.Listening("carts:9090")

			client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
			stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
			require.NoError(t, err)
			reconnect, err := receive(stream)
			require.NoError(t, err)
			require.False(t, reconnect)

			<-p.Notified(syscall.SIGTERM)
			p.Signal(syscall.SIGTERM)
			st := <-exit
			require.Zero(t, st.Code(), "cause: %v", st.Cause())
		})
	})

	t.Run("and does not reconnect when the handler ends the stream with a status of its own at shutdown", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ca := humustest.NewCA(t)
			h := humustest.NewHost(t)
			ws := &waitingServer{
				entered: make(chan struct{}),
				end:     func(context.Context) error { return status.Error(codes.Aborted, "gone") },
			}
			p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), ws))
			<-h.Listening("carts:9090")

			client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
			stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
			require.NoError(t, err)
			<-ws.entered

			<-p.Notified(syscall.SIGTERM)
			p.Signal(syscall.SIGTERM)
			reconnect, err := receive(stream)
			require.False(t, reconnect)
			require.Equal(t, codes.Aborted, status.Code(err), err)

			st := <-exit
			require.Zero(t, st.Code(), "cause: %v", st.Cause())
		})
	})
}

// waitingServer's three streaming handlers, a server, a client and a
// bidirectional stream, close entered, wait for their context, and then
// return what end returns for it. None of them receives.
type waitingServer struct {
	testpb.UnimplementedTestServiceServer

	entered chan struct{}
	end     func(ctx context.Context) error
}

func (ws *waitingServer) wait(ctx context.Context) error {
	close(ws.entered)
	<-ctx.Done()
	return ws.end(ctx)
}

func (ws *waitingServer) StreamingOutputCall(_ *testpb.StreamingOutputCallRequest, stream grpc.ServerStreamingServer[testpb.StreamingOutputCallResponse]) error {
	return ws.wait(stream.Context())
}

func (ws *waitingServer) StreamingInputCall(stream grpc.ClientStreamingServer[testpb.StreamingInputCallRequest, testpb.StreamingInputCallResponse]) error {
	return ws.wait(stream.Context())
}

func (ws *waitingServer) FullDuplexCall(stream grpc.BidiStreamingServer[testpb.StreamingOutputCallRequest, testpb.StreamingOutputCallResponse]) error {
	return ws.wait(stream.Context())
}

// streamKind opens one kind of stream with client, and returns a function
// that waits for the stream's end and returns its status.
type streamKind struct {
	name string
	open func(t *testing.T, client testpb.TestServiceClient) (end func() error)
}

var streamKinds = []streamKind{
	{
		name: "a server stream",
		open: func(t *testing.T, client testpb.TestServiceClient) func() error {
			stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
			require.NoError(t, err)
			return func() error {
				_, err := stream.Recv()
				return err
			}
		},
	},
	{
		name: "a client stream",
		open: func(t *testing.T, client testpb.TestServiceClient) func() error {
			stream, err := client.StreamingInputCall(t.Context())
			require.NoError(t, err)
			require.NoError(t, stream.Send(&testpb.StreamingInputCallRequest{}))
			return func() error {
				_, err := stream.CloseAndRecv()
				return err
			}
		},
	},
	{
		name: "a bidirectional stream",
		open: func(t *testing.T, client testpb.TestServiceClient) func() error {
			stream, err := client.FullDuplexCall(t.Context())
			require.NoError(t, err)
			require.NoError(t, stream.Send(&testpb.StreamingOutputCallRequest{}))
			return func() error {
				_, err := stream.Recv()
				return err
			}
		},
	},
}

// streamEnd is how a stream ended by Shutdown ended, seen from its client.
type streamEnd struct {
	err   error
	after time.Duration // from SIGTERM
	exit  int
	cause error
}

// endStream runs an App on the gRPC defaults whose only Service serves a
// waitingServer, whose handlers return end(ctx) once their context is
// done. It opens a stream of kind, sends SIGTERM once the handler runs,
// and returns how the stream and the App ended.
func endStream(t *testing.T, kind streamKind, end func(ctx context.Context) error) streamEnd {
	t.Helper()
	ca := humustest.NewCA(t)
	h := humustest.NewHost(t)
	ws := &waitingServer{entered: make(chan struct{}), end: end}
	p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), ws))
	<-h.Listening("carts:9090")

	client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
	wait := kind.open(t, client)
	<-ws.entered

	<-p.Notified(syscall.SIGTERM)
	sigterm := time.Now()
	p.Signal(syscall.SIGTERM)
	err := wait()
	after := time.Since(sigterm)
	st := <-exit
	return streamEnd{err: err, after: after, exit: st.Code(), cause: st.Cause()}
}

func TestService_Shutdown_ends_every_kind_of_stream(t *testing.T) {
	endings := []struct {
		name string
		end  func(ctx context.Context) error
		want codes.Code
	}{
		{
			name: "with Unavailable when its handler returns its context's error",
			end:  func(ctx context.Context) error { return ctx.Err() },
			want: codes.Unavailable,
		},
		{
			name: "with Unavailable, not OK, when its handler returns nil",
			end:  func(context.Context) error { return nil },
			want: codes.Unavailable,
		},
		{
			name: "with Unavailable when its handler returns a status with Canceled",
			end:  func(context.Context) error { return status.Error(codes.Canceled, "cancelled") },
			want: codes.Unavailable,
		},
		{
			name: "with Unavailable when its handler returns its context's cause",
			end:  func(ctx context.Context) error { return context.Cause(ctx) },
			want: codes.Unavailable,
		},
		{
			name: "with the handler's own status when it returns Aborted",
			end:  func(context.Context) error { return status.Error(codes.Aborted, "aborted on purpose") },
			want: codes.Aborted,
		},
	}
	for _, kind := range streamKinds {
		t.Run(kind.name, func(t *testing.T) {
			for _, ending := range endings {
				t.Run(ending.name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						got := endStream(t, kind, ending.end)

						require.Equal(t, ending.want, status.Code(got.err), got.err)
						if ending.want == codes.Aborted {
							require.Equal(t, "aborted on purpose", status.Convert(got.err).Message())
						} else {
							require.Equal(t, "server is shutting down", status.Convert(got.err).Message())
						}
						require.Equal(t, 5*time.Second, got.after, "the drain, then Shutdown ends the stream")
						require.Zero(t, got.exit, "cause: %v", got.cause)
					})
				})
			}
		})
	}
}

// unaryAndStream answers UnaryCall as its testServer does, and
// StreamingOutputCall as a subscriber does.
type unaryAndStream struct {
	*testServer
}

func (unaryAndStream) StreamingOutputCall(req *testpb.StreamingOutputCallRequest, stream grpc.ServerStreamingServer[testpb.StreamingOutputCallResponse]) error {
	return subscriber{}.StreamingOutputCall(req, stream)
}

func TestService_Shutdown_does_not_cancel_a_unary_RPC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := humustest.NewCA(t)
		h := humustest.NewHost(t)
		ts := &testServer{entered: make(chan struct{}), release: make(chan struct{}), cancelled: make(chan time.Time, 1)}
		p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), unaryAndStream{ts}))
		<-h.Listening("carts:9090")

		client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
		got := call(t, client)
		<-ts.entered // the unary RPC is in flight
		stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.NoError(t, err)

		<-p.Notified(syscall.SIGTERM)
		sigterm := time.Now()
		p.Signal(syscall.SIGTERM)

		// Shutdown has started: it ended the stream.
		_, err = stream.Recv()
		require.Equal(t, codes.Unavailable, status.Code(err), err)
		require.Equal(t, 5*time.Second, time.Since(sigterm))

		time.Sleep(time.Second)
		synctest.Wait()
		require.Empty(t, ts.cancelled, "the unary RPC's context is done")
		close(ts.release)

		require.Equal(t, "done", <-got)
		st := <-exit
		require.Zero(t, st.Code(), "cause: %v", st.Cause())
		require.Equal(t, 6*time.Second, time.Since(sigterm), "Shutdown waited for the unary RPC")
	})
}

// receiver's FullDuplexCall receives until Recv fails, closing entered once
// its first message arrives, and sends the time Recv failed on returned.
type receiver struct {
	testpb.UnimplementedTestServiceServer

	entered  chan struct{}
	returned chan time.Time
}

func (r receiver) FullDuplexCall(stream grpc.BidiStreamingServer[testpb.StreamingOutputCallRequest, testpb.StreamingOutputCallResponse]) error {
	for first := true; ; first = false {
		if _, err := stream.Recv(); err != nil {
			r.returned <- time.Now()
			return err
		}
		if first {
			close(r.entered)
		}
	}
}

func TestService_a_handler_blocked_in_Recv_holds_Shutdown_until_the_grace_period(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := humustest.NewCA(t)
		h := humustest.NewHost(t)
		r := receiver{entered: make(chan struct{}), returned: make(chan time.Time, 1)}
		p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), r),
			humustest.WithEnv(map[string]string{"HUMUS_SHUTDOWN_GRACE_PERIOD": "2s"}),
		)
		<-h.Listening("carts:9090")

		client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
		stream, err := client.FullDuplexCall(t.Context())
		require.NoError(t, err)
		require.NoError(t, stream.Send(&testpb.StreamingOutputCallRequest{}))
		<-r.entered // the handler is blocked in its second Recv

		<-p.Notified(syscall.SIGTERM)
		sigterm := time.Now()
		p.Signal(syscall.SIGTERM)

		require.Equal(t, 7*time.Second, (<-r.returned).Sub(sigterm), "the drain's 5s, then the grace period's 2s")

		st := <-exit
		require.Equal(t, humus.ExitFailure, st.Code())
		gerr, ok := errors.AsType[*humus.GracePeriodError](st.Cause())
		require.True(t, ok, "cause = %v, want a *humus.GracePeriodError", st.Cause())
		require.Equal(t, 2*time.Second, gerr.GracePeriod)
	})
}

func TestService_a_stream_ended_by_Shutdown_records_an_Error_span(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := humustest.NewCA(t)
		h := humustest.NewHost(t)
		tel := humustest.NewTelemetry()
		p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), subscriber{}),
			humustest.WithApp(humus.WithTelemetry(tel.Builder())),
		)
		<-h.Listening("carts:9090")

		client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
		stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.NoError(t, err)

		<-p.Notified(syscall.SIGTERM)
		p.Signal(syscall.SIGTERM)
		_, err = stream.Recv()
		require.Equal(t, codes.Unavailable, status.Code(err), err)
		st := <-exit
		require.Zero(t, st.Code(), "cause: %v", st.Cause())

		spans := serverSpans(tel)
		require.Len(t, spans, 1)
		require.Equal(t, "grpc.testing.TestService/StreamingOutputCall", spans[0].Name())
		require.Equal(t, otelcodes.Error, spans[0].Status().Code)
		require.Equal(t, "UNAVAILABLE", attributes(spans[0])["rpc.status_code"].AsString())
	})
}

func TestService_the_end_users_stream_interceptors_see_the_context_Shutdown_cancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := humustest.NewCA(t)
		h := humustest.NewHost(t)
		entered := make(chan struct{})
		// waits never calls its handler: it waits for the context it is
		// given, as a handler would.
		waits := func(_ any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, _ grpc.StreamHandler) error {
			close(entered)
			<-ss.Context().Done()
			return ss.Context().Err()
		}
		p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), subscriber{}, grpc.ChainStreamInterceptor(waits)))
		<-h.Listening("carts:9090")

		client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
		stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
		require.NoError(t, err)
		<-entered

		<-p.Notified(syscall.SIGTERM)
		sigterm := time.Now()
		p.Signal(syscall.SIGTERM)
		_, err = stream.Recv()
		require.Equal(t, codes.Unavailable, status.Code(err), err)
		require.Equal(t, 5*time.Second, time.Since(sigterm), "the interceptor's context was cancelled when Shutdown started")

		st := <-exit
		require.Zero(t, st.Code(), "cause: %v", st.Cause())
	})
}

// sender is the sending half of a server stream and of a bidirectional
// stream.
type sender interface {
	Context() context.Context
	Send(*testpb.StreamingOutputCallResponse) error
}

// sendingServer's StreamingOutputCall runs send, and sends the time it
// returned on returned. Its FullDuplexCall runs duplex.
type sendingServer struct {
	testpb.UnimplementedTestServiceServer

	send     func(sender) error
	duplex   func(sender) error
	returned chan time.Time
}

func (s sendingServer) StreamingOutputCall(_ *testpb.StreamingOutputCallRequest, stream grpc.ServerStreamingServer[testpb.StreamingOutputCallResponse]) error {
	err := s.send(stream)
	s.returned <- time.Now()
	return err
}

func (s sendingServer) FullDuplexCall(stream grpc.BidiStreamingServer[testpb.StreamingOutputCallRequest, testpb.StreamingOutputCallResponse]) error {
	if s.duplex != nil {
		return s.duplex(stream)
	}
	err := s.send(stream)
	s.returned <- time.Now()
	return err
}

func sized(size int) *testpb.StreamingOutputCallResponse {
	return &testpb.StreamingOutputCallResponse{Payload: &testpb.Payload{Body: make([]byte, size)}}
}

// sendsThenWaits sends a response of each size, then waits for its context,
// as doc.go asks a handler to.
func sendsThenWaits(sizes ...int) func(sender) error {
	return func(stream sender) error {
		for _, size := range sizes {
			if err := stream.Send(sized(size)); err != nil {
				return err
			}
		}
		<-stream.Context().Done()
		return stream.Context().Err()
	}
}

// sendsUntilDone sends responses of 16 KiB until its context is done, and
// looks at its context before each one.
func sendsUntilDone(stream sender) error {
	for stream.Context().Err() == nil {
		if err := stream.Send(sized(16 << 10)); err != nil {
			return err
		}
	}
	return stream.Context().Err()
}

// sendsInAGoroutine sends as sendsUntilDone does, in a goroutine of its own,
// and returns as soon as its context is done, as doc.go tells a handler
// blocked in Recv to receive.
func sendsInAGoroutine(stream sender) error {
	sent := make(chan error, 1)
	go func() { sent <- sendsUntilDone(stream) }()
	select {
	case err := <-sent:
		return err
	case <-stream.Context().Done():
		return stream.Context().Err()
	}
}

// sendsInAGoroutineAndWaits sends as sendsInAGoroutine does, and waits for
// its goroutine before it returns, as an errgroup's Wait does.
func sendsInAGoroutineAndWaits(stream sender) error {
	sent := make(chan error, 1)
	go func() { sent <- sendsUntilDone(stream) }()
	<-stream.Context().Done()
	return <-sent
}

// received is a client's stream, of either kind.
type received interface {
	Recv() (*testpb.StreamingOutputCallResponse, error)
}

// end receives from stream until it ends, and returns its status.
func end(stream received) *status.Status {
	for {
		if _, err := stream.Recv(); err != nil {
			return status.Convert(err)
		}
	}
}

func TestService_Shutdown_ends_a_stream_whose_client_stopped_receiving(t *testing.T) {
	serverStream := func(t *testing.T, client testpb.TestServiceClient) received {
		stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
		require.NoError(t, err)
		return stream
	}
	bidiStream := func(t *testing.T, client testpb.TestServiceClient) received {
		stream, err := client.FullDuplexCall(t.Context())
		require.NoError(t, err)
		return stream
	}
	// The drain is 5s, and half of the grace period 7.5s.
	const atShutdown, afterHalf = 5 * time.Second, 12500 * time.Millisecond
	for _, tc := range []struct {
		name string
		open func(*testing.T, testpb.TestServiceClient) received
		send func(sender) error
		// returned and exited are when the handler returned, and the App
		// exited, from SIGTERM.
		returned, exited time.Duration
	}{
		{"when nothing is left to receive", serverStream, sendsThenWaits(1), atShutdown, atShutdown},
		{"when a 32 KiB response is left to receive", serverStream, sendsThenWaits(1, 32<<10), atShutdown, atShutdown},
		{"when a 256 KiB response is left to receive", serverStream, sendsThenWaits(1, 256<<10), atShutdown, afterHalf},
		{"when its handler is in Send", serverStream, sendsUntilDone, afterHalf, afterHalf},
		{"when its handler sends in a goroutine and returns at once", serverStream, sendsInAGoroutine, atShutdown, afterHalf},
		{"when its handler waits for a goroutine in Send", serverStream, sendsInAGoroutineAndWaits, afterHalf, afterHalf},
		{"when a 256 KiB response of a bidirectional stream is left to receive", bidiStream, sendsThenWaits(1, 256<<10), atShutdown, afterHalf},
		{"when the handler of a bidirectional stream is in Send", bidiStream, sendsUntilDone, afterHalf, afterHalf},
		{"when the handler of a bidirectional stream sends in a goroutine and returns at once", bidiStream, sendsInAGoroutine, atShutdown, afterHalf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ca := humustest.NewCA(t)
				h := humustest.NewHost(t)
				srv := sendingServer{send: tc.send, returned: make(chan time.Time, 1)}
				p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), srv))
				<-h.Listening("carts:9090")

				stream := tc.open(t, testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool())))
				_, err := stream.Recv()
				require.NoError(t, err)

				<-p.Notified(syscall.SIGTERM)
				sigterm := time.Now()
				p.Signal(syscall.SIGTERM)

				st := <-exit
				exited := time.Since(sigterm)
				require.Zero(t, st.Code(), "cause: %v", st.Cause())
				require.Equal(t, tc.exited, exited)
				require.Equal(t, tc.returned, (<-srv.returned).Sub(sigterm))
				got := end(stream)
				require.Equal(t, codes.Unavailable, got.Code(), got.Message())
			})
		})
	}
}

// A client that receives again before Shutdown has waited for it for half of
// the grace period.
func TestService_Shutdown_ends_a_stream_whose_client_receives_again(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := humustest.NewCA(t)
		h := humustest.NewHost(t)
		srv := sendingServer{send: sendsUntilDone, returned: make(chan time.Time, 1)}
		p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), srv))
		<-h.Listening("carts:9090")

		client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
		stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.NoError(t, err)

		<-p.Notified(syscall.SIGTERM)
		sigterm := time.Now()
		p.Signal(syscall.SIGTERM)
		time.Sleep(10 * time.Second) // the drain, and 5s of the grace period

		got := end(stream)
		require.Equal(t, codes.Unavailable, got.Code(), got.Message())
		require.Equal(t, "server is shutting down", got.Message())
		require.Equal(t, 10*time.Second, (<-srv.returned).Sub(sigterm))
		st := <-exit
		require.Zero(t, st.Code(), "cause: %v", st.Cause())
	})
}

// A client that is slow to receive, and takes longer than half of the grace
// period for what is left, has not stopped receiving.
func TestService_Shutdown_waits_for_a_client_that_is_slow_to_receive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 256 << 10
		ca := humustest.NewCA(t)
		h := humustest.NewHost(t)
		srv := sendingServer{send: sendsThenWaits(1, size, size, size, size, size), returned: make(chan time.Time, 1)}
		p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), srv))
		<-h.Listening("carts:9090")

		client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
		stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.NoError(t, err)

		<-p.Notified(syscall.SIGTERM)
		sigterm := time.Now()
		p.Signal(syscall.SIGTERM)
		time.Sleep(5 * time.Second) // the drain
		for i := range 5 {
			time.Sleep(2 * time.Second)
			resp, err := stream.Recv()
			require.NoError(t, err, "response %d", i)
			require.Len(t, resp.GetPayload().GetBody(), size)
		}
		got := end(stream)
		require.Equal(t, codes.Unavailable, got.Code(), got.Message())
		require.Equal(t, "server is shutting down", got.Message())
		require.Equal(t, 15*time.Second, time.Since(sigterm), "the drain, and 10s of the grace period")
		st := <-exit
		require.Zero(t, st.Code(), "cause: %v", st.Cause())
	})
}

// unaryAndSending answers UnaryCall as its testServer does, and streams as
// its sendingServer does.
type unaryAndSending struct {
	sendingServer

	unary *testServer
}

func (s unaryAndSending) UnaryCall(ctx context.Context, req *testpb.SimpleRequest) (*testpb.SimpleResponse, error) {
	return s.unary.UnaryCall(ctx, req)
}

func TestService_Shutdown_does_not_cancel_a_unary_RPC_beside_a_stream_whose_client_stopped_receiving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := humustest.NewCA(t)
		h := humustest.NewHost(t)
		ts := &testServer{entered: make(chan struct{}), release: make(chan struct{}), cancelled: make(chan time.Time, 1)}
		srv := unaryAndSending{sendingServer: sendingServer{send: sendsUntilDone, returned: make(chan time.Time, 1)}, unary: ts}
		p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), srv))
		<-h.Listening("carts:9090")

		// Both are on one connection.
		client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()))
		stream, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
		require.NoError(t, err)
		_, err = stream.Recv()
		require.NoError(t, err)
		answered := call(t, client)
		<-ts.entered

		<-p.Notified(syscall.SIGTERM)
		sigterm := time.Now()
		p.Signal(syscall.SIGTERM)
		time.Sleep(16 * time.Second) // the drain, and 11s of the grace period
		synctest.Wait()
		require.Empty(t, ts.cancelled, "the unary RPC's context is done")
		close(ts.release)
		require.Equal(t, "done", <-answered)

		st := <-exit
		require.Zero(t, st.Code(), "cause: %v", st.Cause())
		require.Equal(t, 18*time.Second, time.Since(sigterm), "then half of the 4s that were left")
		require.Equal(t, codes.Unavailable, end(stream).Code())
	})
}

// freezer is a client's connection that stops reading once frozen, as that
// of a suspended process or a client behind a dead network does. Nothing
// closes it: the server sees a connection whose peer takes no more bytes.
type freezer struct {
	net.Conn

	frozen atomic.Bool
	once   sync.Once
	closed chan struct{}
}

func (c *freezer) Read(b []byte) (int, error) {
	if c.frozen.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Read(b)
}

func (c *freezer) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// frozenClient returns the options of a client whose connection, dialed
// with dial, is sent on the channel. Its stream and connection windows are
// window, so the server can have that much in flight to it.
func frozenClient(window int32, dial func(context.Context, string) (net.Conn, error)) (<-chan *freezer, []grpc.DialOption) {
	conns := make(chan *freezer, 1)
	return conns, []grpc.DialOption{
		grpc.WithInitialWindowSize(window),
		grpc.WithInitialConnWindowSize(window),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			nc, err := dial(ctx, addr)
			if err != nil {
				return nil, err
			}
			c := &freezer{Conn: nc, closed: make(chan struct{})}
			conns <- c
			return c, nil
		}),
	}
}

// waitsThenSends sends one response, waits for frozen, and sends as
// sendsUntilDone does, counting each response in sent.
func waitsThenSends(frozen <-chan struct{}, sent *atomic.Int64) func(sender) error {
	return func(stream sender) error {
		if err := stream.Send(sized(1)); err != nil {
			return err
		}
		<-frozen
		for stream.Context().Err() == nil {
			if err := stream.Send(sized(16 << 10)); err != nil {
				return err
			}
			sent.Add(1)
		}
		return stream.Context().Err()
	}
}

// neighbour is how the App, and the stream of a client that is receiving,
// ended while another client's connection was frozen.
type neighbour struct {
	status *status.Status
	after  time.Duration // from SIGTERM, for the stream
	exit   bedrock.ExitStatus
	exited time.Duration // from SIGTERM, for the App
}

// besideAFrozenConnection opens a stream with frozen, whose connection is
// the one conns gives, freezes it, and has its handler send until full
// returns. It then opens a stream with receiving, on a connection of its
// own, and sends SIGTERM.
func besideAFrozenConnection(t *testing.T, p *bedrocktest.Process, exit <-chan bedrock.ExitStatus, frozen, receiving *grpc.ClientConn, conns <-chan *freezer, freeze chan<- struct{}, full func()) neighbour {
	t.Helper()
	stalled, err := testpb.NewTestServiceClient(frozen).StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
	require.NoError(t, err)
	_, err = stalled.Recv()
	require.NoError(t, err)
	(<-conns).frozen.Store(true)
	close(freeze)
	full()

	stream, err := testpb.NewTestServiceClient(receiving).FullDuplexCall(t.Context())
	require.NoError(t, err)
	_, err = stream.Recv()
	require.NoError(t, err)

	<-p.Notified(syscall.SIGTERM)
	sigterm := time.Now()
	p.Signal(syscall.SIGTERM)
	var got neighbour
	got.status = end(stream)
	got.after = time.Since(sigterm)
	got.exit = <-exit
	got.exited = time.Since(sigterm)
	return got
}

// frozenSockets are the windows of a client whose connection is frozen. The
// in-memory connection buffers 256 KiB, as a socket does.
var frozenSockets = []struct {
	name   string
	window int32
}{
	{"with room in its socket", 64 << 10},
	{"with its socket full", 1 << 20},
}

// besideAFrozenConnectionInMemory runs besideAFrozenConnection on a
// humustest Host, on the gRPC defaults.
func besideAFrozenConnectionInMemory(t *testing.T, window int32) neighbour {
	t.Helper()
	ca := humustest.NewCA(t)
	h := humustest.NewHost(t)
	freeze := make(chan struct{})
	var sent atomic.Int64
	srv := sendingServer{send: waitsThenSends(freeze, &sent), duplex: sendsThenWaits(1), returned: make(chan time.Time, 1)}
	p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), srv))
	<-h.Listening("carts:9090")

	conns, opts := frozenClient(window, func(ctx context.Context, addr string) (net.Conn, error) {
		return h.DialTCP(ctx, "tcp", addr)
	})
	return besideAFrozenConnection(t, p, exit,
		grpcservertest.NewClient(t, h, "carts:9090", ca.Pool(), opts...),
		grpcservertest.NewClient(t, h, "carts:9090", ca.Pool()),
		conns, freeze, synctest.Wait)
}

func TestService_Shutdown_ends_a_receiving_clients_stream_beside_a_frozen_connection(t *testing.T) {
	for _, tc := range frozenSockets {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				got := besideAFrozenConnectionInMemory(t, tc.window)
				require.Equal(t, codes.Unavailable, got.status.Code())
				require.Equal(t, "server is shutting down", got.status.Message())
				require.Equal(t, 5*time.Second, got.after, "the drain, then Shutdown ends the stream")
			})
		})
	}
}

func TestService_Shutdown_ends_the_stream_of_a_frozen_connection(t *testing.T) {
	for _, tc := range frozenSockets {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				got := besideAFrozenConnectionInMemory(t, tc.window)
				require.Zero(t, got.exit.Code(), "cause: %v", got.exit.Cause())
				require.Equal(t, 12500*time.Millisecond, got.exited, "the drain, and half of the grace period")
			})
		})
	}
}

// A connection whose socket is full can't write its GOAWAY, and a handler on
// it that waits for its context is cancelled all the same.
func TestService_Shutdown_ends_a_stream_that_waits_on_a_frozen_connection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca := humustest.NewCA(t)
		h := humustest.NewHost(t)
		freeze := make(chan struct{})
		var sent atomic.Int64
		waited := make(chan time.Time, 1)
		srv := sendingServer{
			send: waitsThenSends(freeze, &sent),
			duplex: func(stream sender) error {
				err := sendsThenWaits(1)(stream)
				waited <- time.Now()
				return err
			},
			returned: make(chan time.Time, 1),
		}
		p, exit := grpcservertest.Start(t, h.Host(), serves(settingsFor(t, ca, ":9090"), srv))
		<-h.Listening("carts:9090")

		conns, opts := frozenClient(1<<20, func(ctx context.Context, addr string) (net.Conn, error) {
			return h.DialTCP(ctx, "tcp", addr)
		})
		client := testpb.NewTestServiceClient(grpcservertest.NewClient(t, h, "carts:9090", ca.Pool(), opts...))
		waiting, err := client.FullDuplexCall(t.Context())
		require.NoError(t, err)
		_, err = waiting.Recv()
		require.NoError(t, err)
		sending, err := client.StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
		require.NoError(t, err)
		_, err = sending.Recv()
		require.NoError(t, err)
		(<-conns).frozen.Store(true)
		close(freeze)
		synctest.Wait() // the socket is full

		<-p.Notified(syscall.SIGTERM)
		sigterm := time.Now()
		p.Signal(syscall.SIGTERM)
		st := <-exit
		require.Zero(t, st.Code(), "cause: %v", st.Cause())
		require.Equal(t, 12500*time.Millisecond, (<-waited).Sub(sigterm), "the drain, and half of the grace period")
		require.Equal(t, 16250*time.Millisecond, time.Since(sigterm), "then half of what was left")
	})
}

// The tests over loopback TCP have no drain, and a grace period of 3s.
func startOverTCP(t *testing.T, ca *humustest.CA, srv testpb.TestServiceServer) (*bedrocktest.Process, <-chan bedrock.ExitStatus, func(...grpc.DialOption) *grpc.ClientConn) {
	t.Helper()
	settings := settingsFor(t, ca, "127.0.0.1:0")
	addr := make(chan string, 1)
	p, exit := humustest.Start(t, humus.OSHost(), func(ctx context.Context, s *humus.Setup, h humus.Host) ([]humus.Service, error) {
		svc, err := grpcserver.NewService(ctx, s, h, settings)
		if err != nil {
			return nil, err
		}
		testpb.RegisterTestServiceServer(svc, srv)
		addr <- svc.Addr().String()
		return []humus.Service{svc}, nil
	}, humustest.WithApp(humus.WithTelemetry(telemetry.NoopBuilder), humus.WithShutdownGracePeriod(3*time.Second)))
	target := "passthrough:///" + <-addr
	return p, exit, func(opts ...grpc.DialOption) *grpc.ClientConn {
		tc := credentials.NewTLS(&tls.Config{RootCAs: ca.Pool(), ServerName: "carts"})
		conn, err := grpc.NewClient(target, append([]grpc.DialOption{grpc.WithTransportCredentials(tc)}, opts...)...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
}

func TestService_over_TCP_Shutdown_ends_a_stream_whose_client_stopped_receiving(t *testing.T) {
	for _, tc := range []struct {
		name string
		send func(sender) error
	}{
		{"when nothing is left to receive", sendsThenWaits(1)},
		{"when a 256 KiB response is left to receive", sendsThenWaits(1, 256<<10)},
		{"when its handler is in Send", sendsUntilDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca := humustest.NewCA(t)
			srv := sendingServer{send: tc.send, returned: make(chan time.Time, 1)}
			p, exit, dial := startOverTCP(t, ca, srv)
			stream, err := testpb.NewTestServiceClient(dial()).StreamingOutputCall(t.Context(), &testpb.StreamingOutputCallRequest{})
			require.NoError(t, err)
			_, err = stream.Recv()
			require.NoError(t, err)
			time.Sleep(200 * time.Millisecond) // the handler sends all it can

			<-p.Notified(syscall.SIGTERM)
			sigterm := time.Now()
			p.Signal(syscall.SIGTERM)
			st := <-exit
			require.Zero(t, st.Code(), "%v after SIGTERM, cause: %v", time.Since(sigterm), st.Cause())
			got := end(stream)
			require.Equal(t, codes.Unavailable, got.Code(), got.Message())
		})
	}
}

func TestService_over_TCP_Shutdown_ends_a_receiving_clients_stream_beside_a_frozen_connection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		window int32
	}{
		{"with room in its socket", 64 << 10},
		{"with its socket full", 256 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca := humustest.NewCA(t)
			freeze := make(chan struct{})
			var sent atomic.Int64
			srv := sendingServer{send: waitsThenSends(freeze, &sent), duplex: sendsThenWaits(1), returned: make(chan time.Time, 1)}
			p, exit, dial := startOverTCP(t, ca, srv)
			conns, opts := frozenClient(tc.window, func(ctx context.Context, addr string) (net.Conn, error) {
				return new(net.Dialer).DialContext(ctx, "tcp", addr)
			})
			// full returns once the frozen client's handler has sent nothing
			// for half a second.
			full := func() {
				for last := int64(-1); last != sent.Load(); {
					last = sent.Load()
					time.Sleep(500 * time.Millisecond)
				}
			}
			got := besideAFrozenConnection(t, p, exit, dial(opts...), dial(), conns, freeze, full)
			require.Equal(t, codes.Unavailable, got.status.Code())
			require.Equal(t, "server is shutting down", got.status.Message())
			require.Less(t, got.after, time.Second, "Shutdown ends the stream when it starts")
			require.Zero(t, got.exit.Code(), "cause: %v", got.exit.Cause())
		})
	}
}
