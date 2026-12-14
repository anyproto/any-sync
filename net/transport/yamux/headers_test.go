package yamux

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/net/peer"
	"github.com/anyproto/any-sync/net/rpc"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/net/transport"
)

const testHeader = "testHeader"

type headerProvider struct {
	mu    sync.Mutex
	value string
	gen   uint64
}

func (p *headerProvider) set(value string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.value = value
	p.gen++
}

func (p *headerProvider) ProtoHeaders(string) (map[string][]byte, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string][]byte{testHeader: []byte(p.value)}, p.gen
}

// serveCtrl keeps the context of every sub conn a peer serves.
type serveCtrl struct {
	served chan context.Context
	done   chan struct{}
}

func (c *serveCtrl) ServeConn(ctx context.Context, _ net.Conn) error {
	c.served <- ctx
	<-c.done
	return nil
}

func (c *serveCtrl) DrpcConfig() rpc.Config {
	return rpc.Config{Stream: rpc.StreamConfig{MaxMsgSizeMb: 1}}
}

// A dialing peer sends its headers with the first sub conn of a generation. The accepting
// peer has them in the context of every request, the ones already running included.
func TestYamuxTransport_ProtoHeaders(t *testing.T) {
	fxS := newFixture(t)
	defer fxS.finish(t)
	fxC := newFixture(t)
	defer fxC.finish(t)

	provider := &headerProvider{}
	provider.set("v1")
	fxC.a.MustComponent(secureservice.CName).(secureservice.SecureService).SetHeaderProvider(provider)

	mcC, err := fxC.Dial(ctx, fxS.addr)
	require.NoError(t, err)
	var mcS transport.MultiConn
	select {
	case mcS = <-fxS.accepter.mcs:
	case <-time.After(5 * time.Second):
		require.Fail(t, "no accepted connection")
	}

	ctrl := &serveCtrl{served: make(chan context.Context, 10), done: make(chan struct{})}
	defer close(ctrl.done)
	server, err := peer.NewPeer(mcS, ctrl)
	require.NoError(t, err)
	defer server.Close()
	client, err := peer.NewPeer(mcC, ctrl)
	require.NoError(t, err)
	defer client.Close()

	served := func() context.Context {
		select {
		case sctx := <-ctrl.served:
			return sctx
		case <-time.After(5 * time.Second):
			require.Fail(t, "no served sub conn")
			return nil
		}
	}
	header := func(sctx context.Context) string {
		val, _ := peer.CtxHeader(sctx, testHeader)
		return string(val)
	}

	first, err := client.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	firstCtx := served()
	// the handshake has returned on the dialing side, so the headers are in place
	assert.Equal(t, "v1", header(firstCtx))
	firstGen := peer.CtxPeerHeaders(firstCtx).Gen()

	_, err = client.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	secondCtx := served()
	assert.Equal(t, "v1", header(secondCtx))
	assert.Equal(t, firstGen, peer.CtxPeerHeaders(secondCtx).Gen(), "a sub conn of the same generation sends nothing")

	// an idle sub conn is there, the new generation still goes out
	client.ReleaseDrpcConn(ctx, first)
	provider.set("v2")
	_, err = client.AcquireDrpcConn(ctx)
	require.NoError(t, err)
	thirdCtx := served()
	for _, sctx := range []context.Context{firstCtx, secondCtx, thirdCtx} {
		assert.Equal(t, "v2", header(sctx))
		assert.Greater(t, peer.CtxPeerHeaders(sctx).Gen(), firstGen)
	}

	// the accepting peer has no provider and sends nothing back
	_, ok := peer.CtxHeader(client.Context(), testHeader)
	assert.False(t, ok)
	assert.Nil(t, peer.CtxHeaderProvider(server.Context()))
}
