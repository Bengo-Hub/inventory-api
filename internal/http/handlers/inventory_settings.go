package handlers

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	authclient "github.com/Bengo-Hub/shared-auth-client"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/schema"
	entconfig "github.com/bengobox/inventory-service/internal/ent/tenantinventoryconfig"
	invmiddleware "github.com/bengobox/inventory-service/internal/http/middleware"
	"github.com/bengobox/inventory-service/internal/modules/breakbulk"
	"github.com/bengobox/inventory-service/internal/modules/bulkjobs"
	"github.com/bengobox/inventory-service/internal/modules/items"
	"github.com/bengobox/inventory-service/internal/modules/rbac"
	"github.com/bengobox/inventory-service/internal/modules/tenantconfig"
	"github.com/bengobox/inventory-service/internal/platform/treasury"
)

// DefaultUnitReorderLevels returns sensible per-unit reorder minimums used when
// an item has no explicit reorder level configured and the tenant has no custom
// unit defaults saved. Values are in the natural unit (e.g. g for GRAM, ml for ML).
func DefaultUnitReorderLevels() map[string]int {
	return map[string]int{
		"pc":    10,  // PIECE
		"cup":   10,  // CUP
		"srv":   20,  // SERVING
		"bowl":  5,   // BOWL
		"plate": 5,   // PLATE
		"slice": 10,  // SLICE
		"kg":    5,   // KG
		"g":     500, // GRAM
		"L":     5,   // LITRE
		"ml":    500, // ML
		"box":   3,   // BOX
		"btl":   5,   // BOTTLE
		"shot":  50,  // SHOT
		"pack":  5,   // PACK
		"bag":   5,   // BAG
	}
}

// InventorySettingsHandler manages typed tenant inventory configuration.
type InventorySettingsHandler struct {
	log      *zap.Logger
	db       *ent.Client
	rbacSvc  *rbac.Service
	treasury *treasury.Client
	itemsSvc *items.Service
	jobs     *bulkjobs.Service
}

// SetCatalogTaxJobs wires the items service and bulk-job runner used to apply a changed default
// tax code to every item, and to report the automatic (band) code on the settings payload.
func (h *InventorySettingsHandler) SetCatalogTaxJobs(itemsSvc *items.Service, jobs *bulkjobs.Service) {
	h.itemsSvc, h.jobs = itemsSvc, jobs
}

func NewInventorySettingsHandler(log *zap.Logger, db *ent.Client) *InventorySettingsHandler {
	return &InventorySettingsHandler{log: log, db: db}
}

// SetTreasuryClient injects the treasury S2S client used to source the tenant's tax codes.
func (h *InventorySettingsHandler) SetTreasuryClient(c *treasury.Client) {
	h.treasury = c
}

// SetRBACService injects the RBAC service so settings mutations enforce per-action permissions.
func (h *InventorySettingsHandler) SetRBACService(svc *rbac.Service) {
	h.rbacSvc = svc
}

