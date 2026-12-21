// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.

package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/athNdev/carbon-panel/internal/config"
	"github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

var (
	ErrInvalidCredentials   = errors.New("invalid credentials")
	ErrUserNotActive        = errors.New("user is not active")
	ErrInvalidToken         = errors.New("invalid token")
	ErrSessionExpired       = errors.New("session expired")
	ErrLocalAuthDisabled    = errors.New("local authentication is disabled")
	ErrRegistrationDisabled = errors.New("registration is disabled")
	ErrSessionTimeoutMin    = errors.New("session timeout must be at least 300 seconds (5 minutes)")
	ErrAPITokenExpired      = errors.New("api token has expired")
	ErrAPITokenNotFound     = errors.New("api token not found")
	ErrLocalAPITokenSession = errors.New("sign in locally to manage API tokens for this account")
	ErrInvalidRecoveryKey   = errors.New("invalid recovery key")
	// ErrNoAuthProvider is returned when the configuration would leave the
	// panel with no authentication provider and no explicit opt-in to run
	// without authentication.
	ErrNoAuthProvider = errors.New("no authentication provider is enabled")
)

// Auth override keys
const (
	settingLocalEnabled      = "auth.local.enabled"
	settingAllowRegistration = "auth.local.allow_registration"
	settingAnonymousAccess   = "auth.anonymous_access"
	settingSessionTimeout    = "auth.session_timeout"
)

type Manager struct {
	store              *db.Store
	enforcer           *rbac.Enforcer
	config             *config.AuthConfig
	jwtSecret          []byte
	recoveryKey        string
	recoveryKeyCreated bool

	// allowNoAuth mirrors config.AuthConfig.AllowNoAuth: when false (default)
	// the panel refuses to operate without a provider instead of granting
	// every caller admin.
	allowNoAuth bool

	// comparePassword is the bcrypt comparison used by verifyPassword. It is
	// nil in production (checkPassword is used); tests set it to observe
	// how many comparisons a login performs.
	comparePassword func(hash, password string) bool

	// challenges holds sign-in challenges awaiting a second factor.
	challenges *challengeStore
	// accountLocks serialises sign-in and two-factor changes per account.
	accountLocks accountLocks

	// now is the clock for two-factor codes, challenges and enrollments. It
	// is nil in production (time.Now is used); tests set it.
	now func() time.Time
}

const jwtSecretSettingKey = "jwt_secret"
const recoveryKeySettingKey = "recovery_key"

func NewManager(store *db.Store, enforcer *rbac.Enforcer, cfg *config.AuthConfig) (*Manager, error) {
	ctx := context.Background()
	var secret []byte

	// Priority: config value â†’ DB-stored value â†’ generate + persist to DB
	if cfg.JWTSecret != "" {
		secret = []byte(cfg.JWTSecret)
	} else {
		stored, err := store.GetSystemSetting(ctx, jwtSecretSettingKey)
		if err == nil && stored != "" {
			secret, err = hex.DecodeString(stored)
			if err != nil {
				return nil, fmt.Errorf("failed to decode stored JWT secret: %w", err)
			}
		} else {
			// Generate new secret and persist it
			secret = make([]byte, 32)
			if _, err := rand.Read(secret); err != nil {
				return nil, fmt.Errorf("failed to generate JWT secret: %w", err)
			}
			if err := store.SetSystemSetting(ctx, jwtSecretSettingKey, hex.EncodeToString(secret)); err != nil {
				return nil, fmt.Errorf("failed to persist JWT secret: %w", err)
			}
			// Clean all sessions since old tokens are now invalid
			_ = store.CleanAllSessions(ctx)
		}
	}

	m := &Manager{
		store:       store,
		enforcer:    enforcer,
		config:      cfg,
		jwtSecret:   secret,
		allowNoAuth: cfg.AllowNoAuth,
		challenges:  newChallengeStore(),
	}
	if err := m.loadRecoveryKey(ctx); err != nil {
		return nil, err
	}

	m.loadSettingOverrides(ctx)

	// Generate the login-timing dummy hash now, so the first failed login
	// after startup does not pay for hashing on top of the comparison.
	dummyPasswordHash()

	return m, nil
}

