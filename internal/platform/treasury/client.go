// Package treasury is a service-to-service client for treasury-api, the platform
// source of truth for tax codes and rates. Inventory never stores tax rates locally;
// it resolves them from treasury at read time and caches them briefly.
package treasury

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	sharedcache "github.com/Bengo-Hub/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

const taxCodesTTL = 10 * time.Minute

// flexFloat unmarshals a JSON number OR a quoted numeric string — treasury-api encodes
// decimal rates as strings (e.g. "16") in some responses.
type flexFloat float64

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fmt.Errorf("treasury: parse rate %q: %w", s, err)
	}
	*f = flexFloat(v)
	return nil
}

// TaxCode mirrors treasury-api's S2S TaxCodeModel.
type TaxCode struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	Code      string    `json:"code"`
	Name      string    `json:"name"`
	Rate      flexFloat `json:"rate"`
	TaxType   string    `json:"tax_type"`
	KraCode   string    `json:"kra_code"`
	IsDefault bool      `json:"is_default"`
	IsActive  bool      `json:"is_active"`
}

// Client calls treasury-api over S2S (X-API-Key: INTERNAL_SERVICE_KEY).
type Client struct {
	baseURL string
	apiKey  string
	cache   *sharedcache.Aside
	http    *http.Client
	log     *zap.Logger
}

// NewClient builds a treasury S2S client. apiKey is the shared INTERNAL_SERVICE_KEY.
func NewClient(baseURL, apiKey string, cache *sharedcache.Aside, log *zap.Logger) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		cache:   cache,
		http:    &http.Client{Timeout: 8 * time.Second},
		log:     log.Named("treasury.client"),
	}
}

// Enabled reports whether the client is configured for S2S calls.
func (c *Client) Enabled() bool { return c.baseURL != "" && c.apiKey != "" }

// AssetClass is a capital allowance class in force: the kind of asset the income tax return deducts.
// Treasury keeps the rates and works out the allowance.
type AssetClass struct {
	Code  string `json:"code"`
	Name  string `json:"name"`
	Notes string `json:"notes,omitempty"`
}

// GetTaxCodes returns the tenant's active tax codes from treasury-api (cached ~10m).
// Returns nil when the client is not configured. tenantID MUST be the tenant UUID
// (the treasury S2S group does not resolve slugs).
func (c *Client) GetTaxCodes(ctx context.Context, tenantID uuid.UUID) ([]TaxCode, error) {
	return cachedList(ctx, c, "taxcodes", tenantID, func(ctx context.Context) ([]TaxCode, error) {
		var out struct {
			TaxCodes []TaxCode `json:"tax_codes"`
		}
		err := c.getJSON(ctx, tenantID, "taxes", &out)
		return out.TaxCodes, err
	})
}

// GetAssetClasses returns the capital allowance classes in force (cached ~10m). They are the same
// for every tenant.
func (c *Client) GetAssetClasses(ctx context.Context, tenantID uuid.UUID) ([]AssetClass, error) {
	return cachedList(ctx, c, "assetclasses", tenantID, func(ctx context.Context) ([]AssetClass, error) {
		var out struct {
			Rates []AssetClass `json:"rates"`
		}
		err := c.getJSON(ctx, tenantID, "statutory-rates?category=capital_allowance", &out)
		return out.Rates, err
	})
}

// cachedList reads a list through the cache. An error is never cached.
func cachedList[T any](ctx context.Context, c *Client, kind string, tenantID uuid.UUID, fetch func(context.Context) ([]T, error)) ([]T, error) {
	if !c.Enabled() {
		return nil, nil
	}
	if c.cache == nil {
		return fetch(ctx)
	}
	return sharedcache.GetOrSet(ctx, c.cache, sharedcache.Key("inventory", "treasury", kind, tenantID.String()), taxCodesTTL, fetch)
}

// getJSON reads a service to service answer of the tenant into out.
func (c *Client) getJSON(ctx context.Context, tenantID uuid.UUID, path string, out any) error {
	raw, err := c.getRaw(ctx, fmt.Sprintf("%s/api/v1/s2s/%s/%s", c.baseURL, tenantID, path))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("treasury: decode %s: %w", path, err)
	}
	return nil
}

