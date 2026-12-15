package workspace

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

const (
	refreshCookie = "hex_workspace_refresh_token"
	revokedPrefix = "auth:revoked:session:"
)

var (
	userMissing     = apiError{"U404", "用户不存在"}
	badCredentials  = apiError{"U401", "用户名或密码错误"}
	userUnavailable = apiError{"U403", "账号当前不可用"}
)

type user struct {
	ID       int64  `json:"userId"`
	Username string `json:"username"`
	Status   string `json:"status"`
}

type credentialsInput struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type UserRepository interface {
	Create(context.Context, string, []byte) (user, error)
	ByUsername(context.Context, string) (user, []byte, error)
	ByID(context.Context, int64) (user, error)
}

type mysqlUsers struct{ db *sql.DB }

type loginResponse struct {
	user
	Token     string `json:"token"`
	TokenType string `json:"tokenType"`
}

type tokenClaims struct {
	jwt.RegisteredClaims
	Username         string `json:"username"`
	TokenType        string `json:"token_type"`
	SessionID        string `json:"session_id"`
	SessionExpiresAt int64  `json:"session_expires_at"`
}

func (c tokenClaims) userID() int64 {
	id, _ := positiveID(c.Subject)
	return id
}

func (s *Server) signToken(u user, kind, session string, issuedAt, expires, sessionExpires time.Time) (string, error) {
	claims := tokenClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: strconv.FormatInt(u.ID, 10),
			ID:      uuid.NewString(), IssuedAt: jwt.NewNumericDate(issuedAt), ExpiresAt: jwt.NewNumericDate(expires),
		},
		Username: u.Username, TokenType: kind, SessionID: session, SessionExpiresAt: sessionExpires.Unix(),
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.cfg.JWTSecret))
}

func (s *Server) parseToken(raw, kind string) (tokenClaims, error) {
	var claims tokenClaims
	_, err := jwt.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) {
		return []byte(s.cfg.JWTSecret), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	if err != nil || claims.TokenType != kind || claims.userID() == 0 || claims.ID == "" ||
		claims.SessionID == "" || claims.Username == "" || claims.IssuedAt == nil ||
		claims.SessionExpiresAt <= time.Now().Unix() || claims.ExpiresAt.Unix() > claims.SessionExpiresAt {
		return tokenClaims{}, unauthorized
	}
	return claims, nil
}

func (s *Server) authenticate(r *http.Request) (tokenClaims, error) {
	authorization := strings.Fields(r.Header.Get("Authorization"))
	if len(authorization) != 2 || !strings.EqualFold(authorization[0], "Bearer") {
		return tokenClaims{}, unauthorized
	}
	claims, err := s.parseToken(authorization[1], "ACCESS")
	if err != nil {
		return tokenClaims{}, err
	}
	if err := s.checkRevoked(r.Context(), claims.SessionID); err != nil {
		return tokenClaims{}, err
	}
	u, err := s.users.ByID(r.Context(), claims.userID())
	if errors.Is(err, userMissing) || (err == nil && u.Status != "ACTIVE") {
		return tokenClaims{}, unauthorized
	}
	return claims, err
}

func (s *Server) checkRevoked(ctx context.Context, sid string) error {
	revoked, err := s.sessions.Revoked(ctx, sid)
	if err != nil {
		return err
	}
	if revoked {
		return unauthorized
	}
	return nil
}

type redisSessions struct{ client *redis.Client }

func (s redisSessions) Revoked(ctx context.Context, sid string) (bool, error) {
	count, err := s.client.Exists(ctx, revokedPrefix+sid).Result()
	return count != 0, err
}

func (s redisSessions) Revoke(ctx context.Context, sid string, ttl time.Duration) error {
	return s.client.Set(ctx, revokedPrefix+sid, "1", ttl).Err()
}

func validateCredentials(data credentialsInput) (credentialsInput, error) {
	data.Username = strings.TrimSpace(data.Username)
	if data.Username == "" {
		return data, apiError{"U400", "用户名不能为空"}
	}
	if strings.TrimSpace(data.Password) == "" {
		return data, apiError{"U400", "密码不能为空"}
	}
	if utf8.RuneCountInString(data.Username) > 64 {
		return data, invalid
	}
	return data, nil
}

// Spring BCrypt and Go bcrypt both use the first 72 password bytes.
func passwordBytes(password string) []byte { return []byte(password[:min(len(password), 72)]) }

func (s *Server) register(w http.ResponseWriter, r *http.Request, _, _ int64) (any, error) {
	data, err := readData[credentialsInput](w, r, 1<<20)
	if err != nil {
		return nil, err
	}
	data, err = validateCredentials(data)
	if err != nil {
		return nil, err
	}
	hash, err := bcrypt.GenerateFromPassword(passwordBytes(data.Password), 12)
	if err != nil {
		return nil, err
	}
	return s.users.Create(r.Context(), data.Username, hash)
}

