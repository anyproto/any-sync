// Package auth holds the sync receipt format and the checks nodes run on it.
package auth

import (
	"errors"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/net/secureservice/handshake"
	"github.com/anyproto/any-sync/util/crypto"
)

const (
	// HeaderSyncReceipt is the proto-handshake header that carries a raw SignedReceipt.
	HeaderSyncReceipt = "syncReceipt"
	// ReceiptVersion is the receipt version this package issues and accepts.
	ReceiptVersion = 1

	// receiptDomain starts with 0x00, an illegal protobuf tag, so the signed
	// bytes can never be read as another payload the network key signs.
	receiptDomain = "\x00any-sync-receipt-v1\x00"
	// MaxReceiptSize is the most bytes of a signed receipt: what a proto handshake
	// carries in its header.
	MaxReceiptSize = handshake.MaxProtoHeadersSize - len(HeaderSyncReceipt)
)

var (
	// ErrReceiptMalformed is a receipt that does not decode or lacks a required part.
	ErrReceiptMalformed = errors.New("sync receipt is malformed")
	// ErrReceiptSignature is a receipt the network key did not sign.
	ErrReceiptSignature = errors.New("sync receipt signature is incorrect")
	// ErrReceiptVersion is a receipt of a version this package does not issue or accept.
	ErrReceiptVersion = errors.New("sync receipt version is not supported")
	// ErrReceiptNetwork is a receipt of another network, or a missing network key.
	ErrReceiptNetwork = errors.New("sync receipt network is incorrect")
	// ErrReceiptPeriod is a receipt signed for longer than a node accepts.
	ErrReceiptPeriod = errors.New("sync receipt lifetime is out of bounds")
	// ErrReceiptSize is a receipt of more than MaxReceiptSize bytes: no node gets it.
	ErrReceiptSize = errors.New("sync receipt is too large")
)

// ReceiptParams describes a receipt to issue.
type ReceiptParams struct {
	Account    crypto.PubKey
	Grants     []*authproto.Grant
	IssuedAt   uint64
	ValidUntil uint64
}

// IssueReceipt builds a receipt for the account and signs it with the network key.
func IssueReceipt(networkKey crypto.PrivKey, p ReceiptParams) (raw []byte, err error) {
	if networkKey == nil {
		return nil, ErrReceiptNetwork
	}
	if p.Account == nil {
		return nil, ErrReceiptMalformed
	}
	identity, err := p.Account.Marshall()
	if err != nil {
		return nil, err
	}
	return SignReceipt(networkKey, &authproto.ReceiptPayload{
		Version:         ReceiptVersion,
		NetworkId:       networkKey.GetPublic().Network(),
		AccountIdentity: identity,
		IssuedAt:        p.IssuedAt,
		ValidUntil:      p.ValidUntil,
		Grants:          p.Grants,
	})
}

// SignReceipt marshals the payload, signs it with the network key and returns a raw SignedReceipt.
// The payload must carry ReceiptVersion and the network of the key.
func SignReceipt(networkKey crypto.PrivKey, payload *authproto.ReceiptPayload) (raw []byte, err error) {
	if networkKey == nil {
		return nil, ErrReceiptNetwork
	}
	if payload.GetVersion() != ReceiptVersion {
		return nil, ErrReceiptVersion
	}
	if payload.GetNetworkId() != networkKey.GetPublic().Network() {
		return nil, ErrReceiptNetwork
	}
	if len(payload.GetAccountIdentity()) == 0 {
		return nil, ErrReceiptMalformed
	}
	data, err := payload.MarshalVT()
	if err != nil {
		return nil, err
	}
	sign, err := networkKey.Sign(signedBytes(data))
	if err != nil {
		return nil, err
	}
	if raw, err = (&authproto.SignedReceipt{Payload: data, Signature: sign}).MarshalVT(); err != nil {
		return nil, err
	}
	if len(raw) > MaxReceiptSize {
		return nil, ErrReceiptSize
	}
	return raw, nil
}

// VerifyReceipt checks a raw SignedReceipt against the network id and returns its payload.
// The account and the time bounds are the caller's to check.
func VerifyReceipt(networkId string, raw []byte) (payload *authproto.ReceiptPayload, err error) {
	networkKey, err := crypto.DecodeNetworkId(networkId)
	if err != nil {
		return nil, ErrReceiptNetwork
	}
	return verifyReceipt(networkKey, networkId, raw)
}

// ParseReceipt returns the payload of a raw SignedReceipt without verifying it.
// Clients use it to read the fields they act on, so it accepts any version above zero.
func ParseReceipt(raw []byte) (payload *authproto.ReceiptPayload, err error) {
	signed, err := unmarshalSigned(raw)
	if err != nil {
		return nil, err
	}
	payload = &authproto.ReceiptPayload{}
	if err = payload.UnmarshalVT(signed.Payload); err != nil {
		return nil, ErrReceiptMalformed
	}
	if payload.Version == 0 || len(payload.AccountIdentity) == 0 {
		return nil, ErrReceiptMalformed
	}
	return payload, nil
}

// unmarshalSigned reads the envelope. Empty bytes are a valid encoding of an empty
// message, so a receipt without a payload or a signature is refused here.
func unmarshalSigned(raw []byte) (signed *authproto.SignedReceipt, err error) {
	signed = &authproto.SignedReceipt{}
	if err = signed.UnmarshalVT(raw); err != nil {
		return nil, ErrReceiptMalformed
	}
	if len(signed.Payload) == 0 || len(signed.Signature) == 0 {
		return nil, ErrReceiptMalformed
	}
	return signed, nil
}

func verifyReceipt(networkKey crypto.PubKey, networkId string, raw []byte) (payload *authproto.ReceiptPayload, err error) {
	signed, err := unmarshalSigned(raw)
	if err != nil {
		return nil, err
	}
	// the signature covers the payload bytes as received, so it is checked before they are parsed
	ok, err := networkKey.Verify(signedBytes(signed.Payload), signed.Signature)
	if err != nil || !ok {
		return nil, ErrReceiptSignature
	}
	payload = &authproto.ReceiptPayload{}
	if err = payload.UnmarshalVT(signed.Payload); err != nil {
		return nil, ErrReceiptMalformed
	}
	if payload.Version != ReceiptVersion {
		return nil, ErrReceiptVersion
	}
	if payload.NetworkId != networkId {
		return nil, ErrReceiptNetwork
	}
	if len(payload.AccountIdentity) == 0 {
		return nil, ErrReceiptMalformed
	}
	return payload, nil
}

func signedBytes(payload []byte) []byte {
	msg := make([]byte, 0, len(receiptDomain)+len(payload))
	msg = append(msg, receiptDomain...)
	return append(msg, payload...)
}
