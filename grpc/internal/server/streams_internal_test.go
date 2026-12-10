// Copyright (c) 2026 Z5Labs and Contributors
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

package server

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newRPC returns the context of an RPC on a connection of its own, derived
// from ctx, and the connection's streams.
func newRPC(ctx context.Context) (context.Context, *streams) {
	c := newConns().add(&recorder{})
	return context.WithValue(ctx, rpcKey{}, &rpc{conn: c}), c.streams
}

// fakeStream is a grpc.ServerStream with only a context. Its RecvMsg and
// SendMsg block until release is closed, as they do for a client that sends
// nothing, and for one that receives nothing.
type fakeStream struct {
	grpc.ServerStream

	ctx     context.Context
	release chan struct{}
}

func (fs *fakeStream) Context() context.Context { return fs.ctx }

func (fs *fakeStream) RecvMsg(any) error {
	<-fs.release
	return errors.New("released")
}

func (fs *fakeStream) SendMsg(any) error {
	<-fs.release
	return errors.New("released")
}

var streamInfo = &grpc.StreamServerInfo{FullMethod: "/grpc.testing.TestService/FullDuplexCall", IsClientStream: true, IsServerStream: true}

func TestEndStreams_a_stream_that_starts_during_Shutdown(t *testing.T) {
	// Shutdown is running, waiting in GracefulStop for an RPC, when the
	// stream starts.
	ctx, st := newRPC(t.Context())
	st.stop()

	var handlerErr error
	err := endStreams(nil, &fakeStream{ctx: ctx}, streamInfo, func(_ any, ss grpc.ServerStream) error {
		// Synchronously, before the handler does anything.
		handlerErr = ss.Context().Err()
		return ss.Context().Err()
	})
	require.ErrorIs(t, handlerErr, context.Canceled, "the handler's context is cancelled already")
	require.Equal(t, codes.Unavailable, status.Code(err), err)
	require.Equal(t, "server is shutting down", status.Convert(err).Message())
}

func TestEndStreams(t *testing.T) {
	t.Run("leaves a stream alone before Shutdown", func(t *testing.T) {
		ctx, _ := newRPC(t.Context())
		err := endStreams(nil, &fakeStream{ctx: ctx}, streamInfo, func(_ any, ss grpc.ServerStream) error {
			require.NoError(t, ss.Context().Err())
			return nil
		})
		require.NoError(t, err)

		err = endStreams(nil, &fakeStream{ctx: ctx}, streamInfo, func(any, grpc.ServerStream) error {
			return status.Error(codes.Canceled, "cancelled by the handler")
		})
		require.Equal(t, codes.Canceled, status.Code(err), "only a stream Shutdown cancelled becomes Unavailable")
	})

	t.Run("leaves a stream its client cancelled first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancelRPC := context.WithCancel(t.Context())
			ctx, st := newRPC(ctx)
			err := endStreams(nil, &fakeStream{ctx: ctx}, streamInfo, func(_ any, ss grpc.ServerStream) error {
				cancelRPC()
				st.stop()
				synctest.Wait()
				return ss.Context().Err()
			})
			require.ErrorIs(t, err, context.Canceled, "the client cancelled the stream, not Shutdown")
		})
	})

	t.Run("cancels a stream in flight when stopped, derived from the RPC's context", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			type key struct{}
			ctx, st := newRPC(context.WithValue(t.Context(), key{}, "the RPC's"))
			done := make(chan error, 1)
			go func() {
				done <- endStreams(nil, &fakeStream{ctx: ctx}, streamInfo, func(_ any, ss grpc.ServerStream) error {
					assert.Equal(t, "the RPC's", ss.Context().Value(key{}))
					<-ss.Context().Done()
					return ss.Context().Err()
				})
			}()
			synctest.Wait()
			require.Empty(t, done, "the stream ended before stop")

			st.stop()
			err := <-done
			require.Equal(t, codes.Unavailable, status.Code(err), err)
		})
	})

	t.Run("does not make RecvMsg return", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, st := newRPC(t.Context())
			fs := &fakeStream{ctx: ctx, release: make(chan struct{})}
			received := make(chan error, 1)
			done := make(chan error, 1)
			go func() {
				done <- endStreams(nil, fs, streamInfo, func(_ any, ss grpc.ServerStream) error {
					received <- ss.RecvMsg(nil)
					return nil
				})
			}()
			synctest.Wait()

			st.stop()
			synctest.Wait()
			require.Empty(t, received, "RecvMsg returned when the stream's context was cancelled")

			close(fs.release)
			require.EqualError(t, <-received, "released")
			require.Equal(t, codes.Unavailable, status.Code(<-done))
		})
	})

	t.Run("tells the RPC of a SendMsg that is running", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, _ := newRPC(t.Context())
			r := rpcFrom(ctx)
			r.update(func() { r.running = true })
			busy := func() int {
				r.conn.mu.Lock()
				defer r.conn.mu.Unlock()
				return r.conn.busy
			}
			fs := &fakeStream{ctx: ctx, release: make(chan struct{})}
			finish := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- endStreams(nil, fs, streamInfo, func(_ any, ss grpc.ServerStream) error {
					err := ss.SendMsg(nil)
					<-finish
					return err
				})
			}()
			synctest.Wait()
			require.Zero(t, busy(), "the handler is in SendMsg")
			close(fs.release)
			synctest.Wait()
			require.Equal(t, 1, busy(), "SendMsg has returned")
			close(finish)
			require.EqualError(t, <-done, "released")
		})
	})

	t.Run("refuses a stream on a connection that isn't tracked", func(t *testing.T) {
		err := endStreams(nil, &fakeStream{ctx: t.Context()}, streamInfo, func(any, grpc.ServerStream) error {
			t.Error("the handler ran")
			return nil
		})
		require.Equal(t, codes.Internal, status.Code(err), err)
	})
}
