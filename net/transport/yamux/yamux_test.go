package yamux

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/net/secureservice"
	"github.com/anyproto/any-sync/net/transport"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/nodeconf/mock_nodeconf"
	"github.com/anyproto/any-sync/testutil/accounttest"
	"github.com/anyproto/any-sync/testutil/testnodeconf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

var ctx = context.Background()

func TestYamuxTransport_Dial(t *testing.T) {
	fxS := newFixture(t)
	defer fxS.finish(t)
	fxC := newFixture(t)
	defer fxC.finish(t)

	mcC, err := fxC.Dial(ctx, fxS.addr)
	require.NoError(t, err)
	var mcS transport.MultiConn
	select {
	case mcS = <-fxS.accepter.mcs:
	case <-time.After(time.Second * 5):
		require.True(t, false, "timeout")
	}

	var (
		sData     string
		acceptErr error
		copyErr   error
		done      = make(chan struct{})
	)

	go func() {
		defer close(done)
		conn, serr := mcS.Accept()
		if serr != nil {
			acceptErr = serr
			return
		}
		buf := bytes.NewBuffer(nil)
		_, copyErr = io.Copy(buf, conn)
		sData = buf.String()
		return
	}()

	conn, err := mcC.Open(ctx)
	require.NoError(t, err)
	data := "some data"
	_, err = conn.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	<-done

	assert.NoError(t, acceptErr)
	assert.Equal(t, data, sData)
	assert.NoError(t, copyErr)
}

func TestYamuxTransport_CloseStalledPeer(t *testing.T) {
	fxS := newFixture(t)
	defer fxS.finish(t)
	fxC := newFixture(t)
	defer fxC.finish(t)

	rawLis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	release := make(chan struct{})
	defer close(release)
	sLis := &stallListener{Listener: rawLis, release: release, conns: make(chan *stallConn, 1)}
	fxS.AddListener(sLis)

	mcC, err := fxC.Dial(ctx, rawLis.Addr().String())
	require.NoError(t, err)
	defer mcC.Close()

	var mcS transport.MultiConn
	select {
	case mcS = <-fxS.accepter.mcs:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "accept timeout")
	}
	sc := <-sLis.conns

	accepted := make(chan net.Conn, 1)
	go func() {
		s, serr := mcS.Accept()
		if serr == nil {
			accepted <- s
		}
	}()
	c, err := mcC.Open(ctx)
	require.NoError(t, err)
	defer c.Close()
	_, err = c.Write([]byte("x"))
	require.NoError(t, err)
	s := <-accepted
	_, err = io.ReadFull(s, make([]byte, 1))
	require.NoError(t, err)

	readDone := make(chan error, 1)
	go func() {
		_, rerr := s.Read(make([]byte, 16))
		readDone <- rerr
	}()
	time.Sleep(20 * time.Millisecond)

	// any write on the underlying socket blocks until release; Close must bypass it
	sc.stalled.Store(true)
	closed := make(chan error, 1)
	go func() { closed <- mcS.Close() }()
	select {
	case cerr := <-closed:
		require.NoError(t, cerr)
	case <-time.After(500 * time.Millisecond):
		require.FailNow(t, "Close blocked on a stalled peer")
	}
	select {
	case rerr := <-readDone:
		assert.Equal(t, io.EOF, rerr)
	case <-time.After(time.Second):
		require.FailNow(t, "stream reader did not unblock on close")
	}
}

func TestYamuxTransport_DialSendsServerName(t *testing.T) {
	fxC := newFixture(t)
	defer fxC.finish(t)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer lis.Close()
	serverNameCh := make(chan string, 1)
	go func() {
		conn, aerr := lis.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		_ = tls.Server(conn, &tls.Config{
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				serverNameCh <- hello.ServerName
				return nil, errors.New("hello captured")
			},
		}).Handshake()
	}()

	_, port, err := net.SplitHostPort(lis.Addr().String())
	require.NoError(t, err)
	_, err = fxC.Dial(ctx, net.JoinHostPort("localhost", port))
	require.Error(t, err)
	select {
	case serverName := <-serverNameCh:
		assert.Equal(t, "localhost", serverName)
	case <-time.After(time.Second * 5):
		t.Fatal("no ClientHello received")
	}
}

