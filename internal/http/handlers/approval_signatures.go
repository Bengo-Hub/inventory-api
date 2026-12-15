package handlers

import (
	"context"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/audit"
	"github.com/bengobox/inventory-service/internal/ent"
	entapprovalaction "github.com/bengobox/inventory-service/internal/ent/approvalaction"
	entauditlog "github.com/bengobox/inventory-service/internal/ent/auditlog"
	"github.com/bengobox/inventory-service/internal/modules/approvals"
	"github.com/bengobox/inventory-service/internal/modules/signatures"
)

// Approver signatures (2026-12-14).
//
// auth-api keeps one saved signature per user. When someone approves, signatures.Service takes a
// fixed copy of the signature they hold at that moment into inventory's private object storage,
// and I record the copy's key and auth-api's version on the approval record (never the bytes):
//
//   - Approval-matrix steps: the step carries the approver (acted_by); key and version go on the
//     request's payload under approvals.SignaturesPayloadKey, keyed by step sequence.
//   - Direct approvals (no matrix rule matched, so there is no approval request): an audit entry
//     "approval.signed" carries the approver, the key and the version.
//
// Documents with an Approved By line (purchase order, requisition, purchase return, stock count
// variance report) print the fixed copy; an approval with nothing recorded (older approvals) falls
// back to the approver's current signature, and one recorded as unsigned stays blank. A missing
// signature, a slow auth-api or a storage failure never blocks the approval or the document.

// signedApprovalAction is the audit action of a direct approval's signature record.
const signedApprovalAction = "approval.signed"

// SetSignatures wires the approval signature service.
func (h *InventoryExtrasHandler) SetSignatures(s *signatures.Service) { h.signatures = s }

// stampApproverSignature captures the signature of the step userID just approved. Best effort:
// the approval already stands.
func (h *InventoryExtrasHandler) stampApproverSignature(ctx context.Context, tenantID, requestID, userID uuid.UUID) {
	if h.signatures == nil {
		return
	}
	svc := h.approvals()
	act, err := svc.LastApprovedStepBy(ctx, tenantID, requestID, userID)
	if err != nil || act == nil {
		return
	}
	c := h.signatures.Capture(ctx, tenantID, userID)
	if err := svc.RecordApproverSignature(ctx, tenantID, requestID, act.Sequence, userID, c); err != nil {
		h.log.Warn("recording the approver's signature failed",
			zap.String("request_id", requestID.String()), zap.Error(err))
	}
}

// recordDirectApproval writes the "approval.signed" audit entry for an approval that did not go
// through the matrix, with the fixed signature copy when the approver has a signature. Best
// effort, like every audit write.
func recordDirectApproval(ctx context.Context, a *audit.Service, sigs *signatures.Service, tenantID, approver uuid.UUID, entityType string, entityID uuid.UUID) {
	if a == nil || approver == uuid.Nil {
		return
	}
	after := map[string]any{"approver_user_id": approver.String()}
	c := sigs.Capture(ctx, tenantID, approver)
	if c.Version != "" {
		after["signature_version"] = c.Version
	}
	if c.Key != "" {
		after["signature_key"] = c.Key
	}
	if c.Unsigned {
		after["signature_unsigned"] = true
	}
	who := approver
	a.Record(ctx, audit.Entry{
		TenantID:    tenantID,
		ActorUserID: approver,
		ApproverID:  &who,
		Action:      signedApprovalAction,
		EntityType:  entityType,
		EntityID:    entityID.String(),
		After:       after,
	})
}

// auditSignature reads the signature recorded on an "approval.signed" audit entry.
func auditSignature(after map[string]any) signatures.Copy {
	var c signatures.Copy
	c.Version, _ = after["signature_version"].(string)
	c.Key, _ = after["signature_key"].(string)
	c.Unsigned, _ = after["signature_unsigned"].(bool)
	return c
}

// directApprovalSignature is the signature recorded on the latest direct approval of an entity by
// approver, the zero Copy when there is no record.
func directApprovalSignature(ctx context.Context, orm *ent.Client, tenantID uuid.UUID, entityType string, entityID, approver uuid.UUID) signatures.Copy {
	row, err := orm.AuditLog.Query().
		Where(
			entauditlog.TenantID(tenantID),
			entauditlog.Action(signedApprovalAction),
			entauditlog.EntityType(entityType),
			entauditlog.EntityID(entityID.String()),
			entauditlog.ApproverUserID(approver),
		).
		Order(ent.Desc(entauditlog.FieldCreatedAt)).
		First(ctx)
	if err != nil {
		return signatures.Copy{}
	}
	return auditSignature(row.AfterJSON)
}

