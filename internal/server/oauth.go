package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hbroek/wako/internal/auth"
	"github.com/hbroek/wako/internal/store"
)

// OAuth for programs that sign in on a person's behalf, such as the Mardo
// markdown browser. It follows RFC 8414 (discovery), RFC 7591 (registration),
// RFC 7636 (PKCE, S256 only) and RFC 8252 (a redirect to the same computer).
//
// The endpoints live under /_oauth/, a name no space can have. A program
// registers, sends the person to /_oauth/authorize in their browser, where
// they sign in (as they would to the site) and approve it, and trades the code
// it gets for an access token and a refresh token. The access token is then
// sent as "Authorization: Bearer" like an API token and gives the person's own
// rights, limited by the scope that was approved:
//
//	read   look at what the person may look at
//	write  also change it (a suggester's changes are still only suggestions)
//
// Registration is open (programs cannot be known in advance) but a program can
// only ask for a redirect to this computer (http://127.0.0.1:PORT/PATH), where
// a code is of no use to anyone else, and the person decides on every sign-in.

const (
	oauthAccessTTL   = time.Hour
	oauthRefreshTTL  = 60 * 24 * time.Hour
	oauthCodeTTL     = 2 * time.Minute
	oauthRefreshWait = 30 * time.Second // the old refresh token still works this long after a refresh

	accessPrefix  = "wako_oat_"
	refreshPrefix = "wako_ort_"
)

var (
	verifierRe   = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	challengeRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	stateMaxLen  = 512
	oauthNameMax = 100
)

// issuer is the address the OAuth endpoints are described at.
func (s *Server) issuer(r *http.Request) string { return s.origin(r) + s.base }

func (s *Server) oauthURL(r *http.Request, name string) string {
	return s.issuer(r) + "/_oauth/" + name
}

// oauthRoute answers /_oauth/{register,authorize,token,revoke}.
func (s *Server) oauthRoute(w http.ResponseWriter, r *http.Request, name string) {
	if s.auth == nil {
		http.Error(w, "sign-in is disabled on this server", http.StatusNotFound)
		return
	}
	switch name {
	case "register":
		s.oauthRegister(w, r)
	case "authorize":
		s.oauthAuthorize(w, r)
	case "token":
		s.oauthToken(w, r)
	case "revoke":
		s.oauthRevoke(w, r)
	default:
		if id, ok := strings.CutPrefix(name, "logo/"); ok {
			s.oauthLogo(w, r, id)
			return
		}
		http.NotFound(w, r)
	}
}

// wellKnownOAuth serves /.well-known/oauth-authorization-server.
func (s *Server) wellKnownOAuth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.auth == nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "public, max-age=300")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("Vary", "Host")
	if r.Method == http.MethodHead {
		h.Set("Content-Type", "application/json; charset=utf-8")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         s.issuer(r),
		"authorization_endpoint":                         s.oauthURL(r, "authorize"),
		"token_endpoint":                                 s.oauthURL(r, "token"),
		"registration_endpoint":                          s.oauthURL(r, "register"),
		"revocation_endpoint":                            s.oauthURL(r, "revoke"),
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_post"},
		"revocation_endpoint_auth_methods_supported":     []string{"none", "client_secret_post"},
		"scopes_supported":                               []string{"read", "write"},
		"authorization_response_iss_parameter_supported": true,
	})
}

// wellKnownResource serves the description of the MCP endpoint as an OAuth
// protected resource (RFC 9728), which tells a connector such as Claude's where
// to sign in. It is answered at /.well-known/oauth-protected-resource and, as
// the RFC says for a resource with a path, at ...-resource/_mcp.
func (s *Server) wellKnownResource(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.auth == nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "public, max-age=300")
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Cross-Origin-Resource-Policy", "cross-origin")
	h.Set("Vary", "Host")
	if r.Method == http.MethodHead {
		h.Set("Content-Type", "application/json; charset=utf-8")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 s.issuer(r) + "/_mcp",
		"authorization_servers":    []string{s.issuer(r)},
		"scopes_supported":         []string{"read", "write"},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "wako",
	})
}

