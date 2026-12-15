//go:generate mockgen -destination mock_peer/mock_peer.go github.com/anyproto/any-sync/net/peer Peer
package peer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"storj.io/drpc"
	"storj.io/drpc/drpcconn"
	"storj.io/drpc/drpcerr"
	"storj.io/drpc/drpcmanager"
	"storj.io/drpc/drpcstream"
	"storj.io/drpc/drpcwire"

	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/net/connutil"
	"github.com/anyproto/any-sync/net/rpc"
	"github.com/anyproto/any-sync/net/rpc/encoding"
	"github.com/anyproto/any-sync/net/secureservice/handshake"
	"github.com/anyproto/any-sync/net/secureservice/handshake/handshakeproto"
	"github.com/anyproto/any-sync/net/transport"
)

var log = logger.NewNamed("common.net.peer")

const (
	// headerRefreshTimeout bounds one delivery of headers
	headerRefreshTimeout = 10 * time.Second
	// headerRefreshWait is the most a request waits for a delivery on its way
	headerRefreshWait = 2 * time.Second
	// after a failed delivery the next one waits, twice as long with every failure in a row
	headerRefreshPause    = time.Second
	headerRefreshPauseMax = 5 * time.Minute
	// headerBareAfter is how many handshakes with headers may fail in a row before
	// the sub conns opened during the pause go without them
	headerBareAfter = 3
)

type connCtrl interface {
	ServeConn(ctx context.Context, conn net.Conn) (err error)
	DrpcConfig() rpc.Config
}

func NewPeer(mc transport.MultiConn, ctrl connCtrl) (p Peer, err error) {
	ctx := mc.Context()
	headers := NewPeerHeaders()
	pr := &peer{
		active:         map[*subConn]struct{}{},
		MultiConn:      mc,
		ctx:            CtxWithPeerHeaders(ctx, headers),
		headers:        headers,
		headerProvider: CtxHeaderProvider(ctx),
		headerTimeout:  headerRefreshTimeout,
		headerWait:     headerRefreshWait,
		headerPause:    headerRefreshPause,
		headerOpen:     make(chan struct{}, 1),
		ctrl:           ctrl,
		limiter: limiter{
			// start throttling after 10 sub conns
			startThreshold: 10,
			slowDownStep:   time.Millisecond * 100,
		},
		subConnRelease: make(chan drpc.Conn),
		created:        time.Now(),
		useSnappy:      ctrl.DrpcConfig().Snappy,
	}
	if ttl := CtxTTL(ctx); ttl > 0 {
		pr.SetTTL(ttl)
	}
	pr.acceptCtx, pr.acceptCtxCancel = context.WithCancel(context.Background())
	if pr.id, err = CtxPeerId(ctx); err != nil {
		return
	}
	pr.slowClose = slowCloseWarn
	pr.onSlowClose = func() {
		log.Warn("sub connection close is taking too long", zap.String("peerId", pr.id), zap.Duration("after", pr.slowClose))
	}
	go pr.acceptLoop()
	return pr, nil
}

type Stat struct {
	PeerId         string    `json:"peerId"`
	SubConnections int       `json:"subConnections"`
	Created        time.Time `json:"created"`
	Version        uint32    `json:"version"`
	AliveTimeSecs  float64   `json:"aliveTimeSecs"`
	BytesRead      int64     `json:"bytesRead"`
	BytesWritten   int64     `json:"bytesWritten"`
}

type StatProvider interface {
	ProvideStat() *Stat
}

type Peer interface {
	Id() string
	Context() context.Context

	AcquireDrpcConn(ctx context.Context) (drpc.Conn, error)
	ReleaseDrpcConn(ctx context.Context, conn drpc.Conn)
	DoDrpc(ctx context.Context, do func(conn drpc.Conn) error) error

	IsClosed() bool
	CloseChan() <-chan struct{}

	// SetTTL overrides the default pool ttl
	SetTTL(ttl time.Duration)

	TryClose(objectTTL time.Duration) (res bool, err error)

	ocache.Object
}

