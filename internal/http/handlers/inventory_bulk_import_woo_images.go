package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/sqljson"
	"github.com/Bengo-Hub/httpware/netguard"
	"github.com/Bengo-Hub/httpware/objectstore"
	authclient "github.com/Bengo-Hub/shared-auth-client"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/bengobox/inventory-service/internal/ent"
	entitem "github.com/bengobox/inventory-service/internal/ent/item"
	"github.com/bengobox/inventory-service/internal/modules/bulkjobs"
	"github.com/bengobox/inventory-service/internal/platform/subscriptions"
)

// Copying a WooCommerce store's images (C21 follow-up). The CSV import keeps the old site's image
// addresses in item metadata (woo_image_urls) because they stop working once the domain moves.
// This job fetches them while the old site is still up and stores them as the items' own images,
// under the same rules as an upload (type sniffed from the bytes, re-encoded, EXIF dropped) and
// the same plan limits (one image always, more only with the multiple-images feature, up to the
// per-item cap). Addresses come from tenant data, so they are fetched only from public hosts
// (netguard), with a size cap, a timeout and a short bounded retry.

const (
	// metaWooImagesFailed keeps the addresses that could not be copied, for a later retry or a
	// manual upload.
	metaWooImagesFailed = "woo_image_urls_failed"
	wooImageJobLimit    = 5000
	wooImageConcurrency = 3
	wooImageMaxBytes    = 15 << 20
	wooImageAttempts    = 3
)

// wooImageBackoff is the wait before attempt 2 and 3.
var wooImageBackoff = []time.Duration{time.Second, 3 * time.Second}

// CopyWooImages handles POST /inventory/items/import/woo-images: queues a background job that
// copies every waiting item's old images. Answers 202 with the job, or 200 with total 0 when no
// item is waiting.
func (h *InventoryHandler) CopyWooImages(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_TENANT", "Invalid tenant ID")
		return
	}
	if h.orm == nil || h.bulkJobsSvc == nil {
		writeError(w, http.StatusServiceUnavailable, "UNAVAILABLE", "Background jobs are not available")
		return
	}
	ctx := r.Context()
	waiting, err := h.orm.Item.Query().
		Where(entitem.TenantID(tenantID), func(s *entsql.Selector) {
			s.Where(sqljson.HasKey(s.C(entitem.FieldMetadata), sqljson.Path(metaWooImageURLs)))
		}).
		Select(entitem.FieldID, entitem.FieldMetadata).
		Limit(wooImageJobLimit).
		All(ctx)
	if err != nil {
		h.log.Error("woo images: list waiting items", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "INTERNAL", "Failed to list items")
		return
	}
	if len(waiting) == 0 {
		writeJSON(w, http.StatusOK, bulkJobAccepted{Status: "nothing_to_copy"})
		return
	}

	// The plan's image rules are read now, from the caller's claims; the job runs detached.
	maxImages := 1
	if subscriptions.HasFeature(r, subscriptions.FeatureMultipleImages) {
		maxImages = subscriptions.EffectiveImageLimit(r)
		if maxImages <= 0 || maxImages > 10 {
			maxImages = 10
		}
	}
	var createdBy uuid.UUID
	if claims, ok := authclient.ClaimsFromContext(ctx); ok {
		createdBy, _ = claims.UserID()
	}

	client := netguard.Client(netguard.Options{Timeout: 30 * time.Second, AllowHTTP: true})
	job, err := h.bulkJobsSvc.CreateAndRun(ctx, tenantID, nil, "woo_image_copy", len(waiting),
		map[string]any{"item_count": len(waiting), "max_images_per_item": maxImages}, createdBy,
		func(jctx context.Context, _ *ent.BulkJob) (bulkjobs.RunResult, error) {
			var failed []string
			errs := bulkjobs.RunBounded(jctx, waiting, wooImageConcurrency, func(c context.Context, it *ent.Item) error {
				return h.copyItemWooImages(c, client, tenantID, it.ID, maxImages)
			})
			for i, e := range errs {
				if e != nil {
					failed = append(failed, waiting[i].ID.String()+": "+e.Error())
				}
			}
			return bulkjobs.RunResult{Processed: len(waiting) - len(failed), Failed: len(failed),
				Detail: map[string]any{"failed": failed}}, nil
		})
	if err != nil {
		h.log.Error("woo images: queue job", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "QUEUE_FAILED", "Could not start the image copy")
		return
	}
	writeJSON(w, http.StatusAccepted, bulkJobAccepted{JobID: job.ID.String(), Status: string(job.Status), Total: job.Total})
}

