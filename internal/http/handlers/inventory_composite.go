package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/modules/items"
	"github.com/bengobox/inventory-service/internal/modules/modifiers"
	"github.com/bengobox/inventory-service/internal/modules/recipes"
	"github.com/bengobox/inventory-service/internal/modules/units"
)

// MenuItemIngredientInput is one ingredient line in the composite request.
type MenuItemIngredientInput struct {
	// Reference — one of these two must be set.
	IngredientName string `json:"ingredient_name"` // matched by name or created
	IngredientSKU  string `json:"ingredient_sku"`  // matched by SKU (takes priority)

	// Quantity and unit for this recipe line.
	Qty  float64 `json:"qty"`
	Unit string  `json:"unit"` // e.g. "g", "ml", "tsp", "clove"

	// Optional waste factor (0-99, default 0).
	WastePercent float64 `json:"waste_percent,omitempty"`
	Notes        string  `json:"notes,omitempty"`

	// Optional purchase/supplier fields — only needed when creating a NEW ingredient.
	PurchasePrice    *float64 `json:"purchase_price,omitempty"`
	PurchaseUnit     string   `json:"purchase_unit,omitempty"`
	PurchasePackSize *float64 `json:"purchase_pack_size,omitempty"`
	YieldPct         *float64 `json:"yield_pct,omitempty"`
	// If EP cost is known directly, set cost_price (bypasses purchase field calculation).
	CostPrice *float64 `json:"cost_price,omitempty"`
}

// MenuItemModifierOptionInput is one option inside a modifier group.
type MenuItemModifierOptionInput struct {
	Name            string  `json:"name"`
	PriceAdjustment float64 `json:"price_adjustment,omitempty"`
	StockSKU        string  `json:"stock_sku,omitempty"` // inventory item SKU for stock deduction
	// How much of stock_sku one choice takes, and in which unit. Empty is one stock unit.
	DeductionQty  float64 `json:"deduction_qty,omitempty"`
	DeductionUnit string  `json:"deduction_unit,omitempty"`
	IsDefault     bool    `json:"is_default,omitempty"`
}

// MenuItemModifierInput defines an optional modifier group for the menu item.
type MenuItemModifierInput struct {
	GroupName string `json:"group_name"`
	// Kind is preparation, accompaniment, choice, extra or removal. Empty lets the name decide.
	Kind          string                        `json:"kind,omitempty"`
	IsRequired    bool                          `json:"is_required,omitempty"`
	MinSelections int                           `json:"min_selections,omitempty"`
	MaxSelections int                           `json:"max_selections,omitempty"`
	Options       []MenuItemModifierOptionInput `json:"options"`
}

// MenuItemCompositeRequest is the single-submission payload.
type MenuItemCompositeRequest struct {
	// ── Item fields ───────────────────────────────────────────────────────────
	SKU          string   `json:"sku"`
	Name         string   `json:"name"`
	CategoryName string   `json:"category_name"`
	Description  string   `json:"description,omitempty"`
	SellingPrice float64  `json:"selling_price"` // user-provided final price
	Tags         []string `json:"tags,omitempty"`
	IsPerishable bool     `json:"is_perishable,omitempty"`
	// Non-billable: never charged at POS even when a selling price exists (free
	// accompaniments like ugali, greens). Pointer so an absent field never clobbers
	// the stored flag on upsert. When true, selling_price 0 is allowed.
	NonBillable *bool  `json:"non_billable,omitempty"`
	ImageURL    string `json:"image_url,omitempty"`
	// Reusable menu component: this RECIPE item may be picked as an ingredient in
	// OTHER recipes (e.g. Black Tea inside an Iced Passion Tea). Pointer so an absent
	// field never clobbers the stored flag on upsert.
	UsableInRecipes *bool `json:"usable_in_recipes,omitempty"`
	// Content per portion — how much one output portion contains (300 + "ml" for a pot
	// of tea). Required for OTHER recipes to reference this item in ml/g lines; also
	// what the deduction/costing paths bridge through.
	UnitContentQty *float64 `json:"unit_content_qty,omitempty"`
	UnitContentUOM string   `json:"unit_content_uom,omitempty"`
	// Tax and KRA eTIMS fields, the same ones the plain item form saves. Saving a recipe used
	// to drop them. Blank codes keep what is stored (a new item gets the automatic tax code);
	// tax_inclusive saves as false when not sent, as it always did.
	TaxCodeID      string `json:"tax_code_id,omitempty"`
	TaxInclusive   *bool  `json:"tax_inclusive,omitempty"`
	EtimsItemClsCd string `json:"etims_item_cls_cd,omitempty"`
	EtimsPkgUnitCd string `json:"etims_pkg_unit_cd,omitempty"`
	EtimsQtyUnitCd string `json:"etims_qty_unit_cd,omitempty"`

	// ── Recipe fields ─────────────────────────────────────────────────────────
	Servings            float64  `json:"servings"`              // output_qty; default 1
	TargetMarginPercent *float64 `json:"target_margin_percent"` // fallback to tenant default
	PrepTimeMinutes     *int     `json:"prep_time_minutes,omitempty"`

	// ── Ingredient lines ──────────────────────────────────────────────────────
	Ingredients []MenuItemIngredientInput `json:"ingredients"`

	// ── Modifiers (optional) ──────────────────────────────────────────────────
	Modifiers []MenuItemModifierInput `json:"modifiers,omitempty"`
}

