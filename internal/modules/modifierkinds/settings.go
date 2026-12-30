package modifierkinds

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"

	"github.com/bengobox/inventory-service/internal/ent"
	"github.com/bengobox/inventory-service/internal/ent/serviceconfig"
)

// The ServiceConfig keys the wording and the ready-made groups are stored under, at platform scope
// (tenant_id empty) and at company scope.
const (
	KindsConfigKey = "inventory.modifier_kinds"
	SetsConfigKey  = "inventory.modifier_sets"
)

const (
	maxLabelLength = 40
	maxSets        = 50
	maxSetOptions  = 40
)

// Setup is what a company sees: the kinds with their wording and the ready-made groups.
type Setup struct {
	Kinds []Kind `json:"kinds"`
	Sets  []Set  `json:"sets"`
}

// ValidationError is a message for the person saving the settings.
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

// setups caches each company's resolved setup. The catalog reads it for every item list and it
// changes only when somebody saves the settings.
var setups = sharedcache.NewLocal[uuid.UUID, Setup](5000, 30*time.Second)

// Load returns the setup of a company: the built-in defaults, then the platform row, then the
// company row. A failed read returns what is known so far, so a catalog never breaks on it.
func Load(ctx context.Context, client *ent.Client, tenantID uuid.UUID) Setup {
	if s, ok := setups.Get(tenantID); ok {
		return s
	}
	rows, err := client.ServiceConfig.Query().
		Where(
			serviceconfig.ConfigKeyIn(KindsConfigKey, SetsConfigKey),
			serviceconfig.Or(serviceconfig.TenantIDIsNil(), serviceconfig.TenantID(tenantID)),
		).
		All(ctx)
	if err != nil {
		return resolve(nil, nil)
	}
	platform, own := map[string]string{}, map[string]string{}
	for _, r := range rows {
		if r.TenantID == nil {
			platform[r.ConfigKey] = r.ConfigValue
		} else {
			own[r.ConfigKey] = r.ConfigValue
		}
	}
	s := resolve(platform, own)
	setups.Set(tenantID, s)
	return s
}

// resolve lays the platform values and then the company values over the built-in defaults. A value
// that cannot be read is left out, so a bad row never empties the list.
func resolve(platform, own map[string]string) Setup {
	s := Setup{Kinds: Defaults(), Sets: DefaultSets()}
	for _, scope := range []map[string]string{platform, own} {
		if raw := scope[KindsConfigKey]; raw != "" {
			var renamed []KindOverride
			if json.Unmarshal([]byte(raw), &renamed) == nil {
				s.Kinds = merge(s.Kinds, renamed)
			}
		}
		if raw := scope[SetsConfigKey]; raw != "" {
			var sets []Set
			if json.Unmarshal([]byte(raw), &sets) == nil {
				s.Sets = mergeSets(s.Sets, sets)
			}
		}
	}
	return s
}

// SaveRequest changes a company's setup. A nil list leaves that part as it is; an empty list goes
// back to the platform default.
type SaveRequest struct {
	Kinds *[]KindOverride `json:"kinds,omitempty"`
	Sets  *[]Set          `json:"sets,omitempty"`
}

// Save stores what a company changed and returns the new setup. Only the differences from the
// platform are kept, so a later platform change still reaches the company.
func Save(ctx context.Context, client *ent.Client, tenantID uuid.UUID, req SaveRequest) (Setup, error) {
	rows, err := client.ServiceConfig.Query().
		Where(serviceconfig.ConfigKeyIn(KindsConfigKey, SetsConfigKey), serviceconfig.TenantIDIsNil()).
		All(ctx)
	if err != nil {
		return Setup{}, fmt.Errorf("modifier kinds: load platform defaults: %w", err)
	}
	platform := map[string]string{}
	for _, r := range rows {
		platform[r.ConfigKey] = r.ConfigValue
	}
	base := resolve(platform, nil)

	if req.Kinds != nil {
		changed, verr := kindChanges(base.Kinds, *req.Kinds)
		if verr != nil {
			return Setup{}, verr
		}
		if err := store(ctx, client, tenantID, KindsConfigKey, "Names and docket words of the modifier kinds", changed, len(changed)); err != nil {
			return Setup{}, err
		}
	}
	if req.Sets != nil {
		changed, verr := setChanges(base.Sets, *req.Sets)
		if verr != nil {
			return Setup{}, verr
		}
		if err := store(ctx, client, tenantID, SetsConfigKey, "Ready-made modifier groups", changed, len(changed)); err != nil {
			return Setup{}, err
		}
	}
	setups.Delete(tenantID)
	return Load(ctx, client, tenantID), nil
}

