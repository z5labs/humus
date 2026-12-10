// Copyright (c) 2026 Z5Labs and Contributors
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

package server

import (
	"context"

	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/stats"
)

// connInfo is the AuthInfo of a connection, with its conn. It is the one
// thing grpc-go passes from a connection's handshake to the contexts of its
// RPCs. rpcStats takes the conn out of it, so no one else sees it.
type connInfo struct {
	credentials.AuthInfo
	conn *conn
}

// GetSecurityValue implements credentials.ChannelzSecurityInfo, for
// channelz, which reads the AuthInfo before rpcStats does.
func (ci connInfo) GetSecurityValue() credentials.ChannelzSecurityValue {
	if info, ok := ci.AuthInfo.(credentials.ChannelzSecurityInfo); ok {
		return info.GetSecurityValue()
	}
	return nil
}

// rpc is an RPC, unary or streaming, on a conn. conn.mu guards its state.
type rpc struct {
	conn *conn
	// running is set while grpc-go runs the RPC: it receives the request
	// of a unary RPC, runs the handler, and queues the status.
	running bool
	// sending is set while a SendMsg of a stream's is running. A handler
	// may return before its SendMsg does.
	sending bool
}

// busy reports whether the RPC has work left to do here, rather than only a
// client to wait for. An RPC in SendMsg waits for its client to receive: a
// handler that isn't in SendMsg itself may be waiting for the goroutine
// that is, and its status is queued behind what that goroutine sent.
func (r *rpc) busy() bool {
	return r.running && !r.sending
}

// update changes r's state with f, and has its conn wait for its client, or
// stop waiting, if that changes whether r is busy.
func (r *rpc) update(f func()) {
	r.conn.mu.Lock()
	defer r.conn.mu.Unlock()
	was := r.busy()
	f()
	switch is := r.busy(); {
	case is && !was:
		r.conn.busy++
	case was && !is:
		r.conn.busy--
	default:
		return
	}
	r.conn.wait()
}

// send runs sendMsg, a SendMsg of r's.
func (r *rpc) send(sendMsg func() error) error {
	r.update(func() { r.sending = true })
	defer r.update(func() { r.sending = false })
	return sendMsg()
}

type (
	connKey struct{}
	rpcKey  struct{}
)

// rpcFrom returns the rpc in ctx, the context of an RPC.
func rpcFrom(ctx context.Context) *rpc {
	r, _ := ctx.Value(rpcKey{}).(*rpc)
	return r
}

// rpcStats is the stats.Handler that puts an rpc in the context of every
// RPC, and records when it runs. It is a Server's first stats handler, so
// every other one sees the connection's own AuthInfo.
type rpcStats struct{}

func (rpcStats) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return ctx
	}
	info, ok := p.AuthInfo.(connInfo)
	if !ok {
		return ctx
	}
	ctx = peer.NewContext(ctx, &peer.Peer{Addr: p.Addr, LocalAddr: p.LocalAddr, AuthInfo: info.AuthInfo})
	return context.WithValue(ctx, connKey{}, info.conn)
}

func (rpcStats) HandleConn(context.Context, stats.ConnStats) {}

func (rpcStats) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	c, ok := ctx.Value(connKey{}).(*conn)
	if !ok {
		return ctx
	}
	return context.WithValue(ctx, rpcKey{}, &rpc{conn: c})
}

func (rpcStats) HandleRPC(ctx context.Context, s stats.RPCStats) {
	r := rpcFrom(ctx)
	if r == nil {
		return
	}
	switch s.(type) {
	case *stats.Begin:
		r.update(func() { r.running = true })
	case *stats.End:
		r.update(func() { r.running = false })
	}
}
