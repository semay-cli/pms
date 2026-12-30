package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Secret variable values and connection DSNs are encrypted at rest with
// AES-256-GCM when SECRETS_KEY is set. Stored form: "enc:v1:" + base64(nonce|ciphertext).
// Values without the prefix are plain text (written before a key was set)
// and are encrypted by EncryptPlainSecrets.

const encPrefix = "enc:v1:"

// ErrNoSecretsKey: an encrypted value was read but SECRETS_KEY is not set.
var ErrNoSecretsKey = errors.New("value is encrypted but SECRETS_KEY is not set")

// SetSecretsKey enables encryption. key is base64 of 32 random bytes
// (openssl rand -base64 32).
func (s *Store) SetSecretsKey(key string) error {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key))
	if err != nil {
		return fmt.Errorf("SECRETS_KEY: not base64: %w", err)
	}
	if len(raw) != 32 {
		return fmt.Errorf("SECRETS_KEY: want 32 bytes, got %d (generate with: openssl rand -base64 32)", len(raw))
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return err
	}
	s.aead, err = cipher.NewGCM(block)
	return err
}

// Encrypting reports whether SECRETS_KEY is active.
func (s *Store) Encrypting() bool { return s.aead != nil }

func (s *Store) seal(v string) (string, error) {
	if s.aead == nil || v == "" || strings.HasPrefix(v, encPrefix) {
		return v, nil
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := s.aead.Seal(nonce, nonce, []byte(v), nil)
	return encPrefix + base64.StdEncoding.EncodeToString(ct), nil
}

func (s *Store) open(v string) (string, error) {
	if !strings.HasPrefix(v, encPrefix) {
		return v, nil
	}
	if s.aead == nil {
		return "", ErrNoSecretsKey
	}
	raw, err := base64.StdEncoding.DecodeString(v[len(encPrefix):])
	if err != nil || len(raw) < s.aead.NonceSize() {
		return "", errors.New("encrypted value is corrupt")
	}
	pt, err := s.aead.Open(nil, raw[:s.aead.NonceSize()], raw[s.aead.NonceSize():], nil)
	if err != nil {
		return "", errors.New("cannot decrypt value: wrong SECRETS_KEY?")
	}
	return string(pt), nil
}

// EncryptPlainSecrets encrypts secret variables, DSNs and webhook secrets still stored in
// plain text. Returns how many rows changed.
func (s *Store) EncryptPlainSecrets(ctx context.Context) (int, error) {
	if s.aead == nil {
		return 0, nil
	}
	n := 0
	type row struct{ id, val string }
	collect := func(sql string) ([]row, error) {
		rows, err := s.Pool.Query(ctx, sql)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.val); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, rows.Err()
	}
	vars, err := collect(`SELECT id::text, value FROM variables WHERE is_secret AND value <> '' AND value NOT LIKE 'enc:v1:%'`)
	if err != nil {
		return n, err
	}
	for _, r := range vars {
		enc, err := s.seal(r.val)
		if err != nil {
			return n, err
		}
		if _, err := s.Pool.Exec(ctx, `UPDATE variables SET value=$2 WHERE id=$1 AND value=$3`, r.id, enc, r.val); err != nil {
			return n, err
		}
		n++
	}
	conns, err := collect(`SELECT id::text, dsn FROM connections WHERE dsn <> '' AND dsn NOT LIKE 'enc:v1:%'`)
	if err != nil {
		return n, err
	}
	for _, r := range conns {
		enc, err := s.seal(r.val)
		if err != nil {
			return n, err
		}
		if _, err := s.Pool.Exec(ctx, `UPDATE connections SET dsn=$2 WHERE id=$1 AND dsn=$3`, r.id, enc, r.val); err != nil {
			return n, err
		}
		n++
	}
	hooks, err := collect(`SELECT id::text, secret FROM webhooks WHERE secret <> '' AND secret NOT LIKE 'enc:v1:%'`)
	if err != nil {
		return n, err
	}
	for _, r := range hooks {
		enc, err := s.seal(r.val)
		if err != nil {
			return n, err
		}
		if _, err := s.Pool.Exec(ctx, `UPDATE webhooks SET secret=$2 WHERE id=$1 AND secret=$3`, r.id, enc, r.val); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