// kindChanges checks the renamed kinds and keeps those that differ from the platform.
func kindChanges(base []Kind, in []KindOverride) ([]KindOverride, error) {
	byCode := NewWording(base)
	out := make([]KindOverride, 0, len(in))
	for _, o := range in {
		b, ok := byCode[o.Code]
		if !ok {
			return nil, &ValidationError{fmt.Sprintf("%q is not a modifier kind", o.Code)}
		}
		o.Label = strings.TrimSpace(o.Label)
		if len([]rune(o.Label)) > maxLabelLength || (o.LinePrefix != nil && len([]rune(strings.TrimSpace(*o.LinePrefix))) > maxLabelLength) {
			return nil, &ValidationError{fmt.Sprintf("Names can have at most %d characters", maxLabelLength)}
		}
		change := KindOverride{Code: o.Code}
		if o.Label != "" && o.Label != b.Label {
			change.Label = o.Label
		}
		if o.LinePrefix != nil {
			if p := strings.TrimSpace(*o.LinePrefix); p != b.LinePrefix {
				change.LinePrefix = &p
			}
		}
		if change.Label != "" || change.LinePrefix != nil {
			out = append(out, change)
		}
	}
	return out, nil
}

// setChanges checks the ready-made groups and keeps those that differ from the platform. A
// platform group missing from the list is stored without options, which hides it.
func setChanges(base, in []Set) ([]Set, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > maxSets {
		return nil, &ValidationError{fmt.Sprintf("You can keep at most %d ready-made groups", maxSets)}
	}
	byCode := make(map[string]Set, len(base))
	for _, s := range base {
		byCode[s.Code] = s
	}
	sent := make(map[string]bool, len(in))
	out := make([]Set, 0, len(in))
	for _, s := range in {
		s.Name = strings.TrimSpace(s.Name)
		if s.Name == "" || len(s.Options) == 0 {
			return nil, &ValidationError{"Each ready-made group needs a name and at least one option"}
		}
		if len(s.Options) > maxSetOptions {
			return nil, &ValidationError{fmt.Sprintf("%s has more than %d options", s.Name, maxSetOptions)}
		}
		if !Valid(s.Kind) {
			return nil, &ValidationError{fmt.Sprintf("Choose what kind of group %s is", s.Name)}
		}
		if s.Code == "" {
			s.Code = codeOf(s.Name)
		}
		if sent[s.Code] {
			return nil, &ValidationError{fmt.Sprintf("There are two ready-made groups called %s", s.Name)}
		}
		sent[s.Code] = true
		if s.MaxSelections < 1 {
			s.MaxSelections = 1
		}
		if b, ok := byCode[s.Code]; ok && reflect.DeepEqual(b, s) {
			continue
		}
		out = append(out, s)
	}
	for _, b := range base {
		if !sent[b.Code] {
			out = append(out, Set{Code: b.Code, Name: b.Name, Kind: b.Kind})
		}
	}
	return out, nil
}

// codeOf turns a name into a code: "Steak sauce" becomes "steak_sauce".
func codeOf(name string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), "_")
}

// store writes one company setting, or removes it when nothing differs from the platform.
func store(ctx context.Context, client *ent.Client, tenantID uuid.UUID, key, description string, value any, changes int) error {
	if changes == 0 {
		if _, err := client.ServiceConfig.Delete().
			Where(serviceconfig.ConfigKey(key), serviceconfig.TenantID(tenantID)).
			Exec(ctx); err != nil {
			return fmt.Errorf("modifier kinds: reset %s: %w", key, err)
		}
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("modifier kinds: encode %s: %w", key, err)
	}
	updated, err := client.ServiceConfig.Update().
		Where(serviceconfig.ConfigKey(key), serviceconfig.TenantID(tenantID)).
		SetConfigValue(string(raw)).
		Save(ctx)
	if err != nil {
		return fmt.Errorf("modifier kinds: save %s: %w", key, err)
	}
	if updated > 0 {
		return nil
	}
	if err := client.ServiceConfig.Create().
		SetTenantID(tenantID).
		SetConfigKey(key).
		SetConfigValue(string(raw)).
		SetConfigType("json").
		SetDescription(description).
		Exec(ctx); err != nil {
		return fmt.Errorf("modifier kinds: save %s: %w", key, err)
	}
	return nil
}
