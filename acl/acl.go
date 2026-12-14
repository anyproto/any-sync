//go:generate mockgen -destination mock_acl/mock_acl.go github.com/anyproto/any-sync/acl AclService
package acl

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"

	commonaccount "github.com/anyproto/any-sync/accountservice"
	"github.com/anyproto/any-sync/app"
	"github.com/anyproto/any-sync/app/logger"
	"github.com/anyproto/any-sync/app/ocache"
	"github.com/anyproto/any-sync/commonspace/object/acl/list"
	"github.com/anyproto/any-sync/consensus/consensusclient"
	"github.com/anyproto/any-sync/consensus/consensusproto"
	"github.com/anyproto/any-sync/metric"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
)

const CName = "coordinator.acl"

var log = logger.NewNamed(CName)

var ErrLimitExceed = errors.New("limit exceed")

type Limits struct {
	ReadMembers  uint32
	WriteMembers uint32
}

// AddRecordOption adjusts how AddRecord validates a record
type AddRecordOption func(o *addRecordOptions)

type addRecordOptions struct {
	parentAuthorizer list.ParentAuthorizer
	afterValid       func(before, after *list.AclState) error
}

// WithParentAuthorizer tells what the parent space lets the record's author do in this space. Without
// it a record that needs such authority is refused.
func WithParentAuthorizer(authorizer list.ParentAuthorizer) AddRecordOption {
	return func(o *addRecordOptions) {
		o.parentAuthorizer = authorizer
	}
}

// WithAfterValid adds a check of a valid record: it gets the acl state before the record and the state
// the record leads to, and its error refuses the record. It must not keep or change either state.
func WithAfterValid(afterValid func(before, after *list.AclState) error) AddRecordOption {
	return func(o *addRecordOptions) {
		o.afterValid = afterValid
	}
}

func New() AclService {
	return &aclService{}
}

type AclService interface {
	AddRecord(ctx context.Context, spaceId string, rec *consensusproto.RawRecord, limits Limits, opts ...AddRecordOption) (result *consensusproto.RawRecordWithId, err error)
	RecordsAfter(ctx context.Context, spaceId, aclHead string) (result []*consensusproto.RawRecordWithId, err error)
	Permissions(ctx context.Context, identity crypto.PubKey, spaceId string) (res list.AclPermissions, err error)
	OwnerPubKey(ctx context.Context, spaceId string) (ownerIdentity crypto.PubKey, err error)
	ReadState(ctx context.Context, spaceId string, f func(s *list.AclState) error) (err error)
	ReadList(ctx context.Context, spaceId string, f func(s list.AclList) error) (err error)
	HasRecord(ctx context.Context, spaceId, recordId string) (has bool, err error)
	app.ComponentRunnable
}

type aclService struct {
	consService    consensusclient.Service
	cache          ocache.OCache
	accountService commonaccount.Service
	nodeConf       nodeconf.NodeConf
}

func (as *aclService) Init(a *app.App) (err error) {
	as.consService = app.MustComponent[consensusclient.Service](a)
	as.accountService = app.MustComponent[commonaccount.Service](a)
	as.nodeConf = app.MustComponent[nodeconf.Service](a)

	var metricReg *prometheus.Registry
	if m := a.Component(metric.CName); m != nil {
		metricReg = m.(metric.Metric).Registry()
	}
	as.cache = ocache.New(as.loadObject,
		ocache.WithTTL(5*time.Minute),
		ocache.WithLogger(log.Sugar()),
		ocache.WithPrometheus(metricReg, "acl", ""),
	)
	return
}

func (as *aclService) Name() (name string) {
	return CName
}

func (as *aclService) loadObject(ctx context.Context, id string) (ocache.Object, error) {
	return as.newAclObject(ctx, id)
}

func (as *aclService) get(ctx context.Context, spaceId string) (list.AclList, error) {
	obj, err := as.cache.Get(ctx, spaceId)
	if err != nil {
		return nil, err
	}
	aObj := obj.(*aclObject)
	aObj.lastUsage.Store(time.Now())
	return aObj.AclList, nil
}

