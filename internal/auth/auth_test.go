package auth

import (
	"context"
	"testing"
	"time"

	"github.com/mohemohe/llm-wiki/internal/model"
	"github.com/mohemohe/llm-wiki/internal/store"
)

func TestPasswordAndAdminLifecycle(t *testing.T) {
	hash, err := HashPassword("secret-password")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(hash, "secret-password") || VerifyPassword(hash, "wrong") {
		t.Fatal("password verification failed")
	}
	dir := t.TempDir()
	st, err := store.Open(dir + "/wiki.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m := New(st, time.Hour)
	ctx := context.Background()
	if _, err := m.InitAdmin(ctx, "admin", "password123"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.InitAdmin(ctx, "admin", "password123"); err == nil {
		t.Fatal("second admin init should fail")
	}
	u, err := m.Authenticate(ctx, "admin", "password123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Authenticate(ctx, "admin", "wrong"); err == nil {
		t.Fatal("wrong password should fail")
	}
	if err := m.ChangePassword(ctx, u.ID, "new-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Authenticate(ctx, "admin", "new-password"); err != nil {
		t.Fatal(err)
	}
	token, _, expires, err := m.CreateSession(ctx, u.ID)
	if err != nil || !expires.After(time.Now()) {
		t.Fatalf("create session: %v", err)
	}
	sess, err := m.GetSession(ctx, token)
	if err != nil || sess.User.Username != "admin" || sess.CSRF == "" {
		t.Fatalf("get session: %v %+v", err, sess)
	}
	if err := m.DeleteSession(ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := m.GetSession(ctx, token); err == nil {
		t.Fatal("deleted session should fail")
	}
}

func TestTokensAndScopes(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/wiki.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m := New(st, time.Hour)
	ctx := context.Background()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := st.DB.ExecContext(ctx, `INSERT INTO projects(id, slug, name, description, schema_md, created_at, updated_at) VALUES(?,?,?,?,?,?,?)`,
		"p1", "demo", "Demo", "", "", now, now); err != nil {
		t.Fatal(err)
	}
	plain, tok, err := m.CreateToken(ctx, "agent", map[string]string{"p1": model.AccessRead})
	if err != nil {
		t.Fatal(err)
	}
	if tok.Prefix == "" || len(tok.Grants) != 1 {
		t.Fatalf("unexpected token: %+v", tok)
	}
	actor, err := m.AuthenticateToken(ctx, plain)
	if err != nil {
		t.Fatal(err)
	}
	if !actor.CanRead("p1") || actor.CanWrite("p1") || actor.CanRead("other") {
		t.Fatalf("unexpected grants: %+v", actor.Grants)
	}
	if _, err := m.AuthenticateToken(ctx, "llmw_wrong"); err == nil {
		t.Fatal("invalid token should fail")
	}
	list, err := m.ListTokens(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("list tokens: %v %+v", err, list)
	}
	if err := m.RevokeToken(ctx, tok.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AuthenticateToken(ctx, plain); err == nil {
		t.Fatal("revoked token should fail")
	}
}
