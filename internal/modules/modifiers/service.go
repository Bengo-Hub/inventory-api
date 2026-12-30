package modifiers

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	entitem "github.com/bengobox/inventory-service/internal/ent/item"
	"github.com/bengobox/inventory-service/internal/ent/modifiergroup"
	"github.com/bengobox/inventory-service/internal/ent/modifieroption"
	"github.com/bengobox/inventory-service/internal/modules/modifierkinds"
)

// ModifierGroupDTO represents a modifier group with its options.
type ModifierGroupDTO struct {
	ID            uuid.UUID           `json:"id"`
	TenantID      uuid.UUID           `json:"tenant_id"`
	ItemID        uuid.UUID           `json:"item_id"`
	ItemName      string              `json:"item_name,omitempty"`
	ItemSKU       string              `json:"item_sku,omitempty"`
	Name          string              `json:"name"`
	// Kind says what the group is for (modules/modifierkinds). KindChosen is false when it was read
	// from the group's name because nobody has chosen one.
	Kind       string `json:"kind"`
	KindLabel  string `json:"kind_label"`
	KindChosen bool   `json:"kind_chosen"`
	// LineLabel is printed in front of the chosen options on a docket or receipt ("With").
	LineLabel     string              `json:"line_label"`
	IsRequired    bool                `json:"is_required"`
	MinSelections int                 `json:"min_selections"`
	MaxSelections int                 `json:"max_selections"`
	DisplayOrder  int                 `json:"display_order"`
	Options       []ModifierOptionDTO `json:"options,omitempty"`
	CreatedAt     time.Time           `json:"created_at"`
	UpdatedAt     time.Time           `json:"updated_at"`
}

