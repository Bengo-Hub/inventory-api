package handlers

import (
	"strings"
	"testing"
)

func wooIdx(header string) map[string]int {
	idx := map[string]int{}
	for i, c := range strings.Split(header, "|") {
		idx[strings.ToLower(c)] = i
	}
	return idx
}

const wooHeader = "ID|Type|SKU|Name|Published|Short description|Description|Stock|Regular price|Categories|Tags|Images|Brands|Weight (kg)"

func TestIsWooCommerceHeader(t *testing.T) {
	if !isWooCommerceHeader(wooIdx(wooHeader)) {
		t.Fatal("WooCommerce export header not recognised")
	}
	if isWooCommerceHeader(wooIdx("sku|name|selling_price|type")) {
		t.Fatal("native import header taken for WooCommerce")
	}
}

func TestWooRowMapsSimpleProduct(t *testing.T) {
	idx := wooIdx(wooHeader)
	row := strings.Split("12|simple|WS-100|Claw hammer 16oz|1|Short text||25|780|Tools > Hand tools, Sale|steel, hammer|https://winstar.co.ke/a.jpg, https://winstar.co.ke/b.jpg|Stanley, Other|0.6", "|")
	out, ok := wooRow(idx, row)
	if !ok {
		t.Fatal("simple product skipped")
	}
	got := map[string]string{}
	for i, c := range wooCanonicalHeader {
		got[c] = out[i]
	}
	want := map[string]string{
		"sku": "WS-100", "name": "Claw hammer 16oz", "description": "Short text", "selling_price": "780",
		"category_name": "Hand tools", "brand": "Stanley", "initial_quantity": "25", "is_active": "true",
		"tags": "steel, hammer", "weight_kg": "0.6",
		"woo_image_urls": "https://winstar.co.ke/a.jpg,https://winstar.co.ke/b.jpg", "woo_type": "simple",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestWooRowSkipsParentsAndKeepsVariations(t *testing.T) {
	idx := wooIdx(wooHeader)
	for _, typ := range []string{"variable", "grouped", "external"} {
		if _, ok := wooRow(idx, []string{"1", typ, "P-1", "Parent"}); ok {
			t.Errorf("%s row imported", typ)
		}
	}
	out, ok := wooRow(idx, []string{"2", "variation", "P-1-RED", "Paint - Red", "0"})
	if !ok || out[0] != "P-1-RED" {
		t.Fatalf("variation not imported: %v", out)
	}
	if out[7] != "false" {
		t.Errorf("unpublished row is_active = %q, want false", out[7])
	}
}

func TestWooImagesKeepsAtMostTen(t *testing.T) {
	var urls []string
	for i := 0; i < 12; i++ {
		urls = append(urls, "https://x/"+string(rune('a'+i))+".jpg")
	}
	urls = append(urls, "not-a-url")
	if n := len(strings.Split(wooImages(strings.Join(urls, ", ")), ",")); n != 10 {
		t.Fatalf("kept %d images, want 10", n)
	}
	if wooImages("") != "" {
		t.Fatal("empty images gave a value")
	}
}