func (m *Manager) Login(ctx context.Context, username, password string) (*db.User, []string, string, time.Time, error) {
	if !m.config.Local.Enabled {
		return nil, nil, "", time.Time{}, ErrLocalAuthDisabled
	}

	// Every failed attempt costs one bcrypt comparison, so the response time
	// does not reveal whether the username exists or has a usable password.
	user, err := m.store.GetUserByUsernameAndProvider(ctx, username, "local")
	if err != nil {
		m.verifyPassword("", password)
		return nil, nil, "", time.Time{}, ErrInvalidCredentials
	}

	if !m.verifyPassword(user.PasswordHash, password) {
		return nil, nil, "", time.Time{}, ErrInvalidCredentials
	}

	if !user.IsActive {
		return nil, nil, "", time.Time{}, ErrUserNotActive
	}

	// An account with two-factor authentication gets a challenge, not a
	// session. A failed lookup refuses sign-in rather than skipping it. The
	// account's lock is held until the session exists, so enrollment cannot
	// complete between the check and the session and leave a password-only
	// session behind.
	unlock := m.accountLocks.lock(user.ID)
	defer unlock()
	factor, err := m.confirmedFactor(ctx, user.ID)
	if err != nil {
		return nil, nil, "", time.Time{}, err
	}
	if factor != nil {
		challenge, expiresAt, err := m.challenges.issue(user, factor.FactorID, m.clock())
		if err != nil {
			return nil, nil, "", time.Time{}, err
		}
		return nil, nil, "", time.Time{}, &SecondFactorRequiredError{Challenge: challenge, ExpiresAt: expiresAt}
	}

	roleNames, token, expiresAt, err := m.issueLocalSession(ctx, user)
	if err != nil {
		return nil, nil, "", time.Time{}, err
	}
	return user, roleNames, token, expiresAt, nil
}

// issueLocalSession creates a session for a local-password sign-in that has
// passed every required factor, and records the last login time.
func (m *Manager) issueLocalSession(ctx context.Context, user *db.User) ([]string, string, time.Time, error) {
	roleNames, err := m.roleNamesForCredential(ctx, user, "local")
	if err != nil {
		return nil, "", time.Time{}, fmt.Errorf("failed to get user roles: %w", err)
	}

	expiresAt := time.Now().Add(time.Duration(m.config.SessionTimeout) * time.Second)
	token, err := m.generateJWT(user.ID, user.Username, roleNames, expiresAt)
	if err != nil {
		return nil, "", time.Time{}, err
	}

	// Create session
	session := &db.Session{
		ID:           uuid.New().String(),
		UserID:       user.ID,
		Token:        token,
		ExpiresAt:    expiresAt,
		AuthProvider: "local",
	}
	if err := m.store.CreateSession(ctx, session); err != nil {
		return nil, "", time.Time{}, err
	}

	// Update last login
	now := time.Now()
	user.LastLogin = &now
	_ = m.store.UpdateUserLastLogin(ctx, user.ID, now)

	return roleNames, token, expiresAt, nil
}

func (m *Manager) ValidateSession(ctx context.Context, token string) (*AuthenticatedUser, error) {
	if token == "" {
		return nil, ErrInvalidToken
	}

	// Validate JWT
	claims, err := m.validateJWT(token)
	if err != nil {
		return nil, err
	}

	// Get session from database
	session, err := m.store.GetSession(ctx, token)
	if err != nil {
		return nil, ErrSessionExpired
	}

	userID, _ := claims["user_id"].(string)
	if session.UserID != userID {
		return nil, ErrInvalidToken
	}

	// Get user
	user, err := m.store.GetUser(ctx, userID)
	if err != nil {
		return nil, err
	}

	if !user.IsActive {
		return nil, ErrUserNotActive
	}

	// Get roles
	roleNames, err := m.roleNamesForCredential(ctx, user, session.AuthProvider)
	if err != nil {
		return nil, err
	}

	provider := session.AuthProvider
	if provider == "" {
		provider = user.AuthProvider
	}
	authUser := &AuthenticatedUser{
		ID:              user.ID,
		Username:        user.Username,
		Roles:           roleNames,
		Provider:        provider,
		SessionID:       session.ID,
		SessionProvider: session.AuthProvider,
	}
	if user.Email != nil {
		authUser.Email = *user.Email
	}

	return authUser, nil
}

func (m *Manager) roleNamesForCredential(ctx context.Context, user *db.User, provider string) ([]string, error) {
	if user.AuthProvider != "local" {
		return m.store.GetUserRoleNames(ctx, user.ID)
	}
	switch provider {
	case oidcSource:
		return m.store.GetUserRoleNamesBySource(ctx, user.ID, oidcSource)
	case "":
		// Older sessions on a linked account cannot prove which side issued
		// them. A fresh sign-in restores the appropriate role boundary.
		if isLinkedLocalAccount(user) {
			return nil, ErrSessionExpired
		}
	}
	return m.store.GetUserLocalRoleNames(ctx, user.ID)
}

