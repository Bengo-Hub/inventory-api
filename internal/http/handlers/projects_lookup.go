package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// projectOption is one project as the requisition form's picker needs it.
type projectOption struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status,omitempty"`
}

const (
	projectOptionsTTL      = time.Minute
	projectOptionsPageSize = 100 // the most projects-api returns per page
	projectOptionsMaxPages = 20
)

// projectsLookup reads the tenant's projects from projects-api, which owns them.
type projectsLookup struct {
	baseURL string
	cache   *sharedcache.Aside
}

// SetProjectsLookup wires the project picker of the requisition form.
func (h *InventoryExtrasHandler) SetProjectsLookup(baseURL string, cache *sharedcache.Aside) {
	h.projects = &projectsLookup{baseURL: strings.TrimRight(baseURL, "/"), cache: cache}
}

// ListProjectOptions godoc
// @Summary Projects for the requisition form
// @Description The tenant's projects from projects-api the caller may see, as {id, name, status}, cached for a minute per user. Forwards the caller's token.
// @Tags requisitions
// @Produce json
// @Param tenant path string true "Tenant"
// @Success 200 {object} map[string][]projectOption
// @Router /{tenant}/inventory/lookups/projects [get]
func (h *InventoryExtrasHandler) ListProjectOptions(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", err.Error())
		return
	}
	rows := []projectOption{}
	if h.projects != nil && h.projects.baseURL != "" {
		user, _ := actingUserID(r)
		if rows, err = h.projects.list(r.Context(), tenantID, user, r.Header.Get("Authorization")); err != nil {
			h.log.Warn("projects lookup failed", zap.String("tenant_id", tenantID.String()), zap.Error(err))
			writeError(w, http.StatusBadGateway, "PROJECTS_UNAVAILABLE", "projects are unavailable right now")
			return
		}
	}
	respondJSON(w, http.StatusOK, map[string]any{"data": rows})
}

// list answers the projects the caller may see. projects-api shows a member only their own projects,
// so the cached list belongs to one user; a caller without a user is never cached.
func (p *projectsLookup) list(ctx context.Context, tenantID, user uuid.UUID, authorization string) ([]projectOption, error) {
	fetch := func(ctx context.Context) ([]projectOption, error) { return p.fetch(ctx, tenantID, authorization) }
	if p.cache == nil || user == uuid.Nil {
		return fetch(ctx)
	}
	return sharedcache.GetOrSet(ctx, p.cache, sharedcache.Key("inventory", "projects", "options", tenantID.String(), user.String()), projectOptionsTTL, fetch)
}

func (p *projectsLookup) fetch(ctx context.Context, tenantID uuid.UUID, authorization string) ([]projectOption, error) {
	out := []projectOption{}
	for page := 1; page <= projectOptionsMaxPages; page++ {
		rows, err := p.fetchPage(ctx, tenantID, authorization, page)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
		if len(rows) < projectOptionsPageSize {
			break
		}
	}
	return out, nil
}

func (p *projectsLookup) fetchPage(ctx context.Context, tenantID uuid.UUID, authorization string, page int) ([]projectOption, error) {
	url := fmt.Sprintf("%s/api/v1/%s/projects?limit=%d&page=%d", p.baseURL, tenantID, projectOptionsPageSize, page)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", authorization)
	req.Header.Set("X-Tenant-ID", tenantID.String())
	resp, err := s2sHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("projects-api answered %d", resp.StatusCode)
	}
	var body struct {
		Data []projectOption `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("decode projects: %w", err)
	}
	return body.Data, nil
}
