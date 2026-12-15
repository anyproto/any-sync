// Package ldiff provides a container of elements with fixed id and changeable content.
// Diff can calculate the difference with another diff container (you can make it remote) with minimum hops and traffic.
//
//go:generate mockgen -destination mock_ldiff/mock_ldiff.go github.com/anyproto/any-sync/app/ldiff Diff,Remote
package ldiff

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math"
	"sync"

	"github.com/cespare/xxhash"
	"github.com/huandu/skiplist"
	"github.com/zeebo/blake3"

	"github.com/anyproto/any-sync/commonspace/spacesyncproto"
)

// Diff contains elements and can compare it with Remote diff
type Diff interface {
	Remote
	// Set adds or update elements in container
	Set(elements ...Element)
	// RemoveId removes element by id
	RemoveId(id string) error
	// Diff makes diff with remote container
	Diff(ctx context.Context, dl Remote) (newIds, changedIds, removedIds []string, err error)
	// DiffBelowRoot is Diff for a root hash known to differ: it starts at the ranges below the root,
	// so the remote's root summary is never requested
	DiffBelowRoot(ctx context.Context, dl Remote) (newIds, changedIds, removedIds []string, err error)
	// DiffBelowRootWithHeads is DiffBelowRoot that also tells the head the remote has for every changed id
	DiffBelowRootWithHeads(ctx context.Context, dl Remote) (res Differing, err error)
	// Elements retrieves all elements in the Diff
	Elements() []Element
	// Element returns an element by id
	Element(id string) (Element, error)
	// Ids retrieves ids of all elements in the Diff
	Ids() []string
	// Hash returns hash of all elements in the diff
	Hash() string
	// Len returns count of elements in the diff
	Len() int
	// DiffType returns the diff type (diff logic and parameters)
	DiffType() spacesyncproto.DiffType
}

// Differing is what a walk of the diff has found against a remote.
type Differing struct {
	NewIds, ChangedIds, RemovedIds []string
	// RemoteHeads are the heads the remote has for ChangedIds, in their order
	RemoteHeads []string
}

type CompareDiff interface {
	CompareDiff(ctx context.Context, dl Remote) (newIds, ourChangedIds, theirChangedIds, removedIds []string, err error)
	// CompareDiffWithHeads is CompareDiff that also tells the head the remote has for every new id
	CompareDiffWithHeads(ctx context.Context, dl Remote) (res Compared, err error)
	Diff
}

// Compared is what CompareDiff finds.
type Compared struct {
	NewIds, OurChangedIds, TheirChangedIds, RemovedIds []string
	// NewHeads are the heads the remote has for NewIds, in their order
	NewHeads []string
}

// New creates precalculated Diff container
//
// divideFactor - means how many hashes you want to ask for once
//
//	it must be 2 or greater
//	normal value usually between 4 and 64
//
// compareThreshold - means the maximum count of elements remote diff will send directly
//
//	if elements under range will be more - remote diff will send only hash
//	it must be 1 or greater
//	normal value between 8 and 64
//
// Less threshold and divideFactor - less traffic but more requests
func New(divideFactor, compareThreshold int) Diff {
	return newDiff(divideFactor, compareThreshold)
}

func newDiff(divideFactor, compareThreshold int) Diff {
	if divideFactor < 2 {
		divideFactor = 2
	}
	if compareThreshold < 1 {
		compareThreshold = 1
	}
	d := &diff{
		divideFactor:     divideFactor,
		compareThreshold: compareThreshold,
	}
	d.sl = skiplist.New(d)
	d.ranges = newHashRanges(divideFactor, compareThreshold, d.sl)
	d.ranges.dirty[d.ranges.topRange] = struct{}{}
	d.ranges.recalculateHashes()
	return d
}

var hashersPool = &sync.Pool{
	New: func() any {
		return blake3.New()
	},
}

var ErrElementNotFound = errors.New("ldiff: element not found")

// Element of data
type Element struct {
	Id   string
	Head string
}

// Range request to get RangeResult
type Range struct {
	From, To uint64
	Elements bool
	Limit    int
}

// RangeResult response for Range
type RangeResult struct {
	Hash     []byte
	Elements []Element
	Count    int
}

