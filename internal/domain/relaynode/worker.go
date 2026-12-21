// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package relaynode

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"sync"
	"time"
)

// WorkerIdentity is the delivery worker's side of the relay
// transport: our client certificate, and the authority a node's
// certificate is checked against.
//
// One identity shared by every worker, deliberately. A node narrows
// inbound peers to this name, so what it authenticates is "a Mailyard
// delivery worker" - which is the only question it has to answer.
// Per-worker identities would mean re-enrolling every node whenever a
// worker was added.
type WorkerIdentity struct {
	Authority *Authority

	mu     sync.Mutex
	pair   *tls.Certificate
	roots  *x509.CertPool
	issued map[string][sha256.Size]byte
	loaded time.Time

	// recheckedAt is when the issued set was last re-read on a miss.
	recheckedAt time.Time
}

// reloadAfter bounds how long a loaded pair is reused.
//
// The certificate is renewed by Authority.Client when it nears
// expiry, but a worker that cached it at boot would keep presenting
// the old one until restarted. Ten minutes is far shorter than the
// renewal window and costs one query.
const reloadAfter = 10 * time.Minute

// recheckAfter paces re-reading the issued set when a node presents a
// certificate the cached set does not hold. A node enrolled since the
// last load is admitted on its first dial rather than ten minutes later,
// and a removed one costs at most one query this often.
const recheckAfter = 5 * time.Second

// WorkerTLS builds the config for dialling one node.
//
// ServerName is the node's host, so the node's certificate is checked
// against the name we actually dialled, and the leaf must be the one on
// record for nodeID, so a certificate issued to another node is refused
// even where its name would verify.
func (w *WorkerIdentity) WorkerTLS(ctx context.Context, nodeID, host string) (*tls.Config, error) {
	pair, roots, issued, err := w.load(ctx)
	if err != nil {
		return nil, err
	}

	return &tls.Config{
		Certificates: []tls.Certificate{*pair},
		RootCAs:      roots,
		ServerName:   host,
		// TLS 1.3 on a link whose only participants are our own
		// processes. There is nothing old to be compatible with.
		MinVersion: tls.VersionTLS13,
		// Runs AFTER the chain and the name were verified, and asks the
		// one thing those cannot: is this the certificate on the
		// authority's record for THIS node. A removed node keeps a leaf
		// that verifies for up to 90 days, and this is what makes
		// removal mean something before then - see Authority.Issued.
		//
		// VerifyConnection, not VerifyPeerCertificate: the latter is
		// skipped on a resumed session.
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("relay node presented no certificate")
			}

			sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if issued[nodeID] == sum || w.issuedNow(ctx, nodeID, sum) {
				return nil
			}

			return errors.New("relay node certificate is not the one on the authority's record for this node")
		},
	}, nil
}

// issuedNow re-reads the authority's record for a certificate the
// cached set missed, at most once per recheckAfter.
func (w *WorkerIdentity) issuedNow(ctx context.Context, nodeID string, sum [sha256.Size]byte) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.issued[nodeID] == sum {
		return true
	}

	if w.Authority == nil || time.Since(w.recheckedAt) < recheckAfter {
		return false
	}

	w.recheckedAt = time.Now()
	issued, err := w.Authority.Issued(ctx)
	if err != nil {
		return false
	}

	w.issued = issued

	return issued[nodeID] == sum
}

// Renew reissues the shared worker pair when it nears expiry, for the
// scheduled job.
//
// Authority.Client is reached only from a dial, so an installation
// whose relay nodes carry no outbound mail lets the pair expire in
// place. No handshake fails over it, because none is attempted - but
// the expiry sweep then mails the platform admins about a certificate
// they have no way to renew. Whether anything is issued stays Client's
// decision, so this does nothing outside the renewal window.
func (w *WorkerIdentity) Renew(ctx context.Context) error {
	if w.Authority == nil {
		return nil
	}

	if _, err := w.Authority.Client(ctx); err != nil {
		return err
	}

	// Drop the loaded pair so the next dial presents what was just
	// issued instead of waiting out the reload interval.
	w.mu.Lock()
	w.loaded = time.Time{}
	w.mu.Unlock()

	return nil
}

func (w *WorkerIdentity) load(ctx context.Context) (*tls.Certificate, *x509.CertPool, map[string][sha256.Size]byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pair != nil && time.Since(w.loaded) < reloadAfter {
		return w.pair, w.roots, w.issued, nil
	}

	if w.Authority == nil {
		return nil, nil, nil, errors.New("relay nodes are not configured on this process")
	}

	client, err := w.Authority.Client(ctx)
	if err != nil {
		return nil, nil, nil, err
	}

	pair, err := tls.X509KeyPair([]byte(client.CertPEM), []byte(client.KeyPEM))
	if err != nil {
		return nil, nil, nil, err
	}

	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM([]byte(client.CAPEM)) {
		return nil, nil, nil, errors.New("relay ca bundle did not parse")
	}

	issued, err := w.Authority.Issued(ctx)
	if err != nil {
		return nil, nil, nil, err
	}

	w.pair, w.roots, w.issued, w.loaded = &pair, roots, issued, time.Now()

	return w.pair, w.roots, w.issued, nil
}
