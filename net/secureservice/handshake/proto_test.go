package handshake

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/anyproto/any-sync/net/secureservice/handshake/handshakeproto"
)

type protoRes struct {
	proto *handshakeproto.Proto
	err   error
}

func newProtoChecker(types ...handshakeproto.ProtoType) ProtoChecker {
	return ProtoChecker{AllowedProtoTypes: types}
}
func TestIncomingProtoHandshake(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		c1, c2 := newConnPair(t)
		var protoResCh = make(chan protoRes, 1)
		go func() {
			proto, err := IncomingProtoHandshake(nil, c1, newProtoChecker(1))
			protoResCh <- protoRes{proto: proto, err: err}
		}()
		h := newHandshake()
		h.conn = c2

		// write desired proto
		require.NoError(t, h.writeProto(&handshakeproto.Proto{Proto: 1}))
		msg, err := h.readMsg(msgTypeAck)
		require.NoError(t, err)
		assert.Equal(t, handshakeproto.Error_Null, msg.ack.Error)
		res := <-protoResCh
		require.NoError(t, res.err)
		assert.Equal(t, handshakeproto.ProtoType(1), res.proto.Proto)
	})
	t.Run("success encoding", func(t *testing.T) {
		c1, c2 := newConnPair(t)
		var protoResCh = make(chan protoRes, 1)
		var encodings = []handshakeproto.Encoding{handshakeproto.Encoding_Snappy, handshakeproto.Encoding_None}
		go func() {
			pt := newProtoChecker(1)
			pt.SupportedEncodings = encodings
			proto, err := IncomingProtoHandshake(nil, c1, pt)
			protoResCh <- protoRes{proto: proto, err: err}
		}()
		h := newHandshake()
		h.conn = c2

		// write desired proto
		require.NoError(t, h.writeProto(&handshakeproto.Proto{Proto: 1, Encodings: encodings}))
		msg, err := h.readMsg(msgTypeProto)
		require.NoError(t, err)
		assert.Equal(t, handshakeproto.ProtoType(1), msg.proto.Proto)
		assert.Equal(t, handshakeproto.Encoding_Snappy, msg.proto.Encodings[0])

		res := <-protoResCh
		require.NoError(t, res.err)
		assert.Equal(t, handshakeproto.ProtoType(1), res.proto.Proto)
		assert.Equal(t, handshakeproto.Encoding_Snappy, res.proto.Encodings[0])
	})
	t.Run("incompatible", func(t *testing.T) {
		c1, c2 := newConnPair(t)
		var protoResCh = make(chan protoRes, 1)
		go func() {
			proto, err := IncomingProtoHandshake(nil, c1, newProtoChecker(1))
			protoResCh <- protoRes{proto: proto, err: err}
		}()
		h := newHandshake()
		h.conn = c2

		// write desired proto
		require.NoError(t, h.writeProto(&handshakeproto.Proto{Proto: 0}))
		msg, err := h.readMsg(msgTypeAck)
		require.NoError(t, err)
		assert.Equal(t, handshakeproto.Error_IncompatibleProto, msg.ack.Error)
		res := <-protoResCh
		require.Error(t, res.err, ErrIncompatibleProto.Error())
	})
}

