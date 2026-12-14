package authclient

import (
	"context"
	"maps"
	"slices"
	"time"

	"storj.io/drpc"

	"github.com/anyproto/any-sync/auth/authproto"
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

// question is a refusal to ask a node about.
type question struct {
	write  write
	peerId string
	// confirmed tells a refusal the node has confirmed before from one it has only signalled
	confirmed bool
}

// planNodeRound makes the next round present the receipt to every sync and file node and
// ask about every refusal again. The lock is held.
func (c *client) planNodeRound(now time.Time) {
	clear(c.plan.pushes)
	for _, node := range c.nodeConf.Configuration().Nodes {
		if slices.ContainsFunc(node.Types, receiptNode) {
			c.plan.pushes[node.PeerId] = 0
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

	// a node that gave no answer is not asked again in the round
	silent := map[string]verdict{}
	ask := func(peerId string, w write) verdict {
		if v, ok := silent[peerId]; ok {
			return v
		}
		v := c.ask(ctx, peerId, w)
		if v == verdictUnknown || v == verdictGone {
			silent[peerId] = v
		}
		return v
	}
	pushed := make(map[string]verdict, len(pushes))
	for _, peerId := range pushes {
		pushed[peerId] = ask(peerId, write{perm: permOf(c.nodeConf.NodeTypes(peerId))})
	}
	answers := make([]verdict, len(questions))
	for i, q := range questions {
		answers[i] = ask(q.peerId, q.write)
	}
	if ctx.Err() != nil {
		return
	}
	if c.settle(pushed, questions, answers) {
		c.notify()
	}
}

// ask asks a connected node whether it lets the write through. The call goes through a
// connection of the pool, so it also carries a receipt the node has not got yet.
func (c *client) ask(ctx context.Context, peerId string, w write) verdict {
	p, err := c.pool.Pick(ctx, peerId)
	if err != nil {
		return verdictGone
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	var resp *authproto.CheckAuthResponse
	err = p.DoDrpc(ctx, func(conn drpc.Conn) (err error) {
		resp, err = authproto.NewDRPCAuthClient(conn).CheckAuth(ctx, &authproto.CheckAuthRequest{Perm: w.perm, SpaceId: w.spaceId})
		return err
	})
	switch {
	case err == nil && (resp.Allowed || !resp.Enforced):
		// a node that does not enforce refuses nothing
		return verdictAllowed
	case err == nil:
		return verdictRefused
	case isUnknownRPC(err):
		return verdictGone
	}
	return verdictUnknown
}

// settle takes the answers of a round and plans the next one. It reports whether the
// snapshot has changed.
func (c *client) settle(pushed map[string]verdict, questions []question, answers []verdict) (changed bool) {
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for peerId, v := range pushed {
		attempts, pending := c.plan.pushes[peerId]
		switch {
		case !pending:
		case v == verdictUnknown && attempts+1 < checkAttempts:
			c.plan.pushes[peerId] = attempts + 1
		default:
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
