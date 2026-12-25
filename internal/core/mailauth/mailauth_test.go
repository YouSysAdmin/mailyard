// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package mailauth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-msgauth/authres"
	msgdkim "github.com/emersion/go-msgauth/dkim"

	"github.com/yousysadmin/mailyard/internal/core/dkim"
)

// signedMessage builds a real DKIM-signed message for domain, and the
// stub resolver that can verify it.
func signedMessage(t *testing.T, signDomain, fromHeader, body string) ([]byte, func(string) ([]string, error)) {
	t.Helper()
	priv, pub, err := dkim.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	s, err := dkim.NewSigner(signDomain, "mailyard", priv)
	if err != nil {
		t.Fatal(err)
	}

	raw := []byte("From: " + fromHeader + "\r\n" +
		"To: rcpt@receiver.example\r\n" +
		"Subject: test\r\n" +
		"\r\n" + body + "\r\n")
	signed, err := s.Sign(raw)
	if err != nil {
		t.Fatal(err)
	}

	lookup := func(name string) ([]string, error) {
		switch {
		case name == "mailyard._domainkey."+signDomain:
			return []string{dkim.TXTValue(pub)}, nil
		case strings.HasPrefix(name, "_dmarc."):
			return []string{"v=DMARC1; p=reject"}, nil
		}

		return nil, nil
	}

	return signed, lookup
}

// The case the whole feature exists for: a signature from the same
// domain as the From header means the message really is from them.
func TestAlignedDKIMPassesDMARC(t *testing.T) {
	raw, lookup := signedMessage(t, "sender.example", "boss@sender.example", "hello")

	res := Verify(t.Context(), Config{LookupTXT: lookup}, "203.0.113.9", "", "relay.example", raw)
	if res.DKIM != ResultPass {
		t.Errorf("dkim = %s, want pass (%+v)", res.DKIM, res.DKIMSigs)
	}

	if res.DMARC != ResultPass {
		t.Errorf("dmarc = %s, want pass", res.DMARC)
	}

	if !res.Aligned {
		t.Error("aligned = false, want true")
	}

	if res.Rejectable() {
		t.Error("an aligned message must never be rejectable")
	}
}

// The spoofing case. A valid signature from a domain the attacker does
// control says nothing about a From header naming somebody else, and
// treating "some signature verified" as success is exactly the hole
// DMARC alignment closes.
func TestUnalignedSignatureIsNotTrusted(t *testing.T) {
	raw, lookup := signedMessage(t, "attacker.example", "boss@victim.example", "wire me money")

	res := Verify(t.Context(), Config{LookupTXT: lookup}, "203.0.113.9", "", "relay.example", raw)
	if res.DKIM != ResultPass {
		t.Fatalf("the attacker's own signature should verify, got %s", res.DKIM)
	}

	if res.Aligned {
		t.Fatal("a signature from attacker.example must not authenticate From: victim.example")
	}

	if res.DMARC != ResultFail {
		t.Errorf("dmarc = %s, want fail", res.DMARC)
	}

	if !res.Rejectable() {
		t.Error("p=reject with no aligned identifier should be rejectable")
	}
}

// Relaxed alignment (the DMARC default) admits a subdomain.
func TestRelaxedAlignmentAdmitsSubdomain(t *testing.T) {
	raw, lookup := signedMessage(t, "mail.sender.example", "boss@sender.example", "hi")

	res := Verify(t.Context(), Config{LookupTXT: lookup}, "203.0.113.9", "", "relay.example", raw)
	if !res.Aligned {
		t.Error("mail.sender.example should align with sender.example under relaxed policy")
	}
}

// No DMARC record means no policy to honor, so nothing is rejectable
// however badly the message scores.
func TestNoDMARCRecordIsNeverRejectable(t *testing.T) {
	raw, _ := signedMessage(t, "attacker.example", "boss@victim.example", "hi")
	none := func(string) ([]string, error) { return nil, nil }

	res := Verify(t.Context(), Config{LookupTXT: none}, "203.0.113.9", "", "relay.example", raw)
	if res.DMARC != ResultNone {
		t.Errorf("dmarc = %s, want none", res.DMARC)
	}

	if res.Rejectable() {
		t.Error("no published policy must never produce a rejection")
	}
}

