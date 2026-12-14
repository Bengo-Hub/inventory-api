package render

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"
)

// testSignaturePNG is a small transparent PNG with a dark stroke, like a saved signature.
func testSignaturePNG(t *testing.T, deep bool) []byte {
	t.Helper()
	var img image.Image
	if deep {
		m := image.NewNRGBA64(image.Rect(0, 0, 120, 40))
		for x := 10; x < 110; x++ {
			m.Set(x, 20+(x%7), color.NRGBA64{R: 0x1000, G: 0x1000, B: 0x4000, A: 0xffff})
		}
		img = m
	} else {
		m := image.NewNRGBA(image.Rect(0, 0, 120, 40))
		for x := 10; x < 110; x++ {
			m.Set(x, 20+(x%7), color.NRGBA{R: 16, G: 16, B: 64, A: 255})
		}
		img = m
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestApproverSignatureRendersOnDocuments(t *testing.T) {
	pages := pageCounter(t)
	for _, deep := range []bool{false, true} {
		sig := testSignaturePNG(t, deep)

		rq := requisitionDoc(3)
		rq.ApprovedBy, rq.ApprovedBySignature = "Jane Approver", sig
		if p := pages(RenderRequisition(rq, nil, "")); p != 1 {
			t.Fatalf("requisition with signature: %d pages", p)
		}

		pr := purchaseReturnDoc(2)
		pr.ApprovedBy, pr.ApprovedBySignature = "Jane Approver", sig
		if p := pages(RenderPurchaseReturn(pr, nil, "")); p != 1 {
			t.Fatalf("purchase return with signature: %d pages", p)
		}
	}
}

func TestUnreadableSignatureLeavesLineBlank(t *testing.T) {
	pages := pageCounter(t)
	rq := requisitionDoc(3)
	rq.ApprovedBy, rq.ApprovedBySignature = "Jane Approver", []byte("not a png")
	if p := pages(RenderRequisition(rq, nil, "")); p != 1 {
		t.Fatalf("requisition with a broken signature: %d pages", p)
	}
}

func TestNormalizeSignaturePNG(t *testing.T) {
	if normalizeSignaturePNG(nil) != nil || normalizeSignaturePNG([]byte("x")) != nil {
		t.Fatal("non-PNG input should give nil")
	}
	out := normalizeSignaturePNG(testSignaturePNG(t, true))
	cfg, err := png.DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ColorModel != color.NRGBAModel && cfg.ColorModel != color.RGBAModel {
		t.Fatalf("16-bit signature not normalised to 8-bit: %v", cfg.ColorModel)
	}
}
