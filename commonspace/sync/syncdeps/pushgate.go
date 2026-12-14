package syncdeps

import "github.com/anyproto/any-sync/app"

// CNamePushGate is the name the sync components look a PushGate up by.
const CNamePushGate = "common.sync.pushgate"

// PushGate knows which peers would refuse the writes of this account. A client of a
// network that grants writes registers one in its root app; without one everything is
// offered to every peer. What a peer would refuse is not offered to it: its changes
// are still read, and the connection and the stream stay as they are.
type PushGate interface {
	app.Component
	// AllowPush reports whether the peer would take a write of this account to the space.
	// It is called in every sync round with the peer.
	AllowPush(peerId, spaceId string) bool
	// PushFailed tells of a write to the space that the peer has answered with err.
	PushFailed(peerId, spaceId string, err error)
}
