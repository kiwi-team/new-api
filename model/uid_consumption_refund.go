package model

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

var (
	ErrRefundUnavailable = errors.New("UID consumption is unavailable or has changed")
	ErrRefundAmount      = errors.New("invalid UID refund amount")
	ErrRefundTime        = errors.New("invalid UID refund time")
	refundUSD            = regexp.MustCompile(`^[0-9]{1,12}(\.[0-9]{1,6})?$`)
)

// A refund is a standalone credit. CreatedAt determines the billing period,
// while OperatedAt records when root actually confirmed the credit.
type UIDConsumptionRefund struct {
	ID       int64  `json:"id" gorm:"primaryKey"`
	RefundNo string `json:"refund_no" gorm:"size:64;index;not null"`
	// The generated refund log ID never refers to a consumption request.
	LogRequestID string `json:"-" gorm:"column:request_id;size:64;index:idx_uid_consumption_refunds_request_id;not null"`
	ScopeBefore  int64  `json:"scope_before" gorm:"column:original_quota;type:bigint;not null"`
	InputHash    string `json:"-" gorm:"size:64;not null"`
	// Only one preview can spend a given prior balance for a UID/month/plan.
	SourceKey      string `json:"-" gorm:"size:64;uniqueIndex:uid_refund_source,priority:1;not null"`
	RefundedBefore int64  `json:"-" gorm:"type:bigint;uniqueIndex:uid_refund_source,priority:2;not null"`
	ClientUserID   string `json:"client_user_id" gorm:"size:200;index;not null"`
	AllocationID   int    `json:"allocation_id"`
	ProjectID      int    `json:"project_id"`
	ProjectName    string `json:"project_name" gorm:"size:200"`
	PlanID         int    `json:"plan_id"`
	RefundQuota    int    `json:"refund_quota" gorm:"type:bigint;not null"`
	CreatedAt      int64  `json:"created_at" gorm:"autoCreateTime:false"`
	OperatedAt     int64  `json:"operated_at"`
	OperatorID     int    `json:"operator_id"`
	Reason         string `json:"reason" gorm:"type:text"`
	LoggedAt       int64  `json:"logged_at" gorm:"index;not null"`
}

func (UIDConsumptionRefund) TableName() string { return "uid_consumption_refunds" }

type RefundRequest struct {
	UID          string `json:"uid"`
	AllocationID int    `json:"allocation_id"` // Zero means non-project usage.
	CreatedAt    int64  `json:"created_at"`
	AmountUSD    string `json:"amount_usd"`
	Reason       string `json:"reason"`
	RefundNo     string `json:"refund_no"`
}

type RefundPreview struct {
	Refund      UIDConsumptionRefund `json:"refund"`
	MonthlyUsed int64                `json:"monthly_used"`
	ScopeUsed   int64                `json:"scope_used"`
}

type UIDRefundReceipt struct {
	RefundNo   string `json:"refund_no"`
	Total      int    `json:"total"`
	LogPending bool   `json:"log_pending"`
	Replayed   bool   `json:"-"`
}

// The cap is the net consumption in the selected billing month, regardless
// of which day incurred it. No original request or log database is needed.
func (p *RefundPreview) checkBalance(db *gorm.DB, now int64) error {
	r := p.Refund
	var uid CliendUserQuota
	if err := db.Where("client_user_id = ?", r.ClientUserID).Take(&uid).Error; err != nil {
		return err
	}
	if uid.ClientUserId != r.ClientUserID {
		return ErrRefundUnavailable
	}
	start, end := common.BillingMonthRangeUnix(r.CreatedAt)
	var balances struct {
		Monthly int64
		Scope   int64
	}
	q := db.Model(&QuotaData{}).Where("client_user_id = ? AND created_at BETWEEN ? AND ?", r.ClientUserID, start, end)
	if err := q.Select("COALESCE(SUM(quota), 0) AS monthly, COALESCE(SUM(CASE WHEN COALESCE(project_name, '') = ? AND COALESCE(plan_id, 0) = ? THEN quota ELSE 0 END), 0) AS scope", r.ProjectName, r.PlanID).Scan(&balances).Error; err != nil {
		return err
	}
	p.MonthlyUsed, p.ScopeUsed = balances.Monthly, balances.Scope
	if start == common.BillingMonthStartUnix(now) {
		p.MonthlyUsed = int64(uid.UsedQuota)
	}
	if int64(r.RefundQuota) > min(p.ScopeUsed, p.MonthlyUsed) {
		return ErrRefundAmount
	}
	return nil
}