func isLinkedLocalAccount(user *db.User) bool {
	return user.AuthProvider == "local" && user.OIDCSubject != "" && user.OIDCIssuer != ""
}

func (m *Manager) Logout(ctx context.Context, token string) error {
	return m.store.DeleteSession(ctx, token)
}

func (m *Manager) CreateLocalUser(ctx context.Context, username, email, password string) (*db.User, error) {
	if err := ValidatePassword(password); err != nil {
		return nil, err
	}

	hashedPassword, err := hashPassword(password)
	if err != nil {
		return nil, err
	}

	var emailPtr *string
	if email != "" {
		emailPtr = &email
	}

	user := &db.User{
		ID:           uuid.New().String(),
		Username:     username,
		Email:        emailPtr,
		PasswordHash: hashedPassword,
		AuthProvider: "local",
		IsActive:     true,
	}

	if err := m.store.CreateUser(ctx, user); err != nil {
		return nil, err
	}

	return user, nil
}

func (m *Manager) ChangePassword(ctx context.Context, userID, oldPassword, newPassword string) error {
	user, err := m.store.GetUser(ctx, userID)
	if err != nil {
		return err
	}

	if user.AuthProvider != "local" {
		return errors.New("password change only available for local auth users")
	}

	if !checkPassword(user.PasswordHash, oldPassword) {
		return ErrInvalidCredentials
	}

	if err := ValidatePassword(newPassword); err != nil {
		return err
	}

	hashedPassword, err := hashPassword(newPassword)
	if err != nil {
		return err
	}

	return m.store.UpdateUserPassword(ctx, user.ID, hashedPassword)
}

// InvalidateUserSessions deletes every stored session for userID except the one
// identified by exceptToken (pass "" to delete all). It is called after a
// password change so a stolen session cannot outlive the credential rotation.
func (m *Manager) InvalidateUserSessions(ctx context.Context, userID, exceptToken string) error {
	return m.store.DeleteUserSessionsExcept(ctx, userID, exceptToken)
}

func (m *Manager) AnonymousUser() *AuthenticatedUser {
	return &AuthenticatedUser{
		ID:       "anonymous",
		Username: "anonymous",
		Roles:    []string{"anonymous"},
		Provider: "anonymous",
	}
}

func (m *Manager) IsAnonymousAccessEnabled() bool {
	return m.config.AnonymousAccess
}

func (m *Manager) IsAnyAuthEnabled() bool {
	return m.config.Local.Enabled || m.config.OIDC.Enabled
}

// AuthenticateFromHeader validates the bearer token from an Authorization header value.
// Handles session tokens, API tokens, no-auth bypass, and anonymous access.
func (m *Manager) AuthenticateFromHeader(ctx context.Context, authHeader string) (*AuthenticatedUser, error) {
	if !m.IsAnyAuthEnabled() {
		// Fail closed unless the operator explicitly opted into running with
		// no authentication (auth.allow_no_auth). Previously this granted
		// every caller full admin, so disabling local auth while OIDC was
		// misconfigured silently opened the panel.
		if !m.allowNoAuth {
			return nil, ErrNoAuthProvider
		}
		return &AuthenticatedUser{
			ID: "admin", Username: "admin", Roles: []string{"admin"}, Provider: "none",
		}, nil
	}

	token := ""
	if authHeader != "" {
		token = strings.TrimPrefix(strings.TrimPrefix(authHeader, "Bearer "), "bearer ")
	}

	if token != "" {
		if strings.HasPrefix(token, "dp_") {
			return m.ValidateAPIToken(ctx, token)
		}
		return m.ValidateSession(ctx, token)
	}

	if m.IsAnonymousAccessEnabled() {
		return m.AnonymousUser(), nil
	}

	return nil, ErrInvalidToken
}

func (m *Manager) IsLocalAuthEnabled() bool {
	return m.config.Local.Enabled
}

// NoAuthAllowed reports whether the operator explicitly permitted the panel to
// run without any authentication provider.
func (m *Manager) NoAuthAllowed() bool {
	return m.allowNoAuth
}

func (m *Manager) IsRegistrationAllowed() bool {
	return m.config.Local.Enabled && m.config.Local.AllowRegistration
}

