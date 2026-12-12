package handlers

import (
	"encoding/csv"
	"fmt"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	entwarehouse "github.com/bengobox/inventory-service/internal/ent/warehouse"
	"github.com/bengobox/inventory-service/internal/modules/items"
	"github.com/bengobox/inventory-service/internal/modules/modifiers"
	"github.com/bengobox/inventory-service/internal/modules/recipes"
	"github.com/bengobox/inventory-service/internal/modules/stock"
	"github.com/bengobox/inventory-service/internal/modules/units"
	"github.com/google/uuid"
	excelize "github.com/xuri/excelize/v2"
	"go.uber.org/zap"
)

// BulkImportResult summarises per-entity import counts returned by /bulk-import.
type BulkImportResult struct {
	Items     importResult `json:"items"`
	Recipes   importResult `json:"recipes"`
	Modifiers importResult `json:"modifiers"`
	Stock     importResult `json:"stock"`
}

// BulkImport handles POST /inventory/bulk-import.
// Accepts .csv (items only, all columns) or .xlsx/.xlsm (5-sheet: Items,
// RecipeIngredients, ModifierGroups, ModifierOptions, InitialStock).
//
//	@Summary      Bulk import inventory items, recipes, modifiers and opening stock
//	@Tags         inventory
//	@Accept       multipart/form-data
//	@Produce      json
//	@Param        file  formData  file  true  "CSV or XLSX file"
//	@Success      200   {object}  BulkImportResult
//	@Router       /{tenant}/inventory/bulk-import [post]
func (h *InventoryHandler) BulkImport(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}

	if err := r.ParseMultipartForm(20 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_FORM", "Expected multipart/form-data with a 'file' field")
		return
	}
	file, fh, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "MISSING_FILE", "File field 'file' is required")
		return
	}
	defer file.Close()

	// Optional warehouse_name form field — used as fallback for InitialStock rows
	// that have no warehouse_name cell, and to set outlet context for stock creation.
	defaultWarehouse := strings.TrimSpace(r.FormValue("warehouse_name"))

	ext := strings.ToLower(filepath.Ext(fh.Filename))
	switch ext {
	case ".csv":
		result := h.bulkImportCSV(r, tenantID, file)
		writeJSON(w, http.StatusOK, BulkImportResult{Items: result})
	case ".xlsx", ".xlsm":
		result := h.bulkImportXLSX(r, tenantID, file, defaultWarehouse)
		writeJSON(w, http.StatusOK, result)
	default:
		writeError(w, http.StatusBadRequest, "UNSUPPORTED_FORMAT",
			"Unsupported file format. Use .csv or .xlsx. Convert .xls files to .xlsx first.")
	}
}

