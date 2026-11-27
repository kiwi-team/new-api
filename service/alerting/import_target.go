package alerting

import (
	"context"
	"net/mail"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// ImportLegacyNotification copies the selected legacy destination without
// changing its subscriptions or executor. Webhooks stay v1 unless the owner
// explicitly identifies the existing address as a native Feishu bot.
// Existing addresses are copied offline; delivery validates network access.
func ImportLegacyNotification(ctx context.Context, actor Actor, vault *TargetVault, owner int, feishu bool) (*model.AlertTarget, error) {
	if owner <= 0 || actor.ID <= 0 || !actor.Root() {
		return nil, ErrForbidden
	}
	if vault == nil {
		return nil, ErrTargetKeyUnavailable
	}

	var user model.User
	if err := model.DB.WithContext(ctx).Select("id", "setting", "email").First(&user, owner).Error; err != nil {
		return nil, err
	}
	setting := user.GetSetting()
	kind, secret := setting.NotifyType, TargetSecret{}
	switch kind {
	case "", dto.NotifyTypeEmail:
		kind, secret.Address = "email", setting.NotificationEmail
		if secret.Address == "" {
			secret.Address = user.Email
		}
	case dto.NotifyTypeWebhook:
		kind, secret.Address, secret.Secret = "webhook_v1", setting.WebhookUrl, setting.WebhookSecret
		if feishu {
			kind = "feishu"
		}
	case dto.NotifyTypeBark:
		kind, secret.Address = "bark", setting.BarkUrl
	case dto.NotifyTypeGotify:
		kind, secret.Address, secret.Token, secret.Priority = "gotify", setting.GotifyUrl, setting.GotifyToken, setting.GotifyPriority
	default:
		return nil, ErrInvalid
	}
	if feishu && setting.NotifyType != dto.NotifyTypeWebhook || strings.TrimSpace(secret.Address) == "" {
		return nil, ErrTargetRejected
	}
	rateKey := model.AlertIdentity("destination", kind, secret.Address, secret.Token)
	var existing model.AlertTarget
	found := model.DB.WithContext(ctx).Where("owner_user_id = ? AND type = ? AND rate_key = ?", owner, kind, rateKey).Order("id asc").Limit(1).Find(&existing)
	if found.Error != nil {
		return nil, found.Error
	}
	if found.RowsAffected > 0 {
		return &existing, nil
	}
	return vault.save(ctx, actor, owner, 0, TargetInput{Name: "Imported notification / " + kind, Type: kind, Enabled: true, Language: i18n.ParseAcceptLanguage(setting.Language), Credentials: &secret, CredentialAction: "replace"}, true)
}

// Legacy targets are already configured. Their masked hints must not require
// DNS, connectivity or compliance with the policy for newly entered addresses.
func legacyTargetAddressHint(kind, address string) string {
	if kind == "email" {
		parsed, err := mail.ParseAddress(address)
		if err != nil {
			return "***"
		}
		local, domain, ok := strings.Cut(parsed.Address, "@")
		if !ok || local == "" {
			return "***"
		}
		return local[:1] + "***@" + domain
	}
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" {
		return "***"
	}
	return u.Scheme + "://" + u.Hostname() + "/…"
}
