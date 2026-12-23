// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package inbound

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	dmodel "github.com/yousysadmin/mailyard/internal/models/domain"
	imodel "github.com/yousysadmin/mailyard/internal/models/inbound"
)

// Postgres refuses a NUL in text, so one byte anywhere in a message had
// it deferred until the sender gave up.
func TestAMessageWithANULIsStored(t *testing.T) {
	s, proj, ctx := dedupStore(t)
	svc := &Service{Inbound: s, Suppressions: &fakeSuppressions{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	d := &dmodel.Domain{ProjectID: proj, Domain: "acme.test"}

	for name, tc := range map[string]struct {
		raw, status string
	}{
		"body": {"From: a@x.test\r\nSubject: one\r\n\r\nbe\x00fore", imodel.StatusReceived},
		"encoded subject and html": {
			"From: =?utf-8?q?A=00?= <a@x.test>\r\nMessage-ID: <a=00\r\n b@x>\r\nSubject: =?utf-8?q?t=00wo?=\r\n" +
				"Content-Type: text/html\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n<p>be=00fore</p>", imodel.StatusReceived,
		},
		"attachment name": {
			"From: a@x.test\r\nSubject: three\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\n" +
				"Content-Type: application/octet-stream\r\nContent-Disposition: attachment; filename*=utf-8''a%00b.bin\r\n\r\nx\x00y\r\n--b--\r\n",
			imodel.StatusReceived,
		},
		"header nothing can read": {"not a header \x00\xff line\r\n\r\nbody", imodel.StatusFailed},
	} {
		rec, err := svc.Ingest(ctx, d, "a\x00\xffb@x.test", []string{"in\x00@acme.test"}, []byte(tc.raw), Conn{IP: "192.0.2.1"})
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		got, err := s.Get(ctx, proj, rec.ID)
		if err != nil || got == nil {
			t.Errorf("%s: not stored: %v", name, err)

			continue
		}

		if got.Status != tc.status || got.BounceAddress != "ab@x.test" || got.Recipients[0] != "in@acme.test" {
			t.Errorf("%s: status %q from %q to %q", name, got.Status, got.BounceAddress, got.Recipients)
		}

		if body := got.TextBody + got.HTMLBody; tc.status == imodel.StatusReceived &&
			!strings.Contains(body, "before") && len(got.Attachments) == 0 {
			t.Errorf("%s: body %q lost more than the NUL", name, body)
		}
	}
}
