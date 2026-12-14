package syncdeps

import "github.com/anyproto/any-sync/app"

// CNamePeerReads is the name the sync components look a PeerReads up by.
const CNamePeerReads = "common.sync.peerreads"

// PeerReads knows, for the peers that would refuse the writes of this account (see
// PushGate), which of their objects this side has in full. A space of a client with a
// PushGate has one. Head sync asks it which objects that differ may still hold
// something to read, and the sync components tell it of what they have read.
type PeerReads interface {
	app.Component
	// PeerHeads tells that the peer has the object at heads and this side has them all.
	PeerHeads(peerId, objectId string, heads []string)
	// ReadStarted is called before a component asks the peer for all that this side
	// lacks of the object. It returns a mark for ReadDone; an empty one means that head
	// sync waits for no read of the object.
	ReadStarted(peerId, objectId string) (mark string)
	// ReadDone tells that the read has brought everything the peer had when it started.
	ReadDone(peerId, objectId, mark string)
}
