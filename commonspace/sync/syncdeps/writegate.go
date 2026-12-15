package syncdeps

import (
	"context"
	"errors"
	"fmt"

	"github.com/anyproto/any-sync/app"
)

// CNameWriteGate is the name the sync components look a WriteGate up by.
const CNameWriteGate = "common.sync.writegate"

// The writes a peer makes to a space, as a WriteGate is told of them.
const (
	// WriteHeadUpdate is a head update the peer sent: tree changes, acl records, key-value values.
	WriteHeadUpdate = "headUpdate"
	// WritePull is a request for the peer's changes and every batch of its response.
	WritePull = "pull"
	// WriteStoreElements is the key-value values the peer uploads in a store exchange.
	WriteStoreElements = "storeElements"
)

// WriteGateOf returns the WriteGate of the app, nil when it has none. A component with
// the name that is no WriteGate is an error: it would gate nothing.
func WriteGateOf(a *app.App) (gate WriteGate, err error) {
	c := a.Component(CNameWriteGate)
	if c == nil {
		return nil, nil
	}
	gate, ok := c.(WriteGate)
	if !ok {
		return nil, fmt.Errorf("%s: %T is not a WriteGate", CNameWriteGate, c)
	}
	return gate, nil
}

// ErrPeerWriteDenied is returned instead of pulling from a peer a WriteGate refuses.
var ErrPeerWriteDenied = errors.New("peer is not allowed to write to the space")

// WriteGate decides whether a peer may write to a space. A node registers one in its
// root app; without one every write goes through. A refused write is dropped and the
// connection, the stream and everything the peer reads stay as they are.
type WriteGate interface {
	app.Component
	// AllowPeerWrite reports whether the peer behind peerCtx may make the write op to the
	// space. peerCtx is the context of the peer's connection: it carries the peer id, the
	// account and the headers the peer has sent. It is called for every write, so it must be cheap.
	// A head update is asked about when it arrives and applies after its wait in the
	// queue of its object, without another call.
	AllowPeerWrite(peerCtx context.Context, spaceId, op string) bool
}