// bulkImportCSV extends the simple CSV import with all item fields.
func (h *InventoryHandler) bulkImportCSV(r *http.Request, tenantID uuid.UUID, file multipart.File) importResult {
	reader := csv.NewReader(file)
	header, err := reader.Read()
	if err != nil {
		return importResult{Failed: 1, Errors: []string{"cannot read CSV header: " + err.Error()}}
	}

	colIdx := make(map[string]int, len(header))
	for i, c := range header {
		colIdx[strings.ToLower(strings.TrimSpace(strings.TrimPrefix(c, "\ufeff")))] = i
	}
	// A WooCommerce product export is converted onto the import's own columns.
	var wooIdx map[string]int
	if isWooCommerceHeader(colIdx) {
		wooIdx = colIdx
		colIdx = make(map[string]int, len(wooCanonicalHeader))
		for i, c := range wooCanonicalHeader {
			colIdx[c] = i
		}
	}
	col := func(row []string, name string) string {
		i, ok := colIdx[name]
		if !ok || i >= len(row) {
			return ""
		}
		return strings.TrimSpace(row[i])
	}

	// Pre-load categories + units + brands for name-based resolution.
	catMap := h.loadCategoryMap(r, tenantID)
	unitMap := h.loadUnitMap(r, tenantID)
	brandMap := h.loadBrandMap(r, tenantID)

	existingItems, _, _ := h.itemsSvc.ListItems(r.Context(), tenantID, "", "all", 10000, 0, nil, nil, "", nil, nil, "")
	skuToID := make(map[string]uuid.UUID, len(existingItems))
	for _, it := range existingItems {
		skuToID[it.SKU] = it.ID
	}
	skuToImage := imagesBySKU(existingItems)
	skuToMeta := metadataBySKU(existingItems)
	variantParents := map[uuid.UUID]bool{}
	skuGuard := h.newImportSKUGuard(r, tenantID)

	rows, _ := reader.ReadAll()
	var res importResult
	if wooIdx != nil {
		res.Source = "woocommerce"
		converted := make([][]string, 0, len(rows))
		for _, row := range rows {
			if out, ok := wooRow(wooIdx, row); ok {
				converted = append(converted, out)
			} else {
				res.Skipped++
			}
		}
		rows = converted
	}
	for _, row := range rows {
		sku := col(row, "sku")
		name := col(row, "name")
		if sku == "" || name == "" {
			res.Failed++
			res.Errors = append(res.Errors, fmt.Sprintf("row sku=%s: name and sku are required", sku))
			continue
		}
		// Auto-create brand if referenced by name but missing (mirrors XLSX path).
		if brandName := col(row, "brand"); brandName != "" {
			h.ensureBrand(r, tenantID, brandName, brandMap)
		}
		dto := buildItemDTOFromRow(col, row, catMap, unitMap, brandMap)
		if urls := col(row, "woo_image_urls"); urls != "" {
			if dto.Metadata == nil {
				dto.Metadata = map[string]any{}
			}
			dto.Metadata[metaWooImageURLs] = strings.Split(urls, ",")
		}
		parentID, linkErr := linkImportVariant(col, row, &dto, skuToID)
		if linkErr != nil {
			res.Failed++
			res.Errors = append(res.Errors, "sku="+sku+": "+linkErr.Error())
			continue
		}
		if parentID != nil {
			variantParents[*parentID] = true
		}
		if existingID, ok := skuToID[sku]; ok {
			keepImageOnImport(&dto, skuToImage[sku])
			keepMetadataOnImport(&dto, skuToMeta[sku])
			if _, uErr := h.itemsSvc.UpdateItem(skuGuard.ctx(), tenantID, existingID, dto); uErr != nil {
				res.Failed++
				res.Errors = append(res.Errors, "sku="+sku+": "+uErr.Error())
			} else {
				res.Updated++
				if dto.SuggestedPrice != nil {
					_ = h.itemsSvc.EnsureDefaultPrice(r.Context(), tenantID, existingID, *dto.SuggestedPrice)
				}
			}
		} else {
			dto.OperatingOutletID = operatingOutletID(r)
			if limitErr := skuGuard.beforeCreate(dto); limitErr != nil {
				res.Failed++
				res.Errors = append(res.Errors, "sku="+sku+": "+limitErr.Error())
			} else if created, cErr := h.itemsSvc.CreateItem(r.Context(), tenantID, dto); cErr != nil {
				skuGuard.release(dto)
				res.Failed++
				res.Errors = append(res.Errors, "sku="+sku+": "+cErr.Error())
			} else {
				skuToID[sku] = created.ID
				res.Created++
				if dto.SuggestedPrice != nil {
					_ = h.itemsSvc.EnsureDefaultPrice(r.Context(), tenantID, created.ID, *dto.SuggestedPrice)
				}
			}
		}
	}
	h.refreshImportedVariantAxes(r, tenantID, variantParents, &res)
	return res
}

