// Copyright (c) 2026 Z5Labs and Contributors
//
// This software is released under the MIT License.
// https://opensource.org/licenses/MIT

package server

import (
	"bytes"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// frame returns an HTTP/2 frame of type typ with payload, on stream 0.
func frame(typ byte, payload []byte) []byte {
	n := len(payload)
	b := []byte{byte(n >> 16), byte(n >> 8), byte(n), typ, 0, 0, 0, 0, 0}
	return append(b, payload...)
}

var (
	settingsFrame = frame(0x4, make([]byte, 6))
	goAwayFrame   = frame(goAwayType, make([]byte, 8))
)

// split returns b in writes of n bytes, and the rest.
func split(b []byte, n int) [][]byte {
	var writes [][]byte
	for len(b) > n {
		writes = append(writes, b[:n])
		b = b[n:]
	}
	return append(writes, b)
}

func TestFrames_write(t *testing.T) {
	long := split(frame(0x0, bytes.Repeat(goAwayFrame, 10_000)), 16<<10)
	testCases := []struct {
		name   string
		writes [][]byte
		// at is the write that holds the end of the GOAWAY's header.
		at int
	}{
		{name: "a GOAWAY after the SETTINGS, in one write", writes: [][]byte{append(bytes.Clone(settingsFrame), goAwayFrame...)}, at: 0},
		{name: "a GOAWAY after the SETTINGS, in writes of their own", writes: [][]byte{settingsFrame, goAwayFrame}, at: 1},
		{name: "a GOAWAY's header split across writes", writes: [][]byte{settingsFrame, goAwayFrame[:4], goAwayFrame[4:]}, at: 2},
		{name: "every frame written a byte at a time", writes: split(append(bytes.Clone(settingsFrame), goAwayFrame...), 1), at: len(settingsFrame) + frameHeaderLen - 1},
		{name: "a DATA frame whose payload holds a GOAWAY", writes: [][]byte{frame(0x0, goAwayFrame), goAwayFrame}, at: 1},
		{name: "a DATA frame longer than 65535 bytes, split across writes", writes: append(long, goAwayFrame), at: len(long)},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var f frames
			at := -1
			for i, w := range tc.writes {
				if goAway, _ := f.write(w); goAway {
					at = i
					break
				}
			}
			require.Equal(t, tc.at, at)
		})
	}

	t.Run("reports each write that holds a DATA frame's payload, after a GOAWAY too", func(t *testing.T) {
		var f frames
		dataFrame := frame(dataType, make([]byte, 10))
		for i, w := range []struct {
			b            []byte
			goAway, data bool
		}{
			{b: settingsFrame},
			{b: dataFrame, data: true},
			{b: goAwayFrame, goAway: true},
			{b: dataFrame[:frameHeaderLen]},
			{b: dataFrame[frameHeaderLen : frameHeaderLen+5], data: true},
			{b: dataFrame[frameHeaderLen+5:], data: true},
			{b: goAwayFrame, goAway: true},
			{b: append(bytes.Clone(goAwayFrame), dataFrame...), goAway: true, data: true},
			{b: settingsFrame},
		} {
			goAway, data := f.write(w.b)
			require.Equal(t, w.goAway, goAway, "write %d", i)
			require.Equal(t, w.data, data, "write %d", i)
		}
	})
}

// recorder is a net.Conn that keeps what is written to it, and whether it
// has been closed.
type recorder struct {
	net.Conn

	written bytes.Buffer
	closed  atomic.Bool
}

func (r *recorder) Write(b []byte) (int, error) { return r.written.Write(b) }

func (r *recorder) Close() error {
	r.closed.Store(true)
	return nil
}

func (r *recorder) SetDeadline(time.Time) error { return nil }

