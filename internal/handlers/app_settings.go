package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/repo"
)

// The procurement app's own settings, kept here instead of the retired legacy
// Go API. Answers keep the shapes the app already reads: {ok, data, revision}.

func (a *API) listAppSettings(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "repository unavailable"})
		return
	}
	items, err := a.procurement.ListAppSettings(c.Request.Context())
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": items})
}

// getAppSetting: a setting never saved answers data null, revision "".
func (a *API) getAppSetting(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "repository unavailable"})
		return
	}
	item, err := a.procurement.GetAppSetting(c.Request.Context(), c.Param("name"))
	if mapProcurementErr(c, err) {
		return
	}
	var data any
	if len(item.Value) > 0 {
		data = item.Value
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": data, "revision": item.RevisionText()})
}

// putAppSetting saves {value, expectedRevision?}. A stale revision answers 409
// REVISION_CONFLICT with the setting as it now stands.
func (a *API) putAppSetting(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "repository unavailable"})
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, repo.MaxAppSettingBytes+4096)
	var body struct {
		Value            json.RawMessage `json:"value"`
		ExpectedRevision string          `json:"expectedRevision"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "JSON body with a value is required"})
		return
	}
	if c.Param("name") == repo.LowStockSharedDeptSetting {
		v, ok := a.checkSharedDeptSetting(c, body.Value)
		if !ok {
			return
		}
		body.Value = v
	}
	saved, err := a.procurement.PutAppSetting(c.Request.Context(), c.Param("name"), body.Value, body.ExpectedRevision, authActorEmail(c))
	if errors.Is(err, repo.ErrRevisionConflict) {
		var data any
		if len(saved.Value) > 0 {
			data = saved.Value
		}
		c.JSON(http.StatusConflict, gin.H{
			"ok": false, "error": "someone else changed this setting; it now shows their version",
			"code": "REVISION_CONFLICT", "revision": saved.RevisionText(), "data": data,
		})
		return
	}
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "data": saved.Value, "revision": saved.RevisionText()})
}

// checkSharedDeptSetting validates the value of lowstock.shared-department: a
// JSON string, blank, or the code of one of HR's departments (stored as HR
// spells it). When HR's list cannot be read, or HR is not configured, the text
// is accepted as typed, as checkDepartment does.
func (a *API) checkSharedDeptSetting(c *gin.Context, raw json.RawMessage) (json.RawMessage, bool) {
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "The shared-stock department must be text: an HR department code, or blank."})
		return nil, false
	}
	v = strings.TrimSpace(v)
	if v != "" && a.departments.Configured() {
		items, _, err := a.departments.List(c.Request.Context())
		if err == nil {
			code := ""
			for _, d := range items {
				if d.Code != "" && strings.EqualFold(d.Code, v) {
					code = d.Code
					break
				}
			}
			if code == "" {
				c.JSON(http.StatusUnprocessableEntity, gin.H{
					"error": "Department \"" + v + "\" is not in HR's list. Use the code of a department from HR's list.",
					"code":  "department_not_in_hr",
				})
				return nil, false
			}
			v = code
		}
	}
	out, _ := json.Marshal(v)
	return out, true
}