// bulkImportXLSX orchestrates the 5-sheet XLSX import.
// defaultWarehouse is used as a fallback warehouse_name for InitialStock rows that have no warehouse cell.
func (h *InventoryHandler) bulkImportXLSX(r *http.Request, tenantID uuid.UUID, file multipart.File, defaultWarehouse string) BulkImportResult {
	xl, err := excelize.OpenReader(file)
	if err != nil {
		return BulkImportResult{Items: importResult{Failed: 1, Errors: []string{"cannot open XLSX: " + err.Error()}}}
	}
	defer xl.Close()

	catMap := h.loadCategoryMap(r, tenantID)
	unitMap := h.loadUnitMap(r, tenantID)
	brandMap := h.loadBrandMap(r, tenantID)

	// Auto-created categories inherit the importing warehouse's outlet use_case
	// so they only surface in that vertical's pickers on mixed-use tenants.
	importUseCase := h.resolveImportUseCase(r, tenantID, defaultWarehouse)

	existingItems, _, _ := h.itemsSvc.ListItems(r.Context(), tenantID, "", "all", 10000, 0, nil, nil, "", nil, nil, "")
	skuToID := make(map[string]uuid.UUID, len(existingItems))
	for _, it := range existingItems {
		skuToID[it.SKU] = it.ID
	}

	var result BulkImportResult

	// ── Sheet 1: Items ────────────────────────────────────────────────────────
	if rows, sheetErr := xl.GetRows("Items"); sheetErr == nil && len(rows) > 1 {
		result.Items = h.parseXLSXItems(r, tenantID, rows, catMap, unitMap, brandMap, skuToID, imagesBySKU(existingItems), metadataBySKU(existingItems), importUseCase)
	}

	// ── Sheet 2: RecipeIngredients ────────────────────────────────────────────
	if rows, sheetErr := xl.GetRows("RecipeIngredients"); sheetErr == nil && len(rows) > 1 {
		result.Recipes = h.parseXLSXRecipeIngredients(r, tenantID, rows, skuToID)
	}

	// ── Sheets 3+4: ModifierGroups / ModifierOptions ──────────────────────────
	if h.modifiersSvc == nil {
		h.log.Warn("bulk import: modifiersSvc is nil — ModifierGroups and ModifierOptions sheets skipped")
	} else {
		groupRows, _ := xl.GetRows("ModifierGroups")
		optRows, _ := xl.GetRows("ModifierOptions")
		result.Modifiers = h.parseXLSXModifiers(r, tenantID, groupRows, optRows, skuToID)
	}

	// ── Sheet 5: InitialStock ─────────────────────────────────────────────────
	if rows, sheetErr := xl.GetRows("InitialStock"); sheetErr == nil && len(rows) > 1 {
		whMap := h.loadWarehouseMap(r, tenantID)
		result.Stock = h.parseXLSXInitialStock(r, tenantID, rows, defaultWarehouse, whMap)
	}

	h.log.Info("bulk import complete",
		zap.String("tenant_id", tenantID.String()),
		zap.Int("items_created", result.Items.Created),
		zap.Int("items_updated", result.Items.Updated),
		zap.Int("items_failed", result.Items.Failed),
		zap.Int("recipes_created", result.Recipes.Created),
		zap.Int("recipes_failed", result.Recipes.Failed),
		zap.Int("modifiers_created", result.Modifiers.Created),
		zap.Int("modifiers_failed", result.Modifiers.Failed),
		zap.Int("stock_created", result.Stock.Created),
		zap.Strings("item_errors", result.Items.Errors),
		zap.Strings("recipe_errors", result.Recipes.Errors),
		zap.Strings("modifier_errors", result.Modifiers.Errors),
	)

	return result
}

// ─── shared lookup helpers ────────────────────────────────────────────────────

// loadCategoryMap returns a lower-cased-name → ID map for the tenant's item categories.
// Unknown names will be auto-created when first encountered via ensureCategory.
func (h *InventoryHandler) loadCategoryMap(r *http.Request, tenantID uuid.UUID) map[string]uuid.UUID {
	cats, _ := h.itemsSvc.ListCategories(r.Context(), tenantID)
	m := make(map[string]uuid.UUID, len(cats))
	for _, c := range cats {
		m[strings.ToLower(strings.TrimSpace(c.Name))] = c.ID
	}
	return m
}

