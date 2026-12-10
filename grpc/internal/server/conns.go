// Copyright (c) 2026 Z5Labs and Contributors
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

package server

import (
	"maps"
	"net"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/credentials"
)

// conns tracks every connection a Server's listener accepts, from Accept
// until it closes. Shutdown ends each connection on its own, so that one
// whose client has stopped receiving holds up no other.
type conns struct {
	mu sync.Mutex
	// closing is set by shutdown: a connection accepted after it is closed
	// at once.
	closing bool
	open    map[*conn]struct{}
}

func newConns() *conns {
	return &conns{open: map[*conn]struct{}{}}
}

// add tracks nc, a connection the listener just accepted, as in its
// handshake. After shutdown, it closes nc instead, so that grpc-go's
// handshake of it fails at once.
func (cs *conns) add(nc net.Conn) *conn {
	c := &conn{Conn: nc, conns: cs, streams: newStreams()}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.closing {
		_ = nc.Close()
		return c
	}
	cs.open[c] = struct{}{}
	return c
}

// remove stops tracking c, which has closed.
func (cs *conns) remove(c *conn) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	delete(cs.open, c)
}

// all returns every open connection.
func (cs *conns) all() []*conn {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return slices.Collect(maps.Keys(cs.open))
}

// shutdown closes every connection still in its handshake, and every one
// accepted after it, and shuts every other one down, as conn.shutdown
// describes, by deadline. A zero deadline is none.
//
// grpc-go's GracefulStop sends no GOAWAY, and its Stop doesn't return,
// until every connection the server has accepted has finished its
// handshake, which may take up to its 120s ConnectionTimeout. A connection
// in its handshake has no RPC on it, and its client dials again.
func (cs *conns) shutdown(deadline time.Time) {
	cs.mu.Lock()
	cs.closing = true
	cs.mu.Unlock()
	for _, c := range cs.all() {
		c.shutdown(deadline)
	}
}

// stopStreams cancels the streams of every connection, whether or not it
// has written its GOAWAY.
func (cs *conns) stopStreams() {
	for _, c := range cs.all() {
		c.streams.stop()
	}
}

// conn is a connection the listener accepted. grpc-go sets a deadline on it
// for its handshake, TLS's and then HTTP/2's, and clears the deadline once
// the handshake is over, so a SetDeadline with the zero time ends it.
type conn struct {
	net.Conn
	conns *conns
	// streams ends the streams on the connection.
	streams *streams

	// mu guards what follows, and the state of each rpc on the connection.
	mu         sync.Mutex
	handshaken bool
	goneAway   bool // it has written a GOAWAY
	closed     bool
	// closing and deadline are set by shutdown.
	closing  bool
	deadline time.Time
	// busy counts the RPCs that have work left to do here, rather than
	// only a client to wait for.
	busy int
	// timer calls expire, with the value of timers when it was set.
	timer  *time.Timer
	timers int
}

// shutdown closes c if it is still in its handshake. If not, GracefulStop
// closes it, once its client has received everything, and shutdown sees to
// it that the client can't hold that up until deadline:
//
//   - It cancels c's streams once c has written its GOAWAY, so each
//     stream's trailers follow the GOAWAY to the client.
//   - It closes c when only its client is left to wait for: no handler is
//     running on c, but for the ones waiting in SendMsg, and c has written
//     no response for half of the time that was left until deadline. The
//     client has then stopped receiving. Its flow-control window, or its
//     socket, holds back what is queued for it, the status of each stream
//     included, and grpc-go has no way to end one stream past that.
//   - It cancels c's streams without the GOAWAY when c can't write it for
//     as long. By then the GOAWAY is queued in grpc-go, ahead of any
//     trailers.
//
// With no deadline, it waits for the client for as long as it takes.
func (c *conn) shutdown(deadline time.Time) {
	c.mu.Lock()
	handshaken := c.handshaken
	if handshaken {
		c.closing = true
		c.deadline = deadline
		if c.goneAway {
			c.streams.stop()
		}
		c.wait()
	}
	c.mu.Unlock()
	if !handshaken {
		_ = c.Close()
	}
}

// wait starts the wait for c's client again, if that is all c is waiting
// for, or for its GOAWAY, and ends it if not. c.mu is held.
func (c *conn) wait() {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	// A timer that has fired already, and is waiting for c.mu, is stale.
	c.timers++
	if !c.closing || c.closed || c.deadline.IsZero() {
		return
	}
	if c.busy > 0 && c.streams.stopped() {
		return
	}
	n := c.timers
	c.timer = time.AfterFunc(time.Until(c.deadline)/2, func() { c.expire(n) })
}