type inventorySettingsResponse struct {
	TenantID string `json:"tenant_id"`
	// Stock thresholds
	LowStockThresholdPct      float64        `json:"low_stock_threshold_pct"`
	CriticalStockThresholdPct float64        `json:"critical_stock_threshold_pct"`
	DefaultReorderLevel       int            `json:"default_reorder_level"`
	UnitReorderDefaults       map[string]int `json:"unit_reorder_defaults"`
	ExpiryWarningDays         int            `json:"expiry_warning_days"`
	// Notifications
	EnableLowStockNotifications bool    `json:"enable_low_stock_notifications"`
	EnableExpiryNotifications   bool    `json:"enable_expiry_notifications"`
	NotificationEmail           *string `json:"notification_email"`
	DefaultWarehouseID          *string `json:"default_warehouse_id"`
	// Tracking
	EnableLotTracking             bool `json:"enable_lot_tracking"`
	EnableExpiryTracking          bool `json:"enable_expiry_tracking"`
	PurchaseOrderApprovalRequired bool `json:"purchase_order_approval_required"`
	AutoAdjustOnTransfer          bool `json:"auto_adjust_on_transfer"`
	// Non-depletion (manual stock tracking) policy
	RecipeItemsNonDepletingDefault bool `json:"recipe_items_non_depleting_default"`
	RecordTheoreticalUsage         bool `json:"record_theoretical_usage"`
	// Availability policy: false (default) keeps availability manual-only; stock-outs only alert.
	AutoHideOnStockOut bool `json:"auto_hide_on_stock_out"`
	// Modules
	LotsModuleEnabled         bool `json:"lots_module_enabled"`
	RecipesModuleEnabled      bool `json:"recipes_module_enabled"`
	PurchaseOrdersEnabled     bool `json:"purchase_orders_enabled"`
	SupplierManagementEnabled bool `json:"supplier_management_enabled"`
	// Add-on (platform-admin grant required, see subscriptions-api's TenantFeatureGrant)
	PerOutletPricingEnabled   bool `json:"per_outlet_pricing_enabled"`
	BatchPeriodPricingEnabled bool `json:"batch_period_pricing_enabled"`
	StockAgingThresholdDays   int  `json:"stock_aging_threshold_days"`
	// Hospitality modules
	EnableRoomPricing        bool `json:"enable_room_pricing"`
	EnableFacilityBooking    bool `json:"enable_facility_booking"`
	EnableConferencePackages bool `json:"enable_conference_packages"`
	// Costing & tax / compliance
	CostingMethod              string   `json:"costing_method"` // wavg|fifo|lifo|fefo
	DefaultTargetMarginPercent *float64 `json:"default_target_margin_percent"`
	PricesInclusiveOfTax       bool     `json:"prices_inclusive_of_tax"`
	DefaultTaxCode             string   `json:"default_tax_code"` // "" = automatic
	// AutomaticTaxCode is what "automatic" resolves to now: band B (VAT 16%) while treasury
	// reports the business VAT-active, band D (Non-VAT) otherwise. Omitted when treasury is down.
	AutomaticTaxCode string `json:"automatic_tax_code,omitempty"`
	VATActive        *bool  `json:"vat_active,omitempty"`
	// TaxCodeJob is set on the save that changed the default: the background job applying it.
	TaxCodeJob *taxCodeJobInfo `json:"tax_code_job,omitempty"`
	// Label printing — tenant's saved default template/format for barcode label printing (see
	// inventory-api/internal/modules/barcode.LabelTemplateByName for valid template names).
	LabelPrintDefaults schema.LabelPrintDefaults `json:"label_print_defaults"`
	// AutoBreakBulk is the effective switch: the tenant's choice, else the platform default.
	AutoBreakBulk bool `json:"auto_break_bulk"`
	// Settings is the open tunables bag (price_guard and similar).
	Settings  map[string]any `json:"settings,omitempty"`
	UpdatedAt string         `json:"updated_at"`
}