// loadUnitMap returns a lower-cased-name → ID map for the tenant's units.
func (h *InventoryHandler) loadUnitMap(r *http.Request, tenantID uuid.UUID) map[string]uuid.UUID {
	us, _ := h.unitSvc.ListUnits(r.Context(), tenantID)
	m := make(map[string]uuid.UUID, len(us))
	for _, u := range us {
		m[strings.ToLower(strings.TrimSpace(u.Name))] = u.ID
		if u.Abbreviation != "" {
			m[strings.ToLower(strings.TrimSpace(u.Abbreviation))] = u.ID
		}
	}
	return m
}

// loadBrandMap returns a lower-cased-name → ID map for the tenant's item brands.
// Unknown names will be auto-created when first encountered via ensureBrand.
func (h *InventoryHandler) loadBrandMap(r *http.Request, tenantID uuid.UUID) map[string]uuid.UUID {
	brands, _ := h.itemsSvc.ListBrands(r.Context(), tenantID)
	m := make(map[string]uuid.UUID, len(brands))
	for _, b := range brands {
		m[strings.ToLower(strings.TrimSpace(b.Name))] = b.ID
	}
	return m
}

// ensureBrand returns an existing brand ID or creates a new tenant-scoped one
// via get-or-create by (tenant_id, name). The ItemBrand schema requires a code,
// so the name is slugified the same way the Brands CRUD does on create.
func (h *InventoryHandler) ensureBrand(r *http.Request, tenantID uuid.UUID, name string, m map[string]uuid.UUID) *uuid.UUID {
	if name == "" {
		return nil
	}
	key := strings.ToLower(strings.TrimSpace(name))
	if id, ok := m[key]; ok {
		return &id
	}
	b, err := h.itemsSvc.CreateBrand(r.Context(), tenantID, items.BrandDTO{
		Name:     name,
		Code:     slugify(name),
		IsActive: true,
	})
	if err != nil {
		h.log.Error("bulk import: failed to create brand",
			zap.String("name", name),
			zap.String("tenant_id", tenantID.String()),
			zap.Error(err))
		return nil
	}
	m[key] = b.ID
	return &b.ID
}

// ensureCategory returns an existing category ID (matched case-insensitively via the
// pre-loaded tenant+platform map) or creates a new TENANT-SCOPED one, stamped with the
// importing outlet's use_case so it never pollutes other verticals' pickers.
//
// Categories are tenant business data — never created is_global here. (A past version
// marked bulk-imported categories is_global=true "to avoid per-tenant duplication",
// which leaked every tenant's category tree into every other tenant's dropdowns.
// Only platform seeds under the nil tenant are legitimately global.)
func (h *InventoryHandler) ensureCategory(r *http.Request, tenantID uuid.UUID, name, useCase string, m map[string]uuid.UUID) *uuid.UUID {
	if name == "" {
		return nil
	}
	key := strings.ToLower(strings.TrimSpace(name))
	if id, ok := m[key]; ok {
		return &id
	}
	dto := items.CategoryDTO{
		Name:     name,
		IsActive: true,
		Icon:     items.InferDefaultCategoryIcon(name, useCase),
	}
	if useCase != "" {
		dto.UseCases = []string{useCase}
	}
	c, err := h.itemsSvc.CreateCategory(r.Context(), tenantID, dto)
	if err != nil {
		h.log.Error("bulk import: failed to create category",
			zap.String("name", name),
			zap.String("tenant_id", tenantID.String()),
			zap.Error(err))
		return nil
	}
	m[key] = c.ID
	return &c.ID
}

