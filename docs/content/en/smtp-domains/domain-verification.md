---
title: "Domain Verification"
description: "Claim a domain, sign outbound mail with DKIM, and publish SPF and DMARC"
weight: 30
---

A domain has to be claimed before the platform will **send** mail as it, route inbound mail for it, or sign it with
DKIM. Claiming proves ownership with one TXT record. Three further records are optional and govern how receivers treat
your mail - and for a domain sending at volume they stop being optional, see
[Bulk Sender Requirements](/docs/getting-started/bulk-sender-requirements).

{{< callout type="info" title="Verification gates sending" >}}
Every outbound surface refuses a `From` on a domain this project has not verified — the API, templates, batches,
campaigns and the SMTP relay alike — and the check runs again at delivery, so unverifying a domain stops messages that
are already queued.

It is a per-project claim, not a global one. A domain another project verified is refused here exactly as an unknown
one is, with the same message.

Until a claim verifies it holds nothing: several projects may claim the same name, and the first to pass the TXT check
owns it. Verifying removes the other projects' unverified claims of that name and of every name below it. A name another
project already verified can be claimed too, and is refused at **verify** unless the domain has changed hands, see
[When a domain changes hands](#when-a-domain-changes-hands). A trailing dot is dropped - `example.com.` is the same claim as `example.com`.

A claim covers **subdomains**. Verifying `example.com` is enough to send as
`news@mail.example.com` and to receive mail addressed there. Matching is by whole labels, so `evilexample.com` is not
covered. The most specific claim wins: if another project separately verified
`mail.example.com`, that name is theirs.
{{< /callout >}}

## Register a Domain

```
POST /api/v1/domains
```

```bash
curl -X POST http://localhost:3000/api/v1/domains \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer myk_..." \
  -d '{"domain": "yourdomain.com"}'
```

Response:

The body carries the domain row and every DNS record it needs, each with whether we can currently see it.

```json
{
    "domain": {
        "id": "0f8e...",
        "domain": "yourdomain.com",
        "verification_token": "abc123def456",
        "verified": false,
        "spf_verified": false,
        "dkim_verified": false,
        "dmarc_verified": false
    },
    "dns_records": [
        {
            "kind": "ownership",
            "type": "TXT",
            "host": "yourdomain.com",
            "value": "mailyard-verification=abc123def456",
            "required": true,
            "verified": false
        },
        {
            "kind": "spf",
            "type": "TXT",
            "host": "yourdomain.com",
            "required": false,
            "verified": false
        },
        {
            "kind": "dkim",
            "type": "TXT",
            "host": "mailyard._domainkey.yourdomain.com",
            "required": false,
            "verified": false
        },
        {
            "kind": "dmarc",
            "type": "TXT",
            "host": "_dmarc.yourdomain.com",
            "required": false,
            "verified": false
        }
    ]
}
```

`verified` on the domain means ownership alone. The three `*_verified` flags are independent: a domain can be provably
yours while publishing no SPF record at all, and sending does not wait on them.

## 1. Ownership (required)

| Type | Host             | Value                                        |
|------|------------------|----------------------------------------------|
| TXT  | `yourdomain.com` | `mailyard-verification=<verification_token>` |

Nothing else works until this resolves. Inbound routing and DKIM signing both key off it.

{{< callout type="warning" title="Keep the ownership record published" >}}
It is not a one-time code. Once the record is gone, the next **Verify** un-verifies the domain, and another project that
publishes its own record for the domain takes it over, as described below.
{{< /callout >}}

## 2. DKIM (strongly recommended)

The signing key is generated for you the moment ownership verifies. There is nothing to upload, and the private half
never leaves the database, where it is encrypted with `database.crypto.encryption_key`. Re-read the domain after
verifying and the `dkim` record will have its value filled in:

| Type | Host                                 | Value                            |
|------|--------------------------------------|----------------------------------|
| TXT  | `mailyard._domainkey.yourdomain.com` | `v=DKIM1; k=rsa; p=<public key>` |

Outbound mail is signed as soon as ownership is verified, before you publish this. That ordering is deliberate: until
the record exists a receiver simply ignores the signature, so there is no window in which signing hurts, and no reason
to make you wait for DNS to propagate before mail starts going out correctly.

Signing is per domain and per project. A message is signed only when its From domain is verified **to the project that
sent it**, so one tenant cannot sign as another tenant's domain by naming it in `From`.

Keys are RSA-2048. Ed25519 (RFC 8463) is shorter and faster but receiver support is still patchy enough that signing
with one alone means some receivers see no valid signature at all, which is worse than not signing.

### Rotating the key

```
POST /api/v1/domains/:id/dkim/rotate
```

Mints a new keypair under the other selector (`mailyard2` when the current one is `mailyard`, and back again next
time) and returns the domain with a `dkim_next` record to publish. Nothing changes on the wire yet: mail keeps being
signed with the current key, and the current record must stay published.

Publish the new record beside the old one, then verify the domain. On the first pass where the new record is seen,
signing switches to the new key and the `dkim_next` record disappears from the list. The old record can be removed a
few days later, once mail signed with the old key has been delivered - a receiver checks the signature when the message
arrives, not later.

`DELETE /api/v1/domains/:id/dkim/rotate` discards a pending key that was never published. Calling rotate again while
one is pending replaces it. In the console both live in the DNS records dialog of a verified domain.

## 3. SPF (recommended)

| Type | Host             | Value                                       |
|------|------------------|---------------------------------------------|
| TXT  | `yourdomain.com` | `v=spf1 include:<sending.spf_include> ~all` |

The value depends on which hosts actually send your mail. When the operator has set
`sending.spf_include`, the console fills the record in for you. Without it the SPF row still reports whether a record
was found, but suggests no value — there is no correct one to suggest, and a placeholder is something somebody publishes
verbatim.

`sending.spf_include` is an installation-wide setting with no per-domain equivalent, so the console never asks a project
to change it. If the row has no value and you need one, it comes from whichever SMTP provider delivers your mail, or
from your administrator when the project sends through the platform's own servers.

Only the record's **presence** is checked. Whether a given message passes SPF depends on the IP it was sent from, which
is not known until the message is on the wire, so a check here claiming more than presence would be lying.

{{< callout type="tip" title="SPF alone is not enough" >}}
SPF breaks on forwarding. A mailing list that re-sends your message replaces the envelope sender, and SPF then evaluates
the list's domain rather than yours. DKIM survives that, which is why it is the one worth publishing first.

{{< /callout >}}

## 4. DMARC (recommended)

| Type | Host                    | Value                                               |
|------|-------------------------|-----------------------------------------------------|
| TXT  | `_dmarc.yourdomain.com` | `v=DMARC1; p=none; rua=mailto:dmarc@yourdomain.com` |

Start at `p=none`, read the aggregate reports for a few weeks, and tighten to
`quarantine` and then `reject` once everything that legitimately sends as your domain is passing.

## Verify

```
POST /api/v1/domains/:id/verify
```

Runs all four checks live and stores the outcome. Safe to call repeatedly: a record that disappears un-verifies again on
the next run. No answer is not a missing record: when DNS cannot be reached for the ownership record the request answers
`503` and changes nothing, and any other record keeps the result of the last run. On the first pass where ownership succeeds, the DKIM keypair is generated.

```json
{
    "domain": {
        "domain": "yourdomain.com",
        "verified": true,
        "spf_verified": true,
        "dkim_verified": false,
        "dmarc_verified": false,
        "checked_at": "2026-08-06T12:00:00Z"
    },
    "dns_records": [
        "..."
    ]
}
```

DNS changes take time to propagate. If a record you just published is not found, wait and run it again.

### When a domain changes hands

A domain can move to somebody who has a project of their own here, while the former project still holds it verified. The
new owner claims the name, publishes the ownership record of that claim, removes the one the former project published,
and runs verify. The domain is taken over when both hold:

- the claim's own ownership record is published, and
- DNS answers that the ownership record is gone for every verified domain another project holds at the name, above it or
  below it.

Otherwise verify answers `409`, and `503` when DNS does not answer. Either way nothing changes, so a claim that proves
nothing takes nothing from anybody.

The former project loses the name and every name below it that it had verified. They stay in its list as unverified
claims, its mail from them is refused, queued mail included, and their shares and signing keys are deleted. Inbound mail
goes to the new project, within about 30 seconds on every node.

It is told about it: a `domain.lost` entry per domain in its audit log, an error among its notifications, and a mail to
its owners and its alert address. None of them names the project that took the domain over.

Proving `mail.example.com` takes that name only. A project that holds `example.com` keeps it, without the proved name.

Nothing checks a verified domain again on its own. Until somebody runs verify, a project keeps a domain whose record is
gone.

## Inbound authentication

The MX listener authenticates every message it receives, independently of everything above. Those records are about mail
you **send**. This is about mail you **receive**.

Each stored message carries the verdict:

```json
"auth": {
    "spf": "pass",
    "dkim": "pass",
    "dmarc": "pass",
    "dmarc_policy": "reject",
    "aligned": true,
    "client_ip": "203.0.113.9"
}
```

`aligned` is the field that matters. A valid DKIM signature only means *somebody* signed the message. The question DMARC
answers is whether the domain in the `From` header, the one a person actually reads, is the domain that vouched for it.
A message can have `dkim: "pass"` and `aligned: false`, and that combination is exactly what a spoofing attempt looks
like.

The verdict is also written into the message as an RFC 8601
`Authentication-Results` header. Any such header supplied by the sender is replaced, since only the receiver can produce
a real one. A domain in it that is not a host name is left out, and the result stands without it.

A message is never `aligned` when `From`, `To`, `Cc`, `Reply-To`, `Subject`, `Date`, `Message-ID`, `MIME-Version`,
`Content-Type` or `Content-Transfer-Encoding` is repeated, or written with a space before the colon. A signature covers
one instance of a header, and the one shown could be another. Mail this platform signs names each signed header twice, so
adding a second one breaks the signature for every receiver.

Messages are stored regardless of the verdict. To also refuse mail that the sender's own domain says should be refused:

```yaml
inbound:
    reject_on_dmarc_fail: true
```

That refuses a message at SMTP time only when the From domain published
`p=reject` **and** nothing it vouches for passed. A message whose From header keeps a domain out of that lookup is refused
as well: a header that cannot be read, a domain that is no DNS name, or more than five domains. DNS not answering is not
such a case, and the message is accepted unless another domain in the header publishes `p=reject`. Off by default, because silently dropping mail is the most damaging
thing a receiver can do and forwarded mail fails SPF as a matter of routine. Turn it on after looking at what your real
traffic scores.

## Sharing a Domain With Another Project

A domain belongs to one project: the one that verified it publishes its records, holds its DKIM key and receives its
inbound mail. When two projects send from the same domain - an application and a companion one built by another team,
say - the owner shares it instead of the other project verifying it a second time.

```bash
curl -X POST http://localhost:3000/api/v1/domains/{id}/grants \
  -H "X-Mailyard-Project-Id: <owner project>" \
  -H "Content-Type: application/json" \
  -d '{ "project_slug": "auth-app" }'
```

In the console it is the **Share** action on a verified domain. The other project is named by its slug.

A share is an **offer until the other project accepts it**. The grant is `pending` from the moment the owner names
the slug, covers no sending, and shows the owner only the slug it typed. The other project sees the offer under
**Shared with this project** with **Accept** and **Decline**, or answers it through the API:

```
POST   /api/v1/domains/{id}/shares/accept
DELETE /api/v1/domains/{id}/shares
```

Both take the owner's domain id, the one `shared` on the domain list carries, and answer `404` unless the domain was
offered to the calling project. The `DELETE` declines a pending offer or gives an accepted domain back.

Once accepted, the project it is shared with may:

- send as the domain and its subdomains, through **its own** SMTP servers, SES or relay nodes,
- have that mail signed with the owner's DKIM key, so there is still one record to publish,
- register its own sender addresses on the domain and use it for its bounce address.

It may not change the domain's records, rotate its key, verify or delete it, and it does not receive its inbound mail.
It sees the domain under **Shared with this project** with the owner's name, and may leave it at any time.

Sharing a domain shares its whole zone, including subdomains the owner verified separately. Sharing again is a no-op.

A verified domain holds its zone for its project: while its ownership record is published, no other project can verify a
name under it, or a name above one it holds. If another project needs a subdomain, the owner verifies it and shares it - or shares the apex.

```
GET    /api/v1/domains/{id}/grants
DELETE /api/v1/domains/{id}/grants/{project_id}
```

Stopping the share, pending or accepted, refuses the other project's mail from that domain from then on. Deleting
the domain ends every share.

## List Domains

```
GET /api/v1/domains
```

Returns the project's domains with their verification state, and under `shared` the domains other projects shared with
it. Use `GET /api/v1/domains/:id` for a single domain plus its `dns_records` - a shared domain is not answered there,
because its records belong to its owner.

## Delete a Domain

```
DELETE /api/v1/domains/:id
```

Project admin only. Deleting a domain discards its DKIM key, so re-adding the same name generates a new one and the
published record has to be replaced.
