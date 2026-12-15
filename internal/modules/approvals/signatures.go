package approvals

import (
	"context"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	entact "github.com/bengobox/inventory-service/internal/ent/approvalaction"
	entreq "github.com/bengobox/inventory-service/internal/ent/approvalrequest"
	"github.com/bengobox/inventory-service/internal/modules/signatures"
)

// SignaturesPayloadKey is the key under a request's payload that records the signature each
// approver signed with: {"<step sequence>": {"user_id", "version", "key", "signed_at"}}. The
// approver is also on the step (acted_by). version is auth-api's version of their signature at
// that moment and key is the fixed copy kept in inventory's private object storage (empty when no
// copy could be stored). "unsigned": true means the approver had no saved signature. The bytes are
// never in the database. The key is not part of the
// submission, so the gate leaves it out when it compares payloads (see asJSON), and no executor
// reads it.
const SignaturesPayloadKey = "approver_signatures"

// ApproverSignature is one step's signature record.
type ApproverSignature struct {
	UserID   string `json:"user_id"`
	Version  string `json:"version"`
	Key      string `json:"key"`
	SignedAt string `json:"signed_at"`
	Unsigned bool   `json:"unsigned,omitempty"`
}

// Copy is the record as signatures.ForDocument reads it.
func (a ApproverSignature) Copy() signatures.Copy {
	return signatures.Copy{Key: a.Key, Version: a.Version, Unsigned: a.Unsigned}
}

// LastApprovedStepBy returns the highest approved step of the request acted on by userID, nil
// when there is none.
func (s *Service) LastApprovedStepBy(ctx context.Context, tenantID, requestID, userID uuid.UUID) (*ent.ApprovalAction, error) {
	act, err := s.orm.ApprovalAction.Query().
		Where(
			entact.TenantID(tenantID),
			entact.RequestID(requestID),
			entact.StatusEQ(entact.StatusApproved),
			entact.ActedBy(userID),
		).
		Order(ent.Desc(entact.FieldSequence)).
		First(ctx)
	if ent.IsNotFound(err) {
		return nil, nil
	}
	return act, err
}

// RecordApproverSignature notes the approver's signature, or that they had none, against a step.
// Steps are approved one after another, so two writers never race on the same request in practice;
// the write keeps every other key of the payload as it is. The zero Copy records nothing.
func (s *Service) RecordApproverSignature(ctx context.Context, tenantID, requestID uuid.UUID, sequence int, userID uuid.UUID, c signatures.Copy) error {
	if c == (signatures.Copy{}) {
		return nil
	}
	req, err := s.orm.ApprovalRequest.Query().
		Where(entreq.ID(requestID), entreq.TenantID(tenantID)).
		Only(ctx)
	if err != nil {
		return err
	}
	payload := make(map[string]any, len(req.Payload)+1)
	for k, v := range req.Payload {
		payload[k] = v
	}
	sigs := map[string]any{}
	if prev, ok := payload[SignaturesPayloadKey].(map[string]any); ok {
		for k, v := range prev {
			sigs[k] = v
		}
	}
	rec := map[string]any{
		"user_id":   userID.String(),
		"version":   c.Version,
		"key":       c.Key,
		"signed_at": time.Now().UTC().Format(time.RFC3339),
	}
	if c.Unsigned {
		rec["unsigned"] = true
	}
	sigs[strconv.Itoa(sequence)] = rec
	payload[SignaturesPayloadKey] = sigs
	return s.orm.ApprovalRequest.UpdateOneID(req.ID).SetPayload(payload).Exec(ctx)
}

// ApproverSignatures reads the signature records of a request, keyed by step sequence.
func ApproverSignatures(req *ent.ApprovalRequest) map[int]ApproverSignature {
	out := map[int]ApproverSignature{}
	if req == nil {
		return out
	}
	raw, ok := req.Payload[SignaturesPayloadKey].(map[string]any)
	if !ok {
		return out
	}
	for k, v := range raw {
		seq, err := strconv.Atoi(k)
		if err != nil {
			continue
		}
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		rec := ApproverSignature{}
		rec.UserID, _ = m["user_id"].(string)
		rec.Version, _ = m["version"].(string)
		rec.Key, _ = m["key"].(string)
		rec.SignedAt, _ = m["signed_at"].(string)
		rec.Unsigned, _ = m["unsigned"].(bool)
		out[seq] = rec
	}
	return out
}