func PreviewUIDRefund(ctx context.Context, req RefundRequest, operatorID int) (*RefundPreview, error) {
	now := common.GetTimestamp()
	if req.CreatedAt <= 0 || req.CreatedAt > now {
		return nil, ErrRefundTime
	}
	if operatorID <= 0 || strings.TrimSpace(req.UID) == "" || req.AllocationID < 0 || strings.TrimSpace(req.Reason) == "" || len(req.Reason) > 2000 || strings.ContainsRune(req.Reason, 0) {
		return nil, ErrRefundUnavailable
	}
	if !refundUSD.MatchString(req.AmountUSD) {
		return nil, ErrRefundAmount
	}
	dollars, err := decimal.NewFromString(req.AmountUSD)
	if err != nil {
		return nil, ErrRefundAmount
	}
	units := dollars.Mul(decimal.NewFromFloat(common.QuotaPerUnit))
	if !units.IsInteger() || !units.IsPositive() {
		return nil, ErrRefundAmount
	}
	amount, err := common.WalletQuotaFromDecimalStrict(units)
	if err != nil {
		return nil, ErrRefundAmount
	}
	db := DB.WithContext(ctx)
	r := UIDConsumptionRefund{ClientUserID: req.UID, AllocationID: req.AllocationID, CreatedAt: req.CreatedAt, RefundQuota: amount, OperatorID: operatorID, Reason: req.Reason}
	if req.AllocationID != 0 {
		var alloc ProjectAllocation
		if err := db.Where("id = ? AND client_user_id = ?", req.AllocationID, req.UID).Take(&alloc).Error; err != nil {
			return nil, err
		}
		if alloc.ClientUserId != req.UID || alloc.ProjectId <= 0 || alloc.PlanId < 0 {
			return nil, ErrRefundUnavailable
		}
		if alloc.UsedQuota < amount {
			return nil, ErrRefundAmount
		}
		var project Project
		if err := db.First(&project, alloc.ProjectId).Error; err != nil {
			return nil, err
		}
		if project.ProjectName == "" {
			return nil, ErrRefundUnavailable
		}
		r.ProjectID, r.ProjectName, r.PlanID = alloc.ProjectId, project.ProjectName, alloc.PlanId
	}
	scope, err := common.Marshal([]any{req.UID, common.BillingMonthStartUnix(req.CreatedAt), r.ProjectID, r.PlanID})
	if err != nil {
		return nil, err
	}
	r.SourceKey = QuotaDataActionID("uid-refund-scope", string(scope))
	if err := db.Model(&UIDConsumptionRefund{}).Where("source_key = ?", r.SourceKey).Select("COALESCE(SUM(refund_quota), 0)").Scan(&r.RefundedBefore).Error; err != nil {
		return nil, err
	}
	preview := &RefundPreview{Refund: r}
	if err := preview.checkBalance(db, now); err != nil {
		return nil, err
	}
	encoded, err := common.Marshal([]any{r, r.RefundedBefore, common.BillingMonthStartUnix(now)})
	if err != nil {
		return nil, err
	}
	preview.Refund.RefundNo = QuotaDataActionID("uid-refund", string(encoded))
	preview.Refund.LogRequestID = QuotaDataActionID("uid-refund-log", preview.Refund.RefundNo)
	preview.Refund.ScopeBefore = preview.ScopeUsed
	return preview, nil
}

func committedUIDRefund(db *gorm.DB, no, inputHash string) (*UIDRefundReceipt, error) {
	var row UIDConsumptionRefund
	result := db.Where("refund_no = ?", no).Limit(1).Find(&row)
	if result.Error != nil || result.RowsAffected == 0 {
		return nil, result.Error
	}
	if row.InputHash != inputHash {
		return nil, ErrRefundUnavailable
	}
	return &UIDRefundReceipt{RefundNo: no, Total: row.RefundQuota, LogPending: row.LoggedAt == 0, Replayed: true}, nil
}

func CommitUIDRefund(ctx context.Context, req RefundRequest, operatorID int) (*UIDRefundReceipt, error) {
	if len(req.RefundNo) != 64 || operatorID <= 0 {
		return nil, ErrRefundUnavailable
	}
	db := DB.WithContext(ctx)
	encoded, err := common.Marshal([]any{operatorID, req})
	if err != nil {
		return nil, err
	}
	inputHash := QuotaDataActionID("uid-refund-confirm", string(encoded))
	if receipt, err := committedUIDRefund(db, req.RefundNo, inputHash); err != nil || receipt != nil {
		return receipt, err
	}
	preview, err := PreviewUIDRefund(ctx, req, operatorID)
	if err == nil && preview.Refund.RefundNo != req.RefundNo {
		err = ErrRefundUnavailable
	}
	if err == nil {
		preview.Refund.InputHash = inputHash
		err = db.Transaction(preview.apply)
	}
	if err != nil {
		// A concurrent retry can observe the first confirmation at any stage.
		if prior, lookupErr := committedUIDRefund(db, req.RefundNo, inputHash); lookupErr == nil && prior != nil {
			return prior, nil
		}
		return nil, err
	}
	invalidateMonthlyNonProjectQuotaCache(map[string]struct{}{req.UID: {}})
	receipt := &UIDRefundReceipt{RefundNo: req.RefundNo, Total: preview.Refund.RefundQuota}
	if DB != LOG_DB {
		if err := deliverUIDRefundLogs(ctx, req.RefundNo); err != nil {
			receipt.LogPending = true
			common.SysError(fmt.Sprintf("UID refund %s committed, log delivery pending: %v", req.RefundNo, err))
		}
	}
	return receipt, nil
}

