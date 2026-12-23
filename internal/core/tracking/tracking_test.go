package tracking

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func signer() *Signer { return NewSigner("https://mail.example.com/", "secret") }

func TestEnabled(t *testing.T) {
	if !signer().Enabled() {
		t.Fatal("signer with base url and key must be enabled")
	}

	if NewSigner("", "k").Enabled() || NewSigner("https://x", "").Enabled() {
		t.Fatal("missing base url or key must disable tracking")
	}
}

func TestOpenAndClickSignatures(t *testing.T) {
	s := signer()
	openURL := s.OpenURL("msg-1")
	if !strings.HasPrefix(openURL, "https://mail.example.com/tracking/open/msg-1.gif?sig=") {
		t.Fatalf("open url shape: %s", openURL)
	}

	_, sig, _ := strings.Cut(openURL, "sig=")
	if !s.VerifyOpen("msg-1", sig) {
		t.Error("open sig must verify")
	}

	if s.VerifyOpen("msg-2", sig) {
		t.Error("open sig must not verify for another message")
	}

	clickURL := s.ClickURL("msg-1", "abcd1234")
	_, csig, _ := strings.Cut(clickURL, "sig=")
	if !s.VerifyClick("msg-1", "abcd1234", csig) {
		t.Error("click sig must verify")
	}

	if s.VerifyClick("msg-1", "ffff0000", csig) {
		t.Error("click sig must not verify for another hash")
	}
}

func TestUnsubscribeToken(t *testing.T) {
	s := signer()
	url := s.UnsubscribeURL("msg-9")
	_, tok, _ := strings.CutLast(url, "/")
	id, err := s.VerifyUnsubscribeToken(tok)
	if err != nil || id != "msg-9" {
		t.Fatalf("got %q err %v", id, err)
	}

	if _, err := s.VerifyUnsubscribeToken(tok + "x"); err == nil {
		t.Error("tampered token must fail")
	}

	if _, err := NewSigner("https://mail.example.com", "other").VerifyUnsubscribeToken(tok); err == nil {
		t.Error("wrong key must fail")
	}
}

func TestWebViewTokenExpiry(t *testing.T) {
	s := signer()
	url := s.WebViewURL("em-1")
	_, tok, _ := strings.CutLast(url, "/")
	id, err := s.VerifyWebViewToken(tok)
	if err != nil || id != "em-1" {
		t.Fatalf("got %q err %v", id, err)
	}

	// Hand-craft an expired token.
	expired := s.token("view:em-1:" + itoa(time.Now().Add(-time.Hour).Unix()))
	if _, err := s.VerifyWebViewToken(expired); !errors.Is(err, ErrExpired) {
		t.Errorf("expired token: %v, want ErrExpired", err)
	}

	// An unsubscribe token must not verify as a web view token.
	if _, err := s.VerifyWebViewToken(s.token("unsub:em-1")); err == nil {
		t.Error("wrong-kind token must fail")
	}
}

func itoa(n int64) string {
	var b []byte
	if n == 0 {
		return "0"
	}

	neg := n < 0
	if neg {
		n = -n
	}

	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}

	if neg {
		return "-" + string(b)
	}

	return string(b)
}

func TestProcessHTML(t *testing.T) {
	s := signer()
	html := `<html><body>
<a href="https://shop.example.com/product?id=1">Buy</a>
<a HREF='https://shop.example.com/product?id=1'>Buy again</a>
<a href="https://other.example.com/page">Other</a>
<a href="mailto:x@example.com">Mail</a>
<a href="/__mailyard_unsubscribe__">Unsubscribe</a>
<a href="https://mail.example.com/tracking/unsubscribe/tok123">Already tracked</a>
</body></html>`
	out, links := s.ProcessHTML(html, TrackOpts{
		EmailID: "msg-1", LinkScope: "camp-1", Opens: true, Clicks: true,
	})

	if len(links) != 2 {
		t.Fatalf("links = %d, want 2 unique (%+v)", len(links), links)
	}

	if strings.Contains(out, `href="https://shop.example.com`) {
		t.Error("external link not rewritten")
	}

	if !strings.Contains(out, "mailto:x@example.com") {
		t.Error("mailto must stay untouched")
	}

	if !strings.Contains(out, `/__mailyard_unsubscribe__`) {
		t.Error("sentinel must stay untouched")
	}

	if !strings.Contains(out, "https://mail.example.com/tracking/unsubscribe/tok123") {
		t.Error("own tracking link must stay untouched")
	}

	if !strings.Contains(out, "/tracking/open/msg-1.gif") || !strings.Contains(out, `</body>`) {
		t.Error("open pixel must be injected before body close")
	}

	if disabled, dl := NewSigner("", "").ProcessHTML(html, TrackOpts{
		EmailID: "m", LinkScope: "c", Opens: true, Clicks: true,
	}); disabled != html || dl != nil {
		t.Error("disabled signer must be a no-op")
	}
}

