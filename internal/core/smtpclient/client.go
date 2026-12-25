// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package smtpclient is the outbound SMTP transport: hand-built MIME
// messages delivered over plain, STARTTLS, or implicit-TLS
// connections. It is deliberately crypto-free and model-free - the
// caller passes a plain ServerConfig with the password already
// decrypted.
package smtpclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/safedial"
)

// Encryption modes for ServerConfig.Encryption.
const (
	EncryptionNone     = "none"
	EncryptionSTARTTLS = "starttls"
	EncryptionSSL      = "ssl"
)

// ServerConfig is everything needed to reach one SMTP server.
type ServerConfig struct {
	Host       string
	Port       int
	Username   string
	Password   string
	Encryption string

	// TLS overrides the connection's TLS settings.
	//
	// Set for a relay node, where the transport IS the
	// authentication: the config carries our client certificate and
	// the private CA to verify the node against, and Username stays
	// empty so no AUTH is attempted. Nil everywhere else, which keeps
	// the ordinary dial exactly as it was.
	TLS *tls.Config

	// GuardPrivate refuses a Host that resolves to loopback, RFC 1918
	// or other reserved space, the way safedial does for webhooks. Set
	// for a server a PROJECT configured: host and port are a tenant's
	// choice, and without the guard the "test connection" button is a
	// port scanner of the deployment's own network, with the peer's
	// banner in the answer. Zero for the shared pool and relay nodes,
	// which an operator placed and which often ARE on this network.
	GuardPrivate bool

	// ConversationTimeout bounds the whole conversation, connect to
	// QUIT. IdleTimeout alone does not, since every byte resets it.
	// Zero leaves only the caller's context.
	ConversationTimeout time.Duration
}

func (c ServerConfig) addr() string { return fmt.Sprintf("%s:%d", c.Host, c.Port) }

func (c ServerConfig) auth() smtp.Auth {
	if c.Username == "" {
		return nil
	}

	return smtp.PlainAuth("", c.Username, c.Password, c.Host)
}

// SendError carries structured information about an SMTP failure so
// callers can distinguish a permanent recipient rejection (5xx at
// RCPT TO) from a transient error worth retrying. Error() preserves
// the original human-readable string.
type SendError struct {
	Stage     string // "RCPT TO", "MAIL FROM", "DATA", ...
	Recipient string // bare recipient address, set for RCPT TO failures
	Code      int    // SMTP reply code (e.g. 550), 0 when not an SMTP reply
	Msg       string // server reply text, incl. enhanced status code
	Err       error
}

// Permanent reports whether the failure is a permanent (5xx) SMTP
// rejection.
func (e *SendError) Permanent() bool { return e.Code >= 500 && e.Code < 600 }

// RejectedRecipient is the address the server refused, empty when it
// refused the message without naming one.
//
// ONLY at the RCPT TO stage, and that rule lives here rather than at the
// caller because it is a fact about SMTP. Recipient is filled on every
// stage for the error message, and on MAIL FROM it holds the SENDER - so
// acting on it there would record a bounce against, and suppress, the
// project's own sender or bounce address the first time a server answers
// 5xx to the envelope. The suppression list doubles as an inbound
// blocklist, so that mistake is not confined to sending.
//
// The rule lives here so no caller has to remember an SMTP stage name to
// use the result safely.
func (e *SendError) RejectedRecipient() string {
	if e.Stage != "RCPT TO" {
		return ""
	}

	return e.Recipient
}

// Error renders the failure for a log or a caller.
func (e *SendError) Error() string { return e.Err.Error() }

// Unwrap returns the underlying error, for errors.Is and errors.As.
func (e *SendError) Unwrap() error { return e.Err }

// smtpReply extracts the SMTP reply code and message from an error
// returned by the net/smtp client. Returns (0, "") when err does not
// wrap a *textproto.Error (e.g. a connection-level failure).
func smtpReply(err error) (int, string) {
	if t, ok := errors.AsType[*textproto.Error](err); ok {
		return t.Code, t.Msg
	}

	return 0, ""
}

// wrapSendError turns a stage failure into a *SendError carrying the
// SMTP reply code and recipient, preserving the original error string.
func wrapSendError(stage, recipient string, err error) *SendError {
	code, msg := smtpReply(err)

	return &SendError{Stage: stage, Recipient: recipient, Code: code, Msg: msg, Err: err}
}

// TestConnection verifies that the server is reachable and, when
// credentials are configured, that authentication succeeds. It is
// bounded the way Send is.
func TestConnection(ctx context.Context, cfg ServerConfig) error {
	if cfg.ConversationTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.ConversationTimeout)
		defer cancel()
	}

	client, err := dial(ctx, cfg)
	if err != nil {
		return err
	}

	defer func() { _ = client.Close() }()

	if cfg.Username != "" {
		if err := client.Auth(cfg.auth()); err != nil {
			return classifyAuth(fmt.Errorf("smtp auth failed: %w", err))
		}
	}

	return client.Quit()
}

