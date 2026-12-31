package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/store"
)

const SessionCookieName = "llm_wiki_session"

type Manager struct {
	Store      *store.Store
	SessionTTL time.Duration
	Now        func() time.Time
}

func New(st *store.Store, ttl time.Duration) *Manager {
	if ttl <= 0 {
		ttl = 7 * 24 * time.Hour
	}
	return &Manager{Store: st, SessionTTL: ttl, Now: time.Now}
}

func (m *Manager) now() time.Time {
	if m.Now == nil {
		return time.Now().UTC()
	}
	return m.Now().UTC()
}

type AdminUser struct {
	ID       string
	Username string
}

func (m *Manager) HasAdmin(ctx context.Context) (bool, error) {
	var n int
	if err := m.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM admin_users`).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (m *Manager) InitAdmin(ctx context.Context, username, password string) (AdminUser, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return AdminUser{}, errors.New("username is required")
	}
	if len(password) < 8 {
		return AdminUser{}, errors.New("password must be at least 8 characters")
	}
	hasAdmin, err := m.HasAdmin(ctx)
	if err != nil {
		return AdminUser{}, err
	}
	if hasAdmin {
		return AdminUser{}, errors.New("admin user is already initialized")
	}
	hash, err := HashPassword(password)
	if err != nil {
		return AdminUser{}, err
	}
	id := newID()
	now := formatTime(m.now())
	_, err = m.Store.DB.ExecContext(ctx, `INSERT INTO admin_users(id, username, password_hash, created_at, updated_at) VALUES(?, ?, ?, ?, ?)`,
		id, username, hash, now, now)
	if err != nil {
		return AdminUser{}, err
	}
	return AdminUser{ID: id, Username: username}, nil
}

func (m *Manager) Authenticate(ctx context.Context, username, password string) (AdminUser, error) {
	var u AdminUser
	var hash string
	err := m.Store.DB.QueryRowContext(ctx, `SELECT id, username, password_hash FROM admin_users WHERE username = ?`, strings.TrimSpace(username)).
		Scan(&u.ID, &u.Username, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		// Perform a dummy hash comparison to reduce timing differences.
		_, _ = HashPassword(password)
		return u, model.ErrUnauthenticated("invalid username or password")
	}
	if err != nil {
		return u, err
	}
	if !VerifyPassword(hash, password) {
		return u, model.ErrUnauthenticated("invalid username or password")
	}
	return u, nil
}

func (m *Manager) ChangePassword(ctx context.Context, userID, newPassword string) error {
	if len(newPassword) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	hash, err := HashPassword(newPassword)
	if err != nil {
		return err
	}
	_, err = m.Store.DB.ExecContext(ctx, `UPDATE admin_users SET password_hash = ?, updated_at = ? WHERE id = ?`,
		hash, formatTime(m.now()), userID)
	return err
}

func (m *Manager) GetAdminByID(ctx context.Context, id string) (AdminUser, error) {
	var u AdminUser
	err := m.Store.DB.QueryRowContext(ctx, `SELECT id, username FROM admin_users WHERE id = ?`, id).Scan(&u.ID, &u.Username)
	return u, err
}

func (m *Manager) GetAdminByUsername(ctx context.Context, username string) (AdminUser, error) {
	var u AdminUser
	err := m.Store.DB.QueryRowContext(ctx, `SELECT id, username FROM admin_users WHERE username = ?`, strings.TrimSpace(username)).Scan(&u.ID, &u.Username)
	if errors.Is(err, sql.ErrNoRows) {
		return u, model.ErrNotFound("admin user not found")
	}
	return u, err
}

func (m *Manager) AdminActor(ctx context.Context, u AdminUser) model.Actor {
	return model.Actor{Type: model.ActorAdmin, ID: u.Username, Name: u.Username, Admin: true}
}

func (m *Manager) CreateSession(ctx context.Context, userID string) (token, csrf string, expires time.Time, err error) {
	token, err = randomToken(32)
	if err != nil {
		return "", "", time.Time{}, err
	}
	csrf, err = randomToken(24)
	if err != nil {
		return "", "", time.Time{}, err
	}
	now := m.now()
	expires = now.Add(m.SessionTTL)
	_, err = m.Store.DB.ExecContext(ctx, `INSERT INTO sessions(id_hash, user_id, csrf_token, expires_at, created_at) VALUES(?, ?, ?, ?, ?)`,
		hashToken(token), userID, csrf, formatTime(expires), formatTime(now))
	if err != nil {
		return "", "", time.Time{}, err
	}
	return token, csrf, expires, nil
}

type Session struct {
	User AdminUser
	CSRF string
}

func (m *Manager) GetSession(ctx context.Context, token string) (Session, error) {
	var s Session
	var expires string
	err := m.Store.DB.QueryRowContext(ctx, `SELECT u.id, u.username, s.csrf_token, s.expires_at
		FROM sessions s JOIN admin_users u ON u.id = s.user_id WHERE s.id_hash = ?`, hashToken(token)).
		Scan(&s.User.ID, &s.User.Username, &s.CSRF, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return s, model.ErrUnauthenticated("session not found")
	}
	if err != nil {
		return s, err
	}
	if parseTime(expires).Before(m.now()) {
		_ = m.DeleteSession(ctx, token)
		return s, model.ErrUnauthenticated("session expired")
	}
	return s, nil
}

func (m *Manager) DeleteSession(ctx context.Context, token string) error {
	_, err := m.Store.DB.ExecContext(ctx, `DELETE FROM sessions WHERE id_hash = ?`, hashToken(token))
	return err
}

func (m *Manager) CleanupSessions(ctx context.Context) error {
	_, err := m.Store.DB.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, formatTime(m.now()))
	return err
}

type Grant struct {
	ProjectID   string `json:"project_id"`
	ProjectSlug string `json:"project_slug"`
	ProjectName string `json:"project_name"`
	Access      string `json:"access"`
}

type Token struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Grants     []Grant    `json:"grants"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

func (m *Manager) CreateToken(ctx context.Context, name string, grants map[string]string) (string, Token, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", Token{}, model.ErrValidation("token name is required")
	}
	if len(grants) == 0 {
		return "", Token{}, model.ErrValidation("at least one project grant is required")
	}
	for projectID, access := range grants {
		if access != model.AccessRead && access != model.AccessWrite {
			return "", Token{}, model.ErrValidation("grant access must be read or write")
		}
		var exists int
		if err := m.Store.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id = ?`, projectID).Scan(&exists); err != nil {
			return "", Token{}, err
		}
		if exists == 0 {
			return "", Token{}, model.ErrValidation("project not found: " + projectID)
		}
	}
	plain, err := randomToken(32)
	if err != nil {
		return "", Token{}, err
	}
	plain = "llmw_" + plain
	id := newID()
	now := m.now()
	prefix := plain
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	tok := Token{ID: id, Name: name, Prefix: prefix, CreatedAt: now}
	err = m.Store.WithTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO api_tokens(id, name, token_hash, prefix, created_at) VALUES(?, ?, ?, ?, ?)`,
			id, name, hashToken(plain), prefix, formatTime(now)); err != nil {
			return err
		}
		for projectID, access := range grants {
			if _, err := tx.ExecContext(ctx, `INSERT INTO token_grants(token_id, project_id, access) VALUES(?, ?, ?)`,
				id, projectID, access); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", Token{}, err
	}
	tok.Grants, _ = m.tokenGrants(ctx, id)
	return plain, tok, nil
}