type element struct {
	Element
	hash uint64
}

// Remote interface for using in the Diff
type Remote interface {
	// Ranges calculates given ranges and return results
	Ranges(ctx context.Context, ranges []Range, resBuf []RangeResult) (results []RangeResult, err error)
}

// Diff contains elements and can compare it with Remote diff
type diff struct {
	sl               *skiplist.SkipList
	divideFactor     int
	compareThreshold int
	ranges           *hashRanges
	mu               sync.RWMutex
}

// Compare implements skiplist interface
func (d *diff) Compare(lhs, rhs interface{}) int {
	lhe := lhs.(*element)
	rhe := rhs.(*element)
	if lhe.Id == rhe.Id {
		return 0
	}
	if lhe.hash > rhe.hash {
		return 1
	} else if lhe.hash < rhe.hash {
		return -1
	}
	if lhe.Id > rhe.Id {
		return 1
	} else {
		return -1
	}
}

func (d *diff) DiffType() spacesyncproto.DiffType {
	return spacesyncproto.DiffType_V3
}

// CalcScore implements skiplist interface
func (d *diff) CalcScore(key interface{}) float64 {
	return 0
}

// Set adds or update element in container
func (d *diff) Set(elements ...Element) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, e := range elements {
		hash := xxhash.Sum64([]byte(e.Id))
		el := &element{Element: e, hash: hash}
		if cur := d.sl.Get(el); cur != nil {
			// known id: counts and division stay, only the leaf hash changes;
			// the skiplist orders by id hash, so the head can change in place
			curEl := cur.Key().(*element)
			if curEl.Head == e.Head {
				continue
			}
			curEl.Head = e.Head
			d.ranges.updateElement(hash)
			continue
		}
		d.sl.Set(el, nil)
		d.ranges.addElement(hash)
	}
	d.ranges.recalculateHashes()
}

func (d *diff) Ids() (ids []string) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	ids = make([]string, 0, d.sl.Len())

	cur := d.sl.Front()
	for cur != nil {
		el := cur.Key().(*element).Element
		ids = append(ids, el.Id)
		cur = cur.Next()
	}
	return
}

func (d *diff) Len() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.sl.Len()
}

func (d *diff) Elements() (elements []Element) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	elements = make([]Element, 0, d.sl.Len())

	cur := d.sl.Front()
	for cur != nil {
		el := cur.Key().(*element).Element
		elements = append(elements, el)
		cur = cur.Next()
	}
	return
}

func (d *diff) Element(id string) (Element, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	el := d.sl.Get(&element{Element: Element{Id: id}, hash: xxhash.Sum64([]byte(id))})
	if el == nil {
		return Element{}, ErrElementNotFound
	}
	if e, ok := el.Key().(*element); ok {
		return e.Element, nil
	}
	return Element{}, ErrElementNotFound
}

func (d *diff) Hash() string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return hex.EncodeToString(d.ranges.hash())
}

// RemoveId removes element by id
func (d *diff) RemoveId(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	hash := xxhash.Sum64([]byte(id))
	el := &element{Element: Element{
		Id: id,
	}, hash: hash}
	if d.sl.Remove(el) == nil {
		return ErrElementNotFound
	}
	d.ranges.removeElement(hash)
	d.ranges.recalculateHashes()
	return nil
}

func (d *diff) getRange(r Range) (rr RangeResult) {
	rng := d.ranges.getRange(r.From, r.To)
	// if we have the division for this range
	if rng != nil {
		rr.Hash = rng.hash
		rr.Count = rng.elements
		if !r.Elements {
			return
		}
	}
	el := d.sl.Find(&element{hash: r.From})
	rr.Elements = make([]Element, 0, d.divideFactor)
	for el != nil && el.Key().(*element).hash <= r.To {
		elem := el.Key().(*element).Element
		el = el.Next()
		rr.Elements = append(rr.Elements, elem)
	}
	rr.Count = len(rr.Elements)
	if rng == nil {
		// a range below a leaf hashes like a leaf holding the same elements,
		// so only an empty one compares equal to an empty leaf
		rr.Hash = elementsHash(rr.Elements)
	}
	return
}

