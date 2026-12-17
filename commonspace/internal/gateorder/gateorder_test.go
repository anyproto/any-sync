package gateorder

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/anyproto/any-sync/commonspace/sync/syncdeps"
)

type testGate struct {
	syncdeps.PushGate
	refused []string
	asked   []string
}

func (g *testGate) AllowPush(peerId, spaceId string) bool {
	g.asked = append(g.asked, spaceId+"/"+peerId)
	return !slices.Contains(g.refused, peerId)
}

type allowAll struct {
	syncdeps.PushGate
}

func (allowAll) AllowPush(peerId, spaceId string) bool {
	return true
}

func peerId(id string) string {
	return id
}

func TestAllowedFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		peers, refused, want []string
	}{
		"no peers":                   {},
		"one allowed":                {peers: []string{"a"}, want: []string{"a"}},
		"one refused":                {peers: []string{"n"}, refused: []string{"n"}, want: []string{"n"}},
		"all allowed":                {peers: []string{"a", "b", "c"}, want: []string{"a", "b", "c"}},
		"all refused":                {peers: []string{"n1", "n2", "n3"}, refused: []string{"n1", "n2", "n3"}, want: []string{"n1", "n2", "n3"}},
		"refused first":              {peers: []string{"n", "a"}, refused: []string{"n"}, want: []string{"a", "n"}},
		"refused last":               {peers: []string{"a", "n"}, refused: []string{"n"}, want: []string{"a", "n"}},
		"each group keeps its order": {peers: []string{"n1", "a", "n2", "b", "n3", "c"}, refused: []string{"n3", "n2", "n1"}, want: []string{"a", "b", "c", "n1", "n2", "n3"}},
		"allowed around the refused": {peers: []string{"a", "n1", "n2", "b"}, refused: []string{"n1", "n2"}, want: []string{"a", "b", "n1", "n2"}},
	} {
		t.Run(name, func(t *testing.T) {
			gate := &testGate{refused: tc.refused}
			peers := append([]string(nil), tc.peers...)

			got := AllowedFirst(gate, "space", peers, peerId)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.peers, peers, "the given slice keeps its order")
			var asked []string
			for _, id := range tc.peers {
				asked = append(asked, "space/"+id)
			}
			assert.Equal(t, asked, gate.asked, "every peer is asked about once")
		})
	}
	t.Run("no gate: the given order", func(t *testing.T) {
		peers := []string{"n", "a"}
		assert.Equal(t, []string{"n", "a"}, AllowedFirst(nil, "space", peers, peerId))
	})
	t.Run("nobody refused: no allocation", func(t *testing.T) {
		peers := []string{"a", "b", "c"}
		allocs := testing.AllocsPerRun(100, func() {
			AllowedFirst(allowAll{}, "space", peers, peerId)
		})
		assert.Zero(t, allocs)
	})
}
