package reader

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"

	"mail/internal/domain"
)

func TestVerifyDKIMRealSignerAndOneClickIntegration(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	txtRecord := "v=DKIM1; k=rsa; p=" + base64.StdEncoding.EncodeToString(pubDER)
	lookup := func(ctx context.Context, domain string) ([]string, error) {
		return []string{txtRecord}, nil
	}

	baseRaw := "From: Sender <sender@example.com>\r\n" +
		"To: me@example.org\r\n" +
		"Subject: Real DKIM\r\n" +
		"List-Unsubscribe: <https://lists.example.com/unsub>\r\n" +
		"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n" +
		"Message-ID: <dkim@example.com>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<p>Hello</p>\r\n"

	sign := func(domain string, headers []string) []byte {
		t.Helper()
		var out bytes.Buffer
		err := dkim.Sign(&out, strings.NewReader(baseRaw), &dkim.SignOptions{
			Domain:                 domain,
			Selector:               "s1",
			Signer:                 key,
			HeaderCanonicalization: dkim.CanonicalizationRelaxed,
			BodyCanonicalization:   dkim.CanonicalizationRelaxed,
			HeaderKeys:             headers,
		})
		if err != nil {
			t.Fatalf("dkim.Sign: %v", err)
		}
		return out.Bytes()
	}

	fullHeaders := []string{"from", "to", "subject", "list-unsubscribe", "list-unsubscribe-post"}
	signed := sign("example.com", fullHeaders)

	sigs, err := verifyDKIM(context.Background(), signed, lookup)
	if err != nil {
		t.Fatalf("verifyDKIM: %v", err)
	}
	if len(sigs) != 1 || sigs[0].Err != nil {
		t.Fatalf("expected one valid signature, got %+v", sigs)
	}
	if sigs[0].Domain != "example.com" || !hasHeaderKey(sigs[0].HeaderKeys, "list-unsubscribe") || !hasHeaderKey(sigs[0].HeaderKeys, "list-unsubscribe-post") {
		t.Errorf("signature metadata = %+v", sigs[0])
	}

	// Tampering with the body invalidates the signature.
	tampered := bytes.Replace(signed, []byte("<p>Hello</p>"), []byte("<p>Tampered</p>"), 1)
	tamperedSigs, err := verifyDKIM(context.Background(), tampered, lookup)
	if err != nil {
		t.Fatalf("verifyDKIM tampered: %v", err)
	}
	if len(tamperedSigs) != 1 || tamperedSigs[0].Err == nil {
		t.Errorf("tampered body should fail verification: %+v", tamperedSigs)
	}

	// End-to-end one-click prepare and confirm with the real verifier.
	e := newTestEnv(t, signed, baseCaps())
	e.svc.cfg.DKIMVerify = func(ctx context.Context, raw []byte) ([]DKIMSignature, error) {
		return verifyDKIM(ctx, raw, lookup)
	}
	res, err := e.prepare("one_click", 0)
	if err != nil {
		t.Fatalf("prepare with real DKIM: %v", err)
	}
	if res.Kind != "confirmation" || res.TargetHost != "lists.example.com" {
		t.Errorf("prepare result = %+v", res)
	}
	// A second prepare with missing header coverage fails.
	partial := sign("example.com", []string{"from", "to", "subject", "list-unsubscribe"})
	e2 := newTestEnv(t, partial, baseCaps())
	e2.svc.cfg.DKIMVerify = func(ctx context.Context, raw []byte) ([]DKIMSignature, error) {
		return verifyDKIM(ctx, raw, lookup)
	}
	if _, err := e2.prepare("one_click", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "dkim_missing_header_coverage" {
		t.Errorf("partial coverage error = %v reason=%q", err, ReasonOf(err))
	}
	// Unaligned signing domain fails.
	unaligned := sign("other.example", fullHeaders)
	e3 := newTestEnv(t, unaligned, baseCaps())
	e3.svc.cfg.DKIMVerify = func(ctx context.Context, raw []byte) ([]DKIMSignature, error) {
		return verifyDKIM(ctx, raw, lookup)
	}
	if _, err := e3.prepare("one_click", 0); !errors.Is(err, domain.ErrUnsupported) || ReasonOf(err) != "dkim_unaligned" {
		t.Errorf("unaligned domain error = %v reason=%q", err, ReasonOf(err))
	}

	// An additional valid signature from an unaligned relay (Amazon SES) must
	// still allow the aligned signature covering both list headers.
	var relayBuf bytes.Buffer
	err = dkim.Sign(&relayBuf, bytes.NewReader(signed), &dkim.SignOptions{
		Domain:                 "amazonses.com",
		Selector:               "s1",
		Signer:                 key,
		HeaderCanonicalization: dkim.CanonicalizationRelaxed,
		BodyCanonicalization:   dkim.CanonicalizationRelaxed,
		HeaderKeys:             fullHeaders,
	})
	if err != nil {
		t.Fatalf("dkim.Sign relay: %v", err)
	}
	e4 := newTestEnv(t, relayBuf.Bytes(), baseCaps())
	e4.svc.cfg.DKIMVerify = func(ctx context.Context, raw []byte) ([]DKIMSignature, error) {
		return verifyDKIM(ctx, raw, lookup)
	}
	if _, err := e4.prepare("one_click", 0); err != nil {
		t.Errorf("prepare with dual DKIM signatures: %v", err)
	}

	// Complete the confirm flow with the real verifier.
	cres, err := e.confirm(res.ActionID)
	if err != nil {
		t.Fatalf("confirm: %v", err)
	}
	if cres.Attempt.Status != "accepted" || e.poster.count() != 1 {
		t.Errorf("confirm result = %+v poster=%d", cres, e.poster.count())
	}
}