// Ranges calculates given ranges and return results
func (d *diff) Ranges(ctx context.Context, ranges []Range, resBuf []RangeResult) (results []RangeResult, err error) {
	d.mu.RLock()
	defer d.mu.RUnlock()

	results = resBuf[:0]
	for _, r := range ranges {
		results = append(results, d.getRange(r))
	}
	return
}

type diffCtx struct {
	newIds, changedIds, theirChangedIds, removedIds []string
	// remoteHeads are the heads the remote has for changedIds, newHeads for newIds;
	// collected when withHeads is set
	remoteHeads, newHeads []string

	toSend, prepare []Range
	myRes, otherRes []RangeResult
	compareFunc     func(dctx *diffCtx, my, other []Element)
	withHeads       bool
}

var (
	errMismatched         = errors.New("query and results mismatched")
	errIncompleteElements = errors.New("remote returned an incomplete element list")
)

// Diff makes diff with remote container
func (d *diff) Diff(ctx context.Context, dl Remote) (newIds, changedIds, removedIds []string, err error) {
	dctx := &diffCtx{compareFunc: d.compareElementsEqual}
	dctx.toSend = append(dctx.toSend, Range{From: 0, To: math.MaxUint64})
	if err = d.walk(ctx, dl, dctx); err != nil {
		return
	}
	return dctx.newIds, dctx.changedIds, dctx.removedIds, nil
}

func (d *diff) DiffBelowRoot(ctx context.Context, dl Remote) (newIds, changedIds, removedIds []string, err error) {
	dctx := &diffCtx{compareFunc: d.compareElementsEqual}
	for _, tuple := range genTupleRanges(0, math.MaxUint64, d.divideFactor) {
		dctx.toSend = append(dctx.toSend, Range{From: tuple.from, To: tuple.to})
	}
	if err = d.walk(ctx, dl, dctx); err != nil {
		return
	}
	return dctx.newIds, dctx.changedIds, dctx.removedIds, nil
}

func (d *diff) DiffBelowRootWithHeads(ctx context.Context, dl Remote) (res Differing, err error) {
	dctx := &diffCtx{compareFunc: d.compareElementsEqual, withHeads: true}
	for _, tuple := range genTupleRanges(0, math.MaxUint64, d.divideFactor) {
		dctx.toSend = append(dctx.toSend, Range{From: tuple.from, To: tuple.to})
	}
	if err = d.walk(ctx, dl, dctx); err != nil {
		return
	}
	return Differing{NewIds: dctx.newIds, ChangedIds: dctx.changedIds, RemovedIds: dctx.removedIds, RemoteHeads: dctx.remoteHeads}, nil
}

func (d *diff) CompareDiff(ctx context.Context, dl Remote) (newIds, ourChangedIds, theirChangedIds, removedIds []string, err error) {
	dctx := &diffCtx{compareFunc: d.compareElementsGreater}
	dctx.toSend = append(dctx.toSend, Range{From: 0, To: math.MaxUint64})
	if err = d.walk(ctx, dl, dctx); err != nil {
		return
	}
	return dctx.newIds, dctx.changedIds, dctx.theirChangedIds, dctx.removedIds, nil
}

func (d *diff) CompareDiffWithHeads(ctx context.Context, dl Remote) (res Compared, err error) {
	dctx := &diffCtx{compareFunc: d.compareElementsGreater, withHeads: true}
	dctx.toSend = append(dctx.toSend, Range{From: 0, To: math.MaxUint64})
	if err = d.walk(ctx, dl, dctx); err != nil {
		return
	}
	return Compared{
		NewIds:          dctx.newIds,
		OurChangedIds:   dctx.changedIds,
		TheirChangedIds: dctx.theirChangedIds,
		RemovedIds:      dctx.removedIds,
		NewHeads:        dctx.newHeads,
	}, nil
}