func (p *RefundPreview) apply(tx *gorm.DB) error {
	r := &p.Refund
	r.OperatedAt = common.GetTimestamp()
	if DB == LOG_DB {
		r.LoggedAt = r.OperatedAt
	}
	// First statement is a write for SQLite. The unique scope/prior pair
	// prevents two previews from consuming the same remaining balance.
	if err := tx.Create(r).Error; err != nil {
		return err
	}
	if err := p.checkBalance(tx, r.OperatedAt); err != nil {
		return err
	}
	// Use a separate hourly correction bucket. Never attribute a gift to
	// a model request, token, user account or channel.
	delta := QuotaData{ClientUserId: r.ClientUserID, ProjectName: r.ProjectName, PlanId: r.PlanID, ClientScenairo: "UIDRefund", CreatedAt: r.CreatedAt - r.CreatedAt%3600, Quota: -r.RefundQuota}
	key, err := delta.bucketKey()
	if err != nil {
		return err
	}
	if err := delta.persistBucket(tx, key); err != nil {
		return err
	}
	if r.AllocationID != 0 {
		result := tx.Model(&ProjectAllocation{}).Where("id = ? AND client_user_id = ? AND project_id = ? AND plan_id = ? AND used_quota >= ?", r.AllocationID, r.ClientUserID, r.ProjectID, r.PlanID, r.RefundQuota).
			UpdateColumn("used_quota", gorm.Expr("used_quota - ?", r.RefundQuota))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrRefundUnavailable
		}
	}
	if common.BillingMonthStartUnix(r.CreatedAt) == common.BillingMonthStartUnix(r.OperatedAt) {
		result := tx.Model(&CliendUserQuota{}).Where("client_user_id = ? AND used_quota >= ?", r.ClientUserID, r.RefundQuota).
			Updates(map[string]any{"used_quota": gorm.Expr("used_quota - ?", r.RefundQuota), "updated_at": r.OperatedAt})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrRefundUnavailable
		}
	}
	if DB == LOG_DB {
		return tx.Create(r.refundLog()).Error
	}
	return nil
}

func (r UIDConsumptionRefund) refundLog() *Log {
	other := NewLogOther()
	other.SetPublic("uid_refund", true)
	content := other.setContent([]*common.Message{common.NewMessage("UID consumption refund")})
	return &Log{RequestId: r.LogRequestID, Type: LogTypeRefund, CreatedAt: r.CreatedAt, Quota: -r.RefundQuota, ClientUserId: r.ClientUserID, ClientScenairo: "UIDRefund", ProjectName: r.ProjectName, PlanId: r.PlanID, Content: content, Other: other.JSONString()}
}

// Retry only the log projection. A stable request ID handles an insert that
// succeeded before its acknowledgement was lost, including on ClickHouse.
func deliverUIDRefundLogs(ctx context.Context, no string) error {
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&UIDConsumptionRefund{}).Where("refund_no = ? AND logged_at = 0", no).Update("logged_at", common.GetTimestamp())
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		var row UIDConsumptionRefund
		if err := tx.Where("refund_no = ?", no).Take(&row).Error; err != nil {
			return err
		}
		logs := LOG_DB.WithContext(ctx)
		if LOG_DB == DB {
			logs = tx
		}
		var count int64
		if err := logs.Model(&Log{}).Where("type = ? AND request_id = ?", LogTypeRefund, row.LogRequestID).Count(&count).Error; err != nil || count > 0 {
			return err
		}
		return logs.Create(row.refundLog()).Error
	})
}

func RetryUIDRefundLogs(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var numbers []string
			err := DB.WithContext(ctx).Model(&UIDConsumptionRefund{}).Where("logged_at = 0").Distinct("refund_no").Limit(50).Pluck("refund_no", &numbers).Error
			if err != nil {
				common.SysError(fmt.Sprintf("UID refund log lookup failed: %v", err))
				continue
			}
			for _, no := range numbers {
				if err := deliverUIDRefundLogs(ctx, no); err != nil {
					common.SysError(fmt.Sprintf("UID refund log delivery failed for %s: %v", no, err))
				}
			}
		}
	}
}
