package authe2e

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/any-sync/auth"
	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/commonspace/object/accountdata"
	"github.com/anyproto/any-sync/nodeconf"
	"github.com/anyproto/any-sync/util/crypto"
)

// An account with a grant writes to the nodes of an enforcing network from the first try,
// and every node holds a valid receipt for the connection.
func TestGrantedAccount(t *testing.T) {
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, true)
		file := tn.startNode(nodeconf.NodeTypeFile, true)
		until := time.Now().Add(time.Hour)
		tn.startCoordinator(newCoordinator(coordinatorCurrent, policy{enforced: true, grants: []*authproto.Grant{allSpaces(until, syncWrite, fileWrite)}}))
		account := newAccount(t)
		c := tn.startClient(account, nil)
		c.awaitFetched(t)

		st := c.auth.State()
		require.NotNil(t, st.Receipt)
		assert.True(t, st.Enforced)
		writes := map[*server]authproto.Permission{tree: syncWrite, file: fileWrite}
		for node, perm := range writes {
			assert.True(t, c.auth.CanWrite(perm, testSpace))
			require.NoError(t, c.write(node, perm, testSpace), "the first write goes through")
			assert.Equal(t, st.Receipt, node.presented(c))
			verdict := node.verdict(t, c, perm, testSpace)
			assert.Equal(t, authproto.TokenStatus_TokenValid, verdict.Status)
			assert.True(t, verdict.Allowed)
			assert.True(t, verdict.Enforced)
			assert.Equal(t, uint64(until.Unix()), verdict.ValidUntil)
		}

		// the nodes keep the grants of the account, so they cover its other devices
		peerKey, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		device := tn.startBareClient(accountdata.New(peerKey, account.SignKey), nil)
		for node, perm := range writes {
			require.NoError(t, device.write(node, perm, testSpace), "another device writes on the grant of the account")
			assert.Nil(t, node.presented(device))
		}
	})
}

// A peer of the network configuration asks for no receipt and is exempt on the nodes.
func TestNetworkPeerNeedsNoReceipt(t *testing.T) {
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, true)
		coord := newCoordinator(coordinatorCurrent, policy{enforced: true})
		tn.startCoordinator(coord)
		consensus := tn.peers[nodeconf.NodeTypeConsensus]
		c := tn.startClient(consensus, nil)

		require.NoError(t, c.write(tree, syncWrite, testSpace))
		assert.Equal(t, authproto.TokenStatus_PeerExempt, tree.verdict(t, c, syncWrite, testSpace).Status)
		assert.Nil(t, tree.presented(c))
		assert.True(t, c.auth.CanWrite(syncWrite, testSpace))
		assert.Nil(t, c.auth.State().Receipt)
		assert.Zero(t, coord.callsOf(consensus.SignKey.GetPublic()), "the receipt client of a network peer never asks")
	})
}

// After a node restart the client connects again and presents its receipt on the new
// connection; the node, which has kept nothing, honours it.
func TestNodeRestart(t *testing.T) {
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, true)
		tn.startCoordinator(newCoordinator(coordinatorCurrent, policy{enforced: true, grants: []*authproto.Grant{allSpaces(time.Now().Add(time.Hour), syncWrite)}}))
		c := tn.startClient(newAccount(t), nil)
		c.awaitFetched(t)
		receipt := c.auth.State().Receipt
		require.NotNil(t, receipt)
		require.NoError(t, c.write(tree, syncWrite, testSpace))

		tree.stop(t)
		tree = tn.startNodeAt(nodeconf.NodeTypeTree, true, tree.listen)
		require.Eventually(t, func() bool { return c.write(tree, syncWrite, testSpace) == nil }, waitFor, 50*time.Millisecond, "the client writes to the restarted node")
		assert.Equal(t, receipt, tree.presented(c))
		assert.Equal(t, 2, c.conns.count(tree.keys.PeerId), "the client has connected again")
		assert.Equal(t, 1, tree.conns.count(c.keys.PeerId))
	})
}

