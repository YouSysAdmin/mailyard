// The shape a campaign form holds, and the one way it becomes a request.
//
// Creating and editing a campaign are the same eleven fields, and an
// edit KEEPS whatever the body leaves out. So a field somebody emptied is
// sent empty, never dropped, or the old value stays and the save still
// reports success. `toPayload` is the only place a draft becomes a
// request.
import type { CampaignPayload } from '../../api/campaigns'
import type { Campaign, CampaignVariant } from '../../api/types'
import {
  type HeaderRow,
  headerRowsProblem,
  headersToRows,
  rowsToHeaders,
} from '../../composables/headerRows'

/** What the form holds. Strings throughout - it is bound to inputs. */
export interface CampaignDraft {
  name: string
  subject: string
  from_email: string
  from_name: string
  reply_to: string
  template_id: string
  language: string
  list_id: string
  send_rate: number
  /** The pool's slug, which is what the endpoint takes. */
  smtp_group: string
  send_at_local_time: boolean
  /** Raw JSON, parsed at submit so a half-typed object is not an error. */
  template_data: string
  /** Custom headers as rows, the editor's shape. */
  headers: HeaderRow[]
  ab_test_enabled: boolean
  unsubscribe_disabled: boolean
  disable_signing: boolean
}

/** An empty draft, for the create dialog. */
export function blankDraft(): CampaignDraft {
  return {
    name: '',
    subject: '',
    from_email: '',
    from_name: '',
    reply_to: '',
    template_id: '',
    language: '',
    list_id: '',
    send_rate: 0,
    smtp_group: '',
    send_at_local_time: false,
    template_data: '',
    headers: [],
    ab_test_enabled: false,
    unsubscribe_disabled: false,
    disable_signing: false,
  }
}

/** A stored campaign as a draft. */
export function fromCampaign(c: Campaign): CampaignDraft {
  return {
    name: c.name,
    subject: c.subject ?? '',
    from_email: c.from_email,
    from_name: c.from_name ?? '',
    reply_to: c.reply_to ?? '',
    template_id: c.template_id,
    language: c.language ?? '',
    list_id: c.list_id,
    send_rate: c.send_rate,
    smtp_group: c.smtp_group ?? '',
    send_at_local_time: c.send_at_local_time,
    template_data: Object.keys(c.template_data ?? {}).length
      ? JSON.stringify(c.template_data, null, 2)
      : '',
    headers: headersToRows(c.headers),
    ab_test_enabled: c.ab_test_enabled,
    unsubscribe_disabled: c.unsubscribe_disabled,
    disable_signing: c.disable_signing ?? false,
  }
}

/**
 * The request body, for create and for update alike.
 *
 * Throws a SyntaxError on unparseable template data, which both callers
 * catch and report as such - the server would only say "invalid body".
 */
export function toPayload(d: CampaignDraft, variants: CampaignVariant[]): CampaignPayload {
  return {
    name: d.name.trim(),
    subject: d.subject.trim(),
    from_email: d.from_email.trim(),
    from_name: d.from_name.trim(),
    reply_to: d.reply_to.trim(),
    template_id: d.template_id,
    language: d.language.trim(),
    template_data: d.template_data.trim() ? JSON.parse(d.template_data) : {},
    // An empty object CLEARS headers the campaign had, which is what
    // removing every row means.
    headers: rowsToHeaders(d.headers) ?? {},
    list_id: d.list_id,
    send_rate: d.send_rate,
    smtp_group: d.smtp_group,
    send_at_local_time: d.send_at_local_time,
    ab_test_enabled: d.ab_test_enabled,
    unsubscribe_disabled: d.unsubscribe_disabled,
    disable_signing: d.disable_signing,
    // Sent only when the split is on. Sending an empty list with it off
    // would ask the server to store variants nothing will ever read.
    ab_variants: d.ab_test_enabled
      ? variants.map((v) => ({
          name: v.name,
          subject: v.subject || undefined,
          template_id: v.template_id || undefined,
          split_percentage: Number(v.split_percentage),
        }))
      : undefined,
  }
}

/**
 * Whether the draft can be sent.
 *
 * A split that does not total 100 leaves part of the list addressed by
 * nothing, which the server refuses - so the button says so rather than
 * the toast.
 */
export function draftIsReady(d: CampaignDraft, variants: CampaignVariant[]): boolean {
  if (!d.name.trim() || !d.from_email.trim() || !d.template_id || !d.list_id) return false
  // The editor says what is wrong under itself.
  if (headerRowsProblem(d.headers)) return false
  if (!d.ab_test_enabled) return true

  const total = variants.reduce((sum, v) => sum + (Number(v.split_percentage) || 0), 0)

  return variants.length >= 2 && total === 100
}