// bearerChallenge is the WWW-Authenticate value for a 401. On the MCP endpoint it
// also names the resource description, so a connector can find where to sign in.
func (s *Server) bearerChallenge(r *http.Request, extra string) string {
	c := `Bearer realm="wako"` + extra
	if strings.HasSuffix(r.URL.Path, "/_mcp") && s.auth != nil {
		c += `, resource_metadata="` + s.issuer(r) + `/.well-known/oauth-protected-resource/_mcp"`
	}
	return c
}

// ---- helpers ----

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

// oneLineText cleans text a program told us about before it is shown to a person.
func oneLineText(s string, max int) string {
	s = cleanLine(s)
	if r := []rune(s); len(r) > max {
		s = string(r[:max])
	}
	return strings.TrimSpace(s)
}

func cleanLine(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			b.WriteByte(' ')
		case r >= 0x202A && r <= 0x202E, r >= 0x2066 && r <= 0x2069, r == 0x200E, r == 0x200F, r == 0x061C:
			// characters that reorder text
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// httpsURL returns u when it is a plain https address, else "".
func httpsURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || len(raw) > 500 || strings.ContainsAny(raw, " \t\r\n\"'<>\\") {
		return ""
	}
	return u.String()
}

// loopbackRedirect parses a redirect address that stays on this computer:
// http://127.0.0.1:PORT/PATH (or [::1]). Anything else is refused, because a
// code sent to another computer could be used by whoever runs it.
func loopbackRedirect(raw string) (*url.URL, bool) {
	if len(raw) > 300 || strings.ContainsAny(raw, " \t\r\n\\") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Opaque != "" || u.User != nil || u.Fragment != "" || !strings.HasPrefix(u.Path, "/") {
		return nil, false
	}
	if h := u.Hostname(); h != "127.0.0.1" && h != "::1" {
		return nil, false
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return nil, false
		}
	}
	return u, true
}

// oauthWebRedirects are the https addresses, besides this computer, that a
// program may register: the callbacks of Claude's connectors, which sign in from
// Anthropic's servers and so cannot use a local address. They are matched
// exactly. Letting any site register any https address would let it ask people
// for consent in wako's name, so more can only be added by the server's owner
// (-oauth-redirects).
var oauthWebRedirects = []string{
	"https://claude.ai/api/mcp/auth_callback",
	"https://claude.com/api/mcp/auth_callback",
}

// allowedRedirect reports whether raw may be registered as a redirect address.
func (s *Server) allowedRedirect(raw string) bool {
	if _, ok := loopbackRedirect(raw); ok {
		return true
	}
	for _, a := range oauthWebRedirects {
		if raw == a {
			return true
		}
	}
	for _, a := range s.OAuthRedirects {
		if raw == a {
			return true
		}
	}
	return false
}

// sameRedirect compares a redirect with the one that was registered. For an
// address on this computer the port may differ (RFC 8252 section 7.3): a
// program takes any free port. Any other address must be identical.
func sameRedirect(registered, got string) bool {
	if _, local := loopbackRedirect(registered); !local {
		return registered == got
	}
	a, ok1 := loopbackRedirect(registered)
	b, ok2 := loopbackRedirect(got)
	return ok1 && ok2 && a.Hostname() == b.Hostname() && a.Path == b.Path && a.RawQuery == b.RawQuery
}

func scopeSet(scope string) (read, write, ok bool) {
	for _, f := range strings.Fields(scope) {
		switch f {
		case "read":
			read = true
		case "write":
			write = true
		default:
			return false, false, false
		}
	}
	return read, write, true
}

// normScope turns a request's scope into "read" or "read write". Asking for
// nothing means read only. write includes read.
func normScope(scope string) (string, bool) {
	read, write, ok := scopeSet(scope)
	if !ok {
		return "", false
	}
	switch {
	case write:
		return "read write", true
	case read, strings.TrimSpace(scope) == "":
		return "read", true
	}
	return "", false
}

