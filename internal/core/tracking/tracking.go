// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package tracking mints and verifies the signed public /t/ URLs
// (open pixel, click redirects, hosted unsubscribe, view in browser)
// and rewrites campaign HTML to use them. Everything is keyed on an
// HMAC secret so the predictable id-shaped paths cannot be forged to
// inflate metrics or unsubscribe strangers.
package tracking

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	nethtml "golang.org/x/net/html"
)

// ErrExpired is a link whose signature is good and whose time is up.
var ErrExpired = errors.New("link expired")

// WebViewTTL bounds how long a hosted "view in browser" link stays
// valid. A web-view link exposes full message content, so unlike
// unsubscribe tokens it carries an expiry.
const WebViewTTL = 90 * 24 * time.Hour

// Signer builds and verifies tracking URLs. Zero-value baseURL or key
// disables tracking (Enabled reports it) - campaigns then send
// without pixels, rewrites, or hosted links.
type Signer struct {
	baseURL string
	key     []byte

	// previous are keys that only verify, so links minted under an
	// earlier key keep working after it stops signing.
	previous [][]byte

	// retired are keys a rekey replaced. They verify unsubscribe links
	// and nothing else: those never expire and must keep working, while
	// a web view link opens the message and is not worth handing to
	// whoever may hold a key that was rotated out.
	retired [][]byte
}

// NewSigner builds a Signer. secret signs and verifies, each of
// previous verifies only. An empty secret disables the signer whatever
// previous holds, and an empty previous entry is skipped.
func NewSigner(baseURL, secret string, previous ...string) *Signer {
	s := &Signer{baseURL: strings.TrimRight(baseURL, "/")}
	if secret != "" {
		s.key = []byte(secret)
	}

	for _, p := range previous {
		if p != "" && p != secret {
			s.previous = append(s.previous, []byte(p))
		}
	}

	return s
}

// Retire adds keys that verify unsubscribe links only - see retired.
// Called once at boot, before the signer is shared.
func (s *Signer) Retire(keys ...string) {
	for _, k := range keys {
		if k != "" {
			s.retired = append(s.retired, []byte(k))
		}
	}
}

// Enabled reports whether tracking URLs can be built at all: they are
// absolute, so a public base URL and a signing key are both required.
func (s *Signer) Enabled() bool { return s.baseURL != "" && len(s.key) > 0 }

// OpenURL is the signed open-pixel address for a campaign message.
func (s *Signer) OpenURL(messageID string) string {
	return fmt.Sprintf("%s/tracking/open/%s.gif?sig=%s", s.baseURL, messageID, s.sign("open:"+messageID))
}

// ClickURL is the signed redirect address for one tracked link in one
// message.
func (s *Signer) ClickURL(messageID, hash string) string {
	return fmt.Sprintf("%s/tracking/click/%s/%s?sig=%s", s.baseURL, messageID, hash, s.sign("click:"+messageID+":"+hash))
}

// UnsubscribeURL is the hosted unsubscribe page for a campaign
// message. No expiry: an unsubscribe link in a delivered email must
// keep working.
func (s *Signer) UnsubscribeURL(messageID string) string {
	return fmt.Sprintf("%s/tracking/unsubscribe/%s", s.baseURL, s.token("unsub:"+messageID))
}

// ListUnsubscribeURL is the hosted one-click unsubscribe page for a
// transactional send scoped to an opt-out list. The token binds the
// list AND the recipient, so a leaked link can only unsubscribe the
// address it was minted for. No expiry, for the same reason as
// UnsubscribeURL.
func (s *Signer) ListUnsubscribeURL(listID, email string) string {
	return fmt.Sprintf("%s/tracking/unsubscribe/%s", s.baseURL, s.token("lunsub:"+listID+":"+email))
}

// VerifyListUnsubscribeToken returns the list id and recipient the
// token encodes.
func (s *Signer) VerifyListUnsubscribeToken(tok string) (listID, email string, err error) {
	payload, err := s.open(tok, s.retired...)
	if err != nil {
		return "", "", err
	}

	rest, found := strings.CutPrefix(payload, "lunsub:")
	if !found {
		return "", "", errors.New("wrong token kind")
	}

	// The address may itself contain a colon in exotic cases, so split
	// on the first separator only.
	listID, email, found = strings.Cut(rest, ":")
	if !found || listID == "" || email == "" {
		return "", "", errors.New("malformed token")
	}

	return listID, email, nil
}

// WebViewURL is the hosted "view in browser" page for an email.
func (s *Signer) WebViewURL(emailID string) string {
	exp := time.Now().Add(WebViewTTL).Unix()

	return fmt.Sprintf("%s/tracking/view/%s", s.baseURL, s.token(fmt.Sprintf("view:%s:%d", emailID, exp)))
}

