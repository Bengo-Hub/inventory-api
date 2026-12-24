package yearrecap

import (
	"context"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/serviceconfig"
)

// EntSettingsStore reads the recap overrides (recap.ConfigKey) from service_configs: the row
// without a tenant is the platform default, the tenant's row exists only once the tenant
// customises something. Both rows are written through the existing config API (platform
// PUT /config/{key}, tenant PUT /settings/{key}).
type EntSettingsStore struct{ client *ent.Client }

// NewEntSettingsStore builds the store.
func NewEntSettingsStore(client *ent.Client) *EntSettingsStore {
	return &EntSettingsStore{client: client}
}

// Overrides implements recap.OverrideStore with one query for both rows.
func (s *EntSettingsStore) Overrides(ctx context.Context, tenantID uuid.UUID) (string, string, error) {
	rows, err := s.client.ServiceConfig.Query().
		Where(serviceconfig.ConfigKey(recap.ConfigKey), serviceconfig.Or(serviceconfig.TenantIDIsNil(), serviceconfig.TenantID(tenantID))).
		All(ctx)
	if err != nil {
		return "", "", err
	}
	var platform, tenant string
	for _, r := range rows {
		if r.TenantID == nil {
			platform = r.ConfigValue
		} else {
			tenant = r.ConfigValue
		}
	}
	return platform, tenant, nil
}

// Settings are the tenant's recap options, layered by recap.Resolve: the built-in defaults,
// RECAP_DEFAULTS, the platform row, then the tenant's row.
func (s *Service) Settings(ctx context.Context, tenantID uuid.UUID) recap.Settings {
	return recap.Resolve(ctx, s.settings, tenantID, s.log)
}
