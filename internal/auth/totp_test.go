// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package auth

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

// rfc6238Secret is the SHA-1 seed from RFC 6238 Appendix B
// ("12345678901234567890"), base32-encoded.
const rfc6238Secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

// TestTOTPMatchesRFC6238Vectors checks the six-digit truncation of every SHA-1
// vector in RFC 6238 Appendix B, so codes agree with real authenticator apps.
func TestTOTPMatchesRFC6238Vectors(t *testing.T) {
	vectors := []struct {
		unix int64
		code string // last six digits of the RFC's eight-digit value
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
		{20000000000, "353130"},
	}
	key, err := totpEncoding.DecodeString(rfc6238Secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vectors {
		at := time.Unix(v.unix, 0)
		if got := totpCodeAt(key, totpStep(at)); got != v.code {
			t.Errorf("code at %d = %s, want %s", v.unix, got, v.code)
		}
		step, ok := matchTOTP(rfc6238Secret, v.code, at)
		if !ok || step != totpStep(at) {
			t.Errorf("matchTOTP at %d = (%d, %v), want (%d, true)", v.unix, step, ok, totpStep(at))
		}
	}
}

func TestMatchTOTPAcceptsOneStepOfDriftOnly(t *testing.T) {
	key, _ := totpEncoding.DecodeString(rfc6238Secret)
	now := time.Unix(1_700_000_000, 0)
	current := totpStep(now)
	for offset := int64(-1); offset <= 1; offset++ {
		code := totpCodeAt(key, current+offset)
		if step, ok := matchTOTP(rfc6238Secret, code, now); !ok || step != current+offset {
			t.Errorf("offset %d: matchTOTP = (%d, %v), want (%d, true)", offset, step, ok, current+offset)
		}
	}
	for _, offset := range []int64{-2, 2} {
		code := totpCodeAt(key, current+offset)
		if code == totpCodeAt(key, current-1) || code == totpCodeAt(key, current) || code == totpCodeAt(key, current+1) {
			continue // a coincidental collision says nothing about the window
		}
		if _, ok := matchTOTP(rfc6238Secret, code, now); ok {
			t.Errorf("offset %d accepted; only one step either side is allowed", offset)
		}
	}
}

func TestMatchTOTPRejectsMalformedCodes(t *testing.T) {
	key, _ := totpEncoding.DecodeString(rfc6238Secret)
	now := time.Unix(59, 0)
	good := totpCodeAt(key, totpStep(now))
	if _, ok := matchTOTP(rfc6238Secret, good[:3]+" "+good[3:], now); !ok {
		t.Error("a code displayed with a space inside was refused")
	}
	for _, code := range []string{"", "28708", "2870822", "28708a", "２８７０８２", "+28708", "-287082"} {
		if _, ok := matchTOTP(rfc6238Secret, code, now); ok {
			t.Errorf("malformed code %q accepted", code)
		}
	}
	if _, ok := matchTOTP("not base32!", good, now); ok {
		t.Error("an undecodable secret matched")
	}
}

func TestTOTPURIIsAuthenticatorReadable(t *testing.T) {
	raw := totpURI(rfc6238Secret, "ana maría")
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	if u.Scheme != "otpauth" || u.Host != "totp" {
		t.Fatalf("uri %q: want otpauth://totp/", raw)
	}
	if label := strings.TrimPrefix(u.Path, "/"); label != TOTPIssuer+":ana maría" {
		t.Errorf("label = %q, want issuer-prefixed account", label)
	}
	q := u.Query()
	for key, want := range map[string]string{
		"secret": rfc6238Secret, "issuer": TOTPIssuer, "algorithm": "SHA1", "digits": "6", "period": "30",
	} {
		if got := q.Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestGenerateTOTPSecretIs160Bits(t *testing.T) {
	secret, err := generateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	key, err := totpEncoding.DecodeString(secret)
	if err != nil || len(key) != totpSecretBytes {
		t.Fatalf("secret %q decodes to %d bytes (%v), want %d", secret, len(key), err, totpSecretBytes)
	}
}

func TestRecoveryCodesAreUniqueAndNormalize(t *testing.T) {
	codes, err := generateRecoveryCodes(recoveryCodeCount)
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != recoveryCodeCount {
		t.Fatalf("got %d codes, want %d", len(codes), recoveryCodeCount)
	}
	seen := map[string]bool{}
	for _, code := range codes {
		if len(code) != recoveryCodeLen+3 || strings.Count(code, "-") != 3 {
			t.Fatalf("code %q is not four dash-separated groups", code)
		}
		normalized, ok := normalizeRecoveryCode(code)
		if !ok {
			t.Fatalf("generated code %q does not normalize", code)
		}
		if seen[normalized] {
			t.Fatalf("duplicate code %q", code)
		}
		seen[normalized] = true
		// Users may type it in lower case, without dashes, or with spaces.
		for _, typed := range []string{strings.ToLower(code), strings.ReplaceAll(code, "-", ""), strings.ReplaceAll(code, "-", " ")} {
			if again, ok := normalizeRecoveryCode(typed); !ok || again != normalized {
				t.Errorf("typed form %q normalizes to (%q, %v), want %q", typed, again, ok, normalized)
			}
		}
	}
	for _, bad := range []string{"", "ABCD-EFGH", "ABCD-EFGH-IJKL-MNO1", "ABCD-EFGH-IJKL-MNOPQ", "123456"} {
		if _, ok := normalizeRecoveryCode(bad); ok {
			t.Errorf("malformed recovery code %q accepted", bad)
		}
	}
}
