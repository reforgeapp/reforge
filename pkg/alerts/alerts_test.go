package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/reforgeapp/reforge/pkg/auth"
	"github.com/reforgeapp/reforge/pkg/network"
	"github.com/reforgeapp/reforge/pkg/secrets"
)

type stubVault struct {
	opened bool
}

func (v *stubVault) SealContext(context.Context, secrets.Binding, []byte) (secrets.Envelope, error) {
	return secrets.Envelope{}, nil
}

func (v *stubVault) OpenContext(context.Context, secrets.Binding, secrets.Envelope) ([]byte, error) {
	v.opened = true
	return []byte("secret-smtp-password"), nil
}

func TestNormaliseRejectsPrivateTargetsPortsAndDisabledTLS(t *testing.T) {
	cases := []Settings{
		{Address: "127.0.0.1:587", From: "alerts@example.com", Security: "starttls", Verify: true},
		{Address: "169.254.169.254:587", From: "alerts@example.com", Security: "starttls", Verify: true},
		{Address: "10.0.0.5:587", From: "alerts@example.com", Security: "starttls", Verify: true},
		{Address: "[::1]:587", From: "alerts@example.com", Security: "starttls", Verify: true},
		{Address: "smtp.example.com:6379", From: "alerts@example.com", Security: "starttls", Verify: true},
		{Address: "smtp.example.com:587", From: "alerts@example.com", Security: "starttls", Verify: false},
	}
	for _, tc := range cases {
		if err := normalise(&tc, false); !errors.Is(err, auth.ErrInvalid) {
			t.Fatalf("normalise(%+v) = %v, want ErrInvalid", tc, err)
		}
	}
	valid := Settings{Address: "smtp.example.com:587", From: "alerts@example.com", Security: "starttls", Verify: true}
	if err := normalise(&valid, false); err != nil {
		t.Fatalf("normalise(valid) = %v", err)
	}
}

func TestResolveSMTPTargetsBlocksNonPublicAddresses(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "169.254.169.254", "10.42.0.1", "localhost"} {
		if _, err := resolveSMTPTargets(context.Background(), host, true); !errors.Is(err, network.ErrDestination) {
			t.Fatalf("resolveSMTPTargets(%q, true) = %v, want ErrDestination", host, err)
		}
	}
	if ips, err := resolveSMTPTargets(context.Background(), "127.0.0.1", false); err != nil || len(ips) != 1 {
		t.Fatalf("resolveSMTPTargets(127.0.0.1, false) = %v, %v", ips, err)
	}
}

func TestServerEnforcesPublicRestrictionOnCustomSMTP(t *testing.T) {
	raw, _ := json.Marshal(secrets.Envelope{})
	vault := &stubVault{}
	svc := New(nil, nil, vault, SMTP{Address: "kumomta.internal:587", From: "Reforge <alerts@example.com>"}, "https://app.example.com")

	platformSMTP, ok := svc.server(context.Background(), "org-1", Settings{})
	if !ok || platformSMTP.RestrictPublic {
		t.Fatalf("platform SMTP = %+v, ok=%v", platformSMTP, ok)
	}

	customSMTP, ok := svc.server(context.Background(), "org-1", Settings{
		Address:  "smtp.example.com:587",
		Username: "user",
		From:     "alerts@example.com",
		Security: "starttls",
		Verify:   false,
		password: raw,
	})
	if !ok || !vault.opened || !customSMTP.RestrictPublic || customSMTP.SkipVerify {
		t.Fatalf("custom SMTP = %+v, ok=%v, opened=%v", customSMTP, ok, vault.opened)
	}
}
