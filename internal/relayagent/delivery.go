// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relayagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"sync"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/mx"
	"github.com/yousysadmin/mailyard/internal/core/safego"
	"github.com/yousysadmin/mailyard/internal/core/smtpclient"
)

// Deliverer drains the spool into the internet.
type Deliverer struct {
	Spool    *Spool
	Lookup   *mx.Lookup
	Log      *slog.Logger
	HELO     string
	SMTPPort int
	Network  string

	// GuardPrivate refuses an MX that resolves into private or reserved
	// space - see smtpclient.DirectConfig.
	GuardPrivate bool

	// MaxLifetime bounds how long a message may keep failing.
	MaxLifetime time.Duration

	// AttemptTimeout bounds one SMTP conversation end to end. Zero
	// means defaultAttemptTimeout.
	AttemptTimeout time.Duration

	// Concurrency caps simultaneous outbound sessions. One recipient
	// domain gets at most half of them - see domainShare.
	Concurrency int

	// PollInterval is the floor. Most work arrives via Wake.
	PollInterval time.Duration

	// Report is called with every terminal outcome. Nil during tests
	// that only care about the wire.
	Report func(context.Context, Outcome)

	// Send is a test seam. Nil means smtpclient.SendDirect.
	Send func(context.Context, smtpclient.DirectConfig, []string, *smtpclient.Raw) (*smtpclient.DirectResult, error)

	wake chan struct{}
	once sync.Once

	// inFlight is the domain of every message being attempted, by
	// message id. A pass starts while earlier deliveries still run, and
	// without this the same message would be attempted twice at once
	// and delivered twice.
	mu       sync.Mutex
	inFlight map[string]string

	// rested is when a message just attempted may be tried again, by
	// message id - see attemptRest.
	rested map[string]time.Time

	// scan admits one pass at a time, and running counts the attempts
	// they started.
	scan    sync.Mutex
	running sync.WaitGroup
}

// Outcome is one terminal result for one recipient.
type Outcome struct {
	EmailID   string
	Recipient string

	// Delivered is true when the destination accepted it.
	Delivered bool

	// Permanent says the ADDRESS was refused: an RCPT TO refusal, or a
	// domain that takes no mail. The platform suppresses it on this
	// word. A message refused as a whole, one that ran out of time and
	// one the node lost are final too, and none is the recipient's
	// fault.
	Permanent bool
	Reason    string
}

func (d *Deliverer) init() {
	d.once.Do(func() {
		d.wake = make(chan struct{}, 1)
		d.inFlight = map[string]string{}
		d.rested = map[string]time.Time{}
	})
}

// Wake asks the loop to look now. Coalesced: a wake is
// level-triggered, so several arrivals during one pass are one nudge.
func (d *Deliverer) Wake() {
	d.init()
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Start runs until ctx is done.
func (d *Deliverer) Start(ctx context.Context) {
	d.init()
	interval := d.PollInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}

	tick := time.Tick(interval)

	for {
		began := time.Now()
		d.dispatch(ctx)
		ended := time.Now()

		select {
		case <-ctx.Done():
			return
		case <-tick:
		case <-d.wake:
		}

		// A pass reads the whole queue and every finished delivery asks
		// for one, so a long backlog is read at most a third of the time.
		if wait := 2*ended.Sub(began) - time.Since(ended); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}
}

// dispatch starts an attempt for every due message there is a free slot
// for, and does not wait for any of them. Waiting made every pass as
// long as its slowest destination, so one exchanger holding its
// connection open stopped all other mail for the whole attempt timeout.
func (d *Deliverer) dispatch(ctx context.Context) {
	// init here as well as in Start. The in-flight map is what stops
	// one message being delivered twice, and a guard that depends on
	// some other method having run first is not a guard.
	d.init()

	d.scan.Lock()
	defer d.scan.Unlock()

	concurrency := d.Concurrency
	if concurrency < 1 {
		concurrency = 4
	}

	// Read BEFORE the queue. A delivery that ends in between is still
	// skipped, where the other order would find it in the list read,
	// no longer in flight, and send it again.
	flying, resting := d.occupied()
	free := concurrency - len(flying)
	if free <= 0 {
		return
	}

	due, err := d.Spool.Due(time.Now(), 0)
	if err != nil {
		d.Log.Error("relay node: could not read the queue", "err", err)

		return
	}

	perDomain := map[string]int{}
	for _, domain := range flying {
		perDomain[domain]++
	}

	for _, m := range due {
		if free == 0 {
			return
		}

		if _, busy := flying[m.ID]; busy || resting[m.ID] || perDomain[m.Domain] >= domainShare(concurrency) {
			continue
		}

		if !d.claim(m.ID, m.Domain) {
			continue
		}

		free--
		perDomain[m.Domain]++
		d.running.Add(1)
		safego.Go(d.Log, "relay node: deliver", func() {
			defer func() {
				d.rest(m.ID)
				d.release(m.ID)
				d.running.Done()
				d.Wake()
			}()
			d.attempt(ctx, m)
		})
	}
}