// accept tracks nc in cs as the listener does, and runs its handshake as
// grpc-go's server does: it sets a deadline, hands it to creds, and clears
// the deadline. It returns the connection grpc-go's transport writes
// frames to, and its conn.
func accept(t *testing.T, cs *conns, nc net.Conn) (net.Conn, *conn) {
	t.Helper()
	c := cs.add(nc)
	require.NoError(t, c.SetDeadline(time.Now().Add(time.Minute)))
	fc, info, err := creds{TransportCredentials: insecure.NewCredentials()}.ServerHandshake(c)
	require.NoError(t, err)
	require.Same(t, c, info.(connInfo).conn)
	require.NoError(t, c.SetDeadline(time.Time{}))
	return fc, c
}

// write writes each frame to fc.
func write(t *testing.T, fc net.Conn, frames ...[]byte) {
	t.Helper()
	for _, f := range frames {
		_, err := fc.Write(f)
		require.NoError(t, err)
	}
}

func TestConns_shutdown(t *testing.T) {
	t.Run("closes a connection in its handshake", func(t *testing.T) {
		cs := newConns()
		inHandshake, handshaken := &recorder{}, &recorder{}
		c := cs.add(inHandshake)
		require.NoError(t, c.SetDeadline(time.Now().Add(time.Minute)))
		accept(t, cs, handshaken)

		cs.shutdown(time.Time{})
		require.True(t, inHandshake.closed.Load())
		require.False(t, handshaken.closed.Load())
	})

	t.Run("closes a connection accepted after it at once", func(t *testing.T) {
		cs := newConns()
		cs.shutdown(time.Time{})
		late := &recorder{}
		c := cs.add(late)
		require.True(t, late.closed.Load())
		require.NoError(t, c.Close(), "grpc-go closes it again")
	})

	t.Run("stops a connection's streams once it has written its own GOAWAY", func(t *testing.T) {
		cs := newConns()
		first := &recorder{}
		fc1, c1 := accept(t, cs, first)
		_, c2 := accept(t, cs, &recorder{})

		cs.shutdown(time.Time{})
		require.False(t, c1.streams.stopped(), "it has written no GOAWAY")
		write(t, fc1, settingsFrame)
		require.False(t, c1.streams.stopped(), "it has written no GOAWAY")
		write(t, fc1, goAwayFrame)
		require.True(t, c1.streams.stopped())
		require.False(t, c2.streams.stopped(), "the second connection has written no GOAWAY")
		require.Equal(t, append(bytes.Clone(settingsFrame), goAwayFrame...), first.written.Bytes(), "every byte reaches the connection")

		cs.stopStreams()
		require.True(t, c2.streams.stopped())
	})

	t.Run("stops the streams of a connection that wrote its GOAWAY before", func(t *testing.T) {
		cs := newConns()
		fc, c := accept(t, cs, &recorder{})
		write(t, fc, settingsFrame, goAwayFrame)
		require.False(t, c.streams.stopped(), "a GOAWAY before Shutdown, such as MaxConnectionAge's, ends no stream")
		cs.shutdown(time.Time{})
		require.True(t, c.streams.stopped())
	})

	t.Run("tracks no connection that has closed", func(t *testing.T) {
		cs := newConns()
		fc, _ := accept(t, cs, &recorder{})
		require.Len(t, cs.all(), 1)
		require.NoError(t, fc.Close())
		require.Empty(t, cs.all())
	})
}

