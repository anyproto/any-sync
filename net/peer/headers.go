package peer

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
)

// HeaderProvider supplies the headers a peer sends in its proto handshakes.
type HeaderProvider interface {
	// ProtoHeaders returns the headers for the remote peer and their generation. A
	// connection sends each generation once, with a new sub conn, and requests wait for
	// it. A generation that is not above the last one sent, and one without headers,
	// sends nothing: the remote keeps what it has. Every request asks, so the call must
	// be cheap. The peer does not change the map, and the provider does not change it
	// or its values once it has returned them.
	ProtoHeaders(peerId string) (headers map[string][]byte, gen uint64)
}

// HeaderSender is the part of a connection that tells which headers the remote has got.
// A caller that needs an answer of the remote to follow from the current headers checks
// it once it holds a sub conn: a failed delivery leaves requests on the headers before.
type HeaderSender interface {
	// HeadersSent returns the newest generation of the provider's headers that a
	// handshake of the connection has delivered or that had none to deliver, 0 if none.
	HeadersSent() uint64
}

// headersGen numbers every received set across the process, so a generation
// names one set of one connection.
var headersGen atomic.Uint64

// Headers is one set of proto-handshake headers received from a peer. It never changes.
type Headers struct {
	values map[string][]byte
	memo   sync.Map
	gen    uint64
	// order places the set among the sets of its connection
	order uint64
}

// Get returns the value of a header. The caller must not change it.
func (h *Headers) Get(key string) (val []byte, ok bool) {
	if h == nil {
		return nil, false
	}
	val, ok = h.values[key]
	return
}

// Gen returns the process-wide generation of the set.
func (h *Headers) Gen() uint64 {
	if h == nil {
		return 0
	}
	return h.gen
}

// Memo returns what compute made of the header on the first call for this set.
// A value that is costly to check is checked once per set, however many requests ask.
// The first compute stands for every later call with the key: a header has one consumer.
func (h *Headers) Memo(key string, compute func(val []byte) any) any {
	if h == nil {
		return compute(nil)
	}
	entry, ok := h.memo.Load(key)
	if !ok {
		entry, _ = h.memo.LoadOrStore(key, &headerMemo{})
	}
	m := entry.(*headerMemo)
	m.once.Do(func() {
		m.val = compute(h.values[key])
	})
	return m.val
}

type headerMemo struct {
	val  any
	once sync.Once
}

// PeerHeaders holds the latest headers a peer has sent on one connection.
type PeerHeaders struct {
	cur atomic.Pointer[Headers]
}

// NewPeerHeaders creates an empty holder.
func NewPeerHeaders() *PeerHeaders {
	return &PeerHeaders{}
}

// Store replaces the held set with a copy of headers. An empty set changes nothing:
// a handshake without headers repeats the generation the peer has sent before.
func (h *PeerHeaders) Store(headers map[string][]byte) {
	h.store(headers, 0, false)
}

// StoreOrdered is Store for sets that can arrive out of order: a set whose order is
// below the order of the held one is dropped.
func (h *PeerHeaders) StoreOrdered(headers map[string][]byte, order uint64) {
	h.store(headers, order, true)
}

func (h *PeerHeaders) store(headers map[string][]byte, order uint64, ordered bool) {
	if len(headers) == 0 {
		return
	}
	values := make(map[string][]byte, len(headers))
	for k, v := range headers {
		values[k] = slices.Clone(v)
	}
	set := &Headers{values: values, gen: headersGen.Add(1), order: order}
	for {
		cur := h.cur.Load()
		if cur != nil {
			switch {
			case !ordered:
				set.order = cur.order
			case cur.order > order:
				return
			}
		}
		if h.cur.CompareAndSwap(cur, set) {
			return
		}
	}
}

// Load returns the held set, nil if the peer has sent none.
func (h *PeerHeaders) Load() *Headers {
	return h.cur.Load()
}

// CtxWithPeerHeaders attaches the holder of a connection to its context.
func CtxWithPeerHeaders(ctx context.Context, h *PeerHeaders) context.Context {
	return context.WithValue(ctx, contextKeyHeaders, h)
}

// CtxWithHeaders attaches a fixed set of headers to ctx.
func CtxWithHeaders(ctx context.Context, headers map[string][]byte) context.Context {
	h := NewPeerHeaders()
	h.Store(headers)
	return CtxWithPeerHeaders(ctx, h)
}

// CtxPeerHeaders returns the headers the peer behind ctx has sent last, nil if none.
// The result follows the connection: a later handshake of the peer replaces it.
func CtxPeerHeaders(ctx context.Context) *Headers {
	h, _ := ctx.Value(contextKeyHeaders).(*PeerHeaders)
	if h == nil {
		return nil
	}
	return h.Load()
}

// CtxHeader returns one header the peer behind ctx has sent. The caller must not change it.
func CtxHeader(ctx context.Context, key string) (val []byte, ok bool) {
	return CtxPeerHeaders(ctx).Get(key)
}

// CtxWithHeaderProvider attaches the provider of outgoing headers to a connection context.
func CtxWithHeaderProvider(ctx context.Context, hp HeaderProvider) context.Context {
	if hp == nil {
		return ctx
	}
	return context.WithValue(ctx, contextKeyHeaderProvider, hp)
}

// CtxHeaderProvider returns the provider attached to ctx, nil if none.
func CtxHeaderProvider(ctx context.Context) HeaderProvider {
	hp, _ := ctx.Value(contextKeyHeaderProvider).(HeaderProvider)
	return hp
}
