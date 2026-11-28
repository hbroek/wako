package store

import (
	"database/sql"
	"errors"
	"time"
)

// OAuth lets a program such as a markdown browser sign in for a person: the
// program registers itself (a client), the person approves it in the browser
// (which makes a short-lived code), and the code is traded for an access token
// and a refresh token (a grant). Only hashes of codes and tokens are kept.

// MaxOAuthClients bounds the clients that open registration can create.
const MaxOAuthClients = 2000

// OAuthClient is a registered program.
type OAuthClient struct {
	ID          string
	SecretHash  string // empty for a public client (one that cannot keep a secret)
	Name        string
	URI         string
	LogoURI     string
	PolicyURI   string
	RedirectURI string
	CreatedAt   time.Time

	// LogoType and LogoData are a copy of the logo, kept when the client is
	// created. GetOAuthClient says only whether there is one (HasLogo).
	LogoType string
	LogoData []byte
	HasLogo  bool
}

// OAuthCode is an approval that has not been traded for tokens yet.
type OAuthCode struct {
	ClientID    string
	UserID      int64
	RedirectURI string
	Challenge   string
	Scope       string
}

// OAuthGrant is what a person has allowed a program to do, as seen when it
// presents an access token.
type OAuthGrant struct {
	ID       int64
	ClientID string
	Client   string // the program's name
	UserID   int64
	Scope    string
}

// OAuthTokens are the hashes and lifetimes of a new pair of tokens.
type OAuthTokens struct {
	AccessHash, RefreshHash       string
	AccessExpires, RefreshExpires time.Time
}

func (s *Store) CreateOAuthClient(c *OAuthClient) error {
	var n int
	if err := s.catalog.QueryRow(`SELECT COUNT(*) FROM oauth_clients`).Scan(&n); err != nil {
		return err
	}
	if n >= MaxOAuthClients {
		// Make room by dropping the oldest client that nobody has signed in with.
		res, err := s.catalog.Exec(`DELETE FROM oauth_clients WHERE client_id IN (
			SELECT client_id FROM oauth_clients c WHERE NOT EXISTS (SELECT 1 FROM oauth_grants g WHERE g.client_id = c.client_id)
			ORDER BY created_at LIMIT 100)`)
		if err != nil {
			return err
		}
		if k, _ := res.RowsAffected(); k == 0 {
			return ErrTooMany
		}
	}
	_, err := s.catalog.Exec(`INSERT INTO oauth_clients(client_id, secret_hash, name, uri, logo_uri, policy_uri, redirect_uri, created_at, logo_type, logo_data) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		c.ID, c.SecretHash, c.Name, c.URI, c.LogoURI, c.PolicyURI, c.RedirectURI, time.Now().Unix(), c.LogoType, c.LogoData)
	return err
}

// ErrTooMany means a limit on how many of something exist has been reached.
var ErrTooMany = errors.New("too many")

func (s *Store) GetOAuthClient(id string) (*OAuthClient, error) {
	var c OAuthClient
	var ts int64
	err := s.catalog.QueryRow(`SELECT client_id, secret_hash, name, uri, logo_uri, policy_uri, redirect_uri, created_at, logo_type <> '' FROM oauth_clients WHERE client_id = ?`, id).
		Scan(&c.ID, &c.SecretHash, &c.Name, &c.URI, &c.LogoURI, &c.PolicyURI, &c.RedirectURI, &ts, &c.HasLogo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c.CreatedAt = time.Unix(ts, 0)
	return &c, nil
}

// OAuthLogo returns the kept copy of a client's logo.
func (s *Store) OAuthLogo(id string) (mime string, data []byte, err error) {
	err = s.catalog.QueryRow(`SELECT logo_type, logo_data FROM oauth_clients WHERE client_id = ? AND logo_type <> ''`, id).Scan(&mime, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrNotFound
	}
	return mime, data, err
}

func (s *Store) CreateOAuthCode(codeHash string, c OAuthCode, expires time.Time) error {
	s.catalog.Exec(`DELETE FROM oauth_codes WHERE expires_at < ?`, time.Now().Unix())
	_, err := s.catalog.Exec(`INSERT INTO oauth_codes(code_hash, client_id, user_id, redirect_uri, challenge, scope, expires_at) VALUES(?,?,?,?,?,?,?)`,
		codeHash, c.ClientID, c.UserID, c.RedirectURI, c.Challenge, c.Scope, expires.Unix())
	return err
}

// TakeOAuthCode returns a code and removes it: a code works once.
func (s *Store) TakeOAuthCode(codeHash string, now time.Time) (*OAuthCode, error) {
	tx, err := s.catalog.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var c OAuthCode
	var exp int64
	err = tx.QueryRow(`SELECT client_id, user_id, redirect_uri, challenge, scope, expires_at FROM oauth_codes WHERE code_hash = ?`, codeHash).
		Scan(&c.ClientID, &c.UserID, &c.RedirectURI, &c.Challenge, &c.Scope, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM oauth_codes WHERE code_hash = ?`, codeHash); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if now.Unix() > exp {
		return nil, ErrNotFound
	}
	return &c, nil
}

