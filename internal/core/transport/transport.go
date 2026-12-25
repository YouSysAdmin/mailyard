// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package transport is the delivery leg: how a rendered message leaves
// this installation.
//
// Everything above it - rendering, DKIM, the return path, quotas, the
// email log, failover across a group - is unchanged by which provider
// carries a message, and stays where it is. What this package abstracts
// is the last step, and it exists because that step stopped being one
// thing: an SMTP dial suits most providers and is the wrong shape for
// Amazon SES on an EC2 instance whose IAM role already grants sending.
// There, SMTP means minting credentials and storing a long-lived secret
// to reach a service the machine can already call.
//
// A provider is a file plus one line in builtin(). The registry is an
// explicit list rather than init() registration so the set of providers
// is readable in one place, and so nothing can add one invisibly.
package transport

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yousysadmin/mailyard/internal/core/smtpclient"
	ssmodel "github.com/yousysadmin/mailyard/internal/models/smtpserver"
)

// Provider ids, named in the server model, which stores them.
const (
	ProviderSMTP = ssmodel.ProviderSMTP
	ProviderSES  = ssmodel.ProviderSES
)

// Spec is what a stored server row says about reaching a provider.
//
// One struct rather than one per provider, because the FAILOVER WALK
// holds a list of candidates that may not agree on their provider and
// has to treat them uniformly. Fields no provider of a given kind reads
// are simply empty - a SES row has no host, an SMTP row has no region.
type Spec struct {
	// Provider is empty for smtp, which is how a column defaulting to
	// 'smtp' and a zero value mean the same thing.
	Provider string

	Host       string
	Port       int
	Encryption string

	// Username and Password carry whatever credential the provider
	// takes: an SMTP login, or a SES access key id and secret.
	//
	// Reusing these two rather than adding provider-specific columns is
	// deliberate. Password is already sealed at rest by core/crypto and
	// already documented as empty-in-empty-out, so a provider that
	// authenticates with a key pair needs no new sealed column and no
	// second code path for secrets.
	Username string
	Password string

	// TLS overrides the connection's TLS settings. Set for a relay node,
	// where the transport IS the authentication. Meaningless to a
	// provider that speaks HTTPS to an API.
	TLS *tls.Config

	// GuardPrivate refuses a destination inside the deployment's own
	// network - the SMTP host, or an API endpoint override. Set by
	// smtpserver.Server.Spec for a row a project owns, because its
	// host is a tenant's choice. Zero for the shared pool and for a
	// relay node, both placed by an operator, and cleared by the
	// operator's sending.allow_private_smtp_targets.
	GuardPrivate bool

	// ConversationTimeout bounds one SMTP conversation end to end. Set
	// for a row a project owns, by delivery and by the connection test
	// alike, zero elsewhere.
	ConversationTimeout time.Duration

	// AmbientCredentials lets a provider with no key on the row sign
	// with this machine's own credentials - an instance role or the
	// environment. Those belong to the operator, so only the shared
	// pool and the project platform mail is sent through get it.
	AmbientCredentials bool

	// Options are the provider's non-secret settings, from the row's
	// provider_config column: a SES region, a configuration set name.
	//
	// Plain rather than sealed, so the console can show a region without
	// the encryption key - the same split cert_pem and data already use
	// in the certificates table.
	Options map[string]string
}

// Option reads one option, empty when absent.
func (s Spec) Option(key string) string {
	if s.Options == nil {
		return ""
	}

	return s.Options[key]
}

// SpecFor says how to reach a server row, and is the one place that
// answers it.
//
// Everything a transport needs and nothing about the row it does not: no
// project, no group, no status. The TLS override is resolved by the
// caller, because for a relay node it needs a certificate this package
// cannot reach.
//
// GuardPrivate is decided HERE, from tenancy, because this is the one
// place a row becomes a dial target: every project row gets the guard,
// a relay node included, since its host is whatever a member typed or
// a project API key enrolled. A shared server (no ProjectID -
// resolveShared hands back the embedded value), shared pool nodes
// included, was placed by the operator and frequently sits on this
// very network, so it does not. The operator's global override is
// applied by the caller, which is where the config is.
func SpecFor(s *ssmodel.Server, nodeTLS *tls.Config) Spec {
	return Spec{
		Provider:     s.Provider,
		Host:         s.Host,
		Port:         s.Port,
		Username:     s.Username,
		Password:     s.Password,
		Encryption:   s.Encryption,
		TLS:          nodeTLS,
		Options:      s.ProviderConfig,
		GuardPrivate: s.ProjectID != "",

		// The shared pool is the operator's own. A project row gets it
		// only from a caller that knows it is the platform mail project.
		AmbientCredentials: s.ProjectID == "",
	}
}

