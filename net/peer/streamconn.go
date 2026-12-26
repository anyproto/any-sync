package peer

import (
	"context"
	"time"

	"storj.io/drpc"
)

// StreamRetryInterval is for loops that open a stream again when it ends: they may do it at once
// only if they began to open the ended one at least this long ago. A remote that refuses streams
// accepts them first, so it would be asked in a tight loop.
const StreamRetryInterval = 10 * time.Second

// AcquireStreamConn takes a sub connection of p for one long-lived stream. The caller must open
// the stream right away and close it in the end, even if the remote has ended it: until then it
// is half open. The sub connection is closed and released when the stream is over or can't be
// opened. Otherwise it would count as taken for as long as the peer is in use, and each one over
// ten delays every new one to that peer by 100 ms. A caller that opens ended streams again needs
// its own delay, see StreamRetryInterval.
func AcquireStreamConn(ctx context.Context, p Peer) (drpc.Conn, error) {
	conn, err := p.AcquireDrpcConn(ctx)
	if err != nil {
		return nil, err
	}
	return streamConn{Conn: conn, release: func() {
		// closed first, so that it isn't reused: the remote serves no other call on it until
		// its handler of the ended stream returns, and that handler can be busy for long
		_ = conn.Close()
		p.ReleaseDrpcConn(ctx, conn)
	}}, nil
}

type streamConn struct {
	drpc.Conn
	release func()
}

func (c streamConn) NewStream(ctx context.Context, rpc string, enc drpc.Encoding) (drpc.Stream, error) {
	stream, err := c.Conn.NewStream(ctx, rpc, enc)
	if err != nil {
		// closing can block on a stalled transport
		go c.release()
		return nil, err
	}
	// the context is done when the stream has ended and its last read and write are over
	context.AfterFunc(stream.Context(), c.release)
	return stream, nil
}
