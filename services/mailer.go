package services

import (
	"context"
	"fmt"
	"net/mail"
	"net/smtp"
	"strings"

	"github.com/yogprajapati/truelead-backend/config"
)

// Mailer sends transactional emails. Kept as its own interface — decoupled
// from both the token/repo layer and the Asynq consumer that calls it
// (workflow/mail_queue.go) — so the transport can be swapped (or mocked in
// tests) without touching either.
type Mailer interface {
	Send(ctx context.Context, to, subject, htmlBody string) error
}

// SMTPMailer sends mail through a generic SMTP relay — works with Gmail's
// smtp.gmail.com:587 plus an app password, or any other SMTP provider, by
// config alone, no provider-specific code.
type SMTPMailer struct {
	addr string // host:port
	auth smtp.Auth
	// from is the bare envelope/auth address (SMTP MAIL FROM) — Gmail (and
	// most providers) require this to be the authenticated account itself
	// or a verified alias, so it can never be an arbitrary made-up
	// address, only cfg.FromAddress as-is.
	from string
	// fromHeader is the RFC 5322 "From:" header value, e.g.
	// `"TrueLead" <you@gmail.com>` — this is what actually makes the email
	// look branded to a recipient, independent of the (unbrandable)
	// envelope address above.
	fromHeader string
}

// NewSMTPMailer builds an SMTPMailer from the loaded SMTP config.
func NewSMTPMailer(cfg config.SMTP) *SMTPMailer {
	fromHeader := cfg.FromAddress
	if cfg.FromName != "" {
		// net/mail.Address.String() handles RFC 5322 quoting/escaping of
		// the display name correctly — safer than hand-formatting it.
		fromHeader = (&mail.Address{Name: cfg.FromName, Address: cfg.FromAddress}).String()
	}
	return &SMTPMailer{
		addr:       fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		auth:       smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.Host),
		from:       cfg.FromAddress,
		fromHeader: fromHeader,
	}
}

// Send dispatches an HTML email. ctx is accepted for interface consistency
// with the rest of this codebase's context-threaded I/O, but net/smtp's
// SendMail has no native context/deadline support of its own — timely
// cancellation instead comes from the Asynq task's own asynq.Timeout
// wrapping this call (see workflow/mail_queue.go), not from ctx being
// enforced inside net/smtp itself.
func (m *SMTPMailer) Send(ctx context.Context, to, subject, htmlBody string) error {
	var msg strings.Builder
	fmt.Fprintf(&msg, "From: %s\r\n", m.fromHeader)
	fmt.Fprintf(&msg, "To: %s\r\n", to)
	fmt.Fprintf(&msg, "Subject: %s\r\n", subject)
	msg.WriteString("MIME-Version: 1.0\r\n")
	msg.WriteString("Content-Type: text/html; charset=UTF-8\r\n\r\n")
	msg.WriteString(htmlBody)

	if err := smtp.SendMail(m.addr, m.auth, m.from, []string{to}, []byte(msg.String())); err != nil {
		return fmt.Errorf("send mail to %s: %w", to, err)
	}
	return nil
}