func TestOutgoingProtoHandshake(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		c1, c2 := newConnPair(t)
		var protoResCh = make(chan protoRes, 1)
		go func() {
			proto, err := OutgoingProtoHandshake(nil, c1, &handshakeproto.Proto{Proto: 1})
			protoResCh <- protoRes{err: err, proto: proto}
		}()
		h := newHandshake()
		h.conn = c2

		msg, err := h.readMsg(msgTypeProto)
		require.NoError(t, err)
		assert.Equal(t, handshakeproto.ProtoType(1), msg.proto.Proto)
		require.NoError(t, h.writeAck(handshakeproto.Error_Null))

		res := <-protoResCh
		assert.NoError(t, res.err)
	})
	t.Run("success encoding", func(t *testing.T) {
		c1, c2 := newConnPair(t)
		var protoResCh = make(chan protoRes, 1)
		var encodings = []handshakeproto.Encoding{handshakeproto.Encoding_Snappy, handshakeproto.Encoding_None}
		go func() {
			proto, err := OutgoingProtoHandshake(nil, c1, &handshakeproto.Proto{Proto: 1, Encodings: encodings})
			protoResCh <- protoRes{err: err, proto: proto}
		}()
		h := newHandshake()
		h.conn = c2

		msg, err := h.readMsg(msgTypeProto)
		require.NoError(t, err)
		assert.Equal(t, handshakeproto.ProtoType(1), msg.proto.Proto)
		assert.Equal(t, handshakeproto.Encoding_Snappy, msg.proto.Encodings[0])
		require.NoError(t, h.writeProto(msg.proto))

		res := <-protoResCh
		assert.Equal(t, handshakeproto.ProtoType(1), res.proto.Proto)
		assert.Equal(t, handshakeproto.Encoding_Snappy, res.proto.Encodings[0])
		assert.NoError(t, res.err)
	})
	t.Run("incompatible", func(t *testing.T) {
		c1, c2 := newConnPair(t)
		var protoResCh = make(chan protoRes, 1)
		go func() {
			proto, err := OutgoingProtoHandshake(nil, c1, &handshakeproto.Proto{Proto: 1})
			protoResCh <- protoRes{err: err, proto: proto}
		}()
		h := newHandshake()
		h.conn = c2

		msg, err := h.readMsg(msgTypeProto)
		require.NoError(t, err)
		assert.Equal(t, handshakeproto.ProtoType(1), msg.proto.Proto)
		require.NoError(t, h.writeAck(handshakeproto.Error_IncompatibleProto))

		res := <-protoResCh
		assert.EqualError(t, res.err, ErrRemoteIncompatibleProto.Error())
	})
}

func TestEndToEndProto(t *testing.T) {
	t.Run("no encoding", func(t *testing.T) {
		c1, c2 := newConnPair(t)
		var (
			inResCh  = make(chan protoRes, 1)
			outResCh = make(chan protoRes, 1)
		)
		st := time.Now()
		go func() {
			proto, err := OutgoingProtoHandshake(nil, c1, &handshakeproto.Proto{Proto: 0})
			outResCh <- protoRes{err: err, proto: proto}
		}()
		go func() {
			proto, err := IncomingProtoHandshake(nil, c2, newProtoChecker(0, 1))
			inResCh <- protoRes{proto: proto, err: err}
		}()

		outRes := <-outResCh
		assert.NoError(t, outRes.err)

		inRes := <-inResCh
		assert.NoError(t, inRes.err)
		assert.Equal(t, handshakeproto.ProtoType(0), inRes.proto.Proto)
		t.Log("dur", time.Since(st))
	})
	t.Run("encoding", func(t *testing.T) {
		c1, c2 := newConnPair(t)
		var (
			inResCh   = make(chan protoRes, 1)
			outResCh  = make(chan protoRes, 1)
			encodings = []handshakeproto.Encoding{handshakeproto.Encoding_Snappy, handshakeproto.Encoding_None}
		)
		st := time.Now()
		go func() {
			proto, err := OutgoingProtoHandshake(nil, c1, &handshakeproto.Proto{Proto: 0, Encodings: encodings})
			outResCh <- protoRes{err: err, proto: proto}
		}()
		go func() {
			pt := newProtoChecker(0, 1)
			pt.SupportedEncodings = encodings
			proto, err := IncomingProtoHandshake(nil, c2, pt)
			inResCh <- protoRes{proto: proto, err: err}
		}()

		outRes := <-outResCh
		assert.NoError(t, outRes.err)
		assert.Equal(t, handshakeproto.ProtoType(0), outRes.proto.Proto)
		assert.Equal(t, handshakeproto.Encoding_Snappy, outRes.proto.Encodings[0])

		inRes := <-inResCh
		assert.NoError(t, inRes.err)
		assert.Equal(t, handshakeproto.ProtoType(0), inRes.proto.Proto)
		assert.Equal(t, handshakeproto.Encoding_Snappy, inRes.proto.Encodings[0])

		t.Log("dur", time.Since(st))
	})
}