func hasScope(scope, want string) bool {
	for _, f := range strings.Fields(scope) {
		if f == want {
			return true
		}
	}
	return false
}

// ---- registration (RFC 7591) ----

func (s *Server) oauthRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	addr := "reg:" + s.clientAddr(r)
	if blocked, wait := s.auth.perReg.Blocked(addr); blocked {
		w.Header().Set("Retry-After", strconv.Itoa(int(wait/time.Second)+1))
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many registrations from this address; try again later")
		return
	}
	var in struct {
		ClientName   string   `json:"client_name"`
		ClientURI    string   `json:"client_uri"`
		LogoURI      string   `json:"logo_uri"`
		PolicyURI    string   `json:"policy_uri"`
		RedirectURIs []string `json:"redirect_uris"`
		GrantTypes   []string `json:"grant_types"`
		ResponseType []string `json:"response_types"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
		Scope        string   `json:"scope"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if len(in.RedirectURIs) != 1 {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "give exactly one redirect URI, such as http://127.0.0.1:8765/callback")
		return
	}
	if !s.allowedRedirect(in.RedirectURIs[0]) {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "the redirect URI must be http://127.0.0.1:PORT/PATH (or [::1]), an address on this computer, or a callback this server allows")
		return
	}
	for _, g := range in.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "grant_types may be authorization_code and refresh_token")
			return
		}
	}
	for _, t := range in.ResponseType {
		if t != "code" {
			oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "response_types may only be code")
			return
		}
	}
	method := in.AuthMethod
	switch method {
	case "":
		method = "none"
	case "none", "client_secret_post":
	default:
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "token_endpoint_auth_method may be none or client_secret_post")
		return
	}
	scope, ok := normScope(in.Scope)
	if !ok {
		oauthError(w, http.StatusBadRequest, "invalid_scope", "scope may contain read and write")
		return
	}
	name := oneLineText(in.ClientName, oauthNameMax)
	if name == "" {
		name = "An application"
	}
	c := &store.OAuthClient{
		ID: "wako_client_" + auth.RandomToken(18), Name: name,
		URI: httpsURL(in.ClientURI), LogoURI: httpsURL(in.LogoURI), PolicyURI: httpsURL(in.PolicyURI),
		RedirectURI: in.RedirectURIs[0],
	}
	c.LogoType, c.LogoData = s.fetchLogo(r.Context(), c.LogoURI)
	resp := map[string]any{
		"client_id": c.ID, "client_id_issued_at": time.Now().Unix(), "client_name": c.Name,
		"redirect_uris": []string{c.RedirectURI}, "grant_types": []string{"authorization_code", "refresh_token"},
		"response_types": []string{"code"}, "token_endpoint_auth_method": method, "scope": scope,
	}
	if c.URI != "" {
		resp["client_uri"] = c.URI
	}
	if c.LogoURI != "" {
		resp["logo_uri"] = c.LogoURI
	}
	if c.PolicyURI != "" {
		resp["policy_uri"] = c.PolicyURI
	}
	if method == "client_secret_post" {
		secret := "wako_secret_" + auth.RandomToken(32)
		c.SecretHash = auth.HashToken(secret)
		resp["client_secret"] = secret
		resp["client_secret_expires_at"] = 0
	}
	s.auth.perReg.Fail(addr) // every registration counts: a few an hour is plenty
	if err := s.st.CreateOAuthClient(c); err != nil {
		if errors.Is(err, store.ErrTooMany) {
			oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "too many registered applications")
			return
		}
		s.logger().Error("registering an OAuth client", "err", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "could not register")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, resp)
}

// logoMax is the most bytes of a logo that are kept, and logoSide the most
// pixels it may have along a side. A person looks at it for a moment.
const (
	logoMax  = 128 << 10
	logoSide = 2048
	logoWait = 5 * time.Second
)