// An enforcing node refuses an account without a grant. Once the coordinator has the grant,
// ExpectGrants brings it to the node over the connection that is open.
func TestGrantAfterRefusal(t *testing.T) {
	t.Parallel()
	for _, coordinatorEnforced := range []bool{false, true} {
		t.Run(fmt.Sprintf("coordinator enforced %v", coordinatorEnforced), func(t *testing.T) {
			t.Parallel()
			forEachTransport(t, func(t *testing.T, tn *testNet) {
				tree := tn.startNode(nodeconf.NodeTypeTree, true)
				coord := newCoordinator(coordinatorCurrent, policy{enforced: coordinatorEnforced, retryAfter: 3600})
				tn.startCoordinator(coord)
				c := tn.startClient(newAccount(t), nil)
				c.awaitFetched(t)
				require.NotNil(t, c.auth.State().Receipt, "an account without grants gets a receipt too")
				assert.Equal(t, !coordinatorEnforced, c.auth.CanWrite(syncWrite, testSpace), "enforcement the coordinator announces needs no write")

				err := c.write(tree, syncWrite, testSpace)
				require.Error(t, err)
				assert.True(t, auth.IsGrantDenied(err), "the refusal is the registered one: %v", err)
				c.auth.WriteDenied(tree.keys.PeerId, syncWrite, testSpace)
				require.Eventually(t, func() bool { return !c.auth.CanWrite(syncWrite, testSpace) }, waitFor, tick, "the node confirms the refusal")
				assert.Equal(t, !coordinatorEnforced, c.auth.CanWrite(syncWrite, otherSpace), "a refusal covers the write it was about")

				notes := c.notes.Load()
				coord.set(policy{enforced: coordinatorEnforced, grants: []*authproto.Grant{allSpaces(time.Now().Add(time.Hour), syncWrite)}})
				c.auth.ExpectGrants()
				require.Eventually(t, func() bool { return c.auth.CanWrite(syncWrite, testSpace) }, waitFor, tick, "the client takes the grant")
				receipt := c.auth.State().Receipt
				require.Eventually(t, func() bool { return bytes.Equal(tree.presented(c), receipt) }, waitFor, tick, "the open connection gets the new receipt")
				require.NoError(t, c.write(tree, syncWrite, testSpace))
				assert.Equal(t, 1, c.conns.count(tree.keys.PeerId), "the client has dialed the node once")
				assert.Equal(t, 1, tree.conns.count(c.keys.PeerId), "the node has accepted one connection")
				assert.Greater(t, c.notes.Load(), notes, "observers hear of the grant")
			})
		})
	}
}

// While the nodes only observe, writes go through with and without a grant, and the nodes
// still tell the receipts apart.
func TestObserveMode(t *testing.T) {
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, false)
		file := tn.startNode(nodeconf.NodeTypeFile, false)
		granted, ungranted := newAccount(t), newAccount(t)
		coord := newCoordinator(coordinatorCurrent, policy{retryAfter: 3600})
		coord.setFor(granted.SignKey.GetPublic(), policy{grants: []*authproto.Grant{allSpaces(time.Now().Add(time.Hour), syncWrite, fileWrite)}})
		tn.startCoordinator(coord)

		for _, account := range []struct {
			keys    *accountdata.AccountKeys
			allowed bool
		}{{granted, true}, {ungranted, false}} {
			c := tn.startClient(account.keys, nil)
			c.awaitFetched(t)
			require.NotNil(t, c.auth.State().Receipt)
			assert.False(t, c.auth.State().Enforced)
			for node, perm := range map[*server]authproto.Permission{tree: syncWrite, file: fileWrite} {
				assert.True(t, c.auth.CanWrite(perm, testSpace))
				require.NoError(t, c.write(node, perm, testSpace))
				verdict := node.verdict(t, c, perm, testSpace)
				assert.Equal(t, authproto.TokenStatus_TokenValid, verdict.Status)
				assert.Equal(t, account.allowed, verdict.Allowed)
				assert.False(t, verdict.Enforced)
			}
		}
	})
}

