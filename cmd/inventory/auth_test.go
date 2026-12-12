package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

type authTestSession struct {
	accountID int64
	expires   time.Time
}

type authTestStore struct {
	accounts map[string]authAccount
	sessions map[[authHashSize]byte]authTestSession
	err      error
}

func (s *authTestStore) account(_ context.Context, login string) (authAccount, error) {
	if s.err != nil {
		return authAccount{}, s.err
	}
	account, ok := s.accounts[login]
	if !ok {
		return authAccount{}, pgx.ErrNoRows
	}
	return account, nil
}

func (s *authTestStore) issue(_ context.Context, id int64, digest []byte, expiresAt time.Time) error {
	s.sessions[[authHashSize]byte(digest)] = authTestSession{accountID: id, expires: expiresAt}
	return nil
}

func (s *authTestStore) session(_ context.Context, digest []byte) (authIdentity, error) {
	if s.err != nil {
		return authIdentity{}, s.err
	}
	session := s.sessions[[authHashSize]byte(digest)]
	if !session.expires.After(time.Now()) {
		return authIdentity{}, pgx.ErrNoRows
	}
	for _, account := range s.accounts {
		if account.id == session.accountID {
			return account.authIdentity, nil
		}
	}
	return authIdentity{}, pgx.ErrNoRows
}

func TestAuthLoginSessionsAndPermissions(t *testing.T) {
	// Public synthetic password used only to exercise salting and verification.
	const password = "synthetic-test-password"
	newAccount := func(id int64, staff bool) authAccount {
		salt := authRandom(authSaltSize)
		return authAccount{authIdentity: authIdentity{id: id, staff: staff}, salt: salt, hash: authPasswordHash(password, salt)}
	}
	member, staff := newAccount(7, false), newAccount(8, true)
	if bytes.Equal(member.salt, staff.salt) || bytes.Equal(member.hash, staff.hash) {
		t.Fatal("the same fixture password should produce distinct salted hashes")
	}
	store := &authTestStore{
		accounts: map[string]authAccount{"member-a": member, "staff": staff},
		sessions: make(map[[authHashSize]byte]authTestSession),
	}
	auth := authWithStore(store)
	mux := http.NewServeMux()
	auth.register(mux)
	mux.HandleFunc("GET /member-data", auth.require(false, func(w http.ResponseWriter, r *http.Request) {
		id, staff := requestAccount(r)
		if id != member.id || staff {
			t.Errorf("unexpected member context: %d / %t", id, staff)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("POST /staff-data", auth.require(true, func(w http.ResponseWriter, r *http.Request) {
		id, isStaff := requestAccount(r)
		if id != staff.id || !isStaff {
			t.Errorf("unexpected staff context: %d / %t", id, isStaff)
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	login := func(login string) (authLoginResponse, [authHashSize]byte) {
		t.Helper()
		before := time.Now()
		response := authTestRequest(mux, "POST", "/login", `{"login":"`+login+`","password":"`+password+`"}`, "")
		if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), password) {
			t.Fatalf("login produced an unexpected response: status %d", response.Code)
		}
		var result authLoginResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal("invalid login response JSON")
		}
		if result.ExpiresAt.Before(before.Add(authSessionTTL)) || result.ExpiresAt.After(time.Now().Add(authSessionTTL)) {
			t.Fatal("session does not expire in one hour")
		}
		raw, err := base64.RawURLEncoding.DecodeString(result.Token)
		if err != nil || len(raw) != authHashSize {
			t.Fatal("invalid session token format")
		}
		digest := sha256.Sum256(raw)
		if stored := store.sessions[digest]; stored.accountID != store.accounts[login].id || !stored.expires.Equal(result.ExpiresAt) {
			t.Fatal("session persistence did not receive the token digest, account and expiry")
		}
		return result, digest
	}
	memberLogin, memberDigest := login("member-a")
	staffLogin, _ := login("staff")
	if memberLogin.Token == staffLogin.Token {
		t.Fatal("logins produced identical session tokens")
	}
	for _, tc := range []struct {
		method, path, token string
		status              int
	}{
		{"GET", "/member-data", "", http.StatusUnauthorized},
		{"GET", "/member-data", memberLogin.Token, http.StatusNoContent},
		{"POST", "/staff-data", memberLogin.Token, http.StatusForbidden},
		{"POST", "/staff-data", staffLogin.Token, http.StatusNoContent},
	} {
		response := authTestRequest(mux, tc.method, tc.path, "", tc.token)
		if response.Code != tc.status || (tc.token != "" && strings.Contains(response.Body.String(), tc.token)) {
			t.Errorf("%s %s: got status %d, want %d without a token in the response", tc.method, tc.path, response.Code, tc.status)
		}
	}
	store.sessions[memberDigest] = authTestSession{accountID: member.id, expires: time.Now().Add(-time.Minute)}
	expired := authTestRequest(mux, "GET", "/member-data", "", memberLogin.Token)
	if expired.Code != http.StatusUnauthorized || expired.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("expired session returned %d", expired.Code)
	}

	incorrect := authTestRequest(mux, "POST", "/login", `{"login":"member-a","password":"wrong-fixture"}`, "")
	unknown := authTestRequest(mux, "POST", "/login", `{"login":"unassigned","password":"wrong-fixture"}`, "")
	if incorrect.Code != http.StatusUnauthorized || unknown.Code != incorrect.Code || unknown.Body.String() != incorrect.Body.String() {
		t.Fatal("login errors for an unknown account and an incorrect password should match")
	}

	store.err = errors.New("synthetic-internal-database-detail")
	unavailable := authTestRequest(mux, "POST", "/login", `{"login":"member-a","password":"wrong-fixture"}`, "")
	if unavailable.Code != http.StatusServiceUnavailable || strings.Contains(unavailable.Body.String(), store.err.Error()) {
		t.Fatal("database failure should return a generic 503")
	}
}

func TestAuthLoginInputLimits(t *testing.T) {
	auth := authWithStore(nil)
	mux := http.NewServeMux()
	auth.register(mux)
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{"login":"member-a"}`, http.StatusBadRequest},
		{`{"login":"member-a","password":"fixture","display_name":"demo"}`, http.StatusBadRequest},
		{`{"login":"member-a","password":"fixture"}` + strings.Repeat(" ", authBodyLimit), http.StatusRequestEntityTooLarge},
	} {
		if response := authTestRequest(mux, "POST", "/login", tc.body, ""); response.Code != tc.code {
			t.Errorf("got status %d, want %d", response.Code, tc.code)
		}
	}
	now := time.Now()
	for i := 0; i < authAttemptLimit; i++ {
		if auth.retryAfter(now) != 0 {
			t.Fatal("rate limit reached early")
		}
	}
	if auth.retryAfter(now) != int(authWindow.Seconds()) || auth.retryAfter(now.Add(authWindow)) != 0 {
		t.Fatal("rate limit did not reset at expiration")
	}
}

func authTestRequest(handler http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
