// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package services

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/athNdev/carbon-panel/internal/activity"
	"github.com/athNdev/carbon-panel/internal/auth"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
)

// secondFactorRequiredResponse answers a correct password for an account with
// two-factor authentication. The throttles are neither charged nor reset: the
// sign-in is not complete, and resetting here would let a caller who knows the
// password clear failures recorded against wrong codes.
func secondFactorRequiredResponse(required *auth.SecondFactorRequiredError) *connect.Response[v1.LoginResponse] {
	return connect.NewResponse(&v1.LoginResponse{
		SecondFactorRequired:  true,
		SecondFactorChallenge: required.Challenge,
		SecondFactorExpiresAt: timestamppb.New(required.ExpiresAt),
	})
}

// VerifySecondFactor completes a local sign-in with an authenticator code or a
// recovery code. Wrong codes count against the same per-username and per-IP
// throttles as wrong passwords.
func (s *AuthService) VerifySecondFactor(ctx context.Context, req *connect.Request[v1.VerifySecondFactorRequest]) (*connect.Response[v1.VerifySecondFactorResponse], error) {
	msg := req.Msg
	if msg.Challenge == "" || (msg.TotpCode == "") == (msg.RecoveryCode == "") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("challenge and exactly one of totp_code or recovery_code are required"))
	}

	auditIP := realClientIP(req.Header(), req.Peer().Addr, s.trustProxy)
	ipKey := "ip:" + auditIP
	if allowed, retryAfter := s.ipThrottle.Allow(ipKey); !allowed {
		return nil, throttledError(retryAfter)
	}
	// An unknown or expired challenge is FailedPrecondition, distinct from a
	// wrong code (Unauthenticated): the client must restart at the password.
	username, ok := s.authManager.SecondFactorChallengeUsername(msg.Challenge)
	if !ok {
		s.ipThrottle.Failure(ipKey)
		return nil, connect.NewError(connect.CodeFailedPrecondition, auth.ErrSecondFactorChallengeInvalid)
	}
	userKey := "user:" + strings.ToLower(username)
	if allowed, retryAfter := s.userThrottle.Allow(userKey); !allowed {
		return nil, throttledError(retryAfter)
	}

	factor := "totp"
	if msg.RecoveryCode != "" {
		factor = "recovery_code"
	}

	signIn, err := s.authManager.VerifySecondFactor(ctx, msg.Challenge, msg.TotpCode, msg.RecoveryCode)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrSecondFactorInvalid), errors.Is(err, auth.ErrUserNotActive):
			s.userThrottle.Failure(userKey)
			s.ipThrottle.Failure(ipKey)
			s.logSignInAudit(activity.Entry{
				ActorName:  strings.ToLower(username),
				IP:         auditIP,
				Event:      activity.EventAuthLoginFailed,
				SubjectTyp: "user",
			}, factor)
			if errors.Is(err, auth.ErrUserNotActive) {
				return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid credentials"))
			}
			return nil, connect.NewError(connect.CodeUnauthenticated, auth.ErrSecondFactorInvalid)
		case errors.Is(err, auth.ErrSecondFactorChallengeInvalid):
			return nil, connect.NewError(connect.CodeFailedPrecondition, auth.ErrSecondFactorChallengeInvalid)
		case errors.Is(err, auth.ErrLocalAuthDisabled):
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("local authentication is disabled"))
		default:
			s.log.Error("Second-factor verification failed: %v", err)
			return nil, connect.NewError(connect.CodeInternal, errors.New("login failed"))
		}
	}

	s.userThrottle.Reset(userKey)
	s.ipThrottle.Reset(ipKey)
	s.logSignInAudit(activity.Entry{
		ActorID: signIn.User.ID, ActorName: signIn.User.Username, IP: auditIP,
		Event: activity.EventAuthLogin, SubjectTyp: "user", SubjectID: signIn.User.ID,
	}, factor)

	// The session already exists, so a failed count leaves the field unset
	// rather than failing sign-in or reporting zero codes.
	var remaining *int32
	if status, err := s.authManager.GetTwoFactorStatus(ctx, signIn.User.ID); err == nil {
		n := int32(status.RecoveryCodesRemaining)
		remaining = &n
	} else {
		s.log.Error("Failed to count recovery codes after sign-in for %s: %v", signIn.User.ID, err)
	}

	protoUser := dbUserToProto(signIn.User, signIn.Roles)
	protoUser.TwoFactorEnabled = true
	resp := connect.NewResponse(&v1.VerifySecondFactorResponse{
		Token:                  signIn.Token,
		User:                   protoUser,
		ExpiresAt:              timestamppb.New(signIn.ExpiresAt),
		RecoveryCodeUsed:       signIn.RecoveryCodeUsed,
		RecoveryCodesRemaining: remaining,
	})
	if s.oidcHandler != nil && s.oidcHandler.IsEnabled() {
		resp.Header().Add("Set-Cookie", s.oidcHandler.ClearLinkCookie().String())
	}
	return resp, nil
}

