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
// writes of this account.
type GatedRound struct {
	// Existing are the objects both sides have, with different heads
	Existing []string
	// Missing are the objects only the peer has
	Missing []string
	// Withheld are the objects only this side has: the peer would refuse them
	Withheld []string
}

// GatedSyncer is an optional extension of the registered TreeSyncer. Head sync calls
// SyncGated in place of SyncAll for a peer that would refuse the writes of this account
// (see syncdeps.PushGate). Existing and Missing sync as in SyncAll. Withheld are not in
// sync with the peer, and asking it for them is of no use until it takes writes again.
// A TreeSyncer without the extension gets SyncAll with the withheld objects among the
// existing ones.
type GatedSyncer interface {
	SyncGated(ctx context.Context, p peer.Peer, round GatedRound) error
}
