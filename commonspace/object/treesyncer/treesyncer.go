//go:generate mockgen -destination mock_treesyncer/mock_treesyncer.go github.com/anyproto/any-sync/commonspace/object/treesyncer TreeSyncer
package treesyncer

import (
	"context"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/commonspace/object/tree/treechangeproto"
	"github.com/anyproto/any-sync/net/peer"
)

const CName = "common.object.treesyncer"

type TreeSyncer interface {
	app.ComponentRunnable
	StartSync()
	StopSync()
	ShouldSync(peerId string) bool
	SyncAll(ctx context.Context, p peer.Peer, existing, missing []string) error
}

// PullFilter is an optional extension of the registered TreeSyncer. When a
// head update arrives for a tree that does not exist locally, objectsync
// consults it before queueing the fetch: returning false swallows the update
// and the tree is not pulled. rootChange is the tree's raw root (carried by
// every head update; its header — including changeType — is cleartext) and
// heads are the sender's current heads. TreeSyncers that do not implement
// the interface keep the default always-pull behavior.
type PullFilter interface {
	ShouldPull(ctx context.Context, objectId string, rootChange *treechangeproto.RawTreeChangeWithId, heads []string) bool
}

// GatedRound is what a head sync round has found against a peer that would refuse the
// writes of this account. A round with no Existing, no Missing and no OtherUnread has
// left nothing of the peer to read.
type GatedRound struct {
	// Number rises with the start of the rounds of a space. Rounds with one peer may run
	// at once and their calls come in any order: the one with the highest number tells
	// of the peer last.
	Number uint64
	// Existing are the objects both sides have, of which the peer may have something
	// this side lacks
	Existing []string
	// Missing are the objects only the peer has
	Missing []string
	// Withheld are the objects of which the peer has nothing this side lacks, and this
	// side something the peer would refuse
	Withheld []string
	// OtherUnread tells that the peer may have acl records, settings changes or key-value
	// values this side lacks. Head sync reads them itself, they are in none of the lists.
	OtherUnread bool
}

// GatedSyncer is an optional extension of the registered TreeSyncer. For a peer that
// would refuse the writes of this account (see syncdeps.PushGate) head sync calls it in
// place of SyncAll, once in every round with a peer that has the space. A peer without
// the space gets no call: the space is not pushed to it. Existing and Missing
// sync as in SyncAll: head sync learns from the sync of an Existing object with the
// peer that it is read, and compares the objects in every round until one has left
// nothing to read. Withheld are not in sync with the peer, and asking it for them is of no
// use until it takes writes again. A TreeSyncer without the extension gets SyncAll in
// every round, with the withheld objects among the existing ones, and every round
// compares the objects.
type GatedSyncer interface {
	// SyncGated is called in a round that has compared the objects.
	SyncGated(ctx context.Context, p peer.Peer, round GatedRound) error
	// SyncUnchanged is called in a periodic round that has not compared the objects: the
	// last comparison has left nothing to read and the peer has not changed since. The
	// Existing objects of the last SyncGated are read: each is in sync with the peer or
	// withheld now. The next comparison comes when the peer changes; of what only this side has
	// changed it comes a read-only period after the last one (see config.Config).
	// round is the number of the round, as GatedRound.Number.
	SyncUnchanged(ctx context.Context, p peer.Peer, round uint64) error
}