// ModifierOptionDTO represents a single modifier option.
type ModifierOptionDTO struct {
	ID              uuid.UUID `json:"id"`
	GroupID         uuid.UUID `json:"group_id"`
	Name            string    `json:"name"`
	SKU             string    `json:"sku,omitempty"`
	PriceAdjustment float64   `json:"price_adjustment"`
	// DeductionQty/DeductionUnit: how much of SKU one selection consumes per sold unit of the
	// parent line (e.g. 20 "g" for "Extra Honey" on a Dawa). Defaults to 1 natural unit of SKU.
	DeductionQty  float64   `json:"deduction_qty"`
	DeductionUnit string    `json:"deduction_unit,omitempty"`
	IsDefault     bool      `json:"is_default"`
	IsActive      bool      `json:"is_active"`
	DisplayOrder  int       `json:"display_order"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// CreateModifierGroupRequest is the request body for creating a modifier group.
// Options may be supplied inline — they are created atomically with the group
// (the standalone Modifiers page sends the whole group+options in one call).
type CreateModifierGroupRequest struct {
	ItemID uuid.UUID `json:"item_id"`
	Name   string    `json:"name"`
	// Kind is one of the modifierkinds codes. Empty lets the name decide.
	Kind          string                        `json:"kind,omitempty"`
	IsRequired    bool                          `json:"is_required"`
	MinSelections int                           `json:"min_selections"`
	MaxSelections int                           `json:"max_selections"`
	DisplayOrder  int                           `json:"display_order"`
	Options       []CreateModifierOptionRequest `json:"options,omitempty"`
}

// UpdateModifierGroupRequest is the request body for updating a modifier group.
// A non-nil Options is the group's full option set: options that stay keep their id, so an open
// bill or a cart that already chose one still moves its stock. nil leaves the options untouched.
type UpdateModifierGroupRequest struct {
	Name          *string                        `json:"name,omitempty"`
	Kind          *string                        `json:"kind,omitempty"`
	IsRequired    *bool                          `json:"is_required,omitempty"`
	MinSelections *int                           `json:"min_selections,omitempty"`
	MaxSelections *int                           `json:"max_selections,omitempty"`
	DisplayOrder  *int                           `json:"display_order,omitempty"`
	Options       *[]CreateModifierOptionRequest `json:"options,omitempty"`
}

// CreateModifierOptionRequest is the request body for creating a modifier option.
type CreateModifierOptionRequest struct {
	// ID names the option to keep when a whole group is saved. Without it the name decides.
	ID              *uuid.UUID `json:"id,omitempty"`
	Name            string  `json:"name"`
	SKU             string  `json:"sku,omitempty"`
	PriceAdjustment float64 `json:"price_adjustment"`
	DeductionQty    float64 `json:"deduction_qty,omitempty"`
	DeductionUnit   string  `json:"deduction_unit,omitempty"`
	IsDefault       bool    `json:"is_default"`
	IsActive        bool    `json:"is_active"`
	DisplayOrder    int     `json:"display_order"`
}

// UpdateModifierOptionRequest is the request body for updating a modifier option.
type UpdateModifierOptionRequest struct {
	Name            *string  `json:"name,omitempty"`
	SKU             *string  `json:"sku,omitempty"`
	PriceAdjustment *float64 `json:"price_adjustment,omitempty"`
	DeductionQty    *float64 `json:"deduction_qty,omitempty"`
	DeductionUnit   *string  `json:"deduction_unit,omitempty"`
	IsDefault       *bool    `json:"is_default,omitempty"`
	IsActive        *bool    `json:"is_active,omitempty"`
	DisplayOrder    *int     `json:"display_order,omitempty"`
}

// Service handles modifier-group business logic.
type Service struct {
	client *ent.Client
	log    *zap.Logger
}

// NewService creates a new modifiers service.
func NewService(client *ent.Client, log *zap.Logger) *Service {
	return &Service{
		client: client,
		log:    log.Named("modifiers.service"),
	}
}

// ListAllModifierGroups returns a paginated list of modifier groups for a tenant.
func (s *Service) ListAllModifierGroups(ctx context.Context, tenantID uuid.UUID, limit, offset int, search string) ([]ModifierGroupDTO, int, error) {
	q := s.client.ModifierGroup.Query().Where(modifiergroup.TenantID(tenantID))
	if search != "" {
		q = q.Where(modifiergroup.Or(
			modifiergroup.NameContainsFold(search),
			modifiergroup.HasItemWith(entitem.Or(entitem.NameContainsFold(search), entitem.SkuContainsFold(search))),
		))
	}
	total, _ := q.Clone().Count(ctx)
	// Dish by dish, with the id last so a page never repeats or skips a group.
	groups, err := q.
		WithOptions(func(oq *ent.ModifierOptionQuery) {
			oq.Order(ent.Asc(modifieroption.FieldDisplayOrder))
		}).
		Order(
			modifiergroup.ByItemField(entitem.FieldName),
			modifiergroup.ByDisplayOrder(),
			modifiergroup.ByID(),
		).
		Limit(limit).
		Offset(offset).
		All(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("modifiers: list all groups: %w", err)
	}

	// Batch-resolve item names/SKUs for linked items.
	itemIDs := make([]uuid.UUID, 0, len(groups))
	for _, g := range groups {
		itemIDs = append(itemIDs, g.ItemID)
	}
	type itemInfo struct{ name, sku string }
	itemMap := make(map[uuid.UUID]itemInfo, len(itemIDs))
	if len(itemIDs) > 0 {
		items, _ := s.client.Item.Query().Where(entitem.TenantID(tenantID), entitem.IDIn(itemIDs...)).All(ctx)
		for _, it := range items {
			itemMap[it.ID] = itemInfo{it.Name, it.Sku}
		}
	}

	words := s.wording(ctx, tenantID)
	dtos := make([]ModifierGroupDTO, len(groups))
	for i, g := range groups {
		dto := s.mapGroupToDTO(g, words)
		if info, ok := itemMap[g.ItemID]; ok {
			dto.ItemName = info.name
			dto.ItemSKU = info.sku
		}
		dtos[i] = dto
	}
	return dtos, total, nil
}

// GetModifierGroup returns a single modifier group with its options.
func (s *Service) GetModifierGroup(ctx context.Context, tenantID, groupID uuid.UUID) (*ModifierGroupDTO, error) {
	g, err := s.client.ModifierGroup.Query().
		Where(modifiergroup.ID(groupID), modifiergroup.TenantID(tenantID)).
		WithOptions(func(q *ent.ModifierOptionQuery) {
			q.Order(ent.Asc(modifieroption.FieldDisplayOrder))
		}).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, fmt.Errorf("modifiers: group not found")
		}
		return nil, fmt.Errorf("modifiers: get group: %w", err)
	}

	dto := s.mapGroupToDTO(g, s.wording(ctx, tenantID))
	return &dto, nil
}

// wording is the company's wording of the kinds.
func (s *Service) wording(ctx context.Context, tenantID uuid.UUID) modifierkinds.Wording {
	return modifierkinds.NewWording(modifierkinds.Load(ctx, s.client, tenantID).Kinds)
}

// ListModifierGroups returns an item's modifier groups with options, in the order of their kinds.
func (s *Service) ListModifierGroups(ctx context.Context, tenantID, itemID uuid.UUID) ([]ModifierGroupDTO, error) {
	groups, err := s.client.ModifierGroup.Query().
		Where(
			modifiergroup.TenantID(tenantID),
			modifiergroup.ItemID(itemID),
		).
		WithOptions(func(q *ent.ModifierOptionQuery) {
			q.Order(ent.Asc(modifieroption.FieldDisplayOrder))
		}).
		Order(ent.Asc(modifiergroup.FieldDisplayOrder)).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: list groups: %w", err)
	}

	words := s.wording(ctx, tenantID)
	dtos := make([]ModifierGroupDTO, len(groups))
	for i, g := range groups {
		dtos[i] = s.mapGroupToDTO(g, words)
	}
	sort.SliceStable(dtos, func(i, j int) bool {
		a, b := dtos[i], dtos[j]
		return modifierkinds.Less(a.Kind, a.DisplayOrder, a.Name, b.Kind, b.DisplayOrder, b.Name)
	})
	return dtos, nil
}

// CreateModifierGroup creates a new modifier group and publishes an event.
func (s *Service) CreateModifierGroup(ctx context.Context, tenantID uuid.UUID, req CreateModifierGroupRequest) (*ModifierGroupDTO, error) {
	if err := checkKind(req.Kind); err != nil {
		return nil, err
	}
	owned, err := s.client.Item.Query().Where(entitem.TenantID(tenantID), entitem.ID(req.ItemID)).Exist(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: find item: %w", err)
	}
	if !owned {
		return nil, &modifierkinds.ValidationError{Message: "The item was not found"}
	}

	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	g, err := tx.ModifierGroup.Create().
		SetTenantID(tenantID).
		SetItemID(req.ItemID).
		SetName(req.Name).
		SetKind(req.Kind).
		SetIsRequired(req.IsRequired).
		SetMinSelections(req.MinSelections).
		SetMaxSelections(req.MaxSelections).
		SetDisplayOrder(req.DisplayOrder).
		Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: create group: %w", err)
	}

	// Inline options — created atomically with the group so a single-call client
	// (the Modifiers page dialog) never ends up with an empty group.
	if err = createOptions(ctx, tx, g.ID, req.Options); err != nil {
		return nil, err
	}

	// Publish inventory.item.updated event for modifier change
	if err = s.publishItemUpdatedEvent(ctx, tx, tenantID, req.ItemID, "modifier_group_created"); err != nil {
		return nil, err
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("modifiers: commit transaction: %w", err)
	}

	return s.GetModifierGroup(ctx, tenantID, g.ID)
}

// checkKind refuses a kind that does not exist. Empty is fine: the group's name decides then.
func checkKind(kind string) error {
	if kind == "" || modifierkinds.Valid(kind) {
		return nil
	}
	return &modifierkinds.ValidationError{Message: fmt.Sprintf("%q is not a kind of modifier group", kind)}
}

// createOptions inserts a set of options for a group inside the caller's transaction.
func createOptions(ctx context.Context, tx *ent.Tx, groupID uuid.UUID, opts []CreateModifierOptionRequest) error {
	creates := optionCreates(tx, groupID, opts)
	if len(creates) == 0 {
		return nil
	}
	if _, err := tx.ModifierOption.CreateBulk(creates...).Save(ctx); err != nil {
		return fmt.Errorf("modifiers: create options: %w", err)
	}
	return nil
}

// optionCreates builds the inserts of a group's options. Options without a name are left out.
func optionCreates(tx *ent.Tx, groupID uuid.UUID, opts []CreateModifierOptionRequest) []*ent.ModifierOptionCreate {
	creates := make([]*ent.ModifierOptionCreate, 0, len(opts))
	for j, opt := range opts {
		if opt.Name == "" {
			continue
		}
		b := tx.ModifierOption.Create().
			SetGroupID(groupID).
			SetName(opt.Name).
			SetPriceAdjustment(opt.PriceAdjustment).
			SetIsDefault(opt.IsDefault).
			SetIsActive(opt.IsActive).
			SetDisplayOrder(orderOf(opt, j))
		if opt.SKU != "" {
			b.SetSku(opt.SKU)
		}
		if opt.DeductionQty > 0 {
			b.SetDeductionQty(opt.DeductionQty)
		}
		if opt.DeductionUnit != "" {
			b.SetDeductionUnit(opt.DeductionUnit)
		}
		creates = append(creates, b)
	}
	return creates
}

// orderOf is an option's place in its group: the one sent, else its place in the list.
func orderOf(opt CreateModifierOptionRequest, index int) int {
	if opt.DisplayOrder != 0 {
		return opt.DisplayOrder
	}
	return index + 1
}

// pairOptions finds which stored option each sent one is: by id, else by name. Stored options that
// nobody sent are the ones to remove. Pure for tests.
func pairOptions(stored []*ent.ModifierOption, sent []CreateModifierOptionRequest) (pairs map[int]*ent.ModifierOption, gone []uuid.UUID) {
	pairs = make(map[int]*ent.ModifierOption, len(sent))
	taken := make(map[uuid.UUID]bool, len(stored))
	match := func(same func(*ent.ModifierOption, CreateModifierOptionRequest) bool) {
		for i, opt := range sent {
			if pairs[i] != nil || opt.Name == "" {
				continue
			}
			for _, st := range stored {
				if !taken[st.ID] && same(st, opt) {
					pairs[i], taken[st.ID] = st, true
					break
				}
			}
		}
	}
	match(func(st *ent.ModifierOption, opt CreateModifierOptionRequest) bool {
		return opt.ID != nil && *opt.ID == st.ID
	})
	match(func(st *ent.ModifierOption, opt CreateModifierOptionRequest) bool {
		return strings.EqualFold(strings.TrimSpace(st.Name), strings.TrimSpace(opt.Name))
	})
	for _, st := range stored {
		if !taken[st.ID] {
			gone = append(gone, st.ID)
		}
	}
	return pairs, gone
}

// saveOptions makes a group's options equal to the sent list. Options that stay are changed in
// place and keep their id. The amount taken from stock and its unit change together, and stay as
// they are when no amount is sent.
func saveOptions(ctx context.Context, tx *ent.Tx, groupID uuid.UUID, sent []CreateModifierOptionRequest) error {
	stored, err := tx.ModifierOption.Query().
		Where(modifieroption.GroupID(groupID)).
		Order(ent.Asc(modifieroption.FieldDisplayOrder)).
		All(ctx)
	if err != nil {
		return fmt.Errorf("modifiers: load options: %w", err)
	}
	pairs, gone := pairOptions(stored, sent)
	if len(gone) > 0 {
		if _, err := tx.ModifierOption.Delete().
			Where(modifieroption.GroupID(groupID), modifieroption.IDIn(gone...)).
			Exec(ctx); err != nil {
			return fmt.Errorf("modifiers: remove options: %w", err)
		}
	}
	added := make([]CreateModifierOptionRequest, 0)
	for i, opt := range sent {
		opt.DisplayOrder = orderOf(opt, i)
		st := pairs[i]
		if st == nil {
			added = append(added, opt)
			continue
		}
		b := tx.ModifierOption.UpdateOneID(st.ID).
			SetName(opt.Name).
			SetSku(opt.SKU).
			SetPriceAdjustment(opt.PriceAdjustment).
			SetIsDefault(opt.IsDefault).
			SetIsActive(opt.IsActive).
			SetDisplayOrder(opt.DisplayOrder)
		if opt.DeductionQty > 0 {
			b.SetDeductionQty(opt.DeductionQty).SetDeductionUnit(opt.DeductionUnit)
		}
		if err := b.Exec(ctx); err != nil {
			return fmt.Errorf("modifiers: update option %q: %w", opt.Name, err)
		}
	}
	return createOptions(ctx, tx, groupID, added)
}

// UpdateModifierGroup updates an existing modifier group.
func (s *Service) UpdateModifierGroup(ctx context.Context, tenantID, groupID uuid.UUID, req UpdateModifierGroupRequest) (*ModifierGroupDTO, error) {
	if req.Kind != nil {
		if err := checkKind(*req.Kind); err != nil {
			return nil, err
		}
	}
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	builder := tx.ModifierGroup.UpdateOneID(groupID).
		Where(modifiergroup.TenantID(tenantID))

	if req.Name != nil {
		builder.SetName(*req.Name)
	}
	if req.Kind != nil {
		builder.SetKind(*req.Kind)
	}
	if req.IsRequired != nil {
		builder.SetIsRequired(*req.IsRequired)
	}
	if req.MinSelections != nil {
		builder.SetMinSelections(*req.MinSelections)
	}
	if req.MaxSelections != nil {
		builder.SetMaxSelections(*req.MaxSelections)
	}
	if req.DisplayOrder != nil {
		builder.SetDisplayOrder(*req.DisplayOrder)
	}

	g, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: update group: %w", err)
	}

	// The Modifiers page edits the whole group in one call and sends every option.
	if req.Options != nil {
		if err = saveOptions(ctx, tx, groupID, *req.Options); err != nil {
			return nil, err
		}
	}

	if err = s.publishItemUpdatedEvent(ctx, tx, tenantID, g.ItemID, "modifier_group_updated"); err != nil {
		return nil, err
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("modifiers: commit transaction: %w", err)
	}

	return s.GetModifierGroup(ctx, tenantID, groupID)
}

// DeleteModifierGroup deletes a modifier group and its options.
func (s *Service) DeleteModifierGroup(ctx context.Context, tenantID, groupID uuid.UUID) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("modifiers: begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Look up group to get itemID for event
	g, err := tx.ModifierGroup.Query().
		Where(modifiergroup.ID(groupID), modifiergroup.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return fmt.Errorf("modifiers: find group: %w", err)
	}

	// Delete options first
	_, err = tx.ModifierOption.Delete().
		Where(modifieroption.GroupID(groupID)).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("modifiers: delete group options: %w", err)
	}

	err = tx.ModifierGroup.DeleteOneID(groupID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("modifiers: delete group: %w", err)
	}

	if err = s.publishItemUpdatedEvent(ctx, tx, tenantID, g.ItemID, "modifier_group_deleted"); err != nil {
		return err
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("modifiers: commit transaction: %w", err)
	}

	return nil
}

// CreateModifierOption adds an option to a modifier group.
func (s *Service) CreateModifierOption(ctx context.Context, tenantID, groupID uuid.UUID, req CreateModifierOptionRequest) (*ModifierOptionDTO, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Validate group belongs to tenant
	g, err := tx.ModifierGroup.Query().
		Where(modifiergroup.ID(groupID), modifiergroup.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: find group: %w", err)
	}

	builder := tx.ModifierOption.Create().
		SetGroupID(groupID).
		SetName(req.Name).
		SetPriceAdjustment(req.PriceAdjustment).
		SetIsDefault(req.IsDefault).
		SetIsActive(req.IsActive).
		SetDisplayOrder(req.DisplayOrder)

	if req.SKU != "" {
		builder.SetSku(req.SKU)
	}
	if req.DeductionQty > 0 {
		builder.SetDeductionQty(req.DeductionQty)
	}
	if req.DeductionUnit != "" {
		builder.SetDeductionUnit(req.DeductionUnit)
	}

	opt, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: create option: %w", err)
	}

	if err = s.publishItemUpdatedEvent(ctx, tx, tenantID, g.ItemID, "modifier_option_created"); err != nil {
		return nil, err
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("modifiers: commit transaction: %w", err)
	}

	dto := s.mapOptionToDTO(opt)
	return &dto, nil
}

// UpdateModifierOption updates a modifier option.
func (s *Service) UpdateModifierOption(ctx context.Context, tenantID, optionID uuid.UUID, req UpdateModifierOptionRequest) (*ModifierOptionDTO, error) {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Get option's group to validate tenant
	opt, err := tx.ModifierOption.Query().
		Where(modifieroption.ID(optionID)).
		WithGroup().
		Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: find option: %w", err)
	}
	if opt.Edges.Group == nil || opt.Edges.Group.TenantID != tenantID {
		return nil, fmt.Errorf("modifiers: option not found for tenant")
	}

	builder := tx.ModifierOption.UpdateOneID(optionID)
	if req.Name != nil {
		builder.SetName(*req.Name)
	}
	if req.SKU != nil {
		builder.SetSku(*req.SKU)
	}
	if req.PriceAdjustment != nil {
		builder.SetPriceAdjustment(*req.PriceAdjustment)
	}
	if req.DeductionQty != nil {
		builder.SetDeductionQty(*req.DeductionQty)
	}
	if req.DeductionUnit != nil {
		builder.SetDeductionUnit(*req.DeductionUnit)
	}
	if req.IsDefault != nil {
		builder.SetIsDefault(*req.IsDefault)
	}
	if req.IsActive != nil {
		builder.SetIsActive(*req.IsActive)
	}
	if req.DisplayOrder != nil {
		builder.SetDisplayOrder(*req.DisplayOrder)
	}

	updated, err := builder.Save(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: update option: %w", err)
	}

	if err = s.publishItemUpdatedEvent(ctx, tx, tenantID, opt.Edges.Group.ItemID, "modifier_option_updated"); err != nil {
		return nil, err
	}

	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("modifiers: commit transaction: %w", err)
	}

	dto := s.mapOptionToDTO(updated)
	return &dto, nil
}

// DeleteModifierOption deletes a modifier option.
func (s *Service) DeleteModifierOption(ctx context.Context, tenantID, optionID uuid.UUID) error {
	tx, err := s.client.Tx(ctx)
	if err != nil {
		return fmt.Errorf("modifiers: begin transaction: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Get option's group to validate tenant
	opt, err := tx.ModifierOption.Query().
		Where(modifieroption.ID(optionID)).
		WithGroup().
		Only(ctx)
	if err != nil {
		return fmt.Errorf("modifiers: find option: %w", err)
	}
	if opt.Edges.Group == nil || opt.Edges.Group.TenantID != tenantID {
		return fmt.Errorf("modifiers: option not found for tenant")
	}

	err = tx.ModifierOption.DeleteOneID(optionID).Exec(ctx)
	if err != nil {
		return fmt.Errorf("modifiers: delete option: %w", err)
	}

	if err = s.publishItemUpdatedEvent(ctx, tx, tenantID, opt.Edges.Group.ItemID, "modifier_option_deleted"); err != nil {
		return err
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("modifiers: commit transaction: %w", err)
	}

	return nil
}

// publishItemUpdatedEvent writes an outbox event when modifiers change.
func (s *Service) publishItemUpdatedEvent(ctx context.Context, tx *ent.Tx, tenantID, itemID uuid.UUID, reason string) error {
	record, err := itemUpdatedRecord(tx, tenantID, itemID, reason)
	if err != nil {
		return err
	}
	if _, err := record.Save(ctx); err != nil {
		return fmt.Errorf("modifiers: create outbox record: %w", err)
	}
	return nil
}

// mapGroupToDTO maps an ent ModifierGroup to a DTO.
func (s *Service) mapGroupToDTO(g *ent.ModifierGroup, words modifierkinds.Wording) ModifierGroupDTO {
	kind, label, lineLabel := words.Describe(g.Kind, g.Name)
	dto := ModifierGroupDTO{
		ID:            g.ID,
		TenantID:      g.TenantID,
		ItemID:        g.ItemID,
		Name:          g.Name,
		Kind:          kind,
		KindLabel:     label,
		KindChosen:    modifierkinds.Valid(g.Kind),
		LineLabel:     lineLabel,
		IsRequired:    g.IsRequired,
		MinSelections: g.MinSelections,
		MaxSelections: g.MaxSelections,
		DisplayOrder:  g.DisplayOrder,
		CreatedAt:     g.CreatedAt,
		UpdatedAt:     g.UpdatedAt,
	}

	if g.Edges.Options != nil {
		dto.Options = make([]ModifierOptionDTO, len(g.Edges.Options))
		for i, opt := range g.Edges.Options {
			dto.Options[i] = s.mapOptionToDTO(opt)
		}
	}

	return dto
}

// mapOptionToDTO maps an ent ModifierOption to a DTO.
func (s *Service) mapOptionToDTO(opt *ent.ModifierOption) ModifierOptionDTO {
	return ModifierOptionDTO{
		ID:              opt.ID,
		GroupID:         opt.GroupID,
		Name:            opt.Name,
		SKU:             opt.Sku,
		PriceAdjustment: opt.PriceAdjustment,
		DeductionQty:    opt.DeductionQty,
		DeductionUnit:   opt.DeductionUnit,
		IsDefault:       opt.IsDefault,
		IsActive:        opt.IsActive,
		DisplayOrder:    opt.DisplayOrder,
		CreatedAt:       opt.CreatedAt,
		UpdatedAt:       opt.UpdatedAt,
	}
}