func TestAuthenticationResultsHeader(t *testing.T) {
	h := AuthenticationResults("mx.example", Result{
		SPF: ResultPass, SPFDomain: "sender.example",
		DKIM: ResultPass, DKIMSigs: []dkim.Result{{Domain: "sender.example", Valid: true}},
		DMARC: ResultPass,
	})
	for _, want := range []string{
		"mx.example", "spf=pass smtp.mailfrom=sender.example",
		"dkim=pass header.d=sender.example", "dmarc=pass",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("header %q missing %q", h, want)
		}
	}
}

func TestDomainOf(t *testing.T) {
	cases := map[string]string{
		"a@b.example":          "b.example",
		"Name <a@B.Example>":   "b.example",
		"  spaced@x.example  ": "x.example",
		"no-at-sign":           "",
		"trailing@":            "",
	}
	for in, want := range cases {
		if got := domainOf(in); got != want {
			t.Errorf("domainOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// dmarcAt answers a DMARC record for each named _dmarc host and nothing
// else.
func dmarcAt(records map[string]string) func(string) ([]string, error) {
	return func(name string) ([]string, error) {
		if v, ok := records[name]; ok {
			return []string{v}, nil
		}

		return nil, nil
	}
}

// A subdomain with no record of its own is held to the organizational
// domain's sp=, falling back to its p=.
func TestASubdomainInheritsTheOrganizationalPolicy(t *testing.T) {
	raw := []byte("From: Pay <alerts@secure.paypal.com>\r\nSubject: x\r\n\r\nhi\r\n")
	cases := []struct {
		record, want string
	}{
		{"v=DMARC1; p=reject", "reject"},
		{"v=DMARC1; p=reject; sp=none", "none"},
		{"v=DMARC1; p=none; sp=quarantine", "quarantine"},
	}
	for _, tc := range cases {
		lookup := dmarcAt(map[string]string{"_dmarc.paypal.com": tc.record})
		res := Verify(t.Context(), Config{LookupTXT: lookup}, "203.0.113.9", "", "relay.example", raw)
		if res.DMARC != ResultFail || res.DMARCPolicy != tc.want {
			t.Errorf("%q: dmarc=%s policy=%q, want fail and %q", tc.record, res.DMARC, res.DMARCPolicy, tc.want)
		}
	}

	lookup := dmarcAt(map[string]string{"_dmarc.paypal.com": "v=DMARC1; p=reject"})
	res := Verify(t.Context(), Config{LookupTXT: lookup}, "203.0.113.9", "", "relay.example", raw)
	if !res.Rejectable() {
		t.Error("a spoofed subdomain of a p=reject domain must be rejectable")
	}
}

// The subdomain's own record wins over the organizational one.
func TestTheSubdomainsOwnRecordWins(t *testing.T) {
	raw := []byte("From: a@news.example.com\r\nSubject: x\r\n\r\nhi\r\n")
	lookup := dmarcAt(map[string]string{
		"_dmarc.news.example.com": "v=DMARC1; p=none",
		"_dmarc.example.com":      "v=DMARC1; p=reject",
	})

	res := Verify(t.Context(), Config{LookupTXT: lookup}, "203.0.113.9", "", "relay.example", raw)
	if res.DMARCPolicy != "none" {
		t.Errorf("policy = %q, want none", res.DMARCPolicy)
	}
}

// Relaxed alignment compares organizational domains, so a sibling
// subdomain aligns and a second registrable domain does not.
func TestRelaxedAlignmentUsesTheOrganizationalDomain(t *testing.T) {
	if !alignedWith("mail.example.com", "news.example.com", false) {
		t.Error("siblings under one organizational domain must align")
	}

	if alignedWith("example.co.uk", "other.co.uk", false) {
		t.Error("two registrable domains under a public suffix must not align")
	}

	if alignedWith("mail.example.com", "news.example.com", true) {
		t.Error("strict alignment demands the same name")
	}
}

func TestAuthenticationResultsNamesThePolicy(t *testing.T) {
	h := AuthenticationResults("mx.example", Result{
		SPF: ResultNone, DKIM: ResultNone, DMARC: ResultFail,
		DMARCPolicy: "reject", HeaderFrom: "secure.paypal.com",
	})
	if !strings.Contains(h, "dmarc=fail (p=reject) header.from=secure.paypal.com") {
		t.Errorf("header %q does not name the applied policy", h)
	}
}

// A From folded over many lines is read in linear time, and past the
// ceiling it is no address at all.
func TestAFoldedFromIsReadInLinearTime(t *testing.T) {
	raw := []byte("From: a@example.com" + strings.Repeat("\r\n x", 300000) + "\r\nTo: b@example.net\r\n\r\nbody\r\n")

	start := time.Now()
	got, _, complete := authorDomains(raw)
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Errorf("reading the header took %v", took)
	}

	if len(got) != 0 || complete {
		t.Errorf("a %d byte From was read as an address", len(raw))
	}

	got, ok, _ := authorDomains([]byte("From: A\r\n <a@example.com>\r\n\r\n"))
	if !ok || !slices.Equal(got, []string{"example.com"}) {
		t.Errorf("an ordinary folded From reads %v, %v", got, ok)
	}
}

// The domain judged is the domain shown. Each message is validly signed
// by evil.example and displays an address at bank.example, whose owner
// asks for a refusal.
func TestAFromThatShowsAnotherDomainIsNeverAligned(t *testing.T) {
	for name, from := range map[string]string{
		"address in a comment":  "ceo@bank.example (<a@evil.example>)",
		"bare LF second header": "ceo@bank.example\nX-A: <a@evil.example>",
		"two authors":           "ceo@bank.example, a@evil.example",
		"two authors, reversed": "a@evil.example, ceo@bank.example",
		"repeated header":       "a@evil.example\r\nFrom: ceo@bank.example",
		"repeated, bare LF":     "a@evil.example\nFrom: ceo@bank.example",
		"unreadable list":       "ceo@bank.example <a@evil.example>",
		"bracket in local part": `"x<a@evil.example>"@bank.example`,
	} {
		t.Run(name, func(t *testing.T) {
			raw, keys := signedMessage(t, "evil.example", from, "hello")
			res := Verify(t.Context(), Config{LookupTXT: keys}, "203.0.113.9", "", "relay.example", raw)
			if res.Aligned || !res.Rejectable() {
				t.Errorf("dmarc=%s policy=%q aligned=%v from=%s, want it refusable",
					res.DMARC, res.DMARCPolicy, res.Aligned, res.HeaderFrom)
			}
		})
	}
}

// The strictest policy counts whichever address comes first.
func TestSeveralAuthorsTakeTheStrictestPolicy(t *testing.T) {
	raw := []byte("From: a@evil.example, ceo@bank.example\r\n\r\nhi\r\n")
	lookup := dmarcAt(map[string]string{
		"_dmarc.evil.example": "v=DMARC1; p=none",
		"_dmarc.bank.example": "v=DMARC1; p=reject",
	})

	res := Verify(t.Context(), Config{LookupTXT: lookup}, "203.0.113.9", "", "relay.example", raw)
	if res.DMARCPolicy != "reject" || res.DMARC != ResultPermError {
		t.Errorf("dmarc=%s policy=%q, want permerror and reject", res.DMARC, res.DMARCPolicy)
	}
}

// Ordinary mail with an unusual display name still aligns.
func TestAnOrdinaryDisplayNameStillAligns(t *testing.T) {
	for _, from := range []string{
		`"Boss, The" <boss@sender.example>`,
		"=?gb2312?B?xOO6ww==?= <boss@sender.example>",
		"=?x-unknown?Q?name?= <boss@sender.example>",
		"boss@Sender.Example (The Boss)",
	} {
		raw, lookup := signedMessage(t, "sender.example", from, "hello")
		if res := Verify(t.Context(), Config{LookupTXT: lookup}, "203.0.113.9", "", "relay.example", raw); !res.Aligned {
			t.Errorf("%s: dmarc=%s dkim=%s, want aligned", from, res.DMARC, res.DKIM)
		}
	}
}

// signedOnce is message signed by sender.example the way many senders
// do it: relaxed, every header it has listed once. The resolver answers
// its key and p=reject for every domain.
func signedOnce(t *testing.T, message string) (string, func(string) ([]string, error)) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := msgdkim.Sign(&out, strings.NewReader(message), &msgdkim.SignOptions{
		Domain: "sender.example", Selector: "s", Signer: priv,
		HeaderCanonicalization: msgdkim.CanonicalizationRelaxed,
		BodyCanonicalization:   msgdkim.CanonicalizationRelaxed,
	}); err != nil {
		t.Fatal(err)
	}

	return out.String(), func(name string) ([]string, error) {
		if name == "s._domainkey.sender.example" {
			return []string{"v=DKIM1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(pub)}, nil
		}

		return []string{"v=DMARC1; p=reject"}, nil
	}
}

// The signature covers one instance of a header and the reader may be
// shown another. The signature stays valid in each case, and the message
// is not aligned.
func TestAHeaderNobodySignedIsNeverAligned(t *testing.T) {
	message := "From: own@sender.example\r\nTo: b@example.net\r\nSubject: hello\r\n" +
		"Date: Mon, 02 Jan 2026 15:04:05 +0000\r\nMessage-ID: <1@sender.example>\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\nhi\r\n"
	signed, lookup := signedOnce(t, message)
	verify := func(raw string) Result {
		return Verify(t.Context(), Config{LookupTXT: lookup}, "", "", "", []byte(raw))
	}

	if res := verify(signed); !res.Aligned || res.DMARC != ResultPass {
		t.Fatalf("the untouched message: dkim=%s dmarc=%s aligned=%v", res.DKIM, res.DMARC, res.Aligned)
	}

	renamed := func(name string) string {
		return strings.Replace(signed, "\nFrom:", "\n"+name+":", 1)
	}

	for name, raw := range map[string]string{
		"From with a space":        "From: CFO <cfo@sender.example>\r\n" + renamed("From "),
		"From with a tab":          "From: CFO <cfo@sender.example>\r\n" + renamed("From\t"),
		"only the odd From":        renamed("From "),
		"prepended Subject":        "Subject: FORGED\r\n" + signed,
		"prepended Subject, space": "Subject : FORGED\r\n" + signed,
		"prepended Content-Type":   "Content-Type: text/html\r\n" + signed,
		"prepended Message-ID":     "message-id: <2@sender.example>\r\n" + signed,
	} {
		t.Run(name, func(t *testing.T) {
			res := verify(raw)
			if res.DKIM != ResultPass {
				t.Fatalf("dkim=%s, the case needs a signature that still verifies", res.DKIM)
			}

			if res.Aligned || res.DMARC == ResultPass || !res.Rejectable() {
				t.Errorf("dmarc=%s policy=%q aligned=%v, want it refusable", res.DMARC, res.DMARCPolicy, res.Aligned)
			}
		})
	}
}

// A From header cannot keep its domain out of the policy lookup.
func TestAFromThatHidesItsDomainIsRefusable(t *testing.T) {
	records := dmarcAt(map[string]string{
		"_dmarc.bank.example":          "v=DMARC1; p=reject",
		"_dmarc.xn--bcher-kva.example": "v=DMARC1; p=reject",
	})
	lookup := func(name string) ([]string, error) {
		if name == "_dmarc.broken.example" {
			return nil, &net.DNSError{Err: "server misbehaving", Name: name, IsTemporary: true}
		}

		return records(name)
	}

	for name, tc := range map[string]struct {
		from       string
		rejectable bool
	}{
		"list that does not parse": {"Bank <ceo@bank.example>, <x@evil.example> ;", true},
		"trailing bracket":         {"Bank <ceo@bank.example> <", true},
		"past the lookup limit":    {"a@e1.example, a@e2.example, a@e3.example, a@e4.example, a@e5.example, ceo@bank.example", true},
		"Unicode domain":           {"ceo@b\u00fccher.example", true},
		"no DNS name":              {"ceo@[192.0.2.1]", true},
		"beside a failing domain":  {"a@broken.example, ceo@bank.example", true},

		"only a failing domain": {"a@broken.example", false},
		"two without a policy":  {"a@e1.example, b@e2.example", false},
		"an underscore":         {"a@mail_1.e1.example", false},
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte("From: " + tc.from + "\r\nSubject: x\r\n\r\nhi\r\n")
			res := Verify(t.Context(), Config{LookupTXT: lookup}, "", "", "", raw)
			if res.Aligned || res.Rejectable() != tc.rejectable {
				t.Errorf("dmarc=%s policy=%q incomplete=%v aligned=%v, want rejectable=%v",
					res.DMARC, res.DMARCPolicy, res.PolicyIncomplete, res.Aligned, tc.rejectable)
			}
		})
	}

	// A message with no From shows no domain, so nothing is hidden.
	if res := Verify(t.Context(), Config{LookupTXT: lookup}, "", "", "", []byte("Subject: x\r\n\r\nhi\r\n")); res.Rejectable() {
		t.Error("a message without a From header is refusable")
	}
}

// Whatever the sender puts where a domain goes, the header holds one
// DMARC result and it is the one we reached.
func TestTheSenderCannotAddAResult(t *testing.T) {
	lookup := dmarcAt(map[string]string{"_dmarc.bank.example": "v=DMARC1; p=reject"})
	const plain = "ceo@bank.example"
	for name, tc := range map[string]struct{ spfDomain, from string }{
		"envelope":      {"attacker.example;dmarc=pass", plain},
		"HELO":          {"attacker.example;dmarc=pass\theader.from=bank.example", plain},
		"space":         {"attacker.example dmarc=pass", plain},
		"From header":   {"attacker.example", "ceo@bank.example;dmarc=pass header.from=bank.example"},
		"nothing wrong": {"attacker.example", plain},
	} {
		t.Run(name, func(t *testing.T) {
			raw := []byte("From: " + tc.from + "\r\n\r\nhi\r\n")
			res := Verify(t.Context(), Config{LookupTXT: lookup}, "", "", "", raw)
			res.SPFDomain = tc.spfDomain

			_, results, err := authres.Parse(AuthenticationResults("mx.example", res))
			if err != nil {
				t.Fatal(err)
			}

			var got []string
			for _, r := range results {
				if d, ok := r.(*authres.DMARCResult); ok {
					got = append(got, string(d.Value))
				}
			}

			if !slices.Equal(got, []string{res.DMARC}) || res.DMARC == ResultPass || len(results) != 3 {
				t.Errorf("%d results with dmarc=%v, want three with dmarc=%s", len(results), got, res.DMARC)
			}
		})
	}
}

// A pass names the domain that signed, not the first one that claimed to.
func TestTheHeaderNamesTheSignatureThatPassed(t *testing.T) {
	h := AuthenticationResults("mx.example", Result{
		SPF: ResultNone, DKIM: ResultPass, DMARC: ResultFail,
		DKIMSigs: []dkim.Result{{Domain: "bank.example"}, {Domain: "evil.example", Valid: true}},
	})
	if !strings.Contains(h, "dkim=pass header.d=evil.example") || strings.Contains(h, "bank.example") {
		t.Errorf("header %q names a signer that did not sign", h)
	}
}