func TestProcessHTMLStoresTheLinkABrowserWouldFollow(t *testing.T) {
	s := signer()
	body := `<a href="https://shop.example.com/p?utm_source=news&amp;utm_medium=email&amp;x=1">A</a>
<a href="https://shop.example.com/p?utm_source=news&utm_medium=email&x=1">B</a>
<a href="https://shop.example.com/q?a=&#x26;b">C</a>`
	out, links := s.ProcessHTML(body, TrackOpts{EmailID: "msg-1", LinkScope: "camp-1", Clicks: true})

	if len(links) != 2 {
		t.Fatalf("links = %d, want the escaped and bare forms as one (%+v)", len(links), links)
	}

	if want := "https://shop.example.com/p?utm_source=news&utm_medium=email&x=1"; links[0].URL != want {
		t.Errorf("stored %q, want %q", links[0].URL, want)
	}

	if want := "https://shop.example.com/q?a=&b"; links[1].URL != want {
		t.Errorf("stored %q, want %q", links[1].URL, want)
	}

	if strings.Contains(out, "shop.example.com") || strings.Contains(out, "&amp;") {
		t.Errorf("every attribute must be the bare click URL: %s", out)
	}
}

// Through the public surface, not the placeholder strings: what has to
// hold is that whatever WithSystemVars injects is exactly what
// SubstituteSystemLinks later resolves. Naming the strings would let the
// two drift apart and still pass.
func TestSystemVars(t *testing.T) {
	data := WithSystemVars(map[string]any{"name": "Ada", VarUnsubscribe: "shadow attempt"})

	if data["name"] != "Ada" {
		t.Error("user data lost")
	}

	unsub, _ := data[VarUnsubscribe].(string)
	webView, _ := data[VarWebView].(string)
	alias, _ := data[VarWebViewAlias].(string)

	if unsub == "" || webView == "" {
		t.Fatalf("system vars not injected: %v", data)
	}

	if unsub == "shadow attempt" {
		t.Error("user data must not shadow a reserved variable")
	}

	// A name published once has to keep working, so the alias resolves
	// to the same link rather than to one of its own.
	if alias != webView {
		t.Errorf("alias = %q, want the same placeholder as %q", alias, webView)
	}

	body := "Hi <a href=\"" + unsub + "\">bye</a> " + webView
	if !HasSystemSentinels(body) {
		t.Fatal("placeholders not detected")
	}

	out := SubstituteSystemLinks(body, Links{
		WebView:     "https://x/tracking/view/a",
		Unsubscribe: "https://x/tracking/unsubscribe/b",
	})

	if !strings.Contains(out, "https://x/tracking/unsubscribe/b") ||
		!strings.Contains(out, "https://x/tracking/view/a") {
		t.Errorf("substitution wrong: %s", out)
	}

	if HasSystemSentinels(out) || strings.Contains(out, "__mailyard_") {
		t.Errorf("placeholders left behind: %s", out)
	}
}

// What the campaign runner relies on when tracking is off: an empty URL
// REMOVES the placeholder. Left in, it would ship to a subscriber as an
// href of /__mailyard_unsubscribe__, which resolves against the reading
// client and goes nowhere.
func TestSystemLinksWithNoURLsAreRemoved(t *testing.T) {
	data := WithSystemVars(nil)
	body := "a " + data[VarWebView].(string) + " b " + data[VarUnsubscribe].(string) + " c"

	out := SubstituteSystemLinks(body, Links{})

	if out != "a  b  c" {
		t.Errorf("out = %q, want the placeholders gone", out)
	}

	if HasSystemSentinels(out) {
		t.Error("placeholders still present")
	}
}