// GetEtimsCodeLists proxies treasury's cached KRA eTIMS code lists (raw JSON passthrough:
// {"codes":[{code_type,code,name,code_detail}],"total":N}) — drives the item form's
// classification / packaging / quantity-unit dropdowns. Cached ~1h per (tenant,type,q):
// the lists only change when a device operator re-syncs them from KRA.
func (c *Client) GetEtimsCodeLists(ctx context.Context, tenantID uuid.UUID, codeType, q string, limit int) (json.RawMessage, error) {
	if !c.Enabled() {
		return json.RawMessage(`{"codes":[],"total":0}`), nil
	}
	fetch := func(ctx context.Context) (json.RawMessage, error) {
		qs := url.Values{}
		if codeType != "" {
			qs.Set("type", codeType)
		}
		if q != "" {
			qs.Set("q", q)
		}
		if limit > 0 {
			qs.Set("limit", strconv.Itoa(limit))
		}
		u := fmt.Sprintf("%s/api/v1/s2s/%s/etims/code-lists?%s", c.baseURL, tenantID.String(), qs.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-API-Key", c.apiKey)
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("treasury: get etims code lists: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			// Treat any failure as "no list yet" — the form falls back to free text.
			return json.RawMessage(`{"codes":[],"total":0}`), nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("treasury: read etims code lists: %w", err)
		}
		return json.RawMessage(body), nil
	}
	if c.cache != nil {
		key := sharedcache.Key("inventory", "treasury", "etimscodes", tenantID.String(), codeType, q, strconv.Itoa(limit))
		return sharedcache.GetOrSet(ctx, c.cache, key, time.Hour, fetch)
	}
	return fetch(ctx)
}

// ListBanks proxies the treasury S2S Paystack bank list for a country (raw JSON passthrough).
func (c *Client) ListBanks(ctx context.Context, tenantID uuid.UUID, country string) (json.RawMessage, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("treasury client not configured")
	}
	if country == "" {
		country = "kenya"
	}
	url := fmt.Sprintf("%s/api/v1/s2s/%s/gateways/banks/%s", c.baseURL, tenantID.String(), country)
	return c.getRaw(ctx, url)
}

// ResolveAccount proxies the treasury S2S Paystack account name-enquiry (raw JSON passthrough).
func (c *Client) ResolveAccount(ctx context.Context, tenantID uuid.UUID, accountNumber, bankCode string) (json.RawMessage, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("treasury client not configured")
	}
	url := fmt.Sprintf("%s/api/v1/s2s/%s/gateways/resolve-account?account_number=%s&bank_code=%s",
		c.baseURL, tenantID.String(), url.QueryEscape(accountNumber), url.QueryEscape(bankCode))
	return c.getRaw(ctx, url)
}

// flexString unmarshals a JSON string OR a bare number (decimal amounts) into a string.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	s := strings.Trim(strings.TrimSpace(string(b)), `"`)
	if s == "null" {
		s = ""
	}
	*f = flexString(s)
	return nil
}

// VendorBalance mirrors the fields of treasury-api's VendorBalanceDTO that inventory caches.
type VendorBalance struct {
	VendorID           flexString `json:"vendor_id"`
	VendorIdentifier   string     `json:"vendor_identifier"`
	VendorName         string     `json:"vendor_name"`
	BalanceOwed        flexString `json:"balance_owed"`
	OutstandingPayable flexString `json:"outstanding_payable"`
	Currency           string     `json:"currency"`
}

// ListVendorBalances returns every AP vendor balance treasury holds for the tenant, paging
// through GET /s2s/{tenant}/ap/vendors. Not cached — callers use it to refresh
// VendorBalanceCache, which is itself the cache.
func (c *Client) ListVendorBalances(ctx context.Context, tenantID uuid.UUID) ([]VendorBalance, error) {
	if !c.Enabled() {
		return nil, nil
	}
	const pageSize = 100
	var out []VendorBalance
	for page := 1; page <= 50; page++ {
		u := fmt.Sprintf("%s/api/v1/s2s/%s/ap/vendors?limit=%d&page=%d", c.baseURL, tenantID.String(), pageSize, page)
		body, err := c.getRaw(ctx, u)
		if err != nil {
			return nil, fmt.Errorf("treasury: list vendor balances: %w", err)
		}
		var resp struct {
			Data    []VendorBalance `json:"data"`
			HasMore bool            `json:"hasMore"`
		}
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, fmt.Errorf("treasury: decode vendor balances: %w", err)
		}
		out = append(out, resp.Data...)
		if !resp.HasMore || len(resp.Data) == 0 {
			break
		}
	}
	return out, nil
}

// getRaw performs an S2S GET and returns the raw response body (status-checked).
func (c *Client) getRaw(ctx context.Context, url string) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("treasury: %s status %d: %s", url, resp.StatusCode, string(body))
	}
	return json.RawMessage(body), nil
}

// VATActive reports whether the tenant should charge VAT (treasury tax profile). Defaults
// TRUE on any error / when unconfigured so we never silently stop a registered business from
// charging VAT; returns false only when treasury affirmatively says the business is not
// VAT-registered. Cached ~10m.
func (c *Client) VATActive(ctx context.Context, tenantID uuid.UUID) bool {
	v, err := c.VATStatus(ctx, tenantID)
	if err != nil {
		return true
	}
	return v
}