// logSignInAudit records a sign-in row with the second factor used. Audit
// failures are logged and never change the sign-in result.
func (s *AuthService) logSignInAudit(entry activity.Entry, factor string) {
	if props, err := json.Marshal(map[string]string{"factor": factor}); err == nil {
		entry.Properties = string(props)
	}
	if err := activity.Log(s.store.DB(), entry); err != nil {
		s.log.Error("Audit log failed for %s: %v", entry.Event, err)
	}
}

// GetTwoFactorStatus reports the caller's two-factor state and whether the
// current session may change it.
func (s *AuthService) GetTwoFactorStatus(ctx context.Context, _ *connect.Request[v1.GetTwoFactorStatusRequest]) (*connect.Response[v1.GetTwoFactorStatusResponse], error) {
	caller := auth.GetUserFromContext(ctx)
	if caller == nil || caller.ID == "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	status, err := s.authManager.GetTwoFactorStatus(ctx, caller.ID)
	if err != nil {
		s.log.Error("Failed to load two-factor status for %s: %v", caller.ID, err)
		return nil, connect.NewError(connect.CodeInternal, errors.New("failed to load two-factor status"))
	}
	resp := &v1.GetTwoFactorStatusResponse{
		Enabled:                status.Enabled,
		RecoveryCodesRemaining: int32(status.RecoveryCodesRemaining),
		CanManage:              s.authManager.CanManageTwoFactor(ctx, caller),
	}
	if status.EnabledAt != nil {
		resp.EnabledAt = timestamppb.New(*status.EnabledAt)
	}
	return connect.NewResponse(resp), nil
}

// BeginTwoFactorEnrollment re-checks the password and returns a new pending
// authenticator secret.
func (s *AuthService) BeginTwoFactorEnrollment(ctx context.Context, req *connect.Request[v1.BeginTwoFactorEnrollmentRequest]) (*connect.Response[v1.BeginTwoFactorEnrollmentResponse], error) {
	if req.Msg.Password == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("password is required"))
	}
	caller, userKey, err := s.twoFactorCaller(ctx)
	if err != nil {
		return nil, err
	}
	enrollment, err := s.authManager.BeginTwoFactorEnrollment(ctx, caller, req.Msg.Password)
	if err != nil {
		return nil, s.twoFactorError(userKey, "begin two-factor enrollment", err)
	}
	return connect.NewResponse(&v1.BeginTwoFactorEnrollmentResponse{
		Secret:      enrollment.Secret,
		OtpauthUri:  enrollment.URI,
		Issuer:      enrollment.Issuer,
		AccountName: enrollment.Account,
		ExpiresAt:   timestamppb.New(enrollment.ExpiresAt),
	}), nil
}

// ConfirmTwoFactorEnrollment turns two-factor on and returns the recovery
// codes once. The account's other sessions are signed out.
func (s *AuthService) ConfirmTwoFactorEnrollment(ctx context.Context, req *connect.Request[v1.ConfirmTwoFactorEnrollmentRequest]) (*connect.Response[v1.ConfirmTwoFactorEnrollmentResponse], error) {
	if req.Msg.TotpCode == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("totp_code is required"))
	}
	caller, userKey, err := s.twoFactorCaller(ctx)
	if err != nil {
		return nil, err
	}
	codes, err := s.authManager.ConfirmTwoFactorEnrollment(ctx, caller, req.Msg.TotpCode)
	if err != nil {
		return nil, s.twoFactorError(userKey, "confirm two-factor enrollment", err)
	}
	writeAudit(ctx, s.store, s.log, auditFields{
		Event: activity.EventTwoFactorEnable, SubjectTyp: "user", SubjectID: caller.ID,
	}, map[string]any{"recovery_codes_issued": len(codes)})
	return connect.NewResponse(&v1.ConfirmTwoFactorEnrollmentResponse{RecoveryCodes: codes}), nil
}