type subConn struct {
	encoding.ConnUnblocked
	*connutil.LastUsageConn
	// mc is the connection the sub conn runs over; nil in some tests
	mc transport.MultiConn
	// doomed is set by gc when it takes an active conn away and closes it in
	// the background: the holder must not return it for reuse, even though
	// the close may not have landed yet
	doomed atomic.Bool
	// acquiredAt (unix nanos) is when a caller last took the conn; gc
	// counts it as usage, so a conn that sat idle in the pool is not taken
	// away from the caller that has just acquired it
	acquiredAt atomic.Int64
}

func (s *subConn) Unblocked() <-chan struct{} {
	return s.ConnUnblocked.Unblocked()
}

// idleSince is the later of the last read or write and the last acquisition
func (s *subConn) idleSince() time.Time {
	last := s.LastUsage()
	if at := s.acquiredAt.Load(); at > last.UnixNano() {
		return time.Unix(0, at)
	}
	return last
}

// Invoke reports an RPC cut short by the sub conn closing as
// transport.ErrConnClosed (see connLost)
func (s *subConn) Invoke(ctx context.Context, rpc string, enc drpc.Encoding, in, out drpc.Message) error {
	return s.connLost(ctx, s.ConnUnblocked.Invoke(ctx, rpc, enc, in, out))
}

// NewStream reports a stream refused because the sub conn closed as
// transport.ErrConnClosed (see connLost), and so does the returned stream
// for a send or receive cut short the same way
func (s *subConn) NewStream(ctx context.Context, rpc string, enc drpc.Encoding) (drpc.Stream, error) {
	stream, err := s.ConnUnblocked.NewStream(ctx, rpc, enc)
	if err != nil {
		return nil, s.connLost(ctx, err)
	}
	return connLostStream{Stream: stream, sc: s, ctx: ctx}, nil
}

// connLostStream passes a stream's errors through its sub conn's connLost,
// judged against the ctx the caller opened the stream with
type connLostStream struct {
	drpc.Stream
	sc  *subConn
	ctx context.Context
}

func (s connLostStream) MsgSend(msg drpc.Message, enc drpc.Encoding) error {
	return s.sc.connLost(s.ctx, s.Stream.MsgSend(msg, enc))
}

func (s connLostStream) MsgRecv(msg drpc.Message, enc drpc.Encoding) error {
	return s.sc.connLost(s.ctx, s.Stream.MsgRecv(msg, enc))
}

func (s connLostStream) CloseSend() error {
	return s.sc.connLost(s.ctx, s.Stream.CloseSend())
}

// RawWrite forwards the encoding layer's raw write
func (s connLostStream) RawWrite(kind drpcwire.Kind, data []byte) error {
	rw, ok := s.Stream.(interface {
		RawWrite(kind drpcwire.Kind, data []byte) error
	})
	if !ok {
		return fmt.Errorf("stream does not support raw writes")
	}
	return s.sc.connLost(s.ctx, rw.RawWrite(kind, data))
}

// connLost reports an error that says the sub conn ended under the caller,
// returned while this sub conn is closed or doomed, as
// transport.ErrConnClosed: the RPC ended because the sub conn did, whether
// the whole connection died, the remote ended just this sub stream on a live
// session, or gc or a release closed it here. drpc shows such an end as
// context.Canceled (its stand-in for a transport io.EOF), as a "manager
// closed" or drpc.ClosedError, or as a transport error matching
// net.ErrClosed; callers must be able to tell those from their own
// cancellation. Every other error is returned untouched, even on a closed sub
// conn: a plain io.EOF (the server ended the stream normally; callers compare
// it with ==), a reply carrying a drpc error code, any application error.
// context.Canceled is kept out of the error chain on purpose; other causes
// stay reachable.
func (s *subConn) connLost(ctx context.Context, err error) error {
	if err == nil || err == io.EOF || ctx.Err() != nil || drpcerr.Code(err) != 0 || !subConnEnded(err) {
		return err
	}
	select {
	case <-s.Closed():
	default:
		if !s.doomed.Load() && (s.mc == nil || !s.mc.IsClosed()) {
			return err
		}
	}
	if errors.Is(err, context.Canceled) {
		return transport.NewConnClosedError(fmt.Errorf("rpc ended by the sub conn closing: %v", err))
	}
	return transport.NewConnClosedError(err)
}