// blockingCloseConn models a stream whose Close blocks on the transport
type blockingCloseConn struct {
	net.Conn
	closeCalled chan struct{}
	release     chan struct{}
	once        sync.Once
}

func (c *blockingCloseConn) Close() error {
	c.once.Do(func() { close(c.closeCalled) })
	<-c.release
	return c.Conn.Close()
}

func TestOutgoingProtoHandshakeWithCloser_CancelDoesNotWaitForClose(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()
	conn := &blockingCloseConn{Conn: c1, closeCalled: make(chan struct{}), release: make(chan struct{})}
	defer close(conn.release)
	// the remote reads the proto but never answers
	go func() { _, _ = io.Copy(io.Discard, c2) }()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	closer := func(c net.Conn) { go func() { _ = c.Close() }() }
	res := make(chan error, 1)
	go func() {
		_, err := OutgoingProtoHandshakeWithCloser(ctx, conn, &handshakeproto.Proto{Proto: 1}, closer)
		res <- err
	}()
	select {
	case err := <-res:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(3 * time.Second):
		t.Fatal("the caller must not wait on the blocked close")
	}

	// the conn is still closed, off the caller's path
	select {
	case <-conn.closeCalled:
	case <-time.After(time.Second):
		t.Fatal("abandoned handshake conn was not closed")
	}
}

// recordCloseConn records whether Close has returned
type recordCloseConn struct {
	net.Conn
	closed atomic.Bool
	// delay makes the close slow, so an asynchronous one is visibly late
	delay time.Duration
}

func (c *recordCloseConn) Close() error {
	time.Sleep(c.delay)
	err := c.Conn.Close()
	c.closed.Store(true)
	return err
}

// TestOutgoingProtoHandshake_ClosesSynchronously pins the exported contract:
// the conn is closed by the time OutgoingProtoHandshake returns
func TestOutgoingProtoHandshake_ClosesSynchronously(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		c1, c2 := net.Pipe()
		defer c2.Close()
		conn := &recordCloseConn{Conn: c1}
		go func() { _, _ = io.Copy(io.Discard, c2) }()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := OutgoingProtoHandshake(ctx, conn, &handshakeproto.Proto{Proto: 1})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.True(t, conn.closed.Load(), "closed before returning")
	})
	t.Run("I/O error", func(t *testing.T) {
		c1, c2 := net.Pipe()
		conn := &recordCloseConn{Conn: c1}
		go func() {
			h := newHandshake()
			h.conn = c2
			_, _ = h.readMsg(msgTypeProto)
			_ = c2.Close()
		}()
		_, err := OutgoingProtoHandshake(context.Background(), conn, &handshakeproto.Proto{Proto: 1})
		require.Error(t, err)
		assert.True(t, conn.closed.Load(), "closed before returning")
	})
}

// noDeadlineConn models a conn whose SetDeadline is a no-op (as on wasm)
type noDeadlineConn struct {
	net.Conn
}

func (noDeadlineConn) SetDeadline(time.Time) error { return nil }