// Send delivers msg through the server. Returns a *SendError for
// stage failures so the caller can branch on Permanent().
//
// The conversation is bounded by ctx, by cfg.ConversationTimeout and by
// IdleTimeout - see bound.
func Send(ctx context.Context, cfg ServerConfig, msg *Message) error {
	if cfg.ConversationTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, cfg.ConversationTimeout)
		defer cancel()
	}

	client, err := dial(ctx, cfg)
	if err != nil {
		return err
	}

	defer func() { _ = client.Close() }()

	return sendViaClient(client, cfg.auth(), msg)
}

// dial opens the connection in the configured encryption mode and
// returns a ready SMTP client.
func dial(ctx context.Context, cfg ServerConfig) (*smtp.Client, error) {
	tlsConfig := cfg.TLS
	if tlsConfig == nil {
		tlsConfig = &tls.Config{ServerName: cfg.Host}
	}

	// A bounded dial. Without one a blackholed host held the caller
	// for the kernel's SYN timeout - over a minute - and the console's
	// server test, which reaches this on a request, held the request
	// with it. The address guard rides in the same dialer, after
	// resolution, so a name that resolves to a private address is
	// refused wherever it resolves - see safedial.
	dialer := safedial.Dialer(dialTimeout, !cfg.GuardPrivate)
	switch cfg.Encryption {
	case EncryptionSSL:
		raw, err := dialer.DialContext(ctx, "tcp", cfg.addr())
		if err != nil {
			return nil, fmt.Errorf("ssl dial failed: %w", err)
		}

		conn := tls.Client(bound(ctx, raw), tlsConfig)
		if err := conn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()

			return nil, classifyTLS(fmt.Errorf("ssl dial failed: %w", err))
		}

		client, err := smtp.NewClient(conn, cfg.Host)
		if err != nil {
			_ = conn.Close()

			return nil, fmt.Errorf("smtp client creation failed: %w", err)
		}

		return client, nil
	case EncryptionSTARTTLS:
		client, err := dialPlain(ctx, dialer, cfg)
		if err != nil {
			return nil, err
		}

		if err := client.StartTLS(tlsConfig); err != nil {
			_ = client.Close()

			return nil, classifyTLS(fmt.Errorf("starttls failed: %w", err))
		}

		return client, nil
	default:
		return dialPlain(ctx, dialer, cfg)
	}
}

// dialTimeout bounds the TCP connect. Fifteen seconds is generous for
// any mail exchanger that is up and well short of the kernel's own
// retry schedule.
const dialTimeout = 15 * time.Second

// dialPlain opens the TCP connection with the bounded dialer and wraps
// it in an SMTP client, which is what smtp.Dial does minus the bound.
func dialPlain(ctx context.Context, dialer *net.Dialer, cfg ServerConfig) (*smtp.Client, error) {
	raw, err := dialer.DialContext(ctx, "tcp", cfg.addr())
	if err != nil {
		return nil, fmt.Errorf("smtp dial failed: %w", err)
	}

	conn := bound(ctx, raw)
	client, err := smtp.NewClient(conn, cfg.Host)
	if err != nil {
		_ = conn.Close()

		return nil, fmt.Errorf("smtp client creation failed: %w", err)
	}

	return client, nil
}