func (s mysqlUsers) Create(ctx context.Context, username string, hash []byte) (user, error) {
	result, err := s.db.ExecContext(ctx, "INSERT INTO user (username,password_hash,status) VALUES (?,?,0)", username, hash)
	if duplicate(err) {
		return user{}, apiError{"U409", "用户名已存在"}
	}
	if err != nil {
		return user{}, err
	}
	id, err := result.LastInsertId()
	return user{ID: id, Username: username, Status: "ACTIVE"}, err
}

func (s *Server) login(w http.ResponseWriter, r *http.Request, _, _ int64) (any, error) {
	data, err := readData[credentialsInput](w, r, 1<<20)
	if err != nil {
		return nil, err
	}
	data, err = validateCredentials(data)
	if err != nil {
		return nil, err
	}
	u, hash, err := s.users.ByUsername(r.Context(), data.Username)
	if errors.Is(err, userMissing) {
		return nil, badCredentials
	}
	if err != nil {
		return nil, err
	}
	if u.Status != "ACTIVE" {
		return nil, apiError{"U403", "账号当前不可登录"}
	}
	if err := bcrypt.CompareHashAndPassword(hash, passwordBytes(data.Password)); err != nil {
		return nil, badCredentials
	}

	sid, now := uuid.NewString(), time.Now()
	until := now.Add(s.cfg.RefreshTTL)
	access, err := s.signToken(u, "ACCESS", sid, now, earlier(now.Add(s.cfg.AccessTTL), until), until)
	if err != nil {
		return nil, err
	}
	refresh, err := s.signToken(u, "REFRESH", sid, now, until, until)
	if err != nil {
		return nil, err
	}
	s.setRefreshCookie(w, refresh, int(s.cfg.RefreshTTL/time.Second))
	return loginResponse{u, access, "Bearer"}, nil
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (s *Server) setRefreshCookie(w http.ResponseWriter, value string, maxAge int) {
	cookie := &http.Cookie{Name: refreshCookie, Value: value, Path: "/api/v1/users",
		HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteStrictMode, MaxAge: maxAge}
	if maxAge < 0 {
		cookie.Expires = time.Unix(0, 0)
	}
	http.SetCookie(w, cookie)
}

func (s *Server) refreshClaims(r *http.Request) (tokenClaims, error) {
	cookie, err := r.Cookie(refreshCookie)
	if err != nil {
		return tokenClaims{}, unauthorized
	}
	return s.parseToken(cookie.Value, "REFRESH")
}

func (s *Server) refresh(_ http.ResponseWriter, r *http.Request, _, _ int64) (any, error) {
	claims, err := s.refreshClaims(r)
	if err != nil {
		return nil, err
	}
	if err := s.checkRevoked(r.Context(), claims.SessionID); err != nil {
		return nil, err
	}
	u, err := s.users.ByID(r.Context(), claims.userID())
	if err != nil {
		return nil, err
	}
	if u.Status != "ACTIVE" {
		return nil, userUnavailable
	}
	now, until := time.Now(), time.Unix(claims.SessionExpiresAt, 0)
	access, err := s.signToken(u, "ACCESS", claims.SessionID, now, earlier(now.Add(s.cfg.AccessTTL), until), until)
	return loginResponse{u, access, "Bearer"}, err
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, _, _ int64) (any, error) {
	claims, err := s.refreshClaims(r)
	if err == nil {
		ttl := time.Until(time.Unix(claims.SessionExpiresAt, 0))
		if ttl > 0 {
			err = s.sessions.Revoke(r.Context(), claims.SessionID, ttl)
		}
	}
	if err == nil || errors.Is(err, unauthorized) {
		s.setRefreshCookie(w, "", -1)
	}
	return map[string]bool{"success": true}, err
}

func (s *Server) me(_ http.ResponseWriter, r *http.Request, userID, _ int64) (any, error) {
	return s.users.ByID(r.Context(), userID)
}

func (s mysqlUsers) ByID(ctx context.Context, id int64) (user, error) {
	var u user
	var status int
	err := s.db.QueryRowContext(ctx, "SELECT id,username,status FROM user WHERE id=?", id).Scan(&u.ID, &u.Username, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return u, userMissing
	}
	u.Status = label([]string{"ACTIVE", "DISABLED"}, status)
	return u, err
}

func (s mysqlUsers) ByUsername(ctx context.Context, username string) (user, []byte, error) {
	var u user
	var hash []byte
	var status int
	err := s.db.QueryRowContext(ctx, "SELECT id,username,password_hash,status FROM user WHERE username=?", username).
		Scan(&u.ID, &u.Username, &hash, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return u, nil, userMissing
	}
	u.Status = label([]string{"ACTIVE", "DISABLED"}, status)
	return u, hash, err
}