func (m *Manager) GetConfig() *config.AuthConfig {
	return m.config
}

// loadSettingOverrides reads SystemSetting overrides from the DB and applies
// them to the in-memory config, so DB values take precedence over config.yaml.
func (m *Manager) loadSettingOverrides(ctx context.Context) {
	if v, err := m.store.GetSystemSetting(ctx, settingLocalEnabled); err == nil {
		if b, err := strconv.ParseBool(v); err == nil {
			m.config.Local.Enabled = b
		}
	}
	if v, err := m.store.GetSystemSetting(ctx, settingAllowRegistration); err == nil {
		if b, err := strconv.ParseBool(v); err == nil {
			m.config.Local.AllowRegistration = b
		}
	}
	if v, err := m.store.GetSystemSetting(ctx, settingAnonymousAccess); err == nil {
		if b, err := strconv.ParseBool(v); err == nil {
			m.config.AnonymousAccess = b
		}
	}
	if v, err := m.store.GetSystemSetting(ctx, settingSessionTimeout); err == nil {
		if i, err := strconv.Atoi(v); err == nil && i > 0 {
			m.config.SessionTimeout = i
		}
	}
}

// UpdateSettings updates mutable auth settings. Only non-nil parameters are applied.
func (m *Manager) UpdateSettings(ctx context.Context, localEnabled, allowReg, anonAccess *bool, sessionTimeout *int32) error {
	// Validate session timeout
	if sessionTimeout != nil && *sessionTimeout < 300 {
		return ErrSessionTimeoutMin
	}

	// Refuse to disable the last authentication provider unless the operator
	// explicitly allowed running without authentication.
	if localEnabled != nil && !*localEnabled && !m.config.OIDC.Enabled && !m.allowNoAuth {
		return ErrNoAuthProvider
	}

	// Persist and apply each provided field
	if localEnabled != nil {
		if err := m.store.SetSystemSetting(ctx, settingLocalEnabled, strconv.FormatBool(*localEnabled)); err != nil {
			return fmt.Errorf("failed to save local auth setting: %w", err)
		}
		m.config.Local.Enabled = *localEnabled
	}

	if allowReg != nil {
		if err := m.store.SetSystemSetting(ctx, settingAllowRegistration, strconv.FormatBool(*allowReg)); err != nil {
			return fmt.Errorf("failed to save registration setting: %w", err)
		}
		m.config.Local.AllowRegistration = *allowReg
	}

	if anonAccess != nil {
		if err := m.store.SetSystemSetting(ctx, settingAnonymousAccess, strconv.FormatBool(*anonAccess)); err != nil {
			return fmt.Errorf("failed to save anonymous access setting: %w", err)
		}
		m.config.AnonymousAccess = *anonAccess
	}

	if sessionTimeout != nil {
		if err := m.store.SetSystemSetting(ctx, settingSessionTimeout, strconv.Itoa(int(*sessionTimeout))); err != nil {
			return fmt.Errorf("failed to save session timeout setting: %w", err)
		}
		m.config.SessionTimeout = int(*sessionTimeout)
	}

	return nil
}

// Creates a new API token for a user. Plaintext is returned, SHA-256 hash is stored
func (m *Manager) CheckAPITokenAccess(ctx context.Context, userID string) error {
	// Tokens tied to a local account authenticate with locally owned grants.
	// A linked OIDC session cannot turn its IdP grant into a local credential.
	if caller := GetUserFromContext(ctx); caller != nil && caller.ID == userID && caller.SessionProvider == oidcSource {
		user, err := m.store.GetUser(ctx, userID)
		if err != nil {
			return err
		}
		if isLinkedLocalAccount(user) {
			return ErrLocalAPITokenSession
		}
	}
	return nil
}

func (m *Manager) GenerateAPIToken(ctx context.Context, userID, name string, expiresInDays *int32) (string, *db.APIToken, error) {
	if err := m.CheckAPITokenAccess(ctx, userID); err != nil {
		return "", nil, err
	}
	// Generate 32 random bytes
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("failed to generate token: %w", err)
	}

	plaintext := "dp_" + base64.RawURLEncoding.EncodeToString(raw)

	// SHA-256 hash for storage
	hash := sha256.Sum256([]byte(plaintext))
	hashHex := hex.EncodeToString(hash[:])

	var expiresAt *time.Time
	if expiresInDays != nil && *expiresInDays > 0 {
		t := time.Now().Add(time.Duration(*expiresInDays) * 24 * time.Hour)
		expiresAt = &t
	}

	token := &db.APIToken{
		ID:        uuid.New().String(),
		UserID:    userID,
		Name:      name,
		TokenHash: hashHex,
		ExpiresAt: expiresAt,
	}

	if err := m.store.CreateAPIToken(ctx, token); err != nil {
		return "", nil, fmt.Errorf("failed to store api token: %w", err)
	}

	return plaintext, token, nil
}