// provider returns the id to dispatch on, treating empty as smtp.
func (s Spec) provider() string {
	if s.Provider == "" {
		return ProviderSMTP
	}

	return s.Provider
}

// Transport delivers messages through one provider.
type Transport interface {
	// Send delivers one message.
	//
	// An error implementing Failure is classified by the caller.
	// Anything else is treated as transient, which is the safe default:
	// a message retried once too often is recoverable, one failed
	// permanently on an error nobody classified is not.
	Send(ctx context.Context, msg *smtpclient.Message) error

	// Test proves the credentials and reachability without sending, so
	// the console button costs nothing and reaches nobody.
	Test(ctx context.Context) error
}

// The delivery errors are found with errors.As, so a broken method set
// would silently classify them as transient. These make it a build error.
var (
	_ Failure     = (*smtpclient.SendError)(nil)
	_ Refusals    = (*smtpclient.RecipientRefusals)(nil)
	_ ServerFault = (*smtpclient.ConfigError)(nil)
	_ Failure     = (*sesFailure)(nil)
	_ ServerFault = (*sesFailure)(nil)
)

// Failure is a delivery error that knows whether it is worth retrying.
//
// An interface rather than a concrete type, because the two things that
// answer it answer for genuinely different reasons and one of them must
// not pretend to be the other. An SMTP server replies with a three digit
// code at a named stage - SES raises a typed exception and never names a
// recipient. Fabricating an SMTP code for SES would put a number in the
// bounce log that no server ever said.
type Failure interface {
	error

	// Permanent reports that retrying cannot help. The message is
	// failed and, when a recipient is named, a bounce is recorded.
	Permanent() bool

	// RejectedRecipient is the address the provider refused, and is
	// empty unless the provider genuinely named one.
	//
	// Load-bearing emptiness. A recipient here is suppressed for every
	// future send, so a provider that refused the message as a whole
	// must not offer the first address as though it were the cause -
	// that suppresses somebody on no evidence, and the suppression list
	// doubles as an inbound blocklist.
	RejectedRecipient() string
}

// Refusals is a delivery on which the provider refused some recipients
// by name, each with its own reply. Optional, checked before Failure.
// Accepted says whether anybody else took the message - then it was
// sent, and only the refused addresses bounced. Each entry of Refused
// is a Failure naming one recipient.
//
// SES never produces one: it takes or refuses the message whole.
type Refusals interface {
	error
	Accepted() bool
	Refused() []error
}

// ServerFault is a delivery error caused by the server's own settings -
// a refused login, a certificate that does not verify - and not by the
// message. Optional, checked beside Failure: such an error is never
// permanent for the message, since another server can still carry it,
// but the server that raised it is out of rotation until it is fixed.
type ServerFault interface {
	error
	ServerFault() bool
}

// AboutMessage reports whether err is about the message or one of its
// recipients: a provider's reply to them, or a message that could not be
// built. Everything else is about reaching the server or about its
// settings, and its text may name the server's address, host name or
// account. The default is false, so an error nobody classified is
// treated as naming one.
func AboutMessage(err error) bool {
	if _, ok := errors.AsType[Refusals](err); ok {
		return true
	}

	if _, ok := errors.AsType[*smtpclient.PathError](err); ok {
		return true
	}

	if _, ok := errors.AsType[*smtpclient.PrepareError](err); ok {
		return true
	}

	// A reply code means the server answered an envelope or the body.
	// 421 is the exception, a server closing the connection and usually
	// introducing itself by name.
	if e, ok := errors.AsType[*smtpclient.SendError](err); ok {
		return e.Code != 0 && e.Code != 421
	}

	if f, ok := errors.AsType[*sesFailure](err); ok {
		return f.aboutMessage()
	}

	return false
}

// Descriptor describes a provider to the console, so the form is built
// from what the server supports rather than from a copy of it in
// TypeScript - a list that drifts the day a provider is added.
type Descriptor struct {
	ID    string `json:"id"`
	Label string `json:"label"`

	// Dial says the provider connects to a host and port, so the form
	// shows host, port and encryption and validation requires them.
	Dial bool `json:"dial"`

	// Options are the non-secret settings this provider reads.
	Options []OptionField `json:"options,omitempty"`

	// CredentialHint explains what username and password mean here, and
	// what leaving them empty does.
	CredentialHint string `json:"credential_hint,omitempty"`

	// ReSigns says the provider rewrites headers and DKIM-signs the
	// result itself, so a signature applied here cannot survive.
	//
	// A property of the PROVIDER, not a choice on the row. Amazon SES
	// rewrites Date and Message-ID, both of which are in the signed
	// header set, so our signature is guaranteed to arrive broken - and
	// there is no configuration under which that is what somebody wanted.
	// Leaving it as a checkbox meant offering a choice with one correct
	// answer, and the wrong answer merely produced noise nobody could see
	// without reading DMARC reports.
	ReSigns bool `json:"re_signs"`
}

