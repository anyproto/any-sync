package handshake

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"

	"golang.org/x/exp/slices"

	"github.com/anyproto/any-sync/net/secureservice/handshake/handshakeproto"
)

const headerSize = 5 // 1 byte for type + 4 byte for uint32 size

const (
	msgTypeCred  = byte(1)
	msgTypeAck   = byte(2)
	msgTypeProto = byte(3)

	sizeLimit = 200 * 1024 // 200 Kb
	// protoSizeLimit bounds a proto message; a header set that passes HeadersFit stays under it
	protoSizeLimit = 16 * 1024
)

var (
	credMsgTypes     = []byte{msgTypeCred, msgTypeAck}
	protoMsgTypes    = []byte{msgTypeProto, msgTypeAck}
	protoMsgTypesAck = []byte{msgTypeAck}
)

type HandshakeError struct {
	Err error
	e   handshakeproto.Error
}

func (he HandshakeError) Error() string {
	if he.Err != nil {
		return he.Err.Error()
	}
	return he.e.String()
}

// Unwrap exposes the underlying error (e.g. the TLS transport's EOF, reset or
// timeout), so callers can match it with errors.Is/As. Protocol-level
// handshake errors carry none and unwrap to nil.
func (he HandshakeError) Unwrap() error {
	return he.Err
}

var (
	ErrUnexpectedPayload       = HandshakeError{e: handshakeproto.Error_UnexpectedPayload}
	ErrDeadlineExceeded        = HandshakeError{e: handshakeproto.Error_DeadlineExceeded}
	ErrInvalidCredentials      = HandshakeError{e: handshakeproto.Error_InvalidCredentials}
	ErrPeerDeclinedCredentials = HandshakeError{Err: errors.New("remote peer declined the credentials")}
	ErrSkipVerifyNotAllowed    = HandshakeError{e: handshakeproto.Error_SkipVerifyNotAllowed}
	ErrUnexpected              = HandshakeError{e: handshakeproto.Error_Unexpected}

	ErrIncompatibleVersion     = HandshakeError{e: handshakeproto.Error_IncompatibleVersion}
	ErrIncompatibleProto       = HandshakeError{e: handshakeproto.Error_IncompatibleProto}
	ErrRemoteIncompatibleProto = HandshakeError{Err: errors.New("remote peer declined the proto")}

	ErrGotUnexpectedMessage = errors.New("go not a handshake message")
)

var handshakePool = &sync.Pool{New: func() any {
	return &handshake{
		remoteCred:  &handshakeproto.Credentials{},
		remoteAck:   &handshakeproto.Ack{},
		localAck:    &handshakeproto.Ack{},
		remoteProto: &handshakeproto.Proto{},
		buf:         make([]byte, 0, 1024),
	}
}}

type CredentialChecker interface {
	MakeCredentials(remotePeerId string) *handshakeproto.Credentials
	CheckCredential(remotePeerId string, cred *handshakeproto.Credentials) (result Result, err error)
}

type Result struct {
	Identity      []byte
	ProtoVersion  uint32
	ClientVersion string
}

func newHandshake() *handshake {
	return handshakePool.Get().(*handshake)
}

type handshake struct {
	conn io.ReadWriteCloser
	// closeConn, when set, replaces conn.Close for closing a net.Conn
	closeConn func(net.Conn)
	// abandoned, when set and true, means the caller gave up and closes the
	// conn itself: an error is then neither acknowledged nor closed here
	abandoned   *atomic.Bool
	remoteCred  *handshakeproto.Credentials
	remoteProto *handshakeproto.Proto
	remoteAck   *handshakeproto.Ack
	localAck    *handshakeproto.Ack
	buf         []byte
}

func (h *handshake) writeCredentials(cred *handshakeproto.Credentials) (err error) {
	h.buf = slices.Grow(h.buf, cred.SizeVT()+headerSize)[:cred.SizeVT()+headerSize]
	n, err := cred.MarshalToSizedBufferVT(h.buf[headerSize:])
	if err != nil {
		return err
	}
	return h.writeData(msgTypeCred, n)
}

func (h *handshake) writeProto(proto *handshakeproto.Proto) (err error) {
	h.buf = slices.Grow(h.buf, proto.SizeVT()+headerSize)[:proto.SizeVT()+headerSize]
	n, err := proto.MarshalToSizedBufferVT(h.buf[headerSize:])
	if err != nil {
		return err
	}
	return h.writeData(msgTypeProto, n)
}

