package syncqueues

import (
	"cmp"
	"fmt"
	"slices"
	"sync"
)

type Limit struct {
	peerStep      []int
	totalStep     []int
	excludeIds    []string
	excludedLimit int
	excludedTotal int
	counter       int
	total         int
	tokens        map[string]int
	mx            sync.Mutex
}

func NewLimit(peerStep, totalStep []int, excludeIds []string, excludedLimit int) *Limit {
	if len(peerStep) == 0 || len(totalStep) == 0 || len(peerStep) != len(totalStep)+1 {
		panic("incorrect limit configuration")
	}
	slices.SortFunc(peerStep, func(a, b int) int { return cmp.Compare(b, a) })
	slices.Sort(totalStep)
	// so here we would have something like
	// peerStep = [3, 2, 1]
	// totalStep = [3, 6], where everything more than 6 in total will get 1 token for each id
	totalStep = append(totalStep, totalStep[len(totalStep)-1])
	return &Limit{
		excludeIds:    excludeIds,
		excludedLimit: excludedLimit,
		peerStep:      peerStep,
		totalStep:     totalStep,
		tokens:        make(map[string]int),
	}
}

func (l *Limit) Take(id string) bool {
	l.mx.Lock()
	defer l.mx.Unlock()
	if l.isExcluded(id) {
		if l.tokens[id] >= l.excludedLimit {
			return false
		}
		l.tokens[id]++
		l.excludedTotal++
		return true
	}
	if l.tokens[id] >= l.peerStep[l.counter] {
		return false
	}
	l.tokens[id]++
	l.total++
	l.updateStep()
	return true
}

func (l *Limit) Release(id string) {
	l.mx.Lock()
	defer l.mx.Unlock()
	if l.tokens[id] > 0 {
		l.tokens[id]--
	} else {
		return
	}
	if l.isExcluded(id) {
		l.excludedTotal--
		return
	}
	l.total--
	l.updateStep()
}

// updateStep sets counter to the number of total steps that total has reached.
// The last element of totalStep repeats the one before it and is not a step.
func (l *Limit) updateStep() {
	for l.counter < len(l.totalStep)-1 && l.total >= l.totalStep[l.counter] {
		l.counter++
	}
	for l.counter > 0 && l.total < l.totalStep[l.counter-1] {
		l.counter--
	}
}

func (l *Limit) isExcluded(id string) bool {
	return slices.Contains(l.excludeIds, id)
}

func (l *Limit) Stats(id string) string {
	l.mx.Lock()
	defer l.mx.Unlock()
	if l.isExcluded(id) {
		return fmt.Sprintf("excluded peer: %d/%d, total: %d/%d/%d", l.tokens[id], l.excludedLimit, l.excludedTotal, l.total, l.totalStep[l.counter])
	}
	return fmt.Sprintf("peer: %d/%d, total: %d/%d/%d", l.tokens[id], l.peerStep[l.counter], l.excludedTotal, l.total, l.totalStep[l.counter])
}
