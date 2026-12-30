//go:generate mockgen -destination mock_nodeconf/mock_nodeconf.go github.com/anyproto/any-sync/nodeconf Service
package nodeconf

import (
	"context"
	"errors"
	"sync"

	"github.com/anyproto/go-chash"
	"go.uber.org/zap"

	commonaccount "github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/net"
	"github.com/anyproto/any-sync/net/secureservice/handshake"
	"github.com/anyproto/any-sync/util/periodicsync"
)

const CName = "common.nodeconf"

const (
	PartitionCount    = 3000
	ReplicationFactor = 3
	// FileV2ReplicationFactor is the replication factor of the v2 file node pool (07c: RF=2)
	FileV2ReplicationFactor = 2
)

var log = logger.NewNamed(CName)

type NetworkCompatibilityStatus int

const (
	NetworkCompatibilityStatusUnknown NetworkCompatibilityStatus = iota
	NetworkCompatibilityStatusOk
	NetworkCompatibilityStatusError
	NetworkCompatibilityStatusIncompatible
	NetworkCompatibilityStatusNeedsUpdate
)

func New() Service {
	return &service{convert: сonfigurationToNodeConf}
}

type Service interface {
	NodeConf
	NetworkCompatibilityStatus() NetworkCompatibilityStatus
	// ObserveChanges registers an observer called every time the active network
	// configuration is replaced. It is not called for the initial configuration.
	// Observers are called sequentially from the configuration update flow and
	// must not block for long.
	ObserveChanges(observer ChangeObserver)
	app.ComponentRunnable
}

// ChangeObserver is called with the previous and the new active configuration.
type ChangeObserver func(prev, cur NodeConf)

type NetworkProtoVersionChecker interface {
	IsNetworkNeedsUpdate(ctx context.Context) (bool, error)
}

type service struct {
	accountId string
	config    Configuration
	source    Source
	store     Store
	last      NodeConf
	mu        sync.RWMutex
	sync      periodicsync.PeriodicSync
	observers []ChangeObserver
	// convert builds the nodeConf of a configuration and fails on an invalid one.
	convert func(c Configuration) (*nodeConf, error)

	compatibilityStatus        NetworkCompatibilityStatus
	networkProtoVersionChecker NetworkProtoVersionChecker
}

// Merges nodes in app config coordinator nodes with nodes from file (lastStored).
// This is important to avoid the situation when locally stored configuration
// has obsolete coordinator nodes so client can't fetch up-to-date connection info
// (i.e. treeNodes)
func mergeCoordinatorAddrs(appConfig *Configuration, lastStored *Configuration) (mustRewriteLocalConfig bool) {
	mustRewriteLocalConfig = false

	appNodesByPeer := make(map[string]*Node)
	for i, node := range appConfig.Nodes {
		if node.HasType(NodeTypeCoordinator) {
			appNodesByPeer[node.PeerId] = &appConfig.Nodes[i]
		}
	}

	storedNodesByPeer := make(map[string]*Node)
	for i, node := range lastStored.Nodes {
		if node.HasType(NodeTypeCoordinator) {
			storedNodesByPeer[node.PeerId] = &lastStored.Nodes[i]
		}
	}
	for appPeerId, appNode := range appNodesByPeer {
		if storedNode, found := storedNodesByPeer[appPeerId]; found {
			// merge addresses: add missing from app config to stored
			storedAddrs := make(map[string]bool)
			for _, addr := range storedNode.Addresses {
				storedAddrs[addr] = true
			}

			for _, appAddr := range appNode.Addresses {
				// assumming appNode.Addresses has no duplicates
				if _, found := storedAddrs[appAddr]; !found {
					mustRewriteLocalConfig = true
					storedNode.Addresses = append(storedNode.Addresses, appAddr)
				}
			}
		} else {
			// append a whole node to the stored config
			mustRewriteLocalConfig = true
			lastStored.Nodes = append(lastStored.Nodes, *appNode)
		}
	}

	return

}

func (s *service) Init(a *app.App) (err error) {
	s.config = a.MustComponent("config").(ConfigGetter).GetNodeConf()
	s.accountId = a.MustComponent(commonaccount.CName).(commonaccount.Service).Account().PeerId
	s.source = a.MustComponent(CNameSource).(Source)
	s.store = a.MustComponent(CNameStore).(Store)
	lastStored, err := s.store.GetLast(context.Background(), s.config.NetworkId)
	if errors.Is(err, ErrConfigurationNotFound) {
		lastStored = s.config
		err = nil
	} else {
		// merge coordinator nodes from app config to lasStored to have up-to-date coordinator
		mustRewriteLocalConfig := mergeCoordinatorAddrs(&s.config, &lastStored)
		if mustRewriteLocalConfig {
			// saving last configuration if changed
			lastStored.Id = "-1" // forces configuration to be re-pulled from consensus node
			err = s.saveAndSetLastConfiguration(context.Background(), lastStored)
			if err != nil {
				return
			}
		}
	}

	var updatePeriodSec = 600
	if confUpd, ok := a.MustComponent("config").(ConfigUpdateGetter); ok && confUpd.GetNodeConfUpdateInterval() > 0 {
		updatePeriodSec = confUpd.GetNodeConfUpdateInterval()
	}

	s.sync = periodicsync.NewPeriodicSync(updatePeriodSec, 0, func(ctx context.Context) (err error) {
		err = s.updateConfiguration(ctx)
		if err != nil {
			if errors.Is(err, ErrConfigurationNotChanged) || errors.Is(err, ErrConfigurationNotFound) {
				err = nil
			}
		}
		return
	}, log)
	s.networkProtoVersionChecker = app.MustComponent[NetworkProtoVersionChecker](a)
	if s.last != nil {
		// the merged configuration is already applied
		return nil
	}
	return s.setLastConfiguration(lastStored)
}