// VATStatus is VATActive without the fail-open default: it returns treasury's answer or the
// error. Writers that act on the answer (the catalog tax-code job) use it, so a treasury outage
// never re-bands items. Shares VATActive's cache.
func (c *Client) VATStatus(ctx context.Context, tenantID uuid.UUID) (bool, error) {
	if !c.Enabled() {
		return false, fmt.Errorf("treasury: client not configured")
	}
	fetch := func(ctx context.Context) (bool, error) {
		url := fmt.Sprintf("%s/api/v1/s2s/%s/tax-profile", c.baseURL, tenantID.String())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return true, err
		}
		req.Header.Set("X-API-Key", c.apiKey)
		resp, err := c.http.Do(req)
		if err != nil {
			return true, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return true, fmt.Errorf("treasury: tax-profile status %d", resp.StatusCode)
		}
		var out struct {
			VATActive bool `json:"vat_active"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return true, err
		}
		return out.VATActive, nil
	}
	if c.cache != nil {
		key := sharedcache.Key("inventory", "treasury", "vatactive", tenantID.String())
		return sharedcache.GetOrSet(ctx, c.cache, key, taxCodesTTL, fetch)
	}
	return fetch(ctx)
}

// InvalidateTaxCache deletes the cached treasury tax data for a tenant (the tax-code
// list and the VAT-active switch). Call it when treasury publishes a tax-code change so
// fresh rates propagate immediately instead of waiting for the cache TTL. Safe no-op when
// caching is disabled. The cache keys are kept in sync with GetTaxCodes / VATActive.
func (c *Client) InvalidateTaxCache(ctx context.Context, tenantID uuid.UUID) {
	if c.cache == nil {
		return
	}
	c.cache.Invalidate(ctx,
		sharedcache.Key("inventory", "treasury", "taxcodes", tenantID.String()),
		sharedcache.Key("inventory", "treasury", "vatactive", tenantID.String()),
	)
	c.log.Debug("invalidated treasury tax cache", zap.String("tenant", tenantID.String()))
}

// ResolveVATRate returns the VAT rate (percent) and the tax code used, selecting by:
// preferred code, then is_default, then the first tax_type "vat". ok=false when treasury is
// unavailable or no VAT code exists; callers then charge no VAT and never assume a rate. It does
// not apply the VAT switch: pricing checks VATActive separately, and canonical code lookups
// (tax_code.go) must resolve whatever the switch says.
func (c *Client) ResolveVATRate(ctx context.Context, tenantID uuid.UUID, preferredCode string) (rate float64, code string, ok bool) {
	codes, err := c.GetTaxCodes(ctx, tenantID)
	if err != nil {
		c.log.Debug("resolve vat rate: treasury unavailable", zap.String("tenant", tenantID.String()), zap.Error(err))
		return 0, "", false
	}
	preferredCode = strings.TrimSpace(preferredCode)
	var byDefault, byVAT *TaxCode
	for i := range codes {
		t := &codes[i]
		if !t.IsActive {
			continue
		}
		if preferredCode != "" && strings.EqualFold(t.Code, preferredCode) {
			return float64(t.Rate), t.Code, true
		}
		if t.IsDefault && byDefault == nil {
			byDefault = t
		}
		if strings.EqualFold(t.TaxType, "vat") && byVAT == nil {
			byVAT = t
		}
	}
	if byDefault != nil {
		return float64(byDefault.Rate), byDefault.Code, true
	}
	if byVAT != nil {
		return float64(byVAT.Rate), byVAT.Code, true
	}
	return 0, "", false
}

// BudgetCheckLine is one budget line a purchase falls on (treasury budgets.CheckLineResult).
type BudgetCheckLine struct {
	BudgetID   string    `json:"budget_id"`
	BudgetName string    `json:"budget_name"`
	LineName   string    `json:"line_name"`
	Planned    flexFloat `json:"planned"`
	Actual     flexFloat `json:"actual"`
	Committed  flexFloat `json:"committed"`
	Available  flexFloat `json:"available"`
	Requested  flexFloat `json:"requested"`
	Action     string    `json:"action"`
}

// BudgetCheck is treasury's verdict for a purchase: "ok", "warn" or "stop".
type BudgetCheck struct {
	Action string            `json:"action"`
	Lines  []BudgetCheckLine `json:"lines"`
}

// PurchaseBudgetInput describes a purchase order about to be sent.
type PurchaseBudgetInput struct {
	POID         uuid.UUID
	NetAmount    float64
	Currency     string
	ProjectID    *uuid.UUID
	CostCenterID *uuid.UUID
	Date         time.Time
}

// CheckPurchaseBudget asks treasury whether a purchase fits the tenant's budgets (treasury
// resolves the purchase account its bill will debit). Returns nil when the client is not
// configured. The PO's own existing commitment is excluded, so re-sending is never counted twice.
func (c *Client) CheckPurchaseBudget(ctx context.Context, tenantID uuid.UUID, in PurchaseBudgetInput) (*BudgetCheck, error) {
	if !c.Enabled() {
		return nil, nil
	}
	body := map[string]any{
		"source_service": "inventory",
		"source_type":    "purchase_order",
		"source_id":      in.POID.String(),
		"kind":           "commitment",
		"net_amount":     in.NetAmount,
		"currency":       in.Currency,
		"date":           in.Date.Format("2006-01-02"),
	}
	if in.ProjectID != nil {
		body["project_id"] = in.ProjectID.String()
	}
	if in.CostCenterID != nil {
		body["cost_center_id"] = in.CostCenterID.String()
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/api/v1/s2s/%s/ap/purchase-budget-check", c.baseURL, tenantID.String())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(string(raw)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("treasury: purchase budget check: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("treasury: purchase budget check: status %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out BudgetCheck
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("treasury: decode budget check: %w", err)
	}
	return &out, nil
}
