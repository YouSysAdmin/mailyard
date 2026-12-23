// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relayagent

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

// claimAnswer is a platform's answer handing over one message of size
// bytes.
func claimAnswer(t *testing.T, size int) []byte {
	t.Helper()

	body, err := json.Marshal(claimRes{Messages: []ClaimedMessage{{
		ID: "email-1", EnvelopeFrom: "a@x.test", Recipients: []string{"b@y.test"},
		RawB64: base64.StdEncoding.EncodeToString(make([]byte, size)),
	}}})
	if err != nil {
		t.Fatal(err)
	}

	return body
}

// claimOver claims from a platform whose handler is serve, over links
// made in memory.
func claimOver(t *testing.T, serve http.HandlerFunc) ([]ClaimedMessage, error) {
	t.Helper()

	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &http.Server{Handler: serve}
	go func() { _ = srv.Serve(ln) }()

	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		ln.conns <- server

		return client, nil
	}}

	old := http.DefaultTransport
	http.DefaultTransport = tr
	t.Cleanup(func() {
		http.DefaultTransport = old
		tr.CloseIdleConnections()
		_ = srv.Close()
		time.Sleep(2 * time.Hour)
	})

	return (&Control{BaseURL: "http://platform.test"}).Claim(t.Context(), "node-1", "secret", 8, claimWait, nil)
}

// A claim carries whole messages, attachments included, and one over a
// megabyte has to arrive like any other: the platform hands the same
// message out again until the node takes it, ahead of everything newer.
func TestAClaimCarriesALargeMessage(t *testing.T) {
	const size = 3 << 20

	body := claimAnswer(t, size)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(ts.Close)

	msgs, err := (&Control{BaseURL: ts.URL}).Claim(t.Context(), "node-1", "secret", 8, 0, nil)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}

	if len(msgs) != 1 || base64.StdEncoding.DecodedLen(len(msgs[0].RawB64)) < size {
		t.Fatalf("claimed %d messages, want the one of %d bytes", len(msgs), size)
	}
}

// A batch on a slow link takes minutes and moves the whole time. Cut at
// a fixed deadline it is asked for again and cut again, for good.
func TestALargeClaimOnASlowLinkFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		body := claimAnswer(t, 15<<20)
		started := time.Now()
		msgs, err := claimOver(t, func(w http.ResponseWriter, _ *http.Request) {
			// Parked almost to the end of the wait, then about 100 KiB
			// a second.
			time.Sleep(claimWait - time.Second)
			for left := body; len(left) > 0; {
				n := min(len(left), 100<<10)
				if _, err := w.Write(left[:n]); err != nil {
					return
				}

				left = left[n:]
				time.Sleep(time.Second)
			}
		})
		if err != nil || len(msgs) != 1 {
			t.Fatalf("after %s: %d messages, %v", time.Since(started), len(msgs), err)
		}
	})
}

// A link that stopped moving is given up on, so the node asks again.
func TestAStalledClaimIsCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		_, err := claimOver(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"messages":[`))
			_ = http.NewResponseController(w).Flush()
			select {
			case <-time.After(time.Hour):
			case <-r.Context().Done():
			}
		})
		if err == nil {
			t.Fatal("a claim that never finished succeeded")
		}

		if took := time.Since(started); took > claimWait+2*time.Minute {
			t.Errorf("gave up after %s", took)
		}
	})
}