// walk compares the ranges in dctx.toSend with the remote and descends until the differing elements are known
func (d *diff) walk(ctx context.Context, dl Remote, dctx *diffCtx) (err error) {
	for len(dctx.toSend) > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if dctx.otherRes, err = dl.Ranges(ctx, dctx.toSend, dctx.otherRes); err != nil {
			return
		}
		if dctx.myRes, err = d.Ranges(ctx, dctx.toSend, dctx.myRes); err != nil {
			return
		}
		if len(dctx.otherRes) != len(dctx.toSend) || len(dctx.myRes) != len(dctx.toSend) {
			return errMismatched
		}
		for i, r := range dctx.toSend {
			if err = d.compareResults(dctx, r, dctx.myRes[i], dctx.otherRes[i]); err != nil {
				return
			}
		}
		dctx.toSend, dctx.prepare = dctx.prepare, dctx.toSend
		dctx.prepare = dctx.prepare[:0]
	}
	return nil
}

func (d *diff) compareResults(dctx *diffCtx, r Range, myRes, otherRes RangeResult) error {
	// a remote answers a request for elements with all of them; asking again would loop
	if r.Elements && len(otherRes.Elements) != otherRes.Count {
		return errIncompleteElements
	}
	// equal hashes - do nothing; two nil hashes are equal only for two empty ranges,
	// as older peers answer a range below their leaf with its elements and no hash
	if bytes.Equal(myRes.Hash, otherRes.Hash) && (myRes.Hash != nil || myRes.Count == 0 && otherRes.Count == 0) {
		return nil
	}

	// other has elements
	if len(otherRes.Elements) == otherRes.Count {
		if len(myRes.Elements) == myRes.Count {
			dctx.compareFunc(dctx, myRes.Elements, otherRes.Elements)
		} else {
			r.Elements = true
			d.mu.RLock()
			myElements := d.getRange(r).Elements
			d.mu.RUnlock()
			dctx.compareFunc(dctx, myElements, otherRes.Elements)
		}
		return nil
	}
	if otherRes.Count <= d.compareThreshold && len(otherRes.Elements) == 0 || len(myRes.Elements) == myRes.Count {
		r.Elements = true
		dctx.prepare = append(dctx.prepare, r)
		return nil
	}
	rangeTuples := genTupleRanges(r.From, r.To, d.divideFactor)
	for _, tuple := range rangeTuples {
		dctx.prepare = append(dctx.prepare, Range{From: tuple.from, To: tuple.to})
	}
	return nil
}

func (d *diff) compareElementsEqual(dctx *diffCtx, my, other []Element) {
	find := func(list map[string]string, targetEl Element) (has, eq bool) {
		if head, ok := list[targetEl.Id]; ok {
			return true, head == targetEl.Head
		}
		return false, false
	}

	toMap := func(els []Element) map[string]string {
		result := make(map[string]string, len(els))
		for _, el := range els {
			result[el.Id] = el.Head
		}
		return result
	}

	otherMap := toMap(other)
	for _, el := range my {
		has, eq := find(otherMap, el)
		if !has {
			dctx.removedIds = append(dctx.removedIds, el.Id)
			continue
		} else {
			if !eq {
				dctx.changedIds = append(dctx.changedIds, el.Id)
				if dctx.withHeads {
					dctx.remoteHeads = append(dctx.remoteHeads, otherMap[el.Id])
				}
			}
		}
	}

	myMap := toMap(my)
	for _, el := range other {
		if has, _ := find(myMap, el); !has {
			dctx.newIds = append(dctx.newIds, el.Id)
		}
	}
}

func (d *diff) compareElementsGreater(dctx *diffCtx, my, other []Element) {
	find := func(list []Element, targetEl Element) (has, equal, greater bool) {
		for _, el := range list {
			if el.Id == targetEl.Id {
				if el.Head == targetEl.Head {
					return true, true, false
				}
				return true, false, el.Head > targetEl.Head
			}
		}
		return false, false, false
	}

	for _, el := range my {
		has, eq, theirGreater := find(other, el)
		if !has {
			dctx.removedIds = append(dctx.removedIds, el.Id)
			continue
		} else {
			if eq {
				continue
			}
			if theirGreater {
				dctx.theirChangedIds = append(dctx.theirChangedIds, el.Id)
			} else {
				dctx.changedIds = append(dctx.changedIds, el.Id)
			}
		}
	}

	for _, el := range other {
		if has, _, _ := find(my, el); !has {
			dctx.newIds = append(dctx.newIds, el.Id)
			if dctx.withHeads {
				dctx.newHeads = append(dctx.newHeads, el.Head)
			}
		}
	}
}