// directApproverFor is approverFor for a document approved without the matrix: the approver and
// signature copy come from the latest "approval.signed" audit entry. Empty when there is none
// (approved before signatures were recorded).
func (h *InventoryExtrasHandler) directApproverFor(ctx context.Context, tenantID uuid.UUID, entityType string, entityID uuid.UUID, withImage bool) (string, []byte) {
	row, err := h.orm.AuditLog.Query().
		Where(
			entauditlog.TenantID(tenantID),
			entauditlog.Action(signedApprovalAction),
			entauditlog.EntityType(entityType),
			entauditlog.EntityID(entityID.String()),
		).
		Order(ent.Desc(entauditlog.FieldCreatedAt)).
		First(ctx)
	if err != nil || row.ApproverUserID == nil {
		return "", nil
	}
	label := h.resolveUserLabel(ctx, tenantID, row.ApproverUserID, "")
	if !withImage {
		return label, nil
	}
	return label, h.signatures.ForDocument(ctx, tenantID, row.ApproverUserID, auditSignature(row.AfterJSON))
}

// documentApprover names the approver of a document and, for a PDF, the signature to print: the
// approved matrix request's final approver when there is one, else the direct approval's signer.
func (h *InventoryExtrasHandler) documentApprover(ctx context.Context, tenantID uuid.UUID, module string, objectID uuid.UUID, directlyApproved, withImage bool) (string, []byte) {
	if appr, _ := h.approvals().LatestFor(ctx, tenantID, module, objectID); appr != nil && string(appr.Status) == "approved" {
		return h.approverFor(ctx, tenantID, appr, withImage)
	}
	if !directlyApproved {
		return "", nil
	}
	return h.directApproverFor(ctx, tenantID, module, objectID, withImage)
}

// countSignature is the signature recorded for a stock count's approver: from the approved
// stock_count request when the matrix approved it, else from the direct approval's audit entry.
func (h *StockCountHandler) countSignature(ctx context.Context, tenantID, countID, approver uuid.UUID) signatures.Copy {
	if h.approvalSvc != nil {
		if req, _ := h.approvalSvc.LatestFor(ctx, tenantID, "stock_count", countID); req != nil && string(req.Status) == "approved" {
			best := -1
			var c signatures.Copy
			for seq, sig := range approvals.ApproverSignatures(req) {
				if sig.UserID == approver.String() && seq > best {
					best, c = seq, sig.Copy()
				}
			}
			if best >= 0 {
				return c
			}
		}
	}
	return directApprovalSignature(ctx, h.orm, tenantID, "stock_count", countID, approver)
}

// directApprovalModules are the gated actions that are an approval in their own right, so pressing
// them with no matrix rule is recorded as a signed approval.
var directApprovalModules = map[string]bool{
	"purchase_return":   true,
	"asset_transfer":    true,
	"asset_disposal":    true,
	"asset_maintenance": true,
}

// finalApproverStep is the highest approved step of a request, nil when none.
func (h *InventoryExtrasHandler) finalApproverStep(ctx context.Context, approvalRequestID uuid.UUID) *ent.ApprovalAction {
	act, err := h.orm.ApprovalAction.Query().
		Where(entapprovalaction.RequestID(approvalRequestID), entapprovalaction.StatusEQ(entapprovalaction.StatusApproved)).
		Order(ent.Desc(entapprovalaction.FieldSequence)).First(ctx)
	if err != nil {
		return nil
	}
	return act
}

// approverFor returns the approved request's final approver label and, for a PDF (withImage), the
// signature to print (signatures.ForDocument). Only an approved request names an approver.
func (h *InventoryExtrasHandler) approverFor(ctx context.Context, tenantID uuid.UUID, req *ent.ApprovalRequest, withImage bool) (string, []byte) {
	if req == nil || string(req.Status) != "approved" {
		return "", nil
	}
	act := h.finalApproverStep(ctx, req.ID)
	if act == nil {
		return "", nil
	}
	label := h.resolveUserLabel(ctx, tenantID, act.ActedBy, act.ApproverRole)
	if !withImage {
		return label, nil
	}
	return label, h.signatures.ForDocument(ctx, tenantID, act.ActedBy, approvals.ApproverSignatures(req)[act.Sequence].Copy())
}
