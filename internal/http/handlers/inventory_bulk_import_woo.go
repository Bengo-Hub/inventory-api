package handlers

import (
	"strings"
)

// WooCommerce product export (C21). A store moving from WooCommerce uploads the CSV that
// WooCommerce's own "Export products" tool writes; the importer recognises its headers and maps
// each row onto the import's own columns, so the usual create-or-update by SKU runs unchanged.
//
// Mapping: SKU, Name, Description (else Short description), Regular price as the selling price,
// the deepest of the first category path ("Tools > Hand tools" gives "Hand tools"), Brands or
// Brand, Stock as the opening quantity, Published, Tags and Weight (kg). Variable parents carry no
// price and are skipped; their variations import as items with their own SKU. Grouped and
// external products are skipped. Image addresses point at the old site, which stops serving once
// the domain moves, so they are kept in metadata (woo_image_urls) for a copy step instead of
// becoming the item's picture.

// metaWooImageURLs is the item metadata key holding the old store's image addresses.
const metaWooImageURLs = "woo_image_urls"

// wooCanonicalHeader is the header the converted rows use.
var wooCanonicalHeader = []string{
	"sku", "name", "description", "selling_price", "category_name", "brand",
	"initial_quantity", "is_active", "tags", "weight_kg", "woo_image_urls", "woo_type",
}

// isWooCommerceHeader reports whether a CSV header is a WooCommerce product export.
func isWooCommerceHeader(idx map[string]int) bool {
	_, regular := idx["regular price"]
	_, typ := idx["type"]
	_, sku := idx["sku"]
	return regular && typ && sku
}

// wooRow converts one WooCommerce export row; ok is false for rows that are not imported.
func wooRow(idx map[string]int, row []string) (out []string, ok bool) {
	get := func(name string) string {
		i, found := idx[name]
		if !found || i >= len(row) {
			return ""
		}
		return strings.TrimSpace(row[i])
	}
	typ := strings.ToLower(get("type"))
	switch {
	case strings.Contains(typ, "variable"), strings.Contains(typ, "grouped"), strings.Contains(typ, "external"):
		return nil, false
	}
	desc := get("description")
	if desc == "" {
		desc = get("short description")
	}
	brand := get("brands")
	if brand == "" {
		brand = get("brand")
	}
	if i := strings.Index(brand, ","); i >= 0 {
		brand = strings.TrimSpace(brand[:i])
	}
	active := "true"
	if p := get("published"); p == "0" || p == "-1" {
		active = "false"
	}
	return []string{
		get("sku"), get("name"), desc, get("regular price"), wooCategory(get("categories")), brand,
		get("stock"), active, get("tags"), get("weight (kg)"), wooImages(get("images")), typ,
	}, true
}

// wooCategory takes the first category path and returns its deepest name.
func wooCategory(v string) string {
	first := strings.TrimSpace(strings.Split(v, ",")[0])
	parts := strings.Split(first, ">")
	return strings.TrimSpace(parts[len(parts)-1])
}

// wooImages keeps the https image addresses, comma separated, at most 10.
func wooImages(v string) string {
	var keep []string
	for _, u := range strings.Split(v, ",") {
		u = strings.TrimSpace(u)
		if strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
			keep = append(keep, u)
		}
		if len(keep) == 10 {
			break
		}
	}
	return strings.Join(keep, ",")
}