func (s *service) Name() (name string) {
	return CName
}

func (s *service) Run(_ context.Context) (err error) {
	s.sync.Run()
	return
}

func (s *service) NetworkCompatibilityStatus() NetworkCompatibilityStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.compatibilityStatus
}

func (s *service) updateConfiguration(ctx context.Context) (err error) {
	last, err := s.source.GetLast(ctx, s.Configuration().Id)
	if err != nil {
		if errors.Is(err, ErrConfigurationNotChanged) {
			err = s.updateCompatibilityStatus(ctx)
			return err
		}
		s.setCompatibilityStatusByErr(err)
		return err
	}

	if err = s.updateCompatibilityStatus(ctx); err != nil {
		return err
	}

	if err = s.saveAndSetLastConfiguration(ctx, last); err != nil {
		return err
	}

	return nil
}

func (s *service) updateCompatibilityStatus(ctx context.Context) error {
	needsUpdate, checkErr := s.networkProtoVersionChecker.IsNetworkNeedsUpdate(ctx)
	if checkErr != nil {
		return checkErr
	}
	if needsUpdate {
		s.setCompatibilityStatus(NetworkCompatibilityStatusNeedsUpdate)
	} else {
		s.setCompatibilityStatus(NetworkCompatibilityStatusOk)
	}
	return nil
}

// saveAndSetLastConfiguration saves only a configuration that can be applied:
// Init fails on an invalid stored one.
func (s *service) saveAndSetLastConfiguration(ctx context.Context, last Configuration) error {
	nc, err := s.newNodeConf(last)
	if err != nil {
		return err
	}
	if err = s.store.SaveLast(ctx, last); err != nil {
		return err
	}
	s.setLastNodeConf(nc)
	return nil
}

func (s *service) setCompatibilityStatus(status NetworkCompatibilityStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.compatibilityStatus = status
}

func (s *service) setCompatibilityStatusByErr(err error) {
	var status NetworkCompatibilityStatus

	switch err {
	case nil:
		status = NetworkCompatibilityStatusOk
	case handshake.ErrIncompatibleVersion:
		status = NetworkCompatibilityStatusIncompatible
	case net.ErrUnableToConnect:
		status = NetworkCompatibilityStatusUnknown
	default:
		status = NetworkCompatibilityStatusError
	}

	s.setCompatibilityStatus(status)
}

func (s *service) setLastConfiguration(c Configuration) error {
	nc, err := s.newNodeConf(c)
	if err != nil {
		return err
	}
	s.setLastNodeConf(nc)
	return nil
}

func (s *service) newNodeConf(c Configuration) (*nodeConf, error) {
	nc, err := s.convert(c)
	if err != nil {
		return nil, err
	}
	nc.accountId = s.accountId
	return nc, nil
}

// setLastNodeConf makes nc the active configuration unless its id already is.
func (s *service) setLastNodeConf(nc *nodeConf) {
	s.mu.Lock()
	if s.last != nil && s.last.Id() == nc.Id() {
		s.mu.Unlock()
		return
	}

	prev := s.last
	if prev != nil {
		log.Info("net configuration changed",
			zap.String("before", prev.Id()),
			zap.String("after", nc.Id()),
			zap.Uint64("beforeEpoch", prev.Configuration().Epoch),
			zap.Uint64("afterEpoch", nc.Configuration().Epoch))
	} else {
		log.Info("net configuration applied", zap.String("netId", nc.Configuration().NetworkId), zap.String("id", nc.Id()))
	}
	s.last = nc
	observers := make([]ChangeObserver, len(s.observers))
	copy(observers, s.observers)
	s.mu.Unlock()

	if prev != nil {
		for _, observer := range observers {
			observer(prev, nc)
		}
	}
}

func (s *service) ObserveChanges(observer ChangeObserver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observers = append(s.observers, observer)
}

func (s *service) Id() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.Id()
}

func (s *service) Configuration() Configuration {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.Configuration()
}

func (s *service) NodeIds(spaceId string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.NodeIds(spaceId)
}

func (s *service) IsResponsible(spaceId string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.IsResponsible(spaceId)
}

func (s *service) FilePeers() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.FilePeers()
}

func (s *service) FileV2Peers() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.FileV2Peers()
}

func (s *service) FileV2NodeIds(spaceId string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.FileV2NodeIds(spaceId)
}

func (s *service) ConsensusPeers() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.ConsensusPeers()
}

func (s *service) CoordinatorPeers() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.CoordinatorPeers()
}

func (s *service) NamingNodePeers() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.NamingNodePeers()
}

func (s *service) PaymentProcessingNodePeers() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.PaymentProcessingNodePeers()
}

func (s *service) PeerAddresses(peerId string) ([]string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.PeerAddresses(peerId)
}

func (s *service) CHash() chash.CHash {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.CHash()
}

func (s *service) Partition(spaceId string) (part int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.Partition(spaceId)
}

func (s *service) NodeTypes(nodeId string) []NodeType {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.last.NodeTypes(nodeId)
}

func (s *service) Close(ctx context.Context) (err error) {
	if s.sync != nil {
		s.sync.Close()
	}
	return
}
