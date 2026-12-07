package model

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const PricingTokensOption = "PRICING_SYNC_TOKENS"
const pricingTokenPrefix = "psync_"

var (
	ErrPricingTokenMissing  = errors.New("Generate a price sync token for this environment")
	ErrPricingTokenKey      = errors.New("A persistent CRYPTO_SECRET or SESSION_SECRET is required for price sync tokens")
	ErrPricingTokenOpen     = errors.New("Cannot decrypt the price sync token with this deployment key")
	ErrPricingGrantsInvalid = errors.New("Each price authorization requires a source site, a unique SHA-256 digest, exact IP addresses and the price scope")
	ErrPricingGrantConflict = errors.New("The price sync configuration changed. Reopen it and try again.")
)

type PricingGrant struct {
	Source string   `json:"source_site_id"`
	Digest string   `json:"token_sha256"`
	IPs    []string `json:"allowed_ips"`
	Scope  string   `json:"scope"`
}

func pricingTokenCipher() (cipher.AEAD, error) {
	secret := os.Getenv("CRYPTO_SECRET")
	if secret == "" {
		secret = os.Getenv("SESSION_SECRET")
	}
	if secret == "" {
		return nil, ErrPricingTokenKey
	}
	key, err := hkdf.Key(sha256.New, []byte(secret), nil, "new-api/price-sync/token/v1", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (env *SyncEnvironment) pricingTokenBinding() []byte {
	return []byte(fmt.Sprintf("price-sync/v1/%d/%s", env.Id, strings.TrimRight(env.ApiUrl, "/")))
}

func (env *SyncEnvironment) PricingTokenVersion() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(string(env.pricingTokenBinding())+"\n"+env.PricingTokenCiphertext)))
}

func (env *SyncEnvironment) PricingToken() (string, error) {
	if env.PricingTokenCiphertext == "" {
		return "", ErrPricingTokenMissing
	}
	aead, err := pricingTokenCipher()
	if err != nil {
		return "", err
	}
	body, ok := strings.CutPrefix(env.PricingTokenCiphertext, "v1:")
	b, err := base64.RawStdEncoding.DecodeString(body)
	if !ok || err != nil || len(b) < aead.Overhead() {
		return "", ErrPricingTokenOpen
	}
	plain, err := aead.Open(nil, nil, b, env.pricingTokenBinding())
	if err != nil {
		return "", ErrPricingTokenOpen
	}
	return string(plain), nil
}

// GeneratePricingToken is a compare-and-swap: a stale dialog cannot rotate a new
// token or issue one for an address that changed after the operator opened it.
func (env *SyncEnvironment) GeneratePricingToken(ctx context.Context, version string) error {
	if env.PricingTokenVersion() != version {
		return ErrPricingGrantConflict
	}
	if err := env.validatePricingAddress(); err != nil {
		return err
	}
	aead, err := pricingTokenCipher()
	if err != nil {
		return err
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	token := pricingTokenPrefix + base64.RawURLEncoding.EncodeToString(secret[:])
	sealed := "v1:" + base64.RawStdEncoding.EncodeToString(aead.Seal(nil, nil, []byte(token), env.pricingTokenBinding()))
	err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current SyncEnvironment
		if err := lockForUpdate(tx).First(&current, env.Id).Error; err != nil {
			return err
		}
		if current.PricingTokenVersion() != version {
			return ErrPricingGrantConflict
		}
		return tx.Model(&current).Update("pricing_token_ciphertext", sealed).Error
	})
	if err == nil {
		env.PricingTokenCiphertext = sealed
	}
	return err
}

func (env *SyncEnvironment) PricingRegistration(site string) (*PricingGrant, error) {
	if env.PricingTokenCiphertext == "" {
		return nil, nil
	}
	token, err := env.PricingToken()
	if err != nil {
		return nil, err
	}
	return &PricingGrant{Source: site, Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(token))), IPs: []string{}, Scope: "price"}, nil
}

func ParsePricingGrants(raw string) ([]PricingGrant, error) {
	var grants []PricingGrant
	if len(raw) > 256*1024 || common.DecodeStrictJsonBody(strings.NewReader(raw), &grants) != nil || grants == nil || len(grants) > 256 {
		return nil, ErrPricingGrantsInvalid
	}
	seen := map[string]bool{}
	for i := range grants {
		g := &grants[i]
		hash, err := hex.DecodeString(g.Digest)
		if err != nil || len(hash) != sha256.Size || len(g.Source) == 0 || len(g.Source) > 128 || strings.TrimSpace(g.Source) != g.Source || strings.ContainsAny(g.Source, "\r\n") || g.Scope != "price" || len(g.IPs) == 0 || len(g.IPs) > 64 {
			return nil, ErrPricingGrantsInvalid
		}
		g.Digest = hex.EncodeToString(hash)
		if seen[g.Digest] {
			return nil, ErrPricingGrantsInvalid
		}
		seen[g.Digest] = true
		for j, s := range g.IPs {
			ip, err := netip.ParseAddr(s)
			if err != nil || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() {
				return nil, ErrPricingGrantsInvalid
			}
			g.IPs[j] = ip.Unmap().String()
		}
	}
	return grants, nil
}

func PricingGrantConfig(ctx context.Context) (string, error) {
	var opt Option
	r := DB.WithContext(ctx).Where(&Option{Key: PricingTokensOption}).Limit(1).Find(&opt)
	if r.Error != nil {
		return "", r.Error
	}
	// Some database collations also match differently spelled configuration keys.
	if opt.Key != PricingTokensOption {
		return "[]", nil
	}
	return opt.Value, nil
}

func SavePricingGrants(ctx context.Context, raw, version string) error {
	grants, err := ParsePricingGrants(raw)
	if err != nil {
		return err
	}
	value, err := common.Marshal(grants)
	if err != nil {
		return err
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&Option{Key: PricingTokensOption, Value: "[]"}).Error; err != nil {
			return err
		}
		var current Option
		if err := lockForUpdate(tx).Where(&Option{Key: PricingTokensOption}).Take(&current).Error; err != nil {
			return err
		}
		previous := current.Value
		if current.Key != PricingTokensOption {
			previous = "[]"
		}
		if fmt.Sprintf("%x", sha256.Sum256([]byte(previous))) != version {
			return ErrPricingGrantConflict
		}
		return tx.Model(&Option{}).Where(&Option{Key: current.Key}).Updates(map[string]any{"key": PricingTokensOption, "value": string(value)}).Error
	})
}

func AuthorizePriceSync(ctx context.Context, token, source, clientIP string) (bool, error) {
	ip, err := netip.ParseAddr(clientIP)
	if err != nil || ip.Zone() != "" || source == "" || len(source) > 128 || !strings.HasPrefix(token, pricingTokenPrefix) || len(token) != len(pricingTokenPrefix)+43 {
		return false, nil
	}
	raw, err := PricingGrantConfig(ctx)
	if err != nil {
		return false, err
	}
	grants, err := ParsePricingGrants(raw)
	if err != nil {
		return false, err
	}
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
	for _, g := range grants {
		if g.Source != source || subtle.ConstantTimeCompare([]byte(sum), []byte(g.Digest)) != 1 {
			continue
		}
		for _, allowed := range g.IPs {
			if ip.Unmap().String() == allowed {
				return true, nil
			}
		}
	}
	return false, nil
}
