//go:generate mockgen -destination mock_syncacl/mock_syncacl.go github.com/anyproto/any-sync/commonspace/object/acl/syncacl SyncClient,SyncAcl
package syncacl

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/commonspace/object/acl/recordverifier"
	"github.com/anyproto/any-sync/commonspace/object/acl/syncacl/headupdater"
	"github.com/anyproto/any-sync/commonspace/spacestorage"
	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
	syncservice "github.com/anyproto/any-sync/commonspace/sync"
	"github.com/anyproto/any-sync/commonspace/sync/objectsync/objectmessages"
	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/net/peer"
)

const CName = "common.acl.syncacl"

var (
	log = logger.NewNamed(CName)

	ErrSyncAclClosed = errors.New("sync acl is closed")

	fullSyncBackoff = 50 * time.Millisecond
)

const fullSyncRetries = 4

type SyncAcl interface {
	app.ComponentRunnable
	list.AclList
	syncdeps.ObjectSyncHandler
	SyncWithPeer(ctx context.Context, p peer.Peer) (err error)
	SetAclUpdater(updater headupdater.AclUpdater)
}

func New(verifier recordverifier.RecordVerifier) SyncAcl {
	return &syncAcl{verifier: verifier}
}

type syncAcl struct {
	list.AclList
	syncdeps.ObjectSyncHandler
	syncClient SyncClient
	reqSender  syncdeps.RequestSender
	verifier   recordverifier.RecordVerifier
	aclUpdater headupdater.AclUpdater
	// broadcasts happen under the acl lock, so they get their own cancellable ctx:
	// Close cancels it before taking the lock
	broadcastCtx    context.Context
	broadcastCancel context.CancelFunc
	syncSem         chan struct{}
	semOnce         sync.Once
	isClosed        bool
}

func (s *syncAcl) SetAclUpdater(updater headupdater.AclUpdater) {
	s.Lock()
	defer s.Unlock()
	s.aclUpdater = updater
}

func (s *syncAcl) Run(ctx context.Context) (err error) {
	s.Lock()
	defer s.Unlock()
	return
}

func (s *syncAcl) Init(a *app.App) (err error) {
	s.broadcastCtx, s.broadcastCancel = context.WithCancel(context.Background())
	storage := a.MustComponent(spacestorage.CName).(spacestorage.SpaceStorage)
	aclStorage, err := storage.AclStorage()
	if err != nil {
		return err
	}
	acc := a.MustComponent(accountservice.CName).(accountservice.Service)
	aclList, err := list.BuildAclListWithIdentity(acc.Account(), aclStorage, s.verifier)
	if err != nil {
		return err
	}
	s.AclList = aclList
	spaceId := storage.Id()
	syncService := a.MustComponent(syncservice.CName).(syncservice.SyncService)
	s.reqSender = syncService
	s.syncClient = NewSyncClient(spaceId, syncService)
	s.ObjectSyncHandler = newSyncAclHandler(storage.Id(), s, s.syncClient)
	return err
}

func (s *syncAcl) AddRawRecord(rawRec *consensusproto.RawRecordWithId) (err error) {
	if s.isClosed {
		return ErrSyncAclClosed
	}
	prevHead := s.AclList.Head().Id
	log := log.With(zap.String("aclId", s.AclList.Id()), zap.String("prevHead", prevHead))
	err = s.AclList.AddRawRecord(rawRec)
	if err != nil {
		return
	}
	log.Debug("acl record updated", zap.String("head", s.AclList.Head().Id), zap.Int("len(total)", len(s.AclList.Records())))
	headUpdate, err := s.syncClient.CreateHeadUpdate(s, []*consensusproto.RawRecordWithId{rawRec})
	if err != nil {
		return
	}
	s.broadcast(headUpdate)
	if s.aclUpdater != nil {
		s.aclUpdater.UpdateAcl(s)
	}
	return
}