// A renewed receipt reaches the nodes on the open connections. A grant the renewal dropped
// counts on the node until the receipt that carried it ends, and no longer.
func TestRenewalDropsGrant(t *testing.T) {
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, true)
		file := tn.startNode(nodeconf.NodeTypeFile, true)
		later := time.Now().Add(time.Hour)
		coord := newCoordinator(coordinatorCurrent, policy{enforced: true, lifetime: 5 * time.Second, grants: []*authproto.Grant{allSpaces(later, syncWrite, fileWrite)}})
		tn.startCoordinator(coord)
		c := tn.startClient(newAccount(t), nil)
		c.awaitFetched(t)
		first := c.auth.State().Receipt
		require.NotNil(t, first)
		firstEnd := receiptEnd(t, first)
		require.NoError(t, c.write(tree, syncWrite, testSpace))
		require.NoError(t, c.write(file, fileWrite, testSpace))

		coord.set(policy{enforced: true, grants: []*authproto.Grant{allSpaces(later, syncWrite)}})
		c.auth.Refresh()
		require.Eventually(t, func() bool { return !bytes.Equal(c.auth.State().Receipt, first) }, waitFor, tick, "the client takes the renewed receipt")
		second := c.auth.State().Receipt
		for _, node := range []*server{tree, file} {
			require.Eventually(t, func() bool { return bytes.Equal(node.presented(c), second) }, waitFor, tick, "the open connection gets the renewed receipt")
		}
		assert.True(t, c.auth.CanWrite(syncWrite, testSpace))
		assert.False(t, c.auth.CanWrite(fileWrite, testSpace), "the client takes the dropped grant as gone")

		require.NoError(t, c.write(file, fileWrite, testSpace), "the dropped grant counts while its receipt runs")
		require.Eventually(t, func() bool { return auth.IsGrantDenied(c.write(file, fileWrite, testSpace)) }, waitFor, 50*time.Millisecond, "the dropped grant ends with its receipt")
		assert.False(t, time.Now().Before(firstEnd), "the dropped grant counts until its receipt ends")
		require.NoError(t, c.write(tree, syncWrite, testSpace), "the kept grant goes on")

		verdict := file.verdict(t, c, fileWrite, testSpace)
		assert.Equal(t, authproto.TokenStatus_TokenValid, verdict.Status)
		assert.False(t, verdict.Allowed)
		for _, node := range []*server{tree, file} {
			assert.Equal(t, 1, c.conns.count(node.keys.PeerId))
			assert.Equal(t, 1, node.conns.count(c.keys.PeerId))
		}
	})
}

// A grant, and a receipt, that end during the test stop counting on the node and in CanWrite.
// The client asks for the next receipt when one ends.
func TestExpiry(t *testing.T) {
	t.Parallel()
	const lifetime = 3 * time.Second
	ending := func(now time.Time) []*authproto.Grant {
		return []*authproto.Grant{allSpaces(now.Add(lifetime), syncWrite, fileWrite)}
	}
	for _, tc := range []struct {
		name   string
		grants func(now time.Time) []*authproto.Grant
		// noCoordinator stops the coordinator once the client has its receipt
		noCoordinator bool
		// status is how the node sees the receipt of the account after the end
		status authproto.TokenStatus
	}{
		{name: "receipt", grants: ending, status: authproto.TokenStatus_TokenValid},
		{name: "receipt without coordinator", grants: ending, noCoordinator: true, status: authproto.TokenStatus_TokenExpired},
		{
			name: "grant",
			grants: func(now time.Time) []*authproto.Grant {
				return []*authproto.Grant{allSpaces(now.Add(lifetime), syncWrite), allSpaces(now.Add(time.Hour), fileWrite)}
			},
			status: authproto.TokenStatus_TokenValid,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			forEachTransport(t, func(t *testing.T, tn *testNet) {
				tree := tn.startNode(nodeconf.NodeTypeTree, true)
				now := time.Now()
				end := time.Unix(now.Add(lifetime).Unix(), 0)
				coordinator := tn.startCoordinator(newCoordinator(coordinatorCurrent, policy{enforced: true, grants: tc.grants(now)}))
				c := tn.startClient(newAccount(t), nil)
				c.awaitFetched(t)
				first := c.auth.State().Receipt
				require.True(t, c.auth.CanWrite(syncWrite, testSpace))
				require.NoError(t, c.write(tree, syncWrite, testSpace))
				if tc.noCoordinator {
					coordinator.stop(t)
				}

				require.Eventually(t, func() bool { return !c.auth.CanWrite(syncWrite, testSpace) }, waitFor, tick, "the client sees the end")
				assert.False(t, time.Now().Before(end), "the client counts the grant until its end")
				require.Eventually(t, func() bool { return auth.IsGrantDenied(c.write(tree, syncWrite, testSpace)) }, waitFor, 50*time.Millisecond, "the node refuses after the end")
				assert.False(t, time.Now().Before(end), "the node counts the grant until its end")
				if !tc.noCoordinator {
					require.Eventually(t, func() bool {
						next := c.auth.State().Receipt
						return !bytes.Equal(next, first) && receiptEnd(t, next).After(end) && bytes.Equal(tree.presented(c), next)
					}, waitFor, tick, "the client takes the next receipt to the node")
				}
				verdict := tree.verdict(t, c, syncWrite, testSpace)
				assert.Equal(t, tc.status, verdict.Status)
				assert.False(t, verdict.Allowed)
				assert.Zero(t, verdict.ValidUntil)
				assert.False(t, c.auth.CanWrite(syncWrite, testSpace))
			})
		})
	}
}