func (as *aclService) AddRecord(ctx context.Context, spaceId string, rec *consensusproto.RawRecord, limits Limits, opts ...AddRecordOption) (result *consensusproto.RawRecordWithId, err error) {
	var options addRecordOptions
	for _, opt := range opts {
		opt(&options)
	}

	acl, err := as.get(ctx, spaceId)
	if err != nil {
		return nil, err
	}
	acl.RLock()
	var beforeReaders, beforeWriters int
	for _, acc := range acl.AclState().CurrentAccounts() {
		if !acc.Permissions.NoPermissions() {
			beforeReaders++
		}
		if acc.Permissions.CanWrite() {
			beforeWriters++
		}
	}

	currentOwner, err := acl.AclState().OwnerPubKey()
	if err != nil {
		acl.RUnlock()
		return nil, err
	}

	checkLimits := func(state *list.AclState) error {
		// limits that allow no second member let no account, no invite and no request to join in
		if limits.ReadMembers <= 1 && limits.WriteMembers <= 1 && bringsIn(acl.AclState(), state) {
			return ErrLimitExceed
		}
		newOwner, err := state.OwnerPubKey()
		if err != nil {
			return err
		}
		if !newOwner.Equals(currentOwner) {
			// if the owner is changing - skip limits checking
			return nil
		}
		var readers, writers int
		for _, acc := range state.CurrentAccounts() {
			if acc.Permissions.NoPermissions() {
				continue
			}
			readers++
			if acc.Permissions.CanWrite() {
				writers++
			}
		}
		if readers > beforeReaders && uint32(readers) > limits.ReadMembers {
			return ErrLimitExceed
		}
		if writers > beforeWriters && uint32(writers) > limits.WriteMembers {
			return ErrLimitExceed
		}
		return nil
	}
	err = acl.ValidateRawRecordWithAuthorizer(rec, options.parentAuthorizer, func(state *list.AclState) error {
		if err := checkLimits(state); err != nil {
			return err
		}
		if options.afterValid != nil {
			return options.afterValid(acl.AclState(), state)
		}
		return nil
	})
	acl.RUnlock()
	if err != nil {
		return
	}

	result, err = as.consService.AddRecord(ctx, spaceId, rec)
	if err != nil {
		return nil, err
	}
	if result != nil {
		// Apply the accepted record eagerly so callers reading OwnerPubKey /
		// Permissions / HasRecord immediately after AddRecord (e.g. coordinator
		// detecting OwnershipChange) observe read-your-own-writes consistency
		// instead of racing the asynchronous LogWatch stream. AddRawRecords
		// ignores ErrRecordAlreadyExists when LogWatch delivers the duplicate.
		acl.Lock()
		applyErr := acl.AddRawRecords([]*consensusproto.RawRecordWithId{result})
		acl.Unlock()
		if applyErr != nil {
			log.Warn("unable to eagerly apply consensus acl record",
				zap.Error(applyErr),
				zap.String("spaceId", spaceId),
				zap.String("recordId", result.Id),
			)
		}
	}
	return result, nil
}

func (as *aclService) RecordsAfter(ctx context.Context, spaceId, aclHead string) (result []*consensusproto.RawRecordWithId, err error) {
	acl, err := as.get(ctx, spaceId)
	if err != nil {
		return nil, err
	}
	acl.RLock()
	defer acl.RUnlock()
	return acl.RecordsAfter(ctx, aclHead)
}

func (as *aclService) OwnerPubKey(ctx context.Context, spaceId string) (ownerIdentity crypto.PubKey, err error) {
	acl, err := as.get(ctx, spaceId)
	if err != nil {
		return
	}
	acl.RLock()
	defer acl.RUnlock()
	return acl.AclState().OwnerPubKey()
}

func (as *aclService) Permissions(ctx context.Context, identity crypto.PubKey, spaceId string) (res list.AclPermissions, err error) {
	acl, err := as.get(ctx, spaceId)
	if err != nil {
		return
	}
	acl.RLock()
	defer acl.RUnlock()
	return acl.AclState().Permissions(identity), nil
}

func (as *aclService) ReadState(ctx context.Context, spaceId string, f func(s *list.AclState) error) (err error) {
	return as.ReadList(ctx, spaceId, func(s list.AclList) error { return f(s.AclState()) })
}

func (as *aclService) ReadList(ctx context.Context, spaceId string, f func(s list.AclList) error) (err error) {
	acl, err := as.get(ctx, spaceId)
	if err != nil {
		return
	}
	acl.RLock()
	defer acl.RUnlock()
	return f(acl)
}

func (as *aclService) HasRecord(ctx context.Context, spaceId, recordId string) (has bool, err error) {
	acl, err := as.get(ctx, spaceId)
	if err != nil {
		return
	}
	acl.RLock()
	defer acl.RUnlock()
	// HasHead looks the id up in the list's id -> index map, which holds every record, not only the head
	return acl.HasHead(recordId), nil
}

func (as *aclService) Run(ctx context.Context) (err error) {
	return
}

func (as *aclService) Close(ctx context.Context) (err error) {
	return as.cache.Close()
}

// bringsIn tells whether the record set the permissions of an account that had none, added an invite
// or added a request to join
func bringsIn(before, after *list.AclState) bool {
	recordId := after.LastRecordId()
	for _, acc := range after.CurrentAccounts() {
		if !before.Permissions(acc.PubKey).NoPermissions() {
			continue
		}
		// an account the record lets in gets the read key, also when the record leaves it no permissions
		if !acc.Permissions.NoPermissions() || slices.ContainsFunc(acc.PermissionChanges, func(ch list.PermissionChange) bool {
			return ch.RecordId == recordId
		}) {
			return true
		}
	}
	knownInvites := before.InviteIds()
	if slices.ContainsFunc(after.InviteIds(), func(id string) bool {
		return !slices.Contains(knownInvites, id)
	}) {
		return true
	}
	knownRequests := before.RequestIds()
	// JoinRecords fails only when it decrypts
	joins, _ := after.JoinRecords(false)
	return slices.ContainsFunc(joins, func(rec list.RequestRecord) bool {
		return !slices.Contains(knownRequests, rec.RecordId)
	})
}