func TestYamuxTransport_BytesCounters(t *testing.T) {
	fxS := newFixture(t)
	defer fxS.finish(t)
	fxC := newFixture(t)
	defer fxC.finish(t)

	mcC, err := fxC.Dial(ctx, fxS.addr)
	require.NoError(t, err)
	var mcS transport.MultiConn
	select {
	case mcS = <-fxS.accepter.mcs:
	case <-time.After(time.Second * 5):
		t.Fatal("accept timeout")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, serr := mcS.Accept()
		require.NoError(t, serr)
		buf := bytes.NewBuffer(nil)
		_, _ = io.Copy(buf, conn)
	}()

	conn, err := mcC.Open(ctx)
	require.NoError(t, err)
	payload := bytes.Repeat([]byte("x"), 4096)
	_, err = conn.Write(payload)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	<-done

	// allow yamux session goroutine to flush counters
	assert.Eventually(t, func() bool {
		return mcC.BytesWritten() >= int64(len(payload)) &&
			mcS.BytesRead() >= int64(len(payload))
	}, time.Second*2, time.Millisecond*20,
		"client wrote=%d server read=%d (payload=%d)",
		mcC.BytesWritten(), mcS.BytesRead(), len(payload))
}

// no deadline - 69100 rps
// common write deadline - 66700 rps
// subconn write deadline - 67100 rps
func TestWriteBenchReuse(t *testing.T) {
	t.Skip()
	var (
		numSubConn = 10
		numWrites  = 10000
	)

	fxS := newFixture(t)
	defer fxS.finish(t)
	fxC := newFixture(t)
	defer fxC.finish(t)

	mcC, err := fxC.Dial(ctx, fxS.addr)
	require.NoError(t, err)
	mcS := <-fxS.accepter.mcs

	go func() {
		for i := 0; i < numSubConn; i++ {
			conn, err := mcS.Accept()
			require.NoError(t, err)
			go func(sc net.Conn) {
				var b = make([]byte, 1024)
				for {
					n, _ := sc.Read(b)
					if n > 0 {
						sc.Write(b[:n])
					} else {
						break
					}
				}
			}(conn)
		}
	}()

	var wg sync.WaitGroup
	wg.Add(numSubConn)
	st := time.Now()
	for i := 0; i < numSubConn; i++ {
		conn, err := mcC.Open(ctx)
		require.NoError(t, err)
		go func(sc net.Conn) {
			defer sc.Close()
			defer wg.Done()
			for j := 0; j < numWrites; j++ {
				var b = []byte("some data some data some data some data some data some data some data some data some data")
				sc.Write(b)
				sc.Read(b)
			}
		}(conn)
	}
	wg.Wait()
	dur := time.Since(st)
	t.Logf("%.2f req per sec", float64(numWrites*numSubConn)/dur.Seconds())
}

func TestWriteBenchNew(t *testing.T) {
	t.Skip()
	var (
		numSubConn = 10
		numWrites  = 10000
	)

	fxS := newFixture(t)
	defer fxS.finish(t)
	fxC := newFixture(t)
	defer fxC.finish(t)

	mcC, err := fxC.Dial(ctx, fxS.addr)
	require.NoError(t, err)
	mcS := <-fxS.accepter.mcs

	go func() {
		for i := 0; i < numSubConn; i++ {
			require.NoError(t, err)
			go func() {
				var b = make([]byte, 1024)
				for {
					conn, _ := mcS.Accept()
					n, _ := conn.Read(b)
					if n > 0 {
						conn.Write(b[:n])
					} else {
						_ = conn.Close()
						break
					}
					conn.Close()
				}
			}()
		}
	}()

	var wg sync.WaitGroup
	wg.Add(numSubConn)
	st := time.Now()
	for i := 0; i < numSubConn; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < numWrites; j++ {
				sc, err := mcC.Open(ctx)
				require.NoError(t, err)
				var b = []byte("some data some data some data some data some data some data some data some data some data")
				sc.Write(b)
				sc.Read(b)
				sc.Close()
			}
		}()
	}
	wg.Wait()
	dur := time.Since(st)
	t.Logf("%.2f req per sec", float64(numWrites*numSubConn)/dur.Seconds())
}

