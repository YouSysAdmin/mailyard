// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package mailauth authenticates received mail: SPF on the connecting
// IP, DKIM on the signatures, and DMARC on top of both.
//
// The MX listener takes connections from anyone on the internet, so
// without this any host could announce MAIL FROM as an address at a
// domain it has nothing to do with, and the message would be stored
// under that project, shown in the console and pushed through an
// inbound.received webhook looking entirely legitimate. Authenticating
// on receipt is what makes the sender of a stored message mean anything.
//
// We record the result rather than enforce it. A receiver that silently
// drops mail does more damage than one that files it with a verdict
// attached, and DMARC exists so the domain owner decides how strict to
// be. We honour their p= only when the operator opts in - see
// inbound.reject_on_dmarc_fail.
package mailauth

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net"
	"net/mail"
	"slices"
	"strings"
	"unicode"

	"blitiri.com.ar/go/spf"
	"github.com/emersion/go-msgauth/dmarc"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/yousysadmin/mailyard/internal/core/dkim"
	"github.com/yousysadmin/mailyard/internal/core/dnsname"
)

// Verdict values. These are the RFC 8601 result keywords, so they can
// go straight into an Authentication-Results header.
const (
	ResultPass      = "pass"
	ResultFail      = "fail"
	ResultSoftFail  = "softfail"
	ResultNeutral   = "neutral"
	ResultNone      = "none"
	ResultTempError = "temperror"
	ResultPermError = "permerror"
)

// Result is the full authentication outcome for one message.
type Result struct {
	SPF       string        `json:"spf"`
	SPFDomain string        `json:"spf_domain,omitempty"`
	DKIM      string        `json:"dkim"`
	DKIMSigs  []dkim.Result `json:"dkim_signatures,omitempty"`
	DMARC     string        `json:"dmarc"`

	// DMARCPolicy is the policy that applies to the From domain: "none",
	// "quarantine" or "reject". Its own record's p=, or when it has none,
	// the organizational domain's sp= falling back to its p=. Empty when
	// neither publishes a record.
	DMARCPolicy string `json:"dmarc_policy,omitempty"`

	// HeaderFrom is the From header domain DMARC was evaluated for.
	HeaderFrom string `json:"header_from,omitempty"`

	// PolicyIncomplete is set when the From header may show a domain
	// whose policy was not looked up: it could not be read, a domain in
	// it is no DNS name, or it lists more than maxAuthorDomains. Never
	// set by DNS not answering.
	PolicyIncomplete bool `json:"-"`

	// Aligned reports whether anything the From domain vouches for
	// actually passed, which is the question DMARC answers and the
	// only one worth acting on.
	Aligned bool `json:"aligned"`
}

// Rejectable reports whether the domain owner asked for this message
// to be refused: an explicit p=reject, or a From header that kept us
// from asking every domain it shows, with no aligned pass. Quarantine
// is a filing instruction, not a refusal, and this platform has no spam
// folder to file into.
func (r Result) Rejectable() bool {
	return (r.DMARCPolicy == "reject" || r.PolicyIncomplete) && !r.Aligned
}

// Config carries the resolvers, injected so the whole package is
// testable without DNS. Nil fields fall back to the system resolver.
type Config struct {
	LookupTXT func(domain string) ([]string, error)
}

// Verify authenticates one received message.
//
// clientIP is the connecting peer, envelopeFrom the MAIL FROM address,
// heloName what the client announced, and raw the full message. It
// never returns an error: every leg degrades to a result keyword,
// because a DNS hiccup must not stop us accepting mail.
func Verify(ctx context.Context, cfg Config, clientIP, envelopeFrom, heloName string, raw []byte) Result {
	res := Result{SPF: ResultNone, DKIM: ResultNone, DMARC: ResultNone}

	res.SPF, res.SPFDomain = checkSPF(ctx, clientIP, envelopeFrom, heloName)

	sigs, err := dkim.Verify(bytes.NewReader(raw), cfg.LookupTXT)
	switch {
	case err != nil:
		res.DKIM = ResultPermError
	case len(sigs) == 0:
		res.DKIM = ResultNone
	default:
		res.DKIMSigs = sigs
		res.DKIM = ResultFail
		for _, s := range sigs {
			if s.Valid {
				res.DKIM = ResultPass
				break
			}
		}
	}

	return checkDMARC(ctx, cfg, raw, res)
}

