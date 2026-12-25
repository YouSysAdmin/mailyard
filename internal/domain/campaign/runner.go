// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package campaign

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/ids"
	"github.com/yousysadmin/mailyard/internal/core/smtpclient"

	"github.com/yousysadmin/mailyard/internal/core/notify"
	"github.com/yousysadmin/mailyard/internal/core/quota"
	"github.com/yousysadmin/mailyard/internal/core/render"
	"github.com/yousysadmin/mailyard/internal/core/safego"
	"github.com/yousysadmin/mailyard/internal/core/store"
	"github.com/yousysadmin/mailyard/internal/core/tracking"
	"github.com/yousysadmin/mailyard/internal/domain/email"
	"github.com/yousysadmin/mailyard/internal/domain/subscriberlist"
	cmodel "github.com/yousysadmin/mailyard/internal/models/campaign"
	emailmodel "github.com/yousysadmin/mailyard/internal/models/email"
	nmodel "github.com/yousysadmin/mailyard/internal/models/notification"
	submodel "github.com/yousysadmin/mailyard/internal/models/subscriber"
	tmodel "github.com/yousysadmin/mailyard/internal/models/template"
	whmodel "github.com/yousysadmin/mailyard/internal/models/webhook"
)

// claimLease bounds how long a crashed batch blocks its campaign.
const claimLease = 2 * time.Minute

// sendTimeout bounds handing one message to the email service.
// unsentAfter is how old a claim with no email behind it must be before
// its runner is taken for dead, and has to stay well above sendTimeout:
// a send still running past it would go out twice. lostAfter is how old
// before the message is failed rather than sent.
const (
	sendTimeout = 2 * time.Minute
	unsentAfter = 10 * time.Minute
	lostAfter   = 24 * time.Hour
)

// maxHandoffs is how many times a message is tried before a failure that
// is not its own ends it, which with deferral is about three hours.
const maxHandoffs = 10

// deferral is how long to wait after the given number of failed tries: a
// minute, doubling to half an hour.
func deferral(attempts int) time.Duration {
	return min(time.Minute<<min(max(attempts, 0), 10), 30*time.Minute)
}

// Runner drains sending campaigns: fan-out on first claim, then
// throttled batches of pending messages rendered per subscriber and
// handed to the email service. One goroutine, started from serve.go.
type Runner struct {
	Store        *store.Store
	EmailService *email.Service
	Log          *slog.Logger

	// Emit fans campaign lifecycle events to webhooks (nil-safe).
	Emit func(ctx context.Context, projID, event, sender string, payload any)

	// Notify returns the in-app notification raiser. A function because
	// the runner is built before serve.go has one. Nil-safe.
	Notify func() *notify.Raiser

	// Tracking signs pixel / click / unsubscribe / web view URLs.
	// When disabled (no public_url) campaigns send untracked.
	Tracking *tracking.Signer

	// BatchSize caps messages per batch, PollInterval paces the loop.
	BatchSize    int
	PollInterval time.Duration

	// Broadcast, when set, carries a wake to the other nodes. Set it
	// before Start. See Wake.
	Broadcast func()

	wake    chan struct{}
	stop    chan struct{}
	done    chan struct{}
	once    sync.Once
	started atomic.Bool
}