// Opens and clicks are independently switchable, because senders
// object to them for different reasons: a pixel is a privacy question,
// a rewritten link changes what the recipient sees in the status bar.
func TestProcessHTMLHonoursEachSwitch(t *testing.T) {
	s := NewSigner("https://mail.example.com", "secret")
	html := `<html><body><a href="https://example.com/x">x</a></body></html>`

	cases := []struct {
		name              string
		opts              TrackOpts
		wantPixel, wantCT bool
	}{
		{"both", TrackOpts{EmailID: "9e2f6f11-cdd3-4058-86f2-29f3ad60b06a", LinkScope: "e66e7a4d-9e6c-4884-869a-cf9ffcf22181", Opens: true, Clicks: true}, true, true},
		{"opens only", TrackOpts{EmailID: "9e2f6f11-cdd3-4058-86f2-29f3ad60b06a", LinkScope: "e66e7a4d-9e6c-4884-869a-cf9ffcf22181", Opens: true}, true, false},
		{"clicks only", TrackOpts{EmailID: "9e2f6f11-cdd3-4058-86f2-29f3ad60b06a", LinkScope: "e66e7a4d-9e6c-4884-869a-cf9ffcf22181", Clicks: true}, false, true},
		{"neither", TrackOpts{EmailID: "9e2f6f11-cdd3-4058-86f2-29f3ad60b06a", LinkScope: "e66e7a4d-9e6c-4884-869a-cf9ffcf22181"}, false, false},
		// No email id means nothing to attribute a hit to, so the body
		// must come back untouched rather than carrying a dead pixel.
		{"no email id", TrackOpts{LinkScope: "e66e7a4d-9e6c-4884-869a-cf9ffcf22181", Opens: true, Clicks: true}, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, _ := s.ProcessHTML(html, c.opts)
			if got := strings.Contains(out, "/tracking/open/"); got != c.wantPixel {
				t.Errorf("pixel present = %v, want %v", got, c.wantPixel)
			}

			if got := strings.Contains(out, "/tracking/click/"); got != c.wantCT {
				t.Errorf("click redirect present = %v, want %v", got, c.wantCT)
			}
		})
	}
}

// The link hash is scoped, so the same URL in two campaigns is two
// tallies and the same URL across a project's transactional mail is
// one. Getting this wrong merges unrelated counts.
func TestLinkHashIsScoped(t *testing.T) {
	url := "https://example.com/deal"
	if HashLink("camp-1", url) == HashLink("camp-2", url) {
		t.Error("the same URL in two campaigns hashed alike, so their clicks would merge")
	}

	// Both sides are deliberately the same call: what is being asserted is
	// that the hash is DETERMINISTIC, so a salt or a map iteration
	// creeping in fails here.
	//nolint:staticcheck // SA4000: comparing identical calls is the point
	if HashLink("proj-1", url) != HashLink("proj-1", url) {
		t.Error("the same URL in one scope hashed differently")
	}
}

// A link minted under a previous key is still honoured, and a signer
// without that key refuses it.
func TestAPreviousKeyStillVerifies(t *testing.T) {
	old := NewSigner("https://m.example.com", "old-secret-old-secret-old-secret")
	moved := NewSigner("https://m.example.com", "new-secret-new-secret-new-secret", "old-secret-old-secret-old-secret")
	stranger := NewSigner("https://m.example.com", "new-secret-new-secret-new-secret")

	tok := strings.TrimPrefix(old.UnsubscribeURL("msg-1"), "https://m.example.com/tracking/unsubscribe/")
	if id, err := moved.VerifyUnsubscribeToken(tok); err != nil || id != "msg-1" {
		t.Errorf("moved signer refused the old token: %q, %v", id, err)
	}

	if _, err := stranger.VerifyUnsubscribeToken(tok); err == nil {
		t.Error("a signer without the previous key accepted the old token")
	}

	sig := strings.TrimPrefix(old.OpenURL("msg-1"), "https://m.example.com/tracking/open/msg-1.gif?sig=")
	if !moved.VerifyOpen("msg-1", sig) || stranger.VerifyOpen("msg-1", sig) {
		t.Error("open signature under the previous key: moved must accept, stranger must refuse")
	}

	// New links are minted under the new key only.
	fresh := strings.TrimPrefix(moved.UnsubscribeURL("msg-2"), "https://m.example.com/tracking/unsubscribe/")
	if _, err := old.VerifyUnsubscribeToken(fresh); err == nil {
		t.Error("the old signer accepted a token minted under the new key")
	}
}