// MenuItemCompositeResponse is returned on success.
type MenuItemCompositeResponse struct {
	Item         *items.ItemDTO     `json:"item"`
	Recipe       *recipes.RecipeDTO `json:"recipe"`
	ReorderSeeds []ReorderSeed      `json:"reorder_seeds,omitempty"`
	Warnings     []string           `json:"warnings,omitempty"`
}

// ReorderSeed describes the auto-seeded reorder policy for a new ingredient.
type ReorderSeed struct {
	SKU          string `json:"sku"`
	ReorderLevel int    `json:"reorder_level"`
	ReorderQty   int    `json:"reorder_qty"`
	Source       string `json:"source"` // "DEFAULT" or "UNIT_DEFAULT"
}

// CreateMenuItemComposite handles POST /inventory/items/menu-item.
// One transactional submission: item header + recipe + ingredient lines + optional modifiers.
// Predefined path: all costs explicit → computes food_cost_pct, validates.
// Guided path: selling_price set, ingredients named → system resolves costs and shows budget status.
//
//	@Summary      Define a complete menu item with recipe, ingredients, and modifiers in one call
//	@Tags         inventory
//	@Accept       json
//	@Produce      json
//	@Param        body  body  MenuItemCompositeRequest  true  "Menu item + recipe + ingredients"
//	@Success      201   {object}  MenuItemCompositeResponse
//	@Router       /{tenant}/inventory/items/menu-item [post]
func (h *InventoryHandler) CreateMenuItemComposite(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}

	var req MenuItemCompositeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_BODY", "Invalid request body")
		return
	}
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "MISSING_NAME", "name is required")
		return
	}
	// Non-billable accompaniments are rung up at KES 0, so a zero price is valid for
	// them; every billable menu item still needs a real price.
	nonBillable := req.NonBillable != nil && *req.NonBillable
	if req.SellingPrice < 0 || (req.SellingPrice == 0 && !nonBillable) {
		writeError(w, http.StatusBadRequest, "MISSING_PRICE", "selling_price must be > 0 (0 is allowed only for non-billable items)")
		return
	}
	if req.Servings <= 0 {
		req.Servings = 1
	}

	// The new menu item and every new ingredient take SKU slots. They are checked as one
	// batch before anything is written, so a save past the plan's inventory_max_sku is refused
	// with the 402 and leaves no half-made menu item behind.
	if h.skuLimitReached(w, r, tenantID, h.compositeNewItems(r, tenantID, req)) {
		return
	}

	// ── Step 1: Load category + unit maps ────────────────────────────────────
	catMap := h.loadCategoryMap(r, tenantID)
	unitMap := h.loadUnitMap(r, tenantID)
	// id → abbreviation, used to resolve an ingredient's stored base unit so a recipe
	// line given in a smaller unit (e.g. 2.5 ml of an oil stocked in L) is converted
	// back to the base unit before it is stored and costed.
	unitAbbrByID := map[uuid.UUID]string{}
	if us, uErr := h.unitSvc.ListUnits(r.Context(), tenantID); uErr == nil {
		for _, u := range us {
			unitAbbrByID[u.ID] = u.Abbreviation
		}
	}

	// ── Step 2: Resolve / upsert the RECIPE-type item ─────────────────────────
	sp := req.SellingPrice
	itemDTO := items.ItemDTO{
		SKU:             req.SKU,
		Name:            req.Name,
		Type:            "RECIPE",
		Description:     req.Description,
		IsActive:        true,
		Tags:            req.Tags,
		IsPerishable:    req.IsPerishable,
		NonBillable:     req.NonBillable,
		UsableInRecipes: req.UsableInRecipes,
		UnitContentQty:  req.UnitContentQty,
		UnitContentUOM:  req.UnitContentUOM,
		ImageURL:        req.ImageURL,
		SuggestedPrice:  &sp,
		AddToAllOutlets: true,
		TaxCodeID:       strings.TrimSpace(req.TaxCodeID),
		EtimsItemClsCd:  strings.TrimSpace(req.EtimsItemClsCd),
		EtimsPkgUnitCd:  strings.TrimSpace(req.EtimsPkgUnitCd),
		EtimsQtyUnitCd:  strings.TrimSpace(req.EtimsQtyUnitCd),
	}
	if req.TaxInclusive != nil {
		itemDTO.TaxInclusive = *req.TaxInclusive
	}
	// No outlet context on the composite flow — create untagged (universal within the
	// tenant); the category is tenant-scoped either way.
	h.ensureCategory(r, tenantID, req.CategoryName, "", catMap)
	if id, ok := catMap[strings.ToLower(strings.TrimSpace(req.CategoryName))]; ok {
		itemDTO.CategoryID = &id
	}

	menuItem, itemErr := h.createOrUpdateMenuItemByName(r, tenantID, itemDTO)
	if itemErr != nil {
		writeError(w, http.StatusInternalServerError, "ITEM_FAILED", itemErr.Error())
		return
	}

	// ── Step 3: Resolve ingredients ──────────────────────────────────────────
	type resolvedLine struct {
		itemID   uuid.UUID
		itemSKU  string
		qty      float64
		unitName string
		waste    float64
		notes    string
		order    int
	}
	var resolved []resolvedLine
	var reorderSeeds []ReorderSeed
	var warnings []string

	for i, ing := range req.Ingredients {
		// A recipe ingredient must consume a positive quantity — the RecipeIngredient
		// schema enforces quantity > 0. Rather than let a zero/blank qty row fail the
		// whole transaction (RECIPE_FAILED), skip it with a clear warning so the rest
		// of the menu item still saves.
		label := ing.IngredientName
		if label == "" {
			label = ing.IngredientSKU
		}
		if ing.Qty <= 0 {
			warnings = append(warnings, fmt.Sprintf("ingredient[%d] %q skipped: quantity must be greater than 0", i, label))
			continue
		}
		ingDTO := items.ItemDTO{
			SKU:              ing.IngredientSKU,
			Name:             ing.IngredientName,
			Type:             "INGREDIENT",
			IsActive:         true,
			CostPrice:        ing.CostPrice,
			PurchasePrice:    ing.PurchasePrice,
			PurchasePackSize: ing.PurchasePackSize,
			PurchaseUnit:     ing.PurchaseUnit,
			YieldPct:         ing.YieldPct,
			AddToAllOutlets:  true,
		}
		// Resolve unit for the ingredient's base unit.
		h.ensureUnit(r, tenantID, ing.Unit, unitMap)
		if uid, ok := unitMap[strings.ToLower(strings.TrimSpace(ing.Unit))]; ok {
			ingDTO.UnitID = &uid
		}

		// Find or create the ingredient item.
		ingItem, ingErr := h.resolveOrCreateIngredient(r, tenantID, ingDTO, unitMap, &reorderSeeds)
		if ingErr != nil {
			warnings = append(warnings, fmt.Sprintf("ingredient[%d] %q: %s", i, ing.IngredientName, ingErr.Error()))
			continue
		}

		// Resolve qty to the ingredient's stored base unit. cost_price is expressed per
		// base unit, so a line entered in a different unit (e.g. 2.5 ml against a per-litre
		// oil) must be converted or costing would be off by the unit ratio. Best-effort:
		// when the base unit is unknown or the units aren't convertible, keep the line as-is.
		resolvedQty := ing.Qty
		unitName := ing.Unit
		if ingItem.UnitID != nil {
			if baseAbbr := unitAbbrByID[*ingItem.UnitID]; baseAbbr != "" {
				if conv, ok := units.Convert(ing.Qty, ing.Unit, baseAbbr); ok {
					resolvedQty = conv
					unitName = baseAbbr
				}
			}
		}

		resolved = append(resolved, resolvedLine{
			itemID:   ingItem.ID,
			itemSKU:  ingItem.SKU,
			qty:      resolvedQty,
			unitName: unitName,
			waste:    ing.WastePercent,
			notes:    ing.Notes,
			order:    i + 1,
		})
	}

	if len(resolved) == 0 && len(req.Ingredients) > 0 {
		writeError(w, http.StatusUnprocessableEntity, "NO_INGREDIENTS", "All ingredient lines failed to resolve: "+strings.Join(warnings, "; "))
		return
	}

	// ── Step 4: Build RecipeIngredientDTOs ───────────────────────────────────
	ingDTOs := make([]recipes.RecipeIngredientDTO, len(resolved))
	for i, rl := range resolved {
		ingDTOs[i] = recipes.RecipeIngredientDTO{
			ItemID:        rl.itemID,
			ItemSKU:       rl.itemSKU,
			Quantity:      rl.qty,
			UnitOfMeasure: rl.unitName,
			WastePercent:  rl.waste,
			Notes:         rl.notes,
			DisplayOrder:  rl.order,
		}
	}

	// ── Step 5: Create or update the Recipe ──────────────────────────────────
	sellingPriceRef := req.SellingPrice
	recipeDTO := recipes.RecipeDTO{
		SKU:                 menuItem.SKU,
		Name:                menuItem.Name,
		ItemID:              &menuItem.ID,
		OutputQty:           req.Servings,
		UnitOfMeasure:       "PORTION",
		IsActive:            true,
		SellingPrice:        &sellingPriceRef,
		TargetMarginPercent: req.TargetMarginPercent,
		PrepTimeMinutes:     req.PrepTimeMinutes,
		Ingredients:         ingDTOs,
	}

	var finalRecipe *recipes.RecipeDTO
	saveRecipe := func() (*recipes.RecipeDTO, error) {
		existing, gErr := h.recipeSvc.GetRecipeBySKU(r.Context(), tenantID, menuItem.SKU)
		if gErr == nil && existing != nil {
			return h.recipeSvc.UpdateRecipe(r.Context(), tenantID, existing.ID, recipeDTO)
		}
		return h.recipeSvc.CreateRecipe(r.Context(), tenantID, recipeDTO)
	}
	finalRecipe, rErr := saveRecipe()
	if rErr != nil {
		// The unit guard rejected cross-dimension lines (e.g. 25 ml of an item stocked
		// in pieces). Consistent with this handler's per-line skip behavior: drop the
		// offending lines with actionable warnings and save the rest of the menu item.
		var unitErr *recipes.UnitValidationError
		if errors.As(rErr, &unitErr) {
			bad := make(map[string]bool, len(unitErr.Issues))
			for _, is := range unitErr.Issues {
				bad[is.IngredientSKU] = true
				warnings = append(warnings, fmt.Sprintf("ingredient %q skipped: %s", is.IngredientName, is.Guidance))
			}
			kept := recipeDTO.Ingredients[:0]
			for _, ing := range recipeDTO.Ingredients {
				if !bad[ing.ItemSKU] {
					kept = append(kept, ing)
				}
			}
			recipeDTO.Ingredients = kept
			finalRecipe, rErr = saveRecipe()
		}
	}
	if rErr != nil {
		writeError(w, http.StatusInternalServerError, "RECIPE_FAILED", rErr.Error())
		return
	}

	// ── Step 6: Create inline modifier groups ────────────────────────────────
	if h.modifiersSvc != nil {
		for _, mg := range req.Modifiers {
			maxSel := mg.MaxSelections
			if maxSel == 0 {
				maxSel = 5
			}
			group, mgErr := h.modifiersSvc.CreateModifierGroup(r.Context(), tenantID, modifiers.CreateModifierGroupRequest{
				ItemID:        menuItem.ID,
				Name:          mg.GroupName,
				Kind:          mg.Kind,
				IsRequired:    mg.IsRequired,
				MinSelections: mg.MinSelections,
				MaxSelections: maxSel,
				DisplayOrder:  1,
			})
			if mgErr != nil {
				warnings = append(warnings, fmt.Sprintf("modifier group %q: %s", mg.GroupName, mgErr.Error()))
				continue
			}
			for j, opt := range mg.Options {
				_, optErr := h.modifiersSvc.CreateModifierOption(r.Context(), tenantID, group.ID, modifiers.CreateModifierOptionRequest{
					Name:            opt.Name,
					SKU:             opt.StockSKU,
					PriceAdjustment: opt.PriceAdjustment,
					DeductionQty:    opt.DeductionQty,
					DeductionUnit:   opt.DeductionUnit,
					IsDefault:       opt.IsDefault,
					IsActive:        true,
					DisplayOrder:    j + 1,
				})
				if optErr != nil {
					warnings = append(warnings, fmt.Sprintf("modifier option %q: %s", opt.Name, optErr.Error()))
				}
			}
		}
	}

	// ── Step 7: Warn if food_cost_pct above target ───────────────────────────
	if finalRecipe.FoodCostPct != nil && *finalRecipe.FoodCostPct > defaultFoodCostTarget {
		warnings = append(warnings, fmt.Sprintf("food_cost_pct %.1f%% exceeds target %.0f%% — consider adjusting ingredients or price",
			*finalRecipe.FoodCostPct*100, defaultFoodCostTarget*100))
	}

	writeJSON(w, http.StatusCreated, MenuItemCompositeResponse{
		Item:         menuItem,
		Recipe:       finalRecipe,
		ReorderSeeds: reorderSeeds,
		Warnings:     warnings,
	})
}