func sendViaClient(client *smtp.Client, auth smtp.Auth, msg *Message) error {
	if auth != nil {
		if err := client.Auth(auth); err != nil {
			return classifyAuth(fmt.Errorf("smtp auth failed: %w", err))
		}
	}

	envFrom := msg.From
	if msg.EnvelopeFrom != "" {
		envFrom = msg.EnvelopeFrom
	}

	from, err := envelopePath("MAIL FROM", envFrom)
	if err != nil {
		return err
	}

	if err := client.Mail(from); err != nil {
		return wrapSendError("MAIL FROM", envFrom, fmt.Errorf("smtp mail from failed: %w", err))
	}

	// A permanent refusal of one recipient is that recipient's bounce,
	// and the message still goes to the rest. Anything else at RCPT TO -
	// a 4xx, a dropped connection - is about the attempt, and fails it
	// whole so the retry offers every recipient again.
	var refused []*SendError
	for _, addr := range msg.To {
		rcpt, err := envelopePath("RCPT TO", addr)
		if err != nil {
			return err
		}

		if err := client.Rcpt(rcpt); err != nil {
			se := wrapSendError("RCPT TO", rcpt, fmt.Errorf("smtp rcpt to failed: %w", err))
			if !se.Permanent() || len(msg.To) == 1 {
				return se
			}

			refused = append(refused, se)
		}
	}

	if len(refused) == len(msg.To) {
		return &RecipientRefusals{Refusals: refused}
	}

	raw, err := msg.Build()
	if err != nil {
		return wrapSendError("DATA", "", &PrepareError{Err: fmt.Errorf("build message: %w", err)})
	}

	if msg.Sign != nil {
		signed, serr := msg.Sign(raw)
		if serr != nil {
			// Refuse rather than fall back to sending unsigned. A
			// message that silently loses its signature reaches the
			// recipient's spam folder and nothing in the delivery log
			// explains why, which is a far worse failure than a visible
			// retry.
			return &PrepareError{Err: fmt.Errorf("signing failed: %w", serr)}
		}

		raw = signed
	}

	w, err := client.Data()
	if err != nil {
		return wrapSendError("DATA", "", fmt.Errorf("smtp data failed: %w", err))
	}

	if _, err := w.Write(raw); err != nil {
		return fmt.Errorf("smtp write failed: %w", err)
	}

	if err := w.Close(); err != nil {
		return wrapSendError("DATA", "", fmt.Errorf("smtp close failed: %w", err))
	}

	// The server holds the message once DATA is accepted, so a failed
	// QUIT is not a failed send. Returning it had the message sent
	// again, by the next server in the group or by the next attempt.
	_ = client.Quit()
	if len(refused) > 0 {
		return &RecipientRefusals{Refusals: refused, Delivered: true}
	}

	return nil
}

// FormatAddress renders a display name and an address as one RFC 5322
// mailbox, the way a From header wants it.
//
// Through mail.Address.String(), never Sprintf("%s <%s>"), because the
// name is data:
//
//   - `Faria, Inc.` produces `Faria, Inc. <a@b>`, which is two addresses
//     to a parser - the comma is the list separator - so the header is
//     either rejected or read as mail from somebody called Faria.
//   - a name with a quote or a backslash needs escaping inside the quotes.
//   - a non-ASCII name needs RFC 2047 encoding, and a raw UTF-8 byte in a
//     header is not something a receiver has to accept.
//
// An empty name returns the bare address, which is what a From header
// with nothing to say looks like.
func FormatAddress(name, addr string) string {
	name = strings.TrimSpace(name)
	addr = strings.TrimSpace(addr)
	if name == "" {
		return addr
	}

	return (&mail.Address{Name: name, Address: addr}).String()
}

// PathSafe reports whether addr can be written into MAIL FROM or RCPT
// TO as one path, exactly as it is. net/smtp refuses only CR and LF,
// so a space or an angle bracket left in a decoded local part reaches
// the wire as further ESMTP parameters or a second address. The local
// part must hold no RFC 5322 special and no whitespace or control
// character. The domain may be an address literal, so brackets and
// colons are allowed there. Non-ASCII passes for SMTPUTF8.
func PathSafe(addr string) bool {
	local, domain, ok := strings.Cut(addr, "@")
	if !ok || local == "" || domain == "" {
		return false
	}

	for _, r := range addr {
		if r < 0x21 || r == 0x7f {
			return false
		}
	}

	return !strings.ContainsAny(local, "<>()[]\\,;:\"@") && !strings.ContainsAny(domain, "<>()\\,;\"@")
}

// PathError is an envelope address that is not one SMTP path. Retrying
// cannot change the address, so it is permanent, and it names no
// recipient because no server refused anybody.
type PathError struct {
	Stage   string
	Address string
}

func (e *PathError) Error() string {
	return fmt.Sprintf("%s: %q cannot be written as one smtp path", e.Stage, e.Address)
}

// Permanent is always true, see PathError.
func (e *PathError) Permanent() bool { return true }

// RejectedRecipient is always empty, see PathError.
func (e *PathError) RejectedRecipient() string { return "" }

// envelopePath is the path written for an envelope address, refused
// when it is not PathSafe. An empty sender is the null return path.
func envelopePath(stage, raw string) (string, error) {
	addr := EnvelopeAddress(raw)
	if addr == "" && stage == "MAIL FROM" {
		return "", nil
	}

	if !PathSafe(addr) {
		return "", &PathError{Stage: stage, Address: raw}
	}

	return addr, nil
}

// EnvelopeAddress extracts the bare email from an RFC 5322 address
// like "Display Name <user@example.com>". If parsing fails the input
// is returned unchanged.
func EnvelopeAddress(from string) string {
	addr, err := mail.ParseAddress(from)
	if err != nil {
		return from
	}

	return addr.Address
}
