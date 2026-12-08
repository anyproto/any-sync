//go:generate mockgen -destination mock_headstorage/mock_headstorage.go github.com/anyproto/any-sync/commonspace/headsync/headstorage HeadStorage,ParentEntryReader
package headstorage

import (
	"fmt"

	anystore "github.com/anyproto/any-store"
	"github.com/anyproto/any-store/anyenc"
	"github.com/anyproto/any-store/query"
	"golang.org/x/net/context"

	"github.com/anyproto/any-sync/util/storeutil"
)

const (
	headsKey            = "h"
	commonSnapshotKey   = "s"
	idKey               = "id"
	DeletedStatusKey    = "d"
	derivedStatusKey    = "r"
	parentIdKey         = "p"
	lastAddSeqKey       = "q"
	HeadsCollectionName = "heads"
)

type DeletedStatus int

const (
	DeletedStatusNotDeleted DeletedStatus = iota
	DeletedStatusQueued
	DeletedStatusDeleted
)

type HeadsEntry struct {
	Id             string
	Heads          []string
	CommonSnapshot string
	DeletedStatus  DeletedStatus
	IsDerived      bool
	ParentId       string
	LastAddSeq     uint64
}

type HeadsUpdate struct {
	Id             string
	Heads          []string
	CommonSnapshot *string
	DeletedStatus  *DeletedStatus
	IsDerived      *bool
	ParentId       *string
	LastAddSeq     *uint64
}

type EntryIterator func(entry HeadsEntry) (bool, error)

type IterOpts struct {
	Deleted       bool
	MinLastAddSeq uint64
}

type HeadStorage interface {
	AddObserver(observer Observer)
	IterateEntries(ctx context.Context, iterOpts IterOpts, iter EntryIterator) error
	GetEntry(ctx context.Context, id string) (HeadsEntry, error)
	GetEntriesByParentId(ctx context.Context, parentId string) ([]HeadsEntry, error)
	MaxLastAddSeq(ctx context.Context) (uint64, error)
	DeleteEntry(ctx context.Context, id string) error
	UpdateEntry(ctx context.Context, update HeadsUpdate) error
}

// ParentEntryReader optionally supports indexed lookups across multiple parents.
type ParentEntryReader interface {
	// A nil parentIds visits every entry with a string parent ID.
	// An empty, non-nil slice matches no entries.
	IterateParentEntries(ctx context.Context, parentIds []string, iter EntryIterator) error
}

type Observer interface {
	OnUpdate(update HeadsEntry)
}

type headStorage struct {
	store      anystore.DB
	headsColl  anystore.Collection
	observers  []Observer
	parserPool *anyenc.ParserPool
}

func New(ctx context.Context, store anystore.DB) (HeadStorage, error) {
	headsColl, err := store.Collection(ctx, HeadsCollectionName)
	if err != nil {
		return nil, err
	}
	st := &headStorage{
		store:      store,
		headsColl:  headsColl,
		parserPool: &anyenc.ParserPool{},
	}
	deletedIdx := anystore.IndexInfo{
		Name:   DeletedStatusKey,
		Fields: []string{DeletedStatusKey},
		Sparse: true,
	}
	parentIdx := anystore.IndexInfo{
		Name:   parentIdKey,
		Fields: []string{parentIdKey},
		Sparse: true,
	}
	lastAddSeqIdx := anystore.IndexInfo{
		Name:   lastAddSeqKey,
		Fields: []string{lastAddSeqKey},
	}
	if err := st.headsColl.EnsureIndex(ctx, deletedIdx); err != nil {
		return nil, err
	}
	if err := st.headsColl.EnsureIndex(ctx, parentIdx); err != nil {
		return nil, err
	}
	return st, st.headsColl.EnsureIndex(ctx, lastAddSeqIdx)
}

func (h *headStorage) AddObserver(observer Observer) {
	// no lock: observers are registered from a component's Init, and app.Start
	// finishes every Init before the first Run, so no goroutine can be
	// dispatching through UpdateEntry yet
	h.observers = append(h.observers, observer)
}

func (h *headStorage) IterateEntries(ctx context.Context, opts IterOpts, entryIter EntryIterator) error {
	var deletedFilter query.Filter
	if opts.Deleted {
		deletedFilter = query.Key{Path: []string{DeletedStatusKey}, Filter: query.NewComp(query.CompOpGte, int(DeletedStatusQueued))}
	} else {
		deletedFilter = query.Key{Path: []string{DeletedStatusKey}, Filter: query.Not{query.Exists{}}}
	}
	var qry query.Filter = deletedFilter
	sortKey := idKey
	if opts.MinLastAddSeq > 0 {
		qry = query.And{
			deletedFilter,
			query.Key{Path: []string{lastAddSeqKey}, Filter: query.NewComp(query.CompOpGt, int(opts.MinLastAddSeq))},
		}
		sortKey = lastAddSeqKey
	}
	iter, err := h.headsColl.Find(qry).Sort(sortKey).Iter(ctx)
	if err != nil {
		return fmt.Errorf("find iter: %w", err)
	}
	defer iter.Close()

	for iter.Next() {
		doc, err := iter.Doc()
		if err != nil {
			return fmt.Errorf("doc not found: %w", err)
		}
		cont, err := entryIter(entryFromVal(doc.Value()))
		if err != nil || !cont {
			return err
		}
	}
	return iter.Err()
}

