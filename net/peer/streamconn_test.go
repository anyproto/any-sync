package peer_test

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"storj.io/drpc"
	"storj.io/drpc/drpcctx"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc/rpctest"
	"github.com/anyproto/any-sync/net/streampool/testservice"
)

const streamTestTimeout = 5 * time.Second

type (
	serverStream = testservice.DRPCTest_TestStreamStream
	clientStream = testservice.DRPCTest_TestStreamClient
)

// streamRemote is the peer that the streams are opened to
type streamRemote struct {
	testservice.DRPCTestUnimplementedServer
	*rpctest.TestServer
	onStream func(stream serverStream) error
	// serving is the number of sub connections it serves
	serving atomic.Int32
}

func (r *streamRemote) ServeConn(ctx context.Context, conn net.Conn) error {
	r.serving.Add(1)
	defer r.serving.Add(-1)
	return r.TestServer.ServeConn(ctx, conn)
}

func (r *streamRemote) TestStream(stream serverStream) error {
	return r.onStream(stream)
}

// TestStream2 stands for any other call
func (r *streamRemote) TestStream2(msg *testservice.StreamMessage, stream testservice.DRPCTest_TestStream2Stream) error {
	return stream.Send(msg)
}

type streamConnFixture struct {
	peer.Peer
	remote *streamRemote
	// releasedOpen counts sub connections that were released before they were closed
	releasedOpen atomic.Int32
}

func newStreamConnFixture(t *testing.T, onStream func(stream serverStream) error) *streamConnFixture {
	t.Helper()
	fx := &streamConnFixture{remote: &streamRemote{TestServer: rpctest.NewTestServer(), onStream: onStream}}
	require.NoError(t, testservice.DRPCRegisterTest(fx.remote.TestServer, fx.remote))
	connAtRemote, conn := rpctest.MultiConnPair("local", "remote")
	peerAtRemote, err := peer.NewPeer(connAtRemote, fx.remote)
	require.NoError(t, err)
	fx.Peer, err = peer.NewPeer(conn, rpctest.NewTestServer())
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = fx.Peer.Close()
		_ = peerAtRemote.Close()
	})
	return fx
}

func (fx *streamConnFixture) ReleaseDrpcConn(ctx context.Context, conn drpc.Conn) {
	select {
	case <-conn.Closed():
	default:
		fx.releasedOpen.Add(1)
	}
	fx.Peer.ReleaseDrpcConn(ctx, conn)
}

// taken is the number of sub connections that are in use on this side
func (fx *streamConnFixture) taken() int {
	return fx.Peer.(peer.StatProvider).ProvideStat().SubConnections
}

func (fx *streamConnFixture) openStream(ctx context.Context) (clientStream, error) {
	conn, err := peer.AcquireStreamConn(ctx, fx)
	if err != nil {
		return nil, err
	}
	return testservice.NewDRPCTestClient(conn).TestStream(ctx)
}

// call makes another call to the remote and waits for its end
func (fx *streamConnFixture) call(ctx context.Context) error {
	return fx.DoDrpc(ctx, func(conn drpc.Conn) error {
		stream, err := testservice.NewDRPCTestClient(conn).TestStream2(ctx, &testservice.StreamMessage{})
		if err != nil {
			return err
		}
		for err == nil {
			_, err = stream.Recv()
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	})
}

func (fx *streamConnFixture) requireNoneTaken(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return fx.taken() == 0 }, streamTestTimeout, 5*time.Millisecond,
		"sub connections taken by ended streams")
	assert.Zero(t, fx.releasedOpen.Load(), "sub connections released before they were closed")
}

