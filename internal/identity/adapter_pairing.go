package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type AdapterPairingCode struct {
	Code      string    `json:"code"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type PendingAdapterPairing struct {
	Code       string    `json:"code"`
	DeviceName string    `json:"deviceName"`
	Client     string    `json:"client"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

func (q *QuickConnect) PendingAdapterPairings(ctx context.Context, surface string) ([]PendingAdapterPairing, error) {
	if !strings.HasPrefix(surface, "plugin:") {
		return nil, core.ErrUnauthorized
	}
	rows, err := q.db.QueryContext(ctx, `SELECT code,device_name,client,expires FROM identity_quickconnect WHERE surface=? AND viewer_id IS NULL AND consumed=0 AND expires>? ORDER BY created_at DESC, code LIMIT 20`, surface, q.now().UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pending []PendingAdapterPairing
	for rows.Next() {
		var request PendingAdapterPairing
		var expires int64
		if err := rows.Scan(&request.Code, &request.DeviceName, &request.Client, &expires); err != nil {
			return nil, err
		}
		request.ExpiresAt = time.UnixMilli(expires).UTC()
		pending = append(pending, request)
	}
	return pending, rows.Err()
}

func (q *QuickConnect) DenyAdapterPairing(ctx context.Context, surface, code string) error {
	if !strings.HasPrefix(surface, "plugin:") {
		return core.ErrUnauthorized
	}
	res, err := q.db.ExecContext(ctx, `DELETE FROM identity_quickconnect
		WHERE surface=? AND code=? AND viewer_id IS NULL AND consumed=0 AND expires>?`,
		surface, normalizeQuickCode(code), q.now().UnixMilli())
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return core.ErrUnauthorized
	}
	return nil
}

func adapterCodeHash(surface, code string) string {
	hash := sha256.Sum256([]byte(surface + "\x00" + code))
	return "exchange:" + hex.EncodeToString(hash[:])
}

func (q *QuickConnect) CreateAdapterCode(ctx context.Context, surface string, viewer int64, client string) (AdapterPairingCode, error) {
	if !strings.HasPrefix(surface, "plugin:") {
		return AdapterPairingCode{}, core.ErrUnauthorized
	}
	var random [26]byte
	if _, err := rand.Read(random[:]); err != nil {
		return AdapterPairingCode{}, err
	}
	code := make([]byte, 10)
	for index, value := range random[:10] {
		code[index] = codeAlphabet[int(value)%len(codeAlphabet)]
	}
	hash := adapterCodeHash(surface, string(code))
	device := surface + "-" + hex.EncodeToString(random[10:])
	now := q.now()
	expires := now.Add(min(q.ttl, 5*time.Minute))
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return AdapterPairingCode{}, err
	}
	defer tx.Rollback()
	if _, err := tx.StmtContext(ctx, q.expire).ExecContext(ctx, now.UnixMilli()); err != nil {
		return AdapterPairingCode{}, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO identity_quickconnect(code,secret_hash,surface,device_id,client,product,version,created_at,expires,viewer_id)
		SELECT ?,?,?,?,?,?,'',?,?,id FROM auth_users WHERE id=? AND active=1 AND origin<>'dlna_guest'`, hash, hash, surface, device, client, client, now.UnixMilli(), expires.UnixMilli(), viewer)
	if err != nil {
		return AdapterPairingCode{}, err
	}
	if count, err := res.RowsAffected(); err != nil || count != 1 {
		return AdapterPairingCode{}, core.ErrUnauthorized
	}
	if err := tx.Commit(); err != nil {
		return AdapterPairingCode{}, err
	}
	return AdapterPairingCode{Code: string(code), ExpiresAt: expires.UTC()}, nil
}

func (q *QuickConnect) ExchangeAdapterCode(ctx context.Context, surface, code string) (string, error) {
	code = normalizeQuickCode(code)
	if !strings.HasPrefix(surface, "plugin:") || len(code) != 10 || strings.Trim(code, codeAlphabet) != "" {
		return "", core.ErrUnauthorized
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	token := grantPrefix + base64.RawURLEncoding.EncodeToString(random[:])
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := q.now().UnixMilli()
	var viewer int64
	var device, client, product, version string
	err = tx.QueryRowContext(ctx, `UPDATE identity_quickconnect SET consumed=1 WHERE secret_hash=? AND surface=? AND consumed=0 AND expires>?
		AND EXISTS (SELECT 1 FROM auth_users WHERE id=identity_quickconnect.viewer_id AND active=1 AND origin<>'dlna_guest')
		RETURNING viewer_id,device_id,client,product,version`, adapterCodeHash(surface, code), surface, now).Scan(&viewer, &device, &client, &product, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return "", core.ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	if err := q.insertGrant(ctx, tx, token, viewer, surface, device, client, product, version, now); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return token, nil
}