// VerifyOpen reports whether sig is this signer's signature over
// messageID. The pixel is unauthenticated, so this is the only thing
// standing between a stranger and a forged open.
func (s *Signer) VerifyOpen(messageID, sig string) bool {
	return s.verify("open:"+messageID, sig)
}

// VerifyClick reports whether sig covers messageID and the link hash
// together - the hash is in the signature so a redirect cannot be
// repointed.
func (s *Signer) VerifyClick(messageID, hash, sig string) bool {
	return s.verify("click:"+messageID+":"+hash, sig)
}

// VerifyUnsubscribeToken returns the campaign message id the token
// encodes.
func (s *Signer) VerifyUnsubscribeToken(tok string) (string, error) {
	payload, err := s.open(tok, s.retired...)
	if err != nil {
		return "", err
	}

	id, found := strings.CutPrefix(payload, "unsub:")
	if !found || id == "" {
		return "", errors.New("wrong token kind")
	}

	return id, nil
}

// VerifyWebViewToken returns the email id the token encodes, checking
// the embedded expiry.
func (s *Signer) VerifyWebViewToken(tok string) (string, error) {
	payload, err := s.open(tok)
	if err != nil {
		return "", err
	}

	rest, found := strings.CutPrefix(payload, "view:")
	if !found {
		return "", errors.New("wrong token kind")
	}

	payload, expiry, ok := strings.CutLast(rest, ":")
	if !ok || payload == "" {
		return "", errors.New("invalid token payload")
	}

	exp, err := strconv.ParseInt(expiry, 10, 64)
	if err != nil {
		return "", errors.New("invalid token expiry")
	}

	if time.Now().Unix() > exp {
		return "", ErrExpired
	}

	return payload, nil
}

// sign returns a short URL-safe MAC over payload.
func (s *Signer) sign(payload string) string {
	return signWith(s.key, payload)
}

// verify reports whether sig is a MAC over payload under the signing
// key, any previous one, or any of also. Every key is tried in
// constant time each.
func (s *Signer) verify(payload, sig string, also ...[]byte) bool {
	if len(s.key) == 0 {
		return false
	}

	ok := hmac.Equal([]byte(sig), []byte(signWith(s.key, payload)))
	for _, keys := range [][][]byte{s.previous, also} {
		for _, k := range keys {
			if hmac.Equal([]byte(sig), []byte(signWith(k, payload))) {
				ok = true
			}
		}
	}

	return ok
}

func signWith(key []byte, payload string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(payload))

	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:16])
}

// token wraps a payload as base64(payload).sig - self-describing and
// verifiable without a database lookup.
func (s *Signer) token(payload string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + s.sign(payload)
}

// open verifies a token and returns its payload. also are keys
// accepted beyond the signing and previous ones.
func (s *Signer) open(tok string, also ...[]byte) (string, error) {
	head, sig, found := strings.Cut(tok, ".")
	if !found {
		return "", errors.New("invalid token format")
	}

	payload, err := base64.RawURLEncoding.DecodeString(head)
	if err != nil {
		return "", errors.New("invalid token encoding")
	}

	if !s.verify(string(payload), sig, also...) {
		return "", errors.New("invalid token signature")
	}

	return string(payload), nil
}

// Link is one rewritten link discovered by ProcessHTML. The caller
// persists it so the click handler can resolve hash back to URL.
type Link struct {
	URL  string
	Hash string
}

// HashLink derives the stable link hash within a grouping.
//
// scope is the campaign id for campaign mail and the project id for
// everything else - the same URL in two different campaigns is two
// tallies, and the same URL across a project's transactional mail is
// one. Hashing the scope in is what keeps those apart.
func HashLink(scope, url string) string {
	sum := sha256.Sum256([]byte(scope + "|" + url))

	return hex.EncodeToString(sum[:8])
}

// linkTagRe matches a tag a reader can click: a, area, and the VML
// shapes Outlook draws its buttons from inside a conditional comment.
// Never link or base, whose href the client uses for itself. A ">" in a
// quoted value does not end the tag.
var linkTagRe = regexp.MustCompile(`(?i)<(?:a|area|v:[a-z]+)[\s/](?:[^>"']|"[^"]*"|'[^']*')*>`)

// attrRe matches one attribute, its value still in its quotes. Read in
// order from the start of a tag, so an href written inside another
// attribute's value is not taken for one.
var attrRe = regexp.MustCompile(`([^\s"'>/=]+)(?:\s*=\s*("[^"]*"|'[^']*'|[^\s>]+))?`)

// hrefOf finds the quoted href of a tag matched by linkTagRe, returning
// where its value stands. The first one, as a browser does.
func hrefOf(tag string) (start, end int, ok bool) {
	for _, m := range attrRe.FindAllStringSubmatchIndex(tag, -1) {
		if !strings.EqualFold(tag[m[2]:m[3]], "href") {
			continue
		}

		if m[4] < 0 || (tag[m[4]] != '"' && tag[m[4]] != '\'') {
			return 0, 0, false
		}

		return m[4] + 1, m[5] - 1, true
	}

	return 0, 0, false
}