// resolveImportUseCase maps the import's target warehouse (code or name, as passed in
// the warehouse_name form field) to that warehouse's outlet use_case so auto-created
// categories can be tagged. Empty ref or no match → "" (untagged = universal within
// the tenant, which is safe now that created categories are tenant-scoped).
func (h *InventoryHandler) resolveImportUseCase(r *http.Request, tenantID uuid.UUID, warehouseRef string) string {
	ref := strings.ToLower(strings.TrimSpace(warehouseRef))
	if ref == "" {
		return ""
	}
	whs, err := h.orm.Warehouse.Query().Where(entwarehouse.TenantID(tenantID)).All(r.Context())
	if err != nil {
		return ""
	}
	for _, wh := range whs {
		if strings.ToLower(strings.TrimSpace(wh.Code)) == ref || strings.ToLower(strings.TrimSpace(wh.Name)) == ref {
			return wh.UseCase
		}
	}
	return ""
}

// inferUnitType guesses a category for an ad-hoc imported unit so a newly created unit is
// never left without a type (which previously surfaced as a "-" type in the UI pickers).
func inferUnitType(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "g", "gram", "grams", "kg", "kilogram", "mg":
		return "weight"
	case "ml", "l", "litre", "liter", "cl", "cup", "shot", "tot", "gls", "glass", "btl", "bottle":
		return "volume"
	case "day", "hour", "hr", "min", "minute", "week", "month":
		return "other"
	default:
		return "count"
	}
}

// ensureUnit returns an existing unit ID or creates a new global one.
// Units have no tenant_id (already globally shared); this creates if missing.
func (h *InventoryHandler) ensureUnit(r *http.Request, tenantID uuid.UUID, name string, m map[string]uuid.UUID) *uuid.UUID {
	name = strings.TrimSpace(name)
	// Never create a placeholder/blank unit (e.g. "-") — these are the source of "-" units.
	if name == "" || name == "-" || name == "—" || strings.EqualFold(name, "n/a") {
		return nil
	}
	key := strings.ToLower(name)
	if id, ok := m[key]; ok {
		return &id
	}
	u, err := h.unitSvc.CreateUnit(r.Context(), tenantID, units.UnitDTO{Name: strings.ToUpper(name), Abbreviation: name, Type: inferUnitType(name), IsActive: true})
	if err != nil {
		h.log.Error("bulk import: failed to create unit",
			zap.String("name", name),
			zap.Error(err))
		return nil
	}
	m[key] = u.ID
	return &u.ID
}

// sanitizeImportedDescription drops internal costing/sourcing notes that costing
// spreadsheets place in the description column (e.g. "Resale", "Not in manual",
// "~1000/kg", "Bottle ÷ tots", "Space/time"). These are operational notes, not
// customer-facing descriptions, so storing them surfaces meaningless text in the
// storefront/POS. Returns the cleaned description, or "" when the cell is a note.
func sanitizeImportedDescription(s string) string {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "" {
		return ""
	}
	switch t {
	case "resale", "costed", "test", "n/a", "na", "none", "tbd", "-", "—",
		"own product", "space/time", "free with mains", "composite platter", "veg salad":
		return ""
	}
	for _, sub := range []string{
		"not in manual", "auto-added", "manual entry", "size variant", "variant of",
		"cooking loss", "÷", "/kg", "/l", " per kg", "own-brand", "proxy", "spirit +",
	} {
		if strings.Contains(t, sub) {
			return ""
		}
	}
	// Price/sourcing notes such as "~1000/kg", "~600/L", "~15 each", "Tinned ~400/kg".
	if strings.Contains(t, "~") {
		return ""
	}
	return strings.TrimSpace(s)
}

// imagesBySKU maps each existing item's SKU to its current image link, so a re-import can keep it.
func imagesBySKU(existing []items.ItemDTO) map[string]string {
	out := make(map[string]string, len(existing))
	for _, it := range existing {
		if it.ImageURL != "" {
			out[it.SKU] = it.ImageURL
		}
	}
	return out
}

// keepImageOnImport stops an import row from erasing an item's picture. UpdateItem replaces the
// whole item, and import rows carry no image, so without this every re-import of a sheet would
// clear images uploaded since. UpdateItem stores the link back as the same key.
func keepImageOnImport(dto *items.ItemDTO, current string) {
	if dto.ImageURL == "" {
		dto.ImageURL = current
	}
}