// A grant that lasts under short receipts: the client renews every receipt before it
// ends, and neither the client nor a node refuses a write.
func TestShortReceipts(t *testing.T) {
	t.Parallel()
	const lifetime = 4 * time.Second
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, true)
		file := tn.startNode(nodeconf.NodeTypeFile, true)
		coord := newCoordinator(coordinatorCurrent, policy{enforced: true, lifetime: lifetime, grants: []*authproto.Grant{allSpaces(time.Now().Add(time.Hour), syncWrite, fileWrite)}})
		tn.startCoordinator(coord)
		c := tn.startClient(newAccount(t), nil)
		c.awaitFetched(t)
		firstEnd := receiptEnd(t, c.auth.State().Receipt)

		for deadline := time.Now().Add(2*lifetime + time.Second); time.Now().Before(deadline); time.Sleep(tick) {
			require.True(t, c.auth.CanWrite(syncWrite, testSpace))
			require.True(t, c.auth.CanWrite(fileWrite, testSpace))
			require.NoError(t, c.write(tree, syncWrite, testSpace))
			require.NoError(t, c.write(file, fileWrite, testSpace))
		}
		last := c.auth.State().Receipt
		assert.GreaterOrEqual(t, receiptEnd(t, last).Sub(firstEnd), 2*lifetime, "the receipts follow one another")
		assert.GreaterOrEqual(t, coord.callsOf(c.keys.SignKey.GetPublic()), 4)
		for _, node := range []*server{tree, file} {
			assert.Equal(t, 1, c.conns.count(node.keys.PeerId))
		}
	})
}

// A coordinator without GetSyncReceipt serves a network without grants: the client presents
// nothing and allows every write, and a node in observe mode takes them.
func TestCoordinatorWithoutReceipts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		kind coordinatorKind
	}{
		{"unimplemented", coordinatorUnimplemented},
		{"unknown rpc", coordinatorLegacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			forEachTransport(t, func(t *testing.T, tn *testNet) {
				tree := tn.startNode(nodeconf.NodeTypeTree, false)
				tn.startCoordinator(newCoordinator(tc.kind, policy{}))
				c := tn.startClient(newAccount(t), nil)
				assert.Eventually(t, func() bool { return c.auth.State().Fetched }, waitFor, tick, "the client takes the answer as one of a network without grants")

				st := c.auth.State()
				assert.Nil(t, st.Receipt)
				assert.False(t, st.Enforced)
				assert.True(t, c.auth.CanWrite(syncWrite, testSpace))
				assert.True(t, c.auth.CanWrite(fileWrite, testSpace))
				require.NoError(t, c.write(tree, syncWrite, testSpace))
				assert.Nil(t, tree.presented(c))
				verdict := tree.verdict(t, c, syncWrite, testSpace)
				assert.Equal(t, authproto.TokenStatus_TokenMissing, verdict.Status)
				assert.False(t, verdict.Enforced)
			})
		})
	}
}