func toInventorySettingsResponse(c *ent.TenantInventoryConfig) inventorySettingsResponse {
	unitDefaults := c.UnitReorderDefaults
	if unitDefaults == nil {
		unitDefaults = DefaultUnitReorderLevels()
	}
	return inventorySettingsResponse{
		TenantID:                       c.TenantID.String(),
		LowStockThresholdPct:           c.LowStockThresholdPct,
		CriticalStockThresholdPct:      c.CriticalStockThresholdPct,
		DefaultReorderLevel:            c.DefaultReorderLevel,
		UnitReorderDefaults:            unitDefaults,
		ExpiryWarningDays:              c.ExpiryWarningDays,
		EnableLowStockNotifications:    c.EnableLowStockNotifications,
		EnableExpiryNotifications:      c.EnableExpiryNotifications,
		NotificationEmail:              c.NotificationEmail,
		DefaultWarehouseID:             c.DefaultWarehouseID,
		EnableLotTracking:              c.EnableLotTracking,
		EnableExpiryTracking:           c.EnableExpiryTracking,
		PurchaseOrderApprovalRequired:  c.PurchaseOrderApprovalRequired,
		AutoAdjustOnTransfer:           c.AutoAdjustOnTransfer,
		RecipeItemsNonDepletingDefault: c.RecipeItemsNonDepletingDefault,
		RecordTheoreticalUsage:         c.RecordTheoreticalUsage,
		AutoHideOnStockOut:             c.AutoHideOnStockOut,
		LotsModuleEnabled:              c.LotsModuleEnabled,
		RecipesModuleEnabled:           c.RecipesModuleEnabled,
		PurchaseOrdersEnabled:          c.PurchaseOrdersEnabled,
		SupplierManagementEnabled:      c.SupplierManagementEnabled,
		PerOutletPricingEnabled:        c.PerOutletPricingEnabled,
		BatchPeriodPricingEnabled:      c.BatchPeriodPricingEnabled,
		StockAgingThresholdDays:        c.StockAgingThresholdDays,
		EnableRoomPricing:              c.EnableRoomPricing,
		EnableFacilityBooking:          c.EnableFacilityBooking,
		EnableConferencePackages:       c.EnableConferencePackages,
		CostingMethod:                  c.CostingMethod.String(),
		DefaultTargetMarginPercent:     c.DefaultTargetMarginPercent,
		PricesInclusiveOfTax:           c.PricesInclusiveOfTax,
		DefaultTaxCode:                 c.DefaultTaxCode,
		LabelPrintDefaults:             c.LabelPrintDefaults,
		AutoBreakBulk:                  breakbulk.Enabled(c.Settings),
		Settings:                       c.Settings,
		UpdatedAt:                      c.UpdatedAt.Format("2006-01-02T15:04:05Z"),
	}
}

// taxCodeJobInfo describes the job a default tax code change queued.
type taxCodeJobInfo struct {
	JobID string `json:"job_id,omitempty"`
	Code  string `json:"code"`
	Items int    `json:"items"`
}

// withTaxContext adds the automatic tax code and VAT status to a settings payload.
func (h *InventorySettingsHandler) withTaxContext(r *http.Request, tenantID uuid.UUID, resp inventorySettingsResponse) inventorySettingsResponse {
	if h.itemsSvc == nil {
		return resp
	}
	if code, vat, err := h.itemsSvc.BandTaxCode(r.Context(), tenantID); err == nil {
		resp.AutomaticTaxCode = code
		resp.VATActive = &vat
	}
	return resp
}

func (h *InventorySettingsHandler) getOrCreate(r *http.Request, tenantID uuid.UUID) (*ent.TenantInventoryConfig, error) {
	ctx := r.Context()
	cfg, err := h.db.TenantInventoryConfig.Query().
		Where(entconfig.TenantID(tenantID)).
		Only(ctx)
	if err == nil {
		return cfg, nil
	}
	if !ent.IsNotFound(err) {
		return nil, err
	}
	created, err := h.db.TenantInventoryConfig.Create().
		SetTenantID(tenantID).
		Save(ctx)
	if err == nil {
		tenantconfig.Invalidate(tenantID)
	}
	return created, err
}

// GetSettings handles GET /{tenant}/inventory/settings
func (h *InventorySettingsHandler) GetSettings(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_tenant", "invalid tenant ID")
		return
	}
	cfg, err := h.getOrCreate(r, tenantID)
	if err != nil {
		h.log.Error("get inventory settings", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load settings")
		return
	}
	writeJSON(w, http.StatusOK, h.withTaxContext(r, tenantID, toInventorySettingsResponse(cfg)))
}