// drpcManagerClosed is the name of drpc's (unexported) error class for a
// terminated manager
const drpcManagerClosed = "manager closed"

// subConnEnded reports whether err is how drpc or the transport report the
// sub conn ending
func subConnEnded(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, net.ErrClosed) || drpc.ClosedError.Has(err) {
		return true
	}
	var named interface{ Name() (string, bool) }
	if errors.As(err, &named) {
		if name, ok := named.Name(); ok && name == drpcManagerClosed {
			return true
		}
	}
	return false
}

type peer struct {
	id string

	ctrl connCtrl

	// drpc conn pool
	// outgoing
	inactive         []*subConn
	active           map[*subConn]struct{}
	subConnRelease   chan drpc.Conn // can send nil
	openingWaitCount atomic.Int32

	incomingCount atomic.Int32
	acceptCtx     context.Context

	acceptCtxCancel context.CancelFunc

	ttl atomic.Uint32

	limiter limiter

	// churnClosing counts background closes of sub conns callers churned
	// through (released unusable, or failed in the handshake) that have not
	// finished yet; the open limiter counts them as sub conns
	churnClosing atomic.Int32
	// slowClose and onSlowClose log a background close that hangs; fields
	// so tests can shorten them
	slowClose   time.Duration
	onSlowClose func()

	mu        sync.Mutex
	created   time.Time
	useSnappy bool

	// ctx is the connection context plus the headers the remote sends
	ctx     context.Context
	headers *PeerHeaders

	// headerProvider is nil for a connection that sends no headers
	headerProvider HeaderProvider
	// sentHeaderGen is the newest generation a handshake has delivered
	sentHeaderGen atomic.Uint64
	// skippedHeaderGen is the newest generation no handshake can carry
	skippedHeaderGen atomic.Uint64
	// headerRefresh is open while a new generation is on its way; under mu
	headerRefresh chan struct{}
	// headerOpen is held while a sub conn that carries headers takes its generation and
	// opens its stream: the remote keeps the headers of the stream it accepted last
	headerOpen chan struct{}
	// headerRetryAt holds deliveries of headerFailedGen back after a failed one; under mu
	headerRetryAt   time.Time
	headerFailedGen uint64
	headerFails     int
	// headerTimeout, headerWait and headerPause are fields so tests can shorten them
	headerTimeout time.Duration
	headerWait    time.Duration
	headerPause   time.Duration

	transport.MultiConn
}

func (p *peer) Id() string {
	return p.id
}

// Context returns the connection context. The headers the remote has sent are in it,
// and they follow later handshakes of the remote.
func (p *peer) Context() context.Context {
	return p.ctx
}

// HeadersSent returns the newest generation of the provider's headers the remote has got.
func (p *peer) HeadersSent() uint64 {
	return p.sentHeaderGen.Load()
}

// pendingHeaders returns the headers the remote has not got yet, generation 0 if it is
// up to date or no handshake can carry them. An empty generation counts as delivered.
func (p *peer) pendingHeaders() (headers map[string][]byte, gen uint64) {
	if p.headerProvider == nil {
		return nil, 0
	}
	headers, gen = p.headerProvider.ProtoHeaders(p.id)
	if gen <= p.sentHeaderGen.Load() || gen <= p.skippedHeaderGen.Load() {
		return nil, 0
	}
	if len(headers) == 0 {
		advance(&p.sentHeaderGen, gen)
		return nil, 0
	}
	if !handshake.HeadersFit(headers) {
		log.Warn("proto handshake headers are too large, not sent", zap.String("peerId", p.id), zap.Int("count", len(headers)))
		advance(&p.skippedHeaderGen, gen)
		return nil, 0
	}
	return headers, gen
}

