// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package data serves project data export and erasure.
//
// Everything here composes the existing domain stores rather than
// touching tables directly, so an export can never drift from what
// the rest of the API considers a template or a subscriber, and a
// deletion goes through the same scoped queries as anything else.
//
// Scope, stated plainly because it governs every handler below:
// these endpoints operate on one project, resolved from the request
// like every other tenant route. There is no cross-project export
// and no platform-wide erase.
package data

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/env"
	"github.com/yousysadmin/mailyard/internal/core/exportgate"
	"github.com/yousysadmin/mailyard/internal/core/response"
	"github.com/yousysadmin/mailyard/internal/core/validation"
	"github.com/yousysadmin/mailyard/internal/domain"
	"github.com/yousysadmin/mailyard/pkg"
)

// Handler owns /api/v1/data/*.
type Handler struct {
	Runtime *env.Runtime
}

// dropBlobs deletes offloaded attachment objects before the rows that
// name them, which is the only order that works: the storage key lives
// in the row's attachments_json and nowhere else, so deleting the row
// first strands the object permanently - no later sweep can find it,
// because nothing is left to find it from.
//
// A failure here fails the whole request rather than carrying on to the
// delete. Reporting an erasure that did not erase is the one outcome
// worse than refusing it, and retrying is safe: the rows are still
// there, so the keys can still be found.
//
// A nil Blob means attachments are inline, so there is nothing to drop
// and the rows carry the bytes away themselves.
func (h *Handler) dropBlobs(ctx context.Context, keys []string) error {
	if h.Runtime.Blob == nil || len(keys) == 0 {
		return nil
	}

	for _, k := range keys {
		if err := h.Runtime.Blob.Delete(ctx, k); err != nil {
			return fmt.Errorf("erase attachment %s: %w", k, err)
		}
	}

	return nil
}

// Export is the portable snapshot of one project.
//
// Secrets are deliberately absent. SMTP passwords, API key hashes,
// and TOTP seeds carry `json:"-"` on their models and do not appear
// here, so an export is safe to hand to the data subject who asked
// for it. That also means an import cannot restore credentials -
// see the note on Import.
type Export struct {
	MailyardVersion string    `json:"mailyard_version"`
	ExportedAt      time.Time `json:"exported_at"`
	Project         any       `json:"project"`

	Templates        []any `json:"templates"`
	Stylesheets      []any `json:"stylesheets"`
	Languages        []any `json:"languages"`
	Contacts         []any `json:"contacts"`
	Subscribers      []any `json:"subscribers"`
	SubscriberLists  []any `json:"subscriber_lists"`
	Suppressions     []any `json:"suppressions"`
	UnsubscribeLists []any `json:"unsubscribe_lists"`
	Webhooks         []any `json:"webhooks"`
	SMTPServers      []any `json:"smtp_servers"`
	Domains          []any `json:"domains"`
	Senders          []any `json:"senders"`

	// Truncated names the sections that hit exportRowCap, empty when
	// nothing did. An export that ended early without saying so is the
	// one that would matter to somebody.
	Truncated []string `json:"truncated"`
}

// exportDeadline bounds the reading and the writing of one export
// together. It sits at the server's write timeout, which cuts the
// answer at about the same moment.
const exportDeadline = 2 * time.Minute

// ExportData streams a project snapshot.
//
// The size of a project's data is the tenant's choice, so the document
// is never held whole: rows are read as the connection takes them, and
// only a few exports run at a time - see sections and exportgate.
func (h *Handler) ExportData(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)

	release, err := h.Runtime.Exports.Enter(rc.Project.ID)
	if err != nil {
		return exportgate.Refuse(c, err)
	}

	// Not c.Context(): the body is read after this handler returned,
	// which is when the request's own context ends.
	ctx, cancel := context.WithTimeout(context.Background(), exportDeadline)
	head := &Export{
		MailyardVersion: pkg.Version,
		ExportedAt:      time.Now().UTC(),
		Project:         rc.Project,
	}

	body, err := openReader(document(ctx, head, sections(h.Runtime.Store, rc.Project.ID)), func() {
		cancel()
		release()
	})
	if err != nil {
		return response.Internal(c, err)
	}

	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSONCharsetUTF8)
	c.Set(fiber.HeaderContentDisposition,
		fmt.Sprintf(`attachment; filename="mailyard-export-%s.json"`, time.Now().UTC().Format("20060102")))

	return c.SendStream(body)
}

// exportPageSize bounds one page while walking a paged store.
const exportPageSize = 500

// exportRowCap bounds each section that is read by row or by page: what
// one request may ask of the database. Hitting it is reported in
// Truncated, never passed over. A section of exactly this many rows may
// be reported too, which is the safe direction: a file wrongly said to
// be complete is the failure worth avoiding.
const exportRowCap = 50000