// createOrUpdateMenuItemByName creates or updates a RECIPE-type item.
func (h *InventoryHandler) createOrUpdateMenuItemByName(r *http.Request, tenantID uuid.UUID, dto items.ItemDTO) (*items.ItemDTO, error) {
	if dto.SKU != "" {
		// Try to find existing by SKU.
		avail, err := h.itemsSvc.GetStockAvailability(r.Context(), tenantID, dto.SKU)
		if err == nil {
			updated, uErr := h.itemsSvc.UpdateItem(r.Context(), tenantID, avail.ItemID, dto)
			if uErr != nil {
				return nil, uErr
			}
			return updated, nil
		}
	}
	// Create new.
	dto.OperatingOutletID = operatingOutletID(r)
	return h.itemsSvc.CreateItem(r.Context(), tenantID, dto)
}

// applyIngredientCost updates ONLY the cost/purchase fields of an existing ingredient
// from a recipe line. The line's dto also carries a name/type/unit resolved from the
// line itself (e.g. the unit the recipe consumes in, which may be ml against an item
// stocked in L) — passing it whole to UpdateItem would silently rewrite the item's
// base unit/name and corrupt the per-base-unit cost basis. Best-effort: on failure the
// existing item is returned unchanged.
func (h *InventoryHandler) applyIngredientCost(r *http.Request, tenantID uuid.UUID, existing items.ItemDTO, dto items.ItemDTO) *items.ItemDTO {
	if dto.CostPrice == nil && dto.PurchasePrice == nil {
		return &existing
	}
	patched := existing
	if dto.PurchasePrice != nil {
		patched.PurchasePrice = dto.PurchasePrice
	}
	if dto.PurchasePackSize != nil {
		patched.PurchasePackSize = dto.PurchasePackSize
	}
	if dto.PurchaseUnit != "" {
		patched.PurchaseUnit = dto.PurchaseUnit
	}
	if dto.YieldPct != nil {
		patched.YieldPct = dto.YieldPct
	}
	if dto.CostPrice != nil {
		patched.CostPrice = dto.CostPrice
	} else {
		// Purchase fields changed without an explicit EP cost — clear it so the
		// service's resolveEPCost re-derives cost_price from the new pack.
		patched.CostPrice = nil
	}
	updated, err := h.itemsSvc.UpdateItem(r.Context(), tenantID, existing.ID, patched)
	if err != nil {
		h.log.Warn("composite: update ingredient cost failed",
			zap.String("sku", existing.SKU), zap.Error(err))
		return &existing
	}
	// Other recipes using this ingredient recost too (detached, bounded retries with backoff).
	if h.recipeSvc != nil {
		h.recipeSvc.RecostAfterCommit(r.Context(), tenantID, []uuid.UUID{existing.ID})
	}
	return updated
}