// DisableTwoFactor turns two-factor off after checking the password and one
// authenticator or recovery code.
func (s *AuthService) DisableTwoFactor(ctx context.Context, req *connect.Request[v1.DisableTwoFactorRequest]) (*connect.Response[v1.DisableTwoFactorResponse], error) {
	msg := req.Msg
	if msg.Password == "" || (msg.TotpCode == "") == (msg.RecoveryCode == "") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("password and exactly one of totp_code or recovery_code are required"))
	}
	caller, userKey, err := s.twoFactorCaller(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.authManager.DisableTwoFactor(ctx, caller, msg.Password, msg.TotpCode, msg.RecoveryCode); err != nil {
		return nil, s.twoFactorError(userKey, "turn off two-factor authentication", err)
	}
	factor := "totp"
	if msg.RecoveryCode != "" {
		factor = "recovery_code"
	}
	writeAudit(ctx, s.store, s.log, auditFields{
		Event: activity.EventTwoFactorDisable, SubjectTyp: "user", SubjectID: caller.ID,
	}, map[string]any{"factor": factor})
	return connect.NewResponse(&v1.DisableTwoFactorResponse{}), nil
}

// RegenerateRecoveryCodes replaces the recovery codes after checking the
// password and a current authenticator code.
func (s *AuthService) RegenerateRecoveryCodes(ctx context.Context, req *connect.Request[v1.RegenerateRecoveryCodesRequest]) (*connect.Response[v1.RegenerateRecoveryCodesResponse], error) {
	msg := req.Msg
	if msg.Password == "" || msg.TotpCode == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("password and totp_code are required"))
	}
	caller, userKey, err := s.twoFactorCaller(ctx)
	if err != nil {
		return nil, err
	}
	codes, err := s.authManager.RegenerateRecoveryCodes(ctx, caller, msg.Password, msg.TotpCode)
	if err != nil {
		return nil, s.twoFactorError(userKey, "regenerate recovery codes", err)
	}
	writeAudit(ctx, s.store, s.log, auditFields{
		Event: activity.EventTwoFactorRecoveryCodesRegenerate, SubjectTyp: "user", SubjectID: caller.ID,
	}, map[string]any{"recovery_codes_issued": len(codes)})
	return connect.NewResponse(&v1.RegenerateRecoveryCodesResponse{RecoveryCodes: codes}), nil
}

// twoFactorCaller returns the authenticated caller and their throttle key,
// refusing when the per-username sign-in throttle is locked. These calls
// re-check the password, so they share the sign-in throttle.
func (s *AuthService) twoFactorCaller(ctx context.Context) (*auth.AuthenticatedUser, string, error) {
	caller := auth.GetUserFromContext(ctx)
	if caller == nil || caller.ID == "" {
		return nil, "", connect.NewError(connect.CodeUnauthenticated, errors.New("not authenticated"))
	}
	userKey := "user:" + strings.ToLower(caller.Username)
	if allowed, retryAfter := s.userThrottle.Allow(userKey); !allowed {
		return nil, "", throttledError(retryAfter)
	}
	return caller, userKey, nil
}

// twoFactorError maps a two-factor manager error to an RPC error, charging the
// throttle for a wrong password or code.
func (s *AuthService) twoFactorError(userKey, action string, err error) error {
	switch {
	case errors.Is(err, auth.ErrInvalidCredentials):
		s.userThrottle.Failure(userKey)
		return connect.NewError(connect.CodePermissionDenied, errors.New("incorrect current password"))
	case errors.Is(err, auth.ErrSecondFactorInvalid):
		s.userThrottle.Failure(userKey)
		return connect.NewError(connect.CodePermissionDenied, auth.ErrSecondFactorInvalid)
	case errors.Is(err, auth.ErrTwoFactorLocalSession):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, auth.ErrTwoFactorAlreadyEnabled),
		errors.Is(err, auth.ErrTwoFactorNotEnabled),
		errors.Is(err, auth.ErrTwoFactorEnrollmentMissing):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, auth.ErrUserNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	default:
		s.log.Error("Failed to %s: %v", action, err)
		return connect.NewError(connect.CodeInternal, errors.New("failed to "+action))
	}
}