func TestOutgoingProtoHandshakeWithCloser_Cancel(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()
	conn := noDeadlineConn{Conn: c1}

	// the remote reads the proto, then never answers
	remoteRead := make(chan error, 1)
	go func() {
		h := newHandshake()
		h.conn = c2
		if _, err := h.readMsg(msgTypeProto); err != nil {
			remoteRead <- err
			return
		}
		// whatever comes next must be the close, never an ack
		_, err := c2.Read(make([]byte, 1))
		remoteRead <- err
	}()

	closed := make(chan net.Conn, 1)
	closer := func(c net.Conn) {
		closed <- c
		_ = c.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := OutgoingProtoHandshakeWithCloser(ctx, conn, &handshakeproto.Proto{Proto: 1}, closer)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// a conn without deadline support is still closed, through the closer
	select {
	case c := <-closed:
		assert.Equal(t, net.Conn(conn), c)
	case <-time.After(time.Second):
		t.Fatal("conn was not handed to the closer")
	}
	select {
	case err = <-remoteRead:
		assert.ErrorIs(t, err, io.EOF, "an abandoned handshake must not write an ack")
	case <-time.After(time.Second):
		t.Fatal("remote did not observe the close")
	}
}

func TestOutgoingProtoHandshakeWithCloser_IOErrorUsesCloser(t *testing.T) {
	c1, c2 := net.Pipe()
	// a conn whose own Close blocks: only the closer may close it
	conn := &blockingCloseConn{Conn: c1, closeCalled: make(chan struct{}), release: make(chan struct{})}
	defer close(conn.release)
	// the remote goes away mid-handshake
	go func() {
		h := newHandshake()
		h.conn = c2
		_, _ = h.readMsg(msgTypeProto)
		_ = c2.Close()
	}()
	handed := make(chan net.Conn, 2)
	closer := func(c net.Conn) { handed <- c }
	res := make(chan error, 1)
	go func() {
		_, err := OutgoingProtoHandshakeWithCloser(context.Background(), conn, &handshakeproto.Proto{Proto: 1}, closer)
		res <- err
	}()
	select {
	case err := <-res:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("the handshake ran the blocking Close instead of the closer")
	}
	select {
	case c := <-handed:
		assert.Equal(t, net.Conn(conn), c)
	default:
		t.Fatal("I/O error close did not go through the closer")
	}
	assert.Empty(t, handed, "handed over exactly once")
	select {
	case <-conn.closeCalled:
		t.Fatal("Close must be left to the closer")
	default:
	}
}

func TestOutgoingProtoHandshakeWithCloser_ProtocolErrorHandsOver(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()
	// the remote declines the protocol: a protocol-level error, which the
	// legacy function leaves to the caller
	go func() {
		_, _ = IncomingProtoHandshake(context.Background(), c2, newProtoChecker(100))
	}()
	handed := make(chan net.Conn, 2)
	_, err := OutgoingProtoHandshakeWithCloser(context.Background(), c1, &handshakeproto.Proto{Proto: 1}, func(c net.Conn) { handed <- c })
	require.ErrorIs(t, err, ErrRemoteIncompatibleProto)
	select {
	case c := <-handed:
		assert.Equal(t, c1, c)
	case <-time.After(time.Second):
		t.Fatal("the conn was not handed to the closer")
	}
	assert.Empty(t, handed, "handed over exactly once")
}

func TestOutgoingProtoHandshakeWithCloser_NilCloserIsSynchronous(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()
	conn := &recordCloseConn{Conn: c1, delay: 50 * time.Millisecond}
	go func() { _, _ = io.Copy(io.Discard, c2) }()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := OutgoingProtoHandshakeWithCloser(ctx, conn, &handshakeproto.Proto{Proto: 1}, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.True(t, conn.closed.Load(), "a nil closer keeps the synchronous close")
}

func TestHandshakeError_Unwrap(t *testing.T) {
	err := error(HandshakeError{Err: io.EOF})
	assert.ErrorIs(t, err, io.EOF)
	assert.ErrorIs(t, HandshakeError{Err: os.ErrDeadlineExceeded}, os.ErrDeadlineExceeded)
	// protocol-level sentinels keep matching by value and wrap nothing
	assert.ErrorIs(t, ErrIncompatibleVersion, ErrIncompatibleVersion)
	assert.NotErrorIs(t, ErrIncompatibleProto, ErrIncompatibleVersion)
	assert.Nil(t, errors.Unwrap(ErrIncompatibleVersion))
	// a wrapped transport error is not mistaken for a protocol sentinel
	assert.NotErrorIs(t, HandshakeError{Err: io.EOF}, ErrIncompatibleVersion)
}

// countingConn counts writes and closes
type countingConn struct {
	writes, closes atomic.Int32
}

func (c *countingConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *countingConn) Write(b []byte) (int, error)      { c.writes.Add(1); return len(b), nil }
func (c *countingConn) Close() error                     { c.closes.Add(1); return nil }
func (c *countingConn) LocalAddr() net.Addr              { return nil }
func (c *countingConn) RemoteAddr() net.Addr             { return nil }
func (c *countingConn) SetDeadline(time.Time) error      { return nil }
func (c *countingConn) SetReadDeadline(time.Time) error  { return nil }
func (c *countingConn) SetWriteDeadline(time.Time) error { return nil }

func TestHandshake_AbandonedSkipsReplyAndClose(t *testing.T) {
	conn := &countingConn{}
	var abandoned atomic.Bool
	abandoned.Store(true)
	h := &handshake{conn: conn, abandoned: &abandoned, localAck: &handshakeproto.Ack{}}
	h.tryWriteErrAndClose(ErrUnexpected)
	assert.Zero(t, conn.writes.Load(), "no ack to a caller that gave up")
	assert.Zero(t, conn.closes.Load(), "the caller closes it")

	abandoned.Store(false)
	h.tryWriteErrAndClose(ErrUnexpected)
	assert.Equal(t, int32(1), conn.writes.Load())
	assert.Equal(t, int32(1), conn.closes.Load())
}

func TestHandshake_ReleaseClearsCloser(t *testing.T) {
	h := newHandshake()
	h.conn = &countingConn{}
	h.closeConn = func(net.Conn) {}
	h.abandoned = &atomic.Bool{}
	h.release()
	// a recycled handshake must not carry a previous caller's closer
	assert.Nil(t, h.closeConn)
	assert.Nil(t, h.abandoned)
	assert.Nil(t, h.conn)
}

// A pooled handshake keeps nothing of the messages it has read.
func TestHandshake_ReleaseResetsMessages(t *testing.T) {
	// a field of a later version of the messages
	unknown := protowire.AppendBytes(protowire.AppendTag(nil, 100, protowire.BytesType), make([]byte, 64))
	withUnknown := func(msg interface{ MarshalVT() ([]byte, error) }) []byte {
		data, err := msg.MarshalVT()
		require.NoError(t, err)
		return append(data, unknown...)
	}
	h := newHandshake()
	require.NoError(t, h.remoteCred.UnmarshalVT(withUnknown(&handshakeproto.Credentials{
		Type: handshakeproto.CredentialsType_SignedPeerIds, Payload: []byte("payload"), Version: 7, ClientVersion: "client",
	})))
	require.NoError(t, h.remoteProto.UnmarshalVT(withUnknown(&handshakeproto.Proto{
		Proto: handshakeproto.ProtoType_DRPC, Encodings: []handshakeproto.Encoding{handshakeproto.Encoding_Snappy},
		Headers: map[string][]byte{"header": []byte("value")},
	})))
	require.NoError(t, h.remoteAck.UnmarshalVT(withUnknown(&handshakeproto.Ack{Error: handshakeproto.Error_Unexpected})))
	require.NotEmpty(t, h.remoteCred.ProtoReflect().GetUnknown())
	remoteCred, remoteProto, remoteAck := h.remoteCred, h.remoteProto, h.remoteAck
	h.release()

	assert.True(t, proto.Equal(&handshakeproto.Credentials{}, remoteCred), "credentials: %v", remoteCred)
	assert.True(t, proto.Equal(&handshakeproto.Proto{}, remoteProto), "proto: %v", remoteProto)
	assert.True(t, proto.Equal(&handshakeproto.Ack{}, remoteAck), "ack: %v", remoteAck)
}

func TestHeadersFit(t *testing.T) {
	assert.True(t, HeadersFit(nil))
	assert.True(t, HeadersFit(map[string][]byte{"k": make([]byte, MaxProtoHeadersSize-1)}))
	assert.False(t, HeadersFit(map[string][]byte{"k": make([]byte, MaxProtoHeadersSize)}))

	many := make(map[string][]byte, MaxProtoHeaders+1)
	for i := range MaxProtoHeaders {
		many[string(rune('a'+i))] = []byte{1}
	}
	assert.True(t, HeadersFit(many))
	many["one more"] = []byte{1}
	assert.False(t, HeadersFit(many))
}

// protoHandshake runs one handshake over a pipe and returns what each side got.
func protoHandshake(t *testing.T, local *handshakeproto.Proto, checker ProtoChecker) (out, in protoRes) {
	c1, c2 := newConnPair(t)
	inCh := make(chan protoRes, 1)
	go func() {
		proto, err := IncomingProtoHandshake(nil, c2, checker)
		inCh <- protoRes{proto: proto, err: err}
	}()
	proto, err := OutgoingProtoHandshake(nil, c1, local)
	return protoRes{proto: proto, err: err}, <-inCh
}

func TestProtoHeaders(t *testing.T) {
	encodings := []handshakeproto.Encoding{handshakeproto.Encoding_Snappy, handshakeproto.Encoding_None}
	newChecker := func(got *[]map[string][]byte) ProtoChecker {
		pt := newProtoChecker(0)
		pt.SupportedEncodings = encodings
		pt.OnHeaders = func(headers map[string][]byte) { *got = append(*got, headers) }
		return pt
	}
	t.Run("delivered before the reply", func(t *testing.T) {
		var got []map[string][]byte
		headers := map[string][]byte{"a": []byte("1"), "b": []byte("2")}
		out, in := protoHandshake(t, &handshakeproto.Proto{Encodings: encodings, Headers: headers}, newChecker(&got))
		require.NoError(t, out.err)
		require.NoError(t, in.err)
		// the dialer has its reply, so the receiver has the headers
		require.Len(t, got, 1)
		assert.Equal(t, headers, got[0])
		assert.Empty(t, in.proto.Headers, "headers leave only through OnHeaders")
		assert.Empty(t, out.proto.Headers)
	})
	t.Run("a peer without encodings", func(t *testing.T) {
		var got []map[string][]byte
		out, in := protoHandshake(t, &handshakeproto.Proto{Headers: map[string][]byte{"a": []byte("1")}}, newChecker(&got))
		require.NoError(t, out.err)
		require.NoError(t, in.err)
		require.Len(t, got, 1)
	})
	t.Run("no headers, no call", func(t *testing.T) {
		var got []map[string][]byte
		out, in := protoHandshake(t, &handshakeproto.Proto{Encodings: encodings}, newChecker(&got))
		require.NoError(t, out.err)
		require.NoError(t, in.err)
		assert.Empty(t, got)
	})
	t.Run("a receiver that takes no headers", func(t *testing.T) {
		pt := newProtoChecker(0)
		pt.SupportedEncodings = encodings
		out, in := protoHandshake(t, &handshakeproto.Proto{Encodings: encodings, Headers: map[string][]byte{"a": []byte("1")}}, pt)
		require.NoError(t, out.err)
		require.NoError(t, in.err)
	})
	t.Run("too many are dropped, the handshake goes on", func(t *testing.T) {
		var got []map[string][]byte
		headers := make(map[string][]byte, MaxProtoHeaders+1)
		for i := range MaxProtoHeaders + 1 {
			headers[string(rune('a'+i))] = []byte{1}
		}
		out, in := protoHandshake(t, &handshakeproto.Proto{Encodings: encodings, Headers: headers}, newChecker(&got))
		require.NoError(t, out.err)
		require.NoError(t, in.err)
		assert.Empty(t, got)
	})
	t.Run("too large are dropped, the handshake goes on", func(t *testing.T) {
		var got []map[string][]byte
		headers := map[string][]byte{"a": make([]byte, MaxProtoHeadersSize)}
		out, in := protoHandshake(t, &handshakeproto.Proto{Encodings: encodings, Headers: headers}, newChecker(&got))
		require.NoError(t, out.err)
		require.NoError(t, in.err)
		assert.Empty(t, got)
	})
	t.Run("a frame over the cap fails before its body is read", func(t *testing.T) {
		c1, c2 := newConnPair(t)
		inCh := make(chan protoRes, 1)
		go func() {
			var got []map[string][]byte
			proto, err := IncomingProtoHandshake(nil, c2, newChecker(&got))
			inCh <- protoRes{proto: proto, err: err}
		}()
		// only the frame header: a receiver that waited for the body would block
		frame := make([]byte, headerSize)
		frame[0] = msgTypeProto
		binary.LittleEndian.PutUint32(frame[1:], protoSizeLimit+1)
		_, err := c1.Write(frame)
		require.NoError(t, err)
		go func() { _, _ = io.Copy(io.Discard, c1) }()
		select {
		case res := <-inCh:
			assert.ErrorIs(t, res.err, ErrGotUnexpectedMessage)
		case <-time.After(5 * time.Second):
			require.Fail(t, "the handshake waits for the body of an oversized frame")
		}
	})
	t.Run("the largest set that fits passes the frame cap", func(t *testing.T) {
		headers := make(map[string][]byte, MaxProtoHeaders)
		for i := range MaxProtoHeaders {
			headers[string(rune('a'+i))] = make([]byte, MaxProtoHeadersSize/MaxProtoHeaders-1)
		}
		require.True(t, HeadersFit(headers))
		proto := &handshakeproto.Proto{Encodings: encodings, Headers: headers}
		assert.Less(t, proto.SizeVT(), protoSizeLimit)
		var got []map[string][]byte
		out, in := protoHandshake(t, proto, newChecker(&got))
		require.NoError(t, out.err)
		require.NoError(t, in.err)
		require.Len(t, got, 1)
		assert.Len(t, got[0], MaxProtoHeaders)
	})
	t.Run("credentials keep their own limit", func(t *testing.T) {
		h := newHandshake()
		defer h.release()
		c1, c2 := newConnPair(t)
		h.conn = c2
		payload := make([]byte, protoSizeLimit*2)
		go func() {
			w := newHandshake()
			w.conn = c1
			_ = w.writeCredentials(&handshakeproto.Credentials{Payload: payload})
		}()
		msg, err := h.readMsg(msgTypeCred)
		require.NoError(t, err)
		assert.Len(t, msg.cred.Payload, len(payload))
	})
}

func TestProtoHeaders_PooledHandshakesDoNotLeak(t *testing.T) {
	encodings := []handshakeproto.Encoding{handshakeproto.Encoding_None}
	var (
		mu  sync.Mutex
		got []map[string][]byte
	)
	pt := newProtoChecker(0)
	pt.SupportedEncodings = encodings
	pt.OnHeaders = func(headers map[string][]byte) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, headers)
	}
	// alternate handshakes with and without headers: a pooled message that kept
	// a set would hand it to a handshake that sent none
	const rounds = 50
	for i := range rounds {
		local := &handshakeproto.Proto{Encodings: encodings}
		if i%2 == 0 {
			local.Headers = map[string][]byte{"round": {byte(i)}}
		}
		out, in := protoHandshake(t, local, pt)
		require.NoError(t, out.err)
		require.NoError(t, in.err)
	}
	require.Len(t, got, rounds/2)
	for i, headers := range got {
		assert.Equal(t, map[string][]byte{"round": {byte(i * 2)}}, headers)
	}
}