// fetchLogo reads a program's logo once, at registration, and returns it for
// keeping ("" when there is none that can be used). It uses the same careful
// fetcher as resized pictures: no private addresses, a short time, a size limit.
// Only PNG, JPEG and GIF are kept, judged by the bytes and not by the
// name or the type the other site claims; SVG is not, since it can carry script.
// The approval page then shows the kept copy, so opening it never makes the
// browser contact the program's site.
func (s *Server) fetchLogo(ctx context.Context, raw string) (mime string, data []byte) {
	if raw == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, logoWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return "", nil
	}
	req.Header.Set("Accept", "image/png, image/jpeg, image/gif")
	req.Header.Set("User-Agent", "wako")
	resp, err := s.resizeHTTP().Do(req)
	if err != nil {
		return "", nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, logoMax+1))
	if err != nil || len(data) > logoMax || len(data) == 0 {
		return "", nil
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > logoSide || cfg.Height > logoSide {
		return "", nil
	}
	switch format {
	case "png", "jpeg", "gif":
		return "image/" + format, data
	}
	return "", nil
}

// oauthLogo serves the kept copy of a program's logo. It is public (a program's
// name and logo are not secret, and the approval page is the only place that
// links to it) and carries nothing that could run.
func (s *Server) oauthLogo(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	mime, data, err := s.st.OAuthLogo(id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", mime)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "public, max-age=86400")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method == http.MethodGet {
		w.Write(data)
	}
}

// ---- authorization (RFC 6749, RFC 7636) ----

type oauthRequest struct {
	ClientID, RedirectURI, Challenge, Method, State, Scope, ResponseType string
}

func oauthParams(get func(string) string) oauthRequest {
	return oauthRequest{
		ClientID: get("client_id"), RedirectURI: get("redirect_uri"), Challenge: get("code_challenge"),
		Method: get("code_challenge_method"), State: get("state"), Scope: get("scope"), ResponseType: get("response_type"),
	}
}

// oauthView is what the approval page shows.
type oauthView struct {
	ClientName, ClientURI, ClientHost, PolicyURI, LogoURI string
	RedirectHost                                          string // where the browser is sent afterwards
	Request                                               oauthRequest
	Write                                                 bool
	Scope                                                 string
}

// check validates a request against the registered program. A problem with the
// client or the redirect address is shown to the person (nothing is sent to an
// address that was not registered); any other problem goes back to the program.
func (s *Server) oauthCheck(q oauthRequest) (c *store.OAuthClient, scope string, fatal string, errCode string) {
	var err error
	if q.ClientID == "" {
		return nil, "", "The request has no client_id.", ""
	}
	if c, err = s.st.GetOAuthClient(q.ClientID); err != nil {
		return nil, "", "This application is not registered here. Ask it to register again.", ""
	}
	if q.RedirectURI == "" {
		q.RedirectURI = c.RedirectURI
	}
	if !sameRedirect(c.RedirectURI, q.RedirectURI) {
		return nil, "", "The redirect address does not match the one the application registered.", ""
	}
	if q.ResponseType != "code" {
		return c, "", "", "unsupported_response_type"
	}
	if q.Method != "S256" || !challengeRe.MatchString(q.Challenge) {
		return c, "", "", "invalid_request"
	}
	if len(q.State) > stateMaxLen {
		return c, "", "", "invalid_request"
	}
	sc, ok := normScope(q.Scope)
	if !ok {
		return c, "", "", "invalid_scope"
	}
	return c, sc, "", ""
}

// redirectBack builds the address the browser is sent to.
func (s *Server) redirectBack(r *http.Request, redirect string, q oauthRequest, params map[string]string) string {
	if redirect == "" {
		return ""
	}
	u, err := url.Parse(redirect)
	if err != nil {
		return ""
	}
	v := u.Query()
	for k, val := range params {
		v.Set(k, val)
	}
	if q.State != "" {
		v.Set("state", q.State)
	}
	v.Set("iss", s.issuer(r))
	u.RawQuery = v.Encode()
	return u.String()
}

