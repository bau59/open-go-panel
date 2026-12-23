package mcpaccess

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

const apiTokenPrefix = "ogp_"
const apiClientPrefix = "api:"

type APIToken struct {
	ID            string
	Name          string
	Mode          string
	CreatedAt     int64
	ExpiresAt     int64
	LastSuccessAt int64
	RevokedAt     int64
}

func (c Connection) isAPIClient() bool {
	return strings.HasPrefix(c.ClientID, apiClientPrefix)
}

func (s *Store) CreateAPIToken(ctx context.Context, appID int64, name, mode string, expiresAt int64) (APIToken, string, error) {
	var t APIToken
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 120 || strings.ContainsAny(name, "\x00\r\n") {
		return t, "", errors.New("token name must contain 1–120 bytes without line breaks")
	}
	if mode != "user" && mode != "sudo" && mode != "root" {
		return t, "", errors.New("invalid terminal access level")
	}
	now := time.Now().Unix()
	if expiresAt != 0 && expiresAt <= now {
		return t, "", errors.New("token expiration must be in the future")
	}
	id, err := secret()
	if err != nil {
		return t, "", err
	}
	random, err := secret()
	if err != nil {
		return t, "", err
	}
	token := apiTokenPrefix + random
	result, err := s.db.ExecContext(ctx, `INSERT INTO mcp_api_tokens(token_id,connection_id,token_hash,name,mode,created_at,expires_at)
        SELECT ?,c.connection_id,?,?,?,?,? FROM mcp_connections c
        JOIN apps a ON a.id=c.app_id AND a.owner=c.owner AND a.root=c.root AND a.created_at=c.app_created_at
        WHERE c.app_id=? AND c.revoked_at=0`, id, hash(token), name, mode, now, expiresAt, appID)
	if err != nil {
		return t, "", err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return t, "", err
	}
	if n != 1 {
		return t, "", ErrUnauthorized
	}
	t = APIToken{ID: id, Name: name, Mode: mode, CreatedAt: now, ExpiresAt: expiresAt}
	s.state.Audit(ctx, "mcp.api_token.create", fmt.Sprintf("app:%d", appID), "id="+id+" mode="+mode)
	return t, token, nil
}

func (s *Store) ListAPITokens(ctx context.Context, appID int64) ([]APIToken, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.token_id,t.name,t.mode,t.created_at,t.expires_at,t.last_success_at,t.revoked_at
        FROM mcp_api_tokens t JOIN mcp_connections c ON c.connection_id=t.connection_id
        JOIN apps a ON a.id=c.app_id AND a.owner=c.owner AND a.root=c.root AND a.created_at=c.app_created_at
        WHERE c.app_id=? AND c.revoked_at=0 ORDER BY t.created_at DESC,t.token_id`, appID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tokens []APIToken
	for rows.Next() {
		var t APIToken
		if err := rows.Scan(&t.ID, &t.Name, &t.Mode, &t.CreatedAt, &t.ExpiresAt, &t.LastSuccessAt, &t.RevokedAt); err != nil {
			return nil, err
		}
		tokens = append(tokens, t)
	}
	return tokens, rows.Err()
}

// The returned connection carries a unique policy for stopping exactly this
// credential's terminal sessions. Repeated revocations can retry session stop.
func (s *Store) RevokeAPIToken(ctx context.Context, appID int64, id string) (Connection, error) {
	if !challengeRE.MatchString(id) {
		return Connection{}, ErrUnauthorized
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Connection{}, err
	}
	defer tx.Rollback()
	c, err := readConnection(tx.QueryRowContext(ctx, apiConnectionQuery+` WHERE c.app_id=? AND c.revoked_at=0 AND t.token_id=?`, appID, id), true)
	if err != nil {
		return Connection{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mcp_api_tokens SET revoked_at=? WHERE token_id=? AND connection_id=? AND revoked_at=0`, time.Now().Unix(), id, c.ID); err != nil {
		return Connection{}, err
	}
	if err := tx.Commit(); err != nil {
		return Connection{}, err
	}
	s.state.Audit(ctx, "mcp.api_token.revoke", fmt.Sprintf("app:%d", appID), "id="+id)
	return c, nil
}

// Match the existing Connection scan order. API clients have a disjoint
// identifier and policy namespace, so OAuth mode changes cannot affect them.
const apiConnectionQuery = `SELECT c.app_id,c.connection_id,c.resource,c.owner,c.root,c.app_created_at,c.enabled_at,c.authorized_at,c.last_success_at,c.revoked_at,
    t.mode||':api:'||t.token_id,'api:'||t.token_id` + connectionFrom + ` JOIN mcp_api_tokens t ON t.connection_id=c.connection_id`

func (s *Store) authenticateAPIToken(ctx context.Context, connectionID, resource, token string) (Connection, error) {
	if !challengeRE.MatchString(strings.TrimPrefix(token, apiTokenPrefix)) {
		return Connection{}, ErrUnauthorized
	}
	return readConnection(s.db.QueryRowContext(ctx, apiConnectionQuery+`
        WHERE c.connection_id=? AND c.resource=? AND c.revoked_at=0 AND t.token_hash=? AND t.revoked_at=0 AND (t.expires_at=0 OR t.expires_at>?)`,
		connectionID, resource, hash(token), time.Now().Unix()), true)
}

func (s *Store) recordAPITokenSuccess(ctx context.Context, c Connection) error {
	_, err := s.db.ExecContext(ctx, `UPDATE mcp_api_tokens SET last_success_at=? WHERE token_id=? AND connection_id=? AND revoked_at=0`,
		time.Now().Unix(), strings.TrimPrefix(c.ClientID, apiClientPrefix), c.ID)
	return err
}

// Session validity for static tokens does not depend on OAuth refresh state.
func (s *Store) activeTerminalCredential(ctx context.Context, c Connection) (bool, error) {
	if c.isAPIClient() {
		current, err := readConnection(s.db.QueryRowContext(ctx, apiConnectionQuery+`
            WHERE c.connection_id=? AND c.resource=? AND c.revoked_at=0 AND t.token_id=? AND t.revoked_at=0 AND (t.expires_at=0 OR t.expires_at>?)`,
			c.ID, c.Resource, strings.TrimPrefix(c.ClientID, apiClientPrefix), time.Now().Unix()), true)
		if errors.Is(err, ErrUnauthorized) {
			return false, nil
		}
		return err == nil && current.TerminalPolicy == c.TerminalPolicy, err
	}
	current, err := s.ByID(ctx, c.ID)
	if err != nil || current.TerminalPolicy != c.TerminalPolicy {
		return false, err
	}
	return s.HasClientRefresh(ctx, c.ID, c.ClientID)
}
