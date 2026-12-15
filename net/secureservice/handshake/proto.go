package handshake

import (
	"context"
	"net"
	"slices"
	"sync/atomic"
	"time"

	"github.com/anyproto/any-sync/net/secureservice/handshake/handshakeproto"
)

const (
	// MaxProtoHeaders is the most headers one proto handshake carries.
	MaxProtoHeaders = 16
	// MaxProtoHeadersSize is the most bytes the keys and values of one proto handshake take.
	MaxProtoHeadersSize = 8 * 1024
)

type ProtoChecker struct {
	AllowedProtoTypes  []handshakeproto.ProtoType
	SupportedEncodings []handshakeproto.Encoding
	// OnHeaders gets the headers the remote sent and owns them. It runs before the reply
	// is written, so they are in place when the remote learns the handshake went through.
	OnHeaders func(headers map[string][]byte)
}

// HeadersFit reports whether one proto handshake can carry the headers.
// The receiver drops a set that does not fit and goes on with the handshake.
func HeadersFit(headers map[string][]byte) bool {
	if len(headers) > MaxProtoHeaders {
		return false
	}
	var size int
	for k, v := range headers {
		size += len(k) + len(v)
	}
	return size <= MaxProtoHeadersSize
}

// OutgoingProtoHandshake negotiates the sub-connection protocol. On an I/O
// error or ctx cancellation the conn is closed before it returns; on a
// protocol-level error (incompatible, declined or unexpected proto) it is
// left to the caller. The close is synchronous and can block on the
// transport; OutgoingProtoHandshakeWithCloser moves it off the caller's path.
func OutgoingProtoHandshake(ctx context.Context, conn net.Conn, proto *handshakeproto.Proto) (*handshakeproto.Proto, error) {
	return outgoingProtoHandshakeCloser(ctx, conn, proto, closeSync, false)
}

// OutgoingProtoHandshakeWithCloser is OutgoingProtoHandshake for a caller
// racing a deadline: every close of conn goes through closeConn, which must
// not block (e.g. it closes the conn in the background), and on any error,
// protocol-level ones included, the conn is handed to it exactly once, so the
// caller never closes it itself. On cancellation it returns at once. A nil
// closeConn falls back to OutgoingProtoHandshake.
func OutgoingProtoHandshakeWithCloser(ctx context.Context, conn net.Conn, proto *handshakeproto.Proto, closeConn func(net.Conn)) (*handshakeproto.Proto, error) {
	if closeConn == nil {
		return OutgoingProtoHandshake(ctx, conn, proto)
	}
	return outgoingProtoHandshakeCloser(ctx, conn, proto, closeConn, true)
}

func closeSync(conn net.Conn) {
	_ = conn.Close()
}

// outgoingProtoHandshakeCloser runs the handshake, closing conn through
// closeConn at most once: on an I/O error, on cancellation, and with
// closeOnAnyErr on a protocol-level error as well
func outgoingProtoHandshakeCloser(ctx context.Context, conn net.Conn, proto *handshakeproto.Proto, closeConn func(net.Conn), closeOnAnyErr bool) (*handshakeproto.Proto, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var handedOff atomic.Bool
	hook := closeConn
	closeConn = func(c net.Conn) {
		if handedOff.CompareAndSwap(false, true) {
			hook(c)
		}
	}
	h := newHandshake()
	done := make(chan struct{})
	var (
		err         error
		remoteProto *handshakeproto.Proto
		// claimed is taken by whichever side finishes first: the handshake
		// goroutine (its result is returned) or the cancelled caller (which
		// then closes the conn itself)
		claimed atomic.Bool
	)
	go func() {
		defer close(done)
		remoteProto, err = outgoingProtoHandshake(h, conn, proto, closeConn, &claimed)
		if err != nil && closeOnAnyErr {
			// a no-op if the handshake or an abandoning caller closed it
			closeConn(conn)
		}
		claimed.CompareAndSwap(false, true)
	}()
	select {
	case <-done:
		return remoteProto, err
	case <-ctx.Done():
		if !claimed.CompareAndSwap(false, true) {
			// the handshake finished first and is returning right now
			<-done
			return remoteProto, err
		}
		// The deadline unblocks a pending read at once where supported; the
		// close is what reliably ends the handshake everywhere (a yamux write
		// waiting for the send loop ignores deadlines, and some conns have
		// no deadlines at all).
		_ = conn.SetDeadline(time.Now())
		closeConn(conn)
		return nil, ctx.Err()
	}
}