// buildItemDTOFromRow constructs an ItemDTO from a generic column accessor.
func buildItemDTOFromRow(
	col func(row []string, name string) string,
	row []string,
	catMap map[string]uuid.UUID,
	unitMap map[string]uuid.UUID,
	brandMap map[string]uuid.UUID,
) items.ItemDTO {
	sku := col(row, "sku")
	name := col(row, "name")
	tp := strings.ToUpper(col(row, "type"))
	if tp == "" {
		tp = "GOODS"
	}

	dto := items.ItemDTO{
		SKU:                     sku,
		Name:                    name,
		Type:                    tp,
		Description:             sanitizeImportedDescription(col(row, "description")),
		IsActive:                parseBool(col(row, "is_active"), true),
		Barcode:                 col(row, "barcode"),
		BarcodeType:             col(row, "barcode_type"),
		IsPerishable:            parseBool(col(row, "is_perishable"), false),
		TrackLots:               parseBool(col(row, "track_lots"), false),
		TrackSerialNumbers:      parseBool(col(row, "track_serial_numbers"), false),
		RequiresAgeVerification: parseBool(col(row, "requires_age_verification"), false),
		ReorderLevel:            parseInt(col(row, "reorder_level"), 0),
		ReorderQuantity:         parseInt(col(row, "reorder_quantity"), 0),
		InitialQuantity:         parseFloatOr(col(row, "initial_quantity"), 0),
		AddToAllOutlets:         false, // bulk import targets only the user-selected warehouse
	}

	if tagsStr := col(row, "tags"); tagsStr != "" {
		for _, t := range strings.Split(tagsStr, ",") {
			if trimmed := strings.TrimSpace(t); trimmed != "" {
				dto.Tags = append(dto.Tags, trimmed)
			}
		}
	}

	if cp := parseFloat(col(row, "cost_price")); cp != nil {
		dto.CostPrice = cp
	}
	if sp := parseFloat(col(row, "selling_price")); sp != nil {
		dto.SuggestedPrice = sp
	}
	// Retail/Wholesale tier pricing: these guardrail fields are already wired end-to-end
	// (CreateItem → applyGuardrailTierPrices → EnsureGuardrailTierPrices materializes
	// Retail=max_selling_price / Wholesale=min_selling_price as real ItemPricing rows,
	// auto-creating either tier if it doesn't exist yet) — bulk import just needed to
	// populate them from the sheet, which it never did before.
	if v := parseFloat(col(row, "min_selling_price")); v != nil {
		dto.MinSellingPrice = v
	}
	if v := parseFloat(col(row, "max_selling_price")); v != nil {
		dto.MaxSellingPrice = v
	}

	// Category / Unit resolution by name
	if catName := col(row, "category_name"); catName != "" {
		if id, ok := catMap[strings.ToLower(strings.TrimSpace(catName))]; ok {
			dto.CategoryID = &id
		}
	}
	if unitName := col(row, "unit_name"); unitName != "" {
		if id, ok := unitMap[strings.ToLower(strings.TrimSpace(unitName))]; ok {
			dto.UnitID = &id
		}
	}

	// Brand resolution by name (auto-created upstream via ensureBrand).
	if brandName := col(row, "brand"); brandName != "" {
		if id, ok := brandMap[strings.ToLower(strings.TrimSpace(brandName))]; ok {
			dto.BrandID = &id
		}
	}
	// Manufacturer / Model — plain string fields (no entity). Trim/skip empties.
	if v := strings.TrimSpace(col(row, "manufacturer")); v != "" {
		dto.Manufacturer = v
	}
	if v := strings.TrimSpace(col(row, "model")); v != "" {
		dto.Model = v
	}

	// ── Extended fields (full Item alignment) ──────────────────────────────────
	if v := col(row, "use_case"); v != "" {
		dto.UseCase = strings.ToUpper(strings.TrimSpace(v))
	}
	dto.TaxCodeID = strings.TrimSpace(col(row, "tax_code_id"))
	dto.TaxInclusive = parseBool(col(row, "tax_inclusive"), false)
	dto.PurchaseUnit = strings.TrimSpace(col(row, "purchase_unit"))
	dto.ExtraBedAllowed = parseBool(col(row, "extra_bed_allowed"), false)
	if v := parseFloat(col(row, "purchase_price")); v != nil {
		dto.PurchasePrice = v
	}
	if v := parseFloat(col(row, "purchase_pack_size")); v != nil {
		dto.PurchasePackSize = v
	}
	if v := parseFloat(col(row, "yield_pct")); v != nil {
		dto.YieldPct = v
	}
	if v := parseFloat(col(row, "weight_kg")); v != nil {
		dto.WeightKg = v
	}
	if v := parseFloat(col(row, "single_supplement")); v != nil {
		dto.SingleSupplement = v
	}
	if v := parseIntPtr(col(row, "max_adults")); v != nil {
		dto.MaxAdults = v
	}
	if v := parseIntPtr(col(row, "max_children")); v != nil {
		dto.MaxChildren = v
	}
	if v := parseIntPtr(col(row, "total_capacity")); v != nil {
		dto.TotalCapacity = v
	}
	if v := strPtrOrNil(col(row, "meal_plan")); v != nil {
		dto.MealPlan = v
	}
	if v := strPtrOrNil(col(row, "occupancy_basis")); v != nil {
		dto.OccupancyBasis = v
	}
	if v := strPtrOrNil(col(row, "event_venue")); v != nil {
		dto.EventVenue = v
	}
	if v := parseTimePtr(col(row, "event_start_at")); v != nil {
		dto.EventStartAt = v
	}
	if v := parseTimePtr(col(row, "event_end_at")); v != nil {
		dto.EventEndAt = v
	}
	if dims := parseDimensions(col(row, "dimensions_cm")); dims != nil {
		dto.DimensionsCm = dims
	}
	// Variant child rows: "size=M;colour=Red". The parent link (variant_of_sku) needs the
	// SKU-to-id map, so linkImportVariant resolves it after this builder.
	if attrs := parseVariantAttributes(col(row, "variant_attributes")); len(attrs) > 0 {
		dto.Metadata = map[string]any{items.MetaVariantAttributes: attrs}
	}

	return dto
}