func (h *headStorage) GetEntry(ctx context.Context, id string) (HeadsEntry, error) {
	doc, err := h.headsColl.FindId(ctx, id)
	if err != nil {
		return HeadsEntry{}, err
	}
	return entryFromVal(doc.Value()), nil
}

func (h *headStorage) UpdateEntry(ctx context.Context, update HeadsUpdate) (err error) {
	var (
		resultEntry HeadsEntry
		modResult   anystore.ModifyResult
	)
	defer func() {
		if err == nil && modResult.Modified > 0 {
			for _, observer := range h.observers {
				observer.OnUpdate(resultEntry)
			}
		}
	}()

	mod := query.ModifyFunc(func(a *anyenc.Arena, v *anyenc.Value) (result *anyenc.Value, modified bool, err error) {
		if update.DeletedStatus != nil {
			if storeutil.ModifyKey(v, DeletedStatusKey, a.NewNumberInt(int(*update.DeletedStatus))) {
				modified = true
			}
		}

		if update.CommonSnapshot != nil {
			if storeutil.ModifyKey(v, commonSnapshotKey, a.NewString(*update.CommonSnapshot)) {
				modified = true
			}
		}

		if update.Heads != nil {
			if storeutil.ModifyKey(v, headsKey, storeutil.NewStringArrayValue(update.Heads, a)) {
				modified = true
			}
		}

		if update.IsDerived != nil {
			var val *anyenc.Value
			if *update.IsDerived {
				val = a.NewTrue()
			} else {
				val = a.NewFalse()
			}
			if storeutil.ModifyKey(v, derivedStatusKey, val) {
				modified = true
			}
		}

		if update.ParentId != nil {
			if storeutil.ModifyKey(v, parentIdKey, a.NewString(*update.ParentId)) {
				modified = true
			}
		}

		if update.LastAddSeq != nil {
			if storeutil.ModifyKey(v, lastAddSeqKey, a.NewNumberInt(int(*update.LastAddSeq))) {
				modified = true
			}
		}

		resultEntry = entryFromVal(v)
		return v, modified, nil
	})
	modResult, err = h.headsColl.UpsertId(ctx, update.Id, mod)
	return
}

func (h *headStorage) MaxLastAddSeq(ctx context.Context) (uint64, error) {
	iter, err := h.headsColl.Find(nil).Sort("-" + lastAddSeqKey).Limit(1).Iter(ctx)
	if err != nil {
		return 0, err
	}
	defer iter.Close()
	if iter.Next() {
		doc, err := iter.Doc()
		if err != nil {
			return 0, err
		}
		return uint64(doc.Value().GetInt(lastAddSeqKey)), nil
	}
	return 0, iter.Err()
}

func (h *headStorage) DeleteEntry(ctx context.Context, id string) error {
	return h.headsColl.DeleteId(ctx, id)
}

func parentFilter(parentIds []string) query.Key {
	var filter query.Filter = query.TypeFilter{Type: anyenc.TypeString}
	if parentIds != nil {
		var arena anyenc.Arena
		ids := storeutil.NewStringArrayValue(parentIds, &arena)
		filter = query.NewInValue(ids.GetArray()...)
	}
	return query.Key{Path: []string{parentIdKey}, Filter: filter}
}

func (h *headStorage) IterateParentEntries(ctx context.Context, parentIds []string, entryIter EntryIterator) error {
	if parentIds != nil && len(parentIds) == 0 {
		return nil
	}
	iter, err := h.headsColl.Find(parentFilter(parentIds)).Iter(ctx)
	if err != nil {
		return fmt.Errorf("find with parent id: %w", err)
	}
	defer iter.Close()

	for iter.Next() {
		doc, err := iter.Doc()
		if err != nil {
			return fmt.Errorf("doc not found: %w", err)
		}
		cont, err := entryIter(entryFromVal(doc.Value()))
		if err != nil || !cont {
			return err
		}
	}
	return iter.Err()
}

func (h *headStorage) GetEntriesByParentId(ctx context.Context, parentId string) ([]HeadsEntry, error) {
	qry := query.Key{Path: []string{parentIdKey}, Filter: query.NewComp(query.CompOpEq, parentId)}
	iter, err := h.headsColl.Find(qry).Iter(ctx)
	if err != nil {
		return nil, fmt.Errorf("find by parent id: %w", err)
	}
	defer iter.Close()

	var entries []HeadsEntry
	for iter.Next() {
		doc, err := iter.Doc()
		if err != nil {
			return nil, fmt.Errorf("doc not found: %w", err)
		}
		entries = append(entries, entryFromVal(doc.Value()))
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

func entryFromVal(val *anyenc.Value) HeadsEntry {
	return HeadsEntry{
		Id:             val.GetString(idKey),
		Heads:          storeutil.StringsFromArrayValue(val, headsKey),
		CommonSnapshot: val.GetString(commonSnapshotKey),
		DeletedStatus:  DeletedStatus(val.GetInt(DeletedStatusKey)),
		IsDerived:      val.GetBool(derivedStatusKey),
		ParentId:       val.GetString(parentIdKey),
		LastAddSeq:     uint64(val.GetInt(lastAddSeqKey)),
	}
}