// awaitHeaders gives the remote the current headers before the caller takes a sub conn,
// as far as that is possible. Call it under mu. With handled it returns with mu released
// and the caller starts over. The first caller starts the delivery, which goes on without
// it. No call waits for deliveries longer than headerWait, counted from its first wait
// in until: after that, and after a failed delivery, it goes on with the headers the
// remote has.
func (p *peer) awaitHeaders(ctx context.Context, gen uint64, until *time.Time) (handled bool, err error) {
	if gen <= p.sentHeaderGen.Load() {
		return false, nil
	}
	refresh := p.headerRefresh
	if refresh == nil {
		// the pause is for the generation that failed: a newer one is tried at once
		if gen <= p.headerFailedGen && time.Now().Before(p.headerRetryAt) {
			return false, nil
		}
		refresh = make(chan struct{})
		p.headerRefresh = refresh
		go p.deliverHeaders(context.WithoutCancel(ctx), gen, refresh)
	}
	if until.IsZero() {
		*until = time.Now().Add(p.headerWait)
	}
	left := time.Until(*until)
	if left <= 0 {
		return false, nil
	}
	p.mu.Unlock()
	wait := time.NewTimer(left)
	defer wait.Stop()
	select {
	case <-refresh:
		return true, nil
	case <-ctx.Done():
		return true, ctx.Err()
	case <-wait.C:
		p.mu.Lock()
		return false, nil
	}
}

// deliverHeaders opens a sub conn whose handshake carries the pending headers and puts it
// into the pool. An idle or a handed-over sub conn would skip the handshake. One more
// sub conn per generation is not worth the opening throttle. The delivery has its own
// time: a failure tells of the remote, whatever the callers do meanwhile.
func (p *peer) deliverHeaders(ctx context.Context, gen uint64, refresh chan struct{}) {
	p.openingWaitCount.Add(1)
	ctx, cancel := context.WithTimeout(ctx, p.headerTimeout)
	conn, _, err := p.openDrpcConn(ctx, true)
	cancel()
	p.openingWaitCount.Add(-1)

	p.mu.Lock()
	if err == nil {
		p.headerFails = 0
		p.inactive = append(p.inactive, conn)
	} else {
		p.headerFailedGen = gen
		p.headerRetryAt = time.Now().Add(min(p.headerPause<<min(p.headerFails, 16), headerRefreshPauseMax))
		p.headerFails++
	}
	p.headerRefresh = nil
	p.mu.Unlock()
	close(refresh)
	if err != nil {
		log.Info("proto handshake headers are not delivered", zap.String("peerId", p.id), zap.Error(err))
		return
	}
	select {
	case p.subConnRelease <- nil:
		// a caller that waits out the opening throttle takes the sub conn from the pool
	default:
	}
}

func (p *peer) AcquireDrpcConn(ctx context.Context) (drpc.Conn, error) {
	// one throttling deadline for the whole call: a retry may shorten the
	// wait, never push it back, or steady wake-ups would starve the caller
	var deadline time.Time
	// and one limit for the waits for header deliveries
	var headersUntil time.Time
	for {
		conn, retry, err := p.acquireDrpcConn(ctx, &deadline, &headersUntil)
		if !retry {
			return conn, err
		}
	}
}

