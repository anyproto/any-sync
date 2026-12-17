package syncdeps

import "github.com/anyproto/any-sync/app"

// CNamePushGate is the name the sync components look a PushGate up by.
const CNamePushGate = "common.sync.pushgate"

// PushGate knows which peers would refuse the writes of this account. A client of a
// network that grants writes registers one in its root app; without one everything is
// offered to every peer. What a peer would refuse is not offered to it: its changes
// are still read, and the connection and the stream stay as they are. A tree does not
// ask such a peer only to be asked back, and where the tree syncer of the space is a
// treesyncer.GatedSyncer a periodic head sync round compares the objects with the peer
// only while it may have something to read. The head update of a local change goes out
// through the PeerManager of the space, which is not asked here: it leaves out the peers
// AllowPush refuses. A space or a tree that this side lacks is asked for from the peers
// AllowPush allows before the others, which may lack what they refused.
type PushGate interface {
	app.Component
	// AllowPush reports whether the peer would take a write of this account to the space.
	// It is called in every sync round with the peer, for the head updates and responses
	// of a peer and for every peer a space or a tree may be loaded from, so it must be cheap.
	AllowPush(peerId, spaceId string) bool
	// PushFailed tells of a write to the space that the peer has answered with err.
	PushFailed(peerId, spaceId string, err error)
}
