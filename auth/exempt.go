package auth

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/nodeconf"
)

// historyEpochs is how many past configurations keep their tree nodes exempt:
// a node removed from the configuration goes on draining its spaces to the others.
const historyEpochs = 5

// drainedNodes is the tree nodes of one configuration.
type drainedNodes struct {
	confId  string
	peerIds []string
	epoch   uint64
}

// exemptPeers is the peers no grant is asked of: the peers of the network configuration
// and the tree nodes of its recent past. Lookups take no lock and read no storage.
type exemptPeers struct {
	nodeConf nodeconf.Service
	set      atomic.Pointer[map[string]struct{}]
	// drained holds the tree nodes of past configurations, oldest first
	drained []drainedNodes
	mu      sync.Mutex
}

// contains reports whether the peer is exempt.
func (e *exemptPeers) contains(peerId string) bool {
	set := e.set.Load()
	if set == nil {
		return false
	}
	_, ok := (*set)[peerId]
	return ok
}

// refresh takes the configuration as it is now.
func (e *exemptPeers) refresh() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rebuild()
}

// loadHistory adds the tree nodes of the retained configurations. They are older than
// the ones a change has added since the start.
func (e *exemptPeers) loadHistory(ctx context.Context, history nodeconf.HistoryStore) {
	current := e.nodeConf.Configuration()
	netId := current.NetworkId
	epochs, err := history.Epochs(ctx, netId)
	if err != nil {
		log.Warn("can't read the configuration history", zap.Error(err))
		return
	}
	// the store retains the configuration in use too, and it is no past one
	keep := historyEpochs + 1
	if current.Epoch > 0 {
		// nor is one saved after the current one was read: its change brings it
		epochs = slices.DeleteFunc(epochs, func(epoch uint64) bool { return epoch >= current.Epoch })
		keep = historyEpochs
	}
	if len(epochs) > keep {
		epochs = epochs[len(epochs)-keep:]
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	changed := e.drained
	e.drained = nil
	for _, epoch := range epochs {
		conf, err := history.GetByEpoch(ctx, netId, epoch)
		if err != nil || sameConf(conf, current) {
			continue
		}
		e.addDrained(conf)
	}
	for _, nodes := range changed {
		e.keepDrained(nodes)
	}
	e.rebuild()
}

// update follows a change of the configuration.
func (e *exemptPeers) update(prev, next nodeconf.NodeConf) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// a configuration saved again under another id is no past one
	if !sameConf(prev.Configuration(), next.Configuration()) {
		e.addDrained(prev.Configuration())
	}
	e.rebuild()
}

func (e *exemptPeers) addDrained(conf nodeconf.Configuration) {
	nodes := drainedNodes{confId: conf.Id, epoch: conf.Epoch}
	for _, node := range conf.Nodes {
		if node.HasType(nodeconf.NodeTypeTree) {
			nodes.peerIds = append(nodes.peerIds, node.PeerId)
		}
	}
	e.keepDrained(nodes)
}

// keepDrained appends the nodes of a configuration as the newest and drops what falls out of the window.
func (e *exemptPeers) keepDrained(nodes drainedNodes) {
	if slices.ContainsFunc(e.drained, func(d drainedNodes) bool { return sameEpochOrId(d.epoch, nodes.epoch, d.confId, nodes.confId) }) {
		return
	}
	e.drained = append(e.drained, nodes)
	if len(e.drained) > historyEpochs {
		e.drained = slices.Delete(e.drained, 0, len(e.drained)-historyEpochs)
	}
}

// rebuild takes the configuration as it is now, so changes that race end with the latest one.
func (e *exemptPeers) rebuild() {
	set := map[string]struct{}{}
	for _, node := range e.nodeConf.Configuration().Nodes {
		if len(node.Types) > 0 {
			set[node.PeerId] = struct{}{}
		}
	}
	for _, nodes := range e.drained {
		for _, peerId := range nodes.peerIds {
			set[peerId] = struct{}{}
		}
	}
	e.set.Store(&set)
}

// sameConf reports whether the two are one configuration of the network.
func sameConf(a, b nodeconf.Configuration) bool {
	return sameEpochOrId(a.Epoch, b.Epoch, a.Id, b.Id)
}

// sameEpochOrId tells configurations apart by their epochs where they have them: a node
// may save one again under another id. Without epochs the ids tell.
func sameEpochOrId(epochA, epochB uint64, idA, idB string) bool {
	if epochA > 0 || epochB > 0 {
		return epochA == epochB
	}
	return idA == idB
}