type updateInventorySettingsInput struct {
	LowStockThresholdPct           *float64                   `json:"low_stock_threshold_pct"`
	CriticalStockThresholdPct      *float64                   `json:"critical_stock_threshold_pct"`
	DefaultReorderLevel            *int                       `json:"default_reorder_level"`
	UnitReorderDefaults            map[string]int             `json:"unit_reorder_defaults"`
	ExpiryWarningDays              *int                       `json:"expiry_warning_days"`
	EnableLowStockNotifications    *bool                      `json:"enable_low_stock_notifications"`
	EnableExpiryNotifications      *bool                      `json:"enable_expiry_notifications"`
	NotificationEmail              *string                    `json:"notification_email"`
	DefaultWarehouseID             *string                    `json:"default_warehouse_id"`
	EnableLotTracking              *bool                      `json:"enable_lot_tracking"`
	EnableExpiryTracking           *bool                      `json:"enable_expiry_tracking"`
	PurchaseOrderApprovalRequired  *bool                      `json:"purchase_order_approval_required"`
	AutoAdjustOnTransfer           *bool                      `json:"auto_adjust_on_transfer"`
	RecipeItemsNonDepletingDefault *bool                      `json:"recipe_items_non_depleting_default"`
	RecordTheoreticalUsage         *bool                      `json:"record_theoretical_usage"`
	AutoHideOnStockOut             *bool                      `json:"auto_hide_on_stock_out"`
	EnableRoomPricing              *bool                      `json:"enable_room_pricing"`
	EnableFacilityBooking          *bool                      `json:"enable_facility_booking"`
	EnableConferencePackages       *bool                      `json:"enable_conference_packages"`
	PerOutletPricingEnabled        *bool                      `json:"per_outlet_pricing_enabled"`
	BatchPeriodPricingEnabled      *bool                      `json:"batch_period_pricing_enabled"`
	StockAgingThresholdDays        *int                       `json:"stock_aging_threshold_days"`
	DefaultTargetMarginPercent     *float64                   `json:"default_target_margin_percent"`
	PricesInclusiveOfTax           *bool                      `json:"prices_inclusive_of_tax"`
	DefaultTaxCode                 *string                    `json:"default_tax_code"`
	CostingMethod                  *string                    `json:"costing_method"`
	LabelPrintDefaults             *schema.LabelPrintDefaults `json:"label_print_defaults"`
	// AutoBreakBulk turns the opening of sealed packs at sale on or off (modules/breakbulk).
	AutoBreakBulk *bool `json:"auto_break_bulk"`
	// Settings keys are merged into the stored bag; a key set to null is removed.
	Settings map[string]any `json:"settings"`
}

// lockedSettingEnable returns the plan feature of the first gated toggle the request turns on
// (stored false, requested true) while the tenant's plan lacks that feature, or "" when the
// update may proceed. Resending a toggle's stored value, or turning one off, is never refused.
func lockedSettingEnable(input updateInventorySettingsInput, cfg *ent.TenantInventoryConfig, featureEnabled func(string) bool) string {
	toggles := []struct {
		requested *bool
		stored    bool
		feature   string
	}{
		{input.EnableLowStockNotifications, cfg.EnableLowStockNotifications, "stock_alerts"},
		{input.EnableExpiryNotifications, cfg.EnableExpiryNotifications, "expiry_alerts"},
		{input.EnableLotTracking, cfg.EnableLotTracking, "lots_batches"},
		{input.EnableExpiryTracking, cfg.EnableExpiryTracking, "batch_expiry_tracking"},
		{input.PerOutletPricingEnabled, cfg.PerOutletPricingEnabled, "multi_branch_pricing"},
		{input.BatchPeriodPricingEnabled, cfg.BatchPeriodPricingEnabled, "batch_period_pricing"},
	}
	for _, t := range toggles {
		if t.requested != nil && *t.requested && !t.stored && !featureEnabled(t.feature) {
			return t.feature
		}
	}
	return lockedBagChange(input.Settings, cfg, featureEnabled)
}

