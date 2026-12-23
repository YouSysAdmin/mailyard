// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relayagent

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

// pipeListener serves connections made in memory, so a slow link can be
// played on the synctest clock.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	close(l.done)

	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// forwardOver sends one message of size bytes to a platform that runs
// read on the request body before it answers.
func forwardOver(t *testing.T, size int, read func(io.Reader)) error {
	t.Helper()

	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		read(r.Body)
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	})}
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

		// Let the handler and the server's linger on a cut connection
		// end inside the bubble.
		time.Sleep(2 * time.Hour)
	})

	_, err := (&Control{BaseURL: "http://platform.test"}).Inbound(t.Context(), "node-1", "secret",
		InboundMessage{EnvelopeFrom: "a@far.test", EnvelopeTo: []string{"b@x.test"}, Raw: make([]byte, size)})

	return err
}

// A large message on a slow link takes minutes, and the bytes keep
// moving the whole time. Cut at a fixed half minute it is never
// forwarded, and the node gives it up after answering 250 for it.
func TestALargeForwardOnASlowLinkFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		err := forwardOver(t, 15<<20, func(r io.Reader) {
			// About 200 KiB a second.
			for {
				if _, err := io.CopyN(io.Discard, r, 200<<10); err != nil {
					return
				}

				time.Sleep(time.Second)
			}
		})
		if err != nil {
			t.Fatalf("after %s: %v", time.Since(started), err)
		}
	})
}

// A link that stopped moving is given up on, since the messages behind
// this one are waiting for it.
func TestAStalledForwardIsCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		err := forwardOver(t, 15<<20, func(io.Reader) { time.Sleep(time.Hour) })
		if err == nil {
			t.Fatal("a forward nobody read succeeded")
		}

		if took := time.Since(started); took > 2*time.Minute {
			t.Errorf("gave up after %s", took)
		}
	})
}