// A connection opened before the client has a receipt gets the receipt once it comes,
// without a new connection, and a stream open since then takes writes at once.
func TestReceiptAfterConnection(t *testing.T) {
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, true)
		coord := newCoordinator(coordinatorCurrent, policy{enforced: true, grants: []*authproto.Grant{allSpaces(time.Now().Add(time.Hour), syncWrite)}})
		coord.holdCalls()
		tn.startCoordinator(coord)
		t.Cleanup(coord.release)
		account := newAccount(t)
		c := tn.startClient(account, nil)
		require.Eventually(t, func() bool { return coord.callsOf(account.SignKey.GetPublic()) == 1 }, waitFor, tick, "the client asks the coordinator")

		err := c.write(tree, syncWrite, testSpace)
		require.Error(t, err)
		assert.True(t, auth.IsGrantDenied(err), "%v", err)
		assert.Equal(t, authproto.TokenStatus_TokenMissing, tree.verdict(t, c, syncWrite, testSpace).Status)
		stream := c.openStream(t, tree)
		taken, err := stream.write(syncWrite, testSpace)
		require.NoError(t, err)
		assert.False(t, taken)

		coord.release()
		c.awaitFetched(t)
		receipt := c.auth.State().Receipt
		require.NotNil(t, receipt)
		require.Eventually(t, func() bool { return bytes.Equal(tree.presented(c), receipt) }, waitFor, tick, "the open connection gets the receipt")
		taken, err = stream.write(syncWrite, testSpace)
		require.NoError(t, err)
		assert.True(t, taken, "the stream open before the receipt takes the write")
		require.NoError(t, c.write(tree, syncWrite, testSpace))
		assert.Equal(t, 1, c.conns.count(tree.keys.PeerId), "the client has dialed the node once")
		assert.Equal(t, 1, tree.conns.count(c.keys.PeerId), "the node has accepted one connection")
	})
}

// After a purchase ExpectGrants keeps asking until the coordinator has the grant, which
// reaches the client and the open connection by itself.
func TestExpectGrantsPolls(t *testing.T) {
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, true)
		coord := newCoordinator(coordinatorCurrent, policy{enforced: true, retryAfter: 3600})
		tn.startCoordinator(coord)
		account := newAccount(t)
		c := tn.startClient(account, nil)
		c.awaitFetched(t)
		require.Error(t, c.write(tree, syncWrite, testSpace))

		c.auth.ExpectGrants()
		require.Eventually(t, func() bool { return coord.callsOf(account.SignKey.GetPublic()) == 2 }, waitFor, tick, "ExpectGrants asks at once")
		// the grant reaches the coordinator after the first answer
		coord.set(policy{enforced: true, grants: []*authproto.Grant{allSpaces(time.Now().Add(time.Hour), syncWrite)}})
		require.Eventually(t, func() bool { return c.auth.CanWrite(syncWrite, testSpace) }, 2*waitFor, 50*time.Millisecond, "a later poll brings the grant")
		receipt := c.auth.State().Receipt
		require.Eventually(t, func() bool { return bytes.Equal(tree.presented(c), receipt) }, waitFor, tick, "the open connection gets the receipt")
		require.NoError(t, c.write(tree, syncWrite, testSpace))
		assert.Equal(t, 1, c.conns.count(tree.keys.PeerId))
	})
}

// After a restart the client presents the receipt it has saved, and the node honours it while
// the coordinator is out of reach.
func TestRestartWithoutCoordinator(t *testing.T) {
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, true)
		coordinator := tn.startCoordinator(newCoordinator(coordinatorCurrent, policy{enforced: true, grants: []*authproto.Grant{allSpaces(time.Now().Add(time.Hour), syncWrite)}}))
		account, store := newAccount(t), newMemStore()
		first := tn.startClient(account, store)
		first.awaitFetched(t)
		saved := first.auth.State().Receipt
		require.NotNil(t, saved)
		first.stop(t)
		coordinator.stop(t)

		second := tn.startClient(account, store)
		st := second.auth.State()
		assert.Equal(t, saved, st.Receipt, "the client starts with the saved receipt")
		assert.True(t, st.Enforced, "and with the saved word on enforcement")
		assert.False(t, st.Fetched)
		assert.True(t, second.auth.CanWrite(syncWrite, testSpace))
		require.NoError(t, second.write(tree, syncWrite, testSpace))
		assert.Equal(t, saved, tree.presented(second))
		assert.Equal(t, authproto.TokenStatus_TokenValid, tree.verdict(t, second, syncWrite, testSpace).Status)
	})
}

