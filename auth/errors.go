package auth

import (
	"errors"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonfile/fileproto/fileprotov2"
	"github.com/anyproto/any-sync/commonspace/pubsub/pubsubproto"
	"github.com/anyproto/any-sync/net/rpc/rpcerr"
)

var (
	errGroup = rpcerr.ErrGroup(authproto.ErrCodes_ErrorOffset)

	// ErrUnexpected is an auth failure without a code of its own.
	ErrUnexpected = errGroup.Register(errors.New("unexpected auth error"), uint64(authproto.ErrCodes_Unexpected))
	// ErrGrantRequired answers a write of an account that holds no grant covering it.
	ErrGrantRequired = errGroup.Register(errors.New("grant required"), uint64(authproto.ErrCodes_GrantRequired))
)

const (
	codeGrantRequired       = uint64(authproto.ErrCodes_ErrorOffset) + uint64(authproto.ErrCodes_GrantRequired)
	codeFileV2GrantRequired = uint64(fileprotov2.ErrCodes_ErrorOffset) + uint64(fileprotov2.ErrCodes_WriteGrantDenied)
	codePubSubGrantRequired = uint64(pubsubproto.ErrCodes_ErrorOffset) + uint64(pubsubproto.ErrCodes_GrantRequired)
)

// IsGrantDenied reports whether err is a write denial for a missing grant, from any node kind.
// A client tells authclient.Client.WriteDenied of it and sends the write again while
// CanWrite allows it: the answer may follow from a receipt before the current one.
// A pubsub Status carries pubsubproto.ErrCodes_GrantRequired as it is, not this error.
func IsGrantDenied(err error) bool {
	if err == nil {
		return false
	}
	switch rpcerr.Code(err) {
	case codeGrantRequired, codeFileV2GrantRequired, codePubSubGrantRequired:
		return true
	}
	return false
}