func (h *handshake) tryWriteErrAndClose(err error) {
	if h.abandoned != nil && h.abandoned.Load() {
		// the caller has given up and closed the conn: writing an ack to a
		// silent peer could only block
		return
	}
	if err == ErrUnexpectedPayload {
		// if we got unexpected message - just close the connection
		h.close()
		return
	}
	var ackErr handshakeproto.Error
	if he, ok := err.(HandshakeError); ok {
		ackErr = he.e
	} else {
		ackErr = handshakeproto.Error_Unexpected
	}
	_ = h.writeAck(ackErr)
	h.close()
}

func (h *handshake) close() {
	if nc, ok := h.conn.(net.Conn); ok && h.closeConn != nil {
		h.closeConn(nc)
		return
	}
	_ = h.conn.Close()
}

func (h *handshake) writeAck(ackErr handshakeproto.Error) (err error) {
	h.localAck.Error = ackErr
	h.buf = slices.Grow(h.buf, h.localAck.SizeVT()+headerSize)[:h.localAck.SizeVT()+headerSize]
	n, err := h.localAck.MarshalToSizedBufferVT(h.buf[headerSize:])
	if err != nil {
		return err
	}
	return h.writeData(msgTypeAck, n)
}

func (h *handshake) writeData(tp byte, size int) (err error) {
	h.buf[0] = tp
	binary.LittleEndian.PutUint32(h.buf[1:headerSize], uint32(size))
	_, err = h.conn.Write(h.buf[:size+headerSize])
	return err
}

type message struct {
	cred  *handshakeproto.Credentials
	proto *handshakeproto.Proto
	ack   *handshakeproto.Ack
}

func (h *handshake) readMsg(allowedTypes ...byte) (msg message, err error) {
	h.buf = slices.Grow(h.buf, headerSize)[:headerSize]
	if _, err = io.ReadFull(h.conn, h.buf[:headerSize]); err != nil {
		return
	}
	tp := h.buf[0]
	if !slices.Contains(allowedTypes, tp) {
		err = ErrUnexpectedPayload
		return
	}
	size := binary.LittleEndian.Uint32(h.buf[1:headerSize])
	limit := uint32(sizeLimit)
	if tp == msgTypeProto {
		limit = protoSizeLimit
	}
	if size > limit {
		err = ErrGotUnexpectedMessage
		return
	}
	h.buf = slices.Grow(h.buf, int(size))[:size]
	if _, err = io.ReadFull(h.conn, h.buf[:size]); err != nil {
		return
	}
	switch tp {
	case msgTypeCred:
		if err = h.remoteCred.UnmarshalVT(h.buf[:size]); err != nil {
			return
		}
		msg.cred = h.remoteCred
	case msgTypeAck:
		if err = h.remoteAck.UnmarshalVT(h.buf[:size]); err != nil {
			return
		}
		msg.ack = h.remoteAck
	case msgTypeProto:
		if err = h.remoteProto.UnmarshalVT(h.buf[:size]); err != nil {
			return
		}
		msg.proto = h.remoteProto
	}
	return
}

// release returns the handshake to the pool with nothing of the messages it has read:
// unmarshalling sets only the fields a message carries and appends the ones it does not know.
func (h *handshake) release() {
	h.buf = h.buf[:0]
	h.conn = nil
	h.closeConn = nil
	h.abandoned = nil
	h.localAck.Error = 0
	h.remoteAck.Error = 0
	h.remoteAck.ProtoReflect().SetUnknown(nil)
	h.remoteCred.Type = 0
	h.remoteCred.Payload = h.remoteCred.Payload[:0]
	h.remoteCred.Version = 0
	h.remoteCred.ClientVersion = ""
	h.remoteCred.ProtoReflect().SetUnknown(nil)
	h.remoteProto.Proto = 0
	h.remoteProto.Encodings = h.remoteProto.Encodings[:0]
	// not pooled: a map keeps its size, and the headers leave with their receiver
	h.remoteProto.Headers = nil
	h.remoteProto.ProtoReflect().SetUnknown(nil)
	handshakePool.Put(h)
}