// parseVariantAttributes reads "size=M;colour=Red" into {"size":"M","colour":"Red"}. Axis names
// are lower-cased; pairs without "=" or with a blank side are skipped.
func parseVariantAttributes(s string) map[string]any {
	out := map[string]any{}
	for _, pair := range strings.Split(s, ";") {
		k, v, ok := strings.Cut(pair, "=")
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			continue
		}
		out[k] = v
	}
	return out
}

// linkImportVariant sets metadata.variant_of from the row's variant_of_sku, resolved against the
// SKUs already in the tenant or created earlier in the same sheet (so a parent row must come
// before its variants). It returns the parent id, or nil when the row is not a variant.
func linkImportVariant(col func(row []string, name string) string, row []string, dto *items.ItemDTO, skuToID map[string]uuid.UUID) (*uuid.UUID, error) {
	parentSKU := strings.TrimSpace(col(row, "variant_of_sku"))
	_, hasAttrs := dto.Metadata[items.MetaVariantAttributes]
	if parentSKU == "" && !hasAttrs {
		return nil, nil
	}
	if parentSKU == "" || !hasAttrs {
		return nil, fmt.Errorf("variant rows need both variant_of_sku and variant_attributes")
	}
	if strings.EqualFold(parentSKU, dto.SKU) {
		return nil, fmt.Errorf("an item cannot be a variant of itself")
	}
	parentID, ok := skuToID[parentSKU]
	if !ok {
		return nil, fmt.Errorf("variant_of_sku %q not found (list the parent row above its variants)", parentSKU)
	}
	dto.Metadata[items.MetaVariantOf] = parentID.String()
	return &parentID, nil
}