// acquireDrpcConn makes one acquisition attempt; retry means start over with
// a fresh look at the pool and the limiter wait recomputed (see deadline)
func (p *peer) acquireDrpcConn(ctx context.Context, deadline, headersUntil *time.Time) (conn drpc.Conn, retry bool, err error) {
	if p.IsClosed() {
		return nil, false, transport.ErrConnClosed
	}
	// the provider is asked outside the lock
	_, headerGen := p.pendingHeaders()
	p.mu.Lock()
	if handled, err := p.awaitHeaders(ctx, headerGen, headersUntil); handled {
		// start over: the headers are delivered, or the pool serves without them
		return nil, err == nil, err
	}
	if len(p.inactive) == 0 {
		// released conns still closing in the background count too, so
		// that closing them off the releasing callers' path does not bypass
		// the throttling
		var wait <-chan time.Time
		if delay := p.limiter.delay(len(p.active) + int(p.openingWaitCount.Load()) + int(p.churnClosing.Load())); delay > 0 {
			if until := time.Now().Add(delay); deadline.IsZero() || until.Before(*deadline) {
				*deadline = until
			}
			timer := time.NewTimer(time.Until(*deadline))
			defer timer.Stop()
			wait = timer.C
		}
		p.openingWaitCount.Add(1)
		defer p.openingWaitCount.Add(-1)
		// a sub conn opened while a delivery is paused carries the headers too, so one
		// lost handshake costs no pause. A request fails with a handshake that fails;
		// after headerBareAfter of them in a row the sub conns go without the headers.
		withHeaders := p.headerFails < headerBareAfter
		p.mu.Unlock()
		if wait != nil {
			// throttle new connection opening
			select {
			case <-ctx.Done():
				return nil, false, ctx.Err()
			case dconn := <-p.subConnRelease:
				// nil conn means connection was closed, used to wake up AcquireDrpcConn
				if dconn != nil && p.claimHandoff(dconn) {
					return dconn, false, nil
				}
				// The released conn was closed, or gc doomed it on the way.
				// Its close may still be running, so opening right away
				// would bypass the throttling: start over, which picks up an
				// inactive conn or waits out the (never later) deadline.
				return nil, true, nil
			case <-wait:
			}
		}
		dconn, carried, err := p.openDrpcConn(ctx, withHeaders)
		p.mu.Lock()
		if carried {
			switch {
			case err == nil:
				p.headerFails = 0
			case ctx.Err() == nil:
				p.headerFails++
			}
		}
		if err != nil {
			p.mu.Unlock()
			return nil, false, err
		}
		p.inactive = append(p.inactive, dconn)
	}
	idx := len(p.inactive) - 1
	res := p.inactive[idx]
	p.inactive = p.inactive[:idx]
	select {
	case <-res.Closed():
		p.mu.Unlock()
		return nil, true, nil
	default:
	}
	// never doomed: gc dooms active conns only, and ReleaseDrpcConn
	// re-checks the flag under p.mu before re-pooling
	res.acquiredAt.Store(time.Now().UnixNano())
	p.active[res] = struct{}{}
	p.mu.Unlock()
	return res, false, nil
}

