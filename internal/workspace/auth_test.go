package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wodeman/sub_RAG_goagent/internal/config"

	"github.com/alicebob/miniredis/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

type testUsers struct {
	user user
	hash []byte
}

func (u *testUsers) Create(_ context.Context, username string, hash []byte) (user, error) {
	u.user = user{ID: 9007199254740993, Username: username, Status: "ACTIVE"}
	u.hash = hash
	return u.user, nil
}

func (u *testUsers) ByUsername(_ context.Context, username string) (user, []byte, error) {
	if username != u.user.Username {
		return user{}, nil, userMissing
	}
	return u.user, u.hash, nil
}

func (u *testUsers) ByID(_ context.Context, id int64) (user, error) {
	if id != u.user.ID {
		return user{}, userMissing
	}
	return u.user, nil
}

func testRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mem := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mem.Addr(), Protocol: 2, DisableIdentity: true})
	t.Cleanup(func() { client.Close() })
	return mem, client
}

type testResponse struct {
	Code string          `json:"code"`
	Info string          `json:"info"`
	Data json.RawMessage `json:"data"`
}

func request(t *testing.T, handler http.Handler, r *http.Request, status int, code string) (*httptest.ResponseRecorder, json.RawMessage) {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s got HTTP %d, want %d: %s", r.Method, r.URL.Path, w.Code, status, w.Body)
	}
	var response testResponse
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Code != code || response.Info == "" || len(response.Data) == 0 {
		t.Fatalf("unexpected envelope: %s", w.Body)
	}
	return w, response.Data
}

func TestAuthHTTP(t *testing.T) {
	mem, cache := testRedis(t)
	users := &testUsers{}
	s := &Server{cfg: config.Config{JWTSecret: "test-signing-key", AccessTTL: time.Hour, RefreshTTL: 24 * time.Hour, CookieSecure: true},
		users: users, sessions: redisSessions{cache}}
	handler := s.Handler()
	const credentials = `{"data":{"username":"hector","password":"strong-but-test-only"}}`
	register := httptest.NewRequest("POST", "/api/v1/users/register", strings.NewReader(credentials))
	_, data := request(t, handler, register, 200, "0000")
	if !strings.Contains(string(data), `"userId":9007199254740993`) {
		t.Fatalf("ID lost numeric encoding: %s", data)
	}
	if got, err := bcrypt.Cost(users.hash); err != nil || got != 12 {
		t.Fatalf("bcrypt cost = %d, %v", got, err)
	}

	login := httptest.NewRequest("POST", "/api/v1/users/login", strings.NewReader(credentials))
	response, data := request(t, handler, login, 200, "0000")
	var session loginResponse
	if err := json.Unmarshal(data, &session); err != nil {
		t.Fatal(err)
	}
	access, err := s.parseToken(session.Token, "ACCESS")
	if err != nil || access.Subject != "9007199254740993" || access.Username != "hector" || access.ID == "" ||
		access.IssuedAt == nil || session.TokenType != "Bearer" {
		t.Fatalf("unexpected login claims: %+v, %v", access, err)
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected refresh cookie, got %v", cookies)
	}
	cookie := cookies[0]
	if cookie.Name != refreshCookie || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode ||
		cookie.Path != "/api/v1/users" || cookie.MaxAge != 86400 || strings.Contains(string(data), cookie.Value) {
		t.Fatalf("unexpected cookie attributes: %s", cookie)
	}
	refresh, err := s.parseToken(cookie.Value, "REFRESH")
	if err != nil || refresh.SessionID != access.SessionID || refresh.SessionExpiresAt != access.SessionExpiresAt ||
		refresh.ID == access.ID || refresh.ExpiresAt.Unix() != refresh.SessionExpiresAt {
		t.Fatalf("unexpected refresh claims: %+v, %v", refresh, err)
	}

	me := func(token string, status int, code string) {
		r := httptest.NewRequest("GET", "/api/v1/users/me", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		request(t, handler, r, status, code)
	}
	me(session.Token, 200, "0000")
	me(cookie.Value, 401, "U401")
	users.user.Status = "DISABLED"
	me(session.Token, 401, "U401")
	users.user.Status = "ACTIVE"

	refreshRequest := httptest.NewRequest("POST", "/api/v1/users/refresh", nil)
	refreshRequest.AddCookie(cookie)
	_, data = request(t, handler, refreshRequest, 200, "0000")
	if err := json.Unmarshal(data, &session); err != nil {
		t.Fatal(err)
	}
	refreshed, err := s.parseToken(session.Token, "ACCESS")
	if err != nil || refreshed.SessionID != access.SessionID || refreshed.ID == access.ID {
		t.Fatalf("refresh failed: %+v, %v", refreshed, err)
	}

	logout := httptest.NewRequest("POST", "/api/v1/users/logout", nil)
	logout.AddCookie(cookie)
	response, _ = request(t, handler, logout, 200, "0000")
	cleared := response.Result().Cookies()
	ttl := mem.TTL(revokedPrefix + refresh.SessionID)
	if len(cleared) != 1 || cleared[0].MaxAge >= 0 || ttl <= 23*time.Hour || ttl > 24*time.Hour {
		t.Fatalf("logout did not clear the cookie and revoke the session: cookies=%v ttl=%v", cleared, ttl)
	}
	me(session.Token, 401, "U401")
	request(t, handler, refreshRequest, 200, "U401")
}

func TestJWTRejectsExpiredAndWrongAlgorithm(t *testing.T) {
	s := &Server{cfg: config.Config{JWTSecret: "test-signing-key"}}
	u := user{ID: 7, Username: "user"}
	now := time.Now()
	expired, err := s.signToken(u, "ACCESS", "session", now.Add(-time.Hour), now.Add(-time.Minute), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	active, err := s.signToken(u, "ACCESS", "session", now, now.Add(time.Minute), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.parseToken(active, "ACCESS")
	if err != nil {
		t.Fatal(err)
	}
	wrongAlgorithm, err := jwt.NewWithClaims(jwt.SigningMethodHS384, claims).SignedString([]byte(s.cfg.JWTSecret))
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{expired, wrongAlgorithm} {
		if _, err := s.parseToken(token, "ACCESS"); !errors.Is(err, unauthorized) {
			t.Fatalf("invalid token accepted: %v", err)
		}
	}
}