var noEncodings = []handshakeproto.Encoding{handshakeproto.Encoding_None}

func outgoingProtoHandshake(h *handshake, conn net.Conn, proto *handshakeproto.Proto, closeConn func(net.Conn), abandoned *atomic.Bool) (remoteProto *handshakeproto.Proto, err error) {
	defer h.release()
	h.conn = conn
	h.closeConn = closeConn
	h.abandoned = abandoned
	localProto := proto
	if err = h.writeProto(localProto); err != nil {
		h.tryWriteErrAndClose(err)
		return
	}
	msg, err := h.readMsg(msgTypeAck, msgTypeProto)
	if err != nil {
		h.tryWriteErrAndClose(err)
		return
	}
	// old clients with unsupported encodings will answer ack instead of proto
	if msg.ack != nil {
		if msg.ack.Error == handshakeproto.Error_IncompatibleProto {
			return nil, ErrRemoteIncompatibleProto
		}
		if msg.ack.Error == handshakeproto.Error_Null {
			return &handshakeproto.Proto{
				Proto:     proto.Proto,
				Encodings: noEncodings,
			}, nil
		} else {
			return nil, HandshakeError{e: msg.ack.Error}
		}
	} else if msg.proto != nil {
		return copyProto(msg.proto), nil
	} else {
		return nil, ErrUnexpectedPayload
	}
}

func IncomingProtoHandshake(ctx context.Context, conn net.Conn, pt ProtoChecker) (*handshakeproto.Proto, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	h := newHandshake()
	done := make(chan struct{})
	var (
		proto *handshakeproto.Proto
		err   error
	)
	go func() {
		defer close(done)
		proto, err = incomingProtoHandshake(h, conn, pt)
	}()
	select {
	case <-done:
		return proto, err
	case <-ctx.Done():
		_ = conn.Close()
		return nil, ctx.Err()
	}
}

func incomingProtoHandshake(h *handshake, conn net.Conn, pt ProtoChecker) (proto *handshakeproto.Proto, err error) {
	defer h.release()
	h.conn = conn

	msg, err := h.readMsg(msgTypeProto)
	if err != nil {
		h.tryWriteErrAndClose(err)
		return
	}
	if !slices.Contains(pt.AllowedProtoTypes, msg.proto.Proto) {
		err = ErrIncompatibleProto
		h.tryWriteErrAndClose(err)
		return
	}

	if headers := msg.proto.Headers; len(headers) > 0 {
		// unmarshalling allocates the map and its values, so they leave the pooled message as they are
		msg.proto.Headers = nil
		if pt.OnHeaders != nil && HeadersFit(headers) {
			pt.OnHeaders(headers)
		}
	}

	// write ack for old clients without encodings support
	if len(msg.proto.Encodings) == 0 {
		if err = h.writeAck(handshakeproto.Error_Null); err != nil {
			h.tryWriteErrAndClose(err)
			return
		} else {
			return copyProto(msg.proto), nil
		}
	} else {
		enc := chooseEncoding(msg.proto.Encodings, pt.SupportedEncodings)
		if err = h.writeProto(&handshakeproto.Proto{
			Proto:     pt.AllowedProtoTypes[0],
			Encodings: enc,
		}); err != nil {
			h.tryWriteErrAndClose(err)
			return
		} else {
			return &handshakeproto.Proto{
				Proto:     msg.proto.Proto,
				Encodings: enc,
			}, nil
		}
	}
}

func chooseEncoding(remoteEncodings, localEncodings []handshakeproto.Encoding) (encodings []handshakeproto.Encoding) {
	for _, rEnc := range remoteEncodings {
		if slices.Contains(localEncodings, rEnc) {
			encodings = append(encodings, rEnc)
			return encodings
		}
	}
	return noEncodings
}

// copyProto copies what the caller of a handshake needs out of the pooled message.
// Headers are not part of it: they leave through ProtoChecker.OnHeaders.
func copyProto(proto *handshakeproto.Proto) *handshakeproto.Proto {
	return &handshakeproto.Proto{
		Proto:     proto.Proto,
		Encodings: slices.Clone(proto.Encodings),
	}
}