// resolveOrCreateIngredient finds an existing item usable as a recipe input — an
// INGREDIENT, a GOODS item (sodas, bottles) or a reusable RECIPE menu component
// (Black Tea inside an Iced Passion Tea) — by SKU or name, or creates a NEW
// INGREDIENT when nothing matches. Resolving across types matters: matching only
// INGREDIENT used to silently create a duplicate item that shadowed the real
// GOODS/RECIPE the user picked, so its stock never deducted.
// Appends a ReorderSeed entry when a new ingredient is created.
func (h *InventoryHandler) resolveOrCreateIngredient(
	r *http.Request,
	tenantID uuid.UUID,
	dto items.ItemDTO,
	unitMap map[string]uuid.UUID,
	seeds *[]ReorderSeed,
) (*items.ItemDTO, error) {
	// RECIPE components are costed by their own BOM (Recipe.cost_per_portion) — never
	// patch Item cost/purchase fields from a recipe line, it would corrupt nothing today
	// but imply a purchase basis that doesn't exist.
	resolve := func(existing items.ItemDTO) *items.ItemDTO {
		if existing.Type == "RECIPE" {
			return &existing
		}
		return h.applyIngredientCost(r, tenantID, existing, dto)
	}

	if existing, ok := h.findIngredient(r, tenantID, dto.SKU, dto.Name); ok {
		return resolve(existing), nil
	}

	// Create new ingredient.
	dto.OperatingOutletID = operatingOutletID(r)
	created, err := h.itemsSvc.CreateItem(r.Context(), tenantID, dto)
	if err != nil {
		return nil, err
	}

	// Record the reorder seed info.
	seed := ReorderSeed{
		SKU:          created.SKU,
		ReorderLevel: created.ReorderLevel,
		ReorderQty:   created.ReorderQuantity,
		Source:       "UNIT_DEFAULT",
	}
	if seed.ReorderLevel == 0 {
		seed.Source = "DEFAULT"
	}
	*seeds = append(*seeds, seed)

	h.log.Info("composite: auto-created ingredient",
		zap.String("sku", created.SKU),
		zap.String("name", created.Name),
	)
	return created, nil
}

