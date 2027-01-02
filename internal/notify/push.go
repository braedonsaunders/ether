package notify

import (
	"context"
	"crypto/ecdh"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/safefetch"
	"github.com/braedonsaunders/ether/internal/store"
)

type PushKeys struct {
	Auth   string `json:"auth"`
	P256dh string `json:"p256dh"`
}
type PushSubscription struct {
	Endpoint string   `json:"endpoint"`
	Keys     PushKeys `json:"keys"`
}

func validatePush(p *PushSubscription) error {
	if p == nil {
		return errors.New("browser subscription required; connect this device from Notifications")
	}
	u, err := url.Parse(p.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("HTTPS push endpoint required")
	}
	auth, err := base64.RawURLEncoding.DecodeString(p.Keys.Auth)
	if err != nil || len(auth) != 16 {
		return errors.New("invalid browser authentication key")
	}
	pub, err := base64.RawURLEncoding.DecodeString(p.Keys.P256dh)
	if err != nil {
		return errors.New("invalid browser encryption key")
	}
	if _, err := ecdh.P256().NewPublicKey(pub); err != nil {
		return errors.New("invalid browser encryption key")
	}
	return nil
}

// validateViewerPush extends validatePush for non-admin viewer subscriptions,
// rejecting loopback, local-domain and non-public IP literal endpoints.
func validateViewerPush(p *PushSubscription) error {
	if err := validatePush(p); err != nil {
		return err
	}
	u, _ := url.Parse(p.Endpoint)
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
		return errors.New("public HTTPS push endpoint required")
	}
	if ip, err := netip.ParseAddr(host); err == nil && !safefetch.IsPublicIP(ip) {
		return errors.New("public HTTPS push endpoint required")
	}
	return nil
}

// InitializePush provisions the durable identity before serving public-key reads.
func (s *Service) InitializePush(ctx context.Context) error {
	_, _, err := s.pushKeys(ctx)
	return err
}

func (s *Service) readPushKeys(ctx context.Context) (private, public string, err error) {
	if s.pushPrivate != "" {
		return s.pushPrivate, s.pushPublic, nil
	}
	if err = s.db.QueryRowContext(ctx, `SELECT private_key,public_key FROM notify_push_keys WHERE id='vapid'`).Scan(&private, &public); err != nil {
		return "", "", err
	}
	if private, _, err = config.OpenWith(s.opts.Sealer, private, pushKeyContext(public)...); err != nil {
		return "", "", fmt.Errorf("notify: push identity: %w", err)
	}
	return private, public, nil
}

// One durable VAPID identity is shared across nodes and survives restarts.
func (s *Service) pushKeys(ctx context.Context) (private, public string, err error) {
	private, public, err = s.readPushKeys(ctx)
	if !errors.Is(err, sql.ErrNoRows) {
		return private, public, err
	}
	private, public, err = webpush.GenerateVAPIDKeys()
	if err != nil {
		return "", "", err
	}
	sealed, err := config.SealWith(s.opts.Sealer, private, pushKeyContext(public)...)
	if err != nil {
		return "", "", err
	}
	if _, err = s.db.ExecContext(ctx, `INSERT INTO notify_push_keys(id,private_key,public_key) VALUES('vapid',?,?) ON CONFLICT(id) DO NOTHING`, sealed, public); err != nil {
		return "", "", err
	}
	return s.readPushKeys(ctx)
}

const pushMessageLimit = 450

func (s *Service) sendPush(ctx context.Context, c Channel, e Event) error {
	sub, err := c.Subscription()
	if err != nil {
		return err
	}
	if err := validatePush(sub); err != nil {
		return err
	}
	payload, _ := json.Marshal(map[string]string{"title": clip(e.Title, 150), "message": pushMessage(e), "url": "/ether/notifications/deliveries"})
	err = s.sendWebPush(ctx, s.opts.Client, sub, payload)
	if expiredPush(err) {
		if retireErr := s.retirePushChannel(ctx, c.ID, *sub); retireErr != nil {
			s.opts.Logger.Warn("could not retire expired browser push channel")
		}
	}
	return err
}

func (s *Service) sendWebPush(ctx context.Context, client *http.Client, sub *PushSubscription, payload []byte) error {
	private, public, err := s.pushKeys(ctx)
	if err != nil {
		return errors.New("browser push identity unavailable")
	}
	resp, err := webpush.SendNotificationWithContext(ctx, payload, &webpush.Subscription{Endpoint: sub.Endpoint, Keys: webpush.Keys{Auth: sub.Keys.Auth, P256dh: sub.Keys.P256dh}}, &webpush.Options{HTTPClient: client, Subscriber: "https://github.com/braedonsaunders/ether/issues", VAPIDPrivateKey: private, VAPIDPublicKey: public, TTL: 3600, Urgency: webpush.UrgencyHigh})
	if err != nil {
		return errors.New("browser push transport failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 65536))
		return nil
	}
	u, _ := url.Parse(sub.Endpoint)
	detail := &pushRejection{status: resp.StatusCode, host: u.Hostname()}
	var reply struct{ Reason string }
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err == nil && len(body) <= 4096 && json.Unmarshal(body, &reply) == nil && len(reply.Reason) <= 64 && strings.IndexFunc(reply.Reason, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-')
	}) == -1 {
		detail.reason = reply.Reason
	}
	return detail
}

type pushRejection struct {
	status       int
	host, reason string
}

func (e *pushRejection) Error() string {
	detail := fmt.Sprintf("%s returned HTTP %d", e.host, e.status)
	if e.reason != "" {
		detail += " (" + e.reason + ")"
	}
	if expiredPush(e) {
		return detail + ": browser subscription expired; reconnect this device"
	}
	return detail + ": browser push service rejected the notification"
}

func expiredPush(err error) bool {
	var e *pushRejection
	return errors.As(err, &e) && (e.status == http.StatusNotFound || e.status == http.StatusGone)
}

// Retire only the subscription that received the rejection. A reconnect may
// already have saved new keys while the old delivery was in flight.
func (s *Service) retirePushChannel(ctx context.Context, id string, expired PushSubscription) error {
	db := store.WorkDB(ctx, s.db)
	for {
		var stored string
		err := db.QueryRowContext(ctx, `SELECT config FROM notify_channels WHERE id=?`, id).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		c, _, err := s.decodeChannel(stored)
		if err != nil || c.Kind != "webpush" {
			return err
		}
		sub, err := c.Subscription()
		if err != nil || *sub != expired {
			return nil
		}
		c.Enabled = false
		c.SetSubscription(nil)
		raw, err := s.encodeChannel(c)
		if err != nil {
			return err
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE notify_channels SET config=? WHERE id=? AND config=?`, raw, id, stored)
		if err != nil {
			tx.Rollback()
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			tx.Rollback()
			if err != nil {
				return err
			}
			continue
		}
		if _, err = tx.ExecContext(ctx, `UPDATE notify_queue SET status='cancelled',error='Browser subscription expired' WHERE channel=? AND status='pending'`, id); err != nil {
			tx.Rollback()
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		s.refreshMonitor()
		return nil
	}
}
