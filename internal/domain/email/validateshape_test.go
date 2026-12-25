// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package email

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/env"
)

// ValidateShape is what the sandbox path runs, so it has to hold the
// line the full Validate holds on a header a caller controls - and it
// needs no store, which is what lets it run there at all.
func TestValidateShapeRefusesAForgedHeaderWithoutAStore(t *testing.T) {
	s := &Service{Sending: env.SendingConfig{MaxRecipients: 2}}
	good := func() *SendRequest {
		return &SendRequest{From: "a@example.com", To: []string{"b@example.com"}, Subject: "s", Text: "t"}
	}

	if err := s.ValidateShape(good()); err != nil {
		t.Fatalf("a plain request: %v", err)
	}

	for name, mutate := range map[string]func(*SendRequest){
		"list_unsubscribe_url":    func(r *SendRequest) { r.ListUnsubscribeURL = "https://x/\r\nBcc: e@evil.test" },
		"list_unsubscribe_mailto": func(r *SendRequest) { r.ListUnsubscribeMailto = "u@x\r\nBcc: e@evil.test" },
		"custom header":           func(r *SendRequest) { r.Headers = map[string]string{"X-A": "1\r\nBcc: e@evil.test"} },
		"from":                    func(r *SendRequest) { r.From = "a@example.com (x\r\nBcc: e@evil.test)" },
		"reply_to":                func(r *SendRequest) { r.ReplyTo = "a@example.com (x\r\nBcc: e@evil.test)" },
		"reply_to not an address": func(r *SendRequest) { r.ReplyTo = "not an address" },
		"reply-to as a header":    func(r *SendRequest) { r.Headers = map[string]string{"Reply-To": "e@evil.test"} },
		"our email id header":     func(r *SendRequest) { r.Headers = map[string]string{"X-Mailyard-Email-Id": "x"} },
		"recipient ceiling":       func(r *SendRequest) { r.To = []string{"a@x.test", "b@x.test", "c@x.test"} },
		"recipient not one path":  func(r *SendRequest) { r.To = []string{`"v@evil.test> NOTIFY=SUCCESS X"@b.test`} },
		"from not one path":       func(r *SendRequest) { r.From = `"a> envid=q"@example.com` },
	} {
		r := good()
		mutate(r)
		err := s.ValidateShape(r)
		if _, ok := errors.AsType[*RequestError](err); !ok {
			t.Errorf("%s: got %v, want a request error", name, err)
		}
	}
}

// Reply-To has a field of its own, so the header is refused with a
// pointer to it rather than a flat no, and the field itself takes a
// display name the way From does.
func TestReplyToIsAFieldNotAHeader(t *testing.T) {
	s := &Service{Sending: env.SendingConfig{MaxRecipients: 2}}
	r := &SendRequest{From: "a@example.com", To: []string{"b@example.com"}, Subject: "s", Text: "t",
		Headers: map[string]string{"reply-to": "c@example.com"}}
	err := s.ValidateShape(r)
	if err == nil || !strings.Contains(err.Error(), "use reply_to") {
		t.Fatalf("a Reply-To header: got %v, want a refusal naming reply_to", err)
	}

	r = &SendRequest{From: "a@example.com", To: []string{"b@example.com"}, Subject: "s", Text: "t",
		ReplyTo: "Support <help@example.com>"}
	if err := s.ValidateShape(r); err != nil {
		t.Fatalf("a named reply_to: %v", err)
	}

	if got := withDisplayRecipients(r)[HeaderReplyTo]; got != r.ReplyTo {
		t.Fatalf("reply_to rides in the header map as %q, want %q", got, r.ReplyTo)
	}
}

// A waiting message holds its daily partition, so a send_at past the
// horizon is refused and one inside it is not.
func TestSendAtHasAHorizon(t *testing.T) {
	s := &Service{Sending: env.SendingConfig{MaxRecipients: 2}}
	at := func(ahead time.Duration) error {
		return s.ValidateShape(&SendRequest{From: "a@example.com", To: []string{"b@example.com"},
			Subject: "s", Text: "t", SendAt: new(time.Now().UTC().Add(ahead))})
	}

	if err := at(maxScheduleAhead - time.Hour); err != nil {
		t.Errorf("inside the horizon: %v", err)
	}

	err := at(maxScheduleAhead + time.Hour)
	if _, ok := errors.AsType[*RequestError](err); !ok || !strings.Contains(err.Error(), "90 days") {
		t.Errorf("past the horizon: got %v, want a request error naming 90 days", err)
	}
}