// Creates API token for a module, tied to the creating user's identity
func (m *Manager) GenerateModuleToken(ctx context.Context, userID, moduleName, moduleID string) (string, *db.APIToken, error) {
	tokenName := fmt.Sprintf("module:%s:%s", moduleName, moduleID)
	plaintext, token, err := m.GenerateAPIToken(ctx, userID, tokenName, nil)
	if err != nil {
		return "", nil, err
	}

	// Mark as module token
	token.IsModuleToken = true
	if err := m.store.DB().WithContext(ctx).Save(token).Error; err != nil {
		return "", nil, fmt.Errorf("failed to mark token as module token: %w", err)
	}

	return plaintext, token, nil
}

// Validates a raw API token (dp_...) and returns the authenticated user.
func (m *Manager) ValidateAPIToken(ctx context.Context, rawToken string) (*AuthenticatedUser, error) {
	if !strings.HasPrefix(rawToken, "dp_") {
		return nil, ErrInvalidToken
	}

	// Hash the incoming token
	hash := sha256.Sum256([]byte(rawToken))
	hashHex := hex.EncodeToString(hash[:])

	// Look up by hash
	apiToken, err := m.store.GetAPITokenByHash(ctx, hashHex)
	if err != nil {
		return nil, ErrAPITokenNotFound
	}

	// Check expiry
	if apiToken.ExpiresAt != nil && apiToken.ExpiresAt.Before(time.Now()) {
		return nil, ErrAPITokenExpired
	}

	// Resolve user
	user, err := m.store.GetUser(ctx, apiToken.UserID)
	if err != nil {
		return nil, fmt.Errorf("failed to get token user: %w", err)
	}

	if !user.IsActive {
		return nil, ErrUserNotActive
	}

	// Get roles
	roleNames, err := m.roleNamesForCredential(ctx, user, "local")
	if err != nil {
		return nil, fmt.Errorf("failed to get user roles: %w", err)
	}

	// Background-update last_used_at
	go func() {
		_ = m.store.UpdateAPITokenLastUsed(context.Background(), apiToken.ID)
	}()

	authUser := &AuthenticatedUser{
		ID:       user.ID,
		Username: user.Username,
		Roles:    roleNames,
		Provider: user.AuthProvider,
	}
	if user.Email != nil {
		authUser.Email = *user.Email
	}

	return authUser, nil
}

func (m *Manager) GetRecoveryKey() string {
	return m.recoveryKey
}

// RecoveryKeyCreated reports whether this process generated a new key.
// Later starts adopt the stored key and must not print it again.
func (m *Manager) RecoveryKeyCreated() bool {
	return m.recoveryKeyCreated
}

// loadRecoveryKey prefers the system setting, then an existing recovery.key
// file, and generates only when neither exists (MINE-209).
func (m *Manager) loadRecoveryKey(ctx context.Context) error {
	stored, err := m.store.GetSystemSetting(ctx, recoveryKeySettingKey)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("read recovery key setting: %w", err)
	}
	if err != nil {
		stored = ""
	}
	stored = strings.TrimSpace(stored)
	if stored != "" {
		m.recoveryKey = stored
		return m.syncRecoveryKeyFile(stored)
	}
	if m.config != nil && m.config.RecoveryKeyFile != "" {
		raw, readErr := os.ReadFile(m.config.RecoveryKeyFile)
		if readErr == nil {
			if key := strings.TrimSpace(string(raw)); key != "" {
				m.recoveryKey = key
				if err := m.store.SetSystemSetting(ctx, recoveryKeySettingKey, key); err != nil {
					return fmt.Errorf("persist recovery key from file: %w", err)
				}
				return nil
			}
		} else if !os.IsNotExist(readErr) {
			return fmt.Errorf("read recovery key file: %w", readErr)
		}
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Errorf("generate recovery key: %w", err)
	}
	key := hex.EncodeToString(buf)
	if err := m.store.SetSystemSetting(ctx, recoveryKeySettingKey, key); err != nil {
		return fmt.Errorf("persist recovery key: %w", err)
	}
	if err := m.syncRecoveryKeyFile(key); err != nil {
		return err
	}
	m.recoveryKey = key
	m.recoveryKeyCreated = true
	return nil
}