// NewRunner builds a Runner.
func NewRunner(st *store.Store, svc *email.Service, log *slog.Logger,
	emit func(ctx context.Context, projID, event, sender string, payload any),
	signer *tracking.Signer, batchSize int, pollInterval time.Duration) *Runner {
	if emit == nil {
		emit = func(context.Context, string, string, string, any) {}
	}

	if signer == nil {
		signer = tracking.NewSigner("", "")
	}

	return &Runner{
		Store:        st,
		EmailService: svc,
		Log:          log,
		Emit:         emit,
		Tracking:     signer,
		BatchSize:    batchSize,
		PollInterval: pollInterval,
		wake:         make(chan struct{}, 1),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
}

// Wake nudges every node (campaign started or resumed).
// Non-blocking. The console node that starts a campaign is usually
// not the node that will run it.
func (r *Runner) Wake() {
	r.WakeLocal()
	if r.Broadcast != nil {
		r.Broadcast()
	}
}

// WakeLocal nudges this process only. The cross-node listener calls
// this - Wake would rebroadcast every notification it received and
// the nudge would circle the cluster forever.
func (r *Runner) WakeLocal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Start blocks in the poll loop until Stop or ctx cancellation. Run
// it in a goroutine.
func (r *Runner) Start(ctx context.Context) {
	r.started.Store(true)
	defer close(r.done)
	r.Log.Info("campaign: runner started",
		"batch_size", r.BatchSize, "poll_interval", r.PollInterval.String())
	ticker := time.Tick(r.PollInterval)
	for {
		// Guard each poll rather than the loop: a panic on one batch
		// must cost that batch, not the runner. Without this the whole
		// process dies and every campaign stalls.
		func() {
			defer safego.Recover(r.Log, "campaign: poll")
			r.pollOnce(ctx)
		}()
		select {
		case <-ticker:
		case <-r.wake:
		case <-r.stop:
			return
		case <-ctx.Done():
			return
		}
	}
}

// Stop halts the loop after the current batch finishes.
//
// Safe on a runner that was never started. An api-role node builds
// one (the console needs Wake to reach the workers) without running
// its loop, and done is closed by Start - so waiting on it there
// would spend the whole timeout, on every shutdown, achieving
// nothing.
func (r *Runner) Stop(timeout time.Duration) {
	r.once.Do(func() { close(r.stop) })
	if !r.started.Load() {
		return
	}

	select {
	case <-r.done:
		r.Log.Info("campaign: runner stopped")
	case <-time.After(timeout):
		r.Log.Warn("campaign: runner stop timed out")
	}
}

// pollOnce promotes due scheduled campaigns, then processes batches
// until no campaign is due.
func (r *Runner) pollOnce(ctx context.Context) {
	now := time.Now().UTC()

	// A query cut by our own shutdown is not a failure. ctx.Err is asked
	// rather than the error, which the driver may wrap past errors.Is.
	if n, err := r.Store.Campaign.PromoteScheduled(ctx, now); err != nil {
		if ctx.Err() != nil {
			return
		}

		r.Log.Error("campaign: promote scheduled", "err", err)
	} else if n > 0 {
		r.Log.Info("campaign: scheduled campaigns started", "count", n)
	}

	for {
		select {
		case <-r.stop:
			return
		case <-ctx.Done():
			return
		default:
		}

		c, err := r.Store.Campaign.ClaimDue(ctx, time.Now().UTC(), claimLease)
		if err != nil {
			if ctx.Err() != nil {
				return
			}

			r.Log.Error("campaign: claim", "err", err)

			return
		}

		if c == nil {
			return
		}

		r.processBatch(ctx, c)
	}
}

// processBatch runs one unit of work for a claimed campaign: fan-out
// when messages do not exist yet, else one throttled batch.
func (r *Runner) processBatch(ctx context.Context, c *cmodel.Campaign) {
	fanned, err := r.Store.Campaign.HasMessages(ctx, c.ID)
	if err != nil {
		r.Log.Error("campaign: has messages", "campaign_id", c.ID, "err", err)

		return
	}

	if !fanned {
		if err := r.fanOut(ctx, c); err != nil {
			if errors.Is(err, errListGone) {
				r.abandon(ctx, c)

				return
			}

			r.Log.Error("campaign: fan out", "campaign_id", c.ID, "err", err)

			// Leave the lease in place: the next claim retries after
			// claimLease instead of hot-looping a broken campaign.
			return
		}
	}

	now := time.Now().UTC()
	batch, err := r.Store.Campaign.PendingDue(ctx, c.ID, now, r.BatchSize)
	if err != nil {
		r.Log.Error("campaign: pending due", "campaign_id", c.ID, "err", err)

		return
	}

	quotaPaused := false
	if len(batch) > 0 {
		quotaPaused = r.deliverBatch(ctx, c, batch)
	}

	remaining, err := r.Store.Campaign.CountPending(ctx, c.ID)
	if err != nil {
		r.Log.Error("campaign: count pending", "campaign_id", c.ID, "err", err)

		return
	}

	// Nothing left to send, or nothing due: the moment to look for
	// messages a runner claimed and died holding. The campaign is not
	// finished while one is unaccounted for.
	recovered, waiting := 0, 0
	if remaining == 0 || len(batch) == 0 {
		now := time.Now().UTC()
		since := c.CreatedAt
		if c.StartedAt != nil {
			since = *c.StartedAt
		}

		recovered, waiting, err = r.Store.Campaign.RecoverUnsent(ctx, c.ProjectID, c.ID,
			since.Add(-time.Hour), now.Add(-unsentAfter), now.Add(-lostAfter), maxHandoffs)
		if err != nil {
			r.Log.Error("campaign: recover unsent", "campaign_id", c.ID, "err", err)

			return
		}

		if recovered > 0 {
			r.Log.Warn("campaign: messages claimed and never sent are pending again",
				"campaign_id", c.ID, "messages", recovered)
		}
	}

	if remaining == 0 && recovered == 0 && waiting == 0 {
		r.complete(ctx, c)

		return
	}

	// Throttle: SendRate spaces the batches, local-time scheduling
	// parks the loop until the next message is due.
	next := time.Now().UTC()
	if c.SendRate > 0 && len(batch) > 0 {
		next = next.Add(time.Duration(float64(len(batch)) / float64(c.SendRate) * float64(time.Minute)))
	}

	if len(batch) == 0 && recovered == 0 && waiting == 0 {
		if nd, err := r.Store.Campaign.NextDeliverAt(ctx, c.ID); err == nil && nd != nil && nd.After(next) {
			next = *nd
		} else {
			next = next.Add(r.PollInterval)
		}
	}

	// Still unaccounted for, so look again on the next poll and not at
	// once.
	if floor := time.Now().UTC().Add(r.PollInterval); recovered+waiting > 0 && next.Before(floor) {
		next = floor
	}

	// A quota pause means try again once the window has moved, and it
	// needs a floor of its own: with send_rate 0 next is still NOW, so
	// pollOnce would re-claim this campaign in the same pass and spin
	// at full speed - claim, pending read, subscriber read, render,
	// quota check - until the window rolls, up to an hour of pegging
	// the node and the database over one oversized campaign.
	if quotaPaused {
		r.raiseHeld(ctx, c)

		if floor := time.Now().UTC().Add(r.PollInterval); next.Before(floor) {
			next = floor
		}
	}

	// Only while it is still sending. An operator who paused or cancelled
	// during the batch above has already written that, and without the
	// guard this overwrites it and carries on.
	moved, err := r.Store.Campaign.SetRunState(ctx, c.ID, cmodel.StatusSending, nil, nil, &next, cmodel.StatusSending)
	if err != nil {
		r.Log.Error("campaign: set run state", "campaign_id", c.ID, "err", err)

		return
	}

	if !moved {
		r.Log.Info("campaign: left alone, no longer sending", "campaign_id", c.ID)
	}
}

// fanOut materializes the audience into campaign_messages, assigning
// A/B variants and per-subscriber local delivery times.
func (r *Runner) fanOut(ctx context.Context, c *cmodel.Campaign) error {
	list, err := r.Store.SubscriberList.Get(ctx, c.ProjectID, c.ListID)
	if err != nil {
		return err
	}

	if list == nil {
		return errListGone
	}

	recipients, optedOut, err := r.Store.SubscriberList.ResolveAudience(ctx, r.Store.Subscriber, c.ProjectID, list)
	if err != nil {
		return err
	}

	msgs := make([]*cmodel.Message, 0, len(recipients)+len(optedOut))
	for _, sub := range recipients {
		m := &cmodel.Message{
			CampaignID:   c.ID,
			SubscriberID: sub.ID,
			Status:       cmodel.MsgPending,
		}
		if c.SendAtLocalTime {
			m.DeliverAt = localDeliverAt(c, sub)
		}

		msgs = append(msgs, m)
	}

	assignVariants(c, msgs)

	// An opt-out is part of the audience the campaign was addressed to,
	// recorded as skipped so the counts add up to it.
	for _, sub := range optedOut {
		msgs = append(msgs, &cmodel.Message{
			CampaignID: c.ID, SubscriberID: sub.ID,
			Status: cmodel.MsgSkipped, ErrorMessage: subscriberlist.RefusedOptedOut,
		})
	}

	if len(msgs) > 0 {
		if err := r.Store.Campaign.BulkCreateMessages(ctx, msgs); err != nil {
			return err
		}
	}

	r.Log.Info("campaign: fanned out", "campaign_id", c.ID, "recipients", len(msgs))
	r.Emit(ctx, c.ProjectID, whmodel.EventCampaignStarted, c.FromEmail, eventPayload(c, map[string]int{"recipients": len(msgs)}))
	r.raiser().Raise(ctx, &nmodel.Notification{
		ProjectID: c.ProjectID,
		Type:      nmodel.TypeCampaignStarted,
		Severity:  nmodel.SeverityInfo,
		Title:     fmt.Sprintf("Campaign %q started", c.Name),
		Body:      fmt.Sprintf("Sending to %d recipients.", len(msgs)),
		Link:      "/campaigns/" + c.ID,
		DedupeKey: "campaign_started:" + c.ID,
	})

	return nil
}

// deliverBatch renders and queues one batch of messages. It reports
// whether it stopped on a quota rejection, which processBatch turns
// into a delay - a quota pause with no delay is an immediate re-claim.
func (r *Runner) deliverBatch(ctx context.Context, c *cmodel.Campaign, batch []*cmodel.Message) (quotaPaused bool) {
	queued, failed, deferred := 0, 0, 0
	b := &batchMemo{resolve: r.EmailService.ResolveTemplate, links: map[string]bool{}}
	for _, m := range batch {
		// Set by deliverMessage once it has claimed the message.
		m.EmailID = ""

		select {
		case <-r.stop:
			return false
		case <-ctx.Done():
			return false
		default:
		}

		// Has the operator stopped this since the batch was claimed?
		// A batch is bounded by batchSize and spaced by SendRate, so a
		// loop that only noticed between batches would send hundreds
		// more messages, minutes apart, after the button.
		//
		// One indexed read per message, against several queries plus a
		// render and an insert in deliverMessage - and it decides whether
		// this recipient is mailed at all, which is not a thing to batch
		// up and check later.
		//
		// A read error is not treated as a stop: the campaign is sending
		// as far as anything here knows, and refusing to send on a
		// transient blip would strand the batch.
		if status, err := r.Store.Campaign.Status(ctx, c.ProjectID, c.ID); err != nil {
			r.Log.Error("campaign: read status", "campaign_id", c.ID, "err", err)
		} else if status != cmodel.StatusSending {
			r.Log.Info("campaign: batch stopped early",
				"campaign_id", c.ID, "status", status, "queued", queued, "remaining", len(batch)-queued-failed-deferred)

			// A cancel during the fan-out skipped what was pending
			// before there was anything to skip.
			if status == cmodel.StatusCancelled {
				if _, serr := r.Store.Campaign.SkipPending(ctx, c.ID, "campaign cancelled"); serr != nil {
					r.Log.Error("campaign: skip pending", "campaign_id", c.ID, "err", serr)
				}
			}

			return false
		}

		if err := r.deliverMessage(ctx, c, m, b); err != nil {
			// A quota rejection is a WAIT, not a failure.
			//
			// quota.Error is the type the HTTP surface answers 429 with
			// and the relay answers 452 with, both meaning try again when
			// the window rolls. Marking it MsgFailed would burn the
			// remainder of a campaign larger than the plan's hourly
			// limit. The message stays pending and the batch stops: the
			// loop comes back after next_batch_at, by which time the
			// window has moved.
			if qe, ok := errors.AsType[*quota.Error](err); ok {
				r.Log.Warn("campaign: batch paused on quota",
					"campaign_id", c.ID, "queued", queued, "reason", qe.Error())

				return true
			}

			// Shutting down. What was claimed stays claimed.
			if ctx.Err() != nil {
				return false
			}

			// Only a refusal is about this message. Anything else is a
			// database or a store that did not answer, and failing on it
			// cost the recipient the campaign over one dropped
			// connection.
			if _, refused := errors.AsType[*email.RequestError](err); !refused {
				deferred++
				r.putOff(ctx, c, m, err)

				continue
			}

			failed++
			if uerr := r.Store.Campaign.SettleMessage(ctx, m.ID, m.EmailID, cmodel.MsgFailed, err.Error()); uerr != nil {
				r.Log.Error("campaign: update message", "message_id", m.ID, "err", uerr)
			}

			continue
		}

		queued++
	}

	r.Log.Info("campaign: batch processed",
		"campaign_id", c.ID, "queued", queued, "failed", failed, "deferred", deferred)

	return false
}

// putOff leaves a message to be tried again.
//
// One already claimed keeps its claim: the error may have come back from
// a commit that landed, and only RecoverUnsent, which looks for the email
// row once the claim is old, can tell. Until then it carries the reason.
func (r *Runner) putOff(ctx context.Context, c *cmodel.Campaign, m *cmodel.Message, cause error) {
	r.Log.Warn("campaign: message put off", "campaign_id", c.ID, "message_id", m.ID,
		"attempts", m.Attempts+1, "claimed", m.EmailID != "", "err", cause)

	var err error
	if m.EmailID != "" {
		err = r.Store.Campaign.SettleMessage(ctx, m.ID, m.EmailID, cmodel.MsgQueued, cause.Error())
	} else {
		err = r.Store.Campaign.DeferMessage(ctx, m.ID,
			time.Now().UTC().Add(deferral(m.Attempts)), maxHandoffs, cause.Error())
	}

	if err != nil {
		r.Log.Error("campaign: put off message", "message_id", m.ID, "err", err)
	}
}

// deliverMessage renders the campaign template for one subscriber and
// queues the email.
func (r *Runner) deliverMessage(ctx context.Context, c *cmodel.Campaign, m *cmodel.Message, b *batchMemo) error {
	// Asked again here, because an opt-out made after the fan-out counts
	// as much as one made before it.
	sub, refused, err := subscriberlist.Consent(ctx, r.Store, c.ProjectID, c.ListID, m.SubscriberID)
	if err != nil {
		return err
	}

	if refused != "" {
		return r.Store.Campaign.SettleMessage(ctx, m.ID, "", cmodel.MsgSkipped, refused)
	}

	out, t, err := renderForSubscriber(ctx, b.resolveTemplate, c, m.Variant, sub)
	if err != nil {
		return err
	}

	sender := c.FromEmail
	if c.FromName != "" {
		// Through the formatter: a name with a comma composed by hand is
		// two addresses to a parser, and a non-ASCII one needs encoding.
		sender = smtpclient.FormatAddress(c.FromName, c.FromEmail)
	}

	req := &email.SendRequest{
		// Minted here, before the row exists, so the message can be
		// claimed under it and the web view token can embed it. The
		// service honors the pinned id.
		ID:      ids.New(),
		From:    sender,
		ReplyTo: c.ReplyTo,
		To:      []string{sub.Email},
		Subject: out.Subject,
		HTML:    out.HTML,
		Text:    out.Text,
		// The campaign's own headers. The project's defaults are laid
		// under them by the send service, like every other path.
		Headers: c.Headers,
		// The campaign's pool, already resolved to an id when the
		// campaign was created. Empty means the project's default.
		Route:          email.Route{GroupID: c.SMTPGroupID},
		DisableSigning: c.DisableSigning,
		TemplateName:   t.Name,
		CampaignID:     c.ID,
	}
	if err := r.EmailService.AttachTemplateFiles(ctx, c.ProjectID, t, req); err != nil {
		return err
	}

	r.applyTracking(ctx, c, m, req, b.links)

	// Claimed BEFORE the send. The other order left a window in which
	// the email existed and the message was still pending, and a second
	// runner, a crash or a pause and resume in it sent the recipient a
	// second copy.
	claimed, err := r.Store.Campaign.QueueMessage(ctx, m.ID, req.ID, sub.Email)
	if err != nil || !claimed {
		return err
	}

	m.EmailID = req.ID

	// What happened must be recorded even while ctx is being cancelled
	// for shutdown.
	fctx := context.WithoutCancel(ctx)
	sctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()

	e, _, err := r.EmailService.Send(sctx, c.ProjectID, c.CreatedBy, "", req)
	if err != nil {
		// Cut off, so the email may or may not have been written. The
		// claim stands and RecoverUnsent decides by looking for the row.
		if sctx.Err() != nil {
			r.Log.Warn("campaign: a send was cut off, its message stays claimed",
				"campaign_id", c.ID, "message_id", m.ID, "err", err)

			return nil
		}

		if _, held := errors.AsType[*quota.Error](err); held {
			if rerr := r.Store.Campaign.ReleaseMessage(fctx, c.ProjectID, m.ID, req.ID); rerr != nil {
				r.Log.Error("campaign: release message", "message_id", m.ID, "err", rerr)
			}
		}

		return err
	}

	if e.Status == emailmodel.StatusSuppressed {
		// The email row exists, so nothing would come back for this one:
		// a write that failed is settled as a refusal instead.
		if err := r.Store.Campaign.SettleMessage(fctx, m.ID, req.ID, cmodel.MsgSkipped, "recipient suppressed"); err != nil {
			return email.NewRequestError("recipient suppressed")
		}

		return nil
	}

	// A cancel skips what is pending, and this message was claimed. Its
	// email is withdrawn to match, which settles the message. When a
	// worker took it first it is going out, and the worker's outcome
	// lands on the message.
	status, err := r.Store.Campaign.Status(fctx, c.ProjectID, c.ID)
	if err != nil {
		r.Log.Error("campaign: read status", "campaign_id", c.ID, "err", err)

		return nil
	}

	if status == cmodel.StatusCancelled {
		if _, cerr := r.EmailService.Cancel(fctx, c.ProjectID, e.ID); cerr != nil {
			r.Log.Info("campaign: email of a cancelled campaign already claimed",
				"campaign_id", c.ID, "email_id", e.ID, "reason", cerr.Error())
		}
	}

	return nil
}

// templateResolver is the store half of rendering a template ref.
type templateResolver func(ctx context.Context, projID string, ref *email.TemplateRef) (*email.ResolvedTemplate, error)

// batchMemo is what one batch reads once and reuses for every message
// in it: the resolved template per template and language, and the
// tracked link hashes already stored. Per batch, so an edit to the
// template reaches the next batch.
type batchMemo struct {
	resolve   templateResolver
	templates map[string]*email.ResolvedTemplate
	links     map[string]bool
}

// resolveTemplate is resolve, remembered by template and language.
func (b *batchMemo) resolveTemplate(ctx context.Context, projID string, ref *email.TemplateRef) (*email.ResolvedTemplate, error) {
	key := ref.ID + "|" + ref.Language
	if rt, ok := b.templates[key]; ok {
		return rt, nil
	}

	rt, err := b.resolve(ctx, projID, ref)
	if err != nil {
		return nil, err
	}

	if b.templates == nil {
		b.templates = map[string]*email.ResolvedTemplate{}
	}

	b.templates[key] = rt

	return rt, nil
}

// resolveVariant answers which template and subject override a
// variant carries. An empty or unknown name is the campaign's own
// template with no override.
func resolveVariant(c *cmodel.Campaign, variant string) (templateID, subject string) {
	templateID = c.TemplateID
	if !c.ABTestEnabled || variant == "" {
		return templateID, ""
	}

	for _, v := range c.ABVariants {
		if v.Name == variant {
			if v.TemplateID != "" {
				templateID = v.TemplateID
			}

			return templateID, v.Subject
		}
	}

	return templateID, ""
}

// renderForSubscriber renders the campaign content for one subscriber:
// variant template and subject overrides, subscriber language
// fallback, and data merged as campaign data < custom fields <
// email + name.
//
// ONE function for the runner and the preview endpoint, so what the
// console shows is what the runner sends. sub is nil for a preview
// with nobody picked, which renders the campaign's own data and
// nothing else - the template's sample data is deliberately not
// consulted, because a send never reads it and a preview that filled
// the blanks from it looked right until the mail went out.
//
// resolve is the store half. The runner passes a batch's memo of it, the
// preview the service's own, and both render the same way after it.
func renderForSubscriber(ctx context.Context, resolve templateResolver, c *cmodel.Campaign,
	variant string, sub *submodel.Subscriber) (*render.Output, *tmodel.Template, error) {
	templateID, variantSubject := resolveVariant(c, variant)

	data := map[string]any{}
	maps.Copy(data, c.TemplateData)
	language := c.Language
	if sub != nil {
		maps.Copy(data, sub.CustomFields)
		data["email"] = sub.Email
		data["name"] = sub.Name
		language = cmp.Or(sub.Language, c.Language)
	}

	// RenderTemplate injects these for the body. It is applied to the
	// local map as well because the A/B variant subject below is
	// rendered HERE, against this map, and would otherwise fail on a
	// reserved name the body accepts.
	data = tracking.WithSystemVars(data)

	rt, err := resolve(ctx, c.ProjectID, &email.TemplateRef{ID: templateID, Language: language})
	if err != nil {
		return nil, nil, err
	}

	out, err := rt.Render(data, true)
	if err != nil {
		return nil, nil, err
	}

	t := rt.Template

	if variantSubject != "" {
		rd := &render.Renderer{MissingKeyBehavior: render.MissingKeyZero}
		if vout, verr := rd.Render(&render.Input{Subject: variantSubject}, data); verr == nil {
			out.Subject = vout.Subject
		} else {
			out.Subject = variantSubject
		}
	}

	if out.Subject == "" {
		out.Subject = c.Subject
	}

	return out, t, nil
}

// applyTracking substitutes the system-link sentinels, rewrites links
// for click tracking, injects the open pixel, and stamps the
// List-Unsubscribe headers. No-op when tracking is disabled (the
// sentinels are stripped so no broken links ship).
//
// seen holds the link hashes this batch already stored, so a link every
// recipient carries is written once per batch rather than per message.
func (r *Runner) applyTracking(ctx context.Context, c *cmodel.Campaign, m *cmodel.Message, req *email.SendRequest, seen map[string]bool) {
	if !r.Tracking.Enabled() {
		req.Subject = tracking.SubstituteSystemLinks(req.Subject, tracking.Links{})
		req.HTML = tracking.SubstituteSystemLinks(req.HTML, tracking.Links{})
		req.Text = tracking.SubstituteSystemLinks(req.Text, tracking.Links{})

		return
	}

	// A campaign that turned its unsubscribe off gets an empty link, so
	// the sentinel is stripped rather than left as a dead href, and
	// neither List-Unsubscribe header is written below.
	system := tracking.Links{WebView: r.Tracking.WebViewURL(req.ID)}
	if !c.UnsubscribeDisabled {
		system.Unsubscribe = r.Tracking.UnsubscribeURL(m.ID)
	}

	req.Subject = tracking.SubstituteSystemLinks(req.Subject, system)
	req.HTML = tracking.SubstituteSystemLinks(req.HTML, system)
	req.Text = tracking.SubstituteSystemLinks(req.Text, system)

	// Keyed on the EMAIL id, like every other tracked send.
	// Link tallies stay grouped by campaign.
	html, links := r.Tracking.ProcessHTML(req.HTML, tracking.TrackOpts{
		EmailID: req.ID, LinkScope: c.ID, Opens: true, Clicks: true,
	})
	req.HTML = html
	req.Tracked = true
	for _, l := range links {
		if seen[l.Hash] {
			continue
		}

		seen[l.Hash] = true
		if err := r.Store.Campaign.UpsertTrackedLink(ctx, &cmodel.TrackedLink{
			ProjectID: c.ProjectID, CampaignID: c.ID, OriginalURL: l.URL, Hash: l.Hash,
		}); err != nil {
			r.Log.Error("campaign: upsert tracked link", "campaign_id", c.ID, "err", err)
		}
	}

	if c.UnsubscribeDisabled {
		return
	}

	req.ListUnsubscribeURL = system.Unsubscribe
	req.ListUnsubscribePost = true
}

// complete finalizes the campaign and emits campaign.completed with
// the message stats.
func (r *Runner) complete(ctx context.Context, c *cmodel.Campaign) {
	now := time.Now().UTC()

	// From SENDING only. A cancel skips the unsent remainder, which
	// makes CountPending answer zero and brings us straight here - so
	// unguarded this reported a cancelled campaign as sent, completed_at
	// and campaign.completed webhook included.
	moved, err := r.Store.Campaign.SetRunState(ctx, c.ID, cmodel.StatusSent, nil, &now, nil, cmodel.StatusSending)
	if err != nil {
		r.Log.Error("campaign: complete", "campaign_id", c.ID, "err", err)

		return
	}

	// Not ours to finish. Emitting the event anyway would tell every
	// webhook consumer the campaign completed after the operator
	// stopped it.
	if !moved {
		r.Log.Info("campaign: not completed, no longer sending", "campaign_id", c.ID)

		return
	}

	totals, _, err := r.Store.Campaign.MessageStats(ctx, c.ID)
	if err != nil {
		totals = map[string]int{}
	}

	r.Log.Info("campaign: completed", "campaign_id", c.ID, "stats", totals)

	// Usually a no-op: the last batch is still queued and the worker
	// finishes once it settles. Asked here for when it settled first.
	if err := Finish(ctx, r.Store, r.Emit, r.raiser(), c.ProjectID, c.ID); err != nil {
		r.Log.Error("campaign: finish", "campaign_id", c.ID, "err", err)
	}
}

// errListGone is a campaign whose list was deleted before it ran.
var errListGone = errors.New("subscriber list not found")

// abandon cancels a campaign whose list no longer exists. Nothing was
// fanned out, so there is nobody to send to and nothing to retry.
func (r *Runner) abandon(ctx context.Context, c *cmodel.Campaign) {
	moved, err := r.Store.Campaign.SetRunState(ctx, c.ID, cmodel.StatusCancelled, nil, nil, nil, cmodel.StatusSending)
	if err != nil {
		r.Log.Error("campaign: cancel, list is gone", "campaign_id", c.ID, "err", err)

		return
	}

	if !moved {
		return
	}

	r.Log.Warn("campaign: cancelled, its subscriber list was deleted", "campaign_id", c.ID, "list_id", c.ListID)
}

// raiseHeld reports a campaign the plan limit is holding back, once an
// hour while it lasts.
func (r *Runner) raiseHeld(ctx context.Context, c *cmodel.Campaign) {
	r.raiser().Raise(ctx, &nmodel.Notification{
		ProjectID: c.ProjectID,
		Type:      nmodel.TypeCampaignHeld,
		Severity:  nmodel.SeverityWarning,
		Title:     fmt.Sprintf("Campaign %q is held by the plan limit", c.Name),
		Body:      "Sending resumes on its own once the plan's sending window allows it.",
		Link:      "/campaigns/" + c.ID,
		DedupeKey: "campaign_held:" + c.ID + ":" + time.Now().UTC().Format("2006-01-02T15"),
	})
}

// raiser returns the notification raiser, or nil when none is wired.
func (r *Runner) raiser() *notify.Raiser {
	if r.Notify == nil {
		return nil
	}

	return r.Notify()
}

// assignVariants shuffles the audience and slices it by the variant
// split percentages, remainder to the last variant (old platform
// semantics).
func assignVariants(c *cmodel.Campaign, msgs []*cmodel.Message) {
	if !c.ABTestEnabled || len(c.ABVariants) == 0 || len(msgs) == 0 {
		return
	}

	rand.Shuffle(len(msgs), func(i, j int) { msgs[i], msgs[j] = msgs[j], msgs[i] })
	idx := 0
	for _, v := range c.ABVariants {
		count := len(msgs) * v.SplitPercentage / 100
		if count == 0 {
			count = 1
		}

		end := min(idx+count, len(msgs))
		for i := idx; i < end; i++ {
			msgs[i].Variant = v.Name
		}

		idx = end
	}

	last := c.ABVariants[len(c.ABVariants)-1].Name
	for i := idx; i < len(msgs); i++ {
		msgs[i].Variant = last
	}
}

// localDeliverAt maps the campaign's scheduled wall clock, as written
// with whatever offset it carried, to the same wall clock in the
// subscriber's timezone. Subscribers without a usable timezone keep the
// plain instant, and a time already past is delivered at once by the
// next batch.
func localDeliverAt(c *cmodel.Campaign, sub *submodel.Subscriber) *time.Time {
	ref := c.ScheduledAt
	if ref == nil {
		ref = c.StartedAt
	}

	if ref == nil {
		return nil
	}

	if sub.Timezone == "" {
		return ref
	}

	loc, err := time.LoadLocation(sub.Timezone)
	if err != nil {
		return ref
	}

	wall := ref.UTC()
	if c.ScheduledAt != nil && c.ScheduledOffset != nil {
		wall = ref.In(time.FixedZone("", *c.ScheduledOffset))
	}

	y, mo, d := wall.Date()
	h, mi, _ := wall.Clock()

	return new(time.Date(y, mo, d, h, mi, 0, 0, loc).UTC())
}

func eventPayload(c *cmodel.Campaign, counts map[string]int) map[string]any {
	return map[string]any{
		"id":         c.ID,
		"project_id": c.ProjectID,
		"name":       c.Name,
		"from_email": c.FromEmail,
		"list_id":    c.ListID,
		"counts":     counts,
	}
}