// claimHandoff takes a conn a releaser handed over directly. The check runs
// under p.mu, where gc dooms conns: one doomed on the way is refused, and the
// claimed one counts as just used, so a gc right after does not take it.
func (p *peer) claimHandoff(conn drpc.Conn) bool {
	sc, ok := conn.(*subConn)
	if !ok {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if sc.doomed.Load() {
		return false
	}
	sc.acquiredAt.Store(time.Now().UnixNano())
	return true
}

func isDoomed(conn drpc.Conn) bool {
	sc, ok := conn.(*subConn)
	return ok && sc.doomed.Load()
}

// ReleaseDrpcConn releases the connection back to the pool.
// you should pass the same ctx you passed to AcquireDrpcConn
func (p *peer) ReleaseDrpcConn(ctx context.Context, conn drpc.Conn) {
	var closed bool
	if isDoomed(conn) {
		// gc has taken it out of active and owns its close
		closed = true
	} else {
		closed = p.checkReleased(ctx, conn)
	}

	if !closed {
		select {
		case p.subConnRelease <- conn:
			// shortcut to send a reusable connection
			return
		default:
		}
	}

	sc, ok := conn.(*subConn)
	if !ok {
		return
	}

	p.mu.Lock()

	if _, ok = p.active[sc]; ok {
		delete(p.active, sc)
	}

	if !closed && sc.doomed.Load() {
		// gc doomed it after the check above; doomed is set under p.mu, so
		// this re-check is final
		closed = true
	}
	if !closed {
		// put it back into the pool
		p.inactive = append(p.inactive, sc)
	}
	p.mu.Unlock()

	if closed {
		select {
		case p.subConnRelease <- nil:
			// wake up the waiting AcquireDrpcConn
			// it will take the next one from the inactive pool
			return
		default:
		}
	}
}

// checkReleased reports whether a released conn is closed or must not be
// reused; a conn that must not is closed in the background
func (p *peer) checkReleased(ctx context.Context, conn drpc.Conn) (closed bool) {
	select {
	case <-conn.Closed():
		closed = true
	case <-ctx.Done():
		// in case ctx is closed the connection may be not yet closed because of the signal logic in the drpc manager
		// but, we want to shortcut to avoid race conditions: the conn is never reused, and it is closed in the
		// background, since a drpc close waits for its reader and the transport and the caller is past its deadline
		select {
		case <-conn.Closed():
			// both were ready: nothing left to close
		default:
			p.closeAsync(conn, true)
		}
		closed = true
	default:
		if connCasted, ok := conn.(encoding.ConnUnblocked); ok {
			select {
			case <-conn.Closed():
				closed = true
			case <-connCasted.Unblocked():
				// semi-safe to reuse this connection
				// it may be still a chance that connection will be closed in next milliseconds
				// but this is a trade-off for performance
			case <-time.After(time.Second / 5):
				// means the connection has some unfinished work,
				// e.g. not fully read stream
				// we cannot reuse this connection so let's close it
				p.closeAsync(conn, true)
				closed = true
			}
		} else {
			// By construction, conns returned from AcquireDrpcConn are *subConn
			// which embeds encoding.ConnUnblocked. Reaching this branch means
			// the caller passed a foreign conn; close it defensively instead
			// of crashing the process.
			log.Warn("released conn does not implement encoding.ConnUnblocked, closing", zap.String("peerId", p.id))
			p.closeAsync(conn, true)
			closed = true
		}
	}
	return closed
}

func (p *peer) DoDrpc(ctx context.Context, do func(conn drpc.Conn) error) error {
	conn, err := p.AcquireDrpcConn(ctx)
	if err != nil {
		log.Debug("DoDrpc failed to acquire connection", zap.String("peerId", p.id), zap.Error(err))
		return err
	}
	err = do(conn)
	defer p.ReleaseDrpcConn(ctx, conn)
	return err
}

var defaultHandshakeProto = &handshakeproto.Proto{
	Proto:     handshakeproto.ProtoType_DRPC,
	Encodings: []handshakeproto.Encoding{handshakeproto.Encoding_Snappy, handshakeproto.Encoding_None},
}

// openDrpcConn opens a sub conn. With withHeaders its handshake carries the headers the
// remote has not got yet, if there are any; carried tells whether it did.
func (p *peer) openDrpcConn(ctx context.Context, withHeaders bool) (sc *subConn, carried bool, err error) {
	localProto := defaultHandshakeProto
	var (
		sentGen uint64
		conn    net.Conn
	)
	if withHeaders {
		// streams that carry headers open in the order of their generations
		select {
		case p.headerOpen <- struct{}{}:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		if headers, gen := p.pendingHeaders(); gen != 0 {
			localProto = &handshakeproto.Proto{
				Proto:     defaultHandshakeProto.Proto,
				Encodings: defaultHandshakeProto.Encodings,
				Headers:   headers,
			}
			sentGen = gen
			conn, err = p.Open(ctx)
		}
		<-p.headerOpen
	}
	carried = sentGen != 0
	if !carried {
		conn, err = p.Open(ctx)
	}
	if err != nil {
		return nil, carried, err
	}
	lastUsageConn := connutil.NewLastUsageConn(conn)
	// on any error the handshake hands the stream over once, to be closed in
	// the background: on a stalled transport the close blocks
	proto, err := handshake.OutgoingProtoHandshakeWithCloser(ctx, lastUsageConn, localProto, p.closeSubConn)
	if err != nil {
		return nil, carried, err
	}
	if sentGen != 0 {
		// only now has the remote got them; a newer generation delivered meanwhile stays
		advance(&p.sentHeaderGen, sentGen)
	}
	bufSize := p.ctrl.DrpcConfig().Stream.MaxMsgSizeMb * (1 << 20)
	drpcConn := drpcconn.NewWithOptions(lastUsageConn, drpcconn.Options{
		Manager: drpcmanager.Options{
			Reader: drpcwire.ReaderOptions{MaximumBufferSize: bufSize},
			Stream: drpcstream.Options{MaximumBufferSize: bufSize},
		},
	})
	isSnappy := slices.Contains(proto.Encodings, handshakeproto.Encoding_Snappy)
	return &subConn{
		ConnUnblocked: encoding.WrapConnEncoding(drpcConn, isSnappy),
		LastUsageConn: lastUsageConn,
		mc:            p.MultiConn,
	}, carried, nil
}

func (p *peer) closeSubConn(conn net.Conn) {
	// counted: one per failed open, so a peer whose handshakes keep failing
	// on a stalled transport opens ever more slowly
	p.closeAsync(conn, true)
}

// slowCloseWarn is how long a background close may run before it is logged.
// It is above the default transport bounds; with a yamux WriteTimeoutSec of
// a minute or more a legitimate close can reach it, which only logs.
const slowCloseWarn = time.Minute

// closeAsync closes c off the caller's path, one goroutine per close.
// Closing a drpc conn waits for its reader, stream manager and transport,
// and a yamux stream close sends a FIN under a write timeout, so on a
// stalled connection a synchronous close turns a caller's expired deadline
// into a long hang.
//
// The goroutines are not capped but self-limited by the open limiter. Each
// close is bounded by the transport (yamux StreamCloseTimeout and
// ConnectionWriteTimeout, both WriteTimeoutSec and never 0; QUIC, iroh and
// webtransport closes do not block), and every close comes from a sub conn
// this peer opened. counted marks a close of a conn a caller churned through
// (ReleaseDrpcConn of an unusable conn, or a failed handshake): the open
// limiter counts those like sub conns, so with closes of duration T in flight
// the number settles around 10+sqrt(10*T), T in seconds, instead of growing
// with the callers' rate. Closes from gc are not counted: they say nothing about how
// fast callers churn. A close running longer than slowClose is logged once;
// nothing else happens to it.
//
// Nothing waits for these goroutines: peer.Close and pool.Close return while
// they run, and they finish promptly once the connection is closed.
func (p *peer) closeAsync(c io.Closer, counted bool) {
	if counted {
		p.churnClosing.Add(1)
	}
	go func() {
		if counted {
			defer p.churnClosing.Add(-1)
		}
		var timer *time.Timer
		if p.onSlowClose != nil {
			timer = time.AfterFunc(p.slowClose, p.onSlowClose)
		}
		_ = c.Close()
		if timer != nil {
			timer.Stop()
		}
	}()
}

func (p *peer) acceptLoop() {
	var (
		exitErr  error
		accepted uint64
	)
	defer func() {
		if !errors.Is(exitErr, transport.ErrConnClosed) {
			log.Warn("accept error: close connection", zap.Error(exitErr))
			_ = p.MultiConn.Close()
		}
	}()
	for {
		if wait := p.limiter.wait(int(p.incomingCount.Load())); wait != nil {
			select {
			case <-wait:
			case <-p.acceptCtx.Done():
				return
			}
		}
		conn, err := p.Accept()
		if err != nil {
			exitErr = err
			return
		}
		// sub conns are accepted in the order the remote opened them
		accepted++
		order := accepted
		go func() {
			p.incomingCount.Add(1)
			defer p.incomingCount.Add(-1)
			serveErr := p.serve(conn, order)
			if serveErr != io.EOF && !errors.Is(serveErr, transport.ErrConnClosed) {
				log.InfoCtx(p.Context(), "serve connection error", zap.Error(serveErr))
			}
		}()
	}
}

var defaultProtoChecker = handshake.ProtoChecker{
	AllowedProtoTypes: []handshakeproto.ProtoType{
		handshakeproto.ProtoType_DRPC,
	},
	SupportedEncodings: []handshakeproto.Encoding{handshakeproto.Encoding_Snappy, handshakeproto.Encoding_None},
}

var noSnappyProtoChecker = handshake.ProtoChecker{
	AllowedProtoTypes: []handshakeproto.ProtoType{
		handshakeproto.ProtoType_DRPC,
	},
}

// serve runs the handshake of an accepted sub conn and hands it to the server. order is
// the place of the sub conn among the accepted ones: handshakes run side by side, and the
// headers of a sub conn opened earlier never replace those of one opened later.
func (p *peer) serve(conn net.Conn, order uint64) (err error) {
	defer func() {
		_ = conn.Close()
	}()
	hsCtx, cancel := context.WithTimeout(p.Context(), time.Second*20)
	protoChecker := defaultProtoChecker
	if !p.useSnappy {
		protoChecker = noSnappyProtoChecker
	}
	protoChecker.OnHeaders = func(headers map[string][]byte) {
		p.headers.StoreOrdered(headers, order)
	}
	proto, err := handshake.IncomingProtoHandshake(hsCtx, conn, protoChecker)
	if err != nil {
		cancel()
		return
	}
	cancel()
	ctx := p.Context()
	if slices.Contains(proto.Encodings, handshakeproto.Encoding_Snappy) {
		ctx = encoding.CtxWithSnappy(ctx)
	}
	return p.ctrl.ServeConn(ctx, conn)
}

func (p *peer) SetTTL(ttl time.Duration) {
	p.ttl.Store(uint32(ttl.Seconds()))
}

func (p *peer) TryClose(objectTTL time.Duration) (res bool, err error) {
	if ttl := p.ttl.Load(); ttl > 0 {
		objectTTL = time.Duration(ttl) * time.Second
	}
	aliveCount := p.gc(objectTTL)
	log.Debug("peer gc", zap.String("peerId", p.id), zap.Int("aliveCount", aliveCount))
	// a peer without sub conns is closed once it is older than its TTL (at
	// least a minute): a connection held for reachability alone, with a long
	// TTL, must not be dropped every GC pass
	if aliveCount == 0 && p.created.Add(max(objectTTL, time.Minute)).Before(time.Now()) {
		return true, p.Close()
	}
	return false, nil
}

func (p *peer) gc(ttl time.Duration) (aliveCount int) {
	// drpc conn Close blocks until its reader unwinds, which on a stalled stream
	// takes until the yamux stream close timeout: collect the doomed conns and
	// close them in the background after releasing the lock, so a stalled
	// peer does not hold up the GC pass of every other peer
	var toClose []*subConn
	defer func() {
		for _, conn := range toClose {
			p.closeAsync(conn, false)
		}
	}()
	p.mu.Lock()
	defer p.mu.Unlock()
	minLastUsage := time.Now().Add(-ttl)
	var hasClosed bool
	for i, in := range p.inactive {
		select {
		case <-in.Closed():
			p.inactive[i] = nil
			hasClosed = true
		default:
		}
		if in.idleSince().Before(minLastUsage) {
			toClose = append(toClose, in)
			p.inactive[i] = nil
			hasClosed = true
		}
	}
	if hasClosed {
		inactive := p.inactive
		p.inactive = p.inactive[:0]
		for _, in := range inactive {
			if in != nil {
				p.inactive = append(p.inactive, in)
			}
		}
	}
	for act := range p.active {
		select {
		case <-act.Closed():
			delete(p.active, act)
			continue
		default:
		}
		if act.idleSince().Before(minLastUsage) {
			log.Warn("close active connection because no activity", zap.String("peerId", p.id), zap.String("addr", p.Addr()))
			act.doomed.Store(true)
			toClose = append(toClose, act)
			delete(p.active, act)
			continue
		}
	}
	return len(p.active) + len(p.inactive) + int(p.incomingCount.Load())
}

func (p *peer) Close() (err error) {
	log.Debug("peer close", zap.String("peerId", p.id))
	return p.MultiConn.Close()
}

func (p *peer) ProvideStat() *Stat {
	p.mu.Lock()
	defer p.mu.Unlock()
	protoVersion, _ := CtxProtoVersion(p.Context())
	subConnectionsCount := len(p.active)
	return &Stat{
		PeerId:         p.id,
		SubConnections: subConnectionsCount,
		Created:        p.created,
		Version:        protoVersion,
		AliveTimeSecs:  time.Now().Sub(p.created).Seconds(),
		BytesRead:      p.MultiConn.BytesRead(),
		BytesWritten:   p.MultiConn.BytesWritten(),
	}
}

// advance raises dst to val; it never lowers it.
func advance(dst *atomic.Uint64, val uint64) {
	for {
		cur := dst.Load()
		if cur >= val || dst.CompareAndSwap(cur, val) {
			return
		}
	}
}
