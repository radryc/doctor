package status

import (
	"context"
	"fmt"
	"net"
	"net/smtp"
	"strings"
)

// SMTPSender delivers mail through a plain SMTP relay.
type SMTPSender struct {
	Addr     string
	Username string
	Password string
	From     string
	// SendFunc overrides the SMTP call in tests.
	SendFunc func(addr string, auth smtp.Auth, from string, to []string, msg []byte) error
}

// Send implements EmailSender.
func (s *SMTPSender) Send(ctx context.Context, to, subject, body string) error {
	if s == nil {
		return fmt.Errorf("status: SMTP sender is not configured")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	addr := strings.TrimSpace(s.Addr)
	from := strings.TrimSpace(s.From)
	if addr == "" || from == "" {
		return fmt.Errorf("status: SMTP address and from are required")
	}
	message, err := BuildEmail(from, to, subject, body)
	if err != nil {
		return err
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	var auth smtp.Auth
	if strings.TrimSpace(s.Username) != "" {
		auth = smtp.PlainAuth("", s.Username, s.Password, host)
	}
	send := s.SendFunc
	if send == nil {
		send = smtp.SendMail
	}
	if err := send(addr, auth, from, []string{strings.TrimSpace(to)}, message); err != nil {
		return fmt.Errorf("status: smtp send: %w", err)
	}
	return nil
}

// BuildEmail renders a minimal RFC 5322 message and rejects header injection.
func BuildEmail(from, to, subject, body string) ([]byte, error) {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from == "" || to == "" {
		return nil, fmt.Errorf("status: email from and to are required")
	}
	cleanSubject := sanitizeHeader(subject)
	cleanTo := sanitizeHeader(to)
	message := "From: " + from + "\r\n" +
		"To: " + cleanTo + "\r\n" +
		"Subject: " + cleanSubject + "\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=UTF-8\r\n" +
		"\r\n" + body + "\r\n"
	return []byte(message), nil
}

func sanitizeHeader(value string) string {
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	return strings.TrimSpace(value)
}
