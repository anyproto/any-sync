package authclient

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"storj.io/drpc"

	"github.com/anyproto/any-sync/auth/authproto"
	"github.com/anyproto/any-sync/net/peer"
)

// verdict is how a question to a node ended.
type verdict int

const (
	// verdictUnknown: the node did not answer
	verdictUnknown verdict = iota
	// verdictGone: no connection to the node, or the node has no CheckAuth
	verdictGone
	// verdictAllowed: the node lets the write through
	verdictAllowed
	// verdictRefused: the node denies the write
	verdictRefused
)

// errNotPresented stops a question to a node that has not got the current receipt.
var errNotPresented = errors.New("the node has not got the current receipt")

// question is a refusal to ask a node about.
type question struct {
	write  write
	peerId string
	// confirmed tells a refusal the node has confirmed before from one it has only signalled
	confirmed bool
}

// planNodeRound makes the next round ask about every refusal again and, with a receipt to
// present, present it to every sync and file node. The lock is held.
func (c *client) planNodeRound(now time.Time, present bool) {
	clear(c.plan.pushes)
	if present {
		for _, node := range c.nodeConf.Configuration().Nodes {
			if slices.ContainsFunc(node.Types, receiptNode) {
				c.plan.pushes[node.PeerId] = struct{}{}
			}
		}
	}
	clear(c.plan.verifiedAt)
	c.plan.checkAt = now
}

func (c *client) checkDue() bool {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.plan.checkAt.IsZero() && !c.plan.checkAt.After(now)
}

// checkNodes is one round with the nodes. A connected node that has not got the receipt
// gets it with a CheckAuth, since a peer that only streams opens no new sub connection for
// a long time. Every refusal that is due is asked about.
func (c *client) checkNodes(ctx context.Context) {
	now := c.now()
	c.mu.Lock()
	snap := c.snap.Load()
	c.plan.signalled = false
	pushes := slices.Sorted(maps.Keys(c.plan.pushes))
	var questions []question
	for w, s := range c.plan.suspects {
		questions = append(questions, question{write: w, peerId: s.peerId})
	}
	for w, peerId := range snap.denied {
		if now.Sub(c.plan.verifiedAt[w]) >= denialRecheck {
			questions = append(questions, question{write: w, peerId: peerId, confirmed: true})
		}
	}
	c.mu.Unlock()
	var gen uint64
	if snap.headers != nil {
		gen = snap.gen
	}

	// a node that gave no answer is not asked again in the round, and one that lets a
	// write without a space through lets it through in every space
	type permOf struct {
		peerId string
		perm   authproto.Permission
	}
	silent := map[string]verdict{}
	open := map[permOf]struct{}{}
	ask := func(peerId string, w write) (v verdict, presented bool) {
		if v, ok := silent[peerId]; ok {
			return v, false
		}
		if _, ok := open[permOf{peerId, w.perm}]; ok {
			return verdictAllowed, true
		}
		v, presented = c.ask(ctx, peerId, w, gen)
		switch {
		case v == verdictUnknown || v == verdictGone:
			silent[peerId] = v
		case v == verdictAllowed && w.spaceId == "":
			open[permOf{peerId, w.perm}] = struct{}{}
		}
		return v, presented
	}
	pushed := make(map[string]bool, len(pushes))
	for _, peerId := range pushes {
		_, pushed[peerId] = ask(peerId, write{perm: nodePerm(c.nodeConf.NodeTypes(peerId))})
	}
	answers := make([]verdict, len(questions))
	for i, q := range questions {
		answers[i], _ = ask(q.peerId, q.write)
	}
	if ctx.Err() != nil {
		return
	}
	if c.settle(pushed, questions, answers) {
		c.notify()
	}
}

// ask asks a connected node whether it lets the write through. The call goes through a
// connection of the pool, so it also carries a receipt the node has not got yet;
// presented tells whether the node has the receipt of the generation, or is gone and
// gets it with its next handshake. An answer of a node without it is no answer.
func (c *client) ask(ctx context.Context, peerId string, w write, gen uint64) (v verdict, presented bool) {
	if !c.presentsTo(peerId) {
		// a node that has left the configuration gets no receipt, and its word counts no more
		return verdictGone, true
	}
	// the pool may wait for a dial on its way
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	p, err := c.pool.Pick(ctx, peerId)
	if err != nil {
		return verdictGone, true
	}
	sender, _ := p.(peer.HeaderSender)
	has := func() bool { return sender == nil || sender.HeadersSent() >= gen }
	var resp *authproto.CheckAuthResponse
	err = p.DoDrpc(ctx, func(conn drpc.Conn) (err error) {
		// a delivery that failed leaves the call on a sub conn of the receipt before
		if !has() {
			return errNotPresented
		}
		resp, err = authproto.NewDRPCAuthClient(conn).CheckAuth(ctx, &authproto.CheckAuthRequest{Perm: w.perm, SpaceId: w.spaceId})
		return err
	})
	presented = has()
	switch {
	case err == nil && (resp.Allowed || !resp.Enforced):
		// a node that does not enforce refuses nothing
		return verdictAllowed, presented
	case err == nil:
		return verdictRefused, presented
	case isUnknownRPC(err):
		return verdictGone, presented
	}
	return verdictUnknown, presented
}

// settle takes the answers of a round and plans the next one. It reports whether the
// snapshot has changed.
func (c *client) settle(pushed map[string]bool, questions []question, answers []verdict) (changed bool) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	// a connected node that has not got the receipt is tried until it has
	for peerId, presented := range pushed {
		if presented {
			delete(c.plan.pushes, peerId)
		}
	}

	snap := c.snap.Load()
	denied := maps.Clone(snap.denied)
	retry := len(c.plan.pushes) > 0
	for i, q := range questions {
		switch answers[i] {
		case verdictRefused:
			delete(c.plan.suspects, q.write)
			if _, known := denied[q.write]; !known {
				if denied == nil {
					denied = map[write]string{}
				}
				denied[q.write] = q.peerId
				changed = true
			}
			c.plan.verifiedAt[q.write] = now
			// the receipt says the write is covered and the node says no: one of them is behind
			if snap.receipt != nil && snap.receipt.mayCover(q.write, now) && now.Sub(c.plan.attemptAt) >= refetchPause {
				c.plan.force = true
			}
		case verdictAllowed, verdictGone:
			delete(c.plan.suspects, q.write)
			if _, known := denied[q.write]; known {
				delete(denied, q.write)
				delete(c.plan.verifiedAt, q.write)
				changed = true
			}
		default:
			if s, suspected := c.plan.suspects[q.write]; suspected && !q.confirmed {
				if s.attempts++; s.attempts >= checkAttempts {
					delete(c.plan.suspects, q.write)
					continue
				}
				c.plan.suspects[q.write] = s
			}
			retry = true
		}
	}
	if changed {
		next := *snap
		next.denied = denied
		c.snap.Store(&next)
	}

	c.plan.checkAt = time.Time{}
	switch {
	case c.plan.signalled:
		// a refusal signalled during the round is asked about at once
		c.plan.checkAt = now
	case retry || len(c.plan.suspects) > 0:
		c.plan.checkAt = now.Add(checkRetry)
	case len(denied) > 0:
		for w := range denied {
			if at := c.plan.verifiedAt[w].Add(denialRecheck); c.plan.checkAt.IsZero() || at.Before(c.plan.checkAt) {
				c.plan.checkAt = at
			}
		}
	}
	return changed
}
