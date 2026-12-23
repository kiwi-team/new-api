package model

import (
	"context"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"gorm.io/gorm"
)

// Counts describe matching error events. A request can have multiple failed
// attempts and still succeed, so these are not terminal failure counts.
type ErrorLogSummary struct {
	Total         int64             `json:"total"`
	Requests      int64             `json:"requests"`
	ClientUIDs    int64             `json:"client_uids" gorm:"column:client_uids"`
	Channels      int64             `json:"channels"`
	ServerErrors  int64             `json:"server_errors"`
	RateLimited   int64             `json:"rate_limited"`
	Start         int64             `json:"start" gorm:"-"`
	End           int64             `json:"end" gorm:"-"`
	BucketSeconds int64             `json:"bucket_seconds" gorm:"-"`
	Trend         []int64           `json:"trend" gorm:"-"`
	TopErrors     []ErrorLogGroup   `json:"top_errors" gorm:"-"`
	TopChannels   []ErrorLogChannel `json:"top_channels" gorm:"-"`
	TopModels     []ErrorLogModel   `json:"top_models" gorm:"-"`
}

type ErrorLogGroup struct {
	StatusCode int    `json:"status_code"`
	ErrorCode  string `json:"error_code"`
	Total      int64  `json:"total"`
	Requests   int64  `json:"requests"`
	SampleID   int    `json:"-"`
	Sample     string `json:"sample" gorm:"-"`
}

type ErrorLogChannel struct {
	ChannelId   int    `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	Total       int64  `json:"total"`
}

type ErrorLogModel struct {
	ModelName string `json:"model_name"`
	Total     int64  `json:"total"`
}

func GetErrorLogSummary(ctx context.Context, req *dto.ErrorLogsRequest) (*ErrorLogSummary, error) {
	start, end, err := errorLogTimeRange(req)
	if err != nil {
		return nil, err
	}
	// The picker allows a future end for refreshing a live window. Do not
	// draw a misleading drop to zero for the part that hasn't happened yet.
	end = max(start, min(end, common.GetTimestamp()))
	base := errorLogQuery(LOG_DB.WithContext(ctx), req, start, end).Session(&gorm.Session{})
	const uniqueRequests = "COUNT(DISTINCT NULLIF(request_id, '')) AS requests"
	var result ErrorLogSummary
	if err := base.Select("COUNT(*) AS total, " + uniqueRequests + `,
		COUNT(DISTINCT NULLIF(client_user_id, '')) AS client_uids,
		COUNT(DISTINCT NULLIF(channel_id, 0)) AS channels,
		COUNT(CASE WHEN status_code BETWEEN 500 AND 599 THEN 1 END) AS server_errors,
		COUNT(CASE WHEN status_code = 429 THEN 1 END) AS rate_limited`).Scan(&result).Error; err != nil {
		return nil, err
	}
	result.Start, result.End = start, end
	const slots = 24
	result.BucketSeconds = max(1, (end-start+slots-1)/slots)
	result.Trend = make([]int64, min(slots, (end-start)/result.BucketSeconds+1))
	result.TopErrors = []ErrorLogGroup{}
	result.TopChannels = []ErrorLogChannel{}
	result.TopModels = []ErrorLogModel{}
	if result.Total == 0 {
		return &result, nil
	}

	// SQLite already divides integer operands as integers. Extra decimal
	// places keep MySQL from rounding up just before a bucket boundary.
	bucket := "FLOOR((created_at - ?) * 1.000000 / ?)"
	if common.UsingLogDatabase(common.DatabaseTypeSQLite) {
		bucket = "(created_at - ?) / ?"
	}
	var trend []struct {
		Slot  int
		Total int64
	}
	if err := base.Select(bucket+" AS slot, COUNT(*) AS total", start, result.BucketSeconds).
		Group("slot").Scan(&trend).Error; err != nil {
		return nil, err
	}
	for _, point := range trend {
		// The inclusive right endpoint belongs to the last bucket.
		result.Trend[min(point.Slot, len(result.Trend)-1)] += point.Total
	}

	const limit = 5
	// Both representations of a missing provider code occur in older logs.
	if err := base.Select("status_code, COALESCE(NULLIF(code, '<nil>'), '') AS error_code, COUNT(*) AS total, MAX(id) AS sample_id, " + uniqueRequests).
		Group("status_code, error_code").Order("total DESC, status_code DESC, error_code ASC").
		Limit(limit).Scan(&result.TopErrors).Error; err != nil {
		return nil, err
	}
	// Fetch one short example for each group without aggregating message
	// text or loading request bodies, headers or timing snapshots.
	ids := make([]int, len(result.TopErrors))
	for i, group := range result.TopErrors {
		ids[i] = group.SampleID
	}
	var examples []struct {
		Id      int
		Message string
	}
	excerpt := "SUBSTR(message, 1, 160)"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		excerpt = "substringUTF8(message, 1, 160)"
	}
	if err := base.Select("id, "+excerpt+" AS message").Where("id IN ?", ids).Scan(&examples).Error; err != nil {
		return nil, err
	}
	for i, group := range result.TopErrors {
		for _, sample := range examples {
			if sample.Id == group.SampleID {
				result.TopErrors[i].Sample = sample.Message
				break
			}
		}
	}

	if err := base.Select("channel_id, MAX(channel_name) AS channel_name, COUNT(*) AS total").
		Group("channel_id").Order("total DESC, channel_id ASC").Limit(limit).Scan(&result.TopChannels).Error; err != nil {
		return nil, err
	}
	if err := base.Select("model_name, COUNT(*) AS total").Where("model_name <> ''").
		Group("model_name").Order("total DESC, model_name ASC").Limit(limit).Scan(&result.TopModels).Error; err != nil {
		return nil, err
	}
	return &result, nil
}