// checkSPF evaluates the sending IP against the envelope sender's
// policy, falling back to the HELO name for a null sender (bounces
// arrive with MAIL FROM:<>, which has no domain to check).
func checkSPF(ctx context.Context, clientIP, envelopeFrom, heloName string) (result, domain string) {
	ip := net.ParseIP(clientIP)
	if ip == nil {
		return ResultNone, ""
	}

	sender := envelopeFrom
	if sender == "" {
		if heloName == "" {
			return ResultNone, ""
		}

		sender = "postmaster@" + heloName
	}

	domain = domainOf(sender)
	if domain == "" {
		return ResultNone, ""
	}

	r, _ := spf.CheckHostWithSender(ip, heloName, sender, spf.WithContext(ctx))
	switch r {
	case spf.Pass:
		return ResultPass, domain
	case spf.Fail:
		return ResultFail, domain
	case spf.SoftFail:
		return ResultSoftFail, domain
	case spf.Neutral:
		return ResultNeutral, domain
	case spf.TempError:
		return ResultTempError, domain
	case spf.PermError:
		return ResultPermError, domain
	default: // spf.None
		return ResultNone, domain
	}
}

// checkDMARC looks up the From domain's policy, decides alignment and
// returns res with the DMARC fields filled in.
//
// Alignment, not merely "did something pass", is the whole point: SPF
// passing for bounce.mailyard-service.example says nothing about a
// message claiming to be From your bank. DMARC asks whether the domain
// in the From header - the one a human reads - is the domain that
// vouched for the message.
//
// More than one author domain, a header that may stand once and is
// repeated or oddly spelled, and a From net/mail cannot read are never
// aligned: a reader may be shown what nobody signed. The strictest
// policy among the domains still applies (RFC 7489 6.6.1).
func checkDMARC(ctx context.Context, cfg Config, raw []byte, res Result) Result {
	domains, wellFormed, complete := authorDomains(raw)
	res.PolicyIncomplete = !complete
	if len(domains) == 0 {
		res.DMARC = ResultPermError

		return res
	}

	res.HeaderFrom = domains[0]
	if !wellFormed || len(domains) > 1 {
		res.PolicyIncomplete = res.PolicyIncomplete || len(domains) > maxAuthorDomains
		res.DMARC = ResultPermError

		var err error
		if res.DMARCPolicy, err = strictestPolicy(ctx, cfg, domains); err != nil {
			res.DMARC = ResultTempError
		}

		return res
	}

	rec, policy, err := policyFor(ctx, cfg, res.HeaderFrom)
	if err != nil {
		res.DMARC = ResultTempError

		return res
	}

	if rec == nil {
		// No policy published. Nothing to align against and nothing the
		// owner has asked for, so this is "none", not a failure.
		res.DMARC = ResultNone

		return res
	}

	res.DMARCPolicy = policy

	// Relaxed alignment (the default) admits the same organizational
	// domain, strict demands an exact match.
	spfAligned := res.SPF == ResultPass &&
		alignedWith(res.SPFDomain, res.HeaderFrom, rec.SPFAlignment == dmarc.AlignmentStrict)
	dkimAligned := slices.ContainsFunc(res.DKIMSigs, func(s dkim.Result) bool {
		return s.Valid && alignedWith(s.Domain, res.HeaderFrom, rec.DKIMAlignment == dmarc.AlignmentStrict)
	})

	res.Aligned = spfAligned || dkimAligned
	res.DMARC = ResultFail
	if res.Aligned {
		res.DMARC = ResultPass
	}

	return res
}

// maxAuthorDomains bounds the lookups one malformed From can ask for.
const maxAuthorDomains = 5