func TestConns_shutdown_waits_for_a_client(t *testing.T) {
	// Each case runs on a connection with one RPC, which is running, 16s
	// before the deadline. closes is when shutdown closes the connection,
	// and zero if it doesn't by the deadline.
	dataFrame := frame(dataType, make([]byte, 10))
	testCases := []struct {
		name   string
		run    func(t *testing.T, fc net.Conn, r *rpc)
		closes time.Duration
	}{
		{
			name:   "for half of the time left, once its handler has returned",
			run:    func(_ *testing.T, _ net.Conn, r *rpc) { r.update(func() { r.running = false }) },
			closes: 8 * time.Second,
		},
		{
			name:   "for half of the time left, while its handler is in SendMsg",
			run:    func(_ *testing.T, _ net.Conn, r *rpc) { r.update(func() { r.sending = true }) },
			closes: 8 * time.Second,
		},
		{
			name: "once, when its handler returns before its SendMsg does",
			run: func(_ *testing.T, _ net.Conn, r *rpc) {
				r.update(func() { r.sending = true })
				time.Sleep(time.Second)
				r.update(func() { r.running = false })
				time.Sleep(time.Second)
				r.update(func() { r.sending = false })
			},
			closes: 8 * time.Second,
		},
		{
			name: "from when its handler returns",
			run: func(_ *testing.T, _ net.Conn, r *rpc) {
				time.Sleep(10 * time.Second)
				r.update(func() { r.running = false })
			},
			closes: 13 * time.Second,
		},
		{
			name: "again once it writes part of a response",
			run: func(t *testing.T, fc net.Conn, r *rpc) {
				r.update(func() { r.running = false })
				time.Sleep(6 * time.Second)
				write(t, fc, dataFrame)
			},
			closes: 11 * time.Second,
		},
		{
			name: "no longer when it writes anything else",
			run: func(t *testing.T, fc net.Conn, r *rpc) {
				r.update(func() { r.running = false })
				time.Sleep(6 * time.Second)
				write(t, fc, settingsFrame, goAwayFrame)
			},
			closes: 8 * time.Second,
		},
		{
			name: "and not while its handler is running",
			run:  func(*testing.T, net.Conn, *rpc) {},
		},
		{
			name: "and not once its handler has left SendMsg",
			run: func(_ *testing.T, _ net.Conn, r *rpc) {
				r.update(func() { r.sending = true })
				time.Sleep(7 * time.Second)
				r.update(func() { r.sending = false })
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cs := newConns()
				nc := &recorder{}
				fc, c := accept(t, cs, nc)
				write(t, fc, settingsFrame)
				r := &rpc{conn: c}
				r.update(func() { r.running = true })

				begin := time.Now()
				cs.shutdown(begin.Add(16 * time.Second))
				write(t, fc, goAwayFrame)
				tc.run(t, fc, r)
				if tc.closes == 0 {
					time.Sleep(time.Until(begin.Add(16 * time.Second)))
					synctest.Wait()
					require.False(t, nc.closed.Load())
					return
				}
				time.Sleep(time.Until(begin.Add(tc.closes - time.Nanosecond)))
				synctest.Wait()
				require.False(t, nc.closed.Load(), "closed too soon")
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				require.True(t, nc.closed.Load())
			})
		})
	}

	t.Run("and stops its streams when it can't write its GOAWAY", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cs := newConns()
			nc := &recorder{}
			_, c := accept(t, cs, nc)
			r := &rpc{conn: c}
			r.update(func() { r.running = true })

			cs.shutdown(time.Now().Add(16 * time.Second))
			time.Sleep(8*time.Second - time.Nanosecond)
			synctest.Wait()
			require.False(t, c.streams.stopped())
			time.Sleep(time.Nanosecond)
			synctest.Wait()
			require.True(t, c.streams.stopped())
			require.False(t, nc.closed.Load(), "its handler is running")

			r.update(func() { r.running = false })
			time.Sleep(4 * time.Second)
			synctest.Wait()
			require.True(t, nc.closed.Load())
		})
	})

	t.Run("for as long as it takes without a deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cs := newConns()
			nc := &recorder{}
			fc, _ := accept(t, cs, nc)
			cs.shutdown(time.Time{})
			write(t, fc, settingsFrame, goAwayFrame)
			time.Sleep(time.Hour)
			require.False(t, nc.closed.Load())
		})
	})
}

// securityInfo is an AuthInfo that channelz reads a security value from.
type securityInfo struct{ credentials.TLSInfo }

func (securityInfo) GetSecurityValue() credentials.ChannelzSecurityValue {
	return &credentials.OtherChannelzSecurityValue{Name: "test"}
}

func TestConnInfo_GetSecurityValue(t *testing.T) {
	require.Equal(t, securityInfo{}.GetSecurityValue(), connInfo{AuthInfo: securityInfo{}}.GetSecurityValue())
	_, info, err := insecure.NewCredentials().ServerHandshake(&recorder{})
	require.NoError(t, err)
	require.Nil(t, connInfo{AuthInfo: info}.GetSecurityValue(), "plain text has none")
}