// copyItemWooImages copies one item's old images, up to maxImages including any it already has,
// then clears woo_image_urls and keeps the addresses that failed under woo_image_urls_failed.
// The error reports an item where nothing could be copied.
func (h *InventoryHandler) copyItemWooImages(ctx context.Context, client *http.Client, tenantID, itemID uuid.UUID, maxImages int) error {
	it, err := h.orm.Item.Query().Where(entitem.TenantID(tenantID), entitem.ID(itemID)).Only(ctx)
	if err != nil {
		return err
	}
	urls := metaStrings(it.Metadata[metaWooImageURLs])
	have, err := h.itemsSvc.CountItemImages(ctx, tenantID, itemID)
	if err != nil {
		return err
	}
	var failed []string
	copied := 0
	for _, u := range urls {
		if have >= maxImages {
			break
		}
		data, ferr := fetchWooImage(ctx, client, u)
		if ferr == nil {
			var up *objectstore.Upload
			if up, ferr = objectstore.Prepare(data, objectstore.TypeItemImages); ferr == nil {
				_, ferr = h.itemsSvc.AddItemImage(ctx, tenantID, itemID, up, have == 0)
			}
		}
		if ferr != nil {
			failed = append(failed, u)
			h.log.Warn("woo image not copied", zap.String("item_id", itemID.String()), zap.String("url", u), zap.Error(ferr))
			continue
		}
		have++
		copied++
	}

	// Re-read: AddItemImage wrote the item (image_url), so its metadata is merged, not replaced.
	fresh, err := h.orm.Item.Query().Where(entitem.TenantID(tenantID), entitem.ID(itemID)).Only(ctx)
	if err != nil {
		return err
	}
	meta := make(map[string]any, len(fresh.Metadata))
	for k, v := range fresh.Metadata {
		meta[k] = v
	}
	delete(meta, metaWooImageURLs)
	if len(failed) > 0 {
		meta[metaWooImagesFailed] = failed
	} else {
		delete(meta, metaWooImagesFailed)
	}
	if err := h.orm.Item.UpdateOneID(itemID).SetMetadata(meta).Exec(ctx); err != nil {
		return err
	}
	if copied == 0 && len(failed) > 0 {
		return fmt.Errorf("none of %d images could be copied", len(failed))
	}
	return nil
}

// fetchWooImage downloads one image from a public host, retrying a failed or 5xx answer twice.
func fetchWooImage(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	var lastErr error
	for attempt := 0; attempt < wooImageAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wooImageBackoff[attempt-1]):
			}
		}
		data, retry, err := fetchOnce(ctx, client, url)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if !retry {
			break
		}
	}
	return nil, lastErr
}

func fetchOnce(ctx context.Context, client *http.Client, url string) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "image/*")
	resp, err := client.Do(req)
	if err != nil {
		return nil, !errors.Is(err, netguard.ErrBlocked), err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests,
			fmt.Errorf("the old site answered %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, wooImageMaxBytes+1))
	if err != nil {
		return nil, true, err
	}
	if len(data) > wooImageMaxBytes {
		return nil, false, fmt.Errorf("the image is larger than %d MB", wooImageMaxBytes>>20)
	}
	return data, false, nil
}

// metaStrings reads a metadata list stored as []string or, after a JSON round trip, []any.
func metaStrings(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			if s, ok := x.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	return nil
}
