package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Who holds an asset is its custodian_id, the id of an employee. erp-api owns the employee, so this
// service keeps the id only and asks erp-api for the name when a screen shows it.

// hrFeature is the plan feature that includes erp's employee records.
const hrFeature = "hr_management"

// employeeOption is one employee as the asset screens need it.
type employeeOption struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	EmployeeNumber string `json:"employee_number,omitempty"`
	Left           bool   `json:"left,omitempty"` // no longer on staff
}

// employeesLookup reads names of employees from erp-api, service to service.
type employeesLookup struct {
	baseURL, apiKey string
	// hasFeature is the live plan check: a tenant without HR has nobody to hold an asset.
	hasFeature func(ctx context.Context, tenantID, feature string) bool
}

// SetEmployeesLookup wires the holder picker of the asset register.
func (h *InventoryExtrasHandler) SetEmployeesLookup(baseURL, apiKey string, hasFeature func(ctx context.Context, tenantID, feature string) bool) {
	h.employees = &employeesLookup{baseURL: strings.TrimRight(baseURL, "/"), apiKey: apiKey, hasFeature: hasFeature}
}

// ListEmployeeOptions godoc
// @Summary Employees who can hold an asset
// @Description Staff from erp-api as {id, name, employee_number, left}: a search with q, or the names behind the holder ids of a list with ids. available is false when the tenant's plan has no HR.
// @Tags Assets
// @Produce json
// @Param tenant path string true "Tenant"
// @Param q query string false "Name, staff number or email"
// @Param ids query string false "Comma separated employee ids, people who left included"
// @Success 200 {object} map[string]interface{}
// @Failure 502 {object} map[string]string
// @Security bearerAuth
// @Router /{tenant}/inventory/lookups/employees [get]
func (h *InventoryExtrasHandler) ListEmployeeOptions(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", err.Error())
		return
	}
	if h.employees == nil || h.employees.baseURL == "" ||
		(h.employees.hasFeature != nil && !h.employees.hasFeature(r.Context(), tenantID.String(), hrFeature)) {
		respondJSON(w, http.StatusOK, map[string]any{"data": []employeeOption{}, "available": false})
		return
	}
	rows, err := h.employees.find(r.Context(), tenantID, r.URL.Query().Get("q"), r.URL.Query().Get("ids"))
	if err != nil {
		h.log.Warn("employee lookup failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		writeError(w, http.StatusBadGateway, "STAFF_UNAVAILABLE", "the staff list is unavailable right now")
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"data": rows, "available": true})
}

func (e *employeesLookup) find(ctx context.Context, tenantID uuid.UUID, q, ids string) ([]employeeOption, error) {
	query := url.Values{"limit": {"20"}}
	if ids != "" {
		query = url.Values{"ids": {ids}}
	} else if q != "" {
		query.Set("q", q)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.baseURL+"/api/v1/hrm/employees/lookup?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", e.apiKey)
	req.Header.Set("X-Tenant-ID", tenantID.String())
	resp, err := s2sHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("erp-api answered %d", resp.StatusCode)
	}
	var body struct {
		Data []employeeOption `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("decode employees: %w", err)
	}
	if body.Data == nil {
		body.Data = []employeeOption{}
	}
	return body.Data, nil
}

// holderChoice is the person in a transfer request: left out, the asset stays with whoever holds it;
// null, nobody holds it any more (it went back to the store).
type holderChoice struct {
	given bool
	id    *uuid.UUID
}

func (c *holderChoice) UnmarshalJSON(b []byte) error {
	c.given, c.id = true, nil
	raw := strings.Trim(string(b), `"`)
	if raw == "" || raw == "null" {
		return nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return err
	}
	c.id = &id
	return nil
}
