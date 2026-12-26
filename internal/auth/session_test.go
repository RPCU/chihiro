package auth

import (
	"crypto"
	cryptorand "crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/sessions"
)

// memoryStore does what the Redis store does: the ID comes from the cookie, and
// stays on the session even when nothing is stored under it.
type memoryStore map[string]map[any]any

func (m memoryStore) Get(r *http.Request, name string) (*sessions.Session, error) {
	return sessions.GetRegistry(r).Get(m, name)
}

func (m memoryStore) New(r *http.Request, name string) (*sessions.Session, error) {
	session := sessions.NewSession(m, name)
	session.Options = &sessions.Options{Path: "/", MaxAge: 3600, HttpOnly: true}
	session.IsNew = true
	if c, err := r.Cookie(name); err == nil {
		session.ID = c.Value
		if values, ok := m[session.ID]; ok {
			session.Values, session.IsNew = maps.Clone(values), false
		}
	}
	return session, nil
}

func (m memoryStore) Save(_ *http.Request, w http.ResponseWriter, session *sessions.Session) error {
	if session.Options.MaxAge <= 0 {
		delete(m, session.ID)
		http.SetCookie(w, sessions.NewCookie(session.Name(), "", session.Options))
		return nil
	}
	if session.ID == "" {
		session.ID = cryptorand.Text()
	}
	m[session.ID] = maps.Clone(session.Values)
	http.SetCookie(w, sessions.NewCookie(session.Name(), session.ID, session.Options))
	return nil
}

// fakeIssuer signs one user in, whatever the code.
func fakeIssuer(t *testing.T) *httptest.Server {
	key, err := rsa.GenerateKey(cryptorand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := map[string]any{
			"issuer": issuer.URL, "authorization_endpoint": issuer.URL + "/a",
			"token_endpoint": issuer.URL + "/t", "jwks_uri": issuer.URL + "/k",
		}
		switch r.URL.Path {
		case "/k":
			answer = map[string]any{"keys": []map[string]any{{
				"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "1",
				"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
			}}}
		case "/t":
			claims, _ := json.Marshal(map[string]any{
				"iss": issuer.URL, "aud": "c", "sub": "victim", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
				"name": "V", "email": "v@example.org", "preferred_username": "victim", "groups": []string{"kube-admin"},
			})
			signed := b64([]byte(`{"alg":"RS256","kid":"1"}`)) + "." + b64(claims)
			sum := sha256.Sum256([]byte(signed))
			signature, _ := rsa.SignPKCS1v15(cryptorand.Reader, key, crypto.SHA256, sum[:])
			answer = map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": signed + "." + b64(signature)}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(issuer.Close)
	return issuer
}

func TestSignInSession(t *testing.T) {
	const sessionKey = "0123456789012345678901234567890123456789"
	store := memoryStore{}
	provider, err := NewOIDCProvider(&Config{IssuerURL: fakeIssuer(t).URL, ClientID: "c", ClientSecret: "s", SessionKey: sessionKey}, store)
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.ReleaseMode)
	m, router := NewMiddleware(provider), gin.New()
	router.GET("/auth/login", m.HandleLogin)
	router.GET("/auth/callback", m.HandleCallback)
	router.GET("/auth/logout", m.HandleLogout)
	router.GET("/token", m.RequireAuth(), func(c *gin.Context) {
		user, _ := GetUserFromContext(c.Request.Context())
		c.String(http.StatusOK, user.IDToken)
	})
	request := func(path string, cookie *http.Cookie) *http.Request {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("X-Forwarded-Proto", "https")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		return r
	}
	get := func(path string, cookie *http.Cookie) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, request(path, cookie))
		return w
	}
	last := func(w *httptest.ResponseRecorder) *http.Cookie {
		cookies := w.Result().Cookies()
		return cookies[len(cookies)-1]
	}

	login := get("/auth/login", nil)
	planted := last(login)
	location, _ := url.Parse(login.Header().Get("Location"))
	callback := get("/auth/callback?code=x&state="+url.QueryEscape(location.Query().Get("state")), planted)
	if callback.Code != http.StatusFound {
		t.Fatalf("sign-in failed: %d %s", callback.Code, callback.Body)
	}
	cookie := last(callback)
	if !planted.Secure || !cookie.Secure || !cookie.HttpOnly {
		t.Error("the cookie must be Secure and HttpOnly over HTTPS")
	}

	// A cookie from before the sign-in must be worth nothing afterwards.
	if w := get("/token", planted); w.Code != http.StatusUnauthorized {
		t.Errorf("the cookie from before the sign-in opens the user's session: %d", w.Code)
	}
	token := get("/token", cookie)
	if token.Code != http.StatusOK || strings.Count(token.Body.String(), ".") != 2 {
		t.Fatalf("the user has no token: %d %q", token.Code, token.Body)
	}

	if len(store) != 1 {
		t.Errorf("%d sessions stored, want only the user's", len(store))
	}

	if !m.StillSignedIn(request("/", cookie), "victim") || m.StillSignedIn(request("/", cookie), "other") {
		t.Error("StillSignedIn is wrong while signed in")
	}
	get("/auth/logout", cookie)
	if m.StillSignedIn(request("/", cookie), "victim") {
		t.Error("still signed in after signing out")
	}
}

func TestSealedSessions(t *testing.T) {
	seal := func(key string) *SealedSessions {
		s, err := NewSealedSessions(key)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	session := func(id string) *sessions.Session {
		s := sessions.NewSession(nil, "s")
		s.ID = id
		return s
	}
	mine := session("one")
	mine.Values["user_id_token"], mine.Values["user_groups"] = "a.b.c", "kube-admin"
	stored, err := seal("k1").Serialize(mine)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(stored), "a.b.c") || strings.Contains(string(stored), "kube-admin") {
		t.Error("the session is readable in the store")
	}
	open := func(key, id string, data []byte) map[any]any {
		s := session(id)
		if err := seal(key).Deserialize(data, s); err != nil {
			t.Error(err)
		}
		return s.Values
	}
	if got := open("k1", "one", stored); got["user_id_token"] != "a.b.c" || got["user_groups"] != "kube-admin" {
		t.Errorf("got %v", got)
	}
	tampered := append([]byte{}, stored...)
	tampered[len(tampered)-1] ^= 1
	for name, got := range map[string]map[any]any{
		"another session": open("k1", "two", stored),
		"another key":     open("k2", "one", stored),
		"tampered with":   open("k1", "one", tampered),
		"never sealed":    open("k1", "one", []byte("made up by someone with access to the store")),
		"empty":           open("k1", "one", nil),
	} {
		if len(got) != 0 {
			t.Errorf("%s: opened as %v", name, got)
		}
	}
}
