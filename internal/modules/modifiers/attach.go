package modifiers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	events "github.com/Bengo-Hub/shared-events"
	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	entitem "github.com/bengobox/inventory-service/internal/ent/item"
	"github.com/bengobox/inventory-service/internal/ent/modifiergroup"
	"github.com/bengobox/inventory-service/internal/modules/modifierkinds"
)

// MaxAttachItems is how many dishes one call can add a group to.
const MaxAttachItems = 200

// AttachGroupRequest adds one modifier group, with its options, to many items at once.
type AttachGroupRequest struct {
	ItemIDs []uuid.UUID `json:"item_ids"`
	// Group is the group to add. Its item_id is not used.
	Group CreateModifierGroupRequest `json:"group"`
}

// AttachedItem is an item the group was added to, or one that was left as it was.
type AttachedItem struct {
	ItemID  uuid.UUID  `json:"item_id"`
	Name    string     `json:"name,omitempty"`
	SKU     string     `json:"sku,omitempty"`
	GroupID *uuid.UUID `json:"group_id,omitempty"`
	Reason  string     `json:"reason,omitempty"`
}

// AttachGroupResult says which items got the group and which were skipped, with the reason.
type AttachGroupResult struct {
	Added   []AttachedItem `json:"added"`
	Skipped []AttachedItem `json:"skipped"`
}

// AttachModifierGroup adds a group to many items in one transaction. An item that already has a
// group of that name keeps its own, so sending the same call twice changes nothing.
func (s *Service) AttachModifierGroup(ctx context.Context, tenantID uuid.UUID, req AttachGroupRequest) (*AttachGroupResult, error) {
	group := req.Group
	group.Name = strings.TrimSpace(group.Name)
	if group.Name == "" {
		return nil, &modifierkinds.ValidationError{Message: "Give the group a name"}
	}
	if len(group.Options) == 0 {
		return nil, &modifierkinds.ValidationError{Message: "Add at least one option to the group"}
	}
	if len(req.ItemIDs) == 0 {
		return nil, &modifierkinds.ValidationError{Message: "Choose at least one item"}
	}
	if len(req.ItemIDs) > MaxAttachItems {
		return nil, &modifierkinds.ValidationError{Message: fmt.Sprintf("Choose at most %d items at a time", MaxAttachItems)}
	}
	if err := checkKind(group.Kind); err != nil {
		return nil, err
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

	items, err := tx.Item.Query().
		Where(entitem.TenantID(tenantID), entitem.IDIn(req.ItemIDs...)).
		Select(entitem.FieldID, entitem.FieldName, entitem.FieldSku).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: find items: %w", err)
	}
	byID := make(map[uuid.UUID]*ent.Item, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	having, err := tx.ModifierGroup.Query().
		Where(
			modifiergroup.TenantID(tenantID),
			modifiergroup.ItemIDIn(req.ItemIDs...),
			modifiergroup.NameEqualFold(group.Name),
		).
		Select(modifiergroup.FieldItemID).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("modifiers: find groups: %w", err)
	}
	has := make(map[uuid.UUID]bool, len(having))
	for _, g := range having {
		has[g.ItemID] = true
	}

	result := &AttachGroupResult{Added: []AttachedItem{}, Skipped: []AttachedItem{}}
	groups := make([]*ent.ModifierGroupCreate, 0, len(req.ItemIDs))
	seen := make(map[uuid.UUID]bool, len(req.ItemIDs))
	for _, id := range req.ItemIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		it, ok := byID[id]
		if !ok {
			result.Skipped = append(result.Skipped, AttachedItem{ItemID: id, Reason: "Not found"})
			continue
		}
		line := AttachedItem{ItemID: id, Name: it.Name, SKU: it.Sku}
		if has[id] {
			line.Reason = "Already has " + group.Name
			result.Skipped = append(result.Skipped, line)
			continue
		}
		groupID := uuid.New()
		line.GroupID = &groupID
		result.Added = append(result.Added, line)
		groups = append(groups, tx.ModifierGroup.Create().
			SetID(groupID).
			SetTenantID(tenantID).
			SetItemID(id).
			SetName(group.Name).
			SetKind(group.Kind).
			SetIsRequired(group.IsRequired).
			SetMinSelections(group.MinSelections).
			SetMaxSelections(max(1, group.MaxSelections)).
			SetDisplayOrder(group.DisplayOrder))
	}
	if len(groups) == 0 {
		_ = tx.Rollback()
		return result, nil
	}

	if _, err = tx.ModifierGroup.CreateBulk(groups...).Save(ctx); err != nil {
		return nil, fmt.Errorf("modifiers: add groups: %w", err)
	}
	options := make([]*ent.ModifierOptionCreate, 0, len(groups)*len(group.Options))
	outbox := make([]*ent.OutboxEventCreate, 0, len(groups))
	for _, line := range result.Added {
		options = append(options, optionCreates(tx, *line.GroupID, group.Options)...)
		record, rerr := itemUpdatedRecord(tx, tenantID, line.ItemID, "modifier_group_created")
		if rerr != nil {
			err = rerr
			return nil, err
		}
		outbox = append(outbox, record)
	}
	if _, err = tx.ModifierOption.CreateBulk(options...).Save(ctx); err != nil {
		return nil, fmt.Errorf("modifiers: add options: %w", err)
	}
	if _, err = tx.OutboxEvent.CreateBulk(outbox...).Save(ctx); err != nil {
		return nil, fmt.Errorf("modifiers: create outbox records: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("modifiers: commit transaction: %w", err)
	}
	return result, nil
}

// itemUpdatedRecord builds the outbox record that tells other services an item's modifiers changed.
func itemUpdatedRecord(tx *ent.Tx, tenantID, itemID uuid.UUID, reason string) (*ent.OutboxEventCreate, error) {
	event := &events.Event{
		ID:            uuid.New(),
		TenantID:      tenantID,
		AggregateType: "inventory",
		AggregateID:   itemID,
		EventType:     "item.updated",
		Payload: map[string]any{
			"item_id": itemID,
			"reason":  reason,
		},
		Timestamp: time.Now().UTC(),
	}
	payload, err := event.ToJSON()
	if err != nil {
		return nil, fmt.Errorf("modifiers: marshal event: %w", err)
	}
	return tx.OutboxEvent.Create().
		SetID(event.ID).
		SetTenantID(tenantID).
		SetAggregateType(event.AggregateType).
		SetAggregateID(event.AggregateID.String()).
		SetEventType(event.EventType).
		SetPayload(json.RawMessage(payload)).
		SetStatus("PENDING").
		SetCreatedAt(event.Timestamp), nil
}