func (m *Manager) tokenGrants(ctx context.Context, tokenID string) ([]Grant, error) {
	rows, err := m.Store.DB.QueryContext(ctx, `SELECT g.project_id, p.slug, p.name, g.access
		FROM token_grants g JOIN projects p ON p.id = g.project_id WHERE g.token_id = ? ORDER BY p.slug`, tokenID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Grant{}
	for rows.Next() {
		var g Grant
		if err := rows.Scan(&g.ProjectID, &g.ProjectSlug, &g.ProjectName, &g.Access); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (m *Manager) ListTokens(ctx context.Context) ([]Token, error) {
	rows, err := m.Store.DB.QueryContext(ctx, `SELECT id, name, prefix, created_at, last_used_at, revoked_at FROM api_tokens ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	var tokens []Token
	for rows.Next() {
		var t Token
		var created string
		var lastUsed, revoked sql.NullString
		if err := rows.Scan(&t.ID, &t.Name, &t.Prefix, &created, &lastUsed, &revoked); err != nil {
			rows.Close()
			return nil, err
		}
		t.CreatedAt = parseTime(created)
		t.LastUsedAt = parseNullTime(lastUsed)
		t.RevokedAt = parseNullTime(revoked)
		tokens = append(tokens, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for i := range tokens {
		tokens[i].Grants, _ = m.tokenGrants(ctx, tokens[i].ID)
	}
	if tokens == nil {
		tokens = []Token{}
	}
	return tokens, nil
}

func (m *Manager) RevokeToken(ctx context.Context, id string) error {
	res, err := m.Store.DB.ExecContext(ctx, `UPDATE api_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
		formatTime(m.now()), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return model.ErrNotFound("token not found or already revoked")
	}
	return nil
}

func (m *Manager) AuthenticateToken(ctx context.Context, plaintext string) (model.Actor, error) {
	plaintext = strings.TrimSpace(plaintext)
	if plaintext == "" {
		return model.Actor{}, model.ErrUnauthenticated("missing API token")
	}
	var id, name string
	var revoked sql.NullString
	err := m.Store.DB.QueryRowContext(ctx, `SELECT id, name, revoked_at FROM api_tokens WHERE token_hash = ?`, hashToken(plaintext)).
		Scan(&id, &name, &revoked)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && revoked.Valid) {
		return model.Actor{}, model.ErrUnauthenticated("invalid or revoked API token")
	}
	if err != nil {
		return model.Actor{}, err
	}
	grants, err := m.tokenGrants(ctx, id)
	if err != nil {
		return model.Actor{}, err
	}
	gmap := make(map[string]string, len(grants))
	for _, g := range grants {
		gmap[g.ProjectID] = g.Access
	}
	_, _ = m.Store.DB.ExecContext(ctx, `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, formatTime(m.now()), id)
	return model.Actor{Type: model.ActorToken, ID: name, Name: name, Grants: gmap}, nil
}

func HashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	const (
		timeCost = 3
		memory   = 64 * 1024
		threads  = 2
		keyLen   = 32
	)
	key := argon2.IDKey([]byte(password), salt, timeCost, memory, threads, keyLen)
	return fmt.Sprintf("argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, memory, timeCost, threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

func VerifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 5 || parts[0] != "argon2id" {
		return false
	}
	var version, memory, timeCost, threads int
	if _, err := fmt.Sscanf(parts[1], "v=%d", &version); err != nil || version != argon2.Version {
		return false
	}
	if _, err := fmt.Sscanf(parts[2], "m=%d,t=%d,p=%d", &memory, &timeCost, &threads); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	actual := argon2.IDKey([]byte(password), salt, uint32(timeCost), uint32(memory), uint8(threads), uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1
}

func randomToken(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return strings.ToUpper(hex.EncodeToString(b))
}

func parseTime(v string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, v)
	return t
}

func formatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z07:00")
}

func parseNullTime(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := parseTime(v.String)
	return &t
}