// findIngredient looks up an existing recipe input by exact SKU first, then by exact name (case
// insensitive), across INGREDIENT, GOODS and RECIPE items, active or not.
func (h *InventoryHandler) findIngredient(r *http.Request, tenantID uuid.UUID, sku, name string) (items.ItemDTO, bool) {
	const inputTypes = "INGREDIENT,GOODS,RECIPE"
	// Try by SKU first (exact match; the list search is a contains-match).
	if sku != "" {
		existingList, _, _ := h.itemsSvc.ListItems(r.Context(), tenantID, inputTypes, "all", 5, 0, nil, nil, sku, nil, nil, "")
		for _, it := range existingList {
			if strings.EqualFold(it.SKU, sku) {
				return it, true
			}
		}
	}
	// Try by name (case-insensitive search).
	if name != "" {
		existingList, _, _ := h.itemsSvc.ListItems(r.Context(), tenantID, inputTypes, "all", 5, 0, nil, nil, name, nil, nil, "")
		for _, it := range existingList {
			if strings.EqualFold(it.Name, name) {
				return it, true
			}
		}
	}
	return items.ItemDTO{}, false
}

// compositeNewItems counts the items a menu-item save would add to the active catalog: the menu
// item when its SKU does not name an active item, plus each ingredient line (quantity above zero)
// that matches no existing item. Lines naming the same new ingredient count once, because the
// first creates it and the rest reuse it. Reusing an existing ingredient takes no slot.
func (h *InventoryHandler) compositeNewItems(r *http.Request, tenantID uuid.UUID, req MenuItemCompositeRequest) int {
	n := 0
	if req.SKU == "" {
		n++
	} else if _, err := h.itemsSvc.GetStockAvailability(r.Context(), tenantID, req.SKU); err != nil {
		n++
	}
	seen := map[string]bool{}
	for _, ing := range req.Ingredients {
		if ing.Qty <= 0 {
			continue
		}
		key := "sku:" + strings.ToLower(strings.TrimSpace(ing.IngredientSKU))
		if ing.IngredientSKU == "" {
			key = "name:" + strings.ToLower(strings.TrimSpace(ing.IngredientName))
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if _, ok := h.findIngredient(r, tenantID, ing.IngredientSKU, ing.IngredientName); !ok {
			n++
		}
	}
	return n
}

// defaultFoodCostTarget is imported from costing.go; redeclare as local alias.
const defaultFoodCostTarget = 0.35