type fixture struct {
	*yamuxTransport
	a            *app.App
	ctrl         *gomock.Controller
	mockNodeConf *mock_nodeconf.MockService
	acc          *accounttest.AccountTestService
	accepter     *testAccepter
	addr         string
}

func (fx *fixture) finish(t *testing.T) {
	require.NoError(t, fx.a.Close(ctx))
	fx.ctrl.Finish()
}

func newFixture(t *testing.T) *fixture {
	fx := &fixture{
		yamuxTransport: New().(*yamuxTransport),
		ctrl:           gomock.NewController(t),
		acc:            &accounttest.AccountTestService{},
		accepter:       &testAccepter{mcs: make(chan transport.MultiConn, 100)},
		a:              new(app.App),
	}

	fx.mockNodeConf = mock_nodeconf.NewMockService(fx.ctrl)
	fx.mockNodeConf.EXPECT().Init(gomock.Any())
	fx.mockNodeConf.EXPECT().Name().Return(nodeconf.CName).AnyTimes()
	fx.mockNodeConf.EXPECT().Run(ctx)
	fx.mockNodeConf.EXPECT().Close(ctx)
	fx.mockNodeConf.EXPECT().NodeTypes(gomock.Any()).Return([]nodeconf.NodeType{nodeconf.NodeTypeTree}).AnyTimes()
	fx.a.Register(fx.acc).Register(newTestConf()).Register(fx.mockNodeConf).Register(secureservice.New()).Register(fx.yamuxTransport).Register(fx.accepter)
	require.NoError(t, fx.a.Start(ctx))
	fx.addr = fx.listeners[0].Addr().String()
	return fx
}

type testConf struct {
	*testnodeconf.Config
}

func (c *testConf) GetYamux() Config {
	return Config{
		ListenAddrs:     []string{"127.0.0.1:0"},
		WriteTimeoutSec: 10,
		DialTimeoutSec:  10,
	}
}

func newTestConf() *testConf {
	return &testConf{testnodeconf.GenNodeConfig(1)}
}

type testAccepter struct {
	err error
	mcs chan transport.MultiConn
}

func (t *testAccepter) Accept(mc transport.MultiConn) (err error) {
	t.mcs <- mc
	return t.err
}

func (t *testAccepter) Init(a *app.App) (err error) {
	a.MustComponent(CName).(transport.Transport).SetAccepter(t)
	return nil
}

func (t *testAccepter) Name() (name string) { return "testAccepter" }

type stallListener struct {
	net.Listener
	release chan struct{}
	conns   chan *stallConn
}

func (l *stallListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	sc := &stallConn{Conn: conn, release: l.release}
	select {
	case l.conns <- sc:
	default:
	}
	return sc, nil
}

type stallConn struct {
	net.Conn
	stalled atomic.Bool
	release chan struct{}
}

func (c *stallConn) Write(p []byte) (int, error) {
	if c.stalled.Load() {
		<-c.release
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

// TestDialContextCancellation tests that canceling the dial context aborts the dial quickly
func TestDialContextCancellation(t *testing.T) {
	fx := newFixture(t)
	defer fx.finish(t)

	// Create a context that we'll cancel immediately
	ctx, cancel := context.WithCancel(context.Background())

	// Use a non-routable address to ensure the connection will hang
	addr := "192.0.2.1:12345" // TEST-NET-1, guaranteed not to be routable

	// Start the dial in a goroutine
	done := make(chan error)
	go func() {
		_, err := fx.Dial(ctx, addr)
		done <- err
	}()

	// Give the dial a moment to start
	time.Sleep(100 * time.Millisecond)

	// Cancel the context
	cancel()

	// The dial should return quickly with an error
	select {
	case err := <-done:
		require.Error(t, err)
		// Check that the error is related to cancellation
		errStr := err.Error()
		assert.True(t,
			strings.Contains(errStr, "context") ||
				strings.Contains(errStr, "canceled") ||
				strings.Contains(errStr, "operation was canceled"),
			"Expected cancellation error, got: %s", errStr)
	case <-time.After(2 * time.Second):
		t.Fatal("Dial did not abort quickly when context was cancelled")
	}
}
