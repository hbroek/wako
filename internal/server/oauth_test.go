package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hbroek/wako/internal/store"
)

const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk" // 43 characters

func challengeOf(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func form(kv ...string) string {
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v.Encode()
}

func asForm(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") }

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("not JSON (%d): %s", rec.Code, rec.Body.String())
	}
	return m
}

// oauthEnv is a server with sign-in and a few people in a private space "docs".
type oauthEnv struct {
	*aenv
	client string
}

func newOAuthEnv(t *testing.T) *oauthEnv {
	a := newAuthEnv(t)
	a.user("alice", false)
	a.user("bob", false)
	a.user("carol", false)
	docs := a.space("docs", false)
	a.st.SetMember(docs.ID, a.users["alice"].ID, "editor")
	a.st.SetMember(docs.ID, a.users["bob"].ID, "viewer")
	a.st.SetMember(docs.ID, a.users["carol"].ID, "suggester")
	if _, _, err := docs.PutPage("page", "Page", "---\ntitle: Page\n---\n\nhello", store.Refs{}, store.Cond{By: "alice"}); err != nil {
		t.Fatal(err)
	}
	e := &oauthEnv{aenv: a}
	rec := a.do("POST", "/_oauth/register", `{"client_name":"Mardo","client_uri":"https://mardo.example/","redirect_uris":["http://127.0.0.1:8765/callback"],
		"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"none","scope":"read write"}`, asJSON)
	if rec.Code != 201 {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	e.client = decode(t, rec)["client_id"].(string)
	return e
}

// signIn runs the browser part and the token request, and returns the tokens.
func (e *oauthEnv) signIn(who, scope string, port string) (access, refresh string) {
	e.t.Helper()
	j := e.login(who)
	redirect := "http://127.0.0.1:" + port + "/callback"
	rec := e.do("POST", "/_oauth/authorize", `{"client_id":"`+e.client+`","redirect_uri":"`+redirect+`","code_challenge":"`+challengeOf(verifier)+
		`","code_challenge_method":"S256","state":"st8","scope":"`+scope+`","response_type":"code","approve":true}`, asJSON, withJar(j), withCSRF(j))
	if rec.Code != 200 {
		e.t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	u, err := url.Parse(decode(e.t, rec)["redirect"].(string))
	if err != nil || !strings.HasPrefix(u.String(), redirect+"?") || u.Query().Get("state") != "st8" || u.Query().Get("code") == "" || u.Query().Get("iss") != "http://localhost:8888" {
		e.t.Fatalf("redirect %v (%v)", u, err)
	}
	rec = e.do("POST", "/_oauth/token", form("grant_type", "authorization_code", "client_id", e.client, "code", u.Query().Get("code"),
		"redirect_uri", redirect, "code_verifier", verifier), asForm)
	if rec.Code != 200 {
		e.t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	m := decode(e.t, rec)
	if m["token_type"] != "Bearer" || m["scope"] != scope || m["expires_in"].(float64) <= 0 || rec.Header().Get("Cache-Control") != "no-store" {
		e.t.Fatalf("token answer %v %v", m, rec.Header())
	}
	return m["access_token"].(string), m["refresh_token"].(string)
}

func TestOAuthDiscovery(t *testing.T) {
	a := newAuthEnv(t)
	rec := a.do("GET", "/.well-known/oauth-authorization-server", "")
	m := decode(t, rec)
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("%d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, k := range []string{"authorization_endpoint", "token_endpoint", "registration_endpoint", "revocation_endpoint"} {
		if s, _ := m[k].(string); !strings.HasPrefix(s, "http://localhost:8888/_oauth/") || !strings.HasPrefix(s, m["issuer"].(string)+"/") {
			t.Errorf("%s = %v (issuer %v)", k, m[k], m["issuer"])
		}
	}
	if m["issuer"] != "http://localhost:8888" || !contains(m["code_challenge_methods_supported"], "S256") ||
		!contains(m["grant_types_supported"], "refresh_token") || !contains(m["scopes_supported"], "write") ||
		!contains(m["token_endpoint_auth_methods_supported"], "none") || !contains(m["response_types_supported"], "code") {
		t.Errorf("document: %v", m)
	}
	// With sign-in off there is nothing to sign in to.
	e := newEnv(t)
	expect(t, e.do("GET", "/.well-known/oauth-authorization-server", ""), 404)
	expect(t, e.do("POST", "/_oauth/register", "{}", "Content-Type", "application/json"), 404)
}

func contains(v any, want string) bool {
	l, _ := v.([]any)
	for _, x := range l {
		if x == want {
			return true
		}
	}
	return false
}

func TestOAuthRegistration(t *testing.T) {
	a := newAuthEnv(t)
	bad := map[string]string{
		"a redirect off this computer": `{"redirect_uris":["https://evil.example/cb"]}`,
		"a lan address":                `{"redirect_uris":["http://192.168.0.5:9/cb"]}`,
		"localhost by name":            `{"redirect_uris":["http://localhost:9/cb"]}`,
		"two redirects":                `{"redirect_uris":["http://127.0.0.1:1/a","http://127.0.0.1:2/a"]}`,
		"none":                         `{"client_name":"x"}`,
		"a bad port":                   `{"redirect_uris":["http://127.0.0.1:99999/cb"]}`,
		"another grant":                `{"redirect_uris":["http://127.0.0.1:1/a"],"grant_types":["password"]}`,
		"another auth method":          `{"redirect_uris":["http://127.0.0.1:1/a"],"token_endpoint_auth_method":"client_secret_basic"}`,
		"another scope":                `{"redirect_uris":["http://127.0.0.1:1/a"],"scope":"admin"}`,
	}
	for name, body := range bad {
		if rec := a.do("POST", "/_oauth/register", body, asJSON); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	expect(t, a.do("POST", "/_oauth/register", `{"redirect_uris":["http://127.0.0.1:1/a"]}`, header("Content-Type", "text/plain")), 415)
	expect(t, a.do("GET", "/_oauth/register", ""), 405)

	// A client that can keep a secret gets one, and must present it.
	rec := a.do("POST", "/_oauth/register", `{"client_name":"Tool‮","redirect_uris":["http://127.0.0.1:1/a"],"token_endpoint_auth_method":"client_secret_post"}`, asJSON)
	m := decode(t, rec)
	if rec.Code != 201 || m["client_secret"] == "" || m["client_name"] != "Tool" {
		t.Fatalf("%d %v", rec.Code, m)
	}
	rec = a.do("POST", "/_oauth/token", form("grant_type", "refresh_token", "client_id", m["client_id"].(string), "refresh_token", "wako_ort_x"), asForm)
	if rec.Code != 401 || decode(t, rec)["error"] != "invalid_client" {
		t.Errorf("no secret: %d %s", rec.Code, rec.Body.String())
	}

	// Registering over and over is slowed down.
	var last int
	for i := 0; i < 25; i++ {
		last = a.do("POST", "/_oauth/register", `{"redirect_uris":["http://127.0.0.1:1/a"]}`, asJSON).Code
	}
	if last != 429 {
		t.Errorf("the 25th registration: %d", last)
	}
}

func TestOAuthAuthorizeRequest(t *testing.T) {
	e := newOAuthEnv(t)
	good := "client_id=" + e.client + "&redirect_uri=" + url.QueryEscape("http://127.0.0.1:9999/callback") + "&response_type=code&code_challenge=" +
		challengeOf(verifier) + "&code_challenge_method=S256&state=xyz&scope=read"

	// Signed out: sent to sign in, and back here afterwards.
	rec := e.do("GET", "/_oauth/authorize?"+good, "")
	if loc := rec.Header().Get("Location"); rec.Code != 303 || !strings.HasPrefix(loc, "/_ui/login?next=") || !strings.Contains(loc, "oauth%2Fauthorize") {
		t.Fatalf("signed out: %d %q", rec.Code, loc)
	}
	// Signed in: the approval page, which says who asks and what for.
	j := e.login("alice")
	rec = e.do("GET", "/_oauth/authorize?"+good, "", withJar(j))
	page := expect(t, rec, 200)
	if !strings.Contains(page, "Connect Mardo") || !strings.Contains(page, "<strong>alice</strong>") || !strings.Contains(page, "127.0.0.1:9999") || !strings.Contains(page, "mardo.example") || strings.Contains(page, "your own account at") || !strings.Contains(page, `data-client-id="`+e.client+`"`) ||
		!strings.Contains(page, "read access only") || rec.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("approval page:\n%s", page)
	}
	if got := expect(t, e.do("GET", "/_oauth/authorize?"+strings.Replace(good, "scope=read", "scope=read+write", 1), "", withJar(j)), 200); !strings.Contains(got, "Create and change pages") {
		t.Errorf("write scope not explained")
	}

	// A problem with the client or the redirect is shown, never redirected.
	for name, q := range map[string]string{
		"unknown client":   strings.Replace(good, e.client, "nope", 1),
		"another redirect": strings.Replace(good, "127.0.0.1%3A9999%2Fcallback", "127.0.0.1%3A9999%2Fother", 1),
		"offsite redirect": strings.Replace(good, "http%3A%2F%2F127.0.0.1%3A9999%2Fcallback", "https%3A%2F%2Fevil.example%2Fcallback", 1),
		"no client":        "response_type=code",
	} {
		rec := e.do("GET", "/_oauth/authorize?"+q, "", withJar(j))
		if rec.Code != 400 || rec.Header().Get("Location") != "" {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	// Other problems go back to the program that asked.
	for name, want := range map[string]struct{ from, to, err string }{
		"plain challenge": {"code_challenge_method=S256", "code_challenge_method=plain", "invalid_request"},
		"no challenge":    {"code_challenge=" + challengeOf(verifier), "x=1", "invalid_request"},
		"implicit":        {"response_type=code", "response_type=token", "unsupported_response_type"},
		"unknown scope":   {"scope=read", "scope=admin", "invalid_scope"},
	} {
		rec := e.do("GET", "/_oauth/authorize?"+strings.Replace(good, want.from, want.to, 1), "", withJar(j))
		loc, _ := url.Parse(rec.Header().Get("Location"))
		if rec.Code != 303 || loc == nil || loc.Host != "127.0.0.1:9999" || loc.Query().Get("error") != want.err || loc.Query().Get("state") != "xyz" {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	// Saying no goes back with access_denied.
	rec = e.do("POST", "/_oauth/authorize", `{"client_id":"`+e.client+`","redirect_uri":"http://127.0.0.1:1234/callback","code_challenge":"`+challengeOf(verifier)+
		`","code_challenge_method":"S256","state":"s","scope":"read","response_type":"code","approve":false}`, asJSON, withJar(j), withCSRF(j))
	if got := decode(t, rec)["redirect"].(string); !strings.Contains(got, "error=access_denied") || !strings.HasPrefix(got, "http://127.0.0.1:1234/callback?") {
		t.Errorf("denied: %s", got)
	}
	// The answer needs a signed-in browser and the anti-forgery header.
	body := `{"client_id":"` + e.client + `","redirect_uri":"http://127.0.0.1:1234/callback","code_challenge":"` + challengeOf(verifier) + `","code_challenge_method":"S256","scope":"read","response_type":"code","approve":true}`
	expect(t, e.do("POST", "/_oauth/authorize", body, asJSON), 401)
	expect(t, e.do("POST", "/_oauth/authorize", body, asJSON, withJar(j)), 403)
	// A token cannot approve another program.
	expect(t, e.do("POST", "/_oauth/authorize", body, asJSON, bearer(e.token("alice"))), 401)
}

func TestOAuthTokenExchange(t *testing.T) {
	e := newOAuthEnv(t)
	redirect := "http://127.0.0.1:8765/callback"
	approve := func() string {
		j := e.login("alice")
		rec := e.do("POST", "/_oauth/authorize", `{"client_id":"`+e.client+`","redirect_uri":"`+redirect+`","code_challenge":"`+challengeOf(verifier)+
			`","code_challenge_method":"S256","scope":"read","response_type":"code","approve":true}`, asJSON, withJar(j), withCSRF(j))
		u, _ := url.Parse(decode(t, rec)["redirect"].(string))
		return u.Query().Get("code")
	}
	exchange := func(kv ...string) *httptest.ResponseRecorder {
		return e.do("POST", "/_oauth/token", form(append([]string{"client_id", e.client}, kv...)...), asForm)
	}
	code := approve()
	if rec := exchange("grant_type", "authorization_code", "code", code, "code_verifier", "wrong"+verifier); rec.Code != 400 || decode(t, rec)["error"] != "invalid_grant" {
		t.Errorf("wrong verifier: %d %s", rec.Code, rec.Body.String())
	}
	// That attempt used the code up: a code works once.
	if rec := exchange("grant_type", "authorization_code", "code", code, "code_verifier", verifier); rec.Code != 400 {
		t.Errorf("a code used twice: %d", rec.Code)
	}
	code = approve()
	if rec := exchange("grant_type", "authorization_code", "code", code, "code_verifier", verifier, "redirect_uri", "http://127.0.0.1:1/else"); rec.Code != 400 {
		t.Errorf("another redirect: %d", rec.Code)
	}
	code = approve()
	if rec := exchange("grant_type", "authorization_code", "code", code, "code_verifier", verifier); rec.Code != 200 {
		t.Errorf("good exchange: %d %s", rec.Code, rec.Body.String())
	}
	// An expired code is refused.
	code = approve()
	e.now = e.now.Add(oauthCodeTTL + time.Second)
	if rec := exchange("grant_type", "authorization_code", "code", code, "code_verifier", verifier); rec.Code != 400 {
		t.Errorf("expired code: %d", rec.Code)
	}
	// Another program cannot use the code.
	other := decode(t, e.do("POST", "/_oauth/register", `{"redirect_uris":["http://127.0.0.1:2/cb"]}`, asJSON))["client_id"].(string)
	code = approve()
	if rec := e.do("POST", "/_oauth/token", form("grant_type", "authorization_code", "client_id", other, "code", code, "code_verifier", verifier), asForm); rec.Code != 400 {
		t.Errorf("a code of another client: %d", rec.Code)
	}
	if rec := exchange("grant_type", "password", "username", "alice"); rec.Code != 400 || decode(t, rec)["error"] != "unsupported_grant_type" {
		t.Errorf("password grant: %d", rec.Code)
	}
	expect(t, e.do("POST", "/_oauth/token", "{}", asJSON), 400)
	expect(t, e.do("GET", "/_oauth/token", ""), 405)
}

func TestOAuthTokenEditsAndAdds(t *testing.T) {
	e := newOAuthEnv(t)
	access, _ := e.signIn("alice", "read write", "8765")
	md := func(r *http.Request) { r.Header.Set("Accept", "text/markdown") }
	tok := bearer(access)

	// The page says it can be replaced, with a strong ETag and the whole text.
	rec := e.do("GET", "/docs/page", "", md, tok)
	body := expect(t, rec, 200)
	etag := rec.Header().Get("ETag")
	if !strings.Contains(rec.Header().Get("Allow"), "PUT") || etag == "" || strings.HasPrefix(etag, "W/") || !strings.HasPrefix(body, "---\ntitle: Page\n---") {
		t.Fatalf("GET: allow %q etag %q body %q", rec.Header().Get("Allow"), etag, body)
	}
	// Without the token the private space does not exist, and Allow offers no change.
	expect(t, e.do("GET", "/docs/page", "", md), 404)

	put := func(text, ifMatch string, opts ...reqOpt) *httptest.ResponseRecorder {
		return e.do("PUT", "/docs/page", text, append(opts, header("Content-Type", "text/markdown; charset=utf-8"), header("If-Match", ifMatch), tok)...)
	}
	if rec := put("---\ntitle: Page\n---\n\nchanged", etag); rec.Code != 200 || rec.Header().Get("ETag") == etag || rec.Header().Get("Location") != "" && strings.HasPrefix(rec.Header().Get("Location"), "http") {
		t.Errorf("save: %d %v", rec.Code, rec.Header())
	}
	if got := expect(t, e.do("GET", "/docs/page", "", md, tok), 200); !strings.HasSuffix(got, "changed") {
		t.Errorf("after the save: %q", got)
	}
	if rec := put("stale", etag); rec.Code != 412 {
		t.Errorf("stale save: %d", rec.Code)
	}
	if rec := e.do("PUT", "/docs/page", "x", header("Content-Type", "text/markdown")); rec.Code != 404 && rec.Code != 401 {
		t.Errorf("save without a token: %d", rec.Code)
	}

	// The index says a page can be added, and the new page is named from its title.
	rec = e.do("GET", "/docs/", "", md, tok)
	if !strings.Contains(rec.Header().Get("Allow"), "POST") {
		t.Errorf("index Allow = %q", rec.Header().Get("Allow"))
	}
	post := func(path, text string, opts ...reqOpt) *httptest.ResponseRecorder {
		return e.do("POST", path, text, append(opts, header("Content-Type", "text/markdown; charset=utf-8"), tok)...)
	}
	for _, path := range []string{"/docs/", "/docs"} { // never a redirect
		rec = post(path, "---\ntitle: My New Page!\nkeywords: []\n---\n\nbody for "+path)
		if path == "/docs/" && (rec.Code != 201 || rec.Header().Get("Location") != "/docs/my-new-page") {
			t.Errorf("POST %s: %d %q", path, rec.Code, rec.Header().Get("Location"))
		}
		if path == "/docs" && (rec.Code != 409) {
			t.Errorf("POST %s again: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	if rec := post("/docs", "---\ntitle: Other\n---\n"); rec.Code != 201 || rec.Header().Get("Location") != "/docs/other" {
		t.Errorf("POST /docs: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := post("/docs/page", "# A child title\n\nx"); rec.Code != 201 || rec.Header().Get("Location") != "/docs/page/a-child-title" {
		t.Errorf("a child by heading: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := post("/docs/", "---\ntitle: \nkeywords: []\n---\n\n"); rec.Code != 400 {
		t.Errorf("an untitled draft: %d", rec.Code)
	}
	if rec := post("/docs/", "no title here", header("Slug", "by-header")); rec.Code != 201 || rec.Header().Get("Location") != "/docs/by-header" {
		t.Errorf("a Slug header: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// The history says how it was done.
	hist := expect(t, e.do("GET", "/docs/page?history", "", header("Accept", "application/json"), tok), 200)
	if !strings.Contains(hist, "Mardo") {
		t.Errorf("history does not name the application:\n%s", hist)
	}
}

func TestOAuthReadScopeCannotWrite(t *testing.T) {
	e := newOAuthEnv(t)
	access, _ := e.signIn("alice", "read", "8765")
	tok := bearer(access)
	md := header("Accept", "text/markdown")
	rec := e.do("GET", "/docs/page", "", md, tok)
	expect(t, rec, 200)
	if allow := rec.Header().Get("Allow"); strings.Contains(allow, "PUT") || strings.Contains(allow, "POST") || strings.Contains(allow, "DELETE") {
		t.Errorf("a read token is offered %q", allow)
	}
	etag := rec.Header().Get("ETag")
	for _, c := range []struct{ method, path string }{{"PUT", "/docs/page"}, {"POST", "/docs/"}, {"DELETE", "/docs/page"}} {
		if rec := e.do(c.method, c.path, "x", header("Content-Type", "text/markdown"), header("If-Match", etag), header("Slug", "z"), tok); rec.Code != 403 {
			t.Errorf("%s %s with read scope: %d", c.method, c.path, rec.Code)
		}
	}
	// It cannot make spaces either, even for an administrator.
	a2 := newOAuthEnv(t)
	a2.user("root", true)
	rootAccess, _ := a2.signIn("root", "read", "8765")
	expect(t, a2.do("POST", "/_api/spaces", `{"slug":"x","title":"X"}`, asJSON, bearer(rootAccess)), 403)
	wAccess, _ := a2.signIn("root", "read write", "8765")
	expect(t, a2.do("POST", "/_api/spaces", `{"slug":"x","title":"X"}`, asJSON, bearer(wAccess)), 201)
}

func TestOAuthSuggestersChangesAreQueued(t *testing.T) {
	e := newOAuthEnv(t)
	access, _ := e.signIn("carol", "read write", "8765")
	tok := bearer(access)
	md := func(r *http.Request) { r.Header.Set("Accept", "text/markdown") }
	rec := e.do("GET", "/docs/page", "", md, tok)
	if !strings.Contains(rec.Header().Get("Allow"), "PUT") || rec.Header().Get("Wako-Mode") != "suggest" {
		t.Fatalf("suggester headers: %v", rec.Header())
	}
	rec = e.do("PUT", "/docs/page", "---\ntitle: Page\n---\n\nsuggested", header("Content-Type", "text/markdown; charset=utf-8"), header("If-Match", rec.Header().Get("ETag")), tok)
	m := decode(t, rec)
	if rec.Code != 202 || m["message"] != "Your change was sent to an editor." {
		t.Fatalf("PUT: %d %v", rec.Code, m)
	}
	rec = e.do("POST", "/docs/", "---\ntitle: Idea\n---\n\nhm", header("Content-Type", "text/markdown; charset=utf-8"), tok)
	if m := decode(t, rec); rec.Code != 202 || m["message"] == "" {
		t.Fatalf("POST: %d %v", rec.Code, m)
	}
	if got := expect(t, e.do("GET", "/docs/page", "", md, tok), 200); strings.Contains(got, "suggested") {
		t.Errorf("a suggestion went live")
	}
	if rec := e.do("GET", "/docs/idea", "", md, tok); rec.Code != 404 {
		t.Errorf("a suggested page exists: %d", rec.Code)
	}
}

func TestOAuthRefreshExpiryAndRevocation(t *testing.T) {
	e := newOAuthEnv(t)
	access, refresh := e.signIn("alice", "read write", "8765")
	md := header("Accept", "text/markdown")
	expect(t, e.do("GET", "/docs/page", "", md, bearer(access)), 200)

	refreshWith := func(client, rt string) *httptest.ResponseRecorder {
		return e.do("POST", "/_oauth/token", form("grant_type", "refresh_token", "client_id", client, "refresh_token", rt), asForm)
	}
	// Another program cannot use this refresh token.
	other := decode(t, e.do("POST", "/_oauth/register", `{"redirect_uris":["http://127.0.0.1:2/cb"]}`, asJSON))["client_id"].(string)
	if rec := refreshWith(other, refresh); rec.Code != 400 {
		t.Errorf("another client refreshed: %d", rec.Code)
	}
	rec := refreshWith(e.client, refresh)
	m := decode(t, rec)
	if rec.Code != 200 || m["access_token"] == access || m["refresh_token"] == refresh || m["scope"] != "read write" {
		t.Fatalf("refresh: %d %v", rec.Code, m)
	}
	access2, refresh2 := m["access_token"].(string), m["refresh_token"].(string)
	// The new tokens work; the old access token no longer does.
	expect(t, e.do("GET", "/docs/page", "", md, bearer(access2)), 200)
	if rec := e.do("GET", "/docs/page", "", md, bearer(access)); rec.Code != 401 || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "invalid_token") {
		t.Errorf("old access token: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	// The old refresh token still works for a moment, in case the answer got lost.
	rec = refreshWith(e.client, refresh)
	if rec.Code != 200 {
		t.Fatalf("old refresh token in the grace period: %d", rec.Code)
	}
	refresh2 = decode(t, rec)["refresh_token"].(string)
	// After a while it does not. The newest does, until it expires.
	e.now = e.now.Add(oauthRefreshWait + time.Minute)
	if rec := refreshWith(e.client, refresh); rec.Code != 400 {
		t.Errorf("old refresh token after the grace period: %d", rec.Code)
	}
	m = decode(t, refreshWith(e.client, refresh2))
	access3, refresh3 := m["access_token"].(string), m["refresh_token"].(string)
	if access3 == "" {
		t.Fatalf("the newest refresh token was refused")
	}
	// An access token expires; the program then refreshes.
	e.now = e.now.Add(oauthAccessTTL + time.Minute)
	if rec := e.do("GET", "/docs/page", "", md, bearer(access3)); rec.Code != 401 {
		t.Errorf("expired access token: %d", rec.Code)
	}
	m = decode(t, refreshWith(e.client, refresh3))
	access4, refresh4 := m["access_token"].(string), m["refresh_token"].(string)
	expect(t, e.do("GET", "/docs/page", "", md, bearer(access4)), 200)

	// Sign-out revokes both tokens, and asking again is not an error.
	expect(t, e.do("POST", "/_oauth/revoke", form("token", refresh4, "client_id", e.client), asForm), 200)
	expect(t, e.do("POST", "/_oauth/revoke", form("token", refresh4), asForm), 200)
	expect(t, e.do("POST", "/_oauth/revoke", form("token", "never-existed"), asForm), 200)
	expect(t, e.do("GET", "/docs/page", "", md, bearer(access4)), 401)
	if rec := refreshWith(e.client, refresh4); rec.Code != 400 {
		t.Errorf("revoked refresh token: %d", rec.Code)
	}
	// A refresh token that has run out is refused.
	access5, refresh5 := e.signIn("alice", "read", "8765")
	_ = access5
	e.now = e.now.Add(oauthRefreshTTL + time.Hour)
	if rec := refreshWith(e.client, refresh5); rec.Code != 400 {
		t.Errorf("expired refresh token: %d", rec.Code)
	}
}

func TestOAuthTokensDoNotManageAccounts(t *testing.T) {
	e := newOAuthEnv(t)
	access, _ := e.signIn("alice", "read write", "8765")
	tok := bearer(access)
	// Tokens and passwords are managed from a browser session only.
	expect(t, e.do("POST", "/_api/tokens", `{"name":"x"}`, asJSON, tok), 403)
	expect(t, e.do("PUT", "/_api/me", `{"current_password":"password-of-alice","new_password":"another-password"}`, asJSON, tok), 403)
}

// squarePNG makes a small PNG picture.
func squarePNG(t *testing.T, side int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, side, side))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestOAuthLogoIsFetchedOnceAndKept(t *testing.T) {
	good := squarePNG(t, 16)
	hits := 0
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/logo.png":
			w.Header().Set("Content-Type", "text/html") // the claimed type does not matter
			w.Write(good)
		case "/big.png":
			w.Write(append(good, make([]byte, logoMax)...))
		case "/wide.png":
			w.Write(squarePNG(t, logoSide+1))
		case "/logo.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			w.Write([]byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`))
		case "/page":
			w.Write([]byte("<html>not a picture</html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer site.Close()

	e := newOAuthEnv(t)
	e.srv.allowPrivateFetch = true // the "other site" is on this machine
	ctx := context.Background()
	if mime, data := e.srv.fetchLogo(ctx, site.URL+"/logo.png"); mime != "image/png" || !bytes.Equal(data, good) {
		t.Errorf("good logo: %q, %d bytes", mime, len(data))
	}
	for _, p := range []string{"/big.png", "/wide.png", "/logo.svg", "/page", "/missing"} {
		if mime, data := e.srv.fetchLogo(ctx, site.URL+p); mime != "" || data != nil {
			t.Errorf("%s was kept: %q", p, mime)
		}
	}
	if mime, _ := e.srv.fetchLogo(ctx, ""); mime != "" {
		t.Error("no address, yet a logo")
	}
	// Private addresses are never contacted when the server is as it is in use.
	// A fresh server is used: one that has just fetched keeps its connection for
	// a moment, and the check is made when connecting.
	fresh := newOAuthEnv(t)
	before := hits
	if mime, _ := fresh.srv.fetchLogo(ctx, site.URL+"/logo.png"); mime != "" || hits != before {
		t.Errorf("a private address was fetched (%d hits)", hits-before)
	}
}

func TestOAuthRegistrationSurvivesAnUnreachableLogo(t *testing.T) {
	a := newAuthEnv(t)
	// An https address on this machine is refused by the fetcher: no logo, still registered.
	rec := a.do("POST", "/_oauth/register", `{"client_name":"Mardo","logo_uri":"https://127.0.0.1:9/logo.png","redirect_uris":["http://127.0.0.1:1/a"]}`, asJSON)
	m := decode(t, rec)
	if rec.Code != 201 {
		t.Fatalf("%d %v", rec.Code, m)
	}
	expect(t, a.do("GET", "/_oauth/logo/"+m["client_id"].(string), ""), 404)
}

func TestOAuthApprovalPageShowsTheKeptLogo(t *testing.T) {
	e := newOAuthEnv(t)
	logo := squarePNG(t, 8)
	c := &store.OAuthClient{ID: "wako_client_logo", Name: "Logo app", RedirectURI: "http://127.0.0.1:1/cb",
		LogoURI: "https://tracker.example/logo.png", LogoType: "image/png", LogoData: logo}
	if err := e.st.CreateOAuthClient(c); err != nil {
		t.Fatal(err)
	}
	// It is served from this site, as the picture it is, and cannot run anything.
	rec := e.do("GET", "/_oauth/logo/wako_client_logo", "")
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/png" || !bytes.Equal(rec.Body.Bytes(), logo) ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(rec.Header().Get("Cache-Control"), "max-age") {
		t.Errorf("logo: %d %v", rec.Code, rec.Header())
	}
	expect(t, e.do("HEAD", "/_oauth/logo/wako_client_logo", ""), 200)
	expect(t, e.do("POST", "/_oauth/logo/wako_client_logo", ""), 405)
	expect(t, e.do("GET", "/_oauth/logo/nope", ""), 404)
	// The client without one has none.
	expect(t, e.do("GET", "/_oauth/logo/"+e.client, ""), 404)

	// The approval page uses the kept copy, never the program's own address.
	j := e.login("alice")
	q := "client_id=wako_client_logo&redirect_uri=" + url.QueryEscape("http://127.0.0.1:1/cb") + "&response_type=code&code_challenge=" +
		challengeOf(verifier) + "&code_challenge_method=S256&scope=read"
	page := expect(t, e.do("GET", "/_oauth/authorize?"+q, "", withJar(j)), 200)
	if !strings.Contains(page, `src="/_oauth/logo/wako_client_logo"`) || strings.Contains(page, "tracker.example") {
		t.Errorf("approval page:\n%s", page)
	}
	q = strings.Replace(strings.Replace(q, "wako_client_logo", e.client, 1), "%2Fcb", "%2Fcallback", 1)
	if page := expect(t, e.do("GET", "/_oauth/authorize?"+q, "", withJar(j)), 200); strings.Contains(page, "/_oauth/logo/") {
		t.Error("a logo for a client without one")
	}
}

const claudeCallback = "https://claude.ai/api/mcp/auth_callback"

func TestOAuthRegistrationOfAWebConnector(t *testing.T) {
	a := newAuthEnv(t)
	reg := func(redirect string) int {
		return a.do("POST", "/_oauth/register", `{"client_name":"Claude","redirect_uris":["`+redirect+`"],"token_endpoint_auth_method":"none"}`, asJSON).Code
	}
	// No web address is accepted until the server's owner lists it.
	if c := reg(claudeCallback); c != 400 {
		t.Errorf("claude.ai unlisted: %d", c)
	}
	a.srv.OAuthRedirects = []string{claudeCallback}
	if c := reg(claudeCallback); c != 201 {
		t.Errorf("claude.ai: %d", c)
	}
	for _, bad := range []string{"https://evil.example/api/mcp/auth_callback", "https://claude.ai/other", "https://claude.ai/api/mcp/auth_callback?x=1",
		"http://claude.ai/api/mcp/auth_callback", "https://claude.ai.evil.example/api/mcp/auth_callback"} {
		if c := reg(bad); c != 400 {
			t.Errorf("%s: %d", bad, c)
		}
	}
	// Several can be listed, each matched exactly.
	a.srv.OAuthRedirects = []string{"https://chat.example/cb"}
	if c := reg("https://chat.example/cb"); c != 201 {
		t.Errorf("configured: %d", c)
	}
	if c := reg("https://chat.example/cb2"); c != 400 {
		t.Errorf("configured, other path: %d", c)
	}
	// A registered web address has to match exactly; there is no free port.
	if !sameRedirect(claudeCallback, claudeCallback) || sameRedirect(claudeCallback, claudeCallback+"?a=1") || sameRedirect(claudeCallback, "https://claude.ai:444/api/mcp/auth_callback") {
		t.Error("sameRedirect for a web address")
	}
}

func TestOAuthSignInFromAWebConnectorAndUseOfMCP(t *testing.T) {
	e := newOAuthEnv(t)
	e.srv.OAuthRedirects = []string{claudeCallback}
	rec := e.do("POST", "/_oauth/register", `{"client_name":"Claude","redirect_uris":["`+claudeCallback+`"],"token_endpoint_auth_method":"none","scope":"read write"}`, asJSON)
	client := decode(t, rec)["client_id"].(string)
	j := e.login("alice")
	// The approval page says where the browser goes afterwards.
	q := "client_id=" + client + "&redirect_uri=" + url.QueryEscape(claudeCallback) + "&response_type=code&code_challenge=" + challengeOf(verifier) +
		"&code_challenge_method=S256&state=s1&scope=read+write&resource=" + url.QueryEscape("http://localhost:8888/_mcp")
	if page := expect(t, e.do("GET", "/_oauth/authorize?"+q, "", withJar(j)), 200); !strings.Contains(page, "<strong>claude.ai</strong>") || !strings.Contains(page, "your own account at claude.ai") {
		t.Errorf("approval page:\n%s", page)
	}
	rec = e.do("POST", "/_oauth/authorize", `{"client_id":"`+client+`","redirect_uri":"`+claudeCallback+`","code_challenge":"`+challengeOf(verifier)+
		`","code_challenge_method":"S256","state":"s1","scope":"read write","response_type":"code","approve":true}`, asJSON, withJar(j), withCSRF(j))
	u, _ := url.Parse(decode(t, rec)["redirect"].(string))
	if u == nil || u.Host != "claude.ai" || u.Path != "/api/mcp/auth_callback" || u.Query().Get("code") == "" || u.Query().Get("state") != "s1" {
		t.Fatalf("redirect %v", u)
	}
	rec = e.do("POST", "/_oauth/token", form("grant_type", "authorization_code", "client_id", client, "code", u.Query().Get("code"),
		"redirect_uri", claudeCallback, "code_verifier", verifier, "resource", "http://localhost:8888/_mcp"), asForm)
	if rec.Code != 200 {
		t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	access := decode(t, rec)["access_token"].(string)

	// Taking the address off the list stops further sign-ins to it.
	e.srv.OAuthRedirects = nil
	expect(t, e.do("GET", "/_oauth/authorize?"+q, "", withJar(j)), 400)

	// The MCP endpoint takes that token, and the tools act with alice's rights.
	call := func(tok, body string) *httptest.ResponseRecorder {
		return e.do("POST", "/_mcp", body, header("Content-Type", "application/json"), bearer(tok))
	}
	if rec := call(access, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); rec.Code != 200 || !strings.Contains(rec.Body.String(), "get_page") {
		t.Errorf("tools/list: %d %s", rec.Code, rec.Body.String())
	}
	rec = call(access, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_page","arguments":{"space":"docs","path":"page"}}}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "hello") {
		t.Errorf("get_page: %d %s", rec.Code, rec.Body.String())
	}
}

func TestMCPAnnouncesWhereToSignIn(t *testing.T) {
	a := newAuthEnv(t)
	// No token: 401 with the address of the resource description.
	rec := a.do("POST", "/_mcp", `{}`, header("Content-Type", "application/json"))
	if want := `resource_metadata="http://localhost:8888/.well-known/oauth-protected-resource/_mcp"`; rec.Code != 401 || !strings.Contains(rec.Header().Get("WWW-Authenticate"), want) {
		t.Errorf("no token: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	rec = a.do("POST", "/_mcp", `{}`, header("Content-Type", "application/json"), bearer("wako_oat_unknown"))
	if h := rec.Header().Get("WWW-Authenticate"); rec.Code != 401 || !strings.Contains(h, "invalid_token") || !strings.Contains(h, "resource_metadata=") {
		t.Errorf("bad token: %d %q", rec.Code, h)
	}
	// Other addresses keep the plain challenge.
	if h := a.do("GET", "/_api/me", "").Header().Get("WWW-Authenticate"); strings.Contains(h, "resource_metadata") {
		t.Errorf("other challenge: %q", h)
	}
	// The description, at both addresses the RFC allows.
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/_mcp"} {
		rec := a.do("GET", p, "")
		m := decode(t, rec)
		if rec.Code != 200 || m["resource"] != "http://localhost:8888/_mcp" || !contains(m["authorization_servers"], "http://localhost:8888") || !contains(m["scopes_supported"], "write") {
			t.Errorf("%s: %d %v", p, rec.Code, m)
		}
	}
	expect(t, a.do("POST", "/.well-known/oauth-protected-resource", ""), 405)
	expect(t, newEnv(t).do("GET", "/.well-known/oauth-protected-resource", ""), 404) // sign-in off
}