// OptionField is one entry in provider_config.
type OptionField struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Required bool   `json:"required"`
	Hint     string `json:"hint,omitempty"`
}

// factory opens one provider from a spec.
type factory func(Spec) (Transport, error)

// builtin is the whole set of providers. Adding one is a file beside
// this and a line here.
func builtin() map[string]factory {
	return map[string]factory{
		ProviderSMTP: openSMTP,
		ProviderSES:  openSES,
	}
}

// descriptors describes each of them for the console.
func descriptors() []Descriptor {
	return []Descriptor{smtpDescriptor(), sesDescriptor()}
}

// Open builds the transport a spec names.
//
// An unknown provider is an error rather than a fall back to smtp. A row
// naming a provider this binary does not have is either a downgrade or a
// typo, and silently dialling its host - which for a SES row is empty -
// would turn that into a connection error naming nothing.
func Open(spec Spec) (Transport, error) {
	open, ok := builtin()[spec.provider()]
	if !ok {
		return nil, fmt.Errorf("unknown mail provider %q", spec.Provider)
	}

	return open(spec)
}

// Known reports whether a provider id exists, for write-side validation.
func Known(provider string) bool {
	if provider == "" {
		return true
	}

	_, ok := builtin()[provider]

	return ok
}

// Providers lists what this binary can send through, in a stable order.
func Providers() []Descriptor {
	out := descriptors()
	slices.SortFunc(out, func(a, b Descriptor) int { return cmp.Compare(a.ID, b.ID) })

	return out
}

// ValidateOptions refuses a spec missing an option its provider requires.
//
// Called on the write path, because Open is called on the delivery path
// and that is too late: a SES row with no region would be created as
// enabled, look healthy in the console, and fail every message with an
// error only the log carries.
//
// Declarative, from the descriptor, rather than by opening the transport:
// opening a SES client with no key pair walks the credential chain, which
// can mean an IMDS round trip with a timeout, and a create request should
// not hang on that.
func ValidateOptions(provider string, options map[string]string) error {
	for _, d := range descriptors() {
		if d.ID != provider && !(provider == "" && d.ID == ProviderSMTP) {
			continue
		}

		for _, opt := range d.Options {
			if !opt.Required {
				continue
			}

			if strings.TrimSpace(options[opt.Key]) == "" {
				return fmt.Errorf("%s requires %s", d.Label, opt.Key)
			}
		}

		return nil
	}

	return fmt.Errorf("unknown mail provider %q", provider)
}

// ReSigns reports whether this provider signs the message itself, so our
// own signature must not be applied.
//
// Asked of the provider rather than read off the row, which is what makes
// it unforgeable: an existing row with the flag off, or a PATCH turning
// it off, cannot produce a broken signature. Removing the possibility
// beats adding a refusal - the same reasoning permOnSending rests on.
func ReSigns(provider string) bool {
	for _, d := range descriptors() {
		if d.ID == provider || (provider == "" && d.ID == ProviderSMTP) {
			return d.ReSigns
		}
	}

	return false
}

// UsesAmbientCredentials reports whether a row with this provider and
// login would sign with the machine's own credentials rather than a
// key of its own.
func UsesAmbientCredentials(provider, username string) bool {
	return provider == ProviderSES && username == ""
}

// Dials reports whether a provider connects to a host and port, which
// is what decides whether host and port are required on the row.
func Dials(provider string) bool {
	for _, d := range descriptors() {
		if d.ID == provider || (provider == "" && d.ID == ProviderSMTP) {
			return d.Dial
		}
	}

	return false
}

// RawMessage renders the bytes a provider transmits - Build then Sign.
// Exported for the one caller outside this package that hands finished
// bytes to something else to transmit: a relay node that pulls.
func RawMessage(msg *smtpclient.Message) ([]byte, error) { return rawMessage(msg) }

// rawMessage renders the bytes a provider transmits.
//
// Build then Sign, in that order and nothing between, because that is
// what an SMTP send does (smtpclient.sendViaClient) and a signature over
// different bytes than the ones sent is worse than no signature: a
// receiver treats a broken one as unsigned but a mismatch is invisible
// until somebody checks DMARC reports.
//
// Shared so a second provider cannot get that order wrong.
func rawMessage(msg *smtpclient.Message) ([]byte, error) {
	raw, err := msg.Build()
	if err != nil {
		return nil, &smtpclient.PrepareError{Err: fmt.Errorf("build message: %w", err)}
	}

	if msg.Sign == nil {
		return raw, nil
	}

	signed, err := msg.Sign(raw)
	if err != nil {
		return nil, &smtpclient.PrepareError{Err: fmt.Errorf("dkim sign: %w", err)}
	}

	return signed, nil
}
