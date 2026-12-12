package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/argon2"
)

const (
	authBodyLimit    = 64 << 10
	authPasswordMax  = 256
	authSaltSize     = 16
	authHashSize     = 32
	authSessionTTL   = time.Hour
	authDBTimeout    = 2 * time.Second
	authAttemptLimit = 30
	authWindow       = time.Minute
)

var authLoginPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

type authIdentity struct {
	id    int64
	staff bool
}

type authAccount struct {
	authIdentity
	salt []byte
	hash []byte
}

type authContextKey struct{}

type authStore interface {
	account(context.Context, string) (authAccount, error)
	issue(context.Context, int64, []byte, time.Time) error
	session(context.Context, []byte) (authIdentity, error)
}

type pgAuthStore struct{ pool *pgxpool.Pool }

func (s pgAuthStore) account(ctx context.Context, login string) (authAccount, error) {
	return readAuthAccount(s.pool.QueryRow(ctx, `
		SELECT id, staff, password_salt, password_hash FROM inventory_accounts WHERE login = $1`, login))
}

func readAuthAccount(row pgx.Row) (authAccount, error) {
	var account authAccount
	err := row.Scan(&account.id, &account.staff, &account.salt, &account.hash)
	return account, err
}

func (s pgAuthStore) issue(ctx context.Context, id int64, digest []byte, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx, `
		WITH expired AS (
		    DELETE FROM inventory_sessions WHERE expires_at <= statement_timestamp()
		)
		INSERT INTO inventory_sessions (token_hash, account_id, expires_at) VALUES ($1, $2, $3)`, digest, id, expiresAt)
	return err
}

func (s pgAuthStore) session(ctx context.Context, digest []byte) (authIdentity, error) {
	var identity authIdentity
	err := s.pool.QueryRow(ctx, `
		SELECT a.id, a.staff
		FROM inventory_sessions AS s JOIN inventory_accounts AS a ON a.id = s.account_id
		WHERE s.token_hash = $1 AND s.expires_at > statement_timestamp()`, digest).Scan(&identity.id, &identity.staff)
	return identity, err
}

type authenticator struct {
	store     authStore
	dummy     authAccount
	active    chan struct{}
	mu        sync.Mutex
	windowEnd time.Time
	attempts  int
}

func newAuth(pool *pgxpool.Pool) (*authenticator, error) {
	if err := bootstrapAuthAccounts(pool); err != nil {
		return nil, err
	}
	return authWithStore(pgAuthStore{pool: pool}), nil
}

func authWithStore(store authStore) *authenticator {
	// Unknown accounts still take the same password derivation path.
	return &authenticator{
		store:  store,
		dummy:  authAccount{salt: authRandom(authSaltSize), hash: authRandom(authHashSize)},
		active: make(chan struct{}, 2),
	}
}

func (a *authenticator) register(mux *http.ServeMux) {
	mux.HandleFunc("POST /login", a.login)
}

func (a *authenticator) login(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, authBodyLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAuthJSON(w, http.StatusRequestEntityTooLarge, authError("body_too_large"))
			return
		}
		writeAuthJSON(w, http.StatusBadRequest, authError("invalid_request"))
		return
	}
	var credentials struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&credentials) != nil || decoder.Decode(new(any)) != io.EOF ||
		!authLoginPattern.MatchString(credentials.Login) || credentials.Password == "" || len(credentials.Password) > authPasswordMax {
		writeAuthJSON(w, http.StatusBadRequest, authError("invalid_request"))
		return
	}

	select {
	case a.active <- struct{}{}:
		defer func() { <-a.active }()
	default:
		w.Header().Set("Retry-After", "1")
		writeAuthJSON(w, http.StatusTooManyRequests, authError("try_again_later"))
		return
	}
	if retry := a.retryAfter(time.Now()); retry > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeAuthJSON(w, http.StatusTooManyRequests, authError("try_again_later"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), authDBTimeout)
	defer cancel()
	account, err := a.store.account(ctx, credentials.Login)
	if errors.Is(err, pgx.ErrNoRows) {
		account = a.dummy
	} else if err != nil {
		authUnavailable(w, "account lookup")
		return
	}
	match := subtle.ConstantTimeCompare(authPasswordHash(credentials.Password, account.salt), account.hash)
	if match != 1 || account.id == 0 {
		writeAuthJSON(w, http.StatusUnauthorized, authError("invalid_credentials"))
		return
	}

	token := authRandom(authHashSize)
	digest := sha256.Sum256(token)
	expires := time.Now().UTC().Truncate(time.Microsecond).Add(authSessionTTL)
	if err := a.store.issue(ctx, account.id, digest[:], expires); err != nil {
		authUnavailable(w, "session creation")
		return
	}
	writeAuthJSON(w, http.StatusOK, authLoginResponse{Token: base64.RawURLEncoding.EncodeToString(token), ExpiresAt: expires})
}

