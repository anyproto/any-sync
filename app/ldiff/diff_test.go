package ldiff

import (
	"context"
	"fmt"
	"math"
	"sort"
	"testing"

	"github.com/cespare/xxhash"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/exp/slices"
)

func TestDiff_fillRange(t *testing.T) {
	d := New(4, 4).(*diff)
	for i := 0; i < 10; i++ {
		el := Element{
			Id:   fmt.Sprint(i),
			Head: fmt.Sprint("h", i),
		}
		d.Set(el)
	}
	t.Log(d.sl.Len())

	t.Run("elements", func(t *testing.T) {
		r := Range{From: 0, To: math.MaxUint64}
		res := d.getRange(r)
		assert.NotNil(t, res.Hash)
		assert.Equal(t, res.Count, 10)
	})
}

func TestDiff_Diff(t *testing.T) {
	ctx := context.Background()
	t.Run("basic", func(t *testing.T) {
		d1 := New(16, 16)
		d2 := New(16, 16)
		for i := 0; i < 1000; i++ {
			id := fmt.Sprint(i)
			head := uuid.NewString()
			d1.Set(Element{
				Id:   id,
				Head: head,
			})
			d2.Set(Element{
				Id:   id,
				Head: head,
			})
		}

		newIds, changedIds, removedIds, err := d1.Diff(ctx, d2)
		require.NoError(t, err)
		assert.Len(t, newIds, 0)
		assert.Len(t, changedIds, 0)
		assert.Len(t, removedIds, 0)

		d2.Set(Element{
			Id:   "newD1",
			Head: "newD1",
		})
		d2.Set(Element{
			Id:   "1",
			Head: "changed",
		})
		require.NoError(t, d2.RemoveId("0"))

		newIds, changedIds, removedIds, err = d1.Diff(ctx, d2)
		require.NoError(t, err)
		assert.Len(t, newIds, 1)
		assert.Len(t, changedIds, 1)
		assert.Len(t, removedIds, 1)
	})
	t.Run("complex", func(t *testing.T) {
		d1 := New(16, 128)
		d2 := New(16, 128)
		length := 10000
		for i := 0; i < length; i++ {
			id := fmt.Sprint(i)
			head := uuid.NewString()
			d1.Set(Element{
				Id:   id,
				Head: head,
			})
		}

		newIds, changedIds, removedIds, err := d1.Diff(ctx, d2)
		require.NoError(t, err)
		assert.Len(t, newIds, 0)
		assert.Len(t, changedIds, 0)
		assert.Len(t, removedIds, length)

		for i := 0; i < length; i++ {
			id := fmt.Sprint(i)
			head := uuid.NewString()
			d2.Set(Element{
				Id:   id,
				Head: head,
			})
		}

		newIds, changedIds, removedIds, err = d1.Diff(ctx, d2)
		require.NoError(t, err)
		assert.Len(t, newIds, 0)
		assert.Len(t, changedIds, length)
		assert.Len(t, removedIds, 0)

		for i := 0; i < length; i++ {
			id := fmt.Sprint(i)
			head := uuid.NewString()
			d2.Set(Element{
				Id:   id,
				Head: head,
			})
		}

		res, err := d1.Ranges(
			context.Background(),
			[]Range{{From: 0, To: math.MaxUint64, Elements: true}},
			nil)
		require.NoError(t, err)
		require.Len(t, res, 1)
		for i, el := range res[0].Elements {
			if i < length/2 {
				continue
			}
			id := el.Id
			head := el.Head
			d2.Set(Element{
				Id:   id,
				Head: head,
			})
		}

		newIds, changedIds, removedIds, err = d1.Diff(ctx, d2)
		require.NoError(t, err)
		assert.Len(t, newIds, 0)
		assert.Len(t, changedIds, length/2)
		assert.Len(t, removedIds, 0)
	})
	t.Run("compare diff", func(t *testing.T) {
		d1 := New(16, 128).(CompareDiff)
		d2 := New(16, 128)

		length := 10000
		for i := 0; i < length; i++ {
			id := fmt.Sprint(i)
			head := "a" + uuid.NewString()
			d1.Set(Element{
				Id:   id,
				Head: head,
			})
		}
		for i := 0; i < length; i++ {
			id := fmt.Sprint(i)
			head := "b" + uuid.NewString()
			d2.Set(Element{
				Id:   id,
				Head: head,
			})
		}

		newIds, changedIds, theirChangedIds, removedIds, err := d1.CompareDiff(ctx, d2)
		require.NoError(t, err)
		assert.Len(t, newIds, 0)
		assert.Len(t, changedIds, 0)
		assert.Len(t, theirChangedIds, length)
		assert.Len(t, removedIds, 0)
	})
	t.Run("empty", func(t *testing.T) {
		d1 := New(16, 16)
		d2 := New(16, 16)
		newIds, changedIds, removedIds, err := d1.Diff(ctx, d2)
		require.NoError(t, err)
		assert.Len(t, newIds, 0)
		assert.Len(t, changedIds, 0)
		assert.Len(t, removedIds, 0)
	})
	t.Run("one empty", func(t *testing.T) {
		d1 := New(4, 4)
		d2 := New(4, 4)
		length := 10000
		for i := 0; i < length; i++ {
			d2.Set(Element{
				Id:   fmt.Sprint(i),
				Head: uuid.NewString(),
			})
		}
		newIds, changedIds, removedIds, err := d1.Diff(ctx, d2)
		require.NoError(t, err)
		assert.Len(t, newIds, length)
		assert.Len(t, changedIds, 0)
		assert.Len(t, removedIds, 0)
	})
	t.Run("not intersecting", func(t *testing.T) {
		d1 := New(16, 16)
		d2 := New(16, 16)
		length := 10000
		for i := 0; i < length; i++ {
			d1.Set(Element{
				Id:   fmt.Sprint(i),
				Head: uuid.NewString(),
			})
		}
		for i := length; i < length*2; i++ {
			d2.Set(Element{
				Id:   fmt.Sprint(i),
				Head: uuid.NewString(),
			})
		}
		newIds, changedIds, removedIds, err := d1.Diff(ctx, d2)
		require.NoError(t, err)
		assert.Len(t, newIds, length)
		assert.Len(t, changedIds, 0)
		assert.Len(t, removedIds, length)
	})
	t.Run("context cancel", func(t *testing.T) {
		d1 := New(4, 4)
		d2 := New(4, 4)
		for i := 0; i < 10; i++ {
			d2.Set(Element{
				Id:   fmt.Sprint(i),
				Head: uuid.NewString(),
			})
		}
		var cancel func()
		ctx, cancel = context.WithCancel(ctx)
		cancel()
		_, _, _, err := d1.Diff(ctx, d2)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

func TestDiff_DiffBelowRoot(t *testing.T) {
	ctx := context.Background()
	els := make([]Element, 5000)
	for i := range els {
		els[i] = Element{Id: fmt.Sprintf("id%d", i), Head: "h"}
	}
	build := func(els []Element) Diff {
		d := New(32, 256)
		d.Set(els...)
		return d
	}
	for name, tc := range map[string]struct{ local, remote []Element }{
		"few differences": {els[:4995], append(append([]Element{}, els[5:]...), Element{Id: "id1", Head: "changed"})},
		"empty local":     {nil, els[:3]},
		"empty remote":    {els, nil},
		"tiny remote":     {els, els[:1]},
		"equal":           {els, els},
	} {
		t.Run(name, func(t *testing.T) {
			local, remote := build(tc.local), build(tc.remote)
			wantNew, wantChanged, wantRemoved, err := local.Diff(ctx, remote)
			require.NoError(t, err)
			requests := &rangeRequests{Remote: remote}
			newIds, changedIds, removedIds, err := local.DiffBelowRoot(ctx, requests)
			require.NoError(t, err)
			require.ElementsMatch(t, wantNew, newIds)
			require.ElementsMatch(t, wantChanged, changedIds)
			require.ElementsMatch(t, wantRemoved, removedIds)
			require.False(t, requests.root, "the root was requested")
			require.Equal(t, 32, requests.first)
			if name == "equal" {
				require.Equal(t, 1, requests.calls)
			}
		})
	}
	t.Run("context cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		_, _, _, err := build(els).DiffBelowRoot(ctx, build(nil))
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestDiff_DiffBelowRootWithHeads(t *testing.T) {
	ctx := context.Background()
	local, remote := New(32, 256), New(32, 256)
	for i := range 5000 {
		el := Element{Id: fmt.Sprintf("id%d", i), Head: "h"}
		local.Set(el)
		switch {
		case i%500 == 0:
			// the remote has another head
			el.Head = fmt.Sprintf("remote%d", i)
		case i%700 == 1:
			// the remote lacks the element
			continue
		}
		remote.Set(el)
	}
	remote.Set(Element{Id: "new", Head: "h"})

	wantNew, wantChanged, wantRemoved, err := local.DiffBelowRoot(ctx, remote)
	require.NoError(t, err)
	require.Len(t, wantChanged, 10)
	requests := &rangeRequests{Remote: remote}
	res, err := local.DiffBelowRootWithHeads(ctx, requests)
	require.NoError(t, err)
	require.Equal(t, wantNew, res.NewIds)
	require.Equal(t, wantChanged, res.ChangedIds)
	require.Equal(t, wantRemoved, res.RemovedIds)
	require.False(t, requests.root, "the root was requested")
	require.Len(t, res.RemoteHeads, len(res.ChangedIds))
	for i, id := range res.ChangedIds {
		el, err := remote.Element(id)
		require.NoError(t, err)
		require.Equal(t, el.Head, res.RemoteHeads[i], id)
	}

	t.Run("context cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err := local.DiffBelowRootWithHeads(ctx, remote)
		require.ErrorIs(t, err, context.Canceled)
	})
}

// rangeRequests records what a diff asks the remote for
type rangeRequests struct {
	Remote
	calls, first int
	root         bool
}

func (r *rangeRequests) Ranges(ctx context.Context, ranges []Range, resBuf []RangeResult) ([]RangeResult, error) {
	r.calls++
	if r.calls == 1 {
		r.first = len(ranges)
	}
	for _, rg := range ranges {
		if rg.From == 0 && rg.To == math.MaxUint64 {
			r.root = true
		}
	}
	return r.Remote.Ranges(ctx, ranges, resBuf)
}

func TestDiff_RangeBelowLeaf(t *testing.T) {
	ctx := context.Background()
	const bucketBits, childBits = 5, 10
	inBucket := func(hash uint64) bool { return hash>>(64-bucketBits) == 0 }
	inChild := func(hash uint64) bool { return hash>>(64-childBits) == 0 }
	// b divides root bucket 0 and holds nothing in its child 0, where a holds its only id
	b := New(32, 256).(CompareDiff)
	for _, id := range idsMatching(257, func(hash uint64) bool { return inBucket(hash) && !inChild(hash) }) {
		b.Set(Element{Id: id, Head: "h"})
	}
	onlyA := idsMatching(1, inChild)[0]
	a := New(32, 256).(CompareDiff)
	a.Set(Element{Id: onlyA, Head: "h"})
	child := prefixTuple(0, childBits)

	t.Run("hashes like a leaf", func(t *testing.T) {
		below, err := a.Ranges(ctx, []Range{{From: child.from, To: child.to}}, nil)
		require.NoError(t, err)
		require.Equal(t, []Element{{Id: onlyA, Head: "h"}}, below[0].Elements)
		require.Equal(t, 1, below[0].Count)
		// the same range is a leaf once bucket 0 is divided
		c := New(32, 256)
		c.Set(b.Elements()...)
		c.Set(Element{Id: onlyA, Head: "h"})
		leaf, err := c.Ranges(ctx, []Range{{From: child.from, To: child.to}}, nil)
		require.NoError(t, err)
		require.Empty(t, leaf[0].Elements)
		require.NotEmpty(t, leaf[0].Hash)
		require.Equal(t, leaf[0].Hash, below[0].Hash)

		empty, err := a.Ranges(ctx, []Range{{From: child.to + 1, To: 2*child.to + 1}}, nil)
		require.NoError(t, err)
		require.Nil(t, empty[0].Hash)
		require.Zero(t, empty[0].Count)
	})
	t.Run("differs from an empty leaf", func(t *testing.T) {
		newIds, changedIds, removedIds, err := a.Diff(ctx, b)
		require.NoError(t, err)
		require.Len(t, newIds, 257)
		require.Empty(t, changedIds)
		require.Equal(t, []string{onlyA}, removedIds)

		newIds, changedIds, removedIds, err = b.Diff(ctx, a)
		require.NoError(t, err)
		require.Equal(t, []string{onlyA}, newIds)
		require.Empty(t, changedIds)
		require.Len(t, removedIds, 257)

		newIds, ourChangedIds, theirChangedIds, removedIds, err := a.CompareDiff(ctx, b)
		require.NoError(t, err)
		require.Len(t, newIds, 257)
		require.Empty(t, ourChangedIds)
		require.Empty(t, theirChangedIds)
		require.Equal(t, []string{onlyA}, removedIds)
	})
	t.Run("equals a leaf with the same elements", func(t *testing.T) {
		c := New(32, 256)
		c.Set(b.Elements()...)
		c.Set(Element{Id: onlyA, Head: "h"})
		// the walk reaches child 0 of bucket 0, held below a leaf by a and as a leaf by c:
		// equal hashes settle it without fetching elements
		remote := &elementRequests{Remote: c, ranges: map[rangeTuple]int{}}
		newIds, changedIds, removedIds, err := a.Diff(ctx, remote)
		require.NoError(t, err)
		require.Len(t, newIds, 257)
		require.Empty(t, changedIds)
		require.Empty(t, removedIds)
		for rg := range remote.ranges {
			require.Falsef(t, rg.from <= child.to && child.from <= rg.to, "elements of %x-%x were requested", rg.from, rg.to)
		}
	})
}

// elementRequests counts the ranges requested with elements
type elementRequests struct {
	Remote
	ranges map[rangeTuple]int
}

func (r *elementRequests) Ranges(ctx context.Context, ranges []Range, resBuf []RangeResult) ([]RangeResult, error) {
	for _, rg := range ranges {
		if rg.Elements {
			r.ranges[rangeTuple{from: rg.From, to: rg.To}]++
		}
	}
	return r.Remote.Ranges(ctx, ranges, resBuf)
}

func TestDiff_ConcurrentSet(t *testing.T) {
	ctx := context.Background()
	// the remote fills root bucket 0 beyond the threshold and leaves the other buckets empty,
	// so the local side reads its own elements of those buckets while comparing
	remote := New(16, 16)
	for _, id := range idsWithPrefix(0, 4, 17) {
		remote.Set(Element{Id: id, Head: id})
	}
	local := New(16, 16).(CompareDiff)
	els := make([]Element, 20000)
	for i := range els {
		els[i] = Element{Id: fmt.Sprintf("l%d", i), Head: "h"}
	}
	local.Set(els...)
	newIds, _, removedIds, err := local.Diff(ctx, remote)
	require.NoError(t, err)
	require.Len(t, newIds, 17)
	require.Len(t, removedIds, len(els))

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 3000; i++ {
			local.Set(Element{Id: fmt.Sprintf("n%d", i), Head: "h"})
			switch i % 3 {
			case 0:
				_ = local.RemoveId(els[i].Id)
			case 1:
				local.Set(Element{Id: els[i].Id, Head: fmt.Sprintf("h%d", i)})
			}
		}
	}()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		_, _, _, err = local.Diff(ctx, remote)
		require.NoError(t, err)
		_, _, _, _, err = local.CompareDiff(ctx, remote)
		require.NoError(t, err)
	}
}

func BenchmarkDiff_Ranges(b *testing.B) {
	d := New(16, 16)
	for i := 0; i < 10000; i++ {
		id := fmt.Sprint(i)
		head := uuid.NewString()
		d.Set(Element{
			Id:   id,
			Head: head,
		})
	}
	ctx := context.Background()
	b.ResetTimer()
	b.ReportAllocs()
	var resBuf []RangeResult
	var ranges = []Range{{From: 0, To: math.MaxUint64}}
	for i := 0; i < b.N; i++ {
		d.Ranges(ctx, ranges, resBuf)
		resBuf = resBuf[:0]
	}
}

func TestDiff_Hash(t *testing.T) {
	d := New(16, 16)
	h1 := d.Hash()
	assert.NotEmpty(t, h1)
	d.Set(Element{Id: "1"})
	h2 := d.Hash()
	assert.NotEmpty(t, h2)
	assert.NotEqual(t, h1, h2)
}

func TestDiff_Element(t *testing.T) {
	d := New(16, 16)
	for i := 0; i < 10; i++ {
		d.Set(Element{Id: fmt.Sprint("id", i), Head: fmt.Sprint("head", i)})
	}
	_, err := d.Element("not found")
	assert.Equal(t, ErrElementNotFound, err)

	el, err := d.Element("id5")
	require.NoError(t, err)
	assert.Equal(t, "head5", el.Head)

	d.Set(Element{"id5", "otherHead"})
	el, err = d.Element("id5")
	require.NoError(t, err)
	assert.Equal(t, "otherHead", el.Head)
}

func TestDiff_Ids(t *testing.T) {
	d := New(16, 16)
	var ids []string
	for i := 0; i < 10; i++ {
		id := fmt.Sprint("id", i)
		d.Set(Element{Id: id, Head: fmt.Sprint("head", i)})
		ids = append(ids, id)
	}
	gotIds := d.Ids()
	sort.Strings(gotIds)
	assert.Equal(t, ids, gotIds)
	assert.Equal(t, len(ids), d.Len())
}

func TestDiff_Elements(t *testing.T) {
	d := New(16, 16)
	var els []Element
	for i := 0; i < 10; i++ {
		id := fmt.Sprint("id", i)
		el := Element{Id: id, Head: fmt.Sprint("head", i)}
		d.Set(el)
		els = append(els, el)
	}
	gotEls := d.Elements()
	sort.Slice(gotEls, func(i, j int) bool {
		return gotEls[i].Id < gotEls[j].Id
	})
	assert.Equal(t, els, gotEls)
}

func TestRangesAddRemove(t *testing.T) {
	length := 10000
	divideFactor := 4
	compareThreshold := 4
	addTwice := func() string {
		d := New(divideFactor, compareThreshold)
		var els []Element
		for i := 0; i < length; i++ {
			if i < length/20 {
				continue
			}
			els = append(els, Element{
				Id:   fmt.Sprint(i),
				Head: fmt.Sprint("h", i),
			})
		}
		d.Set(els...)
		els = els[:0]
		for i := 0; i < length/20; i++ {
			els = append(els, Element{
				Id:   fmt.Sprint(i),
				Head: fmt.Sprint("h", i),
			})
		}
		d.Set(els...)
		return d.Hash()
	}
	addOnce := func() string {
		d := New(divideFactor, compareThreshold)
		var els []Element
		for i := 0; i < length; i++ {
			els = append(els, Element{
				Id:   fmt.Sprint(i),
				Head: fmt.Sprint("h", i),
			})
		}
		d.Set(els...)
		return d.Hash()
	}
	addRemove := func() string {
		d := New(divideFactor, compareThreshold)
		var els []Element
		for i := 0; i < length; i++ {
			els = append(els, Element{
				Id:   fmt.Sprint(i),
				Head: fmt.Sprint("h", i),
			})
		}
		d.Set(els...)
		for i := 0; i < length/20; i++ {
			err := d.RemoveId(fmt.Sprint(i))
			require.NoError(t, err)
		}
		els = els[:0]
		for i := 0; i < length/20; i++ {
			els = append(els, Element{
				Id:   fmt.Sprint(i),
				Head: fmt.Sprint("h", i),
			})
		}
		d.Set(els...)
		return d.Hash()
	}
	require.Equal(t, addTwice(), addOnce(), addRemove())
}

func printBestParams() {
	numTests := 10
	length := 100000
	calcParams := func(divideFactor, compareThreshold, length int) (total, maxLevel, avgLevel, zeroEls int) {
		d := New(divideFactor, compareThreshold).(*diff)
		var els []Element
		for i := 0; i < length; i++ {
			els = append(els, Element{
				Id:   uuid.NewString(),
				Head: uuid.NewString(),
			})
		}
		d.Set(els...)
		for _, rng := range d.ranges.ranges {
			if rng.elements == 0 {
				zeroEls++
			}
			if rng.level > maxLevel {
				maxLevel = rng.level
			}
			avgLevel += rng.level
		}
		total = len(d.ranges.ranges)
		avgLevel = avgLevel / total
		return
	}
	type result struct {
		divFactor, compThreshold, numRanges, maxLevel, avgLevel, zeroEls int
	}
	sf := func(i, j result) int {
		if i.numRanges < j.numRanges {
			return -1
		} else if i.numRanges == j.numRanges {
			return 0
		} else {
			return 1
		}
	}
	var results []result
	for divFactor := 0; divFactor < 6; divFactor++ {
		df := 1 << divFactor
		for compThreshold := 0; compThreshold < 10; compThreshold++ {
			ct := 1 << compThreshold
			fmt.Println("starting, df:", df, "ct:", ct)
			var rngs []result
			for i := 0; i < numTests; i++ {
				total, maxLevel, avgLevel, zeroEls := calcParams(df, ct, length)
				rngs = append(rngs, result{
					divFactor:     df,
					compThreshold: ct,
					numRanges:     total,
					maxLevel:      maxLevel,
					avgLevel:      avgLevel,
					zeroEls:       zeroEls,
				})
			}
			slices.SortFunc(rngs, sf)
			ranges := rngs[len(rngs)/2]
			results = append(results, ranges)
		}
	}
	slices.SortFunc(results, sf)
	fmt.Println(results)
	// 100000 - [{16 512 273 2 1 0} {4 512 341 4 3 0} {2 512 511 8 7 0} {1 512 511 8 7 0}
	// {8 256 585 3 2 0} {8 512 585 3 2 0} {1 256 1023 9 8 0} {2 256 1023 9 8 0}
	// {32 256 1057 2 1 0} {32 512 1057 2 1 0} {32 128 1089 3 1 0} {4 256 1365 5 4 0}
	// {4 128 1369 6 4 0} {2 128 2049 11 9 0} {1 128 2049 11 9 0} {1 64 4157 12 10 0}
	// {2 64 4159 12 10 0} {16 128 4369 3 2 0} {16 64 4369 3 2 0} {16 256 4369 3 2 0}
	// {8 64 4681 4 3 0} {8 128 4681 4 3 0} {4 64 5461 6 5 0} {4 32 6389 7 5 0}
	// {8 32 6505 5 4 17} {16 32 8033 4 3 374} {2 32 8619 13 11 0} {1 32 8621 13 11 0}
	// {2 16 17837 15 12 0} {1 16 17847 15 12 0} {4 16 21081 8 6 22} {32 64 33825 3 2 1578}
	// {32 32 33825 3 2 1559} {32 16 33825 3 2 1518} {8 16 35881 5 4 1313} {16 16 66737 4 3 13022}]
	// 1000000 - [{8 256 11753 5 4 0}]
	// 1000000 - [{16 128 69905 4 3 0}]
	// 1000000 - [{32 256 33825 3 2 0}]
}

// olderPeer answers like a peer whose getRange leaves the hash of a range below its leaf nil.
// In its first round, range 0 reports a division the peer no longer has, as after a merge between rounds.
type olderPeer struct {
	d     *diff
	round int
}

func (o *olderPeer) Ranges(ctx context.Context, ranges []Range, resBuf []RangeResult) ([]RangeResult, error) {
	o.round++
	o.d.mu.RLock()
	defer o.d.mu.RUnlock()
	res := resBuf[:0]
	for i, r := range ranges {
		rr := o.d.getRange(r)
		if o.d.ranges.getRange(r.From, r.To) == nil {
			rr.Hash = nil
		}
		if o.round == 1 && i == 0 {
			rr.Count, rr.Hash, rr.Elements = 300, []byte{1}, nil
		}
		res = append(res, rr)
	}
	return res, nil
}

func idInRange(prefix string, from, to uint64) string {
	for i := 0; ; i++ {
		id := fmt.Sprintf("%s%d", prefix, i)
		if h := xxhash.Sum64String(id); h >= from && h <= to {
			return id
		}
	}
}

func TestDiff_nilHashBelowLeafOfOlderPeer(t *testing.T) {
	top := genTupleRanges(0, math.MaxUint64, 32)
	sub := genTupleRanges(top[0].from, top[0].to, 32)
	common := idInRange("l", sub[0].from, sub[0].to)
	remoteOnly := idInRange("r", sub[5].from, sub[5].to)
	local := New(32, 256).(*diff)
	local.Set(Element{Id: common, Head: "h"})
	remote := New(32, 256).(*diff)
	remote.Set(Element{Id: common, Head: "h"}, Element{Id: remoteOnly, Head: "h"})

	newIds, changedIds, removedIds, err := local.DiffBelowRoot(context.Background(), &olderPeer{d: remote})
	require.NoError(t, err)
	assert.Equal(t, []string{remoteOnly}, newIds)
	assert.Empty(t, changedIds)
	assert.Empty(t, removedIds)
}

// incompleteElements answers every request for elements with a count and no elements
type incompleteElements struct {
	Remote
	calls int
}

func (r *incompleteElements) Ranges(ctx context.Context, ranges []Range, resBuf []RangeResult) ([]RangeResult, error) {
	r.calls++
	res, err := r.Remote.Ranges(ctx, ranges, resBuf)
	for i, rg := range ranges {
		if rg.Elements {
			res[i] = RangeResult{Count: 1}
		}
	}
	return res, err
}

func TestDiff_IncompleteElements(t *testing.T) {
	remote := New(32, 256)
	remote.Set(Element{Id: "r1", Head: "h"}, Element{Id: "r2", Head: "h"})
	for name, local := range map[string][]Element{
		"empty local":     nil,
		"non-empty local": {{Id: "l1", Head: "h"}},
	} {
		t.Run(name, func(t *testing.T) {
			d := New(32, 256)
			d.Set(local...)
			r := &incompleteElements{Remote: remote}
			_, _, _, err := d.Diff(context.Background(), r)
			require.ErrorIs(t, err, errIncompleteElements)
			require.Equal(t, 2, r.calls)

			r = &incompleteElements{Remote: remote}
			_, _, _, err = d.DiffBelowRoot(context.Background(), r)
			require.ErrorIs(t, err, errIncompleteElements)
			require.Equal(t, 2, r.calls)
		})
	}
}
