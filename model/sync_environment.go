package model

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"gorm.io/gorm"

	"github.com/QuantumNous/new-api/common"
)

// SyncEnvironment 同步环境配置
type SyncEnvironment struct {
	Id                     int    `json:"id"`
	Name                   string `json:"name" gorm:"type:varchar(128);not null"`
	ApiUrl                 string `json:"api_url" gorm:"type:varchar(512);not null"`
	RootToken              string `json:"root_token,omitempty" gorm:"type:varchar(512);not null"`
	NewApiUser             string `json:"new_api_user" gorm:"type:varchar(256);not null"`
	ClearRootToken         bool   `json:"clear_root_token,omitempty" gorm:"-"`
	HasRootToken           bool   `json:"has_root_token" gorm:"-"`
	PricingTokenCiphertext string `json:"-" gorm:"type:text"`
	PricingSiteID          string `json:"-" gorm:"size:128"`
	Status                 int    `json:"status" gorm:"default:1"` // 1=启用, 2=禁用
	Remark                 string `json:"remark" gorm:"type:varchar(512)"`
	CreatedTime            int64  `json:"created_time" gorm:"bigint"`
	UpdatedTime            int64  `json:"updated_time" gorm:"bigint"`
}

func (SyncEnvironment) TableName() string {
	return "sync_environments"
}

// GetAllSyncEnvironments 获取所有同步环境
func GetAllSyncEnvironments() ([]*SyncEnvironment, error) {
	var environments []*SyncEnvironment
	err := DB.Order("id desc").Find(&environments).Error
	return environments, err
}

// GetEnabledSyncEnvironments 获取所有已启用的同步环境
func GetEnabledSyncEnvironments() ([]*SyncEnvironment, error) {
	var environments []*SyncEnvironment
	err := DB.Where("status = ?", 1).Order("id desc").Find(&environments).Error
	return environments, err
}

// GetSyncEnvironmentById 根据ID获取同步环境
func GetSyncEnvironmentById(id int) (*SyncEnvironment, error) {
	var environment SyncEnvironment
	err := DB.First(&environment, "id = ?", id).Error
	if err != nil {
		return nil, err
	}
	return &environment, nil
}

// GetSyncEnvironmentsByIds 根据ID列表获取同步环境
func GetSyncEnvironmentsByIds(ids []int) ([]*SyncEnvironment, error) {
	var environments []*SyncEnvironment
	err := DB.Where("id IN ?", ids).Find(&environments).Error
	return environments, err
}

// Insert 创建同步环境
func (env *SyncEnvironment) Insert() error {
	if env.Name == "" {
		return errors.New("环境名称不能为空")
	}
	if env.ApiUrl == "" {
		return errors.New("API地址不能为空")
	}
	if env.RootToken != "" && env.NewApiUser == "" {
		return errors.New("new-api-user不能为空")
	}
	env.CreatedTime = common.GetTimestamp()
	env.UpdatedTime = common.GetTimestamp()
	return DB.Create(env).Error
}

// Update 更新同步环境
func (env *SyncEnvironment) Update() error {
	if env.Id == 0 {
		return errors.New("环境ID不能为空")
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		var old SyncEnvironment
		if err := lockForUpdate(tx).First(&old, env.Id).Error; err != nil {
			return err
		}
		changedURL := env.ApiUrl != "" && strings.TrimRight(env.ApiUrl, "/") != strings.TrimRight(old.ApiUrl, "/")
		if env.ClearRootToken {
			if env.RootToken != "" {
				return errors.New("Invalid parameters")
			}
			env.NewApiUser = ""
			if err := tx.Model(&old).Updates(map[string]any{"root_token": "", "new_api_user": ""}).Error; err != nil {
				return err
			}
		}
		if env.RootToken != "" && old.NewApiUser == "" && env.NewApiUser == "" {
			return errors.New("new-api-user不能为空")
		}
		if !env.ClearRootToken && env.RootToken == "" && old.RootToken != "" && changedURL {
			return errors.New("Root token is required")
		}
		if changedURL {
			if err := tx.Model(&old).Updates(map[string]any{"pricing_site_id": "", "pricing_token_ciphertext": ""}).Error; err != nil {
				return err
			}
		}
		env.UpdatedTime = common.GetTimestamp()
		return tx.Model(&old).Omit("PricingSiteID", "PricingTokenCiphertext").Updates(env).Error
	})
}

// Delete 删除同步环境
func (env *SyncEnvironment) Delete() error {
	if env.Id == 0 {
		return errors.New("环境ID不能为空")
	}
	return DB.Delete(env).Error
}

// UpdateStatus 更新环境状态
func (env *SyncEnvironment) UpdateStatus(status int) error {
	return DB.Model(env).Update("status", status).Error
}

// PricingTargetIssue returns a displayable reason an environment cannot be selected.
func (env *SyncEnvironment) PricingTargetIssue() string {
	if err := env.validatePricingAddress(); err != nil {
		return err.Error()
	}
	if _, err := env.PricingToken(); err != nil {
		return err.Error()
	}
	return ""
}

var ErrPricingAddress = errors.New("Target HTTPS address is not allowed")

func (env *SyncEnvironment) validatePricingAddress() error {
	u, err := url.Parse(env.ApiUrl)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ErrPricingAddress
	}
	return nil
}

// BindPricingSite pins the identity returned by the authenticated deployment to this environment.
func (env *SyncEnvironment) BindPricingSite(ctx context.Context, site string) error {
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current SyncEnvironment
		if err := lockForUpdate(tx).Select("api_url", "pricing_site_id").First(&current, env.Id).Error; err != nil {
			return err
		}
		if current.ApiUrl != env.ApiUrl || current.PricingSiteID != "" && current.PricingSiteID != site {
			return ErrPricingIdentityChanged
		}
		if current.PricingSiteID == site {
			return nil
		}
		return tx.Model(&SyncEnvironment{}).Where("id = ?", env.Id).Update("pricing_site_id", site).Error
	})
}

// SetSyncHeaders supplies the registered Root credentials to channel-management requests.
func (env *SyncEnvironment) SetSyncHeaders(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+env.RootToken)
	req.Header.Set("new-api-user", env.NewApiUser)
}
