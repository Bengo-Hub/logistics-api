package yearrecap

import (
	"context"

	"github.com/Bengo-Hub/httpware/recap"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/logistics-service/internal/ent"
	"github.com/bengobox/logistics-service/internal/ent/serviceconfig"
)

// ConfigKey is the service config key that holds a recap override as JSON (the keys of
// recap.Settings, only those that differ). A row without a tenant is the platform default; a
// tenant's row is written only when the tenant customises something, so it inherits every
// later change to the defaults it did not touch.
const ConfigKey = "year_recap"

// SettingsStore reads the stored overrides: the platform row and the tenant's row, each empty
// when there is none.
type SettingsStore interface {
	Overrides(ctx context.Context, tenantID uuid.UUID) (platform, tenant string, err error)
}

// EntSettingsStore reads the overrides from service_configs.
type EntSettingsStore struct{ client *ent.Client }

// NewEntSettingsStore builds the store.
func NewEntSettingsStore(client *ent.Client) *EntSettingsStore {
	return &EntSettingsStore{client: client}
}

// Overrides implements SettingsStore with one query for both rows.
func (s *EntSettingsStore) Overrides(ctx context.Context, tenantID uuid.UUID) (string, string, error) {
	rows, err := s.client.ServiceConfig.Query().
		Where(serviceconfig.ConfigKey(ConfigKey), serviceconfig.Or(serviceconfig.TenantIDIsNil(), serviceconfig.TenantID(tenantID))).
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

// Settings are the built-in defaults, then RECAP_DEFAULTS from the environment, then the
// platform row, then the tenant's row. A bad layer is logged and skipped, never fatal.
func (s *Service) Settings(ctx context.Context, tenantID uuid.UUID) recap.Settings {
	st, err := recap.PlatformDefaults()
	if err != nil {
		s.log.Warn("RECAP_DEFAULTS ignored", zap.Error(err))
	}
	if s.settings == nil {
		return st
	}
	platform, tenant, err := s.settings.Overrides(ctx, tenantID)
	if err != nil {
		s.log.Warn("recap overrides not read, using the defaults", zap.String("tenant_id", tenantID.String()), zap.Error(err))
		return st
	}
	for _, layer := range []struct{ name, raw string }{{"platform", platform}, {"tenant", tenant}} {
		next, err := st.Apply([]byte(layer.raw))
		if err != nil {
			s.log.Warn("recap override ignored", zap.String("layer", layer.name), zap.String("tenant_id", tenantID.String()), zap.Error(err))
			continue
		}
		st = next
	}
	return st
}