// domainShare is how many sessions one recipient domain may hold: half,
// so a domain whose exchanger stalls leaves room for the others however
// much mail is queued for it.
func domainShare(concurrency int) int {
	return max(concurrency/2, 1)
}

// attemptRest keeps a message out of the passes that follow its own
// attempt. An attempt normally removes the message or puts it off for a
// minute or more. When neither could be written down - a full disk - it
// is still due, and without a rest it would be sent again at once, over
// and over.
const attemptRest = 30 * time.Second

func (d *Deliverer) rest(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rested[id] = time.Now().Add(attemptRest)
}

// occupied returns the messages in flight with their domains, and the
// ones resting after an attempt.
func (d *Deliverer) occupied() (flying map[string]string, resting map[string]bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := time.Now()
	maps.DeleteFunc(d.rested, func(_ string, until time.Time) bool { return !now.Before(until) })

	resting = make(map[string]bool, len(d.rested))
	for id := range d.rested {
		resting[id] = true
	}

	return maps.Clone(d.inFlight), resting
}

func (d *Deliverer) claim(id, domain string) bool {
	d.init()
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, busy := d.inFlight[id]; busy {
		return false
	}

	d.inFlight[id] = domain

	return true
}

func (d *Deliverer) release(id string) {
	d.init()
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.inFlight, id)
}

// attempt makes one delivery attempt for one message.
func (d *Deliverer) attempt(ctx context.Context, m *Message) {
	m.Attempts++

	// Out of time before anything else. A message past its lifetime
	// must not make another connection, however transient its last
	// failure looked.
	if d.expired(m) {
		d.giveUp(ctx, m, false, "gave up after "+d.MaxLifetime.String())

		return
	}

	body, err := d.Spool.Body(m.ID)
	if err != nil {
		// The bytes are gone and no retry brings them back. Report it
		// as a failure rather than leaving a message that can never
		// succeed cycling through the queue forever.
		d.Log.Error("relay node: message body is unreadable", "id", m.ID, "err", err)
		d.giveUp(ctx, m, false, "message body was lost on the node")

		return
	}

	targets, err := d.Lookup.Resolve(ctx, m.Domain)
	if err != nil {
		if mxErr, ok := errors.AsType[*mx.Error](err); ok && mxErr.Permanent() {
			d.giveUp(ctx, m, true, mxErr.Error())

			return
		}

		d.defer_(m, err.Error())

		return
	}

	hosts := make([]string, 0, len(targets))
	for _, t := range targets {
		hosts = append(hosts, t.Host)
	}

	network := d.Network
	if network == "" {
		network = "tcp4"
	}

	cfg := smtpclient.DirectConfig{
		HELO:         d.HELO,
		Port:         d.SMTPPort,
		Network:      network,
		GuardPrivate: d.GuardPrivate,
	}
	send := d.Send
	if send == nil {
		send = smtpclient.SendDirect
	}

	timeout := d.AttemptTimeout
	if timeout <= 0 {
		timeout = defaultAttemptTimeout
	}

	sendCtx, cancel := context.WithTimeout(ctx, timeout)
	res, err := send(sendCtx, cfg, hosts, &smtpclient.Raw{
		EnvelopeFrom: m.EnvelopeFrom,
		To:           m.Recipients,
		Data:         body,
	})
	cancel()
	if err != nil {
		if permanent(err) {
			// The destination refused the message itself, not one
			// recipient, or the envelope cannot be written at all.
			// Retrying asks the same question again. A blocklisted IP or
			// a content rule says nothing about the addresses.
			d.giveUp(ctx, m, false, err.Error())

			return
		}

		d.defer_(m, err.Error())

		return
	}

	// Accepted recipients are done. Report each and drop it from the
	// message, so a retry for the rest cannot deliver to them twice.
	for _, rcpt := range res.Accepted {
		d.report(ctx, Outcome{
			EmailID: m.EmailID, Recipient: rcpt, Delivered: true,
			Reason: "delivered via " + res.Host,
		})
	}

	var retry []string
	for rcpt, rerr := range res.Rejected {
		if permanent(rerr) {
			d.report(ctx, Outcome{
				EmailID: m.EmailID, Recipient: rcpt, Permanent: true,
				Reason: rerr.Error(),
			})
			continue
		}

		retry = append(retry, rcpt)
	}

	if len(retry) == 0 {
		// Done with this message either way, but say which. A message
		// every recipient refused is not "delivered", and an operator
		// reading that line would go looking for mail that was never
		// sent.
		msg := "relay node: delivered"
		if len(res.Accepted) == 0 {
			msg = "relay node: refused by the destination"
		}

		d.Log.Info(msg,
			"id", m.ID, "domain", m.Domain, "host", res.Host, "tls", res.TLS,
			"accepted", len(res.Accepted), "refused", len(res.Rejected))
		if err := d.Spool.Remove(m.ID); err != nil {
			d.Log.Error("relay node: could not remove a delivered message", "id", m.ID, "err", err)
		}

		return
	}

	m.Recipients = retry
	d.defer_(m, "some recipients deferred")
}

