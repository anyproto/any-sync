package syncdeps

import "github.com/anyproto/any-sync/app"

// CNamePeerReads is the name the sync components look a PeerReads up by.
const CNamePeerReads = "common.sync.peerreads"

// PeerReads knows, for the peers that would refuse the writes of this account (see
// PushGate), which of their objects this side has in full. A space has one where the
// app has a PushGate and the tree syncer of the space is a treesyncer.GatedSyncer, and
// none otherwise. Head sync asks it which objects that differ may still hold something
// to read, and the sync components tell it of what they have read.
type PeerReads interface {
	app.Component
	// PeerHeads tells that the peer has the object at heads and this side has them all.
	PeerHeads(peerId, objectId string, heads []string)
	// ReadStarted returns the mark of the read of the object that head sync waits for,
	// empty when it waits for none. A component takes it before it compares the object
	// with the peer.
	ReadStarted(peerId, objectId string) (mark string)
	// ReadDone tells that a comparison made after the mark was taken has found nothing
	// of the peer that this side lacks.
	ReadDone(peerId, objectId, mark string)
}

// PeerHeadsAsker is an optional extension of a ResponseCollector. HeadsRequest returns
// the request that asks the peer for the heads it has of the object, without the
// changes; the collector takes the answer.
type PeerHeadsAsker interface {
	HeadsRequest(peerId string) Request
}