// A receipt of another account and one signed by another network key let no write through,
// and the receipt client does not take such a receipt from the coordinator.
func TestForeignReceipts(t *testing.T) {
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, true)
		coord := newCoordinator(coordinatorCurrent, policy{enforced: true})
		tn.startCoordinator(coord)
		otherNetwork, _, err := crypto.GenerateRandomEd25519KeyPair()
		require.NoError(t, err)
		granted := policy{grants: []*authproto.Grant{allSpaces(time.Now().Add(time.Hour), syncWrite)}}

		for _, tc := range []struct {
			name  string
			issue func(account *accountdata.AccountKeys) (raw []byte, err error)
		}{
			{"another account", func(*accountdata.AccountKeys) ([]byte, error) {
				return granted.issue(tn.key, newAccount(t).SignKey.GetPublic(), time.Now())
			}},
			{"another network", func(account *accountdata.AccountKeys) ([]byte, error) {
				return granted.issue(otherNetwork, account.SignKey.GetPublic(), time.Now())
			}},
		} {
			t.Run(tc.name+" presented", func(t *testing.T) {
				account := newAccount(t)
				raw, err := tc.issue(account)
				require.NoError(t, err)
				c := tn.startBareClient(account, fixedHeaders{receipt: raw})
				err = c.write(tree, syncWrite, testSpace)
				require.Error(t, err)
				assert.True(t, auth.IsGrantDenied(err), "%v", err)
				assert.Equal(t, raw, tree.presented(c))
				verdict := tree.verdict(t, c, syncWrite, testSpace)
				assert.Equal(t, authproto.TokenStatus_TokenInvalid, verdict.Status)
				assert.False(t, verdict.Allowed)

				err = c.write(tree, syncWrite, testSpace)
				assert.True(t, auth.IsGrantDenied(err), "the connection stays up for the next request: %v", err)
				assert.Equal(t, 1, c.conns.count(tree.keys.PeerId))
			})
			t.Run(tc.name+" from the coordinator", func(t *testing.T) {
				account := newAccount(t)
				raw, err := tc.issue(account)
				require.NoError(t, err)
				coord.setFor(account.SignKey.GetPublic(), policy{enforced: true, raw: raw})
				c := tn.startClient(account, nil)
				require.Eventually(t, func() bool { return coord.callsOf(account.SignKey.GetPublic()) == 1 }, waitFor, tick)
				// the worker is done with an answer when it asks again
				coord.holdCalls()
				t.Cleanup(coord.release)
				c.auth.Refresh()
				require.Eventually(t, func() bool { return coord.callsOf(account.SignKey.GetPublic()) == 2 }, waitFor, tick)
				st := c.auth.State()
				assert.Nil(t, st.Receipt, "the client keeps no such receipt")
				assert.False(t, st.Fetched)
				coord.release()

				err = c.write(tree, syncWrite, testSpace)
				assert.True(t, auth.IsGrantDenied(err), "%v", err)
				assert.Nil(t, tree.presented(c))
			})
		}
	})
}