// permanent reports a refusal that retrying cannot change: a 5xx reply,
// or an envelope address that is not one SMTP path.
func permanent(err error) bool {
	if se, ok := errors.AsType[*smtpclient.SendError](err); ok {
		return se.Permanent()
	}

	_, ok := errors.AsType[*smtpclient.PathError](err)

	return ok
}

// defaultAttemptTimeout matches the platform worker's attempt_timeout
// default. The idle deadline alone lets a peer that trickles a byte a
// minute hold a session for good.
const defaultAttemptTimeout = 10 * time.Minute

func (d *Deliverer) expired(m *Message) bool {
	if d.MaxLifetime <= 0 {
		return false
	}

	return time.Since(m.AcceptedAt) > d.MaxLifetime
}

// defer_ schedules the next attempt.
//
// Exponential with a ceiling, which is what every MTA does and for a
// reason worth stating: a receiver that is throttling wants fewer
// connections, and a fixed short retry is indistinguishable from
// hammering.
func (d *Deliverer) defer_(m *Message, reason string) {
	m.LastError = reason
	m.NextAttempt = time.Now().Add(backoff(m.Attempts))
	if err := d.Spool.Update(m); err != nil {
		d.Log.Error("relay node: could not update a queued message", "id", m.ID, "err", err)
	}

	d.Log.Warn("relay node: deferred",
		"id", m.ID, "domain", m.Domain, "attempt", m.Attempts,
		"next", m.NextAttempt.Format(time.RFC3339), "reason", reason)
}

// giveUp reports every remaining recipient as failed and drops the
// message. addressRefused says the addresses themselves are bad, which
// has the platform suppress them - see Outcome.Permanent.
func (d *Deliverer) giveUp(ctx context.Context, m *Message, addressRefused bool, reason string) {
	for _, rcpt := range m.Recipients {
		d.report(ctx, Outcome{
			EmailID: m.EmailID, Recipient: rcpt,
			Permanent: addressRefused, Reason: reason,
		})
	}

	d.Log.Warn("relay node: gave up",
		"id", m.ID, "domain", m.Domain, "attempts", m.Attempts, "reason", reason)

	if err := d.Spool.Remove(m.ID); err != nil {
		d.Log.Error("relay node: could not remove an abandoned message", "id", m.ID, "err", err)
	}
}

func (d *Deliverer) report(ctx context.Context, o Outcome) {
	if d.Report == nil {
		return
	}

	if o.EmailID == "" {
		// Nothing to attribute it to. Logged rather than silently
		// dropped, because a message with no id means the sending side
		// stopped stamping the header.
		d.Log.Warn("relay node: outcome has no sending id",
			"recipient", o.Recipient, "delivered", o.Delivered)

		return
	}

	d.Report(ctx, o)
}

// backoff grows the gap between attempts: about a minute, then five,
// fifteen, an hour, capped at four.
func backoff(attempt int) time.Duration {
	attempt = max(attempt, 1)
	const base = time.Minute
	const ceiling = 4 * time.Hour

	d := time.Duration(math.Pow(3, float64(attempt-1))) * base
	if d > ceiling || d <= 0 {
		return ceiling
	}

	return d
}

// SweepExpired drops messages past their lifetime even if nothing has
// tried them lately, so a node that was offline for a week does not
// wake up and deliver a stack of stale mail.
func (d *Deliverer) SweepExpired(ctx context.Context) error {
	all, err := d.Spool.All()
	if err != nil {
		return err
	}

	for _, m := range all {
		if d.expired(m) {
			d.giveUp(ctx, m, false, fmt.Sprintf("gave up after %s", d.MaxLifetime))
		}
	}

	return nil
}
