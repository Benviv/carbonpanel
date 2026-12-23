// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// TOTP parameters (RFC 6238). These are the defaults every mainstream
// authenticator app supports; several apps ignore the algorithm, digits and
// period parameters in the otpauth URI, so changing them would break
// enrollment silently.
const (
	totpDigits     = 6
	totpPeriodSecs = 30
	// totpSkewSteps accepts the previous and next 30-second step as well as
	// the current one, to tolerate clock drift between server and phone.
	totpSkewSteps = 1
	// totpSecretBytes is the RFC 4226 recommended 160-bit shared secret.
	totpSecretBytes = 20
	// TOTPIssuer labels the account in authenticator apps.
	TOTPIssuer = "Carbon Panel"

	// recoveryCodeCount is how many single-use recovery codes are issued.
	recoveryCodeCount = 10
	// recoveryCodeBytes gives each recovery code 80 bits of entropy, so the
	// stored SHA-256 hash cannot be reversed by enumeration.
	recoveryCodeBytes = 10
	// recoveryCodeLen is the base32 length of a recovery code without dashes.
	recoveryCodeLen = 16
)

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// generateTOTPSecret returns a new random base32 TOTP secret.
func generateTOTPSecret() (string, error) {
	buf := make([]byte, totpSecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return totpEncoding.EncodeToString(buf), nil
}

// totpStep returns the RFC 6238 time-step counter for t.
func totpStep(t time.Time) int64 {
	return t.Unix() / totpPeriodSecs
}

// totpCodeAt computes the code for key at time-step counter step.
func totpCodeAt(key []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(sha1.New, key)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, value%1_000_000)
}

// normalizeTOTPCode strips the spaces authenticator apps display inside a
// code and returns it only when it is exactly six ASCII digits.
func normalizeTOTPCode(code string) (string, bool) {
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if len(code) != totpDigits {
		return "", false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return "", false
		}
	}
	return code, true
}

// matchTOTP reports the time step that code matches for secret, checking the
// current step and totpSkewSteps either side of now. Every candidate step is
// compared, so the time taken does not depend on which step matched.
func matchTOTP(secret, code string, now time.Time) (int64, bool) {
	code, ok := normalizeTOTPCode(code)
	if !ok {
		return 0, false
	}
	key, err := totpEncoding.DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil || len(key) == 0 {
		return 0, false
	}
	current := totpStep(now)
	var matched int64
	found := false
	for step := current - totpSkewSteps; step <= current+totpSkewSteps; step++ {
		if hmac.Equal([]byte(totpCodeAt(key, step)), []byte(code)) && !found {
			matched, found = step, true
		}
	}
	return matched, found
}

// totpURI builds the otpauth:// enrollment URI that authenticator apps accept,
// as a link or pasted text, for account under TOTPIssuer.
func totpURI(secret, account string) string {
	label := url.PathEscape(TOTPIssuer) + ":" + url.PathEscape(account)
	query := url.Values{}
	query.Set("secret", secret)
	query.Set("issuer", TOTPIssuer)
	query.Set("algorithm", "SHA1")
	query.Set("digits", fmt.Sprint(totpDigits))
	query.Set("period", fmt.Sprint(totpPeriodSecs))
	return "otpauth://totp/" + label + "?" + query.Encode()
}

// generateRecoveryCodes returns n new recovery codes formatted for display as
// four dash-separated groups of four base32 characters.
func generateRecoveryCodes(n int) ([]string, error) {
	codes := make([]string, 0, n)
	for len(codes) < n {
		buf := make([]byte, recoveryCodeBytes)
		if _, err := rand.Read(buf); err != nil {
			return nil, err
		}
		raw := totpEncoding.EncodeToString(buf)
		codes = append(codes, raw[0:4]+"-"+raw[4:8]+"-"+raw[8:12]+"-"+raw[12:16])
	}
	return codes, nil
}

// normalizeRecoveryCode upper-cases code and removes dashes and spaces. It
// reports false unless the result is a well-formed recovery code.
func normalizeRecoveryCode(code string) (string, bool) {
	code = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(strings.TrimSpace(code)))
	if len(code) != recoveryCodeLen {
		return "", false
	}
	if _, err := totpEncoding.DecodeString(code); err != nil {
		return "", false
	}
	return code, true
}

// hashRecoveryCode returns the stored form of a normalized recovery code.
func hashRecoveryCode(normalized string) string {
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}
