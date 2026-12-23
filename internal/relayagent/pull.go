// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relayagent

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Pull mode: the node fetches its mail instead of listening for it.
//
// A listener node is dialed by the delivery worker over mutual TLS. A
// node behind NAT, or one that may only egress through a proxy, cannot
// be dialed - so the platform assigns it messages and the node claims
// them over the same HTTPS control channel it heartbeats on, which is
// plain outbound and honours HTTPS_PROXY. What arrives is the finished
// message - signed, headers set - and goes into the same spool the
// listener would have put it in, so delivery, retries, reporting and
// the lifetime rule are one code path whichever way the bytes came.

// claimWait is how long one claim parks on the platform when nothing
// is assigned. The platform caps it (relay_nodes.claim_wait_max) and
// wakes the poll on an assignment, so this bounds latency only when a
// wake is lost.
const claimWait = 30 * time.Second

// claimRetry paces claims after a control error.
const claimRetry = 5 * time.Second

// maxHeld is how many messages the spool may hold before the node takes
// no more. Deferred mail counts, and a greylisted or dead domain keeps
// it for days, so this has to be far above an ordinary backlog.
const maxHeld = 10_000

// maxHolding is the platform's bound on the ids one claim may name
// (claimInput.Holding). Above maxHeld, so a full spool can still name
// everything in it.
const maxHolding = 20_000

func (a *Agent) pullLoop(ctx context.Context) {
	for ctx.Err() == nil {
		holding, err := a.spool.EmailIDs()
		if err != nil {
			a.log.Error("relay node: could not list the spool", "err", err)
		}

		if len(holding) >= maxHeld {
			if !a.keepHeld(ctx, holding) {
				return
			}

			continue
		}

		max := a.cfg.DeliveryConcurrency * 2
		if max < 1 {
			max = 8
		}

		started := time.Now()
		msgs, err := a.ctrl.Claim(ctx, a.nodeID, a.token, max, claimWait, holding)
		if err != nil {
			if ctx.Err() != nil {
				return
			}

			if a.claimsRefused(err) {
				return
			}

			a.log.Warn("relay node: claim failed, will retry", "err", err)
			select {
			case <-time.After(claimRetry):
			case <-ctx.Done():
			}

			continue
		}

		spooled := 0
		for _, m := range msgs {
			n, err := a.spoolClaimed(m)
			if err != nil {
				a.log.Error("relay node: could not spool a claimed message", "email_id", m.ID, "err", err)
				continue
			}

			spooled += n
		}

		if spooled > 0 {
			a.log.Info("relay node: claimed", "messages", len(msgs), "spooled", spooled)
			a.Deliverer.Wake()
		}

		// An empty answer that came back long before the wait it asked
		// for did not park, so asking again at once would loop on the
		// control plane and spend the address's chatter budget for every
		// node behind it.
		if len(msgs) == 0 && time.Since(started) < claimEarly {
			select {
			case <-time.After(claimRetry):
			case <-ctx.Done():
			}
		}
	}
}

// keepHeld tells the platform the node still holds its messages, taking
// nothing new, and waits before the next look. There is no call for
// that alone, so the claim asks for one message and drops what comes
// back: a claim changes no row, so a message nobody spooled runs out
// its assignment and goes back to the queue. Reports false when the
// loop must end.
func (a *Agent) keepHeld(ctx context.Context, holding []string) bool {
	a.log.Warn("relay node: the spool is full, taking no new mail until it drains", "held", len(holding))

	named := holding[:min(len(holding), maxHolding)]
	if _, err := a.ctrl.Claim(ctx, a.nodeID, a.token, 1, 0, named); err != nil {
		if ctx.Err() != nil || a.claimsRefused(err) {
			return false
		}

		a.log.Warn("relay node: could not renew the held messages, will retry", "err", err)
	}

	select {
	case <-time.After(claimWait):
		return true
	case <-ctx.Done():
		return false
	}
}

// claimsRefused reports, and logs, an answer that ends claiming: the
// platform does not accept this node. Narrower than Fatal, because a
// claim it could not read is about that claim. Ending on one left a node
// with a long backlog delivering nothing until somebody restarted it.
func (a *Agent) claimsRefused(err error) bool {
	ce, ok := errors.AsType[*ControlError](err)
	if !ok {
		return false
	}

	switch ce.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
	default:
		return false
	}

	a.log.Error("relay node: the control plane refuses this node's claims - it will deliver what it has and take nothing new",
		"err", err)

	return true
}

// claimEarly is how soon an empty claim counts as one that did not park.
const claimEarly = 2 * time.Second

// spoolClaimed puts one claimed message into the spool, one entry per
// recipient domain the way the listener does, and reports how many it
// wrote. An entry that is already there is left alone: a claim returns
// the same rows until they are reported, and overwriting one mid-flight
// would hand its accepted recipients back to it.
func (a *Agent) spoolClaimed(m ClaimedMessage) (int, error) {
	body, err := base64.StdEncoding.DecodeString(m.RawB64)
	if err != nil {
		return 0, err
	}

	byDomain := map[string][]string{}
	for _, rcpt := range m.Recipients {
		_, domain, ok := strings.CutLast(rcpt, "@")
		if !ok || domain == "" {
			continue
		}

		// Already delivered or refused here, and the platform has not
		// heard yet. Spooling it again would send it twice.
		if done, err := a.spool.HasOutcome(m.ID, rcpt); err != nil {
			return 0, err
		} else if done {
			continue
		}

		domain = strings.ToLower(domain)
		byDomain[domain] = append(byDomain[domain], rcpt)
	}

	now := time.Now().UTC()
	written := 0
	for domain, rcpts := range byDomain {
		id := claimedID(m.ID, domain)
		if held, err := a.spool.Has(id); err != nil {
			return written, err
		} else if held {
			continue
		}

		msg := &Message{
			ID:           id,
			EmailID:      m.ID,
			EnvelopeFrom: m.EnvelopeFrom,
			Domain:       domain,
			Recipients:   rcpts,
			AcceptedAt:   now,
			NextAttempt:  now,
		}
		if err := a.spool.Put(msg, body); err != nil {
			return written, err
		}

		written++
	}

	return written, nil
}

// claimedID is the spool id of one claimed message for one domain.
// Deterministic, so a second claim of the same message finds its
// entries instead of making new ones. The domain is hashed: the id is
// a file name, and a domain is not.
func claimedID(emailID, domain string) string {
	sum := sha256.Sum256([]byte(domain))

	return emailID + "-" + hex.EncodeToString(sum[:8])
}
