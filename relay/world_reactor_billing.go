package relay

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/shopspring/decimal"
)

// CreatedAt and ClosedAt come from the same closed Reactor session record.
type reactorSessionMeter struct {
	RateUSD         string
	CreatedAt       *time.Time `json:",omitempty"`
	ClosedAt        *time.Time `json:",omitempty"`
	ReadyObservedAt *time.Time `json:",omitempty"` // Gateway diagnostic only.
}

var reactorUSD = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,9})?$`)

func (r *reactorCoordinator) genieRate(ctx context.Context) (string, error) {
	var catalog struct {
		Models []struct {
			Name string
			Rate struct {
				USD          string `json:"amount_per_sec_usd"`
				Currency     string `json:"currency_code"`
				Denomination string
			}
		}
	}
	if _, err := r.request(ctx, http.MethodGet, "/pricing", nil, &catalog, ""); err != nil {
		return "", err
	}
	for _, model := range catalog.Models {
		rate := model.Rate
		if model.Name == "reactor/genie-4" && rate.Currency == "USD" && rate.Denomination == "second" && reactorUSD.MatchString(rate.USD) {
			price, err := decimal.NewFromString(rate.USD)
			if err == nil && price.IsPositive() {
				return price.String(), nil
			}
		}
	}
	return "", errors.New("Genie-4 USD session price unavailable")
}

// Query closure with the original account credential. Minting another session
// token would require binding to an open session and fails after it closes.
func (j *worldJournal) confirmReactorClosure(ctx context.Context, r *reactorCoordinator, key string) error {
	if !validReactorID(j.ProviderID) {
		return errors.New("Reactor session ID unavailable")
	}
	account := reactorCoordinator{base: r.base, http: r.http, jwt: key}
	path := "/sessions/" + j.ProviderID
	for attempt := range 2 {
		var session struct {
			ID        string `json:"session_id"`
			Closed    bool
			CreatedAt time.Time `json:"created_at"`
			UpdatedAt time.Time `json:"updated_at"`
		}
		if _, err := account.request(ctx, http.MethodGet, path, nil, &session, ""); err != nil {
			return err
		}
		if session.ID != j.ProviderID {
			return errors.New("Reactor session identity mismatch")
		}
		if session.Closed {
			meter := *j.Reactor
			meter.CreatedAt, meter.ClosedAt = &session.CreatedAt, &session.UpdatedAt
			if _, _, ok := meter.usage(); !ok {
				return errors.New("invalid Reactor session timestamps or rate")
			}
			j.Reactor = &meter
			return j.save()
		}
		if attempt == 0 {
			if _, err := account.request(ctx, http.MethodDelete, path, nil, nil, ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// Compute from the persisted endpoints on every recovery. Older pending
// journals may contain cached seconds or a statement from the previous meter.
func (m *reactorSessionMeter) usage() (float64, *decimal.Decimal, bool) {
	if m.CreatedAt == nil || m.CreatedAt.IsZero() || m.ClosedAt == nil || m.ClosedAt.IsZero() {
		return 0, nil, false
	}
	duration := m.ClosedAt.Sub(*m.CreatedAt)
	if duration < 0 || duration > relaycommon.MaxTaskDurationSeconds*time.Second || !reactorUSD.MatchString(m.RateUSD) {
		return 0, nil, false
	}
	rate, err := decimal.NewFromString(m.RateUSD)
	if err != nil || !rate.IsPositive() {
		return 0, nil, false
	}
	seconds := decimal.New(duration.Nanoseconds(), -9)
	amount := seconds.Mul(rate)
	return seconds.InexactFloat64(), &amount, true
}