func (s *Server) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.oauthApprovePage(w, r)
	case http.MethodPost:
		s.oauthDecide(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) oauthApprovePage(w http.ResponseWriter, r *http.Request) {
	q := oauthParams(r.URL.Query().Get)
	w.Header().Set("Cache-Control", "no-store")
	c, scope, fatal, code := s.oauthCheck(q)
	if fatal != "" {
		s.renderHTMLStatus(w, http.StatusBadRequest, "oautherror", s.oauthErrorData(r, fatal))
		return
	}
	if code != "" { // the program is known: tell it
		redirect := q.RedirectURI
		if redirect == "" {
			redirect = c.RedirectURI
		}
		http.Redirect(w, r, s.redirectBack(r, redirect, q, map[string]string{"error": code}), http.StatusSeeOther)
		return
	}
	p := s.principal(r)
	if p == nil || !p.cookie {
		http.Redirect(w, r, s.u("_ui", "login")+"?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	d := s.newData(r, nil, Access{}, "", "Allow "+c.Name+" to sign in")
	if q.RedirectURI == "" {
		q.RedirectURI = c.RedirectURI
	}
	logo := ""
	if c.HasLogo {
		logo = s.u("_oauth", "logo", c.ID)
	}
	view := &oauthView{ClientName: c.Name, ClientURI: c.URI, PolicyURI: c.PolicyURI, LogoURI: logo,
		Request: q, Write: hasScope(scope, "write"), Scope: scope}
	if u, err := url.Parse(c.URI); err == nil {
		view.ClientHost = u.Host
	}
	if u, err := url.Parse(q.RedirectURI); err == nil {
		view.RedirectHost = u.Host
	}
	d.OAuth = view
	w.Header().Set("Content-Security-Policy", pageCSP)
	s.renderHTML(w, "oauth", d)
}

func (s *Server) oauthErrorData(r *http.Request, msg string) pageData {
	d := s.newData(r, nil, Access{}, "", "Cannot sign in")
	d.Source = msg
	return d
}

// oauthDecide takes the person's answer from the approval page.
func (s *Server) oauthDecide(w http.ResponseWriter, r *http.Request) {
	p := s.principal(r)
	if p == nil || !p.cookie {
		jsonError(w, http.StatusUnauthorized, "sign in first")
		return
	}
	var in struct {
		oauthJSON
		Approve bool `json:"approve"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	q := in.oauthJSON.request()
	c, scope, fatal, code := s.oauthCheck(q)
	if fatal != "" {
		jsonError(w, http.StatusBadRequest, fatal)
		return
	}
	if q.RedirectURI == "" {
		q.RedirectURI = c.RedirectURI
	}
	var target string
	switch {
	case code != "":
		target = s.redirectBack(r, q.RedirectURI, q, map[string]string{"error": code})
	case !in.Approve:
		target = s.redirectBack(r, q.RedirectURI, q, map[string]string{"error": "access_denied"})
	default:
		code := auth.RandomToken(32)
		err := s.st.CreateOAuthCode(auth.HashToken(code), store.OAuthCode{ClientID: c.ID, UserID: p.user.ID,
			RedirectURI: q.RedirectURI, Challenge: q.Challenge, Scope: scope}, s.auth.now().Add(oauthCodeTTL))
		if err != nil {
			s.fail(w, err)
			return
		}
		target = s.redirectBack(r, q.RedirectURI, q, map[string]string{"code": code})
	}
	if target == "" {
		jsonError(w, http.StatusBadRequest, "bad redirect address")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"redirect": target})
}

type oauthJSON struct {
	ClientID      string `json:"client_id"`
	RedirectURI   string `json:"redirect_uri"`
	Challenge     string `json:"code_challenge"`
	Method        string `json:"code_challenge_method"`
	State         string `json:"state"`
	Scope         string `json:"scope"`
	ResponseTypeS string `json:"response_type"`
}

func (j oauthJSON) request() oauthRequest {
	return oauthRequest{ClientID: j.ClientID, RedirectURI: j.RedirectURI, Challenge: j.Challenge, Method: j.Method,
		State: j.State, Scope: j.Scope, ResponseType: j.ResponseTypeS}
}

// ---- tokens (RFC 6749 section 3.2, RFC 7636) ----

func (s *Server) oauthToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-www-form-urlencoded") {
		oauthError(w, http.StatusBadRequest, "invalid_request", "send the request as application/x-www-form-urlencoded")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "unreadable request")
		return
	}
	c, ok := s.oauthClient(w, r)
	if !ok {
		return
	}
	now := s.auth.now()
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		s.tokenFromCode(w, r, c, now)
	case "refresh_token":
		s.tokenFromRefresh(w, r, c, now)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type may be authorization_code or refresh_token")
	}
}

// oauthClient identifies the program that is calling the token endpoint.
func (s *Server) oauthClient(w http.ResponseWriter, r *http.Request) (*store.OAuthClient, bool) {
	id := r.PostForm.Get("client_id")
	c, err := s.st.GetOAuthClient(id)
	if err != nil {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client_id")
		return nil, false
	}
	if c.SecretHash != "" {
		got := auth.HashToken(r.PostForm.Get("client_secret"))
		if subtle.ConstantTimeCompare([]byte(got), []byte(c.SecretHash)) != 1 {
			oauthError(w, http.StatusUnauthorized, "invalid_client", "wrong client_secret")
			return nil, false
		}
	}
	return c, true
}

func pkceMatches(verifier, challenge string) bool {
	if !verifierRe.MatchString(verifier) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(want), []byte(challenge)) == 1
}

func newOAuthTokens(now time.Time) (access, refresh string, t store.OAuthTokens) {
	access, refresh = accessPrefix+auth.RandomToken(32), refreshPrefix+auth.RandomToken(32)
	return access, refresh, store.OAuthTokens{AccessHash: auth.HashToken(access), RefreshHash: auth.HashToken(refresh),
		AccessExpires: now.Add(oauthAccessTTL), RefreshExpires: now.Add(oauthRefreshTTL)}
}

func writeTokens(w http.ResponseWriter, access, refresh, scope string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access, "token_type": "Bearer", "expires_in": int(oauthAccessTTL / time.Second),
		"refresh_token": refresh, "scope": scope,
	})
}

func (s *Server) tokenFromCode(w http.ResponseWriter, r *http.Request, c *store.OAuthClient, now time.Time) {
	f := r.PostForm
	code, err := s.st.TakeOAuthCode(auth.HashToken(f.Get("code")), now)
	if err != nil || code.ClientID != c.ID {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the code is wrong, has been used or has expired")
		return
	}
	if ru := f.Get("redirect_uri"); ru != "" && ru != code.RedirectURI {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri is not the one the code was issued for")
		return
	}
	if !pkceMatches(f.Get("code_verifier"), code.Challenge) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier does not match the code_challenge")
		return
	}
	access, refresh, t := newOAuthTokens(now)
	if err := s.st.CreateOAuthGrant(c.ID, code.UserID, code.Scope, t); err != nil {
		s.logger().Error("creating an OAuth grant", "err", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "could not issue tokens")
		return
	}
	writeTokens(w, access, refresh, code.Scope)
}

func (s *Server) tokenFromRefresh(w http.ResponseWriter, r *http.Request, c *store.OAuthClient, now time.Time) {
	rt := r.PostForm.Get("refresh_token")
	if !strings.HasPrefix(rt, refreshPrefix) {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "unknown refresh_token")
		return
	}
	access, refresh, t := newOAuthTokens(now)
	g, err := s.st.RefreshOAuthGrant(c.ID, auth.HashToken(rt), t, now, oauthRefreshWait)
	if err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the refresh_token is unknown, revoked or has expired")
		return
	}
	writeTokens(w, access, refresh, g.Scope)
}

// ---- revocation (RFC 7009) ----

func (s *Server) oauthRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := r.ParseForm(); err == nil {
		// Whoever holds a token may end it; unknown tokens are not an error.
		if tok := r.PostForm.Get("token"); tok != "" {
			if err := s.st.RevokeOAuthToken(auth.HashToken(tok)); err != nil {
				s.logger().Error("revoking an OAuth token", "err", err)
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}