// lockedBagChange is lockedSettingEnable for the settings bag: turning pay-on-receipt on needs
// receipt_auto_settle, and setting the tenant's own price guard factors needs purchase_price_guard
// (the guard itself always runs on the platform factors). Turning either off, clearing it or
// resending the stored value is never refused.
func lockedBagChange(settings map[string]any, cfg *ent.TenantInventoryConfig, featureEnabled func(string) bool) string {
	if len(settings) == 0 {
		return ""
	}
	if raw, ok := settings[tenantconfig.ReceiptSettlementKey].(map[string]any); ok {
		on, _ := raw["auto_settle_on_receipt"].(bool)
		if on && !tenantconfig.ReceiptAutoSettleSaved(cfg) && !featureEnabled("receipt_auto_settle") {
			return "receipt_auto_settle"
		}
	}
	if raw, present := settings["price_guard"]; present && raw != nil {
		var stored any
		if cfg != nil && cfg.Settings != nil {
			stored = cfg.Settings["price_guard"]
		}
		if !reflect.DeepEqual(raw, stored) && !featureEnabled("purchase_price_guard") {
			return "purchase_price_guard"
		}
	}
	return ""
}

// PutSettings handles PUT /{tenant}/inventory/settings
func (h *InventorySettingsHandler) PutSettings(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_tenant", "invalid tenant ID")
		return
	}

	var input updateInventorySettingsInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", "invalid request body")
		return
	}

	cfg, err := h.getOrCreate(r, tenantID)
	if err != nil {
		h.log.Error("get inventory settings for update", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load settings")
		return
	}

	// Alert/tracking toggles are plan-gated per the use-case PowerSuite specs
	// (docs/subscription-plans in subscriptions-api). The settings page sends every toggle on
	// save, so only a false-to-true change of a locked toggle is refused: a toggle that is already
	// on (a downgraded tenant) or stays off saves fine, and disabling is always allowed.
	// Exempt/demo/service-charge tenants pass via FeatureEnabled.
	if claims, ok := authclient.ClaimsFromContext(r.Context()); ok {
		if feature := lockedSettingEnable(input, cfg, claims.FeatureEnabled); feature != "" {
			authclient.WriteFeatureLocked(w, feature, "")
			return
		}
	}

	// A new default tax code must be one of the tenant's treasury codes ("" means automatic). A
	// change is applied to every item afterwards, replacing codes set on single items.
	taxDefaultChanged := false
	if input.DefaultTaxCode != nil {
		code := strings.TrimSpace(*input.DefaultTaxCode)
		if code != "" && h.itemsSvc != nil {
			canonical, verr := h.itemsSvc.CanonicalTaxCode(r.Context(), tenantID, code)
			if verr != nil {
				writeError(w, http.StatusUnprocessableEntity, "invalid_tax_code", verr.Error())
				return
			}
			code = canonical
		}
		input.DefaultTaxCode = &code
		taxDefaultChanged = !strings.EqualFold(code, cfg.DefaultTaxCode)
	}

	upd := cfg.Update()
	if input.LowStockThresholdPct != nil {
		upd = upd.SetLowStockThresholdPct(*input.LowStockThresholdPct)
	}
	if input.CriticalStockThresholdPct != nil {
		upd = upd.SetCriticalStockThresholdPct(*input.CriticalStockThresholdPct)
	}
	if input.DefaultReorderLevel != nil {
		upd = upd.SetDefaultReorderLevel(*input.DefaultReorderLevel)
	}
	if input.UnitReorderDefaults != nil {
		upd = upd.SetUnitReorderDefaults(input.UnitReorderDefaults)
	}
	if input.ExpiryWarningDays != nil {
		upd = upd.SetExpiryWarningDays(*input.ExpiryWarningDays)
	}
	if input.EnableLowStockNotifications != nil {
		upd = upd.SetEnableLowStockNotifications(*input.EnableLowStockNotifications)
	}
	if input.EnableExpiryNotifications != nil {
		upd = upd.SetEnableExpiryNotifications(*input.EnableExpiryNotifications)
	}
	if input.NotificationEmail != nil {
		upd = upd.SetNotificationEmail(*input.NotificationEmail)
	}
	if input.DefaultWarehouseID != nil {
		upd = upd.SetDefaultWarehouseID(*input.DefaultWarehouseID)
	}
	if input.EnableLotTracking != nil {
		upd = upd.SetEnableLotTracking(*input.EnableLotTracking)
	}
	if input.EnableExpiryTracking != nil {
		upd = upd.SetEnableExpiryTracking(*input.EnableExpiryTracking)
	}
	if input.PurchaseOrderApprovalRequired != nil {
		upd = upd.SetPurchaseOrderApprovalRequired(*input.PurchaseOrderApprovalRequired)
	}
	if input.AutoAdjustOnTransfer != nil {
		upd = upd.SetAutoAdjustOnTransfer(*input.AutoAdjustOnTransfer)
	}
	if input.RecipeItemsNonDepletingDefault != nil {
		upd = upd.SetRecipeItemsNonDepletingDefault(*input.RecipeItemsNonDepletingDefault)
	}
	if input.RecordTheoreticalUsage != nil {
		upd = upd.SetRecordTheoreticalUsage(*input.RecordTheoreticalUsage)
	}
	if input.AutoHideOnStockOut != nil {
		upd = upd.SetAutoHideOnStockOut(*input.AutoHideOnStockOut)
	}
	if input.CostingMethod != nil {
		upd = upd.SetCostingMethod(entconfig.CostingMethod(*input.CostingMethod))
	}
	if input.EnableRoomPricing != nil {
		upd = upd.SetEnableRoomPricing(*input.EnableRoomPricing)
	}
	if input.EnableFacilityBooking != nil {
		upd = upd.SetEnableFacilityBooking(*input.EnableFacilityBooking)
	}
	if input.EnableConferencePackages != nil {
		upd = upd.SetEnableConferencePackages(*input.EnableConferencePackages)
	}
	if input.PerOutletPricingEnabled != nil {
		upd = upd.SetPerOutletPricingEnabled(*input.PerOutletPricingEnabled)
	}
	if input.BatchPeriodPricingEnabled != nil {
		upd = upd.SetBatchPeriodPricingEnabled(*input.BatchPeriodPricingEnabled)
	}
	if input.StockAgingThresholdDays != nil {
		upd = upd.SetStockAgingThresholdDays(*input.StockAgingThresholdDays)
	}
	if input.DefaultTargetMarginPercent != nil {
		upd = upd.SetDefaultTargetMarginPercent(*input.DefaultTargetMarginPercent)
	}
	if input.PricesInclusiveOfTax != nil {
		upd = upd.SetPricesInclusiveOfTax(*input.PricesInclusiveOfTax)
	}
	if input.DefaultTaxCode != nil {
		upd = upd.SetDefaultTaxCode(*input.DefaultTaxCode)
	}
	if input.LabelPrintDefaults != nil {
		upd = upd.SetLabelPrintDefaults(*input.LabelPrintDefaults)
	}
	// auto_break_bulk is a plain switch on the wire and lives in the settings bag: stored only
	// when it differs from the platform default, so a tenant that never chose follows the default.
	if input.AutoBreakBulk != nil {
		if input.Settings == nil {
			input.Settings = map[string]any{}
		}
		input.Settings[breakbulk.SettingKey] = breakbulk.SettingPatch(*input.AutoBreakBulk)
	}
	if input.Settings != nil {
		if perr := tenantconfig.ValidateSettings(input.Settings); perr != nil {
			writeError(w, http.StatusBadRequest, "invalid_settings", perr.Error())
			return
		}
		merged := make(map[string]any, len(cfg.Settings)+len(input.Settings))
		for k, v := range cfg.Settings {
			merged[k] = v
		}
		for k, v := range input.Settings {
			if v == nil {
				delete(merged, k)
				continue
			}
			merged[k] = v
		}
		upd = upd.SetSettings(merged)
	}

	updated, err := upd.Save(r.Context())
	if err != nil {
		h.log.Error("update inventory settings", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to save settings")
		return
	}
	tenantconfig.Invalidate(tenantID)
	resp := h.withTaxContext(r, tenantID, toInventorySettingsResponse(updated))
	if taxDefaultChanged && h.itemsSvc != nil {
		var actor uuid.UUID
		if claims, ok := authclient.ClaimsFromContext(r.Context()); ok {
			actor, _ = uuid.Parse(claims.Subject)
		}
		job, plan, jerr := h.itemsSvc.QueueTenantTaxCodes(r.Context(), h.jobs, tenantID, items.TaxJobOverride, actor)
		switch {
		case jerr != nil:
			// The setting is saved and new items use it; the daily reconcile does not
			// override, so report the failure for the user to retry.
			h.log.Warn("apply default tax code to items", zap.String("tenant", tenantID.String()), zap.Error(jerr))
			writeError(w, http.StatusBadGateway, "tax_code_job_failed", "the default was saved but could not be applied to existing items: "+jerr.Error())
			return
		case plan != nil:
			info := &taxCodeJobInfo{Code: plan.FillCode, Items: plan.Total}
			if job != nil {
				info.JobID = job.ID.String()
			}
			resp.TaxCodeJob = info
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

type updateInventoryModulesInput struct {
	LotsModuleEnabled         *bool `json:"lots_module_enabled"`
	RecipesModuleEnabled      *bool `json:"recipes_module_enabled"`
	PurchaseOrdersEnabled     *bool `json:"purchase_orders_enabled"`
	SupplierManagementEnabled *bool `json:"supplier_management_enabled"`
}

// PatchModules handles PATCH /{tenant}/inventory/settings/modules
func (h *InventorySettingsHandler) PatchModules(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_tenant", "invalid tenant ID")
		return
	}

	var input updateInventoryModulesInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", "invalid request body")
		return
	}

	cfg, err := h.getOrCreate(r, tenantID)
	if err != nil {
		h.log.Error("get inventory settings for module patch", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to load settings")
		return
	}

	upd := cfg.Update()
	if input.LotsModuleEnabled != nil {
		upd = upd.SetLotsModuleEnabled(*input.LotsModuleEnabled)
	}
	if input.RecipesModuleEnabled != nil {
		upd = upd.SetRecipesModuleEnabled(*input.RecipesModuleEnabled)
	}
	if input.PurchaseOrdersEnabled != nil {
		upd = upd.SetPurchaseOrdersEnabled(*input.PurchaseOrdersEnabled)
	}
	if input.SupplierManagementEnabled != nil {
		upd = upd.SetSupplierManagementEnabled(*input.SupplierManagementEnabled)
	}

	updated, err := upd.Save(r.Context())
	if err != nil {
		h.log.Error("patch inventory modules", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to save module settings")
		return
	}
	tenantconfig.Invalidate(tenantID)
	writeJSON(w, http.StatusOK, toInventorySettingsResponse(updated))
}

// taxCodeDTO is the inventory-ui-facing shape for a treasury tax code (rates are sourced
// from treasury-api; inventory never stores them).
type taxCodeDTO struct {
	Code      string  `json:"code"`
	Name      string  `json:"name"`
	Rate      float64 `json:"rate"`
	TaxType   string  `json:"tax_type"`
	IsDefault bool    `json:"is_default"`
	// KraCode is the OSCU band letter the code reaches KRA as (A exempt, B 16%, C zero,
	// D non-VAT, E 8%); empty when treasury has none on it.
	KraCode string `json:"kra_code,omitempty"`
}

// ListTaxes handles GET /{tenant}/inventory/taxes — the tenant's active tax codes, sourced
// and cached from treasury-api (the platform source of truth). Powers the tax-code picker in
// inventory-ui. Returns an empty list (never an error) when treasury is unavailable so the UI
// degrades gracefully to manual entry.
func (h *InventorySettingsHandler) ListTaxes(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_tenant", "invalid tenant ID")
		return
	}

	out := []taxCodeDTO{}
	if h.treasury != nil {
		codes, tErr := h.treasury.GetTaxCodes(r.Context(), tenantID)
		if tErr != nil {
			h.log.Warn("list taxes: treasury unavailable", zap.Error(tErr))
		}
		for _, t := range codes {
			if !t.IsActive {
				continue
			}
			out = append(out, taxCodeDTO{
				Code:      t.Code,
				Name:      t.Name,
				Rate:      float64(t.Rate),
				TaxType:   t.TaxType,
				IsDefault: t.IsDefault,
				KraCode:   strings.ToUpper(strings.TrimSpace(t.KraCode)),
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tax_codes": out, "total": len(out)})
}

// ListAssetClasses handles GET /{tenant}/inventory/asset-classes: the capital allowance classes in
// force, read from treasury-api. available is false when treasury cannot be read, so the form can
// say so and keep the class an asset has.
func (h *InventorySettingsHandler) ListAssetClasses(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_tenant", "invalid tenant ID")
		return
	}
	classes := []treasury.AssetClass{}
	if h.treasury != nil {
		got, err := h.treasury.GetAssetClasses(r.Context(), tenantID)
		if err != nil {
			h.log.Warn("list asset classes: treasury unavailable", zap.Error(err))
		}
		classes = append(classes, got...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"classes": classes, "available": len(classes) > 0})
}

// RegisterRoutes registers typed inventory settings routes under the tenant group.
// GET stays open to any authenticated tenant user; mutations require settings-change
// permission (platform owners bypass via the RBAC middleware).
func (h *InventorySettingsHandler) RegisterRoutes(r chi.Router) {
	perm := func(code string) func(http.Handler) http.Handler {
		if h.rbacSvc == nil {
			return func(next http.Handler) http.Handler { return next }
		}
		return invmiddleware.RequirePermission(h.rbacSvc, h.log, code)
	}

	r.Get("/inventory/settings", h.GetSettings)
	r.With(perm(rbac.PermSettingsChange)).Put("/inventory/settings", h.PutSettings)
	r.With(perm(rbac.PermSettingsChange)).Patch("/inventory/settings/modules", h.PatchModules)
	// Tax codes for the settings + item tax-code pickers (read-only mirror of treasury-api).
	r.Get("/inventory/taxes", h.ListTaxes)
	r.Get("/inventory/asset-classes", h.ListAssetClasses)
	// Bank list + account verification (proxied to treasury S2S Paystack) so supplier bank
	// details are verified before saving — one source of truth across services.
	r.Get("/inventory/banks/{country}", h.ListBanks)
	r.Get("/inventory/banks/resolve", h.ResolveBankAccount)
	// KRA eTIMS code lists (proxied from treasury S2S, cached ~1h) — drive the item form's
	// classification / packaging / quantity-unit dropdowns. ?type=&q=&limit=
	r.Get("/inventory/etims/code-lists", h.ListEtimsCodeLists)
}

// ListEtimsCodeLists proxies treasury's cached KRA eTIMS code lists for form dropdowns.
func (h *InventorySettingsHandler) ListEtimsCodeLists(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	if h.treasury == nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"codes":[],"total":0}`))
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	raw, err := h.treasury.GetEtimsCodeLists(r.Context(), tenantID, r.URL.Query().Get("type"), r.URL.Query().Get("q"), limit)
	if err != nil {
		writeError(w, http.StatusBadGateway, "CODE_LISTS_FAILED", "failed to load KRA code lists")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

// ListBanks proxies the Paystack bank list for a country via treasury S2S.
func (h *InventorySettingsHandler) ListBanks(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	if h.treasury == nil {
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "bank verification not configured")
		return
	}
	raw, err := h.treasury.ListBanks(r.Context(), tenantID, chi.URLParam(r, "country"))
	if err != nil {
		writeError(w, http.StatusBadGateway, "BANKS_FAILED", "failed to load banks")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

// ResolveBankAccount proxies Paystack account name-enquiry via treasury S2S.
func (h *InventorySettingsHandler) ResolveBankAccount(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	if h.treasury == nil {
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "bank verification not configured")
		return
	}
	raw, err := h.treasury.ResolveAccount(r.Context(), tenantID, r.URL.Query().Get("account_number"), r.URL.Query().Get("bank_code"))
	if err != nil {
		writeError(w, http.StatusBadGateway, "RESOLVE_FAILED", "failed to verify account")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}