func (s *syncAcl) broadcast(headUpdate *objectmessages.HeadUpdate) {
	err := s.syncClient.Broadcast(s.broadcastCtx, headUpdate)
	if err != nil {
		log.Error("broadcast acl message error", zap.Error(err))
	}
}

func (s *syncAcl) AddRawRecords(rawRecords []*consensusproto.RawRecordWithId) (err error) {
	if s.isClosed {
		return ErrSyncAclClosed
	}
	prevHead := s.AclList.Head().Id
	log := log.With(zap.String("aclId", s.AclList.Id()), zap.String("prevHead", prevHead))
	err = s.AclList.AddRawRecords(rawRecords)
	if err != nil || s.AclList.Head().Id == prevHead {
		return
	}
	log.Debug("acl records updated", zap.String("head", s.AclList.Head().Id), zap.Int("len(total)", len(s.AclList.Records())))
	headUpdate, err := s.syncClient.CreateHeadUpdate(s, rawRecords)
	if err != nil {
		return
	}
	s.broadcast(headUpdate)
	if s.aclUpdater != nil {
		s.aclUpdater.UpdateAcl(s)
	}
	return
}

func (s *syncAcl) SyncWithPeer(ctx context.Context, p peer.Peer) (err error) {
	if s.AclList == nil {
		return ErrSyncAclClosed
	}
	s.Lock()
	if s.isClosed || s.syncClient == nil {
		s.Unlock()
		return ErrSyncAclClosed
	}
	req := s.syncClient.CreateFullSyncRequest(p.Id(), s)
	s.Unlock()
	return s.syncClient.QueueRequest(ctx, req)
}

// SyncFull sends a full-sync request to p and applies any returned ACL records before returning.
func (s *syncAcl) SyncFull(ctx context.Context, p peer.Peer) (err error) {
	if s.AclList == nil {
		return ErrSyncAclClosed
	}
	if err = s.acquireSync(ctx); err != nil {
		return err
	}
	defer s.releaseSync()
	ctx = peer.CtxWithPeerId(ctx, p.Id())
	backoff := fullSyncBackoff
	for attempt := 0; ; attempt++ {
		s.Lock()
		if s.isClosed || s.syncClient == nil {
			s.Unlock()
			return ErrSyncAclClosed
		}
		if s.ObjectSyncHandler == nil || s.reqSender == nil {
			req := s.syncClient.CreateFullSyncRequest(p.Id(), s)
			s.Unlock()
			return s.syncClient.QueueRequest(ctx, req)
		}
		collector := s.ResponseCollector()
		req := s.syncClient.CreateFullSyncRequest(p.Id(), s)
		s.Unlock()
		err = s.reqSender.SendRequest(ctx, req, collector)
		if err == nil || isUnknownAclHead(err) {
			return nil
		}
		if !isPeerBusy(err) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt >= fullSyncRetries {
			return err
		}
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
			backoff *= 2
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (s *syncAcl) acquireSync(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.semOnce.Do(func() {
		s.syncSem = make(chan struct{}, 1)
		s.syncSem <- struct{}{}
	})
	select {
	case <-s.syncSem:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *syncAcl) releaseSync() {
	s.syncSem <- struct{}{}
}

func (s *syncAcl) Close(ctx context.Context) (err error) {
	// unblocks a broadcast holding the acl lock, otherwise the Lock below never returns
	if s.broadcastCancel != nil {
		s.broadcastCancel()
	}
	if s.AclList == nil {
		return
	}
	s.Lock()
	defer s.Unlock()
	s.isClosed = true
	return
}

func (s *syncAcl) Name() (name string) {
	return CName
}

func isPeerBusy(err error) bool {
	return errors.Is(err, spacesyncproto.ErrDuplicateRequest) ||
		errors.Is(err, spacesyncproto.ErrTooManyRequestsFromPeer)
}

func isUnknownAclHead(err error) bool {
	return errors.Is(err, ErrUnknownHead) || (err != nil && strings.Contains(err.Error(), ErrUnknownHead.Error()))
}