// expire ends the wait that timer n was set for. It cancels c's streams,
// and closes c unless a handler is still running on it.
func (c *conn) expire(n int) {
	c.mu.Lock()
	if n != c.timers {
		c.mu.Unlock()
		return
	}
	c.streams.stop()
	busy := c.busy > 0
	c.mu.Unlock()
	if !busy {
		// This closes the connection under TLS. Closing TLS's would first
		// try to write an alert to a client that takes no more bytes.
		_ = c.Close()
	}
}

// wrote records that a GOAWAY, or part of a response, was written to c.
func (c *conn) wrote(goAway, data bool) {
	if !goAway && !data {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// grpc-go writes a second GOAWAY 5s after the first to a client that
	// doesn't answer its ping, which is no reason to wait for it longer.
	first := goAway && !c.goneAway
	if first {
		c.goneAway = true
		if c.closing {
			c.streams.stop()
		}
	}
	if first || data {
		c.wait()
	}
}

func (c *conn) SetDeadline(t time.Time) error {
	err := c.Conn.SetDeadline(t)
	if t.IsZero() {
		c.mu.Lock()
		c.handshaken = true
		c.mu.Unlock()
	}
	return err
}

func (c *conn) Close() error {
	err := c.Conn.Close()
	c.mu.Lock()
	c.closed = true
	c.wait()
	c.mu.Unlock()
	c.conns.remove(c)
	return err
}

// listener is a net.Listener whose connections its conns track.
type listener struct {
	net.Listener
	conns *conns
}

func (l *listener) Accept() (net.Conn, error) {
	nc, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return l.conns.add(nc), nil
}

// creds are the transport credentials a Server serves with. The connection
// their ServerHandshake returns, on which grpc-go's transport reads and
// writes HTTP/2 frames, watches the frames written to it. The AuthInfo it
// returns carries the conn to rpcStats, which takes it out again.
type creds struct {
	credentials.TransportCredentials
}

func (cr creds) ServerHandshake(rawConn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	nc, info, err := cr.TransportCredentials.ServerHandshake(rawConn)
	if err != nil {
		return nc, info, err
	}
	raw, ok := rawConn.(*conn)
	if !ok {
		return nc, info, nil
	}
	return &framesConn{Conn: nc, raw: raw}, connInfo{AuthInfo: info, conn: raw}, nil
}

func (cr creds) Clone() credentials.TransportCredentials {
	return creds{TransportCredentials: cr.TransportCredentials.Clone()}
}

// framesConn is the connection grpc-go's transport writes HTTP/2 frames
// to: the TLS connection over raw, or raw itself in plain text. Closing it
// closes raw. It tells raw of each GOAWAY, once its header is written:
// every frame written after, such as a stream's trailers, follows the
// GOAWAY to the client. It also tells raw of each write that holds part of
// a response.
type framesConn struct {
	net.Conn
	raw *conn

	// frames is not guarded: grpc-go's transport writes one frame after
	// another, from one goroutine at a time, as any concurrent writes would
	// interleave the frames.
	frames frames
}

func (c *framesConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.raw.wrote(c.frames.write(b[:n]))
	return n, err
}

const (
	// frameHeaderLen is the length of an HTTP/2 frame's header: a 24-bit
	// payload length, a type, flags, and a stream identifier (RFC 9113,
	// section 4.1).
	frameHeaderLen = 9
	// dataType is the type of a DATA frame (RFC 9113, section 6.1), which
	// carries the messages of an RPC.
	dataType = 0x0
	// goAwayType is the type of a GOAWAY frame (RFC 9113, section 6.8).
	goAwayType = 0x7
)

// frames follows the HTTP/2 frames written to a connection, from its
// first byte: a server's first frame is its SETTINGS, with no preface
// before it.
type frames struct {
	header [frameHeaderLen]byte
	n      int // the bytes of header written so far
	skip   int // the bytes of the current frame's payload still to be written
}

// write follows b, the next bytes written, and reports whether they end the
// header of a GOAWAY frame, and whether they hold any of the payload of a
// DATA frame.
func (f *frames) write(b []byte) (goAway, data bool) {
	for len(b) > 0 {
		if f.skip > 0 {
			k := min(len(b), f.skip)
			b = b[k:]
			f.skip -= k
			data = data || f.header[3] == dataType
			continue
		}
		k := copy(f.header[f.n:], b)
		b = b[k:]
		f.n += k
		if f.n < frameHeaderLen {
			break
		}
		f.n = 0
		goAway = goAway || f.header[3] == goAwayType
		f.skip = int(f.header[0])<<16 | int(f.header[1])<<8 | int(f.header[2])
	}
	return goAway, data
}
