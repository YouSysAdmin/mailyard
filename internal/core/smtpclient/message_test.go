// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package smtpclient

import (
	"encoding/base64"
	"strings"
	"testing"
)

// A line break in an address or a custom header must not become a
// second header. Validation refuses it upstream - this pins the last
// writer, which is what a value reaching it some other way meets.
func TestBuildNeverEmitsAnInjectedHeader(t *testing.T) {
	m := &Message{
		From:    "you@example.com (x\r\nBcc: harvest@evil.test)",
		To:      []string{"a@example.com\nBcc: b@evil.test"},
		Subject: "s",
		Text:    "body",
		Headers: map[string]string{"X-Custom\r\nBcc": "v\r\nReply-To: c@evil.test"},
		// Caller-supplied values the builder writes as headers itself.
		ListUnsubscribeURL:    "https://x/\r\nBcc: d@evil.test",
		ListUnsubscribeMailto: "u@x.test\r\nBcc: e@evil.test",
		MessageID:             "id@x.test>\r\nBcc: f@evil.test",
		EmailID:               "0195\r\nBcc: g@evil.test",
	}
	raw := build(t, m)
	for _, bad := range []string{"\r\nBcc:", "\nBcc:", "\r\nReply-To:"} {
		if strings.Contains(raw, bad) {
			t.Fatalf("injected header %q survived Build:\n%s", bad, raw)
		}
	}
}

// The envelope is delivery, the header is display. A Bcc recipient is
// an RCPT TO the client left out of its headers, and rebuilding To from
// the envelope printed it for every other recipient.
func TestBuildKeepsTheClientsToHeaderOverTheEnvelope(t *testing.T) {
	m := &Message{
		From:     "you@example.com",
		To:       []string{"a@example.com", "hidden@example.com"},
		HeaderTo: "a@example.com",
		Cc:       "c@example.com",
		Subject:  "s",
		Text:     "body",
	}
	raw := build(t, m)
	if strings.Contains(raw, "hidden@example.com") {
		t.Fatalf("a Bcc recipient was printed in the headers:\n%s", raw)
	}

	if !strings.Contains(raw, "To: a@example.com\r\n") || !strings.Contains(raw, "Cc: c@example.com\r\n") {
		t.Fatalf("client To/Cc headers were not written:\n%s", raw)
	}
}

// Reply-To is a field, not a custom header, so it is written by the
// builder once and passes through headerSafe like every other address.
func TestBuildWritesReplyToOnceAndSafely(t *testing.T) {
	m := &Message{
		From:    "noreply@example.com",
		To:      []string{"a@example.com"},
		ReplyTo: "Support <help@example.com>\r\nBcc: e@evil.test",
		Subject: "s",
		Text:    "body",
	}
	raw := build(t, m)
	if strings.Count(raw, "Reply-To:") != 1 {
		t.Fatalf("Reply-To written %d times:\n%s", strings.Count(raw, "Reply-To:"), raw)
	}

	if strings.Contains(raw, "\r\nBcc:") {
		t.Fatalf("a line break in Reply-To became a header:\n%s", raw)
	}

	m.ReplyTo = ""
	if strings.Contains(build(t, m), "Reply-To") {
		t.Fatal("an empty ReplyTo wrote a header")
	}
}

// An embedded image is an inline part under a Content-ID, which is what
// the cid: URL in the body names. A file without one stays an ordinary
// attachment, exactly as before.
func TestBuildWritesAnEmbeddedPartUnderItsContentID(t *testing.T) {
	m := &Message{
		From:    "you@example.com",
		To:      []string{"a@example.com"},
		Subject: "s",
		HTML:    `<img src="cid:logo">`,
		Attachments: []Attachment{
			{Filename: "logo.png", ContentType: "image/png", Content: "UE5H", ContentID: "logo"},
			{Filename: "rows.csv", ContentType: "text/csv", Content: "YSxi"},
		},
	}
	raw := build(t, m)
	for _, want := range []string{
		"Content-Type: multipart/mixed;",
		"Content-Type: multipart/related;",
		"Content-ID: <logo>\r\n",
		"Content-Disposition: inline; filename=logo.png",
		"Content-Disposition: attachment; filename=rows.csv",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("Build output lacks %q:\n%s", want, raw)
		}
	}

	if strings.Count(raw, "Content-ID:") != 1 {
		t.Errorf("a part without a ContentID must not get one:\n%s", raw)
	}

	// The embedded part sits inside the related container with the
	// body, the file outside it: related opens before the image and
	// closes before the csv.
	related := strings.Index(raw, "multipart/related")
	logo := strings.Index(raw, "Content-ID: <logo>")
	csv := strings.Index(raw, "filename=rows.csv")
	if !(related < logo && logo < csv) {
		t.Errorf("parts are out of order, want related < logo < csv:\n%s", raw)
	}

	// A malformed id cannot end the token early.
	m.Attachments = []Attachment{{Filename: "x.png", ContentType: "image/png", Content: "UE5H", ContentID: "ab>c d"}}
	if raw := build(t, m); !strings.Contains(raw, "Content-ID: <abcd>\r\n") {
		t.Errorf("Content-ID was not sanitised:\n%s", raw)
	}
}

// An attachment type carrying a parameter keeps it on the wire, and
// a type that does not parse is refused up front.
func TestAttachmentContentTypeParametersSurvive(t *testing.T) {
	msg := &Message{
		From: "s@example.com", To: []string{"r@example.com"}, Subject: "s", Text: "t",
		Attachments: []Attachment{{
			Filename: "a.txt", ContentType: "text/plain; charset=utf-8",
			Content: base64.StdEncoding.EncodeToString([]byte("hello")),
		}},
	}
	raw := build(t, msg)
	if !strings.Contains(raw, "Content-Type: text/plain; charset=utf-8; name=a.txt") {
		t.Errorf("attachment content type lost its parameter:\n%s", raw)
	}

	if strings.Contains(raw, "Content-Type: \r\n") {
		t.Errorf("an empty Content-Type went out:\n%s", raw)
	}

	err := ValidateAttachments([]Attachment{{Filename: "a.txt", ContentType: "not a type", Content: "aGk="}}, 1<<20, 1<<20)
	if err == nil {
		t.Error("an unparseable content type was accepted")
	}
}

// build renders the message or fails the test, for the cases where
// nothing about the message can make Build refuse.
func build(t *testing.T, m *Message) string {
	t.Helper()
	raw, err := m.Build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}

	return string(raw)
}

// A CR on its own is a line end to some receivers, and the DATA writer
// stuffs a dot only after an LF. No body leaves with one.
func TestBuildLeavesNoBareLineEnd(t *testing.T) {
	const smuggled = "before\r.\rMAIL FROM:<x@y.test>\r.\r\nlf\nend\r"
	for name, m := range map[string]*Message{
		"text":      {Text: smuggled},
		"html":      {HTML: smuggled},
		"both":      {Text: smuggled, HTML: smuggled},
		"non-ascii": {Text: smuggled + "\u00e9"},
	} {
		m.From, m.To, m.Subject = "a@example.com", []string{"b@example.com"}, "s"
		rest := strings.ReplaceAll(build(t, m), "\r\n", "")
		if strings.ContainsAny(rest, "\r\n") {
			t.Errorf("%s: a bare CR or LF in %q", name, rest)
		}
	}
}