// strictestPolicy is the strictest policy any of domains publishes, or
// empty when none does. A temporary DNS failure is reported beside the
// policy found for the others and does not end the search, or a sender
// could list a domain whose DNS it breaks on purpose.
func strictestPolicy(ctx context.Context, cfg Config, domains []string) (string, error) {
	order := []string{"", "none", "quarantine", "reject"}
	strictest := 0
	var failed error
	for _, d := range domains[:min(len(domains), maxAuthorDomains)] {
		_, policy, err := policyFor(ctx, cfg, d)
		if err != nil {
			failed = err

			continue
		}

		strictest = max(strictest, slices.Index(order, policy))
	}

	return order[strictest], failed
}

// policyFor finds the record that governs fromDomain (RFC 7489 6.6.3):
// the domain's own, else the organizational domain's, where sp= applies
// to a subdomain and p= stands in when sp= is absent. A temporary DNS
// failure is an error, an absent or unusable record is a nil record.
func policyFor(ctx context.Context, cfg Config, fromDomain string) (*dmarc.Record, string, error) {
	rec, err := lookupDMARC(ctx, cfg, fromDomain)
	if err != nil && dmarc.IsTempFail(err) {
		return nil, "", err
	}

	if err == nil && rec != nil {
		return rec, string(rec.Policy), nil
	}

	org := organizationalDomain(fromDomain)
	if org == "" || org == fromDomain {
		return nil, "", nil
	}

	rec, err = lookupDMARC(ctx, cfg, org)
	if err != nil && dmarc.IsTempFail(err) {
		return nil, "", err
	}

	if err != nil || rec == nil {
		return nil, "", nil
	}

	if rec.SubdomainPolicy != "" {
		return rec, string(rec.SubdomainPolicy), nil
	}

	return rec, string(rec.Policy), nil
}

// organizationalDomain is the registrable domain of name per the public
// suffix list, or "" when name is itself a public suffix.
func organizationalDomain(name string) string {
	org, err := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(strings.TrimSuffix(name, ".")))
	if err != nil {
		return ""
	}

	return org
}

func lookupDMARC(ctx context.Context, cfg Config, domain string) (*dmarc.Record, error) {
	if cfg.LookupTXT == nil {
		return dmarc.LookupWithOptions(domain, &dmarc.LookupOptions{})
	}

	return dmarc.LookupWithOptions(domain, &dmarc.LookupOptions{
		LookupTXT: func(name string) ([]string, error) {
			_ = ctx

			return cfg.LookupTXT(name)
		},
	})
}

// alignedWith reports whether authDomain vouches for fromDomain.
// Relaxed mode compares organizational domains, strict mode the names.
func alignedWith(authDomain, fromDomain string, strict bool) bool {
	a := strings.ToLower(strings.TrimSuffix(authDomain, "."))
	f := strings.ToLower(strings.TrimSuffix(fromDomain, "."))
	if a == "" || f == "" {
		return false
	}

	if a == f {
		return true
	}

	if strict {
		return false
	}

	org := organizationalDomain(f)

	return org != "" && org == organizationalDomain(a)
}

// singletonHeaders are the headers a message has once at most and a
// reader is shown or a body is read by, as net/mail spells them.
var singletonHeaders = []string{
	"From", "Subject", "Date", "To", "Cc", "Reply-To", "Message-Id",
	"Mime-Version", "Content-Type", "Content-Transfer-Encoding",
}

// singletonNamed is the singleton header go-msgauth takes name for, or
// "". It trims the name and folds its case, so "From " is From to a
// signature and an unknown header to net/mail.
func singletonNamed(name string) string {
	name = strings.TrimSpace(name)
	for _, s := range singletonHeaders {
		if strings.EqualFold(name, s) {
			return s
		}
	}

	return ""
}

