package ocache2

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stressRes struct {
	closed atomic.Int32
	vetos  atomic.Int32
}

func (r *stressRes) Close() error {
	r.closed.Add(1)
	return nil
}

func (r *stressRes) TryClose(time.Duration) (bool, error) {
	if r.vetos.Add(1)%2 == 1 {
		return false, nil
	}
	r.closed.Add(1)
	return true, nil
}

func TestCache_Stress(t *testing.T) {
	const (
		rounds  = 15
		workers = 16
		ops     = 80
		numKeys = 4
	)
	keys := []string{"k0", "k1", "k2", "k3"}
	errLoad := errors.New("synthetic load error")
	errSec := errors.New("synthetic section error")

	for round := range rounds {
		var (
			mu          sync.Mutex
			ownedValues []*stressRes
		)
		track := func(r *stressRes) {
			mu.Lock()
			ownedValues = append(ownedValues, r)
			mu.Unlock()
		}

		c := New(func(ctx context.Context, _ string, seed uint64) (*stressRes, error) {
			switch seed % 5 {
			case 0:
				return nil, errLoad
			case 1:
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
			r := &stressRes{}
			track(r)
			return r, nil
		}, Options{
			TTL:          2 * time.Millisecond,
			GCPeriod:     2 * time.Millisecond,
			CloseWorkers: 4,
		})

		var wg sync.WaitGroup
		for w := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := rand.New(rand.NewPCG(uint64(round*100+w+1), uint64(w+7)))
				for i := range ops {
					key := keys[rng.IntN(numKeys)]
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
					switch rng.IntN(9) {
					case 0, 1:
						_, _ = c.Get(ctx, key, rng.Uint64())
					case 2:
						_, _ = c.Peek(key, rng.IntN(2) == 0)
					case 3:
						_, _ = c.Pick(ctx, key)
					case 4:
						_ = c.Snapshot()
						_ = c.Len()
					case 5:
						mode := Mode(rng.IntN(4))
						_, _, _ = c.Section(ctx, key, mode, func(context.Context) (*stressRes, error) {
							switch rng.IntN(3) {
							case 0:
								return nil, nil
							case 1:
								return nil, errSec
							default:
								r := &stressRes{}
								track(r)
								return r, nil
							}
						})
					case 6:
						_, _, _ = c.Section(ctx, key, Exclusive, nil)
					case 7:
						if v, st := c.Peek(key, false); st == Hit {
							_ = c.RemoveSame(ctx, key, v)
						}
					case 8:
						_, _ = c.TryRemove(key)
					}
					cancel()
					if w == 0 && i == ops/2 {
						_ = c.Close(context.Background())
					}
				}
			}()
		}
		wg.Wait()
		require.NoError(t, c.Close(context.Background()))

		mu.Lock()
		for i, r := range ownedValues {
			assert.Equal(t, int32(1), r.closed.Load(), "round=%d resource=%d must close exactly once", round, i)
		}
		mu.Unlock()

		c.mu.Lock()
		assert.Nil(t, c.ready)
		assert.Empty(t, c.locks)
		c.mu.Unlock()
	}
}