// The single loopback demo service shares one fixed attempt window across users.
func (a *authenticator) retryAfter(now time.Time) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !now.Before(a.windowEnd) {
		a.windowEnd = now.Add(authWindow)
		a.attempts = 0
	}
	if a.attempts >= authAttemptLimit {
		return int((a.windowEnd.Sub(now) + time.Second - 1) / time.Second)
	}
	a.attempts++
	return 0
}

func (a *authenticator) require(staffOnly bool, handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		headers := r.Header.Values("Authorization")
		if len(headers) != 1 {
			writeAuthRequired(w)
			return
		}
		scheme, value, ok := strings.Cut(headers[0], " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || len(value) != base64.RawURLEncoding.EncodedLen(authHashSize) {
			writeAuthRequired(w)
			return
		}
		token, err := base64.RawURLEncoding.Strict().DecodeString(value)
		if err != nil || len(token) != authHashSize {
			writeAuthRequired(w)
			return
		}
		digest := sha256.Sum256(token)
		ctx, cancel := context.WithTimeout(r.Context(), authDBTimeout)
		identity, err := a.store.session(ctx, digest[:])
		cancel()
		if errors.Is(err, pgx.ErrNoRows) {
			writeAuthRequired(w)
			return
		}
		if err != nil {
			authUnavailable(w, "session lookup")
			return
		}
		if staffOnly && !identity.staff {
			writeAuthJSON(w, http.StatusForbidden, authError("forbidden"))
			return
		}
		handler(w, r.WithContext(context.WithValue(r.Context(), authContextKey{}, identity)))
	}
}

func requestAccount(r *http.Request) (accountID int64, staff bool) {
	account, _ := r.Context().Value(authContextKey{}).(authIdentity)
	return account.id, account.staff
}

func authPasswordHash(password string, salt []byte) []byte {
	// RFC 9106's second recommended parameter set uses 64 MiB per derivation.
	return argon2.IDKey([]byte(password), salt, 3, 64*1024, 4, authHashSize)
}

func authRandom(size int) []byte {
	value := make([]byte, size)
	rand.Read(value)
	return value
}

type authLoginResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func authError(code string) map[string]string { return map[string]string{"error": code} }

func writeAuthJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func writeAuthRequired(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeAuthJSON(w, http.StatusUnauthorized, authError("authentication_required"))
}

func authUnavailable(w http.ResponseWriter, operation string) {
	log.Printf("authentication: %s failed", operation)
	writeAuthJSON(w, http.StatusServiceUnavailable, authError("unavailable"))
}

func bootstrapAuthAccounts(pool *pgxpool.Pool) error {
	switch os.Getenv("INVENTORY_DEMO_BOOTSTRAP") {
	case "":
		return nil
	case "1":
	default:
		return errors.New("INVENTORY_DEMO_BOOTSTRAP must be 1 when set")
	}
	accounts := []struct {
		login    string
		password string
		staff    bool
	}{
		{"staff", os.Getenv("INVENTORY_DEMO_STAFF_PASSWORD"), true},
		{"member-a", os.Getenv("INVENTORY_DEMO_MEMBER_A_PASSWORD"), false},
		{"member-b", os.Getenv("INVENTORY_DEMO_MEMBER_B_PASSWORD"), false},
	}
	passwords := make(map[string]bool, len(accounts))
	for _, account := range accounts {
		if len(account.password) < 12 || len(account.password) > authPasswordMax || passwords[account.password] {
			return errors.New("demo bootstrap requires three distinct passwords of 12 to 256 bytes")
		}
		passwords[account.password] = true
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		for _, account := range accounts {
			salt := authRandom(authSaltSize)
			hash := authPasswordHash(account.password, salt)
			status, err := tx.Exec(ctx, `
				INSERT INTO inventory_accounts (login, staff, password_salt, password_hash) VALUES ($1, $2, $3, $4)
				ON CONFLICT (login) DO NOTHING`, account.login, account.staff, salt, hash)
			if err != nil {
				return err
			}
			if status.RowsAffected() == 1 {
				continue
			}
			stored, err := readAuthAccount(tx.QueryRow(ctx, `
				SELECT id, staff, password_salt, password_hash FROM inventory_accounts WHERE login = $1`, account.login))
			if err != nil || stored.staff != account.staff ||
				subtle.ConstantTimeCompare(authPasswordHash(account.password, stored.salt), stored.hash) != 1 {
				return errors.New("existing demo account differs from configuration")
			}
		}
		return nil
	})
	if err != nil {
		return errors.New("could not provision demo accounts; check schema and configuration")
	}
	return nil
}