// authorDomains lists the distinct domains of the From header, in the
// spelling DNS holds. wellFormed is false when alignment cannot be
// judged, because the header shown may not be the one that was signed.
// complete is false when a From is there and some domain of it may be
// missing from the list.
//
// Read with net/mail because that is what mailparse stores and shows. A
// second reading of the same bytes is a bypass: the last <...> of
// `ceo@bank.example (<a@evil.example>)` is inside a comment, so a scan
// for brackets judged evil.example while the reader saw the bank.
func authorDomains(raw []byte) (domains []string, wellFormed, complete bool) {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, false, false
	}

	values := slices.Clone(msg.Header["From"])
	wellFormed = len(values) == 1
	for name, repeated := range msg.Header {
		singleton := singletonNamed(name)
		if singleton == "" {
			continue
		}

		if name != singleton || len(repeated) > 1 {
			wellFormed = false
		}

		if name != singleton && singleton == "From" {
			values = append(values, repeated...)
		}
	}

	// A display name in a charset nobody decodes here must not cost the
	// address beside it.
	parser := mail.AddressParser{WordDecoder: &mime.WordDecoder{
		CharsetReader: func(_ string, in io.Reader) (io.Reader, error) { return in, nil },
	}}

	complete = true
	for _, v := range values {
		// No address is this long, so there is no usable one.
		if len(v) > maxHeaderValue {
			complete = false

			continue
		}

		var hosts []string
		list, err := parser.ParseList(v)
		if err != nil || len(list) == 0 {
			complete = false
			hosts = append(hosts, domainOf(v))
		}

		for _, a := range list {
			_, host, _ := strings.CutLast(a.Address, "@")
			hosts = append(hosts, host)
		}

		for _, host := range hosts {
			d := lookupName(host)
			if d == "" {
				complete = false
			} else if !slices.Contains(domains, d) {
				domains = append(domains, d)
			}
		}
	}

	return domains, wellFormed && complete, complete
}

// lookupName is host as DNS holds it, lowercase and in A-labels, or ""
// when it is no name a policy could be looked up for. The resolver
// refuses such a name without a query, which reads as no policy.
func lookupName(host string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) {
		ascii, err := idna.Lookup.ToASCII(host)
		if err != nil {
			return ""
		}

		host = ascii
	}

	// An underscore is no host name character, but DNS answers for it
	// and real senders use it.
	if !dnsname.Valid(strings.ReplaceAll(host, "_", "x")) {
		return ""
	}

	return host
}

// maxHeaderValue bounds an unfolded address header.
const maxHeaderValue = 64 << 10

// domainOf is the lowercase host part of an address, tolerating a
// display name around it.
func domainOf(addr string) string {
	addr = strings.TrimSpace(addr)
	if _, after, ok := strings.CutLast(addr, "<"); ok {
		if inner, _, ok := strings.Cut(after, ">"); ok {
			addr = inner
		}
	}

	_, host, ok := strings.CutLast(addr, "@")
	if !ok || host == "" {
		return ""
	}

	return strings.ToLower(strings.Trim(host, " \t>"))
}

// AuthenticationResults renders the RFC 8601 header recording what we
// found, so anything downstream (a rule engine, a human reading the
// stored message) sees the same verdict we did.
//
// The domains are the sender's text, and a semicolon in one starts
// another result. A property is written only when its value is a host
// name, and left out otherwise.
func AuthenticationResults(hostname string, r Result) string {
	if hostname == "" {
		hostname = "mailyard"
	}

	parts := []string{hostname}
	if dnsname.Valid(r.SPFDomain) {
		parts = append(parts, fmt.Sprintf("spf=%s smtp.mailfrom=%s", r.SPF, r.SPFDomain))
	} else {
		parts = append(parts, "spf="+r.SPF)
	}

	if d := signingDomain(r); dnsname.Valid(d) {
		parts = append(parts, fmt.Sprintf("dkim=%s header.d=%s", r.DKIM, d))
	} else {
		parts = append(parts, "dkim="+r.DKIM)
	}

	dmarcPart := "dmarc=" + r.DMARC
	if r.DMARCPolicy != "" {
		dmarcPart += " (p=" + r.DMARCPolicy + ")"
	}

	if dnsname.Valid(r.HeaderFrom) {
		dmarcPart += " header.from=" + r.HeaderFrom
	}

	parts = append(parts, dmarcPart)

	return strings.Join(parts, "; ")
}

// signingDomain is the domain the DKIM result is about: the first
// signature that verified, or the first one when none did. A pass beside
// the domain of a broken signature would name a signer that is not one.
func signingDomain(r Result) string {
	if len(r.DKIMSigs) == 0 {
		return ""
	}

	if i := slices.IndexFunc(r.DKIMSigs, func(s dkim.Result) bool { return s.Valid }); i >= 0 {
		return r.DKIMSigs[i].Domain
	}

	return r.DKIMSigs[0].Domain
}