// CreateOAuthGrant stores a new grant with its first pair of tokens.
func (s *Store) CreateOAuthGrant(clientID string, userID int64, scope string, t OAuthTokens) error {
	s.catalog.Exec(`DELETE FROM oauth_grants WHERE refresh_expires < ?`, time.Now().Unix())
	_, err := s.catalog.Exec(`INSERT INTO oauth_grants(client_id, user_id, scope, access_hash, access_expires, refresh_hash, refresh_expires, created_at) VALUES(?,?,?,?,?,?,?,?)`,
		clientID, userID, scope, t.AccessHash, t.AccessExpires.Unix(), t.RefreshHash, t.RefreshExpires.Unix(), time.Now().Unix())
	return err
}

// LookupOAuthAccess returns the person and grant behind an access token that has not expired.
func (s *Store) LookupOAuthAccess(accessHash string, now time.Time) (*User, *OAuthGrant, error) {
	var u User
	var g OAuthGrant
	var uts, exp int64
	err := s.catalog.QueryRow(`SELECT u.id, u.name, u.password_hash, u.is_admin, u.created_at, g.id, g.client_id, c.name, g.scope, g.access_expires
		FROM oauth_grants g JOIN users u ON u.id = g.user_id JOIN oauth_clients c ON c.client_id = g.client_id
		WHERE g.access_hash = ?`, accessHash).
		Scan(&u.ID, &u.Name, &u.PasswordHash, &u.IsAdmin, &uts, &g.ID, &g.ClientID, &g.Client, &g.Scope, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	if now.Unix() >= exp {
		return nil, nil, ErrNotFound
	}
	u.CreatedAt = time.Unix(uts, 0)
	g.UserID = u.ID
	return &u, &g, nil
}

// RefreshOAuthGrant trades a refresh token for new tokens. The old refresh
// token still works for grace afterwards, so a client that lost the answer can
// try again. It returns the grant's client and scope.
func (s *Store) RefreshOAuthGrant(clientID, refreshHash string, t OAuthTokens, now time.Time, grace time.Duration) (*OAuthGrant, error) {
	tx, err := s.catalog.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var g OAuthGrant
	var cur, prev sql.NullString
	var prevUntil sql.NullInt64
	var exp int64
	err = tx.QueryRow(`SELECT id, client_id, user_id, scope, refresh_hash, prev_refresh_hash, prev_until, refresh_expires FROM oauth_grants
		WHERE (refresh_hash = ? OR prev_refresh_hash = ?) AND client_id = ?`, refreshHash, refreshHash, clientID).
		Scan(&g.ID, &g.ClientID, &g.UserID, &g.Scope, &cur, &prev, &prevUntil, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if now.Unix() >= exp {
		return nil, ErrNotFound
	}
	if cur.String != refreshHash && !(prev.Valid && prev.String == refreshHash && prevUntil.Valid && now.Unix() <= prevUntil.Int64) {
		return nil, ErrNotFound
	}
	if _, err := tx.Exec(`UPDATE oauth_grants SET access_hash = ?, access_expires = ?, refresh_hash = ?, refresh_expires = ?, prev_refresh_hash = ?, prev_until = ? WHERE id = ?`,
		t.AccessHash, t.AccessExpires.Unix(), t.RefreshHash, t.RefreshExpires.Unix(), cur.String, now.Add(grace).Unix(), g.ID); err != nil {
		return nil, err
	}
	return &g, tx.Commit()
}

// RevokeOAuthToken ends the grant that an access or refresh token belongs to.
// It reports nothing when the token is unknown.
func (s *Store) RevokeOAuthToken(tokenHash string) error {
	_, err := s.catalog.Exec(`DELETE FROM oauth_grants WHERE access_hash = ? OR refresh_hash = ? OR prev_refresh_hash = ?`, tokenHash, tokenHash, tokenHash)
	return err
}