// DeleteContacts erases contact records, the suppressions for that
// address, and the address on the campaign messages sent to it.
//
// Note what this does not do: it leaves the email log alone. Removing
// the record that a message was sent is a separate decision with
// separate consequences (billing, deliverability disputes), so it lives behind DeleteEmailLogs.
func (h *Handler) DeleteContacts(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[deleteContactsInput](c)
	if !ok {
		return resp
	}

	ctx := c.Context()
	projID := rc.Project.ID

	if in.Email == "" {
		if !in.ConfirmAll {
			return response.BadRequest(c,
				"pass an email to erase one contact, or confirm_all: true to erase every contact in this project")
		}

		n, err := h.Runtime.Store.Contact.PurgeAll(ctx, projID)
		if err != nil {
			return response.Internal(c, err)
		}

		if _, err := h.Runtime.Store.Campaign.ForgetAllRecipients(ctx, projID); err != nil {
			return response.Internal(c, err)
		}

		return response.Success(c, ErasureResponse{
			Deleted: n,
			Message: fmt.Sprintf("Deleted %d contacts in this project.", n),
		})
	}

	email := strings.ToLower(in.Email)
	deleted, err := h.Runtime.Store.Contact.PurgeForEmail(ctx, projID, email)
	if err != nil {
		return response.Internal(c, err)
	}

	// Suppressions are keyed by address and are personal data too.
	// Every scope of them: Delete lifts the global block alone, which
	// would leave this person's list opt-outs behind as a record of
	// somebody we were asked to forget.
	if _, err := h.Runtime.Store.Suppression.PurgeForAddress(ctx, projID, email); err != nil {
		return response.Internal(c, err)
	}

	// The address each campaign message went to, kept so that an old
	// unsubscribe link finds its person.
	if _, err := h.Runtime.Store.Campaign.ForgetRecipient(ctx, projID, email); err != nil {
		return response.Internal(c, err)
	}

	return response.Success(c, ErasureResponse{
		Deleted: deleted,
		Message: fmt.Sprintf("Erased %s from contacts, the suppression list and campaign messages.", email),
	})
}

// DeleteEmailLogs erases delivery records.
//
// In-flight rows (queued, scheduled, processing) are never touched -
// deleting one would strand work the queue is about to claim. The
// same rule the retention sweep follows.
func (h *Handler) DeleteEmailLogs(c fiber.Ctx) error {
	rc := domain.GetRequestContext(c)
	in, resp, ok := validation.Bind[deleteLogsInput](c)
	if !ok {
		return resp
	}

	ctx := c.Context()
	projID := rc.Project.ID

	if in.Email != "" {
		addr := strings.ToLower(in.Email)
		keys, err := h.Runtime.Store.Email.StorageKeysForAddress(ctx, projID, addr)
		if err != nil {
			return response.Internal(c, err)
		}

		if err := h.dropBlobs(ctx, keys); err != nil {
			return response.Internal(c, err)
		}

		n, err := h.Runtime.Store.Email.PurgeForAddress(ctx, projID, addr)
		if err != nil {
			return response.Internal(c, err)
		}

		if _, err := h.Runtime.Store.Campaign.ForgetRecipient(ctx, projID, addr); err != nil {
			return response.Internal(c, err)
		}

		return response.Success(c, ErasureResponse{
			Deleted: n,
			Message: fmt.Sprintf("Deleted %d email records involving %s.", n, in.Email),
		})
	}

	if in.OlderThanDays == 0 && !in.ConfirmAll {
		return response.BadRequest(c,
			"pass older_than_days, an email, or confirm_all: true to delete every email record in this project")
	}

	cutoff := time.Now().UTC()
	if in.OlderThanDays > 0 {
		cutoff = cutoff.AddDate(0, 0, -in.OlderThanDays)
	}

	keys, err := h.Runtime.Store.Email.StorageKeysForProjectOlderThan(ctx, projID, cutoff)
	if err != nil {
		return response.Internal(c, err)
	}

	if err := h.dropBlobs(ctx, keys); err != nil {
		return response.Internal(c, err)
	}

	n, err := h.Runtime.Store.Email.PurgeProjectOlderThan(ctx, projID, cutoff)
	if err != nil {
		return response.Internal(c, err)
	}

	msg := fmt.Sprintf("Deleted %d email records older than %d days.", n, in.OlderThanDays)
	if in.OlderThanDays == 0 {
		msg = fmt.Sprintf("Deleted %d email records.", n)
	}

	return response.Success(c, ErasureResponse{Deleted: n, Message: msg})
}
