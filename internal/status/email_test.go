package status

import (
	"context"
	"net/smtp"
	"strings"
	"testing"
)

func TestBuildEmailRejectsHeaderInjection(t *testing.T) {
	message, err := BuildEmail("status@example.com", "a@example.com", "Hello\r\nBcc: evil@example.com", "body")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(message), "\r\nBcc:") || !strings.Contains(string(message), "Bcc: evil@example.com") {
		t.Fatalf("message = %q", message)
	}
	if _, err := BuildEmail("", "a@example.com", "s", "b"); err == nil {
		t.Fatal("missing from should fail")
	}
}

func TestSMTPSenderUsesTransport(t *testing.T) {
	var gotAddr, gotFrom, gotTo, gotMsg string
	sender := &SMTPSender{
		Addr: "smtp.example.com:587", From: "status@example.com",
		SendFunc: func(addr string, _ smtp.Auth, from string, to []string, msg []byte) error {
			gotAddr, gotFrom, gotTo, gotMsg = addr, from, to[0], string(msg)
			return nil
		},
	}
	if err := sender.Send(context.Background(), "a@example.com", "subject", "body"); err != nil {
		t.Fatal(err)
	}
	if gotAddr != "smtp.example.com:587" || gotFrom != "status@example.com" || gotTo != "a@example.com" || !strings.Contains(gotMsg, "body") {
		t.Fatalf("addr=%s from=%s to=%s msg=%q", gotAddr, gotFrom, gotTo, gotMsg)
	}
	if err := (&SMTPSender{}).Send(context.Background(), "a@b", "s", "b"); err == nil {
		t.Fatal("empty config should fail")
	}
}
