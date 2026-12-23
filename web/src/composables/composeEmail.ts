// Opening the send page with something already filled in.
//
// The draft travels in the history entry and never in the address. A
// reply quotes the message it answers, and an address is what a reload
// sends to the server for its access log, what the browser keeps in its
// history, and what is refused outright past a few kilobytes. The entry
// still survives a reload and Back.
import type { Router } from 'vue-router'

export interface ComposeDraft {
  to?: string
  from?: string
  subject?: string
  /** The Message-ID being answered. */
  inReplyTo?: string
  /** The original, already quoted. */
  quote?: string
}

const FIELDS = ['to', 'from', 'subject', 'inReplyTo', 'quote'] as const

/** Open the send page on a draft. */
export function composeEmail(router: Router, draft: ComposeDraft) {
  // Field by field, because the entry takes plain values only.
  const state = Object.fromEntries(FIELDS.map((f) => [f, draft[f] ?? '']))

  return router.push({ name: 'email-send', state: { draft: state } })
}

/** The draft this page was opened on, empty when there is none. */
export function composeDraft(): ComposeDraft {
  const draft: unknown = window.history.state?.draft
  if (typeof draft !== 'object' || draft === null) return {}

  const given = draft as Record<string, unknown>

  return Object.fromEntries(
    FIELDS.filter((f) => typeof given[f] === 'string' && given[f] !== '').map((f) => [f, given[f]]),
  )
}