// metadataBySKU maps each existing item's SKU to its metadata, so a re-import keeps it.
func metadataBySKU(existing []items.ItemDTO) map[string]map[string]any {
	out := make(map[string]map[string]any, len(existing))
	for _, it := range existing {
		if len(it.Metadata) > 0 {
			out[it.SKU] = it.Metadata
		}
	}
	return out
}

// keepMetadataOnImport stops an import row from erasing an item's metadata (variant links and
// axes included). UpdateItem replaces the whole metadata map, so the row's keys are merged over
// the stored ones.
func keepMetadataOnImport(dto *items.ItemDTO, current map[string]any) {
	if len(current) == 0 {
		return
	}
	merged := make(map[string]any, len(current)+len(dto.Metadata))
	for k, v := range current {
		merged[k] = v
	}
	for k, v := range dto.Metadata {
		merged[k] = v
	}
	dto.Metadata = merged
}

// refreshImportedVariantAxes rebuilds variant_axes on every parent that gained or changed a
// variant row in this import. Best effort: a failure is reported, the rows stay imported.
func (h *InventoryHandler) refreshImportedVariantAxes(r *http.Request, tenantID uuid.UUID, parents map[uuid.UUID]bool, res *importResult) {
	if len(parents) == 0 {
		return
	}
	ids := make([]uuid.UUID, 0, len(parents))
	for id := range parents {
		ids = append(ids, id)
	}
	if err := h.itemsSvc.RefreshVariantAxes(r.Context(), tenantID, ids); err != nil {
		res.Errors = append(res.Errors, "variant axes: "+err.Error())
	}
}

// ─── row-value parse helpers ──────────────────────────────────────────────────

func parseBool(s string, def bool) bool {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "TRUE", "YES", "1":
		return true
	case "FALSE", "NO", "0":
		return false
	}
	return def
}

func parseInt(s string, def int) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}

func parseFloat(s string) *float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}

// parseFloatOr parses a decimal, falling back to def on empty/invalid input.
func parseFloatOr(s string, def float64) float64 {
	if p := parseFloat(s); p != nil {
		return *p
	}
	return def
}

func parseIntPtr(s string) *int {
	if s = strings.TrimSpace(s); s != "" {
		if v, err := strconv.Atoi(s); err == nil {
			return &v
		}
	}
	return nil
}

func strPtrOrNil(s string) *string {
	if s = strings.TrimSpace(s); s != "" {
		return &s
	}
	return nil
}

func parseTimePtr(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return &t
		}
	}
	return nil
}

// parseDimensions parses a "LxWxH" cm string (e.g. "30x20x10") into {length,width,height}.
func parseDimensions(s string) map[string]float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == 'x' || r == 'X' || r == '*' })
	keys := []string{"length", "width", "height"}
	out := map[string]float64{}
	for i, p := range parts {
		if i >= len(keys) {
			break
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(p), 64); err == nil {
			out[keys[i]] = f
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// xlsxColMap builds a lower-cased header-name → column-index map from the
// first row of an XLSX sheet.
func xlsxColMap(rows [][]string) map[string]int {
	if len(rows) == 0 {
		return nil
	}
	m := make(map[string]int, len(rows[0]))
	for i, h := range rows[0] {
		m[strings.ToLower(strings.TrimSpace(h))] = i
	}
	return m
}

// xlsxCol safely reads a cell value by column name.
func xlsxCol(row []string, m map[string]int, name string) string {
	i, ok := m[name]
	if !ok || i >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[i])
}

// xlsxRowToColFn returns a col() function bound to a specific row and map.
func xlsxRowToColFn(row []string, m map[string]int) func([]string, string) string {
	return func(_ []string, name string) string {
		return xlsxCol(row, m, name)
	}
}

// modifierGroupKey identifies a modifier group across items.
type modifierGroupKey struct {
	itemSKU   string
	groupName string
}

// Compile-time checks that recipe/modifier/stock types are used.
var _ = recipes.RecipeDTO{}
var _ = modifiers.CreateModifierGroupRequest{}
var _ = stock.AdjustStockRequest{}
