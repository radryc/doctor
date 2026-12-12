package oncall

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func signHMAC(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestVerifyHMAC(t *testing.T) {
	body := []byte(`{"fingerprint":"fp"}`)
	sig := signHMAC("s3cret", body)
	if !VerifyHMAC("s3cret", body, sig) {
		t.Fatal("valid signature rejected")
	}
	if !VerifyHMAC("s3cret", body, strings.TrimPrefix(sig, "sha256=")) {
		t.Fatal("bare hex signature rejected")
	}
	if VerifyHMAC("s3cret", body, "deadbeef") {
		t.Fatal("bad signature accepted")
	}
	if VerifyHMAC("", body, sig) {
		t.Fatal("empty secret accepted")
	}
	if VerifyHMAC("other", body, sig) {
		t.Fatal("wrong secret accepted")
	}
}

func TestParseAck(t *testing.T) {
	cases := []struct {
		body    string
		fp      string
		action  string
		actor   string
		wantErr bool
	}{
		{`{"fingerprint":"fp","action":"ack","actor":"a"}`, "fp", "ack", "a", false},
		{`{"alert_fingerprint":"fp2"}`, "fp2", "ack", "", false},
		{`{"fingerprint":"fp","action":"resolve","user":"u"}`, "fp", "resolve", "u", false},
		{`{"fingerprint":"fp","action":"silence"}`, "fp", "silence", "", false},
		{`{"fingerprint":"fp","action":"acknowledged"}`, "fp", "ack", "", false},
		{`{"fingerprint":""}`, "", "", "", true},
		{`{"fingerprint":"fp","action":"bogus"}`, "", "", "", true},
		{`not json`, "", "", "", true},
	}
	for _, tc := range cases {
		got, err := ParseAck([]byte(tc.body))
		if tc.wantErr {
			if err == nil {
				t.Fatalf("expected an error for %s", tc.body)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.body, err)
		}
		if got.Fingerprint != tc.fp || got.Action != tc.action || got.Actor != tc.actor {
			t.Fatalf("%s: got %+v", tc.body, got)
		}
	}
}
