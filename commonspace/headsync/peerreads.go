package headsync

import (
	"bytes"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/ldiff"
	"github.com/anyproto/any-sync/commonspace/config"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
)

const (
	// readOnlyPeriods is the read-only period in sync periods, where the config has none
	readOnlyPeriods = 10
	// sameHashWalkEvery is how often the diff is walked with a peer whose hash stays
	// and that has nothing this side lacks: the hash may hide a change
	sameHashWalkEvery = time.Hour
)

// NewPeerReads returns the syncdeps.PeerReads of a space.
func NewPeerReads() syncdeps.PeerReads {
	return &peerReads{peers: make(map[string]*peerRead)}
}

// peerReads tells head sync when a periodic round may leave the walk of the diff with a
// peer out. What a peer that refuses the writes of this account lacks differs for as
// long as it refuses, so the hashes never meet and every round would walk the diff and
// ask for every object that differs, with nothing to read.
//
// A walk is done when this side lacks no object of the peer and has read, of every
// object that differs, all that the peer had. Until the last walk is done every round
// walks. After that a round walks when the hash of the peer has changed: not all that
// changes at the peer is sure to come over the stream. A change of this side alone
// leaves nothing to read, and is walked not sooner than a read-only period after the
// last walk.
//
// Rounds with one peer may run at once. The one that has started last is the one that
// counts.
type peerReads struct {
	peers  map[string]*peerRead
	period time.Duration
	mu     sync.Mutex
}

func (r *peerReads) Init(a *app.App) (err error) {
	cfg := a.MustComponent("config").(config.ConfigGetter).GetSpace()
	r.period = time.Duration(cfg.ReadOnlySyncPeriod) * time.Second
	if cfg.ReadOnlySyncPeriod <= 0 {
		r.period = readOnlyPeriods * time.Duration(cfg.SyncPeriod) * time.Second
	}
	return nil
}

func (r *peerReads) Name() string {
	return syncdeps.CNamePeerReads
}

func (r *peerReads) PeerHeads(peerId, objectId string, heads []string) {
	head := headsHash(heads)
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.peer(peerId)
	st.read[objectId] = head
	if st.asked[objectId] == head {
		delete(st.asked, objectId)
	}
}

func (r *peerReads) ReadStarted(peerId, objectId string) (mark string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, ok := r.peers[peerId]; ok {
		return st.asked[objectId]
	}
	return ""
}

func (r *peerReads) ReadDone(peerId, objectId, mark string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.peers[peerId]
	// a later walk may have asked for the object at another head
	if !ok || mark == "" || st.asked[objectId] != mark {
		return
	}
	delete(st.asked, objectId)
	if _, noted := st.read[objectId]; !noted {
		// heads noted since the walk are those of the peer after it
		st.read[objectId] = mark
	}
}

// skip reports whether a periodic round at now, with the hashes of the two sides, leaves
// the walk with the peer out. A round that has started earlier and still walks records
// nothing after that: the tree syncer takes the round that skips for the later one.
func (r *peerReads) skip(peerId string, round uint64, hashes totalHashes, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.peers[peerId]
	// a peer that tells no hash is not known to be the same
	if !ok || !st.complete || len(st.asked) > 0 || len(hashes.remote) == 0 {
		return false
	}
	if !bytes.Equal(st.hashes.remote, hashes.remote) {
		return false
	}
	every := r.period
	if st.hashes.local == hashes.local {
		every = sameHashWalkEvery
	}
	if now.Sub(st.walkedAt) >= every {
		return false
	}
	st.round = max(st.round, round)
	return true
}

// unread returns the objects that may hold something to read, out of those the round
// has found to differ: remoteHeads has, by object id, the head of the peer. They are the
// objects asked for from here on, and every other object is forgotten, unless a round
// that has started later has asked already.
func (r *peerReads) unread(peerId string, round uint64, remoteHeads map[string]string) (unread map[string]struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.peer(peerId)
	unread = make(map[string]struct{})
	for id, head := range remoteHeads {
		// an object whose head the walk has not told is not known to be read
		if head == "" || st.read[id] != head {
			unread[id] = struct{}{}
		}
	}
	if round < st.round {
		return unread
	}
	// the round has not told yet whether it leaves anything else to read
	st.round, st.complete = round, false
	clear(st.asked)
	for id := range unread {
		st.asked[id] = remoteHeads[id]
	}
	maps.DeleteFunc(st.read, func(id, _ string) bool {
		_, asked := unread[id]
		_, differs := remoteHeads[id]
		return asked || !differs
	})
	return unread
}

// compared records a comparison of the objects with the peer, unless a round that has
// started later has asked already.
func (r *peerReads) compared(peerId string, c comparison) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.peer(peerId)
	if c.round < st.round {
		return
	}
	st.walkedAt, st.hashes, st.complete = c.at, c.hashes, c.complete
}

// forget drops what was read from the peer: in the round it takes the writes of this
// account. A round that has started earlier records nothing after that.
func (r *peerReads) forget(peerId string, round uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, ok := r.peers[peerId]; ok && round < st.round {
		return
	}
	delete(r.peers, peerId)
	r.peer(peerId).round = round
}

// peer returns what was read from the peer. The caller holds the lock.
func (r *peerReads) peer(peerId string) *peerRead {
	st, ok := r.peers[peerId]
	if !ok {
		st = &peerRead{read: make(map[string]string), asked: make(map[string]string)}
		r.peers[peerId] = st
	}
	return st
}

// hasRead reports whether objectId was already read from peerId at head.
func (r *peerReads) hasRead(peerId, objectId, head string) bool {
	if head == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.peers[peerId]
	return ok && st.read[objectId] == head
}

// notedHead returns the head currently recorded as read for objectId from peerId.
func (r *peerReads) notedHead(peerId, objectId string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, ok := r.peers[peerId]; ok {
		return st.read[objectId]
	}
	return ""
}

// ask marks objectId as being read in round before the full unread set is computed.
func (r *peerReads) ask(peerId string, round uint64, objectId, head string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.peer(peerId)
	if round < st.round {
		return
	}
	st.round, st.complete = round, false
	st.asked[objectId] = head
	delete(st.read, objectId)
}

// headsHash is the head an object with the heads has in the diff. The diff has the
// heads in their order, a message of a peer may have them in another.
func headsHash(heads []string) string {
	if !slices.IsSorted(heads) {
		heads = slices.Sorted(slices.Values(heads))
	}
	hasher := ldiff.NewHasher()
	defer ldiff.ReleaseHasher(hasher)
	return hasher.HashId(concatStrings(heads))
}

// peerRead is what this side has read from a peer.
type peerRead struct {
	walkedAt time.Time
	// read has, by object id, the head of the peer at which this side has all of the object
	read map[string]string
	// asked has, by object id, the head of the peer at the last walk, for the objects
	// that walk has left to read and that are not read yet
	asked map[string]string
	// hashes are those of the two sides at the last walk
	hashes totalHashes
	// round is the number of the round the asked objects are of
	round uint64
	// complete tells that the last walk has left nothing to read but the asked objects
	complete bool
}

// comparison is a round that has compared the objects with a peer.
type comparison struct {
	// at is when the round has started
	at time.Time
	// hashes are those of the two sides in the round
	hashes totalHashes
	// round is the number of the round
	round uint64
	// complete tells that the round has left nothing to read but the objects it has asked for
	complete bool
}

// totalHashes are the hashes of all objects of this side and of a peer.
type totalHashes struct {
	local  string
	remote []byte
}