func (m *Manager) syncRecoveryKeyFile(key string) error {
	if m.config == nil || m.config.RecoveryKeyFile == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(m.config.RecoveryKeyFile), 0o700); err != nil {
		return fmt.Errorf("create recovery key dir: %w", err)
	}
	return os.WriteFile(m.config.RecoveryKeyFile, []byte(key), 0o600)
}

// RotateRecoveryKey replaces the break-glass key. The previous key stops working.
func (m *Manager) RotateRecoveryKey(ctx context.Context) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate recovery key: %w", err)
	}
	key := hex.EncodeToString(buf)
	if err := m.store.SetSystemSetting(ctx, recoveryKeySettingKey, key); err != nil {
		return "", fmt.Errorf("persist recovery key: %w", err)
	}
	if err := m.syncRecoveryKeyFile(key); err != nil {
		return "", err
	}
	m.recoveryKey = key
	m.recoveryKeyCreated = true
	return key, nil
}

func (m *Manager) UseRecoveryKey(ctx context.Context, key string) error {
	if m.recoveryKey == "" || subtle.ConstantTimeCompare([]byte(key), []byte(m.recoveryKey)) != 1 {
		return ErrInvalidRecoveryKey
	}
	if err := m.store.ResetAllUsers(ctx); err != nil {
		return fmt.Errorf("failed to reset users: %w", err)
	}
	if err := m.store.SetSystemSetting(ctx, recoveryKeySettingKey, ""); err != nil {
		return fmt.Errorf("clear recovery key: %w", err)
	}
	if m.config != nil && m.config.RecoveryKeyFile != "" {
		if err := os.Remove(m.config.RecoveryKeyFile); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove recovery key file: %w", err)
		}
	}
	m.recoveryKey = ""
	return nil
}

func (m *Manager) generateJWT(userID, username string, roles []string, expiresAt time.Time) (string, error) {
	claims := jwt.MapClaims{
		"user_id":  userID,
		"username": username,
		"roles":    roles,
		"exp":      expiresAt.Unix(),
		"iat":      time.Now().Unix(),
		// jti makes every issued token unique. Without it, two logins by the
		// same user within the same wall-clock second produced byte-identical
		// JWTs, and the second CreateSession failed on sessions.token UNIQUE.
		"jti": uuid.New().String(),
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString(m.jwtSecret)
}

func (m *Manager) validateJWT(tokenString string) (jwt.MapClaims, error) {
	token, err := jwt.Parse(tokenString, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return m.jwtSecret, nil
	})

	if err != nil {
		return nil, err
	}

	if claims, ok := token.Claims.(jwt.MapClaims); ok && token.Valid {
		if exp, ok := claims["exp"].(float64); ok {
			if time.Now().Unix() > int64(exp) {
				return nil, ErrSessionExpired
			}
		}
		return claims, nil
	}

	return nil, ErrInvalidToken
}

func hashPassword(password string) (string, error) {
	bytes, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(bytes), err
}

func checkPassword(hashedPassword, password string) bool {
	err := bcrypt.CompareHashAndPassword([]byte(hashedPassword), []byte(password))
	return err == nil
}

// dummyPasswordHash is a bcrypt hash at the cost new passwords are stored
// with. verifyPassword compares against it when there is no usable stored
// hash; the result is always discarded. NewManager generates it once at
// startup so the hashing cost never lands on a login request.
var dummyPasswordHash = sync.OnceValue(func() string {
	hash, err := hashPassword("carbon-panel-login-timing-equalizer")
	if err != nil {
		// Unreachable: the input is short and DefaultCost is valid.
		panic(fmt.Sprintf("auth: generate dummy password hash: %v", err))
	}
	return hash
})

// verifyPassword reports whether password matches the stored bcrypt hash. It
// performs exactly one bcrypt comparison on every call: a missing or
// malformed hash (an unknown user, or an account without a local password)
// is replaced by dummyPasswordHash and always reports false. A cheap early
// return there would let response time reveal which usernames exist.
func (m *Manager) verifyPassword(hash, password string) bool {
	compare := checkPassword
	if m.comparePassword != nil {
		compare = m.comparePassword
	}
	if _, err := bcrypt.Cost([]byte(hash)); err != nil {
		compare(dummyPasswordHash(), password)
		return false
	}
	return compare(hash, password)
}
