package controller

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/objectstorage"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func ObjectStorageMedia(c *gin.Context) {
	service.ServeStorageMedia(c.Writer, c.Request, c.Param("target"), strings.TrimPrefix(c.Param("key"), "/"))
}

func storageAPIError(c *gin.Context, err error) {
	status := http.StatusServiceUnavailable
	key := "Object storage unavailable"
	switch {
	case errors.Is(err, service.ErrStorageProbeRead), errors.Is(err, service.ErrStorageProbeWrite):
		key = err.Error()
	case errors.Is(err, model.ErrStorageConflict):
		status = 409
		key = err.Error()
	case errors.Is(err, objectstorage.ErrInvalid):
		status = 400
		key = err.Error()
	case errors.Is(err, service.ErrStorageKey):
		key = err.Error()
	}
	common.ApiErrorStatus(c, status, common.NewMessage(key))
}

func GetObjectStorage(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	view, err := service.GetStorageView(c.Request.Context())
	if err != nil {
		storageAPIError(c, err)
		return
	}
	common.ApiSuccess(c, view)
}

func ManageObjectStorage(action string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 16384))
		if err != nil {
			storageAPIError(c, objectstorage.ErrInvalid)
			return
		}
		var edit service.StorageEdit
		var input service.StorageAction
		var payload any = &input
		if action == "save" {
			payload = &edit
		}
		if common.DecodeStrictJsonBody(bytes.NewReader(raw), payload) != nil {
			storageAPIError(c, objectstorage.ErrInvalid)
			return
		}
		if action == "activate" || action == "disable" {
			hash := sha256.New()
			fmt.Fprintln(hash, action)
			hash.Write(raw)
			binding, _ := common.Marshal(map[string]string{"change_hash": fmt.Sprintf("%x", hash.Sum(nil))})
			if middleware.RequireSecurityProof(c, service.VerificationOperation{Scope: service.VerificationScopeStorage, Context: binding}) == nil {
				return
			}
		}
		if action == "save" {
			input.ID, err = service.SaveStorageTarget(c.Request.Context(), edit)
			input.Revision = edit.Revision
		} else {
			err = service.ChangeStorage(c.Request.Context(), action, input)
		}
		if err != nil {
			storageAPIError(c, err)
			return
		}
		if action != "test" {
			input.Revision++
		}
		recordManageAudit(c, "object_storage."+action, map[string]any{"target": input.ID, "revision": input.Revision})
		common.ApiSuccess(c, gin.H{"id": input.ID, "revision": input.Revision})
	}
}