// Only the sync and file nodes get the receipt: the coordinator, a consensus node and a
// device outside the network configuration never see it.
func TestReceiptOnlyToSyncAndFileNodes(t *testing.T) {
	t.Parallel()
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		nodes := map[nodeconf.NodeType]*server{}
		for _, nodeType := range []nodeconf.NodeType{nodeconf.NodeTypeTree, nodeconf.NodeTypeFile, nodeconf.NodeTypeFileV2, nodeconf.NodeTypeConsensus} {
			nodes[nodeType] = tn.startNode(nodeType, false)
		}
		device := tn.startP2PPeer()
		coord := newCoordinator(coordinatorCurrent, policy{grants: []*authproto.Grant{allSpaces(time.Now().Add(time.Hour), syncWrite, fileWrite)}})
		coordinator := tn.startCoordinator(coord)
		c := tn.startClient(newAccount(t), nil)
		c.awaitFetched(t)
		receipt := c.auth.State().Receipt
		require.NotNil(t, receipt)

		for nodeType, node := range nodes {
			require.NoError(t, c.write(node, syncWrite, testSpace))
			if nodeType == nodeconf.NodeTypeConsensus {
				assert.Nil(t, node.presented(c), "a consensus node gets no receipt")
			} else {
				assert.Equal(t, receipt, node.presented(c), "a %s node gets the receipt", nodeType)
			}
		}
		c.knowPeer(device, tn.scheme)
		require.NoError(t, c.write(device, syncWrite, testSpace))
		assert.Nil(t, device.presented(c), "a device gets no receipt")

		// a new connection to the coordinator, opened while the client holds the receipt
		require.NoError(t, c.pool.Flush(ctx))
		_, err := c.coordinatorClient().GetSyncReceipt(ctx)
		require.NoError(t, err)
		assert.Equal(t, 2, coordinator.conns.count(c.keys.PeerId))
		headers := coord.receiptHeaders()
		assert.GreaterOrEqual(t, len(headers), 2)
		assert.False(t, slices.ContainsFunc(headers, func(h []byte) bool { return h != nil }), "the coordinator gets no receipt")
		assert.Nil(t, coordinator.presented(c))
	})
}

// Writes from many goroutines go on while the receipt is replaced again and again. The log
// shows how long the slowest renewal took to reach the client and the slowest write.
func TestConcurrentWritesDuringRenewals(t *testing.T) {
	t.Parallel()
	const writers, renewals = 16, 10
	forEachTransport(t, func(t *testing.T, tn *testNet) {
		tree := tn.startNode(nodeconf.NodeTypeTree, true)
		file := tn.startNode(nodeconf.NodeTypeFile, true)
		// below the lifetime of a receipt, which would cap the grants to one end
		later := time.Now().Add(30 * time.Minute)
		// every renewal ends a second later, so every receipt is a new one
		renewal := func(i int) policy {
			return policy{enforced: true, grants: []*authproto.Grant{allSpaces(later.Add(time.Duration(i)*time.Second), syncWrite, fileWrite)}}
		}
		coord := newCoordinator(coordinatorCurrent, renewal(0))
		tn.startCoordinator(coord)
		c := tn.startClient(newAccount(t), nil)
		c.awaitFetched(t)

		var (
			wg           sync.WaitGroup
			mu           sync.Mutex
			failures     []error
			slowestWrite time.Duration
		)
		writeCtx, stopWriters := context.WithCancel(ctx)
		stop := func() {
			stopWriters()
			wg.Wait()
		}
		defer stop()
		for i := range writers {
			node, perm := tree, syncWrite
			if i%2 == 1 {
				node, perm = file, fileWrite
			}
			wg.Go(func() {
				for writeCtx.Err() == nil {
					start := time.Now()
					err := c.write(node, perm, testSpace)
					took := time.Since(start)
					c.auth.CanWrite(perm, testSpace)
					mu.Lock()
					slowestWrite = max(slowestWrite, took)
					if err != nil {
						failures = append(failures, err)
					}
					mu.Unlock()
					if err != nil {
						return
					}
				}
			})
		}
		var slowestRenewal time.Duration
		for i := range renewals {
			start := time.Now()
			prev := c.auth.State().Receipt
			coord.set(renewal(i + 1))
			c.auth.Refresh()
			require.Eventually(t, func() bool { return !bytes.Equal(c.auth.State().Receipt, prev) }, waitFor, tick, "renewal %d", i)
			slowestRenewal = max(slowestRenewal, time.Since(start))
		}
		stop()
		assert.Empty(t, failures)
		t.Logf("%d renewals, slowest %v; slowest write %v", renewals, slowestRenewal, slowestWrite)

		last := c.auth.State().Receipt
		for _, node := range []*server{tree, file} {
			require.Eventually(t, func() bool { return bytes.Equal(node.presented(c), last) }, waitFor, tick, "the node gets the last receipt")
		}
		assert.True(t, c.auth.CanWrite(syncWrite, testSpace))
		assert.True(t, c.auth.CanWrite(fileWrite, testSpace))
		assert.Equal(t, 1, c.conns.count(tree.keys.PeerId))
		assert.Equal(t, 1, c.conns.count(file.keys.PeerId))
	})
}