// followed is the URL a browser goes to for an href written as attr, a
// value standing between two of quote.
//
// Decoded by an HTML parser rather than html.UnescapeString, which reads
// its input as text: there "&copy=1" is a copyright sign, and in an
// attribute it is a parameter named copy.
func followed(attr string, quote byte) string {
	z := nethtml.NewTokenizer(strings.NewReader("<a href=" + string(quote) + attr + string(quote) + ">"))
	z.Next()
	z.TagName()
	_, val, _ := z.TagAttr()

	return strings.Trim(strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(string(val)), " \f")
}

// trackable reports whether the click handler can send a reader to
// target. One it could not parse is left as it was written, because a
// browser copes with a stray percent sign and our redirect would not.
func trackable(target string) bool {
	u, err := url.Parse(target)

	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// TrackOpts says what to rewrite and under which identity.
//
// EmailID is what the URLs carry - the one id campaign and
// transactional mail both have, so the handlers resolve one thing.
// LinkScope groups the click tallies (campaign id, or project id
// outside a campaign). Opens and Clicks are independent because they
// are independently useful: a pixel is the part some senders will not
// put in transactional mail, while a wrapped link is the part others
// object to.
type TrackOpts struct {
	EmailID   string
	LinkScope string
	Opens     bool
	Clicks    bool
}

// ProcessHTML rewrites external links to their signed click redirect
// and injects the open pixel before the closing body tag, according
// to opts. Links already pointing at this installation are left
// alone. Returns the rewritten HTML plus the discovered links.
func (s *Signer) ProcessHTML(body string, opts TrackOpts) (string, []Link) {
	if body == "" || !s.Enabled() || opts.EmailID == "" {
		return body, nil
	}

	if !opts.Opens && !opts.Clicks {
		return body, nil
	}

	trackingPrefix := s.baseURL + "/tracking/"
	seen := map[string]bool{}
	var links []Link

	if opts.Clicks {
		body = linkTagRe.ReplaceAllStringFunc(body, func(tag string) string {
			start, end, ok := hrefOf(tag)
			if !ok {
				return tag
			}

			target := followed(tag[start:end], tag[end])
			if strings.HasPrefix(target, trackingPrefix) || !trackable(target) {
				return tag
			}

			hash := HashLink(opts.LinkScope, target)
			if !seen[hash] {
				seen[hash] = true
				links = append(links, Link{URL: target, Hash: hash})
			}

			return tag[:start] + s.ClickURL(opts.EmailID, hash) + tag[end:]
		})
	}

	if opts.Opens {
		pixel := fmt.Sprintf(`<img src="%s" width="1" height="1" alt="" style="display:none" />`, s.OpenURL(opts.EmailID))
		if strings.Contains(body, "</body>") {
			body = strings.Replace(body, "</body>", pixel+"</body>", 1)
		} else {
			body += pixel
		}
	}

	return body, links
}

// botUASubstrings marks user agents that fetch a pixel without a human
// having opened the message.
//
// The line is prefetch against display. A security appliance
// (Proofpoint, Barracuda, Mimecast) fetches every URL on arrival
// before anyone reads it, so counting that is a fabricated open and it
// belongs here. An image proxy (GoogleImageProxy and friends) fetches
// BECAUSE the recipient opened the message - listing those discarded
// most real opens and left rates near zero with nothing to explain it,
// so they are deliberately absent.
//
// Gmail caches the image, so repeat opens by the same recipient may
// never reach us: first-open data is sound, per-open counts
// under-report. That is pixel tracking, not this list.
var botUASubstrings = []string{
	"bot", "crawler", "spider", "scanner",
	"barracuda", "mimecast", "proofpoint",
	"symantec", "trendmicro", "fortinet",
	"sophos", "messagelabs", "ironport",
	"safelinks",
	"http-client", "go-http-client", "curl/", "wget/", "python-requests",
	"headlesschrome", "phantomjs", "puppeteer", "playwright",
}

// IsBotUA reports whether the user agent belongs to something that
// fetched the pixel on its own account rather than because a person
// opened the message. An empty UA counts as one: every real mail
// client sends something.
func IsBotUA(ua string) bool {
	return BotReason(ua) != ""
}

// BotReason is IsBotUA with the matching token, so a caller can log
// why an open was discarded. Empty means the agent looks human.
//
// Every rejection on the tracking path answers with the same transparent
// GIF, so without a reason recorded, a discarded open, a bad signature
// and an unknown message id are indistinguishable - and an operator
// watching their open rate sit at zero has no way to tell which is
// happening.
func BotReason(ua string) string {
	if ua == "" {
		return "empty user agent"
	}

	low := strings.ToLower(ua)
	for _, needle := range botUASubstrings {
		if strings.Contains(low, needle) {
			return needle
		}
	}

	return ""
}