func TestAcquireStreamConn(t *testing.T) {
	waitDone := func(stream serverStream) error {
		<-stream.Context().Done()
		return nil
	}
	closeAfterRecv := func(stream clientStream, _ context.CancelFunc) {
		_, _ = stream.Recv()
		_ = stream.Close()
	}
	for _, tc := range []struct {
		name string
		// remote and local run once the stream is open; together they end it
		remote func(stream serverStream) error
		local  func(stream clientStream, cancel context.CancelFunc)
	}{
		{
			name:   "remote ends the stream",
			remote: func(serverStream) error { return nil },
			local:  closeAfterRecv,
		},
		{
			name:   "remote returns an error",
			remote: func(serverStream) error { return errors.New("failed") },
			local:  closeAfterRecv,
		},
		{
			name:   "this side closes the stream",
			remote: waitDone,
			local:  func(stream clientStream, _ context.CancelFunc) { _ = stream.Close() },
		},
		{
			name:   "this side cancels the context",
			remote: waitDone,
			local:  func(_ clientStream, cancel context.CancelFunc) { cancel() },
		},
		{
			name: "sub connection breaks",
			remote: func(stream serverStream) error {
				transport, _ := drpcctx.Transport(stream.Context())
				return transport.Close()
			},
			local: closeAfterRecv,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newStreamConnFixture(t, func(stream serverStream) error {
				if _, err := stream.Recv(); err != nil {
					return err
				}
				return tc.remote(stream)
			})
			for range 15 {
				ctx, cancel := context.WithCancel(context.Background())
				stream, err := fx.openStream(ctx)
				require.NoError(t, err)
				// fails if the remote ends the stream before the send returns
				_ = stream.Send(&testservice.StreamMessage{})
				tc.local(stream, cancel)
				fx.requireNoneTaken(t)
				cancel()
			}
			assert.Eventually(t, func() bool { return fx.remote.serving.Load() == 0 }, streamTestTimeout, 5*time.Millisecond,
				"sub connections of ended streams still served by the remote")
		})
	}

	t.Run("stream can't be opened", func(t *testing.T) {
		fx := newStreamConnFixture(t, nil)
		// leaves an idle sub connection, which is handed out even if the context is done
		require.NoError(t, fx.call(context.Background()))
		fx.releasedOpen.Store(0)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := fx.openStream(ctx)
		require.ErrorIs(t, err, context.Canceled)
		fx.requireNoneTaken(t)
	})

	t.Run("no sub connection", func(t *testing.T) {
		fx := newStreamConnFixture(t, nil)
		require.NoError(t, fx.Close())
		conn, err := peer.AcquireStreamConn(context.Background(), fx)
		require.Error(t, err)
		assert.Nil(t, conn)
	})

	t.Run("open stream keeps its sub connection", func(t *testing.T) {
		fx := newStreamConnFixture(t, func(stream serverStream) error {
			for {
				msg, err := stream.Recv()
				if err != nil {
					return err
				}
				if err = stream.Send(msg); err != nil {
					return err
				}
			}
		})
		stream, err := fx.openStream(context.Background())
		require.NoError(t, err)
		defer stream.Close()
		for _, data := range []string{"1", "2"} {
			require.NoError(t, stream.Send(&testservice.StreamMessage{ReqData: data}))
			msg, err := stream.Recv()
			require.NoError(t, err)
			assert.Equal(t, data, msg.ReqData)
			assert.Equal(t, 1, fx.taken())
		}
	})

	t.Run("next call doesn't wait for the remote handler of an ended stream", func(t *testing.T) {
		busy := make(chan struct{})
		defer close(busy)
		fx := newStreamConnFixture(t, func(stream serverStream) error {
			err := stream.Send(&testservice.StreamMessage{})
			<-busy
			return err
		})
		stream, err := fx.openStream(context.Background())
		require.NoError(t, err)
		_, err = stream.Recv()
		require.NoError(t, err)
		require.NoError(t, stream.Close())
		fx.requireNoneTaken(t)
		ctx, cancel := context.WithTimeout(context.Background(), streamTestTimeout)
		defer cancel()
		require.NoError(t, fx.call(ctx))
	})
}

// slowCloseConn is closed at once, like a drpc conn, but its Close returns only after finishClose
type slowCloseConn struct {
	drpc.Conn
	stream      drpc.Stream
	streamErr   error
	closed      chan struct{}
	finishClose chan struct{}
}

func (c *slowCloseConn) NewStream(context.Context, string, drpc.Encoding) (drpc.Stream, error) {
	return c.stream, c.streamErr
}

func (c *slowCloseConn) Closed() <-chan struct{} { return c.closed }

func (c *slowCloseConn) Close() error {
	close(c.closed)
	<-c.finishClose
	return nil
}

type slowClosePeer struct {
	rpctest.MockPeer
	conn     *slowCloseConn
	released atomic.Int32
}

func (p *slowClosePeer) AcquireDrpcConn(context.Context) (drpc.Conn, error) { return p.conn, nil }

func (p *slowClosePeer) ReleaseDrpcConn(context.Context, drpc.Conn) { p.released.Add(1) }

type ctxStream struct {
	drpc.Stream
	ctx context.Context
}

func (s ctxStream) Context() context.Context { return s.ctx }

func TestAcquireStreamConn_SlowClose(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ended     bool // before NewStream returns it
		streamErr error
	}{
		{name: "stream ends"},
		{name: "stream has ended already", ended: true},
		{name: "stream can't be opened", streamErr: errors.New("failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				streamCtx, endStream := context.WithCancel(context.Background())
				p := &slowClosePeer{conn: &slowCloseConn{
					stream:      ctxStream{ctx: streamCtx},
					streamErr:   tc.streamErr,
					closed:      make(chan struct{}),
					finishClose: make(chan struct{}),
				}}
				if tc.ended {
					endStream()
				}
				conn, err := peer.AcquireStreamConn(context.Background(), p)
				require.NoError(t, err)
				// returns while the close is stalled; waiting for it here is a deadlock
				_, err = conn.NewStream(context.Background(), "", nil)
				require.ErrorIs(t, err, tc.streamErr)
				endStream()

				synctest.Wait()
				assert.Zero(t, p.released.Load(), "sub connection released while it was closing")
				close(p.conn.finishClose)
				synctest.Wait()
				assert.Equal(t, int32(1), p.released.Load(), "releases of the closed sub connection")
			})
		})
	}
}
