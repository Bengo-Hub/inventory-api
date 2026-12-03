package app

import (
	"context"

	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/modules/rbac"
	"github.com/bengobox/inventory-service/internal/rolesync"
)

// newRoleSync builds the syncer that pushes the assignable inventory roles to auth-api
// (internal/rolesync): in the background at every start, retried with backoff, never blocking. Each
// push reads the roles' permission codes from the global role rows cmd/seed wrote.
func newRoleSync(authURL, apiKey string, repo *rbac.EntRepository, log *zap.Logger) *rolesync.Syncer {
	log = log.Named("rolesync")
	return rolesync.New(rolesync.Config{AuthURL: authURL, APIKey: apiKey, Service: rbac.ServiceTag,
		Log: zapRoleSyncLog(log)},
		func(ctx context.Context) ([]rolesync.Role, error) {
			return rbac.SSOCatalogue(ctx, repo.GlobalRolePermissionCodes, func(code string, err error) {
				log.Warn("role permissions not read; pushed without them", zap.String("role", code), zap.Error(err))
			}), nil
		})
}

// zapRoleSyncLog adapts the role sync's log lines to zap.
func zapRoleSyncLog(log *zap.Logger) func(level, msg string, fields map[string]any) {
	return func(level, msg string, fields map[string]any) {
		zf := make([]zap.Field, 0, len(fields))
		for k, v := range fields {
			zf = append(zf, zap.Any(k, v))
		}
		switch level {
		case "error":
			log.Error(msg, zf...)
		case "warn":
			log.Warn(msg, zf...)
		default:
			log.Info(msg, zf...)
		}
	}
}