// A retired key verifies both kinds of unsubscribe link and nothing
// else, and never signs.
func TestARetiredKeyVerifiesUnsubscribeLinksOnly(t *testing.T) {
	const base = "https://m.example.com"
	old := NewSigner(base, "old-secret-old-secret-old-secret")
	now := NewSigner(base, "new-secret-new-secret-new-secret")
	now.Retire("old-secret-old-secret-old-secret")

	unsub := strings.TrimPrefix(old.UnsubscribeURL("msg-1"), base+"/tracking/unsubscribe/")
	if id, err := now.VerifyUnsubscribeToken(unsub); err != nil || id != "msg-1" {
		t.Errorf("campaign unsubscribe under the retired key: %q, %v", id, err)
	}

	list := strings.TrimPrefix(old.ListUnsubscribeURL("list-1", "a@example.com"), base+"/tracking/unsubscribe/")
	if l, e, err := now.VerifyListUnsubscribeToken(list); err != nil || l != "list-1" || e != "a@example.com" {
		t.Errorf("list unsubscribe under the retired key: %q %q, %v", l, e, err)
	}

	view := strings.TrimPrefix(old.WebViewURL("msg-1"), base+"/tracking/view/")
	if _, err := now.VerifyWebViewToken(view); err == nil {
		t.Error("a retired key opened a web view link")
	}

	sig := strings.TrimPrefix(old.OpenURL("msg-1"), base+"/tracking/open/msg-1.gif?sig=")
	if now.VerifyOpen("msg-1", sig) {
		t.Error("a retired key verified an open")
	}

	if strings.Contains(now.UnsubscribeURL("msg-2"), old.sign("unsub:msg-2")) {
		t.Error("a retired key signed a new link")
	}
}

// The stored link is the one a browser would follow, and the markup
// around it is left exactly as it was.
func TestProcessHTMLKeepsTheAddress(t *testing.T) {
	s := NewSigner("https://mail.example.com", "secret")
	for _, tc := range []struct{ body, link string }{
		{`<a href="https://x.test/it's?q=1">A</a>`, "https://x.test/it's?q=1"},
		{`<a href='https://x.test/?q="a"'>A</a>`, `https://x.test/?q="a"`},
		{`<a href="https://x.test/?a=1&copy=2&reg=3&section=4&lt=5">A</a>`, "https://x.test/?a=1&copy=2&reg=3&section=4&lt=5"},
		{`<a href="https://x.test/?a=1&amp;copy=2">A</a>`, "https://x.test/?a=1&copy=2"},
		{"<A class=\"b\"\n  title='a > b' HREF = \"https://x.test/\">A</A>", "https://x.test/"},
		{"<a href=\" https://x.test/a\n/b \">A</a>", "https://x.test/a/b"},
		{`<a title='href="https://no.test/"' href="https://x.test/">A</a>`, "https://x.test/"},
		{`<a data-href="https://no.test/" href="https://x.test/">A</a>`, "https://x.test/"},
		{`<!--[if mso]><v:roundrect href="https://x.test/"><![endif]-->`, "https://x.test/"},
		{`<map><area shape="rect" href="https://x.test/"></map>`, "https://x.test/"},

		// Not a link a reader clicks, or not one our redirect can serve.
		{`<link rel="stylesheet" href="https://fonts.test/css?family=A">`, ""},
		{`<base href="https://x.test/">`, ""},
		{`<p>write href="https://x.test/" yourself</p>`, ""},
		{`<abbr href="https://x.test/">A</abbr>`, ""},
		{`<a href="https://x.test/50%-off">A</a>`, ""},
		{`<a href="https:///nowhere">A</a>`, ""},
		{`<a href="mailto:a@x.test">A</a>`, ""},
	} {
		out, links := s.ProcessHTML(tc.body, TrackOpts{EmailID: "m", LinkScope: "c", Clicks: true})
		if tc.link == "" {
			if out != tc.body || len(links) != 0 {
				t.Errorf("%s: rewritten to %s with %v", tc.body, out, links)
			}

			continue
		}

		if len(links) != 1 || links[0].URL != tc.link {
			t.Errorf("%s: links %v, want %q", tc.body, links, tc.link)

			continue
		}

		// Everything but the address itself survives, quotes included.
		before, after, found := strings.Cut(out, s.ClickURL("m", links[0].Hash))
		if !found || !strings.HasPrefix(tc.body, before) || !strings.HasSuffix(tc.body, after) {
			t.Errorf("%s: became %s", tc.body, out)
		}

		if q := before[len(before)-1]; q != after[0] || (q != '"' && q != '\'') {
			t.Errorf("%s: the value lost its quotes: %s", tc.body, out)
		}
	}
}
